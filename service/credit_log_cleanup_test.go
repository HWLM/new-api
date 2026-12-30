// R-012 合并测试文件（测试A，2026-12-23）：由 credit_log_cleanup_r001_test.go + credit_log_cleanup_t012b_test.go + credit_cleanup_order_r003_test.go 合并而来。
// 只合并未改断言语义；生产代码零改动。
package service

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"os"
	"strings"
	"testing"
)

// ===== 来自 credit_log_cleanup_r001_test.go =====
// R-001 T-012 清理任务挂接专项测试（测试A，2026-12-17）。
//
// 被测：service/system_task.go runLogCleanupTask —— 先排空同窗侧行（日志已空也清孤儿）、
// 侧行删除失败立即停止（R-003 起为「先删日志再按 log_id 删快照」，失败时残留孤儿快照）、
// 日志删除进度/Result 不变、断点恢复幂等。
// 依据：D:\test\验收清单-授信-测试B.md TC-B-CLN-01/02；2026-12-22 R-003 拆解更新清理顺序。
// 只写测试：不改生产、不改既有断言、不 commit/push。
// 注：既有 TestMain 共享库不含 credit_log_snapshot 表，本文件用私有文件库替换全局（保存恢复）。

func r001CleanupServiceDB(t *testing.T) (*gorm.DB, *gorm.DB) {
	t.Helper()
	prevDB, prevLogDB := model.DB, model.LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()

	dir := t.TempDir()
	mainDB, err := gorm.Open(sqlite.Open(dir+"/qa-t012-main.db"), &gorm.Config{})
	require.NoError(t, err)
	logDB, err := gorm.Open(sqlite.Open(dir+"/qa-t012-log.db"), &gorm.Config{})
	require.NoError(t, err)
	for _, db := range []*gorm.DB{mainDB, logDB} {
		sqlDB, err := db.DB()
		require.NoError(t, err)
		sqlDB.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sqlDB.Close() })
	}
	model.DB, model.LOG_DB = mainDB, logDB
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)

	require.NoError(t, mainDB.AutoMigrate(&model.SystemTask{}, &model.SystemTaskLock{}))
	require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.CreditLogSnapshot{}))

	t.Cleanup(func() {
		model.DB, model.LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
	})
	return mainDB, logDB
}

func r001CleanupTask(t *testing.T, mainDB *gorm.DB, taskID string, cutoff int64, batch int) {
	t.Helper()
	payload, err := json.Marshal(LogCleanupPayload{TargetTimestamp: cutoff, BatchSize: batch})
	require.NoError(t, err)
	require.NoError(t, mainDB.Create(&model.SystemTask{
		TaskID: taskID, Type: "log_cleanup", Status: model.SystemTaskStatusRunning,
		LockedBy: "runner-a", Payload: string(payload), State: "{}",
	}).Error)
	// SystemTaskLock.Type 是主键，先清旧锁行再插（模拟排他租约）。
	require.NoError(t, mainDB.Where("task_id = ?", taskID).Delete(&model.SystemTaskLock{}).Error)
	require.NoError(t, mainDB.Create(&model.SystemTaskLock{
		Type: taskID, TaskID: taskID, LockedBy: "runner-a",
		LockedUntil: common.GetTimestamp() + 3600,
	}).Error)
}

func r001CleanupSideCount(t *testing.T, logDB *gorm.DB) int64 {
	t.Helper()
	var n int64
	require.NoError(t, logDB.Model(&model.CreditLogSnapshot{}).Count(&n).Error)
	return n
}

func r001CleanupLogCount(t *testing.T, logDB *gorm.DB) int64 {
	t.Helper()
	var n int64
	require.NoError(t, logDB.Model(&model.Log{}).Count(&n).Error)
	return n
}

func r001SeedOldLog(t *testing.T, logDB *gorm.DB, createdAt int64) {
	t.Helper()
	require.NoError(t, logDB.Create(&model.Log{
		UserId: 1, Type: model.LogTypeConsume, Quota: 1, CreatedAt: createdAt,
	}).Error)
}

func r001TaskStatus(t *testing.T, mainDB *gorm.DB, taskID string) model.SystemTaskStatus {
	t.Helper()
	var task model.SystemTask
	require.NoError(t, mainDB.Where("task_id = ?", taskID).First(&task).Error)
	return task.Status
}

// logs=0 但侧行有旧行 → 任务仍排空孤儿侧行并成功（保留窗统计口径不漂移）。
func TestR001LogCleanupTaskClearsOrphanSnapshots(t *testing.T) {
	mainDB, logDB := r001CleanupServiceDB(t)
	const cutoff = int64(1000)
	for i := 0; i < 3; i++ {
		require.NoError(t, logDB.Create(&model.CreditLogSnapshot{
			LogId: i + 1, RequestId: fmt.Sprintf("r%d", i), UserId: 1, CycleNo: 1, Quota: 1, CreatedAt: 100,
		}).Error)
	}
	assert.Equal(t, int64(0), r001CleanupLogCount(t, logDB))

	r001CleanupTask(t, mainDB, "t-orphan", cutoff, 10)
	var task model.SystemTask
	require.NoError(t, mainDB.Where("task_id = ?", "t-orphan").First(&task).Error)
	runLogCleanupTask(context.Background(), &task, "runner-a")

	assert.Equal(t, int64(0), r001CleanupSideCount(t, logDB), "孤儿侧行必须被排空")
	assert.Equal(t, model.SystemTaskStatusSucceeded, r001TaskStatus(t, mainDB, "t-orphan"))
}

// 侧行删除失败 → 任务立即失败；按 R-003 新清理顺序（先删日志再按 log_id 删快照），
// 本批日志已删除、侧行残留为孤儿（随后重跑排空）；不得出现「日志在而快照已清空」。
// （2026-12-22 R-003 拆解更新：旧断言「不删除任何日志」对应旧顺序，已按新契约改写。）
func TestR001LogCleanupTaskSideFailureFailsAfterLogsDeleted(t *testing.T) {
	mainDB, logDB := r001CleanupServiceDB(t)
	const cutoff = int64(1000)
	r001SeedOldLog(t, logDB, 100)
	r001SeedOldLog(t, logDB, 200)
	require.NoError(t, logDB.Create(&model.CreditLogSnapshot{
		LogId: 1, RequestId: "r", UserId: 1, CycleNo: 1, Quota: 1, CreatedAt: 100,
	}).Error)
	require.NoError(t, logDB.Exec(`CREATE TRIGGER inject_snapshot_delete_fail BEFORE DELETE ON credit_log_snapshot
		BEGIN SELECT RAISE(ABORT, 'inject side delete fail'); END`).Error)

	r001CleanupTask(t, mainDB, "t-side-fail", cutoff, 10)
	var task model.SystemTask
	require.NoError(t, mainDB.Where("task_id = ?", "t-side-fail").First(&task).Error)
	runLogCleanupTask(context.Background(), &task, "runner-a")

	assert.Equal(t, model.SystemTaskStatusFailed, r001TaskStatus(t, mainDB, "t-side-fail"))
	assert.Equal(t, int64(0), r001CleanupLogCount(t, logDB), "R-003 新顺序：本批日志已先删")
	assert.Equal(t, int64(1), r001CleanupSideCount(t, logDB), "中断只残留孤儿快照，不得反向")
}

// 断点恢复：侧行已清（模拟中断恢复）→ 任务只删日志并成功；再跑幂等成功。
func TestR001LogCleanupTaskResumeAfterSideCleared(t *testing.T) {
	mainDB, logDB := r001CleanupServiceDB(t)
	const cutoff = int64(1000)
	for i := 0; i < 3; i++ {
		r001SeedOldLog(t, logDB, 100+int64(i))
	}

	r001CleanupTask(t, mainDB, "t-resume", cutoff, 10)
	var task model.SystemTask
	require.NoError(t, mainDB.Where("task_id = ?", "t-resume").First(&task).Error)
	runLogCleanupTask(context.Background(), &task, "runner-a")

	assert.Equal(t, model.SystemTaskStatusSucceeded, r001TaskStatus(t, mainDB, "t-resume"))
	assert.Equal(t, int64(0), r001CleanupLogCount(t, logDB))
	assert.Equal(t, int64(0), r001CleanupSideCount(t, logDB))

	// 再次运行（无任何旧行）→ 幂等成功
	r001CleanupTask(t, mainDB, "t-resume-2", cutoff, 10)
	task = model.SystemTask{}
	require.NoError(t, mainDB.Where("task_id = ?", "t-resume-2").First(&task).Error)
	runLogCleanupTask(context.Background(), &task, "runner-a")
	assert.Equal(t, model.SystemTaskStatusSucceeded, r001TaskStatus(t, mainDB, "t-resume-2"))
}

// 保留窗统计：>= cutoff 的行不被清理任务触碰。
func TestR001LogCleanupTaskKeepsRetentionWindow(t *testing.T) {
	mainDB, logDB := r001CleanupServiceDB(t)
	const cutoff = int64(1000)
	r001SeedOldLog(t, logDB, 100)
	r001SeedOldLog(t, logDB, cutoff) // 保留
	require.NoError(t, logDB.Create(&model.CreditLogSnapshot{
		LogId: 1, RequestId: "r", UserId: 1, CycleNo: 1, Quota: 1, CreatedAt: cutoff,
	}).Error)

	r001CleanupTask(t, mainDB, "t-window", cutoff, 10)
	var task model.SystemTask
	require.NoError(t, mainDB.Where("task_id = ?", "t-window").First(&task).Error)
	runLogCleanupTask(context.Background(), &task, "runner-a")

	assert.Equal(t, model.SystemTaskStatusSucceeded, r001TaskStatus(t, mainDB, "t-window"))
	assert.Equal(t, int64(1), r001CleanupLogCount(t, logDB), "== cutoff 日志保留")
	assert.Equal(t, int64(1), r001CleanupSideCount(t, logDB), "== cutoff 侧行保留")
}

// ===== 来自 credit_log_cleanup_t012b_test.go =====
// 测试B T-012 清理任务边界 / 失败注入 / 恢复验收用例（owner：测试B，2026-12-17）。
//
// 被测：service/system_task.go runLogCleanupTask + model/log.go DeleteOldCreditSnapshotBatch /
// DeleteCreditSnapshotsByLogIds / DeleteOldLogBatch / CountOldLog 的联动。
// 依据：CLN-01/02 与 D:\test\验收清单-授信-测试B.md TC-B-CLN-01/02（边界/异常/恢复；与测试A 功能专项不重复）。
// R-003 新顺序（T-040）：日志先逐批删→按 log_ids 删侧行→日志删 0 后排空孤儿侧行。
// 覆盖：同窗 logs/侧行按 log_id 对齐 + 多批 + 幂等；侧行删除/日志删除中途失败→失败中止、残留窗口安全、续跑收敛；
// ctx 取消失败关闭；仅孤儿侧行+保留窗共存。
// 只写测试：不改生产、不改开发A/测试A 文件、不 commit/push。

func t012bServiceDB(t *testing.T) (*gorm.DB, *gorm.DB) {
	t.Helper()
	prevDB, prevLogDB := model.DB, model.LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	dir := t.TempDir()
	mainDB, err := gorm.Open(sqlite.Open(dir+"/t012b-main.db"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	logDB, err := gorm.Open(sqlite.Open(dir+"/t012b-log.db"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	for _, db := range []*gorm.DB{mainDB, logDB} {
		sdb, err := db.DB()
		require.NoError(t, err)
		sdb.SetMaxOpenConns(1)
		t.Cleanup(func() { _ = sdb.Close() })
	}
	model.DB, model.LOG_DB = mainDB, logDB
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, mainDB.AutoMigrate(&model.SystemTask{}, &model.SystemTaskLock{}))
	require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.CreditLogSnapshot{}))
	t.Cleanup(func() {
		model.DB, model.LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
	})
	return mainDB, logDB
}

func t012bNewTask(t *testing.T, mainDB *gorm.DB, taskID string, cutoff int64, batch int) *model.SystemTask {
	t.Helper()
	payload, err := json.Marshal(LogCleanupPayload{TargetTimestamp: cutoff, BatchSize: batch})
	require.NoError(t, err)
	task := &model.SystemTask{
		TaskID: taskID, Type: model.SystemTaskTypeLogCleanup, Status: model.SystemTaskStatusRunning,
		LockedBy: "t012b-runner", Payload: string(payload), State: "{}",
	}
	require.NoError(t, mainDB.Create(task).Error)
	require.NoError(t, mainDB.Create(&model.SystemTaskLock{
		Type: "t012b-lock-" + taskID, TaskID: taskID, LockedBy: "t012b-runner",
		LockedUntil: common.GetTimestamp() + 3600,
	}).Error)
	return task
}

func t012bReloadTask(t *testing.T, mainDB *gorm.DB, taskID string) *model.SystemTask {
	t.Helper()
	var task model.SystemTask
	require.NoError(t, mainDB.Where("task_id = ?", taskID).First(&task).Error)
	return &task
}

func t012bSeedLog(t *testing.T, logDB *gorm.DB, logID int, createdAt int64) {
	t.Helper()
	require.NoError(t, logDB.Create(&model.Log{
		Id: logID, UserId: 1, Type: model.LogTypeConsume, Quota: 1, CreatedAt: createdAt,
	}).Error)
}

func t012bSeedSide(t *testing.T, logDB *gorm.DB, logID int, createdAt int64) {
	t.Helper()
	require.NoError(t, logDB.Create(&model.CreditLogSnapshot{
		LogId: logID, RequestId: fmt.Sprintf("t012b-req-%d", logID), UserId: 1, CycleNo: 1, Quota: 1, CreatedAt: createdAt,
	}).Error)
}

func t012bLogIDs(t *testing.T, logDB *gorm.DB) []int {
	t.Helper()
	var ids []int
	require.NoError(t, logDB.Model(&model.Log{}).Order("id").Pluck("id", &ids).Error)
	return ids
}

func t012bSideLogIDs(t *testing.T, logDB *gorm.DB) []int {
	t.Helper()
	var ids []int
	require.NoError(t, logDB.Model(&model.CreditLogSnapshot{}).Order("log_id").Pluck("log_id", &ids).Error)
	return ids
}

// CLN-01/02：同窗 logs 与侧行按 log_id 对齐；batch=2 多批清理；== cutoff 与 > cutoff 都保留；
// 任务 Result/State 准确；重跑幂等（DeletedCount=0，无副作用）。
func TestT012BLogCleanupAlignedWindowNoOrphanBatchAndIdempotent(t *testing.T) {
	mainDB, logDB := t012bServiceDB(t)
	const cutoff = int64(1000)
	old := []struct {
		id int
		ts int64
	}{{1, 900}, {2, 950}, {3, 999}, {4, 900}, {5, 950}}
	for _, r := range old {
		t012bSeedLog(t, logDB, r.id, r.ts)
		t012bSeedSide(t, logDB, r.id, r.ts)
	}
	for _, r := range []struct {
		id int
		ts int64
	}{{6, 1000}, {7, 1001}} {
		t012bSeedLog(t, logDB, r.id, r.ts)
		t012bSeedSide(t, logDB, r.id, r.ts)
	}

	task := t012bNewTask(t, mainDB, "t012b-aligned", cutoff, 2)
	runLogCleanupTask(context.Background(), task, "t012b-runner")
	got := t012bReloadTask(t, mainDB, "t012b-aligned")
	require.Equal(t, model.SystemTaskStatusSucceeded, got.Status, "error=%s", got.Error)
	assert.Equal(t, []int{6, 7}, t012bLogIDs(t, logDB), "仅旧日志被删，== cutoff 与 > cutoff 保留")
	assert.Equal(t, []int{6, 7}, t012bSideLogIDs(t, logDB), "侧表与日志按 log_id 对齐，无孤儿侧行")

	var state LogCleanupState
	require.NoError(t, got.DecodeState(&state))
	assert.Equal(t, int64(5), state.Total)
	assert.Equal(t, int64(5), state.Processed)
	assert.Equal(t, int64(0), state.Remaining)
	assert.Equal(t, 100, state.Progress)
	var result LogCleanupResult
	require.NoError(t, json.Unmarshal([]byte(got.Result), &result))
	assert.Equal(t, int64(5), result.DeletedCount)

	// 重跑幂等：Succeeded、DeletedCount=0、保留行不变。
	task2 := t012bNewTask(t, mainDB, "t012b-aligned-2", cutoff, 2)
	runLogCleanupTask(context.Background(), task2, "t012b-runner")
	got2 := t012bReloadTask(t, mainDB, "t012b-aligned-2")
	require.Equal(t, model.SystemTaskStatusSucceeded, got2.Status, "error=%s", got2.Error)
	require.NoError(t, json.Unmarshal([]byte(got2.Result), &result))
	assert.Zero(t, result.DeletedCount, "无旧行的重跑不得重复计数")
	assert.Equal(t, []int{6, 7}, t012bLogIDs(t, logDB))
	assert.Equal(t, []int{6, 7}, t012bSideLogIDs(t, logDB))
}

// CLN-02 失败注入（R-003 新顺序：日志先删→按 log_ids 删侧行）：batch=2 时，
// 第一批 logs 1,2 与 side 1,2 先清理；第二批 logs 3,4 删除后，侧行删除在 id=4 注入 ABORT →
// 任务 Failed、side 3,4 保留（孤儿窗口）、未处理 log5/side5 与保留窗 log6/side6 不动；
// 修复后重跑：删剩余 log5+side5、日志归零后排空孤儿 side 3,4，收敛到仅保留窗对齐。
// 函数名沿用 T-012 历史命名（语义已按 R-003 更新）。
func TestT012BLogCleanupSideDrainMidFailureKeepsLogsAndResumes(t *testing.T) {
	mainDB, logDB := t012bServiceDB(t)
	const cutoff = int64(1000)
	for id := 1; id <= 5; id++ {
		t012bSeedLog(t, logDB, id, 900)
		t012bSeedSide(t, logDB, id, 900)
	}
	t012bSeedLog(t, logDB, 6, cutoff)
	t012bSeedSide(t, logDB, 6, cutoff)

	require.NoError(t, logDB.Exec(`CREATE TRIGGER t012b_fail_side BEFORE DELETE ON credit_log_snapshot
		WHEN OLD.id = 4 BEGIN SELECT RAISE(ABORT, 't012b inject side fail'); END`).Error)

	task := t012bNewTask(t, mainDB, "t012b-side-fail", cutoff, 2)
	runLogCleanupTask(context.Background(), task, "t012b-runner")
	got := t012bReloadTask(t, mainDB, "t012b-side-fail")
	assert.Equal(t, model.SystemTaskStatusFailed, got.Status)
	assert.Contains(t, got.Error, "inject side fail")
	// 新顺序：日志先删。batch1 logs 1,2+sides 1,2 成功；batch2 logs 3,4 已删但侧行删失败（3,4 整语句回滚留作孤儿）；
	// log5/side5 未处理；保留窗 log6/side6 不动。
	assert.Equal(t, []int{5, 6}, t012bLogIDs(t, logDB), "日志先删：batch1/2 已删 1..4；侧行失败不回滚已删日志")
	assert.Equal(t, []int{3, 4, 5, 6}, t012bSideLogIDs(t, logDB), "batch1 侧行已删；batch2 侧行失败回滚保留；5 未处理；6 保留窗")

	require.NoError(t, logDB.Exec(`DROP TRIGGER t012b_fail_side`).Error)
	task2 := t012bNewTask(t, mainDB, "t012b-side-fail-2", cutoff, 2)
	runLogCleanupTask(context.Background(), task2, "t012b-runner")
	got2 := t012bReloadTask(t, mainDB, "t012b-side-fail-2")
	require.Equal(t, model.SystemTaskStatusSucceeded, got2.Status, "error=%s", got2.Error)
	assert.Equal(t, []int{6}, t012bLogIDs(t, logDB), "续跑只删剩余 log5，保留窗 log6 不动")
	assert.Equal(t, []int{6}, t012bSideLogIDs(t, logDB), "续跑删 side5，日志归零后排空孤儿 side3,4，保留窗 side6 不动")
	var result LogCleanupResult
	require.NoError(t, json.Unmarshal([]byte(got2.Result), &result))
	assert.Equal(t, int64(1), result.DeletedCount, "续跑仅统计本次实际删除的剩余旧日志（前 4 条已由失败任务删除）")
}

// CLN-02 失败注入（R-003 新顺序）：日志删除中途失败 → DeleteOldLogBatch 批次事务回滚，本批日志与侧行均保留、
// 无孤儿；已成功批次 logs/sides 对齐删除；保留窗不动；续跑收敛到仅保留窗。
// 函数名沿用 T-012 历史命名（语义已按 R-003 更新）。
func TestT012BLogCleanupLogDeleteMidFailureDrainsSidesThenResumes(t *testing.T) {
	mainDB, logDB := t012bServiceDB(t)
	const cutoff = int64(1000)
	for id := 1; id <= 5; id++ {
		t012bSeedLog(t, logDB, id, 900)
		t012bSeedSide(t, logDB, id, 900)
	}
	t012bSeedLog(t, logDB, 6, cutoff)
	t012bSeedSide(t, logDB, 6, cutoff)

	require.NoError(t, logDB.Exec(`CREATE TRIGGER t012b_fail_log BEFORE DELETE ON logs
		WHEN OLD.id = 4 BEGIN SELECT RAISE(ABORT, 't012b inject log delete fail'); END`).Error)

	task := t012bNewTask(t, mainDB, "t012b-log-fail", cutoff, 2)
	runLogCleanupTask(context.Background(), task, "t012b-runner")
	got := t012bReloadTask(t, mainDB, "t012b-log-fail")
	assert.Equal(t, model.SystemTaskStatusFailed, got.Status)
	assert.Contains(t, got.Error, "inject log delete fail")

	// 新顺序：batch1 logs1,2+sides1,2 成功；batch2 log 删除触发 ABORT → 整批回滚（logs3,4 未删），
	// 侧行清理未执行（sides3,4 保留）→ 日志与侧行仍对齐、无孤儿；log5/side5 未处理；保留窗 6 不动。
	assert.Equal(t, []int{3, 4, 5, 6}, t012bLogIDs(t, logDB), "batch1 已删 1,2；batch2 日志删除失败整批回滚保留 3,4；5 未处理；6 保留窗")
	assert.Equal(t, []int{3, 4, 5, 6}, t012bSideLogIDs(t, logDB), "batch1 侧行已删 1,2；失败批次未进入侧行删除，3,4 与日志对齐保留；5/6 保留")
	remainingOld := 0
	for _, id := range t012bLogIDs(t, logDB) {
		if id >= 1 && id <= 5 {
			remainingOld++
		}
	}
	assert.Equal(t, 3, remainingOld, "失败后剩余旧日志应为 3,4,5")

	require.NoError(t, logDB.Exec(`DROP TRIGGER t012b_fail_log`).Error)
	task2 := t012bNewTask(t, mainDB, "t012b-log-fail-2", cutoff, 2)
	runLogCleanupTask(context.Background(), task2, "t012b-runner")
	got2 := t012bReloadTask(t, mainDB, "t012b-log-fail-2")
	require.Equal(t, model.SystemTaskStatusSucceeded, got2.Status, "error=%s", got2.Error)
	assert.Equal(t, []int{6}, t012bLogIDs(t, logDB))
	assert.Equal(t, []int{6}, t012bSideLogIDs(t, logDB))
	var result LogCleanupResult
	require.NoError(t, json.Unmarshal([]byte(got2.Result), &result))
	assert.Equal(t, int64(remainingOld), result.DeletedCount, "续跑只统计本次实际删除的剩余旧日志")
}

// 异常路径：ctx 已取消 → 清理失败关闭（任务 Failed、日志与侧行零删除），换新 ctx 重跑收敛。
func TestT012BLogCleanupCanceledCtxFailsClosedAndRetryConverges(t *testing.T) {
	mainDB, logDB := t012bServiceDB(t)
	const cutoff = int64(1000)
	for id := 1; id <= 3; id++ {
		t012bSeedLog(t, logDB, id, 900)
		t012bSeedSide(t, logDB, id, 900)
	}
	t012bSeedLog(t, logDB, 4, cutoff)
	t012bSeedSide(t, logDB, 4, cutoff)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	task := t012bNewTask(t, mainDB, "t012b-cancel", cutoff, 10)
	runLogCleanupTask(ctx, task, "t012b-runner")
	got := t012bReloadTask(t, mainDB, "t012b-cancel")
	assert.Equal(t, model.SystemTaskStatusFailed, got.Status)
	assert.Contains(t, got.Error, "context canceled")
	assert.Equal(t, []int{1, 2, 3, 4}, t012bLogIDs(t, logDB), "取消时不得删日志")
	assert.Equal(t, []int{1, 2, 3, 4}, t012bSideLogIDs(t, logDB), "取消时不得删侧行")

	task2 := t012bNewTask(t, mainDB, "t012b-cancel-2", cutoff, 10)
	runLogCleanupTask(context.Background(), task2, "t012b-runner")
	got2 := t012bReloadTask(t, mainDB, "t012b-cancel-2")
	require.Equal(t, model.SystemTaskStatusSucceeded, got2.Status, "error=%s", got2.Error)
	assert.Equal(t, []int{4}, t012bLogIDs(t, logDB))
	assert.Equal(t, []int{4}, t012bSideLogIDs(t, logDB))
	var result LogCleanupResult
	require.NoError(t, json.Unmarshal([]byte(got2.Result), &result))
	assert.Equal(t, int64(3), result.DeletedCount)
}

// 兼容/部署边界：LOG_DB 侧表尚未迁移（表缺失）时清理任务必须失败关闭、不删日志，
// 不得“侧行删不了就只删日志”留下不可追踪状态；补建表后可重跑收敛。
func TestT012BLogCleanupMissingSideTableFailsClosed(t *testing.T) {
	mainDB, logDB := t012bServiceDB(t)
	const cutoff = int64(1000)
	t012bSeedLog(t, logDB, 1, 900)
	t012bSeedLog(t, logDB, 2, 950)
	t012bSeedLog(t, logDB, 3, cutoff)
	require.NoError(t, logDB.Migrator().DropTable(&model.CreditLogSnapshot{}))

	task := t012bNewTask(t, mainDB, "t012b-no-side-table", cutoff, 10)
	runLogCleanupTask(context.Background(), task, "t012b-runner")
	got := t012bReloadTask(t, mainDB, "t012b-no-side-table")
	assert.Equal(t, model.SystemTaskStatusFailed, got.Status)
	assert.Contains(t, got.Error, "credit_log_snapshot")
	assert.Equal(t, []int{1, 2, 3}, t012bLogIDs(t, logDB), "侧表不可用不得删除任何日志（失败关闭）")

	require.NoError(t, logDB.AutoMigrate(&model.CreditLogSnapshot{}))
	task2 := t012bNewTask(t, mainDB, "t012b-no-side-table-2", cutoff, 10)
	runLogCleanupTask(context.Background(), task2, "t012b-runner")
	got2 := t012bReloadTask(t, mainDB, "t012b-no-side-table-2")
	require.Equal(t, model.SystemTaskStatusSucceeded, got2.Status, "error=%s", got2.Error)
	assert.Equal(t, []int{3}, t012bLogIDs(t, logDB))
	assert.Empty(t, t012bSideLogIDs(t, logDB))
}

// 边界：保留窗内仍有日志/侧行，同时存在旧孤儿侧行（无对应旧日志）→ 孤儿被排空、
// 保留窗原样保留、DeletedCount=0（只统计日志）、任务成功；batch=1 逐条删除。
func TestT012BLogCleanupOrphanOnlyWithRetentionRows(t *testing.T) {
	mainDB, logDB := t012bServiceDB(t)
	const cutoff = int64(1000)
	t012bSeedLog(t, logDB, 10, cutoff)
	t012bSeedSide(t, logDB, 10, cutoff)
	// 旧孤儿侧行：无对应 logs 行
	t012bSeedSide(t, logDB, 21, 900)
	t012bSeedSide(t, logDB, 22, 950)
	t012bSeedSide(t, logDB, 23, 999)

	task := t012bNewTask(t, mainDB, "t012b-orphan", cutoff, 1)
	runLogCleanupTask(context.Background(), task, "t012b-runner")
	got := t012bReloadTask(t, mainDB, "t012b-orphan")
	require.Equal(t, model.SystemTaskStatusSucceeded, got.Status, "error=%s", got.Error)
	assert.Equal(t, []int{10}, t012bLogIDs(t, logDB), "保留窗日志不动")
	assert.Equal(t, []int{10}, t012bSideLogIDs(t, logDB), "旧孤儿侧行必须排空，保留窗侧行保留")
	var result LogCleanupResult
	require.NoError(t, json.Unmarshal([]byte(got.Result), &result))
	assert.Zero(t, result.DeletedCount, "孤儿侧行不计入日志 DeleteCount（保持既有统计口径）")
	var state LogCleanupState
	require.NoError(t, got.DecodeState(&state))
	assert.Equal(t, int64(0), state.Remaining)
	assert.Equal(t, 100, state.Progress)
}

// ===== 来自 credit_cleanup_order_r003_test.go =====
// T-036 后端红测（测试A，2026-12-22）——R-003 问题③：清理顺序契约。
//
// 契约依据（技术负责人 R-003 拆解）：runLogCleanupTask 先删日志（DeleteOldLogBatch 返回
// log_ids）再按 log_id 删快照（DeleteCreditSnapshotsByLogIds）——中断后最多残留孤儿快照，
// 不会出现「日志在而快照已清空」；重算守护配合拒绝 0 覆盖（见 model 侧用例）。
//
// 红基线口径：开发A T-040 已提前落盘新顺序（system_task.go 14:00 前后），本文件用例按当前
// 磁盘实现预期为绿（锁契约），如实声明；旧顺序用例（本包 credit_log_cleanup_r001_test.go
// 「侧行失败不删日志」）已按新契约更新。
// 只写测试：不改生产、不改他人测试、不 commit/push。

// TC-036-14 白盒契约：runLogCleanupTask 中 DeleteOldLogBatch 必须先于
// DeleteCreditSnapshotsByLogIds，且快照删除使用日志删除返回的 logIds。
func TestR003CleanupDeletesLogsBeforeSnapshotsByLogId(t *testing.T) {
	src, err := os.ReadFile("system_task.go")
	require.NoError(t, err)
	code := string(src)

	delLogs := strings.Index(code, "DeleteOldLogBatch(")
	delSnaps := strings.Index(code, "DeleteCreditSnapshotsByLogIds(")
	require.GreaterOrEqual(t, delLogs, 0, "必须调用 DeleteOldLogBatch")
	require.GreaterOrEqual(t, delSnaps, 0, "必须调用 DeleteCreditSnapshotsByLogIds")
	assert.Less(t, delLogs, delSnaps, "必须先删日志、再按 log_id 删快照")

	// 日志删除的返回值 logIds 必须作为快照删除的入参：
	// logIds 出现在 DeleteOldLogBatch 调用的左值侧（向上放宽 40 字符覆盖 LHS），
	// 且出现在 DeleteCreditSnapshotsByLogIds 的实参里。
	lo := delLogs - 40
	if lo < 0 {
		lo = 0
	}
	between := code[lo:delSnaps]
	assert.Contains(t, between, "logIds", "快照删除入参必须来自日志删除返回的 log_ids")
	assert.Contains(t, code[delSnaps:delSnaps+80], "logIds", "DeleteCreditSnapshotsByLogIds 必须传入 logIds")
}

// TC-036-15 行为：日志与其同 log_id 快照同批清除，孤儿快照随后排空，任务成功。
func TestR003CleanupClearsLogsAndTheirSnapshotsThenOrphans(t *testing.T) {
	mainDB, logDB := r001CleanupServiceDB(t)
	const cutoff = int64(1000)
	for _, ts := range []int64{100, 200, 300} {
		r001SeedOldLog(t, logDB, ts)
	}
	// 快照：log_id=1、2（与日志同 id）；log_id=9 孤儿（无对应日志）。
	for _, snap := range []struct {
		logID int
		req   string
		ts    int64
	}{{1, "r003-1", 100}, {2, "r003-2", 200}, {9, "r003-9", 50}} {
		require.NoError(t, logDB.Create(&model.CreditLogSnapshot{
			LogId: snap.logID, RequestId: snap.req, UserId: 1, CycleNo: 1, Quota: 1, CreatedAt: snap.ts,
		}).Error)
	}

	r001CleanupTask(t, mainDB, "t-r003-order", cutoff, 10)
	var task model.SystemTask
	require.NoError(t, mainDB.Where("task_id = ?", "t-r003-order").First(&task).Error)
	runLogCleanupTask(context.Background(), &task, "runner-a")

	assert.Equal(t, model.SystemTaskStatusSucceeded, r001TaskStatus(t, mainDB, "t-r003-order"))
	assert.Equal(t, int64(0), r001CleanupLogCount(t, logDB), "旧日志必须清空")
	assert.Equal(t, int64(0), r001CleanupSideCount(t, logDB), "同 log_id 快照与孤儿快照必须全部排空")
}
