package engine_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// readsStore records the task of each EventsOmitting call.
type readsStore struct {
	engine.Store

	reads     []int64
	lastReads []int64
}

func (s *readsStore) LastEventID(ctx context.Context, taskID int64) (int64, error) {
	s.lastReads = append(s.lastReads, taskID)

	return s.Store.LastEventID(ctx, taskID)
}

func (s *readsStore) EventsOmitting(ctx context.Context, taskID int64, omit ...string) ([]store.Event, error) {
	s.reads = append(s.reads, taskID)

	return s.Store.EventsOmitting(ctx, taskID, omit...)
}

// stopTask records a stop on the task as the engine would.
func (h *harness) stopTask(id int64, p engine.StoppedPayload) {
	h.t.Helper()

	raw, err := json.Marshal(p)
	require.NoError(h.t, err)

	_, err = h.store.Append(h.t.Context(), id, -1, []store.Event{{Type: engine.Stopped, Actor: "engine", Payload: raw}}, nil)
	require.NoError(h.t, err)
}

func TestPausesFollowTheStore(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	endpoint, limited, alsoLimited := h.started(), h.started(), h.started()
	resets := now.Add(time.Hour)

	h.stopTask(endpoint.ID, engine.StoppedPayload{Reason: engine.StopEndpoint, Action: engine.ClearRetry})
	h.stopTask(alsoLimited.ID, engine.StoppedPayload{Reason: engine.StopUsageLimit, Action: engine.ClearNone, ResetsAt: resets})
	h.stopTask(limited.ID, engine.StoppedPayload{Reason: engine.StopUsageLimit, Action: engine.ClearNone, ResetsAt: resets})

	s := &readsStore{Store: h.store}

	var p engine.Pauses

	require.NoError(t, p.Read(ctx, s))
	assert.ElementsMatch(t, []int64{h.task.ID, endpoint.ID, limited.ID, alsoLimited.ID}, s.reads, "the first read reads every task")

	got := p.Of(h.task.ID, nil)
	assert.Equal(t, endpoint.ID, got.EndpointTask)
	assert.True(t, resets.Equal(got.LimitedUntil), got.LimitedUntil)
	assert.Equal(t, limited.ID, got.LimitedBy, "of two limits that reset together, the lower task names the pause")
	assert.Zero(t, p.Of(endpoint.ID, nil).EndpointTask, "a task's own stop does not pause it")
	assert.Equal(t, alsoLimited.ID, p.Of(limited.ID, nil).LimitedBy, "a task's own stop does not pause it")

	s.reads = nil
	require.NoError(t, p.Read(ctx, s))
	assert.Empty(t, s.reads, "a task with no new event is not read again")

	require.NoError(t, h.loop.Retry(ctx, endpoint.ID))
	require.NoError(t, p.Read(ctx, s))
	assert.Equal(t, []int64{endpoint.ID}, s.reads, "only the task with a new event is read")
	assert.Zero(t, p.Of(h.task.ID, nil).EndpointTask, "a retry lifts the pause")
}

func TestPausesFollowTheSessionAccount(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	from := &engine.Selection{Harness: engine.HarnessCodex, Mode: "subscription", Connection: "account-A"}
	h.addTo(h.task.ID, now, engine.RunStarted, engine.RunStartedPayload{Reason: "initial", Selection: from})
	h.stopTask(h.task.ID, engine.StoppedPayload{Reason: engine.StopUsageLimit, ResetsAt: now.Add(time.Hour)})

	var p engine.Pauses
	require.NoError(t, p.Read(ctx, h.store))
	assert.Equal(t, h.task.ID, p.Of(100, from).LimitedBy)
	assert.Zero(t, p.Of(100, &engine.Selection{Harness: engine.HarnessClaudeCode, Mode: "subscription"}))
	assert.Zero(t, p.Of(100, &engine.Selection{Harness: engine.HarnessCodex, Mode: "subscription", Connection: "account-B"}))
}

func TestCodexPauseOnSchedulerRestart(t *testing.T) {
	for _, outcome := range []string{engine.OutcomeUsageLimit, engine.OutcomeRestricted, engine.OutcomeEndpointFailed, engine.OutcomeUnsupported} {
		t.Run(outcome, func(t *testing.T) {
			ctx := t.Context()
			h := newHarness(t)
			h.selectCodex()
			h.set("concurrency", "2")
			h.runner.works = []step[engine.WorkResult]{{res: engine.WorkResult{Outcome: outcome}}}
			status, err := h.run(ctx)
			require.NoError(t, err)
			require.Equal(t, engine.StatusBlocked, status)

			replay, claude := h.draft(), h.draft()
			replay.ReplayID = 1
			claude.Overrides = map[string]string{"harness": engine.HarnessClaudeCode, "model_work": "model-a"}

			for _, task := range []store.Task{replay, claude} {
				require.NoError(t, h.store.UpdateTask(ctx, task))
				h.startTask(task.ID)
			}

			done := workDone
			done.Usage = []store.Usage{{Source: "agent", Model: "model-a", CostEstimateUSD: 0.125}}
			h.runner.works = []step[engine.WorkResult]{{res: done}, {res: done}}

			var p engine.Pauses
			require.NoError(t, p.Read(ctx, h.store))
			sel := h.runStarts()[0].Selection
			shared := p.Of(replay.ID, sel)
			want := engine.Pause{}

			switch outcome {
			case engine.OutcomeUsageLimit:
				want.LimitedBy, want.LimitedUntil = h.task.ID, now.Add(30*time.Minute)
				require.Zero(t, h.lastStop().ResetsAt)
			case engine.OutcomeRestricted:
				want.EndpointTask = h.task.ID
			}

			require.Equal(t, want, shared)

			r := h.schedule(nil)
			h.eventually(func() bool { return h.inReview(claude.ID) })
			r.passes(t, 2)
			require.Equal(t, shared, r.Paused(replay.ID, sel))

			if want != (engine.Pause{}) {
				require.Empty(t, h.runner.callsFor(replay.ID))
				require.NotEmpty(t, r.Waiting(replay.ID))
			} else {
				h.eventually(func() bool { return h.inReview(replay.ID) })
			}

			require.NoError(t, r.stop())
			require.Empty(t, r.errs())

			v := h.viewOf(claude.ID, nil)
			require.Zero(t, v.CostMissingSessions)
			require.InDelta(t, 0.125, v.CostEstimateUSD, 1e-9)
		})
	}
}

func TestPersistentQuotaAndRestrictedReviewClearIndependently(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.withReview()
	h.runner.works = make([]step[engine.WorkResult], 3)

	for i := range h.runner.works {
		h.runner.works[i].res.Outcome = engine.OutcomeUsageLimit
	}

	for range 3 {
		status, err := h.run(ctx)
		require.NoError(t, err)
		require.Equal(t, engine.StatusBlocked, status)
		h.clock.Advance(engine.UsageLimitFallback)
	}

	view := h.viewOf(h.task.ID, nil)
	require.Equal(t, engine.ClearRetry, view.Needs)
	require.Nil(t, view.WaitingUntil)
	require.Equal(t, engine.StopUsageLimit, view.Stop.Reason)

	peer := h.started()
	h.runner.reviews = []step[engine.ReviewResult]{{res: engine.ReviewResult{Outcome: engine.OutcomeRestricted}}}
	status, err := h.loop.RunTask(ctx, peer.ID)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)
	require.Equal(t, engine.ClearRetry, h.viewOf(peer.ID, nil).Needs)

	var p engine.Pauses
	require.NoError(t, p.Read(ctx, h.store))
	h.loop.Paused = p.Of

	sel := h.runStarts()[0].Selection
	require.Equal(t, engine.Pause{LimitedBy: h.task.ID, EndpointTask: peer.ID}, p.Of(999, sel))
	require.NoError(t, h.loop.Retry(ctx, peer.ID))
	require.NoError(t, p.Read(ctx, h.store))
	require.Equal(t, engine.Pause{LimitedBy: h.task.ID}, p.Of(peer.ID, sel))

	snap, err := h.loop.Snapshot(ctx, peer.ID)
	require.NoError(t, err)
	require.Equal(t, engine.KindWait, engine.Decide(snap).Kind)

	require.NoError(t, h.loop.Retry(ctx, h.task.ID))
	require.NoError(t, p.Read(ctx, h.store))
	require.Zero(t, p.Of(999, sel))

	status, err = h.loop.RunTask(ctx, peer.ID)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)
	require.Len(t, h.runner.callsOf("review"), 2)
	require.Zero(t, engine.Reduce(h.events()).UsageChecks)
}

func TestPeerPauseRetriesTheUnsentStepWithoutFaults(t *testing.T) {
	for _, method := range []string{"work", "review"} {
		t.Run(method, func(t *testing.T) {
			ctx := t.Context()
			h := newHarness(t)
			h.selectCodex()

			if method == "work" {
				h.withDefaultSwitches()

				paused := step[engine.WorkResult]{res: engine.WorkResult{Outcome: engine.OutcomePaused}}
				h.runner.works = []step[engine.WorkResult]{paused, paused, {res: engine.WorkResult{Outcome: engine.OutcomeBlocked}}}
			} else {
				h.withReview()

				paused := step[engine.ReviewResult]{res: engine.ReviewResult{Outcome: engine.OutcomePaused}}
				h.runner.reviews = []step[engine.ReviewResult]{paused, paused}
			}

			var hold engine.Pause

			h.loop.Paused = func(int64, *engine.Selection) engine.Pause { return hold }
			h.runner.onCall = func(c call) {
				if c.method != method {
					return
				}

				if c.cfg.ThreadID == "" {
					require.NoError(t, h.loop.BindThread(ctx, c.cfg.Claim, "", c.cfg.Claim.ID))
				}

				hold = engine.Pause{LimitedBy: 99, LimitedUntil: now.Add(time.Hour)}

				require.ErrorIs(t, h.loop.ReserveInference(ctx, c.cfg.Claim, 1), engine.ErrInferencePaused)
			}

			for i := range 2 {
				status, err := h.run(ctx)
				require.NoError(t, err)
				require.Equal(t, engine.StatusRunning, status)
				require.Len(t, h.runner.callsOf(method), i+1)
				require.Empty(t, h.eventsOf(engine.Stopped))
				require.Empty(t, h.eventsOf(engine.TurnReserved))
				snap, err := h.loop.Snapshot(ctx, h.task.ID)
				require.NoError(t, err)
				require.Zero(t, snap.Facts.Faults)
				require.Zero(t, snap.Facts.UsageChecks)
				require.Equal(t, hold.LimitedUntil, engine.Decide(snap).Until)
				hold = engine.Pause{}
			}

			h.runner.onCall = nil
			_, err := h.run(ctx)
			require.NoError(t, err)
			require.Len(t, h.runner.callsOf(method), 2)
			h.clock.Advance(30 * time.Second)
			_, err = h.run(ctx)
			require.NoError(t, err)
			require.Len(t, h.runner.callsOf(method), 3)

			if method == "work" {
				c := h.lastCall(method)
				require.Equal(t, engine.ModeReadiness, c.work.Mode)
				require.False(t, c.work.Resume)
				require.NotEmpty(t, c.cfg.ThreadID)
			} else {
				require.Len(t, h.runner.callsOf("work"), 1)
				require.Len(t, h.runner.callsOf("export"), 1)
			}
		})
	}
}

func TestSuccessfulSessionsResetQuotaChecks(t *testing.T) {
	check := stopEv(t, engine.StoppedPayload{Reason: engine.StopUsageLimit, NextCheck: now.Add(engine.UsageLimitFallback)})
	limited := ev(engine.SessionEnded, `{"outcome":"usage_limit"}`)

	for _, success := range []store.Event{doneChanged, ev(engine.SessionEnded, `{"outcome":"ready"}`), fullReview(t)} {
		events := preparedRun(firstSession, limited, check, firstSession, limited, check)
		require.Equal(t, 2, engine.Reduce(events).UsageChecks)
		require.Zero(t, engine.Reduce(append(events, success)).UsageChecks)
	}
}

func TestRepeatedPeerPausesStopOnlyTheAffectedTask(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.importOn(false)
	h.clock.Advance(time.Minute)
	h.deliver(issueAt(7, 7, h.clock.Now()))
	id := h.imported(7).ID

	// A peer can release its hold before the engine sees the denied admission.
	for range 3 {
		h.runner.works = append(h.runner.works, step[engine.WorkResult]{res: engine.WorkResult{Outcome: engine.OutcomePaused}})
		h.screen(id, engine.ScreenResult{Outcome: engine.ScreenIncomplete, Failure: engine.OutcomePaused})
		h.clock.Advance(time.Minute)
	}

	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusRunning, status)
	h.clock.Advance(time.Minute)
	status, err = h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)
	require.Equal(t, engine.StopAgentError, h.lastStop().Reason)
	require.Equal(t, engine.ClearRetry, h.viewOf(h.task.ID, nil).Needs)
	require.Equal(t, engine.NeedsScreen, h.viewOf(id, nil).Needs)
	h.screen(id)
	require.Len(t, h.runner.callsOf("screen"), 3)

	var p engine.Pauses
	require.NoError(t, p.Read(ctx, h.store))
	require.Zero(t, p.Of(999, h.runStarts()[0].Selection))
	require.NoError(t, h.loop.Retry(ctx, h.task.ID))
	require.NoError(t, h.loop.Retry(ctx, id))
	h.screen(id, engine.ScreenResult{Outcome: engine.ScreenPass})
	require.Equal(t, engine.ImportPassed, h.viewOf(id, nil).Issue.Screen)
	status, err = h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)
}

func TestUpgradeScopesAnOpenPauseToTheOldMode(t *testing.T) {
	h := newHarness(t)
	h.keyMode()
	h.seed(ev(engine.RunStarted, `{"reason":"initial"}`))
	h.stopTask(h.task.ID, engine.StoppedPayload{Reason: engine.StopEndpoint, Action: engine.ClearRetry})
	h.upgradeSelection()
	h.set("endpoint_mode", "subscription")

	var p engine.Pauses
	require.NoError(t, p.Read(t.Context(), h.store))
	assert.Equal(t, h.task.ID, p.Of(100, &engine.Selection{Harness: engine.HarnessClaudeCode, Mode: "key"}).EndpointTask)
	assert.Zero(t, p.Of(100, &engine.Selection{Harness: engine.HarnessClaudeCode, Mode: "subscription"}))
}

func TestLegacyPauseWithoutModeHoldsOnlyClaude(t *testing.T) {
	h := newHarness(t)
	h.set("endpoint_mode", "")
	h.seed(ev(engine.RunStarted, `{"reason":"initial"}`))
	h.stopTask(h.task.ID, engine.StoppedPayload{Reason: engine.StopEndpoint, Action: engine.ClearRetry})
	h.upgradeSelection()

	var p engine.Pauses
	require.NoError(t, p.Read(t.Context(), h.store))

	for _, mode := range []string{"key", "subscription"} {
		assert.Equal(t, h.task.ID, p.Of(100, &engine.Selection{Harness: engine.HarnessClaudeCode, Mode: mode}).EndpointTask)
	}

	assert.Zero(t, p.Of(100, &engine.Selection{Harness: engine.HarnessCodex, Mode: "subscription"}))
}
