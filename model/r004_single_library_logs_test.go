package model

// R-004-1 单库全新部署建 logs 表补验测试（测试A，2026-12-22，阶段18）。
// 契约：InitLogDB 单库分支（LOG_SQL_DSN 空）在 common.IsMasterNode 时调用
// migrateLogTableCheckOnlyDB(DB)——全新库建 logs 表、旧库只结构检查不 ALTER；
// 非 master 不建 logs；无论 master 与否均确保授信侧表（ensureCreditLogSnapshotTable）。
// 被测：model/main.go:236-247。只写测试：不改生产、不改既有测试、不 commit/push。

import (
	"path/filepath"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// r004SingleLibInitLogDB 准备单库模式（LOG_SQL_DSN 空）的隔离文件库并接管 DB/LOG_DB 与 IsMasterNode。
func r004SingleLibInitLogDB(t *testing.T, master bool) {
	t.Helper()
	prevDB, prevLog := DB, LOG_DB
	prevMaster := common.IsMasterNode
	t.Setenv("LOG_SQL_DSN", "")
	dir := t.TempDir()
	db := r001OpenFileDB(t, filepath.Join(dir, "qa-r004-single.db"))
	DB, LOG_DB = db, db
	common.IsMasterNode = master
	t.Cleanup(func() {
		DB, LOG_DB = prevDB, prevLog
		common.IsMasterNode = prevMaster
	})
}

// TC-R004-1a：master 单库全新库经真实 InitLogDB → logs 表存在、授信侧表存在。
func TestR004SingleLibraryMasterCreatesLogs(t *testing.T) {
	r004SingleLibInitLogDB(t, true)
	require.NoError(t, InitLogDB())
	assert.True(t, DB.Migrator().HasTable(&Log{}), "master 单库全新库必须建 logs 表")
	assert.True(t, DB.Migrator().HasTable(&CreditLogSnapshot{}), "授信侧表照常确保")
}

// TC-R004-1b：非 master 单库全新库经真实 InitLogDB → 不建 logs、仍确保授信侧表。
func TestR004SingleLibraryNonMasterSkipsLogs(t *testing.T) {
	r004SingleLibInitLogDB(t, false)
	require.NoError(t, InitLogDB())
	assert.False(t, DB.Migrator().HasTable(&Log{}), "非 master 不建 logs 表")
	assert.True(t, DB.Migrator().HasTable(&CreditLogSnapshot{}), "非 master 仍确保授信侧表")
}
