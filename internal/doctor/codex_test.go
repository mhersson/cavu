package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/mhersson/cavu/internal/sidecar"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type codexDriver struct {
	*fakeDriver
	t         *testing.T
	host      *fakeHost
	cache     int64
	toolError bool
	failure   string
}

func greenCodex(t *testing.T) (Deps, *fakeHost, *codexDriver) {
	t.Helper()

	d, h, claude := green(t, "subscription")
	d.Settings["harness"] = engine.HarnessCodex
	d.Connection = "account-1"
	d.Authorize = func(context.Context, int) proxy.Authorization { return proxy.Authorization{Token: "test-access"} }
	c := &codexDriver{fakeDriver: &fakeDriver{version: d.CodexVersion, results: claude.results}, t: t, host: h, cache: 8}
	c.results[1].Structured = json.RawMessage(`{"status":"done","summary":"cavu"}`)
	d.Drivers.Codex = c

	return d, h, c
}

func (c *codexDriver) Run(ctx context.Context, _ proc.Target, s driver.Spec, sink func(driver.Event)) (driver.Result, error) {
	c.specs = append(c.specs, s)
	req := c.host.ups[len(c.host.ups)-1]
	require.NotNil(c.t, req.Authorize)
	res := c.results[len(c.specs)-1]
	res.SessionID = s.Resume

	if s.Resume == "" {
		require.NoError(c.t, s.BindThread(ctx, "test-thread"))
		res.SessionID = s.SessionID

		sink(driver.Event{Kind: driver.KindToolUse, ToolID: "call"})
		sink(driver.Event{Kind: driver.KindToolResult, ToolID: "call", ToolError: c.toolError})
	}

	for seq := 1; seq <= req.Inference.Limit; seq++ {
		reply := req.Authorize(ctx, seq)
		if ctx.Err() != nil {
			require.Empty(c.t, reply.Token)
			require.Equal(c.t, proxy.Revoked, reply.Failure)

			return driver.Result{}, ctx.Err()
		}

		require.Equal(c.t, "test-access", reply.Token)
		require.Nil(c.t, reply.Rejected)

		if c.failure != "" {
			c.host.lines(sidecar.Line{Type: "inference", Error: c.failure, Diagnostic: &proxy.Diagnostic{Status: 403, Code: "private-error"}})
			require.ErrorIs(c.t, ctx.Err(), context.Canceled)

			break
		}
	}

	if s.Resume != "" {
		c.host.lines(sidecar.Line{Type: "usage", Usage: &proxy.Usage{Model: s.Model, CacheRead: c.cache}})
	}

	return res, nil
}

func TestDoctorCodexPrerequisites(t *testing.T) {
	for _, change := range []func(*Deps, *fakeHost){
		func(d *Deps, _ *fakeHost) { d.Connection = "" },
		func(d *Deps, _ *fakeHost) { d.Authorize = nil },
		func(d *Deps, _ *fakeHost) { d.CredentialErr = engine.ErrInferenceStale },
		func(d *Deps, _ *fakeHost) { d.Settings["endpoint_mode"] = "key" },
		func(d *Deps, _ *fakeHost) { d.Settings["model_work"] = "   " },
		func(d *Deps, _ *fakeHost) { d.Settings["effort_work"] = "very high" },
		func(d *Deps, _ *fakeHost) { d.Settings["effort_review"] = "very high" },
		func(d *Deps, _ *fakeHost) { d.CodexProbe = nil },
		func(_ *Deps, h *fakeHost) { h.route = true },
		func(_ *Deps, h *fakeHost) { h.labels.CodexVersion = "stale" },
	} {
		d, h, c := greenCodex(t)
		change(&d, h)

		checks := Run(t.Context(), d)
		assert.Equal(t, 1, ExitCode(checks))
		assert.True(t, byName(t, checks)["endpoint"].Skipped)
		assert.Empty(t, h.ups)
		assert.Empty(t, c.specs)
	}
}

func TestDoctorCodexAccountFailures(t *testing.T) {
	actions := map[string]bool{}

	for _, change := range []func(*Deps){
		func(d *Deps) { d.InvalidClient = true },
		func(d *Deps) { d.CredentialErr = errors.New("private-vault-error") },
		func(d *Deps) { d.Connection = "" },
		func(d *Deps) { d.Authorize = nil },
	} {
		d, _, _ := greenCodex(t)
		change(&d)
		checks := byName(t, Run(t.Context(), d))
		c := checks["settings"]
		assert.False(t, c.OK)
		assert.True(t, checks["endpoint"].Skipped)
		assert.True(t, checks["forge"].OK)
		assert.NotEmpty(t, c.Fix)
		assert.NotContains(t, c.Detail, "private-")
		assert.False(t, actions[c.Fix])
		actions[c.Fix] = true
	}
}

func TestDoctorCodexSandboxFailures(t *testing.T) {
	actions := map[string]bool{}

	for _, cause := range []error{sandbox.ErrSidecarDown, sandbox.ErrNotIsolated, sandbox.ErrOutOfMemory, errors.New("private-launch-error")} {
		d, h, c := greenCodex(t)
		h.inferenceErr = fmt.Errorf("private-runtime-output: %w", cause)
		checks := byName(t, Run(t.Context(), d))
		endpoint := checks["endpoint"]
		assert.False(t, endpoint.Skipped || endpoint.OK)
		assert.Empty(t, c.specs)
		assert.NotContains(t, endpoint.Detail, "private-")
		assert.NotContains(t, endpoint.Fix, "model_work")
		assert.NotEmpty(t, endpoint.Fix)
		assert.False(t, actions[endpoint.Fix])
		actions[endpoint.Fix] = true
	}
}

func TestDoctorCodexCancellationRevokesPendingAuthorization(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	d, h, c := greenCodex(t)
	d.Authorize = func(context.Context, int) proxy.Authorization {
		cancel()

		return proxy.Authorization{Token: "test-access"}
	}
	d.Projects = nil
	checks := Run(ctx, d)
	assert.Equal(t, 1, ExitCode(checks))
	assert.False(t, byName(t, checks)["endpoint"].OK)
	assert.Len(t, c.specs, 1)
	assert.Equal(t, 1, h.downs)
	assert.Equal(t, 2, h.destroys)
}

func TestDoctorCodexCacheMissIsAWarning(t *testing.T) {
	d, _, c := greenCodex(t)
	c.cache = 0
	checks := Run(t.Context(), d)
	endpoint := byName(t, checks)["endpoint"]
	assert.True(t, endpoint.OK && endpoint.Warning)
	assert.Equal(t, 0, ExitCode(checks))
}

func TestDoctorCodexRejectsInvalidResults(t *testing.T) {
	for _, change := range []func(*codexDriver){
		func(c *codexDriver) { c.toolError = true },
		func(c *codexDriver) { c.results[0].Structured = json.RawMessage(`{"status":"blocked"}`) },
		func(c *codexDriver) {
			c.results[1].Structured = json.RawMessage(`{"status":"done","summary":"private-value"}`)
		},
		func(c *codexDriver) {
			c.results[1] = driver.Result{Reason: driver.ReasonResumeRefused, Detail: "private-detail"}
		},
	} {
		d, h, c := greenCodex(t)
		change(c)

		checks := Run(t.Context(), d)
		endpoint := byName(t, checks)["endpoint"]
		assert.False(t, endpoint.OK)
		assert.NotEmpty(t, endpoint.Fix)
		assert.NotContains(t, endpoint.Detail, "private-")
		assert.Equal(t, 1, ExitCode(checks))
		assert.Equal(t, len(c.specs), h.downs)
	}
}

func TestDoctorCodexProxyRefusals(t *testing.T) {
	for _, failure := range []string{proxy.RejectedToken, proxy.Reconnect, proxy.Restricted, proxy.Registration, proxy.UsageLimit, proxy.Unavailable, proxy.InvalidRequest} {
		t.Run(failure, func(t *testing.T) {
			d, h, c := greenCodex(t)
			c.failure = failure
			h.downErr = errors.New("private-teardown-error")
			rejected := false
			d.Authorize = func(context.Context, int) proxy.Authorization {
				return proxy.Authorization{Token: "test-access", Rejected: func(context.Context) error {
					rejected = true

					return nil
				}}
			}

			checks := Run(t.Context(), d)
			endpoint := byName(t, checks)["endpoint"]
			assert.False(t, endpoint.OK)
			assert.NotEmpty(t, endpoint.Fix)
			assert.NotContains(t, endpoint.Detail, "private-")
			assert.NotContains(t, endpoint.Detail, "test-access")
			assert.NotEqual(t, runtimeFix, endpoint.Fix)
			assert.Equal(t, failure == proxy.Registration, strings.Contains(endpoint.Fix, "login --new-account"))
			assert.Equal(t, failure == proxy.RejectedToken, rejected)
			assert.Len(t, c.specs, 1)
			assert.Equal(t, 1, h.downs)
		})
	}
}
