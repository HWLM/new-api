package service

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// setupAutoGroupTestDB 建一份最小的 v4 授权环境：
// autoA / autoB 都是启用分组且在 AutoGroups 里，但只有 autoA 被授权给用户。
func setupAutoGroupTestDB(t *testing.T) {
	t.Helper()
	previousDB := model.DB
	previousAutoGroups := setting.AutoGroups2JsonString()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.PricingGroup{}, &model.UserPricingGroup{}))
	model.DB = db
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["autoA","autoB"]`))
	model.InvalidatePricingGroupCaches()
	t.Cleanup(func() {
		model.DB = previousDB
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(previousAutoGroups))
		model.InvalidatePricingGroupCaches()
		_ = sqlDB.Close()
	})

	for _, group := range []model.PricingGroup{
		{Name: "autoA", DefaultRatio: 1, Status: model.PricingGroupStatusEnabled, UserSelectable: true},
		{Name: "autoB", DefaultRatio: 2, Status: model.PricingGroupStatusEnabled, UserSelectable: true},
	} {
		require.NoError(t, db.Create(&group).Error)
	}
	// 用户 1：autoA + auto 授权（正常用法）。
	// 用户 2：只有 auto，没有任何具体分组。
	for _, row := range []model.UserPricingGroup{
		{UserId: 1, GroupName: "autoA", Visible: true},
		{UserId: 1, GroupName: "auto", Visible: true},
		{UserId: 2, GroupName: "auto", Visible: true},
	} {
		require.NoError(t, db.Create(&row).Error)
	}
	model.InvalidatePricingGroupCaches()
}

// auto 候选必须是「全局 AutoGroups ∩ 用户显式授权」。
// autoB 在 AutoGroups 里且已启用，但没授权给用户 1，不能成为它的候选——
// 否则模型目录会列出用户实际选不中的分组。
func TestAutoCandidatesOnlyIncludeExplicitGrants(t *testing.T) {
	setupAutoGroupTestDB(t)

	usable, err := GetUserUsableGroupsForModeE(1, "default", common.RoleCommonUser, true)
	require.NoError(t, err)
	assert.Equal(t, []string{"autoA"}, autoGroupsFromUsable(usable, true))
	assert.Equal(t, []string{"autoA"}, GetUserAutoGroupForMode(1, "default", common.RoleCommonUser, true))
}

// 只授权 auto、没有任何具体分组的用户没有可计费分组：
// auto 只在已授权范围内选，不会替他扩张出一批没授权的分组。
func TestAutoOnlyGrantHasNoBillingGroup(t *testing.T) {
	setupAutoGroupTestDB(t)

	usable, err := GetUserUsableGroupsForModeE(2, "default", common.RoleCommonUser, true)
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"auto": "自动"}, usable)
	assert.Empty(t, autoGroupsFromUsable(usable, true))
	assert.Empty(t, AuthorizedBillingGroups(usable, true))
}
