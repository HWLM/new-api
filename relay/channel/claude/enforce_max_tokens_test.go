package claude

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
)

func testEnforceInfo(enabled bool, threshold int) *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "claude-opus-4-8",
			ChannelSetting: dto.ChannelSettings{
				EnforceMaxTokens:          enabled,
				EnforceMaxTokensThreshold: threshold,
			},
		},
		RelayFormat: types.RelayFormatClaude,
	}
}

func testKiroCompatEnforceInfo(enabled bool, threshold int) *relaycommon.RelayInfo {
	info := testEnforceInfo(enabled, threshold)
	info.ChannelSetting.PureClaude = true
	info.ChannelSetting.PureClaudeKiroCompat = true
	return info
}

func setCallerMaxTokens(c *gin.Context, n int) {
	common.SetContextKey(c, constant.ContextKeyCallerMaxTokens, n)
}

func TestEnforceMaxTokensTarget(t *testing.T) {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())

	assert.Equal(t, 0, enforceMaxTokensTarget(c, testEnforceInfo(false, 64)), "switch off")

	setCallerMaxTokens(c, 0)
	assert.Equal(t, 0, enforceMaxTokensTarget(c, testEnforceInfo(true, 64)), "no caller max_tokens")

	setCallerMaxTokens(c, 128)
	assert.Equal(t, 0, enforceMaxTokensTarget(c, testEnforceInfo(true, 64)), "above threshold")

	setCallerMaxTokens(c, 5)
	assert.Equal(t, 5, enforceMaxTokensTarget(c, testEnforceInfo(true, 64)), "within threshold")
}

func TestTruncateTextToTokens(t *testing.T) {
	model := "claude-opus-4-8"
	long := "This is a very long piece of English text that should span many more tokens than the tiny budget we give it."
	assert.True(t, service.EstimateTokenByModel(model, long) > 5)

	out := truncateTextToTokens(long, 5, model)
	assert.NotEmpty(t, out)
	assert.LessOrEqual(t, service.EstimateTokenByModel(model, out), 5)
	assert.True(t, strings.HasPrefix(long, out), "truncation must be a prefix")
}

func TestEnforceNonStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	long := "This is a very long piece of English text that should span many more tokens than the tiny budget we give it."

	newRecorder := func() (*httptest.ResponseRecorder, *gin.Context) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		return w, c
	}

	t.Run("text-only response is truncated", func(t *testing.T) {
		_, c := newRecorder()
		setCallerMaxTokens(c, 5)
		resp := &dto.ClaudeResponse{
			Type:       "message",
			StopReason: "end_turn",
			Content:    []dto.ClaudeMediaMessage{{Type: "text", Text: &long}},
			Usage:      &dto.ClaudeUsage{InputTokens: 19, OutputTokens: 100},
		}
		require.True(t, enforceNonStream(c, testEnforceInfo(true, 64), resp))
		assert.Equal(t, "max_tokens", resp.StopReason)
		require.Len(t, resp.Content, 1)
		assert.LessOrEqual(t, service.EstimateTokenByModel("claude-opus-4-8", resp.Content[0].GetText()), 5)
		assert.LessOrEqual(t, resp.Usage.OutputTokens, 5)
	})

	t.Run("above threshold is left alone", func(t *testing.T) {
		_, c := newRecorder()
		setCallerMaxTokens(c, 128)
		resp := &dto.ClaudeResponse{
			Type:       "message",
			StopReason: "end_turn",
			Content:    []dto.ClaudeMediaMessage{{Type: "text", Text: &long}},
			Usage:      &dto.ClaudeUsage{InputTokens: 19, OutputTokens: 100},
		}
		require.False(t, enforceNonStream(c, testEnforceInfo(true, 64), resp))
		assert.Equal(t, "end_turn", resp.StopReason)
	})

	t.Run("tool_use block is not truncated", func(t *testing.T) {
		_, c := newRecorder()
		setCallerMaxTokens(c, 5)
		resp := &dto.ClaudeResponse{
			Type:       "message",
			StopReason: "tool_use",
			Content: []dto.ClaudeMediaMessage{
				{Type: "tool_use", Name: "Bash", Input: map[string]any{"command": "ls"}},
			},
			Usage: &dto.ClaudeUsage{InputTokens: 19, OutputTokens: 100},
		}
		require.False(t, enforceNonStream(c, testEnforceInfo(true, 64), resp))
		assert.Equal(t, "tool_use", resp.StopReason)
	})

	t.Run("within budget is left alone", func(t *testing.T) {
		_, c := newRecorder()
		setCallerMaxTokens(c, 500)
		short := "hi"
		resp := &dto.ClaudeResponse{
			Type:       "message",
			StopReason: "end_turn",
			Content:    []dto.ClaudeMediaMessage{{Type: "text", Text: &short}},
			Usage:      &dto.ClaudeUsage{InputTokens: 19, OutputTokens: 1},
		}
		require.False(t, enforceNonStream(c, testEnforceInfo(true, 64), resp))
		assert.Equal(t, "end_turn", resp.StopReason)
	})
}

func TestEnforceStreamStepTruncates(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		messageStart   = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-8","usage":{"input_tokens":19,"output_tokens":0}}}`
		textBlockStart = `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
		textDelta      = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"This is a very long piece of English text that should span many more tokens than the tiny budget."}}`
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	setCallerMaxTokens(c, 5)
	info := testEnforceInfo(true, 64)
	claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}

	require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, messageStart))
	require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, textBlockStart))
	require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, textDelta))

	assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyEnforceMaxTokensStopped))
	assert.True(t, claudeInfo.Done)
	assert.LessOrEqual(t, claudeInfo.Usage.CompletionTokens, 5)
	assert.Greater(t, claudeInfo.Usage.CompletionTokens, 0)
	// Billing usage must reflect the truncated output token count, not the
	// message_start value of 0.
	require.NotNil(t, claudeInfo.Usage.BillingUsage)
	require.NotNil(t, claudeInfo.Usage.BillingUsage.ClaudeUsage)
	assert.Equal(t, claudeInfo.Usage.CompletionTokens, claudeInfo.Usage.BillingUsage.ClaudeUsage.OutputTokens)
	assert.Greater(t, claudeInfo.Usage.BillingUsage.ClaudeUsage.OutputTokens, 0)

	body := w.Body.String()
	assert.Contains(t, body, `"type":"content_block_stop"`)
	assert.Contains(t, body, `"stop_reason":"max_tokens"`)
	assert.Contains(t, body, `"type":"message_stop"`)
	// The truncated forward must not contain the full long sentence.
	assert.NotContains(t, body, "tiny budget.")
}

func TestEnforceStreamStepSkipsToolUse(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		messageStart   = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-8","usage":{"input_tokens":19,"output_tokens":0}}}`
		toolBlockStart = `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"Bash"}}`
		textBlockStart = `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`
		textDelta      = `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"This is a very long piece of English text that should span many more tokens than the tiny budget."}}`
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	setCallerMaxTokens(c, 5)
	info := testEnforceInfo(true, 64)
	claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}

	require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, messageStart))
	require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, toolBlockStart))
	require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, textBlockStart))
	require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, textDelta))

	// A tool_use block was seen → truncation is disabled for this stream.
	assert.False(t, common.GetContextKeyBool(c, constant.ContextKeyEnforceMaxTokensStopped))
	// The full text delta is forwarded untruncated.
	assert.Contains(t, w.Body.String(), "tiny budget.")
}

func TestEnforceStreamStepOpenAITruncates(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		messageStart   = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-8","usage":{"input_tokens":19,"output_tokens":0}}}`
		textBlockStart = `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
		textDelta      = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"This is a very long piece of English text that should span many more tokens than the tiny budget."}}`
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	setCallerMaxTokens(c, 5)
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "claude-opus-4-8",
			ChannelSetting: dto.ChannelSettings{
				EnforceMaxTokens:          true,
				EnforceMaxTokensThreshold: 64,
			},
		},
		RelayFormat: types.RelayFormatOpenAI,
	}
	claudeInfo := &ClaudeResponseInfo{ResponseId: "chatcmpl-test", Created: 123, Usage: &dto.Usage{}}

	require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, messageStart))
	require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, textBlockStart))
	require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, textDelta))

	assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyEnforceMaxTokensStopped))
	assert.True(t, claudeInfo.Done)
	assert.LessOrEqual(t, claudeInfo.Usage.CompletionTokens, 5)
	assert.Greater(t, claudeInfo.Usage.CompletionTokens, 0)
	require.NotNil(t, claudeInfo.Usage.BillingUsage)
	require.NotNil(t, claudeInfo.Usage.BillingUsage.ClaudeUsage)
	assert.Equal(t, claudeInfo.Usage.CompletionTokens, claudeInfo.Usage.BillingUsage.ClaudeUsage.OutputTokens)

	body := w.Body.String()
	assert.Contains(t, body, `"finish_reason":"length"`)
	// The truncated forward must not contain the full long sentence.
	assert.NotContains(t, body, "tiny budget.")
}

func TestEnforceNonStreamPreservesThinkingAndTruncatesText(t *testing.T) {
	gin.SetMode(gin.TestMode)
	long := "This is a very long piece of English text that should span many more tokens than the tiny budget we give it."
	thinking := "Let me think about this."
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	setCallerMaxTokens(c, 5)
	resp := &dto.ClaudeResponse{
		Type:       "message",
		StopReason: "end_turn",
		Content: []dto.ClaudeMediaMessage{
			{Type: "thinking", Thinking: &thinking, Signature: "sig"},
			{Type: "text", Text: &long},
		},
		Usage: &dto.ClaudeUsage{InputTokens: 19, OutputTokens: 100},
	}

	require.True(t, enforceNonStream(c, testKiroCompatEnforceInfo(true, 64), resp))

	require.Len(t, resp.Content, 2)
	assert.Equal(t, "thinking", resp.Content[0].Type)
	assert.Equal(t, thinking, *resp.Content[0].Thinking)
	assert.Equal(t, "sig", resp.Content[0].Signature)
	assert.LessOrEqual(t, service.EstimateTokenByModel("claude-opus-4-8", resp.Content[1].GetText()), 5)
	assert.Equal(t, "max_tokens", resp.StopReason)
}

func TestEnforceNonStreamKiroCompatOffSkipsThinkingResponse(t *testing.T) {
	gin.SetMode(gin.TestMode)
	long := "This is a very long piece of English text that should span many more tokens than the tiny budget we give it."
	thinking := "Let me think about this."
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	setCallerMaxTokens(c, 5)
	resp := &dto.ClaudeResponse{
		Type:       "message",
		StopReason: "end_turn",
		Content: []dto.ClaudeMediaMessage{
			{Type: "thinking", Thinking: &thinking, Signature: "sig"},
			{Type: "text", Text: &long},
		},
		Usage: &dto.ClaudeUsage{InputTokens: 19, OutputTokens: 100},
	}

	require.False(t, enforceNonStream(c, testEnforceInfo(true, 64), resp))

	require.Len(t, resp.Content, 2)
	assert.Equal(t, long, *resp.Content[1].Text)
	assert.Equal(t, "end_turn", resp.StopReason)
}

func TestEnforceStreamStepHandlesThinkingBlocks(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		messageStart   = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-8","usage":{"input_tokens":19,"output_tokens":0}}}`
		thinkingStart  = `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`
		thinkingDelta  = `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Let me think"}}`
		thinkingStop   = `{"type":"content_block_stop","index":0}`
		textBlockStart = `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`
		textDelta      = `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"This is a very long piece of English text that should span many more tokens than the tiny budget."}}`
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	setCallerMaxTokens(c, 5)
	info := testKiroCompatEnforceInfo(true, 64)
	claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}

	for _, event := range []string{messageStart, thinkingStart, thinkingDelta, thinkingStop, textBlockStart, textDelta} {
		require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, event))
	}

	assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyEnforceMaxTokensStopped))
	assert.True(t, claudeInfo.Done)
	body := w.Body.String()
	assert.Contains(t, body, "Let me think")
	assert.Contains(t, body, `"stop_reason":"max_tokens"`)
	assert.NotContains(t, body, "tiny budget.")
}

func TestEnforceStreamStepKiroCompatOffSkipsThinkingStream(t *testing.T) {
	gin.SetMode(gin.TestMode)

	const (
		messageStart   = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-8","usage":{"input_tokens":19,"output_tokens":0}}}`
		thinkingStart  = `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`
		thinkingDelta  = `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Let me think"}}`
		thinkingStop   = `{"type":"content_block_stop","index":0}`
		textBlockStart = `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`
		textDelta      = `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"This is a very long piece of English text that should span many more tokens than the tiny budget."}}`
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	setCallerMaxTokens(c, 5)
	info := testEnforceInfo(true, 64)
	claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}

	for _, event := range []string{messageStart, thinkingStart, thinkingDelta, thinkingStop, textBlockStart, textDelta} {
		require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, event))
	}

	assert.False(t, common.GetContextKeyBool(c, constant.ContextKeyEnforceMaxTokensStopped))
	assert.False(t, claudeInfo.Done)
	assert.Contains(t, w.Body.String(), "tiny budget.")
}

func TestEnforceStreamStepPreservesKiroCacheUsageInMessageDelta(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		messageStart   = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","usage":{"input_tokens":1100,"output_tokens":0}}}`
		textBlockStart = `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
		textDelta      = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"This is a very long piece of English text that should span many more tokens than the tiny budget."}}`
	)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	setCallerMaxTokens(c, 5)
	info := testKiroCompatEnforceInfo(true, 64)
	info.KiroClaudeCache = &relaycommon.KiroClaudeCacheState{
		TotalSimulatedInput:         1000,
		SimulatedUncachedInput:      100,
		SimulatedCacheReadInput:     700,
		SimulatedCacheCreationInput: 200,
		SimulatedEphemeral5mInput:   200,
	}
	claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}

	for _, event := range []string{messageStart, textBlockStart, textDelta} {
		require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, event))
	}

	assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyEnforceMaxTokensStopped))
	body := w.Body.String()
	assert.Contains(t, body, `"stop_reason":"max_tokens"`)
	assert.Contains(t, body, `"cache_read_input_tokens":770`)
	assert.Contains(t, body, `"cache_creation_input_tokens":220`)
	assert.Contains(t, body, `"ephemeral_5m_input_tokens":220`)
}
