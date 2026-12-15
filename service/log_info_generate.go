package service

import (
	"encoding/base64"
	"fmt"
	"math"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	hosttypes "github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"
)

// attachQuotaSaturationToOther nests a quota saturation marker under
// other.admin_info.quota_saturation. Nesting under admin_info makes it
// admin-only for free, since model.formatUserLogs strips the whole admin_info
// object for non-admin viewers. Creates admin_info if absent. No-op when the
// clamp is nil (the common case: no saturation happened).
func attachQuotaSaturationToOther(other map[string]interface{}, clamp *common.QuotaClamp) {
	if clamp == nil || other == nil {
		return
	}
	adminInfo, ok := other["admin_info"].(map[string]interface{})
	if !ok || adminInfo == nil {
		adminInfo = map[string]interface{}{}
		other["admin_info"] = adminInfo
	}
	adminInfo["quota_saturation"] = clamp.AuditMap()
}

// attachQuotaSaturation records the request's quota clamp (if any) onto the
// consume log's other.admin_info and emits a request-correlated backend audit
// line. Called right before RecordConsumeLog on the text/audio/wss paths.
func attachQuotaSaturation(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, other map[string]interface{}) {
	if relayInfo == nil {
		return
	}
	clamp := relayInfo.QuotaClamp
	if clamp == nil {
		return
	}
	attachQuotaSaturationToOther(other, clamp)
	logger.LogWarn(ctx, fmt.Sprintf("quota saturation on consume log: op=%s kind=%s original=%g clamped=%d user=%d model=%s",
		clamp.Op, clamp.Kind, clamp.Original, clamp.Clamped, relayInfo.UserId, relayInfo.OriginModelName))
}

func appendRequestPath(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, other map[string]interface{}) {
	if other == nil {
		return
	}
	if ctx != nil && ctx.Request != nil && ctx.Request.URL != nil {
		if path := ctx.Request.URL.Path; path != "" {
			other["request_path"] = path
			return
		}
	}
	if relayInfo != nil && relayInfo.RequestURLPath != "" {
		path := relayInfo.RequestURLPath
		if idx := strings.Index(path, "?"); idx != -1 {
			path = path[:idx]
		}
		other["request_path"] = path
	}
}

// appendFallbackFromInfo 若本次请求因「使用者并发超限」或「拒答比超限」触发了
// 兜底渠道重导，把重导前的原渠道信息写到 other.admin_info.fallback_from。
// 嵌到 admin_info 之下是为了让 formatUserLogs 对普通使用者自动剥离——避免
// 客户在自助日志里看到路由细节与运营配置。前端详情页也额外加了 isAdmin 判断
// 作为二道闸。
//
// reason 字段用于区分触发来源，供运营排查：
//   - "refusal_demote"            仅拒答降级触发
//   - "concurrency_overload"      仅并发超限触发
//   - "refusal_demote+concurrency" 两者同时命中
func appendFallbackFromInfo(ctx *gin.Context, other map[string]interface{}) {
	if ctx == nil || other == nil {
		return
	}
	id := common.GetContextKeyInt(ctx, constant.ContextKeyFallbackFromChannelId)
	if id <= 0 {
		return
	}
	info := map[string]interface{}{
		"channel_id": id,
	}
	if name := common.GetContextKeyString(ctx, constant.ContextKeyFallbackFromChannelName); name != "" {
		info["channel_name"] = name
	}
	if group := common.GetContextKeyString(ctx, constant.ContextKeyFallbackFromGroup); group != "" {
		info["group"] = group
	}
	refusal := common.GetContextKeyBool(ctx, constant.ContextKeyRefusalDemoted)
	concurrency := common.GetContextKeyBool(ctx, constant.ContextKeyConcurrencyOverloaded)
	rateLimit := common.GetContextKeyBool(ctx, constant.ContextKeyRateLimitExceeded)
	rateRejected := common.GetContextKeyBool(ctx, constant.ContextKeyRateLimitRejected)
	switch {
	case refusal && concurrency:
		info["reason"] = "refusal_demote+concurrency"
	case refusal:
		info["reason"] = "refusal_demote"
	case rateRejected:
		// 分组速率到顶且该分组不走兜底：直接拒，没有 fallback_from 渠道可记。
		info["reason"] = "rate_limit_rejected"
	case rateLimit:
		info["reason"] = "rate_limit_fallback"
	case concurrency:
		info["reason"] = "concurrency_overload"
	}
	if group := common.GetContextKeyString(ctx, constant.ContextKeyRateLimitGroup); group != "" && (rateLimit || rateRejected) {
		info["rate_limit_group"] = group
	}
	adminInfo, ok := other["admin_info"].(map[string]interface{})
	if !ok || adminInfo == nil {
		adminInfo = map[string]interface{}{}
		other["admin_info"] = adminInfo
	}
	adminInfo["fallback_from"] = info
}

// appendDistillFallbackGroupInfo 若本次请求因蒸馏检测被重导到兜底渠道，
// 记录重导前后的**计费分组**（规格 §15）。
//
// 嵌到 admin_info 之下与 fallback_from 一致：分组名本身不敏感，但「这笔被
// 蒸馏兜底了」是风控细节，不适合暴露给终端用户。
func appendDistillFallbackGroupInfo(ctx *gin.Context, other map[string]interface{}) {
	if ctx == nil || other == nil {
		return
	}
	// 只在真的换了渠道时才写：没重导（观察模式 / 兜底不可用）时分组根本没变，
	// 记两个相同的值只会让对账时误以为发生过改价。
	if common.GetContextKeyInt(ctx, constant.ContextKeyDistillFallbackChannelId) <= 0 {
		return
	}
	adminInfo, ok := other["admin_info"].(map[string]interface{})
	if !ok || adminInfo == nil {
		adminInfo = map[string]interface{}{}
		other["admin_info"] = adminInfo
	}
	if origin := common.GetContextKeyString(ctx, constant.ContextKeyDistillOriginGroup); origin != "" {
		adminInfo["distill_origin_group"] = origin
	}
	if fbGroup := common.GetContextKeyString(ctx, constant.ContextKeyDistillFallbackGroup); fbGroup != "" {
		adminInfo["distill_fallback_group"] = fbGroup
	}
}

// appendRefusalDemoteInfo 若本次请求因「用户拒答比超限」被降级到兜底渠道，
// 把触发信息写到 other.admin_info.refusal_demote_triggered。嵌到 admin_info
// 之下，普通用户视图自动剥离——避免终端用户看到风控内部指标。
func appendRefusalDemoteInfo(ctx *gin.Context, other map[string]interface{}) {
	if ctx == nil || other == nil {
		return
	}
	if !common.GetContextKeyBool(ctx, constant.ContextKeyRefusalDemoted) {
		return
	}
	info := map[string]interface{}{}
	if raw, ok := common.GetContextKey(ctx, constant.ContextKeyRefusalDemoteRatio); ok {
		if ratio, ok := raw.(float64); ok {
			info["ratio"] = ratio
		}
	}
	if window := common.GetContextKeyInt(ctx, constant.ContextKeyRefusalDemoteWindow); window > 0 {
		info["window_size"] = window
	}
	s := operation_setting.GetRefusalDemoteSetting()
	info["threshold_pct"] = s.ThresholdPct
	info["demote_seconds"] = s.DemoteSeconds
	adminInfo, ok := other["admin_info"].(map[string]interface{})
	if !ok || adminInfo == nil {
		adminInfo = map[string]interface{}{}
		other["admin_info"] = adminInfo
	}
	adminInfo["refusal_demote_triggered"] = info
}

func GenerateTextOtherInfo(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, modelRatio, groupRatio, completionRatio float64,
	cacheTokens int, cacheRatio float64, modelPrice float64, userGroupRatio float64) map[string]interface{} {
	other := make(map[string]interface{})
	other["model_ratio"] = modelRatio
	other["group_ratio"] = groupRatio
	other["completion_ratio"] = completionRatio
	other["cache_tokens"] = cacheTokens
	other["cache_ratio"] = cacheRatio
	other["model_price"] = modelPrice
	other["user_group_ratio"] = userGroupRatio
	// 消耗汇率（美元汇率）快照：记录到消费日志，随请求当时的系统配置固化
	other["consume_usd_exchange_rate"] = operation_setting.GetConsumeUSDExchangeRate()
	other["frt"] = float64(relayInfo.FirstResponseTime.UnixMilli() - relayInfo.StartTime.UnixMilli())
	if relayInfo.ReasoningEffort != "" {
		other["reasoning_effort"] = relayInfo.ReasoningEffort
	}
	if relayInfo.IsModelMapped {
		other["is_model_mapped"] = true
		other["upstream_model_name"] = relayInfo.UpstreamModelName
	}

	isSystemPromptOverwritten := common.GetContextKeyBool(ctx, constant.ContextKeySystemPromptOverride)
	if isSystemPromptOverwritten {
		other["is_system_prompt_overwritten"] = true
	}

	adminInfo := make(map[string]interface{})
	adminInfo["use_channel"] = ctx.GetStringSlice("use_channel")
	isMultiKey := common.GetContextKeyBool(ctx, constant.ContextKeyChannelIsMultiKey)
	if isMultiKey {
		adminInfo["is_multi_key"] = true
		adminInfo["multi_key_index"] = common.GetContextKeyInt(ctx, constant.ContextKeyChannelMultiKeyIndex)
	}

	isLocalCountTokens := common.GetContextKeyBool(ctx, constant.ContextKeyLocalCountTokens)
	if isLocalCountTokens {
		adminInfo["local_count_tokens"] = isLocalCountTokens
	}

	AppendChannelAffinityAdminInfo(ctx, adminInfo)

	other["admin_info"] = adminInfo
	appendBillingSnapshotLogFields(ctx, relayInfo, other, groupRatio)
	appendRequestPath(ctx, relayInfo, other)
	appendFallbackFromInfo(ctx, other)
	appendDistillFallbackGroupInfo(ctx, other)
	appendRefusalDemoteInfo(ctx, other)
	appendRequestConversionChain(relayInfo, other)
	appendFinalRequestFormat(relayInfo, other)
	appendBillingInfo(relayInfo, other)
	appendParamOverrideInfo(relayInfo, other)
	appendStreamStatus(relayInfo, other)
	return other
}

// ensureAdminInfo 返回 other["admin_info"] 这个 map，必要时创建。
// admin_info 在非管理员的日志视图里会被整体剥离，运营类字段都放这里。
func ensureAdminInfo(other map[string]interface{}) map[string]interface{} {
	adminInfo, ok := other["admin_info"].(map[string]interface{})
	if !ok || adminInfo == nil {
		adminInfo = map[string]interface{}{}
		other["admin_info"] = adminInfo
	}
	return adminInfo
}

func appendBillingSnapshotLogFields(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, other map[string]interface{}, billedGroupRatio float64) {
	// 倍率来源、用户级定价模式、切换来源属于运营信息，放 admin_info，
	// 终端用户查看日志时会被整体剥离。
	if relayInfo.GroupRatioSource != "" || relayInfo.GroupRatioMode != "" || relayInfo.GroupRatioSwitchedFrom != "" {
		adminInfo := ensureAdminInfo(other)
		if relayInfo.GroupRatioSource != "" {
			adminInfo["ratio_source"] = relayInfo.GroupRatioSource
		}
		if relayInfo.GroupRatioMode != "" {
			adminInfo["pricing_mode"] = relayInfo.GroupRatioMode
		}
		if relayInfo.GroupRatioSwitchedFrom != "" {
			adminInfo["group_ratio_switched_from"] = relayInfo.GroupRatioSwitchedFrom
		}
	}
	appendPricingConsistency(ctx, relayInfo, other, billedGroupRatio)
}

// pricingConsistencyTolerance 是一致性断言的浮点容差：倍率本身保留 4 位小数，
// 1e-6 足以覆盖表示误差，又不会放过 0.0001 级别的真实偏差。
const pricingConsistencyTolerance = 1e-6

// appendPricingConsistency compares the resolved, reserved, settled and logged ratios.
func appendPricingConsistency(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, other map[string]interface{}, billedGroupRatio float64) {
	if relayInfo == nil || other == nil {
		return
	}
	if relayInfo.PreConsumedQuotaSet {
		other["pre_consumed_quota"] = relayInfo.PreConsumedQuota
	}
	if !relayInfo.GroupRatioResolved {
		return
	}
	// 快照 / 预扣 / 结算倍率与切换来源都是运营信息：统一写进 admin_info，
	// 非管理员查看日志时整体被剥离，不会把商业条款透给终端用户。
	// 只把「本次实际扣减的额度」留在顶层，那不是倍率。
	adminInfo := ensureAdminInfo(other)
	adminInfo["group_ratio_snapshot"] = relayInfo.GroupRatioSnapshot
	mismatch := math.Abs(relayInfo.GroupRatioSnapshot-billedGroupRatio) > pricingConsistencyTolerance
	// 重试换分组后按新分组计价：预扣倍率仍是首个分组的值，属于预期差异，
	// 只记录切换，不当成不一致。快照、结算、日志三者仍必须相等。
	switched := relayInfo.GroupRatioSwitchedFrom != ""
	stage := "unsettled"
	if relayInfo.SettlementGroupRatio != nil {
		stage = "settled"
	}
	if switched {
		adminInfo["group_ratio_switched_from"] = relayInfo.GroupRatioSwitchedFrom
	}
	if ratio := relayInfo.PreConsumedGroupRatio; ratio != nil {
		adminInfo["pre_consumed_group_ratio"] = *ratio
		if relayInfo.GroupRatioFrozen && !switched {
			mismatch = mismatch || math.Abs(relayInfo.GroupRatioSnapshot-*ratio) > pricingConsistencyTolerance
		}
	}
	if ratio := relayInfo.SettlementGroupRatio; ratio != nil {
		adminInfo["settlement_group_ratio"] = *ratio
		mismatch = mismatch || math.Abs(relayInfo.GroupRatioSnapshot-*ratio) > pricingConsistencyTolerance
	}
	if !mismatch {
		return
	}

	marker := map[string]interface{}{
		"code":       "ratio_mismatch",
		"stage":      stage,
		"snapshot":   relayInfo.GroupRatioSnapshot,
		"billed":     billedGroupRatio,
		"source":     relayInfo.GroupRatioSource,
		"mode":       relayInfo.GroupRatioMode,
		"group":      relayInfo.UsingGroup,
		"request_id": relayInfo.RequestId,
	}
	for _, key := range []string{"pre_consumed_group_ratio", "settlement_group_ratio"} {
		if value, ok := adminInfo[key]; ok {
			marker[key] = value
		}
	}
	adminInfo["pricing_consistency"] = marker
	msg := fmt.Sprintf("pricing consistency mismatch: request_id=%s user=%d group=%s snapshot=%v billed=%v source=%s",
		relayInfo.RequestId, relayInfo.UserId, relayInfo.UsingGroup,
		relayInfo.GroupRatioSnapshot, billedGroupRatio, relayInfo.GroupRatioSource)
	if ctx != nil {
		logger.LogWarn(ctx, msg)
	} else {
		common.SysError(msg)
	}
}

func appendParamOverrideInfo(relayInfo *relaycommon.RelayInfo, other map[string]interface{}) {
	if relayInfo == nil || other == nil || len(relayInfo.ParamOverrideAudit) == 0 {
		return
	}
	other["po"] = relayInfo.ParamOverrideAudit
}

func appendStreamStatus(relayInfo *relaycommon.RelayInfo, other map[string]interface{}) {
	if relayInfo == nil || other == nil || !relayInfo.IsStream || relayInfo.StreamStatus == nil {
		return
	}
	ss := relayInfo.StreamStatus
	status := "ok"
	if !ss.IsNormalEnd() || ss.HasErrors() {
		status = "error"
	}
	streamInfo := map[string]interface{}{
		"status":     status,
		"end_reason": string(ss.EndReason),
	}
	if ss.EndError != nil {
		streamInfo["end_error"] = ss.EndError.Error()
	}
	if ss.ErrorCount > 0 {
		streamInfo["error_count"] = ss.ErrorCount
		messages := make([]string, 0, len(ss.Errors))
		for _, e := range ss.Errors {
			messages = append(messages, e.Message)
		}
		streamInfo["errors"] = messages
	}
	other["stream_status"] = streamInfo
}

func appendBillingInfo(relayInfo *relaycommon.RelayInfo, other map[string]interface{}) {
	if relayInfo == nil || other == nil {
		return
	}
	// billing_source: "wallet" or "subscription"
	if relayInfo.BillingSource != "" {
		other["billing_source"] = relayInfo.BillingSource
	}
	if relayInfo.UserSetting.BillingPreference != "" {
		other["billing_preference"] = relayInfo.UserSetting.BillingPreference
	}
	if relayInfo.BillingSource == "subscription" {
		if relayInfo.SubscriptionId != 0 {
			other["subscription_id"] = relayInfo.SubscriptionId
		}
		if relayInfo.SubscriptionPreConsumed > 0 {
			other["subscription_pre_consumed"] = relayInfo.SubscriptionPreConsumed
		}
		// post_delta: settlement delta applied after actual usage is known (can be negative for refund)
		if relayInfo.SubscriptionPostDelta != 0 {
			other["subscription_post_delta"] = relayInfo.SubscriptionPostDelta
		}
		if relayInfo.SubscriptionPlanId != 0 {
			other["subscription_plan_id"] = relayInfo.SubscriptionPlanId
		}
		if relayInfo.SubscriptionPlanTitle != "" {
			other["subscription_plan_title"] = relayInfo.SubscriptionPlanTitle
		}
		// Compute "this request" subscription consumed + remaining
		consumed := relayInfo.SubscriptionPreConsumed + relayInfo.SubscriptionPostDelta
		usedFinal := relayInfo.SubscriptionAmountUsedAfterPreConsume + relayInfo.SubscriptionPostDelta
		if consumed < 0 {
			consumed = 0
		}
		if usedFinal < 0 {
			usedFinal = 0
		}
		if relayInfo.SubscriptionAmountTotal > 0 {
			remain := relayInfo.SubscriptionAmountTotal - usedFinal
			if remain < 0 {
				remain = 0
			}
			other["subscription_total"] = relayInfo.SubscriptionAmountTotal
			other["subscription_used"] = usedFinal
			other["subscription_remain"] = remain
		}
		if consumed > 0 {
			other["subscription_consumed"] = consumed
		}
		// Wallet quota is not deducted when billed from subscription.
		other["wallet_quota_deducted"] = 0
	}
}

func appendRequestConversionChain(relayInfo *relaycommon.RelayInfo, other map[string]interface{}) {
	if relayInfo == nil || other == nil {
		return
	}
	if len(relayInfo.RequestConversionChain) == 0 {
		return
	}
	chain := make([]string, 0, len(relayInfo.RequestConversionChain))
	for _, f := range relayInfo.RequestConversionChain {
		switch f {
		case types.RelayFormatOpenAI:
			chain = append(chain, "OpenAI Compatible")
		case types.RelayFormatClaude:
			chain = append(chain, "Claude Messages")
		case types.RelayFormatGemini:
			chain = append(chain, "Google Gemini")
		case types.RelayFormatOpenAIResponses:
			chain = append(chain, "OpenAI Responses")
		default:
			chain = append(chain, string(f))
		}
	}
	if len(chain) == 0 {
		return
	}
	other["request_conversion"] = chain
}

func appendFinalRequestFormat(relayInfo *relaycommon.RelayInfo, other map[string]interface{}) {
	if relayInfo == nil || other == nil {
		return
	}
	if relayInfo.GetFinalRequestRelayFormat() == types.RelayFormatClaude {
		// claude indicates the final upstream request format is Claude Messages.
		// Frontend log rendering uses this to keep the original Claude input display.
		other["claude"] = true
	}
}

func GenerateWssOtherInfo(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, usage *dto.RealtimeUsage, modelRatio, groupRatio, completionRatio, audioRatio, audioCompletionRatio, modelPrice, userGroupRatio float64) map[string]interface{} {
	info := GenerateTextOtherInfo(ctx, relayInfo, modelRatio, groupRatio, completionRatio, 0, 0.0, modelPrice, userGroupRatio)
	info["ws"] = true
	info["audio_input"] = usage.InputTokenDetails.AudioTokens
	info["audio_output"] = usage.OutputTokenDetails.AudioTokens
	info["text_input"] = usage.InputTokenDetails.TextTokens
	info["text_output"] = usage.OutputTokenDetails.TextTokens
	info["audio_ratio"] = audioRatio
	info["audio_completion_ratio"] = audioCompletionRatio
	return info
}

func GenerateAudioOtherInfo(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, usage *dto.Usage, modelRatio, groupRatio, completionRatio, audioRatio, audioCompletionRatio, modelPrice, userGroupRatio float64) map[string]interface{} {
	info := GenerateTextOtherInfo(ctx, relayInfo, modelRatio, groupRatio, completionRatio, 0, 0.0, modelPrice, userGroupRatio)
	info["audio"] = true
	info["audio_input"] = usage.PromptTokensDetails.AudioTokens
	info["audio_output"] = usage.CompletionTokenDetails.AudioTokens
	info["text_input"] = usage.PromptTokensDetails.TextTokens
	info["text_output"] = usage.CompletionTokenDetails.TextTokens
	info["audio_ratio"] = audioRatio
	info["audio_completion_ratio"] = audioCompletionRatio
	return info
}

func GenerateClaudeOtherInfo(ctx *gin.Context, relayInfo *relaycommon.RelayInfo, modelRatio, groupRatio, completionRatio float64,
	cacheTokens int, cacheRatio float64,
	cacheCreationTokens int, cacheCreationRatio float64,
	cacheCreationTokens5m int, cacheCreationRatio5m float64,
	cacheCreationTokens1h int, cacheCreationRatio1h float64,
	modelPrice float64, userGroupRatio float64) map[string]interface{} {
	info := GenerateTextOtherInfo(ctx, relayInfo, modelRatio, groupRatio, completionRatio, cacheTokens, cacheRatio, modelPrice, userGroupRatio)
	info["claude"] = true
	info["cache_creation_tokens"] = cacheCreationTokens
	info["cache_creation_ratio"] = cacheCreationRatio
	if cacheCreationTokens5m != 0 {
		info["cache_creation_tokens_5m"] = cacheCreationTokens5m
		info["cache_creation_ratio_5m"] = cacheCreationRatio5m
	}
	if cacheCreationTokens1h != 0 {
		info["cache_creation_tokens_1h"] = cacheCreationTokens1h
		info["cache_creation_ratio_1h"] = cacheCreationRatio1h
	}
	return info
}

func GenerateMjOtherInfo(relayInfo *relaycommon.RelayInfo, priceData hosttypes.PriceData) map[string]interface{} {
	other := make(map[string]interface{})
	other["model_price"] = priceData.ModelPrice
	other["group_ratio"] = priceData.GroupRatioInfo.GroupRatio
	if priceData.GroupRatioInfo.HasSpecialRatio {
		other["user_group_ratio"] = priceData.GroupRatioInfo.GroupSpecialRatio
	}
	appendBillingSnapshotLogFields(nil, relayInfo, other, priceData.GroupRatioInfo.GroupRatio)
	appendRequestPath(nil, relayInfo, other)
	return other
}

// InjectTieredBillingInfo overlays tiered billing fields onto an existing
// module-specific other map. Call this after GenerateTextOtherInfo /
// GenerateClaudeOtherInfo / etc. when the request used tiered_expr billing.
func InjectTieredBillingInfo(other map[string]interface{}, relayInfo *relaycommon.RelayInfo, result *billingexpr.TieredResult) {
	if relayInfo == nil {
		return
	}
	InjectTieredBillingInfoFromSnapshot(other, relayInfo.TieredBillingSnapshot, result)
}

// InjectTieredBillingInfoFromSnapshot writes tiered billing fields onto the
// log's `other` map directly from a snapshot. This is the task/video variant
// where the log is generated at settle time — long after RelayInfo is gone —
// so the snapshot lives on TaskBillingContext instead.
func InjectTieredBillingInfoFromSnapshot(other map[string]interface{}, snap *billingexpr.BillingSnapshot, result *billingexpr.TieredResult) {
	if other == nil || snap == nil {
		return
	}
	other["billing_mode"] = "tiered_expr"
	other["expr_b64"] = base64.StdEncoding.EncodeToString([]byte(snap.ExprString))
	if result != nil {
		other["matched_tier"] = result.MatchedTier
	} else if snap.EstimatedTier != "" {
		other["matched_tier"] = snap.EstimatedTier
	}
	if snap.ExprVersion > 0 {
		other["expr_version"] = snap.ExprVersion
	}
}
