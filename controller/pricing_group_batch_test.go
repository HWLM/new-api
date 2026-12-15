package controller

// BUG-056 批量接口接口级验收（测试A）。
//
// 被测接口：PUT /api/option/legacy-group-batch（optionRoute + middleware.RootAuth，
// router/api-router.go:287）。controller/pricing_group_batch.go 四字段 required +
// 校验链（GroupRatio≥0、UserUsableGroups/TopupGroupRatio 必须可反序列化、
// UserGroupVisibleGroups 键/值非空且组内去重），全部通过后才经
// model.UpdateOptionsBulk 单事务落库（键映射：UserGroupVisibleGroups →
// "group_ratio_setting.user_group_visible_groups"）。
//
// 契约断言（与技术负责人确认，不迁就实现）：
//  1. 全成：四字段合法整体提交 → 200，四键全部更新且值正确（DB + 旧运行时 map）。
//  2. 半写不存在：任一字段非法 → 400，四键整体保持原值，不允许部分写入。
//  3. RootAuth：无凭据 → 401；非 root 凭据 → 403。
//  4. 重复提交幂等：同 payload 二次提交结果一致（覆盖式），每键一行、无中间混合态。

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const (
	batchKeyGroupRatio    = "GroupRatio"
	batchKeyUsableGroups  = "UserUsableGroups"
	batchKeyTopupRatio    = "TopupGroupRatio"
	batchKeyVisibleGroups = "group_ratio_setting.user_group_visible_groups"
)

var batchAllKeys = []string{batchKeyGroupRatio, batchKeyUsableGroups, batchKeyTopupRatio, batchKeyVisibleGroups}

// setupPricingGroupBatchDB 内存 SQLite 夹具：users/options/logs 三表；
// 还原全局运行时状态（OptionMap 与四个旧配置 map），保证用例间不串扰。
func setupPricingGroupBatchDB(t *testing.T) *gorm.DB {
	t.Helper()

	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousMainType, previousLogType := common.MainDatabaseType(), common.LogDatabaseType()
	previousRedis := common.RedisEnabled
	previousOptionMap := common.OptionMap
	previousGroupRatio := ratio_setting.GroupRatio2JSONString()
	previousUsableGroups := setting.UserUsableGroups2JSONString()
	previousTopupRatio := common.TopupGroupRatio2JSONString()
	previousVisibleGroups := ratio_setting.UserGroupVisibleGroups2JSONString()
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetDatabaseTypes(previousMainType, previousLogType)
		common.RedisEnabled = previousRedis
		common.OptionMapRWMutex.Lock()
		common.OptionMap = previousOptionMap
		common.OptionMapRWMutex.Unlock()
		_ = ratio_setting.UpdateGroupRatioByJSONString(previousGroupRatio)
		_ = setting.UpdateUserUsableGroupsByJSONString(previousUsableGroups)
		_ = common.UpdateTopupGroupRatioByJSONString(previousTopupRatio)
		_ = ratio_setting.UpdateUserGroupVisibleGroupsByJSONString(previousVisibleGroups)
		model.InitColumnRefs()
		model.InvalidatePricingCache()
	})
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	model.InitColumnRefs()

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	model.DB = db
	model.LOG_DB = db

	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Option{}, &model.Log{}, &model.PricingGroup{}, &model.UserPricingGroup{}))
	// updateOptionMap 会写 common.OptionMap；InitOptionMap 同时从 options 表回填，
	// 必须在 model.DB 就位、options 表迁移完成之后调用。
	model.InitOptionMap()
	model.InvalidatePricingCache()

	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

func seedBatchOptionRows(t *testing.T, db *gorm.DB, values map[string]string) {
	t.Helper()
	for key, value := range values {
		require.NoError(t, db.Create(&model.Option{Key: key, Value: value}).Error)
	}
}

// batchOptionValues 返回四键当前 DB 值（不存在记 ""），用于断言「整体回滚/整体提交」。
func batchOptionValues(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	result := make(map[string]string, len(batchAllKeys))
	for _, key := range batchAllKeys {
		var option model.Option
		err := db.Where("key = ?", key).First(&option).Error
		if errors.Is(err, gorm.ErrRecordNotFound) {
			result[key] = ""
			continue
		}
		require.NoError(t, err)
		result[key] = option.Value
	}
	return result
}

func batchOptionRowCount(t *testing.T, db *gorm.DB, key string) int64 {
	t.Helper()
	var count int64
	require.NoError(t, db.Model(&model.Option{}).Where("key = ?", key).Count(&count).Error)
	return count
}

func seedBatchUserWithToken(t *testing.T, db *gorm.DB, id int, username, accessToken string, role int) string {
	t.Helper()
	require.NoError(t, db.Create(&model.User{
		Id:          id,
		Username:    username,
		Role:        role,
		Status:      common.UserStatusEnabled,
		AccessToken: &accessToken,
	}).Error)
	return accessToken
}

func newBatchLegacyGroupRouter() *gin.Engine {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.PUT("/api/option/legacy-group-batch", middleware.RootAuth(), BatchUpdateLegacyGroupOptions)
	return router
}

// callBatchLegacyGroupOptions 走真实路由（含 RootAuth）发一次批量保存请求。
func callBatchLegacyGroupOptions(t *testing.T, router *gin.Engine, accessToken, body string) (int, map[string]interface{}) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPut, "/api/option/legacy-group-batch", strings.NewReader(body))
	if accessToken != "" {
		req.Header.Set("Authorization", "Bearer "+accessToken)
	}
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	var resp map[string]interface{}
	if len(w.Body.Bytes()) > 0 {
		require.NoError(t, common.Unmarshal(w.Body.Bytes(), &resp))
	}
	return w.Code, resp
}

// batchPayload 把四个 JSON 字符串组装成请求体（内层 JSON 统一转义）。
func batchPayload(groupRatio, usableGroups, topupRatio, visibleGroups string) string {
	encode := func(v string) string {
		raw, err := common.Marshal(v)
		if err != nil {
			panic(err)
		}
		return string(raw)
	}
	return fmt.Sprintf(`{"GroupRatio":%s,"UserUsableGroups":%s,"TopupGroupRatio":%s,"UserGroupVisibleGroups":%s}`,
		encode(groupRatio), encode(usableGroups), encode(topupRatio), encode(visibleGroups))
}

func unmarshalFloatMap(t *testing.T, raw string) map[string]float64 {
	t.Helper()
	result := make(map[string]float64)
	require.NoError(t, common.UnmarshalJsonStr(raw, &result))
	return result
}

// ① 全成：四字段合法整体提交 → 200，DB 四键与旧运行时 map 全部更新且值正确。
func TestBug056BatchAllFourKeysCommitted(t *testing.T) {
	db := setupPricingGroupBatchDB(t)
	router := newBatchLegacyGroupRouter()
	rootToken := seedBatchUserWithToken(t, db, 810001, "qa056-root", "qa056rootpat001", common.RoleRootUser)

	old := map[string]string{
		batchKeyGroupRatio:    `{"default":1}`,
		batchKeyUsableGroups:  `{"default":"默认"}`,
		batchKeyTopupRatio:    `{"default":1}`,
		batchKeyVisibleGroups: `{"default":["default"]}`,
	}
	seedBatchOptionRows(t, db, old)

	body := batchPayload(
		`{"default":1,"vip":1.5}`,
		`{"default":"默认","vip":"VIP"}`,
		`{"default":1.2}`,
		`{"default":["default","vip"]}`,
	)
	code, resp := callBatchLegacyGroupOptions(t, router, rootToken, body)

	require.Equal(t, http.StatusOK, code)
	assert.Equal(t, true, resp["success"], "响应应 success=true: %v", resp)

	want := map[string]string{
		batchKeyGroupRatio:    `{"default":1,"vip":1.5}`,
		batchKeyUsableGroups:  `{"default":"默认","vip":"VIP"}`,
		batchKeyTopupRatio:    `{"default":1.2}`,
		batchKeyVisibleGroups: `{"default":["default","vip"]}`,
	}
	got := batchOptionValues(t, db)
	for _, key := range batchAllKeys {
		assert.Equal(t, want[key], got[key], "键 %s 落库值应与提交一致", key)
		assert.EqualValues(t, 1, batchOptionRowCount(t, db, key), "键 %s 应保持单行（覆盖式）", key)
	}

	// 旧运行时 map 同步（056 契约：只写旧四字段+同步旧运行时 map）。
	assert.Equal(t, 1.5, ratio_setting.GetGroupRatioCopy()["vip"], "内存 GroupRatio 应同步 vip=1.5")
	assert.Equal(t, "VIP", setting.GetUserUsableGroupsCopy()["vip"], "内存 UserUsableGroups 应同步 vip=VIP")
	assert.Equal(t, 1.2, unmarshalFloatMap(t, common.TopupGroupRatio2JSONString())["default"], "内存 TopupGroupRatio 应同步 default=1.2")
	visible := make(map[string][]string)
	require.NoError(t, common.UnmarshalJsonStr(ratio_setting.UserGroupVisibleGroups2JSONString(), &visible))
	assert.Equal(t, []string{"default", "vip"}, visible["default"], "内存 UserGroupVisibleGroups 应同步")
}

// ② 半写不存在：任一字段非法 → 400，且四键整体保持原值（整体回滚，无部分写入）。
func TestBug056BatchInvalidFieldRollsBackAllKeys(t *testing.T) {
	old := map[string]string{
		batchKeyGroupRatio:    `{"default":1}`,
		batchKeyUsableGroups:  `{"default":"默认"}`,
		batchKeyTopupRatio:    `{"default":1}`,
		batchKeyVisibleGroups: `{"default":["default"]}`,
	}
	valid := map[string]string{
		batchKeyGroupRatio:    `{"default":1,"vip":1.5}`,
		batchKeyUsableGroups:  `{"default":"默认","vip":"VIP"}`,
		batchKeyTopupRatio:    `{"default":1.2}`,
		batchKeyVisibleGroups: `{"default":["default","vip"]}`,
	}

	cases := []struct {
		name string
		body string
	}{
		{"缺失 TopupGroupRatio 键", batchPayload(valid[batchKeyGroupRatio], valid[batchKeyUsableGroups], ``, valid[batchKeyVisibleGroups])},
		{"TopupGroupRatio 类型错", batchPayload(valid[batchKeyGroupRatio], valid[batchKeyUsableGroups], `{"default":"abc"}`, valid[batchKeyVisibleGroups])},
		{"GroupRatio 负数", batchPayload(`{"default":-1}`, valid[batchKeyUsableGroups], valid[batchKeyTopupRatio], valid[batchKeyVisibleGroups])},
		{"UserGroupVisibleGroups 空组名", batchPayload(valid[batchKeyGroupRatio], valid[batchKeyUsableGroups], valid[batchKeyTopupRatio], `{"default":[""]}`)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupPricingGroupBatchDB(t)
			router := newBatchLegacyGroupRouter()
			rootToken := seedBatchUserWithToken(t, db, 810001, "qa056-root", "qa056rootpat001", common.RoleRootUser)
			seedBatchOptionRows(t, db, old)

			// 请求前四份旧运行时 map 快照：非法提交不得在内存侧产生任何半写。
			beforeGroupRatio := ratio_setting.GroupRatio2JSONString()
			beforeUsable := setting.UserUsableGroups2JSONString()
			beforeTopup := common.TopupGroupRatio2JSONString()
			beforeVisible := ratio_setting.UserGroupVisibleGroups2JSONString()

			code, resp := callBatchLegacyGroupOptions(t, router, rootToken, tc.body)

			require.Equal(t, http.StatusBadRequest, code, "非法字段必须 400，而非 200/500：%v", resp)
			assert.Equal(t, false, resp["success"], "响应应 success=false")

			got := batchOptionValues(t, db)
			for _, key := range batchAllKeys {
				assert.Equal(t, old[key], got[key], "键 %s 必须保持原值（整体回滚，无半写）", key)
			}
			// 内存侧四份旧运行时 map 同样不得被部分派发。
			assert.Equal(t, beforeGroupRatio, ratio_setting.GroupRatio2JSONString(), "内存 GroupRatio 不应被部分更新")
			assert.Equal(t, beforeUsable, setting.UserUsableGroups2JSONString(), "内存 UserUsableGroups 不应被部分更新")
			assert.Equal(t, beforeTopup, common.TopupGroupRatio2JSONString(), "内存 TopupGroupRatio 不应被部分更新")
			assert.Equal(t, beforeVisible, ratio_setting.UserGroupVisibleGroups2JSONString(), "内存 UserGroupVisibleGroups 不应被部分更新")
		})
	}
}

// ③ RootAuth 拒绝：无凭据 → 401；非 root（admin）凭据 → 403；四键保持原值。
func TestBug056BatchRootAuthRejectsNonRoot(t *testing.T) {
	old := map[string]string{
		batchKeyGroupRatio:    `{"default":1}`,
		batchKeyUsableGroups:  `{"default":"默认"}`,
		batchKeyTopupRatio:    `{"default":1}`,
		batchKeyVisibleGroups: `{"default":["default"]}`,
	}
	body := batchPayload(`{"default":2}`, `{"default":"新"}`, `{"default":2}`, `{"default":["default"]}`)

	cases := []struct {
		name        string
		accessToken string
		wantCode    int
	}{
		{"无凭据", "", http.StatusUnauthorized},
		{"admin 凭据", "qa056adminpat001", http.StatusForbidden},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupPricingGroupBatchDB(t)
			router := newBatchLegacyGroupRouter()
			seedBatchUserWithToken(t, db, 810002, "qa056-admin", "qa056adminpat001", common.RoleAdminUser)
			seedBatchOptionRows(t, db, old)

			code, resp := callBatchLegacyGroupOptions(t, router, tc.accessToken, body)

			require.Equal(t, tc.wantCode, code, "非 root 调用必须被 RootAuth 拒绝：%v", resp)
			got := batchOptionValues(t, db)
			for _, key := range batchAllKeys {
				assert.Equal(t, old[key], got[key], "键 %s 在鉴权拒绝时不得被修改", key)
			}
		})
	}
}

// ④ 重复提交幂等：同 payload 二次提交，第二次结果=第一次（覆盖式落库），
// 每键单行、不产生中间混合态。
func TestBug056BatchRepeatSubmitIdempotent(t *testing.T) {
	db := setupPricingGroupBatchDB(t)
	router := newBatchLegacyGroupRouter()
	rootToken := seedBatchUserWithToken(t, db, 810001, "qa056-root", "qa056rootpat001", common.RoleRootUser)

	old := map[string]string{
		batchKeyGroupRatio:    `{"default":1}`,
		batchKeyUsableGroups:  `{"default":"默认"}`,
		batchKeyTopupRatio:    `{"default":1}`,
		batchKeyVisibleGroups: `{"default":["default"]}`,
	}
	seedBatchOptionRows(t, db, old)

	body := batchPayload(
		`{"default":1,"vip":1.5}`,
		`{"default":"默认","vip":"VIP"}`,
		`{"default":1.2}`,
		`{"default":["default","vip"]}`,
	)

	code1, resp1 := callBatchLegacyGroupOptions(t, router, rootToken, body)
	require.Equal(t, http.StatusOK, code1, "首次提交应 200：%v", resp1)
	first := batchOptionValues(t, db)

	code2, resp2 := callBatchLegacyGroupOptions(t, router, rootToken, body)
	require.Equal(t, http.StatusOK, code2, "二次提交应 200：%v", resp2)
	second := batchOptionValues(t, db)

	for _, key := range batchAllKeys {
		assert.Equal(t, first[key], second[key], "键 %s 二次提交结果应与第一次一致", key)
		assert.EqualValues(t, 1, batchOptionRowCount(t, db, key), "键 %s 应保持单行，不产生重复行/混合态", key)
	}
	assert.Equal(t, `{"default":1,"vip":1.5}`, second[batchKeyGroupRatio], "最终值应等于提交载荷（覆盖式）")
}
