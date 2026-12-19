package codex

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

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
