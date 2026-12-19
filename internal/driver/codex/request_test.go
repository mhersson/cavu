package codex

import (
	"strings"
	"testing"

	"github.com/mhersson/cavu/internal/proxy"
	"github.com/stretchr/testify/require"
)

func TestCodeToolHistory(t *testing.T) {
	const (
		decl = `{"type":"additional_tools","tools":[{"type":"namespace","name":"functions","tools":[{"type":"custom","name":"exec"},{"type":"function","name":"wait"}]}]}`
		exec = `{"type":"custom_tool_call","name":"exec","call_id":"read","input":"private"}`
		wait = `{"type":"function_call","name":"wait","call_id":"follow","arguments":"{}"}`
	)

	request := func(items ...string) string {
		return strings.Replace(requestBody, `"hello"`, "["+strings.Join(items, ",")+"]", 1)
	}

	p := samplePolicy()

	for _, ns := range []string{"", `"namespace":null,`, `"namespace":"",`, `"namespace":"functions",`} {
		data := request(decl, "{"+ns+exec[1:], "{"+ns+wait[1:])
		body, d := validateRequest(strings.NewReader(data), p)
		require.Empty(t, d)
		require.JSONEq(t, data, string(body))
	}

	for _, data := range []string{
		request(exec), request(wait), request(exec, decl),
		request(strings.Replace(decl, `"custom"`, `"function"`, 1), exec),
		request(strings.Replace(decl, `"wait"`, `"request_user_input_async"`, 1), wait),
		request(decl, strings.Replace(exec, `"custom_tool_call"`, `"function_call"`, 1)),
		request(decl, strings.Replace(wait, `"function_call"`, `"custom_tool_call"`, 1)),
		request(decl, `{"namespace":"other",`+exec[1:]),
		request(decl, `{"execution":"server",`+exec[1:]),
		request(decl, `{"type":"function_call","name":"sleep"}`),
		request(decl, `{"type":"custom_tool_call","name":"private"}`),
		request(decl, exec, `{"type":"custom_tool_call_output","output":[{"type":"input_image","image_url":"https://remote.invalid"}]}`),
	} {
		body, d := validateRequest(strings.NewReader(data), p)
		require.Nil(t, body)
		require.NotEmpty(t, d.Code)
	}

	p.Screen = true
	body, d := validateRequest(strings.NewReader(request(decl, exec)), p)
	require.Nil(t, body)
	require.Equal(t, proxy.Diagnostic{Code: "local_additional_tools", Param: "input[0]"}, d)
}

func TestDirectLocalTools(t *testing.T) {
	const (
		tools = `"tools":[
		{"type":"function","name":"exec_command"},
		{"type":"function","name":"write_stdin"},
		{"type":"custom","name":"apply_patch"},
		{"type":"function","name":"view_image"},
		{"type":"tool_search","execution":"client"}
	]`
		history = `[
		{"type":"tool_search_call","execution":"client","call_id":"s","arguments":{"query":"view_image"}},
		{"type":"tool_search_output","execution":"client","call_id":"s","tools":[]},
		{"type":"function_call","name":"exec_command","arguments":"{}"},
		{"type":"function_call","name":"write_stdin","arguments":"{}"},
		{"type":"custom_tool_call","name":"apply_patch","input":"patch"},
		{"type":"function_call","name":"view_image","arguments":"{}"}
	]`
	)

	p := samplePolicy()
	declared := "{" + tools + "," + requestBody[1:]
	called := strings.Replace(requestBody, `"hello"`, history, 1)

	require.NotNil(t, validatedBody(strings.NewReader(declared), p))
	require.NotNil(t, validatedBody(strings.NewReader(called), p))

	p.Screen = true
	require.Nil(t, validatedBody(strings.NewReader(declared), p))
	require.Nil(t, validatedBody(strings.NewReader(called), p))
}

func TestRejectOtherDirectTools(t *testing.T) {
	p := samplePolicy()
	p.WebTools = true

	for _, tool := range []string{
		`{"type":"tool_search"}`,
		`{"type":"tool_search","execution":"server"}`,
		`{"type":"tool_search","execution":"client","tools":[{"type":"file_search"}]}`,
		`{"type":"function","name":"exec_command","namespace":"functions"}`,
		`{"type":"function","name":"exec_command","execution":"server"}`,
		`{"type":"function","name":"exec_command","tools":[{"type":"computer"}]}`,
		`{"type":"function","name":"apply_patch"}`,
		`{"type":"custom","name":"exec_command"}`,
		`{"type":"function","name":"spawn_agent"}`,
		`{"type":"function","name":"tool_search"}`,
		`{"type":"function_call","name":"exec_command"}`,
		`{"type":"shell","name":"exec_command"}`,
		`{"type":"mcp"}`,
	} {
		body := `{"tools":[` + tool + `],` + requestBody[1:]
		require.Nil(t, validatedBody(strings.NewReader(body), p), tool)
	}

	for _, item := range []string{
		`{"type":"tool_search_call"}`,
		`{"type":"tool_search_call","execution":"server"}`,
		`{"type":"tool_search_call","execution":"client","tools":[]}`,
		`{"type":"tool_search_output","execution":"server","tools":[]}`,
		`{"type":"tool_search_output","execution":"client"}`,
		`{"type":"tool_search_output","execution":"client","tools":[{"type":"file_search"}]}`,
		`{"type":"tool_search_output","execution":"client","tools":[{"type":"web_search"}]}`,
		`{"type":"function_call","name":"spawn_agent"}`,
		`{"type":"function_call","name":"apply_patch"}`,
		`{"type":"custom_tool_call","name":"view_image"}`,
		`{"type":"custom_tool_call","namespace":"other","name":"apply_patch"}`,
		`{"type":"computer_call","name":"exec_command"}`,
	} {
		body := strings.Replace(requestBody, `"hello"`, "["+item+"]", 1)
		require.Nil(t, validatedBody(strings.NewReader(body), p), item)
	}
}
