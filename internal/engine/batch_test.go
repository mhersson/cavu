package engine_test

import (
	"context"
	"encoding/json"
	"errors"
	"maps"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Verified is something that happened to a task: its first run's end after a
// publish of its export sets it, and nothing but a restore takes it back.
func TestVerifiedIsALatch(t *testing.T) {
	published := publishedTask()
	fixRun := ev(engine.RunStarted, `{"reason":"ci_fix","head":"def456"}`)
	fixStop := ev(engine.Stopped, `{"reason":"verify_failed","explanation":"Verify failed.","action":"retry"}`)
	cancelled := []store.Event{
		ev(engine.HumanCancelled, ""), ev(engine.Stopped, `{"reason":"cancelled","explanation":"Cancelled.","action":"none"}`),
	}

	tests := []struct {
		name     string
		events   []store.Event
		verified bool
		status   engine.Status
	}{
		{"published, its run still open", published[:len(published)-1], false, engine.StatusInReview},
		{"its run ended", published, true, engine.StatusInReview},
		{"a fix run", slices.Concat(published, []store.Event{fixRun}), true, engine.StatusRunning},
		{
			"a stop inside the fix run",
			slices.Concat(published, []store.Event{fixRun, firstSession, doneChanged, verifying, verifyFailed, fixStop}),
			true, engine.StatusBlocked,
		},
		{
			"the fix run's end",
			slices.Concat(published, []store.Event{fixRun, ev(engine.RunEnded, `{"outcome":"finished","kept_home":true}`)}),
			true, engine.StatusInReview,
		},
		{
			"a take-back",
			slices.Concat(published, []store.Event{
				ev(engine.Stopped, `{"reason":"taken_over","explanation":"Taken over.","action":"retry"}`), retried,
				observed(engine.Observation{State: engine.PROpen, Head: "aaa111"}),
			}),
			true, engine.StatusInReview,
		},
		{"cancelled", slices.Concat(published, cancelled), true, engine.StatusCancelled},
		{
			"restored",
			slices.Concat(published, cancelled, []store.Event{ev(engine.HumanRestored, ""), ev(engine.HomeRemoved, `{}`)}),
			false, engine.StatusDraft,
		},
		{
			"exported and ended with no publish",
			preparedRun(firstSession, doneChanged, verifying, verifyPassed, ev(engine.Exported, `{"head_commit":"def456"}`),
				ev(engine.RunEnded, `{"outcome":"exported"}`)),
			false, engine.StatusInReview,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			f := engine.Reduce(tc.events)
			assert.Equal(t, tc.verified, f.Verified)
			assert.Equal(t, tc.status, engine.StatusOf(f))
		})
	}

	t.Run("a take-back moves the head and keeps the task verified", func(t *testing.T) {
		f := engine.Reduce(tests[5].events)
		require.NotNil(t, f.PR)
		assert.Equal(t, "aaa111", f.PR.Head)
	})
}

// The facts of a task of a batch in each of its states.
var (
	waitingFacts = engine.Facts{}
	queuedFacts  = engine.Facts{Started: true}
	stoppedFacts = engine.Facts{Started: true, RunOpen: true, OpenStop: &engine.StopFact{Reason: engine.StopVerifyFailed, Action: engine.ClearRetry}}
)

func verifiedFacts(head string) engine.Facts {
	return engine.Facts{
		Started: true, Verified: true,
		PR: &engine.PRFact{Number: 12, URL: "https://github.com/acme/web/pull/12", Branch: "cavu/tab-bar", Head: head, Heads: []string{head}},
	}
}

func withFacts(f engine.Facts, mutate func(*engine.Facts)) engine.Facts {
	pr := *f.PR
	f.PR = &pr
	mutate(&f)

	return f
}

func batchOf(n int, mutate func(*store.Batch)) store.Batch {
	b := store.Batch{ID: 3, ProjectID: 1, Name: "Tab bar", Version: 4, CreatedAt: now}
	for i := range n {
		b.Tasks = append(b.Tasks, int64(10+i))
	}

	if mutate != nil {
		mutate(&b)
	}

	return b
}

func started(b *store.Batch) { b.StartedAt = new(now) }

type batchStateCase struct {
	name     string
	batch    store.Batch
	facts    []engine.Facts
	status   engine.Status
	current  int
	complete bool
	watcher  int
	head     string // of the batch's pull request, "" for none
}

func batchStateCases() []batchStateCase {
	fixing := withFacts(verifiedFacts("ccc333"), func(f *engine.Facts) { f.RunOpen = true })
	fixStopped := withFacts(fixing, func(f *engine.Facts) { f.OpenStop = stoppedFacts.OpenStop })
	merged := withFacts(verifiedFacts("bbb222"), func(f *engine.Facts) { f.Merged = true })
	closed := withFacts(verifiedFacts("bbb222"), func(f *engine.Facts) { f.Cancelled = true })
	v1, v2, v3 := verifiedFacts("aaa111"), verifiedFacts("bbb222"), verifiedFacts("ccc333")

	return []batchStateCase{
		{"a draft", batchOf(3, nil), []engine.Facts{waitingFacts, waitingFacts, waitingFacts}, engine.StatusDraft, 0, false, -1, ""},
		{"started, its first task not yet started", batchOf(2, started), []engine.Facts{waitingFacts, waitingFacts}, engine.StatusRunning, 0, false, -1, ""},
		{
			"running, its current task waiting for a slot", batchOf(3, started),
			[]engine.Facts{v1, queuedFacts, waitingFacts},
			engine.StatusRunning, 1, false, 0, "aaa111",
		},
		{"blocked", batchOf(3, started), []engine.Facts{v1, stoppedFacts, waitingFacts}, engine.StatusBlocked, 1, false, 0, "aaa111"},
		{"complete and in review", batchOf(3, started), []engine.Facts{v1, v2, v3}, engine.StatusInReview, -1, true, 2, "ccc333"},
		{"complete, its watcher in a fix run", batchOf(3, started), []engine.Facts{v1, v2, fixing}, engine.StatusRunning, -1, true, 2, "ccc333"},
		{"complete, its watcher stopped in its fix run", batchOf(3, started), []engine.Facts{v1, v2, fixStopped}, engine.StatusBlocked, -1, true, 2, "ccc333"},
		{
			"finished early", batchOf(3, func(b *store.Batch) { started(b); b.FinishedAt = new(now) }),
			[]engine.Facts{v1, v2, waitingFacts},
			engine.StatusInReview, -1, true, 1, "bbb222",
		},
		{
			"cancelled", batchOf(2, func(b *store.Batch) { started(b); b.CancelledAt, b.EndedAt = new(now), new(now) }),
			[]engine.Facts{v1, stoppedFacts},
			engine.StatusCancelled, 1, false, 0, "aaa111",
		},
		{"done", batchOf(2, started), []engine.Facts{withFacts(v1, func(f *engine.Facts) { f.Merged = true }), merged}, engine.StatusDone, -1, true, 1, "bbb222"},
		{"merged as seen by one task", batchOf(3, started), []engine.Facts{v1, merged, queuedFacts}, engine.StatusDone, 2, false, 1, "bbb222"},
		{"closed as seen by one task", batchOf(3, started), []engine.Facts{v1, closed, queuedFacts}, engine.StatusCancelled, 2, false, 1, "bbb222"},
	}
}

func TestBatchState(t *testing.T) {
	for _, tc := range batchStateCases() {
		t.Run(tc.name, func(t *testing.T) {
			s := engine.BatchStateOf(tc.batch, tc.facts)

			assert.Equal(t, tc.status, s.Status)
			assert.Equal(t, tc.current, s.Current, "the current task")
			assert.Equal(t, tc.complete, s.Complete)
			assert.Equal(t, tc.watcher, s.Watcher, "the watcher")

			verified := make([]bool, len(tc.facts))
			for i, f := range tc.facts {
				verified[i] = f.Verified
			}

			assert.Equal(t, verified, s.Verified)

			if tc.head == "" {
				assert.Nil(t, s.PR)

				return
			}

			require.NotNil(t, s.PR)
			assert.Equal(t, 12, s.PR.Number)
			assert.Equal(t, "cavu/tab-bar", s.PR.Branch)
			assert.Equal(t, tc.head, s.PR.Head)
		})
	}
}

// The batch's text is the one recorded last, by its event, so an older task's
// write that lands after a newer one makes the text due again on the newest
// verified task; in the order of the writes the text is due as it always was.
func TestBatchTextRecordedLast(t *testing.T) {
	text := func(f engine.Facts, id int64, tasks int, complete bool) engine.Facts {
		return withFacts(f, func(f *engine.Facts) {
			f.Described, f.DescribedEventID = engine.DescribedPayload{Tasks: tasks, Complete: complete}, id
		})
	}
	ready := func(f engine.Facts) engine.Facts {
		return withFacts(f, func(f *engine.Facts) { f.PR.MarkedReady = true })
	}
	v1, v2, v3 := text(verifiedFacts("aaa111"), 5, 1, false), verifiedFacts("bbb222"), verifiedFacts("ccc333")

	for _, tc := range []struct {
		name  string
		batch store.Batch
		facts []engine.Facts
		want  engine.DescribedPayload // what the batch's text covers
		due   bool
	}{
		{
			"under way, a text for each task in turn", batchOf(4, started),
			[]engine.Facts{v1, text(v2, 9, 2, false), text(v3, 14, 3, false), queuedFacts},
			engine.DescribedPayload{Tasks: 3},
			false,
		},
		{
			"under way, the newest task's text not yet written", batchOf(4, started),
			[]engine.Facts{v1, text(v2, 9, 2, false), v3, queuedFacts},
			engine.DescribedPayload{Tasks: 2},
			true,
		},
		{
			"under way, an older task's text recorded after the newest's", batchOf(4, started),
			[]engine.Facts{v1, text(v2, 16, 2, false), text(v3, 14, 3, false), queuedFacts},
			engine.DescribedPayload{Tasks: 2},
			true,
		},
		{
			"complete, its text saying so", batchOf(3, started),
			[]engine.Facts{v1, text(v2, 9, 2, false), text(v3, 14, 3, true)},
			engine.DescribedPayload{Tasks: 3, Complete: true},
			false,
		},
		{
			"complete, an older task's text recorded after the complete one", batchOf(3, started),
			[]engine.Facts{v1, text(v2, 16, 2, false), text(v3, 14, 3, true)},
			engine.DescribedPayload{Tasks: 2},
			true,
		},
		{
			"complete and marked ready, an older task's text recorded after", batchOf(3, started),
			[]engine.Facts{v1, text(v2, 16, 2, false), ready(text(v3, 14, 3, true))},
			engine.DescribedPayload{Tasks: 2},
			true,
		},
		{
			"complete and marked ready, its text rewritten after the older one", batchOf(3, started),
			[]engine.Facts{v1, text(v2, 16, 2, false), ready(text(v3, 18, 3, true))},
			engine.DescribedPayload{Tasks: 3, Complete: true},
			false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := batchFact(tc.batch, tc.facts)
			assert.Equal(t, tc.want, b.State.Described)

			b.Position = b.State.Watcher + 1
			a := engine.Decide(engine.Snapshot{
				Task: store.Task{ID: tc.batch.Tasks[b.State.Watcher]}, Facts: tc.facts[b.State.Watcher], Batch: &b, Now: now,
				Caps: engine.Caps{FaultRetries: 2}, Switches: engine.Switches{Publish: true},
			})
			assert.Equal(t, tc.due, a.Kind == engine.KindDescribe, "the newest verified task: %s", a.Why)
		})
	}
}

// The batch's heads are every head its tasks published or took back, so a
// push by one is no takeover for another.
func TestBatchHeads(t *testing.T) {
	first := withFacts(verifiedFacts("aaa111"), func(f *engine.Facts) { f.PR.Head, f.PR.Heads = "abc000", []string{"aaa111", "abc000"} })
	s := engine.BatchStateOf(batchOf(3, started), []engine.Facts{first, verifiedFacts("bbb222"), queuedFacts})

	assert.Equal(t, []string{"aaa111", "abc000", "bbb222"}, s.Heads)
	assert.Equal(t, "bbb222", s.PR.Head, "the watcher's head")
}

// The batch's pull request comes from its tasks' facts, so the pull request a
// restored task opened in its earlier life, still in its log, is not it.
func TestBatchPullRequestFromFacts(t *testing.T) {
	cancelled := []store.Event{
		ev(engine.HumanCancelled, ""), ev(engine.Stopped, `{"reason":"cancelled","explanation":"Cancelled.","action":"none"}`),
		ev(engine.HumanRestored, ""), ev(engine.HomeRemoved, `{}`),
	}
	restored := engine.Reduce(slices.Concat(publishedTask(), cancelled))
	require.Nil(t, restored.PR)

	t.Run("a restored task's earlier life", func(t *testing.T) {
		assert.Nil(t, engine.BatchStateOf(batchOf(2, started), []engine.Facts{restored, waitingFacts}).PR)
	})

	t.Run("its life in the batch", func(t *testing.T) {
		again := engine.Reduce(slices.Concat(publishedTask(), cancelled, []store.Event{
			ev(engine.TaskStarted, ""), ev(engine.RunStarted, `{"reason":"initial"}`), ev(engine.Exported, `{"head_commit":"bbb222"}`),
			ev(engine.Published, `{"branch":"cavu/tab-bar","head":"bbb222","number":12,"url":"https://github.com/acme/web/pull/12","node_id":"PR_12"}`),
		}))

		s := engine.BatchStateOf(batchOf(2, started), []engine.Facts{again, waitingFacts})
		require.NotNil(t, s.PR)
		assert.Equal(t, 12, s.PR.Number, "the first task that published, before any is verified")
		assert.Equal(t, "bbb222", s.PR.Head)
		assert.Equal(t, -1, s.Watcher)
	})
}

func TestBatchStateIsPure(t *testing.T) {
	for i, tc := range batchStateCases() {
		t.Run(tc.name, func(t *testing.T) {
			first := engine.BatchStateOf(tc.batch, tc.facts)

			for range 100 {
				require.Equal(t, first, engine.BatchStateOf(tc.batch, tc.facts))
			}

			fresh := batchStateCases()[i]
			assert.True(t, reflect.DeepEqual(fresh.facts, tc.facts), "the facts are left as they were")
			assert.Equal(t, fresh.batch, tc.batch)
		})
	}
}

// batch makes a draft batch of the harness's project from the tasks.
func (h *harness) batch(tasks ...int64) store.Batch {
	h.t.Helper()

	b, err := h.loop.CreateBatch(h.t.Context(), h.task.ProjectID, "Tab bar", tasks, false)
	require.NoError(h.t, err)

	return b
}

// readBatch reads the batch's row.
func (h *harness) readBatch(id int64) store.Batch {
	h.t.Helper()

	b, err := h.store.Batch(h.t.Context(), id)
	require.NoError(h.t, err)

	return b
}

// startBatch writes the batch's start, which is all a person's Start writes.
func (h *harness) startBatch(id int64) store.Batch {
	h.t.Helper()

	_, err := h.store.WriteBatch(h.t.Context(), id, store.BatchWrite{Version: -1, StartedAt: new(now)})
	require.NoError(h.t, err)

	return h.readBatch(id)
}

// verifyTask records a run of the task that published its export at head and ended.
func (h *harness) verifyTask(id int64, head string) {
	h.t.Helper()
	h.verifyTaskAt(id, head, now)
}

// verifyTaskAt records that run at the time at.
func (h *harness) verifyTaskAt(id int64, head string, at time.Time) {
	h.t.Helper()

	for _, e := range []struct{ typ, payload string }{
		{engine.TaskStarted, `{}`},
		{engine.RunStarted, `{"reason":"initial"}`},
		{engine.Exported, `{"head_commit":"` + head + `"}`},
		{engine.Published, `{"branch":"cavu/tab-bar","head":"` + head + `","number":12,"url":"https://github.com/acme/web/pull/12","node_id":"PR_12"}`},
		{engine.RunEnded, `{"outcome":"exported"}`},
	} {
		h.addTo(id, at, e.typ, json.RawMessage(e.payload))
	}
}

func (h *harness) placeOf(id int64) store.BatchPlace {
	h.t.Helper()

	p, err := h.store.TaskBatch(h.t.Context(), id)
	require.NoError(h.t, err)

	return p
}

// batchEvents are the task's join and leave events, each with the batch it names.
func (h *harness) batchEvents(id int64) []string {
	h.t.Helper()

	var out []string

	for _, e := range h.recorded(id) {
		if e.Type == engine.BatchJoined || e.Type == engine.BatchLeft {
			assert.Equal(h.t, "user", e.Actor)
			out = append(out, e.Type+" "+payloadOf[engine.BatchJoinedPayload](h.t, e).Name)
		}
	}

	return out
}

func TestBatchTakesOnlyFreeDrafts(t *testing.T) {
	t.Run("free drafts join in order", func(t *testing.T) {
		h := newHarness(t)
		a, b, c := h.draft(), h.draft(), h.draft()

		got := h.batch(c.ID, a.ID, b.ID)

		assert.Equal(t, []int64{c.ID, a.ID, b.ID}, got.Tasks)
		assert.Equal(t, h.readBatch(got.ID), got)
		assert.Equal(t, int64(1), got.Version)
		assert.Nil(t, got.StartedAt)

		for i, id := range got.Tasks {
			assert.Equal(t, store.BatchPlace{BatchID: got.ID, Name: "Tab bar", Position: i + 1, Size: 3}, h.placeOf(id))
			assert.Equal(t, []string{"batch_joined Tab bar"}, h.batchEvents(id))
		}
	})

	tests := map[string]func(h *harness) int64{
		"a started task": func(h *harness) int64 { return h.task.ID },
		"a cancelled task": func(h *harness) int64 {
			d := h.draft()
			require.NoError(t, h.loop.Cancel(t.Context(), d.ID))

			return d.ID
		},
		"a task of another project": func(h *harness) int64 {
			p, err := h.store.CreateProject(t.Context(), store.Project{Name: "api", RepoURL: "https://example.com/api.git", BaseBranch: "main"})
			require.NoError(t, err)

			d, err := h.store.CreateTask(t.Context(), store.Task{ProjectID: p.ID, Title: "Elsewhere"})
			require.NoError(t, err)

			return d.ID
		},
		"a task in a batch": func(h *harness) int64 {
			d := h.draft()
			h.batch(d.ID)

			return d.ID
		},
		"a task with dependencies": func(h *harness) int64 {
			d := h.draft()
			require.NoError(t, h.store.SetTaskDeps(t.Context(), d.ID, []int64{h.task.ID}))

			return d.ID
		},
		"a task that does not exist": func(*harness) int64 { return 999 },
	}

	for name, refused := range tests {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			id := refused(h)
			free := h.draft()
			before, err := h.store.Batches(t.Context(), store.BatchFilter{})
			require.NoError(t, err)

			_, err = h.loop.CreateBatch(t.Context(), h.task.ProjectID, "Tab bar", []int64{free.ID, id}, false)
			require.ErrorIs(t, err, engine.ErrRefused)

			after, err := h.store.Batches(t.Context(), store.BatchFilter{})
			require.NoError(t, err)
			assert.Equal(t, before, after, "no batch is made")
			assert.Empty(t, h.batchEvents(free.ID))
			assert.Zero(t, h.placeOf(free.ID))
		})
	}

	t.Run("a task named twice", func(t *testing.T) {
		h := newHarness(t)
		d := h.draft()

		_, err := h.loop.CreateBatch(t.Context(), h.task.ProjectID, "Tab bar", []int64{d.ID, d.ID}, false)
		require.ErrorIs(t, err, engine.ErrRefused)
		assert.Zero(t, h.placeOf(d.ID))
	})

	for _, name := range []string{"", " ", "Tab\nbar", strings.Repeat("x", 201)} {
		t.Run("the name "+strconv.Quote(name), func(t *testing.T) {
			h := newHarness(t)
			d := h.draft()

			_, err := h.loop.CreateBatch(t.Context(), h.task.ProjectID, name, []int64{d.ID}, false)
			require.ErrorIs(t, err, engine.ErrRefused)
			assert.Zero(t, h.placeOf(d.ID))
		})
	}
}

// joining is the store that has hook run just before a write to a batch or an
// edit of a task, once.
type joining struct {
	engine.Store

	hook func()
}

func (s *joining) CreateBatch(ctx context.Context, b store.Batch, appends []store.TaskAppend) (store.Batch, error) {
	callOnce(&s.hook)

	return s.Store.CreateBatch(ctx, b, appends)
}

func (s *joining) Append(ctx context.Context, taskID, expectLast int64, events []store.Event, usage []store.Usage) (int64, error) {
	callOnce(&s.hook)

	return s.Store.Append(ctx, taskID, expectLast, events, usage)
}

func (s *joining) WriteBatch(ctx context.Context, id int64, w store.BatchWrite) (int64, error) {
	callOnce(&s.hook)

	return s.Store.WriteBatch(ctx, id, w)
}

func (s *joining) EditTask(ctx context.Context, taskID int64, e store.TaskEdit, expectLast int64) error {
	callOnce(&s.hook)

	return s.Store.EditTask(ctx, taskID, e, expectLast)
}

// A join and a person's start of the same draft at the same moment: whichever
// lands first, the other sees a moved event, reads again and is refused.
func TestJoinAndStartAtOnce(t *testing.T) {
	t.Run("the start lands first", func(t *testing.T) {
		h := newHarness(t)
		id := h.startable()
		h.loop.Store = &joining{Store: h.store, hook: func() { require.NoError(t, h.loop.Start(t.Context(), id)) }}

		_, err := h.loop.CreateBatch(t.Context(), h.task.ProjectID, "Tab bar", []int64{id}, false)
		require.ErrorIs(t, err, engine.ErrRefused)
		assert.Zero(t, h.placeOf(id))
		assert.Equal(t, engine.StatusQueued, h.statusOf(id))
	})

	t.Run("the join lands first", func(t *testing.T) {
		h := newHarness(t)
		id := h.startable()
		joins := &engine.Loop{Store: h.store, Vault: h.vault, Now: h.clock.Now}
		h.loop.Store = &joining{Store: h.store, hook: func() {
			_, err := joins.CreateBatch(t.Context(), h.task.ProjectID, "Tab bar", []int64{id}, false)
			require.NoError(t, err)
		}}

		err := h.loop.Start(t.Context(), id)
		require.ErrorIs(t, err, engine.ErrRefused)
		assert.Contains(t, err.Error(), "Tab bar")
		assert.Equal(t, engine.StatusDraft, h.statusOf(id))
		assert.Equal(t, []string{"batch_joined Tab bar"}, h.batchEvents(id))
	})
}

// A draft's join and leave events leave it a draft: its status, its edits and
// the scheduler's pass treat it as one.
func TestJoinedDraftIsADraft(t *testing.T) {
	h := newHarness(t)
	h.withBaseline()
	a, b := h.draft(), h.draft()
	got := h.batch(a.ID, b.ID)
	require.NoError(t, h.loop.EditBatch(t.Context(), got.ID, got.Version, engine.BatchEdit{Tasks: &[]int64{a.ID}}))

	for _, id := range []int64{a.ID, b.ID} {
		require.NotEmpty(t, h.batchEvents(id))
		assert.Equal(t, engine.StatusDraft, h.statusOf(id))
		require.NoError(t, engine.EditTask(t.Context(), h.store, id, store.TaskEdit{Title: new("Edited")}))
	}

	r := h.schedule(nil)
	r.passes(t, 2)
	require.NoError(t, r.stop())

	for _, method := range []string{"prepare", "work"} {
		for _, c := range h.runner.callsOf(method) {
			assert.NotContains(t, []int64{a.ID, b.ID}, c.cfg.TaskID, "the pass ran no part of a draft")
		}
	}

	assert.Equal(t, []string{engine.BatchJoined}, types(h.recorded(a.ID)), "the pass wrote nothing")
	assert.Equal(t, []string{engine.BatchJoined, engine.BatchLeft}, types(h.recorded(b.ID)))

	require.NoError(t, h.loop.Start(t.Context(), b.ID), "a draft taken out starts on its own")
}

func TestMemberCannotBeGivenDependencies(t *testing.T) {
	t.Run("a member", func(t *testing.T) {
		h := newHarness(t)
		d := h.draft()
		h.batch(d.ID)

		err := engine.EditTask(t.Context(), h.store, d.ID, store.TaskEdit{DependsOn: &[]int64{h.task.ID}})
		require.ErrorIs(t, err, engine.ErrRefused)
		assert.Empty(t, h.deps(d.ID))

		require.NoError(t, engine.EditTask(t.Context(), h.store, d.ID, store.TaskEdit{Title: new("Edited"), DependsOn: &[]int64{}}))
	})

	t.Run("a draft that joins as the edit writes", func(t *testing.T) {
		h := newHarness(t)
		d := h.draft()
		s := &joining{Store: h.store, hook: func() { h.batch(d.ID) }}

		err := engine.EditTask(t.Context(), s, d.ID, store.TaskEdit{DependsOn: &[]int64{h.task.ID}})
		require.ErrorIs(t, err, engine.ErrRefused)
		assert.Empty(t, h.deps(d.ID))
	})
}

func TestBatchSize(t *testing.T) {
	h := newHarness(t)

	drafts := make([]int64, engine.MaxBatchTasks+1)
	for i := range drafts {
		drafts[i] = h.draft().ID
	}

	_, err := h.loop.CreateBatch(t.Context(), h.task.ProjectID, "Tab bar", nil, false)
	require.ErrorIs(t, err, engine.ErrRefused, "no task")

	_, err = h.loop.CreateBatch(t.Context(), h.task.ProjectID, "Tab bar", drafts, false)
	require.ErrorIs(t, err, engine.ErrRefused, "one task too many")

	one := h.batch(drafts[0])
	assert.Len(t, one.Tasks, 1)

	full := h.batch(drafts[1:]...)
	assert.Len(t, full.Tasks, engine.MaxBatchTasks)

	err = h.loop.EditBatch(t.Context(), full.ID, full.Version, engine.BatchEdit{Tasks: new(append(slices.Clone(full.Tasks), h.draft().ID))})
	require.ErrorIs(t, err, engine.ErrRefused, "an edit to one too many")
	assert.Equal(t, full, h.readBatch(full.ID))
}

// startedBatch is a started batch of four drafts whose first task has started.
func (h *harness) startedBatch() store.Batch {
	h.t.Helper()

	b := h.batch(h.draft().ID, h.draft().ID, h.draft().ID, h.draft().ID)
	h.startTask(b.Tasks[0])

	return h.startBatch(b.ID)
}

func TestStartedTaskKeepsItsPlace(t *testing.T) {
	refused := map[string]func(b store.Batch, extra int64) []int64{
		"moved":                        func(b store.Batch, _ int64) []int64 { return []int64{b.Tasks[1], b.Tasks[0], b.Tasks[2], b.Tasks[3]} },
		"taken out":                    func(b store.Batch, _ int64) []int64 { return b.Tasks[1:] },
		"a draft added in front of it": func(b store.Batch, extra int64) []int64 { return append([]int64{extra}, b.Tasks...) },
	}

	for name, list := range refused {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			b, extra := h.startedBatch(), h.draft().ID

			err := h.loop.EditBatch(t.Context(), b.ID, b.Version, engine.BatchEdit{Tasks: new(list(b, extra))})
			require.ErrorIs(t, err, engine.ErrRefused)
			assert.Equal(t, b, h.readBatch(b.ID))
			assert.Empty(t, h.batchEvents(extra))
		})
	}

	t.Run("the drafts behind it reordered, one taken out, one added", func(t *testing.T) {
		h := newHarness(t)
		b, extra := h.startedBatch(), h.draft().ID
		list := []int64{b.Tasks[0], b.Tasks[3], b.Tasks[1], extra}

		require.NoError(t, h.loop.EditBatch(t.Context(), b.ID, b.Version, engine.BatchEdit{Tasks: &list}))

		got := h.readBatch(b.ID)
		assert.Equal(t, list, got.Tasks)
		assert.Equal(t, b.Version+1, got.Version)
		assert.Equal(t, []string{"batch_joined Tab bar", "batch_left Tab bar"}, h.batchEvents(b.Tasks[2]))
		assert.Zero(t, h.placeOf(b.Tasks[2]), "a task taken out is a plain draft")
		assert.Equal(t, []string{"batch_joined Tab bar"}, h.batchEvents(extra))
	})
}

// A write to a batch that treats a task as not started loses to that task's
// newer event, as it would to a start of it, and writes nothing.
func TestBatchEditLosesToATaskEvent(t *testing.T) {
	h := newHarness(t)
	b := h.startedBatch()
	h.loop.Store = &joining{Store: h.store, hook: func() { h.addTo(b.Tasks[2], now, engine.TaskStarted, struct{}{}) }}

	// The write loses, and the edit read again is refused: the task has started.
	err := h.loop.EditBatch(t.Context(), b.ID, b.Version, engine.BatchEdit{Tasks: &[]int64{b.Tasks[0], b.Tasks[1], b.Tasks[3]}})
	require.ErrorIs(t, err, engine.ErrRefused)
	assert.Equal(t, b, h.readBatch(b.ID))
	assert.Equal(t, []string{"batch_joined Tab bar"}, h.batchEvents(b.Tasks[2]))
}

func TestLastUnverifiedCannotBeTakenOut(t *testing.T) {
	h := newHarness(t)
	a, b, c := h.draft(), h.draft(), h.draft()
	got := h.batch(a.ID, b.ID)
	h.verifyTask(a.ID, "aaa111")
	got = h.startBatch(got.ID)

	err := h.loop.EditBatch(t.Context(), got.ID, got.Version, engine.BatchEdit{Tasks: &[]int64{a.ID}})
	require.ErrorIs(t, err, engine.ErrRefused)
	assert.Equal(t, got, h.readBatch(got.ID))

	require.NoError(t, h.loop.EditBatch(t.Context(), got.ID, got.Version, engine.BatchEdit{Tasks: &[]int64{a.ID, c.ID}}), "another takes its place")

	t.Run("a batch that has not started can be emptied", func(t *testing.T) {
		d := h.batch(h.draft().ID)

		require.NoError(t, h.loop.EditBatch(t.Context(), d.ID, d.Version, engine.BatchEdit{Tasks: &[]int64{}}))
		assert.Empty(t, h.readBatch(d.ID).Tasks)
	})
}

func TestNothingJoinsACompleteBatch(t *testing.T) {
	h := newHarness(t)
	a, b := h.draft(), h.draft()
	got := h.batch(a.ID)
	h.verifyTask(a.ID, "aaa111")
	got = h.startBatch(got.ID)

	err := h.loop.EditBatch(t.Context(), got.ID, got.Version, engine.BatchEdit{Tasks: &[]int64{a.ID, b.ID}})
	require.ErrorIs(t, err, engine.ErrRefused)
	assert.Equal(t, got, h.readBatch(got.ID))
	assert.Empty(t, h.batchEvents(b.ID))
}

func TestNameFixedAtStart(t *testing.T) {
	h := newHarness(t)
	got := h.batch(h.draft().ID)

	require.NoError(t, h.loop.EditBatch(t.Context(), got.ID, got.Version, engine.BatchEdit{Name: new("Bottom tabs")}))
	renamed := h.readBatch(got.ID)
	assert.Equal(t, "Bottom tabs", renamed.Name)
	assert.Equal(t, "Bottom tabs", h.placeOf(got.Tasks[0]).Name)

	err := h.loop.EditBatch(t.Context(), got.ID, got.Version, engine.BatchEdit{Name: new("Side tabs")})
	require.ErrorIs(t, err, store.ErrConflict, "an edit from a stale version")
	assert.Equal(t, renamed, h.readBatch(got.ID))

	for _, name := range []string{"", "Tab\nbar"} {
		err := h.loop.EditBatch(t.Context(), got.ID, renamed.Version, engine.BatchEdit{Name: &name})
		require.ErrorIs(t, err, engine.ErrRefused)
	}

	started := h.startBatch(got.ID)

	err = h.loop.EditBatch(t.Context(), got.ID, started.Version, engine.BatchEdit{Name: new("Side tabs")})
	require.ErrorIs(t, err, engine.ErrRefused)
	assert.Equal(t, started, h.readBatch(got.ID))
}

func TestDeleteOnlyADraftBatch(t *testing.T) {
	h := newHarness(t)
	a, b := h.draft(), h.draft()
	got := h.batch(a.ID, b.ID)

	require.ErrorIs(t, h.loop.DeleteBatch(t.Context(), got.ID, got.Version+1), store.ErrConflict, "a stale version")
	require.NoError(t, h.loop.DeleteBatch(t.Context(), got.ID, got.Version))

	_, err := h.store.Batch(t.Context(), got.ID)
	require.ErrorIs(t, err, store.ErrNotFound)

	for _, id := range []int64{a.ID, b.ID} {
		assert.Zero(t, h.placeOf(id))
		assert.Equal(t, []string{"batch_joined Tab bar", "batch_left Tab bar"}, h.batchEvents(id))
		assert.Equal(t, engine.StatusDraft, h.statusOf(id))
	}

	started := h.startBatch(h.batch(a.ID).ID)

	require.ErrorIs(t, h.loop.DeleteBatch(t.Context(), started.ID, started.Version), engine.ErrRefused)
	assert.Equal(t, started, h.readBatch(started.ID))
}

func TestCancelOrRestoreTakesATaskOut(t *testing.T) {
	t.Run("a cancelled draft leaves its batch", func(t *testing.T) {
		h := newHarness(t)
		a, b := h.draft(), h.draft()
		got := h.batch(a.ID, b.ID)

		require.NoError(t, h.loop.Cancel(t.Context(), a.ID))

		assert.Equal(t, engine.StatusCancelled, h.statusOf(a.ID))
		assert.Zero(t, h.placeOf(a.ID))
		assert.Equal(t, []string{"batch_joined Tab bar", "batch_left Tab bar"}, h.batchEvents(a.ID))
		assert.Equal(t, []int64{b.ID}, h.readBatch(got.ID).Tasks)
	})

	// A task of a batch cancelled by its pull request's close is still in it.
	t.Run("a restore of a task still in its batch", func(t *testing.T) {
		h := newHarness(t)
		a := h.draft()
		got := h.batch(a.ID)
		h.verifyTask(a.ID, "aaa111")
		h.startBatch(got.ID)
		h.addTo(a.ID, now, engine.PRObserved, engine.Observation{State: engine.PRClosed, Head: "aaa111"})
		h.setBaseCommit(a.ID, "base111")

		require.NoError(t, h.loop.Restore(t.Context(), a.ID))

		assert.Equal(t, engine.StatusDraft, h.statusOf(a.ID))
		assert.Zero(t, h.placeOf(a.ID))
		assert.Empty(t, h.readBatch(got.ID).Tasks)
		assert.Empty(t, h.taskRow(a.ID).BaseCommit, "it starts from the base branch as it is then")
	})

	t.Run("a restore of a task that ran in a batch", func(t *testing.T) {
		h := newHarness(t)
		a := h.draft()
		got := h.batch(a.ID)
		h.startBatch(got.ID)
		h.startTask(a.ID)
		h.addTo(a.ID, now, engine.RunStarted, engine.RunStartedPayload{Reason: "initial"})
		h.addTo(a.ID, now, engine.RunEnded, engine.RunEndedPayload{Outcome: engine.StopVerifyFailed})
		h.setBaseCommit(a.ID, "base111")
		h.cancelOut(got.ID, a.ID)

		require.NoError(t, h.loop.Restore(t.Context(), a.ID))

		assert.Equal(t, engine.StatusDraft, h.statusOf(a.ID))
		assert.Empty(t, h.taskRow(a.ID).BaseCommit)
	})

	t.Run("a restore of a task that never ran in its batch", func(t *testing.T) {
		h := newHarness(t)
		a := h.draft()
		h.setBaseCommit(a.ID, "base111")
		h.batch(a.ID)
		require.NoError(t, h.loop.Cancel(t.Context(), a.ID))

		require.NoError(t, h.loop.Restore(t.Context(), a.ID))

		assert.Equal(t, engine.StatusDraft, h.statusOf(a.ID))
		assert.Equal(t, "base111", h.taskRow(a.ID).BaseCommit, "the base commit of its own earlier run")
	})
}

func (h *harness) taskRow(id int64) store.Task {
	h.t.Helper()

	t, err := h.store.Task(h.t.Context(), id)
	require.NoError(h.t, err)

	return t
}

func (h *harness) setBaseCommit(id int64, commit string) {
	h.t.Helper()

	t := h.taskRow(id)
	t.BaseCommit = commit
	require.NoError(h.t, h.store.UpdateTask(h.t.Context(), t))
}

// cancelOut cancels the task and takes it out of its batch in one write, as
// the batch's own actions do.
func (h *harness) cancelOut(batchID, taskID int64) {
	h.t.Helper()

	b := h.readBatch(batchID)
	rest := slices.DeleteFunc(slices.Clone(b.Tasks), func(id int64) bool { return id == taskID })
	_, err := h.store.WriteBatch(h.t.Context(), batchID, store.BatchWrite{Version: -1, Tasks: &rest, Appends: []store.TaskAppend{{
		TaskID: taskID, ExpectLast: -1, Events: []store.Event{
			{Type: engine.HumanCancelled, Actor: "engine", Payload: json.RawMessage(`{}`)},
			{Type: engine.BatchLeft, Actor: "engine", Payload: json.RawMessage(`{"name":"Tab bar"}`)},
		},
	}}})
	require.NoError(h.t, err)
}

func TestMemberStartAndCancelRefused(t *testing.T) {
	tests := map[string]func(h *harness) (store.Batch, int64){
		"a draft batch's task": func(h *harness) (store.Batch, int64) {
			b := h.batch(h.draft().ID)

			return b, b.Tasks[0]
		},
		"a started batch's waiting task": func(h *harness) (store.Batch, int64) {
			b := h.startedBatch()

			return b, b.Tasks[1]
		},
	}

	for name, member := range tests {
		t.Run("a start of "+name, func(t *testing.T) {
			h := newHarness(t)
			h.withBaseline()
			b, id := member(h)
			before := h.recorded(id)

			err := h.loop.Start(t.Context(), id)
			require.ErrorIs(t, err, engine.ErrRefused)
			assert.Contains(t, err.Error(), b.Name)
			assert.Equal(t, before, h.recorded(id))
		})
	}

	cancels := map[string]func(h *harness, b store.Batch) int64{
		"its started task": func(_ *harness, b store.Batch) int64 { return b.Tasks[0] },
		"its waiting task": func(_ *harness, b store.Batch) int64 { return b.Tasks[1] },
		"its verified task": func(h *harness, b store.Batch) int64 {
			h.addTo(b.Tasks[0], now, engine.Exported, engine.ExportedPayload{HeadCommit: "aaa111"})
			h.addTo(b.Tasks[0], now, engine.Published, engine.PublishedPayload{Branch: "cavu/tab-bar", Head: "aaa111", Number: 12})
			h.addTo(b.Tasks[0], now, engine.RunEnded, engine.RunEndedPayload{Outcome: engine.RunExported})

			return b.Tasks[0]
		},
	}

	for name, member := range cancels {
		t.Run("a cancel of a started batch's "+name, func(t *testing.T) {
			h := newHarness(t)
			b := h.startedBatch()
			id := member(h, b)
			before := h.recorded(id)

			err := h.loop.Cancel(t.Context(), id)
			require.ErrorIs(t, err, engine.ErrRefused)
			assert.Contains(t, err.Error(), b.Name)
			assert.Equal(t, before, h.recorded(id))
			assert.Equal(t, b, h.readBatch(b.ID))
		})
	}

	// Its export is in review before its push, with no pull request of its
	// own; the batch's merge, not a person's word, makes it done.
	t.Run("a merge recorded for a started batch's task", func(t *testing.T) {
		h := newHarness(t)
		b := h.startedBatch()
		id := b.Tasks[0]
		h.addTo(id, now, engine.RunStarted, engine.RunStartedPayload{Reason: "initial"})
		h.addTo(id, now, engine.Exported, engine.ExportedPayload{HeadCommit: "aaa111"})
		require.Equal(t, engine.StatusInReview, h.statusOf(id))
		before := h.recorded(id)

		err := h.loop.Done(t.Context(), id)
		require.ErrorIs(t, err, engine.ErrRefused)
		assert.Contains(t, err.Error(), b.Name)
		assert.Equal(t, before, h.recorded(id))
	})
}

// sawPR records a look at the task's pull request that showed o.
func (h *harness) sawPR(id int64, o engine.Observation) {
	h.t.Helper()
	h.addTo(id, now, engine.PRObserved, o)
}

func (h *harness) rowOf(q engine.ListQuery, id int64) engine.Row {
	h.t.Helper()

	rows, err := h.loop.List(h.t.Context(), q, nil)
	require.NoError(h.t, err)

	i := slices.IndexFunc(rows, func(r engine.Row) bool { return r.ID == id })
	require.GreaterOrEqual(h.t, i, 0, "task %d is listed", id)

	return rows[i]
}

// Each task of a batch shows its place, and the batch's pull request with
// only the head its own, so a resting task never shows its own stale look.
func TestViewCarriesTheBatch(t *testing.T) {
	h := newHarness(t)
	a, b := h.draft(), h.draft()
	got := h.batch(a.ID, b.ID)
	h.verifyTask(a.ID, "aaa111")
	h.sawPR(a.ID, engine.Observation{State: engine.PROpen, Draft: true, Head: "aaa111", Checks: engine.ChecksFailed, Failed: []string{"lint"}})
	h.verifyTask(b.ID, "bbb222")
	h.sawPR(b.ID, engine.Observation{State: engine.PROpen, Head: "bbb222", Checks: engine.ChecksPassed})
	h.startBatch(got.ID)

	for i, task := range []struct {
		id   int64
		head string
	}{{a.ID, "aaa111"}, {b.ID, "bbb222"}} {
		place := engine.Place{ID: got.ID, Name: "Tab bar", Position: i + 1, Size: 2}
		batchPR := engine.PullRequest{
			Number: 12, URL: "https://github.com/acme/web/pull/12", Branch: "cavu/tab-bar", Head: task.head,
			State: engine.PROpen, Ready: true, Checks: engine.ChecksPassed, Failed: []string{},
		}

		v := h.viewOf(task.id, nil)
		assert.Equal(t, &place, v.Batch)
		assert.Equal(t, &batchPR, v.PullRequest)

		r := h.rowOf(engine.ListQuery{}, task.id)
		assert.Equal(t, &place, r.Batch)
		assert.True(t, r.PullRequestReady)

		s, err := h.loop.Snapshot(t.Context(), task.id)
		require.NoError(t, err)
		require.NotNil(t, s.Batch)
		assert.Equal(t, i+1, s.Batch.Position)
		assert.Equal(t, got.ID, s.Batch.ID)
		assert.Equal(t, 1, s.Batch.State.Watcher)
		assert.True(t, s.Batch.State.Complete)
		assert.Len(t, s.Batch.Facts, 2)
	}

	t.Run("a plain task", func(t *testing.T) {
		v := h.viewOf(h.task.ID, nil)
		assert.Nil(t, v.Batch)

		s, err := h.loop.Snapshot(t.Context(), h.task.ID)
		require.NoError(t, err)
		assert.Nil(t, s.Batch)

		for _, x := range []any{v, h.rowOf(engine.ListQuery{}, h.task.ID)} {
			raw, err := json.Marshal(x)
			require.NoError(t, err)

			var fields map[string]any
			require.NoError(t, json.Unmarshal(raw, &fields))
			assert.Contains(t, fields, "batch")
			assert.Nil(t, fields["batch"])
		}
	})
}

func TestRowExcerptAndImages(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	long := strings.Repeat("å", 200)

	tests := []struct{ body, excerpt string }{
		{"", ""},
		{"\n  \n  The tab bar sits at the bottom.  \nOn every page.", "The tab bar sits at the bottom."},
		{long + "\nmore", strings.Repeat("å", 160)},
	}

	for _, tc := range tests {
		d, err := h.store.CreateTask(ctx, store.Task{ProjectID: h.task.ProjectID, Title: "Draft", Body: tc.body})
		require.NoError(t, err)

		assert.Equal(t, tc.excerpt, h.rowOf(engine.ListQuery{}, d.ID).Excerpt)
	}

	d := h.draft()
	h.putImage(d.ID, "one.png")
	h.putImage(d.ID, "two.png")

	assert.Equal(t, 2, h.rowOf(engine.ListQuery{}, d.ID).ImageCount)
	assert.Zero(t, h.rowOf(engine.ListQuery{}, h.task.ID).ImageCount)
}

func TestListLeavesMembersOut(t *testing.T) {
	h := newHarness(t)
	a, b, c := h.draft(), h.draft(), h.draft()
	h.batch(b.ID, c.ID)

	ids := func(q engine.ListQuery) []int64 {
		t.Helper()

		rows, err := h.loop.List(t.Context(), q, nil)
		require.NoError(t, err)

		out := []int64{}
		for _, r := range rows {
			out = append(out, r.ID)
		}

		return out
	}

	assert.Equal(t, []int64{h.task.ID, a.ID, b.ID, c.ID}, ids(engine.ListQuery{}))
	assert.Equal(t, []int64{h.task.ID, a.ID}, ids(engine.ListQuery{NoBatch: true}))
	assert.Equal(t, []int64{a.ID}, ids(engine.ListQuery{NoBatch: true, Newest: true, Limit: 1}), "the limit counts the tasks kept")
}

// A done task of a batch that ended can change no more, so a list reads it
// once, as it reads a plain done task; one of a batch not yet ended, every time.
func TestListReadsADoneTaskOfAnEndedBatchOnce(t *testing.T) {
	h := newHarness(t)
	ended, open := h.draft(), h.draft()

	for _, id := range []int64{ended.ID, open.ID} {
		b := h.batch(id)
		h.verifyTask(id, "aaa111")
		h.addTo(id, now, engine.Merged, struct{}{})
		h.startBatch(b.ID)
	}

	_, err := h.store.WriteBatch(t.Context(), h.placeOf(ended.ID).BatchID, store.BatchWrite{Version: -1, EndedAt: new(now)})
	require.NoError(t, err)

	s := &readsStore{Store: h.store}
	l := &engine.Loop{Store: s, Now: h.clock.Now}

	for range 2 {
		s.reads = nil
		rows, err := l.List(t.Context(), engine.ListQuery{}, nil)
		require.NoError(t, err)
		require.Len(t, rows, 3)
	}

	assert.NotContains(t, s.reads, ended.ID)
	assert.Contains(t, s.reads, open.ID)
}

// blockedBatch is a started batch of three: the first verified, the second
// stopped on a question, the third waiting, with time and money spent.
func (h *harness) blockedBatch() store.Batch {
	h.t.Helper()

	a, b, c := h.draft(), h.draft(), h.draft()
	got := h.batch(a.ID, b.ID, c.ID)
	h.verifyTask(a.ID, "aaa111")
	h.addTo(a.ID, now.Add(time.Minute), engine.SessionEnded, engine.SessionEndedPayload{Outcome: engine.OutcomeDone, Turns: 3},
		store.Usage{Source: "proxy", Model: "model-a", Input: 10, CostEstimateUSD: 0.25})
	h.startBatch(got.ID)
	h.addTo(b.ID, now, engine.TaskStarted, struct{}{})
	h.addTo(b.ID, now, engine.RunStarted, engine.RunStartedPayload{Reason: "initial"})
	h.addTo(b.ID, now.Add(2*time.Minute), engine.SessionEnded, engine.SessionEndedPayload{Outcome: engine.OutcomeBlocked, CostMissing: true},
		store.Usage{Source: "proxy", Model: "model-a", Input: 10, CostEstimateUSD: 0.5})
	h.addTo(b.ID, now.Add(2*time.Minute), engine.Stopped, engine.StoppedPayload{Reason: engine.StopQuestion, Explanation: "Which port?", Action: engine.ClearAnswer})

	return h.readBatch(got.ID)
}

func (h *harness) batchView(id int64, waiting func(int64) string) engine.BatchView {
	h.t.Helper()

	v, err := h.loop.BatchView(h.t.Context(), id, waiting)
	require.NoError(h.t, err)

	return v
}

func TestBatchView(t *testing.T) {
	t.Run("blocked", func(t *testing.T) {
		h := newHarness(t)
		b := h.blockedBatch()
		h.addTo(b.Tasks[0], now.Add(time.Minute), engine.PRObserved, engine.Observation{State: engine.PROpen, Head: "aaa111", Checks: engine.ChecksPassed})

		v := h.batchView(b.ID, nil)

		assert.Equal(t, engine.BatchRow{
			ID: b.ID, Project: "web", Name: "Tab bar", Status: engine.StatusBlocked, Version: b.Version, Size: 3, Verified: 1,
			Marks:    []engine.BatchMark{engine.MarkVerified, engine.BatchMark(engine.StatusBlocked), engine.MarkWaiting},
			NeedsYou: true, Needs: engine.ClearAnswer, NeedsYouSince: new(now.Add(2 * time.Minute)), NeedsTask: new(b.Tasks[1]), NeedsPosition: new(2),
			StopReason: engine.StopQuestion, TaskIDs: b.Tasks, CreatedAt: b.CreatedAt.UTC(), StartedAt: new(now),
		}, v.BatchRow)
		assert.False(t, v.Complete)
		assert.Equal(t, &engine.PullRequest{
			Number: 12, URL: "https://github.com/acme/web/pull/12", Branch: "cavu/tab-bar", Head: "aaa111", State: engine.PROpen,
			Checks: engine.ChecksPassed, Failed: []string{},
		}, v.PullRequest, "not ready before the batch is complete")
		assert.Equal(t, "cavu/tab-bar", v.Branch)
		assert.Equal(t, engine.BatchCan{Edit: true, Skip: true, Finish: true, Cancel: true}, v.Can)

		require.Len(t, v.Tasks, 3)

		for i, task := range v.Tasks {
			assert.Equal(t, h.rowOf(engine.ListQuery{}, b.Tasks[i]), task.Row)
			assert.Equal(t, v.Marks[i], task.Mark)
		}

		assert.Equal(t, []int64{60_000, 120_000, 0}, []int64{v.Tasks[0].DurationMS, v.Tasks[1].DurationMS, v.Tasks[2].DurationMS})
		assert.EqualValues(t, 120_000, v.DurationMS, "from the batch's start to its tasks' newest event")

		for _, id := range b.Tasks[1:] {
			pr := h.viewOf(id, nil).PullRequest
			require.NotNil(t, pr, "the batch's")
			assert.Equal(t, 12, pr.Number)
			assert.Empty(t, pr.Head, "a task that published nothing has no head of its own")
		}

		assert.InDelta(t, 0.75, v.CostEstimateUSD, 1e-9)
		assert.Equal(t, 1, v.CostMissingSessions)
	})

	t.Run("a draft", func(t *testing.T) {
		h := newHarness(t)
		h.withPublish()
		b := h.batch(h.draft().ID, h.draft().ID)

		v := h.batchView(b.ID, nil)

		assert.Equal(t, engine.StatusDraft, v.Status)
		assert.Equal(t, []engine.BatchMark{engine.BatchMark(engine.StatusDraft), engine.BatchMark(engine.StatusDraft)}, v.Marks)
		assert.False(t, v.NeedsYou)
		assert.Nil(t, v.NeedsTask)
		assert.Nil(t, v.NeedsPosition)
		assert.Nil(t, v.StartedAt)
		assert.Nil(t, v.PullRequest)
		assert.Equal(t, "cavu/tab-bar", v.Branch)
		assert.Equal(t, engine.BatchCan{Edit: true, Rename: true, Start: true, Delete: true}, v.Can)
	})

	// Skip is for a stopped task that is not the last to verify, and Finish
	// needs a task verified.
	t.Run("what a person can do", func(t *testing.T) {
		tests := []struct {
			name  string
			batch func(h *harness) store.Batch
			can   engine.BatchCan
		}{
			{"a task running after one verified", func(h *harness) store.Batch {
				a, b, c := h.draft(), h.draft(), h.draft()
				got := h.batch(a.ID, b.ID, c.ID)
				h.verifyTask(a.ID, "aaa111")
				h.addTo(b.ID, now, engine.TaskStarted, struct{}{})
				h.addTo(b.ID, now, engine.RunStarted, engine.RunStartedPayload{Reason: "initial"})

				return h.startBatch(got.ID)
			}, engine.BatchCan{Edit: true, Finish: true, Cancel: true}},
			{"stopped at its last task", func(h *harness) store.Batch {
				a, b := h.draft(), h.draft()
				got := h.batch(a.ID, b.ID)
				h.verifyTask(a.ID, "aaa111")
				h.addTo(b.ID, now, engine.TaskStarted, struct{}{})
				h.stopTask(b.ID, engine.StoppedPayload{Reason: engine.StopVerifyFailed, Explanation: "Verify failed.", Action: engine.ClearRetry})

				return h.startBatch(got.ID)
			}, engine.BatchCan{Edit: true, Finish: true, Cancel: true}},
			{"stopped with nothing verified", func(h *harness) store.Batch {
				a, b := h.draft(), h.draft()
				got := h.batch(a.ID, b.ID)
				h.addTo(a.ID, now, engine.TaskStarted, struct{}{})
				h.stopTask(a.ID, engine.StoppedPayload{Reason: engine.StopVerifyFailed, Explanation: "Verify failed.", Action: engine.ClearRetry})

				return h.startBatch(got.ID)
			}, engine.BatchCan{Edit: true, Skip: true, Cancel: true}},
		}

		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				h := newHarness(t)
				assert.Equal(t, tc.can, h.batchView(tc.batch(h).ID, nil).Can)
			})
		}
	})

	// A look in flight at a handover can land on the task that watched before.
	// It makes no task done: the batch's settle does.
	t.Run("merged as an earlier task saw it", func(t *testing.T) {
		h := newHarness(t)
		a, b := h.draft(), h.draft()
		got := h.batch(a.ID, b.ID)
		h.verifyTask(a.ID, "aaa111")
		h.sawPR(a.ID, engine.Observation{State: engine.PRMerged, Head: "aaa111"})
		h.verifyTask(b.ID, "bbb222")
		h.sawPR(b.ID, engine.Observation{State: engine.PROpen, Head: "bbb222", Checks: engine.ChecksPassed})
		h.startBatch(got.ID)

		v := h.batchView(got.ID, nil)

		assert.Equal(t, engine.StatusDone, v.Status)
		assert.Equal(t, []engine.BatchMark{engine.MarkVerified, engine.MarkVerified}, v.Marks)
		require.NotNil(t, v.PullRequest)
		assert.Equal(t, engine.PRMerged, v.PullRequest.State)
		assert.False(t, v.PullRequest.Ready)
		assert.False(t, v.PullRequestReady)
		assert.Equal(t, engine.PRMerged, h.viewOf(b.ID, nil).PullRequest.State)
		assert.Equal(t, engine.BatchCan{}, v.Can)
	})

	t.Run("complete and ready", func(t *testing.T) {
		h := newHarness(t)
		a, b := h.draft(), h.draft()
		got := h.batch(a.ID, b.ID)
		h.verifyTask(a.ID, "aaa111")
		h.verifyTask(b.ID, "bbb222")
		h.sawPR(b.ID, engine.Observation{State: engine.PROpen, Head: "bbb222", Checks: engine.ChecksPassed})
		h.startBatch(got.ID)

		v := h.batchView(got.ID, nil)

		assert.Equal(t, engine.StatusInReview, v.Status)
		assert.True(t, v.Complete)
		assert.Equal(t, []engine.BatchMark{engine.MarkVerified, engine.MarkVerified}, v.Marks)
		assert.Equal(t, engine.NeedsReview, v.Needs)
		assert.Equal(t, new(b.ID), v.NeedsTask, "the watcher")
		assert.Equal(t, new(2), v.NeedsPosition)
		assert.Empty(t, v.StopReason)
		assert.True(t, v.PullRequestReady)
		assert.Equal(t, "bbb222", v.PullRequest.Head)
		assert.Equal(t, engine.BatchCan{Cancel: true}, v.Can)
	})
}

// keys are the fields of v's JSON object.
func keys(t *testing.T, v any) []string {
	t.Helper()

	raw, err := json.Marshal(v)
	require.NoError(t, err)

	var fields map[string]any
	require.NoError(t, json.Unmarshal(raw, &fields))

	return slices.Sorted(maps.Keys(fields))
}

// The JSON a batch and a task's row go out as, which the web app is built against.
func TestBatchViewJSON(t *testing.T) {
	h := newHarness(t)
	v := h.batchView(h.blockedBatch().ID, nil)

	row := []string{
		"id", "project", "name", "status", "version", "size", "verified", "marks", "needs_you", "needs", "needs_you_since",
		"needs_task", "needs_position", "stop_reason", "task_ids", "waiting", "pull_request_ready", "created_at", "started_at",
	}
	taskRow := []string{
		"id", "project", "title", "status", "needs_you", "needs", "needs_you_since", "stop_reason", "waiting", "waiting_until",
		"pull_request_ready", "created_at", "batch", "excerpt", "image_count", "depends_on", "issue",
	}

	assert.ElementsMatch(t, row, keys(t, v.BatchRow))
	assert.ElementsMatch(t, append(row, "tasks", "complete", "pull_request", "branch", "can", "duration_ms", "cost_estimate_usd", "cost_missing_sessions"), keys(t, v))
	assert.ElementsMatch(t, append(taskRow, "mark", "duration_ms", "turns", "tokens"), keys(t, v.Tasks[0]))
	assert.ElementsMatch(t, taskRow, keys(t, v.Tasks[0].Row))
	assert.ElementsMatch(t, []string{"edit", "rename", "start", "skip", "finish", "cancel", "delete"}, keys(t, v.Can))
	assert.ElementsMatch(t, []string{"id", "name", "position", "size"}, keys(t, v.Tasks[0].Batch))

	t.Run("an empty batch's lists", func(t *testing.T) {
		b := h.batch(h.draft().ID)
		require.NoError(t, h.loop.EditBatch(t.Context(), b.ID, b.Version, engine.BatchEdit{Tasks: &[]int64{}}))

		raw, err := json.Marshal(h.batchView(b.ID, nil))
		require.NoError(t, err)

		var fields map[string]any
		require.NoError(t, json.Unmarshal(raw, &fields))
		assert.Equal(t, []any{}, fields["marks"])
		assert.Equal(t, []any{}, fields["task_ids"])
		assert.Equal(t, []any{}, fields["tasks"])
	})
}

func TestBatches(t *testing.T) {
	h := newHarness(t)
	blocked := h.blockedBatch()
	draft := h.batch(h.draft().ID)
	running := h.batch(h.draft().ID)
	h.startBatch(running.ID)
	h.startTask(running.Tasks[0])

	list := func(q engine.BatchQuery, waiting func(int64) string) []engine.BatchRow {
		t.Helper()

		rows, err := h.loop.Batches(t.Context(), q, waiting)
		require.NoError(t, err)

		return rows
	}
	idsOf := func(rows []engine.BatchRow) []int64 {
		out := []int64{}
		for _, r := range rows {
			out = append(out, r.ID)
		}

		return out
	}

	all := list(engine.BatchQuery{}, nil)
	assert.Equal(t, []int64{blocked.ID, draft.ID, running.ID}, idsOf(all))
	assert.Equal(t, h.batchView(blocked.ID, nil).BatchRow, all[0])

	assert.Equal(t, []int64{blocked.ID, running.ID}, idsOf(list(engine.BatchQuery{Statuses: []engine.Status{engine.StatusBlocked, engine.StatusRunning}}, nil)))
	assert.Equal(t, []int64{running.ID}, idsOf(list(engine.BatchQuery{Newest: true, Limit: 1}, nil)))
	assert.Empty(t, list(engine.BatchQuery{ProjectID: h.task.ProjectID + 1}, nil))

	slot := func(id int64) string {
		if id == running.Tasks[0] {
			return engine.WaitingForSlot
		}

		return ""
	}
	rows := list(engine.BatchQuery{Statuses: []engine.Status{engine.StatusRunning}}, slot)
	require.Len(t, rows, 1)
	assert.Equal(t, engine.WaitingForSlot, rows[0].Waiting, "the current task's wait")
}

// batchUnderWay makes a batch of n drafts and has a person start it, on a
// project that publishes. The harness's own task is cancelled first, so the
// scheduler drives the batch's tasks alone.
func (h *harness) batchUnderWay(n int) store.Batch {
	h.t.Helper()
	h.withPublish()
	require.NoError(h.t, h.loop.Cancel(h.t.Context(), h.task.ID))

	ids := make([]int64, n)
	for i := range ids {
		task, err := h.store.CreateTask(h.t.Context(), store.Task{ProjectID: h.task.ProjectID, Title: "Step " + strconv.Itoa(i+1)})
		require.NoError(h.t, err)

		ids[i] = task.ID
	}

	b := h.batch(ids...)
	require.NoError(h.t, h.loop.StartBatch(h.t.Context(), b.ID, b.Version))

	return h.readBatch(b.ID)
}

// startsOf are the task's starts, each as its actor and the batch it names; it
// may run outside the test's goroutine.
func (h *harness) startsOf(id int64) []string {
	es, err := h.store.Events(context.Background(), id, 0, 0)
	if err != nil {
		return []string{err.Error()}
	}

	var out []string

	for _, e := range es {
		if e.Type == engine.TaskStarted {
			var p engine.TaskStartedPayload

			_ = json.Unmarshal(e.Payload, &p)
			out = append(out, e.Actor+" "+p.Batch)
		}
	}

	return out
}

func TestStartBatch(t *testing.T) {
	t.Run("a person's start writes the moment and starts no task", func(t *testing.T) {
		h := newHarness(t)
		h.withPublish()
		b := h.batch(h.draft().ID, h.draft().ID)
		require.True(t, h.batchView(b.ID, nil).Can.Start)

		require.NoError(t, h.loop.StartBatch(t.Context(), b.ID, b.Version))

		got := h.readBatch(b.ID)
		require.NotNil(t, got.StartedAt)
		assert.Equal(t, now.UnixMilli(), got.StartedAt.UnixMilli())
		assert.Greater(t, got.Version, b.Version)

		for _, id := range b.Tasks {
			assert.Empty(t, h.startsOf(id))
		}

		assert.False(t, h.batchView(b.ID, nil).Can.Start)
	})

	refused := map[string]func(h *harness, b store.Batch) store.Batch{
		"its project does not publish": func(h *harness, b store.Batch) store.Batch {
			p := h.project()
			p.Switches["publish"] = false
			require.NoError(h.t, h.store.UpdateProject(h.t.Context(), p))

			return b
		},
		"it has started": func(h *harness, b store.Batch) store.Batch {
			require.NoError(h.t, h.loop.StartBatch(h.t.Context(), b.ID, b.Version))

			return h.readBatch(b.ID)
		},
		"it has no task": func(h *harness, b store.Batch) store.Batch {
			require.NoError(h.t, h.loop.EditBatch(h.t.Context(), b.ID, b.Version, engine.BatchEdit{Tasks: &[]int64{}}))

			return h.readBatch(b.ID)
		},
	}

	for name, setup := range refused {
		t.Run("refused when "+name, func(t *testing.T) {
			h := newHarness(t)
			h.withPublish()
			b := setup(h, h.batch(h.draft().ID))

			require.ErrorIs(t, h.loop.StartBatch(t.Context(), b.ID, b.Version), engine.ErrRefused)
			assert.Equal(t, b, h.readBatch(b.ID), "nothing is written")
			assert.False(t, h.batchView(b.ID, nil).Can.Start)
		})
	}

	t.Run("refused at a version the batch has left", func(t *testing.T) {
		h := newHarness(t)
		h.withPublish()
		b := h.batch(h.draft().ID)
		require.NoError(t, h.loop.EditBatch(t.Context(), b.ID, b.Version, engine.BatchEdit{Name: new("Tabs")}))

		require.ErrorIs(t, h.loop.StartBatch(t.Context(), b.ID, b.Version), store.ErrConflict)
		assert.Nil(t, h.readBatch(b.ID).StartedAt)
	})
}

type decideBatchCase struct {
	name   string
	batch  store.Batch
	facts  []engine.Facts
	start  int64 // the task DecideBatch starts, 0 for none
	settle bool
}

func decideBatchCases() []decideBatchCase {
	v1 := verifiedFacts("aaa111")
	merged := withFacts(v1, func(f *engine.Facts) { f.Merged = true })
	seenMerged := withFacts(v1, func(f *engine.Facts) { f.MergedHead = "aaa111" })
	closed := withFacts(v1, func(f *engine.Facts) { f.Cancelled = true })
	ended := func(b *store.Batch) { started(b); b.CancelledAt, b.EndedAt = new(now), new(now) }
	finished := func(b *store.Batch) { started(b); b.FinishedAt = new(now) }
	settled := func(b *store.Batch) { started(b); b.EndedAt = new(now) }

	return []decideBatchCase{
		{"a draft", batchOf(2, nil), []engine.Facts{waitingFacts, waitingFacts}, 0, false},
		{"started", batchOf(2, started), []engine.Facts{waitingFacts, waitingFacts}, 10, false},
		{"its first task verified", batchOf(3, started), []engine.Facts{v1, waitingFacts, waitingFacts}, 11, false},
		{"its current task started", batchOf(2, started), []engine.Facts{v1, queuedFacts}, 0, false},
		{"its current task stopped", batchOf(2, started), []engine.Facts{v1, stoppedFacts}, 0, false},
		{"complete", batchOf(1, started), []engine.Facts{v1}, 0, false},
		{"finished early", batchOf(2, finished), []engine.Facts{v1, waitingFacts}, 0, false},
		{"merged before the next task's turn", batchOf(2, started), []engine.Facts{merged, waitingFacts}, 0, true},
		{"a merge seen by a task the merge did not make done", batchOf(3, started), []engine.Facts{seenMerged, v1, queuedFacts}, 0, true},
		{"closed before the next task's turn", batchOf(2, started), []engine.Facts{closed, waitingFacts}, 0, true},
		{"merged and settled", batchOf(2, settled), []engine.Facts{merged, merged}, 0, false},
		{"cancelled", batchOf(2, ended), []engine.Facts{v1, waitingFacts}, 0, false},
	}
}

func batchFact(b store.Batch, facts []engine.Facts) engine.BatchFact {
	return engine.BatchFact{Batch: b, Facts: facts, State: engine.BatchStateOf(b, facts)}
}

func TestDecideBatch(t *testing.T) {
	for _, tc := range decideBatchCases() {
		t.Run(tc.name, func(t *testing.T) {
			a := engine.DecideBatch(batchFact(tc.batch, tc.facts))
			assert.NotEmpty(t, a.Why)

			if tc.settle {
				assert.Equal(t, engine.KindSettle, a.Kind)

				return
			}

			if tc.start == 0 {
				assert.Equal(t, engine.KindNone, a.Kind)

				return
			}

			assert.Equal(t, engine.KindStart, a.Kind)
			assert.Equal(t, tc.start, a.Task)
		})
	}
}

func TestDecideBatchIsPure(t *testing.T) {
	for i, tc := range decideBatchCases() {
		t.Run(tc.name, func(t *testing.T) {
			first := engine.DecideBatch(batchFact(tc.batch, tc.facts))

			for range 100 {
				require.Equal(t, first, engine.DecideBatch(batchFact(tc.batch, tc.facts)))
			}

			fresh := decideBatchCases()[i]
			assert.True(t, reflect.DeepEqual(fresh.facts, tc.facts), "the facts are left as they were")
			assert.Equal(t, fresh.batch, tc.batch)
		})
	}
}

// The scheduler's pass starts a started batch's first task, as the engine and
// naming the batch, and nothing more: the others wait their turn and say so.
func TestBatchStartsItsFirstTask(t *testing.T) {
	h := newHarness(t)
	b := h.batchUnderWay(3)
	g := h.gate("prepare")
	s := h.schedule(nil)

	h.eventually(func() bool { return slices.Equal(g.held("prepare"), b.Tasks[:1]) })
	assert.Equal(t, []string{"engine Tab bar"}, h.startsOf(b.Tasks[0]))

	for _, id := range b.Tasks[1:] {
		assert.Empty(t, h.startsOf(id))
		assert.Equal(t, engine.StatusDraft, h.statusOf(id))
		assert.NotEmpty(t, h.rowOf(engine.ListQuery{}, id).Waiting, "a draft whose turn has not come says why it waits")
	}

	assert.Equal(t, engine.StatusRunning, h.batchView(b.ID, nil).Status)
	assert.Empty(t, s.errs())
}

// A write that lands between the pass's decision and its start makes the start
// lose, and the next pass decides anew. An edit of the task records no event
// and is no reason to lose: the start lands and its run takes the edit.
func TestBatchStartLosesToAWrite(t *testing.T) {
	tests := []struct {
		name  string
		write func(h *harness, person *engine.Loop, b store.Batch)
		next  func(b store.Batch) int64 // the task the next pass starts, 0 for none
		lands bool                      // the first start lands
	}{
		{
			name: "a reorder",
			write: func(h *harness, person *engine.Loop, b store.Batch) {
				assert.NoError(h.t, person.EditBatch(h.t.Context(), b.ID, b.Version, engine.BatchEdit{Tasks: &[]int64{b.Tasks[1], b.Tasks[0], b.Tasks[2]}}))
			},
			next: func(b store.Batch) int64 { return b.Tasks[1] },
		},
		{
			name: "a take-out",
			write: func(h *harness, person *engine.Loop, b store.Batch) {
				assert.NoError(h.t, person.EditBatch(h.t.Context(), b.ID, b.Version, engine.BatchEdit{Tasks: &[]int64{b.Tasks[1], b.Tasks[2]}}))
			},
			next: func(b store.Batch) int64 { return b.Tasks[1] },
		},
		{
			name: "an edit of the task",
			write: func(h *harness, _ *engine.Loop, b store.Batch) {
				assert.NoError(h.t, engine.EditTask(h.t.Context(), h.store, b.Tasks[0], store.TaskEdit{Title: new("Edited")}))
			},
			next:  func(b store.Batch) int64 { return b.Tasks[0] },
			lands: true,
		},
		{
			name: "a delete of the batch's row",
			write: func(h *harness, _ *engine.Loop, b store.Batch) {
				_, err := h.store.WriteBatch(h.t.Context(), b.ID, store.BatchWrite{Version: -1, Delete: true})
				assert.NoError(h.t, err)
			},
			next: func(store.Batch) int64 { return 0 },
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			b := h.batchUnderWay(3)
			g := h.gate("prepare")
			person := &engine.Loop{Store: h.store, Vault: h.vault, Now: h.clock.Now}
			h.loop.Store = &joining{Store: h.spy, hook: func() { tc.write(h, person, h.readBatch(b.ID)) }}

			s := h.schedule(nil)

			next := tc.next(b)
			if next == 0 {
				s.passes(t, 3)
				assert.Empty(t, g.held("prepare"))
			} else {
				h.eventually(func() bool { return slices.Equal(g.held("prepare"), []int64{next}) })
			}

			for _, id := range b.Tasks {
				want := 0
				if id == next {
					want = 1
				}

				assert.Len(t, h.startsOf(id), want, "task %d", id)
			}

			if tc.lands {
				assert.Equal(t, "Edited", h.runner.callsOf("prepare")[0].cfg.Task.Title, "the run takes the edit")
			} else {
				assert.Equal(t, engine.StatusDraft, h.statusOf(b.Tasks[0]), "the first start did not land")
			}

			assert.Empty(t, s.errs())
		})
	}
}

// A new scheduler carries on where an old one stopped: the started task is not
// started again, and the next starts once, in its turn.
func TestBatchStartsExactlyOnceAfterARestart(t *testing.T) {
	h := newHarness(t)
	b := h.batchUnderWay(2)
	g := h.gate("prepare")

	first := h.schedule(nil)
	h.eventually(func() bool { return slices.Equal(g.held("prepare"), b.Tasks[:1]) })
	require.NoError(t, first.stop())

	again := h.schedule(nil)
	h.eventually(func() bool { return slices.Equal(g.held("prepare"), b.Tasks[:1]) })
	again.passes(t, 2)

	assert.Equal(t, []string{"engine Tab bar"}, h.startsOf(b.Tasks[0]))
	assert.Empty(t, h.startsOf(b.Tasks[1]))

	g.free("prepare")
	h.eventually(func() bool { return h.inReview(b.Tasks...) }, "both run in turn")
	again.passes(t, 2)

	for _, id := range b.Tasks {
		assert.Equal(t, []string{"engine Tab bar"}, h.startsOf(id))
	}

	assert.Empty(t, again.errs())
}

// The engine's start applies none of a person's start's refusals: what a
// person's start refuses becomes a stop of the task, with a way out, and never
// a start the pass tries again and again.
func TestBatchStartNeverRepeatsARefusal(t *testing.T) {
	tests := map[string]struct {
		set  func(h *harness, b store.Batch)
		stop string
	}{
		"a project with no passed baseline": {
			set: func(h *harness, _ store.Batch) {
				h.runner.prepares = []step[engine.PrepareResult]{{res: engine.PrepareResult{BaseCommit: "base123", Baseline: engine.ResultFailed}}}
			},
			stop: engine.StopEnvironment,
		},
		"images past the cap": {
			set: func(h *harness, b store.Batch) {
				h.putBytes(b.Tasks[0], engine.TaskImagesMaxBytes/2)
				h.putBytes(b.Tasks[0], engine.TaskImagesMaxBytes/2+1)
			},
			stop: engine.StopImages,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			b := h.batchUnderWay(2)
			require.False(t, engine.Runnable(h.project()), "a person could not start a task of this project")
			tc.set(h, b)

			s := h.schedule(nil)
			h.eventually(func() bool { return h.statusOf(b.Tasks[0]) == engine.StatusBlocked })
			s.passes(t, 3)

			assert.Equal(t, []string{"engine Tab bar"}, h.startsOf(b.Tasks[0]), "started once")
			assert.Len(t, h.recordedOf(b.Tasks[0], engine.Stopped), 1)
			assert.Equal(t, tc.stop, h.lastStopOf(b.Tasks[0]).Reason)

			v := h.batchView(b.ID, nil)
			assert.Equal(t, engine.StatusBlocked, v.Status)
			assert.Equal(t, engine.ClearRetry, v.Needs, "a person has a way out")
			assert.Empty(t, h.startsOf(b.Tasks[1]))
			assert.Empty(t, s.errs())
		})
	}
}

// The engine's start is a start as the counts know it: the task's budget, its
// spend and its caps count from it.
func TestBudgetsCountFromTheEnginesStart(t *testing.T) {
	h := newHarness(t)
	b := h.batchUnderWay(1)
	g := h.gate("prepare")
	s := h.schedule(nil)

	h.eventually(func() bool { return slices.Equal(g.held("prepare"), b.Tasks) })

	starts := h.recordedOf(b.Tasks[0], engine.TaskStarted)
	require.Len(t, starts, 1)

	f := engine.Reduce(h.recorded(b.Tasks[0]))
	assert.True(t, f.Started)
	assert.Equal(t, starts[0].ID, f.LastHumanEventID, "the spend and the caps count from the engine's start")
	assert.Empty(t, s.errs())
}

// A scheduler that admits only some tasks advances a batch only when it admits
// the task whose turn it is.
func TestOnlyFilterHoldsBatchesBack(t *testing.T) {
	t.Run("one unrelated task admitted", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchUnderWay(2)
		other := h.started()

		s := h.schedule(func(s *engine.Scheduler) { s.Only = func(t store.Task) bool { return t.ID == other.ID } })
		h.eventually(func() bool { return h.inReview(other.ID) })
		s.passes(t, 2)

		for _, id := range b.Tasks {
			assert.Empty(t, h.startsOf(id))
		}

		assert.Empty(t, s.errs())
	})

	t.Run("the batch's tasks admitted", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchUnderWay(2)

		s := h.schedule(func(s *engine.Scheduler) { s.Only = func(t store.Task) bool { return slices.Contains(b.Tasks, t.ID) } })
		h.eventually(func() bool { return len(h.startsOf(b.Tasks[0])) == 1 })
		assert.Empty(t, s.errs())
	})

	// It watches none of the batch's tasks, so the only settle it finds is one
	// a stop of the server cut.
	t.Run("a merge seen, none of the batch's tasks admitted", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchAt(2, 2)
		h.sawPR(b.Tasks[1], engine.Observation{State: engine.PRMerged, Head: "bbb222"})

		s := h.schedule(func(s *engine.Scheduler) { s.Only = func(store.Task) bool { return false } })
		h.eventually(func() bool { return h.ended(b.ID) })

		for _, id := range b.Tasks {
			assert.Equal(t, engine.StatusDone, h.statusOf(id))
		}

		assert.Empty(t, s.errs())
	})
}

// placing is the store that has hook run just after a read of a task's place
// in its batch, once.
type placing struct {
	engine.Store

	hook func()
}

func (s *placing) TaskBatch(ctx context.Context, taskID int64) (store.BatchPlace, error) {
	p, err := s.Store.TaskBatch(ctx, taskID)
	callOnce(&s.hook)

	return p, err
}

// A person deletes a draft batch while a snapshot of one of its tasks reads
// it: the snapshot reads a task in no batch, as the next one will.
func TestSnapshotOfATaskWhoseBatchIsDeletedMeanwhile(t *testing.T) {
	h := newHarness(t)
	d := h.draft()
	b := h.batch(d.ID)
	person := &engine.Loop{Store: h.store, Vault: h.vault, Now: h.clock.Now}
	h.loop.Store = &placing{Store: h.spy, hook: func() { require.NoError(t, person.DeleteBatch(t.Context(), b.ID, b.Version)) }}

	s, err := h.loop.Snapshot(t.Context(), d.ID)
	require.NoError(t, err)
	assert.Nil(t, s.Batch)
	assert.Zero(t, h.placeOf(d.ID))
}

// scriptRuns has each run's session, export and publish give the next of
// heads, in order. The runner's looks show its first head unless a test
// queues others.
func (h *harness) scriptRuns(heads ...string) {
	h.t.Helper()

	for _, head := range heads {
		w, x, p := workDone, exportOK, publishedOK
		w.HeadCommit, x.HeadCommit, p.Head = head, head, head
		h.runner.works = append(h.runner.works, step[engine.WorkResult]{res: w})
		h.runner.exports = append(h.runner.exports, step[engine.ExportResult]{res: x})
		h.runner.publishes = append(h.runner.publishes, step[engine.PublishResult]{res: p})
	}
}

// verified reports whether every task is verified; it may run outside the
// test's goroutine.
func (h *harness) verified(ids ...int64) bool {
	for _, id := range ids {
		es, err := h.store.Events(context.Background(), id, 0, 0)
		if err != nil || !engine.Reduce(es).Verified {
			return false
		}
	}

	return true
}

// atPrepare changes the forge's pull request as the task's prepare starts.
func (h *harness) atPrepare(id int64, edit func(o *engine.Observation)) {
	h.runner.onCall = func(c call) {
		if c.method == "prepare" && c.task == id {
			h.runner.forge.set(edit)
		}
	}
}

// saw reports whether a look recorded on the task showed the pull request in
// the state; it may run outside the test's goroutine.
func (h *harness) saw(id int64, state string) bool {
	es, err := h.store.Events(context.Background(), id, 0, 0)
	if err != nil {
		return false
	}

	return slices.ContainsFunc(es, func(e store.Event) bool {
		var o engine.Observation

		return e.Type == engine.PRObserved && json.Unmarshal(e.Payload, &o) == nil && o.State == state
	})
}

// runLooks are the looks the task took at a pull request with a run open, as
// before a push, in order.
func (h *harness) runLooks(id int64) []call {
	return slices.DeleteFunc(h.runner.callsOf("observe"), func(c call) bool { return c.task != id || c.runID == 0 })
}

// runCalls are the task's calls of a run's actions, in order.
func (h *harness) runCalls(id int64) []call {
	h.runner.mu.Lock()
	defer h.runner.mu.Unlock()

	var out []call

	for _, c := range h.runner.calls {
		if c.task == id && slices.Contains([]string{"prepare", "work", "verify", "review", "export", "publish"}, c.method) {
			out = append(out, c)
		}
	}

	return out
}

// Every config of a task of a batch has the batch's base commit, never the
// task's own, and the start commit its first run recorded: so the setup, the
// cache, the detection and the staged instructions never meet an earlier
// task's commit. Its branch is its own, and it publishes whatever the project
// says once the batch has started.
func TestBatchConfigs(t *testing.T) {
	t.Run("three tasks", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchUnderWay(3)
		h.setBaseCommit(b.Tasks[0], "old111") // of an earlier life of each task
		h.setBaseCommit(b.Tasks[1], "old222")

		p := h.project()
		p.Switches["publish"] = false
		require.NoError(t, h.store.UpdateProject(t.Context(), p))

		h.scriptRuns(observedOK.Head, "bbb222", "ccc333")
		h.runner.forge = &fakeForge{o: engine.Observation{State: engine.PROpen, Draft: true, Checks: engine.ChecksPending}}

		s := h.schedule(nil)
		h.eventually(func() bool { return h.verified(b.Tasks...) })
		require.NoError(t, s.stop())

		titles, starts := []string{"Step 1", "Step 2", "Step 3"}, []string{"", observedOK.Head, "bbb222"}

		for i, id := range b.Tasks {
			calls := h.runCalls(id)

			var methods, before []string

			for _, c := range calls {
				methods = append(methods, c.method)
			}

			require.Equal(t, []string{"prepare", "work", "verify", "export", "publish"}, methods, "task %d", i+1)

			before = append(before, titles[:i]...)

			for j, c := range calls {
				base := preparedOK.BaseCommit
				if i == 0 && j == 0 {
					base = "" // the first prepare resolves the base branch's tip
				}

				assert.Equal(t, base, c.cfg.Repo.BaseCommit, "task %d %s", i+1, c.method)
				assert.Equal(t, starts[i], c.cfg.Repo.Start, "task %d %s", i+1, c.method)
				assert.Empty(t, c.cfg.Repo.Head)
				assert.Equal(t, engine.BranchName(titles[i]), c.cfg.Repo.Branch)
				assert.Equal(t, &engine.BatchContext{Name: "Tab bar", Position: i + 1, Size: 3, Before: before}, c.cfg.Batch, "task %d %s", i+1, c.method)
			}

			runs := h.recordedOf(id, engine.RunStarted)
			require.Len(t, runs, 1)
			assert.Equal(t, starts[i], payloadOf[engine.RunStartedPayload](t, runs[0]).Start, "recorded on the run's start")
			assert.Equal(t, preparedOK.BaseCommit, h.taskRow(id).BaseCommit, "the task's row holds the batch's")
		}

		assert.Equal(t, preparedOK.BaseCommit, h.readBatch(b.ID).BaseCommit, "the first prepare's")
	})

	t.Run("a later run keeps its first run's start commit", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchUnderWay(2)
		h.scriptRuns(observedOK.Head)
		h.runner.prepares = []step[engine.PrepareResult]{{res: preparedOK}, {res: engine.PrepareResult{BaseCommit: preparedOK.BaseCommit, FailedStep: "setup"}}}

		s := h.schedule(nil)
		h.eventually(func() bool { return h.statusOf(b.Tasks[1]) == engine.StatusBlocked })
		assert.Equal(t, engine.StopEnvironment, h.lastStopOf(b.Tasks[1]).Reason)

		// The batch's last verified commit moves, as a fix run on the first task would move it.
		h.addTo(b.Tasks[0], now, engine.Published, engine.PublishedPayload{Branch: "cavu/tab-bar", Head: "zzz999", Number: 7})
		require.NoError(t, h.loop.Retry(t.Context(), b.Tasks[1]))
		s.Nudge()
		h.eventually(func() bool { return len(h.runner.callsFor(b.Tasks[1])) > 0 && h.verified(b.Tasks[1]) })

		prepares := slices.DeleteFunc(h.runCalls(b.Tasks[1]), func(c call) bool { return c.method != "prepare" })
		require.Len(t, prepares, 2)

		for _, c := range prepares {
			assert.Equal(t, observedOK.Head, c.cfg.Repo.Start)
		}

		for _, e := range h.recordedOf(b.Tasks[1], engine.RunStarted) {
			assert.Equal(t, observedOK.Head, payloadOf[engine.RunStartedPayload](t, e).Start)
		}

		assert.Empty(t, s.errs())
	})
}

// scriptBatchPublishes has each run push the next of heads, as the runner
// answers: the first push takes branch and opens the pull request, a later one
// pushes to the pull request's branch and opens nothing. Every look shows the
// pull request as the forge keeps it: a draft at the newest push, its checks
// running, unless the test changes it.
func (h *harness) scriptBatchPublishes(branch string, heads ...string) {
	h.t.Helper()

	h.scriptRuns(heads...)
	h.runner.forge = &fakeForge{o: engine.Observation{State: engine.PROpen, Draft: true, Checks: engine.ChecksPending}}

	for i, head := range heads {
		res := engine.PublishResult{Branch: branch, Head: head, Number: publishedOK.Number}
		if i == 0 {
			res.URL, res.NodeID = publishedOK.URL, publishedOK.NodeID
		}

		h.runner.publishes[i] = step[engine.PublishResult]{res: res}
	}
}

// The first task's publish opens a draft pull request named after the batch on
// the batch's branch, with the batch's text; each later one pushes onto that
// branch from the batch's head and opens nothing. Every task records the
// batch's one pull request.
func TestBatchPublishesIntoOnePullRequest(t *testing.T) {
	h := newHarness(t)
	b := h.batchUnderWay(3)
	h.scriptBatchPublishes("cavu/tab-bar-2", "aaa111", "bbb222", "ccc333") // the push took the name's second form

	s := h.schedule(nil)
	h.eventually(func() bool { return h.verified(b.Tasks...) })
	require.NoError(t, s.stop())

	pubs := h.runner.callsOf("publish")
	require.Len(t, pubs, 3)

	first := pubs[0].pub
	assert.Equal(t, engine.BranchName("Tab bar"), first.Branch)
	assert.Equal(t, "Tab bar", first.Title, "the batch's name")
	assert.NotEmpty(t, first.Body, "the batch's text")
	assert.Zero(t, first.Number)
	assert.Empty(t, first.Prev)

	for i, prev := range []string{"aaa111", "bbb222"} {
		later := pubs[i+1].pub
		assert.Equal(t, b.Tasks[i+1], pubs[i+1].task)
		assert.Equal(t, engine.PublishRequest{Bundle: later.Bundle, Head: later.Head, Prev: prev, Branch: "cavu/tab-bar-2", Number: publishedOK.Number}, later,
			"onto the batch's branch from its head, with no title or text")
	}

	for i, id := range b.Tasks {
		assert.Len(t, h.runLooks(id), min(i, 1), "task %d: a look before each push into the pull request", i+1)
	}

	for i, head := range []string{"aaa111", "bbb222", "ccc333"} {
		pr := engine.Reduce(h.recorded(b.Tasks[i])).PR
		require.NotNil(t, pr)
		assert.Equal(t, engine.PRFact{
			Number: publishedOK.Number, URL: publishedOK.URL, NodeID: publishedOK.NodeID, Branch: "cavu/tab-bar-2", Head: head, Heads: []string{head},
			Since: pr.Since, Export: pr.Export, Seen: pr.Seen, SeenAt: pr.SeenAt, Looked: pr.Looked, // what its own looks saw
		}, *pr, "task %d holds the batch's pull request", i+1)
	}

	v := h.batchView(b.ID, nil)
	require.NotNil(t, v.PullRequest)
	assert.Equal(t, "ccc333", v.PullRequest.Head)
	assert.True(t, v.Complete)
}

// The look before a push into the batch's pull request is judged on the
// batch's heads and recorded on the newest verified task. A merge or a close
// drops the push: the publishing task is never verified nor done, and the
// settle cancels it.
func TestPublishLooksAtTheBatchPullRequestFirst(t *testing.T) {
	for name, tc := range map[string]struct {
		state  string
		status engine.Status // the batch's
	}{
		"merged": {engine.PRMerged, engine.StatusDone},
		"closed": {engine.PRClosed, engine.StatusCancelled},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			b := h.batchUnderWay(2)
			h.scriptBatchPublishes("cavu/tab-bar", "aaa111", "bbb222")
			h.atPrepare(b.Tasks[1], func(o *engine.Observation) { o.State = tc.state })

			// The watcher's own look or the one before the push sees it first.
			s := h.schedule(nil)
			h.eventually(func() bool { return h.ended(b.ID) && h.stoppedAs(b.Tasks[1], engine.StopCancelled) })
			s.passes(t, 3)

			assert.True(t, h.saw(b.Tasks[0], tc.state))
			assert.Len(t, h.runner.callsOf("publish"), 1, "the second task's push is dropped")
			assert.Empty(t, h.recordedOf(b.Tasks[1], engine.PRObserved), "never on the publishing task")

			f := engine.Reduce(h.recorded(b.Tasks[1]))
			assert.False(t, f.Verified)
			assert.False(t, f.Merged)
			assert.False(t, f.RunOpen)
			assert.Len(t, h.enginesOf(b.Tasks[1], engine.HumanCancelled), 1)

			row := h.rowOf(engine.ListQuery{}, b.Tasks[1])
			assert.False(t, row.NeedsYou)
			assert.Equal(t, tc.status, h.batchView(b.ID, nil).Status)
			assert.Empty(t, s.errs())
		})
	}
}

// A branch a person moved in the middle, to a commit of their own or back to
// an earlier task's, stops the current task as push_rejected, naming the
// commit the branch is to be moved back to, and a retry once it is moved back
// pushes.
func TestBranchMovedInTheMiddle(t *testing.T) {
	for name, moved := range map[string]string{"a person's commit": "fff000", "an earlier task's commit": "aaa111"} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			b := h.batchUnderWay(3)
			h.scriptBatchPublishes("cavu/tab-bar", "aaa111", "bbb222", "ccc333")
			h.atPrepare(b.Tasks[2], func(o *engine.Observation) { o.Head = moved })

			s := h.schedule(nil)
			h.eventually(func() bool { return h.statusOf(b.Tasks[2]) == engine.StatusBlocked })

			stop := h.lastStopOf(b.Tasks[2])
			assert.Equal(t, engine.StopPushRejected, stop.Reason)
			assert.Equal(t, engine.ClearRetry, stop.Action)
			assert.Contains(t, stop.Explanation, "bbb222", "the commit to move the branch back to")
			assert.Len(t, h.runner.callsOf("publish"), 2)
			assert.Empty(t, h.recordedOf(b.Tasks[2], engine.PRObserved), "the look is the newest verified task's")
			assert.True(t, slices.ContainsFunc(h.recordedOf(b.Tasks[1], engine.PRObserved), func(e store.Event) bool {
				return payloadOf[engine.Observation](t, e).Head == moved
			}))
			assert.Equal(t, engine.ClearRetry, h.batchView(b.ID, nil).Needs)

			h.runner.forge.set(func(o *engine.Observation) { o.Head = "bbb222" })
			require.NoError(t, h.loop.Retry(t.Context(), b.Tasks[2]))
			s.Nudge()
			h.eventually(func() bool { return h.verified(b.Tasks...) })

			pubs := h.runner.callsOf("publish")
			require.Len(t, pubs, 3)
			assert.Equal(t, "bbb222", pubs[2].pub.Prev)
			assert.Empty(t, s.errs())
		})
	}
}

// Three drafts and one start: three runs in order into one pull request. A
// verified task rests, but the newest, which watches: no look, no slot,
// nothing for a person; its home goes once a later task is verified, and the
// newest keeps its home.
func TestBatchOfThreeRunsToItsEnd(t *testing.T) {
	h := newHarness(t)
	b := h.batchUnderWay(3)
	h.scriptBatchPublishes("cavu/tab-bar", "aaa111", "bbb222", "ccc333")

	s := h.schedule(nil)
	h.eventually(func() bool { return h.verified(b.Tasks...) && len(h.described(b.Tasks[2])) > 0 }, "the newest writes the complete text")
	h.eventually(func() bool {
		return !engine.Reduce(h.recorded(b.Tasks[0])).Home && !engine.Reduce(h.recorded(b.Tasks[1])).Home
	}, "the homes of the tasks before the newest go")

	// The second task's home goes after any write of its own that lands late,
	// which the newest then writes over.
	h.eventually(func() bool { return h.lastText(b.Tasks) == engine.DescribedPayload{Tasks: 3, Complete: true} }, "the text recorded last is the complete one")
	s.passes(t, 3)
	require.NoError(t, s.stop())

	var order []int64

	// The calls of the tasks' runs. A text's write and a watch's look are made with
	// no run open, and a home's release names an old run: each may come after the next task's run.
	for _, c := range h.runner.calls {
		if c.runID != 0 && c.method != "release" && (len(order) == 0 || order[len(order)-1] != c.task) {
			order = append(order, c.task)
		}
	}

	assert.Equal(t, b.Tasks, order, "one task's run at a time, in order")
	assert.Empty(t, h.runner.callsOf("ready"), "its checks run")

	for i, id := range b.Tasks {
		f := engine.Reduce(h.recorded(id))
		assert.Equal(t, i == 2, f.Home, "task %d's home", i+1)
		assert.Len(t, h.runLooks(id), min(i, 1), "task %d: a look before its push", i+1)

		want := engine.KindNone // a verified task rests, but the newest of a complete batch, which watches
		if i == 2 {
			want = engine.KindWatch
		}

		snap, err := h.loop.Snapshot(t.Context(), id)
		require.NoError(t, err)
		assert.Equal(t, want, engine.Decide(snap).Kind, "task %d", i+1)
		assert.False(t, engine.NeedsYou(snap), "task %d", i+1)
	}

	v := h.batchView(b.ID, nil)
	assert.True(t, v.Complete)
	assert.Equal(t, engine.StatusInReview, v.Status)
	require.NotNil(t, v.PullRequest)
	assert.Equal(t, "ccc333", v.PullRequest.Head)
}

// A verified task rests with no need of its own, whatever its own last look
// showed, the newest of a batch that is not complete too.
func TestRestingTaskNeedsNoPerson(t *testing.T) {
	h := newHarness(t)
	a, b, c := h.draft(), h.draft(), h.draft()
	got := h.batch(a.ID, b.ID, c.ID)

	for id, head := range map[int64]string{a.ID: "aaa111", b.ID: "bbb222"} {
		h.verifyTask(id, head)
		h.sawPR(id, engine.Observation{State: engine.PROpen, Head: head, Checks: engine.ChecksPassed})
	}

	h.addTo(b.ID, now, engine.Described, engine.DescribedPayload{Tasks: 2}) // the text holds both
	h.startBatch(got.ID)

	for id, want := range map[int64]engine.ActionKind{a.ID: engine.KindNone, b.ID: engine.KindWatch} {
		snap, err := h.loop.Snapshot(t.Context(), id)
		require.NoError(t, err)
		assert.False(t, engine.NeedsYou(snap), "task %d", id)
		assert.Equal(t, want, engine.Decide(snap).Kind, "task %d: only the newest looks, for a merge or a close", id)
	}
}

// plantRuns has the batch's runs push the heads, each session saying its own
// summary and assumption, summary-1 and assumption-1 for the first.
func (h *harness) plantRuns(heads ...string) {
	h.t.Helper()
	h.scriptBatchPublishes("cavu/tab-bar", heads...)

	for i := range heads {
		w := &h.runner.works[i].res
		w.Summary, w.Assumptions = "summary-"+strconv.Itoa(i+1), []string{"assumption-" + strconv.Itoa(i+1)}
	}
}

// described is what each text recorded on the task covers; it may run outside
// the test's goroutine.
func (h *harness) described(id int64) []engine.DescribedPayload {
	es, err := h.store.Events(context.Background(), id, 0, 0)
	if err != nil {
		return nil
	}

	var out []engine.DescribedPayload

	for _, e := range es {
		if e.Type == engine.Described {
			var p engine.DescribedPayload

			_ = json.Unmarshal(e.Payload, &p)
			out = append(out, p)
		}
	}

	return out
}

// startAfterText lets each task's held prepare go once the text of the task
// before it is recorded, as a real run outlasts a write: a text is due only
// until a later task is verified.
func (h *harness) startAfterText(g *gates, tasks []int64) {
	h.t.Helper()

	for i, id := range tasks {
		h.eventually(func() bool {
			return slices.Equal(g.held("prepare"), []int64{id}) && (i == 0 || len(h.described(tasks[i-1])) == 1)
		})
		g.let(h.t, "prepare", id)
	}
}

// covers asserts that body holds the planted summaries and assumptions of the
// first n of size tasks, in order, and none of the others'.
func covers(t *testing.T, body string, n, size int) {
	t.Helper()

	at := -1

	for i := 1; i <= size; i++ {
		summary, assumption := "summary-"+strconv.Itoa(i), "assumption-"+strconv.Itoa(i)
		if i > n {
			assert.NotContains(t, body, summary)

			continue
		}

		assert.Contains(t, body, assumption)

		j := strings.Index(body, summary)
		require.Greater(t, j, at, "task %d's section, after the one before", i)
		at = j
	}
}

func TestDecideWritesTheBatchText(t *testing.T) {
	var recorded int64 // each text is recorded after those made before it

	text := func(f engine.Facts, tasks int, complete bool) engine.Facts {
		recorded++

		return withFacts(f, func(f *engine.Facts) {
			f.Described, f.DescribedEventID = engine.DescribedPayload{Tasks: tasks, Complete: complete}, recorded
		})
	}
	failed := func(f engine.Facts, faults int) engine.Facts {
		return withFacts(f, func(f *engine.Facts) {
			f.OpenStop, f.Faults = &engine.StopFact{Reason: engine.StopSandbox, Action: engine.ClearRetry, At: now}, faults
		})
	}
	ready := func(f engine.Facts) engine.Facts { // a pull request a plain task would mark ready
		return withFacts(f, func(f *engine.Facts) {
			f.PR.Seen, f.PR.Looked = &engine.Observation{State: engine.PROpen, Draft: true, Head: f.PR.Head, Checks: engine.ChecksPassed}, true
		})
	}
	finished := func(b *store.Batch) { started(b); b.FinishedAt = new(now) }
	v1, v2, v3 := text(verifiedFacts("aaa111"), 1, false), verifiedFacts("bbb222"), verifiedFacts("ccc333")
	merged := withFacts(v1, func(f *engine.Facts) { f.Merged = true })

	for _, tc := range []struct {
		name     string
		batch    store.Batch
		facts    []engine.Facts
		position int
		after    time.Duration // from the stop
		want     engine.ActionKind
	}{
		{"the newest verified task, its text covering fewer", batchOf(3, started), []engine.Facts{v1, v2, queuedFacts}, 2, 0, engine.KindDescribe},
		{"its text covering every verified task", batchOf(3, started), []engine.Facts{v1, text(v2, 2, false), queuedFacts}, 2, 0, engine.KindWatch},
		{"a verified task before the newest", batchOf(3, started), []engine.Facts{v1, v2, queuedFacts}, 1, 0, engine.KindNone},
		{"complete by its last task", batchOf(3, started), []engine.Facts{v1, text(v2, 2, false), v3}, 3, 0, engine.KindDescribe},
		{"complete, its text covering all but saying in progress", batchOf(2, started), []engine.Facts{v1, ready(text(v2, 2, false))}, 2, 0, engine.KindDescribe},
		{"finished early, before any ready-marking", batchOf(3, finished), []engine.Facts{v1, ready(text(v2, 2, false)), waitingFacts}, 2, 0, engine.KindDescribe},
		{"its text said complete, then the watch's ready-marking", batchOf(3, finished), []engine.Facts{v1, ready(text(v2, 2, true)), waitingFacts}, 2, 0, engine.KindReady},
		{"its text said complete and covers fewer", batchOf(2, started), []engine.Facts{v1, text(v2, 1, true)}, 2, 0, engine.KindWatch},
		{"its batch merged", batchOf(3, started), []engine.Facts{merged, v2, queuedFacts}, 2, 0, engine.KindNone},
		{"its write failed, in the pause", batchOf(3, started), []engine.Facts{v1, failed(v2, 1), queuedFacts}, 2, 0, engine.KindWait},
		{"its write failed, after the pause", batchOf(3, started), []engine.Facts{v1, failed(v2, 1), queuedFacts}, 2, time.Minute, engine.KindDescribe},
		{"its write failed past its retries", batchOf(3, started), []engine.Facts{v1, failed(v2, 3), queuedFacts}, 2, time.Hour, engine.KindWatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := batchFact(tc.batch, tc.facts)
			b.Position = tc.position

			s := engine.Snapshot{
				Task: store.Task{ID: tc.batch.Tasks[tc.position-1]}, Facts: tc.facts[tc.position-1], Batch: &b, Now: now.Add(tc.after),
				Caps: engine.Caps{FaultRetries: 2}, Switches: engine.Switches{Publish: true},
			}

			a := engine.Decide(s)
			assert.Equal(t, tc.want, a.Kind, a.Why)
			assert.NotEmpty(t, a.Why)
		})
	}
}

// The first publish opens the pull request with the batch's text, its header
// and the first task's section; each later write holds every verified task's
// section, in order, kept in each task's record at its publish, since the
// run's end clears what it is made of. A write cut in the middle and done
// again after a restart writes the same text.
func TestBatchTextFromTheRecord(t *testing.T) {
	t.Run("the sections in order", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchUnderWay(3)
		h.plantRuns("aaa111", "bbb222", "ccc333")
		g := h.gate("prepare")

		s := h.schedule(nil)
		h.startAfterText(g, b.Tasks)
		h.eventually(func() bool { return len(h.described(b.Tasks[2])) == 1 })
		require.NoError(t, s.stop())

		first := h.runner.callsOf("publish")[0].pub
		assert.Contains(t, first.Body, payloadOf[engine.PublishedPayload](t, h.recordedOf(b.Tasks[0], engine.Published)[0]).Section, "the batch's text")
		covers(t, first.Body, 1, 3)

		for i, id := range b.Tasks {
			pubs := h.recordedOf(id, engine.Published)
			require.Len(t, pubs, 1)

			section := payloadOf[engine.PublishedPayload](t, pubs[0]).Section
			for j := 1; j <= 3; j++ {
				assert.Equal(t, j == i+1, strings.Contains(section, "summary-"+strconv.Itoa(j)), "task %d's section, task %d's summary", i+1, j)
			}
		}

		writes := h.runner.callsOf("describe")
		require.Len(t, writes, 2)

		for i, w := range writes {
			assert.Equal(t, publishedOK.Number, w.number)
			covers(t, w.body, i+2, 3)
			assert.Contains(t, w.body, "Step "+strconv.Itoa(i+2))
		}

		assert.NotEqual(t, first.Body, writes[0].body)
	})

	t.Run("a restart in the middle", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchUnderWay(2)
		h.plantRuns("aaa111", "bbb222")
		g := h.gate("describe")

		s := h.schedule(nil)
		h.eventually(func() bool { return len(g.held("describe")) == 1 })
		require.NoError(t, s.stop())
		require.Equal(t, []int64{b.Tasks[1]}, g.cutOf("describe"))
		require.Empty(t, h.described(b.Tasks[1]), "the cut write is not recorded")

		h.schedule(nil)
		h.eventually(func() bool { return len(g.held("describe")) == 1 })
		g.let(t, "describe", b.Tasks[1])
		h.eventually(func() bool { return len(h.described(b.Tasks[1])) == 1 })

		writes := h.runner.callsOf("describe")
		require.Len(t, writes, 2)
		assert.Equal(t, writes[0].body, writes[1].body)
		covers(t, writes[1].body, 2, 2)
	})
}

// The text is written once a task is verified that the text written last does
// not cover: never for the first, whose publish wrote it, and by the newest
// verified task, at the batch's pull request.
func TestBatchTextIsWrittenWhenATaskIsVerified(t *testing.T) {
	h := newHarness(t)
	b := h.batchUnderWay(3)
	h.plantRuns("aaa111", "bbb222", "ccc333")
	g := h.gate("prepare")

	s := h.schedule(nil)
	h.startAfterText(g, b.Tasks)
	h.eventually(func() bool { return len(h.described(b.Tasks[2])) == 1 })
	s.passes(t, 3)
	require.NoError(t, s.stop())

	assert.Equal(t, []engine.DescribedPayload{{Tasks: 1}}, h.described(b.Tasks[0]), "the first publish's text")
	assert.Equal(t, []engine.DescribedPayload{{Tasks: 2}}, h.described(b.Tasks[1]))
	assert.Equal(t, []engine.DescribedPayload{{Tasks: 3, Complete: true}}, h.described(b.Tasks[2]))

	writes := h.runner.callsOf("describe")
	require.Len(t, writes, 2)

	for i, w := range writes {
		id := b.Tasks[i+1]
		assert.Equal(t, id, w.task, "written by the newest verified task")
		assert.Len(t, h.recordedOf(id, engine.DescribeStarted), 1, "claimed")

		calls := h.runner.callsFor(id)
		assert.Less(t, slices.Index(calls, "publish"), slices.Index(calls, "describe"), "once its change is on the pull request")
	}

	assert.Empty(t, s.errs())
}

// A batch that becomes complete has its text written once more, saying so,
// and never again after that.
func TestBatchTextWrittenOnceMoreAtCompletion(t *testing.T) {
	t.Run("by its last task", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchUnderWay(2)
		h.plantRuns("aaa111", "bbb222")

		s := h.schedule(nil)
		h.eventually(func() bool { return len(h.described(b.Tasks[1])) == 1 })
		s.passes(t, 5)

		assert.Equal(t, []engine.DescribedPayload{{Tasks: 2, Complete: true}}, h.described(b.Tasks[1]))
		assert.Len(t, h.runner.callsOf("describe"), 1, "never again")
		assert.Empty(t, s.errs())
	})

	t.Run("finished early", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchUnderWay(3)
		h.plantRuns("aaa111", "bbb222", "ccc333")
		h.runner.prepares = []step[engine.PrepareResult]{{res: preparedOK}, {res: preparedOK}, {res: engine.PrepareResult{BaseCommit: preparedOK.BaseCommit, FailedStep: "setup"}}}

		s := h.schedule(nil)
		h.eventually(func() bool {
			return h.statusOf(b.Tasks[2]) == engine.StatusBlocked && len(h.described(b.Tasks[1])) == 1
		})
		s.passes(t, 2) // the second task rests

		// Finished at the batch's row alone, with no event on any task.
		_, err := h.store.WriteBatch(t.Context(), b.ID, store.BatchWrite{Version: -1, FinishedAt: new(now)})
		require.NoError(t, err)

		s.Nudge()
		h.eventually(func() bool { return len(h.described(b.Tasks[1])) == 2 })
		s.passes(t, 5)

		assert.Equal(t, []engine.DescribedPayload{{Tasks: 2}, {Tasks: 2, Complete: true}}, h.described(b.Tasks[1]))

		writes := h.runner.callsOf("describe")
		require.Len(t, writes, 2, "never again")
		covers(t, writes[1].body, 2, 3)
		assert.NotEqual(t, writes[0].body, writes[1].body, "it says the batch is complete")
		assert.Empty(t, s.errs())
	})
}

// An older task's write of the text, decided before the next task was
// verified, that lands after the complete text, or after the ready-marking
// too, is written over: the newest verified task writes the complete text
// once more, and that is the last text written.
func TestLateTextWriteIsWrittenOver(t *testing.T) {
	for _, tc := range []struct {
		name    string
		checks  string
		readies int
	}{
		{"after the complete text", engine.ChecksPending, 0},
		{"after the ready-marking", engine.ChecksPassed, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			b := h.batchUnderWay(3)
			h.plantRuns("aaa111", "bbb222", "ccc333")
			h.runner.forge.set(func(o *engine.Observation) { o.Checks = tc.checks })
			g := h.gate("prepare", "describe")
			older, newest := b.Tasks[1], b.Tasks[2]

			s := h.schedule(nil)

			for _, id := range b.Tasks[:2] {
				h.eventually(func() bool { return slices.Equal(g.held("prepare"), []int64{id}) })
				g.let(t, "prepare", id)
			}

			// The newest task starts while the older task's write is under way, at a pass
			// that another task's drive would bring.
			h.eventually(func() bool { return slices.Equal(g.held("describe"), []int64{older}) })
			s.Nudge()
			h.eventually(func() bool { return slices.Equal(g.held("prepare"), []int64{newest}) })
			g.free("prepare")
			h.eventually(func() bool { return slices.Equal(g.held("describe"), []int64{older, newest}) })
			g.let(t, "describe", newest)
			h.eventually(func() bool { return len(h.described(newest)) == 1 && len(h.runner.callsOf("ready")) == tc.readies })
			s.passes(t, 2)

			g.free("describe")
			h.eventually(func() bool { return len(h.described(newest)) == 2 }, "the complete text written again")
			s.passes(t, 3)

			assert.Equal(t, []engine.DescribedPayload{{Tasks: 2}}, h.described(older), "the older write landed")
			assert.Equal(t, []engine.DescribedPayload{{Tasks: 3, Complete: true}, {Tasks: 3, Complete: true}}, h.described(newest))
			assert.Equal(t, engine.DescribedPayload{Tasks: 3, Complete: true}, h.lastText(b.Tasks), "the text recorded last")

			// The rewrite is decided on the record of the older write's answer, so it is
			// the last call made and the last answered.
			writes := h.runner.callsOf("describe")
			require.Len(t, writes, 3)
			assert.Equal(t, newest, writes[2].task)
			assert.Equal(t, writes[1].body, writes[2].body, "the complete text")
			covers(t, writes[2].body, 3, 3)
			assert.Len(t, h.runner.callsOf("ready"), tc.readies)
			assert.Empty(t, s.errs())
		})
	}
}

// lastText is what the text recorded last on any of the tasks covers; it may
// run outside the test's goroutine.
func (h *harness) lastText(ids []int64) engine.DescribedPayload {
	var last store.Event

	for _, id := range ids {
		es, err := h.store.Events(context.Background(), id, 0, 0)
		if err != nil {
			return engine.DescribedPayload{}
		}

		for _, e := range es {
			if e.Type == engine.Described && e.ID > last.ID {
				last = e
			}
		}
	}

	var p engine.DescribedPayload

	_ = json.Unmarshal(last.Payload, &p)

	return p
}

// textSettled reports whether the text recorded last on the tasks covers want
// with no write of an older task's in flight: each task before the last has
// let its home go, which comes after any write of its own. A look taken while
// a late write made the text due is put off, so a test that needs the
// watcher's next look waits for this first. It may run outside the test's goroutine.
func (h *harness) textSettled(ids []int64, want engine.DescribedPayload) bool {
	for _, id := range ids[:len(ids)-1] {
		es, err := h.store.Events(context.Background(), id, 0, 0)
		if err != nil || engine.Reduce(es).Home {
			return false
		}
	}

	return h.lastText(ids) == want
}

// A write that fails stops the newest verified task, and holds nothing else
// back: the current task starts, runs and publishes while that stop is open.
// A retry writes the text; a retry of a task that is no longer the newest
// verified one only rests it.
func TestFailedTextWriteHoldsNothingBack(t *testing.T) {
	h := newHarness(t)
	b := h.batchUnderWay(3)
	h.plantRuns("aaa111", "bbb222", "ccc333")
	h.runner.describes = []step[struct{}]{{err: errors.New("forge-502")}, {err: errors.New("forge-503")}}

	var third atomic.Bool

	s := h.schedule(func(s *engine.Scheduler) {
		s.Only = func(t store.Task) bool { return t.ID != b.Tasks[2] || third.Load() }
	})
	h.eventually(func() bool { return h.statusOf(b.Tasks[1]) == engine.StatusBlocked })

	stop := h.lastStopOf(b.Tasks[1])
	assert.Equal(t, engine.StopSandbox, stop.Reason)
	assert.Equal(t, engine.ClearRetry, stop.Action)
	assert.Contains(t, stop.Explanation, "forge-502")

	third.Store(true)
	s.Nudge()
	h.eventually(func() bool { return h.verified(b.Tasks...) && h.statusOf(b.Tasks[2]) == engine.StatusBlocked })

	assert.Equal(t, engine.StatusBlocked, h.statusOf(b.Tasks[1]), "its stop stayed open")
	assert.Len(t, h.runner.callsOf("publish"), 3, "the third task published")
	assert.Contains(t, h.lastStopOf(b.Tasks[2]).Explanation, "forge-503")

	require.NoError(t, h.loop.Retry(t.Context(), b.Tasks[2]))
	s.Nudge()
	h.eventually(func() bool { return len(h.described(b.Tasks[2])) == 1 })
	assert.Equal(t, []engine.DescribedPayload{{Tasks: 3, Complete: true}}, h.described(b.Tasks[2]))

	require.NoError(t, h.loop.Retry(t.Context(), b.Tasks[1]))
	s.Nudge()
	h.eventually(func() bool { return h.statusOf(b.Tasks[1]) == engine.StatusInReview })
	s.passes(t, 3)

	writes := h.runner.callsOf("describe")
	require.Len(t, writes, 3, "the second task's retry writes nothing")
	assert.Empty(t, h.described(b.Tasks[1]))
	assert.Empty(t, s.errs())
}

// The text's write starts no container, so it takes no slot: a retry of a
// failed one writes while the batch's current task holds the only slot.
func TestBatchTextWriteTakesNoSlot(t *testing.T) {
	h := newHarness(t)
	h.set("concurrency", "1")
	b := h.batchUnderWay(3)
	h.plantRuns("aaa111", "bbb222", "ccc333")
	h.runner.describes = []step[struct{}]{{err: errors.New("forge-502")}}
	g := h.gate()

	var third atomic.Bool

	s := h.schedule(func(s *engine.Scheduler) {
		s.Only = func(t store.Task) bool { return t.ID != b.Tasks[2] || third.Load() }
	})
	h.eventually(func() bool { return h.statusOf(b.Tasks[1]) == engine.StatusBlocked })

	g.holdOn("work")
	third.Store(true)
	s.Nudge()
	h.eventually(func() bool { return slices.Equal(g.held("work"), []int64{b.Tasks[2]}) })

	var slotWaits atomic.Int64

	s.watchEach(func() {
		if s.Waiting(b.Tasks[1]) == engine.WaitingForSlot {
			slotWaits.Add(1)
		}
	})

	require.NoError(t, h.loop.Retry(t.Context(), b.Tasks[1]))
	s.Nudge()
	h.eventually(func() bool { return len(h.described(b.Tasks[1])) == 1 }, "written while the slot is taken")
	assert.Equal(t, []int64{b.Tasks[2]}, g.held("work"), "the current task still holds the slot")
	assert.Zero(t, slotWaits.Load())
}

// A section and the whole text each have a bound: a section past it is cut
// at its publish, and a text whose sections pass the whole's has its longest
// cut to one length, each ending with a line that says so.
func TestBatchTextIsBounded(t *testing.T) {
	const under = 60000 // what the whole must stay well below

	t.Run("a section", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchUnderWay(1)
		h.plantRuns("aaa111")

		summary := strings.Repeat("a long summary\n", 5000) + "summary-tail"
		h.runner.works[0].res.Summary = summary

		s := h.schedule(nil)
		h.eventually(func() bool { return h.verified(b.Tasks...) })
		require.NoError(t, s.stop())

		section := payloadOf[engine.PublishedPayload](t, h.recordedOf(b.Tasks[0], engine.Published)[0]).Section
		assert.Contains(t, section, "Step 1")
		assert.NotContains(t, section, "summary-tail")
		assert.True(t, strings.HasSuffix(section, engine.CutLine), "it says it was cut")
		assert.Less(t, len(section), len(summary))

		body := h.runner.callsOf("publish")[0].pub.Body
		assert.Contains(t, body, section)
		assert.Less(t, utf8.RuneCountInString(body), under)
	})

	t.Run("the whole", func(t *testing.T) {
		// Ten short sections, twenty of a middle length that one even share each
		// would cut, and twenty long ones.
		facts := make([]engine.Facts, engine.MaxBatchTasks)
		long := func(i int) bool { return i >= 30 }

		for i := range facts {
			facts[i] = verifiedFacts("aaa111")

			switch n := strconv.Itoa(i); {
			case i < 10:
				facts[i].Section = "short-" + n + strings.Repeat(" word", 18)
			case !long(i):
				facts[i].Section = "middle-" + n + strings.Repeat(" word", 215)
			default:
				facts[i].Section = "long-" + n + strings.Repeat("\nline of a long section", 300) + "\ntail-" + n + "!"
			}
		}

		body, err := engine.BatchText(batchFact(batchOf(len(facts), started), facts))
		require.NoError(t, err)
		assert.Less(t, utf8.RuneCountInString(body), under)
		assert.Equal(t, 20, strings.Count(body, engine.CutLine), "each long section is cut, and only those")

		for i, f := range facts {
			if !long(i) {
				assert.Contains(t, body, f.Section, "a shorter section is whole")

				continue
			}

			assert.Contains(t, body, "long-"+strconv.Itoa(i)+"\n")
			assert.NotContains(t, body, "tail-"+strconv.Itoa(i)+"!")
		}

		facts = facts[:3]
		body, err = engine.BatchText(batchFact(batchOf(len(facts), started), facts))
		require.NoError(t, err)
		assert.Zero(t, strings.Count(body, engine.CutLine), "nothing is cut when all fits")
	})
}

// heads are the commits the tests' tasks of a batch push, in order.
var heads = []string{"aaa111", "bbb222", "ccc333", "ddd444", "eee555", "fff666", "ggg777", "hhh888", "iii999", "jjj000"}

// batchAt makes a started batch of n tasks whose first k are verified, each at
// its head of heads and at the time at, with the text covering them, and the
// next task started.
func (h *harness) batchAt(n, k int, at ...time.Time) store.Batch {
	h.t.Helper()
	h.withPublish()
	require.NoError(h.t, h.loop.Cancel(h.t.Context(), h.task.ID))

	ids := make([]int64, n)
	for i := range ids {
		ids[i] = h.draft().ID
	}

	b := h.batch(ids...)

	for i := range k {
		when := now
		if i < len(at) {
			when = at[i]
		}

		h.verifyTaskAt(ids[i], heads[i], when)
	}

	h.addTo(ids[k-1], now, engine.Described, engine.DescribedPayload{Tasks: k, Complete: k == n})

	if k < n {
		h.startTask(ids[k])
	}

	return h.startBatch(b.ID)
}

// decideAfter is the task's next action d after now.
func (h *harness) decideAfter(id int64, d time.Duration) (engine.Action, engine.Snapshot) {
	h.t.Helper()

	h.clock.mu.Lock()
	h.clock.at = now.Add(d)
	h.clock.mu.Unlock()

	snap, err := h.loop.Snapshot(h.t.Context(), id)
	require.NoError(h.t, err)

	return engine.Decide(snap), snap
}

// Until its batch is complete the newest verified task looks at the batch's
// pull request, slowly, for a merge or a close only: whatever its checks, a
// conflict, a reviewer or the next task's push show, it marks nothing ready,
// starts no run and stops for nothing, however long it waits.
func TestWatchBeforeComplete(t *testing.T) {
	green := engine.Observation{State: engine.PROpen, Draft: true, Head: "aaa111", Checks: engine.ChecksPassed}
	with := func(edit func(o *engine.Observation)) engine.Observation {
		o := green
		edit(&o)

		return o
	}

	for name, o := range map[string]engine.Observation{
		"checks green":                  green,
		"checks failed":                 with(func(o *engine.Observation) { o.Checks, o.Failed = engine.ChecksFailed, []string{"test"} }),
		"checks pending":                with(func(o *engine.Observation) { o.Checks = engine.ChecksPending }),
		"no check on a project with CI": with(func(o *engine.Observation) { o.Checks = engine.ChecksNone }),
		"a conflict":                    with(func(o *engine.Observation) { o.Conflict = true }),
		"a reviewer's request": with(func(o *engine.Observation) {
			o.Comments = []engine.Comment{{ID: "c1", Author: "ana", Body: "Rename it."}}
		}),
		"the next task's push": with(func(o *engine.Observation) { o.Head = "bbb222" }),
		"open for review":      with(func(o *engine.Observation) { o.Draft = false }),
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			b := h.batchAt(3, 1)
			first := b.Tasks[0]
			h.runner.observes = []step[engine.Observation]{{res: o}}

			fast, err := h.loop.Observe(t.Context(), first)
			require.NoError(t, err)
			assert.False(t, fast, "the next look comes at the slow pace")
			require.Len(t, h.recordedOf(first, engine.PRObserved), 1, "the newest verified task looked")

			for _, after := range []time.Duration{0, 4 * time.Minute, 3 * time.Hour} {
				a, snap := h.decideAfter(first, after)
				assert.Equal(t, engine.KindWatch, a.Kind, "after %s: %s", after, a.Why)
				assert.False(t, engine.NeedsYou(snap), "after %s", after)
			}

			_, err = h.loop.RunTask(t.Context(), first)
			require.NoError(t, err)
			assert.Equal(t, []string{"observe"}, h.runner.callsFor(first), "no ready-marking and no run")
			assert.Nil(t, engine.Reduce(h.recorded(first)).OpenStop)
			assert.Equal(t, engine.StatusRunning, h.batchView(b.ID, nil).Status)
		})
	}

	// The batch's settle acts on them, which TestMergeMakesEveryTaskDone and
	// TestCloseCancelsTheBatch show.
	for state, status := range map[string]engine.Status{engine.PRMerged: engine.StatusDone, engine.PRClosed: engine.StatusCancelled} {
		t.Run("pull request "+state, func(t *testing.T) {
			h := newHarness(t)
			b := h.batchAt(3, 1)
			h.runner.observes = []step[engine.Observation]{{res: engine.Observation{State: state, Head: "aaa111"}}}

			_, err := h.loop.Observe(t.Context(), b.Tasks[0])
			require.NoError(t, err)

			snap, err := h.loop.Snapshot(t.Context(), b.Tasks[0])
			require.NoError(t, err)
			assert.Equal(t, status, snap.Batch.State.Status)
			assert.Equal(t, engine.KindSettle, engine.DecideBatch(*snap.Batch).Kind)
		})
	}
}

// Once complete, the newest verified task's watch is a task's whole watch, its
// clocks started by the last task's publish however long ago the others were
// verified.
func TestWatchAfterComplete(t *testing.T) {
	green := engine.Observation{State: engine.PROpen, Draft: true, Head: "bbb222", Checks: engine.ChecksPassed}
	with := func(edit func(o *engine.Observation)) engine.Observation {
		o := green
		edit(&o)

		return o
	}

	for _, tc := range []struct {
		name   string
		seen   engine.Observation
		after  time.Duration
		want   engine.ActionKind
		reason string // the stop's, or the new run's
	}{
		{"checks green on a draft", green, 0, engine.KindReady, ""},
		{"checks failed", with(func(o *engine.Observation) { o.Checks, o.Failed = engine.ChecksFailed, []string{"test"} }), 0, engine.KindPrepare, engine.ReasonCIFix},
		{"a reviewer's request", with(func(o *engine.Observation) { o.Comments = []engine.Comment{{ID: "c1", Author: "ana"}} }), 0, engine.KindPrepare, engine.ReasonComments},
		{"a conflict", with(func(o *engine.Observation) { o.Conflict = true }), 0, engine.KindStop, engine.StopConflict},
		{"checks pending within the timeout", with(func(o *engine.Observation) { o.Checks = engine.ChecksPending }), time.Hour, engine.KindWatch, ""},
		{"checks pending past the timeout", with(func(o *engine.Observation) { o.Checks = engine.ChecksPending }), 121 * time.Minute, engine.KindStop, engine.StopCITimeout},
		{"no check within the grace", with(func(o *engine.Observation) { o.Checks = engine.ChecksNone }), time.Minute, engine.KindWatch, ""},
		{"no check after the grace", with(func(o *engine.Observation) { o.Checks = engine.ChecksNone }), 4 * time.Minute, engine.KindReady, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			b := h.batchAt(2, 2, now.Add(-48*time.Hour), now)
			last := b.Tasks[1]
			h.runner.observes = []step[engine.Observation]{{res: tc.seen}}

			fast, err := h.loop.Observe(t.Context(), last)
			require.NoError(t, err)
			assert.Equal(t, tc.seen.Checks == engine.ChecksPending || tc.seen.Checks == engine.ChecksNone, fast, "fast while checks are awaited")

			a, _ := h.decideAfter(last, tc.after)
			assert.Equal(t, tc.want, a.Kind, a.Why)

			switch a.Kind {
			case engine.KindStop:
				assert.Equal(t, tc.reason, a.Stop)
			case engine.KindPrepare:
				assert.True(t, a.NewRun)
				assert.Equal(t, tc.reason, a.Reason)
			case engine.KindWatch:
				if tc.seen.Checks == engine.ChecksPending {
					assert.True(t, now.Add(120*time.Minute).Equal(a.Until), "from the last task's publish, not %s", a.Until)
				}
			}
		})
	}
}

// A takeover of a complete batch's pull request is judged on every head the
// batch's tasks pushed and the open run's export, and only on a look taken
// since the watcher's clock last started.
func TestTakeoverJudgedOnTheBatchHeads(t *testing.T) {
	looked := func(f engine.Facts, head string) engine.Facts {
		return withFacts(f, func(f *engine.Facts) {
			f.PR.Seen, f.PR.Looked = &engine.Observation{State: engine.PROpen, Draft: true, Head: head, Checks: engine.ChecksPending}, true
		})
	}
	last := withFacts(verifiedFacts("bbb222"), func(f *engine.Facts) {
		f.Described, f.DescribedEventID = engine.DescribedPayload{Tasks: 2, Complete: true}, 1
	})
	exporting := withFacts(looked(last, "ddd444"), func(f *engine.Facts) {
		f.RunOpen, f.Exported, f.Export = true, true, engine.ExportedPayload{HeadCommit: "ddd444"}
	})
	stale := withFacts(looked(last, "fff000"), func(f *engine.Facts) { f.PR.Looked = false })

	for _, tc := range []struct {
		name string
		f    engine.Facts
		want engine.ActionKind
	}{
		{"an earlier task's head", looked(last, "aaa111"), engine.KindWatch},
		{"a head no task pushed", looked(last, "fff000"), engine.KindStop},
		{"the open run's export", exporting, engine.KindPublish},
		{"a look from before its clock started", stale, engine.KindWatch},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := batchFact(batchOf(2, started), []engine.Facts{verifiedFacts("aaa111"), tc.f})
			b.Position = 2

			a := engine.Decide(engine.Snapshot{
				Task: store.Task{ID: 11}, Facts: tc.f, Batch: &b, Now: now, Caps: engine.Caps{CIFixes: 2, CommentRuns: 3}, Switches: engine.Switches{Publish: true},
			})
			assert.Equal(t, tc.want, a.Kind, a.Why)

			if a.Kind == engine.KindStop {
				assert.Equal(t, engine.StopTakenOver, a.Stop)
			}
		})
	}
}

// A fix run on a complete batch's failed checks runs on its newest verified
// task, from the pull request's head and in that task's session: the batch
// stays complete with the same newest verified task, and reads running, then
// in review again.
func TestFixRunKeepsTheBatchComplete(t *testing.T) {
	h := newHarness(t)
	b := h.batchUnderWay(2)
	h.scriptBatchPublishes("cavu/tab-bar", "aaa111", "bbb222", "ccc333")
	g := h.gate()

	s := h.schedule(nil)
	h.eventually(func() bool { return h.verified(b.Tasks...) && len(h.described(b.Tasks[1])) == 1 })

	g.holdOn("work")
	h.runner.forge.set(func(o *engine.Observation) { o.Checks, o.Failed = engine.ChecksFailed, []string{"test"} })
	h.clock.Advance(2 * time.Minute)
	s.Nudge()
	h.eventually(func() bool { return slices.Equal(g.held("work"), []int64{b.Tasks[1]}) })

	v := h.batchView(b.ID, nil)
	assert.True(t, v.Complete)
	assert.Equal(t, engine.StatusRunning, v.Status)

	snap, err := h.loop.Snapshot(t.Context(), b.Tasks[1])
	require.NoError(t, err)
	assert.Equal(t, 1, snap.Batch.State.Watcher, "the same newest verified task")

	calls := h.runCalls(b.Tasks[1])
	fix := calls[len(calls)-2:]
	assert.Equal(t, "prepare", fix[0].method)
	assert.Equal(t, "bbb222", fix[0].cfg.Repo.Head, "from the pull request's head")
	assert.Equal(t, "cavu/tab-bar", fix[0].cfg.Repo.Branch)
	assert.Equal(t, engine.ModeFixCI, fix[1].work.Mode)
	assert.True(t, fix[1].work.Resume, "in the task's own session")
	assert.Equal(t, engine.Reduce(h.recorded(b.Tasks[1])).SessionID, fix[1].work.SessionID)

	h.runner.forge.set(func(o *engine.Observation) { o.Checks, o.Failed = engine.ChecksPending, nil })
	g.free("work")
	h.eventually(func() bool { return len(h.recordedOf(b.Tasks[1], engine.Published)) == 2 && h.inReview(b.Tasks[1]) })

	v = h.batchView(b.ID, nil)
	assert.True(t, v.Complete)
	assert.Equal(t, engine.StatusInReview, v.Status)
	assert.Empty(t, s.errs())
}

// Ten tasks, the fourth fails verify: one draft pull request at the third's
// commit, one item for a person, the fourth's, and nothing run for the fifth.
// After a retry: one pull request, its text complete, marked ready after the
// tenth, and no second run of the first three.
func TestBatchOfTenStopsAtFour(t *testing.T) {
	h := newHarness(t)
	p := h.project()
	p.Switches["verify_fix"] = false
	require.NoError(t, h.store.UpdateProject(t.Context(), p))

	b := h.batchUnderWay(10)
	h.scriptBatchPublishes("cavu/tab-bar", heads...)
	h.runner.works = slices.Insert(h.runner.works, 4, h.runner.works[3]) // the fourth's fix after the retry
	h.runner.verifies = []step[engine.VerifyResult]{{res: verifyOK}, {res: verifyOK}, {res: verifyOK}, {res: engine.VerifyResult{Result: engine.ResultFailed, Command: "make test"}}}
	h.runner.forge.set(func(o *engine.Observation) { o.Checks = engine.ChecksPassed })

	s := h.schedule(nil)
	h.eventually(func() bool { return h.statusOf(b.Tasks[3]) == engine.StatusBlocked })
	s.passes(t, 3)

	pubs := h.runner.callsOf("publish")
	require.Len(t, pubs, 3)
	assert.Zero(t, pubs[0].pub.Number, "one pull request, opened by the first")
	assert.Equal(t, "ccc333", h.runner.forge.seen().Head, "at the third's commit")
	assert.True(t, h.runner.forge.seen().Draft)

	items, err := h.loop.List(t.Context(), engine.ListQuery{NeedsYou: true}, nil)
	require.NoError(t, err)
	require.Len(t, items, 1, "one item for a person")
	assert.Equal(t, b.Tasks[3], items[0].ID)
	assert.Equal(t, engine.StopVerifyFailed, items[0].StopReason)

	assert.Empty(t, h.runner.callsFor(b.Tasks[4]), "nothing for the fifth")

	for _, id := range b.Tasks[4:] {
		assert.Equal(t, engine.StatusDraft, h.statusOf(id))
	}

	require.NoError(t, h.loop.Retry(t.Context(), b.Tasks[3]))
	s.Nudge()
	h.eventually(func() bool {
		return h.verified(b.Tasks...) && h.textSettled(b.Tasks, engine.DescribedPayload{Tasks: 10, Complete: true})
	})

	// Past the tenth's next look, which an older task's late write may have put off.
	h.clock.Advance(2 * time.Minute)
	s.Nudge()
	h.eventually(func() bool { return len(h.runner.callsOf("ready")) == 1 })
	s.passes(t, 3)

	pubs = h.runner.callsOf("publish")
	require.Len(t, pubs, 10)

	for _, p := range pubs[1:] {
		assert.Equal(t, publishedOK.Number, p.pub.Number, "every later push goes into the one pull request")
	}

	// The tenth writes its complete text before the ready-marking, and once more
	// if an older task's write lands after it.
	texts := h.described(b.Tasks[9])
	require.NotEmpty(t, texts)

	for _, d := range texts {
		assert.Equal(t, engine.DescribedPayload{Tasks: 10, Complete: true}, d, "its text complete")
	}

	tenth := h.runner.callsFor(b.Tasks[9])
	assert.Less(t, slices.Index(tenth, "describe"), slices.Index(tenth, "ready"), "the complete text before the ready-marking")

	order := h.runner.trace()
	assert.Less(t, lastOf(order, "publish"), slices.Index(order, "ready"), "ready after the tenth's push")
	assert.False(t, h.runner.forge.seen().Draft)

	for i, id := range b.Tasks {
		assert.Len(t, h.recordedOf(id, engine.RunStarted), 1, "task %d ran once", i+1)
	}

	h.endPR(s, engine.PRMerged)
	h.eventually(func() bool { return h.ended(b.ID) })

	for i, id := range b.Tasks {
		assert.Equal(t, engine.StatusDone, h.statusOf(id), "task %d", i+1)
	}

	assert.Empty(t, s.errs())
}

// lastOf is the index of the last x in xs, -1 for none.
func lastOf(xs []string, x string) int {
	for i, y := range slices.Backward(xs) {
		if y == x {
			return i
		}
	}

	return -1
}

// Needs you holds one item per way a batch waits for a person: a stopped
// current task's, and for a complete batch whose pull request is ready one
// review item, on its newest verified task. A verified task is never a take
// or a review item of its own, also on a pull request that opened ready; a
// failed write of the text left on one that a later task's text covers is an
// item, since no rule retries it there.
func TestBatchNeedsYou(t *testing.T) {
	ready := func(head string) engine.Observation {
		return engine.Observation{State: engine.PROpen, Head: head, Checks: engine.ChecksPassed}
	}
	needs := func(h *harness) map[int64]string {
		rows, err := h.loop.List(h.t.Context(), engine.ListQuery{NeedsYou: true}, nil)
		require.NoError(h.t, err)

		out := map[int64]string{}
		for _, r := range rows {
			out[r.ID] = r.Needs
		}

		return out
	}

	t.Run("a stopped current task", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchAt(3, 2)

		for i := range 2 {
			h.sawPR(b.Tasks[i], ready(heads[i]))
		}

		h.addTo(b.Tasks[2], now, engine.Stopped, engine.StoppedPayload{Reason: engine.StopVerifyFailed, Explanation: "Verify failed.", Action: engine.ClearRetry})

		assert.Equal(t, map[int64]string{b.Tasks[2]: engine.ClearRetry}, needs(h))

		v := h.batchView(b.ID, nil)
		assert.Equal(t, engine.ClearRetry, v.Needs)
		assert.Equal(t, &b.Tasks[2], v.NeedsTask)
	})

	t.Run("a complete batch whose pull request is ready", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchAt(2, 2)

		for i := range 2 {
			h.sawPR(b.Tasks[i], ready(heads[i]))
		}

		assert.Equal(t, map[int64]string{b.Tasks[1]: engine.NeedsReview}, needs(h))

		v := h.batchView(b.ID, nil)
		assert.Equal(t, engine.NeedsReview, v.Needs)
		assert.Equal(t, &b.Tasks[1], v.NeedsTask)
	})

	t.Run("a failed write of the text on an earlier task", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchAt(3, 2)
		fault := engine.StoppedPayload{Reason: engine.StopSandbox, Explanation: "The runner failed.", Action: engine.ClearRetry}
		h.addTo(b.Tasks[0], now, engine.Stopped, fault)
		h.addTo(b.Tasks[1], now, engine.Stopped, fault)

		assert.Equal(t, map[int64]string{b.Tasks[0]: engine.ClearRetry}, needs(h), "the newest's is retried after its pause")
	})
}

// endPR has a person merge or close the batch's pull request, and the
// watcher's next look come due.
func (h *harness) endPR(s *running, state string) {
	h.t.Helper()
	h.runner.forge.set(func(o *engine.Observation) { o.State = state })
	h.clock.Advance(2 * time.Minute)
	s.Nudge()
}

// stoppedAs reports whether the task's open stop has the reason; it may run
// outside the test's goroutine.
func (h *harness) stoppedAs(id int64, reason string) bool {
	es, err := h.store.Events(context.Background(), id, 0, 0)
	f := engine.Reduce(es)

	return err == nil && f.OpenStop != nil && f.OpenStop.Reason == reason
}

// ended reports whether the batch has ended; it may run outside the test's goroutine.
func (h *harness) ended(id int64) bool {
	b, err := h.store.Batch(context.Background(), id)

	return err == nil && b.EndedAt != nil
}

// enginesOf are the task's events of type typ that the engine wrote, each
// naming the batch.
func (h *harness) enginesOf(id int64, typ string) []store.Event {
	h.t.Helper()

	events := h.recordedOf(id, typ)
	for _, e := range events {
		assert.Equal(h.t, "engine", e.Actor, "task %d's %s", id, typ)
		assert.Equal(h.t, "Tab bar", payloadOf[engine.MergedPayload](h.t, e).Batch, "task %d's %s names the batch", id, typ)
	}

	return events
}

// takenOut asserts the tasks are plain drafts that the engine took out of the batch.
func (h *harness) takenOut(ids ...int64) {
	h.t.Helper()
	h.takenOutBy("engine", ids...)
}

// takenOutBy asserts the tasks are plain drafts that actor took out of the batch.
func (h *harness) takenOutBy(actor string, ids ...int64) {
	h.t.Helper()

	for _, id := range ids {
		assert.Equal(h.t, engine.StatusDraft, h.statusOf(id))
		assert.Zero(h.t, h.placeOf(id), "task %d is in no batch", id)

		left := h.recordedOf(id, engine.BatchLeft)
		require.Len(h.t, left, 1)
		assert.Equal(h.t, actor, left[0].Actor)
	}
}

// A merge settles the batch: each verified task, the newest too, gets a merge
// in its own log, the engine's and naming the batch, which makes it done; then
// the batch ends. Its marks read done.
func TestMergeMakesEveryTaskDone(t *testing.T) {
	h := newHarness(t)
	b := h.batchUnderWay(3)
	h.scriptBatchPublishes("cavu/tab-bar", "aaa111", "bbb222", "ccc333")

	s := h.schedule(nil)
	h.eventually(func() bool {
		return h.verified(b.Tasks...) && h.textSettled(b.Tasks, engine.DescribedPayload{Tasks: 3, Complete: true})
	})

	// A failed write of the text left on the first, which the later texts cover.
	h.addTo(b.Tasks[0], now, engine.Stopped, engine.StoppedPayload{Reason: engine.StopSandbox, Explanation: "The runner failed.", Action: engine.ClearRetry})

	h.endPR(s, engine.PRMerged)
	h.eventually(func() bool { return h.ended(b.ID) })
	h.eventually(func() bool { return !engine.Reduce(h.recorded(b.Tasks[2])).Home }, "the newest's home goes")
	s.passes(t, 3)

	for i, id := range b.Tasks {
		assert.Len(t, h.enginesOf(id, engine.Merged), 1, "task %d", i+1)
		assert.Equal(t, engine.StatusDone, h.statusOf(id), "task %d", i+1)
		assert.Nil(t, engine.Reduce(h.recorded(id)).OpenStop, "task %d: a done task has nothing left to retry", i+1)
	}

	v := h.batchView(b.ID, nil)
	assert.Equal(t, engine.StatusDone, v.Status)
	assert.Equal(t, []engine.BatchMark{engine.BatchMark(engine.StatusDone), engine.BatchMark(engine.StatusDone), engine.BatchMark(engine.StatusDone)}, v.Marks)
	assert.Equal(t, b.Tasks, h.readBatch(b.ID).Tasks, "every task stays in it")
	assert.False(t, v.NeedsYou)
	assert.Empty(t, s.errs())
}

// A merge at a head no task pushed, as after GitHub's update of the branch or
// a person's commit on top, holds every verified task's change.
func TestMergeAtAHeadNoTaskPushed(t *testing.T) {
	h := newHarness(t)
	b := h.batchAt(2, 2)
	h.sawPR(b.Tasks[1], engine.Observation{State: engine.PRMerged, Head: "fff000"})

	s := h.schedule(nil)
	h.eventually(func() bool { return h.ended(b.ID) })

	for _, id := range b.Tasks {
		assert.Len(t, h.enginesOf(id, engine.Merged), 1)
		assert.Equal(t, engine.StatusDone, h.statusOf(id))
	}

	assert.Empty(t, s.errs())
}

// A merge while a fix run of the newest verified task works drops the fix
// run's push, and the settle makes the task done and ends the run.
func TestMergeDuringAFixRun(t *testing.T) {
	h := newHarness(t)
	b := h.batchUnderWay(2)
	h.scriptBatchPublishes("cavu/tab-bar", "aaa111", "bbb222", "ccc333")
	g := h.gate()

	s := h.schedule(nil)
	h.eventually(func() bool { return h.verified(b.Tasks...) && len(h.described(b.Tasks[1])) == 1 })

	g.holdOn("work")
	h.runner.forge.set(func(o *engine.Observation) { o.Checks, o.Failed = engine.ChecksFailed, []string{"test"} })
	h.clock.Advance(2 * time.Minute)
	s.Nudge()
	h.eventually(func() bool { return slices.Equal(g.held("work"), []int64{b.Tasks[1]}) })

	h.runner.forge.set(func(o *engine.Observation) { o.State = engine.PRMerged })
	g.free("work")
	h.eventually(func() bool {
		_, open, err := h.store.OpenRun(context.Background(), b.Tasks[1])

		return err == nil && !open && h.ended(b.ID) && h.statusOf(b.Tasks[1]) == engine.StatusDone
	}, "the fix run ended")
	s.passes(t, 3)

	assert.Len(t, h.runner.callsOf("publish"), 2, "the fix run's push is dropped")

	for _, id := range b.Tasks {
		assert.Len(t, h.enginesOf(id, engine.Merged), 1)
	}

	assert.Empty(t, s.errs())
}

// A settle cut after the second task's merge, as by a stop of the server, is
// finished by the next scheduler: each step is safe to repeat, and the end
// comes last.
func TestSettleFinishesAfterARestart(t *testing.T) {
	h := newHarness(t)
	p := h.project()
	p.Switches["verify_fix"] = false
	require.NoError(t, h.store.UpdateProject(t.Context(), p))

	b := h.batchUnderWay(5)
	h.scriptBatchPublishes("cavu/tab-bar", heads[:4]...)
	h.runner.verifies = []step[engine.VerifyResult]{{res: verifyOK}, {res: verifyOK}, {res: verifyOK}, {res: engine.VerifyResult{Result: engine.ResultFailed}}}

	s := h.schedule(nil)
	h.eventually(func() bool {
		return h.statusOf(b.Tasks[3]) == engine.StatusBlocked && h.textSettled(b.Tasks[:3], engine.DescribedPayload{Tasks: 3})
	})

	var cut atomic.Bool

	h.spy.mu.Lock()
	h.spy.failAppend = func(events []store.Event) error {
		if events[0].Type == engine.Merged && events[0].TaskID == b.Tasks[2] {
			cut.Store(true)

			return errors.New("the server stopped")
		}

		return nil
	}
	h.spy.mu.Unlock()

	h.endPR(s, engine.PRMerged)
	h.eventually(cut.Load)
	require.NoError(t, s.stop())

	for i, n := range []int{1, 1, 0} {
		assert.Len(t, h.recordedOf(b.Tasks[i], engine.Merged), n, "task %d", i+1)
	}

	assert.False(t, h.ended(b.ID), "the end comes last")
	assert.Equal(t, engine.StatusBlocked, h.statusOf(b.Tasks[3]))
	assert.Equal(t, b.Tasks, h.readBatch(b.ID).Tasks)

	h.spy.mu.Lock()
	h.spy.failAppend = nil
	h.spy.mu.Unlock()

	again := h.schedule(nil)
	h.eventually(func() bool { return h.ended(b.ID) })
	again.passes(t, 3)

	for i, id := range b.Tasks[:3] {
		assert.Len(t, h.enginesOf(id, engine.Merged), 1, "task %d, once", i+1)
		assert.Equal(t, engine.StatusDone, h.statusOf(id))
	}

	assert.Len(t, h.enginesOf(b.Tasks[3], engine.HumanCancelled), 1)
	assert.Equal(t, engine.StatusCancelled, h.statusOf(b.Tasks[3]))
	h.takenOut(b.Tasks[4])
	assert.Equal(t, b.Tasks[:4], h.readBatch(b.ID).Tasks)
	assert.Empty(t, again.errs())
}

// A merge before the batch is complete settles it too, and makes done only
// the verified tasks whose commits it holds. The current task is cancelled by
// the engine with a reason of its own, its running session cut as a person's
// cancel cuts it, and the tasks that never started leave as plain drafts.
func TestMergeInTheMiddle(t *testing.T) {
	t.Run("while the current task works", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchUnderWay(5)
		h.scriptBatchPublishes("cavu/tab-bar", heads[:3]...)
		g := h.gate("work")

		s := h.schedule(nil)

		for _, id := range b.Tasks[:2] {
			h.eventually(func() bool { return slices.Equal(g.held("work"), []int64{id}) })
			g.let(t, "work", id)
		}

		h.eventually(func() bool {
			return slices.Equal(g.held("work"), []int64{b.Tasks[2]}) && len(h.described(b.Tasks[1])) == 1
		})

		h.endPR(s, engine.PRMerged)
		h.eventually(func() bool { return h.ended(b.ID) && h.stoppedAs(b.Tasks[2], engine.StopCancelled) })
		s.passes(t, 3)

		assert.Equal(t, []int64{b.Tasks[2]}, g.cutOf("work"), "the session is cut")

		var merges []int64

		for _, id := range b.Tasks[:2] {
			m := h.enginesOf(id, engine.Merged)
			require.Len(t, m, 1)
			assert.Equal(t, engine.StatusDone, h.statusOf(id))

			merges = append(merges, m[0].ID)
		}

		cancels := h.enginesOf(b.Tasks[2], engine.HumanCancelled)
		require.Len(t, cancels, 1)
		assert.NotEmpty(t, payloadOf[engine.HumanCancelledPayload](t, cancels[0]).Why)

		stop := h.lastStopOf(b.Tasks[2])
		assert.Equal(t, engine.StopCancelled, stop.Reason)
		assert.Equal(t, engine.ClearNone, stop.Action)
		assert.Contains(t, stop.Explanation, publishedOK.URL, "it names the pull request")

		h.takenOut(b.Tasks[3:]...)
		assert.Greater(t, h.recordedOf(b.Tasks[3], engine.BatchLeft)[0].ID, slices.Max(merges), "the merges, then the take-outs")

		v := h.batchView(b.ID, nil)
		assert.Equal(t, engine.StatusDone, v.Status)
		assert.Equal(t, b.Tasks[:3], h.readBatch(b.ID).Tasks)
		assert.Equal(t, []engine.BatchMark{engine.BatchMark(engine.StatusDone), engine.BatchMark(engine.StatusDone), engine.BatchMark(engine.StatusCancelled)}, v.Marks)
		assert.False(t, v.NeedsYou)
		assert.Empty(t, s.errs())
	})

	t.Run("between the look before a push and the push", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchUnderWay(2)
		h.scriptBatchPublishes("cavu/tab-bar", heads[:2]...)
		h.runner.onCall = func(c call) {
			if c.method == "publish" && c.task == b.Tasks[1] {
				h.runner.forge.set(func(o *engine.Observation) { o.State = engine.PRMerged })
			}
		}

		s := h.schedule(nil)
		h.eventually(func() bool { return h.ended(b.ID) })
		s.passes(t, 3)

		assert.Len(t, h.enginesOf(b.Tasks[0], engine.Merged), 1)
		assert.Equal(t, engine.StatusDone, h.statusOf(b.Tasks[0]))

		f := engine.Reduce(h.recorded(b.Tasks[1]))
		assert.True(t, f.Verified, "its push landed on the merged branch")
		assert.False(t, f.Merged, "the merge did not hold its commit")
		assert.Equal(t, engine.StatusCancelled, engine.StatusOf(f))
		assert.Len(t, h.enginesOf(b.Tasks[1], engine.HumanCancelled), 1)
		assert.Empty(t, s.errs())
	})
}

// A close without a merge cancels the batch: every task that started is
// cancelled, the engine naming the batch for each that the look did not, the
// tasks that never started leave as plain drafts, and the batch ends; no stop
// waits for a person.
func TestCloseCancelsTheBatch(t *testing.T) {
	h := newHarness(t)
	p := h.project()
	p.Switches["verify_fix"] = false
	require.NoError(t, h.store.UpdateProject(t.Context(), p))

	b := h.batchUnderWay(4)
	h.scriptBatchPublishes("cavu/tab-bar", heads[:3]...)
	h.runner.verifies = []step[engine.VerifyResult]{{res: verifyOK}, {res: verifyOK}, {res: engine.VerifyResult{Result: engine.ResultFailed}}}

	s := h.schedule(nil)
	h.eventually(func() bool { return h.statusOf(b.Tasks[2]) == engine.StatusBlocked })

	h.endPR(s, engine.PRClosed)
	h.eventually(func() bool { return h.ended(b.ID) && h.statusOf(b.Tasks[2]) == engine.StatusCancelled })
	s.passes(t, 3)

	assert.True(t, h.saw(b.Tasks[1], engine.PRClosed), "the newest verified task saw it")

	for i, n := range []int{1, 0, 1} {
		id := b.Tasks[i]
		assert.Len(t, h.enginesOf(id, engine.HumanCancelled), n, "task %d", i+1)
		assert.Equal(t, engine.StatusCancelled, h.statusOf(id), "task %d", i+1)
		assert.Empty(t, h.recordedOf(id, engine.Merged))

		snap, err := h.loop.Snapshot(t.Context(), id)
		require.NoError(t, err)
		assert.False(t, engine.NeedsYou(snap), "task %d", i+1)
	}

	h.takenOut(b.Tasks[3])
	assert.Equal(t, engine.StatusCancelled, h.batchView(b.ID, nil).Status)
	assert.Equal(t, b.Tasks[:3], h.readBatch(b.ID).Tasks)
	assert.Empty(t, s.errs())
}

// A batch made with a start is started in the write that makes it, so its
// tasks' logs hold only their joins; a start the project cannot take is
// refused before anything is written.
func TestCreateBatchWithAStart(t *testing.T) {
	t.Run("on a project that publishes", func(t *testing.T) {
		h := newHarness(t)
		h.withPublish()
		a, b := h.draft(), h.draft()

		got, err := h.loop.CreateBatch(t.Context(), h.task.ProjectID, "Tab bar", []int64{a.ID, b.ID}, true)
		require.NoError(t, err)
		require.NotNil(t, got.StartedAt)
		assert.Equal(t, got.CreatedAt, *got.StartedAt)
		assert.Equal(t, int64(1), got.Version, "one write")
		assert.Equal(t, got, h.readBatch(got.ID))

		for _, id := range []int64{a.ID, b.ID} {
			assert.Equal(t, []string{"batch_joined Tab bar"}, h.batchEvents(id))
		}

		snap, err := h.loop.Snapshot(t.Context(), a.ID)
		require.NoError(t, err)
		assert.Equal(t, engine.BatchAction{Kind: engine.KindStart, Task: a.ID, Why: engine.DecideBatch(*snap.Batch).Why}, engine.DecideBatch(*snap.Batch))
	})

	t.Run("on a project that does not publish", func(t *testing.T) {
		h := newHarness(t)
		a := h.draft()

		_, err := h.loop.CreateBatch(t.Context(), h.task.ProjectID, "Tab bar", []int64{a.ID}, true)
		require.ErrorIs(t, err, engine.ErrRefused)

		bs, err := h.store.Batches(t.Context(), store.BatchFilter{})
		require.NoError(t, err)
		assert.Empty(t, bs, "no batch is made")
		assert.Empty(t, h.recorded(a.ID), "no join and no leave")
	})
}

// stopAt makes a batch of n tasks under way, each pushing its head of heads,
// whose k-th task stops on a failed verify once the ones before it are
// verified; no task after it has run.
func (h *harness) stopAt(n, k int) (store.Batch, *running) {
	h.t.Helper()

	p := h.project()
	p.Switches["verify_fix"] = false
	require.NoError(h.t, h.store.UpdateProject(h.t.Context(), p))

	b := h.batchUnderWay(n)
	h.scriptBatchPublishes("cavu/tab-bar", slices.Delete(slices.Clone(heads[:n]), k-1, k)...)

	stopped := workDone
	stopped.HeadCommit = heads[k-1]
	h.runner.works = slices.Insert(h.runner.works, k-1, step[engine.WorkResult]{res: stopped})
	h.runner.verifies = append(slices.Repeat([]step[engine.VerifyResult]{{res: verifyOK}}, k-1),
		step[engine.VerifyResult]{res: engine.VerifyResult{Result: engine.ResultFailed, Command: "make test"}})

	s := h.schedule(nil)
	h.eventually(func() bool { return h.statusOf(b.Tasks[k-1]) == engine.StatusBlocked })
	s.passes(h.t, 2)

	return h.readBatch(b.ID), s
}

// cancelledBy asserts the task's one cancel was actor's and names the batch and why.
func (h *harness) cancelledBy(id int64, actor string) {
	h.t.Helper()

	cancels := h.recordedOf(id, engine.HumanCancelled)
	require.Len(h.t, cancels, 1, "task %d", id)
	assert.Equal(h.t, actor, cancels[0].Actor)

	p := payloadOf[engine.HumanCancelledPayload](h.t, cancels[0])
	assert.Equal(h.t, "Tab bar", p.Batch)
	assert.NotEmpty(h.t, p.Why)
}

// over reports whether each task is cancelled and stopped as cancelled, with
// no run open and no home; it may run outside the test's goroutine.
func (h *harness) over(ids ...int64) bool {
	for _, id := range ids {
		es, err := h.store.Events(context.Background(), id, 0, 0)
		f := engine.Reduce(es)

		if err != nil || !f.Cancelled || f.RunOpen || f.Home || f.OpenStop == nil || f.OpenStop.Reason != engine.StopCancelled {
			return false
		}
	}

	return true
}

// Skip this task, at a stop that needs a person: in one write the stopped task
// is cancelled, a person's act naming the batch, and taken out. The next task
// then starts from the same verified commit, with only the verified task
// before it, and pushes into the batch's pull request.
func TestSkip(t *testing.T) {
	h := newHarness(t)
	b, s := h.stopAt(3, 2)
	skipped, next := b.Tasks[1], b.Tasks[2]

	require.NoError(t, h.loop.SkipBatchTask(t.Context(), b.ID, b.Version))

	assert.Equal(t, []int64{b.Tasks[0], next}, h.readBatch(b.ID).Tasks)
	assert.Zero(t, h.placeOf(skipped))
	h.cancelledBy(skipped, "user")

	s.Nudge()
	h.eventually(func() bool { return h.verified(next) && h.over(skipped) })
	s.passes(t, 3)

	calls := h.runCalls(next)
	require.NotEmpty(t, calls)

	for _, c := range calls {
		assert.Equal(t, heads[0], c.cfg.Repo.Start, "%s: from the batch's last verified commit", c.method)
		assert.Equal(t, &engine.BatchContext{Name: "Tab bar", Position: 2, Size: 2, Before: []string{"Step 1"}}, c.cfg.Batch, c.method)
	}

	pubs := h.runner.callsOf("publish")
	require.Len(t, pubs, 2)
	assert.Equal(t, next, pubs[1].task)
	assert.Equal(t, heads[0], pubs[1].pub.Prev, "into the batch's pull request from its head")
	assert.Equal(t, publishedOK.Number, pubs[1].pub.Number)

	v := h.batchView(b.ID, nil)
	assert.True(t, v.Complete)
	assert.Equal(t, 2, v.Verified)
	assert.Empty(t, s.errs())
}

// Finish here, at a stop and while a task runs, with a task verified: in one
// write the current task is cancelled, a person's act naming the batch, and
// taken out with every task behind it, which are plain drafts, and the batch
// is complete with what was verified. The newest verified task's clocks start
// again then, however long ago it was verified: its text is written once
// more, then its whole watch marks the pull request ready.
func TestFinishHere(t *testing.T) {
	t.Run("at a stop", func(t *testing.T) {
		h := newHarness(t)
		b, s := h.stopAt(4, 3)
		watcher, stopped, behind := b.Tasks[1], b.Tasks[2], b.Tasks[3]

		// Two days on, the watcher's newest look shows the checks still running,
		// and a write of the text has failed on it.
		looks := len(h.runner.callsOf("observe"))
		h.clock.Advance(48 * time.Hour)
		s.Nudge()
		h.eventually(func() bool { return len(h.runner.callsOf("observe")) > looks })
		s.passes(t, 2)
		h.addTo(watcher, h.clock.Now(), engine.Stopped, engine.StoppedPayload{Reason: engine.StopSandbox, Explanation: "The runner failed.", Action: engine.ClearRetry})

		require.NoError(t, h.loop.FinishBatch(t.Context(), b.ID, b.Version))

		f := engine.Reduce(h.recorded(watcher))
		assert.False(t, f.PR.Looked, "its watch waits for a look after the person's action")
		assert.Nil(t, f.OpenStop, "its stop is closed")

		row := h.readBatch(b.ID)
		assert.Equal(t, b.Tasks[:2], row.Tasks)
		assert.NotNil(t, row.FinishedAt)
		assert.Nil(t, row.EndedAt, "its merge or close ends it")
		h.cancelledBy(stopped, "user")
		assert.Zero(t, h.placeOf(stopped))
		h.takenOutBy("user", behind)

		finishes := h.recordedOf(watcher, engine.BatchFinished)
		require.Len(t, finishes, 1, "one event on the newest verified task")
		assert.Equal(t, "user", finishes[0].Actor)

		s.Nudge()
		h.eventually(func() bool {
			return slices.Contains(h.described(watcher), engine.DescribedPayload{Tasks: 2, Complete: true}) && h.over(stopped)
		})
		s.passes(t, 3)
		assert.Nil(t, engine.Reduce(h.recorded(watcher)).OpenStop, "no timeout of checks it saw running two days ago")

		h.runner.forge.set(func(o *engine.Observation) { o.Checks = engine.ChecksPassed })
		h.clock.Advance(2 * time.Minute)
		s.Nudge()
		h.eventually(func() bool { return len(h.runner.callsOf("ready")) == 1 })
		s.passes(t, 3)
		assert.Empty(t, h.runCalls(behind))

		v := h.batchView(b.ID, nil)
		assert.True(t, v.Complete)
		assert.Equal(t, engine.StatusInReview, v.Status)
		assert.Empty(t, s.errs())
	})

	t.Run("while a task runs", func(t *testing.T) {
		h := newHarness(t)
		b := h.batchUnderWay(3)
		h.scriptBatchPublishes("cavu/tab-bar", heads[:3]...)
		g := h.gate("work")

		s := h.schedule(nil)
		h.eventually(func() bool { return slices.Equal(g.held("work"), []int64{b.Tasks[0]}) })
		g.let(t, "work", b.Tasks[0])
		h.eventually(func() bool { return slices.Equal(g.held("work"), []int64{b.Tasks[1]}) && h.verified(b.Tasks[0]) })

		// A look shows green checks, which nothing acts on before the batch is complete.
		h.runner.forge.set(func(o *engine.Observation) { o.Checks = engine.ChecksPassed })

		looks := len(h.runner.callsOf("observe"))
		h.clock.Advance(time.Hour)
		s.Nudge()
		h.eventually(func() bool { return len(h.runner.callsOf("observe")) > looks })
		s.passes(t, 2)

		require.NoError(t, h.loop.FinishBatch(t.Context(), b.ID, h.readBatch(b.ID).Version))
		s.Nudge()
		h.eventually(func() bool { return slices.Equal(g.cutOf("work"), []int64{b.Tasks[1]}) && h.over(b.Tasks[1]) }, "its session is cut")

		assert.Equal(t, b.Tasks[:1], h.readBatch(b.ID).Tasks)
		h.cancelledBy(b.Tasks[1], "user")
		assert.Zero(t, h.placeOf(b.Tasks[1]))
		h.takenOutBy("user", b.Tasks[2])
		require.Len(t, h.recordedOf(b.Tasks[0], engine.BatchFinished), 1)

		h.clock.Advance(2 * time.Minute)
		s.Nudge()
		h.eventually(func() bool { return len(h.runner.callsOf("ready")) == 1 })
		s.passes(t, 3)

		assert.Contains(t, h.described(b.Tasks[0]), engine.DescribedPayload{Tasks: 1, Complete: true})

		order := h.runner.trace()
		assert.Less(t, lastOf(order, "describe"), slices.Index(order, "ready"), "the text before the ready-marking")
		assert.Empty(t, h.runCalls(b.Tasks[2]), "nothing for the task behind it")
		assert.Empty(t, s.errs())
	})
}

// Cancel the batch, from its start until it has ended: in one write every task
// that started is cancelled, a person's act naming the batch, a running
// session cut, and stays in the batch; the tasks that never started leave as
// plain drafts; the batch ends. Its pull request stays open and is no longer
// watched, and nothing waits for a person.
func TestCancelBatch(t *testing.T) {
	h := newHarness(t)
	b := h.batchUnderWay(4)
	h.scriptBatchPublishes("cavu/tab-bar", heads[:4]...)
	g := h.gate("work")

	s := h.schedule(nil)

	for _, id := range b.Tasks[:2] {
		h.eventually(func() bool { return slices.Equal(g.held("work"), []int64{id}) })
		g.let(t, "work", id)
	}

	h.eventually(func() bool { return slices.Equal(g.held("work"), []int64{b.Tasks[2]}) && h.verified(b.Tasks[:2]...) })

	require.NoError(t, h.loop.CancelBatch(t.Context(), b.ID, h.readBatch(b.ID).Version))
	s.Nudge()
	h.eventually(func() bool { return slices.Equal(g.cutOf("work"), []int64{b.Tasks[2]}) && h.over(b.Tasks[:3]...) })
	s.passes(t, 3)

	row := h.readBatch(b.ID)
	assert.Equal(t, b.Tasks[:3], row.Tasks, "the tasks that started stay in it")
	assert.NotNil(t, row.CancelledAt)
	assert.NotNil(t, row.EndedAt)

	for _, id := range b.Tasks[:3] {
		h.cancelledBy(id, "user")

		snap, err := h.loop.Snapshot(t.Context(), id)
		require.NoError(t, err)
		assert.False(t, engine.NeedsYou(snap), "task %d", id)
	}

	h.takenOutBy("user", b.Tasks[3])

	v := h.batchView(b.ID, nil)
	cancelled := engine.BatchMark(engine.StatusCancelled)
	assert.Equal(t, engine.StatusCancelled, v.Status)
	assert.Equal(t, []engine.BatchMark{cancelled, cancelled, cancelled}, v.Marks)
	assert.False(t, v.NeedsYou)

	looks := len(h.runner.callsOf("observe"))
	h.clock.Advance(time.Hour)
	s.passes(t, 3)
	assert.Len(t, h.runner.callsOf("observe"), looks, "its pull request is no longer watched")
	assert.Empty(t, s.errs())
}

// A restore of a task cancelled in an ended batch, however the batch ended,
// takes it out of the batch: a plain draft with no recorded base commit.
func TestRestoredMemberIsAPlainDraft(t *testing.T) {
	for name, end := range map[string]func(h *harness, b store.Batch, s *running){
		"by its cancel": func(h *harness, b store.Batch, _ *running) {
			require.NoError(h.t, h.loop.CancelBatch(h.t.Context(), b.ID, b.Version))
		},
		"by a close":           func(h *harness, _ store.Batch, s *running) { h.endPR(s, engine.PRClosed) },
		"by a merge before it": func(h *harness, _ store.Batch, s *running) { h.endPR(s, engine.PRMerged) },
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t)
			b, s := h.stopAt(3, 2)
			end(h, b, s)
			s.Nudge()
			h.eventually(func() bool { return h.ended(b.ID) && h.over(b.Tasks[1]) })
			s.passes(t, 2)

			restored := 0

			for _, id := range b.Tasks[:2] {
				if h.statusOf(id) != engine.StatusCancelled {
					continue
				}

				require.Contains(t, h.readBatch(b.ID).Tasks, id)
				require.NotEmpty(t, h.taskRow(id).BaseCommit, "it ran in the batch")
				h.eventually(func() bool { return h.over(id) })
				require.NoError(t, h.loop.Restore(t.Context(), id))

				assert.Equal(t, engine.StatusDraft, h.statusOf(id))
				assert.Zero(t, h.placeOf(id))
				assert.NotContains(t, h.readBatch(b.ID).Tasks, id)
				assert.Empty(t, h.taskRow(id).BaseCommit)

				restored++
			}

			assert.Positive(t, restored)
			assert.Empty(t, s.errs())
		})
	}
}

// batchActs are a person's three actions on a started batch, in the order
// BatchCan names them.
var batchActs = []struct {
	name string
	do   func(l *engine.Loop, ctx context.Context, b store.Batch) error
}{
	{"skip", func(l *engine.Loop, ctx context.Context, b store.Batch) error {
		return l.SkipBatchTask(ctx, b.ID, b.Version)
	}},
	{"finish", func(l *engine.Loop, ctx context.Context, b store.Batch) error {
		return l.FinishBatch(ctx, b.ID, b.Version)
	}},
	{"cancel", func(l *engine.Loop, ctx context.Context, b store.Batch) error {
		return l.CancelBatch(ctx, b.ID, b.Version)
	}},
}

// written is a batch's row and its tasks' logs, for a test to compare.
type written struct {
	row  store.Batch
	logs map[int64][]store.Event
}

func (h *harness) written(b store.Batch) written {
	h.t.Helper()

	w := written{row: h.readBatch(b.ID), logs: map[int64][]store.Event{}}
	for _, id := range b.Tasks {
		w.logs[id] = h.recorded(id)
	}

	return w
}

// forPerson is a stop that only a person clears.
var forPerson = engine.StoppedPayload{Reason: engine.StopVerifyFailed, Explanation: "Verify failed.", Action: engine.ClearRetry}

// stopFor records forPerson on the batch's task at i.
func (h *harness) stopFor(b store.Batch, i int) store.Batch {
	h.t.Helper()
	h.addTo(b.Tasks[i], now, engine.Stopped, forPerson)

	return h.readBatch(b.ID)
}

// Through a batch's life, what can offers of Skip, Finish here and Cancel the
// batch succeeds, and what it does not is refused and writes nothing.
func TestBatchActionsFollowCan(t *testing.T) {
	fault := engine.StoppedPayload{Reason: engine.StopSandbox, Explanation: "The runner failed.", Action: engine.ClearRetry}

	for _, tc := range []struct {
		state string
		build func(h *harness) store.Batch
		want  [3]bool // skip, finish, cancel
	}{
		{"a draft batch", func(h *harness) store.Batch { return h.batch(h.draft().ID, h.draft().ID) }, [3]bool{}},
		{"started, its first task not yet", func(h *harness) store.Batch {
			return h.startBatch(h.batch(h.draft().ID, h.draft().ID).ID)
		}, [3]bool{false, false, true}},
		{"its first task under way", func(h *harness) store.Batch { return h.startedBatch() }, [3]bool{false, false, true}},
		{"its first task stopped for a person", func(h *harness) store.Batch { return h.stopFor(h.startedBatch(), 0) }, [3]bool{true, false, true}},
		{"its last task to verify stopped for a person", func(h *harness) store.Batch { return h.stopFor(h.batchAt(2, 1), 1) }, [3]bool{false, true, true}},
		{"a fault CAVU retries by itself", func(h *harness) store.Batch {
			b := h.batchAt(3, 1)
			h.addTo(b.Tasks[1], now, engine.Stopped, fault)

			return h.readBatch(b.ID)
		}, [3]bool{false, true, true}},
		{"a task verified, the next under way", func(h *harness) store.Batch { return h.batchAt(3, 1) }, [3]bool{false, true, true}},
		{"complete", func(h *harness) store.Batch { return h.batchAt(2, 2) }, [3]bool{false, false, true}},
		{"its pull request merged", func(h *harness) store.Batch {
			b := h.batchAt(2, 2)
			h.sawPR(b.Tasks[1], engine.Observation{State: engine.PRMerged, Head: heads[1]})

			return h.readBatch(b.ID)
		}, [3]bool{}},
		{"ended", func(h *harness) store.Batch {
			b := h.batchAt(3, 1)
			_, err := h.store.WriteBatch(h.t.Context(), b.ID, store.BatchWrite{Version: -1, CancelledAt: new(now), EndedAt: new(now)})
			require.NoError(h.t, err)

			return h.readBatch(b.ID)
		}, [3]bool{}},
	} {
		t.Run(tc.state, func(t *testing.T) {
			h := newHarness(t)
			can := h.batchView(tc.build(h).ID, nil).Can
			offered := [3]bool{can.Skip, can.Finish, can.Cancel}
			assert.Equal(t, tc.want, offered, "what can offers")

			for i, act := range batchActs {
				h := newHarness(t)
				b := tc.build(h)
				before := h.written(b)

				err := act.do(h.loop, t.Context(), b)
				if offered[i] {
					require.NoError(t, err, act.name)

					continue
				}

				require.ErrorIs(t, err, engine.ErrRefused, act.name)
				assert.Equal(t, before, h.written(b), "%s refused writes nothing", act.name)
			}
		})
	}
}

// breaking is the store whose writes to a batch fail at their last event,
// inside the transaction, once the batch's row and every other event are
// written, as a stop of the server there would.
type breaking struct{ engine.Store }

func (s *breaking) WriteBatch(ctx context.Context, id int64, w store.BatchWrite) (int64, error) {
	w.Appends = slices.Clone(w.Appends)
	last := &w.Appends[len(w.Appends)-1]
	last.Events = slices.Clone(last.Events)
	last.Events[len(last.Events)-1].RunID = 1 << 40 // no such run

	return s.Store.WriteBatch(ctx, id, w)
}

// Each of a person's actions on a batch is one transaction: an append that
// fails inside it leaves the batch's row, its list and every task's log as
// they were.
func TestBatchActionsAreAllOrNothing(t *testing.T) {
	for i, build := range []func(h *harness) store.Batch{
		func(h *harness) store.Batch { return h.stopFor(h.batchAt(3, 1), 1) },
		func(h *harness) store.Batch { return h.stopFor(h.batchAt(4, 2), 2) },
		func(h *harness) store.Batch { return h.batchAt(4, 2) },
	} {
		act := batchActs[i]

		t.Run(act.name, func(t *testing.T) {
			h := newHarness(t)
			b := build(h)
			before := h.written(b)
			h.loop.Store = &breaking{Store: h.spy}

			err := act.do(h.loop, t.Context(), b)
			require.Error(t, err)
			require.NotErrorIs(t, err, engine.ErrRefused, "the write failed, not the action's rule")
			assert.Equal(t, before, h.written(b))
		})
	}
}

// Finish here and Cancel the batch while the current task's session writes
// its progress: the write that loses to it reads again and is made.
func TestBatchActionsBeatAProgressEvent(t *testing.T) {
	for _, act := range batchActs[1:] {
		t.Run(act.name, func(t *testing.T) {
			h := newHarness(t)
			b := h.batchAt(3, 1)
			current := b.Tasks[1]
			h.loop.Store = &joining{Store: h.spy, hook: func() {
				h.addTo(current, now, engine.AgentText, engine.AgentTextPayload{Text: "Reading the code."})
			}}

			require.NoError(t, act.do(h.loop, t.Context(), b))
			h.cancelledBy(current, "user")
		})
	}
}

// listing is the store that has hook run once, just before a read of the
// events of the task at once the batches have been listed.
type listing struct {
	engine.Store

	mu     sync.Mutex
	at     int64
	listed bool
	hook   func()
}

func (s *listing) Batches(ctx context.Context, f store.BatchFilter) ([]store.Batch, error) {
	bs, err := s.Store.Batches(ctx, f)

	s.mu.Lock()
	s.listed = true
	s.mu.Unlock()

	return bs, err
}

func (s *listing) EventsOmitting(ctx context.Context, taskID int64, types ...string) ([]store.Event, error) {
	var hook func()

	s.mu.Lock()
	if s.listed && taskID == s.at {
		hook, s.hook = s.hook, nil
	}
	s.mu.Unlock()

	if hook != nil {
		hook()
	}

	return s.Store.EventsOmitting(ctx, taskID, types...)
}

// Skip or Finish here landing while the scheduler reads the batch's tasks,
// after it read the batch: the task it cancelled and took out is still in the
// list the scheduler holds, which is no close, and nothing is settled.
func TestSettleIsNotFooledByAPersonsWrite(t *testing.T) {
	for _, act := range batchActs[:2] {
		t.Run(act.name, func(t *testing.T) {
			h := newHarness(t)
			b := h.stopFor(h.batchAt(3, 1), 1)
			h.loop.Store = &listing{Store: h.spy, at: b.Tasks[1], hook: func() { assert.NoError(t, act.do(h.loop, context.Background(), b)) }}
			// The pull request as the batch left it, for a look the watcher may take before the stop.
			h.runner.forge = &fakeForge{o: engine.Observation{State: engine.PROpen, Draft: true, Head: heads[0], Checks: engine.ChecksPending}}

			s := h.schedule(nil)
			s.passes(t, 1)
			require.NoError(t, s.stop())
			require.NotEmpty(t, h.recordedOf(b.Tasks[1], engine.HumanCancelled), "the person's action landed in the read")

			for _, id := range b.Tasks {
				for _, e := range h.recordedOf(id, engine.HumanCancelled) {
					assert.Equal(t, "user", e.Actor, "task %d is cancelled by the person's action alone", id)
				}
			}

			assert.True(t, engine.Reduce(h.recorded(b.Tasks[0])).Verified)
			assert.Equal(t, engine.StatusInReview, h.statusOf(b.Tasks[0]), "the verified task is not settled")
			assert.Nil(t, h.readBatch(b.ID).EndedAt)
		})
	}
}

// A person's action at a version the batch has left is a conflict and writes
// nothing; at the version read it is made.
func TestStaleVersionRefused(t *testing.T) {
	for _, act := range batchActs {
		t.Run(act.name, func(t *testing.T) {
			h := newHarness(t)
			b := h.stopFor(h.batchAt(3, 1), 1)
			before := h.written(b)

			stale := b
			stale.Version--

			require.ErrorIs(t, act.do(h.loop, t.Context(), stale), store.ErrConflict)
			assert.Equal(t, before, h.written(b))
			require.NoError(t, act.do(h.loop, t.Context(), b))
		})
	}
}

func TestCodexBatchChainsVerifiedChangesWithDistinctSessions(t *testing.T) {
	h := newHarness(t)
	h.selectCodex()
	b := h.batchUnderWay(3)
	heads := []string{"aaa111", "bbb222", "ccc333"}
	h.scriptBatchPublishes("cavu/tab-bar", heads...)
	h.runner.onCall = func(c call) {
		if c.method != "work" {
			return
		}

		claim := c.cfg.Claim
		assert.NoError(t, h.loop.BindThread(t.Context(), claim, "", "worker-"+c.work.SessionID))
		assert.NoError(t, h.loop.ReserveInference(t.Context(), claim, 1))
	}
	s := h.schedule(nil)
	h.eventually(func() bool { return h.verified(b.Tasks...) })
	require.NoError(t, s.stop())

	sessions := map[string]bool{}

	var previous string

	for i, id := range b.Tasks {
		var got []string
		for _, c := range h.runCalls(id) {
			got = append(got, c.method)
			require.Equal(t, id, c.cfg.TaskID)
			require.Equal(t, previous, c.cfg.Repo.Start)

			if c.method == "verify" {
				require.Equal(t, heads[i], c.cfg.Verify.Commit)
			}

			if c.method != "work" {
				require.Empty(t, c.cfg.Claim.ID)

				continue
			}

			require.Equal(t, engine.HarnessCodex, c.cfg.Harness)
			require.False(t, c.work.Resume)
			require.Empty(t, c.cfg.ThreadID)
			require.NotEmpty(t, c.work.SessionID)
			require.False(t, sessions[c.work.SessionID])
			require.Equal(t, c.work.SessionID, c.cfg.Claim.SessionID)
			sessions[c.work.SessionID] = true
		}

		require.Equal(t, []string{"prepare", "work", "verify", "export", "publish"}, got)
		require.Len(t, h.recordedOf(id, engine.ThreadBound), 1)
		require.Len(t, h.recordedOf(id, engine.TurnReserved), 1)

		previous = heads[i]
	}

	require.Equal(t, previous, h.batchView(b.ID, nil).PullRequest.Head)
}
