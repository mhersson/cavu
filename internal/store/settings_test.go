package store

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSettings(t *testing.T) {
	t.Parallel()

	s := openTest(t)
	ctx := context.Background()

	_, ok, err := s.Setting(ctx, "runtime")
	require.NoError(t, err)
	require.False(t, ok)

	require.NoError(t, s.SetSetting(ctx, "runtime", "docker"))
	require.NoError(t, s.SetSetting(ctx, "model_work", "m"))
	require.NoError(t, s.SetSetting(ctx, "runtime", "podman"))

	v, ok, err := s.Setting(ctx, "runtime")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "podman", v)

	all, err := s.Settings(ctx)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"runtime": "podman", "model_work": "m"}, all)
}

func TestUpdateSettingsRollsBackTheWholeWrite(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()
	require.NoError(t, s.SetSetting(ctx, "model_work", "before"))
	require.NoError(t, s.PutSecret(ctx, "secret", []byte("before")))

	err := s.UpdateSettings(ctx, SettingsUpdate{
		Apply: func(map[string]string) (map[string]string, error) {
			return map[string]string{"model_work": "after", "effort_work": "high"}, nil
		},
		Secrets:           map[string][]byte{"secret": []byte("after")},
		Credentials:       []Credential{{Name: "new", Kind: "token"}},
		RemoveCredentials: map[string]string{"absent": "forge.absent."},
	})
	require.ErrorIs(t, err, ErrNotFound)
	settings, err := s.Settings(ctx)
	require.NoError(t, err)
	require.Equal(t, map[string]string{"model_work": "before"}, settings)

	secret, ok, err := s.Secret(ctx, "secret")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, []byte("before"), secret)

	credentials, err := s.Credentials(ctx)
	require.NoError(t, err)
	require.Empty(t, credentials)
}

func TestUpdateSettingsSerializesConcurrentChanges(t *testing.T) {
	s := openTest(t)
	ctx := t.Context()

	done := make(chan error, 8)
	for range cap(done) {
		go func() {
			done <- s.UpdateSettings(ctx, SettingsUpdate{Apply: func(current map[string]string) (map[string]string, error) {
				current["result"] += "x"

				return current, nil
			}})
		}()
	}

	for range cap(done) {
		require.NoError(t, <-done)
	}

	got, ok, err := s.Setting(ctx, "result")
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "xxxxxxxx", got)
}
