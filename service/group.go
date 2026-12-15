package service

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// PricingGroupView 用户端可见定价分组的一项。
// Ratio 与结算使用同一个取值函数（v4：展示值与结算值必须同源）。
type PricingGroupView struct {
	Ratio float64 `json:"ratio"`
	Desc  string  `json:"desc"`
}

// EffectiveGroupRatio 是「分组与授信 v4」唯一的倍率取值函数。
//
// 预扣 / 结算 / 日志 other 三处必须调用它，不允许各自再算一遍：
//
//	user_pricing_groups.ratio_override ?? pricing_groups.default_ratio ?? 1.0（告警）
//
// 开关 pricing_group_v2_read 关闭时回退旧的 GroupGroupRatio / GroupRatio 读取
// 路径，供灰度回滚使用（此时不返回 ratio_source）。
// UsesV4Pricing 报告当前是否读取定价分组新表。
// 总开关 PricingGroupV2Read 打开后所有用户都走新表；关闭时回退旧的
// GroupGroupRatio / GroupRatio 读取路径。
//
// ⛔ 当前是全局开关：两个参数是给将来的按用户灰度预留的，现在一律忽略
// （写成空参数就是为了让调用方一眼看出「这里不按用户区分」）。
// 只关心全局开关的场景请直接用 PricingGroupV2ReadEnabled()。
func UsesV4Pricing(_ int, _ string) bool {
	return pricing_group_setting.IsPricingGroupV2ReadEnabled()
}

// PricingGroupV2ReadEnabled 是 UsesV4Pricing 的零参形态，供没有用户上下文的
// 场景（管理端下拉、运维检查）使用。
func PricingGroupV2ReadEnabled() bool {
	return pricing_group_setting.IsPricingGroupV2ReadEnabled()
}

// RequestUsesV4Pricing keeps routing and billing on the mode chosen at authentication.
// 后两个参数与 UsesV4Pricing 一样是保留位，当前不参与判断。
func RequestUsesV4Pricing(c *gin.Context, _ int, _ string) bool {
	if c != nil {
		if value, ok := common.GetContextKey(c, constant.ContextKeyV4Pricing); ok {
			return value == true
		}
	}
	return PricingGroupV2ReadEnabled()
}

func EffectiveGroupRatio(userId int, userGroup, groupName string) (float64, string) {
	ratio, source, _ := EffectiveGroupRatioDetail(userId, userGroup, groupName)
	return ratio, source
}

// EffectiveGroupRatioDetail 在返回值之外给出本次采用的用户级定价模式，
// 供日志 other.pricing_mode 审计使用（fixed / spread；非用户级时为空）。
//
// 读取故障被降级为 1.0 并留痕：只适用于展示、日志这类可以退让的场景。
// 计费路径必须用 EffectiveGroupRatioDetailE——按 1.0 继续扣费是算错账，不是降级。
func EffectiveGroupRatioDetail(userId int, userGroup, groupName string) (float64, string, string) {
	ratio, source, mode, err := effectiveGroupRatioForModeE(userId, userGroup, groupName, UsesV4Pricing(userId, userGroup))
	if err != nil {
		common.SysError(fmt.Sprintf("resolve effective group ratio failed (degraded to fallback): user_id=%d group=%s: %v", userId, groupName, err))
		return 1.0, pricing_group_setting.RatioSourceFallback, ""
	}
	return ratio, source, mode
}

// EffectiveGroupRatioDetailE 是 EffectiveGroupRatioDetail 的带错误形态。
// 只把「记录不存在」当成正常缺省；定价分组表或用户授权表读取失败时返回错误，
// 由调用方失败关闭。否则 DB 抖动会让该收 3 倍的分组静默按 1.0 结算。
func EffectiveGroupRatioDetailE(userId int, userGroup, groupName string) (float64, string, string, error) {
	return effectiveGroupRatioForModeE(userId, userGroup, groupName, UsesV4Pricing(userId, userGroup))
}

func effectiveGroupRatioForMode(userId int, userGroup, groupName string, v4 bool) (float64, string, string) {
	ratio, source, mode, err := effectiveGroupRatioForModeE(userId, userGroup, groupName, v4)
	if err != nil {
		common.SysError(fmt.Sprintf("resolve effective group ratio failed (degraded to fallback): user_id=%d group=%s: %v", userId, groupName, err))
		return 1.0, pricing_group_setting.RatioSourceFallback, ""
	}
	return ratio, source, mode
}

func effectiveGroupRatioForModeE(userId int, userGroup, groupName string, v4 bool) (float64, string, string, error) {
	if groupName == "" {
		return 1.0, pricing_group_setting.RatioSourceFallback, "", nil
	}
	if !v4 {
		if ratio, ok := ratio_setting.GetGroupGroupRatio(userGroup, groupName); ok {
			return ratio, "", "", nil
		}
		if ratio_setting.ContainsGroupRatio(groupName) {
			return ratio_setting.GetGroupRatio(groupName), "", "", nil
		}
		return 1.0, "", "", nil
	}

	// 只把 gorm.ErrRecordNotFound 当作「没有这个分组 / 这条授权」，其余都是读取故障。
	// 必须包成 ErrPricingGroupsUnavailable：计费入口靠 errors.Is 把它映射成可重试的
	// 503，否则会被当成普通的配置错误回 400。
	group, err := model.GetPricingGroupByName(groupName)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, "", "", fmt.Errorf("%w: 读取定价分组 %s: %v", ErrPricingGroupsUnavailable, groupName, err)
	}
	row, err := model.GetUserPricingGroup(userId, groupName)
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return 0, "", "", fmt.Errorf("%w: 读取用户定价分组授权 %s: %v", ErrPricingGroupsUnavailable, groupName, err)
	}
	ratio, source, mode := resolveV4PricingRatio(group, row)
	// 运行时复核：绕过保存校验写进来的负倍率（直接改库、迁移脚本），或「允许 0 倍率」
	// 开关关闭后残留的 0 倍率，都不能按免费计费。先退回分组默认倍率，默认倍率
	// 同样不合法再退回 1.0（计入 fallback 告警）。
	if source != pricing_group_setting.RatioSourceFallback && !isBillableRatio(ratio) {
		common.SysError(fmt.Sprintf("pricing ratio %g is not billable (source=%s mode=%s): user_id=%d group=%s",
			ratio, source, mode, userId, groupName))
		ratio, source, mode = 1.0, pricing_group_setting.RatioSourceFallback, ""
		if row != nil && group != nil && group.Status == model.PricingGroupStatusEnabled && isBillableRatio(group.DefaultRatio) {
			ratio, source = group.DefaultRatio, pricing_group_setting.RatioSourceDefault
		}
	}
	if source == pricing_group_setting.RatioSourceFallback {
		pricing_group_setting.WarnRatioFallback(userId, groupName)
	}
	return ratio, source, mode, nil
}

// isBillableRatio 判断倍率能否用于计费：不能为负；0 只在打开「允许 0 倍率」时合法；
// 非零值必须落在保存校验的同一区间内——否则直接改库写进来的 1000 倍率会照常用于计费。
func isBillableRatio(ratio float64) bool {
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) || ratio < 0 {
		return false
	}
	rounded := math.Round(ratio*10000) / 10000
	if rounded == 0 {
		return pricing_group_setting.IsAllowZeroRatioEnabled()
	}
	return rounded >= pricing_group_setting.MinRatio && rounded <= pricing_group_setting.MaxRatio
}

func resolveV4PricingRatio(group *model.PricingGroup, row *model.UserPricingGroup) (float64, string, string) {
	groupReady := group != nil && group.Status == model.PricingGroupStatusEnabled
	if row != nil {
		mode := pricing_group_setting.NormalizePricingMode(row.PricingMode)
		if mode == pricing_group_setting.PricingModeSpread {
			// 点差：实际倍率 = 基础倍率 + 点差，跟随基础倍率变化（加减，不是百分比）。
			if row.RatioSpread != nil && groupReady {
				// 浮点相加会出现 0.9900000000000001 这种尾巴，统一保留 4 位小数。
				effective := math.Round((group.DefaultRatio+*row.RatioSpread)*10000) / 10000
				return effective,
					pricing_group_setting.RatioSourceUser,
					pricing_group_setting.PricingModeSpread
			}
		} else if row.RatioOverride != nil {
			// 固定倍率：设置多少就是多少，与基础倍率无关。
			return math.Round(*row.RatioOverride*10000) / 10000,
				pricing_group_setting.RatioSourceUser,
				pricing_group_setting.PricingModeFixed
		}
	}
	if groupReady {
		return group.DefaultRatio, pricing_group_setting.RatioSourceDefault, ""
	}
	return 1.0, pricing_group_setting.RatioSourceFallback, ""
}

// getConfiguredUsableGroups 保留旧读取路径（开关关闭时的回滚分支）。
// 显式可见映射是权威来源；没有映射时非 root 用户看不到任何分组。
func getConfiguredUsableGroups(userGroup string, userRole int) map[string]string {
	selectableGroups := setting.GetUserUsableGroupsCopy()
	groupsCopy := make(map[string]string, len(selectableGroups))
	for groupName, desc := range selectableGroups {
		groupsCopy[groupName] = desc
	}
	specialSettings, hasSpecialSettings := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.Get(userGroup)
	if userGroup != "" {
		if hasSpecialSettings {
			for specialGroup, desc := range specialSettings {
				if strings.HasPrefix(specialGroup, "-:") {
					groupToRemove := strings.TrimPrefix(specialGroup, "-:")
					delete(groupsCopy, groupToRemove)
				} else if strings.HasPrefix(specialGroup, "+:") {
					groupToAdd := strings.TrimPrefix(specialGroup, "+:")
					groupsCopy[groupToAdd] = desc
				} else {
					groupsCopy[specialGroup] = desc
				}
			}
		}
	}
	if userRole >= common.RoleRootUser {
		return groupsCopy
	}

	visibleGroupNames, configured := ratio_setting.GetGroupRatioSetting().UserGroupVisibleGroups.Get(userGroup)
	if !configured {
		return map[string]string{}
	}
	visibleGroups := make(map[string]string, len(visibleGroupNames))
	for _, groupName := range visibleGroupNames {
		_, selectable := selectableGroups[groupName]
		_, explicitlyDenied := specialSettings["-:"+groupName]
		if desc, ok := groupsCopy[groupName]; ok && selectable && !explicitlyDenied {
			visibleGroups[groupName] = desc
		}
	}
	return visibleGroups
}

func pricingGroupDesc(group model.PricingGroup) string {
	if group.Description != "" {
		return group.Description
	}
	return group.Name
}

// getV4UsableGroups 是带错误版本之外的宽容形态，只给展示类调用方用
// （下拉、只读检查）：读不到就返回空集合并告警。
// ⛔ 鉴权 / 路由不得使用它：把「查不到」当成「没有授权」会把整节点 v4 用户
// 打成 403，而客户端不会重试。这类调用方必须用 GetUserUsableGroupsForModeE。
func getV4UsableGroups(userId int, userRole int) map[string]string {
	groups, err := getV4UsableGroupsE(userId, userRole)
	if err != nil {
		common.SysError("build v4 usable groups failed: " + err.Error())
		return map[string]string{}
	}
	return groups
}

// getV4UsableGroupsE 按 v4 返回用户可见且可用的定价分组：
// 授权（user_pricing_groups.visible）∩ 分组存在 ∩ 分组启用；auto 单独判定。
func getV4UsableGroupsE(userId int, userRole int) (map[string]string, error) {
	result := make(map[string]string)
	groups, err := model.ListPricingGroups()
	if err != nil {
		return nil, err
	}
	byName := make(map[string]model.PricingGroup, len(groups))
	for _, group := range groups {
		byName[group.Name] = group
	}

	// root 不受可见性限制（v4）。
	if userRole >= common.RoleRootUser {
		for _, group := range groups {
			if group.Status == model.PricingGroupStatusEnabled {
				result[group.Name] = pricingGroupDesc(group)
			}
		}
		if len(setting.GetAutoGroups()) > 0 {
			result["auto"] = "自动"
		}
		return result, nil
	}

	authorized, err := model.GetUserPricingGroups(userId)
	if err != nil {
		return nil, err
	}
	for _, row := range authorized {
		if !row.Visible {
			continue
		}
		if row.GroupName == "auto" {
			// auto 只作为「允许自动选组」的入口，不再把候选展开进可见集：
			// 展开会让令牌下拉多出每个具体 AutoGroup、并让显式选择也合法，
			// 与旧语义（auto 仅作候选入口）不一致。候选取值统一走
			// GetUserAutoGroupForMode，那里会按 v4/legacy 分别校验。
			if len(setting.GetAutoGroups()) > 0 {
				result["auto"] = "自动"
			}
			continue
		}
		group, ok := byName[row.GroupName]
		if !ok || group.Status != model.PricingGroupStatusEnabled {
			continue
		}
		result[row.GroupName] = pricingGroupDesc(group)
	}
	return result, nil
}

// GetUserUsableGroupsForDisplay 返回用户可见分组（不补“用户分组”这一条）。
// v4 下授权行就是唯一来源；用户分组名可能同时是一个真实的定价分组
// （迁移自 GroupRatio 的 default/vip…），不能按名字从可见集里删除。
func GetUserUsableGroupsForDisplay(userId int, userGroup string, userRole int) map[string]string {
	if !UsesV4Pricing(userId, userGroup) {
		return getConfiguredUsableGroups(userGroup, userRole)
	}
	return getV4UsableGroups(userId, userRole)
}

// GetUserUsableGroups 返回用户可用分组。v4 起不再隐式补“用户分组”：
// 空集就是空集，避免“没授权也能用”的隐式权限。
func GetUserUsableGroups(userId int, userGroup string, userRole int) map[string]string {
	return GetUserUsableGroupsForMode(userId, userGroup, userRole, UsesV4Pricing(userId, userGroup))
}

func GetUserUsableGroupsForMode(userId int, userGroup string, userRole int, v4 bool) map[string]string {
	if !v4 {
		groups := getConfiguredUsableGroups(userGroup, userRole)
		if userGroup != "" {
			if _, ok := groups[userGroup]; !ok {
				groups[userGroup] = "用户分组"
			}
		}
		return groups
	}
	return getV4UsableGroups(userId, userRole)
}

// GetUserUsableGroupsForModeE 是 GetUserUsableGroupsForMode 的带错误形态。
// 鉴权 / 路由 / 兜底分组解析必须用它：授权表读取失败是可重试的服务端故障，
// 当成「该用户没有任何授权」会直接回 403，而客户端不会重试。
func GetUserUsableGroupsForModeE(userId int, userGroup string, userRole int, v4 bool) (map[string]string, error) {
	if !v4 {
		return GetUserUsableGroupsForMode(userId, userGroup, userRole, false), nil
	}
	return getV4UsableGroupsE(userId, userRole)
}

// GetUserPricingGroupViews 返回用户端展示用分组：名称 → 生效倍率 + 描述。
// 倍率直接取 EffectiveGroupRatio，前端不再算第二遍。
//
// DisplayUserSelfGroup 只在旧读取路径生效（与改造前 /api/user/self/groups 一致）：
// 打开时把用户自身分组也返回给前端。v4 下以授权行为准，不受这个开关影响。
func GetUserPricingGroupViews(userId int, userGroup string, userRole int) map[string]PricingGroupView {
	v4 := UsesV4Pricing(userId, userGroup)
	usable := GetUserUsableGroupsForDisplay(userId, userGroup, userRole)
	if setting.DisplayUserSelfGroup && !v4 {
		usable = GetUserUsableGroups(userId, userGroup, userRole)
	}
	views := make(map[string]PricingGroupView, len(usable))
	for name, desc := range usable {
		if name == "auto" {
			continue
		}
		// 旧路径（含回滚态）保持改造前口径：GroupRatio 里已删除的分组不展示，
		// 否则会以兜底倍率 1.0 出现在下拉里，选了建令牌又被判「已弃用」。
		// DisplayUserSelfGroup 补上的用户自身分组例外。
		if !v4 && !ratio_setting.ContainsGroupRatio(name) && !(setting.DisplayUserSelfGroup && name == userGroup) {
			continue
		}
		ratio, _ := EffectiveGroupRatio(userId, userGroup, name)
		views[name] = PricingGroupView{Ratio: ratio, Desc: desc}
	}
	return views
}

func ResolveTokenGroupsForUser(userId int, userGroup string, tokenGroups []string, userRole int) ([]string, bool) {
	if userRole >= common.RoleRootUser {
		return tokenGroups, true
	}
	if !tokenGroupsUseUserGroup(tokenGroups, userGroup) {
		return tokenGroups, true
	}
	// 回滚路径：保持旧语义（可见集来自 UserGroupVisibleGroups，空集直接拒绝）。
	if !UsesV4Pricing(userId, userGroup) {
		return ResolveLegacyTokenGroups(userGroup, tokenGroups, userRole)
	}
	return resolveTokenGroupsV2(userGroup, tokenGroups, GetUserUsableGroups(userId, userGroup, userRole))
}

// ResolveTokenGroupsForUserWithin 与 ResolveTokenGroupsForUser 等价，区别是复用
// 调用方已经算好的可见分组集合：一次请求只解析一次用户授权，不再重复查库。
func ResolveTokenGroupsForUserWithin(userId int, userGroup string, tokenGroups []string, userRole int, usableGroups map[string]string) ([]string, bool) {
	if userRole >= common.RoleRootUser {
		return tokenGroups, true
	}
	if !tokenGroupsUseUserGroup(tokenGroups, userGroup) {
		return tokenGroups, true
	}
	if !UsesV4Pricing(userId, userGroup) {
		return ResolveLegacyTokenGroups(userGroup, tokenGroups, userRole)
	}
	return resolveTokenGroupsV2(userGroup, tokenGroups, usableGroups)
}

// tokenGroupsUseUserGroup 判断令牌是否包含用户自身分组：只有这种令牌才需要按
// 用户可见集展开；显式绑定了其他分组的令牌以自身配置为准。
func tokenGroupsUseUserGroup(tokenGroups []string, userGroup string) bool {
	for _, group := range tokenGroups {
		if group == userGroup {
			return true
		}
	}
	return false
}

// resolveTokenGroupsV2 在可见集合内展开用户分组令牌（v4）。
func resolveTokenGroupsV2(userGroup string, tokenGroups []string, usableGroups map[string]string) ([]string, bool) {
	if len(usableGroups) == 0 {
		return nil, false
	}
	for _, group := range tokenGroups {
		if group == userGroup {
			continue
		}
		if _, ok := usableGroups[group]; !ok {
			return nil, false
		}
	}

	// 按 auto 优先的顺序展开用户分组令牌。
	orderedVisibleGroups := make([]string, 0, len(usableGroups))
	seen := make(map[string]struct{}, len(usableGroups))
	for _, group := range setting.GetAutoGroups() {
		if _, ok := usableGroups[group]; !ok {
			continue
		}
		if _, exists := seen[group]; exists {
			continue
		}
		seen[group] = struct{}{}
		orderedVisibleGroups = append(orderedVisibleGroups, group)
	}
	for group := range usableGroups {
		if _, exists := seen[group]; exists {
			continue
		}
		seen[group] = struct{}{}
		orderedVisibleGroups = append(orderedVisibleGroups, group)
	}

	resolvedGroups := make([]string, 0, len(tokenGroups)+len(orderedVisibleGroups)-1)
	seen = make(map[string]struct{}, cap(resolvedGroups))
	for _, group := range tokenGroups {
		if group == userGroup {
			for _, visibleGroup := range orderedVisibleGroups {
				if _, exists := seen[visibleGroup]; exists {
					continue
				}
				seen[visibleGroup] = struct{}{}
				resolvedGroups = append(resolvedGroups, visibleGroup)
			}
			continue
		}
		if _, exists := seen[group]; exists {
			continue
		}
		seen[group] = struct{}{}
		resolvedGroups = append(resolvedGroups, group)
	}
	return resolvedGroups, true
}

// resolveTokenGroupsLegacy 是 pricing_group_v2_read 关闭时的回滚实现。
func ResolveLegacyTokenGroups(userGroup string, tokenGroups []string, userRole int) ([]string, bool) {
	if userRole >= common.RoleRootUser || !tokenGroupsUseUserGroup(tokenGroups, userGroup) {
		return tokenGroups, true
	}
	visibleGroups, configured := ratio_setting.GetGroupRatioSetting().UserGroupVisibleGroups.Get(userGroup)
	if !configured || len(visibleGroups) == 0 {
		return nil, false
	}
	usableGroups := getConfiguredUsableGroups(userGroup, common.RoleCommonUser)
	for _, group := range visibleGroups {
		if _, ok := usableGroups[group]; !ok || (!ratio_setting.ContainsGroupRatio(group) && group != "auto") {
			return nil, false
		}
	}
	visibleGroupSet := make(map[string]struct{}, len(visibleGroups))
	for _, group := range visibleGroups {
		visibleGroupSet[group] = struct{}{}
	}
	orderedVisibleGroups := make([]string, 0, len(visibleGroups))
	orderedVisibleGroupSet := make(map[string]struct{}, len(visibleGroups))
	for _, group := range setting.GetAutoGroups() {
		if _, visible := visibleGroupSet[group]; !visible {
			continue
		}
		if _, exists := orderedVisibleGroupSet[group]; exists {
			continue
		}
		orderedVisibleGroupSet[group] = struct{}{}
		orderedVisibleGroups = append(orderedVisibleGroups, group)
	}
	for _, group := range visibleGroups {
		if _, exists := orderedVisibleGroupSet[group]; exists {
			continue
		}
		orderedVisibleGroupSet[group] = struct{}{}
		orderedVisibleGroups = append(orderedVisibleGroups, group)
	}

	resolvedGroups := make([]string, 0, len(tokenGroups)+len(orderedVisibleGroups)-1)
	seen := make(map[string]struct{}, cap(resolvedGroups))
	for _, group := range tokenGroups {
		if group == userGroup {
			for _, visibleGroup := range orderedVisibleGroups {
				if _, exists := seen[visibleGroup]; exists {
					continue
				}
				seen[visibleGroup] = struct{}{}
				resolvedGroups = append(resolvedGroups, visibleGroup)
			}
			continue
		}
		if _, exists := seen[group]; exists {
			continue
		}
		seen[group] = struct{}{}
		resolvedGroups = append(resolvedGroups, group)
	}
	return resolvedGroups, true
}

func GroupInUserUsableGroups(userId int, userGroup, groupName string, userRole int) bool {
	_, ok := GetUserUsableGroups(userId, userGroup, userRole)[groupName]
	return ok
}

// CanUseBillingGroup validates a requested billing group against a user's grants.
func CanUseBillingGroup(usableGroups map[string]string, groupName string, v4 bool) bool {
	ok, _ := CanUseBillingGroupE(usableGroups, groupName, v4)
	return ok
}

// CanUseBillingGroupE 是 CanUseBillingGroup 的带错误形态。
// 鉴权 / 路由路径必须用它：定价分组表读不到时返回错误由调用方回 503，
// 不能像宽容版那样静默判成「不在授权集里」，那会把一次 DB 抖动变成 403。
func CanUseBillingGroupE(usableGroups map[string]string, groupName string, v4 bool) (bool, error) {
	if _, ok := usableGroups[groupName]; !ok {
		return false, nil
	}
	available, err := IsBillingGroupAvailableE(groupName, v4)
	if err != nil {
		return false, err
	}
	if !available {
		return false, nil
	}
	if groupName != "auto" || !v4 {
		return true, nil
	}
	return len(setting.GetAutoGroups()) > 0, nil
}

// ErrPricingGroupsUnavailable 表示授权/定价分组配置读取失败（可重试的服务端故障）。
// 调用方必须把它和「用户确实没有授权」区分开：后者是 403，前者是 503。
var ErrPricingGroupsUnavailable = errors.New("pricing group configuration is unavailable")

// AuthorizedBillingGroups orders concrete grants for requests without a fixed group.
//
// 只保留具体授权：auto 候选已是「全局 AutoGroups ∩ 授权集」的子集，
// 不再需要在这里展开 auto。只授权 auto、没有任何具体分组的用户因此没有可计费分组，
// 与「auto 只在已授权分组内选」的产品口径一致。
func AuthorizedBillingGroups(usableGroups map[string]string, v4 bool) []string {
	concrete := make(map[string]struct{}, len(usableGroups))
	for group := range usableGroups {
		if group != "" && group != "auto" && IsBillingGroupAvailable(group, v4) {
			concrete[group] = struct{}{}
		}
	}
	return orderedBillingGroups(concrete, setting.GetAutoGroups())
}

func orderedBillingGroups(concrete map[string]struct{}, autoGroups []string) []string {
	groups := make([]string, 0, len(concrete))
	seen := make(map[string]bool, len(concrete))
	for _, group := range autoGroups {
		if _, ok := concrete[group]; ok && !seen[group] {
			groups = append(groups, group)
			seen[group] = true
		}
	}
	remaining := make([]string, 0, len(concrete)-len(groups))
	for group := range concrete {
		if !seen[group] {
			remaining = append(remaining, group)
		}
	}
	sort.Strings(remaining)
	return append(groups, remaining...)
}

// GetUserAutoGroup 根据用户可用分组返回可用的自动分组。
func GetUserAutoGroup(userId int, userGroup string, userRole int) []string {
	return GetUserAutoGroupForMode(userId, userGroup, userRole, UsesV4Pricing(userId, userGroup))
}

func GetUserAutoGroupForMode(userId int, userGroup string, userRole int, v4 bool) []string {
	return autoGroupsFromUsable(GetUserUsableGroupsForMode(userId, userGroup, userRole, v4), v4)
}

// autoGroupsFromUsable 在已取到的「用户可用集合」上展开 auto 候选。
// 单独拆出来是为了让路由 / 授权解析直接复用同一份数据：否则它们会再取一次数，
// 而那条路径（GetUserUsableGroupsForMode）是吞错误的宽容版，DB 抖动时候选会静默为空。
//
// auto 候选的唯一定义：全局 AutoGroups ∩ 用户显式授权集。auto 只是「允许在这些
// 已授权的分组里自动选」的入口，不扩张权限——否则模型目录会列出用户没授权的分组，
// 而路由侧又选不中它们，页面与实际可路由集合就对不上了。
func autoGroupsFromUsable(usableGroups map[string]string, v4 bool) []string {
	// v4：auto 是一个独立授权行（"auto" 键），没有它就等于不开放自动选组。
	// legacy：可用集里本来就不含 "auto" 这个键，按旧语义直接与 AutoGroups 求交。
	if v4 {
		if _, hasAuto := usableGroups["auto"]; !hasAuto {
			return nil
		}
	}
	autoGroups := make([]string, 0)
	for _, group := range setting.GetAutoGroups() {
		if group == "auto" {
			continue
		}
		if _, ok := usableGroups[group]; !ok {
			continue
		}
		// v4 再确认分组仍可计费；legacy 保持改造前的口径（只看是否在可用集里）。
		if v4 && !IsBillingGroupAvailable(group, true) {
			continue
		}
		autoGroups = append(autoGroups, group)
	}
	return autoGroups
}

// GetGroupsEnabledModels 按 groups 顺序获取各分组启用的模型并去重
func GetGroupsEnabledModels(groups []string) []string {
	return collectGroupsEnabledModels(groups, model.GetGroupEnabledModels)
}

// GetGroupsEnabledModelsV4 与 GetGroupsEnabledModels 同序去重，但按 v4 路由口径取模型：
// 只统计启用分组下、渠道已启用且非绑定行（source 为空）的能力。
func GetGroupsEnabledModelsV4(groups []string) []string {
	return collectGroupsEnabledModels(groups, model.GetRoutablePricingGroupModels)
}

func collectGroupsEnabledModels(groups []string, enabledModels func(group string) []string) []string {
	seen := make(map[string]struct{})
	models := make([]string, 0)
	for _, group := range groups {
		for _, modelName := range enabledModels(group) {
			if _, ok := seen[modelName]; ok {
				continue
			}
			seen[modelName] = struct{}{}
			models = append(models, modelName)
		}
	}
	return models
}

// CheckPricingGroupAvailability 校验分组当下是否有货（可见≠有货）。
func CheckPricingGroupAvailability(groupName string) (bool, error) {
	if groupName == "" {
		return false, nil
	}
	models, err := model.ListRoutablePricingGroupModels(groupName)
	return len(models) > 0, err
}

// IsBillingGroupAvailable 判断分组是否仍是有效的计费分组：
// v4 下以 pricing_groups 存在且启用为准，回滚模式下仍看 GroupRatio。
func IsBillingGroupAvailable(groupName string, v4 bool) bool {
	available, _ := IsBillingGroupAvailableE(groupName, v4)
	return available
}

// IsBillingGroupAvailableE 是 IsBillingGroupAvailable 的带错误形态。
// 鉴权路径必须用它：把读库失败当成「分组不可用」会给用户回一个误导性的 403，
// 而实际只是可重试的服务端故障。只有 gorm.ErrRecordNotFound 才算真的不可用。
func IsBillingGroupAvailableE(groupName string, v4 bool) (bool, error) {
	if groupName == "" || groupName == "auto" {
		return true, nil
	}
	if !v4 {
		return ratio_setting.ContainsGroupRatio(groupName), nil
	}
	group, err := model.GetPricingGroupByName(groupName)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			return false, nil
		}
		return false, fmt.Errorf("%w: %v", ErrPricingGroupsUnavailable, err)
	}
	return group.Status == model.PricingGroupStatusEnabled, nil
}
