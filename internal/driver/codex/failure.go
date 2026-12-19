package codex

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"regexp"
	"time"

	"github.com/mhersson/cavu/internal/proxy"
)

// Only known fields of the request are safe to name. A schema path can
// otherwise contain arbitrary user-defined property names.
var requestParam = regexp.MustCompile(`^(model|input|instructions|tools|tool_choice|parallel_tool_calls|reasoning|text|service_tier|store|stream|include|background|max_output_tokens|previous_response_id)(\.(content|type|role|name|parameters|tools|format|schema|effort|summary|image_url|detail|[0-9]{1,6})|\[[0-9]{1,6}\])*$`)

func responseFailure(d *proxy.Diagnostic, data []byte) string {
	if len(data) <= 64<<10 {
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()

		nodes := 4096

		value, ok := readValue(dec, 0, &nodes)
		if _, err := dec.Token(); ok && err == io.EOF {
			body, _ := value.(object)
			readFailure(d, body)
		}
	}

	reason := codeReason(d.Code)
	if reason == "" {
		d.Code = ""
	}

	// A contradictory error on a redirect or outage cannot establish
	// either credential revocation or plan exhaustion.
	switch {
	case d.Status == http.StatusOK:
		if reason != "" {
			return reason
		}
	case d.Status == http.StatusTooManyRequests:
		if reason == proxy.UsageLimit {
			return reason
		}

		return proxy.Throttled
	case d.Status == http.StatusUnauthorized:
		if reason == proxy.RejectedToken {
			return reason
		}

		return proxy.Reconnect
	case d.Status == http.StatusForbidden:
		if reason == proxy.InvalidRequest || reason == proxy.RejectedToken {
			return reason
		}

		return proxy.Restricted
	case d.Status >= 400 && d.Status < 500 && d.Status != http.StatusRequestTimeout:
		return proxy.InvalidRequest
	}

	return proxy.Unavailable
}

func readFailure(d *proxy.Diagnostic, body object) {
	fields := body
	if body["error"] != nil {
		fields, _ = body["error"].(object)
	}

	for _, obj := range []object{body, fields} {
		if d.RequestID == "" {
			d.RequestID, _ = obj["request_id"].(string)
		}

		if d.Status == http.StatusOK {
			status, _ := obj["status"].(json.Number)
			if n, err := status.Int64(); err == nil && n >= 400 && n < 600 {
				d.Status = int(n)
			}
		}
	}

	d.Code, _ = fields["code"].(string)
	if param, _ := fields["param"].(string); len(param) <= 128 && requestParam.MatchString(param) {
		d.Param = param
	}

	switch reset := fields["resets_at"].(type) {
	case json.Number:
		if n, err := reset.Int64(); err == nil && n > 0 && n <= 253402300799 {
			d.ResetsAt = time.Unix(n, 0).UTC()
		}
	case string:
		d.ResetsAt, _ = time.Parse(time.RFC3339, reset)
	}
}

func codeReason(code string) string {
	switch code {
	case "subscription_sharing_usage_limit_exceeded", "usage_limit_reached":
		return proxy.UsageLimit
	case "rate_limit_exceeded", "rate_limit_error":
		return proxy.Throttled
	case "subscription_sharing_usage_unavailable", "subscription_sharing_user_unavailable", "server_error":
		return proxy.Unavailable
	case "subscription_sharing_user_not_eligible", "chatpass_v2_scope_not_authorized", "chatpass_v2_invalid_authorization_context":
		return proxy.Restricted
	case "subscription_sharing_invalid_user", "invalid_token", "token_expired":
		return proxy.Reconnect
	case "token_revoked", "token_invalidated", "access_token_revoked", "access_token_invalidated":
		return proxy.RejectedToken
	case "subscription_sharing_unsupported_capability", "subscription_sharing_route_not_supported",
		"invalid_request_error", "unsupported_parameter", "unsupported_value", "model_not_found", "invalid_model",
		"invalid_json_schema", "invalid_function_parameters", "context_length_exceeded":
		return proxy.InvalidRequest
	}

	return ""
}
