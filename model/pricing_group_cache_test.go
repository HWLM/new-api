package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupPricingGroupCacheDB(t *testing.T) *gorm.DB {
	t.Helper()
	prevDB := DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(
		&User{},
		&PricingGroup{},
		&UserPricingGroup{},
	))
	DB = db
	InvalidatePricingGroupCaches()
	t.Cleanup(func() {
		DB = prevDB
		InvalidatePricingGroupCaches()
	})
	return db
}

// 默认分组改为可选后，历史回填不能再自动补默认，也不能产生默认变更审计。
func TestBackfillPricingGroupDefaultsDoesNotAssignDefaults(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	require.NoError(t, db.AutoMigrate(&Option{}))

	users := []User{{Username: "backfill-single", Group: "default", AffCode: "bf1"}, {Username: "backfill-ambiguous", Group: "default", AffCode: "bf2"}}
	require.NoError(t, db.Create(&users).Error)
	require.NoError(t, db.Create(&[]UserPricingGroup{
		{UserId: users[0].Id, GroupName: "vip", Visible: true},
		{UserId: users[1].Id, GroupName: "vip", Visible: true},
		{UserId: users[1].Id, GroupName: "svip", Visible: true},
	}).Error)

	require.NoError(t, BackfillPricingGroupDefaults())
	var defaultCount int64
	require.NoError(t, db.Model(&UserPricingGroup{}).Where("is_default = ?", true).
		Count(&defaultCount).Error)
	assert.Zero(t, defaultCount, "startup backfill must not auto-assign defaults")
}

// 管理员保存旧配置引起的批量授权变更，审计要记真实操作人，而不是 system。
func TestPricingGroupGrantAuditsRecordAdminOperator(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	require.NoError(t, db.AutoMigrate(&Log{}))
	prevLogDB := LOG_DB
	LOG_DB = nil
	t.Cleanup(func() { LOG_DB = prevLogDB })

	RecordPricingGroupGrantAudits("user.pricing_groups_legacy_sync", PricingGroupAuditOperator{Id: 7, Username: "ops-admin"},
		[]PricingGroupGrantChange{{UserID: 41}, {UserID: 42}})
	LOG_DB = db
	FlushPendingPricingGroupGrantAudits()

	var logs []Log
	require.NoError(t, db.Where("type = ?", LogTypeManage).Order("id").Find(&logs).Error)
	require.Len(t, logs, 2)
	for i, log := range logs {
		assert.Equal(t, 7, log.UserId)
		assert.Equal(t, "ops-admin", log.Username)
		var other map[string]interface{}
		require.NoError(t, common.UnmarshalJsonStr(log.Other, &other))
		adminInfo, _ := other["admin_info"].(map[string]interface{})
		assert.EqualValues(t, 7, adminInfo["admin_id"])
		op, _ := other["op"].(map[string]interface{})
		params, _ := op["params"].(map[string]interface{})
		assert.EqualValues(t, 41+i, params["target_user_id"])
	}
}

// 默认分组可选：规范化只负责清除隐藏默认，不自动补默认。
func TestNormalizeUserPricingGroupDefaultsTx(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	tests := []struct {
		name        string
		userGroup   string
		rows        []UserPricingGroup
		wantApplied bool
		wantDefault string
	}{
		{name: "single visible keeps no default", userGroup: "default",
			rows:        []UserPricingGroup{{GroupName: "vip", Visible: true}, {GroupName: "hidden"}},
			wantApplied: false, wantDefault: ""},
		{name: "user group does not become default", userGroup: "svip",
			rows:        []UserPricingGroup{{GroupName: "vip", Visible: true}, {GroupName: "svip", Visible: true}},
			wantApplied: false, wantDefault: ""},
		{name: "ambiguous left for admin", userGroup: "default",
			rows:        []UserPricingGroup{{GroupName: "vip", Visible: true}, {GroupName: "svip", Visible: true}},
			wantApplied: false, wantDefault: ""},
		{name: "hidden default is cleared", userGroup: "default",
			rows:        []UserPricingGroup{{GroupName: "vip", IsDefault: true}},
			wantApplied: false, wantDefault: ""},
	}
	for i, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			userId := 500 + i
			for j := range tc.rows {
				tc.rows[j].UserId = userId
			}
			require.NoError(t, db.Create(&tc.rows).Error)
			var applied bool
			require.NoError(t, db.Transaction(func(tx *gorm.DB) error {
				var err error
				applied, err = NormalizeUserPricingGroupDefaultsTx(tx, userId, tc.userGroup)
				return err
			}))
			assert.Equal(t, tc.wantApplied, applied)
			var defaults []string
			require.NoError(t, db.Model(&UserPricingGroup{}).Where("user_id = ? AND is_default = ?", userId, true).
				Pluck("group_name", &defaults).Error)
			if tc.wantDefault == "" {
				assert.Empty(t, defaults)
			} else {
				assert.Equal(t, []string{tc.wantDefault}, defaults)
			}
		})
	}
}

func TestSaveUserPricingGroupsAllowsOptionalSingleDefault(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	require.NoError(t, db.Create(&[]PricingGroup{
		{Name: "vip", DefaultRatio: 1, Status: PricingGroupStatusEnabled, UserSelectable: true},
		{Name: "svip", DefaultRatio: 2, Status: PricingGroupStatusEnabled, UserSelectable: true},
		{Name: "disabled", DefaultRatio: 3, Status: PricingGroupStatusDisabled, UserSelectable: true},
	}).Error)

	tests := []struct {
		name    string
		userId  int
		rows    []UserPricingGroup
		wantErr error
		wantDef string
	}{
		{
			name: "single visible may omit default", userId: 600,
			rows: []UserPricingGroup{{GroupName: "vip", Visible: true}},
		},
		{
			name: "multiple visible may omit default", userId: 601,
			rows: []UserPricingGroup{{GroupName: "vip", Visible: true}, {GroupName: "svip", Visible: true}},
		},
		{
			name: "single explicit default is kept", userId: 602,
			rows:    []UserPricingGroup{{GroupName: "vip", Visible: true, IsDefault: true}, {GroupName: "svip", Visible: true}},
			wantDef: "vip",
		},
		{
			name: "multiple defaults are rejected", userId: 603,
			rows:    []UserPricingGroup{{GroupName: "vip", Visible: true, IsDefault: true}, {GroupName: "svip", Visible: true, IsDefault: true}},
			wantErr: ErrPricingGroupMultipleDefaults,
		},
		{
			name: "disabled default is rejected", userId: 604,
			rows:    []UserPricingGroup{{GroupName: "disabled", Visible: true, IsDefault: true}},
			wantErr: ErrPricingGroupDefaultInvalid,
		},
		{
			name: "missing default is rejected", userId: 605,
			rows:    []UserPricingGroup{{GroupName: "not-created", Visible: true, IsDefault: true}},
			wantErr: ErrPricingGroupDefaultInvalid,
		},
		{
			name: "auto cannot be default", userId: 606,
			rows:    []UserPricingGroup{{GroupName: "auto", Visible: true, IsDefault: true}},
			wantErr: ErrPricingGroupDefaultInvalid,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.NoError(t, db.Create(&User{
				Id: tc.userId, Username: tc.name, AffCode: tc.name, Group: "default",
			}).Error)
			err := SaveUserPricingGroups(tc.userId, tc.rows, 0)
			if tc.wantErr != nil {
				require.ErrorIs(t, err, tc.wantErr)
				return
			}
			require.NoError(t, err)
			defaultGroup, ok := GetDefaultUserPricingGroup(tc.userId)
			if tc.wantDef == "" {
				assert.False(t, ok)
				assert.Empty(t, defaultGroup)
			} else {
				assert.True(t, ok)
				assert.Equal(t, tc.wantDef, defaultGroup)
			}
		})
	}
}

// 定价分组改名前必须确认没有被旧配置引用：自动分组等配置不会跟着改名，
// 改了就会让 auto 路由悄悄少一个候选组。
func TestUpdatePricingGroupRejectsRenameReferencedByAutoGroups(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	require.NoError(t, db.AutoMigrate(&Option{}))
	originalAutoGroups := setting.AutoGroups2JsonString()
	t.Cleanup(func() { require.NoError(t, setting.UpdateAutoGroupsByJsonString(originalAutoGroups)) })
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["auto-member"]`))

	group := &PricingGroup{Name: "auto-member", DefaultRatio: 1, Status: PricingGroupStatusEnabled, UserSelectable: true}
	require.NoError(t, CreatePricingGroup(group))
	group.Name = "renamed"
	require.ErrorContains(t, UpdatePricingGroup(group), "仍被自动分组引用")

	stored, err := GetPricingGroupById(group.Id)
	require.NoError(t, err)
	assert.Equal(t, "auto-member", stored.Name)
}

// 写路径必须让读缓存立刻失效：改倍率/改授权后不能还有 10s 的旧值窗口。
func TestPricingGroupCacheFollowsWrites(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	require.NoError(t, db.Create(&User{Id: 77, Username: "pricing-cache"}).Error)

	require.NoError(t, CreatePricingGroup(&PricingGroup{
		Name:           "vip",
		DefaultRatio:   1.5,
		Status:         PricingGroupStatusEnabled,
		UserSelectable: true,
	}))

	group, err := GetPricingGroupByName("vip")
	require.NoError(t, err)
	require.Equal(t, 1.5, group.DefaultRatio)

	group.DefaultRatio = 2.5
	require.NoError(t, UpdatePricingGroup(group))

	group, err = GetPricingGroupByName("vip")
	require.NoError(t, err)
	assert.Equal(t, 2.5, group.DefaultRatio, "改倍率后必须立刻读到新值，不能等 TTL 过期")

	// 用户授权同理：默认分组判定与单行读取都不能拿到旧值。
	require.NoError(t, CreatePricingGroup(&PricingGroup{
		Name:           "svip",
		DefaultRatio:   3,
		Status:         PricingGroupStatusEnabled,
		UserSelectable: true,
	}))
	require.NoError(t, SaveUserPricingGroups(77, []UserPricingGroup{
		{GroupName: "vip", Visible: true, IsDefault: true},
		{GroupName: "svip", Visible: true},
	}, 0))
	defaultGroup, ok := GetDefaultUserPricingGroup(77)
	require.True(t, ok)
	assert.Equal(t, "vip", defaultGroup)

	version, err := GetUserPricingGroupVersion(77)
	require.NoError(t, err)
	assert.EqualValues(t, 1, version)
	require.NoError(t, SaveUserPricingGroups(77, []UserPricingGroup{
		{GroupName: "vip", Visible: true},
		{GroupName: "svip", Visible: true, IsDefault: true},
	}, version))
	defaultGroup, ok = GetDefaultUserPricingGroup(77)
	require.True(t, ok)
	assert.Equal(t, "svip", defaultGroup, "切换默认分组后必须立刻生效")
}

// 授权行读取走用户级列表缓存，不能因为缓存把「不存在」当成存在。
func TestGetUserPricingGroupMissesAfterDeletion(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	require.NoError(t, db.Create(&PricingGroup{Name: "vip", DefaultRatio: 1, UserSelectable: true}).Error)
	require.NoError(t, db.Create(&User{Id: 88, Username: "pricing-delete"}).Error)

	require.NoError(t, SaveUserPricingGroups(88, []UserPricingGroup{
		{GroupName: "vip", Visible: true},
	}, 0))
	row, err := GetUserPricingGroup(88, "vip")
	require.NoError(t, err)
	assert.Equal(t, "vip", row.GroupName)

	version, err := GetUserPricingGroupVersion(88)
	require.NoError(t, err)
	require.NoError(t, SaveUserPricingGroups(88, nil, version))
	_, err = GetUserPricingGroup(88, "vip")
	assert.ErrorIs(t, err, gorm.ErrRecordNotFound)
}

func TestPricingGroupCacheDiscardsGrantReadBeforeInvalidation(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	require.NoError(t, db.Create(&PricingGroup{Name: "vip", DefaultRatio: 1, UserSelectable: true}).Error)
	const userID = 89
	require.NoError(t, db.Create(&User{Id: userID, Username: "pricing-cache-interleaved"}).Error)
	require.NoError(t, SaveUserPricingGroups(userID, []UserPricingGroup{{GroupName: "vip", Visible: true}}, 0))

	const callback = "test:revoke_pricing_group_after_read"
	revoked := false
	require.NoError(t, db.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table != "user_pricing_groups" || revoked {
			return
		}
		revoked = true
		require.NoError(t, SaveUserPricingGroups(userID, nil, 1))
	}))
	t.Cleanup(func() { require.NoError(t, db.Callback().Query().Remove(callback)) })

	for range 2 {
		rows, err := GetUserPricingGroups(userID)
		require.NoError(t, err)
		assert.Empty(t, rows)
	}
	assert.True(t, revoked)
}

func TestPricingMigrationBatchPreservesManuallyClearedGrants(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	require.NoError(t, db.Create(&[]User{
		{Id: 91, Username: "migration-edited", AffCode: "pricing-91"},
		{Id: 92, Username: "migration-untouched", AffCode: "pricing-92"},
	}).Error)
	staleBatch := []UserPricingGroup{
		{UserId: 91, GroupName: "legacy", Visible: true, LegacyManaged: true},
		{UserId: 92, GroupName: "legacy", Visible: true, LegacyManaged: true},
	}
	require.NoError(t, SaveUserPricingGroups(91, nil, 0))

	inserted, err := BatchInsertUserPricingGroups(staleBatch)
	require.NoError(t, err)
	assert.Equal(t, 1, inserted)
	revoked, err := GetUserPricingGroups(91)
	require.NoError(t, err)
	assert.Empty(t, revoked)
	migrated, err := GetUserPricingGroups(92)
	require.NoError(t, err)
	require.Len(t, migrated, 1)
	assert.Equal(t, "legacy", migrated[0].GroupName)
}
