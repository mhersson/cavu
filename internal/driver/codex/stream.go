package codex

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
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

type streamEvent struct {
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

func (ev *streamEvent) failure(d *proxy.Diagnostic, data []byte) string {
	nested := ev.Response.Error != nil && string(ev.Response.Error) != "null"
	incomplete := ev.Type == "response.incomplete" || ev.Response.Status == "incomplete"

	var fallback string

	switch {
	case ev.Type == "response.failed" || ev.Response.Status == "failed":
		fallback = "response_failed"
	case incomplete:
		fallback = "response_incomplete"
	case ev.Type == "error" || ev.Type == "response.error" || nested || (ev.Error != nil && string(ev.Error) != "null"):
		fallback = "stream_error"
	default:
		return ""
	}

	if d.RequestID == "" {
		d.RequestID = ev.RequestID
	}

	if nested {
		data = ev.Response.Error
	} else if incomplete {
		switch reason := ev.Response.IncompleteDetails.Reason; reason {
		case "max_output_tokens", "content_filter":
			d.Code = reason

			return proxy.InvalidRequest
		}
	}

	reason := responseFailure(d, data)
	if d.Code == "" {
		d.Code = fallback
	}

	return reason
}

// Only forward complete JSON events. Upstream errors and headers can echo
// credentials. Stop at the first terminal so repeated usage cannot be counted.
func (h *inferenceRoute) stream(w http.ResponseWriter, src io.Reader, token string, d *proxy.Diagnostic, untyped bool) (bool, string) {
	started := false
	s := bufio.NewScanner(src)
	s.Buffer(make([]byte, 64<<10), eventLimit)

	rc := http.NewResponseController(w)

	var pending []byte

	for s.Scan() {
		line := s.Bytes()
		if len(line) > 0 {
			field, part, _ := bytes.Cut(line, []byte(":"))
			switch string(field) {
			case "", "event", "id", "retry":
				continue
			case "data":
				if len(pending)+len(part)+1 > eventLimit {
					d.Code = "stream_event_too_large"

					return started, proxy.Unavailable
				}

				pending = append(pending, part...)
				pending = append(pending, '\n')
			default:
				// Plan responses can omit Content-Type. Require SSE framing
				// throughout those bodies so an unrelated page cannot supply events.
				if untyped {
					d.Code = "invalid_stream_framing"

					return started, proxy.Unavailable
				}
			}

			continue
		}

		data := bytes.TrimSpace(pending)
		pending = pending[:0]

		if len(data) == 0 {
			continue
		}

		if bytes.Equal(data, []byte("[DONE]")) {
			d.Code = "stream_ended_early"

			return started, proxy.Unavailable
		}

		var ev streamEvent
		if json.Unmarshal(data, &ev) != nil || ev.Type == "" || strings.ContainsAny(ev.Type, "\r\n") {
			d.Code = "invalid_stream_event"

			return started, proxy.Unavailable
		}

		if reason := ev.failure(d, data); reason != "" {
			h.terminalUsage(ev.Response.Usage)

			return started, reason
		}

		// Keep account snapshots and transport metadata out of the sandbox.
		// A snapshot can accompany a successful turn even at the plan limit.
		switch ev.Type {
		case "codex.rate_limits", "codex.response.metadata", "response.metadata", "keepalive", "ping":
			continue
		}

		if !strings.HasPrefix(ev.Type, "response.") {
			d.Code = "unexpected_stream_event"

			return started, proxy.Unavailable
		}

		if bytes.Contains(data, []byte(token)) {
			d.Code = "filtered_stream_event"

			return started, proxy.Unavailable
		}

		if ev.Type == "response.completed" {
			if ev.Response.Status != "completed" {
				d.Code = "invalid_completion"

				return started, proxy.Unavailable
			}

			h.terminalUsage(ev.Response.Usage)
		}
		// Normalize multiline SSE data before re-emitting it.
		var buf bytes.Buffer
		buf.WriteString("event: " + ev.Type + "\ndata: ")

		if json.Compact(&buf, data) != nil {
			d.Code = "invalid_stream_event"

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
	}

	switch {
	case errors.Is(s.Err(), bufio.ErrTooLong):
		d.Code = "stream_event_too_large"
	case s.Err() != nil:
		d.Code = "stream_read_failed"
	default:
		d.Code = "stream_ended_early"
	}

	return started, proxy.Unavailable
}
