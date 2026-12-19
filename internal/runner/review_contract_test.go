package runner

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sidecar"
	"github.com/mhersson/cavu/internal/store"
)

const (
	fullAnswer = `{"asked":{"pass":false,"reason":"missing test"},"built":{"pass":true,"reason":"small"},
		"findings":[{"severity":"important","where":"login.go","what":"no test","why":"unproven"}]}`
	fixAnswer = `{"verdicts":[{"finding":2,"addressed":true,"evidence":"login_test.go:30"},
		{"finding":1,"addressed":false,"evidence":"still trimmed"}],"breakage":[]}`
)

func TestReviewRejectsMalformedAnswers(t *testing.T) {
	for _, harness := range []string{engine.HarnessClaudeCode, engine.HarnessCodex} {
		t.Run(harness, func(t *testing.T) {
			c := workConfig()
			c.Harness = harness
			s := session{c: c, mask: masker(c)}

			got := s.reviewResult(driver.Result{Reason: driver.ReasonDone, Structured: []byte(fullAnswer)}, fullReview(), nil)
			require.Equal(t, engine.ReviewReviewed, got.Outcome)
			require.Len(t, got.Findings, 1)
			assert.Equal(t, engine.SeverityImportant, got.Findings[0].Severity)

			// Missing tests may have no location. Keep the finding for the fix.
			blank := strings.NewReplacer(`"login.go"`, `""`, `"small"`, `""`, `"unproven"`, `""`).Replace(fullAnswer)
			got = s.reviewResult(driver.Result{Reason: driver.ReasonDone, Structured: []byte(blank)}, fullReview(), nil)
			require.Equal(t, engine.ReviewReviewed, got.Outcome)
			require.Len(t, got.Findings, 1)
			require.Empty(t, got.Findings[0].Where)
			assert.Equal(t, engine.SeverityImportant, got.Findings[0].Severity)

			check := func(name string, rq engine.ReviewRequest, answer, before, after string) {
				t.Run(name, func(t *testing.T) {
					raw := strings.Replace(answer, before, after, 1)
					require.NotEqual(t, answer, raw)

					got := s.reviewResult(driver.Result{Reason: driver.ReasonDone, Structured: []byte(raw)}, rq, nil)
					assert.Equal(t, engine.ReviewFailed, got.Outcome)
					assert.NotEmpty(t, got.Detail)
					assert.Empty(t, got.Findings)
					assert.Empty(t, got.Addressed)
				})
			}

			full := func(name, before, after string) { check(name, fullReview(), fullAnswer, before, after) }
			fix := func(name, before, after string) { check(name, scopedReview(), fixAnswer, before, after) }

			full("missing pass", `"pass":false,`, "")
			full("null pass", `"pass":true`, `"pass":null`)
			full("duplicate pass", `"pass":false`, `"pass":false,"pa\u0073s":true`)
			full("missing findings", `"findings"`, `"other"`)
			full("missing what", `"what":"no test",`, "")
			full("invalid severity", `"important"`, `"blocker"`)
			fix("missing breakage", `,"breakage":[]`, "")
			fix("null breakage", `"breakage":[]`, `"breakage":null`)
			fix("bad breakage severity", `[]`, `[{"severity":"low","where":"x","what":"y","why":"z"}]`)
			fix("duplicate finding", `"finding":2`, `"finding":1`)
			fix("absent number", `"finding":2,`, "")
			fix("zero number", `"finding":2`, `"finding":0`)
			fix("fractional finding", `"finding":1`, `"finding":1.5`)
			fix("missing addressed", `"addressed":false,`, "")
			fix("duplicate addressed", `"addressed":true`, `"addressed":true,"addressed":false`)

			extra := strings.Replace(fullAnswer, `"asked":`, `"extra":true,"asked":`, 1)

			got = s.reviewResult(driver.Result{Reason: driver.ReasonDone, Structured: []byte(extra)}, fullReview(), nil)
			if harness == engine.HarnessClaudeCode {
				assert.Equal(t, engine.ReviewReviewed, got.Outcome)
				got = s.reviewResult(driver.Result{Reason: driver.ReasonDone, Structured: []byte(strings.Replace(fixAnswer, `"still trimmed"`, `""`, 1))}, scopedReview(), nil)
				assert.Equal(t, engine.ReviewReviewed, got.Outcome)
			} else {
				assert.Equal(t, engine.ReviewFailed, got.Outcome)
				fix("missing evidence", `,"evidence":"still trimmed"`, "")
				fix("blank evidence", `"still trimmed"`, `"  "`)
				fix("omitted finding", `{"finding":2,"addressed":true,"evidence":"login_test.go:30"},`, "")
				fix("unknown number", `"finding":2`, `"finding":3`)
				fix("extra number", `"verdicts":[`, `"verdicts":[{"finding":3,"addressed":true,"evidence":"extra"},`)
			}
		})
	}
}

func TestCodexReviewOutcome(t *testing.T) {
	fault := errors.New("transport failed")
	for _, tt := range []struct {
		name, answer, failure string
		timeout               bool
		err                   error
		outcome               string
	}{
		{name: "complete", answer: fixAnswer, outcome: engine.ReviewReviewed},
		{name: "no verdict", answer: "looks fine", outcome: engine.ReviewFailed},
		{name: "provider", answer: fixAnswer, failure: proxy.Unavailable, outcome: engine.OutcomeEndpointFailed},
		{name: "quota", answer: fixAnswer, failure: proxy.UsageLimit, outcome: engine.OutcomeUsageLimit},
		{name: "late answer", answer: fixAnswer, timeout: true, outcome: engine.OutcomeTimeout},
		{name: "transport", err: fault},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, c := reviewed(), codexConfig()

			c.Claim.ID, c.Claim.SessionID = "review", reviewUUID
			if tt.timeout {
				c.Agent.Timeout = 100 * time.Millisecond
			}

			d := &fakeAgent{err: tt.err, results: []driver.Result{{Reason: driver.ReasonDone, Structured: []byte(tt.answer), CostMissing: true}}}
			d.during = func(ctx context.Context, _ func(driver.Event)) {
				require.NotEmpty(t, f.ups[len(f.ups)-1].req.Authorize(ctx, 1).Token)
				f.lines(sidecar.Line{Type: "usage", Usage: &proxy.Usage{Model: c.Claim.Model, Input: 8, Output: 2}})

				if tt.failure != "" {
					f.lines(sidecar.Line{Type: "inference", Error: tt.failure})
				}

				if tt.timeout {
					<-ctx.Done()
				}
			}
			r := f.runner()
			r.drivers.Codex = otherAgent{d}
			r.OpenInference = fakeInference

			got, err := r.Review(t.Context(), c, scopedReview(), noProgress)
			require.ErrorIs(t, err, tt.err)
			assert.Equal(t, tt.outcome, got.Outcome)
			assert.Equal(t, 1, got.Turns)
			assert.Equal(t, []store.Usage{{Source: "subscription", Model: c.Claim.Model, Input: 8, Output: 2}}, got.Usage)

			if tt.outcome == engine.ReviewReviewed {
				assert.Equal(t, []bool{false, true}, got.Addressed)
			} else {
				assert.Nil(t, got.Addressed)
			}
		})
	}
}

func TestReviewDeadlineOverridesQuota(t *testing.T) {
	c := codexConfig()
	s := session{c: c, mask: masker(c)}
	dr := driver.Result{Reason: driver.ReasonUsageLimit, RateLimit: &driver.RateLimit{ResetsAt: time.Now().Add(time.Hour)}}
	got := s.reviewResult(dr, fullReview(), errSessionTimeout)
	assert.Equal(t, engine.OutcomeTimeout, got.Outcome)
	assert.Zero(t, got.ResetsAt)
}
