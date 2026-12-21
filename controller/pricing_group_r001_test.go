package controller

// R001-T2 实跑（测试A）：按 D:\test\r001\test-design-T2.md 补齐。
//
// 被测：controller/pricing_group.go:51（管理端分组列表）、:379（用户分组设置页）、
// :698（保存后缺货告警）三处循环前一次 model.ListPricingGroupsWithRoutableModels()
// 集合查询、循环内查 map，替代逐组 CheckPricingGroupAvailability。
//
// 契约（与技术负责人/产品终验裁定）：
//   - 列表页/设置页批量查询错误 → ApiError（HTTP 200 + success:false）；
//   - 保存后批量查询错误 → success=true + 保存已持久化 + **仅缺货告警整批跳过
//     （warnings=[]）** + disabled_warnings 继续计算（含停用组） + cost_warnings 正常；
//     旧实现逐组查询「单组失败仅跳过该组」与「缺货告警整批跳过」不完全等价，
//     登记为已知行为差异；「停用告警一并跳过」为实现偏差（产品终验裁定，已修正）。
//   - has_ability = 集合内 true / 集合外 false（缺失键=false）；停用分组恒 false；
//     auto 不进集合（HasAbility=len(GetAutoGroups())>0 独立口径）。
// 错误注入首选 DROP TABLE abilities（前序查询不依赖该表，已核）。

import (
	"fmt"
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

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// setupR001ControllerDB 内存 SQLite 夹具：users/pricing_groups/user_pricing_groups/
// channels/abilities/logs（审计异步写兜底）；还原全局 DB/类型/Redis/AutoGroups。
func setupR001ControllerDB(t *testing.T) *gorm.DB {
	t.Helper()

	// 成本/停用告警文案走 i18n.T：没有初始化时 go-i18n 的 bundle 为 nil 会直接 panic。
	// 同包其他测试文件各自调了 Init，但这只在本文件的测试恰好排在它们之后时才算数，
	// 单独 -run 本文件就会炸。这里显式初始化，摆脱对执行顺序的依赖。
	require.NoError(t, i18n.Init())

	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousMainType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
	previousRedis := common.RedisEnabled
	previousAuto := setting.AutoGroups2JsonString()
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousMainType, previousLogType)
		common.RedisEnabled = previousRedis
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(previousAuto))
		model.InitColumnRefs()
		model.InvalidatePricingGroupCaches()
	})
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	model.InitColumnRefs()

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	model.DB = db
	model.LOG_DB = db

	require.NoError(t, db.AutoMigrate(
		&model.User{}, &model.PricingGroup{}, &model.UserPricingGroup{},
		&model.Channel{}, &model.Ability{}, &model.Log{},
	))
	model.InvalidatePricingGroupCaches()

	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func seedR001Group(t *testing.T, db *gorm.DB, name string, status int, ratio, costRatio float64) {
	t.Helper()
	require.NoError(t, db.Create(&model.PricingGroup{
		Name: name, Description: "desc-" + name, DefaultRatio: ratio,
		Status: status, UserSelectable: true, CostRatio: costRatio,
	}).Error)
}

func seedR001Channel(t *testing.T, db *gorm.DB, group, models string, status int) model.Channel {
	t.Helper()
	channel := model.Channel{
		Name: "ch-" + group, Key: "key-" + group, Group: group,
		Models: models, Status: status, Type: constant.ChannelTypeOpenAI,
	}
	require.NoError(t, db.Create(&channel).Error)
	return channel
}

func seedR001User(t *testing.T, db *gorm.DB, id int, group string, role int) {
	t.Helper()
	require.NoError(t, db.Create(&model.User{
		Id: id, Username: fmt.Sprintf("r001_u%d", id), AffCode: fmt.Sprintf("r001_aff%d", id),
		Role: role, Group: group, Status: common.UserStatusEnabled,
	}).Error)
}

func seedR001Grant(t *testing.T, db *gorm.DB, userID int, groupName string, visible, isDefault bool, mode string, override, spread *float64) {
	t.Helper()
	require.NoError(t, db.Create(&model.UserPricingGroup{
		UserId: userID, GroupName: groupName, Visible: visible, IsDefault: isDefault,
		PricingMode: mode, RatioOverride: override, RatioSpread: spread,
	}).Error)
}

func callR001AdminList(t *testing.T) (int, map[string]interface{}) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("id", 9001)
	c.Set("role", common.RoleRootUser)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/pricing_groups/", nil)
	GetPricingGroupsAdmin(c)
	var resp map[string]interface{}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &resp))
	return w.Code, resp
}

func callR001SettingsPage(t *testing.T, targetUserID int) (int, map[string]interface{}) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("id", 9001)
	c.Set("role", common.RoleRootUser)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(targetUserID)}}
	c.Request = httptest.NewRequest(http.MethodGet, "/api/user/1/pricing_groups", nil)
	GetUserPricingGroupsAdmin(c)
	var resp map[string]interface{}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &resp))
	return w.Code, resp
}

func callR001Save(t *testing.T, targetUserID int, body string) (int, map[string]interface{}) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Set("id", 9001)
	c.Set("role", common.RoleRootUser)
	c.Params = gin.Params{{Key: "id", Value: fmt.Sprint(targetUserID)}}
	c.Request = httptest.NewRequest(http.MethodPut, "/api/user/1/pricing_groups", strings.NewReader(body))
	UpdateUserPricingGroupsAdmin(c)
	var resp map[string]interface{}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &resp))
	return w.Code, resp
}

func r001StringSlice(t *testing.T, resp map[string]interface{}, key string) []string {
	t.Helper()
	raw, _ := resp[key].([]interface{})
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		if s, ok := item.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

// TC-01（P0）列表页批量查询错误 → ApiError（HTTP 200 + success:false）。
func TestR001ControllerListPageBatchErrorReturnsApiError(t *testing.T) {
	db := setupR001ControllerDB(t)
	seedR001Group(t, db, "g1", model.PricingGroupStatusEnabled, 1, 0)
	seedR001Group(t, db, "g2", model.PricingGroupStatusEnabled, 1, 0)
	channel := seedR001Channel(t, db, "g1", "m-a", common.ChannelStatusEnabled)
	require.NoError(t, db.Create(&model.Ability{
		Group: "g1", Model: "m-a", ChannelId: channel.Id, Enabled: true,
	}).Error)

	// 错误注入：批量可用性查询依赖 abilities 表，前序查询不依赖。
	require.NoError(t, db.Migrator().DropTable("abilities"))

	code, resp := callR001AdminList(t)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, false, resp["success"], "批量查询错误必须走 ApiError（success=false）")
	assert.NotEmpty(t, resp["message"], "ApiError 应携带错误信息")
}

// TC-02（P0）设置页批量查询错误 → ApiError。
func TestR001ControllerSettingsPageBatchErrorReturnsApiError(t *testing.T) {
	db := setupR001ControllerDB(t)
	seedR001Group(t, db, "g1", model.PricingGroupStatusEnabled, 1, 0)
	seedR001User(t, db, 1, "default", common.RoleCommonUser)
	seedR001Grant(t, db, 1, "g1", true, true, "", nil, nil)

	require.NoError(t, db.Migrator().DropTable("abilities"))

	code, resp := callR001SettingsPage(t, 1)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, false, resp["success"], "设置页批量查询错误必须走 ApiError")
}

// TC-03（P0）保存后批量查询错误 → success=true + 保存持久化 + **仅缺货告警跳过（warnings=[]）**
// + 停用告警与成本告警继续计算。
//
// 产品终验裁定口径（2026-12-12）：批量错误只跳过缺货 warnings 的整批计算；
// disabled_warnings 与 cost_warnings 不依赖批量查询、必须继续计算。
// 「把停用告警一并跳过」是实现偏差，非产品核准；本用例按修正后的正确口径断言。
// 旧实现逐组查询「单组失败仅跳过该组」与本口径不完全等价（缺货告警整批 vs 单组），
// 该差异仍登记为已知行为差异；停用/成本告警在新旧实现下均正常计算。
func TestR001ControllerSaveBatchErrorSkipsWarningsButSaves(t *testing.T) {
	db := setupR001ControllerDB(t)
	seedR001Group(t, db, "g1", model.PricingGroupStatusEnabled, 1, 0)
	seedR001Group(t, db, "g2", model.PricingGroupStatusEnabled, 1, 2) // 成本线 2，用于成本告警
	seedR001Group(t, db, "g3", model.PricingGroupStatusDisabled, 1, 0)
	seedR001User(t, db, 1, "default", common.RoleCommonUser)
	seedR001Grant(t, db, 1, "g1", true, true, "", nil, nil)
	seedR001Grant(t, db, 1, "g2", true, false, "", nil, nil)
	seedR001Grant(t, db, 1, "g3", true, false, "", nil, nil)

	require.NoError(t, db.Migrator().DropTable("abilities"))

	body := `{"version":0,"rows":[
		{"group_name":"g1","visible":true,"is_default":true,"pricing_mode":"fixed","ratio_override":1.2},
		{"group_name":"g2","visible":true,"is_default":false,"pricing_mode":"fixed","ratio_override":1},
		{"group_name":"g3","visible":true,"is_default":false,"pricing_mode":"fixed"}
	]}`
	code, resp := callR001Save(t, 1, body)

	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, true, resp["success"], "批量告警查询错误不得影响保存成功")
	assert.Empty(t, r001StringSlice(t, resp, "warnings"), "批量错误 → 缺货告警整批无法计算（空，产品核准口径）")
	assert.Equal(t, []string{"g3"}, r001StringSlice(t, resp, "disabled_warnings"),
		"停用告警不依赖批量查询，必须继续计算并包含 g3（修正后口径）")
	costWarnings := r001StringSlice(t, resp, "cost_warnings")
	assert.Len(t, costWarnings, 1, "成本告警不依赖批量查询，应正常计算")
	assert.Contains(t, costWarnings[0], "g2", "成本告警应命中 g2（1 < 成本线 2）")

	// 保存已持久化：g1 默认+固定 1.2；g2 固定 1；g3 保持可见。
	rows, err := model.GetUserPricingGroups(1)
	require.NoError(t, err)
	byGroup := make(map[string]model.UserPricingGroup, len(rows))
	for _, row := range rows {
		byGroup[row.GroupName] = row
	}
	require.Contains(t, byGroup, "g1")
	assert.True(t, byGroup["g1"].Visible && byGroup["g1"].IsDefault)
	assert.Equal(t, 1.2, *byGroup["g1"].RatioOverride)
	require.Contains(t, byGroup, "g2")
	assert.Equal(t, 1.0, *byGroup["g2"].RatioOverride)
	require.Contains(t, byGroup, "g3")
	assert.True(t, byGroup["g3"].Visible)
}

// TC-04（P1）四态 warnings 全成对照（不注入错误）：有货/无货/停用/auto 跳过。
func TestR001ControllerWarningsFourStateControl(t *testing.T) {
	db := setupR001ControllerDB(t)
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["autoA"]`))
	seedR001Group(t, db, "g1", model.PricingGroupStatusEnabled, 1, 0)
	seedR001Group(t, db, "g2", model.PricingGroupStatusEnabled, 1, 2)
	seedR001Group(t, db, "g3", model.PricingGroupStatusDisabled, 1, 0)
	channel := seedR001Channel(t, db, "g1", "m-a", common.ChannelStatusEnabled)
	require.NoError(t, db.Create(&model.Ability{
		Group: "g1", Model: "m-a", ChannelId: channel.Id, Enabled: true,
	}).Error)
	seedR001User(t, db, 1, "default", common.RoleCommonUser)
	seedR001Grant(t, db, 1, "g1", true, true, "", nil, nil)
	seedR001Grant(t, db, 1, "g2", true, false, "", nil, nil)
	seedR001Grant(t, db, 1, "g3", true, false, "", nil, nil)
	seedR001Grant(t, db, 1, "auto", true, false, "", nil, nil)

	body := `{"version":0,"rows":[
		{"group_name":"g1","visible":true,"is_default":true,"pricing_mode":"fixed"},
		{"group_name":"g2","visible":true,"is_default":false,"pricing_mode":"fixed","ratio_override":1},
		{"group_name":"g3","visible":true,"is_default":false,"pricing_mode":"fixed"},
		{"group_name":"auto","visible":true,"is_default":false,"pricing_mode":"fixed"}
	]}`
	code, resp := callR001Save(t, 1, body)

	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, true, resp["success"])
	assert.Equal(t, []string{"g2"}, r001StringSlice(t, resp, "warnings"), "仅无货的 g2 应进缺货告警")
	assert.Equal(t, []string{"g3"}, r001StringSlice(t, resp, "disabled_warnings"), "仅停用的 g3 应进停用告警")
	costWarnings := r001StringSlice(t, resp, "cost_warnings")
	assert.Len(t, costWarnings, 1)
	assert.Contains(t, costWarnings[0], "g2", "g2（1 < 成本线 2）应进成本告警")
	// auto 不进任何告警列表（skip 不变）。
	for _, key := range []string{"warnings", "disabled_warnings", "cost_warnings"} {
		assert.NotContains(t, r001StringSlice(t, resp, key), "auto", "auto 不得出现在 %s", key)
	}
}

// TC-05（P1）列表页输出保持 · 逐字段黄金断言（has_ability 四口径：有货/无货/停用/渠道停用）。
func TestR001ControllerListPageGoldenFields(t *testing.T) {
	db := setupR001ControllerDB(t)
	seedR001Group(t, db, "g1", model.PricingGroupStatusEnabled, 1, 0)   // 有货
	seedR001Group(t, db, "g2", model.PricingGroupStatusEnabled, 1.5, 0) // 无货（无能力）
	seedR001Group(t, db, "g3", model.PricingGroupStatusDisabled, 2, 0)  // 停用（有能力也不可用）
	seedR001Group(t, db, "g4", model.PricingGroupStatusEnabled, 3, 0)   // 渠道停用 → 不可用

	ch1 := seedR001Channel(t, db, "g1", "m-a", common.ChannelStatusEnabled)
	ch3 := seedR001Channel(t, db, "g3", "m-c", common.ChannelStatusEnabled)
	ch4 := seedR001Channel(t, db, "g4", "m-d", common.ChannelStatusManuallyDisabled)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "g1", Model: "m-a", ChannelId: ch1.Id, Enabled: true},
		{Group: "g3", Model: "m-c", ChannelId: ch3.Id, Enabled: true},
		{Group: "g4", Model: "m-d", ChannelId: ch4.Id, Enabled: true},
	}).Error)

	// 统计：g1 绑定 2 用户、点差 1 用户；g2 绑定 1 用户。
	seedR001User(t, db, 1, "default", common.RoleCommonUser)
	seedR001User(t, db, 2, "default", common.RoleCommonUser)
	seedR001User(t, db, 3, "default", common.RoleCommonUser)
	spread := 0.1
	seedR001Grant(t, db, 1, "g1", true, true, "spread", nil, &spread)
	seedR001Grant(t, db, 2, "g1", true, false, "fixed", nil, nil)
	seedR001Grant(t, db, 3, "g2", true, true, "fixed", nil, nil)

	code, resp := callR001AdminList(t)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, true, resp["success"])
	raw, _ := resp["data"].([]interface{})
	require.Len(t, raw, 4, "列表应含全部 4 个分组")

	rows := make(map[string]map[string]interface{}, 4)
	for _, item := range raw {
		row, ok := item.(map[string]interface{})
		require.True(t, ok)
		rows[row["name"].(string)] = row
	}

	assert.Equal(t, true, rows["g1"]["has_ability"], "g1 有货（启用渠道+能力）")
	assert.Equal(t, 1, int(rows["g1"]["channel_count"].(float64)))
	assert.Equal(t, 1, int(rows["g1"]["model_count"].(float64)))
	assert.Equal(t, 1, int(rows["g1"]["spread_user_count"].(float64)))
	assert.Equal(t, 2, int(rows["g1"]["bound_user_count"].(float64)))

	assert.Equal(t, false, rows["g2"]["has_ability"], "g2 无能力 → false")
	assert.Equal(t, false, rows["g3"]["has_ability"], "g3 停用 → false（停用组口径）")
	assert.Equal(t, false, rows["g4"]["has_ability"], "g4 渠道停用 → false（启用渠道过滤）")

	assert.Equal(t, "desc-g2", rows["g2"]["description"], "分组字段原样")
	assert.Equal(t, 1.5, rows["g2"]["default_ratio"].(float64))
	assert.Equal(t, int(model.PricingGroupStatusEnabled), int(rows["g2"]["status"].(float64)))
	assert.Equal(t, true, rows["g2"]["user_selectable"])
	assert.Equal(t, 0.0, rows["g2"]["cost_ratio"].(float64))
}

// TC-06（P2）设置页输出保持 · 逐字段黄金断言 + auto 独立口径 + version/allow_zero_ratio 不变。
func TestR001ControllerSettingsPageGoldenFields(t *testing.T) {
	db := setupR001ControllerDB(t)
	require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["autoA"]`))
	seedR001Group(t, db, "g1", model.PricingGroupStatusEnabled, 1, 0)
	seedR001Group(t, db, "g2", model.PricingGroupStatusDisabled, 1.5, 0)
	channel := seedR001Channel(t, db, "g1", "m-a", common.ChannelStatusEnabled)
	seedR001Channel(t, db, "g2", "m-b", common.ChannelStatusEnabled)
	require.NoError(t, db.Create(&[]model.Ability{
		{Group: "g1", Model: "m-a", ChannelId: channel.Id, Enabled: true},
		{Group: "g2", Model: "m-b", ChannelId: channel.Id, Enabled: true},
	}).Error)

	seedR001User(t, db, 1, "default", common.RoleCommonUser)
	seedR001User(t, db, 2, "default", common.RoleCommonUser)
	spread := 0.1
	override := 1.2
	seedR001Grant(t, db, 1, "g1", true, true, "spread", nil, &spread)
	seedR001Grant(t, db, 1, "g2", true, false, "fixed", &override, nil)
	seedR001Grant(t, db, 2, "g1", true, false, "fixed", nil, nil)

	code, resp := callR001SettingsPage(t, 1)
	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, true, resp["success"])
	assert.EqualValues(t, 0, resp["version"], "version 应为用户当前版本")
	assert.Equal(t, pricing_group_setting.IsAllowZeroRatioEnabled(), resp["allow_zero_ratio"])

	raw, _ := resp["data"].([]interface{})
	rows := make(map[string]map[string]interface{}, len(raw))
	for _, item := range raw {
		row, ok := item.(map[string]interface{})
		require.True(t, ok)
		rows[row["group_name"].(string)] = row
	}

	g1 := rows["g1"]
	assert.Equal(t, "desc-g1", g1["description"])
	assert.Equal(t, 1.0, g1["default_ratio"].(float64))
	assert.Equal(t, int(model.PricingGroupStatusEnabled), int(g1["status"].(float64)))
	assert.Equal(t, true, g1["user_selectable"])
	assert.Equal(t, true, g1["visible"])
	assert.Equal(t, true, g1["is_default"])
	assert.Equal(t, pricing_group_setting.PricingModeSpread, g1["pricing_mode"])
	assert.Equal(t, true, g1["has_ability"], "g1 有货")
	assert.Equal(t, 1, int(g1["channel_count"].(float64)))
	assert.Equal(t, 1, int(g1["model_count"].(float64)))
	assert.Equal(t, 1, int(g1["spread_user_count"].(float64)))
	assert.Equal(t, 2, int(g1["bound_user_count"].(float64)))
	effective := mathRound2(1.0 + 0.1)
	assert.InDelta(t, effective, g1["effective_ratio"].(float64), 0.0001, "点差生效倍率")

	g2 := rows["g2"]
	assert.Equal(t, false, g2["has_ability"], "停用组即使有能力也 false")
	assert.Equal(t, true, g2["visible"], "授权行保持可见")
	assert.Equal(t, 1.2, g2["effective_ratio"].(float64), "固定倍率生效值")

	auto := rows["auto"]
	require.NotNil(t, auto, "AutoGroups 非空时应带出 auto 行")
	assert.Equal(t, true, auto["has_ability"], "auto 独立口径 = len(AutoGroups)>0，与批量集合无关")
}

// TC-07（P2）auto 跳过与独立口径两态：AutoGroups 空 → 无 auto 行；非空 → auto 行 has_ability=true
// 且不进任何告警（配合 TC-04/TC-06 覆盖）。
func TestR001ControllerAutoRowIndependentOfBatchSet(t *testing.T) {
	t.Run("AutoGroups 空无 auto 行", func(t *testing.T) {
		db := setupR001ControllerDB(t)
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(`[]`))
		seedR001Group(t, db, "g1", model.PricingGroupStatusEnabled, 1, 0)
		seedR001User(t, db, 1, "default", common.RoleCommonUser)
		seedR001Grant(t, db, 1, "g1", true, true, "", nil, nil)

		code, resp := callR001SettingsPage(t, 1)
		require.Equal(t, http.StatusOK, code)
		raw, _ := resp["data"].([]interface{})
		for _, item := range raw {
			row, ok := item.(map[string]interface{})
			require.True(t, ok)
			assert.NotEqual(t, "auto", row["group_name"], "AutoGroups 空且无 auto 授权行时不得出现 auto 行")
		}
	})
	t.Run("AutoGroups 非空 auto 独立口径", func(t *testing.T) {
		db := setupR001ControllerDB(t)
		require.NoError(t, setting.UpdateAutoGroupsByJsonString(`["autoA"]`))
		seedR001Group(t, db, "g1", model.PricingGroupStatusEnabled, 1, 0)
		seedR001User(t, db, 1, "default", common.RoleCommonUser)
		seedR001Grant(t, db, 1, "g1", true, true, "", nil, nil)

		code, resp := callR001SettingsPage(t, 1)
		require.Equal(t, http.StatusOK, code)
		raw, _ := resp["data"].([]interface{})
		found := false
		for _, item := range raw {
			row, ok := item.(map[string]interface{})
			require.True(t, ok)
			if row["group_name"] == "auto" {
				found = true
				assert.Equal(t, true, row["has_ability"],
					"auto 独立口径：AutoGroups 非空即 true，与 abilities 集合无关（本夹具无 auto 组能力）")
			}
		}
		assert.True(t, found, "AutoGroups 非空应带出 auto 行")
	})
}

func mathRound2(v float64) float64 {
	return float64(int(v*10000+0.5)) / 10000
}
