//go:build integration

package codex_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/sandbox"
)

const model = "gpt-6.2-sol"

type object = map[string]any

type turn struct {
	ID     string
	Status string
	Error  json.RawMessage
}

type message struct {
	ID     int
	Method string
	Error  *struct{ Code int }
	Result struct {
		Data   []json.RawMessage
		Thread struct{ ID string }
		Turn   turn
	}
	Params struct {
		ThreadID string
		Turn     turn
		Item     struct {
			Type             string
			Text             string
			ExitCode         *int
			AggregatedOutput string
		}
	}
}

type client struct {
	p         proc.Process
	id        int
	thread    string
	commands  []string
	compacted bool
	pending   []message
}

func start(t *testing.T, c sandbox.Container, host string, screen bool) *client {
	t.Helper()

	return startWithToken(t, c, host, screen, "dummy")
}

func startWithToken(t *testing.T, c sandbox.Container, host string, screen bool, token string) *client {
	t.Helper()

	args := []string{"codex", "app-server", "--listen", "stdio://"}
	for _, setting := range []string{
		fmt.Sprintf("model=%q", model), `model_provider="cavu"`, `model_providers.cavu.name="CAVU"`,
		fmt.Sprintf(`model_providers.cavu.base_url="http://%s/v1"`, host),
		`model_providers.cavu.env_key="CAVU_TOKEN"`, `model_providers.cavu.wire_api="responses"`,
		"model_providers.cavu.requires_openai_auth=false", "model_providers.cavu.supports_websockets=false",
		"model_providers.cavu.request_max_retries=0", "model_providers.cavu.stream_max_retries=0",
		"analytics.enabled=false", "feedback.enabled=false", "check_for_update_on_startup=false",
		`web_search="disabled"`, "features.image_generation=false", "agents.enabled=false", "features.apps=false", "features.plugins=false",
		fmt.Sprintf("features.shell_tool=%t", !screen),
	} {
		args = append(args, "-c", setting)
	}

	env := []string{
		"HOME=/home/agent", "CODEX_HOME=/home/agent/.codex", "CAVU_TOKEN=" + token, "NO_PROXY=127.0.0.1,localhost", "no_proxy=127.0.0.1,localhost",
		"HTTP_PROXY=" + sandbox.BridgeURL, "HTTPS_PROXY=" + sandbox.BridgeURL, "http_proxy=" + sandbox.BridgeURL, "https_proxy=" + sandbox.BridgeURL,
	}
	p, err := c.Start(t.Context(), proc.Command{Argv: args, Env: env, Dir: "/workspace"})
	require.NoError(t, err)

	a := &client{p: p}

	t.Cleanup(func() {
		if a.p != nil {
			_ = p.Stop(time.Second)
		}
	})
	a.call(t, "initialize", object{"clientInfo": object{"name": "cavu", "version": "0.1.0"}})
	require.NoError(t, json.NewEncoder(p.Stdin()).Encode(object{"method": "initialized", "params": object{}}))

	return a
}

func (a *client) next(t *testing.T) message {
	t.Helper()

	select {
	case line, ok := <-a.p.Lines():
		require.True(t, ok, "unexpected EOF: %s", a.p.StderrTail())

		var m message
		require.NoError(t, json.Unmarshal(line, &m))

		return m
	case <-time.After(15 * time.Second):
		t.Fatalf("timeout: %s", a.p.StderrTail())
	}

	return message{}
}

func (a *client) rpc(t *testing.T, method string, params object) message {
	t.Helper()

	a.id++
	require.NoError(t, json.NewEncoder(a.p.Stdin()).Encode(object{"method": method, "id": a.id, "params": params}))

	for range 128 {
		m := a.next(t)
		if m.ID == a.id {
			return m
		}

		require.Zero(t, m.ID)
		// A notification can precede the reply, particularly on interrupt.
		if m.Method == "item/completed" || m.Method == "turn/completed" {
			a.pending = append(a.pending, m)
		}
	}

	t.Fatalf("no answer to %s", method)

	return message{}
}

func (a *client) call(t *testing.T, method string, params object) message {
	t.Helper()
	m := a.rpc(t, method, params)
	require.Nil(t, m.Error)

	return m
}

func (a *client) open(t *testing.T, thread string) {
	t.Helper()

	method := "thread/start"
	params := object{"cwd": "/workspace", "approvalPolicy": "never"}

	if thread != "" {
		method = "thread/resume"
		params["threadId"] = thread
		params["excludeTurns"] = true
	}

	a.thread = a.call(t, method, params).Result.Thread.ID
	require.NotEmpty(t, a.thread)

	if thread != "" {
		require.Equal(t, thread, a.thread)
	}
}

func outputSchema(key string) object {
	return object{"type": "object", "properties": object{key: object{"type": "boolean"}}, "required": []any{key}, "additionalProperties": false}
}

func (a *client) begin(t *testing.T, key string) string {
	t.Helper()

	m := a.call(t, "turn/start", object{
		"threadId": a.thread, "input": []object{{"type": "text", "text": "Check the repository."}},
		"outputSchema": outputSchema(key), "approvalPolicy": "never", "sandboxPolicy": object{"type": "externalSandbox", "networkAccess": "restricted"},
	})
	require.NotEmpty(t, m.Result.Turn.ID)

	return m.Result.Turn.ID
}

func (a *client) finish(t *testing.T, id, status string) string {
	t.Helper()

	var text string

	for range 256 {
		var m message
		if len(a.pending) > 0 {
			m, a.pending = a.pending[0], a.pending[1:]
		} else {
			m = a.next(t)
		}

		require.Zero(t, m.ID)

		switch m.Method {
		case "item/completed":
			require.Equal(t, a.thread, m.Params.ThreadID)

			item := m.Params.Item
			switch item.Type {
			case "agentMessage":
				text = item.Text
			case "commandExecution":
				require.NotNil(t, item.ExitCode)
				require.Zero(t, *item.ExitCode)
				a.commands = append(a.commands, item.AggregatedOutput)
			case "contextCompaction":
				a.compacted = true
			}
		case "turn/completed":
			require.Equal(t, a.thread, m.Params.ThreadID)

			if id != "" {
				require.Equal(t, id, m.Params.Turn.ID)
			}

			require.Equal(t, status, m.Params.Turn.Status, "%s", m.Params.Turn.Error)

			return text
		}
	}

	t.Fatal("turn did not finish")

	return ""
}

func (a *client) close(t *testing.T) {
	t.Helper()
	require.NoError(t, a.p.Stdin().Close())

	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()

	for range 256 {
		select {
		case _, ok := <-a.p.Lines():
			if !ok {
				code, err := proc.Wait(ctx, a.p)
				require.NoError(t, err)
				require.Zero(t, code, a.p.StderrTail())
				a.p = nil

				return
			}
		case <-ctx.Done():
			t.Fatalf("app-server stayed up: %s", a.p.StderrTail())
		}
	}

	t.Fatal("app-server did not exit")
}
