package model

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 归档日未 ready 前继续读热表，ready 后才路由到冷表；边界只连续覆盖 ready 日期。
func TestRouteLogTimeWindowUsesArchiveReadyDays(t *testing.T) {
	truncateTables(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
	require.NoError(t, EnsureLogArchiveStateTables(LOG_DB))

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	hotStart := LogHotStartUnix(now)
	dayA := todayStart - 40*LogSecondsPerDay
	dayB := dayA + LogSecondsPerDay
	require.NoError(t, MarkLogArchiveDayReady(t.Context(), dayA))

	// dayA 已 ready，dayB 及之后未 ready：跨 dayA/dayB 的窗口应拆分到冷/热两表。
	route := RouteLogTimeWindow(now, dayA, dayB+LogSecondsPerDay-1)
	require.NotNil(t, route.Cold)
	require.NotNil(t, route.Hot)
	assert.Equal(t, dayA, route.Cold.Start)
	assert.Equal(t, dayB, route.Cold.End)
	assert.Equal(t, dayB, route.Hot.Start, "未 ready 的日期仍读热表")
	assert.Less(t, route.Hot.Start, hotStart+1)
}

// 倒序清理/异常日跳过会产生非连续的 ready 日期：路由必须按自然日分别落冷表或热表。
func TestRouteLogTimeWindowPerDayReadyRanges(t *testing.T) {
	truncateTables(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
	require.NoError(t, EnsureLogArchiveStateTables(LOG_DB))

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	hotStart := LogHotStartUnix(now)
	day1 := hotStart - 3*LogSecondsPerDay
	day2 := hotStart - 2*LogSecondsPerDay
	day3 := hotStart - LogSecondsPerDay
	require.NoError(t, MarkLogArchiveDayReady(t.Context(), day1))
	require.NoError(t, MarkLogArchiveDayReady(t.Context(), day3))

	route := RouteLogTimeWindow(now, day1, todayStart-1)
	require.Len(t, route.ColdRanges, 2)
	assert.Equal(t, LogTimeRange{Start: day1, End: day2}, route.ColdRanges[0])
	assert.Equal(t, LogTimeRange{Start: day3, End: hotStart}, route.ColdRanges[1])
	require.Len(t, route.HotRanges, 2)
	assert.Equal(t, LogTimeRange{Start: day2, End: day3}, route.HotRanges[0])
	assert.Equal(t, LogTimeRange{Start: hotStart, End: todayStart}, route.HotRanges[1])
	assert.Nil(t, route.Hot, "多段路由不设置单段兼容指针")
	assert.Nil(t, route.Cold)
}

// 查询起点不是自然日零点时，起始当天已 ready 仍应按冷表路由，不能因为 day_start < startTimestamp 被丢弃。
func TestRouteLogTimeWindowStartMidDayReadyDay(t *testing.T) {
	truncateTables(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
	require.NoError(t, EnsureLogArchiveStateTables(LOG_DB))

	now := common.GetTimestamp()
	hotStart := LogHotStartUnix(now)
	dayA := hotStart - 3*LogSecondsPerDay
	require.NoError(t, MarkLogArchiveDayReady(t.Context(), dayA))

	queryStart := dayA + 3600
	route := RouteLogTimeWindow(now, queryStart, hotStart-1)
	require.Len(t, route.ColdRanges, 1)
	assert.Equal(t, LogTimeRange{Start: queryStart, End: dayA + LogSecondsPerDay}, route.ColdRanges[0])
}

// 状态表存在但目标日期未 ready 时，不能因为时间早于 hotStart 就只读冷表。
func TestLogHistoryReadTableForDayRequiresReady(t *testing.T) {
	truncateTables(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
	require.NoError(t, EnsureLogArchiveStateTables(LOG_DB))

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	oldDay := todayStart - 60*LogSecondsPerDay
	require.NoError(t, MarkLogArchiveDayReady(t.Context(), todayStart-61*LogSecondsPerDay))

	// 有状态记录存在，但 oldDay 未 ready → 读热表。
	assert.Equal(t, "logs", LogHistoryReadTableForDay(oldDay, now))
	require.NoError(t, MarkLogArchiveDayReady(t.Context(), oldDay))
	assert.Equal(t, LogArchiveTableName, LogHistoryReadTableForDay(oldDay, now))
}

// 汇总日状态：未标记 completed 的日期不读 log_stats_daily；标记后才算完整。
func TestResolveLogAggregateRouteUsesCompletedStatsDays(t *testing.T) {
	truncateTables(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
	require.NoError(t, EnsureLogArchiveStateTables(LOG_DB))

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	yesterday := todayStart - LogSecondsPerDay
	date := LogStatsDateLowerBound(yesterday)
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, dims_hash, user_id, log_count, quota) VALUES (?, 'dim', 1, 1, 10)`,
		date).Error)

	// 状态表已有完成记录（切换到严格判断），但昨天未标记 completed → 应回退明细。
	require.NoError(t, MarkLogStatsDailyDayCompleted(nil, todayStart-2*LogSecondsPerDay))
	route := resolveLogAggregateRoute(now, yesterday, todayStart-1)
	assert.Empty(t, route.Stats)
	require.NotEmpty(t, route.Hot)

	require.NoError(t, MarkLogStatsDailyDayCompleted(nil, yesterday))
	route = resolveLogAggregateRoute(now, yesterday, todayStart-1)
	require.Len(t, route.Stats, 1)
}

// 缓存回填支持按时间窗 + 断点续跑，且不会重复写入已完成行。
func TestBackfillClaudeCacheTokensOptionsWindowAndResume(t *testing.T) {
	truncateTables(t)
	const dayStart = 1786086000
	require.NoError(t, DB.Create(&Log{UserId: 1, CreatedAt: dayStart, Type: LogTypeConsume,
		Other: claudeOtherModern, ClaudeCacheTokens: 0}).Error)
	require.NoError(t, DB.Create(&Log{UserId: 2, CreatedAt: dayStart + 86400*2, Type: LogTypeConsume,
		Other: claudeOtherModern, ClaudeCacheTokens: 0}).Error)

	// 只回填第一天：第二天不能动。
	state := &ClaudeCacheTokenBackfillState{}
	written, err := BackfillClaudeCacheTokensWithOptions(ClaudeCacheTokenBackfillOptions{
		BatchSize: 10,
		StartTime: dayStart,
		EndTime:   dayStart + 86400,
		State:     state,
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(1), written)

	var first, second Log
	require.NoError(t, DB.Where("user_id = ?", 1).First(&first).Error)
	require.NoError(t, DB.Where("user_id = ?", 2).First(&second).Error)
	assert.Equal(t, ClaudeCacheTokensFromOther(claudeOtherModern), first.ClaudeCacheTokens)
	assert.Equal(t, int64(0), second.ClaudeCacheTokens)

	// 再跑全历史：只补第二天，已完成的第一天不重复写。
	written, err = BackfillClaudeCacheTokensWithOptions(ClaudeCacheTokenBackfillOptions{BatchSize: 10}, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(1), written)
	require.NoError(t, DB.Where("user_id = ?", 2).First(&second).Error)
	assert.Equal(t, ClaudeCacheTokensFromOther(claudeOtherModern), second.ClaudeCacheTokens)
}
