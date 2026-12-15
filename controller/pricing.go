package controller

import (
	"maps"
	"slices"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
)

func filterPricingByUsableGroups(pricing []model.Pricing, usableGroup map[string]string, v4 bool, autoCandidates ...string) []model.Pricing {
	if len(pricing) == 0 {
		return pricing
	}
	if len(usableGroup) == 0 {
		return []model.Pricing{}
	}

	if v4 {
		groupNames := slices.Collect(maps.Keys(usableGroup))
		groupNames = slices.DeleteFunc(groupNames, func(name string) bool { return name == "auto" })
		if _, hasAuto := usableGroup["auto"]; hasAuto {
			// Expanded groups scope only the price catalog; explicit grants stay unchanged.
			groupNames = append(groupNames, autoCandidates...)
			slices.Sort(groupNames)
			groupNames = slices.Compact(groupNames)
		}
		groupsByModel, endpointsByModel, err := model.GetRoutablePricingCatalog(groupNames)
		if err != nil {
			common.SysError("load routable pricing catalog: " + err.Error())
			return []model.Pricing{}
		}
		filtered := make([]model.Pricing, 0, len(pricing))
		for _, item := range pricing {
			groups := groupsByModel[item.ModelName]
			if len(groups) == 0 {
				continue
			}
			slices.Sort(groups)
			item.EnableGroup = groups
			item.SupportedEndpointTypes = endpointsByModel[item.ModelName]
			for _, name := range slices.Sorted(maps.Keys(item.CustomEndpoints)) {
				endpoint := constant.EndpointType(name)
				if !slices.Contains(item.SupportedEndpointTypes, endpoint) {
					item.SupportedEndpointTypes = append(item.SupportedEndpointTypes, endpoint)
				}
			}
			filtered = append(filtered, item)
		}
		return filtered
	}
	filtered := make([]model.Pricing, 0, len(pricing))
	for _, item := range pricing {
		if common.StringsContains(item.EnableGroup, "all") {
			filtered = append(filtered, item)
			continue
		}
		for _, group := range item.EnableGroup {
			if _, ok := usableGroup[group]; ok {
				filtered = append(filtered, item)
				break
			}
		}
	}
	return filtered
}

func GetPricing(c *gin.Context) {
	pricing := model.GetPricing()
	userId, exists := c.Get("id")
	usableGroup := map[string]string{}
	displayUsableGroup := map[string]string{}
	groupRatio := map[string]float64{}
	for s, f := range ratio_setting.GetGroupRatioCopy() {
		groupRatio[s] = f
	}
	var group string
	userIdValue := 0
	userRole := common.RoleGuestUser
	topupGroupRatio := 1.0
	if exists {
		userIdValue = userId.(int)
		user, err := model.GetUserCache(userIdValue)
		if err == nil {
			group = user.Group
			userRole = user.Role
			if ratio := common.GetTopupGroupRatio(group); ratio > 0 {
				topupGroupRatio = ratio
			}
		}
	}

	usableGroup = service.GetUserUsableGroups(userIdValue, group, userRole)
	displayUsableGroup = service.GetUserUsableGroupsForDisplay(userIdValue, group, userRole)
	supportedEndpoints := model.GetSupportedEndpointMap()
	// auto 授权不展开进可见集，候选单独算：模型目录与倍率表都要用它补齐。
	var autoCandidates []string
	if userRole < common.RoleRootUser {
		v4 := service.UsesV4Pricing(userIdValue, group)
		if v4 {
			usableGroup = displayUsableGroup
			autoCandidates = service.GetUserAutoGroupForMode(userIdValue, group, userRole, true)
		}
		pricing = filterPricingByUsableGroups(pricing, usableGroup, v4, autoCandidates...)
		if v4 {
			scopedEndpoints := make(map[string]common.EndpointInfo)
			for _, item := range pricing {
				for _, endpoint := range item.SupportedEndpointTypes {
					if info, ok := common.GetDefaultEndpointInfo(endpoint); ok {
						scopedEndpoints[string(endpoint)] = info
					}
				}
			}
			for _, item := range pricing {
				maps.Copy(scopedEndpoints, item.CustomEndpoints)
			}
			supportedEndpoints = scopedEndpoints
		}
	}
	// check groupRatio contains displayUsableGroup
	for group := range ratio_setting.GetGroupRatioCopy() {
		if _, ok := displayUsableGroup[group]; !ok {
			delete(groupRatio, group)
		}
	}
	v4Pricing := service.UsesV4Pricing(userIdValue, group)
	for g := range displayUsableGroup {
		if g == "auto" {
			continue
		}
		// 旧路径（含回滚态）与改造前一致：只展示 GroupRatio 里仍存在的分组。
		if !v4Pricing && !ratio_setting.ContainsGroupRatio(g) {
			continue
		}
		// 展示倍率与结算倍率同源（v4）：直接取唯一取值函数，不在这里算第二遍。
		ratio, _ := service.EffectiveGroupRatio(userIdValue, group, g)
		groupRatio[g] = ratio
	}
	// auto 候选组的模型已经展开进目录，倍率也必须补齐：否则前端拿不到倍率会按 1
	// 展示，与实际结算用 EffectiveGroupRatio 算出的价格不一致。
	for _, g := range autoCandidates {
		if g == "auto" {
			continue
		}
		if _, ok := groupRatio[g]; ok {
			continue
		}
		ratio, _ := service.EffectiveGroupRatio(userIdValue, group, g)
		groupRatio[g] = ratio
	}

	var pricingData interface{} = pricing
	if active, rate := settlementUSDRate(c); active {
		// 按量计费的 输入/输出/缓存 价格由前端用 model_ratio 派生（price = model_ratio×2×group_ratio×相对倍率），
		// 故换算 model_ratio 即让三者一并 ÷ 汇率；completion_ratio/cache_ratio 是相对倍率不能动。
		// 按次计费的固定价由 model_price 派生，一并换算。group_ratio 是展示用倍率，保持不变。
		pricingData = convertStructsForSettlement(pricing, rate, "model_ratio", "model_price", "official_model_price")
	}

	c.JSON(200, gin.H{
		"success":                         true,
		"data":                            pricingData,
		"vendors":                         model.GetVendors(),
		"group_ratio":                     groupRatio,
		"usable_group":                    displayUsableGroup,
		"supported_endpoint":              supportedEndpoints,
		"auto_groups":                     service.GetUserAutoGroup(userIdValue, group, userRole),
		"topup_group_ratio":               topupGroupRatio,
		"consume_usd_exchange_rate":       operation_setting.GetConsumeUSDExchangeRate(),
		"pricing_discount_column_enabled": common.PricingDiscountColumnEnabled,
		"pricing_version":                 "9f6d1d3d2d7e4c0aa9f7fb7a7f1a6d21",
	})
}

func ResetModelRatio(c *gin.Context) {
	defaultStr := ratio_setting.DefaultModelRatio2JSONString()
	err := model.UpdateOption("ModelRatio", defaultStr)
	if err != nil {
		c.JSON(200, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}
	err = ratio_setting.UpdateModelRatioByJSONString(defaultStr)
	if err != nil {
		c.JSON(200, gin.H{
			"success": false,
			"message": err.Error(),
		})
		return
	}
	c.JSON(200, gin.H{
		"success": true,
		"message": "重置模型倍率成功",
	})
}
