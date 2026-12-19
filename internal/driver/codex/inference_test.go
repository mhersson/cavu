package codex

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mhersson/cavu/internal/proxy"
	"github.com/stretchr/testify/require"
)

const (
	requestBody = `{"model":"my-model","store":false,"stream":true,"input":"hello"}`
	terminal    = "data: " + `{"type":"response.completed","response":{"status":"completed","usage":{"input_tokens":100,"input_tokens_details":{"cached_tokens":70},"output_tokens":12}}}` + "\n\n"
)

type inferenceTransport func(*http.Request) (*http.Response, error)

func (f inferenceTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func samplePolicy() proxy.Policy {
	return proxy.Policy{ID: "invocation", StandIn: "stand-in", Model: "my-model", Limit: 1, Deadline: time.Now().Add(time.Minute)}
}

func inferenceRequest(t *testing.T, body string) *http.Request {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/responses", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer stand-in")

	return req
}

func streamReply(data string) *http.Response {
	return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"text/event-stream"}}, Body: io.NopCloser(strings.NewReader(data))}
}

func validatedBody(r io.Reader, p proxy.Policy) []byte {
	body, _ := validateRequest(r, p)

	return body
}

func routeFor(t *testing.T, p proxy.Policy, allow proxy.Authorize, transport inferenceTransport) *inferenceRoute {
	t.Helper()

	h, err := Inference(p, allow, nil, nil)
	require.NoError(t, err)

	r := h.(*inferenceRoute)
	r.transport = transport

	return r
}

func TestInferencePolicy(t *testing.T) {
	deny := func(context.Context, int) proxy.Authorization { return proxy.Authorization{Failure: proxy.Revoked} }

	for _, change := range []func(*proxy.Policy){
		func(p *proxy.Policy) { p.StandIn = "" },
		func(p *proxy.Policy) { p.ID = "" },
		func(p *proxy.Policy) { p.Model = "" },
		func(p *proxy.Policy) { p.Limit = 0 },
		func(p *proxy.Policy) { p.Deadline = time.Time{} },
		func(p *proxy.Policy) { p.Screen, p.WebTools = true, true },
		func(p *proxy.Policy) { p.Screen, p.Limit = true, 2 },
	} {
		p := samplePolicy()
		change(&p)
		_, err := Inference(p, deny, nil, nil)
		require.Error(t, err)
	}

	_, err := Inference(samplePolicy(), nil, nil, nil)
	require.Error(t, err)

	for _, host := range []string{"api.openai.com", "auth.openai.com", "chatgpt.com", "chatgpt.com.openai.com"} {
		require.True(t, BlockHost(host))
	}

	for _, host := range []string{"example.org", "allowedopenai.com", "api.openai.com.example"} {
		require.False(t, BlockHost(host))
	}
}

func TestInferenceRejectsBeforeAuthorization(t *testing.T) {
	h := routeFor(t, samplePolicy(), func(context.Context, int) proxy.Authorization {
		t.Fatal("unvalidated request")

		return proxy.Authorization{}
	}, nil)
	for _, path := range []string{"/v1/responses/", "/v1/responses?", "/v1/responses?q", "/v1/%72esponses", "//v1/responses", "/v1/responses/compact", "/v1/models", "/oauth/token", "https://example.org/v1/responses"} {
		req := httptest.NewRequestWithContext(t.Context(), "POST", path, strings.NewReader(requestBody))
		req.Header.Set("Authorization", "Bearer stand-in")

		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		require.Equal(t, http.StatusNotFound, w.Code, path)
	}

	for _, change := range []func(*http.Request){
		func(r *http.Request) { r.Method = "GET" },
		func(r *http.Request) { r.Header.Add("Upgrade", "websocket") },
		func(r *http.Request) { r.Header.Set("Connection", "keep-alive, Upgrade") },
		func(r *http.Request) { r.Header.Set("Content-Encoding", "gzip") },
		func(r *http.Request) { r.Header.Del("Authorization") },
		func(r *http.Request) { r.Header.Set("Authorization", "Bearer old-stand-in") },
		func(r *http.Request) { r.Header.Add("Authorization", "Bearer extra") },
		func(r *http.Request) { r.ContentLength = requestLimit + 1 },
		func(r *http.Request) { r.Trailer = http.Header{"Authorization": {"Bearer supplementary"}} },
	} {
		req := inferenceRequest(t, requestBody)
		change(req)

		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		require.GreaterOrEqual(t, w.Code, 400)
	}

	for _, bad := range []string{
		"{}", requestBody + requestBody, requestBody + "bad",
		`{"model":"my-model","stream":true,"input":"ok"}`, `{"model":"my-model","store":false,"input":"hi"}`,
		strings.Replace(requestBody, "my-model", "other", 1),
		strings.Replace(requestBody, "false", "true", 1),
		strings.Replace(requestBody, "true", "false", 1),
		strings.Replace(requestBody, `"hello"`, `[{"type":"computer_call"}]`, 1),
		strings.Replace(requestBody, `"hello"`, `[{"type":"message","content":[{"type":"input_image","image_url":"https://remote.invalid"}],"role":"user"}]`, 1),
		strings.Replace(requestBody, `"hello"`, `[{"type":"custom_tool_call","namespace":"functions","name":"spawn_agent"}]`, 1),
		strings.Replace(requestBody, `"hello"`, `[{"type":"additional_tools","tools":[{"type":"web_search"}]}]`, 1),
		strings.Replace(requestBody, `"hello"`, `[{"type":"additional_tools","tools":[{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"},{"type":"function","name":"spawn_agent"}]}]}]`, 1),
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, inferenceRequest(t, bad))
		require.Equal(t, http.StatusBadRequest, w.Code, bad)
	}

	for _, field := range []string{
		`"background":true`, `"service_tier":"priority"`, `"previous_response_id":"foreign"`, `"store":false`, `"Store":false`,
		`"mod\u0065l":"my-model"`, `"tool_choice":"required"`, `"tools":[{"type":"file_search"}]`, `"tools":[{"type":"web_search"}]`,
		`"text":{"format":null,"format":"hidden"}`, `"text":` + strings.Repeat("[", 132) + strings.Repeat("]", 132),
	} {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, inferenceRequest(t, "{"+field+","+requestBody[1:]))
		require.Equal(t, http.StatusBadRequest, w.Code, field)
	}

	h.policy.Deadline = time.Now().Add(-time.Second)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, inferenceRequest(t, requestBody))
	require.Equal(t, http.StatusForbidden, w.Code)
}

func TestLocalRequestRefusal(t *testing.T) {
	for _, tc := range []struct{ item, code string }{
		{`{"type":"private-field"}`, "local_input_type"},
		{`{"type":"custom_tool_call","name":"private-tool"}`, "local_tool_call"},
		{`{"type":"custom_tool_call_output","output":[{"type":"private-field"}]}`, "local_tool_output"},
		{`{"type":"message","role":"user","content":[{"type":"input_image","image_url":"https://remote.invalid"}]}`, "local_message"},
	} {
		h := routeFor(t, samplePolicy(), func(context.Context, int) proxy.Authorization {
			t.Fatal("unexpected admission")

			return proxy.Authorization{}
		}, nil)

		var got proxy.Diagnostic

		h.failure = func(reason string, d proxy.Diagnostic) {
			require.Equal(t, proxy.InvalidRequest, reason)

			got = d
		}
		input := `[{"role":"user","content":"private"},` + tc.item + `]`
		w := httptest.NewRecorder()
		h.ServeHTTP(w, inferenceRequest(t, strings.Replace(requestBody, `"hello"`, input, 1)))
		require.Equal(t, http.StatusBadRequest, w.Code)
		require.Empty(t, w.Body.String())
		require.Equal(t, proxy.Diagnostic{Code: tc.code, Param: "input[1]"}, got)
	}
}

func TestInferenceToolPolicy(t *testing.T) {
	local := strings.Replace(requestBody, `"hello"`, `[{"type":"additional_tools","tools":[{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"}]}]},{"type":"message","role":"user","content":[{"type":"input_text","text":"hi"}]}]`, 1)
	web := `{"tools":[{"type":"web_search"}],` + requestBody[1:]
	p := samplePolicy()
	require.NotNil(t, validatedBody(strings.NewReader(local), p))
	require.Nil(t, validatedBody(strings.NewReader(web), p))
	p.WebTools = true
	require.NotNil(t, validatedBody(strings.NewReader(web), p))
	require.Nil(t, validatedBody(strings.NewReader(strings.Replace(web, "web_search", "image_generation", 1)), p))
	p.Screen, p.WebTools = true, false
	require.Nil(t, validatedBody(strings.NewReader(local), p))
	require.Nil(t, validatedBody(strings.NewReader(web), p))

	screen := strings.Replace(requestBody, `"hello"`, `[{"role":"user","content":[{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]}]`, 1)
	require.NotNil(t, validatedBody(strings.NewReader(screen), p))
}

func TestInferenceForwardsOnlyFreshHeaders(t *testing.T) {
	p := samplePolicy()
	p.Limit = 2

	var count int

	h := routeFor(t, p, func(_ context.Context, n int) proxy.Authorization {
		count++
		require.Equal(t, count, n)

		return proxy.Authorization{Token: "private-credential-" + strconv.Itoa(n)}
	}, func(r *http.Request) (*http.Response, error) {
		require.Equal(t, "https://api.openai.com/v1/responses", r.URL.String())
		require.Equal(t, "POST", r.Method)
		require.Nil(t, r.GetBody)
		require.Equal(t, http.Header{
			"Authorization":   {"Bearer private-credential-" + strconv.Itoa(count)},
			"Accept-Encoding": {"identity"},
			"Accept":          {"text/event-stream"}, "Content-Type": {"application/json"}, "User-Agent": {"CAVU"},
		}, r.Header)

		var sent map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&sent))
		require.NotContains(t, sent, "client_metadata")
		require.Equal(t, "my-model", sent["model"])

		res := streamReply(": heartbeat\r\n\r\ndata: {\"type\":\r\ndata: \"response.created\"}\r\n\r\n" + terminal + terminal)
		res.Header.Set("Set-Cookie", "private-credential-1")
		res.Header.Set("X-Secret", "private")
		res.Header.Set("Content-Encoding", "identity")

		return res, nil
	})

	var usage []proxy.Usage

	h.usage = func(u proxy.Usage) { usage = append(usage, u) }
	h.failure = func(reason string, _ proxy.Diagnostic) { t.Fatalf("unexpected failure %q", reason) }

	for range 2 {
		req := inferenceRequest(t, `{"client_metadata":{"host":"private"},`+requestBody[1:])

		req.Host = "gateway.invalid"
		for _, name := range []string{"Cookie", "X-API-Key", "X-Forwarded-For", "OpenAI-Organization", "OpenAI-Project", "OpenAI-Beta", "Idempotency-Key", "Proxy-Authorization", "User-Agent"} {
			req.Header.Set(name, "untrusted")
		}

		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		require.Equal(t, 200, w.Code)
		require.Empty(t, w.Header().Get("Set-Cookie"))
		require.Empty(t, w.Header().Get("X-Secret"))
		require.NotContains(t, w.Body.String(), "private")
		require.Contains(t, w.Body.String(), `"response.created"`)
		require.Equal(t, 1, strings.Count(w.Body.String(), `"response.completed"`))
	}

	require.Len(t, usage, 2)

	for _, u := range usage {
		require.Equal(t, proxy.Usage{Model: p.Model, Input: 30, Output: 12, CacheRead: 70}, u)
	}
}

func TestInferenceLastAnswer(t *testing.T) {
	var (
		admitted atomic.Int32
		forwards atomic.Int32
	)

	entered := make(chan struct{})
	release := make(chan struct{})

	h := routeFor(t, samplePolicy(), func(context.Context, int) proxy.Authorization {
		admitted.Add(1)

		return proxy.Authorization{Token: "private-token"}
	}, func(r *http.Request) (*http.Response, error) {
		if forwards.Add(1) == 1 {
			close(entered)

			select {
			case <-release:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
		}

		return streamReply(terminal), nil
	})
	events := make(chan string, 3)
	h.usage = func(proxy.Usage) { events <- "usage" }
	h.failure = func(reason string, _ proxy.Diagnostic) { events <- reason }

	done := make(chan int, 2)

	for i := range 2 {
		req := inferenceRequest(t, requestBody)

		go func() {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, req)

			done <- w.Code
		}()

		if i == 0 {
			select {
			case <-entered:
			case <-time.After(time.Second):
				t.Fatal("upstream not reached")
			}
		}
	}

	assertQueued := func() bool { return len(h.queue) == 2 }
	require.Eventually(t, assertQueued, time.Second, time.Millisecond)
	require.Empty(t, events)
	close(release)
	require.ElementsMatch(t, []int{200, 429}, []int{<-done, <-done})
	require.Equal(t, int32(1), admitted.Load())
	require.Equal(t, int32(1), forwards.Load())
	require.Len(t, events, 2)
	require.Equal(t, "usage", <-events)
	require.Equal(t, proxy.LimitReached, <-events)
}

func TestInferenceDenialsAndDisconnect(t *testing.T) {
	for _, failure := range []string{proxy.Revoked, proxy.LimitReached, proxy.Reconnect, "", "private-failure"} {
		h := routeFor(t, samplePolicy(), func(context.Context, int) proxy.Authorization {
			return proxy.Authorization{Failure: failure}
		}, nil)

		var got string

		h.failure = func(reason string, _ proxy.Diagnostic) { got = reason }
		w := httptest.NewRecorder()
		h.ServeHTTP(w, inferenceRequest(t, requestBody))
		require.GreaterOrEqual(t, w.Code, 400)
		require.NotEmpty(t, got)
		require.NotContains(t, got, "private")
	}

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	h := routeFor(t, samplePolicy(), func(context.Context, int) proxy.Authorization {
		cancel()

		return proxy.Authorization{Token: "private-token"}
	}, nil)
	w := httptest.NewRecorder()
	h.ServeHTTP(w, inferenceRequest(t, requestBody).WithContext(ctx))
	require.Equal(t, http.StatusForbidden, w.Code)
}

func TestInferenceUpstreamFailures(t *testing.T) {
	for _, tc := range []struct {
		status           int
		kind, data, want string
	}{
		{0, "", "", proxy.Unavailable},
		{307, "", "private-token", proxy.Unavailable},
		{401, "", "private-token", proxy.Reconnect},
		{403, "", "private-token", proxy.Restricted},
		{503, "", `{"error":{"code":"token_revoked"}}`, proxy.Unavailable},
		{503, "", `{"error":{"code":"subscription_sharing_usage_limit_exceeded"}}`, proxy.Unavailable},
		{429, "", `{"error":{"code":"usage_limit_reached","message":"hidden-message"}}`, proxy.UsageLimit},
		{429, "", `{"error":{"message":"subscription_sharing_usage_limit_exceeded"}}`, proxy.Throttled},
		{429, "", `{"error":{"code":null,"code":"usage_limit_reached"}}`, proxy.Throttled},
		{429, "", "hidden-message", proxy.Throttled},
		{200, "application/json", "private-token", proxy.Unavailable},
		{200, "text/event-stream", `data: {"type":"error","message":"hidden-message"}`, proxy.Unavailable},
		{200, "text/event-stream", `data: {"type":"error","status":429,"message":"hidden-message"}`, proxy.Throttled},
		{200, "text/event-stream", `data: {"type":"error","code":"model_not_found"}`, proxy.InvalidRequest},
		{200, "text/event-stream", `data: {"type":"error","error":{"code":"invalid_json_schema"}}`, proxy.InvalidRequest},
		{200, "text/event-stream", `data: {"type":"response.failed","response":{"error":{"code":"usage_limit_reached","message":"hidden-message"}}}`, proxy.UsageLimit},
		{200, "text/event-stream", `data: {"type":"response.completed","response":{"status":"failed"}}`, proxy.Unavailable},
		{200, "text/event-stream", `data: {"type":"response.output_text.delta","delta":"private-token"}`, proxy.Unavailable},
		{200, "text/event-stream", "data: {}", proxy.Unavailable},
		{200, "text/event-stream", "data: " + strings.Repeat("z", eventLimit), proxy.Unavailable},
	} {
		forwards := 0
		h := routeFor(t, samplePolicy(), func(context.Context, int) proxy.Authorization {
			return proxy.Authorization{Token: "private-token"}
		}, func(*http.Request) (*http.Response, error) {
			forwards++

			if tc.status == 0 {
				return nil, errors.New("private-token")
			}

			res := streamReply(tc.data + "\n\n")
			res.StatusCode = tc.status
			res.Header.Set("Location", "https://forbidden.invalid/")
			res.Header.Set("Content-Type", tc.kind)

			return res, nil
		})

		var got string

		h.failure = func(reason string, _ proxy.Diagnostic) { got = reason }
		w := httptest.NewRecorder()
		h.ServeHTTP(w, inferenceRequest(t, requestBody))
		require.Equal(t, 1, forwards)
		require.Equal(t, tc.want, got)
		require.Empty(t, w.Header().Get("Location"))
		require.NotContains(t, w.Body.String(), "private-token")
		require.NotContains(t, w.Body.String(), "hidden-message")
	}
}

func TestInferenceStructuredFailures(t *testing.T) {
	reset := time.Now().UTC().Truncate(time.Second).Add(time.Hour)

	for _, tc := range []struct {
		status     int
		code, want string
	}{
		{403, "subscription_sharing_user_not_eligible", proxy.Restricted},
		{403, "chatpass_v2_scope_not_authorized", proxy.Restricted},
		{403, "chatpass_v2_invalid_authorization_context", proxy.Restricted},
		{429, "subscription_sharing_usage_limit_exceeded", proxy.UsageLimit},
		{429, "rate_limit_exceeded", proxy.Throttled},
		{503, "subscription_sharing_usage_unavailable", proxy.Unavailable},
		{503, "subscription_sharing_user_unavailable", proxy.Unavailable},
		{400, "subscription_sharing_unsupported_capability", proxy.InvalidRequest},
		{403, "subscription_sharing_route_not_supported", proxy.InvalidRequest},
		{404, "model_not_found", proxy.InvalidRequest},
		{401, "subscription_sharing_invalid_user", proxy.Reconnect},
		{401, "token_revoked", proxy.RejectedToken},
	} {
		t.Run(tc.code, func(t *testing.T) {
			for _, status := range []int{tc.status, http.StatusOK} {
				fields := `{"code":"` + tc.code + `","message":"private-token","param":"tools[0].type","resets_at":` + strconv.FormatInt(reset.Unix(), 10) + `}`

				body := `{"error":` + fields + `}`
				if status == http.StatusOK {
					body = screenCreated + screenEvent("failed", `"response":`+body) + terminal
				}

				p := samplePolicy()
				p.Limit = 2
				calls, reports := 0, 0
				h := routeFor(t, p, func(context.Context, int) proxy.Authorization {
					calls++

					return proxy.Authorization{Token: "private-token"}
				}, func(*http.Request) (*http.Response, error) {
					res := streamReply(body)
					res.StatusCode = status
					res.Header.Set("X-Request-Id", "req_123")

					return res, nil
				})

				h.failure = func(reason string, d proxy.Diagnostic) {
					reports++

					require.Equal(t, tc.want, reason)

					want := proxy.Diagnostic{Status: status, Code: tc.code, Param: "tools[0].type", RequestID: "req_123"}
					if reason == proxy.UsageLimit {
						want.ResetsAt = reset
					}

					require.Equal(t, want, d)
				}
				w := httptest.NewRecorder()
				h.ServeHTTP(w, inferenceRequest(t, requestBody))
				require.Empty(t, w.Header().Get("X-Request-Id"))

				if status == http.StatusOK {
					require.Equal(t, screenCreated, w.Body.String())
				} else {
					require.Empty(t, w.Body.String())
				}

				h.ServeHTTP(httptest.NewRecorder(), inferenceRequest(t, requestBody))
				require.Equal(t, 1, calls)
				require.Equal(t, 1, reports)
			}
		})
	}
}

func TestInferenceDiagnosticDoesNotEcho(t *testing.T) {
	h := routeFor(t, samplePolicy(), func(context.Context, int) proxy.Authorization {
		return proxy.Authorization{Token: "req_private"}
	}, func(*http.Request) (*http.Response, error) {
		res := streamReply(`{"error":{"code":"req_private","param":"text.format.schema.private","message":"req_private"}}`)
		res.StatusCode = http.StatusBadRequest
		res.Header.Set("X-Request-Id", "req_private")

		return res, nil
	})

	var got proxy.Diagnostic

	h.failure = func(reason string, d proxy.Diagnostic) {
		require.Equal(t, proxy.InvalidRequest, reason)

		got = d
	}
	h.ServeHTTP(httptest.NewRecorder(), inferenceRequest(t, requestBody))
	require.Equal(t, proxy.Diagnostic{Status: 400}, got)
}

func TestInferenceFailedStreamUsage(t *testing.T) {
	for _, kind := range []string{"failed", "incomplete"} {
		for _, tc := range []struct {
			usage string
			valid bool
		}{
			{`{"input_tokens":15,"input_tokens_details":{"cached_tokens":8},"output_tokens":2}`, true},
			{`{"input_tokens":1,"input_tokens_details":{"cached_tokens":2},"output_tokens":1}`, false},
			{`{"input_tokens":2,"output_tokens":-1}`, false},
			{`{"input_tokens":1,"output_tokens":9223372036854775807}`, false},
			{`{"input_tokens":2}`, false},
			{`{"input_tokens":2,"output_tokens":"bad"}`, false},
		} {
			h := routeFor(t, samplePolicy(), func(context.Context, int) proxy.Authorization {
				return proxy.Authorization{Token: "private-token"}
			}, func(*http.Request) (*http.Response, error) {
				return streamReply(screenCreated + screenEvent(kind, `"response":{"status":"`+kind+`","usage":`+tc.usage+`}`) + terminal), nil
			})

			var got []proxy.Usage

			h.usage = func(u proxy.Usage) { got = append(got, u) }
			h.ServeHTTP(httptest.NewRecorder(), inferenceRequest(t, requestBody))

			if tc.valid {
				require.Equal(t, []proxy.Usage{{Model: "my-model", Input: 7, CacheRead: 8, Output: 2}}, got)
			} else {
				require.Empty(t, got)
			}
		}
	}
}

func TestInferenceToolOutputs(t *testing.T) {
	for _, kind := range []string{"function_call_output", "custom_tool_call_output"} {
		body := func(value string) []byte {
			input := `[{"type":"` + kind + `","output":` + value + `}]`

			return validatedBody(strings.NewReader(strings.Replace(requestBody, `"hello"`, input, 1)), samplePolicy())
		}
		require.NotNil(t, body(`"text"`))
		require.NotNil(t, body(`[{"type":"input_image","image_url":"data:image/png;base64,AAAA"}]`))
		require.Nil(t, body(`[{"type":"input_image","image_url":"https://remote.invalid"}]`))
		require.Nil(t, body(`[{"type":"input_image","file_id":"file","image_url":"data:image/png;base64,AAAA"}]`))
		require.Nil(t, body(`[{"type":"input_file","file_url":"https://remote.invalid"}]`))
	}
}

func TestInferenceCancellationBeforeHeaders(t *testing.T) {
	for _, phase := range []string{"authorization", "headers", "timeout"} {
		t.Run(phase, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			p := samplePolicy()
			if phase == "timeout" {
				p.Deadline = time.Now().Add(100 * time.Millisecond)
			}

			h := routeFor(t, p, func(context.Context, int) proxy.Authorization {
				if phase == "authorization" {
					cancel()

					return proxy.Authorization{Failure: proxy.Revoked}
				}

				return proxy.Authorization{Token: "token"}
			}, func(r *http.Request) (*http.Response, error) {
				if phase == "headers" {
					cancel()
				}

				<-r.Context().Done()

				return nil, r.Context().Err()
			})
			h.failure = func(code string, _ proxy.Diagnostic) { t.Errorf("unexpected failure %q", code) }
			w := httptest.NewRecorder()
			h.ServeHTTP(w, inferenceRequest(t, requestBody).WithContext(ctx))
			require.Equal(t, http.StatusForbidden, w.Code)
		})
	}
}

func TestIncompleteOutputIsNotRetriedAsAnOutage(t *testing.T) {
	for _, reason := range []string{"max_output_tokens", "content_filter"} {
		h := routeFor(t, samplePolicy(), func(context.Context, int) proxy.Authorization { return proxy.Authorization{Token: "private-token"} }, func(*http.Request) (*http.Response, error) {
			return streamReply(screenCreated + screenEvent("incomplete", `"response":{"status":"incomplete","incomplete_details":{"reason":"`+reason+`"}}`)), nil
		})

		var failure string

		h.failure = func(kind string, d proxy.Diagnostic) {
			failure = kind

			require.Equal(t, reason, d.Code)
		}
		h.ServeHTTP(httptest.NewRecorder(), inferenceRequest(t, requestBody))
		require.Equal(t, proxy.InvalidRequest, failure)
	}
}
