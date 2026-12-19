package engine_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/store"
	"github.com/stretchr/testify/require"
)

func TestInterruptedSessionTime(t *testing.T) {
	for method, end := range map[string]string{"work": engine.SessionEnded, "review": engine.ReviewEnded} {
		for _, interruption := range []string{"cut", "runner fault", "lost result"} {
			t.Run(method+"/"+interruption, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()

				h := newHarness(t)
				h.selectCodex()
				h.set("task_timeout_minutes", "10")

				if method == "review" {
					h.withReview()
				}

				var wantErr error

				switch interruption {
				case "cut":
					wantErr = context.Canceled
				case "lost result":
					wantErr = h.loseResult(end)
				}

				h.runner.gate = func(_ context.Context, c call) error {
					if c.method != method {
						return nil
					}

					h.clock.Advance(time.Minute)
					require.NoError(t, h.loop.BindThread(ctx, c.cfg.Claim, "", method))
					h.clock.Advance(2 * time.Minute)
					require.NoError(t, h.loop.ReserveInference(ctx, c.cfg.Claim, 1))
					h.clock.Advance(6 * time.Minute)

					switch interruption {
					case "cut":
						cancel()

						return ctx.Err()
					case "runner fault":
						return errors.New("runner failed")
					default:
						require.NoError(t, h.loop.ReserveInference(ctx, c.cfg.Claim, 2))
						h.clock.Advance(time.Minute)

						return nil
					}
				}

				_, err := h.run(ctx)
				require.ErrorIs(t, err, wantErr)

				first := h.lastCall(method)
				require.Equal(t, 9*time.Minute, engine.Reduce(h.events()).SessionTime)

				h.spy.failAppend, h.runner.gate = nil, nil
				h.clock.Advance(time.Hour)
				h.runner.onCall = func(c call) {
					if c.method == method {
						h.clock.Advance(30 * time.Second)
					}
				}

				status, err := h.run(t.Context())
				require.NoError(t, err)
				require.Equal(t, engine.StatusInReview, status)
				require.Len(t, h.runner.callsOf(method), 2)
				again := h.lastCall(method)
				require.Equal(t, time.Minute, again.cfg.Agent.Timeout)
				require.True(t, again.cfg.RecoverAdmitted)
				require.Equal(t, first.cfg.MessageID, again.cfg.MessageID)

				f := engine.Reduce(h.events())
				require.Equal(t, 9*time.Minute+30*time.Second, f.SessionTime)
				require.Equal(t, f.SessionTime, f.ActiveTime)
				require.Equal(t, len(h.eventsOf(engine.TurnReserved)), f.Turns)
			})
		}
	}
}

func TestInterruptedSessionTimeout(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	h := newHarness(t)
	h.selectCodex()
	h.set("task_timeout_minutes", "10")
	h.runner.gate = func(_ context.Context, c call) error {
		if c.method == "work" {
			h.clock.Advance(10 * time.Minute)
			cancel()

			return ctx.Err()
		}

		return nil
	}

	_, err := h.run(ctx)
	require.ErrorIs(t, err, context.Canceled)

	h.runner.gate = nil
	h.clock.Advance(time.Hour)
	status, err := h.run(t.Context())
	require.NoError(t, err)
	require.Equal(t, engine.StatusBlocked, status)
	require.Equal(t, engine.StopTimeout, h.lastStop().Reason)
	require.Len(t, h.runner.callsOf("work"), 1)
	require.NoError(t, h.loop.Retry(t.Context(), h.task.ID))

	status, err = h.run(t.Context())
	require.NoError(t, err)
	require.Equal(t, engine.StatusInReview, status)
	require.Equal(t, 10*time.Minute, h.lastCall("work").cfg.Agent.Timeout)
	f := engine.Reduce(h.events())
	require.Zero(t, f.SessionTime)
	require.Equal(t, 10*time.Minute, f.ActiveTime)
}

func TestSessionTimeWithoutUsage(t *testing.T) {
	for _, interruption := range []string{"cut", "runner fault"} {
		t.Run(interruption, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			h := newHarness(t)
			h.runner.gate = func(_ context.Context, c call) error {
				if c.method != "work" {
					return nil
				}

				h.clock.Advance(time.Minute)

				if interruption == "cut" {
					cancel()

					return ctx.Err()
				}

				return errors.New("runner failed")
			}
			_, err := h.run(ctx)
			require.ErrorIs(t, err, ctx.Err())

			f := engine.Reduce(h.events())
			require.Equal(t, time.Minute, f.SessionTime)
			require.Zero(t, f.CostMissing)
		})
	}
}

func TestSessionTimeAfterInterruption(t *testing.T) {
	start := firstSession
	start.At = stopAt.Add(-time.Hour)
	bound := store.Event{Type: engine.ThreadBound, RunID: 1, At: start.At.Add(time.Minute)}

	t.Run("a configuration stop on restart does not bill downtime", func(t *testing.T) {
		f := engine.Reduce(preparedRun(start, bound, sandboxStop))
		require.Equal(t, time.Minute, f.SessionTime)
		require.Equal(t, time.Minute, f.ActiveTime)
	})

	t.Run("a cut after cancellation counts only toward lifetime activity", func(t *testing.T) {
		cancel := store.Event{Type: engine.HumanCancelled, At: start.At.Add(2 * time.Minute)}
		cut := store.Event{Type: engine.SessionCut, At: start.At.Add(3 * time.Minute)}
		f := engine.Reduce(preparedRun(start, bound, cancel, cut))
		require.Zero(t, f.SessionTime)
		require.Equal(t, 3*time.Minute, f.ActiveTime)
	})
}
