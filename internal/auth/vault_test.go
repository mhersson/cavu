package auth_test

import (
	"bytes"
	"context"
	"path/filepath"
	"testing"

	"github.com/mhersson/cavu/internal/auth"
	"github.com/mhersson/cavu/internal/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func openStore(t *testing.T) *store.Store {
	t.Helper()

	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "cavu.db"))
	require.NoError(t, err)

	t.Cleanup(func() { _ = s.Close() })

	return s
}

func newVault(t *testing.T, s *store.Store, master []byte) *auth.Vault {
	t.Helper()

	v, err := auth.NewVault(s, master)
	require.NoError(t, err)

	return v
}

func TestVaultRoundTrip(t *testing.T) {
	ctx := context.Background()
	v := newVault(t, openStore(t), testKey(t))

	got, ok, err := v.Get(ctx, "forge_token")
	require.NoError(t, err)
	assert.False(t, ok)
	assert.Empty(t, got)

	require.NoError(t, v.Set(ctx, "forge_token", "ghp_firstvalue"))
	require.NoError(t, v.Set(ctx, "endpoint_credential", "sk-ant-secretvalue"))
	require.NoError(t, v.Set(ctx, "forge_token", "ghp_replaced"))

	got, ok, err = v.Get(ctx, "forge_token")
	require.NoError(t, err)
	assert.True(t, ok)
	assert.Equal(t, "ghp_replaced", got)

	values, err := v.Values(ctx)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"ghp_replaced", "sk-ant-secretvalue"}, values)
}

func TestVaultStoresCiphertext(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)
	v := newVault(t, s, testKey(t))

	const plain = "ghp_plaintextmustnotappear"

	require.NoError(t, v.Set(ctx, "forge_token", plain))

	sealed, ok, err := s.Secret(ctx, "forge_token")
	require.NoError(t, err)
	require.True(t, ok)
	assert.False(t, bytes.Contains(sealed, []byte(plain)))
}

func TestVaultWrongKey(t *testing.T) {
	ctx := context.Background()
	s := openStore(t)

	require.NoError(t, newVault(t, s, testKey(t)).Set(ctx, "forge_token", "ghp_value12345"))

	other := newVault(t, s, testKey(t))

	got, _, err := other.Get(ctx, "forge_token")
	require.ErrorIs(t, err, auth.ErrDecrypt)
	assert.Empty(t, got)

	values, err := other.Values(ctx)
	require.ErrorIs(t, err, auth.ErrDecrypt)
	assert.Nil(t, values)
}

func TestVaultDelete(t *testing.T) {
	ctx := context.Background()
	v := newVault(t, openStore(t), testKey(t))

	require.NoError(t, v.Set(ctx, "forge_token", "ghp_value12345"))
	require.NoError(t, v.Set(ctx, "endpoint_credential", "sk-ant-kept"))

	require.NoError(t, v.Delete(ctx, "forge_token"))
	require.NoError(t, v.Delete(ctx, "never_set"), "an unknown name is a no-op")

	_, ok, err := v.Get(ctx, "forge_token")
	require.NoError(t, err)
	assert.False(t, ok)

	values, err := v.Values(ctx)
	require.NoError(t, err)
	assert.Equal(t, []string{"sk-ant-kept"}, values)
}

func TestValuesSkipsOpeningExcludedSecret(t *testing.T) {
	ctx := t.Context()
	s := openStore(t)
	v := newVault(t, s, testKey(t))
	require.NoError(t, s.PutSecret(ctx, "dormant", []byte("unreadable")))
	require.NoError(t, v.Set(ctx, "active", "secret"))
	values, err := v.Values(ctx, "dormant")
	require.NoError(t, err)
	assert.Equal(t, []string{"secret"}, values)
}

func TestVaultRegistration(t *testing.T) {
	ctx := t.Context()
	s := openStore(t)
	v := newVault(t, s, testKey(t))
	key := store.RegistrationPrefix + "test"
	entry := map[string]string{"token": "synthetic-credential", "reference": "public-reference"}

	var target map[string]string

	missing, err := v.Registration(ctx, "test", &target)
	require.NoError(t, err)
	require.Nil(t, missing)
	require.Empty(t, target)

	first, err := v.ReplaceRegistration(ctx, "test", nil, entry, entry["token"])
	require.NoError(t, err)
	_, err = v.ReplaceRegistration(ctx, "test", nil, nil)
	require.ErrorIs(t, err, store.ErrConflict)
	require.ErrorIs(t, v.Set(ctx, key, "generic"), store.ErrRegistration)
	require.ErrorIs(t, v.Delete(ctx, key), store.ErrRegistration)
	require.ErrorIs(t, s.UpdateSettings(ctx, store.SettingsUpdate{Secrets: map[string][]byte{key: nil}}), store.ErrRegistration)

	read, err := v.Registration(ctx, "test", &target)
	require.NoError(t, err)
	require.Equal(t, entry, target)
	require.Equal(t, first, read)
	require.False(t, bytes.Contains(read, []byte(entry["token"])))

	values, err := v.Values(ctx)
	require.NoError(t, err)
	require.Contains(t, values, entry["token"])
	require.NotContains(t, values, entry["reference"])

	next, err := v.ReplaceRegistration(ctx, "test", read, entry, entry["token"])
	require.NoError(t, err)
	require.NotEqual(t, first, next)
	_, err = v.ReplaceRegistration(ctx, "test", first, nil)
	require.ErrorIs(t, err, store.ErrConflict)
}
