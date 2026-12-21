package service

import (
	"testing"

	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLegacyVisibleGroupsForUserNeverGrantsAnImplicitGroup(t *testing.T) {
	originalUsable := setting.UserUsableGroups2JSONString()
	originalVisible := ratio_setting.UserGroupVisibleGroups2JSONString()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalUsable))
		require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(originalVisible))
	})

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(
		`{"default":"Default","vip":"VIP","premium":"Premium"}`))
	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(
		`{"vip":["default"]}`))

	visible := legacyVisibleGroupsForUser("vip")
	assert.Contains(t, visible, "default")
	assert.NotContains(t, visible, "vip")
	assert.NotContains(t, visible, "premium", "未授权的分组不能凭空出现")

	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{}`))
	visible = legacyVisibleGroupsForUser("vip")
	assert.Empty(t, visible)
}

// 迁移授权必须与旧运行时同口径：非 root 用户只从可见集里挑分组。
// 特殊可用分组里的 "+:X" / 无前缀 X 若不在可见集，旧路径下普通用户本来就用不了，
// 迁移时并进授权集等于放大权限。
func TestLegacyGrantsIgnoreSpecialUsableEntriesOutsideVisibleSet(t *testing.T) {
	legacy := legacyPricingConfig{
		Ratios:  map[string]float64{"default": 1, "extra": 1, "plain": 1},
		Usable:  map[string]string{"default": "Default", "extra": "Extra", "plain": "Plain"},
		Visible: map[string][]string{"vip": {"default"}},
		Special: map[string]map[string]string{"vip": {"+:extra": "added", "plain": "added"}},
	}

	grants := legacy.grants("vip")

	assert.Equal(t, map[string]struct{}{"default": {}}, grants)
}
