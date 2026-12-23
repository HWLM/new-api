// R-012 合并测试文件（测试A，2026-12-23）：由 credit_log_cleanup_r001_test.go + credit_log_cleanup_t012b_test.go 合并而来。
// 只合并未改断言语义；生产代码零改动。
package model

import (
	"context"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"path/filepath"
	"strings"
	"testing"
)

// ===== 来自 credit_log_cleanup_r001_test.go =====
// R-001 T-012 侧表清理函数专项测试（测试A，2026-12-17）。
//
// 被测：model/log.go DeleteOldCreditSnapshotBatch（cutoff 边界/批大小/断点重跑/
// CH 跳过/取消/独立 LOG_DB）。
// 依据：D:\test\验收清单-授信-测试B.md TC-B-CLN-01/02/03。
// 只写测试：不改生产、不改既有断言、不 commit/push。

func r001CleanupModelDB(t *testing.T) *gorm.DB {
	t.Helper()
	prevDB, prevLogDB := DB, LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	DB, LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, db.AutoMigrate(&Log{}, &CreditLogSnapshot{}))
	t.Cleanup(func() {
		DB, LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
		_ = sqlDB.Close()
	})
	return db
}

func r001SeedSide(t *testing.T, db *gorm.DB, createdAt int64) {
	t.Helper()
	var maxID int64
	require.NoError(t, db.Model(&CreditLogSnapshot{}).Select("COALESCE(MAX(id), 0)").Scan(&maxID).Error)
	require.NoError(t, db.Create(&CreditLogSnapshot{LogId: int(maxID) + 1, RequestId: "r", UserId: 1, CycleNo: 1, Quota: 1, CreatedAt: createdAt}).Error)
}

func r001SideCount(t *testing.T, db *gorm.DB) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Model(&CreditLogSnapshot{}).Count(&n).Error)
	return n
}

// CLN-01：cutoff 边界——< cutoff 删、== cutoff 与 > cutoff 留。
func TestR001CreditSnapshotCleanupCutoffBoundary(t *testing.T) {
	db := r001CleanupModelDB(t)
	const cutoff = int64(1000)
	r001SeedSide(t, db, 990)    // 删
	r001SeedSide(t, db, 999)    // 删
	r001SeedSide(t, db, cutoff) // 留（==）
	r001SeedSide(t, db, 1100)   // 留（>）

	n, err := DeleteOldCreditSnapshotBatch(context.Background(), cutoff, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(2), n, "只删 < cutoff")
	assert.Equal(t, int64(2), r001SideCount(t, db))
}

// CLN-02：真实批大小 + 断点重跑幂等（无孤儿、无误删）。
func TestR001CreditSnapshotCleanupBatchAndResume(t *testing.T) {
	db := r001CleanupModelDB(t)
	const cutoff = int64(1000)
	for i := int64(0); i < 10; i++ {
		r001SeedSide(t, db, 100+i)
	}

	n1, err := DeleteOldCreditSnapshotBatch(context.Background(), cutoff, 4)
	require.NoError(t, err)
	assert.Equal(t, int64(4), n1)
	n2, _ := DeleteOldCreditSnapshotBatch(context.Background(), cutoff, 4)
	assert.Equal(t, int64(4), n2)
	n3, _ := DeleteOldCreditSnapshotBatch(context.Background(), cutoff, 4)
	assert.Equal(t, int64(2), n3)
	// 断点重跑：已清空后再跑=0，无孤儿无副作用
	n4, err := DeleteOldCreditSnapshotBatch(context.Background(), cutoff, 4)
	require.NoError(t, err)
	assert.Equal(t, int64(0), n4)
	assert.Equal(t, int64(0), r001SideCount(t, db))
}

// limit<=0 → 默认 100，单批最多删 100。
func TestR001CreditSnapshotCleanupDefaultLimit(t *testing.T) {
	db := r001CleanupModelDB(t)
	const cutoff = int64(1000)
	for i := int64(0); i < 105; i++ {
		r001SeedSide(t, db, 100+i)
	}
	n, err := DeleteOldCreditSnapshotBatch(context.Background(), cutoff, 0)
	require.NoError(t, err)
	assert.Equal(t, int64(100), n, "limit<=0 默认 100")
	assert.Equal(t, int64(5), r001SideCount(t, db))
}

// CLN-03 白盒：CH 跳过侧行删除且行保留（部署门禁实测由 T-011 enable 承担）。
func TestR001CreditSnapshotCleanupCHSkip(t *testing.T) {
	db := r001CleanupModelDB(t)
	r001SeedSide(t, db, 100)
	prev := common.LogDatabaseType()
	common.SetLogDatabaseType(common.DatabaseTypeClickHouse)
	defer common.SetLogDatabaseType(prev)

	n, err := DeleteOldCreditSnapshotBatch(context.Background(), 1000, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(0), n)
	assert.Equal(t, int64(1), r001SideCount(t, db), "CH 分支不得删除侧行")
}

// 已取消 ctx → 立即返回错误。
func TestR001CreditSnapshotCleanupCanceledCtx(t *testing.T) {
	db := r001CleanupModelDB(t)
	r001SeedSide(t, db, 100)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := DeleteOldCreditSnapshotBatch(ctx, 1000, 100)
	assert.Error(t, err)
	assert.Equal(t, int64(1), r001SideCount(t, db))
}

// 独立 LOG_DB：删除只作用于日志库侧表。
func TestR001CreditSnapshotCleanupSplitLogDB(t *testing.T) {
	dir := t.TempDir()
	mainDB := r001OpenFileDB(t, dir+"/qa-t012-main.db")
	logDB := r001OpenFileDB(t, dir+"/qa-t012-log.db")
	prevDB, prevLogDB := DB, LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	DB, LOG_DB = mainDB, logDB
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		DB, LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
	})
	require.NoError(t, logDB.AutoMigrate(&Log{}, &CreditLogSnapshot{}))

	require.NoError(t, logDB.Create(&CreditLogSnapshot{LogId: 0, RequestId: "r", UserId: 1, CycleNo: 1, Quota: 1, CreatedAt: 100}).Error)
	n, err := DeleteOldCreditSnapshotBatch(context.Background(), 1000, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	var cnt int64
	require.NoError(t, logDB.Model(&CreditLogSnapshot{}).Count(&cnt).Error)
	assert.Equal(t, int64(0), cnt, "独立模式侧行必须从日志库删除")
}

// ===== 来自 credit_log_cleanup_t012b_test.go =====
// 测试B T-012 侧表批删边界 / 查询计划验收用例（owner：测试B，2026-12-17）。
//
// 被测：model/log.go DeleteOldCreditSnapshotBatch —— 同一 created_at 多行按 id 稳定分批、
// limit=1/负数/空表、cutoff 保留窗、查询计划走 created_at 索引（CLN-01/02/04，测试B 验收清单 TC-B-CLN-*）。
// 只写测试：不改生产、不改开发A/测试A 文件、不 commit/push。

func t012bModelDB(t *testing.T) *gorm.DB {
	t.Helper()
	prevDB, prevLogDB := DB, LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	db, err := gorm.Open(sqlite.Open(filepath.Join(t.TempDir(), "t012b-model.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	sdb, err := db.DB()
	require.NoError(t, err)
	sdb.SetMaxOpenConns(1)
	DB, LOG_DB = db, db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	require.NoError(t, db.AutoMigrate(&Log{}, &CreditLogSnapshot{}))
	t.Cleanup(func() {
		DB, LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
		_ = sdb.Close()
	})
	return db
}

func t012bSeedSide(t *testing.T, db *gorm.DB, logID int, createdAt int64) {
	t.Helper()
	require.NoError(t, db.Create(&CreditLogSnapshot{
		LogId: logID, RequestId: fmt.Sprintf("t012b-%d", logID), UserId: 1, CycleNo: 1, Quota: 1, CreatedAt: createdAt,
	}).Error)
}

// 同一 created_at 多行必须按 (created_at, id) 稳定分批：limit=3 时先删 id 最小的 3 行，
// 不越过 cutoff；随后批删清剩余旧行，>= cutoff 一行不动。
func TestT012BDeleteOldCreditSnapshotBatchTieOrderAndLimit(t *testing.T) {
	db := t012bModelDB(t)
	const cutoff = int64(1000)
	// created_at=900: log_id 1..4；901: 5,6；999: 7；保留窗 1000: 8,9；1001: 10
	for _, logID := range []int{1, 2, 3, 4} {
		t012bSeedSide(t, db, logID, 900)
	}
	for _, logID := range []int{5, 6} {
		t012bSeedSide(t, db, logID, 901)
	}
	t012bSeedSide(t, db, 7, 999)
	t012bSeedSide(t, db, 8, 1000)
	t012bSeedSide(t, db, 9, 1000)
	t012bSeedSide(t, db, 10, 1001)

	n1, err := DeleteOldCreditSnapshotBatch(context.Background(), cutoff, 3)
	require.NoError(t, err)
	assert.Equal(t, int64(3), n1, "首批应删 3 行")

	var remaining []CreditLogSnapshot
	require.NoError(t, db.Order("created_at, id").Find(&remaining).Error)
	require.Len(t, remaining, 7)
	// 同 created_at=900 的 4 行中，按 id 升序删掉 1,2,3，剩 log_id=4。
	assert.Equal(t, int64(900), remaining[0].CreatedAt)
	assert.Equal(t, 4, remaining[0].LogId, "同一 created_at 多行应按 id 稳定分批")
	var at900 int64
	require.NoError(t, db.Model(&CreditLogSnapshot{}).Where("created_at = ?", 900).Count(&at900).Error)
	assert.Equal(t, int64(1), at900)

	n2, err := DeleteOldCreditSnapshotBatch(context.Background(), cutoff, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(4), n2, "第二批应删剩余旧行 1+2+1=4 行")
	require.NoError(t, db.Order("id").Find(&remaining).Error)
	require.Len(t, remaining, 3, "仅剩 >= cutoff 的 3 行")
	var logIDs []int
	for _, r := range remaining {
		logIDs = append(logIDs, r.LogId)
	}
	assert.Equal(t, []int{8, 9, 10}, logIDs, "== cutoff 与 > cutoff 必须保留")

	n3, err := DeleteOldCreditSnapshotBatch(context.Background(), cutoff, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(0), n3, "旧行清空后再删应为 0（幂等）")
}

// CLN-04 索引/性能边界：侧表删除的取 id 查询必须走 created_at 索引，不得全表 SCAN。
func TestT012BDeleteOldCreditSnapshotBatchQueryPlanUsesCreatedIndex(t *testing.T) {
	db := t012bModelDB(t)
	for i := 0; i < 20; i++ {
		t012bSeedSide(t, db, 1000+i, int64(100+i))
	}
	for i := 0; i < 5; i++ {
		t012bSeedSide(t, db, 2000+i, int64(1000+i))
	}

	rows, err := db.Raw(`EXPLAIN QUERY PLAN SELECT id FROM credit_log_snapshot WHERE created_at < ? ORDER BY created_at, id LIMIT ?`, 1000, 100).Rows()
	require.NoError(t, err)
	defer rows.Close()
	var details []string
	for rows.Next() {
		var id, parent, notUsed int
		var detail string
		require.NoError(t, rows.Scan(&id, &parent, &notUsed, &detail))
		details = append(details, detail)
	}
	require.NoError(t, rows.Err())
	plan := strings.Join(details, " | ")
	t.Logf("EXPLAIN QUERY PLAN: %s", plan)
	assert.Contains(t, plan, "idx_credit_log_snapshot_created", "清理取 id 查询应使用 created_at 索引")
	assert.NotContains(t, plan, "SCAN credit_log_snapshot", "不得全表扫描侧表")

	n, err := DeleteOldCreditSnapshotBatch(context.Background(), 1000, 100)
	require.NoError(t, err)
	assert.Equal(t, int64(20), n)
}

// 空表、limit=1 逐行、limit 负数默认 100、cutoff=0 不删。
func TestT012BDeleteOldCreditSnapshotBatchEdgeLimits(t *testing.T) {
	t.Run("empty_table", func(t *testing.T) {
		db := t012bModelDB(t)
		var cnt int64
		require.NoError(t, db.Model(&CreditLogSnapshot{}).Count(&cnt).Error)
		assert.Zero(t, cnt)
		n, err := DeleteOldCreditSnapshotBatch(context.Background(), 1000, 10)
		require.NoError(t, err)
		assert.Zero(t, n)
	})

	t.Run("limit_one_deletes_one_per_call", func(t *testing.T) {
		db := t012bModelDB(t)
		for i := 0; i < 3; i++ {
			t012bSeedSide(t, db, i+1, int64(100+i))
		}
		for i := 0; i < 3; i++ {
			n, err := DeleteOldCreditSnapshotBatch(context.Background(), 1000, 1)
			require.NoError(t, err)
			assert.Equal(t, int64(1), n)
		}
		n, err := DeleteOldCreditSnapshotBatch(context.Background(), 1000, 1)
		require.NoError(t, err)
		assert.Zero(t, n)
	})

	t.Run("negative_limit_defaults_to_100", func(t *testing.T) {
		db := t012bModelDB(t)
		for i := 0; i < 3; i++ {
			t012bSeedSide(t, db, i+1, int64(100+i))
		}
		n, err := DeleteOldCreditSnapshotBatch(context.Background(), 1000, -7)
		require.NoError(t, err)
		assert.Equal(t, int64(3), n, "limit<=0 默认 100，应清掉全部 3 条旧行")
	})

	t.Run("cutoff_zero_deletes_nothing", func(t *testing.T) {
		db := t012bModelDB(t)
		t012bSeedSide(t, db, 1, 0)
		t012bSeedSide(t, db, 2, 100)
		n, err := DeleteOldCreditSnapshotBatch(context.Background(), 0, 10)
		require.NoError(t, err)
		assert.Zero(t, n, "created_at < 0 不应删除任何行")
		var cnt int64
		require.NoError(t, db.Model(&CreditLogSnapshot{}).Count(&cnt).Error)
		assert.Equal(t, int64(2), cnt)
	})
}
