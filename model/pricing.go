package model

import (
	"fmt"
	"slices"
	"strings"

	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/billing_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
)

type Pricing struct {
	ModelName                string                         `json:"model_name"`
	Description              string                         `json:"description,omitempty"`
	Icon                     string                         `json:"icon,omitempty"`
	Tags                     string                         `json:"tags,omitempty"`
	VendorID                 int                            `json:"vendor_id,omitempty"`
	VendorOfficialPriceBasis string                         `json:"vendor_official_price_basis,omitempty"`
	QuotaType                int                            `json:"quota_type"`
	ModelRatio               float64                        `json:"model_ratio"`
	ModelPrice               float64                        `json:"model_price"`
	OfficialModelRatio       float64                        `json:"official_model_ratio,omitempty"`
	OfficialModelPrice       float64                        `json:"official_model_price,omitempty"`
	OwnerBy                  string                         `json:"owner_by"`
	OfficialPriceBasis       string                         `json:"official_price_basis,omitempty"`
	CompletionRatio          float64                        `json:"completion_ratio"`
	CacheRatio               *float64                       `json:"cache_ratio,omitempty"`
	CreateCacheRatio         *float64                       `json:"create_cache_ratio,omitempty"`
	ImageRatio               *float64                       `json:"image_ratio,omitempty"`
	AudioRatio               *float64                       `json:"audio_ratio,omitempty"`
	AudioCompletionRatio     *float64                       `json:"audio_completion_ratio,omitempty"`
	EnableGroup              []string                       `json:"enable_groups"`
	SupportedEndpointTypes   []constant.EndpointType        `json:"supported_endpoint_types"`
	CustomEndpoints          map[string]common.EndpointInfo `json:"-"`
	BillingMode              string                         `json:"billing_mode,omitempty"`
	BillingExpr              string                         `json:"billing_expr,omitempty"`
	PricingVersion           string                         `json:"pricing_version,omitempty"`
}

type PricingVendor struct {
	ID                 int    `json:"id"`
	Name               string `json:"name"`
	Description        string `json:"description,omitempty"`
	Icon               string `json:"icon,omitempty"`
	OfficialPriceBasis string `json:"official_price_basis,omitempty"`
}

var (
	pricingMap           []Pricing
	vendorsList          []PricingVendor
	supportedEndpointMap map[string]common.EndpointInfo
	lastGetPricingTime   time.Time
	updatePricingLock    sync.Mutex

	// 缓存映射：模型名 -> 启用分组 / 计费类型
	modelEnableGroups     = make(map[string][]string)
	modelQuotaTypeMap     = make(map[string]int)
	modelEnableGroupsLock = sync.RWMutex{}
)

var (
	modelSupportEndpointTypes = make(map[string][]constant.EndpointType)
	modelSupportEndpointsLock = sync.RWMutex{}
)

func getDefaultModelRatio(model string) (float64, bool) {
	name := ratio_setting.FormatMatchingModelName(model)
	defaultRatios := ratio_setting.GetDefaultModelRatioMap()
	if ratio, ok := defaultRatios[name]; ok {
		return ratio, true
	}
	if strings.HasSuffix(name, ratio_setting.CompactModelSuffix) {
		ratio, ok := defaultRatios[ratio_setting.CompactWildcardModelKey]
		return ratio, ok
	}
	return 0, false
}

func getDefaultModelPrice(model string) (float64, bool) {
	name := ratio_setting.FormatMatchingModelName(model)
	defaultPrices := ratio_setting.GetDefaultModelPriceMap()
	if price, ok := defaultPrices[name]; ok {
		return price, true
	}
	if strings.HasSuffix(name, ratio_setting.CompactModelSuffix) {
		price, ok := defaultPrices[ratio_setting.CompactWildcardModelKey]
		return price, ok
	}
	return 0, false
}

func GetPricing() []Pricing {
	if time.Since(lastGetPricingTime) > time.Minute*1 || len(pricingMap) == 0 {
		updatePricingLock.Lock()
		defer updatePricingLock.Unlock()
		// Double check after acquiring the lock
		if time.Since(lastGetPricingTime) > time.Minute*1 || len(pricingMap) == 0 {
			modelSupportEndpointsLock.Lock()
			defer modelSupportEndpointsLock.Unlock()
			updatePricing()
		}
	}
	return pricingMap
}

func InvalidatePricingCache() {
	updatePricingLock.Lock()
	defer updatePricingLock.Unlock()

	pricingMap = nil
	vendorsList = nil
	lastGetPricingTime = time.Time{}
}

// GetVendors 返回当前定价接口使用到的供应商信息
func GetVendors() []PricingVendor {
	if time.Since(lastGetPricingTime) > time.Minute*1 || len(pricingMap) == 0 {
		// 保证先刷新一次
		GetPricing()
	}
	return vendorsList
}

func GetModelSupportEndpointTypes(model string) []constant.EndpointType {
	if model == "" {
		return make([]constant.EndpointType, 0)
	}
	modelSupportEndpointsLock.RLock()
	defer modelSupportEndpointsLock.RUnlock()
	if endpoints, ok := modelSupportEndpointTypes[model]; ok {
		return endpoints
	}
	return make([]constant.EndpointType, 0)
}

// 按「分组集合」缓存的可路由模型目录：价格页每次请求都要跑一次
// abilities ⋈ channels 聚合，成本远高于其余读取路径，且同一部署的分组集合
// 组合数量有限。
const pricingCatalogCacheMaxEntries = 64

type cachedPricingCatalogEntry struct {
	groupsByModel    map[string][]string
	endpointsByModel map[string][]constant.EndpointType
	generation       uint64
	// routingGeneration 同 cachedRoutableModelsEntry：渠道 / abilities 变化只递增
	// v4RoutingGeneration，只比对 pricingGroup 代次会让旧结果在 TTL 内一直命中。
	routingGeneration uint64
	expiresAt         time.Time
}

var (
	pricingCatalogCacheMu sync.RWMutex
	pricingCatalogCache   = map[string]cachedPricingCatalogEntry{}
)

// invalidatePricingCatalogCache 清空按分组集合缓存的可路由模型目录。
func invalidatePricingCatalogCache() {
	pricingCatalogCacheMu.Lock()
	defer pricingCatalogCacheMu.Unlock()
	pricingCatalogCache = map[string]cachedPricingCatalogEntry{}
}

// GetRoutablePricingCatalog derives model groups and endpoint types from the same
// enabled channel abilities used by v4 routing.
func GetRoutablePricingCatalog(groupNames []string) (map[string][]string, map[string][]constant.EndpointType, error) {
	groupsByModel := make(map[string][]string)
	endpointsByModel := make(map[string][]constant.EndpointType)
	if len(groupNames) == 0 {
		return groupsByModel, endpointsByModel, nil
	}

	// 缓存键用排序去重后的分组集合：调用方传进来的顺序不影响查询结果。
	sortedNames := slices.Clone(groupNames)
	slices.Sort(sortedNames)
	sortedNames = slices.Compact(sortedNames)
	cacheKey := strings.Join(sortedNames, "\x00")

	generation := PricingGroupCacheGeneration()
	pricingGroupCacheMu.RLock()
	routingGeneration := v4RoutingGeneration
	pricingGroupCacheMu.RUnlock()
	now := time.Now()
	pricingCatalogCacheMu.RLock()
	entry, cached := pricingCatalogCache[cacheKey]
	pricingCatalogCacheMu.RUnlock()
	if cached && entry.generation == generation &&
		entry.routingGeneration == routingGeneration && now.Before(entry.expiresAt) {
		// 深拷贝再返回：调用方会就地排序并改写这些切片，共享同一份会让并发请求互相踩。
		groupsCopy := make(map[string][]string, len(entry.groupsByModel))
		for name, groups := range entry.groupsByModel {
			groupsCopy[name] = append([]string(nil), groups...)
		}
		endpointsCopy := make(map[string][]constant.EndpointType, len(entry.endpointsByModel))
		for name, endpoints := range entry.endpointsByModel {
			endpointsCopy[name] = append([]constant.EndpointType(nil), endpoints...)
		}
		return groupsCopy, endpointsCopy, nil
	}

	var rows []struct {
		AbilityWithChannel
		Settings string
	}
	err := applyPricingGroupScope(DB.Table("abilities")).
		Select("abilities."+commonGroupCol+", abilities.model, abilities.channel_id, channels.type AS channel_type, CASE WHEN channels.type = ? THEN COALESCE(channels.settings, '') ELSE '' END AS settings", constant.ChannelTypeAdvancedCustom).
		Joins("JOIN channels ON channels.id = abilities.channel_id").
		Where("abilities."+commonGroupCol+" IN ? AND abilities.enabled = ? AND channels.status = ?", sortedNames, true, common.ChannelStatusEnabled).
		Order("abilities.channel_id").Scan(&rows).Error
	if err != nil {
		return nil, nil, err
	}
	configs := make(map[int]*dto.AdvancedCustomConfig)
	for _, row := range rows {
		if !slices.Contains(groupsByModel[row.Model], row.Group) {
			groupsByModel[row.Model] = append(groupsByModel[row.Model], row.Group)
		}
		if row.ChannelType == constant.ChannelTypeAdvancedCustom {
			if _, loaded := configs[row.ChannelId]; !loaded {
				var settings dto.ChannelOtherSettings
				_ = common.UnmarshalJsonStr(row.Settings, &settings)
				configs[row.ChannelId] = settings.AdvancedCustom
			}
			if configs[row.ChannelId] == nil {
				continue
			}
		}
		for _, endpoint := range getPricingEndpointTypesForAbility(row.AbilityWithChannel, configs) {
			if !slices.Contains(endpointsByModel[row.Model], endpoint) {
				endpointsByModel[row.Model] = append(endpointsByModel[row.Model], endpoint)
			}
		}
	}

	// 入缓存的是深拷贝：返回值会交给调用方排序 / 改写，直接缓存同一份会被踩。
	cachedGroups := make(map[string][]string, len(groupsByModel))
	for name, groups := range groupsByModel {
		cachedGroups[name] = append([]string(nil), groups...)
	}
	cachedEndpoints := make(map[string][]constant.EndpointType, len(endpointsByModel))
	for name, endpoints := range endpointsByModel {
		cachedEndpoints[name] = append([]constant.EndpointType(nil), endpoints...)
	}
	// 写回前再取一次两个代次：查询期间可能刚好发生过失效，写回去等于把旧结果
	// 钉在缓存里。先取代次再拿缓存锁，避免两把锁嵌套。
	pricingGroupCacheMu.RLock()
	currentGeneration := pricingGroupCacheGeneration
	currentRoutingGeneration := v4RoutingGeneration
	pricingGroupCacheMu.RUnlock()
	pricingCatalogCacheMu.Lock()
	if currentGeneration == generation && currentRoutingGeneration == routingGeneration {
		if len(pricingCatalogCache) >= pricingCatalogCacheMaxEntries {
			pricingCatalogCache = map[string]cachedPricingCatalogEntry{}
		}
		pricingCatalogCache[cacheKey] = cachedPricingCatalogEntry{
			groupsByModel:     cachedGroups,
			endpointsByModel:  cachedEndpoints,
			generation:        generation,
			routingGeneration: routingGeneration,
			expiresAt:         now.Add(pricingGroupCacheTTL()),
		}
	}
	pricingCatalogCacheMu.Unlock()
	return groupsByModel, endpointsByModel, nil
}

func getPricingEndpointTypesForAbility(ability AbilityWithChannel, advancedCustomConfigs map[int]*dto.AdvancedCustomConfig) []constant.EndpointType {
	if ability.ChannelType != constant.ChannelTypeAdvancedCustom {
		return common.GetEndpointTypesByChannelType(ability.ChannelType, ability.Model)
	}
	if config := advancedCustomConfigs[ability.ChannelId]; config != nil {
		return config.SupportedEndpointTypesForModel(ability.Model)
	}
	return common.GetEndpointTypesByChannelType(ability.ChannelType, ability.Model)
}

// loadPricingAdvancedCustomConfigs runs inside updatePricing while
// updatePricingLock is held, and nests channelSyncLock.RLock. This defines the
// global lock order updatePricingLock -> channelSyncLock: any code path holding
// channelSyncLock must release it before touching the pricing cache (see
// InitChannelCache / CacheUpdateChannel), otherwise it deadlocks.
// The returned configs are pointers shared with the channel cache; they are
// replaced wholesale on update and never mutated in place, so reading them after
// RUnlock is safe.
func loadPricingAdvancedCustomConfigs(enableAbilities []AbilityWithChannel) map[int]*dto.AdvancedCustomConfig {
	channelIDs := make([]int, 0)
	seen := make(map[int]struct{})
	for _, ability := range enableAbilities {
		if ability.ChannelType != constant.ChannelTypeAdvancedCustom {
			continue
		}
		if _, exists := seen[ability.ChannelId]; exists {
			continue
		}
		seen[ability.ChannelId] = struct{}{}
		channelIDs = append(channelIDs, ability.ChannelId)
	}
	if len(channelIDs) == 0 {
		return nil
	}

	configs := make(map[int]*dto.AdvancedCustomConfig, len(channelIDs))
	if common.MemoryCacheEnabled {
		channelSyncLock.RLock()
		defer channelSyncLock.RUnlock()
		for _, channelID := range channelIDs {
			if config := channel2advancedCustomConfig[channelID]; config != nil {
				configs[channelID] = config
			}
		}
		return configs
	}

	for _, channelID := range channelIDs {
		channel, err := CacheGetChannel(channelID)
		if err != nil {
			common.SysLog(fmt.Sprintf("load advanced custom channel settings error: channel_id=%d, error=%v", channelID, err))
			continue
		}
		if channel.Type != constant.ChannelTypeAdvancedCustom {
			continue
		}
		if config := channel.GetOtherSettings().AdvancedCustom; config != nil {
			configs[channelID] = config
		}
	}
	return configs
}

func appendPricingEndpoint(endpoints []string, endpoint string) []string {
	if endpoint == "" || common.StringsContains(endpoints, endpoint) {
		return endpoints
	}
	return append(endpoints, endpoint)
}

func updatePricing() {
	//modelRatios := common.GetModelRatios()
	enableAbilities, err := GetAllEnableAbilityWithChannels()
	if err != nil {
		common.SysLog(fmt.Sprintf("GetAllEnableAbilityWithChannels error: %v", err))
		return
	}
	// 预加载模型元数据与供应商一次，避免循环查询
	var allMeta []Model
	_ = DB.Find(&allMeta).Error
	metaMap := make(map[string]*Model)
	prefixList := make([]*Model, 0)
	suffixList := make([]*Model, 0)
	containsList := make([]*Model, 0)
	for i := range allMeta {
		m := &allMeta[i]
		if m.NameRule == NameRuleExact {
			metaMap[m.ModelName] = m
		} else {
			switch m.NameRule {
			case NameRulePrefix:
				prefixList = append(prefixList, m)
			case NameRuleSuffix:
				suffixList = append(suffixList, m)
			case NameRuleContains:
				containsList = append(containsList, m)
			}
		}
	}

	// 将非精确规则模型匹配到 metaMap
	for _, m := range prefixList {
		for _, pricingModel := range enableAbilities {
			if strings.HasPrefix(pricingModel.Model, m.ModelName) {
				if _, exists := metaMap[pricingModel.Model]; !exists {
					metaMap[pricingModel.Model] = m
				}
			}
		}
	}
	for _, m := range suffixList {
		for _, pricingModel := range enableAbilities {
			if strings.HasSuffix(pricingModel.Model, m.ModelName) {
				if _, exists := metaMap[pricingModel.Model]; !exists {
					metaMap[pricingModel.Model] = m
				}
			}
		}
	}
	for _, m := range containsList {
		for _, pricingModel := range enableAbilities {
			if strings.Contains(pricingModel.Model, m.ModelName) {
				if _, exists := metaMap[pricingModel.Model]; !exists {
					metaMap[pricingModel.Model] = m
				}
			}
		}
	}

	// 预加载供应商
	var vendors []Vendor
	_ = DB.Find(&vendors).Error
	vendorMap := make(map[int]*Vendor)
	for i := range vendors {
		vendorMap[vendors[i].Id] = &vendors[i]
	}

	// 初始化默认供应商映射
	initDefaultVendorMapping(metaMap, vendorMap, enableAbilities)

	// 构建对前端友好的供应商列表
	vendorsList = make([]PricingVendor, 0, len(vendorMap))
	for _, v := range vendorMap {
		vendorsList = append(vendorsList, PricingVendor{
			ID:                 v.Id,
			Name:               v.Name,
			Description:        v.Description,
			Icon:               v.Icon,
			OfficialPriceBasis: DefaultOfficialPriceBasis(v.OfficialPriceBasis),
		})
	}

	modelGroupsMap := make(map[string]*types.Set[string])

	for _, ability := range enableAbilities {
		groups, ok := modelGroupsMap[ability.Model]
		if !ok {
			groups = types.NewSet[string]()
			modelGroupsMap[ability.Model] = groups
		}
		groups.Add(ability.Group)
	}

	//这里使用切片而不是Set，因为一个模型可能支持多个端点类型，并且第一个端点是优先使用端点
	modelSupportEndpointsStr := make(map[string][]string)
	advancedCustomConfigs := loadPricingAdvancedCustomConfigs(enableAbilities)

	// 先根据已有能力填充原生端点
	for _, ability := range enableAbilities {
		endpoints := modelSupportEndpointsStr[ability.Model]
		channelTypes := getPricingEndpointTypesForAbility(ability, advancedCustomConfigs)
		for _, channelType := range channelTypes {
			if !common.StringsContains(endpoints, string(channelType)) {
				endpoints = append(endpoints, string(channelType))
			}
		}
		modelSupportEndpointsStr[ability.Model] = endpoints
	}

	// 再补充模型自定义端点：若配置有效则追加到已有推断，不再裁剪渠道真实能力
	customEndpointsByModel := make(map[string]map[string]common.EndpointInfo)
	for modelName, meta := range metaMap {
		if strings.TrimSpace(meta.Endpoints) == "" {
			continue
		}
		var raw map[string]interface{}
		if err := common.Unmarshal([]byte(meta.Endpoints), &raw); err == nil {
			endpoints := modelSupportEndpointsStr[modelName]
			custom := make(map[string]common.EndpointInfo)
			for k, v := range raw {
				if k == "" {
					continue
				}
				ep := common.EndpointInfo{Method: "POST"}
				switch val := v.(type) {
				case string:
					ep.Path = val
				case map[string]interface{}:
					ep.Path, _ = val["path"].(string)
					if method, ok := val["method"].(string); ok {
						ep.Method = strings.ToUpper(method)
					}
				default:
					continue
				}
				custom[k] = ep
				endpoints = appendPricingEndpoint(endpoints, k)
			}
			customEndpointsByModel[modelName] = custom
			if len(endpoints) > 0 {
				modelSupportEndpointsStr[modelName] = endpoints
			}
		}
	}

	modelSupportEndpointTypes = make(map[string][]constant.EndpointType)
	for model, endpoints := range modelSupportEndpointsStr {
		supportedEndpoints := make([]constant.EndpointType, 0)
		for _, endpointStr := range endpoints {
			endpointType := constant.EndpointType(endpointStr)
			supportedEndpoints = append(supportedEndpoints, endpointType)
		}
		modelSupportEndpointTypes[model] = supportedEndpoints
	}

	// 构建全局 supportedEndpointMap（默认 + 自定义覆盖）
	supportedEndpointMap = make(map[string]common.EndpointInfo)
	// 1. 默认端点
	for _, endpoints := range modelSupportEndpointTypes {
		for _, et := range endpoints {
			if info, ok := common.GetDefaultEndpointInfo(et); ok {
				if _, exists := supportedEndpointMap[string(et)]; !exists {
					supportedEndpointMap[string(et)] = info
				}
			}
		}
	}
	// 2. 自定义端点（models 表）覆盖默认
	for _, meta := range metaMap {
		if strings.TrimSpace(meta.Endpoints) == "" {
			continue
		}
		var raw map[string]interface{}
		if err := common.Unmarshal([]byte(meta.Endpoints), &raw); err == nil {
			for k, v := range raw {
				switch val := v.(type) {
				case string:
					supportedEndpointMap[k] = common.EndpointInfo{Path: val, Method: "POST"}
				case map[string]interface{}:
					ep := common.EndpointInfo{Method: "POST"}
					if p, ok := val["path"].(string); ok {
						ep.Path = p
					}
					if m, ok := val["method"].(string); ok {
						ep.Method = strings.ToUpper(m)
					}
					supportedEndpointMap[k] = ep
				default:
					// ignore unsupported types
				}
			}
		}
	}

	pricingMap = make([]Pricing, 0)
	for model, groups := range modelGroupsMap {
		pricing := Pricing{
			ModelName:                model,
			EnableGroup:              groups.Items(),
			SupportedEndpointTypes:   modelSupportEndpointTypes[model],
			OfficialPriceBasis:       OfficialPriceBasisConsumeUSDExchangeRate,
			VendorOfficialPriceBasis: OfficialPriceBasisConsumeUSDExchangeRate,
			CustomEndpoints:          customEndpointsByModel[model],
		}

		// 补充模型元数据（描述、标签、供应商、状态）
		if meta, ok := metaMap[model]; ok {
			// 若模型被禁用(status!=1)，则直接跳过，不返回给前端
			if meta.Status != 1 {
				continue
			}
			pricing.Description = meta.Description
			pricing.Icon = meta.Icon
			pricing.Tags = meta.Tags
			pricing.VendorID = meta.VendorID
			pricing.OfficialPriceBasis = DefaultOfficialPriceBasis(meta.OfficialPriceBasis)
			if vendor, ok := vendorMap[meta.VendorID]; ok && vendor != nil {
				pricing.VendorOfficialPriceBasis = DefaultOfficialPriceBasis(vendor.OfficialPriceBasis)
			}
		}
		modelPrice, findPrice := ratio_setting.GetModelPrice(model, false)
		if findPrice {
			pricing.ModelPrice = modelPrice
			pricing.QuotaType = 1
			if officialPrice, ok := getDefaultModelPrice(model); ok {
				pricing.OfficialModelPrice = officialPrice
			}
		} else {
			modelRatio, _, _ := ratio_setting.GetModelRatio(model)
			pricing.ModelRatio = modelRatio
			pricing.CompletionRatio = ratio_setting.GetCompletionRatio(model)
			pricing.QuotaType = 0
			if officialRatio, ok := getDefaultModelRatio(model); ok {
				pricing.OfficialModelRatio = officialRatio
			}
		}
		if cacheRatio, ok := ratio_setting.GetCacheRatio(model); ok {
			pricing.CacheRatio = &cacheRatio
		}
		if createCacheRatio, ok := ratio_setting.GetCreateCacheRatio(model); ok {
			pricing.CreateCacheRatio = &createCacheRatio
		}
		if imageRatio, ok := ratio_setting.GetImageRatio(model); ok {
			pricing.ImageRatio = &imageRatio
		}
		if ratio_setting.ContainsAudioRatio(model) {
			audioRatio := ratio_setting.GetAudioRatio(model)
			pricing.AudioRatio = &audioRatio
		}
		if ratio_setting.ContainsAudioCompletionRatio(model) {
			audioCompletionRatio := ratio_setting.GetAudioCompletionRatio(model)
			pricing.AudioCompletionRatio = &audioCompletionRatio
		}
		if billingMode := billing_setting.GetBillingMode(model); billingMode == "tiered_expr" {
			if expr, ok := billing_setting.GetBillingExpr(model); ok && strings.TrimSpace(expr) != "" {
				pricing.BillingMode = billingMode
				pricing.BillingExpr = expr
			}
		}
		pricingMap = append(pricingMap, pricing)
	}

	// 防止大更新后数据不通用
	if len(pricingMap) > 0 {
		pricingMap[0].PricingVersion = "9f6d1d3d2d7e4c0aa9f7fb7a7f1a6d21"
	}

	// 刷新缓存映射，供高并发快速查询
	modelEnableGroupsLock.Lock()
	modelEnableGroups = make(map[string][]string)
	modelQuotaTypeMap = make(map[string]int)
	for _, p := range pricingMap {
		modelEnableGroups[p.ModelName] = p.EnableGroup
		modelQuotaTypeMap[p.ModelName] = p.QuotaType
	}
	modelEnableGroupsLock.Unlock()

	lastGetPricingTime = time.Now()
}

// GetSupportedEndpointMap 返回全局端点到路径的映射
func GetSupportedEndpointMap() map[string]common.EndpointInfo {
	return supportedEndpointMap
}
