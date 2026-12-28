package claude

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func validationContext(versions ...string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	for _, v := range versions {
		req.Header.Add("anthropic-version", v)
	}
	c.Request = req
	return c
}

func validationInfo(pureClaude bool) *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{
		OriginModelName: "claude-opus-4-6",
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelId:         73,
			UpstreamModelName: "claude-opus-4-6",
			ChannelSetting: dto.ChannelSettings{
				PureClaude: pureClaude,
			},
		},
	}
}

func floatPtr(v float64) *float64 {
	return &v
}

func assertPureClaudeValidation400(t *testing.T, err error, wantMessage string) *types.NewAPIError {
	t.Helper()
	require.Error(t, err)
	apiErr, ok := err.(*types.NewAPIError)
	require.True(t, ok, "expected *types.NewAPIError, got %T", err)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.True(t, apiErr.IsLocalError())
	assert.False(t, IsUpstreamDerivedError(apiErr))
	assert.True(t, apiErr.IncludeRequestIdInBody())
	assert.True(t, types.IsSkipRetryError(apiErr))
	claudeErr := apiErr.ToClaudeError()
	assert.Equal(t, "invalid_request_error", claudeErr.Type)
	assert.Equal(t, wantMessage, claudeErr.Message)
	return apiErr
}

func TestPureClaudeValidationSkippedWhenSwitchOff(t *testing.T) {
	c := validationContext() // missing anthropic-version
	req := &dto.ClaudeRequest{
		Model:       "claude-opus-4-6",
		MaxTokens:   uintPtr(2000),
		Temperature: floatPtr(1.5),
		TopP:        floatPtr(1.8),
		TopK:        intPtr(-5),
		Thinking:    &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(100)},
		Messages:    []dto.ClaudeMessage{{Role: "user", Content: "hi"}},
	}

	result, err := (&Adaptor{}).ConvertClaudeRequest(c, validationInfo(false), req)

	require.NoError(t, err)
	assert.Same(t, req, result)
}

func TestPureClaudeValidationAnthropicVersionHeader(t *testing.T) {
	baseReq := func() *dto.ClaudeRequest {
		return &dto.ClaudeRequest{
			Model:     "claude-sonnet-4-6",
			MaxTokens: uintPtr(128),
			Messages:  []dto.ClaudeMessage{{Role: "user", Content: "hi"}},
		}
	}

	t.Run("missing header defaults to 2023-06-01", func(t *testing.T) {
		_, err := (&Adaptor{}).ConvertClaudeRequest(validationContext(), validationInfo(true), baseReq())
		require.NoError(t, err)
	})

	t.Run("empty header defaults to 2023-06-01", func(t *testing.T) {
		_, err := (&Adaptor{}).ConvertClaudeRequest(validationContext("   "), validationInfo(true), baseReq())
		require.NoError(t, err)
	})

	t.Run("unsupported version", func(t *testing.T) {
		_, err := (&Adaptor{}).ConvertClaudeRequest(validationContext("2099-01-01"), validationInfo(true), baseReq())
		assertPureClaudeValidation400(t, err, `anthropic-version: "2099-01-01" is not a valid version`)
	})

	t.Run("duplicated header", func(t *testing.T) {
		_, err := (&Adaptor{}).ConvertClaudeRequest(validationContext("2023-06-01", "2023-06-01"), validationInfo(true), baseReq())
		assertPureClaudeValidation400(t, err, `anthropic-version: "2023-06-01, 2023-06-01" is not a valid version`)
	})

	for _, version := range []string{"2023-01-01", "2023-06-01", "2026-10-21"} {
		t.Run("valid version "+version, func(t *testing.T) {
			_, err := (&Adaptor{}).ConvertClaudeRequest(validationContext(version), validationInfo(true), baseReq())
			require.NoError(t, err)
		})
	}
}

func TestPureClaudeValidationSamplingParameters(t *testing.T) {
	cases := []struct {
		name    string
		version string
		req     *dto.ClaudeRequest
		wantErr string
	}{
		{
			name:    "temperature above 1",
			version: "2023-06-01",
			req:     &dto.ClaudeRequest{Model: "claude-sonnet-4-6", Temperature: floatPtr(1.5)},
			wantErr: "temperature: range: 0..1",
		},
		{
			name:    "temperature below 0",
			version: "2023-06-01",
			req:     &dto.ClaudeRequest{Model: "claude-sonnet-4-6", Temperature: floatPtr(-0.1)},
			wantErr: "temperature: range: 0..1",
		},
		{
			name:    "temperature NaN",
			version: "2023-06-01",
			req:     &dto.ClaudeRequest{Model: "claude-sonnet-4-6", Temperature: floatPtr(math.NaN())},
			wantErr: "temperature: Input should be a valid number",
		},
		{
			name:    "temperature bound 0 and top_k 0 pass on 4.6",
			version: "2023-06-01",
			req:     &dto.ClaudeRequest{Model: "claude-sonnet-4-6", Temperature: floatPtr(0.0), TopK: intPtr(0)},
		},
		{
			name:    "top_p bound 1 passes alone on 4.6",
			version: "2023-06-01",
			req:     &dto.ClaudeRequest{Model: "claude-sonnet-4-6", TopP: floatPtr(1.0)},
		},
		{
			name:    "temperature and top_p together rejected on 4.6",
			version: "2023-06-01",
			req:     &dto.ClaudeRequest{Model: "claude-sonnet-4-6", Temperature: floatPtr(0.5), TopP: floatPtr(0.9)},
			wantErr: "`temperature` and `top_p` cannot both be specified for this model. Please use only one.",
		},
		{
			name:    "temperature and top_p together allowed on legacy 3.5",
			version: "2023-06-01",
			req:     &dto.ClaudeRequest{Model: "claude-3-5-sonnet-20241022", Temperature: floatPtr(0.5), TopP: floatPtr(0.9)},
		},
		{
			name:    "4.7 rejects temperature != 1",
			version: "2023-06-01",
			req:     &dto.ClaudeRequest{Model: "claude-opus-4-7", Temperature: floatPtr(0.0)},
			wantErr: "`temperature` is deprecated for this model.",
		},
		{
			name:    "4.7 allows temperature = 1",
			version: "2023-06-01",
			req:     &dto.ClaudeRequest{Model: "claude-opus-4-7", Temperature: floatPtr(1.0)},
		},
		{
			name:    "4.7 rejects top_p = 1",
			version: "2023-06-01",
			req:     &dto.ClaudeRequest{Model: "claude-opus-4-7", TopP: floatPtr(1.0)},
			wantErr: "`top_p` is deprecated for this model.",
		},
		{
			name:    "4.7 allows top_p = 0.99",
			version: "2023-06-01",
			req:     &dto.ClaudeRequest{Model: "claude-opus-4-7", TopP: floatPtr(0.99)},
		},
		{
			name:    "4.7 rejects top_k",
			version: "2023-06-01",
			req:     &dto.ClaudeRequest{Model: "claude-opus-4-7", TopK: intPtr(10)},
			wantErr: "`top_k` is deprecated for this model.",
		},
		{
			name:    "top_p above 1",
			version: "2023-06-01",
			req:     &dto.ClaudeRequest{Model: "claude-sonnet-4-6", TopP: floatPtr(1.01)},
			wantErr: "top_p: range: 0..1",
		},
		{
			name:    "top_p below 0",
			version: "2023-06-01",
			req:     &dto.ClaudeRequest{Model: "claude-sonnet-4-6", TopP: floatPtr(-0.01)},
			wantErr: "top_p: range: 0..1",
		},
		{
			name:    "top_k negative",
			version: "2023-06-01",
			req:     &dto.ClaudeRequest{Model: "claude-sonnet-4-6", TopK: intPtr(-1)},
			wantErr: "top_k: Input should be greater than or equal to 0",
		},
		{
			name:    "2026-10-21 rejects temperature",
			version: "2026-10-21",
			req:     &dto.ClaudeRequest{Model: "claude-sonnet-4-6", Temperature: floatPtr(1.0)},
			wantErr: "temperature: Extra inputs are not permitted",
		},
		{
			name:    "2026-10-21 rejects top_p",
			version: "2026-10-21",
			req:     &dto.ClaudeRequest{Model: "claude-sonnet-4-6", TopP: floatPtr(0.95)},
			wantErr: "top_p: Extra inputs are not permitted",
		},
		{
			name:    "2026-10-21 rejects top_k",
			version: "2026-10-21",
			req:     &dto.ClaudeRequest{Model: "claude-sonnet-4-6", TopK: intPtr(40)},
			wantErr: "top_k: Extra inputs are not permitted",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := (&Adaptor{}).ConvertClaudeRequest(validationContext(tc.version), validationInfo(true), tc.req)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			assertPureClaudeValidation400(t, err, tc.wantErr)
		})
	}
}

func TestPureClaudeValidationThinkingParameters(t *testing.T) {
	cases := []struct {
		name    string
		req     *dto.ClaudeRequest
		wantErr string
	}{
		{
			name: "invalid thinking type",
			req: &dto.ClaudeRequest{
				Model:     "claude-opus-4-6",
				MaxTokens: uintPtr(2048),
				Thinking:  &dto.Thinking{Type: "always"},
			},
			wantErr: "thinking.type: Input should be 'enabled', 'adaptive' or 'disabled'",
		},
		{
			name: "enabled missing budget_tokens",
			req: &dto.ClaudeRequest{
				Model:     "claude-opus-4-6",
				MaxTokens: uintPtr(2048),
				Thinking:  &dto.Thinking{Type: "enabled"},
			},
			wantErr: "thinking.enabled.budget_tokens: Field required",
		},
		{
			name: "enabled budget_tokens below 1024",
			req: &dto.ClaudeRequest{
				Model:     "claude-opus-4-6",
				MaxTokens: uintPtr(2048),
				Thinking:  &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(100)},
			},
			wantErr: "thinking.enabled.budget_tokens: Input should be greater than or equal to 1024",
		},
		{
			name: "enabled budget_tokens equals max_tokens",
			req: &dto.ClaudeRequest{
				Model:     "claude-opus-4-6",
				MaxTokens: uintPtr(1024),
				Thinking:  &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(1024)},
			},
			wantErr: "`max_tokens` must be greater than `thinking.budget_tokens`.",
		},
		{
			name: "enabled budget_tokens exceeds max_tokens",
			req: &dto.ClaudeRequest{
				Model:     "claude-opus-4-6",
				MaxTokens: uintPtr(1500),
				Thinking:  &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(2000)},
			},
			wantErr: "`max_tokens` must be greater than `thinking.budget_tokens`.",
		},
		{
			name: "enabled with temperature != 1",
			req: &dto.ClaudeRequest{
				Model:       "claude-opus-4-6",
				MaxTokens:   uintPtr(2048),
				Temperature: floatPtr(0),
				Thinking:    &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(1024)},
			},
			wantErr: "`temperature` may only be set to 1 when thinking is enabled.",
		},
		{
			name: "enabled with top_k set",
			req: &dto.ClaudeRequest{
				Model:     "claude-opus-4-6",
				MaxTokens: uintPtr(2048),
				TopK:      intPtr(40),
				Thinking:  &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(1024)},
			},
			wantErr: "`top_k` may not be set when thinking is enabled.",
		},
		{
			name: "enabled with top_p below 0.95",
			req: &dto.ClaudeRequest{
				Model:     "claude-opus-4-6",
				MaxTokens: uintPtr(2048),
				TopP:      floatPtr(0.9),
				Thinking:  &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(1024)},
			},
			wantErr: "`top_p` must be unset, or set to a value between 0.95 and 1 when thinking is enabled.",
		},
		{
			name: "enabled with forced tool_choice tool",
			req: &dto.ClaudeRequest{
				Model:      "claude-opus-4-6",
				MaxTokens:  uintPtr(2048),
				Thinking:   &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(1024)},
				ToolChoice: map[string]any{"type": "tool", "name": "get_weather"},
			},
			wantErr: "Thinking may not be enabled when tool_choice forces tool use.",
		},
		{
			name: "enabled with forced tool_choice any",
			req: &dto.ClaudeRequest{
				Model:      "claude-opus-4-6",
				MaxTokens:  uintPtr(2048),
				Thinking:   &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(1024)},
				ToolChoice: map[string]any{"type": "any"},
			},
			wantErr: "Thinking may not be enabled when tool_choice forces tool use.",
		},
		{
			name: "adaptive with budget_tokens rejected",
			req: &dto.ClaudeRequest{
				Model:     "claude-opus-4-6",
				MaxTokens: uintPtr(2048),
				Thinking:  &dto.Thinking{Type: "adaptive", BudgetTokens: intPtr(1024)},
			},
			wantErr: "thinking.adaptive.budget_tokens: Extra inputs are not permitted",
		},
		{
			name: "adaptive with temperature != 1 rejected",
			req: &dto.ClaudeRequest{
				Model:       "claude-opus-4-6",
				MaxTokens:   uintPtr(2048),
				Temperature: floatPtr(0.5),
				Thinking:    &dto.Thinking{Type: "adaptive"},
			},
			wantErr: "`temperature` may only be set to 1 when thinking is enabled.",
		},
		{
			name: "valid enabled with temperature=1 and auto tool_choice on 4.6",
			req: &dto.ClaudeRequest{
				Model:       "claude-opus-4-6",
				MaxTokens:   uintPtr(2048),
				Temperature: floatPtr(1.0),
				Thinking:    &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(1024)},
				ToolChoice:  map[string]any{"type": "auto"},
			},
		},
		{
			name: "valid enabled with top_p=0.95 alone on 4.6",
			req: &dto.ClaudeRequest{
				Model:     "claude-opus-4-6",
				MaxTokens: uintPtr(2048),
				TopP:      floatPtr(0.95),
				Thinking:  &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(1024)},
			},
		},
		{
			name: "valid disabled allows temperature=0 top_k and forced tool_choice on 4.6",
			req: &dto.ClaudeRequest{
				Model:       "claude-opus-4-6",
				MaxTokens:   uintPtr(256),
				Temperature: floatPtr(0.0),
				TopK:        intPtr(20),
				Thinking:    &dto.Thinking{Type: "disabled"},
				ToolChoice:  map[string]any{"type": "tool", "name": "get_weather"},
			},
		},
		{
			name: "4.6 rejects between_tools",
			req: &dto.ClaudeRequest{
				Model:     "claude-sonnet-4-6",
				MaxTokens: uintPtr(256),
				Thinking:  &dto.Thinking{Type: "between_tools"},
			},
			wantErr: `"thinking.type.between_tools" is not supported for this model.`,
		},
		{
			name: "4.7 rejects enabled",
			req: &dto.ClaudeRequest{
				Model:     "claude-opus-4-7",
				MaxTokens: uintPtr(2048),
				Thinking:  &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(1024)},
			},
			wantErr: `"thinking.type.enabled" is not supported for this model. Use "thinking.type.adaptive" and "output_config.effort" to control thinking behavior.`,
		},
		{
			name: "4.8 rejects enabled and allows disabled",
			req: &dto.ClaudeRequest{
				Model:     "claude-opus-4-8",
				MaxTokens: uintPtr(64),
				Thinking:  &dto.Thinking{Type: "disabled"},
			},
		},
		{
			name: "sonnet-5 rejects enabled",
			req: &dto.ClaudeRequest{
				Model:     "claude-sonnet-5",
				MaxTokens: uintPtr(2048),
				Thinking:  &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(1024)},
			},
			wantErr: `"thinking.type.enabled" is not supported for this model. Use "thinking.type.adaptive" and "output_config.effort" to control thinking behavior.`,
		},
		{
			name: "opus-5 allows disabled at high effort",
			req: &dto.ClaudeRequest{
				Model:        "claude-opus-5",
				MaxTokens:    uintPtr(64),
				Thinking:     &dto.Thinking{Type: "disabled"},
				OutputConfig: []byte(`{"effort":"high"}`),
			},
		},
		{
			name: "opus-5 rejects disabled at xhigh effort",
			req: &dto.ClaudeRequest{
				Model:        "claude-opus-5",
				MaxTokens:    uintPtr(64),
				Thinking:     &dto.Thinking{Type: "disabled"},
				OutputConfig: []byte(`{"effort":"xhigh"}`),
			},
			wantErr: "output_config.effort 'xhigh' is not supported when thinking is disabled on this model. Use effort 'high' or below, or enable thinking.",
		},
		{
			name: "haiku-5-5 rejects enabled",
			req: &dto.ClaudeRequest{
				Model:     "claude-haiku-5-5",
				MaxTokens: uintPtr(2048),
				Thinking:  &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(1024)},
			},
			wantErr: "claude-haiku-5-5 requires adaptive thinking; omit thinking or use thinking.type=adaptive and output_config.effort",
		},
		{
			name: "haiku-5-5 allows disabled",
			req: &dto.ClaudeRequest{
				Model:     "claude-haiku-5-5",
				MaxTokens: uintPtr(64),
				Thinking:  &dto.Thinking{Type: "disabled"},
			},
		},
		{
			name: "sonnet-5-5 rejects disabled",
			req: &dto.ClaudeRequest{
				Model:     "claude-sonnet-5-5",
				MaxTokens: uintPtr(64),
				Thinking:  &dto.Thinking{Type: "disabled"},
			},
			wantErr: "claude-sonnet-5-5 requires adaptive thinking or thinking.type=between_tools; omit thinking or use one of those modes",
		},
		{
			name: "sonnet-5-5 allows between_tools at high effort",
			req: &dto.ClaudeRequest{
				Model:        "claude-sonnet-5-5",
				MaxTokens:    uintPtr(64),
				Thinking:     &dto.Thinking{Type: "between_tools"},
				OutputConfig: []byte(`{"effort":"high"}`),
			},
		},
		{
			name: "sonnet-5-5 rejects between_tools at max effort",
			req: &dto.ClaudeRequest{
				Model:        "claude-sonnet-5-5",
				MaxTokens:    uintPtr(64),
				Thinking:     &dto.Thinking{Type: "between_tools"},
				OutputConfig: []byte(`{"effort":"max"}`),
			},
			wantErr: "output_config.effort 'max' is not supported when thinking is between_tools on this model. Use effort 'high' or below, or enable thinking.",
		},
		{
			name: "opus 5.5 enabled keeps opus 5.5 specific error",
			req: &dto.ClaudeRequest{
				Model:     "claude-opus-5-5",
				MaxTokens: uintPtr(2048),
				Thinking:  &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(1024)},
			},
			wantErr: "claude-opus-5-5 requires adaptive thinking; omit thinking or use thinking.type=adaptive and output_config.effort",
		},
		{
			name: "opus 5.5 disabled rejected",
			req: &dto.ClaudeRequest{
				Model:     "claude-opus-5-5",
				MaxTokens: uintPtr(64),
				Thinking:  &dto.Thinking{Type: "disabled"},
			},
			wantErr: "claude-opus-5-5 requires adaptive thinking; omit thinking or use thinking.type=adaptive and output_config.effort",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := (&Adaptor{}).ConvertClaudeRequest(validationContext("2023-06-01"), validationInfo(true), tc.req)
			if tc.wantErr == "" {
				require.NoError(t, err)
				return
			}
			assertPureClaudeValidation400(t, err, tc.wantErr)
		})
	}
}

func TestPureClaudeValidationAssistantPrefill(t *testing.T) {
	prefillMessages := []dto.ClaudeMessage{
		{Role: "user", Content: "Output JSON"},
		{Role: "assistant", Content: `{"ok":`},
	}

	t.Run("rejected on 4.6+", func(t *testing.T) {
		for _, model := range []string{"claude-sonnet-4-6", "claude-opus-4-6", "claude-opus-4-7", "claude-opus-5-5"} {
			t.Run(model, func(t *testing.T) {
				req := &dto.ClaudeRequest{Model: model, MaxTokens: uintPtr(32), Messages: prefillMessages}
				_, err := (&Adaptor{}).ConvertClaudeRequest(validationContext("2023-06-01"), validationInfo(true), req)
				assertPureClaudeValidation400(t, err, "This model does not support assistant message prefill. The conversation must end with a user message.")
			})
		}
	})

	t.Run("allowed on legacy 4.5", func(t *testing.T) {
		req := &dto.ClaudeRequest{Model: "claude-sonnet-4-5-20250929", MaxTokens: uintPtr(32), Messages: prefillMessages}
		_, err := (&Adaptor{}).ConvertClaudeRequest(validationContext("2023-06-01"), validationInfo(true), req)
		require.NoError(t, err)
	})
}

func TestPureClaudeValidationToolChoice(t *testing.T) {
	t.Run("tool without name rejected", func(t *testing.T) {
		req := &dto.ClaudeRequest{
			Model:      "claude-sonnet-4-6",
			ToolChoice: map[string]any{"type": "tool"},
		}
		_, err := (&Adaptor{}).ConvertClaudeRequest(validationContext("2023-06-01"), validationInfo(true), req)
		assertPureClaudeValidation400(t, err, "tool_choice.tool.name: Field required")
	})

	t.Run("unknown tool_choice type rejected", func(t *testing.T) {
		req := &dto.ClaudeRequest{
			Model:      "claude-sonnet-4-6",
			ToolChoice: map[string]any{"type": "required"},
		}
		_, err := (&Adaptor{}).ConvertClaudeRequest(validationContext("2023-06-01"), validationInfo(true), req)
		assertPureClaudeValidation400(t, err, "tool_choice.type: Input should be 'auto', 'any', 'tool' or 'none'")
	})
}

func TestPureClaudeValidationErrorEnvelopeSurvivesSanitization(t *testing.T) {
	c := validationContext("2023-06-01")
	c.Set(common.RequestIdKey, "20261224120000validateid")
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PureClaude: true})
	req := &dto.ClaudeRequest{
		Model:       "claude-sonnet-4-6",
		Temperature: floatPtr(1.5),
	}

	_, err := (&Adaptor{}).ConvertClaudeRequest(c, validationInfo(true), req)
	apiErr := assertPureClaudeValidation400(t, err, "temperature: range: 0..1")

	wrapped := types.NewError(apiErr, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	assert.Same(t, apiErr, wrapped)

	sanitized := PreparePureClaudeErrorResponse(c, wrapped, types.RelayFormatClaude)
	require.NotSame(t, apiErr, sanitized)
	assert.Equal(t, "temperature: range: 0..1", apiErr.ToClaudeError().Message)

	raw, marshalErr := json.Marshal(ClaudeErrorResponseBody(sanitized, "req_01validate"))
	require.NoError(t, marshalErr)
	var parsed map[string]any
	require.NoError(t, json.Unmarshal(raw, &parsed))
	assert.Equal(t, "error", parsed["type"])
	assert.Equal(t, "req_01validate", parsed["request_id"])
	errObj, ok := parsed["error"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "invalid_request_error", errObj["type"])
	assert.Equal(t, "temperature: range: 0..1 (request id: 20261224120000validateid)", errObj["message"])
}

func TestPureClaudeValidationDoesNotAffectOpenAIFormat(t *testing.T) {
	c := validationContext() // no anthropic-version header
	req := &dto.GeneralOpenAIRequest{
		Model:       "claude-sonnet-4-6",
		Temperature: floatPtr(1.5),
		Messages:    []dto.Message{{Role: "user", Content: "hi"}},
	}

	result, err := (&Adaptor{}).ConvertOpenAIRequest(c, validationInfo(true), req)

	require.NoError(t, err)
	_, ok := result.(*dto.ClaudeRequest)
	require.True(t, ok)
}
