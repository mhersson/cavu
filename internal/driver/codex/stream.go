package codex

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"

	"github.com/mhersson/cavu/internal/proxy"
)

const eventLimit = 8 << 20

type responseUsage struct {
	Input   int64 `json:"input_tokens"`
	Output  int64 `json:"output_tokens"`
	Details struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

// Only forward complete JSON events. Upstream errors and headers can echo
// credentials. Stop at the first terminal so repeated usage cannot be counted.
func (h *inferenceRoute) stream(w http.ResponseWriter, src io.Reader, token string) (bool, string) {
	started := false
	s := bufio.NewScanner(src)
	s.Buffer(make([]byte, 64<<10), eventLimit)

	rc := http.NewResponseController(w)

	var data []byte

	for s.Scan() {
		line := s.Bytes()
		if len(line) > 0 {
			if part, ok := bytes.CutPrefix(line, []byte("data:")); ok {
				if len(data)+len(part)+1 > eventLimit {
					return started, proxy.Unavailable
				}

				data = append(data, part...)
				data = append(data, '\n')
			}

			continue
		}

		if len(data) == 0 {
			continue
		}

		var ev struct {
			Type     string
			Error    json.RawMessage
			Response struct {
				Status string
				Error  json.RawMessage
				Usage  *responseUsage
			}
		}
		if bytes.Contains(data, []byte(token)) || json.Unmarshal(data, &ev) != nil ||
			ev.Type == "" || strings.ContainsAny(ev.Type, "\r\n") {
			return started, proxy.Unavailable
		}

		if ev.Response.Error != nil && string(ev.Response.Error) != "null" {
			return started, responseFailure(0, ev.Response.Error)
		}

		if ev.Type == "error" || ev.Type == "response.failed" || ev.Type == "response.incomplete" ||
			ev.Response.Status == "failed" || (ev.Error != nil && string(ev.Error) != "null") {
			return started, responseFailure(0, data)
		}

		if !strings.HasPrefix(ev.Type, "response.") {
			return started, proxy.Unavailable
		}

		if ev.Type == "response.completed" {
			if ev.Response.Status != "completed" {
				return started, proxy.Unavailable
			}

			if u := ev.Response.Usage; u != nil && h.usage != nil && u.Input >= 0 && u.Output >= 0 && u.Details.Cached >= 0 && u.Details.Cached <= u.Input {
				h.usage(proxy.Usage{Model: h.policy.Model, Input: u.Input - u.Details.Cached, CacheRead: u.Details.Cached, Output: u.Output})
			}
		}
		// Normalize multiline SSE data before re-emitting it.
		var buf bytes.Buffer
		buf.WriteString("event: " + ev.Type + "\ndata: ")

		if json.Compact(&buf, data) != nil {
			return started, proxy.Unavailable
		}

		buf.WriteString("\n\n")

		started = true
		if _, err := w.Write(buf.Bytes()); err != nil || rc.Flush() != nil {
			return started, proxy.Unavailable
		}

		if ev.Type == "response.completed" {
			return true, ""
		}

		data = data[:0]
	}

	return started, proxy.Unavailable
}
