package model

import (
	"testing"

	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// #15 切读（存在回滚快照）后旧配置已被整体冻结：改名必须放行；
// 未冻结时仍按旧配置引用拦截。
func TestT39PricingGroupRenameAllowedAfterCutoverFreeze(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	require.NoError(t, db.AutoMigrate(&Option{}, &Channel{}, &Token{}))
	originalAutoGroups := setting.AutoGroups2JsonString()
	t.Cleanup(func() { require.NoError(t, setting.UpdateAutoGroupsByJsonString(originalAutoGroups)) })
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["frozen-member"]`))

	group := &PricingGroup{Name: "frozen-member", DefaultRatio: 1, Status: PricingGroupStatusEnabled, UserSelectable: true}
	require.NoError(t, CreatePricingGroup(group))

	// 未冻结：被 auto 分组引用 → 拒绝（与既有回归一致）。
	group.Name = "frozen-renamed"
	require.ErrorContains(t, UpdatePricingGroup(group), "仍被自动分组引用")

	// 切读后旧配置只影响回滚，不得再焊死改名。
	pricing_group_setting.SetPricingGroupV2ReadEnabled(true)
	t.Cleanup(func() { pricing_group_setting.SetPricingGroupV2ReadEnabled(false) })
	require.NoError(t, UpdatePricingGroup(group))

	stored, err := GetPricingGroupById(group.Id)
	require.NoError(t, err)
	assert.Equal(t, "frozen-renamed", stored.Name)

	// AutoGroups 是运行时仍在生效的配置：改名必须同步改写，否则 auto 路由
	// 会静默少一个候选。既要改运行时，也要落库（否则重启读回旧名）。
	assert.Equal(t, []string{"frozen-renamed"}, setting.GetAutoGroups())
	var autoGroupsOption Option
	require.NoError(t, db.Where(&Option{Key: "AutoGroups"}).Take(&autoGroupsOption).Error)
	assert.JSONEq(t, `["frozen-renamed"]`, autoGroupsOption.Value)
}

// 切读后改名必须同步改写仍被读取的旧可见集 / 特殊可用分组：无快照的旧占位令牌
// 按它们现算候选，留着旧名会展开为空而 403。没被引用的配置不得被写库
// （否则启动默认值会被固化进 options 表）。
func TestPricingGroupRenameAfterCutoverRewritesLegacyReferences(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	require.NoError(t, db.AutoMigrate(&Option{}, &Channel{}, &Token{}))
	originalAutoGroups := setting.AutoGroups2JsonString()
	originalVisible := ratio_setting.UserGroupVisibleGroups2JSONString()
	originalSpecial := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.MarshalJSONString()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(originalAutoGroups))
		require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(originalVisible))
		require.NoError(t, types.LoadFromJsonString(ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup, originalSpecial))
	})
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["unrelated"]`))
	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{"vip":["legacy-old","keep"]}`))
	require.NoError(t, types.LoadFromJsonString(ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup,
		`{"vip":{"+:legacy-old":"added","-:other":"removed"}}`))

	group := &PricingGroup{Name: "legacy-old", DefaultRatio: 1, Status: PricingGroupStatusEnabled, UserSelectable: true}
	require.NoError(t, CreatePricingGroup(group))
	pricing_group_setting.SetPricingGroupV2ReadEnabled(true)
	t.Cleanup(func() { pricing_group_setting.SetPricingGroupV2ReadEnabled(false) })

	group.Name = "legacy-new"
	require.NoError(t, UpdatePricingGroup(group))

	visible, ok := ratio_setting.GetGroupRatioSetting().UserGroupVisibleGroups.Get("vip")
	require.True(t, ok)
	assert.Equal(t, []string{"legacy-new", "keep"}, visible, "可见集里的旧名必须被替换，顺序保持")
	special, ok := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.Get("vip")
	require.True(t, ok)
	assert.Equal(t, map[string]string{"+:legacy-new": "added", "-:other": "removed"}, special, "特殊分组保留前缀")

	var stored []Option
	require.NoError(t, db.Where("key IN ?", []string{
		"AutoGroups", "group_ratio_setting.user_group_visible_groups", "group_ratio_setting.group_special_usable_group",
	}).Find(&stored).Error)
	keys := make([]string, 0, len(stored))
	for _, option := range stored {
		keys = append(keys, option.Key)
	}
	assert.ElementsMatch(t, []string{
		"group_ratio_setting.user_group_visible_groups", "group_ratio_setting.group_special_usable_group",
	}, keys, "AutoGroups 未引用旧名，不应被写库")
}

// #16 改名合并：用户残留「新名」行时，旧名行的默认标记与手工倍率不得丢失，
// 合并后每个用户最多一个默认分组。
func TestT39PricingGroupRenameMergesResidualRows(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	require.NoError(t, db.AutoMigrate(&Option{}, &Channel{}, &Token{}, &UserPricingGroup{}))

	group := &PricingGroup{Name: "merge-old", DefaultRatio: 1, Status: PricingGroupStatusEnabled, UserSelectable: true}
	require.NoError(t, CreatePricingGroup(group))

	ratio := 1.7
	spread := 0.2
	// 用户 1：旧名行是唯一默认且带手工倍率；同时已残留一条新名行（非默认、无倍率）。
	require.NoError(t, db.Create(&UserPricingGroup{
		UserId: 1, GroupName: "merge-old", Visible: true, IsDefault: true,
		PricingMode: "fixed", RatioOverride: &ratio, RatioSpread: &spread,
	}).Error)
	require.NoError(t, db.Create(&UserPricingGroup{
		UserId: 1, GroupName: "merge-new", Visible: true,
	}).Error)
	// 用户 2：只有旧名行。
	require.NoError(t, db.Create(&UserPricingGroup{
		UserId: 2, GroupName: "merge-old", Visible: true,
	}).Error)

	group.Name = "merge-new"
	require.NoError(t, UpdatePricingGroup(group))

	var rows []UserPricingGroup
	require.NoError(t, db.Where("group_name = ?", "merge-new").Order("user_id").Find(&rows).Error)
	require.Len(t, rows, 2, "旧名行应全部并入新名，残留行被合并")

	byUser := map[int]UserPricingGroup{}
	for _, row := range rows {
		byUser[row.UserId] = row
	}
	u1, ok := byUser[1]
	require.True(t, ok)
	assert.True(t, u1.IsDefault, "旧名行的默认标记必须保留")
	require.NotNil(t, u1.RatioOverride)
	assert.Equal(t, 1.7, *u1.RatioOverride, "手工倍率不得因合并丢失")
	require.NotNil(t, u1.RatioSpread)
	assert.Equal(t, 0.2, *u1.RatioSpread)
	assert.Equal(t, "fixed", u1.PricingMode)

	// 合并后：user1 保留唯一默认（原先只有旧名行是默认），user2 本来就没有默认，不得凭空补默认。
	var defaultCount int64
	require.NoError(t, db.Model(&UserPricingGroup{}).
		Where("group_name = ? AND is_default = ?", "merge-new", true).
		Count(&defaultCount).Error)
	assert.EqualValues(t, 1, defaultCount, "合并后只能有一个默认标记，不得重复")
	for userID, row := range byUser {
		assert.True(t, row.Visible, "user %d 合并后必须仍可见", userID)
	}
	assert.Equal(t, 1, u1.UserId)
}
