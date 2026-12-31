package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// ---------------------------------------------------------------------------
// 日汇总刷新任务 + 每日触发器（卡 A2 / A3）
// ---------------------------------------------------------------------------

func seedLogStatsDailyTableForTest(t *testing.T) {
	t.Helper()
	require.NoError(t, model.LOG_DB.Exec(`CREATE TABLE IF NOT EXISTS log_stats_daily (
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
		repayment_amount REAL NOT NULL DEFAULT 0,
		UNIQUE (stat_date, dims_hash)
	)`).Error)
	t.Cleanup(func() {
		model.LOG_DB.Exec("DROP TABLE IF EXISTS log_stats_daily")
	})
}

func seedLogStatsDailyArchiveTableForTest(t *testing.T) {
	t.Helper()
	require.NoError(t, model.LOG_DB.AutoMigrate(&model.CreditLogSnapshot{}))
	// 复刻 logs 的完整建表 SQL（含列默认值），与生产 DDL 的 LIKE logs INCLUDING DEFAULTS 对齐；
	// 若只有列名/类型而没有默认值，raw INSERT 省略列时冷表会出现 NULL、热表却是默认值，
	// 全字段校验会把这个测试夹具差异误判为数据不一致。
	var createSQL string
	require.NoError(t, model.LOG_DB.Raw(
		"SELECT sql FROM sqlite_master WHERE type = 'table' AND name = 'logs'",
	).Scan(&createSQL).Error)
	require.NotEmpty(t, createSQL)
	index := strings.Index(createSQL, "logs")
	require.GreaterOrEqual(t, index, 0)
	createSQL = createSQL[:index] + model.LogArchiveTableName + createSQL[index+len("logs"):]
	require.NoError(t, model.LOG_DB.Exec("DROP TABLE IF EXISTS "+model.LogArchiveTableName).Error)
	require.NoError(t, model.LOG_DB.Exec(createSQL).Error)
	require.NoError(t, model.LOG_DB.Exec(`CREATE UNIQUE INDEX IF NOT EXISTS uq_test_logs_archive_id ON logs_archive(id)`).Error)
	t.Cleanup(func() {
		model.LOG_DB.Exec("DROP TABLE IF EXISTS logs_archive")
	})
	// 归档前会校验 VIP 日/小时统计表已覆盖到最早待归档日；测试预先种一条很早日期的覆盖行。
	require.NoError(t, model.DB.AutoMigrate(&model.VipDailyConsumption{}, &model.VipHourlyConsumption{}))
	require.NoError(t, model.DB.Exec("DELETE FROM vip_daily_consumptions WHERE user_id = 0 AND stat_date = '2000-01-01'").Error)
	require.NoError(t, model.DB.Exec("DELETE FROM vip_hourly_consumptions WHERE user_id = 0 AND stat_date = '2000-01-01'").Error)
	require.NoError(t, model.DB.Create(&model.VipDailyConsumption{UserId: 0, StatDate: "2000-01-01"}).Error)
	require.NoError(t, model.DB.Create(&model.VipHourlyConsumption{UserId: 0, StatDate: "2000-01-01"}).Error)
	t.Cleanup(func() {
		model.DB.Exec("DELETE FROM vip_daily_consumptions WHERE user_id = 0 AND stat_date = '2000-01-01'")
		model.DB.Exec("DELETE FROM vip_hourly_consumptions WHERE user_id = 0 AND stat_date = '2000-01-01'")
	})
}

// setPostgresArchiveRoutingForServiceTest 临时把测试库标记为 PostgreSQL 并切换冷表开关，测试结束恢复。
func setPostgresArchiveRoutingForServiceTest(t *testing.T, enabled bool) {
	t.Helper()
	prevMain, prevLog := common.MainDatabaseType(), common.LogDatabaseType()
	common.SetDatabaseTypes(prevMain, common.DatabaseTypePostgreSQL)
	common.OptionMapRWMutex.Lock()
	if common.OptionMap == nil {
		common.OptionMap = map[string]string{}
	}
	prevValue, had := common.OptionMap[model.OptionKeyLogArchiveReadEnabled]
	if enabled {
		common.OptionMap[model.OptionKeyLogArchiveReadEnabled] = "true"
	} else {
		common.OptionMap[model.OptionKeyLogArchiveReadEnabled] = "false"
	}
	prevStatsValue, hadStats := common.OptionMap[model.OptionKeyLogStatsDailyEnabled]
	common.OptionMap[model.OptionKeyLogStatsDailyEnabled] = "true"
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.SetDatabaseTypes(prevMain, prevLog)
		common.OptionMapRWMutex.Lock()
		if had {
			common.OptionMap[model.OptionKeyLogArchiveReadEnabled] = prevValue
		} else {
			delete(common.OptionMap, model.OptionKeyLogArchiveReadEnabled)
		}
		if hadStats {
			common.OptionMap[model.OptionKeyLogStatsDailyEnabled] = prevStatsValue
		} else {
			delete(common.OptionMap, model.OptionKeyLogStatsDailyEnabled)
		}
		common.OptionMapRWMutex.Unlock()
	})
}

func createAndClaimTaskForTest(t *testing.T, taskType string, payload any, runnerID string) *model.SystemTask {
	t.Helper()
	task, err := model.CreateSystemTask(taskType, payload, nil)
	require.NoError(t, err)
	claimed, ok, err := model.ClaimSystemTask(task.ID, taskType, runnerID, common.GetTimestamp()+3600)
	require.NoError(t, err)
	require.True(t, ok)
	return claimed
}

type testLogStatsRow struct {
	StatDate            string  `gorm:"column:stat_date"`
	UserId              int     `gorm:"column:user_id"`
	Username            string  `gorm:"column:username"`
	ChannelId           int     `gorm:"column:channel_id"`
	ModelName           string  `gorm:"column:model_name"`
	TokenName           string  `gorm:"column:token_name"`
	Group               string  `gorm:"column:group"`
	Type                int     `gorm:"column:type"`
	AccountId           int64   `gorm:"column:account_id"`
	LogCount            int64   `gorm:"column:log_count"`
	RequestCount        int64   `gorm:"column:request_count"`
	Quota               int64   `gorm:"column:quota"`
	PromptTokens        int64   `gorm:"column:prompt_tokens"`
	CompletionTokens    int64   `gorm:"column:completion_tokens"`
	ClaudeCacheTokens   int64   `gorm:"column:claude_cache_tokens"`
	CacheTokens         int64   `gorm:"column:cache_tokens"`
	CacheCreationTokens int64   `gorm:"column:cache_creation_tokens"`
	RechargeAmount      float64 `gorm:"column:recharge_amount"`
	CreditAmount        float64 `gorm:"column:credit_amount"`
	GiftAmount          float64 `gorm:"column:gift_amount"`
	RepaymentAmount     float64 `gorm:"column:repayment_amount"`
}

func loadTestLogStatsRows(t *testing.T, statDate string) []testLogStatsRow {
	t.Helper()
	var rows []testLogStatsRow
	require.NoError(t, model.LOG_DB.Table(model.LogStatsDailyTableName).
		Where("stat_date = ?", statDate).
		Order("user_id ASC, type ASC").
		Scan(&rows).Error)
	return rows
}

// 日汇总：昨天热表聚合 → 幂等 upsert；重复执行结果一致；滚动删除 30 天前旧行。
func TestLogStatsDailyRefreshAggregatesYesterdayIdempotently(t *testing.T) {
	truncate(t)
	seedLogStatsDailyTableForTest(t)

	now := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(now)
	yesterdayStart := todayStart - model.LogSecondsPerDay
	yesterdayDate := model.LogStatsDateLowerBound(yesterdayStart)

	quotaOp := model.OperationTypeQuota
	rechargeType := model.QuotaTypeRecharge
	rechargeAmount := 12.5
	rechargeAfterRatio := 12.5

	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{UserId: 1, Username: "alice", Type: model.LogTypeConsume, Quota: 100, PromptTokens: 10, CompletionTokens: 5,
			ClaudeCacheTokens: 7, ModelName: "m1", TokenName: "t1", Group: "vip", ChannelId: 3,
			CreatedAt: yesterdayStart + 100, Other: `{"cache_tokens":4,"cache_creation_tokens":2}`},
		{UserId: 1, Username: "alice", Type: model.LogTypeConsume, Quota: 50, PromptTokens: 3, CompletionTokens: 2,
			ModelName: "m1", TokenName: "t1", Group: "vip", ChannelId: 3,
			CreatedAt: yesterdayStart + 200, Other: `{}`},
		{UserId: 1, Username: "alice", Type: model.LogTypeRefund, Quota: 20,
			ModelName: "m1", TokenName: "t1", Group: "vip", ChannelId: 3,
			CreatedAt: yesterdayStart + 300, Other: `{}`},
		// 今天与更早的行都不应进入昨天的汇总
		{UserId: 1, Username: "alice", Type: model.LogTypeConsume, Quota: 999, CreatedAt: todayStart + 10, Other: `{}`},
		{UserId: 1, Username: "alice", Type: model.LogTypeConsume, Quota: 888, CreatedAt: yesterdayStart - 10, Other: `{}`},
	}).Error)
	require.NoError(t, model.LOG_DB.Create(&model.Log{
		UserId: 1, Username: "alice", Type: model.LogTypeManage, Quota: 0,
		OperationType: &quotaOp, QuotaType: &rechargeType,
		RechargeInputAmount: &rechargeAmount, RechargeAfterRatioAmount: &rechargeAfterRatio,
		CreatedAt: yesterdayStart + 400, Other: `{}`},
	).Error)

	// 30 天前的旧汇总行：应在刷新后被清理
	require.NoError(t, model.LOG_DB.Exec(
		`INSERT INTO log_stats_daily (stat_date, user_id, username, channel_id, model_name, token_name, "group", type, account_id, log_count)
		 VALUES (?, 9, 'old', 0, '', '', '', 2, 0, 1)`,
		model.LogStatsDateLowerBound(todayStart-31*model.LogSecondsPerDay),
	).Error)

	runnerID := "runner-stats"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogStatsDailyRefresh, LogStatsDailyRefreshPayload{}, runnerID)
	runLogStatsDailyRefreshTaskWithAvailability(context.Background(), task, runnerID, func() bool { return true })

	reloaded, err := model.GetSystemTaskByTaskID(task.TaskID)
	require.NoError(t, err)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status)

	rows := loadTestLogStatsRows(t, yesterdayDate)
	require.Len(t, rows, 3, "昨天应聚合出 consume/refund/manage 三个维度组合")

	byType := map[int]testLogStatsRow{}
	for _, row := range rows {
		byType[row.Type] = row
	}
	consume, ok := byType[model.LogTypeConsume]
	require.True(t, ok)
	assert.Equal(t, int64(2), consume.LogCount)
	assert.Equal(t, int64(2), consume.RequestCount)
	assert.Equal(t, int64(150), consume.Quota)
	assert.Equal(t, int64(13), consume.PromptTokens)
	assert.Equal(t, int64(7), consume.CompletionTokens)
	assert.Equal(t, int64(7), consume.ClaudeCacheTokens)
	assert.Equal(t, int64(4), consume.CacheTokens)
	assert.Equal(t, int64(2), consume.CacheCreationTokens)

	refund, ok := byType[model.LogTypeRefund]
	require.True(t, ok)
	assert.Equal(t, int64(1), refund.LogCount)
	assert.Equal(t, int64(0), refund.RequestCount)
	assert.Equal(t, int64(-20), refund.Quota, "refund 记为负 quota（带符号净额）")

	manage, ok := byType[model.LogTypeManage]
	require.True(t, ok)
	assert.Equal(t, int64(1), manage.LogCount)
	assert.InDelta(t, 12.5, manage.RechargeAmount, 1e-6)
	assert.InDelta(t, 0.0, manage.CreditAmount, 1e-6)

	// 旧汇总行已删除
	var expired int64
	require.NoError(t, model.LOG_DB.Table(model.LogStatsDailyTableName).
		Where("user_id = ?", 9).Count(&expired).Error)
	assert.Equal(t, int64(0), expired, "stat_date < 今天-30 天的汇总行应被清理")

	// 幂等：再跑一次结果不变（不产生重复行）
	task2 := createAndClaimTaskForTest(t, model.SystemTaskTypeLogStatsDailyRefresh, LogStatsDailyRefreshPayload{}, "runner-stats-2")
	runLogStatsDailyRefreshTaskWithAvailability(context.Background(), task2, "runner-stats-2", func() bool { return true })
	rowsAgain := loadTestLogStatsRows(t, yesterdayDate)
	require.Len(t, rowsAgain, 3)
	assert.Equal(t, rows, rowsAgain)
}

// 回填：最近 N 个完整自然日逐日聚合，可重跑；超过 30 天的旧汇总在刷新末尾清理。
func TestLogStatsDailyBackfillCoversCompleteDaysOnly(t *testing.T) {
	truncate(t)
	seedLogStatsDailyTableForTest(t)

	now := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(now)
	dayMinus2 := todayStart - 2*model.LogSecondsPerDay
	dayMinus1 := todayStart - model.LogSecondsPerDay

	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{UserId: 7, Username: "bob", Type: model.LogTypeConsume, Quota: 11, CreatedAt: dayMinus2 + 60, Other: `{}`},
		{UserId: 7, Username: "bob", Type: model.LogTypeConsume, Quota: 22, CreatedAt: dayMinus1 + 60, Other: `{}`},
		{UserId: 7, Username: "bob", Type: model.LogTypeConsume, Quota: 33, CreatedAt: todayStart + 60, Other: `{}`},
	}).Error)

	processed, err := backfillLogStatsDailyWithAvailability(context.Background(), 2, nil, func() bool { return true })
	require.NoError(t, err)
	assert.Equal(t, 2, processed)

	day2Rows := loadTestLogStatsRows(t, model.LogStatsDateLowerBound(dayMinus2))
	require.Len(t, day2Rows, 1)
	assert.Equal(t, int64(11), day2Rows[0].Quota)
	day1Rows := loadTestLogStatsRows(t, model.LogStatsDateLowerBound(dayMinus1))
	require.Len(t, day1Rows, 1)
	assert.Equal(t, int64(22), day1Rows[0].Quota)
	todayRows := loadTestLogStatsRows(t, model.LogStatsDateLowerBound(todayStart))
	assert.Empty(t, todayRows, "今天不落汇总表")

	// 可重跑：重复回填结果一致
	processed, err = backfillLogStatsDailyWithAvailability(context.Background(), 2, nil, func() bool { return true })
	require.NoError(t, err)
	assert.Equal(t, 2, processed)
	assert.Len(t, loadTestLogStatsRows(t, model.LogStatsDateLowerBound(dayMinus2)), 1)
}

// 非 PG 日志库（默认 SQLite 测试库）：handler 以成功（跳过）结束，不访问不存在的 log_stats_daily；
// BackfillLogStatsDaily 同样拒绝执行。
func TestLogStatsDailyRefreshSkipsOnNonPostgresLogDatabase(t *testing.T) {
	truncate(t)

	runnerID := "runner-stats-skip"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogStatsDailyRefresh, LogStatsDailyRefreshPayload{BackfillDays: 30}, runnerID)
	runLogStatsDailyRefreshTask(context.Background(), task, runnerID)

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, "error=%s", reloaded.Error)
	result := LogStatsDailyResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	assert.True(t, result.Skipped)
	assert.Equal(t, 0, result.Days)

	processed, err := BackfillLogStatsDaily(context.Background(), 30, nil)
	assert.Error(t, err)
	assert.Equal(t, 0, processed)
}

// 每日触发器：
//   - 非 PG 不创建刷新任务；冷表开关关闭不创建清理任务；
//   - PG 下 01:00-01:10 建刷新任务（首次带 backfill_days=30 回填，之后只刷昨天），02:00-02:10 且开关开建清理任务；
//   - 当天只建一次、已有 pending 不重复建、结束后同日不再建。
//
// 触发器：refresh 当天未建过（无 pending/running 且当天未创建）时任意时间都可补建（不再限 01:00–01:10）；
// cleanup 仅在 02:00–06:00 窗口内且开关开启时补建；均靠 pending/running + 当天已建去重。
func TestDailyTriggerCreatesTasksOncePerDay(t *testing.T) {
	truncate(t)
	seedLogStatsDailyTableForTest(t)

	buildTime := func(hour, minute int) time.Time {
		return time.Date(2026, 12, 24, hour, minute, 0, 0, model.LogShanghaiLocation())
	}

	// 非 PG 日志库（测试库默认 SQLite）：汇总表仅 PG 使用，任意时间不创建刷新任务；清理任务也不创建
	runSystemTaskDailyTriggerPass(buildTime(0, 30))
	runSystemTaskDailyTriggerPass(buildTime(3, 0))
	assert.Equal(t, int64(0), countSystemTasks(t, model.SystemTaskTypeLogStatsDailyRefresh), "非 PG 不创建汇总刷新任务")
	assert.Equal(t, int64(0), countSystemTasks(t, model.SystemTaskTypeLogHotCleanup))

	// 模拟 PG 日志库（冷表开关仍关闭）
	prevMain, prevLog := common.MainDatabaseType(), common.LogDatabaseType()
	common.SetDatabaseTypes(prevMain, common.DatabaseTypePostgreSQL)
	common.OptionMapRWMutex.Lock()
	if common.OptionMap == nil {
		common.OptionMap = map[string]string{}
	}
	prevValue, had := common.OptionMap[model.OptionKeyLogArchiveReadEnabled]
	prevDeleteValue, hadDelete := common.OptionMap[model.OptionKeyLogHotDeleteEnabled]
	delete(common.OptionMap, model.OptionKeyLogArchiveReadEnabled)
	delete(common.OptionMap, model.OptionKeyLogHotDeleteEnabled)
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.SetDatabaseTypes(prevMain, prevLog)
		common.OptionMapRWMutex.Lock()
		if had {
			common.OptionMap[model.OptionKeyLogArchiveReadEnabled] = prevValue
		} else {
			delete(common.OptionMap, model.OptionKeyLogArchiveReadEnabled)
		}
		if hadDelete {
			common.OptionMap[model.OptionKeyLogHotDeleteEnabled] = prevDeleteValue
		} else {
			delete(common.OptionMap, model.OptionKeyLogHotDeleteEnabled)
		}
		common.OptionMapRWMutex.Unlock()
	})

	// 00:30（任意时间）：PG 下补建汇总刷新任务；首次运行 payload 带 backfill_days=30（初始 30 天回填）
	runSystemTaskDailyTriggerPass(buildTime(0, 30))
	assert.Equal(t, int64(1), countSystemTasks(t, model.SystemTaskTypeLogStatsDailyRefresh), "refresh 任意时间可补建")
	refreshTask, err := model.GetLatestSystemTask(model.SystemTaskTypeLogStatsDailyRefresh)
	require.NoError(t, err)
	require.NotNil(t, refreshTask)
	firstPayload := LogStatsDailyRefreshPayload{}
	require.NoError(t, refreshTask.DecodePayload(&firstPayload))
	assert.Equal(t, logStatsDailyBackfillDays, firstPayload.BackfillDays, "首次运行应触发最近 30 天回填")
	// 任务 CreatedAt 由真实时钟写入；显式回填为夹具当天 00:30，使「当天已建」判定不随真实日期漂移。
	require.NoError(t, model.DB.Model(&model.SystemTask{}).Where("id = ?", refreshTask.ID).Update("created_at", buildTime(0, 30).Unix()).Error)

	// 再次检查：已有 pending 任务，不重复建
	runSystemTaskDailyTriggerPass(buildTime(0, 31))
	assert.Equal(t, int64(1), countSystemTasks(t, model.SystemTaskTypeLogStatsDailyRefresh))
	// 03:00 窗口内：冷表开关关闭时不创建清理任务
	runSystemTaskDailyTriggerPass(buildTime(3, 0))
	assert.Equal(t, int64(0), countSystemTasks(t, model.SystemTaskTypeLogHotCleanup))

	// 打开冷表开关但仍未打开热表删除开关：03:00 窗口内不创建清理任务
	common.OptionMapRWMutex.Lock()
	common.OptionMap[model.OptionKeyLogArchiveReadEnabled] = "true"
	common.OptionMapRWMutex.Unlock()
	runSystemTaskDailyTriggerPass(buildTime(3, 0))
	assert.Equal(t, int64(0), countSystemTasks(t, model.SystemTaskTypeLogHotCleanup), "删除开关关闭时不创建清理任务")

	// 打开热表删除开关：03:00 创建清理任务（允许窗口 02:00–06:00 内）
	common.OptionMapRWMutex.Lock()
	common.OptionMap[model.OptionKeyLogHotDeleteEnabled] = "true"
	common.OptionMapRWMutex.Unlock()
	runSystemTaskDailyTriggerPass(buildTime(3, 0))
	assert.Equal(t, int64(1), countSystemTasks(t, model.SystemTaskTypeLogHotCleanup))
	cleanupLatest, err := model.GetLatestSystemTask(model.SystemTaskTypeLogHotCleanup)
	require.NoError(t, err)
	require.NotNil(t, cleanupLatest)
	require.NoError(t, model.DB.Model(&model.SystemTask{}).Where("id = ?", cleanupLatest.ID).Update("created_at", buildTime(3, 0).Unix()).Error)
	runSystemTaskDailyTriggerPass(buildTime(3, 1))
	assert.Equal(t, int64(1), countSystemTasks(t, model.SystemTaskTypeLogHotCleanup), "当天已建过，不再重复创建")

	// 当天任务已结束（succeeded）后，同日窗口内也不再重复创建
	_, claimed, err := model.ClaimSystemTask(cleanupLatest.ID, model.SystemTaskTypeLogHotCleanup, "runner-trigger", common.GetTimestamp()+60)
	require.NoError(t, err)
	require.True(t, claimed)
	require.NoError(t, model.FinishSystemTask(cleanupLatest.TaskID, "runner-trigger", model.SystemTaskStatusSucceeded, nil, ""))
	runSystemTaskDailyTriggerPass(buildTime(3, 2))
	assert.Equal(t, int64(1), countSystemTasks(t, model.SystemTaskTypeLogHotCleanup))

	// 次日（非首次运行）：结束当天刷新任务后，次日 00:05（任意时间）创建新的刷新任务，payload 不再带回填天数
	_, claimed, err = model.ClaimSystemTask(refreshTask.ID, model.SystemTaskTypeLogStatsDailyRefresh, "runner-trigger", common.GetTimestamp()+60)
	require.NoError(t, err)
	require.True(t, claimed)
	require.NoError(t, model.FinishSystemTask(refreshTask.TaskID, "runner-trigger", model.SystemTaskStatusSucceeded, nil, ""))
	// 完整回填成功后 handler 会写入水位；触发器测试直接模拟任务成功，因此手工补上，
	// 否则“是否首次回填”仍会按缺水位判定为 true。
	require.NoError(t, model.UpdateOption(logStatsDailyWatermarkKey,
		model.LogStatsDateLowerBound(model.LogTodayStartUnix(common.GetTimestamp())-model.LogSecondsPerDay)))
	runSystemTaskDailyTriggerPass(buildTime(0, 5).Add(24 * time.Hour))
	assert.Equal(t, int64(2), countSystemTasks(t, model.SystemTaskTypeLogStatsDailyRefresh))
	nextTask, err := model.GetLatestSystemTask(model.SystemTaskTypeLogStatsDailyRefresh)
	require.NoError(t, err)
	require.NotNil(t, nextTask)
	nextPayload := LogStatsDailyRefreshPayload{}
	require.NoError(t, nextTask.DecodePayload(&nextPayload))
	assert.Equal(t, 0, nextPayload.BackfillDays, "非首次运行只重刷最近几天，不再自动回填 30 天")
}

// cleanup 补建窗口边界：[02:00, 06:00) 上海时间；窗口外不建、窗口内可补建。
func TestDailyTriggerCleanupWindowBoundaries(t *testing.T) {
	setupPostgresLogWithArchive := func(t *testing.T) {
		t.Helper()
		truncate(t)
		prevMain, prevLog := common.MainDatabaseType(), common.LogDatabaseType()
		common.SetDatabaseTypes(prevMain, common.DatabaseTypePostgreSQL)
		common.OptionMapRWMutex.Lock()
		if common.OptionMap == nil {
			common.OptionMap = map[string]string{}
		}
		prevValue, had := common.OptionMap[model.OptionKeyLogArchiveReadEnabled]
		prevDeleteValue, hadDelete := common.OptionMap[model.OptionKeyLogHotDeleteEnabled]
		common.OptionMap[model.OptionKeyLogArchiveReadEnabled] = "true"
		common.OptionMap[model.OptionKeyLogHotDeleteEnabled] = "true"
		common.OptionMapRWMutex.Unlock()
		t.Cleanup(func() {
			common.SetDatabaseTypes(prevMain, prevLog)
			common.OptionMapRWMutex.Lock()
			if had {
				common.OptionMap[model.OptionKeyLogArchiveReadEnabled] = prevValue
			} else {
				delete(common.OptionMap, model.OptionKeyLogArchiveReadEnabled)
			}
			if hadDelete {
				common.OptionMap[model.OptionKeyLogHotDeleteEnabled] = prevDeleteValue
			} else {
				delete(common.OptionMap, model.OptionKeyLogHotDeleteEnabled)
			}
			common.OptionMapRWMutex.Unlock()
		})
	}
	build := func(hour, minute int) time.Time {
		return time.Date(2026, 12, 24, hour, minute, 0, 0, model.LogShanghaiLocation())
	}

	t.Run("01:59 窗口前不补建", func(t *testing.T) {
		setupPostgresLogWithArchive(t)
		runSystemTaskDailyTriggerPass(build(1, 59))
		assert.Equal(t, int64(0), countSystemTasks(t, model.SystemTaskTypeLogHotCleanup))
	})
	t.Run("02:00 窗口起点可补建", func(t *testing.T) {
		setupPostgresLogWithArchive(t)
		runSystemTaskDailyTriggerPass(build(2, 0))
		assert.Equal(t, int64(1), countSystemTasks(t, model.SystemTaskTypeLogHotCleanup))
	})
	t.Run("05:59 窗口内仍可补建", func(t *testing.T) {
		setupPostgresLogWithArchive(t)
		runSystemTaskDailyTriggerPass(build(5, 59))
		assert.Equal(t, int64(1), countSystemTasks(t, model.SystemTaskTypeLogHotCleanup))
	})
	t.Run("06:00 窗口结束后不补建", func(t *testing.T) {
		setupPostgresLogWithArchive(t)
		runSystemTaskDailyTriggerPass(build(6, 0))
		assert.Equal(t, int64(0), countSystemTasks(t, model.SystemTaskTypeLogHotCleanup))
	})
}

// 运维手动触发回填的入口：EnqueueLogStatsDailyBackfill 创建带 backfill_days 的任务并防重。
func TestEnqueueLogStatsDailyBackfillCreatesTaskAndDeduplicates(t *testing.T) {
	truncate(t)

	task, created, err := EnqueueLogStatsDailyBackfill(0)
	require.NoError(t, err)
	require.True(t, created)
	require.NotNil(t, task)
	payload := LogStatsDailyRefreshPayload{}
	require.NoError(t, task.DecodePayload(&payload))
	assert.Equal(t, logStatsDailyBackfillDays, payload.BackfillDays, "默认回填最近 30 个完整自然日")

	same, createdAgain, err := EnqueueLogStatsDailyBackfill(10)
	require.NoError(t, err)
	assert.False(t, createdAgain)
	require.NotNil(t, same)
	assert.Equal(t, task.TaskID, same.TaskID)

	// 超过上限按上限截断
	require.NoError(t, model.DB.Model(&model.SystemTask{}).Where("task_id = ?", task.TaskID).Updates(map[string]any{
		"status": model.SystemTaskStatusSucceeded, "active_key": nil,
	}).Error)
	capped, createdCapped, err := EnqueueLogStatsDailyBackfill(999)
	require.NoError(t, err)
	require.True(t, createdCapped)
	cappedPayload := LogStatsDailyRefreshPayload{}
	require.NoError(t, capped.DecodePayload(&cappedPayload))
	assert.Equal(t, logStatsDailyMaxBackfillDays, cappedPayload.BackfillDays)
}

// ---------------------------------------------------------------------------
// 每日热表清理任务（卡 A2）
// ---------------------------------------------------------------------------

func reloadTaskForTest(t *testing.T, taskID string) *model.SystemTask {
	t.Helper()
	task, err := model.GetSystemTaskByTaskID(taskID)
	require.NoError(t, err)
	require.NotNil(t, task)
	return task
}

func listLogIDsForTest(t *testing.T, table string) []int {
	t.Helper()
	var ids []int
	require.NoError(t, model.LOG_DB.Table(table).Order("id ASC").Pluck("id", &ids).Error)
	return ids
}

// 热表清理主流程：幂等写冷表（已存在不重复）→ 整日校验 → 分批删热表 → 收尾 VACUUM。
// 只处理 created_at < hotStart 的数据，热窗内一行不动。
func TestQueuedLegacyLogCleanupProtectsArchivedSnapshots(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)
	db := model.LOG_DB
	require.NoError(t, db.Create(&model.CreditLogSnapshot{LogId: 704, CreatedAt: 1}).Error)
	t.Cleanup(func() { db.Where("log_id = ?", 704).Delete(&model.CreditLogSnapshot{}) })
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogCleanup, LogCleanupPayload{TargetTimestamp: 100}, "queued")
	setPostgresArchiveRoutingForServiceTest(t, true)
	runLogCleanupTask(context.Background(), task, "queued")
	failed := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusFailed, failed.Status)
	assert.Contains(t, failed.Error, "禁止旧日志清理")
	var count int64
	require.NoError(t, db.Model(&model.CreditLogSnapshot{}).Where("log_id = ?", 704).Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

func TestLogHotCleanupDayIDRangeBoundsBatches(t *testing.T) {
	truncate(t)
	dayStart := model.LogTodayStartUnix(common.GetTimestamp()) - 3*model.LogSecondsPerDay
	dayEnd := dayStart + model.LogSecondsPerDay
	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{Id: 5, UserId: 1, Type: model.LogTypeConsume, Quota: 1, CreatedAt: dayStart - 1, Other: `{}`},
		{Id: 10, UserId: 1, Type: model.LogTypeConsume, Quota: 2, CreatedAt: dayStart + 10, Other: `{}`},
		{Id: 20, UserId: 1, Type: model.LogTypeConsume, Quota: 3, CreatedAt: dayStart + 20, Other: `{}`},
		{Id: 30, UserId: 1, Type: model.LogTypeConsume, Quota: 4, CreatedAt: dayStart + 30, Other: `{}`},
		{Id: 40, UserId: 1, Type: model.LogTypeConsume, Quota: 5, CreatedAt: dayEnd + 10, Other: `{}`},
	}).Error)

	minID, maxID, err := queryLogDayIDRange(context.Background(), dayStart, dayEnd)
	require.NoError(t, err)
	assert.Equal(t, int64(10), minID)
	assert.Equal(t, int64(30), maxID)

	ids, err := selectLogDayBatchIDs(context.Background(), dayStart, dayEnd, minID, maxID, 0, 2)
	require.NoError(t, err)
	assert.Equal(t, []int{10, 20}, ids)

	ids, err = selectLogDayBatchIDs(context.Background(), dayStart, dayEnd, minID, maxID, 20, 2)
	require.NoError(t, err)
	assert.Equal(t, []int{30}, ids)

	ids, err = selectLogDayBatchIDs(context.Background(), dayStart, dayEnd, minID, maxID, 30, 2)
	require.NoError(t, err)
	assert.Empty(t, ids)
}

func TestLogHotCleanupSnapshotRetention(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)
	now := model.LogTodayStartUnix(common.GetTimestamp()) + 3*3600
	cutoff := model.LogTodayStartUnix(now) - 90*model.LogSecondsPerDay
	db := model.LOG_DB
	require.NoError(t, db.Table(model.LogArchiveTableName).Create(&[]model.Log{
		{Id: 701, CreatedAt: cutoff - 1}, {Id: 702, CreatedAt: cutoff},
	}).Error)
	t.Cleanup(func() { db.Where("log_id IN ?", []int{701, 702, 703}).Delete(&model.CreditLogSnapshot{}) })
	require.NoError(t, db.Create(&[]model.CreditLogSnapshot{
		{LogId: 701, CreatedAt: cutoff - 1}, {LogId: 702, CreatedAt: cutoff}, {LogId: 703, CreatedAt: cutoff - 1},
	}).Error)
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeCreditSnapshotCleanup, CreditSnapshotCleanupPayload{}, "expire")
	runCreditSnapshotCleanupTaskWithClock(context.Background(), task, "expire", now, func() bool { return true })
	finished := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, finished.Status, finished.Error)
	var ids []int
	require.NoError(t, db.Model(&model.CreditLogSnapshot{}).Where("log_id IN ?", []int{701, 702, 703}).Order("log_id").Pluck("log_id", &ids).Error)
	assert.Equal(t, []int{702, 703}, ids)
	assert.Equal(t, []int{701, 702}, listLogIDsForTest(t, model.LogArchiveTableName))
	setPostgresArchiveRoutingForServiceTest(t, false)
	_, err := StartLogCleanupTask(now)
	require.ErrorContains(t, err, "禁止旧日志清理")
}

// 删除开关关闭时，log_hot_cleanup 直接跳过，不删除热表数据。
func TestLogHotCleanupSkipsWhenDeleteDisabled(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)
	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	now := todayStart + 3*3600
	dayA := hotStart - 3*model.LogSecondsPerDay
	require.NoError(t, model.LOG_DB.Create(&model.Log{
		Id: 801, UserId: 1, Type: model.LogTypeConsume, Quota: 10, CreatedAt: dayA + 100, Other: `{}`,
	}).Error)

	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{}, "delete-off")
	runLogHotCleanupWithOptions(context.Background(), task, "delete-off",
		func() int64 { return now }, func() bool { return true }, func() bool { return false }, nil)
	finished := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, finished.Status, finished.Error)
	assert.Equal(t, []int{801}, listLogIDsForTest(t, "logs"), "删除开关关闭时不删热表")
}

func TestLogHotCleanupCopiesVerifiesDeletesAndKeepsHotWindow(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	now := todayStart + 3*3600 // 03:00，在 06:00 截止前
	dayA := hotStart - 3*model.LogSecondsPerDay
	dayB := hotStart - 2*model.LogSecondsPerDay

	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{Id: 101, UserId: 1, Type: model.LogTypeConsume, Quota: 10, PromptTokens: 1, CompletionTokens: 2, ClaudeCacheTokens: 3, CreatedAt: dayA + 100, Other: `{}`},
		{Id: 102, UserId: 1, Type: model.LogTypeConsume, Quota: 20, CreatedAt: dayA + 200, Other: `{}`},
		{Id: 201, UserId: 1, Type: model.LogTypeConsume, Quota: 30, CreatedAt: dayB + 100, Other: `{}`},
		{Id: 301, UserId: 1, Type: model.LogTypeConsume, Quota: 40, CreatedAt: hotStart + 10, Other: `{}`},
	}).Error)
	// 业务方迁移任务已经写入的一天数据（同 id）：清理任务必须幂等、不重复插入
	require.NoError(t, model.LOG_DB.Table(model.LogArchiveTableName).Create(&model.Log{
		Id: 102, UserId: 1, Type: model.LogTypeConsume, Quota: 20, CreatedAt: dayA + 200, Other: `{}`,
	}).Error)

	vacuumCalls := 0
	vacuumFn := func(ctx context.Context) (string, error) {
		vacuumCalls++
		return "ok", nil
	}
	runnerID := "runner-cleanup"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID,
		func() int64 { return now }, func() bool { return true }, vacuumFn)

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, "error=%s", reloaded.Error)
	state := LogHotCleanupState{}
	require.NoError(t, reloaded.DecodeState(&state))
	assert.Equal(t, logHotCleanupPhaseDone, state.Phase)
	assert.False(t, state.Unfinished)
	assert.Equal(t, int64(2), state.VerifiedDays, "应逐日处理 dayA 和 dayB 两个自然日")

	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	assert.Equal(t, int64(3), result.DeletedRows)
	assert.Equal(t, "ok", result.Vacuum)
	assert.False(t, result.Unfinished)
	assert.Equal(t, 1, vacuumCalls)

	assert.Equal(t, []int{301}, listLogIDsForTest(t, "logs"), "只删除早于 hotStart 的行，热窗内数据保留")
	assert.Equal(t, []int{101, 102, 201}, listLogIDsForTest(t, model.LogArchiveTableName), "冷表幂等写入不重复")
}

// 整日校验不一致（冷表同日数据与热表不同）：立即失败，绝不删除热表任何数据，且不自动续跑。
func TestLogHotCleanupVerifyMismatchFailsWithoutDeleting(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	now := todayStart + 3*3600
	dayA := hotStart - 3*model.LogSecondsPerDay

	require.NoError(t, model.LOG_DB.Create(&model.Log{
		Id: 501, UserId: 1, Type: model.LogTypeConsume, Quota: 100, CreatedAt: dayA + 100, Other: `{}`,
	}).Error)
	// 冷表同 id 但 quota 不一致 → 整日校验失败
	require.NoError(t, model.LOG_DB.Table(model.LogArchiveTableName).Create(&model.Log{
		Id: 501, UserId: 1, Type: model.LogTypeConsume, Quota: 999, CreatedAt: dayA + 100, Other: `{}`,
	}).Error)

	vacuumCalls := 0
	runnerID := "runner-mismatch"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID,
		func() int64 { return now }, func() bool { return true }, func(context.Context) (string, error) {
			vacuumCalls++
			return "ok", nil
		})

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, reloaded.Error)
	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	require.Equal(t, 1, result.AbnormalDayCount)
	require.Len(t, result.AbnormalDays, 1)
	assert.Equal(t, model.LogStatsDateLowerBound(dayA), result.AbnormalDays[0].Date)
	assert.Contains(t, result.AbnormalDays[0].Reason, "verify mismatch")
	assert.Equal(t, []int{501}, listLogIDsForTest(t, "logs"), "异常日绝不删除热表数据")
	assert.Equal(t, 0, vacuumCalls)
	state := LogHotCleanupState{}
	require.NoError(t, reloaded.DecodeState(&state))
	assert.False(t, state.Unfinished)
}

// 整日校验加强（用户 2026-12-25 确认）：总数与汇总指标一致、但按 type 分组行数分布不同
// （热表 type=2 两行；冷表同 id 同 quota 但一行 type=6）→ 校验失败，绝不删除热表数据。
func TestLogHotCleanupVerifyTypeCountMismatchFailsWithoutDeleting(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	now := todayStart + 3*3600
	dayA := hotStart - 3*model.LogSecondsPerDay

	// 热表：id 701(type=2, quota=10)、id 702(type=2, quota=20)
	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{Id: 701, UserId: 1, Type: model.LogTypeConsume, Quota: 10, CreatedAt: dayA + 100, Other: `{}`},
		{Id: 702, UserId: 1, Type: model.LogTypeConsume, Quota: 20, CreatedAt: dayA + 200, Other: `{}`},
	}).Error)
	// 冷表同 id、同 quota（COUNT/SUM(quota)/SUM(id)/MIN/MAX(id) 全部一致），但 id 702 的 type 不同
	require.NoError(t, model.LOG_DB.Table(model.LogArchiveTableName).Create(&[]model.Log{
		{Id: 701, UserId: 1, Type: model.LogTypeConsume, Quota: 10, CreatedAt: dayA + 100, Other: `{}`},
		{Id: 702, UserId: 1, Type: model.LogTypeRefund, Quota: 20, CreatedAt: dayA + 200, Other: `{}`},
	}).Error)

	// 聚合指标本身一致，只有 type 分布不同
	hotStats, err := queryLogDayStats(context.Background(), "logs", dayA, dayA+model.LogSecondsPerDay)
	require.NoError(t, err)
	coldStats, err := queryLogDayStats(context.Background(), model.LogArchiveTableName, dayA, dayA+model.LogSecondsPerDay)
	require.NoError(t, err)
	require.Equal(t, hotStats, coldStats, "前置条件：聚合指标一致")

	hotTypes, err := queryLogDayTypeCounts(context.Background(), "logs", dayA, dayA+model.LogSecondsPerDay)
	require.NoError(t, err)
	coldTypes, err := queryLogDayTypeCounts(context.Background(), model.LogArchiveTableName, dayA, dayA+model.LogSecondsPerDay)
	require.NoError(t, err)
	assert.Equal(t, map[int]int64{model.LogTypeConsume: 2}, hotTypes)
	assert.Equal(t, map[int]int64{model.LogTypeConsume: 1, model.LogTypeRefund: 1}, coldTypes)
	assert.False(t, logDayTypeCountsEqual(hotTypes, coldTypes))
	// 缺失 type 视为 0：等价于逐 type 相等
	assert.True(t, logDayTypeCountsEqual(map[int]int64{2: 1}, map[int]int64{2: 1, 6: 0}))
	assert.False(t, logDayTypeCountsEqual(map[int]int64{2: 1}, map[int]int64{2: 1, 6: 1}))

	vacuumCalls := 0
	runnerID := "runner-type-mismatch"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID,
		func() int64 { return now }, func() bool { return true }, func(context.Context) (string, error) {
			vacuumCalls++
			return "ok", nil
		})

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, reloaded.Error)
	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	require.Equal(t, 1, result.AbnormalDayCount)
	require.Len(t, result.AbnormalDays, 1)
	assert.Equal(t, model.LogStatsDateLowerBound(dayA), result.AbnormalDays[0].Date)
	assert.Contains(t, result.AbnormalDays[0].Reason, "type count mismatch")
	assert.Equal(t, []int{701, 702}, listLogIDsForTest(t, "logs"), "type 分布不一致校验失败，绝不删除热表数据")
	assert.Equal(t, 0, vacuumCalls)
	state := LogHotCleanupState{}
	require.NoError(t, reloaded.DecodeState(&state))
	assert.False(t, state.Unfinished)
}

// type IS NULL 的历史行：按 type 分组统计不得把 NULL 直接扫描进 int 报错导致整日校验失败、
// 清理任务卡在该日；NULL 归 0（与「缺失 type 视为 0」口径一致），热表/冷表分布一致时正常清理。
func TestLogHotCleanupTreatsNullTypeAsZero(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	now := todayStart + 3*3600
	dayA := hotStart - 3*model.LogSecondsPerDay

	// GORM 结构无法插入 NULL，用 raw SQL 往热表/冷表各插一条 type IS NULL 和一条 type=0 的行
	seed := func(table string) {
		require.NoError(t, model.LOG_DB.Exec(
			"INSERT INTO "+table+" (id, user_id, type, quota, created_at, other) VALUES (?, 1, NULL, 10, ?, '{}')",
			801, dayA+100,
		).Error)
		require.NoError(t, model.LOG_DB.Exec(
			"INSERT INTO "+table+" (id, user_id, type, quota, created_at, other) VALUES (?, 1, 0, 20, ?, '{}')",
			802, dayA+200,
		).Error)
	}
	seed("logs")
	seed(model.LogArchiveTableName)

	hotTypes, err := queryLogDayTypeCounts(context.Background(), "logs", dayA, dayA+model.LogSecondsPerDay)
	require.NoError(t, err)
	coldTypes, err := queryLogDayTypeCounts(context.Background(), model.LogArchiveTableName, dayA, dayA+model.LogSecondsPerDay)
	require.NoError(t, err)
	assert.Equal(t, map[int]int64{0: 2}, hotTypes, "NULL 分组归 0 并与 type=0 合并计数")
	assert.Equal(t, hotTypes, coldTypes)
	assert.True(t, logDayTypeCountsEqual(hotTypes, coldTypes))

	vacuumCalls := 0
	runnerID := "runner-null-type"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID,
		func() int64 { return now }, func() bool { return true }, func(context.Context) (string, error) {
			vacuumCalls++
			return "ok", nil
		})

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, "error=%s", reloaded.Error)
	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	assert.Equal(t, int64(2), result.DeletedRows)
	assert.Equal(t, 1, vacuumCalls)
	assert.Empty(t, listLogIDsForTest(t, "logs"), "校验通过后热表该日数据已清理")
	assert.Equal(t, []int{801, 802}, listLogIDsForTest(t, model.LogArchiveTableName))
}

// 倒序清理遇到异常日跳过并继续处理更早日期；下一次任务重新校验异常日，修复后可正常删除。
func TestLogHotCleanupSkipsAbnormalDayAndContinuesOlder(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	now := todayStart + 3*3600
	dayOlder := hotStart - 3*model.LogSecondsPerDay
	dayNewer := hotStart - 2*model.LogSecondsPerDay

	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{Id: 1101, UserId: 1, Type: model.LogTypeConsume, Quota: 10, CreatedAt: dayOlder + 100, Other: `{}`},
		{Id: 1201, UserId: 1, Type: model.LogTypeConsume, Quota: 20, CreatedAt: dayNewer + 100, Other: `{}`},
	}).Error)
	require.NoError(t, model.LOG_DB.Table(model.LogArchiveTableName).Create(&[]model.Log{
		{Id: 1101, UserId: 1, Type: model.LogTypeConsume, Quota: 10, CreatedAt: dayOlder + 100, Other: `{}`},
		{Id: 1201, UserId: 1, Type: model.LogTypeConsume, Quota: 999, CreatedAt: dayNewer + 100, Other: `{}`},
	}).Error)

	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{}, "abnormal-continue")
	runLogHotCleanupWithClock(context.Background(), task, "abnormal-continue",
		func() int64 { return now }, func() bool { return true }, func(context.Context) (string, error) { return "ok", nil })
	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, reloaded.Error)
	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	require.Equal(t, 1, result.AbnormalDayCount)
	require.Len(t, result.AbnormalDays, 1)
	assert.Equal(t, model.LogStatsDateLowerBound(dayNewer), result.AbnormalDays[0].Date)
	assert.Equal(t, int64(1), result.VerifiedDays)
	assert.Equal(t, []int{1201}, listLogIDsForTest(t, "logs"), "异常日保留，较早的正常日已删除")
	assert.Equal(t, []int{1101, 1201}, listLogIDsForTest(t, model.LogArchiveTableName))

	// 修复异常日后，下一次任务重新校验该日并完成删除。
	require.NoError(t, model.LOG_DB.Table(model.LogArchiveTableName).Where("id = ?", 1201).Update("quota", 20).Error)
	task2 := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{}, "abnormal-retry")
	runLogHotCleanupWithClock(context.Background(), task2, "abnormal-retry",
		func() int64 { return now }, func() bool { return true }, func(context.Context) (string, error) { return "ok", nil })
	reloaded2 := reloadTaskForTest(t, task2.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded2.Status, reloaded2.Error)
	result2 := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded2.Result, &result2))
	assert.Equal(t, 0, result2.AbnormalDayCount)
	assert.Empty(t, listLogIDsForTest(t, "logs"))
}

// 冷表路由开关关闭：任务直接以成功（跳过）结束，不做任何复制 / 删除。
func TestLogHotCleanupSkipsWhenArchiveDisabled(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	now := todayStart + 3*3600
	require.NoError(t, model.LOG_DB.Create(&model.Log{
		Id: 601, UserId: 1, Type: model.LogTypeConsume, Quota: 5, CreatedAt: hotStart - 3*model.LogSecondsPerDay, Other: `{}`,
	}).Error)

	runnerID := "runner-disabled"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID,
		func() int64 { return now }, func() bool { return false }, func(context.Context) (string, error) {
			t.Fatal("开关关闭时不应执行 VACUUM")
			return "", nil
		})

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status)
	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	assert.True(t, result.Skipped)
	assert.Equal(t, []int{601}, listLogIDsForTest(t, "logs"))
	assert.Empty(t, listLogIDsForTest(t, model.LogArchiveTableName))
}

// 06:00 到点：保存断点（unfinished=true）、任务以成功（标记未完成）结束；次日新任务从断点续跑。
func TestLogHotCleanupStopsAtDeadlineAndResumesNextRun(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	dayA := hotStart - 3*model.LogSecondsPerDay
	dayB := hotStart - 2*model.LogSecondsPerDay

	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{Id: 701, UserId: 1, Type: model.LogTypeConsume, Quota: 1, CreatedAt: dayA + 100, Other: `{}`},
		{Id: 702, UserId: 1, Type: model.LogTypeConsume, Quota: 2, CreatedAt: dayA + 200, Other: `{}`},
		{Id: 703, UserId: 1, Type: model.LogTypeConsume, Quota: 3, CreatedAt: dayB + 100, Other: `{}`},
		{Id: 704, UserId: 1, Type: model.LogTypeConsume, Quota: 4, CreatedAt: hotStart + 10, Other: `{}`},
	}).Error)

	vacuumCalls := 0
	vacuumFn := func(ctx context.Context) (string, error) {
		vacuumCalls++
		return "ok", nil
	}

	// 第一次：06:00 整，不允许再取新批次
	deadlineNow := todayStart + logHotCleanupDeadlineHour*3600
	runnerID := "runner-deadline"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID,
		func() int64 { return deadlineNow }, func() bool { return true }, vacuumFn)

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, "error=%s", reloaded.Error)
	firstState := LogHotCleanupState{}
	require.NoError(t, reloaded.DecodeState(&firstState))
	assert.True(t, firstState.Unfinished)
	assert.Equal(t, dayB, firstState.DayStart, "倒序断点停在最新待处理自然日")
	assert.Equal(t, 4, len(listLogIDsForTest(t, "logs")), "06:00 后不取新批次，不删除")
	assert.Equal(t, 0, vacuumCalls)

	// 次日新任务：state 为空，读取最近一个 unfinished 任务的断点续跑
	nextNow := todayStart + 3*3600
	runnerID2 := "runner-resume"
	task2 := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, runnerID2)
	runLogHotCleanupWithClock(context.Background(), task2, runnerID2,
		func() int64 { return nextNow }, func() bool { return true }, vacuumFn)

	reloaded2 := reloadTaskForTest(t, task2.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded2.Status, "error=%s", reloaded2.Error)
	secondState := LogHotCleanupState{}
	require.NoError(t, reloaded2.DecodeState(&secondState))
	assert.Equal(t, logHotCleanupPhaseDone, secondState.Phase)
	assert.False(t, secondState.Unfinished)
	assert.Equal(t, int64(2), secondState.VerifiedDays)
	assert.Equal(t, []int{704}, listLogIDsForTest(t, "logs"), "续跑处理掉所有早于热窗的数据")
	assert.Equal(t, []int{701, 702, 703}, listLogIDsForTest(t, model.LogArchiveTableName))
	assert.Equal(t, 1, vacuumCalls, "续跑完成后执行 VACUUM")
}

// 续跑任务自身中途失败（删了部分批次后报错）→ 下一个任务必须从它的断点继续，
// 不能退回最早日对已部分删除的日期重做整日校验（否则热表只剩部分行、冷表全天，校验必失败卡死）。
func TestLogHotCleanupResumesAfterResumedTaskFailsMidway(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	dayA := hotStart - 3*model.LogSecondsPerDay

	// 2001 行：按 2000/批分两批，第一批删除成功后第二批失败，构造「已部分删除的日期」
	rows := make([]model.Log, 0, 2001)
	for i := 0; i < 2001; i++ {
		rows = append(rows, model.Log{Id: 1000 + i, UserId: 1, Type: model.LogTypeConsume, Quota: 1,
			CreatedAt: dayA + int64(i), Other: `{}`})
	}
	for start := 0; start < len(rows); start += 200 {
		end := start + 200
		if end > len(rows) {
			end = len(rows)
		}
		chunk := rows[start:end]
		require.NoError(t, model.LOG_DB.Create(&chunk).Error)
	}

	vacuumCalls := 0
	vacuumFn := func(ctx context.Context) (string, error) {
		vacuumCalls++
		return "ok", nil
	}

	// Task1：06:00 停批，停在 dayA（未校验）
	deadlineNow := todayStart + logHotCleanupDeadlineHour*3600
	task1 := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, "runner-1")
	runLogHotCleanupWithClock(context.Background(), task1, "runner-1",
		func() int64 { return deadlineNow }, func() bool { return true }, vacuumFn)
	reloaded1 := reloadTaskForTest(t, task1.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded1.Status, "error=%s", reloaded1.Error)
	state1 := LogHotCleanupState{}
	require.NoError(t, reloaded1.DecodeState(&state1))
	require.True(t, state1.Unfinished)
	require.Equal(t, dayA, state1.DayStart)

	// Task2：续跑时第一批（id 1000..2999）删除成功，第二批（id 3000）被触发器打断 → 任务失败
	require.NoError(t, model.LOG_DB.Exec(
		`CREATE TRIGGER fail_delete_last BEFORE DELETE ON logs WHEN old.id = 3000 BEGIN SELECT RAISE(ABORT, 'boom'); END`,
	).Error)
	midNow := todayStart + 3*3600
	task2 := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, "runner-2")
	runLogHotCleanupWithClock(context.Background(), task2, "runner-2",
		func() int64 { return midNow }, func() bool { return true }, vacuumFn)
	reloaded2 := reloadTaskForTest(t, task2.TaskID)
	require.Equal(t, model.SystemTaskStatusFailed, reloaded2.Status)
	state2 := LogHotCleanupState{}
	require.NoError(t, reloaded2.DecodeState(&state2))
	assert.True(t, state2.Unfinished, "续跑任务运行中失败后仍须保留 unfinished=true 断点")
	assert.True(t, state2.VerifyPassed, "整日校验已通过并落盘")
	assert.Equal(t, int64(2999), state2.DeleteCursorID, "断点记录已删到的 id")
	assert.Equal(t, []int{3000}, listLogIDsForTest(t, "logs"), "第一批已删除，只剩最后一行")
	require.NoError(t, model.LOG_DB.Exec("DROP TRIGGER IF EXISTS fail_delete_last").Error)

	// Task3：从 Task2 的断点继续（跳过已通过的整日校验），删掉剩余行并完成
	task3 := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, "runner-3")
	runLogHotCleanupWithClock(context.Background(), task3, "runner-3",
		func() int64 { return midNow }, func() bool { return true }, vacuumFn)
	reloaded3 := reloadTaskForTest(t, task3.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded3.Status, "error=%s", reloaded3.Error)
	state3 := LogHotCleanupState{}
	require.NoError(t, reloaded3.DecodeState(&state3))
	assert.Equal(t, logHotCleanupPhaseDone, state3.Phase)
	assert.False(t, state3.Unfinished)
	assert.Equal(t, int64(1), state3.VerifiedDays, "已部分删除的日期不再重做整日校验")
	assert.Empty(t, listLogIDsForTest(t, "logs"))
	assert.Len(t, listLogIDsForTest(t, model.LogArchiveTableName), 2001)
	assert.Equal(t, 1, vacuumCalls)
}

// VACUUM 失败不阻塞数据清理结论（记录结果即可）。
func TestLogHotCleanupVacuumFailureDoesNotFailTask(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	now := todayStart + 3*3600

	require.NoError(t, model.LOG_DB.Create(&model.Log{
		Id: 801, UserId: 1, Type: model.LogTypeConsume, Quota: 1, CreatedAt: hotStart - 3*model.LogSecondsPerDay, Other: `{}`,
	}).Error)

	runnerID := "runner-vacuum-fail"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID,
		func() int64 { return now }, func() bool { return true }, func(context.Context) (string, error) {
			return "failed", errors.New("vacuum boom")
		})

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status)
	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	assert.Equal(t, "failed", result.Vacuum)
	assert.Empty(t, listLogIDsForTest(t, "logs"))
	assert.Equal(t, []int{801}, listLogIDsForTest(t, model.LogArchiveTableName))
}

// D-T2-01：断点续跑期间新增了更早的过期日数据，恢复后必须继续处理更早的日期直到没有更早数据。
func TestLogHotCleanupResumeAlsoCleansNewlyAddedOlderDay(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	dayA := hotStart - 3*model.LogSecondsPerDay
	dayOlder := hotStart - 6*model.LogSecondsPerDay

	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{Id: 1, UserId: 1, Type: model.LogTypeConsume, Quota: 1, CreatedAt: dayA + 100, Other: `{}`},
		{Id: 2, UserId: 1, Type: model.LogTypeConsume, Quota: 2, CreatedAt: dayA + 200, Other: `{}`},
		{Id: 3, UserId: 1, Type: model.LogTypeConsume, Quota: 3, CreatedAt: hotStart + 10, Other: `{}`},
	}).Error)

	vacuumCalls := 0
	vacuumFn := func(ctx context.Context) (string, error) {
		vacuumCalls++
		return "ok", nil
	}

	// Task1：06:00 停批，停在 dayA
	deadlineNow := todayStart + logHotCleanupDeadlineHour*3600
	task1 := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, "runner-1")
	runLogHotCleanupWithClock(context.Background(), task1, "runner-1",
		func() int64 { return deadlineNow }, func() bool { return true }, vacuumFn)
	reloaded1 := reloadTaskForTest(t, task1.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded1.Status, "error=%s", reloaded1.Error)
	state1 := LogHotCleanupState{}
	require.NoError(t, reloaded1.DecodeState(&state1))
	require.True(t, state1.Unfinished)

	// 中断期间新增一个比 dayA 更早的过期日数据
	require.NoError(t, model.LOG_DB.Create(&model.Log{
		Id: 9, UserId: 1, Type: model.LogTypeConsume, Quota: 9, CreatedAt: dayOlder + 50, Other: `{}`,
	}).Error)

	// Task2：恢复后必须把 dayOlder 与 dayA 都清理掉，直到没有更早数据
	nextNow := todayStart + 3*3600
	task2 := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, "runner-2")
	runLogHotCleanupWithClock(context.Background(), task2, "runner-2",
		func() int64 { return nextNow }, func() bool { return true }, vacuumFn)
	reloaded2 := reloadTaskForTest(t, task2.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded2.Status, "error=%s", reloaded2.Error)
	state2 := LogHotCleanupState{}
	require.NoError(t, reloaded2.DecodeState(&state2))
	assert.Equal(t, logHotCleanupPhaseDone, state2.Phase)
	assert.False(t, state2.Unfinished)
	assert.Equal(t, int64(2), state2.VerifiedDays, "应处理 dayOlder 与 dayA 两个自然日")

	assert.Equal(t, []int{3}, listLogIDsForTest(t, "logs"), "更早过期日也必须被清理，只留热窗内数据")
	assert.Equal(t, []int{1, 2, 9}, listLogIDsForTest(t, model.LogArchiveTableName))
	assert.Equal(t, 1, vacuumCalls)
}

// D-T2-03：运行中关闭冷表开关后立即停止并保存断点，不再 DELETE，也不执行 VACUUM。
func TestLogHotCleanupStopsWhenArchiveDisabledMidRun(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	now := todayStart + 3*3600
	dayA := hotStart - 3*model.LogSecondsPerDay

	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{Id: 1, UserId: 1, Type: model.LogTypeConsume, Quota: 1, CreatedAt: dayA + 100, Other: `{}`},
		{Id: 2, UserId: 1, Type: model.LogTypeConsume, Quota: 2, CreatedAt: dayA + 200, Other: `{}`},
		{Id: 3, UserId: 1, Type: model.LogTypeConsume, Quota: 3, CreatedAt: hotStart + 10, Other: `{}`},
	}).Error)

	vacuumCalls := 0
	vacuumFn := func(ctx context.Context) (string, error) {
		vacuumCalls++
		return "ok", nil
	}
	// 前两次检查（handler 启动 + 循环顶部）开关仍开；整日校验通过后、删除批次前关闭开关
	calls := 0
	available := func() bool {
		calls++
		return calls <= 2
	}

	runnerID := "runner-toggle-off"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID,
		func() int64 { return now }, available, vacuumFn)

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, "error=%s", reloaded.Error)
	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	assert.True(t, result.Unfinished, "开关关闭后以未完成断点结束")
	assert.Equal(t, 0, vacuumCalls, "开关关闭后不执行 VACUUM")
	assert.Equal(t, []int{1, 2, 3}, listLogIDsForTest(t, "logs"), "开关关闭后不再删除热表数据")

	state := LogHotCleanupState{}
	require.NoError(t, reloaded.DecodeState(&state))
	assert.True(t, state.Unfinished, "断点已保存，开关恢复后可续跑")
	assert.Equal(t, dayA, state.DayStart)
	assert.True(t, state.VerifyPassed, "整日校验已通过并保存断点")
	assert.Equal(t, int64(0), state.DeleteCursorID)
}

// D-T2-04：SQLite 分支的 cache token 提取带 json_valid 保护，other 为非 JSON 时不报错、按 0 计。
func TestLogStatsDailyToleratesMalformedOtherJSON(t *testing.T) {
	truncate(t)
	seedLogStatsDailyTableForTest(t)

	now := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(now)
	yesterdayStart := todayStart - model.LogSecondsPerDay
	yesterdayDate := model.LogStatsDateLowerBound(yesterdayStart)

	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{UserId: 1, Username: "alice", Type: model.LogTypeConsume, Quota: 5, PromptTokens: 2, CompletionTokens: 1,
			CreatedAt: yesterdayStart + 100, Other: `not-json`},
		{UserId: 1, Username: "alice", Type: model.LogTypeConsume, Quota: 6, PromptTokens: 1, CompletionTokens: 1,
			CreatedAt: yesterdayStart + 200, Other: `{"cache_tokens":3}`},
	}).Error)

	runnerID := "runner-malformed-json"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogStatsDailyRefresh, LogStatsDailyRefreshPayload{}, runnerID)
	runLogStatsDailyRefreshTaskWithAvailability(context.Background(), task, runnerID, func() bool { return true })

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, "error=%s", reloaded.Error)

	rows := loadTestLogStatsRows(t, yesterdayDate)
	require.Len(t, rows, 1)
	assert.Equal(t, int64(2), rows[0].LogCount)
	assert.Equal(t, int64(11), rows[0].Quota)
	assert.Equal(t, int64(3), rows[0].CacheTokens, "合法 JSON 的 cache_tokens 正常提取，非法 JSON 按 0 计")
	assert.Equal(t, int64(0), rows[0].CacheCreationTokens)
}

// 汇总回填覆盖整个 30 天汇总保留窗，包含早于热窗起点的最老一天（今天 - 30 天）。
func TestLogStatsDailyBackfillCoversColdBoundaryDay(t *testing.T) {
	truncate(t)
	seedLogStatsDailyTableForTest(t)

	now := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(now)
	hotStart := model.LogHotStartUnix(now)
	beforeHot := todayStart - 30*model.LogSecondsPerDay // hotStart 前一天，属于清理范围
	require.Less(t, beforeHot, hotStart)

	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{UserId: 9, Username: "u", Type: model.LogTypeConsume, Quota: 50, CreatedAt: beforeHot + 60, Other: `{}`},
		{UserId: 9, Username: "u", Type: model.LogTypeConsume, Quota: 70, CreatedAt: hotStart + 60, Other: `{}`},
	}).Error)

	processed, err := backfillLogStatsDailyWithAvailability(context.Background(), 30, nil, func() bool { return true })
	require.NoError(t, err)
	assert.Equal(t, 30, processed, "30 天回填包含 todayStart-30 天")
	boundaryRows := loadTestLogStatsRows(t, model.LogStatsDateLowerBound(beforeHot))
	require.Len(t, boundaryRows, 1)
	assert.Equal(t, int64(50), boundaryRows[0].Quota, "最老一天在热表仍存在时必须回填，不能跳过")
	rows := loadTestLogStatsRows(t, model.LogStatsDateLowerBound(hotStart))
	require.Len(t, rows, 1)
	assert.Equal(t, int64(70), rows[0].Quota)
}

// 拷贝冷表过程中到达 06:00 截止：停止取新批次、保存断点、不删除热表、不 VACUUM。
func TestLogHotCleanupStopsCopyAtDeadlineAndSavesCheckpoint(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	dayA := hotStart - 3*model.LogSecondsPerDay
	midNow := todayStart + 3*3600
	deadlineNow := todayStart + logHotCleanupDeadlineHour*3600

	// 2001 行：按 2000/批分两批拷贝，第一批拷完后到达 06:00
	rows := make([]model.Log, 0, 2001)
	for i := 0; i < 2001; i++ {
		rows = append(rows, model.Log{Id: 3000 + i, UserId: 1, Type: model.LogTypeConsume, Quota: 1,
			CreatedAt: dayA + int64(i), Other: `{}`})
	}
	for start := 0; start < len(rows); start += 200 {
		end := start + 200
		if end > len(rows) {
			end = len(rows)
		}
		chunk := rows[start:end]
		require.NoError(t, model.LOG_DB.Create(&chunk).Error)
	}

	calls := 0
	nowFn := func() int64 {
		calls++
		if calls <= 2 { // 外层循环顶部 + 第一批拷贝前
			return midNow
		}
		return deadlineNow
	}
	vacuumCalls := 0
	runnerID := "runner-copy-deadline"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID, nowFn, func() bool { return true },
		func(context.Context) (string, error) {
			vacuumCalls++
			return "ok", nil
		})

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, "error=%s", reloaded.Error)
	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	assert.True(t, result.Unfinished, "拷贝到 06:00 以未完成断点结束")
	assert.Equal(t, 0, vacuumCalls, "未完成不执行 VACUUM")
	assert.Len(t, listLogIDsForTest(t, "logs"), 2001, "拷贝阶段不删除热表数据")
	assert.Len(t, listLogIDsForTest(t, model.LogArchiveTableName), 2000, "已拷贝的第一批保留，第二批到点未拷")

	state := LogHotCleanupState{}
	require.NoError(t, reloaded.DecodeState(&state))
	assert.True(t, state.Unfinished)
	assert.False(t, state.VerifyPassed)
	assert.Equal(t, dayA, state.DayStart)
}

// A1：汇总唯一键改为 (stat_date, dims_hash)。维度摘要为归一后维度值的 sha256 hex(64)；
// 同维度重跑按 (stat_date, dims_hash) 覆盖更新不重复；只有 username 不同的维度各自成行。
func TestLogStatsDailyDimsHashKeyedUpsert(t *testing.T) {
	truncate(t)
	seedLogStatsDailyTableForTest(t)

	now := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(now)
	yesterdayStart := todayStart - model.LogSecondsPerDay
	yesterdayDate := model.LogStatsDateLowerBound(yesterdayStart)

	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{UserId: 1, Username: "u1", Type: model.LogTypeConsume, Quota: 10, CreatedAt: yesterdayStart + 100, Other: `{}`},
		{UserId: 1, Username: "u2", Type: model.LogTypeConsume, Quota: 20, CreatedAt: yesterdayStart + 200, Other: `{}`},
	}).Error)

	type hashRow struct {
		Username string `gorm:"column:username"`
		DimsHash string `gorm:"column:dims_hash"`
		Quota    int64  `gorm:"column:quota"`
	}
	loadRows := func() []hashRow {
		var rows []hashRow
		require.NoError(t, model.LOG_DB.Table(model.LogStatsDailyTableName).
			Select("username, dims_hash, quota").
			Where("stat_date = ?", yesterdayDate).
			Order("username ASC").
			Scan(&rows).Error)
		return rows
	}

	require.NoError(t, refreshLogStatsDailyForDay(context.Background(), yesterdayStart))
	rows := loadRows()
	require.Len(t, rows, 2)
	assert.Len(t, rows[0].DimsHash, 64, "dims_hash 为 sha256 hex")
	assert.Len(t, rows[1].DimsHash, 64)
	assert.NotEqual(t, rows[0].DimsHash, rows[1].DimsHash, "只有 username 不同的维度摘要应不同")
	assert.Equal(t, int64(10), rows[0].Quota)
	assert.Equal(t, int64(20), rows[1].Quota)
	firstU1Hash := rows[0].DimsHash

	// 重跑幂等：行数不变、dims_hash 稳定
	require.NoError(t, refreshLogStatsDailyForDay(context.Background(), yesterdayStart))
	rows = loadRows()
	require.Len(t, rows, 2)
	assert.Equal(t, firstU1Hash, rows[0].DimsHash)

	// 同维度新增日志后重跑：按 (stat_date, dims_hash) 覆盖更新，仍 2 行
	require.NoError(t, model.LOG_DB.Create(&model.Log{
		UserId: 1, Username: "u1", Type: model.LogTypeConsume, Quota: 5, CreatedAt: yesterdayStart + 300, Other: `{}`,
	}).Error)
	require.NoError(t, refreshLogStatsDailyForDay(context.Background(), yesterdayStart))
	rows = loadRows()
	require.Len(t, rows, 2)
	assert.Equal(t, int64(15), rows[0].Quota)
}

// A1：聚合行数超过 upsert 批大小（200）时分批写入，全部维度组合都落库。
func TestLogStatsDailyUpsertBatchesBeyondBatchSize(t *testing.T) {
	truncate(t)
	seedLogStatsDailyTableForTest(t)

	now := common.GetTimestamp()
	yesterdayStart := model.LogTodayStartUnix(now) - model.LogSecondsPerDay
	total := logStatsDailyUpsertBatchSize + 50
	rows := make([]model.Log, 0, total)
	for i := 0; i < total; i++ {
		rows = append(rows, model.Log{UserId: i + 1, Username: fmt.Sprintf("u%d", i), Type: model.LogTypeConsume,
			Quota: 1, CreatedAt: yesterdayStart + int64(i), Other: `{}`})
	}
	for start := 0; start < len(rows); start += 50 {
		end := min(start+50, len(rows))
		chunk := rows[start:end]
		require.NoError(t, model.LOG_DB.Create(&chunk).Error)
	}

	require.NoError(t, refreshLogStatsDailyForDay(context.Background(), yesterdayStart))
	var count int64
	require.NoError(t, model.LOG_DB.Table(model.LogStatsDailyTableName).
		Where("stat_date = ?", model.LogStatsDateLowerBound(yesterdayStart)).Count(&count).Error)
	assert.Equal(t, int64(total), count)
}

// A1：refresh 任务默认重刷最近 3 个已完成自然日（不只昨天），补偿迟到写入。
func TestLogStatsDailyRefreshRewritesRecentDays(t *testing.T) {
	truncate(t)
	seedLogStatsDailyTableForTest(t)

	now := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(now)
	day2 := todayStart - 2*model.LogSecondsPerDay
	day3 := todayStart - 3*model.LogSecondsPerDay

	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{UserId: 1, Username: "u", Type: model.LogTypeConsume, Quota: 11, CreatedAt: day2 + 100, Other: `{}`},
		{UserId: 1, Username: "u", Type: model.LogTypeConsume, Quota: 22, CreatedAt: day3 + 100, Other: `{}`},
	}).Error)

	runnerID := "runner-stats-recent"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogStatsDailyRefresh, LogStatsDailyRefreshPayload{}, runnerID)
	runLogStatsDailyRefreshTaskWithAvailability(context.Background(), task, runnerID, func() bool { return true })

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, "error=%s", reloaded.Error)
	result := LogStatsDailyResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	assert.Equal(t, logStatsDailyRefreshDays, result.Days, "默认重算最近 3 个已完成自然日")

	day2Rows := loadTestLogStatsRows(t, model.LogStatsDateLowerBound(day2))
	require.Len(t, day2Rows, 1)
	assert.Equal(t, int64(11), day2Rows[0].Quota)
	day3Rows := loadTestLogStatsRows(t, model.LogStatsDateLowerBound(day3))
	require.Len(t, day3Rows, 1)
	assert.Equal(t, int64(22), day3Rows[0].Quota)
}

// A3：06:00 到点前已删除过部分批次 → 停止取新批次后照样执行 VACUUM（未完成也跑），剩余次日续跑。
func TestLogHotCleanupRunsVacuumWhenDeadlineStopsAfterDeletions(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	dayA := hotStart - 3*model.LogSecondsPerDay
	midNow := todayStart + 3*3600
	deadlineNow := todayStart + logHotCleanupDeadlineHour*3600

	// 2001 行：拷贝 2 批（2000 + 1），删除第 1 批（2000）后到 06:00
	totalRows := 2001
	rows := make([]model.Log, 0, totalRows)
	for i := 0; i < totalRows; i++ {
		rows = append(rows, model.Log{Id: 5000 + i, UserId: 1, Type: model.LogTypeConsume, Quota: 1,
			CreatedAt: dayA + int64(i), Other: `{}`})
	}
	for start := 0; start < len(rows); start += 200 {
		end := start + 200
		if end > len(rows) {
			end = len(rows)
		}
		chunk := rows[start:end]
		require.NoError(t, model.LOG_DB.Create(&chunk).Error)
	}

	// 调用序列：1 外层循环顶部；2/3/4 拷贝两批+结束检查；5 删除第 1 批前；6 第 2 批前 → 到点
	calls := 0
	nowFn := func() int64 {
		calls++
		if calls <= 5 {
			return midNow
		}
		return deadlineNow
	}
	vacuumCalls := 0
	runnerID := "runner-deadline-vacuum"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID, nowFn, func() bool { return true },
		func(context.Context) (string, error) {
			vacuumCalls++
			return "ok", nil
		})

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, "error=%s", reloaded.Error)
	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	assert.True(t, result.Unfinished, "06:00 到点未清完，以未完成断点结束")
	assert.Contains(t, result.Reason, "落后", "确有剩余过期行到 06:00 仍写落后告警")
	assert.Equal(t, logHotCleanupLagReasonDeadline, reloaded.Error, "到点未清完任务 error 写告警")
	assert.Equal(t, "ok", result.Vacuum, "已删除过数据，未清完也照样执行 VACUUM")
	assert.Equal(t, 1, vacuumCalls)
	assert.Len(t, listLogIDsForTest(t, "logs"), 1, "第 1 批已删，剩余 1 行次日续跑")
	assert.Len(t, listLogIDsForTest(t, model.LogArchiveTableName), totalRows)

	state := LogHotCleanupState{}
	require.NoError(t, reloaded.DecodeState(&state))
	assert.True(t, state.Unfinished)
	assert.Equal(t, int64(2000), state.DeletedRows)
}

// D-OPT-01（回归）：维度摘要按 len:value 长度前缀编码后再哈希，相邻文本维度含 U+001F 时
// 两组不同元组摘要互异：不会在 PG 触发 ON CONFLICT 同行二次更新，也不会在 SQLite 合并成一行丢指标。
func TestLogStatsDailyDimsHashNoSeparatorCollision(t *testing.T) {
	truncate(t)
	seedLogStatsDailyTableForTest(t)

	now := common.GetTimestamp()
	yesterdayStart := model.LogTodayStartUnix(now) - model.LogSecondsPerDay
	yesterdayDate := model.LogStatsDateLowerBound(yesterdayStart)

	// 旧实现（直接拼接 0x1f）下这两组维度拼接结果相同：model_name + 0x1f + token_name
	//   A: "m\u001ft" + "x" 与 B: "m" + "t\u001fx"
	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{UserId: 1, Username: "u", ChannelId: 1, ModelName: "m\u001ft", TokenName: "x", Type: model.LogTypeConsume,
			Quota: 10, CreatedAt: yesterdayStart + 100, Other: `{}`},
		{UserId: 1, Username: "u", ChannelId: 1, ModelName: "m", TokenName: "t\u001fx", Type: model.LogTypeConsume,
			Quota: 20, CreatedAt: yesterdayStart + 200, Other: `{}`},
	}).Error)

	rowA := logStatsDailyAggregateRow{UserId: 1, Username: "u", ChannelId: 1, ModelName: "m\u001ft", TokenName: "x", Type: model.LogTypeConsume}
	rowB := logStatsDailyAggregateRow{UserId: 1, Username: "u", ChannelId: 1, ModelName: "m", TokenName: "t\u001fx", Type: model.LogTypeConsume}
	assert.NotEqual(t, logStatsDailyDimsHash(&rowA), logStatsDailyDimsHash(&rowB), "含 U+001F 的不同元组摘要必须互异")

	require.NoError(t, refreshLogStatsDailyForDay(context.Background(), yesterdayStart))
	var rows []struct {
		ModelName string `gorm:"column:model_name"`
		TokenName string `gorm:"column:token_name"`
		DimsHash  string `gorm:"column:dims_hash"`
		Quota     int64  `gorm:"column:quota"`
	}
	require.NoError(t, model.LOG_DB.Table(model.LogStatsDailyTableName).
		Select("model_name, token_name, dims_hash, quota").
		Where("stat_date = ?", yesterdayDate).
		Order("quota ASC").
		Scan(&rows).Error)
	require.Len(t, rows, 2, "两组不同维度不得合并成一行")
	assert.Len(t, rows[0].DimsHash, 64)
	assert.NotEqual(t, rows[0].DimsHash, rows[1].DimsHash)
	assert.Equal(t, int64(10), rows[0].Quota)
	assert.Equal(t, int64(20), rows[1].Quota)
}

// F1（回归）：重算=替换整天（真实重算，非 stub hook）。维度值被改动（如 PatchLogAccountIDs
// 把 account_id 0→77）后旧维度组行不得残留，该日 log_count/quota 不双计；明细清空后重算清掉旧汇总行。
func TestLogStatsDailyRecomputeReplacesWholeDay(t *testing.T) {
	truncate(t)
	seedLogStatsDailyTableForTest(t)

	now := common.GetTimestamp()
	yesterdayStart := model.LogTodayStartUnix(now) - model.LogSecondsPerDay
	yesterdayDate := model.LogStatsDateLowerBound(yesterdayStart)

	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{UserId: 1, Username: "u", Type: model.LogTypeConsume, Quota: 60, AccountId: 0, CreatedAt: yesterdayStart + 100, Other: `{}`},
		{UserId: 1, Username: "u", Type: model.LogTypeConsume, Quota: 40, AccountId: 0, CreatedAt: yesterdayStart + 200, Other: `{}`},
	}).Error)

	available := func() bool { return true }
	require.NoError(t, recomputeLogStatsDailyDaysWithAvailability([]int64{yesterdayStart}, available))
	rows := loadTestLogStatsRows(t, yesterdayDate)
	require.Len(t, rows, 1)
	assert.Equal(t, int64(0), rows[0].AccountId)
	assert.Equal(t, int64(2), rows[0].LogCount)
	assert.Equal(t, int64(100), rows[0].Quota)

	// 明细维度值改动后重算：旧 account_id=0 的汇总行必须消失（不双计）
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).
		Where("created_at >= ? AND created_at < ?", yesterdayStart, yesterdayStart+model.LogSecondsPerDay).
		Update("account_id", 77).Error)
	require.NoError(t, recomputeLogStatsDailyDaysWithAvailability([]int64{yesterdayStart}, available))

	rows = loadTestLogStatsRows(t, yesterdayDate)
	require.Len(t, rows, 1, "重算必须替换整天：旧维度组不得残留")
	assert.Equal(t, int64(77), rows[0].AccountId)
	assert.Equal(t, int64(2), rows[0].LogCount)
	assert.Equal(t, int64(100), rows[0].Quota)

	var totalLogCount int64
	require.NoError(t, model.LOG_DB.Table(model.LogStatsDailyTableName).
		Select("COALESCE(SUM(log_count), 0)").Where("stat_date = ?", yesterdayDate).Scan(&totalLogCount).Error)
	assert.Equal(t, int64(2), totalLogCount, "log_count 不双计")

	// 明细被清空后重算：该日旧汇总行应被清掉
	require.NoError(t, model.LOG_DB.
		Where("created_at >= ? AND created_at < ?", yesterdayStart, yesterdayStart+model.LogSecondsPerDay).
		Delete(&model.Log{}).Error)
	require.NoError(t, recomputeLogStatsDailyDaysWithAvailability([]int64{yesterdayStart}, available))
	assert.Empty(t, loadTestLogStatsRows(t, yesterdayDate), "明细为空时重算应清掉该日汇总行")
}

// F3（回归）：同一自然日并发重算按 singleflight 去重（并发调用不报错、不重复写），
// 结果仍为整天替换后的正确值。
func TestLogStatsDailyRecomputeConcurrentSameDay(t *testing.T) {
	truncate(t)
	seedLogStatsDailyTableForTest(t)

	now := common.GetTimestamp()
	yesterdayStart := model.LogTodayStartUnix(now) - model.LogSecondsPerDay
	yesterdayDate := model.LogStatsDateLowerBound(yesterdayStart)
	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{UserId: 1, Username: "u", Type: model.LogTypeConsume, Quota: 30, CreatedAt: yesterdayStart + 100, Other: `{}`},
		{UserId: 2, Username: "v", Type: model.LogTypeConsume, Quota: 70, CreatedAt: yesterdayStart + 200, Other: `{}`},
	}).Error)

	const goroutines = 6
	errs := make([]error, goroutines)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := 0; i < goroutines; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-start
			errs[idx] = recomputeLogStatsDailyDaysWithAvailability([]int64{yesterdayStart}, func() bool { return true })
		}(i)
	}
	close(start)
	wg.Wait()
	for _, err := range errs {
		require.NoError(t, err)
	}

	rows := loadTestLogStatsRows(t, yesterdayDate)
	require.Len(t, rows, 2)
	byUser := map[int]testLogStatsRow{}
	for _, row := range rows {
		byUser[row.UserId] = row
	}
	assert.Equal(t, int64(30), byUser[1].Quota)
	assert.Equal(t, int64(70), byUser[2].Quota)
}

// 落后告警（条件 a）：06:00 截止未清完 → result.Reason 与任务 error 含「落后」，写 warn 日志；
// 状态仍为 succeeded、Unfinished=true（不破坏断点续跑）。数据只在最近 1 个过期日，不触发积压告警。
func TestLogHotCleanupDeadlineWritesLagAlert(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	deadlineNow := todayStart + logHotCleanupDeadlineHour*3600
	// 正常每日清理后过期数据只落在 [hotStart-1天, hotStart) 这 1 天
	lastExpiredDay := hotStart - model.LogSecondsPerDay

	require.NoError(t, model.LOG_DB.Create(&model.Log{
		Id: 901, UserId: 1, Type: model.LogTypeConsume, Quota: 1, CreatedAt: lastExpiredDay + 100, Other: `{}`,
	}).Error)

	vacuumCalls := 0
	runnerID := "runner-lag-deadline"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID,
		func() int64 { return deadlineNow }, func() bool { return true }, func(context.Context) (string, error) {
			vacuumCalls++
			return "ok", nil
		})

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, "error=%s", reloaded.Error)
	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	assert.True(t, result.Unfinished, "06:00 截止未清完仍以未完成断点结束")
	assert.Contains(t, result.Reason, "落后", "result.reason 写入落后告警")
	assert.Contains(t, result.Reason, "06:00")
	assert.Equal(t, logHotCleanupLagReasonDeadline, reloaded.Error, "任务 error 写告警，系统任务页 Detail 列可见")
	assert.Equal(t, 0, vacuumCalls, "未删除过数据不 VACUUM")
	state := LogHotCleanupState{}
	require.NoError(t, reloaded.DecodeState(&state))
	assert.False(t, state.LagAlert, "仅 1 个过期日不触发积压告警")
	assert.Equal(t, []int{901}, listLogIDsForTest(t, "logs"), "到点停止，热表数据未删")
}

// 落后告警（条件 b）：存在早于 hotStart-1天 的过期数据（多日积压）→ state.LagAlert=true，
// 收尾 result.Reason 与任务 error 含「落后」；清理仍正常完成。
func TestLogHotCleanupBacklogWritesLagAlert(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	now := todayStart + 3*3600
	backlogDay := hotStart - 3*model.LogSecondsPerDay

	require.NoError(t, model.LOG_DB.Create(&model.Log{
		Id: 902, UserId: 1, Type: model.LogTypeConsume, Quota: 1, CreatedAt: backlogDay + 100, Other: `{}`,
	}).Error)

	runnerID := "runner-lag-backlog"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID,
		func() int64 { return now }, func() bool { return true }, func(context.Context) (string, error) {
			return "ok", nil
		})

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, "error=%s", reloaded.Error)
	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	assert.False(t, result.Unfinished, "积压日已清理完成")
	assert.Contains(t, result.Reason, "落后", "收尾 result.reason 写入积压落后告警")
	assert.Equal(t, logHotCleanupLagReasonBacklog, reloaded.Error, "任务 error 写告警")
	state := LogHotCleanupState{}
	require.NoError(t, reloaded.DecodeState(&state))
	assert.True(t, state.LagAlert, "state.LagAlert 已保存")
	assert.Empty(t, listLogIDsForTest(t, "logs"), "积压过期日已清理")
}

// 落后告警（条件 d）：仅 1 天新过期（earliest 在 [hotStart-1天, hotStart) 内）→ 不告警。
func TestLogHotCleanupSingleExpiredDayDoesNotWriteLagAlert(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	now := todayStart + 3*3600
	lastExpiredDay := hotStart - model.LogSecondsPerDay

	require.NoError(t, model.LOG_DB.Create(&model.Log{
		Id: 903, UserId: 1, Type: model.LogTypeConsume, Quota: 1, CreatedAt: lastExpiredDay + 100, Other: `{}`,
	}).Error)

	runnerID := "runner-lag-none"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID,
		func() int64 { return now }, func() bool { return true }, func(context.Context) (string, error) {
			return "ok", nil
		})

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, "error=%s", reloaded.Error)
	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	assert.False(t, result.Unfinished)
	assert.Empty(t, result.Reason, "正常每日清理不告警")
	assert.Empty(t, reloaded.Error, "正常每日清理不写告警 error")
	state := LogHotCleanupState{}
	require.NoError(t, reloaded.DecodeState(&state))
	assert.False(t, state.LagAlert)
	assert.Empty(t, listLogIDsForTest(t, "logs"))
}

// 落后告警：运行中开关关闭停止不产生落后告警（条件 a 的两处开关关闭调用传空 lagReason；
// 数据为最近 1 个过期日，不触发积压告警）。
func TestLogHotCleanupSwitchOffStopDoesNotWriteLagAlert(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	now := todayStart + 3*3600
	lastExpiredDay := hotStart - model.LogSecondsPerDay

	require.NoError(t, model.LOG_DB.Create(&model.Log{
		Id: 904, UserId: 1, Type: model.LogTypeConsume, Quota: 1, CreatedAt: lastExpiredDay + 100, Other: `{}`,
	}).Error)

	// 前两次检查（handler 启动 + 循环顶部）开关仍开；整日校验通过后、删除批次前关闭开关
	calls := 0
	available := func() bool {
		calls++
		return calls <= 2
	}
	vacuumCalls := 0
	runnerID := "runner-lag-switch-off"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID,
		func() int64 { return now }, available, func(context.Context) (string, error) {
			vacuumCalls++
			return "ok", nil
		})

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, "error=%s", reloaded.Error)
	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	assert.True(t, result.Unfinished)
	assert.Empty(t, result.Reason, "开关关闭停止不产生落后告警")
	assert.Empty(t, reloaded.Error, "开关关闭停止不写告警 error")
	assert.Equal(t, 0, vacuumCalls)
	assert.Equal(t, []int{904}, listLogIDsForTest(t, "logs"))
}

// F1（回归）：前一天 06:00 截止留下断点（DeleteCursorID>0，未清完），次日续跑时 state.DayStart != 0
// 跳过「选日」分支——补检多日积压后，收尾 result.Reason 与任务 error 含「落后」。
func TestLogHotCleanupResumeDeadlineCheckpointNextDayBacklogWritesLagAlert(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStartToday := model.LogHotStartUnix(realNow)
	day1Start := todayStart - model.LogSecondsPerDay
	midNow1 := day1Start + 3*3600
	deadlineNow1 := day1Start + logHotCleanupDeadlineHour*3600
	// 昨天的过期日（昨天 06:00 断点日）：到了今天已是早于 hotStartToday-1天 的多日积压
	dayA := model.LogHotStartUnix(midNow1) - model.LogSecondsPerDay
	require.Less(t, dayA, hotStartToday-model.LogSecondsPerDay, "前置条件：断点日次日已属多日积压")

	// 2001 行：昨天 06:00 前删完第 1 批（2000）后到点，留 DeleteCursorID 断点
	totalRows := 2001
	rows := make([]model.Log, 0, totalRows)
	for i := 0; i < totalRows; i++ {
		rows = append(rows, model.Log{Id: 6000 + i, UserId: 1, Type: model.LogTypeConsume, Quota: 1,
			CreatedAt: dayA + int64(i), Other: `{}`})
	}
	for start := 0; start < len(rows); start += 200 {
		end := min(start+200, len(rows))
		chunk := rows[start:end]
		require.NoError(t, model.LOG_DB.Create(&chunk).Error)
	}

	// 昨天：1 外层循环顶部；2/3/4 拷贝；5 删除第 1 批前；6 第 2 批前 → 到 06:00
	calls := 0
	nowFn1 := func() int64 {
		calls++
		if calls <= 5 {
			return midNow1
		}
		return deadlineNow1
	}
	task1 := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, "runner-f1-day1")
	runLogHotCleanupWithClock(context.Background(), task1, "runner-f1-day1", nowFn1, func() bool { return true },
		func(context.Context) (string, error) { return "ok", nil })

	reloaded1 := reloadTaskForTest(t, task1.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded1.Status, "error=%s", reloaded1.Error)
	state1 := LogHotCleanupState{}
	require.NoError(t, reloaded1.DecodeState(&state1))
	require.True(t, state1.Unfinished)
	require.Equal(t, dayA, state1.DayStart, "前置条件：留下断点日")
	require.Greater(t, state1.DeleteCursorID, int64(0), "前置条件：断点停在删除批次中")
	require.False(t, state1.LagAlert, "前一天仅 1 个过期日，不告警")

	// 次日续跑：恢复断点（DayStart != 0），补检多日积压 → 告警
	now2 := todayStart + 3*3600
	task2 := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, "runner-f1-day2")
	runLogHotCleanupWithClock(context.Background(), task2, "runner-f1-day2",
		func() int64 { return now2 }, func() bool { return true },
		func(context.Context) (string, error) { return "ok", nil })

	reloaded2 := reloadTaskForTest(t, task2.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded2.Status, "error=%s", reloaded2.Error)
	result2 := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded2.Result, &result2))
	assert.False(t, result2.Unfinished, "次日续跑已清完")
	assert.Contains(t, result2.Reason, "落后", "次日续跑恢复断点也必须检出多日积压并告警")
	assert.Equal(t, logHotCleanupLagReasonBacklog, reloaded2.Error, "任务 error 写积压告警")
	state2 := LogHotCleanupState{}
	require.NoError(t, reloaded2.DecodeState(&state2))
	assert.True(t, state2.LagAlert, "续跑时补检的 LagAlert 已保存")
	assert.Empty(t, listLogIDsForTest(t, "logs"), "断点日剩余行已清完")
	assert.Len(t, listLogIDsForTest(t, model.LogArchiveTableName), totalRows)
}

// F1（回归）：前一天中途关闭开关停止（VerifyPassed=true、DayStart 断点），次日续跑 + 多日积压 →
// 仍告警（开关关闭停止本身不新增告警，但热表仍有过期数据这一独立事实要体现）。
func TestLogHotCleanupResumeAfterSwitchOffNextDayBacklogWritesLagAlert(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStartToday := model.LogHotStartUnix(realNow)
	day1Start := todayStart - model.LogSecondsPerDay
	midNow1 := day1Start + 3*3600
	dayA := model.LogHotStartUnix(midNow1) - model.LogSecondsPerDay
	require.Less(t, dayA, hotStartToday-model.LogSecondsPerDay, "前置条件：断点日次日已属多日积压")

	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{Id: 6101, UserId: 1, Type: model.LogTypeConsume, Quota: 1, CreatedAt: dayA + 100, Other: `{}`},
		{Id: 6102, UserId: 1, Type: model.LogTypeConsume, Quota: 2, CreatedAt: dayA + 200, Other: `{}`},
	}).Error)

	// 昨天：前两次检查（handler 启动 + 循环顶部）开关仍开；整日校验通过后、删除批次前关闭开关
	calls := 0
	available := func() bool {
		calls++
		return calls <= 2
	}
	task1 := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, "runner-f1-off-day1")
	runLogHotCleanupWithClock(context.Background(), task1, "runner-f1-off-day1",
		func() int64 { return midNow1 }, available,
		func(context.Context) (string, error) { return "ok", nil })

	reloaded1 := reloadTaskForTest(t, task1.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded1.Status, "error=%s", reloaded1.Error)
	state1 := LogHotCleanupState{}
	require.NoError(t, reloaded1.DecodeState(&state1))
	require.True(t, state1.Unfinished)
	require.Equal(t, dayA, state1.DayStart, "前置条件：留下断点日")
	require.True(t, state1.VerifyPassed)
	require.False(t, state1.LagAlert, "前一天仅 1 个过期日，开关关闭停止不告警")
	result1 := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded1.Result, &result1))
	require.Empty(t, result1.Reason)
	require.Empty(t, reloaded1.Error)

	// 次日续跑：恢复断点（DayStart != 0）→ 补检多日积压并告警
	now2 := todayStart + 3*3600
	task2 := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, "runner-f1-off-day2")
	runLogHotCleanupWithClock(context.Background(), task2, "runner-f1-off-day2",
		func() int64 { return now2 }, func() bool { return true },
		func(context.Context) (string, error) { return "ok", nil })

	reloaded2 := reloadTaskForTest(t, task2.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded2.Status, "error=%s", reloaded2.Error)
	result2 := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded2.Result, &result2))
	assert.False(t, result2.Unfinished)
	assert.Contains(t, result2.Reason, "落后", "开关关闭停止后次日续跑 + 积压仍要告警")
	assert.Equal(t, logHotCleanupLagReasonBacklog, reloaded2.Error)
	state2 := LogHotCleanupState{}
	require.NoError(t, reloaded2.DecodeState(&state2))
	assert.True(t, state2.LagAlert)
	assert.Empty(t, listLogIDsForTest(t, "logs"))
	assert.Equal(t, []int{6101, 6102}, listLogIDsForTest(t, model.LogArchiveTableName))
}

// F2（回归）：最后一批删除在 06:00 前完成、下一轮已到 06:00:00 → 先发现无更多待删 id 而正常完成，
// 不误报「06:00 截止未清完」（Reason/error 空、Unfinished=false）。
func TestLogHotCleanupFinalDeleteBatchBeforeDeadlineNoFalseLagAlert(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	midNow := todayStart + 3*3600
	deadlineNow := todayStart + logHotCleanupDeadlineHour*3600
	lastExpiredDay := hotStart - model.LogSecondsPerDay

	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{Id: 910, UserId: 1, Type: model.LogTypeConsume, Quota: 1, CreatedAt: lastExpiredDay + 100, Other: `{}`},
		{Id: 911, UserId: 1, Type: model.LogTypeConsume, Quota: 2, CreatedAt: lastExpiredDay + 200, Other: `{}`},
	}).Error)

	// 调用序列：1 外层循环顶部；2/3 拷贝两轮；4 删除前；5 外层循环顶部（已完成删除，到 06:00:00）
	calls := 0
	nowFn := func() int64 {
		calls++
		if calls <= 4 {
			return midNow
		}
		return deadlineNow
	}
	vacuumCalls := 0
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{BatchSize: 2000}, "runner-f2")
	runLogHotCleanupWithClock(context.Background(), task, "runner-f2", nowFn, func() bool { return true },
		func(context.Context) (string, error) {
			vacuumCalls++
			return "ok", nil
		})

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, "error=%s", reloaded.Error)
	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	assert.False(t, result.Unfinished, "最后一批已删完，不应误报未清完")
	assert.Empty(t, result.Reason, "不误报截止落后告警")
	assert.Empty(t, reloaded.Error, "不写告警 error")
	assert.Equal(t, 1, vacuumCalls)
	assert.Empty(t, listLogIDsForTest(t, "logs"))
	assert.Equal(t, []int{910, 911}, listLogIDsForTest(t, model.LogArchiveTableName))
	state := LogHotCleanupState{}
	require.NoError(t, reloaded.DecodeState(&state))
	assert.Equal(t, logHotCleanupPhaseDone, state.Phase)
	assert.False(t, state.Unfinished)
}

// 首次回填判定不再看“历史上有没有任务”：已有成功任务但缺水位仍应回填；
// 首次任务失败不会写水位，后续触发仍会携带 30 天回填重试。
func TestLogStatsDailyWatermarkRetriesFirstBackfillAfterFailure(t *testing.T) {
	truncate(t)

	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogStatsDailyRefresh,
		LogStatsDailyRefreshPayload{BackfillDays: 30}, "runner-watermark-history")
	require.NoError(t, model.FinishSystemTask(task.TaskID, "runner-watermark-history",
		model.SystemTaskStatusSucceeded, nil, ""))
	assert.True(t, logStatsDailyFirstRunBackfillNeeded(), "没有水位时，即使存在历史任务也应触发首次回填")

	// 不创建 log_stats_daily：首次任务聚合成功但写入失败，任务失败且水位保持缺失。
	failingTask := createAndClaimTaskForTest(t, model.SystemTaskTypeLogStatsDailyRefresh,
		LogStatsDailyRefreshPayload{BackfillDays: 30}, "runner-watermark-fail")
	runLogStatsDailyRefreshTaskWithAvailability(context.Background(), failingTask,
		"runner-watermark-fail", func() bool { return true })
	reloaded := reloadTaskForTest(t, failingTask.TaskID)
	assert.Equal(t, model.SystemTaskStatusFailed, reloaded.Status)
	_, ok := logStatsDailyWatermarkDay(common.GetTimestamp())
	assert.False(t, ok, "首次回填失败不应写水位")
	assert.True(t, logStatsDailyFirstRunBackfillNeeded(), "失败后次日触发仍应自动回填")
}

// 完整回填成功写水位；每日刷新会补齐水位之后的缺口，而不是只重算最近 3 天。
func TestLogStatsDailyWatermarkAdvancesAndFillsGap(t *testing.T) {
	truncate(t)
	seedLogStatsDailyTableForTest(t)

	now := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(now)
	yesterday := todayStart - model.LogSecondsPerDay

	firstTask := createAndClaimTaskForTest(t, model.SystemTaskTypeLogStatsDailyRefresh,
		LogStatsDailyRefreshPayload{BackfillDays: 30}, "runner-watermark-backfill")
	runLogStatsDailyRefreshTaskWithAvailability(context.Background(), firstTask,
		"runner-watermark-backfill", func() bool { return true })
	firstReloaded := reloadTaskForTest(t, firstTask.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, firstReloaded.Status, "error=%s", firstReloaded.Error)
	firstResult := LogStatsDailyResult{}
	require.NoError(t, common.UnmarshalJsonStr(firstReloaded.Result, &firstResult))
	assert.Equal(t, 30, firstResult.Days, "首次回填覆盖全部 30 个汇总日")
	watermarkDay, ok := logStatsDailyWatermarkDay(now)
	require.True(t, ok, "完整回填成功后应写水位")
	assert.Equal(t, yesterday, watermarkDay)

	// 模拟水位落后 5 天：默认刷新除最近 3 天外，还应补上 today-4..today-1 的缺口。
	require.NoError(t, model.UpdateOption(logStatsDailyWatermarkKey,
		model.LogStatsDateLowerBound(todayStart-5*model.LogSecondsPerDay)))
	refreshTask := createAndClaimTaskForTest(t, model.SystemTaskTypeLogStatsDailyRefresh,
		LogStatsDailyRefreshPayload{}, "runner-watermark-gap")
	runLogStatsDailyRefreshTaskWithAvailability(context.Background(), refreshTask,
		"runner-watermark-gap", func() bool { return true })
	refreshReloaded := reloadTaskForTest(t, refreshTask.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, refreshReloaded.Status, "error=%s", refreshReloaded.Error)
	refreshResult := LogStatsDailyResult{}
	require.NoError(t, common.UnmarshalJsonStr(refreshReloaded.Result, &refreshResult))
	assert.Equal(t, 4, refreshResult.Days, "缺口 today-4..today-1 共 4 天")
	watermarkDay, ok = logStatsDailyWatermarkDay(now)
	require.True(t, ok)
	assert.Equal(t, yesterday, watermarkDay)
}

// 早于热窗的日期：同时读取热表和冷表，冷表只补热表没有的 id（按 id 去重并集）。
func TestLogStatsDailySourcesIncludeHotAndArchiveForColdDays(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)
	setPostgresArchiveRoutingForServiceTest(t, true)

	now := common.GetTimestamp()
	coldDay := model.LogHotStartUnix(now) - model.LogSecondsPerDay
	sources, err := logStatsDailySources(context.Background(), now, coldDay)
	require.NoError(t, err)
	require.Len(t, sources, 2, "冷日必须同时扫描热表与冷表，不能按行数猜哪张表完整")
	assert.Equal(t, "logs", sources[0].table)
	assert.False(t, sources[0].excludeHot)
	assert.Equal(t, model.LogArchiveTableName, sources[1].table)
	assert.True(t, sources[1].excludeHot, "冷表只补热表没有的 id")

	hotSources, err := logStatsDailySources(context.Background(), now, now)
	require.NoError(t, err)
	require.Len(t, hotSources, 1)
	assert.Equal(t, "logs", hotSources[0].table, "热窗内日期始终只读热表")
}

// 两路聚合结果按维度合并：相同维度累加所有指标，不同维度保留。
func TestCombineLogStatsDailyAggregateRowsMergesSameDimensions(t *testing.T) {
	base := logStatsDailyAggregateRow{
		UserId: 1, Type: model.LogTypeConsume, LogCount: 1, Quota: 10,
		PromptTokens: 2, CompletionTokens: 3, CacheTokens: 4,
	}
	extraSame := logStatsDailyAggregateRow{
		UserId: 1, Type: model.LogTypeConsume, LogCount: 2, Quota: 20,
		PromptTokens: 4, CompletionTokens: 6, CacheTokens: 8,
	}
	extraOther := logStatsDailyAggregateRow{
		UserId: 2, Type: model.LogTypeConsume, LogCount: 1, Quota: 30,
	}
	rows := combineLogStatsDailyAggregateRows([]logStatsDailyAggregateRow{base},
		[]logStatsDailyAggregateRow{extraSame, extraOther})
	require.Len(t, rows, 2)
	byUser := map[int]logStatsDailyAggregateRow{}
	for _, row := range rows {
		byUser[row.UserId] = row
	}
	assert.Equal(t, int64(3), byUser[1].LogCount)
	assert.Equal(t, int64(30), byUser[1].Quota)
	assert.Equal(t, int64(6), byUser[1].PromptTokens)
	assert.Equal(t, int64(9), byUser[1].CompletionTokens)
	assert.Equal(t, int64(12), byUser[1].CacheTokens)
	assert.Equal(t, int64(30), byUser[2].Quota)
	assert.NotEmpty(t, byUser[1].DimsHash)
}

// 缺表和权限错误不消耗剩余重试次数。
func TestLogStatsDailyBlockedBackfill(t *testing.T) {
	for _, code := range []string{"42P01", "42501"} {
		t.Run(code, func(t *testing.T) {
			truncate(t)
			payload := LogStatsDailyRefreshPayload{BackfillDays: 30, Attempt: 1}
			task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogStatsDailyRefresh, payload, "blocked")
			failSystemTask(task, "blocked", fmt.Errorf("汇总失败: %w", &pgconn.PgError{Code: code}))
			failed := reloadTaskForTest(t, task.TaskID)
			assert.JSONEq(t, `{"attempt":1,"blocked":true,"exhausted":false}`, failed.Result)
			assert.Contains(t, failed.Error, "blocked")
			ensureLogStatsDailyRefreshTask(model.LogTodayStartUnix(task.CreatedAt), payload, task.CreatedAt+3600)
			assert.Equal(t, int64(1), countSystemTasks(t, task.Type))
		})
	}
}

func TestLogStatsDailyFirstBackfillRetriesSameDayWithBackoff(t *testing.T) {
	truncate(t)
	seedLogStatsDailyTableForTest(t)
	setPostgresArchiveRoutingForServiceTest(t, false)
	now := time.Now()

	runSystemTaskDailyTriggerPass(now)
	require.Equal(t, int64(1), countSystemTasks(t, model.SystemTaskTypeLogStatsDailyRefresh))
	first, err := model.GetLatestSystemTask(model.SystemTaskTypeLogStatsDailyRefresh)
	require.NoError(t, err)
	require.NotNil(t, first)
	firstPayload := LogStatsDailyRefreshPayload{}
	require.NoError(t, first.DecodePayload(&firstPayload))
	assert.Equal(t, logStatsDailyBackfillDays, firstPayload.BackfillDays)

	claimAndFail := func(task *model.SystemTask, runnerID string) {
		t.Helper()
		claimed, ok, err := model.ClaimSystemTask(task.ID, model.SystemTaskTypeLogStatsDailyRefresh, runnerID, common.GetTimestamp()+3600)
		require.NoError(t, err)
		require.True(t, ok)
		failSystemTask(claimed, runnerID, errors.New("simulated backfill failure"))
	}
	claimAndFail(first, "runner-retry-1")

	// 固定调度日，避免测试执行时间接近上海午夜时误触发次日任务。
	todayStart := model.LogTodayStartUnix(first.CreatedAt)
	ensureLogStatsDailyRefreshTask(todayStart, firstPayload, now.Add(time.Minute).Unix())
	assert.Equal(t, int64(1), countSystemTasks(t, model.SystemTaskTypeLogStatsDailyRefresh))

	// 退避到期后当天重试，仍带 30 天回填。
	ensureLogStatsDailyRefreshTask(todayStart, firstPayload, now.Add(6*time.Minute).Unix())
	require.Equal(t, int64(2), countSystemTasks(t, model.SystemTaskTypeLogStatsDailyRefresh))
	second, err := model.GetLatestSystemTask(model.SystemTaskTypeLogStatsDailyRefresh)
	require.NoError(t, err)
	require.NotNil(t, second)
	secondPayload := LogStatsDailyRefreshPayload{}
	require.NoError(t, second.DecodePayload(&secondPayload))
	assert.Equal(t, logStatsDailyBackfillDays, secondPayload.BackfillDays)
	claimAndFail(second, "runner-retry-2")

	ensureLogStatsDailyRefreshTask(todayStart, firstPayload, now.Add(7*time.Minute).Unix())
	require.Equal(t, int64(2), countSystemTasks(t, model.SystemTaskTypeLogStatsDailyRefresh))
	ensureLogStatsDailyRefreshTask(todayStart, firstPayload, now.Add(12*time.Minute).Unix())
	require.Equal(t, int64(3), countSystemTasks(t, model.SystemTaskTypeLogStatsDailyRefresh))
	third, err := model.GetLatestSystemTask(model.SystemTaskTypeLogStatsDailyRefresh)
	require.NoError(t, err)
	require.NotNil(t, third)
	claimAndFail(third, "runner-retry-3")
	failed := reloadTaskForTest(t, third.TaskID)
	assert.Contains(t, failed.Error, "当日重试已耗尽")
	assert.JSONEq(t, `{"attempt":3,"blocked":false,"exhausted":true}`, failed.Result)

	// 当天失败达到上限后不再创建，交给下一个自然日的触发器。
	ensureLogStatsDailyRefreshTask(todayStart, firstPayload, now.Add(20*time.Minute).Unix())
	assert.Equal(t, int64(3), countSystemTasks(t, model.SystemTaskTypeLogStatsDailyRefresh))
}

// 归档模式下 VIP 日/小时手动回填拒绝早于热窗的日期，避免用空热表覆盖历史日表。
func TestVipBackfillRejectsDatesBeforeHotWindowWhenArchiveMode(t *testing.T) {
	truncate(t)
	setPostgresArchiveRoutingForServiceTest(t, true)

	_, err := BackfillVipDailyStats(31)
	require.Error(t, err)

	today := time.Now().Format("2006-01-02")
	old := time.Now().AddDate(0, 0, -31).Format("2006-01-02")
	_, err = BackfillVipHourlyStats(old, today)
	require.Error(t, err)
}

// 聚合指标完全一致、但 content/request_id 等字段不同时，全字段校验必须失败且不删热表。
func TestLogHotCleanupFullRowMismatchFailsWithoutDeleting(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	now := todayStart + 3*3600
	dayA := hotStart - 3*model.LogSecondsPerDay

	require.NoError(t, model.LOG_DB.Create(&model.Log{
		Id: 901, UserId: 1, Type: model.LogTypeConsume, Quota: 10, PromptTokens: 2, CompletionTokens: 3,
		Content: "hot-content", RequestId: "req-hot", CreatedAt: dayA + 100, Other: `{}`,
	}).Error)
	require.NoError(t, model.LOG_DB.Table(model.LogArchiveTableName).Create(&model.Log{
		Id: 901, UserId: 1, Type: model.LogTypeConsume, Quota: 10, PromptTokens: 2, CompletionTokens: 3,
		Content: "cold-stale", RequestId: "req-cold", CreatedAt: dayA + 100, Other: `{}`,
	}).Error)

	runnerID := "runner-full-row-mismatch"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID,
		func() int64 { return now }, func() bool { return true }, func(context.Context) (string, error) {
			return "ok", nil
		})

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusSucceeded, reloaded.Status, reloaded.Error)
	result := LogHotCleanupResult{}
	require.NoError(t, common.UnmarshalJsonStr(reloaded.Result, &result))
	require.Equal(t, 1, result.AbnormalDayCount)
	require.Len(t, result.AbnormalDays, 1)
	assert.Equal(t, model.LogStatsDateLowerBound(dayA), result.AbnormalDays[0].Date)
	assert.Contains(t, result.AbnormalDays[0].Reason, "full-row verify mismatch")
	assert.Equal(t, []int{901}, listLogIDsForTest(t, "logs"), "全字段校验失败绝不删除热表数据")
}

// 热表新增列但冷表未同步：清理任务应在复制前因列结构不一致失败，不能静默漏列。
func TestLogHotCleanupRejectsSchemaMismatch(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)
	require.NoError(t, model.LOG_DB.Exec("ALTER TABLE logs_archive ADD COLUMN extra_archive_column TEXT").Error)

	realNow := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(realNow)
	hotStart := model.LogHotStartUnix(realNow)
	now := todayStart + 3*3600
	dayA := hotStart - 3*model.LogSecondsPerDay
	require.NoError(t, model.LOG_DB.Create(&model.Log{
		Id: 902, UserId: 1, Type: model.LogTypeConsume, Quota: 10, CreatedAt: dayA + 100, Other: `{}`,
	}).Error)

	runnerID := "runner-schema-mismatch"
	task := createAndClaimTaskForTest(t, model.SystemTaskTypeLogHotCleanup, LogHotCleanupPayload{}, runnerID)
	runLogHotCleanupWithClock(context.Background(), task, runnerID,
		func() int64 { return now }, func() bool { return true }, func(context.Context) (string, error) {
			return "ok", nil
		})

	reloaded := reloadTaskForTest(t, task.TaskID)
	require.Equal(t, model.SystemTaskStatusFailed, reloaded.Status)
	assert.Contains(t, reloaded.Error, "column schema mismatch")
	assert.Equal(t, []int{902}, listLogIDsForTest(t, "logs"))
}

// 删除前按 id 批校验：热表出现冷表没有的行时必须拒绝删除该批。
func TestVerifyLogHotCleanupIDBatchRejectsUnarchivedRow(t *testing.T) {
	truncate(t)
	seedLogStatsDailyArchiveTableForTest(t)
	columns, err := logHotCleanupSharedColumns(context.Background())
	require.NoError(t, err)
	require.NoError(t, model.LOG_DB.Create(&model.Log{
		Id: 903, UserId: 1, Type: model.LogTypeConsume, Quota: 10, CreatedAt: 100, Other: `{}`,
	}).Error)

	err = verifyLogHotCleanupIDBatch(context.Background(), columns, []int{903})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "batch verify mismatch")
}
