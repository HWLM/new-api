package model

import (
	"testing"

	"github.com/QuantumNous/new-api/setting/pricing_group_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestPricingGroupBaseDecreaseProtectsExistingSpread(t *testing.T) {
	setupPricingGroupCacheDB(t)
	group := PricingGroup{Name: "spread-base-regression", DefaultRatio: 1, Status: PricingGroupStatusEnabled}
	require.NoError(t, CreatePricingGroup(&group))
	spread := -0.75
	require.NoError(t, DB.Create(&UserPricingGroup{
		UserId: 9120, GroupName: group.Name, PricingMode: pricing_group_setting.PricingModeSpread,
		RatioSpread: &spread, Visible: true,
	}).Error)
	t.Cleanup(func() {
		DB.Where("user_id = ?", 9120).Delete(&UserPricingGroup{})
		DB.Delete(&PricingGroup{}, group.Id)
		InvalidatePricingGroupCaches()
	})
	group.DefaultRatio = 0.5
	var decreaseErr *PricingGroupBaseDecreaseError
	require.ErrorAs(t, UpdatePricingGroup(&group), &decreaseErr)
	assert.Equal(t, group.Name, decreaseErr.GroupName)
	stored, err := GetPricingGroupById(group.Id)
	require.NoError(t, err)
	assert.Equal(t, 1.0, stored.DefaultRatio)

	group.DefaultRatio = 0.8
	require.NoError(t, UpdatePricingGroup(&group))
	stored, err = GetPricingGroupById(group.Id)
	require.NoError(t, err)
	assert.Equal(t, 0.8, stored.DefaultRatio)
}

func TestCopyPricingGroupsRejectsAnInterveningTargetSave(t *testing.T) {
	setupPricingGroupCacheDB(t)
	require.NoError(t, DB.Create(&PricingGroup{Name: "changed", DefaultRatio: 1, UserSelectable: true}).Error)
	const source, target = 9131, 9132
	t.Cleanup(func() {
		DB.Where("user_id IN ?", []int{source, target}).Delete(&UserPricingGroup{})
		DB.Unscoped().Delete(&User{}, target)
		InvalidatePricingGroupCaches()
	})
	require.NoError(t, DB.Create(&User{Id: target, Username: "copy-race-target", AffCode: "p9132"}).Error)
	require.NoError(t, DB.Create(&UserPricingGroup{UserId: source, GroupName: "copied", Visible: true}).Error)
	require.NoError(t, DB.Create(&UserPricingGroup{UserId: target, GroupName: "auto", Visible: true}).Error)
	require.NoError(t, DB.Model(&User{}).Where("id = ?", target).UpdateColumn("pricing_group_version", 1).Error)

	const callback = "test:save_target_during_copy"
	intervened := false
	require.NoError(t, DB.Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if tx.Statement.Table == "users" && !intervened {
			intervened = true
			require.NoError(t, SaveUserPricingGroups(target, []UserPricingGroup{{GroupName: "changed", Visible: true}}, 1))
		}
	}))
	t.Cleanup(func() { require.NoError(t, DB.Callback().Query().Remove(callback)) })

	require.ErrorIs(t, CopyUserPricingGroups(target, source), ErrPricingGroupVersionConflict)
	rows, err := GetUserPricingGroups(target)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, "changed", rows[0].GroupName)
}

// 按用户分组批量套用：只影响目标分组下的其他用户，源用户自身与其他分组不受影响。
func TestBatchCopyUserPricingGroupsAppliesToGroup(t *testing.T) {
	setupPricingGroupCacheDB(t)
	userIds := []int{9101, 9102, 9103, 9104}
	cleanup := func() {
		DB.Exec("DELETE FROM user_pricing_groups WHERE user_id IN ?", userIds)
		DB.Exec("DELETE FROM users WHERE id IN ?", userIds)
		DB.Exec("DELETE FROM pricing_groups WHERE name IN ?", []string{"bg1", "bg2"})
	}
	cleanup()
	t.Cleanup(cleanup)

	require.NoError(t, DB.Create(&[]User{
		{Id: 9101, Username: "batch-src", Group: "batch-vip", AffCode: "batch-9101"},
		{Id: 9102, Username: "batch-t1", Group: "batch-vip", AffCode: "batch-9102"},
		{Id: 9103, Username: "batch-t2", Group: "batch-vip", AffCode: "batch-9103"},
		{Id: 9104, Username: "batch-other", Group: "batch-default", AffCode: "batch-9104"},
	}).Error)
	require.NoError(t, DB.Create(&[]PricingGroup{
		{Name: "bg1", DefaultRatio: 1, Status: PricingGroupStatusEnabled, UserSelectable: true},
		{Name: "bg2", DefaultRatio: 2, Status: PricingGroupStatusEnabled, UserSelectable: true},
	}).Error)

	ratio := 0.8
	require.NoError(t, DB.Create(&[]UserPricingGroup{
		{UserId: 9101, GroupName: "bg1", PricingMode: "fixed", RatioOverride: &ratio, Visible: true, IsDefault: true},
		{UserId: 9101, GroupName: "bg2", PricingMode: "fixed", Visible: false},
		{UserId: 9102, GroupName: "auto", PricingMode: "fixed", Visible: true, IsDefault: true},
	}).Error)

	applied, err := BatchCopyUserPricingGroups(9101, "batch-vip")
	require.NoError(t, err)
	assert.Equal(t, 2, applied, "只处理同组的另外两个用户，源用户跳过")

	for _, userId := range []int{9102, 9103} {
		rows := make([]UserPricingGroup, 0)
		require.NoError(t, DB.Where("user_id = ?", userId).Order("group_name ASC").Find(&rows).Error)
		if userId == 9102 {
			require.Len(t, rows, 3)
			assert.Equal(t, "auto", rows[0].GroupName)
			assert.True(t, rows[0].Visible)
			assert.False(t, rows[0].IsDefault)
			rows = rows[1:]
		}
		require.Len(t, rows, 2)
		assert.Equal(t, "bg1", rows[0].GroupName)
		assert.True(t, rows[0].Visible)
		assert.True(t, rows[0].IsDefault)
		require.NotNil(t, rows[0].RatioOverride)
		assert.InDelta(t, 0.8, *rows[0].RatioOverride, 1e-9)
		assert.False(t, rows[1].Visible)
	}

	var otherCount int64
	require.NoError(t, DB.Model(&UserPricingGroup{}).Where("user_id = ?", 9104).Count(&otherCount).Error)
	assert.Zero(t, otherCount, "其他用户分组的用户不能被改动")
}

func TestBatchCopyRejectsNewNonSelectableGrantAndReportsCommittedChanges(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	require.NoError(t, db.Create(&[]User{
		{Id: 1, Username: "copy-source", Group: "copy-batch", AffCode: "copy1"},
		{Id: 2, Username: "copy-retain", Group: "copy-batch", AffCode: "copy2"},
		{Id: 3, Username: "copy-blocked", Group: "copy-batch", AffCode: "copy3"},
	}).Error)
	require.NoError(t, db.Create(&PricingGroup{Name: "retired", DefaultRatio: 1, UserSelectable: false}).Error)
	ratio := 2.0
	require.NoError(t, db.Create(&[]UserPricingGroup{
		{UserId: 1, GroupName: "retired", Visible: true, RatioOverride: &ratio},
		{UserId: 2, GroupName: "retired", Visible: true},
	}).Error)
	changes := make([]PricingGroupGrantChange, 0)
	applied, err := BatchCopyUserPricingGroups(1, "copy-batch", func(change PricingGroupGrantChange) { changes = append(changes, change) })
	require.ErrorContains(t, err, "3")
	require.ErrorContains(t, err, "not selectable")
	assert.Equal(t, 1, applied)
	require.Len(t, changes, 1)
	assert.Equal(t, 2, changes[0].UserID)
	require.Len(t, changes[0].Before, 1)
	assert.Nil(t, changes[0].Before[0].RatioOverride)
	require.Len(t, changes[0].After, 1)
	require.NotNil(t, changes[0].After[0].RatioOverride)
	assert.Equal(t, ratio, *changes[0].After[0].RatioOverride)
	require.Error(t, CopyUserPricingGroups(3, 1))
	require.Error(t, SaveUserPricingGroups(3, []UserPricingGroup{{GroupName: "retired", Visible: true}}, 0))
	rows, err := GetUserPricingGroups(3)
	require.NoError(t, err)
	assert.Empty(t, rows)
	version, err := GetUserPricingGroupVersion(3)
	require.NoError(t, err)
	assert.Zero(t, version)
}
