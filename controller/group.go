package controller

import (
	"net/http"
	"sort"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
)

// GetGroups 管理端分组下拉的候选集合。
// 未切读时新表与旧 GroupRatio 取并集：管理员都能看到自己配置过的分组，
// 避免渠道页或令牌页漏掉另一种来源的分组名。
// 切读后旧配置已冻结，只返回定价分组表：并集会让管理员选到已删除的分组，
// 建成渠道后这些 ability 会被 v4 路由直接排除，模型永远不出现。
func GetGroups(c *gin.Context) {
	seen := make(map[string]struct{})
	groupNames := make([]string, 0)
	add := func(name string) {
		if _, ok := seen[name]; ok || name == "" {
			return
		}
		seen[name] = struct{}{}
		groupNames = append(groupNames, name)
	}
	groups, err := model.ListPricingGroups()
	if err != nil {
		c.JSON(http.StatusOK, gin.H{"success": false, "message": err.Error()})
		return
	}
	for _, group := range groups {
		add(group.Name)
	}
	if !service.PricingGroupV2ReadEnabled() {
		for groupName := range ratio_setting.GetGroupRatioCopy() {
			add(groupName)
		}
	}
	sort.Strings(groupNames)
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    groupNames,
	})
}

// GetUserGroups 用户端可见分组（v4：只读、只返回自己已授权的）。
//
// 数据源只有 user_pricing_groups（visible ∩ 分组存在 ∩ 分组启用），
// 不返回未授权分组名、他人倍率，也不隐式补「用户分组」；空集返回 {}。
func GetUserGroups(c *gin.Context) {
	userId := c.GetInt("id")
	userGroup, _ := model.GetUserGroup(userId, false)
	userRole := c.GetInt("role")

	usableGroups := make(map[string]map[string]interface{})
	for name, view := range service.GetUserPricingGroupViews(userId, userGroup, userRole) {
		usableGroups[name] = map[string]interface{}{
			"ratio": view.Ratio,
			"desc":  view.Desc,
		}
	}
	// auto 单独判定：只有显式授权时才出现。
	usable := service.GetUserUsableGroupsForDisplay(userId, userGroup, userRole)
	if desc, ok := usable["auto"]; ok {
		usableGroups["auto"] = map[string]interface{}{
			"ratio": "自动",
			"desc":  desc,
		}
	}
	c.JSON(http.StatusOK, gin.H{
		"success": true,
		"message": "",
		"data":    usableGroups,
	})
}
