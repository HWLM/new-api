package service

import (
	"slices"
	"sort"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"gorm.io/gorm"
)

// PricingMigrationReport 一次性实体化的执行结果。
type PricingMigrationReport struct {
	Users            int               `json:"users"`
	InsertedRows     int               `json:"inserted_rows"`
	EmptyUsers       int               `json:"empty_users"`
	EmptyUserIds     []int             `json:"empty_user_ids"`
	EmptyUsersDetail []model.UserBrief `json:"empty_users_detail"`
	NoDefaultUsers   int               `json:"no_default_users"`
	NoDefaultUserIds []int             `json:"no_default_user_ids"`
	PricingGroups    int               `json:"pricing_groups"`
}

// MigrateUserPricingGroupsFromLegacy 把用户分组承载的可见集与倍率一次性展开到用户级
// （v4：一次性实体化，不做运行时继承）。
//
//   - GroupRatio 的 key/值 → pricing_groups.name / default_ratio
//   - user_group_visible_groups[用户分组] → 每个用户 visible=true 的授权行
//   - GroupGroupRatio[用户分组][分组] → 对应行的 ratio_override
//   - 现有可见集为空的用户保持为空，只进清单人工确认，不自动开权限
//
// 可重复执行：已存在的 (user_id, group_name) 不会被覆盖。
func MigrateUserPricingGroupsFromLegacy() (PricingMigrationReport, error) {
	pricingMigrationMu.Lock()
	defer pricingMigrationMu.Unlock()
	// 逐批提交意味着中途失败也会留下已写入的行：缓存必须在成功和失败时都失效，
	// 否则其他节点会按旧缓存继续读，运维也看不出迁移到底生效了多少。
	defer model.InvalidatePricingGroupCaches()
	report := PricingMigrationReport{EmptyUserIds: make([]int, 0)}

	// 1. 基线 + 定价分组：小事务，只锁 pricing_groups。分组数是个位数，
	//    放在短事务里不会阻塞扣费。
	var baseline legacyPricingConfig
	var groups []model.PricingGroup
	err := model.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		baseline, err = legacyPricingBaseline(tx)
		if err != nil {
			return err
		}
		// 1. 定价分组先落地（key → 分组，值 → default_ratio）。
		if err := model.SyncPricingGroupsFromGroupRatio(baseline.Ratios, tx); err != nil {
			return err
		}
		return tx.Find(&groups).Error
	})
	if err != nil {
		return report, err
	}
	report.PricingGroups = len(groups)
	existingGroup := make(map[string]struct{}, len(groups))
	available := make(map[string]bool, len(groups))
	for _, group := range groups {
		existingGroup[group.Name] = struct{}{}
		available[group.Name] = group.Status == model.PricingGroupStatusEnabled
	}

	// 2. 用户清单只读，不加锁。
	var users []model.UserGroupPair
	if err := model.DB.Model(&model.User{}).
		Select("id", "group", "role", "status", "pricing_group_version").
		Order("id ASC").Find(&users).Error; err != nil {
		return report, err
	}
	report.Users = len(users)

	// 3. 逐批短事务：每批只锁这一批用户行，不再把全部用户 FOR UPDATE 到一个事务里。
	//    批次之间已提交的部分保留；重跑时 (user_id, group_name) 冲突即跳过，幂等。
	insertedTotal := 0
	for chunk := range slices.Chunk(users, legacyUserSyncBatchSize) {
		batch := make([]model.UserPricingGroup, 0, len(chunk)*4)
		for _, user := range chunk {
			if user.PricingGroupVersion != 0 {
				continue
			}
			visible := baseline.grants(user.Group)

			seen := make(map[string]struct{}, len(visible))
			userRows := make([]model.UserPricingGroup, 0, len(visible)+2)
			for groupName := range visible {
				// auto 不是 pricing_groups 里的行，但切读前它就在用户可见集里，
				// 必须一起实体化，否则切读后用户少一个可见分组。
				if groupName != "auto" {
					if _, ok := existingGroup[groupName]; !ok {
						continue
					}
				}
				seen[groupName] = struct{}{}
				row := model.UserPricingGroup{UserId: user.Id, GroupName: groupName, Visible: true, LegacyManaged: true}
				if ratio, ok := baseline.Overrides[user.Group][groupName]; ok {
					value := ratio
					row.RatioOverride = &value
				}
				userRows = append(userRows, row)
			}
			// GroupGroupRatio 里存在、但不在可见集的分组：授权行保存倍率，但不可见。
			if groupRatios, ok := baseline.Overrides[user.Group]; ok {
				names := make([]string, 0, len(groupRatios))
				for groupName := range groupRatios {
					names = append(names, groupName)
				}
				sort.Strings(names)
				for _, groupName := range names {
					if _, ok := seen[groupName]; ok {
						continue
					}
					if _, ok := existingGroup[groupName]; !ok {
						continue
					}
					value := groupRatios[groupName]
					userRows = append(userRows, model.UserPricingGroup{
						UserId:        user.Id,
						GroupName:     groupName,
						RatioOverride: &value,
						Visible:       false,
						LegacyManaged: true,
					})
				}
			}
			// 按旧版实际生效分组回填默认：旧用户分组在授权集里就用它；
			// 只有一个可见分组就用它；否则进入人工清单，由管理员指定。
			defaultPicked := false
			visibleCount := 0
			visibleIndex := -1
			for i := range userRows {
				if !userRows[i].Visible {
					continue
				}
				visibleCount++
				visibleIndex = i
				if userRows[i].GroupName == user.Group {
					userRows[i].IsDefault = true
					defaultPicked = true
				}
			}
			if !defaultPicked && visibleCount == 1 {
				userRows[visibleIndex].IsDefault = true
				defaultPicked = true
			}
			if !defaultPicked && visibleCount > 1 {
				report.NoDefaultUsers++
				report.NoDefaultUserIds = append(report.NoDefaultUserIds, user.Id)
			}
			batch = append(batch, userRows...)
		}
		if len(batch) > 0 {
			// 传 DB 而不是外层事务：每次调用自己开一个短事务并只锁这一批用户；
			// 显式传库同时表示「不要逐批广播缓存失效」，末尾统一失效一次。
			inserted, err := model.BatchInsertUserPricingGroups(batch, model.DB)
			if err != nil {
				// 已提交的批次保留，报告里如实给出已写入行数，重跑可继续。
				report.InsertedRows = insertedTotal
				return report, err
			}
			insertedTotal += inserted
			report.InsertedRows = insertedTotal
		}

		// 空授权巡检：只统计启用中的非 root 用户，口径与迁移报告一致。
		// 按批查一次，而不是逐用户查一次。
		checkIds := make([]int, 0, len(chunk))
		for _, user := range chunk {
			if user.Role >= common.RoleRootUser || user.Status != common.UserStatusEnabled || user.PricingGroupVersion != 0 {
				continue
			}
			checkIds = append(checkIds, user.Id)
		}
		if len(checkIds) == 0 {
			continue
		}
		rowsByUser, err := model.LoadUserPricingGroupsByUsersTx(model.DB, checkIds)
		if err != nil {
			return report, err
		}
		for _, userId := range checkIds {
			hasGrant := false
			for _, row := range rowsByUser[userId] {
				if row.Visible && (row.GroupName == "auto" || available[row.GroupName]) {
					hasGrant = true
					break
				}
			}
			if !hasGrant {
				report.EmptyUsers++
				report.EmptyUserIds = append(report.EmptyUserIds, userId)
			}
		}
	}

	for start := 0; start < len(report.EmptyUserIds); start += 500 {
		var briefs []model.UserBrief
		end := min(start+500, len(report.EmptyUserIds))
		if err := model.DB.Model(&model.User{}).Select("id", "username", "display_name").Where("id IN ?", report.EmptyUserIds[start:end]).Scan(&briefs).Error; err != nil {
			return report, err
		}
		report.EmptyUsersDetail = append(report.EmptyUsersDetail, briefs...)
	}
	return report, nil
}

// groupGroupRatioOf 返回某个用户分组的专属倍率表（只读快照）。
func groupGroupRatioOf(userGroup string) (map[string]float64, bool) {
	all := ratio_setting.GetGroupGroupRatioAll()
	if mapValue, ok := all[userGroup]; ok {
		return mapValue, true
	}
	return nil, false
}

// legacyVisibleGroupsForUser migrates explicit grants. A user's classification
// and the legacy token placeholder do not themselves grant channel access.
func legacyVisibleGroupsForUser(userGroup string) map[string]struct{} {
	return currentLegacyPricing().grants(userGroup)
}
