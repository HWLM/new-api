package service

import (
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// legacyPricingConfig 是旧分组配置（GroupRatio / GroupGroupRatio / 可选分组 /
// 可见集 / 特殊增删 / 自动分组）的一次性快照。定价分组迁移与旧配置同步都以它为基线。
type legacyPricingConfig struct {
	Ratios    map[string]float64            `json:"ratios"`
	Overrides map[string]map[string]float64 `json:"overrides"`
	Usable    map[string]string             `json:"usable"`
	Visible   map[string][]string           `json:"visible"`
	Special   map[string]map[string]string  `json:"special"`
	Auto      []string                      `json:"auto"`
}

// pricingMigrationMu 串行化旧配置同步、一次性迁移与默认分组回填，
// 避免两条写路径用同一份基线互相覆盖。
var pricingMigrationMu sync.Mutex

var legacyBaselineCache struct {
	sync.Mutex
	db         *gorm.DB
	generation uint64
	expiresAt  time.Time
	baseline   legacyPricingConfig
}

func cachedLegacyPricingBaseline() (legacyPricingConfig, error) {
	legacyBaselineCache.Lock()
	defer legacyBaselineCache.Unlock()
	for {
		generation := model.PricingGroupCacheGeneration()
		if legacyBaselineCache.db == model.DB && legacyBaselineCache.generation == generation && time.Now().Before(legacyBaselineCache.expiresAt) {
			return legacyBaselineCache.baseline, nil
		}
		baseline, err := legacyPricingBaseline(model.DB)
		if err != nil {
			return legacyPricingConfig{}, err
		}
		if generation != model.PricingGroupCacheGeneration() {
			continue
		}
		legacyBaselineCache.db = model.DB
		legacyBaselineCache.generation = generation
		legacyBaselineCache.baseline = baseline
		legacyBaselineCache.expiresAt = time.Now().Add(time.Second)
		return baseline, nil
	}
}

var legacyPricingOptionKeys = []any{
	"GroupRatio", "GroupGroupRatio", "UserUsableGroups", "AutoGroups",
	"group_ratio_setting.user_group_visible_groups", "group_ratio_setting.group_special_usable_group",
}

func currentLegacyPricing() legacyPricingConfig {
	config := ratio_setting.GetGroupRatioSetting()
	return legacyPricingConfig{
		Ratios: ratio_setting.GetGroupRatioCopy(), Overrides: ratio_setting.GetGroupGroupRatioAll(),
		Usable: setting.GetUserUsableGroupsCopy(), Visible: config.UserGroupVisibleGroups.ReadAll(),
		Special: config.GroupSpecialUsableGroup.ReadAll(), Auto: setting.GetAutoGroups(),
	}
}

func (legacy legacyPricingConfig) grants(userGroup string) map[string]struct{} {
	result := make(map[string]struct{})
	for _, name := range legacy.Visible[userGroup] {
		if _, ok := legacy.Usable[name]; !ok {
			continue
		}
		if _, removed := legacy.Special[userGroup]["-:"+name]; removed {
			continue
		}
		if _, exists := legacy.Ratios[name]; exists || name == "auto" {
			result[name] = struct{}{}
		}
	}
	// ⛔ 不要把 GroupSpecialUsableGroup 的正向条目（"+:X" / 无前缀 X）并进授权集。
	// 旧运行时（getConfiguredUsableGroups）对非 root 用户只从可见集里挑分组，
	// 并要求分组在全局可选分组里、未被 "-:" 排除；"+:X" 若不在可见集，旧路径下
	// 普通用户本来就用不了。并进来等于迁移时放大权限。
	return result
}

func (legacy legacyPricingConfig) ratio(userGroup, group string) float64 {
	if value, ok := legacy.Overrides[userGroup][group]; ok {
		return value
	}
	if value, ok := legacy.Ratios[group]; ok {
		return value
	}
	return 1
}

func legacyPricingBaseline(db *gorm.DB) (legacyPricingConfig, error) {
	return persistedLegacyPricing(db)
}

func persistedLegacyPricing(db *gorm.DB) (legacyPricingConfig, error) {
	// Older installations only persist overrides to the startup defaults.
	baseline := currentLegacyPricing()
	var options []model.Option
	if err := db.Where(clause.IN{Column: clause.Column{Name: "key"}, Values: legacyPricingOptionKeys}).Find(&options).Error; err != nil {
		return legacyPricingConfig{}, err
	}
	for _, option := range options {
		if _, err := baseline.setOption(option.Key, option.Value); err != nil {
			return legacyPricingConfig{}, fmt.Errorf("legacy pricing option %s: %w", option.Key, err)
		}
	}
	return baseline, nil
}

// placeholderCandidates 按旧配置展开「写了用户分组」的令牌候选清单。
func (legacy legacyPricingConfig) placeholderCandidates(user model.UserGroupPair, groups []string) ([]string, bool) {
	if user.Role >= common.RoleRootUser {
		return groups, true
	}
	configured := legacy.Visible[user.Group]
	grants := legacy.grants(user.Group)
	if len(configured) == 0 {
		return nil, false
	}
	for _, group := range configured {
		if _, ok := grants[group]; !ok {
			return nil, false
		}
	}
	ordered := make([]string, 0, len(configured))
	for _, group := range legacy.Auto {
		if slices.Contains(configured, group) && !slices.Contains(ordered, group) {
			ordered = append(ordered, group)
		}
	}
	for _, group := range configured {
		if !slices.Contains(ordered, group) {
			ordered = append(ordered, group)
		}
	}
	resolved := make([]string, 0, len(groups)+len(ordered))
	for _, group := range groups {
		if group == user.Group {
			for _, name := range ordered {
				if !slices.Contains(resolved, name) {
					resolved = append(resolved, name)
				}
			}
		} else if !slices.Contains(resolved, group) {
			resolved = append(resolved, group)
		}
	}
	return resolved, true
}

func ResolveV4LegacyTokenGroups(token *model.Token, userGroup string, role int, usable map[string]string) []string {
	var baseline legacyPricingConfig
	if token.LegacyGroupCandidates == nil || token.LegacyGroupPlaceholder == nil {
		var err error
		baseline, err = cachedLegacyPricingBaseline()
		if err != nil {
			return nil
		}
	}
	return baseline.v4LegacyTokenGroups(token, model.UserGroupPair{Id: token.UserId, Group: userGroup, Role: role}, func(group string) bool {
		return CanUseBillingGroup(usable, group, true)
	})
}

func (baseline legacyPricingConfig) v4LegacyTokenGroups(token *model.Token, user model.UserGroupPair, allowed func(string) bool) []string {
	groups := token.GetGroups()
	var candidates []string
	placeholder := ""
	if token.LegacyGroupCandidates == nil {
		candidates, _ = baseline.placeholderCandidates(user, groups)
		if user.Role < common.RoleRootUser {
			placeholder = user.Group
		}
	} else {
		snapshot := model.Token{Group: *token.LegacyGroupCandidates}
		candidates = snapshot.GetGroups()
		if token.LegacyGroupPlaceholder != nil {
			placeholder = *token.LegacyGroupPlaceholder
		} else if user.Role < common.RoleRootUser {
			// Older snapshots only recorded the output. Reconstruct the original
			// placeholder if the frozen configuration identifies it uniquely.
			for _, group := range groups {
				previousUser := user
				previousUser.Group = group
				expanded, ok := baseline.placeholderCandidates(previousUser, groups)
				if ok && slices.Equal(expanded, candidates) {
					if placeholder != "" {
						placeholder = ""
						break
					}
					placeholder = group
				}
			}
		}
	}
	for _, group := range groups {
		if group != placeholder && !allowed(group) {
			return nil
		}
	}
	return slices.DeleteFunc(candidates, func(group string) bool { return !allowed(group) })
}

func (next *legacyPricingConfig) setOption(key, value string) (bool, error) {
	var target any
	switch key {
	case "GroupRatio":
		target = &next.Ratios
		next.Ratios = nil
	case "GroupGroupRatio":
		target = &next.Overrides
		next.Overrides = nil
	case "UserUsableGroups":
		target = &next.Usable
		next.Usable = nil
	case "group_ratio_setting.user_group_visible_groups":
		target = &next.Visible
		next.Visible = nil
	case "group_ratio_setting.group_special_usable_group":
		target = &next.Special
		next.Special = nil
	case "AutoGroups":
		target = &next.Auto
		next.Auto = nil
	default:
		return false, nil
	}
	return true, common.UnmarshalJsonStr(value, target)
}

// legacyUserSyncBatchSize 旧配置同步每个事务处理的用户数：每批只短暂锁住这些用户行，
// 不能像整体一个事务那样长时间锁住全部用户、阻塞扣费。
const legacyUserSyncBatchSize = 200

// 授权重建的失败重试：失败多为一次锁冲突或连接抖动，原地退避重试比把任务
// 丢回给管理员更可靠。总耗时上限约 2s + 4s = 6s，不会长时间占住后台槽位。
const (
	legacyGrantSyncMaxAttempts = 3
	legacyGrantSyncRetryBase   = 2 * time.Second
)

// UpdateLegacyPricingOption keeps legacy options and their migrated rows in sync.
//
// 配置项与定价分组行在一个事务里提交；用户授权随后分批（每批一个短事务）重建。
// 某一批失败时已提交的批次保留，再次保存同一配置会按新配置重建全部用户、自然补齐。
func UpdateLegacyPricingOption(key, value string, operator model.PricingGroupAuditOperator) (bool, error) {
	if !slices.Contains(legacyPricingOptionKeys, any(key)) {
		return false, nil
	}
	pricingMigrationMu.Lock()
	defer pricingMigrationMu.Unlock()
	var next legacyPricingConfig
	var previous legacyPricingConfig
	err := model.UpdateOptionWith(key, value, func(tx *gorm.DB) error {
		if err := lockLegacyPricingWrites(tx); err != nil {
			return err
		}
		old, err := persistedLegacyPricing(tx)
		if err != nil {
			return err
		}
		previous = old
		next = old
		if _, err := next.setOption(key, value); err != nil {
			return err
		}
		return syncLegacyPricingGroups(tx, old, next)
	})
	if err != nil {
		return true, err
	}
	model.InvalidatePricingGroupCaches()
	if err := applyLegacyPricingRuntime(key, value); err != nil {
		return true, err
	}
	if !legacyOptionAffectsGrants([]string{key}) {
		return true, nil
	}
	scheduleLegacyUserGrantSync(previous, next, operator)
	return true, nil
}

// legacyGrantOptionKeys 是会影响用户可见授权集合的旧配置项。
// AutoGroups 只影响候选顺序，不需要重建授权，避免无关保存触发全量写用户。
var legacyGrantOptionKeys = []any{
	"GroupRatio", "GroupGroupRatio", "UserUsableGroups",
	"group_ratio_setting.user_group_visible_groups",
	"group_ratio_setting.group_special_usable_group",
}

func legacyOptionAffectsGrants(keys []string) bool {
	for _, key := range keys {
		if slices.Contains(legacyGrantOptionKeys, any(key)) {
			return true
		}
	}
	return false
}

// legacyPricingNestedMapEqual 比较「用户分组 → 值」的配置表，nil 与空表视为相等。
// 保存路径每次都会先置 nil 再反序列化，nil/空表的差异不代表配置变化。
func legacyPricingNestedMapEqual[T any](a, b map[string]T) bool {
	if len(a) != len(b) {
		return false
	}
	for key, value := range a {
		other, ok := b[key]
		if !ok || !reflect.DeepEqual(value, other) {
			return false
		}
	}
	return true
}

// legacyGrantsInputChanged 判断本次保存是否真的改变了用户授权的输入。
//
// 用户授权行只由「分组集合（Ratios 的键）、专属倍率（Overrides）、可选分组
// （Usable）、可见集（Visible）、特殊增删（Special）」决定；只是改某个分组的
// 基础倍率数值时，授权行不变，不需要重建全部用户。
func legacyGrantsInputChanged(old, next legacyPricingConfig) bool {
	if len(old.Ratios) != len(next.Ratios) {
		return true
	}
	for name := range old.Ratios {
		if _, ok := next.Ratios[name]; !ok {
			return true
		}
	}
	return !legacyPricingNestedMapEqual(old.Overrides, next.Overrides) ||
		!legacyPricingNestedMapEqual(old.Usable, next.Usable) ||
		!legacyPricingNestedMapEqual(old.Visible, next.Visible) ||
		!legacyPricingNestedMapEqual(old.Special, next.Special)
}

// legacyGrantSyncRequest 是一次待执行的全量授权重建。
type legacyGrantSyncRequest struct {
	next     legacyPricingConfig
	operator model.PricingGroupAuditOperator
}

// legacyGrantSyncSlot 保存最近一次待重建的旧配置快照。
// 连续保存合并成一次重建：后台只按最新快照跑一轮，避免每次保存都排一轮全量。
var legacyGrantSyncSlot struct {
	sync.Mutex
	pending *legacyGrantSyncRequest
	running bool
}

// 旧配置授权重建的持久化状态。重建在后台进行，排队任务只在内存里：
// 落库才能重启续跑，也才能作为「切读前置条件」与前端提示的依据。
const legacyGrantSyncStatusOptionKey = "pricing_group_legacy_sync_status"

type legacyGrantSyncStatus struct {
	Pending    bool   `json:"pending"`
	StartedAt  int64  `json:"started_at,omitempty"`
	FinishedAt int64  `json:"finished_at,omitempty"`
	OK         bool   `json:"ok"`
	Error      string `json:"error,omitempty"`
	Users      int    `json:"users,omitempty"`
	OperatorID int    `json:"operator_id,omitempty"`
}

// readLegacyGrantSyncStatusE 读取持久化的重建状态；读库或解码失败如实返回错误。
// 切读前置检查必须用它：把「读不到」当成「没有任务」会放行未完成的切读。
func readLegacyGrantSyncStatusE() (legacyGrantSyncStatus, error) {
	var option model.Option
	if err := model.DB.Where(&model.Option{Key: legacyGrantSyncStatusOptionKey}).Limit(1).Find(&option).Error; err != nil {
		return legacyGrantSyncStatus{}, err
	}
	if option.Value == "" {
		return legacyGrantSyncStatus{}, nil
	}
	var status legacyGrantSyncStatus
	if err := common.UnmarshalJsonStr(option.Value, &status); err != nil {
		return legacyGrantSyncStatus{}, err
	}
	return status, nil
}

// readLegacyGrantSyncStatus 是宽容形态，只给提示类场景用（保存响应里的 sync_pending、
// 重启续跑）：读不到就当成没有任务并告警，不能用于切读判断。
func readLegacyGrantSyncStatus() legacyGrantSyncStatus {
	status, err := readLegacyGrantSyncStatusE()
	if err != nil {
		common.SysError("read legacy grant sync status failed: " + err.Error())
		return legacyGrantSyncStatus{}
	}
	return status
}

func writeLegacyGrantSyncStatus(status legacyGrantSyncStatus) {
	value, err := common.Marshal(status)
	if err != nil {
		common.SysError("marshal legacy grant sync status failed: " + err.Error())
		return
	}
	if err := model.DB.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{"value"}),
	}).Create(&model.Option{Key: legacyGrantSyncStatusOptionKey, Value: string(value)}).Error; err != nil {
		common.SysError("persist legacy grant sync status failed: " + err.Error())
	}
}

// persistLegacyGrantSyncStatus 在迁移锁保护下写状态。
//
// 状态存在 options 表，而 options 是所有配置保存的热表：SQLite 只有库级写锁，
// 后台 goroutine 不加锁地写会和请求里的事务互相等锁（database is deadlocked）。
// 调用方已经持锁时（scheduleLegacyUserGrantSync）必须直接用 writeLegacyGrantSyncStatus，
// 否则会自锁（Mutex 不可重入）。
func persistLegacyGrantSyncStatus(status legacyGrantSyncStatus) {
	pricingMigrationMu.Lock()
	defer pricingMigrationMu.Unlock()
	writeLegacyGrantSyncStatus(status)
}

// LegacyGrantSyncPending 报告是否还有未完成（排队或执行中）的旧配置授权重建。
func LegacyGrantSyncPending() bool {
	return readLegacyGrantSyncStatus().Pending
}

// LegacyGrantSyncState 是切读前置检查用的一次性快照。
// 分成两次读（先问是否在跑、再问上次是否失败）会在两次之间被后台任务改掉，
// 导致提示与实际状态错位。
type LegacyGrantSyncState struct {
	Pending   bool
	LastError string
	Users     int
}

// CurrentLegacyGrantSyncState 一次读出切读判断所需的全部状态。
//
// 读不到状态返回错误：切读检查必须把「未知」当成「不能切」，否则会在授权
// 没重建完时放行。本节点内存里还有任务在跑或在排队，也一律算 pending——
// 持久化状态只在整个队列跑空后才写「已完成」，这里再兜一层，避免读到中间态。
func CurrentLegacyGrantSyncState() (LegacyGrantSyncState, error) {
	status, err := readLegacyGrantSyncStatusE()
	if err != nil {
		return LegacyGrantSyncState{}, err
	}
	state := LegacyGrantSyncState{Pending: status.Pending, Users: status.Users}
	legacyGrantSyncSlot.Lock()
	if legacyGrantSyncSlot.running || legacyGrantSyncSlot.pending != nil {
		state.Pending = true
	}
	legacyGrantSyncSlot.Unlock()
	if !status.OK && status.Error != "" {
		state.LastError = status.Error
	}
	return state, nil
}

// ResumeLegacyPricingGrantSync 进程重启后接着跑未完成的授权重建。
// 不续跑会留下「部分用户新、部分用户旧」的混合授权。
func ResumeLegacyPricingGrantSync() {
	status := readLegacyGrantSyncStatus()
	if !status.Pending {
		return
	}
	if pricing_group_setting.IsPricingGroupV2ReadEnabled() {
		// 已切读：旧配置冻结，重建不会再执行。清掉 pending，避免每次重启都重试；
		// 不写 Error，避免把它算成「最近一次重建失败」永久挡住后续操作。
		common.SysLog("legacy grant rebuild pending at startup but the v4 read path is already enabled; clearing")
		writeLegacyGrantSyncStatus(legacyGrantSyncStatus{FinishedAt: common.GetTimestamp()})
		return
	}
	baseline, err := persistedLegacyPricing(model.DB)
	if err != nil {
		common.SysError("resume legacy grant sync failed: " + err.Error())
		return
	}
	legacyGrantSyncSlot.Lock()
	if legacyGrantSyncSlot.running {
		legacyGrantSyncSlot.Unlock()
		return
	}
	legacyGrantSyncSlot.pending = &legacyGrantSyncRequest{
		next:     baseline,
		operator: model.PricingGroupAuditOperator{Id: status.OperatorID},
	}
	legacyGrantSyncSlot.running = true
	legacyGrantSyncSlot.Unlock()
	common.SysLog("resuming legacy pricing grant rebuild after restart")
	go runLegacyGrantSyncLoop()
}

// PricingGroupCutoverBlockedError 表示切读被旧配置授权重建的状态挡住。
type PricingGroupCutoverBlockedError struct {
	Pending   bool
	LastError string
}

func (e *PricingGroupCutoverBlockedError) Error() string {
	if e.Pending {
		return "legacy grant rebuild is still pending"
	}
	return "last legacy grant rebuild failed: " + e.LastError
}

// SetPricingGroupV2Read 在同一把迁移锁里完成「检查重建状态 + 写开关」。
//
// 分两步做会留窗口：检查通过之后、写开关之前若有旧配置保存进来，它会排进后台
// 重建；紧接着开关被打开、旧配置冻结，那一批重建失败，留下「部分用户新、
// 部分用户旧」的混合授权，而切读本身已经成功、没人会再拦。
//
// 锁序与 scheduleLegacyUserGrantSync 一致（pricingMigrationMu → slot），不会自锁。
func SetPricingGroupV2Read(enabled bool, operator model.PricingGroupAuditOperator) error {
	pricingMigrationMu.Lock()
	defer pricingMigrationMu.Unlock()
	if enabled {
		state, err := CurrentLegacyGrantSyncState()
		if err != nil {
			return fmt.Errorf("%w: %v", ErrPricingGroupsUnavailable, err)
		}
		if state.Pending || state.LastError != "" {
			return &PricingGroupCutoverBlockedError{Pending: state.Pending, LastError: state.LastError}
		}
	}
	value := "false"
	if enabled {
		value = "true"
	}
	return model.UpdateOption(pricing_group_setting.PricingGroupV2ReadOption, value)
}

// scheduleLegacyUserGrantSync 在后台重建未手工保存过授权（version=0）的用户授权。
//
// 旧配置保存原来在 HTTP 请求里同步重建全部用户（每批 200 个用户、逐个事务），
// 用户量大时单次保存要跑几分钟，前端/网关先超时，管理员重复点击还会再触发一轮。
// 这里改为提交即返回、后台按最新快照重建；重建本身仍逐批短事务。
//
// 与「提交即返回」配套的三件事必须同时存在，否则会静默留下不一致状态：
//   - 排队/执行状态落库（重启续跑）；
//   - 失败写进状态并可被 `LegacyGrantSyncBlocker` 读到（切读前挡住）；
//   - 接口把 pending 回给前端，管理员知道要等。
func scheduleLegacyUserGrantSync(previous, next legacyPricingConfig, operator model.PricingGroupAuditOperator) {
	if !legacyGrantsInputChanged(previous, next) {
		// 上次重建失败时，同样的配置重存也必须能重新入队：否则失败后唯一的入口
		// 就只剩重启进程。状态读不到不做这个判断——读失败不能变成「总是重建」。
		status, err := readLegacyGrantSyncStatusE()
		if err != nil || status.OK || status.Error == "" {
			return
		}
	}
	// 先落 pending 再拿槽位：进程在两步之间崩溃时，重启仍能续跑。
	writeLegacyGrantSyncStatus(legacyGrantSyncStatus{
		Pending: true, StartedAt: common.GetTimestamp(), OperatorID: operator.Id,
	})
	legacyGrantSyncSlot.Lock()
	legacyGrantSyncSlot.pending = &legacyGrantSyncRequest{next: next, operator: operator}
	if legacyGrantSyncSlot.running {
		legacyGrantSyncSlot.Unlock()
		return
	}
	legacyGrantSyncSlot.running = true
	legacyGrantSyncSlot.Unlock()

	go runLegacyGrantSyncLoop()
}

// runLegacyGrantSyncLoop 消费最新快照直到队列为空，结束时把持久化状态改成「已完成」。
//
// 「已完成」只在队列为空时写：一轮跑完时如果管理员又保存过一次（新任务已排队，
// 状态已被写成 Pending=true），直接写「已完成」会覆盖掉 Pending，切读检查就会在
// 新任务还没跑时放行。判断队列与写状态在同一把 slot 锁里完成，与入队互斥。
func runLegacyGrantSyncLoop() {
	// 后台执行不再受 gin 的 Recovery 保护：重建里任何 panic 都会直接把进程带走。
	// 这里兜住、复位 running 并留下可诊断的状态，下一次保存可以重新排队。
	defer func() {
		if recovered := recover(); recovered != nil {
			common.SysError(fmt.Sprintf("legacy pricing grant sync panicked: %v", recovered))
			legacyGrantSyncSlot.Lock()
			legacyGrantSyncSlot.running = false
			legacyGrantSyncSlot.pending = nil
			legacyGrantSyncSlot.Unlock()
			persistLegacyGrantSyncStatus(legacyGrantSyncStatus{
				FinishedAt: common.GetTimestamp(),
				Error:      fmt.Sprintf("panic: %v", recovered),
			})
		}
	}()
	for {
		legacyGrantSyncSlot.Lock()
		request := legacyGrantSyncSlot.pending
		legacyGrantSyncSlot.pending = nil
		if request == nil {
			legacyGrantSyncSlot.running = false
			legacyGrantSyncSlot.Unlock()
			return
		}
		legacyGrantSyncSlot.Unlock()

		// ⛔ 不要在整轮外面再拿 pricingMigrationMu：syncLegacyUserGrantsInBatches
		// 按批持锁，外层再持锁会自己把自己锁死（Mutex 不可重入）。
		var changes []model.PricingGroupGrantChange
		var err error
		backoff := legacyGrantSyncRetryBase
		for attempt := 1; ; attempt++ {
			changes, err = syncLegacyUserGrantsInBatches(request.next)
			if err == nil || attempt >= legacyGrantSyncMaxAttempts {
				break
			}
			// 带退避重试：失败往往只是一次锁冲突或连接抖动。不在这里重试的话，
			// 失败后队列已空、同配置重存又不会入队，管理员除了重启没有别的入口。
			common.SysError(fmt.Sprintf("legacy grant sync attempt %d/%d failed, retrying in %s: %v",
				attempt, legacyGrantSyncMaxAttempts, backoff, err))
			time.Sleep(backoff)
			backoff *= 2
		}
		model.InvalidatePricingGroupCaches()
		// 审计写必须和前台保存/扣费的写事务串起来：SQLite 是单写者模型，
		// 之前的裸写在高并发下会撞 database is locked。这里单独拿一段
		// pricingMigrationMu 临界区（不拿 slot，所以不影响后面的 mu → slot 锁序）。
		pricingMigrationMu.Lock()
		model.RecordPricingGroupGrantAudits("user.pricing_groups_legacy_sync", request.operator, changes)
		pricingMigrationMu.Unlock()
		if err != nil {
			common.SysError("sync legacy pricing user grants failed: " + err.Error())
		}

		// 锁序固定为 pricingMigrationMu → slot：scheduleLegacyUserGrantSync 由持有
		// pricingMigrationMu 的保存路径调用、再拿 slot，这里必须同序，否则会互相等死。
		// 两把锁都拿到后，入队（写 Pending=true + 放 pending）与这里的「查队列 + 写
		// 最终状态」互斥，不会出现新入队的 Pending=true 被覆盖。
		pricingMigrationMu.Lock()
		legacyGrantSyncSlot.Lock()
		if legacyGrantSyncSlot.pending != nil {
			// 跑的过程中又有新保存排队：这一轮的结果已被新配置取代，
			// 不写「已完成」/「失败」，保持 Pending，继续下一轮。
			legacyGrantSyncSlot.Unlock()
			pricingMigrationMu.Unlock()
			continue
		}
		final := legacyGrantSyncStatus{
			FinishedAt: common.GetTimestamp(), OK: true,
			Users: len(changes), OperatorID: request.operator.Id,
		}
		if err != nil {
			// 重试用尽仍然失败：这里必须清掉 Pending。持久化 Pending 表达的是
			// 「还有任务在跑」，而此刻内存队列已经空了，留着它只会让页面一直显示
			// 「重建中」、切读一直被挡，却没有任何东西在执行。
			// 重新可用的入口由 scheduleLegacyUserGrantSync 提供：同配置重存时会因为
			// 状态为「失败」而强制重新入队。
			final.OK = false
			final.Error = err.Error()
		}
		// 已持有 pricingMigrationMu：直接写，不能再调 persist（Mutex 不可重入）。
		writeLegacyGrantSyncStatus(final)
		legacyGrantSyncSlot.running = false
		legacyGrantSyncSlot.Unlock()
		pricingMigrationMu.Unlock()
		return
	}
}

// UpdateLegacyPricingOptionsBulk 原子保存多项旧分组配置：与单项保存共用冻结检查、
// 分组同步与用户授权重建，避免批量入口绕过 v4 切读后的只读约束。
func UpdateLegacyPricingOptionsBulk(values map[string]string, operator model.PricingGroupAuditOperator) error {
	if len(values) == 0 {
		return nil
	}
	pricingMigrationMu.Lock()
	defer pricingMigrationMu.Unlock()
	var next legacyPricingConfig
	var previous legacyPricingConfig
	err := model.UpdateOptionsBulkWith(values, func(tx *gorm.DB) error {
		if err := lockLegacyPricingWrites(tx); err != nil {
			return err
		}
		old, err := persistedLegacyPricing(tx)
		if err != nil {
			return err
		}
		previous = old
		next = old
		for key, value := range values {
			if !slices.Contains(legacyPricingOptionKeys, any(key)) {
				continue
			}
			if _, err := next.setOption(key, value); err != nil {
				return err
			}
		}
		return syncLegacyPricingGroups(tx, old, next)
	})
	if err != nil {
		return err
	}
	model.InvalidatePricingGroupCaches()
	keys := make([]string, 0, len(values))
	for key, value := range values {
		keys = append(keys, key)
		if err := applyLegacyPricingRuntime(key, value); err != nil {
			return err
		}
	}
	if !legacyOptionAffectsGrants(keys) {
		return nil
	}
	scheduleLegacyUserGrantSync(previous, next, operator)
	return nil
}

// ErrLegacyPricingFrozen 表示旧分组配置已因切读进入只读。
var ErrLegacyPricingFrozen = errors.New("legacy pricing options are frozen after pricing group cutover")

// applyLegacyPricingRuntime 写回不走 updateOptionMap 派发的运行时配置。
// 可见分组曾由批量接口单独派发，单键保存与新的批量服务都要补上。
func applyLegacyPricingRuntime(key, value string) error {
	if key != "group_ratio_setting.user_group_visible_groups" {
		return nil
	}
	return ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(value)
}

// lockLegacyPricingWrites 确认旧配置尚未因切读冻结。
// 切到定价分组读取后旧配置进入只读：继续编辑只会产生新旧两套不一致的数据。
func lockLegacyPricingWrites(tx *gorm.DB) error {
	if pricing_group_setting.IsPricingGroupV2ReadEnabled() {
		return ErrLegacyPricingFrozen
	}
	return nil
}

// syncLegacyPricingGroups 把旧配置里的分组基础倍率同步到 pricing_groups。
func syncLegacyPricingGroups(tx *gorm.DB, old, next legacyPricingConfig) error {
	for name, ratio := range next.Ratios {
		if name == "" {
			continue
		}
		group := model.PricingGroup{Name: name, DefaultRatio: ratio, Status: model.PricingGroupStatusEnabled, UserSelectable: true}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&group).Error; err != nil {
			return err
		}
		if previous, exists := old.Ratios[name]; exists && previous != ratio {
			if err := model.SyncLegacyPricingGroupRatio(tx, name, previous, ratio); err != nil {
				return err
			}
		}
	}
	// 旧配置里被删除的分组：只有它的基础倍率仍是旧值（管理员没在定价分组面板
	// 单独改过）时才停用，避免切读后被静默复活成可路由分组。
	for name, previous := range old.Ratios {
		if _, stillThere := next.Ratios[name]; stillThere {
			continue
		}
		if err := tx.Model(&model.PricingGroup{}).
			Where("name = ? AND default_ratio = ? AND status = ?", name, previous, model.PricingGroupStatusEnabled).
			Updates(map[string]any{
				"status":          model.PricingGroupStatusDisabled,
				"user_selectable": false,
				"updated_at":      time.Now().Unix(),
			}).Error; err != nil {
			return err
		}
	}
	return nil
}

// syncLegacyUserGrantsInBatches 按新旧配置重建未手工保存过授权（version=0）的用户的授权行，
// 每批一个短事务；返回每个用户的授权变更供审计（失败时返回已提交批次的变更）。
func syncLegacyUserGrantsInBatches(next legacyPricingConfig) ([]model.PricingGroupGrantChange, error) {
	var userIds []int
	if err := model.DB.Model(&model.User{}).Where("pricing_group_version = ?", 0).
		Order("id ASC").Pluck("id", &userIds).Error; err != nil {
		return nil, err
	}
	changes := make([]model.PricingGroupGrantChange, 0)
	for batch := range slices.Chunk(userIds, legacyUserSyncBatchSize) {
		batchChanges, err := syncLegacyUserGrantBatch(batch, next)
		if err != nil {
			return changes, err
		}
		changes = append(changes, batchChanges...)
	}
	return changes, nil
}

// syncLegacyUserGrantBatch 在迁移锁保护下重建一批用户的授权。
//
// 迁移锁只按住这一批：整轮持锁会让管理员在重建期间再保存分组配置时一直阻塞到
// 全部用户重建完成，等于把「同步慢保存」换成「异步慢等待」。批与批之间不持锁，
// 并发保存可能插进来，残留状态由下一次保存按新配置重建全部用户自然补齐
// （与改造前的批次语义一致）。用 defer 释放，保证事务回调 panic 时不会永久占锁。
func syncLegacyUserGrantBatch(batch []int, next legacyPricingConfig) ([]model.PricingGroupGrantChange, error) {
	pricingMigrationMu.Lock()
	defer pricingMigrationMu.Unlock()

	batchChanges := make([]model.PricingGroupGrantChange, 0)
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		// 每批重新确认未被切读冻结：批次之间不持锁，切读可能已经发生。
		if err := lockLegacyPricingWrites(tx); err != nil {
			return err
		}
		eligible, err := model.LockUneditedPricingUsers(tx, batch)
		if err != nil {
			return err
		}
		ids := make([]int, 0, len(eligible))
		for _, id := range batch {
			if eligible[id] {
				ids = append(ids, id)
			}
		}
		if len(ids) == 0 {
			return nil
		}
		var users []model.UserGroupPair
		if err := tx.Model(&model.User{}).Select([]string{"id", "group"}).
			Where("id IN ?", ids).Order("id ASC").Scan(&users).Error; err != nil {
			return err
		}
		before, err := model.LoadUserPricingGroupsByUsersTx(tx, ids)
		if err != nil {
			return err
		}
		for _, user := range users {
			if err := syncLegacyUserPricing(tx, user, next); err != nil {
				return fmt.Errorf("sync legacy pricing for user %d: %w", user.Id, err)
			}
		}
		after, err := model.LoadUserPricingGroupsByUsersTx(tx, ids)
		if err != nil {
			return err
		}
		for _, user := range users {
			if model.PricingGroupGrantsChanged(before[user.Id], after[user.Id]) {
				batchChanges = append(batchChanges, model.PricingGroupGrantChange{UserID: user.Id, Before: before[user.Id], After: after[user.Id]})
			}
		}
		return nil
	})
	return batchChanges, err
}

func syncLegacyUserPricing(tx *gorm.DB, user model.UserGroupPair, next legacyPricingConfig) error {
	grants := next.grants(user.Group)
	rows := make(map[string]model.UserPricingGroup)
	for group := range grants {
		rows[group] = model.UserPricingGroup{UserId: user.Id, GroupName: group, Visible: true, LegacyManaged: true}
	}
	for group, ratio := range next.Overrides[user.Group] {
		if _, exists := next.Ratios[group]; !exists {
			continue
		}
		row := rows[group]
		row.UserId, row.GroupName, row.LegacyManaged = user.Id, group, true
		row.RatioOverride = &ratio
		rows[group] = row
	}
	stale := tx.Where("user_id = ? AND legacy_managed = ?", user.Id, true)
	if len(rows) != 0 {
		names := make([]string, 0, len(rows))
		for name, row := range rows {
			names = append(names, name)
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&row).Error; err != nil {
				return err
			}
			if err := tx.Model(&model.UserPricingGroup{}).
				Where("user_id = ? AND group_name = ? AND legacy_managed = ?", user.Id, name, true).
				Updates(map[string]any{"visible": row.Visible, "ratio_override": row.RatioOverride}).Error; err != nil {
				return err
			}
		}
		stale = stale.Where("group_name NOT IN ?", names)
	}
	if err := stale.Delete(&model.UserPricingGroup{}).Error; err != nil {
		return err
	}
	// 旧配置同步生成的授权同样遵循单默认规则，与保存 / 模板 / 启动回填口径一致；
	// 无法推导默认时保持原样，留给管理员指定。
	_, err := model.NormalizeUserPricingGroupDefaultsTx(tx, user.Id, user.Group)
	return err
}

func init() {
	model.SetLegacyPricingGrantMaterializer(materializeLegacyUserPricing)
}

// materializeLegacyUserPricing 按旧配置基线为单个用户重建迁移生成的授权行。
// 供用户换组后补授权使用，与 MigrateUserPricingGroupsFromLegacy / 旧配置同步口径一致。
func materializeLegacyUserPricing(tx *gorm.DB, userID int, userGroup string) error {
	baseline, err := legacyPricingBaseline(tx)
	if err != nil {
		return err
	}
	return syncLegacyUserPricing(tx, model.UserGroupPair{Id: userID, Group: userGroup}, baseline)
}
