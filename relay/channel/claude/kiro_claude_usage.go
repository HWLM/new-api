package claude

import (
	"strings"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"

	"github.com/tidwall/sjson"
)

func kiroClaudeCacheEnrichmentActive(info *relaycommon.RelayInfo) bool {
	return info != nil && info.KiroClaudeCache != nil
}

func kiroClaudeUsageModelName(info *relaycommon.RelayInfo, responseModel string, fallback string) string {
	if info != nil {
		if name := info.GetUpstreamModelName(); name != "" {
			return name
		}
		if name := info.GetOriginModelName(); name != "" {
			return name
		}
	}
	if responseModel != "" {
		return responseModel
	}
	if fallback != "" {
		return fallback
	}
	return "claude"
}

func claudeThinkingText(content []dto.ClaudeMediaMessage) string {
	var builder strings.Builder
	for i := range content {
		block := &content[i]
		if block.Type == "thinking" && block.Thinking != nil {
			builder.WriteString(*block.Thinking)
		}
	}
	return builder.String()
}

// applyKiroClaudeCacheToStreamReduction enriches the buffered structured-output
// stream reduction before it is validated and replayed, mirroring the direct
// streaming path.
func applyKiroClaudeCacheToStreamReduction(info *relaycommon.RelayInfo, reduction *pureClaudeStreamReduction) {
	if !kiroClaudeCacheEnrichmentActive(info) || reduction == nil {
		return
	}
	usage := &dto.ClaudeUsage{
		InputTokens:              reduction.inputTokens,
		CacheReadInputTokens:     reduction.cacheRead,
		CacheCreationInputTokens: reduction.cacheCreation,
		OutputTokens:             reduction.outputTokens,
	}
	if reduction.cacheCreation5m > 0 || reduction.cacheCreation1h > 0 {
		usage.CacheCreation = &dto.ClaudeCacheCreationUsage{
			Ephemeral5mInputTokens: reduction.cacheCreation5m,
			Ephemeral1hInputTokens: reduction.cacheCreation1h,
		}
	}
	modelName := kiroClaudeUsageModelName(info, reduction.model, "")
	thinkingTokens := service.CountKiroThinkingTokens(streamReductionThinkingText(reduction), modelName)
	service.EnrichKiroClaudeUsage(info, usage, thinkingTokens, true)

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

func streamReductionThinkingText(reduction *pureClaudeStreamReduction) string {
	var builder strings.Builder
	for i := range reduction.thinking {
		data := reduction.thinking[i].data
		if data == "" {
			continue
		}
		var response dto.ClaudeResponse
		if err := common.UnmarshalJsonStr(data, &response); err != nil {
			continue
		}
		if response.Type == "content_block_delta" && response.Delta != nil && response.Delta.Thinking != nil {
			builder.WriteString(*response.Delta.Thinking)
		}
	}
	return builder.String()
}

type kiroClaudeUsagePatchOptions struct {
	IncludeCache    bool
	IncludeService  bool
	IncludeThinking bool
}

// patchKiroClaudeUsageJSON updates only the usage fields we enrich, using
// sjson so unknown fields on the upstream response are preserved.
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
	if options.IncludeThinking && usage.OutputTokensDetails != nil {
		setInt("output_tokens_details.thinking_tokens", usage.OutputTokensDetails.ThinkingTokens)
	}
	return data
}
