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
	Input   *int64 `json:"input_tokens"`
	Output  *int64 `json:"output_tokens"`
	Details struct {
		Cached int64 `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

func (h *inferenceRoute) terminalUsage(raw json.RawMessage) {
	var u responseUsage
	if h.usage == nil || len(raw) == 0 || json.Unmarshal(raw, &u) != nil || u.Input == nil || u.Output == nil ||
		u.Details.Cached < 0 || u.Details.Cached > *u.Input || *u.Output < 0 || max(*u.Input, *u.Output) > 1<<40 {
		return
	}

	h.usage(proxy.Usage{Model: h.policy.Model, Input: *u.Input - u.Details.Cached, CacheRead: u.Details.Cached, Output: *u.Output})
}

// Only forward complete JSON events. Upstream errors and headers can echo
// credentials. Stop at the first terminal so repeated usage cannot be counted.
func (h *inferenceRoute) stream(w http.ResponseWriter, src io.Reader, token string, d *proxy.Diagnostic) (bool, string) {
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
			Type      string
			RequestID string `json:"request_id"`
			Error     json.RawMessage
			Response  struct {
				Status            string
				Error             json.RawMessage
				Usage             json.RawMessage
				IncompleteDetails struct{ Reason string } `json:"incomplete_details"`
			}
		}
		if json.Unmarshal(data, &ev) != nil || ev.Type == "" || strings.ContainsAny(ev.Type, "\r\n") {
			return started, proxy.Unavailable
		}

		nested := ev.Response.Error != nil && string(ev.Response.Error) != "null"
		if ev.Type == "error" || ev.Type == "response.failed" || ev.Type == "response.incomplete" ||
			ev.Response.Status == "failed" || ev.Response.Status == "incomplete" || nested || (ev.Error != nil && string(ev.Error) != "null") {
			h.terminalUsage(ev.Response.Usage)

			if d.RequestID == "" {
				d.RequestID = ev.RequestID
			}

			if nested {
				data = ev.Response.Error
			} else if ev.Type == "response.incomplete" || ev.Response.Status == "incomplete" {
				switch reason := ev.Response.IncompleteDetails.Reason; reason {
				case "max_output_tokens", "content_filter":
					d.Code = reason

					return started, proxy.InvalidRequest
				}
			}

			return started, responseFailure(d, data)
		}

		if !strings.HasPrefix(ev.Type, "response.") || bytes.Contains(data, []byte(token)) {
			return started, proxy.Unavailable
		}

		if ev.Type == "response.completed" {
			if ev.Response.Status != "completed" {
				return started, proxy.Unavailable
			}

			h.terminalUsage(ev.Response.Usage)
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
			// A closed local reader says nothing about the upstream service.
			return started, ""
		}

		if ev.Type == "response.completed" {
			return true, ""
		}

		data = data[:0]
	}

	return started, proxy.Unavailable
}
