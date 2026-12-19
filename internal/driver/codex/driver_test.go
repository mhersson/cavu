package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/prompts"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sandbox"
)

const (
	testSession = "31e70d0c-6a4c-48bf-9ff4-bcad9bb1368d"
	testMessage = "f148e9ed-f10b-4299-9439-f9c866259d80"
	testSchema  = `{"type":"object","properties":{"ok":{"type":"boolean"}}}`
	opened      = `{"id":2,"result":{"model":"test","approvalPolicy":"never","modelProvider":"cavu","thread":{"id":"saved","modelProvider":"cavu"}}}`
	started     = `{"id":3,"result":{"turn":{"id":"active","status":"inProgress"}}}`
	progress    = `{"method":"item/completed","params":{"threadId":"saved","turnId":"active","item":{"id":"p","type":"agentMessage","phase":"commentary","text":"working"}}}`
	answer      = `{"method":"item/completed","params":{"threadId":"saved","turnId":"active","item":{"id":"a","type":"agentMessage","text":"{\"ok\":true}"}}}`
	completed   = `{"method":"turn/completed","params":{"threadId":"saved","turn":{"id":"active","status":"completed"}}}`
	usage       = `{"method":"thread/tokenUsage/updated","params":{"threadId":"saved","turnId":"active","tokenUsage":{"last":{"inputTokens":10,"cachedInputTokens":3,"outputTokens":5},"total":{"totalTokens":999}}}}`
	record      = `IFS= read -r line && printf '%s\n' "$line" >>"$1" || exit 0
`
)

type fakeServer struct {
	script, file string
	command      proc.Command
	events       []driver.Event
}

func newServer(t *testing.T, responses ...string) *fakeServer {
	t.Helper()

	return &fakeServer{
		file:   filepath.Join(t.TempDir(), "requests"),
		script: record + emit(`{"id":1,"result":{"userAgent":"cavu/`+Version+` (test)"}}`) + record + record + emit(opened) + record + emit(responses...),
	}
}

func emit(messages ...string) string {
	var b strings.Builder
	for _, msg := range messages {
		b.WriteString("printf '%s\\n' '" + msg + "'\n")
	}

	return b.String()
}

func (f *fakeServer) Start(ctx context.Context, c proc.Command) (proc.Process, error) {
	if c.Argv[0] != "/usr/local/bin/codex" {
		return proc.Local{}.Start(ctx, proc.Command{Argv: []string{"sh", "-c", "cat >/dev/null"}})
	}

	f.command = c

	return proc.Local{}.Start(ctx, proc.Command{Argv: []string{"sh", "-c", f.script, "app-server", f.file}})
}

func (f *fakeServer) requests(t *testing.T) []object {
	t.Helper()

	fh, err := os.Open(f.file)
	require.NoError(t, err)

	defer fh.Close()

	scan := bufio.NewScanner(fh)

	var requests []object

	for scan.Scan() {
		var o object
		require.NoError(t, json.Unmarshal(scan.Bytes(), &o))
		requests = append(requests, o)
	}

	require.NoError(t, scan.Err())

	return requests
}

func (f *fakeServer) run(t *testing.T, s driver.Spec) driver.Result {
	t.Helper()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()

	result, err := New("cf6100b-dirty").Run(ctx, f, s, func(e driver.Event) { f.events = append(f.events, e) })
	require.NoError(t, err)

	return result
}

func testSpec() driver.Spec {
	return driver.Spec{
		SessionID: testSession, MessageID: testMessage, BindThread: func(context.Context, string) error { return nil },
		Model: "test", Effort: "high", MaxTurns: 5, Dir: "/workspace", Home: "/home/agent", ConfigDir: "/home/agent/.codex",
		Auth:   driver.Auth{Mode: "subscription", Token: proxy.NewStandIn(), BaseURL: sandbox.BridgeURL},
		Prompt: "prompt-marker", Instructions: "guidance-marker", OutputSchema: json.RawMessage(testSchema),
	}
}

func TestDriverRun(t *testing.T) {
	for _, resume := range []bool{false, true} {
		s := testSpec()
		s.Images = []driver.Image{{Type: "image/png", Data: []byte("abc")}}
		f := newServer(t,
			progress, started, strings.Replace(answer, "active", "foreign", 1), strings.Replace(completed, "saved", "foreign", 1),
			`{"method":"item/started","params":{"threadId":"saved","turnId":"active","item":{"type":"commandExecution","id":"shell","command":"pwd"}}}`,
			`{"method":"item/completed","params":{"threadId":"saved","turnId":"active","item":{"type":"commandExecution","id":"shell","exitCode":2}}}`,
			`{"method":"error","params":{"threadId":"saved","turnId":"active","willRetry":true,"error":{"message":"private"}}}`,
			`{"method":"account/rateLimits/updated","params":{"rateLimits":{"primary":{"usedPercent":100,"windowDurationMins":300,"resetsAt":1234}}}}`,
			usage, usage,
			`{"method":"item/agentMessage/delta","params":{"threadId":"saved","turnId":"active","itemId":"a","delta":"private"}}`,
			answer, completed)
		bound := false
		s.BindThread = func(_ context.Context, id string) error {
			assert.Equal(t, "saved", id)
			assert.Len(t, f.requests(t), 3)

			bound = true

			return nil
		}

		method := "thread/start"

		if resume {
			s.Resume, s.SessionID, s.ThreadID = s.SessionID, "", "saved"
			method = "thread/resume"
			f.script = strings.Replace(f.script, emit(progress, started), emit(`{"id":3,"result":{}}`)+record+emit(progress, strings.Replace(started, `"id":3`, `"id":4`, 1)), 1)
		}

		result := f.run(t, s)
		require.Equal(t, driver.ReasonDone, result.Reason, result.Detail)
		require.False(t, result.IsError)
		assert.Equal(t, !resume, bound)
		assert.JSONEq(t, `{"ok":true}`, string(result.Structured))
		assert.Equal(t, testSession, result.SessionID)
		assert.Equal(t, []driver.Usage{{Model: "test", Input: 7, Output: 5, CacheRead: 3}}, result.Usage)
		require.NotNil(t, result.RateLimit)
		assert.Equal(t, time.Unix(1234, 0).UTC(), result.RateLimit.ResetsAt)

		require.Len(t, f.events, 7)
		assert.Equal(t, driver.Event{Kind: driver.KindStarted, SessionID: testSession, Version: Version, Model: s.Model}, f.events[0])
		assert.Equal(t, driver.Event{Kind: driver.KindText, Text: "working"}, f.events[1])
		assert.Equal(t, driver.KindToolUse, f.events[2].Kind)
		assert.JSONEq(t, `{"command":"pwd"}`, string(f.events[2].ToolInput))
		assert.Equal(t, driver.Event{Kind: driver.KindToolResult, ToolID: "shell", ToolError: true}, f.events[3])
		assert.Equal(t, driver.KindRetry, f.events[4].Kind)
		assert.Equal(t, driver.KindRateLimit, f.events[5].Kind)
		assert.Equal(t, driver.KindUsage, f.events[6].Kind)

		requests := f.requests(t)
		require.GreaterOrEqual(t, len(requests), 4)
		assert.Equal(t, object{"name": "cavu", "version": "cf6100b-dirty"}, requests[0]["params"].(object)["clientInfo"])
		assert.Equal(t, "initialized", requests[1]["method"])
		assert.Equal(t, method, requests[2]["method"])

		if resume {
			require.Len(t, requests, 5)
			assert.Equal(t, "saved", requests[2]["params"].(object)["threadId"])
			assert.Equal(t, "thread/inject_items", requests[3]["method"])
			assert.Equal(t, object{"threadId": "saved", "items": []any{object{"role": "developer", "type": "message", "content": []any{object{"type": "input_text", "text": s.Instructions}}}}}, requests[3]["params"])
		} else {
			require.Len(t, requests, 4)
			assert.Contains(t, requests[2]["params"].(object)["developerInstructions"], s.Instructions)
		}

		params := requests[len(requests)-1]["params"].(object)
		assert.Equal(t, "saved", params["threadId"])
		assert.Equal(t, testMessage, params["clientUserMessageId"])
		assert.Equal(t, "high", params["effort"])
		assert.Equal(t, "never", params["approvalPolicy"])
		assert.Equal(t, object{"type": "externalSandbox", "networkAccess": "restricted"}, params["sandboxPolicy"])
		assert.Equal(t, []any{object{"type": "image", "url": "data:image/png;base64,YWJj"}, object{"type": "text", "text": s.Prompt}}, params["input"])
		assert.Equal(t, false, params["outputSchema"].(object)["additionalProperties"])

		for _, v := range []string{s.Auth.Token, s.Prompt, s.Instructions, "YWJj"} {
			assert.NotContains(t, strings.Join(f.command.Argv, " "), v)
		}
	}
}

func TestDriverRefusesIncompleteTurns(t *testing.T) {
	for name, lines := range map[string][]string{
		"no result":      {started, answer},
		"wrong thread":   {started, strings.Replace(answer, "saved", "foreign", 1), completed},
		"wrong turn":     {started, answer, strings.Replace(completed, "active", "foreign", 1)},
		"commentary":     {started, progress, completed},
		"invalid answer": {started, strings.Replace(answer, "true", "42", 1), completed},
		"failed":         {started, answer, strings.Replace(completed, `"status":"completed"`, `"status":"failed"`, 1)},
		"malformed":      {started, `{"private":`, answer, completed},
		"wrong id":       {strings.Replace(started, `"id":3`, `"id":9`, 1), answer, completed},
		"error":          {started, `{"method":"error","params":{"threadId":"saved","turnId":"active","willRetry":false,"error":{"message":"private"}}}`, answer, completed},
	} {
		t.Run(name, func(t *testing.T) {
			f := newServer(t, lines...)
			result := f.run(t, testSpec())
			assert.Equal(t, driver.ReasonCrashed, result.Reason)
			assert.True(t, result.IsError)
			assert.Empty(t, result.Structured)
			assert.NotEmpty(t, result.Detail)
			assert.NotContains(t, result.Detail, "private")
		})
	}
}

func TestDriverRequiresBinding(t *testing.T) {
	s := testSpec()
	s.BindThread = func(context.Context, string) error { return context.Canceled }
	f := newServer(t, started, answer, completed)
	assert.Equal(t, driver.ReasonCrashed, f.run(t, s).Reason)
	assert.Len(t, f.requests(t), 3)
	assert.Empty(t, f.events)
}

func TestDriverRejectsBlockedWithoutQuestions(t *testing.T) {
	s := testSpec()
	s.OutputSchema = prompts.ReadinessSchema()
	f := newServer(t, started, strings.Replace(answer, `{\"ok\":true}`, `{\"status\":\"blocked\",\"questions\":[]}`, 1), completed)
	result := f.run(t, s)
	require.Equal(t, driver.ReasonCrashed, result.Reason)
	require.Empty(t, result.Structured)
}

func TestDriverDeclinesRequests(t *testing.T) {
	for _, method := range []string{"item/tool/requestUserInput", "item/commandExecution/requestApproval", "unknown"} {
		f := newServer(t, started, `{"id":"remote","method":"`+method+`","params":{}}`)
		f.script += record + emit(answer, completed)
		assert.Equal(t, driver.ReasonCrashed, f.run(t, testSpec()).Reason)

		requests := f.requests(t)
		require.Len(t, requests, 5)
		assert.Equal(t, "remote", requests[4]["id"])
		assert.Contains(t, requests[4], "error")
		assert.NotContains(t, requests[4], "result")
	}
}

func TestDriverResumeFailure(t *testing.T) {
	for _, tc := range []struct {
		reply, reason string
	}{
		{`{"id":2,"error":{"code":-32600,"message":"no rollout found for thread id saved"}}`, driver.ReasonResumeRefused},
		{`{"id":2,"error":{"code":-32600,"message":"no rollout found for thread id other"}}`, driver.ReasonCrashed},
		{`{"id":2,"error":{"code":-32600,"message":"no rollout found for thread id saved: private"}}`, driver.ReasonCrashed},
		{`{"id":2,"error":{"code":-32603,"message":"no rollout found for thread id saved"}}`, driver.ReasonCrashed},
		{strings.Replace(opened, "saved", "foreign", 1), driver.ReasonCrashed},
		{strings.ReplaceAll(opened, "cavu", "foreign"), driver.ReasonCrashed},
	} {
		f := newServer(t, started, answer, completed)
		f.script = strings.Replace(f.script, opened, tc.reply, 1)
		s := testSpec()
		s.ThreadID = "saved"
		result := f.run(t, s)
		assert.Equal(t, tc.reason, result.Reason)
		assert.NotContains(t, result.Detail, "private")
		assert.Len(t, f.requests(t), 3)
	}
}

func TestDriverRecoversBoundTurn(t *testing.T) {
	last := `{"id":3,"result":{"data":[{"id":"prior","itemsView":"full","status":"completed","items":[{"type":"userMessage","id":"u","clientId":"` + testMessage + `"},{"type":"agentMessage","id":"a","text":"{\"ok\":true}"}]}]}}`

	other := strings.Replace(last, testMessage, "previous", 1)
	interrupted := strings.Replace(other, "completed", "interrupted", 1)

	for _, tc := range []struct {
		name, history, reason string
		admitted, replay      bool
	}{
		{"answered", last, driver.ReasonDone, true, false},
		{"ambiguous", other, driver.ReasonRecovery, true, false},
		{"not sent", other, driver.ReasonDone, false, true},
		{"older interruption", interrupted, driver.ReasonDone, false, true},
		{"matching interruption", strings.Replace(last, "completed", "interrupted", 1), driver.ReasonTurnStopped, true, false},
		{"matching failure", strings.Replace(last, "completed", "failed", 1), driver.ReasonTurnStopped, true, false},
		{"unknown interrupted input", strings.Replace(interrupted, `,"clientId":"previous"`, "", 1), driver.ReasonRecovery, false, false},
		{"empty", `{"id":3,"result":{"data":[]}}`, driver.ReasonDone, false, true},
		{"invalid answer", strings.Replace(last, "true", "12", 1), driver.ReasonRecovery, true, false},
		{"incomplete", strings.Replace(last, "completed", "inProgress", 1), driver.ReasonRecovery, true, false},
		{"partial", strings.Replace(last, "full", "summary", 1), driver.ReasonRecovery, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newServer(t, tc.history)
			f.script += record + emit(`{"id":4,"result":{}}`) + record + emit(strings.Replace(started, `"id":3`, `"id":5`, 1), answer, completed)
			s := testSpec()
			s.Recover, s.RecoverAdmitted, s.ThreadID = true, tc.admitted, "saved"
			result := f.run(t, s)
			assert.Equal(t, tc.reason, result.Reason)
			requests := f.requests(t)
			require.GreaterOrEqual(t, len(requests), 4)
			assert.Equal(t, "thread/turns/list", requests[3]["method"])
			assert.Equal(t, object{"threadId": "saved", "limit": float64(1), "itemsView": "full", "sortDirection": "desc"}, requests[3]["params"])

			if tc.replay {
				require.Len(t, requests, 6)
				assert.Equal(t, "thread/inject_items", requests[4]["method"])
				assert.Equal(t, "turn/start", requests[5]["method"])
			} else {
				assert.Len(t, requests, 4)
			}
		})
	}
}

func TestDriverInterruptsTurn(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	f := newServer(t, started, usage)
	f.script += record + emit(`{"id":4,"result":{}}`)
	result, err := New("dev").Run(ctx, f, testSpec(), func(e driver.Event) {
		if e.Kind == driver.KindUsage {
			cancel()
		}
	})
	require.NoError(t, err)
	assert.Equal(t, driver.ReasonInterrupted, result.Reason)
	assert.Empty(t, result.Structured)
	assert.Len(t, result.Usage, 1)

	requests := f.requests(t)
	require.Len(t, requests, 5)
	assert.Equal(t, "turn/interrupt", requests[4]["method"])
	assert.Equal(t, object{"threadId": "saved", "turnId": "active"}, requests[4]["params"])
}

func TestDriverBlockedPipes(t *testing.T) {
	for _, reading := range []bool{true, false} {
		f := newServer(t)
		if !reading {
			f.script = strings.TrimSuffix(f.script, record)
		}

		f.script += "sleep 30\n"

		ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
		s := testSpec()
		s.Prompt = strings.Repeat("x", 1<<20)
		s.BindThread = func(context.Context, string) error {
			time.AfterFunc(150*time.Millisecond, cancel)

			return nil
		}
		start := time.Now()

		result, err := New("test").Run(ctx, f, s, func(driver.Event) {})

		cancel()
		require.NoError(t, err)
		assert.Equal(t, driver.ReasonInterrupted, result.Reason)
		assert.Less(t, time.Since(start), 5*time.Second)
	}
}

func TestDriverServiceErrors(t *testing.T) {
	for kind, want := range map[string]string{
		"usageLimitExceeded": driver.ReasonUsageLimit, "rateLimitExceeded": driver.ReasonEndpointFailed,
		"unauthorized": driver.ReasonRestricted, "modelNotFound": driver.ReasonUnsupported,
	} {
		f := newServer(t, started, `{"method":"error","params":{"threadId":"saved","turnId":"active","willRetry":false,"error":{"message":"private","codexErrorInfo":"`+kind+`"}}}`)
		result := f.run(t, testSpec())
		assert.Equal(t, want, result.Reason)
		assert.NotContains(t, result.Detail, "private")
	}
}

func TestDriverImageErrorAttribution(t *testing.T) {
	s := testSpec()
	s.Images = []driver.Image{{Type: "image/png", Data: []byte("abc")}}

	for _, tc := range []struct {
		kind, reason string
		image        bool
	}{
		{"badRequest", driver.ReasonUnsupported, true},
		{"modelNotFound", driver.ReasonUnsupported, false},
		{"other", driver.ReasonCrashed, false},
	} {
		r := session{spec: s, res: driver.Result{Reason: driver.ReasonCrashed}}
		err := r.failed(&turnError{CodexErrorInfo: json.RawMessage(`"` + tc.kind + `"`)})
		require.Error(t, err)
		assert.Equal(t, tc.reason, r.res.Reason)

		if tc.image {
			assert.ErrorIs(t, err, errImage)
		} else {
			assert.NotErrorIs(t, err, errImage)
		}
	}
}

func TestDriverFailureAfterAnswer(t *testing.T) {
	f := newServer(t, started, answer, completed)
	f.script += "exit 4\n"
	res := f.run(t, testSpec())
	assert.Equal(t, driver.ReasonCrashed, res.Reason)
	assert.Empty(t, res.Structured)
}

func TestDriverKeepsAnswerDuringCommandDrain(t *testing.T) {
	f := newServer(t, started,
		`{"method":"item/started","params":{"threadId":"saved","turnId":"active","item":{"type":"commandExecution","id":"cmd","command":"pwd"}}}`,
		strings.Replace(answer, `"type":"agentMessage"`, `"type":"agentMessage","phase":"final_answer"`, 1),
		`{"method":"item/completed","params":{"threadId":"saved","turnId":"active","item":{"type":"commandExecution","id":"cmd","exitCode":0}}}`, completed)
	result := f.run(t, testSpec())
	assert.Equal(t, driver.ReasonDone, result.Reason)
	assert.JSONEq(t, `{"ok":true}`, string(result.Structured))
}
