package controller

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupUserGroupSettingsTest 准备内存库，并在测试结束后还原内存里的充值倍率。
func setupUserGroupSettingsTest(t *testing.T, topup string) {
	t.Helper()
	db := setupPricingGroupControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.PricingGroup{}, &model.UserPricingGroup{}))
	model.InitColumnRefs()
	t.Cleanup(model.InitColumnRefs)

	previousTopup := common.TopupGroupRatio2JSONString()
	common.OptionMapRWMutex.Lock()
	previousOptionMap := common.OptionMap
	common.OptionMap = map[string]string{}
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		require.NoError(t, common.UpdateTopupGroupRatioByJSONString(previousTopup))
		common.OptionMapRWMutex.Lock()
		common.OptionMap = previousOptionMap
		common.OptionMapRWMutex.Unlock()
	})
	require.NoError(t, common.UpdateTopupGroupRatioByJSONString(topup))
	require.NoError(t, db.Create(&model.Option{Key: "TopupGroupRatio", Value: topup}).Error)
}

func callUpdateUserGroupSettings(t *testing.T, role int, group, body string) (int, map[string]any) {
	t.Helper()
	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Set("role", role)
	context.Params = gin.Params{{Key: "group", Value: group}}
	context.Request = httptest.NewRequest(http.MethodPut, "/api/pricing_groups/user_group_defaults/"+group, strings.NewReader(body))
	UpdateUserGroupPricingDefaults(context)
	var response map[string]any
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	return recorder.Code, response
}

func storedTopupRatios(t *testing.T) map[string]float64 {
	t.Helper()
	var option model.Option
	require.NoError(t, model.DB.Where(&model.Option{Key: "TopupGroupRatio"}).First(&option).Error)
	ratios := map[string]float64{}
	require.NoError(t, common.UnmarshalJsonStr(option.Value, &ratios))
	return ratios
}

func TestUserGroupDefaultsTopupOnlyKeepsTemplate(t *testing.T) {
	setupUserGroupSettingsTest(t, `{"default":1}`)
	require.NoError(t, model.DB.Create(&model.PricingGroup{
		Name:           "vip",
		DefaultRatio:   1.5,
		Status:         model.PricingGroupStatusEnabled,
		UserSelectable: true,
	}).Error)

	code, response := callUpdateUserGroupSettings(t, common.RoleRootUser, "default", `{"group_names":["vip"]}`)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, true, response["success"])

	// 只改充值倍率：请求里没有 group_names，模板必须原样保留。
	code, response = callUpdateUserGroupSettings(t, common.RoleRootUser, "default", `{"topup_ratio":0.8}`)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, true, response["success"])

	templates, err := model.ListUserGroupPricingTemplates()
	require.NoError(t, err)
	assert.Equal(t, []string{"vip"}, templates["default"])
	assert.Equal(t, 0.8, storedTopupRatios(t)["default"])
}

func TestUserGroupDefaultsDoesNotReportDefaultAsOrphan(t *testing.T) {
	db := setupPricingGroupControllerTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.PricingGroup{}, &model.UserPricingGroup{}))
	model.InitColumnRefs()
	t.Cleanup(model.InitColumnRefs)
	_, _, err := model.SaveUserGroupPricingTemplate("default", nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _, err := model.SaveUserGroupPricingTemplate("default", nil)
		require.NoError(t, err)
	})

	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Request = httptest.NewRequest("GET", "/api/pricing_groups/user_group_defaults", nil)
	GetUserGroupPricingDefaults(context)

	var response struct {
		Success bool `json:"success"`
		Data    struct {
			Rows         []userGroupDefaultsRow `json:"rows"`
			OrphanGroups []string               `json:"orphan_groups"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	assert.True(t, response.Success)
	require.Len(t, response.Data.Rows, 1)
	assert.Equal(t, "default", response.Data.Rows[0].UserGroup)
	assert.Empty(t, response.Data.OrphanGroups)
}

// 充值倍率原本只能经 RootAuth 的 /api/option 修改；模板接口对 pricing_group_write
// 开放，非 root 带上 topup_ratio 必须被拒，且不能顺带写入模板。
func TestUserGroupSettingsTopupRequiresRoot(t *testing.T) {
	setupUserGroupSettingsTest(t, `{"default":1}`)

	code, response := callUpdateUserGroupSettings(t, common.RoleAdminUser, "default", `{"group_names":[],"topup_ratio":0.5}`)

	assert.Equal(t, http.StatusForbidden, code)
	assert.Equal(t, false, response["success"])
	assert.Equal(t, map[string]float64{"default": 1}, storedTopupRatios(t))
	assert.Equal(t, 1.0, common.GetTopupGroupRatio("default"))
}

// 非 root 不带 topup_ratio 时仍可保存模板：只收口充值倍率，不影响原有模板权限。
func TestUserGroupSettingsAdminCanSaveTemplateWithoutTopup(t *testing.T) {
	setupUserGroupSettingsTest(t, `{"default":1.5}`)

	code, response := callUpdateUserGroupSettings(t, common.RoleAdminUser, "default", `{"group_names":[]}`)

	assert.Equal(t, http.StatusOK, code)
	assert.Equal(t, true, response["success"])
	assert.Equal(t, map[string]float64{"default": 1.5}, storedTopupRatios(t))
}

func TestUserGroupSettingsTopupWriteAndRemove(t *testing.T) {
	setupUserGroupSettingsTest(t, `{"default":1,"vip":1.2}`)

	code, response := callUpdateUserGroupSettings(t, common.RoleRootUser, "vip", `{"group_names":[],"topup_ratio":0.8}`)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, true, response["success"], "%v", response)
	assert.Equal(t, map[string]float64{"default": 1, "vip": 0.8}, storedTopupRatios(t))
	assert.Equal(t, 0.8, common.GetTopupGroupRatio("vip"), "提交后必须刷新内存，充值链路立即生效")

	// 显式 null：删除该键，充值时回到默认 1。
	code, response = callUpdateUserGroupSettings(t, common.RoleRootUser, "vip", `{"group_names":[],"topup_ratio":null}`)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, true, response["success"], "%v", response)
	assert.Equal(t, map[string]float64{"default": 1}, storedTopupRatios(t))
	assert.Equal(t, 1.0, common.GetTopupGroupRatio("vip"))

	// 字段缺省：不碰充值倍率。
	code, _ = callUpdateUserGroupSettings(t, common.RoleRootUser, "default", `{"group_names":[]}`)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, map[string]float64{"default": 1}, storedTopupRatios(t))
}

// 充值倍率直接决定实付金额：0 / 负数 / 超上限 / 非数字都必须拒绝且不落库。
func TestUserGroupSettingsTopupRejectsOutOfRange(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"zero", `{"group_names":[],"topup_ratio":0}`},
		{"negative", `{"group_names":[],"topup_ratio":-1}`},
		{"above max", `{"group_names":[],"topup_ratio":100.01}`},
		{"string", `{"group_names":[],"topup_ratio":"1.2"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupUserGroupSettingsTest(t, `{"default":1}`)

			_, response := callUpdateUserGroupSettings(t, common.RoleRootUser, "default", tc.body)

			assert.Equal(t, false, response["success"])
			assert.Equal(t, map[string]float64{"default": 1}, storedTopupRatios(t))
			assert.Equal(t, 1.0, common.GetTopupGroupRatio("default"))
		})
	}
}

func TestUserGroupSettingsTopupAcceptsUpperBound(t *testing.T) {
	setupUserGroupSettingsTest(t, `{"default":1}`)

	code, response := callUpdateUserGroupSettings(t, common.RoleRootUser, "default", `{"group_names":[],"topup_ratio":100}`)

	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, true, response["success"], "%v", response)
	assert.Equal(t, 100.0, common.GetTopupGroupRatio("default"))
}

// 充值倍率里已经不对应任何用户分组的键只列出来，不自动删除（root）。
func TestUserGroupSettingsListsTopupOrphansWithoutRemoving(t *testing.T) {
	setupUserGroupSettingsTest(t, `{"default":1,"codex":0.5}`)

	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Set("role", common.RoleRootUser)
	context.Request = httptest.NewRequest(http.MethodGet, "/api/pricing_groups/user_group_defaults", nil)
	GetUserGroupPricingDefaults(context)

	var response struct {
		Success bool `json:"success"`
		Data    struct {
			Rows         []userGroupDefaultsRow `json:"rows"`
			TopupOrphans []topupOrphanRow       `json:"topup_orphans"`
			CanEditTopup bool                   `json:"can_edit_topup"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success)
	assert.Equal(t, []topupOrphanRow{{UserGroup: "codex", TopupRatio: 0.5}}, response.Data.TopupOrphans)
	assert.True(t, response.Data.CanEditTopup)
	require.Len(t, response.Data.Rows, 1)
	require.NotNil(t, response.Data.Rows[0].TopupRatio)
	assert.Equal(t, 1.0, *response.Data.Rows[0].TopupRatio)
	assert.Equal(t, map[string]float64{"default": 1, "codex": 0.5}, storedTopupRatios(t), "列清单不得改动配置")
}

// 充值倍率只有 root 可见：持有 pricing_group_write 的非 root 管理员能打开这个接口，
// 但 row.topup_ratio 与孤儿清单都必须为空，否则等于把定价策略读权一起放开。
func TestUserGroupSettingsHidesTopupRatioFromNonRoot(t *testing.T) {
	setupUserGroupSettingsTest(t, `{"default":1,"codex":0.5}`)

	recorder := httptest.NewRecorder()
	context, _ := gin.CreateTestContext(recorder)
	context.Set("role", common.RoleAdminUser)
	context.Request = httptest.NewRequest(http.MethodGet, "/api/pricing_groups/user_group_defaults", nil)
	GetUserGroupPricingDefaults(context)

	var response struct {
		Success bool `json:"success"`
		Data    struct {
			Rows         []userGroupDefaultsRow `json:"rows"`
			TopupOrphans []topupOrphanRow       `json:"topup_orphans"`
			CanEditTopup bool                   `json:"can_edit_topup"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &response))
	require.True(t, response.Success)
	assert.False(t, response.Data.CanEditTopup)
	assert.Empty(t, response.Data.TopupOrphans)
	require.Len(t, response.Data.Rows, 1)
	assert.Nil(t, response.Data.Rows[0].TopupRatio, "非 root 不得读到充值倍率")
	assert.Equal(t, map[string]float64{"default": 1, "codex": 0.5}, storedTopupRatios(t))
}

func TestClearTopupOrphanRequiresRoot(t *testing.T) {
	setupUserGroupSettingsTest(t, `{"default":1,"codex":0.5}`)

	call := func(role int) int {
		recorder := httptest.NewRecorder()
		context, _ := gin.CreateTestContext(recorder)
		context.Set("role", role)
		context.Params = gin.Params{{Key: "group", Value: "codex"}}
		context.Request = httptest.NewRequest(http.MethodDelete, "/api/pricing_groups/topup_orphans/codex", nil)
		ClearTopupOrphan(context)
		return recorder.Code
	}

	assert.Equal(t, http.StatusForbidden, call(common.RoleAdminUser))
	assert.Equal(t, map[string]float64{"default": 1, "codex": 0.5}, storedTopupRatios(t))

	assert.Equal(t, http.StatusOK, call(common.RoleRootUser))
	assert.Equal(t, map[string]float64{"default": 1}, storedTopupRatios(t))
	assert.Equal(t, 1.0, common.GetTopupGroupRatio("codex"))
}
