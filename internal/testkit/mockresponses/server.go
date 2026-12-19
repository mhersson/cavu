// Package mockresponses scripts a streaming Responses endpoint for sandbox tests.
package mockresponses

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"
)

// Step answers one admitted request with a tool call, text or a held stream.
type Step struct {
	Credential      string
	Metadata        bool
	OmitContentType bool
	Commentary      string
	Command         string
	Patch           string
	ToolCall        map[string]any
	Text            string
	Hold            chan struct{}
	InputTokens     int
	CachedTokens    int
	Status          int
	ErrorCode       string
}

// Request records what reached the endpoint, including rejected requests.
type Request struct {
	Path     string
	Body     map[string]json.RawMessage
	Admitted bool
}

// Server accepts one POST per step and rejects further requests before streaming.
type Server struct {
	Host     string
	mu       sync.Mutex
	steps    []Step
	requests []Request
}

// Start binds the host address the test sidecar can reach.
func Start(t *testing.T, addr string, steps ...Step) *Server {
	t.Helper()

	ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", net.JoinHostPort(addr, "0"))
	if err != nil {
		t.Fatal(err)
	}

	s := &Server{Host: fmt.Sprintf("host.docker.internal:%d", ln.Addr().(*net.TCPAddr).Port), steps: steps}
	srv := httptest.NewUnstartedServer(http.HandlerFunc(s.serve))
	_ = srv.Listener.Close()
	srv.Listener = ln
	srv.Start()
	t.Cleanup(srv.Close)

	return s
}

// Requests returns the requests in arrival order.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()

	return slices.Clone(s.requests)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	req := Request{Path: r.URL.RequestURI()}
	valid := r.Method == "POST" && req.Path == "/v1/responses" && r.Header.Get("Upgrade") == "" &&
		json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20)).Decode(&req.Body) == nil

	s.mu.Lock()
	n := len(s.requests) + 1
	req.Admitted = valid && len(s.steps) > 0 && r.Header.Get("Authorization") == "Bearer "+cmp.Or(s.steps[0].Credential, "dummy")
	s.requests = append(s.requests, req)

	var step Step
	if req.Admitted {
		step, s.steps = s.steps[0], s.steps[1:]
	}
	s.mu.Unlock()

	if !req.Admitted {
		http.Error(w, "refused", http.StatusForbidden)

		return
	}

	if step.ErrorCode != "" {
		w.Header().Set("X-Request-ID", "req_fixture")
	}

	if step.Status != 0 {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(step.Status)
		_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": step.ErrorCode, "message": "private-marker"}})

		return
	}

	if step.OmitContentType {
		w.Header()["Content-Type"] = nil // Suppress net/http's automatic type detection.
	} else {
		w.Header().Set("Content-Type", "text/event-stream")
	}

	send := func(kind string, fields map[string]any) {
		fields["type"] = kind
		data, _ := json.Marshal(fields)
		fmt.Fprintf(w, "event: %s\ndata: %s\n\n", kind, data)
		w.(http.Flusher).Flush()
	}

	if step.Metadata {
		send("codex.rate_limits", map[string]any{"rate_limits": map[string]bool{"limit_reached": false}})
		send("codex.response.metadata", map[string]any{"headers": map[string]string{"x-private": "private-marker"}})
	}

	id := fmt.Sprintf("resp_%d", n)
	send("response.created", map[string]any{"response": map[string]any{"id": id, "status": "in_progress"}})

	if step.ErrorCode != "" {
		send("response.failed", map[string]any{"response": map[string]any{"id": id, "status": "failed", "error": map[string]string{"code": step.ErrorCode, "message": "private-marker"}}})

		return
	}

	if step.Hold != nil {
		close(step.Hold)

		select {
		case <-r.Context().Done():
		case <-time.After(30 * time.Second):
		}

		return
	}

	var item map[string]any

	switch {
	case step.ToolCall != nil:
		item = step.ToolCall
	case step.Command != "" || step.Patch != "":
		args, _ := json.Marshal(map[string]string{"cmd": step.Command})
		input := "text(await tools.exec_command(" + string(args) + "))"

		if step.Patch != "" {
			body, _ := json.Marshal(step.Patch)
			input = "text(await tools.apply_patch(" + string(body) + "))"
		}

		item = map[string]any{"type": "custom_tool_call", "namespace": "functions", "name": "exec", "call_id": fmt.Sprintf("call_%d", n), "input": input}
	default:
		item = map[string]any{"type": "message", "id": fmt.Sprintf("msg_%d", n), "role": "assistant", "content": []any{map[string]string{"type": "output_text", "text": step.Text}}}
	}

	index := 0
	if step.Commentary != "" {
		send("response.output_item.done", map[string]any{"output_index": index, "item": map[string]any{
			"type": "message", "id": fmt.Sprintf("comment_%d", n), "role": "assistant", "phase": "commentary",
			"content": []any{map[string]string{"type": "output_text", "text": step.Commentary}},
		}})
		index++
	}

	send("response.output_item.done", map[string]any{"item": item, "output_index": index})

	tokens := max(15, step.InputTokens)
	send("response.completed", map[string]any{"response": map[string]any{
		"id": id, "status": "completed",
		"usage": map[string]any{"input_tokens": tokens, "output_tokens": 5, "total_tokens": tokens + 5, "input_tokens_details": map[string]int{"cached_tokens": step.CachedTokens}},
	}})
}
