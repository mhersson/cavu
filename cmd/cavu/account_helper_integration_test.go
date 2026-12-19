//go:build integration

package main

import (
	"crypto/rand"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver/claudecode"
	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/testkit/sandboxtest"
)

func TestAccountHelperInContainer(t *testing.T) {
	t.Cleanup(sandboxtest.Cleanup)

	r := sandboxtest.Runtime(t)
	image := sandboxtest.Image(t, r, claudecode.Version, claudecode.SHA512, nil)
	instance := hex.EncodeToString([]byte(rand.Text()[:8]))
	sandboxtest.RemoveInstanceAfter(t, r, instance)

	unavailable := accountHelper(r, image+"-absent", instance)
	reply, err := unavailable(t.Context(), codex.AccountRequest{Operation: codex.Renew})
	require.ErrorIs(t, err, codex.ErrNotSent)
	assert.Empty(t, reply)

	// Missing client identity is rejected by the adapter before any HTTP.
	call := accountHelper(r, image, instance)

	for _, op := range []string{codex.Renew, codex.VerifyPending} {
		reply, err := call(t.Context(), codex.AccountRequest{Operation: op})
		require.ErrorIs(t, err, codex.ErrReconnect)
		assert.Empty(t, reply)
	}

	containers, volumes, err := r.List(t.Context(), "cavu.instance="+instance)
	require.NoError(t, err)
	assert.Empty(t, containers)
	assert.Empty(t, volumes)
}
