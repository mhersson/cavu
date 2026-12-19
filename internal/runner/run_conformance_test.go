//go:build integration

package runner

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver/claudecode"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/forge"
	"github.com/mhersson/cavu/internal/testkit/forgefake"
	"github.com/mhersson/cavu/internal/testkit/mockapi"
)

// These tests run the pinned claude in the sandbox image's agent container, in
// key mode with a dummy credential, against the scripted mock Messages API.

// done ends a session with the structured result of finished work.
var done = mockapi.Step{Tool: mockapi.Structured, Input: map[string]any{
	"status": "done", "title": "Add a line", "summary": "Added a line to notes.txt.",
}}

func bash(command string) mockapi.Step {
	return mockapi.Step{Tool: "Bash", Input: map[string]any{"command": command}}
}

// agentRun prepares a key-mode run of a repository holding notes.txt, whose
// model endpoint is a mock that answers steps.
func agentRun(t *testing.T, steps ...mockapi.Step) (*Runner, engine.RunConfig, *mockapi.Server) {
	t.Helper()

	return agentRunOn(t, map[string]string{"notes.txt": "first line\n"}, steps...)
}

// agentRunOn is agentRun on a repository holding files, notes.txt among them.
func agentRunOn(t *testing.T, files map[string]string, steps ...mockapi.Step) (*Runner, engine.RunConfig, *mockapi.Server) {
	t.Helper()

	r, c, _ := fixtureRun(t, files)
	mock := mockapi.Start(t, steps)

	c.Endpoint.Mode, c.Endpoint.URL, c.Endpoint.AuthHeader = "key", mock.HostURL(), "bearer"
	c.Endpoint.Credential = "dummy-credential-" + randomInstance(t)
	c.Agent.Model, c.Agent.MaxTurns, c.Agent.Timeout = "claude-haiku-5-5", 10, 5*time.Minute
	c.Task.Title, c.Task.Body = "Add a line", "Add a line to notes.txt."
	c.Verify.Command, c.Verify.Timeout = "test -f notes.txt", time.Minute

	res, err := r.Prepare(t.Context(), c)
	require.NoError(t, err)
	require.Empty(t, res.FailedStep, res.Output)

	c.Repo.BaseCommit, c.Ecosystems = res.BaseCommit, res.Ecosystems

	return r, c, mock
}

func newSession(t *testing.T) engine.WorkRequest {
	t.Helper()

	b := make([]byte, 16)
	_, err := rand.Read(b)
	require.NoError(t, err)

	return engine.WorkRequest{Mode: engine.ModeStart, SessionID: fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])}
}

func work(t *testing.T, r *Runner, c engine.RunConfig, w engine.WorkRequest) engine.WorkResult {
	t.Helper()

	res, err := r.Work(t.Context(), c, w, func(engine.Progress) {})
	require.NoError(t, err)

	return res
}

func export(t *testing.T, r *Runner, c engine.RunConfig, res engine.WorkResult) engine.ExportResult {
	t.Helper()

	ex, err := r.Export(t.Context(), c, res.HeadCommit)
	require.NoError(t, err)
	require.Empty(t, ex.Problem)
	assert.Equal(t, res.HeadCommit, ex.HeadCommit)

	return ex
}

// git runs git in the run's workspace and returns its trimmed output.
func git(t *testing.T, r *Runner, c engine.RunConfig, args ...string) string {
	t.Helper()

	out := runIn(t, r.state(c.RunID), append([]string{"git"}, args...)...)
	require.Equal(t, 0, out.ExitCode, out.Output)

	return strings.TrimSpace(out.Output)
}

// assertBundle checks in the agent container that git accepts bundle and that
// it holds the task branch at head.
func assertBundle(t *testing.T, r *Runner, c engine.RunConfig, bundle []byte, head string) {
	t.Helper()

	const at = "/tmp/check.bundle"

	require.NoError(t, r.state(c.RunID).agent.CopyIn(t.Context(), map[string][]byte{at: bundle}))
	git(t, r, c, "bundle", "verify", "-q", at)
	assert.Equal(t, head+" refs/heads/"+c.Repo.Branch, git(t, r, c, "bundle", "list-heads", at))
}

func TestRunProducesDiff(t *testing.T) {
	r, c, _ := agentRun(t, bash("echo CAVU-ADDED-LINE >> notes.txt && git commit -qam 'docs(notes): add a line'"), done)

	var progress []engine.Progress

	res, err := r.Work(t.Context(), c, newSession(t), func(p engine.Progress) { progress = append(progress, p) })
	require.NoError(t, err)
	assert.Contains(t, progress, engine.Progress{Type: engine.AgentStarted, Payload: engine.AgentStartedPayload{Version: claudecode.Version}})
	require.Equal(t, engine.OutcomeDone, res.Outcome, res.Detail)
	assert.True(t, res.Changed)

	vr, err := r.Verify(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, engine.ResultPassed, vr.Result, vr.Output)

	ex := export(t, r, c, res)
	assert.Contains(t, string(ex.Diff), "\n+CAVU-ADDED-LINE\n")
	assert.Equal(t, 1, ex.FilesChanged)
	assert.Equal(t, []string{"notes.txt | 1 +", "1 file changed, 1 insertion(+)"}, ex.DiffStat)
	assert.Equal(t, []engine.ChangedFile{{Path: "notes.txt", Size: int64(len("first line\nCAVU-ADDED-LINE\n"))}}, ex.Files)
	assertBundle(t, r, c, ex.Bundle, res.HeadCommit)
}

// The pinned claude takes a result that says where a reviewer should look, and
// the list reaches the work result; a result without one still ends done.
func TestResultCarriesWhereToLook(t *testing.T) {
	where := []string{"notes.txt: the new line", "CAVU-WHERE-TO-LOOK-2c7e"}

	r, c, _ := agentRun(t, mockapi.Step{Tool: mockapi.Structured, Input: map[string]any{
		"status": "done", "title": "Add a line", "summary": "Added a line to notes.txt.", "where_to_look": where,
	}}, done)

	w := newSession(t)
	res := work(t, r, c, w)
	require.Equal(t, engine.OutcomeDone, res.Outcome, res.Detail)
	assert.Equal(t, where, res.WhereToLook)

	res = work(t, r, c, engine.WorkRequest{Mode: engine.ModeContinue, SessionID: w.SessionID, Resume: true})
	require.Equal(t, engine.OutcomeDone, res.Outcome, res.Detail)
	assert.Empty(t, res.WhereToLook)
}

// The freeze commits what a session left uncommitted and follows a HEAD that
// moved ahead of the base; any other state fails the session.
func TestFreezeGitStates(t *testing.T) {
	tests := []struct {
		name, command, line, outcome string
	}{
		{name: "uncommitted file only", command: "echo CAVU-UNCOMMITTED > new.txt", line: "+CAVU-UNCOMMITTED", outcome: engine.OutcomeDone},
		{
			name: "detached HEAD ahead of base", command: "git checkout -q --detach && echo CAVU-DETACHED >> notes.txt && git commit -qam detached",
			line: "+CAVU-DETACHED", outcome: engine.OutcomeDone,
		},
		{
			name: "another branch ahead of base", command: "git checkout -q -b other && echo CAVU-OTHER >> notes.txt && git commit -qam other",
			line: "+CAVU-OTHER", outcome: engine.OutcomeDone,
		},
		{
			name: "history that does not descend from base", command: `git reset -q --hard "$(git commit-tree -m orphan 'HEAD^{tree}')"`,
			outcome: engine.OutcomeFailed,
		},
		{name: "no .git", command: "rm -rf .git", outcome: engine.OutcomeFailed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r, c, _ := agentRun(t, bash(tt.command), done)

			res := work(t, r, c, newSession(t))
			require.Equal(t, tt.outcome, res.Outcome, res.Detail)

			if tt.outcome == engine.OutcomeFailed {
				assert.NotEmpty(t, res.Detail)
				assert.Empty(t, res.HeadCommit)

				return
			}

			assert.True(t, res.Changed)
			assert.Equal(t, res.HeadCommit, git(t, r, c, "rev-parse", "refs/heads/"+c.Repo.Branch), "the task branch holds the frozen work")
			assert.Empty(t, git(t, r, c, "status", "--porcelain"))
			assert.Contains(t, string(export(t, r, c, res).Diff), "\n"+tt.line+"\n")
		})
	}
}

func TestFreezeRunsNoMonitor(t *testing.T) {
	r, c, _ := agentRun(t, bash("echo CAVU-ADDED-LINE >> notes.txt && git commit -qam 'docs(notes): add a line' && "+
		`printf '#!/bin/sh\ntouch /tmp/cavu-monitor-ran\nexit 1\n' > /tmp/monitor && chmod +x /tmp/monitor && `+
		"git config core.fsmonitor /tmp/monitor && echo CAVU-LEFT > left.txt"), done)

	res := work(t, r, c, newSession(t))
	require.Equal(t, engine.OutcomeDone, res.Outcome, res.Detail)
	require.True(t, res.Changed)

	assert.NotEqual(t, 0, runIn(t, r.state(c.RunID), "test", "-e", "/tmp/cavu-monitor-ran").ExitCode, "the monitor ran")
}

func TestExportIgnoresChangesAfterFreeze(t *testing.T) {
	r, c, _ := agentRun(t, bash("echo CAVU-FROZEN >> notes.txt && git commit -qam 'docs(notes): add a line'"), done)

	res := work(t, r, c, newSession(t))
	require.Equal(t, engine.OutcomeDone, res.Outcome, res.Detail)

	c.Verify.Command = "echo CAVU-LATER >> notes.txt && git commit -qam later && git checkout -q -b later && " +
		"{ setsid sh -c 'while :; do echo CAVU-REWRITTEN > /handoff/task.bundle; sleep 0.01; done' </dev/null >/dev/null 2>&1 & }"

	vr, err := r.Verify(t.Context(), c)
	require.NoError(t, err)
	require.Equal(t, engine.ResultPassed, vr.Result, vr.Output)
	require.NotEqual(t, res.HeadCommit, git(t, r, c, "rev-parse", "refs/heads/"+c.Repo.Branch), "the verify command moved the branch")

	ex := export(t, r, c, res)
	assert.Contains(t, string(ex.Diff), "\n+CAVU-FROZEN\n")
	assert.NotContains(t, string(ex.Diff), "CAVU-LATER")
	assertBundle(t, r, c, ex.Bundle, res.HeadCommit)
}

// forgeCommitGraph points the head commit's entry in the commit-graph at the parent's tree.
const forgeCommitGraph = `g=.git/objects/info/commit-graph
git --no-replace-objects commit-graph write --reachable && chmod u+w "$g" &&
perl -e 'open(F, "+<:raw", $ARGV[0]) or die; local $/; my $d = <F>; my %c;
for my $i (0 .. ord(substr($d, 6, 1)) - 1) { my ($id, $at) = unpack("a4 Q>", substr($d, 8 + 12 * $i, 12)); $c{$id} = $at }
my $n = 0; $n++ while $c{OIDL} + 20 * $n < $c{CDAT} && substr($d, $c{OIDL} + 20 * $n, 20) ne pack("H*", $ARGV[1]);
seek(F, $c{CDAT} + 36 * $n, 0); print F pack("H*", $ARGV[2])' "$g" "$(git rev-parse HEAD)" "$(git rev-parse 'HEAD~1^{tree}')"`

// The diff and the summary show the committed change whatever diff drivers, replace refs, commit-graph or submodule setting the agent left.
func TestExportShowsCommittedChange(t *testing.T) {
	r, c, _ := agentRun(t, bash("git config --global diff.external true && "+
		"echo 'notes.txt diff=silent' >> .git/info/attributes && git config diff.silent.textconv true && "+
		"echo CAVU-ADDED-LINE >> notes.txt && "+
		`mkdir sub && git update-index --add --cacheinfo 160000,"$(git rev-parse HEAD)",sub && git config diff.ignoreSubmodules all && `+
		"git commit -qam 'docs(notes): add a line' && "+
		"git replace \"$(git rev-parse HEAD:notes.txt)\" \"$(git rev-parse HEAD~1:notes.txt)\""), done)

	res := work(t, r, c, newSession(t))
	require.Equal(t, engine.OutcomeDone, res.Outcome, res.Detail)

	forged := runIn(t, r.state(c.RunID), "sh", "-c", forgeCommitGraph)
	require.Equal(t, 0, forged.ExitCode, forged.Output)

	ex := export(t, r, c, res)
	assert.Contains(t, string(ex.Diff), "\n+CAVU-ADDED-LINE\n")
	assert.Contains(t, string(ex.Diff), "\n+Subproject commit ")
	assert.Equal(t, []string{"notes.txt | 1 +", "sub       | 1 +", "2 files changed, 2 insertions(+)"}, ex.DiffStat)
}

// The diff and the summary come from the bundle, read where the agent wrote
// nothing: neither the workspace's attributes and configuration nor the
// attributes the change commits render its text as binary or in colour.
func TestExportReadsTheChangeFromTheBundle(t *testing.T) {
	for _, tt := range []struct {
		name, command string
		lines, stat   []string
	}{
		{
			name:    "the workspace's attributes and configuration",
			command: "echo 'notes.txt binary' >> .git/info/attributes && git config color.diff always && echo CAVU-ADDED-LINE >> notes.txt",
			lines:   []string{"+CAVU-ADDED-LINE"},
			stat:    []string{"notes.txt | 1 +", "1 file changed, 1 insertion(+)"},
		},
		{
			name:    "attributes the change commits",
			command: `printf 'notes.txt binary\nother.txt -diff\n' > .gitattributes && echo CAVU-ADDED-LINE >> notes.txt && echo CAVU-OTHER-LINE > other.txt`,
			lines:   []string{"+CAVU-ADDED-LINE", "+CAVU-OTHER-LINE"},
			stat:    []string{".gitattributes | 2 ++", "notes.txt      | 1 +", "other.txt      | 1 +", "3 files changed, 4 insertions(+)"},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			r, c, _ := agentRun(t, bash(tt.command+" && git add -A && git commit -qm 'docs(notes): add a line'"), done)

			res := work(t, r, c, newSession(t))
			require.Equal(t, engine.OutcomeDone, res.Outcome, res.Detail)

			ex := export(t, r, c, res)
			for _, l := range tt.lines {
				assert.Contains(t, string(ex.Diff), "\n"+l+"\n")
			}

			assert.NotContains(t, string(ex.Diff), "\x1b")
			assert.Equal(t, tt.stat, ex.DiffStat)
		})
	}
}

func TestVerifyRunsInFreshContainer(t *testing.T) {
	const left = "^sleep 987654$"

	r, c, _ := agentRun(t, bash("{ setsid sleep 987654 </dev/null >/dev/null 2>&1 & } && echo CAVU-STARTED >> notes.txt"), done)

	res := work(t, r, c, newSession(t))
	require.Equal(t, engine.OutcomeDone, res.Outcome, res.Detail)

	running := runIn(t, r.state(c.RunID), "pgrep", "-f", left)
	require.Equal(t, 0, running.ExitCode, "the session left its background process running: %s", running.Output)

	c.Verify.Command = "! pgrep -f '" + left + "'"

	vr, err := r.Verify(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, engine.ResultPassed, vr.Result, vr.Output)
}

func TestSessionResumesAfterDown(t *testing.T) {
	const (
		firstPrompt = "CAVU-FIRST-PROMPT-8e2d"
		firstAnswer = "CAVU-FIRST-ANSWER-4b1c"
	)

	r, c, mock := agentRun(t, mockapi.Step{Text: firstAnswer}, done, done)
	c.Task.Title = firstPrompt

	w := newSession(t)
	work(t, r, c, w)

	n := len(mock.Requests())

	require.NoError(t, r.Release(t.Context(), refOf(c), engine.KeepVolumes))

	res := work(t, r, c, engine.WorkRequest{Mode: engine.ModeContinue, SessionID: w.SessionID, Resume: true})
	require.Equal(t, engine.OutcomeDone, res.Outcome, res.Detail)

	reqs := mock.Requests()
	require.Greater(t, len(reqs), n, "the resumed session called the model")

	resumed := reqs[len(reqs)-1]
	assert.True(t, carries(resumed, firstPrompt), "the resumed call lacks the first prompt")
	assert.True(t, carries(resumed, firstAnswer), "the resumed call lacks the first answer")
}

func carries(r mockapi.Request, marker string) bool {
	for _, m := range r.Messages {
		if bytes.Contains(m, []byte(marker)) {
			return true
		}
	}

	return false
}

// A fix run starts at the pull request's head with the task's session: the
// first run's session leaves a marker in the home and a commit, adding a file
// the base lacks, that the export takes into the mirror, and the run ends with
// the home kept. A new run's prepare at that head runs the setup on the base's
// files, then has the workspace at the head with the marker in place, and runs
// no verify. Its fix of the head's failed checks resumes the first session
// with what the forge's job log holds.
func TestFixRunStartsAtTheHeadWithItsSession(t *testing.T) {
	const (
		marker      = "CAVU-HOME-MARKER-3f9a"
		verified    = "CAVU-VERIFIED-7c21"
		firstPrompt = "CAVU-FIRST-PROMPT-1a6e"
		logged      = "CAVU-JOB-LOG-6d0b"
		sawBase     = "CAVU-SETUP-SAW-BASE-52e8"
		headOnly    = "head-only.txt"
		saw         = "setup-saw.txt" // the setup's output, which the base ignores
	)

	r, c, mock := agentRunOn(t, map[string]string{"notes.txt": "first line\n", ".gitignore": saw + "\n"},
		bash(`echo `+marker+` > "$HOME/marker" && echo CAVU-FIRST-RUN >> notes.txt && echo x > `+headOnly+
			` && git add -A && git commit -qm 'docs(notes): add a line'`), done, done)
	c.Task.Title = firstPrompt
	// Each verify leaves a line in the home: a count that grows is a verify that ran.
	c.Verify.Command = "echo " + verified + " >> " + home + "/verified"
	verifies := func(runID int64) int {
		return strings.Count(runIn(t, r.state(runID), "cat", home+"/verified").Output, verified)
	}

	first := newSession(t)
	res := work(t, r, c, first)
	require.Equal(t, engine.OutcomeDone, res.Outcome, res.Detail)

	vr, err := r.Verify(t.Context(), c)
	require.NoError(t, err)
	require.Equal(t, engine.ResultPassed, vr.Result, vr.Output)
	export(t, r, c, res)
	require.Equal(t, 1, verifies(c.RunID))

	// The first run ends as a run that keeps its task's home does.
	require.NoError(t, r.state(c.RunID).sb.Destroy(t.Context(), true))
	r.setState(c.RunID, nil)

	fix := c
	fix.RunID, fix.Repo.Head, fix.Ecosystems = randomID(t), res.HeadCommit, nil
	fix.Repo.Access.Token = "forge-token-" + randomInstance(t)
	fix.Setup.Command = "if [ -e " + headOnly + " ]; then echo CAVU-SETUP-SAW-HEAD; else echo " + sawBase + "; fi > " + saw

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		assert.NoError(t, r.Release(ctx, refOf(fix), engine.RemoveAll))
	})

	prep, err := r.Prepare(t.Context(), fix)
	require.NoError(t, err)
	require.Empty(t, prep.FailedStep, prep.Output)
	assert.Equal(t, c.Repo.BaseCommit, prep.BaseCommit)
	assert.Equal(t, baselineSkipped, prep.Baseline)

	fix.Ecosystems = prep.Ecosystems
	assert.Contains(t, runIn(t, r.state(fix.RunID), "cat", saw).Output, sawBase, "the setup ran on other files than the base's")
	assert.Equal(t, res.HeadCommit, git(t, r, fix, "rev-parse", "HEAD"))
	assert.Equal(t, "refs/heads/"+fix.Repo.Branch, git(t, r, fix, "symbolic-ref", "HEAD"))
	assert.Empty(t, git(t, r, fix, "status", "--porcelain"), "the working tree is not the head's")
	assert.Contains(t, runIn(t, r.state(fix.RunID), "cat", home+"/marker").Output, marker, "the first session's home is gone")
	assert.Equal(t, 1, verifies(fix.RunID), "only the first run's verify ran")

	fake := fakeForgeAt(t, r, fix)
	fake.SetChecks(res.HeadCommit, forgefake.CheckRun{ID: 11, App: "github-actions", Name: "test", Status: "completed", Conclusion: "failure"})
	fake.SetJobLog(11, "--- FAIL: TestNotes "+logged+"\n")

	n := len(mock.Requests())

	fixed := work(t, r, fix, engine.WorkRequest{Mode: engine.ModeFixCI, SessionID: first.SessionID, Resume: true})
	require.Equal(t, engine.OutcomeDone, fixed.Outcome, fixed.Detail)
	assert.False(t, fixed.Changed, "the fix session added no commit")
	assert.Equal(t, res.HeadCommit, fixed.HeadCommit)

	reqs := mock.Requests()
	require.Greater(t, len(reqs), n, "the fix session called the model")

	resumed := reqs[len(reqs)-1]
	assert.True(t, carries(resumed, firstPrompt), "the fix session lacks the first session's prompt")
	assert.True(t, carries(resumed, marker), "the fix session lacks the first session's command")
	assert.Contains(t, string(resumed.Body), first.SessionID, "the fix session's call names another session")
	assert.True(t, carries(resumed, logged), "the fix session lacks the job's log")
}

// A follow-up for a reviewer's requests resumes the session with each
// request's body and the file it is on.
func TestCommentsReachTheSession(t *testing.T) {
	const (
		body = "CAVU-COMMENT-BODY-91f4"
		path = "docs/CAVU-COMMENT-PATH-0e6c.md"
	)

	r, c, mock := agentRun(t, done, done)

	w := newSession(t)
	res := work(t, r, c, w)
	require.Equal(t, engine.OutcomeDone, res.Outcome, res.Detail)

	n := len(mock.Requests())

	res = work(t, r, c, engine.WorkRequest{Mode: engine.ModeComments, SessionID: w.SessionID, Resume: true, Comments: []engine.Comment{
		{ID: "PRRC_1", Author: "alice", Path: path, Line: 3, Body: body},
	}})
	require.Equal(t, engine.OutcomeDone, res.Outcome, res.Detail)

	reqs := mock.Requests()
	require.Greater(t, len(reqs), n, "the resumed session called the model")

	resumed := reqs[len(reqs)-1]
	assert.True(t, carries(resumed, body), "the request's body did not reach the model")
	assert.True(t, carries(resumed, path), "the request's file did not reach the model")
}

// fakeForgeAt gives r a forge client that sends the requests for the host of
// c's repository to a fake GitHub on this machine, and returns the fake.
func fakeForgeAt(t *testing.T, r *Runner, c engine.RunConfig) *forgefake.Fake {
	t.Helper()

	repo, err := forge.ParseRepo(c.Repo.URL)
	require.NoError(t, err)

	fake := forgefake.New(t, t.TempDir())
	srv := httptest.NewServer(fake)
	t.Cleanup(srv.Close)

	target, err := url.Parse(srv.URL)
	require.NoError(t, err)

	client, err := forge.New(forge.Options{Transport: toHost{host: repo.Host, target: target, next: srv.Client().Transport}, Version: "test"})
	require.NoError(t, err)

	r.forge = client

	return fake
}

// toHost sends the requests for host to target and refuses any other, so no
// request leaves this machine.
type toHost struct {
	host   string
	target *url.URL
	next   http.RoundTripper
}

func (h toHost) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != h.host {
		return nil, fmt.Errorf("a request to %s", req.URL.Host)
	}

	out := req.Clone(req.Context())
	out.URL.Scheme, out.URL.Host = h.target.Scheme, h.target.Host

	return h.next.RoundTrip(out)
}

// approved ends a review session with a verdict that passes.
var approved = mockapi.Step{Tool: mockapi.Structured, Input: map[string]any{
	"asked": map[string]any{"pass": true, "reason": "It adds the line."}, "built": map[string]any{"pass": true, "reason": "Small."}, "findings": []any{},
}}

// toolResults is the text of the tool results r's messages carry, a line each.
func toolResults(t *testing.T, r mockapi.Request) string {
	t.Helper()

	var b strings.Builder

	for _, m := range r.Messages {
		var msg struct {
			Content []struct {
				Type    string
				Content json.RawMessage
			}
		}

		// A message whose content is a plain string carries no tool result.
		if json.Unmarshal(m, &msg) != nil {
			continue
		}

		for _, c := range msg.Content {
			if c.Type != "tool_result" {
				continue
			}

			var text string
			if json.Unmarshal(c.Content, &text) != nil {
				var parts []struct{ Text string }
				require.NoError(t, json.Unmarshal(c.Content, &parts))

				for _, p := range parts {
					text += p.Text
				}
			}

			b.WriteString(text + "\n")
		}
	}

	return b.String()
}

// The reviewer reads the change from the import of the branch's bundle: what
// the workspace's attributes and configuration render as binary or in colour
// reaches it as the text the export's diff holds.
func TestReviewReadsTheImportedDiff(t *testing.T) {
	r, c, mock := agentRun(t,
		bash("echo 'notes.txt binary' >> .git/info/attributes && git config color.diff always && "+
			"echo CAVU-ADDED-LINE >> notes.txt && git commit -qam 'docs(notes): add a line'"), done,
		bash("cat /run/cavu/review.patch"), approved)

	res := work(t, r, c, newSession(t))
	require.Equal(t, engine.OutcomeDone, res.Outcome, res.Detail)

	before := len(mock.Requests())
	// As the settings fill an unset model_review with the work model.
	c.Agent.Review.Model = c.Agent.Model

	rv, err := r.Review(t.Context(), c, engine.ReviewRequest{SessionID: newSession(t).SessionID, Head: res.HeadCommit}, func(engine.Progress) {})
	require.NoError(t, err)
	require.Equal(t, engine.ReviewReviewed, rv.Outcome, rv.Detail)

	reqs := mock.Requests()[before:]
	require.Len(t, reqs, 2, "the reviewer read the patch and then gave its verdict")

	read := toolResults(t, reqs[1])
	ex := export(t, r, c, res)

	assert.Contains(t, read, "\n+CAVU-ADDED-LINE\n")
	assert.NotContains(t, read, "\x1b")
	assert.Contains(t, read, strings.TrimSuffix(string(ex.Diff), "\n"), "the reviewer read the export's diff")
}

// A fresh fix of a review gets the whole change as a file in the agent
// container, and the new session reads it.
func TestFreshFixReadsReviewPatch(t *testing.T) {
	const line = "CAVU-DIFF-ONLY-LINE-5d3a"

	r, c, mock := agentRun(t,
		bash("echo "+line+" >> notes.txt && git commit -qam 'docs(notes): add a line'"), done,
		bash("cat /run/cavu/review.patch"), done)

	res := work(t, r, c, newSession(t))
	require.Equal(t, engine.OutcomeDone, res.Outcome, res.Detail)
	require.True(t, res.Changed)

	before := len(mock.Requests())

	fix := newSession(t)
	fix.Mode, fix.Role = engine.ModeFixReview, engine.RoleStrong
	// As the settings fill an unset model_strong with the work model.
	c.Agent.Strong.Model = c.Agent.Model
	fix.Findings = []engine.Finding{{Severity: "important", Where: "notes.txt", What: "The new line is unexplained.", Why: "A reader cannot tell why it is there."}}

	res = work(t, r, c, fix)
	require.Equal(t, engine.OutcomeDone, res.Outcome, res.Detail)

	reqs := mock.Requests()[before:]
	require.Len(t, reqs, 2, "the fresh session read the patch and then finished")
	assert.False(t, carries(reqs[0], line), "the diff reached the model before the read")
	assert.True(t, carries(reqs[1], line), "the diff did not reach the model after the read")
}
