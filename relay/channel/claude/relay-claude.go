package claude

import (
	"io"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/relayconvert"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/model_setting"

	"github.com/gin-gonic/gin"
)

func stopReasonClaude2OpenAI(reason string) string {
	return relayconvert.StopReasonClaudeToOpenAI(reason)
}

const (
	// claudeRefusalNoOutputExemptReason is written to ContextKeyBillingExemptReason when a refusal
	// fired before any output was generated. Anthropic does not bill such requests even though
	// usage still reports input tokens, so new-api must not charge the user for them either.
	claudeRefusalNoOutputExemptReason = "claude_refusal_no_output"
	// claudeStreamContentBlockSeenKey records that at least one content block was streamed,
	// i.e. the upstream produced output before the message ended.
	claudeStreamContentBlockSeenKey = "claude_stream_content_block_seen"
)

func maybeMarkClaudeRefusal(c *gin.Context, stopReason string, hasContent bool, usage *dto.ClaudeUsage) {
	if c == nil || !strings.EqualFold(stopReason, "refusal") {
		return
	}
	common.SetContextKey(c, constant.ContextKeyAdminRejectReason, "claude_stop_reason=refusal")
	if !model_setting.GetGlobalSettings().RefusalNoOutputFree {
		return
	}
	if hasContent || usage == nil || usage.OutputTokens != 0 {
		return
	}
	common.SetContextKey(c, constant.ContextKeyBillingExemptReason, claudeRefusalNoOutputExemptReason)
}

func StreamResponseClaude2OpenAI(claudeResponse *dto.ClaudeResponse) *dto.ChatCompletionsStreamResponse {
	return relayconvert.StreamResponseClaude2OpenAI(claudeResponse)
}

func ResponseClaude2OpenAI(claudeResponse *dto.ClaudeResponse) *dto.OpenAITextResponse {
	return relayconvert.ResponseClaude2OpenAI(claudeResponse)
}

type ClaudeResponseInfo = relayconvert.ClaudeResponseInfo

func cacheCreationTokensForOpenAIUsage(usage *dto.Usage) int {
	if usage == nil {
		return 0
	}
	openAIUsage := relayconvert.UsageFromClaudeUsage(usage)
	if openAIUsage == nil {
		return 0
	}
	return openAIUsage.PromptTokens - usage.PromptTokens - usage.PromptTokensDetails.CachedTokens
}

func buildOpenAIStyleUsageFromClaudeUsage(usage *dto.Usage) dto.Usage {
	mapped := relayconvert.UsageFromClaudeUsage(usage)
	if mapped == nil {
		return dto.Usage{}
	}
	return *mapped
}

func buildMessageDeltaPatchUsage(claudeResponse *dto.ClaudeResponse, claudeInfo *ClaudeResponseInfo) *dto.ClaudeUsage {
	return relayconvert.BuildMessageDeltaPatchUsage(claudeResponse, claudeInfo)
}

func shouldSkipClaudeMessageDeltaUsagePatch(info *relaycommon.RelayInfo) bool {
	if model_setting.GetGlobalSettings().PassThroughRequestEnabled {
		return true
	}
	if info == nil {
		return false
	}
	return info.ChannelSetting.PassThroughBodyEnabled
}

func patchClaudeMessageDeltaUsageData(data string, usage *dto.ClaudeUsage) string {
	return relayconvert.PatchClaudeMessageDeltaUsageData(data, usage)
}

func FormatClaudeResponseInfo(claudeResponse *dto.ClaudeResponse, oaiResponse *dto.ChatCompletionsStreamResponse, claudeInfo *ClaudeResponseInfo) bool {
	return relayconvert.FormatClaudeResponseInfo(claudeResponse, oaiResponse, claudeInfo)
}

func HandleStreamResponseData(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, data string) *types.NewAPIError {
	var claudeResponse dto.ClaudeResponse
	err := common.UnmarshalJsonStr(data, &claudeResponse)
	if err != nil {
		common.SysLog("error unmarshalling stream response: " + err.Error())
		return types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	if claudeError := claudeResponse.GetClaudeError(); claudeError != nil && claudeError.Type != "" {
		return types.WithClaudeError(*claudeError, http.StatusInternalServerError)
	}
	captureClaudeSignatureStreamEvent(c, info, &claudeResponse)
	detectPureClaudeIdentityInStreamEvent(c, info, &claudeResponse)
	if kiroClaudeIdentityRewriteEnabled(info) {
		if apiErr := applyKiroClaudeIdentityStreamEvent(c, info, claudeInfo, &claudeResponse, &data); apiErr != nil {
			return apiErr
		}
		if kiroIdentityStreamTerminated(c) {
			return nil
		}
		if claudeResponse.Type == "content_block_delta" && claudeResponse.Delta != nil &&
			claudeResponse.Delta.Type == "text_delta" && claudeResponse.Delta.Text != nil &&
			*claudeResponse.Delta.Text == "" {
			return nil
		}
	}
	if claudeResponse.Type == "content_block_start" {
		c.Set(claudeStreamContentBlockSeenKey, true)
	}
	streamHasContent := c.GetBool(claudeStreamContentBlockSeenKey)
	if claudeResponse.StopReason != "" {
		maybeMarkClaudeRefusal(c, claudeResponse.StopReason, streamHasContent, claudeResponse.Usage)
	}
	if claudeResponse.Delta != nil && claudeResponse.Delta.StopReason != nil {
		maybeMarkClaudeRefusal(c, *claudeResponse.Delta.StopReason, streamHasContent, claudeResponse.Usage)
	}
	if info.RelayFormat == types.RelayFormatClaude {
		var skip bool
		data, skip = applyClaudeDBSignatureStreamEvent(c, info, &claudeResponse, data)
		if skip {
			return nil
		}
	}
	if info.RelayFormat == types.RelayFormatClaude && pureClaudeStopSequenceStreamStep(c, info, claudeInfo, &claudeResponse) {
		// Local stop_sequences enforcement either consumed the text delta or
		// emitted its terminal events (and marked the context so the stream
		// scanner stops reading upstream).
		return nil
	}
	if info.RelayFormat == types.RelayFormatClaude && enforceStreamStep(c, info, claudeInfo, &claudeResponse) {
		// Truncation emitted its terminal events (and marked the context so the
		// stream scanner stops reading upstream). Skip normal forwarding.
		return nil
	}
	if info.RelayFormat == types.RelayFormatClaude {
		kiroCacheApplied := false
		if kiroClaudeCacheEnrichmentActive(info) {
			switch claudeResponse.Type {
			case "message_start":
				if claudeResponse.Message != nil && claudeResponse.Message.Usage != nil {
					kiroCacheApplied = service.EnrichKiroClaudeUsage(info, claudeResponse.Message.Usage)
				}
			case "message_delta":
				if claudeResponse.Usage != nil {
					kiroCacheApplied = service.EnrichKiroClaudeUsage(info, claudeResponse.Usage)
				}
			}
		}
		FormatClaudeResponseInfo(&claudeResponse, nil, claudeInfo)

		if claudeResponse.Type == "message_start" {
			// message_start, 获取usage
			if claudeResponse.Message != nil {
				info.UpstreamModelName = claudeResponse.Message.Model
			}
		} else if claudeResponse.Type == "message_delta" {
			// 确保 message_delta 的 usage 包含完整的 input_tokens 和 cache 相关字段
			// 解决 AWS Bedrock 等上游返回的 message_delta 缺少这些字段的问题
			if !shouldSkipClaudeMessageDeltaUsagePatch(info) {
				data = patchClaudeMessageDeltaUsageData(data, buildMessageDeltaPatchUsage(&claudeResponse, claudeInfo))
			}
		}
		countClaudeStreamBillableTools(c, info, &claudeResponse)
		data = SanitizeClaudeStreamEventData(c, info, data)
		if kiroClaudeCacheEnrichmentActive(info) {
			switch claudeResponse.Type {
			case "message_start":
				if claudeResponse.Message != nil && claudeResponse.Message.Usage != nil {
					data = patchKiroClaudeUsageJSON(data, claudeResponse.Message.Usage, "message.usage", kiroClaudeUsagePatchOptions{
						IncludeCache:   kiroCacheApplied,
						IncludeService: true,
					})
				}
			case "message_delta":
				if claudeResponse.Usage != nil {
					data = patchKiroClaudeUsageJSON(data, claudeResponse.Usage, "usage", kiroClaudeUsagePatchOptions{
						IncludeCache: kiroCacheApplied,
					})
				}
			}
		}
		data = stripPureClaudePrivateUsageFields(info, data)
		helper.ClaudeChunkData(c, claudeResponse, data)
	} else if info.RelayFormat == types.RelayFormatOpenAI {
		if enforceStreamStepOpenAI(c, info, claudeInfo, &claudeResponse) {
			// Truncation emitted the truncated content chunk + finish chunk (and
			// marked the context so the scanner stops reading upstream).
			return nil
		}
		if kiroClaudeCacheEnrichmentActive(info) {
			switch claudeResponse.Type {
			case "message_start":
				if claudeResponse.Message != nil && claudeResponse.Message.Usage != nil {
					service.EnrichKiroClaudeUsage(info, claudeResponse.Message.Usage)
				}
			case "message_delta":
				if claudeResponse.Usage != nil {
					service.EnrichKiroClaudeUsage(info, claudeResponse.Usage)
				}
			}
		}
		response := StreamResponseClaude2OpenAI(&claudeResponse)

		if !FormatClaudeResponseInfo(&claudeResponse, response, claudeInfo) {
			return nil
		}

		countClaudeStreamBillableTools(c, info, &claudeResponse)

		err = helper.ObjectData(c, response)
		if err != nil {
			logger.LogError(c, "send_stream_response_failed: "+err.Error())
		}
	}
	return nil
}

func countClaudeStreamBillableTools(c *gin.Context, info *relaycommon.RelayInfo, claudeResponse *dto.ClaudeResponse) {
	if claudeResponse == nil {
		return
	}
	if claudeResponse.Type == "content_block_start" &&
		claudeResponse.ContentBlock != nil &&
		claudeResponse.ContentBlock.Type == "tool_use" {
		info.CountBillableToolCall(dto.BuildInCallToolUse, claudeResponse.ContentBlock.Name)
	}
	if claudeResponse.Type == "message_delta" &&
		claudeResponse.Usage != nil &&
		claudeResponse.Usage.ServerToolUse != nil &&
		claudeResponse.Usage.ServerToolUse.WebSearchRequests > 0 {
		c.Set("claude_web_search_requests", claudeResponse.Usage.ServerToolUse.WebSearchRequests)
	}
}

func HandleStreamFinalResponse(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo) {
	flushKiroClaudeIdentityStreamPending(c, info, claudeInfo)
	flushClaudeSignatureStreamAccumulator(c, info)
	if claudeInfo.Usage.PromptTokens == 0 {
		//上游出错
	}
	if claudeInfo.Usage.CompletionTokens == 0 || !claudeInfo.Done {
		if common.DebugEnabled {
			common.SysLog("claude response usage is not complete, maybe upstream error")
		}
		// 只补缺失字段，不整份覆盖——保留 message_start 已拿到的 cache 字段
		fallback := service.ResponseText2Usage(c, claudeInfo.ResponseText.String(), info.UpstreamModelName, info.GetEstimatePromptTokens())
		if claudeInfo.Usage.CompletionTokens == 0 ||
			(!claudeInfo.Done && fallback.CompletionTokens > claudeInfo.Usage.CompletionTokens) {
			claudeInfo.Usage.CompletionTokens = fallback.CompletionTokens
		}
		if claudeInfo.Usage.PromptTokens == 0 &&
			claudeInfo.Usage.PromptTokensDetails.CachedTokens == 0 &&
			claudeInfo.Usage.PromptTokensDetails.CachedCreationTokens == 0 {
			claudeInfo.Usage.PromptTokens = fallback.PromptTokens
		}
		claudeInfo.Usage.TotalTokens = claudeInfo.Usage.PromptTokens + claudeInfo.Usage.CompletionTokens
	}
	if claudeInfo.Usage != nil {
		claudeInfo.Usage.UsageSemantic = "anthropic"
	}
	if claudeInfo.Usage != nil && claudeInfo.Usage.BillingUsage == nil {
		claudeInfo.Usage.BillingUsage = dto.NewClaudeMessagesBillingUsage(buildMessageDeltaPatchUsage(nil, claudeInfo))
	}

	if info.RelayFormat == types.RelayFormatClaude {
		//
	} else if info.RelayFormat == types.RelayFormatOpenAI {
		if info.ShouldIncludeUsage {
			openAIUsage := buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage)
			response := helper.GenerateFinalUsageResponse(claudeInfo.ResponseId, claudeInfo.Created, info.UpstreamModelName, openAIUsage)
			err := helper.ObjectData(c, response)
			if err != nil {
				common.SysLog("send final response failed: " + err.Error())
			}
		}
		helper.Done(c)
	}
}

func ClaudeStreamHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	claudeInfo := &ClaudeResponseInfo{
		ResponseId:   helper.GetResponseID(c),
		Created:      common.GetTimestamp(),
		Model:        info.UpstreamModelName,
		ResponseText: strings.Builder{},
		Usage:        &dto.Usage{},
	}
	// pure_claude structured-output fallback buffers the whole stream and replays it
	// only after validation; route there before the streaming scanner writes anything
	// so a failing output can return a clean 502 with zero bytes already sent.
	if _, ok := pureClaudeJSONSchemaFromContext(c); ok {
		if apiErr := pureClaudeStreamWithJSONSchema(c, resp, info, claudeInfo); apiErr != nil {
			return nil, apiErr
		}
		if kiroClaudeCacheEnrichmentActive(info) &&
			common.GetContextKeyString(c, constant.ContextKeyBillingExemptReason) == "" {
			service.CommitKiroClaudeCache(c.Request.Context(), info)
		}
		HandleStreamFinalResponse(c, info, claudeInfo)
		return claudeInfo.Usage, nil
	}
	var err *types.NewAPIError
	helper.StreamScannerHandler(c, resp, info, func(data string, sr *helper.StreamResult) {
		err = HandleStreamResponseData(c, info, claudeInfo, data)
		if err != nil {
			sr.Stop(err)
		} else if common.GetContextKeyBool(c, constant.ContextKeyEnforceMaxTokensStopped) ||
			common.GetContextKeyBool(c, constant.ContextKeyPureClaudeStopSequenceStopped) {
			// Truncation emitted its terminal events; stop reading the upstream
			// body normally (no error).
			sr.Stop(nil)
		}
	})
	if err != nil {
		return nil, err
	}

	// 兜底：SSE event: error 等上游错误终止事件识别到时，豁免 estimation 兜底扣费。
	if apiErr := helper.UpstreamStreamErrorToAPIError(c, info.StreamStatus); apiErr != nil {
		return nil, apiErr
	}

	// 客户端在收到任何上游数据前就断开：豁免 estimation 兜底，触发退费。
	// 注意：Claude 的 HandleStreamFinalResponse 在 PromptTokens=0 时会无条件用
	// info.GetEstimatePromptTokens() 补充，这里必须在其之前拦住。
	if apiErr := helper.ClientAbortedBeforeAnyDataAPIError(c, info); apiErr != nil {
		return nil, apiErr
	}

	if kiroClaudeCacheEnrichmentActive(info) &&
		common.GetContextKeyString(c, constant.ContextKeyBillingExemptReason) == "" {
		service.CommitKiroClaudeCache(c.Request.Context(), info)
	}
	HandleStreamFinalResponse(c, info, claudeInfo)
	return claudeInfo.Usage, nil
}

func HandleClaudeResponseData(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, httpResp *http.Response, data []byte) *types.NewAPIError {
	var claudeResponse dto.ClaudeResponse
	err := common.Unmarshal(data, &claudeResponse)
	if err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	if claudeError := claudeResponse.GetClaudeError(); claudeError != nil && claudeError.Type != "" {
		return types.WithClaudeError(*claudeError, http.StatusInternalServerError)
	}
	captureClaudeSignaturesNonStream(info, &claudeResponse)
	detectPureClaudeIdentityInResponse(c, info, &claudeResponse)
	maybeMarkClaudeRefusal(c, claudeResponse.StopReason, len(claudeResponse.Content) > 0, claudeResponse.Usage)
	// enforce-max-tokens: truncate text-only responses for channels that ignore
	// max_tokens. Runs before the usage block so the truncated output_tokens flow
	// into billing. Structured output disables truncation: a truncated JSON would be
	// invalid, so when the schema fallback triggered we skip truncation entirely.
	_, schemaTriggered := pureClaudeJSONSchemaFromContext(c)
	stopTriggered := false
	truncated := false
	if !schemaTriggered {
		stopTriggered = applyPureClaudeStopSequencesNonStream(c, info, &claudeResponse)
		if !stopTriggered {
			truncated = enforceNonStream(c, info, &claudeResponse)
		}
	}
	// pure_claude structured-output fallback: validate and reshape.
	schemaRewritten, schemaErr := pureClaudeEnforceJSONSchemaNonStream(c, &claudeResponse)
	if schemaErr != nil {
		return schemaErr
	}
	if !schemaTriggered {
		rewriteKiroClaudeResponseContent(info, &claudeResponse)
	}
	kiroCacheApplied := false
	if kiroClaudeCacheEnrichmentActive(info) && claudeResponse.Usage != nil {
		kiroCacheApplied = service.EnrichKiroClaudeUsage(info, claudeResponse.Usage)
	}
	if claudeInfo.Usage == nil {
		claudeInfo.Usage = &dto.Usage{}
	}
	if claudeResponse.Usage != nil {
		claudeInfo.Usage.PromptTokens = claudeResponse.Usage.InputTokens
		claudeInfo.Usage.CompletionTokens = claudeResponse.Usage.OutputTokens
		claudeInfo.Usage.TotalTokens = claudeResponse.Usage.InputTokens + claudeResponse.Usage.OutputTokens
		claudeInfo.Usage.UsageSemantic = "anthropic"
		claudeInfo.Usage.BillingUsage = dto.NewClaudeMessagesBillingUsage(claudeResponse.Usage)
		claudeInfo.Usage.PromptTokensDetails.CachedTokens = claudeResponse.Usage.CacheReadInputTokens
		claudeInfo.Usage.PromptTokensDetails.CachedCreationTokens = claudeResponse.Usage.CacheCreationInputTokens
		claudeInfo.Usage.ClaudeCacheCreation5mTokens = claudeResponse.Usage.GetCacheCreation5mTokens()
		claudeInfo.Usage.ClaudeCacheCreation1hTokens = claudeResponse.Usage.GetCacheCreation1hTokens()
	}
	var responseData []byte
	switch info.RelayFormat {
	case types.RelayFormatOpenAI:
		openaiResponse := ResponseClaude2OpenAI(&claudeResponse)
		openaiResponse.Usage = buildOpenAIStyleUsageFromClaudeUsage(claudeInfo.Usage)
		responseData, err = common.Marshal(openaiResponse)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
	case types.RelayFormatClaude:
		if truncated || stopTriggered || schemaRewritten {
			responseData, err = common.Marshal(&claudeResponse)
			if err != nil {
				return types.NewError(err, types.ErrorCodeBadResponseBody)
			}
			if schemaRewritten {
				responseData, err = pureClaudeAddJSONSchemaNullFields(responseData)
				if err != nil {
					return types.NewError(err, types.ErrorCodeBadResponseBody)
				}
			}
		} else {
			responseData = data
		}
		responseData = SanitizeClaudeResponseBody(c, info, responseData)
		if kiroClaudeCacheEnrichmentActive(info) && claudeResponse.Usage != nil {
			responseData = []byte(patchKiroClaudeUsageJSON(string(responseData), claudeResponse.Usage, "usage", kiroClaudeUsagePatchOptions{
				IncludeCache:   kiroCacheApplied,
				IncludeService: true,
			}))
		}
		if !schemaTriggered {
			responseData = patchKiroClaudeIdentityResponseBody(info, &claudeResponse, responseData)
		}
		responseData = applyClaudeDBSignatureNonStream(c, info, &claudeResponse, responseData)
		responseData = stripPureClaudePrivateUsageFieldsBytes(info, responseData)
	}

	if claudeResponse.Usage != nil && claudeResponse.Usage.ServerToolUse != nil && claudeResponse.Usage.ServerToolUse.WebSearchRequests > 0 {
		c.Set("claude_web_search_requests", claudeResponse.Usage.ServerToolUse.WebSearchRequests)
	}

	for _, block := range claudeResponse.Content {
		if block.Type == "tool_use" {
			info.CountBillableToolCall(dto.BuildInCallToolUse, block.Name)
		}
	}

	SanitizeClaudeResponseIDHeaders(c, httpResp, info)
	if kiroClaudeCacheEnrichmentActive(info) &&
		common.GetContextKeyString(c, constant.ContextKeyBillingExemptReason) == "" {
		service.CommitKiroClaudeCache(c.Request.Context(), info)
	}
	service.IOCopyBytesGracefully(c, httpResp, responseData)
	return nil
}

func ClaudeHandler(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) (*dto.Usage, *types.NewAPIError) {
	defer service.CloseResponseBodyGracefully(resp)

	claudeInfo := &ClaudeResponseInfo{
		ResponseId:   helper.GetResponseID(c),
		Created:      common.GetTimestamp(),
		Model:        info.UpstreamModelName,
		ResponseText: strings.Builder{},
		Usage:        &dto.Usage{},
	}
	responseBody, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	logger.LogDebug(c, "responseBody: %s", responseBody)
	handleErr := HandleClaudeResponseData(c, info, claudeInfo, resp, responseBody)
	if handleErr != nil {
		return nil, handleErr
	}
	return claudeInfo.Usage, nil
}
