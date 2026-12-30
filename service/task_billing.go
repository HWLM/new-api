package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/pkg/billingexpr"
	"github.com/QuantumNous/new-api/relay/channel/task/taskcommon"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/gin-gonic/gin"
)

// LogTaskConsumption 记录任务消费日志和统计信息（仅记录，不涉及实际扣费）。
// 实际扣费已由 BillingSession（PreConsumeBilling + SettleBilling）完成。
func LogTaskConsumption(c *gin.Context, info *relaycommon.RelayInfo) {
	tokenName := c.GetString("token_name")
	logContent := fmt.Sprintf("操作 %s", info.Action)
	// 支持任务仅按次计费
	if common.StringsContains(constant.TaskPricePatches, info.OriginModelName) {
		logContent = fmt.Sprintf("%s，按次计费", logContent)
	} else if info.TieredBillingSnapshot != nil {
		// tiered_expr 视频/任务：日志内容标注命中的分档，便于运维排障
		if tier := info.TieredBillingSnapshot.EstimatedTier; tier != "" {
			logContent = fmt.Sprintf("%s，tiered_expr(%s)", logContent, tier)
		} else {
			logContent = fmt.Sprintf("%s，tiered_expr", logContent)
		}
	} else {
		if otherRatios := info.PriceData.OtherRatios(); len(otherRatios) > 0 {
			var contents []string
			for key, ra := range otherRatios {
				if 1.0 != ra {
					contents = append(contents, fmt.Sprintf("%s: %.2f", key, ra))
				}
			}
			if len(contents) > 0 {
				logContent = fmt.Sprintf("%s, 计算参数：%s", logContent, strings.Join(contents, ", "))
			}
		}
	}
	other := make(map[string]interface{})
	other["is_task"] = true
	other["request_path"] = c.Request.URL.Path
	other["model_price"] = info.PriceData.ModelPrice
	if info.PriceData.ModelRatio > 0 {
		other["model_ratio"] = info.PriceData.ModelRatio
	}
	other["group_ratio"] = info.PriceData.GroupRatioInfo.GroupRatio
	if info.PriceData.GroupRatioInfo.HasSpecialRatio {
		other["user_group_ratio"] = info.PriceData.GroupRatioInfo.GroupSpecialRatio
	}
	appendBillingSnapshotLogFields(c, info, other, info.PriceData.GroupRatioInfo.GroupRatio)
	if info.IsModelMapped {
		other["is_model_mapped"] = true
		other["upstream_model_name"] = info.UpstreamModelName
	}
	attachQuotaSaturation(c, info, other)
	// tiered_expr 视频/任务：把 billing_mode + expr_b64 + estimated_tier 注入日志
	// other，前端 usage-logs 页面即可复用与 chat tiered 相同的展示组件。
	InjectTieredBillingInfo(other, info, nil)
	if snap := info.TieredBillingSnapshot; snap != nil && snap.ExprVersion == 2 {
		req, _ := relaycommon.GetTaskRequest(c)
		var body []byte
		if info.BillingRequestInput != nil {
			body = info.BillingRequestInput.Body
		}
		vars := taskcommon.ExtractTaskExprVars(req, info, body)
		if matchedParams := taskExprMatchedParams(&vars, snap.ExprString); len(matchedParams) > 0 {
			other["matched_params"] = matchedParams
		}
	}
	model.RecordConsumeLog(c, info.UserId, model.RecordConsumeLogParams{
		ChannelId:   info.ChannelId,
		ModelName:   info.OriginModelName,
		TokenName:   tokenName,
		Quota:       info.PriceData.Quota,
		BeforeQuota: info.UserQuotaBefore,
		AfterQuota:  info.UserQuotaAfter,
		Content:     logContent,
		TokenId:     info.TokenId,
		Group:       info.UsingGroup,
		Other:       other,
	})
	model.UpdateUserUsedQuotaAndRequestCount(info.UserId, info.PriceData.Quota)
	model.UpdateChannelUsedQuota(info.ChannelId, info.PriceData.Quota)
}

// ---------------------------------------------------------------------------
// 异步任务计费辅助函数
// ---------------------------------------------------------------------------

type TaskBillingUsage struct {
	TotalTokens      int
	CompletionTokens int
}

// resolveTokenKey 通过 TokenId 运行时获取令牌 Key（用于 Redis 缓存操作）。
// 如果令牌已被删除或查询失败，返回空字符串。
func resolveTokenKey(ctx context.Context, tokenId int, taskID string) string {
	token, err := model.GetTokenById(tokenId)
	if err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("获取令牌 key 失败 (tokenId=%d, task=%s): %s", tokenId, taskID, err.Error()))
		return ""
	}
	return token.Key
}

// taskIsSubscription 判断任务是否通过订阅计费。
func taskIsSubscription(task *model.Task) bool {
	return task.PrivateData.BillingSource == BillingSourceSubscription && task.PrivateData.SubscriptionId > 0
}

// taskAdjustFunding 调整任务的资金来源（钱包或订阅），delta > 0 表示扣费，delta < 0 表示退还。
func taskAdjustFunding(task *model.Task, delta int) (beforeQuota *int64, afterQuota *int64, err error) {
	if taskIsSubscription(task) {
		return nil, nil, model.PostConsumeUserSubscriptionDelta(task.PrivateData.SubscriptionId, int64(delta))
	}
	before, err := model.GetUserQuota(task.UserId, false)
	if err != nil {
		return nil, nil, err
	}
	if delta > 0 {
		err = model.DecreaseUserQuota(task.UserId, delta, false)
	} else {
		err = model.IncreaseUserQuota(task.UserId, -delta, false)
	}
	if err != nil {
		return nil, nil, err
	}
	beforeValue := int64(before)
	afterValue := beforeValue - int64(delta)
	return &beforeValue, &afterValue, nil
}

// taskAdjustTokenQuota 调整任务的令牌额度，delta > 0 表示扣费，delta < 0 表示退还。
// 需要通过 resolveTokenKey 运行时获取 key（不从 PrivateData 中读取）。
func taskAdjustTokenQuota(ctx context.Context, task *model.Task, delta int) {
	if task.PrivateData.TokenId <= 0 || delta == 0 {
		return
	}
	tokenKey := resolveTokenKey(ctx, task.PrivateData.TokenId, task.TaskID)
	if tokenKey == "" {
		return
	}
	var err error
	if delta > 0 {
		err = model.DecreaseTokenQuota(task.PrivateData.TokenId, tokenKey, delta)
	} else {
		err = model.IncreaseTokenQuota(task.PrivateData.TokenId, tokenKey, -delta)
	}
	if err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("调整令牌额度失败 (delta=%d, task=%s): %s", delta, task.TaskID, err.Error()))
	}
}

// taskBillingOther 从 task 的 BillingContext 构建日志 Other 字段。
func taskBillingOther(task *model.Task) map[string]interface{} {
	other := make(map[string]interface{})
	if snapshot := task.PrivateData.CreditSnapshot; snapshot != nil {
		other["credit_snapshot"] = *snapshot
		if snapshot.CaptureFailed {
			other["credit_snapshot_capture_failed"] = true
		}
	}
	if bc := task.PrivateData.BillingContext; bc != nil {
		other["model_price"] = bc.ModelPrice
		if bc.ModelRatio > 0 {
			other["model_ratio"] = bc.ModelRatio
		}
		if bc.GroupRatio != nil {
			other["group_ratio"] = *bc.GroupRatio
		}
		if priceData := taskBillingContextPriceData(bc); priceData != nil {
			for k, v := range priceData.OtherRatios() {
				other[k] = v
			}
		}
		// tiered_expr 结算/退款日志复用同一套 billing_mode + expr_b64 展示
		if bc.TieredSnapshot != nil {
			InjectTieredBillingInfoFromSnapshot(other, bc.TieredSnapshot, nil)
			if matchedParams := taskExprMatchedParams(bc.TieredExprVars, bc.TieredSnapshot.ExprString); len(matchedParams) > 0 {
				other["matched_params"] = matchedParams
			}
		}
	}
	props := task.Properties
	if props.UpstreamModelName != "" && props.UpstreamModelName != props.OriginModelName {
		other["is_model_mapped"] = true
		other["upstream_model_name"] = props.UpstreamModelName
	}
	return other
}

func taskBillingContextPriceData(bc *model.TaskBillingContext) *types.PriceData {
	if bc == nil || len(bc.OtherRatios) == 0 {
		return nil
	}
	priceData := &types.PriceData{}
	if !priceData.ReplaceOtherRatios(bc.OtherRatios) {
		return nil
	}
	return priceData
}

// taskExprMatchedParams records the normalized v2 variables that the billing
// expression actually references. Boolean false and numeric zero are retained
// because they can select a distinct pricing tier.
func taskExprMatchedParams(vars *model.TaskExprVars, expr string) map[string]interface{} {
	if vars == nil {
		return nil
	}
	usedVars := billingexpr.UsedVars(expr)
	params := make(map[string]interface{})
	if usedVars["seconds"] {
		params["seconds"] = vars.Seconds
	}
	if usedVars["resolution"] {
		params["resolution"] = vars.Resolution
	}
	if usedVars["size"] {
		params["size"] = vars.Size
	}
	if usedVars["has_video"] {
		params["has_video"] = vars.HasVideo
	}
	if usedVars["has_image"] {
		params["has_image"] = vars.HasImage
	}
	if usedVars["n"] {
		params["n"] = vars.N
	}
	if usedVars["mode"] {
		params["mode"] = vars.Mode
	}
	return params
}

// taskModelName 从 BillingContext 或 Properties 中获取模型名称。
func taskModelName(task *model.Task) string {
	if bc := task.PrivateData.BillingContext; bc != nil && bc.OriginModelName != "" {
		return bc.OriginModelName
	}
	return task.Properties.OriginModelName
}

// RefundTaskQuota 统一的任务失败退款逻辑。
// 当异步任务失败时，将预扣的 quota 退还给用户（支持钱包和订阅），并退还令牌额度。
// 返回资金来源是否已成功退还；失败时保留 quota，供显式重试或人工对账。
func RefundTaskQuota(ctx context.Context, task *model.Task, reason string) bool {
	quota := task.Quota
	if quota == 0 {
		return true
	}
	claimed, err := task.ClaimRefundQuota(quota)
	if err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("领取任务退款额度失败 task %s: %s", task.TaskID, err.Error()))
		return false
	}
	if !claimed {
		logger.LogInfo(ctx, fmt.Sprintf("任务 %s 已退款或退款处理中，跳过重复退款", task.TaskID))
		return true
	}

	// 1. 退还资金来源（钱包或订阅）
	beforeQuota, afterQuota, err := taskAdjustFunding(task, -quota)
	if err != nil {
		logger.LogWarn(ctx, fmt.Sprintf("退还资金来源失败 task %s: %s", task.TaskID, err.Error()))
		restored, restoreErr := task.RestoreRefundQuota(quota)
		if restoreErr != nil {
			logger.LogError(ctx, fmt.Sprintf("恢复任务退款额度失败 task %s: %s", task.TaskID, restoreErr.Error()))
		} else if !restored {
			logger.LogError(ctx, fmt.Sprintf("恢复任务退款额度失败 task %s: quota 已被并发修改", task.TaskID))
		}
		return false
	}
	task.Quota = 0

	// 2. 退还令牌额度
	taskAdjustTokenQuota(ctx, task, -quota)
	model.UpdateUserUsedQuota(task.UserId, -quota)

	// 3. 记录日志
	other := taskBillingOther(task)
	other["task_id"] = task.TaskID
	other["reason"] = reason
	model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{
		UserId:      task.UserId,
		LogType:     model.LogTypeRefund,
		Content:     "",
		ChannelId:   task.ChannelId,
		ModelName:   taskModelName(task),
		Quota:       quota,
		BeforeQuota: beforeQuota,
		AfterQuota:  afterQuota,
		TokenId:     task.PrivateData.TokenId,
		Group:       task.Group,
		Other:       other,
	})

	// 4. 资金退款完成后再清除持久化标记。
	// 回写失败必须显式告警，避免漏掉潜在的重复退款风险。
	task.Quota = 0
	if err := task.UpdateQuota(); err != nil {
		logger.LogError(ctx, fmt.Sprintf("退款成功但清除 task quota 失败 task %s: %s", task.TaskID, err.Error()))
	}
	return true
}

// RecalculateTaskQuota 通用的异步差额结算。
// actualQuota 是任务完成后的实际应扣额度，与预扣额度 (task.Quota) 做差额结算。
// reason 用于日志记录（例如 "token重算" 或 "adaptor调整"）。
// clamps 可选：若计算 actualQuota 时发生额度饱和，将其记入日志 admin_info（仅管理员可见）。
func RecalculateTaskQuota(ctx context.Context, task *model.Task, actualQuota int, reason string, clamps ...*common.QuotaClamp) {
	recalculateTaskQuota(ctx, task, actualQuota, reason, nil, clamps...)
}

// RecalculateTaskQuotaWithUsage 在差额结算日志中额外记录上游返回的 token 用量。
func RecalculateTaskQuotaWithUsage(ctx context.Context, task *model.Task, actualQuota int, reason string, usage TaskBillingUsage, clamps ...*common.QuotaClamp) {
	recalculateTaskQuota(ctx, task, actualQuota, reason, &usage, clamps...)
}

func recalculateTaskQuota(ctx context.Context, task *model.Task, actualQuota int, reason string, usage *TaskBillingUsage, clamps ...*common.QuotaClamp) {
	if actualQuota <= 0 {
		return
	}
	preConsumedQuota := task.Quota
	quotaDelta := actualQuota - preConsumedQuota

	if quotaDelta == 0 {
		logger.LogInfo(ctx, fmt.Sprintf("任务 %s 预扣费准确（%s，%s）",
			task.TaskID, logger.LogQuota(actualQuota), reason))
		return
	}

	logger.LogInfo(ctx, fmt.Sprintf("任务 %s 差额结算：delta=%s（实际：%s，预扣：%s，%s）",
		task.TaskID,
		logger.LogQuota(quotaDelta),
		logger.LogQuota(actualQuota),
		logger.LogQuota(preConsumedQuota),
		reason,
	))

	// 调整资金来源
	beforeQuota, afterQuota, err := taskAdjustFunding(task, quotaDelta)
	if err != nil {
		logger.LogError(ctx, fmt.Sprintf("差额结算资金调整失败 task %s: %s", task.TaskID, err.Error()))
		return
	}

	// 调整令牌额度
	taskAdjustTokenQuota(ctx, task, quotaDelta)

	task.Quota = actualQuota
	if err := task.UpdateQuota(); err != nil {
		logger.LogError(ctx, fmt.Sprintf("差额结算回写 quota 失败 task %s: %s", task.TaskID, err.Error()))
	}

	var logType int
	var logQuota int
	if quotaDelta > 0 {
		logType = model.LogTypeConsume
		logQuota = quotaDelta
		model.UpdateUserUsedQuotaAndRequestCount(task.UserId, quotaDelta)
		model.UpdateChannelUsedQuota(task.ChannelId, quotaDelta)
	} else {
		logType = model.LogTypeRefund
		logQuota = -quotaDelta
		model.UpdateUserUsedQuota(task.UserId, quotaDelta)
	}
	other := taskBillingOther(task)
	other["task_id"] = task.TaskID
	other["pre_consumed_quota"] = preConsumedQuota
	other["actual_quota"] = actualQuota
	if usage != nil {
		if usage.TotalTokens > 0 {
			other["task_total_tokens"] = usage.TotalTokens
		}
		if usage.CompletionTokens > 0 {
			other["task_completion_tokens"] = usage.CompletionTokens
		}
	}
	for _, clamp := range clamps {
		attachQuotaSaturationToOther(other, clamp)
	}
	model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{
		UserId:      task.UserId,
		LogType:     logType,
		Content:     reason,
		ChannelId:   task.ChannelId,
		ModelName:   taskModelName(task),
		Quota:       logQuota,
		BeforeQuota: beforeQuota,
		AfterQuota:  afterQuota,
		TokenId:     task.PrivateData.TokenId,
		Group:       task.Group,
		Other:       other,
		NodeName:    task.PrivateData.NodeName,
	})
}

// 任务重算读倍率失败时的原地退避重试：任务在一次轮询里只重算一次，
// 没有后续补算机会，一次数据库抖动就会让该任务永久停在预扣额度上。
// 总耗时上限约 0.5s + 1s = 1.5s，对轮询轮次的延迟可以接受。
const (
	taskRatioMaxAttempts = 3
	taskRatioRetryBase   = 500 * time.Millisecond
)

// ResolveTaskGroupRatio 为异步任务的差额结算解析生效倍率。
// 任务通常一次轮询只结算一次，读库失败时按上下文可取消地退避重试，
// 重试用尽仍失败则返回错误，交由调用方保留预扣并留痕。
func ResolveTaskGroupRatio(ctx context.Context, taskID string, userId int, userGroup, group string) (float64, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	backoff := taskRatioRetryBase
	for attempt := 1; ; attempt++ {
		ratio, _, _, err := EffectiveGroupRatioDetailE(userId, userGroup, group)
		if err == nil {
			return ratio, nil
		}
		if attempt >= taskRatioMaxAttempts {
			return 0, err
		}
		logger.LogWarn(ctx, fmt.Sprintf("recalculate task quota: read group ratio failed (task=%s, attempt %d/%d), retrying in %s: %v",
			taskID, attempt, taskRatioMaxAttempts, backoff, err))
		select {
		case <-ctx.Done():
			return 0, ctx.Err()
		case <-time.After(backoff):
		}
		backoff *= 2
	}
}

// RecalculateTaskQuotaByTokens 根据实际 token 消耗重新计费（异步差额结算）。
// 当任务成功且返回了 totalTokens 时，根据模型倍率和分组倍率重新计算实际扣费额度，
// 与预扣费的差额进行补扣或退还。支持钱包和订阅计费来源。
func RecalculateTaskQuotaByTokens(ctx context.Context, task *model.Task, totalTokens int) {
	if totalTokens <= 0 {
		return
	}

	modelName := taskModelName(task)

	// 获取模型价格和倍率
	modelRatio, hasRatioSetting, _ := ratio_setting.GetModelRatio(modelName)
	// 只有配置了倍率(非固定价格)时才按 token 重新计费
	if !hasRatioSetting || modelRatio <= 0 {
		return
	}

	// 新任务使用提交时冻结的倍率，避免异步结算受到配置变更或多节点同步延迟影响。
	// 快照存在即按快照结算（含 0 的免费分组）；只有无快照的历史任务才回退实时倍率。
	var finalGroupRatio float64
	if billingContext := task.PrivateData.BillingContext; billingContext != nil && billingContext.GroupRatio != nil {
		finalGroupRatio = *billingContext.GroupRatio
	} else {
		group := task.Group
		if group == "" {
			user, err := model.GetUserById(task.UserId, false)
			if err == nil {
				group = user.Group
			}
		}
		if group == "" {
			return
		}

		// ⛔ 唯一取值函数：用户级倍率 → 分组默认倍率 → 兜底 1.0。
		// 第二个参数必须是「用户分组」：用户分组专属倍率依赖它，不能拿计费分组充当
		// （HEAD 用 (group, group) 取数，等于让用户分组专属倍率永远命中不到，
		// 这里统一修正；关掉开关回滚后同样按正确口径计算）。
		userGroup, userGroupErr := model.GetUserGroup(task.UserId, false)
		if userGroupErr != nil || userGroup == "" {
			userGroup = group
		}
		// 读库失败不能按 0 或 1.0 继续算：0 会把预扣全额退回去，1.0 会少扣。
		// 任务重算在一次轮询里只发生这一次，没有后续补算机会，所以这里原地带退避
		// 重试；重试用尽仍失败才保留预扣并留痕（不再往下算）。
		ratio, ratioErr := ResolveTaskGroupRatio(ctx, task.TaskID, task.UserId, userGroup, group)
		if ratioErr != nil {
			common.SysError(fmt.Sprintf("recalculate task quota skipped after retries (pricing group unavailable, pre-charge kept): task=%s user=%d group=%s: %v",
				task.TaskID, task.UserId, group, ratioErr))
			return
		}
		finalGroupRatio = ratio
	}

	// 计算 OtherRatios 乘积（视频折扣、时长等）
	otherMultiplier := 1.0
	if priceData := taskBillingContextPriceData(task.PrivateData.BillingContext); priceData != nil {
		otherMultiplier = priceData.OtherRatioMultiplier()
	}

	// 计算实际应扣费额度: totalTokens * modelRatio * groupRatio * otherMultiplier（饱和转换，防止溢出成负数）
	actualQuota, clamp := common.QuotaFromFloatChecked(float64(totalTokens) * modelRatio * finalGroupRatio * otherMultiplier)

	reason := fmt.Sprintf("token重算：tokens=%d, modelRatio=%.2f, groupRatio=%.2f, otherMultiplier=%.4f", totalTokens, modelRatio, finalGroupRatio, otherMultiplier)
	RecalculateTaskQuotaWithUsage(ctx, task, actualQuota, reason, TaskBillingUsage{TotalTokens: totalTokens}, clamp)
}
