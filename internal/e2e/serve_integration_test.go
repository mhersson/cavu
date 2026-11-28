//go:build integration

package e2e

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/testkit/mockapi"
)

const (
	// user and password are the user's, set with the verbs.
	user     = "e2e"
	password = "e2e-PASSWORD-0123456789" //nolint:gosec // a test value
	// patience bounds a project's check and a task's run.
	patience = 10 * time.Minute
)

// probe asks for the server's health from the agent's shell: at the address a
// container uses for its host, through the proxy its environment names, and at
// the loopback address the server printed, through the proxy named on the
// line. curl keeps NO_PROXY's loopback off even a named proxy, so --noproxy
// empties that list. E2E_SERVER is the printed address, a project variable.
var probe = mockapi.Step{Tool: "Bash", Input: map[string]any{
	"command": `curl -s --max-time 10 "http://host.docker.internal:${E2E_SERVER##*:}/api/health"; ` +
		`curl -s --max-time 10 --noproxy '' -x "$http_proxy" "http://$E2E_SERVER/api/health"`,
}}

// server is a cavu serve child of an instance as a client reaches it: its
// address, the API token, the session cookie, and every answer it gave. cmd,
// ended and wait are the running child's, as instance.start gives them.
type server struct {
	in      *instance
	url     string
	token   string
	cookie  *http.Cookie
	answers answers
	cmd     *exec.Cmd
	ended   <-chan struct{}
	wait    func() result
}

// answers keeps the bodies of the server's answers as they are read.
type answers struct {
	mu sync.Mutex
	b  strings.Builder
}

func (a *answers) Write(p []byte) (int, error) {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.b.Write(p)
}

func (a *answers) String() string {
	a.mu.Lock()
	defer a.mu.Unlock()

	return a.b.String()
}

// transport authorizes each request with auth and keeps the answer's body.
type transport struct {
	s    *server
	auth func(*http.Request)
}

func (tr transport) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	tr.auth(r)

	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil {
		resp.Body = struct {
			io.Reader
			io.Closer
		}{io.TeeReader(resp.Body, &tr.s.answers), resp.Body}
	}

	return resp, err
}

// listening is a server's standard output; it sends the address its
// listening line names.
type listening struct {
	buf  []byte
	addr chan string
}

func (l *listening) Write(p []byte) (int, error) {
	l.buf = append(l.buf, p...)

	for {
		line, rest, ok := bytes.Cut(l.buf, []byte("\n"))
		if !ok {
			return len(p), nil
		}

		l.buf = rest

		if url, ok := strings.CutPrefix(string(line), "listening on "); ok {
			l.addr <- url
		}
	}
}

// serve makes the user and an API token with the verbs, starts the server on
// a port the kernel picks and logs in. Once the server stopped at the test's
// end, no child's output and no answer may hold a secret.
func (in *instance) serve() *server {
	t := in.t
	t.Helper()

	in.ok("settings", "set", "listen_address", "127.0.0.1:0")

	r := in.cavu(password, "user", "set", user)
	require.Zero(t, r.code, r)

	s := &server{in: in, token: strings.TrimSpace(in.ok("token", "add", "e2e"))}

	t.Cleanup(func() {
		out := in.out.String() + s.answers.String()
		for _, secret := range []string{endpointKey, forgeToken, password} {
			assert.NotContains(t, out, secret)
		}
	})

	s.start()

	_, resp := s.send(s.byPage, http.MethodPost, "/api/auth/login", map[string]string{"name": user, "password": password}, http.StatusNoContent, nil)
	i := slices.IndexFunc(resp.Cookies(), func(c *http.Cookie) bool { return c.Name == "cavu_session" })
	require.GreaterOrEqual(t, i, 0, "the login sets the session cookie")
	s.cookie = resp.Cookies()[i]

	return s
}

// start starts cavu serve and waits for the address it prints. The test's end
// interrupts it, and a cleanup requires it to exit 0 before the instance's
// containers are removed.
func (s *server) start() {
	t := s.in.t
	t.Helper()

	l := &listening{addr: make(chan string, 1)}
	cmd, ended, wait := s.in.start("", l, "serve")
	s.cmd, s.ended, s.wait = cmd, ended, wait

	t.Cleanup(func() {
		r := wait()
		assert.Zero(t, r.code, "cavu serve exits 0 once interrupted")

		if t.Failed() {
			t.Logf("cavu serve:\n%s", r)
		}
	})

	select {
	case s.url = <-l.addr:
	case <-ended:
		t.Fatal("cavu serve ended before it listened")
	case <-time.After(time.Minute):
		t.Fatal("cavu serve printed no address within a minute")
	}
}

// stop interrupts the server, as Ctrl-C does, and requires it to exit 0.
func (s *server) stop() {
	t := s.in.t
	t.Helper()

	require.NoError(t, s.cmd.Process.Signal(os.Interrupt))

	r := s.wait()
	require.Zero(t, r.code, r)
}

// byToken authorizes a request with the API token.
func (s *server) byToken(r *http.Request) { r.Header.Set("Authorization", "Bearer "+s.token) }

// byPage authorizes a request as the web page does: with the session cookie,
// once there is one, and the CSRF header.
func (s *server) byPage(r *http.Request) {
	if s.cookie != nil {
		r.AddCookie(s.cookie)
	}

	r.Header.Set("X-CAVU-CSRF", "1")
}

// send sends method and path to the server, authorized by auth, with body as
// JSON unless it is nil. It requires the status want, decodes the answer into
// out unless out is nil, and returns the answer's body and the answer.
func (s *server) send(auth func(*http.Request), method, path string, body any, want int, out any) (string, *http.Response) {
	t := s.in.t
	t.Helper()

	var content io.Reader

	if body != nil {
		b, err := json.Marshal(body)
		require.NoError(t, err)

		content = bytes.NewReader(b)
	}

	r, err := http.NewRequestWithContext(t.Context(), method, s.url+path, content)
	require.NoError(t, err)

	if body != nil {
		r.Header.Set("Content-Type", "application/json")
	}

	resp, err := (&http.Client{Transport: transport{s, auth}}).Do(r)
	require.NoError(t, err)

	defer func() { _ = resp.Body.Close() }()

	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	require.Equal(t, want, resp.StatusCode, "%s %s: %s", method, path, b)

	if out != nil {
		require.NoError(t, json.Unmarshal(b, out), string(b))
	}

	return string(b), resp
}

// call sends a request with the API token, as send does, and returns the
// answer's body.
func (s *server) call(method, path string, body any, want int, out any) string {
	s.in.t.Helper()

	b, _ := s.send(s.byToken, method, path, body, want, out)

	return b
}

// tool calls the MCP tool name with args through the SDK's client with the API
// token, requires an answer and decodes it into out.
func (s *server) tool(name string, args, out any) {
	t := s.in.t
	t.Helper()

	c := mcp.NewClient(&mcp.Implementation{Name: "e2e", Version: "1"}, nil)
	cs, err := c.Connect(t.Context(), &mcp.StreamableClientTransport{
		Endpoint: s.url + "/mcp", HTTPClient: &http.Client{Transport: transport{s, s.byToken}}, MaxRetries: -1,
	}, nil)
	require.NoError(t, err)

	defer func() { _ = cs.Close() }()

	res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	require.NoError(t, err)
	require.False(t, res.IsError, "%s: %v", name, res.Content)

	b, err := json.Marshal(res.StructuredContent)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(b, out))
}

// noForge is the switches of a project on setup's repository, which no forge is behind.
var noForge = map[string]bool{"publish": false}

// project adds a project on the instance's repository over REST with env and
// switches, as projectOf does.
func (s *server) project(name string, env map[string]string, switches map[string]bool) int64 {
	s.in.t.Helper()

	return s.projectOf(map[string]any{"name": name, "verify_command": verify, "env": env, "switches": switches})
}

// projectOf adds a project on the instance's repository over REST with fields,
// the others at their defaults, asks for its check, waits for the check to end
// and requires its baseline passed. It returns the project's id.
func (s *server) projectOf(fields map[string]any) int64 {
	s.in.t.Helper()

	var p struct{ ID int64 }

	fields["repo_url"] = s.in.repo
	s.call(http.MethodPost, "/api/projects", fields, http.StatusCreated, &p)
	s.call(http.MethodPost, fmt.Sprintf("/api/projects/%d/check", p.ID), nil, http.StatusAccepted, nil)

	var got struct {
		Runnable bool
		Check    struct {
			RequestedAt *time.Time `json:"requested_at"`
		}
	}

	within(s.in.t, patience, func() (bool, string) {
		b := s.call(http.MethodGet, fmt.Sprintf("/api/projects/%d", p.ID), nil, http.StatusOK, &got)

		return got.Check.RequestedAt == nil, b
	})
	require.True(s.in.t, got.Runnable, "the check passed the baseline")

	return p.ID
}

// apiTask is what the tests read of a task as the API gives it; a null stop
// is the zero stop.
type apiTask struct {
	ID          int64
	Status      string
	Waiting     string
	Requester   string
	Stop        struct{ Reason, Explanation, Action string }
	PullRequest *struct {
		State, Checks, Head string
		Ready               bool
	} `json:"pull_request"`
	Budget struct {
		USD    float64
		MaxUSD float64 `json:"max_usd"`
	}
}

// read reads the task over REST into got, which it zeroes first, and returns
// the answer's body.
func (s *server) read(id int64, got *apiTask) string {
	s.in.t.Helper()

	*got = apiTask{}

	return s.call(http.MethodGet, fmt.Sprintf("/api/tasks/%d", id), nil, http.StatusOK, got)
}

// until polls the task over REST until ok holds of it and returns it; past
// bound it fails the test with the task's body.
func (s *server) until(id int64, bound time.Duration, ok func(apiTask) bool) apiTask {
	t := s.in.t
	t.Helper()

	var got apiTask

	within(t, bound, func() (bool, string) {
		b := s.read(id, &got)

		return ok(got), b
	})

	return got
}

// untilEvent polls the task's events over REST until one is of type kind and
// returns them; past bound it fails the test with the event lines.
func (s *server) untilEvent(id int64, bound time.Duration, kind string) []apiEvent {
	t := s.in.t
	t.Helper()

	var events []apiEvent

	within(t, bound, func() (bool, string) {
		events = s.events(id)

		return slices.ContainsFunc(events, func(e apiEvent) bool { return e.Type == kind }), strings.Join(eventLines(events), "\n")
	})

	return events
}

// rested polls the task over REST until it rests, in_review or blocked, and
// returns it.
func (s *server) rested(id int64) apiTask {
	s.in.t.Helper()

	return s.until(id, patience, func(a apiTask) bool { return a.Status == "in_review" || a.Status == "blocked" })
}

// rest waits until each task rests and requires it in_review.
func (s *server) rest(ids ...int64) {
	t := s.in.t
	t.Helper()

	for _, id := range ids {
		got := s.rested(id)
		require.Equal(t, "in_review", got.Status, "%+v", got)
	}
}

// events pages through the task's events over REST, oldest first.
func (s *server) events(id int64) []apiEvent {
	s.in.t.Helper()

	var all []apiEvent

	for {
		var after int64
		if len(all) > 0 {
			after = all[len(all)-1].ID
		}

		var page struct{ Events []apiEvent }

		s.call(http.MethodGet, fmt.Sprintf("/api/tasks/%d/events?after=%d", id, after), nil, http.StatusOK, &page)

		if len(page.Events) == 0 {
			return all
		}

		all = append(all, page.Events...)
	}
}

// idOf is the id of the first event of kind among events, which must hold one.
func idOf(t *testing.T, events []apiEvent, kind string) int64 {
	t.Helper()

	i := slices.IndexFunc(events, func(e apiEvent) bool { return e.Type == kind })
	require.GreaterOrEqual(t, i, 0, "no %s event", kind)

	return events[i].ID
}

// eventLines is each event as a line a failure can show: its id, type and payload.
func eventLines(events []apiEvent) []string {
	out := make([]string, len(events))
	for i, e := range events {
		out[i] = fmt.Sprintf("%d %s %s", e.ID, e.Type, e.Payload)
	}

	return out
}

// newestUser is r's newest user message, which after a tool call holds its
// result; Claude Code can add a system message after it.
func newestUser(t *testing.T, r mockapi.Request) string {
	t.Helper()

	for _, m := range slices.Backward(r.Messages) {
		var msg struct{ Role string }
		require.NoError(t, json.Unmarshal(m, &msg))

		if msg.Role == "user" {
			return string(m)
		}
	}

	t.Fatal("no user message")

	return ""
}

// stream is the live stream as a client following it got it: the data of
// each message, in the order the messages came.
type stream struct {
	mu   sync.Mutex
	data []string
}

// follow opens the live stream of every task's events with the API token and
// keeps what it carries until the test ends.
func (s *server) follow() *stream {
	t := s.in.t
	t.Helper()

	r, err := http.NewRequestWithContext(t.Context(), http.MethodGet, s.url+"/api/events", nil)
	require.NoError(t, err)

	resp, err := (&http.Client{Transport: transport{s, s.byToken}}).Do(r)
	require.NoError(t, err)
	require.Equal(t, http.StatusOK, resp.StatusCode)

	st := &stream{}

	go func() {
		defer func() { _ = resp.Body.Close() }()

		for sc := bufio.NewScanner(resp.Body); sc.Scan(); {
			if data, ok := strings.CutPrefix(sc.Text(), "data: "); ok {
				st.mu.Lock()
				st.data = append(st.data, data)
				st.mu.Unlock()
			}
		}
	}()

	return st
}

// events decodes the events the stream carried so far.
func (st *stream) events(t *testing.T) []apiEvent {
	t.Helper()

	st.mu.Lock()
	defer st.mu.Unlock()

	events := make([]apiEvent, len(st.data))
	for i, d := range st.data {
		require.NoError(t, json.Unmarshal([]byte(d), &events[i]), d)
	}

	return events
}

// scripts is the script each of calls took.
func scripts(calls []mockapi.Request) []string {
	out := make([]string, len(calls))
	for i, r := range calls {
		out[i] = r.Script
	}

	return out
}

// within calls ok every half second until it reports true, and fails the test
// with what it last reported once bound passed.
func within(t *testing.T, bound time.Duration, ok func() (bool, string)) {
	t.Helper()

	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()

	limit := time.After(bound)

	for {
		done, state := ok()
		if done {
			return
		}

		select {
		case <-limit:
			t.Fatalf("not within %s:\n%s", bound, state)
		case <-tick.C:
		}
	}
}

func TestServeVerbsBesideTheServer(t *testing.T) {
	// The readiness turn, then the work that resumes its session, then a review.
	mock := mockapi.Start(t, []mockapi.Step{ready, change, done, readDiff, passed})
	in := setup(t, mock.HostURL())
	s := in.serve()

	// The doctor drives containers, so it refuses before it checks anything.
	r := in.cavu("", "doctor")
	assert.Equal(t, 1, r.code, r)
	assert.Empty(t, r.stdout)
	assert.Contains(t, r.stderr, in.dir)

	// The server runs the check, and the verb exits 0 once it passed the baseline.
	// No forge is behind the repository, so the publish is off.
	in.ok("project", "add", "notes", "--repo", in.repo, "--verify", verify)
	in.ok("project", "set", "notes", "--switch", "publish=off")
	in.ok("project", "check", "notes")

	id := in.task("notes")
	in.ok("task", "run", id)

	var got apiTask

	s.call(http.MethodGet, "/api/tasks/"+id, nil, http.StatusOK, &got)
	assert.Equal(t, "in_review", got.Status, "%+v", got)
	assert.Equal(t, "cli", got.Requester)
}

func TestSandboxCannotReachTheServer(t *testing.T) {
	// The readiness turn, then the work that probes the server first, then a review.
	mock := mockapi.Start(t, []mockapi.Step{ready, probe, change, done, readDiff, passed})
	in := setup(t, mock.HostURL())
	s := in.serve()

	addr := strings.TrimPrefix(s.url, "http://")
	_, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)

	s.project("notes", map[string]string{"E2E_SERVER": addr}, noForge)

	var task apiTask

	s.tool("create_task", map[string]any{"project": "notes", "title": title, "start": true}, &task)
	s.rest(task.ID)

	var hosts []string
	for _, d := range payloads[struct{ Host string }](t, s.events(task.ID), "egress_denied") {
		hosts = append(hosts, d.Host)
	}

	assert.Contains(t, hosts, "host.docker.internal:"+port)
	assert.Contains(t, hosts, addr)
}

func TestServeCancelInterruptsSession(t *testing.T) {
	// The readiness turn's model call is held and never answered, so only a
	// cut ends its session.
	mock := mockapi.Start(t, nil)
	in := setup(t, mock.HostURL())
	s := in.serve()
	project := s.project("notes", nil, noForge)

	mock.Hold()

	var task apiTask

	s.call(http.MethodPost, "/api/tasks", map[string]any{"project": "notes", "title": title, "start": true}, http.StatusCreated, &task)
	require.True(t, modelCalled(mock, s.ended), "cavu serve made no model call")

	s.send(s.byPage, http.MethodPost, fmt.Sprintf("/api/tasks/%d/actions", task.ID), map[string]string{"action": "cancel"}, http.StatusOK, &task)
	assert.Equal(t, "cancelled", task.Status)

	// A cancel removes the run's containers, its workspace and hand-off and
	// the task's home; the project's cache and mirror stay.
	prefix, p := "cavu-"+in.id[:8]+"-", strconv.FormatInt(project, 10)
	kept := []string{prefix + "cache-" + p, prefix + "mirror-" + p}

	within(t, 30*time.Second, func() (bool, string) {
		containers, volumes, err := in.rt.List(t.Context(), "cavu.instance="+in.id)
		require.NoError(t, err)

		return len(containers) == 0 && slices.Equal(volumes, kept), fmt.Sprintf("containers %v\nvolumes %v", containers, volumes)
	})

	var got apiTask

	s.call(http.MethodGet, fmt.Sprintf("/api/tasks/%d", task.ID), nil, http.StatusOK, &got)
	assert.Equal(t, "cancelled", got.Stop.Reason, "%+v", got)
}

// fixed is the line the fix of a review's finding adds.
const fixed = "CAVU-E2E-FIXED"

func TestServeTaskEndToEnd(t *testing.T) {
	finding := map[string]string{
		"severity": "important", "where": "notes.txt:2",
		"what": "E2E-FINDING-WHAT the new line has no fix", "why": "E2E-FINDING-WHY a reader expects one",
	}
	flagged := mockapi.Step{Tool: mockapi.Structured, Input: map[string]any{
		"asked": map[string]any{"pass": true, "reason": "It adds the line."}, "built": map[string]any{"pass": false, "reason": "The line needs a fix."},
		"findings": []any{finding},
	}}
	fix := mockapi.Step{Tool: "Bash", Input: map[string]any{
		"command": "echo " + fixed + " >> notes.txt && git commit -qam 'fix(notes): fix the line'",
	}}
	readFix := mockapi.Step{Tool: "Bash", Input: map[string]any{"command": "cat /run/cavu/fix.patch"}}
	addressed := mockapi.Step{Tool: mockapi.Structured, Input: map[string]any{
		"verdicts": []any{map[string]any{"finding": 1, "addressed": true, "evidence": "The fix adds its line."}}, "breakage": []any{},
	}}

	// The first task: the readiness turn, the work, a review with a finding,
	// the fix, and a review of the fix that reads both diffs. Then the second
	// task, which waits until the first is done.
	mock := mockapi.Start(t, []mockapi.Step{
		ready, change, done, readDiff, flagged, fix, done, readFix, readDiff, addressed,
		ready, change, done, readDiff, passed,
	})
	in := setup(t, mock.HostURL())
	s := in.serve()
	s.project("notes", nil, noForge)

	live := s.follow()

	var first apiTask

	s.tool("create_task", map[string]any{"project": "notes", "title": title, "start": true}, &first)
	s.rest(first.ID)

	// The run ends once the change is exported, and with publish off the task's home goes after it.
	var events []apiEvent

	within(t, time.Minute, func() (bool, string) {
		events = s.events(first.ID)

		return slices.ContainsFunc(events, func(e apiEvent) bool { return e.Type == "home_removed" }), "the task's home is not removed"
	})

	var types []string

	for _, e := range events {
		if !slices.Contains(engine.ProgressTypes, e.Type) {
			types = append(types, e.Type)
		}
	}

	assert.Equal(t, []string{
		"task_started", "run_started", "prepare_started", "prepared",
		"session_started", "session_ended", // the readiness turn
		"session_started", "session_ended", // the work, in its session
		"verify_started", "verify_ended",
		"review_started", "review_ended", // the finding
		"session_started", "session_ended", // the fix, in the same session
		"verify_started", "verify_ended",
		"review_started", "review_ended", // the review of the fix
		"export_started", "exported", "run_ended", "home_removed",
	}, types)
	assert.Equal(t, []sessionStart{{Mode: "readiness"}, {Mode: "start", Resume: true}, {Mode: "fix_review", Resume: true}}, sessionStarts(t, events))

	// The review reads the work's diff before its fifth call, the fix starts
	// with the sixth, and the review of the fix reads fix.patch before its
	// ninth call and review.patch before its tenth. No other call holds a line
	// either diff adds.
	calls := modelCalls(mock)
	require.Len(t, calls, 10)

	for _, k := range []string{"where", "what", "why"} {
		assert.Contains(t, string(calls[5].Body), finding[k], "the fix's first call holds the finding's %s", k)
	}

	for i, r := range calls {
		assert.Equal(t, i == 4 || i == 9, bytes.Contains(r.Body, []byte("+"+marker)), "model call %d holds the work's line", i+1)
		assert.Equal(t, i == 8 || i == 9, bytes.Contains(r.Body, []byte("+"+fixed)), "model call %d holds the fix's line", i+1)
	}

	// The newest user message of the ninth and tenth calls holds what each
	// read returned: fix.patch only the fix, review.patch both changes.
	fixRead, reviewRead := newestUser(t, calls[8]), newestUser(t, calls[9])
	assert.Contains(t, fixRead, "+"+fixed)
	assert.NotContains(t, fixRead, "+"+marker)
	assert.Contains(t, reviewRead, "+"+marker)
	assert.Contains(t, reviewRead, "+"+fixed)

	diff := strings.Split(in.ok("task", "diff", strconv.FormatInt(first.ID, 10)), "\n")
	assert.Contains(t, diff, "+"+marker)
	assert.Contains(t, diff, "+"+fixed)

	// The live stream, followed from before the task existed, carried the
	// task's events as the pages give them, each once.
	var streamed []apiEvent

	within(t, time.Minute, func() (bool, string) {
		streamed = slices.DeleteFunc(live.events(t), func(e apiEvent) bool { return e.TaskID != first.ID })

		return slices.ContainsFunc(streamed, func(e apiEvent) bool { return e.ID == events[len(events)-1].ID }),
			fmt.Sprintf("%d of %d events", len(streamed), len(events))
	})
	assert.Equal(t, eventLines(events), eventLines(streamed))

	// A task that depends on the first waits until a person marks it done.
	var second apiTask

	s.call(http.MethodPost, "/api/tasks", map[string]any{
		"project": "notes", "title": title, "depends_on": []int64{first.ID}, "start": true,
	}, http.StatusCreated, &second)
	assert.Equal(t, "queued", second.Status, "%+v", second)
	assert.NotEmpty(t, second.Waiting)

	s.send(s.byPage, http.MethodPost, fmt.Sprintf("/api/tasks/%d/actions", first.ID), map[string]string{"action": "done"}, http.StatusOK, &first)
	assert.Equal(t, "done", first.Status)

	s.rest(second.ID)
	assert.Greater(t, idOf(t, s.events(second.ID), "run_started"), idOf(t, s.events(first.ID), "merged"))
}

func TestServeRunsTwoTasksAtOnce(t *testing.T) {
	// Each task follows the script its body names: the readiness turn, the
	// work that resumes its session, then a review.
	markers := []string{"E2E-SCRIPT-A", "E2E-SCRIPT-B", "E2E-SCRIPT-C", "E2E-SCRIPT-D"}
	mock := mockapi.Start(t, nil)

	for _, m := range markers {
		mock.Script(m, []mockapi.Step{ready, change, done, readDiff, passed})
	}

	in := setup(t, mock.HostURL())
	s := in.serve()
	s.project("notes", nil, noForge)

	add := func(marker string) int64 {
		var task apiTask

		s.call(http.MethodPost, "/api/tasks", map[string]any{"project": "notes", "title": title, "body": marker, "start": true}, http.StatusCreated, &task)

		return task.ID
	}
	concurrency := func(n string) {
		s.call(http.MethodPatch, "/api/settings", map[string]any{"settings": map[string]string{"concurrency": n}}, http.StatusOK, nil)
	}

	// With two slots, each task's first answer waits until both tasks asked.
	concurrency("2")

	releaseOne, releaseOther := mock.Hold(), mock.Hold()
	a, b := add(markers[0]), add(markers[1])

	within(t, 3*time.Minute, func() (bool, string) {
		got := scripts(modelCalls(mock))

		return slices.Contains(got, markers[0]) && slices.Contains(got, markers[1]),
			fmt.Sprintf("model calls of %v: one task made none while the other's first answer was held", got)
	})
	releaseOne()
	releaseOther()
	s.rest(a, b)

	// With one slot, two tasks started together run one after the other.
	concurrency("1")

	c, d := add(markers[2]), add(markers[3])
	s.rest(c, d)

	// Every call took its task's script, a resumed session's too.
	calls := modelCalls(mock)
	counts := map[string]int{}

	for _, m := range scripts(calls) {
		counts[m]++
	}

	assert.Equal(t, map[string]int{markers[0]: 5, markers[1]: 5, markers[2]: 5, markers[3]: 5}, counts)

	// The calls of the one-slot tasks do not interleave, and the later task's
	// run starts after the earlier one's ended.
	order := slices.Compact(slices.DeleteFunc(scripts(calls), func(m string) bool { return m != markers[2] && m != markers[3] }))
	require.Len(t, order, 2, "the one-slot tasks' calls interleave")

	ids := map[string]int64{markers[2]: c, markers[3]: d}
	assert.Less(t, idOf(t, s.events(ids[order[0]]), "run_ended"), idOf(t, s.events(ids[order[1]]), "run_started"))
}

func TestServeRestartContinues(t *testing.T) {
	// The held readiness call takes the first step, which the cut session never receives.
	mock := mockapi.Start(t, []mockapi.Step{ready, change, done, readDiff, passed})
	in := setup(t, mock.HostURL())
	s := in.serve()
	s.project("notes", nil, noForge)

	mock.Hold()

	var task apiTask

	s.call(http.MethodPost, "/api/tasks", map[string]any{"project": "notes", "title": title, "start": true}, http.StatusCreated, &task)
	require.True(t, modelCalled(mock, s.ended), "cavu serve made no model call")
	require.NotEmpty(t, in.containers())

	// The interrupted server releases the run it drove before it exits.
	s.stop()
	assert.Empty(t, in.containers(), "the first server left a container")

	s.start()

	s.rest(task.ID)
	assert.Equal(t, 1, in.runs(strconv.FormatInt(task.ID, 10)))

	// The cut readiness turn is continued in its own session.
	assert.Equal(t, []sessionStart{{Mode: "readiness"}, {Mode: "continue", Resume: true}}, sessionStarts(t, s.events(task.ID)))

	within(t, time.Minute, func() (bool, string) {
		left := in.containers()

		return len(left) == 0, fmt.Sprintf("containers %v", left)
	})
}

func TestServeBudgetStopsKeyMode(t *testing.T) {
	// The work's first call, the second model call, reports usage that alone
	// spends the task's cap. Its command changes nothing, so the script after
	// the retry is the same whether the cut came before or after it ran.
	costly := mockapi.Step{Tool: "Bash", Input: map[string]any{"command": "true"}, OutputTokens: 20000}
	mock := mockapi.Start(t, []mockapi.Step{ready, costly, change, done, readDiff, passed})
	in := setup(t, mock.HostURL())
	s := in.serve()
	s.project("notes", nil, noForge)

	// At a dollar per million tokens of each kind a token costs a
	// micro-dollar: the costly call passes the cap of $0.01 by itself, and
	// every other answer, 15 tokens, leaves it far off.
	s.call(http.MethodPatch, "/api/settings", map[string]any{"settings": map[string]any{
		"model_prices":    map[string]any{"*": map[string]float64{"input": 1, "output": 1, "cache_read": 1, "cache_write": 1}},
		"task_budget_usd": "0.01",
	}}, http.StatusOK, nil)

	var task apiTask

	s.call(http.MethodPost, "/api/tasks", map[string]any{"project": "notes", "title": title, "start": true}, http.StatusCreated, &task)

	stopped := s.rested(task.ID)
	reqs := mock.Requests()

	require.Equal(t, "blocked", stopped.Status, "%+v", stopped)
	assert.Equal(t, "budget", stopped.Stop.Reason, "%+v", stopped)
	assert.Equal(t, "retry", stopped.Stop.Action)
	assert.InDelta(t, 0.01, stopped.Budget.MaxUSD, 1e-9)
	assert.GreaterOrEqual(t, stopped.Budget.USD, stopped.Budget.MaxUSD)

	// No request reached the mock after the call that crossed the cap.
	require.Len(t, modelCalls(mock), 2)
	assert.True(t, reqs[len(reqs)-1].ModelCall, "a request reached the mock after the call that crossed the cap")

	// A retry gives the task its whole budget again, and the cut work session carries on.
	s.tool("run_task", map[string]any{"id": task.ID}, &task)
	s.rest(task.ID)

	events := s.events(task.ID)
	assert.Equal(t, []sessionStart{{Mode: "readiness"}, {Mode: "start", Resume: true}, {Mode: "continue", Resume: true}}, sessionStarts(t, events))

	var outcomes []string
	for _, e := range payloads[struct{ Outcome string }](t, events, "session_ended") {
		outcomes = append(outcomes, e.Outcome)
	}

	assert.Equal(t, []string{"ready", "budget", "done"}, outcomes)
	assert.Len(t, modelCalls(mock), 6)
}
