package model

import (
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/relaykit/dto"

	"github.com/samber/lo"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type Ability struct {
	Group     string  `json:"group" gorm:"type:varchar(64);primaryKey;autoIncrement:false"`
	Model     string  `json:"model" gorm:"type:varchar(255);primaryKey;autoIncrement:false"`
	ChannelId int     `json:"channel_id" gorm:"primaryKey;autoIncrement:false;index"`
	Enabled   bool    `json:"enabled"`
	Priority  *int64  `json:"priority" gorm:"bigint;default:0;index"`
	Weight    uint    `json:"weight" gorm:"default:0;index"`
	Tag       *string `json:"tag" gorm:"index"`
	// Source 为空表示由渠道配置生成，非空值保留用于识别历史绑定记录。
	Source string `json:"source" gorm:"type:varchar(16);default:''"`
}

type AbilityWithChannel struct {
	Ability
	ChannelType int `json:"channel_type"`
}

func GetAllEnableAbilityWithChannels() ([]AbilityWithChannel, error) {
	var abilities []AbilityWithChannel
	err := scopeChannelAbilities(DB.Table("abilities")).
		Select("abilities.*, channels.type as channel_type").
		Joins("left join channels on abilities.channel_id = channels.id").
		Where("abilities.enabled = ?", true).
		Scan(&abilities).Error
	return abilities, err
}

func GetGroupEnabledModels(group string) []string {
	var models []string
	// Find distinct models
	scopeRoutingAbilities(DB.Model(&Ability{}), false).Where(commonGroupCol+" = ? and enabled = ?", group, true).
		Distinct("model").Pluck("model", &models)
	return models
}

// GetRoutablePricingGroupModels applies the same model and channel rules as channel selection.
func GetRoutablePricingGroupModels(group string) []string {
	models, err := ListRoutablePricingGroupModels(group)
	if err != nil {
		common.SysError("list routable pricing models: " + err.Error())
	}
	return models
}

// routableModelsCacheMaxEntries 是按分组缓存的条目上限：超过就整体清空，
// 避免长跑实例内存随「被访问过的分组数」单调增长。
const routableModelsCacheMaxEntries = 512

type cachedRoutableModelsEntry struct {
	models     []string
	generation uint64
	// routingGeneration 是写这份缓存时的 v4 路由代次。只记 pricingGroup 代次不够：
	// 渠道 / abilities 变化只递增 v4RoutingGeneration，失效前开始、失效后完成的查询
	// 会用旧结果写回，之后整个 TTL 都读到过期数据。
	routingGeneration uint64
	expiresAt         time.Time
}

var (
	routableModelsCacheMu sync.RWMutex
	routableModelsCache   = map[string]cachedRoutableModelsEntry{}
)

// invalidateRoutableModelsCache 清空按分组的可路由模型缓存。
// 由渠道 / abilities 变化与定价分组写路径触发。
func invalidateRoutableModelsCache() {
	routableModelsCacheMu.Lock()
	defer routableModelsCacheMu.Unlock()
	routableModelsCache = map[string]cachedRoutableModelsEntry{}
}

// ListRoutablePricingGroupModels 返回分组下可路由的模型（去重）。
//
// 结果按分组缓存：/v1/models 与 /v1/models/{id} 会按分组逐个调用它，
// 不缓存时是 O(分组数) 条 SQL，而这是客户端启动即调的高频接口。
// 缓存挂 pricingGroupCacheGeneration：定价分组写路径与渠道变化都会让它失效，
// TTL 只兜底丢失的广播。
func ListRoutablePricingGroupModels(group string) ([]string, error) {
	generation := PricingGroupCacheGeneration()
	pricingGroupCacheMu.RLock()
	routingGeneration := v4RoutingGeneration
	pricingGroupCacheMu.RUnlock()
	now := time.Now()
	routableModelsCacheMu.RLock()
	entry, cached := routableModelsCache[group]
	routableModelsCacheMu.RUnlock()
	if cached && entry.generation == generation &&
		entry.routingGeneration == routingGeneration && now.Before(entry.expiresAt) {
		return append([]string(nil), entry.models...), nil
	}

	models := make([]string, 0)
	if _, err := GetPricingGroupByName(group); err != nil {
		if !errors.Is(err, gorm.ErrRecordNotFound) {
			return nil, err
		}
	} else {
		err = scopeRoutingAbilities(DB.Model(&Ability{}), true).
			Where("abilities."+commonGroupCol+" = ? AND abilities.enabled = ?", group, true).
			Distinct("abilities.model").Pluck("abilities.model", &models).Error
		if err != nil {
			return nil, err
		}
	}

	// 写回前再取一次两个代次：查询期间可能刚好发生过失效，这时写回去等于把
	// 旧结果钉在缓存里，整个 TTL（有 Redis 10s / 无 Redis 1s）都会读到过期数据。
	// 先取代次再拿缓存锁，避免两把锁嵌套。
	pricingGroupCacheMu.RLock()
	currentGeneration := pricingGroupCacheGeneration
	currentRoutingGeneration := v4RoutingGeneration
	pricingGroupCacheMu.RUnlock()
	routableModelsCacheMu.Lock()
	if currentGeneration == generation && currentRoutingGeneration == routingGeneration {
		if len(routableModelsCache) >= routableModelsCacheMaxEntries {
			routableModelsCache = map[string]cachedRoutableModelsEntry{}
		}
		routableModelsCache[group] = cachedRoutableModelsEntry{
			models:            append([]string(nil), models...),
			generation:        generation,
			routingGeneration: routingGeneration,
			expiresAt:         now.Add(pricingGroupCacheTTL()),
		}
	}
	routableModelsCacheMu.Unlock()
	return models, nil
}

// ListPricingGroupsWithRoutableModels 返回当前有可路由模型的定价分组集合（键=分组名，值恒为 true）。
// 条件与逐组的 CheckPricingGroupAvailability 完全一致。
func ListPricingGroupsWithRoutableModels() (map[string]bool, error) {
	var groups []string
	err := scopeRoutingAbilities(DB.Model(&Ability{}), true).
		Where("abilities.enabled = ?", true).
		Distinct("abilities."+commonGroupCol).
		Pluck("abilities."+commonGroupCol, &groups).Error
	if err != nil {
		return nil, err
	}
	available := make(map[string]bool, len(groups))
	for _, group := range groups {
		available[group] = true
	}
	return available, nil
}

func GetEnabledModels() []string {
	var models []string
	// Find distinct models
	scopeChannelAbilities(DB.Model(&Ability{})).Where("enabled = ?", true).Distinct("model").Pluck("model", &models)
	return models
}

func GetAllEnableAbilities() []Ability {
	var abilities []Ability
	scopeChannelAbilities(DB.Model(&Ability{})).Find(&abilities, "enabled = ?", true)
	return abilities
}

// applyPricingGroupScope uses the abilities generated from channel configuration.
func applyPricingGroupScope(query *gorm.DB) *gorm.DB {
	return scopeChannelAbilities(query).Where(
		"EXISTS (SELECT 1 FROM pricing_groups pg WHERE pg.name = abilities."+commonGroupCol+" AND pg.status = ?)",
		PricingGroupStatusEnabled,
	)
}

func scopeChannelAbilities(query *gorm.DB) *gorm.DB {
	return query.Where("abilities.model <> '' AND (abilities.source IS NULL OR abilities.source = '')")
}

// NormalizeAbilitySource 把新增 source 列在老行上的 NULL 归一成空串，
// 与「渠道自身配置」的语义保持一致（SQLite/PG 补列时是 NULL，MySQL 是 ”）。
func NormalizeAbilitySource() error {
	return DB.Model(&Ability{}).Where("source IS NULL").Update("source", "").Error
}

func scopeRoutingAbilities(query *gorm.DB, v4 bool) *gorm.DB {
	if v4 {
		return applyPricingGroupScope(query).Where("EXISTS (SELECT 1 FROM channels c WHERE c.id = abilities.channel_id AND c.status = ?)", common.ChannelStatusEnabled)
	}
	return scopeChannelAbilities(query)
}

// ListRoutingAbilities returns the candidates and selection inputs for cutover comparison.
func ListRoutingAbilities(db *gorm.DB, v4 bool) ([]Ability, error) {
	var abilities []Ability
	if common.MemoryCacheEnabled && !v4 {
		var channels []Channel
		if err := db.Select("id", "group", "models", "priority", "weight").
			Where("status = ?", common.ChannelStatusEnabled).Find(&channels).Error; err != nil {
			return nil, err
		}
		for _, channel := range channels {
			for _, group := range strings.Split(channel.Group, ",") {
				for _, model := range strings.Split(channel.Models, ",") {
					if model == "" {
						continue
					}
					abilities = append(abilities, Ability{Group: group, Model: model, ChannelId: channel.Id,
						Priority: channel.Priority, Weight: uint(channel.GetWeight())})
				}
			}
		}
		return abilities, nil
	}
	query := scopeRoutingAbilities(db.Model(&Ability{}), v4).Where("abilities.enabled = ?", true)
	if common.MemoryCacheEnabled {
		query = query.Select("abilities." + commonGroupCol + ", abilities.model, abilities.channel_id, channels.priority, channels.weight").
			Joins("JOIN channels ON channels.id = abilities.channel_id")
	}
	err := query.Find(&abilities).Error
	return abilities, err
}

func getPriority(group string, model string, retry int, v4 bool) (int, error) {

	var priorities []int
	query := DB.Model(&Ability{}).
		Select("DISTINCT(priority)").
		Where(commonGroupCol+" = ? and model = ? and enabled = ?", group, model, true)
	err := scopeRoutingAbilities(query, v4).
		Order("priority DESC").              // 按优先级降序排序
		Pluck("priority", &priorities).Error // Pluck用于将查询的结果直接扫描到一个切片中

	if err != nil {
		// 处理错误
		return 0, err
	}

	if len(priorities) == 0 {
		// 如果没有查询到优先级，则返回错误
		return 0, errors.New("数据库一致性被破坏")
	}

	// 确定要使用的优先级
	var priorityToUse int
	if retry >= len(priorities) {
		// 如果重试次数大于优先级数，则使用最小的优先级
		priorityToUse = priorities[len(priorities)-1]
	} else {
		priorityToUse = priorities[retry]
	}
	return priorityToUse, nil
}

func getChannelQuery(group string, model string, retry int, v4 bool) (*gorm.DB, error) {
	maxPrioritySubQuery := scopeRoutingAbilities(
		DB.Model(&Ability{}).Select("MAX(priority)").Where(commonGroupCol+" = ? and model = ? and enabled = ?", group, model, true), v4,
	)
	channelQuery := DB.Where(commonGroupCol+" = ? and model = ? and enabled = ? and priority = (?)", group, model, true, maxPrioritySubQuery)
	if retry != 0 {
		priority, err := getPriority(group, model, retry, v4)
		if err != nil {
			return nil, err
		} else {
			channelQuery = DB.Where(commonGroupCol+" = ? and model = ? and enabled = ? and priority = ?", group, model, true, priority)
		}
	}
	return scopeRoutingAbilities(channelQuery, v4), nil
}

func getChannel(group string, model string, retry int, requestPath string, v4 bool) (*Channel, error) {
	var abilities []Ability

	var err error = nil
	channelQuery, err := getChannelQuery(group, model, retry, v4)
	if err != nil {
		return nil, err
	}
	err = channelQuery.Order("weight DESC").Find(&abilities).Error
	if err != nil {
		return nil, err
	}
	abilities = filterAbilitiesByRequestPathAndModel(abilities, requestPath, model)
	channel := Channel{}
	if len(abilities) > 0 {
		// Randomly choose one
		weightSum := uint(0)
		for _, ability_ := range abilities {
			weightSum += ability_.Weight + 10
		}
		// Randomly choose one
		weight := common.GetRandomInt(int(weightSum))
		for _, ability_ := range abilities {
			weight -= int(ability_.Weight) + 10
			//log.Printf("weight: %d, ability weight: %d", weight, *ability_.Priority)
			if weight <= 0 {
				channel.Id = ability_.ChannelId
				break
			}
		}
	} else {
		return nil, nil
	}
	err = DB.First(&channel, "id = ?", channel.Id).Error
	return &channel, err
}

// filterAbilitiesByRequestPathAndModel restricts candidates by request path and
// model for the DB (non-memory-cache) selection path. Only Advanced Custom
// (type 58) channels are path-checked: kept only when one of their routes matches
// requestPath and model; all other channel types always pass. When requestPath is
// empty, filtering is skipped.
func filterAbilitiesByRequestPathAndModel(abilities []Ability, requestPath string, model string) []Ability {
	if requestPath == "" || len(abilities) == 0 {
		return abilities
	}

	channelIds := make([]int, 0, len(abilities))
	seen := make(map[int]struct{}, len(abilities))
	for _, ability := range abilities {
		if _, ok := seen[ability.ChannelId]; ok {
			continue
		}
		seen[ability.ChannelId] = struct{}{}
		channelIds = append(channelIds, ability.ChannelId)
	}

	var channels []*Channel
	if err := DB.Where("id IN ?", channelIds).Find(&channels).Error; err != nil {
		// On error, fall back to unfiltered candidates to avoid blocking selection
		return abilities
	}

	advancedConfigs := make(map[int]*dto.AdvancedCustomConfig)
	for _, channel := range channels {
		if channel.Type == constant.ChannelTypeAdvancedCustom {
			advancedConfigs[channel.Id] = channel.GetOtherSettings().AdvancedCustom
		}
	}

	filtered := make([]Ability, 0, len(abilities))
	for _, ability := range abilities {
		config, isAdvancedCustom := advancedConfigs[ability.ChannelId]
		if !isAdvancedCustom {
			filtered = append(filtered, ability)
			continue
		}
		if config != nil && config.SupportsPathForModel(requestPath, model) {
			filtered = append(filtered, ability)
		}
	}
	return filtered
}

func (channel *Channel) AddAbilities(tx *gorm.DB) error {
	models_ := strings.Split(channel.Models, ",")
	groups_ := strings.Split(channel.Group, ",")
	abilitySet := make(map[string]struct{})
	abilities := make([]Ability, 0, len(models_))
	for _, model := range models_ {
		if model == "" {
			continue
		}
		for _, group := range groups_ {
			key := group + "|" + model
			if _, exists := abilitySet[key]; exists {
				continue
			}
			abilitySet[key] = struct{}{}
			ability := Ability{
				Group:     group,
				Model:     model,
				ChannelId: channel.Id,
				Enabled:   channel.Status == common.ChannelStatusEnabled,
				Priority:  channel.Priority,
				Weight:    uint(channel.GetWeight()),
				Tag:       channel.Tag,
			}
			abilities = append(abilities, ability)
		}
	}
	if len(abilities) == 0 {
		return nil
	}
	// choose DB or provided tx
	useDB := DB
	if tx != nil {
		useDB = tx
	}
	for _, chunk := range lo.Chunk(abilities, 50) {
		err := useDB.Clauses(clause.OnConflict{DoNothing: true}).Create(&chunk).Error
		if err != nil {
			return err
		}
	}
	return nil
}

// UpdateAbilities updates abilities of this channel.
// Make sure the channel is completed before calling this function.
func (channel *Channel) UpdateAbilities(tx *gorm.DB) error {
	if tx == nil {
		err := DB.Transaction(func(tx *gorm.DB) error {
			return channel.UpdateAbilities(tx)
		})
		if err == nil {
			InvalidateV4RoutingCaches()
		}
		return err
	}
	// Serialize rebuilds and read the current channel configuration.
	var current Channel
	if err := lockForUpdate(tx).Select("id", "group", "models", "status", "priority", "weight", "tag").
		First(&current, channel.Id).Error; err != nil {
		return err
	}
	if err := tx.Where("channel_id = ?", channel.Id).Delete(&Ability{}).Error; err != nil {
		return err
	}
	return current.AddAbilities(tx)
}

func UpdateAbilityStatus(channelId int, status bool) error {
	err := DB.Model(&Ability{}).Where("channel_id = ? AND model <> ''", channelId).Select("enabled").Update("enabled", status).Error
	if err == nil {
		InvalidateV4RoutingCaches()
	}
	return err
}

func UpdateAbilityStatusByTag(tag string, status bool) error {
	err := DB.Model(&Ability{}).Where("tag = ? AND model <> ''", tag).Select("enabled").Update("enabled", status).Error
	if err == nil {
		InvalidateV4RoutingCaches()
	}
	return err
}

func UpdateAbilityByTag(tag string, newTag *string, priority *int64, weight *uint) error {
	ability := Ability{}
	if newTag != nil {
		ability.Tag = newTag
	}
	if priority != nil {
		ability.Priority = priority
	}
	if weight != nil {
		ability.Weight = *weight
	}
	err := DB.Model(&Ability{}).Where("tag = ? AND model <> ''", tag).Updates(ability).Error
	if err == nil {
		InvalidateV4RoutingCaches()
	}
	return err
}

var fixLock = sync.Mutex{}

func FixAbility() (int, int, error) {
	lock := fixLock.TryLock()
	if !lock {
		return 0, 0, errors.New("已经有一个修复任务在运行中，请稍后再试")
	}
	defer fixLock.Unlock()

	var channels []Channel
	if err := DB.Select("id").Find(&channels).Error; err != nil {
		return 0, 0, err
	}
	if err := DB.Where("NOT EXISTS (SELECT 1 FROM channels WHERE channels.id = abilities.channel_id)").
		Delete(&Ability{}).Error; err != nil {
		return 0, 0, err
	}
	successCount := 0
	failCount := 0
	for i := range channels {
		if err := channels[i].UpdateAbilities(nil); err != nil {
			common.SysLog(fmt.Sprintf("Rebuild abilities for channel %d failed: %s", channels[i].Id, err.Error()))
			failCount++
		} else {
			successCount++
		}
	}
	InitChannelCache()
	return successCount, failCount, nil
}
