// R-012 合并测试文件（测试A，2026-12-23）：由 credit_confirmation_r001_test.go + credit_confirmation_r009_test.go + credit_confirmation_r010_test.go + credit_confirmation_t011b_test.go + r004_confirmation_readonly_test.go 合并而来。
// 只合并未改断言语义；生产代码零改动。
package controller

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// ===== 来自 credit_confirmation_r001_test.go =====
// R-001 T-011 历史确认/冻结/启用接口验收测试（测试A，2026-12-17）。
//
// 被测：controller/credit_confirmation.go 四接口 + 权限矩阵（真实既有中间件）。
// 契约依据：D:\test\契约-授信.md v1.0 §4（历史确认接口 2026-12-17 裁定）/§5。
// 只写测试：不改生产、不改既有断言、不 commit/push。
// 注：写入口冻结接入（T-016）未做，测试中模拟版本变化的直插行仅用于版本校验路径验证。

func setupR001ConfirmationDB(t *testing.T) *gorm.DB {
	t.Helper()
	gin.SetMode(gin.TestMode)
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	common.BatchUpdateEnabled = false

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	model.DB, model.LOG_DB = db, db

	require.NoError(t, db.AutoMigrate(
		&model.User{}, &model.Log{}, &model.Option{}, &model.CreditRecord{},
		&model.CasbinRule{}, &model.AuthzRole{},
	))
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func r001ConfSeedCredit(t *testing.T, db *gorm.DB, userId, recordType int, amount float64, cycleNo int) {
	t.Helper()
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: userId, Type: recordType, Amount: amount, CycleNo: cycleNo,
	}).Error)
}

func r001ConfGet(t *testing.T, db *gorm.DB) (int, map[string]interface{}) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/credit_stats/confirmation", nil)
	c.Set("id", 1)
	c.Set("role", common.RoleAdminUser)
	GetCreditConfirmation(c)
	var resp map[string]interface{}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	return w.Code, resp
}

func r001ConfPost(t *testing.T, db *gorm.DB, path, body string) (int, map[string]interface{}) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Set("id", 1)
	c.Set("role", common.RoleAdminUser)
	switch path {
	case "/api/credit_stats/confirmation/freeze":
		FreezeCreditConfirmation(c)
	case "/api/credit_stats/confirmation/confirm":
		ConfirmCreditConfirmation(c)
	case "/api/credit_stats/confirmation/enable":
		EnableCreditConfirmation(c)
	}
	var resp map[string]interface{}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	return w.Code, resp
}

// 清单+版本：count/max_id；争议标记（历史回款超授信后又授信且净额>0）；超回无争议；已确认标记。
func TestR001ConfirmationListVersionAndRows(t *testing.T) {
	db := setupR001ConfirmationDB(t)
	// U1 普通未结清：授信 200、回款 120 → outstanding 80，无争议
	r001ConfSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 200, 0)
	r001ConfSeedCredit(t, db, 1, model.CreditRecordTypeRepayment, 120, 0)
	// U2 超回无后续授信：授信 100、回款 130 → excess 30，非争议
	r001ConfSeedCredit(t, db, 2, model.CreditRecordTypeCredit, 100, 0)
	r001ConfSeedCredit(t, db, 2, model.CreditRecordTypeRepayment, 130, 0)
	// U3 争议：授信 100、回款 130、再授信 50（回款超授信后又授信且净额 20>0）
	r001ConfSeedCredit(t, db, 3, model.CreditRecordTypeCredit, 100, 0)
	r001ConfSeedCredit(t, db, 3, model.CreditRecordTypeRepayment, 130, 0)
	r001ConfSeedCredit(t, db, 3, model.CreditRecordTypeCredit, 50, 0)
	// U4 已有正轮（已确认标记）
	r001ConfSeedCredit(t, db, 4, model.CreditRecordTypeCredit, 100, 1)

	code, resp := r001ConfGet(t, db)
	assert.Equal(t, http.StatusOK, code)
	require.True(t, resp["success"].(bool))
	data := resp["data"].(map[string]interface{})
	version := data["version"].(map[string]interface{})
	assert.Equal(t, float64(8), version["count"].(float64))
	maxID := int(version["max_id"].(float64))
	assert.GreaterOrEqual(t, maxID, 8)

	rows := data["rows"].([]interface{})
	assert.Len(t, rows, 4)
	byID := make(map[int]map[string]interface{}, 4)
	for _, r := range rows {
		row := r.(map[string]interface{})
		byID[int(row["user_id"].(float64))] = row
	}
	assert.InDelta(t, 80.0, byID[1]["outstanding"].(float64), 1e-9)
	assert.InDelta(t, 30.0, byID[2]["excess"].(float64), 1e-9)
	assert.False(t, byID[2]["disputed"].(bool), "超回无后续授信不算争议")
	assert.True(t, byID[3]["disputed"].(bool), "回款超授信后又授信且净额>0 应标记争议")
	assert.True(t, byID[4]["confirmed"].(bool), "已有正轮应标记已确认")
}

// freeze：写三 Option、幂等、缺省冻结态。
func TestR001ConfirmationFreezeIdempotentAndDefaultFrozen(t *testing.T) {
	db := setupR001ConfirmationDB(t)
	r001ConfSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 200, 0)
	r001ConfSeedCredit(t, db, 1, model.CreditRecordTypeRepayment, 120, 0)

	// 缺省：未启用=冻结
	var enabled bool
	require.NoError(t, model.DB.Transaction(func(tx *gorm.DB) error {
		var err error
		enabled, _, _, err = model.CreditConfirmationState(tx)
		return err
	}))
	assert.False(t, enabled)
	frozen, err := model.CreditFrozenCheck(model.DB)
	require.NoError(t, err)
	assert.True(t, frozen, "缺省未启用应为冻结")

	code, resp := r001ConfPost(t, db, "/api/credit_stats/confirmation/freeze", "{}")
	assert.Equal(t, http.StatusOK, code)
	v1 := resp["data"].(map[string]interface{})["version"].(map[string]interface{})

	// 重复 freeze 幂等：版本一致
	code, resp2 := r001ConfPost(t, db, "/api/credit_stats/confirmation/freeze", "{}")
	assert.Equal(t, http.StatusOK, code)
	v2 := resp2["data"].(map[string]interface{})["version"].(map[string]interface{})
	assert.Equal(t, v1["count"], v2["count"])
	assert.Equal(t, v1["max_id"], v2["max_id"])

	// Option 落库：enabled=false、fill_version、disputed 列表
	var enabledOpt, fillOpt, disputedOpt model.Option
	require.NoError(t, db.Where("key = ?", "credit_v4_enabled").First(&enabledOpt).Error)
	assert.Equal(t, "false", enabledOpt.Value)
	require.NoError(t, db.Where("key = ?", "credit_fill_version").First(&fillOpt).Error)
	assert.Contains(t, fillOpt.Value, `"count"`)
	require.NoError(t, db.Where("key = ?", "credit_v4_disputed_user_ids").First(&disputedOpt).Error)
	assert.Equal(t, "[]", disputedOpt.Value)
}

// confirm：版本一致回填 cycle0→1；重复幂等；版本不符/快照变化 409 零写；争议拒绝；未知用户 400。
func TestR001ConfirmationConfirmBackfillAndGuards(t *testing.T) {
	db := setupR001ConfirmationDB(t)
	r001ConfSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 200, 0)
	r001ConfSeedCredit(t, db, 1, model.CreditRecordTypeRepayment, 120, 0)
	// U3 争议
	r001ConfSeedCredit(t, db, 3, model.CreditRecordTypeCredit, 100, 0)
	r001ConfSeedCredit(t, db, 3, model.CreditRecordTypeRepayment, 130, 0)
	r001ConfSeedCredit(t, db, 3, model.CreditRecordTypeCredit, 50, 0)

	_, resp := r001ConfPost(t, db, "/api/credit_stats/confirmation/freeze", "{}")
	version := resp["data"].(map[string]interface{})["version"]
	versionJSON, _ := json.Marshal(version)

	// 确认 U1 → 回填
	code, _ := r001ConfPost(t, db, "/api/credit_stats/confirmation/confirm",
		fmt.Sprintf(`{"version":%s,"user_ids":[1]}`, versionJSON))
	assert.Equal(t, http.StatusOK, code)
	var rows []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", 1).Find(&rows).Error)
	for _, r := range rows {
		assert.Equal(t, 1, r.CycleNo, "U1 无争议批量确认后 cycle0 应回填为 1")
	}

	// 重复确认幂等
	code, _ = r001ConfPost(t, db, "/api/credit_stats/confirmation/confirm",
		fmt.Sprintf(`{"version":%s,"user_ids":[1]}`, versionJSON))
	assert.Equal(t, http.StatusOK, code)

	// 请求版本不符 → 409 零写
	badVersion := `{"count":0,"max_id":0}`
	code, resp3 := r001ConfPost(t, db, "/api/credit_stats/confirmation/confirm",
		fmt.Sprintf(`{"version":%s,"user_ids":[1]}`, badVersion))
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "CREDIT_CONFIRMATION_VERSION_CONFLICT", resp3["code"])

	// 未知用户（版本仍一致时）→ 400 CREDIT_CONFIRMATION_INVALID_USER
	code, resp4 := r001ConfPost(t, db, "/api/credit_stats/confirmation/confirm",
		fmt.Sprintf(`{"version":%s,"user_ids":[999]}`, versionJSON))
	assert.Equal(t, http.StatusBadRequest, code)
	assert.Equal(t, "CREDIT_CONFIRMATION_INVALID_USER", resp4["code"])

	// 快照后新增行（模拟版本变化）→ 409 零写（版本冲突优先于用户校验）
	r001ConfSeedCredit(t, db, 5, model.CreditRecordTypeCredit, 10, 0)
	code, resp5 := r001ConfPost(t, db, "/api/credit_stats/confirmation/confirm",
		fmt.Sprintf(`{"version":%s,"user_ids":[5]}`, versionJSON))
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "CREDIT_CONFIRMATION_VERSION_CONFLICT", resp5["code"])
	var u5 []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", 5).Find(&u5).Error)
	assert.Equal(t, 0, u5[0].CycleNo, "版本冲突必须零写")

	// 争议用户拒绝批量
	code, _ = r001ConfPost(t, db, "/api/credit_stats/confirmation/confirm",
		fmt.Sprintf(`{"version":%s,"user_ids":[3]}`, versionJSON))
	assert.Equal(t, http.StatusConflict, code)
	var u3 []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", 3).Find(&u3).Error)
	for _, r := range u3 {
		assert.Equal(t, 0, r.CycleNo, "争议客户不得回填")
	}
}

// enable：全部非争议确认后 200；COUNT/MAX 不变；重复幂等；未确认用户 409；版本变化 409。
func TestR001ConfirmationEnable(t *testing.T) {
	db := setupR001ConfirmationDB(t)
	r001ConfSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 200, 0)
	r001ConfSeedCredit(t, db, 1, model.CreditRecordTypeRepayment, 120, 0)
	r001ConfSeedCredit(t, db, 2, model.CreditRecordTypeCredit, 100, 0)
	r001ConfSeedCredit(t, db, 2, model.CreditRecordTypeRepayment, 130, 0)

	_, resp := r001ConfPost(t, db, "/api/credit_stats/confirmation/freeze", "{}")
	version := resp["data"].(map[string]interface{})["version"]
	versionJSON, _ := json.Marshal(version)

	// 有未确认用户 → 409（R-009 #8 新业务码：存在未确认客户启用=UNCONFIRMED；旧通用码 VERSION_CONFLICT 已细分）
	code, resp2 := r001ConfPost(t, db, "/api/credit_stats/confirmation/enable", "{}")
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "CREDIT_CONFIRMATION_UNCONFIRMED", resp2["code"])

	// 全部非争议确认
	code, _ = r001ConfPost(t, db, "/api/credit_stats/confirmation/confirm",
		fmt.Sprintf(`{"version":%s,"user_ids":[1,2]}`, versionJSON))
	assert.Equal(t, http.StatusOK, code)

	// enable → 200；enabled=true；COUNT/MAX 不变
	var before struct {
		Count int64
		MaxID int
	}
	require.NoError(t, model.DB.Model(&model.CreditRecord{}).Select("COUNT(*) AS count, COALESCE(MAX(id),0) AS max_id").Scan(&before).Error)
	code, _ = r001ConfPost(t, db, "/api/credit_stats/confirmation/enable", "{}")
	assert.Equal(t, http.StatusOK, code)
	var enabledOpt model.Option
	require.NoError(t, db.Where("key = ?", "credit_v4_enabled").First(&enabledOpt).Error)
	assert.Equal(t, "true", enabledOpt.Value)
	var after struct {
		Count int64
		MaxID int
	}
	require.NoError(t, model.DB.Model(&model.CreditRecord{}).Select("COUNT(*) AS count, COALESCE(MAX(id),0) AS max_id").Scan(&after).Error)
	assert.Equal(t, before.Count, after.Count, "enable 不得改变 COUNT/MAX")
	assert.Equal(t, before.MaxID, after.MaxID)

	// 重复 enable 幂等
	code, _ = r001ConfPost(t, db, "/api/credit_stats/confirmation/enable", "{}")
	assert.Equal(t, http.StatusOK, code)
}

// enable 版本变化 → 409；CH → 403 CREDIT_CH_UNSUPPORTED 且状态不启用。
func TestR001ConfirmationEnableGuards(t *testing.T) {
	db := setupR001ConfirmationDB(t)
	r001ConfSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 200, 0)
	r001ConfSeedCredit(t, db, 1, model.CreditRecordTypeRepayment, 120, 0)

	_, resp := r001ConfPost(t, db, "/api/credit_stats/confirmation/freeze", "{}")
	version := resp["data"].(map[string]interface{})["version"]
	versionJSON, _ := json.Marshal(version)
	_, _ = r001ConfPost(t, db, "/api/credit_stats/confirmation/confirm",
		fmt.Sprintf(`{"version":%s,"user_ids":[1]}`, versionJSON))

	// 快照后新增行 → enable 409
	r001ConfSeedCredit(t, db, 5, model.CreditRecordTypeCredit, 10, 0)
	code, resp2 := r001ConfPost(t, db, "/api/credit_stats/confirmation/enable", "{}")
	assert.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "CREDIT_CONFIRMATION_VERSION_CONFLICT", resp2["code"])
	var enabledOpt model.Option
	require.NoError(t, db.Where("key = ?", "credit_v4_enabled").First(&enabledOpt).Error)
	assert.Equal(t, "false", enabledOpt.Value, "冲突时不得启用")

	// CH 部署 → 403 CREDIT_CH_UNSUPPORTED（主库状态改变前拒绝）
	prevLogType := common.LogDatabaseType()
	common.SetLogDatabaseType(common.DatabaseTypeClickHouse)
	defer common.SetLogDatabaseType(prevLogType)
	code, resp3 := r001ConfPost(t, db, "/api/credit_stats/confirmation/enable", "{}")
	assert.Equal(t, http.StatusForbidden, code)
	assert.Equal(t, "CREDIT_CH_UNSUPPORTED", resp3["code"])
	require.NoError(t, db.Where("key = ?", "credit_v4_enabled").First(&enabledOpt).Error)
	assert.Equal(t, "false", enabledOpt.Value)
}

// 争议 Option 隔离：disputed 列表只含争议用户。
func TestR001ConfirmationDisputedOptionIsolation(t *testing.T) {
	db := setupR001ConfirmationDB(t)
	r001ConfSeedCredit(t, db, 2, model.CreditRecordTypeCredit, 100, 0)
	r001ConfSeedCredit(t, db, 2, model.CreditRecordTypeRepayment, 130, 0)
	r001ConfSeedCredit(t, db, 3, model.CreditRecordTypeCredit, 100, 0)
	r001ConfSeedCredit(t, db, 3, model.CreditRecordTypeRepayment, 130, 0)
	r001ConfSeedCredit(t, db, 3, model.CreditRecordTypeCredit, 50, 0)

	code, _ := r001ConfPost(t, db, "/api/credit_stats/confirmation/freeze", "{}")
	assert.Equal(t, http.StatusOK, code)
	var disputedOpt model.Option
	require.NoError(t, db.Where("key = ?", "credit_v4_disputed_user_ids").First(&disputedOpt).Error)
	assert.Equal(t, "[3]", disputedOpt.Value, "争议隔离清单只应含 U3")
}

// 权限矩阵：GET=组级 AdminAuth（未登录 401）；写接口=RequirePermission(CreditStatsConfirmationEdit)
// —— DefaultRoles=nil：root 放行、普通管理员默认 403、显式授权后放行。
func TestR001ConfirmationPermissionMatrix(t *testing.T) {
	_ = setupR001ConfirmationDB(t)
	prevMaster := common.IsMasterNode
	common.IsMasterNode = true
	t.Cleanup(func() { common.IsMasterNode = prevMaster })
	require.NoError(t, authz.Init(model.DB))

	// GET 未登录 → 401（真实 AdminAuth）
	{
		engine := gin.New()
		engine.GET("/api/credit_stats/confirmation", middleware.AdminAuth(), GetCreditConfirmation)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/credit_stats/confirmation", nil))
		assert.Equal(t, http.StatusUnauthorized, w.Code)
	}

	newEngine := func(uid, role int) *gin.Engine {
		engine := gin.New()
		engine.Use(func(c *gin.Context) {
			c.Set("id", uid)
			c.Set("role", role)
		})
		engine.POST("/api/credit_stats/confirmation/freeze",
			middleware.RequirePermission(authz.CreditStatsConfirmationEdit), FreezeCreditConfirmation)
		return engine
	}
	post := func(e *gin.Engine) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/credit_stats/confirmation/freeze",
			strings.NewReader("{}")))
		return w
	}

	// 普通用户 → 403
	assert.Equal(t, http.StatusForbidden, post(newEngine(5, common.RoleCommonUser)).Code)
	// 普通管理员（无显式授权，DefaultRoles=nil）→ 403
	assert.Equal(t, http.StatusForbidden, post(newEngine(6, common.RoleAdminUser)).Code)
	// root → 放行（到达 handler 返回业务码 200）
	assert.Equal(t, http.StatusOK, post(newEngine(8, common.RoleRootUser)).Code)
	// 显式授权管理员 → 放行
	require.NoError(t, authz.SetUserPermissions(7, authz.PermissionsMap{
		authz.ResourceCreditStats: {authz.ActionCreditStatsConfirmationEdit: true},
	}))
	assert.Equal(t, http.StatusOK, post(newEngine(7, common.RoleAdminUser)).Code)
}

// ===== 来自 credit_confirmation_r009_test.go =====
// T-064 R-009 后端红测先行（测试A，2026-12-22）——3 确认容差、8 确认四业务码。
//
// 契约依据（技术负责人 R-009 拆解）：
// 3：creditConfirmationList crossed 判定 running < -creditAmountTolerance；Outstanding |x|<=容差归 0、
//    >容差才计、<−容差计 Excess；Disputed 用容差后 Outstanding>0。
//    锚点：cycle0 授信 100.01 → 回款 300.03 → 授信 200.02 → 净 0 不判 Disputed。
// 8：CREDIT_CONFIRMATION_NOT_FROZEN（stored==""）、CREDIT_CONFIRMATION_VERSION_CONFLICT（真版本变化）、
//    CREDIT_CONFIRMATION_DISPUTED、CREDIT_CONFIRMATION_UNCONFIRMED。
// 红基线预期：3 残差 4.3e-14>0 → Disputed=true（红）；8 stored==""、争议、未确认当前均返回
//    VERSION_CONFLICT（红）；真版本变化 VERSION_CONFLICT（绿守卫）。
// 只写测试：不改生产、不改既有测试、不 commit/push。

// r009ConfirmationDB：Option+CreditRecord 迁移，不带启用态。
func r009ConfirmationDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.CreditRecord{}))
	return db
}

func r009ConfirmationPost(t *testing.T, handler func(*gin.Context), body string) (int, map[string]interface{}) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/credit_stats/confirmation", strings.NewReader(body))
	c.Set("id", 1)
	c.Set("role", common.RoleRootUser)
	handler(c)
	var resp map[string]interface{}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	return w.Code, resp
}

// TC-R009-03：分币净额 0（100.01→300.03→200.02）→ Outstanding 按容差归 0、不判争议、不计超额。
func TestR009ConfirmationPennyNetZeroNotDisputed(t *testing.T) {
	db := r009ConfirmationDB(t)
	require.NoError(t, db.Create(&model.User{Id: 1, Username: "r009-conf", AffCode: "r009-conf"}).Error)
	for _, rec := range []model.CreditRecord{
		{UserId: 1, Type: model.CreditRecordTypeCredit, CycleNo: 0, Amount: 100.01},
		{UserId: 1, Type: model.CreditRecordTypeRepayment, CycleNo: 0, Amount: 300.03},
		{UserId: 1, Type: model.CreditRecordTypeCredit, CycleNo: 0, Amount: 200.02},
	} {
		require.NoError(t, db.Create(&rec).Error)
	}
	_, rows, err := creditConfirmationList(db)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, 0.0, rows[0].Outstanding, "净额残差（≈4.3e-14）必须按容差归 0")
	assert.False(t, rows[0].Disputed, "净 0 不得判争议（当前残差>0 判 Disputed 为红）")
	assert.Equal(t, 0.0, rows[0].Excess, "净 0 不得计超额")
}

// TC-R009-08a：无冻结快照（stored==""）直接确认/启用 → CREDIT_CONFIRMATION_NOT_FROZEN。
func TestR009ConfirmationNotFrozenBusinessCode(t *testing.T) {
	r009ConfirmationDB(t)
	code, resp := r009ConfirmationPost(t, ConfirmCreditConfirmation,
		`{"version":{"count":0,"max_id":0},"user_ids":[1]}`)
	require.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "CREDIT_CONFIRMATION_NOT_FROZEN", resp["code"], "当前返回 VERSION_CONFLICT 为红")

	code2, resp2 := r009ConfirmationPost(t, EnableCreditConfirmation, "")
	require.Equal(t, http.StatusConflict, code2)
	assert.Equal(t, "CREDIT_CONFIRMATION_NOT_FROZEN", resp2["code"], "当前返回 VERSION_CONFLICT 为红")
}

// TC-R009-08b（守卫）：真版本变化 → CREDIT_CONFIRMATION_VERSION_CONFLICT（前后语义一致）。
func TestR009ConfirmationVersionConflictGuard(t *testing.T) {
	db := r009ConfirmationDB(t)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: 1, Type: model.CreditRecordTypeCredit, CycleNo: 0, Amount: 100,
	}).Error)
	_, _ = r009ConfirmationPost(t, FreezeCreditConfirmation, "")
	code, resp := r009ConfirmationPost(t, ConfirmCreditConfirmation,
		`{"version":{"count":999,"max_id":999},"user_ids":[1]}`)
	require.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "CREDIT_CONFIRMATION_VERSION_CONFLICT", resp["code"])
}

// TC-R009-08c：争议客户批量确认 → CREDIT_CONFIRMATION_DISPUTED。
func TestR009ConfirmationDisputedBusinessCode(t *testing.T) {
	db := r009ConfirmationDB(t)
	for _, rec := range []model.CreditRecord{
		{UserId: 1, Type: model.CreditRecordTypeCredit, CycleNo: 0, Amount: 100},
		{UserId: 1, Type: model.CreditRecordTypeRepayment, CycleNo: 0, Amount: 150},
		{UserId: 1, Type: model.CreditRecordTypeCredit, CycleNo: 0, Amount: 100},
	} {
		require.NoError(t, db.Create(&rec).Error)
	}
	_, _ = r009ConfirmationPost(t, FreezeCreditConfirmation, "")
	var stored string
	require.NoError(t, db.Model(&model.Option{}).Where("key = ?", "credit_fill_version").
		Pluck("value", &stored).Error)
	var version creditConfirmationVersion
	require.NoError(t, common.UnmarshalJsonStr(stored, &version))
	body, err := json.Marshal(map[string]interface{}{"version": version, "user_ids": []int{1}})
	require.NoError(t, err)
	code, resp := r009ConfirmationPost(t, ConfirmCreditConfirmation, string(body))
	require.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "CREDIT_CONFIRMATION_DISPUTED", resp["code"], "当前返回 VERSION_CONFLICT 为红")
}

// TC-R009-08d：存在未确认（非争议）客户时启用 → CREDIT_CONFIRMATION_UNCONFIRMED。
func TestR009ConfirmationUnconfirmedBusinessCode(t *testing.T) {
	db := r009ConfirmationDB(t)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: 1, Type: model.CreditRecordTypeCredit, CycleNo: 0, Amount: 100,
	}).Error)
	_, _ = r009ConfirmationPost(t, FreezeCreditConfirmation, "")
	code, resp := r009ConfirmationPost(t, EnableCreditConfirmation, "")
	require.Equal(t, http.StatusConflict, code)
	assert.Equal(t, "CREDIT_CONFIRMATION_UNCONFIRMED", resp["code"], "当前返回 VERSION_CONFLICT 为红")
}

// ===== 来自 credit_confirmation_r010_test.go =====
// T-069 R-010 后端红测先行（测试A，2026-12-22）——3 确认相对容差。
//
// 契约（技术负责人 R-010 拆解）：确认交叉/清零容差 = max(1e-9, 1e-12×max(|TotalCredit|,|TotalRepayment|))，
// crossed 与清零共用同一容差。锚点：5 笔各 2,000,000.12 授信 + 回款 10,000,000.60 →
// 浮点残差 ≈1.86e-9 仍须归 0、不判争议（旧固定 1e-9 判 Disputed 为红）。
// 只写测试：不改生产、不改既有测试、不 commit/push。

// TC-R010-03：大额多笔净 0（5×2,000,000.12 vs 10,000,000.60）→ Outstanding 归 0、不判争议。
func TestR010ConfirmationLargeAmountsNetZeroNotDisputed(t *testing.T) {
	db := r009ConfirmationDB(t)
	require.NoError(t, db.Create(&model.User{Id: 1, Username: "r010-conf", AffCode: "r010-conf"}).Error)
	for i := 0; i < 5; i++ {
		require.NoError(t, db.Create(&model.CreditRecord{
			UserId: 1, Type: model.CreditRecordTypeCredit, CycleNo: 0, Amount: 2_000_000.12,
		}).Error)
	}
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: 1, Type: model.CreditRecordTypeRepayment, CycleNo: 0, Amount: 10_000_000.60,
	}).Error)

	_, rows, err := creditConfirmationList(db)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	assert.Equal(t, 0.0, rows[0].Outstanding, "相对容差必须把 1.86e-9 残差归 0")
	assert.False(t, rows[0].Disputed, "大额多笔净 0 不得判争议（当前固定 1e-9 判 Disputed 为红）")
	assert.Equal(t, 0.0, rows[0].Excess, "净 0 不得计超额")
}

// ===== 来自 credit_confirmation_t011b_test.go =====
// 测试B T-011 独立审查配套：边界 / 并发 / 回滚注入 / 权限拒绝验收用例（owner：测试B，2026-12-17）。
//
// 被测：controller/credit_confirmation.go（四接口）、model/credit_tx.go（RunCreditConfirmationTransaction /
// CreditConfirmationState）、router/api-router.go 权限挂载、service/authz/resources_credit_stats.go。
// 契约依据：D:\test\契约-授信.md §4（历史确认接口 2026-12-17 裁定）/§5。
// 只写测试：不改生产、不改开发A/测试A 文件、不 commit/push。

// t011bSetup 隔离 SQLite 文件库：主库多连接（并发 BEGIN IMMEDIATE 竞争）、日志库独立文件（审计不抢主库锁）。
func t011bSetup(t *testing.T) (*gorm.DB, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	mainDB, err := gorm.Open(sqlite.Open(filepath.Join(dir, "t011b-main.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	logDB, err := gorm.Open(sqlite.Open(filepath.Join(dir, "t011b-log.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	for _, db := range []*gorm.DB{mainDB, logDB} {
		sdb, err := db.DB()
		require.NoError(t, err)
		sdb.SetMaxOpenConns(8)
		sdb.SetMaxIdleConns(8)
	}
	prevDB, prevLogDB := model.DB, model.LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	prevRedis, prevMem, prevBatch := common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled
	model.DB, model.LOG_DB = mainDB, logDB
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	common.MemoryCacheEnabled = false
	common.BatchUpdateEnabled = false
	require.NoError(t, mainDB.AutoMigrate(&model.User{}, &model.CreditRecord{}, &model.Option{}))
	require.NoError(t, logDB.AutoMigrate(&model.Log{}))
	require.NoError(t, mainDB.Create(&model.User{
		Id: 1, Username: "t011b_op", AffCode: "t011b_op001", Role: common.RoleAdminUser,
	}).Error)
	t.Cleanup(func() {
		if sdb, err := mainDB.DB(); err == nil {
			_ = sdb.Close()
		}
		if sdb, err := logDB.DB(); err == nil {
			_ = sdb.Close()
		}
		model.DB, model.LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
		common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled = prevRedis, prevMem, prevBatch
	})
	return mainDB, logDB
}

func t011bSeedCredit(t *testing.T, db *gorm.DB, userId, recordType int, amount float64, cycleNo int) {
	t.Helper()
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: userId, Type: recordType, Amount: amount, CycleNo: cycleNo,
	}).Error)
}

type t011bResult struct {
	status int
	body   map[string]interface{}
}

func (r t011bResult) success() bool {
	v, _ := r.body["success"].(bool)
	return v
}

func (r t011bResult) code() string {
	v, _ := r.body["code"].(string)
	return v
}

// t011bDo 直接调用 handler（身份=管理员 id=1）；HTTP 状态与 body 均返回。
func t011bDo(method, path, body string) t011bResult {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	if method == http.MethodGet {
		c.Request = httptest.NewRequest(method, path, nil)
	} else {
		req := httptest.NewRequest(method, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		c.Request = req
	}
	c.Set("id", 1)
	c.Set("role", common.RoleAdminUser)
	switch path {
	case "/api/credit_stats/confirmation":
		GetCreditConfirmation(c)
	case "/api/credit_stats/confirmation/freeze":
		FreezeCreditConfirmation(c)
	case "/api/credit_stats/confirmation/confirm":
		ConfirmCreditConfirmation(c)
	case "/api/credit_stats/confirmation/enable":
		EnableCreditConfirmation(c)
	default:
		panic("t011bDo: unexpected path " + path)
	}
	resp := map[string]interface{}{}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return t011bResult{status: w.Code, body: resp}
}

func t011bFreeze() t011bResult {
	return t011bDo(http.MethodPost, "/api/credit_stats/confirmation/freeze", "{}")
}

func t011bConfirm(versionJSON, userIDsJSON string) t011bResult {
	return t011bDo(http.MethodPost, "/api/credit_stats/confirmation/confirm",
		fmt.Sprintf(`{"version":%s,"user_ids":%s}`, versionJSON, userIDsJSON))
}

func t011bEnable() t011bResult {
	return t011bDo(http.MethodPost, "/api/credit_stats/confirmation/enable", "{}")
}

func t011bGet() t011bResult {
	return t011bDo(http.MethodGet, "/api/credit_stats/confirmation", "")
}

func t011bVersionJSON(t *testing.T, r t011bResult) string {
	t.Helper()
	data, ok := r.body["data"].(map[string]interface{})
	require.True(t, ok, "响应缺少 data: %v", r.body)
	v, ok := data["version"]
	require.True(t, ok, "响应缺少 data.version: %v", r.body)
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return string(b)
}

func t011bOption(t *testing.T, db *gorm.DB, key string) (string, bool) {
	t.Helper()
	var opt model.Option
	err := db.Where("key = ?", key).First(&opt).Error
	if errors.Is(err, gorm.ErrRecordNotFound) {
		return "", false
	}
	require.NoError(t, err)
	return opt.Value, true
}

func t011bCycles(t *testing.T, db *gorm.DB, userId int) []int {
	t.Helper()
	var rows []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", userId).Order("id").Find(&rows).Error)
	out := make([]int, 0, len(rows))
	for _, r := range rows {
		out = append(out, r.CycleNo)
	}
	return out
}

func t011bAuditCount(t *testing.T, logDB *gorm.DB) int64 {
	t.Helper()
	var n int64
	require.NoError(t, logDB.Model(&model.Log{}).Where("type = ?", model.LogTypeManage).Count(&n).Error)
	return n
}

func t011bRunConcurrently(fns ...func() t011bResult) []t011bResult {
	results := make([]t011bResult, len(fns))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, fn := range fns {
		wg.Add(1)
		go func(i int, fn func() t011bResult) {
			defer wg.Done()
			<-start
			results[i] = fn()
		}(i, fn)
	}
	close(start)
	wg.Wait()
	return results
}

// 状态边界：已启用后再次 freeze（幂等重试/误调用）不得把 credit_v4_enabled 写回 false、
// 不得改写 credit_fill_version。允许实现返回 200（幂等返回现有快照）或 409（拒绝重新冻结）。
func TestT011BFreezeAfterEnableMustNotDisable(t *testing.T) {
	db, logDB := t011bSetup(t)
	t011bSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 200, 0)

	freeze := t011bFreeze()
	require.Equal(t, http.StatusOK, freeze.status)
	require.True(t, freeze.success())
	version := t011bVersionJSON(t, freeze)

	confirm := t011bConfirm(version, "[1]")
	require.Equal(t, http.StatusOK, confirm.status)
	require.True(t, confirm.success())
	enable := t011bEnable()
	require.Equal(t, http.StatusOK, enable.status)
	require.True(t, enable.success())

	enabledBefore, ok := t011bOption(t, db, "credit_v4_enabled")
	require.True(t, ok)
	require.Equal(t, "true", enabledBefore)
	snapshotBefore, ok := t011bOption(t, db, "credit_fill_version")
	require.True(t, ok)
	disputedBefore, ok := t011bOption(t, db, "credit_v4_disputed_user_ids")
	require.True(t, ok)
	auditBefore := t011bAuditCount(t, logDB)

	again := t011bFreeze()
	t.Logf("freeze after enable: status=%d success=%v body=%v", again.status, again.success(), again.body)
	enabledAfter, _ := t011bOption(t, db, "credit_v4_enabled")
	snapshotAfter, _ := t011bOption(t, db, "credit_fill_version")
	disputedAfter, _ := t011bOption(t, db, "credit_v4_disputed_user_ids")

	// 契约 §5：已启用后再次冻结 → 409 CREDIT_CONFIRMATION_ENABLED，且零副作用（不写 freeze 审计）。
	assert.Equal(t, http.StatusConflict, again.status, "已启用后 freeze 应 409 拒绝，实际 status=%d body=%v", again.status, again.body)
	assert.Equal(t, "CREDIT_CONFIRMATION_ENABLED", again.code())
	assert.False(t, again.success())
	assert.Equal(t, "true", enabledAfter,
		"已启用后 freeze 不得将 credit_v4_enabled 写回 false（否则已启用系统被静默重新冻结）")
	assert.Equal(t, snapshotBefore, snapshotAfter, "已启用后 freeze 不得覆盖 credit_fill_version 快照")
	assert.Equal(t, disputedBefore, disputedAfter, "已启用后 freeze 不得改写争议清单")
	assert.Equal(t, auditBefore, t011bAuditCount(t, logDB), "被 409 拒绝的 freeze 不得写 freeze 审计")
}

// 状态边界：冻结后历史新增行（版本漂移）→ confirm/enable 必须 409 零写；
// 且应能通过再次 freeze 重新计算版本恢复流程（否则冻结态永久死锁）。
func TestT011BFreezeAfterHistoryChangeRecomputesSnapshot(t *testing.T) {
	db, logDB := t011bSetup(t)
	t011bSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 100, 0)

	freeze1 := t011bFreeze()
	require.Equal(t, http.StatusOK, freeze1.status)
	require.True(t, freeze1.success())
	v1 := t011bVersionJSON(t, freeze1)
	auditAfterFreeze1 := t011bAuditCount(t, logDB)

	// 冻结后新增历史行（T-016 尚未挂接写入口前，回写/补录/乱序交付仍可能产生）。
	t011bSeedCredit(t, db, 2, model.CreditRecordTypeCredit, 50, 0)

	// 旧版本必须被拒绝且零写。
	c1 := t011bConfirm(v1, "[1]")
	assert.Equal(t, http.StatusConflict, c1.status, "快照后新增行 confirm 必须 409")
	assert.Equal(t, "CREDIT_CONFIRMATION_VERSION_CONFLICT", c1.code())
	e1 := t011bEnable()
	assert.Equal(t, http.StatusConflict, e1.status, "快照后新增行 enable 必须 409")
	assert.Equal(t, []int{0}, t011bCycles(t, db, 1), "版本冲突不得回填")
	assert.Equal(t, []int{0}, t011bCycles(t, db, 2), "版本冲突不得回填新行")
	assert.Equal(t, auditAfterFreeze1, t011bAuditCount(t, logDB), "409 拒绝的 confirm/enable 不得写审计")

	// 恢复路径：重新冻结应计算当前 COUNT/MAX（count=2），使操作者可重新核对确认。
	freeze2 := t011bFreeze()
	require.Equal(t, http.StatusOK, freeze2.status)
	require.True(t, freeze2.success())
	v2 := t011bVersionJSON(t, freeze2)
	var got struct {
		Count int64 `json:"count"`
		MaxID int   `json:"max_id"`
	}
	require.NoError(t, json.Unmarshal([]byte(v2), &got))
	t.Logf("freeze2 version=%s (freeze1=%s)", v2, v1)
	assert.Equal(t, int64(2), got.Count, "再次冻结应重算当前历史行数，否则冻结态无法恢复")
	assert.Greater(t, got.MaxID, 0)
	assert.Equal(t, auditAfterFreeze1+1, t011bAuditCount(t, logDB), "成功的重新冻结应各记 1 条审计")

	// 刷新快照后：旧版本仍必须 409 零写（版本保护不回退），新版本确认/启用恢复流程。
	cOld := t011bConfirm(v1, "[1]")
	assert.Equal(t, http.StatusConflict, cOld.status, "刷新后旧版本仍应 409")
	assert.Equal(t, []int{0}, t011bCycles(t, db, 1), "旧版本 409 不回填")

	if got.Count == 2 {
		c2 := t011bConfirm(v2, "[1,2]")
		assert.Equal(t, http.StatusOK, c2.status, "新版本确认应成功")
		assert.True(t, c2.success())
		assert.Equal(t, []int{1}, t011bCycles(t, db, 1))
		assert.Equal(t, []int{1}, t011bCycles(t, db, 2))
		e2 := t011bEnable()
		assert.Equal(t, http.StatusOK, e2.status, "新版本全部确认后应可启用")
		assert.True(t, e2.success())
		enabled, _ := t011bOption(t, db, "credit_v4_enabled")
		assert.Equal(t, "true", enabled)
	}
}

// 输入边界 + 状态机边界：非法入参 400、无快照 409、启用后 confirm 409、空历史可启用、
// 非法/损坏 Option 状态必须失败关闭（不误放行、不误启用）。
func TestT011BConfirmInputAndStateBoundaries(t *testing.T) {
	t.Run("confirm_input_validation_400", func(t *testing.T) {
		db, _ := t011bSetup(t)
		t011bSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 100, 0)
		require.True(t, t011bFreeze().success())

		cases := []struct {
			name string
			body string
		}{
			{"empty_body", ""},
			{"not_json", "not-json"},
			{"missing_version", `{"user_ids":[1]}`},
			{"null_version", `{"version":null,"user_ids":[1]}`},
			{"missing_user_ids", `{"version":{"count":1,"max_id":1}}`},
			{"null_user_ids", `{"version":{"count":1,"max_id":1},"user_ids":null}`},
			{"empty_user_ids", `{"version":{"count":1,"max_id":1},"user_ids":[]}`},
			{"zero_user_id", `{"version":{"count":1,"max_id":1},"user_ids":[0]}`},
			{"negative_user_id", `{"version":{"count":1,"max_id":1},"user_ids":[-3]}`},
			{"string_user_id", `{"version":{"count":1,"max_id":1},"user_ids":["1"]}`},
			{"float_user_id", `{"version":{"count":1,"max_id":1},"user_ids":[1.5]}`},
			{"string_count", `{"version":{"count":"1","max_id":1},"user_ids":[1]}`},
			{"overflow_max_id", `{"version":{"count":1,"max_id":99999999999999999999},"user_ids":[1]}`},
			{"overflow_user_id", `{"version":{"count":1,"max_id":1},"user_ids":[9223372036854775808]}`},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				res := t011bDo(http.MethodPost, "/api/credit_stats/confirmation/confirm", tc.body)
				assert.Equal(t, http.StatusBadRequest, res.status, "body=%s resp=%v", tc.body, res.body)
				assert.False(t, res.success())
			})
		}
		assert.Equal(t, []int{0}, t011bCycles(t, db, 1), "非法入参不得回填")
	})

	t.Run("confirm_and_enable_without_snapshot_409", func(t *testing.T) {
		db, _ := t011bSetup(t)
		t011bSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 100, 0)

		c := t011bConfirm(`{"count":1,"max_id":1}`, "[1]")
		assert.Equal(t, http.StatusConflict, c.status, "未冻结即 confirm 必须 409")
		e := t011bEnable()
		assert.Equal(t, http.StatusConflict, e.status, "未冻结即 enable 必须 409")
		assert.Equal(t, []int{0}, t011bCycles(t, db, 1))
		enabled, _ := t011bOption(t, db, "credit_v4_enabled")
		assert.NotEqual(t, "true", enabled, "无快照不得启用")
	})

	t.Run("confirm_after_enable_409", func(t *testing.T) {
		db, _ := t011bSetup(t)
		t011bSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 100, 0)
		f := t011bFreeze()
		require.True(t, f.success())
		v := t011bVersionJSON(t, f)
		require.Equal(t, http.StatusOK, t011bConfirm(v, "[1]").status)
		require.Equal(t, http.StatusOK, t011bEnable().status)

		again := t011bConfirm(v, "[1]")
		assert.Equal(t, http.StatusConflict, again.status, "已启用后 confirm 必须 409")
		enabled, _ := t011bOption(t, db, "credit_v4_enabled")
		assert.Equal(t, "true", enabled, "拒绝的 confirm 不得改变启用态")
		assert.Equal(t, []int{1}, t011bCycles(t, db, 1))
	})

	t.Run("empty_history_freeze_and_enable", func(t *testing.T) {
		db, _ := t011bSetup(t)
		f := t011bFreeze()
		require.Equal(t, http.StatusOK, f.status)
		require.True(t, f.success())
		var got struct {
			Count int64 `json:"count"`
			MaxID int   `json:"max_id"`
		}
		require.NoError(t, json.Unmarshal([]byte(t011bVersionJSON(t, f)), &got))
		assert.Equal(t, int64(0), got.Count)
		assert.Equal(t, 0, got.MaxID)

		e := t011bEnable()
		assert.Equal(t, http.StatusOK, e.status, "空历史无待确认客户，enable 应允许")
		assert.True(t, e.success())
		enabled, ok := t011bOption(t, db, "credit_v4_enabled")
		require.True(t, ok)
		assert.Equal(t, "true", enabled)

		g := t011bGet()
		assert.Equal(t, http.StatusOK, g.status)
		assert.True(t, g.success())
	})

	t.Run("invalid_enabled_option_fails_closed", func(t *testing.T) {
		db, _ := t011bSetup(t)
		t011bSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 100, 0)
		require.NoError(t, db.Create(&model.Option{Key: "credit_v4_enabled", Value: "garbage"}).Error)

		g := t011bGet()
		assert.False(t, g.success(), "非法开关值必须失败关闭（GET 不得返回成功）")
		f := t011bFreeze()
		assert.False(t, f.success(), "非法开关值下 freeze 必须失败")
		c := t011bConfirm(`{"count":1,"max_id":1}`, "[1]")
		assert.False(t, c.success(), "非法开关值下 confirm 必须失败")
		e := t011bEnable()
		assert.False(t, e.success(), "非法开关值下 enable 必须失败")
		assert.Equal(t, []int{0}, t011bCycles(t, db, 1))
		enabled, _ := t011bOption(t, db, "credit_v4_enabled")
		assert.Equal(t, "garbage", enabled, "失败操作不得改写 Option")
		_, hasSnapshot := t011bOption(t, db, "credit_fill_version")
		assert.False(t, hasSnapshot, "失败 freeze 不得留下快照残留")
	})

	t.Run("invalid_disputed_option_fails_closed", func(t *testing.T) {
		db, _ := t011bSetup(t)
		t011bSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 100, 0)
		require.NoError(t, db.Create(&model.Option{Key: "credit_v4_enabled", Value: "false"}).Error)
		require.NoError(t, db.Create(&model.Option{Key: "credit_fill_version", Value: `{"count":1,"max_id":1}`}).Error)
		require.NoError(t, db.Create(&model.Option{Key: "credit_v4_disputed_user_ids", Value: "not-json"}).Error)

		c := t011bConfirm(`{"count":1,"max_id":1}`, "[1]")
		assert.False(t, c.success(), "争议清单损坏必须报错，不得当作空清单放行")
		e := t011bEnable()
		assert.False(t, e.success(), "争议清单损坏必须阻止启用")
		assert.Equal(t, []int{0}, t011bCycles(t, db, 1))
		enabled, _ := t011bOption(t, db, "credit_v4_enabled")
		assert.Equal(t, "false", enabled)
	})

	t.Run("corrupt_fill_version_fails_closed", func(t *testing.T) {
		db, _ := t011bSetup(t)
		t011bSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 100, 0)
		require.NoError(t, db.Create(&model.Option{Key: "credit_v4_enabled", Value: "false"}).Error)
		require.NoError(t, db.Create(&model.Option{Key: "credit_fill_version", Value: "{bad-json"}).Error)

		c := t011bConfirm(`{"count":1,"max_id":1}`, "[1]")
		assert.False(t, c.success(), "快照损坏必须报错")
		e := t011bEnable()
		assert.False(t, e.success(), "快照损坏必须阻止启用")
		assert.Equal(t, []int{0}, t011bCycles(t, db, 1))
		enabled, _ := t011bOption(t, db, "credit_v4_enabled")
		assert.Equal(t, "false", enabled)
	})
}

// 批次原子性与混合轮：含未知用户/争议用户的批量确认必须整体拒绝零写（不能部分回填）；
// 已有正轮的用户（含混合 cycle0/cycle1 行）跳过回填；争议客户保持 cycle0 且 enable 允许但排除。
func TestT011BConfirmBatchAtomicAndMixedCycle(t *testing.T) {
	db, logDB := t011bSetup(t)
	// U1 普通未结清；U2 争议（回款超授信后又授信且净额>0）；U3 普通；U4 混合（已有 cycle1 + 残余 cycle0）
	t011bSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 200, 0)
	t011bSeedCredit(t, db, 1, model.CreditRecordTypeRepayment, 120, 0)
	t011bSeedCredit(t, db, 2, model.CreditRecordTypeCredit, 100, 0)
	t011bSeedCredit(t, db, 2, model.CreditRecordTypeRepayment, 130, 0)
	t011bSeedCredit(t, db, 2, model.CreditRecordTypeCredit, 50, 0)
	t011bSeedCredit(t, db, 3, model.CreditRecordTypeCredit, 80, 0)
	t011bSeedCredit(t, db, 4, model.CreditRecordTypeCredit, 50, 1)
	t011bSeedCredit(t, db, 4, model.CreditRecordTypeCredit, 20, 0)

	freeze := t011bFreeze()
	require.Equal(t, http.StatusOK, freeze.status)
	require.True(t, freeze.success())
	version := t011bVersionJSON(t, freeze)
	disputedOpt, ok := t011bOption(t, db, "credit_v4_disputed_user_ids")
	require.True(t, ok)
	assert.Equal(t, "[2]", disputedOpt, "争议隔离清单只应含 U2")
	auditBase := t011bAuditCount(t, logDB)

	// 含未知用户 → 400 且整批回滚（不能因 map 顺序先回填 U1 后报错而残留部分写入）。
	invalid := t011bConfirm(version, "[1,999]")
	assert.Equal(t, http.StatusBadRequest, invalid.status)
	assert.Equal(t, "CREDIT_CONFIRMATION_INVALID_USER", invalid.code())
	assert.Equal(t, []int{0, 0}, t011bCycles(t, db, 1), "含未知用户时整批确认必须回滚零写")

	// 含争议用户 → 409 且整批回滚（R-009 #8：业务码细分 DISPUTED）。
	withDisputed := t011bConfirm(version, "[1,2]")
	assert.Equal(t, http.StatusConflict, withDisputed.status)
	assert.Equal(t, "CREDIT_CONFIRMATION_DISPUTED", withDisputed.code())
	assert.Equal(t, []int{0, 0}, t011bCycles(t, db, 1), "含争议用户时整批确认必须回滚零写")
	assert.Equal(t, []int{0, 0, 0}, t011bCycles(t, db, 2))
	assert.Equal(t, auditBase, t011bAuditCount(t, logDB), "失败确认不得写审计")

	// 全部非争议用户仍有未确认（U4 视为已确认行? U4 有 cycle>0 → confirmed=true）→ enable 仍应因 U1/U3 未确认 409。
	premature := t011bEnable()
	assert.Equal(t, http.StatusConflict, premature.status, "尚有非争议客户未确认时 enable 应 409")

	// 正常批量确认 U1、U3（重复 id 去重）。
	okRes := t011bConfirm(version, "[1,3,1]")
	require.Equal(t, http.StatusOK, okRes.status)
	require.True(t, okRes.success())
	assert.Equal(t, []int{1, 1}, t011bCycles(t, db, 1))
	assert.Equal(t, []int{1}, t011bCycles(t, db, 3))
	assert.Equal(t, []int{0, 0, 0}, t011bCycles(t, db, 2), "争议客户不得回填")
	assert.Equal(t, auditBase+1, t011bAuditCount(t, logDB))

	// 重复确认幂等：不报错、不重复审计、不再改数据。
	repeat := t011bConfirm(version, "[1,3]")
	assert.Equal(t, http.StatusOK, repeat.status)
	assert.Equal(t, []int{1, 1}, t011bCycles(t, db, 1))
	assert.Equal(t, []int{1}, t011bCycles(t, db, 3))
	assert.Equal(t, auditBase+2, t011bAuditCount(t, logDB))

	// U4 已有正轮：确认请求幂等跳过，残余 cycle0 行保持 0（契约：该用户无 cycle_no>0 行才回填）。
	u4 := t011bConfirm(version, "[4]")
	assert.Equal(t, http.StatusOK, u4.status)
	assert.Equal(t, []int{1, 0}, t011bCycles(t, db, 4), "已有正轮用户的 cycle0 残余行不得被回填")

	// 全部非争议客户已确认（U2 争议被隔离）→ enable 200。
	enable := t011bEnable()
	require.Equal(t, http.StatusOK, enable.status)
	require.True(t, enable.success())
	enabled, _ := t011bOption(t, db, "credit_v4_enabled")
	assert.Equal(t, "true", enabled)
	assert.Equal(t, []int{0, 0, 0}, t011bCycles(t, db, 2), "启用后争议客户仍保持 cycle0 待人工核对")
	assert.Equal(t, []int{1, 0}, t011bCycles(t, db, 4))

	// 清单可读且标记正确。
	g := t011bGet()
	require.Equal(t, http.StatusOK, g.status)
	require.True(t, g.success())
	data := g.body["data"].(map[string]interface{})
	rows := data["rows"].([]interface{})
	byID := make(map[int]map[string]interface{}, len(rows))
	for _, r := range rows {
		row := r.(map[string]interface{})
		byID[int(row["user_id"].(float64))] = row
	}
	assert.True(t, byID[2]["disputed"].(bool))
	assert.False(t, byID[2]["confirmed"].(bool))
	assert.True(t, byID[1]["confirmed"].(bool))
	assert.True(t, byID[4]["confirmed"].(bool))
}

// 并发：多 freeze 幂等（版本一致、Option 仅 1 行/键）、并发 confirm 分片 + 并发启用，
// 全程无 busy 泄漏到业务错误，最终全量回填且启用态唯一。
func TestT011BConcurrentFreezeConfirmEnable(t *testing.T) {
	db, logDB := t011bSetup(t)
	for uid := 1; uid <= 8; uid++ {
		t011bSeedCredit(t, db, uid, model.CreditRecordTypeCredit, 100, 0)
	}

	// 6 个并发 freeze：全部成功且版本一致；三 Option 各 1 行。
	freezeFns := make([]func() t011bResult, 6)
	for i := range freezeFns {
		freezeFns[i] = t011bFreeze
	}
	freezeResults := t011bRunConcurrently(freezeFns...)
	v0 := t011bVersionJSON(t, freezeResults[0])
	for i, r := range freezeResults {
		require.Equal(t, http.StatusOK, r.status, "并发 freeze[%d] 失败: %v", i, r.body)
		require.True(t, r.success(), "并发 freeze[%d] 失败: %v", i, r.body)
		assert.Equal(t, v0, t011bVersionJSON(t, r), "并发 freeze 必须幂等返回同一版本")
	}
	var optCount int64
	require.NoError(t, db.Model(&model.Option{}).
		Where("key IN ?", []string{"credit_v4_enabled", "credit_fill_version", "credit_v4_disputed_user_ids"}).
		Count(&optCount).Error)
	assert.Equal(t, int64(3), optCount, "并发 freeze 后三项 Option 各只应 1 行")
	enabled, _ := t011bOption(t, db, "credit_v4_enabled")
	assert.Equal(t, "false", enabled)

	// 尚有未确认客户 → enable 409。
	assert.Equal(t, http.StatusConflict, t011bEnable().status)

	// 并发 confirm 两个分片：均成功，无版本冲突/忙错误，最终 8 人全部回填。
	results := t011bRunConcurrently(
		func() t011bResult { return t011bConfirm(v0, "[1,2,3,4]") },
		func() t011bResult { return t011bConfirm(v0, "[5,6,7,8]") },
	)
	for i, r := range results {
		require.Equal(t, http.StatusOK, r.status, "并发 confirm[%d] 失败: %v", i, r.body)
		require.True(t, r.success(), "并发 confirm[%d] 失败: %v", i, r.body)
	}
	for uid := 1; uid <= 8; uid++ {
		assert.Equal(t, []int{1}, t011bCycles(t, db, uid), "U%d 应已回填 cycle=1", uid)
	}
	var recordCount int64
	require.NoError(t, db.Model(&model.CreditRecord{}).Count(&recordCount).Error)
	assert.Equal(t, int64(8), recordCount, "确认回填不得新增/删除流水")

	// 并发 enable：均成功幂等，最终 enabled=true。
	enableFns := make([]func() t011bResult, 5)
	for i := range enableFns {
		enableFns[i] = t011bEnable
	}
	enableResults := t011bRunConcurrently(enableFns...)
	for i, r := range enableResults {
		require.Equal(t, http.StatusOK, r.status, "并发 enable[%d] 失败: %v", i, r.body)
		require.True(t, r.success(), "并发 enable[%d] 失败: %v", i, r.body)
	}
	enabled, _ = t011bOption(t, db, "credit_v4_enabled")
	assert.Equal(t, "true", enabled)
	require.NoError(t, db.Model(&model.CreditRecord{}).Count(&recordCount).Error)
	assert.Equal(t, int64(8), recordCount, "enable 不得改变流水行数")
	assert.GreaterOrEqual(t, t011bAuditCount(t, logDB), int64(6+2+5), "每次成功操作应各记 1 条审计")
}

// 回滚注入：确认中途更新失败 → 整批（含已更新用户）回滚零残留、无审计、可重试；
// freeze 写第三项 Option 失败 → 三项 Option 全回滚；enable 写 true 失败 → 保持 false。
func TestT011BRollbackInjection(t *testing.T) {
	t.Run("confirm_partial_update_failure_rolls_back_whole_batch", func(t *testing.T) {
		db, logDB := t011bSetup(t)
		t011bSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 100, 0)
		t011bSeedCredit(t, db, 2, model.CreditRecordTypeCredit, 100, 0)
		f := t011bFreeze()
		require.True(t, f.success())
		version := t011bVersionJSON(t, f)
		auditBase := t011bAuditCount(t, logDB)

		require.NoError(t, db.Exec(`CREATE TRIGGER t011b_fail_confirm BEFORE UPDATE ON credit_records
			WHEN NEW.cycle_no = 1 AND OLD.user_id = 2
			BEGIN SELECT RAISE(ABORT, 'injected confirm update failure'); END`).Error)

		res := t011bConfirm(version, "[1,2]")
		t.Logf("injected confirm: status=%d body=%v", res.status, res.body)
		assert.False(t, res.success(), "注入更新失败后 confirm 不得返回成功")
		assert.Equal(t, []int{0}, t011bCycles(t, db, 1), "U1 已更新也必须随事务回滚")
		assert.Equal(t, []int{0}, t011bCycles(t, db, 2))
		assert.Equal(t, auditBase, t011bAuditCount(t, logDB), "回滚的确认不得写审计")
		enabled, _ := t011bOption(t, db, "credit_v4_enabled")
		assert.Equal(t, "false", enabled)

		require.NoError(t, db.Exec(`DROP TRIGGER t011b_fail_confirm`).Error)
		retry := t011bConfirm(version, "[1,2]")
		require.Equal(t, http.StatusOK, retry.status, "移除故障后可重试成功: %v", retry.body)
		require.True(t, retry.success())
		assert.Equal(t, []int{1}, t011bCycles(t, db, 1))
		assert.Equal(t, []int{1}, t011bCycles(t, db, 2))
		assert.Equal(t, auditBase+1, t011bAuditCount(t, logDB))
	})

	t.Run("freeze_option_write_failure_rolls_back_all_options", func(t *testing.T) {
		db, logDB := t011bSetup(t)
		t011bSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 100, 0)
		require.NoError(t, db.Exec(`CREATE TRIGGER t011b_fail_freeze BEFORE INSERT ON options
			WHEN NEW.key = 'credit_v4_disputed_user_ids'
			BEGIN SELECT RAISE(ABORT, 'injected freeze option failure'); END`).Error)

		res := t011bFreeze()
		t.Logf("injected freeze: status=%d body=%v", res.status, res.body)
		assert.False(t, res.success(), "注入 Option 写入失败后 freeze 不得返回成功")
		var n int64
		require.NoError(t, db.Model(&model.Option{}).
			Where("key IN ?", []string{"credit_v4_enabled", "credit_fill_version", "credit_v4_disputed_user_ids"}).
			Count(&n).Error)
		assert.Zero(t, n, "freeze 中途失败不得残留 enabled/fill_version 部分写入")
		assert.Zero(t, t011bAuditCount(t, logDB), "回滚的 freeze 不得写审计")

		require.NoError(t, db.Exec(`DROP TRIGGER t011b_fail_freeze`).Error)
		retry := t011bFreeze()
		require.Equal(t, http.StatusOK, retry.status, "移除故障后可重试成功: %v", retry.body)
		require.True(t, retry.success())
		require.NoError(t, db.Model(&model.Option{}).
			Where("key IN ?", []string{"credit_v4_enabled", "credit_fill_version", "credit_v4_disputed_user_ids"}).
			Count(&n).Error)
		assert.Equal(t, int64(3), n)
		assert.Equal(t, int64(1), t011bAuditCount(t, logDB))
	})

	t.Run("enable_write_failure_keeps_disabled", func(t *testing.T) {
		db, logDB := t011bSetup(t)
		t011bSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 100, 0)
		f := t011bFreeze()
		require.True(t, f.success())
		version := t011bVersionJSON(t, f)
		require.Equal(t, http.StatusOK, t011bConfirm(version, "[1]").status)
		auditBase := t011bAuditCount(t, logDB)

		require.NoError(t, db.Exec(`CREATE TRIGGER t011b_fail_enable BEFORE UPDATE ON options
			WHEN NEW.key = 'credit_v4_enabled' AND NEW.value = 'true'
			BEGIN SELECT RAISE(ABORT, 'injected enable update failure'); END`).Error)

		res := t011bEnable()
		t.Logf("injected enable: status=%d body=%v", res.status, res.body)
		assert.False(t, res.success(), "注入启用写入失败后 enable 不得返回成功")
		enabled, _ := t011bOption(t, db, "credit_v4_enabled")
		assert.Equal(t, "false", enabled, "启用失败必须保持未启用")
		assert.Equal(t, auditBase, t011bAuditCount(t, logDB), "回滚的 enable 不得写审计")

		require.NoError(t, db.Exec(`DROP TRIGGER t011b_fail_enable`).Error)
		retry := t011bEnable()
		require.Equal(t, http.StatusOK, retry.status, "移除故障后可重试成功: %v", retry.body)
		require.True(t, retry.success())
		enabled, _ = t011bOption(t, db, "credit_v4_enabled")
		assert.Equal(t, "true", enabled)
		assert.Equal(t, auditBase+1, t011bAuditCount(t, logDB))
	})
}

// 权限：四路由真实挂载链（AdminAuth + RequirePermission(CreditStatsConfirmationEdit)）。
// 未登录 401；普通用户/普通管理员（DefaultRoles=nil）/仅有 read+repayment_edit 的管理员 403；
// 显式授权 confirmation_edit 与 root 放行；repayment_edit 不等于 confirmation_edit。
func TestT011BPermissionMatrixAllFourRoutes(t *testing.T) {
	db, _ := t011bSetup(t)
	require.NoError(t, db.AutoMigrate(&model.CasbinRule{}, &model.AuthzRole{}))
	prevMaster := common.IsMasterNode
	common.IsMasterNode = true
	t.Cleanup(func() { common.IsMasterNode = prevMaster })
	require.NoError(t, authz.Init(db))

	// 真实路由链：与 router/api-router.go 的挂载一致（组 AdminAuth + 写路由 RequirePermission）。
	unauthEngine := gin.New()
	unauthEngine.GET("/api/credit_stats/confirmation", middleware.AdminAuth(), GetCreditConfirmation)
	unauthEngine.POST("/api/credit_stats/confirmation/freeze",
		middleware.AdminAuth(), middleware.RequirePermission(authz.CreditStatsConfirmationEdit), FreezeCreditConfirmation)
	unauthEngine.POST("/api/credit_stats/confirmation/confirm",
		middleware.AdminAuth(), middleware.RequirePermission(authz.CreditStatsConfirmationEdit), ConfirmCreditConfirmation)
	unauthEngine.POST("/api/credit_stats/confirmation/enable",
		middleware.AdminAuth(), middleware.RequirePermission(authz.CreditStatsConfirmationEdit), EnableCreditConfirmation)
	for _, tc := range []struct{ method, path string }{
		{http.MethodGet, "/api/credit_stats/confirmation"},
		{http.MethodPost, "/api/credit_stats/confirmation/freeze"},
		{http.MethodPost, "/api/credit_stats/confirmation/confirm"},
		{http.MethodPost, "/api/credit_stats/confirmation/enable"},
	} {
		w := httptest.NewRecorder()
		var req *http.Request
		if tc.method == http.MethodGet {
			req = httptest.NewRequest(tc.method, tc.path, nil)
		} else {
			req = httptest.NewRequest(tc.method, tc.path, strings.NewReader("{}"))
		}
		unauthEngine.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code, "未登录 %s %s 应 401", tc.method, tc.path)
	}

	t011bSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 100, 0)

	// 写路由独立引擎：仅注入身份上下文 + 真实 RequirePermission。
	newWriteEngine := func(uid, role int) *gin.Engine {
		e := gin.New()
		e.Use(func(c *gin.Context) {
			c.Set("id", uid)
			c.Set("role", role)
		})
		e.POST("/api/credit_stats/confirmation/freeze",
			middleware.RequirePermission(authz.CreditStatsConfirmationEdit), FreezeCreditConfirmation)
		e.POST("/api/credit_stats/confirmation/confirm",
			middleware.RequirePermission(authz.CreditStatsConfirmationEdit), ConfirmCreditConfirmation)
		e.POST("/api/credit_stats/confirmation/enable",
			middleware.RequirePermission(authz.CreditStatsConfirmationEdit), EnableCreditConfirmation)
		return e
	}
	post := func(e *gin.Engine, path, body string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		e.ServeHTTP(w, req)
		return w
	}
	freezePath := "/api/credit_stats/confirmation/freeze"
	confirmPath := "/api/credit_stats/confirmation/confirm"
	enablePath := "/api/credit_stats/confirmation/enable"

	// 普通用户：三个写接口全部 403。
	normalUser := newWriteEngine(5, common.RoleCommonUser)
	for _, p := range []string{freezePath, confirmPath, enablePath} {
		assert.Equal(t, http.StatusForbidden, post(normalUser, p, "{}").Code, "普通用户 %s 应 403", p)
	}

	// 普通管理员（未显式授权；DefaultRoles=nil）：全部 403。
	plainAdmin := newWriteEngine(6, common.RoleAdminUser)
	for _, p := range []string{freezePath, confirmPath, enablePath} {
		assert.Equal(t, http.StatusForbidden, post(plainAdmin, p, "{}").Code, "普通管理员默认 %s 应 403", p)
	}

	// 有 read + repayment_edit 权限的管理员：仍不得冻结/确认/启用（不等于 confirmation_edit）。
	require.NoError(t, authz.SetUserPermissions(7, authz.PermissionsMap{
		authz.ResourceCreditStats: {
			authz.ActionRead:                        true,
			authz.ActionRepaymentEdit:               true,
			authz.ActionCreditStatsConfirmationEdit: false,
		},
	}))
	repaymentAdmin := newWriteEngine(7, common.RoleAdminUser)
	for _, p := range []string{freezePath, confirmPath, enablePath} {
		assert.Equal(t, http.StatusForbidden, post(repaymentAdmin, p, "{}").Code, "仅有 read+repayment_edit 的管理员 %s 应 403", p)
	}

	// 显式授权 confirmation_edit 的管理员：freeze → 200 并取得版本。
	require.NoError(t, authz.SetUserPermissions(8, authz.PermissionsMap{
		authz.ResourceCreditStats: {authz.ActionCreditStatsConfirmationEdit: true},
	}))
	grantedFreeze := newWriteEngine(8, common.RoleAdminUser)
	w := post(grantedFreeze, freezePath, "{}")
	require.Equal(t, http.StatusOK, w.Code, "显式授权管理员 freeze 应放行: %s", w.Body.String())
	var freezeResp struct {
		Success bool `json:"success"`
		Data    struct {
			Version struct {
				Count int64 `json:"count"`
				MaxID int   `json:"max_id"`
			} `json:"version"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &freezeResp))
	require.True(t, freezeResp.Success)
	versionJSON := fmt.Sprintf(`{"count":%d,"max_id":%d}`, freezeResp.Data.Version.Count, freezeResp.Data.Version.MaxID)

	// 另一显式授权管理员 confirm → 200。
	require.NoError(t, authz.SetUserPermissions(9, authz.PermissionsMap{
		authz.ResourceCreditStats: {authz.ActionCreditStatsConfirmationEdit: true},
	}))
	grantedConfirm := newWriteEngine(9, common.RoleAdminUser)
	w = post(grantedConfirm, confirmPath, fmt.Sprintf(`{"version":%s,"user_ids":[1]}`, versionJSON))
	require.Equal(t, http.StatusOK, w.Code, "显式授权管理员 confirm 应放行: %s", w.Body.String())

	// 显式授权管理员 enable → 200；root 重复 enable 幂等 → 200。
	require.NoError(t, authz.SetUserPermissions(10, authz.PermissionsMap{
		authz.ResourceCreditStats: {authz.ActionCreditStatsConfirmationEdit: true},
	}))
	grantedEnable := newWriteEngine(10, common.RoleAdminUser)
	w = post(grantedEnable, enablePath, "{}")
	require.Equal(t, http.StatusOK, w.Code, "显式授权管理员 enable 应放行: %s", w.Body.String())
	rootEngine := newWriteEngine(11, common.RoleRootUser)
	w = post(rootEngine, enablePath, "{}")
	assert.Equal(t, http.StatusOK, w.Code, "root 应默认放行: %s", w.Body.String())

	enabled, _ := t011bOption(t, db, "credit_v4_enabled")
	assert.Equal(t, "true", enabled)
}

// ===== 来自 r004_confirmation_readonly_test.go =====
// R-004-2 GET /confirmation 只读化补验测试（测试A，2026-12-22，阶段18）。
// 契约：GET 走 creditConfirmationStateReadOnly——不创建默认 Option 行、不加锁；
// 缺省 enabled=false；pristine（无 fill_version）→ frozen=false、enabled=false；
// 非法状态值失败关闭（不误放行）。写路径（freeze/confirm/enable）不受本测试触碰。
// 被测：controller/credit_confirmation.go:88-137。只写测试：不改生产、不改既有测试、不 commit/push。

func r004ConfirmationDB(t *testing.T) *gorm.DB {
	t.Helper()
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.Option{}, &model.CreditRecord{}))
	return db
}

// TC-R004-2a：初始 GET 零写入（Option 表不新增默认行）、pristine 返回 enabled=false/frozen=false。
func TestR004GetConfirmationReadOnlyNoWrites(t *testing.T) {
	db := r004ConfirmationDB(t)
	var before int64
	require.NoError(t, db.Model(&model.Option{}).Count(&before).Error)
	assert.Zero(t, before, "前置：初始无 Option 行")

	code, raw := t007bCGetRaw(t, GetCreditConfirmation, "/api/credit_stats/confirmation")
	require.Equal(t, http.StatusOK, code, string(raw))
	var body struct {
		Success bool `json:"success"`
		Data    struct {
			Enabled bool `json:"enabled"`
			Frozen  bool `json:"frozen"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(raw, &body))
	require.True(t, body.Success, string(raw))
	assert.False(t, body.Data.Enabled, "缺省 enabled=false")
	assert.False(t, body.Data.Frozen, "pristine（无 fill_version）frozen=false")

	var after int64
	require.NoError(t, db.Model(&model.Option{}).Count(&after).Error)
	assert.Equal(t, before, after, "GET 只读：不得写任何 Option 行（含默认行）")
}

// TC-R004-2b：已启用态 GET 返回 enabled=true、frozen=false；仍零写入。
func TestR004GetConfirmationReadOnlyEnabledState(t *testing.T) {
	db := r004ConfirmationDB(t)
	require.NoError(t, db.Create(&model.Option{Key: "credit_v4_enabled", Value: "true"}).Error)
	require.NoError(t, db.Create(&model.Option{Key: "credit_fill_version", Value: `{"count":1,"max_id":1}`}).Error)
	var before int64
	require.NoError(t, db.Model(&model.Option{}).Count(&before).Error)

	code, raw := t007bCGetRaw(t, GetCreditConfirmation, "/api/credit_stats/confirmation")
	require.Equal(t, http.StatusOK, code, string(raw))
	var body struct {
		Success bool `json:"success"`
		Data    struct {
			Enabled bool `json:"enabled"`
			Frozen  bool `json:"frozen"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(raw, &body))
	require.True(t, body.Success, string(raw))
	assert.True(t, body.Data.Enabled, "已启用态 enabled=true")
	assert.False(t, body.Data.Frozen, "启用态 frozen=false")

	var after int64
	require.NoError(t, db.Model(&model.Option{}).Count(&after).Error)
	assert.Equal(t, before, after, "GET 只读：状态行数不变")
}

// TC-R004-2c：非法状态值失败关闭（不误放行为启用/冻结）。
func TestR004GetConfirmationReadOnlyInvalidStateFailsClosed(t *testing.T) {
	db := r004ConfirmationDB(t)
	require.NoError(t, db.Create(&model.Option{Key: "credit_v4_enabled", Value: "garbage"}).Error)

	code, raw := t007bCGetRaw(t, GetCreditConfirmation, "/api/credit_stats/confirmation")
	assert.Equal(t, http.StatusOK, code, "拒绝形态沿用 ApiErrorI18n 约定（200+success:false）")
	var body map[string]interface{}
	require.NoError(t, common.Unmarshal(raw, &body))
	assert.Equal(t, false, body["success"], "非法状态不得返回成功（失败关闭）")
}
