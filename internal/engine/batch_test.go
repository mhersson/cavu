package engine_test

import (
	"reflect"
	"slices"
	"testing"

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
