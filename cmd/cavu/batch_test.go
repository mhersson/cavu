package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

func TestBatchShowReportsOnlyKnownCosts(t *testing.T) {
	dir := webData(t)
	id, tasks, _ := underWay(t, dir)
	seedEvents(t, dir, tasks[0], []store.Usage{{Source: "subscription", Model: "model-a", Input: 10}},
		event(engine.SessionCut, "runner", engine.SessionCutPayload{CostMissing: true}))

	cost := labelled(cavuIn(t, dir, "batch", "show", id), "cost (estimate):")
	require.Len(t, cost, 1)
	assert.NotContains(t, cost[0], "$")

	seedEvents(t, dir, tasks[1], []store.Usage{{Source: "proxy", Model: "model-b", CostEstimateUSD: 0.25}},
		event(engine.SessionEnded, "runner", engine.SessionEndedPayload{Outcome: engine.OutcomeDone}))
	cost = labelled(cavuIn(t, dir, "batch", "show", id), "cost (estimate):")
	require.Len(t, cost, 1)
	assert.Contains(t, cost[0], "$0.2500")
	assert.Equal(t, []string{"0", "2500", "1"}, numbers.FindAllString(cost[0], -1))
}

func TestBatchShowAStartedBatch(t *testing.T) {
	dir := webData(t)
	id, tasks, url := spreadUnderWay(t, dir)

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
				_, err := l.CreateBatch(ctx, webID(ctx, s), tc.title, ids(t, tc.tasks...), false)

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
		before := storedEvents(t, dir, task)

		code, stdout, stderr := runCavu("batch", "add", "web", "--name", "Draft", "--tasks", task, "--start", "--data-dir", dir)

		assert.Equal(t, 1, code)
		assert.Empty(t, stdout, "no id is printed")
		assert.Equal(t, want, stderr)
		assert.Empty(t, storedBatches(t, dir), "a refused start makes no batch")
		assert.Zero(t, placeOf(t, dir, task).BatchID)
		assert.Equal(t, before, storedEvents(t, dir, task), "nor records anything on its tasks")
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
	addTask(t, dir, "Elsewhere") // so no task's id is the batch's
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

// spreadUnderWay is underWay's batch, with tasks before it so that no task's
// id is a count a verb's line holds.
func spreadUnderWay(t *testing.T, dir string) (id string, tasks []string, url string) {
	t.Helper()

	for range 4 {
		addTask(t, dir, "Elsewhere")
	}

	return underWay(t, dir)
}

func statusOf(t *testing.T, dir, id string) engine.Status {
	t.Helper()

	return engine.StatusOf(engine.Reduce(storedEvents(t, dir, id)))
}

func TestBatchSkip(t *testing.T) {
	dir := webData(t)
	id, tasks, _ := spreadUnderWay(t, dir)

	out := cavuIn(t, dir, "batch", "skip", id)

	assert.Equal(t, ids(t, tasks[0], tasks[2]), storedBatch(t, dir, id).Tasks, "the stopped task is out")
	assert.Equal(t, engine.StatusCancelled, statusOf(t, dir, tasks[1]))
	assert.Zero(t, placeOf(t, dir, tasks[1]).BatchID)
	assert.True(t, names(out, tasks[1]), "the verb names the task it skipped: %s", out)
	assert.False(t, names(out, tasks[0]) || names(out, tasks[2]), "and no task it left as it was: %s", out)

	want := engineSays(t, dir, func(ctx context.Context, l *engine.Loop, _ *store.Store) error {
		return l.SkipBatchTask(ctx, taskID(t, id), storedBatch(t, dir, id).Version)
	})

	code, stdout, stderr := runCavu("batch", "skip", id, "--data-dir", dir)
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Equal(t, want, stderr, "the next task does not wait for a person")
}

func TestBatchFinish(t *testing.T) {
	dir := webData(t)
	id, tasks, _ := spreadUnderWay(t, dir)

	out := cavuIn(t, dir, "batch", "finish", id)

	b := storedBatch(t, dir, id)
	assert.Equal(t, ids(t, tasks[0]), b.Tasks, "the batch keeps what was verified")
	assert.NotNil(t, b.FinishedAt)
	assert.Equal(t, engine.StatusCancelled, statusOf(t, dir, tasks[1]), "the stopped task")
	assert.Equal(t, engine.StatusDraft, statusOf(t, dir, tasks[2]), "the task behind it")

	for _, task := range tasks[1:] {
		assert.Zero(t, placeOf(t, dir, task).BatchID)
		assert.True(t, names(out, task), "the verb names each task it took out: %s", out)
	}

	assert.False(t, names(out, tasks[0]), "and not the one it kept: %s", out)
	assert.True(t, names(out, "3"), "it counts the three tasks the batch held: %s", out)

	want := engineSays(t, dir, func(ctx context.Context, l *engine.Loop, _ *store.Store) error {
		return l.FinishBatch(ctx, taskID(t, id), storedBatch(t, dir, id).Version)
	})

	code, stdout, stderr := runCavu("batch", "finish", id, "--data-dir", dir)
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Equal(t, want, stderr, "the batch is complete")
}

func TestBatchCancel(t *testing.T) {
	dir := webData(t)
	id, tasks, url := spreadUnderWay(t, dir)

	out := cavuIn(t, dir, "batch", "cancel", id)

	b := storedBatch(t, dir, id)
	assert.NotNil(t, b.CancelledAt)
	assert.NotNil(t, b.EndedAt)
	assert.Equal(t, ids(t, tasks[0], tasks[1]), b.Tasks, "the tasks that started stay")
	assert.Equal(t, engine.StatusCancelled, statusOf(t, dir, tasks[0]))
	assert.Equal(t, engine.StatusCancelled, statusOf(t, dir, tasks[1]))
	assert.Equal(t, engine.StatusDraft, statusOf(t, dir, tasks[2]))
	assert.Zero(t, placeOf(t, dir, tasks[2]).BatchID)

	assert.Contains(t, out, url, "the pull request it leaves open")

	for _, task := range tasks {
		assert.True(t, names(strings.ReplaceAll(out, url, ""), task), "the verb names each task it cancelled or left a draft: %s", out)
	}

	want := engineSays(t, dir, func(ctx context.Context, l *engine.Loop, _ *store.Store) error {
		return l.CancelBatch(ctx, taskID(t, id), storedBatch(t, dir, id).Version)
	})

	code, stdout, stderr := runCavu("batch", "cancel", id, "--data-dir", dir)
	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Equal(t, want, stderr, "the batch has ended")

	code, _, _ = runCavu("batch", "run", id, "--data-dir", dir)
	assert.Equal(t, 3, code, "batch run ends at once at a cancelled batch")
}

// A batch that has not started takes none of the three, and the verb writes nothing.
func TestBatchActionsOnADraftBatch(t *testing.T) {
	dir := webData(t)
	id := addBatch(t, dir, "Letters", addTask(t, dir, "A"), addTask(t, dir, "B"))
	n := taskID(t, id)

	for _, tc := range []struct {
		verb string
		act  func(*engine.Loop, context.Context, int64, int64) error
	}{
		{"skip", (*engine.Loop).SkipBatchTask},
		{"finish", (*engine.Loop).FinishBatch},
		{"cancel", (*engine.Loop).CancelBatch},
	} {
		t.Run(tc.verb, func(t *testing.T) {
			before := storedBatch(t, dir, id)
			want := engineSays(t, dir, func(ctx context.Context, l *engine.Loop, _ *store.Store) error {
				return tc.act(l, ctx, n, before.Version)
			})

			code, stdout, stderr := runCavu("batch", tc.verb, id, "--data-dir", dir)

			assert.Equal(t, 1, code)
			assert.Empty(t, stdout)
			assert.Equal(t, want, stderr)
			assert.Equal(t, before, storedBatch(t, dir, id))
		})
	}
}

// The three verbs take no lock and ask for no runtime, so they act beside a server.
func TestBatchActionsBesideAServer(t *testing.T) {
	dir := webData(t)
	id, _, _ := underWay(t, dir)
	holdLock(t, dir, "serve")
	refuseRuntime(t)

	cavuIn(t, dir, "batch", "cancel", id)

	assert.NotNil(t, storedBatch(t, dir, id).EndedAt)
}

// A finish from another terminal while batch run drives a session: the verb
// that drives cuts it at its next pass, with no word from the verb that wrote.
func TestBatchFinishCutsARunningSession(t *testing.T) {
	dir, id, tasks, fake := batchRunSetup(t, 3)

	var works atomic.Int32

	fake.runner.duringWork = func(ctx context.Context) {
		if works.Add(1) != 2 {
			return
		}

		// This runs on the scheduler's goroutine, where a failure must not stop it.
		code, _, stderr := runCavu("batch", "finish", id, "--data-dir", dir)
		assert.Equal(t, 0, code, stderr)

		select {
		case <-ctx.Done():
		case <-time.After(within):
			t.Error("the session ran on after the finish")
		}
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	out, done := batchInBackground(ctx, "run", id, "--data-dir", dir)

	require.Equal(t, 0, exitCodeOf(t, done), out.String())
	assert.Equal(t, ids(t, tasks[0]), storedBatch(t, dir, id).Tasks)
	assert.Equal(t, engine.StatusCancelled, statusOf(t, dir, tasks[1]), "the running task")
	assert.False(t, engine.Reduce(storedEvents(t, dir, tasks[2])).Started, "the task behind it")
	assert.Contains(t, out.String(), prURL, "batch run ends at the complete batch")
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
		{[]string{"batch", "run"}, 2},
		{[]string{"batch", "run", "99", "--data-dir", dir}, 1},
		{[]string{"batch", "skip"}, 2},
		{[]string{"batch", "finish"}, 2},
		{[]string{"batch", "cancel"}, 2},
		{[]string{"batch", "cancel", "99", "--data-dir", dir}, 1},
	} {
		code, _, _ := runCavu(tc.args...)

		assert.Equal(t, tc.code, code, tc.args)
	}

	for _, args := range [][]string{{"batch", "-h"}, {"batch", "show", "-h"}, {"batch", "run", "-h"}} {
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

// prURL is the batch's pull request the fake runner opens.
const prURL = "https://github.com/acme/web/pull/7"

// batchRunSetup is a data directory whose project web has a passed baseline
// and publishes, n of its draft tasks in a draft batch, and a fake runtime
// whose runner finishes each session with a change, opens the batch's pull
// request and sees it open at the batch's head.
func batchRunSetup(t *testing.T, n int) (dir, id string, tasks []string, fake *fakeRuntime) {
	t.Helper()

	dir, fake = checkSetup(t, "--verify", "make test")
	storeBaseline(t, dir, "web")
	// The fake answers every session alike, so the readiness turn is off.
	cavuIn(t, dir, "project", "set", "web", "--switch", "readiness=off")

	fake.runner.work = engine.WorkResult{Outcome: engine.OutcomeDone, Changed: true, HeadCommit: "head456", Title: "Fix the login"}
	fake.runner.published = engine.PublishResult{Branch: "cavu/login-fixes", Head: "head456", Number: 7, URL: prURL, NodeID: "PR_7"}
	fake.runner.observed = &engine.Observation{State: engine.PROpen, Draft: true, Head: "head456"}

	addTask(t, dir, "Elsewhere") // a plain draft, and no task's id is its place

	for i := range n {
		tasks = append(tasks, addTask(t, dir, fmt.Sprintf("Step %c of the login", 'A'+i)))
	}

	return dir, addBatch(t, dir, "Login fixes", tasks...), tasks, fake
}

// batchInBackground runs the batch verb with args until it returns or ctx ends.
func batchInBackground(ctx context.Context, args ...string) (*syncBuffer, <-chan error) {
	out, done := &syncBuffer{}, make(chan error, 1)

	go func() { done <- runBatch(ctx, args, nil, out, io.Discard) }()

	return out, done
}

// followed checks that out begins with each task in turn: a line naming its
// title, then its events from the newest action of a person on, as task run
// prints them, at least up to the first that ends its run or stops it. It
// returns the lines after them.
func followed(t *testing.T, dir, out string, tasks []string) (tail []string) {
	t.Helper()

	lines := slices.DeleteFunc(strings.Split(strings.TrimSpace(out), "\n"), func(l string) bool {
		f := strings.Fields(l)

		return len(f) > 1 && f[1] == "wait"
	})

	for _, task := range tasks {
		require.NotEmpty(t, lines, out)
		require.Contains(t, lines[0], storedTask(t, dir, task).Title, "a line names the task the batch moves to")

		lines = lines[1:]
		events := storedEvents(t, dir, task)

		for i, e := range slices.Backward(events) {
			if e.Actor == "user" {
				events = events[i:]

				break
			}
		}

		rests := slices.IndexFunc(events, func(e store.Event) bool { return e.Type == engine.RunEnded || e.Type == engine.Stopped })
		require.GreaterOrEqual(t, rests, 0, "task %s ran", task)

		printed := 0
		for printed < len(events) && printed < len(lines) && lines[printed] == eventLine(events[printed]) {
			printed++
		}

		require.Greater(t, printed, rests, "task %s's events are printed as they are stored:\n%s", task, out)

		lines = lines[printed:]
	}

	return lines
}

func TestBatchRunToAStopAndOn(t *testing.T) {
	dir, id, tasks, fake := batchRunSetup(t, 3)
	question := "Which API version?"
	fake.runner.works = map[int64]engine.WorkResult{taskID(t, tasks[1]): {Outcome: engine.OutcomeBlocked, Questions: []string{question}}}

	code, stdout, stderr := runCavu("batch", "run", id, "--data-dir", dir)

	require.Equal(t, 3, code, stderr)
	assert.NotNil(t, storedBatch(t, dir, id).StartedAt, "the verb starts a draft batch")

	tail := strings.Join(followed(t, dir, stdout, tasks[:2]), "\n")
	assert.Equal(t, []string{string(engine.StatusBlocked)}, labelled(tail, "status:"))
	assert.Equal(t, []string{engine.StopQuestion}, labelled(tail, "stop:"), "the stopped task's stop")
	assert.Equal(t, []string{question}, labelled(tail, "asked:"))
	assert.Contains(t, tail, "cavu task answer "+tasks[1], "the verb that clears the stop")
	assert.Contains(t, tail, "cavu batch run "+id, "and the verb that carries on")
	assert.True(t, engine.Reduce(storedEvents(t, dir, tasks[0])).Verified)
	assert.False(t, engine.Reduce(storedEvents(t, dir, tasks[2])).Started, "the batch holds at its stop")
	assert.Empty(t, fake.runner.looked, "no look at the pull request while the first task rests and the second runs")

	fake.runner.works = nil

	code, _, stderr = withStdin("The second.", "task", "answer", tasks[1], "--data-dir", dir)
	require.Equal(t, 0, code, stderr)

	code, stdout, stderr = runCavu("batch", "run", id, "--data-dir", dir)

	require.Equal(t, 0, code, stderr)

	tail = strings.Join(followed(t, dir, stdout, tasks[1:]), "\n")
	assert.Contains(t, tail, prURL)
	assert.Len(t, labelled(tail, "wait:"), 1, "the batch waits for what its watcher's watch waits for")
	assert.Contains(t, tail, "cavu serve", "the server takes the pull request from here")
	assert.Equal(t, []string{"3", "3"}, numbers.FindAllString(strings.Join(labelled(tail, "holds:"), ""), -1))

	for _, task := range tasks {
		assert.True(t, engine.Reduce(storedEvents(t, dir, task)).Verified, "task %s", task)
	}

	assert.Equal(t, ids(t, tasks[1], tasks[2]), fake.runner.looked, "the only looks are each later task's before its publish")
	assert.Equal(t, 3, strings.Count(fmt.Sprint(fake.runner.actions), string(engine.KindPublish)))
	assert.NoError(t, fake.runner.releases[len(fake.runner.releases)-1].ctxErr, "the verb waits for the last release")
}

// Where the batch needs a person, batch run's last line names the batch's own
// verbs the batch can take there, and no other.
func TestBatchRunNamesTheBatchsWaysOut(t *testing.T) {
	for _, tc := range []struct {
		name  string
		stops int // the task that stops, from 0
		ways  map[string]bool
	}{
		{"at the first task", 0, map[string]bool{"skip": true, "finish": false, "cancel": true}},
		{"at the last task", 1, map[string]bool{"skip": false, "finish": true, "cancel": true}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir, id, tasks, fake := batchRunSetup(t, 2)
			fake.runner.works = map[int64]engine.WorkResult{taskID(t, tasks[tc.stops]): {Outcome: engine.OutcomeBlocked, Questions: []string{"Which one?"}}}

			code, stdout, stderr := runCavu("batch", "run", id, "--data-dir", dir)
			require.Equal(t, 3, code, stderr)

			tail := strings.Join(followed(t, dir, stdout, tasks[:tc.stops+1]), "\n")
			assert.Contains(t, tail, "cavu task answer "+tasks[tc.stops])

			for verb, can := range tc.ways {
				assert.Equal(t, can, strings.Contains(tail, "cavu batch "+verb+" "+id), "cavu batch %s:\n%s", verb, tail)
			}
		})
	}
}

// A task that joins the batch while it runs is run in its turn, and one taken
// out is not.
func TestBatchRunFollowsTheList(t *testing.T) {
	dir, id, tasks, fake := batchRunSetup(t, 2)
	joins := addTask(t, dir, "Joins while it runs")

	var once sync.Once

	fake.runner.duringWork = func(context.Context) {
		once.Do(func() {
			// This runs on the scheduler's goroutine, where a failure must not stop it.
			code, _, stderr := runCavu("batch", "edit", id, "--tasks", tasks[0]+","+joins, "--data-dir", dir)
			assert.Equal(t, 0, code, stderr)
		})
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	out, done := batchInBackground(ctx, "run", id, "--data-dir", dir)

	require.Equal(t, 0, exitCodeOf(t, done), out.String())
	followed(t, dir, out.String(), []string{tasks[0], joins})
	assert.True(t, engine.Reduce(storedEvents(t, dir, joins)).Verified)
	assert.False(t, engine.Reduce(storedEvents(t, dir, tasks[1])).Started, "a task taken out is not run")
}

// The verb's scheduler runs no task but the batch's: neither a plain task that
// waits for a slot nor another started batch's.
func TestBatchRunRunsOnlyItsTasks(t *testing.T) {
	dir, id, tasks, _ := batchRunSetup(t, 1)
	plain := strings.TrimSpace(cavuIn(t, dir, "task", "add", "web", "--title", "Plain", "--start"))
	other := addTask(t, dir, "Another batch's")
	cavuIn(t, dir, "batch", "add", "web", "--name", "Another", "--tasks", other, "--start")

	cavuIn(t, dir, "batch", "run", id)

	assert.True(t, engine.Reduce(storedEvents(t, dir, tasks[0])).Verified)
	assert.False(t, slices.ContainsFunc(storedEvents(t, dir, plain), func(e store.Event) bool { return e.Type == engine.RunStarted }),
		"the plain task is not run")
	assert.False(t, engine.Reduce(storedEvents(t, dir, other)).Started, "the other batch's task is not started")
}

// A look before a publish that fails, as with GitHub down, is a stop the
// engine retries by itself: the verb says why it waits and does not end.
func TestBatchRunOutlivesAFailedLook(t *testing.T) {
	dir, id, tasks, fake := batchRunSetup(t, 2)
	fake.runner.observed = nil

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	out, done := batchInBackground(ctx, "run", id, "--data-dir", dir)

	require.Eventually(t, func() bool { return len(waitReasons(out.String())) > 0 }, within, time.Millisecond, out.String())

	s, ok := newest[engine.StoppedPayload](storedEvents(t, dir, tasks[1]), engine.Stopped)
	require.True(t, ok, "the second task stopped at its look")
	assert.Equal(t, engine.StopSandbox, s.Reason)

	select {
	case err := <-done:
		require.FailNow(t, "the verb ended at a stop the engine retries", "%v\n%s", err, out.String())
	case <-time.After(10 * pollEvery):
	}

	cancel()
	assert.Equal(t, 130, exitCodeOf(t, done))
}

// The server drives and the verb follows. The tasks' runs land at once, so the
// verb meets a task that was current and verified between two of its reads.
func TestBatchRunFollowsUnderAServer(t *testing.T) {
	dir, id, tasks, _ := batchRunSetup(t, 3)
	server := holdLock(t, dir, "serve")
	refuseRuntime(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	out, done := batchInBackground(ctx, "run", id, "--data-dir", dir)

	require.Eventually(t, func() bool {
		b, err := server.store.Batch(ctx, taskID(t, id))

		return err == nil && b.StartedAt != nil
	}, within, time.Millisecond, "the verb starts the batch")

	for _, task := range tasks {
		_, err := server.store.Append(ctx, taskID(t, task), -1, []store.Event{
			event(engine.TaskStarted, "engine", engine.TaskStartedPayload{Batch: "Login fixes"}),
			event(engine.RunStarted, "engine", engine.RunStartedPayload{Reason: "initial"}),
			event(engine.Exported, "runner", engine.ExportedPayload{HeadCommit: "head456"}),
			event(engine.Published, "runner", engine.PublishedPayload{Branch: "cavu/login-fixes", Head: "head456", Number: 7, URL: prURL, NodeID: "PR_7"}),
			event(engine.RunEnded, "engine", engine.RunEndedPayload{Outcome: "exported", KeptHome: true}),
		}, nil)
		require.NoError(t, err)
	}

	require.Equal(t, 0, exitCodeOf(t, done), out.String())
	assert.Contains(t, strings.Join(followed(t, dir, out.String(), tasks), "\n"), prURL)
}

// On a batch whose tasks are all verified the verb returns at once: it takes
// no lock, asks for no runtime and records nothing.
func TestBatchRunReturnsAtACompleteBatch(t *testing.T) {
	dir, id, tasks, _ := batchRunSetup(t, 1)
	cavuIn(t, dir, "batch", "start", id)
	seedEvents(t, dir, tasks[0], nil, event(engine.TaskStarted, "engine", engine.TaskStartedPayload{Batch: "Login fixes"}),
		event(engine.RunStarted, "engine", engine.RunStartedPayload{Reason: "initial"}),
		event(engine.Exported, "runner", engine.ExportedPayload{HeadCommit: "head456"}),
		event(engine.Published, "runner", engine.PublishedPayload{Branch: "cavu/login-fixes", Head: "head456", Number: 7, URL: prURL, NodeID: "PR_7"}),
		event(engine.RunEnded, "engine", engine.RunEndedPayload{Outcome: "exported", KeptHome: true}))

	refuseRuntime(t)
	before := storedEvents(t, dir, tasks[0])

	code, stdout, stderr := runCavu("batch", "run", id, "--data-dir", dir)

	assert.Equal(t, 0, code, stderr)
	assert.Contains(t, stdout, prURL)
	assert.Equal(t, before, storedEvents(t, dir, tasks[0]), "no event is recorded")
	assert.NoFileExists(t, filepath.Join(dir, "lock"), "no lock is taken")
}

func TestBatchRunRefusesAStartTheBatchCannotTake(t *testing.T) {
	dir, id, _, fake := batchRunSetup(t, 2)
	cavuIn(t, dir, "project", "set", "web", "--switch", "publish=off")

	want := engineSays(t, dir, func(ctx context.Context, l *engine.Loop, _ *store.Store) error {
		return l.StartBatch(ctx, taskID(t, id), storedBatch(t, dir, id).Version)
	})

	code, stdout, stderr := runCavu("batch", "run", id, "--data-dir", dir)

	assert.Equal(t, 1, code)
	assert.Empty(t, stdout)
	assert.Equal(t, want, stderr)
	assert.Nil(t, storedBatch(t, dir, id).StartedAt)
	assert.Empty(t, fake.runner.actions, "no container starts")
}

func TestBatchRunInterruptExits130(t *testing.T) {
	dir, id, tasks, fake := batchRunSetup(t, 2)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	fake.runner.duringWork = func(context.Context) { cancel() } // as Ctrl-C cancels run's context

	var errOut strings.Builder

	err := runBatch(ctx, []string{"run", id, "--data-dir", dir}, nil, io.Discard, &errOut)

	ee, ok := errors.AsType[exitError](err)
	require.True(t, ok, err)
	assert.Equal(t, 130, ee.code)
	assert.Contains(t, errOut.String(), "cavu batch run "+id, "the verb that carries on")

	facts := engine.Reduce(storedEvents(t, dir, tasks[0]))
	assert.Nil(t, facts.OpenStop, "an interrupt is no stop: the cut session is redone")
	assert.True(t, facts.RunOpen)
}

func TestTaskRunRefusesATaskOfABatch(t *testing.T) {
	dir, id, tasks, fake := batchRunSetup(t, 2)

	assert.Contains(t, refusedRun(t, dir, tasks[0], fake), "cavu batch run "+id, "a draft batch's task")

	cavuIn(t, dir, "batch", "start", id)
	seedEvents(t, dir, tasks[0], nil, event(engine.TaskStarted, "engine", engine.TaskStartedPayload{Batch: "Login fixes"}))

	assert.Contains(t, refusedRun(t, dir, tasks[0], fake), "cavu batch run "+id, "a started task of a started batch")
}

// A scheduler that admits one plain task starts no task of a batch.
func TestUnrelatedTaskRunStartsNoTaskOfABatch(t *testing.T) {
	dir, id, tasks, _ := batchRunSetup(t, 2)
	cavuIn(t, dir, "batch", "start", id)
	// The plain task rests at its export; a started batch's tasks publish whatever the switch says.
	cavuIn(t, dir, "project", "set", "web", "--switch", "publish=off")

	plain := addTask(t, dir, "Plain")
	cavuIn(t, dir, "task", "run", plain)

	assert.True(t, engine.Reduce(storedEvents(t, dir, plain)).Exported)

	for _, task := range tasks {
		assert.False(t, engine.Reduce(storedEvents(t, dir, task)).Started, "task %s", task)
	}
}
