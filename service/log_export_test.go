package service

import (
	"archive/zip"
	"bytes"
	"io"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
	"gorm.io/gorm"
)

// TestUsageLogExportTableForDayRoutesHotAndColdDays 验证导出的按日路由：
// 热窗内自然日查 logs；早于热窗的日期仅在 PG 且冷表开关开启时查 logs_archive，
// 其余情况回退 logs。now 显式注入，边界不依赖真实时钟。
func TestUsageLogExportTableForDayRoutesHotAndColdDays(t *testing.T) {
	prevDB, prevLogDB := model.DB, model.LOG_DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.Exec("CREATE TABLE logs_archive (id INTEGER PRIMARY KEY)").Error)
	model.DB, model.LOG_DB = prevDB, db
	t.Cleanup(func() {
		model.DB, model.LOG_DB = prevDB, prevLogDB
	})

	prevType := common.LogDatabaseType()
	common.OptionMapRWMutex.Lock()
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	prevOption, hadOption := common.OptionMap[model.OptionKeyLogArchiveReadEnabled]
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.SetLogDatabaseType(prevType)
		common.OptionMapRWMutex.Lock()
		if hadOption {
			common.OptionMap[model.OptionKeyLogArchiveReadEnabled] = prevOption
		} else {
			delete(common.OptionMap, model.OptionKeyLogArchiveReadEnabled)
		}
		common.OptionMapRWMutex.Unlock()
	})

	loc := time.FixedZone("Asia/Shanghai", 8*3600)
	now := time.Date(2026, 12, 24, 15, 0, 0, 0, loc)
	hotStart := time.Unix(model.LogHotStartUnix(now.Unix()), 0).In(loc)
	day := func(daysAgo int) time.Time {
		return time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -daysAgo)
	}

	// 冷表路由不可用（SQLite / 开关关闭）：一律回退 logs
	common.SetLogDatabaseType(common.DatabaseTypeSQLite)
	assert.Equal(t, "logs", usageLogExportTableForDay(day(0), now))
	assert.Equal(t, "logs", usageLogExportTableForDay(day(40), now))

	common.SetLogDatabaseType(common.DatabaseTypePostgreSQL)
	setArchive := func(enabled bool) {
		common.OptionMapRWMutex.Lock()
		defer common.OptionMapRWMutex.Unlock()
		if enabled {
			common.OptionMap[model.OptionKeyLogArchiveReadEnabled] = "true"
		} else {
			common.OptionMap[model.OptionKeyLogArchiveReadEnabled] = "false"
		}
	}
	setArchive(false)
	assert.Equal(t, "logs", usageLogExportTableForDay(day(40), now), "switch off must fall back to logs")

	setArchive(true)
	assert.Equal(t, "logs_archive", usageLogExportTableForDay(day(40), now))
	assert.Equal(t, "logs", usageLogExportTableForDay(day(0), now), "today stays on hot table")
	assert.Equal(t, "logs", usageLogExportTableForDay(hotStart, now), "hot window start day stays on hot table")
	assert.Equal(t, "logs_archive", usageLogExportTableForDay(hotStart.AddDate(0, 0, -1), now), "day before hot start routes to archive")
}

func TestSplitUsageLogExportDayRanges(t *testing.T) {
	// 导出时区统一为业务时区 Asia/Shanghai（与冷热路由 hotStart 同口径）。
	exportLoc, exportLabel := usageLogExportLocation()
	assert.Equal(t, "Asia/Shanghai", exportLabel)
	assert.Equal(t, model.LogShanghaiLocation(), exportLoc)
	loc := model.LogShanghaiLocation()

	start := time.Date(2026, 7, 8, 10, 30, 0, 0, loc).Unix()
	end := time.Date(2026, 7, 10, 1, 15, 0, 0, loc).Unix()

	ranges := splitUsageLogExportDayRanges(start, end, loc)
	require.Len(t, ranges, 3)

	assert.Equal(t, "2026-07-08T00:00:00+08:00", ranges[0].dayStart.Format(time.RFC3339))
	assert.Equal(t, "2026-07-09T00:00:00+08:00", ranges[0].dayEnd.Format(time.RFC3339))
	assert.Equal(t, "2026-07-09T00:00:00+08:00", ranges[1].dayStart.Format(time.RFC3339))
	assert.Equal(t, "2026-07-10T00:00:00+08:00", ranges[1].dayEnd.Format(time.RFC3339))
	assert.Equal(t, "2026-07-10T00:00:00+08:00", ranges[2].dayStart.Format(time.RFC3339))
	assert.Equal(t, "2026-07-10T01:15:00+08:00", ranges[2].dayEnd.Format(time.RFC3339))
}

func TestBuildUsageLogExportArchiveBaseName(t *testing.T) {
	loc := model.LogShanghaiLocation()

	payload := UsageLogExportTaskPayload{
		StartTimestamp: time.Date(2026, 7, 8, 0, 0, 0, 0, loc).Unix(),
		EndTimestamp:   time.Date(2026, 7, 15, 0, 0, 0, 0, loc).Unix(),
		Username:       "mr li",
	}

	assert.Equal(t, "mr_li_2026-07-08_to_2026-07-14_usage", buildUsageLogExportArchiveBaseName(payload, loc))
}

func TestSanitizeFileNamePartKeepsOnlySafeCharacters(t *testing.T) {
	assert.Equal(t, "mr_li_2026_07_08_to_2026-07-14_usage", sanitizeFileNamePart("mr li@2026/07/08_to:2026-07-14 usage"))
	assert.Equal(t, "abc-123_def", sanitizeFileNamePart("abc-123@def"))
	assert.Equal(t, "", sanitizeFileNamePart("   "))
}

func TestSanitizeUsageLogExportTableNameAddsValidPrefix(t *testing.T) {
	assert.Equal(t, "usage_2026_07_30_part01", sanitizeUsageLogExportTableName("2026_07_30_part01"))
	assert.Equal(t, "usage_export", sanitizeUsageLogExportTableName(""))
}

func TestBuildUsageLogExportFilesForDayIncludesConsumeAndRefundRows(t *testing.T) {
	previousDB, previousLogDB := model.DB, model.LOG_DB
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Log{}))
	model.DB, model.LOG_DB = nil, db
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
	})

	loc := model.LogShanghaiLocation()
	createdAt := time.Date(2026, 7, 30, 12, 0, 0, 0, loc).Unix()
	require.NoError(t, db.Create(&[]model.Log{
		{
			UserId:           1,
			Username:         "mr_li",
			CreatedAt:        createdAt,
			Type:             model.LogTypeConsume,
			RequestId:        "req_consume",
			TokenName:        "test-token",
			ModelName:        "test-model",
			Group:            "default",
			PromptTokens:     120,
			CompletionTokens: 30,
			Quota:            500000,
			Other:            `{"input_tokens_total":120,"cache_tokens":20,"admin_info":{"usage_billing_path":"billing-usage-openai"}}`,
		},
		{
			UserId:    1,
			Username:  "mr_li",
			CreatedAt: createdAt,
			Type:      model.LogTypeRefund,
			RequestId: "req_refund",
			TokenName: "test-token",
			ModelName: "test-model",
			Group:     "default",
			Quota:     100000,
			Other:     "{}",
		},
		{
			UserId:    1,
			Username:  "mr_li",
			CreatedAt: createdAt,
			Type:      model.LogTypeTopup,
			RequestId: "req_topup",
			TokenName: "test-token",
			ModelName: "test-model",
			Group:     "default",
			Quota:     999999,
			Other:     "{}",
		},
	}).Error)

	files, rowCount, err := buildUsageLogExportFilesForDay(
		t.Context(),
		UsageLogExportTaskPayload{
			StartTimestamp: time.Date(2026, 7, 30, 0, 0, 0, 0, loc).Unix(),
			EndTimestamp:   time.Date(2026, 7, 31, 0, 0, 0, 0, loc).Unix(),
			Username:       "mr_li",
		},
		usageLogExportDayRange{
			dayStart: time.Date(2026, 7, 30, 0, 0, 0, 0, loc),
			dayEnd:   time.Date(2026, 7, 31, 0, 0, 0, 0, loc),
		},
		loc,
		"Asia/Shanghai",
		time.Now(),
	)
	require.NoError(t, err)
	require.EqualValues(t, 2, rowCount)
	require.Len(t, files, 1)

	xlsx, err := excelize.OpenReader(bytes.NewReader(files[0].content))
	require.NoError(t, err)
	defer xlsx.Close()
	sheetName := xlsx.GetSheetName(0)
	rows, err := xlsx.GetRows(sheetName)
	require.NoError(t, err)
	require.GreaterOrEqual(t, len(rows), 8)
	require.GreaterOrEqual(t, len(rows[5]), 21)
	require.GreaterOrEqual(t, len(rows[6]), 21)
	require.GreaterOrEqual(t, len(rows[7]), 21)
	assert.Equal(t, "时间", rows[5][0])
	assert.Equal(t, "类型", rows[5][2])
	assert.Equal(t, formatExportTimestamp(createdAt, loc), rows[6][0])
	assert.Equal(t, "req_consume", rows[6][1])
	assert.Equal(t, "消耗", rows[6][2])
	assert.Equal(t, "test-model", rows[6][4])
	assert.Equal(t, "100", rows[6][8])
	assert.Equal(t, "20", rows[6][12])
	assert.Equal(t, priceOrBlank(exportQuotaToUSD(500000)), rows[6][20])
	assert.Equal(t, formatExportTimestamp(createdAt, loc), rows[7][0])
	assert.Equal(t, "req_refund", rows[7][1])
	assert.Equal(t, "退款", rows[7][2])
	assert.Equal(t, "test-model", rows[7][4])
	assert.Equal(t, priceOrBlank(exportQuotaToUSD(-100000)), rows[7][20])
	totalQuotaCell, err := xlsx.GetCellValue(sheetName, "R3")
	require.NoError(t, err)
	assert.Equal(t, priceOrBlank(exportQuotaToUSD(400000)), totalQuotaCell)
	promptTokensCell, err := xlsx.GetCellValue(sheetName, "F3")
	require.NoError(t, err)
	assert.Equal(t, "100", promptTokensCell)

	zipBytes, _, err := zipUsageLogExportFiles(files, UsageLogExportTaskPayload{Username: "mr_li"}, loc)
	require.NoError(t, err)
	zr, err := zip.NewReader(bytes.NewReader(zipBytes), int64(len(zipBytes)))
	require.NoError(t, err)
	require.Len(t, zr.File, 1)
	rc, err := zr.File[0].Open()
	require.NoError(t, err)
	_, err = io.ReadAll(rc)
	require.NoError(t, err)
	require.NoError(t, rc.Close())
}

// TestBuildUsageLogExportFilesForDayInjectedClockRoutesOldDayToArchive 验证完整按日
// 导出路径接受注入时钟：now 固定为 2026-12-24，2026-07-30 已早于热窗起点，
// 冷表路由开启（PG + 开关）时应读取 logs_archive（而非 logs）。
func TestBuildUsageLogExportFilesForDayInjectedClockRoutesOldDayToArchive(t *testing.T) {
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousType := common.LogDatabaseType()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Log{}))
	model.DB, model.LOG_DB = nil, db
	common.SetLogDatabaseType(common.DatabaseTypePostgreSQL)
	common.OptionMapRWMutex.Lock()
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	prevOption, hadOption := common.OptionMap[model.OptionKeyLogArchiveReadEnabled]
	common.OptionMap[model.OptionKeyLogArchiveReadEnabled] = "true"
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		model.DB, model.LOG_DB = previousDB, previousLogDB
		common.SetLogDatabaseType(previousType)
		common.OptionMapRWMutex.Lock()
		if hadOption {
			common.OptionMap[model.OptionKeyLogArchiveReadEnabled] = prevOption
		} else {
			delete(common.OptionMap, model.OptionKeyLogArchiveReadEnabled)
		}
		common.OptionMapRWMutex.Unlock()
	})

	loc := time.FixedZone("Asia/Shanghai", 8*3600)
	dayStart := time.Date(2026, 7, 30, 0, 0, 0, 0, loc)
	dayEnd := dayStart.AddDate(0, 0, 1)
	createdAt := dayStart.Add(12 * time.Hour).Unix()
	// 行只写入冷表 logs_archive；若路由仍读热表 logs 则导出为空。
	require.NoError(t, db.Exec(`CREATE TABLE logs_archive AS SELECT * FROM logs WHERE 1 = 0`).Error)
	require.NoError(t, db.Exec(
		"INSERT INTO logs_archive (user_id, username, created_at, type, request_id, token_name, model_name, \"group\", prompt_tokens, completion_tokens, quota, other) "+
			"VALUES (1, 'mr_li', ?, ?, 'req_archive', 'test-token', 'test-model', 'default', 10, 5, 1000, '{}')",
		createdAt, model.LogTypeConsume,
	).Error)

	now := time.Date(2026, 12, 24, 15, 0, 0, 0, loc)
	files, rowCount, err := buildUsageLogExportFilesForDay(
		t.Context(),
		UsageLogExportTaskPayload{
			StartTimestamp: dayStart.Unix(),
			EndTimestamp:   dayEnd.Unix(),
			Username:       "mr_li",
		},
		usageLogExportDayRange{dayStart: dayStart, dayEnd: dayEnd},
		loc,
		"Asia/Shanghai",
		now,
	)
	require.NoError(t, err)
	require.EqualValues(t, 1, rowCount)
	require.Len(t, files, 1)
}
