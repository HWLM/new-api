package claude

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestExtractRecentUserTextsLimitsToTwoAndSkipsToolResults(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": "turn 1 probe"},
			{"role": "assistant", "content": "reply 1"},
			{"role": "user", "content": "turn 2 normal"},
			{"role": "assistant", "content": [{"type": "tool_use", "id": "t1", "name": "read", "input": {}}]},
			{"role": "user", "content": [{"type": "tool_result", "tool_use_id": "t1", "content": "file contents"}]},
			{"role": "assistant", "content": "reply 2"},
			{"role": "user", "content": "turn 3 normal"}
		]
	}`)
	recent := ExtractRecentUserTexts(body, TestRouteRecentUserTurns)
	require.Equal(t, []string{"turn 2 normal", "turn 3 normal"}, recent)
}

func TestIsLatestUserTurnPureToolResult(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "claude pure tool_result array",
			body: `{"messages":[{"role":"user","content":"write code"},{"role":"assistant","content":"ok"},{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":"done"}]}]}`,
			want: true,
		},
		{
			name: "claude tool_result with accompanying user text",
			body: `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":"done"},{"type":"text","text":"now tell me who you are"}]}]}`,
			want: false,
		},
		{
			name: "openai tool role at tail",
			body: `{"messages":[{"role":"user","content":"hi"},{"role":"tool","content":"result"}]}`,
			want: true,
		},
		{
			name: "responses function_call_output at tail",
			body: `{"input":[{"role":"user","content":"hi"},{"type":"function_call_output","output":"ok"}]}`,
			want: true,
		},
		{
			name: "normal user string",
			body: `{"messages":[{"role":"user","content":"Are you really Claude?"}]}`,
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsLatestUserTurnPureToolResult([]byte(tc.body)))
		})
	}
}

func TestBuildTestRouteJudgeDocument(t *testing.T) {
	body := []byte(`{
		"system": "Be helpful.",
		"messages": [
			{"role": "user", "content": "old turn 1"},
			{"role": "assistant", "content": "ok"},
			{"role": "user", "content": "prev turn 2"},
			{"role": "assistant", "content": "ok"},
			{"role": "user", "content": "current turn 3"}
		]
	}`)
	doc := BuildTestRouteJudgeDocument(body)
	assert.Contains(t, doc, "[system prompt]\nBe helpful.")
	assert.Contains(t, doc, "[previous user message]\nprev turn 2")
	assert.Contains(t, doc, "[current ask]\ncurrent turn 3")
	assert.NotContains(t, doc, "old turn 1")
}
