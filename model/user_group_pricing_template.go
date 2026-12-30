package model

import (
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const pricingGroupTemplatesOptionKey = "pricing_group_templates"

var (
	ErrPricingGroupTemplateInvalidUserGroup = errors.New("pricing group template user group is required")
	ErrPricingGroupTemplateGroupNotFound    = errors.New("pricing group template pricing group not found")
	ErrPricingGroupTemplateGroupUnavailable = errors.New("pricing group template pricing group is unavailable")
	// ErrTopupOrphanStillInUse 清理充值倍率前复查发现该用户分组又被使用（有用户或模板）。
	ErrTopupOrphanStillInUse = errors.New("top-up ratio key is still used by a user group")
)

type PricingGroupTemplateError struct {
	Reason error
	Group  string
}

func (e *PricingGroupTemplateError) Error() string {
	return fmt.Sprintf("%s: %s", e.Reason, e.Group)
}

func (e *PricingGroupTemplateError) Unwrap() error {
	return e.Reason
}

// legacyPricingGrantMaterializer 按旧配置基线重建某个用户由迁移生成的授权行
// （只动 legacy_managed 行，不碰管理员手工配置）。由 service 在启动时注册：
// 基线解析和同步逻辑在 service 里，model 不能反向引用。
var legacyPricingGrantMaterializer func(tx *gorm.DB, userID int, userGroup string) error

// SetLegacyPricingGrantMaterializer 注册旧配置授权实体化函数（service 启动时调用）。
func SetLegacyPricingGrantMaterializer(fn func(tx *gorm.DB, userID int, userGroup string) error) {
	legacyPricingGrantMaterializer = fn
}

// ApplyPricingGrantsOnGroupChange 在用户分组变化后（同一事务内）补齐定价授权。
//
//   - 首次分配分组：按用户分组模板初始化（只在新定价分组读取开启时生效）。
//   - 已开启新读取、且从未手工保存过授权（version=0）的用户换组：
//     旧配置同步已冻结，若不在这里按旧配置基线补齐，他的所有请求都会被拒。
func ApplyPricingGrantsOnGroupChange(tx *gorm.DB, user *User, previousGroup string) error {
	if user.Group == "" || user.Group == previousGroup {
		return nil
	}
	if previousGroup == "" {
		return InitializeUserPricingGroupsFromTemplate(tx, user)
	}
	if user.Role >= common.RoleRootUser || user.PricingGroupVersion != 0 {
		return nil
	}
	if !pricing_group_setting.IsPricingGroupV2ReadEnabled() {
		return nil
	}
	if legacyPricingGrantMaterializer == nil {
		common.SysLog(fmt.Sprintf("legacy grant materializer is not registered; user %d moved to a new group left for migration", user.Id))
		return nil
	}
	// 缓存失效由调用方在事务提交后统一处理：事务内广播会让其他节点回填提交前的旧数据。
	return legacyPricingGrantMaterializer(tx, user.Id, user.Group)
}

// lockPricingGroupsForUserGroupTemplate 预锁用户分组模板引用的定价分组。
// 必须在锁定用户行之前调用，以满足 pricing_groups → users 的全局锁序，
// 避免与「分组改名（先锁分组、后锁用户）」形成死锁。
func lockPricingGroupsForUserGroupTemplate(tx *gorm.DB, userGroup string) error {
	templates, err := loadUserGroupPricingTemplates(tx)
	if err != nil {
		return err
	}
	configured := templates[userGroup]
	if len(configured) == 0 {
		return nil
	}
	_, err = lockPricingGroupsForUpdate(tx, configured)
	return err
}

// InitializeUserPricingGroupsFromTemplate initializes grants once. The caller
// must have inserted or locked the user in the same transaction.
func InitializeUserPricingGroupsFromTemplate(tx *gorm.DB, user *User) error {
	if strings.TrimSpace(user.Group) == "" || user.Role >= common.RoleRootUser || user.PricingGroupVersion != 0 {
		return nil
	}
	// 还没开启新读取的用户不套模板、也不写 version：他们的授权要由旧配置迁移
	// （MigrateUserPricingGroupsFromLegacy / 旧配置同步）生成，而这两处都会
	// 跳过 version != 0 的用户。提前写 version 会让切读前注册的用户永远迁不过来。
	if !pricing_group_setting.IsPricingGroupV2ReadEnabled() {
		return nil
	}
	// A version also protects an explicitly saved empty authorization set.
	var current User
	if err := lockForUpdate(tx).Select("id", "pricing_group_version").Take(&current, user.Id).Error; err != nil {
		return err
	}
	if current.PricingGroupVersion != 0 {
		return nil
	}
	templates, err := loadUserGroupPricingTemplates(tx)
	if err != nil {
		return err
	}
	configured, hasTemplate := templates[user.Group]
	if !hasTemplate {
		// 该用户分组没有配置模板（区别于显式保存的空列表）：按旧配置基线补授权，
		// 与切读前注册、由迁移生成授权的用户口径一致；version 保持 0，
		// 不把「漏配模板」固化成永久空授权导致新用户全部 403。
		// 实体化函数由 service 注册；未注册时（独立使用 model 包）只告警、不阻断用户创建，
		// version 仍为 0，授权可由迁移 / shadow 同步补齐。
		if legacyPricingGrantMaterializer == nil {
			common.SysLog(fmt.Sprintf("pricing template missing for user group %q and legacy grant materializer is not registered; user %d left for migration", user.Group, user.Id))
			return nil
		}
		return legacyPricingGrantMaterializer(tx, user.Id, user.Group)
	}
	var names []string
	if len(configured) > 0 {
		if err := lockForUpdate(tx).Model(&PricingGroup{}).
			Where("name IN ? AND status = ? AND user_selectable = ?", configured, PricingGroupStatusEnabled, true).
			Order("name").Pluck("name", &names).Error; err != nil {
			return err
		}
	}
	rows := make([]UserPricingGroup, 0, len(names))
	for _, name := range names {
		if slices.Contains(configured, name) {
			rows = append(rows, UserPricingGroup{UserId: user.Id, GroupName: name, Visible: true, PricingMode: pricing_group_setting.PricingModeFixed})
		}
	}
	// 模板只负责可见授权，默认分组留给管理员在授权编辑器里后设。
	if err := normalizePricingGroupDefaults(rows); err != nil {
		return err
	}
	if len(rows) == 0 {
		if len(configured) == 0 {
			// 管理员显式保存了空授权集合：用 version 固化「就是没有授权」。
			return tx.Model(&current).UpdateColumn("pricing_group_version", 1).Error
		}
		// 配置的分组当前全部被停用或取消可选，这不是「显式空集合」。写成 version=1
		// 会让该用户之后再也拿不到授权（模板、迁移、旧配置同步都跳过 version != 0），
		// 只能逐个手工修；因此保持 version=0，交回迁移/旧配置同步补齐。
		if legacyPricingGrantMaterializer == nil {
			common.SysLog(fmt.Sprintf("pricing template for user group %q has no available group; user %d left for migration", user.Group, user.Id))
			return nil
		}
		return legacyPricingGrantMaterializer(tx, user.Id, user.Group)
	}
	var existing UserPricingGroup
	err = lockForUpdate(tx).Select("id").Where("user_id = ?", user.Id).Take(&existing).Error
	if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	if err == nil {
		// 已有授权行（早期迁移或手工插入）：不再重复插入，但必须补 version，
		// 否则后续旧配置同步会把它们整体覆盖。
		common.SysLog(fmt.Sprintf("user %d already has pricing grants before template initialization; reusing them", user.Id))
		return tx.Model(&current).UpdateColumn("pricing_group_version", 1).Error
	}
	if err := tx.CreateInBatches(rows, 200).Error; err != nil {
		return err
	}
	return tx.Model(&current).UpdateColumn("pricing_group_version", 1).Error
}

// ListUserGroupPricingTemplates 返回 user_group → 默认可见分组列表。
func ListUserGroupPricingTemplates() (map[string][]string, error) {
	return loadUserGroupPricingTemplates(DB)
}

func loadUserGroupPricingTemplates(query *gorm.DB) (map[string][]string, error) {
	var option Option
	result := query.Where(&Option{Key: pricingGroupTemplatesOptionKey}).Limit(1).Find(&option)
	if result.Error != nil {
		return nil, result.Error
	}
	templates := make(map[string][]string)
	if result.RowsAffected == 0 {
		return templates, nil
	}
	if err := common.UnmarshalJsonStr(option.Value, &templates); err != nil {
		return nil, fmt.Errorf("读取定价分组模板: %w", err)
	}
	if templates == nil {
		return nil, errors.New("定价分组模板必须是 JSON 对象")
	}
	return templates, nil
}

// renamePricingGroupTemplates 在定价分组改名事务内迁移用户分组模板里的旧名称。
// 模板按用户分组保存有序列表；新旧名同时存在时去重并保留首次出现的位置。
func renamePricingGroupTemplates(tx *gorm.DB, oldName, newName string) (bool, error) {
	var option Option
	result := lockForUpdate(tx).Where(&Option{Key: pricingGroupTemplatesOptionKey}).Limit(1).Find(&option)
	if result.Error != nil {
		return false, result.Error
	}
	if result.RowsAffected == 0 {
		return false, nil
	}
	templates := make(map[string][]string)
	if err := common.UnmarshalJsonStr(option.Value, &templates); err != nil {
		return false, fmt.Errorf("读取定价分组模板: %w", err)
	}
	if templates == nil {
		return false, errors.New("定价分组模板必须是 JSON 对象")
	}
	changed := false
	for userGroup, names := range templates {
		if renamed, ok := renameInOrderedList(names, oldName, newName); ok {
			templates[userGroup] = renamed
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	value, err := common.Marshal(templates)
	if err != nil {
		return false, err
	}
	if err := tx.Model(&Option{}).Where(&Option{Key: pricingGroupTemplatesOptionKey}).
		UpdateColumn("value", string(value)).Error; err != nil {
		return false, err
	}
	return true, nil
}

// SaveUserGroupPricingTemplate 只替换指定用户分组的模板，并返回实际变更用于审计。
func SaveUserGroupPricingTemplate(userGroup string, groupNames []string) (before, after []string, err error) {
	before, after, _, err = SaveUserGroupSettings(userGroup, &groupNames, nil)
	return before, after, err
}

// TopupRatioChange 描述一次充值倍率写入（用户分组设置合并保存）。
//   - Remove=true：删除该用户分组的充值倍率键，回到默认 1；
//   - 否则写入 Value。
type TopupRatioChange struct {
	Value  float64
	Remove bool
}

// TopupRatioAudit 是一次充值倍率变更的前后快照；nil 表示键不存在（按 1 计）。
type TopupRatioAudit struct {
	Before *float64
	After  *float64
}

// SaveUserGroupSettings 在同一事务内保存某个用户分组的默认可见模板与充值倍率。
//
// groupNames 为 nil 时不碰模板（只改充值倍率）：模板有独立的编辑入口，
// 编辑倍率时整份回传会把另一位管理员刚保存的模板覆盖成自己读到的旧快照。
// topup 为 nil 时不碰充值倍率（只改模板）。充值倍率仍存放在 TopupGroupRatio
// option 里、key 是用户分组名，所有充值链路（common.GetTopupGroupRatio）不变。
// 提交成功后才刷新内存，事务失败时内存保持原值。
func SaveUserGroupSettings(userGroup string, groupNames *[]string, topup *TopupRatioChange) (before, after []string, topupAudit *TopupRatioAudit, err error) {
	userGroup = strings.TrimSpace(userGroup)
	if userGroup == "" {
		return nil, nil, nil, ErrPricingGroupTemplateInvalidUserGroup
	}
	if groupNames == nil && topup == nil {
		return nil, nil, nil, nil
	}
	updateTemplate := groupNames != nil
	if updateTemplate {
		after = make([]string, 0, len(*groupNames))
		for _, name := range *groupNames {
			if name = strings.TrimSpace(name); name != "" {
				after = append(after, name)
			}
		}
		sort.Strings(after)
		after = slices.Compact(after)
	}

	var topupJSON string
	err = DB.Transaction(func(tx *gorm.DB) error {
		option := Option{Key: pricingGroupTemplatesOptionKey, Value: "{}"}
		sqlite := common.UsingMainDatabase(common.DatabaseTypeSQLite)
		if !updateTemplate {
			// 只改充值倍率：先写 TopupGroupRatio，再读一次模板作为审计快照。
			// 反过来会先拿共享锁再升级写事务，SQLite 下容易被 busy_timeout 卡住。
			if topup == nil {
				return nil
			}
			topupAudit, topupJSON, err = saveTopupGroupRatioTx(tx, userGroup, *topup)
			if err != nil {
				return err
			}
			templates, err := loadUserGroupPricingTemplates(tx)
			if err != nil {
				return err
			}
			before = templates[userGroup]
			after = before
			return nil
		}
		if sqlite {
			// SQLite 无行锁。先取写锁，再读取分组和当前配置，避免从旧快照升级写事务。
			if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&option).Error; err != nil {
				return err
			}
		}
		{
			// 与分组改名使用相同顺序：先锁定定价分组，再锁定配置行。锁的范围必须包含
			// 旧模板里的分组——只锁新列表时，并发改名会先读到旧模板而放行，随后这里
			// 又写回一个指向已不存在分组的模板。
			existingTemplates, err := loadUserGroupPricingTemplates(tx)
			if err != nil {
				return err
			}
			lockNames := slices.Clone(after)
			for _, name := range existingTemplates[userGroup] {
				if !slices.Contains(lockNames, name) {
					lockNames = append(lockNames, name)
				}
			}
			sort.Strings(lockNames)
			if len(lockNames) > 0 {
				var existingGroups []PricingGroup
				if err := lockForUpdate(tx).Select("name", "status", "user_selectable").Where("name IN ?", lockNames).Order("name").Find(&existingGroups).Error; err != nil {
					return err
				}
				existingByName := make(map[string]PricingGroup, len(existingGroups))
				for _, group := range existingGroups {
					existingByName[group.Name] = group
				}
				previous := existingTemplates[userGroup]
				for _, name := range after {
					// 只校验本次新加入的分组：模板里原有、后来被停用或取消可选的分组
					// 不能挡住同一次保存里的其它修改（例如只改充值倍率）。套用模板时
					// InitializeUserPricingGroupsFromTemplate 本身就会跳过不可用分组。
					if slices.Contains(previous, name) {
						continue
					}
					group, ok := existingByName[name]
					if !ok {
						return &PricingGroupTemplateError{Reason: ErrPricingGroupTemplateGroupNotFound, Group: name}
					}
					if group.Status != PricingGroupStatusEnabled || !group.UserSelectable {
						return &PricingGroupTemplateError{Reason: ErrPricingGroupTemplateGroupUnavailable, Group: name}
					}
				}
			}
			if !sqlite {
				if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&option).Error; err != nil {
					return err
				}
			}
			templates, err := loadUserGroupPricingTemplates(lockForUpdate(tx))
			if err != nil {
				return err
			}
			before = templates[userGroup]
			templates[userGroup] = after
			value, err := common.Marshal(templates)
			if err != nil {
				return err
			}
			if err := tx.Model(&option).UpdateColumn("value", string(value)).Error; err != nil {
				return err
			}
		}
		if topup == nil {
			return nil
		}
		topupAudit, topupJSON, err = saveTopupGroupRatioTx(tx, userGroup, *topup)
		return err
	})
	if err != nil {
		return nil, nil, nil, err
	}
	if topupJSON != "" {
		// 与 UpdateOption 同一条派发路径：同步内存与 OptionMap。
		if err := updateOptionMap(topupGroupRatioOptionKey, topupJSON); err != nil {
			return before, after, topupAudit, err
		}
	}
	return before, after, topupAudit, nil
}

const topupGroupRatioOptionKey = "TopupGroupRatio"

// RemoveTopupGroupRatio 删除一个充值倍率键（残留清单里管理员确认后调用）。
func RemoveTopupGroupRatio(userGroup string) (*TopupRatioAudit, error) {
	var audit *TopupRatioAudit
	var raw string
	err := DB.Transaction(func(tx *gorm.DB) error {
		// 清单是上一次读出来的：管理员点清理之前可能已经有人加入该分组，
		// 或刚给该分组配了模板。删除前在同一事务里复查，避免删掉正在生效的倍率。
		var userCount int64
		if err := tx.Model(&User{}).Where(commonGroupCol+" = ?", userGroup).Count(&userCount).Error; err != nil {
			return err
		}
		if userCount > 0 {
			return ErrTopupOrphanStillInUse
		}
		templates, err := loadUserGroupPricingTemplates(tx)
		if err != nil {
			return err
		}
		if _, configured := templates[userGroup]; configured {
			return ErrTopupOrphanStillInUse
		}
		var saveErr error
		audit, raw, saveErr = saveTopupGroupRatioTx(tx, userGroup, TopupRatioChange{Remove: true})
		return saveErr
	})
	if err != nil {
		return nil, err
	}
	if err := updateOptionMap(topupGroupRatioOptionKey, raw); err != nil {
		return audit, err
	}
	return audit, nil
}

// saveTopupGroupRatioTx 在事务内读出当前 TopupGroupRatio，改写一个 key 后写回。
// 返回写入后的完整 JSON，供提交后刷新内存。
func saveTopupGroupRatioTx(tx *gorm.DB, userGroup string, change TopupRatioChange) (*TopupRatioAudit, string, error) {
	// 当前值：优先 options 表，表里没有时用内存（启动默认值从未落库的情况）。
	current := common.TopupGroupRatio2JSONString()
	option := Option{Key: topupGroupRatioOptionKey, Value: current}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&option).Error; err != nil {
		return nil, "", err
	}
	var stored Option
	if err := lockForUpdate(tx).Where(&Option{Key: topupGroupRatioOptionKey}).First(&stored).Error; err != nil {
		return nil, "", err
	}
	ratios := make(map[string]float64)
	if strings.TrimSpace(stored.Value) != "" {
		if err := common.UnmarshalJsonStr(stored.Value, &ratios); err != nil {
			return nil, "", fmt.Errorf("读取充值倍率配置: %w", err)
		}
	}
	audit := &TopupRatioAudit{}
	if previous, ok := ratios[userGroup]; ok {
		audit.Before = &previous
	}
	if change.Remove {
		delete(ratios, userGroup)
	} else {
		value := change.Value
		ratios[userGroup] = value
		audit.After = &value
	}
	raw, err := common.Marshal(ratios)
	if err != nil {
		return nil, "", err
	}
	if err := tx.Model(&Option{}).Where(&Option{Key: topupGroupRatioOptionKey}).
		UpdateColumn("value", string(raw)).Error; err != nil {
		return nil, "", err
	}
	return audit, string(raw), nil
}

// DeleteUserGroupPricingTemplate removes an unused user group from the template registry.
func DeleteUserGroupPricingTemplate(userGroup string) ([]string, error) {
	userGroup = strings.TrimSpace(userGroup)
	if userGroup == "" {
		return nil, ErrPricingGroupTemplateInvalidUserGroup
	}
	var before []string
	err := DB.Transaction(func(tx *gorm.DB) error {
		var userCount int64
		// 口径与 CountUsersByUserGroup 一致：软删用户不算「仍在使用该分组」，
		// 否则删过一次的用户会永久挡住模板清理，界面上又看不出原因。
		if err := tx.Model(&User{}).Where(commonGroupCol+" = ?", userGroup).Count(&userCount).Error; err != nil {
			return err
		}
		if userCount > 0 {
			return errors.New("用户分组仍有用户，不能删除")
		}
		option := Option{Key: pricingGroupTemplatesOptionKey, Value: "{}"}
		if err := tx.Clauses(clause.OnConflict{DoNothing: true}).Create(&option).Error; err != nil {
			return err
		}
		if err := lockForUpdate(tx).Where(&Option{Key: pricingGroupTemplatesOptionKey}).First(&option).Error; err != nil {
			return err
		}
		templates, err := loadUserGroupPricingTemplates(tx)
		if err != nil {
			return err
		}
		before = templates[userGroup]
		delete(templates, userGroup)
		value, err := common.Marshal(templates)
		if err != nil {
			return err
		}
		return tx.Model(&option).UpdateColumn("value", string(value)).Error
	})
	return before, err
}

func migrateUserGroupPricingTemplates(db *gorm.DB) error {
	var option Option
	result := db.Select("key").Where(&Option{Key: pricingGroupTemplatesOptionKey}).Limit(1).Find(&option)
	if result.Error != nil || result.RowsAffected != 0 {
		return result.Error
	}

	templates := make(map[string][]string)
	const legacyTable = "user_group_pricing_templates"
	if db.Migrator().HasTable(legacyTable) {
		var rows []struct {
			UserGroup string
			GroupName string
		}
		if err := db.Table(legacyTable).Distinct("user_group", "group_name").
			Where("user_group <> ? AND group_name <> ?", "", "").
			Order("user_group, group_name").Scan(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			templates[row.UserGroup] = append(templates[row.UserGroup], row.GroupName)
		}
	}
	value, err := common.Marshal(templates)
	if err != nil {
		return err
	}
	// The option is also the migration marker. Concurrent startup never replaces it.
	return db.Clauses(clause.OnConflict{DoNothing: true}).
		Create(&Option{Key: pricingGroupTemplatesOptionKey, Value: string(value)}).Error
}

// ListDistinctUserGroups 返回当前存在的用户分组（去空、按字母序）。
func ListDistinctUserGroups() ([]string, error) {
	groups := make([]string, 0)
	err := DB.Model(&User{}).
		Distinct("group").
		Where(clause.Neq{Column: clause.Column{Name: "group"}, Value: ""}).
		Order(clause.OrderBy{Columns: []clause.OrderByColumn{{Column: clause.Column{Name: "group"}}}}).
		Pluck("group", &groups).Error
	return groups, err
}

// CountUsersByUserGroup 返回 用户分组 → 未删除用户数。
// 用户分组设置表据此告诉管理员「改这一行会影响多少人」。
func CountUsersByUserGroup() (map[string]int64, error) {
	// 用别名分组，不要把 commonGroupCol 交给 Group()：它本身已带引号，
	// GORM 会当成列名再引用一次（`group` → ``group``），三种数据库都报语法错误。
	var rows []struct {
		GroupName string
		Total     int64
	}
	err := DB.Model(&User{}).
		Select(commonGroupCol + " AS group_name, COUNT(*) AS total").
		Group("group_name").
		Scan(&rows).Error
	if err != nil {
		return nil, err
	}
	result := make(map[string]int64, len(rows))
	for _, row := range rows {
		result[row.GroupName] = row.Total
	}
	return result, nil
}
