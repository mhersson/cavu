package main

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSettingsRejectUnknownKey(t *testing.T) {
	dir := t.TempDir()
	before := storedSettings(t, dir)

	for _, key := range []string{"max_turns", "instance_id"} {
		code, stdout, stderr := runCavu("settings", "set", key, "0123456789abcdef", "--data-dir", dir)

		assert.Equal(t, 1, code)
		assert.Empty(t, stdout)
		assert.Contains(t, stderr, key)
	}

	assert.Equal(t, before, storedSettings(t, dir))
}

func TestSettingsValidateEnums(t *testing.T) {
	dir := t.TempDir()

	code, _, _ := runCavu("settings", "set", "endpoint_mode", "both", "--data-dir", dir)
	assert.Equal(t, 1, code)
	assert.NotContains(t, storedSettings(t, dir), "endpoint_mode")

	for _, mode := range []string{"subscription", "key"} {
		code, _, _ = runCavu("settings", "set", "endpoint_mode", mode, "--data-dir", dir)
		require.Equal(t, 0, code)
		assert.Equal(t, mode, storedSettings(t, dir)["endpoint_mode"])
	}
}

func TestSettingsShowPrintsSortedPairs(t *testing.T) {
	dir := t.TempDir()

	for _, kv := range [][2]string{{"model_work", "model-a"}, {"commit_name", "CAVU Bot"}} {
		code, _, _ := runCavu("settings", "set", kv[0], kv[1], "--data-dir", dir)
		require.Equal(t, 0, code)
	}

	a, err := openApp(t.Context(), dir)
	require.NoError(t, err)
	require.NoError(t, a.store.SetSetting(t.Context(), "claude_endpoint_mode", "key"))
	a.close()

	code, stdout, stderr := runCavu("settings", "show", "--data-dir", dir)

	require.Equal(t, 0, code)
	assert.Empty(t, stderr)

	id := storedSettings(t, dir)["instance_id"]
	assert.Equal(t, "commit_name=CAVU Bot\ninstance_id="+id+"\nmodel_work=model-a\n", stdout)
}

func TestSettingsRejectMalformedPairsBeforeOpeningData(t *testing.T) {
	fallback := filepath.Join(t.TempDir(), "fallback")
	dir := filepath.Join(t.TempDir(), "data")
	t.Setenv("CAVU_DATA_DIR", fallback)

	for _, flag := range []string{"--data-dir", "-data-dir", "--data-dir=" + dir, "-data-dir=" + dir} {
		code, _, _ := runCavu("settings", "set", "model_work", "m", "model_review", flag)
		assert.Equal(t, 2, code)
	}

	code, _, _ := runCavu("settings", "set", "model_work", "m", "concurrency", "0", "--data-dir", dir)
	assert.Equal(t, 1, code)
	assert.NoDirExists(t, fallback)
	assert.NoDirExists(t, dir)
}

func TestSettingsUsageErrors(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "data")

	for _, args := range [][]string{
		{"settings"},
		{"settings", "list"},
		{"settings", "set"},
		{"settings", "set", "model_work"},
		{"settings", "set", "model_work", "model-a", "extra"},
		{"settings", "show", "extra"},
		{"settings", "show", "--verbose"},
	} {
		code, stdout, _ := runCavu(append(args, "--data-dir", dir)...)

		assert.Equal(t, 2, code, args)
		assert.Empty(t, stdout, args)
	}

	assert.NoDirExists(t, dir)
}

func TestSettingsSetSeveralKeys(t *testing.T) {
	dir := t.TempDir()
	cavuIn(t, dir, "settings", "set", "model_work", "a", "effort_work", "high", "endpoint_mode", "subscription")
	got := storedSettings(t, dir)
	assert.Equal(t, "a", got["model_work"])
	assert.Equal(t, "high", got["effort_work"])
	assert.Equal(t, "subscription", got["endpoint_mode"])

	for _, bad := range [][]string{
		{"model_work", "b", "concurrency", "0"},
		{"model_work", "b", "model_work", "c"},
		{"harness", "codex", "model_work", "b"},
		{"model_work", "b", "harness", "unknown"},
	} {
		cmd := append([]string{"settings", "set"}, bad...)
		code, _, _ := runCavu(append(cmd, "--data-dir", dir)...)
		assert.NotZero(t, code)
		assert.Equal(t, got, storedSettings(t, dir))
	}
}
