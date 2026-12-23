package claude

import (
	"bytes"
	"strings"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/tidwall/sjson"
)

func kiroClaudeCacheEnrichmentActive(info *relaycommon.RelayInfo) bool {
	return info != nil && info.KiroClaudeCache != nil
}

// applyKiroClaudeCacheToStreamReduction enriches the buffered structured-output
// stream reduction before it is validated and replayed, mirroring the direct
// streaming path. Upstream output_tokens_details (including thinking_tokens
// computed by kiro2api) is preserved without re-estimating locally.
func applyKiroClaudeCacheToStreamReduction(info *relaycommon.RelayInfo, reduction *pureClaudeStreamReduction) {
	if !kiroClaudeCacheEnrichmentActive(info) || reduction == nil {
		return
	}
	usage := &dto.ClaudeUsage{
		InputTokens:              reduction.inputTokens,
		CacheReadInputTokens:     reduction.cacheRead,
		CacheCreationInputTokens: reduction.cacheCreation,
		OutputTokens:             reduction.outputTokens,
		OutputTokensDetails:      reduction.outputTokensDetails,
	}
	if reduction.cacheCreation5m > 0 || reduction.cacheCreation1h > 0 {
		usage.CacheCreation = &dto.ClaudeCacheCreationUsage{
			Ephemeral5mInputTokens: reduction.cacheCreation5m,
			Ephemeral1hInputTokens: reduction.cacheCreation1h,
		}
	}
	service.EnrichKiroClaudeUsage(info, usage)

	reduction.inputTokens = usage.InputTokens
	reduction.cacheRead = usage.CacheReadInputTokens
	reduction.cacheCreation = usage.CacheCreationInputTokens
	reduction.cacheCreation5m = 0
	reduction.cacheCreation1h = 0
	if usage.CacheCreation != nil {
		reduction.cacheCreation5m = usage.CacheCreation.Ephemeral5mInputTokens
		reduction.cacheCreation1h = usage.CacheCreation.Ephemeral1hInputTokens
	}
	reduction.enrichedUsage = usage
}

type kiroClaudeUsagePatchOptions struct {
	IncludeCache   bool
	IncludeService bool
}

// patchKiroClaudeUsageJSON updates only the cache/service usage fields we
// enrich, using sjson so unknown fields and upstream output_tokens_details are
// preserved verbatim.
func patchKiroClaudeUsageJSON(data string, usage *dto.ClaudeUsage, path string, options kiroClaudeUsagePatchOptions) string {
	if data == "" || usage == nil {
		return data
	}
	setInt := func(field string, value int) {
		updated, err := sjson.Set(data, path+"."+field, value)
		if err == nil {
			data = updated
		}
	}
	setString := func(field string, value string) {
		if value == "" {
			return
		}
		updated, err := sjson.Set(data, path+"."+field, value)
		if err == nil {
			data = updated
		}
	}

	if options.IncludeCache {
		setInt("input_tokens", usage.InputTokens)
		setInt("cache_creation_input_tokens", usage.CacheCreationInputTokens)
		setInt("cache_read_input_tokens", usage.CacheReadInputTokens)
		cacheCreation5m := 0
		cacheCreation1h := 0
		if usage.CacheCreation != nil {
			cacheCreation5m = usage.CacheCreation.Ephemeral5mInputTokens
			cacheCreation1h = usage.CacheCreation.Ephemeral1hInputTokens
		}
		setInt("cache_creation.ephemeral_5m_input_tokens", cacheCreation5m)
		setInt("cache_creation.ephemeral_1h_input_tokens", cacheCreation1h)
	}
	if options.IncludeService {
		setString("service_tier", usage.ServiceTier)
		setString("inference_geo", usage.InferenceGeo)
		setString("speed", usage.Speed)
	}
	return data
}

func pureClaudeStripPrivateUsageFieldsEnabled(info *relaycommon.RelayInfo) bool {
	return info != nil &&
		info.ChannelMeta != nil &&
		info.ChannelSetting.PureClaude &&
		info.RelayFormat == types.RelayFormatClaude
}

// stripPureClaudePrivateUsageFields removes new-api's internal
// claude_cache_creation_5_m_tokens / claude_cache_creation_1_h_tokens fields
// from Claude /v1/messages JSON payloads when pure_claude is enabled.
// When pure_claude is off, payloads are returned untouched.
func stripPureClaudePrivateUsageFields(info *relaycommon.RelayInfo, data string) string {
	if !pureClaudeStripPrivateUsageFieldsEnabled(info) || data == "" {
		return data
	}
	if !strings.Contains(data, "claude_cache_creation_") {
		return data
	}
	for _, path := range []string{
		"usage.claude_cache_creation_5_m_tokens",
		"usage.claude_cache_creation_1_h_tokens",
		"message.usage.claude_cache_creation_5_m_tokens",
		"message.usage.claude_cache_creation_1_h_tokens",
	} {
		if updated, err := sjson.Delete(data, path); err == nil {
			data = updated
		}
	}
	return data
}

func stripPureClaudePrivateUsageFieldsBytes(info *relaycommon.RelayInfo, data []byte) []byte {
	if !pureClaudeStripPrivateUsageFieldsEnabled(info) || len(data) == 0 {
		return data
	}
	if !bytes.Contains(data, []byte("claude_cache_creation_")) {
		return data
	}
	return []byte(stripPureClaudePrivateUsageFields(info, string(data)))
}
