package runner

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"log/slog"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/env"
	"github.com/mhersson/cavu/internal/forge"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/mhersson/cavu/internal/sidecar"
	"github.com/mhersson/cavu/internal/testkit/forgefake"
	"github.com/mhersson/cavu/internal/verify"
)

// reshimName is how the fake names the step that makes the tools' shims.
var reshimName = stepName([]string{"sh", "-c", reshimScript})

// treeName is how the fake names the working tree check.
var treeName = stepName([]string{"sh", "-c", treeScript})

var treeCheck = "run/" + treeName

// goSeed is how the fake records the step that seeds a Go project's home.
var goSeed = "run/" + stepName(homeArgv(seedScript, env.AgentSeeds([]string{"go"}, home)))

var fullOrder = []string{
	"destroy", "volumes", "clone", "up/setup", "read", "up/setup", "copy",
	"run/mise install", "run/make setup", "run/" + reshimName, "down", "up/agent", goSeed, treeCheck, "run/make test", treeCheck,
}

// without is fullOrder without the given calls.
func without(calls ...string) []string {
	return slices.DeleteFunc(slices.Clone(fullOrder), func(s string) bool { return slices.Contains(calls, s) })
}

func TestPrepareOrder(t *testing.T) {
	f := newFake()
	c := testConfig()
	c.Repo.BaseCommit = baseCommit

	res, err := f.runner().Prepare(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, fullOrder, f.calls())
	assert.Equal(t, []sidecar.CloneRequest{{
		URL: c.Repo.URL, Token: plantedForge, BaseBranch: "main", Commit: baseCommit, Branch: "cavu/fix-login",
		Name: "CAVU", Email: "cavu@example.com",
	}}, f.clones, "a redone run clones the recorded base, not the branch's tip")
	assert.Equal(t, engine.PrepareResult{
		BaseCommit: baseCommit, Tools: []string{"go@1.25.0"}, Ecosystems: []string{"go"}, Baseline: engine.ResultPassed,
	}, res)

	assert.Equal(t, env.MiseConfig([]env.Tool{{Name: "go", Version: "1.25.0"}}), f.copied[env.MiseConfigFile])
	assert.Equal(t, 20*time.Minute, f.run(t, "mise install").timeout)
	assert.Equal(t, 30*time.Minute, f.run(t, "make setup").timeout)
	assert.Equal(t, 2*time.Minute, f.run(t, "make test").timeout)
	assert.Equal(t, verify.Argv("make test"), f.run(t, "make test").cmd.Argv)
	assert.Equal(t, []string{baseCommit}, f.reads, "the files are read once, at the base commit")
}

// After the setup command, mise makes the shims for what it added to a tool,
// such as a console script pip installed, so every phase finds its commands.
func TestPrepareReshimsAfterTheSetupCommand(t *testing.T) {
	f := newFake()

	_, err := f.runner().Prepare(t.Context(), testConfig())
	require.NoError(t, err)

	run := f.run(t, reshimName)
	assert.Equal(t, sandbox.PhaseSetup, run.phase)
	assert.True(t, strings.HasPrefix(run.cmd.Argv[2], proc.SandboxOnly("")), "the script runs only in a sandbox")
}

func TestPrepareStartsFromEmptyVolumes(t *testing.T) {
	f := newFake()

	_, err := f.runner().Prepare(t.Context(), testConfig())
	require.NoError(t, err)

	calls := f.calls()
	assert.Equal(t, "destroy", calls[0], "the run's volumes and the task's home go first")
	assert.Equal(t, "volumes", calls[1])
	assert.Equal(t, []sandbox.Options{{
		Runtime: sandbox.Runtime{Bin: "docker", Kind: "docker"}, Image: "cavu-sandbox:test", InstanceID: "0123456789abcdef",
		RunID: 7, TaskID: 5, ProjectID: 3,
	}}, f.opened)
}

// A run that does not start at a pull request's head, a redone one too, starts
// a fresh session in a fresh home, with the workspace where the clone left it.
func TestPrepareFromTheBaseStillClearsTheHome(t *testing.T) {
	for name, base := range map[string]string{"a first run": "", "a run redone from its base": baseCommit} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			c := testConfig()
			c.Repo.BaseCommit = base

			_, err := f.runner().Prepare(t.Context(), c)
			require.NoError(t, err)
			assert.Equal(t, "destroy", f.calls()[0], "the task's home goes with the run's volumes")

			checkout := func(r runCall) bool { return slices.Contains(r.cmd.Argv, headScript) }
			assert.False(t, slices.ContainsFunc(f.runs, checkout), "the workspace moved to a head")
		})
	}
}

// A fix run keeps the task's home, where its session is, and is set up at the
// base commit as a first run is: the tools come from the base's files and the
// setup runs on them. Only then does the agent phase move the task branch to
// the head, and no baseline runs.
func TestPrepareAtTheHeadKeepsTheHome(t *testing.T) {
	f := newFake()
	c := testConfig()
	c.Repo.BaseCommit, c.Repo.Head = baseCommit, headCommit
	checkout := stepName(scriptArgv(headScript, c.Repo.Branch, headCommit))

	res, err := f.runner().Prepare(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, slices.Concat([]string{"destroy/keep-home"}, fullOrder[1:len(fullOrder)-2], []string{"run/" + checkout}), f.calls(),
		"the home stays, the setup runs before the checkout, and no verify runs")
	require.Len(t, f.clones, 1)
	assert.Equal(t, baseCommit, f.clones[0].Commit)
	assert.Equal(t, []string{baseCommit}, f.reads, "the files are read at the base commit")
	assert.Equal(t, engine.PrepareResult{
		BaseCommit: baseCommit, Tools: []string{"go@1.25.0"}, Ecosystems: []string{"go"}, Baseline: "skipped",
	}, res)

	run := f.run(t, checkout)
	assert.Equal(t, sandbox.PhaseAgent, run.phase)
	assert.Equal(t, workspace, run.cmd.Dir)
	assert.True(t, strings.HasPrefix(run.cmd.Argv[2], proc.SandboxOnly("")), "the script runs only in a sandbox")
	assert.Equal(t, []string{"cavu/fix-login", headCommit}, run.cmd.Argv[4:])

	require.Contains(t, f.run(t, "make setup").cmd.Env, "CAVU_BASE_COMMIT="+baseCommit)

	for _, run := range f.runs {
		for _, e := range run.cmd.Env {
			if v, ok := strings.CutPrefix(e, "CAVU_BASE_COMMIT="); ok {
				assert.Equal(t, baseCommit, v, run.name)
			}
		}
	}
}

// assertOnlyTheCheckoutNames wants checkout, run in the agent phase, to be the
// one command, clone or read of the prepare that names commit: the clone, the
// toolchain's detection, the setup with the project's secrets and every
// environment have the base commit alone.
func assertOnlyTheCheckoutNames(t *testing.T, f *fakeSandbox, checkout, commit string) {
	t.Helper()

	require.Len(t, f.clones, 1)
	assert.Equal(t, baseCommit, f.clones[0].Commit)
	assert.Equal(t, []string{baseCommit}, f.reads, "the files are read at the base commit")

	for _, run := range f.runs {
		named := slices.ContainsFunc(slices.Concat(run.cmd.Argv, run.cmd.Env), func(s string) bool { return strings.Contains(s, commit) })
		assert.Equal(t, run.name == checkout, named, run.name)

		if run.name == checkout {
			assert.Equal(t, sandbox.PhaseAgent, run.phase)
		}

		for _, e := range run.cmd.Env {
			if v, ok := strings.CutPrefix(e, "CAVU_BASE_COMMIT="); ok {
				assert.Equal(t, baseCommit, v, run.name)
			}
		}
	}
}

// A run at a start commit an earlier task left is a first run in a fresh home,
// set up on the base commit's tree: the clone, the toolchain's detection and
// the setup with the project's secrets see the base alone. Only then does the
// agent phase move the task branch to the start commit.
func TestPrepareSetsUpAtBaseThenMovesToStart(t *testing.T) {
	f := newFake()
	c := testConfig()
	c.Repo.BaseCommit, c.Repo.Start = baseCommit, startCommit
	checkout := stepName(scriptArgv(headScript, c.Repo.Branch, startCommit))

	res, err := f.runner().Prepare(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, slices.Concat(fullOrder[:len(fullOrder)-2], []string{"run/" + checkout}), f.calls(),
		"the home goes, the setup runs before the checkout, and the checkout is the last step")
	assert.Equal(t, engine.PrepareResult{
		BaseCommit: baseCommit, Tools: []string{"go@1.25.0"}, Ecosystems: []string{"go"}, Baseline: "skipped",
	}, res)
	assert.Equal(t, []string{"cavu/fix-login", startCommit}, f.run(t, checkout).cmd.Argv[4:])
	assertOnlyTheCheckoutNames(t, f, checkout, startCommit)
}

// The start commit passed verify as the task before it: a prepare there runs
// no baseline, whatever the project's stored one says, so the project's
// baseline stays on a commit of its base branch.
func TestPrepareSkipsTheBaselineAtAStart(t *testing.T) {
	for name, stored := range map[string]string{"no stored baseline": "", "one on the base commit": baseCommit} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			c := testConfig()
			c.Repo.Start = startCommit
			c.Verify.BaselineCommit, c.Verify.BaselinePassed = stored, stored != ""

			res, err := f.runner().Prepare(t.Context(), c)
			require.NoError(t, err)
			assert.Empty(t, res.FailedStep)
			assert.Equal(t, "skipped", res.Baseline)
			assert.NotContains(t, f.calls(), "run/make test", "the verify command ran")
		})
	}
}

// A fix run of a task that started at a start commit is a fix run: the head
// decides the checkout and the home stays. The start commit names no command.
func TestPrepareWithStartAndHead(t *testing.T) {
	f := newFake()
	c := testConfig()
	c.Repo.BaseCommit, c.Repo.Start, c.Repo.Head = baseCommit, startCommit, headCommit
	checkout := stepName(scriptArgv(headScript, c.Repo.Branch, headCommit))

	res, err := f.runner().Prepare(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, slices.Concat([]string{"destroy/keep-home"}, fullOrder[1:len(fullOrder)-2], []string{"run/" + checkout}), f.calls())
	assert.Equal(t, "skipped", res.Baseline)
	assertOnlyTheCheckoutNames(t, f, "", startCommit)
}

// A head git cannot check out fails the prepare's clone step with git's
// output, as a clone that fails does.
func TestPrepareAtAHeadGitCannotCheckOut(t *testing.T) {
	f := newFake()
	c := testConfig()
	c.Repo.BaseCommit, c.Repo.Head = baseCommit, headCommit
	f.results[stepName(scriptArgv(headScript, c.Repo.Branch, headCommit))] = sandbox.Result{ExitCode: 128, Output: "fatal: reference is not a tree\n"}

	res, err := f.runner().Prepare(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, "clone", res.FailedStep)
	assert.Equal(t, "fatal: reference is not a tree\n", res.Output)
}

func TestPrepareAllowlists(t *testing.T) {
	tests := []struct {
		mode  string
		agent []string
		model bool
	}{
		{mode: "key", agent: []string{"proxy.golang.org", "registry.example", "sum.golang.org"}, model: true},
		{mode: "subscription", agent: []string{"model.example", "proxy.golang.org", "registry.example", "sum.golang.org"}},
	}

	for _, tt := range tests {
		t.Run(tt.mode, func(t *testing.T) {
			f := newFake()
			c := testConfig()
			c.Endpoint.Mode = tt.mode

			_, err := f.runner().Prepare(t.Context(), c)
			require.NoError(t, err)

			setup := f.requests(sandbox.PhaseSetup)
			require.Len(t, setup, 2)
			assert.Empty(t, setup[0].AllowHosts, "nothing is reachable while the files are read")
			assert.Equal(t, sorted(append(env.SetupHosts([]string{"go"}), "registry.example")), setup[1].AllowHosts)

			for _, req := range setup {
				assert.Nil(t, req.Model, "the setup phase has no model route")
			}

			agent := f.requests(sandbox.PhaseAgent)
			require.Len(t, agent, 1)
			assert.Equal(t, tt.agent, agent[0].AllowHosts)

			if !tt.model {
				assert.Nil(t, agent[0].Model)

				return
			}

			require.NotNil(t, agent[0].Model)
			assert.Len(t, agent[0].Model.StandIn, 64)
			assert.Equal(t, proxy.ModelRoute{
				BaseURL: c.Endpoint.URL, Credential: plantedEndpoint, AuthHeader: "bearer", StandIn: agent[0].Model.StandIn,
			}, *agent[0].Model)
		})
	}
}

// Every phase reaches its egress through the bridge: every command but the
// read gets the proxy variables, and the agent phase gets the agent's
// environment.
func TestPrepareEnvironments(t *testing.T) {
	f := newFake()

	_, err := f.runner().Prepare(t.Context(), testConfig())
	require.NoError(t, err)

	proxyVars := []string{
		"HTTP_PROXY=http://127.0.0.1:3128", "HTTPS_PROXY=http://127.0.0.1:3128",
		"http_proxy=http://127.0.0.1:3128", "https_proxy=http://127.0.0.1:3128",
		"NO_PROXY=localhost,127.0.0.1,::1", "no_proxy=localhost,127.0.0.1,::1",
	}

	for _, name := range []string{"mise install", "make setup", reshimName} {
		cmd := f.run(t, name).cmd
		assert.Subset(t, cmd.Env, env.SetupEnv([]string{"go"}), name)
		assert.Subset(t, cmd.Env, proxyVars, name)
	}

	// The config of a first prepare has no base commit: the clone's is named.
	base := "CAVU_BASE_COMMIT=" + baseCommit
	assert.Contains(t, f.run(t, "make setup").cmd.Env, base)

	verifyEnv := f.run(t, "make test").cmd.Env
	assert.ElementsMatch(t, append(env.AgentEnv([]string{"go"}, "/home/agent"), append(proxyVars, base, "APP_ENV=test")...), verifyEnv)
	assert.Equal(t, "/workspace", f.run(t, "make test").cmd.Dir)
	assert.Equal(t, "/workspace", f.run(t, "make setup").cmd.Dir)
}

func TestSetupSecretsOnlyInSetupPhase(t *testing.T) {
	f := newFake()

	_, err := f.runner().Prepare(t.Context(), testConfig())
	require.NoError(t, err)

	setup := f.run(t, "make setup").cmd.Env
	assert.Contains(t, setup, "NPM_TOKEN="+plantedSetup)
	assert.Contains(t, setup, "APP_ENV=test")

	planted := []string{plantedSetup, plantedEndpoint, plantedForge, plantedAppKey}

	for _, name := range []string{"mise install", reshimName} {
		mise := fmt.Sprint(f.run(t, name).cmd)
		assert.NotContains(t, mise, "APP_ENV", name)

		for _, secret := range planted {
			assert.NotContains(t, mise, secret, name)
		}
	}

	for _, r := range f.runsIn(sandbox.PhaseAgent) {
		for _, secret := range planted {
			assert.NotContains(t, fmt.Sprint(r.cmd), secret, r.name)
		}
	}

	// The endpoint credential goes to the proxy's model route and nowhere else.
	for _, req := range f.requests(sandbox.PhaseAgent) {
		require.NotNil(t, req.Model)
		assert.Equal(t, plantedEndpoint, req.Model.Credential)

		model := *req.Model
		model.Credential = ""

		for _, secret := range planted {
			assert.NotContains(t, fmt.Sprint(req.AllowHosts, model), secret)
		}
	}
}

func TestPrepareReusesBaseline(t *testing.T) {
	f := newFake()
	c := testConfig()
	c.Verify.BaselinePassed, c.Verify.BaselineCommit = true, baseCommit

	res, err := f.runner().Prepare(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, "reused", res.Baseline)
	assert.Equal(t, fullOrder[:len(fullOrder)-2], f.calls(), "the agent phase comes up and the verify does not run")

	t.Run("not on another commit", func(t *testing.T) {
		f := newFake()
		c.Verify.BaselineCommit = "fedcba9876543210fedcba9876543210fedcba98"

		res, err := f.runner().Prepare(t.Context(), c)
		require.NoError(t, err)
		assert.Equal(t, engine.ResultPassed, res.Baseline)
		assert.Equal(t, fullOrder, f.calls())
	})

	t.Run("not after a failed one", func(t *testing.T) {
		f := newFake()
		c.Verify.BaselinePassed, c.Verify.BaselineCommit = false, baseCommit

		res, err := f.runner().Prepare(t.Context(), c)
		require.NoError(t, err)
		assert.Equal(t, engine.ResultPassed, res.Baseline)
		assert.Equal(t, fullOrder, f.calls())
	})
}

func TestPrepareWaived(t *testing.T) {
	f := newFake()
	c := testConfig()
	c.Verify.Waived, c.Verify.Command = true, ""

	res, err := f.runner().Prepare(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, engine.ResultWaived, res.Baseline)
	assert.Empty(t, res.FailedStep)
	assert.Equal(t, fullOrder[:len(fullOrder)-2], f.calls())
}

func TestPrepareSkipsWhatIsNotThere(t *testing.T) {
	for _, command := range []string{"", " \t"} {
		t.Run(fmt.Sprintf("setup command %q", command), func(t *testing.T) {
			f := newFake()
			c := testConfig()
			c.Setup.Command = command

			_, err := f.runner().Prepare(t.Context(), c)
			require.NoError(t, err)
			// Only the setup step's check goes: the baseline's stays.
			want := without("run/make setup", "run/"+reshimName)
			i := slices.Index(want, treeCheck)

			assert.Equal(t, slices.Delete(want, i, i+1), f.calls(), "nothing was added to a tool")
		})
	}

	t.Run("no tools", func(t *testing.T) {
		f := newFake()
		f.files = map[string]string{"Makefile": "test:\n\ttrue\n"}

		res, err := f.runner().Prepare(t.Context(), testConfig())
		require.NoError(t, err)
		assert.Empty(t, res.Tools)
		assert.Equal(t, without("run/mise install", "run/"+reshimName, goSeed), f.calls(), "no tool has shims, and no Go cache seeds the home")
		assert.Equal(t, env.MiseConfig(nil), f.copied[env.MiseConfigFile], "a stale configuration is replaced")
	})
}

func TestPrepareReportsIgnoredTools(t *testing.T) {
	f := newFake()
	f.files[".tool-versions"] = "ubi:owner/tool 1.0\n"

	res, err := f.runner().Prepare(t.Context(), testConfig())
	require.NoError(t, err)
	assert.Equal(t, []string{".tool-versions: ubi:owner/tool 1.0"}, res.IgnoredTools)
	assert.Equal(t, []string{"go@1.25.0"}, res.Tools)
}

// A package.json below the root adds Node to the root's Go module, in a task's
// setup and in a project's check alike: its tool, setup hosts and environment.
// The result names it by its path. A dependency's adds nothing, many add Node
// once, and the project's override sets Node's version.
func TestPrepareFindsNodePackagesBelowTheRoot(t *testing.T) {
	goAndNode := []string{"go", "node"}

	tests := []struct {
		name                         string
		nested                       []string
		overrides                    map[string]string
		tools, ecosystems, manifests []string
	}{
		{
			name: "one package", nested: []string{"apps/my site/package.json"},
			tools: []string{"go@1.25.0", "node@lts"}, ecosystems: goAndNode, manifests: []string{"apps/my site/package.json"},
		},
		{
			name: "the package's folder renamed", nested: []string{"apps/www/package.json"},
			tools: []string{"go@1.25.0", "node@lts"}, ecosystems: goAndNode, manifests: []string{"apps/www/package.json"},
		},
		{
			name:   "many packages",
			nested: []string{"packages/ui/package.json", "apps/site/package.json", "packages/api/client/package.json"},
			tools:  []string{"go@1.25.0", "node@lts"}, ecosystems: goAndNode,
			manifests: []string{"apps/site/package.json", "packages/ui/package.json", "packages/api/client/package.json"},
		},
		{
			name: "an override", nested: []string{"apps/my site/package.json"}, overrides: map[string]string{"node": "22.11.0"},
			tools: []string{"go@1.25.0", "node@22.11.0"}, ecosystems: goAndNode, manifests: []string{"apps/my site/package.json"},
		},
		{
			name: "a dependency's package alone", nested: []string{"node_modules/left-pad/package.json"},
			tools: []string{"go@1.25.0"}, ecosystems: []string{"go"},
		},
		{name: "no package", tools: []string{"go@1.25.0"}, ecosystems: []string{"go"}},
	}

	for _, tt := range tests {
		for _, check := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, check %t", tt.name, check), func(t *testing.T) {
				f := newFake()
				f.nested = tt.nested
				c := testConfig()
				c.Setup.ToolOverrides = tt.overrides

				var (
					res engine.PrepareResult
					err error
				)

				if check {
					res, _, err = f.runner().CheckEnvironment(t.Context(), c)
				} else {
					res, err = f.runner().Prepare(t.Context(), c)
				}

				require.NoError(t, err)
				require.Empty(t, res.FailedStep, res.Output)
				assert.Equal(t, engine.ResultPassed, res.Baseline)
				assert.Equal(t, tt.tools, res.Tools)
				assert.Equal(t, tt.ecosystems, res.Ecosystems)
				assert.Equal(t, tt.manifests, res.NodeManifests)

				var tools []env.Tool

				for _, tool := range tt.tools {
					name, version, _ := strings.Cut(tool, "@")
					tools = append(tools, env.Tool{Name: name, Version: version})
				}

				assert.Equal(t, env.MiseConfig(tools), f.copied[env.MiseConfigFile])

				setup := f.requests(sandbox.PhaseSetup)
				require.Len(t, setup, 2)
				assert.Equal(t, sorted(append(env.SetupHosts(tt.ecosystems), "registry.example")), setup[1].AllowHosts)
				assert.Subset(t, f.run(t, "make setup").cmd.Env, env.SetupEnv(tt.ecosystems))
				assert.Subset(t, f.run(t, "make test").cmd.Env, env.AgentEnv(tt.ecosystems, home))
			})
		}
	}
}

func TestPrepareTreeCheckIgnoresRuntimeWarning(t *testing.T) {
	f := newFake()
	f.results[treeName] = sandbox.Result{Output: "WARN cgroupv2 manager is set to systemd\n"}

	res, err := f.runner().Prepare(t.Context(), testConfig())
	require.NoError(t, err)
	assert.Empty(t, res.FailedStep)
	assert.Equal(t, engine.ResultPassed, res.Baseline)
}

func TestPrepareBaselineLeavesTreeChanged(t *testing.T) {
	f := newFake()
	f.results[treeName] = sandbox.Result{ExitCode: 1, Output: "?? __pycache__/\n"}
	c := testConfig()
	c.Setup.Command = ""

	res, err := f.runner().Prepare(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, "baseline", res.FailedStep)
	assert.Equal(t, engine.ResultFailed, res.Baseline)
}

func TestPrepareStepFailures(t *testing.T) {
	failed := sandbox.Result{ExitCode: 1, Output: "step output\n"}
	timedOut := sandbox.Result{ExitCode: 137, Output: "step output\n", TimedOut: true}

	tests := []struct {
		name   string
		script func(f *fakeSandbox)
		step   string
		last   string // the last call
	}{
		{name: "clone error", script: func(f *fakeSandbox) { f.cloneErr = errors.New("sandbox: clone: repository not found") }, step: "clone", last: "clone"},
		{name: "a version file that does not parse", script: func(f *fakeSandbox) { f.files["go.mod"] = "go not-a-version\n" }, step: "toolchain", last: "read"},
		{name: "mise install exit 1", script: func(f *fakeSandbox) { f.results["mise install"] = failed }, step: "toolchain", last: "run/mise install"},
		{name: "mise install timeout", script: func(f *fakeSandbox) { f.results["mise install"] = timedOut }, step: "toolchain", last: "run/mise install"},
		{name: "setup exit 1", script: func(f *fakeSandbox) { f.results["make setup"] = failed }, step: "setup", last: "run/make setup"},
		{name: "setup timeout", script: func(f *fakeSandbox) { f.results["make setup"] = timedOut }, step: "setup", last: "run/make setup"},
		{name: "reshim exit 1", script: func(f *fakeSandbox) { f.results[reshimName] = failed }, step: "setup", last: "run/" + reshimName},
		{name: "setup leaves the tree changed", script: func(f *fakeSandbox) {
			f.results[treeName] = sandbox.Result{ExitCode: 1, Output: " M package-lock.json\n"}
		}, step: "setup", last: treeCheck},
		{name: "baseline exit 1", script: func(f *fakeSandbox) { f.results["make test"] = failed }, step: "baseline", last: "run/make test"},
		{name: "baseline timeout", script: func(f *fakeSandbox) { f.results["make test"] = timedOut }, step: "baseline", last: "run/make test"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake()
			tt.script(f)

			res, err := f.runner().Prepare(t.Context(), testConfig())
			require.NoError(t, err)
			assert.Equal(t, tt.step, res.FailedStep)
			assert.NotEmpty(t, res.Output)

			calls := f.calls()
			assert.Equal(t, tt.last, calls[len(calls)-1], "no later step runs")

			if tt.step == "baseline" {
				assert.Equal(t, engine.ResultFailed, res.Baseline)
			}
		})
	}

	t.Run("the output is the step's", func(t *testing.T) {
		f := newFake()
		f.results["make setup"] = failed

		res, err := f.runner().Prepare(t.Context(), testConfig())
		require.NoError(t, err)
		assert.Equal(t, failed.Output, res.Output)
	})

	t.Run("a clone error is its text", func(t *testing.T) {
		f := newFake()
		f.cloneErr = errors.New("sandbox: clone: repository not found")

		res, err := f.runner().Prepare(t.Context(), testConfig())
		require.NoError(t, err)
		assert.Equal(t, f.cloneErr.Error(), res.Output)
	})
}

// A fault of the sandbox, a command that cannot start or a blank verify
// command is an error, never a failed step.
func TestPrepareFaults(t *testing.T) {
	tests := []struct {
		name   string
		script func(f *fakeSandbox, c *engine.RunConfig)
		is     error
	}{
		{name: "a clone killed for memory", script: func(f *fakeSandbox, _ *engine.RunConfig) {
			f.cloneErr = fmt.Errorf("%w: the clone container hit its 2048 MB limit", sandbox.ErrOutOfMemory)
		}, is: sandbox.ErrOutOfMemory},
		{name: "a clone container not isolated", script: func(f *fakeSandbox, _ *engine.RunConfig) {
			f.cloneErr = fmt.Errorf("sandbox: clone: %w", sandbox.ErrNotIsolated)
		}, is: sandbox.ErrNotIsolated},
		{name: "a clone sidecar down", script: func(f *fakeSandbox, _ *engine.RunConfig) {
			f.cloneErr = fmt.Errorf("sandbox: clone: %w", sandbox.ErrSidecarDown)
		}, is: sandbox.ErrSidecarDown},
		{name: "an up that fails", script: func(f *fakeSandbox, _ *engine.RunConfig) { f.upErr = sandbox.ErrNotIsolated }, is: sandbox.ErrNotIsolated},
		{name: "a read that fails", script: func(f *fakeSandbox, _ *engine.RunConfig) { f.readCode = 128 }},
		{name: "mise install that cannot start", script: func(f *fakeSandbox, _ *engine.RunConfig) {
			f.runErrs["mise install"] = errors.New("exec in cavu-setup: no such container")
		}},
		{name: "a setup command that cannot start", script: func(f *fakeSandbox, _ *engine.RunConfig) {
			f.runErrs["make setup"] = errors.New("environment entry at index 3: invalid variable name")
		}},
		{name: "a blank verify command", script: func(_ *fakeSandbox, c *engine.RunConfig) { c.Verify.Command = "  " }},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFake()
			c := testConfig()
			tt.script(f, &c)

			res, err := f.runner().Prepare(t.Context(), c)
			require.Error(t, err)
			assert.Empty(t, res.FailedStep)

			if tt.is != nil {
				require.ErrorIs(t, err, tt.is)
			}
		})
	}

	t.Run("a context that ends during the clone", func(t *testing.T) {
		f := newFake()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		res, err := f.runner().Prepare(ctx, testConfig())
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, res.FailedStep)
	})

	t.Run("a sidecar that ends during a command", func(t *testing.T) {
		f := newFake()

		const down = "sandbox: the sidecar does not answer: it exited: killed"

		f.onRun = func(name string) {
			if name == "make setup" {
				f.fail(down)
			}
		}

		res, err := f.runner().Prepare(t.Context(), testConfig())
		require.Error(t, err)
		require.NotErrorIs(t, err, context.Canceled, "the sidecar's fault replaces the cancelled command's error")
		assert.Empty(t, res.FailedStep)
		assert.Equal(t, "run/make setup", f.calls()[len(f.calls())-1], "the action in flight ends")
	})
}

func TestPrepareOutputIsRedacted(t *testing.T) {
	leak := "token " + plantedSetup + " key " + plantedEndpoint + " forge " + plantedForge + " app " + plantedAppKey

	t.Run("a failed step", func(t *testing.T) {
		f := newFake()
		f.results["make setup"] = sandbox.Result{ExitCode: 1, Output: leak}

		res, err := f.runner().Prepare(t.Context(), testConfig())
		require.NoError(t, err)
		assert.Equal(t, "setup", res.FailedStep)
		assertMasked(t, res.Output)
		assert.Contains(t, res.Output, "[redacted]")
	})

	t.Run("a failed clone", func(t *testing.T) {
		f := newFake()
		f.cloneErr = errors.New(leak)

		res, err := f.runner().Prepare(t.Context(), testConfig())
		require.NoError(t, err)
		assertMasked(t, res.Output)
	})

	t.Run("an error", func(t *testing.T) {
		f := newFake()
		f.runErrs["make setup"] = errors.New(leak)

		_, err := f.runner().Prepare(t.Context(), testConfig())
		require.Error(t, err)
		assertMasked(t, err.Error())
	})

	t.Run("a long output is cut after masking", func(t *testing.T) {
		f := newFake()
		f.results["make test"] = sandbox.Result{ExitCode: 1, Output: strings.Repeat(leak+"\n", 4000)}

		res, err := f.runner().Prepare(t.Context(), testConfig())
		require.NoError(t, err)
		assertMasked(t, res.Output)
		assert.LessOrEqual(t, len(res.Output), 64<<10)
	})
}

func assertMasked(t *testing.T, s string) {
	t.Helper()

	for _, secret := range []string{plantedSetup, plantedEndpoint, plantedForge, plantedAppKey} {
		assert.NotContains(t, s, secret)
	}
}

// fakeForge returns a forge client that reaches a fake GitHub, on the real
// clock since the fake's tokens expire by it, with the fake and a
// repository's address on it.
func fakeForge(t *testing.T) (*forge.Client, *forgefake.Fake, string) {
	t.Helper()

	return fakeForgeOn(t, t.TempDir())
}

// fakeForgeOn is fakeForge whose pull requests' heads are their branches in
// the bare repository at bare.
func fakeForgeOn(t *testing.T, bare string) (*forge.Client, *forgefake.Fake, string) {
	t.Helper()

	fake := forgefake.New(t, bare)
	srv := httptest.NewTLSServer(fake)
	t.Cleanup(srv.Close)

	client, err := forge.New(forge.Options{Transport: srv.Client().Transport, Version: "test"})
	require.NoError(t, err)

	return client, fake, srv.URL + "/o/n"
}

// appRunner returns a runner whose every sandbox is f and whose forge client
// reaches a fake GitHub, with the fake and a repository's address on it.
func (f *fakeSandbox) appRunner(t *testing.T) (*Runner, *forgefake.Fake, string) {
	t.Helper()

	client, fake, url := fakeForge(t)
	r := f.runner()
	r.forge = client

	return r, fake, url
}

// appConfig is testConfig for a GitHub App's repository at url.
func appConfig(url string) engine.RunConfig {
	c := testConfig()
	c.Repo.URL = url
	c.Repo.Access = engine.ForgeAccess{AppID: 42, AppKey: forgefake.AppKey()}

	return c
}

func TestCloneUsesAnAppToken(t *testing.T) {
	f := newFake()
	r, fake, url := f.appRunner(t)
	c := appConfig(url)

	_, err := r.Prepare(t.Context(), c)
	require.NoError(t, err)

	minted := fake.Tokens()
	require.Len(t, minted, 1)
	require.Len(t, f.clones, 1)
	assert.Equal(t, minted[0].Value, f.clones[0].Token)

	// What every container got: the clone's request, the sidecars' proxy
	// requests, the commands and the files copied in.
	var got strings.Builder

	fmt.Fprintf(&got, "%+v\n", f.clones)

	for _, u := range f.ups {
		fmt.Fprintf(&got, "%+v %+v %+v\n", u.req.AllowHosts, u.req.Model, u.req.Budget)
	}

	for _, run := range f.runs {
		fmt.Fprintf(&got, "%+v %s %s\n", run.cmd, run.cmd.Env, run.cmd.Files)
	}

	for p, data := range f.copied {
		fmt.Fprintf(&got, "%s %s\n", p, data)
	}

	assert.NotContains(t, got.String(), c.Repo.Access.AppKey, "the App's key reaches no container")
	assert.Equal(t, 1, strings.Count(got.String(), minted[0].Value), "the token reaches the clone alone")
}

func TestRunnerMasksAMintedToken(t *testing.T) {
	f := newFake()
	f.onClone = func(r sidecar.CloneRequest) error {
		return fmt.Errorf("fatal: could not read from https://x-access-token:%s@forge.example/o/n", r.Token)
	}
	r, _, url := f.appRunner(t)

	res, err := r.Prepare(t.Context(), appConfig(url))
	require.NoError(t, err)
	require.Len(t, f.clones, 1)
	assert.Equal(t, stepClone, res.FailedStep)
	assert.NotContains(t, res.Output, f.clones[0].Token)
	assert.Contains(t, res.Output, "[redacted]")
}

// A personal access token reaches the clone as it is, on a repository address
// no forge client takes, and the forge is never asked: its client is nil.
func TestCloneUsesAPersonalTokenAsItIs(t *testing.T) {
	for _, url := range []string{"https://gitlab.example/group/subgroup/web.git", "https://git.example/web.git"} {
		t.Run(url, func(t *testing.T) {
			f := newFake()
			c := testConfig()
			c.Repo.URL = url

			res, err := f.runner().Prepare(t.Context(), c)
			require.NoError(t, err)
			assert.Empty(t, res.FailedStep)
			require.Len(t, f.clones, 1)
			assert.Equal(t, plantedForge, f.clones[0].Token)
		})
	}
}

// An App's token the forge cannot give fails the clone step with the forge's
// error, as a clone refused for its token does; a context that ended is an error.
func TestCloneWithoutAnAppToken(t *testing.T) {
	t.Run("an address that names no repository on a forge", func(t *testing.T) {
		f := newFake()

		res, err := f.runner().Prepare(t.Context(), appConfig("https://gitlab.example/group/subgroup/web.git"))
		require.NoError(t, err)
		assert.Equal(t, stepClone, res.FailedStep)
		assert.NotEmpty(t, res.Output)
		assert.Empty(t, f.clones)
	})

	t.Run("a mint the forge refuses", func(t *testing.T) {
		f := newFake()
		r, fake, url := f.appRunner(t)
		fake.Fail(1)

		res, err := r.Prepare(t.Context(), appConfig(url))
		require.NoError(t, err)
		assert.Equal(t, stepClone, res.FailedStep)
		assert.NotEmpty(t, res.Output)
		assert.Empty(t, f.clones)
	})

	t.Run("a context that ended", func(t *testing.T) {
		f := newFake()
		r, _, url := f.appRunner(t)
		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		res, err := r.Prepare(ctx, appConfig(url))
		require.ErrorIs(t, err, context.Canceled)
		assert.Empty(t, res.FailedStep)
	})
}

func TestCheckEnvironmentNeverReusesBaseline(t *testing.T) {
	f := newFake()
	c := testConfig()
	c.Verify.BaselinePassed, c.Verify.BaselineCommit = true, baseCommit

	res, suggestion, err := f.runner().CheckEnvironment(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, engine.ResultPassed, res.Baseline)
	assert.Equal(t, "make test", suggestion)

	calls := f.calls()
	assert.Equal(t, "destroy", calls[0], "a check that died must not hand its home to the next")
	assert.Contains(t, calls, "run/make test")
	assert.Equal(t, "destroy", calls[len(calls)-1], "the check removes its volumes")

	for _, o := range f.opened {
		assert.Zero(t, o.RunID)
		assert.Zero(t, o.TaskID)
		assert.Equal(t, c.ProjectID, o.ProjectID)
	}

	t.Run("released after a fault", func(t *testing.T) {
		f := newFake()
		f.upErr = sandbox.ErrNotIsolated

		_, _, err := f.runner().CheckEnvironment(t.Context(), testConfig())
		require.ErrorIs(t, err, sandbox.ErrNotIsolated)
		assert.Equal(t, "destroy", f.calls()[len(f.calls())-1])
	})

	t.Run("released after a failed step", func(t *testing.T) {
		f := newFake()
		f.results["make setup"] = sandbox.Result{ExitCode: 2, Output: "no rule"}

		res, suggestion, err := f.runner().CheckEnvironment(t.Context(), testConfig())
		require.NoError(t, err)
		assert.Equal(t, "setup", res.FailedStep)
		assert.Equal(t, "make test", suggestion, "the files were read before the failure")
		assert.Equal(t, "destroy", f.calls()[len(f.calls())-1])
	})
}

func TestVerifyResultsMatchEngine(t *testing.T) {
	assert.Equal(t, engine.ResultPassed, verify.Passed)
	assert.Equal(t, engine.ResultFailed, verify.Failed)
	assert.Equal(t, engine.ResultTimeout, verify.Timeout)
}

func sorted(s []string) []string {
	s = slices.Clone(s)
	slices.Sort(s)

	return slices.Compact(s)
}

func TestDeniedHostsAreNamedInAFailedStep(t *testing.T) {
	deny := func(f *fakeSandbox, command string) {
		f.onRun = func(name string) {
			if name == command {
				f.send(sidecar.Line{Type: "denied", Host: "registry.example.test"})
				f.send(sidecar.Line{Type: "denied", Host: "registry.example.test"})
				f.send(sidecar.Line{Type: "denied", Host: "cdn.example.test"})
			}
		}
	}

	t.Run("a failed setup step", func(t *testing.T) {
		f := newFake()
		f.results["make setup"] = sandbox.Result{ExitCode: 1, Output: "step output\n"}
		deny(f, "make setup")

		res, err := f.runner().Prepare(t.Context(), testConfig())
		require.NoError(t, err)
		assert.Equal(t, "setup", res.FailedStep)
		assert.Equal(t, 1, strings.Count(res.Output, "registry.example.test"))
		assert.Contains(t, res.Output, "cdn.example.test")
	})

	t.Run("a passing step adds nothing", func(t *testing.T) {
		f := newFake()
		deny(f, "make setup")

		res, err := f.runner().Prepare(t.Context(), testConfig())
		require.NoError(t, err)
		assert.NotContains(t, res.Output, "example.test")
	})

	t.Run("a host denied before the step is not named", func(t *testing.T) {
		f := newFake()
		f.results["make setup"] = sandbox.Result{ExitCode: 1, Output: "step output\n"}
		f.onRun = func(name string) {
			if name == "mise install" {
				f.send(sidecar.Line{Type: "denied", Host: "earlier.example.test"})
			}
		}

		res, err := f.runner().Prepare(t.Context(), testConfig())
		require.NoError(t, err)
		assert.NotContains(t, res.Output, "earlier.example.test")
	})
}

func TestCheckEnvironmentWithoutAVerifyCommandReportsTheWorkspace(t *testing.T) {
	f := newFake()
	c := testConfig()
	c.Verify.Command = " "

	res, suggestion, err := f.runner().CheckEnvironment(t.Context(), c)
	require.NoError(t, err)
	assert.Equal(t, baseCommit, res.BaseCommit)
	assert.Empty(t, res.Baseline)
	assert.Equal(t, "make test", suggestion)

	_, err = f.runner().Prepare(t.Context(), c)
	require.Error(t, err, "a task cannot start without a verify command")
}

// fillName is how the fake names the copy of a Go check's build cache.
var fillName = stepName(scriptArgv(fillScript, "/cache/go/check-build", "/home/agent/.cache/go/build"))

// A check of a Go project whose baseline passed copies its home's build cache
// into the project's cache, after the baseline and before the release removes
// the home.
func TestCheckKeepsItsGoBuildCache(t *testing.T) {
	f := newFake()

	res, _, err := f.runner().CheckEnvironment(t.Context(), testConfig())
	require.NoError(t, err)
	assert.Equal(t, engine.ResultPassed, res.Baseline)

	order := slices.Clone(fullOrder)
	order[slices.Index(order, goSeed)] = "run/" + stepName(scriptArgv(seedScript, "/home/agent/.cache/go/mod", "/cache/go/mod"))
	assert.Equal(t, slices.Concat(order, []string{"filler", "fill/run/" + fillName, "destroy"}), f.calls(), "the check's home seeds no build cache")

	run := f.run(t, fillName)
	assert.Equal(t, phaseFill, run.phase)
	assert.Equal(t, []string{"/cache/go/check-build", "/home/agent/.cache/go/build"}, run.cmd.Argv[4:], "the copy's path, then its source")
	assert.True(t, strings.HasPrefix(run.cmd.Argv[2], proc.SandboxOnly("")), "the script runs only in a sandbox")
	assert.Equal(t, homeTimeout, run.timeout)
}

// A check seeds its home from the cache but for the build cache, so its copy
// holds only what the base commit builds; a task's prepare seeds both.
func TestOnlyATaskSeedsTheBuildCache(t *testing.T) {
	seeds := func(f *fakeSandbox) [][]string {
		var out [][]string

		for _, r := range f.runsIn(sandbox.PhaseAgent) {
			if r.cmd.Argv[2] == seedScript {
				out = append(out, r.cmd.Argv[4:])
			}
		}

		return out
	}

	f := newFake()
	_, _, err := f.runner().CheckEnvironment(t.Context(), testConfig())
	require.NoError(t, err)
	assert.Equal(t, [][]string{{"/home/agent/.cache/go/mod", "/cache/go/mod"}}, seeds(f), "a check")

	f = newFake()
	_, err = f.runner().Prepare(t.Context(), testConfig())
	require.NoError(t, err)
	assert.Equal(t, [][]string{{
		"/home/agent/.cache/go/build", "/cache/go/check-build", "/home/agent/.cache/go/mod", "/cache/go/mod",
	}}, seeds(f), "a task")
}

// The fill writes the project's cache in the project's setup turn, so no setup
// of the project runs meanwhile, and gives the turn back.
func TestCheckFillsInTheSetupTurn(t *testing.T) {
	f := newFake()
	r := f.runner()
	c := testConfig()

	taken := func() bool {
		r.mu.Lock()
		defer r.mu.Unlock()

		return len(r.turns[turnKey{c.ProjectID, setupTurn}]) == 1
	}

	var whileFilling bool

	f.onRun = func(name string) {
		if name == fillName {
			whileFilling = taken()
		}
	}

	_, _, err := r.CheckEnvironment(t.Context(), c)
	require.NoError(t, err)
	assert.True(t, whileFilling, "the fill ran outside the project's setup turn")
	assert.False(t, taken(), "the fill kept the turn")
}

// Only a check whose baseline passed fills, and only for a Go project.
func TestNoFillWithoutAPassedGoCheck(t *testing.T) {
	for name, tt := range map[string]struct {
		check  bool
		script func(*fakeSandbox, *engine.RunConfig)
	}{
		"a task's prepare": {script: func(*fakeSandbox, *engine.RunConfig) {}},
		"a check whose baseline failed": {check: true, script: func(f *fakeSandbox, _ *engine.RunConfig) {
			f.results["make test"] = sandbox.Result{ExitCode: 1, Output: "FAIL\n"}
		}},
		"a check of a project without Go": {check: true, script: func(f *fakeSandbox, _ *engine.RunConfig) {
			f.files = map[string]string{"package.json": "{}"}
		}},
		"a check with verify waived": {check: true, script: func(_ *fakeSandbox, c *engine.RunConfig) {
			c.Verify.Waived, c.Verify.Command = true, ""
		}},
		"a check without a verify command": {check: true, script: func(_ *fakeSandbox, c *engine.RunConfig) {
			c.Verify.Command = " "
		}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			c := testConfig()
			tt.script(f, &c)

			var err error
			if tt.check {
				_, _, err = f.runner().CheckEnvironment(t.Context(), c)
			} else {
				_, err = f.runner().Prepare(t.Context(), c)
			}

			require.NoError(t, err)
			assert.NotContains(t, f.calls(), "filler", "the fill container started")
		})
	}
}

// A fill that fails changes nothing of the check: its result and error are
// those of a check whose fill passed, the release still runs, and one warning
// names the project and the error, masked.
func TestCheckWithAFailedFill(t *testing.T) {
	want, wantSuggestion, err := newFake().runner().CheckEnvironment(t.Context(), testConfig())
	require.NoError(t, err)

	for name, script := range map[string]func(*fakeSandbox){
		"the script exits 1": func(f *fakeSandbox) {
			f.results[fillName] = sandbox.Result{ExitCode: 1, Output: "cp: write error: No space left on device " + plantedForge + "\n"}
		},
		"the script times out": func(f *fakeSandbox) {
			f.results[fillName] = sandbox.Result{ExitCode: 137, Output: plantedForge, TimedOut: true}
		},
		"the container cannot start": func(f *fakeSandbox) {
			f.fillErr = errors.New("sandbox: start the fill container: " + plantedForge)
		},
		"the script cannot run": func(f *fakeSandbox) {
			f.runErrs[fillName] = errors.New("exec in the fill container: " + plantedForge)
		},
	} {
		t.Run(name, func(t *testing.T) {
			logged := captureLog(t)
			f := newFake()
			script(f)

			res, suggestion, err := f.runner().CheckEnvironment(t.Context(), testConfig())
			require.NoError(t, err)
			assert.Equal(t, want, res)
			assert.Equal(t, wantSuggestion, suggestion)
			assert.Equal(t, "destroy", f.calls()[len(f.calls())-1], "the check is released")

			records := logRecords(t, logged)
			require.Len(t, records, 1)
			assert.Equal(t, "WARN", records[0]["level"])
			assert.InDelta(t, 3, records[0]["project"], 0)
			assert.NotEmpty(t, records[0]["err"])
			assert.NotContains(t, fmt.Sprint(records[0]), plantedForge)
		})
	}
}

// captureLog sends the default logger's records to a buffer as JSON until the
// test ends. SetDefault also redirects the log package, so its output and
// flags are restored too.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()

	var buf bytes.Buffer

	prev, out, flags := slog.Default(), log.Writer(), log.Flags()

	slog.SetDefault(slog.New(slog.NewJSONHandler(&buf, nil)))
	t.Cleanup(func() {
		slog.SetDefault(prev)
		log.SetOutput(out)
		log.SetFlags(flags)
	})

	return &buf
}

func logRecords(t *testing.T, buf *bytes.Buffer) []map[string]any {
	t.Helper()

	var records []map[string]any

	for line := range strings.Lines(buf.String()) {
		var r map[string]any
		require.NoError(t, json.Unmarshal([]byte(line), &r))

		records = append(records, r)
	}

	return records
}

func TestSetupsOfOneProjectTakeTurns(t *testing.T) {
	// block holds each setup command until the test releases it; inside counts
	// the setups between their install and their reshim.
	setup := func(f *fakeSandbox) (entered, release chan struct{}, maxInside func() int) {
		entered, release = make(chan struct{}, 2), make(chan struct{}, 2)

		var (
			mu      sync.Mutex
			now, hi int
		)

		f.onRun = func(name string) {
			mu.Lock()
			defer mu.Unlock()

			switch name {
			case "mise install":
				now++
				hi = max(hi, now)
			case reshimName:
				now--
			case "make setup":
				mu.Unlock()

				entered <- struct{}{}

				<-release

				mu.Lock()
			}
		}

		return entered, release, func() int {
			mu.Lock()
			defer mu.Unlock()

			return hi
		}
	}

	prepareIn := func(r *Runner, project, run int64) <-chan error {
		c := testConfig()
		c.ProjectID, c.RunID = project, run
		done := make(chan error, 1)

		go func() {
			_, err := r.Prepare(t.Context(), c)
			done <- err
		}()

		return done
	}

	t.Run("one project", func(t *testing.T) {
		f := newFake()
		read := make(chan struct{}, 1)
		f.onRead = func() { read <- struct{}{} }
		r := f.runner()

		held, err := r.takeTurn(t.Context(), 3, setupTurn)
		require.NoError(t, err)

		defer held()

		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()

		c := testConfig()
		c.ProjectID = 3
		done := make(chan error, 1)

		go func() {
			_, err := r.Prepare(ctx, c)
			done <- err
		}()

		// Past detection the prepare reaches its setup, which only the turn holds back.
		<-read
		cancel()

		require.ErrorIs(t, <-done, context.Canceled)

		for _, run := range f.runsIn(sandbox.PhaseSetup) {
			assert.NotEqual(t, "mise install", run.name, "the install ran while another setup held the turn")
		}
	})

	t.Run("two projects", func(t *testing.T) {
		f := newFake()
		entered, release, maxInside := setup(f)
		r := f.runner()

		first, second := prepareIn(r, 3, 7), prepareIn(r, 4, 8)

		// Both sit inside their setup command at once.
		<-entered
		<-entered

		release <- struct{}{}

		release <- struct{}{}

		require.NoError(t, <-first)
		require.NoError(t, <-second)
		assert.Equal(t, 2, maxInside())
	})

	t.Run("a wait ends with its context", func(t *testing.T) {
		r := newFake().runner()

		held, err := r.takeTurn(t.Context(), 3, setupTurn)
		require.NoError(t, err)

		ctx, cancel := context.WithCancel(t.Context())
		cancel()

		_, err = r.takeTurn(ctx, 3, setupTurn)
		require.ErrorIs(t, err, context.Canceled)

		held()

		release, err := r.takeTurn(t.Context(), 3, setupTurn)
		require.NoError(t, err)
		release()
	})
}

// While one run's clone writes the project's mirror, another run of the
// project neither clones nor imports into it: it waits for the turn, here
// until its context ends.
func TestMirrorWritesOfOneProjectTakeTurns(t *testing.T) {
	for name, write := range map[string]func(context.Context, *Runner, engine.RunConfig) error{
		"a clone": func(ctx context.Context, r *Runner, c engine.RunConfig) error {
			_, err := r.Prepare(ctx, c)

			return err
		},
		"an import": func(ctx context.Context, r *Runner, c engine.RunConfig) error {
			_, err := r.Publish(ctx, c, firstPublish())

			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFake()
			inside, release := make(chan struct{}), make(chan struct{})
			f.onClone = func(sidecar.CloneRequest) error {
				close(inside)
				<-release

				return nil
			}

			r := f.runner()
			first := make(chan error, 1)

			go func() {
				_, err := r.Prepare(t.Context(), testConfig())
				first <- err
			}()

			<-inside

			ctx, cancel := context.WithCancel(t.Context())
			cancel()

			c := testConfig()
			c.TaskID, c.RunID = 6, 8
			require.ErrorIs(t, write(ctx, r, c), context.Canceled)

			close(release)
			require.NoError(t, <-first)
			assert.Len(t, f.clones, 1, "a second clone ran while the first wrote the mirror")
			assert.Empty(t, f.runsIn(phaseImport), "an import ran while a clone wrote the mirror")
		})
	}
}

func TestPlainVariablesReachEveryPhase(t *testing.T) {
	f := newFake()
	c := workConfig()
	c.Setup.Env = map[string]string{"LINT_HOME": "/x"}
	c.Setup.Secrets = map[string]string{"TOKEN": "tok-secret"}
	f.results[freezeName(c, "Fix login")] = sandbox.Result{Output: headCommit + "\n"}
	d := &fakeAgent{results: []driver.Result{{Reason: driver.ReasonDone, Structured: structured(map[string]any{"status": "done"})}}}
	r := f.workRunner(d)

	_, err := r.Prepare(t.Context(), c)
	require.NoError(t, err)

	_, err = r.Work(t.Context(), c, startWork, noProgress)
	require.NoError(t, err)
	require.Len(t, d.specs, 1)

	setupEnv := f.run(t, "make setup").cmd.Env
	assert.Contains(t, setupEnv, "LINT_HOME=/x")
	assert.Contains(t, setupEnv, "TOKEN=tok-secret")

	for name, got := range map[string][]string{
		"verify":  f.run(t, "make test").cmd.Env,
		"session": d.specs[0].Env,
	} {
		assert.Contains(t, got, "LINT_HOME=/x", name)
		assert.NotContains(t, fmt.Sprint(got), "tok-secret", name)
	}

	freeze := fmt.Sprint(f.run(t, freezeName(c, "Fix login")).cmd.Env)
	assert.NotContains(t, freeze, "LINT_HOME")
	assert.NotContains(t, freeze, "tok-secret")
}
