package model

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 用户分组设置接口用「分组 → 用户数」告诉管理员改这一行会影响多少人。
// 回归点：GROUP BY 曾把已带引号的列名（commonGroupCol）二次引用，SQLite 直接
// 报 near "group": syntax error，整个 GET /api/pricing_groups/user_group_defaults 失败。
func TestCountUsersByUserGroupAggregatesPerGroup(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	require.NoError(t, db.Create(&[]User{
		{Username: "alpha", AffCode: "alpha", Group: "vip"},
		{Username: "beta", AffCode: "beta", Group: "vip"},
		{Username: "gamma", AffCode: "gamma", Group: "default"},
	}).Error)

	counts, err := CountUsersByUserGroup()
	require.NoError(t, err)
	assert.Equal(t, int64(2), counts["vip"])
	assert.Equal(t, int64(1), counts["default"])
}

// 统计口径是「未删除用户」：软删用户不能再占着分组人数，否则管理员会以为
// 这个分组还有人用而不敢清理模板。
func TestCountUsersByUserGroupExcludesSoftDeletedUsers(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	users := []User{
		{Username: "kept", AffCode: "kept", Group: "vip"},
		{Username: "removed", AffCode: "removed", Group: "vip"},
	}
	require.NoError(t, db.Create(&users).Error)
	require.NoError(t, db.Where("username = ?", "removed").Delete(&User{}).Error)

	counts, err := CountUsersByUserGroup()
	require.NoError(t, err)
	assert.Equal(t, int64(1), counts["vip"])
}
