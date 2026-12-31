package claude

import (
	"net/http"
	"net/http/httptest"
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func opus55TestInfo(pureClaude, kiroCompat bool) *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelSetting: dto.ChannelSettings{
		PureClaude:           pureClaude,
		PureClaudeKiroCompat: kiroCompat,
	}}}
}

func TestConvertClaudeRequestOpus55DefaultsToAdaptiveThinking(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	request := &dto.ClaudeRequest{
		Model:     "claude-opus-5-5",
		MaxTokens: uintPtr(16),
		Messages:  []dto.ClaudeMessage{{Role: "user", Content: "hi"}},
	}

	result, err := (&Adaptor{}).ConvertClaudeRequest(c, opus55TestInfo(true, false), request)

	require.NoError(t, err)
	converted, ok := result.(*dto.ClaudeRequest)
	require.True(t, ok)
	require.NotNil(t, converted.Thinking)
	assert.Equal(t, "adaptive", converted.Thinking.Type)
	assert.Equal(t, "summarized", converted.Thinking.Display)
	require.NotNil(t, converted.MaxTokens)
	assert.Equal(t, uint(pureClaudeMinMaxTokens), *converted.MaxTokens)
}

func TestConvertClaudeRequestOpus55DisabledThinkingReturnsUpstream400(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	request := &dto.ClaudeRequest{
		Model:     "claude-opus-5-5",
		MaxTokens: uintPtr(16),
		Thinking:  &dto.Thinking{Type: "disabled"},
		Messages:  []dto.ClaudeMessage{{Role: "user", Content: "hi"}},
	}

	_, err := (&Adaptor{}).ConvertClaudeRequest(c, opus55TestInfo(true, true), request)

	require.Error(t, err)
	apiErr, ok := err.(*types.NewAPIError)
	require.True(t, ok, "expected *types.NewAPIError, got %T", err)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.Equal(t, "claude-opus-5-5 requires adaptive thinking; omit thinking or use thinking.type=adaptive and output_config.effort", apiErr.ToClaudeError().Message)
}

func TestConvertClaudeRequestOpus55EnabledThinkingReturnsUpstream400(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	request := &dto.ClaudeRequest{
		Model:    "claude-opus-5-5",
		Thinking: &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(1024)},
	}

	_, err := (&Adaptor{}).ConvertClaudeRequest(c, opus55TestInfo(true, true), request)

	require.Error(t, err)
	apiErr, ok := err.(*types.NewAPIError)
	require.True(t, ok, "expected *types.NewAPIError, got %T", err)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.True(t, apiErr.IsLocalError())
	assert.True(t, types.IsSkipRetryError(apiErr))
	assert.True(t, apiErr.IncludeRequestIdInBody())
	claudeErr := apiErr.ToClaudeError()
	assert.Equal(t, "invalid_request_error", claudeErr.Type)
	assert.Equal(t, "claude-opus-5-5 requires adaptive thinking; omit thinking or use thinking.type=adaptive and output_config.effort", claudeErr.Message)
	body := ClaudeErrorResponseBody(apiErr, "req_01test")
	assert.Equal(t, "req_01test", body["request_id"])
}

// The behavior is gated by PureClaude alone, not by the Kiro compatibility
// switch: a PureClaude channel without it still gets the Opus 5.5 rules.
func TestConvertClaudeRequestOpus55RejectsEnabledWithoutKiroCompat(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	request := &dto.ClaudeRequest{
		Model:    "claude-opus-5-5",
		Thinking: &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(1024)},
	}

	_, err := (&Adaptor{}).ConvertClaudeRequest(c, opus55TestInfo(true, false), request)

	require.Error(t, err)
	apiErr, ok := err.(*types.NewAPIError)
	require.True(t, ok)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
}

func TestConvertClaudeRequestOpus55UnchangedWhenPureClaudeOff(t *testing.T) {
	for _, thinking := range []*dto.Thinking{
		nil,
		{Type: "enabled", BudgetTokens: intPtr(1024)},
	} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		request := &dto.ClaudeRequest{
			Model:    "claude-opus-5-5",
			Thinking: thinking,
		}

		result, err := (&Adaptor{}).ConvertClaudeRequest(c, opus55TestInfo(false, true), request)

		require.NoError(t, err)
		converted, ok := result.(*dto.ClaudeRequest)
		require.True(t, ok)
		assert.Equal(t, thinking, converted.Thinking)
	}
}

func TestConvertClaudeRequestNonOpus55KeepsExistingThinkingBehavior(t *testing.T) {
	t.Run("no thinking stays absent", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		request := &dto.ClaudeRequest{Model: "claude-opus-4-8"}

		result, err := (&Adaptor{}).ConvertClaudeRequest(c, opus55TestInfo(true, true), request)

		require.NoError(t, err)
		converted, ok := result.(*dto.ClaudeRequest)
		require.True(t, ok)
		assert.Nil(t, converted.Thinking)
	})

	t.Run("enabled is still rewritten to adaptive on 4.6", func(t *testing.T) {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		request := &dto.ClaudeRequest{
			Model:     "claude-opus-4-6",
			MaxTokens: uintPtr(2048),
			Thinking:  &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(1024)},
		}

		result, err := (&Adaptor{}).ConvertClaudeRequest(c, opus55TestInfo(true, true), request)

		require.NoError(t, err)
		converted, ok := result.(*dto.ClaudeRequest)
		require.True(t, ok)
		require.NotNil(t, converted.Thinking)
		assert.Equal(t, "adaptive", converted.Thinking.Type)
		assert.JSONEq(t, `{"effort":"low"}`, string(converted.OutputConfig))
	})
}

func TestConvertClaudeRequestOpus55MatchesUpstreamModelName(t *testing.T) {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{
		ChannelSetting:    dto.ChannelSettings{PureClaude: true},
		UpstreamModelName: "claude-opus-5-5",
	}}
	request := &dto.ClaudeRequest{}

	result, err := (&Adaptor{}).ConvertClaudeRequest(c, info, request)

	require.NoError(t, err)
	converted, ok := result.(*dto.ClaudeRequest)
	require.True(t, ok)
	require.NotNil(t, converted.Thinking)
	assert.Equal(t, "adaptive", converted.Thinking.Type)
}

func TestConvertClaudeRequestRequiredThinkingModelsDefaultToAdaptive(t *testing.T) {
	for _, model := range []string{
		"claude-sonnet-5-5",
		"claude-opus-5-6",
		"claude-sonnet-5-6",
		"claude-fable-5",
		"claude-mythos-5",
	} {
		t.Run(model, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			request := &dto.ClaudeRequest{
				Model:     model,
				MaxTokens: uintPtr(16),
				Messages:  []dto.ClaudeMessage{{Role: "user", Content: "hi"}},
			}
			result, err := (&Adaptor{}).ConvertClaudeRequest(c, opus55TestInfo(true, true), request)
			require.NoError(t, err)
			converted, ok := result.(*dto.ClaudeRequest)
			require.True(t, ok)
			require.NotNil(t, converted.Thinking)
			assert.Equal(t, "adaptive", converted.Thinking.Type)
		})
	}
}
