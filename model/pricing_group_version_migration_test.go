package model

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMigrateUserPricingGroupVersionsKeepsClearedGrants(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	const cleared, alreadyUpdated, untouched = 301, 302, 303
	require.NoError(t, db.AutoMigrate(&Option{}))
	require.NoError(t, db.Exec("CREATE TABLE user_pricing_group_versions (user_id INTEGER PRIMARY KEY, version BIGINT)").Error)
	require.NoError(t, db.Create(&[]User{
		{Id: cleared, Username: "legacy-empty", AffCode: "legacy-empty"},
		{Id: alreadyUpdated, Username: "current-version", AffCode: "current-version", PricingGroupVersion: 9},
		{Id: untouched, Username: "untouched", AffCode: "untouched"},
	}).Error)
	require.NoError(t, db.Exec("INSERT INTO user_pricing_group_versions (user_id, version) VALUES (?, ?), (?, ?)",
		cleared, 4, alreadyUpdated, 7).Error)

	require.NoError(t, migrateUserPricingGroupVersions(db))
	for id, want := range map[int]int64{cleared: 4, alreadyUpdated: 9, untouched: 0} {
		version, err := GetUserPricingGroupVersion(id)
		require.NoError(t, err)
		assert.Equal(t, want, version)
	}
	inserted, err := BatchInsertUserPricingGroups([]UserPricingGroup{
		{UserId: cleared, GroupName: "legacy", Visible: true},
		{UserId: untouched, GroupName: "legacy", Visible: true},
	})
	require.NoError(t, err)
	assert.Equal(t, 1, inserted)
	rows, _, err := GetUserPricingGroupsForEdit(cleared)
	require.NoError(t, err)
	assert.Empty(t, rows)

	require.ErrorIs(t, SaveUserPricingGroups(cleared, nil, 0), ErrPricingGroupVersionConflict)
	require.NoError(t, SaveUserPricingGroups(cleared, nil, 4))
	require.NoError(t, migrateUserPricingGroupVersions(db))
	version, err := GetUserPricingGroupVersion(cleared)
	require.NoError(t, err)
	assert.EqualValues(t, 5, version)
}
