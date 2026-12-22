package model

import (
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestV4RoutingCacheSharesCandidatesAndInvalidatesChanges(t *testing.T) {
	db := setupChannelCacheTestDB(t)
	require.NoError(t, db.AutoMigrate(&PricingGroup{}))
	InvalidatePricingGroupCaches()
	t.Cleanup(InvalidatePricingGroupCaches)
	group := PricingGroup{Name: "route-cache", Status: PricingGroupStatusEnabled}
	require.NoError(t, db.Create(&group).Error)
	channel := Channel{Id: 991, Group: group.Name, Models: "route-model", Key: "test-key", Status: common.ChannelStatusEnabled}
	require.NoError(t, channel.Insert())
	InitChannelCache()
	route, err := GetRoutingChannel(true, group.Name, "route-model", 0, "")
	require.NoError(t, err)
	require.NotNil(t, route)
	assert.Equal(t, channel.Key, route.Key)
	var queries atomic.Int64
	const callback = "test:routing_cache_query_count"
	require.NoError(t, db.Callback().Query().After("gorm:query").Register(callback, func(*gorm.DB) { queries.Add(1) }))
	t.Cleanup(func() { require.NoError(t, db.Callback().Query().Remove(callback)) })
	assert.True(t, IsChannelEnabledForGroupModel(group.Name, "route-model", channel.Id, true))
	route, err = GetRoutingChannel(true, group.Name, "route-model", 0, "")
	require.NoError(t, err)
	require.NotNil(t, route)
	assert.Zero(t, queries.Load())
	require.NoError(t, UpdateAbilityStatus(channel.Id, false))
	assert.False(t, IsChannelEnabledForGroupModel(group.Name, "route-model", channel.Id, true))
	require.NoError(t, UpdateAbilityStatus(channel.Id, true))
	assert.True(t, IsChannelEnabledForGroupModel(group.Name, "route-model", channel.Id, true))
	require.NoError(t, db.Model(&group).Update("status", PricingGroupStatusDisabled).Error)
	InvalidatePricingGroupCaches()
	route, err = GetRoutingChannel(true, group.Name, "route-model", 0, "")
	require.NoError(t, err)
	assert.Nil(t, route)
}

func TestV4RoutingCacheRejectsDisabledMultiKey(t *testing.T) {
	db := setupChannelCacheTestDB(t)
	require.NoError(t, db.AutoMigrate(&PricingGroup{}))
	group := PricingGroup{Name: "multi-route", Status: PricingGroupStatusEnabled}
	require.NoError(t, db.Create(&group).Error)
	channel := Channel{Id: 992, Group: group.Name, Models: "multi-model", Key: "bad-key\ngood-key", Status: common.ChannelStatusEnabled,
		ChannelInfo: ChannelInfo{IsMultiKey: true, MultiKeyMode: constant.MultiKeyModePolling}}
	require.NoError(t, channel.Insert())
	InitChannelCache()
	t.Cleanup(InvalidatePricingGroupCaches)
	_, err := GetRoutingChannel(true, group.Name, "multi-model", 0, "")
	require.NoError(t, err)
	require.True(t, UpdateChannelStatus(channel.Id, "bad-key", common.ChannelStatusAutoDisabled, "test"))
	route, err := GetRoutingChannel(true, group.Name, "multi-model", 0, "")
	require.NoError(t, err)
	require.NotNil(t, route)
	key, _, keyErr := route.GetNextEnabledKey()
	require.Nil(t, keyErr)
	assert.Equal(t, "good-key", key)
}

func BenchmarkV4RoutingCandidates(b *testing.B) {
	previousMemory := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	b.Cleanup(func() { common.MemoryCacheEnabled = previousMemory; InvalidatePricingGroupCaches() })
	group := PricingGroup{Name: "benchmark-v4-routing", Status: PricingGroupStatusEnabled}
	require.NoError(b, DB.Create(&group).Error)
	channel := Channel{Name: "benchmark-route", Group: group.Name, Models: "benchmark-model", Status: common.ChannelStatusEnabled}
	require.NoError(b, channel.Insert())
	b.Cleanup(func() {
		require.NoError(b, DB.Where("channel_id = ?", channel.Id).Delete(&Ability{}).Error)
		require.NoError(b, DB.Delete(&channel).Error)
		require.NoError(b, DB.Delete(&group).Error)
	})
	for _, cached := range []bool{false, true} {
		name := "database"
		if cached {
			name = "cached"
		}
		b.Run(name, func(b *testing.B) {
			common.MemoryCacheEnabled = cached
			_, err := GetRoutingChannel(true, group.Name, channel.Models, 0, "")
			require.NoError(b, err)
			var queries atomic.Int64
			const callback = "benchmark:routing_sql"
			require.NoError(b, DB.Callback().Query().After("gorm:query").Register(callback, func(*gorm.DB) { queries.Add(1) }))
			b.Cleanup(func() { require.NoError(b, DB.Callback().Query().Remove(callback)) })
			b.ResetTimer()
			b.RunParallel(func(pb *testing.PB) {
				for pb.Next() {
					route, err := GetRoutingChannel(true, group.Name, channel.Models, 0, "")
					if err != nil || route == nil {
						b.Errorf("route unavailable: %v", err)
						return
					}
					if !IsChannelEnabledForGroupModel(group.Name, channel.Models, channel.Id, true) {
						b.Error("route validation failed")
						return
					}
				}
			})
			b.StopTimer()
			b.ReportMetric(float64(queries.Load())/float64(b.N), "sql/op")
		})
	}
}
