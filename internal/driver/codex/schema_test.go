package codex

import (
	"encoding/json"
	"testing"

	"github.com/mhersson/cavu/internal/prompts"
	"github.com/stretchr/testify/require"
)

func TestStrictOutputContracts(t *testing.T) {
	for _, tc := range []struct {
		raw            json.RawMessage
		valid, invalid string
	}{
		{
			prompts.ResultSchema(),
			`{"status":"done","title":"edit","summary":"finished","assumptions":[],"questions":[],"where_to_look":[]}`,
			`{"status":"done"}`,
		},
		{
			prompts.ReadinessSchema(), `{"status":"blocked","questions":[{"question":"q","suggested_answer":"a"}]}`,
			`{"status":"blocked","questions":[{"question":"q","suggested_answer":"a","another":true}]}`,
		},
		{
			prompts.ReviewSchema(),
			`{"asked":{"pass":true,"reason":"a"},"built":{"pass":true,"reason":"b"},"findings":[]}`,
			`{"asked":{"pass":true,"reason":"a"},"built":{"pass":true,"reason":"b"},"findings":[{"severity":"unexpected","where":"a","what":"x","why":"z"}]}`,
		},
		{
			prompts.RereviewSchema(),
			`{"verdicts":[{"finding":1,"addressed":true,"evidence":"a"}],"breakage":[]}`,
			`{"verdicts":[{"finding":1.2,"addressed":true,"evidence":"a"}],"breakage":[]}`,
		},
	} {
		before := string(tc.raw)
		projected, err := strictSchema(tc.raw)
		require.NoError(t, err)
		require.Equal(t, before, string(tc.raw))
		require.NotContains(t, string(projected), `"if":`)
		require.NotContains(t, string(projected), `"then":`)
		require.True(t, validOutput(tc.raw, projected, json.RawMessage(tc.valid)), string(projected))

		for _, bad := range []string{tc.invalid, "null", tc.valid + tc.valid, `{"extra":1,` + tc.valid[1:]} {
			require.False(t, validOutput(tc.raw, projected, json.RawMessage(bad)))
		}
	}
}

func TestDuplicateStatusRejected(t *testing.T) {
	schema, err := strictSchema(prompts.ReadinessSchema())
	require.NoError(t, err)
	require.False(t, validOutput(prompts.ReadinessSchema(), schema, json.RawMessage(`{"status":"ready","sta\u0074us":"ready","questions":[]}`)))
}

func TestBlockedRequiresQuestions(t *testing.T) {
	for _, tc := range []struct {
		raw    json.RawMessage
		answer string
	}{
		{prompts.ReadinessSchema(), `{"status":"blocked","questions":[]}`},
		{prompts.ResultSchema(), `{"status":"blocked","title":"","summary":"","assumptions":[],"questions":[],"where_to_look":[]}`},
	} {
		projected, err := strictSchema(tc.raw)
		require.NoError(t, err)
		require.False(t, validOutput(tc.raw, projected, json.RawMessage(tc.answer)))
	}
}
