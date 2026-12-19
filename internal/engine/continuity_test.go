package engine_test

import (
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/stretchr/testify/require"
)

func TestRetryAfterLastTurnBeforeReview(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.withReview()
	h.set("task_max_turns", "1")
	h.runner.onCall = func(c call) {
		if c.method == "work" || c.method == "review" {
			require.NoError(t, h.loop.BindThread(ctx, c.cfg.Claim, "", c.method))
			require.NoError(t, h.loop.ReserveInference(ctx, c.cfg.Claim, 1))
		}
	}

	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)
	require.Equal(t, engine.StopBudget, h.lastStop().Reason)
	require.Empty(t, h.runner.callsOf("review"))

	require.NoError(t, h.loop.Retry(ctx, h.task.ID))
	status, err = h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)
	require.Len(t, h.runner.callsOf("work"), 1)
	require.Len(t, h.runner.callsOf("verify"), 1)
	require.Equal(t, workDone.HeadCommit, h.lastCall("review").review.Head)
	require.True(t, payloadOf[engine.SessionEndedPayload](t, h.eventsOf(engine.SessionEnded)[0]).CostMissing)
	require.True(t, payloadOf[engine.ReviewEndedPayload](t, h.eventsOf(engine.ReviewEnded)[0]).CostMissing)
}

func TestRetryAfterTimeRunsOutBeforeReviewFix(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.withReview()
	h.set("task_timeout_minutes", "1")
	h.runner.reviews = []step[engine.ReviewResult]{{res: found}}
	h.runner.onCall = func(c call) {
		if c.method == "review" {
			h.clock.Advance(time.Minute)
		}
	}

	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)
	require.Equal(t, engine.StopTimeout, h.lastStop().Reason)

	require.NoError(t, h.loop.Retry(ctx, h.task.ID))
	status, err = h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)

	fix := h.lastCall("work").work
	require.Equal(t, engine.ModeFixReview, fix.Mode)
	require.Equal(t, []engine.Finding{important}, fix.Findings)
}

func limitedFollowup(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t)
	h.selectCodex()
	h.runner.onCall = func(c call) {
		if c.method == "work" {
			require.NoError(t, h.loop.BindThread(t.Context(), c.cfg.Claim, "", "worker"))
		}
	}
	h.watching()
	h.runner.onCall = nil
	reset := h.clock.Now().Add(30 * time.Second)
	h.runner.works = []step[engine.WorkResult]{{res: engine.WorkResult{Outcome: engine.OutcomeUsageLimit, ResetsAt: reset}}}
	require.Equal(t, engine.StatusBlocked, h.lookAt(askedAt("head456", "c1")))
	require.Equal(t, engine.StopUsageLimit, h.lastStop().Reason)

	snap, err := h.loop.Snapshot(t.Context(), h.task.ID)
	require.NoError(t, err)

	a := engine.Decide(snap)
	require.Equal(t, engine.KindWait, a.Kind)
	require.True(t, a.Until.Equal(reset))

	return h
}

func TestSchedulerWatchesPullRequestDuringQuotaWait(t *testing.T) {
	h := limitedFollowup(t)
	h.runner.observes = []step[engine.Observation]{{res: engine.Observation{State: engine.PRMerged, Head: "head456"}}}
	s := h.schedule(nil)
	h.eventually(func() bool { return h.statusOf(h.task.ID) == engine.StatusDone })
	require.NoError(t, s.stop())
	require.Len(t, h.runner.callsOf("work"), 2)
}

func TestSchedulerResumesBeforeNextLook(t *testing.T) {
	h := limitedFollowup(t)
	h.runner.observes = []step[engine.Observation]{{res: askedAt("head456", "c1")}}
	looks := h.logLooks()
	g := h.gate("work")
	s := h.schedule(nil)
	h.eventually(func() bool { return len(looks.offsets()) == 1 })
	h.clock.Advance(30 * time.Second)
	s.Nudge()
	h.eventually(func() bool { return len(g.held("work")) == 1 })
	require.NoError(t, s.stop())
	require.Len(t, looks.offsets(), 1)
}

func TestTakeoverDuringQuotaWait(t *testing.T) {
	ctx := t.Context()
	h := limitedFollowup(t)
	h.observe(askedAt("foreign", "c1"))
	h.clock.Advance(30 * time.Second)
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)
	require.Equal(t, engine.StopTakenOver, h.lastStop().Reason)
	require.Len(t, h.runner.callsOf("work"), 2)

	// A new follow-up shares the worker, but its recovery must use the new request.
	require.NoError(t, h.loop.Retry(ctx, h.task.ID))
	h.observe(askedAt("foreign", "c1", "c2"))
	lost := h.loseResult(engine.SessionEnded)
	_, err = h.run(ctx)
	require.ErrorIs(t, err, lost)

	first := h.lastCall("work")
	require.Len(t, first.work.Comments, 1)
	require.Equal(t, "c2", first.work.Comments[0].ID)

	h.spy.failAppend = nil
	h.runner.works = []step[engine.WorkResult]{{res: engine.WorkResult{Outcome: engine.OutcomeBlocked, Questions: []string{"Port?"}}}}
	status, err = h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)

	again := h.lastCall("work")
	require.True(t, again.cfg.Recover)
	require.Equal(t, first.cfg.MessageID, again.cfg.MessageID)
	require.Equal(t, first.work, again.work)
}
