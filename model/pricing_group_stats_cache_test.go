package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 管理端面板的分组统计：用户数在 SQL 里聚合，渠道/模型数带缓存。
// 缓存只允许挡重复查询，写路径的失效必须立刻反映到下一次读取。
func TestPricingGroupStatsCacheRefreshAfterInvalidation(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	require.NoError(t, db.AutoMigrate(&Channel{}))
	require.NoError(t, db.Create(&[]PricingGroup{
		{Name: "vip", Status: PricingGroupStatusEnabled},
		{Name: "std", Status: PricingGroupStatusEnabled},
	}).Error)
	users := []User{
		{Username: "one", AffCode: "one"},
		{Username: "two", AffCode: "two"},
	}
	require.NoError(t, db.Create(&users).Error)
	require.NoError(t, db.Create(&[]UserPricingGroup{
		{UserId: users[0].Id, GroupName: "vip", Visible: true, PricingMode: pricing_group_setting.PricingModeSpread},
		{UserId: users[1].Id, GroupName: "vip", Visible: true},
		{UserId: users[1].Id, GroupName: "std", Visible: true},
	}).Error)
	channel := Channel{Name: "pool", Group: "vip", Models: "m1,m2", Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(&channel).Error)

	stats, err := GetPricingGroupUserStats()
	require.NoError(t, err)
	assert.Equal(t, PricingGroupUserStats{BoundUsers: 2, SpreadUsers: 1}, stats["vip"], "同一分组的多个用户必须聚成一行")
	assert.Equal(t, PricingGroupUserStats{BoundUsers: 1}, stats["std"])

	counts, err := GetPricingGroupCounts()
	require.NoError(t, err)
	assert.Equal(t, []int{channel.Id}, counts["vip"].ChannelIDs)
	assert.Equal(t, 1, counts["vip"].ChannelCount)
	assert.Equal(t, 2, counts["vip"].ModelCount)
	assert.Zero(t, counts["std"].ChannelCount)

	// 直接改库、不走写路径：缓存继续供给旧值。
	require.NoError(t, db.Create(&UserPricingGroup{UserId: users[0].Id, GroupName: "std", Visible: true}).Error)
	require.NoError(t, db.Model(&Channel{}).Where("id = ?", channel.Id).
		Updates(map[string]any{"group": "vip,std", "models": "m1,m2,m3"}).Error)
	stats, err = GetPricingGroupUserStats()
	require.NoError(t, err)
	assert.Equal(t, PricingGroupUserStats{BoundUsers: 1}, stats["std"])
	counts, err = GetPricingGroupCounts()
	require.NoError(t, err)
	assert.Equal(t, 2, counts["vip"].ModelCount)

	// 授权写入后的全量失效：两张统计都重算。
	InvalidatePricingGroupCaches()
	stats, err = GetPricingGroupUserStats()
	require.NoError(t, err)
	assert.Equal(t, PricingGroupUserStats{BoundUsers: 2}, stats["std"])
	counts, err = GetPricingGroupCounts()
	require.NoError(t, err)
	assert.Equal(t, 3, counts["vip"].ModelCount)
	assert.Equal(t, []int{channel.Id}, counts["std"].ChannelIDs)

	// 渠道变更只广播路由失效，渠道/模型数必须跟着刷新。
	require.NoError(t, db.Model(&Channel{}).Where("id = ?", channel.Id).
		Updates(map[string]any{"group": "std", "models": "m4"}).Error)
	InvalidateV4RoutingCaches()
	counts, err = GetPricingGroupCounts()
	require.NoError(t, err)
	assert.Zero(t, counts["vip"].ChannelCount)
	assert.Equal(t, []int{channel.Id}, counts["std"].ChannelIDs)
	assert.Equal(t, 1, counts["std"].ModelCount)
}
