package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPricingGroupBoundUsersMatchVisibleGrantsForExistingUsers(t *testing.T) {
	db := setupPricingGroupCacheDB(t)
	require.NoError(t, db.Create(&[]User{
		{Id: 1, Username: "member", DisplayName: "Member", AffCode: "member"},
		{Id: 2, Username: "disabled", Status: common.UserStatusDisabled, AffCode: "disabled"},
		{Id: 3, Username: "hidden", AffCode: "hidden"},
		{Id: 4, Username: "deleted", AffCode: "deleted"},
		{Id: 5, Username: "other", AffCode: "other"},
	}).Error)
	require.NoError(t, db.Delete(&User{Id: 4}).Error)
	require.NoError(t, db.Create(&[]UserPricingGroup{
		{UserId: 2, GroupName: "vip", Visible: true, PricingMode: pricing_group_setting.PricingModeSpread},
		{UserId: 1, GroupName: "vip", Visible: true},
		{UserId: 3, GroupName: "vip", PricingMode: pricing_group_setting.PricingModeSpread},
		{UserId: 4, GroupName: "vip", Visible: true, PricingMode: pricing_group_setting.PricingModeSpread},
		{UserId: 5, GroupName: "other", Visible: true},
		{UserId: 6, GroupName: "vip", Visible: true},
	}).Error)

	users, err := ListPricingGroupBoundUsers("vip")
	require.NoError(t, err)
	assert.Equal(t, []PricingGroupBoundUser{
		{Id: 1, Username: "member", DisplayName: "Member", Status: common.UserStatusEnabled},
		{Id: 2, Username: "disabled", Status: common.UserStatusDisabled, PricingMode: pricing_group_setting.PricingModeSpread},
	}, users)

	stats, err := GetPricingGroupUserStats()
	require.NoError(t, err)
	assert.Equal(t, PricingGroupUserStats{BoundUsers: 2, SpreadUsers: 1}, stats["vip"])

	empty, err := ListPricingGroupBoundUsers("empty")
	require.NoError(t, err)
	assert.Equal(t, []PricingGroupBoundUser{}, empty)
}
