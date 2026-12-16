package service

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/gin-gonic/gin"
)

// resolveGroupListDegradedLogAt 记录上一次降级日志的时间（unix 秒），用于限频。
var resolveGroupListDegradedLogAt atomic.Int64

// ResolveTokenGroupList 是 ResolveTokenGroupListE 的宽容形态，供展示、亲和性判断等
// 可降级场景使用。读取失败会留痕而不是静默当成空集合——否则一次 DB 抖动只会表现为
// 「亲和性突然失效」，运维无从查起。日志按分钟限频：故障期间每个请求都会走到这里，
// 不限频会刷屏。
func ResolveTokenGroupList(ctx *gin.Context, tokenGroup string, userGroup string) []string {
	groups, err := ResolveTokenGroupListE(ctx, tokenGroup, userGroup)
	if err != nil {
		now := time.Now().Unix()
		last := resolveGroupListDegradedLogAt.Load()
		if now-last >= 60 && resolveGroupListDegradedLogAt.CompareAndSwap(last, now) {
			common.SysError("resolve token group list failed (degraded to empty, logged at most once per minute): " + err.Error())
		}
	}
	return groups
}

// ResolveTokenGroupListE 解析当前请求 token 的分组优先级列表。
// 优先从 ContextKeyTokenGroupList 读取(由 auth 中间件写入),其次回退到字符串解析。
// 列表中的 "auto" 会就地展开为 GetUserAutoGroup(userGroup) 返回的具体分组,
// 最终结果去重并保留顺序。
//
// 路由入口必须用这个形态：把授权表读取失败当成「没有可用分组」，一次 DB 抖动
// 就会变成「无可用渠道」的终态失败，而客户端不会重试。
func ResolveTokenGroupListE(ctx *gin.Context, tokenGroup string, userGroup string) ([]string, error) {
	var raw []string
	if v, ok := common.GetContextKey(ctx, constant.ContextKeyTokenGroupList); ok {
		if list, ok := v.([]string); ok {
			raw = list
		}
	}
	if len(raw) == 0 && tokenGroup != "" {
		for _, p := range strings.Split(tokenGroup, ",") {
			p = strings.TrimSpace(p)
			if p != "" {
				raw = append(raw, p)
			}
		}
	}
	if len(raw) == 0 {
		return nil, nil
	}

	expanded := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	v4 := RequestUsesV4Pricing(ctx, ctx.GetInt("id"), userGroup)
	var usableGroups map[string]string
	if v4 {
		loaded, err := GetUserUsableGroupsForModeE(ctx.GetInt("id"), userGroup, ctx.GetInt("role"), v4)
		if err != nil {
			return nil, fmt.Errorf("%w: %v", ErrPricingGroupsUnavailable, err)
		}
		usableGroups = loaded
	}
	// v4 下 auto 授权只写入 "auto" 键，具体组在 auth 阶段已由 AuthorizedBillingGroups
	// 展开进 ContextKeyTokenGroupList；这里二次校验时把 auto 的展开结果视为可用，
	// 否则已展开的 autoA 会被 CanUseBillingGroup({"auto"},"autoA") 判 false 丢弃、路由变空。
	// 直接用同一份可用集合展开，不再二次取数（那条路径会吞错误）。
	autoExpanded := autoGroupsFromUsable(usableGroups, v4)
	for _, g := range raw {
		if v4 {
			// 这里必须用带错误形态：定价分组表读不到时不能把分组静默过滤掉，
			// 那会让请求落到别的分组（按别的倍率计费）或返回空的「无可用渠道」。
			usable, usableErr := CanUseBillingGroupE(usableGroups, g, v4)
			if usableErr != nil {
				return nil, fmt.Errorf("%w: %v", ErrPricingGroupsUnavailable, usableErr)
			}
			if !usable && !slices.Contains(autoExpanded, g) {
				continue
			}
		}
		if g == "auto" {
			candidates := autoExpanded
			if !v4 {
				// legacy 的可用集合来自 visible 集（含 -:group 负向排除），只能现算。
				candidates = GetUserAutoGroupForMode(ctx.GetInt("id"), userGroup, ctx.GetInt("role"), v4)
			}
			for _, ag := range candidates {
				if _, ok := seen[ag]; ok {
					continue
				}
				seen[ag] = struct{}{}
				expanded = append(expanded, ag)
			}
			continue
		}
		if _, ok := seen[g]; ok {
			continue
		}
		seen[g] = struct{}{}
		expanded = append(expanded, g)
	}
	return expanded, nil
}

type RetryParam struct {
	Ctx          *gin.Context
	TokenGroup   string
	ModelName    string
	RequestPath  string
	Retry        *int
	Preselect    bool
	resetNextTry bool
}

func (p *RetryParam) GetRetry() int {
	if p.Retry == nil {
		return 0
	}
	return *p.Retry
}

func (p *RetryParam) SetRetry(retry int) {
	p.Retry = &retry
}

func (p *RetryParam) IncreaseRetry() {
	if p.resetNextTry {
		p.resetNextTry = false
		return
	}
	if p.Retry == nil {
		p.Retry = new(int)
	}
	*p.Retry++
}

func (p *RetryParam) ResetRetryNextTry() {
	p.resetNextTry = true
}

// CacheGetRandomSatisfiedChannel tries to get a random channel that satisfies the requirements.
// 尝试获取一个满足要求的随机渠道。
//
// For "auto" tokenGroup with cross-group Retry enabled:
// 对于启用了跨分组重试的 "auto" tokenGroup：
//
//   - Each group will exhaust all its priorities before moving to the next group.
//     每个分组会用完所有优先级后才会切换到下一个分组。
//
//   - Uses ContextKeyAutoGroupIndex to track current group index.
//     使用 ContextKeyAutoGroupIndex 跟踪当前分组索引。
//
//   - Uses ContextKeyAutoGroupRetryIndex to track the global Retry count when current group started.
//     使用 ContextKeyAutoGroupRetryIndex 跟踪当前分组开始时的全局重试次数。
//
//   - priorityRetry = Retry - startRetryIndex, represents the priority level within current group.
//     priorityRetry = Retry - startRetryIndex，表示当前分组内的优先级级别。
//
//   - When GetRandomSatisfiedChannel returns nil (priorities exhausted), moves to next group.
//     当 GetRandomSatisfiedChannel 返回 nil（优先级用完）时，切换到下一个分组。
//
// Example flow (2 groups, each with 2 priorities, RetryTimes=3):
// 示例流程（2个分组，每个有2个优先级，RetryTimes=3）：
//
//	Retry=0: GroupA, priority0 (startRetryIndex=0, priorityRetry=0)
//	         分组A, 优先级0
//
//	Retry=1: GroupA, priority1 (startRetryIndex=0, priorityRetry=1)
//	         分组A, 优先级1
//
//	Retry=2: GroupA exhausted → GroupB, priority0 (startRetryIndex=2, priorityRetry=0)
//	         分组A用完 → 分组B, 优先级0
//
//	Retry=3: GroupB, priority1 (startRetryIndex=2, priorityRetry=1)
//	         分组B, 优先级1
func CacheGetRandomSatisfiedChannel(param *RetryParam) (*model.Channel, string, error) {
	var channel *model.Channel
	var err error
	selectGroup := param.TokenGroup
	userGroup := common.GetContextKeyString(param.Ctx, constant.ContextKeyUserGroup)

	groupList, groupsErr := ResolveTokenGroupListE(param.Ctx, param.TokenGroup, userGroup)
	if groupsErr != nil {
		// 授权表读不到是可重试的服务端故障，不能当成「没有可用分组」。
		return nil, "", groupsErr
	}
	v4 := RequestUsesV4Pricing(param.Ctx, param.Ctx.GetInt("id"), userGroup)
	if v4 && len(groupList) == 0 {
		return nil, "", nil
	}
	// 当 token 原始配置为 "auto" 但系统未启用 auto 分组时,展开后 groupList 为空,直接报错。
	if param.TokenGroup == "auto" && len(setting.GetAutoGroups()) == 0 {
		return nil, selectGroup, errors.New("auto groups is not enabled")
	}

	// 多分组优先级遍历:>1 个分组(包括 "auto" 展开后的情况)。
	if len(groupList) > 1 {
		// startGroupIndex: the group index to start searching from
		startGroupIndex := 0
		crossGroupRetry := common.GetContextKeyBool(param.Ctx, constant.ContextKeyTokenCrossGroupRetry)

		if lastGroupIndex, exists := common.GetContextKey(param.Ctx, constant.ContextKeyAutoGroupIndex); exists {
			if idx, ok := lastGroupIndex.(int); ok {
				startGroupIndex = idx
			}
		}

		for i := startGroupIndex; i < len(groupList); i++ {
			currentGroup := groupList[i]
			// Calculate priorityRetry for current group
			priorityRetry := param.GetRetry()
			// If moved to a new group, reset priorityRetry
			if i > startGroupIndex {
				priorityRetry = 0
			}
			logger.LogDebug(param.Ctx, "Multi-group selecting: %s, priorityRetry: %d", currentGroup, priorityRetry)

			// 读库失败不能当成「这个分组没有渠道」：那样会静默换到下一个分组，
			// 按另一个分组的倍率计费，或者让客户端收到误导性的「无可用渠道」。
			// ⛔ 必须用 = 赋值给外层 channel：:= 会遮蔽它，循环结束后返回的仍是 nil。
			var routingErr error
			channel, routingErr = model.GetRoutingChannel(v4, currentGroup, param.ModelName, priorityRetry, param.RequestPath)
			if routingErr != nil {
				return nil, currentGroup, routingErr
			}
			if channel == nil {
				logger.LogDebug(param.Ctx, "No available channel in group %s for model %s at priorityRetry %d, trying next group", currentGroup, param.ModelName, priorityRetry)
				common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroupIndex, i+1)
				common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroupRetryIndex, 0)
				param.SetRetry(0)
				continue
			}
			common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroup, currentGroup)
			selectGroup = currentGroup
			logger.LogDebug(param.Ctx, "Multi-group selected: %s", currentGroup)

			// Prepare state for next retry
			if crossGroupRetry && !param.Preselect && priorityRetry >= common.RetryTimes {
				logger.LogDebug(param.Ctx, "Current group %s retries exhausted (priorityRetry=%d >= RetryTimes=%d), preparing switch to next group for next retry", currentGroup, priorityRetry, common.RetryTimes)
				common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroupIndex, i+1)
				param.SetRetry(0)
				param.ResetRetryNextTry()
			} else {
				common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroupIndex, i)
			}
			break
		}
	} else {
		// 单分组(或空列表):走原行为,保持完全等价。
		// groupList 可能为单元素;若为空则退化到 param.TokenGroup(可能是 userGroup)。
		queryGroup := param.TokenGroup
		if len(groupList) == 1 {
			queryGroup = groupList[0]
			selectGroup = queryGroup
		}
		channel, err = model.GetRoutingChannel(v4, queryGroup, param.ModelName, param.GetRetry(), param.RequestPath)
		if err != nil {
			return nil, queryGroup, err
		}
		if channel != nil && v4 {
			common.SetContextKey(param.Ctx, constant.ContextKeyAutoGroup, queryGroup)
		}
	}
	return channel, selectGroup, nil
}
