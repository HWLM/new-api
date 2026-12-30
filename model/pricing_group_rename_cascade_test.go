package model

import (
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func setupPricingGroupRenameTestDB(t *testing.T) *gorm.DB {
	t.Helper()
	previousDB, previousCache := DB, common.MemoryCacheEnabled
	previousType := common.MainDatabaseType()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	DB, common.MemoryCacheEnabled = db, false
	common.SetMainDatabaseType(common.DatabaseTypeSQLite)
	require.NoError(t, db.AutoMigrate(
		&User{}, &PricingGroup{}, &UserPricingGroup{},
		&Channel{}, &Ability{}, &Token{}, &Option{},
	))
	InvalidatePricingGroupCaches()
	t.Cleanup(func() {
		DB, common.MemoryCacheEnabled = previousDB, previousCache
		common.SetMainDatabaseType(previousType)
		InvalidatePricingGroupCaches()
		require.NoError(t, sqlDB.Close())
	})
	return db
}

func setPricingGroupRenameV4Read(t *testing.T, enabled bool) {
	t.Helper()
	previous := pricing_group_setting.IsPricingGroupV2ReadEnabled()
	pricing_group_setting.SetPricingGroupV2ReadEnabled(enabled)
	t.Cleanup(func() { pricing_group_setting.SetPricingGroupV2ReadEnabled(previous) })
}

func TestPricingGroupRenameMigratesChannelsAbilitiesAndDisabledTokens(t *testing.T) {
	db := setupPricingGroupRenameTestDB(t)
	setPricingGroupRenameV4Read(t, false)

	group := PricingGroup{Name: "rename-old", DefaultRatio: 1, Status: PricingGroupStatusEnabled, UserSelectable: true}
	require.NoError(t, db.Create(&group).Error)

	channels := []Channel{
		{Name: "primary", Group: "rename-old", Models: "m1", Status: common.ChannelStatusEnabled},
		{Name: "multi-disabled", Group: "other,rename-old", Models: "m2", Status: common.ChannelStatusManuallyDisabled},
		{Name: "similar", Group: "rename-old-suffix", Models: "m1", Status: common.ChannelStatusEnabled},
	}
	require.NoError(t, db.Create(&channels).Error)
	for i := range channels {
		require.NoError(t, channels[i].AddAbilities(db))
	}
	priority := int64(9)
	tag := "legacy-tag"
	require.NoError(t, db.Create(&Ability{
		Group: "rename-old", Model: "m3", ChannelId: channels[0].Id,
		Enabled: false, Priority: &priority, Tag: &tag, Source: "legacy-binding",
	}).Error)
	require.NoError(t, db.Create(&Ability{
		Group: "rename-new", Model: "m1", ChannelId: channels[0].Id,
		Enabled: false, Source: "existing-target",
	}).Error)

	user := User{Username: "rename-token-user", AffCode: "rename-token-aff", Group: "user-default", Role: common.RoleCommonUser}
	require.NoError(t, db.Create(&user).Error)
	tokens := []Token{
		{UserId: user.Id, Name: "disabled-explicit", Key: "rename-token-disabled", Status: common.TokenStatusDisabled, Group: "rename-old,other", FixedPricingGroups: true},
		{UserId: user.Id, Name: "soft-deleted", Key: "rename-token-deleted", Status: common.TokenStatusEnabled, Group: "rename-old", FixedPricingGroups: true},
		{UserId: user.Id, Name: "unrelated", Key: "rename-token-other", Status: common.TokenStatusEnabled, Group: "other", FixedPricingGroups: true},
	}
	require.NoError(t, db.Create(&tokens).Error)
	require.NoError(t, db.Delete(&tokens[1]).Error)

	group.Name = "rename-new"
	report, err := UpdatePricingGroupWithReport(&group)
	require.NoError(t, err)
	require.NotNil(t, report)
	assert.True(t, report.Renamed)
	assert.Equal(t, "rename-old", report.OldName)
	assert.Equal(t, "rename-new", report.NewName)
	assert.Equal(t, 2, report.ChannelCount)
	assert.Equal(t, 1, report.TokenCount)

	var storedChannels []Channel
	require.NoError(t, db.Order("id ASC").Find(&storedChannels).Error)
	assert.Equal(t, "rename-new", storedChannels[0].Group)
	assert.Equal(t, "other,rename-new", storedChannels[1].Group)
	assert.Equal(t, "rename-old-suffix", storedChannels[2].Group)

	var abilities []Ability
	require.NoError(t, db.Where(commonGroupCol+" = ?", "rename-new").Order("channel_id, model").Find(&abilities).Error)
	byKey := make(map[string]Ability, len(abilities))
	for _, ability := range abilities {
		byKey[ability.Model+"@"+strconv.Itoa(ability.ChannelId)] = ability
	}
	migrated, ok := byKey["m3@"+strconv.Itoa(channels[0].Id)]
	require.True(t, ok)
	assert.Equal(t, "legacy-binding", migrated.Source)
	assert.False(t, migrated.Enabled)
	require.NotNil(t, migrated.Priority)
	assert.Equal(t, priority, *migrated.Priority)
	require.NotNil(t, migrated.Tag)
	assert.Equal(t, tag, *migrated.Tag)
	existingTarget, ok := byKey["m1@"+strconv.Itoa(channels[0].Id)]
	require.True(t, ok)
	assert.Equal(t, "existing-target", existingTarget.Source, "an existing target ability wins over the old duplicate")
	disabledAbility, ok := byKey["m2@"+strconv.Itoa(channels[1].Id)]
	require.True(t, ok)
	assert.False(t, disabledAbility.Enabled, "disabled channel ability stays disabled")

	var oldAbilityCount int64
	require.NoError(t, db.Model(&Ability{}).Where(commonGroupCol+" = ?", "rename-old").Count(&oldAbilityCount).Error)
	assert.Zero(t, oldAbilityCount)

	var storedTokens []Token
	require.NoError(t, db.Unscoped().Order("id ASC").Find(&storedTokens).Error)
	assert.Equal(t, "rename-new,other", storedTokens[0].Group)
	assert.Equal(t, "rename-old", storedTokens[1].Group, "soft-deleted tokens are outside the rename")
	assert.Equal(t, "other", storedTokens[2].Group)

	var storedGroup PricingGroup
	require.NoError(t, db.First(&storedGroup, group.Id).Error)
	assert.Equal(t, "rename-new", storedGroup.Name)
}

func TestPricingGroupRenamePreservesLegacyTokenPlaceholders(t *testing.T) {
	db := setupPricingGroupRenameTestDB(t)
	setPricingGroupRenameV4Read(t, false)

	require.NoError(t, db.Create(&PricingGroup{Name: "legacy-old", DefaultRatio: 1, Status: PricingGroupStatusEnabled}).Error)
	userA := User{Username: "legacy-user-a", AffCode: "legacy-user-a-aff", Group: "user-a", Role: common.RoleCommonUser}
	userB := User{Username: "legacy-user-b", AffCode: "legacy-user-b-aff", Group: "legacy-old", Role: common.RoleCommonUser}
	require.NoError(t, db.Create(&userA).Error)
	require.NoError(t, db.Create(&userB).Error)

	placeholderA := "user-a"
	placeholderOld := "legacy-old"
	candidatesA := "legacy-old,legacy-new,other"
	candidatesOldPlaceholder := "legacy-old,other"
	tokens := []Token{
		{
			UserId: userA.Id, Name: "explicit-and-placeholder", Key: "legacy-token-1",
			Status: common.TokenStatusEnabled, Group: "legacy-old,user-a",
			LegacyGroupCandidates: &candidatesA, LegacyGroupPlaceholder: &placeholderA,
		},
		{
			UserId: userA.Id, Name: "old-placeholder", Key: "legacy-token-2",
			Status: common.TokenStatusEnabled, Group: "legacy-old,user-a",
			LegacyGroupCandidates: &candidatesOldPlaceholder, LegacyGroupPlaceholder: &placeholderOld,
		},
		{
			UserId: userB.Id, Name: "current-user-group-placeholder", Key: "legacy-token-3",
			Status: common.TokenStatusEnabled, Group: "legacy-old",
		},
		{
			UserId: userB.Id, Name: "disabled-fixed", Key: "legacy-token-4",
			Status: common.TokenStatusDisabled, Group: "legacy-old,other", FixedPricingGroups: true,
		},
	}
	require.NoError(t, db.Create(&tokens).Error)

	oldGroup := PricingGroup{Name: "legacy-old", DefaultRatio: 1, Status: PricingGroupStatusEnabled}
	require.NoError(t, db.First(&oldGroup, "name = ?", "legacy-old").Error)
	oldGroup.Name = "legacy-new"
	report, err := UpdatePricingGroupWithReport(&oldGroup)
	require.NoError(t, err)
	require.NotNil(t, report)
	assert.Equal(t, 3, report.TokenCount)

	var stored []Token
	require.NoError(t, db.Order("id ASC").Find(&stored).Error)
	assert.Equal(t, "legacy-new,user-a", stored[0].Group)
	require.NotNil(t, stored[0].LegacyGroupCandidates)
	assert.Equal(t, "legacy-new,other", *stored[0].LegacyGroupCandidates)
	assert.Equal(t, "legacy-old,user-a", stored[1].Group, "the old user-group placeholder stays in group")
	require.NotNil(t, stored[1].LegacyGroupCandidates)
	assert.Equal(t, "legacy-new,other", *stored[1].LegacyGroupCandidates)
	require.NotNil(t, stored[1].LegacyGroupPlaceholder)
	assert.Equal(t, "legacy-old", *stored[1].LegacyGroupPlaceholder)
	assert.Equal(t, "legacy-old", stored[2].Group, "a current user-group placeholder must not be renamed")
	assert.Equal(t, "legacy-new,other", stored[3].Group)
}

func TestPricingGroupRenameMigratesTemplatesAndRateLimit(t *testing.T) {
	db := setupPricingGroupRenameTestDB(t)
	setPricingGroupRenameV4Read(t, false)
	previousRateLimit := setting.ModelRequestRateLimitGroup2JSONString()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateModelRequestRateLimitGroupByJSONString(previousRateLimit))
	})

	require.NoError(t, db.Create(&PricingGroup{Name: "options-old", DefaultRatio: 1, Status: PricingGroupStatusEnabled}).Error)
	templates := map[string][]string{
		"vip":  {"options-old", "other"},
		"svip": {"other", "options-new", "options-old"},
		"keep": {"other"},
	}
	value, err := common.Marshal(templates)
	require.NoError(t, err)
	require.NoError(t, db.Create(&Option{Key: pricingGroupTemplatesOptionKey, Value: string(value)}).Error)
	rateLimits := `{"options-old":[5,100],"options-new":[1,20],"other":[2,30]}`
	require.NoError(t, db.Create(&Option{Key: modelRequestRateLimitGroupOptionKey, Value: rateLimits}).Error)
	require.NoError(t, setting.UpdateModelRequestRateLimitGroupByJSONString(rateLimits))
	rateUsers := []User{
		{
			Username: "rate-limit-both", AffCode: "rate-limit-both-aff", Role: common.RoleCommonUser,
			GroupRateLimits: `{"options-old":{"limit":5,"fallback":false},"options-new":{"limit":1,"fallback":true},"other":{"limit":2}}`,
		},
		{
			Username: "rate-limit-old-only", AffCode: "rate-limit-old-only-aff", Role: common.RoleCommonUser,
			GroupRateLimits: `{"options-old":{"limit":4,"fallback":false}}`,
		},
	}
	require.NoError(t, db.Create(&rateUsers).Error)

	group, err := GetPricingGroupByName("options-old")
	require.NoError(t, err)
	group.Name = "options-new"
	report, err := UpdatePricingGroupWithReport(group)
	require.NoError(t, err)
	assert.True(t, report.TemplateChanged)
	assert.True(t, report.RateLimitOptionChanged)
	assert.Equal(t, 2, report.GroupRateLimitUserCount)

	var stored Option
	require.NoError(t, db.Where(&Option{Key: pricingGroupTemplatesOptionKey}).First(&stored).Error)
	gotTemplates := make(map[string][]string)
	require.NoError(t, common.UnmarshalJsonStr(stored.Value, &gotTemplates))
	assert.Equal(t, []string{"options-new", "other"}, gotTemplates["vip"])
	assert.Equal(t, []string{"other", "options-new"}, gotTemplates["svip"])
	assert.Equal(t, []string{"other"}, gotTemplates["keep"])

	stored = Option{}
	require.NoError(t, db.Where(&Option{Key: modelRequestRateLimitGroupOptionKey}).First(&stored).Error)
	gotLimits := make(map[string][2]int)
	require.NoError(t, common.UnmarshalJsonStr(stored.Value, &gotLimits))
	assert.Equal(t, map[string][2]int{"options-new": {1, 20}, "other": {2, 30}}, gotLimits)
	total, success, found := setting.GetGroupRateLimit("options-new")
	assert.True(t, found)
	assert.Equal(t, 1, total)
	assert.Equal(t, 20, success)
	_, _, found = setting.GetGroupRateLimit("options-old")
	assert.False(t, found)

	type groupRateLimit struct {
		Limit    int   `json:"limit"`
		Fallback *bool `json:"fallback"`
	}
	var storedUsers []User
	require.NoError(t, db.Where("id IN ?", []int{rateUsers[0].Id, rateUsers[1].Id}).Order("id ASC").Find(&storedUsers).Error)
	require.Len(t, storedUsers, 2)
	both := make(map[string]groupRateLimit)
	require.NoError(t, common.UnmarshalJsonStr(storedUsers[0].GroupRateLimits, &both))
	assert.NotContains(t, both, "options-old")
	assert.Equal(t, 1, both["options-new"].Limit)
	require.NotNil(t, both["options-new"].Fallback)
	assert.True(t, *both["options-new"].Fallback)
	assert.Equal(t, 2, both["other"].Limit)
	oldOnly := make(map[string]groupRateLimit)
	require.NoError(t, common.UnmarshalJsonStr(storedUsers[1].GroupRateLimits, &oldOnly))
	assert.NotContains(t, oldOnly, "options-old")
	assert.Equal(t, 4, oldOnly["options-new"].Limit)
	require.NotNil(t, oldOnly["options-new"].Fallback)
	assert.False(t, *oldOnly["options-new"].Fallback)
}

func TestPricingGroupRenameRejectsChannelGroupListOverflow(t *testing.T) {
	db := setupPricingGroupRenameTestDB(t)
	setPricingGroupRenameV4Read(t, false)
	require.NoError(t, db.Create(&PricingGroup{Name: "old", DefaultRatio: 1, Status: PricingGroupStatusEnabled}).Error)
	extraGroup := strings.Repeat("x", 60)
	channel := Channel{Name: "too-many-groups", Group: extraGroup + ",old", Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(&channel).Error)

	group, err := GetPricingGroupByName("old")
	require.NoError(t, err)
	group.Name = strings.Repeat("n", 64)
	report, err := UpdatePricingGroupWithReport(group)
	assert.Nil(t, report)
	var tooLong *PricingGroupRenameChannelTooLongError
	require.ErrorAs(t, err, &tooLong)
	assert.Equal(t, channel.Id, tooLong.ChannelID)
	assert.Equal(t, "too-many-groups", tooLong.ChannelName)
	assert.Equal(t, 64, tooLong.MaxLength)

	var stored PricingGroup
	require.NoError(t, db.First(&stored, group.Id).Error)
	assert.Equal(t, "old", stored.Name)
	var storedChannel Channel
	require.NoError(t, db.First(&storedChannel, channel.Id).Error)
	assert.Equal(t, extraGroup+",old", storedChannel.Group)
}

func TestPricingGroupRenameFindsChannelGroupWithWhitespace(t *testing.T) {
	db := setupPricingGroupRenameTestDB(t)
	setPricingGroupRenameV4Read(t, false)
	require.NoError(t, db.Create(&PricingGroup{Name: "spaced-old", DefaultRatio: 1, Status: PricingGroupStatusEnabled}).Error)
	channel := Channel{Name: "spaced-channel", Group: "other, spaced-old", Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(&channel).Error)

	group, err := GetPricingGroupByName("spaced-old")
	require.NoError(t, err)
	group.Name = "spaced-new"
	report, err := UpdatePricingGroupWithReport(group)
	require.NoError(t, err)
	assert.Equal(t, 1, report.ChannelCount)

	var stored Channel
	require.NoError(t, db.First(&stored, channel.Id).Error)
	assert.Equal(t, "other,spaced-new", stored.Group)
}

func TestPricingGroupRenameRollsBackAllReferencesOnFailure(t *testing.T) {
	db := setupPricingGroupRenameTestDB(t)
	setPricingGroupRenameV4Read(t, false)
	previousRateLimit := setting.ModelRequestRateLimitGroup2JSONString()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateModelRequestRateLimitGroupByJSONString(previousRateLimit))
	})

	require.NoError(t, db.Create(&[]PricingGroup{
		{Name: "rollback-old", DefaultRatio: 1, Status: PricingGroupStatusEnabled},
		{Name: "rollback-new", DefaultRatio: 1, Status: PricingGroupStatusEnabled},
	}).Error)
	user := User{
		Username: "rollback-user", AffCode: "rollback-user-aff", Group: "default", Role: common.RoleCommonUser,
		GroupRateLimits: `{"rollback-old":{"limit":4,"fallback":false}}`,
	}
	require.NoError(t, db.Create(&user).Error)
	require.NoError(t, db.Create(&UserPricingGroup{UserId: user.Id, GroupName: "rollback-old", Visible: true}).Error)

	channel := Channel{Name: "rollback-channel", Group: "rollback-old", Models: "m1", Status: common.ChannelStatusEnabled}
	require.NoError(t, db.Create(&channel).Error)
	require.NoError(t, channel.AddAbilities(db))
	token := Token{
		UserId: user.Id, Name: "rollback-token", Key: "rollback-token-key", Status: common.TokenStatusEnabled,
		Group: "rollback-old", FixedPricingGroups: true,
	}
	require.NoError(t, db.Create(&token).Error)
	templateValue, err := common.Marshal(map[string][]string{"vip": {"rollback-old"}})
	require.NoError(t, err)
	require.NoError(t, db.Create(&Option{Key: pricingGroupTemplatesOptionKey, Value: string(templateValue)}).Error)
	rateLimitValue := `{"rollback-old":[3,40]}`
	require.NoError(t, db.Create(&Option{Key: modelRequestRateLimitGroupOptionKey, Value: rateLimitValue}).Error)
	require.NoError(t, setting.UpdateModelRequestRateLimitGroupByJSONString(rateLimitValue))

	group, err := GetPricingGroupByName("rollback-old")
	require.NoError(t, err)
	group.Name = "rollback-new"
	report, err := UpdatePricingGroupWithReport(group)
	require.Error(t, err)
	assert.Nil(t, report)

	var storedGroup PricingGroup
	require.NoError(t, db.First(&storedGroup, group.Id).Error)
	assert.Equal(t, "rollback-old", storedGroup.Name)
	var storedChannel Channel
	require.NoError(t, db.First(&storedChannel, channel.Id).Error)
	assert.Equal(t, "rollback-old", storedChannel.Group)
	var abilityCount int64
	require.NoError(t, db.Model(&Ability{}).Where(commonGroupCol+" = ?", "rollback-old").Count(&abilityCount).Error)
	assert.EqualValues(t, 1, abilityCount)
	var storedToken Token
	require.NoError(t, db.First(&storedToken, token.Id).Error)
	assert.Equal(t, "rollback-old", storedToken.Group)
	var storedGrant UserPricingGroup
	require.NoError(t, db.Where("user_id = ?", user.Id).First(&storedGrant).Error)
	assert.Equal(t, "rollback-old", storedGrant.GroupName)
	var storedUser User
	require.NoError(t, db.First(&storedUser, user.Id).Error)
	groupRateLimits := make(map[string]map[string]any)
	require.NoError(t, common.UnmarshalJsonStr(storedUser.GroupRateLimits, &groupRateLimits))
	assert.Contains(t, groupRateLimits, "rollback-old")
	assert.NotContains(t, groupRateLimits, "rollback-new")

	var templateOption Option
	require.NoError(t, db.Where(&Option{Key: pricingGroupTemplatesOptionKey}).First(&templateOption).Error)
	gotTemplates := make(map[string][]string)
	require.NoError(t, common.UnmarshalJsonStr(templateOption.Value, &gotTemplates))
	assert.Equal(t, []string{"rollback-old"}, gotTemplates["vip"])
	var limitOption Option
	require.NoError(t, db.Where(&Option{Key: modelRequestRateLimitGroupOptionKey}).First(&limitOption).Error)
	gotLimits := make(map[string][2]int)
	require.NoError(t, common.UnmarshalJsonStr(limitOption.Value, &gotLimits))
	assert.Equal(t, [2]int{3, 40}, gotLimits["rollback-old"])
	_, _, found := setting.GetGroupRateLimit("rollback-old")
	assert.True(t, found)
}

func TestChannelUpdateDoesNotOverwriteRenamedGroup(t *testing.T) {
	db := setupPricingGroupRenameTestDB(t)
	setPricingGroupRenameV4Read(t, true)
	require.NoError(t, db.Create(&[]PricingGroup{
		{Name: "channel-new", DefaultRatio: 1, Status: PricingGroupStatusEnabled},
		{Name: "channel-third", DefaultRatio: 1, Status: PricingGroupStatusEnabled},
	}).Error)
	channel := Channel{Name: "baseline-channel", Group: "channel-new", Models: "m1", Status: common.ChannelStatusEnabled}
	require.NoError(t, channel.Insert())

	baseline := "channel-old"
	stale := channel
	stale.Name = "saved-other-fields"
	stale.Group = "channel-old"
	require.NoError(t, stale.UpdateWithGroupBaseline(true, &baseline))
	var stored Channel
	require.NoError(t, db.First(&stored, channel.Id).Error)
	assert.Equal(t, "saved-other-fields", stored.Name)
	assert.Equal(t, "channel-new", stored.Group)

	stale = stored
	stale.Name = "must-not-save"
	stale.Group = "channel-third"
	err := stale.UpdateWithGroupBaseline(true, &baseline)
	require.ErrorIs(t, err, ErrChannelGroupConflict)
	require.NoError(t, db.First(&stored, channel.Id).Error)
	assert.Equal(t, "saved-other-fields", stored.Name)
	assert.Equal(t, "channel-new", stored.Group)

	stale = stored
	stale.Name = "must-not-save-old-name"
	stale.Group = "channel-old"
	err = stale.UpdateWithGroupBaseline(true, nil)
	var notFound *PricingGroupNotFoundError
	require.ErrorAs(t, err, &notFound)
	assert.Equal(t, "channel-old", notFound.GroupName)
	require.NoError(t, db.First(&stored, channel.Id).Error)
	assert.Equal(t, "saved-other-fields", stored.Name)
	assert.Equal(t, "channel-new", stored.Group)
}

func TestTokenUpdateDoesNotOverwriteRenamedGroup(t *testing.T) {
	db := setupPricingGroupRenameTestDB(t)
	setPricingGroupRenameV4Read(t, true)
	require.NoError(t, db.Create(&[]PricingGroup{
		{Name: "token-new", DefaultRatio: 1, Status: PricingGroupStatusEnabled},
		{Name: "token-third", DefaultRatio: 1, Status: PricingGroupStatusEnabled},
	}).Error)
	user := User{Username: "guarded-token-user", AffCode: "guarded-token-user-aff", Group: "default", Role: common.RoleCommonUser}
	require.NoError(t, db.Create(&user).Error)
	token := Token{
		UserId: user.Id, Name: "guarded-token", Key: "guarded-token-key", Status: common.TokenStatusEnabled,
		Group: "token-new", FixedPricingGroups: true,
	}
	require.NoError(t, token.Insert())

	stale := token
	stale.Name = "saved-other-fields"
	stale.Group = "token-old"
	require.NoError(t, stale.UpdateWithGroupBaseline(false, "token-old"))
	var stored Token
	require.NoError(t, db.First(&stored, token.Id).Error)
	assert.Equal(t, "saved-other-fields", stored.Name)
	assert.Equal(t, "token-new", stored.Group)

	stale = stored
	stale.Name = "must-not-save"
	stale.Group = "token-third"
	err := stale.UpdateWithGroupBaseline(true, "token-old")
	require.ErrorIs(t, err, ErrTokenGroupConflict)
	require.NoError(t, db.First(&stored, token.Id).Error)
	assert.Equal(t, "saved-other-fields", stored.Name)
	assert.Equal(t, "token-new", stored.Group)

	staleGroup := "token-old"
	staleToken := Token{
		UserId: user.Id, Name: "must-not-insert", Key: "guarded-token-old-insert",
		Status: common.TokenStatusEnabled, Group: staleGroup, FixedPricingGroups: true,
	}
	err = staleToken.Insert()
	var notFound *PricingGroupNotFoundError
	require.ErrorAs(t, err, &notFound)
	assert.Equal(t, "token-old", notFound.GroupName)
	var count int64
	require.NoError(t, db.Model(&Token{}).Where(commonKeyCol+" = ?", "guarded-token-old-insert").Count(&count).Error)
	assert.Zero(t, count)
}

func TestEditChannelByTagRejectsRenamedPricingGroup(t *testing.T) {
	db := setupPricingGroupRenameTestDB(t)
	setPricingGroupRenameV4Read(t, true)
	require.NoError(t, db.Create(&[]PricingGroup{
		{Name: "batch-new", DefaultRatio: 1, Status: PricingGroupStatusEnabled},
		{Name: "batch-third", DefaultRatio: 1, Status: PricingGroupStatusEnabled},
	}).Error)
	tag := "batch-tag"
	channel := Channel{
		Name: "batch-channel", Tag: &tag, Group: "batch-new", Models: "m1",
		Status: common.ChannelStatusEnabled,
	}
	require.NoError(t, db.Create(&channel).Error)
	require.NoError(t, channel.AddAbilities(db))

	staleGroup := "batch-old"
	err := EditChannelByTag(tag, nil, nil, nil, &staleGroup, nil, nil, nil, nil)
	var notFound *PricingGroupNotFoundError
	require.ErrorAs(t, err, &notFound)
	assert.Equal(t, "batch-old", notFound.GroupName)
	var stored Channel
	require.NoError(t, db.First(&stored, channel.Id).Error)
	assert.Equal(t, "batch-new", stored.Group, "the batch edit must not restore the renamed group")

	newGroup := "batch-third"
	require.NoError(t, EditChannelByTag(tag, nil, nil, nil, &newGroup, nil, nil, nil, nil))
	require.NoError(t, db.First(&stored, channel.Id).Error)
	assert.Equal(t, "batch-third", stored.Group)
	var abilityCount int64
	require.NoError(t, db.Model(&Ability{}).Where(commonGroupCol+" = ? AND channel_id = ?", "batch-new", channel.Id).
		Count(&abilityCount).Error)
	assert.Zero(t, abilityCount)
	require.NoError(t, db.Model(&Ability{}).Where(commonGroupCol+" = ? AND channel_id = ?", "batch-third", channel.Id).
		Count(&abilityCount).Error)
	assert.EqualValues(t, 1, abilityCount)
}

func TestPricingGroupRenameReportStaysZeroWithoutRename(t *testing.T) {
	db := setupPricingGroupRenameTestDB(t)
	setPricingGroupRenameV4Read(t, false)
	group := PricingGroup{Name: "ratio-only", DefaultRatio: 1, Status: PricingGroupStatusEnabled}
	require.NoError(t, db.Create(&group).Error)
	group.DefaultRatio = 2
	report, err := UpdatePricingGroupWithReport(&group)
	require.NoError(t, err)
	require.NotNil(t, report)
	assert.False(t, report.Renamed)
	assert.Zero(t, report.ChannelCount)
	assert.Zero(t, report.TokenCount)
	var stored PricingGroup
	require.NoError(t, db.First(&stored, group.Id).Error)
	assert.Equal(t, 2.0, stored.DefaultRatio)
}
