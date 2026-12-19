package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/driver"
	"github.com/mhersson/cavu/internal/proc"
	"github.com/mhersson/cavu/internal/proxy"
	"github.com/mhersson/cavu/internal/sandbox"
)

const (
	screenVerdict = `{"verdict":"pass","trigger":""}`
	screenItem    = `{"type":"message","id":"msg","role":"assistant","content":[{"type":"output_text","text":"{\"verdict\":\"pass\",\"trigger\":\"\"}"}]}`
	screenTool    = `{"type":"custom_tool_call","namespace":"functions","name":"exec","input":"private"}`
)

func screenEvent(kind, fields string) string {
	return "event: response." + kind + "\ndata: " + `{"type":"response.` + kind + `",` + fields + "}\n\n"
}

var (
	screenCreated  = screenEvent("created", `"response":{"id":"r","status":"in_progress"}`)
	screenMessage  = screenEvent("output_item.done", `"item":`+screenItem)
	screenComplete = screenEvent("completed", `"response":{"id":"r","status":"completed","usage":{"input_tokens":5,"output_tokens":3}}`)
)

type screenTarget struct {
	startErr      error
	commands      []proc.Command
	stdin         bytes.Buffer
	reply, script string
}

func (f *screenTarget) Start(ctx context.Context, cmd proc.Command) (proc.Process, error) {
	if f.startErr != nil {
		return nil, f.startErr
	}

	f.commands = append(f.commands, cmd)
	_, _ = io.WriteString(cmd.Stdout, f.reply)

	if f.script == "" {
		return proc.Local{}.Start(ctx, proc.Command{Argv: []string{"cat"}, Stdout: &f.stdin})
	}

	return proc.Local{}.Start(ctx, proc.Command{Argv: []string{"sh", "-c", f.script}})
}

func screenSpec() driver.Spec {
	s := stageSpec()
	s.SessionID, s.MaxTurns, s.NoTools = testSession, 1, true
	s.Effort = "high"

	return s
}

func TestScreenUsesOnePrivateRequest(t *testing.T) {
	s := screenSpec()
	s.Env, s.ProjectEnv = []string{"TEST=private"}, map[string]string{"TEST": "private"}
	s.Auth.Connection = "private"
	s.Images = []driver.Image{{Type: "image/png", Data: []byte("abc")}, {Type: "image/gif", Data: []byte("def")}}
	f := &screenTarget{reply: screenVerdict}

	var events []driver.Event

	dr, err := New("test").Run(t.Context(), f, s, func(e driver.Event) { events = append(events, e) })
	require.NoError(t, err)
	assert.Equal(t, driver.ReasonDone, dr.Reason)
	assert.JSONEq(t, screenVerdict, dr.Text)
	assert.Empty(t, dr.Usage)
	assert.Empty(t, dr.Structured)
	assert.Equal(t, []driver.Event{{Kind: driver.KindStarted, Model: s.Model, SessionID: s.SessionID, Version: Version}}, events)
	require.Len(t, f.commands, 1)
	cmd := f.commands[0]
	assert.Equal(t, []string{"/usr/local/bin/cavu", ScreenHelper}, cmd.Argv)
	assert.Empty(t, cmd.Env)
	assert.Empty(t, cmd.Files)
	assert.Empty(t, cmd.Feed)
	assert.NotContains(t, f.stdin.String(), "private")
	assert.NotContains(t, f.stdin.String(), s.InstanceInstructions)

	for _, answer := range []string{screenMessage, screenEvent("output_item.done", `"item":`+screenTool) + screenMessage} {
		var (
			requests int
			metered  []proxy.Usage
			out      bytes.Buffer
		)

		p := samplePolicy()
		p.Screen, p.StandIn, p.Model = true, s.Auth.Token, s.Model
		route := routeFor(t, p, func(_ context.Context, seq int) proxy.Authorization {
			require.Equal(t, 1, seq)

			return proxy.Authorization{Token: "provider-key"}
		}, func(r *http.Request) (*http.Response, error) {
			requests++

			assert.Equal(t, "Bearer provider-key", r.Header.Get("Authorization"))

			data, err := io.ReadAll(r.Body)
			require.NoError(t, err)
			assert.JSONEq(t, `{"model":"selected","reasoning":{"effort":"high"},"stream":true,"store":false,"tool_choice":"none","input":[
				{"type":"message","role":"developer","content":[{"type":"input_text","text":"task-marker"}]},
				{"type":"message","role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,YWJj"},{"type":"input_image","image_url":"data:image/gif;base64,ZGVm"},{"type":"input_text","text":"prompt-marker"}]}
			]}`, string(data))

			return streamReply(screenCreated + answer + screenComplete), nil
		})
		route.usage = func(u proxy.Usage) { metered = append(metered, u) }
		bridge := inferenceTransport(func(r *http.Request) (*http.Response, error) {
			_, bounded := r.Context().Deadline()
			assert.True(t, bounded)
			assert.Equal(t, http.MethodPost, r.Method)
			assert.Equal(t, sandbox.BridgeURL+"/v1/responses", r.URL.String())
			assert.Equal(t, "Bearer "+s.Auth.Token, r.Header.Get("Authorization"))

			rec := httptest.NewRecorder()
			r.RequestURI = r.URL.RequestURI()
			r.URL.Scheme, r.URL.Host = "", ""
			route.ServeHTTP(rec, r)

			return rec.Result(), nil
		})
		err := serveScreen(t.Context(), bytes.NewReader(f.stdin.Bytes()), &out, bridge)
		require.Equal(t, 1, requests)
		assert.Equal(t, []proxy.Usage{{Model: s.Model, Input: 5, Output: 3}}, metered)

		if answer == screenMessage {
			require.NoError(t, err)
			assert.JSONEq(t, screenVerdict, out.String())
		} else {
			require.ErrorIs(t, err, errScreen)
			assert.Empty(t, out.Bytes())
		}
	}
}

func TestScreenRejectsInvalidSpec(t *testing.T) {
	for _, change := range []func(*driver.Spec){
		func(s *driver.Spec) { s.Auth.BaseURL = "https://untrusted.invalid" },
		func(s *driver.Spec) { s.Auth.Token = "credential" },
		func(s *driver.Spec) { s.Auth.Mode = "key" },
		func(s *driver.Spec) { s.WebTools = true },
		func(s *driver.Spec) { s.Instructions = "" },
		func(s *driver.Spec) { s.MaxTurns = 2 },
		func(s *driver.Spec) { s.Resume, s.SessionID = s.SessionID, "" },
		func(s *driver.Spec) { s.ThreadID = "previous" },
		func(s *driver.Spec) { s.Images = []driver.Image{{Type: "text/plain", Data: []byte("abc")}} },
	} {
		s := screenSpec()
		change(&s)

		f := &screenTarget{}
		_, err := New("test").Run(t.Context(), f, s, func(driver.Event) {})
		require.Error(t, err)
		require.Empty(t, f.commands)
	}
}

func TestScreenIgnoresFailedOrInterruptedHelper(t *testing.T) {
	for _, tc := range []struct{ script, reply, reason string }{
		{"cat >/dev/null; echo private >&2; exit 1", screenVerdict, driver.ReasonCrashed},
		{"", "", driver.ReasonCrashed},
		{"", strings.Repeat("x", screenAnswerLimit+1), driver.ReasonCrashed},
		{"sleep 30", screenVerdict, driver.ReasonInterrupted},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		f := &screenTarget{reply: tc.reply, script: tc.script}
		dr, err := New("test").Run(ctx, f, screenSpec(), func(driver.Event) {
			if tc.reason == driver.ReasonInterrupted {
				cancel()
			}
		})

		cancel()
		require.NoError(t, err)
		assert.Equal(t, tc.reason, dr.Reason)
		assert.True(t, dr.IsError)
		assert.Empty(t, dr.Text)
		assert.NotContains(t, dr.Detail, "private")
	}
}

func TestScreenRefusesUnsafeOrIncompleteAnswers(t *testing.T) {
	full := screenEvent("completed", `"response":{"id":"r","status":"completed","output":[{"type":"reasoning"},`+screenItem+`]}`)

	reasoning := screenEvent("output_item.done", `"item":{"type":"reasoning"}`)
	for _, stream := range []string{full, screenCreated + reasoning + screenMessage + full, screenCreated + screenMessage + screenComplete} {
		require.JSONEq(t, screenVerdict, screenAnswer(strings.NewReader(stream)))
	}

	valid := screenMessage + screenComplete
	for name, stream := range map[string]string{
		"tool":               screenEvent("output_item.added", `"item":`+screenTool) + valid,
		"terminal tool":      strings.Replace(full, screenItem, screenTool+","+screenItem, 1),
		"refusal":            strings.Replace(valid, "output_text", "refusal", 1),
		"refusal delta":      screenEvent("refusal.delta", `"delta":"private"`) + valid,
		"other role":         strings.Replace(valid, "assistant", "user", 1),
		"commentary":         strings.Replace(valid, `"role":`, `"phase":"commentary","role":`, 1),
		"no status":          screenMessage,
		"failed":             strings.Replace(valid, `"status":"completed"`, `"status":"failed"`, 1),
		"incomplete":         strings.Replace(valid, `"role":`, `"status":"incomplete","role":`, 1),
		"other response":     screenCreated + strings.Replace(valid, `"id":"r"`, `"id":"other"`, 1),
		"delta only":         screenEvent("output_text.delta", `"delta":"private"`) + screenComplete,
		"conflict":           screenMessage + strings.Replace(full, "pass", "flag", 1),
		"ambiguous":          screenMessage + valid,
		"duplicate field":    strings.Replace(valid, `"role":`, `"role":"user","role":`, 1),
		"multiple terminals": valid + screenComplete,
		"too long":           strings.Replace(valid, "pass", strings.Repeat("x", screenAnswerLimit), 1),
		"broken event":       strings.Replace(valid, `"item":`, "", 1),
		"truncated":          strings.TrimSuffix(valid, "\n"),
	} {
		t.Run(name, func(t *testing.T) { assert.Empty(t, screenAnswer(strings.NewReader(stream))) })
	}
}

func TestScreenSuppressesServiceErrors(t *testing.T) {
	token := proxy.NewStandIn()
	input, err := json.Marshal(screenRequest{Version: Version, StandIn: token, Model: "test", Instructions: "test", Prompt: "test"})
	require.NoError(t, err)

	for _, status := range []int{0, 200, 307, 429} {
		var (
			requests int
			out      bytes.Buffer
		)

		err := serveScreen(t.Context(), bytes.NewReader(input), &out, inferenceTransport(func(*http.Request) (*http.Response, error) {
			requests++

			if status == 0 {
				return nil, errors.New("private")
			}

			res := streamReply(strings.Replace(screenMessage, "pass", token, 1) + screenComplete)
			res.StatusCode = status
			res.Header.Set("Location", "https://untrusted.invalid")

			return res, nil
		}))
		require.ErrorIs(t, err, errScreen)
		assert.Equal(t, 1, requests)
		assert.Empty(t, out.Bytes())
	}
}

func TestScreenStartFailure(t *testing.T) {
	f := &screenTarget{startErr: errors.New("private")}
	_, err := New("test").Run(t.Context(), f, screenSpec(), func(driver.Event) { t.Fatal("unexpected event") })
	require.Error(t, err)
	assert.NotContains(t, err.Error(), "private")
}

func TestScreenTerminalWithoutRepeatedOutput(t *testing.T) {
	queued := screenEvent("queued", `"response":{"id":"r","status":"queued"}`)
	for _, output := range []string{"[]", "null"} {
		end := screenEvent("completed", `"response":{"id":"r","status":"completed","output":`+output+`}`)
		require.JSONEq(t, screenVerdict, screenAnswer(strings.NewReader(queued+screenMessage+end)))
		require.Empty(t, screenAnswer(strings.NewReader(queued+end)))
		require.Empty(t, screenAnswer(strings.NewReader(queued+screenMessage+screenEvent("output_item.done", `"item":`+screenTool)+end)))
	}
}
