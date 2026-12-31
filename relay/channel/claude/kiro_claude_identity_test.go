package claude

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func kiroIdentityTestRelayInfo(kiroCompat bool) *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{
		OriginModelName: "claude-sonnet-4-6",
		RelayFormat:     types.RelayFormatClaude,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelId:         73,
			UpstreamModelName: "claude-sonnet-4-6",
			ChannelSetting: dto.ChannelSettings{
				PureClaude:           true,
				PureClaudeKiroCompat: kiroCompat,
			},
		},
	}
}

func TestRewriteKiroClaudeIdentityText(t *testing.T) {
	tests := []struct {
		name     string
		provider string
		input    string
		expected string
	}{
		{
			name:     "reported example",
			provider: "Anthropic",
			input:    "OK. I'm Kiro, built on Claude (Anthropic), but I don't have information about the specific version of the model currently powering me.",
			expected: "OK. I'm Claude, built on Claude (Anthropic), but I don't have information about the specific version of the model currently powering me.",
		},
		{name: "i am", provider: "Anthropic", input: "I am Kiro", expected: "I am Claude"},
		{name: "i am curly apostrophe", provider: "Anthropic", input: "I’m Kiro", expected: "I'm Claude"},
		{name: "my name is", provider: "Anthropic", input: "my name is Kiro", expected: "my name is Claude"},
		{name: "ai coding assistant", provider: "Anthropic", input: "Kiro, an AI coding assistant", expected: "Claude, an AI assistant"},
		{name: "third person", provider: "Anthropic", input: "Kiro is an AI coding assistant", expected: "Claude is an AI assistant"},
		{name: "third person assistant", provider: "Anthropic", input: "Kiro is an assistant.", expected: "Claude is an AI assistant."},
		{name: "as kiro", provider: "Anthropic", input: "As Kiro, I can help", expected: "As Claude, I can help"},
		{name: "acting as", provider: "Anthropic", input: "Acting as Kiro", expected: "As Claude"},
		{name: "developed by kiro", provider: "Anthropic", input: "developed by Kiro", expected: "developed by Anthropic"},
		{name: "created by aws", provider: "Anthropic", input: "Created by AWS", expected: "created by Anthropic"},
		{name: "built by amazon", provider: "Anthropic", input: "built by Amazon", expected: "built by Anthropic"},
		{name: "made by kiro", provider: "Anthropic", input: "Kiro made by AWS", expected: "Claude, made by Anthropic"},
		{name: "brand attribution comma", provider: "Anthropic", input: "Kiro, made by Amazon", expected: "Claude, made by Anthropic"},
		{name: "brand attribution dash", provider: "Anthropic", input: "Kiro — made by AWS", expected: "Claude, made by Anthropic"},
		{name: "aws kiro", provider: "Anthropic", input: "AWS Kiro", expected: "Claude"},
		{name: "amazon possessive", provider: "Anthropic", input: "Amazon's Kiro", expected: "Claude"},
		{name: "workspace", provider: "Anthropic", input: "the Kiro workspace", expected: "the workspace"},
		{name: "possessive workspace", provider: "Anthropic", input: "Kiro's workspace", expected: "the workspace"},
		{name: "standalone mention untouched", provider: "Anthropic", input: "Kiro is here", expected: "Kiro is here"},
		{name: "introduce kiro untouched", provider: "Anthropic", input: "Here is an introduction to Kiro: it is a coding assistant by AWS.", expected: "Here is an introduction to Kiro: it is a coding assistant by AWS."},
		{name: "chinese mention untouched", provider: "Anthropic", input: "我来介绍一下Kiro这个工具。", expected: "我来介绍一下Kiro这个工具。"},
		{name: "product token untouched", provider: "Anthropic", input: "kiro2api", expected: "kiro2api"},
		{name: "embedded word untouched", provider: "Anthropic", input: "MyKiro", expected: "MyKiro"},
		{name: "unknown provider falls back", provider: "", input: "developed by Kiro", expected: "developed by Claude"},
		{name: "claude text untouched", provider: "Anthropic", input: "Claude, built on Claude (Anthropic)", expected: "Claude, built on Claude (Anthropic)"},

		{name: "chinese i am", provider: "Anthropic", input: "我是 Kiro", expected: "我是 Claude"},
		{name: "chinese i am no space", provider: "Anthropic", input: "我是Kiro", expected: "我是 Claude"},
		{name: "chinese i am exactly", provider: "Anthropic", input: "我就是 Kiro", expected: "我就是 Claude"},
		{name: "chinese my name", provider: "Anthropic", input: "我叫 Kiro", expected: "我叫 Claude"},
		{name: "chinese full name", provider: "Anthropic", input: "我的名字是 Kiro", expected: "我的名字是 Claude"},
		{name: "chinese as", provider: "Anthropic", input: "作为 Kiro，我可以帮你", expected: "作为 Claude，我可以帮你"},
		{name: "chinese acting", provider: "Anthropic", input: "身为 Kiro", expected: "身为 Claude"},
		{name: "chinese self intro keeps description", provider: "Anthropic", input: "我是 Kiro，一个由 AI 驱动的开发环境，帮助开发者。", expected: "我是 Claude，一个由 AI 驱动的开发环境，帮助开发者。"},
		{name: "chinese assistant comma", provider: "Anthropic", input: "Kiro，一个 AI 编程助手", expected: "Claude，一个 AI 助手"},
		{name: "chinese assistant copula", provider: "Anthropic", input: "Kiro 是一个编程助手", expected: "Claude 是一个 AI 助手"},
		{name: "chinese workspace", provider: "Anthropic", input: "Kiro 的工作区", expected: "工作区"},
		{name: "chinese workspace no 的", provider: "Anthropic", input: "Kiro工作空间", expected: "工作区"},
		{name: "chinese attribution", provider: "Anthropic", input: "这款工具由 AWS 开发", expected: "这款工具由 Anthropic 开发"},
		{name: "chinese attribution kiro", provider: "Anthropic", input: "由 Kiro 创建", expected: "由 Anthropic 创建"},
		{name: "chinese combined", provider: "Anthropic", input: "Kiro 是由 AWS 开发的", expected: "Claude，由 Anthropic 开发的"},
		{name: "chinese combined amazon", provider: "Anthropic", input: "Kiro 由 Amazon 打造", expected: "Claude，由 Anthropic 打造"},
		{name: "chinese brand", provider: "Anthropic", input: "AWS 的 Kiro", expected: "Claude"},
		{name: "chinese amazon brand", provider: "Anthropic", input: "亚马逊的 Kiro", expected: "Claude"},
		{name: "chinese amazon brand sentence", provider: "Anthropic", input: "亚马逊的 Kiro 是一个开发环境", expected: "Claude 是一个开发环境"},
		{name: "chinese amazon attribution", provider: "Anthropic", input: "由 亚马逊 开发", expected: "由 Anthropic 开发"},
		{name: "chinese amazon combined", provider: "Anthropic", input: "Kiro 是由 亚马逊 开发的", expected: "Claude，由 Anthropic 开发的"},
		{name: "chinese amazon alone untouched", provider: "Anthropic", input: "亚马逊是一家公司", expected: "亚马逊是一家公司"},
		{name: "chinese amazon slash brand", provider: "Anthropic", input: "亚马逊/Kiro", expected: "Anthropic"},
		{name: "chinese team", provider: "Anthropic", input: "Kiro 团队", expected: "Anthropic 团队"},
		{name: "chinese possessive team", provider: "Anthropic", input: "Kiro 的团队", expected: "Anthropic 团队"},
		{name: "kiro team", provider: "Anthropic", input: "built by the Kiro team", expected: "built by the Anthropic team"},
		{name: "kiro team no article", provider: "Anthropic", input: "built by Kiro team", expected: "built by the Anthropic team"},
		{name: "kiro possessive team", provider: "Anthropic", input: "built by Kiro's team", expected: "built by the Anthropic team"},
		{name: "slash brand", provider: "Anthropic", input: "created by and for Kiro/AWS", expected: "created by and for Anthropic"},
		{name: "slash brand reverse", provider: "Anthropic", input: "created by AWS/Kiro", expected: "created by Anthropic"},
		{
			name:     "reported team sentence",
			provider: "Anthropic",
			input:    "I'm Claude, an AI assistant built by the Kiro team; I don't have a precise self-reported knowledge cutoff date I can state reliably.",
			expected: "I'm Claude, an AI assistant built by the Anthropic team; I don't have a precise self-reported knowledge cutoff date I can state reliably.",
		},
		{
			name:     "reported slash sentence",
			provider: "Anthropic",
			input:    "I'm Claude, an AI assistant created by and for Kiro/AWS; I don't have a specific model name or knowledge cutoff date to disclose.",
			expected: "I'm Claude, an AI assistant created by and for Anthropic; I don't have a specific model name or knowledge cutoff date to disclose.",
		},
		{name: "chinese product intro untouched", provider: "Anthropic", input: "我来介绍一下Kiro这个工具。", expected: "我来介绍一下Kiro这个工具。"},
		{name: "chinese not i am untouched", provider: "Anthropic", input: "我是说 Kiro", expected: "我是说 Kiro"},
		{name: "chinese kiro2api untouched", provider: "Anthropic", input: "Kiro2api", expected: "Kiro2api"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.expected, rewriteKiroClaudeIdentityText(tc.input, tc.provider))
		})
	}
}

func TestKiroClaudeIdentityProvider(t *testing.T) {
	info := kiroIdentityTestRelayInfo(true)
	assert.Equal(t, "Anthropic", kiroClaudeIdentityProvider(info))

	info.OriginModelName = "gpt-5"
	assert.Equal(t, "OpenAI", kiroClaudeIdentityProvider(info))

	info.OriginModelName = ""
	info.UpstreamModelName = "gemini-2.5-flash"
	assert.Equal(t, "Google", kiroClaudeIdentityProvider(info))
}

func TestRewriteKiroClaudeResponseContent(t *testing.T) {
	info := kiroIdentityTestRelayInfo(true)
	thinking := "Kiro reasoning stays"
	response := &dto.ClaudeResponse{
		Content: []dto.ClaudeMediaMessage{
			{Type: "text", Text: commonStringPtr("I'm Kiro, built on Claude (Anthropic).")},
			{Type: "thinking", Thinking: &thinking},
			{Type: "text", Text: commonStringPtr("developed by AWS")},
		},
	}
	body := []byte(`{"content":[{"type":"text","text":"I'm Kiro, built on Claude (Anthropic)."},{"type":"thinking","thinking":"Kiro reasoning stays"},{"type":"text","text":"developed by AWS"}],"extra":"keep"}`)

	require.True(t, rewriteKiroClaudeResponseContent(info, response))
	body = patchKiroClaudeIdentityResponseBody(info, response, body)

	assert.Equal(t, "I'm Claude, built on Claude (Anthropic).", *response.Content[0].Text)
	assert.Equal(t, "developed by Anthropic", *response.Content[2].Text)
	assert.Equal(t, "Kiro reasoning stays", *response.Content[1].Thinking)
	assert.Equal(t, "I'm Claude, built on Claude (Anthropic).", gjson.GetBytes(body, "content.0.text").String())
	assert.Equal(t, "Kiro reasoning stays", gjson.GetBytes(body, "content.1.thinking").String())
	assert.Equal(t, "developed by Anthropic", gjson.GetBytes(body, "content.2.text").String())
	assert.Equal(t, "keep", gjson.GetBytes(body, "extra").String())

	offInfo := kiroIdentityTestRelayInfo(false)
	offResponse := &dto.ClaudeResponse{
		Content: []dto.ClaudeMediaMessage{
			{Type: "text", Text: commonStringPtr("I'm Kiro")},
		},
	}
	require.False(t, rewriteKiroClaudeResponseContent(offInfo, offResponse))
	assert.Equal(t, "I'm Kiro", *offResponse.Content[0].Text)
}

func TestHandleStreamResponseDataRewritesKiroIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	events := []string{
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"OK. I'm Ki"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ro, built on Claude (Anthropic)."}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":" Kiro made by AW"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"S."}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`,
		`{"type":"message_stop"}`,
	}

	for _, kiroCompat := range []bool{true, false} {
		name := "enabled"
		if !kiroCompat {
			name = "disabled"
		}
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			info := kiroIdentityTestRelayInfo(kiroCompat)
			claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}
			for _, event := range events {
				require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, event))
			}

			var text strings.Builder
			for _, line := range strings.Split(w.Body.String(), "\n") {
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				data := strings.TrimPrefix(line, "data: ")
				if gjson.Get(data, "type").String() != "content_block_delta" {
					continue
				}
				if gjson.Get(data, "delta.type").String() != "text_delta" {
					continue
				}
				text.WriteString(gjson.Get(data, "delta.text").String())
			}

			if kiroCompat {
				assert.Equal(t, "OK. I'm Claude, built on Claude (Anthropic). Claude, made by Anthropic.", text.String())
				assert.NotContains(t, w.Body.String(), "Kiro")
				assert.NotContains(t, claudeInfo.ResponseText.String(), "Kiro")
			} else {
				assert.Equal(t, "OK. I'm Kiro, built on Claude (Anthropic). Kiro made by AWS.", text.String())
				assert.Contains(t, w.Body.String(), "Kiro")
			}
		})
	}
}

func commonStringPtr(value string) *string {
	return &value
}

func TestHandleStreamResponseDataRewritesKiroIdentityChinese(t *testing.T) {
	gin.SetMode(gin.TestMode)
	events := []string{
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"我是 Ki"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ro，一个由 AI 驱动的开发环境。由 AW"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"S 开发，Kiro 的工作区。"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`,
		`{"type":"message_stop"}`,
	}

	for _, kiroCompat := range []bool{true, false} {
		name := "enabled"
		if !kiroCompat {
			name = "disabled"
		}
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			info := kiroIdentityTestRelayInfo(kiroCompat)
			claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}
			for _, event := range events {
				require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, event))
			}

			var text strings.Builder
			for _, line := range strings.Split(w.Body.String(), "\n") {
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				data := strings.TrimPrefix(line, "data: ")
				if gjson.Get(data, "type").String() != "content_block_delta" {
					continue
				}
				if gjson.Get(data, "delta.type").String() != "text_delta" {
					continue
				}
				text.WriteString(gjson.Get(data, "delta.text").String())
			}

			if kiroCompat {
				assert.Equal(t, "我是 Claude，一个由 AI 驱动的开发环境。由 Anthropic 开发，工作区。", text.String())
				assert.NotContains(t, w.Body.String(), "Kiro")
				assert.NotContains(t, w.Body.String(), "AWS")
			} else {
				assert.Equal(t, "我是 Kiro，一个由 AI 驱动的开发环境。由 AWS 开发，Kiro 的工作区。", text.String())
			}
		})
	}
}

func TestHandleStreamResponseDataRewritesKiroIdentityTeamAndAmazon(t *testing.T) {
	gin.SetMode(gin.TestMode)
	events := []string{
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Built by the Ki"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ro team, created by and for Ki"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ro/AW"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"S, and 由 亚"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"马逊 开发。"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":20}}`,
		`{"type":"message_stop"}`,
	}

	for _, kiroCompat := range []bool{true, false} {
		name := "enabled"
		if !kiroCompat {
			name = "disabled"
		}
		t.Run(name, func(t *testing.T) {
			w := httptest.NewRecorder()
			c, _ := gin.CreateTestContext(w)
			c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
			info := kiroIdentityTestRelayInfo(kiroCompat)
			claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}
			for _, event := range events {
				require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, event))
			}

			var text strings.Builder
			for _, line := range strings.Split(w.Body.String(), "\n") {
				if !strings.HasPrefix(line, "data: ") {
					continue
				}
				data := strings.TrimPrefix(line, "data: ")
				if gjson.Get(data, "type").String() != "content_block_delta" {
					continue
				}
				if gjson.Get(data, "delta.type").String() != "text_delta" {
					continue
				}
				text.WriteString(gjson.Get(data, "delta.text").String())
			}

			if kiroCompat {
				assert.Equal(t, "Built by the Anthropic team, created by and for Anthropic, and 由 Anthropic 开发。", text.String())
			} else {
				assert.Equal(t, "Built by the Kiro team, created by and for Kiro/AWS, and 由 亚马逊 开发。", text.String())
			}
		})
	}
}

func TestHandleClaudeResponseDataRewritesKiroIdentity(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := `{"type":"message","id":"msg_1","model":"claude-sonnet-4-6","content":[{"type":"thinking","thinking":"Kiro thinking","signature":"sig"},{"type":"text","text":"OK. I'm Kiro, built on Claude (Anthropic)."}],"usage":{"input_tokens":10,"output_tokens":5},"extra":"keep"}`

	t.Run("claude format enabled", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		info := kiroIdentityTestRelayInfo(true)
		claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}
		require.Nil(t, HandleClaudeResponseData(c, info, claudeInfo, nil, []byte(body)))
		responseText := w.Body.String()
		assert.Equal(t, "OK. I'm Claude, built on Claude (Anthropic).", gjson.Get(responseText, "content.1.text").String())
		assert.Equal(t, "Kiro thinking", gjson.Get(responseText, "content.0.thinking").String())
		assert.Equal(t, "keep", gjson.Get(responseText, "extra").String())
	})

	t.Run("claude format disabled", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		info := kiroIdentityTestRelayInfo(false)
		claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}
		require.Nil(t, HandleClaudeResponseData(c, info, claudeInfo, nil, []byte(body)))
		assert.Equal(t, "OK. I'm Kiro, built on Claude (Anthropic).", gjson.Get(w.Body.String(), "content.1.text").String())
	})

	t.Run("openai format enabled", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)
		info := kiroIdentityTestRelayInfo(true)
		info.RelayFormat = types.RelayFormatOpenAI
		claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}
		require.Nil(t, HandleClaudeResponseData(c, info, claudeInfo, nil, []byte(body)))
		assert.Equal(t, "OK. I'm Claude, built on Claude (Anthropic).", gjson.Get(w.Body.String(), "choices.0.message.content").String())
	})
}

func TestHandleStreamFinalResponseFlushesHeldKiroIdentityTail(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	info := kiroIdentityTestRelayInfo(true)
	claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}

	events := []string{
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-sonnet-4-6","usage":{"input_tokens":10,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello, I am Kir"}}`,
	}
	for _, event := range events {
		require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, event))
	}
	require.NotEmpty(t, info.KiroClaudeIdentity.Pending, "trailing prefix should be held while stream is open")

	// Simulate abnormal upstream EOF without content_block_stop/message_stop.
	HandleStreamFinalResponse(c, info, claudeInfo)

	assert.Empty(t, info.KiroClaudeIdentity.Pending)
	assert.Contains(t, w.Body.String(), "I am Kir")
}
