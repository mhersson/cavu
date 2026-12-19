package runner

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/mhersson/cavu/internal/sidecar"
)

func interruptedReview(f *fakeSandbox, d *fakeAgent) (*Runner, engine.RunConfig) {
	c := codexConfig()
	c.Claim.ID, c.Claim.SessionID = "review", reviewUUID
	c.Claim.Model, c.Agent.Review.Model = "review-model", "review-model"
	c.ThreadID, c.Recover = "missing-review", true
	r := f.runner()
	r.drivers.Codex = otherAgent{d}
	r.OpenInference = fakeInference
	r.BindThread = func(context.Context, engine.InferenceClaim, string, string) error { return nil }

	return r, c
}

func TestReviewReplacesMissingThreadBeforeAdmission(t *testing.T) {
	for _, tt := range []struct {
		name   string
		rq     engine.ReviewRequest
		result driver.Result
	}{
		{"full", fullReview(), passing()},
		{"scoped", scopedReview(), driver.Result{Reason: driver.ReasonDone, Structured: structured(map[string]any{
			"verdicts": []map[string]any{
				{"finding": 1, "addressed": true, "evidence": "The trim is gone."},
				{"finding": 2, "addressed": false, "evidence": "No test covers spaces."},
			}, "breakage": []any{},
		})}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := reviewed()
			d := &fakeAgent{results: []driver.Result{{Reason: driver.ReasonResumeRefused}, tt.result}}
			r, c := interruptedReview(f, d)
			c.Task.Images = []engine.TaskImage{{Name: "form.png", Type: "image/png", Data: []byte("example")}}

			want := map[string][]byte{wantReviewPatch: f.out[wantReviewPatch], imagePaths(c)[0]: c.Task.Images[0].Data}
			if scoped(tt.rq) {
				want[wantFixPatch] = f.out[wantFixPatch]
			}

			var first sidecar.ProxyRequest

			r.BindThread = func(_ context.Context, claim engine.InferenceClaim, prior, id string) error {
				require.Equal(t, c.Claim, claim)
				require.Equal(t, c.ThreadID, prior)
				require.Equal(t, "new-review", id)

				return nil
			}
			d.during = func(ctx context.Context, _ func(driver.Event)) {
				up := f.ups[len(f.ups)-1]
				require.Equal(t, sandbox.PhaseReadOnly, up.phase)
				require.Equal(t, want, f.copied)
				require.NotNil(t, up.req.Inference)

				if len(d.specs) == 1 {
					first = up.req

					clear(f.copied)

					return
				}

				require.Contains(t, f.calls(), "restart")
				require.Equal(t, proxy.Revoked, first.Authorize(ctx, 1).Failure)
				require.NotEqual(t, first.Inference.StandIn, up.req.Inference.StandIn)
				require.Equal(t, first.Inference.Deadline, up.req.Inference.Deadline)
				require.Equal(t, c.Claim.Model, up.req.Inference.Model)

				old, fresh := d.specs[0], d.specs[1]
				require.Equal(t, c.ThreadID, old.ThreadID)
				require.True(t, old.Recover)
				require.Empty(t, fresh.ThreadID)
				require.False(t, fresh.Recover)
				require.True(t, fresh.ReadOnly)
				require.Equal(t, tt.rq.SessionID, fresh.SessionID)
				require.Equal(t, c.MessageID, fresh.MessageID)
				require.Equal(t, old.Images, fresh.Images)
				require.Equal(t, old.OutputSchema, fresh.OutputSchema)
				require.Equal(t, old.Prompt, fresh.Prompt)
				require.NoError(t, fresh.BindThread(ctx, "new-review"))
				require.NotEmpty(t, up.req.Authorize(ctx, 1).Token)
			}

			res, err := r.Review(t.Context(), c, tt.rq, noProgress)
			require.NoError(t, err)
			require.Equal(t, engine.ReviewReviewed, res.Outcome)
			require.Equal(t, 1, res.Turns)
			require.Len(t, d.specs, 2)
			require.Empty(t, f.runsIn(sandbox.PhaseAgent))
			require.Nil(t, f.ups[len(f.ups)-1].req.Inference)
		})
	}
}

func TestReviewMissingThreadRetryBoundaries(t *testing.T) {
	for _, tt := range []struct {
		name                       string
		admitted, replaced, during bool
		reason, outcome            string
		attempts                   int
	}{
		{name: "earlier admission", admitted: true, reason: driver.ReasonResumeRefused, outcome: engine.ReviewFailed, attempts: 1},
		{name: "new admission", during: true, reason: driver.ReasonResumeRefused, outcome: engine.ReviewFailed, attempts: 1},
		{name: "previous replacement", replaced: true, reason: driver.ReasonResumeRefused, outcome: engine.ReviewFailed, attempts: 1},
		{name: "second refusal", reason: driver.ReasonResumeRefused, outcome: engine.ReviewFailed, attempts: 2},
		{name: "uncertain transcript", reason: driver.ReasonRecovery, outcome: engine.ReviewFailed, attempts: 1},
		{name: "endpoint", reason: driver.ReasonEndpoint, outcome: engine.OutcomeEndpoint, attempts: 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := reviewed()
			d := &fakeAgent{results: []driver.Result{{Reason: tt.reason}}}
			r, c := interruptedReview(f, d)
			c.RecoverAdmitted, c.RecoverReplacement = tt.admitted, tt.replaced

			if tt.during {
				d.during = func(ctx context.Context, _ func(driver.Event)) {
					require.NotEmpty(t, f.ups[len(f.ups)-1].req.Authorize(ctx, 1).Token)
				}
			}

			res, err := r.Review(t.Context(), c, fullReview(), noProgress)
			require.NoError(t, err)
			require.Equal(t, tt.outcome, res.Outcome)
			require.Len(t, d.specs, tt.attempts)
			require.Equal(t, tt.during, res.Turns == 1)

			if tt.attempts == 1 {
				require.NotContains(t, f.calls(), "restart")
			}
		})
	}
}

func TestReviewMissingThreadRequiresRestoredDiff(t *testing.T) {
	f := reviewed()
	d := &fakeAgent{results: []driver.Result{{Reason: driver.ReasonResumeRefused}, passing()}}
	r, c := interruptedReview(f, d)
	d.during = func(context.Context, func(driver.Event)) {
		f.results[reviewBundleName(c)] = sandbox.Result{ExitCode: 1, Output: plantedSetup}
	}

	res, err := r.Review(t.Context(), c, fullReview(), noProgress)
	require.NoError(t, err)
	require.Equal(t, engine.ReviewFailed, res.Outcome)
	require.NotEmpty(t, res.Detail)
	require.NotContains(t, res.Detail, plantedSetup)
	require.Len(t, d.specs, 1)
	require.Contains(t, f.calls(), "restart")
	require.Nil(t, f.ups[len(f.ups)-1].req.Inference)
}
