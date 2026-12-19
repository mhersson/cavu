//go:build integration

package codex_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/driver/claudecode"
	"github.com/mhersson/cavu/internal/driver/codex"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/prompts"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/mhersson/cavu/internal/sidecar"
	"github.com/mhersson/cavu/internal/testkit/mockresponses"
	"github.com/mhersson/cavu/internal/testkit/sandboxtest"
)

const directModel = "gpt-5.5"

func checkDirectTools(t *testing.T, r mockresponses.Request) {
	t.Helper()
	require.True(t, r.Admitted)
	require.NotContains(t, r.Body, "client_metadata")

	type tool struct{ Type, Name, Execution string }

	var tools []tool
	require.NoError(t, json.Unmarshal(r.Body["tools"], &tools))
	assert.ElementsMatch(t, []tool{
		{Type: "function", Name: "exec_command"},
		{Type: "function", Name: "write_stdin"},
		{Type: "custom", Name: "apply_patch"},
		{Type: "function", Name: "view_image"},
		{Type: "tool_search", Execution: "client"},
	}, tools)
}

func TestAdapterDirectLocalTools(t *testing.T) {
	rt := sandboxtest.Runtime(t)
	api := mockresponses.Start(t, sandboxtest.HostAddr(t, rt),
		mockresponses.Step{ToolCall: object{
			"type": "tool_search_call", "execution": "client", "id": "ts_1", "call_id": "search", "arguments": object{"query": "view_image"},
		}},
		mockresponses.Step{ToolCall: object{
			"type": "function_call", "name": "exec_command", "call_id": "write", "arguments": `{"cmd":"echo 17 > value"}`,
		}},
		mockresponses.Step{ToolCall: object{
			"type": "custom_tool_call", "name": "apply_patch", "call_id": "patch",
			"input": "*** Begin Patch\n*** Update File: value\n@@\n-17\n+42\n*** End Patch\n",
		}},
		mockresponses.Step{Text: `{"status":"done","title":"update","summary":"changed value","questions":[],"where_to_look":[],"assumptions":[]}`})
	image := sandboxtest.ResponsesImage(t, rt, claudecode.Version, claudecode.SHA512, api.Host)
	f := openFixtureForModel(t, rt, image, api, directModel)
	grant := &proxy.Policy{ID: "local", Model: directModel, StandIn: proxy.NewStandIn(), Limit: 4, Deadline: time.Now().Add(time.Minute)}
	c, err := f.sb.Up(t.Context(), sandbox.PhaseAgent, sidecar.ProxyRequest{
		Guarded: true, Inference: grant, Authorize: func(context.Context, int) proxy.Authorization {
			return proxy.Authorization{Token: "dummy"}
		},
	}, nil)
	require.NoError(t, err)

	d := codex.New("test")
	spec := driver.Spec{
		Model: directModel, SessionID: engine.NewSessionID(), MessageID: engine.NewSessionID(), MaxTurns: grant.Limit,
		Dir: "/workspace", Home: "/home/agent", ConfigDir: d.ConfigDir("/home/agent"),
		Prompt: "Update value.", OutputSchema: prompts.ResultSchema(),
		Auth:       driver.Auth{Mode: "subscription", BaseURL: sandbox.BridgeURL, Token: grant.StandIn},
		BindThread: func(context.Context, string) error { return nil },
	}

	ctx, cancel := context.WithDeadline(t.Context(), grant.Deadline)
	defer cancel()

	res, err := d.Run(ctx, c, spec, func(driver.Event) {})
	require.NoError(t, err)
	require.Equal(t, driver.ReasonDone, res.Reason, res.Detail)
	command(t, c, `test "$(cat value)" = 42`)

	requests := api.Requests()
	require.Len(t, requests, 4)

	var input []struct{ Type string }
	require.NoError(t, json.Unmarshal(requests[3].Body["input"], &input))

	var history []string
	for _, item := range input {
		history = append(history, item.Type)
	}

	require.Subset(t, history, []string{"tool_search_call", "tool_search_output", "function_call", "function_call_output", "custom_tool_call", "custom_tool_call_output"})
}
