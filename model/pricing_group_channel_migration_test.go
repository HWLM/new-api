package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestPricingGroupChannelsFollowChannelConfiguration(t *testing.T) {
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	previousDB, previousCache := DB, common.MemoryCacheEnabled
	previousType := common.MainDatabaseType()
	DB, common.MemoryCacheEnabled = db, false
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	InvalidatePricingGroupCaches()
	t.Cleanup(func() {
		DB, common.MemoryCacheEnabled = previousDB, previousCache
		common.SetMainDatabaseType(previousType)
		InvalidatePricingGroupCaches()
		require.NoError(t, sqlDB.Close())
	})
	require.NoError(t, db.AutoMigrate(&PricingGroup{}, &Channel{}, &Ability{}, &Option{}))
	group := PricingGroup{Name: "az_100%", Status: PricingGroupStatusEnabled, DefaultRatio: 1}
	require.NoError(t, db.Create(&group).Error)
	require.NoError(t, db.Exec("ALTER TABLE pricing_groups ADD COLUMN bindings_configured integer").Error)
	require.NoError(t, db.Model(&group).UpdateColumn("bindings_configured", 1).Error)
	channels := []Channel{
		{Name: "first", Group: group.Name, Models: "model-a", Status: common.ChannelStatusEnabled},
		{Name: "second", Group: "other," + group.Name, Models: "model-b", Status: common.ChannelStatusEnabled},
		{Name: "disabled", Group: group.Name, Models: "model-c", Status: common.ChannelStatusManuallyDisabled},
		{Name: "no-models", Group: group.Name, Status: common.ChannelStatusEnabled},
		{Name: "old-binding", Group: "other", Models: "model-d", Status: common.ChannelStatusEnabled},
		{Name: "similar-name", Group: "azX1000", Models: "model-e", Status: common.ChannelStatusEnabled},
	}
	require.NoError(t, db.Create(&channels).Error)
	for i := range channels {
		require.NoError(t, channels[i].AddAbilities(db))
	}
	require.NoError(t, db.Create(&[]Ability{
		{Group: group.Name, ChannelId: channels[0].Id, Source: "pricing_member"},
		{Group: group.Name, ChannelId: channels[4].Id, Model: "model-d", Enabled: true, Source: "pricing_bound"},
	}).Error)

	configured, err := ListPricingGroupChannels(group.Name)
	require.NoError(t, err)
	require.Len(t, configured, 4)
	assert.Equal(t, channels[0].Id, configured[0].Id)
	assert.Equal(t, channels[1].Id, configured[1].Id)
	assert.Equal(t, common.ChannelStatusManuallyDisabled, configured[2].Status)
	assert.Equal(t, channels[3].Id, configured[3].Id)
	counts, err := GetPricingGroupCounts()
	require.NoError(t, err)
	assert.Equal(t, []int{channels[0].Id, channels[1].Id, channels[2].Id, channels[3].Id}, counts[group.Name].ChannelIDs)
	assert.Equal(t, 4, counts[group.Name].ChannelCount)
	assert.Equal(t, 3, counts[group.Name].ModelCount)
	assert.ElementsMatch(t, []string{"model-a", "model-b"}, GetRoutablePricingGroupModels(group.Name))

	for _, useCache := range []bool{false, true} {
		common.MemoryCacheEnabled = useCache
		if useCache {
			InitChannelCache()
		}
		route, err := GetRoutingChannel(true, group.Name, "model-b", 0, "")
		require.NoError(t, err)
		require.NotNil(t, route)
		assert.Equal(t, channels[1].Id, route.Id)
		assert.False(t, IsChannelEnabledForGroupModel(group.Name, "model-c", channels[2].Id, true))
		assert.False(t, IsChannelEnabledForGroupModel(group.Name, "model-d", channels[4].Id, true))
	}
	common.MemoryCacheEnabled = false

	channels[1].Group = "other"
	require.NoError(t, channels[1].Update())
	channels[4].Group = "other," + group.Name
	require.NoError(t, channels[4].Update())
	counts, err = GetPricingGroupCounts()
	require.NoError(t, err)
	assert.Equal(t, []int{channels[0].Id, channels[2].Id, channels[3].Id, channels[4].Id}, counts[group.Name].ChannelIDs)
	assert.ElementsMatch(t, []string{"model-a", "model-d"}, GetRoutablePricingGroupModels(group.Name))

	// Pricing edits keep the model set derived from channel configuration.
	require.NoError(t, db.AutoMigrate(&UserPricingGroup{}))
	group.DefaultRatio = 2
	require.NoError(t, UpdatePricingGroup(&group))
	assert.ElementsMatch(t, []string{"model-a", "model-d"}, GetRoutablePricingGroupModels(group.Name))

	group.Name = "renamed-az"
	require.ErrorContains(t, UpdatePricingGroup(&group), "仍被渠道引用")
}
