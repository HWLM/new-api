package claude

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/alicebob/miniredis/v2"
	"github.com/gin-gonic/gin"
	"github.com/go-redis/redis/v8"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func kiroCacheTestRelayInfo() *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{
		OriginModelName: "claude-opus-5-5",
		RelayFormat:     types.RelayFormatClaude,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelId:         73,
			UpstreamModelName: "claude-opus-5-5",
			ChannelSetting: dto.ChannelSettings{
				PureClaude:           true,
				PureClaudeKiroCompat: true,
			},
		},
		KiroClaudeCache: &relaycommon.KiroClaudeCacheState{
			TotalSimulatedInput:         1000,
			SimulatedUncachedInput:      100,
			SimulatedCacheCreationInput: 900,
			SimulatedEphemeral5mInput:   900,
		},
	}
}

func TestPatchKiroClaudeUsageJSONPreservesUnknownFields(t *testing.T) {
	data := `{"type":"message","id":"msg_1","usage":{"input_tokens":10,"output_tokens":20,"output_tokens_details":{"thinking_tokens":18}},"extra":"keep"}`
	usage := &dto.ClaudeUsage{
		InputTokens:              4,
		CacheCreationInputTokens: 5,
		CacheReadInputTokens:     3,
		CacheCreation: &dto.ClaudeCacheCreationUsage{
			Ephemeral5mInputTokens: 2,
			Ephemeral1hInputTokens: 3,
		},
		OutputTokens:        20,
		OutputTokensDetails: &dto.ClaudeOutputTokensDetails{ThinkingTokens: 6},
		ServiceTier:         "standard",
		InferenceGeo:        "global",
		Speed:               "standard",
	}

	patched := patchKiroClaudeUsageJSON(data, usage, "usage", kiroClaudeUsagePatchOptions{
		IncludeCache:   true,
		IncludeService: true,
	})

	assert.Equal(t, "keep", gjson.Get(patched, "extra").String())
	assert.EqualValues(t, 4, gjson.Get(patched, "usage.input_tokens").Int())
	assert.EqualValues(t, 5, gjson.Get(patched, "usage.cache_creation_input_tokens").Int())
	assert.EqualValues(t, 3, gjson.Get(patched, "usage.cache_read_input_tokens").Int())
	assert.EqualValues(t, 2, gjson.Get(patched, "usage.cache_creation.ephemeral_5m_input_tokens").Int())
	assert.EqualValues(t, 3, gjson.Get(patched, "usage.cache_creation.ephemeral_1h_input_tokens").Int())
	assert.EqualValues(t, 18, gjson.Get(patched, "usage.output_tokens_details.thinking_tokens").Int(), "upstream thinking_tokens must be preserved untouched")
	assert.Equal(t, "standard", gjson.Get(patched, "usage.service_tier").String())
	assert.Equal(t, "global", gjson.Get(patched, "usage.inference_geo").String())
	assert.Equal(t, "standard", gjson.Get(patched, "usage.speed").String())
	assert.EqualValues(t, 20, gjson.Get(patched, "usage.output_tokens").Int())
}

func TestHandleStreamResponseDataInjectsKiroCacheUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	info := kiroCacheTestRelayInfo()
	claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}

	events := []string{
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","usage":{"input_tokens":1100,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step by step reasoning"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"answer"}}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":50,"output_tokens_details":{"thinking_tokens":18}}}`,
	}
	for _, event := range events {
		require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, event))
	}

	byType := make(map[string]string)
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		eventType := gjson.Get(data, "type").String()
		byType[eventType] = data
	}

	start, ok := byType["message_start"]
	require.True(t, ok)
	assert.EqualValues(t, 110, gjson.Get(start, "message.usage.input_tokens").Int())
	assert.EqualValues(t, 990, gjson.Get(start, "message.usage.cache_creation_input_tokens").Int())
	assert.EqualValues(t, 0, gjson.Get(start, "message.usage.cache_read_input_tokens").Int())
	assert.EqualValues(t, 990, gjson.Get(start, "message.usage.cache_creation.ephemeral_5m_input_tokens").Int())
	assert.EqualValues(t, 0, gjson.Get(start, "message.usage.cache_creation.ephemeral_1h_input_tokens").Int())
	assert.Equal(t, "standard", gjson.Get(start, "message.usage.service_tier").String())
	assert.Equal(t, "global", gjson.Get(start, "message.usage.inference_geo").String())
	assert.Equal(t, "standard", gjson.Get(start, "message.usage.speed").String())

	delta, ok := byType["message_delta"]
	require.True(t, ok)
	assert.EqualValues(t, 50, gjson.Get(delta, "usage.output_tokens").Int())
	assert.EqualValues(t, 110, gjson.Get(delta, "usage.input_tokens").Int())
	assert.EqualValues(t, 990, gjson.Get(delta, "usage.cache_creation_input_tokens").Int())
	assert.EqualValues(t, 18, gjson.Get(delta, "usage.output_tokens_details.thinking_tokens").Int())

	assert.Equal(t, 110, claudeInfo.Usage.PromptTokens)
	assert.Equal(t, 50, claudeInfo.Usage.CompletionTokens)
	assert.Equal(t, 0, claudeInfo.Usage.PromptTokensDetails.CachedTokens)
	assert.Equal(t, 990, claudeInfo.Usage.PromptTokensDetails.CachedCreationTokens)
	assert.Equal(t, 990, claudeInfo.Usage.ClaudeCacheCreation5mTokens)
	assert.NotNil(t, claudeInfo.Usage.BillingUsage)
}

func TestHandleStreamResponseDataDoesNotFabricateThinkingTokens(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	info := kiroCacheTestRelayInfo()
	claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}

	events := []string{
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","usage":{"input_tokens":1100,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"step by step reasoning"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":50}}`,
	}
	for _, event := range events {
		require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, event))
	}

	var delta string
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		if gjson.Get(data, "type").String() == "message_delta" {
			delta = data
		}
	}
	require.NotEmpty(t, delta)
	assert.False(t, gjson.Get(delta, "usage.output_tokens_details").Exists(), "new-api must not fabricate thinking_tokens when upstream omits it")
}

func TestHandleClaudeResponseDataInjectsKiroCacheUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	info := kiroCacheTestRelayInfo()
	claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}
	body := `{"type":"message","id":"msg_1","model":"claude-opus-5-5","content":[{"type":"thinking","thinking":"some thinking","signature":"sig"},{"type":"text","text":"hello"}],"usage":{"input_tokens":1100,"output_tokens":50,"output_tokens_details":{"thinking_tokens":18}},"extra":"keep"}`

	err := HandleClaudeResponseData(c, info, claudeInfo, nil, []byte(body))

	require.Nil(t, err)
	responseText := w.Body.String()
	assert.Equal(t, "keep", gjson.Get(responseText, "extra").String())
	assert.EqualValues(t, 110, gjson.Get(responseText, "usage.input_tokens").Int())
	assert.EqualValues(t, 990, gjson.Get(responseText, "usage.cache_creation_input_tokens").Int())
	assert.EqualValues(t, 0, gjson.Get(responseText, "usage.cache_read_input_tokens").Int())
	assert.EqualValues(t, 990, gjson.Get(responseText, "usage.cache_creation.ephemeral_5m_input_tokens").Int())
	assert.EqualValues(t, 50, gjson.Get(responseText, "usage.output_tokens").Int())
	assert.EqualValues(t, 18, gjson.Get(responseText, "usage.output_tokens_details.thinking_tokens").Int())
	assert.Equal(t, "standard", gjson.Get(responseText, "usage.service_tier").String())
	assert.Equal(t, "global", gjson.Get(responseText, "usage.inference_geo").String())
	assert.Equal(t, "standard", gjson.Get(responseText, "usage.speed").String())
	assert.NotContains(t, responseText, "claude_cache_creation_5_m_tokens")
	assert.NotContains(t, responseText, "claude_cache_creation_1_h_tokens")

	assert.Equal(t, 110, claudeInfo.Usage.PromptTokens)
	assert.Equal(t, 50, claudeInfo.Usage.CompletionTokens)
	assert.Equal(t, 0, claudeInfo.Usage.PromptTokensDetails.CachedTokens)
	assert.Equal(t, 990, claudeInfo.Usage.PromptTokensDetails.CachedCreationTokens)
	assert.Equal(t, 990, claudeInfo.Usage.ClaudeCacheCreation5mTokens)
	require.NotNil(t, claudeInfo.Usage.BillingUsage)
	require.NotNil(t, claudeInfo.Usage.BillingUsage.ClaudeUsage)
	assert.Equal(t, 110, claudeInfo.Usage.BillingUsage.ClaudeUsage.InputTokens)
	assert.Equal(t, 990, claudeInfo.Usage.BillingUsage.ClaudeUsage.CacheCreationInputTokens)
}

func TestApplyKiroClaudeCacheToStreamReduction(t *testing.T) {
	info := kiroCacheTestRelayInfo()
	reduced := &pureClaudeStreamReduction{
		model:               "claude-opus-5-5",
		inputTokens:         1100,
		outputTokens:        50,
		outputTokensDetails: &dto.ClaudeOutputTokensDetails{ThinkingTokens: 18},
	}

	applyKiroClaudeCacheToStreamReduction(info, reduced)

	require.NotNil(t, reduced.enrichedUsage)
	assert.Equal(t, 110, reduced.inputTokens)
	assert.Equal(t, 990, reduced.cacheCreation)
	assert.Equal(t, 990, reduced.cacheCreation5m)
	assert.Equal(t, 0, reduced.cacheCreation1h)
	assert.Equal(t, 0, reduced.cacheRead)
	assert.Equal(t, "standard", reduced.enrichedUsage.ServiceTier)
	assert.Equal(t, "global", reduced.enrichedUsage.InferenceGeo)
	assert.Equal(t, "standard", reduced.enrichedUsage.Speed)
	require.NotNil(t, reduced.enrichedUsage.OutputTokensDetails)
	assert.Equal(t, 18, reduced.enrichedUsage.OutputTokensDetails.ThinkingTokens)

	// Without upstream output_tokens_details, it remains nil.
	noThinkingInfo := kiroCacheTestRelayInfo()
	noThinking := &pureClaudeStreamReduction{
		model:        "claude-opus-5-5",
		inputTokens:  1100,
		outputTokens: 50,
	}
	applyKiroClaudeCacheToStreamReduction(noThinkingInfo, noThinking)
	require.NotNil(t, noThinking.enrichedUsage)
	assert.Nil(t, noThinking.enrichedUsage.OutputTokensDetails)
}

func TestPureClaudeStripsPrivateCacheCreationFieldsOnlyWhenEnabled(t *testing.T) {
	// 1. pure_claude ON: stripped on JSON schema stream replay even if populated in memory.
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	info := kiroCacheTestRelayInfo()
	reduced := &pureClaudeStreamReduction{
		id:           "msg_01Test",
		model:        "claude-opus-5-5",
		inputTokens:  1100,
		outputTokens: 50,
	}
	applyKiroClaudeCacheToStreamReduction(info, reduced)
	reduced.enrichedUsage.ClaudeCacheCreation5mTokens = 990
	reduced.enrichedUsage.ClaudeCacheCreation1hTokens = 123

	err := replayCanonicalClaudeStream(c, info, reduced, `{"ok":true}`)
	require.Nil(t, err)
	body := w.Body.String()
	assert.NotContains(t, body, "claude_cache_creation_5_m_tokens")
	assert.NotContains(t, body, "claude_cache_creation_1_h_tokens")
	assert.Contains(t, body, `"ephemeral_5m_input_tokens":990`)

	// 2. pure_claude ON vs OFF direct helper check on both message_delta and message_start shapes.
	deltaRaw := `{"type":"message_delta","usage":{"input_tokens":10,"output_tokens":5,"claude_cache_creation_5_m_tokens":0,"claude_cache_creation_1_h_tokens":0}}`
	startRaw := `{"type":"message_start","message":{"id":"msg_1","usage":{"input_tokens":10,"claude_cache_creation_5_m_tokens":0,"claude_cache_creation_1_h_tokens":0}}}`

	infoOff := kiroCacheTestRelayInfo()
	infoOff.ChannelSetting.PureClaude = false
	assert.Equal(t, deltaRaw, stripPureClaudePrivateUsageFields(infoOff, deltaRaw))
	assert.Equal(t, startRaw, stripPureClaudePrivateUsageFields(infoOff, startRaw))

	strippedDelta := stripPureClaudePrivateUsageFields(info, deltaRaw)
	assert.NotContains(t, strippedDelta, "claude_cache_creation_5_m_tokens")
	assert.NotContains(t, strippedDelta, "claude_cache_creation_1_h_tokens")
	assert.EqualValues(t, 5, gjson.Get(strippedDelta, "usage.output_tokens").Int())

	strippedStart := stripPureClaudePrivateUsageFields(info, startRaw)
	assert.NotContains(t, strippedStart, "claude_cache_creation_5_m_tokens")
	assert.NotContains(t, strippedStart, "claude_cache_creation_1_h_tokens")
	assert.EqualValues(t, 10, gjson.Get(strippedStart, "message.usage.input_tokens").Int())
}

func TestHandleStreamResponseDataOpenAIFormatEnrichesKiroCacheUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	info := kiroCacheTestRelayInfo()
	info.RelayFormat = types.RelayFormatOpenAI
	info.ShouldIncludeUsage = true
	info.SetEstimatePromptTokens(999)
	info.KiroClaudeCache = &relaycommon.KiroClaudeCacheState{
		TotalSimulatedInput:         1000,
		SimulatedUncachedInput:      0,
		SimulatedCacheReadInput:     800,
		SimulatedCacheCreationInput: 200,
		SimulatedEphemeral5mInput:   200,
	}
	claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}

	events := []string{
		`{"type":"message_start","message":{"id":"msg_oai_1","type":"message","role":"assistant","model":"claude-opus-5-5","usage":{"input_tokens":1000,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":40}}`,
	}
	for _, event := range events {
		require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, event))
	}
	HandleStreamFinalResponse(c, info, claudeInfo)

	assert.Equal(t, "anthropic", claudeInfo.Usage.UsageSemantic)
	assert.Equal(t, 0, claudeInfo.Usage.PromptTokens, "PromptTokens=0 with cache tokens must not be overwritten by fallback estimate")
	assert.Equal(t, 800, claudeInfo.Usage.PromptTokensDetails.CachedTokens)
	assert.Equal(t, 200, claudeInfo.Usage.PromptTokensDetails.CachedCreationTokens)
	assert.Equal(t, 200, claudeInfo.Usage.ClaudeCacheCreation5mTokens)
	assert.Equal(t, 40, claudeInfo.Usage.CompletionTokens)

	var finalUsageLine string
	for _, line := range strings.Split(w.Body.String(), "\n") {
		if strings.HasPrefix(line, "data: ") && strings.Contains(line, `"usage"`) {
			finalUsageLine = strings.TrimPrefix(line, "data: ")
		}
	}
	require.NotEmpty(t, finalUsageLine)
	assert.EqualValues(t, 1000, gjson.Get(finalUsageLine, "usage.prompt_tokens").Int())
	assert.EqualValues(t, 800, gjson.Get(finalUsageLine, "usage.prompt_tokens_details.cached_tokens").Int())
	assert.EqualValues(t, 40, gjson.Get(finalUsageLine, "usage.completion_tokens").Int())
	assert.EqualValues(t, 1040, gjson.Get(finalUsageLine, "usage.total_tokens").Int())
}

func TestHandleClaudeResponseDataOpenAIFormatEnrichesKiroCacheUsage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	info := kiroCacheTestRelayInfo()
	info.RelayFormat = types.RelayFormatOpenAI
	info.KiroClaudeCache = &relaycommon.KiroClaudeCacheState{
		TotalSimulatedInput:         1000,
		SimulatedUncachedInput:      0,
		SimulatedCacheReadInput:     800,
		SimulatedCacheCreationInput: 200,
		SimulatedEphemeral5mInput:   200,
	}
	claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}
	body := `{"type":"message","id":"msg_oai_2","model":"claude-opus-5-5","content":[{"type":"text","text":"hello"}],"usage":{"input_tokens":1000,"output_tokens":30}}`

	err := HandleClaudeResponseData(c, info, claudeInfo, nil, []byte(body))
	require.Nil(t, err)

	assert.Equal(t, "anthropic", claudeInfo.Usage.UsageSemantic)
	assert.Equal(t, 0, claudeInfo.Usage.PromptTokens)
	assert.Equal(t, 800, claudeInfo.Usage.PromptTokensDetails.CachedTokens)
	assert.Equal(t, 200, claudeInfo.Usage.PromptTokensDetails.CachedCreationTokens)
	assert.Equal(t, 200, claudeInfo.Usage.ClaudeCacheCreation5mTokens)
	assert.Equal(t, 30, claudeInfo.Usage.CompletionTokens)

	respText := w.Body.String()
	assert.EqualValues(t, 1000, gjson.Get(respText, "usage.prompt_tokens").Int())
	assert.EqualValues(t, 800, gjson.Get(respText, "usage.prompt_tokens_details.cached_tokens").Int())
	assert.EqualValues(t, 30, gjson.Get(respText, "usage.completion_tokens").Int())
	assert.EqualValues(t, 1030, gjson.Get(respText, "usage.total_tokens").Int())
}

type cancelOnChunkRecorder struct {
	*httptest.ResponseRecorder
	cancel     context.CancelFunc
	server     *miniredis.Miniredis
	keysAtDone int
	sawDone    bool
}

func (r *cancelOnChunkRecorder) Write(p []byte) (int, error) {
	s := string(p)
	if strings.Contains(s, `"finish_reason":"stop"`) && r.cancel != nil {
		// Simulate an aggressive OpenAI client closing the HTTP connection as
		// soon as it sees finish_reason before EOF / [DONE] completes.
		r.cancel()
	}
	if strings.Contains(s, "data: [DONE]") && !r.sawDone {
		r.sawDone = true
		r.keysAtDone = len(r.server.Keys())
	}
	return r.ResponseRecorder.Write(p)
}

func TestClaudeStreamHandlerOpenAICommitsKiroCacheDespiteCanceledContext(t *testing.T) {
	gin.SetMode(gin.TestMode)
	prevTimeout := constant.StreamingTimeout
	constant.StreamingTimeout = 30
	t.Cleanup(func() {
		constant.StreamingTimeout = prevTimeout
	})

	sysPrompt := strings.Repeat("系统提示词", 400)
	userHistory := strings.Repeat("历史消息", 300)
	sseBody := strings.Join([]string{
		`event: message_start`,
		`data: {"type":"message_start","message":{"id":"msg_s1","type":"message","role":"assistant","model":"claude-sonnet-5-5","usage":{"input_tokens":3000,"output_tokens":0}}}`,
		``,
		`event: content_block_start`,
		`data: {"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		``,
		`event: content_block_delta`,
		`data: {"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"ok"}}`,
		``,
		`event: content_block_stop`,
		`data: {"type":"content_block_stop","index":0}`,
		``,
		`event: message_delta`,
		`data: {"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":12}}`,
		``,
		`event: message_stop`,
		`data: {"type":"message_stop"}`,
		``,
	}, "\n")

	runCase := func(t *testing.T, cancelOnFinish bool) {
		server := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: server.Addr()})
		prevEnabled, prevRDB := common.RedisEnabled, common.RDB
		common.RedisEnabled = true
		common.RDB = client
		t.Cleanup(func() {
			_ = client.Close()
			common.RedisEnabled = prevEnabled
			common.RDB = prevRDB
		})

		info := kiroCacheTestRelayInfo()
		info.UserId = 1180
		info.OriginModelName = "claude-sonnet-5-5"
		info.ChannelMeta.UpstreamModelName = "claude-sonnet-5-5"
		info.RelayFormat = types.RelayFormatOpenAI
		info.IsStream = true
		info.ShouldIncludeUsage = true

		req := &dto.ClaudeRequest{
			Model:  "claude-sonnet-5-5",
			System: []any{map[string]any{"type": "text", "text": sysPrompt}},
			Messages: []dto.ClaudeMessage{
				{Role: "user", Content: userHistory},
			},
		}
		service.PrepareKiroClaudeCacheForOpenAI(context.Background(), info, req)
		require.NotNil(t, info.KiroClaudeCache)
		require.Len(t, info.KiroClaudeCache.Breakpoints, 2)

		reqCtx, cancel := context.WithCancel(context.Background())
		defer cancel()
		rec := &cancelOnChunkRecorder{
			ResponseRecorder: httptest.NewRecorder(),
			server:           server,
		}
		if cancelOnFinish {
			rec.cancel = cancel
		}
		c, _ := gin.CreateTestContext(rec)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil).WithContext(reqCtx)

		httpResp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": []string{"text/event-stream"}},
			Body:       io.NopCloser(strings.NewReader(sseBody)),
		}

		usage, apiErr := ClaudeStreamHandler(c, httpResp, info)
		require.Nil(t, apiErr)
		require.NotNil(t, usage)
		assert.True(t, info.KiroClaudeCache.Committed)
		assert.Len(t, server.Keys(), 2, "stream handler must commit all cache breakpoints")
		if cancelOnFinish {
			assert.ErrorIs(t, reqCtx.Err(), context.Canceled)
		} else {
			assert.True(t, rec.sawDone)
			assert.Equal(t, 2, rec.keysAtDone, "cache breakpoints must be committed before data: [DONE] is written")
			assert.Contains(t, rec.Body.String(), "data: [DONE]")
		}
	}

	t.Run("commits_before_done_on_normal_stream", func(t *testing.T) {
		runCase(t, false)
	})
	t.Run("commits_when_client_cancels_on_finish_reason", func(t *testing.T) {
		runCase(t, true)
	})
}

func TestConvertOpenAIRequestPlansKiroCacheBeforeIdentityOverride(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/chat/completions", nil)

	info := &relaycommon.RelayInfo{
		UserId:          1180,
		OriginModelName: "claude-sonnet-5-5",
		RelayFormat:     types.RelayFormatOpenAI,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelId:         116,
			UpstreamModelName: "claude-sonnet-5-5",
			ChannelSetting: dto.ChannelSettings{
				PureClaude:           true,
				PureClaudeKiroCompat: true,
				IdentityOverride:     true,
			},
		},
	}
	maxTokens := uint(1024)
	oaiReq := &dto.GeneralOpenAIRequest{
		Model:     "claude-sonnet-5-5",
		MaxTokens: &maxTokens,
		Messages: []dto.Message{
			{Role: "system", Content: "You are a helpful assistant."},
			{Role: "user", Content: "hello"},
		},
	}

	convertedAny, err := (&Adaptor{}).ConvertOpenAIRequest(c, info, oaiReq)
	require.NoError(t, err)
	converted, ok := convertedAny.(*dto.ClaudeRequest)
	require.True(t, ok)
	require.NotNil(t, info.KiroClaudeCache)

	wantOverrideTokens := PureClaudeIdentityOverrideTokens(info, converted.Model)
	require.Greater(t, wantOverrideTokens, 0)
	assert.Equal(t, wantOverrideTokens, info.KiroClaudeCache.IdentityOverrideTokens)
	// Planned total must reflect only the caller's messages (before identity injection).
	assert.Less(t, info.KiroClaudeCache.TotalSimulatedInput, wantOverrideTokens+50)
}
