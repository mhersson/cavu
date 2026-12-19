package codex

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/pelletier/go-toml/v2"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/env"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/sandbox"
)

var (
	standInPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	objectID       = regexp.MustCompile(`^([0-9a-f]{40}|[0-9a-f]{64})$`)
)

// The server starts outside the checkout. RPC selects the untrusted workspace
// and supplies the instructions explicitly, including on resume.
func prepareInvocation(ctx context.Context, t proc.Target, s driver.Spec) (proc.Command, string, error) {
	switch {
	case s.Dir != "/workspace" || s.Home != "/home/agent" || s.ConfigDir != path.Join(s.Home, ".codex"):
		return proc.Command{}, "", errors.New("codex: use the sandbox workspace and task home")
	case s.Auth.BaseURL != sandbox.BridgeURL || !standInPattern.MatchString(s.Auth.Token):
		return proc.Command{}, "", errors.New("codex: missing inference bridge or stand-in")
	case s.BaseCommit != "" && !objectID.MatchString(s.BaseCommit):
		return proc.Command{}, "", errors.New("codex: supply a full base commit ID")
	}

	instructions, skills, err := readInstructions(ctx, s)
	if err != nil {
		return proc.Command{}, "", fmt.Errorf("codex: read the base instructions and skills: %w", err)
	}

	cmd := proc.Command{
		Argv: []string{"/usr/local/bin/codex", "app-server", "--listen", "stdio://", "--strict-config"},
		Dir:  "/tmp",
		Env: proc.BuildEnv(env.AgentEnv(nil, s.Home), map[string]string{
			"HOME": s.Home, "CODEX_HOME": s.ConfigDir, "CAVU_TOKEN": s.Auth.Token, "SHELL": "/bin/bash",
			"CAVU_BASE_COMMIT": s.BaseCommit,
			"HTTP_PROXY":       sandbox.BridgeURL, "HTTPS_PROXY": sandbox.BridgeURL,
			"http_proxy": sandbox.BridgeURL, "https_proxy": sandbox.BridgeURL,
			"NO_PROXY": "127.0.0.1,localhost,::1", "no_proxy": "127.0.0.1,localhost,::1",
		}),
	}

	if err := stage(ctx, t, s.ConfigDir, settings(s, cmd.Env), skills); err != nil {
		return proc.Command{}, "", fmt.Errorf("codex: rebuild the task configuration: %w", err)
	}

	return cmd, instructions, nil
}

// Keep project variables out of the server process. Only shell tools see
// them, and the runner's toolchain and transport settings take precedence.
func settings(s driver.Spec, serverEnv []string) []byte {
	shell := make(map[string]string)

	for k, v := range s.ProjectEnv {
		if !reservedEnv.MatchString(k) {
			shell[k] = v
		}
	}

	for _, kv := range s.Env {
		k, v, _ := strings.Cut(kv, "=")
		if !reservedEnv.MatchString(k) {
			shell[k] = v
		}
	}

	for _, kv := range serverEnv {
		k, _, _ := strings.Cut(kv, "=")
		delete(shell, k)
	}

	web := "disabled"
	if s.WebTools {
		web = "live"
	}

	// Both maps contain only strings, which the TOML encoder always accepts.
	top, _ := toml.Marshal(map[string]string{"model": s.Model, "web_search": web})
	tools, _ := toml.Marshal(shell)

	return bytes.Join([][]byte{top, []byte(serverSettings), tools}, nil)
}

var reservedEnv = regexp.MustCompile(`(?i)^(CODEX|OPENAI|CHATGPT|MCP|OTEL|LD|XDG|MISE|RUST_LOG)(_|$)|^(ENV|BASH_ENV|SHELLOPTS|BASHOPTS|CDPATH|IFS|TMPDIR|.*_PROXY)$`)

const serverSettings = `
model_provider = "cavu"
approval_policy = "never"
approvals_reviewer = "user"
allow_login_shell = false
project_doc_max_bytes = 0
check_for_update_on_startup = false
analytics.enabled = false
feedback.enabled = false
agents.enabled = false
projects."/workspace".trust_level = "untrusted"
projects."/tmp".trust_level = "untrusted"

[model_providers.cavu]
name = "CAVU"
base_url = "` + sandbox.BridgeURL + `/v1"
env_key = "CAVU_TOKEN"
wire_api = "responses"
requires_openai_auth = false
supports_websockets = false
request_max_retries = 0
stream_max_retries = 0

[features]
skip_host_skill_discovery = true
hooks = false
apps = false
plugins = false
multi_agent = false
multi_agent_v2 = false
image_generation = false
external_agent_memory_import = false
memories = false
shell_snapshot = false
skill_mcp_dependency_install = false
daemon_auto_start = false
daemon_updates = false
in_app_updates = false
api_key_model_discovery = false
unbounded_connection_retries = false
system_proxy_fallback = false
browser_use = false
computer_use = false
fast_mode = false
ultrafast_mode = false
guardian_approval = false
goals = false
workspace_dependencies = false

[shell_environment_policy]
inherit = "all"
exclude = ["CAVU_TOKEN"]
[shell_environment_policy.set]
`
