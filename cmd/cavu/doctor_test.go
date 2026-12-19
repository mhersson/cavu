package main

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/doctor"
	"github.com/mhersson/cavu/internal/driver/claudecode"
	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/forge"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// fakeDoctor replaces doctor.Run for the test and returns what it was handed.
func fakeDoctor(t *testing.T, checks []doctor.Check) *doctor.Deps {
	t.Helper()

	var got doctor.Deps

	prev := runDoctor
	runDoctor = func(_ context.Context, d doctor.Deps) []doctor.Check {
		got = d

		return checks
	}

	t.Cleanup(func() { runDoctor = prev })

	return &got
}

func TestDoctorCodexSkipsTheClaudeCredential(t *testing.T) {
	ctx := t.Context()
	a, err := openApp(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(a.close)
	require.NoError(t, a.store.PutSecret(ctx, engine.SecretEndpointCredential, []byte("invalid ciphertext")))
	require.NoError(t, a.store.SetSetting(ctx, "harness", engine.HarnessCodex))

	d, err := a.doctorDeps(ctx)
	require.NoError(t, err)
	require.NoError(t, d.CredentialErr)
	assert.Empty(t, d.Credential)
	assert.NotNil(t, d.Drivers.Codex)
	assert.Empty(t, d.Connection)
	assert.Nil(t, d.Authorize)

	require.NoError(t, a.store.SetSetting(ctx, "harness", engine.HarnessClaudeCode))
	d, err = a.doctorDeps(ctx)
	require.NoError(t, err)
	require.Error(t, d.CredentialErr)
	assert.Empty(t, d.Credential)
}

func doctorCodexApp(t *testing.T) *app {
	t.Helper()

	a, err := openApp(t.Context(), t.TempDir())
	require.NoError(t, err)
	t.Cleanup(a.close)
	require.NoError(t, a.store.SetSetting(t.Context(), "harness", engine.HarnessCodex))

	return a
}

func doctorLogin(t *testing.T, a *app, lifetime time.Duration) string {
	t.Helper()

	ctx := t.Context()
	a.accounts = codex.NewAccounts(a.vault, func(_ context.Context, req codex.AccountRequest) (codex.AccountReply, error) {
		switch req.Operation {
		case codex.Renew:
			return codex.AccountReply{}, codex.ErrInvalidClient
		case codex.Revoke:
			return codex.AccountReply{}, nil
		}

		require.Equal(t, codex.ExchangeCode, req.Operation)

		return codex.AccountReply{
			Registration: codex.Registration{ClientID: "client", Subject: "subject"},
			Tokens:       codex.Tokens{Access: "test-access", Refresh: "test-refresh", Scope: "chatgpt.tokens.use.direct", ExpiresAt: time.Now().Add(lifetime)},
		}, nil
	})
	candidate, err := a.accounts.Enroll(ctx, codex.Exchange{ClientID: "client"}, true)
	require.NoError(t, err)
	require.NoError(t, a.accounts.Activate(ctx, candidate))

	return candidate.Registration.Reference
}

func TestDoctorDistinguishesInvalidRegistrationFromUnreadableCredentials(t *testing.T) {
	ctx := t.Context()
	a := doctorCodexApp(t)
	ref := doctorLogin(t, a, 30*time.Second)
	_, err := a.accounts.Access(ctx, ref)
	require.ErrorIs(t, err, codex.ErrInvalidClient)
	d, err := a.doctorDeps(ctx)
	require.NoError(t, err)
	assert.True(t, d.InvalidClient)
	require.NoError(t, d.CredentialErr)
	assert.Nil(t, d.Authorize)

	b := doctorCodexApp(t)
	require.NoError(t, b.store.ReplaceRegistration(ctx, engine.HarnessCodex, nil, []byte("invalid ciphertext")))
	d, err = b.doctorDeps(ctx)
	require.NoError(t, err)
	assert.False(t, d.InvalidClient)
	require.Error(t, d.CredentialErr)
	assert.Nil(t, d.Authorize)
}

func TestDoctorGrantIsBoundToOneLoginAndBudget(t *testing.T) {
	ctx := t.Context()
	a := doctorCodexApp(t)
	ref := doctorLogin(t, a, time.Hour)

	d, err := a.doctorDeps(ctx)
	require.NoError(t, err)
	require.Nil(t, d.Authorize)
	require.ErrorIs(t, d.CredentialErr, engine.ErrInferenceStale)

	require.NoError(t, a.lock(roleVerb))
	d, err = a.doctorDeps(ctx)
	require.NoError(t, err)
	require.NoError(t, d.CredentialErr)
	require.NotNil(t, d.Authorize)
	assert.Equal(t, ref, d.Connection)
	assert.Empty(t, d.Credential)
	assert.Equal(t, proxy.Revoked, d.Authorize(ctx, 2).Failure)

	for seq := 1; seq <= doctor.CodexRequests; seq++ {
		reply := d.Authorize(ctx, seq)
		assert.Equal(t, "test-access", reply.Token)
		assert.NotNil(t, reply.Rejected)
		assert.Equal(t, proxy.Revoked, d.Authorize(ctx, seq).Failure)
	}

	assert.Equal(t, proxy.LimitReached, d.Authorize(ctx, doctor.CodexRequests+1).Failure)
	require.NoError(t, a.accounts.Logout(ctx))
	assert.Equal(t, proxy.Reconnect, d.Authorize(ctx, 1).Failure)
}

func TestDoctorPassesCredentialModeMismatchToSettingsCheck(t *testing.T) {
	const key = "private-gateway-credential"

	ctx := t.Context()
	a, err := openApp(ctx, t.TempDir())
	require.NoError(t, err)
	t.Cleanup(a.close)
	require.NoError(t, a.store.SetSetting(ctx, "endpoint_mode", "key"))
	require.NoError(t, a.vault.Set(ctx, engine.SecretEndpointCredential, key))
	require.NoError(t, a.store.SetSetting(ctx, "endpoint_mode", "subscription"))

	d, err := a.doctorDeps(ctx)
	require.NoError(t, err)
	require.Error(t, d.CredentialErr)
	assert.NotContains(t, d.CredentialErr.Error(), key)
	assert.Empty(t, d.Credential)

	require.NoError(t, a.store.SetSetting(ctx, "endpoint_mode", "key"))
	d, err = a.doctorDeps(ctx)
	require.NoError(t, err)
	require.NoError(t, d.CredentialErr)
	assert.Equal(t, key, d.Credential)
}

func TestDoctorVerb(t *testing.T) {
	dir := t.TempDir()
	bundle := filepath.Join(t.TempDir(), "ca.pem")
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) }))
	t.Cleanup(srv.Close)
	require.NoError(t, os.WriteFile(bundle, bundleOf(srv), 0o600))

	srvRepo, err := forge.ParseRepo(srv.URL + "/o/n")
	require.NoError(t, err)

	cavuIn(t, dir, "settings", "set", "ca_bundle_path", bundle)
	cavuIn(t, dir, "project", "add", "web", "--repo", repo, "--verify", "make test")
	cavuIn(t, dir, "project", "add", "api", "--repo", "https://example.com/api.git", "--base", "dev", "--verify", "make test")

	for name, value := range map[string]string{"endpoint_credential": "cred", "forge_token": "tok", "forge_app_key": "app-key"} {
		code, _, stderr := withStdin(value+"\n", "secret", "set", name, "--data-dir", dir)
		require.Equal(t, 0, code, stderr)
	}

	cases := []struct {
		name   string
		checks []doctor.Check
		code   int
	}{
		{"a failure", []doctor.Check{
			{Name: "runtime", OK: true},
			{Name: "image", Detail: "missing", Fix: "rebuild it"},
			{Name: "claude_code", Skipped: true, Detail: "an earlier step failed"},
			{Name: "forge", OK: true, Warning: true, Detail: "slow"},
		}, 1},
		{"no failure", []doctor.Check{
			{Name: "runtime", OK: true},
			{Name: "claude_code", Skipped: true},
			{Name: "forge", OK: true, Warning: true},
		}, 0},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := fakeDoctor(t, tc.checks)

			code, stdout, stderr := runCavu("doctor", "--data-dir", dir)
			assert.Equal(t, tc.code, code, stderr)

			lines := strings.Split(strings.TrimSpace(stdout), "\n")
			require.GreaterOrEqual(t, len(lines), len(tc.checks))

			for _, c := range tc.checks {
				var mine []string

				for _, l := range lines {
					if strings.Contains(l, c.Name) {
						mine = append(mine, l)
					}
				}

				require.Len(t, mine, 1, c.Name)
				assert.Equal(t, c.Skipped, strings.Contains(mine[0], "skipped"), c.Name)
				assert.Equal(t, c.Warning, strings.Contains(mine[0], "warning"), c.Name)
			}

			assert.Equal(t, version, got.Version)
			assert.Equal(t, claudecode.Version, got.AgentVersion)
			assert.Equal(t, codex.Version, got.CodexVersion)
			assert.NotNil(t, got.CodexProbe)
			assert.Equal(t, "cred", got.Credential)

			for _, p := range got.Projects {
				assert.Equal(t, engine.ForgeAccess{Token: "tok"}, p.Access)
				require.NoError(t, p.AccessErr)
			}

			assert.Equal(t, bundleOf(srv), got.CABundle)
			assert.Equal(t, bundle, got.Settings["ca_bundle_path"])
			assert.NotNil(t, got.Drivers.ClaudeCode)
			require.NotNil(t, got.Forge)
			require.NoError(t, got.Forge.Check(t.Context(), srvRepo, forge.Access{Token: "tok"}), "the forge client trusts the CA bundle")
			require.Len(t, got.Projects, 2, "every project, in the store's order")
			assert.Equal(t, "api", got.Projects[0].Name)
			assert.Equal(t, "https://example.com/api.git", got.Projects[0].RepoURL)
			assert.Equal(t, "dev", got.Projects[0].BaseBranch)
			assert.True(t, got.Projects[0].Publish, "publish is on by default")
			assert.Equal(t, "web", got.Projects[1].Name)
			assert.Equal(t, repo, got.Projects[1].RepoURL)
			assert.Equal(t, "main", got.Projects[1].BaseBranch)
			assert.NotEqual(t, got.Projects[0].ID, got.Projects[1].ID)
		})
	}

	cavuIn(t, dir, "project", "set", "api", "--switch", "publish=off")

	got := fakeDoctor(t, nil)
	code, _, stderr := runCavu("doctor", "--data-dir", dir)
	require.Equal(t, 0, code, stderr)
	require.Len(t, got.Projects, 2)
	assert.False(t, got.Projects[0].Publish)
	assert.True(t, got.Projects[1].Publish)
}

func TestDoctorWithoutProject(t *testing.T) {
	got := fakeDoctor(t, []doctor.Check{{Name: "runtime", OK: true}})

	code, _, stderr := runCavu("doctor", "--data-dir", t.TempDir())
	assert.Equal(t, 0, code, stderr)
	assert.Empty(t, got.Projects)
}

func TestDoctorIsRefusedByLock(t *testing.T) {
	dir := t.TempDir()
	got := fakeDoctor(t, nil)
	holdLock(t, dir, "verb")

	code, _, stderr := runCavu("doctor", "--data-dir", dir)
	assert.Equal(t, 1, code)
	assert.Contains(t, stderr, filepath.Join(dir, "lock"))
	assert.Empty(t, got.Version, "no check runs")
}

func TestDoctorRefusedUnderAServer(t *testing.T) {
	dir := t.TempDir()
	got := fakeDoctor(t, nil)
	holdLock(t, dir, "serve")

	code, _, stderr := runCavu("doctor", "--data-dir", dir)
	assert.Equal(t, 1, code)
	assert.NotEmpty(t, stderr)
	assert.NotContains(t, stderr, filepath.Join(dir, "lock"), "the server is named, not the lock")
	assert.Empty(t, got.Version, "no check runs")
}

func TestDoctorDepsResolvesEachProjectsCredential(t *testing.T) {
	ctx := t.Context()
	dir := runData(t)

	for name, value := range map[string]string{"forge_token": "default-tok", "forge_app_key": "default-key", "endpoint_credential": "cred"} {
		code, _, stderr := withStdin(value+"\n", "secret", "set", name, "--data-dir", dir)
		require.Equal(t, 0, code, stderr)
	}

	cavuIn(t, dir, "settings", "set", "forge_app_id", "9")

	code, _, stderr := withStdin("acme-tok\n", "credential", "set", "acme", "--data-dir", dir)
	require.Equal(t, 0, code, stderr)

	code, _, stderr = withStdin("app-key\n", "credential", "set", "work", "--app-id", "7", "--data-dir", dir)
	require.Equal(t, 0, code, stderr)

	cavuIn(t, dir, "project", "add", "plain", "--repo", repo, "--no-verify")
	cavuIn(t, dir, "project", "add", "named", "--repo", repo, "--no-verify", "--forge-credential", "acme")
	cavuIn(t, dir, "project", "add", "app", "--repo", repo, "--no-verify", "--forge-credential", "work")

	a, err := openApp(ctx, dir)
	require.NoError(t, err)

	defer a.close()

	byName := func(d doctor.Deps) map[string]doctor.Project {
		m := map[string]doctor.Project{}
		for _, p := range d.Projects {
			m[p.Name] = p
		}

		return m
	}

	d, err := a.doctorDeps(ctx)
	require.NoError(t, err)

	ps := byName(d)
	assert.Empty(t, ps["plain"].Credential)
	assert.Equal(t, engine.ForgeAccess{Token: "default-tok", AppID: 9, AppKey: "default-key"}, ps["plain"].Access)
	assert.Equal(t, "acme", ps["named"].Credential)
	assert.Equal(t, engine.ForgeAccess{Token: "acme-tok"}, ps["named"].Access)
	assert.Equal(t, "work", ps["app"].Credential)
	assert.Equal(t, int64(7), ps["app"].Access.AppID)

	for _, p := range ps {
		require.NoError(t, p.AccessErr, p.Name)
	}

	require.NoError(t, a.vault.Delete(ctx, engine.CredentialSecretName("work", engine.CredentialApp)))

	d, err = a.doctorDeps(ctx)
	require.NoError(t, err, "a project's access failing is its line's to report")

	ps = byName(d)
	require.Error(t, ps["app"].AccessErr)
	require.NoError(t, ps["named"].AccessErr)
	require.NoError(t, ps["plain"].AccessErr)
}
