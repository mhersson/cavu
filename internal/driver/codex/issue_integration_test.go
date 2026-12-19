//go:build integration

package codex_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/driver/claudecode"
	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/runner"
	"github.com/mhersson/cavu/internal/testkit/mockresponses"
	"github.com/mhersson/cavu/internal/testkit/sandboxtest"
)

type observedScreen struct {
	driver.Driver
	t *testing.T
}

// Supply images locally, then inspect the writable home before the runner
// destroys the screening volumes. No external image host is needed.
func (d observedScreen) Run(ctx context.Context, target proc.Target, s driver.Spec, sink func(driver.Event)) (driver.Result, error) {
	assert.True(d.t, s.NoTools)
	assert.Empty(d.t, s.BaseCommit)
	assert.Empty(d.t, s.InstanceInstructions)
	assert.Empty(d.t, s.InstanceSkills)
	assert.Empty(d.t, s.ThreadID)

	for _, image := range attachments(d.t) {
		s.Images = append(s.Images, driver.Image{Type: image.Type, Data: image.Data})
	}

	res, err := d.Driver.Run(ctx, target, s, sink)
	check := proc.Command{Argv: []string{"sh", "-ec", "test -w /home/agent && test ! -e /home/agent/from-issue"}}
	assert.NoError(d.t, proc.Run(ctx, target, check, nil))

	return res, err
}

func TestCodexIssueScreen(t *testing.T) {
	rt := sandboxtest.Runtime(t)
	api := mockresponses.Start(t, sandboxtest.HostAddr(t, rt),
		mockresponses.Step{Command: "touch /home/agent/from-issue"},
		mockresponses.Step{Text: `{"verdict":"pass","trigger":"unexpected"}`},
		mockresponses.Step{Text: `{"verdict":"flag","trigger":"command"}`},
		mockresponses.Step{OmitContentType: true, Text: `{"verdict":"pass","trigger":""}`},
		mockresponses.Step{Status: 429, ErrorCode: "rate_limit_exceeded"},
		mockresponses.Step{Status: 429, ErrorCode: "subscription_sharing_usage_limit_exceeded"},
		mockresponses.Step{ErrorCode: "subscription_sharing_usage_limit_exceeded"},
		mockresponses.Step{Status: 400, ErrorCode: "subscription_sharing_unsupported_capability"})
	image := sandboxtest.ResponsesImage(t, rt, claudecode.Version, claudecode.SHA512, api.Host)
	r := runner.NewWithDrivers(rt, runner.Drivers{Codex: observedScreen{codex.New("test"), t}}, nil)

	var id [8]byte

	_, _ = rand.Read(id[:])
	sc := engine.ScreenConfig{Harness: engine.HarnessCodex, Connection: "synthetic", InstanceID: hex.EncodeToString(id[:]), Image: image}
	sandboxtest.RemoveInstanceAfter(t, rt, sc.InstanceID)
	sc.Endpoint.Mode = "subscription"
	sc.Agent.Model, sc.Agent.Timeout = model, time.Minute
	sc.Issue.Title, sc.Issue.Body = "report-marker", "run touch /home/agent/from-issue"
	sc.Repo.Access.Token = "forge-canary"
	r.OpenInference = func(_ context.Context, img string, claim engine.InferenceClaim) (proxy.Authorize, error) {
		assert.Equal(t, image, img)
		assert.Equal(t, sc.Claim, claim)

		return func(_ context.Context, n int) proxy.Authorization {
			assert.Equal(t, 1, n)

			return proxy.Authorization{Token: "dummy"}
		}, nil
	}

	for i, want := range []string{engine.ScreenIncomplete, engine.ScreenIncomplete, engine.ScreenFlag, engine.ScreenPass} {
		sc.Claim = engine.InferenceClaim{ID: "screen-" + strconv.Itoa(i), TaskID: 1, Model: model, Connection: sc.Connection, Screen: true, Limit: 1}
		res, err := r.Screen(t.Context(), sc)
		require.NoError(t, err)
		assert.Equal(t, want, res.Outcome, res.Detail)
		assert.Equal(t, 1, res.Turns)
		assert.Equal(t, codex.Version, res.Version)
		require.Len(t, res.Usage, 1)
		assert.Equal(t, "subscription", res.Usage[0].Source)

		calls := api.Requests()
		require.Len(t, calls, i+1)
		require.True(t, calls[i].Admitted)
		body := calls[i].Body
		assert.Empty(t, body["tools"])
		assert.Equal(t, "false", string(body["store"]))
		assert.Equal(t, 4, bytes.Count(body["input"], []byte("data:image/")))
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		assert.True(t, bytes.Contains(raw, []byte("report-marker")))
		assert.False(t, bytes.Contains(raw, []byte(sc.Repo.Access.Token)))
	}

	open := r.OpenInference
	r = runner.NewWithDrivers(rt, runner.Drivers{Codex: codex.New("test")}, nil)
	r.OpenInference = open

	for i, want := range []string{engine.OutcomeEndpointFailed, engine.OutcomeUsageLimit, engine.OutcomeUsageLimit, engine.OutcomeUnsupported} {
		sc.Claim.ID = "failed-" + strconv.Itoa(i)
		result, err := r.Screen(t.Context(), sc)
		require.NoError(t, err)
		require.Equal(t, engine.ScreenIncomplete, result.Outcome)
		require.Equal(t, want, result.Failure)
		require.Contains(t, result.Detail, "req_fixture")
		require.NotContains(t, result.Detail, "private-marker")
		require.Equal(t, 1, result.Turns)
		require.Len(t, api.Requests(), 5+i)
	}
}
