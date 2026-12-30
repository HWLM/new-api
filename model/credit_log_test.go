// R-012 合并测试文件（测试A，2026-12-23）：由 credit_log_t006b_test.go + credit_log_write_r001_test.go + credit_log_snapshot_r001_test.go 合并而来。
// 只合并未改断言语义；生产代码零改动。
package model

import (
	"bytes"
	"context"
	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"
)

// ===== 来自 credit_log_t006b_test.go =====
// 测试B T-006 专项验收用例（owner：测试B，2026-12-16）。
// 覆盖技术负责人指定重点：SQLite busy 竞争重试与 PRAGMA 恢复（BUG-授信-001 回归）、
// 同 request_id 并发日志 1:1 log_id、缺失告警三态（MISSING/失败标记静默/非授信静默）与
// CHECK_FAILED、capture_failed 传递通道（ctx/request ctx/Other/snapshot.capture_failed）、
// split LOG_DB 写入位置与同库回滚、refund 负额净口径、Other 无条件剔除、CH 静态分支、查询索引计划。
// 不重复测试A 的 model/credit_log_write_r001_test.go（14 例）实现。
// 只写测试：不改生产、不 commit/push。

func t006bOpenFile(t *testing.T, dsn string, maxOpen int) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sdb, err := db.DB()
	require.NoError(t, err)
	sdb.SetMaxOpenConns(maxOpen)
	sdb.SetMaxIdleConns(maxOpen)
	return db
}

func t006bUseDB(t *testing.T, db, logDB *gorm.DB) {
	t.Helper()
	prevDB, prevLogDB := DB, LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	prevLogConsume, prevExport := common.LogConsumeEnabled, common.DataExportEnabled
	DB, LOG_DB = db, logDB
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.LogConsumeEnabled, common.DataExportEnabled = true, false
	t.Cleanup(func() {
		DB, LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
		common.LogConsumeEnabled, common.DataExportEnabled = prevLogConsume, prevExport
	})
}

func t006bSetupMemory(t *testing.T) *gorm.DB {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := t006bOpenFile(t, ":memory:", 1)
	t006bUseDB(t, db, db)
	require.NoError(t, db.AutoMigrate(&Log{}, &CreditLogSnapshot{}, &TokenQuotaData{}, &User{}, &CreditRecord{}))
	t.Cleanup(func() {
		if sdb, err := db.DB(); err == nil {
			_ = sdb.Close()
		}
	})
	return db
}

func t006bSetupFile(t *testing.T, dsn string, maxOpen int) *gorm.DB {
	t.Helper()
	gin.SetMode(gin.TestMode)
	db := t006bOpenFile(t, dsn, maxOpen)
	t006bUseDB(t, db, db)
	require.NoError(t, db.AutoMigrate(&Log{}, &CreditLogSnapshot{}, &TokenQuotaData{}, &User{}, &CreditRecord{}))
	t.Cleanup(func() {
		if sdb, err := db.DB(); err == nil {
			_ = sdb.Close()
		}
	})
	return db
}

func t006bSnap(cycle int, credited bool) relaycommon.CreditSnapshot {
	return relaycommon.CreditSnapshot{CycleNo: cycle, Credited: credited}
}

func t006bCtx(requestID string, snapshot interface{}) *gin.Context {
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/", nil)
	if requestID != "" {
		c.Set(common.RequestIdKey, requestID)
	}
	if snapshot != nil {
		c.Set(common.CreditSnapshotContextKey, snapshot)
	}
	return c
}

func t006bCaptureErrors(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	prev := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &buf
	t.Cleanup(func() { gin.DefaultErrorWriter = prev })
	return &buf
}

func t006bSeedCredit(t *testing.T, db *gorm.DB, userId int, amount float64, cycle int) {
	t.Helper()
	require.NoError(t, db.Create(&CreditRecord{
		UserId: userId, Type: CreditRecordTypeCredit, CycleNo: cycle, Amount: amount,
	}).Error)
}

func t006bLogs(t *testing.T, db *gorm.DB) []Log {
	t.Helper()
	var rows []Log
	require.NoError(t, db.Order("id").Find(&rows).Error)
	return rows
}

func t006bSides(t *testing.T, db *gorm.DB) []CreditLogSnapshot {
	t.Helper()
	var rows []CreditLogSnapshot
	require.NoError(t, db.Order("id").Find(&rows).Error)
	return rows
}

// 缺失告警三态（同步）：无快照无标记+当前授信→MISSING 且绝不补侧行；
// 非授信（含仅历史 cycle0 净额>0）→静默；quota=0 无快照→静默（免费/无预扣路径排除）。
func TestT006BSyncMissingAlertAndNonCreditedSilent(t *testing.T) {
	t.Run("credited_missing_alerts_and_no_side_row", func(t *testing.T) {
		db := t006bSetupMemory(t)
		buf := t006bCaptureErrors(t)
		t006bSeedCredit(t, db, 42, 100, 1)
		RecordConsumeLog(t006bCtx("req-miss-1", nil), 42, RecordConsumeLogParams{Content: "c", Quota: 100})
		require.Len(t, t006bLogs(t, db), 1, "日志仍应写入")
		assert.Empty(t, t006bSides(t, db), "缺失快照绝不按当前轮补侧行")
		alerts := buf.String()
		assert.Contains(t, alerts, "CREDIT_SNAPSHOT_MISSING", "当前授信用户缺快照应告警")
		assert.Contains(t, alerts, "user 42")
		assert.Contains(t, alerts, "req-miss-1", "同步请求告警应带 request_id")
	})

	t.Run("non_credited_missing_silent", func(t *testing.T) {
		db := t006bSetupMemory(t)
		buf := t006bCaptureErrors(t)
		RecordConsumeLog(t006bCtx("req-non-1", nil), 43, RecordConsumeLogParams{Content: "c", Quota: 100})
		require.Len(t, t006bLogs(t, db), 1)
		assert.Empty(t, t006bSides(t, db))
		assert.NotContains(t, buf.String(), "CREDIT_SNAPSHOT_MISSING", "非授信缺失应静默")
		assert.NotContains(t, buf.String(), "CREDIT_SNAPSHOT_CHECK_FAILED")
	})

	t.Run("history_cycle0_only_is_not_credited_silent", func(t *testing.T) {
		db := t006bSetupMemory(t)
		buf := t006bCaptureErrors(t)
		t006bSeedCredit(t, db, 44, 200, 0)
		RecordConsumeLog(t006bCtx("req-hist-1", nil), 44, RecordConsumeLogParams{Content: "c", Quota: 50})
		require.Len(t, t006bLogs(t, db), 1)
		assert.Empty(t, t006bSides(t, db))
		assert.NotContains(t, buf.String(), "CREDIT_SNAPSHOT_MISSING", "仅历史 cycle0 不属当前授信，应静默")
	})

	t.Run("quota_zero_missing_silent", func(t *testing.T) {
		db := t006bSetupMemory(t)
		buf := t006bCaptureErrors(t)
		t006bSeedCredit(t, db, 45, 100, 1)
		RecordConsumeLog(t006bCtx("req-zero-1", nil), 45, RecordConsumeLogParams{Content: "c", Quota: 0})
		require.Len(t, t006bLogs(t, db), 1)
		assert.Empty(t, t006bSides(t, db))
		assert.NotContains(t, buf.String(), "CREDIT_SNAPSHOT_MISSING", "quota=0 无预扣路径不算缺快照")
	})

	t.Run("credited_snapshot_quota_zero_probe", func(t *testing.T) {
		// Q-1 观察项（不锁定未裁定口径）：有授信快照且 quota=0 的 consume 是否写 quota=0 侧行。
		db := t006bSetupMemory(t)
		RecordConsumeLog(t006bCtx("req-zero-2", t006bSnap(1, true)), 45, RecordConsumeLogParams{Content: "c", Quota: 0})
		require.Len(t, t006bLogs(t, db), 1)
		t.Logf("Q-1 观察：有授信快照 quota=0 consume 侧行数=%d", len(t006bSides(t, db)))
	})

	t.Run("invalid_snapshot_credited_without_cycle", func(t *testing.T) {
		db := t006bSetupMemory(t)
		buf := t006bCaptureErrors(t)
		t006bSeedCredit(t, db, 46, 100, 1)
		// credited=true 但 cycle_no=0 的快照无效，不得写 log_id 错/cycle0 侧行；按缺失处理并告警。
		RecordConsumeLog(t006bCtx("req-bad-snap", t006bSnap(0, true)), 46, RecordConsumeLogParams{Content: "c", Quota: 100})
		require.Len(t, t006bLogs(t, db), 1)
		assert.Empty(t, t006bSides(t, db), "无效快照不得写侧行")
		assert.Contains(t, buf.String(), "CREDIT_SNAPSHOT_MISSING")
	})
}

// 缺失告警（异步）：refund 日志无快照+当前授信→MISSING 且不补侧行；非授信静默；
// 失败标记（Other bool / snapshot.capture_failed）→静默且字段全部剔除。
func TestT006BAsyncMissingAlertAndMarkerSilent(t *testing.T) {
	t.Run("async_refund_missing_alerts", func(t *testing.T) {
		db := t006bSetupMemory(t)
		buf := t006bCaptureErrors(t)
		t006bSeedCredit(t, db, 42, 100, 1)
		RecordTaskBillingLog(RecordTaskBillingLogParams{
			LogType: LogTypeRefund, UserId: 42, Content: "refund", ModelName: "m", Quota: 20,
			Other: map[string]interface{}{"task_id": "t-1"},
		})
		require.Len(t, t006bLogs(t, db), 1)
		assert.Empty(t, t006bSides(t, db), "缺失不得补侧行")
		alerts := buf.String()
		assert.Contains(t, alerts, "CREDIT_SNAPSHOT_MISSING")
		assert.Contains(t, alerts, "user 42")
		t.Logf("异步缺失告警原文片段：%s", alerts)
	})

	t.Run("async_non_credited_missing_silent", func(t *testing.T) {
		db := t006bSetupMemory(t)
		buf := t006bCaptureErrors(t)
		RecordTaskBillingLog(RecordTaskBillingLogParams{
			LogType: LogTypeRefund, UserId: 47, Content: "refund", ModelName: "m", Quota: 20,
		})
		require.Len(t, t006bLogs(t, db), 1)
		assert.Empty(t, t006bSides(t, db))
		assert.NotContains(t, buf.String(), "CREDIT_SNAPSHOT_MISSING")
	})

	t.Run("async_other_failed_marker_silent_and_stripped", func(t *testing.T) {
		db := t006bSetupMemory(t)
		buf := t006bCaptureErrors(t)
		t006bSeedCredit(t, db, 42, 100, 1)
		RecordTaskBillingLog(RecordTaskBillingLogParams{
			LogType: LogTypeRefund, UserId: 42, Content: "refund", ModelName: "m", Quota: 20,
			Other: map[string]interface{}{
				"credit_snapshot_capture_failed": true,
				"task_id":                        "t-2",
			},
		})
		logs := t006bLogs(t, db)
		require.Len(t, logs, 1)
		assert.Empty(t, t006bSides(t, db))
		assert.NotContains(t, buf.String(), "CREDIT_SNAPSHOT_MISSING", "有失败标记应静默")
		assert.Contains(t, logs[0].Other, "task_id")
		assert.NotContains(t, logs[0].Other, "credit_snapshot_capture_failed")
		assert.NotContains(t, logs[0].Other, "credit_snapshot")
	})

	t.Run("async_snapshot_capture_failed_flag_silent", func(t *testing.T) {
		db := t006bSetupMemory(t)
		buf := t006bCaptureErrors(t)
		t006bSeedCredit(t, db, 42, 100, 1)
		RecordTaskBillingLog(RecordTaskBillingLogParams{
			LogType: LogTypeConsume, UserId: 42, Content: "delta", ModelName: "m", Quota: 30,
			Other: map[string]interface{}{
				"credit_snapshot": map[string]interface{}{
					"cycle_no": 1, "credited": true, "capture_failed": true,
				},
				"task_id": "t-3",
			},
		})
		logs := t006bLogs(t, db)
		require.Len(t, logs, 1)
		assert.Empty(t, t006bSides(t, db), "capture_failed=true 时即使 credited=true 也不写侧行")
		assert.NotContains(t, buf.String(), "CREDIT_SNAPSHOT_MISSING")
		assert.NotContains(t, logs[0].Other, "credit_snapshot")
	})
}

// 失败标记各通道静默：gin ctx / request.Context / Other（含 false 也剔除）/ snapshot.capture_failed。
func TestT006BCaptureFailedMarkerChannelsSilent(t *testing.T) {
	t.Run("gin_ctx_marker", func(t *testing.T) {
		db := t006bSetupMemory(t)
		buf := t006bCaptureErrors(t)
		t006bSeedCredit(t, db, 42, 100, 1)
		c := t006bCtx("req-ff-ctx", nil)
		c.Set("credit_snapshot_capture_failed", true)
		RecordConsumeLog(c, 42, RecordConsumeLogParams{Content: "c", Quota: 100})
		require.Len(t, t006bLogs(t, db), 1)
		assert.Empty(t, t006bSides(t, db))
		assert.NotContains(t, buf.String(), "CREDIT_SNAPSHOT_MISSING")
	})

	t.Run("request_context_marker", func(t *testing.T) {
		db := t006bSetupMemory(t)
		buf := t006bCaptureErrors(t)
		t006bSeedCredit(t, db, 42, 100, 1)
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		req := httptest.NewRequest("POST", "/", nil)
		req = req.WithContext(context.WithValue(req.Context(), "credit_snapshot_capture_failed", true))
		c.Request = req
		RecordConsumeLog(c, 42, RecordConsumeLogParams{Content: "c", Quota: 100})
		require.Len(t, t006bLogs(t, db), 1)
		assert.Empty(t, t006bSides(t, db))
		assert.NotContains(t, buf.String(), "CREDIT_SNAPSHOT_MISSING")
	})

	t.Run("other_false_marker_still_stripped", func(t *testing.T) {
		db := t006bSetupMemory(t)
		t006bSeedCredit(t, db, 42, 100, 1)
		// 无快照、Other 显式带 capture_failed=false：字段仍须被剔除；仍按缺失判定（此处用非授信静默）
		RecordConsumeLog(t006bCtx("req-ff-false", nil), 43, RecordConsumeLogParams{
			Content: "c", Quota: 100,
			Other: map[string]interface{}{
				"credit_snapshot_capture_failed": false,
				"keep":                           "v",
			},
		})
		logs := t006bLogs(t, db)
		require.Len(t, logs, 1)
		assert.Contains(t, logs[0].Other, "keep")
		assert.NotContains(t, logs[0].Other, "credit_snapshot_capture_failed")
		assert.NotContains(t, logs[0].Other, "credit_snapshot")
	})

	t.Run("other_snapshot_capture_failed_map", func(t *testing.T) {
		db := t006bSetupMemory(t)
		buf := t006bCaptureErrors(t)
		t006bSeedCredit(t, db, 42, 100, 1)
		RecordConsumeLog(t006bCtx("req-ff-other", nil), 42, RecordConsumeLogParams{
			Content: "c", Quota: 100,
			Other: map[string]interface{}{
				"credit_snapshot": map[string]interface{}{
					"cycle_no": 1, "credited": true, "capture_failed": true,
				},
				"keep": "v",
			},
		})
		logs := t006bLogs(t, db)
		require.Len(t, logs, 1)
		assert.Empty(t, t006bSides(t, db))
		assert.NotContains(t, buf.String(), "CREDIT_SNAPSHOT_MISSING")
		assert.Contains(t, logs[0].Other, "keep")
		assert.NotContains(t, logs[0].Other, "credit_snapshot")
	})
}

// 告警判定读取当前授信状态失败：报 CHECK_FAILED 而非 MISSING，日志照写、无侧行。
func TestT006BAlertCheckDBError(t *testing.T) {
	db := t006bSetupMemory(t)
	buf := t006bCaptureErrors(t)
	t006bSeedCredit(t, db, 42, 100, 1)
	require.NoError(t, db.Exec("DROP TABLE credit_records").Error)
	t.Cleanup(func() { _ = db.AutoMigrate(&CreditRecord{}) })

	RecordConsumeLog(t006bCtx("req-check-err", nil), 42, RecordConsumeLogParams{Content: "c", Quota: 100})
	require.Len(t, t006bLogs(t, db), 1)
	assert.Empty(t, t006bSides(t, db))
	alerts := buf.String()
	assert.Contains(t, alerts, "CREDIT_SNAPSHOT_CHECK_FAILED")
	assert.NotContains(t, alerts, "CREDIT_SNAPSHOT_MISSING", "告警判定查询失败不得误报缺快照")
}

// SQLite busy 竞争（重点）：另连接持写锁 5.6s 超过事务内 busy_timeout 5000ms；
// 首轮写锁等待超时后必须整体回滚并在新事务重试成功；日志与侧行 1:1、PRAGMA 恢复原值。
// 同时回归 BUG-授信-001（Connection 内 PRAGMA 不得污染 Statement 导致 Table not set）。
func TestT006BBusyRetryAndPragmaRestore(t *testing.T) {
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "t006b-busy.db")
	dsn := "file:" + filepath.ToSlash(dbPath) + "?_pragma=busy_timeout(1234)"
	db := t006bSetupFile(t, dsn, 8)

	var before int
	require.NoError(t, LOG_DB.Connection(func(conn *gorm.DB) error {
		return conn.Raw("PRAGMA busy_timeout").Scan(&before).Error
	}))
	require.Equal(t, 1234, before, "DSN _pragma=busy_timeout(1234) 应生效")

	locker := t006bOpenFile(t, "file:"+filepath.ToSlash(dbPath), 1)
	t.Cleanup(func() {
		if sdb, err := locker.DB(); err == nil {
			_ = sdb.Close()
		}
	})
	started := make(chan struct{})
	releaseErr := make(chan error, 1)
	go func() {
		if err := locker.Exec("BEGIN IMMEDIATE").Error; err != nil {
			releaseErr <- err
			close(started)
			return
		}
		close(started)
		time.Sleep(5600 * time.Millisecond)
		releaseErr <- locker.Exec("COMMIT").Error
	}()
	<-started

	c := t006bCtx("req-busy", t006bSnap(2, true))
	begin := time.Now()
	RecordConsumeLog(c, 42, RecordConsumeLogParams{Content: "busy", Quota: 77, ModelName: "m"})
	elapsed := time.Since(begin)
	require.NoError(t, <-releaseErr)

	logs := t006bLogs(t, db)
	sides := t006bSides(t, db)
	require.Len(t, logs, 1, "重试成功后日志应落库（Table not set 回归）")
	require.Len(t, sides, 1, "重试成功后侧行应落库")
	assert.GreaterOrEqual(t, elapsed, 4900*time.Millisecond, "首轮应等满约 5000ms busy_timeout 后触发重试")
	assert.Less(t, elapsed, 20*time.Second)
	assert.Equal(t, logs[0].Id, sides[0].LogId)
	assert.Greater(t, sides[0].LogId, 0)
	assert.Equal(t, 2, sides[0].CycleNo)
	assert.Equal(t, 77, sides[0].Quota)
	assert.Equal(t, "req-busy", sides[0].RequestId)
	assert.Equal(t, logs[0].RequestId, sides[0].RequestId)
	assert.Equal(t, logs[0].CreatedAt, sides[0].CreatedAt)
	assert.NotContains(t, logs[0].Other, "credit_snapshot")

	var after int
	require.NoError(t, LOG_DB.Connection(func(conn *gorm.DB) error {
		return conn.Raw("PRAGMA busy_timeout").Scan(&after).Error
	}))
	assert.Equal(t, 1234, after, "事务结束应恢复连接原 busy_timeout")
}

// 两条并发 consume 共享同 request_id（真实文件库多连接）：各自成功、logs 2 + 侧行 2，
// 每个侧行 1:1 挂各自 log_id，request_id 不唯一不冲突，字段映射正确。
func TestT006BConcurrentConsumesSameRequestId(t *testing.T) {
	db := t006bSetupFile(t, filepath.Join(t.TempDir(), "t006b-concurrent.db"), 8)

	start := make(chan struct{})
	var wg sync.WaitGroup
	quotas := []int{10, 20}
	for i := 0; i < 2; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			<-start
			RecordConsumeLog(t006bCtx("req-concurrent", t006bSnap(2, true)), 42,
				RecordConsumeLogParams{Content: "c", Quota: quotas[i], ModelName: "m"})
		}(i)
	}
	close(start)
	wg.Wait()

	logs := t006bLogs(t, db)
	sides := t006bSides(t, db)
	require.Len(t, logs, 2, "两条日志都应落库")
	require.Len(t, sides, 2, "两条侧行都应落库")
	logByID := make(map[int]Log, len(logs))
	for _, l := range logs {
		logByID[l.Id] = l
		assert.Equal(t, "req-concurrent", l.RequestId)
	}
	sideByLog := make(map[int]CreditLogSnapshot, len(sides))
	var sideQuotaSum int
	for _, s := range sides {
		l, ok := logByID[s.LogId]
		require.True(t, ok, "侧行 log_id=%d 必须对应已落库日志", s.LogId)
		_, dup := sideByLog[s.LogId]
		assert.False(t, dup, "同一 log_id 不得重复侧行")
		sideByLog[s.LogId] = s
		assert.Equal(t, "req-concurrent", s.RequestId)
		assert.Equal(t, 2, s.CycleNo)
		assert.Equal(t, l.CreatedAt, s.CreatedAt)
		sideQuotaSum += s.Quota
	}
	assert.Equal(t, 30, sideQuotaSum, "两条侧行 quota 合计 10+20")
	sideQuotas := []int{sideByLog[logs[0].Id].Quota, sideByLog[logs[1].Id].Quota}
	if sideQuotas[0] > sideQuotas[1] {
		sideQuotas[0], sideQuotas[1] = sideQuotas[1], sideQuotas[0]
	}
	assert.Equal(t, []int{10, 20}, sideQuotas, "各自 quota 与日志一一对应")
}

// refund 负额净口径 + Other 无条件剔除：授信请求 consume 100 + 异步 refund 40 + 差额 consume 30；
// 侧行 100/-40/30，净额 90 与日志净额一致；三个侧行 1:1；Other 中 credit_snapshot 与
// credit_snapshot_capture_failed 全部删除，业务字段保留；任务日志 request_id 自动生成且非空。
func TestT006BRefundNetAndOtherStripping(t *testing.T) {
	db := t006bSetupMemory(t)
	RecordConsumeLog(t006bCtx("req-submit", t006bSnap(2, true)), 42, RecordConsumeLogParams{
		Content: "submit", ModelName: "m", Quota: 100,
		Other: map[string]interface{}{
			"keep":                           "submit",
			"credit_snapshot":                map[string]interface{}{"cycle_no": 9, "credited": false},
			"credit_snapshot_capture_failed": false,
		},
	})
	RecordTaskBillingLog(RecordTaskBillingLogParams{
		LogType: LogTypeRefund, UserId: 42, Content: "refund", ModelName: "m", Quota: 40,
		Other: map[string]interface{}{
			"credit_snapshot": relaycommon.CreditSnapshot{CycleNo: 2, Credited: true},
			"keep":            "refund",
		},
	})
	RecordTaskBillingLog(RecordTaskBillingLogParams{
		LogType: LogTypeConsume, UserId: 42, Content: "delta", ModelName: "m", Quota: 30,
		Other: map[string]interface{}{
			"credit_snapshot": map[string]interface{}{"cycle_no": 2, "credited": true},
			"keep":            "delta",
		},
	})

	logs := t006bLogs(t, db)
	sides := t006bSides(t, db)
	require.Len(t, logs, 3)
	require.Len(t, sides, 3)
	wantSide := []int{100, -40, 30}
	var logNet, sideNet int
	seenReq := map[string]bool{}
	for i, l := range logs {
		assert.Equal(t, wantSide[i], sides[i].Quota, "侧行 quota 第 %d 条", i)
		assert.Equal(t, l.Id, sides[i].LogId)
		assert.Equal(t, 2, sides[i].CycleNo)
		assert.Equal(t, l.CreatedAt, sides[i].CreatedAt)
		assert.NotEmpty(t, l.RequestId, "日志 request_id 应非空")
		assert.Equal(t, l.RequestId, sides[i].RequestId)
		assert.NotContains(t, l.Other, "credit_snapshot")
		assert.NotContains(t, l.Other, "credit_snapshot_capture_failed")
		if i > 0 {
			assert.False(t, seenReq[l.RequestId], "无 ctx 异步日志应各自生成不同 request_id")
		}
		seenReq[l.RequestId] = true
		if l.Type == LogTypeRefund {
			assert.Equal(t, 40, l.Quota, "refund 日志 quota 保持正数 40，侧行取负")
			logNet -= l.Quota
		} else {
			logNet += l.Quota
		}
		sideNet += sides[i].Quota
	}
	assert.Contains(t, logs[0].Other, "keep")
	assert.Contains(t, logs[1].Other, "keep")
	assert.Contains(t, logs[2].Other, "keep")
	assert.Equal(t, 90, logNet, "日志净额=NetQuotaSumExpr 口径 100-40+30")
	assert.Equal(t, sideNet, logNet, "侧行净额必须等于日志净额（refund 取负）")
}

// split LOG_DB：日志与侧行均落日志库；主库无侧表/零写入；日志库侧行失败只回滚该库事务，不影响主库。
func TestT006BSplitLogDBWriteLocationAndIsolation(t *testing.T) {
	dir := t.TempDir()
	mainDB := t006bOpenFile(t, filepath.Join(dir, "t006b-main.db"), 4)
	logDB := t006bOpenFile(t, filepath.Join(dir, "t006b-log.db"), 4)
	t006bUseDB(t, mainDB, logDB)
	t.Cleanup(func() {
		if sdb, err := mainDB.DB(); err == nil {
			_ = sdb.Close()
		}
		if sdb, err := logDB.DB(); err == nil {
			_ = sdb.Close()
		}
	})
	require.NoError(t, mainDB.AutoMigrate(&CreditRecord{}, &User{}, &TokenQuotaData{}))
	require.NoError(t, logDB.AutoMigrate(&Log{}, &CreditLogSnapshot{}, &User{}, &TokenQuotaData{}))

	// 1) 同步 consume：日志与侧行落日志库
	RecordConsumeLog(t006bCtx("req-split-1", t006bSnap(1, true)), 42, RecordConsumeLogParams{Content: "c", Quota: 100, ModelName: "m"})
	require.Len(t, t006bLogs(t, logDB), 1)
	require.Len(t, t006bSides(t, logDB), 1)
	assert.Equal(t, t006bLogs(t, logDB)[0].Id, t006bSides(t, logDB)[0].LogId)
	assert.False(t, mainDB.Migrator().HasTable(&CreditLogSnapshot{}), "独立模式主库不得建侧表")
	assert.False(t, mainDB.Migrator().HasTable(&Log{}), "独立模式主库不得有 logs 表")

	// 2) 日志库侧行写入失败：日志一并回滚；主库无任何写入
	require.NoError(t, logDB.Exec(`CREATE TRIGGER t006b_fail_side BEFORE INSERT ON credit_log_snapshot
		BEGIN SELECT RAISE(ABORT, 'inject split side fail'); END`).Error)
	RecordTaskBillingLog(RecordTaskBillingLogParams{
		LogType: LogTypeConsume, UserId: 42, Content: "delta", ModelName: "m", Quota: 30,
		Other: map[string]interface{}{"credit_snapshot": relaycommon.CreditSnapshot{CycleNo: 1, Credited: true}},
	})
	assert.Len(t, t006bLogs(t, logDB), 1, "侧行失败时新日志必须回滚")
	assert.Len(t, t006bSides(t, logDB), 1)
	require.NoError(t, logDB.Exec(`DROP TRIGGER t006b_fail_side`).Error)

	// 3) 删除注入后异步 refund 成功：refund 侧行 -40，净额 60
	RecordTaskBillingLog(RecordTaskBillingLogParams{
		LogType: LogTypeRefund, UserId: 42, Content: "refund", ModelName: "m", Quota: 40,
		Other: map[string]interface{}{"credit_snapshot": relaycommon.CreditSnapshot{CycleNo: 1, Credited: true}},
	})
	logs := t006bLogs(t, logDB)
	sides := t006bSides(t, logDB)
	require.Len(t, logs, 2)
	require.Len(t, sides, 2)
	assert.Equal(t, -40, sides[1].Quota)
	assert.Equal(t, logs[1].Id, sides[1].LogId)
	assert.Equal(t, 60, sides[0].Quota+sides[1].Quota)
	var mainRecords int64
	require.NoError(t, mainDB.Model(&CreditRecord{}).Count(&mainRecords).Error)
	assert.Zero(t, mainRecords, "日志写入失败/成功均不得影响主库业务数据")
}

// CH 静态分支白盒：LOG_DB 类型=ClickHouse 时 createCreditLog 记 CREDIT_SNAPSHOT_UNSUPPORTED 并跳过侧行，
// 只写日志、不写 log_id=0 侧行；不因 CH 分支把日志丢掉。
func TestT006BCHStaticBranchNoSideRow(t *testing.T) {
	db := t006bSetupMemory(t)
	var out bytes.Buffer
	prev := gin.DefaultWriter
	gin.DefaultWriter = &out
	t.Cleanup(func() { gin.DefaultWriter = prev })
	prevLogType := common.LogDatabaseType()
	common.SetLogDatabaseType(common.DatabaseTypeClickHouse)
	t.Cleanup(func() { common.SetLogDatabaseType(prevLogType) })

	log := &Log{
		UserId: 42, Username: "u", CreatedAt: common.GetTimestamp(),
		Type: LogTypeConsume, ModelName: "m", Quota: 100, RequestId: "req-ch",
	}
	require.NoError(t, createCreditLog(log, t006bSnap(1, true), false))
	require.Greater(t, log.Id, 0, "CH 分支仍应写日志")
	logs := t006bLogs(t, db)
	require.Len(t, logs, 1)
	assert.Empty(t, t006bSides(t, db), "CH 分支绝不写侧行")
	assert.Contains(t, out.String(), "CREDIT_SNAPSHOT_UNSUPPORTED", "应输出 CH 不支持提示")
	var zeroSide int64
	require.NoError(t, db.Model(&CreditLogSnapshot{}).Where("log_id = ?", 0).Count(&zeroSide).Error)
	assert.Zero(t, zeroSide, "不得出现 log_id=0 侧行")
}

// T006-10 索引计划：按 (user_id, created_at) 查侧行必须走 idx_credit_log_snapshot_user_created，不扫 logs。
func TestT006BIndexPlanUserCreated(t *testing.T) {
	db := t006bSetupMemory(t)
	rows, err := db.Raw(
		"EXPLAIN QUERY PLAN SELECT id, user_id, cycle_no, quota FROM credit_log_snapshot WHERE user_id = 42 AND created_at >= 1000 AND created_at <= 2000",
	).Rows()
	require.NoError(t, err)
	defer rows.Close()
	var details string
	rowCount := 0
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail))
		details += detail + "\n"
		rowCount++
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, rowCount)
	assert.Contains(t, details, "idx_credit_log_snapshot_user_created", "查询计划应使用 (user_id,created_at) 索引；实际=%s", details)
}

// ===== 来自 credit_log_write_r001_test.go =====
// R-001 T-006 日志侧行落库专项测试（测试A，2026-12-16）。
//
// 被测：model/log.go —— RecordConsumeLog / RecordTaskBillingLog 经 createCreditLog
// 的侧行（credit_log_snapshot）落库：1:1 log_id、同事务同成败、快照归因/剔除、
// refund 负号、缺失告警语义、单库/独立 LOG_DB 写入位置。
// 依据：D:\test\验收准备-授信-测试B-T005T006.md T006-01~05/07/11、J-01/03/04；
// 契约 v1.0 §2/§4/§5。
//
// 只写测试：不改生产、不改既有断言、不 commit/push。SQLite 定向，竞争专项归测试B。

// r001LogWriteDB 私有内存 SQLite 替换 DB/LOG_DB（cleanup 恢复），建 logs/侧表/token_quota_data。
func r001LogWriteDB(t *testing.T) *gorm.DB {
	t.Helper()
	prevDB, prevLogDB := DB, LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	prevLogConsume, prevExport := common.LogConsumeEnabled, common.DataExportEnabled

	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	DB, LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.LogConsumeEnabled, common.DataExportEnabled = true, false

	require.NoError(t, db.AutoMigrate(&Log{}, &CreditLogSnapshot{}, &TokenQuotaData{}, &User{}, &CreditRecord{}))

	t.Cleanup(func() {
		DB, LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
		common.LogConsumeEnabled, common.DataExportEnabled = prevLogConsume, prevExport
		_ = sqlDB.Close()
	})
	return db
}

// r001ConsumeCtx 构造带快照的 gin ctx（c.Set 方式）。
func r001ConsumeCtx(t *testing.T, requestID string, snapshot interface{}) *gin.Context {
	t.Helper()
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest("POST", "/", nil)
	c.Set(common.RequestIdKey, requestID)
	if snapshot != nil {
		c.Set(common.CreditSnapshotContextKey, snapshot)
	}
	return c
}

func r001Snapshot(cycle int, credited bool) relaycommon.CreditSnapshot {
	return relaycommon.CreditSnapshot{CycleNo: cycle, Credited: credited}
}

func r001SideRows(t *testing.T, db *gorm.DB) []CreditLogSnapshot {
	t.Helper()
	var rows []CreditLogSnapshot
	require.NoError(t, db.Order("id").Find(&rows).Error)
	return rows
}

func r001Logs(t *testing.T, db *gorm.DB) []Log {
	t.Helper()
	var rows []Log
	require.NoError(t, db.Order("id").Find(&rows).Error)
	return rows
}

// T006-01/J-01/J-04：授信快照（gin c.Set）→ 日志+侧行 1:1；字段映射；Other 剔除快照键、保留其余；request_id 保留。
func TestR001ConsumeLogWithCreditSnapshot(t *testing.T) {
	db := r001LogWriteDB(t)
	c := r001ConsumeCtx(t, "req-credit-1", r001Snapshot(1, true))

	params := RecordConsumeLogParams{
		Content: "chat", Quota: 300, ModelName: "m", Other: map[string]interface{}{
			"keep_a":            "v1",
			"credit_snapshot":   map[string]interface{}{"cycle_no": 9, "credited": false},
			"capture_failed_zz": true,
		},
	}
	RecordConsumeLog(c, 42, params)

	logs := r001Logs(t, db)
	require.Len(t, logs, 1)
	assert.Equal(t, LogTypeConsume, logs[0].Type)
	assert.Equal(t, "req-credit-1", logs[0].RequestId, "已有 request_id 必须保留")
	require.NotNil(t, logs[0].Other)
	assert.Contains(t, logs[0].Other, "keep_a", "其它业务字段必须保留")
	assert.NotContains(t, logs[0].Other, "credit_snapshot", "快照字段必须从 Other 剔除")

	sides := r001SideRows(t, db)
	require.Len(t, sides, 1)
	assert.Equal(t, logs[0].Id, sides[0].LogId, "侧行 1:1 挂日志 id")
	assert.Equal(t, 42, sides[0].UserId)
	assert.Equal(t, 1, sides[0].CycleNo, "归因用请求开始快照（ctx 快照 1 覆盖 Other 里的 9）")
	assert.Equal(t, 300, sides[0].Quota)
	assert.Equal(t, logs[0].CreatedAt, sides[0].CreatedAt, "created_at 与日志同值")
	assert.Equal(t, "req-credit-1", sides[0].RequestId)
}

// J-01：快照从 c.Request.Context().Value 读取。
func TestR001ConsumeLogSnapshotFromRequestContext(t *testing.T) {
	db := r001LogWriteDB(t)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	req := httptest.NewRequest("POST", "/", nil)
	req = req.WithContext(context.WithValue(req.Context(), common.CreditSnapshotContextKey, r001Snapshot(2, true)))
	c.Request = req

	RecordConsumeLog(c, 7, RecordConsumeLogParams{Content: "c", Quota: 50})

	sides := r001SideRows(t, db)
	require.Len(t, sides, 1)
	assert.Equal(t, 2, sides[0].CycleNo)
}

// T006-01 对照：非授信快照 → 无侧行。
func TestR001ConsumeLogNonCreditedNoSideRow(t *testing.T) {
	db := r001LogWriteDB(t)
	c := r001ConsumeCtx(t, "req-non-1", r001Snapshot(0, false))
	RecordConsumeLog(c, 42, RecordConsumeLogParams{Content: "c", Quota: 100})
	require.Len(t, r001Logs(t, db), 1)
	assert.Empty(t, r001SideRows(t, db))
}

// T006-07 缺失语义：无快照+当前授信+quota≠0 → 绝不据当前轮补行（无侧行、日志照写）。
func TestR001ConsumeLogNoSnapshotActiveUserNoSideRow(t *testing.T) {
	db := r001LogWriteDB(t)
	require.NoError(t, db.Create(&CreditRecord{UserId: 42, Type: CreditRecordTypeCredit, Amount: 100, CycleNo: 1}).Error)
	c := r001ConsumeCtx(t, "", nil) // 无快照
	RecordConsumeLog(c, 42, RecordConsumeLogParams{Content: "c", Quota: 100})
	require.Len(t, r001Logs(t, db), 1)
	assert.Empty(t, r001SideRows(t, db), "缺失快照不得补行")
}

// 无快照+非授信 → 无侧行（不误报 MISSING 的判定路径；告警本身走 SysError 不在此断言）。
func TestR001ConsumeLogNoSnapshotNonCreditedNoSideRow(t *testing.T) {
	db := r001LogWriteDB(t)
	c := r001ConsumeCtx(t, "", nil)
	RecordConsumeLog(c, 43, RecordConsumeLogParams{Content: "c", Quota: 100})
	require.Len(t, r001Logs(t, db), 1)
	assert.Empty(t, r001SideRows(t, db))
}

// T006-02：同 request_id 两条 consume 各自 1:1 挂自己 log_id。
func TestR001SameRequestIDTwoConsumes(t *testing.T) {
	db := r001LogWriteDB(t)
	c1 := r001ConsumeCtx(t, "req-dup", r001Snapshot(1, true))
	c2 := r001ConsumeCtx(t, "req-dup", r001Snapshot(1, true))
	RecordConsumeLog(c1, 42, RecordConsumeLogParams{Content: "a", Quota: 10})
	RecordConsumeLog(c2, 42, RecordConsumeLogParams{Content: "b", Quota: 20})

	logs := r001Logs(t, db)
	require.Len(t, logs, 2)
	assert.Equal(t, "req-dup", logs[0].RequestId)
	assert.Equal(t, "req-dup", logs[1].RequestId)
	sides := r001SideRows(t, db)
	require.Len(t, sides, 2)
	assert.Equal(t, logs[0].Id, sides[0].LogId)
	assert.Equal(t, logs[1].Id, sides[1].LogId)
	assert.Equal(t, 10, sides[0].Quota)
	assert.Equal(t, 20, sides[1].Quota)
}

// T006-03/J-04：异步任务日志 refund 负号 + consume 正号，净额一致。
func TestR001TaskBillingRefundNegativeAndNetQuota(t *testing.T) {
	db := r001LogWriteDB(t)
	other := map[string]interface{}{
		"credit_snapshot": map[string]interface{}{"cycle_no": 1, "credited": true},
		"keep":            "x",
	}
	RecordTaskBillingLog(RecordTaskBillingLogParams{
		LogType: LogTypeRefund, UserId: 42, Content: "refund", ModelName: "m", Quota: 20, Other: other,
	})
	RecordTaskBillingLog(RecordTaskBillingLogParams{
		LogType: LogTypeConsume, UserId: 42, Content: "consume", ModelName: "m", Quota: 60, Other: other,
	})

	logs := r001Logs(t, db)
	require.Len(t, logs, 2)
	sides := r001SideRows(t, db)
	require.Len(t, sides, 2)
	assert.Equal(t, -20, sides[0].Quota, "refund 日志 quota 为正，侧行取负")
	assert.Equal(t, 60, sides[1].Quota, "consume 侧行为正")
	assert.Equal(t, logs[0].Id, sides[0].LogId)
	assert.Equal(t, logs[1].Id, sides[1].LogId)
	assert.Equal(t, 40, sides[0].Quota+sides[1].Quota, "侧行净额=60-20=40，与日志净额一致")
}

// T006-03：快照以 typed struct（relaycommon.CreditSnapshot）传递也可解析。
func TestR001TaskBillingSnapshotTypedStruct(t *testing.T) {
	db := r001LogWriteDB(t)
	RecordTaskBillingLog(RecordTaskBillingLogParams{
		LogType: LogTypeConsume, UserId: 42, Content: "c", ModelName: "m", Quota: 30,
		Other: map[string]interface{}{"credit_snapshot": r001Snapshot(3, true)},
	})
	sides := r001SideRows(t, db)
	require.Len(t, sides, 1)
	assert.Equal(t, 3, sides[0].CycleNo)
	assert.Equal(t, 30, sides[0].Quota)
}

// 剔除语义：credit_snapshot + credit_snapshot_capture_failed 无条件剔除（含 false/null），
// captureFailed=true 时无侧行；调用方原 map 不被修改。
func TestR001OtherSnapshotAndFailedStripped(t *testing.T) {
	db := r001LogWriteDB(t)
	original := map[string]interface{}{
		"credit_snapshot":                map[string]interface{}{"cycle_no": 1, "credited": true},
		"credit_snapshot_capture_failed": true,
		"keep_a":                         "v1",
	}
	RecordTaskBillingLog(RecordTaskBillingLogParams{
		LogType: LogTypeConsume, UserId: 42, Content: "c", ModelName: "m", Quota: 10, Other: original,
	})
	logs := r001Logs(t, db)
	require.Len(t, logs, 1)
	assert.Contains(t, logs[0].Other, "keep_a")
	assert.NotContains(t, logs[0].Other, "credit_snapshot")
	assert.NotContains(t, logs[0].Other, "credit_snapshot_capture_failed")
	assert.Empty(t, r001SideRows(t, db), "captureFailed 时不写侧行")
	_, ok := original["credit_snapshot"]
	assert.True(t, ok, "调用方原 map 必须保留")
	_, ok = original["credit_snapshot_capture_failed"]
	assert.True(t, ok)
}

// T006-04/J-03：侧行插入失败 → 日志一并回滚（两表 0）；主库扣费不受影响（本层无扣费）。
func TestR001SideRowFailureRollsBackLog(t *testing.T) {
	db := r001LogWriteDB(t)
	require.NoError(t, db.Exec(`CREATE TRIGGER inject_side_fail BEFORE INSERT ON credit_log_snapshot
		BEGIN SELECT RAISE(ABORT, 'inject side fail'); END`).Error)
	c := r001ConsumeCtx(t, "req-fail-1", r001Snapshot(1, true))
	RecordConsumeLog(c, 42, RecordConsumeLogParams{Content: "c", Quota: 100})
	assert.Empty(t, r001Logs(t, db), "侧行失败日志应回滚")
	assert.Empty(t, r001SideRows(t, db))
}

// T006-04：日志插入失败 → 无侧行。
func TestR001LogFailureNoSideRow(t *testing.T) {
	db := r001LogWriteDB(t)
	require.NoError(t, db.Exec(`CREATE TRIGGER inject_log_fail BEFORE INSERT ON logs
		BEGIN SELECT RAISE(ABORT, 'inject log fail'); END`).Error)
	c := r001ConsumeCtx(t, "req-fail-2", r001Snapshot(1, true))
	RecordConsumeLog(c, 42, RecordConsumeLogParams{Content: "c", Quota: 100})
	assert.Empty(t, r001Logs(t, db))
	assert.Empty(t, r001SideRows(t, db))
}

// T006-04 早退语义：LogConsumeEnabled=false 两表都不写（原早退保留）。
func TestR001LogConsumeDisabledEarlyReturn(t *testing.T) {
	db := r001LogWriteDB(t)
	common.LogConsumeEnabled = false
	c := r001ConsumeCtx(t, "req-off", r001Snapshot(1, true))
	RecordConsumeLog(c, 42, RecordConsumeLogParams{Content: "c", Quota: 100})
	RecordTaskBillingLog(RecordTaskBillingLogParams{
		LogType: LogTypeConsume, UserId: 42, Content: "c", Quota: 10,
		Other: map[string]interface{}{"credit_snapshot": r001Snapshot(1, true)},
	})
	assert.Empty(t, r001Logs(t, db))
	assert.Empty(t, r001SideRows(t, db))
}

// 归因冻结：执行期间轮已切换（轮 2 存在）→ 侧行仍归请求开始快照的轮 1。
func TestR001SideRowRoundFrozenAtRequestStart(t *testing.T) {
	db := r001LogWriteDB(t)
	require.NoError(t, db.Create(&CreditRecord{UserId: 42, Type: CreditRecordTypeCredit, Amount: 100, CycleNo: 1}).Error)
	require.NoError(t, db.Create(&CreditRecord{UserId: 42, Type: CreditRecordTypeCredit, Amount: 50, CycleNo: 2}).Error)

	c := r001ConsumeCtx(t, "req-frozen", r001Snapshot(1, true))
	RecordConsumeLog(c, 42, RecordConsumeLogParams{Content: "c", Quota: 100})

	sides := r001SideRows(t, db)
	require.Len(t, sides, 1)
	assert.Equal(t, 1, sides[0].CycleNo, "必须归请求开始快照的轮 1，不归当前轮 2")
}

// T006-05：单库/独立 LOG_DB 两种模式，侧行都落 LOG_DB。
func TestR001SideRowWriteLocationSplitLogDB(t *testing.T) {
	dir := t.TempDir()
	mainDB := r001OpenFileDB(t, dir+"/qa-t006-main.db")
	logDB := r001OpenFileDB(t, dir+"/qa-t006-log.db")

	prevDB, prevLogDB := DB, LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	prevLogConsume, prevExport := common.LogConsumeEnabled, common.DataExportEnabled
	DB, LOG_DB = mainDB, logDB
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.LogConsumeEnabled, common.DataExportEnabled = true, false
	t.Cleanup(func() {
		DB, LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
		common.LogConsumeEnabled, common.DataExportEnabled = prevLogConsume, prevExport
	})

	require.NoError(t, mainDB.AutoMigrate(&CreditRecord{}, &User{}, &TokenQuotaData{}))
	require.NoError(t, logDB.AutoMigrate(&Log{}, &CreditLogSnapshot{}, &User{}, &TokenQuotaData{}))

	c := r001ConsumeCtx(t, "req-split", r001Snapshot(1, true))
	RecordConsumeLog(c, 42, RecordConsumeLogParams{Content: "c", Quota: 100})

	var logCount, sideCount int64
	require.NoError(t, logDB.Model(&Log{}).Count(&logCount).Error)
	require.NoError(t, logDB.Model(&CreditLogSnapshot{}).Count(&sideCount).Error)
	assert.Equal(t, int64(1), logCount)
	assert.Equal(t, int64(1), sideCount, "独立模式侧行必须落日志库")

	var mainSide int64
	require.NoError(t, mainDB.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='credit_log_snapshot'").Scan(&mainSide).Error)
	assert.Equal(t, int64(0), mainSide, "独立模式主库不得建侧表")
}

// ===== 来自 credit_log_snapshot_r001_test.go =====
// R-001 T-002 侧表模型与迁移分支验收测试（测试A，2026-12-16）。
//
// 被测：model/credit_log_snapshot.go（新模型，TableName=credit_log_snapshot）
// 与 model/main.go 双迁移分支（单库主库建 / 独立 LOG_DB 日志库建，互斥）。
// 契约依据：D:\test\契约-授信.md v1.0（已冻结）§2；TASKS-授信.md v3.1 §3（SQL-05）。
//
// 只写测试：不改生产、不改既有断言、不 commit/push。
// 断言全部走 Raw SQL / PRAGMA（表级契约），不依赖 Go 字段命名。
// 单库/分库判断按实现=os.Getenv("LOG_SQL_DSN")，测试显式 t.Setenv。

// r001OpenFileDB 打开一个隔离 SQLite 文件库（单连接，避免迁移并发问题）。
func r001OpenFileDB(t *testing.T, path string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// r001SaveGlobals 保存并替换全局 DB/LOG_DB 与库类型，返回恢复函数。
// 测试不 t.Parallel（同包共享全局）。
func r001SaveGlobals(t *testing.T, mainDB, logDB *gorm.DB) func() {
	t.Helper()
	prevDB, prevLogDB := DB, LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	prevRedis, prevRDB := common.RedisEnabled, common.RDB
	prevMemCache := common.MemoryCacheEnabled

	DB, LOG_DB = mainDB, logDB
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled, common.RDB = false, nil
	common.MemoryCacheEnabled = false
	InitColumnRefs()

	return func() {
		DB, LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
		common.RedisEnabled, common.RDB = prevRedis, prevRDB
		common.MemoryCacheEnabled = prevMemCache
		InitColumnRefs()
	}
}

// r001LogColumns 返回 logs 表的列名集合（用于「不改 logs 结构」前后对比）。
func r001LogColumns(t *testing.T, db *gorm.DB) map[string]bool {
	t.Helper()
	rows, err := db.Raw("PRAGMA table_info(logs)").Rows()
	require.NoError(t, err)
	defer rows.Close()
	out := make(map[string]bool)
	for rows.Next() {
		var cid, notnull, pk int
		var name, typ string
		var dflt interface{}
		require.NoError(t, rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk))
		out[name] = true
	}
	require.NoError(t, rows.Err())
	return out
}

// CP-07：credit_log_snapshot 模型契约——表名、列与索引（契约 §2）。
func TestR001CreditLogSnapshotSchema(t *testing.T) {
	db := r001CreditIsolatedDB(t)
	require.NoError(t, db.AutoMigrate(&CreditLogSnapshot{}))

	assert.Equal(t, "credit_log_snapshot", (&CreditLogSnapshot{}).TableName())

	cols := r001Columns(t, db, "credit_log_snapshot")
	for _, name := range []string{"id", "log_id", "request_id", "user_id", "cycle_no", "quota", "created_at"} {
		assert.Contains(t, cols, name, "侧表缺少列 "+name)
	}
	if id, ok := cols["id"]; ok {
		assert.Equal(t, 1, id.Pk, "id 应为主键")
	}

	indexes := r001Indexes(t, db, "credit_log_snapshot")
	logIdx := r001FindIndex(t, indexes, "idx_credit_log_snapshot_log_id")
	assert.Equal(t, 1, logIdx.Unique, "log_id 应为 1:1 唯一")
	assert.Equal(t, []string{"log_id"}, r001IndexColumns(t, db, logIdx.Name))

	userIdx := r001FindIndex(t, indexes, "idx_credit_log_snapshot_user_created")
	assert.Equal(t, 0, userIdx.Unique)
	assert.Equal(t, []string{"user_id", "created_at"}, r001IndexColumns(t, db, userIdx.Name))

	createdIdx := r001FindIndex(t, indexes, "idx_credit_log_snapshot_created")
	assert.Equal(t, 0, createdIdx.Unique)
	assert.Equal(t, []string{"created_at"}, r001IndexColumns(t, db, createdIdx.Name))
}

// CP-07b：log_id 唯一语义——重复 log_id 被拒，不同 log_id 共存。
func TestR001CreditLogSnapshotLogIdUnique(t *testing.T) {
	db := r001CreditIsolatedDB(t)
	require.NoError(t, db.AutoMigrate(&CreditLogSnapshot{}))

	ins := `INSERT INTO credit_log_snapshot (log_id, request_id, user_id, cycle_no, quota, created_at) VALUES (?, ?, ?, ?, ?, ?)`
	require.NoError(t, db.Exec(ins, 1, "req-1", 2, 1, 100, 1000).Error)
	assert.Error(t, db.Exec(ins, 1, "req-2", 3, 1, 200, 2000).Error,
		"同 log_id 第二行应被 UNIQUE 拒绝")
	require.NoError(t, db.Exec(ins, 2, "req-3", 4, 1, 300, 3000).Error)
}

// SQL-05a：单库模式——真实 InitLogDB/migrateDB/migrateDBFast/migrateLOGDB 入口。
// F-6 新实现：单库侧表由 ensureCreditLogSnapshotTable 在 InitLogDB 的**所有节点路径**
// （含非 master）直接创建，不再依赖 master 路径 check-only 建 logs；
// 侧表建在主库；迁移可重跑；logs 表结构不变。
func TestR001SingleLibraryMigrationBuildsSnapshotOnMain(t *testing.T) {
	t.Setenv("LOG_SQL_DSN", "")
	dir := t.TempDir()
	mainDB := r001OpenFileDB(t, dir+"/qa-t002-single.db")
	restore := r001SaveGlobals(t, mainDB, mainDB)
	defer restore()

	prevMaster := common.IsMasterNode
	common.IsMasterNode = true
	defer func() { common.IsMasterNode = prevMaster }()

	// 真实 InitLogDB 单库入口：LOG_DB=DB；F-6 后侧表在所有节点路径创建
	// （确保非 master 单库同样覆盖侧表迁移）。
	require.NoError(t, InitLogDB(), "单库 InitLogDB 应成功")
	require.True(t, mainDB.Migrator().HasTable(&CreditLogSnapshot{}),
		"单库 InitLogDB 应在所有节点路径创建侧表")

	// 真实入口第一次：主库建表（含侧表）
	require.NoError(t, migrateDB(), "单库模式 migrateDB 首次执行")
	require.True(t, mainDB.Migrator().HasTable(&CreditRecord{}))
	require.True(t, mainDB.Migrator().HasTable(&CreditLogSnapshot{}),
		"单库模式侧表应建在主库")

	// 重跑幂等（CP-09）
	require.NoError(t, migrateDB(), "migrateDB 重跑应幂等")

	// fast 单库同样建侧表（fast 有同分支）
	require.NoError(t, migrateDBFast(), "fast 迁移应成功")
	require.True(t, mainDB.Migrator().HasTable(&CreditLogSnapshot{}),
		"fast 单库模式侧表应建在主库")

	// 单库模式 LOG_DB=DB：migrateLOGDB 走 checkOnly——F-6 后 InitLogDB 不再预建 logs，
	// 首次 migrateLOGDB 对全新库创建 logs 表；此后重跑不得改 logs 结构（CP-10）。
	require.NoError(t, migrateLOGDB(), "首次 migrateLOGDB 对全新库创建 logs")
	before := r001LogColumns(t, mainDB)
	require.NoError(t, migrateLOGDB())
	after := r001LogColumns(t, mainDB)
	assert.Equal(t, before, after, "migrateLOGDB 重跑不得改变 logs 表列结构")
}

// SQL-05b：分库模式——主库迁移（migrateDB/migrateDBFast）不建侧表，
// 独立 LOG_DB 在 migrateLOGDB 建；互斥（CP-08）、可重跑（CP-09）、
// logs 结构不变（CP-10）；主库不再冗余建 logs（主迁移列表已去掉 Log）。
func TestR001SplitLibraryMigrationBuildsSnapshotOnLogDB(t *testing.T) {
	// 实现以 LOG_SQL_DSN 非空判分库；占位值不实际连接（本测试不调 InitLogDB 的 chooseDB 路径）。
	t.Setenv("LOG_SQL_DSN", "postgres://placeholder-no-connect")
	dir := t.TempDir()
	mainDB := r001OpenFileDB(t, dir+"/qa-t002-main.db")
	logDB := r001OpenFileDB(t, dir+"/qa-t002-log.db")
	restore := r001SaveGlobals(t, mainDB, logDB)
	defer restore()

	require.NoError(t, migrateDB(), "分库模式主库迁移应成功")
	require.True(t, mainDB.Migrator().HasTable(&CreditRecord{}))
	assert.False(t, mainDB.Migrator().HasTable(&CreditLogSnapshot{}),
		"分库模式侧表不得建在主库（互斥）")
	assert.False(t, mainDB.Migrator().HasTable(&Log{}),
		"主迁移列表去掉 Log 后，主库不得冗余建 logs")

	// fast 分库同样互斥：主库仍无侧表
	require.NoError(t, migrateDBFast(), "fast 分库应成功")
	assert.False(t, mainDB.Migrator().HasTable(&CreditLogSnapshot{}),
		"fast 分库模式侧表同样不得建在主库")

	// 第一次 migrateLOGDB：日志库建 logs + 侧表
	require.NoError(t, migrateLOGDB())
	require.True(t, logDB.Migrator().HasTable(&Log{}))
	require.True(t, logDB.Migrator().HasTable(&CreditLogSnapshot{}),
		"独立 LOG_DB 模式侧表应建在日志库")
	assert.False(t, mainDB.Migrator().HasTable(&CreditLogSnapshot{}),
		"主库始终不得有侧表")

	// 重跑幂等 + logs 结构不变
	before := r001LogColumns(t, logDB)
	require.NoError(t, migrateLOGDB(), "migrateLOGDB 重跑应幂等")
	after := r001LogColumns(t, logDB)
	assert.Equal(t, before, after, "重跑不得改变 logs 表列结构")

	// CP-12（代码路径）：SQLite 类型下 migrateLOGDB 必须走 checkOnly 而非 CH 分支。
	var cnt int64
	require.NoError(t, logDB.Raw("SELECT COUNT(*) FROM sqlite_master WHERE name='credit_log_snapshot' AND type='table'").Scan(&cnt).Error)
	assert.Equal(t, int64(1), cnt)
}
