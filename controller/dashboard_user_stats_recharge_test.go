package controller

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func enableArchiveRoutingForControllerTest(t *testing.T) {
	t.Helper()
	prevMain, prevLog := common.MainDatabaseType(), common.LogDatabaseType()
	common.SetDatabaseTypes(prevMain, common.DatabaseTypePostgreSQL)
	common.OptionMapRWMutex.Lock()
	if common.OptionMap == nil {
		common.OptionMap = map[string]string{}
	}
	prevValue, had := common.OptionMap[model.OptionKeyLogArchiveReadEnabled]
	common.OptionMap[model.OptionKeyLogArchiveReadEnabled] = "true"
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

func TestAggregateRechargeUsesOnlyCompletedLogStats(t *testing.T) {
	db := setupRepairTestDB(t)
	enableArchiveRoutingForControllerTest(t)
	previousLocation := time.Local
	time.Local = model.LogShanghaiLocation()
	t.Cleanup(func() { time.Local = previousLocation })
	day := model.LogTodayStartUnix(time.Now().Unix()) - 2*model.LogSecondsPerDay
	first := model.LogStatsDateLowerBound(day)
	second := model.LogStatsDateLowerBound(day + model.LogSecondsPerDay)
	const key = "log_stats_daily_watermark"
	common.OptionMapRWMutex.Lock()
	previous, had := common.OptionMap[key]
	common.OptionMap[key] = first
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		defer common.OptionMapRWMutex.Unlock()
		if had {
			common.OptionMap[key] = previous
		} else {
			delete(common.OptionMap, key)
		}
	})
	require.NoError(t, db.Exec("CREATE TABLE log_stats_daily (stat_date TEXT, user_id INTEGER, recharge_amount REAL)").Error)
	require.NoError(t, db.Exec("INSERT INTO log_stats_daily VALUES (?, 1, 20), (?, 2, 99), (?, 1, 8)", first, first, second).Error)
	op, kind, amount := model.OperationTypeQuota, model.QuotaTypeRecharge, 30.0
	require.NoError(t, db.Create(&model.Log{UserId: 1, Type: model.LogTypeManage, OperationType: &op, QuotaType: &kind, RechargeInputAmount: &amount, CreatedAt: day + model.LogSecondsPerDay}).Error)
	got, err := aggregateRechargeByDateFromLogs(&chartFilter{startDate: first, endDate: second, userIds: []int{1}}, second)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{first: 20, second: 30}, got)
}

// VIP 日表缺行时，回退查询必须能读到已归档到 logs_archive 的历史充值日志。
func TestAggregateRechargeFallsBackToArchivedLogs(t *testing.T) {
	db := setupRepairTestDB(t)
	require.NoError(t, db.Exec("CREATE TABLE IF NOT EXISTS logs_archive AS SELECT * FROM logs WHERE 1 = 0").Error)
	t.Cleanup(func() { model.LOG_DB.Exec("DROP TABLE IF EXISTS logs_archive") })
	enableArchiveRoutingForControllerTest(t)

	loc := time.Now().Location()
	now := time.Now().In(loc)
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -40)
	date := day.Format("2006-01-02")

	op := model.OperationTypeQuota
	quotaType := model.QuotaTypeRecharge
	amount := 42.5
	require.NoError(t, model.LOG_DB.Table(model.LogArchiveTableName).Create(&model.Log{
		UserId: 1, Type: model.LogTypeManage, OperationType: &op, QuotaType: &quotaType,
		RechargeInputAmount: &amount, CreatedAt: day.Add(time.Hour).Unix(), Other: `{}`,
	}).Error)

	f := &chartFilter{startDate: date, endDate: date, userIds: []int{1}}
	got, err := aggregateRechargeByDateFromLogs(f, date)
	require.NoError(t, err)
	assert.Equal(t, 42.5, got[date], "VIP 日表缺失的已归档日期应从冷表回退")
}

func TestAggregateRechargeRoutesPartialDaysAcrossHotBoundary(t *testing.T) {
	db := setupRepairTestDB(t)
	require.NoError(t, db.Exec("CREATE TABLE logs_archive AS SELECT * FROM logs WHERE 1 = 0").Error)
	enableArchiveRoutingForControllerTest(t)
	boundary := model.LogHotStartUnix(time.Now().Unix())
	first := time.Unix(boundary-1, 0).Format("2006-01-02")
	last := time.Unix(boundary, 0).Format("2006-01-02")
	require.NoError(t, db.Create(&model.VipDailyConsumption{UserId: 1, StatDate: first, RechargeAmount: 99}).Error)
	op, kind := model.OperationTypeQuota, model.QuotaTypeRecharge
	// 两表都保留边界附近的记录；只允许读取各自负责的半开区间。
	for _, table := range []string{"logs", model.LogArchiveTableName} {
		for _, ts := range []int64{boundary - 1, boundary} {
			amount := 10.0
			if table == model.LogArchiveTableName {
				amount = 20
			}
			require.NoError(t, db.Table(table).Create(&model.Log{UserId: 2, Type: model.LogTypeManage,
				OperationType: &op, QuotaType: &kind, RechargeInputAmount: &amount, CreatedAt: ts}).Error)
		}
	}
	got, err := aggregateRechargeByDateFromLogs(&chartFilter{startDate: first, endDate: last, userIds: []int{1, 2}}, last)
	require.NoError(t, err)
	want := map[string]float64{first: 20}
	want[last] += 10 // 本地时区与归档时区不同时，两笔可能在同一自然日。
	assert.Equal(t, want, got)
}

func TestAggregateRechargeRejectsUnverifiedNullAndZeroAmounts(t *testing.T) {
	db := setupRepairTestDB(t)
	day := time.Date(2025, 1, 1, 0, 0, 0, 0, time.Local)
	const first, second = "2025-01-01", "2025-01-02"
	require.NoError(t, db.Create(&[]model.VipDailyConsumption{
		{UserId: 1, StatDate: first, RechargeAmount: 12}, {UserId: 2, StatDate: first},
		{UserId: 1, StatDate: second, RechargeAmount: 15}, {UserId: 2, StatDate: second},
	}).Error)
	require.NoError(t, db.Model(&model.VipDailyConsumption{}).Where("stat_date = ? AND user_id = ?", first, 2).
		Update("recharge_amount", nil).Error)
	op, kind, amount := model.OperationTypeQuota, model.QuotaTypeRecharge, 30.0
	midnight := day.AddDate(0, 0, 1).Unix()
	require.NoError(t, db.Create(&[]model.Log{
		{UserId: 2, Type: model.LogTypeManage, OperationType: &op, QuotaType: &kind, RechargeInputAmount: &amount, CreatedAt: midnight - 1},
		{UserId: 3, Type: model.LogTypeManage, OperationType: &op, QuotaType: &kind, RechargeInputAmount: &amount, CreatedAt: midnight - 1},
		{UserId: 2, Type: model.LogTypeManage, OperationType: &op, QuotaType: &kind, RechargeInputAmount: &amount, CreatedAt: midnight},
	}).Error)
	got, err := aggregateRechargeByDateFromLogs(&chartFilter{startDate: first, endDate: second, userIds: []int{1, 2}}, second)
	require.NoError(t, err)
	assert.Equal(t, map[string]float64{first: 30, second: 30}, got)
}

// VIP 日表只有部分用户的数据时，整天回退日志，避免漏算缺失用户的充值。
func TestAggregateRechargeFallsBackWhenVipDailyMissesFilteredUsers(t *testing.T) {
	setupRepairTestDB(t)

	loc := time.Now().Location()
	now := time.Now().In(loc)
	day := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, loc).AddDate(0, 0, -1)
	date := day.Format("2006-01-02")
	require.NoError(t, model.DB.Create(&model.VipDailyConsumption{
		UserId: 1, StatDate: date, RechargeAmount: 12.5,
	}).Error)

	op := model.OperationTypeQuota
	quotaType := model.QuotaTypeRecharge
	amount99 := 99.0
	amount30 := 30.0
	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{UserId: 1, Type: model.LogTypeManage, OperationType: &op, QuotaType: &quotaType,
			RechargeInputAmount: &amount99, CreatedAt: day.Add(2 * time.Hour).Unix(), Other: `{}`},
		{UserId: 2, Type: model.LogTypeManage, OperationType: &op, QuotaType: &quotaType,
			RechargeInputAmount: &amount30, CreatedAt: day.Add(3 * time.Hour).Unix(), Other: `{}`},
	}).Error)

	f := &chartFilter{startDate: date, endDate: date, userIds: []int{1, 2}}
	got, err := aggregateRechargeByDateFromLogs(f, date)
	require.NoError(t, err)
	assert.Equal(t, 129.0, got[date], "用户 2 缺少 VIP 行时应整日回退日志（99+30）")
}
