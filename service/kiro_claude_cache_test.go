package service

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func useKiroClaudeCacheRedis(t *testing.T) *miniredis.Miniredis {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	previousEnabled, previousRDB := common.RedisEnabled, common.RDB
	common.RedisEnabled = true
	common.RDB = client
	t.Cleanup(func() {
		_ = client.Close()
		common.RedisEnabled = previousEnabled
		common.RDB = previousRDB
	})
	return server
}

func kiroClaudeCacheTestInfo() *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{
		UserId: 7,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelId:         73,
			UpstreamModelName: "claude-opus-5-5",
			ChannelSetting: dto.ChannelSettings{
				PureClaude:           true,
				PureClaudeKiroCompat: true,
			},
		},
	}
}

func kiroClaudeCacheTestRequest(text string, ttl string) *dto.ClaudeRequest {
	cacheControl := map[string]any{"type": "ephemeral"}
	if ttl != "" {
		cacheControl["ttl"] = ttl
	}
	return &dto.ClaudeRequest{
		Model: "claude-opus-5-5",
		System: []any{map[string]any{
			"type":          "text",
			"text":          text,
			"cache_control": cacheControl,
		}},
		Messages: []dto.ClaudeMessage{{Role: "user", Content: "hello"}},
	}
}

func TestPrepareKiroClaudeCacheRespectsKiroCompatSwitch(t *testing.T) {
	info := kiroClaudeCacheTestInfo()
	info.ChannelMeta.ChannelSetting.PureClaudeKiroCompat = false
	request := kiroClaudeCacheTestRequest(strings.Repeat("测", 1200), "")

	PrepareKiroClaudeCache(context.Background(), info, request)

	assert.Nil(t, info.KiroClaudeCache)
}

func TestKiroClaudeCachePlansThenCommitsAndHits(t *testing.T) {
	server := useKiroClaudeCacheRedis(t)
	ctx := context.Background()
	text := strings.Repeat("测", 1200)
	request := kiroClaudeCacheTestRequest(text, "")

	info := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, info, request)
	state := info.KiroClaudeCache
	require.NotNil(t, state)
	require.Equal(t, 1, len(state.Breakpoints))
	require.Greater(t, state.SimulatedCacheCreationInput, 0)
	assert.Zero(t, state.SimulatedCacheReadInput)
	assert.Equal(t, state.TotalSimulatedInput-state.SimulatedCacheCreationInput, state.SimulatedUncachedInput)
	assert.Empty(t, server.Keys(), "planning must not write Redis before a successful response")

	usage := &dto.ClaudeUsage{InputTokens: state.TotalSimulatedInput, OutputTokens: 5}
	applied := EnrichKiroClaudeUsage(info, usage)
	require.True(t, applied)
	assert.Equal(t, state.TotalSimulatedInput, usage.InputTokens+usage.CacheReadInputTokens+usage.CacheCreationInputTokens)
	assert.Equal(t, state.SimulatedCacheCreationInput, usage.CacheCreationInputTokens)

	CommitKiroClaudeCache(ctx, info)
	require.Equal(t, 1, len(server.Keys()))
	assert.True(t, server.TTL(state.Breakpoints[0].Key) > 4*time.Minute)

	secondInfo := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, secondInfo, request)
	second := secondInfo.KiroClaudeCache
	require.NotNil(t, second)
	require.Equal(t, 1, len(second.Breakpoints))
	assert.True(t, second.Breakpoints[0].Hit)
	assert.Equal(t, 0, second.SimulatedCacheCreationInput)
	assert.Equal(t, state.SimulatedCacheCreationInput, second.SimulatedCacheReadInput)
	assert.Equal(t, "5m", second.Breakpoints[0].HitTTL)
}

func TestKiroClaudeCacheOneHourTTL(t *testing.T) {
	server := useKiroClaudeCacheRedis(t)
	ctx := context.Background()
	request := kiroClaudeCacheTestRequest(strings.Repeat("测", 1200), "1h")

	info := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, info, request)
	state := info.KiroClaudeCache
	require.NotNil(t, state)
	require.Greater(t, state.SimulatedEphemeral1hInput, 0)
	assert.Zero(t, state.SimulatedEphemeral5mInput)

	usage := &dto.ClaudeUsage{InputTokens: state.TotalSimulatedInput, OutputTokens: 1}
	require.True(t, EnrichKiroClaudeUsage(info, usage))
	CommitKiroClaudeCache(ctx, info)
	require.Len(t, server.Keys(), 1)
	assert.True(t, server.TTL(state.Breakpoints[0].Key) > 59*time.Minute)
}

func TestKiroClaudeCacheShortPrefixIsNotCached(t *testing.T) {
	server := useKiroClaudeCacheRedis(t)
	ctx := context.Background()
	info := kiroClaudeCacheTestInfo()
	request := kiroClaudeCacheTestRequest("short prompt", "")

	PrepareKiroClaudeCache(ctx, info, request)

	state := info.KiroClaudeCache
	require.NotNil(t, state)
	assert.Empty(t, state.Breakpoints)
	assert.Zero(t, state.SimulatedCacheCreationInput)
	assert.Zero(t, state.SimulatedCacheReadInput)
	assert.Equal(t, state.TotalSimulatedInput, state.SimulatedUncachedInput)
	usage := &dto.ClaudeUsage{InputTokens: state.TotalSimulatedInput, OutputTokens: 1}
	EnrichKiroClaudeUsage(info, usage)
	CommitKiroClaudeCache(ctx, info)
	assert.Empty(t, server.Keys())
}

func TestKiroClaudeCacheKeyIncludesModel(t *testing.T) {
	useKiroClaudeCacheRedis(t)
	ctx := context.Background()
	request := kiroClaudeCacheTestRequest(strings.Repeat("测", 1200), "")
	info := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, info, request)
	usage := &dto.ClaudeUsage{InputTokens: info.KiroClaudeCache.TotalSimulatedInput, OutputTokens: 1}
	EnrichKiroClaudeUsage(info, usage)
	CommitKiroClaudeCache(ctx, info)

	otherModelRequest := kiroClaudeCacheTestRequest(strings.Repeat("测", 1200), "")
	otherModelRequest.Model = "claude-sonnet-5-5"
	otherInfo := kiroClaudeCacheTestInfo()
	otherInfo.ChannelMeta.UpstreamModelName = "claude-sonnet-5-5"
	PrepareKiroClaudeCache(ctx, otherInfo, otherModelRequest)

	require.NotNil(t, otherInfo.KiroClaudeCache)
	assert.Zero(t, otherInfo.KiroClaudeCache.SimulatedCacheReadInput)
	assert.Greater(t, otherInfo.KiroClaudeCache.SimulatedCacheCreationInput, 0)
}

func TestEnrichKiroClaudeUsageScalesToUpstreamTotal(t *testing.T) {
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelSetting: dto.ChannelSettings{PureClaude: true, PureClaudeKiroCompat: true},
		},
		KiroClaudeCache: &relaycommon.KiroClaudeCacheState{
			TotalSimulatedInput:         2000,
			SimulatedUncachedInput:      500,
			SimulatedCacheReadInput:     1000,
			SimulatedCacheCreationInput: 500,
			SimulatedEphemeral5mInput:   300,
			SimulatedEphemeral1hInput:   200,
		},
	}
	usage := &dto.ClaudeUsage{InputTokens: 1000, OutputTokens: 10}

	applied := EnrichKiroClaudeUsage(info, usage)

	require.True(t, applied)
	assert.Equal(t, 1000, usage.InputTokens+usage.CacheReadInputTokens+usage.CacheCreationInputTokens)
	assert.Equal(t, 500, usage.CacheReadInputTokens)
	assert.Equal(t, 250, usage.CacheCreationInputTokens)
	require.NotNil(t, usage.CacheCreation)
	assert.Equal(t, 150, usage.CacheCreation.Ephemeral5mInputTokens)
	assert.Equal(t, 100, usage.CacheCreation.Ephemeral1hInputTokens)
	assert.Equal(t, 250, usage.InputTokens)
	assert.Equal(t, "standard", usage.ServiceTier)
	assert.Equal(t, "global", usage.InferenceGeo)
	assert.Equal(t, "standard", usage.Speed)
}

func TestEnrichKiroClaudeUsagePreservesUpstreamThinkingDetailsAndReusesResolvedSplit(t *testing.T) {
	info := kiroClaudeCacheTestInfo()
	info.KiroClaudeCache = &relaycommon.KiroClaudeCacheState{
		TotalSimulatedInput:         1000,
		SimulatedUncachedInput:      100,
		SimulatedCacheCreationInput: 900,
		SimulatedEphemeral5mInput:   900,
	}

	// Simulate message_start resolving the split once from upstream input_tokens.
	startUsage := &dto.ClaudeUsage{InputTokens: 1100, OutputTokens: 0}
	require.True(t, EnrichKiroClaudeUsage(info, startUsage))
	assert.Equal(t, 110, startUsage.InputTokens)
	assert.Equal(t, 990, startUsage.CacheCreationInputTokens)
	assert.Nil(t, startUsage.OutputTokensDetails)
	assert.True(t, info.KiroClaudeCache.Resolved)

	// Simulate message_delta carrying upstream thinking_tokens without repeating input_tokens.
	deltaUsage := &dto.ClaudeUsage{
		OutputTokens:        50,
		OutputTokensDetails: &dto.ClaudeOutputTokensDetails{ThinkingTokens: 18},
	}
	require.True(t, EnrichKiroClaudeUsage(info, deltaUsage))
	assert.Equal(t, 110, deltaUsage.InputTokens)
	assert.Equal(t, 990, deltaUsage.CacheCreationInputTokens)
	require.NotNil(t, deltaUsage.OutputTokensDetails)
	assert.Equal(t, 18, deltaUsage.OutputTokensDetails.ThinkingTokens)
	assert.Equal(t, 50, deltaUsage.OutputTokens)
}

func TestEnrichKiroClaudeUsageDoesNotFabricateMissingInputTokens(t *testing.T) {
	info := kiroClaudeCacheTestInfo()
	info.KiroClaudeCache = &relaycommon.KiroClaudeCacheState{
		TotalSimulatedInput:         1000,
		SimulatedUncachedInput:      100,
		SimulatedCacheCreationInput: 900,
		SimulatedEphemeral5mInput:   900,
	}
	usage := &dto.ClaudeUsage{InputTokens: 0, OutputTokens: 50}

	applied := EnrichKiroClaudeUsage(info, usage)

	assert.False(t, applied)
	assert.Zero(t, usage.InputTokens)
	assert.Zero(t, usage.CacheCreationInputTokens)
	assert.Nil(t, usage.OutputTokensDetails)
}

func TestKiroCacheBlockWeightTokensIgnoresSignatureAndBase64Image(t *testing.T) {
	imageObj := map[string]any{
		"type": "image",
		"source": map[string]any{
			"type":       "base64",
			"media_type": "image/png",
			"data":       strings.Repeat("A", 100000),
		},
	}
	assert.Equal(t, 1600, kiroCacheBlockWeightTokens(imageObj, []byte("ignored-huge-payload"), "claude-opus-5-5"))

	thinkingObj := map[string]any{
		"type":      "thinking",
		"thinking":  "short thought",
		"signature": strings.Repeat("S", 20000),
	}
	thinkingWeight := kiroCacheBlockWeightTokens(thinkingObj, []byte(strings.Repeat("S", 20000)), "claude-opus-5-5")
	assert.Greater(t, thinkingWeight, 0)
	assert.Less(t, thinkingWeight, 100, "thinking signature must not inflate cache weight")

	redactedObj := map[string]any{
		"type": "redacted_thinking",
		"data": strings.Repeat("R", 20000),
	}
	assert.Zero(t, kiroCacheBlockWeightTokens(redactedObj, []byte(strings.Repeat("R", 20000)), "claude-opus-5-5"))
}

func TestEnrichKiroClaudeUsageKeepsUpstreamCacheValues(t *testing.T) {
	info := kiroClaudeCacheTestInfo()
	info.KiroClaudeCache = &relaycommon.KiroClaudeCacheState{
		TotalSimulatedInput:         1000,
		SimulatedCacheCreationInput: 900,
		SimulatedUncachedInput:      100,
	}
	usage := &dto.ClaudeUsage{
		InputTokens:              11,
		CacheCreationInputTokens: 22,
		CacheReadInputTokens:     33,
		OutputTokens:             5,
	}

	applied := EnrichKiroClaudeUsage(info, usage)

	assert.False(t, applied)
	assert.Equal(t, 11, usage.InputTokens)
	assert.Equal(t, 22, usage.CacheCreationInputTokens)
	assert.Equal(t, 33, usage.CacheReadInputTokens)
	assert.False(t, info.KiroClaudeCache.Applied)
	assert.True(t, info.KiroClaudeCache.SimulationSuppressed)
}
