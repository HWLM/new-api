package service

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/QuantumNous/new-api/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 默认 pricing_group_v2_read 关闭，走旧读取路径，行为与改造前保持一致。
func TestGetUserUsableGroupsVisibility(t *testing.T) {
	originalUsableGroups := setting.UserUsableGroups2JSONString()
	originalVisibleGroups := ratio_setting.UserGroupVisibleGroups2JSONString()
	originalSpecialGroups := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.MarshalJSONString()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalUsableGroups))
		require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(originalVisibleGroups))
		require.NoError(t, types.LoadFromJsonString(ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup, originalSpecialGroups))
	})

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP","premium":"Premium"}`))
	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{}`))
	assert.Empty(t, GetUserUsableGroupsForDisplay(1, "vip", common.RoleCommonUser))
	assert.Equal(t, map[string]string{"vip": "用户分组"}, GetUserUsableGroups(1, "vip", common.RoleCommonUser))

	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{"vip":["default"]}`))
	assert.Equal(t, map[string]string{"default": "Default"}, GetUserUsableGroupsForDisplay(1, "vip", common.RoleCommonUser))
	assert.Equal(t, map[string]string{"default": "Default", "vip": "用户分组"}, GetUserUsableGroups(1, "vip", common.RoleCommonUser))

	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{"vip":["vip","premium"]}`))
	assert.Equal(t, map[string]string{"vip": "VIP", "premium": "Premium"}, GetUserUsableGroups(1, "vip", common.RoleCommonUser))

	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{"vip":[]}`))
	assert.Empty(t, GetUserUsableGroupsForDisplay(1, "vip", common.RoleCommonUser))
	assert.Equal(t, map[string]string{"vip": "用户分组"}, GetUserUsableGroups(1, "vip", common.RoleCommonUser))

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","premium":"Premium"}`))
	assert.Equal(t, map[string]string{"vip": "用户分组"}, GetUserUsableGroups(1, "vip", common.RoleCommonUser))

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP"}`))
	require.NoError(t, types.LoadFromJsonString(
		ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup,
		`{"vip":{"+:premium":"Premium"}}`,
	))
	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{"vip":["premium"]}`))
	assert.Equal(t, map[string]string{"vip": "用户分组"}, GetUserUsableGroups(1, "vip", common.RoleCommonUser))

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP","premium":"Premium"}`))
	require.NoError(t, types.LoadFromJsonString(ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup, `{}`))
	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{"vip":[]}`))
	assert.Equal(t, map[string]string{"vip": "用户分组"}, GetUserUsableGroups(1, "vip", common.RoleAdminUser))
	assert.Equal(t, map[string]string{"default": "Default", "vip": "VIP", "premium": "Premium"}, GetUserUsableGroups(1, "vip", common.RoleRootUser))
}

// DisplayUserSelfGroup 与改造前一致：只决定 /api/user/self/groups 是否补上用户自身分组；
// 不能把显式配置为可见的同名分组删掉，鉴权路径也不受影响。
func TestDisplayUserSelfGroupOnlyAffectsDisplay(t *testing.T) {
	originalDisplay := setting.DisplayUserSelfGroup
	originalUsableGroups := setting.UserUsableGroups2JSONString()
	originalVisibleGroups := ratio_setting.UserGroupVisibleGroups2JSONString()
	t.Cleanup(func() {
		setting.DisplayUserSelfGroup = originalDisplay
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalUsableGroups))
		require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(originalVisibleGroups))
	})

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"default":"Default","vip":"VIP"}`))

	// 自身分组被显式配置为可见：开关关闭也不能删。
	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{"vip":["vip","default"]}`))
	setting.DisplayUserSelfGroup = false
	assert.Equal(t, map[string]string{"default": "Default", "vip": "VIP"},
		GetUserUsableGroupsForDisplay(1, "vip", common.RoleCommonUser))

	// 自身分组不在可见配置里：开关决定是否补上。
	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{"vip":["default"]}`))
	setting.DisplayUserSelfGroup = false
	assert.ElementsMatch(t, []string{"default"}, mapKeys(GetUserPricingGroupViews(1, "vip", common.RoleCommonUser)))
	setting.DisplayUserSelfGroup = true
	assert.ElementsMatch(t, []string{"default", "vip"}, mapKeys(GetUserPricingGroupViews(1, "vip", common.RoleCommonUser)))

	// 鉴权路径始终包含用户自身分组，否则用户用自己分组的请求会被拒。
	assert.Equal(t, map[string]string{"default": "Default", "vip": "用户分组"},
		GetUserUsableGroups(1, "vip", common.RoleCommonUser))
}

func mapKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	return keys
}

func TestResolveTokenGroupsForUser(t *testing.T) {
	originalUsableGroups := setting.UserUsableGroups2JSONString()
	originalVisibleGroups := ratio_setting.UserGroupVisibleGroups2JSONString()
	originalGroupRatio := ratio_setting.GroupRatio2JSONString()
	originalAutoGroups := setting.AutoGroups2JsonString()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalUsableGroups))
		require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(originalVisibleGroups))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(originalGroupRatio))
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(originalAutoGroups))
	})

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"premium":"Premium","backup":"Backup"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"vip":10,"premium":1,"backup":2}`))
	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{"vip":["premium","backup"]}`))
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["missing","backup"]`))

	resolved, ok := ResolveTokenGroupsForUser(
		1,
		"vip",
		[]string{"vip"},
		common.RoleCommonUser,
	)
	require.True(t, ok)
	assert.Equal(t, []string{"backup", "premium"}, resolved)

	resolved, ok = ResolveTokenGroupsForUser(
		1,
		"vip",
		[]string{"vip", "backup", "premium"},
		common.RoleCommonUser,
	)
	require.True(t, ok)
	assert.Equal(t, []string{"backup", "premium"}, resolved)

	resolved, ok = ResolveTokenGroupsForUser(
		1,
		"vip",
		[]string{"backup"},
		common.RoleCommonUser,
	)
	require.True(t, ok)
	assert.Equal(t, []string{"backup"}, resolved)

	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{"vip":[]}`))
	resolved, ok = ResolveTokenGroupsForUser(
		1,
		"vip",
		[]string{"vip"},
		common.RoleCommonUser,
	)
	assert.False(t, ok)
	assert.Nil(t, resolved)

	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{"vip":["missing"]}`))
	resolved, ok = ResolveTokenGroupsForUser(
		1,
		"vip",
		[]string{"vip"},
		common.RoleCommonUser,
	)
	assert.False(t, ok)
	assert.Nil(t, resolved)

	resolved, ok = ResolveTokenGroupsForUser(
		1,
		"vip",
		[]string{"backup"},
		common.RoleCommonUser,
	)
	require.True(t, ok)
	assert.Equal(t, []string{"backup"}, resolved)

	resolved, ok = ResolveTokenGroupsForUser(
		1,
		"vip",
		[]string{"vip"},
		common.RoleRootUser,
	)
	require.True(t, ok)
	assert.Equal(t, []string{"vip"}, resolved)
}
