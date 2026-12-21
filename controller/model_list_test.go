package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/i18n"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/config"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type listModelsResponse struct {
	Success bool               `json:"success"`
	Data    []dto.OpenAIModels `json:"data"`
	Object  string             `json:"object"`
}

type userModelsResponse struct {
	Success bool     `json:"success"`
	Data    []string `json:"data"`
}

func TestPreferredModelOwnersExcludeHistoricalBindingsAndDisabledGroups(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&[]model.PricingGroup{
		{Name: "enabled-owner", Status: model.PricingGroupStatusEnabled},
		{Name: "disabled-owner", Status: model.PricingGroupStatusDisabled},
	}).Error)
	high := int64(100)
	require.NoError(t, db.Create(&[]model.Channel{
		{Id: 91, Type: constant.ChannelTypeOpenAI, Status: common.ChannelStatusEnabled},
		{Id: 92, Type: constant.ChannelTypeAnthropic, Status: common.ChannelStatusEnabled},
	}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "enabled-owner", Model: "owner-test", ChannelId: 91, Enabled: true},
		{Group: "enabled-owner", Model: "owner-test", ChannelId: 92, Enabled: true, Source: "pricing_bound", Priority: &high},
		{Group: "disabled-owner", Model: "owner-test", ChannelId: 92, Enabled: true, Priority: &high},
	}).Error)
	owners, err := model.GetPreferredModelOwnerChannelTypes([]string{"owner-test"}, []string{"enabled-owner", "disabled-owner"}, true)
	require.NoError(t, err)
	assert.Equal(t, constant.ChannelTypeOpenAI, owners["owner-test"])
	owners, err = model.GetPreferredModelOwnerChannelTypes([]string{"owner-test"}, []string{"disabled-owner"}, false)
	require.NoError(t, err)
	assert.Equal(t, constant.ChannelTypeAnthropic, owners["owner-test"])
}

func TestPricingGroupBaseDecreaseErrorUsesRequestLanguage(t *testing.T) {
	require.NoError(t, i18n.Init())
	for _, lang := range []string{i18n.LangEn, i18n.LangZhCN, i18n.LangZhTW} {
		t.Run(lang, func(t *testing.T) {
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			common.SetContextKey(c, constant.ContextKeyUserSetting, dto.UserSetting{Language: lang})
			message := pricingGroupErrorMessage(c, fmt.Errorf("wrapped: %w", &model.PricingGroupBaseDecreaseError{GroupName: "VIP"}))
			assert.Contains(t, message, "VIP")
			assert.NotContains(t, message, i18n.MsgPricingGroupBaseDecreaseInvalid)
			if lang == i18n.LangEn {
				assert.Contains(t, message, "Lowering the base ratio")
			}
		})
	}
}

func TestPricingCatalogUsesRoutableAuthorizedGroups(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	model.InvalidatePricingGroupCaches()
	t.Cleanup(model.InvalidatePricingGroupCaches)
	group := model.PricingGroup{Name: "price-public", Status: model.PricingGroupStatusEnabled}
	require.NoError(t, db.Create(&group).Error)
	require.NoError(t, db.Create(&[]model.Channel{
		{Id: 81, Group: group.Name, Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeOpenAI},
		{Id: 82, Group: "other-group", Status: common.ChannelStatusEnabled, Type: constant.ChannelTypeAnthropic},
	}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: group.Name, Model: "available", ChannelId: 81, Enabled: true},
		{Group: group.Name, Model: "available", ChannelId: 82, Enabled: true, Source: "pricing_bound"},
		{Group: group.Name, Model: "unbound", ChannelId: 82, Enabled: true, Source: "pricing_bound"},
		{Group: group.Name, Model: "unselected", ChannelId: 81, Enabled: true},
	}).Error)
	pricing := []model.Pricing{
		{ModelName: "available", EnableGroup: []string{group.Name, "price-private"},
			SupportedEndpointTypes: []constant.EndpointType{constant.EndpointTypeOpenAI, constant.EndpointTypeAnthropic}},
		{ModelName: "unbound", EnableGroup: []string{group.Name}},
		{ModelName: "unselected", EnableGroup: []string{group.Name}},
	}
	visible := map[string]string{group.Name: "Price public"}
	result := filterPricingByUsableGroups(pricing, visible, true)
	require.Len(t, result, 2)
	assert.Equal(t, "available", result[0].ModelName)
	assert.Equal(t, []string{group.Name}, result[0].EnableGroup)
	assert.Equal(t, []constant.EndpointType{constant.EndpointTypeOpenAI}, result[0].SupportedEndpointTypes)
	assert.Equal(t, "unselected", result[1].ModelName)
	assert.Len(t, pricing[0].SupportedEndpointTypes, 2)
	assert.Equal(t, []string{group.Name, "price-private"}, pricing[0].EnableGroup)
	// 用户 2026-12-12 16:38「回滚」裁定：legacy/回滚态恢复 HEAD 完整列表展示——
	// 命中授权的模型返回原始完整 EnableGroup，不再裁剪（展示≠请求授权）。
	assert.Equal(t, []string{group.Name, "price-private"}, filterPricingByUsableGroups(pricing, visible, false)[0].EnableGroup)
}

func TestPricingGroupUpdateUsesChannelConfiguration(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Log{}))
	model.InvalidatePricingGroupCaches()
	t.Cleanup(model.InvalidatePricingGroupCaches)
	configured := model.Channel{Id: 81, Group: "configured", Status: common.ChannelStatusEnabled, Models: "configured-model"}
	require.NoError(t, db.Create(&configured).Error)
	require.NoError(t, configured.AddAbilities(db))
	require.NoError(t, db.Create(&model.Channel{Id: 82, Group: "other", Status: common.ChannelStatusEnabled, Models: "other-model"}).Error)
	engine := gin.New()
	engine.POST("/pricing_groups", CreatePricingGroup)
	engine.PUT("/pricing_groups/:id", UpdatePricingGroup)
	engine.GET("/pricing_groups/:id", GetPricingGroupDetail)
	post := func(method, path, body string) {
		t.Helper()
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(method, path, strings.NewReader(body)))
		var result struct{ Success bool }
		require.NoError(t, common.Unmarshal(w.Body.Bytes(), &result))
		require.True(t, result.Success, w.Body.String())
	}
	post(http.MethodPost, "/pricing_groups", `{"name":"empty-create","default_ratio":1,"channel_ids":[81],"model_names":[]}`)
	created, err := model.GetPricingGroupByName("empty-create")
	require.NoError(t, err)
	assert.Empty(t, model.GetRoutablePricingGroupModels(created.Name))

	group := model.PricingGroup{Name: "configured", DefaultRatio: 1, Status: model.PricingGroupStatusEnabled}
	require.NoError(t, db.Create(&group).Error)
	post(http.MethodPut, fmt.Sprintf("/pricing_groups/%d", group.Id), `{"name":"configured","default_ratio":2,"channel_ids":[82],"model_names":[]}`)
	assert.Equal(t, []string{"configured-model"}, model.GetRoutablePricingGroupModels(group.Name))
	detail := httptest.NewRecorder()
	engine.ServeHTTP(detail, httptest.NewRequest(http.MethodGet, fmt.Sprintf("/pricing_groups/%d", group.Id), nil))
	var response struct {
		Success bool
		Data    pricingGroupDetailResp
	}
	require.NoError(t, common.Unmarshal(detail.Body.Bytes(), &response))
	require.True(t, response.Success, detail.Body.String())
	require.Len(t, response.Data.Channels, 1)
	assert.Equal(t, 81, response.Data.Channels[0].Id)
	available, err := service.CheckPricingGroupAvailability(group.Name)
	require.NoError(t, err)
	assert.True(t, available)
}

func TestV4ModelDiscoveryIntersectsGroupAndTokenGrants(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	withSelfUseModeEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.PricingGroup{}, &model.UserPricingGroup{}))
	previous := pricing_group_setting.IsPricingGroupV2ReadEnabled()
	pricing_group_setting.SetPricingGroupV2ReadEnabled(true)
	model.InvalidatePricingGroupCaches()
	t.Cleanup(func() {
		pricing_group_setting.SetPricingGroupV2ReadEnabled(previous)
		model.InvalidatePricingGroupCaches()
	})

	group := model.PricingGroup{Name: "catalog-grant", Status: model.PricingGroupStatusEnabled}
	require.NoError(t, db.Create(&group).Error)
	require.NoError(t, db.Create(&model.UserPricingGroup{UserId: 42, GroupName: group.Name, Visible: true}).Error)
	channels := []model.Channel{
		{Id: 82, Group: group.Name, Status: common.ChannelStatusEnabled, Models: "gpt-4,gpt-4o"},
		{Id: 83, Group: group.Name, Status: common.ChannelStatusEnabled, Models: "gpt-3.5-turbo"},
	}
	require.NoError(t, db.Create(&channels).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: group.Name, Model: "gpt-4", ChannelId: 82, Enabled: true},
		{Group: group.Name, Model: "gpt-4o", ChannelId: 82, Enabled: true},
		{Group: group.Name, Model: "gpt-3.5-turbo", ChannelId: 83, Enabled: true},
	}).Error)

	engine := gin.New()
	engine.Use(func(c *gin.Context) {
		c.Set("id", 42)
		c.Set("role", common.RoleCommonUser)
		common.SetContextKey(c, constant.ContextKeyUserGroup, "legacy-group")
		common.SetContextKey(c, constant.ContextKeyTokenModelLimitEnabled, true)
		common.SetContextKey(c, constant.ContextKeyTokenModelLimit, map[string]bool{"gpt-4": true})
	})
	engine.GET("/v1/models", func(c *gin.Context) { ListModels(c, constant.ChannelTypeOpenAI) })
	engine.GET("/v1/models/:model", func(c *gin.Context) { RetrieveModel(c, constant.ChannelTypeOpenAI) })

	list := httptest.NewRecorder()
	engine.ServeHTTP(list, httptest.NewRequest(http.MethodGet, "/v1/models", nil))
	models := decodeListModelsPayload(t, list).Data
	require.Len(t, models, 1)
	assert.Equal(t, "gpt-4", models[0].Id)

	detail := httptest.NewRecorder()
	engine.ServeHTTP(detail, httptest.NewRequest(http.MethodGet, "/v1/models/gpt-3.5-turbo", nil))
	assert.Contains(t, detail.Body.String(), "model_not_found")
}

func setupModelListControllerTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	initModelListColumnNames(t)

	gin.SetMode(gin.TestMode)
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	model.DB = db
	model.LOG_DB = db

	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Channel{}, &model.Ability{}, &model.Model{}, &model.Vendor{},
		&model.PricingGroup{}, &model.UserPricingGroup{}))

	t.Cleanup(func() {
		sqlDB, err := db.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	})

	return db
}

func initModelListColumnNames(t *testing.T) {
	t.Helper()

	originalIsMasterNode := common.IsMasterNode
	originalSQLitePath := common.SQLitePath
	originalMainDatabaseType := common.MainDatabaseType()
	originalLogDatabaseType := common.LogDatabaseType()
	originalSQLDSN, hadSQLDSN := os.LookupEnv("SQL_DSN")
	defer func() {
		common.IsMasterNode = originalIsMasterNode
		common.SQLitePath = originalSQLitePath
		common.SetDatabaseTypes(originalMainDatabaseType, originalLogDatabaseType)
		if hadSQLDSN {
			require.NoError(t, os.Setenv("SQL_DSN", originalSQLDSN))
		} else {
			require.NoError(t, os.Unsetenv("SQL_DSN"))
		}
	}()

	common.IsMasterNode = false
	common.SQLitePath = fmt.Sprintf("file:%s_init?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, os.Setenv("SQL_DSN", "local"))

	require.NoError(t, model.InitDB())
	if model.DB != nil {
		sqlDB, err := model.DB.DB()
		if err == nil {
			_ = sqlDB.Close()
		}
	}
}

func withTieredBillingConfig(t *testing.T, modes map[string]string, exprs map[string]string) {
	t.Helper()

	saved := map[string]string{}
	require.NoError(t, config.GlobalConfig.SaveToDB(func(key, value string) error {
		if strings.HasPrefix(key, "billing_setting.") {
			saved[key] = value
		}
		return nil
	}))
	t.Cleanup(func() {
		require.NoError(t, config.GlobalConfig.LoadFromDB(saved))
		model.InvalidatePricingCache()
	})

	modeBytes, err := common.Marshal(modes)
	require.NoError(t, err)
	exprBytes, err := common.Marshal(exprs)
	require.NoError(t, err)

	require.NoError(t, config.GlobalConfig.LoadFromDB(map[string]string{
		"billing_setting.billing_mode": string(modeBytes),
		"billing_setting.billing_expr": string(exprBytes),
	}))
	model.InvalidatePricingCache()
}

func withSelfUseModeDisabled(t *testing.T) {
	t.Helper()

	original := operation_setting.SelfUseModeEnabled
	operation_setting.SelfUseModeEnabled = false
	t.Cleanup(func() {
		operation_setting.SelfUseModeEnabled = original
	})
}

func withSelfUseModeEnabled(t *testing.T) {
	t.Helper()

	original := operation_setting.SelfUseModeEnabled
	operation_setting.SelfUseModeEnabled = true
	t.Cleanup(func() {
		operation_setting.SelfUseModeEnabled = original
	})
}

func decodeListModelsPayload(t *testing.T, recorder *httptest.ResponseRecorder) listModelsResponse {
	t.Helper()

	require.Equal(t, http.StatusOK, recorder.Code)
	var payload listModelsResponse
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
	require.True(t, payload.Success)
	require.Equal(t, "list", payload.Object)
	return payload
}

func decodeListModelsResponse(t *testing.T, recorder *httptest.ResponseRecorder) map[string]struct{} {
	t.Helper()

	payload := decodeListModelsPayload(t, recorder)
	ids := make(map[string]struct{}, len(payload.Data))
	for _, item := range payload.Data {
		ids[item.Id] = struct{}{}
	}
	return ids
}

func pricingByModelName(pricings []model.Pricing) map[string]model.Pricing {
	byName := make(map[string]model.Pricing, len(pricings))
	for _, pricing := range pricings {
		byName[pricing.ModelName] = pricing
	}
	return byName
}

func decodeUserModelsResponse(t *testing.T, recorder *httptest.ResponseRecorder) []string {
	t.Helper()

	require.Equal(t, http.StatusOK, recorder.Code)
	var payload userModelsResponse
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &payload))
	require.True(t, payload.Success)
	return payload.Data
}

func TestGetUserModelsFiltersByRequestedGroup(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&model.User{
		Id:       1002,
		Username: "playground-model-user",
		Password: "password",
		Group:    "default",
		Status:   common.UserStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "default", Model: "zz-default-only-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-disabled-model", ChannelId: 1, Enabled: false},
	}).Error)

	defaultRecorder := httptest.NewRecorder()
	defaultContext, _ := gin.CreateTestContext(defaultRecorder)
	defaultContext.Request = httptest.NewRequest(http.MethodGet, "/api/user/models?group=default", nil)
	defaultContext.Set("id", 1002)

	GetUserModels(defaultContext)

	defaultModels := decodeUserModelsResponse(t, defaultRecorder)
	require.ElementsMatch(t, []string{"zz-default-only-model"}, defaultModels)

	vipRecorder := httptest.NewRecorder()
	vipContext, _ := gin.CreateTestContext(vipRecorder)
	vipContext.Request = httptest.NewRequest(http.MethodGet, "/api/user/models?group=vip", nil)
	vipContext.Set("id", 1002)

	GetUserModels(vipContext)

	require.Empty(t, decodeUserModelsResponse(t, vipRecorder))
}

func TestGetUserModelsExpandsAutoGroupsInConfiguredOrder(t *testing.T) {
	originalAutoGroups := setting.AutoGroups2JsonString()
	originalUsableGroups := setting.UserUsableGroups2JSONString()
	originalSpecialGroups := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup.ReadAll()
	originalVisibleGroups := ratio_setting.UserGroupVisibleGroups2JSONString()
	t.Cleanup(func() {
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(originalAutoGroups))
		require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(originalUsableGroups))
		require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(originalVisibleGroups))
		specialGroups := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup
		specialGroups.Clear()
		specialGroups.AddAll(originalSpecialGroups)
	})

	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["vip","default","unavailable"]`))
	require.NoError(t, setting.UpdateUserUsableGroupsByJSONString(`{"auto":"自动分组","default":"默认分组","vip":"VIP 分组","unavailable":"不可用分组"}`))
	require.NoError(t, ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(`{"default":["auto","vip","default"]}`))
	specialGroups := ratio_setting.GetGroupRatioSetting().GroupSpecialUsableGroup
	specialGroups.Clear()
	specialGroups.Set("default", map[string]string{
		"+:vip":         "VIP 分组",
		"-:unavailable": "",
	})

	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&model.User{
		Id:       1003,
		Username: "playground-auto-model-user",
		Password: "password",
		Group:    "default",
		Status:   common.UserStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "vip", Model: "zz-vip-model", ChannelId: 1, Enabled: true},
		{Group: "vip", Model: "zz-shared-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-default-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-shared-model", ChannelId: 2, Enabled: true},
		{Group: "unavailable", Model: "zz-unavailable-model", ChannelId: 1, Enabled: true},
	}).Error)

	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodGet, "/api/user/models?group=auto", nil)
	context.Set("id", 1003)

	GetUserModels(context)

	models := decodeUserModelsResponse(t, recorder)
	require.Len(t, models, 3)
	assert.ElementsMatch(t, []string{"zz-vip-model", "zz-shared-model"}, models[:2])
	assert.Equal(t, "zz-default-model", models[2])
}

func TestListModelsIncludesModelsFromAllTokenGroups(t *testing.T) {
	withSelfUseModeEnabled(t)
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "default", Model: "zz-default-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-shared-model", ChannelId: 1, Enabled: true},
		{Group: "vip", Model: "zz-vip-model", ChannelId: 2, Enabled: true},
		{Group: "vip", Model: "zz-shared-model", ChannelId: 2, Enabled: true},
	}).Error)

	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	common.SetContextKey(context, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(context, constant.ContextKeyTokenGroup, "default,vip")
	common.SetContextKey(context, constant.ContextKeyTokenGroupList, []string{"default", "vip"})

	ListModels(context, constant.ChannelTypeOpenAI)

	payload := decodeListModelsPayload(t, recorder)
	modelIDs := make([]string, 0, len(payload.Data))
	for _, item := range payload.Data {
		modelIDs = append(modelIDs, item.Id)
	}
	assert.ElementsMatch(t, []string{"zz-default-model", "zz-shared-model", "zz-vip-model"}, modelIDs)
}

func TestMultiGroupPreselectionDoesNotSkipFirstGroupOnInitialRelay(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&model.Channel{
		Id:     1,
		Name:   "primary-group-channel",
		Type:   constant.ChannelTypeOpenAI,
		Status: common.ChannelStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&model.Ability{
		Group:     "primary",
		Model:     "zz-primary-model",
		ChannelId: 1,
		Enabled:   true,
	}).Error)

	originalMemoryCacheEnabled := common.MemoryCacheEnabled
	originalRetryTimes := common.RetryTimes
	common.MemoryCacheEnabled = false
	common.RetryTimes = 0
	t.Cleanup(func() {
		common.MemoryCacheEnabled = originalMemoryCacheEnabled
		common.RetryTimes = originalRetryTimes
	})

	context, _ := gin.CreateTestContext(httptest.NewRecorder())
	common.SetContextKey(context, constant.ContextKeyUserGroup, "primary")
	common.SetContextKey(context, constant.ContextKeyTokenGroupList, []string{"primary", "secondary"})
	common.SetContextKey(context, constant.ContextKeyTokenCrossGroupRetry, true)

	preselected, preselectedGroup, err := service.CacheGetRandomSatisfiedChannel(&service.RetryParam{
		Ctx:        context,
		TokenGroup: "primary",
		ModelName:  "zz-primary-model",
		Retry:      common.GetPointer(0),
		Preselect:  true,
	})
	require.NoError(t, err)
	require.NotNil(t, preselected)
	assert.Equal(t, "primary", preselectedGroup)

	selected, selectedGroup, err := service.CacheGetRandomSatisfiedChannel(&service.RetryParam{
		Ctx:        context,
		TokenGroup: "primary,secondary",
		ModelName:  "zz-primary-model",
		Retry:      common.GetPointer(0),
	})
	require.NoError(t, err)
	require.NotNil(t, selected)
	assert.Equal(t, 1, selected.Id)
	assert.Equal(t, "primary", selectedGroup)
}

func TestListModelsIncludesTieredBillingModel(t *testing.T) {
	withSelfUseModeDisabled(t)
	withTieredBillingConfig(t, map[string]string{
		"zz-tiered-visible-model":      "tiered_expr",
		"zz-tiered-empty-expr-model":   "tiered_expr",
		"zz-tiered-missing-expr-model": "tiered_expr",
	}, map[string]string{
		"zz-tiered-visible-model":    `tier("base", p * 1 + c * 2)`,
		"zz-tiered-empty-expr-model": "   ",
	})

	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.Create(&model.User{
		Id:       1001,
		Username: "model-list-user",
		Password: "password",
		Group:    "default",
		Status:   common.UserStatusEnabled,
	}).Error)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "default", Model: "zz-tiered-visible-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-tiered-empty-expr-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-tiered-missing-expr-model", ChannelId: 1, Enabled: true},
		{Group: "default", Model: "zz-unpriced-model", ChannelId: 1, Enabled: true},
	}).Error)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	ctx.Set("id", 1001)

	ListModels(ctx, constant.ChannelTypeOpenAI)

	ids := decodeListModelsResponse(t, recorder)
	require.Contains(t, ids, "zz-tiered-visible-model")
	require.NotContains(t, ids, "zz-tiered-empty-expr-model")
	require.NotContains(t, ids, "zz-tiered-missing-expr-model")
	require.NotContains(t, ids, "zz-unpriced-model")

	pricingByName := pricingByModelName(model.GetPricing())
	visiblePricing, ok := pricingByName["zz-tiered-visible-model"]
	require.True(t, ok)
	require.Equal(t, "tiered_expr", visiblePricing.BillingMode)
	require.NotEmpty(t, visiblePricing.BillingExpr)

	emptyExprPricing, ok := pricingByName["zz-tiered-empty-expr-model"]
	require.True(t, ok)
	require.Empty(t, emptyExprPricing.BillingMode)
	require.Empty(t, emptyExprPricing.BillingExpr)

	missingExprPricing, ok := pricingByName["zz-tiered-missing-expr-model"]
	require.True(t, ok)
	require.Empty(t, missingExprPricing.BillingMode)
	require.Empty(t, missingExprPricing.BillingExpr)
}

func TestListModelsUsesAdvancedCustomEndpointTypesFromPricingCache(t *testing.T) {
	withSelfUseModeEnabled(t)
	db := setupModelListControllerTestDB(t)

	originalMemoryCacheEnabled := common.MemoryCacheEnabled
	common.MemoryCacheEnabled = true
	t.Cleanup(func() {
		common.MemoryCacheEnabled = originalMemoryCacheEnabled
		model.InvalidatePricingCache()
	})

	require.NoError(t, db.Create(&model.User{
		Id:       1003,
		Username: "advanced-custom-model-list-user",
		Password: "password",
		Group:    "default",
		Status:   common.UserStatusEnabled,
	}).Error)

	channel := &model.Channel{
		Id:     701,
		Type:   constant.ChannelTypeAdvancedCustom,
		Key:    "advanced-custom-key",
		Status: common.ChannelStatusEnabled,
		Name:   "advanced-custom-channel",
		Group:  "default",
		Models: "gemini-3.5-flash",
	}
	channel.SetOtherSettings(dto.ChannelOtherSettings{
		AdvancedCustom: &dto.AdvancedCustomConfig{
			Routes: []dto.AdvancedCustomRoute{
				{
					IncomingPath: "/v1/chat/completions",
					UpstreamPath: "/v1/chat/completions",
				},
				{
					IncomingPath: "/v1/responses",
					UpstreamPath: "/v1beta/models/{model}:generateContent",
					Converter:    "openai_responses_to_gemini_generate_content",
					Models:       []string{"re:^gemini-"},
				},
			},
		},
	})
	require.NoError(t, db.Create(channel).Error)
	require.NoError(t, db.Create(&model.Ability{
		Group:     "default",
		Model:     "gemini-3.5-flash",
		ChannelId: 701,
		Enabled:   true,
	}).Error)

	model.InitChannelCache()
	model.GetPricing()

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	ctx.Set("id", 1003)

	ListModels(ctx, constant.ChannelTypeOpenAI)

	payload := decodeListModelsPayload(t, recorder)
	require.Len(t, payload.Data, 1)
	require.Equal(t, "gemini-3.5-flash", payload.Data[0].Id)
	require.Equal(t, []constant.EndpointType{
		constant.EndpointTypeOpenAI,
		constant.EndpointTypeOpenAIResponse,
	}, payload.Data[0].SupportedEndpointTypes)
}

func TestListModelsTokenLimitIncludesTieredBillingModel(t *testing.T) {
	withSelfUseModeDisabled(t)
	withTieredBillingConfig(t, map[string]string{
		"zz-token-tiered-visible-model":      "tiered_expr",
		"zz-token-tiered-empty-expr-model":   "tiered_expr",
		"zz-token-tiered-missing-expr-model": "tiered_expr",
	}, map[string]string{
		"zz-token-tiered-visible-model":    `tier("base", p * 1 + c * 2)`,
		"zz-token-tiered-empty-expr-model": "",
	})
	setupModelListControllerTestDB(t)

	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = httptest.NewRequest(http.MethodGet, "/v1/models", nil)
	common.SetContextKey(ctx, constant.ContextKeyUserGroup, "default")
	common.SetContextKey(ctx, constant.ContextKeyTokenModelLimitEnabled, true)
	common.SetContextKey(ctx, constant.ContextKeyTokenModelLimit, map[string]bool{
		"zz-token-tiered-visible-model":      true,
		"zz-token-tiered-empty-expr-model":   true,
		"zz-token-tiered-missing-expr-model": true,
		"zz-token-unpriced-model":            true,
	})

	ListModels(ctx, constant.ChannelTypeOpenAI)

	ids := decodeListModelsResponse(t, recorder)
	require.Contains(t, ids, "zz-token-tiered-visible-model")
	require.NotContains(t, ids, "zz-token-tiered-empty-expr-model")
	require.NotContains(t, ids, "zz-token-tiered-missing-expr-model")
	require.NotContains(t, ids, "zz-token-unpriced-model")
}

func TestCheckUpdatePasswordRequiresCurrentPassword(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	hashedPassword, err := common.Password2Hash("CurrentPassword123")
	require.NoError(t, err)
	user := &model.User{
		Username: "password-user",
		Password: hashedPassword,
		Status:   common.UserStatusEnabled,
	}
	require.NoError(t, db.Create(user).Error)

	updatePassword, err := checkUpdatePassword("", "", user.Id)
	require.NoError(t, err)
	assert.False(t, updatePassword)

	updatePassword, err = checkUpdatePassword("", "NewPassword123", user.Id)
	require.Error(t, err)
	assert.False(t, updatePassword)
	assert.ErrorIs(t, err, errOriginalPasswordFail)

	updatePassword, err = checkUpdatePassword("CurrentPassword123", "NewPassword123", user.Id)
	require.NoError(t, err)
	assert.True(t, updatePassword)
}

func TestCheckUpdatePasswordRejectsHistoricalEmptyPassword(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	user := &model.User{
		Username: "legacy-passwordless-user",
		Password: "",
		Status:   common.UserStatusEnabled,
	}
	require.NoError(t, db.Create(user).Error)

	updatePassword, err := checkUpdatePassword("", "NewPassword123", user.Id)
	require.Error(t, err)
	assert.False(t, updatePassword)
	assert.ErrorIs(t, err, errUserPasswordUnset)
}

func TestSetupLoginDoesNotTouchPasswordWhenPasswordFieldOmitted(t *testing.T) {
	db := setupModelListControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.UserSession{}))

	hashedPassword, err := common.Password2Hash("CurrentPassword123")
	require.NoError(t, err)
	user := &model.User{
		Username: "twofa-user",
		Password: hashedPassword,
		Role:     common.RoleCommonUser,
		Status:   common.UserStatusEnabled,
		Group:    "default",
	}
	require.NoError(t, db.Create(user).Error)

	router := gin.New()
	router.GET("/", func(c *gin.Context) {
		setupLogin(&model.User{
			Id:       user.Id,
			Username: user.Username,
			Role:     user.Role,
			Status:   user.Status,
			Group:    user.Group,
		}, c)
	})

	recorder := httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/", nil)
	router.ServeHTTP(recorder, request)

	require.Equal(t, http.StatusOK, recorder.Code)
	var stored model.User
	require.NoError(t, db.First(&stored, user.Id).Error)
	assert.Equal(t, hashedPassword, stored.Password)
}
