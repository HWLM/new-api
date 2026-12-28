package controller

import (
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	taskdto "github.com/QuantumNous/new-api/dto"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	perfmetrics "github.com/QuantumNous/new-api/pkg/perf_metrics"
	"github.com/QuantumNous/new-api/relay"
	"github.com/QuantumNous/new-api/relay/channel/claude"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"

	"github.com/bytedance/gopkg/util/gopool"
	"github.com/samber/lo"

	"github.com/gin-gonic/gin"
	"github.com/gorilla/websocket"
)

func relayHandler(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	var err *types.NewAPIError
	switch info.RelayMode {
	case relayconstant.RelayModeImagesGenerations, relayconstant.RelayModeImagesEdits:
		err = relay.ImageHelper(c, info)
	case relayconstant.RelayModeAudioSpeech:
		fallthrough
	case relayconstant.RelayModeAudioTranslation:
		fallthrough
	case relayconstant.RelayModeAudioTranscription:
		err = relay.AudioHelper(c, info)
	case relayconstant.RelayModeRerank:
		err = relay.RerankHelper(c, info)
	case relayconstant.RelayModeEmbeddings:
		err = relay.EmbeddingHelper(c, info)
	case relayconstant.RelayModeResponses, relayconstant.RelayModeResponsesCompact:
		err = relay.ResponsesHelper(c, info)
	case relayconstant.RelayModeAlphaSearch:
		err = relay.AlphaSearchHelper(c, info)
	default:
		err = relay.TextHelper(c, info)
	}
	return err
}

func geminiRelayHandler(c *gin.Context, info *relaycommon.RelayInfo) *types.NewAPIError {
	var err *types.NewAPIError
	if strings.Contains(c.Request.URL.Path, "embed") {
		err = relay.GeminiEmbeddingHandler(c, info)
	} else {
		err = relay.GeminiHelper(c, info)
	}
	return err
}

func Relay(c *gin.Context, relayFormat types.RelayFormat) {

	requestId := c.GetString(common.RequestIdKey)
	//group := common.GetContextKeyString(c, constant.ContextKeyUsingGroup)
	//originalModel := common.GetContextKeyString(c, constant.ContextKeyOriginalModel)

	var (
		newAPIError   *types.NewAPIError
		countResponse *relay.GeminiCountTokensResponse
		ws            *websocket.Conn
	)

	if relayFormat == types.RelayFormatOpenAIRealtime {
		var err error
		ws, err = upgrader.Upgrade(c.Writer, c.Request, nil)
		if err != nil {
			helper.WssError(c, ws, types.NewError(err, types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry()).ToOpenAIError())
			return
		}
		defer ws.Close()
	}

	defer func() {
		// Wait until retries finish before committing any upstream response.
		if countResponse != nil {
			c.Data(countResponse.StatusCode, countResponse.ContentType, countResponse.Body)
			return
		}
		if newAPIError != nil {
			// Log the ORIGINAL error (upstream message/code/status) before any
			// client-facing sanitization; processChannelError has already
			// recorded the original into the admin error log and retry decisions
			// inside the loop used the original as well.
			logger.LogError(c, fmt.Sprintf("relay error: %s", common.LocalLogPreview(newAPIError.Error())))
			responseError := claude.PreparePureClaudeErrorResponse(c, newAPIError, relayFormat)
			// pure_claude channels get a generic client-facing message with no
			// upstream internals; every other channel keeps the existing message
			// with the local request id appended.
			if responseError == newAPIError && !newAPIError.IncludeRequestIdInBody() {
				newAPIError.SetMessage(common.MessageWithRequestId(newAPIError.Error(), requestId))
			}
			switch relayFormat {
			case types.RelayFormatOpenAIRealtime:
				helper.WssError(c, ws, responseError.ToOpenAIError())
			case types.RelayFormatClaude:
				c.JSON(responseError.StatusCode, claude.ClaudeErrorResponseBody(responseError, claude.EffectiveClaudeErrorRequestID(c, requestId)))
			default:
				c.JSON(responseError.StatusCode, gin.H{
					"error": responseError.ToOpenAIError(),
				})
			}
		}
	}()

	request, err := helper.GetAndValidateRequest(c, relayFormat)
	if err != nil {
		// Map "request body too large" to 413 so clients can handle it correctly
		if common.IsRequestBodyTooLargeError(err) || errors.Is(err, common.ErrRequestBodyTooLarge) {
			newAPIError = types.NewErrorWithStatusCode(err, types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
		} else {
			newAPIError = types.NewError(err, types.ErrorCodeInvalidRequest)
		}
		return
	}

	relayInfo, err := relaycommon.GenRelayInfo(c, relayFormat, request, ws)
	if err != nil {
		newAPIError = types.NewError(err, types.ErrorCodeGenRelayInfoFailed)
		return
	}

	countTokens := relayFormat == types.RelayFormatGemini && relayInfo.RelayMode == relayconstant.RelayModeGeminiCountTokens
	// 请求-响应统计埋点:Relay 完成后非阻塞投递明细到 request_metrics_logs。
	// 注册位置在 relayInfo 创建之后,确保任何后续 return 都能触发。
	// 不依赖 c.Writer.Status()(LIFO 顺序下错误 c.JSON 在我们之后才执行),
	// 由 SubmitRequestMetrics 内部从 newAPIError 推断 status code。
	defer func() {
		status := 0
		if countResponse != nil {
			status = countResponse.StatusCode
		}
		service.SubmitRequestMetrics(c, relayInfo, status, newAPIError)
	}()

	if !countTokens {
		needSensitiveCheck := setting.ShouldCheckPromptSensitive()
		needCountToken := constant.CountToken
		// Avoid building huge CombineText (strings.Join) when token counting and sensitive check are both disabled.
		var meta *types.TokenCountMeta
		if needSensitiveCheck || needCountToken {
			meta = request.GetTokenCountMeta()
		} else {
			meta = fastTokenCountMetaForPricing(request)
		}

		if needSensitiveCheck && meta != nil {
			contains, words := service.CheckSensitiveText(meta.CombineText)
			if contains {
				logger.LogWarn(c, fmt.Sprintf("user sensitive words detected: %s", strings.Join(words, ", ")))
				newAPIError = types.NewError(err, types.ErrorCodeSensitiveWordsDetected)
				return
			}
		}

		tokens, err := service.EstimateRequestToken(c, meta, relayInfo)
		if err != nil {
			newAPIError = types.NewError(err, types.ErrorCodeCountTokenFailed)
			return
		}

		relayInfo.SetEstimatePromptTokens(tokens)

		priceData, err := helper.ModelPriceHelper(c, relayInfo, tokens, meta)
		if err != nil {
			// 定价分组/授权表读取失败是可重试的服务端故障，重试路径（getChannel 之后）
			// 已经回 503，这里不能把它和真正的配置错误一起当成 400。
			if errors.Is(err, service.ErrPricingGroupsUnavailable) {
				newAPIError = types.NewError(err, types.ErrorCodePricingGroupUnavailable, types.ErrOptionWithStatusCode(http.StatusServiceUnavailable))
				return
			}
			newAPIError = types.NewError(err, types.ErrorCodeModelPriceError, types.ErrOptionWithStatusCode(http.StatusBadRequest))
			return
		}

		// common.SetContextKey(c, constant.ContextKeyTokenCountMeta, meta)

		// R-009 #6：免费模型跳过预扣费，也必须在请求流程开始前统一冻结本次授信轮，
		// 后续违规费等补扣只复用该快照，避免归到错误轮次。
		service.EnsureCreditSnapshot(c, relayInfo)

		if priceData.FreeModel {
			logger.LogInfo(c, fmt.Sprintf("模型 %s 免费，跳过预扣费", relayInfo.OriginModelName))
		} else {
			newAPIError = service.PreConsumeBilling(c, priceData.QuotaToPreConsume, relayInfo)
			if newAPIError != nil {
				return
			}
		}

		defer func() {
			// Only return quota if downstream failed and quota was actually pre-consumed
			if newAPIError != nil {
				newAPIError = service.NormalizeViolationFeeError(newAPIError)
				if relayInfo.Billing != nil {
					relayInfo.Billing.Refund(c)
				}
				service.ChargeViolationFeeIfNeeded(c, relayInfo, newAPIError)
			}
		}()
	}

	retryParam := &service.RetryParam{
		Ctx:         c,
		TokenGroup:  relayInfo.TokenGroup,
		ModelName:   relayInfo.OriginModelName,
		RequestPath: c.Request.URL.Path,
		Retry:       common.GetPointer(0),
	}
	relayInfo.RetryIndex = 0
	relayInfo.LastError = nil

	for ; retryParam.GetRetry() <= common.RetryTimes; retryParam.IncreaseRetry() {
		relayInfo.RetryIndex = retryParam.GetRetry()
		channel, channelErr := getChannel(c, relayInfo, retryParam)
		if channelErr != nil {
			logger.LogError(c, channelErr.Error())
			// An exhausted channel pool must not hide the last upstream error.
			if countResponse == nil {
				newAPIError = channelErr
			}
			break
		}
		addUsedChannel(c, channel.Id)
		if !countTokens {
			// v4：重试可能换到另一个定价分组。先按本次实际选中的分组重新解析倍率并写回
			// PriceData，后面的补预扣 / 分段计费才能用上本次分组，而不是上一轮的快照。
			if relayInfo.GroupRatioFrozen {
				ratio, source, ratioErr := service.ResolveRelayGroupRatio(c, relayInfo)
				if ratioErr != nil {
					newAPIError = types.NewError(
						ratioErr,
						types.ErrorCodePricingGroupUnavailable,
						types.ErrOptionWithStatusCode(http.StatusServiceUnavailable),
					)
					break
				}
				relayInfo.PriceData.GroupRatioInfo.GroupRatio = ratio
				// 换组后 special 也要一起换：日志里的 user_group_ratio 取自这两个字段，
				// 只改 GroupRatio 会让它停在第一个分组的值上，与实扣倍率不符。
				if source == pricing_group_setting.RatioSourceUser {
					relayInfo.PriceData.GroupRatioInfo.GroupSpecialRatio = ratio
					relayInfo.PriceData.GroupRatioInfo.HasSpecialRatio = true
				} else {
					relayInfo.PriceData.GroupRatioInfo.GroupSpecialRatio = -1
					relayInfo.PriceData.GroupRatioInfo.HasSpecialRatio = false
				}
			}
			if billingErr := service.PrepareTieredBillingForSelectedGroup(c, relayInfo); billingErr != nil {
				newAPIError = billingErr
				break
			}
			// v4 重试换到更贵的分组：按新倍率补齐预扣，避免结算时大额补扣失败。
			if billingErr := service.ReserveForSwitchedGroup(c, relayInfo); billingErr != nil {
				newAPIError = billingErr
				break
			}
		}

		bodyStorage, bodyErr := common.GetBodyStorage(c)
		if bodyErr != nil {
			// Ensure consistent 413 for oversized bodies even when error occurs later (e.g., retry path)
			if common.IsRequestBodyTooLargeError(bodyErr) || errors.Is(bodyErr, common.ErrRequestBodyTooLarge) {
				newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusRequestEntityTooLarge, types.ErrOptionWithSkipRetry())
			} else {
				newAPIError = types.NewErrorWithStatusCode(bodyErr, types.ErrorCodeReadRequestBodyFailed, http.StatusBadRequest, types.ErrOptionWithSkipRetry())
			}
			break
		}
		c.Request.Body = io.NopCloser(bodyStorage)

		switch relayFormat {
		case types.RelayFormatOpenAIRealtime:
			newAPIError = relay.WssHelper(c, relayInfo)
		case types.RelayFormatClaude:
			newAPIError = relay.ClaudeHelper(c, relayInfo)
		case types.RelayFormatGemini:
			if countTokens {
				countResponse, newAPIError = relay.GeminiCountTokensHandler(c, relayInfo, bodyStorage)
			} else {
				newAPIError = geminiRelayHandler(c, relayInfo)
			}
		default:
			newAPIError = relayHandler(c, relayInfo)
		}

		if newAPIError == nil {
			relayInfo.LastError = nil
			return
		}

		newAPIError = service.NormalizeViolationFeeError(newAPIError)
		relayInfo.LastError = newAPIError

		processChannelError(c, *types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey, common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()), newAPIError)

		// pure_claude test route: the redirected target channel failed, send the
		// request back to the original channel. This is not a regular retry, so it
		// does not use up a retry attempt.
		if middleware.ShouldFallbackToTestRouteOriginal(c, channel.Id, newAPIError) {
			retryParam.ResetRetryNextTry()
			continue
		}
		// test route error fallback: the original channel failed on a normal request
		// and test_route_fallback_on_error is enabled; retry once on the configured
		// target channel even when global RetryTimes == 0 or channel affinity skips
		// regular retries.
		if middleware.ShouldFallbackToTestRouteTarget(c, channel.Id, relayInfo.OriginModelName, newAPIError) {
			retryParam.ResetRetryNextTry()
			continue
		}

		if !shouldRetry(c, newAPIError, common.RetryTimes-retryParam.GetRetry()) {
			break
		}
	}

	useChannel := c.GetStringSlice("use_channel")
	if len(useChannel) > 1 {
		retryLogStr := fmt.Sprintf("重试：%s", strings.Trim(strings.Join(strings.Fields(fmt.Sprint(useChannel)), "->"), "[]"))
		logger.LogInfo(c, retryLogStr)
	}
	if newAPIError != nil {
		gopool.Go(func() {
			perfmetrics.RecordRelaySample(relayInfo, false, 0)
		})
	}
}

var upgrader = websocket.Upgrader{
	Subprotocols: []string{"realtime"}, // WS 握手支持的协议，如果有使用 Sec-WebSocket-Protocol，则必须在此声明对应的 Protocol TODO add other protocol
	CheckOrigin: func(r *http.Request) bool {
		return true // 允许跨域
	},
}

func addUsedChannel(c *gin.Context, channelId int) {
	useChannel := c.GetStringSlice("use_channel")
	useChannel = append(useChannel, fmt.Sprintf("%d", channelId))
	c.Set("use_channel", useChannel)
}

func fastTokenCountMetaForPricing(request dto.Request) *types.TokenCountMeta {
	if request == nil {
		return &types.TokenCountMeta{}
	}
	meta := &types.TokenCountMeta{
		TokenType: types.TokenTypeTokenizer,
	}
	switch r := request.(type) {
	case *dto.GeneralOpenAIRequest:
		maxCompletionTokens := lo.FromPtrOr(r.MaxCompletionTokens, uint(0))
		maxTokens := lo.FromPtrOr(r.MaxTokens, uint(0))
		if maxCompletionTokens > maxTokens {
			meta.MaxTokens = int(maxCompletionTokens)
		} else {
			meta.MaxTokens = int(maxTokens)
		}
	case *dto.OpenAIResponsesRequest:
		meta.MaxTokens = int(lo.FromPtrOr(r.MaxOutputTokens, uint(0)))
	case *dto.ClaudeRequest:
		meta.MaxTokens = int(lo.FromPtr(r.MaxTokens))
	case *dto.ImageRequest:
		// Pricing for image requests depends on ImagePriceRatio; safe to compute even when CountToken is disabled.
		return r.GetTokenCountMeta()
	default:
		// Best-effort: leave CombineText empty to avoid large allocations.
	}
	return meta
}

func getChannel(c *gin.Context, info *relaycommon.RelayInfo, retryParam *service.RetryParam) (*model.Channel, *types.NewAPIError) {
	// test route error fallback: original channel failed and triggered a one-shot
	// fallback to its configured test_route_channel_id. Checked before ChannelMeta
	// so it works reliably even if the first attempt failed before InitChannelMeta.
	if fallbackID := middleware.TakeTestRouteErrorFallbackChannelID(c); fallbackID > 0 {
		if channel, fallbackErr := setupTestRouteFallbackChannel(c, info, fallbackID); channel != nil || fallbackErr != nil {
			return channel, fallbackErr
		}
	}
	if info.ChannelMeta == nil {
		autoBan := c.GetBool("auto_ban")
		autoBanInt := 1
		if !autoBan {
			autoBanInt = 0
		}
		return &model.Channel{
			Id:      c.GetInt("channel_id"),
			Type:    c.GetInt("channel_type"),
			Name:    c.GetString("channel_name"),
			AutoBan: &autoBanInt,
		}, nil
	}
	// pure_claude test route fallback: the target channel failed, go back to the
	// original channel for this attempt instead of a random one.
	if fallbackID := middleware.TakeTestRouteFallbackChannelID(c); fallbackID > 0 {
		if channel, fallbackErr := setupTestRouteFallbackChannel(c, info, fallbackID); channel != nil || fallbackErr != nil {
			return channel, fallbackErr
		}
	}
	channel, selectGroup, err := service.CacheGetRandomSatisfiedChannel(retryParam)
	if err != nil {
		// 授权/定价分组配置读不到是可重试的服务端故障：标成可重试，
		// 不要和「渠道确实不存在」一样直接判死。
		if errors.Is(err, service.ErrPricingGroupsUnavailable) {
			return nil, types.NewErrorWithStatusCode(
				fmt.Errorf("读取分组 %s 的授权配置失败（retry）: %s", selectGroup, err.Error()),
				types.ErrorCodeGetChannelFailed, http.StatusServiceUnavailable,
			)
		}
		return nil, types.NewError(fmt.Errorf("获取分组 %s 下模型 %s 的可用渠道失败（retry）: %s", selectGroup, info.OriginModelName, err.Error()), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}
	if channel == nil {
		return nil, types.NewError(fmt.Errorf("分组 %s 下模型 %s 的可用渠道不存在（retry）", selectGroup, info.OriginModelName), types.ErrorCodeGetChannelFailed, types.ErrOptionWithSkipRetry())
	}

	groupRatioInfo, ratioErr := helper.HandleGroupRatio(c, info)
	if ratioErr != nil {
		return nil, types.NewError(
			ratioErr,
			types.ErrorCodePricingGroupUnavailable,
			types.ErrOptionWithStatusCode(http.StatusServiceUnavailable),
		)
	}
	info.PriceData.GroupRatioInfo = groupRatioInfo

	newAPIError := middleware.SetupContextForSelectedChannel(c, channel, info.OriginModelName)
	if newAPIError != nil {
		return nil, newAPIError
	}
	return channel, nil
}

// setupTestRouteFallbackChannel re-selects the original channel of a redirected
// test request after the target channel failed. The channel is set up exactly like
// a regular retry (same context keys, so the original channel's own settings,
// including pure_claude, apply). When the original channel is no longer enabled it
// returns (nil, nil) so the caller falls through to the normal channel selection.
func setupTestRouteFallbackChannel(c *gin.Context, info *relaycommon.RelayInfo, channelID int) (*model.Channel, *types.NewAPIError) {
	channel, err := model.CacheGetChannel(channelID)
	if err != nil || channel == nil || channel.Status != common.ChannelStatusEnabled {
		logger.LogInfo(c, fmt.Sprintf("test route: original channel %d is no longer available, selecting another channel", channelID))
		return nil, nil
	}
	groupRatioInfo, ratioErr := helper.HandleGroupRatio(c, info)
	if ratioErr != nil {
		if errors.Is(ratioErr, service.ErrPricingGroupsUnavailable) {
			return nil, types.NewError(
				ratioErr,
				types.ErrorCodePricingGroupUnavailable,
				types.ErrOptionWithStatusCode(http.StatusServiceUnavailable),
			)
		}
		return nil, types.NewError(
			ratioErr,
			types.ErrorCodeModelPriceError,
			types.ErrOptionWithStatusCode(http.StatusBadRequest),
		)
	}
	info.PriceData.GroupRatioInfo = groupRatioInfo
	if apiErr := middleware.SetupContextForSelectedChannel(c, channel, info.OriginModelName); apiErr != nil {
		return nil, apiErr
	}
	logger.LogInfo(c, fmt.Sprintf("test route fallback: retrying on channel %d", channel.Id))
	return channel, nil
}

func shouldRetry(c *gin.Context, openaiErr *types.NewAPIError, retryTimes int) bool {
	if openaiErr == nil {
		return false
	}
	if service.ShouldSkipRetryAfterChannelAffinityFailure(c) {
		return false
	}
	if types.IsChannelError(openaiErr) {
		return true
	}
	if types.IsSkipRetryError(openaiErr) {
		return false
	}
	if retryTimes <= 0 {
		return false
	}
	if _, ok := c.Get("specific_channel_id"); ok {
		return false
	}
	code := openaiErr.StatusCode
	if code >= 200 && code < 300 {
		return false
	}
	if code < 100 || code > 599 {
		return true
	}
	if operation_setting.IsAlwaysSkipRetryCode(openaiErr.GetErrorCode()) {
		return false
	}
	return operation_setting.ShouldRetryByStatusCode(code)
}

func processChannelError(c *gin.Context, channelError types.ChannelError, err *types.NewAPIError) {
	logger.LogError(c, fmt.Sprintf("channel error (channel #%d, status code: %d): %s", channelError.ChannelId, err.StatusCode, common.LocalLogPreview(err.Error())))
	// 不要使用context获取渠道信息，异步处理时可能会出现渠道信息不一致的情况
	// do not use context to get channel info, there may be inconsistent channel info when processing asynchronously
	if service.ShouldDisableChannel(err) && channelError.AutoBan {
		gopool.Go(func() {
			service.DisableChannel(channelError, err.ErrorWithStatusCode())
		})
	}

	if constant.ErrorLogEnabled && types.IsRecordErrorLog(err) {
		// 保存错误日志到mysql中
		userId := c.GetInt("id")
		tokenName := c.GetString("token_name")
		modelName := c.GetString("original_model")
		tokenId := c.GetInt("token_id")
		userGroup := c.GetString("group")
		channelId := c.GetInt("channel_id")
		other := make(map[string]interface{})
		if c.Request != nil && c.Request.URL != nil {
			other["request_path"] = c.Request.URL.Path
		}
		other["error_type"] = err.GetErrorType()
		other["error_code"] = err.GetErrorCode()
		other["status_code"] = err.StatusCode
		other["channel_id"] = channelId
		other["channel_name"] = c.GetString("channel_name")
		other["channel_type"] = c.GetInt("channel_type")
		adminInfo := make(map[string]interface{})
		adminInfo["use_channel"] = c.GetStringSlice("use_channel")
		isMultiKey := common.GetContextKeyBool(c, constant.ContextKeyChannelIsMultiKey)
		if isMultiKey {
			adminInfo["is_multi_key"] = true
			adminInfo["multi_key_index"] = common.GetContextKeyInt(c, constant.ContextKeyChannelMultiKeyIndex)
		}
		service.AppendChannelAffinityAdminInfo(c, adminInfo)
		other["admin_info"] = adminInfo
		if refundReason := common.GetContextKeyString(c, constant.ContextKeyRefundReason); refundReason != "" {
			// refund_reason 由 relay handler 层在决定「豁免计费 + 退还预扣」时写入。
			// sub2api 对账脚本会读这个字段来判定「已在 newApi 侧退费」，从而在其
			// usage_logs 上打 downstream_refunded=true 的标记。
			other["refund_reason"] = refundReason
		}
		startTime := common.GetContextKeyTime(c, constant.ContextKeyRequestStartTime)
		if startTime.IsZero() {
			startTime = time.Now()
		}
		useTimeSeconds := int(time.Since(startTime).Seconds())
		model.RecordErrorLog(c, userId, channelId, modelName, tokenName, err.MaskSensitiveErrorWithStatusCode(), tokenId, useTimeSeconds, common.GetContextKeyBool(c, constant.ContextKeyIsStream), userGroup, other)
	}

}

func RelayMidjourney(c *gin.Context) {
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatMjProxy, nil, nil)

	if err != nil {
		c.JSON(http.StatusInternalServerError, gin.H{
			"description": fmt.Sprintf("failed to generate relay info: %s", err.Error()),
			"type":        "upstream_error",
			"code":        4,
		})
		return
	}

	var mjErr *taskdto.MidjourneyResponse
	switch relayInfo.RelayMode {
	case relayconstant.RelayModeMidjourneyNotify:
		mjErr = relay.RelayMidjourneyNotify(c)
	case relayconstant.RelayModeMidjourneyTaskFetch, relayconstant.RelayModeMidjourneyTaskFetchByCondition:
		mjErr = relay.RelayMidjourneyTask(c, relayInfo.RelayMode)
	case relayconstant.RelayModeMidjourneyTaskImageSeed:
		mjErr = relay.RelayMidjourneyTaskImageSeed(c)
	case relayconstant.RelayModeSwapFace:
		mjErr = relay.RelaySwapFace(c, relayInfo)
	default:
		mjErr = relay.RelayMidjourneySubmit(c, relayInfo)
	}
	//err = relayMidjourneySubmit(c, relayMode)
	log.Println(mjErr)
	if mjErr != nil {
		statusCode := http.StatusBadRequest
		if mjErr.Code == 30 {
			mjErr.Result = "当前分组负载已饱和，请稍后再试，或升级账户以提升服务质量。"
			statusCode = http.StatusTooManyRequests
		}
		c.JSON(statusCode, gin.H{
			"description": fmt.Sprintf("%s %s", mjErr.Description, mjErr.Result),
			"type":        "upstream_error",
			"code":        mjErr.Code,
		})
		channelId := c.GetInt("channel_id")
		logger.LogError(c, fmt.Sprintf("relay error (channel #%d, status code %d): %s", channelId, statusCode, fmt.Sprintf("%s %s", mjErr.Description, mjErr.Result)))
	}
}

func RelayNotImplemented(c *gin.Context) {
	err := types.OpenAIError{
		Message: "API not implemented",
		Type:    "new_api_error",
		Param:   "",
		Code:    "api_not_implemented",
	}
	c.JSON(http.StatusNotImplemented, gin.H{
		"error": err,
	})
}

func RelayNotFound(c *gin.Context) {
	err := types.OpenAIError{
		Message: fmt.Sprintf("Invalid URL (%s %s)", c.Request.Method, c.Request.URL.Path),
		Type:    "invalid_request_error",
		Param:   "",
		Code:    "",
	}
	c.JSON(http.StatusNotFound, gin.H{
		"error": err,
	})
}

func RelayTaskFetch(c *gin.Context) {
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, &taskdto.TaskError{
			Code:       "gen_relay_info_failed",
			Message:    err.Error(),
			StatusCode: http.StatusInternalServerError,
		})
		return
	}
	if taskErr := relay.RelayTaskFetch(c, relayInfo.RelayMode); taskErr != nil {
		respondTaskError(c, taskErr)
	}
}

func RelayTask(c *gin.Context) {
	relayInfo, err := relaycommon.GenRelayInfo(c, types.RelayFormatTask, nil, nil)
	if err != nil {
		c.JSON(http.StatusInternalServerError, &taskdto.TaskError{
			Code:       "gen_relay_info_failed",
			Message:    err.Error(),
			StatusCode: http.StatusInternalServerError,
		})
		return
	}

	if taskErr := relay.ResolveOriginTask(c, relayInfo); taskErr != nil {
		respondTaskError(c, taskErr)
		return
	}

	var result *relay.TaskSubmitResult
	var taskErr *taskdto.TaskError
	defer func() {
		if taskErr != nil && relayInfo.Billing != nil {
			relayInfo.Billing.Refund(c)
		}
	}()

	retryParam := &service.RetryParam{
		Ctx:         c,
		TokenGroup:  relayInfo.TokenGroup,
		ModelName:   relayInfo.OriginModelName,
		RequestPath: c.Request.URL.Path,
		Retry:       common.GetPointer(0),
	}

	for ; retryParam.GetRetry() <= common.RetryTimes; retryParam.IncreaseRetry() {
		var channel *model.Channel

		if lockedCh, ok := relayInfo.LockedChannel.(*model.Channel); ok && lockedCh != nil {
			channel = lockedCh
			if retryParam.GetRetry() > 0 {
				if setupErr := middleware.SetupContextForSelectedChannel(c, channel, relayInfo.OriginModelName); setupErr != nil {
					taskErr = service.TaskErrorWrapperLocal(setupErr.Err, "setup_locked_channel_failed", http.StatusInternalServerError)
					break
				}
			}
		} else {
			var channelErr *types.NewAPIError
			channel, channelErr = getChannel(c, relayInfo, retryParam)
			if channelErr != nil {
				logger.LogError(c, channelErr.Error())
				taskErr = service.TaskErrorWrapperLocal(channelErr.Err, "get_channel_failed", http.StatusInternalServerError)
				break
			}
		}

		addUsedChannel(c, channel.Id)
		bodyStorage, bodyErr := common.GetBodyStorage(c)
		if bodyErr != nil {
			if common.IsRequestBodyTooLargeError(bodyErr) || errors.Is(bodyErr, common.ErrRequestBodyTooLarge) {
				taskErr = service.TaskErrorWrapperLocal(bodyErr, "read_request_body_failed", http.StatusRequestEntityTooLarge)
			} else {
				taskErr = service.TaskErrorWrapperLocal(bodyErr, "read_request_body_failed", http.StatusBadRequest)
			}
			break
		}
		c.Request.Body = io.NopCloser(bodyStorage)

		result, taskErr = relay.RelayTaskSubmit(c, relayInfo)
		if taskErr == nil {
			break
		}

		if !taskErr.LocalError {
			processChannelError(c,
				*types.NewChannelError(channel.Id, channel.Type, channel.Name, channel.ChannelInfo.IsMultiKey,
					common.GetContextKeyString(c, constant.ContextKeyChannelKey), channel.GetAutoBan()),
				types.NewOpenAIError(taskErr.Error, types.ErrorCodeBadResponseStatusCode, taskErr.StatusCode))
		}

		// pure_claude test route: fall back to the original channel once when the
		// redirected target channel failed (does not use up a retry attempt).
		if !taskErr.LocalError && middleware.ShouldFallbackToTestRouteOriginal(c, channel.Id,
			types.NewOpenAIError(taskErr.Error, types.ErrorCodeBadResponseStatusCode, taskErr.StatusCode)) {
			retryParam.ResetRetryNextTry()
			continue
		}

		if !shouldRetryTaskRelay(c, channel.Id, taskErr, common.RetryTimes-retryParam.GetRetry()) {
			break
		}
	}

	useChannel := c.GetStringSlice("use_channel")
	if len(useChannel) > 1 {
		retryLogStr := fmt.Sprintf("重试：%s", strings.Trim(strings.Join(strings.Fields(fmt.Sprint(useChannel)), "->"), "[]"))
		logger.LogInfo(c, retryLogStr)
	}

	// ── 成功：结算 + 日志 + 插入任务 ──
	if taskErr == nil {
		if settleErr := service.SettleBilling(c, relayInfo, result.Quota); settleErr != nil {
			common.SysError("settle task billing error: " + settleErr.Error())
		}
		service.LogTaskConsumption(c, relayInfo)

		task := model.InitTask(result.Platform, relayInfo)
		task.PrivateData.UpstreamTaskID = result.UpstreamTaskID
		task.PrivateData.SeedanceV3TaskGetRoute = result.TaskGetRoute
		task.PrivateData.BillingSource = relayInfo.BillingSource
		task.PrivateData.SubscriptionId = relayInfo.SubscriptionId
		task.PrivateData.TokenId = relayInfo.TokenId
		task.PrivateData.NodeName = common.NodeName
		// tiered_expr 走独立的差额结算路径（settleTaskTieredExpr），必须
		// 显式关掉 PerCallBilling 以免结算被短路。快照 + 冻结的 vars +
		// 原始请求体一起写进 BillingContext，供轮询阶段重跑表达式。
		tiered := relayInfo.TieredBillingSnapshot != nil
		// 分组倍率以指针冻结：0 是合法值（免费分组），不能与「没有快照」混淆。
		groupRatio := relayInfo.PriceData.GroupRatioInfo.GroupRatio
		billingCtx := &model.TaskBillingContext{
			ModelPrice:      relayInfo.PriceData.ModelPrice,
			GroupRatio:      &groupRatio,
			ModelRatio:      relayInfo.PriceData.ModelRatio,
			OtherRatios:     relayInfo.PriceData.OtherRatios(),
			OriginModelName: relayInfo.OriginModelName,
			PerCallBilling:  !tiered && (common.StringsContains(constant.TaskPricePatches, relayInfo.OriginModelName) || relayInfo.PriceData.UsePrice),
			HasVideoInput:   relayInfo.HasVideoInput,
		}
		if tiered {
			billingCtx.TieredSnapshot = relayInfo.TieredBillingSnapshot
			if req, err := relaycommon.GetTaskRequest(c); err == nil {
				var bodyBytes []byte
				if relayInfo.BillingRequestInput != nil {
					bodyBytes = relayInfo.BillingRequestInput.Body
				}
				vars := taskcommon.ExtractTaskExprVars(req, relayInfo, bodyBytes)
				billingCtx.TieredExprVars = &vars
			}
			if relayInfo.BillingRequestInput != nil && len(relayInfo.BillingRequestInput.Body) > 0 {
				body := make([]byte, len(relayInfo.BillingRequestInput.Body))
				copy(body, relayInfo.BillingRequestInput.Body)
				billingCtx.RequestBody = body
			}
		}
		task.PrivateData.BillingContext = billingCtx
		var creditSnapshot *relaycommon.CreditSnapshot
		if snapshotValue, ok := c.Get(common.CreditSnapshotContextKey); ok {
			if snapshot, ok := snapshotValue.(relaycommon.CreditSnapshot); ok {
				creditSnapshot = &snapshot
			}
		}
		captureFailed := relayInfo.CreditSnapshotCaptureFailed || c.GetBool(common.CreditSnapshotCaptureFailedContextKey)
		if captureFailed {
			if creditSnapshot == nil {
				creditSnapshot = &relaycommon.CreditSnapshot{}
			}
			creditSnapshot.CaptureFailed = true
		} else if creditSnapshot == nil && relayInfo.CreditSnapshotCaptured {
			creditSnapshot = &relaycommon.CreditSnapshot{CycleNo: relayInfo.CreditCycleNo, Credited: relayInfo.CreditedAtStart}
		}
		task.PrivateData.CreditSnapshot = creditSnapshot
		task.Quota = result.Quota
		task.Data = result.TaskData
		task.Action = relayInfo.Action
		if insertErr := task.Insert(); insertErr != nil {
			common.SysError("insert task error: " + insertErr.Error())
		}
	}

	if taskErr != nil {
		respondTaskError(c, taskErr)
	}
}

// respondTaskError 统一输出 Task 错误响应（含 429 限流提示改写）
func respondTaskError(c *gin.Context, taskErr *taskdto.TaskError) {
	if taskErr.StatusCode == http.StatusTooManyRequests {
		taskErr.Message = "当前分组上游负载已饱和，请稍后再试"
	}
	c.JSON(taskErr.StatusCode, taskErr)
}

func shouldRetryTaskRelay(c *gin.Context, channelId int, taskErr *taskdto.TaskError, retryTimes int) bool {
	if taskErr == nil {
		return false
	}
	if service.ShouldSkipRetryAfterChannelAffinityFailure(c) {
		return false
	}
	if retryTimes <= 0 {
		return false
	}
	if _, ok := c.Get("specific_channel_id"); ok {
		return false
	}
	if taskErr.StatusCode == http.StatusTooManyRequests {
		return true
	}
	if taskErr.StatusCode == 307 {
		return true
	}
	if taskErr.StatusCode/100 == 5 {
		// 超时不重试
		if operation_setting.IsAlwaysSkipRetryStatusCode(taskErr.StatusCode) {
			return false
		}
		return true
	}
	if taskErr.StatusCode == http.StatusBadRequest {
		return false
	}
	if taskErr.StatusCode == 408 {
		// azure处理超时不重试
		return false
	}
	if taskErr.LocalError {
		return false
	}
	if taskErr.StatusCode/100 == 2 {
		return false
	}
	return true
}
