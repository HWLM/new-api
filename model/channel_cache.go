package model

import (
	"errors"
	"fmt"
	"math/rand"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
)

var group2model2channels map[string]map[string][]int // enabled channel
var channelsIDM map[int]*Channel                     // all channels include disabled
// channel2advancedCustomConfig caches parsed Advanced Custom (type 58) configs so
// path-aware selection avoids re-parsing JSON per request. Refreshed on full sync.
var channel2advancedCustomConfig map[int]*dto.AdvancedCustomConfig
var channelSyncLock sync.RWMutex

type v4RoutingKey struct {
	db    *gorm.DB
	group string
	model string
}

type v4RoutingEntry struct {
	channels  []*Channel
	expiresAt time.Time
}

var v4RoutingCache = map[v4RoutingKey]v4RoutingEntry{}
var v4RoutingLoads singleflight.Group

// v4RoutingCandidates caches the authoritative ability query, including empty results.
// It follows v4RoutingGeneration, which both full pricing invalidations and
// channel-only invalidations advance.
func v4RoutingCandidates(group, modelName string) ([]*Channel, error) {
	key := v4RoutingKey{DB, group, modelName}
	for {
		pricingGroupCacheMu.RLock()
		entry, ok := v4RoutingCache[key]
		generation := v4RoutingGeneration
		pricingGroupCacheMu.RUnlock()
		if ok && time.Now().Before(entry.expiresAt) {
			return entry.channels, nil
		}
		value, err, _ := v4RoutingLoads.Do(fmt.Sprintf("%p/%d/%q/%q", key.db, generation, group, modelName), func() (any, error) {
			abilities := applyPricingGroupScope(key.db.Model(&Ability{}).Select("1")).
				Where("abilities."+commonGroupCol+" = ? AND abilities.model = ? AND abilities.enabled = ? AND abilities.channel_id = channels.id", group, modelName, true)
			var channels []*Channel
			if err := key.db.Where("channels.status = ? AND EXISTS (?)", common.ChannelStatusEnabled, abilities).
				Order("channels.id").Find(&channels).Error; err != nil {
				return nil, err
			}
			pricingGroupCacheMu.Lock()
			defer pricingGroupCacheMu.Unlock()
			if generation == v4RoutingGeneration {
				if len(v4RoutingCache) >= pricingGroupCacheMaxEntries {
					v4RoutingCache = map[v4RoutingKey]v4RoutingEntry{}
				}
				v4RoutingCache[key] = v4RoutingEntry{channels, time.Now().Add(pricingGroupCacheTTL())}
			}
			return channels, nil
		})
		if err != nil {
			return nil, err
		}
		pricingGroupCacheMu.RLock()
		current := v4RoutingGeneration
		pricingGroupCacheMu.RUnlock()
		if generation == current {
			return value.([]*Channel), nil
		}
	}
}

func InitChannelCache() {
	// 全量同步时渠道 / key 可能已被其他路径改写（批量导入、上游同步、密钥刷新）：
	// 本节点的 v4 路由缓存一并失效。各节点都会周期性执行本函数，只清本地、不广播。
	invalidateV4RoutingCacheLocal()
	if !common.MemoryCacheEnabled {
		InvalidatePricingCache()
		return
	}
	newChannelId2channel := make(map[int]*Channel)
	newChannel2advancedCustomConfig := make(map[int]*dto.AdvancedCustomConfig)
	var channels []*Channel
	// ⛔ 查询失败必须直接放弃本次同步、保留旧缓存：
	// 拿 0 行结果去重建缓存等于把「查不到」当成「库里没有渠道」，
	// 一瞬间的 SQLITE_BUSY / 连接抖动就会把全部渠道从缓存里抹掉。
	if err := DB.Find(&channels).Error; err != nil {
		common.SysLog("InitChannelCache: 读取渠道失败，保留旧缓存: " + err.Error())
		return
	}
	for _, channel := range channels {
		newChannelId2channel[channel.Id] = channel
		if channel.Type == constant.ChannelTypeAdvancedCustom {
			if config := channel.GetOtherSettings().AdvancedCustom; config != nil {
				newChannel2advancedCustomConfig[channel.Id] = config
			}
		}
	}
	var abilities []*Ability
	if err := DB.Find(&abilities).Error; err != nil {
		common.SysLog("InitChannelCache: 读取 abilities 失败，保留旧缓存: " + err.Error())
		return
	}
	groups := make(map[string]bool)
	for _, ability := range abilities {
		groups[ability.Group] = true
	}
	newGroup2model2channels := make(map[string]map[string][]int)
	for group := range groups {
		newGroup2model2channels[group] = make(map[string][]int)
	}
	for _, channel := range channels {
		if channel.Status != common.ChannelStatusEnabled {
			continue // skip disabled channels
		}
		groups := strings.Split(channel.Group, ",")
		for _, group := range groups {
			models := strings.Split(channel.Models, ",")
			for _, model := range models {
				if model == "" {
					continue
				}
				// ⛔ abilities 里没有这个分组（两表短暂不一致）时内层 map 不存在，
				// 直接写就是「assignment to entry in nil map」→ 整进程 panic。
				if _, ok := newGroup2model2channels[group]; !ok {
					newGroup2model2channels[group] = make(map[string][]int)
				}
				newGroup2model2channels[group][model] = append(newGroup2model2channels[group][model], channel.Id)
			}
		}
	}

	// sort by priority
	for group, model2channels := range newGroup2model2channels {
		for model, channels := range model2channels {
			sort.Slice(channels, func(i, j int) bool {
				return newChannelId2channel[channels[i]].GetPriority() > newChannelId2channel[channels[j]].GetPriority()
			})
			newGroup2model2channels[group][model] = channels
		}
	}

	channelSyncLock.Lock()
	group2model2channels = newGroup2model2channels
	//channelsIDM = newChannelId2channel
	for i, channel := range newChannelId2channel {
		if channel.ChannelInfo.IsMultiKey {
			channel.Keys = channel.GetKeys()
			if channel.ChannelInfo.MultiKeyMode == constant.MultiKeyModePolling {
				if oldChannel, ok := channelsIDM[i]; ok {
					// 存在旧的渠道，如果是多key且轮询，保留轮询索引信息
					if oldChannel.ChannelInfo.IsMultiKey && oldChannel.ChannelInfo.MultiKeyMode == constant.MultiKeyModePolling {
						channel.ChannelInfo.MultiKeyPollingIndex = oldChannel.ChannelInfo.MultiKeyPollingIndex
					}
				}
			}
		}
	}
	channelsIDM = newChannelId2channel
	channel2advancedCustomConfig = newChannel2advancedCustomConfig
	channelSyncLock.Unlock()
	// Lock ordering: InvalidatePricingCache acquires updatePricingLock, and
	// GetPricing (holding updatePricingLock) nests channelSyncLock.RLock via
	// loadPricingAdvancedCustomConfigs. channelSyncLock MUST be released before
	// invalidating the pricing cache, otherwise the reversed order deadlocks.
	InvalidatePricingCache()
	common.SysLog("channels synced from database")
}

func SyncChannelCache(frequency int) {
	for {
		time.Sleep(time.Duration(frequency) * time.Second)
		common.SysLog("syncing channels from database")
		InitChannelCache()
	}
}

func GetRoutingChannel(v4 bool, group string, model string, retry int, requestPath string) (*Channel, error) {
	if v4 {
		if common.MemoryCacheEnabled {
			return getV4RoutingChannel(group, model, retry, requestPath)
		}
		return getChannel(group, model, retry, requestPath, true)
	}
	return GetRandomSatisfiedChannel(group, model, retry, requestPath)
}

func GetRandomSatisfiedChannel(group string, model string, retry int, requestPath string) (*Channel, error) {
	// if memory cache is disabled, get channel directly from database
	if !common.MemoryCacheEnabled {
		return getChannel(group, model, retry, requestPath, false)
	}

	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	// First, try to find channels with the exact model name.
	channels := filterChannelsByRequestPathAndModel(group2model2channels[group][model], requestPath, model)

	// If no channels found, try to find channels with the normalized model name.
	if len(channels) == 0 {
		normalizedModel := ratio_setting.FormatMatchingModelName(model)
		channels = filterChannelsByRequestPathAndModel(group2model2channels[group][normalizedModel], requestPath, model)
	}

	candidates := make([]*Channel, 0, len(channels))
	for _, id := range channels {
		channel, ok := channelsIDM[id]
		if !ok {
			return nil, fmt.Errorf("数据库一致性错误，渠道# %d 不存在，请联系管理员修复", id)
		}
		candidates = append(candidates, channel)
	}
	return selectChannelByPriorityAndWeight(candidates, retry)
}

func getV4RoutingChannel(group, model string, retry int, requestPath string) (*Channel, error) {
	normalized := ratio_setting.FormatMatchingModelName(model)
	models := []string{model}
	if normalized != model {
		models = append(models, normalized)
	}
	for _, candidateModel := range models {
		cached, err := v4RoutingCandidates(group, candidateModel)
		if err != nil {
			return nil, err
		}
		channels := cached
		if requestPath != "" {
			channels = slices.Clone(cached)
			channels = slices.DeleteFunc(channels, func(channel *Channel) bool {
				if channel.Type != constant.ChannelTypeAdvancedCustom {
					return false
				}
				var settings dto.ChannelOtherSettings
				return common.UnmarshalJsonStr(channel.OtherSettings, &settings) != nil ||
					settings.AdvancedCustom == nil || !settings.AdvancedCustom.SupportsPathForModel(requestPath, model)
			})
		}
		if len(channels) > 0 {
			channel, err := selectChannelByPriorityAndWeight(channels, retry)
			if err != nil {
				return nil, err
			}
			// 多 key 轮询（polling）把下一个下标写回传入的 channel 对象，且在
			// MemoryCacheEnabled 时不落库（见 GetNextEnabledKey）。返回副本会让
			// 规范对象的轮询下标永不前进，退化成永远打同一把 key，因此这一种
			// 情况必须返回 channelsIDM 里的规范对象。
			// 其它渠道仍返回副本：v4 的候选筛选以数据库为准，回查缓存会让渠道内容
			// 回到缓存口径，缓存未刷新时可能用到旧 key。
			if common.MemoryCacheEnabled &&
				channel.ChannelInfo.IsMultiKey && channel.ChannelInfo.MultiKeyMode == constant.MultiKeyModePolling {
				if canonical, cacheErr := CacheGetChannel(channel.Id); cacheErr == nil && canonical != nil {
					return canonical, nil
				}
			}
			selected := *channel
			return &selected, nil
		}
	}
	return nil, nil
}

func selectChannelByPriorityAndWeight(channels []*Channel, retry int) (*Channel, error) {
	if len(channels) == 0 {
		return nil, nil
	}
	if len(channels) == 1 {
		return channels[0], nil
	}

	uniquePriorities := make(map[int64]bool)
	for _, channel := range channels {
		uniquePriorities[channel.GetPriority()] = true
	}
	var sortedUniquePriorities []int64
	for priority := range uniquePriorities {
		sortedUniquePriorities = append(sortedUniquePriorities, priority)
	}
	slices.Sort(sortedUniquePriorities)

	if retry >= len(uniquePriorities) {
		retry = len(uniquePriorities) - 1
	}
	targetPriority := sortedUniquePriorities[len(sortedUniquePriorities)-1-retry]

	// get the priority for the given retry number
	var sumWeight = 0
	var targetChannels []*Channel
	for _, channel := range channels {
		if channel.GetPriority() == targetPriority {
			sumWeight += channel.GetWeight()
			targetChannels = append(targetChannels, channel)
		}
	}

	// smoothing factor and adjustment
	smoothingFactor := 1
	smoothingAdjustment := 0

	if sumWeight == 0 {
		// when all channels have weight 0, set sumWeight to the number of channels and set smoothing adjustment to 100
		// each channel's effective weight = 100
		sumWeight = len(targetChannels) * 100
		smoothingAdjustment = 100
	} else if sumWeight/len(targetChannels) < 10 {
		// when the average weight is less than 10, set smoothing factor to 100
		smoothingFactor = 100
	}

	// Calculate the total weight of all channels up to endIdx
	totalWeight := sumWeight * smoothingFactor

	// Generate a random value in the range [0, totalWeight)
	randomWeight := rand.Intn(totalWeight)

	// Find a channel based on its weight
	for _, channel := range targetChannels {
		randomWeight -= channel.GetWeight()*smoothingFactor + smoothingAdjustment
		if randomWeight < 0 {
			return channel, nil
		}
	}
	// return null if no channel is not found
	return nil, errors.New("channel not found")
}

// filterChannelsByRequestPathAndModel restricts candidates by request path and
// model. Only Advanced Custom (type 58) channels are path-checked: they are kept
// only when one of their configured routes matches requestPath and model. All
// other channel types always pass. When requestPath is empty, filtering is skipped.
// Caller must hold channelSyncLock (read lock). The cached slice is never mutated.
func filterChannelsByRequestPathAndModel(channels []int, requestPath string, model string) []int {
	if requestPath == "" || len(channels) == 0 {
		return channels
	}
	filtered := make([]int, 0, len(channels))
	for _, channelId := range channels {
		channel, ok := channelsIDM[channelId]
		if !ok {
			// keep it so the downstream consistency error is raised as before
			filtered = append(filtered, channelId)
			continue
		}
		if channel.Type != constant.ChannelTypeAdvancedCustom {
			filtered = append(filtered, channelId)
			continue
		}
		if config := channel2advancedCustomConfig[channelId]; config != nil && config.SupportsPathForModel(requestPath, model) {
			filtered = append(filtered, channelId)
		}
	}
	return filtered
}

func CacheGetChannel(id int) (*Channel, error) {
	if !common.MemoryCacheEnabled {
		return GetChannelById(id, true)
	}
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	c, ok := channelsIDM[id]
	if !ok {
		return nil, fmt.Errorf("渠道# %d，已不存在", id)
	}
	return c, nil
}

func CacheGetChannelInfo(id int) (*ChannelInfo, error) {
	if !common.MemoryCacheEnabled {
		channel, err := GetChannelById(id, true)
		if err != nil {
			return nil, err
		}
		return &channel.ChannelInfo, nil
	}
	channelSyncLock.RLock()
	defer channelSyncLock.RUnlock()

	c, ok := channelsIDM[id]
	if !ok {
		return nil, fmt.Errorf("渠道# %d，已不存在", id)
	}
	return &c.ChannelInfo, nil
}

func CacheUpdateChannelStatus(id int, status int) {
	if !common.MemoryCacheEnabled {
		return
	}
	channelSyncLock.Lock()
	defer channelSyncLock.Unlock()
	if channel, ok := channelsIDM[id]; ok {
		channel.Status = status
	}
	if status != common.ChannelStatusEnabled {
		// delete the channel from group2model2channels
		for group, model2channels := range group2model2channels {
			for model, channels := range model2channels {
				for i, channelId := range channels {
					if channelId == id {
						// remove the channel from the slice
						group2model2channels[group][model] = append(channels[:i], channels[i+1:]...)
						break
					}
				}
			}
		}
	}
}

func CacheUpdateChannel(channel *Channel) {
	if !common.MemoryCacheEnabled {
		return
	}
	channelSyncLock.Lock()
	if channel == nil {
		channelSyncLock.Unlock()
		return
	}

	if channelsIDM == nil {
		channelsIDM = make(map[int]*Channel)
	}
	if oldChannel, ok := channelsIDM[channel.Id]; ok {
		logger.LogDebug(nil, "CacheUpdateChannel before: id=%d, name=%s, status=%d, polling_index=%d", channel.Id, channel.Name, channel.Status, oldChannel.ChannelInfo.MultiKeyPollingIndex)
	}
	channelsIDM[channel.Id] = channel
	if channel2advancedCustomConfig == nil {
		channel2advancedCustomConfig = make(map[int]*dto.AdvancedCustomConfig)
	}
	delete(channel2advancedCustomConfig, channel.Id)
	if channel.Type == constant.ChannelTypeAdvancedCustom {
		if config := channel.GetOtherSettings().AdvancedCustom; config != nil {
			channel2advancedCustomConfig[channel.Id] = config
		}
	}
	logger.LogDebug(nil, "CacheUpdateChannel after: id=%d, name=%s, status=%d, polling_index=%d", channel.Id, channel.Name, channel.Status, channel.ChannelInfo.MultiKeyPollingIndex)
	// Lock ordering: do NOT hold channelSyncLock while calling
	// InvalidatePricingCache. GetPricing acquires updatePricingLock first and then
	// channelSyncLock.RLock (via loadPricingAdvancedCustomConfigs); acquiring
	// updatePricingLock while holding channelSyncLock would be an AB-BA deadlock.
	channelSyncLock.Unlock()
	InvalidatePricingCache()
}
