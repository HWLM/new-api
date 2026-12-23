package model

// R-001 T-007 日汇总批任务侧表聚合专项测试（测试A，2026-12-17）。
//
// 被测：model/vip_daily_consumption.go（CreditedQuota 列+Upsert DoUpdates 含 credited_quota）、
// model/vip_stats.go（RunVipDailyStat 同窗聚合 LOG_DB CreditLogSnapshot SUM quota；错误上抛）。
// 依据：Q-B2（侧表无 credited 列，全行均为授信快照，时间窗+可选 user_id 直接 SUM quota）、
// Q-B3（查询失败必须向上报错，禁吞错写 0）、Q-B5（既有断言适配归测试A）；
// 验收准备 D:\test\验收准备-授信-测试A-T007.md CP07-01~09。
// 只写测试：不改生产、不改既有断言、不 commit/push。
// 注：CreditedQuota 字段落地前本文件编译失败属预期；T-007 交付后执行。

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// r001DayRange 按应用本地时区返回 statDate 当天的 [起, 止] unix 秒（与 RunVipDailyStat 同法）。
func r001DayRange(statDate string) (int64, int64) {
	t, _ := time.ParseInLocation("2006-01-02", statDate, time.Now().Location())
	return t.Unix(), t.AddDate(0, 0, 1).Unix() - 1
}

func r001StatModelDB(t *testing.T) (*gorm.DB, *gorm.DB) {
	t.Helper()
	prevDB, prevLogDB := DB, LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	prevLogConsume := common.LogConsumeEnabled

	dir := t.TempDir()
	mainDB := r001OpenFileDB(t, dir+"/qa-t007-main.db")
	logDB := r001OpenFileDB(t, dir+"/qa-t007-log.db")
	DB, LOG_DB = mainDB, logDB
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.LogConsumeEnabled = true

	require.NoError(t, mainDB.AutoMigrate(&User{}, &VipDailyConsumption{}, &DailySummary{}, &Option{}))
	require.NoError(t, logDB.AutoMigrate(&Log{}, &CreditLogSnapshot{}))

	t.Cleanup(func() {
		DB, LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
		common.LogConsumeEnabled = prevLogConsume
	})
	return mainDB, logDB
}

func r001SeedSnapshot(t *testing.T, logDB *gorm.DB, logId, userId int, quota int, createdAt int64) {
	t.Helper()
	require.NoError(t, logDB.Create(&CreditLogSnapshot{
		LogId: logId, RequestId: "r", UserId: userId, CycleNo: 1, Quota: quota, CreatedAt: createdAt,
	}).Error)
}

// CP07-01/05：Upsert 的 DoUpdates 必须含 credited_quota（重跑幂等覆盖写，不残留旧值）。
func TestR001VipDailyUpsertIncludesCreditedQuota(t *testing.T) {
	mainDB, _ := r001StatModelDB(t)

	require.NoError(t, UpsertVipDailyConsumption([]VipDailyConsumption{
		{UserId: 1, StatDate: "2026-12-01", Quota: 100, CreditedQuota: 60},
	}))
	var row VipDailyConsumption
	require.NoError(t, mainDB.Where("user_id = ? AND stat_date = ?", 1, "2026-12-01").First(&row).Error)
	assert.Equal(t, int64(60), row.CreditedQuota)

	// 重跑：credited_quota 必须随 upsert 更新（不回残留旧值）
	require.NoError(t, UpsertVipDailyConsumption([]VipDailyConsumption{
		{UserId: 1, StatDate: "2026-12-01", Quota: 120, CreditedQuota: 90},
	}))
	require.NoError(t, mainDB.Where("user_id = ? AND stat_date = ?", 1, "2026-12-01").First(&row).Error)
	assert.Equal(t, int64(90), row.CreditedQuota, "upsert 必须覆盖 credited_quota")
	assert.Equal(t, int64(120), row.Quota, "原 Quota 口径保持不变")
}

// CP07-02：批任务同窗聚合侧表（consume 正 + refund 负 + 跨日边界），与旧 quota 列隔离。
func TestR001RunVipDailyStatAggregatesSnapshot(t *testing.T) {
	mainDB, logDB := r001StatModelDB(t)
	const statDate = "2026-12-01"
	dayStart, dayEnd := r001DayRange(statDate)

	// 用户 1：consume 100 + refund 40（同日）→ credited 净额 60
	r001SeedSnapshot(t, logDB, 1, 1, 100, dayStart+100)
	r001SeedSnapshot(t, logDB, 2, 1, -40, dayStart+200)
	// 跨日边界：上一日尾秒与下一日首秒
	r001SeedSnapshot(t, logDB, 3, 2, 999, dayStart-1)
	r001SeedSnapshot(t, logDB, 4, 3, 777, dayEnd+1)

	inserted, err := RunVipDailyStat(statDate)
	require.NoError(t, err)
	assert.GreaterOrEqual(t, inserted, 1)

	var u1 VipDailyConsumption
	require.NoError(t, mainDB.Where("user_id = ? AND stat_date = ?", 1, statDate).First(&u1).Error)
	assert.Equal(t, int64(60), u1.CreditedQuota, "侧行净额=100-40=60")

	// 跨日边界用户不得串入当天
	var boundaryCount int64
	require.NoError(t, mainDB.Model(&VipDailyConsumption{}).
		Where("stat_date = ? AND user_id IN ?", statDate, []int{2, 3}).Count(&boundaryCount).Error)
	assert.Equal(t, int64(0), boundaryCount, "窗口边界外侧行不得归入")
}

// CP07-02b：侧表 only（用户无 logs 消耗只有侧行）→ credited_quota 仍入库，不因原 Quota=0 被跳过。
func TestR001RunVipDailyStatSnapshotOnlyUser(t *testing.T) {
	mainDB, logDB := r001StatModelDB(t)
	const statDate = "2026-12-01"
	dayStart, _ := r001DayRange(statDate)

	r001SeedSnapshot(t, logDB, 1, 7, 500, dayStart+50)

	_, err := RunVipDailyStat(statDate)
	require.NoError(t, err)
	var row VipDailyConsumption
	err = mainDB.Where("user_id = ? AND stat_date = ?", 7, statDate).First(&row).Error
	require.NoError(t, err, "只有侧行消耗的用户也必须落 credited_quota 行")
	assert.Equal(t, int64(500), row.CreditedQuota)
}

// CP07-03：侧表查询失败必须上抛（不吞错写 0、不落行）。
func TestR001RunVipDailyStatSnapshotErrorPropagates(t *testing.T) {
	mainDB, logDB := r001StatModelDB(t)
	const statDate = "2026-12-01"
	// 破坏侧表结构使聚合查询失败
	require.NoError(t, logDB.Exec(`ALTER TABLE credit_log_snapshot RENAME TO credit_log_snapshot_broken`).Error)
	defer func() {
		_ = logDB.Exec(`ALTER TABLE credit_log_snapshot_broken RENAME TO credit_log_snapshot`).Error
	}()

	_, err := RunVipDailyStat(statDate)
	assert.Error(t, err, "侧表查询失败必须向上报错")

	var count int64
	require.NoError(t, mainDB.Model(&VipDailyConsumption{}).Where("stat_date = ?", statDate).Count(&count).Error)
	assert.Equal(t, int64(0), count, "失败不得落任何行")
}
