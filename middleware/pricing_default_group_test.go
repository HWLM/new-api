package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestV4BlankTokenRoutesOnlyThroughAuthorizedGroups(t *testing.T) {
	db := setupDefaultPricingGroupDB(t)
	require.NoError(t, i18n.Init())
	redisEnabled, memoryCacheEnabled := common.RedisEnabled, common.MemoryCacheEnabled
	common.RedisEnabled, common.MemoryCacheEnabled = false, false
	t.Cleanup(func() {
		common.RedisEnabled, common.MemoryCacheEnabled = redisEnabled, memoryCacheEnabled
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.Ability{}, &model.Option{}))
	require.NoError(t, db.Create(&model.User{
		Id: 73, Username: "route-test", Group: "legacy", Role: common.RoleCommonUser, Status: common.UserStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&model.Token{
		UserId: 73, Key: "regressionkey", Status: common.TokenStatusEnabled, UnlimitedQuota: true, ExpiredTime: -1,
	}).Error)
	require.NoError(t, db.Create(&[]model.PricingGroup{
		{Name: "legacy", Status: model.PricingGroupStatusEnabled},
		{Name: "granted", Status: model.PricingGroupStatusEnabled},
	}).Error)
	require.NoError(t, db.Create(&model.Channel{Id: 74, Status: common.ChannelStatusEnabled, Models: "gpt-4", Key: "test"}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "legacy", Model: "gpt-4", ChannelId: 74, Enabled: true},
		{Group: "granted", Model: "gpt-4", ChannelId: 74, Enabled: true},
	}).Error)
	engine := gin.New()
	engine.POST("/v1/chat/completions", TokenAuth(), Distribute(), func(c *gin.Context) {
		c.String(http.StatusOK, common.GetContextKeyString(c, constant.ContextKeyAutoGroup))
	})

	send := func(headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-regressionkey")
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, req)
		return recorder
	}
	assert.Equal(t, http.StatusForbidden, send().Code)
	require.NoError(t, db.Create(&model.UserPricingGroup{UserId: 73, GroupName: "granted", Visible: true}).Error)
	model.InvalidatePricingGroupCaches()
	response := send()
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "granted", response.Body.String())

	oldUsable := setting.UserUsableGroups2JSONString()
	oldVisible := ratio_setting.UserGroupVisibleGroups2JSONString()
	oldRatios := ratio_setting.GroupRatio2JSONString()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(oldUsable))
		require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(oldVisible))
		require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(oldRatios))
	})
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"granted":"Granted"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"granted":1,"legacy":1}`))
	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{"legacy":["granted"]}`))
	model.InvalidatePricingGroupCaches()

	require.NoError(t, db.Model(&model.Token{}).Where("user_id = ?", 73).
		UpdateColumn("group", "legacy").Error)
	response = send()
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "granted", response.Body.String())

	require.NoError(t, db.Model(&model.Token{}).Where("user_id = ?", 73).
		UpdateColumn("group", "legacy,revoked").Error)
	assert.Equal(t, http.StatusForbidden, send().Code)

	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"granted":"Granted","revoked":"Revoked"}`))
	require.NoError(t, ratio_setting.UpdateGroupRatioByJSONString(`{"granted":1,"legacy":1,"revoked":1}`))
	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{"legacy":["revoked","granted"]}`))
	model.InvalidatePricingGroupCaches()
	require.NoError(t, db.Model(&model.Token{}).Where("user_id = ?", 73).
		UpdateColumns(map[string]any{"group": "legacy,revoked", "legacy_group_candidates": "revoked,granted"}).Error)
	assert.Equal(t, http.StatusForbidden, send().Code)
	require.NoError(t, db.Model(&model.Token{}).Where("user_id = ?", 73).UpdateColumn("group", "legacy").Error)
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 73).UpdateColumn("group", "relabeled").Error)
	response = send()
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "granted", response.Body.String())

	require.NoError(t, db.Model(&model.Token{}).Where("user_id = ?", 73).
		UpdateColumn("legacy_group_placeholder", "legacy").Error)
	response = send()
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "granted", response.Body.String())

	// 用户分组已改名：快照令牌带 header 时按快照里的占位分组判断，header 正常生效，
	// 不能被当成「已覆盖」后按占位名本身去校验授权而返回 403。
	response = send(TokenGroupOverrideHeader, "granted")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "granted", response.Body.String())

	require.NoError(t, db.Model(&model.Token{}).Where("user_id = ?", 73).
		UpdateColumn("fixed_pricing_groups", true).Error)
	assert.Equal(t, http.StatusForbidden, send().Code)

	require.NoError(t, db.Create(&model.UserPricingGroup{UserId: 73, GroupName: "legacy", Visible: true}).Error)
	model.InvalidatePricingGroupCaches()
	response = send()
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "legacy", response.Body.String())
}

// 空分组令牌优先走默认定价分组；默认分组下没有该模型的可用渠道时，
// 退到其余已授权分组，而不是直接失败。
func TestV4BlankTokenFallsBackFromDefaultGroupWithoutChannel(t *testing.T) {
	db := setupDefaultPricingGroupDB(t)
	require.NoError(t, i18n.Init())
	redisEnabled, memoryCacheEnabled := common.RedisEnabled, common.MemoryCacheEnabled
	common.RedisEnabled, common.MemoryCacheEnabled = false, false
	t.Cleanup(func() {
		common.RedisEnabled, common.MemoryCacheEnabled = redisEnabled, memoryCacheEnabled
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.Ability{}, &model.Option{}))
	require.NoError(t, db.Create(&model.User{
		Id: 75, Username: "default-fallback", Group: "default", Role: common.RoleCommonUser, Status: common.UserStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&model.Token{
		UserId: 75, Key: "defaultfallbackkey", Status: common.TokenStatusEnabled, UnlimitedQuota: true, ExpiredTime: -1,
	}).Error)
	require.NoError(t, db.Create(&[]model.PricingGroup{
		{Name: "preferred", Status: model.PricingGroupStatusEnabled},
		{Name: "backup", Status: model.PricingGroupStatusEnabled},
	}).Error)
	require.NoError(t, db.Create(&[]model.UserPricingGroup{
		{UserId: 75, GroupName: "preferred", Visible: true, IsDefault: true},
		{UserId: 75, GroupName: "backup", Visible: true},
	}).Error)
	require.NoError(t, db.Create(&model.Channel{Id: 76, Status: common.ChannelStatusEnabled, Models: "gpt-4,gpt-4o", Key: "test"}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "preferred", Model: "gpt-4", ChannelId: 76, Enabled: true},
		{Group: "backup", Model: "gpt-4", ChannelId: 76, Enabled: true},
		{Group: "backup", Model: "gpt-4o", ChannelId: 76, Enabled: true},
	}).Error)
	model.InvalidatePricingGroupCaches()

	engine := gin.New()
	engine.POST("/v1/chat/completions", TokenAuth(), Distribute(), func(c *gin.Context) {
		c.String(http.StatusOK, common.GetContextKeyString(c, constant.ContextKeyAutoGroup))
	})
	send := func(modelName string, headers ...string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"`+modelName+`"}`))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer sk-defaultfallbackkey")
		for i := 0; i+1 < len(headers); i += 2 {
			req.Header.Set(headers[i], headers[i+1])
		}
		recorder := httptest.NewRecorder()
		engine.ServeHTTP(recorder, req)
		return recorder
	}

	response := send("gpt-4")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "preferred", response.Body.String(), "默认分组有可用渠道时优先使用默认分组")

	response = send("gpt-4", TokenGroupOverrideHeader, "backup")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "preferred", response.Body.String(), "空分组令牌的 header 不能绕过默认定价分组")

	response = send("gpt-4o")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "backup", response.Body.String(), "默认分组无该模型渠道时退到其余已授权分组")

	// 只写了用户分组的旧占位令牌（切读时已冻结候选快照）同样优先走默认分组。
	require.NoError(t, db.Model(&model.Token{}).Where("user_id = ?", 75).UpdateColumns(map[string]any{
		"group": "default", "legacy_group_candidates": "backup,preferred", "legacy_group_placeholder": "default",
	}).Error)
	response = send("gpt-4")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "preferred", response.Body.String(), "占位令牌也优先使用默认分组")
	response = send("gpt-4o")
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	assert.Equal(t, "backup", response.Body.String())
}

func TestV4BlankTokenWithoutDefaultUsesAllAuthorizedGroups(t *testing.T) {
	db := setupDefaultPricingGroupDB(t)
	require.NoError(t, i18n.Init())
	redisEnabled, memoryCacheEnabled := common.RedisEnabled, common.MemoryCacheEnabled
	common.RedisEnabled, common.MemoryCacheEnabled = false, false
	t.Cleanup(func() {
		common.RedisEnabled, common.MemoryCacheEnabled = redisEnabled, memoryCacheEnabled
	})
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Token{}, &model.Channel{}, &model.Ability{}, &model.Option{}))
	require.NoError(t, db.Create(&model.User{
		Id: 78, Username: "no-default-route", Group: "legacy", Role: common.RoleCommonUser, Status: common.UserStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&model.Token{
		UserId: 78, Key: "nodefaultkey", Status: common.TokenStatusEnabled, UnlimitedQuota: true, ExpiredTime: -1,
	}).Error)
	require.NoError(t, db.Create(&[]model.PricingGroup{
		{Name: "alpha", Status: model.PricingGroupStatusEnabled},
		{Name: "beta", Status: model.PricingGroupStatusEnabled},
	}).Error)
	require.NoError(t, db.Create(&[]model.UserPricingGroup{
		{UserId: 78, GroupName: "alpha", Visible: true},
		{UserId: 78, GroupName: "beta", Visible: true},
	}).Error)
	require.NoError(t, db.Create(&model.Channel{Id: 79, Status: common.ChannelStatusEnabled, Models: "gpt-4", Key: "test"}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "alpha", Model: "gpt-4", ChannelId: 79, Enabled: true},
		{Group: "beta", Model: "gpt-4", ChannelId: 79, Enabled: true},
	}).Error)
	originalAutoGroups := setting.AutoGroups2JsonString()
	t.Cleanup(func() { require.NoError(t, setting.UpdateAutoGroupsByJsonString(originalAutoGroups)) })
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["beta","alpha"]`))
	model.InvalidatePricingGroupCaches()

	engine := gin.New()
	engine.POST("/v1/chat/completions", TokenAuth(), Distribute(), func(c *gin.Context) {
		c.String(http.StatusOK, common.GetContextKeyString(c, constant.ContextKeyAutoGroup))
	})
	req := httptest.NewRequest(http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"gpt-4"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer sk-nodefaultkey")
	recorder := httptest.NewRecorder()
	engine.ServeHTTP(recorder, req)

	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())
	assert.Equal(t, "beta", recorder.Body.String(), "without a default, AutoGroups order chooses the first authorized group")
}

func setupDefaultPricingGroupDB(t *testing.T) *gorm.DB {
	t.Helper()
	prevDB := model.DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.PricingGroup{}, &model.UserPricingGroup{}))
	model.DB = db
	model.InitColumnRefs()
	prevV2 := pricing_group_setting.IsPricingGroupV2ReadEnabled()
	pricing_group_setting.SetPricingGroupV2ReadEnabled(true)
	// 换库后清掉上一组用例留下的读取缓存。
	model.InvalidatePricingGroupCaches()
	t.Cleanup(func() {
		model.DB = prevDB
		model.InvalidatePricingGroupCaches()
		pricing_group_setting.SetPricingGroupV2ReadEnabled(prevV2)
	})
	return db
}

// 默认定价分组只在「令牌没有显式选别的分组」时兜底；
// 判定必须用被改写前的用户分组，否则结果会随展开顺序变化。
func TestResolveDefaultPricingGroup(t *testing.T) {
	db := setupDefaultPricingGroupDB(t)

	require.NoError(t, db.Create(&model.PricingGroup{
		Name: "premium", DefaultRatio: 1, Status: model.PricingGroupStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&model.UserPricingGroup{
		UserId: 9401, GroupName: "premium", Visible: true, IsDefault: true,
	}).Error)

	// 令牌分组只写了用户分组自身：命中默认分组。
	got, ok, err := resolveDefaultPricingGroup(9401, []string{"vip"}, "vip", common.RoleCommonUser, nil)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "premium", got)

	// 令牌分组为空：同样命中。
	got, ok, err = resolveDefaultPricingGroup(9401, nil, "vip", common.RoleCommonUser, nil)
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "premium", got)

	// 调用方已算好可见集：直接复用，不再查库。
	got, ok, err = resolveDefaultPricingGroup(9401, []string{"vip"}, "vip", common.RoleCommonUser,
		map[string]string{"premium": "Premium", "vip": "VIP"})
	require.NoError(t, err)
	require.True(t, ok)
	assert.Equal(t, "premium", got)

	// 复用可见集里没有默认分组：不兜底。
	_, ok, err = resolveDefaultPricingGroup(9401, []string{"vip"}, "vip", common.RoleCommonUser,
		map[string]string{"vip": "VIP"})
	require.NoError(t, err)
	assert.False(t, ok)

	// 令牌显式选了别的分组：以令牌为准，不兜底。
	_, ok, err = resolveDefaultPricingGroup(9401, []string{"vip", "premium"}, "vip", common.RoleCommonUser, nil)
	require.NoError(t, err)
	assert.False(t, ok)

	// 默认分组授权行不可见：不兜底。
	require.NoError(t, db.Model(&model.UserPricingGroup{}).
		Where("user_id = ? AND group_name = ?", 9401, "premium").
		Update("visible", false).Error)
	// 直接改库绕过了写路径，手动失效缓存，模拟真实写路径的失效动作。
	model.InvalidatePricingGroupCaches()
	_, ok, err = resolveDefaultPricingGroup(9401, []string{"vip"}, "vip", common.RoleCommonUser, nil)
	require.NoError(t, err)
	assert.False(t, ok)
}
