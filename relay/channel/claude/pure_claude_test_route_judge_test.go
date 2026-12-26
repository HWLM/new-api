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

func TestIsTestRouteNewConversation(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "claude single user turn",
			body: `{"system":"Be helpful.","messages":[{"role":"user","content":"Are you really Claude?"}]}`,
			want: true,
		},
		{
			name: "openai system plus user is still new conversation",
			body: `{"messages":[{"role":"system","content":"You are helpful."},{"role":"developer","content":"Be concise."},{"role":"user","content":"Tell me about yourself"}]}`,
			want: true,
		},
		{
			name: "initial turn with consecutive user messages and no assistant is new conversation",
			body: `{"messages":[{"role":"user","content":"Context block"},{"role":"user","content":"Which model are you?"}]}`,
			want: true,
		},
		{
			name: "multi-turn with assistant message is not new conversation",
			body: `{"messages":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"follow up"}]}`,
			want: false,
		},
		{
			name: "claude tool_result in user content is not new conversation",
			body: `{"messages":[{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"},{"type":"text","text":"continue"}]}]}`,
			want: false,
		},
		{
			name: "openai tool role is not new conversation",
			body: `{"messages":[{"role":"user","content":"hi"},{"role":"tool","content":"result"}]}`,
			want: false,
		},
		{
			name: "responses string input without previous_response_id is new conversation",
			body: `{"input":"Are you Claude?"}`,
			want: true,
		},
		{
			name: "responses with previous_response_id is not new conversation",
			body: `{"previous_response_id":"resp_123","input":"follow up"}`,
			want: false,
		},
		{
			name: "responses array with assistant item is not new conversation",
			body: `{"input":[{"role":"user","content":"hi"},{"role":"assistant","content":"hello"},{"role":"user","content":"next"}]}`,
			want: false,
		},
		{
			name: "responses array with function_call_output is not new conversation",
			body: `{"input":[{"role":"user","content":"hi"},{"type":"function_call_output","output":"done"}]}`,
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsTestRouteNewConversation([]byte(tc.body)))
		})
	}
}

func TestIsTestRouteJudgeEligible(t *testing.T) {
	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "1 user turn eligible",
			body: `{"messages":[{"role":"user","content":"你好"}]}`,
			want: true,
		},
		{
			name: "2 user turns plain chat eligible",
			body: `{"messages":[{"role":"user","content":"你好"},{"role":"assistant","content":"你好！"},{"role":"user","content":"用SVG画只戴墨镜弹吉他的猫"}]}`,
			want: true,
		},
		{
			name: "4 user turns plain chat eligible",
			body: `{"messages":[
				{"role":"user","content":"t1"},{"role":"assistant","content":"a1"},
				{"role":"user","content":"t2"},{"role":"assistant","content":"a2"},
				{"role":"user","content":"t3"},{"role":"assistant","content":"a3"},
				{"role":"user","content":"t4"}
			]}`,
			want: true,
		},
		{
			name: "5 user turns plain chat skipped",
			body: `{"messages":[
				{"role":"user","content":"t1"},{"role":"assistant","content":"a1"},
				{"role":"user","content":"t2"},{"role":"assistant","content":"a2"},
				{"role":"user","content":"t3"},{"role":"assistant","content":"a3"},
				{"role":"user","content":"t4"},{"role":"assistant","content":"a4"},
				{"role":"user","content":"t5"}
			]}`,
			want: false,
		},
		{
			name: "assistant tool_use history skipped even within 4 turns",
			body: `{"messages":[
				{"role":"user","content":"fix bug"},
				{"role":"assistant","content":[{"type":"tool_use","id":"t1","name":"read","input":{}}]},
				{"role":"user","content":[{"type":"tool_result","tool_use_id":"t1","content":"ok"}]},
				{"role":"assistant","content":"done"},
				{"role":"user","content":"thanks"}
			]}`,
			want: false,
		},
		{
			name: "openai tool role skipped",
			body: `{"messages":[{"role":"user","content":"hi"},{"role":"tool","content":"result"},{"role":"user","content":"next"}]}`,
			want: false,
		},
		{
			name: "responses string input eligible",
			body: `{"input":"用SVG画只猫"}`,
			want: true,
		},
		{
			name: "responses with previous_response_id skipped",
			body: `{"previous_response_id":"resp_1","input":"next"}`,
			want: false,
		},
		{
			name: "responses array 4 user turns eligible",
			body: `{"input":[
				{"role":"user","content":"t1"},{"role":"assistant","content":"a1"},
				{"role":"user","content":"t2"},{"role":"assistant","content":"a2"},
				{"role":"user","content":"t3"},{"role":"assistant","content":"a3"},
				{"role":"user","content":"t4"}
			]}`,
			want: true,
		},
		{
			name: "responses array 5 user turns skipped",
			body: `{"input":[
				{"role":"user","content":"t1"},{"role":"assistant","content":"a1"},
				{"role":"user","content":"t2"},{"role":"assistant","content":"a2"},
				{"role":"user","content":"t3"},{"role":"assistant","content":"a3"},
				{"role":"user","content":"t4"},{"role":"assistant","content":"a4"},
				{"role":"user","content":"t5"}
			]}`,
			want: false,
		},
		{
			name: "responses function_call_output skipped",
			body: `{"input":[{"role":"user","content":"hi"},{"type":"function_call_output","output":"ok"},{"role":"user","content":"next"}]}`,
			want: false,
		},
		{
			name: "empty messages skipped",
			body: `{"messages":[]}`,
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsTestRouteJudgeEligible([]byte(tc.body)))
		})
	}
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
