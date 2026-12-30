package dto

import (
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"

	"github.com/QuantumNous/new-api/relaykit/types"
)

type ChannelSettings struct {
	ForceFormat            bool   `json:"force_format,omitempty"`
	ThinkingToContent      bool   `json:"thinking_to_content,omitempty"`
	Proxy                  string `json:"proxy"`
	PassThroughBodyEnabled bool   `json:"pass_through_body_enabled,omitempty"`
	SystemPrompt           string `json:"system_prompt,omitempty"`
	SystemPromptOverride   bool   `json:"system_prompt_override,omitempty"`
	// PureClaude applies Kiro-shape compatibility transforms to Anthropic-native
	// requests before they reach the upstream: max_tokens floor, thinking mapped
	// to adaptive + output_config.effort, and PDF document blocks flattened to
	// text. Off by default; when off the request is forwarded untouched.
	PureClaude bool `json:"pure_claude,omitempty"`
	// PureClaudeKiroCompat enables the Kiro compatibility extras under PureClaude:
	// forced tool_choice rewrite, local stop_sequences enforcement and
	// thinking-preserving max_tokens truncation. Only effective when PureClaude is
	// also on. Off by default.
	PureClaudeKiroCompat bool `json:"pure_claude_kiro_compat,omitempty"`
	// ClaudeIDSanitization masks the Message ID, Tool Use ID and Request ID in
	// Claude /v1/messages responses with time-ordered RFC 9562 UUIDv7 Base58
	// aliases that match official Claude format and length; tool use IDs are
	// restored automatically before the next request is sent upstream, and
	// Anthropic-Organization-Id is filled with a fresh random UUIDv4 per request
	// when the upstream omits it.
	// Only effective when PureClaude is also on. Off by default.
	ClaudeIDSanitization bool `json:"claude_id_sanitization,omitempty"`
	// ClaudeOrganizationID optionally pins the Anthropic-Organization-Id
	// response header for this channel when the upstream does not supply one.
	// Must be a valid UUID string; when empty or invalid, a fresh random UUIDv4
	// is generated per request instead. Only effective when PureClaude and
	// ClaudeIDSanitization are both on.
	ClaudeOrganizationID string `json:"claude_organization_id,omitempty"`
	// IdentityOverride appends an instruction telling the model to answer
	// identity questions as Claude made by Anthropic, hiding the upstream
	// proxy's own product identity. Only effective when PureClaude is also on.
	// Off by default.
	IdentityOverride bool `json:"identity_override,omitempty"`
	// SignatureGuard checks the signature of thinking blocks echoed back in
	// assistant messages before forwarding. Accepted values: "" / "off" (default,
	// disabled), "observe" (log only), "enforce" (reject malformed signatures with
	// HTTP 400 using the official error message). Only effective when PureClaude
	// is on. Applies to Claude-format requests only; OpenAI-format requests are
	// not checked.
	SignatureGuard string `json:"signature_guard,omitempty"`
	// UseDBClaudeSignature replaces or injects Claude thinking block signatures
	// from claude_signatures when the caller explicitly passes thinking.
	// Works independently of PureClaude for both streaming and non-streaming
	// Claude-format responses. Off by default.
	UseDBClaudeSignature bool `json:"use_db_claude_signature,omitempty"`
	// SaveClaudeSignature asynchronously persists thinking block signatures
	// returned by Claude-series models on this channel into claude_signatures.
	// Works independently of PureClaude for both streaming and non-streaming
	// responses. Off by default.
	SaveClaudeSignature bool `json:"save_claude_signature,omitempty"`
	// EnforceMaxTokens truncates upstream output to the caller's max_tokens on
	// channels that do not respect it. Off by default. Only applies when the
	// caller's max_tokens is at most EnforceMaxTokensThreshold.
	EnforceMaxTokens bool `json:"enforce_max_tokens,omitempty"`
	// EnforceMaxTokensThreshold is the max_tokens ceiling below which truncation
	// applies; requests with a larger max_tokens are left untouched. Default 64.
	EnforceMaxTokensThreshold int `json:"enforce_max_tokens_threshold,omitempty"`
	// TestRouteEnabled redirects "is this the real model" probe requests to
	// TestRouteChannelId instead of this channel. Off by default; works
	// independently of PureClaude.
	TestRouteEnabled bool `json:"test_route_enabled,omitempty"`
	// TestRouteChannelId is the target channel id for redirected test requests. Must
	// be greater than 0 when TestRouteEnabled is on, otherwise the redirect is ignored.
	TestRouteChannelId int `json:"test_route_channel_id,omitempty"`
	// TestRouteFallbackOnError retries once on TestRouteChannelId when a normal
	// request on this channel fails with a fallback-eligible upstream error (5xx,
	// 429, 401/403/408, or channel error), even when RetryTimes == 0 or channel
	// affinity skips regular retries. Only effective when TestRouteEnabled is on
	// and TestRouteChannelId > 0. Off by default.
	TestRouteFallbackOnError bool `json:"test_route_fallback_on_error,omitempty"`
	// TestRouteStripThinkingSignature removes historical assistant thinking and
	// redacted_thinking blocks when a request is redirected to TestRouteChannelId
	// via regex or Jev judge matching, preventing 400 "Invalid signature in
	// thinking block" when the target channel verifies signatures issued by the
	// original channel. Applies only to regex/Jev redirects (not error fallback)
	// and is never applied if the request falls back to the original channel.
	// Off by default.
	TestRouteStripThinkingSignature bool `json:"test_route_strip_thinking_signature,omitempty"`
	// TestRouteRules overrides the built-in test-request detection rules for this
	// channel. Empty string means use the default rules; otherwise it is multi-line
	// rule text (one Go RE2 regexp per line, "#" comments, or minN: multi-condition
	// lines). See relay/channel/claude/pure_claude_test_route.go.
	TestRouteRules string `json:"test_route_rules,omitempty"`
	// TestRouteJudgeEnabled enables invoking the global judge service (Jev) as a
	// fallback check when TestRouteRules does not match. By default only plain
	// chats with <= 4 user turns and no tool history invoke the judge; enable
	// TestRouteJudgeAllTurns to run on every non-tool-result user turn. Only
	// effective when TestRouteEnabled is on, and only allowed when the global
	// judge service URL, API key and model are all configured.
	TestRouteJudgeEnabled bool `json:"test_route_judge_enabled,omitempty"`
	// TestRouteJudgeAllTurns bypasses the <= 4 non-tool user turns eligibility
	// cap so the judge runs on every user turn when regex rules miss (still
	// skips pure tool_result continuation turns with no new user text).
	// Off by default.
	TestRouteJudgeAllTurns bool `json:"test_route_judge_all_turns,omitempty"`
	// TestRouteJudgePrompt is the legacy single judge prompt used to classify
	// whether a request is a test probe when TestRouteJudgeQuestions is empty.
	// Empty string uses the built-in default questions.
	TestRouteJudgePrompt string `json:"test_route_judge_prompt,omitempty"`
	// TestRouteJudgeQuestions defines custom independent yes/no (noul) questions
	// sent to Jev in a single request; the highest noul score across questions is
	// compared against TestRouteJudgeThreshold. Empty slice uses legacy
	// TestRouteJudgePrompt (if non-empty) or the built-in default questions.
	TestRouteJudgeQuestions []TestRouteJudgeQuestion `json:"test_route_judge_questions,omitempty"`
	// TestRouteJudgeThreshold overrides the noul score threshold (0, 1] for the
	// judge service. Zero/unset uses 0.60.
	TestRouteJudgeThreshold float64 `json:"test_route_judge_threshold,omitempty"`
	// HTTPProtocol controls outbound HTTP version negotiation for this channel.
	// Accepted values: "", "auto" (default), "http1".
	HTTPProtocol string `json:"http_protocol,omitempty"`
	// HTTP2ConnectionShards spreads HTTP/2 traffic across N independent transports
	// (1-8). Zero/unset means 1. Ignored when HTTPProtocol is "http1".
	HTTP2ConnectionShards int `json:"http2_connection_shards,omitempty"`
}

// TestRouteJudgeQuestion defines one independent yes/no (noul) question sent to
// the Jev judge service when test-route regex rules do not match.
type TestRouteJudgeQuestion struct {
	ID     string `json:"id,omitempty"`
	Name   string `json:"name,omitempty"`
	Prompt string `json:"prompt"`
}

const (
	HTTPProtocolAuto         = "auto"
	HTTPProtocolHTTP1        = "http1"
	MaxHTTP2ConnectionShards = 8

	// defaultEnforceMaxTokensThreshold is the max_tokens ceiling below which the
	// enforce-max-tokens truncation applies, when the channel leaves the
	// threshold unset (zero).
	defaultEnforceMaxTokensThreshold = 64
)

// GetEnforceMaxTokensThreshold returns the channel's truncation threshold, or
// the default (64) when unset or non-positive.
func (s *ChannelSettings) GetEnforceMaxTokensThreshold() int {
	if s == nil || s.EnforceMaxTokensThreshold <= 0 {
		return defaultEnforceMaxTokensThreshold
	}
	return s.EnforceMaxTokensThreshold
}

// ValidateHTTPTransport validates save-time HTTP transport channel settings.
func (s *ChannelSettings) ValidateHTTPTransport() error {
	if s == nil {
		return nil
	}
	protocol := strings.ToLower(strings.TrimSpace(s.HTTPProtocol))
	switch protocol {
	case "", HTTPProtocolAuto, HTTPProtocolHTTP1:
	default:
		return fmt.Errorf("invalid http_protocol: %s", s.HTTPProtocol)
	}
	if s.HTTP2ConnectionShards < 0 || s.HTTP2ConnectionShards > MaxHTTP2ConnectionShards {
		return fmt.Errorf("invalid http2_connection_shards: %d", s.HTTP2ConnectionShards)
	}
	if protocol == HTTPProtocolHTTP1 && s.HTTP2ConnectionShards > 1 {
		return fmt.Errorf("http2_connection_shards must be 1 when http_protocol is http1")
	}
	return nil
}

type VertexKeyType string

const (
	VertexKeyTypeJSON   VertexKeyType = "json"
	VertexKeyTypeAPIKey VertexKeyType = "api_key"
)

type AwsKeyType string

const (
	AwsKeyTypeAKSK   AwsKeyType = "ak_sk" // 默认
	AwsKeyTypeApiKey AwsKeyType = "api_key"
)

type ChannelOtherSettings struct {
	AzureResponsesVersion                 string                        `json:"azure_responses_version,omitempty"`
	VertexKeyType                         VertexKeyType                 `json:"vertex_key_type,omitempty"` // "json" or "api_key"
	OpenRouterEnterprise                  *bool                         `json:"openrouter_enterprise,omitempty"`
	ClaudeBetaQuery                       bool                          `json:"claude_beta_query,omitempty"`          // Claude 渠道是否强制追加 ?beta=true
	AllowServiceTier                      bool                          `json:"allow_service_tier,omitempty"`         // 是否允许 service_tier 透传（默认过滤以避免额外计费）
	AllowInferenceGeo                     bool                          `json:"allow_inference_geo,omitempty"`        // 是否允许 inference_geo 透传（仅 Claude，默认过滤以满足数据驻留合规
	AllowSpeed                            bool                          `json:"allow_speed,omitempty"`                // 是否允许 speed 透传（仅 Claude，默认过滤以避免意外切换推理速度模式）
	AllowSafetyIdentifier                 bool                          `json:"allow_safety_identifier,omitempty"`    // 是否允许 safety_identifier 透传（默认过滤以保护用户隐私）
	DisableStore                          bool                          `json:"disable_store,omitempty"`              // 是否禁用 store 透传（默认允许透传，禁用后可能导致 Codex 无法使用）
	AllowIncludeObfuscation               bool                          `json:"allow_include_obfuscation,omitempty"`  // 是否允许 stream_options.include_obfuscation 透传（默认过滤以避免关闭流混淆保护）
	DisableTaskPollingSleep               bool                          `json:"disable_task_polling_sleep,omitempty"` // 是否跳过异步任务轮询间隔
	AwsKeyType                            AwsKeyType                    `json:"aws_key_type,omitempty"`
	UpstreamModelUpdateCheckEnabled       bool                          `json:"upstream_model_update_check_enabled,omitempty"`        // 是否检测上游模型更新
	UpstreamModelUpdateAutoSyncEnabled    bool                          `json:"upstream_model_update_auto_sync_enabled,omitempty"`    // 是否自动同步上游模型更新
	UpstreamModelUpdateLastCheckTime      int64                         `json:"upstream_model_update_last_check_time,omitempty"`      // 上次检测时间
	UpstreamModelUpdateLastDetectedModels []string                      `json:"upstream_model_update_last_detected_models,omitempty"` // 上次检测到的可加入模型
	UpstreamModelUpdateLastRemovedModels  []string                      `json:"upstream_model_update_last_removed_models,omitempty"`  // 上次检测到的可删除模型
	UpstreamModelUpdateIgnoredModels      []string                      `json:"upstream_model_update_ignored_models,omitempty"`       // 手动忽略的模型
	AdvancedCustom                        *AdvancedCustomConfig         `json:"advanced_custom,omitempty"`
	AssetBaseUrl                          string                        `json:"asset_base_url,omitempty"`
	SeedanceV3Routes                      *SeedanceV3Routes             `json:"seedance_v3_routes,omitempty"`
	VideoRequestFormatByModel             map[string]VideoRequestFormat `json:"video_request_format_by_model,omitempty"`
}

type VideoRequestFormat string

const (
	VideoRequestFormatOpenAI     VideoRequestFormat = "openai"
	VideoRequestFormatSeedanceV3 VideoRequestFormat = "seedance_v3"
)

func (s ChannelOtherSettings) ResolveVideoRequestFormat(modelName string) VideoRequestFormat {
	if len(s.VideoRequestFormatByModel) == 0 {
		return ""
	}
	if format, ok := s.VideoRequestFormatByModel[strings.TrimSpace(modelName)]; ok {
		return format
	}
	return s.VideoRequestFormatByModel["*"]
}

func (s ChannelOtherSettings) ValidateVideoRequestFormats() error {
	for modelName, format := range s.VideoRequestFormatByModel {
		if strings.TrimSpace(modelName) == "" {
			return fmt.Errorf("video_request_format_by_model contains an empty model name")
		}
		switch format {
		case VideoRequestFormatOpenAI, VideoRequestFormatSeedanceV3:
		default:
			return fmt.Errorf("video_request_format_by_model.%s is invalid: %s", modelName, format)
		}
	}
	return nil
}

type SeedanceV3Routes struct {
	AssetCreate *SeedanceV3Route `json:"asset_create,omitempty"`
	AssetGet    *SeedanceV3Route `json:"asset_get,omitempty"`
	TaskCreate  *SeedanceV3Route `json:"task_create,omitempty"`
	TaskGet     *SeedanceV3Route `json:"task_get,omitempty"`
}

type SeedanceV3Route struct {
	Method          string         `json:"method,omitempty"`
	Target          string         `json:"target,omitempty"`
	Parameters      map[string]any `json:"parameters,omitempty"`
	ResponseMapping map[string]any `json:"response_mapping,omitempty"`
}

func (r *SeedanceV3Route) IsConfigured() bool {
	return r != nil && strings.TrimSpace(r.Target) != ""
}

func (c *SeedanceV3Routes) Validate() error {
	if c == nil {
		return nil
	}
	routes := []struct {
		name  string
		route *SeedanceV3Route
	}{
		{name: "asset_create", route: c.AssetCreate},
		{name: "asset_get", route: c.AssetGet},
		{name: "task_create", route: c.TaskCreate},
		{name: "task_get", route: c.TaskGet},
	}
	for _, item := range routes {
		if item.route == nil {
			continue
		}
		target := strings.TrimSpace(item.route.Target)
		method := strings.ToUpper(strings.TrimSpace(item.route.Method))
		if target == "" {
			return fmt.Errorf("seedance_v3_routes.%s.target is required", item.name)
		}
		if !IsSeedanceV3RouteMethodAllowed(method) {
			return fmt.Errorf("seedance_v3_routes.%s.method is invalid: %s", item.name, item.route.Method)
		}
		if err := validateSeedanceV3Target(item.name, target); err != nil {
			return err
		}
		if item.name == "task_get" && (method == "" || method == "GET") &&
			!strings.Contains(target, "{task_id}") && !seedanceV3ParametersContainTaskID(item.route.Parameters) {
			return fmt.Errorf("seedance_v3_routes.task_get target or parameters must contain {task_id} for GET")
		}
	}
	return nil
}

func seedanceV3ParametersContainTaskID(parameters map[string]any) bool {
	for _, value := range parameters {
		if seedanceV3ParameterContainsTaskID(value) {
			return true
		}
	}
	return false
}

func seedanceV3ParameterContainsTaskID(value any) bool {
	switch typed := value.(type) {
	case string:
		return strings.Contains(typed, "{task_id}")
	case map[string]any:
		return seedanceV3ParametersContainTaskID(typed)
	case []any:
		for _, item := range typed {
			if seedanceV3ParameterContainsTaskID(item) {
				return true
			}
		}
	}
	return false
}

func IsSeedanceV3RouteMethodAllowed(method string) bool {
	switch strings.ToUpper(strings.TrimSpace(method)) {
	case "", "GET", "POST", "PUT", "PATCH":
		return true
	default:
		return false
	}
}

func validateSeedanceV3Target(name, target string) error {
	if strings.HasPrefix(target, "/") {
		if strings.HasPrefix(target, "//") {
			return fmt.Errorf("seedance_v3_routes.%s.target must be a full URL or a path starting with /", name)
		}
		return nil
	}
	parsedURL, err := url.Parse(strings.ReplaceAll(target, "{task_id}", "task-id"))
	if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
		return fmt.Errorf("seedance_v3_routes.%s.target must be a full URL or a path starting with /", name)
	}
	if !strings.EqualFold(parsedURL.Scheme, "http") && !strings.EqualFold(parsedURL.Scheme, "https") {
		return fmt.Errorf("seedance_v3_routes.%s.target must use http or https", name)
	}
	return nil
}

func (s *ChannelOtherSettings) IsOpenRouterEnterprise() bool {
	if s == nil || s.OpenRouterEnterprise == nil {
		return false
	}
	return *s.OpenRouterEnterprise
}

const (
	advancedCustomConverterNone                        = "none"
	advancedCustomConverterClaudeMessagesToOpenAIChat  = "anthropic_messages_to_openai_chat_completions"
	advancedCustomConverterOpenAIChatToClaudeMessages  = "openai_chat_completions_to_anthropic_messages"
	advancedCustomConverterOpenAIChatToOpenAIResponses = "openai_chat_completions_to_openai_responses"
	advancedCustomConverterOpenAIResponsesToOpenAIChat = "openai_responses_to_openai_chat_completions"
	advancedCustomConverterOpenAIResponsesToGemini     = "openai_responses_to_gemini_generate_content"
	advancedCustomConverterGeminiContentToOpenAIChat   = "gemini_generate_content_to_openai_chat_completions"
	advancedCustomConverterOpenAIChatToGeminiContent   = "openai_chat_completions_to_gemini_generate_content"
)

const (
	AdvancedCustomAuthTypeNone   = "none"
	AdvancedCustomAuthTypeHeader = "header"
	AdvancedCustomAuthTypeQuery  = "query"
)

type AdvancedCustomConfig struct {
	Routes []AdvancedCustomRoute `json:"advanced_routes,omitempty"`
}

type AdvancedCustomRoute struct {
	IncomingPath string                   `json:"incoming_path,omitempty"`
	UpstreamPath string                   `json:"upstream_path,omitempty"`
	Converter    string                   `json:"converter,omitempty"`
	Models       []string                 `json:"models,omitempty"`
	Auth         *AdvancedCustomRouteAuth `json:"auth,omitempty"`
}

type AdvancedCustomRouteAuth struct {
	Type  string `json:"type,omitempty"`
	Name  string `json:"name,omitempty"`
	Value string `json:"value,omitempty"`
}

const (
	advancedCustomModelPlaceholder = "{model}"
	advancedCustomModelRegexPrefix = "re:"
)

const (
	advancedCustomEndpointPathOpenAIChat             = "/v1/chat/completions"
	advancedCustomEndpointPathOpenAIResponses        = "/v1/responses"
	advancedCustomEndpointPathOpenAIResponsesCompact = "/v1/responses/compact"
	advancedCustomEndpointPathOpenAIAlphaSearch      = "/v1/alpha/search"
	advancedCustomEndpointPathClaudeMessages         = "/v1/messages"
	advancedCustomEndpointPathJinaRerank             = "/v1/rerank"
	advancedCustomEndpointPathImageGeneration        = "/v1/images/generations"
	advancedCustomEndpointPathEmbeddings             = "/v1/embeddings"
)

// AdvancedCustomModelListPath identifies the optional OpenAI Models discovery route.
const AdvancedCustomModelListPath = "/v1/models"

// MatchPath returns the first route whose IncomingPath matches requestPath.
// Matching mirrors the relay adaptor: exact match, {model} placeholder, and
// :generateContent <-> :streamGenerateContent equivalence.
func (c *AdvancedCustomConfig) MatchPath(requestPath string) (AdvancedCustomRoute, bool) {
	if c == nil {
		return AdvancedCustomRoute{}, false
	}
	for _, route := range c.Routes {
		if matchAdvancedCustomIncomingPath(strings.TrimSpace(route.IncomingPath), requestPath) {
			return route, true
		}
	}
	return AdvancedCustomRoute{}, false
}

// MatchPathForModel returns the first route whose IncomingPath and Models match.
// An empty Models list is a catch-all fallback for that incoming path.
func (c *AdvancedCustomConfig) MatchPathForModel(requestPath string, model string) (AdvancedCustomRoute, bool) {
	if c == nil {
		return AdvancedCustomRoute{}, false
	}
	model = strings.TrimSpace(model)
	for _, route := range c.Routes {
		if matchAdvancedCustomIncomingPath(strings.TrimSpace(route.IncomingPath), requestPath) &&
			matchAdvancedCustomRouteModel(route.Models, model) {
			return route, true
		}
	}
	return AdvancedCustomRoute{}, false
}

// ModelListRoute returns the explicitly configured OpenAI Models discovery route.
// Template routes that merely happen to match /v1/models are not discovery routes.
func (c *AdvancedCustomConfig) ModelListRoute() (AdvancedCustomRoute, bool) {
	if c == nil {
		return AdvancedCustomRoute{}, false
	}
	for _, route := range c.Routes {
		if strings.TrimSpace(route.IncomingPath) == AdvancedCustomModelListPath {
			return route, true
		}
	}
	return AdvancedCustomRoute{}, false
}

// SupportsPath reports whether any route matches requestPath.
func (c *AdvancedCustomConfig) SupportsPath(requestPath string) bool {
	_, ok := c.MatchPath(requestPath)
	return ok
}

// SupportsPathForModel reports whether any route matches requestPath and model.
func (c *AdvancedCustomConfig) SupportsPathForModel(requestPath string, model string) bool {
	_, ok := c.MatchPathForModel(requestPath, model)
	return ok
}

func (c *AdvancedCustomConfig) SupportedEndpointTypesForModel(model string) []types.EndpointType {
	if c == nil {
		return nil
	}
	model = strings.TrimSpace(model)
	endpoints := make([]types.EndpointType, 0, len(c.Routes))
	seen := make(map[types.EndpointType]struct{}, len(c.Routes))
	for _, route := range c.Routes {
		if !matchAdvancedCustomRouteModel(route.Models, model) {
			continue
		}
		endpointType, ok := advancedCustomEndpointTypeFromIncomingPath(strings.TrimSpace(route.IncomingPath))
		if !ok {
			continue
		}
		if _, exists := seen[endpointType]; exists {
			continue
		}
		seen[endpointType] = struct{}{}
		endpoints = append(endpoints, endpointType)
	}
	return endpoints
}

func advancedCustomEndpointTypeFromIncomingPath(incomingPath string) (types.EndpointType, bool) {
	switch incomingPath {
	case advancedCustomEndpointPathOpenAIChat:
		return types.EndpointTypeOpenAI, true
	case advancedCustomEndpointPathOpenAIResponses:
		return types.EndpointTypeOpenAIResponse, true
	case advancedCustomEndpointPathOpenAIResponsesCompact:
		return types.EndpointTypeOpenAIResponseCompact, true
	case advancedCustomEndpointPathOpenAIAlphaSearch:
		return types.EndpointTypeOpenAIAlphaSearch, true
	case advancedCustomEndpointPathClaudeMessages:
		return types.EndpointTypeAnthropic, true
	case advancedCustomEndpointPathJinaRerank:
		return types.EndpointTypeJinaRerank, true
	case advancedCustomEndpointPathImageGeneration:
		return types.EndpointTypeImageGeneration, true
	case advancedCustomEndpointPathEmbeddings:
		return types.EndpointTypeEmbeddings, true
	default:
		if isAdvancedCustomGeminiIncomingPath(incomingPath) {
			return types.EndpointTypeGemini, true
		}
		return "", false
	}
}

func isAdvancedCustomGeminiIncomingPath(incomingPath string) bool {
	if !strings.HasPrefix(incomingPath, "/v1beta/models/") {
		return false
	}
	return strings.Contains(incomingPath, ":generateContent") || strings.Contains(incomingPath, ":streamGenerateContent")
}

func matchAdvancedCustomRouteModel(models []string, model string) bool {
	normalizedModels := normalizeAdvancedCustomRouteModels(models)
	if len(normalizedModels) == 0 {
		return true
	}
	for _, allowedModel := range normalizedModels {
		if matchAdvancedCustomRouteModelRule(allowedModel, model) {
			return true
		}
	}
	return false
}

// advancedCustomModelRegexCache caches compiled route model patterns. Route model
// matching runs on the request hot path (distributor affinity, ability filtering,
// channel cache filtering, adaptor resolve), so patterns must not be recompiled per
// request. Invalid patterns are cached as nil to avoid recompiling them as well.
var advancedCustomModelRegexCache sync.Map // pattern string -> *regexp.Regexp (nil when invalid)

func compileAdvancedCustomModelRegex(pattern string) *regexp.Regexp {
	if cached, ok := advancedCustomModelRegexCache.Load(pattern); ok {
		re, _ := cached.(*regexp.Regexp)
		return re
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		re = nil
	}
	advancedCustomModelRegexCache.Store(pattern, re)
	return re
}

func matchAdvancedCustomRouteModelRule(rule string, model string) bool {
	if !strings.HasPrefix(rule, advancedCustomModelRegexPrefix) {
		return rule == model
	}
	pattern := strings.TrimPrefix(rule, advancedCustomModelRegexPrefix)
	if pattern == "" {
		return false
	}
	re := compileAdvancedCustomModelRegex(pattern)
	return re != nil && re.MatchString(model)
}

func matchAdvancedCustomIncomingPath(configuredPath string, requestPath string) bool {
	if matchAdvancedCustomIncomingPathTemplate(configuredPath, requestPath) {
		return true
	}
	if strings.Contains(configuredPath, ":generateContent") {
		streamPath := strings.Replace(configuredPath, ":generateContent", ":streamGenerateContent", 1)
		return matchAdvancedCustomIncomingPathTemplate(streamPath, requestPath)
	}
	return false
}

func matchAdvancedCustomIncomingPathTemplate(configuredPath string, requestPath string) bool {
	if !strings.Contains(configuredPath, advancedCustomModelPlaceholder) {
		return configuredPath == requestPath
	}

	parts := strings.Split(configuredPath, advancedCustomModelPlaceholder)
	if len(parts) != 2 {
		return false
	}
	if !strings.HasPrefix(requestPath, parts[0]) || !strings.HasSuffix(requestPath, parts[1]) {
		return false
	}

	model := strings.TrimSuffix(strings.TrimPrefix(requestPath, parts[0]), parts[1])
	return model != "" && !strings.Contains(model, "/")
}

func IsAdvancedCustomConverterAllowed(converter string) bool {
	switch converter {
	case advancedCustomConverterNone,
		advancedCustomConverterClaudeMessagesToOpenAIChat,
		advancedCustomConverterOpenAIChatToClaudeMessages,
		advancedCustomConverterOpenAIChatToOpenAIResponses,
		advancedCustomConverterOpenAIResponsesToOpenAIChat,
		advancedCustomConverterOpenAIResponsesToGemini,
		advancedCustomConverterGeminiContentToOpenAIChat,
		advancedCustomConverterOpenAIChatToGeminiContent:
		return true
	default:
		return false
	}
}

func (c *AdvancedCustomConfig) Validate() error {
	if c == nil {
		return fmt.Errorf("advanced_custom is required")
	}
	if len(c.Routes) == 0 {
		return fmt.Errorf("advanced_custom requires at least one route")
	}

	paths := make(map[string]*advancedCustomPathModelState, len(c.Routes))
	modelListRouteIndex := -1
	for i := range c.Routes {
		route := c.Routes[i]
		route.IncomingPath = strings.TrimSpace(route.IncomingPath)
		upstreamPath := strings.TrimSpace(route.UpstreamPath)
		route.Converter = strings.TrimSpace(route.Converter)
		if route.Converter == "" {
			route.Converter = advancedCustomConverterNone
		}

		if route.IncomingPath == "" {
			return fmt.Errorf("advanced_custom.advanced_routes[%d].incoming_path is required", i)
		}
		if !strings.HasPrefix(route.IncomingPath, "/") {
			return fmt.Errorf("advanced_custom.advanced_routes[%d].incoming_path must start with /", i)
		}
		if strings.Contains(route.IncomingPath, "?") {
			return fmt.Errorf("advanced_custom.advanced_routes[%d].incoming_path must not include query", i)
		}
		if route.IncomingPath == AdvancedCustomModelListPath {
			if modelListRouteIndex >= 0 {
				return fmt.Errorf("advanced_custom.advanced_routes[%d] duplicates the /v1/models route at advanced_routes[%d]", i, modelListRouteIndex)
			}
			modelListRouteIndex = i
			if len(normalizeAdvancedCustomRouteModels(route.Models)) > 0 {
				return fmt.Errorf("advanced_custom.advanced_routes[%d].models must be empty for /v1/models", i)
			}
			if route.Converter != advancedCustomConverterNone {
				return fmt.Errorf("advanced_custom.advanced_routes[%d].converter must be none for /v1/models", i)
			}
			if strings.Contains(upstreamPath, advancedCustomModelPlaceholder) {
				return fmt.Errorf("advanced_custom.advanced_routes[%d].upstream_path must not contain %s for /v1/models", i, advancedCustomModelPlaceholder)
			}
		}
		if err := validateAdvancedCustomRouteModels(i, route.IncomingPath, route.Models, paths); err != nil {
			return err
		}

		if upstreamPath == "" {
			return fmt.Errorf("advanced_custom.advanced_routes[%d].upstream_path is required", i)
		}
		if err := validateAdvancedCustomUpstreamTarget(i, upstreamPath); err != nil {
			return err
		}

		if !IsAdvancedCustomConverterAllowed(route.Converter) {
			return fmt.Errorf("advanced_custom.advanced_routes[%d].converter is not registered: %s", i, route.Converter)
		}
		if err := validateAdvancedCustomConverterPath(i, route.IncomingPath, route.Converter); err != nil {
			return err
		}
		if err := validateAdvancedCustomRouteAuth(i, route.Auth); err != nil {
			return err
		}
	}

	return nil
}

type advancedCustomPathModelState struct {
	catchAllIndex int
	modelIndexes  map[string]int
}

func validateAdvancedCustomRouteModels(index int, incomingPath string, models []string, paths map[string]*advancedCustomPathModelState) error {
	state := paths[incomingPath]
	if state == nil {
		state = &advancedCustomPathModelState{
			catchAllIndex: -1,
			modelIndexes:  make(map[string]int),
		}
		paths[incomingPath] = state
	}

	normalizedModels := normalizeAdvancedCustomRouteModels(models)
	if len(normalizedModels) == 0 {
		if state.catchAllIndex >= 0 {
			return fmt.Errorf("advanced_custom.advanced_routes[%d].models catch-all already exists for incoming_path: %s", index, incomingPath)
		}
		state.catchAllIndex = index
		return nil
	}

	if state.catchAllIndex >= 0 {
		return fmt.Errorf("advanced_custom.advanced_routes[%d].models catch-all route must be last for incoming_path: %s", index, incomingPath)
	}

	seenInRoute := make(map[string]struct{}, len(normalizedModels))
	for _, model := range normalizedModels {
		if err := validateAdvancedCustomRouteModelRule(index, incomingPath, model); err != nil {
			return err
		}
		if _, exists := seenInRoute[model]; exists {
			return fmt.Errorf("advanced_custom.advanced_routes[%d].models contains duplicate model for incoming_path %s: %s", index, incomingPath, model)
		}
		seenInRoute[model] = struct{}{}
		if existingIndex, exists := state.modelIndexes[model]; exists {
			return fmt.Errorf("advanced_custom.advanced_routes[%d].models overlaps with advanced_routes[%d] for incoming_path %s: %s", index, existingIndex, incomingPath, model)
		}
		state.modelIndexes[model] = index
	}
	return nil
}

func validateAdvancedCustomRouteModelRule(index int, incomingPath string, model string) error {
	if !strings.HasPrefix(model, advancedCustomModelRegexPrefix) {
		return nil
	}
	pattern := strings.TrimPrefix(model, advancedCustomModelRegexPrefix)
	if pattern == "" {
		return fmt.Errorf("advanced_custom.advanced_routes[%d].models regex is empty for incoming_path %s: %s", index, incomingPath, model)
	}
	if _, err := regexp.Compile(pattern); err != nil {
		return fmt.Errorf("advanced_custom.advanced_routes[%d].models regex is invalid for incoming_path %s: %s", index, incomingPath, model)
	}
	return nil
}

func normalizeAdvancedCustomRouteModels(models []string) []string {
	if len(models) == 0 {
		return nil
	}
	normalized := make([]string, 0, len(models))
	for _, model := range models {
		model = strings.TrimSpace(model)
		if model != "" {
			normalized = append(normalized, model)
		}
	}
	return normalized
}

func validateAdvancedCustomUpstreamTarget(index int, upstreamPath string) error {
	if strings.HasPrefix(upstreamPath, "/") {
		if strings.HasPrefix(upstreamPath, "//") {
			return fmt.Errorf("advanced_custom.advanced_routes[%d].upstream_path must be a full URL or a path starting with /", index)
		}
		return nil
	}

	parsedURL, err := url.Parse(upstreamPath)
	if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
		return fmt.Errorf("advanced_custom.advanced_routes[%d].upstream_path must be a full URL or a path starting with /", index)
	}
	if !strings.EqualFold(parsedURL.Scheme, "http") && !strings.EqualFold(parsedURL.Scheme, "https") {
		return fmt.Errorf("advanced_custom.advanced_routes[%d].upstream_path must use http or https", index)
	}
	return nil
}

func validateAdvancedCustomConverterPath(index int, incomingPath string, converter string) error {
	if incomingPath == advancedCustomEndpointPathOpenAIAlphaSearch {
		if converter == advancedCustomConverterNone {
			return nil
		}
		return fmt.Errorf("advanced_custom.advanced_routes[%d].converter does not match incoming_path: %s", index, converter)
	}
	switch converter {
	case advancedCustomConverterNone:
		return nil
	case advancedCustomConverterClaudeMessagesToOpenAIChat:
		if incomingPath == "/v1/messages" {
			return nil
		}
	case advancedCustomConverterOpenAIChatToClaudeMessages,
		advancedCustomConverterOpenAIChatToOpenAIResponses,
		advancedCustomConverterOpenAIChatToGeminiContent:
		if incomingPath == "/v1/chat/completions" {
			return nil
		}
	case advancedCustomConverterOpenAIResponsesToOpenAIChat:
		if incomingPath == "/v1/responses" {
			return nil
		}
	case advancedCustomConverterOpenAIResponsesToGemini:
		if incomingPath == "/v1/responses" {
			return nil
		}
	case advancedCustomConverterGeminiContentToOpenAIChat:
		if strings.Contains(incomingPath, ":generateContent") || strings.Contains(incomingPath, ":streamGenerateContent") {
			return nil
		}
	}
	return fmt.Errorf("advanced_custom.advanced_routes[%d].converter does not match incoming_path: %s", index, converter)
}

func validateAdvancedCustomRouteAuth(index int, auth *AdvancedCustomRouteAuth) error {
	if auth == nil {
		return nil
	}
	authType := strings.TrimSpace(auth.Type)
	switch authType {
	case AdvancedCustomAuthTypeNone:
		return nil
	case AdvancedCustomAuthTypeHeader, AdvancedCustomAuthTypeQuery:
		if strings.TrimSpace(auth.Name) == "" {
			return fmt.Errorf("advanced_custom.advanced_routes[%d].auth.name is required", index)
		}
		if strings.TrimSpace(auth.Value) == "" {
			return fmt.Errorf("advanced_custom.advanced_routes[%d].auth.value is required", index)
		}
		return nil
	default:
		return fmt.Errorf("advanced_custom.advanced_routes[%d].auth.type is invalid: %s", index, auth.Type)
	}
}
