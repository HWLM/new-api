package controller

import (
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"

	"github.com/gin-gonic/gin"
	"gorm.io/gorm"
)

// pricingGroupAdminRow 管理端定价分组列表的一行：分组本身 + 渠道绑定 + 是否有货。
type pricingGroupAdminRow struct {
	model.PricingGroup
	ChannelIds      []int `json:"channel_ids"`
	HasAbility      bool  `json:"has_ability"`
	ChannelCount    int   `json:"channel_count"`
	ModelCount      int   `json:"model_count"`
	SpreadUserCount int   `json:"spread_user_count"`
	BoundUserCount  int   `json:"bound_user_count"`
}

// GetPricingGroupsAdmin 列出全部定价分组（管理员）。
func GetPricingGroupsAdmin(c *gin.Context) {
	groups, err := model.ListPricingGroups()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	counts, err := model.GetPricingGroupCounts()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	userStats, err := model.GetPricingGroupUserStats()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	avail, err := model.ListPricingGroupsWithRoutableModels()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	rows := make([]pricingGroupAdminRow, 0, len(groups))
	for _, group := range groups {
		hasAbility := avail[group.Name]
		item := pricingGroupAdminRow{
			PricingGroup: group,
			HasAbility:   hasAbility,
		}
		if c, ok := counts[group.Name]; ok {
			item.ChannelIds = c.ChannelIDs
			item.ChannelCount = c.ChannelCount
			item.ModelCount = c.ModelCount
		}
		if s, ok := userStats[group.Name]; ok {
			item.SpreadUserCount = s.SpreadUsers
			item.BoundUserCount = s.BoundUsers
		}
		rows = append(rows, item)
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    rows,
	})
}

type pricingGroupUpsertRequest struct {
	Name         string  `json:"name"`
	DefaultRatio float64 `json:"default_ratio"`
	Status       *int    `json:"status"`
	Description  string  `json:"description"`
	// UserSelectable 为 nil 时：新建默认 true，更新沿用原值。
	UserSelectable *bool `json:"user_selectable"`
	// CostRatio 成本倍率基线；nil 表示不修改（更新沿用原值），0 表示不校验。
	CostRatio *float64 `json:"cost_ratio"`
}

var (
	errPricingGroupNameEmpty     = errors.New("pricing group name must not be empty")
	errPricingGroupNameInvalid   = errors.New("pricing group name must be at most 64 characters, contain no commas, and must not be auto")
	errPricingGroupStatusInvalid = errors.New("pricing group status must be enabled or disabled")
)

// pricingGroupErrorMessage 把校验错误映射成当前请求语言的文案。
// 未识别的错误保持原文，避免吞掉底层细节。
func pricingGroupErrorMessage(c *gin.Context, err error) string {
	var decreaseErr *model.PricingGroupBaseDecreaseError
	if errors.As(err, &decreaseErr) {
		return i18n.T(c, i18n.MsgPricingGroupBaseDecreaseInvalid, map[string]interface{}{"Group": decreaseErr.GroupName})
	}
	var tooLongErr *model.PricingGroupRenameChannelTooLongError
	if errors.As(err, &tooLongErr) {
		return i18n.T(c, i18n.MsgPricingGroupRenameChannelTooLong, map[string]interface{}{
			"Channel": tooLongErr.ChannelName, "Id": tooLongErr.ChannelID, "Max": tooLongErr.MaxLength,
		})
	}
	var batchErr *model.PricingGroupBatchApplyError
	if errors.As(err, &batchErr) {
		return i18n.T(c, i18n.MsgPricingGroupBatchApplyFailed, map[string]interface{}{
			"UserID": batchErr.UserID, "Reason": pricingGroupErrorMessage(c, batchErr.Err),
		})
	}
	var notSelectable *model.PricingGroupNotSelectableError
	if errors.As(err, &notSelectable) {
		return i18n.T(c, i18n.MsgPricingGroupNotSelectable, map[string]interface{}{"Group": notSelectable.GroupName})
	}
	// 模板写入的两类失败带 group 名，必须整体匹配一次，否则会落到下面的通用分支
	// 把原始英文错误直接回显给界面。
	var templateErr *model.PricingGroupTemplateError
	if errors.As(err, &templateErr) {
		if errors.Is(err, model.ErrPricingGroupTemplateGroupNotFound) {
			return i18n.T(c, i18n.MsgPricingGroupTemplateGroupNotFound, map[string]interface{}{"Group": templateErr.Group})
		}
		if errors.Is(err, model.ErrPricingGroupTemplateGroupUnavailable) {
			return i18n.T(c, i18n.MsgPricingGroupTemplateGroupUnavailable, map[string]interface{}{"Group": templateErr.Group})
		}
	}
	switch {
	case errors.Is(err, model.ErrPricingGroupAutoNotEnabled):
		return i18n.T(c, i18n.MsgPricingGroupAutoNotEnabled)
	case errors.Is(err, service.ErrLegacyPricingFrozen):
		return i18n.T(c, i18n.MsgPricingGroupLegacyFrozen)
	case errors.Is(err, model.ErrPricingGroupCopyFromSelf):
		return i18n.T(c, i18n.MsgPricingGroupCopyFromSelf)
	case errors.Is(err, model.ErrPricingGroupCopySourceEmpty):
		return i18n.T(c, i18n.MsgPricingGroupCopySourceEmpty)
	case errors.Is(err, model.ErrPricingGroupUserGroupRequired):
		return i18n.T(c, i18n.MsgPricingGroupTemplateUserGroupRequired)
	case errors.Is(err, pricing_group_setting.ErrRatioNotFinite):
		return i18n.T(c, i18n.MsgPricingGroupRatioNotFinite)
	case errors.Is(err, pricing_group_setting.ErrRatioNegative):
		return i18n.T(c, i18n.MsgPricingGroupRatioNegative)
	case errors.Is(err, pricing_group_setting.ErrRatioZeroNotAllowed):
		return i18n.T(c, i18n.MsgPricingGroupRatioZeroNotAllowed)
	case errors.Is(err, pricing_group_setting.ErrRatioOutOfRange):
		return i18n.T(c, i18n.MsgPricingGroupRatioOutOfRange)
	case errors.Is(err, pricing_group_setting.ErrSpreadNotFinite):
		return i18n.T(c, i18n.MsgPricingGroupSpreadNotFinite)
	case errors.Is(err, pricing_group_setting.ErrSpreadBelowZero):
		return i18n.T(c, i18n.MsgPricingGroupSpreadBelowZero)
	case errors.Is(err, errPricingGroupNameEmpty):
		return i18n.T(c, i18n.MsgPricingGroupNameRequired)
	case errors.Is(err, errPricingGroupNameInvalid):
		return i18n.T(c, i18n.MsgPricingGroupNameInvalid)
	case errors.Is(err, model.ErrPricingGroupNameEmpty):
		return i18n.T(c, i18n.MsgPricingGroupNameRequired)
	case errors.Is(err, model.ErrPricingGroupNameInvalid):
		return i18n.T(c, i18n.MsgPricingGroupNameInvalid)
	case errors.Is(err, errPricingGroupStatusInvalid):
		return i18n.T(c, i18n.MsgPricingGroupStatusInvalid)
	case errors.Is(err, model.ErrPricingGroupDefaultInvalid):
		return i18n.T(c, i18n.MsgPricingGroupDefaultInvalid)
	case errors.Is(err, model.ErrPricingGroupMultipleDefaults):
		return i18n.T(c, i18n.MsgPricingGroupSingleDefault)
	}
	// 未识别的错误基本都是数据层错误（唯一索引冲突、SQL 原文等）：不能原样回给前端。
	// 原始错误进日志，前端只拿通用文案，运维仍可在服务端日志里定位。
	common.SysError("pricing group operation failed: " + err.Error())
	return i18n.T(c, i18n.MsgOperationFailed)
}

func (req *pricingGroupUpsertRequest) normalize() error {
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		return errPricingGroupNameEmpty
	}
	if req.Name == "auto" || strings.Contains(req.Name, ",") || utf8.RuneCountInString(req.Name) > 64 {
		return errPricingGroupNameInvalid
	}
	// 分组默认倍率 0 即免费分组，需先在系统设置里打开「允许 0 倍率」开关。
	if err := pricing_group_setting.ValidateRatio(req.DefaultRatio, pricing_group_setting.IsAllowZeroRatioEnabled()); err != nil {
		return err
	}
	if req.Status == nil {
		status := model.PricingGroupStatusEnabled
		req.Status = &status
	}
	if *req.Status != model.PricingGroupStatusEnabled && *req.Status != model.PricingGroupStatusDisabled {
		return errPricingGroupStatusInvalid
	}
	if req.CostRatio != nil {
		cost := *req.CostRatio
		if math.IsNaN(cost) || math.IsInf(cost, 0) || cost < 0 {
			return errors.New("成本倍率必须是大于等于 0 的有限数值")
		}
	}
	return nil
}

// pricingGroupCostWarnings 返回「配置倍率低于成本线」的提示。
// 只提示不阻断：折扣价可能是运营的主动决策，但需要让操作者知道毛利为负。
func pricingGroupCostWarnings(c *gin.Context, name string, ratio, cost float64) []string {
	if cost <= 0 || ratio <= 0 || ratio >= cost {
		return []string{}
	}
	return []string{i18n.T(c, i18n.MsgPricingGroupBelowCost, map[string]any{
		"Group": name, "Ratio": ratio, "Cost": cost,
	})}
}

// CreatePricingGroup 新建定价分组（管理员）。
func CreatePricingGroup(c *gin.Context) {
	var req pricingGroupUpsertRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if err := req.normalize(); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": pricingGroupErrorMessage(c, err)})
		return
	}
	if _, err := model.GetPricingGroupByName(req.Name); err == nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": i18n.T(c, i18n.MsgPricingGroupExists)})
		return
	} else if !errors.Is(err, gorm.ErrRecordNotFound) {
		common.ApiError(c, err)
		return
	}
	userSelectable := true
	if req.UserSelectable != nil {
		userSelectable = *req.UserSelectable
	}
	group := &model.PricingGroup{
		Name:           req.Name,
		DefaultRatio:   req.DefaultRatio,
		UserSelectable: userSelectable,
		Status:         *req.Status,
		Description:    strings.TrimSpace(req.Description),
	}
	if req.CostRatio != nil {
		group.CostRatio = *req.CostRatio
	}
	if err := model.CreatePricingGroup(group); err != nil {
		common.ApiError(c, err)
		return
	}
	model.InvalidatePricingCache()
	recordManageAuditFor(c, 0, "pricing_group.create", map[string]interface{}{
		"name":          group.Name,
		"default_ratio": group.DefaultRatio,
		"status":        group.Status,
	})
	c.JSON(http.StatusOK, gin.H{
		"success":       true,
		"message":       "",
		"data":          group,
		"cost_warnings": pricingGroupCostWarnings(c, group.Name, group.DefaultRatio, group.CostRatio),
	})
}

// UpdatePricingGroup 修改定价分组（管理员）。改名时级联用户授权行。
func UpdatePricingGroup(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	before, err := model.GetPricingGroupById(id)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	var req pricingGroupUpsertRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	// 未显式传 status 时沿用原状态：normalize 会把 nil 填成启用，
	// 否则脚本只改描述/倍率会把停用的分组静默改回启用并恢复路由。
	statusProvided := req.Status != nil
	if err := req.normalize(); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": pricingGroupErrorMessage(c, err)})
		return
	}
	status := *req.Status
	if !statusProvided {
		status = before.Status
	}
	if req.Name != before.Name {
		if _, err := model.GetPricingGroupByName(req.Name); err == nil {
			c.JSON(http.StatusOK, gin.H{"success": false, "message": i18n.T(c, i18n.MsgPricingGroupExists)})
			return
		} else if !errors.Is(err, gorm.ErrRecordNotFound) {
			common.ApiError(c, err)
			return
		}
	}
	userSelectable := before.UserSelectable
	if req.UserSelectable != nil {
		userSelectable = *req.UserSelectable
	}
	after := &model.PricingGroup{
		Id:             id,
		Name:           req.Name,
		DefaultRatio:   req.DefaultRatio,
		UserSelectable: userSelectable,
		Status:         status,
		Description:    strings.TrimSpace(req.Description),
		CostRatio:      before.CostRatio,
	}
	if req.CostRatio != nil {
		after.CostRatio = *req.CostRatio
	}
	report, err := model.UpdatePricingGroupWithReport(after)
	if err != nil {
		common.ApiErrorMsg(c, pricingGroupErrorMessage(c, err))
		return
	}
	model.InvalidatePricingCache()
	if report.Renamed {
		// 改名会同时改写渠道缓存里的分组和 abilities；刷新本节点，其他节点由周期同步兜底。
		model.InitChannelCache()
	}
	audit := map[string]interface{}{
		"before": map[string]interface{}{
			"name":            before.Name,
			"default_ratio":   before.DefaultRatio,
			"user_selectable": before.UserSelectable,
			"status":          before.Status,
		},
		"after": map[string]interface{}{
			"name":            after.Name,
			"default_ratio":   after.DefaultRatio,
			"user_selectable": after.UserSelectable,
			"status":          after.Status,
		},
	}
	if report.Renamed {
		audit["rename"] = map[string]interface{}{
			"old_name":                        report.OldName,
			"new_name":                        report.NewName,
			"affected_channels":               report.ChannelCount,
			"affected_tokens":                 report.TokenCount,
			"affected_user_grants":            report.UserGrantCount,
			"affected_group_rate_limit_users": report.GroupRateLimitUserCount,
			"templates_migrated":              report.TemplateChanged,
			"rate_limit_migrated":             report.RateLimitOptionChanged,
		}
	}
	recordManageAuditFor(c, 0, "pricing_group.update", audit)
	c.JSON(http.StatusOK, gin.H{
		"success":       true,
		"message":       "",
		"data":          after,
		"cost_warnings": pricingGroupCostWarnings(c, after.Name, after.DefaultRatio, after.CostRatio),
	})
}

// userPricingGroupAdminRow 管理端「某个用户的可见分组 + 倍率」一行。
type userPricingGroupAdminRow struct {
	GroupName    string  `json:"group_name"`
	Description  string  `json:"description"`
	DefaultRatio float64 `json:"default_ratio"`
	// CostRatio 分组成本倍率基线；0 表示未配置。前端据此在行内标出低于成本的用户倍率。
	CostRatio       float64  `json:"cost_ratio"`
	Status          int      `json:"status"`
	UserSelectable  bool     `json:"user_selectable"`
	Visible         bool     `json:"visible"`
	PricingMode     string   `json:"pricing_mode"`
	RatioOverride   *float64 `json:"ratio_override"`
	RatioSpread     *float64 `json:"ratio_spread"`
	EffectiveRatio  float64  `json:"effective_ratio"`
	HasAbility      bool     `json:"has_ability"`
	IsDefault       bool     `json:"is_default"`
	ChannelCount    int      `json:"channel_count"`
	ModelCount      int      `json:"model_count"`
	SpreadUserCount int      `json:"spread_user_count"`
	BoundUserCount  int      `json:"bound_user_count"`
}

// canManagePricingGroupUser enforces the user-management role boundary for grants.
func canManagePricingGroupUser(c *gin.Context, userID int) bool {
	user, err := model.GetUserById(userID, false)
	if err != nil {
		common.ApiError(c, err)
		return false
	}
	if !canManageTargetRole(c.GetInt("role"), user.Role) {
		common.ApiErrorI18n(c, i18n.MsgUserNoPermissionSameLevel)
		return false
	}
	return true
}

// GetUserPricingGroupsAdmin 返回某用户对全部定价分组的勾选与倍率（管理员）。
func GetUserPricingGroupsAdmin(c *gin.Context) {
	userId, err := strconv.Atoi(c.Param("id"))
	if err != nil || userId <= 0 {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if !canManagePricingGroupUser(c, userId) {
		return
	}
	groups, err := model.ListPricingGroups()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	rows, version, err := model.GetUserPricingGroupsForEdit(userId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	byName := make(map[string]model.UserPricingGroup, len(rows))
	for _, row := range rows {
		byName[row.GroupName] = row
	}
	counts, err := model.GetPricingGroupCounts()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	userStats, err := model.GetPricingGroupUserStats()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	avail, err := model.ListPricingGroupsWithRoutableModels()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	result := make([]userPricingGroupAdminRow, 0, len(groups))
	hiddenCount := 0
	for _, group := range groups {
		row, hasRow := byName[group.Name]
		// 只列「该用户已有授权」或「当前仍可新授权且启用」的分组。
		// 其余分组管理员既勾不上、也与该用户无关，却会把面板撑成一整张全部分组表。
		//
		// ⚠️ 保存是整表替换：不在 payload 里的行会被清理，所以被隐藏的
		// visible=false 历史行会在下一次保存时删除。这类行不参与路由也不参与
		// 计价，丢掉的只是「上次填过的倍率」。
		authorized := hasRow && row.Visible
		if !authorized && (!group.UserSelectable || group.Status != model.PricingGroupStatusEnabled) {
			hiddenCount++
			continue
		}
		item := userPricingGroupAdminRow{
			GroupName:      group.Name,
			Description:    group.Description,
			DefaultRatio:   group.DefaultRatio,
			CostRatio:      group.CostRatio,
			Status:         group.Status,
			UserSelectable: group.UserSelectable,
			PricingMode:    pricing_group_setting.PricingModeFixed,
			EffectiveRatio: group.DefaultRatio,
		}
		if c, ok := counts[group.Name]; ok {
			item.ChannelCount = c.ChannelCount
			item.ModelCount = c.ModelCount
		}
		if s, ok := userStats[group.Name]; ok {
			item.SpreadUserCount = s.SpreadUsers
			item.BoundUserCount = s.BoundUsers
		}
		if hasRow {
			item.Visible = row.Visible
			item.IsDefault = row.IsDefault
			item.PricingMode = pricing_group_setting.NormalizePricingMode(row.PricingMode)
			item.RatioOverride = row.RatioOverride
			item.RatioSpread = row.RatioSpread
			switch item.PricingMode {
			case pricing_group_setting.PricingModeSpread:
				if row.RatioSpread != nil {
					item.EffectiveRatio = math.Round((group.DefaultRatio+*row.RatioSpread)*10000) / 10000
					if item.EffectiveRatio < 0 {
						item.EffectiveRatio = 0
					}
				}
			default:
				if row.RatioOverride != nil {
					item.EffectiveRatio = *row.RatioOverride
				}
			}
		}
		hasAbility := avail[group.Name]
		item.HasAbility = hasAbility
		result = append(result, item)
	}
	// auto 不在 pricing_groups 表里，但切读前它属于用户可见集。
	// 列表必须把它带出来，否则编辑器整表保存会把 auto 授权一并清掉。
	if autoRow, hasAuto := byName["auto"]; hasAuto || len(setting.GetAutoGroups()) > 0 {
		item := userPricingGroupAdminRow{
			GroupName:      "auto",
			Description:    "自动",
			Status:         model.PricingGroupStatusEnabled,
			UserSelectable: true,
			PricingMode:    pricing_group_setting.PricingModeFixed,
			HasAbility:     len(setting.GetAutoGroups()) > 0,
		}
		if hasAuto {
			item.Visible = autoRow.Visible
			item.IsDefault = autoRow.IsDefault
			item.PricingMode = pricing_group_setting.NormalizePricingMode(autoRow.PricingMode)
			item.RatioOverride = autoRow.RatioOverride
			item.RatioSpread = autoRow.RatioSpread
		}
		result = append(result, item)
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    result,
		"version": version,
		// 读路径开关原本只能从仅超管可读的 /api/option/ 获取；这里把只读状态
		// 随授权接口一起下发，普通管理员据此决定是否展示授权编辑器。
		"pricing_group_v2_read": pricing_group_setting.IsPricingGroupV2ReadEnabled(),
		// 编辑器据此在前端拦住「生效倍率为 0」，否则后端会按分组逐行报错，
		// 整张表（含其它行的正常修改）一起失败。
		"allow_zero_ratio": pricing_group_setting.IsAllowZeroRatioEnabled(),
		// 被过滤掉的分组数（既未授权给该用户、也不再开放新授权）：前端提示一行，
		// 否则管理员会以为分组从系统里消失了。
		"hidden_group_count": hiddenCount,
	})
}

// pricingGroupDetailResp 定价分组配置抽屉的数据。
type pricingGroupDetailResp struct {
	Group           model.PricingGroup            `json:"group"`
	SpreadUserCount int                           `json:"spread_user_count"`
	BoundUserCount  int                           `json:"bound_user_count"`
	BoundUsers      []model.PricingGroupBoundUser `json:"bound_users"`
	Channels        []model.ChannelBasic          `json:"channels"`
}

// GetPricingGroupDetail 返回单个定价分组的配置详情（管理员）。
func GetPricingGroupDetail(c *gin.Context) {
	id, err := strconv.Atoi(c.Param("id"))
	if err != nil || id <= 0 {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	group, err := model.GetPricingGroupById(id)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	channels, err := model.ListPricingGroupChannels(group.Name)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	boundUsers, err := model.ListPricingGroupBoundUsers(group.Name)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	spreadUsers := 0
	for _, user := range boundUsers {
		if user.PricingMode == pricing_group_setting.PricingModeSpread {
			spreadUsers++
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data": pricingGroupDetailResp{
			Group:           *group,
			SpreadUserCount: spreadUsers,
			BoundUserCount:  len(boundUsers),
			BoundUsers:      boundUsers,
			Channels:        channels,
		},
	})
}

// MigratePricingGroups 执行一次性实体化：把用户分组承载的可见集与倍率展开到用户级。
func MigratePricingGroups(c *gin.Context) {
	if !pricing_group_setting.MigrationToolsEnabled {
		c.Status(http.StatusNotFound)
		return
	}
	report, err := service.MigrateUserPricingGroupsFromLegacy()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	recordManageAuditFor(c, 0, "pricing_group.migrate", map[string]interface{}{
		"users":         report.Users,
		"inserted_rows": report.InsertedRows,
		"empty_users":   report.EmptyUsers,
	})
	c.JSON(http.StatusOK, gin.H{"success": true, "message": "", "data": report})
}

type userPricingGroupUpdateRow struct {
	GroupName     string   `json:"group_name"`
	PricingMode   string   `json:"pricing_mode"`
	RatioOverride *float64 `json:"ratio_override"`
	RatioSpread   *float64 `json:"ratio_spread"`
	Visible       bool     `json:"visible"`
	IsDefault     bool     `json:"is_default"`
}

type userPricingGroupUpdateRequest struct {
	Rows []userPricingGroupUpdateRow `json:"rows"`
	// Version 读取授权时返回的版本号（乐观锁）。不带表示不校验，兼容旧客户端。
	Version *int64 `json:"version"`
}

// UpdateUserPricingGroupsAdmin 保存某用户的可见分组与倍率（唯一写入口，管理员）。
// 同时满足 v4：写入 AdminAuth + 审计、取值校验、可见≠有货提示。
func UpdateUserPricingGroupsAdmin(c *gin.Context) {
	userId, err := strconv.Atoi(c.Param("id"))
	if err != nil || userId <= 0 {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if !canManagePricingGroupUser(c, userId) {
		return
	}
	var req userPricingGroupUpdateRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil || (req.Version != nil && *req.Version < 0) {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	groups, err := model.ListPricingGroups()
	if err != nil {
		common.ApiError(c, err)
		return
	}
	byName := make(map[string]model.PricingGroup, len(groups))
	for _, group := range groups {
		byName[group.Name] = group
	}

	// 存量授权：直接用编辑基线（DB 直读、未走缓存）判断。
	// 混用缓存会让缓存窗口内刚授权的行被判为「未授权」而被过滤，
	// 紧接着的整表保存就会把它删掉。
	beforeRows, _, err := model.GetUserPricingGroupsForEdit(userId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	previouslyVisible := make(map[string]struct{}, len(beforeRows))
	for _, row := range beforeRows {
		if row.Visible {
			previouslyVisible[row.GroupName] = struct{}{}
		}
	}

	seen := make(map[string]struct{}, len(req.Rows))
	rows := make([]model.UserPricingGroup, 0, len(req.Rows))
	defaultCount := 0
	for _, item := range req.Rows {
		if _, ok := seen[item.GroupName]; ok {
			c.JSON(http.StatusOK, gin.H{"success": false, "message": i18n.T(c, i18n.MsgPricingGroupDuplicate, map[string]any{"Group": item.GroupName})})
			return
		}
		seen[item.GroupName] = struct{}{}
		if item.IsDefault {
			if !item.Visible {
				c.JSON(http.StatusOK, gin.H{"success": false, "message": i18n.T(c, i18n.MsgPricingGroupDefaultMustVisible, map[string]any{"Group": item.GroupName})})
				return
			}
			defaultCount++
			if defaultCount > 1 {
				c.JSON(http.StatusOK, gin.H{"success": false, "message": i18n.T(c, i18n.MsgPricingGroupSingleDefault)})
				return
			}
		}
		group, ok := byName[item.GroupName]
		isAuto := item.GroupName == "auto"
		if isAuto {
			// auto 是特殊分组，不在 pricing_groups 表里；只有后台启用了自动分组才允许授权。
			if item.Visible && len(setting.GetAutoGroups()) == 0 {
				c.JSON(http.StatusOK, gin.H{"success": false, "message": i18n.T(c, i18n.MsgPricingGroupAutoNotEnabled)})
				return
			}
		} else if !ok {
			c.JSON(http.StatusOK, gin.H{"success": false, "message": i18n.T(c, i18n.MsgPricingGroupNotExists, map[string]any{"Group": item.GroupName})})
			return
		}
		if !isAuto && item.Visible && !group.UserSelectable {
			if _, wasVisible := previouslyVisible[item.GroupName]; !wasVisible {
				c.JSON(http.StatusOK, gin.H{"success": false, "message": i18n.T(c, i18n.MsgPricingGroupNotSelectable, map[string]any{"Group": item.GroupName})})
				return
			}
		}
		if isAuto {
			// auto 没有倍率：固定倍率 + 空值，不参与倍率校验。
			rows = append(rows, model.UserPricingGroup{
				UserId:      userId,
				GroupName:   "auto",
				PricingMode: pricing_group_setting.PricingModeFixed,
				Visible:     item.Visible,
				IsDefault:   item.IsDefault,
			})
			continue
		}
		mode := pricing_group_setting.NormalizePricingMode(item.PricingMode)
		var ratioOverride, ratioSpread *float64
		if mode == pricing_group_setting.PricingModeSpread {
			ratioSpread = item.RatioSpread
		} else {
			ratioOverride = item.RatioOverride
		}
		rows = append(rows, model.UserPricingGroup{
			UserId:        userId,
			GroupName:     item.GroupName,
			PricingMode:   mode,
			RatioOverride: ratioOverride,
			RatioSpread:   ratioSpread,
			Visible:       item.Visible,
			IsDefault:     item.IsDefault,
		})
	}

	expectedVersion := int64(0)
	if req.Version != nil {
		expectedVersion = *req.Version
	} else {
		// 旧客户端不带版本：读取当前版本作为期望值，等效跳过乐观锁校验，
		// 保留「旧调用覆盖并发修改」的风险。
		expectedVersion, err = model.GetUserPricingGroupVersion(userId)
		if err != nil {
			common.ApiError(c, err)
			return
		}
	}

	if err := model.SaveUserPricingGroups(userId, rows, expectedVersion, func(change model.PricingGroupGrantChange) {
		recordManageAuditFor(c, userId, "user.pricing_groups_update", map[string]interface{}{
			"before": change.Before,
			"after":  change.After,
		})
	}); err != nil {
		if errors.Is(err, model.ErrPricingGroupVersionConflict) {
			// 带 code 而不是靠前端匹配文案：文案会变，错误码不会。
			c.JSON(http.StatusOK, gin.H{
				"success": false,
				"message": err.Error(),
				"code":    "pricing_group_version_conflict",
			})
			return
		}
		c.JSON(http.StatusOK, gin.H{"success": false, "message": pricingGroupErrorMessage(c, err)})
		return
	}

	// 可见≠有货：勾选了但没有可用渠道的分组，立刻返回给前端提示。
	// 停用分组单独提示：它能保存（保留历史授权），但不会参与路由。
	warnings := make([]string, 0)
	disabledWarnings := make([]string, 0)
	avail, availabilityErr := model.ListPricingGroupsWithRoutableModels()
	for _, row := range rows {
		if !row.Visible || row.GroupName == "auto" {
			continue
		}
		if group, ok := byName[row.GroupName]; ok && group.Status != model.PricingGroupStatusEnabled {
			disabledWarnings = append(disabledWarnings, row.GroupName)
			continue
		}
		if availabilityErr != nil {
			continue
		}
		hasAbility := avail[row.GroupName]
		if !hasAbility {
			warnings = append(warnings, row.GroupName)
		}
	}
	// 低于成本线：按用户生效倍率（固定倍率 / 基础+点差）与分组成本线比较，只提示不阻断。
	costWarnings := make([]string, 0)
	for _, row := range rows {
		if !row.Visible || row.GroupName == "auto" {
			continue
		}
		group, ok := byName[row.GroupName]
		if !ok || group.CostRatio <= 0 {
			continue
		}
		effective := group.DefaultRatio
		if pricing_group_setting.NormalizePricingMode(row.PricingMode) == pricing_group_setting.PricingModeSpread {
			if row.RatioSpread != nil {
				effective = group.DefaultRatio + *row.RatioSpread
			}
		} else if row.RatioOverride != nil {
			effective = *row.RatioOverride
		}
		if effective < group.CostRatio && effective > 0 {
			costWarnings = append(costWarnings, i18n.T(c, i18n.MsgPricingGroupBelowCost, map[string]any{
				"Group": row.GroupName, "Ratio": effective, "Cost": group.CostRatio,
			}))
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"success":           true,
		"message":           "",
		"warnings":          warnings,
		"disabled_warnings": disabledWarnings,
		"cost_warnings":     costWarnings,
	})
}

// copyUserPricingGroupsRequest 批量套用提交体。
type copyUserPricingGroupsRequest struct {
	SourceUserId int `json:"source_user_id"`
}

// CopyUserPricingGroupsAdmin 把源用户的定价分组授权整表复制给目标用户。
// POST /api/user/:id/pricing_groups/copy_from
func CopyUserPricingGroupsAdmin(c *gin.Context) {
	userId, err := strconv.Atoi(c.Param("id"))
	if err != nil || userId <= 0 {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	var req copyUserPricingGroupsRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil || req.SourceUserId <= 0 {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if !canManagePricingGroupUser(c, userId) || !canManagePricingGroupUser(c, req.SourceUserId) {
		return
	}
	if err := model.CopyUserPricingGroups(userId, req.SourceUserId, func(change model.PricingGroupGrantChange) {
		recordManageAuditFor(c, change.UserID, "user.pricing_groups_copy", map[string]interface{}{
			"source_user_id": req.SourceUserId, "before": change.Before, "after": change.After,
		})
	}); err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": pricingGroupErrorMessage(c, err)})
		return
	}
	version, err := model.GetUserPricingGroupVersion(userId)
	if err != nil {
		common.ApiError(c, err)
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"version": version,
	})
}

// batchCopyUserPricingGroupsRequest 按用户分组批量套用提交体。
type batchCopyUserPricingGroupsRequest struct {
	SourceUserId int    `json:"source_user_id"`
	UserGroup    string `json:"user_group"`
}

// BatchCopyUserPricingGroupsAdmin 把源用户的定价分组授权套用给某个用户分组下的全部用户。
// POST /api/user/batch_pricing_groups
func BatchCopyUserPricingGroupsAdmin(c *gin.Context) {
	var req batchCopyUserPricingGroupsRequest
	if err := common.DecodeJson(c.Request.Body, &req); err != nil || req.SourceUserId <= 0 {
		common.ApiErrorI18n(c, i18n.MsgInvalidParams)
		return
	}
	if !canManagePricingGroupUser(c, req.SourceUserId) {
		return
	}
	if role := c.GetInt("role"); role != common.RoleRootUser {
		var forbiddenCount int64
		// 排除源用户，也要排除操作者本人：管理员常常就在 default 分组里，
		// 不排除的话「批量套用到自己所在分组」会因为他自己而整体被拒。
		err := model.DB.Model(&model.User{}).
			Where(map[string]any{"group": strings.TrimSpace(req.UserGroup)}).
			Where("id <> ? AND id <> ? AND role >= ?", req.SourceUserId, c.GetInt("id"), role).
			Count(&forbiddenCount).Error
		if err != nil {
			common.ApiError(c, err)
			return
		}
		if forbiddenCount > 0 {
			common.ApiErrorI18n(c, i18n.MsgUserNoPermissionSameLevel)
			return
		}
	}
	appliedIDs := make([]int, 0)
	applied, err := model.BatchCopyUserPricingGroups(req.SourceUserId, req.UserGroup, func(change model.PricingGroupGrantChange) {
		appliedIDs = append(appliedIDs, change.UserID)
		recordManageAuditFor(c, change.UserID, "user.pricing_groups_batch_copy", map[string]interface{}{
			"source_user_id": req.SourceUserId, "user_group": strings.TrimSpace(req.UserGroup),
			"before": change.Before, "after": change.After,
		})
	})
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": pricingGroupErrorMessage(c, err), "applied": applied, "applied_user_ids": appliedIDs})
		return
	}
	c.JSON(http.StatusOK, gin.H{
		"success":          true,
		"message":          "",
		"applied":          applied,
		"applied_user_ids": appliedIDs,
	})
}
