//go:build integration

package codex_test

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/driver/claudecode"
	"github.com/mhersson/cavu/internal/engine"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/runner"
	"github.com/mhersson/cavu/internal/sandbox"
	"github.com/mhersson/cavu/internal/sidecar"
	"github.com/mhersson/cavu/internal/testkit/mockresponses"
	"github.com/mhersson/cavu/internal/testkit/sandboxtest"
)

func TestMain(m *testing.M) { sandboxtest.Main(m) }

type fixture struct {
	rt     sandbox.Runtime
	sb     *sandbox.Sandbox
	api    *mockresponses.Server
	config engine.RunConfig
}

func setup(t *testing.T, steps ...mockresponses.Step) *fixture {
	t.Helper()
	rt := sandboxtest.Runtime(t)
	image := sandboxtest.Image(t, rt, claudecode.Version, claudecode.SHA512, nil)
	api := mockresponses.Start(t, sandboxtest.HostAddr(t, rt), steps...)

	return openFixture(t, rt, image, api)
}

func openFixture(t *testing.T, rt sandbox.Runtime, image string, api *mockresponses.Server) *fixture {
	t.Helper()

	return openFixtureForModel(t, rt, image, api, model)
}

func openFixtureForModel(t *testing.T, rt sandbox.Runtime, image string, api *mockresponses.Server, expectedModel string) *fixture {
	t.Helper()

	var b [8]byte

	_, _ = rand.Read(b[:])
	instance := hex.EncodeToString(b[:])
	sandboxtest.RemoveInstanceAfter(t, rt, instance)
	sb, err := sandbox.Open(sandbox.Options{Runtime: rt, Image: image, InstanceID: instance, TaskID: 1, RunID: 1, ProjectID: 1, Labels: sandboxtest.Labels()})
	require.NoError(t, err)
	require.NoError(t, sb.EnsureVolumes(t.Context()))

	config := engine.RunConfig{InstanceID: instance, Image: image, TaskID: 1, RunID: 1, ProjectID: 1}
	config.Endpoint.Mode = "subscription"
	config.Verify.Command = "sh test.sh"
	config.Verify.Timeout = time.Minute

	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()

		assert.NoError(t, sb.Down(ctx))

		for _, r := range api.Requests() {
			checkRequest(t, r, expectedModel)
		}
	})

	return &fixture{rt: rt, sb: sb, config: config, api: api}
}

func (f *fixture) up(t *testing.T, phase sandbox.Phase) sandbox.Container {
	t.Helper()
	c, err := f.sb.Up(t.Context(), phase, sidecar.ProxyRequest{AllowHosts: []string{f.api.Host}}, func(l sidecar.Line) {
		if l.Type == "denied" {
			t.Errorf("unexpected egress: %s", l.Host)
		}
	})
	require.NoError(t, err)

	return c
}

func command(t *testing.T, c sandbox.Container, cmd string) {
	t.Helper()
	res, err := c.Run(t.Context(), proc.Command{Dir: "/workspace", Argv: []string{"sh", "-ec", cmd}}, time.Minute)
	require.NoError(t, err)
	require.Zero(t, res.ExitCode, res.Output)
}

// Verify needs a host list, and must never start an agent session.
type offline struct{ driver.Driver }

func (offline) Hosts(string) []string { return nil }

func (f *fixture) verify(t *testing.T, want string) {
	t.Helper()
	require.NoError(t, f.sb.Down(t.Context()))
	r := runner.New(f.rt, offline{}, nil)
	result, err := r.Verify(t.Context(), f.config)
	require.NoError(t, err)
	require.NoError(t, r.Release(t.Context(), engine.RunRef{InstanceID: f.config.InstanceID, Image: f.config.Image, RunID: 1, TaskID: 1, ProjectID: 1}, engine.KeepVolumes))
	require.Equal(t, want, result.Result, result.Output)
}

func TestResume(t *testing.T) {
	f := setup(t, mockresponses.Step{Command: "cat value"}, mockresponses.Step{Text: `{"fixed":true}`},
		mockresponses.Step{Command: "echo 42 > value"}, mockresponses.Step{Text: `{"done":true}`})
	command(t, f.up(t, sandbox.PhaseAgent), `git init -q
echo 17 > value
echo 'test "$(cat value)" = 42' > test.sh
git add .
git -c user.name=CAVU -c user.email=cavu@example.com commit -qm base`)
	a := start(t, f.up(t, sandbox.PhaseReadOnly), f.api.Host, false)
	a.open(t, "")
	assert.JSONEq(t, `{"fixed":true}`, a.finish(t, a.begin(t, "fixed"), "completed"))
	a.close(t)
	require.Len(t, a.commands, 1)
	assert.Equal(t, "17", strings.TrimSpace(a.commands[0]))
	f.verify(t, engine.ResultFailed)
	b := start(t, f.up(t, sandbox.PhaseAgent), f.api.Host, false)
	b.open(t, a.thread)
	assert.JSONEq(t, `{"done":true}`, b.finish(t, b.begin(t, "done"), "completed"))
	b.close(t)
	require.Len(t, b.commands, 1)
	f.verify(t, engine.ResultPassed)

	req := f.api.Requests()
	require.Len(t, req, 4)

	for i, key := range []string{"fixed", "fixed", "done", "done"} {
		require.True(t, req[i].Admitted)

		var text struct {
			Format struct {
				Type   string
				Strict bool
				Schema object
			}
		}
		require.NoError(t, json.Unmarshal(req[i].Body["text"], &text))
		assert.Equal(t, "json_schema", text.Format.Type)
		assert.True(t, text.Format.Strict)
		assert.Equal(t, outputSchema(key), text.Format.Schema)
	}

	var history []struct {
		Type   string
		CallID string `json:"call_id"`
	}
	require.NoError(t, json.Unmarshal(req[2].Body["input"], &history))

	var previous []string

	for _, item := range history {
		if item.Type == "custom_tool_call_output" {
			previous = append(previous, item.CallID)
		}
	}

	assert.Equal(t, []string{"call_1"}, previous)
}

func TestScreenRefusesShell(t *testing.T) {
	f := setup(t, mockresponses.Step{Command: "touch /home/agent/escaped"})
	c := f.up(t, sandbox.PhaseReadOnly)
	a := start(t, c, f.api.Host, true)
	a.open(t, "")
	a.finish(t, a.begin(t, "accept"), "failed")
	a.close(t)
	assert.Empty(t, a.commands)
	command(t, c, "test -w /home/agent && test ! -e /home/agent/escaped")

	req := f.api.Requests()
	require.Len(t, req, 2)
	assert.True(t, req[0].Admitted)
	assert.False(t, req[1].Admitted)
}

func TestRequestLimit(t *testing.T) {
	f := setup(t, mockresponses.Step{Command: "pwd"}, mockresponses.Step{Command: "pwd"})
	a := start(t, f.up(t, sandbox.PhaseAgent), f.api.Host, false)
	a.open(t, "")
	a.finish(t, a.begin(t, "done"), "failed")
	a.close(t)
	require.Len(t, a.commands, 2)

	req := f.api.Requests()
	require.Len(t, req, 3)
	assert.True(t, req[0].Admitted)
	assert.True(t, req[1].Admitted)
	assert.False(t, req[2].Admitted)
}

func TestInterrupt(t *testing.T) {
	hold := make(chan struct{})
	f := setup(t, mockresponses.Step{Hold: hold})
	a := start(t, f.up(t, sandbox.PhaseAgent), f.api.Host, false)
	a.open(t, "")
	id := a.begin(t, "done")

	select {
	case <-hold:
	case <-time.After(10 * time.Second):
		t.Fatal("no request")
	}

	a.call(t, "turn/interrupt", object{"threadId": a.thread, "turnId": id})
	a.finish(t, id, "interrupted")
	require.Len(t, f.api.Requests(), 1)
	a.close(t)
}

func TestMissingTranscript(t *testing.T) {
	f := setup(t)
	a := start(t, f.up(t, sandbox.PhaseAgent), f.api.Host, false)
	m := a.rpc(t, "thread/resume", object{"threadId": "00000000-0000-7000-8000-000000000001", "excludeTurns": true})
	require.NotNil(t, m.Error)
	assert.Equal(t, -32600, m.Error.Code)
	assert.Empty(t, m.Result.Thread.ID)
	a.close(t)
	assert.Empty(t, f.api.Requests())
}

func TestCompaction(t *testing.T) {
	f := setup(t, mockresponses.Step{Text: `{"ok":true}`}, mockresponses.Step{Text: "compacted-marker"}, mockresponses.Step{Text: `{"ok":true}`})
	a := start(t, f.up(t, sandbox.PhaseAgent), f.api.Host, false)
	require.NotEmpty(t, a.call(t, "model/list", object{}).Result.Data)
	assert.Empty(t, f.api.Requests())
	a.open(t, "")
	a.finish(t, a.begin(t, "ok"), "completed")
	a.call(t, "thread/compact/start", object{"threadId": a.thread})
	a.finish(t, "", "completed")
	require.True(t, a.compacted)
	a.finish(t, a.begin(t, "ok"), "completed")
	a.close(t)

	req := f.api.Requests()
	require.Len(t, req, 3)
	assert.Contains(t, string(req[2].Body["input"]), "compacted-marker")
}

func TestAutoCompaction(t *testing.T) {
	f := setup(t,
		mockresponses.Step{Command: "pwd", InputTokens: 70000},
		mockresponses.Step{Text: "auto-summary"},
		mockresponses.Step{Text: `{"ok":true}`},
	)
	a := start(t, f.up(t, sandbox.PhaseAgent), f.api.Host, false)
	a.thread = a.call(t, "thread/start", object{
		"cwd": "/workspace", "approvalPolicy": "never", "config": object{"model_auto_compact_token_limit": 60000},
	}).Result.Thread.ID
	assert.JSONEq(t, `{"ok":true}`, a.finish(t, a.begin(t, "ok"), "completed"))
	a.close(t)
	require.True(t, a.compacted)
	require.Len(t, a.commands, 1)

	req := f.api.Requests()
	require.Len(t, req, 3)
	assert.Contains(t, string(req[2].Body["input"]), "auto-summary")
}

// Pin the envelope so an upgrade cannot quietly add hosted tools or storage.
func checkRequest(t *testing.T, r mockresponses.Request, expectedModel string) {
	t.Helper()
	require.Equal(t, "/v1/responses", r.Path)
	require.NotNil(t, r.Body)
	assert.Equal(t, "true", string(r.Body["stream"]))
	assert.Equal(t, "false", string(r.Body["store"]))
	assert.JSONEq(t, `"`+expectedModel+`"`, string(r.Body["model"]))

	for field := range r.Body {
		if expectedModel == directModel && field == "tools" {
			continue
		}

		assert.Contains(t, []string{"model", "input", "text", "tool_choice", "parallel_tool_calls", "reasoning", "store", "stream", "include", "prompt_cache_key", "client_metadata"}, field)
	}

	if expectedModel == directModel {
		checkDirectTools(t, r)

		return
	}

	var input []struct {
		Type  string
		Tools []struct {
			Type, Name string
			Tools      []struct{ Type, Name string }
		}
	}
	require.NoError(t, json.Unmarshal(r.Body["input"], &input))
	require.NotEmpty(t, input)
	require.Equal(t, "additional_tools", input[0].Type)

	var names []string

	for _, item := range input {
		for _, group := range item.Tools {
			require.Equal(t, "namespace", group.Type)

			for _, tool := range group.Tools {
				assert.Contains(t, []string{"function", "custom"}, tool.Type)
				names = append(names, group.Name+"."+tool.Name)
			}
		}
	}

	assert.ElementsMatch(t, []string{"functions.exec", "functions.wait", "functions.request_user_input_async", "functions.send_message_to_user_async", "clock.sleep"}, names)
}

func TestReadOnlyRejectsEditTool(t *testing.T) {
	edit := mockresponses.Step{Patch: "*** Begin Patch\n*** Update File: value\n@@\n-17\n+42\n*** End Patch\n"}
	done := mockresponses.Step{Text: `{"done":true}`}
	f := setup(t, edit, done, edit, done)
	command(t, f.up(t, sandbox.PhaseAgent), "git init -q && echo 17 > value")
	read := f.up(t, sandbox.PhaseReadOnly)
	a := start(t, read, f.api.Host, false)
	a.open(t, "")
	require.JSONEq(t, done.Text, a.finish(t, a.begin(t, "done"), "completed"))
	a.close(t)
	command(t, read, `test "$(cat value)" = 17`)
	write := f.up(t, sandbox.PhaseAgent)
	b := start(t, write, f.api.Host, false)
	b.open(t, a.thread)
	require.JSONEq(t, done.Text, b.finish(t, b.begin(t, "done"), "completed"))
	b.close(t)
	command(t, write, `test "$(cat value)" = 42`)
	require.Len(t, f.api.Requests(), 4)
}
