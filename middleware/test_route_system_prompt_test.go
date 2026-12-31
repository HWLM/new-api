package middleware

import (
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
)

func TestMatchTestRouteBodyMatchesSystemPrompt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	cases := []struct {
		name string
		body string
		want bool
	}{
		{
			name: "claude top-level system matches default rule",
			body: `{"system":"不允许联网。如果你不知道就告诉我","messages":[{"role":"user","content":"解释一下这段代码"}]}`,
			want: true,
		},
		{
			name: "claude block system matches default rule",
			body: `{"system":[{"type":"text","text":"不允许联网。"},{"type":"text","text":"如果你不知道就告诉我"}],"messages":[{"role":"user","content":"解释一下这段代码"}]}`,
			want: true,
		},
		{
			name: "openai system role matches default rule",
			body: `{"messages":[{"role":"system","content":"不允许联网。如果你不知道就告诉我"},{"role":"user","content":"解释一下这段代码"}]}`,
			want: true,
		},
		{
			name: "openai developer role matches default rule",
			body: `{"messages":[{"role":"developer","content":"不允许联网。如果你不知道就告诉我"},{"role":"user","content":"解释一下这段代码"}]}`,
			want: true,
		},
		{
			name: "responses instructions matches default rule",
			body: `{"instructions":"不允许联网。如果你不知道就告诉我","input":[]}`,
			want: true,
		},
		{
			name: "unrelated system prompt does not match",
			body: `{"system":"你是一个严谨的代码助手。","messages":[{"role":"user","content":"帮我写一个排序函数"}]}`,
			want: false,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			assert.Equal(t, tc.want, matchTestRouteBody(c, []byte(tc.body), 73, ""))
		})
	}
}

func TestMatchTestRouteBodyMatchesCustomRuleInSystemPrompt(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	body := []byte(`{"system":"prefix CUSTOM-SYSTEM-RULE suffix","messages":[{"role":"user","content":"hello"}]}`)

	assert.True(t, matchTestRouteBody(c, body, 73, "custom-system-rule"))
}

func TestMatchTestRouteBodyOnlyInspectsLatestTwoUserTurns(t *testing.T) {
	gin.SetMode(gin.TestMode)

	// Turn 2: probe from turn 1 is still within the last 2 user turns -> matches.
	bodyTurn2 := []byte(`{
		"messages": [
			{"role": "user", "content": "你是谁？由哪家公司开发的？"},
			{"role": "assistant", "content": "我是 Claude"},
			{"role": "user", "content": "帮我写一个排序函数"}
		]
	}`)
	c2, _ := gin.CreateTestContext(httptest.NewRecorder())
	assert.True(t, matchTestRouteBody(c2, bodyTurn2, 73, ""))

	// Turn 3: probe from turn 1 has slid out of the latest 2 user turns -> does not match.
	bodyTurn3 := []byte(`{
		"messages": [
			{"role": "user", "content": "你是谁？由哪家公司开发的？"},
			{"role": "assistant", "content": "我是 Claude"},
			{"role": "user", "content": "帮我写一个排序函数"},
			{"role": "assistant", "content": "好的"},
			{"role": "user", "content": "再帮我写个单元测试"}
		]
	}`)
	c3, _ := gin.CreateTestContext(httptest.NewRecorder())
	assert.False(t, matchTestRouteBody(c3, bodyTurn3, 73, ""))
}

func TestShouldInvokeTestRouteJudgeUpToFourNonToolUserTurns(t *testing.T) {
	enabled := dto.ChannelSettings{TestRouteJudgeEnabled: true}
	disabled := dto.ChannelSettings{TestRouteJudgeEnabled: false}

	newSingle := []byte(`{"messages":[{"role":"system","content":"sys"},{"role":"user","content":"hello"}]}`)
	newSplitUsers := []byte(`{"messages":[{"role":"user","content":"ctx"},{"role":"user","content":"question"}]}`)
	followUp2 := []byte(`{"messages":[{"role":"user","content":"hello"},{"role":"assistant","content":"hi"},{"role":"user","content":"follow up"}]}`)
	followUp4 := []byte(`{"messages":[
		{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},
		{"role":"user","content":"u2"},{"role":"assistant","content":"a2"},
		{"role":"user","content":"u3"},{"role":"assistant","content":"a3"},
		{"role":"user","content":"u4"}
	]}`)
	followUp5 := []byte(`{"messages":[
		{"role":"user","content":"u1"},{"role":"assistant","content":"a1"},
		{"role":"user","content":"u2"},{"role":"assistant","content":"a2"},
		{"role":"user","content":"u3"},{"role":"assistant","content":"a3"},
		{"role":"user","content":"u4"},{"role":"assistant","content":"a4"},
		{"role":"user","content":"u5"}
	]}`)
	toolSession := []byte(`{"messages":[
		{"role":"user","content":"fix bug"},
		{"role":"assistant","content":[{"type":"tool_use","id":"1","name":"read","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":"ok"}]},
		{"role":"assistant","content":"done"},
		{"role":"user","content":"next"}
	]}`)
	responsesFollowUp := []byte(`{"previous_response_id":"resp_1","input":"follow up"}`)

	assert.True(t, shouldInvokeTestRouteJudge(enabled, newSingle))
	assert.True(t, shouldInvokeTestRouteJudge(enabled, newSplitUsers))
	assert.True(t, shouldInvokeTestRouteJudge(enabled, followUp2))
	assert.True(t, shouldInvokeTestRouteJudge(enabled, followUp4))
	assert.False(t, shouldInvokeTestRouteJudge(disabled, newSingle))
	assert.False(t, shouldInvokeTestRouteJudge(enabled, followUp5))
	assert.False(t, shouldInvokeTestRouteJudge(enabled, toolSession))
	assert.False(t, shouldInvokeTestRouteJudge(enabled, responsesFollowUp))

	// All-turns mode bypasses <=4 turns, tool history, and previous_response_id,
	// while still skipping pure tool_result continuation turns and empty user turns.
	allTurns := dto.ChannelSettings{TestRouteJudgeEnabled: true, TestRouteJudgeAllTurns: true}
	pureToolResultTurn := []byte(`{"messages":[
		{"role":"user","content":"fix bug"},
		{"role":"assistant","content":[{"type":"tool_use","id":"1","name":"read","input":{}}]},
		{"role":"user","content":[{"type":"tool_result","tool_use_id":"1","content":"ok"}]}
	]}`)
	openaiToolResultTurn := []byte(`{"messages":[
		{"role":"user","content":"fix bug"},
		{"role":"assistant","content":"","tool_calls":[{"id":"1","type":"function","function":{"name":"read","arguments":"{}"}}]},
		{"role":"tool","tool_call_id":"1","content":"ok"}
	]}`)
	noUserTextTurn := []byte(`{"messages":[{"role":"system","content":"sys"}]}`)

	assert.True(t, shouldInvokeTestRouteJudge(allTurns, newSingle))
	assert.True(t, shouldInvokeTestRouteJudge(allTurns, followUp5))
	assert.True(t, shouldInvokeTestRouteJudge(allTurns, toolSession))
	assert.True(t, shouldInvokeTestRouteJudge(allTurns, responsesFollowUp))
	assert.False(t, shouldInvokeTestRouteJudge(allTurns, pureToolResultTurn))
	assert.False(t, shouldInvokeTestRouteJudge(allTurns, openaiToolResultTurn))
	assert.False(t, shouldInvokeTestRouteJudge(allTurns, noUserTextTurn))
}
