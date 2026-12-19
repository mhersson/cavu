package doctor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/forge"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/runner"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/mhersson/cavu/internal/sidecar"
	"github.com/mhersson/cavu/internal/testkit/forgefake"
	"github.com/mhersson/cavu/internal/testkit/sandboxtest"
)

const (
	credential = "endpoint-credential-5d1f8a2c" //nolint:gosec // a dummy
	forgeToken = "forge-token-6b1e4a7f"         //nolint:gosec // a dummy
	pinned     = "2.1.325"
	version    = "1.4.0"
	routeHead  = "Iface\tDestination\tGateway\tFlags\tRefCnt\tUse\tMetric\tMask\tMTU\tWindow\tIRTT\n"
	// baseCommit is the base branch's head a clone answers.
	baseCommit = "3f1c9a7e5b2d4f6a8c0e1b3d5f7a9c2e4b6d8f0a"
)

var order = []string{"runtime", "no_network", "image", "claude_code", "codex", "sandbox", "settings", "endpoint", "forge"}

// fakeHost answers from its fields and records what the doctor asks of it.
// It runs nothing.
type fakeHost struct {
	downErr  error
	labels   sandbox.ImageLabels
	found    bool
	noMarker bool
	route    bool

	cloneErr func(sidecar.CloneRequest) error // the clone fails with the error it makes from the request

	opened       []int64
	destroys     int
	ups          []sidecar.ProxyRequest
	phases       []sandbox.Phase
	lines        func(sidecar.Line)
	inferenceErr error
	downs        int
	clones       []sidecar.CloneRequest
}

func (h *fakeHost) detect(context.Context, string) (string, error) { return "docker 28.5.1", nil }

func (h *fakeHost) imageLabels(context.Context) (sandbox.ImageLabels, bool, error) {
	return h.labels, h.found, nil
}

func (h *fakeHost) open(projectID int64) (box, error) {
	h.opened = append(h.opened, projectID)

	return fakeBox{h}, nil
}

type fakeBox struct{ h *fakeHost }

func (b fakeBox) EnsureVolumes(context.Context) error { return nil }

func (b fakeBox) Up(_ context.Context, phase sandbox.Phase, p sidecar.ProxyRequest, lines func(sidecar.Line)) (sandbox.Container, error) {
	b.h.ups = append(b.h.ups, p)
	b.h.phases = append(b.h.phases, phase)
	b.h.lines = lines

	if p.Inference != nil {
		return sandbox.Container{}, b.h.inferenceErr
	}

	return sandbox.Container{}, nil
}

func (b fakeBox) Down(context.Context) error {
	b.h.downs++

	return b.h.downErr
}

func (b fakeBox) Clone(_ context.Context, r sidecar.CloneRequest) (string, error) {
	b.h.clones = append(b.h.clones, r)

	if b.h.cloneErr != nil {
		return "", b.h.cloneErr(r)
	}

	return baseCommit, nil
}

func (b fakeBox) Destroy(context.Context, bool) error {
	b.h.destroys++

	return nil
}

func (b fakeBox) scratch(context.Context) (target, error) { return fakeScratch(b), nil }

// fakeScratch answers the doctor's two commands; it starts nothing.
type fakeScratch struct{ h *fakeHost }

func (fakeScratch) Start(context.Context, proc.Command) (proc.Process, error) {
	return nil, errors.New("fake: no process")
}

func (s fakeScratch) Run(_ context.Context, cmd proc.Command, _ time.Duration) (sandbox.Result, error) {
	switch {
	case slices.Contains(cmd.Argv, proc.SandboxMarker) && s.h.noMarker:
		return sandbox.Result{ExitCode: 1}, nil
	case slices.Contains(cmd.Argv, "/proc/net/route") && s.h.route:
		return sandbox.Result{Output: routeHead + "eth0\t00000000\t010011AC\t0003\t0\t0\t0\t00000000\t0\t0\t0\n"}, nil
	case slices.Contains(cmd.Argv, "/proc/net/route"):
		return sandbox.Result{Output: routeHead}, nil
	}

	return sandbox.Result{}, nil
}

// fakeDriver streams one tool call per session and answers with its results
// in order.
type fakeDriver struct {
	version  string
	probeErr error
	results  []driver.Result
	specs    []driver.Spec
}

func (d *fakeDriver) ConfigDir(home string) string { return home + "/.fake" }

func (d *fakeDriver) Probe(context.Context, proc.Target) (string, error) {
	return d.version, d.probeErr
}

func (d *fakeDriver) Hosts(mode string) []string {
	if mode == "subscription" {
		return []string{"model.example"}
	}

	return nil
}

func (d *fakeDriver) Run(_ context.Context, _ proc.Target, s driver.Spec, sink func(driver.Event)) (driver.Result, error) {
	d.specs = append(d.specs, s)

	sink(driver.Event{Kind: driver.KindToolUse, ToolName: "shell"})

	return d.results[len(d.specs)-1], nil
}

func sum(b []byte) string {
	s := sha256.Sum256(b)

	return hex.EncodeToString(s[:])
}

// green is an installation where every check passes.
func green(t *testing.T, mode string) (Deps, *fakeHost, *fakeDriver) {
	t.Helper()

	bundle, _, _ := sandboxtest.CA(t)
	h := &fakeHost{labels: sandbox.ImageLabels{CavuVersion: version, AgentVersion: pinned, CodexVersion: "0.2.0", CABundle: sum(bundle)}, found: true}
	done := driver.Result{Reason: driver.ReasonDone, Structured: json.RawMessage(`{"status":"done"}`)}
	cached := done
	cached.Usage = []driver.Usage{{Model: "model-a", CacheRead: 4096}}
	drv := &fakeDriver{version: pinned, results: []driver.Result{done, cached}}

	return Deps{
		Version:      version,
		AgentVersion: pinned,
		CodexVersion: "0.2.0",
		CodexProbe:   func(context.Context, proc.Target) (string, error) { return "0.2.0", nil },
		Settings: map[string]string{
			"instance_id": "0123456789abcdef", "endpoint_mode": mode, "endpoint_url": "https://gateway.example",
			"endpoint_auth_header": "bearer", "model_work": "model-a", "effort_work": "low",
			"commit_name": "CAVU", "commit_email": "cavu@example.com",
		},
		Credential: credential,
		CABundle:   bundle,
		Projects: []Project{{
			ID: 4, Name: "web", RepoURL: "https://forge.example/team/repo.git", BaseBranch: "main",
			Access: engine.ForgeAccess{Token: forgeToken},
		}},
		Drivers: runner.Drivers{ClaudeCode: drv},
		host:    h,
	}, h, drv
}

func byName(t *testing.T, checks []Check) map[string]Check {
	t.Helper()

	m := map[string]Check{}
	names := make([]string, 0, len(checks))

	for _, c := range checks {
		m[c.Name] = c
		names = append(names, c.Name)
	}

	require.Equal(t, order, names)

	return m
}

func TestDoctorAllGreen(t *testing.T) {
	for _, mode := range []string{"key", "subscription"} {
		t.Run(mode, func(t *testing.T) {
			d, h, drv := green(t, mode)

			checks := Run(t.Context(), d)
			for _, c := range byName(t, checks) {
				assert.True(t, c.OK && !c.Skipped && !c.Warning, "%+v", c)
			}

			assert.Equal(t, 0, ExitCode(checks))
			assert.Equal(t, []int64{0, 4}, h.opened, "the doctor's own sandbox, then the project's for the fetch")
			assert.Equal(t, 4, h.destroys, "each sandbox starts and ends with a Destroy")

			// The sandbox and the session are a run's, but the session's prompt, id and turns.
			c, err := engine.ReadSettings(d.Settings)
			require.NoError(t, err)

			c.Endpoint.Credential = credential

			req, spec, err := runner.AgentPhase(c, drv)
			require.NoError(t, err)
			require.Len(t, h.ups, 1)
			require.Len(t, drv.specs, 2)

			up, first, second := h.ups[0], drv.specs[0], drv.specs[1]
			if mode == "key" {
				req.Model.StandIn, spec.Auth.Token = up.Model.StandIn, up.Model.StandIn
			}

			spec.Prompt, spec.SessionID, spec.MaxTurns = first.Prompt, first.SessionID, first.MaxTurns

			assert.Equal(t, req, up)
			assert.Equal(t, spec, first)
			assert.Equal(t, first.SessionID, second.Resume, "the second turn resumes the session")
			assert.Empty(t, second.SessionID)

			require.Len(t, h.clones, 1)
			assert.Equal(t, d.Projects[0].RepoURL, h.clones[0].URL)
			assert.Equal(t, forgeToken, h.clones[0].Token)
			assert.Equal(t, "main", h.clones[0].BaseBranch)
		})
	}
}

func TestDoctorCABundleChanged(t *testing.T) {
	d, h, _ := green(t, "key")
	configured := d.CABundle
	d.CABundle, _, _ = sandboxtest.CAFromSeed(t, "doctor-test-other-ca-seed-012345")

	checks := byName(t, Run(t.Context(), d))
	assert.False(t, checks["image"].OK)
	assert.Contains(t, checks["image"].Fix, "cavu image build")
	assert.True(t, checks["claude_code"].Skipped)

	t.Run("a bundle configured after an image without one", func(t *testing.T) {
		h.labels.CABundle = ""
		d.CABundle = configured

		assert.False(t, byName(t, Run(t.Context(), d))["image"].OK)
	})

	t.Run("a configured file that is no bundle", func(t *testing.T) {
		d.CABundle = []byte("not a certificate")

		image := byName(t, Run(t.Context(), d))["image"]
		assert.False(t, image.OK)
		assert.NotContains(t, image.Fix, "cavu image build", "a rebuild would not help")
	})
}

func TestDoctorCodexProbeMismatch(t *testing.T) {
	d, _, _ := green(t, "key")
	d.CodexProbe = func(context.Context, proc.Target) (string, error) { return "0.1.0", nil }

	checks := Run(t.Context(), d)
	m := byName(t, checks)
	assert.True(t, m["image"].OK)
	assert.False(t, m["codex"].OK)
	assert.Equal(t, buildFix, m["codex"].Fix)
	assert.Equal(t, 1, ExitCode(checks))
}

func TestDoctorImageVersionMismatch(t *testing.T) {
	tests := []struct {
		name   string
		change func(l *sandbox.ImageLabels)
		names  []string // what the detail names
	}{
		{"another cavu", func(l *sandbox.ImageLabels) { l.CavuVersion = "1.3.0" }, []string{"1.3.0", version}},
		{"another Codex", func(l *sandbox.ImageLabels) { l.CodexVersion = "0.1.0" }, []string{"0.1.0", "0.2.0"}},
		{"another Claude Code", func(l *sandbox.ImageLabels) { l.AgentVersion = "0.0.1" }, []string{"0.0.1", pinned}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d, h, drv := green(t, "key")
			tc.change(&h.labels)

			checks := Run(t.Context(), d)
			m := byName(t, checks)
			assert.False(t, m["image"].OK)
			assert.Contains(t, m["image"].Fix, "cavu image build")

			for _, v := range tc.names {
				assert.Contains(t, m["image"].Detail, v)
			}

			for _, name := range []string{"claude_code", "codex", "sandbox", "endpoint"} {
				assert.True(t, m[name].Skipped, name)
				assert.NotEmpty(t, m[name].Detail, "a skip gives its reason")
			}

			assert.Empty(t, h.ups)
			assert.Empty(t, drv.specs)
			assert.Equal(t, 1, ExitCode(checks))
		})
	}
}

// The image's other faults: absent, without the sandbox marker, or a runtime
// whose network none still routes.
func TestDoctorImageFaults(t *testing.T) {
	t.Run("not built", func(t *testing.T) {
		d, h, _ := green(t, "key")
		h.found = false

		m := byName(t, Run(t.Context(), d))
		assert.True(t, m["no_network"].Skipped)
		assert.False(t, m["image"].OK)
		assert.Contains(t, m["image"].Fix, "cavu image build")
	})

	t.Run("no sandbox marker", func(t *testing.T) {
		d, h, _ := green(t, "key")
		h.noMarker = true

		m := byName(t, Run(t.Context(), d))
		assert.False(t, m["image"].OK)
		assert.Contains(t, m["image"].Fix, "cavu image build")
	})

	t.Run("a route out", func(t *testing.T) {
		d, h, _ := green(t, "key")
		h.route = true

		m := byName(t, Run(t.Context(), d))
		assert.False(t, m["no_network"].OK)
		assert.True(t, m["image"].OK)
	})
}

func TestDoctorMissingSettingNamesKey(t *testing.T) {
	for _, key := range []string{"instance_id", "model_work", "endpoint_url", "endpoint_auth_header", "commit_email", "endpoint_credential"} {
		t.Run(key, func(t *testing.T) {
			d, h, drv := green(t, "key")
			delete(d.Settings, key)

			if key == "endpoint_credential" {
				d.Credential = ""
			}

			checks := Run(t.Context(), d)
			m := byName(t, checks)
			assert.False(t, m["settings"].OK)
			assert.Contains(t, m["settings"].Detail, key)

			for _, name := range []string{"sandbox", "endpoint"} {
				assert.True(t, m[name].Skipped, name)
			}

			assert.Equal(t, key == engine.SecretEndpointCredential, m["forge"].OK)
			assert.Equal(t, key != engine.SecretEndpointCredential, m["forge"].Skipped)
			assert.True(t, m["image"].OK, "a check that needs no setting still runs")
			assert.Empty(t, h.ups)
			assert.Empty(t, drv.specs)
			assert.Equal(t, 1, ExitCode(checks))
		})
	}

	t.Run("a value a run cannot read", func(t *testing.T) {
		d, _, _ := green(t, "key")
		d.Settings["task_max_turns"] = "many"

		settings := byName(t, Run(t.Context(), d))["settings"]
		assert.False(t, settings.OK)
		assert.Contains(t, settings.Detail, "task_max_turns")
	})

	t.Run("subscription mode needs no endpoint url", func(t *testing.T) {
		d, _, _ := green(t, "subscription")
		delete(d.Settings, "endpoint_url")

		assert.True(t, byName(t, Run(t.Context(), d))["settings"].OK)
	})
}

func TestDoctorCredentialErrorStillChecksTheInstallationAndForge(t *testing.T) {
	d, h, drv := green(t, "subscription")
	d.Credential = ""
	d.CredentialErr = errors.New("mode-mismatch")

	checks := Run(t.Context(), d)
	m := byName(t, checks)
	assert.Equal(t, 1, ExitCode(checks))
	assert.False(t, m["settings"].OK)
	assert.Contains(t, m["settings"].Detail, d.CredentialErr.Error())
	assert.Contains(t, m["settings"].Fix, engine.SecretEndpointCredential)
	assert.True(t, m["sandbox"].Skipped)
	assert.True(t, m["endpoint"].Skipped)
	assert.Empty(t, h.ups)
	assert.Empty(t, drv.specs)

	for _, name := range []string{"runtime", "no_network", "image", "claude_code", "codex", "forge"} {
		assert.True(t, m[name].OK, name)
	}
}

func TestDoctorProbeFailures(t *testing.T) {
	d, _, claude := green(t, "subscription")
	claude.probeErr = fmt.Errorf("probe-fixture %s", credential)
	d.CodexProbe = func(context.Context, proc.Target) (string, error) {
		return "", fmt.Errorf("private-error: %w", &proc.ExitError{Code: 127, Stderr: "private-output"})
	}

	checks := byName(t, Run(t.Context(), d))
	for _, name := range []string{"claude_code", "codex"} {
		assert.False(t, checks[name].OK)
		assert.Contains(t, checks[name].Fix, "cavu image build")
		assert.NotContains(t, checks[name].Detail, credential)
		assert.NotContains(t, checks[name].Detail, "private-")
	}

	assert.Contains(t, checks["claude_code"].Detail, "probe-fixture")
	assert.Contains(t, checks["codex"].Detail, "127")

	claude.probeErr = context.DeadlineExceeded
	timeout := byName(t, Run(t.Context(), d))["claude_code"]
	assert.False(t, timeout.OK)
	assert.NotEmpty(t, timeout.Fix)
	assert.NotEqual(t, checks["claude_code"].Fix, timeout.Fix)
}

func TestDoctorUsesSelectedHarness(t *testing.T) {
	d, h, codex := greenCodex(t)

	var admitted []int

	d.Authorize = func(_ context.Context, n int) proxy.Authorization {
		admitted = append(admitted, n)

		return proxy.Authorization{Token: "test-access"}
	}

	checks := byName(t, Run(t.Context(), d))
	assert.True(t, checks["settings"].OK)
	assert.True(t, checks["endpoint"].OK && !checks["endpoint"].Warning, "%+v", checks["endpoint"])
	assert.Empty(t, d.Drivers.ClaudeCode.(*fakeDriver).specs)
	require.Len(t, h.ups, 3)
	assert.Nil(t, h.ups[0].Inference)
	assert.Equal(t, 2, h.downs)
	assert.Equal(t, []int{1, 2, 3}, admitted)
	require.Len(t, codex.specs, 2)

	for i, spec := range codex.specs {
		up := h.ups[i+1]
		require.True(t, up.Guarded)
		require.Nil(t, up.Model)
		require.NotNil(t, up.Inference)
		assert.Equal(t, sandbox.PhaseReadOnly, h.phases[i+1])
		assert.Equal(t, 2-i, up.Inference.Limit)
		assert.Equal(t, d.Settings["model_work"], up.Inference.Model)
		assert.Equal(t, driver.Auth{Mode: "subscription", Connection: d.Connection, Token: up.Inference.StandIn, BaseURL: sandbox.BridgeURL}, spec.Auth)
		assert.NotEqual(t, "test-access", spec.Auth.Token)
		assert.Equal(t, proxy.Revoked, up.Authorize(t.Context(), 1).Failure)
		assert.True(t, spec.ReadOnly)
		assert.Empty(t, spec.BaseCommit)
		assert.Empty(t, spec.Instructions)
		assert.NotEmpty(t, spec.MessageID)
	}

	first, resume := codex.specs[0], codex.specs[1]
	assert.NotEqual(t, first.Auth.Token, resume.Auth.Token)
	assert.NotEqual(t, first.MessageID, resume.MessageID)
	assert.NotEmpty(t, first.SessionID)
	assert.Empty(t, first.ThreadID)
	assert.Empty(t, resume.SessionID)
	assert.Equal(t, first.SessionID, resume.Resume)
	assert.Equal(t, "test-thread", resume.ThreadID)
	assert.Equal(t, h.ups[1].Inference.Deadline, h.ups[2].Inference.Deadline)
}

func TestDoctorUnavailableCodexSkipsEndpoint(t *testing.T) {
	d, h, claude := green(t, "subscription")
	d.Settings["harness"] = engine.HarnessCodex
	d.Credential = ""

	checks := byName(t, Run(t.Context(), d))
	assert.True(t, checks["codex"].OK)
	assert.False(t, checks["settings"].OK)
	assert.True(t, checks["endpoint"].Skipped)
	assert.Empty(t, claude.specs)
	assert.Empty(t, h.ups)
}

func TestDoctorUnselectedProbeDoesNotGateEndpoint(t *testing.T) {
	d, _, _ := greenCodex(t)
	d.Drivers.ClaudeCode = nil

	checks := byName(t, Run(t.Context(), d))
	assert.False(t, checks["claude_code"].OK)
	assert.True(t, checks["endpoint"].OK)
}

func TestDoctorEndpointAuthFailure(t *testing.T) {
	d, _, drv := green(t, "key")
	drv.results[0] = driver.Result{
		Reason: driver.ReasonAuth, IsError: true,
		Detail: "API error 401 authentication_error: the key " + credential + " and " + forgeToken + " are refused",
	}

	checks := Run(t.Context(), d)
	m := byName(t, checks)
	assert.False(t, m["endpoint"].OK)
	assert.Contains(t, m["endpoint"].Detail, "401")
	assert.Len(t, drv.specs, 1, "no second turn after a failed first")
	assert.Equal(t, 1, ExitCode(checks))

	for _, c := range checks {
		for _, field := range []string{c.Name, c.Detail, c.Fix} {
			assert.NotContains(t, field, credential)
			assert.NotContains(t, field, forgeToken)
		}
	}
}

// echoDriver fails each session with a detail that repeats the token it holds.
type echoDriver struct{ *fakeDriver }

func (echoDriver) Run(_ context.Context, _ proc.Target, s driver.Spec, _ func(driver.Event)) (driver.Result, error) {
	return driver.Result{Reason: driver.ReasonAuth, IsError: true, Detail: s.Auth.Token}, nil
}

// In key mode the session holds the doctor's stand-in, which only the
// doctor's mask knows.
func TestDoctorMasksTheStandIn(t *testing.T) {
	d, h, drv := green(t, "key")
	d.Drivers.ClaudeCode = echoDriver{drv}

	checks := Run(t.Context(), d)
	require.False(t, byName(t, checks)["endpoint"].OK)

	require.Len(t, h.ups, 1)
	standIn := h.ups[0].Model.StandIn
	require.NotEmpty(t, standIn)

	for _, c := range checks {
		assert.NotContains(t, c.Detail, standIn)
		assert.NotContains(t, c.Fix, standIn)
	}
}

func TestDoctorEndpointWarnsWithoutCacheReads(t *testing.T) {
	d, _, drv := green(t, "key")
	drv.results[1].Usage = []driver.Usage{{Model: "model-a", Input: 900}}

	checks := Run(t.Context(), d)
	endpoint := byName(t, checks)["endpoint"]
	assert.True(t, endpoint.OK)
	assert.True(t, endpoint.Warning)
	assert.Equal(t, 0, ExitCode(checks))
}

// A loopback endpoint gets its own fix: the sidecar cannot reach this
// machine's loopback.
func TestDoctorLoopbackEndpointFix(t *testing.T) {
	fix := func(url string) string {
		d, _, drv := green(t, "key")
		d.Settings["endpoint_url"] = url
		drv.results[0] = driver.Result{Reason: driver.ReasonEndpoint, IsError: true, Detail: "connection refused"}

		return byName(t, Run(t.Context(), d))["endpoint"].Fix
	}

	other := fix("https://gateway.example")
	for _, url := range []string{"http://localhost:8080", "http://127.0.0.1:4000/v1", "http://[::1]:9000"} {
		assert.NotEqual(t, other, fix(url), url)
	}

	assert.Equal(t, other, fix("http://host.docker.internal:8080"))
}

func TestDoctorExitCode(t *testing.T) {
	for name, tc := range map[string]struct {
		checks []Check
		want   int
	}{
		"all pass":          {[]Check{{Name: "a", OK: true}, {Name: "b", OK: true}}, 0},
		"a warning passes":  {[]Check{{Name: "a", OK: true, Warning: true}}, 0},
		"a skip fails none": {[]Check{{Name: "a", OK: true}, {Name: "forge", Skipped: true}}, 0},
		"a failure":         {[]Check{{Name: "a", OK: true}, {Name: "b"}, {Name: "c", Skipped: true}}, 1},
		"no checks":         {nil, 0},
	} {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, ExitCode(tc.checks))
		})
	}
}

// onForge puts d's project, with publish on, on a fake GitHub that d's client
// reaches on the real clock, since the fake's tokens expire by it. It returns
// the fake and its API address.
func onForge(t *testing.T, d *Deps) (*forgefake.Fake, string) {
	t.Helper()

	fake := forgefake.New(t, t.TempDir())
	srv := httptest.NewTLSServer(fake)
	t.Cleanup(srv.Close)

	client, err := forge.New(forge.Options{Transport: srv.Client().Transport, Version: version})
	require.NoError(t, err)

	d.Forge = client
	d.Projects[0].RepoURL, d.Projects[0].Publish = srv.URL+"/o/n", true

	return fake, srv.URL + "/api/v3"
}

// withApp makes every project's forge credential a GitHub App's.
func withApp(d *Deps) {
	for i := range d.Projects {
		d.Projects[i].Access = engine.ForgeAccess{AppID: 42, AppKey: forgefake.AppKey()}
	}
}

func paths(fake *forgefake.Fake) []string {
	var out []string
	for _, r := range fake.Requests() {
		out = append(out, r.Path)
	}

	return out
}

func TestDoctorForgeReadsTheRepository(t *testing.T) {
	t.Run("an App's token, publish on", func(t *testing.T) {
		d, h, _ := green(t, "key")
		fake, _ := onForge(t, &d)
		withApp(&d)

		forgeCheck := byName(t, Run(t.Context(), d))["forge"]
		assert.True(t, forgeCheck.OK && !forgeCheck.Skipped, "%+v", forgeCheck)

		minted := fake.Tokens()
		require.Len(t, minted, 1, "the clone's token serves the read too")
		require.Len(t, h.clones, 1)
		assert.Equal(t, minted[0].Value, h.clones[0].Token)
		assert.Contains(t, paths(fake), "/api/v3/repos/o/n")
	})

	t.Run("a personal access token, publish off", func(t *testing.T) {
		d, h, _ := green(t, "key")
		fake, _ := onForge(t, &d)
		d.Projects[0].Publish = false

		assert.True(t, byName(t, Run(t.Context(), d))["forge"].OK)
		require.Len(t, h.clones, 1)
		assert.Equal(t, forgeToken, h.clones[0].Token)
		assert.Empty(t, fake.Requests(), "no request reaches the forge")
	})

	for _, tc := range []struct {
		name       string
		credential func(*Deps)
		clones     int
	}{
		{"the repository read", func(*Deps) {}, 1},
		{"the App's mint", withApp, 0},
	} {
		t.Run("a failure of "+tc.name+" names the API address", func(t *testing.T) {
			d, h, _ := green(t, "key")
			fake, api := onForge(t, &d)
			tc.credential(&d)
			fake.Fail(1)

			checks := Run(t.Context(), d)
			forgeCheck := byName(t, checks)["forge"]
			assert.False(t, forgeCheck.OK)
			assert.Contains(t, forgeCheck.Detail, api)
			assert.Len(t, h.clones, tc.clones)
			assert.Equal(t, 1, ExitCode(checks))
		})
	}

	t.Run("skipped without a project or a credential", func(t *testing.T) {
		for name, edit := range map[string]func(*Deps){
			"no credential": func(d *Deps) { d.Projects[0].Access = engine.ForgeAccess{} },
			"no project":    func(d *Deps) { d.Projects = nil },
		} {
			d, h, _ := green(t, "key")
			edit(&d)

			assert.True(t, byName(t, Run(t.Context(), d))["forge"].Skipped, name)
			assert.Empty(t, h.clones, name)
		}
	})
}

// With publish on, the forge check reads the checks of the commit its clone
// took the way the watch does: a credential GitHub refuses the Checks API
// reads them as Actions jobs and passes, with a detail on its line.
func TestForgeCheckReadsTheChecksOfTheBaseHead(t *testing.T) {
	for _, tc := range []struct {
		name   string
		deny   []string
		detail bool
	}{
		{"by the Checks API", nil, false},
		{"as Actions jobs", []string{"checks"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _, _ := green(t, "key")
			fake, _ := onForge(t, &d)
			fake.Deny(forgeToken, tc.deny...)

			checks := Run(t.Context(), d)
			forgeCheck := byName(t, checks)["forge"]
			assert.True(t, forgeCheck.OK && !forgeCheck.Warning, "%+v", forgeCheck)
			assert.Equal(t, tc.detail, forgeCheck.Detail != d.Projects[0].Name, "%+v", forgeCheck)
			assert.True(t, slices.ContainsFunc(paths(fake), func(p string) bool {
				return strings.HasPrefix(p, "/api/v3/repos/o/n/commits/"+baseCommit+"/check-runs")
			}), "both ways ask the check runs of the cloned commit first: %v", paths(fake))
			assert.Equal(t, 0, ExitCode(checks))
		})
	}
}

func TestForgeCheckFailsForACredentialThatCannotReadChecks(t *testing.T) {
	// The first token the fake mints.
	const appToken = "ghs_fake1"

	fixes := map[string]string{}

	for _, tc := range []struct {
		name       string
		credential func(*Deps)
		denied     string
		fix        []string
	}{
		{"a token", func(*Deps) {}, forgeToken, []string{"Actions", "Commit statuses", "publish"}},
		{"an App", withApp, appToken, []string{"Checks", "Actions", "Commit statuses", "publish"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d, _, _ := green(t, "key")
			fake, _ := onForge(t, &d)
			tc.credential(&d)

			fake.Deny(tc.denied, "checks", "actions")

			checks := Run(t.Context(), d)
			forgeCheck := byName(t, checks)["forge"]
			assert.False(t, forgeCheck.OK)
			assert.Equal(t, 1, ExitCode(checks))

			for _, permission := range []string{"Actions", "Commit statuses"} {
				assert.Contains(t, forgeCheck.Detail, permission)
			}

			for _, datum := range tc.fix {
				assert.Contains(t, forgeCheck.Fix, datum)
			}

			fixes[tc.name] = forgeCheck.Fix
		})
	}

	assert.NotEqual(t, fixes["a token"], fixes["an App"])
}

// A GitHub App granted less than CAVU asks for fails at its token's mint, so
// that failure names what the App must be granted.
func TestForgeCheckNamesAnAppsPermissionsWhenItsMintFails(t *testing.T) {
	d, h, _ := green(t, "key")
	fake, _ := onForge(t, &d)
	withApp(&d)
	fake.Lack("checks")

	checks := Run(t.Context(), d)
	forgeCheck := byName(t, checks)["forge"]
	assert.False(t, forgeCheck.OK)
	assert.Empty(t, h.clones)
	assert.Equal(t, 1, ExitCode(checks))

	for _, permission := range []string{"Contents", "Pull requests", "Checks", "Commit statuses", "Actions", "Metadata"} {
		assert.Contains(t, forgeCheck.Fix, permission)
	}
}

// The forge check's token, an App's minted one too, and the App's key are
// masked wherever a check's text holds them.
func TestDoctorMasksTheForgeCredential(t *testing.T) {
	d, h, _ := green(t, "key")
	fake, _ := onForge(t, &d)
	withApp(&d)

	h.cloneErr = func(r sidecar.CloneRequest) error {
		return fmt.Errorf("fatal: https://x-access-token:%s@forge.example/o/n refused; key %s", r.Token, d.Projects[0].Access.AppKey)
	}

	checks := Run(t.Context(), d)
	require.False(t, byName(t, checks)["forge"].OK)

	minted := fake.Tokens()
	require.Len(t, minted, 1)

	for _, c := range checks {
		for _, secret := range []string{minted[0].Value, d.Projects[0].Access.AppKey} {
			assert.NotContains(t, c.Detail, secret)
			assert.NotContains(t, c.Fix, secret)
		}
	}
}

// forgeLines are the forge checks, one for each project.
func forgeLines(checks []Check) []Check {
	return slices.DeleteFunc(slices.Clone(checks), func(c Check) bool { return c.Name != "forge" })
}

// withSecondProject adds the project api after web.
func withSecondProject(d *Deps) {
	d.Projects = append(d.Projects, Project{
		ID: 5, Name: "api", RepoURL: "https://forge.example/team/api.git", BaseBranch: "dev",
		Access: engine.ForgeAccess{Token: forgeToken},
	})
}

func TestDoctorChecksTheForgeOfEveryProject(t *testing.T) {
	t.Run("a line for each, naming it", func(t *testing.T) {
		d, h, _ := green(t, "key")
		withSecondProject(&d)

		lines := forgeLines(Run(t.Context(), d))
		require.Len(t, lines, 2)

		for i, p := range d.Projects {
			assert.True(t, lines[i].OK && !lines[i].Skipped, "%+v", lines[i])
			assert.Contains(t, lines[i].Detail, p.Name)
		}

		require.Len(t, h.clones, 2)
		assert.Equal(t, "https://forge.example/team/repo.git", h.clones[0].URL)
		assert.Equal(t, "https://forge.example/team/api.git", h.clones[1].URL)
		assert.Equal(t, "dev", h.clones[1].BaseBranch)
	})

	t.Run("one failing fails the doctor and the other is still checked", func(t *testing.T) {
		d, h, _ := green(t, "key")
		withSecondProject(&d)

		h.cloneErr = func(r sidecar.CloneRequest) error {
			if strings.HasSuffix(r.URL, "/repo.git") {
				return errors.New("repository not found")
			}

			return nil
		}

		checks := Run(t.Context(), d)
		lines := forgeLines(checks)
		require.Len(t, lines, 2)
		assert.False(t, lines[0].OK || lines[0].Skipped, "%+v", lines[0])
		assert.Contains(t, lines[0].Detail, "web")
		assert.Contains(t, lines[0].Detail, "repository not found")
		assert.True(t, lines[1].OK && !lines[1].Skipped, "%+v", lines[1])
		assert.Equal(t, 1, ExitCode(checks))
	})

	t.Run("a failed prerequisite is one skipped line", func(t *testing.T) {
		d, h, _ := green(t, "key")
		withSecondProject(&d)

		h.found = false

		lines := forgeLines(Run(t.Context(), d))
		require.Len(t, lines, 1)
		assert.True(t, lines[0].Skipped)
		assert.Empty(t, h.clones)
	})
}

// An App mints a token for each project's repository, and every one is masked.
func TestDoctorMasksEveryProjectsMintedToken(t *testing.T) {
	d, h, _ := green(t, "key")
	fake, _ := onForge(t, &d)
	withApp(&d)

	second := d.Projects[0]
	second.ID, second.Name = 5, "api"
	second.RepoURL = strings.TrimSuffix(second.RepoURL, "/o/n") + "/o/m"
	d.Projects = append(d.Projects, second)

	h.cloneErr = func(r sidecar.CloneRequest) error {
		return fmt.Errorf("fatal: https://x-access-token:%s@forge.example/o/n refused", r.Token)
	}

	checks := Run(t.Context(), d)

	minted := fake.Tokens()
	require.Len(t, minted, 2, "each repository gets a token of its own")
	assert.Len(t, forgeLines(checks), 2)

	for _, c := range checks {
		for _, tok := range minted {
			assert.NotContains(t, c.Detail, tok.Value)
			assert.NotContains(t, c.Fix, tok.Value)
		}
	}
}

func TestDoctorChecksEachProjectWithItsOwn(t *testing.T) {
	t.Run("each is cloned with its own token", func(t *testing.T) {
		d, h, _ := green(t, "key")
		withSecondProject(&d)
		d.Projects[1].Credential, d.Projects[1].Access = "acme", engine.ForgeAccess{Token: "acme-token"}

		lines := forgeLines(Run(t.Context(), d))
		require.Len(t, lines, 2)
		require.Len(t, h.clones, 2)
		assert.Equal(t, forgeToken, h.clones[0].Token)
		assert.Equal(t, "acme-token", h.clones[1].Token)
	})

	t.Run("a project whose access failed fails its own line", func(t *testing.T) {
		d, h, _ := green(t, "key")
		withSecondProject(&d)
		d.Projects[0].AccessErr = errors.New("credential gone")

		checks := Run(t.Context(), d)
		lines := forgeLines(checks)
		require.Len(t, lines, 2)
		assert.False(t, lines[0].OK || lines[0].Skipped, "%+v", lines[0])
		assert.Contains(t, lines[0].Detail, "credential gone")
		assert.NotEmpty(t, lines[0].Fix)
		assert.True(t, lines[1].OK && !lines[1].Skipped, "%+v", lines[1])
		assert.Len(t, h.clones, 1)
		assert.Equal(t, 1, ExitCode(checks))
	})

	t.Run("a project with no credential is skipped and the others are checked", func(t *testing.T) {
		d, h, _ := green(t, "key")
		withSecondProject(&d)
		d.Projects[0].Access = engine.ForgeAccess{}

		checks := Run(t.Context(), d)
		lines := forgeLines(checks)
		require.Len(t, lines, 2)
		assert.True(t, lines[0].Skipped)
		assert.Contains(t, lines[0].Detail, "web")
		assert.True(t, lines[1].OK && !lines[1].Skipped, "%+v", lines[1])
		assert.Len(t, h.clones, 1)
		assert.Equal(t, 0, ExitCode(checks))
	})
}

func TestForgeFixNamesTheProjectsCredential(t *testing.T) {
	for _, tc := range []struct {
		name       string
		credential string
		want, not  string
	}{
		{"the default", "", "forge_token", "acme"},
		{"a named credential", "acme", "acme", "forge_token"},
	} {
		t.Run(tc.name+" on a clone failure", func(t *testing.T) {
			d, h, _ := green(t, "key")
			d.Projects[0].Credential = tc.credential
			h.cloneErr = func(sidecar.CloneRequest) error { return errors.New("refused") }

			fix := forgeLines(Run(t.Context(), d))[0].Fix
			assert.Contains(t, fix, tc.want)
			assert.NotContains(t, fix, tc.not)
		})

		t.Run(tc.name+" when the checks cannot be read", func(t *testing.T) {
			d, _, _ := green(t, "key")
			fake, _ := onForge(t, &d)
			d.Projects[0].Credential = tc.credential

			fake.Deny(forgeToken, "checks", "actions")

			fix := forgeLines(Run(t.Context(), d))[0].Fix
			assert.Contains(t, fix, tc.want)
			assert.NotContains(t, fix, tc.not)
		})
	}
}

func TestDoctorMasksANamedCredentialsToken(t *testing.T) {
	d, h, _ := green(t, "key")
	d.Projects[0].Credential, d.Projects[0].Access = "acme", engine.ForgeAccess{Token: "acme-secret-token"}
	h.cloneErr = func(r sidecar.CloneRequest) error { return fmt.Errorf("refused with %s", r.Token) }

	for _, c := range Run(t.Context(), d) {
		assert.NotContains(t, c.Detail, "acme-secret-token")
		assert.NotContains(t, c.Fix, "acme-secret-token")
	}
}
