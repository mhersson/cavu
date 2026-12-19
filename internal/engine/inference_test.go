package engine_test

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/auth"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInferenceOneTurnLeft(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.set("task_max_turns", "1")

	h.runner.onCall = func(c call) {
		if c.method != "work" {
			require.Empty(t, c.cfg.Claim)

			return
		}

		claim := c.cfg.Claim
		require.NotEmpty(t, claim.ID)
		require.Equal(t, 1, claim.Limit)
		require.Equal(t, h.task.ID, claim.TaskID)
		require.Equal(t, c.runID, claim.RunID)
		require.Equal(t, "beta", claim.Model)
		require.Equal(t, c.cfg.Connection, claim.Connection)
		require.Equal(t, claim, payloadOf[engine.SessionStartedPayload](t, h.eventsOf(engine.SessionStarted)[0]).Claim)
		h.add(c.runID, engine.AgentText, "agent", "{}")
		require.NoError(t, h.loop.BindThread(ctx, claim, "", "work-thread"))

		done := make(chan error, 2)

		for _, seq := range []int{1, 2} {
			go func() { done <- h.loop.ReserveInference(ctx, claim, seq) }()
		}

		first, second := <-done, <-done
		if first != nil {
			first, second = second, first
		}

		require.NoError(t, first)
		require.True(t, errors.Is(second, engine.ErrInferenceLimit) || errors.Is(second, engine.ErrInferenceStale))
		require.ErrorIs(t, h.loop.ReserveInference(ctx, claim, 2), engine.ErrInferenceLimit)
		require.Equal(t, 1, engine.Reduce(h.events()).Turns)
	}
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)
	require.Equal(t, happyTrace, h.runner.trace())
	require.Len(t, h.eventsOf(engine.TurnReserved), 1)
	require.Equal(t, 1, payloadOf[engine.SessionEndedPayload](t, h.eventsOf(engine.SessionEnded)[0]).Turns)
	require.Equal(t, 1, engine.Reduce(h.events()).Turns)
	count, _ := engine.TurnsAndDuration(h.events())
	require.Equal(t, 1, count)
}

func TestInferenceHonorsPeerPauseBetweenTurns(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()

	var pauses engine.Pauses

	h.loop.Paused = pauses.Of
	h.runner.onCall = func(c call) {
		if c.method != "work" {
			return
		}

		claim := c.cfg.Claim
		require.NoError(t, h.loop.BindThread(ctx, claim, "", "worker"))
		require.NoError(t, h.loop.ReserveInference(ctx, claim, 1))

		peer := h.started()
		h.addTo(peer.ID, now, engine.RunStarted, h.runStarts()[0])
		h.stopTask(peer.ID, engine.StoppedPayload{Reason: engine.StopUsageLimit, NextCheck: now.Add(engine.UsageLimitFallback)})
		require.NoError(t, pauses.Read(ctx, h.store))
		require.ErrorIs(t, h.loop.ReserveInference(ctx, claim, 2), engine.ErrInferencePaused)
		h.clock.Advance(engine.UsageLimitFallback)
		require.NoError(t, h.loop.ReserveInference(ctx, claim, 2))

		h.stopTask(peer.ID, engine.StoppedPayload{Reason: engine.StopEndpoint, Action: engine.ClearRetry})
		require.NoError(t, pauses.Read(ctx, h.store))
		require.ErrorIs(t, h.loop.ReserveInference(ctx, claim, 3), engine.ErrInferencePaused)
		require.Len(t, h.eventsOf(engine.TurnReserved), 2)
	}
	_, err := h.run(ctx)
	require.NoError(t, err)
	require.Len(t, h.runner.callsOf("export"), 1)
}

func TestInferenceChecksBindingAndSequence(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.withReview()
	h.set("model_review", "review-model")
	h.set("task_max_turns", "3")

	var worker engine.InferenceClaim

	h.runner.onCall = func(c call) {
		claim := c.cfg.Claim
		switch c.method {
		case "work":
			worker = claim
			require.Equal(t, 3, claim.Limit)
			require.ErrorIs(t, h.loop.ReserveInference(ctx, claim, 1), engine.ErrInferenceStale)

			for _, change := range []func(*engine.InferenceClaim){
				func(x *engine.InferenceClaim) { x.Connection = "other" },
				func(x *engine.InferenceClaim) { x.Model = "other" },
				func(x *engine.InferenceClaim) { x.RunID++ },
				func(x *engine.InferenceClaim) { x.TaskID++ },
				func(x *engine.InferenceClaim) { x.Limit++ },
				func(x *engine.InferenceClaim) { x.ID += "x" },
				func(x *engine.InferenceClaim) { x.MessageID += "x" },
				func(x *engine.InferenceClaim) { x.SessionID += "x" },
				func(x *engine.InferenceClaim) { x.Screen = true },
			} {
				bad := claim
				change(&bad)
				require.ErrorIs(t, h.loop.BindThread(ctx, bad, "", "work-thread"), engine.ErrInferenceStale)
				require.ErrorIs(t, h.loop.ReserveInference(ctx, bad, 1), engine.ErrInferenceStale)
			}

			old := h.loop.CodexConnection
			h.loop.CodexConnection = func(context.Context) (string, error) { return "other", nil }
			require.ErrorIs(t, h.loop.BindThread(ctx, claim, "", "work-thread"), engine.ErrInferenceStale)
			require.ErrorIs(t, h.loop.ReserveInference(ctx, claim, 1), engine.ErrInferenceStale)
			h.loop.CodexConnection = old
			require.NoError(t, h.loop.BindThread(ctx, claim, "", "work-thread"))

			require.ErrorIs(t, h.loop.ReserveInference(ctx, claim, 0), engine.ErrInferenceStale)
			require.ErrorIs(t, h.loop.ReserveInference(ctx, claim, 2), engine.ErrInferenceStale)
			require.NoError(t, h.loop.ReserveInference(ctx, claim, 1))
			require.ErrorIs(t, h.loop.ReserveInference(ctx, claim, 1), engine.ErrInferenceStale)
			require.NoError(t, h.loop.ReserveInference(ctx, claim, 2))
		case "review":
			require.NotEqual(t, worker.ID, claim.ID)
			require.Equal(t, "review-model", claim.Model)
			require.Equal(t, 1, claim.Limit)
			require.ErrorIs(t, h.loop.ReserveInference(ctx, worker, 3), engine.ErrInferenceStale)
			require.ErrorIs(t, h.loop.ReserveInference(ctx, claim, 1), engine.ErrInferenceStale)
			require.ErrorIs(t, h.loop.BindThread(ctx, claim, "", "work-thread"), engine.ErrInferenceStale)
			require.NoError(t, h.loop.BindThread(ctx, claim, "", "review-thread"))
			require.NoError(t, h.loop.ReserveInference(ctx, claim, 1))
			require.ErrorIs(t, h.loop.ReserveInference(ctx, claim, 2), engine.ErrInferenceLimit)
		default:
			require.Empty(t, claim)
		}
	}
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)
	require.Equal(t, 1, payloadOf[engine.ReviewEndedPayload](t, h.eventsOf(engine.ReviewEnded)[0]).Turns)
	require.Equal(t, 3, engine.Reduce(h.events()).Turns)
	turns, _ := engine.TurnsAndDuration(h.events())
	require.Equal(t, 3, turns)
	require.ErrorIs(t, h.loop.ReserveInference(ctx, h.lastCall("review").cfg.Claim, 2), engine.ErrInferenceStale)
}

func TestInferenceAcrossResumes(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.withPublish()
	h.set("task_max_turns", "3")
	h.runner.works = []step[engine.WorkResult]{{res: engine.WorkResult{Outcome: engine.OutcomeBlocked, Questions: []string{"Which port?"}}}}

	var last engine.InferenceClaim

	h.runner.onCall = func(c call) {
		if c.method != "work" {
			return
		}

		if last.ID != "" {
			require.True(t, c.work.Resume)
			require.Equal(t, "work-thread", c.cfg.ThreadID)
			require.NotEqual(t, last.MessageID, c.cfg.MessageID)
			require.Equal(t, []string{"8080"}, c.cfg.PriorAnswers)
			require.NotEqual(t, last.ID, c.cfg.Claim.ID)
			require.ErrorIs(t, h.loop.ReserveInference(ctx, last, 2), engine.ErrInferenceStale)
		} else {
			require.Empty(t, c.cfg.ThreadID)
			require.NoError(t, h.loop.BindThread(ctx, c.cfg.Claim, "", "work-thread"))
		}

		require.False(t, c.cfg.Recover)
		last = c.cfg.Claim
		h.add(c.runID, engine.AgentStarted, "runner", "{}")

		if c.work.Mode == engine.ModeFixCI {
			h.add(c.runID, engine.PRObserved, "runner", `{"state":"open","head":"head456","checks":"pending"}`)
		}

		require.NoError(t, h.loop.ReserveInference(ctx, last, 1))
	}
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)
	require.NoError(t, h.loop.Answer(ctx, h.task.ID, "8080"))
	status, err = h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)
	h.fixes("fix789")
	require.Equal(t, engine.StatusInReview, h.lookAt(checksFailed))
	require.Equal(t, engine.ModeFixCI, h.lastCall("work").work.Mode)
	require.Equal(t, 2, last.Limit)
	require.Equal(t, 2, engine.Reduce(h.events()).Turns)
	turns, _ := engine.TurnsAndDuration(h.events())
	require.Equal(t, 3, turns)
}

func TestInferenceDuplicateRace(t *testing.T) {
	h := newHarness(t)
	h.selectCodex()
	h.runner.onCall = func(c call) {
		if c.method != "work" {
			return
		}

		require.NoError(t, h.loop.BindThread(t.Context(), c.cfg.Claim, "", "work-thread"))

		ready := make(chan struct{})
		arrived := make(chan struct{}, 2)
		h.spy.rival = func(_ int) (store.Event, bool) {
			arrived <- struct{}{}

			<-ready

			return store.Event{}, false
		}
		done := make(chan error, 2)

		for range 2 {
			go func() { done <- h.loop.ReserveInference(t.Context(), c.cfg.Claim, 1) }()
		}

		<-arrived
		<-arrived
		close(ready)

		first, second := <-done, <-done
		h.spy.rival = nil

		if first != nil {
			first, second = second, first
		}

		require.NoError(t, first)
		require.ErrorIs(t, second, engine.ErrInferenceStale)
		require.NoError(t, h.loop.ReserveInference(t.Context(), c.cfg.Claim, 2))
	}
	_, err := h.run(t.Context())
	require.NoError(t, err)
	require.Len(t, h.eventsOf(engine.TurnReserved), 2)
}

func TestInferenceClaudeEventsHaveNoClaim(t *testing.T) {
	h := newHarness(t)
	h.withReview()
	_, err := h.run(t.Context())
	require.NoError(t, err)

	for _, typ := range []string{engine.SessionStarted, engine.ReviewStarted} {
		start := h.eventsOf(typ)
		require.Len(t, start, 1)
		require.NotContains(t, payloadOf[map[string]any](t, start[0]), "claim")
	}

	require.Empty(t, h.eventsOf(engine.TurnReserved))
}

func TestInferenceCancellationWinsAppend(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.runner.onCall = func(c call) {
		if c.method != "work" {
			return
		}

		require.NoError(t, h.loop.BindThread(ctx, c.cfg.Claim, "", "work-thread"))
		h.spy.rival = func(_ int) (store.Event, bool) {
			h.spy.rival = nil

			return store.Event{Type: engine.HumanCancelled, Actor: "user"}, true
		}
		require.ErrorIs(t, h.loop.ReserveInference(ctx, c.cfg.Claim, 1), engine.ErrInferenceStale)
	}
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusCancelled, status)
	require.Empty(t, h.eventsOf(engine.TurnReserved))
	require.Zero(t, engine.Reduce(h.events()).Turns)
}

func TestInferenceChargeSurvivesRestart(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.set("task_max_turns", "1")

	lost := errors.New("lost session result")
	h.spy.failAppend = func(events []store.Event) error {
		if events[0].Type == engine.SessionEnded {
			return lost
		}

		return nil
	}
	h.runner.onCall = func(c call) {
		if c.method == "work" {
			require.NoError(t, h.loop.BindThread(ctx, c.cfg.Claim, "", "work-thread"))
			require.NoError(t, h.loop.ReserveInference(ctx, c.cfg.Claim, 1))
		}
	}
	_, err := h.run(ctx)
	require.ErrorIs(t, err, lost)
	require.Empty(t, h.eventsOf(engine.SessionEnded))
	old := h.lastCall("work").cfg.Claim
	require.NoError(t, h.store.Close())

	s, err := store.Open(ctx, filepath.Join(filepath.Dir(h.imagesDir), "cavu.db"))
	require.NoError(t, err)

	defer s.Close()

	v, err := auth.NewVault(s, bytes.Repeat([]byte{7}, auth.MasterKeyLen))
	require.NoError(t, err)

	restarted := &engine.Loop{Store: s, Vault: v, Runner: h.runner, Now: h.clock.Now, CodexConnection: h.loop.CodexConnection, DataDir: h.loop.DataDir, Image: h.loop.Image}
	require.ErrorIs(t, restarted.ReserveInference(ctx, old, 1), engine.ErrInferenceStale)
	require.ErrorIs(t, restarted.ReserveInference(ctx, old, 2), engine.ErrInferenceLimit)
	status, err := restarted.RunTask(ctx, h.task.ID)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)
	require.Len(t, h.runner.callsOf("work"), 1)
	snap, err := restarted.Snapshot(ctx, h.task.ID)
	require.NoError(t, err)
	require.Equal(t, engine.StopBudget, snap.Facts.OpenStop.Reason)
	require.Equal(t, 1, snap.Facts.Turns)

	view, err := restarted.View(ctx, h.task.ID, nil)
	require.NoError(t, err)
	require.True(t, view.CostUnavailable)
	require.Equal(t, 1, view.CostMissingSessions)
	require.NoError(t, restarted.Retry(ctx, h.task.ID))
	h.runner.onCall = func(c call) {
		if c.method == "work" {
			require.NotEqual(t, old.ID, c.cfg.Claim.ID)
			require.Equal(t, old.MessageID, c.cfg.MessageID)
			require.Equal(t, "work-thread", c.cfg.ThreadID)
			require.True(t, c.cfg.Recover)
			require.True(t, c.cfg.RecoverAdmitted)
			require.ErrorIs(t, restarted.ReserveInference(ctx, old, 2), engine.ErrInferenceStale)
			require.NoError(t, restarted.ReserveInference(ctx, c.cfg.Claim, 1))
		}
	}
	status, err = restarted.RunTask(ctx, h.task.ID)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)

	events, err := s.Events(ctx, h.task.ID, 0, 0)
	require.NoError(t, err)

	turns, _ := engine.TurnsAndDuration(events)
	require.Equal(t, 2, turns)
	require.Equal(t, 1, engine.Reduce(events).Turns)
	require.Equal(t, 2, engine.Reduce(events).CostMissing)
}

func TestInferenceCutWithoutUsage(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	h := newHarness(t)
	h.selectCodex()
	h.runner.gate = func(_ context.Context, c call) error {
		if c.method == "work" {
			require.NoError(t, h.loop.BindThread(ctx, c.cfg.Claim, "", "work-thread"))
			require.NoError(t, h.loop.ReserveInference(ctx, c.cfg.Claim, 1))
			cancel()

			return ctx.Err()
		}

		return nil
	}
	_, err := h.run(ctx)
	require.ErrorIs(t, err, context.Canceled)

	cuts := h.eventsOf(engine.SessionCut)
	require.Len(t, cuts, 1)
	require.Equal(t, 1, payloadOf[engine.SessionCutPayload](t, cuts[0]).Turns)
	require.Equal(t, 1, engine.Reduce(h.events()).CostMissing)
	require.ErrorIs(t, h.loop.ReserveInference(t.Context(), h.lastCall("work").cfg.Claim, 2), engine.ErrInferenceStale)
	turns, _ := engine.TurnsAndDuration(h.events())
	require.Equal(t, 1, turns)
	require.Equal(t, 1, engine.Reduce(h.events()).Turns)
}

func TestCutBeforeAdmissionHasNoMissingCost(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	h := newHarness(t)
	h.selectCodex()
	h.runner.gate = func(_ context.Context, c call) error {
		if c.method == "work" {
			cancel()

			return ctx.Err()
		}

		return nil
	}
	_, err := h.run(ctx)
	require.ErrorIs(t, err, context.Canceled)
	require.Len(t, h.eventsOf(engine.SessionCut), 1)
	require.Zero(t, engine.Reduce(h.events()).CostMissing)
}

func TestInferenceScreenHasSeparateTurn(t *testing.T) {
	h := newHarness(t)
	h.importOn(false)
	h.clock.Advance(time.Minute)
	h.deliver(issueAt(7, 7, h.clock.Now()))
	task := h.imported(7)
	h.selectCodex()
	h.set("model_review", "screen-model")
	h.runner.onCall = func(c call) {
		if c.method != "screen" {
			return
		}

		claim := c.screen.Claim
		assert.True(t, claim.Screen)
		assert.Equal(t, 1, claim.Limit)
		assert.Equal(t, "screen-model", claim.Model)
		assert.Equal(t, task.ID, claim.TaskID)
		require.ErrorIs(t, h.loop.BindThread(t.Context(), claim, "", "screen-thread"), engine.ErrInferenceStale)
		require.NoError(t, h.loop.ReserveInference(t.Context(), claim, 1))
		require.ErrorIs(t, h.loop.ReserveInference(t.Context(), claim, 2), engine.ErrInferenceLimit)
	}
	h.screen(task.ID, engine.ScreenResult{Outcome: engine.ScreenPass, Turns: 99})
	require.Equal(t, 1, payloadOf[engine.ScreenEndedPayload](t, h.recordedOf(task.ID, engine.ScreenEnded)[0]).Turns)
	events := h.recorded(task.ID)
	turns, _ := engine.TurnsAndDuration(events)
	require.Zero(t, turns)
	require.Zero(t, engine.Reduce(events).Turns)
	require.Equal(t, 1, engine.Reduce(events).CostMissing)
	require.ErrorIs(t, h.loop.ReserveInference(t.Context(), h.lastCall("screen").screen.Claim, 2), engine.ErrInferenceStale)
}
