package claude

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newStopSequenceTestContext(t *testing.T, sequences []string) (*httptest.ResponseRecorder, *gin.Context) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	storePureClaudeStopSequences(c, &dto.ClaudeRequest{StopSequences: sequences})
	return w, c
}

func TestPureClaudeStopSequencesNonStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	thinkingText := "thinking text"
	answer := "Hello STOP world"
	w, c := newStopSequenceTestContext(t, []string{"STOP"})
	_ = w
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "claude-opus-5-5"},
		RelayFormat: types.RelayFormatClaude,
	}
	response := &dto.ClaudeResponse{
		Type: "message",
		Content: []dto.ClaudeMediaMessage{
			{Type: "thinking", Thinking: &thinkingText, Signature: "sig"},
			{Type: "text", Text: &answer},
		},
		StopReason: "end_turn",
		Usage:      &dto.ClaudeUsage{InputTokens: 10, OutputTokens: 100},
	}

	require.True(t, applyPureClaudeStopSequencesNonStream(c, info, response))

	require.Len(t, response.Content, 2)
	assert.Equal(t, "thinking", response.Content[0].Type)
	assert.Equal(t, "thinking text", *response.Content[0].Thinking)
	assert.Equal(t, "sig", response.Content[0].Signature)
	assert.Equal(t, "Hello ", *response.Content[1].Text)
	assert.Equal(t, "stop_sequence", response.StopReason)
	require.NotNil(t, response.StopSequence)
	assert.Equal(t, "STOP", *response.StopSequence)
	assert.True(t, response.Usage.OutputTokens < 100)
}

func TestPureClaudeStopSequencesNonStreamNoMatch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	answer := "Hello world"
	_, c := newStopSequenceTestContext(t, []string{"STOP"})
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{UpstreamModelName: "claude-opus-5-5"}}
	response := &dto.ClaudeResponse{
		Type:       "message",
		Content:    []dto.ClaudeMediaMessage{{Type: "text", Text: &answer}},
		StopReason: "end_turn",
	}

	require.False(t, applyPureClaudeStopSequencesNonStream(c, info, response))
	assert.Equal(t, "end_turn", response.StopReason)
	assert.Equal(t, "Hello world", *response.Content[0].Text)
}

func TestPureClaudeStopSequencesStream(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		messageStart  = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","usage":{"input_tokens":10,"output_tokens":0}}}`
		thinkingStart = `{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`
		thinkingDelta = `{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"Let me think"}}`
		thinkingStop  = `{"type":"content_block_stop","index":0}`
		textStart     = `{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`
		textDeltaOne  = `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Hello ST"}}`
		textDeltaTwo  = `{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"OP world"}}`
	)
	w, c := newStopSequenceTestContext(t, []string{"STOP"})
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "claude-opus-5-5",
			ChannelSetting:    dto.ChannelSettings{PureClaude: true},
		},
		RelayFormat: types.RelayFormatClaude,
	}
	claudeInfo := &ClaudeResponseInfo{ResponseId: "msg_1", Created: 1, Model: "claude-opus-5-5", Usage: &dto.Usage{}}

	for _, event := range []string{messageStart, thinkingStart, thinkingDelta, thinkingStop, textStart, textDeltaOne} {
		require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, event))
	}
	assert.False(t, common.GetContextKeyBool(c, constant.ContextKeyPureClaudeStopSequenceStopped))
	bodyBefore := w.Body.String()
	assert.Contains(t, bodyBefore, "Hello ")
	assert.NotContains(t, bodyBefore, `"op world"`)

	require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, textDeltaTwo))

	assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyPureClaudeStopSequenceStopped))
	assert.True(t, claudeInfo.Done)
	body := w.Body.String()
	assert.Contains(t, body, `"stop_reason":"stop_sequence"`)
	assert.Contains(t, body, `"stop_sequence":"STOP"`)
	assert.Contains(t, body, `"type":"message_stop"`)
	assert.NotContains(t, body, "OP world")
	assert.Contains(t, body, "Let me think")
}

func TestPureClaudeStopSequencesStreamPreservesKiroCacheUsageInMessageDelta(t *testing.T) {
	gin.SetMode(gin.TestMode)
	const (
		messageStart = `{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","usage":{"input_tokens":1100,"output_tokens":0}}}`
		textStart    = `{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`
		textDelta    = `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"Hello STOP world"}}`
	)
	w, c := newStopSequenceTestContext(t, []string{"STOP"})
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "claude-opus-5-5",
			ChannelSetting: dto.ChannelSettings{
				PureClaude:           true,
				PureClaudeKiroCompat: true,
			},
		},
		RelayFormat: types.RelayFormatClaude,
		KiroClaudeCache: &relaycommon.KiroClaudeCacheState{
			TotalSimulatedInput:         1000,
			SimulatedUncachedInput:      100,
			SimulatedCacheReadInput:     700,
			SimulatedCacheCreationInput: 200,
			SimulatedEphemeral5mInput:   200,
		},
	}
	claudeInfo := &ClaudeResponseInfo{ResponseId: "msg_1", Created: 1, Model: "claude-opus-5-5", Usage: &dto.Usage{}}

	for _, event := range []string{messageStart, textStart, textDelta} {
		require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, event))
	}

	assert.True(t, common.GetContextKeyBool(c, constant.ContextKeyPureClaudeStopSequenceStopped))
	body := w.Body.String()
	assert.Contains(t, body, `"stop_reason":"stop_sequence"`)
	assert.Contains(t, body, `"cache_read_input_tokens":770`)
	assert.Contains(t, body, `"cache_creation_input_tokens":220`)
	assert.Contains(t, body, `"ephemeral_5m_input_tokens":220`)
}
