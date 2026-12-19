package engine_test

import (
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
	"github.com/stretchr/testify/require"
)

func TestThreadBindingRequiresLiveClaim(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	require.NoError(t, h.vault.Set(ctx, engine.SecretForgeToken, "private-value"))

	h.runner.onCall = func(c call) {
		if c.method != "work" {
			return
		}

		claim := c.cfg.Claim
		for _, invalid := range []string{"", "../bad", "thread\n", strings.Repeat("x", 129), "private-value"} {
			require.ErrorIs(t, h.loop.BindThread(ctx, claim, "", invalid), engine.ErrInferenceStale)
		}

		h.spy.rival = func(_ int) (store.Event, bool) {
			h.spy.rival = nil

			return store.Event{Type: engine.HumanCancelled, Actor: "user"}, true
		}
		require.ErrorIs(t, h.loop.BindThread(ctx, claim, "", "thread"), engine.ErrInferenceStale)
		require.ErrorIs(t, h.loop.ReserveInference(ctx, claim, 1), engine.ErrInferenceStale)
	}
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusCancelled, status)
	require.Empty(t, h.eventsOf(engine.ThreadBound))
	require.Empty(t, h.eventsOf(engine.TurnReserved))
}

// loseResult simulates a crash between a runner returning and the event commit.
func (h *harness) loseResult(typ string) error {
	lost := errors.New("lost result")
	h.spy.failAppend = func(events []store.Event) error {
		if events[0].Type == typ {
			return lost
		}

		return nil
	}

	return lost
}

func TestThreadReadinessRecovery(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.withDefaultSwitches()

	before := errors.New("interrupted before runner")
	h.spy.failUpdate = func(r store.Run) error {
		if r.SessionID != "" {
			return before
		}

		return nil
	}
	_, err := h.run(ctx)
	require.ErrorIs(t, err, before)
	require.Empty(t, h.runner.callsOf("work"))
	h.spy.failUpdate = nil
	first := payloadOf[engine.SessionStartedPayload](t, h.eventsOf(engine.SessionStarted)[0])
	require.Regexp(t, uuidV4, first.Claim.MessageID)
	require.NotEqual(t, first.SessionID, first.Claim.MessageID)
	require.ErrorIs(t, h.loop.ReserveInference(ctx, first.Claim, 1), engine.ErrInferenceStale)

	attempt := 0
	previous := first.Claim
	h.runner.onCall = func(c call) {
		if c.method != "work" {
			return
		}

		attempt++
		claim := c.cfg.Claim
		require.NotEqual(t, previous.ID, claim.ID)
		require.ErrorIs(t, h.loop.BindThread(ctx, previous, "", "stale"), engine.ErrInferenceStale)
		require.Equal(t, first.SessionID, c.work.SessionID)
		require.Equal(t, first.Claim.MessageID, c.cfg.MessageID)
		require.Equal(t, engine.ModeReadiness, c.work.Mode)
		require.False(t, c.work.Resume)
		require.True(t, c.cfg.Recover)
		require.Equal(t, attempt >= 3, c.cfg.RecoverAdmitted)

		previous = claim

		if attempt == 1 {
			require.Empty(t, c.cfg.ThreadID)
			require.NoError(t, h.loop.BindThread(ctx, claim, "", "worker"))
			require.ErrorIs(t, h.loop.BindThread(ctx, claim, "", "other"), engine.ErrInferenceStale)
			require.ErrorIs(t, h.loop.BindThread(ctx, claim, "worker", "other"), engine.ErrInferenceStale)

			return
		}

		require.Equal(t, "worker", c.cfg.ThreadID)

		if attempt == 2 {
			require.NoError(t, h.loop.ReserveInference(ctx, claim, 1))
		} else {
			require.ErrorIs(t, h.loop.BindThread(ctx, claim, "worker", "other"), engine.ErrInferenceStale)
		}
	}

	lost := h.loseResult(engine.SessionEnded)
	for range 3 {
		_, err = h.run(ctx)
		require.ErrorIs(t, err, lost)
	}

	h.spy.failAppend = nil
	h.runner.works = []step[engine.WorkResult]{{res: engine.WorkResult{Outcome: engine.OutcomeBlocked, Questions: []string{"Port?"}}}}
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)
	require.Equal(t, engine.StopQuestion, h.lastStop().Reason)
	require.Equal(t, 4, attempt)
	require.Len(t, h.eventsOf(engine.ThreadBound), 1)
	require.Len(t, h.eventsOf(engine.TurnReserved), 1)
	require.Equal(t, 1, engine.Reduce(h.events()).Turns)
}

func TestThreadReplacementAndAnswerRecovery(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.withPublish()
	h.runner.works = []step[engine.WorkResult]{{res: engine.WorkResult{Outcome: engine.OutcomeBlocked, Questions: []string{"Port?"}}}}

	var answer call

	h.runner.onCall = func(c call) {
		if c.method != "work" {
			return
		}

		claim := c.cfg.Claim
		switch c.work.Mode {
		case engine.ModeStart:
			require.NoError(t, h.loop.BindThread(ctx, claim, "", "original"))
		case engine.ModeAnswer:
			require.Equal(t, []string{"8080"}, c.cfg.PriorAnswers)
			require.Equal(t, "8080", c.work.Detail)
			require.True(t, c.work.Resume)

			if answer.method == "" {
				answer = c
				require.Equal(t, "original", c.cfg.ThreadID)
				require.ErrorIs(t, h.loop.BindThread(ctx, claim, "", "new"), engine.ErrInferenceStale)
				require.ErrorIs(t, h.loop.BindThread(ctx, claim, "other", "new"), engine.ErrInferenceStale)
				require.NoError(t, h.loop.BindThread(ctx, claim, "original", "new"))

				return
			}

			require.True(t, c.cfg.Recover)
			require.True(t, c.cfg.RecoverReplacement)
			require.Equal(t, "new", c.cfg.ThreadID)
			require.Equal(t, answer.work, c.work)
			require.Equal(t, answer.cfg.MessageID, c.cfg.MessageID)
			require.ErrorIs(t, h.loop.BindThread(ctx, claim, "new", "again"), engine.ErrInferenceStale)
		case engine.ModeFixCI:
			require.Equal(t, "new", c.cfg.ThreadID)
			require.Equal(t, answer.work.SessionID, c.work.SessionID)
			require.False(t, c.cfg.Recover)
			require.False(t, c.cfg.RecoverReplacement)
		default:
			t.Fatalf("unexpected mode %s", c.work.Mode)
		}

		require.NoError(t, h.loop.ReserveInference(ctx, claim, 1))
	}
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)
	require.NoError(t, h.loop.Answer(ctx, h.task.ID, "8080"))

	lost := h.loseResult(engine.SessionEnded)
	_, err = h.run(ctx)
	require.ErrorIs(t, err, lost)

	snapshot, err := h.loop.Snapshot(ctx, h.task.ID)
	require.NoError(t, err)

	action := engine.Decide(snapshot)
	require.Equal(t, engine.ModeAnswer, action.WorkMode)
	require.Equal(t, "8080", action.Detail)

	h.spy.failAppend = nil
	h.watching()
	h.fixes("fix789")
	require.Equal(t, engine.StatusInReview, h.lookAt(checksFailed))
	bindings := h.eventsOf(engine.ThreadBound)
	require.Len(t, bindings, 2)
	p := payloadOf[engine.ThreadBoundPayload](t, bindings[1])
	require.Equal(t, "original", p.Missing)
	require.Equal(t, "new", p.ThreadID)
	require.Equal(t, answer.work.SessionID, p.SessionID)
	require.Equal(t, engine.HarnessCodex, p.Harness)
	require.Equal(t, answer.cfg.Claim.ID, p.ClaimID)
}

func TestThreadReviewAndStrongFixIsolation(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.set("model_strong", "strong-model")
	h.withReview()
	h.runner.works = []step[engine.WorkResult]{frozeAt("a"), frozeAt("b"), frozeAt("c"), frozeAt("d"), frozeAt("head456")}
	h.runner.reviews = []step[engine.ReviewResult]{{res: found}, reviewed(false), reviewed(false), reviewed(false), reviewed(true)}

	var worker, strong string

	h.runner.onCall = func(c call) {
		claim := c.cfg.Claim
		switch c.method {
		case "review":
			require.Equal(t, c.review.SessionID, claim.SessionID)
			require.NotEqual(t, worker, claim.SessionID)
			require.Empty(t, c.cfg.ThreadID)
			require.NoError(t, h.loop.BindThread(ctx, claim, "", "review-"+claim.SessionID))
		case "work":
			require.Equal(t, c.work.SessionID, claim.SessionID)

			switch {
			case c.work.Mode == engine.ModeStart:
				worker = claim.SessionID
				require.NoError(t, h.loop.BindThread(ctx, claim, "", "worker"))
			case c.work.Role == engine.RoleStrong:
				strong = claim.SessionID

				require.Empty(t, c.cfg.ThreadID)
				require.Equal(t, "strong-model", claim.Model)
				require.NotEqual(t, worker, strong)
				require.False(t, c.work.Resume)
				require.NoError(t, h.loop.BindThread(ctx, claim, "", "strong"))
			default:
				require.Equal(t, "worker", c.cfg.ThreadID)
				require.Equal(t, worker, c.work.SessionID)
				require.True(t, c.work.Resume)
			}
		default:
			require.Empty(t, c.cfg.MessageID)
			require.Empty(t, c.cfg.ThreadID)

			return
		}

		require.Regexp(t, uuidV4, c.cfg.MessageID)
		require.NoError(t, h.loop.ReserveInference(ctx, claim, 1))
	}
	h.watching()
	require.NotEmpty(t, strong)
	require.Len(t, h.runner.callsOf("review"), 5)
	require.Len(t, h.eventsOf(engine.ThreadBound), 7)
	require.Equal(t, worker, engine.Reduce(h.events()).SessionID)
	h.fixes("fix789")
	require.Equal(t, engine.StatusInReview, h.lookAt(checksFailed))
	require.Equal(t, worker, h.lastCall("work").work.SessionID)
}

func TestThreadRecoverReviewAtBudget(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.set("task_max_turns", "2")
	h.withReview()
	h.runner.onCall = func(c call) {
		if c.method == "review" || c.method == "work" {
			require.NoError(t, h.loop.BindThread(ctx, c.cfg.Claim, "", c.method))
			require.NoError(t, h.loop.ReserveInference(ctx, c.cfg.Claim, 1))
		}
	}
	lost := h.loseResult(engine.ReviewEnded)
	_, err := h.run(ctx)
	require.ErrorIs(t, err, lost)

	review := h.lastCall("review")
	h.spy.failAppend = nil
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)
	require.Equal(t, engine.StopBudget, h.lastStop().Reason)
	require.NoError(t, h.loop.Retry(ctx, h.task.ID))

	h.runner.onCall = nil
	status, err = h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)

	again := h.lastCall("review")
	require.True(t, again.cfg.Recover)
	require.True(t, again.cfg.RecoverAdmitted)
	require.Equal(t, "review", again.cfg.ThreadID)
	require.Equal(t, review.review, again.review)
	require.Equal(t, review.cfg.MessageID, again.cfg.MessageID)
	require.NotEqual(t, review.cfg.Claim.ID, again.cfg.Claim.ID)
	require.Len(t, h.runner.callsOf("work"), 1)
}

func TestThreadReplayIsolated(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.runner.onCall = func(c call) {
		if c.method == "work" {
			require.Empty(t, c.cfg.ThreadID)
			require.False(t, c.cfg.Recover)
			require.NoError(t, h.loop.BindThread(ctx, c.cfg.Claim, "", fmt.Sprintf("thread-%d", c.task)))
			require.NoError(t, h.loop.ReserveInference(ctx, c.cfg.Claim, 1))
		}
	}
	h.watching()

	original := h.lastCall("work")
	h.task = h.draft()
	h.task.ReplayID = 1
	h.task.Overrides = map[string]string{"harness": engine.HarnessCodex, "model_work": "replay-model"}
	require.NoError(t, h.store.UpdateTask(ctx, h.task))
	h.startTask(h.task.ID)
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)

	replay := h.lastCall("work")
	require.Empty(t, payloadOf[engine.RunStartedPayload](t, h.recordedOf(original.task, engine.RunStarted)[0]).Image)
	require.Equal(t, h.loop.Image, payloadOf[engine.RunStartedPayload](t, h.recordedOf(replay.task, engine.RunStarted)[0]).Image)
	require.Equal(t, "replay-model", replay.cfg.Claim.Model)
	require.NotEqual(t, original.work.SessionID, replay.work.SessionID)
	require.NotEqual(t, original.cfg.MessageID, replay.cfg.MessageID)
	require.Len(t, h.runner.callsOf("publish"), 1)
	require.Len(t, h.recordedOf(original.task, engine.ThreadBound), 1)
	require.Len(t, h.recordedOf(replay.task, engine.ThreadBound), 1)
}

func TestThreadFixAndCommentRecovery(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.withPublish()
	h.runner.verifies = []step[engine.VerifyResult]{{res: engine.VerifyResult{Result: engine.ResultFailed, Output: "line 17"}}}

	var (
		lost         error
		fix, comment call
	)

	h.runner.onCall = func(c call) {
		if c.method != "work" {
			return
		}

		if c.work.Mode == engine.ModeStart {
			require.NoError(t, h.loop.BindThread(ctx, c.cfg.Claim, "", "worker"))
			require.NoError(t, h.loop.ReserveInference(ctx, c.cfg.Claim, 1))

			return
		}

		require.Equal(t, "worker", c.cfg.ThreadID)

		var original *call

		switch c.work.Mode {
		case engine.ModeFixVerify:
			original = &fix

			require.Equal(t, "line 17", c.work.Detail)
		case engine.ModeComments:
			original = &comment

			require.Equal(t, askedAt("head456", "c1").Comments, c.work.Comments)
		default:
			t.Fatalf("unexpected mode %s", c.work.Mode)
		}

		if original.method == "" {
			*original = c
			require.NoError(t, h.loop.ReserveInference(ctx, c.cfg.Claim, 1))
			lost = h.loseResult(engine.SessionEnded)

			return
		}

		require.True(t, c.cfg.Recover)
		require.True(t, c.cfg.RecoverAdmitted)
		require.Equal(t, original.work, c.work)
		require.Equal(t, original.cfg.MessageID, c.cfg.MessageID)
		require.NotEqual(t, original.cfg.Claim.ID, c.cfg.Claim.ID)
	}

	_, err := h.run(ctx)
	require.ErrorIs(t, err, lost)

	h.spy.failAppend = nil
	h.watching()
	require.Equal(t, 1, engine.Reduce(h.events()).VerifyFixes)

	h.observe(askedAt("head456", "c1"))
	_, err = h.run(ctx)
	require.ErrorIs(t, err, lost)

	h.spy.failAppend = nil
	h.add(comment.runID, engine.PRObserved, "runner", `{"state":"open","head":"head456","checks":"pending"}`)
	h.runner.works = []step[engine.WorkResult]{unchangedAt("head456")}
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)
	require.Len(t, h.runner.callsOf("reply"), 1)
	require.Len(t, h.eventsOf(engine.TurnReserved), 3)
}

func TestThreadFailureBeforeBinding(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.withDefaultSwitches()

	crash := step[engine.WorkResult]{res: engine.WorkResult{Outcome: engine.OutcomeCrashed}}
	h.runner.works = []step[engine.WorkResult]{crash, crash, crash}
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)
	require.Len(t, h.runner.callsOf("work"), 3)
	require.NoError(t, h.loop.Retry(ctx, h.task.ID))
	h.runner.works = []step[engine.WorkResult]{{res: engine.WorkResult{Outcome: engine.OutcomeBlocked, Questions: []string{"Port?"}}}}
	h.runner.onCall = func(c call) {
		if c.method == "work" {
			require.NoError(t, h.loop.BindThread(ctx, c.cfg.Claim, "", "worker"))
		}
	}
	_, err = h.run(ctx)
	require.NoError(t, err)

	calls := h.runner.callsOf("work")
	require.Len(t, calls, 4)

	for _, c := range calls {
		require.Equal(t, engine.ModeReadiness, c.work.Mode)
		require.False(t, c.work.Resume)
		require.Empty(t, c.cfg.ThreadID)
		require.Equal(t, calls[0].work.SessionID, c.work.SessionID)
	}
}

func TestBoundThreadKeepsUnsentOpening(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.runner.works = []step[engine.WorkResult]{
		{res: engine.WorkResult{Outcome: engine.OutcomeCrashed}},
		{res: engine.WorkResult{Outcome: engine.OutcomeBlocked, Questions: []string{"Port?"}}},
	}
	h.runner.onCall = func(c call) {
		if c.method == "work" && c.cfg.ThreadID == "" {
			require.NoError(t, h.loop.BindThread(ctx, c.cfg.Claim, "", "worker"))
		}
	}
	_, err := h.run(ctx)
	require.NoError(t, err)

	calls := h.runner.callsOf("work")
	require.Len(t, calls, 2)
	require.Equal(t, "worker", calls[1].cfg.ThreadID)
	require.Equal(t, engine.ModeStart, calls[1].work.Mode)
	require.False(t, calls[1].work.Resume)
	require.Equal(t, calls[0].work, calls[1].work)
}

func TestRetryConfirmedInterruption(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.withDefaultSwitches()

	var original call

	h.runner.onCall = func(c call) {
		if c.method == "work" {
			original = c
			require.NoError(t, h.loop.BindThread(ctx, c.cfg.Claim, "", "original"))
			require.NoError(t, h.loop.ReserveInference(ctx, c.cfg.Claim, 1))
		}
	}
	lost := h.loseResult(engine.SessionEnded)
	_, err := h.run(ctx)
	require.ErrorIs(t, err, lost)

	h.spy.failAppend = nil

	h.runner.onCall = nil
	for _, outcome := range []string{engine.OutcomeTimeout, engine.OutcomeCrashed, engine.OutcomeTurnStopped} {
		h.runner.works = []step[engine.WorkResult]{{res: engine.WorkResult{Outcome: outcome}}}
		status, err := h.run(ctx)
		require.NoError(t, err)
		require.Equal(t, engine.StatusBlocked, status)
		require.Equal(t, engine.StopAgentError, h.lastStop().Reason)
		require.True(t, h.lastCall("work").cfg.RecoverAdmitted)
		require.Equal(t, original.cfg.MessageID, h.lastCall("work").cfg.MessageID)
		require.NoError(t, h.loop.Retry(ctx, h.task.ID))
	}

	require.Len(t, h.runner.callsOf("work"), 4)
	h.runner.works = []step[engine.WorkResult]{{res: engine.WorkResult{Outcome: engine.OutcomeBlocked, Questions: []string{"Port?"}}}}
	h.runner.onCall = func(c call) {
		if c.method == "work" {
			require.Equal(t, engine.ModeReadiness, c.work.Mode)
			require.True(t, c.work.Resume)
			require.True(t, c.work.RequireThread)
			require.False(t, c.cfg.Recover)
			require.Equal(t, "original", c.cfg.ThreadID)
			require.NotEqual(t, original.cfg.MessageID, c.cfg.MessageID)
			require.ErrorIs(t, h.loop.BindThread(ctx, c.cfg.Claim, "original", "new"), engine.ErrInferenceStale)
			require.NoError(t, h.loop.ReserveInference(ctx, c.cfg.Claim, 1))
		}
	}
	status, err := h.run(ctx)
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)
	require.Equal(t, engine.StopQuestion, h.lastStop().Reason)
	require.Len(t, h.eventsOf(engine.TurnReserved), 2)
}

func TestRetryRechecksUnconfirmedTurn(t *testing.T) {
	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.runner.works = []step[engine.WorkResult]{{res: engine.WorkResult{Outcome: engine.OutcomeRecovery}}}

	var original call

	h.runner.onCall = func(c call) {
		if c.method != "work" {
			return
		}

		if original.method == "" {
			original = c
			require.NoError(t, h.loop.BindThread(ctx, c.cfg.Claim, "", "original"))
			require.NoError(t, h.loop.ReserveInference(ctx, c.cfg.Claim, 1))

			return
		}

		require.True(t, c.cfg.RecoverAdmitted)
		require.True(t, c.cfg.Recover)
		require.Equal(t, "original", c.cfg.ThreadID)
		require.Equal(t, original.cfg.MessageID, c.cfg.MessageID)
		require.Equal(t, original.work, c.work)
		require.ErrorIs(t, h.loop.BindThread(ctx, c.cfg.Claim, "original", "new"), engine.ErrInferenceStale)
	}
	for range 2 {
		status, err := h.run(ctx)
		require.NoError(t, err)
		require.Equal(t, engine.StatusBlocked, status)
		require.Equal(t, engine.StopAgentError, h.lastStop().Reason)
		require.NoError(t, h.loop.Retry(ctx, h.task.ID))
		h.runner.works = []step[engine.WorkResult]{{res: engine.WorkResult{Outcome: engine.OutcomeRecovery}}}
	}

	require.Len(t, h.runner.callsOf("work"), 2)
}

func TestQuotaRetryKeepsReadinessReadOnly(t *testing.T) {
	checkReadinessRetry(t, engine.OutcomeUsageLimit)
}

func TestRequestRefusalRetryKeepsReadinessReadOnly(t *testing.T) {
	checkReadinessRetry(t, engine.OutcomeUnsupported)
}

func checkReadinessRetry(t *testing.T, outcome string) {
	t.Helper()

	ctx := t.Context()
	h := newHarness(t)
	h.selectCodex()
	h.withDefaultSwitches()
	h.runner.works = []step[engine.WorkResult]{
		{res: engine.WorkResult{Outcome: outcome, Detail: "local_tool_call"}},
		{res: engine.WorkResult{Outcome: engine.OutcomeBlocked, Questions: []string{"Port?"}}},
	}
	h.runner.onCall = func(c call) {
		if c.method != "work" {
			return
		}

		if c.cfg.ThreadID == "" {
			require.NoError(t, h.loop.BindThread(ctx, c.cfg.Claim, "", "bound"))
		}

		require.NoError(t, h.loop.ReserveInference(ctx, c.cfg.Claim, 1))
	}
	_, err := h.run(ctx)
	require.NoError(t, err)

	if outcome == engine.OutcomeUsageLimit {
		h.clock.Advance(engine.UsageLimitFallback)
	} else {
		require.Equal(t, engine.StopAgentError, h.lastStop().Reason)
		require.Equal(t, "local_tool_call", h.lastStop().Explanation)
		require.NoError(t, h.loop.Retry(ctx, h.task.ID))
	}

	_, err = h.run(ctx)
	require.NoError(t, err)

	calls := h.runner.callsOf("work")
	require.Len(t, calls, 2)
	require.Equal(t, engine.ModeReadiness, calls[1].work.Mode)
	require.True(t, calls[1].work.Resume)
	require.Equal(t, "bound", calls[1].cfg.ThreadID)
	require.NotEqual(t, calls[0].cfg.MessageID, calls[1].cfg.MessageID)
	require.Equal(t, engine.StopQuestion, h.lastStop().Reason)
}
