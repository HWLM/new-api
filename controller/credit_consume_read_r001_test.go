package controller

// R-001 T-007 授信消耗读取口径改造专项测试（测试A，2026-12-17）。
//
// 被测：controller/credit_stats.go —— 今日实时授信消耗改读 LOG_DB 侧表（split 隔离）、
// 历史段改读 vip_daily_consumptions.credited_quota、查询失败上抛（ApiError）。
// 依据：Q-B1（五读面）、Q-B2/Q-B3/Q-B5；验收准备 D:\test\验收准备-授信-测试A-T007.md CP07-03~07。
// 只写测试：不改生产、不改既有断言、不 commit/push。
// 注：CreditedQuota 字段落地前本文件编译失败属预期；T-007 交付后执行。

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func r001ConsumeOpenFileDB(t *testing.T, path string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

func r001ConsumeReadDB(t *testing.T) (*gorm.DB, *gorm.DB) {
	t.Helper()
	prevDB, prevLogDB := model.DB, model.LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()

	dir := t.TempDir()
	mainDB := r001ConsumeOpenFileDB(t, dir+"/qa-t007c-main.db")
	logDB := r001ConsumeOpenFileDB(t, dir+"/qa-t007c-log.db")
	model.DB, model.LOG_DB = mainDB, logDB
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false

	require.NoError(t, mainDB.AutoMigrate(&model.User{}, &model.VipDailyConsumption{}, &model.CreditRecord{}))
	require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.CreditLogSnapshot{}))

	t.Cleanup(func() {
		model.DB, model.LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
	})
	return mainDB, logDB
}

func r001CSeedCreditUser(t *testing.T, mainDB *gorm.DB, userId int) {
	t.Helper()
	require.NoError(t, mainDB.Create(&model.CreditRecord{
		UserId: userId, Type: model.CreditRecordTypeCredit, Amount: 100, CycleNo: 1,
	}).Error)
}

// CP07-03：今日授信消耗只认侧表——logs 有消耗但无侧行→不计入；logs 无但侧行有→计入。
func TestR001CreditConsumptionTodayReadsSnapshot(t *testing.T) {
	mainDB, logDB := r001ConsumeReadDB(t)
	original := common.QuotaPerUnit
	t.Cleanup(func() { common.QuotaPerUnit = original })
	common.QuotaPerUnit = 500_000.0

	r001CSeedCreditUser(t, mainDB, 1)
	today := time.Now().Format("2006-01-02")
	now := time.Now().Unix()

	// logs 有消耗但无侧行（非授信归因缺口）→ 不应计入授信消耗
	require.NoError(t, logDB.Create(&model.Log{UserId: 1, Type: model.LogTypeConsume, Quota: 900_000, CreatedAt: now}).Error)
	// 侧行有消耗 → 计入
	require.NoError(t, logDB.Create(&model.CreditLogSnapshot{LogId: 999, RequestId: "r", UserId: 1, CycleNo: 1, Quota: 250_000, CreatedAt: now}).Error)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet,
		"/api/credit_stats/summary?start_date="+today+"&end_date="+today, nil)
	GetCreditStatsSummary(c)
	require.Equal(t, http.StatusOK, recorder.Code)
	var body struct {
		Success bool `json:"success"`
		Data    struct {
			CreditConsumption float64 `json:"credit_consumption"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &body))
	require.True(t, body.Success)
	assert.InDelta(t, 0.5, body.Data.CreditConsumption, 1e-9, "今日授信消耗=侧表 250000/500000=0.5，logs 不串入")
}

// CP07-03b：历史段读 credited_quota，不读旧 quota 列。
func TestR001CreditConsumptionHistoryReadsCreditedQuota(t *testing.T) {
	mainDB, _ := r001ConsumeReadDB(t)
	original := common.QuotaPerUnit
	t.Cleanup(func() { common.QuotaPerUnit = original })
	common.QuotaPerUnit = 500_000.0

	r001CSeedCreditUser(t, mainDB, 1)
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")

	// 旧 quota 列高值（普通消耗口径）不得串入授信消耗；credited_quota 才是授信口径
	require.NoError(t, mainDB.Create(&model.VipDailyConsumption{
		UserId: 1, StatDate: yesterday, Quota: 9_000_000, CreditedQuota: 500_000,
	}).Error)

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet,
		"/api/credit_stats/summary?start_date="+yesterday+"&end_date="+yesterday, nil)
	GetCreditStatsSummary(c)
	require.Equal(t, http.StatusOK, recorder.Code)
	var body struct {
		Success bool `json:"success"`
		Data    struct {
			CreditConsumption float64 `json:"credit_consumption"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &body))
	require.True(t, body.Success)
	assert.InDelta(t, 1.0, body.Data.CreditConsumption, 1e-9, "历史授信消耗=credited_quota 500000/500000=1，旧 quota 不串入")
}

// CP07-03c：侧表查询失败必须上抛（ApiError，不得吞错写 0）。
func TestR001CreditConsumptionSnapshotErrorPropagates(t *testing.T) {
	mainDB, logDB := r001ConsumeReadDB(t)
	r001CSeedCreditUser(t, mainDB, 1)
	today := time.Now().Format("2006-01-02")
	require.NoError(t, logDB.Exec(`ALTER TABLE credit_log_snapshot RENAME TO credit_log_snapshot_broken`).Error)
	defer func() {
		_ = logDB.Exec(`ALTER TABLE credit_log_snapshot_broken RENAME TO credit_log_snapshot`).Error
	}()

	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet,
		"/api/credit_stats/summary?start_date="+today+"&end_date="+today, nil)
	GetCreditStatsSummary(c)
	var body map[string]interface{}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &body))
	assert.NotEqual(t, true, body["success"], "侧表失败不得返回成功")
}
