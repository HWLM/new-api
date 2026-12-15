package controller

import (
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"sort"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
)

type userGroupDefaultsRow struct {
	UserGroup  string   `json:"user_group"`
	GroupNames []string `json:"group_names"`
	// UserCount 该用户分组下的用户数（含停用，不含已删除）。
	UserCount int64 `json:"user_count"`
	// TopupRatio 充值倍率；nil 表示未设置（充值时按 1 计）。
	TopupRatio *float64 `json:"topup_ratio"`
}

// GetUserGroupNames 只读返回现有用户分组名（users.group 去重，始终含 default）。
// 用户抽屉的分组下拉、用户列表的分组筛选只需要分组名，不应依赖
// 定价分组写权限（user_group_defaults 需要 pricing_group_write）。
func GetUserGroupNames(c *gin.Context) {
	groups, err := model.ListDistinctUserGroups()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	names := []string{"default"}
	for _, group := range groups {
		if group != "" && group != "default" {
			names = append(names, group)
		}
	}
	// 旧配置里的「可选分组」只在未切读时还有意义：切读后它已冻结，
	// 继续并入会把只存在于旧配置、没有任何用户的残留名当成候选。
	if !service.PricingGroupV2ReadEnabled() {
		for group := range setting.GetUserUsableGroupsCopy() {
			if group != "" && group != "default" {
				names = append(names, group)
			}
		}
	}
	// 用户分组设置里已保存模板的分组也要进候选：新建分组只写模板、一个用户都没有，
	// 若按「有没有用户」过滤，新分组永远拿不到第一个用户，形成依赖闭环。
	// 改名残留同样只有模板，由用户分组设置面板的「清理模板」显式处理，
	// 不在这里靠「有没有用户」推断。
	templates, err := model.ListUserGroupPricingTemplates()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	for group := range templates {
		if group != "" && group != "default" {
			names = append(names, group)
		}
	}
	seen := map[string]struct{}{"default": {}}
	unique := names[:1]
	for _, group := range names[1:] {
		if _, ok := seen[group]; ok {
			continue
		}
		seen[group] = struct{}{}
		unique = append(unique, group)
	}
	sort.Strings(unique[1:])
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": unique})
}

// GetUserGroupPricingDefaults 返回「用户分组设置」：每个用户分组一行，含默认可见
// 定价分组模板、充值倍率与用户数；另附两类只读清单供管理员人工判断。
func GetUserGroupPricingDefaults(c *gin.Context) {
	templates, err := model.ListUserGroupPricingTemplates()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	groups, err := model.ListDistinctUserGroups()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	userCounts, err := model.CountUsersByUserGroup()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	topupRatios := make(map[string]float64)
	if err := common.UnmarshalJsonStr(common.TopupGroupRatio2JSONString(), &topupRatios); err != nil {
		common.ApiError(c, err)
		return
	}

	rows := make([]userGroupDefaultsRow, 0, len(groups)+len(templates)+1)
	listed := make(map[string]struct{}, len(groups)+len(templates)+1)
	existingGroups := make(map[string]struct{}, len(groups))
	// 充值倍率只有 root 可见（与 /api/option 的 RootAuth 口径一致）。这个接口对持有
	// pricing_group_write 的管理员开放，只把 can_edit_topup 标成 false 属于「写了收口」，
	// 读数依然会漏出去：非 root 必须拿不到 topup_ratio。
	canViewTopup := c.GetInt("role") >= common.RoleRootUser
	addRow := func(group string) {
		names := templates[group]
		if names == nil {
			names = []string{}
		}
		row := userGroupDefaultsRow{UserGroup: group, GroupNames: names, UserCount: userCounts[group]}
		if canViewTopup {
			if ratio, ok := topupRatios[group]; ok {
				value := ratio
				row.TopupRatio = &value
			}
		}
		rows = append(rows, row)
		listed[group] = struct{}{}
	}
	// 默认分组始终可编辑：新建用户默认落在 default。
	addRow("default")
	for _, group := range groups {
		existingGroups[group] = struct{}{}
		if group != "default" {
			addRow(group)
		}
	}
	orphans := make([]string, 0)
	for group := range templates {
		if _, ok := existingGroups[group]; !ok && group != "" && group != "default" {
			orphans = append(orphans, group)
		}
	}
	sort.Strings(orphans)
	for _, group := range orphans {
		if group != "default" {
			addRow(group)
		}
	}

	// 充值倍率里有、但已经不对应任何用户分组的 key：旧版用定价分组名当 key 留下的。
	// 只列出来，是否迁移由管理员判断，不自动删除（与钱相关的配置不做静默清理）。
	// 同样只对 root 可见：清单本身就是一张倍率表。
	topupOrphans := make([]topupOrphanRow, 0)
	if canViewTopup {
		for group, ratio := range topupRatios {
			if _, ok := listed[group]; ok || group == "" {
				continue
			}
			topupOrphans = append(topupOrphans, topupOrphanRow{UserGroup: group, TopupRatio: ratio})
		}
	}
	sort.Slice(topupOrphans, func(i, j int) bool { return topupOrphans[i].UserGroup < topupOrphans[j].UserGroup })

	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": gin.H{
			"rows": rows,
			// 只有模板、没有用户的分组：通常是改名残留，面板单独提示并允许清理。
			"orphan_groups": orphans,
			"topup_orphans": topupOrphans,
			// 充值倍率只有 root 能改（与 /api/option 的 RootAuth 口径一致），
			// 前端据此把充值倍率列显示为只读。
			"can_edit_topup": c.GetInt("role") >= common.RoleRootUser,
			// 默认可见模板只在 v4 读路径下生效：前端据此在回滚态隐藏模板列。
			// 用户管理页对非 root 管理员开放，读不到 /api/option，只能由这里带出。
			"v4_enabled": service.PricingGroupV2ReadEnabled(),
		},
	})
}

// GetLegacyUnmigratedGroups 列出旧 GroupRatio 里有、但定价分组表里没有的分组名（只读）。
//
// v4 只按定价分组表路由与计价：这些名字在 v4 下不会生效，但没有任何界面能看到，
// 迁移之后又改过旧配置时尤其容易出现。只列出来由管理员判断，不自动建组。
func GetLegacyUnmigratedGroups(c *gin.Context) {
	groups, err := model.ListPricingGroups()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	existing := make(map[string]struct{}, len(groups))
	for _, group := range groups {
		existing[group.Name] = struct{}{}
	}
	type legacyGroupRow struct {
		Name  string  `json:"name"`
		Ratio float64 `json:"ratio"`
	}
	missing := make([]legacyGroupRow, 0)
	for name, ratio := range ratio_setting.GetGroupRatioCopy() {
		if name == "" {
			continue
		}
		if _, ok := existing[name]; ok {
			continue
		}
		missing = append(missing, legacyGroupRow{Name: name, Ratio: ratio})
	}
	sort.Slice(missing, func(i, j int) bool { return missing[i].Name < missing[j].Name })
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": missing})
}

type topupOrphanRow struct {
	UserGroup  string  `json:"user_group"`
	TopupRatio float64 `json:"topup_ratio"`
}

type userGroupDefaultsRequest struct {
	// GroupNames 缺省（null）表示不修改模板：模板在表格里独立编辑，
	// 只改充值倍率的请求不该把整份模板一并覆盖。显式传 [] 才表示清空。
	GroupNames *[]string `json:"group_names"`
	// TopupRatio 三态：字段缺省 → 不修改；显式 null → 删除该键（回到默认 1）；
	// 数字 → 写入。只有 root 可以带这个字段。
	TopupRatio json.RawMessage `json:"topup_ratio"`
}

// parseTopupRatioChange 解析请求里的充值倍率：未传返回 nil（不修改）。
func parseTopupRatioChange(raw json.RawMessage) (*model.TopupRatioChange, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if strings.TrimSpace(string(raw)) == "null" {
		return &model.TopupRatioChange{Remove: true}, nil
	}
	var value float64
	if err := common.Unmarshal(raw, &value); err != nil {
		return nil, pricing_group_setting.ErrRatioNotFinite
	}
	// 充值倍率直接决定用户实付金额：0 / 负数会让 GetTopupGroupRatio 之外的路径
	// 算出免费充值，上限与定价倍率同口径（100）。
	if math.IsNaN(value) || math.IsInf(value, 0) {
		return nil, pricing_group_setting.ErrRatioNotFinite
	}
	if value <= 0 || value > pricing_group_setting.MaxRatio {
		return nil, pricing_group_setting.ErrRatioOutOfRange
	}
	return &model.TopupRatioChange{Value: value}, nil
}

// UpdateUserGroupPricingDefaults 替换指定用户分组的默认可见分组模板；
// root 可在同一次保存里修改该用户分组的充值倍率。
func UpdateUserGroupPricingDefaults(c *gin.Context) {
	userGroup := strings.TrimSpace(c.Param("group"))
	if userGroup == "" {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	var req userGroupDefaultsRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	topup, err := parseTopupRatioChange(req.TopupRatio)
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": pricingGroupErrorMessage(c, err)})
		return
	}
	// 充值倍率原本只能经 /api/option（RootAuth）修改。模板接口对持有
	// pricing_group_write 的管理员开放，这里单独收口，不能借道提权。
	if topup != nil && c.GetInt("role") < common.RoleRootUser {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": i18n.T(c, i18n.MsgForbidden)})
		return
	}

	before, after, topupAudit, err := model.SaveUserGroupSettings(userGroup, req.GroupNames, topup)
	if err != nil {
		var templateErr *model.PricingGroupTemplateError
		switch {
		case errors.Is(err, model.ErrPricingGroupTemplateInvalidUserGroup):
			common.ApiErrorI18n(c, i18n.MsgPricingGroupTemplateUserGroupRequired)
		case errors.As(err, &templateErr) && errors.Is(err, model.ErrPricingGroupTemplateGroupNotFound):
			common.ApiErrorI18n(c, i18n.MsgPricingGroupTemplateGroupNotFound, map[string]any{"Group": templateErr.Group})
		case errors.As(err, &templateErr) && errors.Is(err, model.ErrPricingGroupTemplateGroupUnavailable):
			common.ApiErrorI18n(c, i18n.MsgPricingGroupTemplateGroupUnavailable, map[string]any{"Group": templateErr.Group})
		default:
			common.ApiError(c, err)
		}
		return
	}
	recordManageAuditFor(c, 0, "pricing_group.user_group_defaults", map[string]interface{}{
		"user_group": userGroup,
		"before":     before,
		"after":      after,
	})
	if topupAudit != nil {
		recordManageAuditFor(c, 0, "user_group.topup_ratio", map[string]interface{}{
			"user_group": userGroup,
			"before":     topupAudit.Before,
			"after":      topupAudit.After,
		})
	}
	c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
}

// ClearTopupOrphan 删除一个已经不对应任何用户分组的充值倍率键（仅 root）。
// 只有管理员在残留清单里逐个确认后才会调用，不做批量或自动清理。
func ClearTopupOrphan(c *gin.Context) {
	userGroup := strings.TrimSpace(c.Param("group"))
	if userGroup == "" {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if c.GetInt("role") < common.RoleRootUser {
		c.JSON(http.StatusForbidden, gin.H{"success": false, "message": i18n.T(c, i18n.MsgForbidden)})
		return
	}
	audit, err := model.RemoveTopupGroupRatio(userGroup)
	if err != nil {
		if errors.Is(err, model.ErrTopupOrphanStillInUse) {
			common.ApiErrorI18n(c, i18n.MsgTopupOrphanStillInUse, map[string]any{"Group": userGroup})
			return
		}
		common.ApiError(c, err)
		return
	}
	recordManageAuditFor(c, 0, "user_group.topup_ratio", map[string]interface{}{
		"user_group": userGroup,
		"before":     audit.Before,
		"after":      audit.After,
	})
	c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
}

// DeleteUserGroup removes a user group template when no users are assigned to it.
func DeleteUserGroup(c *gin.Context) {
	userGroup := strings.TrimSpace(c.Param("group"))
	if userGroup == "" {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	before, err := model.DeleteUserGroupPricingTemplate(userGroup)
	if err != nil {
		if errors.Is(err, model.ErrPricingGroupTemplateInvalidUserGroup) {
			common.ApiErrorI18n(c, i18n.MsgPricingGroupTemplateUserGroupRequired)
		} else {
			common.ApiError(c, err)
		}
		return
	}
	recordManageAuditFor(c, 0, "user_group.delete", map[string]interface{}{
		"user_group": userGroup,
		"before":     before,
	})
	c.JSON(http.StatusOK, gin.H{"success": true, "message": ""})
}
