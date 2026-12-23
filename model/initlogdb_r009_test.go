package model

// T-064 R-009 后端红测先行（测试A，2026-12-22）——7 独立日志库非 master 建授信侧表。
//
// 契约：InitLogDB 独立日志库分支（LOG_SQL_DSN 非空）在非 master 早退前必须
// ensureCreditLogSnapshotTable(LOG_DB)，避免滚动升级 worker 先起时丢日志/统计报错。
// 被测：model/main.go:270-275。红基线预期：实现前早退分支不建侧表（红）。
// 只写测试：不改生产、不改既有测试、不 commit/push。

import (
	"path/filepath"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestR009InitLogDBSplitNonMasterEnsuresSnapshot 独立日志库 + 非 master → LOG_DB 必须有授信侧表。
func TestR009InitLogDBSplitNonMasterEnsuresSnapshot(t *testing.T) {
	prevDB, prevLog := DB, LOG_DB
	prevMaster := common.IsMasterNode
	prevPath := common.SQLitePath
	dir := t.TempDir()
	mainDB := r001OpenFileDB(t, filepath.Join(dir, "r009-main.db"))
	DB = mainDB
	common.SQLitePath = filepath.Join(dir, "r009-log.db") + "?_busy_timeout=30000"
	t.Setenv("LOG_SQL_DSN", "local")
	common.IsMasterNode = false
	t.Cleanup(func() {
		DB, LOG_DB = prevDB, prevLog
		common.IsMasterNode = prevMaster
		common.SQLitePath = prevPath
	})

	require.NoError(t, InitLogDB())
	// 先于恢复注册连接关闭，避免 Windows 下 TempDir 清理时日志库文件仍被占用。
	logSQLDB, err := LOG_DB.DB()
	require.NoError(t, err)
	t.Cleanup(func() { _ = logSQLDB.Close() })
	assert.NotSame(t, DB, LOG_DB, "独立日志库分支 LOG_DB 独立于主库")
	assert.True(t, LOG_DB.Migrator().HasTable(&CreditLogSnapshot{}),
		"独立日志库非 master 早退前必须建授信侧表（实现前为红）")
}
