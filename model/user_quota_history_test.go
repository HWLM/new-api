package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestGetUserQuotaHistoryFiltersAndPaginatesQuotaChanges(t *testing.T) {
	truncateTables(t)

	quotaOperation := OperationTypeQuota
	otherOperation := "security"
	beforeQuota := int64(8000)
	afterQuota := int64(3000)
	require.NoError(t, LOG_DB.Create([]Log{
		{Id: 1, UserId: 201, Type: LogTypeConsume, Quota: 5000, BeforeQuota: &beforeQuota, AfterQuota: &afterQuota, Content: "consume"},
		{Id: 2, UserId: 201, Type: LogTypeRefund, Quota: 2000, Content: "refund"},
		{Id: 3, UserId: 201, Type: LogTypeManage, Quota: -1000, OperationType: &quotaOperation, Content: "adjust"},
		{Id: 4, UserId: 201, Type: LogTypeTopup, Content: "topup"},
		{Id: 5, UserId: 201, Type: LogTypeManage, OperationType: &otherOperation, Content: "security"},
		{Id: 6, UserId: 201, Type: LogTypeError, Content: "error"},
		{Id: 7, UserId: 202, Type: LogTypeConsume, Quota: 9000, Content: "other user"},
	}).Error)

	firstPage, total, err := GetUserQuotaHistory(201, 0, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(4), total)
	require.Len(t, firstPage, 2)
	assert.Equal(t, []int{4, 3}, []int{firstPage[0].Id, firstPage[1].Id})

	secondPage, total, err := GetUserQuotaHistory(201, 2, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(4), total)
	require.Len(t, secondPage, 2)
	assert.Equal(t, []int{2, 1}, []int{secondPage[0].Id, secondPage[1].Id})
	require.NotNil(t, secondPage[1].BeforeQuota)
	require.NotNil(t, secondPage[1].AfterQuota)
	assert.Equal(t, beforeQuota, *secondPage[1].BeforeQuota)
	assert.Equal(t, afterQuota, *secondPage[1].AfterQuota)

	newerDelta, hasUnknown, err := GetUserQuotaHistoryNewerDelta(201, secondPage[0].Id)
	require.NoError(t, err)
	assert.Equal(t, int64(-1000), newerDelta)
	assert.True(t, hasUnknown)
}

// QH-02 · 显式传更早时间窗 → 命中冷表 logs_archive，返回冷区记录（开关开）。
func TestGetUserQuotaHistoryFilteredRangeReadsColdTable(t *testing.T) {
	truncateTables(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	now := common.GetTimestamp()
	hotStart := LogHotStartUnix(now)

	// 冷表：更早于热窗的 consume 记录
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&[]Log{
		{Id: 5, UserId: 9001, Type: LogTypeConsume, Quota: 111, CreatedAt: hotStart - 20*LogSecondsPerDay},
		{Id: 6, UserId: 9001, Type: LogTypeConsume, Quota: 222, CreatedAt: hotStart - 10*LogSecondsPerDay},
	}).Error)
	// 热表：热窗内记录（显式更早窗口不应命中）
	require.NoError(t, LOG_DB.Create(&Log{
		Id: 7, UserId: 9001, Type: LogTypeConsume, Quota: 999, CreatedAt: now - 5,
	}).Error)

	// 显式传更早窗口 [hotStart-25 天, hotStart)：只命中冷表
	logs, total, err := GetUserQuotaHistoryFilteredRange(9001, 0, "", hotStart-25*LogSecondsPerDay, hotStart-1, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total)
	require.Len(t, logs, 2)
	assert.Equal(t, []int{6, 5}, []int{logs[0].Id, logs[1].Id}, "冷表按 created_at DESC, id DESC 返回")
}

func TestGetUserQuotaHistoryFilteredRangeColdTableOrdersByCreatedAtThenID(t *testing.T) {
	truncateTables(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	now := common.GetTimestamp()
	hotStart := LogHotStartUnix(now)
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&[]Log{
		{Id: 20, UserId: 9003, Type: LogTypeConsume, Quota: 1, CreatedAt: hotStart - 20*LogSecondsPerDay},
		{Id: 10, UserId: 9003, Type: LogTypeConsume, Quota: 2, CreatedAt: hotStart - 10*LogSecondsPerDay},
		{Id: 30, UserId: 9003, Type: LogTypeConsume, Quota: 3, CreatedAt: hotStart - 10*LogSecondsPerDay},
	}).Error)

	logs, total, err := GetUserQuotaHistoryFilteredRange(9003, 0, "", hotStart-25*LogSecondsPerDay, hotStart-1, 0, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(3), total)
	require.Len(t, logs, 3)
	assert.Equal(t, []int{30, 10, 20}, []int{logs[0].Id, logs[1].Id, logs[2].Id})
}

// QH-03 · 历史查询必带 created_at 范围：捕获 SQL 断言 WHERE 含 created_at >= / <，
// 禁止无界全表扫描。
func TestGetUserQuotaHistoryFilteredRangeBindsCreatedAtRange(t *testing.T) {
	truncateTables(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	now := common.GetTimestamp()
	hotStart := LogHotStartUnix(now)

	sql := captureLogQuerySQL(t, func() {
		_, _, _ = GetUserQuotaHistoryFilteredRange(9002, 0, "", hotStart-40*LogSecondsPerDay, hotStart-31*LogSecondsPerDay, 0, 10)
	})
	assert.Contains(t, sql, "created_at >=", "更早路径查询必须带 created_at 下界")
	assert.Contains(t, sql, "created_at <", "更早路径查询必须带 created_at 上界")
}
