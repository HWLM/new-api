package claude

import (
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func collectCapturedSignatures(t *testing.T) (*[]*model.ClaudeSignature, func()) {
	t.Helper()
	var mu sync.Mutex
	var captured []*model.ClaudeSignature
	restore := service.SetClaudeSignatureSubmitHookForTest(func(row *model.ClaudeSignature) {
		mu.Lock()
		captured = append(captured, row)
		mu.Unlock()
	})
	t.Cleanup(restore)
	return &captured, restore
}

func newCaptureTestContext() *gin.Context {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	return c
}

func newCaptureRelayInfo(channelID int, originModel, upstreamModel string, format types.RelayFormat, setting dto.ChannelSettings) *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{
		OriginModelName: originModel,
		RelayFormat:     format,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelId:         channelID,
			UpstreamModelName: upstreamModel,
			ChannelSetting:    setting,
		},
	}
}

func TestCaptureClaudeSignaturesNonStream(t *testing.T) {
	captured, _ := collectCapturedSignatures(t)
	c := newCaptureTestContext()

	// Independent of PureClaude (PureClaude=false, SaveClaudeSignature=true).
	info := newCaptureRelayInfo(73, "claude-opus-5-5-alias", "claude-opus-5-5", types.RelayFormatClaude, dto.ChannelSettings{
		PureClaude:          false,
		SaveClaudeSignature: true,
	})

	body := []byte(`{
		"id":"msg_1",
		"type":"message",
		"role":"assistant",
		"model":"claude-opus-5-5-20260101",
		"content":[
			{"type":"thinking","thinking":"step 1","signature":"sig_block_1"},
			{"type":"redacted_thinking","data":"redacted_blob_ignored"},
			{"type":"thinking","thinking":"","signature":"sig_block_2"},
			{"type":"text","text":"done"}
		],
		"stop_reason":"end_turn",
		"usage":{"input_tokens":10,"output_tokens":5}
	}`)

	err := HandleClaudeResponseData(c, info, &ClaudeResponseInfo{Usage: &dto.Usage{}}, nil, body)
	require.Nil(t, err)

	require.Len(t, *captured, 2)
	assert.Equal(t, 73, (*captured)[0].ChannelId)
	assert.Equal(t, "claude-opus-5-5-20260101", (*captured)[0].ModelName)
	assert.Equal(t, "sig_block_1", (*captured)[0].Signature)
	assert.Equal(t, "sig_block_2", (*captured)[1].Signature)
}

func TestCaptureClaudeSignaturesSkipsWhenDisabledOrNonClaudeModel(t *testing.T) {
	captured, _ := collectCapturedSignatures(t)

	// Case 1: switch disabled
	c1 := newCaptureTestContext()
	infoOff := newCaptureRelayInfo(73, "claude-opus-5-5", "claude-opus-5-5", types.RelayFormatClaude, dto.ChannelSettings{
		SaveClaudeSignature: false,
	})
	bodyClaude := []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","content":[{"type":"thinking","thinking":"x","signature":"sig_off"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	require.Nil(t, HandleClaudeResponseData(c1, infoOff, &ClaudeResponseInfo{Usage: &dto.Usage{}}, nil, bodyClaude))
	assert.Empty(t, *captured)

	// Case 2: switch enabled, but non-Claude model
	c2 := newCaptureTestContext()
	infoNonClaude := newCaptureRelayInfo(73, "gpt-4o", "gpt-4o", types.RelayFormatClaude, dto.ChannelSettings{
		SaveClaudeSignature: true,
	})
	bodyNonClaude := []byte(`{"id":"msg_2","type":"message","role":"assistant","model":"gpt-4o","content":[{"type":"thinking","thinking":"x","signature":"sig_non_claude"}],"usage":{"input_tokens":1,"output_tokens":1}}`)
	require.Nil(t, HandleClaudeResponseData(c2, infoNonClaude, &ClaudeResponseInfo{Usage: &dto.Usage{}}, nil, bodyNonClaude))
	assert.Empty(t, *captured)
}

func TestCaptureClaudeSignaturesStreamChunkedAndFlush(t *testing.T) {
	captured, _ := collectCapturedSignatures(t)
	c := newCaptureTestContext()
	info := newCaptureRelayInfo(73, "claude-opus-5-5", "claude-opus-5-5", types.RelayFormatOpenAI, dto.ChannelSettings{
		SaveClaudeSignature: true,
	})
	claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}

	events := []string{
		`{"type":"message_start","message":{"id":"msg_s1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[],"usage":{"input_tokens":10,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"part1_"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"part2"}}`,
		`{"type":"content_block_stop","index":0}`,
		// Second thinking block without content_block_stop (must flush in HandleStreamFinalResponse)
		`{"type":"content_block_start","index":1,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"signature_delta","signature":"unclosed_sig"}}`,
	}

	for _, ev := range events {
		require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, ev))
	}
	// Block 0 flushed on content_block_stop; block 1 still buffered.
	require.Len(t, *captured, 1)
	assert.Equal(t, "part1_part2", (*captured)[0].Signature)
	assert.Equal(t, "claude-sonnet-5-5", (*captured)[0].ModelName)

	HandleStreamFinalResponse(c, info, claudeInfo)
	require.Len(t, *captured, 2)
	assert.Equal(t, "unclosed_sig", (*captured)[1].Signature)
}

func TestCaptureClaudeSignaturesFromJSONSchemaStreamReduction(t *testing.T) {
	captured, _ := collectCapturedSignatures(t)
	info := newCaptureRelayInfo(73, "claude-opus-5-5", "claude-opus-5-5", types.RelayFormatClaude, dto.ChannelSettings{
		SaveClaudeSignature: true,
	})

	reduced := reduceClaudeStream([]string{
		`{"type":"message_start","message":{"id":"msg_j1","model":"claude-opus-5-5","usage":{"input_tokens":5}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"schema_sig_a"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"_b"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"{\"ok\":true}"}}`,
		`{"type":"content_block_stop","index":1}`,
	})

	captureClaudeSignaturesFromStreamReduction(info, reduced)
	require.Len(t, *captured, 1)
	assert.Equal(t, "schema_sig_a_b", (*captured)[0].Signature)
	assert.Equal(t, "claude-opus-5-5", (*captured)[0].ModelName)
}
