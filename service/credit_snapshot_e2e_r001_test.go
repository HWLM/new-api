package service

// R-001 T-015 功能验收补充用例（测试A，2026-12-17）。
//
// 被测：EnsureCreditSnapshot → RecordConsumeLog 端到端（CP15-07 F-5 核心链）：
// 捕获快照→ctx 传递→日志+侧行 1:1 落库→Other 剔除快照键；幂等不重查（轮切换仍归原轮）。
// 依据：D:\test\验收准备-授信-测试A-T015.md CP15-02/07/08。
// 只写测试：不改生产、不 commit/push。

import (
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func r001T015E2EDB(t *testing.T) *gorm.DB {
	t.Helper()
	prevDB, prevLogDB := model.DB, model.LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	prevLogConsume, prevExport := common.LogConsumeEnabled, common.DataExportEnabled

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	model.DB, model.LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.LogConsumeEnabled, common.DataExportEnabled = true, false
	require.NoError(t, db.AutoMigrate(&model.User{}, &model.Log{}, &model.CreditLogSnapshot{}, &model.CreditRecord{}, &model.TokenQuotaData{}))

	t.Cleanup(func() {
		model.DB, model.LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
		common.LogConsumeEnabled, common.DataExportEnabled = prevLogConsume, prevExport
		_ = sqlDB.Close()
	})
	return db
}

// CP15-07/02：捕获→ctx→RecordConsumeLog→侧行 1:1；Other 剔除快照键；幂等不重查。
func TestR001EnsureSnapshotThenConsumeLogEndToEnd(t *testing.T) {
	db := r001T015E2EDB(t)
	require.NoError(t, db.Create(&model.User{Id: 1, Username: "u1", AffCode: "u1", Role: common.RoleCommonUser}).Error)
	require.NoError(t, db.Create(&model.CreditRecord{UserId: 1, Type: model.CreditRecordTypeCredit, Amount: 100, CycleNo: 1}).Error)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/", strings.NewReader("{}"))
	c.Set(common.RequestIdKey, "req-e2e-t015")
	info := &relaycommon.RelayInfo{UserId: 1}

	// 首次捕获：查 DB 得 {1,true}，写 ctx+relayInfo
	EnsureCreditSnapshot(c, info)
	assert.True(t, info.CreditSnapshotCaptured)
	assert.True(t, info.CreditedAtStart)
	assert.Equal(t, 1, info.CreditCycleNo)

	// 幂等不重查：DB 已切到轮 2（模拟执行期间轮切换），再次调用不得改快照
	require.NoError(t, db.Create(&model.CreditRecord{UserId: 1, Type: model.CreditRecordTypeCredit, Amount: 50, CycleNo: 2}).Error)
	EnsureCreditSnapshot(c, info)
	assert.Equal(t, 1, info.CreditCycleNo, "已捕获不得因轮切换重查覆盖")

	// 记消耗日志（Other 带无关业务字段）
	model.RecordConsumeLog(c, 1, model.RecordConsumeLogParams{
		Content: "mj-imagine", Quota: 300, ModelName: "mj",
		Other: map[string]interface{}{"keep_a": "v1", "credit_snapshot": "stale"},
	})

	var logs []model.Log
	require.NoError(t, db.Order("id").Find(&logs).Error)
	require.Len(t, logs, 1)
	assert.Contains(t, logs[0].Other, "keep_a", "业务字段保留")
	assert.NotContains(t, logs[0].Other, "credit_snapshot", "快照键落库前剔除")

	var sides []model.CreditLogSnapshot
	require.NoError(t, db.Order("id").Find(&sides).Error)
	require.Len(t, sides, 1)
	assert.Equal(t, logs[0].Id, sides[0].LogId, "侧行 1:1 挂日志 id")
	assert.Equal(t, 1, sides[0].CycleNo, "归因=捕获时的轮 1，不归轮 2")
	assert.Equal(t, 300, sides[0].Quota)
}

// CP15-05：非授信用户（历史净额）捕获成功=Captured，幂等不重查，不写侧行不告警。
func TestR001EnsureSnapshotNonCreditedCaptured(t *testing.T) {
	db := r001T015E2EDB(t)
	require.NoError(t, db.Create(&model.User{Id: 7, Username: "u7", AffCode: "u7", Role: common.RoleCommonUser}).Error)
	// 仅历史 cycle0 净额>0（非当前授信）
	require.NoError(t, db.Create(&model.CreditRecord{UserId: 7, Type: model.CreditRecordTypeCredit, Amount: 200, CycleNo: 0}).Error)
	require.NoError(t, db.Create(&model.CreditRecord{UserId: 7, Type: model.CreditRecordTypeRepayment, Amount: 120, CycleNo: 0}).Error)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/", strings.NewReader("{}"))
	c.Set(common.RequestIdKey, "req-e2e-non")
	info := &relaycommon.RelayInfo{UserId: 7}

	EnsureCreditSnapshot(c, info)
	assert.True(t, info.CreditSnapshotCaptured, "非授信也要标记已捕获（区分未捕获）")
	assert.False(t, info.CreditedAtStart)
	assert.Equal(t, 0, info.CreditCycleNo)

	EnsureCreditSnapshot(c, info)
	assert.True(t, info.CreditSnapshotCaptured, "二次调用不重查不重置")

	model.RecordConsumeLog(c, 7, model.RecordConsumeLogParams{Content: "c", Quota: 100})
	var sideCount int64
	require.NoError(t, db.Model(&model.CreditLogSnapshot{}).Count(&sideCount).Error)
	assert.Equal(t, int64(0), sideCount, "非授信不写侧行")
}

// CP15-03：DB 失败→失败标记+不阻断（捕获失败路径零崩溃）。
func TestR001EnsureSnapshotDBFailureMarks(t *testing.T) {
	db := r001T015E2EDB(t)
	require.NoError(t, db.Create(&model.User{Id: 1, Username: "u1", AffCode: "u1", Role: common.RoleCommonUser}).Error)
	require.NoError(t, db.Create(&model.CreditRecord{UserId: 1, Type: model.CreditRecordTypeCredit, Amount: 100, CycleNo: 1}).Error)
	require.NoError(t, db.Exec(`ALTER TABLE credit_records RENAME TO credit_records_broken`).Error)
	defer func() { _ = db.Exec(`ALTER TABLE credit_records_broken RENAME TO credit_records`).Error }()

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/", strings.NewReader("{}"))
	info := &relaycommon.RelayInfo{UserId: 1}

	EnsureCreditSnapshot(c, info)
	assert.True(t, info.CreditSnapshotCaptureFailed, "DB 失败应置失败标记")
	assert.True(t, c.GetBool(common.CreditSnapshotCaptureFailedContextKey), "ctx 失败标记同步")
	assert.False(t, info.CreditSnapshotCaptured)
}
