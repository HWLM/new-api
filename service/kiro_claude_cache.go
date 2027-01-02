package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"

	"github.com/go-redis/redis/v8"
)

const (
	kiroClaudeCacheKeyPrefix       = "newapi:kiro_claude_cache:v1"
	kiroClaudeCacheOpenAIKeyPrefix = "newapi:kiro_claude_cache_oai:v1"
	kiroClaudeCacheMinPrefixTokens = 1024
	kiroClaudeCacheMaxBreakpoints  = 4
	kiroClaudeCacheLookbackBlocks  = 256
	kiroClaudeCacheTTL5mSeconds   = 300
	kiroClaudeCacheTTL1hSeconds   = 3600
	kiroClaudeCacheCommitTimeout  = 3 * time.Second
	kiroClaudeBillingHeaderPrefix = "x-anthropic-billing-header:"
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

type kiroClaudePrefixEntry struct {
	key        string
	cumulative int
}

type kiroClaudeBreakpointTarget struct {
	index int
	ttl   string
}

// PrepareKiroClaudeCache plans the local prompt-cache usage for one Claude
// /v1/messages request. It supports both explicit block-level cache_control
// breakpoints and top-level automatic request.CacheControl, and performs up to
// 20-block backward prefix lookback matching Anthropic's official prompt cache
// lookup semantics.
// It only reads Redis: the resulting state is committed after a successful
// upstream response (see CommitKiroClaudeCache), so failed attempts and
// retries never create phantom cache entries.
func PrepareKiroClaudeCache(ctx context.Context, info *relaycommon.RelayInfo, request *dto.ClaudeRequest) {
	prepareKiroClaudeCacheWithMode(ctx, info, request, kiroClaudeCacheKeyPrefix, false)
}

// PrepareKiroClaudeCacheForOpenAI plans the local automatic prompt-cache usage
// for an OpenAI /v1/chat/completions request converted to a Claude request on a
// Kiro-compatible pure-Claude channel.
// Following Claude / Sub2API automatic 5m prompt-caching semantics (Option B),
// cached prefix hits are credited as cache_read_input_tokens while uncached or
// newly appended segments up to the auto breakpoint are billed as 5m
// cache_creation_input_tokens (1.25x). Prompts shorter than 1024 tokens remain
// uncached 1.0x input tokens.
func PrepareKiroClaudeCacheForOpenAI(ctx context.Context, info *relaycommon.RelayInfo, request *dto.ClaudeRequest) {
	prepareKiroClaudeCacheWithMode(ctx, info, request, kiroClaudeCacheOpenAIKeyPrefix, true)
}

func prepareKiroClaudeCacheWithMode(
	ctx context.Context,
	info *relaycommon.RelayInfo,
	request *dto.ClaudeRequest,
	keyPrefix string,
	openAIAutoMode bool,
) {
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
	scope := fmt.Sprintf("%s:%d:%d:%s", keyPrefix, channelID, userID, model)
	hasher := sha256.New()
	_, _ = hasher.Write([]byte(scope))

	entries := make([]kiroClaudePrefixEntry, len(blocks))
	cumulative := 0
	for i := range blocks {
		block := &blocks[i]
		_, _ = hasher.Write([]byte(block.role))
		_, _ = hasher.Write([]byte{0})
		_, _ = hasher.Write([]byte(strconv.Itoa(len(block.payload))))
		_, _ = hasher.Write([]byte{':'})
		_, _ = hasher.Write(block.payload)
		_, _ = hasher.Write([]byte{0})
		cumulative += block.tokens
		prefixHash := hex.EncodeToString(hasher.Sum(nil))
		entries[i] = kiroClaudePrefixEntry{
			key:        fmt.Sprintf("%s:%d:%d:%s:%s", keyPrefix, channelID, userID, model, prefixHash),
			cumulative: cumulative,
		}
	}

	minPrefixTokens := kiroClaudeMinCacheableTokens(model)

	var targets []kiroClaudeBreakpointTarget
	if openAIAutoMode {
		targets = collectKiroOpenAIAutoBreakpoints(blocks, entries, minPrefixTokens)
	} else {
		targets = collectKiroClaudeBreakpoints(request, blocks, entries, minPrefixTokens)
	}

	accountedIdx := -1
	accountedTokens := 0
	for _, target := range targets {
		bpIdx := target.index
		if bpIdx <= accountedIdx || entries[bpIdx].cumulative < minPrefixTokens {
			continue
		}

		hitIdx, hitTTL := lookupKiroClaudePrefixHit(ctx, entries, bpIdx, accountedIdx, minPrefixTokens)
		if hitIdx == bpIdx {
			segmentTokens := entries[bpIdx].cumulative - accountedTokens
			state.SimulatedCacheReadInput += segmentTokens
			state.Breakpoints = append(state.Breakpoints, relaycommon.KiroClaudeCacheBreakpoint{
				Key:           entries[bpIdx].key,
				TTL:           target.ttl,
				SegmentTokens: segmentTokens,
				Hit:           true,
				HitTTL:        hitTTL,
			})
		} else {
			writeStartTokens := accountedTokens
			if hitIdx > accountedIdx && hitIdx < bpIdx {
				readTokens := entries[hitIdx].cumulative - accountedTokens
				if readTokens > 0 {
					state.SimulatedCacheReadInput += readTokens
					state.Breakpoints = append(state.Breakpoints, relaycommon.KiroClaudeCacheBreakpoint{
						Key:           entries[hitIdx].key,
						TTL:           target.ttl,
						SegmentTokens: readTokens,
						Hit:           true,
						HitTTL:        hitTTL,
					})
				}
				writeStartTokens = entries[hitIdx].cumulative
			}

			writeTokens := entries[bpIdx].cumulative - writeStartTokens
			if writeTokens > 0 {
				if target.ttl == "1h" {
					state.SimulatedEphemeral1hInput += writeTokens
				} else {
					state.SimulatedEphemeral5mInput += writeTokens
				}
				state.SimulatedCacheCreationInput += writeTokens
			}
			state.Breakpoints = append(state.Breakpoints, relaycommon.KiroClaudeCacheBreakpoint{
				Key:           entries[bpIdx].key,
				TTL:           target.ttl,
				SegmentTokens: writeTokens,
				Hit:           false,
			})
		}

		accountedIdx = bpIdx
		accountedTokens = entries[bpIdx].cumulative
	}

	state.SimulatedUncachedInput = totalTokens - state.SimulatedCacheReadInput - state.SimulatedCacheCreationInput
	if state.SimulatedUncachedInput < 0 {
		state.SimulatedUncachedInput = 0
	}
	info.KiroClaudeCache = state
}

func collectKiroClaudeBreakpoints(
	request *dto.ClaudeRequest,
	blocks []kiroClaudeCacheBlock,
	entries []kiroClaudePrefixEntry,
	minPrefixTokens int,
) []kiroClaudeBreakpointTarget {
	targets := make([]kiroClaudeBreakpointTarget, 0, kiroClaudeCacheMaxBreakpoints)
	for i := range blocks {
		if len(targets) >= kiroClaudeCacheMaxBreakpoints {
			break
		}
		if blocks[i].ttl == "" || entries[i].cumulative < minPrefixTokens {
			continue
		}
		targets = append(targets, kiroClaudeBreakpointTarget{
			index: i,
			ttl:   blocks[i].ttl,
		})
	}

	if len(targets) < kiroClaudeCacheMaxBreakpoints && len(blocks) > 0 {
		if topTTL, ok := kiroClaudeCacheTTL(request.CacheControl); ok {
			lastIdx := len(blocks) - 1
			alreadySelected := len(targets) > 0 && targets[len(targets)-1].index == lastIdx
			if !alreadySelected && entries[lastIdx].cumulative >= minPrefixTokens {
				targets = append(targets, kiroClaudeBreakpointTarget{
					index: lastIdx,
					ttl:   topTTL,
				})
			}
		}
	}
	return targets
}

func collectKiroOpenAIAutoBreakpoints(
	blocks []kiroClaudeCacheBlock,
	entries []kiroClaudePrefixEntry,
	minPrefixTokens int,
) []kiroClaudeBreakpointTarget {
	if len(blocks) == 0 {
		return nil
	}
	targets := make([]kiroClaudeBreakpointTarget, 0, 2)
	staticPrefixEnd := -1
	for i := range blocks {
		if blocks[i].role == "tool" || blocks[i].role == "system" {
			staticPrefixEnd = i
		} else {
			break
		}
	}
	if staticPrefixEnd >= 0 && entries[staticPrefixEnd].cumulative >= minPrefixTokens {
		targets = append(targets, kiroClaudeBreakpointTarget{
			index: staticPrefixEnd,
			ttl:   "5m",
		})
	}
	lastIdx := len(blocks) - 1
	if lastIdx != staticPrefixEnd && entries[lastIdx].cumulative >= minPrefixTokens {
		targets = append(targets, kiroClaudeBreakpointTarget{
			index: lastIdx,
			ttl:   "5m",
		})
	}
	return targets
}

// lookupKiroClaudePrefixHit checks bpIdx and up to kiroClaudeCacheLookbackBlocks
// preceding blocks (strictly after accountedIdx) in a single Redis MGET,
// returning the rightmost matching block index and its stored TTL.
func lookupKiroClaudePrefixHit(
	ctx context.Context,
	entries []kiroClaudePrefixEntry,
	bpIdx int,
	accountedIdx int,
	minPrefixTokens int,
) (int, string) {
	minIdx := bpIdx - kiroClaudeCacheLookbackBlocks
	if minIdx <= accountedIdx {
		minIdx = accountedIdx + 1
	}

	candIndices := make([]int, 0, bpIdx-minIdx+1)
	candKeys := make([]string, 0, bpIdx-minIdx+1)
	for i := bpIdx; i >= minIdx; i-- {
		if entries[i].cumulative < minPrefixTokens {
			break
		}
		candIndices = append(candIndices, i)
		candKeys = append(candKeys, entries[i].key)
	}
	if len(candKeys) == 0 {
		return -1, ""
	}

	values, err := common.RDB.MGet(ctx, candKeys...).Result()
	if err != nil {
		return -1, ""
	}
	for i, rawVal := range values {
		if i >= len(candIndices) || rawVal == nil {
			continue
		}
		if ttlStr, ok := rawVal.(string); ok && ttlStr != "" {
			return candIndices[i], ttlStr
		}
	}
	return -1, ""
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
		if role == "system" {
			text = stripKiroCacheSystemBillingHeader(text)
		}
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
		if role == "system" {
			text = stripKiroCacheSystemBillingHeader(text)
		}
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
	blockType, _ := object["type"].(string)
	if role == "system" && (blockType == "" || blockType == "text") {
		if rawText, ok := object["text"].(string); ok {
			stripped := stripKiroCacheSystemBillingHeader(rawText)
			if stripped != rawText {
				if stripped == "" && ttl == "" {
					return blocks
				}
				object["text"] = stripped
			}
		}
	}
	if strings.HasPrefix(role, "message:") && (blockType == "thinking" || blockType == "redacted_thinking") {
		if ttl == "" {
			return blocks
		}
		// Defensive fallback: Anthropic forbids cache_control on thinking
		// blocks, but if a caller attaches one, strip volatile signature/data
		// so the breakpoint remains deterministic without breaking cache hits.
		delete(object, "signature")
		delete(object, "data")
	}
	payload, err := common.Marshal(object)
	if err != nil {
		return blocks
	}
	return appendKiroCacheBlockWithTokens(blocks, role, payload, ttl, kiroCacheBlockWeightTokens(object, payload, model))
}

func isKiroCacheBillingHeaderLine(line string) bool {
	trimmed := strings.TrimSpace(line)
	if len(trimmed) < len(kiroClaudeBillingHeaderPrefix) {
		return false
	}
	return strings.EqualFold(trimmed[:len(kiroClaudeBillingHeaderPrefix)], kiroClaudeBillingHeaderPrefix)
}

// stripKiroCacheSystemBillingHeader removes Claude Code's per-request
// `x-anthropic-billing-header: ...` attribution line (which may carry a
// volatile `cch=` hash) from system text before prompt-cache hashing.
// Anthropic's official prompt cache ignores this header; hashing it verbatim
// invalidates `system` and every subsequent message on every turn.
func stripKiroCacheSystemBillingHeader(text string) string {
	if text == "" {
		return ""
	}
	if !strings.Contains(strings.ToLower(text), kiroClaudeBillingHeaderPrefix) {
		return text
	}
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	lines := strings.Split(normalized, "\n")
	kept := make([]string, 0, len(lines))
	removed := false
	for _, line := range lines {
		if isKiroCacheBillingHeaderLine(line) {
			removed = true
			continue
		}
		kept = append(kept, line)
	}
	if !removed {
		return text
	}
	return strings.Join(kept, "\n")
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
// letting base64 image/document payloads (including those nested inside
// tool_result.content) or opaque thinking signatures distort the ratio.
func kiroCacheBlockWeightTokens(object map[string]any, payload []byte, model string) int {
	blockType, _ := object["type"].(string)
	switch blockType {
	case "image":
		return kiroCacheImageWeightTokens(object)
	case "document":
		return kiroCacheDocumentWeightTokens(object, model)
	case "tool_result":
		return kiroCacheToolResultWeightTokens(object, payload, model)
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

func kiroCacheDocumentWeightTokens(object map[string]any, model string) int {
	if object == nil {
		return kiroMediaPDFPageTokens
	}
	extra := 0
	if title, ok := object["title"].(string); ok && title != "" {
		extra += CountTextToken(title, model)
	}
	if ctxText, ok := object["context"].(string); ok && ctxText != "" {
		extra += CountTextToken(ctxText, model)
	}
	source, ok := object["source"].(map[string]any)
	if !ok || source == nil {
		return extra + kiroMediaPDFPageTokens
	}
	srcType := strings.ToLower(strings.TrimSpace(fmt.Sprint(source["type"])))
	if _, isStr := source["type"].(string); !isStr {
		srcType = ""
	}
	switch srcType {
	case "text":
		if data, ok := source["data"].(string); ok {
			return extra + CountTextToken(data, model)
		}
		return extra
	case "content":
		return extra + kiroCacheNestedContentWeightTokens(source["content"], model)
	case "base64":
		mediaType, _ := source["media_type"].(string)
		mediaType = strings.ToLower(strings.TrimSpace(mediaType))
		if strings.HasPrefix(mediaType, "image/") {
			return extra + kiroCacheImageSourceWeightTokens(source)
		}
		dataStr, _ := source["data"].(string)
		if strings.HasPrefix(mediaType, "text/") || mediaType == "application/json" {
			if decoded, _, ok := decodeKiroMediaBase64Bounded(dataStr, kiroMediaTextDocMaxDecodeBytes); ok {
				return extra + CountTextToken(string(decoded), model)
			}
			return extra + kiroMediaPDFPageTokens
		}
		if mediaType == "" || mediaType == "application/pdf" {
			decoded, estDecodedLen, ok := decodeKiroMediaBase64Bounded(dataStr, kiroMediaPDFMaxDecodeB64Bytes)
			pages := 0
			if ok && len(decoded) > 0 {
				pages = estimateKiroPDFPageCount(decoded)
			}
			if pages <= 0 {
				pages = estimateKiroPDFPagesFromByteSize(estDecodedLen)
			}
			return extra + pages*kiroMediaPDFPageTokens
		}
		return extra + kiroMediaPDFPageTokens
	default:
		return extra + kiroMediaPDFPageTokens
	}
}

func kiroCacheToolResultWeightTokens(object map[string]any, payload []byte, model string) int {
	content, exists := object["content"]
	if !exists || content == nil {
		return CountTextToken(string(payload), model)
	}
	if _, ok := content.([]any); !ok {
		return CountTextToken(string(payload), model)
	}
	return 16 + kiroCacheNestedContentWeightTokens(content, model)
}

func kiroCacheNestedContentWeightTokens(content any, model string) int {
	switch value := content.(type) {
	case string:
		if value == "" {
			return 0
		}
		return CountTextToken(value, model)
	case []any:
		total := 0
		for _, item := range value {
			switch elem := item.(type) {
			case string:
				if elem != "" {
					total += CountTextToken(elem, model)
				}
			case map[string]any:
				elemType, _ := elem["type"].(string)
				switch elemType {
				case "image":
					total += kiroCacheImageWeightTokens(elem)
				case "document":
					total += kiroCacheDocumentWeightTokens(elem, model)
				case "text":
					if text, ok := elem["text"].(string); ok && text != "" {
						total += CountTextToken(text, model)
					}
				default:
					if rawElem, err := common.Marshal(elem); err == nil {
						total += kiroCacheBlockWeightTokens(elem, rawElem, model)
					}
				}
			default:
				if rawElem, err := common.Marshal(elem); err == nil {
					total += CountTextToken(string(rawElem), model)
				}
			}
		}
		return total
	default:
		if raw, err := common.Marshal(content); err == nil {
			return CountTextToken(string(raw), model)
		}
		return 0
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
	case json.RawMessage:
		if len(value) == 0 {
			return "", false
		}
		if err := common.Unmarshal(value, &object); err != nil {
			return "", false
		}
	case []byte:
		if len(value) == 0 {
			return "", false
		}
		if err := common.Unmarshal(value, &object); err != nil {
			return "", false
		}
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
// It detaches from caller cancellation (with a bounded timeout) so streaming
// clients that close the HTTP connection immediately upon receiving [DONE] or
// message_stop do not abort the Redis write and break next-turn cache hits.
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
	baseCtx := context.Background()
	if ctx != nil {
		baseCtx = context.WithoutCancel(ctx)
	}
	commitCtx, cancel := context.WithTimeout(baseCtx, kiroClaudeCacheCommitTimeout)
	defer cancel()
	for _, breakpoint := range state.Breakpoints {
		ttl := breakpoint.TTL
		if breakpoint.Hit {
			ttl = breakpoint.HitTTL
		}
		seconds := kiroClaudeCacheTTLSeconds(ttl)
		if err := kiroClaudeCacheCommitScript.Run(commitCtx, common.RDB, []string{breakpoint.Key}, seconds, ttl).Err(); err != nil {
			logger.LogWarn(commitCtx, fmt.Sprintf("kiro claude cache commit failed: %v", err))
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
	if state.IdentityOverrideTokens > 0 {
		total -= state.IdentityOverrideTokens
		if total < 1 {
			total = 1
		}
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

func parseKiroClaudeModelMajorMinor(model string) (major int, minor int, ok bool) {
	m := strings.ToLower(strings.TrimSpace(model))
	if !strings.Contains(m, "claude") {
		return -1, -1, false
	}
	parts := strings.FieldsFunc(m, func(r rune) bool {
		return r == '-' || r == '.' || r == '_' || r == '/' || r == '@' || r == ':'
	})
	for i, part := range parts {
		if len(part) == 0 || len(part) > 2 {
			continue
		}
		v, err := strconv.Atoi(part)
		if err != nil {
			continue
		}
		major = v
		minor = -1
		if i+1 < len(parts) && len(parts[i+1]) > 0 && len(parts[i+1]) <= 2 {
			if mv, err := strconv.Atoi(parts[i+1]); err == nil {
				minor = mv
			}
		}
		return major, minor, true
	}
	return -1, -1, false
}

// kiroClaudeMinCacheableTokens returns the minimum cacheable prefix length (in
// tokens) per Claude model generation, aligned with Anthropic's Prompt Caching
// rules and sub2api's ClaudeModelMinCacheableTokens:
//   - 512:  opus 5 / 5.5 / 5.6+, sonnet 5.5 / 5.6+, haiku 5.5+, fable 5+, mythos 5+, 6.x+
//   - 1024: sonnet 5, opus 4.8, opus 4.1, sonnet 4.6 / 4.5, unknown fallback
//   - 2048: opus 4.7, mythos-preview, haiku 3 / 3.5
//   - 4096: opus 4.6 / 4.5, haiku 4.5
func kiroClaudeMinCacheableTokens(model string) int {
	m := strings.ToLower(strings.TrimSpace(model))
	if !strings.Contains(m, "claude") {
		return kiroClaudeCacheMinPrefixTokens
	}
	major, minor, ok := parseKiroClaudeModelMajorMinor(m)
	if !ok {
		if strings.Contains(m, "mythos") && strings.Contains(m, "preview") {
			return 2048
		}
		return kiroClaudeCacheMinPrefixTokens
	}
	if major >= 6 {
		return 512
	}
	if major == 5 {
		if strings.Contains(m, "fable") || strings.Contains(m, "mythos") || strings.Contains(m, "opus") {
			return 512
		}
		if minor >= 5 {
			return 512
		}
		return 1024
	}
	if major == 4 {
		if strings.Contains(m, "haiku") {
			return 4096
		}
		if strings.Contains(m, "opus") {
			switch minor {
			case 5, 6:
				return 4096
			case 7:
				return 2048
			default:
				return 1024
			}
		}
		return 1024
	}
	if major == 3 && strings.Contains(m, "haiku") {
		return 2048
	}
	return kiroClaudeCacheMinPrefixTokens
}
