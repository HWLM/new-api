package service

// 测试B T-015 F-5 端到端联验 + 边界用例（owner：测试B，2026-12-17）。
//
// 被测链路：D-015（EnsureCreditSnapshot / PreConsumeBilling 复用 / taskBillingOther 失败标记传递）
// × T-006（RecordConsumeLog / RecordTaskBillingLog 的 createCreditLog 侧行落库、Other 两键剔除、缺失告警三态）。
// 覆盖 CP15-07：MJ 补捕获→侧行 1:1 落库→Other 两键（含 false）落库前剔除→失败标记无侧行静默→轮切换归原轮（capture 时点冻结）；
// 并覆盖 PreConsumeBilling 复用/已捕获非授信 memo、捕获失败链路恢复、异步任务 PrivateData 持久化往返。
// 只写测试：不改生产、不改开发A/开发B/测试A 文件、不 commit/push。

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	relaykitdto "github.com/QuantumNous/new-api/relaykit/dto"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
)

// t015bSetup 隔离的 main/log 双库：授信轮读取走主库，日志与侧行写日志库（split LOG_DB 链路）。
func t015bSetup(t *testing.T) (*gorm.DB, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	prevDB, prevLogDB := model.DB, model.LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	prevLogConsume, prevExport := common.LogConsumeEnabled, common.DataExportEnabled
	prevRedis, prevBatch := common.RedisEnabled, common.BatchUpdateEnabled
	dir := t.TempDir()
	mainDB, err := gorm.Open(sqlite.Open(dir+"/t015b-main.db"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	logDB, err := gorm.Open(sqlite.Open(dir+"/t015b-log.db"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	for _, db := range []*gorm.DB{mainDB, logDB} {
		sdb, err := db.DB()
		require.NoError(t, err)
		sdb.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sdb.Close() })
	}
	model.DB, model.LOG_DB = mainDB, logDB
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.LogConsumeEnabled = true
	common.DataExportEnabled = false
	common.RedisEnabled = false
	common.BatchUpdateEnabled = false
	require.NoError(t, mainDB.AutoMigrate(&model.User{}, &model.CreditRecord{}))
	require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.CreditLogSnapshot{}, &model.TokenQuotaData{}))
	t.Cleanup(func() {
		model.DB, model.LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
		common.LogConsumeEnabled, common.DataExportEnabled = prevLogConsume, prevExport
		common.RedisEnabled, common.BatchUpdateEnabled = prevRedis, prevBatch
	})
	return mainDB, logDB
}

func t015bSeedUser(t *testing.T, db *gorm.DB, userId, quota int) {
	t.Helper()
	require.NoError(t, db.Create(&model.User{
		Id: userId, Username: fmt.Sprintf("t015b_u%d", userId), AffCode: fmt.Sprintf("t15b%04d", userId),
		Status: common.UserStatusEnabled, Role: common.RoleCommonUser, Group: "default", Quota: quota,
	}).Error)
}

func t015bSeedCredit(t *testing.T, db *gorm.DB, userId int, amount float64, cycle int) {
	t.Helper()
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: userId, Type: model.CreditRecordTypeCredit, CycleNo: cycle, Amount: amount,
	}).Error)
}

// t015bSwitchRound 模拟请求进行中的轮切换：旧轮写结清事件 + 新开一轮。
func t015bSwitchRound(t *testing.T, db *gorm.DB, userId, oldCycle, newCycle int) {
	t.Helper()
	settleKey := oldCycle
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: userId, Type: model.CreditRecordTypeSettle, CycleNo: oldCycle, SettleKey: &settleKey,
	}).Error)
	t015bSeedCredit(t, db, userId, 50, newCycle)
}

func t015bCtx(requestID string) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/", nil)
	if requestID != "" {
		c.Set(common.RequestIdKey, requestID)
	}
	return c
}

func t015bCaptureAlerts(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &buf
	t.Cleanup(func() { gin.DefaultErrorWriter = prev })
	return &buf
}

func t015bLogs(t *testing.T, logDB *gorm.DB) []model.Log {
	t.Helper()
	var rows []model.Log
	require.NoError(t, logDB.Order("id").Find(&rows).Error)
	return rows
}

func t015bSides(t *testing.T, logDB *gorm.DB) []model.CreditLogSnapshot {
	t.Helper()
	var rows []model.CreditLogSnapshot
	require.NoError(t, logDB.Order("id").Find(&rows).Error)
	return rows
}

// CP15-07 主干（MJ 同步扣费路径）：Ensure 捕获轮 1 → 请求中轮切换（结清轮 1 + 开轮 2）→
// MJ 同步扣费写日志（Other 带 false 失败标记 + 业务字段）→ 侧行 1:1 落库且仍归轮 1；
// 轮切换后新请求归轮 2；Other 落库后不含 credit_snapshot / credit_snapshot_capture_failed（含 false）。
func TestT015BMJPathCaptureConsumeLogSideRowAndRoundFreeze(t *testing.T) {
	mainDB, logDB := t015bSetup(t)
	alerts := t015bCaptureAlerts(t)
	t015bSeedUser(t, mainDB, 101, 1000000)
	t015bSeedCredit(t, mainDB, 101, 100, 1)

	// 请求 A 开始：MJ 两处扣费点在 RecordConsumeLog 前调用 EnsureCreditSnapshot（此处等价驱动）
	c1 := t015bCtx("mj-req-cycle1")
	info1 := &relaycommon.RelayInfo{UserId: 101}
	EnsureCreditSnapshot(c1, info1)
	require.True(t, info1.CreditSnapshotCaptured)
	require.Equal(t, 1, info1.CreditCycleNo)
	require.True(t, info1.CreditedAtStart)

	// 请求 A 进行中轮切换：轮 1 结清 + 开轮 2
	t015bSwitchRound(t, mainDB, 101, 1, 2)
	// 同一请求再次 Ensure：已捕获不重查，仍为轮 1
	EnsureCreditSnapshot(c1, info1)
	assert.Equal(t, 1, info1.CreditCycleNo, "已捕获快照不得被轮切换改写")

	// 请求 A 的 MJ 同步扣费日志（Other 只有业务字段 + 显式 false 失败键）
	model.RecordConsumeLog(c1, 101, model.RecordConsumeLogParams{
		ChannelId: 1, ModelName: "mj_imagine", TokenName: "t", Quota: 77, Group: "default",
		Content: "mj imagine",
		Other: map[string]interface{}{
			"model_price":                    0.1,
			"mj_action":                      "IMAGINE",
			"credit_snapshot_capture_failed": false,
		},
	})

	// 请求 B：轮切换后的新请求，Ensure 捕获轮 2
	c2 := t015bCtx("mj-req-cycle2")
	info2 := &relaycommon.RelayInfo{UserId: 101}
	EnsureCreditSnapshot(c2, info2)
	require.True(t, info2.CreditSnapshotCaptured)
	require.Equal(t, 2, info2.CreditCycleNo)
	require.True(t, info2.CreditedAtStart)
	model.RecordConsumeLog(c2, 101, model.RecordConsumeLogParams{
		ChannelId: 1, ModelName: "mj_upscale", TokenName: "t", Quota: 30, Group: "default",
		Content: "mj upscale",
		Other:   map[string]interface{}{"model_price": 0.2, "mj_action": "UPSCALE"},
	})

	logs := t015bLogs(t, logDB)
	sides := t015bSides(t, logDB)
	require.Len(t, logs, 2)
	require.Len(t, sides, 2, "两笔 MJ 同步扣费必须各落 1 条侧行（1:1）")

	// 日志行：Other 两键（含 false）剔除、业务字段保留、1:1 挂侧行
	assert.Equal(t, "mj-req-cycle1", logs[0].RequestId)
	assert.Equal(t, 77, logs[0].Quota)
	assert.Contains(t, logs[0].Other, `"mj_action":"IMAGINE"`)
	assert.Contains(t, logs[0].Other, `"model_price":0.1`)
	assert.NotContains(t, logs[0].Other, "credit_snapshot")
	assert.NotContains(t, logs[0].Other, "credit_snapshot_capture_failed")
	assert.NotContains(t, logs[0].Other, "capture_failed")
	assert.Contains(t, logs[1].Other, `"mj_action":"UPSCALE"`)
	assert.NotContains(t, logs[1].Other, "credit_snapshot")

	assert.Equal(t, logs[0].Id, sides[0].LogId, "侧行 log_id 与日志 1:1")
	assert.Equal(t, "mj-req-cycle1", sides[0].RequestId)
	assert.Equal(t, 101, sides[0].UserId)
	assert.Equal(t, 1, sides[0].CycleNo, "轮切换后旧请求必须仍归捕获时点轮 1")
	assert.Equal(t, 77, sides[0].Quota)
	assert.Equal(t, logs[0].CreatedAt, sides[0].CreatedAt)

	assert.Equal(t, logs[1].Id, sides[1].LogId)
	assert.Equal(t, "mj-req-cycle2", sides[1].RequestId)
	assert.Equal(t, 2, sides[1].CycleNo, "新请求归新轮 2")
	assert.Equal(t, 30, sides[1].Quota)
	assert.Equal(t, logs[1].CreatedAt, sides[1].CreatedAt)
	assert.NotContains(t, alerts.String(), "CREDIT_SNAPSHOT_MISSING")
}

// PreConsumeBilling 复用 EnsureCreditSnapshot；已捕获非授信 {0,false} 具幂等 memo（不重查/不写侧行/不告警 MISSING）。
func TestT015BPreConsumeCaptureNonCreditedMemoAndNoAlarm(t *testing.T) {
	mainDB, logDB := t015bSetup(t)
	alerts := t015bCaptureAlerts(t)
	t015bSeedUser(t, mainDB, 102, 1000000)

	c := t015bCtx("pre-non-credit")
	info := &relaycommon.RelayInfo{
		UserId:       102,
		IsPlayground: true,
		UserSetting:  relaykitdto.UserSetting{BillingPreference: "wallet_only"},
	}
	apiErr := PreConsumeBilling(c, 10, info)
	require.Nil(t, apiErr, "PreConsumeBilling 应成功（用户额度充足）")
	require.True(t, info.CreditSnapshotCaptured, "PreConsumeBilling 必须触发 EnsureCreditSnapshot 捕获")
	assert.Equal(t, 0, info.CreditCycleNo)
	assert.False(t, info.CreditedAtStart)
	assert.False(t, info.CreditSnapshotCaptureFailed)
	snapValue, ok := c.Get(common.CreditSnapshotContextKey)
	require.True(t, ok, "捕获结果应写入请求 ctx 供日志消费")
	snap, ok := snapValue.(relaycommon.CreditSnapshot)
	require.True(t, ok)
	assert.Equal(t, 0, snap.CycleNo)
	assert.False(t, snap.Credited)

	// 之后该用户才出现授信轮：同请求已捕获非授信不得重查为授信
	t015bSeedCredit(t, mainDB, 102, 100, 1)
	EnsureCreditSnapshot(c, info)
	assert.Equal(t, 0, info.CreditCycleNo, "已捕获 {0,false} 应保持 memo，不重查 DB")
	assert.False(t, info.CreditedAtStart)

	// 该请求的消费日志：已捕获非授信不写侧行、不告警 MISSING
	model.RecordConsumeLog(c, 102, model.RecordConsumeLogParams{
		Content: "non-credit consume", ModelName: "m", Quota: 10,
	})
	logs := t015bLogs(t, logDB)
	require.Len(t, logs, 1)
	assert.Empty(t, t015bSides(t, logDB), "已捕获非授信不写侧行")
	assert.NotContains(t, alerts.String(), "CREDIT_SNAPSHOT_MISSING", "已捕获非授信不得误报缺快照")
}

// CP15-03/07 失败链路：GetActiveCreditSnapshot 失败 → RelayInfo+ctx 失败标记（CAPTURE_FAILED 告警、不阻断）；
// 消费日志正常落库但无侧行、静默不误报 MISSING；恢复 DB 后同请求仍保持失败 memo；新请求恢复捕获并落侧行。
func TestT015BCaptureFailureChainNoSideRowSilent(t *testing.T) {
	mainDB, logDB := t015bSetup(t)
	alerts := t015bCaptureAlerts(t)
	t015bSeedUser(t, mainDB, 103, 1000000)
	t015bSeedCredit(t, mainDB, 103, 100, 1)
	// 模拟投信快照查询失败：主库 credit_records 表不可用（日志库独立可写）
	require.NoError(t, mainDB.Migrator().DropTable(&model.CreditRecord{}))

	c := t015bCtx("t015b-fail-req")
	info := &relaycommon.RelayInfo{UserId: 103}
	EnsureCreditSnapshot(c, info)
	assert.True(t, info.CreditSnapshotCaptureFailed)
	assert.False(t, info.CreditSnapshotCaptured)
	assert.True(t, c.GetBool(common.CreditSnapshotCaptureFailedContextKey))
	_, hasSnapshot := c.Get(common.CreditSnapshotContextKey)
	assert.False(t, hasSnapshot, "捕获失败不得写入快照")

	// 失败标记下仍应写消费日志（不阻断计费）；无侧行；仅 CAPTURE_FAILED 告警，不误报 MISSING
	model.RecordConsumeLog(c, 103, model.RecordConsumeLogParams{
		Content: "mj fail consume", ModelName: "mj_imagine", Quota: 50,
		Other: map[string]interface{}{
			"mj_action":                      "IMAGINE",
			"credit_snapshot_capture_failed": false,
		},
	})
	logs := t015bLogs(t, logDB)
	require.Len(t, logs, 1, "捕获失败不得阻断消费日志")
	assert.Contains(t, logs[0].Other, `"mj_action":"IMAGINE"`)
	assert.NotContains(t, logs[0].Other, "credit_snapshot")
	assert.NotContains(t, logs[0].Other, "credit_snapshot_capture_failed")
	assert.NotContains(t, logs[0].Other, "capture_failed")
	assert.Empty(t, t015bSides(t, logDB), "捕获失败不得补侧行")
	alertsStr := alerts.String()
	assert.Contains(t, alertsStr, "CREDIT_SNAPSHOT_CAPTURE_FAILED")
	assert.NotContains(t, alertsStr, "CREDIT_SNAPSHOT_MISSING", "有失败标记应静默，不得误报缺快照")

	// 恢复 DB：同一请求的失败标记保持（不得重查并把当前授信轮写进同请求日志）
	require.NoError(t, mainDB.AutoMigrate(&model.CreditRecord{}))
	t015bSeedCredit(t, mainDB, 103, 100, 1)
	EnsureCreditSnapshot(c, info)
	assert.True(t, info.CreditSnapshotCaptureFailed)
	assert.False(t, info.CreditSnapshotCaptured)
	_, hasSnapshot = c.Get(common.CreditSnapshotContextKey)
	assert.False(t, hasSnapshot)

	// 新请求正常捕获并落侧行（1:1）
	c2 := t015bCtx("t015b-ok-req")
	info2 := &relaycommon.RelayInfo{UserId: 103}
	EnsureCreditSnapshot(c2, info2)
	require.True(t, info2.CreditSnapshotCaptured)
	require.Equal(t, 1, info2.CreditCycleNo)
	require.True(t, info2.CreditedAtStart)
	model.RecordConsumeLog(c2, 103, model.RecordConsumeLogParams{Content: "ok consume", ModelName: "m", Quota: 20})
	logs = t015bLogs(t, logDB)
	require.Len(t, logs, 2)
	sides := t015bSides(t, logDB)
	require.Len(t, sides, 1, "新请求恢复捕获后应写侧行")
	assert.Equal(t, logs[1].Id, sides[0].LogId)
	assert.Equal(t, 1, sides[0].CycleNo)
	assert.Equal(t, 20, sides[0].Quota)
}

// CP15-04/07 异步链路：taskBillingOther 携带快照/失败标记 → RecordTaskBillingLog 落库前剔除两键；
// 捕获成功任务归捕获时点轮 1（即使当前轮已切到 2），refund 侧行取负；捕获失败任务无侧行且静默；
// PrivateData JSON 持久化往返字段符合契约（capture_failed,omitempty）。
func TestT015BAsyncTaskOtherCleanupCapturedAndFailed(t *testing.T) {
	mainDB, logDB := t015bSetup(t)
	alerts := t015bCaptureAlerts(t)
	t015bSeedUser(t, mainDB, 104, 1000000)
	t015bSeedCredit(t, mainDB, 104, 100, 1)
	t015bSwitchRound(t, mainDB, 104, 1, 2) // 当前轮 2

	// A) 捕获成功任务（PrivateData 冻结轮 1）→ 退款日志
	okTask := &model.Task{PrivateData: model.TaskPrivateData{
		CreditSnapshot: &relaycommon.CreditSnapshot{CycleNo: 1, Credited: true},
	}}
	other := taskBillingOther(okTask)
	snapValue, ok := other["credit_snapshot"]
	require.True(t, ok, "taskBillingOther 应带出 credit_snapshot")
	snap, ok := snapValue.(relaycommon.CreditSnapshot)
	require.True(t, ok)
	assert.Equal(t, 1, snap.CycleNo)
	assert.True(t, snap.Credited)
	assert.False(t, snap.CaptureFailed)
	_, hasFailedKey := other["credit_snapshot_capture_failed"]
	assert.False(t, hasFailedKey, "未失败任务不得带失败键")
	other["task_id"] = "T015B-TASK-1"
	other["reason"] = "t015b refund"
	other["keep"] = "v"
	model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{
		UserId: 104, LogType: model.LogTypeRefund, Content: "refund", ModelName: "mj_imagine", Quota: 40, Other: other,
	})

	logs := t015bLogs(t, logDB)
	sides := t015bSides(t, logDB)
	require.Len(t, logs, 1)
	require.Len(t, sides, 1, "捕获成功任务日志应写 1 条侧行")
	logRow := logs[0]
	assert.NotContains(t, logRow.Other, "credit_snapshot")
	assert.NotContains(t, logRow.Other, "capture_failed")
	assert.Contains(t, logRow.Other, `"task_id":"T015B-TASK-1"`)
	assert.Contains(t, logRow.Other, `"reason":"t015b refund"`)
	assert.Contains(t, logRow.Other, `"keep":"v"`)
	side := sides[0]
	assert.Equal(t, logRow.Id, side.LogId)
	assert.Equal(t, 1, side.CycleNo, "轮已切到 2，任务日志仍归捕获时点轮 1")
	assert.Equal(t, -40, side.Quota, "refund 日志 quota=40 → 侧行取负 -40")
	assert.Equal(t, logRow.RequestId, side.RequestId)
	assert.NotEmpty(t, logRow.RequestId)
	assert.Equal(t, logRow.CreatedAt, side.CreatedAt)

	// B) 捕获失败任务 → Other 带两键（capture_failed + 失败键），落库前剔除、无侧行、静默
	failTask := &model.Task{PrivateData: model.TaskPrivateData{
		CreditSnapshot: &relaycommon.CreditSnapshot{CaptureFailed: true},
	}}
	otherFailed := taskBillingOther(failTask)
	assert.Equal(t, true, otherFailed["credit_snapshot_capture_failed"])
	failSnap, ok := otherFailed["credit_snapshot"].(relaycommon.CreditSnapshot)
	require.True(t, ok)
	assert.True(t, failSnap.CaptureFailed)
	otherFailed["task_id"] = "T015B-TASK-2"
	model.RecordTaskBillingLog(model.RecordTaskBillingLogParams{
		UserId: 104, LogType: model.LogTypeRefund, Content: "refund", ModelName: "mj_imagine", Quota: 15, Other: otherFailed,
	})
	logs = t015bLogs(t, logDB)
	require.Len(t, logs, 2)
	assert.NotContains(t, logs[1].Other, "credit_snapshot")
	assert.NotContains(t, logs[1].Other, "credit_snapshot_capture_failed")
	assert.NotContains(t, logs[1].Other, "capture_failed")
	assert.Contains(t, logs[1].Other, `"task_id":"T015B-TASK-2"`)
	assert.Len(t, t015bSides(t, logDB), 1, "失败标记任务日志不得新增侧行")
	assert.NotContains(t, alerts.String(), "CREDIT_SNAPSHOT_MISSING", "有失败标记应静默")

	// C) PrivateData JSON 持久化往返（字段契约：cycle_no/credited + capture_failed,omitempty）
	rawOK, err := common.Marshal(okTask.PrivateData)
	require.NoError(t, err)
	assert.True(t, strings.Contains(string(rawOK), `"credit_snapshot":{"cycle_no":1,"credited":true}`), "captured JSON=%s", rawOK)
	assert.NotContains(t, string(rawOK), `"capture_failed":true`)
	var reloadedOK model.TaskPrivateData
	require.NoError(t, common.Unmarshal(rawOK, &reloadedOK))
	require.NotNil(t, reloadedOK.CreditSnapshot)
	assert.Equal(t, 1, reloadedOK.CreditSnapshot.CycleNo)
	assert.True(t, reloadedOK.CreditSnapshot.Credited)
	assert.False(t, reloadedOK.CreditSnapshot.CaptureFailed)

	rawFail, err := common.Marshal(failTask.PrivateData)
	require.NoError(t, err)
	assert.Contains(t, string(rawFail), `"capture_failed":true`)
	var reloadedFail model.TaskPrivateData
	require.NoError(t, common.Unmarshal(rawFail, &reloadedFail))
	require.NotNil(t, reloadedFail.CreditSnapshot)
	assert.True(t, reloadedFail.CreditSnapshot.CaptureFailed)
}

// Other 两键均存在且为 false/嵌套时：落库前全部剔除（含 capture_failed:false），业务字段保留；
// ctx 快照优先于 Other 内快照；无 ctx 时 Other 内 {cycle_no, credited} 快照正常驱动侧行归轮。
func TestT015BOtherBothKeysIncludingFalseStripped(t *testing.T) {
	mainDB, logDB := t015bSetup(t)
	alerts := t015bCaptureAlerts(t)
	t015bSeedUser(t, mainDB, 105, 1000000)
	t015bSeedCredit(t, mainDB, 105, 100, 1)

	// A) ctx 有捕获快照，Other 同时带两键（含 false）与业务字段；ctx 快照优先（轮 1，非 Other 的 9）
	c := t015bCtx("other-both")
	info := &relaycommon.RelayInfo{UserId: 105}
	EnsureCreditSnapshot(c, info)
	require.True(t, info.CreditSnapshotCaptured)
	model.RecordConsumeLog(c, 105, model.RecordConsumeLogParams{
		Content: "ctx snapshot wins", ModelName: "m", Quota: 10,
		Other: map[string]interface{}{
			"keep": "biz",
			"credit_snapshot": map[string]interface{}{
				"cycle_no": 9, "credited": false, "capture_failed": false,
			},
			"credit_snapshot_capture_failed": false,
		},
	})

	// B) 无 ctx 快照，Other 自带 {cycle_no:1, credited:true, capture_failed:false} + 失败键 false
	model.RecordConsumeLog(t015bCtx("other-snapshot-only"), 105, model.RecordConsumeLogParams{
		Content: "other snapshot", ModelName: "m", Quota: 20,
		Other: map[string]interface{}{
			"keep": "biz2",
			"credit_snapshot": map[string]interface{}{
				"cycle_no": 1, "credited": true, "capture_failed": false,
			},
			"credit_snapshot_capture_failed": false,
		},
	})

	logs := t015bLogs(t, logDB)
	sides := t015bSides(t, logDB)
	require.Len(t, logs, 2)
	require.Len(t, sides, 2, "两条日志均应写侧行")
	for i, l := range logs {
		assert.NotContains(t, l.Other, "credit_snapshot", "日志 %d 不得残留 credit_snapshot", i)
		assert.NotContains(t, l.Other, "credit_snapshot_capture_failed", "日志 %d 不得残留失败键", i)
		assert.NotContains(t, l.Other, "capture_failed", "日志 %d 不得残留嵌套 capture_failed", i)
	}
	assert.Contains(t, logs[0].Other, `"keep":"biz"`)
	assert.Contains(t, logs[1].Other, `"keep":"biz2"`)
	assert.Equal(t, 1, sides[0].CycleNo, "ctx 快照优先于 Other 中的假快照")
	assert.Equal(t, 10, sides[0].Quota)
	assert.Equal(t, 1, sides[1].CycleNo)
	assert.Equal(t, 20, sides[1].Quota)
	assert.Equal(t, logs[0].Id, sides[0].LogId)
	assert.Equal(t, logs[1].Id, sides[1].LogId)
	assert.NotContains(t, alerts.String(), "CREDIT_SNAPSHOT_MISSING")
}
