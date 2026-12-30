package model

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	pricingGroupNameMaxLength           = 64
	pricingGroupChannelGroupMaxLength   = 64
	modelRequestRateLimitGroupOptionKey = "ModelRequestRateLimitGroup"
)

var (
	ErrPricingGroupNameEmpty   = errors.New("pricing group name must not be empty")
	ErrPricingGroupNameInvalid = errors.New("pricing group name must be at most 64 characters, contain no commas, and must not be auto")
	ErrChannelGroupConflict    = errors.New("channel group was changed by another administrator; refresh and retry")
	ErrTokenGroupConflict      = errors.New("token group was changed by another administrator; refresh and retry")
)

// PricingGroupNotFoundError 表示写入时引用的定价分组已不存在（通常是被并发改名）。
type PricingGroupNotFoundError struct {
	GroupName string
}

func (e *PricingGroupNotFoundError) Error() string {
	return fmt.Sprintf("pricing group %q does not exist or has been renamed", e.GroupName)
}

// PricingGroupRenameChannelTooLongError 避免渠道分组列表超长时被 MySQL 截断或直接写入失败。
type PricingGroupRenameChannelTooLongError struct {
	ChannelID   int
	ChannelName string
	Group       string
	MaxLength   int
}

func (e *PricingGroupRenameChannelTooLongError) Error() string {
	return fmt.Sprintf("renaming the pricing group would make channel %d (%q) group list longer than %d characters", e.ChannelID, e.ChannelName, e.MaxLength)
}

// PricingGroupRenameReport 描述一次改名实际迁移的范围，供控制器审计。
type PricingGroupRenameReport struct {
	Renamed                 bool
	OldName                 string
	NewName                 string
	ChannelCount            int
	TokenCount              int
	UserGrantCount          int
	GroupRateLimitUserCount int
	TemplateChanged         bool
	RateLimitOptionChanged  bool
}

func validatePricingGroupName(name string) error {
	if name == "" {
		return ErrPricingGroupNameEmpty
	}
	if name == "auto" || strings.Contains(name, ",") || utf8.RuneCountInString(name) > pricingGroupNameMaxLength {
		return ErrPricingGroupNameInvalid
	}
	return nil
}

// compactGroupNames 去空、去首尾空格并保持首次出现的顺序。
func compactGroupNames(names []string) []string {
	out := make([]string, 0, len(names))
	seen := make(map[string]struct{}, len(names))
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		if _, ok := seen[name]; ok {
			continue
		}
		seen[name] = struct{}{}
		out = append(out, name)
	}
	return out
}

func splitGroupNames(raw string) []string {
	return compactGroupNames(strings.Split(raw, ","))
}

func pricingGroupLikePattern(name string) string {
	return "%" + strings.NewReplacer("!", "!!", "%", "!%", "_", "!_").Replace(name) + "%"
}

func sameGroupNameSet(a, b []string) bool {
	left := compactGroupNames(a)
	right := compactGroupNames(b)
	if len(left) != len(right) {
		return false
	}
	seen := make(map[string]struct{}, len(left))
	for _, name := range left {
		seen[name] = struct{}{}
	}
	for _, name := range right {
		if _, ok := seen[name]; !ok {
			return false
		}
	}
	return true
}

func pricingGroupWriteNames(names []string) []string {
	ordered := compactGroupNames(names)
	filtered := ordered[:0]
	for _, name := range ordered {
		if name == "auto" {
			continue
		}
		filtered = append(filtered, name)
	}
	return filtered
}

// lockPricingGroupsForWrite 按名称升序锁定会被写入的定价分组。
// requireAll=true 时，任何一个名称缺失都拒绝写入，从而在改名事务持有旧分组锁时
// 不会把旧名称重新写回渠道/令牌。
func lockPricingGroupsForWrite(tx *gorm.DB, names []string, requireAll bool) (map[string]PricingGroup, error) {
	names = pricingGroupWriteNames(names)
	locked, err := lockPricingGroupsForUpdate(tx, names)
	if err != nil {
		return nil, err
	}
	if requireAll {
		for _, name := range names {
			if _, ok := locked[name]; !ok {
				return nil, &PricingGroupNotFoundError{GroupName: name}
			}
		}
	}
	return locked, nil
}

func lockPricingGroupsForV4Write(tx *gorm.DB, names []string, requireAll bool) (map[string]PricingGroup, error) {
	if !pricing_group_setting.IsPricingGroupV2ReadEnabled() {
		return nil, nil
	}
	return lockPricingGroupsForWrite(tx, names, requireAll)
}

type channelPricingGroupRename struct {
	Id       int
	Name     string
	OldGroup string
	NewGroup string
}

// lockChannelsForPricingGroupRename 锁定所有渠道分组或被 stale 渠道/ability 引用旧名影响的渠道。
// 渠道行按 id 升序获取，锁序与改名事务一致。
func lockChannelsForPricingGroupRename(tx *gorm.DB, oldName, newName string) ([]channelPricingGroupRename, error) {
	matched, err := findPricingGroupChannels(tx.Select("id", "name", commonGroupCol), oldName)
	if err != nil {
		return nil, err
	}
	ids := make([]int, 0, len(matched))
	for _, channel := range matched {
		ids = append(ids, channel.Id)
	}

	// 部分历史绑定行只存在于 abilities，不同步锁渠道会在其保存时与本次迁移互相覆盖。
	if tx.Migrator().HasTable(&Ability{}) {
		var abilityChannelIDs []int
		if err := tx.Model(&Ability{}).
			Where(commonGroupCol+" = ?", oldName).
			Distinct("channel_id").
			Pluck("channel_id", &abilityChannelIDs).Error; err != nil {
			return nil, err
		}
		ids = append(ids, abilityChannelIDs...)
	}
	ids = compactInts(ids)

	locked := make([]Channel, 0, len(ids))
	for batch := range slices.Chunk(ids, 500) {
		var channels []Channel
		if err := lockForUpdate(tx).
			Select("id", "name", commonGroupCol).
			Where("id IN ?", batch).
			Order("id ASC").
			Find(&channels).Error; err != nil {
			return nil, err
		}
		locked = append(locked, channels...)
	}
	sort.Slice(locked, func(i, j int) bool { return locked[i].Id < locked[j].Id })

	plans := make([]channelPricingGroupRename, 0, len(locked))
	for _, channel := range locked {
		groups := channel.GetGroups()
		if !slices.Contains(groups, oldName) {
			continue
		}
		renamed, _ := renameInOrderedList(groups, oldName, newName)
		newGroup := strings.Join(renamed, ",")
		if utf8.RuneCountInString(newGroup) > pricingGroupChannelGroupMaxLength {
			return nil, &PricingGroupRenameChannelTooLongError{
				ChannelID:   channel.Id,
				ChannelName: channel.Name,
				Group:       newGroup,
				MaxLength:   pricingGroupChannelGroupMaxLength,
			}
		}
		plans = append(plans, channelPricingGroupRename{
			Id:       channel.Id,
			Name:     channel.Name,
			OldGroup: channel.Group,
			NewGroup: newGroup,
		})
	}
	return plans, nil
}

func compactInts(ids []int) []int {
	ordered := slices.Clone(ids)
	sort.Ints(ordered)
	return slices.Compact(ordered)
}

func lockChannelIDsForUpdate(tx *gorm.DB, ids []int) error {
	for batch := range slices.Chunk(compactInts(ids), 500) {
		var channels []Channel
		if err := lockForUpdate(tx).Select("id").Where("id IN ?", batch).
			Order("id ASC").Find(&channels).Error; err != nil {
			return err
		}
	}
	return nil
}

func applyChannelPricingGroupRenames(tx *gorm.DB, plans []channelPricingGroupRename) error {
	for _, plan := range plans {
		result := tx.Model(&Channel{}).Where("id = ?", plan.Id).UpdateColumn("group", plan.NewGroup)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected != 1 {
			return fmt.Errorf("update channel %d group: expected 1 row, got %d", plan.Id, result.RowsAffected)
		}
	}
	return nil
}

// renamePricingGroupAbilities 只迁移分组字段，保留原行的 Enabled/Priority/Weight/Tag/Source。
// 若同一 channel+model 已经存在新名称行，则删除旧名称重复行，保留新名称行。
func renamePricingGroupAbilities(tx *gorm.DB, oldName, newName string) error {
	if !tx.Migrator().HasTable(&Ability{}) {
		return nil
	}
	var oldAbilities []Ability
	if err := tx.Where(commonGroupCol+" = ?", oldName).Find(&oldAbilities).Error; err != nil {
		return err
	}
	if len(oldAbilities) == 0 {
		return nil
	}
	var existing []Ability
	if err := tx.Select("channel_id", "model").
		Where(commonGroupCol+" = ?", newName).
		Find(&existing).Error; err != nil {
		return err
	}
	type abilityKey struct {
		ChannelID int
		Model     string
	}
	targets := make(map[abilityKey]struct{}, len(existing))
	for _, ability := range existing {
		targets[abilityKey{ChannelID: ability.ChannelId, Model: ability.Model}] = struct{}{}
	}
	renamed := make([]Ability, 0, len(oldAbilities))
	for _, ability := range oldAbilities {
		if _, exists := targets[abilityKey{ChannelID: ability.ChannelId, Model: ability.Model}]; exists {
			continue
		}
		ability.Group = newName
		renamed = append(renamed, ability)
	}
	if err := tx.Where(commonGroupCol+" = ?", oldName).Delete(&Ability{}).Error; err != nil {
		return err
	}
	if len(renamed) == 0 {
		return nil
	}
	return tx.Clauses(clause.OnConflict{DoNothing: true}).CreateInBatches(renamed, 200).Error
}

func lockTokensForPricingGroupRename(tx *gorm.DB, oldName string) ([]Token, error) {
	pattern := pricingGroupLikePattern(oldName)
	var tokens []Token
	err := lockForUpdate(tx).
		Select([]string{
			"id", "user_id", "key", commonGroupCol,
			"legacy_group_candidates", "legacy_group_placeholder", "fixed_pricing_groups",
		}).
		Where(commonGroupCol+" LIKE ? ESCAPE '!' OR legacy_group_candidates LIKE ? ESCAPE '!'", pattern, pattern).
		Order("id ASC").
		Find(&tokens).Error
	return tokens, err
}

func loadUsersForPricingGroupRename(tx *gorm.DB, userIds []int) (map[int]User, error) {
	ids := compactInts(userIds)
	result := make(map[int]User, len(ids))
	for batch := range slices.Chunk(ids, 500) {
		var users []User
		if err := tx.Select("id", commonGroupCol, "role", "group_rate_limits").
			Where("id IN ?", batch).Find(&users).Error; err != nil {
			return nil, err
		}
		for _, user := range users {
			result[user.Id] = user
		}
	}
	return result, nil
}

func findUsersWithGroupRateLimitReference(tx *gorm.DB, oldName string) ([]int, error) {
	var ids []int
	err := tx.Model(&User{}).
		Where("group_rate_limits LIKE ? ESCAPE '!'", pricingGroupLikePattern(oldName)).
		Pluck("id", &ids).Error
	return ids, err
}

type userGroupRateLimitRename struct {
	UserId int
	Value  string
}

// planUserGroupRateLimitRenames 迁移用户级分组并发配置（users.group_rate_limits）。
// 该字段按定价分组名做 key，不改会让原来的分组并发限制/回退策略在改名后静默失效。
func planUserGroupRateLimitRenames(users map[int]User, oldName, newName string) []userGroupRateLimitRename {
	plans := make([]userGroupRateLimitRename, 0)
	for userId, user := range users {
		if strings.TrimSpace(user.GroupRateLimits) == "" {
			continue
		}
		limits := make(map[string]json.RawMessage)
		if err := common.UnmarshalJsonStr(user.GroupRateLimits, &limits); err != nil {
			// 运行时本来就把坏 JSON 当成未配置，不能让它阻塞整个改名。
			continue
		}
		oldValue, exists := limits[oldName]
		if !exists {
			continue
		}
		renamed := make(map[string]json.RawMessage, len(limits))
		for name, value := range limits {
			if name == oldName {
				continue
			}
			renamed[name] = value
		}
		if _, exists := limits[newName]; !exists {
			renamed[newName] = oldValue
		}
		value, err := common.Marshal(renamed)
		if err != nil {
			common.SysError(fmt.Sprintf("marshal user %d group rate limits during pricing group rename: %v", userId, err))
			continue
		}
		plans = append(plans, userGroupRateLimitRename{UserId: userId, Value: string(value)})
	}
	sort.Slice(plans, func(i, j int) bool { return plans[i].UserId < plans[j].UserId })
	return plans
}

func applyUserGroupRateLimitRenames(tx *gorm.DB, plans []userGroupRateLimitRename) error {
	for _, plan := range plans {
		if err := tx.Model(&User{}).Where("id = ?", plan.UserId).
			UpdateColumn("group_rate_limits", plan.Value).Error; err != nil {
			return err
		}
	}
	return nil
}

type tokenPricingGroupRename struct {
	Id                int
	Key               string
	GroupChanged      bool
	Group             string
	CandidatesChanged bool
	Candidates        *string
}

// planTokenPricingGroupRenames 区分显式定价分组引用与旧占位令牌的用户分组占位。
// 占位令牌的 group 本身仍保留用户分组名，只迁移展开后的候选快照。
func planTokenPricingGroupRenames(tokens []Token, users map[int]User, oldName, newName string) []tokenPricingGroupRename {
	plans := make([]tokenPricingGroupRename, 0)
	for i := range tokens {
		token := &tokens[i]
		placeholder := ""
		if !token.FixedPricingGroups {
			if token.LegacyGroupPlaceholder != nil {
				placeholder = *token.LegacyGroupPlaceholder
			} else if user, ok := users[token.UserId]; ok && user.Role < common.RoleRootUser {
				// 无快照的旧令牌以当前用户分组作为占位名；这是旧解析路径的口径。
				placeholder = user.Group
			}
		}

		plan := tokenPricingGroupRename{Id: token.Id, Key: token.Key}
		if groups := token.GetGroups(); slices.Contains(groups, oldName) && placeholder != oldName {
			renamed, _ := renameInOrderedList(groups, oldName, newName)
			plan.Group = strings.Join(renamed, ",")
			plan.GroupChanged = plan.Group != token.Group
		}
		if token.LegacyGroupCandidates != nil {
			snapshot := Token{Group: *token.LegacyGroupCandidates}
			if renamed, ok := renameInOrderedList(snapshot.GetGroups(), oldName, newName); ok {
				value := strings.Join(renamed, ",")
				if value != *token.LegacyGroupCandidates {
					plan.Candidates = &value
					plan.CandidatesChanged = true
				}
			}
		}
		if plan.GroupChanged || plan.CandidatesChanged {
			plans = append(plans, plan)
		}
	}
	return plans
}

func applyTokenPricingGroupRenames(tx *gorm.DB, plans []tokenPricingGroupRename) error {
	for _, plan := range plans {
		updates := make(map[string]any, 2)
		if plan.GroupChanged {
			updates["group"] = plan.Group
		}
		if plan.CandidatesChanged && plan.Candidates != nil {
			updates["legacy_group_candidates"] = *plan.Candidates
		}
		if len(updates) == 0 {
			continue
		}
		if err := tx.Model(&Token{}).Where("id = ?", plan.Id).Updates(updates).Error; err != nil {
			return err
		}
	}
	return nil
}

// migrateUserPricingGroupGrantsForRename 在已锁定用户行的事务内迁移授权行。
// 调用方必须先按 pricing_groups → channels → tokens → users 的全局锁序拿到用户锁。
func migrateUserPricingGroupGrantsForRename(tx *gorm.DB, oldName, newName string, oldUserIds []int) error {
	if len(oldUserIds) == 0 {
		return nil
	}
	var conflicting []UserPricingGroup
	if err := lockForUpdate(tx).Where("group_name = ? AND user_id IN ?", newName, oldUserIds).
		Order("user_id ASC").Find(&conflicting).Error; err != nil {
		return err
	}
	if len(conflicting) > 0 {
		conflictUserIds := make([]int, 0, len(conflicting))
		for _, row := range conflicting {
			conflictUserIds = append(conflictUserIds, row.UserId)
		}
		if err := tx.Where("group_name = ? AND user_id IN ?", newName, conflictUserIds).
			Delete(&UserPricingGroup{}).Error; err != nil {
			return err
		}
	}
	if err := tx.Model(&UserPricingGroup{}).Where("group_name = ?", oldName).
		Update("group_name", newName).Error; err != nil {
		return err
	}
	for _, row := range conflicting {
		var kept UserPricingGroup
		if err := tx.Where("user_id = ? AND group_name = ?", row.UserId, newName).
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
			Where("user_id = ? AND group_name = ?", row.UserId, newName).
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
	return bumpUserPricingGroupVersions(tx, oldUserIds)
}

// renamePricingGroupRateLimitOption 迁移按分组名做 key 的模型请求限流配置。
// 新旧名同时存在时保留新名已有配置，删除旧名，避免把另一份限流策略覆盖掉。
func renamePricingGroupRateLimitOption(tx *gorm.DB, oldName, newName string) (string, bool, error) {
	limits := make(map[string][2]int)
	baseline := setting.ModelRequestRateLimitGroup2JSONString()
	if raw, persisted, err := lockLegacyOptionValue(tx, modelRequestRateLimitGroupOptionKey); err != nil {
		return "", false, err
	} else if persisted {
		baseline = raw
	}
	if strings.TrimSpace(baseline) != "" {
		if err := common.UnmarshalJsonStr(baseline, &limits); err != nil {
			return "", false, fmt.Errorf("读取 %s: %w", modelRequestRateLimitGroupOptionKey, err)
		}
	}
	oldLimits, exists := limits[oldName]
	if !exists {
		return "", false, nil
	}
	renamed := make(map[string][2]int, len(limits))
	for name, value := range limits {
		if name == oldName {
			continue
		}
		renamed[name] = value
	}
	if _, exists := limits[newName]; !exists {
		renamed[newName] = oldLimits
	}
	value, err := common.Marshal(renamed)
	if err != nil {
		return "", false, err
	}
	if err := upsertOptionForPricingGroupRename(tx, modelRequestRateLimitGroupOptionKey, string(value)); err != nil {
		return "", false, err
	}
	return string(value), true, nil
}

func upsertOptionForPricingGroupRename(tx *gorm.DB, key, value string) error {
	return tx.Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "key"}},
		DoUpdates: clause.AssignmentColumns([]string{"value"}),
	}).Create(&Option{Key: key, Value: value}).Error
}
