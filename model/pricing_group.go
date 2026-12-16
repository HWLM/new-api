package model

import (
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/bytedance/gopkg/util/gopool"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// 定价分组状态（v4）。用整数而不是布尔，避免 MySQL/PostgreSQL 对布尔默认值
// 的归一化差异导致 AutoMigrate 反复 ALTER。
const (
	PricingGroupStatusDisabled = 0
	PricingGroupStatusEnabled  = 1
)

// PricingGroup 定价分组：可挂多个号池、多个直渠、多个厂商的模型，并带一个
// 分组默认倍率（v4：真实计价取管理员配给用户的倍率，未配才落这里）。
//
// 分组名与既有的「令牌分组 / Ability.Group」同名，迁移时由 GroupRatio 的
// key 直接落成一行，值落成 default_ratio。
type PricingGroup struct {
	Id           int     `json:"id" gorm:"primaryKey"`
	Name         string  `json:"name" gorm:"type:varchar(64);uniqueIndex"`
	DefaultRatio float64 `json:"default_ratio"`
	// UserSelectable 控制该分组是否还能被管理员勾选给用户。
	// 与 Status 分开：Status 是「整组启停」，UserSelectable 只挡「新授权」，
	// 已授权的用户保留授权，避免误伤存量。
	UserSelectable bool   `json:"user_selectable"`
	Status         int    `json:"status" gorm:"index"`
	Description    string `json:"description" gorm:"type:text"`
	// CostRatio 该分组的成本倍率基线（0 表示未配置，不做低于成本校验）。
	// 管理员按实际进货价填写；分组基础倍率或用户生效倍率低于它时只告警、不阻断。
	CostRatio float64 `json:"cost_ratio" gorm:"default:0"`
	CreatedAt int64   `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt int64   `json:"updated_at" gorm:"autoUpdateTime"`
}

// UserPricingGroup 用户级授权 + 倍率覆盖（v4）。这是定价与可见性的唯一真相：
//   - ratio_override 非空 → 本次计价用该值（ratio_source=user）
//   - ratio_override 为空 → 用 pricing_groups.default_ratio（ratio_source=default）
//   - visible 决定该用户下拉框里能看到哪些定价分组
//
// 唯一写入口是管理员/root。
type UserPricingGroup struct {
	Id        int    `json:"id" gorm:"primaryKey"`
	UserId    int    `json:"user_id" gorm:"index;uniqueIndex:idx_user_pricing_group,priority:1"`
	GroupName string `json:"group_name" gorm:"type:varchar(64);uniqueIndex:idx_user_pricing_group,priority:2"`
	// PricingMode 用户级定价模式：fixed（固定倍率）| spread（倍率点差）。
	// 空值按 fixed 处理，兼容老数据。
	PricingMode string `json:"pricing_mode" gorm:"type:varchar(16)"`
	// RatioOverride 固定倍率：设置多少就是多少，不跟随分组基础倍率。
	RatioOverride *float64 `json:"ratio_override"`
	// RatioSpread 倍率点差：实际倍率 = 分组基础倍率 + RatioSpread。
	RatioSpread *float64 `json:"ratio_spread"`
	// IsDefault 该用户处理「未指定分组」请求时默认使用的定价分组；每个用户最多一个。
	IsDefault     bool  `json:"is_default"`
	Visible       bool  `json:"visible" gorm:"index"`
	LegacyManaged bool  `json:"-"`
	CreatedAt     int64 `json:"created_at" gorm:"autoCreateTime"`
	UpdatedAt     int64 `json:"updated_at" gorm:"autoUpdateTime"`
}

func ListPricingGroups() ([]PricingGroup, error) {
	for {
		now := time.Now()
		pricingGroupCacheMu.RLock()
		entry := pricingGroupListCache
		generation := pricingGroupCacheGeneration
		pricingGroupCacheMu.RUnlock()
		if now.Before(entry.expiresAt) {
			return append([]PricingGroup(nil), entry.groups...), nil
		}
		groups := make([]PricingGroup, 0)
		if err := DB.Order("name ASC").Find(&groups).Error; err != nil {
			return nil, err
		}
		pricingGroupCacheMu.Lock()
		if generation != pricingGroupCacheGeneration {
			pricingGroupCacheMu.Unlock()
			continue
		}
		pricingGroupListCache = cachedPricingGroupListEntry{groups: groups, expiresAt: now.Add(pricingGroupCacheTTL())}
		pricingGroupCacheMu.Unlock()
		return append([]PricingGroup(nil), groups...), nil
	}
}

// 定价分组读取缓存：每个请求都要走「用户授权 → 分组默认倍率」的解析，
// 全量查库会放大到 8 次查询。写操作会主动失效并广播给其他节点，
// TTL 只兜底未知路径和丢失的广播。
const pricingGroupLookupTTL = 10 * time.Second

// 没有 Redis 就没有跨节点失效通道，只能靠 TTL 兜底，压到 1s。
const pricingGroupLookupTTLNoRedis = time.Second

// 缓存条目上限：超过就整体清空，避免长跑实例内存随「被访问过的用户数」单调增长。
const (
	pricingGroupCacheMaxEntries     = 4096
	pricingGroupNameCacheMaxEntries = 512
)

// pricingGroupInvalidateChannel 是跨节点缓存失效的 Redis 广播频道。
const pricingGroupInvalidateChannel = "new-api:pricing_group:invalidate"

type cachedPricingGroupEntry struct {
	group     PricingGroup
	expiresAt time.Time
}

type cachedPricingGroupListEntry struct {
	groups    []PricingGroup
	expiresAt time.Time
}

type cachedUserPricingGroupListEntry struct {
	rows      []UserPricingGroup
	expiresAt time.Time
}

// 管理端定价分组面板的聚合统计缓存。两者都是「全表派生」的结果，
// 打开抽屉时被反复读取，而写路径已有可靠的失效通道，TTL 只兜底。
type cachedPricingGroupUserStatsEntry struct {
	stats     map[string]PricingGroupUserStats
	expiresAt time.Time
}

type cachedPricingGroupCountsEntry struct {
	counts    map[string]PricingGroupCounts
	expiresAt time.Time
}

var (
	pricingGroupCacheMu         sync.RWMutex
	pricingGroupCacheGeneration uint64
	// v4RoutingGeneration 只守护 v4 路由缓存：渠道变化只需让路由缓存失效，
	// 不必清空定价分组 / 用户授权缓存，避免自动禁用风暴时反复直查数据库。
	v4RoutingGeneration        uint64
	pricingGroupByNameCache    = map[string]cachedPricingGroupEntry{}
	pricingGroupListCache      cachedPricingGroupListEntry
	userPricingGroupListCache  = map[int]cachedUserPricingGroupListEntry{}
	pricingGroupUserStatsCache cachedPricingGroupUserStatsEntry
	pricingGroupCountsCache    cachedPricingGroupCountsEntry
	// v4RoutingPublishPending 合并短时间内的多次路由失效广播。
	v4RoutingPublishPending atomic.Bool
)

// 面板统计缓存 TTL：写路径会主动失效，这里只兜底直接改库或丢失广播的情况。
// 可用环境变量 PRICING_GROUP_STATS_CACHE_SECONDS 调整（0 = 不缓存，每次实时聚合）。
// 默认 30s：管理端面板的人数/渠道数允许短暂滞后，换取不反复全表聚合。
var pricingGroupStatsTTL = 30 * time.Second

// InitPricingGroupStatsTTL 必须在 common.InitEnv 之后调用（.env 已加载）。
func InitPricingGroupStatsTTL() {
	seconds := common.GetEnvOrDefault("PRICING_GROUP_STATS_CACHE_SECONDS", 30)
	if seconds < 0 {
		seconds = 0
	}
	pricingGroupStatsTTL = time.Duration(seconds) * time.Second
}

func pricingGroupCacheTTL() time.Duration {
	if common.RedisEnabled {
		return pricingGroupLookupTTL
	}
	return pricingGroupLookupTTLNoRedis
}

// invalidatePricingGroupCaches 只清本进程缓存；写路径请用 InvalidatePricingGroupCaches。
func invalidatePricingGroupCaches() {
	pricingGroupCacheMu.Lock()
	pricingGroupCacheGeneration++
	v4RoutingGeneration++
	pricingGroupByNameCache = map[string]cachedPricingGroupEntry{}
	pricingGroupListCache = cachedPricingGroupListEntry{}
	userPricingGroupListCache = map[int]cachedUserPricingGroupListEntry{}
	pricingGroupUserStatsCache = cachedPricingGroupUserStatsEntry{}
	pricingGroupCountsCache = cachedPricingGroupCountsEntry{}
	v4RoutingCache = map[v4RoutingKey]v4RoutingEntry{}
	pricingGroupCacheMu.Unlock()
	// 派生缓存在锁外清：它们各自只持有自己的锁，不会与上面这把交叉获取。
	invalidateRoutableModelsCache()
	invalidatePricingCatalogCache()
}

// invalidateV4RoutingCacheLocal 只清本进程的 v4 路由缓存。
func invalidateV4RoutingCacheLocal() {
	pricingGroupCacheMu.Lock()
	v4RoutingGeneration++
	v4RoutingCache = map[v4RoutingKey]v4RoutingEntry{}
	// 渠道分组 / 模型变化直接改变面板的渠道数与模型数统计。
	pricingGroupCountsCache = cachedPricingGroupCountsEntry{}
	pricingGroupCacheMu.Unlock()
	// 按分组的可路由模型列表与价格目录同样依赖渠道 / abilities，跟着一起失效：
	// 放在锁外，避免与它们各自的取数顺序交叉。
	invalidateRoutableModelsCache()
	invalidatePricingCatalogCache()
}

// pricingGroupRoutingMessage 是失效频道的特殊负载：收到时只清路由缓存。
const pricingGroupRoutingMessage = "routing"

// v4RoutingPublishDelay 合并窗口：窗口内的多次渠道变更只广播一次。
const v4RoutingPublishDelay = 200 * time.Millisecond

// InvalidateV4RoutingCaches 渠道 / abilities 变化后调用：立即清本节点路由缓存，
// 并（合并后）广播给其他节点。定价分组、用户授权缓存不受影响。
func InvalidateV4RoutingCaches() {
	invalidateV4RoutingCacheLocal()
	if !common.RedisEnabled || common.RDB == nil {
		return
	}
	if !v4RoutingPublishPending.CompareAndSwap(false, true) {
		return
	}
	time.AfterFunc(v4RoutingPublishDelay, func() {
		// 先复位再发：发送期间的新变更会排入下一次广播，不会丢。
		v4RoutingPublishPending.Store(false)
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if err := common.RDB.Publish(ctx, pricingGroupInvalidateChannel, pricingGroupRoutingMessage).Err(); err != nil {
			common.SysError("publish v4 routing cache invalidation failed: " + err.Error())
		}
	})
}

// PricingGroupCacheGeneration lets service caches follow the same invalidation broadcasts.
func PricingGroupCacheGeneration() uint64 {
	pricingGroupCacheMu.RLock()
	defer pricingGroupCacheMu.RUnlock()
	return pricingGroupCacheGeneration
}

// InvalidatePricingGroupCaches 清空本节点缓存，并广播给其他节点。
// 所有写路径（改倍率、停用分组、改授权、绑渠道）成功后必须调用。
func InvalidatePricingGroupCaches() {
	invalidatePricingGroupCaches()
	if !common.RedisEnabled || common.RDB == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := common.RDB.Publish(ctx, pricingGroupInvalidateChannel, "1").Err(); err != nil {
		common.SysError("publish pricing group cache invalidation failed: " + err.Error())
	}
}

// StartPricingGroupCacheInvalidation 订阅其他节点发出的失效广播，进程内启动一次。
func StartPricingGroupCacheInvalidation() {
	if !common.RedisEnabled || common.RDB == nil {
		return
	}
	go func() {
		backoff := time.Second
		for {
			pubsub := common.RDB.Subscribe(context.Background(), pricingGroupInvalidateChannel)
			if _, err := pubsub.Receive(context.Background()); err != nil {
				_ = pubsub.Close()
				common.SysError("subscribe pricing group cache invalidation failed: " + err.Error())
				time.Sleep(backoff)
				backoff = min(backoff*2, 30*time.Second)
				continue
			}
			// A reconnect may have missed broadcasts while offline.
			invalidatePricingGroupCaches()
			backoff = time.Second
			for message := range pubsub.Channel() {
				if message.Payload == pricingGroupRoutingMessage {
					// 渠道变化：只清路由缓存。
					invalidateV4RoutingCacheLocal()
					continue
				}
				if keys, ok := strings.CutPrefix(message.Payload, legacyOptionReloadMessageHead); ok {
					// 其他节点改名时同步改写了旧配置：从库里重载，再清缓存。
					reloadLegacyOptionsFromDB(strings.Split(keys, ","))
				}
				invalidatePricingGroupCaches()
			}
			if err := pubsub.Close(); err != nil {
				common.SysError("close pricing group cache subscription failed: " + err.Error())
			}
			common.SysError("pricing group cache subscription ended; retrying")
			time.Sleep(backoff)
			backoff = min(backoff*2, 30*time.Second)
		}
	}()
}

func GetPricingGroupByName(name string) (*PricingGroup, error) {
	for {
		now := time.Now()
		pricingGroupCacheMu.RLock()
		entry := pricingGroupByNameCache[name]
		generation := pricingGroupCacheGeneration
		pricingGroupCacheMu.RUnlock()
		if now.Before(entry.expiresAt) {
			group := entry.group
			return &group, nil
		}
		var group PricingGroup
		if err := DB.Where("name = ?", name).First(&group).Error; err != nil {
			return nil, err
		}
		pricingGroupCacheMu.Lock()
		if generation != pricingGroupCacheGeneration {
			pricingGroupCacheMu.Unlock()
			continue
		}
		if len(pricingGroupByNameCache) >= pricingGroupNameCacheMaxEntries {
			pricingGroupByNameCache = map[string]cachedPricingGroupEntry{}
		}
		pricingGroupByNameCache[name] = cachedPricingGroupEntry{group: group, expiresAt: now.Add(pricingGroupCacheTTL())}
		pricingGroupCacheMu.Unlock()
		return &group, nil
	}
}

func GetPricingGroupById(id int) (*PricingGroup, error) {
	var group PricingGroup
	err := DB.Where("id = ?", id).First(&group).Error
	if err != nil {
		return nil, err
	}
	return &group, nil
}

func CreatePricingGroup(group *PricingGroup) error {
	if group.Name == "" {
		return errors.New("pricing group name must not be empty")
	}
	if err := DB.Create(group).Error; err != nil {
		return err
	}
	InvalidatePricingGroupCaches()
	return nil
}

func UpdatePricingGroup(group *PricingGroup) error {
	// 切读后改名会顺手改写仍在被读取的旧配置引用：值要在事务提交后才能派发到运行时。
	var renamedOptions map[string]string
	err := DB.Transaction(func(tx *gorm.DB) error {
		var current PricingGroup
		if err := lockForUpdate(tx).First(&current, group.Id).Error; err != nil {
			return err
		}
		if err := validatePricingGroupBaseDecrease(tx, current, group.DefaultRatio); err != nil {
			return err
		}
		if current.Name != group.Name {
			// 切读（存在回滚快照）后旧配置已被整体冻结、无法再编辑：此时旧配置里的
			// 引用只影响回滚，不能用来永久阻止改名，否则改名功能等于被焊死。
			frozen, err := legacyPricingFrozen(tx)
			if err != nil {
				return err
			}
			if !frozen && ratio_setting.ContainsGroupRatio(current.Name) {
				return fmt.Errorf("定价分组 %q 仍被旧配置引用", current.Name)
			}
			if !frozen {
				if where, referenced, err := legacyPricingConfigReference(tx, current.Name); err != nil {
					return err
				} else if referenced {
					return fmt.Errorf("定价分组 %q 仍被%s引用", current.Name, where)
				}
			}
			// 切读后旧配置冻结（不再允许管理员编辑），但其中三项仍在被读取：
			//   - AutoGroups：auto 路由的候选与顺序；
			//   - 用户分组可见集 / 特殊可用分组：无快照的旧占位令牌按它们现算候选。
			// 改名必须同步改写这三处，否则 auto 静默少候选、旧占位令牌展开为空而 403。
			// 未冻结时仍按上面的引用检查拒绝，让管理员显式保持两套配置一致。
			if frozen {
				changed, err := renameLegacyGroupReferences(tx, current.Name, group.Name)
				if err != nil {
					return err
				}
				renamedOptions = changed
			}
			templates, err := loadUserGroupPricingTemplates(lockForUpdate(tx))
			if err != nil {
				return err
			}
			for _, names := range templates {
				if slices.Contains(names, current.Name) {
					return fmt.Errorf("定价分组 %q 仍被用户分组模板引用", current.Name)
				}
			}
			channels, err := findPricingGroupChannels(tx.Select("id", "group"), current.Name)
			if err != nil {
				return err
			}
			if len(channels) > 0 {
				return fmt.Errorf("定价分组 %q 仍被渠道引用", current.Name)
			}
			var tokens []Token
			// 先用 LIKE 粗筛，避免改名时把全表令牌（含旧快照）读进内存；
			// 精确判定仍由 GetGroups 的逗号切分完成，不受大小写折叠影响。
			// 转义符用 '!' 而不是反斜杠：MySQL 默认把字符串里的反斜杠当转义符，
			// ESCAPE '\\' 在 MySQL 上解析异常，改名直接报 SQL 错误（与渠道分组过滤同口径）。
			tokenPattern := "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(current.Name) + "%"
			if err := tx.Select([]string{"group", "legacy_group_candidates"}).
				Where(commonGroupCol+" LIKE ? ESCAPE '!' OR legacy_group_candidates LIKE ? ESCAPE '!'", tokenPattern, tokenPattern).
				Find(&tokens).Error; err != nil {
				return err
			}
			for _, token := range tokens {
				if slices.Contains(token.GetGroups(), current.Name) {
					return fmt.Errorf("定价分组 %q 仍被令牌引用", current.Name)
				}
				if token.LegacyGroupCandidates != nil {
					snapshot := Token{Group: *token.LegacyGroupCandidates}
					if slices.Contains(snapshot.GetGroups(), current.Name) {
						return fmt.Errorf("定价分组 %q 仍被旧令牌快照引用", current.Name)
					}
				}
			}
			// 新名可能已被部分用户持有（历史改名或同步残留），直接 UPDATE 会撞
			// (user_id, group_name) 唯一索引并抛数据库原文。这些残留行与即将改名的
			// 行是同一个分组的授权，先合并再改名：默认标记与倍率不能因为合并丢掉。
			var oldUserIds []int
			if err := tx.Model(&UserPricingGroup{}).Where("group_name = ?", current.Name).
				Order("user_id ASC").Pluck("user_id", &oldUserIds).Error; err != nil {
				return err
			}
			// 全局锁序固定为 pricing_groups → users → user_pricing_groups：
			// 改名已经持有分组行锁，必须在改写授权行之前按 id 升序锁住受影响用户。
			// 否则会与「保存授权」形成 user→pricing_group / pricing_group→user 的死锁。
			if err := lockUsersForUpdate(tx, oldUserIds); err != nil {
				return err
			}
			var conflicting []UserPricingGroup
			if len(oldUserIds) > 0 {
				if err := tx.Where("group_name = ? AND user_id IN ?", group.Name, oldUserIds).
					Find(&conflicting).Error; err != nil {
					return err
				}
				if len(conflicting) > 0 {
					conflictUserIds := make([]int, 0, len(conflicting))
					for _, row := range conflicting {
						conflictUserIds = append(conflictUserIds, row.UserId)
					}
					if err := tx.Where("group_name = ? AND user_id IN ?", group.Name, conflictUserIds).
						Delete(&UserPricingGroup{}).Error; err != nil {
						return err
					}
				}
				if err := tx.Model(&UserPricingGroup{}).Where("group_name = ?", current.Name).
					Update("group_name", group.Name).Error; err != nil {
					return err
				}
				for _, row := range conflicting {
					var kept UserPricingGroup
					if err := tx.Where("user_id = ? AND group_name = ?", row.UserId, group.Name).
						First(&kept).Error; err != nil {
						return err
					}
					// 只补合并行缺失的部分，不覆盖管理员在保留行上手改的值。
					updates := map[string]any{}
					if row.IsDefault && !kept.IsDefault {
						updates["is_default"] = true
					}
					// 可见性取并集：被删掉的那一行原本是可见授权时，不能因为
					// 保留行的 visible=false 就把这次改名变成静默撤权。
					if row.Visible && !kept.Visible {
						updates["visible"] = true
					}
					if kept.RatioOverride == nil && row.RatioOverride != nil {
						updates["ratio_override"] = row.RatioOverride
					}
					if kept.RatioSpread == nil && row.RatioSpread != nil {
						updates["ratio_spread"] = row.RatioSpread
					}
					if kept.PricingMode == "" && row.PricingMode != "" {
						updates["pricing_mode"] = row.PricingMode
					}
					if len(updates) == 0 {
						continue
					}
					if err := tx.Model(&UserPricingGroup{}).
						Where("user_id = ? AND group_name = ?", row.UserId, group.Name).
						Updates(updates).Error; err != nil {
						return err
					}
				}
				// 合并后可能出现「两个默认」或「一个默认都没有」，按单默认规则重整一次。
				for _, userId := range oldUserIds {
					var user User
					if err := tx.Select("id", commonGroupCol).First(&user, userId).Error; err != nil {
						if errors.Is(err, gorm.ErrRecordNotFound) {
							continue
						}
						return err
					}
					if _, err := NormalizeUserPricingGroupDefaultsTx(tx, userId, user.Group); err != nil {
						return err
					}
				}
				// 授权行被改写：递增版本，避免打开中的编辑器用旧快照覆盖这次改名。
				if err := bumpUserPricingGroupVersions(tx, oldUserIds); err != nil {
					return err
				}
			}
		}
		return tx.Model(&current).Updates(map[string]interface{}{
			"name":            group.Name,
			"default_ratio":   group.DefaultRatio,
			"user_selectable": group.UserSelectable,
			"status":          group.Status,
			"description":     group.Description,
			"cost_ratio":      group.CostRatio,
			"updated_at":      time.Now().Unix(),
		}).Error
	})
	if err != nil {
		return err
	}
	if len(renamedOptions) > 0 {
		// 事务已提交：先更新本节点运行时，再随缓存失效广播让其他节点重载。
		// 运行时派发失败只能告警，重启会从库里加载正确值。
		for key, value := range renamedOptions {
			if err := updateOptionMap(key, value); err != nil {
				common.SysError(fmt.Sprintf("apply renamed legacy option %s failed: %v", key, err))
			}
		}
		publishLegacyOptionReload(renamedOptions)
	}
	// 改倍率 / 停用分组必须立刻对所有节点生效，不能等 TTL 过期。
	InvalidatePricingGroupCaches()
	return nil
}

type PricingGroupBaseDecreaseError struct {
	GroupName string
}

func (err *PricingGroupBaseDecreaseError) Error() string {
	return fmt.Sprintf("lowering the base ratio for pricing group %q would make an existing spread negative or an unapproved zero", err.GroupName)
}

func validatePricingGroupBaseDecrease(tx *gorm.DB, group PricingGroup, ratio float64) error {
	if ratio >= group.DefaultRatio {
		return nil
	}
	var lowest UserPricingGroup
	err := lockForUpdate(tx).Select("ratio_spread").
		Where("group_name = ? AND pricing_mode = ? AND ratio_spread IS NOT NULL AND visible = ?", group.Name, pricing_group_setting.PricingModeSpread, true).
		Order("ratio_spread ASC").Take(&lowest).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	effective := ratio + *lowest.RatioSpread
	rounded := math.Round(effective*10000) / 10000
	if rounded < 0 ||
		(rounded == 0 && !pricing_group_setting.IsAllowZeroRatioEnabled()) ||
		(rounded > 0 && rounded < pricing_group_setting.MinRatio) {
		return &PricingGroupBaseDecreaseError{GroupName: group.Name}
	}
	return nil
}

// SyncLegacyPricingGroupRatio updates a migrated base ratio if it still matches the legacy value.
func SyncLegacyPricingGroupRatio(tx *gorm.DB, name string, previous, ratio float64) error {
	var group PricingGroup
	err := lockForUpdate(tx).Where("name = ?", name).First(&group).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return nil
	}
	if err != nil || group.DefaultRatio != previous {
		return err
	}
	if err := validatePricingGroupBaseDecrease(tx, group, ratio); err != nil {
		return err
	}
	return tx.Model(&group).Update("default_ratio", ratio).Error
}

// BackfillPricingGroupUserSelectable 给新增的 user_selectable 列补默认值。
//
// AutoMigrate 建列时老行可能是 NULL（SQLite/PG）或 0（MySQL），两种情况都要
// 当成「可选」，否则升级后所有分组都变成不可选。用 options 表里的标记保证
// 只执行一次；此后的 false 都是管理员显式设置，不再覆盖。
// 注意：必须直接读写 options 表，不能用 UpdateOption —— 迁移阶段
// common.OptionMap 还没初始化，走缓存会 nil map panic。
func BackfillPricingGroupUserSelectable() error {
	const markerKey = "pricing_group_user_selectable_backfilled_v2"
	return DB.Transaction(func(tx *gorm.DB) error {
		var previousMarker Option
		previous := tx.Where(&Option{Key: "pricing_group_user_selectable_backfilled_v1"}).Limit(1).Find(&previousMarker)
		if previous.Error != nil {
			return previous.Error
		}
		if previous.RowsAffected > 0 {
			return tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&Option{Key: markerKey, Value: "1"}).Error
		}
		marker := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&Option{Key: markerKey, Value: "1"})
		if marker.Error != nil || marker.RowsAffected == 0 {
			return marker.Error
		}
		return tx.Model(&PricingGroup{}).
			Where("user_selectable IS NULL OR user_selectable = ?", false).
			Update("user_selectable", true).Error
	})
}

// NormalizeUserPricingGroupDefaultsTx 在事务内按单默认规则整理某个用户的默认定价分组：
// 唯一可见分组自动成为默认；多个可见分组时优先用户自身分组；无法推导时保持原样
// （留给管理员在授权编辑器里指定），返回 applied=false。
// 启动回填与旧配置同步共用，保证所有写入路径的默认分组口径一致。
func NormalizeUserPricingGroupDefaultsTx(tx *gorm.DB, userId int, userGroup string) (applied bool, err error) {
	var rows []UserPricingGroup
	if err := tx.Where("user_id = ?", userId).Order("group_name").Find(&rows).Error; err != nil {
		return false, err
	}
	before := ""
	for _, row := range rows {
		if row.IsDefault {
			before = row.GroupName
			break
		}
	}
	if err := normalizePricingGroupDefaults(rows, userGroup); err != nil {
		if errors.Is(err, ErrPricingGroupMultipleDefaults) {
			// 历史数据里已经有多个默认：清空让管理员重选，避免“看起来有默认、
			// 实际按名称序随机生效”。不能静默跳过，否则永远修不好。
			if cerr := tx.Model(&UserPricingGroup{}).Where("user_id = ?", userId).
				Update("is_default", false).Error; cerr != nil {
				return false, cerr
			}
			common.SysError(fmt.Sprintf("cleared duplicate default pricing grants for user %d", userId))
		}
		return false, nil
	}
	chosen := ""
	for _, row := range rows {
		if row.IsDefault {
			chosen = row.GroupName
			break
		}
	}
	if chosen == before {
		return chosen != "", nil
	}
	// 原来有默认行才需要清：启动回填只处理「没有默认」的用户，这一步对它们是空操作。
	if before != "" {
		if err := tx.Model(&UserPricingGroup{}).Where("user_id = ? AND is_default = ?", userId, true).
			Update("is_default", false).Error; err != nil {
			return false, err
		}
	}
	// 可见分组为 0 时 chosen 为空：只清掉残留默认。
	if chosen == "" {
		return false, nil
	}
	if err := tx.Model(&UserPricingGroup{}).Where("user_id = ? AND group_name = ?", userId, chosen).
		Update("is_default", true).Error; err != nil {
		return false, err
	}
	return true, nil
}

// pricingGroupBackfillBatchSize 是启动回填每个事务处理的用户数：回填只需短暂
// 锁住这些用户行，不能像原来那样把全部用户放进一个事务、启动时长时间持锁。
const pricingGroupBackfillBatchSize = 200

// backfillMarkerKey 同时是「已回填」标记与续跑游标的存储位置。
const backfillMarkerKey = "pricing_group_default_backfilled_v1"

// defaultBackfillProgress 是回填进度：Done 表示整体完成；LastUserId 是已处理到的
// 最大用户 id，进程重启后从它继续，既不会漏也不会整轮重跑。
type defaultBackfillProgress struct {
	Done       bool `json:"done"`
	LastUserId int  `json:"last_user_id,omitempty"`
	Applied    int  `json:"applied,omitempty"`
}

func readDefaultBackfillProgress() (defaultBackfillProgress, bool) {
	var option Option
	if err := DB.Where(&Option{Key: backfillMarkerKey}).Limit(1).Find(&option).Error; err != nil {
		return defaultBackfillProgress{}, false
	}
	if option.Value == "" {
		return defaultBackfillProgress{}, false
	}
	// 早期版本只写 "1"：视作已完成，避免老库重复回填。
	if option.Value == "1" {
		return defaultBackfillProgress{Done: true}, true
	}
	var progress defaultBackfillProgress
	if err := common.UnmarshalJsonStr(option.Value, &progress); err != nil {
		return defaultBackfillProgress{}, false
	}
	return progress, true
}

func writeDefaultBackfillProgress(progress defaultBackfillProgress) error {
	value, err := common.Marshal(progress)
	if err != nil {
		return err
	}
	return DB.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{"value"}),
	}).Create(&Option{Key: backfillMarkerKey, Value: string(value)}).Error
}

// BackfillPricingGroupDefaults applies the single-default rule to grants saved
// before the rule existed.
//
// 进度落库（Done + 游标），回填按批短事务执行：
//   - 进程在任意时刻崩溃，下次启动从游标继续，不会出现「标记已写、人却没补完」；
//   - 失败时错误里带已处理位置，运维能判断是没跑还是跑了一半。
func BackfillPricingGroupDefaults() error {
	progress, exists := readDefaultBackfillProgress()
	if exists && progress.Done {
		return nil
	}
	cursor := 0
	if exists {
		cursor = progress.LastUserId
	}
	// 先把「未完成」写进去：这一步之后无论怎么崩，下次都会接着跑。
	if err := writeDefaultBackfillProgress(defaultBackfillProgress{LastUserId: cursor}); err != nil {
		return err
	}

	var userIds []int
	if err := DB.Model(&UserPricingGroup{}).
		Where("visible = ?", true).
		Where("user_id > ?", cursor).
		Group("user_id").
		Having("SUM(CASE WHEN is_default = ? THEN 1 ELSE 0 END) = 0", true).
		Order("user_id").
		Pluck("user_id", &userIds).Error; err != nil {
		return err
	}

	changes := make([]PricingGroupGrantChange, 0)
	applied, skipped := 0, make([]int, 0)
	processed := cursor
	for chunk := range slices.Chunk(userIds, pricingGroupBackfillBatchSize) {
		batchChanges, batchApplied, batchSkipped, err := backfillPricingGroupDefaultsBatch(chunk)
		if err != nil {
			return fmt.Errorf("pricing group default backfill failed after user %d (applied %d of %d): %w",
				processed, applied, len(userIds), err)
		}
		changes = append(changes, batchChanges...)
		applied += batchApplied
		skipped = append(skipped, batchSkipped...)
		processed = chunk[len(chunk)-1]
		// 每批提交后推进游标：崩溃最多重跑一批（回填幂等）。
		if err := writeDefaultBackfillProgress(defaultBackfillProgress{LastUserId: processed, Applied: applied}); err != nil {
			return err
		}
	}
	if err := writeDefaultBackfillProgress(defaultBackfillProgress{Done: true, LastUserId: processed, Applied: applied}); err != nil {
		return err
	}
	if applied > 0 || len(skipped) > 0 {
		common.SysLog(fmt.Sprintf("pricing group default backfill: applied=%d, needs manual default=%d %v", applied, len(skipped), skipped))
	}
	RecordPricingGroupGrantAudits("user.pricing_groups_default_backfill", PricingGroupAuditOperator{}, changes)
	return nil
}

// backfillPricingGroupDefaultsBatch 在一个短事务里处理一批用户：一次批量读用户，
// 回填规则本身仍复用 NormalizeUserPricingGroupDefaultsTx，保证与保存路径同口径。
func backfillPricingGroupDefaultsBatch(userIds []int) ([]PricingGroupGrantChange, int, []int, error) {
	changes := make([]PricingGroupGrantChange, 0, len(userIds))
	applied := 0
	skipped := make([]int, 0)
	err := DB.Transaction(func(tx *gorm.DB) error {
		var users []User
		if err := tx.Select("id", commonGroupCol).Where("id IN ?", userIds).Find(&users).Error; err != nil {
			return err
		}
		groupOf := make(map[int]string, len(users))
		for _, user := range users {
			groupOf[user.Id] = user.Group
		}
		for _, userId := range userIds {
			userGroup, exists := groupOf[userId]
			if !exists {
				// 用户已被删除：授权行由既有清理路径处理，这里不补默认。
				continue
			}
			before, err := LoadUserPricingGroupsTx(tx, userId)
			if err != nil {
				return err
			}
			normalized, err := NormalizeUserPricingGroupDefaultsTx(tx, userId, userGroup)
			if err != nil {
				return err
			}
			if !normalized {
				// 多个可见分组且无法推导默认：留给管理员在授权编辑器里指定。
				skipped = append(skipped, userId)
				continue
			}
			applied++
			after, err := LoadUserPricingGroupsTx(tx, userId)
			if err != nil {
				return err
			}
			if PricingGroupGrantsChanged(before, after) {
				changes = append(changes, PricingGroupGrantChange{UserID: userId, Before: before, After: after})
			}
		}
		return nil
	})
	return changes, applied, skipped, err
}

// SyncPricingGroupsFromGroupRatio 把既有 GroupRatio 的 key/value 映射进
// pricing_groups（v4 迁移映射：key → 分组，值 → default_ratio）。
//
// 只补缺失行，已有基础倍率与启停状态保持管理员保存的值。
func SyncPricingGroupsFromGroupRatio(groupRatios map[string]float64, databases ...*gorm.DB) error {
	db := DB
	if len(databases) > 0 {
		db = databases[0]
	}
	existing := make(map[string]PricingGroup)
	var rows []PricingGroup
	if err := db.Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		existing[row.Name] = row
	}
	for name, ratio := range groupRatios {
		if name == "" {
			continue
		}
		if _, ok := existing[name]; ok {
			continue
		}
		if err := db.Create(&PricingGroup{
			Name:           name,
			DefaultRatio:   ratio,
			Status:         PricingGroupStatusEnabled,
			UserSelectable: true,
		}).Error; err != nil {
			return err
		}
	}
	if len(databases) == 0 {
		InvalidatePricingGroupCaches()
	}
	return nil
}

func GetUserPricingGroups(userId int) ([]UserPricingGroup, error) {
	for {
		now := time.Now()
		pricingGroupCacheMu.RLock()
		entry := userPricingGroupListCache[userId]
		generation := pricingGroupCacheGeneration
		pricingGroupCacheMu.RUnlock()
		if now.Before(entry.expiresAt) {
			return append([]UserPricingGroup(nil), entry.rows...), nil
		}
		rows := make([]UserPricingGroup, 0)
		if err := DB.Where("user_id = ?", userId).Order("group_name ASC").Find(&rows).Error; err != nil {
			return nil, err
		}
		pricingGroupCacheMu.Lock()
		if generation != pricingGroupCacheGeneration {
			pricingGroupCacheMu.Unlock()
			continue
		}
		if len(userPricingGroupListCache) >= pricingGroupCacheMaxEntries {
			userPricingGroupListCache = map[int]cachedUserPricingGroupListEntry{}
		}
		userPricingGroupListCache[userId] = cachedUserPricingGroupListEntry{rows: rows, expiresAt: now.Add(pricingGroupCacheTTL())}
		pricingGroupCacheMu.Unlock()
		return append([]UserPricingGroup(nil), rows...), nil
	}
}

// GetUserPricingGroup 返回某个用户对某个定价分组的授权行；不存在时返回
// gorm.ErrRecordNotFound。走用户级列表缓存，避免每个请求重复查单行。
//
// 只返回 visible=true 的授权行。visible=false 的隐藏行（管理员取消勾选、或迁移时
// GroupGroupRatio 里有倍率但不在可见集的分组）只作历史留存：保留上次填过的倍率，
// 不参与路由，也不参与计价。这些分组本来就不在用户的授权集里，请求不会路由到它们，
// 因此不存在「隐藏行的点差被静默丢掉」的计费场景。
func GetUserPricingGroup(userId int, groupName string) (*UserPricingGroup, error) {
	rows, err := GetUserPricingGroups(userId)
	if err != nil {
		return nil, err
	}
	for i := range rows {
		if rows[i].GroupName == groupName && rows[i].Visible {
			row := rows[i]
			return &row, nil
		}
	}
	return nil, gorm.ErrRecordNotFound
}

// PricingGroupUserStats 分组下的用户统计：点差用户数 / 已绑定用户数。
type PricingGroupUserStats struct {
	SpreadUsers int
	BoundUsers  int
}

func visiblePricingGroupGrants() *gorm.DB {
	return DB.Model(&UserPricingGroup{}).
		Joins("JOIN users ON users.id = user_pricing_groups.user_id AND users.deleted_at IS NULL").
		Where("user_pricing_groups.visible = ?", true)
}

// PricingGroupBoundUser contains the account information shown to administrators.
type PricingGroupBoundUser struct {
	Id          int    `json:"id"`
	Username    string `json:"username"`
	DisplayName string `json:"display_name"`
	Status      int    `json:"status"`
	PricingMode string `json:"-"`
}

func ListPricingGroupBoundUsers(groupName string) ([]PricingGroupBoundUser, error) {
	users := make([]PricingGroupBoundUser, 0)
	err := visiblePricingGroupGrants().
		Select("users.id, users.username, users.display_name, users.status, user_pricing_groups.pricing_mode").
		Where("user_pricing_groups.group_name = ?", groupName).
		Order("users.id ASC").
		Find(&users).Error
	return users, err
}

// GetPricingGroupUserStats 一次聚合出每个定价分组的点差用户数与绑定用户数。
// 只看未删除用户的 visible=true 授权行：保存用户配置时会把未勾选的分组也落一行
// （visible=false，用于保留上次填的倍率），这类行不算“绑定”。
// 聚合在 SQL 里做：之前把全部授权行（万行级，随用户数 × 可见分组数线性增长）
// 拉到 Go 侧数人头，慢在网络传输和内存上。
func GetPricingGroupUserStats() (map[string]PricingGroupUserStats, error) {
	now := time.Now()
	pricingGroupCacheMu.RLock()
	entry := pricingGroupUserStatsCache
	generation := pricingGroupCacheGeneration
	pricingGroupCacheMu.RUnlock()
	if now.Before(entry.expiresAt) {
		// 缓存是全局共享的，命中时回副本，调用方改动不会污染其他请求。
		cached := make(map[string]PricingGroupUserStats, len(entry.stats))
		for name, stat := range entry.stats {
			cached[name] = stat
		}
		return cached, nil
	}

	rows := make([]struct {
		GroupName   string
		BoundUsers  int
		SpreadUsers int
	}, 0)
	// (user_id, group_name) 上有唯一索引，因此「授权行数」与「去重用户数」等价。
	// COUNT(DISTINCT ...) 与 SUM(CASE WHEN ...) 在 SQLite / MySQL / PostgreSQL 上通用。
	if err := visiblePricingGroupGrants().
		Select("user_pricing_groups.group_name AS group_name, "+
			"COUNT(DISTINCT user_pricing_groups.user_id) AS bound_users, "+
			"SUM(CASE WHEN user_pricing_groups.pricing_mode = ? THEN 1 ELSE 0 END) AS spread_users",
			pricing_group_setting.PricingModeSpread).
		Group("user_pricing_groups.group_name").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	stats := make(map[string]PricingGroupUserStats, len(rows))
	for _, row := range rows {
		stats[row.GroupName] = PricingGroupUserStats{
			SpreadUsers: row.SpreadUsers,
			BoundUsers:  row.BoundUsers,
		}
	}
	pricingGroupCacheMu.Lock()
	if generation == pricingGroupCacheGeneration {
		pricingGroupUserStatsCache = cachedPricingGroupUserStatsEntry{stats: stats, expiresAt: now.Add(pricingGroupStatsTTL)}
	}
	pricingGroupCacheMu.Unlock()
	stored := make(map[string]PricingGroupUserStats, len(stats))
	for name, stat := range stats {
		stored[name] = stat
	}
	return stored, nil
}

// GetDefaultUserPricingGroup 返回用户配置的默认定价分组（必须仍然可见）。
// 只在请求没有指定分组时兜底使用。复用用户授权列表缓存，不额外查库。
func GetDefaultUserPricingGroup(userId int) (string, bool) {
	group, ok, _ := GetDefaultUserPricingGroupE(userId)
	return group, ok
}

// GetDefaultUserPricingGroupE 是 GetDefaultUserPricingGroup 的带错误形态。
// 鉴权路径必须用它：授权表读不到时不能当成「没有默认分组」，
// 那会让请求静默落到别的分组上，按错误的倍率计费。
func GetDefaultUserPricingGroupE(userId int) (string, bool, error) {
	rows, err := GetUserPricingGroups(userId)
	if err != nil {
		return "", false, err
	}
	for _, row := range rows {
		if row.IsDefault && row.Visible {
			return row.GroupName, true, nil
		}
	}
	return "", false, nil
}

// ChannelBasic 定价分组配置抽屉用的渠道信息。
type ChannelBasic struct {
	Id             int         `json:"id"`
	Name           string      `json:"name"`
	Status         int         `json:"status"`
	IsMultiKey     bool        `json:"is_multi_key"`
	MultiKeySize   int         `json:"multi_key_size"`
	MultiKeyStatus map[int]int `json:"multi_key_status"`
}

// ListPricingGroupChannels returns the configured channels, including disabled channels.
func ListPricingGroupChannels(groupName string) ([]ChannelBasic, error) {
	channels, err := findPricingGroupChannels(DB.Select("id", "group", "name", "status", "channel_info").Order("id ASC"), groupName)
	if err != nil {
		return nil, err
	}
	result := make([]ChannelBasic, 0, len(channels))
	for _, channel := range channels {
		result = append(result, ChannelBasic{
			Id:             channel.Id,
			Name:           channel.Name,
			Status:         channel.Status,
			IsMultiKey:     channel.ChannelInfo.IsMultiKey,
			MultiKeySize:   channel.ChannelInfo.MultiKeySize,
			MultiKeyStatus: channel.ChannelInfo.MultiKeyStatusList,
		})
	}
	return result, nil
}

func bumpUserPricingGroupVersions(tx *gorm.DB, userIds []int) error {
	// 固定锁序：并发改名时按 user_id 升序加锁，避免交叉等待。
	if !slices.IsSorted(userIds) {
		slices.Sort(userIds)
	}
	for batch := range slices.Chunk(userIds, 500) {
		if err := tx.Model(&User{}).
			Where("id IN ? AND pricing_group_version < ?", batch, math.MaxInt64).
			UpdateColumn("pricing_group_version", gorm.Expr("pricing_group_version + 1")).Error; err != nil {
			return err
		}
	}
	return nil
}

// lockPricingGroupsForUpdate 按 name 升序锁定已存在的定价分组，并返回锁定到的行。
// 全局锁序的第一层：同时需要锁 users 的事务必须先调用本函数，再锁用户。
func lockPricingGroupsForUpdate(tx *gorm.DB, names []string) (map[string]PricingGroup, error) {
	ordered := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name == "" || name == "auto" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		ordered = append(ordered, name)
	}
	slices.Sort(ordered)
	locked := make(map[string]PricingGroup, len(ordered))
	for _, name := range ordered {
		var group PricingGroup
		result := lockForUpdate(tx).Where("name = ?", name).Limit(1).Find(&group)
		if result.Error != nil {
			return nil, result.Error
		}
		if result.RowsAffected > 0 {
			locked[name] = group
		}
	}
	return locked, nil
}

// lockUsersForUpdate 按 id 升序批量锁定用户行。
// 全局锁序的第二层：必须在定价分组行锁之后、用户授权行写入之前调用。
func lockUsersForUpdate(tx *gorm.DB, userIds []int) error {
	if len(userIds) == 0 {
		return nil
	}
	ordered := slices.Clone(userIds)
	slices.Sort(ordered)
	ordered = slices.Compact(ordered)
	for batch := range slices.Chunk(ordered, 500) {
		var users []User
		if err := lockForUpdate(tx).Select("id").Where("id IN ?", batch).
			Order("id ASC").Find(&users).Error; err != nil {
			return err
		}
	}
	return nil
}

// legacyPricingFrozen 判断旧配置是否已被切读冻结。
// 切到定价分组读取后，旧配置不能再编辑，其中的引用也就不能再当作改名的前置条件。
func legacyPricingFrozen(tx *gorm.DB) (bool, error) {
	return pricing_group_setting.IsPricingGroupV2ReadEnabled(), nil
}

// legacyPricingConfigReference 检查分组名是否还被 GroupRatio 之外的旧配置引用：
// 自动分组、用户分组专属倍率（外层/内层 key）、可选分组、用户分组可见集。
// 改名后这些地方都不会跟着改，auto 路由会悄悄少一个候选组。
func legacyPricingConfigReference(tx *gorm.DB, name string) (string, bool, error) {
	if slices.Contains(setting.GetAutoGroups(), name) {
		return "自动分组", true, nil
	}
	for userGroup, overrides := range ratio_setting.GetGroupGroupRatioAll() {
		if userGroup == name {
			return "用户分组专属倍率", true, nil
		}
		if _, ok := overrides[name]; ok {
			return "用户分组专属倍率", true, nil
		}
	}
	if _, ok := setting.GetUserUsableGroupsCopy()[name]; ok {
		return "可选分组配置", true, nil
	}
	for _, visible := range ratio_setting.GetGroupRatioSetting().UserGroupVisibleGroups.ReadAll() {
		if slices.Contains(visible, name) {
			return "用户分组可见集", true, nil
		}
	}
	return "", false, nil
}

// 切读后仍被读取、改名时需要同步改写的旧配置项。
const (
	legacyAutoGroupsOptionKey     = "AutoGroups"
	legacyVisibleGroupsOptionKey  = "group_ratio_setting.user_group_visible_groups"
	legacySpecialUsableOptionKey  = "group_ratio_setting.group_special_usable_group"
	legacyGroupRatioOptionKey     = "GroupRatio"
	legacyUsableGroupsOptionKey   = "UserUsableGroups"
	legacyOptionReloadMessageHead = "reload:"
)

// renameLegacyGroupReferences 在改名事务内把仍被读取的旧配置里的旧名替换成新名，
// 返回真正发生变化的配置项（key → 新 JSON）。
//
// 改写基线以数据库为准，并对 options 行加锁：
//   - 不能用本节点内存值：多节点同步有延迟时，内存可能是过期值，写回会覆盖
//     别的节点刚保存的修改；两个节点同时改名也会互相覆盖（读-改-写不原子）。
//   - 库里没有这份配置时（从未保存过），各节点内存里都是同一份启动默认值，
//     这时以它为基线才是「当前实际生效的值」，不存在过期问题。
//
// 只写真正变化的项：没引用旧名的配置不写库，避免把启动默认值固化进 options 表。
func renameLegacyGroupReferences(tx *gorm.DB, oldName, newName string) (map[string]string, error) {
	changed := make(map[string]string, 3)

	// 1. AutoGroups：顺序有意义，替换后去重并保持原顺序。
	autoGroups := setting.GetAutoGroups()
	if raw, persisted, err := lockLegacyOptionValue(tx, legacyAutoGroupsOptionKey); err != nil {
		return nil, err
	} else if persisted {
		autoGroups = nil
		if err := common.UnmarshalJsonStr(raw, &autoGroups); err != nil {
			return nil, fmt.Errorf("读取 %s: %w", legacyAutoGroupsOptionKey, err)
		}
	}
	if renamed, ok := renameInOrderedList(autoGroups, oldName, newName); ok {
		value, err := common.Marshal(renamed)
		if err != nil {
			return nil, err
		}
		changed[legacyAutoGroupsOptionKey] = string(value)
	}

	config := ratio_setting.GetGroupRatioSetting()

	// 2. 用户分组可见集：只改引用了旧名的那几个用户分组，其余原样保留。
	visible := config.UserGroupVisibleGroups.ReadAll()
	visiblePersisted := false
	if raw, persisted, err := lockLegacyOptionValue(tx, legacyVisibleGroupsOptionKey); err != nil {
		return nil, err
	} else if persisted {
		visiblePersisted = true
		visible = map[string][]string{}
		if err := common.UnmarshalJsonStr(raw, &visible); err != nil {
			return nil, fmt.Errorf("读取 %s: %w", legacyVisibleGroupsOptionKey, err)
		}
	}
	visibleChanged := false
	visibleRenamedOnly := map[string][]string{}
	for userGroup, names := range visible {
		if renamed, ok := renameInOrderedList(names, oldName, newName); ok {
			visible[userGroup] = renamed
			visibleRenamedOnly[userGroup] = renamed
			visibleChanged = true
		}
	}
	if visibleChanged {
		// 库里从未保存过：只写引用了旧名的那几个用户分组，不把整份启动默认值一起固化。
		if !visiblePersisted {
			visible = visibleRenamedOnly
		}
		value, err := common.Marshal(visible)
		if err != nil {
			return nil, err
		}
		changed[legacyVisibleGroupsOptionKey] = string(value)
	}

	// 3. 特殊可用分组：key 形如 "name" / "+:name" / "-:name"，前缀要保留。
	special := config.GroupSpecialUsableGroup.ReadAll()
	specialPersisted := false
	if raw, persisted, err := lockLegacyOptionValue(tx, legacySpecialUsableOptionKey); err != nil {
		return nil, err
	} else if persisted {
		specialPersisted = true
		special = map[string]map[string]string{}
		if err := common.UnmarshalJsonStr(raw, &special); err != nil {
			return nil, fmt.Errorf("读取 %s: %w", legacySpecialUsableOptionKey, err)
		}
	}
	specialChanged := false
	specialRenamedOnly := map[string]map[string]string{}
	for userGroup, entries := range special {
		renamed := make(map[string]string, len(entries))
		groupChanged := false
		for rawName, desc := range entries {
			prefix, name := "", rawName
			if strings.HasPrefix(rawName, "+:") || strings.HasPrefix(rawName, "-:") {
				prefix, name = rawName[:2], rawName[2:]
			}
			if name != oldName {
				renamed[rawName] = desc
				continue
			}
			groupChanged = true
			// 新旧名同时存在时保留已有的新名条目，不被旧名覆盖。
			if _, exists := entries[prefix+newName]; exists {
				continue
			}
			renamed[prefix+newName] = desc
		}
		if groupChanged {
			special[userGroup] = renamed
			specialRenamedOnly[userGroup] = renamed
			specialChanged = true
		}
	}
	if specialChanged {
		// 同上：未落库时只写改过的用户分组（启动默认值里是 append_1 之类的占位条目）。
		if !specialPersisted {
			special = specialRenamedOnly
		}
		value, err := common.Marshal(special)
		if err != nil {
			return nil, err
		}
		changed[legacySpecialUsableOptionKey] = string(value)
	}

	// 4. 分组倍率表：占位令牌的候选判定要求可见分组同时在这里有一项
	// （legacyPricingConfig.grants），改名后新名缺这一项，占位令牌会展开为空并 403。
	ratios := ratio_setting.GetGroupRatioCopy()
	if raw, persisted, err := lockLegacyOptionValue(tx, legacyGroupRatioOptionKey); err != nil {
		return nil, err
	} else if persisted {
		ratios = map[string]float64{}
		if err := common.UnmarshalJsonStr(raw, &ratios); err != nil {
			return nil, fmt.Errorf("读取 %s: %w", legacyGroupRatioOptionKey, err)
		}
	}
	if ratio, ok := ratios[oldName]; ok {
		// 整份重写而不是只写新键：这个选项是一整张表，只写一项会把其余分组
		// 全部丢掉、退回内置默认倍率。新旧名同时存在时保留新名的已有值。
		renamed := make(map[string]float64, len(ratios))
		for name, value := range ratios {
			if name == oldName {
				continue
			}
			renamed[name] = value
		}
		if _, exists := ratios[newName]; !exists {
			renamed[newName] = ratio
		}
		value, err := common.Marshal(renamed)
		if err != nil {
			return nil, err
		}
		changed[legacyGroupRatioOptionKey] = string(value)
	}

	// 5. 全局可选分组：占位解析的另一个必要条件（可见 ∩ 可选 ∩ 有倍率）。
	usable := setting.GetUserUsableGroupsCopy()
	if raw, persisted, err := lockLegacyOptionValue(tx, legacyUsableGroupsOptionKey); err != nil {
		return nil, err
	} else if persisted {
		usable = map[string]string{}
		if err := common.UnmarshalJsonStr(raw, &usable); err != nil {
			return nil, fmt.Errorf("读取 %s: %w", legacyUsableGroupsOptionKey, err)
		}
	}
	if desc, ok := usable[oldName]; ok {
		renamed := make(map[string]string, len(usable))
		for name, value := range usable {
			if name == oldName {
				continue
			}
			renamed[name] = value
		}
		if _, exists := usable[newName]; !exists {
			renamed[newName] = desc
		}
		value, err := common.Marshal(renamed)
		if err != nil {
			return nil, err
		}
		changed[legacyUsableGroupsOptionKey] = string(value)
	}

	for key, value := range changed {
		// upsert：库里可能还没有这一行（从未保存过）。只有确实变化的项才会走到这里。
		if err := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "key"}},
			DoUpdates: clause.AssignmentColumns([]string{"value"}),
		}).Create(&Option{Key: key, Value: value}).Error; err != nil {
			return nil, err
		}
	}
	return changed, nil
}

// lockLegacyOptionValue 在事务内加行锁读取一项配置；persisted=false 表示库里没有这一行。
// 锁住之后，并发改名会排队，读-改-写不会互相覆盖（SQLite 由库级写锁串行化）。
func lockLegacyOptionValue(tx *gorm.DB, key string) (string, bool, error) {
	var option Option
	result := lockForUpdate(tx).Where(&Option{Key: key}).Limit(1).Find(&option)
	if result.Error != nil {
		return "", false, result.Error
	}
	if result.RowsAffected == 0 {
		return "", false, nil
	}
	return option.Value, true, nil
}

// renameInOrderedList 把列表里的旧名替换成新名，去重并保持原顺序；ok=false 表示没有引用旧名。
func renameInOrderedList(names []string, oldName, newName string) ([]string, bool) {
	if !slices.Contains(names, oldName) {
		return names, false
	}
	renamed := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		if name == oldName {
			name = newName
		}
		if _, duplicate := seen[name]; duplicate {
			continue
		}
		seen[name] = struct{}{}
		renamed = append(renamed, name)
	}
	return renamed, true
}

// publishLegacyOptionReload 让其他节点从库里重载被改名改写过的旧配置项。
// 只广播 key，不带值：值以数据库为准，避免广播内容与库不一致。
func publishLegacyOptionReload(changed map[string]string) {
	if !common.RedisEnabled || common.RDB == nil || len(changed) == 0 {
		return
	}
	keys := make([]string, 0, len(changed))
	for key := range changed {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	payload := legacyOptionReloadMessageHead + strings.Join(keys, ",")
	if err := common.RDB.Publish(ctx, pricingGroupInvalidateChannel, payload).Err(); err != nil {
		common.SysError("publish legacy option reload failed: " + err.Error())
	}
}

// reloadLegacyOptionsFromDB 是 publishLegacyOptionReload 的接收端：按 key 从库里取值并派发。
func reloadLegacyOptionsFromDB(keys []string) {
	for _, key := range keys {
		var option Option
		if err := DB.Where(&Option{Key: key}).Limit(1).Find(&option).Error; err != nil {
			common.SysError(fmt.Sprintf("reload legacy option %s failed: %v", key, err))
			continue
		}
		if option.Key == "" {
			continue
		}
		if err := updateOptionMap(key, option.Value); err != nil {
			common.SysError(fmt.Sprintf("apply reloaded legacy option %s failed: %v", key, err))
		}
	}
}

func findPricingGroupChannels(query *gorm.DB, groupName string) ([]Channel, error) {
	var channels []Channel
	if err := query.Where(channelGroupFilterCondition(), channelGroupFilterPattern(groupName)).Find(&channels).Error; err != nil {
		return nil, err
	}
	// Keep exact names on databases whose default LIKE comparison folds case.
	// 用 GetGroups 切分：它会 TrimSpace，与路由侧对渠道分组的解析保持一致；
	// 直接 Split 会让 "a, b" 这类带空格的配置漏检，改名时放过仍被引用的分组。
	return slices.DeleteFunc(channels, func(channel Channel) bool {
		return !slices.Contains(channel.GetGroups(), groupName)
	}), nil
}

type PricingGroupCounts struct {
	ChannelIDs   []int
	ChannelCount int
	ModelCount   int
}

// GetPricingGroupCounts returns channels and model counts configured in the pricing panel.
//
// 渠道的 group / models 是逗号分隔的多值列，SQLite / MySQL / PostgreSQL 拆列函数各不相同，
// 所以按分组归并仍留在 Go 侧；代价是这里只需一次全表读，结果整体缓存，
// 渠道或分组变化时由失效通道立即作废。
func GetPricingGroupCounts() (map[string]PricingGroupCounts, error) {
	now := time.Now()
	pricingGroupCacheMu.RLock()
	entry := pricingGroupCountsCache
	generation := pricingGroupCacheGeneration
	routingGeneration := v4RoutingGeneration
	pricingGroupCacheMu.RUnlock()
	if now.Before(entry.expiresAt) {
		// 缓存是全局共享的，命中时回副本（ChannelIDs 也要复制），调用方改动不影响其他请求。
		cached := make(map[string]PricingGroupCounts, len(entry.counts))
		for name, counts := range entry.counts {
			counts.ChannelIDs = append([]int(nil), counts.ChannelIDs...)
			cached[name] = counts
		}
		return cached, nil
	}

	// 分组清单复用 ListPricingGroups 的缓存，避免同一请求里再全表查一次 pricing_groups。
	groups, err := ListPricingGroups()
	if err != nil {
		return nil, err
	}
	var channels []Channel
	if err := DB.Select("id", "group", "models").Order("id ASC").Find(&channels).Error; err != nil {
		return nil, err
	}
	channelsByGroup := make(map[string][]*Channel, len(groups))
	for _, group := range groups {
		channelsByGroup[group.Name] = nil
	}
	for i := range channels {
		channel := &channels[i]
		// 与 findPricingGroupChannels / 路由侧一致：按 GetGroups 切分并 TrimSpace，
		// 否则 "a, b" 这类带空格的渠道分组会在统计里整段漏掉。
		for _, name := range channel.GetGroups() {
			members, ok := channelsByGroup[name]
			if ok && (len(members) == 0 || members[len(members)-1].Id != channel.Id) {
				channelsByGroup[name] = append(members, channel)
			}
		}
	}
	result := make(map[string]PricingGroupCounts, len(groups))
	for _, group := range groups {
		channelIDs := make([]int, 0)
		models := make(map[string]struct{})
		for _, channel := range channelsByGroup[group.Name] {
			channelIDs = append(channelIDs, channel.Id)
			for _, name := range channel.GetModels() {
				if name == "" {
					continue
				}
				models[name] = struct{}{}
			}
		}
		result[group.Name] = PricingGroupCounts{
			ChannelIDs:   channelIDs,
			ChannelCount: len(channelIDs),
			ModelCount:   len(models),
		}
	}
	pricingGroupCacheMu.Lock()
	if generation == pricingGroupCacheGeneration && routingGeneration == v4RoutingGeneration {
		stored := make(map[string]PricingGroupCounts, len(result))
		for name, counts := range result {
			counts.ChannelIDs = append([]int(nil), counts.ChannelIDs...)
			stored[name] = counts
		}
		pricingGroupCountsCache = cachedPricingGroupCountsEntry{counts: stored, expiresAt: now.Add(pricingGroupStatsTTL)}
	}
	pricingGroupCacheMu.Unlock()
	return result, nil
}

// GetUserPricingGroupMap 返回 user_id → (group_name → 授权行)，用于一次取多个用户。
func GetUserPricingGroupMap(userIds []int) (map[int]map[string]UserPricingGroup, error) {
	result := make(map[int]map[string]UserPricingGroup, len(userIds))
	if len(userIds) == 0 {
		return result, nil
	}
	rows := make([]UserPricingGroup, 0)
	if err := DB.Where("user_id IN ?", userIds).Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		byGroup, ok := result[row.UserId]
		if !ok {
			byGroup = make(map[string]UserPricingGroup)
			result[row.UserId] = byGroup
		}
		byGroup[row.GroupName] = row
	}
	return result, nil
}

// ErrPricingGroupVersionConflict 用户授权集合已被别人改过，需要重新加载后再保存。
var ErrPricingGroupVersionConflict = errors.New("用户授权已被其他管理员修改，请刷新后重试")

// GetUserPricingGroupVersion returns the version of the user's entire grant set.
func GetUserPricingGroupVersion(userId int) (int64, error) {
	var user User
	err := DB.Select("pricing_group_version").Take(&user, userId).Error
	return user.PricingGroupVersion, err
}

// GetUserPricingGroupsForEdit reads the version before the uncached grant list.
// A concurrent save can make the returned version stale, so it cannot let an
// older grant list be saved with a newer version.
func GetUserPricingGroupsForEdit(userId int) ([]UserPricingGroup, int64, error) {
	version, err := GetUserPricingGroupVersion(userId)
	if err != nil {
		return nil, 0, err
	}
	var rows []UserPricingGroup
	err = DB.Where("user_id = ?", userId).Find(&rows).Error
	return rows, version, err
}

// PricingGroupGrantChange contains the exact rows captured by a committed save.
type PricingGroupGrantChange struct {
	UserID int                `json:"user_id"`
	Before []UserPricingGroup `json:"before"`
	After  []UserPricingGroup `json:"after"`
}

// LoadUserPricingGroupsTx 读取用户的全部授权行（按分组名排序），用作审计前后快照。
func LoadUserPricingGroupsTx(tx *gorm.DB, userId int) ([]UserPricingGroup, error) {
	rows := make([]UserPricingGroup, 0)
	err := tx.Where("user_id = ?", userId).Order("group_name").Find(&rows).Error
	return rows, err
}

// LoadUserPricingGroupsByUsersTx 一次读出多个用户的授权行（每个用户内按分组名排序），
// 供批量同步做前后快照，避免逐用户查询。
func LoadUserPricingGroupsByUsersTx(tx *gorm.DB, userIds []int) (map[int][]UserPricingGroup, error) {
	result := make(map[int][]UserPricingGroup, len(userIds))
	if len(userIds) == 0 {
		return result, nil
	}
	var rows []UserPricingGroup
	if err := tx.Where("user_id IN ?", userIds).Order("user_id, group_name").Find(&rows).Error; err != nil {
		return nil, err
	}
	for _, row := range rows {
		result[row.UserId] = append(result[row.UserId], row)
	}
	return result, nil
}

// PricingGroupGrantsChanged 判断两份按分组名排序的授权快照在业务字段上是否不同。
func PricingGroupGrantsChanged(before, after []UserPricingGroup) bool {
	if len(before) != len(after) {
		return true
	}
	sameRatio := func(a, b *float64) bool {
		return (a == nil && b == nil) || (a != nil && b != nil && *a == *b)
	}
	for i := range before {
		x, y := before[i], after[i]
		if x.GroupName != y.GroupName || x.Visible != y.Visible || x.IsDefault != y.IsDefault ||
			x.PricingMode != y.PricingMode || !sameRatio(x.RatioOverride, y.RatioOverride) || !sameRatio(x.RatioSpread, y.RatioSpread) {
			return true
		}
	}
	return false
}

// 日志库初始化之前（启动迁移阶段）产生的系统审计先暂存，InitLogDB 之后再写入。
var pendingSystemGrantAudits struct {
	sync.Mutex
	logs []*Log
}

// PricingGroupAuditOperator 是授权变更审计的操作人；Id 为 0 表示系统任务（启动回填等）。
type PricingGroupAuditOperator struct {
	Id       int
	Username string
}

// pricingGroupAuditBatchSize 审计日志批量写入的每批条数。
const pricingGroupAuditBatchSize = 200

// RecordPricingGroupGrantAudits 为批量授权变更（启动回填、旧配置同步）逐用户写审计，
// 记录真实操作人与前后快照。必须在事务提交后调用；写入在后台批量执行，
// 不阻塞发起变更的请求。
func RecordPricingGroupGrantAudits(action string, operator PricingGroupAuditOperator, changes []PricingGroupGrantChange) {
	if len(changes) == 0 {
		return
	}
	adminInfo := map[string]interface{}{"operator": "system"}
	if operator.Id > 0 {
		adminInfo = map[string]interface{}{"admin_id": operator.Id, "admin_username": operator.Username}
	}
	now := common.GetTimestamp()
	logs := make([]*Log, 0, len(changes))
	for _, change := range changes {
		params := map[string]interface{}{"target_user_id": change.UserID, "before": change.Before, "after": change.After}
		logs = append(logs, &Log{
			UserId:    operator.Id,
			Username:  operator.Username,
			CreatedAt: now,
			Type:      LogTypeManage,
			Content:   fmt.Sprintf("%s: user %d", action, change.UserID),
			Other:     common.MapToJsonStr(map[string]interface{}{"op": buildOpField(action, params), "admin_info": adminInfo}),
		})
	}
	if LOG_DB == nil {
		pendingSystemGrantAudits.Lock()
		pendingSystemGrantAudits.logs = append(pendingSystemGrantAudits.logs, logs...)
		pendingSystemGrantAudits.Unlock()
		return
	}
	gopool.Go(func() { writePricingGroupAuditLogs(logs) })
}

// pricingGroupAuditMu 串行化审计落库。SQLite 只有一个写者：后台审计批量写与
// 前台保存/扣费并发时只能靠 busy_timeout 排队，等满仍会失败。审计之间先串行，
// 再对锁冲突做有限重试，避免一次抖动就把整批审计丢掉。
var pricingGroupAuditMu sync.Mutex

func writePricingGroupAuditLogs(logs []*Log) {
	if len(logs) == 0 {
		return
	}
	pricingGroupAuditMu.Lock()
	defer pricingGroupAuditMu.Unlock()
	const attempts = 3
	for attempt := 1; ; attempt++ {
		err := LOG_DB.CreateInBatches(logs, pricingGroupAuditBatchSize).Error
		if err == nil {
			return
		}
		if attempt >= attempts || !isDatabaseLockError(err) {
			common.SysError(fmt.Sprintf("record %d pricing group grant audits failed: %v", len(logs), err))
			return
		}
		// 退避后重试：前台事务通常几十毫秒内结束。
		time.Sleep(time.Duration(attempt) * 100 * time.Millisecond)
	}
}

// isDatabaseLockError 判断是否为 SQLite 的写锁冲突（MySQL/PostgreSQL 上恒为 false）。
func isDatabaseLockError(err error) bool {
	if err == nil {
		return false
	}
	message := strings.ToLower(err.Error())
	return strings.Contains(message, "database is locked") ||
		strings.Contains(message, "database table is locked") ||
		strings.Contains(message, "sqlite_busy")
}

// FlushPendingPricingGroupGrantAudits 写入日志库初始化前暂存的系统审计。
func FlushPendingPricingGroupGrantAudits() {
	pendingSystemGrantAudits.Lock()
	logs := pendingSystemGrantAudits.logs
	pendingSystemGrantAudits.logs = nil
	pendingSystemGrantAudits.Unlock()
	if len(logs) > 0 {
		writePricingGroupAuditLogs(logs)
	}
}

// ErrDefaultPricingGroupRequired 可见定价分组多于一个且无法自动推导默认分组。
var ErrDefaultPricingGroupRequired = errors.New("multiple visible pricing groups require a default")
var ErrPricingGroupMultipleDefaults = errors.New("only one default pricing group is allowed")

// 复制 / 批量套用授权的业务错误，由控制器翻译成 i18n 文案。
var (
	ErrPricingGroupCopyFromSelf      = errors.New("cannot copy pricing groups from the same user")
	ErrPricingGroupCopySourceEmpty   = errors.New("source user has no pricing group grants")
	ErrPricingGroupUserGroupRequired = errors.New("user group must not be empty")
	ErrPricingGroupAutoNotEnabled    = errors.New("auto groups are not enabled")
)

// PricingGroupNotSelectableError 表示分组已停止对新授权开放。
type PricingGroupNotSelectableError struct {
	GroupName string
}

func (err *PricingGroupNotSelectableError) Error() string {
	return fmt.Sprintf("pricing group %q is not selectable", err.GroupName)
}

// normalizePricingGroupDefaults keeps exactly one visible default grant.
//   - 可见分组为 0：清空默认；
//   - 可见分组为 1：该分组自动成为默认；
//   - 可见分组 >= 2 且未指定：用户自身分组已授权则用它，否则要求显式选择。
func normalizePricingGroupDefaults(rows []UserPricingGroup, userGroup string) error {
	visible := 0
	defaultIndex := -1
	for i := range rows {
		if !rows[i].Visible {
			rows[i].IsDefault = false
			continue
		}
		visible++
		if rows[i].IsDefault {
			if defaultIndex >= 0 {
				return ErrPricingGroupMultipleDefaults
			}
			defaultIndex = i
		}
	}
	if visible == 0 {
		return nil
	}
	if visible == 1 {
		for i := range rows {
			if rows[i].Visible {
				rows[i].IsDefault = true
			}
		}
		return nil
	}
	if defaultIndex >= 0 {
		return nil
	}
	for i := range rows {
		if rows[i].Visible && rows[i].GroupName == userGroup {
			rows[i].IsDefault = true
			return nil
		}
	}
	return ErrDefaultPricingGroupRequired
}

// SaveUserPricingGroups atomically replaces the user's grants and increments the
// version. Callbacks receive the committed before/after snapshots for auditing.
func SaveUserPricingGroups(userId int, rows []UserPricingGroup, expectedVersion int64, onCommitted ...func(PricingGroupGrantChange)) error {
	return saveUserPricingGroups(userId, rows, expectedVersion, true, onCommitted...)
}

// saveUserPricingGroups 是 SaveUserPricingGroups 的内部实现。批量套用需要改多个用户时，
// 由调用方传 invalidateCaches=false，在批次结束后统一失效一次，避免每个用户都触发
// 一轮 Redis 广播和全节点缓存清空。
func saveUserPricingGroups(userId int, rows []UserPricingGroup, expectedVersion int64, invalidateCaches bool, onCommitted ...func(PricingGroupGrantChange)) error {
	change := PricingGroupGrantChange{UserID: userId}
	err := DB.Transaction(func(tx *gorm.DB) error {
		rows = slices.Clone(rows)
		groupNames := make([]string, 0, len(rows))
		for _, row := range rows {
			groupNames = append(groupNames, row.GroupName)
		}
		// 先锁所有被引用的定价分组，再锁用户；顺序与改名（先分组、后用户）一致。
		lockedGroups, err := lockPricingGroupsForUpdate(tx, groupNames)
		if err != nil {
			return err
		}
		var user User
		if err := lockForUpdate(tx).Select("id", "pricing_group_version", commonGroupCol).First(&user, userId).Error; err != nil {
			return err
		}
		if user.PricingGroupVersion != expectedVersion {
			return ErrPricingGroupVersionConflict
		}
		if err := normalizePricingGroupDefaults(rows, user.Group); err != nil {
			return err
		}
		if err := tx.Where("user_id = ?", userId).Order("group_name").Find(&change.Before).Error; err != nil {
			return err
		}
		previous := make(map[string]UserPricingGroup, len(change.Before))
		for _, row := range change.Before {
			previous[row.GroupName] = row
		}
		ordered := slices.Clone(rows)
		sort.Slice(ordered, func(i, j int) bool { return ordered[i].GroupName < ordered[j].GroupName })
		for _, row := range ordered {
			var group PricingGroup
			var found bool
			if row.GroupName == "auto" {
				if row.Visible && !previous[row.GroupName].Visible && len(setting.GetAutoGroups()) == 0 {
					return ErrPricingGroupAutoNotEnabled
				}
				// auto 仅代表自动选组授权，没有独立的计费倍率。
				continue
			} else {
				group, found = lockedGroups[row.GroupName]
				// 分组已被删除或改名，而这一行是不可见的历史授权：允许原样保存。
				// 这种行不参与路由也不参与计价，但拒绝的话该用户的整表保存会一直
				// 失败，且管理员在 UI 上没有任何办法把它删掉。
				if !found && !row.Visible {
					continue
				}
				if !found {
					return gorm.ErrRecordNotFound
				}
				if row.Visible && !group.UserSelectable && !previous[row.GroupName].Visible {
					return &PricingGroupNotSelectableError{GroupName: row.GroupName}
				}
			}
			mode := pricing_group_setting.NormalizePricingMode(row.PricingMode)
			var ratioErr error
			if mode == pricing_group_setting.PricingModeSpread && row.RatioSpread != nil {
				ratioErr = pricing_group_setting.ValidateSpreadAgainstBase(*row.RatioSpread, group.DefaultRatio)
			} else if row.RatioOverride != nil {
				ratioErr = pricing_group_setting.ValidateFixedRatio(*row.RatioOverride)
			}
			if errors.Is(ratioErr, pricing_group_setting.ErrRatioZeroNotAllowed) {
				var existing UserPricingGroup
				err := lockForUpdate(tx).Where("user_id = ? AND group_name = ?", userId, row.GroupName).Take(&existing).Error
				if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
					return err
				}
				if err == nil && (!row.Visible || existing.Visible) && mode == pricing_group_setting.NormalizePricingMode(existing.PricingMode) {
					if mode == pricing_group_setting.PricingModeSpread {
						if existing.RatioSpread != nil && row.RatioSpread != nil && *existing.RatioSpread == *row.RatioSpread {
							ratioErr = nil
						}
					} else if existing.RatioOverride != nil && row.RatioOverride != nil && *existing.RatioOverride == *row.RatioOverride {
						ratioErr = nil
					}
				}
			}
			if ratioErr != nil {
				return fmt.Errorf("定价分组 %q: %w", row.GroupName, ratioErr)
			}
		}
		keep := make(map[string]struct{}, len(rows))
		now := time.Now().Unix()
		for i := range rows {
			row := rows[i]
			// 整表替换：行可能来自另一个用户的复制，主键必须重新生成，
			// 否则会带着源行的 id 插入，直接撞主键。
			row.Id = 0
			row.UserId = userId
			keep[row.GroupName] = struct{}{}
			row.CreatedAt = now
			row.UpdatedAt = now
			err := tx.Clauses(clause.OnConflict{
				Columns:   []clause.Column{{Name: "user_id"}, {Name: "group_name"}},
				DoUpdates: clause.AssignmentColumns([]string{"pricing_mode", "ratio_override", "ratio_spread", "is_default", "visible", "updated_at"}),
			}).Create(&row).Error
			if err != nil {
				return err
			}
		}
		existing := make([]UserPricingGroup, 0)
		if err := tx.Where("user_id = ?", userId).Find(&existing).Error; err != nil {
			return err
		}
		stale := make([]int, 0)
		for _, row := range existing {
			if _, ok := keep[row.GroupName]; !ok {
				stale = append(stale, row.Id)
			}
		}
		if len(stale) > 0 {
			if err := tx.Where("id IN ?", stale).Delete(&UserPricingGroup{}).Error; err != nil {
				return err
			}
		}
		// 清理指向已不存在分组的残留授权行：这类行不参与路由也不参与计价，管理端
		// 编辑器又看不到，留着只会变成「保存成功但脏数据永远清不掉」。
		// auto 不在 pricing_groups 表里，必须排除。
		// 用 NOT EXISTS 而不是 NOT IN：子查询一旦出现 NULL，NOT IN 会对每一行
		// 求值为 NULL，整条删除静默失效。
		if err := tx.Where("user_id = ? AND group_name <> ?", userId, "auto").
			Where("NOT EXISTS (SELECT 1 FROM pricing_groups pg WHERE pg.name = user_pricing_groups.group_name)").
			Delete(&UserPricingGroup{}).Error; err != nil {
			return err
		}
		// Increment in the same transaction, including when the new list is empty.
		if user.PricingGroupVersion == math.MaxInt64 {
			return errors.New("pricing group version exhausted")
		}
		if err := tx.Model(&user).UpdateColumn("pricing_group_version", user.PricingGroupVersion+1).Error; err != nil {
			return err
		}
		return tx.Where("user_id = ?", userId).Order("group_name").Find(&change.After).Error
	})
	if err == nil {
		// 写成功后立刻失效读取缓存，避免计费读到旧授权/旧倍率。
		if invalidateCaches {
			InvalidatePricingGroupCaches()
		}
		for _, notify := range onCommitted {
			notify(change)
		}
	}
	return err
}

// CopyUserPricingGroups 把源用户的可见分组与倍率整表复制给目标用户。
// 用于「按用户分组批量套用」：新客户直接套已有客户的配置，不用逐行勾。
func CopyUserPricingGroups(targetUserId, sourceUserId int, onCommitted ...func(PricingGroupGrantChange)) error {
	if targetUserId <= 0 || sourceUserId <= 0 {
		return errors.New("invalid user id")
	}
	if targetUserId == sourceUserId {
		return ErrPricingGroupCopyFromSelf
	}
	source, err := GetUserPricingGroups(sourceUserId)
	if err != nil {
		return err
	}
	if len(source) == 0 {
		return ErrPricingGroupCopySourceEmpty
	}
	// auto 不是普通定价分组，可能只存在于目标用户：
	// 源用户没配 auto 时要保留目标用户原有的 auto 行，避免整表替换把它删掉。
	return applyCopiedPricingGroups(targetUserId, source, true, onCommitted...)
}

// BatchCopyUserPricingGroups 把源用户的定价分组授权套用给某个用户分组下的全部用户。
// 返回实际写入的用户数；源用户自身会被跳过。
func BatchCopyUserPricingGroups(sourceUserId int, userGroup string, onCommitted ...func(PricingGroupGrantChange)) (int, error) {
	if sourceUserId <= 0 {
		return 0, errors.New("invalid source user id")
	}
	userGroup = strings.TrimSpace(userGroup)
	if userGroup == "" {
		return 0, ErrPricingGroupUserGroupRequired
	}
	source, err := GetUserPricingGroups(sourceUserId)
	if err != nil {
		return 0, err
	}
	if len(source) == 0 {
		return 0, ErrPricingGroupCopySourceEmpty
	}
	targetIds := make([]int, 0)
	if err := DB.Model(&User{}).Where(commonGroupCol+" = ?", userGroup).Order("id").Pluck("id", &targetIds).Error; err != nil {
		return 0, err
	}
	applied := 0
	for _, targetId := range targetIds {
		if targetId == sourceUserId {
			continue
		}
		// 批次内不逐用户广播：否则一次上千人的套用会触发上千轮
		// Redis 广播和全节点缓存清空。批次结束后统一失效一次。
		if err := applyCopiedPricingGroups(targetId, source, false, onCommitted...); err != nil {
			InvalidatePricingGroupCaches()
			return applied, &PricingGroupBatchApplyError{UserID: targetId, Err: err}
		}
		applied++
	}
	if applied > 0 {
		InvalidatePricingGroupCaches()
	}
	return applied, nil
}

// PricingGroupBatchApplyError 批量套用在某个用户上失败；前面的用户已提交。
type PricingGroupBatchApplyError struct {
	UserID int
	Err    error
}

func (err *PricingGroupBatchApplyError) Error() string {
	return fmt.Sprintf("apply pricing groups to user %d: %v", err.UserID, err.Err)
}

func (err *PricingGroupBatchApplyError) Unwrap() error {
	return err.Err
}

func applyCopiedPricingGroups(targetUserId int, source []UserPricingGroup, invalidateCaches bool, onCommitted ...func(PricingGroupGrantChange)) error {
	// Read the version first so any intervening save causes a conflict.
	version, err := GetUserPricingGroupVersion(targetUserId)
	if err != nil {
		return err
	}
	var targetAuto []UserPricingGroup
	if err := DB.Where("user_id = ? AND group_name = ?", targetUserId, "auto").Find(&targetAuto).Error; err != nil {
		return err
	}
	return saveUserPricingGroups(targetUserId, appendAutoRowIfMissing(source, targetAuto), version, invalidateCaches, onCommitted...)
}

// appendAutoRowIfMissing 复制授权时保留目标用户已有的 auto 行：
// auto 不属于 pricing_groups，源用户没配时整表替换会把目标用户的自动分组授权删掉。
// 源用户的 auto 行若不可见，等于他本身就没开自动选组，不能拿它去覆盖目标用户的可见授权。
func appendAutoRowIfMissing(source, target []UserPricingGroup) []UserPricingGroup {
	hasDefault := false
	for _, row := range source {
		hasDefault = hasDefault || row.IsDefault
		if row.GroupName == "auto" && row.Visible {
			return source
		}
	}
	for _, row := range target {
		if row.GroupName == "auto" {
			merged := make([]UserPricingGroup, 0, len(source)+1)
			merged = append(merged, source...)
			row.IsDefault = row.IsDefault && row.Visible && !hasDefault
			merged = append(merged, row)
			return merged
		}
	}
	return source
}

// LockUneditedPricingUsers locks the same user rows as SaveUserPricingGroups and
// checks their current versions before migrating or syncing grants.
func LockUneditedPricingUsers(tx *gorm.DB, userIds []int) (map[int]bool, error) {
	eligible := make(map[int]bool, len(userIds))
	if len(userIds) == 0 {
		return eligible, nil
	}
	var users []User
	if err := lockForUpdate(tx).Select("id", "pricing_group_version").Where("id IN ?", userIds).
		Order("id ASC").Find(&users).Error; err != nil {
		return nil, err
	}
	for _, user := range users {
		if user.PricingGroupVersion == 0 {
			eligible[user.Id] = true
		}
	}
	return eligible, nil
}

// BatchInsertUserPricingGroups migrates grants only for users without a manual save.
func BatchInsertUserPricingGroups(rows []UserPricingGroup, databases ...*gorm.DB) (int, error) {
	db := DB
	if len(databases) > 0 {
		db = databases[0]
	}
	if len(rows) == 0 {
		return 0, nil
	}
	now := time.Now().Unix()
	userIds := make([]int, 0)
	seen := make(map[int]bool)
	for _, row := range rows {
		if !seen[row.UserId] {
			seen[row.UserId] = true
			userIds = append(userIds, row.UserId)
		}
	}
	inserted := 0
	err := db.Transaction(func(tx *gorm.DB) error {
		eligible, err := LockUneditedPricingUsers(tx, userIds)
		if err != nil {
			return err
		}
		pending := make([]UserPricingGroup, 0, len(rows))
		for _, row := range rows {
			if eligible[row.UserId] {
				row.CreatedAt, row.UpdatedAt = now, now
				pending = append(pending, row)
			}
		}
		if len(pending) == 0 {
			return nil
		}
		result := tx.Clauses(clause.OnConflict{
			Columns:   []clause.Column{{Name: "user_id"}, {Name: "group_name"}},
			DoNothing: true,
		}).CreateInBatches(pending, 200)
		inserted = int(result.RowsAffected)
		return result.Error
	})
	if err != nil {
		return 0, err
	}
	if inserted > 0 && len(databases) == 0 {
		InvalidatePricingGroupCaches()
	}
	return inserted, nil
}

// UserGroupPair 迁移展开用的最小用户信息。
type UserGroupPair struct {
	Id                  int
	Group               string
	Role                int
	Status              int
	PricingGroupVersion int64
}

// ListUserIdsAndGroups 返回迁移所需的用户 ID、分组和角色。
func ListUserIdsAndGroups() ([]UserGroupPair, error) {
	rows := make([]UserGroupPair, 0)
	err := DB.Model(&User{}).
		Select([]string{"id", "group", "role", "status", "pricing_group_version"}).
		Scan(&rows).Error
	return rows, err
}

// ListActiveCommonUserIdsAndGroups 返回启用中的非 root 用户（v4 空可见集巡检用）。
// root 不受可见性限制，算进来会变成误报；停用用户不在运维口径内。
func ListActiveCommonUserIdsAndGroups() ([]UserGroupPair, error) {
	rows := make([]UserGroupPair, 0)
	err := DB.Model(&User{}).
		Select("id, "+commonGroupCol+" AS "+commonGroupCol).
		Where("role < ? AND status = ?", common.RoleRootUser, common.UserStatusEnabled).
		Scan(&rows).Error
	return rows, err
}
