package claude

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
)

const (
	pureClaudeMinThinkingBudgetTokens = 1024
	pureClaudeMinThinkingTopP         = 0.95
	pureClaudeDeprecatedAllowedTopP   = 0.99
	pureClaudeDefaultAPIVersion       = "2023-06-01"
	pureClaudeAPIVersion20261021      = "2026-10-21"

	pureClaudeEnabledThinkingNotSupportedMsg = `"thinking.type.enabled" is not supported for this model. Use "thinking.type.adaptive" and "output_config.effort" to control thinking behavior.`
	pureClaudeBetweenToolsNotSupportedMsg    = `"thinking.type.between_tools" is not supported for this model.`
	pureClaudeSonnet55ThinkingRequiredFmt    = "%s requires adaptive thinking or thinking.type=between_tools; omit thinking or use one of those modes"
	pureClaudePrefillNotSupportedMsg         = "This model does not support assistant message prefill. The conversation must end with a user message."
)

// pureClaudeSupportedAPIVersions lists the dated anthropic-version header
// values accepted by Anthropic's Messages API.
var pureClaudeSupportedAPIVersions = map[string]struct{}{
	"2023-01-01":                 {},
	"2023-06-01":                 {},
	pureClaudeAPIVersion20261021: {},
}

type pureClaudeThinkingPolicy int

const (
	// pureClaudeThinkingPolicyStandard covers Claude 4.6 and earlier:
	// enabled, adaptive and disabled are allowed; between_tools is rejected.
	pureClaudeThinkingPolicyStandard pureClaudeThinkingPolicy = iota
	// pureClaudeThinkingPolicyAdaptiveOptional covers Claude 4.7, 4.8 and Sonnet 5:
	// enabled and between_tools are rejected; disabled is allowed.
	pureClaudeThinkingPolicyAdaptiveOptional
	// pureClaudeThinkingPolicyAdaptiveOptionalEffortCap covers Opus 5 and Haiku 5.5:
	// enabled and between_tools are rejected; disabled is allowed only at high effort or lower.
	pureClaudeThinkingPolicyAdaptiveOptionalEffortCap
	// pureClaudeThinkingPolicyBetweenToolsOnly covers Sonnet 5.5:
	// enabled and disabled are rejected; between_tools is allowed at high effort or lower.
	pureClaudeThinkingPolicyBetweenToolsOnly
	// pureClaudeThinkingPolicyAlwaysAdaptive covers Opus 5.5, Opus/Sonnet 5.6, Fable 5+ and Mythos 5+:
	// enabled, disabled and between_tools are all rejected.
	pureClaudeThinkingPolicyAlwaysAdaptive
)

type pureClaudeModelProfile struct {
	forbidTempAndTopP       bool
	forbidAssistantPrefill  bool
	deprecateSamplingParams bool
	useAdaptiveRequiredMsg  bool // true for 5.5+/5.6+ models that return "<model> requires adaptive thinking..."
	thinkingPolicy          pureClaudeThinkingPolicy
}

func resolvePureClaudeModelProfile(model string) pureClaudeModelProfile {
	normalized := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(model)), ".", "-")
	if normalized == "" {
		return pureClaudeModelProfile{}
	}

	// Always-adaptive 5.5+ / 5.6 / Fable / Mythos models.
	if strings.Contains(normalized, "opus-5-5") ||
		strings.Contains(normalized, "opus-5-6") ||
		strings.Contains(normalized, "sonnet-5-6") ||
		strings.Contains(normalized, "fable-5") ||
		strings.Contains(normalized, "mythos-5") {
		return pureClaudeModelProfile{
			forbidTempAndTopP:       true,
			forbidAssistantPrefill:  true,
			deprecateSamplingParams: true,
			useAdaptiveRequiredMsg:  true,
			thinkingPolicy:          pureClaudeThinkingPolicyAlwaysAdaptive,
		}
	}

	// Claude Sonnet 5.5: adaptive or between_tools (at <= high effort).
	if strings.Contains(normalized, "sonnet-5-5") {
		return pureClaudeModelProfile{
			forbidTempAndTopP:       true,
			forbidAssistantPrefill:  true,
			deprecateSamplingParams: true,
			useAdaptiveRequiredMsg:  true,
			thinkingPolicy:          pureClaudeThinkingPolicyBetweenToolsOnly,
		}
	}

	// Claude Haiku 5.5: adaptive or disabled (at <= high effort); enabled returns "<model> requires adaptive thinking...".
	if strings.Contains(normalized, "haiku-5-5") {
		return pureClaudeModelProfile{
			forbidTempAndTopP:       true,
			forbidAssistantPrefill:  true,
			deprecateSamplingParams: true,
			useAdaptiveRequiredMsg:  true,
			thinkingPolicy:          pureClaudeThinkingPolicyAdaptiveOptionalEffortCap,
		}
	}

	// Claude Opus 5 (major release without minor suffix like -5-5/-5-6):
	// adaptive or disabled (at <= high effort).
	if strings.Contains(normalized, "opus-5") {
		return pureClaudeModelProfile{
			forbidTempAndTopP:       true,
			forbidAssistantPrefill:  true,
			deprecateSamplingParams: true,
			thinkingPolicy:          pureClaudeThinkingPolicyAdaptiveOptionalEffortCap,
		}
	}

	// Claude Opus 4.7, Opus 4.8, Sonnet 5, Mythos Preview:
	// sampling params deprecated, enabled thinking unsupported, disabled allowed.
	if strings.Contains(normalized, "opus-4-7") ||
		strings.Contains(normalized, "opus-4-8") ||
		strings.Contains(normalized, "sonnet-4-7") ||
		strings.Contains(normalized, "sonnet-4-8") ||
		strings.Contains(normalized, "sonnet-5") ||
		strings.Contains(normalized, "mythos") {
		return pureClaudeModelProfile{
			forbidTempAndTopP:       true,
			forbidAssistantPrefill:  true,
			deprecateSamplingParams: true,
			thinkingPolicy:          pureClaudeThinkingPolicyAdaptiveOptional,
		}
	}

	// Claude 4.6: forbids temperature+top_p together and assistant prefill;
	// still accepts temperature/top_p/top_k and enabled thinking.
	if strings.Contains(normalized, "-4-6") {
		return pureClaudeModelProfile{
			forbidTempAndTopP:      true,
			forbidAssistantPrefill: true,
			thinkingPolicy:         pureClaudeThinkingPolicyStandard,
		}
	}

	// Claude 4.5: forbids temperature+top_p together.
	if strings.Contains(normalized, "-4-5") {
		return pureClaudeModelProfile{
			forbidTempAndTopP: true,
			thinkingPolicy:    pureClaudeThinkingPolicyStandard,
		}
	}

	return pureClaudeModelProfile{
		thinkingPolicy: pureClaudeThinkingPolicyStandard,
	}
}

func pureClaudeInvalidRequestError(message string) *types.NewAPIError {
	return types.WithClaudeError(types.ClaudeError{
		Type:    "invalid_request_error",
		Message: message,
	}, http.StatusBadRequest,
		types.ErrOptionWithSkipRetry(),
		types.ErrOptionWithLocalError(),
		types.ErrOptionWithRequestIdInBody(),
	)
}

// validatePureClaudeHeaders checks the Anthropic anthropic-version request
// header when provided. Missing or blank headers default to "2023-06-01" (matching
// adaptor.SetupRequestHeader), while explicit unsupported or duplicated values
// are rejected with 400 invalid_request_error.
func validatePureClaudeHeaders(c *gin.Context) (string, *types.NewAPIError) {
	if c == nil || c.Request == nil {
		return pureClaudeDefaultAPIVersion, nil
	}
	values := c.Request.Header.Values("anthropic-version")
	if len(values) == 0 {
		return pureClaudeDefaultAPIVersion, nil
	}
	if len(values) > 1 {
		return "", pureClaudeInvalidRequestError(fmt.Sprintf("anthropic-version: %q is not a valid version", strings.Join(values, ", ")))
	}
	version := strings.TrimSpace(values[0])
	if version == "" {
		return pureClaudeDefaultAPIVersion, nil
	}
	if _, ok := pureClaudeSupportedAPIVersions[version]; !ok {
		return "", pureClaudeInvalidRequestError(fmt.Sprintf("anthropic-version: %q is not a valid version", version))
	}
	return version, nil
}

// validatePureClaudeParams enforces Anthropic Messages API parameter
// constraints (sampling bounds & model deprecations, assistant prefill,
// tool_choice validity, and per-model thinking rules). Gated by
// ChannelSetting.PureClaude at the call site.
func validatePureClaudeParams(apiVersion, model string, request *dto.ClaudeRequest) *types.NewAPIError {
	if request == nil {
		return nil
	}
	profile := resolvePureClaudeModelProfile(model)
	if apiErr := validatePureClaudeSamplingParams(apiVersion, profile, request); apiErr != nil {
		return apiErr
	}
	if apiErr := validatePureClaudeToolChoice(request.ToolChoice); apiErr != nil {
		return apiErr
	}
	if apiErr := validatePureClaudeThinkingParams(model, profile, request); apiErr != nil {
		return apiErr
	}
	if apiErr := validatePureClaudePrefill(profile, request); apiErr != nil {
		return apiErr
	}
	return nil
}

func validatePureClaudeSamplingParams(apiVersion string, profile pureClaudeModelProfile, request *dto.ClaudeRequest) *types.NewAPIError {
	if apiVersion == pureClaudeAPIVersion20261021 {
		if request.Temperature != nil {
			return pureClaudeInvalidRequestError("temperature: Extra inputs are not permitted")
		}
		if request.TopP != nil {
			return pureClaudeInvalidRequestError("top_p: Extra inputs are not permitted")
		}
		if request.TopK != nil {
			return pureClaudeInvalidRequestError("top_k: Extra inputs are not permitted")
		}
	}

	if request.Temperature != nil {
		temp := *request.Temperature
		if math.IsNaN(temp) || math.IsInf(temp, 0) {
			return pureClaudeInvalidRequestError("temperature: Input should be a valid number")
		}
		if temp < 0 || temp > 1 {
			return pureClaudeInvalidRequestError("temperature: range: 0..1")
		}
	}

	if request.TopP != nil {
		topP := *request.TopP
		if math.IsNaN(topP) || math.IsInf(topP, 0) {
			return pureClaudeInvalidRequestError("top_p: Input should be a valid number")
		}
		if topP < 0 || topP > 1 {
			return pureClaudeInvalidRequestError("top_p: range: 0..1")
		}
	}

	if request.TopK != nil && *request.TopK < 0 {
		return pureClaudeInvalidRequestError("top_k: Input should be greater than or equal to 0")
	}

	if profile.forbidTempAndTopP && request.Temperature != nil && request.TopP != nil {
		return pureClaudeInvalidRequestError("`temperature` and `top_p` cannot both be specified for this model. Please use only one.")
	}

	if profile.deprecateSamplingParams {
		if request.Temperature != nil && *request.Temperature != 1.0 {
			return pureClaudeInvalidRequestError("`temperature` is deprecated for this model.")
		}
		if request.TopP != nil && *request.TopP != pureClaudeDeprecatedAllowedTopP {
			return pureClaudeInvalidRequestError("`top_p` is deprecated for this model.")
		}
		if request.TopK != nil {
			return pureClaudeInvalidRequestError("`top_k` is deprecated for this model.")
		}
	}

	return nil
}

func validatePureClaudePrefill(profile pureClaudeModelProfile, request *dto.ClaudeRequest) *types.NewAPIError {
	if !profile.forbidAssistantPrefill || len(request.Messages) == 0 {
		return nil
	}
	last := request.Messages[len(request.Messages)-1]
	if strings.EqualFold(strings.TrimSpace(last.Role), "assistant") {
		return pureClaudeInvalidRequestError(pureClaudePrefillNotSupportedMsg)
	}
	return nil
}

func validatePureClaudeToolChoice(toolChoice any) *types.NewAPIError {
	if toolChoice == nil {
		return nil
	}
	kind, name, ok := pureClaudeExtractToolChoice(toolChoice)
	if !ok {
		return nil
	}
	switch kind {
	case "auto", "any", "none":
		return nil
	case "tool":
		if strings.TrimSpace(name) == "" {
			return pureClaudeInvalidRequestError("tool_choice.tool.name: Field required")
		}
		return nil
	default:
		return pureClaudeInvalidRequestError("tool_choice.type: Input should be 'auto', 'any', 'tool' or 'none'")
	}
}

func pureClaudeExtractToolChoice(toolChoice any) (kind string, name string, ok bool) {
	switch typed := toolChoice.(type) {
	case map[string]any:
		kind, _ = typed["type"].(string)
		name, _ = typed["name"].(string)
		return kind, name, true
	case dto.ClaudeToolChoice:
		return typed.Type, typed.Name, true
	case *dto.ClaudeToolChoice:
		if typed == nil {
			return "", "", false
		}
		return typed.Type, typed.Name, true
	default:
		return "", "", false
	}
}

func pureClaudeOutputConfigEffort(outputConfig json.RawMessage) string {
	if len(outputConfig) == 0 {
		return ""
	}
	var cfg dto.OutputConfigForEffort
	if err := json.Unmarshal(outputConfig, &cfg); err != nil {
		return ""
	}
	return strings.ToLower(strings.TrimSpace(cfg.Effort))
}

func pureClaudeIsEffortAboveHigh(effort string) bool {
	return effort == "xhigh" || effort == "max"
}

func validatePureClaudeThinkingParams(model string, profile pureClaudeModelProfile, request *dto.ClaudeRequest) *types.NewAPIError {
	thinking := request.Thinking
	if thinking == nil {
		return nil
	}
	switch thinking.Type {
	case "enabled":
		if profile.thinkingPolicy != pureClaudeThinkingPolicyStandard {
			switch profile.thinkingPolicy {
			case pureClaudeThinkingPolicyBetweenToolsOnly:
				return pureClaudeInvalidRequestError(fmt.Sprintf(pureClaudeSonnet55ThinkingRequiredFmt, model))
			default:
				if profile.useAdaptiveRequiredMsg {
					return pureClaudeInvalidRequestError(fmt.Sprintf(pureClaudeAdaptiveThinkingRequiredFmt, model))
				}
				return pureClaudeInvalidRequestError(pureClaudeEnabledThinkingNotSupportedMsg)
			}
		}
		if thinking.BudgetTokens == nil {
			return pureClaudeInvalidRequestError("thinking.enabled.budget_tokens: Field required")
		}
		budget := *thinking.BudgetTokens
		if budget < pureClaudeMinThinkingBudgetTokens {
			return pureClaudeInvalidRequestError(fmt.Sprintf(
				"thinking.enabled.budget_tokens: Input should be greater than or equal to %d",
				pureClaudeMinThinkingBudgetTokens,
			))
		}
		if request.MaxTokens != nil && uint(budget) >= *request.MaxTokens {
			return pureClaudeInvalidRequestError("`max_tokens` must be greater than `thinking.budget_tokens`.")
		}
	case "adaptive":
		if thinking.BudgetTokens != nil {
			return pureClaudeInvalidRequestError("thinking.adaptive.budget_tokens: Extra inputs are not permitted")
		}
	case "disabled":
		switch profile.thinkingPolicy {
		case pureClaudeThinkingPolicyAlwaysAdaptive:
			return pureClaudeInvalidRequestError(fmt.Sprintf(pureClaudeAdaptiveThinkingRequiredFmt, model))
		case pureClaudeThinkingPolicyBetweenToolsOnly:
			return pureClaudeInvalidRequestError(fmt.Sprintf(pureClaudeSonnet55ThinkingRequiredFmt, model))
		case pureClaudeThinkingPolicyAdaptiveOptionalEffortCap:
			if effort := pureClaudeOutputConfigEffort(request.OutputConfig); pureClaudeIsEffortAboveHigh(effort) {
				return pureClaudeInvalidRequestError(fmt.Sprintf(
					"output_config.effort '%s' is not supported when thinking is disabled on this model. Use effort 'high' or below, or enable thinking.",
					effort,
				))
			}
		}
		return nil
	case "between_tools":
		if profile.thinkingPolicy != pureClaudeThinkingPolicyBetweenToolsOnly {
			return pureClaudeInvalidRequestError(pureClaudeBetweenToolsNotSupportedMsg)
		}
		if effort := pureClaudeOutputConfigEffort(request.OutputConfig); pureClaudeIsEffortAboveHigh(effort) {
			return pureClaudeInvalidRequestError(fmt.Sprintf(
				"output_config.effort '%s' is not supported when thinking is between_tools on this model. Use effort 'high' or below, or enable thinking.",
				effort,
			))
		}
		return nil
	default:
		return pureClaudeInvalidRequestError("thinking.type: Input should be 'enabled', 'adaptive' or 'disabled'")
	}

	// Thinking is enabled ("enabled" or "adaptive"): enforce Anthropic's
	// sampling and tool_choice compatibility constraints.
	if request.Temperature != nil && *request.Temperature != 1.0 {
		return pureClaudeInvalidRequestError("`temperature` may only be set to 1 when thinking is enabled.")
	}
	if request.TopK != nil {
		return pureClaudeInvalidRequestError("`top_k` may not be set when thinking is enabled.")
	}
	if request.TopP != nil && (*request.TopP < pureClaudeMinThinkingTopP || *request.TopP > 1.0) {
		return pureClaudeInvalidRequestError("`top_p` must be unset, or set to a value between 0.95 and 1 when thinking is enabled.")
	}
	if kind, _, ok := pureClaudeExtractToolChoice(request.ToolChoice); ok && (kind == "any" || kind == "tool") {
		return pureClaudeInvalidRequestError("Thinking may not be enabled when tool_choice forces tool use.")
	}

	return nil
}
