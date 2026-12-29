package claude

import (
	"encoding/json"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"

	"github.com/gin-gonic/gin"
)

const testRouteStrippedAssistantFallbackText = "..."

// ShouldStripTestRouteThinking reports whether the current upstream attempt is
// targeting a regex/Jev test-route destination channel whose origin channel enabled
// test_route_strip_thinking_signature.
//
// It returns false on normal requests, on error-fallback retries, and when a
// redirected test request falls back to its original channel.
func ShouldStripTestRouteThinking(c *gin.Context, info *relaycommon.RelayInfo) bool {
	if c == nil || info == nil || info.ChannelId <= 0 {
		return false
	}
	targetID := common.GetContextKeyInt(c, constant.ContextKeyTestRouteStripThinkingTargetChannelId)
	return targetID > 0 && targetID == info.ChannelId
}

func isThinkingBlockType(blockType string) bool {
	switch strings.ToLower(strings.TrimSpace(blockType)) {
	case "thinking", "redacted_thinking":
		return true
	default:
		return false
	}
}

func blockTypeFromValue(v any) string {
	switch typed := v.(type) {
	case map[string]any:
		s, _ := typed["type"].(string)
		return s
	case dto.ClaudeMediaMessage:
		return typed.Type
	case *dto.ClaudeMediaMessage:
		if typed == nil {
			return ""
		}
		return typed.Type
	default:
		return ""
	}
}

func stripThinkingBlocksFromContent(content any) (newContent any, stripped bool, hasToolUse bool) {
	switch typed := content.(type) {
	case []any:
		filtered := make([]any, 0, len(typed))
		for _, item := range typed {
			bt := blockTypeFromValue(item)
			if isThinkingBlockType(bt) {
				stripped = true
				continue
			}
			if strings.EqualFold(strings.TrimSpace(bt), "tool_use") {
				hasToolUse = true
			}
			filtered = append(filtered, item)
		}
		if !stripped {
			return content, false, hasToolUse
		}
		if len(filtered) == 0 {
			filtered = []any{map[string]any{"type": "text", "text": testRouteStrippedAssistantFallbackText}}
		}
		return filtered, true, hasToolUse
	case []map[string]any:
		filtered := make([]map[string]any, 0, len(typed))
		for _, item := range typed {
			bt, _ := item["type"].(string)
			if isThinkingBlockType(bt) {
				stripped = true
				continue
			}
			if strings.EqualFold(strings.TrimSpace(bt), "tool_use") {
				hasToolUse = true
			}
			filtered = append(filtered, item)
		}
		if !stripped {
			return content, false, hasToolUse
		}
		if len(filtered) == 0 {
			filtered = []map[string]any{{"type": "text", "text": testRouteStrippedAssistantFallbackText}}
		}
		return filtered, true, hasToolUse
	case []dto.ClaudeMediaMessage:
		filtered := make([]dto.ClaudeMediaMessage, 0, len(typed))
		for _, item := range typed {
			if isThinkingBlockType(item.Type) {
				stripped = true
				continue
			}
			if strings.EqualFold(strings.TrimSpace(item.Type), "tool_use") {
				hasToolUse = true
			}
			filtered = append(filtered, item)
		}
		if !stripped {
			return content, false, hasToolUse
		}
		if len(filtered) == 0 {
			fallback := dto.ClaudeMediaMessage{Type: dto.ContentTypeText}
			fallback.SetText(testRouteStrippedAssistantFallbackText)
			filtered = []dto.ClaudeMediaMessage{fallback}
		}
		return filtered, true, hasToolUse
	case []*dto.ClaudeMediaMessage:
		filtered := make([]*dto.ClaudeMediaMessage, 0, len(typed))
		for _, item := range typed {
			if item == nil {
				continue
			}
			if isThinkingBlockType(item.Type) {
				stripped = true
				continue
			}
			if strings.EqualFold(strings.TrimSpace(item.Type), "tool_use") {
				hasToolUse = true
			}
			filtered = append(filtered, item)
		}
		if !stripped {
			return content, false, hasToolUse
		}
		if len(filtered) == 0 {
			fallback := &dto.ClaudeMediaMessage{Type: dto.ContentTypeText}
			fallback.SetText(testRouteStrippedAssistantFallbackText)
			filtered = []*dto.ClaudeMediaMessage{fallback}
		}
		return filtered, true, hasToolUse
	default:
		return content, false, false
	}
}

// StripClaudeRequestThinkingBlocks removes thinking and redacted_thinking blocks
// from historical assistant messages in req.
//
// In Anthropic's Messages API, stripping only the signature field while keeping a
// thinking block causes HTTP 400 ("thinking.signature: Field required"), so the
// whole thinking/redacted_thinking block must be removed instead.
//
// For regular multi-turn conversations (no unfinished tool_use loop on the final
// assistant turn), top-level req.Thinking is preserved so the target channel can
// still emit fresh thinking blocks with its own valid signature. Only when the
// final assistant turn contains tool_use and had its thinking block removed do we
// clear active top-level req.Thinking to avoid Anthropic's strict 400
// ("Expected thinking or redacted_thinking, but found tool_use").
func StripClaudeRequestThinkingBlocks(req *dto.ClaudeRequest) bool {
	if req == nil || len(req.Messages) == 0 {
		return false
	}
	lastAssistantIdx := -1
	for i := len(req.Messages) - 1; i >= 0; i-- {
		if strings.EqualFold(strings.TrimSpace(req.Messages[i].Role), "assistant") {
			lastAssistantIdx = i
			break
		}
	}
	modified := false
	strippedFinalToolUseAssistant := false
	for i := range req.Messages {
		if !strings.EqualFold(strings.TrimSpace(req.Messages[i].Role), "assistant") {
			continue
		}
		newContent, stripped, hasToolUse := stripThinkingBlocksFromContent(req.Messages[i].Content)
		if stripped {
			req.Messages[i].Content = newContent
			modified = true
			if i == lastAssistantIdx && hasToolUse {
				strippedFinalToolUseAssistant = true
			}
		}
	}
	if strippedFinalToolUseAssistant && req.Thinking != nil && !strings.EqualFold(strings.TrimSpace(req.Thinking.Type), "disabled") {
		req.Thinking = nil
	}
	return modified
}

// StripClaudeRawBodyThinkingBlocks performs the same stripping as
// StripClaudeRequestThinkingBlocks on a raw JSON request body (used by
// pass-through paths). When no thinking/redacted_thinking blocks are found,
// rawBody is returned untouched.
func StripClaudeRawBodyThinkingBlocks(rawBody []byte) ([]byte, bool) {
	if len(rawBody) == 0 {
		return rawBody, false
	}
	var payload map[string]any
	if err := json.Unmarshal(rawBody, &payload); err != nil {
		return rawBody, false
	}
	rawMessages, ok := payload["messages"].([]any)
	if !ok || len(rawMessages) == 0 {
		return rawBody, false
	}
	lastAssistantIdx := -1
	for i := len(rawMessages) - 1; i >= 0; i-- {
		msg, ok := rawMessages[i].(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		if strings.EqualFold(strings.TrimSpace(role), "assistant") {
			lastAssistantIdx = i
			break
		}
	}
	modified := false
	strippedFinalToolUseAssistant := false
	for i, item := range rawMessages {
		msg, ok := item.(map[string]any)
		if !ok {
			continue
		}
		role, _ := msg["role"].(string)
		if !strings.EqualFold(strings.TrimSpace(role), "assistant") {
			continue
		}
		newContent, stripped, hasToolUse := stripThinkingBlocksFromContent(msg["content"])
		if stripped {
			msg["content"] = newContent
			modified = true
			if i == lastAssistantIdx && hasToolUse {
				strippedFinalToolUseAssistant = true
			}
		}
	}
	if !modified {
		return rawBody, false
	}
	if strippedFinalToolUseAssistant {
		if thinkingMap, ok := payload["thinking"].(map[string]any); ok {
			t, _ := thinkingMap["type"].(string)
			if !strings.EqualFold(strings.TrimSpace(t), "disabled") {
				delete(payload, "thinking")
			}
		}
	}
	marshaled, err := json.Marshal(payload)
	if err != nil {
		return rawBody, false
	}
	return marshaled, true
}
