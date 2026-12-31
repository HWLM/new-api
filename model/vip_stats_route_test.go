package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func setupVipRouteTest(t *testing.T) int64 {
	t.Helper()
	truncateTables(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
	require.NoError(t, EnsureLogArchiveStateTables(LOG_DB))
	require.NoError(t, DB.AutoMigrate(&CreditLogSnapshot{}, &VipDailyConsumption{}, &VipHourlyConsumption{}, &DailySummary{}))
	return common.GetTimestamp()
}

// VIP 日/小时统计按自然日路由：ready 日读冷表，未 ready 日读热表，跨多日区间合并结果。
func TestSumLogsByTimeRangeRoutedUsesReadyDay(t *testing.T) {
	now := setupVipRouteTest(t)
	todayStart := LogTodayStartUnix(now)
	readyDay := todayStart - 40*LogSecondsPerDay
	notReadyDay := readyDay + LogSecondsPerDay
	hotDay := todayStart - 5*LogSecondsPerDay

	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&Log{
		UserId: 1, Type: LogTypeConsume, Quota: 100, PromptTokens: 5, CompletionTokens: 7,
		ClaudeCacheTokens: 9, CreatedAt: readyDay + 10, Other: `{}`,
	}).Error)
	require.NoError(t, LOG_DB.Create(&Log{
		UserId: 1, Type: LogTypeConsume, Quota: 4, CreatedAt: notReadyDay + 10, Other: `{}`,
	}).Error)
	require.NoError(t, LOG_DB.Create(&Log{
		UserId: 1, Type: LogTypeConsume, Quota: 10, PromptTokens: 2, CompletionTokens: 3,
		CreatedAt: hotDay + 10, Other: `{}`,
	}).Error)
	require.NoError(t, MarkLogArchiveDayReady(t.Context(), readyDay))

	got, err := sumLogsByTimeRangeRouted(readyDay, hotDay+LogSecondsPerDay-1)
	require.NoError(t, err)
	agg := got[1]
	assert.Equal(t, int64(114), agg.Quota)
	assert.Equal(t, int64(3), agg.Requests)
	assert.Equal(t, int64(26), agg.Tokens, "冷表 5+7+9 + 热表 2+3")
}

// 汇总表已 completed 且读取开关开启时，VIP 日统计直接读 log_stats_daily，并保留已有日表行的 last_* 时间。
func TestRunVipDailyStatReadsCompletedStatsDaily(t *testing.T) {
	now := setupVipRouteTest(t)
	todayStart := LogTodayStartUnix(now)
	day := todayStart - 2*LogSecondsPerDay
	date := LogStatsDateLowerBound(day)

	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, dims_hash, user_id, log_count, request_count, quota, prompt_tokens, completion_tokens, claude_cache_tokens, recharge_amount) `+
			`VALUES (?, 'dim', 1, 3, 2, 50, 10, 5, 3, 12.5)`, date).Error)
	require.NoError(t, MarkLogStatsDailyDayCompleted(nil, day))
	require.NoError(t, DB.Create(&VipDailyConsumption{
		UserId: 1, StatDate: date, LastConsumedAt: 1234, LastRechargeAt: 5678,
	}).Error)

	inserted, err := RunVipDailyStat(date)
	require.NoError(t, err)
	assert.Equal(t, 1, inserted)

	var row VipDailyConsumption
	require.NoError(t, DB.Where("user_id = ? AND stat_date = ?", 1, date).First(&row).Error)
	assert.Equal(t, int64(50), row.Quota)
	assert.Equal(t, int64(2), row.RequestCount)
	assert.Equal(t, int64(18), row.Tokens)
	assert.InDelta(t, 12.5, row.RechargeAmount, 1e-9)
	assert.Equal(t, int64(1234), row.LastConsumedAt)
	assert.Equal(t, int64(5678), row.LastRechargeAt)
}

// 重算日期校验：ready 日或热表仍有数据的日期允许，未 ready 且两表都无数据的旧日期拒绝。
func TestValidateVipStatRecomputeDay(t *testing.T) {
	now := setupVipRouteTest(t)
	todayStart := LogTodayStartUnix(now)
	readyDay := todayStart - 40*LogSecondsPerDay
	hotDay := todayStart - 45*LogSecondsPerDay
	emptyDay := todayStart - 50*LogSecondsPerDay

	require.NoError(t, MarkLogArchiveDayReady(t.Context(), readyDay))
	require.NoError(t, LOG_DB.Create(&Log{
		UserId: 1, Type: LogTypeConsume, Quota: 1, CreatedAt: hotDay + 10, Other: `{}`,
	}).Error)

	assert.NoError(t, ValidateVipStatRecomputeDay(readyDay))
	assert.NoError(t, ValidateVipStatRecomputeDay(hotDay))
	assert.NoError(t, ValidateVipStatRecomputeDay(todayStart-LogSecondsPerDay), "热窗内日期直接允许")
	assert.Error(t, ValidateVipStatRecomputeDay(emptyDay))
}

// 冷表开关关闭时，即使状态表有 ready 记录也不能信任（实际会读热表），避免覆盖历史统计。
func TestValidateVipStatRecomputeDayRejectsReadyWhenArchiveReadOff(t *testing.T) {
	now := setupVipRouteTest(t)
	todayStart := LogTodayStartUnix(now)
	oldDay := todayStart - 40*LogSecondsPerDay
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&Log{
		UserId: 1, Type: LogTypeConsume, Quota: 1, CreatedAt: oldDay + 10, Other: `{}`,
	}).Error)
	require.NoError(t, MarkLogArchiveDayReady(t.Context(), oldDay))

	common.OptionMapRWMutex.Lock()
	common.OptionMap[OptionKeyLogArchiveReadEnabled] = "false"
	common.OptionMapRWMutex.Unlock()
	assert.Error(t, ValidateVipStatRecomputeDay(oldDay))
}

// 覆盖校验需发现中间缺失的自然日，不能只看最早日期。
func TestCheckLogArchiveVipCoverageDetectsGap(t *testing.T) {
	now := setupVipRouteTest(t)
	todayStart := LogTodayStartUnix(now)
	oldDay := todayStart - 40*LogSecondsPerDay
	date := LogStatsDateLowerBound(oldDay)
	require.NoError(t, LOG_DB.Create(&Log{
		UserId: 1, Type: LogTypeConsume, Quota: 1, CreatedAt: oldDay + 10, Other: `{}`,
	}).Error)
	require.NoError(t, DB.Create(&VipDailyConsumption{UserId: 1, StatDate: date}).Error)
	require.NoError(t, DB.Create(&VipHourlyConsumption{UserId: 1, StatDate: date}).Error)
	require.NoError(t, DB.Create(&DailySummary{StatDate: date, Quota: 1}).Error)

	cov := CheckLogArchiveVipCoverage()
	assert.False(t, cov.OK)
	assert.Greater(t, cov.MissingDailyDays, 0)
}

// 存量冷表数据在清理任务首次运行时应被标记 ready；存量汇总日应被标记 completed。
func TestSeedArchiveAndStatsDayStatesFromExisting(t *testing.T) {
	now := setupVipRouteTest(t)
	todayStart := LogTodayStartUnix(now)
	oldDay := todayStart - 40*LogSecondsPerDay
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&Log{
		UserId: 1, Type: LogTypeConsume, Quota: 1, CreatedAt: oldDay + 10, Other: `{}`,
	}).Error)
	require.NoError(t, DB.Where("stat_date = ?", LogStatsDateLowerBound(oldDay)).Delete(&DailySummary{}).Error)
	require.NoError(t, DB.Create(&DailySummary{
		StatDate: LogStatsDateLowerBound(oldDay), Quota: 1, RequestCount: 1,
	}).Error)
	require.NoError(t, SeedLogArchiveDaysReadyForExistingArchive(t.Context()))
	ready, hasState := LogArchiveDayReadyStatus(oldDay)
	assert.True(t, hasState)
	assert.True(t, ready)
	readyBlank, hasStateBlank := LogArchiveDayReadyStatus(oldDay + LogSecondsPerDay)
	assert.True(t, hasStateBlank)
	assert.False(t, readyBlank, "热表和冷表都为空的空白日不应自动标记 ready")

	statsDay := todayStart - 3*LogSecondsPerDay
	date := LogStatsDateLowerBound(statsDay)
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, dims_hash, user_id, log_count, quota) VALUES (?, 'dim', 1, 1, 10)`,
		date).Error)
	require.NoError(t, SeedLogStatsDailyDaysFromExisting(t.Context()))
	completed, hasState, err := LogStatsDailyCompletedDays(statsDay, statsDay+LogSecondsPerDay)
	require.NoError(t, err)
	assert.True(t, hasState)
	assert.Contains(t, completed, date)
}
