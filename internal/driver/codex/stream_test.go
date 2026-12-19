package codex

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/iotest"

	"github.com/stretchr/testify/require"

	"github.com/mhersson/cavu/internal/proxy"
)

func TestInferenceStreamMetadata(t *testing.T) {
	for _, kind := range []string{"codex.rate_limits", "codex.response.metadata", "response.metadata", "keepalive", "ping"} {
		t.Run(kind, func(t *testing.T) {
			meta := "event: " + kind + "\ndata: " + `{"type":"` + kind + `","rate_limits":{"limit_reached":true},"headers":{"x-private":"hidden"}}` + "\n\n"
			body := meta + screenCreated + "data: \r\n\r\n" + screenMessage + meta + screenComplete
			h := routeFor(t, samplePolicy(), func(context.Context, int) proxy.Authorization {
				return proxy.Authorization{Token: "private-token"}
			}, func(*http.Request) (*http.Response, error) {
				return streamReply(body), nil
			})

			var usage []proxy.Usage

			h.usage = func(u proxy.Usage) { usage = append(usage, u) }
			h.failure = func(reason string, d proxy.Diagnostic) { t.Errorf("unexpected failure %s: %+v", reason, d) }

			w := httptest.NewRecorder()
			h.ServeHTTP(w, inferenceRequest(t, requestBody))
			require.Equal(t, http.StatusOK, w.Code)
			require.Equal(t, screenCreated+screenMessage+screenComplete, w.Body.String())
			require.JSONEq(t, screenVerdict, screenAnswer(w.Body))
			require.Equal(t, []proxy.Usage{{Model: "my-model", Input: 5, Output: 3}}, usage)
		})
	}
}

func TestInferenceStreamDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		event, want, code string
	}{
		{`{"type":"codex.rate_limits","error":{"code":"subscription_sharing_usage_limit_exceeded"}}`, proxy.UsageLimit, "subscription_sharing_usage_limit_exceeded"},
		{`{"type":"response.metadata","response":{"status":"failed","error":{"code":"token_revoked"}}}`, proxy.RejectedToken, "token_revoked"},
		{`{"type":"error","code":"private_error","message":"private"}`, proxy.Unavailable, "stream_error"},
		{`{"type":"response.failed","response":{"error":{"code":"private"}}}`, proxy.Unavailable, "response_failed"},
		{`{"type":"response.incomplete"}`, proxy.Unavailable, "response_incomplete"},
		{`{"type":"private.event"}`, proxy.Unavailable, "unexpected_stream_event"},
		{`{"type":"response.completed","response":{"status":"in_progress"}}`, proxy.Unavailable, "invalid_completion"},
		{`{"type":"codex.rate_limits"}`, proxy.Unavailable, "stream_ended_early"},
		{`{"type":"response.output_text.delta","delta":"private-token"}`, proxy.Unavailable, "filtered_stream_event"},
		{`{"type":"private"`, proxy.Unavailable, "invalid_stream_event"},
		{"[DONE]", proxy.Unavailable, "stream_ended_early"},
		{strings.Repeat("x", eventLimit), proxy.Unavailable, "stream_event_too_large"},
	} {
		t.Run(tc.code, func(t *testing.T) {
			h := routeFor(t, samplePolicy(), func(context.Context, int) proxy.Authorization {
				return proxy.Authorization{Token: "private-token"}
			}, func(*http.Request) (*http.Response, error) {
				return streamReply(screenCreated + "data: " + tc.event + "\n\n"), nil
			})

			var got proxy.Diagnostic

			h.failure = func(reason string, d proxy.Diagnostic) {
				require.Equal(t, tc.want, reason)

				got = d
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, inferenceRequest(t, requestBody))
			require.Equal(t, proxy.Diagnostic{Status: 200, Code: tc.code}, got)
			require.Equal(t, screenCreated, w.Body.String())
		})
	}
}

func TestInferenceResponseDiagnostics(t *testing.T) {
	for code, change := range map[string]func(*http.Response){
		"unexpected_content_type":     func(r *http.Response) { r.Header.Set("Content-Type", "text/plain") },
		"unexpected_content_encoding": func(r *http.Response) { r.Header["Content-Encoding"] = []string{"identity", "gzip"} },
		"stream_read_failed":          func(r *http.Response) { r.Body = io.NopCloser(iotest.ErrReader(io.ErrUnexpectedEOF)) },
	} {
		t.Run(code, func(t *testing.T) {
			h := routeFor(t, samplePolicy(), func(context.Context, int) proxy.Authorization {
				return proxy.Authorization{Token: "private-token"}
			}, func(*http.Request) (*http.Response, error) {
				r := streamReply("hidden")
				change(r)

				return r, nil
			})

			var got proxy.Diagnostic

			h.failure = func(reason string, d proxy.Diagnostic) {
				require.Equal(t, proxy.Unavailable, reason)

				got = d
			}
			w := httptest.NewRecorder()
			h.ServeHTTP(w, inferenceRequest(t, requestBody))
			require.Equal(t, http.StatusBadGateway, w.Code)
			require.Empty(t, w.Body.String())
			require.Equal(t, proxy.Diagnostic{Status: 200, Code: code}, got)
		})
	}
}
