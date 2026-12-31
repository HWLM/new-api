package claude

import (
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
)

const (
	pureClaudeStopSequencesKey       = "pure_claude_stop_sequences"
	pureClaudeStopStreamTrackerKey   = "pure_claude_stop_stream_tracker"
	pureClaudeStopSequenceStopReason = "stop_sequence"
)

// storePureClaudeStopSequences records the caller's stop_sequences on the gin
// context for the response phase. Only called on pure_claude channels.
func storePureClaudeStopSequences(c *gin.Context, request *dto.ClaudeRequest) {
	if c == nil || request == nil {
		return
	}
	sequences := make([]string, 0, len(request.StopSequences))
	for _, sequence := range request.StopSequences {
		if sequence != "" {
			sequences = append(sequences, sequence)
		}
	}
	if len(sequences) > 0 {
		c.Set(pureClaudeStopSequencesKey, sequences)
	}
}

func pureClaudeStopSequences(c *gin.Context) []string {
	if c == nil {
		return nil
	}
	value, ok := c.Get(pureClaudeStopSequencesKey)
	if !ok {
		return nil
	}
	sequences, _ := value.([]string)
	return sequences
}

// pureClaudeEarliestStop returns the byte offset and sequence of the earliest
// stop sequence in text, or -1 when none occurs.
func pureClaudeEarliestStop(text string, sequences []string) (int, string) {
	best := -1
	matched := ""
	for _, sequence := range sequences {
		if sequence == "" {
			continue
		}
		offset := strings.Index(text, sequence)
		if offset < 0 {
			continue
		}
		if best < 0 || offset < best || (offset == best && len(sequence) > len(matched)) {
			best = offset
			matched = sequence
		}
	}
	return best, matched
}

// pureClaudeStopPrefixSuffix returns the length of the longest suffix of text that
// is a proper prefix of any stop sequence. Streaming holds that suffix back until
// more text arrives, so a sequence split across deltas is still caught.
func pureClaudeStopPrefixSuffix(text string, sequences []string) int {
	longest := 0
	for _, sequence := range sequences {
		limit := len(sequence) - 1
		if limit > len(text) {
			limit = len(text)
		}
		for length := limit; length > longest; length-- {
			if strings.HasSuffix(text, sequence[:length]) {
				longest = length
				break
			}
		}
	}
	return longest
}

// applyPureClaudeStopSequencesNonStream truncates a non-streaming response at the
// first stop sequence. Only text blocks are rewritten; thinking and other blocks
// before the cut are preserved. Returns true when it truncated the response.
func applyPureClaudeStopSequencesNonStream(c *gin.Context, info *relaycommon.RelayInfo, claudeResponse *dto.ClaudeResponse) bool {
	if claudeResponse == nil {
		return false
	}
	sequences := pureClaudeStopSequences(c)
	if len(sequences) == 0 {
		return false
	}
	var text strings.Builder
	for _, block := range claudeResponse.Content {
		if block.Type == dto.ContentTypeText && block.Text != nil {
			text.WriteString(*block.Text)
		}
	}
	offset, matched := pureClaudeEarliestStop(text.String(), sequences)
	if offset < 0 {
		return false
	}

	remaining := offset
	content := make([]dto.ClaudeMediaMessage, 0, len(claudeResponse.Content))
	cut := false
	for _, block := range claudeResponse.Content {
		if cut {
			break
		}
		if block.Type == dto.ContentTypeText && block.Text != nil {
			if remaining >= len(*block.Text) {
				remaining -= len(*block.Text)
				content = append(content, block)
				continue
			}
			prefix := (*block.Text)[:remaining]
			block.Text = &prefix
			content = append(content, block)
			cut = true
			continue
		}
		content = append(content, block)
	}
	claudeResponse.Content = content
	claudeResponse.StopReason = pureClaudeStopSequenceStopReason
	claudeResponse.StopSequence = &matched

	if info != nil && claudeResponse.Usage != nil {
		var retained strings.Builder
		for _, block := range content {
			if block.Text != nil {
				retained.WriteString(*block.Text)
			}
			if block.Thinking != nil {
				retained.WriteString(*block.Thinking)
			}
		}
		estimated := service.EstimateTokenByModel(info.GetUpstreamModelName(), retained.String())
		if estimated < claudeResponse.Usage.OutputTokens {
			claudeResponse.Usage.OutputTokens = estimated
		}
	}
	return true
}

type pureClaudeStopStreamTracker struct {
	sequences []string
	pending   string
	index     int
	triggered bool
}

func getOrCreatePureClaudeStopStreamTracker(c *gin.Context) *pureClaudeStopStreamTracker {
	if c == nil {
		return nil
	}
	if value, ok := c.Get(pureClaudeStopStreamTrackerKey); ok {
		if tracker, ok := value.(*pureClaudeStopStreamTracker); ok {
			return tracker
		}
	}
	sequences := pureClaudeStopSequences(c)
	if len(sequences) == 0 {
		return nil
	}
	tracker := &pureClaudeStopStreamTracker{sequences: sequences}
	c.Set(pureClaudeStopStreamTrackerKey, tracker)
	return tracker
}

func emitPureClaudeStopStreamDelta(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, index int, text string) {
	if text == "" {
		return
	}
	event := dto.ClaudeResponse{
		Type:  "content_block_delta",
		Index: &index,
		Delta: &dto.ClaudeMediaMessage{Type: "text_delta", Text: &text},
	}
	detectPureClaudeIdentityInStreamEvent(c, info, &event)
	FormatClaudeResponseInfo(&event, nil, claudeInfo)
	data, err := common.Marshal(event)
	if err != nil {
		return
	}
	helper.ClaudeChunkData(c, event, string(data))
}

func finishPureClaudeStopStream(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, index int, matched string) {
	if claudeInfo.Usage == nil {
		claudeInfo.Usage = &dto.Usage{}
	}
	stopReason := pureClaudeStopSequenceStopReason
	_ = helper.ClaudeData(c, dto.ClaudeResponse{Type: "content_block_stop", Index: &index})

	outputTokens := service.EstimateTokenByModel(info.GetUpstreamModelName(), claudeInfo.ResponseText.String())
	if outputTokens <= 0 {
		outputTokens = claudeInfo.Usage.CompletionTokens
	}
	claudeInfo.Usage.CompletionTokens = outputTokens
	claudeInfo.Usage.TotalTokens = claudeInfo.Usage.PromptTokens + outputTokens
	claudeInfo.Usage.UsageSemantic = "anthropic"
	syncEnforceBillingUsage(claudeInfo, outputTokens)

	deltaUsage := buildMessageDeltaPatchUsage(&dto.ClaudeResponse{
		Usage: &dto.ClaudeUsage{
			InputTokens:  claudeInfo.Usage.PromptTokens,
			OutputTokens: outputTokens,
		},
	}, claudeInfo)
	delta := dto.ClaudeResponse{
		Type:  "message_delta",
		Delta: &dto.ClaudeMediaMessage{StopReason: &stopReason, StopSequence: &matched},
		Usage: deltaUsage,
	}
	FormatClaudeResponseInfo(&delta, nil, claudeInfo)
	data, err := common.Marshal(delta)
	if err == nil {
		deltaData := string(data)
		if kiroClaudeCacheEnrichmentActive(info) && info.KiroClaudeCache.Applied {
			deltaData = patchKiroClaudeUsageJSON(deltaData, deltaUsage, "usage", kiroClaudeUsagePatchOptions{
				IncludeCache: true,
			})
		}
		helper.ClaudeChunkData(c, delta, stripPureClaudePrivateUsageFields(info, deltaData))
	} else {
		_ = helper.ClaudeData(c, delta)
	}
	claudeInfo.Done = true
	_ = helper.ClaudeData(c, dto.ClaudeResponse{Type: "message_stop"})
}

// pureClaudeStopSequenceStreamStep enforces stop_sequences on streaming responses.
// It returns true when the event was fully handled (or swallowed) here and the
// caller must skip normal forwarding. Text is held back only for the suffix that
// could still be the start of a stop sequence.
func pureClaudeStopSequenceStreamStep(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, claudeResponse *dto.ClaudeResponse) bool {
	if info == nil || claudeResponse == nil || info.RelayFormat != types.RelayFormatClaude {
		return false
	}
	tracker := getOrCreatePureClaudeStopStreamTracker(c)
	if tracker == nil || tracker.triggered {
		return false
	}

	if claudeResponse.Type == "content_block_delta" && claudeResponse.Delta != nil &&
		claudeResponse.Delta.Type == "text_delta" && claudeResponse.Delta.Text != nil {
		if claudeResponse.Index != nil {
			tracker.index = *claudeResponse.Index
		}
		combined := tracker.pending + *claudeResponse.Delta.Text
		if offset, matched := pureClaudeEarliestStop(combined, tracker.sequences); offset >= 0 {
			emitPureClaudeStopStreamDelta(c, info, claudeInfo, tracker.index, combined[:offset])
			tracker.pending = ""
			tracker.triggered = true
			finishPureClaudeStopStream(c, info, claudeInfo, tracker.index, matched)
			common.SetContextKey(c, constant.ContextKeyPureClaudeStopSequenceStopped, true)
			return true
		}
		keep := pureClaudeStopPrefixSuffix(combined, tracker.sequences)
		emitPureClaudeStopStreamDelta(c, info, claudeInfo, tracker.index, combined[:len(combined)-keep])
		tracker.pending = combined[len(combined)-keep:]
		return true
	}

	if claudeResponse.Type == "content_block_start" && claudeResponse.ContentBlock != nil && claudeResponse.Index != nil {
		tracker.index = *claudeResponse.Index
	}
	if tracker.pending != "" {
		pending := tracker.pending
		tracker.pending = ""
		emitPureClaudeStopStreamDelta(c, info, claudeInfo, tracker.index, pending)
	}
	return false
}
