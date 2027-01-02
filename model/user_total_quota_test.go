package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 非 PostgreSQL（默认 SQLite）：热表仍保留完整历史，恢复旧的在线净额补齐逻辑。
func TestFillUsersTotalQuotaRestoresLegacyBackfillOnSQLite(t *testing.T) {
	truncateTables(t)

	users := []*User{
		{Id: 101, Username: "seedance-user", AffCode: "seedance-101", Quota: 7000, UsedQuota: 5000},
		{Id: 102, Username: "unused-user", AffCode: "unused-102", Quota: 4000},
	}
	require.NoError(t, DB.Create(users).Error)
	require.NoError(t, LOG_DB.Create([]Log{
		{UserId: 101, Type: LogTypeConsume, Quota: 5000},
		{UserId: 101, Type: LogTypeRefund, Quota: 2000},
	}).Error)

	require.NoError(t, FillUsersTotalQuota(users))
	require.NotNil(t, users[0].TotalQuota)
	assert.EqualValues(t, 10000, *users[0].TotalQuota, "quota 7000 + max(consume 5000 - refund 2000, 0)")
	require.NotNil(t, users[1].TotalQuota)
	assert.EqualValues(t, 4000, *users[1].TotalQuota)

	var persistedTotal *int64
	require.NoError(t, DB.Model(&User{}).Where("id = ?", 101).Select("total_quota").Scan(&persistedTotal).Error)
	require.NotNil(t, persistedTotal)
	assert.EqualValues(t, 10000, *persistedTotal)
}

// PostgreSQL 且冷表已有历史数据：热表不再完整，禁止用热表净额回填 users.total_quota。
func TestFillUsersTotalQuotaSkipsBackfillWhenArchiveHasColdData(t *testing.T) {
	truncateTables(t)
	createColdLayerTablesForSQLiteTest(t)
	// 冷表开关关闭也视为已启用冷热分层：历史可能已被迁出热表，不能再用热表近似。
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, false)

	users := []*User{
		{Id: 111, Username: "cold-user", AffCode: "cold-111", Quota: 7000, UsedQuota: 5000},
	}
	require.NoError(t, DB.Create(users).Error)
	require.NoError(t, LOG_DB.Create(&Log{UserId: 111, Type: LogTypeConsume, Quota: 5000, Other: `{}`}).Error)
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&Log{UserId: 111, Type: LogTypeConsume, Quota: 5000, Other: `{}`}).Error)

	require.NoError(t, FillUsersTotalQuota(users))
	assert.Nil(t, users[0].TotalQuota, "已有冷表历史时缺失 total_quota 应保持 NULL")

	var persistedTotal *int64
	require.NoError(t, DB.Model(&User{}).Where("id = ?", 111).Select("total_quota").Scan(&persistedTotal).Error)
	assert.Nil(t, persistedTotal)
}

func TestQuotaConsumptionAndRefundDoNotChangePersistedTotal(t *testing.T) {
	truncateTables(t)

	totalQuota := int64(10000)
	user := &User{Id: 103, Username: "stable-total-user", AffCode: "stable-103", Quota: 8000, TotalQuota: &totalQuota}
	require.NoError(t, DB.Create(user).Error)

	require.NoError(t, DecreaseUserQuota(user.Id, 1000, true))
	require.NoError(t, IncreaseUserQuota(user.Id, 500, true))

	var reloaded User
	require.NoError(t, DB.Select("quota", "total_quota").First(&reloaded, user.Id).Error)
	assert.Equal(t, 7500, reloaded.Quota)
	require.NotNil(t, reloaded.TotalQuota)
	assert.EqualValues(t, 10000, *reloaded.TotalQuota)
}

func TestConfiguredQuotaChangesUpdatePersistedTotal(t *testing.T) {
	truncateTables(t)

	totalQuota := int64(10000)
	user := &User{Id: 104, Username: "configured-total-user", AffCode: "configured-104", Quota: 8000, TotalQuota: &totalQuota}
	require.NoError(t, DB.Create(user).Error)

	require.NoError(t, IncreaseUserQuotaAndTotal(user.Id, 2000))
	require.NoError(t, DecreaseUserQuotaAndTotal(user.Id, 500))
	require.NoError(t, OverrideUserQuotaAndTotal(user.Id, 9500, 7000))

	var reloaded User
	require.NoError(t, DB.Select("quota", "total_quota").First(&reloaded, user.Id).Error)
	assert.Equal(t, 7000, reloaded.Quota)
	require.NotNil(t, reloaded.TotalQuota)
	assert.EqualValues(t, 9000, *reloaded.TotalQuota)
}
