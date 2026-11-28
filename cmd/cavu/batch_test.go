package main

import (
	"context"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// addBatch makes a batch of web's tasks called name and returns its id.
func addBatch(t *testing.T, dir, name string, tasks ...string) string {
	t.Helper()

	return strings.TrimSpace(cavuIn(t, dir, "batch", "add", "web", "--name", name, "--tasks", strings.Join(tasks, ",")))
}

func storedBatches(t *testing.T, dir string) []store.Batch {
	t.Helper()

	a, err := openApp(t.Context(), dir)
	require.NoError(t, err)

	defer a.close()

	bs, err := a.store.Batches(t.Context(), store.BatchFilter{})
	require.NoError(t, err)

	return bs
}

func storedBatch(t *testing.T, dir, id string) store.Batch {
	t.Helper()

	for _, b := range storedBatches(t, dir) {
		if b.ID == taskID(t, id) {
			return b
		}
	}

	require.FailNow(t, "no batch "+id)

	return store.Batch{}
}

// placeOf is the task's place in its batch, BatchID 0 for none.
func placeOf(t *testing.T, dir, id string) store.BatchPlace {
	t.Helper()

	a, err := openApp(t.Context(), dir)
	require.NoError(t, err)

	defer a.close()

	p, err := a.store.TaskBatch(t.Context(), taskID(t, id))
	require.NoError(t, err)

	return p
}

// engineSays is the line cavu prints for the refusal the engine gives when
// call makes the request a verb makes, which it must refuse.
func engineSays(t *testing.T, dir string, call func(ctx context.Context, l *engine.Loop, s *store.Store) error) string {
	t.Helper()

	a, err := openApp(t.Context(), dir)
	require.NoError(t, err)

	defer a.close()

	err = call(t.Context(), a.actions(), a.store)
	require.ErrorIs(t, err, engine.ErrRefused)

	return "cavu: " + err.Error() + "\n"
}

// webID is the project web's id.
func webID(ctx context.Context, s *store.Store) int64 {
	p, err := s.ProjectByName(ctx, "web")
	if err != nil {
		return 0
	}

	return p.ID
}

// ids is the task ids as numbers.
func ids(t *testing.T, tasks ...string) []int64 {
	t.Helper()

	out := make([]int64, len(tasks))
	for i, id := range tasks {
		out[i] = taskID(t, id)
	}

	return out
}

func TestBatchAddListShow(t *testing.T) {
	dir := webData(t)
	tasks := []string{addTask(t, dir, "Fix the login"), addTask(t, dir, "Add the logout"), addTask(t, dir, "Remember me")}
	cavuIn(t, dir, "project", "add", "api", "--repo", repo, "--verify", "make test")
	other := strings.TrimSpace(cavuIn(t, dir, "task", "add", "api", "--title", "Elsewhere"))

	id := addBatch(t, dir, "Login fixes", tasks...)
	b := storedBatch(t, dir, id)
	assert.Equal(t, "Login fixes", b.Name)
	assert.Equal(t, ids(t, tasks...), b.Tasks, "in the order given")
	assert.Nil(t, b.StartedAt, "a draft until it starts")

	elsewhere := strings.TrimSpace(cavuIn(t, dir, "batch", "add", "api", "--name", "Elsewhere", "--tasks", other))

	out := cavuIn(t, dir, "batch", "show", id)
	assert.Equal(t, []string{id}, labelled(out, "batch:"))
	assert.Equal(t, []string{"Login fixes"}, labelled(out, "name:"))
	assert.Equal(t, []string{"web"}, labelled(out, "project:"))
	assert.Equal(t, []string{string(engine.StatusDraft)}, labelled(out, "status:"))
	assert.Equal(t, []string{strconv.FormatInt(b.Version, 10)}, labelled(out, "version:"))
	assert.Equal(t, []string{engine.BranchName("Login fixes")}, labelled(out, "branch:"))

	lines := labelled(out, "task:")
	require.Len(t, lines, 3)

	for i, l := range lines {
		f := strings.Fields(l)
		assert.Equal(t, []string{strconv.Itoa(i + 1), string(engine.StatusDraft), tasks[i]}, f[:3], "each task in its place, with its mark and id")
		assert.True(t, strings.HasSuffix(l, storedTask(t, dir, tasks[i]).Title), l)
	}

	rows := listRows(t, cavuIn(t, dir, "batch", "list"))
	require.Len(t, rows, 2)
	assert.Equal(t, []string{id, "web", string(engine.StatusDraft)}, rows[0][:3])
	assert.Equal(t, []string{"0", "3"}, numbers.FindAllString(rows[0][3], -1), "none of three verified")
	assert.Equal(t, "Login fixes", rows[0][len(rows[0])-1])
	assert.Equal(t, elsewhere, rows[1][0])

	rows = listRows(t, cavuIn(t, dir, "batch", "list", "--project", "api"))
	require.Len(t, rows, 1)
	assert.Equal(t, elsewhere, rows[0][0])

	code, _, stderr := runCavu("batch", "list", "--project", "nope", "--data-dir", dir)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, `"nope"`)

	code, _, _ = runCavu("batch", "show", "99", "--data-dir", dir)
	assert.Equal(t, 1, code)
}

// underWay is a started batch of three of web's tasks: the first verified in
// the batch's pull request, the second stopped at a failed verify, the third
// waiting for its turn.
func underWay(t *testing.T, dir string) (id string, tasks []string, url string) {
	t.Helper()

	addTask(t, dir, "Elsewhere") // so no task's id is its place
	tasks = []string{addTask(t, dir, "Fix the login"), addTask(t, dir, "Add the logout"), addTask(t, dir, "Remember me")}
	id = strings.TrimSpace(cavuIn(t, dir, "batch", "add", "web", "--name", "Login fixes", "--tasks", strings.Join(tasks, ","), "--start"))
	url = "https://github.com/acme/web/pull/7"

	seedEvents(t, dir, tasks[0], nil, event(engine.TaskStarted, "engine", engine.TaskStartedPayload{Batch: "Login fixes"}),
		event(engine.RunStarted, "engine", engine.RunStartedPayload{Reason: "initial"}),
		event(engine.Exported, "runner", engine.ExportedPayload{HeadCommit: "head1"}),
		event(engine.Published, "runner", engine.PublishedPayload{Branch: "cavu/login-fixes", Head: "head1", Number: 7, URL: url, NodeID: "PR_7"}),
		event(engine.RunEnded, "engine", engine.RunEndedPayload{Outcome: "exported", KeptHome: true}))
	seedEvents(t, dir, tasks[1], nil, event(engine.TaskStarted, "engine", engine.TaskStartedPayload{Batch: "Login fixes"}),
		event(engine.RunStarted, "engine", engine.RunStartedPayload{Reason: "initial", Start: "head1"}),
		event(engine.Stopped, "engine", engine.StoppedPayload{Reason: engine.StopVerifyFailed, Explanation: "make test failed", Action: engine.ClearRetry}))

	return id, tasks, url
}

func TestBatchShowAStartedBatch(t *testing.T) {
	dir := webData(t)
	id, tasks, url := underWay(t, dir)

	out := cavuIn(t, dir, "batch", "show", id)

	assert.Equal(t, []string{string(engine.StatusBlocked)}, labelled(out, "status:"))

	lines := labelled(out, "task:")
	require.Len(t, lines, 3)

	for i, mark := range []engine.BatchMark{engine.MarkVerified, engine.BatchMark(engine.StatusBlocked), engine.MarkWaiting} {
		assert.Equal(t, []string{strconv.Itoa(i + 1), string(mark), tasks[i]}, strings.Fields(lines[i])[:3])
	}

	assert.Contains(t, lines[1], engine.StopVerifyFailed, "a stopped task's fact is its stop")

	needs := labelled(out, "needs:")
	require.Len(t, needs, 1)
	assert.Contains(t, needs[0], engine.ClearRetry)
	assert.True(t, names(needs[0], tasks[1]) && names(needs[0], "2"), "the need names the task and its place: %s", needs[0])

	pr := labelled(out, "pr:")
	require.Len(t, pr, 1)
	assert.Contains(t, pr[0], url)
	assert.Equal(t, []string{"1", "3"}, numbers.FindAllString(strings.Join(labelled(out, "holds:"), ""), -1), "one of three tasks in the pull request")
	assert.Equal(t, []string{"cavu/login-fixes"}, labelled(out, "branch:"))
	assert.Len(t, labelled(out, "cost (estimate):"), 1)
	assert.Len(t, labelled(out, "duration:"), 1)

	rows := listRows(t, cavuIn(t, dir, "batch", "list"))
	require.Len(t, rows, 1)
	assert.Equal(t, []string{id, "web", string(engine.StatusBlocked)}, rows[0][:3])
	assert.Equal(t, []string{"1", "3"}, numbers.FindAllString(rows[0][3], -1))
	assert.Contains(t, rows[0][4], engine.ClearRetry)
	assert.True(t, names(rows[0][4], tasks[1]), "the list names the task that needs a person")
}

// listRows splits a list's output into its rows' cells, the header left out.
func listRows(t *testing.T, out string) [][]string {
	t.Helper()

	lines := strings.Split(strings.TrimSpace(out), "\n")
	require.NotEmpty(t, lines)

	var rows [][]string

	for _, l := range lines[1:] {
		rows = append(rows, columns.Split(strings.TrimSpace(l), -1))
	}

	return rows
}

// columns separates a table's columns, which a tabwriter pads with two spaces at least.
var columns = regexp.MustCompile(`\s{2,}`)

func TestBatchAddRefusals(t *testing.T) {
	dir := webData(t)
	free := addTask(t, dir, "Free")
	started := addTask(t, dir, "Started")
	seedEvents(t, dir, started, nil, event(engine.TaskStarted, "user", struct{}{}))

	cavuIn(t, dir, "project", "add", "api", "--repo", repo, "--verify", "make test")
	other := strings.TrimSpace(cavuIn(t, dir, "task", "add", "api", "--title", "Elsewhere"))

	tests := []struct {
		name, title string
		tasks       []string
	}{
		{"a started task", "Batch", []string{free, started}},
		{"a task of another project", "Batch", []string{free, other}},
		{"a task twice", "Batch", []string{free, free}},
		{"no task", "Batch", nil},
		{"a blank name", " ", []string{free}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			want := engineSays(t, dir, func(ctx context.Context, l *engine.Loop, s *store.Store) error {
				_, err := l.CreateBatch(ctx, webID(ctx, s), tc.title, ids(t, tc.tasks...))

				return err
			})

			code, stdout, stderr := runCavu("batch", "add", "web", "--name", tc.title, "--tasks", strings.Join(tc.tasks, ","), "--data-dir", dir)

			assert.Equal(t, 1, code)
			assert.Empty(t, stdout)
			assert.Equal(t, want, stderr, "the engine's refusal as it words it")
			assert.Empty(t, storedBatches(t, dir))
		})
	}
}

func TestBatchAddStart(t *testing.T) {
	dir := webData(t)
	tasks := []string{addTask(t, dir, "One"), addTask(t, dir, "Two")}

	id := strings.TrimSpace(cavuIn(t, dir, "batch", "add", "web", "--name", "Both", "--tasks", strings.Join(tasks, ","), "--start"))
	assert.NotNil(t, storedBatch(t, dir, id).StartedAt)

	t.Run("refused", func(t *testing.T) {
		dir := webData(t)
		cavuIn(t, dir, "project", "set", "web", "--switch", "publish=off")
		task := addTask(t, dir, "One")
		draft := addBatch(t, dir, "Draft", task)

		want := engineSays(t, dir, func(ctx context.Context, l *engine.Loop, _ *store.Store) error {
			return l.StartBatch(ctx, taskID(t, draft), storedBatch(t, dir, draft).Version)
		})
		cavuIn(t, dir, "batch", "delete", draft)

		code, stdout, stderr := runCavu("batch", "add", "web", "--name", "Draft", "--tasks", task, "--start", "--data-dir", dir)

		assert.Equal(t, 1, code)
		assert.Empty(t, stdout, "no id is printed")
		assert.Equal(t, want, stderr)
		assert.Empty(t, storedBatches(t, dir), "a refused start makes no batch")
		assert.Zero(t, placeOf(t, dir, task).BatchID)
	})
}

func TestBatchEdit(t *testing.T) {
	dir := webData(t)
	a, b, c, d := addTask(t, dir, "A"), addTask(t, dir, "B"), addTask(t, dir, "C"), addTask(t, dir, "D")
	id := addBatch(t, dir, "Letters", a, b, c)
	before := storedBatch(t, dir, id).Version

	cavuIn(t, dir, "batch", "edit", id, "--name", "Some letters")
	assert.Equal(t, "Some letters", storedBatch(t, dir, id).Name)
	assert.Equal(t, ids(t, a, b, c), storedBatch(t, dir, id).Tasks, "a list not given stays")

	cavuIn(t, dir, "batch", "edit", id, "--tasks", strings.Join([]string{c, a, d}, ","))
	got := storedBatch(t, dir, id)
	assert.Equal(t, ids(t, c, a, d), got.Tasks, "the whole list, in order")
	assert.Equal(t, "Some letters", got.Name, "a name not given stays")
	assert.Greater(t, got.Version, before)
	assert.Zero(t, placeOf(t, dir, b).BatchID, "a task taken out is in no batch")

	cavuIn(t, dir, "batch", "start", id)

	want := engineSays(t, dir, func(ctx context.Context, l *engine.Loop, _ *store.Store) error {
		return l.EditBatch(ctx, taskID(t, id), storedBatch(t, dir, id).Version, engine.BatchEdit{Name: new("Renamed")})
	})

	code, _, stderr := runCavu("batch", "edit", id, "--name", "Renamed", "--data-dir", dir)
	assert.Equal(t, 1, code)
	assert.Equal(t, want, stderr)
	assert.Equal(t, "Some letters", storedBatch(t, dir, id).Name)
}

// A write from a version another write has moved past is refused, and the
// verb says to run it again.
func TestBatchWriteFromAChangedVersion(t *testing.T) {
	dir := webData(t)
	id := addBatch(t, dir, "Letters", addTask(t, dir, "A"))
	n := taskID(t, id)

	a, err := openApp(t.Context(), dir)
	require.NoError(t, err)

	defer a.close()

	l := a.actions()

	err = fromVersion(t.Context(), a, n, "edit", func(b store.Batch) error {
		require.NoError(t, l.EditBatch(t.Context(), n, b.Version, engine.BatchEdit{Name: new("Theirs")}), "a person's edit lands first")

		return l.EditBatch(t.Context(), n, b.Version, engine.BatchEdit{Name: new("Mine")})
	})

	require.ErrorIs(t, err, store.ErrConflict)
	assert.Contains(t, err.Error(), "cavu batch edit", "it names the verb to run again")
	assert.Equal(t, "Theirs", storedBatch(t, dir, id).Name)
}

func TestBatchStart(t *testing.T) {
	dir := webData(t)
	id := addBatch(t, dir, "Letters", addTask(t, dir, "A"))

	cavuIn(t, dir, "batch", "start", id)
	assert.NotNil(t, storedBatch(t, dir, id).StartedAt)

	want := engineSays(t, dir, func(ctx context.Context, l *engine.Loop, _ *store.Store) error {
		return l.StartBatch(ctx, taskID(t, id), storedBatch(t, dir, id).Version)
	})

	code, _, stderr := runCavu("batch", "start", id, "--data-dir", dir)
	assert.Equal(t, 1, code)
	assert.Equal(t, want, stderr)
}

func TestBatchDelete(t *testing.T) {
	dir := webData(t)
	tasks := []string{addTask(t, dir, "A"), addTask(t, dir, "B")}
	id := addBatch(t, dir, "Letters", tasks...)

	out := cavuIn(t, dir, "batch", "delete", id)

	assert.Empty(t, storedBatches(t, dir))

	for _, task := range tasks {
		assert.True(t, names(out, task), "the verb names each task it leaves as a draft: %s", out)
		assert.Zero(t, placeOf(t, dir, task).BatchID)
		assert.Equal(t, engine.StatusDraft, engine.StatusOf(engine.Reduce(storedEvents(t, dir, task))))
	}

	started := addBatch(t, dir, "Started", tasks...)
	cavuIn(t, dir, "batch", "start", started)

	want := engineSays(t, dir, func(ctx context.Context, l *engine.Loop, _ *store.Store) error {
		return l.DeleteBatch(ctx, taskID(t, started), storedBatch(t, dir, started).Version)
	})

	code, stdout, stderr := runCavu("batch", "delete", started, "--data-dir", dir)
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Equal(t, want, stderr)
	assert.Len(t, storedBatches(t, dir), 1, "the started batch stays")
}

// The task verbs print the engine's refusal of an action a task of a batch
// does not take on its own.
func TestTaskVerbsOnATaskOfABatch(t *testing.T) {
	dir := webData(t)
	tasks := []string{addTask(t, dir, "A"), addTask(t, dir, "B")}
	id := addBatch(t, dir, "Letters", tasks...)
	cavuIn(t, dir, "batch", "start", id)

	for _, tc := range []struct {
		verb string
		act  func(*engine.Loop, context.Context, int64) error
	}{
		{"cancel", (*engine.Loop).Cancel},
		{"done", (*engine.Loop).Done},
	} {
		t.Run(tc.verb, func(t *testing.T) {
			want := engineSays(t, dir, func(ctx context.Context, l *engine.Loop, _ *store.Store) error {
				return tc.act(l, ctx, taskID(t, tasks[1]))
			})
			before := storedEvents(t, dir, tasks[1])

			code, _, stderr := runCavu("task", tc.verb, tasks[1], "--data-dir", dir)

			assert.Equal(t, 1, code)
			assert.Equal(t, want, stderr)
			assert.Equal(t, before, storedEvents(t, dir, tasks[1]))
		})
	}
}

func TestBatchUsageErrors(t *testing.T) {
	dir := t.TempDir()

	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"batch"}, 2},
		{[]string{"batch", "frobnicate"}, 2},
		{[]string{"batch", "show"}, 2},
		{[]string{"batch", "show", "1", "extra", "--data-dir", dir}, 2},
		{[]string{"batch", "show", "x", "--data-dir", dir}, 1},
		{[]string{"batch", "add", "web", "--tasks", "1,x", "--data-dir", dir}, 1},
	} {
		code, _, _ := runCavu(tc.args...)

		assert.Equal(t, tc.code, code, tc.args)
	}

	for _, args := range [][]string{{"batch", "-h"}, {"batch", "show", "-h"}} {
		code, stdout, stderr := runCavu(args...)

		assert.Equal(t, 0, code, args)
		assert.NotEmpty(t, stdout, args)
		assert.Empty(t, stderr, args)
	}

	assert.True(t, slices.ContainsFunc(strings.Split(usageOf(), "\n"), func(l string) bool { return strings.HasPrefix(strings.TrimSpace(l), "batch ") }))
}

func usageOf() string {
	var b strings.Builder

	usage(&b)

	return b.String()
}
