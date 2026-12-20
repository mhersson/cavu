package engine_test

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/engine"
)

func TestApplySettingsSwitch(t *testing.T) {
	current := map[string]string{
		"instance_id": "abc", "commit_name": "Example", "commit_email": "cavu@example.com",
		"endpoint_mode": "key", "endpoint_url": "https://gateway.example", "endpoint_auth_header": "x-api-key",
		"model_work": "old", "effort_work": "high", "model_review": "old-review", "effort_review": "low", "model_strong": "old-strong", "effort_strong": "max",
	}
	before := maps.Clone(current)
	changes := map[string]string{"harness": "codex", "model_work": "new", "model_review": "review", "effort_strong": "high"}
	next, err := engine.ApplySettings(current, changes)
	require.NoError(t, err)
	assert.Equal(t, before, current)
	assert.Equal(t, "subscription", next["endpoint_mode"])
	assert.Equal(t, current["endpoint_url"], next["endpoint_url"])
	assert.Equal(t, current["endpoint_auth_header"], next["endpoint_auth_header"])

	c, err := engine.ReadSettings(next)
	require.NoError(t, err)
	assert.Equal(t, engine.HarnessCodex, c.Harness)
	assert.Equal(t, "subscription", c.Endpoint.Mode)
	assert.Empty(t, c.Endpoint.URL)
	assert.Empty(t, c.Endpoint.AuthHeader)
	assert.Equal(t, "new", c.Agent.Model)
	assert.Empty(t, c.Agent.Effort)
	assert.Equal(t, "review", c.Agent.Review.Model)
	assert.Empty(t, c.Agent.Review.Effort)
	assert.Equal(t, "new", c.Agent.Strong.Model)
	assert.Equal(t, "high", c.Agent.Strong.Effort)

	_, err = engine.ApplySettings(next, map[string]string{"endpoint_mode": "key"})
	require.ErrorIs(t, err, engine.ErrRefused)

	back, err := engine.ApplySettings(next, map[string]string{"harness": ""})
	require.NoError(t, err)
	c, err = engine.ReadSettings(back)
	require.NoError(t, err)
	assert.Equal(t, engine.HarnessClaudeCode, c.Harness)
	assert.Equal(t, "key", c.Endpoint.Mode)
	assert.Equal(t, current["endpoint_url"], c.Endpoint.URL)
	assert.Equal(t, current["endpoint_auth_header"], c.Endpoint.AuthHeader)
	original, err := engine.ReadSettings(current)
	require.NoError(t, err)
	assert.Equal(t, original.Agent, c.Agent)

	back, err = engine.ApplySettings(back, map[string]string{"endpoint_mode": "subscription"})
	require.NoError(t, err)
	assert.Equal(t, "subscription", back["claude_endpoint_mode"])
}

func TestSwitchRestoresRawOverridesAndKeepsEditsSeparate(t *testing.T) {
	current := map[string]string{"model_work": "a", "endpoint_mode": "subscription", "effort_work": "low"}
	apply := func(changes map[string]string) {
		t.Helper()

		next, err := engine.ApplySettings(current, changes)
		require.NoError(t, err)

		current = next
	}

	apply(map[string]string{"harness": "codex", "model_work": "b", "effort_work": "high", "model_review": "review"})
	apply(map[string]string{"model_strong": "strong", "effort_review": "medium"})
	apply(map[string]string{"harness": "claude-code", "model_work": "a2"})
	assert.Equal(t, "low", current["effort_work"])
	assert.Empty(t, current["model_review"])
	assert.Empty(t, current["model_strong"])

	apply(map[string]string{"harness": "codex", "model_review": "", "effort_review": ""})
	assert.Equal(t, "b", current["model_work"])
	assert.Equal(t, "high", current["effort_work"])
	assert.Equal(t, "strong", current["model_strong"])
	apply(map[string]string{"harness": "claude-code"})
	assert.Equal(t, "a2", current["model_work"])
	assert.Equal(t, map[string]string{"model_work": "b", "effort_work": "high", "model_strong": "strong"}, engine.OtherModels(current))

	_, err := engine.ApplySettings(current, map[string]string{"harness": "codex", "model_work": ""})
	require.ErrorIs(t, err, engine.ErrRefused)
	apply(map[string]string{"harness": "codex", "model_work": "b2", "effort_work": "low"})
	assert.Empty(t, current["model_review"])
	assert.Empty(t, current["effort_review"])
	assert.Empty(t, current["effort_strong"])
}

func TestSettingsFirstClaudeModeCannotBeInferredFromCodex(t *testing.T) {
	h := newHarness(t)
	ctx := t.Context()
	require.NoError(t, h.store.SetSetting(ctx, "harness", "codex"))
	require.NoError(t, h.store.SetSetting(ctx, "endpoint_mode", "subscription"))
	require.NoError(t, h.vault.Set(ctx, engine.SecretEndpointCredential, "gateway-key"))

	change := map[string]string{"harness": "claude-code", "model_work": "new"}
	require.ErrorIs(t, h.loop.ValidateReplay(ctx, change), engine.ErrRefused)
	require.ErrorIs(t, h.loop.ChangeSettings(ctx, change, nil, nil), engine.ErrRefused)
	_, _, err := h.vault.GetForMode(ctx, engine.SecretEndpointCredential, "subscription")
	require.Error(t, err)

	change["endpoint_mode"] = "key"
	change["endpoint_url"] = "https://gateway.example"
	change["endpoint_auth_header"] = "bearer"
	require.NoError(t, h.loop.ChangeSettings(ctx, change, nil, nil))
	got, ok, err := h.vault.GetForMode(ctx, engine.SecretEndpointCredential, "key")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "gateway-key", got)
}

func TestApplySettingsRefusesInvalidSwitch(t *testing.T) {
	current := map[string]string{"model_work": "old", "endpoint_mode": "subscription"}

	before := maps.Clone(current)
	for _, changes := range []map[string]string{
		{"harness": "codex"},
		{"harness": "codex", "model_work": " "},
		{"harness": "codex", "model_work": "new", "endpoint_mode": "key"},
		{"harness": "unknown", "model_work": "new"},
		{"harness": "codex", "model_work": "new", "task_max_turns": "bad"},
	} {
		_, err := engine.ApplySettings(current, changes)
		require.ErrorIs(t, err, engine.ErrRefused)
		assert.Equal(t, before, current)
	}
}

func TestApplySettingsInitialSetup(t *testing.T) {
	current, err := engine.ApplySettings(nil, map[string]string{"endpoint_mode": "key"})
	require.NoError(t, err)
	current, err = engine.ApplySettings(current, map[string]string{"model_review": "review"})
	require.NoError(t, err)
	current, err = engine.ApplySettings(current, map[string]string{"harness": "claude-code"})
	require.NoError(t, err)
	assert.Equal(t, "review", current["model_review"])
}
