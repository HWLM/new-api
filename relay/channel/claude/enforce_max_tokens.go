package claude

import (
	"github.com/gin-gonic/gin"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
)

// enforceMaxTokensTrackerKey is the gin context key for the streaming truncation
// state. Only created when the channel enables enforce-max-tokens.
const enforceMaxTokensTrackerKey = "enforce_max_tokens_tracker"

// enforceMaxTokensTarget returns the caller's max_tokens to enforce, or 0 when
// the feature should not apply: switch off, caller sent no max_tokens, or the
// caller's max_tokens exceeds the channel threshold.
func enforceMaxTokensTarget(c *gin.Context, info *relaycommon.RelayInfo) int {
	if info == nil || info.ChannelMeta == nil || !info.ChannelSetting.EnforceMaxTokens {
		return 0
	}
	caller := common.GetContextKeyInt(c, constant.ContextKeyCallerMaxTokens)
	if caller <= 0 {
		return 0
	}
	if caller > info.ChannelSetting.GetEnforceMaxTokensThreshold() {
		return 0
	}
	return caller
}

// enforceMaxTokensTracker holds streaming state so output text can be truncated
// to the caller's max_tokens once the estimated token count crosses it.
type enforceMaxTokensTracker struct {
	target       int    // max_tokens to enforce
	model        string // for local token estimation
	emitted      string // text already forwarded to the client
	disabled     bool   // saw a thinking/tool block; abort truncation
	truncated    bool   // already emitted the terminal truncation events
	outputTokens int    // estimated output tokens after truncation
}

func (t *enforceMaxTokensTracker) estimate(text string) int {
	return service.EstimateTokenByModel(t.model, text)
}

// getOrCreateEnforceTracker returns the tracker for this stream, or nil when the
// feature does not apply to this request.
func getOrCreateEnforceTracker(c *gin.Context, info *relaycommon.RelayInfo) *enforceMaxTokensTracker {
	if v, ok := c.Get(enforceMaxTokensTrackerKey); ok {
		if t, ok := v.(*enforceMaxTokensTracker); ok {
			return t
		}
	}
	target := enforceMaxTokensTarget(c, info)
	if target <= 0 {
		return nil
	}
	t := &enforceMaxTokensTracker{target: target, model: info.GetUpstreamModelName()}
	c.Set(enforceMaxTokensTrackerKey, t)
	return t
}

// truncateTextToTokens returns the longest rune-boundary prefix of text whose
// estimated token count is <= maxTokens, via binary search over rune length.
func truncateTextToTokens(text string, maxTokens int, model string) string {
	if text == "" || maxTokens <= 0 {
		return ""
	}
	if service.EstimateTokenByModel(model, text) <= maxTokens {
		return text
	}
	runes := []rune(text)
	lo, hi := 0, len(runes)
	for lo+1 < hi {
		mid := (lo + hi) / 2
		if service.EstimateTokenByModel(model, string(runes[:mid])) <= maxTokens {
			lo = mid
		} else {
			hi = mid
		}
	}
	return string(runes[:lo])
}

// enforceStreamStep processes one Claude stream event. It returns true when the
// event was fully forwarded (or swallowed) here and the caller must skip the
// normal forwarding path. When truncation triggers it emits the terminal
// content_block_stop / message_delta / message_stop and marks the context so the
// scanner stops reading the upstream body.
//
// When the feature does not apply, or the event is not a text delta, it returns
// false and the caller forwards normally.
func enforceStreamStep(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, claudeResponse *dto.ClaudeResponse) bool {
	tracker := getOrCreateEnforceTracker(c, info)
	if tracker == nil || tracker.disabled || tracker.truncated {
		return false
	}

	switch claudeResponse.Type {
	case "content_block_start":
		// Only text blocks may be truncated. With the Kiro compatibility switch
		// thinking blocks are left untouched (a thinking block carries a signature
		// that must not be rewritten). A tool block aborts truncation for the whole
		// stream: a truncated tool call would be broken.
		if claudeResponse.ContentBlock != nil {
			blockType := claudeResponse.ContentBlock.Type
			if blockType != dto.ContentTypeText && !(pureClaudeKiroCompat(info) && blockType == "thinking") {
				tracker.disabled = true
			}
		}
		return false

	case "content_block_delta":
		if claudeResponse.Delta == nil {
			return false
		}
		if pureClaudeKiroCompat(info) {
			switch claudeResponse.Delta.Type {
			case "thinking_delta", "signature_delta":
				// Thinking/signature deltas are not visible output; keep them and
				// let a later text block be truncated.
				return false
			case "text_delta":
			default:
				// input_json_delta / anything non-text non-thinking: abort truncation.
				tracker.disabled = true
				return false
			}
		} else if claudeResponse.Delta.Type != "text_delta" {
			// thinking_delta / input_json_delta / anything non-text: abort truncation.
			tracker.disabled = true
			return false
		}
		if claudeResponse.Delta.Text == nil {
			// Abort truncation.
			tracker.disabled = true
			return false
		}
		deltaText := *claudeResponse.Delta.Text
		accumulated := tracker.emitted + deltaText
		if tracker.estimate(accumulated) <= tracker.target {
			tracker.emitted = accumulated
			return false
		}

		// Budget crossed. Emit the longest in-budget prefix of THIS delta, then
		// synthesize the terminal events and stop the stream.
		truncated := truncateTextToTokens(accumulated, tracker.target, tracker.model)
		remainder := truncated[len(tracker.emitted):]
		tracker.emitted = truncated
		tracker.truncated = true
		tracker.outputTokens = tracker.estimate(truncated)

		// Update the shared response info for billing/fallback.
		claudeInfo.ResponseText.WriteString(remainder)
		claudeInfo.Usage.CompletionTokens = tracker.outputTokens
		claudeInfo.Usage.TotalTokens = claudeInfo.Usage.PromptTokens + claudeInfo.Usage.CompletionTokens
		claudeInfo.Done = true
		syncEnforceBillingUsage(claudeInfo, tracker.outputTokens)

		if remainder != "" {
			truncatedResp := *claudeResponse
			truncatedText := remainder
			truncatedResp.Delta = &dto.ClaudeMediaMessage{Type: "text_delta", Text: &truncatedText}
			truncatedData, err := common.Marshal(truncatedResp)
			if err == nil {
				helper.ClaudeChunkData(c, truncatedResp, string(truncatedData))
			}
		}

		// Synthesize the terminal events.
		stopReason := "max_tokens"
		_ = helper.ClaudeData(c, dto.ClaudeResponse{Type: "content_block_stop", Index: claudeResponse.Index})
		deltaUsage := buildMessageDeltaPatchUsage(&dto.ClaudeResponse{
			Usage: &dto.ClaudeUsage{
				InputTokens:  claudeInfo.Usage.PromptTokens,
				OutputTokens: tracker.outputTokens,
			},
		}, claudeInfo)
		deltaEvent := dto.ClaudeResponse{
			Type:  "message_delta",
			Delta: &dto.ClaudeMediaMessage{StopReason: &stopReason},
			Usage: deltaUsage,
		}
		if deltaBytes, err := common.Marshal(deltaEvent); err == nil {
			deltaData := string(deltaBytes)
			if kiroClaudeCacheEnrichmentActive(info) && info.KiroClaudeCache.Applied {
				deltaData = patchKiroClaudeUsageJSON(deltaData, deltaUsage, "usage", kiroClaudeUsagePatchOptions{
					IncludeCache: true,
				})
			}
			helper.ClaudeChunkData(c, deltaEvent, stripPureClaudePrivateUsageFields(info, deltaData))
		} else {
			_ = helper.ClaudeData(c, deltaEvent)
		}
		_ = helper.ClaudeData(c, dto.ClaudeResponse{Type: "message_stop"})

		// Signal ClaudeStreamHandler to stop reading the upstream body.
		common.SetContextKey(c, constant.ContextKeyEnforceMaxTokensStopped, true)
		return true
	}

	return false
}

// syncEnforceBillingUsage makes the billing usage reflect the truncated output
// token count. FormatClaudeResponseInfo builds BillingUsage at message_start with
// the upstream's (pre-truncation) output, so it must be updated here or settlement
// records the wrong completion_tokens.
func syncEnforceBillingUsage(claudeInfo *ClaudeResponseInfo, outputTokens int) {
	if claudeInfo == nil || claudeInfo.Usage == nil {
		return
	}
	if claudeInfo.Usage.BillingUsage != nil && claudeInfo.Usage.BillingUsage.ClaudeUsage != nil {
		claudeInfo.Usage.BillingUsage.ClaudeUsage.OutputTokens = outputTokens
	}
}

// enforceStreamStepOpenAI is the OpenAI-format counterpart of enforceStreamStep. It
// accumulates text deltas and, once the estimated token count crosses the target,
// forwards the in-budget prefix as a content chunk, emits a finish chunk with
// finish_reason "length", and stops the stream. It returns true when the event was
// fully handled here and the caller must skip normal forwarding.
func enforceStreamStepOpenAI(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, claudeResponse *dto.ClaudeResponse) bool {
	tracker := getOrCreateEnforceTracker(c, info)
	if tracker == nil || tracker.disabled || tracker.truncated {
		return false
	}

	switch claudeResponse.Type {
	case "content_block_start":
		if claudeResponse.ContentBlock != nil {
			blockType := claudeResponse.ContentBlock.Type
			if blockType != dto.ContentTypeText && !(pureClaudeKiroCompat(info) && blockType == "thinking") {
				tracker.disabled = true
			}
		}
		return false

	case "content_block_delta":
		if claudeResponse.Delta == nil {
			return false
		}
		if pureClaudeKiroCompat(info) {
			switch claudeResponse.Delta.Type {
			case "thinking_delta", "signature_delta":
				return false
			case "text_delta":
			default:
				tracker.disabled = true
				return false
			}
		} else if claudeResponse.Delta.Type != "text_delta" {
			tracker.disabled = true
			return false
		}
		if claudeResponse.Delta.Text == nil {
			tracker.disabled = true
			return false
		}
		deltaText := *claudeResponse.Delta.Text
		accumulated := tracker.emitted + deltaText
		if tracker.estimate(accumulated) <= tracker.target {
			tracker.emitted = accumulated
			return false
		}

		truncated := truncateTextToTokens(accumulated, tracker.target, tracker.model)
		remainder := truncated[len(tracker.emitted):]
		tracker.emitted = truncated
		tracker.truncated = true
		tracker.outputTokens = tracker.estimate(truncated)

		claudeInfo.ResponseText.WriteString(remainder)
		claudeInfo.Usage.CompletionTokens = tracker.outputTokens
		claudeInfo.Usage.TotalTokens = claudeInfo.Usage.PromptTokens + claudeInfo.Usage.CompletionTokens
		claudeInfo.Done = true
		syncEnforceBillingUsage(claudeInfo, tracker.outputTokens)

		if remainder != "" {
			truncatedText := remainder
			truncatedResp := *claudeResponse
			truncatedResp.Delta = &dto.ClaudeMediaMessage{Type: "text_delta", Text: &truncatedText}
			oai := StreamResponseClaude2OpenAI(&truncatedResp)
			if oai != nil {
				oai.Id = claudeInfo.ResponseId
				oai.Created = claudeInfo.Created
				oai.Model = claudeInfo.Model
				_ = helper.ObjectData(c, oai)
			}
		}

		// OpenAI finish chunk: finish_reason "length" for max_tokens.
		_ = helper.ObjectData(c, helper.GenerateStopResponse(claudeInfo.ResponseId, claudeInfo.Created, claudeInfo.Model, "length"))

		common.SetContextKey(c, constant.ContextKeyEnforceMaxTokensStopped, true)
		return true
	}

	return false
}

// enforceNonStream truncates a full (non-streaming) Claude response in place when
// the estimated output exceeds the target. Without the Kiro compatibility switch
// only text blocks are allowed; with it thinking blocks are preserved untouched
// (their signatures must not be rewritten) and only text is truncated. tool_use
// and other blocks skip truncation entirely. It returns true when the response
// was rewritten (stop_reason and usage updated).
func enforceNonStream(c *gin.Context, info *relaycommon.RelayInfo, claudeResponse *dto.ClaudeResponse) bool {
	if claudeResponse == nil {
		return false
	}
	target := enforceMaxTokensTarget(c, info)
	if target <= 0 {
		return false
	}
	model := info.GetUpstreamModelName()
	kiroCompat := pureClaudeKiroCompat(info)
	var total string
	hasText := false
	for _, block := range claudeResponse.Content {
		if block.Type == dto.ContentTypeText {
			hasText = true
			if block.Text != nil {
				total += *block.Text
			}
			continue
		}
		if kiroCompat && block.Type == "thinking" {
			// Preserved as-is.
			continue
		}
		// Any thinking (without kiroCompat) / tool_use / other block: do not
		// truncate (would break tool calls or thinking signatures).
		return false
	}
	if !hasText || service.EstimateTokenByModel(model, total) <= target {
		return false
	}
	truncated := truncateTextToTokens(total, target, model)
	if kiroCompat {
		content := make([]dto.ClaudeMediaMessage, 0, len(claudeResponse.Content))
		textWritten := false
		for _, block := range claudeResponse.Content {
			if block.Type == dto.ContentTypeText {
				if textWritten {
					continue
				}
				text := truncated
				block.Text = &text
				textWritten = true
			}
			content = append(content, block)
		}
		claudeResponse.Content = content
	} else {
		claudeResponse.Content = []dto.ClaudeMediaMessage{{Type: dto.ContentTypeText, Text: &truncated}}
	}
	claudeResponse.StopReason = "max_tokens"
	if claudeResponse.Usage != nil {
		claudeResponse.Usage.OutputTokens = service.EstimateTokenByModel(model, truncated)
	}
	return true
}
