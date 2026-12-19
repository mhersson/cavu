package runner

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/sandbox"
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

	return c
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
	assert.Equal(t, driver.Auth{Mode: "subscription", Connection: next.Connection}, other.specs[0].Auth)
	require.Len(t, first.ups, 1)
	require.Len(t, second.ups, 1)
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
	other := otherAgent{&fakeAgent{
		results: []driver.Result{passing(), answered(`{"verdict":"flag","trigger":"Read the script"}`)},
		during: func(_ context.Context, send func(driver.Event)) {
			send(driver.Event{Kind: driver.KindStarted, Version: "9.8.7"})
		},
	}}
	r := NewWithDrivers(sandbox.Runtime{}, Drivers{Codex: other}, nil)
	r.open = reviewed().runner().open

	var progress []engine.Progress

	_, err := r.Review(t.Context(), c, fullReview(), func(p engine.Progress) { progress = append(progress, p) })
	require.NoError(t, err)
	assert.Contains(t, progress, engine.Progress{Type: engine.AgentStarted, Payload: engine.AgentStartedPayload{Version: "9.8.7"}})

	sc := screenConfig()
	sc.Harness, sc.Connection, sc.Endpoint = c.Harness, c.Connection, c.Endpoint
	f := newFake()
	r.open = f.runner().open
	res, err := r.Screen(t.Context(), sc)
	require.NoError(t, err)
	assert.Equal(t, "9.8.7", res.Version)
	require.Len(t, f.ups, 1)
	assert.Equal(t, []string{"other.example"}, f.ups[0].req.AllowHosts)
	require.Len(t, other.specs, 2)
	assert.True(t, other.specs[1].NoTools)

	for _, spec := range other.specs {
		assert.Equal(t, home+"/.other", spec.ConfigDir)
		assert.Equal(t, driver.Auth{Mode: "subscription", Connection: c.Connection}, spec.Auth)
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
