package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strconv"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"

	"github.com/go-redis/redis/v8"
)

const (
	kiroClaudeCacheKeyPrefix       = "newapi:kiro_claude_cache:v1"
	kiroClaudeCacheMinPrefixTokens = 1024
	kiroClaudeCacheMaxBreakpoints  = 4
	kiroClaudeCacheTTL5mSeconds    = 300
	kiroClaudeCacheTTL1hSeconds    = 3600
)

var kiroClaudeCacheCommitScript = redis.NewScript(`
local existing = redis.call('GET', KEYS[1])
if existing then
  redis.call('EXPIRE', KEYS[1], ARGV[1])
  return existing
end
redis.call('SET', KEYS[1], ARGV[2], 'EX', ARGV[1])
return ARGV[2]
`)

type kiroClaudeCacheBlock struct {
	role    string
	payload []byte
	ttl     string
	tokens  int
}

func kiroClaudeCacheModelName(info *relaycommon.RelayInfo, request *dto.ClaudeRequest) string {
	if request != nil && request.Model != "" {
		return request.Model
	}
	if info != nil {
		if name := info.GetUpstreamModelName(); name != "" {
			return name
		}
		if name := info.GetOriginModelName(); name != "" {
			return name
		}
	}
	return "claude"
}

// PrepareKiroClaudeCache plans the local prompt-cache usage for one request.
// It only reads Redis: the resulting state is committed after a successful
// upstream response (see CommitKiroClaudeCache), so failed attempts and
// retries never create phantom cache entries.
func PrepareKiroClaudeCache(ctx context.Context, info *relaycommon.RelayInfo, request *dto.ClaudeRequest) {
	if info == nil || info.ChannelMeta == nil || request == nil ||
		!info.ChannelSetting.PureClaude || !info.ChannelSetting.PureClaudeKiroCompat {
		return
	}
	model := kiroClaudeCacheModelName(info, request)
	blocks := kiroClaudeCacheBlocks(request, model)
	state := &relaycommon.KiroClaudeCacheState{}

	totalTokens := 0
	for i := range blocks {
		totalTokens += blocks[i].tokens
	}
	state.TotalSimulatedInput = totalTokens

	if !common.RedisEnabled || common.RDB == nil || len(blocks) == 0 {
		state.SimulatedUncachedInput = totalTokens
		info.KiroClaudeCache = state
		return
	}

	channelID := info.GetChannelID()
	userID := info.UserId
	scope := fmt.Sprintf("%s:%d:%d:%s", kiroClaudeCacheKeyPrefix, channelID, userID, model)
	hasher := sha256.New()
	_, _ = hasher.Write([]byte(scope))

	cumulative := 0
	accounted := 0
	breakpointCount := 0
	for i := range blocks {
		block := &blocks[i]
		_, _ = hasher.Write([]byte(block.role))
		_, _ = hasher.Write([]byte{0})
		_, _ = hasher.Write([]byte(strconv.Itoa(len(block.payload))))
		_, _ = hasher.Write([]byte{':'})
		_, _ = hasher.Write(block.payload)
		_, _ = hasher.Write([]byte{0})
		cumulative += block.tokens

		if block.ttl == "" || cumulative < kiroClaudeCacheMinPrefixTokens || breakpointCount >= kiroClaudeCacheMaxBreakpoints {
			continue
		}

		prefixHash := hex.EncodeToString(hasher.Sum(nil))
		key := fmt.Sprintf("%s:%d:%d:%s:%s", kiroClaudeCacheKeyPrefix, channelID, userID, model, prefixHash)
		segmentTokens := cumulative - accounted
		breakpoint := relaycommon.KiroClaudeCacheBreakpoint{
			Key:           key,
			TTL:           block.ttl,
			SegmentTokens: segmentTokens,
		}
		value, err := common.RDB.Get(ctx, key).Result()
		if err == nil && value != "" {
			breakpoint.Hit = true
			breakpoint.HitTTL = value
			state.SimulatedCacheReadInput += segmentTokens
		} else {
			if block.ttl == "1h" {
				state.SimulatedEphemeral1hInput += segmentTokens
			} else {
				state.SimulatedEphemeral5mInput += segmentTokens
			}
			state.SimulatedCacheCreationInput += segmentTokens
		}
		state.Breakpoints = append(state.Breakpoints, breakpoint)
		accounted = cumulative
		breakpointCount++
	}

	state.SimulatedUncachedInput = totalTokens - accounted
	info.KiroClaudeCache = state
}

func kiroClaudeCacheBlocks(request *dto.ClaudeRequest, model string) []kiroClaudeCacheBlock {
	var blocks []kiroClaudeCacheBlock
	blocks = appendKiroCacheBlocks(blocks, "tool", request.Tools, model)
	blocks = appendKiroCacheBlocks(blocks, "system", request.System, model)
	for i := range request.Messages {
		message := &request.Messages[i]
		blocks = appendKiroCacheBlocks(blocks, "message:"+message.Role, message.Content, model)
	}
	return blocks
}

func appendKiroCacheBlocks(blocks []kiroClaudeCacheBlock, role string, value any, model string) []kiroClaudeCacheBlock {
	if value == nil {
		return blocks
	}
	if text, ok := value.(string); ok {
		if text == "" {
			return blocks
		}
		return appendKiroCacheBlock(blocks, role, []byte(text), "", model)
	}
	raw, err := common.Marshal(value)
	if err != nil {
		return blocks
	}
	var items []any
	if err := common.Unmarshal(raw, &items); err == nil {
		for _, item := range items {
			blocks = appendKiroCacheBlockFromValue(blocks, role, item, model)
		}
		return blocks
	}
	return appendKiroCacheBlockFromValue(blocks, role, value, model)
}

func appendKiroCacheBlockFromValue(blocks []kiroClaudeCacheBlock, role string, value any, model string) []kiroClaudeCacheBlock {
	if text, ok := value.(string); ok {
		if text == "" {
			return blocks
		}
		return appendKiroCacheBlock(blocks, role, []byte(text), "", model)
	}
	raw, err := common.Marshal(value)
	if err != nil {
		return blocks
	}
	var object map[string]any
	if err := common.Unmarshal(raw, &object); err != nil || object == nil {
		return appendKiroCacheBlock(blocks, role, raw, "", model)
	}
	ttl := ""
	if cacheControl, ok := object["cache_control"]; ok {
		if detected, present := kiroClaudeCacheTTL(cacheControl); present {
			ttl = detected
		}
		delete(object, "cache_control")
	}
	payload, err := common.Marshal(object)
	if err != nil {
		return blocks
	}
	return appendKiroCacheBlockWithTokens(blocks, role, payload, ttl, kiroCacheBlockWeightTokens(object, payload, model))
}

func appendKiroCacheBlock(blocks []kiroClaudeCacheBlock, role string, payload []byte, ttl string, model string) []kiroClaudeCacheBlock {
	if len(payload) == 0 {
		return blocks
	}
	return appendKiroCacheBlockWithTokens(blocks, role, payload, ttl, CountTextToken(string(payload), model))
}

func appendKiroCacheBlockWithTokens(blocks []kiroClaudeCacheBlock, role string, payload []byte, ttl string, tokens int) []kiroClaudeCacheBlock {
	if len(payload) == 0 {
		return blocks
	}
	return append(blocks, kiroClaudeCacheBlock{
		role:    role,
		payload: payload,
		ttl:     ttl,
		tokens:  tokens,
	})
}

// kiroCacheBlockWeightTokens estimates a block's relative token weight for
// cache-breakpoint threshold (1024) and prefix-share ratio calculation without
// letting base64 image payloads or opaque thinking signatures distort the ratio.
func kiroCacheBlockWeightTokens(object map[string]any, payload []byte, model string) int {
	blockType, _ := object["type"].(string)
	switch blockType {
	case "image":
		return 1600
	case "thinking":
		thinking, _ := object["thinking"].(string)
		if thinking == "" {
			return 0
		}
		return CountTextToken(thinking, model)
	case "redacted_thinking":
		return 0
	default:
		return CountTextToken(string(payload), model)
	}
}

func kiroClaudeCacheTTL(cacheControl any) (string, bool) {
	if cacheControl == nil {
		return "", false
	}
	var object map[string]any
	switch value := cacheControl.(type) {
	case map[string]any:
		object = value
	default:
		raw, err := common.Marshal(value)
		if err != nil {
			return "", false
		}
		if err := common.Unmarshal(raw, &object); err != nil {
			return "", false
		}
	}
	if object == nil {
		return "", false
	}
	if kind, ok := object["type"].(string); ok && kind != "" && kind != "ephemeral" {
		return "", false
	}
	if ttl, ok := object["ttl"].(string); ok && ttl == "1h" {
		return "1h", true
	}
	return "5m", true
}

// CommitKiroClaudeCache writes the planned cache entries after a successful
// response. It never creates entries for a request that was not applied (for
// example when the upstream already supplied real cache usage).
func CommitKiroClaudeCache(ctx context.Context, info *relaycommon.RelayInfo) {
	if info == nil || info.KiroClaudeCache == nil {
		return
	}
	state := info.KiroClaudeCache
	if state.Committed {
		return
	}
	if !common.RedisEnabled || common.RDB == nil || !state.Applied || len(state.Breakpoints) == 0 {
		state.Committed = true
		return
	}
	for _, breakpoint := range state.Breakpoints {
		ttl := breakpoint.TTL
		if breakpoint.Hit {
			ttl = breakpoint.HitTTL
		}
		seconds := kiroClaudeCacheTTLSeconds(ttl)
		if err := kiroClaudeCacheCommitScript.Run(ctx, common.RDB, []string{breakpoint.Key}, seconds, ttl).Err(); err != nil {
			logger.LogWarn(ctx, fmt.Sprintf("kiro claude cache commit failed: %v", err))
		}
	}
	state.Committed = true
}

func kiroClaudeCacheTTLSeconds(ttl string) int {
	if ttl == "1h" {
		return kiroClaudeCacheTTL1hSeconds
	}
	return kiroClaudeCacheTTL5mSeconds
}

// EnrichKiroClaudeUsage applies the simulated multi-turn prompt-cache split
// (ephemeral_5m_input_tokens, ephemeral_1h_input_tokens,
// cache_creation_input_tokens, cache_read_input_tokens) anchored on the
// upstream-reported input_tokens, plus standard protocol metadata fields.
// Upstream-reported cache values and output_tokens_details (e.g. thinking_tokens
// computed by kiro2api) are preserved untouched.
func EnrichKiroClaudeUsage(info *relaycommon.RelayInfo, usage *dto.ClaudeUsage) bool {
	if info == nil || info.KiroClaudeCache == nil || usage == nil {
		return false
	}
	state := info.KiroClaudeCache
	cacheApplied := false

	if hasUpstreamClaudeCacheUsage(usage) {
		state.SimulationSuppressed = true
		state.Applied = false
	} else if !state.SimulationSuppressed {
		if resolveKiroClaudeCacheUsage(state, usage.InputTokens) {
			usage.InputTokens = state.InputTokens
			usage.CacheReadInputTokens = state.CacheReadInputTokens
			usage.CacheCreationInputTokens = state.CacheCreationInputTokens
			usage.CacheCreation = &dto.ClaudeCacheCreationUsage{
				Ephemeral5mInputTokens: state.Ephemeral5mInputTokens,
				Ephemeral1hInputTokens: state.Ephemeral1hInputTokens,
			}
			state.Applied = true
			cacheApplied = true
		}
	}

	if usage.ServiceTier == "" {
		usage.ServiceTier = "standard"
	}
	if usage.InferenceGeo == "" {
		usage.InferenceGeo = "global"
	}
	if usage.Speed == "" {
		usage.Speed = "standard"
	}

	return cacheApplied
}

func resolveKiroClaudeCacheUsage(state *relaycommon.KiroClaudeCacheState, upstreamTotalInput int) bool {
	if state == nil {
		return false
	}
	if state.Resolved {
		return state.Applied
	}
	total := upstreamTotalInput
	if total <= 0 {
		// Upstream did not report input_tokens yet (e.g. a bare message_delta
		// before message_start, or an upstream error). Do not fabricate total
		// input_tokens locally; wait for a positive upstream total.
		return false
	}
	simulatedTotal := state.TotalSimulatedInput
	if simulatedTotal <= 0 {
		state.InputTokens = total
		state.Resolved = true
		return true
	}

	scale := func(value int) int {
		if value <= 0 {
			return 0
		}
		return int(int64(value) * int64(total) / int64(simulatedTotal))
	}
	cacheRead := scale(state.SimulatedCacheReadInput)
	cacheCreation5m := scale(state.SimulatedEphemeral5mInput)
	cacheCreation1h := scale(state.SimulatedEphemeral1hInput)
	cacheCreation := cacheCreation5m + cacheCreation1h
	if cacheRead+cacheCreation > total {
		// Integer flooring normally cannot exceed the total, but keep the
		// invariant defensively so billing can never see cache tokens above
		// the upstream-reported input.
		if cacheCreation > total {
			cacheCreation = total
			cacheCreation5m = total
			cacheCreation1h = 0
		}
		if cacheRead > total-cacheCreation {
			cacheRead = total - cacheCreation
		}
	}
	state.CacheReadInputTokens = cacheRead
	state.CacheCreationInputTokens = cacheCreation
	state.Ephemeral5mInputTokens = cacheCreation5m
	state.Ephemeral1hInputTokens = cacheCreation1h
	state.InputTokens = total - cacheRead - cacheCreation
	state.Resolved = true
	return true
}

func hasUpstreamClaudeCacheUsage(usage *dto.ClaudeUsage) bool {
	if usage == nil {
		return false
	}
	if usage.CacheCreationInputTokens > 0 || usage.CacheReadInputTokens > 0 ||
		usage.ClaudeCacheCreation5mTokens > 0 || usage.ClaudeCacheCreation1hTokens > 0 {
		return true
	}
	return usage.CacheCreation != nil &&
		(usage.CacheCreation.Ephemeral5mInputTokens > 0 || usage.CacheCreation.Ephemeral1hInputTokens > 0)
}
