//go:build integration

package doctor

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver/claudecode"
	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/runner"
	"github.com/mhersson/cavu/internal/testkit/mockapi"
	"github.com/mhersson/cavu/internal/testkit/mockresponses"
	"github.com/mhersson/cavu/internal/testkit/sandboxtest"
)

func TestMain(m *testing.M) { sandboxtest.Main(m) }

func TestDoctorCodexAgainstMock(t *testing.T) {
	rt := sandboxtest.Runtime(t)
	api := mockresponses.Start(t, sandboxtest.HostAddr(t, rt),
		mockresponses.Step{Command: "test ! -e .git && echo cavu"},
		mockresponses.Step{Text: `{"status":"done","summary":"first-marker","title":"","assumptions":[],"questions":[],"where_to_look":[]}`},
		mockresponses.Step{Text: `{"status":"done","summary":"cavu","title":"","assumptions":[],"questions":[],"where_to_look":[]}`, CachedTokens: 8})
	image := sandboxtest.ResponsesImage(t, rt, claudecode.Version, claudecode.SHA512, api.Host)

	var id [8]byte

	_, _ = rand.Read(id[:])
	instance := hex.EncodeToString(id[:])
	sandboxtest.RemoveInstanceAfter(t, rt, instance)

	var requests atomic.Int64

	checks := Run(t.Context(), Deps{
		Version:      strings.TrimPrefix(image, "cavu-sandbox:"),
		AgentVersion: claudecode.Version, CodexVersion: codex.Version, CodexProbe: codex.Probe,
		Settings: map[string]string{
			"runtime": rt.Kind, "instance_id": instance, "harness": engine.HarnessCodex, "endpoint_mode": "subscription",
			"model_work": "gpt-6.2-sol", "commit_name": "CAVU", "commit_email": "cavu@example.com",
		},
		Connection: "test-account",
		Authorize: func(_ context.Context, n int) proxy.Authorization {
			assert.Equal(t, requests.Add(1), int64(n))

			return proxy.Authorization{Token: "dummy"}
		},
		Drivers: runner.Drivers{ClaudeCode: claudecode.New(), Codex: codex.New("test")},
		host:    &runtimeHost{image: image, instance: instance, labels: sandboxtest.Labels()},
	})
	for _, check := range byName(t, checks) {
		if check.Name == "forge" {
			assert.True(t, check.Skipped)
		} else {
			assert.True(t, check.OK && !check.Warning, "%+v", check)
		}
	}

	got := api.Requests()
	require.Len(t, got, CodexRequests)

	for _, req := range got {
		assert.True(t, req.Admitted)
	}

	assert.Contains(t, string(got[2].Body["input"]), "first-marker")
}

// TestDoctorAgainstMock runs every check on the built image with the pinned
// claude, in key mode against the mock. Without a forge token, forge is the
// one check skipped.
func TestDoctorAgainstMock(t *testing.T) {
	r := sandboxtest.Runtime(t)
	image := sandboxtest.Image(t, r, claudecode.Version, claudecode.SHA512, nil)
	mock := mockapi.Start(t, []mockapi.Step{
		{Tool: "Bash", Input: map[string]any{"command": "echo cavu"}},
		{Tool: mockapi.Structured, Input: map[string]any{"status": "done"}},
		{Tool: mockapi.Structured, Input: map[string]any{"status": "done"}},
	})

	b := make([]byte, 8)
	_, _ = rand.Read(b)
	instance := hex.EncodeToString(b)

	sandboxtest.RemoveInstanceAfter(t, r, instance)

	credential := "doctor-credential-" + instance
	checks := Run(t.Context(), Deps{
		Version:      strings.TrimPrefix(image, "cavu-sandbox:"),
		AgentVersion: claudecode.Version,
		CodexVersion: codex.Version,
		CodexProbe:   codex.Probe,
		Settings: map[string]string{
			"runtime": r.Kind, "instance_id": instance, "endpoint_mode": "key", "endpoint_url": mock.HostURL(),
			"endpoint_auth_header": "bearer", "model_work": "claude-haiku-5-5", "commit_name": "CAVU", "commit_email": "cavu@example.com",
		},
		Credential: credential,
		Drivers:    runner.Drivers{ClaudeCode: claudecode.New()},
		host:       &runtimeHost{image: image, instance: instance, labels: sandboxtest.Labels()},
	})

	for _, c := range byName(t, checks) {
		if c.Name == "forge" {
			assert.True(t, c.Skipped, "%+v", c)

			continue
		}

		assert.True(t, c.OK, "%+v", c)
	}

	assert.Equal(t, 0, ExitCode(checks))

	// The tool call and the structured result, then the resumed turn's result,
	// each through the sidecar with the real credential.
	var calls int

	for _, req := range mock.Requests() {
		if req.ModelCall {
			calls++

			assert.Equal(t, "Bearer "+credential, req.Header.Get("Authorization"))
		}
	}

	assert.Equal(t, 3, calls)
}
