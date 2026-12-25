package service

import (
	"context"
	"encoding/json"
	"fmt"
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

func TestKiroClaudeCacheMovingBreakpointLookbackHitsPreviousTurn(t *testing.T) {
	useKiroClaudeCacheRedis(t)
	ctx := context.Background()
	sysText := strings.Repeat("系", 1200)
	historyText := strings.Repeat("历", 1500)

	// Turn 1: bp1 on system, bp2 on U2.
	turn1Req := &dto.ClaudeRequest{
		Model: "claude-opus-5-5",
		System: []any{map[string]any{
			"type":          "text",
			"text":          sysText,
			"cache_control": map[string]any{"type": "ephemeral"},
		}},
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: []any{map[string]any{"type": "text", "text": historyText}}},
			{Role: "assistant", Content: []any{map[string]any{"type": "text", "text": "assistant turn 1 reply"}}},
			{Role: "user", Content: []any{map[string]any{
				"type":          "text",
				"text":          "turn 1 follow-up question",
				"cache_control": map[string]any{"type": "ephemeral"},
			}}},
		},
	}
	info1 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, info1, turn1Req)
	s1 := info1.KiroClaudeCache
	require.NotNil(t, s1)
	assert.Zero(t, s1.SimulatedCacheReadInput)
	assert.Equal(t, s1.TotalSimulatedInput, s1.SimulatedCacheCreationInput)
	require.True(t, EnrichKiroClaudeUsage(info1, &dto.ClaudeUsage{InputTokens: s1.TotalSimulatedInput, OutputTokens: 10}))
	CommitKiroClaudeCache(ctx, info1)

	// Turn 2: client moves bp2 from U2 to U3 (removing cache_control from U2).
	turn2Req := &dto.ClaudeRequest{
		Model: "claude-opus-5-5",
		System: []any{map[string]any{
			"type":          "text",
			"text":          sysText,
			"cache_control": map[string]any{"type": "ephemeral"},
		}},
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: []any{map[string]any{"type": "text", "text": historyText}}},
			{Role: "assistant", Content: []any{map[string]any{"type": "text", "text": "assistant turn 1 reply"}}},
			{Role: "user", Content: []any{map[string]any{"type": "text", "text": "turn 1 follow-up question"}}},
			{Role: "assistant", Content: []any{map[string]any{"type": "text", "text": "assistant turn 2 reply"}}},
			{Role: "user", Content: []any{map[string]any{
				"type":          "text",
				"text":          "turn 2 next question",
				"cache_control": map[string]any{"type": "ephemeral"},
			}}},
		},
	}
	info2 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, info2, turn2Req)
	s2 := info2.KiroClaudeCache
	require.NotNil(t, s2)
	assert.Equal(t, s1.TotalSimulatedInput, s2.SimulatedCacheReadInput, "entire turn-1 history must hit cache_read via lookback")
	assert.Equal(t, s2.TotalSimulatedInput-s1.TotalSimulatedInput, s2.SimulatedCacheCreationInput, "only newly added turn-2 messages should be billed as cache_creation")
	assert.Zero(t, s2.SimulatedUncachedInput)
	require.True(t, EnrichKiroClaudeUsage(info2, &dto.ClaudeUsage{InputTokens: s2.TotalSimulatedInput, OutputTokens: 10}))
	CommitKiroClaudeCache(ctx, info2)

	// Turn 3: bp2 moves again from U3 to U4.
	turn3Req := &dto.ClaudeRequest{
		Model:  "claude-opus-5-5",
		System: turn2Req.System,
		Messages: append(
			[]dto.ClaudeMessage{
				{Role: "user", Content: []any{map[string]any{"type": "text", "text": historyText}}},
				{Role: "assistant", Content: []any{map[string]any{"type": "text", "text": "assistant turn 1 reply"}}},
				{Role: "user", Content: []any{map[string]any{"type": "text", "text": "turn 1 follow-up question"}}},
				{Role: "assistant", Content: []any{map[string]any{"type": "text", "text": "assistant turn 2 reply"}}},
				{Role: "user", Content: []any{map[string]any{"type": "text", "text": "turn 2 next question"}}},
			},
			dto.ClaudeMessage{Role: "assistant", Content: []any{map[string]any{"type": "text", "text": "assistant turn 3 reply"}}},
			dto.ClaudeMessage{Role: "user", Content: []any{map[string]any{
				"type":          "text",
				"text":          "turn 3 next question",
				"cache_control": map[string]any{"type": "ephemeral"},
			}}},
		),
	}
	info3 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, info3, turn3Req)
	s3 := info3.KiroClaudeCache
	require.NotNil(t, s3)
	assert.Equal(t, s2.TotalSimulatedInput, s3.SimulatedCacheReadInput, "turn-2 full prefix must hit cache_read via lookback")
	assert.Equal(t, s3.TotalSimulatedInput-s2.TotalSimulatedInput, s3.SimulatedCacheCreationInput)
}

func TestKiroClaudeCacheLookbackRespects20BlockLimit(t *testing.T) {
	useKiroClaudeCacheRedis(t)
	ctx := context.Background()
	baseText := strings.Repeat("基", 1200)

	// Seed Turn 1 cache at block index 0.
	turn1Req := &dto.ClaudeRequest{
		Model: "claude-opus-5-5",
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: []any{map[string]any{
				"type":          "text",
				"text":          baseText,
				"cache_control": map[string]any{"type": "ephemeral"},
			}}},
		},
	}
	info1 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, info1, turn1Req)
	baseTokens := info1.KiroClaudeCache.TotalSimulatedInput
	require.True(t, EnrichKiroClaudeUsage(info1, &dto.ClaudeUsage{InputTokens: baseTokens, OutputTokens: 1}))
	CommitKiroClaudeCache(ctx, info1)

	makeWithExtra := func(extraBlocks int) *dto.ClaudeRequest {
		msgs := []dto.ClaudeMessage{
			{Role: "user", Content: []any{map[string]any{"type": "text", "text": baseText}}},
		}
		for i := 1; i <= extraBlocks; i++ {
			role := "assistant"
			if i%2 == 0 {
				role = "user"
			}
			block := map[string]any{"type": "text", "text": fmt.Sprintf("block-%d", i)}
			if i == extraBlocks {
				block["cache_control"] = map[string]any{"type": "ephemeral"}
			}
			msgs = append(msgs, dto.ClaudeMessage{Role: role, Content: []any{block}})
		}
		return &dto.ClaudeRequest{Model: "claude-opus-5-5", Messages: msgs}
	}

	// Exactly 20 blocks ahead: index 0 is within 20-block lookback -> HIT.
	infoWithin := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, infoWithin, makeWithExtra(20))
	assert.Equal(t, baseTokens, infoWithin.KiroClaudeCache.SimulatedCacheReadInput)
	assert.Equal(t, infoWithin.KiroClaudeCache.TotalSimulatedInput-baseTokens, infoWithin.KiroClaudeCache.SimulatedCacheCreationInput)

	// 21 blocks ahead: index 0 is outside 20-block lookback -> MISS.
	infoBeyond := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, infoBeyond, makeWithExtra(21))
	assert.Zero(t, infoBeyond.KiroClaudeCache.SimulatedCacheReadInput)
	assert.Equal(t, infoBeyond.KiroClaudeCache.TotalSimulatedInput, infoBeyond.KiroClaudeCache.SimulatedCacheCreationInput)
}

func TestKiroClaudeCacheTopLevelAutoCacheControl(t *testing.T) {
	useKiroClaudeCacheRedis(t)
	ctx := context.Background()
	sysText := strings.Repeat("自", 1200)

	// Turn 1: top-level cache_control only (no block-level cache_control).
	turn1Req := &dto.ClaudeRequest{
		Model:        "claude-opus-5-5",
		CacheControl: json.RawMessage(`{"type":"ephemeral"}`),
		System:       sysText,
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: "question 1"},
		},
	}
	info1 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, info1, turn1Req)
	s1 := info1.KiroClaudeCache
	require.NotNil(t, s1)
	assert.Zero(t, s1.SimulatedCacheReadInput)
	assert.Equal(t, s1.TotalSimulatedInput, s1.SimulatedCacheCreationInput)
	require.True(t, EnrichKiroClaudeUsage(info1, &dto.ClaudeUsage{InputTokens: s1.TotalSimulatedInput, OutputTokens: 5}))
	CommitKiroClaudeCache(ctx, info1)

	// Turn 2: top-level cache_control again with appended history -> lookback hits Turn 1.
	turn2Req := &dto.ClaudeRequest{
		Model:        "claude-opus-5-5",
		CacheControl: json.RawMessage(`{"type":"ephemeral"}`),
		System:       sysText,
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: "question 1"},
			{Role: "assistant", Content: "answer 1"},
			{Role: "user", Content: "question 2"},
		},
	}
	info2 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, info2, turn2Req)
	s2 := info2.KiroClaudeCache
	require.NotNil(t, s2)
	assert.Equal(t, s1.TotalSimulatedInput, s2.SimulatedCacheReadInput)
	assert.Equal(t, s2.TotalSimulatedInput-s1.TotalSimulatedInput, s2.SimulatedCacheCreationInput)
}

func TestPrepareKiroClaudeCacheForOpenAIOptionB(t *testing.T) {
	server := useKiroClaudeCacheRedis(t)
	ctx := context.Background()
	sysText := strings.Repeat("规", 1200)

	// Respects switch: disabled when PureClaudeKiroCompat is false.
	offInfo := kiroClaudeCacheTestInfo()
	offInfo.ChannelMeta.ChannelSetting.PureClaudeKiroCompat = false
	PrepareKiroClaudeCacheForOpenAI(ctx, offInfo, &dto.ClaudeRequest{
		Model:    "claude-opus-5-5",
		System:   sysText,
		Messages: []dto.ClaudeMessage{{Role: "user", Content: "hello"}},
	})
	assert.Nil(t, offInfo.KiroClaudeCache)

	// Short prompt (< 1024 tokens): stays 1.0x uncached input with zero cache creation.
	shortInfo := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCacheForOpenAI(ctx, shortInfo, &dto.ClaudeRequest{
		Model:    "claude-opus-5-5",
		Messages: []dto.ClaudeMessage{{Role: "user", Content: "short hello"}},
	})
	require.NotNil(t, shortInfo.KiroClaudeCache)
	assert.Empty(t, shortInfo.KiroClaudeCache.Breakpoints)
	assert.Zero(t, shortInfo.KiroClaudeCache.SimulatedCacheReadInput)
	assert.Zero(t, shortInfo.KiroClaudeCache.SimulatedCacheCreationInput)
	assert.Equal(t, shortInfo.KiroClaudeCache.TotalSimulatedInput, shortInfo.KiroClaudeCache.SimulatedUncachedInput)

	// Turn 1 (cold): Option B bills cacheable prefix as 5m cache_creation (1.25x).
	turn1Req := &dto.ClaudeRequest{
		Model:  "claude-opus-5-5",
		System: sysText,
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: strings.Repeat("问", 300)},
		},
	}
	info1 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCacheForOpenAI(ctx, info1, turn1Req)
	s1 := info1.KiroClaudeCache
	require.NotNil(t, s1)
	assert.Zero(t, s1.SimulatedCacheReadInput)
	assert.Equal(t, s1.TotalSimulatedInput, s1.SimulatedCacheCreationInput)
	assert.Equal(t, s1.TotalSimulatedInput, s1.SimulatedEphemeral5mInput)
	assert.Zero(t, s1.SimulatedEphemeral1hInput)
	assert.Zero(t, s1.SimulatedUncachedInput)
	require.Len(t, s1.Breakpoints, 2, "should plan static system prefix + full prompt prefix")

	usage1 := &dto.ClaudeUsage{InputTokens: s1.TotalSimulatedInput, OutputTokens: 20}
	require.True(t, EnrichKiroClaudeUsage(info1, usage1))
	assert.Zero(t, usage1.InputTokens)
	assert.Zero(t, usage1.CacheReadInputTokens)
	assert.Equal(t, s1.TotalSimulatedInput, usage1.CacheCreationInputTokens)
	require.NotNil(t, usage1.CacheCreation)
	assert.Equal(t, s1.TotalSimulatedInput, usage1.CacheCreation.Ephemeral5mInputTokens)
	CommitKiroClaudeCache(ctx, info1)
	require.Len(t, server.Keys(), 2)

	// Turn 2 (same session): full Turn 1 hits cache_read, new delta is billed as 5m cache_creation.
	turn2Req := &dto.ClaudeRequest{
		Model:  "claude-opus-5-5",
		System: sysText,
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: strings.Repeat("问", 300)},
			{Role: "assistant", Content: "turn 1 answer"},
			{Role: "user", Content: "turn 2 question"},
		},
	}
	info2 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCacheForOpenAI(ctx, info2, turn2Req)
	s2 := info2.KiroClaudeCache
	require.NotNil(t, s2)
	assert.Equal(t, s1.TotalSimulatedInput, s2.SimulatedCacheReadInput)
	assert.Equal(t, s2.TotalSimulatedInput-s1.TotalSimulatedInput, s2.SimulatedCacheCreationInput)
	assert.Equal(t, s2.TotalSimulatedInput-s1.TotalSimulatedInput, s2.SimulatedEphemeral5mInput)
	assert.Zero(t, s2.SimulatedUncachedInput)

	usage2 := &dto.ClaudeUsage{InputTokens: s2.TotalSimulatedInput, OutputTokens: 15}
	require.True(t, EnrichKiroClaudeUsage(info2, usage2))
	assert.Equal(t, s1.TotalSimulatedInput, usage2.CacheReadInputTokens)
	assert.Equal(t, s2.TotalSimulatedInput-s1.TotalSimulatedInput, usage2.CacheCreationInputTokens)
	assert.Zero(t, usage2.InputTokens)
	CommitKiroClaudeCache(ctx, info2)

	// New session with same system prompt: static system prefix hits cache_read, new message is 5m cache_creation.
	newSessionReq := &dto.ClaudeRequest{
		Model:    "claude-opus-5-5",
		System:   sysText,
		Messages: []dto.ClaudeMessage{{Role: "user", Content: "completely different conversation"}},
	}
	info3 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCacheForOpenAI(ctx, info3, newSessionReq)
	s3 := info3.KiroClaudeCache
	require.NotNil(t, s3)
	assert.Equal(t, s1.Breakpoints[0].SegmentTokens, s3.SimulatedCacheReadInput)
	assert.Equal(t, s3.TotalSimulatedInput-s3.SimulatedCacheReadInput, s3.SimulatedCacheCreationInput)
	assert.Zero(t, s3.SimulatedUncachedInput)

	// Namespace isolation: Claude /v1/messages cache does not share OpenAI keys.
	claudeReq := &dto.ClaudeRequest{
		Model:        "claude-opus-5-5",
		CacheControl: json.RawMessage(`{"type":"ephemeral"}`),
		System:       sysText,
		Messages:     []dto.ClaudeMessage{{Role: "user", Content: strings.Repeat("问", 300)}},
	}
	claudeInfo := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, claudeInfo, claudeReq)
	assert.Zero(t, claudeInfo.KiroClaudeCache.SimulatedCacheReadInput)
}
