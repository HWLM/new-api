package middleware

import (
	"net/http/httptest"
	"testing"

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
