package claude

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestShouldStripTestRouteThinkingMatchesOnlyMarkedTargetChannel(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	infoTarget := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 200}}
	infoOrig := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelId: 100}}

	assert.False(t, ShouldStripTestRouteThinking(c, infoTarget))

	common.SetContextKey(c, constant.ContextKeyTestRouteStripThinkingTargetChannelId, 200)
	assert.True(t, ShouldStripTestRouteThinking(c, infoTarget))
	assert.False(t, ShouldStripTestRouteThinking(c, infoOrig))

	common.SetContextKey(c, constant.ContextKeyTestRouteStripThinkingTargetChannelId, 0)
	assert.False(t, ShouldStripTestRouteThinking(c, infoTarget))
}

func TestStripClaudeRequestThinkingBlocksRemovesThinkingAndPreservesTopLevelThinkingOnPlainChat(t *testing.T) {
	req := &dto.ClaudeRequest{
		Model:    "claude-sonnet-4-6",
		Thinking: &dto.Thinking{Type: "adaptive"},
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: "hi"},
			{
				Role: "assistant",
				Content: []any{
					map[string]any{"type": "thinking", "thinking": "step 1", "signature": "origin_sig_1"},
					map[string]any{"type": "redacted_thinking", "data": "encrypted_blob"},
					map[string]any{"type": "text", "text": "Hello!"},
				},
			},
			{Role: "user", Content: "who are you?"},
		},
	}

	changed := StripClaudeRequestThinkingBlocks(req)
	assert.True(t, changed)
	// Plain multi-turn chat keeps top-level thinking so target channel can emit fresh thinking + signature.
	require.NotNil(t, req.Thinking)
	assert.Equal(t, "adaptive", req.Thinking.Type)

	blocks, ok := req.Messages[1].Content.([]any)
	require.True(t, ok)
	require.Len(t, blocks, 1)
	assert.Equal(t, "text", blocks[0].(map[string]any)["type"])
	assert.Equal(t, "Hello!", blocks[0].(map[string]any)["text"])
}

func TestStripClaudeRequestThinkingBlocksAddsFallbackTextWhenAssistantOnlyHadThinking(t *testing.T) {
	req := &dto.ClaudeRequest{
		Model: "claude-sonnet-4-6",
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: "hi"},
			{
				Role: "assistant",
				Content: []any{
					map[string]any{"type": "thinking", "thinking": "only thought", "signature": "sig"},
				},
			},
			{Role: "user", Content: "continue"},
		},
	}

	assert.True(t, StripClaudeRequestThinkingBlocks(req))
	blocks, ok := req.Messages[1].Content.([]any)
	require.True(t, ok)
	require.Len(t, blocks, 1)
	assert.Equal(t, "text", blocks[0].(map[string]any)["type"])
	assert.Equal(t, testRouteStrippedAssistantFallbackText, blocks[0].(map[string]any)["text"])
}

func TestStripClaudeRequestThinkingBlocksClearsTopLevelThinkingOnUnfinishedToolUseTurn(t *testing.T) {
	budget := 4096
	req := &dto.ClaudeRequest{
		Model:    "claude-sonnet-4-6",
		Thinking: &dto.Thinking{Type: "enabled", BudgetTokens: &budget},
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: "run tool"},
			{
				Role: "assistant",
				Content: []any{
					map[string]any{"type": "thinking", "thinking": "calling tool", "signature": "origin_sig"},
					map[string]any{"type": "tool_use", "id": "tu_1", "name": "read", "input": map[string]any{}},
				},
			},
			{
				Role: "user",
				Content: []any{
					map[string]any{"type": "tool_result", "tool_use_id": "tu_1", "content": "ok"},
				},
			},
		},
	}

	assert.True(t, StripClaudeRequestThinkingBlocks(req))
	assert.Nil(t, req.Thinking, "must clear active top-level thinking when stripping thinking from final tool_use assistant turn")
	blocks := req.Messages[1].Content.([]any)
	require.Len(t, blocks, 1)
	assert.Equal(t, "tool_use", blocks[0].(map[string]any)["type"])
}

func TestStripClaudeRawBodyThinkingBlocks(t *testing.T) {
	// 1) No thinking blocks -> untouched original slice
	plain := []byte(`{"model":"claude-sonnet-4-6","messages":[{"role":"user","content":"hi"}]}`)
	out, changed := StripClaudeRawBodyThinkingBlocks(plain)
	assert.False(t, changed)
	assert.Equal(t, plain, out)

	// 2) With thinking & redacted_thinking in assistant -> stripped cleanly, top-level thinking preserved
	raw := []byte(`{
		"model": "claude-sonnet-4-6",
		"thinking": {"type": "adaptive"},
		"messages": [
			{"role": "user", "content": "hi"},
			{"role": "assistant", "content": [
				{"type": "thinking", "thinking": "secret", "signature": "bad_sig"},
				{"type": "redacted_thinking", "data": "blob"},
				{"type": "text", "text": "hello"}
			]},
			{"role": "user", "content": "what model are you?"}
		]
	}`)
	stripped, changed := StripClaudeRawBodyThinkingBlocks(raw)
	assert.True(t, changed)
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(stripped, &parsed))
	assert.NotNil(t, parsed["thinking"])
	msgs := parsed["messages"].([]any)
	assistantContent := msgs[1].(map[string]any)["content"].([]any)
	require.Len(t, assistantContent, 1)
	assert.Equal(t, "text", assistantContent[0].(map[string]any)["type"])
	assert.Equal(t, "hello", assistantContent[0].(map[string]any)["text"])
}
