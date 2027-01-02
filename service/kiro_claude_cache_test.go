package service

import (
	"context"
	"encoding/base64"
	"encoding/binary"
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

func TestKiroClaudeCacheLookbackRespectsBlockLimit(t *testing.T) {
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

	// 30 blocks ahead (e.g. heavy parallel tool-use turn): within 256-block lookback -> HIT.
	infoParallelTools := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, infoParallelTools, makeWithExtra(30))
	assert.Equal(t, baseTokens, infoParallelTools.KiroClaudeCache.SimulatedCacheReadInput)

	// Exactly kiroClaudeCacheLookbackBlocks ahead -> HIT.
	infoWithin := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, infoWithin, makeWithExtra(kiroClaudeCacheLookbackBlocks))
	assert.Equal(t, baseTokens, infoWithin.KiroClaudeCache.SimulatedCacheReadInput)
	assert.Equal(t, infoWithin.KiroClaudeCache.TotalSimulatedInput-baseTokens, infoWithin.KiroClaudeCache.SimulatedCacheCreationInput)

	// kiroClaudeCacheLookbackBlocks + 1 ahead -> MISS.
	infoBeyond := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, infoBeyond, makeWithExtra(kiroClaudeCacheLookbackBlocks+1))
	assert.Zero(t, infoBeyond.KiroClaudeCache.SimulatedCacheReadInput)
	assert.Equal(t, infoBeyond.KiroClaudeCache.TotalSimulatedInput, infoBeyond.KiroClaudeCache.SimulatedCacheCreationInput)
}

func TestKiroClaudeMinCacheableTokensTiers(t *testing.T) {
	cases := []struct {
		model string
		want  int
	}{
		{"claude-opus-5-5", 512},
		{"claude-sonnet-5-5", 512},
		{"claude-haiku-5-5", 512},
		{"claude-opus-5", 512},
		{"claude-fable-5", 512},
		{"claude-mythos-5", 512},
		{"claude-opus-6-0", 512},
		{"claude-sonnet-5", 1024},
		{"claude-opus-4-8", 1024},
		{"claude-sonnet-4-6", 1024},
		{"claude-opus-4-7", 2048},
		{"claude-mythos-preview", 2048},
		{"claude-3-5-haiku-20241022", 2048},
		{"claude-opus-4-6", 4096},
		{"claude-opus-4-5", 4096},
		{"claude-haiku-4-5-20251001", 4096},
		{"unknown-model", 1024},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, kiroClaudeMinCacheableTokens(tc.model), "model=%s", tc.model)
	}

	// Verify PrepareKiroClaudeCache honors per-model threshold: ~700-token prefix
	// caches on claude-opus-5-5 (512 tier) but NOT on claude-opus-4-6 (4096 tier).
	useKiroClaudeCacheRedis(t)
	ctx := context.Background()
	mediumText := strings.Repeat("hello world ", 350) // ~700 tokens

	info55 := kiroClaudeCacheTestInfo()
	req55 := kiroClaudeCacheTestRequest(mediumText, "")
	req55.Model = "claude-opus-5-5"
	PrepareKiroClaudeCache(ctx, info55, req55)
	require.NotNil(t, info55.KiroClaudeCache)
	assert.Greater(t, info55.KiroClaudeCache.SimulatedCacheCreationInput, 0, "opus-5-5 should cache >= 512 tokens")

	info46 := kiroClaudeCacheTestInfo()
	info46.ChannelMeta.UpstreamModelName = "claude-opus-4-6"
	req46 := kiroClaudeCacheTestRequest(mediumText, "")
	req46.Model = "claude-opus-4-6"
	PrepareKiroClaudeCache(ctx, info46, req46)
	require.NotNil(t, info46.KiroClaudeCache)
	assert.Zero(t, info46.KiroClaudeCache.SimulatedCacheCreationInput, "opus-4-6 must not cache < 4096 tokens")
}

func TestEnrichKiroClaudeUsageDeductsIdentityOverrideTokens(t *testing.T) {
	info := kiroClaudeCacheTestInfo()
	info.KiroClaudeCache = &relaycommon.KiroClaudeCacheState{
		TotalSimulatedInput:     1000,
		SimulatedUncachedInput:  100,
		SimulatedCacheReadInput: 900,
		IdentityOverrideTokens:  55,
	}
	usage := &dto.ClaudeUsage{InputTokens: 1055, OutputTokens: 10}
	require.True(t, EnrichKiroClaudeUsage(info, usage))
	assert.Equal(t, 100, usage.InputTokens)
	assert.Equal(t, 900, usage.CacheReadInputTokens)
	assert.Equal(t, 0, usage.CacheCreationInputTokens)

	// Tiny prompt must clamp safely to >= 1 rather than going negative or zero.
	tinyInfo := kiroClaudeCacheTestInfo()
	tinyInfo.KiroClaudeCache = &relaycommon.KiroClaudeCacheState{
		TotalSimulatedInput:    10,
		SimulatedUncachedInput: 10,
		IdentityOverrideTokens: 55,
	}
	tinyUsage := &dto.ClaudeUsage{InputTokens: 20, OutputTokens: 5}
	require.True(t, EnrichKiroClaudeUsage(tinyInfo, tinyUsage))
	assert.Equal(t, 1, tinyUsage.InputTokens)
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

func TestKiroClaudeCacheIgnoresSystemBillingHeaderChanges(t *testing.T) {
	useKiroClaudeCacheRedis(t)
	ctx := context.Background()
	toolDesc := strings.Repeat("工", 1200)
	sysText := strings.Repeat("系", 1200)
	historyText := strings.Repeat("历", 1500)

	makeTools := func() []any {
		return []any{map[string]any{
			"name":          "bash",
			"description":   toolDesc,
			"input_schema":  map[string]any{"type": "object"},
			"cache_control": map[string]any{"type": "ephemeral"},
		}}
	}

	// Turn 1: system[0] carries Claude Code's per-request x-anthropic-billing-header with cch=.
	turn1Req := &dto.ClaudeRequest{
		Model: "claude-sonnet-5-5",
		Tools: makeTools(),
		System: []any{
			map[string]any{
				"type": "text",
				"text": "x-anthropic-billing-header: cc_version=2.1.162.884; cc_entrypoint=cli; cch=d8726;",
			},
			map[string]any{
				"type":          "text",
				"text":          sysText,
				"cache_control": map[string]any{"type": "ephemeral"},
			},
		},
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: []any{map[string]any{
				"type":          "text",
				"text":          historyText,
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

	// Turn 2: cch changes (every-turn behavior of Claude Code) and conversation grows.
	turn2Req := &dto.ClaudeRequest{
		Model: "claude-sonnet-5-5",
		Tools: makeTools(),
		System: []any{
			map[string]any{
				"type": "text",
				"text": "x-anthropic-billing-header: cc_version=2.1.162.884; cc_entrypoint=cli; cch=9f3a1;",
			},
			map[string]any{
				"type":          "text",
				"text":          sysText,
				"cache_control": map[string]any{"type": "ephemeral"},
			},
		},
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: []any{map[string]any{"type": "text", "text": historyText}}},
			{Role: "assistant", Content: []any{map[string]any{"type": "text", "text": "reply 1"}}},
			{Role: "user", Content: []any{map[string]any{
				"type":          "text",
				"text":          "follow-up 2",
				"cache_control": map[string]any{"type": "ephemeral"},
			}}},
		},
	}
	info2 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, info2, turn2Req)
	s2 := info2.KiroClaudeCache
	require.NotNil(t, s2)
	assert.Equal(t, s1.TotalSimulatedInput, s2.SimulatedCacheReadInput, "tools + system + turn-1 messages must all hit despite cch change")
	assert.Equal(t, s2.TotalSimulatedInput-s1.TotalSimulatedInput, s2.SimulatedCacheCreationInput)
	assert.Zero(t, s2.SimulatedUncachedInput)
	require.True(t, EnrichKiroClaudeUsage(info2, &dto.ClaudeUsage{InputTokens: s2.TotalSimulatedInput, OutputTokens: 10}))
	CommitKiroClaudeCache(ctx, info2)

	// Turn 3: billing header embedded as first line of string system (with CRLF) and without cch.
	strTurn1 := &dto.ClaudeRequest{
		Model:        "claude-sonnet-5-5",
		CacheControl: json.RawMessage(`{"type":"ephemeral"}`),
		System:       "x-anthropic-billing-header: cc_version=2.1.81.df2; cch=11111;\r\n" + sysText,
		Messages:     []dto.ClaudeMessage{{Role: "user", Content: "ping 1"}},
	}
	strInfo1 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, strInfo1, strTurn1)
	require.True(t, EnrichKiroClaudeUsage(strInfo1, &dto.ClaudeUsage{InputTokens: strInfo1.KiroClaudeCache.TotalSimulatedInput, OutputTokens: 1}))
	CommitKiroClaudeCache(ctx, strInfo1)

	strTurn2 := &dto.ClaudeRequest{
		Model:        "claude-sonnet-5-5",
		CacheControl: json.RawMessage(`{"type":"ephemeral"}`),
		System:       "X-Anthropic-Billing-Header: cc_version=2.1.99.abc; cch=22222;\n" + sysText,
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: "ping 1"},
			{Role: "assistant", Content: "pong 1"},
			{Role: "user", Content: "ping 2"},
		},
	}
	strInfo2 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, strInfo2, strTurn2)
	assert.Equal(t, strInfo1.KiroClaudeCache.TotalSimulatedInput, strInfo2.KiroClaudeCache.SimulatedCacheReadInput)

	// Non-billing lines (missing colon or different header name) must stay untouched.
	assert.Equal(t, "x-anthropic-billing-header keep", stripKiroCacheSystemBillingHeader("x-anthropic-billing-header keep"))
	assert.Equal(t, "x-anthropic-billing-header-extra: keep", stripKiroCacheSystemBillingHeader("x-anthropic-billing-header-extra: keep"))
}

func TestKiroClaudeCacheIgnoresThinkingBlocksAcrossTurns(t *testing.T) {
	useKiroClaudeCacheRedis(t)
	ctx := context.Background()
	sysText := strings.Repeat("思", 1200)

	// Turn 1: assistant includes thinking (with signature) + redacted_thinking + tool_use.
	turn1Req := &dto.ClaudeRequest{
		Model: "claude-opus-5-5",
		System: []any{map[string]any{
			"type":          "text",
			"text":          sysText,
			"cache_control": map[string]any{"type": "ephemeral"},
		}},
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: []any{map[string]any{"type": "text", "text": "inspect repo"}}},
			{Role: "assistant", Content: []any{
				map[string]any{"type": "thinking", "thinking": "deep thought 1", "signature": "sig-aaa-111"},
				map[string]any{"type": "redacted_thinking", "data": "opaque-111"},
				map[string]any{"type": "tool_use", "id": "toolu_1", "name": "ls", "input": map[string]any{}},
			}},
			{Role: "user", Content: []any{map[string]any{
				"type":          "tool_result",
				"tool_use_id":   "toolu_1",
				"content":       "main.go",
				"cache_control": map[string]any{"type": "ephemeral"},
			}}},
		},
	}
	info1 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, info1, turn1Req)
	s1 := info1.KiroClaudeCache
	require.NotNil(t, s1)
	require.True(t, EnrichKiroClaudeUsage(info1, &dto.ClaudeUsage{InputTokens: s1.TotalSimulatedInput, OutputTokens: 10}))
	CommitKiroClaudeCache(ctx, info1)

	// Turn 2: signature changes on prior thinking block -> still hits full Turn 1 prefix.
	turn2Req := &dto.ClaudeRequest{
		Model:  "claude-opus-5-5",
		System: turn1Req.System,
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: []any{map[string]any{"type": "text", "text": "inspect repo"}}},
			{Role: "assistant", Content: []any{
				map[string]any{"type": "thinking", "thinking": "deep thought 1", "signature": "sig-replaced-222"},
				map[string]any{"type": "redacted_thinking", "data": "opaque-222"},
				map[string]any{"type": "tool_use", "id": "toolu_1", "name": "ls", "input": map[string]any{}},
			}},
			{Role: "user", Content: []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "main.go"}}},
			{Role: "assistant", Content: []any{
				map[string]any{"type": "thinking", "thinking": "deep thought 2", "signature": "sig-bbb"},
				map[string]any{"type": "text", "text": "found main.go"},
			}},
			{Role: "user", Content: []any{map[string]any{
				"type":          "text",
				"text":          "now run tests",
				"cache_control": map[string]any{"type": "ephemeral"},
			}}},
		},
	}
	info2 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, info2, turn2Req)
	s2 := info2.KiroClaudeCache
	require.NotNil(t, s2)
	assert.Equal(t, s1.TotalSimulatedInput, s2.SimulatedCacheReadInput)
	assert.Equal(t, s2.TotalSimulatedInput-s1.TotalSimulatedInput, s2.SimulatedCacheCreationInput)
	require.True(t, EnrichKiroClaudeUsage(info2, &dto.ClaudeUsage{InputTokens: s2.TotalSimulatedInput, OutputTokens: 10}))
	CommitKiroClaudeCache(ctx, info2)

	// Turn 3: client strips all prior-turn thinking blocks on new user turn -> still hits Turn 2 prefix.
	turn3Req := &dto.ClaudeRequest{
		Model:  "claude-opus-5-5",
		System: turn1Req.System,
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: []any{map[string]any{"type": "text", "text": "inspect repo"}}},
			{Role: "assistant", Content: []any{
				map[string]any{"type": "tool_use", "id": "toolu_1", "name": "ls", "input": map[string]any{}},
			}},
			{Role: "user", Content: []any{map[string]any{"type": "tool_result", "tool_use_id": "toolu_1", "content": "main.go"}}},
			{Role: "assistant", Content: []any{
				map[string]any{"type": "text", "text": "found main.go"},
			}},
			{Role: "user", Content: []any{map[string]any{"type": "text", "text": "now run tests"}}},
			{Role: "assistant", Content: []any{map[string]any{"type": "text", "text": "all passed"}}},
			{Role: "user", Content: []any{map[string]any{
				"type":          "text",
				"text":          "great, summarize",
				"cache_control": map[string]any{"type": "ephemeral"},
			}}},
		},
	}
	info3 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, info3, turn3Req)
	s3 := info3.KiroClaudeCache
	require.NotNil(t, s3)
	assert.Equal(t, s2.TotalSimulatedInput, s3.SimulatedCacheReadInput)
	assert.Equal(t, s3.TotalSimulatedInput-s2.TotalSimulatedInput, s3.SimulatedCacheCreationInput)
}

func TestKiroCacheBlockWeightTokensHandlesNestedToolResultImagesAndDocuments(t *testing.T) {
	hugeBase64 := strings.Repeat("A", 200000)

	toolResultWithImage := map[string]any{
		"type":        "tool_result",
		"tool_use_id": "toolu_img_1",
		"content": []any{
			map[string]any{"type": "text", "text": "screenshot captured"},
			map[string]any{
				"type": "image",
				"source": map[string]any{
					"type":       "base64",
					"media_type": "image/png",
					"data":       hugeBase64,
				},
			},
		},
	}
	rawImg, err := common.Marshal(toolResultWithImage)
	require.NoError(t, err)
	imgWeight := kiroCacheBlockWeightTokens(toolResultWithImage, rawImg, "claude-sonnet-5-5")
	assert.GreaterOrEqual(t, imgWeight, 1600)
	assert.Less(t, imgWeight, 1700, "nested base64 image in tool_result must not inflate weight")

	toolResultWithDoc := map[string]any{
		"type":        "tool_result",
		"tool_use_id": "toolu_doc_1",
		"content": []any{
			map[string]any{
				"type": "document",
				"source": map[string]any{
					"type":       "base64",
					"media_type": "application/pdf",
					"data":       hugeBase64,
				},
			},
		},
	}
	rawDoc, err := common.Marshal(toolResultWithDoc)
	require.NoError(t, err)
	docWeight := kiroCacheBlockWeightTokens(toolResultWithDoc, rawDoc, "claude-sonnet-5-5")
	// 200,000 base64 chars -> 150,000 decoded bytes -> 150,000 / 51,200 (50 KiB) = 2 pages -> 3200 + 16 overhead
	assert.Equal(t, 16+2*kiroMediaPDFPageTokens, docWeight)

	// Real PNG header (100x100 -> ceil(10000/750) = 14 tokens) & large PNG (3000x2000 -> scaled <= 1.2MP -> 1600 tokens)
	makePNG := func(w, h uint32) string {
		hdr := make([]byte, 24)
		copy(hdr[0:8], []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'})
		copy(hdr[12:16], []byte("IHDR"))
		binary.BigEndian.PutUint32(hdr[16:20], w)
		binary.BigEndian.PutUint32(hdr[20:24], h)
		return base64.StdEncoding.EncodeToString(hdr)
	}
	smallPNG := map[string]any{
		"type": "image",
		"source": map[string]any{
			"type":       "base64",
			"media_type": "image/png",
			"data":       makePNG(100, 100),
		},
	}
	assert.Equal(t, 14, kiroCacheBlockWeightTokens(smallPNG, nil, "claude-sonnet-5-5"))

	largePNG := map[string]any{
		"type": "image",
		"source": map[string]any{
			"type":       "base64",
			"media_type": "image/png",
			"data":       makePNG(3000, 2000),
		},
	}
	assert.Equal(t, 1600, kiroCacheBlockWeightTokens(largePNG, nil, "claude-sonnet-5-5"))

	// Real 5-page PDF header (/Type /Pages /Count 5 -> 5 * 1600 = 8000 tokens)
	pdf5p := []byte("%PDF-1.7\n1 0 obj\n<< /Type /Pages /Kids [2 0 R] /Count 5 >>\nendobj\n%%EOF")
	pdfDoc := map[string]any{
		"type": "document",
		"source": map[string]any{
			"type":       "base64",
			"media_type": "application/pdf",
			"data":       base64.StdEncoding.EncodeToString(pdf5p),
		},
	}
	assert.Equal(t, 5*kiroMediaPDFPageTokens, kiroCacheBlockWeightTokens(pdfDoc, nil, "claude-sonnet-5-5"))

	// Base64 text/plain document counts decoded text, not base64
	textDoc := map[string]any{
		"type":  "document",
		"title": "readme",
		"source": map[string]any{
			"type":       "base64",
			"media_type": "text/plain",
			"data":       base64.StdEncoding.EncodeToString([]byte("hello world")),
		},
	}
	assert.Equal(t, CountTextToken("readme", "claude-sonnet-5-5")+CountTextToken("hello world", "claude-sonnet-5-5"), kiroCacheBlockWeightTokens(textDoc, nil, "claude-sonnet-5-5"))

	// End-to-end scaling check: a screenshot in Turn 2 must not crush the Turn-1 cache_read share.
	useKiroClaudeCacheRedis(t)
	ctx := context.Background()
	prefixText := strings.Repeat("前", 5000)

	turn1Req := &dto.ClaudeRequest{
		Model: "claude-sonnet-5-5",
		System: []any{map[string]any{
			"type":          "text",
			"text":          prefixText,
			"cache_control": map[string]any{"type": "ephemeral"},
		}},
		Messages: []dto.ClaudeMessage{{Role: "user", Content: "take screenshot"}},
	}
	info1 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, info1, turn1Req)
	require.True(t, EnrichKiroClaudeUsage(info1, &dto.ClaudeUsage{InputTokens: 10000, OutputTokens: 10}))
	CommitKiroClaudeCache(ctx, info1)

	turn2Req := &dto.ClaudeRequest{
		Model:  "claude-sonnet-5-5",
		System: turn1Req.System,
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: "take screenshot"},
			{Role: "assistant", Content: []any{map[string]any{"type": "tool_use", "id": "toolu_img_1", "name": "screenshot", "input": map[string]any{}}}},
			{Role: "user", Content: []any{map[string]any{
				"type":          "tool_result",
				"tool_use_id":   "toolu_img_1",
				"cache_control": map[string]any{"type": "ephemeral"},
				"content": []any{
					map[string]any{"type": "text", "text": "ok"},
					map[string]any{
						"type": "image",
						"source": map[string]any{
							"type":       "base64",
							"media_type": "image/png",
							"data":       hugeBase64,
						},
					},
				},
			}}},
		},
	}
	info2 := kiroClaudeCacheTestInfo()
	PrepareKiroClaudeCache(ctx, info2, turn2Req)
	usage2 := &dto.ClaudeUsage{InputTokens: 11700, OutputTokens: 10}
	require.True(t, EnrichKiroClaudeUsage(info2, usage2))
	// Prefix (~10000) out of ~11700 should stay > 8000 cache_read (previously crushed to < 1500 by base64 inflation).
	assert.Greater(t, usage2.CacheReadInputTokens, 8000)
	assert.Less(t, usage2.CacheCreationInputTokens, 3500)
}

func TestCommitKiroClaudeCacheSucceedsWhenCallerContextCanceled(t *testing.T) {
	server := useKiroClaudeCacheRedis(t)
	sysPrompt := strings.Repeat("系统提示词内容", 400)
	turn1History := strings.Repeat("历史对话消息内容", 300)

	// Turn 1 via OpenAI /v1/chat/completions auto-breakpoint mode.
	turn1Req := &dto.ClaudeRequest{
		Model:  "claude-sonnet-5-5",
		System: []any{map[string]any{"type": "text", "text": sysPrompt}},
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: turn1History},
		},
	}
	info1 := kiroClaudeCacheTestInfo()
	info1.ChannelMeta.UpstreamModelName = "claude-sonnet-5-5"
	PrepareKiroClaudeCacheForOpenAI(context.Background(), info1, turn1Req)
	require.NotNil(t, info1.KiroClaudeCache)
	require.Len(t, info1.KiroClaudeCache.Breakpoints, 2)
	require.True(t, EnrichKiroClaudeUsage(info1, &dto.ClaudeUsage{
		InputTokens: info1.KiroClaudeCache.TotalSimulatedInput,
		OutputTokens: 50,
	}))

	// Simulate streaming client closing the HTTP connection immediately upon
	// receiving data: [DONE], canceling c.Request.Context() before commit runs.
	canceledCtx, cancel := context.WithCancel(context.Background())
	cancel()
	CommitKiroClaudeCache(canceledCtx, info1)

	require.True(t, info1.KiroClaudeCache.Committed)
	require.Len(t, server.Keys(), 2, "both static prefix and message-tail breakpoints must still be committed to Redis")

	// Turn 2 appends assistant + new user message: must hit full Turn 1 prefix
	// (system + Turn 1 history), NOT fall back to system-only.
	turn2Req := &dto.ClaudeRequest{
		Model:  "claude-sonnet-5-5",
		System: turn1Req.System,
		Messages: []dto.ClaudeMessage{
			{Role: "user", Content: turn1History},
			{Role: "assistant", Content: "understood"},
			{Role: "user", Content: "next step"},
		},
	}
	info2 := kiroClaudeCacheTestInfo()
	info2.ChannelMeta.UpstreamModelName = "claude-sonnet-5-5"
	PrepareKiroClaudeCacheForOpenAI(context.Background(), info2, turn2Req)
	require.NotNil(t, info2.KiroClaudeCache)
	assert.Equal(t, info1.KiroClaudeCache.TotalSimulatedInput, info2.KiroClaudeCache.SimulatedCacheReadInput,
		"Turn 2 must reuse the committed Turn 1 message-tail breakpoint")
	assert.Less(t, info2.KiroClaudeCache.SimulatedCacheCreationInput, 100)
}
