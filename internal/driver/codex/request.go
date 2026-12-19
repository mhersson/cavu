package codex

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/mhersson/cavu/internal/proxy"
)

// Only forward an unambiguous, validated envelope. Names are case sensitive,
// including in tool definitions. Never send Codex's local installation metadata.
func validateRequest(r io.Reader, p proxy.Policy) ([]byte, proxy.Diagnostic) {
	dec := json.NewDecoder(r)
	dec.UseNumber()

	nodes := 300000

	value, valid := readValue(dec, 0, &nodes)
	if _, err := dec.Token(); !valid || err != io.EOF {
		return nil, proxy.Diagnostic{Code: "local_request_json"}
	}

	obj, _ := value.(map[string]any)
	if obj["model"] != p.Model {
		return nil, proxy.Diagnostic{Code: "local_model_mismatch"}
	}

	if obj["stream"] != true || obj["store"] != false {
		return nil, proxy.Diagnostic{Code: "local_stream_or_storage"}
	}

	delete(obj, "client_metadata")

	for k, v := range obj {
		switch k {
		case "model", "input", "text", "parallel_tool_calls", "reasoning", "store", "stream", "include", "prompt_cache_key":
		case "tool_choice":
			if v != "none" && (p.Screen || v != "auto") {
				return nil, proxy.Diagnostic{Code: "local_tool_choice"}
			}
		case "tools":
			tools, ok := v.([]any)
			if !ok || !permittedTools(tools, p, nil) {
				return nil, proxy.Diagnostic{Code: "local_tools"}
			}
		default:
			return nil, proxy.Diagnostic{Code: "local_request_field"}
		}
	}

	if d := checkInput(obj["input"], p); d.Code != "" {
		return nil, d
	}

	var body bytes.Buffer

	enc := json.NewEncoder(&body)
	enc.SetEscapeHTML(false)

	if enc.Encode(obj) != nil || body.Len() > requestLimit {
		return nil, proxy.Diagnostic{Code: "local_request_size"}
	}

	return body.Bytes(), proxy.Diagnostic{}
}

func checkInput(v any, p proxy.Policy) proxy.Diagnostic {
	if value, ok := v.(string); ok && value != "" {
		return proxy.Diagnostic{}
	}

	input, _ := v.([]any)
	if len(input) == 0 {
		return proxy.Diagnostic{Code: "local_input"}
	}

	var declared codeTools

	for i, v := range input {
		item, _ := v.(map[string]any)
		if code := declared.checkItem(item, p); code != "" {
			// Never echo a caller-controlled tool name, item type or field.
			return proxy.Diagnostic{Code: code, Param: fmt.Sprintf("input[%d]", i)}
		}
	}

	return proxy.Diagnostic{}
}

type codeTools struct{ exec, wait bool }

func (declared *codeTools) checkItem(item object, p proxy.Policy) string {
	if _, declares := item["tools"]; declares && item["type"] != "additional_tools" && item["type"] != "tool_search_output" {
		return "local_nested_tools"
	}

	switch item["type"] {
	case "message", nil:
		if !permittedMessage(item) {
			return "local_message"
		}
	case "additional_tools":
		tools, ok := item["tools"].([]any)
		if !ok || p.Screen || !permittedTools(tools, p, declared) {
			return "local_additional_tools"
		}
	case "custom_tool_call", "function_call":
		if p.Screen || !declared.permitsCall(item) {
			return "local_tool_call"
		}
	case "tool_search_call", "tool_search_output":
		if p.Screen || !clientSearch(item) {
			return "local_tool_search"
		}

		// CAVU enables no deferred tools. A search can return no new capabilities.
		if item["type"] == "tool_search_output" {
			tools, ok := item["tools"].([]any)
			if !ok || len(tools) != 0 {
				return "local_tool_search_output"
			}
		}
	case "custom_tool_call_output", "function_call_output":
		if p.Screen || !permittedContent(item["output"]) {
			return "local_tool_output"
		}
	case "reasoning", "compaction":
		if p.Screen {
			return "local_screen_history"
		}
	case "web_search_call":
		if p.Screen || !p.WebTools {
			return "local_web_search"
		}
	default:
		return "local_input_type"
	}

	return ""
}

// Codex can omit the functions namespace when replaying exec and wait.
// Require the matching declaration earlier in this request's history.
func (declared codeTools) permitsCall(item object) bool {
	if item["execution"] != nil {
		return false
	}

	if localTool(item["namespace"], item["name"]) || directTool(item) {
		return true
	}

	if item["namespace"] != nil && item["namespace"] != "" {
		return false
	}

	return declared.exec && item["type"] == "custom_tool_call" && item["name"] == "exec" ||
		declared.wait && item["type"] == "function_call" && item["name"] == "wait"
}

func permittedMessage(item map[string]any) bool {
	if _, ok := item["role"].(string); !ok {
		return false
	}

	return permittedContent(item["content"])
}

func permittedContent(content any) bool {
	if _, ok := content.(string); ok {
		return true
	}

	parts, _ := content.([]any)
	for _, p := range parts {
		part, _ := p.(map[string]any)
		switch part["type"] {
		case "input_text", "output_text":
		case "input_image":
			url, _ := part["image_url"].(string)
			if !strings.HasPrefix(url, "data:image/") || part["file_id"] != nil {
				return false
			}
		default:
			return false
		}
	}

	return len(parts) > 0
}

func permittedTools(tools []any, p proxy.Policy, declared *codeTools) bool {
	if p.Screen {
		return len(tools) == 0
	}

	for _, item := range tools {
		group, _ := item.(map[string]any)
		if _, nested := group["tools"]; nested && group["type"] != "namespace" {
			return false
		}

		switch group["type"] {
		case "web_search":
			if !p.WebTools {
				return false
			}
		case "function", "custom":
			if !directTool(group) {
				return false
			}
		case "tool_search":
			if !clientSearch(group) {
				return false
			}
		case "namespace":
			children, _ := group["tools"].([]any)
			if len(children) == 0 || group["execution"] != nil {
				return false
			}

			for _, v := range children {
				tool, _ := v.(map[string]any)
				if (tool["type"] != "function" && tool["type"] != "custom") || tool["tools"] != nil ||
					tool["execution"] != nil || !localTool(group["name"], tool["name"]) {
					return false
				}

				if declared != nil && group["name"] == "functions" {
					declared.exec = declared.exec || tool["type"] == "custom" && tool["name"] == "exec"
					declared.wait = declared.wait || tool["type"] == "function" && tool["name"] == "wait"
				}
			}
		default:
			return false
		}
	}

	return true
}

func clientSearch(tool map[string]any) bool {
	return tool["execution"] == "client" && tool["namespace"] == nil && tool["name"] == nil
}

// Some models expose the local tools directly. Match both the name and
// the wire type on the declaration and on subsequent calls in the history.
func directTool(tool map[string]any) bool {
	if tool["namespace"] != nil || tool["execution"] != nil {
		return false
	}

	switch tool["type"] {
	case "function", "function_call":
		switch tool["name"] {
		case "exec_command", "write_stdin", "view_image":
			return true
		}
	case "custom", "custom_tool_call":
		return tool["name"] == "apply_patch"
	}

	return false
}

func localTool(namespace, name any) bool {
	switch namespace {
	case "functions":
		switch name {
		case "exec", "wait", "request_user_input_async", "send_message_to_user_async":
			return true
		}
	case "clock":
		return name == "sleep"
	}

	return false
}

// Byte limits alone permit millions of tiny objects. Bound the decoded tree
// and reject duplicate keys, including their escaped spellings.
func readValue(dec *json.Decoder, depth int, nodes *int) (any, bool) {
	*nodes--
	if depth > 128 || *nodes < 0 {
		return nil, false
	}

	token, err := dec.Token()
	if err != nil {
		return nil, false
	}

	switch token {
	case json.Delim('{'):
		obj := map[string]any{}

		for dec.More() {
			k, err := dec.Token()

			key, ok := k.(string)
			if _, dup := obj[key]; err != nil || !ok || dup {
				return nil, false
			}

			field, valid := readValue(dec, depth+1, nodes)
			if !valid {
				return nil, false
			}

			obj[key] = field
		}

		end, err := dec.Token()

		return obj, err == nil && end == json.Delim('}')
	case json.Delim('['):
		items := []any{}

		for dec.More() {
			item, valid := readValue(dec, depth+1, nodes)
			if !valid {
				return nil, false
			}

			items = append(items, item)
		}

		end, err := dec.Token()

		return items, err == nil && end == json.Delim(']')
	}

	return token, true
}
