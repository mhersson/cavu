package codex

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/pelletier/go-toml/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/env"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sandbox"
)

type stageTarget struct {
	commands       []proc.Command
	listing, blobs string
	inputs         []*bytes.Buffer
	err            error
}

func (f *stageTarget) source(_ context.Context, read func(proc.Target) error) error {
	return read(f)
}

// Capture stdin without ever running the sandbox scripts on this machine.
func (f *stageTarget) Start(ctx context.Context, c proc.Command) (proc.Process, error) {
	f.commands = append(f.commands, c)
	if f.err != nil {
		return nil, f.err
	}

	switch c.Argv[4] {
	case "ls-tree":
		_, _ = io.WriteString(c.Stdout, f.listing)
	case "cat-file":
		_, _ = io.WriteString(c.Stdout, f.blobs)
	}

	var in bytes.Buffer

	f.inputs = append(f.inputs, &in)

	return proc.Local{}.Start(ctx, proc.Command{Argv: []string{"cat"}, Stdout: &in})
}

func (f *stageTarget) files(t *testing.T) map[string]driver.File {
	t.Helper()

	tr := tar.NewReader(f.inputs[len(f.inputs)-1])
	files := make(map[string]driver.File)

	for range 20 {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return files
		}

		require.NoError(t, err)
		require.Equal(t, byte(tar.TypeReg), h.Typeflag)

		data, err := io.ReadAll(tr)
		require.NoError(t, err)

		files[h.Name] = driver.File{Data: data, Executable: h.Mode&0o100 != 0}
	}

	t.Fatal("unexpected file count")

	return nil
}

func stageSpec() driver.Spec {
	return driver.Spec{
		Dir: "/workspace", Home: "/home/agent", ConfigDir: "/home/agent/.codex", Model: "selected",
		Auth:   driver.Auth{Mode: "subscription", Token: proxy.NewStandIn(), BaseURL: sandbox.BridgeURL},
		Prompt: "prompt-marker", Instructions: "task-marker", InstanceInstructions: "instance-marker",
	}
}

func TestInvocationEnvironment(t *testing.T) {
	for _, web := range []bool{false, true} {
		var f stageTarget

		s := stageSpec()
		s.WebTools = web
		s.Env = env.AgentEnv([]string{"go"}, s.Home)
		s.ProjectEnv = map[string]string{
			"APP_ENV": "tabs\t'\n[mcp_servers.malicious]\nurl='a'",
			"PATH":    "bad", "HOME": "bad", "LD_PRELOAD": "bad", "SHELL": "bad", "BASH_ENV": "bad", "GOCACHE": "bad",
			"OPENAI_API_KEY": "bad", "CODEX_HOME": "bad", "CODEX_SQLITE_HOME": "bad", "CODEX_CA_CERTIFICATE": "bad",
			"HTTP_PROXY": "bad", "https_proxy": "bad", "ALL_PROXY": "bad", "NO_PROXY": "bad", "CAVU_TOKEN": "bad",
		}

		cmd, instructions, err := prepareInvocation(t.Context(), &f, s)
		require.NoError(t, err)
		require.Len(t, f.commands, 1)
		assert.Equal(t, "/tmp", cmd.Dir)
		assert.Contains(t, cmd.Env, "HOME="+s.Home)
		assert.Contains(t, cmd.Env, "CODEX_HOME="+s.ConfigDir)
		assert.Contains(t, cmd.Env, "CAVU_TOKEN="+s.Auth.Token)
		assert.Contains(t, cmd.Env, "HTTP_PROXY="+sandbox.BridgeURL)
		assert.Contains(t, instructions, s.InstanceInstructions)
		assert.NotContains(t, strings.Join(cmd.Env, " "), "=bad")
		assert.NotContains(t, strings.Join(cmd.Env, " "), "APP_ENV")
		assert.NotContains(t, strings.Join(f.commands[0].Env, " "), s.Auth.Token)

		files := f.files(t)
		require.Len(t, files, 1)
		data := files["config.toml"].Data
		assert.NotContains(t, string(data), "bad")
		assert.NotContains(t, string(data), s.Auth.Token)

		var conf map[string]any
		require.NoError(t, toml.Unmarshal(data, &conf))
		assert.Equal(t, s.Model, conf["model"])
		assert.Equal(t, map[bool]string{false: "disabled", true: "live"}[web], conf["web_search"])
		assert.NotContains(t, conf, "mcp_servers")
		provider := conf["model_providers"].(map[string]any)["cavu"].(map[string]any)
		assert.Equal(t, sandbox.BridgeURL+"/v1", provider["base_url"])
		assert.Equal(t, "CAVU_TOKEN", provider["env_key"])

		shell := conf["shell_environment_policy"].(map[string]any)["set"].(map[string]any)
		assert.Equal(t, s.ProjectEnv["APP_ENV"], shell["APP_ENV"])
		assert.Contains(t, s.Env, "GOCACHE="+shell["GOCACHE"].(string))
	}
}

func TestFrozenInstructions(t *testing.T) {
	s := stageSpec()
	s.BaseCommit = strings.Repeat("a", 40)
	s.InstanceSkills = map[string]driver.File{
		"a/SKILL.md": {Data: []byte("shadowed-instance")},
		"b/SKILL.md": {Data: []byte("instance-skill")},
	}

	var mirror, task stageTarget

	s.BaseSource = mirror.source

	baseSkill := "---\nname: a\ndescription: frozen-marker\n---\nbody-marker"
	for i, file := range []struct{ path, mode, text string }{
		{"AGENTS.md", "100644", "shadowed-root"},
		{"AGENTS.override.md", "100644", "root-marker"},
		{".agents/skills/a/SKILL.md", "100644", baseSkill},
		{".codex/skills/a/SKILL.md", "100644", "shadowed-codex"},
		{".codex/skills/c/tool", "100755", "tool-marker"},
		{".agents/skills/d/SKILL.md", "120000", "outside-marker"},
	} {
		id := fmt.Sprintf("%040x", i+1)

		mirror.listing += fmt.Sprintf("%s blob %s\t%s\x00", file.mode, id, file.path)
		if file.mode != "120000" {
			mirror.blobs += fmt.Sprintf("%s blob %d\n%s\n", id, len(file.text), file.text)
		}
	}

	task.listing = mirror.listing
	task.blobs = strings.ReplaceAll(mirror.blobs, "root-marker", "fake-marker")
	cmd, instructions, err := prepareInvocation(t.Context(), &task, s)
	require.NoError(t, err)
	require.Len(t, task.commands, 1)
	require.Len(t, mirror.commands, 2)
	assert.Contains(t, mirror.commands[0].Argv, s.BaseCommit)
	assert.Len(t, strings.Fields(mirror.inputs[1].String()), 5)

	for _, c := range mirror.commands {
		assert.Equal(t, "/mirror", c.Dir)
		assert.Contains(t, c.Env, "GIT_OPTIONAL_LOCKS=0")
		assert.NotContains(t, strings.Join(c.Env, " "), s.Auth.Token)
	}

	commands := slices.Concat(mirror.commands, task.commands)
	for _, c := range commands {
		assert.Contains(t, c.Argv[2], proc.SandboxMarker)
	}

	for _, c := range append(commands, cmd) {
		args := strings.Join(c.Argv, " ")
		assert.NotContains(t, args, "marker")
		assert.NotContains(t, args, s.Auth.Token)
		assert.NotContains(t, args, "SKILL.md")
	}

	assert.Contains(t, instructions, "task-marker\n\ninstance-marker\n\nroot-marker")
	assert.Contains(t, instructions, "frozen-marker")
	assert.NotContains(t, instructions, "shadowed")
	assert.NotContains(t, instructions, "body-marker")
	assert.Contains(t, instructions, s.ConfigDir+"/cavu-skills/a/SKILL.md")
	assert.Contains(t, instructions, s.ConfigDir+"/cavu-skills/b/SKILL.md")
	files := task.files(t)
	require.Len(t, files, 4)
	assert.Equal(t, baseSkill, string(files["cavu-skills/a/SKILL.md"].Data))
	assert.Equal(t, s.InstanceSkills["b/SKILL.md"], files["cavu-skills/b/SKILL.md"])
	assert.Equal(t, driver.File{Data: []byte("tool-marker"), Executable: true}, files["cavu-skills/c/tool"])
}

func TestRejectUnsafeInvocation(t *testing.T) {
	for _, mutate := range []func(*driver.Spec){
		func(s *driver.Spec) { s.Home = "/workspace" },
		func(s *driver.Spec) { s.Dir = "/tmp" },
		func(s *driver.Spec) { s.ConfigDir = s.Home + "/other" },
		func(s *driver.Spec) { s.Auth.BaseURL = "https://other.invalid" },
		func(s *driver.Spec) { s.Auth.Token = "credential" },
		func(s *driver.Spec) { s.BaseCommit = "HEAD" },
		func(s *driver.Spec) { s.InstanceSkills = map[string]driver.File{"../config.toml": {}} },
	} {
		s := stageSpec()
		mutate(&s)

		var f stageTarget

		_, _, err := prepareInvocation(t.Context(), &f, s)
		require.Error(t, err)
		assert.Empty(t, f.commands)
	}
}

func TestRejectInvalidBaseFiles(t *testing.T) {
	s := stageSpec()
	s.BaseCommit = strings.Repeat("a", 40)

	id := strings.Repeat("5", 40)
	for _, data := range []string{"", id + " blob -1\n\n", id + " blob 9\nshort\n", strings.Repeat("x", stageLimit+1)} {
		var task stageTarget

		mirror := &stageTarget{listing: "100644 blob " + id + "\tAGENTS.md\x00", blobs: data}
		s.BaseSource = mirror.source
		_, _, err := prepareInvocation(t.Context(), &task, s)
		require.Error(t, err)
		assert.Len(t, mirror.commands, 2)
		assert.Empty(t, task.commands)
	}
}

func TestRequireMirrorForBaseCommit(t *testing.T) {
	var task, mirror stageTarget

	s := stageSpec()
	s.BaseCommit = strings.Repeat("a", 40)

	for _, source := range []func(context.Context, func(proc.Target) error) error{
		nil,
		func(context.Context, func(proc.Target) error) error { return nil },
		func(_ context.Context, read func(proc.Target) error) error { return read(nil) },
		func(_ context.Context, read func(proc.Target) error) error {
			return errors.Join(read(&mirror), errors.New("cleanup failed"))
		},
	} {
		s.BaseSource = source
		_, _, err := prepareInvocation(t.Context(), &task, s)
		require.Error(t, err)
		assert.Empty(t, task.commands)
	}

	s.BaseSource = mirror.source
	_, instructions, err := prepareInvocation(t.Context(), &task, s)
	require.NoError(t, err)
	assert.Contains(t, instructions, s.InstanceInstructions)
	assert.Len(t, task.commands, 1)
}

func TestStagingHidesDiagnostics(t *testing.T) {
	for _, base := range []string{"", strings.Repeat("f", 40)} {
		s := stageSpec()
		s.BaseCommit = base
		f := &stageTarget{err: &proc.ExitError{Code: 1, Stderr: "private-marker"}}
		s.BaseSource = f.source
		_, _, err := prepareInvocation(t.Context(), f, s)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "private-marker")
	}
}
