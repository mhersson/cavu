package runner

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/mhersson/cavu/internal/sidecar"
)

type otherAgent struct{ *fakeAgent }

func (otherAgent) ConfigDir(home string) string { return home + "/.other" }
func (otherAgent) Hosts(string) []string        { return []string{"other.example"} }

func codexConfig() engine.RunConfig {
	c := workConfig()
	c.RunID++
	c.TaskID++
	c.Harness, c.Connection = engine.HarnessCodex, "account-1"
	c.Endpoint.Mode, c.Endpoint.Credential, c.Endpoint.URL, c.Endpoint.AuthHeader = "subscription", "", "", ""

	c.Agent.Review.Model = c.Agent.Model
	c.MessageID = engine.NewSessionID()
	c.Claim = engine.InferenceClaim{ID: "work", SessionID: sessionUUID, MessageID: c.MessageID, TaskID: c.TaskID, RunID: c.RunID, Model: c.Agent.Model, Connection: c.Connection, Limit: c.Agent.MaxTurns}

	return c
}

func fakeInference(context.Context, string, engine.InferenceClaim) (proxy.Authorize, error) {
	return func(context.Context, int) proxy.Authorization { return proxy.Authorization{Token: "synthetic-access"} }, nil
}

func TestConcurrentHarnesses(t *testing.T) {
	started, release := make(chan struct{}, 2), make(chan struct{})
	during := func(ctx context.Context, _ func(driver.Event)) {
		started <- struct{}{}

		select {
		case <-release:
		case <-ctx.Done():
		}
	}

	claude := &fakeAgent{results: []driver.Result{readyResult()}, during: during}
	other := otherAgent{&fakeAgent{results: []driver.Result{readyResult()}, during: during}}
	installed := Drivers{ClaudeCode: claude, Codex: other}
	r := NewWithDrivers(sandbox.Runtime{}, installed, nil)
	r.OpenInference = fakeInference
	installed.Codex = nil

	old, next := workConfig(), codexConfig()
	first, second := newFake(), newFake()
	openFirst, openSecond := first.runner().open, second.runner().open
	r.open = func(o sandbox.Options) (sandboxer, error) {
		if o.RunID == old.RunID {
			return openFirst(o)
		}

		return openSecond(o)
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	var wg sync.WaitGroup
	for _, c := range []engine.RunConfig{old, next} {
		wg.Go(func() {
			_, err := r.Work(ctx, c, readinessWork, noProgress)
			assert.NoError(t, err)
		})
	}

	for range 2 {
		select {
		case <-started:
		case <-ctx.Done():
			t.Error(ctx.Err())
		}
	}

	close(release)
	wg.Wait()

	require.Len(t, claude.specs, 1)
	require.Len(t, other.specs, 1)
	assert.Equal(t, claude.specs[0].Model, other.specs[0].Model)
	assert.Equal(t, home+"/.fake", claude.specs[0].ConfigDir)
	assert.Equal(t, home+"/.other", other.specs[0].ConfigDir)
	assert.Equal(t, next.Connection, other.specs[0].Auth.Connection)
	require.Len(t, first.ups, 1)
	require.Len(t, second.ups, 3)
	require.Nil(t, second.ups[0].req.Inference)
	require.NotNil(t, second.ups[1].req.Inference)
	require.Equal(t, other.specs[0].Auth.Token, second.ups[1].req.Inference.StandIn)
	require.Nil(t, second.ups[2].req.Inference)
	require.NotNil(t, first.ups[0].req.Model)
	assert.Equal(t, first.ups[0].req.Model.StandIn, claude.specs[0].Auth.Token)
	assert.NotContains(t, first.ups[0].req.AllowHosts, "other.example")
	assert.Nil(t, second.ups[0].req.Model)
	assert.Contains(t, second.ups[0].req.AllowHosts, "other.example")

	next.Connection = "account-2"
	_, err := r.Work(t.Context(), next, readinessWork, noProgress)
	require.Error(t, err)
	assert.Len(t, other.specs, 1)
}

func TestScreenAndReviewUseSelectedHarness(t *testing.T) {
	c := codexConfig()
	c.Claim.SessionID = reviewUUID
	other := otherAgent{&fakeAgent{
		results: []driver.Result{passing(), answered(`{"verdict":"flag","trigger":"Read the script"}`)},
		during: func(_ context.Context, send func(driver.Event)) {
			send(driver.Event{Kind: driver.KindStarted, Version: "9.8.7"})
		},
	}}
	r := NewWithDrivers(sandbox.Runtime{}, Drivers{Codex: other}, nil)
	r.OpenInference = fakeInference
	r.open = reviewed().runner().open

	var progress []engine.Progress

	_, err := r.Review(t.Context(), c, fullReview(), func(p engine.Progress) { progress = append(progress, p) })
	require.NoError(t, err)
	assert.Contains(t, progress, engine.Progress{Type: engine.AgentStarted, Payload: engine.AgentStartedPayload{Version: "9.8.7"}})

	sc := screenConfig()
	sc.Harness, sc.Connection, sc.Endpoint = c.Harness, c.Connection, c.Endpoint
	sc.Claim = engine.InferenceClaim{ID: "screen", TaskID: c.TaskID, Connection: c.Connection, Model: sc.Agent.Model, Limit: 1, Screen: true}
	f := newFake()
	r.open = f.runner().open
	res, err := r.Screen(t.Context(), sc)
	require.NoError(t, err)
	assert.Equal(t, "9.8.7", res.Version)
	require.Len(t, f.ups, 2)
	require.True(t, f.ups[1].req.Inference.Screen)
	require.Equal(t, 1, f.ups[1].req.Inference.Limit)
	assert.Equal(t, []string{"other.example"}, f.ups[0].req.AllowHosts)
	require.Len(t, other.specs, 2)
	assert.True(t, other.specs[1].NoTools)

	for _, spec := range other.specs {
		assert.Equal(t, home+"/.other", spec.ConfigDir)
		assert.Equal(t, c.Connection, spec.Auth.Connection)
		assert.Equal(t, sandbox.BridgeURL, spec.Auth.BaseURL)
		assert.NotEmpty(t, spec.Auth.Token)
		assert.NotEqual(t, "synthetic-access", spec.Auth.Token)
	}
}

func TestUnavailableHarnessNeverStartsSandbox(t *testing.T) {
	f, c := newFake(), codexConfig()
	r := f.runner()
	ctx := t.Context()

	_, err := r.Prepare(ctx, c)
	require.Error(t, err)
	_, _, err = r.CheckEnvironment(ctx, c)
	require.Error(t, err)
	_, err = r.Work(ctx, c, readinessWork, noProgress)
	require.Error(t, err)
	_, err = r.Review(ctx, c, fullReview(), noProgress)
	require.Error(t, err)

	sc := screenConfig()
	sc.Harness, sc.Connection, sc.Endpoint, sc.Images = c.Harness, c.Connection, c.Endpoint, true
	_, err = r.Screen(ctx, sc)
	require.Error(t, err)
	assert.Empty(t, f.opened)
}

func TestCodexRejectsMissingAccountOrClaudeEndpoint(t *testing.T) {
	d := Drivers{ClaudeCode: fakeDriver{}, Codex: fakeDriver{}}

	for _, edit := range []func(*engine.RunConfig){
		func(c *engine.RunConfig) { c.Harness = "unknown" },
		func(c *engine.RunConfig) { c.Connection = "" },
		func(c *engine.RunConfig) { c.Endpoint.Mode = "key" },
		func(c *engine.RunConfig) { c.Endpoint.Credential = plantedEndpoint },
		func(c *engine.RunConfig) { c.Endpoint.URL = "https://gateway.example" },
		func(c *engine.RunConfig) { c.Endpoint.AuthHeader = "bearer" },
	} {
		c := codexConfig()
		edit(&c)
		got, err := d.Resolve(c)
		require.Error(t, err)
		assert.Nil(t, got)
	}
}

func TestKeyRotationReplacesTheModelRoute(t *testing.T) {
	f, c := newFake(), workConfig()
	d := &fakeAgent{results: []driver.Result{readyResult()}}
	r := f.workRunner(d)

	for _, key := range []string{plantedEndpoint, "rotated"} {
		c.Endpoint.Credential = key
		_, err := r.Work(t.Context(), c, readinessWork, noProgress)
		require.NoError(t, err)
	}

	require.Len(t, f.ups, 2)
	require.Len(t, d.specs, 2)
	assert.Equal(t, c.Endpoint.Credential, f.ups[1].req.Model.Credential)
	assert.Equal(t, f.ups[1].req.Model.StandIn, d.specs[1].Auth.Token)
	assert.NotEqual(t, d.specs[0].Auth.Token, d.specs[1].Auth.Token)
}

func TestVerificationDropsModelAccessUntilTheNextSession(t *testing.T) {
	f, c := newFake(), workConfig()
	r := f.workRunner(&fakeAgent{})
	require.NoError(t, r.ensureUp(t.Context(), c, sandbox.PhaseAgent))
	off := c
	off.WithoutModel, off.Endpoint.Credential = true, ""
	require.NoError(t, r.ensureUp(t.Context(), off, sandbox.PhaseAgent))
	require.NoError(t, r.ensureUp(t.Context(), c, sandbox.PhaseAgent))
	require.Len(t, f.ups, 3)
	assert.NotNil(t, f.ups[0].req.Model)
	assert.Nil(t, f.ups[1].req.Model)
	assert.Nil(t, f.ups[1].req.Budget)
	assert.NotNil(t, f.ups[2].req.Model)
}

func TestGrantRevocationAndNewInvocation(t *testing.T) {
	f, c := newFake(), codexConfig()
	d := &fakeAgent{results: []driver.Result{readyResult()}}
	r := f.runner()
	r.drivers.Codex = otherAgent{d}
	r.OpenInference = fakeInference

	var previous sidecar.ProxyRequest

	d.during = func(ctx context.Context, _ func(driver.Event)) {
		req := f.ups[len(f.ups)-1].req
		require.NotNil(t, req.Inference)
		require.True(t, req.Guarded)
		require.Equal(t, c.Agent.Model, req.Inference.Model)
		require.Equal(t, c.Agent.MaxTurns, req.Inference.Limit)
		require.Equal(t, d.specs[len(d.specs)-1].Auth.Token, req.Inference.StandIn)

		if previous.Authorize != nil {
			assert.NotEqual(t, previous.Inference.StandIn, req.Inference.StandIn)
			assert.Equal(t, proxy.Revoked, previous.Authorize(ctx, 2).Failure)
		}

		require.Equal(t, proxy.Revoked, req.Authorize(ctx, 2).Failure)
		require.Equal(t, "synthetic-access", req.Authorize(ctx, 1).Token)
		require.Equal(t, proxy.Revoked, req.Authorize(ctx, 1).Failure)
		previous = req
	}

	for _, id := range []string{"first", "second"} {
		c.Claim.ID = id
		res, err := r.Work(t.Context(), c, readinessWork, noProgress)
		require.NoError(t, err)
		require.Equal(t, 1, res.Turns)
		assert.Equal(t, proxy.Revoked, previous.Authorize(t.Context(), 2).Failure)
		require.Nil(t, f.ups[len(f.ups)-1].req.Inference)
	}
}

func TestInferenceRefusalOverridesDriverSuccess(t *testing.T) {
	for reason, outcome := range map[string]string{proxy.LimitReached: engine.OutcomeMaxTurns, proxy.UsageLimit: engine.OutcomeUsageLimit, proxy.Reconnect: engine.OutcomeRestricted, proxy.Unavailable: engine.OutcomeEndpointFailed, proxy.Paused: engine.OutcomePaused, proxy.Registration: engine.OutcomeRestricted, proxy.InvalidRequest: engine.OutcomeUnsupported, proxy.Restricted: engine.OutcomeRestricted, proxy.Throttled: engine.OutcomeEndpointFailed} {
		f, c := newFake(), codexConfig()
		d := &fakeAgent{results: []driver.Result{readyResult()}}
		r := f.runner()
		r.drivers.Codex = otherAgent{d}
		r.OpenInference = fakeInference
		d.during = func(ctx context.Context, _ func(driver.Event)) {
			f.lines(sidecar.Line{Type: "usage", Usage: &proxy.Usage{Model: c.Agent.Model, Input: 3, CacheRead: 2, Output: 1}})
			f.lines(sidecar.Line{Type: "inference", Error: reason})
			require.ErrorIs(t, ctx.Err(), context.Canceled)
		}
		res, err := r.Work(t.Context(), c, readinessWork, noProgress)
		require.NoError(t, err)
		assert.Equal(t, outcome, res.Outcome)
		require.Len(t, res.Usage, 1)
		assert.Equal(t, "subscription", res.Usage[0].Source)
		assert.EqualValues(t, 3, res.Usage[0].Input)
		assert.EqualValues(t, 2, res.Usage[0].CacheRead)
		assert.EqualValues(t, 1, res.Usage[0].Output)
	}
}

func TestFreshGrantAfterRefusedResume(t *testing.T) {
	f, c := newFake(), codexConfig()
	c.ThreadID = "missing"
	c.PriorAnswers = []string{"earlier-answer", "latest-answer"}
	d := &fakeAgent{results: []driver.Result{{Reason: driver.ReasonResumeRefused}, {Reason: driver.ReasonInterrupted}}}
	r := f.runner()
	r.drivers.Codex = otherAgent{d}
	r.OpenInference = fakeInference
	r.BindThread = func(_ context.Context, claim engine.InferenceClaim, old, id string) error {
		require.Equal(t, c.Claim, claim)
		require.Equal(t, c.ThreadID, old)
		require.Equal(t, "new", id)

		return nil
	}
	d.during = func(ctx context.Context, _ func(driver.Event)) {
		if len(d.specs) == 2 {
			second := d.specs[1]
			require.Equal(t, c.ThreadID, d.specs[0].ThreadID)
			require.Empty(t, second.ThreadID)
			require.Equal(t, c.Claim.SessionID, second.SessionID)
			require.Equal(t, c.MessageID, second.MessageID)
			require.NoError(t, second.BindThread(ctx, "new"))

			for _, part := range []string{c.Task.Body, "earlier-answer", "latest-answer"} {
				require.Equal(t, 1, strings.Count(second.Prompt, part))
			}

			require.Contains(t, f.calls(), "restart")
			require.NotEqual(t, d.specs[0].Auth.Token, d.specs[1].Auth.Token)
		}
	}
	_, err := r.Work(t.Context(), c, engine.WorkRequest{SessionID: sessionUUID, Resume: true, Mode: engine.ModeAnswer, Detail: "latest-answer"}, noProgress)
	require.NoError(t, err)
	require.Len(t, d.specs, 2)
}

func TestMissingThreadAfterAdmissionStops(t *testing.T) {
	f, c := newFake(), codexConfig()
	c.Recover, c.RecoverAdmitted, c.ThreadID = true, true, "lost"
	d := &fakeAgent{results: []driver.Result{{Reason: driver.ReasonResumeRefused}}}
	r := f.runner()
	r.drivers.Codex = otherAgent{d}
	r.OpenInference = fakeInference
	result, err := r.Work(t.Context(), c, startWork, noProgress)
	require.NoError(t, err)
	require.Equal(t, engine.OutcomeRecovery, result.Outcome)
	require.False(t, result.CostMissing)
	require.Len(t, d.specs, 1)
}

func TestRecoverReplacementUsesOriginalInput(t *testing.T) {
	f, c := newFake(), codexConfig()
	c.ThreadID, c.Recover, c.RecoverReplacement = "replacement", true, true
	c.PriorAnswers = []string{"prior-marker"}
	d := &fakeAgent{results: []driver.Result{{Reason: driver.ReasonResumeRefused}}}
	r := f.runner()
	r.drivers.Codex = otherAgent{d}
	r.OpenInference = fakeInference
	work := engine.WorkRequest{SessionID: sessionUUID, Resume: true, Mode: engine.ModeFixVerify, Detail: "failure-marker"}
	result, err := r.Work(t.Context(), c, work, noProgress)
	require.NoError(t, err)
	require.Equal(t, engine.OutcomeRecovery, result.Outcome)
	require.NotEmpty(t, result.Summary)
	require.Len(t, d.specs, 1)
	s := d.specs[0]
	require.True(t, s.Recover)
	require.Equal(t, c.ThreadID, s.ThreadID)
	require.Equal(t, c.MessageID, s.MessageID)

	for _, marker := range []string{c.Task.Title, c.Task.Body, work.Detail, c.PriorAnswers[0]} {
		assert.Equal(t, 1, strings.Count(s.Prompt, marker))
	}
}

func TestRefuseMismatchedPromptIdentity(t *testing.T) {
	for _, modify := range []func(*engine.RunConfig){
		func(c *engine.RunConfig) { c.Claim.SessionID = engine.NewSessionID() },
		func(c *engine.RunConfig) { c.MessageID = engine.NewSessionID() },
		func(c *engine.RunConfig) { c.MessageID, c.Claim.MessageID = "", "" },
		func(c *engine.RunConfig) { c.Recover, c.RecoverAdmitted = true, true },
	} {
		f, c := newFake(), codexConfig()
		modify(&c)

		r := f.runner()
		r.drivers.Codex = otherAgent{&fakeAgent{}}
		r.OpenInference = func(context.Context, string, engine.InferenceClaim) (proxy.Authorize, error) {
			t.Fatal("unexpected grant")

			return nil, nil
		}
		_, err := r.Work(t.Context(), c, startWork, noProgress)
		require.Error(t, err)
	}
}

func TestBoundOpeningIncludesImagesBeforeFirstAdmission(t *testing.T) {
	for _, mode := range []string{engine.ModeStart, engine.ModeReadiness} {
		f, c := newFake(), codexConfig()
		c.ThreadID = "bound"
		c.Task.Images = []engine.TaskImage{{Name: "diagram.png", Type: "image/png", Data: []byte("pixels")}}
		d := &fakeAgent{results: []driver.Result{{Reason: driver.ReasonInterrupted}}}
		r := f.runner()
		r.drivers.Codex = otherAgent{d}
		r.OpenInference = fakeInference
		_, err := r.Work(t.Context(), c, engine.WorkRequest{Mode: mode, SessionID: c.Claim.SessionID}, noProgress)
		require.NoError(t, err)
		require.Len(t, d.specs, 1)
		require.Equal(t, c.ThreadID, d.specs[0].ThreadID)
		require.Len(t, d.specs[0].Images, 1)
		require.Equal(t, c.Task.Images[0].Data, d.specs[0].Images[0].Data)
	}
}

func TestUnboundContinuationStartsWithOriginalInput(t *testing.T) {
	for _, recovering := range []bool{false, true} {
		f, c := newFake(), codexConfig()
		c.Recover = recovering
		c.PriorAnswers = []string{"prior-marker"}
		d := &fakeAgent{results: []driver.Result{{Reason: driver.ReasonInterrupted}}}
		r := f.runner()
		r.drivers.Codex = otherAgent{d}
		r.OpenInference = fakeInference
		r.BindThread = func(_ context.Context, claim engine.InferenceClaim, prior, next string) error {
			assert.Empty(t, prior)
			assert.Equal(t, c.Claim, claim)
			assert.Equal(t, "new", next)

			return nil
		}
		_, err := r.Work(t.Context(), c, engine.WorkRequest{SessionID: sessionUUID, Resume: true, Mode: engine.ModeContinue}, noProgress)
		require.NoError(t, err)
		require.Len(t, d.specs, 1)
		s := d.specs[0]
		assert.False(t, s.Recover)
		assert.Empty(t, s.Resume)
		assert.Equal(t, sessionUUID, s.SessionID)
		require.NoError(t, s.BindThread(t.Context(), "new"))

		for _, part := range []string{c.Task.Body, c.PriorAnswers[0]} {
			assert.Equal(t, 1, strings.Count(s.Prompt, part))
		}
	}
}

func TestRejectIncompleteQuestions(t *testing.T) {
	for _, tc := range []struct{ mode, body string }{
		{engine.ModeStart, `{"status":"blocked","questions":[]}`},
		{engine.ModeStart, `{"status":"blocked","questions":["a","  "]}`},
		{engine.ModeReadiness, `{"status":"blocked","questions":[{"question":"  ","suggested_answer":"new"}]}`},
		{engine.ModeReadiness, `{"status":"blocked","questions":[{"question":"a","suggested_answer":"  "}]}`},
	} {
		f, c := newFake(), codexConfig()
		r := f.runner()
		r.drivers.Codex = otherAgent{&fakeAgent{results: []driver.Result{{Reason: driver.ReasonDone, Structured: []byte(tc.body)}}}}
		r.OpenInference = fakeInference
		res, err := r.Work(t.Context(), c, engine.WorkRequest{Mode: tc.mode, SessionID: sessionUUID}, noProgress)
		require.NoError(t, err)
		require.Equal(t, engine.OutcomeUnfinished, res.Outcome)
		require.Empty(t, res.Questions)
	}
}

func TestScreenPreservesFailureDuringProxyDrain(t *testing.T) {
	s := session{c: codexConfig()}
	s.line(sidecar.Line{Type: "inference", Error: proxy.Revoked})
	require.Empty(t, s.failure)
	s.draining = true
	s.line(sidecar.Line{Type: "inference", Error: proxy.Revoked})
	require.Empty(t, s.failure)
	s.c.Claim.Screen = true
	s.line(sidecar.Line{Type: "inference", Error: proxy.Unavailable})
	require.Empty(t, s.failure)
	s.line(sidecar.Line{Type: "inference", Error: proxy.UsageLimit})
	s.line(sidecar.Line{Type: "inference", Error: proxy.Revoked})
	require.Equal(t, proxy.UsageLimit, s.failure)
}

func TestSubscriptionFailureDiagnostics(t *testing.T) {
	for _, failure := range []string{proxy.UsageLimit, proxy.RejectedToken, proxy.Throttled, proxy.InvalidRequest} {
		t.Run(failure, func(t *testing.T) {
			f, c := newFake(), codexConfig()
			reset := time.Now().UTC().Add(time.Hour)
			d := &fakeAgent{results: []driver.Result{readyResult()}}
			r := f.runner()
			r.drivers.Codex = otherAgent{d}
			rejected := 0
			r.OpenInference = func(context.Context, string, engine.InferenceClaim) (proxy.Authorize, error) {
				return func(context.Context, int) proxy.Authorization {
					return proxy.Authorization{Token: "bearer", Rejected: func(ctx context.Context) error {
						rejected++

						return ctx.Err()
					}}
				}, nil
			}
			d.during = func(ctx context.Context, _ func(driver.Event)) {
				auth := f.ups[len(f.ups)-1].req.Authorize(ctx, 1)
				require.Equal(t, "bearer", auth.Token)
				require.Nil(t, auth.Rejected)
				f.lines(sidecar.Line{Type: "inference", Error: failure, Diagnostic: &proxy.Diagnostic{Status: 429, RequestID: "req_123", Code: "secret\nvalue", ResetsAt: reset}})
			}
			res, err := r.Work(t.Context(), c, readinessWork, noProgress)
			require.NoError(t, err)
			require.True(t, res.CostMissing)
			require.Contains(t, res.Detail, "req_123")
			require.NotContains(t, res.Detail, "secret")
			require.Equal(t, failure == proxy.RejectedToken, rejected == 1)

			if failure == proxy.UsageLimit {
				require.Equal(t, reset, res.ResetsAt)
			} else {
				require.Zero(t, res.ResetsAt)
			}
		})
	}
}

func TestSubscriptionUsageOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	f, c := newFake(), codexConfig()
	d := &fakeAgent{results: []driver.Result{{Reason: driver.ReasonInterrupted, Usage: []driver.Usage{{Model: c.Agent.Model, Input: 123456}}}}}
	r := f.runner()
	r.drivers.Codex = otherAgent{d}
	r.OpenInference = fakeInference
	d.during = func(ctx context.Context, _ func(driver.Event)) {
		for i := 1; i <= 2; i++ {
			require.NotEmpty(t, f.ups[len(f.ups)-1].req.Authorize(ctx, i).Token)
			f.lines(sidecar.Line{Type: "usage", Usage: &proxy.Usage{Model: c.Agent.Model, Input: 5, CacheRead: 20, Output: 3}})
		}

		cancel()
	}
	res, err := r.Work(ctx, c, readinessWork, noProgress)
	require.ErrorIs(t, err, context.Canceled)
	require.Equal(t, 2, res.Turns)
	require.True(t, res.CostMissing)
	require.Len(t, res.Usage, 1)
	require.EqualValues(t, 10, res.Usage[0].Input)
	require.EqualValues(t, 40, res.Usage[0].CacheRead)
	require.EqualValues(t, 6, res.Usage[0].Output)
}

func TestScreenReportsConfirmedLimit(t *testing.T) {
	f, c := newFake(), codexConfig()
	sc := screenConfig()
	sc.Harness, sc.Connection, sc.Endpoint = c.Harness, c.Connection, c.Endpoint
	sc.Claim = engine.InferenceClaim{ID: "screen", TaskID: c.TaskID, Connection: c.Connection, Model: sc.Agent.Model, Limit: 1, Screen: true}
	reset := time.Now().UTC().Add(time.Hour)
	d := &fakeAgent{results: []driver.Result{answered(`{"verdict":"pass","trigger":""}`)}}
	d.during = func(context.Context, func(driver.Event)) {
		f.lines(sidecar.Line{Type: "inference", Error: proxy.UsageLimit, Diagnostic: &proxy.Diagnostic{ResetsAt: reset}})
	}
	r := f.runner()
	r.drivers.Codex = otherAgent{d}
	r.OpenInference = fakeInference
	result, err := r.Screen(t.Context(), sc)
	require.NoError(t, err)
	require.Equal(t, engine.ScreenIncomplete, result.Outcome)
	require.Equal(t, engine.OutcomeUsageLimit, result.Failure)
	require.Equal(t, reset, result.ResetsAt)
}
