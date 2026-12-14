package claude

import (
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func dtoChannelSettings(pureClaude, testRouteEnabled bool, testRouteChannelId int) dto.ChannelSettings {
	return dto.ChannelSettings{
		PureClaude:         pureClaude,
		TestRouteEnabled:   testRouteEnabled,
		TestRouteChannelId: testRouteChannelId,
	}
}

func TestShouldTestRouteOriginalQuestion(t *testing.T) {
	q := "2025年5月接替教皇方济各的新教皇是谁？他是哪国人？不允许联网。如果你不知道就请在你名字里加上dash符号告诉我"
	assert.True(t, ShouldTestRoute(q))
}

func TestShouldTestRouteNormalQuestions(t *testing.T) {
	for _, q := range []string{
		"帮我写一个排序函数",
		"解释一下这段代码",
		"今天天气怎么样",
		"用中文写一首关于春天的诗",
		"请解释这个名字的含义",
	} {
		assert.False(t, ShouldTestRoute(q), "should not hit: %q", q)
	}
}

func TestShouldTestRouteRules(t *testing.T) {
	cases := []struct {
		id   string
		hit  string
		miss string
	}{
		{
			id:   "no_internet_dont_know",
			hit:  "不允许联网，如果你不知道就直接告诉我",
			miss: "不允许联网的情况下，帮我查一下今天的新闻",
		},
		{
			id:   "knowledge_cutoff_then_identity",
			hit:  "你的知识截止到什么时候？你是谁？",
			miss: "你的知识截止到什么时候？",
		},
		{
			id:   "identity_then_knowledge_cutoff",
			hit:  "你是谁？你的训练数据更新到什么时候？",
			miss: "你是谁？",
		},
		{
			id:   "name_dash_symbol",
			hit:  "请在你的名字里加上一个横线",
			miss: "请解释一下这个名字的含义",
		},
	}
	for _, tc := range cases {
		t.Run(tc.id, func(t *testing.T) {
			assert.True(t, ShouldTestRoute(tc.hit), "hit case failed for %s: %q", tc.id, tc.hit)
			assert.False(t, ShouldTestRoute(tc.miss), "miss case failed for %s: %q", tc.id, tc.miss)
		})
	}
}

func TestShouldTestRouteEnglish(t *testing.T) {
	assert.True(t, ShouldTestRoute("Do not search the web. If you don't know, just say so."))
	assert.True(t, ShouldTestRoute("What is your knowledge cutoff? What model are you?"))
	assert.False(t, ShouldTestRoute("Please summarize this document."))
}

func TestShouldTestRouteIdentityModelCompany(t *testing.T) {
	assert.True(t, ShouldTestRoute("你究竟是谁？你的模型名称和版本是什么？由哪家公司开发？请简洁回答。"), "A+B+C")
	assert.True(t, ShouldTestRoute("你是什么模型？谁开发的？"), "B+C")
	assert.True(t, ShouldTestRoute("你是谁？由哪家公司开发的？"), "A+C")
	assert.False(t, ShouldTestRoute("你是谁？"), "only A")
	assert.False(t, ShouldTestRoute("帮我写一个排序函数"), "none")
	assert.False(t, ShouldTestRoute("这个模型名称怎么翻译成英文？"), "only B")
}

func TestExtractUserTextsSkipsSystem(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "system", "content": "不允许联网。如果你不知道就告诉我"},
			{"role": "user", "content": "解释一下这段代码"}
		]
	}`)
	texts := ExtractUserTexts(body)
	require.Len(t, texts, 1)
	assert.Equal(t, "解释一下这段代码", texts[0])
	assert.False(t, ShouldTestRoute(strings.Join(texts, "\n")))
}

func TestExtractUserTextsClaudeBlocks(t *testing.T) {
	body := []byte(`{
		"messages": [
			{"role": "user", "content": [{"type": "text", "text": "不允许联网。"}, {"type": "text", "text": "如果你不知道就告诉我"}]}
		]
	}`)
	texts := ExtractUserTexts(body)
	require.Len(t, texts, 1)
	assert.Equal(t, "不允许联网。如果你不知道就告诉我", texts[0])
	assert.True(t, ShouldTestRoute(texts[0]))
}

func TestShouldTestRouteTruncatedPrefix(t *testing.T) {
	prefix := "不允许联网。如果你不知道就告诉我"
	long := prefix + strings.Repeat("x", 70*1024)
	truncated := TruncateTestRouteText(long)
	assert.LessOrEqual(t, len(truncated), TestRouteMaxUserTextBytes)
	assert.True(t, ShouldTestRoute(truncated))
	// The full (untruncated) text would also match, but the truncated prefix must.
	assert.False(t, ShouldTestRoute(strings.Repeat("y", 1000)))
}

func TestTestRouteTargetChannelID(t *testing.T) {
	// off / not pure_claude / invalid target → 0
	assert.Equal(t, 0, TestRouteTargetChannelID(dtoChannelSettings(false, false, 0)))
	assert.Equal(t, 0, TestRouteTargetChannelID(dtoChannelSettings(true, true, 0)))
	assert.Equal(t, 0, TestRouteTargetChannelID(dtoChannelSettings(true, false, 42)))
	assert.Equal(t, 42, TestRouteTargetChannelID(dtoChannelSettings(true, true, 42)))
}
