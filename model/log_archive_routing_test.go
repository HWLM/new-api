package model

import (
	"context"
	"sort"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// ---------------------------------------------------------------------------
// 冷热路由 helper 单测（卡 A1）
// ---------------------------------------------------------------------------

// setLogArchiveRoutingForTest 临时设置日志库类型与冷表路由开关，测试结束恢复。
func setLogArchiveRoutingForTest(t *testing.T, logDBType common.DatabaseType, archiveEnabled bool) {
	t.Helper()
	prevMain, prevLog := common.MainDatabaseType(), common.LogDatabaseType()
	common.SetDatabaseTypes(prevMain, logDBType)
	common.OptionMapRWMutex.Lock()
	if common.OptionMap == nil {
		common.OptionMap = map[string]string{}
	}
	prevValue, had := common.OptionMap[OptionKeyLogArchiveReadEnabled]
	if archiveEnabled {
		common.OptionMap[OptionKeyLogArchiveReadEnabled] = "true"
	} else {
		common.OptionMap[OptionKeyLogArchiveReadEnabled] = "false"
	}
	prevStatsValue, hadStats := common.OptionMap[OptionKeyLogStatsDailyEnabled]
	common.OptionMap[OptionKeyLogStatsDailyEnabled] = "true"
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.SetDatabaseTypes(prevMain, prevLog)
		common.OptionMapRWMutex.Lock()
		if had {
			common.OptionMap[OptionKeyLogArchiveReadEnabled] = prevValue
		} else {
			delete(common.OptionMap, OptionKeyLogArchiveReadEnabled)
		}
		if hadStats {
			common.OptionMap[OptionKeyLogStatsDailyEnabled] = prevStatsValue
		} else {
			delete(common.OptionMap, OptionKeyLogStatsDailyEnabled)
		}
		common.OptionMapRWMutex.Unlock()
	})
}

func logRouteShanghaiTime(year int, month time.Month, day, hour int) int64 {
	return time.Date(year, month, day, hour, 0, 0, 0, LogShanghaiLocation()).Unix()
}

func TestLogRouteTimeBoundaries(t *testing.T) {
	// 2026-12-24 12:00 Asia/Shanghai
	now := logRouteShanghaiTime(2026, time.December, 24, 12)
	todayStart := logRouteShanghaiTime(2026, time.December, 24, 0)
	assert.Equal(t, todayStart, LogTodayStartUnix(now))
	assert.Equal(t, todayStart+LogSecondsPerDay, LogDayEndUnix(now))
	// 热窗 = 最近 30 个自然日（含今天）：hotStart = 今天 00:00 - 29 天
	hotStart := LogHotStartUnix(now)
	assert.Equal(t, todayStart-29*LogSecondsPerDay, hotStart)
	assert.Equal(t, logRouteShanghaiTime(2026, time.November, 25, 0), hotStart)
	// 汇总覆盖 = 最近 30 个已结束自然日 [todayStart-30 天, todayStart)
	statsStart, statsEnd := LogStatsCoverRange(now)
	assert.Equal(t, todayStart-30*LogSecondsPerDay, statsStart)
	assert.Equal(t, todayStart, statsEnd)
	// 汇总覆盖比热窗多出一天（刚被清理出热表的那一天）
	assert.Equal(t, hotStart-LogSecondsPerDay, statsStart)

	// 上海自然日与 UTC 自然日不同
	assert.Equal(t, "2026-12-24", LogStatsDateLowerBound(todayStart))
	assert.Equal(t, "2026-11-25", LogStatsDateLowerBound(hotStart))
}

func TestRouteLogTimeWindow(t *testing.T) {
	now := logRouteShanghaiTime(2026, time.December, 24, 12)
	todayStart := LogTodayStartUnix(now)
	hotStart := LogHotStartUnix(now)

	t.Run("热窗内只查热表", func(t *testing.T) {
		setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
		route := RouteLogTimeWindow(now, hotStart, todayStart)
		assert.Equal(t, LogRouteTargetHot, route.Target)
		require.NotNil(t, route.Hot)
		assert.Nil(t, route.Cold)
		assert.Equal(t, hotStart, route.Hot.Start)
		assert.Equal(t, todayStart+1, route.Hot.End)
	})

	t.Run("冷窗只查冷表", func(t *testing.T) {
		setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
		start := hotStart - 10*LogSecondsPerDay
		end := hotStart - 2*LogSecondsPerDay
		route := RouteLogTimeWindow(now, start, end)
		assert.Equal(t, LogRouteTargetCold, route.Target)
		assert.Nil(t, route.Hot)
		require.NotNil(t, route.Cold)
		assert.Equal(t, start, route.Cold.Start)
		assert.Equal(t, end+1, route.Cold.End)
	})

	t.Run("跨边界拆分冷热表", func(t *testing.T) {
		setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
		start := hotStart - 3*LogSecondsPerDay
		route := RouteLogTimeWindow(now, start, now)
		assert.Equal(t, LogRouteTargetMixed, route.Target)
		require.NotNil(t, route.Cold)
		require.NotNil(t, route.Hot)
		assert.Equal(t, start, route.Cold.Start)
		assert.Equal(t, hotStart, route.Cold.End)
		assert.Equal(t, hotStart, route.Hot.Start)
		assert.Equal(t, now+1, route.Hot.End)
	})

	t.Run("30 天边界", func(t *testing.T) {
		setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
		// end = hotStart-1（闭区间 <= hotStart-1）：整段都早于 hotStart → 冷表
		route := RouteLogTimeWindow(now, 0, hotStart-1)
		assert.Equal(t, LogRouteTargetCold, route.Target)
		require.NotNil(t, route.Cold)
		assert.Equal(t, hotStart, route.Cold.End)

		// end = hotStart：created_at == hotStart 属于热窗 → 跨边界
		route = RouteLogTimeWindow(now, 0, hotStart)
		assert.Equal(t, LogRouteTargetMixed, route.Target)
		assert.Equal(t, hotStart, route.Cold.End)
		require.NotNil(t, route.Hot)
		assert.Equal(t, hotStart, route.Hot.Start)
		assert.Equal(t, hotStart+1, route.Hot.End)

		// start = hotStart：只查热表
		route = RouteLogTimeWindow(now, hotStart, 0)
		assert.Equal(t, LogRouteTargetHot, route.Target)
		require.NotNil(t, route.Hot)
		assert.Equal(t, hotStart, route.Hot.Start)
	})

	t.Run("开关关闭回退 logs", func(t *testing.T) {
		setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, false)
		start := hotStart - 10*LogSecondsPerDay
		route := RouteLogTimeWindow(now, start, now)
		assert.Equal(t, LogRouteTargetHot, route.Target)
		assert.Nil(t, route.Cold)
		require.NotNil(t, route.Hot)
		assert.Equal(t, start, route.Hot.Start)
		assert.Equal(t, now+1, route.Hot.End)

		// end=0 保持旧语义：不设上界
		route = RouteLogTimeWindow(now, start, 0)
		require.NotNil(t, route.Hot)
		assert.Equal(t, int64(0), route.Hot.End)
	})

	t.Run("非 PG 即使开关开启也回退 logs", func(t *testing.T) {
		setLogArchiveRoutingForTest(t, common.DatabaseTypeSQLite, true)
		start := hotStart - 10*LogSecondsPerDay
		route := RouteLogTimeWindow(now, start, now)
		assert.Equal(t, LogRouteTargetHot, route.Target)
		assert.Nil(t, route.Cold)
		require.NotNil(t, route.Hot)
		assert.Equal(t, start, route.Hot.Start)
	})
}

// ClickHouse 仍走旧 OFFSET 分页，其他日志库支持游标分页；接口据此下发能力标识。
func TestLogCursorPagingSupportedByLogDatabase(t *testing.T) {
	prev := common.LogDatabaseType()
	t.Cleanup(func() { common.SetLogDatabaseType(prev) })

	common.SetLogDatabaseType(common.DatabaseTypeSQLite)
	assert.True(t, LogCursorPagingSupported())
	common.SetLogDatabaseType(common.DatabaseTypePostgreSQL)
	assert.True(t, LogCursorPagingSupported())
	common.SetLogDatabaseType(common.DatabaseTypeClickHouse)
	assert.False(t, LogCursorPagingSupported())
}

func collectAggregateSegments(route LogAggregateRoute) []LogTimeRange {
	segments := make([]LogTimeRange, 0, len(route.Stats)+len(route.Hot)+len(route.Cold))
	segments = append(segments, route.Stats...)
	segments = append(segments, route.Hot...)
	segments = append(segments, route.Cold...)
	sort.Slice(segments, func(i, j int) bool { return segments[i].Start < segments[j].Start })
	return segments
}

func assertSegmentsCoverWindow(t *testing.T, segments []LogTimeRange, wantStart, wantEnd int64) {
	t.Helper()
	require.NotEmpty(t, segments)
	assert.Equal(t, wantStart, segments[0].Start)
	assert.Equal(t, wantEnd, segments[len(segments)-1].End)
	for i := 1; i < len(segments); i++ {
		assert.Equal(t, segments[i-1].End, segments[i].Start, "segments must not gap or overlap: %+v", segments)
	}
}

func TestRouteLogAggregateWindow(t *testing.T) {
	now := logRouteShanghaiTime(2026, time.December, 24, 12)
	todayStart := LogTodayStartUnix(now)
	hotStart := LogHotStartUnix(now)
	statsStart, _ := LogStatsCoverRange(now)

	t.Run("默认全量窗：汇总+今天热表+历史冷表", func(t *testing.T) {
		setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
		route := RouteLogAggregateWindow(now, 0, 0)
		require.Len(t, route.Stats, 1)
		assert.Equal(t, LogTimeRange{Start: statsStart, End: todayStart}, route.Stats[0])
		require.Len(t, route.Hot, 1)
		assert.Equal(t, LogTimeRange{Start: todayStart, End: now + 1}, route.Hot[0])
		require.Len(t, route.Cold, 1)
		assert.Equal(t, LogTimeRange{Start: 0, End: statsStart}, route.Cold[0])
		assertSegmentsCoverWindow(t, collectAggregateSegments(route), 0, now+1)
	})

	t.Run("超过 30 天的历史回退冷表", func(t *testing.T) {
		setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
		start := todayStart - 45*LogSecondsPerDay
		end := todayStart - 31*LogSecondsPerDay - 1
		route := RouteLogAggregateWindow(now, start, end)
		assert.Empty(t, route.Stats)
		assert.Empty(t, route.Hot)
		require.Len(t, route.Cold, 1)
		assert.Equal(t, LogTimeRange{Start: start, End: end + 1}, route.Cold[0])
	})

	t.Run("开关关闭：历史回退 logs 而非冷表", func(t *testing.T) {
		setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, false)
		start := todayStart - 45*LogSecondsPerDay
		route := RouteLogAggregateWindow(now, start, now)
		assert.Empty(t, route.Cold)
		segments := collectAggregateSegments(route)
		assertSegmentsCoverWindow(t, segments, start, now+1)
		hotRanges := make(map[LogTimeRange]bool)
		for _, r := range route.Hot {
			hotRanges[r] = true
		}
		assert.True(t, hotRanges[LogTimeRange{Start: start, End: statsStart}])
		assert.True(t, hotRanges[LogTimeRange{Start: todayStart, End: now + 1}])
	})

	t.Run("窗口起止落在自然日中间时不足整日部分回退明细表", func(t *testing.T) {
		setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
		start := todayStart - 2*LogSecondsPerDay - 3600 // 3 天前 23:00
		end := todayStart - 3600                        // 昨天 23:00（闭区间）
		route := RouteLogAggregateWindow(now, start, end)
		// 窗口内只有「2 天前」是完整自然日 → 走汇总表；首尾零头回退明细表（都在热窗内 → 热表）
		require.Len(t, route.Stats, 1)
		assert.Equal(t, LogTimeRange{
			Start: todayStart - 2*LogSecondsPerDay,
			End:   todayStart - LogSecondsPerDay,
		}, route.Stats[0])
		assert.Empty(t, route.Cold)
		assertSegmentsCoverWindow(t, collectAggregateSegments(route), start, end+1)
		for _, r := range route.Hot {
			assert.GreaterOrEqual(t, r.Start, hotStart)
		}
	})

	t.Run("超过 30 天的零头历史回退冷表", func(t *testing.T) {
		setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
		start := statsStart - LogSecondsPerDay + 3600 // 汇总覆盖前一天的中午
		end := statsStart + LogSecondsPerDay - 1      // 汇总覆盖第二天整天
		route := RouteLogAggregateWindow(now, start, end)
		segments := collectAggregateSegments(route)
		assertSegmentsCoverWindow(t, segments, start, end+1)
		require.NotEmpty(t, route.Cold)
		for _, r := range route.Cold {
			assert.LessOrEqual(t, r.End, hotStart)
		}
		// 汇总段只覆盖整日对齐的部分
		require.Len(t, route.Stats, 1)
		assert.Equal(t, LogTimeRange{Start: statsStart, End: statsStart + LogSecondsPerDay}, route.Stats[0])
	})

	t.Run("从昨天跨到今天：昨天整日走汇总，今天实时查热表", func(t *testing.T) {
		setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
		start := todayStart - LogSecondsPerDay
		route := RouteLogAggregateWindow(now, start, now)
		require.Len(t, route.Stats, 1)
		assert.Equal(t, LogTimeRange{Start: start, End: todayStart}, route.Stats[0])
		require.Len(t, route.Hot, 1)
		assert.Equal(t, LogTimeRange{Start: todayStart, End: now + 1}, route.Hot[0])
		assert.Empty(t, route.Cold)
	})

	t.Run("非 PG 整窗回退 logs", func(t *testing.T) {
		setLogArchiveRoutingForTest(t, common.DatabaseTypeSQLite, true)
		route := RouteLogAggregateWindow(now, 100, 200)
		assert.Empty(t, route.Stats)
		assert.Empty(t, route.Cold)
		require.Len(t, route.Hot, 1)
		assert.Equal(t, LogTimeRange{Start: 100, End: 201}, route.Hot[0])
	})
}

func TestLogHistoryReadTable(t *testing.T) {
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
	assert.Equal(t, LogArchiveTableName, LogHistoryReadTable())
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, false)
	assert.Equal(t, "logs", LogHistoryReadTable())
	setLogArchiveRoutingForTest(t, common.DatabaseTypeMySQL, true)
	assert.Equal(t, "logs", LogHistoryReadTable())
}

func TestNormalizeLogPageParams(t *testing.T) {
	assert.Equal(t, DefaultLogPageSize, NormalizeLogPageSize(0))
	assert.Equal(t, DefaultLogPageSize, NormalizeLogPageSize(-5))
	assert.Equal(t, 50, NormalizeLogPageSize(50))
	assert.Equal(t, MaxLogPageSize, NormalizeLogPageSize(1000))
	assert.Equal(t, LogCursorDirectionNext, NormalizeLogCursorDirection(""))
	assert.Equal(t, LogCursorDirectionNext, NormalizeLogCursorDirection("next"))
	assert.Equal(t, LogCursorDirectionNext, NormalizeLogCursorDirection("bogus"))
	assert.Equal(t, LogCursorDirectionPrev, NormalizeLogCursorDirection("prev"))
	assert.Equal(t, LogCursorDirectionPrev, NormalizeLogCursorDirection("PREV"))
}

// 汇总表存的是带符号 quota（type=2 为正、type=6 为负）：读取侧直接 SUM(quota)，
// 不得再对 type=6 取负，否则 refund 会被二次取负。
func TestSumUsedQuotaReadsSignedStatsQuota(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	yesterday := LogStatsDateLowerBound(todayStart - LogSecondsPerDay)

	// 昨天（走汇总表）：consume 50、refund 30 → 净额 20
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, user_id, username, channel_id, model_name, token_name, "group", type, account_id, log_count, quota)
		 VALUES (?, 101, 'u101', 0, '', '', '', 2, 0, 1, 50)`, yesterday).Error)
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, user_id, username, channel_id, model_name, token_name, "group", type, account_id, log_count, quota)
		 VALUES (?, 101, 'u101', 0, '', '', '', 6, 0, 1, -30)`, yesterday).Error)
	// 今天（实时查热表 logs）：consume 20、refund 5 → 净额 15
	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 1, UserId: 101, Type: LogTypeConsume, Quota: 20, CreatedAt: now - 5, Other: `{}`},
		{Id: 2, UserId: 101, Type: LogTypeRefund, Quota: 5, CreatedAt: now - 4, Other: `{}`},
	}).Error)

	stat, err := SumUsedQuota([]int{101}, LogTypeUnknown, 0, 0, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 20+15, stat.Quota, "汇总表 signed quota 不能再对 refund 取负：50-30+20-5=35")

	// 只有汇总表有数据、没有热表数据时也能得到正确的净额
	emptyToday, err := SumUsedQuota([]int{101}, LogTypeUnknown, todayStart-LogSecondsPerDay, todayStart-1, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 20, emptyToday.Quota)
}

// 冷表段与热表共用 other JSON 的 cache token 口径；非法 JSON 行按 0 处理，不影响 sub_quota。
func TestSumUsedQuotaSubStatsOnColdTableToleratesInvalidOtherJSON(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	subTags := operation_setting.GetSubChannelTags()
	require.NotEmpty(t, subTags)
	subTag := subTags[0]
	require.NoError(t, DB.Create(&[]Channel{
		{Id: 701, Type: 1, Key: "sub-openai", Name: "sub-openai", Tag: &subTag},
		{Id: 702, Type: 2, Key: "sub-other", Name: "sub-other", Tag: &subTag},
	}).Error)

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	// 早于汇总覆盖（>30 天）的冷表行：other 是非法 JSON，必须按 0 cache 处理，不能报错。
	//   OpenAI 系渠道 701：10+5 = 15；其他渠道 702：7+3 = 10
	// claude_cache_tokens 是独立指标，不计入 sub_tokens。
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&[]Log{
		{Id: 1, UserId: 101, Type: LogTypeConsume, ChannelId: 701, Quota: 100, PromptTokens: 10, CompletionTokens: 5,
			ClaudeCacheTokens: 6, CreatedAt: todayStart - 49*LogSecondsPerDay, Other: `not-json`},
		{Id: 2, UserId: 101, Type: LogTypeConsume, ChannelId: 702, Quota: 50, PromptTokens: 7, CompletionTokens: 3,
			ClaudeCacheTokens: 4, CreatedAt: todayStart - 48*LogSecondsPerDay, Other: `not-json`},
	}).Error)

	// 只查 >30 天的历史窗口（整段走冷表，不含今天实时段，避免在 SQLite 测试库上拼 PG 方言的 other JSON 解析）
	stat, err := SumUsedQuota(nil, LogTypeUnknown, todayStart-60*LogSecondsPerDay, todayStart-31*LogSecondsPerDay, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 150, stat.SubQuota)
	assert.Equal(t, int64(15+10), stat.SubTokens, "非法 JSON 按 0 cache 计，claude_cache_tokens 仍不计入 sub_tokens")
}

// ---------------------------------------------------------------------------
// 游标分页单测（卡 A1）
// ---------------------------------------------------------------------------

func resetModelJSONCacheForTest(t *testing.T) {
	t.Helper()
	clear := func() {
		jsonMemCache.Range(func(key, _ any) bool {
			jsonMemCache.Delete(key)
			return true
		})
	}
	clear()
	t.Cleanup(clear)
}

// createColdLayerTablesForSQLiteTest 在 SQLite 测试库里造出冷表 / 汇总表的最小结构，
// 用于在单测里验证 PG 冷热路由的跨表合并逻辑（生产 DDL 由 docs/migrations 交付给运维）。
func createColdLayerTablesForSQLiteTest(t *testing.T) {
	t.Helper()
	require.NoError(t, LOG_DB.Exec(`CREATE TABLE IF NOT EXISTS logs_archive AS SELECT * FROM logs WHERE 1 = 0`).Error)
	require.NoError(t, LOG_DB.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS uq_logs_archive_id ON logs_archive(id)`).Error)
	require.NoError(t, LOG_DB.Exec(`CREATE TABLE IF NOT EXISTS log_stats_daily (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		stat_date TEXT NOT NULL,
		dims_hash TEXT NOT NULL DEFAULT '',
		user_id INTEGER NOT NULL DEFAULT 0,
		username TEXT NOT NULL DEFAULT '',
		channel_id INTEGER NOT NULL DEFAULT 0,
		model_name TEXT NOT NULL DEFAULT '',
		token_name TEXT NOT NULL DEFAULT '',
		"group" TEXT NOT NULL DEFAULT '',
		type INTEGER NOT NULL DEFAULT 0,
		account_id INTEGER NOT NULL DEFAULT 0,
		log_count INTEGER NOT NULL DEFAULT 0,
		request_count INTEGER NOT NULL DEFAULT 0,
		quota INTEGER NOT NULL DEFAULT 0,
		prompt_tokens INTEGER NOT NULL DEFAULT 0,
		completion_tokens INTEGER NOT NULL DEFAULT 0,
		claude_cache_tokens INTEGER NOT NULL DEFAULT 0,
		cache_tokens INTEGER NOT NULL DEFAULT 0,
		cache_creation_tokens INTEGER NOT NULL DEFAULT 0,
		recharge_amount REAL NOT NULL DEFAULT 0,
		credit_amount REAL NOT NULL DEFAULT 0,
		gift_amount REAL NOT NULL DEFAULT 0,
		repayment_amount REAL NOT NULL DEFAULT 0
	)`).Error)
	t.Cleanup(func() {
		LOG_DB.Exec("DROP TABLE IF EXISTS logs_archive")
		LOG_DB.Exec("DROP TABLE IF EXISTS log_stats_daily")
	})
}

func TestGetUserLogsByCursorSingleTablePaging(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)

	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 10, UserId: 101, Type: LogTypeConsume, CreatedAt: 100, Content: "backfilled-old", Other: `{}`},
		{Id: 20, UserId: 101, Type: LogTypeConsume, CreatedAt: 200, Content: "same-second-low", Other: `{}`},
		{Id: 30, UserId: 101, Type: LogTypeConsume, CreatedAt: 200, Content: "same-second-high", Other: `{}`},
		{Id: 40, UserId: 101, Type: LogTypeConsume, CreatedAt: 300, Content: "newest", Other: `{}`},
		{Id: 90, UserId: 101, Type: LogTypeConsume, CreatedAt: 50, Content: "oldest", Other: `{}`},
		{Id: 91, UserId: 202, Type: LogTypeConsume, CreatedAt: 400, Content: "other-user", Other: `{}`},
	}).Error)

	want := []string{"newest", "same-second-high", "same-second-low", "backfilled-old", "oldest"}

	var collected []string
	var cursor *LogCursor
	for page := 0; page < 10; page++ {
		result, err := GetUserLogsByCursor([]int{101}, LogTypeConsume, 0, 0, "", "", "", "", "", "", true, cursor, LogCursorDirectionNext, 2)
		require.NoError(t, err)
		assert.Equal(t, int64(5), result.Total, "total 每页一致")
		for _, item := range result.Items {
			collected = append(collected, item.Content)
		}
		if !result.HasMore {
			break
		}
		require.NotNil(t, result.NextCursor)
		cursor = result.NextCursor
	}
	assert.Equal(t, want, collected, "跨页不重不漏且按 created_at DESC, id DESC")

	// 正向翻到第 2 页后，用 PrevCursor 反向翻回应回到第 1 页（同一秒的 id 序也保持）
	firstPage, err := GetUserLogsByCursor([]int{101}, LogTypeConsume, 0, 0, "", "", "", "", "", "", true, nil, LogCursorDirectionNext, 2)
	require.NoError(t, err)
	require.Len(t, firstPage.Items, 2)
	secondPage, err := GetUserLogsByCursor([]int{101}, LogTypeConsume, 0, 0, "", "", "", "", "", "", true, firstPage.NextCursor, LogCursorDirectionNext, 2)
	require.NoError(t, err)
	require.Len(t, secondPage.Items, 2)
	assert.True(t, secondPage.HasMore)
	require.NotNil(t, secondPage.PrevCursor)

	prevPage, err := GetUserLogsByCursor([]int{101}, LogTypeConsume, 0, 0, "", "", "", "", "", "", true, secondPage.PrevCursor, LogCursorDirectionPrev, 2)
	require.NoError(t, err)
	require.Len(t, prevPage.Items, 2)
	assert.Equal(t, []string{"newest", "same-second-high"}, []string{prevPage.Items[0].Content, prevPage.Items[1].Content})
	assert.False(t, prevPage.HasMore, "第 1 页之前没有更新的数据")

	// 筛选条件在翻页时保持（model_name 过滤后无数据）
	filtered, err := GetUserLogsByCursor([]int{101}, LogTypeConsume, 0, 0, "only-this-model", "", "", "", "", "", true, nil, LogCursorDirectionNext, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(0), filtered.Total)
	assert.Empty(t, filtered.Items)
}

func TestGetAllLogsByCursorOrdersAndCursor(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)

	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 1, UserId: 1, Type: LogTypeConsume, CreatedAt: 100, Content: "a", Other: `{}`},
		{Id: 2, UserId: 1, Type: LogTypeConsume, CreatedAt: 200, Content: "b", Other: `{}`},
		{Id: 3, UserId: 1, Type: LogTypeConsume, CreatedAt: 200, Content: "c", Other: `{}`},
	}).Error)

	page, err := GetAllLogsByCursor(LogTypeConsume, 0, 0, "", "", "", 0, "", "", "", nil, "", 2)
	require.NoError(t, err)
	require.Len(t, page.Items, 2)
	assert.Equal(t, int64(3), page.Total)
	assert.True(t, page.HasMore)
	assert.Equal(t, []int{3, 2}, []int{page.Items[0].Id, page.Items[1].Id})
	require.NotNil(t, page.NextCursor)
	assert.Equal(t, &LogCursor{CreatedAt: 200, ID: 2}, page.NextCursor)

	next, err := GetAllLogsByCursor(LogTypeConsume, 0, 0, "", "", "", 0, "", "", "", page.NextCursor, LogCursorDirectionNext, 2)
	require.NoError(t, err)
	require.Len(t, next.Items, 1)
	assert.Equal(t, 1, next.Items[0].Id)
	assert.False(t, next.HasMore)
}

// 跨热窗边界：热表 rows 与冷表 rows 按 created_at DESC, id DESC 合并翻页，不重不漏。
func TestGetUserLogsByCursorMergesHotAndColdAcrossBoundary(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	now := common.GetTimestamp()
	hotStart := LogHotStartUnix(now)
	todayStart := LogTodayStartUnix(now)

	// 冷表段：早于 hotStart 的旧数据（早于汇总覆盖范围，走冷表 COUNT）
	coldRows := []*Log{
		{Id: 1, UserId: 101, Type: LogTypeConsume, CreatedAt: hotStart - 20*LogSecondsPerDay, Content: "cold-old", Other: `{}`},
		{Id: 2, UserId: 101, Type: LogTypeConsume, CreatedAt: hotStart - 10*LogSecondsPerDay, Content: "cold-new", Other: `{}`},
	}
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&coldRows).Error)

	// 冷表段跨度必须在 31 天明细上限内：窗口起点取 hotStart-25 天
	windowStart := hotStart - 25*LogSecondsPerDay

	// 热表：热窗内数据（今天）+ 刚刚跨过边界的 1 秒
	hotRows := []*Log{
		{Id: 10, UserId: 101, Type: LogTypeConsume, CreatedAt: hotStart, Content: "hot-boundary", Other: `{}`},
		{Id: 11, UserId: 101, Type: LogTypeConsume, CreatedAt: todayStart + 1, Content: "hot-today", Other: `{}`},
	}
	require.NoError(t, LOG_DB.Create(&hotRows).Error)

	// 已结束日的汇总行：total 的 30 天内已结束日读汇总表
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, user_id, username, channel_id, model_name, token_name, "group", type, account_id, log_count)
		 VALUES (?, 101, 'u101', 0, '', '', '', 2, 0, 5)`,
		LogStatsDateLowerBound(todayStart-LogSecondsPerDay),
	).Error)
	// hot-boundary 落在 hotStart 当天，属于汇总覆盖范围（30 天内已结束日）
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, user_id, username, channel_id, model_name, token_name, "group", type, account_id, log_count)
		 VALUES (?, 101, 'u101', 0, '', '', '', 2, 0, 1)`,
		LogStatsDateLowerBound(hotStart),
	).Error)

	var collected []string
	var cursor *LogCursor
	for i := 0; i < 10; i++ {
		page, err := GetUserLogsByCursor([]int{101}, LogTypeConsume, windowStart, 0, "", "", "", "", "", "", true, cursor, LogCursorDirectionNext, 2)
		require.NoError(t, err)
		for _, item := range page.Items {
			collected = append(collected, item.Content)
		}
		if !page.HasMore {
			break
		}
		cursor = page.NextCursor
	}
	assert.Equal(t, []string{"hot-today", "hot-boundary", "cold-new", "cold-old"}, collected)

	// total = 汇总表 6 条（昨天 5 + 边界日 1）+ 今天热表 1 条 + 超 30 天冷表 2 条
	page, err := GetUserLogsByCursor([]int{101}, LogTypeConsume, windowStart, 0, "", "", "", "", "", "", true, nil, LogCursorDirectionNext, 10)
	require.NoError(t, err)
	assert.Equal(t, int64(9), page.Total)

	// 反向翻页：从最新一条往前没有更新的数据
	require.NotNil(t, page.PrevCursor)
	prev, err := GetUserLogsByCursor([]int{101}, LogTypeConsume, windowStart, 0, "", "", "", "", "", "", true, page.PrevCursor, LogCursorDirectionPrev, 3)
	require.NoError(t, err)
	assert.Empty(t, prev.Items)
	assert.False(t, prev.HasMore)
}

// 冷表历史明细单次最多 31 天：后端兜底校验，超出返回明确错误（不只靠前端拦截）。
func TestLogListRejectsHistoryRangeOver31Days(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	now := common.GetTimestamp()
	hotStart := LogHotStartUnix(now)

	// 冷表路由启用且状态表尚无 ready 记录时，回退逻辑会检查冷表该范围是否有数据；
	// 这里补几条冷表数据覆盖查询区间，验证 31 天限制。
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&[]Log{
		{Id: 9101, UserId: 1, Type: LogTypeConsume, Quota: 1, CreatedAt: hotStart - 5*LogSecondsPerDay, Other: `{}`},
		{Id: 9102, UserId: 1, Type: LogTypeConsume, Quota: 1, CreatedAt: hotStart - 1, Other: `{}`},
	}).Error)

	// 冷表段 35 天 → 超限
	start := hotStart - 40*LogSecondsPerDay
	end := hotStart - 5*LogSecondsPerDay
	_, err := GetAllLogsByCursor(LogTypeConsume, start, end, "", "", "", 0, "", "", "", nil, "", 20)
	assert.ErrorIs(t, err, ErrLogHistoryDetailRangeTooWide)
	_, _, err = GetAllLogs(LogTypeConsume, start, end, "", "", "", 0, 20, 0, "", "", "")
	assert.ErrorIs(t, err, ErrLogHistoryDetailRangeTooWide)
	_, _, err = GetUserLogs(nil, LogTypeConsume, start, end, "", "", "", 0, 20, "", "", "", false)
	assert.ErrorIs(t, err, ErrLogHistoryDetailRangeTooWide)
	_, err = GetUserLogsByCursor(nil, LogTypeConsume, start, end, "", "", "", "", "", "", false, nil, "", 20)
	assert.ErrorIs(t, err, ErrLogHistoryDetailRangeTooWide)

	// 冷表段恰好 31 天 → 允许
	okStart := hotStart - 31*LogSecondsPerDay
	page, err := GetAllLogsByCursor(LogTypeConsume, okStart, hotStart-1, "", "", "", 0, "", "", "", nil, "", 20)
	require.NoError(t, err)
	assert.NotNil(t, page)
	_, _, err = GetUserLogs(nil, LogTypeConsume, okStart, hotStart-1, "", "", "", 0, 20, "", "", "", false)
	require.NoError(t, err)

	// 31 天 + 1 秒 → 超限
	_, err = GetAllLogsByCursor(LogTypeConsume, okStart-1, hotStart-1, "", "", "", 0, "", "", "", nil, "", 20)
	assert.ErrorIs(t, err, ErrLogHistoryDetailRangeTooWide)

	// 热窗内（无冷表段）不受 31 天限制
	page, err = GetAllLogsByCursor(LogTypeConsume, hotStart, now, "", "", "", 0, "", "", "", nil, "", 20)
	require.NoError(t, err)
	assert.NotNil(t, page)
}

// 渠道统计缺省 30 天对齐热窗 hotStart（不是滚动 now-30×24h）；负值窗口按缺省兜底。
func TestChannelQuotaDefaultWindowAlignsToHotStart(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	now := common.GetTimestamp()
	hotStart := LogHotStartUnix(now)
	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 1, UserId: 1, ChannelId: 9001, Type: LogTypeConsume, Quota: 10, CreatedAt: hotStart, Other: `{}`},
		// 比缺省起点早 1 秒：滚动 30 天会算进来，对齐 hotStart 后不应计入
		{Id: 2, UserId: 1, ChannelId: 9001, Type: LogTypeConsume, Quota: 100, CreatedAt: hotStart - 1, Other: `{}`},
	}).Error)

	quota, err := SumChannelQuota(context.Background(), 9001, LogTypeConsume, 0, 0)
	require.NoError(t, err)
	assert.Equal(t, int64(10), quota, "缺省窗口应为 [hotStart, now]，不含 hotStart 之前的数据")

	// 负值同样按缺省窗口兜底
	quota, err = SumChannelQuota(context.Background(), 9001, LogTypeConsume, -5, -5)
	require.NoError(t, err)
	assert.Equal(t, int64(10), quota)
}

// 账号统计缺省 90 天：负值边界按缺省兜底，不得变成「无上界 / 缺下界」。
func TestAccountQuotaNegativeWindowFallsBackToDefault(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	now := common.GetTimestamp()
	require.NoError(t, LOG_DB.Create(&Log{
		Id: 1, UserId: 1, AccountId: 888, Type: LogTypeConsume, Quota: 42, CreatedAt: now - 10, Other: `{}`,
	}).Error)

	total, entries, err := SumUsedQuotaByAccountIDs(context.Background(), []int64{888}, 0, -5)
	require.NoError(t, err)
	assert.Equal(t, int64(42), total)
	require.Len(t, entries, 1)
	assert.Equal(t, int64(42), entries[0].Quota)
}

// 今日实时 COUNT 走 60 秒缓存（冷热路由生效时），新增今天的日志在缓存过期前不会立刻反映。
func TestGetUserLogsByCursorTodayCountCacheable(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 1, UserId: 301, Type: LogTypeConsume, CreatedAt: now - 5, Content: "today-1", Other: `{}`},
		{Id: 2, UserId: 301, Type: LogTypeConsume, CreatedAt: now - 10, Content: "today-2", Other: `{}`},
	}).Error)

	// 窗口只覆盖今天（热表段），不涉及冷表 31 天上限
	page, err := GetUserLogsByCursor([]int{301}, LogTypeUnknown, todayStart, 0, "", "", "", "", "", "", true, nil, LogCursorDirectionNext, 1)
	require.NoError(t, err)
	assert.Equal(t, int64(2), page.Total)
	assert.True(t, page.HasMore)

	// 再补一条：今天的实时 COUNT 命中 60 秒缓存，本页 total 仍返回缓存值
	require.NoError(t, LOG_DB.Create(&Log{Id: 3, UserId: 301, Type: LogTypeConsume, CreatedAt: now - 1, Content: "today-3", Other: `{}`}).Error)
	again, err := GetUserLogsByCursor([]int{301}, LogTypeUnknown, todayStart, 0, "", "", "", "", "", "", true, nil, LogCursorDirectionNext, 1)
	require.NoError(t, err)
	assert.Equal(t, int64(2), again.Total, "缓存命中时不应重新 COUNT 今天的日志")

	// 清掉缓存后重新 COUNT 能看到新增
	jsonMemCache.Range(func(key, _ any) bool {
		jsonMemCache.Delete(key)
		return true
	})
	after, err := GetUserLogsByCursor([]int{301}, LogTypeUnknown, todayStart, 0, "", "", "", "", "", "", true, nil, LogCursorDirectionNext, 1)
	require.NoError(t, err)
	assert.Equal(t, int64(3), after.Total)
}

// 「今日实时 COUNT」缓存 key 的时间部分按分钟分桶：同一分钟内跨秒 key 稳定（60 秒 TTL 才生效），
// 跨分钟才变化；查询范围仍用精确 End。
func TestLogListCountCacheKeyBucketedByMinute(t *testing.T) {
	scope := logListScope{UserIds: []int{1, 2}, LogType: LogTypeConsume}
	minuteStart := int64(1800000000) // 整分钟
	base := LogTimeRange{Start: minuteStart, End: minuteStart + 1}

	key1 := logListCountCacheKey(scope, base)
	keyLaterInMinute := logListCountCacheKey(scope, LogTimeRange{Start: minuteStart, End: minuteStart + 30})
	assert.Equal(t, key1, keyLaterInMinute, "同一分钟内不同秒的 End 必须命中同一缓存 key")
	keyNextMinute := logListCountCacheKey(scope, LogTimeRange{Start: minuteStart, End: minuteStart + 60})
	assert.NotEqual(t, key1, keyNextMinute, "跨分钟 key 应变化")

	// 其它筛选条件变化仍要区分 key
	otherScope := scope
	otherScope.ModelName = "m1"
	assert.NotEqual(t, key1, logListCountCacheKey(otherScope, base))
	assert.Equal(t, int64(0), logListCountCacheBucket(0))
	assert.Equal(t, minuteStart, logListCountCacheBucket(minuteStart+59))
}

// sub_tokens 口径（按技术负责人裁决）：
//   - 热表 logs：原口径——非 OpenAI 渠道 prompt+completion+other JSON 的 cache_tokens+cache_creation_tokens；
//   - 汇总表 log_stats_daily：同口径的预存列（prompt+completion+cache_tokens+cache_creation_tokens，不解析 JSON）；
//   - 冷表 logs_archive：与热表共用 other JSON 的 cache_tokens/cache_creation_tokens 口径；
//   - claude_cache_tokens 是独立指标，三来源都不计入 sub_tokens。
func TestSumUsedQuotaSubTokensUnifiedAcrossSources(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)

	subTags := operation_setting.GetSubChannelTags()
	require.NotEmpty(t, subTags)
	subTag := subTags[0]
	require.NoError(t, DB.Create(&[]Channel{
		{Id: 711, Type: 1, Key: "sub-openai", Name: "sub-openai", Tag: &subTag},
		{Id: 712, Type: 2, Key: "sub-other", Name: "sub-other", Tag: &subTag},
	}).Error)

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	yesterday := todayStart - LogSecondsPerDay
	cacheJSON := `{"cache_tokens":100,"cache_creation_tokens":100}`

	// 热表（今天）：非 OpenAI 渠道 712，prompt 5 + completion 2 + other cache(100+100) = 207；
	// claude_cache_tokens=7 不计入 sub_tokens。
	require.NoError(t, LOG_DB.Create(&Log{
		Id: 1, UserId: 101, Type: LogTypeConsume, ChannelId: 712, Quota: 10, PromptTokens: 5, CompletionTokens: 2,
		ClaudeCacheTokens: 7, CreatedAt: now - 1, Other: cacheJSON,
	}).Error)
	// OpenAI 渠道 711：只计 prompt+completion（不叠加 cache）
	require.NoError(t, LOG_DB.Create(&Log{
		Id: 3, UserId: 102, Type: LogTypeConsume, ChannelId: 711, Quota: 10, PromptTokens: 4, CompletionTokens: 3,
		ClaudeCacheTokens: 9, CreatedAt: now - 1, Other: cacheJSON,
	}).Error)

	// 热表来源（SQLite 日志库类型：保留原口径——other JSON 的 cache_tokens+cache_creation_tokens）
	hotStat, err := SumUsedQuota([]int{101}, LogTypeUnknown, todayStart, now, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, int64(5+2+100+100), hotStat.SubTokens, "热表保留原口径，claude_cache_tokens 不计")
	openaiStat, err := SumUsedQuota([]int{102}, LogTypeUnknown, todayStart, now, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, int64(4+3), openaiStat.SubTokens, "OpenAI 渠道只计 prompt+completion")

	// 以下验证汇总表与冷表来源（PG 路由 + 冷表开关开启）
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
	// 汇总表（昨天）：同口径的预存列（prompt 5 + completion 2 + cache_tokens 100 + cache_creation_tokens 100 = 207）
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, user_id, username, channel_id, model_name, token_name, "group", type, account_id,
			log_count, request_count, quota, prompt_tokens, completion_tokens, claude_cache_tokens, cache_tokens, cache_creation_tokens)
		 VALUES (?, 101, 'u', 712, '', '', '', 2, 0, 1, 1, 10, 5, 2, 7, 100, 100)`,
		LogStatsDateLowerBound(yesterday),
	).Error)
	// 冷表（>30 天）：与热表共用 other JSON 口径
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&Log{
		Id: 2, UserId: 101, Type: LogTypeConsume, ChannelId: 712, Quota: 20, PromptTokens: 5, CompletionTokens: 2,
		ClaudeCacheTokens: 7, CreatedAt: todayStart - 49*LogSecondsPerDay, Other: cacheJSON,
	}).Error)

	// 汇总表来源：预存列同口径（cache_tokens + cache_creation_tokens），claude_cache_tokens 不计
	statsStat, err := SumUsedQuota([]int{101}, LogTypeUnknown, yesterday, todayStart-1, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, int64(5+2+100+100), statsStat.SubTokens)

	// 冷表来源：与热表同口径（prompt 5 + completion 2 + cache 100 + cache_creation 100）
	coldStat, err := SumUsedQuota([]int{101}, LogTypeUnknown, todayStart-60*LogSecondsPerDay, todayStart-31*LogSecondsPerDay, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, int64(5+2+100+100), coldStat.SubTokens)
}

// 冷表不存在 / 开关关闭时 PatchLogAccountIDs 只更新热表，不因缺表整体失败；开关开启且冷表存在时双表更新。
func TestPatchLogAccountIDsSkipsArchiveWhenUnavailable(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)

	// 开关关闭（未建冷表）：只更新热表
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, false)
	require.NoError(t, LOG_DB.Create(&Log{Id: 1, UserId: 1, Type: LogTypeConsume, RequestId: "req-patch-1", Other: `{}`}).Error)
	matched, notFound, err := PatchLogAccountIDs(context.Background(), []LogAccountIDPatch{{RequestID: "req-patch-1", AccountID: 77}})
	require.NoError(t, err)
	assert.Equal(t, []string{"req-patch-1"}, matched)
	assert.Empty(t, notFound)
	var hotRow Log
	require.NoError(t, LOG_DB.Where("id = ?", 1).First(&hotRow).Error)
	assert.Equal(t, int64(77), hotRow.AccountId)

	// 开关开启且冷表存在：双表更新（旧数据在冷表的 request_id 也能回填）
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
	require.NoError(t, LOG_DB.Create(&Log{Id: 2, UserId: 1, Type: LogTypeConsume, RequestId: "req-patch-2", Other: `{}`}).Error)
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&Log{
		Id: 3, UserId: 1, Type: LogTypeConsume, RequestId: "req-patch-2", Other: `{}`,
	}).Error)
	matched, notFound, err = PatchLogAccountIDs(context.Background(), []LogAccountIDPatch{{RequestID: "req-patch-2", AccountID: 88}})
	require.NoError(t, err)
	assert.Equal(t, []string{"req-patch-2"}, matched)
	assert.Empty(t, notFound)
	var archiveRow Log
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Where("id = ?", 3).First(&archiveRow).Error)
	assert.Equal(t, int64(88), archiveRow.AccountId)
}

// ClickHouse 日志库保持旧路径：沿用 clickHouseLogOrder（created_at desc, request_id desc）与展示假 id，
// 不走依赖真实 id 的新游标分页。
func TestGetAllLogsByCursorClickHouseKeepsLegacyPath(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypeClickHouse, true)

	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 1, UserId: 1, Type: LogTypeConsume, CreatedAt: 200, RequestId: "a", Content: "r-a", Other: `{}`},
		{Id: 2, UserId: 1, Type: LogTypeConsume, CreatedAt: 200, RequestId: "c", Content: "r-c", Other: `{}`},
		{Id: 3, UserId: 1, Type: LogTypeConsume, CreatedAt: 100, RequestId: "b", Content: "r-b", Other: `{}`},
	}).Error)

	page, err := GetAllLogsByCursor(LogTypeConsume, 0, 0, "", "", "", 0, "", "", "", nil, "", 2)
	require.NoError(t, err)
	assert.Equal(t, int64(3), page.Total)
	require.Len(t, page.Items, 2)
	// 旧 ClickHouse 排序：created_at desc, request_id desc → 200/c, 200/a, 100/b
	assert.Equal(t, []string{"r-c", "r-a"}, []string{page.Items[0].Content, page.Items[1].Content})
	// 展示假 id（与旧 GetAllLogs 一致：1..n）
	assert.Equal(t, []int{1, 2}, []int{page.Items[0].Id, page.Items[1].Id})
	assert.True(t, page.HasMore)
	assert.Nil(t, page.NextCursor, "ClickHouse 不使用新游标分页")
}

// 汇总覆盖内的某个完整自然日在 log_stats_daily 缺行时（回填缺失/被清理），
// 该天不能按汇总 0 计：回退明细聚合（早于热窗 → 冷表/回退 logs，热窗内 → logs），
// 列表 total 与 SumUsedQuota（含 sub）都要计入该天，同时有汇总行的日子仍只读汇总表。
func TestLogStatsMissingDayFallsBackToDetailTables(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	subTags := operation_setting.GetSubChannelTags()
	require.NotEmpty(t, subTags)
	subTag := subTags[0]
	require.NoError(t, DB.Create(&Channel{
		Id: 721, Type: 1, Key: "sub-openai", Name: "sub-openai", Tag: &subTag,
	}).Error)

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	yesterday := todayStart - LogSecondsPerDay
	day2 := todayStart - 2*LogSecondsPerDay
	day3 := todayStart - 3*LogSecondsPerDay
	day30 := todayStart - 30*LogSecondsPerDay

	// 汇总表：只有昨天和 3 天前有行（2 天前与 30 天前缺失）
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, user_id, username, channel_id, model_name, token_name, "group", type, account_id,
			log_count, request_count, quota, prompt_tokens, completion_tokens, claude_cache_tokens)
		 VALUES (?, 101, 'u', 721, '', '', '', 2, 0, 1, 1, 7, 0, 0, 0)`,
		LogStatsDateLowerBound(yesterday),
	).Error)
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, user_id, username, channel_id, model_name, token_name, "group", type, account_id,
			log_count, request_count, quota, prompt_tokens, completion_tokens, claude_cache_tokens)
		 VALUES (?, 101, 'u', 721, '', '', '', 2, 0, 1, 1, 3, 0, 0, 0)`,
		LogStatsDateLowerBound(day3),
	).Error)

	// 热表 logs：昨天与 3 天前的行存在，但 quota/token 故意设成与汇总表不同（应只读汇总表，不重复计）
	// 2 天前的行没有汇总行 → 必须回退到 logs 明细聚合
	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 1, UserId: 101, Type: LogTypeConsume, ChannelId: 721, Quota: 999, PromptTokens: 100, CompletionTokens: 100,
			CreatedAt: yesterday + 100, Other: `{}`},
		{Id: 2, UserId: 101, Type: LogTypeConsume, ChannelId: 721, Quota: 1000, PromptTokens: 100, CompletionTokens: 100,
			CreatedAt: day3 + 100, Other: `{}`},
		{Id: 3, UserId: 101, Type: LogTypeConsume, ChannelId: 721, Quota: 100, PromptTokens: 10, CompletionTokens: 5,
			CreatedAt: day2 + 100, Other: `{}`},
	}).Error)
	// 冷表：30 天前（早于热窗）的行，汇总表也没有行 → 回退冷表聚合
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&Log{
		Id: 4, UserId: 101, Type: LogTypeConsume, ChannelId: 721, Quota: 50, PromptTokens: 4, CompletionTokens: 1,
		CreatedAt: day30 + 100, Other: `{}`,
	}).Error)

	// SumUsedQuota（含 sub）：7 + 3（汇总）+ 100（2 天前回退热表）+ 50（30 天前回退冷表）= 160
	stat, err := SumUsedQuota([]int{101}, LogTypeUnknown, todayStart-31*LogSecondsPerDay, 0, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 160, stat.Quota, "汇总缺失的自然日应回退明细聚合，不能按 0 计")
	assert.Equal(t, 160, stat.SubQuota)
	assert.Equal(t, int64(15+5), stat.SubTokens, "回退明细后的 sub_tokens：2 天前(10+5) + 30 天前(4+1)")

	// 列表 total：汇总 1+1 + 2 天前回退热表 1 + 30 天前回退冷表 1 = 4，与明细条数一致
	page, err := GetUserLogsByCursor([]int{101}, LogTypeConsume, todayStart-31*LogSecondsPerDay, 0, "", "", "", "", "", "", true, nil, LogCursorDirectionNext, 20)
	require.NoError(t, err)
	assert.Equal(t, int64(4), page.Total, "total 应与明细一致，不能少计汇总缺失的自然日")
	assert.Len(t, page.Items, 4)
}

// 冷表尚未建表（开关误开 / 迁移前）时：LookupRefundStatusByRequestIDs 跳过冷表，不因缺表报错。
func TestColdTableMissingFallsBackWithoutError(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true) // 开关开但未建 logs_archive

	now := common.GetTimestamp()
	hotStart := LogHotStartUnix(now)
	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 1, UserId: 501, Type: LogTypeConsume, RequestId: "req-refund", Quota: 10, ClaudeCacheTokens: 5, CreatedAt: now - 10, Other: `{}`},
		// 落在冷表段（早于 hotStart）的历史行
		{Id: 2, UserId: 501, Type: LogTypeConsume, RequestId: "req-old", Quota: 10, ClaudeCacheTokens: 7, CreatedAt: hotStart - 10*LogSecondsPerDay, Other: `{}`},
	}).Error)

	rows, err := LookupRefundStatusByRequestIDs(context.Background(), []string{"req-refund", "req-old"})
	require.NoError(t, err, "冷表缺表不应报错")
	require.Len(t, rows, 2)
}

// ---------------------------------------------------------------------------
// T1 补测卡（专测补强，测试A）：CU-08 / ST-03 / ST-04 / ST-05 / RG-01
// ---------------------------------------------------------------------------

// captureLogQuerySQL 在 fn 执行期间捕获 LOG_DB 最后一次执行的查询 SQL，
// 用于断言表名 / created_at 范围等真实行为（不靠读码）。
func captureLogQuerySQL(t *testing.T, fn func()) string {
	t.Helper()
	var last string
	name := "capture_sql:" + t.Name()
	if err := LOG_DB.Callback().Query().After("gorm:query").Register(name, func(db *gorm.DB) {
		if db.Statement != nil {
			last = db.Statement.SQL.String()
		}
	}); err != nil {
		t.Fatalf("register capture callback: %v", err)
	}
	t.Cleanup(func() { _ = LOG_DB.Callback().Query().Remove(name) })
	fn()
	return last
}

// CU-08 · LookupRefundStatusByRequestIDs 先热后冷、两表都有按 id ASC 取全局最早一条；
// 热表未命中再查冷表；未匹配 request_id 由 controller 填 Found=false（本函数不返回）。
func TestLookupRefundStatusByRequestIDs_TakesEarliestAcrossHotAndCold(t *testing.T) {
	truncateTables(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	// 热表：同 request_id 较晚的一条（id=10）
	require.NoError(t, LOG_DB.Create(&Log{
		Id: 10, UserId: 1, Type: LogTypeConsume, Quota: 100, RequestId: "cu8-req", Other: `{}`,
	}).Error)
	// 冷表：同 request_id 更早的一条（id=5）
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&Log{
		Id: 5, UserId: 1, Type: LogTypeRefund, Quota: 50, RequestId: "cu8-req", Other: `{}`,
	}).Error)
	// 只在冷表的 request_id（热表未命中 → 回冷表）
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&Log{
		Id: 6, UserId: 1, Type: LogTypeConsume, Quota: 7, RequestId: "cu8-cold-only", Other: `{}`,
	}).Error)

	rows, err := LookupRefundStatusByRequestIDs(context.Background(),
		[]string{"cu8-req", "cu8-cold-only", "cu8-missing"})
	require.NoError(t, err)
	require.Len(t, rows, 2, "未匹配的 request_id 不返回")

	byReq := map[string]RefundStatusRow{}
	for _, r := range rows {
		byReq[r.RequestID] = r
	}
	// 两表都有：按 id ASC 取全局最早（id=5 的冷表退款行胜出）
	assert.Equal(t, LogTypeRefund, byReq["cu8-req"].Type, "id 最早的冷表行应胜出")
	assert.Equal(t, 50, byReq["cu8-req"].Quota)
	// 热表未命中再查冷表
	assert.Equal(t, LogTypeConsume, byReq["cu8-cold-only"].Type)
	assert.Equal(t, 7, byReq["cu8-cold-only"].Quota)
	_, found := byReq["cu8-missing"]
	assert.False(t, found)
}

// ST-03 · total 对账：30 天内已结束日 SUM(log_count) + 今天 COUNT(logs)（筛选条件下）。
func TestCountLogListTotalReconcilesStatsAndToday(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)

	// 汇总表：昨天 log_count=5、前天 log_count=3（已结束日，type=consume）
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, user_id, username, channel_id, model_name, token_name, "group", type, account_id, log_count)
		 VALUES (?, 555, 'u555', 0, '', '', '', 2, 0, 5)`,
		LogStatsDateLowerBound(todayStart-LogSecondsPerDay),
	).Error)
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, user_id, username, channel_id, model_name, token_name, "group", type, account_id, log_count)
		 VALUES (?, 555, 'u555', 0, '', '', '', 2, 0, 3)`,
		LogStatsDateLowerBound(todayStart-2*LogSecondsPerDay),
	).Error)
	// 今天热表：2 条 consume
	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 1, UserId: 555, Type: LogTypeConsume, CreatedAt: now - 5, Other: `{}`},
		{Id: 2, UserId: 555, Type: LogTypeConsume, CreatedAt: now - 4, Other: `{}`},
	}).Error)

	scope := logListScope{UserIds: []int{555}, LogType: LogTypeConsume}
	total, err := countLogListTotal(scope, LogHotStartUnix(now), now, 0)
	require.NoError(t, err)
	assert.Equal(t, int64(10), total, "total = 汇总(5+3) + 今天 COUNT(2)")
}

// ST-04 · 混合三来源窗口：stat.Quota == coldSum + summarySum + todayHotSum，
// 30 天以上不设上限、不截断。
func TestSumUsedQuotaMergesColdStatsAndToday(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)

	// 冷表（>30 天，早于汇总覆盖 statsStart = todayStart-30 天）：consume 100 + 200
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&[]Log{
		{Id: 1, UserId: 666, Type: LogTypeConsume, Quota: 100, CreatedAt: todayStart - 45*LogSecondsPerDay, Other: `{}`},
		{Id: 2, UserId: 666, Type: LogTypeConsume, Quota: 200, CreatedAt: todayStart - 40*LogSecondsPerDay, Other: `{}`},
	}).Error)
	// 汇总表（已结束日）：昨天 quota 50、前天 quota 60
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, user_id, username, channel_id, model_name, token_name, "group", type, account_id, log_count, quota)
		 VALUES (?, 666, 'u666', 0, '', '', '', 2, 0, 1, 50)`,
		LogStatsDateLowerBound(todayStart-LogSecondsPerDay),
	).Error)
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, user_id, username, channel_id, model_name, token_name, "group", type, account_id, log_count, quota)
		 VALUES (?, 666, 'u666', 0, '', '', '', 2, 0, 1, 60)`,
		LogStatsDateLowerBound(todayStart-2*LogSecondsPerDay),
	).Error)
	// 今天热表：consume 20 + 30
	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 10, UserId: 666, Type: LogTypeConsume, Quota: 20, CreatedAt: now - 5, Other: `{}`},
		{Id: 11, UserId: 666, Type: LogTypeConsume, Quota: 30, CreatedAt: now - 4, Other: `{}`},
	}).Error)

	// 查 ≥40 天窗口：冷表(100+200) + 汇总(50+60) + 今天(20+30) = 460
	stat, err := SumUsedQuota([]int{666}, LogTypeUnknown, todayStart-45*LogSecondsPerDay, now, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 460, stat.Quota, "三来源混合：冷表+汇总+今天，>30 天不截断")
}

// ST-05a · >30 天 total 回退：开关开 → logs_archive COUNT，不得静默少计。
func TestCountLogListTotalOver30DaysColdFallback(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&[]Log{
		{Id: 1, UserId: 777, Type: LogTypeConsume, CreatedAt: todayStart - 45*LogSecondsPerDay, Other: `{}`},
		{Id: 2, UserId: 777, Type: LogTypeConsume, CreatedAt: todayStart - 44*LogSecondsPerDay, Other: `{}`},
		{Id: 3, UserId: 777, Type: LogTypeConsume, CreatedAt: todayStart - 43*LogSecondsPerDay, Other: `{}`},
	}).Error)

	scope := logListScope{UserIds: []int{777}, LogType: LogTypeConsume}
	total, err := countLogListTotal(scope, todayStart-50*LogSecondsPerDay, todayStart-31*LogSecondsPerDay, 0)
	require.NoError(t, err)
	assert.Equal(t, int64(3), total, "开关开：>30 天 total 回退 logs_archive COUNT")
}

// ST-05b · >30 天 total 回退：开关关 → logs COUNT，不得静默少计/返回 0。
func TestCountLogListTotalOver30DaysHotFallback(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, false)

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 1, UserId: 778, Type: LogTypeConsume, CreatedAt: todayStart - 45*LogSecondsPerDay, Other: `{}`},
		{Id: 2, UserId: 778, Type: LogTypeConsume, CreatedAt: todayStart - 44*LogSecondsPerDay, Other: `{}`},
	}).Error)

	scope := logListScope{UserIds: []int{778}, LogType: LogTypeConsume}
	total, err := countLogListTotal(scope, todayStart-50*LogSecondsPerDay, todayStart-31*LogSecondsPerDay, 0)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total, "开关关：>30 天 total 回退 logs COUNT")
}

// GetLogByTokenId 在冷表路由可用时合并热表与冷表：按 (created_at,id) 倒序，重复 id 以热表为准。
func TestGetLogByTokenIdMergesHotAndColdTables(t *testing.T) {
	truncateTables(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	// 热表：同 token 的最新一条
	require.NoError(t, LOG_DB.Create(&Log{
		Id: 100, UserId: 1, TokenId: 900, Type: LogTypeConsume, CreatedAt: 1786086000, Content: "hot",
	}).Error)
	// 冷表：同 token 的历史一条，以及一个与热表重复的 id（应去重并保留热表版本）
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&Log{
		Id: 1, UserId: 1, TokenId: 900, Type: LogTypeConsume, CreatedAt: 1000, Content: "cold",
	}).Error)
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&Log{
		Id: 100, UserId: 1, TokenId: 900, Type: LogTypeConsume, CreatedAt: 1786086000, Content: "archive-stale",
	}).Error)

	logs, err := GetLogByTokenId(900)
	require.NoError(t, err)
	require.Len(t, logs, 2, "应合并冷热表并去掉重复 id")
	assert.Equal(t, "hot", logs[0].Content)
	assert.Equal(t, "cold", logs[1].Content)

	sql := captureLogQuerySQL(t, func() {
		_, _ = GetLogByTokenId(900)
	})
	assert.Contains(t, sql, "logs_archive", "冷表路由开启时应查询冷表")
}

// Cache token 回填覆盖热表与冷表（归档模式下）。
func TestBackfillClaudeCacheTokensUpdatesHotAndArchiveRows(t *testing.T) {
	truncateTables(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)
	other := `{"claude":true,"usage_semantic":"anthropic","cache_tokens":5,"cache_creation_tokens":2}`
	now := common.GetTimestamp()

	require.NoError(t, LOG_DB.Create(&Log{
		Id: 1, UserId: 1, Type: LogTypeConsume, CreatedAt: now - 100, Other: other,
	}).Error)
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&Log{
		Id: 2, UserId: 1, Type: LogTypeConsume, CreatedAt: now - 40*LogSecondsPerDay, Other: other,
	}).Error)

	written, err := BackfillClaudeCacheTokens(10, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(2), written)

	var hotRow, coldRow Log
	require.NoError(t, LOG_DB.Where("id = ?", 1).First(&hotRow).Error)
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Where("id = ?", 2).First(&coldRow).Error)
	assert.Equal(t, ClaudeCacheTokensFromOther(other), hotRow.ClaudeCacheTokens)
	assert.Equal(t, ClaudeCacheTokensFromOther(other), coldRow.ClaudeCacheTokens)
}

// 覆盖日期探测只取 DISTINCT 日期。
func TestLogStatsCoveredDatesUsesDistinct(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	yesterday := todayStart - LogSecondsPerDay
	yesterdayDate := LogStatsDateLowerBound(yesterday)
	// 同一天两个维度行：旧实现会取回两条重复 stat_date。
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, dims_hash, user_id, quota) VALUES (?, 'dim-a', 1, 1), (?, 'dim-b', 2, 2)`,
		yesterdayDate, yesterdayDate,
	).Error)

	var sql string
	var covered map[string]struct{}
	sql = captureLogQuerySQL(t, func() {
		covered = logStatsCoveredDates(yesterday, todayStart)
	})
	assert.Contains(t, sql, "DISTINCT")
	assert.Equal(t, map[string]struct{}{yesterdayDate: {}}, covered)
}

// 覆盖日期结果短时缓存：同范围第二次调用不再查库。
func TestLogStatsCoveredDatesCachesResult(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	yesterday := todayStart - LogSecondsPerDay
	yesterdayDate := LogStatsDateLowerBound(yesterday)
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, dims_hash, user_id, quota) VALUES (?, 'dim-a', 1, 1)`,
		yesterdayDate,
	).Error)
	covered := logStatsCoveredDates(yesterday, todayStart)
	assert.Equal(t, map[string]struct{}{yesterdayDate: {}}, covered)

	var sql string
	sql = captureLogQuerySQL(t, func() {
		covered = logStatsCoveredDates(yesterday, todayStart)
	})
	assert.Empty(t, sql, "覆盖日期结果应命中缓存，不重复查库")
	assert.Equal(t, map[string]struct{}{yesterdayDate: {}}, covered)
}

// 汇总一致性触发重算：PatchLogAccountIDs 更新落在汇总保留窗内的行后，
// 触发对应 stat_date 重算（保留窗外历史行不触发）。
func TestPatchLogAccountIDsTriggersStatsRecompute(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	yesterday := todayStart - LogSecondsPerDay
	coverBoundary := todayStart - 30*LogSecondsPerDay
	oldDay := todayStart - 31*LogSecondsPerDay

	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 1, UserId: 1, Type: LogTypeConsume, RequestId: "req-recent", CreatedAt: yesterday + 100, Other: `{}`},
		{Id: 2, UserId: 1, Type: LogTypeConsume, RequestId: "req-boundary", CreatedAt: coverBoundary + 100, Other: `{}`},
		{Id: 3, UserId: 1, Type: LogTypeConsume, RequestId: "req-old", CreatedAt: oldDay + 100, Other: `{}`},
	}).Error)

	var hookDays []int64
	hookCalls := 0
	prevHook := LogStatsDailyRecomputeHook
	LogStatsDailyRecomputeHook = func(dayStarts []int64) error {
		hookCalls++
		hookDays = append(hookDays, dayStarts...)
		return nil
	}
	t.Cleanup(func() { LogStatsDailyRecomputeHook = prevHook })

	matched, notFound, err := PatchLogAccountIDs(context.Background(), []LogAccountIDPatch{
		{RequestID: "req-recent", AccountID: 77},
		{RequestID: "req-boundary", AccountID: 78},
		{RequestID: "req-old", AccountID: 88},
	})
	require.NoError(t, err)
	assert.Len(t, matched, 3)
	assert.Empty(t, notFound)
	assert.Equal(t, 1, hookCalls)
	assert.Equal(t, []int64{coverBoundary, yesterday}, hookDays, "触发汇总保留窗内全部自然日的重算，含最老一天")
}

// 汇总一致性触发重算：BackfillClaudeCacheTokens 改写保留窗内行的 claude_cache_tokens 后，
// 触发对应 stat_date 重算（保留窗外历史行不触发）。
func TestBackfillClaudeCacheTokensTriggersStatsRecompute(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	yesterday := todayStart - LogSecondsPerDay
	oldDay := todayStart - 40*LogSecondsPerDay
	claudeOther := `{"usage_semantic":"anthropic","cache_tokens":5,"cache_creation_tokens":2}`

	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 1, UserId: 1, Type: LogTypeConsume, CreatedAt: yesterday + 100, Other: claudeOther},
		{Id: 2, UserId: 1, Type: LogTypeConsume, CreatedAt: oldDay + 100, Other: claudeOther},
	}).Error)

	var hookDays []int64
	hookCalls := 0
	prevHook := LogStatsDailyRecomputeHook
	LogStatsDailyRecomputeHook = func(dayStarts []int64) error {
		hookCalls++
		hookDays = append(hookDays, dayStarts...)
		return nil
	}
	t.Cleanup(func() { LogStatsDailyRecomputeHook = prevHook })

	written, err := BackfillClaudeCacheTokens(100, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(2), written)
	assert.Equal(t, 1, hookCalls)
	assert.Equal(t, []int64{yesterday}, hookDays, "只触发汇总保留窗内自然日的重算")
}

// 触发重算覆盖汇总保留窗 [todayStart-30 天, 今天)；早于保留窗的日期不再有汇总行，不触发。
// 最老一天（今天 - 30 天）虽然早于热窗起点，但汇总表仍保留它，因此必须触发并读冷表重算。
func TestStatsRecomputeDayStartsCoversWholeStatsWindow(t *testing.T) {
	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	hotStart := LogHotStartUnix(now)
	coverBoundary := todayStart - 30*LogSecondsPerDay
	dayBeforeCover := todayStart - 31*LogSecondsPerDay
	require.Less(t, coverBoundary, hotStart)

	got := logStatsRecomputeDayStarts(now, []int64{
		dayBeforeCover + 100,
		coverBoundary + 100,
		hotStart + 100,
		todayStart - LogSecondsPerDay + 100,
	})
	assert.Equal(t, []int64{coverBoundary, hotStart, todayStart - LogSecondsPerDay}, got)
}

// 内部账号/渠道统计：已结束且汇总覆盖完整的自然日读 log_stats_daily（缺失回退明细），
// Today 查热表，>30 天查冷表；refund 从汇总表读出时还原为正的 quota 口径；非 consume/refund type 保持明细。
func TestInternalAccountAndChannelStatReadStatsForEndedDays(t *testing.T) {
	truncateTables(t)
	resetModelJSONCacheForTest(t)
	createColdLayerTablesForSQLiteTest(t)
	setLogArchiveRoutingForTest(t, common.DatabaseTypePostgreSQL, true)

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	yesterday := todayStart - LogSecondsPerDay
	day2 := todayStart - 2*LogSecondsPerDay
	day30 := todayStart - 30*LogSecondsPerDay

	// 汇总表：昨天有 consume(100) 与 refund(-30，带符号存) 两行；2 天前缺行
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, user_id, username, channel_id, model_name, token_name, "group", type, account_id,
			log_count, request_count, quota)
		 VALUES (?, 888, 'u', 901, '', '', '', 2, 888, 1, 1, 100)`, LogStatsDateLowerBound(yesterday)).Error)
	require.NoError(t, LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, user_id, username, channel_id, model_name, token_name, "group", type, account_id,
			log_count, request_count, quota)
		 VALUES (?, 888, 'u', 901, '', '', '', 6, 888, 1, 0, -30)`, LogStatsDateLowerBound(yesterday)).Error)
	// 热表：今天 consume 20（Today 查热表）、2 天前 consume 50（汇总缺失回退热表）、今天 type=3 额度调整 5
	require.NoError(t, LOG_DB.Create(&[]Log{
		{Id: 1, UserId: 888, Type: LogTypeConsume, ChannelId: 901, AccountId: 888, Quota: 20, CreatedAt: todayStart + 10, Other: `{}`},
		{Id: 2, UserId: 888, Type: LogTypeConsume, ChannelId: 901, AccountId: 888, Quota: 50, CreatedAt: day2 + 100, Other: `{}`},
		{Id: 3, UserId: 888, Type: LogTypeManage, ChannelId: 901, AccountId: 888, Quota: 5, CreatedAt: todayStart + 20, Other: `{}`},
	}).Error)
	// 冷表：30 天前 consume 7
	require.NoError(t, LOG_DB.Table(LogArchiveTableName).Create(&Log{
		Id: 4, UserId: 888, Type: LogTypeConsume, ChannelId: 901, AccountId: 888, Quota: 7, CreatedAt: day30 + 100, Other: `{}`,
	}).Error)

	// 账号统计（consume）：100(汇总) + 20(今天热表) + 50(汇总缺失回退热表) + 7(冷表) = 177
	total, entries, err := SumUsedQuotaByAccountIDs(context.Background(), []int64{888}, todayStart-31*LogSecondsPerDay, now)
	require.NoError(t, err)
	assert.Equal(t, int64(177), total)
	require.Len(t, entries, 1)
	assert.Equal(t, int64(177), entries[0].Quota)

	// 渠道统计 consume：同窗口同结果
	quota, err := SumChannelQuota(context.Background(), 901, LogTypeConsume, todayStart-31*LogSecondsPerDay, now)
	require.NoError(t, err)
	assert.Equal(t, int64(177), quota)

	// 渠道统计 refund：汇总表 refund 行存为 -30，读取侧还原为与 logs.quota 一致的正值 30
	refundQuota, err := SumChannelQuota(context.Background(), 901, LogTypeRefund, yesterday, todayStart-1)
	require.NoError(t, err)
	assert.Equal(t, int64(30), refundQuota)

	// 非 consume/refund 的 type 保持明细查询（今天 logs.type=3 quota=5）
	manageQuota, err := SumChannelQuota(context.Background(), 901, LogTypeManage, todayStart, now)
	require.NoError(t, err)
	assert.Equal(t, int64(5), manageQuota)
}
