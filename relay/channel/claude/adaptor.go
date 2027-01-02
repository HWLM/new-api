package claude

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relay/channel"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/gin-gonic/gin"
)

type Adaptor struct {
}

func (a *Adaptor) ConvertGeminiRequest(*gin.Context, *relaycommon.RelayInfo, *dto.GeminiChatRequest) (any, error) {
	//TODO implement me
	return nil, errors.New("not implemented")
}

func (a *Adaptor) ConvertClaudeRequest(c *gin.Context, info *relaycommon.RelayInfo, request *dto.ClaudeRequest) (any, error) {
	if info != nil && info.ChannelSetting.PureClaude {
		kiroCompat := info.ChannelSetting.PureClaudeKiroCompat
		modelName := pureClaudeRequestModelName(request, info)
		// Validate required Anthropic HTTP headers first when an HTTP request is present.
		apiVersion, apiErr := validatePureClaudeHeaders(c)
		if apiErr != nil {
			return nil, apiErr
		}
		// Enforce Anthropic Messages API parameter constraints (including
		// per-model sampling, prefill, and thinking restrictions) before any
		// pure_claude transform or identity instruction mutates the request.
		if apiErr := validatePureClaudeParams(apiVersion, modelName, request); apiErr != nil {
			return nil, apiErr
		}
		// Signature structure guard runs before the pure_claude transforms and the
		// identity instruction; enforce mode stops the request here (never
		// forwarded upstream).
		if apiErr := checkPureClaudeSignatureGuard(c, info, request); apiErr != nil {
			return nil, apiErr
		}
		// A caller asking for a tiny max_tokens on a channel that enforces it gets
		// no extended thinking: Kiro would otherwise spend the upstream budget on
		// thinking (and the pure transform would raise max_tokens to its floor).
		// Send an explicit "disabled" rather than omitting the field: upstream
		// proxies treat an absent switch as "use the model default", which for
		// Kiro-backed models means thinking stays on.
		if kiroCompat && info.ChannelSetting.EnforceMaxTokens {
			if callerMaxTokens := common.GetContextKeyInt(c, constant.ContextKeyCallerMaxTokens); callerMaxTokens > 0 &&
				callerMaxTokens <= info.ChannelSetting.GetEnforceMaxTokensThreshold() {
				request.Thinking = &dto.Thinking{Type: "disabled"}
			}
		}
		// Opus 5.5 defaults to adaptive thinking unless the caller explicitly
		// disabled it, so upstream returns a thinking block with a signature.
		applyPureClaudeDefaultThinking(modelName, request)
		ApplyPureClaudeTransforms(request, kiroCompat)
		applyPureClaudeJSONSchema(c, request, kiroCompat)
		if kiroCompat {
			storePureClaudeStopSequences(c, request)
		}
	}
	// Runs after the structured-output fallback so the identity instruction is
	// always the last system block.
	ApplyPureClaudeIdentityOverride(request, info)
	return request, nil
}

func (a *Adaptor) ConvertAudioRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.AudioRequest) (io.Reader, error) {
	//TODO implement me
	return nil, errors.New("not implemented")
}

func (a *Adaptor) ConvertImageRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.ImageRequest) (any, error) {
	//TODO implement me
	return nil, errors.New("not implemented")
}

func (a *Adaptor) Init(info *relaycommon.RelayInfo) {
}

func (a *Adaptor) GetRequestURL(info *relaycommon.RelayInfo) (string, error) {
	requestURL := fmt.Sprintf("%s/v1/messages", info.ChannelBaseUrl)
	if !shouldAppendClaudeBetaQuery(info) {
		return requestURL, nil
	}

	parsedURL, err := url.Parse(requestURL)
	if err != nil {
		return "", err
	}
	query := parsedURL.Query()
	query.Set("beta", "true")
	parsedURL.RawQuery = query.Encode()
	return parsedURL.String(), nil
}

func shouldAppendClaudeBetaQuery(info *relaycommon.RelayInfo) bool {
	if info == nil {
		return false
	}
	if info.IsClaudeBetaQuery {
		return true
	}
	if info.ChannelOtherSettings.ClaudeBetaQuery {
		return true
	}
	return false
}

func CommonClaudeHeadersOperation(c *gin.Context, req *http.Header, info *relaycommon.RelayInfo) {
	// common headers operation
	anthropicBeta := c.Request.Header.Get("anthropic-beta")
	if anthropicBeta != "" {
		req.Set("anthropic-beta", anthropicBeta)
	}
	model_setting.GetClaudeSettings().WriteHeaders(info.OriginModelName, req)
}

func (a *Adaptor) SetupRequestHeader(c *gin.Context, req *http.Header, info *relaycommon.RelayInfo) error {
	channel.SetupApiRequestHeader(info, c, req)
	req.Set("x-api-key", info.ApiKey)
	anthropicVersion := strings.TrimSpace(c.Request.Header.Get("anthropic-version"))
	if anthropicVersion == "" {
		anthropicVersion = "2023-06-01"
	}
	req.Set("anthropic-version", anthropicVersion)
	CommonClaudeHeadersOperation(c, req, info)
	return nil
}

func (a *Adaptor) ConvertOpenAIRequest(c *gin.Context, info *relaycommon.RelayInfo, request *dto.GeneralOpenAIRequest) (any, error) {
	if request == nil {
		return nil, errors.New("request is nil")
	}
	result, err := relayconvert.ConvertRequest(c, info, types.RelayFormatClaude, request)
	if err != nil {
		return nil, err
	}
	if converted, ok := result.Value.(*dto.ClaudeRequest); ok {
		// Plan simulated prompt-cache BEFORE injecting internal identity_override
		// instructions so the internal prompt does not alter cache hashes or inflate
		// billed tokens, matching the /v1/messages path.
		if info != nil && info.ChannelMeta != nil &&
			info.ChannelSetting.PureClaude && info.ChannelSetting.PureClaudeKiroCompat {
			reqCtx := context.Background()
			if c != nil && c.Request != nil {
				reqCtx = c.Request.Context()
			}
			service.PrepareKiroClaudeCacheForOpenAI(reqCtx, info, converted)
		}
		// OpenAI-format calls converted to Claude reach the same upstream; apply
		// the identity instruction to the final Claude request as well.
		if ApplyPureClaudeIdentityOverride(converted, info) && info != nil && info.KiroClaudeCache != nil {
			info.KiroClaudeCache.IdentityOverrideTokens = PureClaudeIdentityOverrideTokens(info, converted.Model)
		}
	}
	return result.Value, nil
}

func (a *Adaptor) ConvertRerankRequest(c *gin.Context, relayMode int, request dto.RerankRequest) (any, error) {
	return nil, nil
}

func (a *Adaptor) ConvertEmbeddingRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.EmbeddingRequest) (any, error) {
	//TODO implement me
	return nil, errors.New("not implemented")
}

func (a *Adaptor) ConvertOpenAIResponsesRequest(c *gin.Context, info *relaycommon.RelayInfo, request dto.OpenAIResponsesRequest) (any, error) {
	// TODO implement me
	return nil, errors.New("not implemented")
}

func (a *Adaptor) DoRequest(c *gin.Context, info *relaycommon.RelayInfo, requestBody io.Reader) (any, error) {
	return channel.DoApiRequest(a, c, info, requestBody)
}

func (a *Adaptor) DoResponse(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (usage any, err *types.NewAPIError) {
	info.FinalRequestRelayFormat = types.RelayFormatClaude
	// pure_claude channels: strip upstream internal response headers before the
	// response is forwarded to the client. No-op when the switch is off.
	ApplyPureClaudeResponseSanitization(c, resp, info)
	// claude_id_sanitization channels: fill Anthropic-Organization-Id when the
	// response does not carry one (covers both streaming and non-streaming).
	EnsureClaudeOrganizationIDHeader(c, resp, info)
	// Start a fresh identity-override detection state for this response attempt.
	resetPureClaudeIdentityDetector(c, info)
	if info.IsStream {
		return ClaudeStreamHandler(c, resp, info)
	} else {
		return ClaudeHandler(c, resp, info)
	}
}

func (a *Adaptor) GetModelList() []string {
	return ModelList
}

func (a *Adaptor) GetChannelName() string {
	return ChannelName
}
