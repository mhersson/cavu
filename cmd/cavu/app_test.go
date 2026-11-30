package main

import (
	"context"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/forge"
	"github.com/mhersson/cavu/internal/push"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestMain points the default data directory at one of its own, so a test
// that forgets --data-dir never reaches the real one, and refuses the runtime
// to a test that forgets the fake.
func TestMain(m *testing.M) {
	detectRuntime = func(context.Context, string, *forge.Client) (containerRuntime, error) {
		return nil, errors.New("a unit test drives no container runtime")
	}
	pollEvery = 5 * time.Millisecond

	dir, err := os.MkdirTemp("", "cavu-cmd-test-")
	if err == nil {
		err = os.Setenv("XDG_DATA_HOME", dir)
	}

	if err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}

	os.Unsetenv("CAVU_DATA_DIR")

	code := m.Run()

	_ = os.RemoveAll(dir)

	os.Exit(code)
}

// fakeRuntime records what the verbs ask of the container runtime.
type fakeRuntime struct {
	name     string // the runtime detected
	builds   []sandbox.BuildOptions
	image    string              // the image whose labels were read
	labels   sandbox.ImageLabels // the image's, when found
	found    bool
	removals []removal
	runner   *fakeRunner
	forge    *forge.Client // the client the runners would get
}

// removal is one RemoveOrphans call.
type removal struct {
	instanceID string
	keepRuns   []int64
}

func (f *fakeRuntime) RemoveOrphans(_ context.Context, instanceID string, keepRuns []int64) error {
	f.removals = append(f.removals, removal{instanceID, keepRuns})

	return nil
}

func (f *fakeRuntime) BuildImage(_ context.Context, o sandbox.BuildOptions, _ io.Writer) error {
	f.builds = append(f.builds, o)

	return nil
}

func (f *fakeRuntime) ImageInfo(_ context.Context, name string) (sandbox.ImageLabels, bool, error) {
	f.image = name

	return f.labels, f.found, nil
}

func (f *fakeRuntime) Runner() engine.Runner { return f.runner }

// fakeRunner answers a project check and a run's actions as a test sets them,
// records what it is asked, and runs no command. A batch's drives may overlap,
// so what it records is guarded.
type fakeRunner struct {
	checks     []engine.RunConfig
	check      engine.PrepareResult
	suggestion string
	checkErr   error

	mu         sync.Mutex
	actions    []engine.ActionKind // prepare, work, verify, review, export and publish, in the order asked
	work       engine.WorkResult
	works      map[int64]engine.WorkResult // a task's own session, in place of work
	duringWork func(ctx context.Context)   // runs inside Work with its context, as a person might act while a session runs
	published  engine.PublishResult        // the pull request Publish opens; with no number it fails
	observed   *engine.Observation         // what a look at a pull request sees; nil fails it, as with GitHub down
	looked     []int64                     // the task of each look's config, in order
	duringLook func(ctx context.Context)   // runs inside Observe with its context, before the look ends
	releases   []release
	removed    []engine.RunRef // the projects whose volumes were removed
	removeErr  error
}

// note records what the runner was asked.
func (r *fakeRunner) note(f func()) {
	r.mu.Lock()
	defer r.mu.Unlock()

	f()
}

// release is one Release call, with its context's error at the call.
type release struct {
	ref    engine.RunRef
	remove engine.Remove
	ctxErr error
}

func (r *fakeRunner) CheckEnvironment(_ context.Context, c engine.RunConfig) (engine.PrepareResult, string, error) {
	r.checks = append(r.checks, c)

	return r.check, r.suggestion, r.checkErr
}

func (r *fakeRunner) NewIssues(context.Context, engine.IssueQuery) (engine.IssueList, error) {
	return engine.IssueList{}, nil
}

func (r *fakeRunner) Screen(context.Context, engine.ScreenConfig) (engine.ScreenResult, error) {
	return engine.ScreenResult{Outcome: engine.ScreenPass}, nil
}

func (r *fakeRunner) Prepare(context.Context, engine.RunConfig) (engine.PrepareResult, error) {
	r.note(func() { r.actions = append(r.actions, engine.KindPrepare) })

	return engine.PrepareResult{BaseCommit: "base123", Tools: []string{"go@1.27"}, Baseline: engine.ResultPassed}, nil
}

func (r *fakeRunner) Work(ctx context.Context, c engine.RunConfig, _ engine.WorkRequest, progress func(engine.Progress)) (engine.WorkResult, error) {
	res := r.work

	r.note(func() {
		r.actions = append(r.actions, engine.KindWork)

		if w, ok := r.works[c.TaskID]; ok {
			res = w
		}
	})

	progress(engine.Progress{Type: engine.AgentText, Payload: engine.AgentTextPayload{Text: "Reading the login handler."}})

	if r.duringWork != nil {
		r.duringWork(ctx)
	}

	if err := ctx.Err(); err != nil {
		return engine.WorkResult{}, err
	}

	return res, nil
}

func (r *fakeRunner) Verify(context.Context, engine.RunConfig) (engine.VerifyResult, error) {
	r.note(func() { r.actions = append(r.actions, engine.KindVerify) })

	return engine.VerifyResult{Result: engine.ResultPassed, Command: "make test"}, nil
}

func (r *fakeRunner) Review(context.Context, engine.RunConfig, engine.ReviewRequest, func(engine.Progress)) (engine.ReviewResult, error) {
	r.note(func() { r.actions = append(r.actions, engine.KindReview) })

	return engine.ReviewResult{Outcome: engine.ReviewReviewed, Asked: engine.Verdict{Pass: true}, Built: engine.Verdict{Pass: true}}, nil
}

func (r *fakeRunner) Export(_ context.Context, _ engine.RunConfig, commit string) (engine.ExportResult, error) {
	r.note(func() { r.actions = append(r.actions, engine.KindExport) })

	return engine.ExportResult{
		HeadCommit: commit, Diff: []byte("diff --git a/login.go b/login.go\n"), Bundle: []byte("bundle"), FilesChanged: 1,
		DiffStat: []string{"login.go | 1 +", "1 file changed, 1 insertion(+)"},
	}, nil
}

func (r *fakeRunner) Publish(context.Context, engine.RunConfig, engine.PublishRequest) (engine.PublishResult, error) {
	r.note(func() { r.actions = append(r.actions, engine.KindPublish) })

	if r.published.Number == 0 {
		return engine.PublishResult{}, errors.New("fake: the runner does not publish")
	}

	return r.published, nil
}

var errNoPullRequest = errors.New("fake: no pull request")

func (r *fakeRunner) Observe(ctx context.Context, c engine.RunConfig, _ int) (engine.Observation, error) {
	r.note(func() { r.looked = append(r.looked, c.TaskID) })

	if r.duringLook != nil {
		r.duringLook(ctx)
	}

	if r.observed != nil {
		return *r.observed, nil
	}

	return engine.Observation{}, errNoPullRequest
}

// Ready and Reply fail, as with GitHub down; Describe writes a batch's text.
func (r *fakeRunner) Ready(context.Context, engine.RunConfig, string) error { return errNoPullRequest }

func (r *fakeRunner) Reply(context.Context, engine.RunConfig, int, string) error {
	return errNoPullRequest
}

func (r *fakeRunner) Describe(context.Context, engine.RunConfig, int, string) error { return nil }

func (r *fakeRunner) RemoveProject(_ context.Context, ref engine.RunRef) error {
	r.note(func() { r.removed = append(r.removed, ref) })

	return r.removeErr
}

func (r *fakeRunner) Release(ctx context.Context, ref engine.RunRef, remove engine.Remove) error {
	r.note(func() { r.releases = append(r.releases, release{ref, remove, ctx.Err()}) })

	return nil
}

func useFakeRuntime(t *testing.T, fake *fakeRuntime) {
	t.Helper()

	prev := detectRuntime
	detectRuntime = func(_ context.Context, name string, f *forge.Client) (containerRuntime, error) {
		fake.name, fake.forge = name, f

		return fake, nil
	}

	t.Cleanup(func() { detectRuntime = prev })
}

// bundleOf is srv's certificate as a CA bundle.
func bundleOf(srv *httptest.Server) []byte {
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: srv.Certificate().Raw})
}

// The forge client the runners get trusts the CA bundle ca_bundle_path names.
func TestRuntimeForgeClientTrustsTheCABundle(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v3/repos/o/n" {
			http.NotFound(w, r)

			return
		}

		_, _ = w.Write([]byte(`{}`))
	}))
	t.Cleanup(srv.Close)

	repo, err := forge.ParseRepo(srv.URL + "/o/n")
	require.NoError(t, err)

	fake := &fakeRuntime{}
	useFakeRuntime(t, fake)

	dir := t.TempDir()
	check := func() error {
		a, err := openApp(t.Context(), dir)
		require.NoError(t, err)

		defer a.close()

		_, err = a.runtime(t.Context())
		require.NoError(t, err)

		return fake.forge.Check(t.Context(), repo, forge.Access{Token: "ghp_testtoken"})
	}

	require.Error(t, check(), "no bundle holds the server's certificate yet")

	bundle := filepath.Join(t.TempDir(), "ca.pem")
	require.NoError(t, os.WriteFile(bundle, bundleOf(srv), 0o600))
	cavuIn(t, dir, "settings", "set", "ca_bundle_path", bundle)

	require.NoError(t, check())
}

// storedSettings reads the settings table of the data directory dir.
func storedSettings(t *testing.T, dir string) map[string]string {
	t.Helper()

	a, err := openApp(t.Context(), dir)
	require.NoError(t, err)

	defer a.close()

	all, err := a.store.Settings(t.Context())
	require.NoError(t, err)

	return all
}

func TestOpenAppCreatesTheDataDirectoryOnFirstUse(t *testing.T) {
	ctx := t.Context()
	dir := filepath.Join(t.TempDir(), "data")

	a, err := openApp(ctx, dir)
	require.NoError(t, err)

	id, ok, err := a.store.Setting(ctx, "instance_id")
	require.NoError(t, err)
	require.True(t, ok)
	assert.Regexp(t, `^[0-9a-f]{16}$`, id)
	require.NoError(t, a.vault.Set(ctx, "forge_token", "sealed-on-first-open"))
	a.close()

	for path, mode := range map[string]os.FileMode{dir: 0o700, filepath.Join(dir, "master.key"): 0o600} {
		info, err := os.Stat(path)
		require.NoError(t, err)
		assert.Equal(t, mode, info.Mode().Perm(), path)
	}

	a, err = openApp(ctx, dir)
	require.NoError(t, err)

	defer a.close()

	again, _, err := a.store.Setting(ctx, "instance_id")
	require.NoError(t, err)
	assert.Equal(t, id, again)

	got, _, err := a.vault.Get(ctx, "forge_token")
	require.NoError(t, err)
	assert.Equal(t, "sealed-on-first-open", got, "the master key is kept")
}

// A new key would orphan every browser's subscription.
func TestOpenAppKeepsThePushKey(t *testing.T) {
	dir := t.TempDir()

	key := func() string {
		a, err := openApp(t.Context(), dir)
		require.NoError(t, err)

		defer a.close()

		sealed, ok, err := a.vault.Get(t.Context(), "push.vapid_key")
		require.NoError(t, err)
		require.True(t, ok)
		assert.Equal(t, push.EncodeKey(a.pushKey), sealed)

		return sealed
	}

	first := key()
	assert.Equal(t, first, key())
}

func TestLockRefusesASecondHolder(t *testing.T) {
	dir := t.TempDir()
	lockFile := filepath.Join(dir, "lock")

	first, err := openApp(t.Context(), dir)
	require.NoError(t, err)

	second, err := openApp(t.Context(), dir)
	require.NoError(t, err)

	defer second.close()

	require.NoError(t, first.lock("verb"))

	err = second.lock("verb")
	require.Error(t, err)
	assert.Contains(t, err.Error(), lockFile)

	first.close()
	assert.FileExists(t, lockFile)
	require.NoError(t, second.lock("verb"), "closing the holder releases the lock")
}

func TestLockRole(t *testing.T) {
	dir := t.TempDir()

	// holder takes the lock as role, then a second app on dir is refused and reads the role.
	holder := func(role string) *app {
		first, err := openApp(t.Context(), dir)
		require.NoError(t, err)
		require.NoError(t, first.lock(role))

		second, err := openApp(t.Context(), dir)
		require.NoError(t, err)

		defer second.close()

		require.Error(t, second.lock("verb"))

		got, err := second.lockHolder()
		require.NoError(t, err)
		assert.Equal(t, role, got)

		return first
	}

	holder("serve").close()
	holder("verb").close()
}

func TestDataDirResolution(t *testing.T) {
	t.Setenv("HOME", "/home/person")
	t.Setenv("XDG_DATA_HOME", "")
	t.Setenv("CAVU_DATA_DIR", "")

	steps := []struct {
		env, value, flag, want string
	}{
		{want: "/home/person/.local/share/cavu"},
		{env: "XDG_DATA_HOME", value: "/xdg", want: "/xdg/cavu"},
		{env: "CAVU_DATA_DIR", value: "/env/cavu", want: "/env/cavu"},
		{flag: "/flag/cavu", want: "/flag/cavu"},
	}

	for _, s := range steps {
		if s.env != "" {
			t.Setenv(s.env, s.value)
		}

		got, err := dataDir(s.flag)
		require.NoError(t, err)
		assert.Equal(t, s.want, got)
	}
}
