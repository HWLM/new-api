package claude

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const (
	claudeDBSignatureStateContextKey = "claude_db_signature_state"
	claudeDBSignatureLookupTimeout   = 2 * time.Second
)

var (
	claudeDBSignatureLookupMu sync.RWMutex
	claudeDBSignatureLookupFn = model.GetRandomClaudeSignature
)

// SetClaudeDBSignatureLookupForTest overrides the database signature lookup
// function for unit tests and returns a restore callback.
func SetClaudeDBSignatureLookupForTest(fn func(context.Context, string) (string, error)) func() {
	claudeDBSignatureLookupMu.Lock()
	prev := claudeDBSignatureLookupFn
	if fn != nil {
		claudeDBSignatureLookupFn = fn
	} else {
		claudeDBSignatureLookupFn = model.GetRandomClaudeSignature
	}
	claudeDBSignatureLookupMu.Unlock()
	return func() {
		claudeDBSignatureLookupMu.Lock()
		claudeDBSignatureLookupFn = prev
		claudeDBSignatureLookupMu.Unlock()
	}
}

func lookupDBClaudeSignature(ctx context.Context, modelName string) (string, error) {
	claudeDBSignatureLookupMu.RLock()
	fn := claudeDBSignatureLookupFn
	claudeDBSignatureLookupMu.RUnlock()
	return fn(ctx, modelName)
}

type claudeDBThinkingBlockState struct {
	thinkingText strings.Builder
	sigEmitted   bool
}

type claudeDBSignatureState struct {
	modelName         string
	fetched           bool
	signature         string
	indexOffset       int
	sawAnyBlock       bool
	sawThinkingBlock  bool
	syntheticInjected bool
	thinkingBlocks    map[int]*claudeDBThinkingBlockState
}

func shouldUseDBClaudeSignature(info *relaycommon.RelayInfo) bool {
	return info != nil &&
		info.ChannelMeta != nil &&
		info.ChannelSetting.UseDBClaudeSignature &&
		info.RelayFormat == types.RelayFormatClaude
}

func isActiveClaudeThinkingRequest(req *dto.ClaudeRequest) bool {
	if req == nil || req.Thinking == nil {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(req.Thinking.Type)) {
	case "enabled", "adaptive", "between_tools":
		return true
	default:
		return false
	}
}

// ResetClaudeDBSignatureState clears any per-attempt DB signature rewriting
// state from the gin context so retries on another channel start clean.
func ResetClaudeDBSignatureState(c *gin.Context) {
	if c == nil {
		return
	}
	c.Set(claudeDBSignatureStateContextKey, nil)
}

// PrepareClaudeDBSignature arms DB-backed Claude signature rewriting for the
// current upstream attempt when and only when:
//  1. The channel has use_db_claude_signature enabled (and RelayFormat is Claude), AND
//  2. The caller explicitly passed an active thinking parameter in the request.
func PrepareClaudeDBSignature(c *gin.Context, info *relaycommon.RelayInfo, req *dto.ClaudeRequest) {
	ResetClaudeDBSignatureState(c)
	if c == nil || !shouldUseDBClaudeSignature(info) || !isActiveClaudeThinkingRequest(req) {
		return
	}
	c.Set(claudeDBSignatureStateContextKey, &claudeDBSignatureState{
		thinkingBlocks: make(map[int]*claudeDBThinkingBlockState),
	})
}

func getClaudeDBSignatureState(c *gin.Context) *claudeDBSignatureState {
	if c == nil {
		return nil
	}
	raw, ok := c.Get(claudeDBSignatureStateContextKey)
	if !ok || raw == nil {
		return nil
	}
	state, ok := raw.(*claudeDBSignatureState)
	if !ok || state == nil {
		return nil
	}
	return state
}

func (s *claudeDBSignatureState) resolveSignature(c *gin.Context, info *relaycommon.RelayInfo, responseModel string) string {
	if s == nil {
		return ""
	}
	if s.fetched {
		return s.signature
	}
	s.fetched = true

	modelCandidate := strings.TrimSpace(responseModel)
	if modelCandidate == "" {
		modelCandidate = s.modelName
	}
	modelName := effectiveClaudeSignatureModelName(info, modelCandidate)

	parentCtx := context.Background()
	if c != nil && c.Request != nil && c.Request.Context() != nil {
		parentCtx = c.Request.Context()
	}
	lookupCtx, cancel := context.WithTimeout(parentCtx, claudeDBSignatureLookupTimeout)
	defer cancel()

	sig, err := lookupDBClaudeSignature(lookupCtx, modelName)
	if err != nil {
		common.SysLog("use_db_claude_signature lookup failed: " + err.Error())
		return ""
	}
	s.signature = strings.TrimSpace(sig)
	return s.signature
}

func (s *claudeDBSignatureState) collectedThinkingText() string {
	if s == nil || len(s.thinkingBlocks) == 0 {
		return ""
	}
	indices := make([]int, 0, len(s.thinkingBlocks))
	for idx := range s.thinkingBlocks {
		indices = append(indices, idx)
	}
	sort.Ints(indices)
	var b strings.Builder
	for _, idx := range indices {
		if tb := s.thinkingBlocks[idx]; tb != nil && tb.thinkingText.Len() > 0 {
			b.WriteString(tb.thinkingText.String())
		}
	}
	return b.String()
}

// computeDBSignatureThinkingTokens calculates a thinking_tokens value without
// modifying output_tokens:
//   - If usage is nil or output_tokens <= 1, returns (0, false) so output_tokens_details is omitted.
//   - If upstream already supplied thinking_tokens > 0, preserves it and returns (existing, false).
//   - Otherwise computes a value strictly within [1, output_tokens - 1].
func computeDBSignatureThinkingTokens(usage *dto.ClaudeUsage, modelName, thinkingText string) (int, bool) {
	if usage == nil || usage.OutputTokens <= 1 {
		return 0, false
	}
	if usage.OutputTokensDetails != nil && usage.OutputTokensDetails.ThinkingTokens > 0 {
		return usage.OutputTokensDetails.ThinkingTokens, false
	}
	var est int
	if strings.TrimSpace(thinkingText) != "" {
		est = service.EstimateTokenByModel(modelName, thinkingText)
	} else {
		est = usage.OutputTokens / 3
	}
	if est < 1 {
		est = 1
	}
	if est >= usage.OutputTokens {
		est = usage.OutputTokens - 1
	}
	if est <= 0 {
		return 0, false
	}
	return est, true
}

func buildSyntheticThinkingStartEvent(index int) (dto.ClaudeResponse, string) {
	empty := ""
	idx := index
	ev := dto.ClaudeResponse{
		Type:  "content_block_start",
		Index: &idx,
		ContentBlock: &dto.ClaudeMediaMessage{
			Type:     "thinking",
			Thinking: &empty,
		},
	}
	raw, _ := common.Marshal(ev)
	data := string(raw)
	if updated, err := sjson.Set(data, "content_block.signature", ""); err == nil {
		data = updated
	}
	return ev, data
}

func buildSyntheticSignatureDeltaEvent(index int, signature string) (dto.ClaudeResponse, string) {
	idx := index
	ev := dto.ClaudeResponse{
		Type:  "content_block_delta",
		Index: &idx,
		Delta: &dto.ClaudeMediaMessage{
			Type:      "signature_delta",
			Signature: signature,
		},
	}
	raw, _ := common.Marshal(ev)
	return ev, string(raw)
}

func buildSyntheticBlockStopEvent(index int) (dto.ClaudeResponse, string) {
	idx := index
	ev := dto.ClaudeResponse{
		Type:  "content_block_stop",
		Index: &idx,
	}
	raw, _ := common.Marshal(ev)
	return ev, string(raw)
}

func emitSyntheticThinkingBlockStream(c *gin.Context, index int, signature string) {
	startEv, startData := buildSyntheticThinkingStartEvent(index)
	helper.ClaudeChunkData(c, startEv, startData)

	deltaEv, deltaData := buildSyntheticSignatureDeltaEvent(index, signature)
	helper.ClaudeChunkData(c, deltaEv, deltaData)

	stopEv, stopData := buildSyntheticBlockStopEvent(index)
	helper.ClaudeChunkData(c, stopEv, stopData)
}

func shiftStreamEventIndex(data string, newIndex int) string {
	updated, err := sjson.Set(data, "index", newIndex)
	if err != nil {
		return data
	}
	return updated
}

// applyClaudeDBSignatureStreamEvent applies DB signature replacement or
// synthetic thinking block injection to a single Claude SSE event.
// Returns (updatedData, skip). When skip is true, the caller must drop this event.
func applyClaudeDBSignatureStreamEvent(c *gin.Context, info *relaycommon.RelayInfo, claudeResponse *dto.ClaudeResponse, data string) (string, bool) {
	if !shouldUseDBClaudeSignature(info) || claudeResponse == nil {
		return data, false
	}
	state := getClaudeDBSignatureState(c)
	if state == nil {
		return data, false
	}

	switch claudeResponse.Type {
	case "message_start":
		if claudeResponse.Message != nil {
			if m := strings.TrimSpace(claudeResponse.Message.Model); m != "" {
				state.modelName = m
			}
		}
		return data, false

	case "content_block_start":
		upstreamIdx := claudeResponse.GetIndex()
		isThinking := claudeResponse.ContentBlock != nil && claudeResponse.ContentBlock.Type == "thinking"
		if isThinking {
			state.sawAnyBlock = true
			state.sawThinkingBlock = true
			sig := state.resolveSignature(c, info, state.modelName)
			if sig != "" {
				tb := &claudeDBThinkingBlockState{}
				if claudeResponse.ContentBlock.Thinking != nil && *claudeResponse.ContentBlock.Thinking != "" {
					tb.thinkingText.WriteString(*claudeResponse.ContentBlock.Thinking)
				}
				state.thinkingBlocks[upstreamIdx] = tb
				if claudeResponse.ContentBlock.Signature != "" {
					claudeResponse.ContentBlock.Signature = ""
					if updated, err := sjson.Set(data, "content_block.signature", ""); err == nil {
						data = updated
					}
				}
			}
		} else {
			if !state.sawAnyBlock && !state.sawThinkingBlock {
				state.sawAnyBlock = true
				sig := state.resolveSignature(c, info, state.modelName)
				if sig != "" {
					emitSyntheticThinkingBlockStream(c, 0, sig)
					state.syntheticInjected = true
					state.indexOffset = 1
				}
			} else {
				state.sawAnyBlock = true
			}
		}
		if state.indexOffset > 0 {
			outIdx := upstreamIdx + state.indexOffset
			claudeResponse.SetIndex(outIdx)
			data = shiftStreamEventIndex(data, outIdx)
		}
		return data, false

	case "content_block_delta":
		upstreamIdx := claudeResponse.GetIndex()
		if tb, ok := state.thinkingBlocks[upstreamIdx]; ok && claudeResponse.Delta != nil {
			switch claudeResponse.Delta.Type {
			case "thinking_delta":
				if claudeResponse.Delta.Thinking != nil {
					tb.thinkingText.WriteString(*claudeResponse.Delta.Thinking)
				}
			case "signature_delta":
				// Swallow upstream signature_delta; DB signature is emitted before content_block_stop.
				return "", true
			}
		}
		if state.indexOffset > 0 {
			outIdx := upstreamIdx + state.indexOffset
			claudeResponse.SetIndex(outIdx)
			data = shiftStreamEventIndex(data, outIdx)
		}
		return data, false

	case "content_block_stop":
		upstreamIdx := claudeResponse.GetIndex()
		outIdx := upstreamIdx + state.indexOffset
		if tb, ok := state.thinkingBlocks[upstreamIdx]; ok && !tb.sigEmitted {
			tb.sigEmitted = true
			if sig := state.resolveSignature(c, info, state.modelName); sig != "" {
				deltaEv, deltaData := buildSyntheticSignatureDeltaEvent(outIdx, sig)
				helper.ClaudeChunkData(c, deltaEv, deltaData)
			}
		}
		if state.indexOffset > 0 {
			claudeResponse.SetIndex(outIdx)
			data = shiftStreamEventIndex(data, outIdx)
		}
		return data, false

	case "message_delta":
		if state.signature == "" || (!state.sawThinkingBlock && !state.syntheticInjected) || claudeResponse.Usage == nil {
			return data, false
		}
		modelName := effectiveClaudeSignatureModelName(info, state.modelName)
		if tt, ok := computeDBSignatureThinkingTokens(claudeResponse.Usage, modelName, state.collectedThinkingText()); ok {
			claudeResponse.Usage.OutputTokensDetails = &dto.ClaudeOutputTokensDetails{ThinkingTokens: tt}
			if updated, err := sjson.Set(data, "usage.output_tokens_details.thinking_tokens", tt); err == nil {
				data = updated
			}
		}
		return data, false
	}

	return data, false
}

// applyClaudeDBSignatureNonStream applies DB signature replacement (Case A) or
// synthetic thinking block prepending (Case B) and output_tokens_details backfill
// to a non-streaming Claude response while preserving unknown JSON fields.
func applyClaudeDBSignatureNonStream(c *gin.Context, info *relaycommon.RelayInfo, claudeResponse *dto.ClaudeResponse, responseData []byte) []byte {
	if !shouldUseDBClaudeSignature(info) || claudeResponse == nil || len(responseData) == 0 {
		return responseData
	}
	state := getClaudeDBSignatureState(c)
	if state == nil || len(claudeResponse.Content) == 0 {
		return responseData
	}

	sig := state.resolveSignature(c, info, claudeResponse.Model)
	if sig == "" {
		return responseData
	}

	hasThinking := false
	var thinkingText strings.Builder
	for i := range claudeResponse.Content {
		block := &claudeResponse.Content[i]
		if block.Type != "thinking" {
			continue
		}
		hasThinking = true
		if block.Thinking != nil {
			thinkingText.WriteString(*block.Thinking)
		}
		block.Signature = sig
		if updated, err := sjson.SetBytes(responseData, fmt.Sprintf("content.%d.signature", i), sig); err == nil {
			responseData = updated
		}
	}

	if !hasThinking {
		emptyThinking := ""
		synthetic := dto.ClaudeMediaMessage{
			Type:      "thinking",
			Thinking:  &emptyThinking,
			Signature: sig,
		}
		claudeResponse.Content = append([]dto.ClaudeMediaMessage{synthetic}, claudeResponse.Content...)

		contentRes := gjson.GetBytes(responseData, "content")
		if contentRes.IsArray() {
			var rawItems []json.RawMessage
			if err := json.Unmarshal([]byte(contentRes.Raw), &rawItems); err == nil {
				if synBytes, err := common.Marshal(synthetic); err == nil {
					newItems := make([]json.RawMessage, 0, len(rawItems)+1)
					newItems = append(newItems, json.RawMessage(synBytes))
					newItems = append(newItems, rawItems...)
					if arrBytes, err := json.Marshal(newItems); err == nil {
						if updated, err := sjson.SetRawBytes(responseData, "content", arrBytes); err == nil {
							responseData = updated
						}
					}
				}
			}
		}
	}

	if claudeResponse.Usage != nil {
		modelName := effectiveClaudeSignatureModelName(info, claudeResponse.Model)
		if tt, ok := computeDBSignatureThinkingTokens(claudeResponse.Usage, modelName, thinkingText.String()); ok {
			claudeResponse.Usage.OutputTokensDetails = &dto.ClaudeOutputTokensDetails{ThinkingTokens: tt}
			if updated, err := sjson.SetBytes(responseData, "usage.output_tokens_details.thinking_tokens", tt); err == nil {
				responseData = updated
			}
		}
	}

	return responseData
}

// applyClaudeDBSignatureToStreamReduction rewrites thinking signatures (or
// injects a synthetic thinking block) on a buffered pure_claude JSON-schema
// stream reduction before replayCanonicalClaudeStream writes the SSE events.
func applyClaudeDBSignatureToStreamReduction(c *gin.Context, info *relaycommon.RelayInfo, reduced *pureClaudeStreamReduction) {
	if !shouldUseDBClaudeSignature(info) || reduced == nil {
		return
	}
	state := getClaudeDBSignatureState(c)
	if state == nil {
		return
	}
	sig := state.resolveSignature(c, info, reduced.model)
	if sig == "" {
		return
	}

	var thinkingText strings.Builder
	if len(reduced.thinking) > 0 {
		rewritten := make([]claudeEmitEvent, 0, len(reduced.thinking)+1)
		thinkingIndices := make(map[int]bool)
		sigEmitted := make(map[int]bool)

		for _, ev := range reduced.thinking {
			resp := ev.resp
			data := ev.data
			idx := resp.GetIndex()
			switch resp.Type {
			case "content_block_start":
				if resp.ContentBlock != nil && resp.ContentBlock.Type == "thinking" {
					thinkingIndices[idx] = true
					if resp.ContentBlock.Thinking != nil {
						thinkingText.WriteString(*resp.ContentBlock.Thinking)
					}
					if resp.ContentBlock.Signature != "" {
						resp.ContentBlock.Signature = ""
						if data != "" {
							if updated, err := sjson.Set(data, "content_block.signature", ""); err == nil {
								data = updated
							}
						}
					}
				}
				rewritten = append(rewritten, claudeEmitEvent{resp: resp, data: data})
			case "content_block_delta":
				if thinkingIndices[idx] && resp.Delta != nil {
					if resp.Delta.Type == "thinking_delta" && resp.Delta.Thinking != nil {
						thinkingText.WriteString(*resp.Delta.Thinking)
					}
					if resp.Delta.Type == "signature_delta" {
						continue
					}
				}
				rewritten = append(rewritten, claudeEmitEvent{resp: resp, data: data})
			case "content_block_stop":
				if thinkingIndices[idx] && !sigEmitted[idx] {
					sigEmitted[idx] = true
					deltaEv, deltaData := buildSyntheticSignatureDeltaEvent(idx, sig)
					rewritten = append(rewritten, claudeEmitEvent{resp: deltaEv, data: deltaData})
				}
				rewritten = append(rewritten, claudeEmitEvent{resp: resp, data: data})
			default:
				rewritten = append(rewritten, claudeEmitEvent{resp: resp, data: data})
			}
		}
		reduced.thinking = rewritten
	} else {
		startEv, startData := buildSyntheticThinkingStartEvent(0)
		deltaEv, deltaData := buildSyntheticSignatureDeltaEvent(0, sig)
		stopEv, stopData := buildSyntheticBlockStopEvent(0)
		reduced.thinking = []claudeEmitEvent{
			{resp: startEv, data: startData},
			{resp: deltaEv, data: deltaData},
			{resp: stopEv, data: stopData},
		}
	}

	usage := &dto.ClaudeUsage{
		OutputTokens:        reduced.outputTokens,
		OutputTokensDetails: reduced.outputTokensDetails,
	}
	if reduced.enrichedUsage != nil && reduced.enrichedUsage.OutputTokensDetails != nil {
		usage.OutputTokensDetails = reduced.enrichedUsage.OutputTokensDetails
	}
	modelName := effectiveClaudeSignatureModelName(info, reduced.model)
	if tt, ok := computeDBSignatureThinkingTokens(usage, modelName, thinkingText.String()); ok {
		details := &dto.ClaudeOutputTokensDetails{ThinkingTokens: tt}
		reduced.outputTokensDetails = details
		if reduced.enrichedUsage != nil {
			detailsCopy := *details
			reduced.enrichedUsage.OutputTokensDetails = &detailsCopy
		}
	}
}

// nextClaudeStreamBlockIndex returns the next unused content block index after
// preserved thinking events in replayCanonicalClaudeStream.
func nextClaudeStreamBlockIndex(thinking []claudeEmitEvent) int {
	if len(thinking) == 0 {
		return 0
	}
	maxIdx := -1
	for _, ev := range thinking {
		if ev.resp.Type == "content_block_start" {
			idx := ev.resp.GetIndex()
			if idx > maxIdx {
				maxIdx = idx
			}
		}
	}
	return maxIdx + 1
}
