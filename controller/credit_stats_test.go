// R-012 合并测试文件（测试A，2026-12-23）：由 credit_stats_test.go(已有) + credit_stats_r001_test.go + credit_stats_r002_test.go + credit_stats_cr002_test.go + credit_stats_r004_outstanding_test.go + credit_stats_r009_test.go + credit_stats_r010_test.go + credit_stats_t003b_test.go + credit_stats_t007b_test.go + credit_stats_ch_r003_test.go 合并而来。
// 只合并未改断言语义；生产代码零改动。
package controller

import (
	"encoding/json"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"
)

// ===== 原 credit_stats_test.go =====
// 充值-授信统计顶部卡片的取数口径测试。
//
// 覆盖三组容易出错的约定：
//  1. 充值 / 赠送的「今天走 logs、历史走汇总表」切分 —— 切错会双算（同一笔钱既在汇总表
//     又在 logs 被统计到）或漏算（今天登记的充值当天看不到）。
//  2. 授信 / 回款只认 credit_records，不读 logs 与 vip_daily_consumptions。
//  3. 剩余应收 / 未回款授信金额是全时间口径，不随时间筛选变化，且都不为负。

func setupCreditStatsTestDB(t *testing.T) *gorm.DB {
	t.Helper()

	gin.SetMode(gin.TestMode)
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	model.DB = db
	model.LOG_DB = db

	require.NoError(t, db.AutoMigrate(
		&model.User{}, &model.Log{}, &model.VipDailyConsumption{}, &model.CreditRecord{},
		&model.CreditLogSnapshot{},
	))

	t.Cleanup(func() {
		if sqlDB, err := db.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	return db
}

// seedCreditManageLog 写一条管理员额度日志（充值 / 赠送共用 recharge_input_amount 列）。
func seedCreditManageLog(t *testing.T, db *gorm.DB, userID int, quotaType string, amount float64, createdAt int64) {
	t.Helper()
	opType := model.OperationTypeQuota
	qt := quotaType
	amt := amount
	require.NoError(t, db.Create(&model.Log{
		UserId:              userID,
		Type:                model.LogTypeManage,
		OperationType:       &opType,
		QuotaType:           &qt,
		RechargeInputAmount: &amt,
		CreatedAt:           createdAt,
	}).Error)
}

// seedCreditRecord 写一条授信 / 回款流水。GORM 的 autoCreateTime 不会覆盖非零 CreatedAt，
// 所以这里能精确控制流水落在哪一天。
func seedCreditRecord(t *testing.T, db *gorm.DB, userID, recordType int, amount float64, createdAt int64) {
	t.Helper()
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId:    userID,
		Type:      recordType,
		Amount:    amount,
		CreatedAt: createdAt,
	}).Error)
}

// seedConsumeLog 写一条消耗日志（净消耗口径的正向部分）。
func seedConsumeLog(t *testing.T, db *gorm.DB, userID int, quota int, createdAt int64) {
	t.Helper()
	require.NoError(t, db.Create(&model.Log{
		UserId:    userID,
		Type:      model.LogTypeConsume,
		Quota:     quota,
		CreatedAt: createdAt,
	}).Error)
}

// seedCreditSnapshot 写一条授信消耗侧行（T-007 后今日授信消耗只认侧表）。
func seedCreditSnapshot(t *testing.T, db *gorm.DB, logID, userID, quota int, createdAt int64) {
	t.Helper()
	require.NoError(t, db.Create(&model.CreditLogSnapshot{
		LogId: logID, RequestId: fmt.Sprintf("seed-%d", logID), UserId: userID,
		CycleNo: 1, Quota: quota, CreatedAt: createdAt,
	}).Error)
}

func TestSplitCreditRangeBoundaries(t *testing.T) {
	today := time.Now().Format("2006-01-02")
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	weekAgo := time.Now().AddDate(0, 0, -6).Format("2006-01-02")
	tomorrow := time.Now().AddDate(0, 0, 1).Format("2006-01-02")

	cases := []struct {
		name       string
		start, end string
		wantStart  string
		wantEnd    string
		wantToday  bool
	}{
		{
			// 区间完全是历史：全部走汇总表，不碰 logs
			name: "past only", start: weekAgo, end: yesterday,
			wantStart: weekAgo, wantEnd: yesterday, wantToday: false,
		},
		{
			// 只选今天：汇总表没有今天这行，只能查 logs
			name: "today only", start: today, end: today,
			wantStart: "", wantEnd: "", wantToday: true,
		},
		{
			// 近 7 天：汇总表查到昨天为止，今天那段补 logs
			name: "spans today", start: weekAgo, end: today,
			wantStart: weekAgo, wantEnd: yesterday, wantToday: true,
		},
		{
			// 终点在未来：汇总表同样只能到昨天，不会多查出什么
			name: "ends in future", start: weekAgo, end: tomorrow,
			wantStart: weekAgo, wantEnd: yesterday, wantToday: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotStart, gotEnd, gotToday := splitCreditRange(tc.start, tc.end)
			assert.Equal(t, tc.wantStart, gotStart)
			assert.Equal(t, tc.wantEnd, gotEnd)
			assert.Equal(t, tc.wantToday, gotToday)
		})
	}
}

// 「今天」档位：汇总表里没有今天的行，充值 / 赠送必须全部来自 logs，
// 授信 / 回款必须来自 credit_records。
func TestCreditSummaryTodayReadsLogsAndRecords(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	today := time.Now().Format("2006-01-02")
	now := time.Now().Unix()

	seedCreditManageLog(t, db, 1, model.QuotaTypeRecharge, 100, now)
	seedCreditManageLog(t, db, 1, model.QuotaTypeGift, 20, now)
	seedCreditRecord(t, db, 2, model.CreditRecordTypeCredit, 500, now)
	seedCreditRecord(t, db, 2, model.CreditRecordTypeRepayment, 200, now)

	resp := callCreditSummary(t, today, today)

	assert.InDelta(t, 100, resp.RechargeAmount, 1e-9)
	assert.InDelta(t, 20, resp.GiftAmount, 1e-9)
	assert.InDelta(t, 500, resp.CreditAmount, 1e-9)
	assert.InDelta(t, 200, resp.RepaymentAmount, 1e-9)
	// 未回款 = 授信 - 回款
	assert.InDelta(t, 300, resp.OutstandingCredit, 1e-9)
}

// 授信走 credit_records 而不是 logs：授信操作会同时往 logs 写一条审计记录（双写），
// 如果卡片还从 logs 读就会把同一笔授信算两遍。
func TestCreditSummaryIgnoresCreditLogs(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	today := time.Now().Format("2006-01-02")
	now := time.Now().Unix()

	// 一笔 500 的授信：credit_records 一行 + logs 一行审计（线上就是这样双写的）
	seedCreditRecord(t, db, 1, model.CreditRecordTypeCredit, 500, now)
	seedCreditManageLog(t, db, 1, model.QuotaTypeCredit, 500, now)

	resp := callCreditSummary(t, today, today)
	assert.InDelta(t, 500, resp.CreditAmount, 1e-9)
}

// 跨天区间：充值的昨天那段来自汇总表、今天那段来自 logs，两段相加且互不重复。
// 这里特意让昨天的 logs 也留有记录（真实环境 cron 落盘后 logs 并不会删除），
// 验证历史段不会被 logs 二次计入。
func TestCreditSummaryMergesHistoryAndToday(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	todayStr := time.Now().Format("2006-01-02")
	yesterdayStr := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	yesterdayTs := time.Now().AddDate(0, 0, -1).Unix()
	now := time.Now().Unix()

	// 昨天的充值：已被 cron 落盘到汇总表，同时 logs 里原始记录仍在
	require.NoError(t, db.Create(&model.VipDailyConsumption{
		UserId: 1, StatDate: yesterdayStr, RechargeAmount: 1000,
	}).Error)
	seedCreditManageLog(t, db, 1, model.QuotaTypeRecharge, 1000, yesterdayTs)

	// 昨天的授信 / 回款：credit_records 是实时表，不存在「落盘」概念
	seedCreditRecord(t, db, 1, model.CreditRecordTypeCredit, 300, yesterdayTs)
	seedCreditRecord(t, db, 1, model.CreditRecordTypeRepayment, 100, yesterdayTs)

	// 今天：充值只在 logs，授信在 credit_records
	seedCreditManageLog(t, db, 1, model.QuotaTypeRecharge, 50, now)
	seedCreditRecord(t, db, 1, model.CreditRecordTypeCredit, 200, now)

	resp := callCreditSummary(t, yesterdayStr, todayStr)

	// 充值：昨天 1000（汇总表）+ 今天 50（logs），昨天的 logs 不得被重复计入
	assert.InDelta(t, 1050, resp.RechargeAmount, 1e-9)
	assert.InDelta(t, 500, resp.CreditAmount, 1e-9)
	assert.InDelta(t, 100, resp.RepaymentAmount, 1e-9)
	// 未回款是全时间口径：(300+200) - 100 = 400
	assert.InDelta(t, 400, resp.OutstandingCredit, 1e-9)
}

// 区间不含今天：今天的 logs 再多也不能漏进历史查询。
func TestCreditSummaryExcludesTodayWhenOutOfRange(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	yesterdayStr := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	twoDaysAgo := time.Now().AddDate(0, 0, -2).Format("2006-01-02")

	require.NoError(t, db.Create(&model.VipDailyConsumption{
		UserId: 1, StatDate: yesterdayStr, RechargeAmount: 700,
	}).Error)
	// 今天有一笔大额充值，但查询区间是 [前天, 昨天]，不该出现在结果里
	seedCreditManageLog(t, db, 1, model.QuotaTypeRecharge, 99999, time.Now().Unix())

	resp := callCreditSummary(t, twoDaysAgo, yesterdayStr)
	assert.InDelta(t, 700, resp.RechargeAmount, 1e-9)
}

// 剩余应收与未回款授信都按业务约定不为负：回款多于授信 / 多于消耗时显示 0 而不是负数。
func TestCreditSummaryNeverNegative(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	today := time.Now().Format("2006-01-02")
	now := time.Now().Unix()

	seedCreditRecord(t, db, 1, model.CreditRecordTypeCredit, 100, now)
	seedCreditRecord(t, db, 1, model.CreditRecordTypeRepayment, 250, now)

	resp := callCreditSummary(t, today, today)
	assert.InDelta(t, 0, resp.OutstandingCredit, 1e-9)
	// 该用户没有任何消耗，总消耗 0 - 回款 250 为负，应收应落到 0
	assert.InDelta(t, 0, resp.Receivable, 1e-9)
}

// 剩余应收 = 授信客户的累计消耗（历史汇总表 + 今天 logs，按 quota/QuotaPerUnit 折算）
// - 总回款，且与未回款授信一样不随时间筛选变化。
func TestCreditSummaryReceivable(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	todayStr := time.Now().Format("2006-01-02")
	yesterdayStr := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	weekAgoStr := time.Now().AddDate(0, 0, -6).Format("2006-01-02")
	now := time.Now().Unix()

	// 固定换算参数，避免测试依赖站点配置
	originalQuotaPerUnit := common.QuotaPerUnit
	t.Cleanup(func() { common.QuotaPerUnit = originalQuotaPerUnit })
	common.QuotaPerUnit = 500_000.0

	// 用户 1 是授信客户，用户 2 不是 —— 用户 2 的消耗不能进应收
	seedCreditRecord(t, db, 1, model.CreditRecordTypeCredit, 1000, now)
	seedCreditRecord(t, db, 1, model.CreditRecordTypeRepayment, 400, now)

	// 用户 1 的历史消耗（汇总表，截至昨天）：2 天共 1_000_000 quota = 2
	// 旧：Quota 列（普通消耗口径）；新：CreditedQuota（授信消耗历史段读 credited_quota，T-007）
	require.NoError(t, db.Create(&model.VipDailyConsumption{
		UserId: 1, StatDate: weekAgoStr, CreditedQuota: 500_000,
	}).Error)
	require.NoError(t, db.Create(&model.VipDailyConsumption{
		UserId: 1, StatDate: yesterdayStr, CreditedQuota: 500_000,
	}).Error)
	// 用户 1 今天的消耗：logs 原始行 + 侧行（今日授信消耗只认侧表）
	seedConsumeLog(t, db, 1, 250_000, now)
	seedCreditSnapshot(t, db, 100, 1, 250_000, now)

	// 噪声：非授信客户的消耗（汇总表 + 今天 logs）都不应计入
	require.NoError(t, db.Create(&model.VipDailyConsumption{
		UserId: 2, StatDate: yesterdayStr, Quota: 9_000_000,
	}).Error)
	seedConsumeLog(t, db, 2, 9_000_000, now)

	// 2.5 - 400 为负 → 先验证不为负的兜底，再换一组能算出正值的回款额
	resp := callCreditSummary(t, todayStr, todayStr)
	assert.InDelta(t, 0, resp.Receivable, 1e-9)

	// 把回款改成 1：2.5 - 1 = 1.5
	require.NoError(t, db.Model(&model.CreditRecord{}).
		Where("type = ?", model.CreditRecordTypeRepayment).
		Update("amount", 1).Error)

	// 三种时间档位，应收都应相同（全时间口径）
	for _, r := range [][2]string{
		{todayStr, todayStr},
		{weekAgoStr, todayStr},
		{weekAgoStr, yesterdayStr},
	} {
		resp := callCreditSummary(t, r[0], r[1])
		assert.InDelta(t, 1.5, resp.Receivable, 1e-9, "range %s~%s", r[0], r[1])
	}
}

// 未回款授信是全时间口径：不随 start_date/end_date 变化 —— 换任何时间档位都是同一个值。
func TestCreditSummaryOutstandingIgnoresDateFilter(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	todayStr := time.Now().Format("2006-01-02")
	yesterdayStr := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	weekAgoStr := time.Now().AddDate(0, 0, -6).Format("2006-01-02")

	// 一周前：授信 600、回款 100
	weekAgoTs := time.Now().AddDate(0, 0, -6).Unix()
	seedCreditRecord(t, db, 1, model.CreditRecordTypeCredit, 600, weekAgoTs)
	seedCreditRecord(t, db, 1, model.CreditRecordTypeRepayment, 100, weekAgoTs)
	// 昨天：授信 400、回款 300
	yesterdayTs := time.Now().AddDate(0, 0, -1).Unix()
	seedCreditRecord(t, db, 1, model.CreditRecordTypeCredit, 400, yesterdayTs)
	seedCreditRecord(t, db, 1, model.CreditRecordTypeRepayment, 300, yesterdayTs)
	// 今天：授信 300、回款 50
	now := time.Now().Unix()
	seedCreditRecord(t, db, 1, model.CreditRecordTypeCredit, 300, now)
	seedCreditRecord(t, db, 1, model.CreditRecordTypeRepayment, 50, now)

	// (600+400+300) - (100+300+50) = 850
	const wantOutstanding = 850.0

	for _, r := range [][2]string{
		{todayStr, todayStr},
		{weekAgoStr, todayStr},
		{weekAgoStr, yesterdayStr},
	} {
		resp := callCreditSummary(t, r[0], r[1])
		assert.InDelta(t, wantOutstanding, resp.OutstandingCredit, 1e-9,
			"range %s~%s", r[0], r[1])
	}
}

// credit_records 为空（功能刚上线、还没录入过）时四个金额与两个全时间口径都应为 0，
// 而不是报错或读出 logs 里的历史授信。
func TestCreditSummaryWithoutCreditRecords(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	today := time.Now().Format("2006-01-02")

	// logs 里有授信审计记录，但 credit_records 空 —— 卡片只认新表
	seedCreditManageLog(t, db, 1, model.QuotaTypeCredit, 700, time.Now().Unix())

	resp := callCreditSummary(t, today, today)
	assert.InDelta(t, 0, resp.CreditAmount, 1e-9)
	assert.InDelta(t, 0, resp.RepaymentAmount, 1e-9)
	assert.InDelta(t, 0, resp.OutstandingCredit, 1e-9)
	assert.InDelta(t, 0, resp.Receivable, 1e-9)
}

// callCreditSummary 发一次 summary 请求并解出 data 段。
func callCreditSummary(t *testing.T, startDate, endDate string) creditStatsSummaryResp {
	t.Helper()
	router := gin.New()
	router.GET("/api/credit_stats/summary", GetCreditStatsSummary)

	req := httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/api/credit_stats/summary?start_date=%s&end_date=%s", startDate, endDate), nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var body struct {
		Success bool                   `json:"success"`
		Data    creditStatsSummaryResp `json:"data"`
	}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &body))
	require.True(t, body.Success, w.Body.String())
	return body.Data
}

// 授信用户口径 = 有过任何授信或回款记录的用户：授信后全额冲回（净额 0）、
// 只有回款记录的用户，消耗都要计入剩余应收与消耗授信金额。
func TestCreditSummaryConsumptionCountsAllRecordUsers(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	todayStr := time.Now().Format("2006-01-02")
	yesterdayStr := time.Now().AddDate(0, 0, -1).Format("2006-01-02")
	weekAgoStr := time.Now().AddDate(0, 0, -6).Format("2006-01-02")
	now := time.Now().Unix()

	originalQuotaPerUnit := common.QuotaPerUnit
	t.Cleanup(func() { common.QuotaPerUnit = originalQuotaPerUnit })
	common.QuotaPerUnit = 500_000.0

	// 用户 1：授信 100 后全额冲回，净额 0
	seedCreditRecord(t, db, 1, model.CreditRecordTypeCredit, 100, now)
	seedCreditRecord(t, db, 1, model.CreditRecordTypeCredit, -100, now)
	// 用户 2：只有回款记录
	seedCreditRecord(t, db, 2, model.CreditRecordTypeRepayment, 1, now)

	// 一周前各消耗 1（汇总表），今天用户 1 再消耗 0.5（logs+侧行）
	// 旧：Quota 列；新：CreditedQuota（授信消耗历史段读 credited_quota，T-007）
	require.NoError(t, db.Create(&model.VipDailyConsumption{UserId: 1, StatDate: weekAgoStr, CreditedQuota: 500_000}).Error)
	require.NoError(t, db.Create(&model.VipDailyConsumption{UserId: 2, StatDate: weekAgoStr, CreditedQuota: 500_000}).Error)
	seedConsumeLog(t, db, 1, 250_000, now)
	seedCreditSnapshot(t, db, 101, 1, 250_000, now)
	// 噪声：没有任何授信 / 回款记录的用户
	require.NoError(t, db.Create(&model.VipDailyConsumption{UserId: 3, StatDate: weekAgoStr, Quota: 9_000_000}).Error)
	seedConsumeLog(t, db, 3, 9_000_000, now)

	// 剩余应收全时间：(1 + 0.5 + 1) - 回款 1 = 1.5，与时间筛选无关
	// 消耗授信金额随时间筛选：只选今天 = 0.5；近 7 天 = 2.5；截至昨天 = 2
	for _, tc := range []struct {
		start, end      string
		wantConsumption float64
	}{
		{todayStr, todayStr, 0.5},
		{weekAgoStr, todayStr, 2.5},
		{weekAgoStr, yesterdayStr, 2},
	} {
		resp := callCreditSummary(t, tc.start, tc.end)
		assert.InDelta(t, tc.wantConsumption, resp.CreditConsumption, 1e-9, "range %s~%s", tc.start, tc.end)
		assert.InDelta(t, 1.5, resp.Receivable, 1e-9, "range %s~%s", tc.start, tc.end)
	}
}

// 汇总表：新增的总授信消耗 / 剩余应收列按用户计算（剩余应收逐用户不为负），
// 汇总条合计整个筛选范围，排序作用于全部行后再分页。
func TestCreditDetailsSummaryConsumptionAndSort(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	weekAgoStr := time.Now().AddDate(0, 0, -6).Format("2006-01-02")
	now := time.Now().Unix()

	originalQuotaPerUnit := common.QuotaPerUnit
	t.Cleanup(func() { common.QuotaPerUnit = originalQuotaPerUnit })
	common.QuotaPerUnit = 500_000.0

	for _, u := range []model.User{{Id: 1, Username: "u1", AffCode: "a1"}, {Id: 2, Username: "u2", AffCode: "a2"}, {Id: 3, Username: "u3", AffCode: "a3"}} {
		require.NoError(t, db.Create(&u).Error)
	}
	// 用户 1：消耗 3，回款 1 → 剩余应收 2
	seedCreditRecord(t, db, 1, model.CreditRecordTypeCredit, 10, now)
	seedCreditRecord(t, db, 1, model.CreditRecordTypeRepayment, 1, now)
	// 旧：Quota 列；新：CreditedQuota（授信消耗历史段读 credited_quota，T-007）
	require.NoError(t, db.Create(&model.VipDailyConsumption{UserId: 1, StatDate: weekAgoStr, CreditedQuota: 1_000_000}).Error)
	seedConsumeLog(t, db, 1, 500_000, now)
	seedCreditSnapshot(t, db, 102, 1, 500_000, now)
	// 用户 2：消耗 1，回款 5 → 剩余应收 0（不为负）
	seedCreditRecord(t, db, 2, model.CreditRecordTypeCredit, 20, now)
	seedCreditRecord(t, db, 2, model.CreditRecordTypeRepayment, 5, now)
	require.NoError(t, db.Create(&model.VipDailyConsumption{UserId: 2, StatDate: weekAgoStr, CreditedQuota: 500_000}).Error)
	// 用户 3：消耗 6，无回款 → 剩余应收 6
	seedCreditRecord(t, db, 3, model.CreditRecordTypeCredit, 5, now)
	seedConsumeLog(t, db, 3, 3_000_000, now)
	seedCreditSnapshot(t, db, 103, 3, 3_000_000, now)

	body := callCreditDetailsSummary(t, "sort_by=receivable&sort_dir=desc&page=1&page_size=2")
	require.Len(t, body.Rows, 2)
	assert.Equal(t, int64(3), body.Total)
	assert.Equal(t, []int{3, 1}, []int{body.Rows[0].UserId, body.Rows[1].UserId})
	assert.InDelta(t, 6, body.Rows[0].TotalConsumption, 1e-9)
	assert.InDelta(t, 3, body.Rows[1].TotalConsumption, 1e-9)
	assert.InDelta(t, 2, body.Rows[1].Receivable, 1e-9)
	// 合计覆盖全部 3 行而不是当前页：消耗 3+1+6，应收 2+0+6
	assert.InDelta(t, 10, body.SummaryConsumption, 1e-9)
	assert.InDelta(t, 8, body.SummaryReceivable, 1e-9)

	// 升序第二页拿到的是排在最后的用户 3
	body = callCreditDetailsSummary(t, "sort_by=receivable&sort_dir=asc&page=2&page_size=2")
	require.Len(t, body.Rows, 1)
	assert.Equal(t, 3, body.Rows[0].UserId)

	// 按总授信升序：5(u3) < 10(u1) < 20(u2)
	body = callCreditDetailsSummary(t, "sort_by=total_credit&sort_dir=asc&page=1&page_size=10")
	require.Len(t, body.Rows, 3)
	assert.Equal(t, []int{3, 1, 2}, []int{body.Rows[0].UserId, body.Rows[1].UserId, body.Rows[2].UserId})

	// 非白名单排序列回落到默认 id DESC
	body = callCreditDetailsSummary(t, "sort_by=username&page=1&page_size=10")
	require.Len(t, body.Rows, 3)
	assert.Equal(t, []int{3, 2, 1}, []int{body.Rows[0].UserId, body.Rows[1].UserId, body.Rows[2].UserId})
}

// 累计总消耗取 users.used_quota（账户生命周期累计已用额度）/ QuotaPerUnit，
// 不读 vip_daily_consumptions.credited_quota 的历史口径，也不影响总授信消耗与合计。
func TestCreditDetailsSummaryCumulativeConsumptionUsesUsedQuota(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	now := time.Now().Unix()
	yesterday := time.Now().AddDate(0, 0, -1).Format("2006-01-02")

	originalQuotaPerUnit := common.QuotaPerUnit
	t.Cleanup(func() { common.QuotaPerUnit = originalQuotaPerUnit })
	common.QuotaPerUnit = 500_000.0

	for _, u := range []model.User{
		{Id: 1, Username: "u1", AffCode: "a1", UsedQuota: 1_500_000},
		{Id: 2, Username: "u2", AffCode: "a2", UsedQuota: 300_000},
	} {
		require.NoError(t, db.Create(&u).Error)
	}
	seedCreditRecord(t, db, 1, model.CreditRecordTypeCredit, 10, now)
	seedCreditRecord(t, db, 2, model.CreditRecordTypeCredit, 20, now)
	// 干扰项：历史授信消耗与今天快照都不应进入累计总消耗列。
	require.NoError(t, db.Create(&model.VipDailyConsumption{
		UserId: 1, StatDate: yesterday, Quota: 4_000_000, CreditedQuota: 500_000,
	}).Error)
	seedConsumeLog(t, db, 1, 500_000, now)
	seedCreditSnapshot(t, db, 301, 1, 500_000, now)

	body := callCreditDetailsSummary(t, "page=1&page_size=10")
	require.Len(t, body.Rows, 2)
	byID := map[int]creditSummaryRow{}
	for _, row := range body.Rows {
		byID[row.UserId] = row
	}
	assert.InDelta(t, 3, byID[1].CumulativeConsumption, 1e-9, "u1 used_quota 1,500,000 / 500,000")
	assert.InDelta(t, 0.6, byID[2].CumulativeConsumption, 1e-9, "u2 used_quota 300,000 / 500,000")
	assert.InDelta(t, 2, byID[1].TotalConsumption, 1e-9, "总授信消耗口径不变：历史 1 + 今日快照 1")
	assert.InDelta(t, 2, body.SummaryConsumption, 1e-9, "黄条合计不含累计总消耗")

	// 当前授信视图不返回累计总消耗字段（该 Tab 不显示此列）。
	require.NoError(t, db.Model(&model.CreditRecord{}).Where("user_id = ?", 1).Update("cycle_no", 1).Error)
	raw := cr002SummaryRaw(t, "view=current&page=1&page_size=20")
	rowsAny, ok := raw["rows"].([]any)
	require.True(t, ok)
	require.Len(t, rowsAny, 1)
	row, ok := rowsAny[0].(map[string]any)
	require.True(t, ok)
	_, hasCumulative := row["cumulative_consumption"]
	assert.False(t, hasCumulative, "current 视图应省略 cumulative_consumption")
	_, hasTotalConsumption := row["total_consumption"]
	assert.False(t, hasTotalConsumption, "current 视图应继续省略 total_consumption")
}

// 明细表：本月授信消耗按月拆分（历史月走汇总表，本月含今天 logs）；
// 只有消耗、无授信回款且不欠款的月份也要出现。
func TestCreditDetailsMonthlyConsumption(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	now := time.Now()
	thisMonth := now.Format("2006-01")
	lastMonthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).AddDate(0, -1, 0)
	lastMonth := lastMonthStart.Format("2006-01")

	originalQuotaPerUnit := common.QuotaPerUnit
	t.Cleanup(func() { common.QuotaPerUnit = originalQuotaPerUnit })
	common.QuotaPerUnit = 500_000.0

	require.NoError(t, db.Create(&model.User{Id: 1, Username: "u1", AffCode: "a1"}).Error)
	// 上月：授信 10、回款 10（结清）；本月没有任何授信 / 回款流水
	seedCreditRecord(t, db, 1, model.CreditRecordTypeCredit, 10, lastMonthStart.Unix())
	seedCreditRecord(t, db, 1, model.CreditRecordTypeRepayment, 10, lastMonthStart.Unix())
	// 上月消耗 1（汇总表），本月：今天 logs 消耗 0.5
	// 旧：Quota 列；新：CreditedQuota（授信消耗历史段读 credited_quota，T-007）
	require.NoError(t, db.Create(&model.VipDailyConsumption{
		UserId: 1, StatDate: lastMonthStart.Format("2006-01-02"), CreditedQuota: 500_000,
	}).Error)
	seedConsumeLog(t, db, 1, 250_000, now.Unix())
	seedCreditSnapshot(t, db, 104, 1, 250_000, now.Unix())

	body := callCreditDetailsMonthly(t, lastMonth, thisMonth)
	got := map[string]float64{}
	for _, r := range body.Rows {
		got[r.Month] = r.MonthConsumption
	}
	// 本月只有消耗，没有授信回款且月初月末不欠款，也必须保留这一行
	assert.Equal(t, map[string]float64{lastMonth: 1, thisMonth: 0.5}, got)
	assert.InDelta(t, 1.5, body.SummaryConsumption, 1e-9)
}

type creditDetailsSummaryBody struct {
	Rows               []creditSummaryRow `json:"rows"`
	Total              int64              `json:"total"`
	SummaryConsumption float64            `json:"summary_consumption"`
	SummaryReceivable  float64            `json:"summary_receivable"`
}

func callCreditDetailsSummary(t *testing.T, query string) creditDetailsSummaryBody {
	t.Helper()
	router := gin.New()
	router.GET("/api/credit_stats/details_summary", GetCreditDetailsSummary)

	req := httptest.NewRequest(http.MethodGet, "/api/credit_stats/details_summary?"+query, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var body struct {
		Success bool                     `json:"success"`
		Data    creditDetailsSummaryBody `json:"data"`
	}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &body))
	require.True(t, body.Success, w.Body.String())
	return body.Data
}

type creditDetailsMonthlyBody struct {
	Rows               []creditMonthlyRow `json:"rows"`
	SummaryConsumption float64            `json:"summary_consumption"`
}

func callCreditDetailsMonthly(t *testing.T, startMonth, endMonth string) creditDetailsMonthlyBody {
	t.Helper()
	router := gin.New()
	router.GET("/api/credit_stats/details_monthly", GetCreditDetailsMonthly)

	req := httptest.NewRequest(http.MethodGet, fmt.Sprintf(
		"/api/credit_stats/details_monthly?start_month=%s&end_month=%s&page_size=100", startMonth, endMonth), nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())

	var body struct {
		Success bool                     `json:"success"`
		Data    creditDetailsMonthlyBody `json:"data"`
	}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &body))
	require.True(t, body.Success, w.Body.String())
	return body.Data
}

// ===== 来自 credit_stats_r001_test.go =====
// R-001 T-003 回款/结清/处置控制器验收测试（测试A，2026-12-16）。
//
// 被测：controller/credit_stats.go —— CreateCreditRepayment / CreateCreditDisposal /
// GetCreditRepaymentRecords / 报表未结清口径；router/api-router.go 权限矩阵（真实既有中间件）。
// 契约依据：D:\test\契约-授信.md v1.0（冻结）§3/§4/§5/§6；验收准备 D:\test\验收准备-授信-测试A-T003.md CP-01~20。
//
// 只写测试：不改生产、不改既有断言、不 commit/push。
// 环境：私有内存 SQLite 替换 model.DB/LOG_DB（同包既有 setup 模式，顺序执行）。

func setupR001CreditStatsDB(t *testing.T) *gorm.DB {
	t.Helper()
	gin.SetMode(gin.TestMode)
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	common.BatchUpdateEnabled = false

	dsn := fmt.Sprintf("file:%s?mode=memory&cache=shared", strings.ReplaceAll(t.Name(), "/", "_"))
	db, err := gorm.Open(sqlite.Open(dsn), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	model.DB, model.LOG_DB = db, db

	require.NoError(t, db.AutoMigrate(
		&model.User{}, &model.Log{}, &model.VipDailyConsumption{}, &model.CreditRecord{},
		&model.CasbinRule{}, &model.AuthzRole{}, &model.CreditLogSnapshot{}, &model.Option{},
	))
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// r001SeedCreditRound 直接种授信/回款流水（T-004 落地前 cycle_no 由测试构造）。
func r001SeedCreditRound(t *testing.T, db *gorm.DB, userId int, cycleNo int, rows ...*model.CreditRecord) {
	t.Helper()
	for _, r := range rows {
		r.UserId, r.CycleNo = userId, cycleNo
		require.NoError(t, db.Create(r).Error)
	}
}

func r001SeedUser(t *testing.T, db *gorm.DB, id, role int) {
	t.Helper()
	require.NoError(t, db.Create(&model.User{
		Id: id, Username: fmt.Sprintf("u%d", id), AffCode: fmt.Sprintf("u%d", id), Role: role,
	}).Error)
}

func r001F(v float64) *float64 { return &v }
func r001I(v int) *int         { return &v }

func r001Post(t *testing.T, db *gorm.DB, path string, body string, setID, setRole int) (*httptest.ResponseRecorder, map[string]interface{}) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	if setID > 0 {
		c.Set("id", setID)
		c.Set("role", setRole)
	}
	switch path {
	case "/api/credit_stats/repayment":
		CreateCreditRepayment(c)
	case "/api/credit_stats/disposal":
		CreateCreditDisposal(c)
	}
	var resp map[string]interface{}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	return w, resp
}

func r001CreditRows(t *testing.T, db *gorm.DB, userId int) []model.CreditRecord {
	t.Helper()
	var rows []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", userId).Order("id").Find(&rows).Error)
	return rows
}

// CP-01：repayment 参数校验 400，零写入。
func TestR001CreditRepaymentParamValidation(t *testing.T) {
	db := setupR001CreditStatsDB(t)
	r001SeedUser(t, db, 1, common.RoleAdminUser)
	r001SeedUser(t, db, 9, common.RoleCommonUser)
	r001SeedCreditRound(t, db, 9, 1, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 100})

	cases := []struct {
		name string
		body string
	}{
		{"缺 business_no", `{"user_id":9,"amount":40}`},
		{"空 business_no", `{"user_id":9,"amount":40,"business_no":"  "}`},
		{"user_id 0", `{"user_id":0,"amount":40,"business_no":"R-1"}`},
		{"amount 0", `{"user_id":9,"amount":0,"business_no":"R-1"}`},
		{"amount NaN", `{"user_id":9,"amount":NaN,"business_no":"R-1"}`},
		{"amount Inf", `{"user_id":9,"amount":+Inf,"business_no":"R-1"}`},
		{"amount 超上限", `{"user_id":9,"amount":2000000000,"business_no":"R-1"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := r001Post(t, db, "/api/credit_stats/repayment", tc.body, 1, common.RoleAdminUser)
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}
	assert.Len(t, r001CreditRows(t, db, 9), 1, "参数校验失败不得写入流水")
}

// CP-02：无当前未结清轮 403 CREDIT_NO_ACTIVE_ROUND（从未授信 / 已结清），零写入。
func TestR001CreditRepaymentNoActiveRound(t *testing.T) {
	db := setupR001CreditStatsDB(t)
	r001SeedUser(t, db, 1, common.RoleAdminUser)
	// U5 从未授信；U4 轮1 已结清
	r001SeedUser(t, db, 4, common.RoleCommonUser)
	r001SeedUser(t, db, 5, common.RoleCommonUser)
	r001SeedCreditRound(t, db, 4, 1,
		&model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 100},
		&model.CreditRecord{Type: model.CreditRecordTypeRepayment, Amount: 100, AppliedAmount: r001F(100)},
		&model.CreditRecord{Type: model.CreditRecordTypeSettle, SettleKey: r001I(1)},
	)
	for _, uid := range []int{5, 4} {
		before := len(r001CreditRows(t, db, uid))
		w, resp := r001Post(t, db, "/api/credit_stats/repayment",
			fmt.Sprintf(`{"user_id":%d,"amount":10,"business_no":"R-403"}`, uid), 1, common.RoleAdminUser)
		assert.Equal(t, http.StatusForbidden, w.Code, uid)
		assert.Equal(t, "CREDIT_NO_ACTIVE_ROUND", resp["code"], uid)
		assert.Len(t, r001CreditRows(t, db, uid), before, "无当前轮拒绝不得写入", uid)
	}
}

// CP-03/04：部分回款 applied=min；恰结清同事务 type=3。
func TestR001CreditRepaymentPartialAndExactSettle(t *testing.T) {
	db := setupR001CreditStatsDB(t)
	r001SeedUser(t, db, 1, common.RoleAdminUser)
	r001SeedUser(t, db, 2, common.RoleCommonUser)
	r001SeedUser(t, db, 3, common.RoleCommonUser)

	// U2 部分回款
	r001SeedCreditRound(t, db, 2, 1, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 100})
	w, resp := r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":2,"amount":40,"business_no":"R-40"}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusOK, w.Code)
	id := int(resp["data"].(map[string]interface{})["id"].(float64))
	require.Greater(t, id, 0)
	rows := r001CreditRows(t, db, 2)
	require.Len(t, rows, 2)
	rep := rows[1]
	assert.Equal(t, model.CreditRecordTypeRepayment, rep.Type)
	assert.Equal(t, "R-40", *rep.BusinessNo)
	assert.Equal(t, 1, rep.CycleNo)
	assert.InDelta(t, 40.0, rep.Amount, 1e-9)
	require.NotNil(t, rep.AppliedAmount)
	assert.InDelta(t, 40.0, *rep.AppliedAmount, 1e-9, "applied=min(40,100)")
	// 未结清 60，无结清事件
	cyc, cred, err := model.GetActiveCreditSnapshot(2)
	require.NoError(t, err)
	assert.True(t, cred)
	assert.Equal(t, 1, cyc)

	// U3 恰结清：type=2 applied=100 + 同事务 type=3
	r001SeedCreditRound(t, db, 3, 1, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 100})
	w, _ = r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":100,"business_no":"R-100"}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusOK, w.Code)
	rows = r001CreditRows(t, db, 3)
	require.Len(t, rows, 3, "授信+回款+结清事件")
	settle := rows[2]
	assert.Equal(t, model.CreditRecordTypeSettle, settle.Type)
	assert.InDelta(t, 0.0, settle.Amount, 1e-9)
	require.NotNil(t, settle.SettleKey)
	assert.Equal(t, 1, *settle.SettleKey)
	_, cred, err = model.GetActiveCreditSnapshot(3)
	require.NoError(t, err)
	assert.False(t, cred, "恰结清后撤标")
}

// CP-05/06：超额 120/100 —— applied=100、type=3、待处理派生 20、不抵新轮。
func TestR001CreditRepaymentOverpay120Applied100(t *testing.T) {
	db := setupR001CreditStatsDB(t)
	r001SeedUser(t, db, 1, common.RoleAdminUser)
	r001SeedUser(t, db, 3, common.RoleCommonUser)
	r001SeedCreditRound(t, db, 3, 1, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 100})

	w, resp := r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":120,"business_no":"R-120"}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusOK, w.Code)
	id := int(resp["data"].(map[string]interface{})["id"].(float64))
	rows := r001CreditRows(t, db, 3)
	require.Len(t, rows, 3, "授信+回款+结清事件，无多余行")
	rep := rows[1]
	assert.InDelta(t, 120.0, rep.Amount, 1e-9, "实收 120")
	require.NotNil(t, rep.AppliedAmount)
	assert.InDelta(t, 100.0, *rep.AppliedAmount, 1e-9, "核销 100")
	assert.Equal(t, model.CreditRecordTypeSettle, rows[2].Type)

	// records 回款行 pending=20（派生，不落负债）
	pending := r001RepaymentPending(t, db, 3, id)
	assert.InDelta(t, 20.0, pending, 1e-9, "待处理=120-100-0=20")

	// 再授信 50 开新轮（T-004 前手工种子）：轮2 未结清=50，20 不自动抵
	r001SeedCreditRound(t, db, 3, 2, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 50})
	cyc, cred, err := model.GetActiveCreditSnapshot(3)
	require.NoError(t, err)
	assert.True(t, cred)
	assert.Equal(t, 2, cyc, "当前轮=2")
	pending = r001RepaymentPending(t, db, 3, id)
	assert.InDelta(t, 20.0, pending, 1e-9, "待处理不随新轮变化")
}

// CP-07：同单号同参重试幂等 200 既有 id（remark 不同仍幂等）；旧单新轮后重试不重冲。
func TestR001CreditRepaymentIdempotentRetry(t *testing.T) {
	db := setupR001CreditStatsDB(t)
	r001SeedUser(t, db, 1, common.RoleAdminUser)
	r001SeedUser(t, db, 3, common.RoleCommonUser)
	r001SeedCreditRound(t, db, 3, 1, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 100})

	w, resp := r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":120,"business_no":"R-120","remark":"first"}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusOK, w.Code)
	id := int(resp["data"].(map[string]interface{})["id"].(float64))

	// remark 不同仍幂等（remark 不参与判定）
	w2, resp2 := r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":120,"business_no":"R-120","remark":"retry-different"}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusOK, w2.Code)
	assert.Equal(t, id, int(resp2["data"].(map[string]interface{})["id"].(float64)), "幂等应返回既有行 id")
	assert.Len(t, r001CreditRows(t, db, 3), 3, "重试不得新增行")

	// 旧单新轮后重试：轮1 已结清 + 轮2 授信 50，重试 R-120 同额 → 幂等返回，不重冲轮 2
	r001SeedCreditRound(t, db, 3, 2, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 50})
	w3, resp3 := r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":120,"business_no":"R-120"}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusOK, w3.Code)
	assert.Equal(t, id, int(resp3["data"].(map[string]interface{})["id"].(float64)))
	assert.Len(t, r001CreditRows(t, db, 3), 4, "仅新增轮2授信，无新回款")
	cyc, cred, err := model.GetActiveCreditSnapshot(3)
	require.NoError(t, err)
	assert.True(t, cred)
	assert.Equal(t, 2, cyc)
}

// CP-08：同单号异额 409 CREDIT_BIZNO_CONFLICT，不写不改。
func TestR001CreditRepaymentConflict409(t *testing.T) {
	db := setupR001CreditStatsDB(t)
	r001SeedUser(t, db, 1, common.RoleAdminUser)
	r001SeedUser(t, db, 3, common.RoleCommonUser)
	r001SeedCreditRound(t, db, 3, 1, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 100})

	w, _ := r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":40,"business_no":"R-40"}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusOK, w.Code)
	w2, resp2 := r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":50,"business_no":"R-40"}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusConflict, w2.Code)
	assert.Equal(t, "CREDIT_BIZNO_CONFLICT", resp2["code"])
	assert.Len(t, r001CreditRows(t, db, 3), 2)
}

// CP-08b：同单号跨用户隔离（UNIQUE 含 user_id），同用户异额仍 409。
func TestR001CreditRepaymentCrossUserSameNo(t *testing.T) {
	db := setupR001CreditStatsDB(t)
	r001SeedUser(t, db, 1, common.RoleAdminUser)
	r001SeedUser(t, db, 2, common.RoleCommonUser)
	r001SeedUser(t, db, 3, common.RoleCommonUser)
	r001SeedCreditRound(t, db, 2, 1, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 100})
	r001SeedCreditRound(t, db, 3, 1, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 100})

	w, _ := r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":2,"amount":40,"business_no":"BIZ-001"}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusOK, w.Code)
	w2, _ := r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":30,"business_no":"BIZ-001"}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusOK, w2.Code, "不同用户同单号不得冲突")
	// 同用户同号异额 → 409
	w3, resp3 := r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":31,"business_no":"BIZ-001"}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusConflict, w3.Code)
	assert.Equal(t, "CREDIT_BIZNO_CONFLICT", resp3["code"])
}

// CP-10/11/12：处置链 20→12→8→0；超额处置 400 CREDIT_DISPOSAL_EXCEED；守恒。
func TestR001CreditDisposalChainAndExceed(t *testing.T) {
	db := setupR001CreditStatsDB(t)
	r001SeedUser(t, db, 1, common.RoleAdminUser)
	r001SeedUser(t, db, 3, common.RoleCommonUser)
	r001SeedCreditRound(t, db, 3, 1, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 100})
	_, _ = r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":120,"business_no":"R-120"}`, 1, common.RoleAdminUser)

	// 处置 12 → 待处理 8
	w, resp := r001Post(t, db, "/api/credit_stats/disposal",
		`{"user_id":3,"business_no":"R-120","disposal_no":"D-001","amount":12,"method":"线下转账","remark":"已核"}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusOK, w.Code)
	disposalID := int(resp["data"].(map[string]interface{})["id"].(float64))
	rows := r001CreditRows(t, db, 3)
	require.Len(t, rows, 4, "授信+回款+结清+处置")
	dis := rows[3]
	assert.Equal(t, model.CreditRecordTypeDisposal, dis.Type)
	assert.Equal(t, "D-001", *dis.BusinessNo)
	assert.Equal(t, rows[1].Id, dis.ParentId, "parent_id=源回款行 id")
	assert.InDelta(t, 12.0, dis.Amount, 1e-9)
	pending := r001RepaymentPending(t, db, 3, rows[1].Id)
	assert.InDelta(t, 8.0, pending, 1e-9, "20-12=8")

	// 再处置 8 → 待处理 0
	_, _ = r001Post(t, db, "/api/credit_stats/disposal",
		`{"user_id":3,"business_no":"R-120","disposal_no":"D-002","amount":8,"method":"冲抵","remark":""}`, 1, common.RoleAdminUser)
	pending = r001RepaymentPending(t, db, 3, rows[1].Id)
	assert.InDelta(t, 0.0, pending, 1e-9, "8-8=0")

	// 超额处置 → 400 CREDIT_DISPOSAL_EXCEED
	w2, resp2 := r001Post(t, db, "/api/credit_stats/disposal",
		`{"user_id":3,"business_no":"R-120","disposal_no":"D-003","amount":1,"method":"x","remark":""}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusBadRequest, w2.Code)
	assert.Equal(t, "CREDIT_DISPOSAL_EXCEED", resp2["code"])
	assert.Len(t, r001CreditRows(t, db, 3), 5, "超额处置不得写行")

	// 处置幂等：D-001 同参重试 → 200 既有 id
	w3, resp3 := r001Post(t, db, "/api/credit_stats/disposal",
		`{"user_id":3,"business_no":"R-120","disposal_no":"D-001","amount":12,"method":"线下转账","remark":"重试"}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusOK, w3.Code)
	assert.Equal(t, disposalID, int(resp3["data"].(map[string]interface{})["id"].(float64)))
}

// CP-10/13：处置参数 400（缺 user_id/disposal_no/源单不存在）；历史 NULL 不可处置。
func TestR001CreditDisposalParamAndHistorical(t *testing.T) {
	db := setupR001CreditStatsDB(t)
	r001SeedUser(t, db, 1, common.RoleAdminUser)
	r001SeedUser(t, db, 3, common.RoleCommonUser)
	r001SeedUser(t, db, 7, common.RoleCommonUser)
	r001SeedCreditRound(t, db, 3, 1, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 100})
	_, _ = r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":120,"business_no":"R-120"}`, 1, common.RoleAdminUser)

	for _, tc := range []struct {
		name string
		body string
	}{
		{"缺 user_id", `{"business_no":"R-120","disposal_no":"D-1","amount":1}`},
		{"缺 disposal_no", `{"user_id":3,"business_no":"R-120","amount":1}`},
		{"源单不存在", `{"user_id":3,"business_no":"R-999","disposal_no":"D-1","amount":1}`},
		{"跨用户源单", `{"user_id":4,"business_no":"R-120","disposal_no":"D-1","amount":1}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w, _ := r001Post(t, db, "/api/credit_stats/disposal", tc.body, 1, common.RoleAdminUser)
			assert.Equal(t, http.StatusBadRequest, w.Code)
		})
	}

	// 历史行 applied=NULL（COALESCE 全额核销）→ 剩余待处理=0 → 任何处置 400
	r001SeedCreditRound(t, db, 7, 0,
		&model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 200},
		&model.CreditRecord{Type: model.CreditRecordTypeRepayment, Amount: 120, AppliedAmount: nil},
	)
	w, resp := r001Post(t, db, "/api/credit_stats/disposal",
		`{"user_id":7,"business_no":"","disposal_no":"D-H","amount":1}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusBadRequest, w.Code, "历史行无 business_no，源单定位应失败")
	_ = resp
}

// r001RepaymentPending 从 records 接口读回款行 pending_amount（按全部处置口径）。
func r001RepaymentPending(t *testing.T, db *gorm.DB, userId, recordId int) float64 {
	t.Helper()
	rows, _ := r001Records(t, db, userId, "repayment")
	for _, r := range rows {
		if r["id"].(float64) == float64(recordId) {
			return r["pending_amount"].(float64)
		}
	}
	t.Fatalf("repayment record %d not found in records", recordId)
	return 0
}

// r001Records 调 GetCreditRepaymentRecords 并返回 rows。
func r001Records(t *testing.T, _ *gorm.DB, userId int, recordType string) ([]map[string]interface{}, int) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/api/credit_stats/records?user_id=%d&type=%s", userId, recordType), nil)
	c.Set("id", 1)
	c.Set("role", common.RoleAdminUser)
	GetCreditRepaymentRecords(c)
	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			Rows  []map[string]interface{} `json:"rows"`
			Total int64                    `json:"total"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.True(t, resp.Success)
	return resp.Data.Rows, int(resp.Data.Total)
}

// CP-14：records 支持 settle/disposal 展示；settle 含 settle_key；disposal 含 parent/business/method。
func TestR001CreditRecordsSettleDisposalDisplay(t *testing.T) {
	db := setupR001CreditStatsDB(t)
	r001SeedUser(t, db, 1, common.RoleAdminUser)
	r001SeedUser(t, db, 3, common.RoleCommonUser)
	r001SeedCreditRound(t, db, 3, 1, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 100})
	_, _ = r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":120,"business_no":"R-120"}`, 1, common.RoleAdminUser)
	_, _ = r001Post(t, db, "/api/credit_stats/disposal",
		`{"user_id":3,"business_no":"R-120","disposal_no":"D-001","amount":12,"method":"线下转账","remark":"已核"}`, 1, common.RoleAdminUser)

	settles, n := r001Records(t, db, 3, "settle")
	assert.Equal(t, 1, n)
	assert.Equal(t, float64(1), settles[0]["settle_key"].(float64))
	assert.InDelta(t, 0.0, settles[0]["amount"].(float64), 1e-9)

	disposals, n := r001Records(t, db, 3, "disposal")
	assert.Equal(t, 1, n)
	d := disposals[0]
	assert.Equal(t, "D-001", d["business_no"].(string))
	assert.Greater(t, d["parent_id"].(float64), float64(0))
	assert.Equal(t, "线下转账", d["method"].(string))

	// repayment pending=全部处置口径（8），quota_type=回款
	reps, n := r001Records(t, db, 3, "repayment")
	assert.Equal(t, 1, n)
	assert.InDelta(t, 8.0, reps[0]["pending_amount"].(float64), 1e-9)
}

// CP-17/18：报表未结清扣 TotalApplied、实收展示保留。
func TestR001CreditStatsOutstandingUsesApplied(t *testing.T) {
	db := setupR001CreditStatsDB(t)
	r001SeedUser(t, db, 1, common.RoleAdminUser)
	r001SeedUser(t, db, 3, common.RoleCommonUser)
	r001SeedCreditRound(t, db, 3, 1, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 100})
	_, _ = r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":120,"business_no":"R-120"}`, 1, common.RoleAdminUser)

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet,
		"/api/credit_stats/summary?start_date=2026-01-01&end_date=2026-12-31", nil)
	c.Set("id", 1)
	c.Set("role", common.RoleAdminUser)
	GetCreditStatsSummary(c)
	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			CreditAmount      float64 `json:"credit_amount"`
			RepaymentAmount   float64 `json:"repayment_amount"`
			OutstandingCredit float64 `json:"outstanding_credit"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.True(t, resp.Success)
	assert.InDelta(t, 120.0, resp.Data.RepaymentAmount, 1e-9, "实收展示保留 120")
	assert.InDelta(t, 0.0, resp.Data.OutstandingCredit, 1e-9, "未结清=100-100(TotalApplied)=0")
}

// CP-15：权限矩阵（真实既有中间件）。
// 实测格：AdminAuth 未登录 401；RequirePermission 层 common 403 / 无权限管理员 403 /
// 有权限管理员·root 放行（到达 handler 返回业务 400 而非 403）。
// 注：AdminAuth 的有身份通过路径依赖完整会话认证（middleware 未改动），沿用既有会话测试。
func TestR001CreditStatsPermissionMatrix(t *testing.T) {
	_ = setupR001CreditStatsDB(t)
	prevMaster := common.IsMasterNode
	common.IsMasterNode = true
	t.Cleanup(func() { common.IsMasterNode = prevMaster })

	require.NoError(t, authz.Init(model.DB))

	// 未登录：真实 AdminAuth（无 Authorization 头）→ 401
	{
		engine := gin.New()
		engine.POST("/api/credit_stats/repayment", middleware.AdminAuth(), CreateCreditRepayment)
		w := httptest.NewRecorder()
		engine.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/credit_stats/repayment",
			strings.NewReader(`{"user_id":3,"amount":1,"business_no":"R"}`)))
		assert.Equal(t, http.StatusUnauthorized, w.Code, "未登录应 401")
	}

	// RequirePermission 层矩阵：身份由前置假中间件注入（模拟上游认证结果）
	newEngine := func(uid, role int) *gin.Engine {
		engine := gin.New()
		engine.Use(func(c *gin.Context) {
			c.Set("id", uid)
			c.Set("role", role)
		})
		engine.POST("/api/credit_stats/repayment",
			middleware.RequirePermission(authz.CreditStatsRepaymentEdit), CreateCreditRepayment)
		return engine
	}
	post := func(e *gin.Engine) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		e.ServeHTTP(w, httptest.NewRequest(http.MethodPost, "/api/credit_stats/repayment",
			strings.NewReader(`{"user_id":3,"amount":1,"business_no":"R"}`)))
		return w
	}

	// 普通用户 → 403
	assert.Equal(t, http.StatusForbidden, post(newEngine(5, common.RoleCommonUser)).Code)

	// 无权限管理员（override deny）→ 403
	require.NoError(t, authz.SetUserPermissions(6, authz.PermissionsMap{
		authz.ResourceCreditStats: {authz.ActionRepaymentEdit: false},
	}))
	assert.Equal(t, http.StatusForbidden, post(newEngine(6, common.RoleAdminUser)).Code)

	// 有权限管理员（基线含）→ 放行（handler 返回业务 400，非 403）
	assert.Equal(t, http.StatusBadRequest, post(newEngine(7, common.RoleAdminUser)).Code)

	// root → 放行（400 业务码）
	assert.Equal(t, http.StatusBadRequest, post(newEngine(8, common.RoleRootUser)).Code)
}

// ===== 来自 credit_stats_r002_test.go =====
// R-002 T-R02-01 后端 view=current 功能验收用例（测试A，2026-12-19 先行预置，只写不跑）。
//
// 被测：controller/credit_stats.go GetCreditDetailsSummary 新增 view=current——
//   候选用户集合由「有过授信/回款流水的用户」切换为 GetActiveCreditedUserIds()
//   （cycle_no>0 且=最大轮次、该轮无结清事件、净额>0）；缺省/未知 view 值保持原行为。
// 契约依据：D:\test\TASKS-授信.md R-002 v2 拆解 T-R02-01；R-001 口径复用。
//
// 只写测试：不改生产、不改既有断言、不 commit/push；实跑前群内声明错峰。
// 环境：私有内存 SQLite（复用同包 setupCreditStatsTestDB 模式）。

// r002SeedUser 种一个用户（inviterId 用于渠道/销售筛选归属）。
func r002SeedUser(t *testing.T, db *gorm.DB, id int, username string, inviterId int) {
	t.Helper()
	require.NoError(t, db.Create(&model.User{
		Id: id, Username: username, DisplayName: username, AffCode: username, InviterId: inviterId,
	}).Error)
}

// r002Summary 走真实路由查询 details_summary 并解析完整响应。
func r002Summary(t *testing.T, query string) r002SummaryBody {
	t.Helper()
	router := gin.New()
	router.GET("/api/credit_stats/details_summary", GetCreditDetailsSummary)
	req := httptest.NewRequest(http.MethodGet, "/api/credit_stats/details_summary?"+query, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Success bool            `json:"success"`
		Data    r002SummaryBody `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.True(t, body.Success, w.Body.String())
	return body.Data
}

type r002SummaryBody struct {
	Rows               []creditSummaryRow `json:"rows"`
	Total              int64              `json:"total"`
	Page               int                `json:"page"`
	PageSize           int                `json:"page_size"`
	SummaryCredit      float64            `json:"summary_credit"`
	SummaryRepayment   float64            `json:"summary_repayment"`
	SummaryOutstanding float64            `json:"summary_outstanding"`
	SummaryConsumption float64            `json:"summary_consumption"`
	SummaryReceivable  float64            `json:"summary_receivable"`
}

func r002UserIds(rows []creditSummaryRow) []int {
	ids := make([]int, 0, len(rows))
	for _, r := range rows {
		ids = append(ids, r.UserId)
	}
	return ids
}

// r002SeedSummaryFixtures 种好五个候选客户与两个邀请人（渠道/销售筛选用）。
//
//	u1: cycle1 授信 100→回款 100 结清（settle）→ current 应消失、原行为在列
//	u2: cycle1 授信 100→回款 100 结清→cycle2 再授信 100 → current 回归
//	u3: cycle1 授信 100→回款 130 超额结清 → current 消失
//	u4: cycle1 授信 100→回款 30（核销 30，未结清 70）→ current 在列（未结清客户在列）
//	u5: 仅 cycle0 历史授信 50 → 原行为在列、current 不在列
//	u6: 无任何流水 → 两视图都不在列
//	邀请人 10（ch-A/销售甲，u4 的邀请人）、11（ch-B/销售乙，u2 的邀请人）
func r002SeedSummaryFixtures(t *testing.T, db *gorm.DB) {
	t.Helper()
	now := time.Now().Unix()
	r002SeedUser(t, db, 1, "u1", 0)
	r002SeedUser(t, db, 2, "u2", 11)
	r002SeedUser(t, db, 3, "u3", 0)
	r002SeedUser(t, db, 4, "u4", 10)
	r002SeedUser(t, db, 5, "u5", 0)
	r002SeedUser(t, db, 6, "u6", 0)
	r002SeedUser(t, db, 10, "inv-a", 0)
	r002SeedUser(t, db, 11, "inv-b", 0)
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 10).Update("business_channel", "ch-A").Error)
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 11).Update("business_channel", "ch-B").Error)
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 10).Update("display_name", "销售甲").Error)
	require.NoError(t, db.Model(&model.User{}).Where("id = ?", 11).Update("display_name", "销售乙").Error)

	seed := func(userId, cycleNo, typ int, amount float64, applied *float64) {
		require.NoError(t, db.Create(&model.CreditRecord{
			UserId: userId, CycleNo: cycleNo, Type: typ, Amount: amount, AppliedAmount: applied, CreatedAt: now,
		}).Error)
	}
	f := func(v float64) *float64 { return &v }
	// u1 结清：授信 100 → 回款 100 → settle
	seed(1, 1, model.CreditRecordTypeCredit, 100, nil)
	seed(1, 1, model.CreditRecordTypeRepayment, 100, f(100))
	seed(1, 1, model.CreditRecordTypeSettle, 0, nil)
	// u2 结清后再授信新轮
	seed(2, 1, model.CreditRecordTypeCredit, 100, nil)
	seed(2, 1, model.CreditRecordTypeRepayment, 100, f(100))
	seed(2, 1, model.CreditRecordTypeSettle, 0, nil)
	seed(2, 2, model.CreditRecordTypeCredit, 100, nil)
	// u3 超额结清：授信 100 → 回款 130 → settle
	seed(3, 1, model.CreditRecordTypeCredit, 100, nil)
	seed(3, 1, model.CreditRecordTypeRepayment, 130, f(100))
	seed(3, 1, model.CreditRecordTypeSettle, 0, nil)
	// u4 未结清：授信 100 → 回款 30（核销 30，未结清 70）
	seed(4, 1, model.CreditRecordTypeCredit, 100, nil)
	seed(4, 1, model.CreditRecordTypeRepayment, 30, f(30))
	// u5 仅 cycle0 历史
	seed(5, 0, model.CreditRecordTypeCredit, 50, nil)
}

// ①缺省无 view 参数 = 原行为（候选=全部有流水用户），view=other 未知值同原行为。
func TestR002DetailsSummaryDefaultAndUnknownViewKeepOriginalCandidates(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	r002SeedSummaryFixtures(t, db)

	def := r002Summary(t, "page=1&page_size=50")
	other := r002Summary(t, "view=other&page=1&page_size=50")
	for name, body := range map[string]r002SummaryBody{"default": def, "unknown": other} {
		require.Len(t, body.Rows, 5, name+" 应含 u1..u5 五个有流水用户")
		assert.Equal(t, int64(5), body.Total, name+" total=5")
		assert.Equal(t, []int{5, 4, 3, 2, 1}, r002UserIds(body.Rows), name+" 默认 id DESC")
	}
	assert.Equal(t, def, other, "缺省与未知 view 行为一致（原候选集合）")
}

// ③view=current：结清无后续轮消失、再次授信新轮回归、超额结清消失、未结清在列、cycle0 不在列。
func TestR002DetailsSummaryViewCurrentFiltersByActiveRound(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	r002SeedSummaryFixtures(t, db)

	body := r002Summary(t, "view=current&page=1&page_size=50")
	require.Len(t, body.Rows, 2, "current 应仅剩 u2（新轮）与 u4（未结清）")
	assert.Equal(t, int64(2), body.Total)
	assert.Equal(t, []int{4, 2}, r002UserIds(body.Rows), "current 默认 id DESC")
	for _, r := range body.Rows {
		assert.NotContains(t, []int{1, 3, 5}, r.UserId, "结清/超额结清/cycle0 不应出现在 current")
	}
}

// ④current 下 username/channel/sales 筛选生效（候选先切 current 再套筛选）。
func TestR002DetailsSummaryViewCurrentAppliesFilters(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	r002SeedSummaryFixtures(t, db)

	cases := []struct {
		name  string
		query string
		want  []int
	}{
		{"username=u2", "view=current&username=u2&page=1&page_size=50", []int{2}},
		{"channel=ch-A", "view=current&channel=ch-A&page=1&page_size=50", []int{4}},
		{"sales=销售乙", "view=current&sales=" + "销售乙" + "&page=1&page_size=50", []int{2}},
		{"username 不命中", "view=current&username=nobody&page=1&page_size=50", []int{}},
	}
	for _, tc := range cases {
		body := r002Summary(t, tc.query)
		assert.Equal(t, tc.want, r002UserIds(body.Rows), tc.name)
		assert.Equal(t, int64(len(tc.want)), body.Total, tc.name+" total")
	}
}

// ⑤分页与 total=筛选集合数；current 下分页钳位不改变候选集合。
func TestR002DetailsSummaryViewCurrentPagination(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	r002SeedSummaryFixtures(t, db)

	p1 := r002Summary(t, "view=current&page=1&page_size=1")
	require.Len(t, p1.Rows, 1)
	assert.Equal(t, int64(2), p1.Total, "total=筛选集合数，不随页大小变")
	assert.Equal(t, []int{4}, r002UserIds(p1.Rows))
	p2 := r002Summary(t, "view=current&page=2&page_size=1")
	require.Len(t, p2.Rows, 1)
	assert.Equal(t, []int{2}, r002UserIds(p2.Rows))
}

// ⑥current 合计（summary 字段）与 rows 聚合一致且不随分页变。
func TestR002DetailsSummaryViewCurrentTotalsConsistentWithRows(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	r002SeedSummaryFixtures(t, db)

	all := r002Summary(t, "view=current&page=1&page_size=50")
	var sumCredit, sumRepay, sumOutstanding float64
	for _, r := range all.Rows {
		sumCredit += r.TotalCredit
		sumRepay += r.TotalRepayment
		sumOutstanding += r.Outstanding
	}
	assert.InDelta(t, sumCredit, all.SummaryCredit, 1e-9, "summary_credit=Σ行")
	assert.InDelta(t, sumRepay, all.SummaryRepayment, 1e-9, "summary_repayment=Σ行")
	assert.InDelta(t, sumOutstanding, all.SummaryOutstanding, 1e-9, "summary_outstanding=Σ行")
	// CR-002 新口径（当前有效轮聚合）：u2 当前轮授信 100 回款 0 未结清 100；u4 授信 100 回款 30 未结清 70
	assert.InDelta(t, 200, all.SummaryCredit, 1e-9)
	assert.InDelta(t, 30, all.SummaryRepayment, 1e-9)
	assert.InDelta(t, 170, all.SummaryOutstanding, 1e-9)

	paged := r002Summary(t, "view=current&page=1&page_size=1")
	assert.InDelta(t, all.SummaryCredit, paged.SummaryCredit, 1e-9, "分页不改变合计")
	assert.InDelta(t, all.SummaryOutstanding, paged.SummaryOutstanding, 1e-9)
	assert.Equal(t, int64(2), paged.Total)
}

// ⑦空集合：current 无候选 → 空 rows + total=0 + summary 全 0。
func TestR002DetailsSummaryViewCurrentEmptySet(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	now := time.Now().Unix()
	r002SeedUser(t, db, 1, "u1", 0)
	f := func(v float64) *float64 { return &v }
	for _, r := range []*model.CreditRecord{
		{UserId: 1, CycleNo: 1, Type: model.CreditRecordTypeCredit, Amount: 100, CreatedAt: now},
		{UserId: 1, CycleNo: 1, Type: model.CreditRecordTypeRepayment, Amount: 100, AppliedAmount: f(100), CreatedAt: now},
		{UserId: 1, CycleNo: 1, Type: model.CreditRecordTypeSettle, Amount: 0, CreatedAt: now},
	} {
		require.NoError(t, db.Create(r).Error)
	}

	body := r002Summary(t, "view=current&page=1&page_size=20")
	assert.Empty(t, body.Rows)
	assert.Equal(t, int64(0), body.Total)
	assert.InDelta(t, 0, body.SummaryCredit, 1e-9)
	assert.InDelta(t, 0, body.SummaryRepayment, 1e-9)
	assert.InDelta(t, 0, body.SummaryOutstanding, 1e-9)
	// CR-002 裁定：current 分支消耗/应收字段省略返回（非显式 0）
	raw := cr002SummaryRaw(t, "view=current&page=1&page_size=20")
	_, hasConsumption := raw["summary_consumption"]
	_, hasReceivable := raw["summary_receivable"]
	assert.False(t, hasConsumption, "current 空集 summary_consumption 应省略返回")
	assert.False(t, hasReceivable, "current 空集 summary_receivable 应省略返回")

	// 对照组：原行为下该用户仍在列（有流水）
	def := r002Summary(t, "page=1&page_size=20")
	require.Len(t, def.Rows, 1)
	assert.Equal(t, int64(1), def.Total)
}

// ===== 来自 credit_stats_cr002_test.go =====
// CR-002 测试A 独立后端红测（2026-12-19；先写失败复现，开发A 实现后转绿）。
//
// 口径（用户已选 A）：view=current 下金额只按客户**当前有效轮**聚合
//   （cycle_no>0 最大轮、无结清事件、未回款>0）——授信=本轮 type1 Σamount、
//   回款=本轮 type2 ΣAmount 实收、未回款=本轮授信−本轮 ΣCOALESCE(applied_amount, amount) 核销；
//   历史 cycle/cycle0 补录不进入 current 金额；current 分支消耗/应收字段**省略返回**
//   （omitempty nil，非 0 伪值；default 路径照常赋值，前端 current 隐藏两列）。
//   缺省/summary/details/未知 view 保持历史累计原行为。
// 验收客户 A 场景：cycle0 授信100+回款100 → cycle1 授信100 ⇒ current 应显示 100/0/100。
//
// 只写测试：不改生产、不改既有断言、不 commit/push；修前先跑出红基线（日志 D:\test\R-002\），
// 开发A 实现后错峰转绿。

// cr002SeedRow 种一条带轮次/核销/结清语义的流水。
func cr002SeedRow(t *testing.T, db *gorm.DB, userId, cycleNo, typ int, amount float64, applied *float64) {
	t.Helper()
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: userId, CycleNo: cycleNo, Type: typ, Amount: amount,
		AppliedAmount: applied, CreatedAt: time.Now().Unix(),
	}).Error)
}

// cr002SeedFixtures：
//
//	A(1): cycle0 授信100+回款100(核销100)；cycle1 授信100 → current 期望 100/0/100
//	B(2): cycle1 授信100+回款40(核销40) → current 期望 100/40/60
//	C(3): cycle1 授信100+回款100 结清；cycle2 授信50 → current 期望 50/0/50
//	D(4): 仅 cycle0 授信50 → current 不在列、default 在列
func cr002SeedFixtures(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, u := range []struct {
		id   int
		name string
	}{
		{1, "cr002-a"}, {2, "cr002-b"}, {3, "cr002-c"}, {4, "cr002-d"},
	} {
		r002SeedUser(t, db, u.id, u.name, 0)
	}
	f := func(v float64) *float64 { return &v }
	// A：历史轮结清 + 新轮
	cr002SeedRow(t, db, 1, 0, model.CreditRecordTypeCredit, 100, nil)
	cr002SeedRow(t, db, 1, 0, model.CreditRecordTypeRepayment, 100, f(100))
	cr002SeedRow(t, db, 1, 1, model.CreditRecordTypeCredit, 100, nil)
	// B：当前轮部分回款
	cr002SeedRow(t, db, 2, 1, model.CreditRecordTypeCredit, 100, nil)
	cr002SeedRow(t, db, 2, 1, model.CreditRecordTypeRepayment, 40, f(40))
	// C：旧轮结清 + 新轮 50
	cr002SeedRow(t, db, 3, 1, model.CreditRecordTypeCredit, 100, nil)
	cr002SeedRow(t, db, 3, 1, model.CreditRecordTypeRepayment, 100, f(100))
	cr002SeedRow(t, db, 3, 1, model.CreditRecordTypeSettle, 0, nil)
	cr002SeedRow(t, db, 3, 2, model.CreditRecordTypeCredit, 50, nil)
	// D：仅 cycle0 历史
	cr002SeedRow(t, db, 4, 0, model.CreditRecordTypeCredit, 50, nil)
	// ④用户选 A：current 不伪造消耗/应收。给 A/B 种历史授信消耗——修前 current 按历史
	//   累计口径返回 >0（字段存在必红）；修后 current 分支应**省略返回**（无该 key）。
	require.NoError(t, db.Create(&model.VipDailyConsumption{
		UserId: 1, StatDate: time.Now().AddDate(0, 0, -1).Format("2006-01-02"), CreditedQuota: 1_000_000,
	}).Error) // A 消耗 2 元 → 修前 summary_consumption=2
	require.NoError(t, db.Create(&model.VipDailyConsumption{
		UserId: 2, StatDate: time.Now().AddDate(0, 0, -1).Format("2006-01-02"), CreditedQuota: 50_000_000,
	}).Error) // B 消耗 100 元 → 修前 receivable=100-40=60
}

func cr002RowById(rows []creditSummaryRow) map[int]creditSummaryRow {
	m := map[int]creditSummaryRow{}
	for _, r := range rows {
		m[r.UserId] = r
	}
	return m
}

// cr002SummaryRaw 走真实路由并把 data 解析为原始 JSON map，用于断言「字段省略返回」
// （json omitempty nil 时 map 无该 key；显式 0 时 key 存在——两种实现可区分）。
func cr002SummaryRaw(t *testing.T, query string) map[string]any {
	t.Helper()
	router := gin.New()
	router.GET("/api/credit_stats/details_summary", GetCreditDetailsSummary)
	req := httptest.NewRequest(http.MethodGet, "/api/credit_stats/details_summary?"+query, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Success bool           `json:"success"`
		Data    map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.True(t, body.Success, w.Body.String())
	return body.Data
}

// CR-002 核心红测：验收客户 A=100/0/100；当前轮回款/未回款按轮聚合。
func TestCR002CurrentViewAggregatesActiveRoundOnly(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	cr002SeedFixtures(t, db)

	body := r002Summary(t, "view=current&page=1&page_size=50")
	require.Len(t, body.Rows, 3, "current 应仅 A/B/C 三个有活动轮客户")
	assert.Equal(t, int64(3), body.Total)
	by := cr002RowById(body.Rows)

	assert.InDelta(t, 100, by[1].TotalCredit, 1e-9, "A 当前轮授信=100（不含 cycle0 历史 100）")
	assert.InDelta(t, 0, by[1].TotalRepayment, 1e-9, "A 当前轮回款=0（不含历史轮回款 100）")
	assert.InDelta(t, 100, by[1].Outstanding, 1e-9, "A 未回款=100")

	assert.InDelta(t, 100, by[2].TotalCredit, 1e-9, "B 授信=100")
	assert.InDelta(t, 40, by[2].TotalRepayment, 1e-9, "B 本轮回款=40（实收 Amount）")
	assert.InDelta(t, 60, by[2].Outstanding, 1e-9, "B 未回款=100-40 核销")

	assert.InDelta(t, 50, by[3].TotalCredit, 1e-9, "C 新轮授信=50（旧轮结清不混入）")
	assert.InDelta(t, 0, by[3].TotalRepayment, 1e-9, "C 新轮回款=0")
	assert.InDelta(t, 50, by[3].Outstanding, 1e-9, "C 未回款=50")

	_, dInCurrent := by[4]
	assert.False(t, dInCurrent, "D 仅 cycle0 历史不应出现在 current")

	// 合计=当前轮行聚合（100+100+50 / 0+40+0 / 100+60+50）
	assert.InDelta(t, 250, body.SummaryCredit, 1e-9)
	assert.InDelta(t, 40, body.SummaryRepayment, 1e-9)
	assert.InDelta(t, 210, body.SummaryOutstanding, 1e-9)
	// ④用户选 A（12-19 技术负责人裁定写死）：current 分支消耗/应收字段**省略返回**
	//   （creditSummaryRow 指针+omitempty，current 置 nil；default 路径照常赋值）。
	//   后端不填 0、不算历史消耗——断言 JSON 层 key 缺失，而非数值 0。
	raw := cr002SummaryRaw(t, "view=current&page=1&page_size=50")
	_, hasSumConsumption := raw["summary_consumption"]
	_, hasSumReceivable := raw["summary_receivable"]
	assert.False(t, hasSumConsumption, "current 分支 summary_consumption 应省略返回（无该 key）")
	assert.False(t, hasSumReceivable, "current 分支 summary_receivable 应省略返回（无该 key）")

	rowsAny, ok := raw["rows"].([]any)
	require.True(t, ok, "rows 应为数组")
	require.NotEmpty(t, rowsAny)
	first, ok := rowsAny[0].(map[string]any)
	require.True(t, ok, "行应为对象")
	_, hasRowConsumption := first["total_consumption"]
	_, hasRowReceivable := first["receivable"]
	assert.False(t, hasRowConsumption, "current 行字段 total_consumption 应省略返回")
	assert.False(t, hasRowReceivable, "current 行字段 receivable 应省略返回")
}

// 缺省/summary/未知 view 保持历史累计原行为（金额不因 current 改动变化）。
func TestCR002DefaultAndUnknownViewKeepHistoricalTotals(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	cr002SeedFixtures(t, db)

	for name, query := range map[string]string{
		"default": "page=1&page_size=50",
		"unknown": "view=other&page=1&page_size=50",
	} {
		body := r002Summary(t, query)
		require.Len(t, body.Rows, 4, name+" 应含全部有流水用户 A/B/C/D")
		assert.Equal(t, int64(4), body.Total, name)
		by := cr002RowById(body.Rows)
		// 历史累计：A 授信 200 回款 100 未回款 100；B 100/40/60；C 150/100/50；D 50/0/50
		assert.InDelta(t, 200, by[1].TotalCredit, 1e-9, name+" A 历史累计授信=200")
		assert.InDelta(t, 100, by[1].TotalRepayment, 1e-9, name+" A 历史累计回款=100")
		assert.InDelta(t, 100, by[1].Outstanding, 1e-9, name+" A 未回款=100")
		assert.InDelta(t, 50, by[4].TotalCredit, 1e-9, name+" D 在列（原行为含 cycle0 流水用户）")
		assert.InDelta(t, 500, body.SummaryCredit, 1e-9, name+" 合计=历史累计 200+100+150+50")
		assert.InDelta(t, 240, body.SummaryRepayment, 1e-9, name+" 合计回款=100+40+100+0")
		assert.InDelta(t, 260, body.SummaryOutstanding, 1e-9, name+" 合计未回款=100+60+50+50")
	}
}

// cr002SeedBoundaryFixtures 边界客户（隔离 fixture，不碰 UAT 库）：
//
//	E(5): cycle1 100+回款100 settle；cycle2 100+回款100 settle；cycle3 100+回款40(applied40)
//	      → current 100/40/60（三轮连续，仅最大轮）
//	F(6): cycle1 100+回款130(applied100) settle（超额实收）；cycle2 授信100
//	      → current 100/0/100（超额历史轮不混入）；缺省回款=历史累计 130
//	G(7): cycle1 100+回款40(applied NULL) → current 100/40/60（COALESCE(applied,amount) 兼容）
func cr002SeedBoundaryFixtures(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, u := range []struct {
		id   int
		name string
	}{
		{5, "cr002-e"}, {6, "cr002-f"}, {7, "cr002-g"},
	} {
		r002SeedUser(t, db, u.id, u.name, 0)
	}
	f := func(v float64) *float64 { return &v }
	// E 三轮连续
	cr002SeedRow(t, db, 5, 1, model.CreditRecordTypeCredit, 100, nil)
	cr002SeedRow(t, db, 5, 1, model.CreditRecordTypeRepayment, 100, f(100))
	cr002SeedRow(t, db, 5, 1, model.CreditRecordTypeSettle, 0, nil)
	cr002SeedRow(t, db, 5, 2, model.CreditRecordTypeCredit, 100, nil)
	cr002SeedRow(t, db, 5, 2, model.CreditRecordTypeRepayment, 100, f(100))
	cr002SeedRow(t, db, 5, 2, model.CreditRecordTypeSettle, 0, nil)
	cr002SeedRow(t, db, 5, 3, model.CreditRecordTypeCredit, 100, nil)
	cr002SeedRow(t, db, 5, 3, model.CreditRecordTypeRepayment, 40, f(40))
	// F 超额：实收 130、核销仅 100、settle；再开 cycle2
	cr002SeedRow(t, db, 6, 1, model.CreditRecordTypeCredit, 100, nil)
	cr002SeedRow(t, db, 6, 1, model.CreditRecordTypeRepayment, 130, f(100))
	cr002SeedRow(t, db, 6, 1, model.CreditRecordTypeSettle, 0, nil)
	cr002SeedRow(t, db, 6, 2, model.CreditRecordTypeCredit, 100, nil)
	// G NULL applied
	cr002SeedRow(t, db, 7, 1, model.CreditRecordTypeCredit, 100, nil)
	cr002SeedRow(t, db, 7, 1, model.CreditRecordTypeRepayment, 40, nil)
}

// CR-002 边界：多轮连续、超额实收不混入、NULL applied 兼容、显式 view 值回归。
func TestCR002BoundariesActiveRoundEdgeCases(t *testing.T) {
	db := setupCreditStatsTestDB(t)
	cr002SeedBoundaryFixtures(t, db)

	cur := r002Summary(t, "view=current&page=1&page_size=50")
	require.Len(t, cur.Rows, 3, "current 应含 E/F/G 三个有活动轮客户")
	assert.Equal(t, int64(3), cur.Total)
	by := cr002RowById(cur.Rows)
	assert.InDelta(t, 100, by[5].TotalCredit, 1e-9, "E 当前轮 cycle3 授信=100")
	assert.InDelta(t, 40, by[5].TotalRepayment, 1e-9, "E 本轮回款=40")
	assert.InDelta(t, 60, by[5].Outstanding, 1e-9, "E 未回款=60")
	assert.InDelta(t, 100, by[6].TotalCredit, 1e-9, "F 当前轮 cycle2 授信=100（超额历史轮不混入）")
	assert.InDelta(t, 0, by[6].TotalRepayment, 1e-9, "F 本轮回款=0（历史轮超额实收 130 不混入）")
	assert.InDelta(t, 100, by[6].Outstanding, 1e-9, "F 未回款=100")
	assert.InDelta(t, 100, by[7].TotalCredit, 1e-9, "G 授信=100")
	assert.InDelta(t, 40, by[7].TotalRepayment, 1e-9, "G 回款列=实收 40")
	assert.InDelta(t, 60, by[7].Outstanding, 1e-9, "G 未回款=100−COALESCE(NULL,40)=60")
	assert.InDelta(t, 300, cur.SummaryCredit, 1e-9)
	assert.InDelta(t, 80, cur.SummaryRepayment, 1e-9)
	assert.InDelta(t, 220, cur.SummaryOutstanding, 1e-9)

	// 缺省口径（历史累计）：E=300/240/60、F=200/130/100、G=100/40/60
	def := r002Summary(t, "page=1&page_size=50")
	require.Len(t, def.Rows, 3, "缺省应含 E/F/G")
	dby := cr002RowById(def.Rows)
	assert.InDelta(t, 300, dby[5].TotalCredit, 1e-9, "E 缺省授信=历史累计 300")
	assert.InDelta(t, 240, dby[5].TotalRepayment, 1e-9, "E 缺省回款=历史累计 240")
	assert.InDelta(t, 200, dby[6].TotalCredit, 1e-9, "F 缺省授信=200")
	assert.InDelta(t, 130, dby[6].TotalRepayment, 1e-9, "F 缺省回款=历史累计 130")
	assert.InDelta(t, 600, def.SummaryCredit, 1e-9)
	assert.InDelta(t, 410, def.SummaryRepayment, 1e-9)
	assert.InDelta(t, 220, def.SummaryOutstanding, 1e-9)

	// 显式 view=summary/view=details：金额=历史累计原行为；消耗/应收字段正常返回（非省略）
	for _, q := range []string{"view=summary&page=1&page_size=50", "view=details&page=1&page_size=50"} {
		b := r002Summary(t, q)
		assert.Equal(t, def.SummaryCredit, b.SummaryCredit, q)
		assert.Equal(t, def.SummaryRepayment, b.SummaryRepayment, q)
		raw := cr002SummaryRaw(t, q)
		_, hasConsumption := raw["summary_consumption"]
		_, hasReceivable := raw["summary_receivable"]
		assert.True(t, hasConsumption, q+" summary_consumption 应正常返回")
		assert.True(t, hasReceivable, q+" summary_receivable 应正常返回")
	}
}

// ===== 来自 credit_stats_r004_outstanding_test.go =====
// R-004-4 口径B 契约测试（测试A，2026-12-22）：超回（超额回款）未结清按 0 显示、正浮点残差不钳制。
// 用户选A口径B：维持「未结清不为负、返回 0」，不改展示逻辑，只补契约测试。
// 行为未改 → 本测试落地即绿（非红测）。
// 依据：TASKS-授信.md R-004-4（sumCreditReceivable/GetCreditDetailsSummary/GetCreditDetailsMonthly
// 三处 outstanding<0 钳 0 + 正小额残差保留断言）。
// 只写测试：不改生产、不改既有测试、不 commit/push。

// r004MonthTimestamp 返回给定月份（YYYY-MM）首日的 unix 秒，供月度口径聚合流水。
func r004MonthTimestamp(t *testing.T, month string) int64 {
	t.Helper()
	tt, err := time.ParseInLocation("2006-01", month, time.Now().Location())
	require.NoError(t, err)
	return tt.Unix()
}

// TC-R004-01：sumCreditReceivable 口径——授信 100、回款 130（applied NULL 按 130 核销）
// → outstanding 返回 0（不是 -30）。
func TestR004OverRepaymentOutstandingZeroSumCreditReceivable(t *testing.T) {
	mainDB, _ := t007bCSetup(t)
	t007bCSeedUser(t, mainDB, 1, "r004-overpay")
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeCredit, 100, 1000)
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeRepayment, 130, 2000)

	_, outstanding, err := sumCreditReceivable([]int{1})
	require.NoError(t, err)
	assert.Equal(t, 0.0, outstanding, "超回未结清按 0 显示，不得为负")
}

// TC-R004-02：GetCreditDetailsSummary 超回行 outstanding=0、汇总 outstanding=0。
func TestR004OverRepaymentOutstandingZeroDetailsSummary(t *testing.T) {
	mainDB, _ := t007bCSetup(t)
	t007bCSeedUser(t, mainDB, 1, "r004-overpay-sum")
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeCredit, 100, 1000)
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeRepayment, 130, 2000)

	body := t007bCDetailsSummary(t, "page=1&page_size=10")
	require.Len(t, body.Rows, 1, "恰一条超回行")
	assert.Equal(t, 0.0, body.Rows[0].Outstanding, "超回行 outstanding=0")
	assert.Equal(t, 0.0, body.SummaryOutstanding, "超回汇总 outstanding=0")
}

// TC-R004-03：GetCreditDetailsMonthly 超回行 beginning/ending outstanding=0。
func TestR004OverRepaymentOutstandingZeroDetailsMonthly(t *testing.T) {
	mainDB, _ := t007bCSetup(t)
	t007bCSeedUser(t, mainDB, 1, "r004-overpay-mon")
	ts := r004MonthTimestamp(t, "2026-11")
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeCredit, 100, ts)
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeRepayment, 130, ts+100)

	body := t007bCDetailsMonthly(t, "2026-11", "2026-11")
	require.Len(t, body.Rows, 1, "恰一条超回行")
	assert.Equal(t, 0.0, body.Rows[0].BeginningOutstanding, "超回月初未结清按 0")
	assert.Equal(t, 0.0, body.Rows[0].EndingOutstanding, "超回月末未结清按 0")
}

// TC-R004-04：正小额浮点残差保留——授信 0.30000000000000004、回款 0.3（单行，确定性）
// → outstanding=+5.551115123125783e-17（1 ulp）> 0，不被钳制（只钳负值）。
// 注：多行小数求和的舍入方向由 SQLite 就近舍入决定，不可控；用单行差分构造确定性正残差。
func TestR004PositiveFloatResidualNotClamped(t *testing.T) {
	mainDB, _ := t007bCSetup(t)
	t007bCSeedUser(t, mainDB, 1, "r004-residual")
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeCredit, 0.30000000000000004, 1000)
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeRepayment, 0.3, 2000)

	_, outstanding, err := sumCreditReceivable([]int{1})
	require.NoError(t, err)
	assert.Greater(t, outstanding, 0.0, "正浮点残差保留，不钳 0")
	assert.Less(t, outstanding, 1e-12, "残差为浮点噪声级（~5.6e-17）")
}

// ===== 来自 credit_stats_r009_test.go =====
// T-064 R-009 后端红测先行（测试A，2026-12-22）——4 处置超额容差、6 快照前置白盒。
//
// 契约依据（技术负责人 R-009 拆解）：
// 4：credit_stats.go 处置超额 `req.Amount - remaining > creditAmountTolerance` 才拒绝。
//    锚点：授信 1.00 → 回款 0.70 → 回款 0.60（核销 0.30000000000000004）→ 按显示 0.30 处置放行；0.31 仍拒。
// 6：controller/relay.go 在 FreeModel 分支前统一调 service.EnsureCreditSnapshot（幂等）；
//    service/violation_fee.go 保留调用只复用。
// 红基线预期：4 旧代码 0.30 > 0.29999999999999993 直接拒（红）；0.31 超额拒绝守卫绿；
// 6 旧代码快照在违规费路径末尾才抓（白盒红）。
// 只写测试：不改生产、不改既有测试、不 commit/push。

// TC-R009-04：尾款恰好用完的处置按容差放行；超剩余（0.31）仍 400 CREDIT_DISPOSAL_EXCEED。
func TestR009DisposalExactRemainderTolerance(t *testing.T) {
	db := setupR001CreditStatsDB(t)
	r001SeedUser(t, db, 1, common.RoleAdminUser)
	r001SeedUser(t, db, 3, common.RoleCommonUser)
	r001SeedCreditRound(t, db, 3, 1, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 1.00})
	_, _ = r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":0.70,"business_no":"R-70"}`, 1, common.RoleAdminUser)
	_, _ = r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":0.60,"business_no":"R-60"}`, 1, common.RoleAdminUser)

	w, resp := r001Post(t, db, "/api/credit_stats/disposal",
		`{"user_id":3,"business_no":"R-60","disposal_no":"D-030","amount":0.30,"method":"线下","remark":""}`, 1, common.RoleAdminUser)
	require.Equal(t, http.StatusOK, w.Code, "尾款 0.30 恰好用完必须放行（旧代码 0.30>0.29999999999999993 为红）：%v", resp)
	rows := r001CreditRows(t, db, 3)
	var disposed []model.CreditRecord
	for _, r := range rows {
		if r.Type == model.CreditRecordTypeDisposal {
			disposed = append(disposed, r)
		}
	}
	require.Len(t, disposed, 1, "恰好用完只落 1 条处置")
	assert.InDelta(t, 0.30, disposed[0].Amount, 1e-9)

	w2, resp2 := r001Post(t, db, "/api/credit_stats/disposal",
		`{"user_id":3,"business_no":"R-60","disposal_no":"D-031","amount":0.31,"method":"x","remark":""}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusBadRequest, w2.Code, "超额 0.31 仍须拒绝")
	assert.Equal(t, "CREDIT_DISPOSAL_EXCEED", resp2["code"], "超额拒绝码不变")
}

// TC-R009-06（白盒）：relay.go 在 FreeModel 分支前统一 EnsureCreditSnapshot；violation_fee.go 保留复用调用。
func TestR009SnapshotBeforeFreeModelBranchStatic(t *testing.T) {
	src := t007bCReadFile(t, "relay.go")
	ensureIdx := strings.Index(src, "EnsureCreditSnapshot(c, relayInfo)")
	require.GreaterOrEqual(t, ensureIdx, 0, "relay.go 必须包含快照前置调用")
	freeIdx := strings.Index(src, "priceData.FreeModel")
	require.GreaterOrEqual(t, freeIdx, 0, "必须存在 FreeModel 分支")
	assert.Less(t, ensureIdx, freeIdx, "EnsureCreditSnapshot 必须在 FreeModel 分支之前（违规费复用前置快照）")

	vf, err := os.ReadFile(filepath.Join("..", "service", "violation_fee.go"))
	require.NoError(t, err)
	assert.Contains(t, string(vf), "EnsureCreditSnapshot(ctx, relayInfo)", "违规费路径保留快照调用（幂等复用）")
}

// ===== 来自 credit_stats_r010_test.go =====
// T-069 R-010 后端红测先行（测试A，2026-12-22）——4 处置 remaining>0 前置恢复。
//
// 契约（技术负责人 R-010 拆解）：处置校验 remaining<=0 || req.Amount-remaining>creditAmountTolerance 才拒。
// 锚点：授信 100 全额回款（无超额、remaining=0）后对回款单提交 1e-9 处置 → 必须 400 零写
//（旧 R-009 代码 1e-9−0>1e-9 为 false 放行为红）。
// 只写测试：不改生产、不改既有测试、不 commit/push。

// TC-R010-04：remaining=0 时极小金额处置必须 400 零写。
func TestR010DisposalZeroRemainingRejectsEvenTinyAmount(t *testing.T) {
	db := setupR001CreditStatsDB(t)
	r001SeedUser(t, db, 1, common.RoleAdminUser)
	r001SeedUser(t, db, 3, common.RoleCommonUser)
	r001SeedCreditRound(t, db, 3, 1, &model.CreditRecord{Type: model.CreditRecordTypeCredit, Amount: 100})
	_, _ = r001Post(t, db, "/api/credit_stats/repayment", `{"user_id":3,"amount":100,"business_no":"R-100"}`, 1, common.RoleAdminUser)

	w, resp := r001Post(t, db, "/api/credit_stats/disposal",
		`{"user_id":3,"business_no":"R-100","disposal_no":"D-TINY","amount":1e-9,"method":"x","remark":""}`, 1, common.RoleAdminUser)
	assert.Equal(t, http.StatusBadRequest, w.Code, "remaining=0 时 1e-9 处置必须 400（当前 200 为红）：%v", resp)
	assert.Equal(t, "CREDIT_DISPOSAL_EXCEED", resp["code"])
	rows := r001CreditRows(t, db, 3)
	for _, r := range rows {
		assert.NotEqual(t, model.CreditRecordTypeDisposal, r.Type, "拒绝必须零写")
	}
}

// ===== 来自 credit_stats_t003b_test.go =====
// 测试B T-003 并发 / 回滚注入 / 审计副作用边界验收用例（owner：测试B）。
// 覆盖：同轮并发回款+结清、结清唯一键冲突回滚、同单号并发幂等、异额并发 409、
// 处置并发上限守恒、create 中途失败整体回滚、审计仅在事务成功后写入且幂等不重复。
// 只写测试：不改生产、不改开发A/测试A 文件、不 commit/push。

// t003bSetup 为每个用例准备隔离的 SQLite 文件库：主库多连接（并发 BEGIN IMMEDIATE 竞争）、
// 日志库独立文件（审计日志不抢主库写锁，便于计数断言）。
func t003bSetup(t *testing.T) (*gorm.DB, *gorm.DB) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	dir := t.TempDir()
	mainDB, err := gorm.Open(sqlite.Open(filepath.Join(dir, "t003b-main.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	logDB, err := gorm.Open(sqlite.Open(filepath.Join(dir, "t003b-log.db")), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	require.NoError(t, err)
	for _, db := range []*gorm.DB{mainDB, logDB} {
		sdb, err := db.DB()
		require.NoError(t, err)
		sdb.SetMaxOpenConns(8)
		sdb.SetMaxIdleConns(8)
	}
	prevDB, prevLogDB := model.DB, model.LOG_DB
	prevMain, prevLogType := common.MainDatabaseType(), common.LogDatabaseType()
	prevRedis, prevMem, prevBatch := common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled
	model.DB, model.LOG_DB = mainDB, logDB
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	common.MemoryCacheEnabled = false
	common.BatchUpdateEnabled = false
	require.NoError(t, mainDB.AutoMigrate(&model.User{}, &model.CreditRecord{}, &model.Option{}))
	require.NoError(t, logDB.AutoMigrate(&model.Log{}))
	t.Cleanup(func() {
		if sdb, err := mainDB.DB(); err == nil {
			_ = sdb.Close()
		}
		if sdb, err := logDB.DB(); err == nil {
			_ = sdb.Close()
		}
		model.DB, model.LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLogType)
		common.RedisEnabled, common.MemoryCacheEnabled, common.BatchUpdateEnabled = prevRedis, prevMem, prevBatch
	})
	return mainDB, logDB
}

func t003bSeedUser(t *testing.T, db *gorm.DB, id, role int) {
	t.Helper()
	require.NoError(t, db.Create(&model.User{
		Id: id, Username: fmt.Sprintf("t003b_u%d", id), AffCode: fmt.Sprintf("t003b_a%03d", id), Role: role,
	}).Error)
}

func t003bSeedCredit(t *testing.T, db *gorm.DB, userId int, cycleNo int, amount float64) {
	t.Helper()
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: userId, Type: model.CreditRecordTypeCredit, CycleNo: cycleNo, Amount: amount,
	}).Error)
}

func t003bI(v int) *int { return &v }

type t003bResult struct {
	status int
	body   map[string]interface{}
}

func (r t003bResult) success() bool {
	v, _ := r.body["success"].(bool)
	return v
}

func (r t003bResult) code() string {
	v, _ := r.body["code"].(string)
	return v
}

func (r t003bResult) dataID() int {
	data, ok := r.body["data"].(map[string]interface{})
	if !ok {
		return 0
	}
	id, _ := data["id"].(float64)
	return int(id)
}

func t003bPost(path, body string) t003bResult {
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Set("id", 1)
	c.Set("role", common.RoleAdminUser)
	switch path {
	case "/api/credit_stats/repayment":
		CreateCreditRepayment(c)
	case "/api/credit_stats/disposal":
		CreateCreditDisposal(c)
	}
	var resp map[string]interface{}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return t003bResult{status: w.Code, body: resp}
}

func t003bCallRepayment(body string) t003bResult {
	return t003bPost("/api/credit_stats/repayment", body)
}

func t003bCallDisposal(body string) t003bResult {
	return t003bPost("/api/credit_stats/disposal", body)
}

func t003bRows(t *testing.T, db *gorm.DB, userId int) []model.CreditRecord {
	t.Helper()
	var rows []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", userId).Order("id").Find(&rows).Error)
	return rows
}

func t003bByType(rows []model.CreditRecord, typ int) []model.CreditRecord {
	out := make([]model.CreditRecord, 0, len(rows))
	for _, r := range rows {
		if r.Type == typ {
			out = append(out, r)
		}
	}
	return out
}

// t003bAuditCount 返回当前隔离日志库中的管理审计条数（仅本用例请求产生）。
func t003bAuditCount(t *testing.T, logDB *gorm.DB) int64 {
	t.Helper()
	var n int64
	require.NoError(t, logDB.Model(&model.Log{}).Where("type = ?", model.LogTypeManage).Count(&n).Error)
	return n
}

func t003bRunConcurrently(fns ...func() t003bResult) []t003bResult {
	results := make([]t003bResult, len(fns))
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i, fn := range fns {
		wg.Add(1)
		go func(i int, fn func() t003bResult) {
			defer wg.Done()
			<-start
			results[i] = fn()
		}(i, fn)
	}
	close(start)
	wg.Wait()
	return results
}

// CON：同一轮两笔并发回款（60+60 对未结清 100）必须串行重算：applied={60,40}、
// 只产生 1 条结清事件、无丢失更新/超额核销，两笔各记 1 条审计。
func TestT003BConcurrentRepaymentsSameRoundSettleOnce(t *testing.T) {
	db, logDB := t003bSetup(t)
	t003bSeedUser(t, db, 1, common.RoleAdminUser)
	t003bSeedUser(t, db, 10, common.RoleCommonUser)
	t003bSeedCredit(t, db, 10, 1, 100)

	results := t003bRunConcurrently(
		func() t003bResult { return t003bCallRepayment(`{"user_id":10,"amount":60,"business_no":"C-60A"}`) },
		func() t003bResult { return t003bCallRepayment(`{"user_id":10,"amount":60,"business_no":"C-60B"}`) },
	)
	for i, r := range results {
		assert.Equal(t, http.StatusOK, r.status, "并发回款 %d 状态", i)
		assert.True(t, r.success(), "并发回款 %d 应成功: %v", i, r.body)
		assert.Greater(t, r.dataID(), 0)
	}

	rows := t003bRows(t, db, 10)
	reps := t003bByType(rows, model.CreditRecordTypeRepayment)
	settles := t003bByType(rows, model.CreditRecordTypeSettle)
	require.Len(t, rows, 4, "授信 + 2 回款 + 1 结清")
	require.Len(t, reps, 2)
	require.Len(t, settles, 1, "同轮只能有 1 条结清事件")
	require.NotNil(t, reps[0].AppliedAmount)
	require.NotNil(t, reps[1].AppliedAmount)
	applied := []float64{*reps[0].AppliedAmount, *reps[1].AppliedAmount}
	sort.Float64s(applied)
	assert.InDelta(t, 40.0, applied[0], 1e-9, "后到者只能核销剩余 40")
	assert.InDelta(t, 60.0, applied[1], 1e-9, "先到者核销 60")
	assert.InDelta(t, 60.0, reps[0].Amount, 1e-9, "实收 60 原样保存")
	assert.InDelta(t, 60.0, reps[1].Amount, 1e-9, "实收 60 原样保存")
	assert.Equal(t, 1, settles[0].CycleNo)
	require.NotNil(t, settles[0].SettleKey)
	assert.Equal(t, 1, *settles[0].SettleKey)
	_, credited, err := model.GetActiveCreditSnapshot(10)
	require.NoError(t, err)
	assert.False(t, credited, "结清后应撤标")
	assert.EqualValues(t, 2, t003bAuditCount(t, logDB), "两条新回款各记 1 条审计")
}

// CON：同轮两笔并发全额回款（各 100 对未结清 100）只能一笔成功；另一笔看到已结清
// 必须 403 CREDIT_NO_ACTIVE_ROUND，不得出现两笔 applied=100 或两条结清事件。
func TestT003BConcurrentExactRepaymentSingleSettle(t *testing.T) {
	db, logDB := t003bSetup(t)
	t003bSeedUser(t, db, 1, common.RoleAdminUser)
	t003bSeedUser(t, db, 11, common.RoleCommonUser)
	t003bSeedCredit(t, db, 11, 1, 100)

	results := t003bRunConcurrently(
		func() t003bResult { return t003bCallRepayment(`{"user_id":11,"amount":100,"business_no":"E-A"}`) },
		func() t003bResult { return t003bCallRepayment(`{"user_id":11,"amount":100,"business_no":"E-B"}`) },
	)
	var okCount, forbiddenCount int
	for _, r := range results {
		switch {
		case r.status == http.StatusOK && r.success():
			okCount++
		case r.status == http.StatusForbidden && r.code() == "CREDIT_NO_ACTIVE_ROUND":
			forbiddenCount++
		default:
			t.Fatalf("意外响应: status=%d body=%v", r.status, r.body)
		}
	}
	assert.Equal(t, 1, okCount, "只能一笔入账")
	assert.Equal(t, 1, forbiddenCount, "另一笔应 403 CREDIT_NO_ACTIVE_ROUND")

	rows := t003bRows(t, db, 11)
	reps := t003bByType(rows, model.CreditRecordTypeRepayment)
	settles := t003bByType(rows, model.CreditRecordTypeSettle)
	require.Len(t, rows, 3, "授信 + 1 回款 + 1 结清")
	require.Len(t, reps, 1)
	require.Len(t, settles, 1)
	require.NotNil(t, reps[0].AppliedAmount)
	assert.InDelta(t, 100.0, *reps[0].AppliedAmount, 1e-9)
	assert.InDelta(t, 100.0, reps[0].Amount, 1e-9)
	assert.EqualValues(t, 1, t003bAuditCount(t, logDB), "仅成功入账记 1 条审计，403 不记")
}

// CON：同单号并发——同额两笔都应 200 且返回同一既有行 id、只落 1 行、只记 1 条审计；
// 异额两笔应一笔 200、一笔 409 CREDIT_BIZNO_CONFLICT，冲突方零写入零审计。
func TestT003BConcurrentSameBusinessNo(t *testing.T) {
	db, logDB := t003bSetup(t)
	t003bSeedUser(t, db, 1, common.RoleAdminUser)
	t003bSeedUser(t, db, 12, common.RoleCommonUser)
	t003bSeedUser(t, db, 13, common.RoleCommonUser)
	t003bSeedCredit(t, db, 12, 1, 100)
	t003bSeedCredit(t, db, 13, 1, 100)

	// 同额同单号并发
	same := t003bRunConcurrently(
		func() t003bResult { return t003bCallRepayment(`{"user_id":12,"amount":40,"business_no":"DUP-A"}`) },
		func() t003bResult { return t003bCallRepayment(`{"user_id":12,"amount":40,"business_no":"DUP-A"}`) },
	)
	for i, r := range same {
		assert.Equal(t, http.StatusOK, r.status, "同额并发 %d 状态", i)
		assert.True(t, r.success(), "同额并发 %d 应成功: %v", i, r.body)
	}
	assert.Equal(t, same[0].dataID(), same[1].dataID(), "幂等应返回同一既有行 id")
	rows12 := t003bRows(t, db, 12)
	require.Len(t, rows12, 2, "授信 + 仅 1 条回款")
	require.Len(t, t003bByType(rows12, model.CreditRecordTypeRepayment), 1)
	assert.EqualValues(t, 1, t003bAuditCount(t, logDB), "幂等方不重复记审计")
	assert.Empty(t, t003bByType(rows12, model.CreditRecordTypeSettle), "40<100 不应结清")

	// 异额同单号并发
	diff := t003bRunConcurrently(
		func() t003bResult { return t003bCallRepayment(`{"user_id":13,"amount":40,"business_no":"DUP-B"}`) },
		func() t003bResult { return t003bCallRepayment(`{"user_id":13,"amount":50,"business_no":"DUP-B"}`) },
	)
	var okCount, conflictCount int
	for _, r := range diff {
		switch {
		case r.status == http.StatusOK && r.success():
			okCount++
		case r.status == http.StatusConflict && r.code() == "CREDIT_BIZNO_CONFLICT":
			conflictCount++
		default:
			t.Fatalf("异额并发意外响应: status=%d body=%v", r.status, r.body)
		}
	}
	assert.Equal(t, 1, okCount)
	assert.Equal(t, 1, conflictCount)
	rows13 := t003bRows(t, db, 13)
	require.Len(t, rows13, 2, "仅 1 行入账，冲突方零写入")
	assert.EqualValues(t, 2, t003bAuditCount(t, logDB), "仅两次成功入账各记 1 条审计")
}

// CON：处置并发上限守恒——待处理 20 上两笔并发 15：一成一拒，处置合计 15、余 5；
// 余 5 上两笔并发 5：一成一拒，余 0；待处理 20 上两笔并发 10：均成功、余 0；
// 同 disposal_no 并发：均 200 返回同一 id、只落 1 行、只记 1 条审计。
func TestT003BConcurrentDisposalCap(t *testing.T) {
	db, logDB := t003bSetup(t)
	t003bSeedUser(t, db, 1, common.RoleAdminUser)
	for _, uid := range []int{14, 15, 16} {
		t003bSeedUser(t, db, uid, common.RoleCommonUser)
		t003bSeedCredit(t, db, uid, 1, 100)
		r := t003bCallRepayment(fmt.Sprintf(`{"user_id":%d,"amount":120,"business_no":"OV-%d"}`, uid, uid))
		require.Equal(t, http.StatusOK, r.status, "预置超额回款 %d", uid)
		require.True(t, r.success())
	}
	require.EqualValues(t, 3, t003bAuditCount(t, logDB), "三笔超额回款各 1 条审计")
	source := func(userId int) int {
		reps := t003bByType(t003bRows(t, db, userId), model.CreditRecordTypeRepayment)
		require.Len(t, reps, 1)
		return reps[0].Id
	}

	// 用户 14：待处理 20，两笔并发 15 → 一成一拒
	res := t003bRunConcurrently(
		func() t003bResult {
			return t003bCallDisposal(`{"user_id":14,"business_no":"OV-14","disposal_no":"DP-A","amount":15,"method":"转账","remark":""}`)
		},
		func() t003bResult {
			return t003bCallDisposal(`{"user_id":14,"business_no":"OV-14","disposal_no":"DP-B","amount":15,"method":"转账","remark":""}`)
		},
	)
	var okCount, exceedCount int
	for _, r := range res {
		switch {
		case r.status == http.StatusOK && r.success():
			okCount++
		case r.status == http.StatusBadRequest && r.code() == "CREDIT_DISPOSAL_EXCEED":
			exceedCount++
		default:
			t.Fatalf("处置并发意外响应: status=%d body=%v", r.status, r.body)
		}
	}
	assert.Equal(t, 1, okCount)
	assert.Equal(t, 1, exceedCount)
	rows14 := t003bRows(t, db, 14)
	dis14 := t003bByType(rows14, model.CreditRecordTypeDisposal)
	require.Len(t, dis14, 1, "超限处置不得写行")
	assert.InDelta(t, 15.0, dis14[0].Amount, 1e-9)
	assert.Equal(t, source(14), dis14[0].ParentId, "parent_id 必须为源回款行 id")
	assert.Equal(t, 1, dis14[0].CycleNo)
	assert.EqualValues(t, 4, t003bAuditCount(t, logDB), "仅成功处置记 1 条审计")

	// 用户 14 剩余 5：两笔并发 5 → 一成一拒，处置合计 20
	res = t003bRunConcurrently(
		func() t003bResult {
			return t003bCallDisposal(`{"user_id":14,"business_no":"OV-14","disposal_no":"DP-C","amount":5,"method":"转账","remark":""}`)
		},
		func() t003bResult {
			return t003bCallDisposal(`{"user_id":14,"business_no":"OV-14","disposal_no":"DP-D","amount":5,"method":"转账","remark":""}`)
		},
	)
	okCount, exceedCount = 0, 0
	for _, r := range res {
		switch {
		case r.status == http.StatusOK && r.success():
			okCount++
		case r.status == http.StatusBadRequest && r.code() == "CREDIT_DISPOSAL_EXCEED":
			exceedCount++
		default:
			t.Fatalf("剩余 5 并发处置意外响应: status=%d body=%v", r.status, r.body)
		}
	}
	assert.Equal(t, 1, okCount)
	assert.Equal(t, 1, exceedCount)
	dis14 = t003bByType(t003bRows(t, db, 14), model.CreditRecordTypeDisposal)
	require.Len(t, dis14, 2)
	var sum14 float64
	for _, d := range dis14 {
		sum14 += d.Amount
	}
	assert.InDelta(t, 20.0, sum14, 1e-9, "处置合计不得超过源单待处理 20")
	assert.EqualValues(t, 5, t003bAuditCount(t, logDB))

	// 用户 15：待处理 20，两笔并发 10 → 均成功、合计 20（恰好等于上限允许）
	res = t003bRunConcurrently(
		func() t003bResult {
			return t003bCallDisposal(`{"user_id":15,"business_no":"OV-15","disposal_no":"DP-E","amount":10,"method":"转账","remark":""}`)
		},
		func() t003bResult {
			return t003bCallDisposal(`{"user_id":15,"business_no":"OV-15","disposal_no":"DP-F","amount":10,"method":"转账","remark":""}`)
		},
	)
	for i, r := range res {
		assert.Equal(t, http.StatusOK, r.status, "并发 10 #%d 状态", i)
		assert.True(t, r.success(), "并发 10 #%d 应成功: %v", i, r.body)
	}
	dis15 := t003bByType(t003bRows(t, db, 15), model.CreditRecordTypeDisposal)
	require.Len(t, dis15, 2)
	var sum15 float64
	for _, d := range dis15 {
		sum15 += d.Amount
	}
	assert.InDelta(t, 20.0, sum15, 1e-9)
	assert.EqualValues(t, 7, t003bAuditCount(t, logDB))

	// 用户 16：同 disposal_no 并发 → 均 200 同一 id、只落 1 行、只记 1 条审计
	same := t003bRunConcurrently(
		func() t003bResult {
			return t003bCallDisposal(`{"user_id":16,"business_no":"OV-16","disposal_no":"DP-SAME","amount":15,"method":"转账","remark":""}`)
		},
		func() t003bResult {
			return t003bCallDisposal(`{"user_id":16,"business_no":"OV-16","disposal_no":"DP-SAME","amount":15,"method":"转账","remark":""}`)
		},
	)
	for i, r := range same {
		assert.Equal(t, http.StatusOK, r.status, "同 disposal_no 并发 #%d 状态", i)
		assert.True(t, r.success(), "同 disposal_no 并发 #%d 应成功: %v", i, r.body)
	}
	assert.Equal(t, same[0].dataID(), same[1].dataID(), "幂等应返回同一既有行 id")
	dis16 := t003bByType(t003bRows(t, db, 16), model.CreditRecordTypeDisposal)
	require.Len(t, dis16, 1, "同 disposal_no 只能落 1 行")
	assert.InDelta(t, 15.0, dis16[0].Amount, 1e-9)
	assert.EqualValues(t, 8, t003bAuditCount(t, logDB), "幂等方不重复记审计")
}

// 输入边界：business_no/disposal_no 去空白后按字符数 64 允许、65 拒绝（400 零写入）；
// 首尾空白会被 trim；64 个多字节字符按字符（rune）计数不得误拒。
func TestT003BInputLengthAndTrimBoundaries(t *testing.T) {
	db, _ := t003bSetup(t)
	t003bSeedUser(t, db, 1, common.RoleAdminUser)
	t003bSeedUser(t, db, 30, common.RoleCommonUser)
	t003bSeedUser(t, db, 31, common.RoleCommonUser)
	t003bSeedCredit(t, db, 30, 1, 100)
	t003bSeedCredit(t, db, 31, 1, 100)

	biz64 := strings.Repeat("A", 64)
	biz65 := strings.Repeat("A", 65)
	res := t003bCallRepayment(fmt.Sprintf(`{"user_id":30,"amount":10,"business_no":"  %s  "}`, biz64))
	assert.Equal(t, http.StatusOK, res.status, "trim 后 64 字符应允许: %v", res.body)
	assert.True(t, res.success())
	reps := t003bByType(t003bRows(t, db, 30), model.CreditRecordTypeRepayment)
	require.Len(t, reps, 1)
	require.NotNil(t, reps[0].BusinessNo)
	assert.Equal(t, biz64, *reps[0].BusinessNo, "单号应去除首尾空白后存储")
	// 带空白同单号重试仍命中同一行（幂等）
	again := t003bCallRepayment(fmt.Sprintf(`{"user_id":30,"amount":10,"business_no":" %s "}`, biz64))
	assert.Equal(t, http.StatusOK, again.status)
	assert.Equal(t, res.dataID(), again.dataID())
	assert.Len(t, t003bByType(t003bRows(t, db, 30), model.CreditRecordTypeRepayment), 1)

	res = t003bCallRepayment(fmt.Sprintf(`{"user_id":31,"amount":10,"business_no":"%s"}`, biz65))
	assert.Equal(t, http.StatusBadRequest, res.status, "65 字符单号应 400")
	assert.Len(t, t003bRows(t, db, 31), 1, "超长单号不得写入流水")

	// 多字节字符按 rune 计数：64 个中文字符=192 字节，应允许
	uni64 := strings.Repeat("回", 64)
	res = t003bCallRepayment(fmt.Sprintf(`{"user_id":31,"amount":10,"business_no":"%s"}`, uni64))
	assert.Equal(t, http.StatusOK, res.status, "64 个多字节字符应允许: %v", res.body)
	assert.True(t, res.success())

	// disposal_no 边界：65 拒绝、64 允许
	t003bSeedUser(t, db, 32, common.RoleCommonUser)
	t003bSeedCredit(t, db, 32, 1, 100)
	over := t003bCallRepayment(`{"user_id":32,"amount":120,"business_no":"OV-32"}`)
	require.True(t, over.success())
	bad := t003bCallDisposal(fmt.Sprintf(`{"user_id":32,"business_no":"OV-32","disposal_no":"%s","amount":5,"method":"转账","remark":""}`, strings.Repeat("D", 65)))
	assert.Equal(t, http.StatusBadRequest, bad.status, "65 字符处置凭据号应 400")
	assert.Empty(t, t003bByType(t003bRows(t, db, 32), model.CreditRecordTypeDisposal))
	good := t003bCallDisposal(fmt.Sprintf(`{"user_id":32,"business_no":"OV-32","disposal_no":"%s","amount":5,"method":"转账","remark":""}`, strings.Repeat("D", 64)))
	assert.Equal(t, http.StatusOK, good.status, "64 字符处置凭据号应允许: %v", good.body)
	assert.True(t, good.success())
	assert.Len(t, t003bByType(t003bRows(t, db, 32), model.CreditRecordTypeDisposal), 1)
}

// 回滚注入：结清事件写入失败 → 已插入的回款行必须一起回滚，审计不写；
// 去掉注入后同单号重试应正常入账（证明失败事务未残留 business_no 行）。
func TestT003BRepaymentSettleInsertFailureRollsBack(t *testing.T) {
	db, logDB := t003bSetup(t)
	t003bSeedUser(t, db, 1, common.RoleAdminUser)
	t003bSeedUser(t, db, 20, common.RoleCommonUser)
	t003bSeedCredit(t, db, 20, 1, 100)
	require.NoError(t, db.Exec(`CREATE TRIGGER t003b_fail_settle BEFORE INSERT ON credit_records WHEN NEW.type = 3 BEGIN SELECT RAISE(ABORT, 'injected settle insert failure'); END`).Error)

	res := t003bCallRepayment(`{"user_id":20,"amount":100,"business_no":"RB-1"}`)
	assert.False(t, res.success(), "结清写入失败不得返回成功: %v", res.body)
	assert.Len(t, t003bRows(t, db, 20), 1, "回款行必须随结清失败整体回滚，仅剩授信行")
	assert.EqualValues(t, 0, t003bAuditCount(t, logDB), "事务失败不得写审计")

	require.NoError(t, db.Exec(`DROP TRIGGER t003b_fail_settle`).Error)
	retry := t003bCallRepayment(`{"user_id":20,"amount":100,"business_no":"RB-1"}`)
	assert.Equal(t, http.StatusOK, retry.status)
	assert.True(t, retry.success(), "回滚后同单号重试应正常入账: %v", retry.body)
	assert.Len(t, t003bRows(t, db, 20), 3, "授信 + 回款 + 结清")
	assert.EqualValues(t, 1, t003bAuditCount(t, logDB))
}

// 回滚注入：回款行本身写入失败 → 零写入、零审计，随后可正常重试。
func TestT003BRepaymentInsertFailureRollsBack(t *testing.T) {
	db, logDB := t003bSetup(t)
	t003bSeedUser(t, db, 1, common.RoleAdminUser)
	t003bSeedUser(t, db, 21, common.RoleCommonUser)
	t003bSeedCredit(t, db, 21, 1, 100)
	require.NoError(t, db.Exec(`CREATE TRIGGER t003b_fail_repayment BEFORE INSERT ON credit_records WHEN NEW.type = 2 BEGIN SELECT RAISE(ABORT, 'injected repayment insert failure'); END`).Error)

	res := t003bCallRepayment(`{"user_id":21,"amount":40,"business_no":"RB-2"}`)
	assert.False(t, res.success())
	assert.Len(t, t003bRows(t, db, 21), 1)
	assert.EqualValues(t, 0, t003bAuditCount(t, logDB))

	require.NoError(t, db.Exec(`DROP TRIGGER t003b_fail_repayment`).Error)
	retry := t003bCallRepayment(`{"user_id":21,"amount":40,"business_no":"RB-2"}`)
	assert.True(t, retry.success())
	assert.Len(t, t003bRows(t, db, 21), 2, "授信 + 回款")
	assert.EqualValues(t, 1, t003bAuditCount(t, logDB))
}

// 回滚注入：处置行写入失败 → 零处置行、零审计；随后正常重试成功。
func TestT003BDisposalInsertFailureRollsBack(t *testing.T) {
	db, logDB := t003bSetup(t)
	t003bSeedUser(t, db, 1, common.RoleAdminUser)
	t003bSeedUser(t, db, 23, common.RoleCommonUser)
	t003bSeedCredit(t, db, 23, 1, 100)
	over := t003bCallRepayment(`{"user_id":23,"amount":120,"business_no":"OV-23"}`)
	require.True(t, over.success())
	require.EqualValues(t, 1, t003bAuditCount(t, logDB))

	require.NoError(t, db.Exec(`CREATE TRIGGER t003b_fail_disposal BEFORE INSERT ON credit_records WHEN NEW.type = 4 BEGIN SELECT RAISE(ABORT, 'injected disposal insert failure'); END`).Error)
	res := t003bCallDisposal(`{"user_id":23,"business_no":"OV-23","disposal_no":"DP-23","amount":15,"method":"转账","remark":""}`)
	assert.False(t, res.success())
	assert.Empty(t, t003bByType(t003bRows(t, db, 23), model.CreditRecordTypeDisposal), "处置失败不得残留行")
	assert.EqualValues(t, 1, t003bAuditCount(t, logDB), "处置失败不得写审计")

	require.NoError(t, db.Exec(`DROP TRIGGER t003b_fail_disposal`).Error)
	retry := t003bCallDisposal(`{"user_id":23,"business_no":"OV-23","disposal_no":"DP-23","amount":15,"method":"转账","remark":""}`)
	assert.True(t, retry.success())
	require.Len(t, t003bByType(t003bRows(t, db, 23), model.CreditRecordTypeDisposal), 1)
	assert.EqualValues(t, 2, t003bAuditCount(t, logDB))
}

// 异常数据注入：UNIQUE(user_id, settle_key) 被一条 cycle_no=0 的异常见结清行占用，
// 使轮 1 看似未结清但结清写入必冲突 -> 事务回滚回款行，控制器返回失败而非部分入账。
func TestT003BSettleKeyUniqueConflictRollsBackRepayment(t *testing.T) {
	db, logDB := t003bSetup(t)
	t003bSeedUser(t, db, 1, common.RoleAdminUser)
	t003bSeedUser(t, db, 22, common.RoleCommonUser)
	t003bSeedCredit(t, db, 22, 1, 100)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: 22, Type: model.CreditRecordTypeSettle, CycleNo: 0, SettleKey: t003bI(1), Amount: 0,
	}).Error)

	res := t003bCallRepayment(`{"user_id":22,"amount":100,"business_no":"SK-1"}`)
	assert.False(t, res.success(), "结清唯一键冲突必须返回失败: %v", res.body)
	rows := t003bRows(t, db, 22)
	require.Len(t, rows, 2, "授信 + 既有异常结清行；回款行必须整体回滚")
	assert.Empty(t, t003bByType(rows, model.CreditRecordTypeRepayment))
	assert.EqualValues(t, 0, t003bAuditCount(t, logDB))
}

// ===== 来自 credit_stats_t007b_test.go =====
// R-001 T-007 测试B 边界/异常/兼容/方言核验（控制器侧）：历史读 credited_quota、今日读 LOG_DB 侧表、
// 五读面一致、区间拼接、跨零点/月度边界、旧行空值、失败关闭、SQL 方言静态核验。
// 依据：D:\test\验收准备-授信-测试B-T007.md（T007-19/22/23/24/25/26/27/28/29/32/35 + SQL-B-T007-01..08）。
// 只写测试文件，不改生产、不改开发/测试A 文件、不 commit/push；仅 SQLite 隔离文件库。

func t007bCOpenDB(t *testing.T, path string) *gorm.DB {
	t.Helper()
	db, err := gorm.Open(sqlite.Open(path), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	t.Cleanup(func() { _ = sqlDB.Close() })
	return db
}

// t007bCSetup 建立主库/日志库分离的隔离文件库（split 模式：主库不建 credit_log_snapshot）。
func t007bCSetup(t *testing.T) (*gorm.DB, *gorm.DB) {
	t.Helper()
	prevDB, prevLogDB := model.DB, model.LOG_DB
	prevMain, prevLog := common.MainDatabaseType(), common.LogDatabaseType()
	prevRedis, prevMem := common.RedisEnabled, common.MemoryCacheEnabled
	prevQuota := common.QuotaPerUnit

	dir := t.TempDir()
	mainDB := t007bCOpenDB(t, dir+"/t007b-main.db")
	logDB := t007bCOpenDB(t, dir+"/t007b-log.db")
	model.DB, model.LOG_DB = mainDB, logDB
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	common.RedisEnabled = false
	common.MemoryCacheEnabled = false
	common.QuotaPerUnit = 500_000

	require.NoError(t, mainDB.AutoMigrate(&model.User{}, &model.VipDailyConsumption{}, &model.CreditRecord{},
		&model.Option{}, &model.DailySummary{}))
	require.NoError(t, logDB.AutoMigrate(&model.Log{}, &model.CreditLogSnapshot{}))

	t.Cleanup(func() {
		model.DB, model.LOG_DB = prevDB, prevLogDB
		common.SetDatabaseTypes(prevMain, prevLog)
		common.RedisEnabled, common.MemoryCacheEnabled = prevRedis, prevMem
		common.QuotaPerUnit = prevQuota
	})
	return mainDB, logDB
}

func t007bCSeedUser(t *testing.T, db *gorm.DB, id int, username string) {
	t.Helper()
	require.NoError(t, db.Create(&model.User{Id: id, Username: username, AffCode: fmt.Sprintf("aff%d", id)}).Error)
}

func t007bCSeedCredit(t *testing.T, db *gorm.DB, userID, recordType int, amount float64, createdAt int64) {
	t.Helper()
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: userID, Type: recordType, Amount: amount, CycleNo: 1, CreatedAt: createdAt,
	}).Error)
}

func t007bCSeedVip(t *testing.T, db *gorm.DB, userID int, statDate string, quota, credited int64) {
	t.Helper()
	require.NoError(t, db.Create(&model.VipDailyConsumption{
		UserId: userID, StatDate: statDate, Quota: quota, CreditedQuota: credited,
	}).Error)
}

func t007bCSeedSnapshot(t *testing.T, logDB *gorm.DB, logID, userID, quota int, createdAt int64) {
	t.Helper()
	require.NoError(t, logDB.Create(&model.CreditLogSnapshot{
		LogId: logID, RequestId: fmt.Sprintf("t007b-%d", logID), UserId: userID, CycleNo: 1, Quota: quota, CreatedAt: createdAt,
	}).Error)
}

func t007bCSeedLog(t *testing.T, logDB *gorm.DB, userID, logType, quota int, createdAt int64) {
	t.Helper()
	require.NoError(t, logDB.Create(&model.Log{
		UserId: userID, Type: logType, Quota: quota, CreatedAt: createdAt,
	}).Error)
}

func t007bCDayRange(statDate string) (int64, int64) {
	tt, _ := time.ParseInLocation("2006-01-02", statDate, time.Now().Location())
	return tt.Unix(), tt.AddDate(0, 0, 1).Unix() - 1
}

func t007bCMonthOf(date string) string {
	if len(date) >= 7 {
		return date[:7]
	}
	return date
}

func t007bCGetRaw(t *testing.T, handler gin.HandlerFunc, path string) (int, []byte) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, path, nil)
	handler(c)
	return w.Code, w.Body.Bytes()
}

func t007bCGetMap(t *testing.T, handler gin.HandlerFunc, path string) (int, map[string]interface{}, string) {
	t.Helper()
	code, raw := t007bCGetRaw(t, handler, path)
	var m map[string]interface{}
	require.NoError(t, common.Unmarshal(raw, &m), "响应应为 JSON: %s", string(raw))
	return code, m, string(raw)
}

func t007bCSummary(t *testing.T, startDate, endDate string) creditStatsSummaryResp {
	t.Helper()
	code, raw := t007bCGetRaw(t, GetCreditStatsSummary,
		fmt.Sprintf("/api/credit_stats/summary?start_date=%s&end_date=%s", startDate, endDate))
	require.Equal(t, http.StatusOK, code, string(raw))
	var body struct {
		Success bool                   `json:"success"`
		Data    creditStatsSummaryResp `json:"data"`
		Message string                 `json:"message"`
	}
	require.NoError(t, common.Unmarshal(raw, &body))
	require.True(t, body.Success, string(raw))
	return body.Data
}

type t007bAmountDetailsBody struct {
	Rows     []amountDetailRow `json:"rows"`
	Total    int64             `json:"total"`
	Page     int               `json:"page"`
	PageSize int               `json:"page_size"`
}

func t007bCAmountDetails(t *testing.T, dimension, startDate, endDate string) t007bAmountDetailsBody {
	t.Helper()
	path := fmt.Sprintf("/api/credit_stats/amount_details?dimension=%s&start_date=%s&end_date=%s&page=1&page_size=100",
		dimension, startDate, endDate)
	code, raw := t007bCGetRaw(t, GetCreditAmountDetails, path)
	require.Equal(t, http.StatusOK, code, string(raw))
	var body struct {
		Success bool                   `json:"success"`
		Data    t007bAmountDetailsBody `json:"data"`
		Message string                 `json:"message"`
	}
	require.NoError(t, common.Unmarshal(raw, &body))
	require.True(t, body.Success, string(raw))
	return body.Data
}

type t007bDetailsSummaryBody struct {
	Rows               []creditSummaryRow `json:"rows"`
	Total              int64              `json:"total"`
	SummaryCredit      float64            `json:"summary_credit"`
	SummaryRepayment   float64            `json:"summary_repayment"`
	SummaryOutstanding float64            `json:"summary_outstanding"`
	SummaryConsumption float64            `json:"summary_consumption"`
	SummaryReceivable  float64            `json:"summary_receivable"`
}

func t007bCDetailsSummary(t *testing.T, query string) t007bDetailsSummaryBody {
	t.Helper()
	code, raw := t007bCGetRaw(t, GetCreditDetailsSummary, "/api/credit_stats/details_summary?"+query)
	require.Equal(t, http.StatusOK, code, string(raw))
	var body struct {
		Success bool                    `json:"success"`
		Data    t007bDetailsSummaryBody `json:"data"`
		Message string                  `json:"message"`
	}
	require.NoError(t, common.Unmarshal(raw, &body))
	require.True(t, body.Success, string(raw))
	return body.Data
}

type t007bDetailsMonthlyBody struct {
	Rows               []creditMonthlyRow `json:"rows"`
	Total              int64              `json:"total"`
	SummaryCredit      float64            `json:"summary_credit"`
	SummaryRepayment   float64            `json:"summary_repayment"`
	SummaryConsumption float64            `json:"summary_consumption"`
}

func t007bCDetailsMonthly(t *testing.T, startMonth, endMonth string) t007bDetailsMonthlyBody {
	t.Helper()
	path := fmt.Sprintf("/api/credit_stats/details_monthly?start_month=%s&end_month=%s&page=1&page_size=100", startMonth, endMonth)
	code, raw := t007bCGetRaw(t, GetCreditDetailsMonthly, path)
	require.Equal(t, http.StatusOK, code, string(raw))
	var body struct {
		Success bool                    `json:"success"`
		Data    t007bDetailsMonthlyBody `json:"data"`
		Message string                  `json:"message"`
	}
	require.NoError(t, common.Unmarshal(raw, &body))
	require.True(t, body.Success, string(raw))
	return body.Data
}

func t007bCReadFile(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	require.NoError(t, err, "读取 %s 失败", path)
	return string(b)
}

func t007bCFuncBody(t *testing.T, src, sig string) string {
	t.Helper()
	i := strings.Index(src, sig)
	require.GreaterOrEqual(t, i, 0, "未找到函数签名 %s", sig)
	rest := src[i:]
	j := strings.Index(rest[len(sig):], "\nfunc ")
	if j < 0 {
		return rest
	}
	return rest[:len(sig)+j]
}

func t007bCStripComments(src string) string {
	lines := strings.Split(src, "\n")
	out := make([]string, 0, len(lines))
	inBlock := false
	for _, ln := range lines {
		trimmed := strings.TrimSpace(ln)
		if inBlock {
			if strings.Contains(ln, "*/") {
				inBlock = false
			}
			continue
		}
		if strings.HasPrefix(trimmed, "/*") {
			if !strings.Contains(trimmed, "*/") {
				inBlock = true
			}
			continue
		}
		if strings.HasPrefix(trimmed, "//") {
			continue
		}
		if idx := strings.Index(ln, "//"); idx >= 0 {
			ln = ln[:idx]
		}
		out = append(out, ln)
	}
	return strings.Join(out, "\n")
}

// T007-15（控制器/服务侧）：BackfillVipDailyStats 与 RepairUserStatsTokens 端到端带出 credited_quota；
// 补侧行后修复单日纠正该日、不改相邻日。
func TestT007B15BackfillAndRepairPaths(t *testing.T) {
	mainDB, logDB := t007bCSetup(t)
	require.NoError(t, mainDB.AutoMigrate(&model.VipHourlyConsumption{}))
	now := time.Now()
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	twoDaysAgo := now.AddDate(0, 0, -2).Format("2006-01-02")

	// 前天侧行 200000 / 日志 200000；昨天侧行 100000 / 日志 100000
	s2, _ := t007bCDayRange(twoDaysAgo)
	t007bCSeedLog(t, logDB, 1, model.LogTypeConsume, 200_000, s2+10)
	t007bCSeedSnapshot(t, logDB, 1, 1, 200_000, s2+10)
	s1, _ := t007bCDayRange(yesterday)
	t007bCSeedLog(t, logDB, 1, model.LogTypeConsume, 100_000, s1+10)
	t007bCSeedSnapshot(t, logDB, 2, 1, 100_000, s1+10)

	res, err := service.BackfillVipDailyStats(2)
	require.NoError(t, err)
	require.Len(t, res, 2)
	for _, tc := range []struct {
		date string
		want int64
	}{{twoDaysAgo, 200_000}, {yesterday, 100_000}} {
		var row model.VipDailyConsumption
		require.NoError(t, mainDB.Where("user_id = ? AND stat_date = ?", 1, tc.date).First(&row).Error)
		assert.Equal(t, tc.want, row.CreditedQuota, "BackfillVipDailyStats 应写 %s 的 credited_quota", tc.date)
		assert.Equal(t, 1, res[tc.date], "每日插入 1 个用户行")
	}

	// 补侧行 +25,000 后调 RepairUserStatsTokens 单日修复
	t007bCSeedLog(t, logDB, 1, model.LogTypeConsume, 25_000, s1+20)
	t007bCSeedSnapshot(t, logDB, 3, 1, 25_000, s1+20)
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/user_stats/repair_tokens",
		strings.NewReader(fmt.Sprintf(`{"start_date":%q,"end_date":%q}`, yesterday, yesterday)))
	c.Request.Header.Set("Content-Type", "application/json")
	RepairUserStatsTokens(c)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var resp map[string]interface{}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, true, resp["success"], w.Body.String())

	var fixed, adjacent model.VipDailyConsumption
	require.NoError(t, mainDB.Where("user_id = ? AND stat_date = ?", 1, yesterday).First(&fixed).Error)
	assert.Equal(t, int64(125_000), fixed.CreditedQuota, "Repair 单日修复应纠正目标日 credited_quota")
	assert.Equal(t, int64(125_000), fixed.Quota, "同期 logs 重算")
	require.NoError(t, mainDB.Where("user_id = ? AND stat_date = ?", 1, twoDaysAgo).First(&adjacent).Error)
	assert.Equal(t, int64(200_000), adjacent.CreditedQuota, "相邻日不被修改")
}

// T007-19：旧 quota 口径独立——历史读 credited_quota（60/QPU，不是旧 quota 100/QPU），
// 今日读侧表（不读 logs 全量）；summary/amount_details/details_summary/details_monthly 各读点一致。
func TestT007B19OldQuotaIndependence(t *testing.T) {
	mainDB, logDB := t007bCSetup(t)
	const qpu = 500_000.0
	now := time.Now()
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	today := now.Format("2006-01-02")

	t007bCSeedUser(t, mainDB, 1, "u1")
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeCredit, 100, now.Unix())
	// 历史行：quota=100（旧口径）、credited_quota=60（授信口径）
	t007bCSeedVip(t, mainDB, 1, yesterday, 100, 60)
	// 今日 logs 全量噪声（无侧行 → 不计入今日授信消耗）
	t007bCSeedLog(t, logDB, 1, model.LogTypeConsume, 900, now.Unix())

	// 仅历史区间
	sum := t007bCSummary(t, yesterday, yesterday)
	assert.InDelta(t, 60.0/qpu, sum.CreditConsumption, 1e-12, "summary 历史授信消耗=credited_quota 60/QPU，不是旧 quota 100/QPU")
	assert.InDelta(t, 60.0/qpu, sum.Receivable, 1e-12, "无回款时应收=全时间消耗（仅历史 60/QPU）")

	amt := t007bCAmountDetails(t, "consumption", yesterday, yesterday)
	require.Len(t, amt.Rows, 1)
	assert.Equal(t, 1, amt.Rows[0].UserId)
	assert.InDelta(t, 60.0/qpu, amt.Rows[0].Amount, 1e-12, "amount_details(consumption) 取 60/QPU")

	ds := t007bCDetailsSummary(t, "page=1&page_size=100")
	require.Len(t, ds.Rows, 1)
	assert.InDelta(t, 60.0/qpu, ds.Rows[0].TotalConsumption, 1e-12, "details_summary.total_consumption=60/QPU")
	assert.InDelta(t, 60.0/qpu, ds.Rows[0].Receivable, 1e-12)
	assert.InDelta(t, 60.0/qpu, ds.SummaryConsumption, 1e-12)
	assert.InDelta(t, 60.0/qpu, ds.SummaryReceivable, 1e-12)

	// 今日补侧行 80（logs 仍为 900）
	t007bCSeedSnapshot(t, logDB, 2, 1, 80, now.Unix())
	sumToday := t007bCSummary(t, today, today)
	assert.InDelta(t, 80.0/qpu, sumToday.CreditConsumption, 1e-12, "今日授信消耗=侧表 80/QPU，不是 logs 900/QPU")

	amtToday := t007bCAmountDetails(t, "consumption", today, today)
	require.Len(t, amtToday.Rows, 1)
	assert.InDelta(t, 80.0/qpu, amtToday.Rows[0].Amount, 1e-12, "今日 amount_details=80/QPU")

	ds2 := t007bCDetailsSummary(t, "page=1&page_size=100")
	require.Len(t, ds2.Rows, 1)
	assert.InDelta(t, 140.0/qpu, ds2.Rows[0].TotalConsumption, 1e-12, "全时间=历史 credited 60+今日侧行 80")
	assert.InDelta(t, 140.0/qpu, ds2.SummaryConsumption, 1e-12)

	mon := t007bCDetailsMonthly(t, t007bCMonthOf(yesterday), t007bCMonthOf(today))
	var monthSum float64
	for _, r := range mon.Rows {
		monthSum += r.MonthConsumption
	}
	assert.InDelta(t, 140.0/qpu, monthSum, 1e-12, "details_monthly 月消耗合计=历史 60+今日 80")
	assert.InDelta(t, 140.0/qpu, mon.SummaryConsumption, 1e-12)
}

// t007bCTodayCHAndNonCH 拆分 sumTodayConsumptionByUsers 源码中的 ClickHouse 分支与非 CH 路径：
// 方案A 下 CH 分支回退原 logs 口径，非 CH 路径仍只读 CreditLogSnapshot。
func t007bCTodayCHAndNonCH(t *testing.T, todayCode string) (string, string) {
	t.Helper()
	chStart := strings.Index(todayCode, "UsingLogDatabase(common.DatabaseTypeClickHouse)")
	require.GreaterOrEqual(t, chStart, 0, "今日聚合必须存在 ClickHouse 分支")
	chEndRel := strings.Index(todayCode[chStart:], "if err := query.")
	require.Greater(t, chEndRel, 0, "ClickHouse 分支后应回到统一查询")
	return todayCode[chStart : chStart+chEndRel], todayCode[:chStart] + todayCode[chStart+chEndRel:]
}

// T007-22：今日源切换——非 CH 路径只读 LOG_DB 侧表（不读 logs）；CH 分支按方案A 回退原 logs；
// refund 负值计入不被抹平；日志表不可用也能完成日聚合（SQLite 非 CH 路径）。
func TestT007B22TodayReadsSideTableNotLogs(t *testing.T) {
	mainDB, logDB := t007bCSetup(t)
	now := time.Now()
	today := now.Format("2006-01-02")
	nowUnix := now.Unix()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()

	t007bCSeedUser(t, mainDB, 1, "u1")
	t007bCSeedUser(t, mainDB, 2, "u2")
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeCredit, 100, nowUnix)
	t007bCSeedCredit(t, mainDB, 2, model.CreditRecordTypeCredit, 100, nowUnix)
	// 今日侧行：用户1 +500000-200000=300000；用户2 -200000；合计 100000
	t007bCSeedSnapshot(t, logDB, 1, 1, 500_000, nowUnix)
	t007bCSeedSnapshot(t, logDB, 2, 1, -200_000, nowUnix)
	t007bCSeedSnapshot(t, logDB, 3, 2, -200_000, nowUnix)
	// 今日 logs 全量远大于侧表（不得被读）
	t007bCSeedLog(t, logDB, 1, model.LogTypeConsume, 5_000_000, nowUnix)
	t007bCSeedLog(t, logDB, 2, model.LogTypeConsume, 2_000_000, nowUnix)

	sum := t007bCSummary(t, today, today)
	assert.InDelta(t, 0.2, sum.CreditConsumption, 1e-9, "今日=侧表净额 (300000-200000)/500000=0.2；负值计入不抹平；不是 logs 14")

	amt := t007bCAmountDetails(t, "consumption", today, today)
	require.Len(t, amt.Rows, 1, "负值用户不出现在正额明细（既有行为）")
	assert.Equal(t, 1, amt.Rows[0].UserId)
	assert.InDelta(t, 0.6, amt.Rows[0].Amount, 1e-9, "用户1 今日侧表净额 0.6")

	// 证明今日聚合不访问 logs：重命名 logs 表后直接调用聚合仍成功
	require.NoError(t, logDB.Exec("ALTER TABLE logs RENAME TO logs_t007b_broken").Error)
	restored := false
	restore := func() {
		if !restored {
			_ = logDB.Exec("ALTER TABLE logs_t007b_broken RENAME TO logs").Error
			restored = true
		}
	}
	defer restore()
	m, err := sumTodayConsumptionByUsers(start, nowUnix, []int{1, 2})
	restore()
	require.NoError(t, err, "sumTodayConsumptionByUsers 不得依赖 logs 表")
	assert.Equal(t, int64(300_000), m[1])
	assert.Equal(t, int64(-200_000), m[2])

	// 静态：非 CH 路径仍只读 CreditLogSnapshot、不读 logs；CH 分支回退原 logs 口径（方案A）
	todayCode := t007bCStripComments(t007bCFuncBody(t, t007bCReadFile(t, "credit_stats.go"), "func sumTodayConsumptionByUsers("))
	chBranch, nonCHPath := t007bCTodayCHAndNonCH(t, todayCode)
	assert.Contains(t, chBranch, "model.Log{", "ClickHouse 分支回退原 logs 口径")
	assert.Contains(t, chBranch, "NetQuotaSumExpr", "ClickHouse 分支回退原 logs 净消耗表达式")
	assert.Contains(t, todayCode, "model.LOG_DB.Model(&model.CreditLogSnapshot{})")
	assert.Contains(t, nonCHPath, "model.LOG_DB.Model(&model.CreditLogSnapshot{})", "非 CH 路径仍读授信侧表")
	assert.NotContains(t, nonCHPath, "model.Log{", "非 CH 路径不读 logs 表")
	assert.NotContains(t, nonCHPath, "NetQuotaSumExpr", "非 CH 路径不套 logs 净消耗表达式")
}

// T007-23：split LOG_DB 隔离——主库无侧表；今日读日志库侧表；批任务写主库；历史读主库 credited_quota。
func TestT007B23SplitLogDBIsolation(t *testing.T) {
	mainDB, logDB := t007bCSetup(t)
	now := time.Now()
	today := now.Format("2006-01-02")
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	nowUnix := now.Unix()

	var mainHasSide int64
	require.NoError(t, mainDB.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='credit_log_snapshot'").Scan(&mainHasSide).Error)
	require.Zero(t, mainHasSide, "split 主库不应建 credit_log_snapshot")

	t007bCSeedUser(t, mainDB, 1, "u1")
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeCredit, 100, nowUnix)
	// 今日侧行在日志库
	t007bCSeedSnapshot(t, logDB, 1, 1, 250_000, nowUnix)
	// 昨日侧行（日志库），供批任务聚合
	yStart, _ := t007bCDayRange(yesterday)
	t007bCSeedSnapshot(t, logDB, 2, 1, 500_000, yStart+10)

	sumToday := t007bCSummary(t, today, today)
	assert.InDelta(t, 0.5, sumToday.CreditConsumption, 1e-9, "今日读 LOG_DB 侧表（主库无侧表也不报 no such table）")

	_, err := model.RunVipDailyStat(yesterday)
	require.NoError(t, err, "split 模式批任务读日志库侧表")
	var row model.VipDailyConsumption
	require.NoError(t, mainDB.Where("user_id = ? AND stat_date = ?", 1, yesterday).First(&row).Error)
	assert.Equal(t, int64(500_000), row.CreditedQuota, "批任务写主库 credited_quota")
	sumHist := t007bCSummary(t, yesterday, yesterday)
	assert.InDelta(t, 1.0, sumHist.CreditConsumption, 1e-9, "历史读主库 credited_quota")

	var logHasVip int64
	require.NoError(t, logDB.Raw("SELECT COUNT(*) FROM sqlite_master WHERE type='table' AND name='vip_daily_consumptions'").Scan(&logHasVip).Error)
	assert.Zero(t, logHasVip, "日志库不写 vip_daily_consumptions")
}

// T007-24：历史段非 ClickHouse 读 credited_quota；ClickHouse 分支直接 SUM(quota)（R-003 T-039，
// 老库历史行 credited_quota 未回填前不依赖回填）；startDate=="" 全时间口径（历史+今日侧表）正确。
func TestT007B24HistoryReadsCreditedQuota(t *testing.T) {
	src := t007bCReadFile(t, "credit_stats.go")
	byUsers := t007bCStripComments(t007bCFuncBody(t, src, "func sumCreditConsumptionByUsers("))
	byUsersDefault := `selectExpr := "user_id, COALESCE(SUM(credited_quota), 0) AS total"`
	byUsersCH := `selectExpr = "user_id, COALESCE(SUM(quota), 0) AS total"`
	assert.Contains(t, byUsers, byUsersDefault, "非 ClickHouse 默认仍读 credited_quota")
	assert.Contains(t, byUsers, "if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {", "CH 分支须以 UsingLogDatabase(ClickHouse) 守卫")
	assert.Contains(t, byUsers, byUsersCH, "ClickHouse 分支改用旧 quota 列")
	assert.Contains(t, byUsers, `Where("stat_date <= ?", histEnd)`)
	assert.Contains(t, byUsers, `Where("stat_date >= ?", startDate)`)
	assert.Contains(t, byUsers, "tx.Select(selectExpr)")
	assert.Equal(t, 1, strings.Count(byUsers, "SUM(quota)"), "仅 CH 分支出现一处 SUM(quota)")
	assert.Equal(t, 1, strings.Count(byUsers, "SUM(credited_quota)"), "非 CH 默认仅一处 credited_quota")
	byCondIdx := strings.Index(byUsers, "if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {")
	byCHIdx := strings.Index(byUsers, byUsersCH)
	bySelectIdx := strings.Index(byUsers, "tx.Select(selectExpr)")
	require.True(t, byCondIdx >= 0 && byCHIdx > byCondIdx && bySelectIdx > byCHIdx,
		"历史日 CH 分支须在默认表达式后覆盖并统一经 tx.Select(selectExpr) 执行")

	monthly := t007bCStripComments(t007bCFuncBody(t, src, "func sumCreditConsumptionByUserMonth("))
	monthlyDefault := `selectExpr := "SUBSTR(stat_date, 1, 7) AS month, user_id, COALESCE(SUM(credited_quota), 0) AS total"`
	monthlyCH := `selectExpr = "SUBSTR(stat_date, 1, 7) AS month, user_id, COALESCE(SUM(quota), 0) AS total"`
	assert.Contains(t, monthly, monthlyDefault, "月度非 ClickHouse 默认仍读 credited_quota")
	assert.Contains(t, monthly, "if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {", "月度 CH 分支须以 UsingLogDatabase(ClickHouse) 守卫")
	assert.Contains(t, monthly, monthlyCH, "月度 ClickHouse 分支改用旧 quota 列")
	assert.Contains(t, monthly, "SUBSTR(stat_date, 1, 7)")
	assert.Contains(t, monthly, "Select(selectExpr)")
	assert.Equal(t, 1, strings.Count(monthly, "SUM(quota)"), "月度仅 CH 分支出现一处 SUM(quota)")
	assert.Equal(t, 1, strings.Count(monthly, "SUM(credited_quota)"), "月度非 CH 默认仅一处 credited_quota")
	monCondIdx := strings.Index(monthly, "if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {")
	monCHIdx := strings.Index(monthly, monthlyCH)
	monSelectIdx := strings.Index(monthly, "Select(selectExpr)")
	require.True(t, monCondIdx >= 0 && monCHIdx > monCondIdx && monSelectIdx > monCHIdx,
		"月度历史 CH 分支须在默认表达式后覆盖并统一经 Select(selectExpr) 执行")

	mainDB, logDB := t007bCSetup(t)
	now := time.Now()
	today := now.Format("2006-01-02")
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	weekAgo := now.AddDate(0, 0, -6).Format("2006-01-02")

	t007bCSeedUser(t, mainDB, 1, "u1")
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeCredit, 100, now.Unix())
	// 历史行：旧 quota=9,000,000，credited=300,000（$0.6）；今日侧行 200,000（$0.4）
	t007bCSeedVip(t, mainDB, 1, yesterday, 9_000_000, 300_000)
	t007bCSeedSnapshot(t, logDB, 1, 1, 200_000, now.Unix())

	sumHist := t007bCSummary(t, yesterday, yesterday)
	assert.InDelta(t, 0.6, sumHist.CreditConsumption, 1e-9, "历史段只读 credited_quota")
	assert.InDelta(t, 1.0, sumHist.Receivable, 1e-9, "应收全时间=历史 credited 0.6+今日侧行 0.4，旧 quota 不参与")
	sumAll := t007bCSummary(t, weekAgo, today)
	assert.InDelta(t, 1.0, sumAll.CreditConsumption, 1e-9, "全时间=历史 credited_quota+今日侧表")

	ds := t007bCDetailsSummary(t, "page=1&page_size=100")
	require.Len(t, ds.Rows, 1)
	assert.InDelta(t, 1.0, ds.Rows[0].TotalConsumption, 1e-9)
	assert.InDelta(t, 1.0, ds.Rows[0].Receivable, 1e-9)

	amt := t007bCAmountDetails(t, "consumption", weekAgo, today)
	require.Len(t, amt.Rows, 1)
	assert.InDelta(t, 1.0, amt.Rows[0].Amount, 1e-9)

	mon := t007bCDetailsMonthly(t, t007bCMonthOf(weekAgo), t007bCMonthOf(today))
	var msum float64
	for _, r := range mon.Rows {
		msum += r.MonthConsumption
	}
	assert.InDelta(t, 1.0, msum, 1e-9)
	assert.InDelta(t, 1.0, mon.SummaryConsumption, 1e-9)
}

// T007-25：五读点一致——summary.credit_consumption / amount_details(consumption) /
// details_summary.total_consumption+summary_consumption+receivable / details_monthly.month_consumption+summary_consumption /
// summary.receivable（全时间）。
func TestT007B25FiveReadPointsConsistency(t *testing.T) {
	mainDB, logDB := t007bCSetup(t)
	now := time.Now()
	today := now.Format("2006-01-02")
	weekAgo := now.AddDate(0, 0, -6).Format("2006-01-02")
	hist := now.AddDate(0, 0, -2).Format("2006-01-02")

	t007bCSeedUser(t, mainDB, 1, "u1")
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeCredit, 100, now.Unix())
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeRepayment, 1, now.Unix())
	t007bCSeedVip(t, mainDB, 1, hist, 5_000_000, 400_000)   // $0.8
	t007bCSeedSnapshot(t, logDB, 1, 1, 200_000, now.Unix()) // $0.4
	t007bCSeedLog(t, logDB, 1, model.LogTypeConsume, 4_000_000, now.Unix())

	sum := t007bCSummary(t, weekAgo, today)
	assert.InDelta(t, 1.2, sum.CreditConsumption, 1e-9, "历史 0.8+今日 0.4=1.2")
	assert.InDelta(t, 0.2, sum.Receivable, 1e-9, "全时间消耗 1.2 - 回款 1 = 0.2")

	amt := t007bCAmountDetails(t, "consumption", weekAgo, today)
	require.Len(t, amt.Rows, 1)
	assert.InDelta(t, 1.2, amt.Rows[0].Amount, 1e-9, "amount_details(consumption)=1.2")

	ds := t007bCDetailsSummary(t, "page=1&page_size=100")
	require.Len(t, ds.Rows, 1)
	assert.InDelta(t, 1.2, ds.Rows[0].TotalConsumption, 1e-9, "details_summary.total_consumption=1.2")
	assert.InDelta(t, 0.2, ds.Rows[0].Receivable, 1e-9, "details_summary.receivable=0.2")
	assert.InDelta(t, 1.2, ds.SummaryConsumption, 1e-9, "details_summary.summary_consumption=1.2")
	assert.InDelta(t, 0.2, ds.SummaryReceivable, 1e-9, "details_summary.summary_receivable=0.2")

	mon := t007bCDetailsMonthly(t, t007bCMonthOf(weekAgo), t007bCMonthOf(today))
	var msum float64
	for _, r := range mon.Rows {
		msum += r.MonthConsumption
	}
	assert.InDelta(t, 1.2, msum, 1e-9, "details_monthly.month_consumption 合计=1.2")
	assert.InDelta(t, 1.2, mon.SummaryConsumption, 1e-9, "details_monthly.summary_consumption=1.2")
	assert.InDelta(t, sum.Receivable, ds.Rows[0].Receivable, 1e-9, "summary.receivable 与 details_summary 一致")
}

// T007-26：区间拼接——[D-1, today]=历史 credited + 今日侧表；仅历史/仅今天/未来日；今日不重复计入。
func TestT007B26RangeConcatenation(t *testing.T) {
	mainDB, logDB := t007bCSetup(t)
	const qpu = 500_000.0
	now := time.Now()
	today := now.Format("2006-01-02")
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	dMinus1 := now.AddDate(0, 0, -2).Format("2006-01-02")
	tomorrow := now.AddDate(0, 0, 1).Format("2006-01-02")

	t007bCSeedUser(t, mainDB, 1, "u1")
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeCredit, 100, now.Unix())
	t007bCSeedVip(t, mainDB, 1, dMinus1, 0, 100)
	t007bCSeedVip(t, mainDB, 1, yesterday, 0, 200)
	t007bCSeedSnapshot(t, logDB, 1, 1, 400, now.Unix())

	assert.InDelta(t, 300.0/qpu, t007bCSummary(t, dMinus1, yesterday).CreditConsumption, 1e-12, "仅历史区间=D-1+yesterday")
	assert.InDelta(t, 200.0/qpu, t007bCSummary(t, yesterday, yesterday).CreditConsumption, 1e-12)
	assert.InDelta(t, 400.0/qpu, t007bCSummary(t, today, today).CreditConsumption, 1e-12, "仅今天=侧表")
	assert.InDelta(t, 700.0/qpu, t007bCSummary(t, dMinus1, today).CreditConsumption, 1e-12, "跨今天=历史300+今日400，今日不重复")
	assert.InDelta(t, 700.0/qpu, t007bCSummary(t, dMinus1, tomorrow).CreditConsumption, 1e-12, "未来终点截断到昨天+今日，不重复")
	assert.InDelta(t, 0.0, t007bCSummary(t, tomorrow, tomorrow).CreditConsumption, 1e-12, "未来日=0")

	hs, he, inc := splitCreditRange(dMinus1, yesterday)
	assert.Equal(t, dMinus1, hs)
	assert.Equal(t, yesterday, he)
	assert.False(t, inc)
	hs, he, inc = splitCreditRange(today, tomorrow)
	assert.Equal(t, "", hs)
	assert.Equal(t, "", he)
	assert.True(t, inc)
	hs, he, inc = splitCreditRange(dMinus1, today)
	assert.Equal(t, dMinus1, hs)
	assert.Equal(t, yesterday, he)
	assert.True(t, inc)

	ts, te := todayUnixRange()
	assert.Equal(t, 0, time.Unix(ts, 0).In(time.Local).Hour(), "todayUnixRange 起点为本地 00:00:00")
	assert.Equal(t, 0, time.Unix(ts, 0).In(time.Local).Minute())
	assert.LessOrEqual(t, te, time.Now().Unix())
}

// T007-27：跨零点连续性——D 23:59:59 归 D 批任务；D+1 00:00:00 起进入今日实时；跨日合计=侧表全窗 SUM。
func TestT007B27MidnightContinuity(t *testing.T) {
	mainDB, logDB := t007bCSetup(t)
	now := time.Now()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	today := todayStart.Format("2006-01-02")
	yesterday := todayStart.AddDate(0, 0, -1).Format("2006-01-02")

	t007bCSeedUser(t, mainDB, 1, "u1")
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeCredit, 100, now.Unix())
	// D 23:59:59 与 D+1 00:00:00
	t007bCSeedSnapshot(t, logDB, 1, 1, 300_000, todayStart.Unix()-1)
	t007bCSeedSnapshot(t, logDB, 2, 1, 700_000, todayStart.Unix())

	_, err := model.RunVipDailyStat(yesterday)
	require.NoError(t, err)
	var row model.VipDailyConsumption
	require.NoError(t, mainDB.Where("user_id = ? AND stat_date = ?", 1, yesterday).First(&row).Error)
	assert.Equal(t, int64(300_000), row.CreditedQuota, "昨日 23:59:59 归昨日批任务")

	sumToday := t007bCSummary(t, today, today)
	assert.InDelta(t, 1.4, sumToday.CreditConsumption, 1e-9, "今日只含 00:00:00 的 700000/QPU，不含昨日残留")
	sumCross := t007bCSummary(t, yesterday, today)
	assert.InDelta(t, 2.0, sumCross.CreditConsumption, 1e-9, "跨 D/D+1 合计=侧表全窗 1000000/QPU，无 1 秒重叠/漏计")
	sumY := t007bCSummary(t, yesterday, yesterday)
	assert.InDelta(t, 0.6, sumY.CreditConsumption, 1e-9)
}

// T007-28：月度边界——历史月按 SUBSTR(stat_date,1,7) 分月读 credited_quota；当月含今日侧表；
// 今日汇总行被 histEnd 截断；跨年区间正确。
func TestT007B28MonthlyBoundaries(t *testing.T) {
	mainDB, logDB := t007bCSetup(t)
	const qpu = 500_000.0
	now := time.Now()
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())
	today := todayStart.Format("2006-01-02")
	yesterday := todayStart.AddDate(0, 0, -1)
	thisMonthStart := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location())
	lastMonthStart := thisMonthStart.AddDate(0, -1, 0)
	lastMonth := lastMonthStart.Format("2006-01")
	thisMonth := thisMonthStart.Format("2006-01")

	t007bCSeedUser(t, mainDB, 1, "u1")
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeCredit, 100, now.Unix())
	t007bCSeedVip(t, mainDB, 1, lastMonthStart.AddDate(0, 0, 14).Format("2006-01-02"), 0, 100_000)
	seedThisMonthHistory := yesterday.Month() == thisMonthStart.Month() && yesterday.Year() == thisMonthStart.Year()
	if seedThisMonthHistory {
		t007bCSeedVip(t, mainDB, 1, yesterday.Format("2006-01-02"), 0, 200_000)
	}
	// 今日误写入的汇总行（应被 histEnd 截断忽略）+ 今日侧行 50,000
	t007bCSeedVip(t, mainDB, 1, today, 0, 999_999)
	t007bCSeedSnapshot(t, logDB, 1, 1, 50_000, now.Unix())

	body := t007bCDetailsMonthly(t, lastMonth, thisMonth)
	got := map[string]float64{}
	for _, r := range body.Rows {
		got[r.Month] = r.MonthConsumption
	}
	wantThis := 50_000.0
	if seedThisMonthHistory {
		wantThis += 200_000
	}
	assert.InDelta(t, 100_000.0/qpu, got[lastMonth], 1e-9, "上月只计上月 credited_quota")
	assert.InDelta(t, wantThis/qpu, got[thisMonth], 1e-9, "本月=本月历史(<=昨日)+今日侧表；今日汇总行被截断")
	assert.InDelta(t, (100_000+wantThis)/qpu, body.SummaryConsumption, 1e-9)

	// 跨年固定月份（2025-12 → 2026-01）
	require.NoError(t, mainDB.Create(&model.User{Id: 2, Username: "u2", AffCode: "aff2"}).Error)
	require.NoError(t, mainDB.Create(&model.CreditRecord{UserId: 2, Type: model.CreditRecordTypeCredit, Amount: 10, CycleNo: 1, CreatedAt: now.Unix()}).Error)
	require.NoError(t, mainDB.Create(&model.VipDailyConsumption{UserId: 2, StatDate: "2025-12-31", CreditedQuota: 300_000}).Error)
	require.NoError(t, mainDB.Create(&model.VipDailyConsumption{UserId: 2, StatDate: "2026-01-01", CreditedQuota: 400_000}).Error)
	cross := t007bCDetailsMonthly(t, "2025-12", "2026-01")
	crossGot := map[string]float64{}
	for _, r := range cross.Rows {
		if r.UserId == 2 {
			crossGot[r.Month] = r.MonthConsumption
		}
	}
	assert.InDelta(t, 0.6, crossGot["2025-12"], 1e-9, "2025-12 只含 2025-12 行")
	assert.InDelta(t, 0.8, crossGot["2026-01"], 1e-9, "2026-01 只含 2026-01 行")
	assert.InDelta(t, 1.4, cross.SummaryConsumption, 1e-9, "跨年两月合计")
}

// T007-29：历史空/旧数据——旧行 credited_quota=0 时授信消耗显示 0（不回退 quota、不回填）；
// 旧 quota 列及其它接口（GetVipDailyConsumptionInRange / SumVipDailyAggregate）口径不变。
func TestT007B29OldRowsZeroHistoryAndQuotaPreserved(t *testing.T) {
	mainDB, _ := t007bCSetup(t)
	now := time.Now()
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	lastMonth := time.Date(now.Year(), now.Month(), 1, 0, 0, 0, 0, now.Location()).AddDate(0, -1, 0).Format("2006-01")
	thisMonth := now.Format("2006-01")

	t007bCSeedUser(t, mainDB, 1, "u1")
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeCredit, 100, now.Unix())
	require.NoError(t, mainDB.Create(&model.VipDailyConsumption{
		UserId: 1, StatDate: yesterday, Quota: 9_000_000, CreditedQuota: 0, RequestCount: 7, Tokens: 1234,
	}).Error)

	sum := t007bCSummary(t, yesterday, yesterday)
	assert.InDelta(t, 0.0, sum.CreditConsumption, 1e-12, "旧行 credited_quota=0 → 历史授信消耗 0，不回退 quota")
	assert.InDelta(t, 0.0, sum.Receivable, 1e-12)

	amt := t007bCAmountDetails(t, "consumption", yesterday, yesterday)
	assert.Empty(t, amt.Rows, "0 金额不出现在消耗明细")

	ds := t007bCDetailsSummary(t, "page=1&page_size=100")
	require.Len(t, ds.Rows, 1)
	assert.InDelta(t, 0.0, ds.Rows[0].TotalConsumption, 1e-12, "details_summary 不回退旧 quota")
	assert.InDelta(t, 0.0, ds.SummaryConsumption, 1e-12)

	mon := t007bCDetailsMonthly(t, lastMonth, thisMonth)
	for _, r := range mon.Rows {
		assert.InDelta(t, 0.0, r.MonthConsumption, 1e-12, "details_monthly 不回退旧 quota")
	}
	assert.InDelta(t, 0.0, mon.SummaryConsumption, 1e-12)

	// 旧 quota 列仍供既有接口使用
	inRange, err := model.GetVipDailyConsumptionInRange([]int{1}, yesterday, yesterday)
	require.NoError(t, err)
	entry, ok := inRange[1][yesterday]
	require.True(t, ok)
	assert.Equal(t, int64(9_000_000), entry.Quota, "GetVipDailyConsumptionInRange 仍读旧 quota")
	assert.Equal(t, int64(7), entry.RequestCount)
	assert.Equal(t, int64(1234), entry.Tokens)

	agg, err := model.SumVipDailyAggregate([]int{1}, yesterday, yesterday)
	require.NoError(t, err)
	assert.Equal(t, int64(9_000_000), agg.Quota, "SumVipDailyAggregate 仍读旧 quota")
	assert.Equal(t, int64(7), agg.RequestCount)
	assert.Equal(t, int64(1234), agg.Tokens)
}

// T007-32（控制器侧）：侧表不可用时今日/全时间接口返回 success:false（不静默 0）；恢复后重试成功。
func TestT007B32ControllerFailureNotSilent(t *testing.T) {
	mainDB, logDB := t007bCSetup(t)
	now := time.Now()
	today := now.Format("2006-01-02")
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")

	t007bCSeedUser(t, mainDB, 1, "u1")
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeCredit, 100, now.Unix())
	t007bCSeedVip(t, mainDB, 1, yesterday, 0, 300_000)
	t007bCSeedSnapshot(t, logDB, 1, 1, 200_000, now.Unix())

	require.NoError(t, logDB.Exec("ALTER TABLE credit_log_snapshot RENAME TO credit_log_snapshot_broken").Error)
	restored := false
	restore := func() {
		if !restored {
			_ = logDB.Exec("ALTER TABLE credit_log_snapshot_broken RENAME TO credit_log_snapshot").Error
			restored = true
		}
	}
	defer restore()

	assertFailed := func(name string, handler gin.HandlerFunc, path string) {
		code, m, raw := t007bCGetMap(t, handler, path)
		assert.Equal(t, http.StatusOK, code, "%s 业务失败应为 HTTP 200 + success:false: %s", name, raw)
		assert.NotEqual(t, true, m["success"], "%s 侧表失败不得静默返回成功/0: %s", name, raw)
		msg, _ := m["message"].(string)
		assert.NotEmpty(t, msg, "%s 应带错误信息", name)
	}
	assertFailed("summary_today", GetCreditStatsSummary, "/api/credit_stats/summary?start_date="+today+"&end_date="+today)
	assertFailed("summary_history", GetCreditStatsSummary, "/api/credit_stats/summary?start_date="+yesterday+"&end_date="+yesterday)
	assertFailed("amount_details_today", GetCreditAmountDetails,
		"/api/credit_stats/amount_details?dimension=consumption&start_date="+today+"&end_date="+today)
	assertFailed("details_summary", GetCreditDetailsSummary, "/api/credit_stats/details_summary?page=1&page_size=10")
	assertFailed("details_monthly", GetCreditDetailsMonthly,
		"/api/credit_stats/details_monthly?start_month="+t007bCMonthOf(today)+"&end_month="+t007bCMonthOf(today))

	// 纯历史区间 amount_details 不访问侧表，应返回历史真实值（不静默 0）
	amt := t007bCAmountDetails(t, "consumption", yesterday, yesterday)
	require.Len(t, amt.Rows, 1)
	assert.InDelta(t, 0.6, amt.Rows[0].Amount, 1e-9, "纯历史明细不依赖侧表，返回 credited_quota 真实值")

	restore()
	sum := t007bCSummary(t, today, today)
	assert.InDelta(t, 0.4, sum.CreditConsumption, 1e-9, "恢复侧表后重试成功")
	ds := t007bCDetailsSummary(t, "page=1&page_size=100")
	require.Len(t, ds.Rows, 1)
	assert.InDelta(t, 1.0, ds.Rows[0].TotalConsumption, 1e-9, "历史 0.6+今日 0.4")
}

// T007-35 静态部分：三处注释按核销额口径（F-2）+ R-004-4 口径B（超回未结清钳 0，
// 正浮点残差保留原值、不抹零）；其余范围/gofmt/vet/回归由执行命令留证。
func TestT007B35StaticScopeAndComments(t *testing.T) {
	src := t007bCReadFile(t, "credit_stats.go")
	assert.Contains(t, src, "未结清授信金额 = 授信 - 核销额，最低为 0（超额回款/超回未结清按 0 显示，正浮点残差保留原值，不自动抹零）。", "F-2 注释1（R-004-4 口径B：超回未结清按 0 显示，正残差保留）")
	assert.Contains(t, src, "OutstandingCredit float64 `json:\"outstanding_credit\"` // 未结清授信金额（¥）= 授信 - 核销额", "F-2 注释2")
	assert.Contains(t, src, "未结清授信金额   = 逐用户 (授信 - 核销额)，每用户小于 0 钳制为 0 后再求和（与汇总表/月度同口径）", "F-2 注释3（R-008 G：逐用户钳零后求和，与汇总表/月度同口径）")
	assert.NotContains(t, src, "未回款授信金额 = 授信 - 回款，按业务约定不为负数", "旧注释1 应已更新")
	assert.NotContains(t, src, "未回款授信金额   = 总授信 - 总回款，不为负", "旧注释3 应已更新")
	assert.NotContains(t, src, "保留原始精度", "旧 F-2 注释「保留原始精度」应按 R-004-4 口径B 更新为最低为 0")
}

// SQL-B-T007-01..08：T-007 新增/修改 SQL 的三库方言静态核验。
func TestT007BSQLDialectStatic(t *testing.T) {
	ctrl := t007bCReadFile(t, "credit_stats.go")
	vip := t007bCReadFile(t, "../model/vip_stats.go")
	daily := t007bCReadFile(t, "../model/vip_daily_consumption.go")
	ctrlCode := t007bCStripComments(ctrl)
	vipCode := t007bCStripComments(vip)
	dailyCode := t007bCStripComments(daily)

	runBody := t007bCFuncBody(t, vipCode, "func RunVipDailyStat(")
	todayBody := t007bCFuncBody(t, ctrlCode, "func sumTodayConsumptionByUsers(")
	byUsersBody := t007bCFuncBody(t, ctrlCode, "func sumCreditConsumptionByUsers(")
	monthBody := t007bCFuncBody(t, ctrlCode, "func sumCreditConsumptionByUserMonth(")

	t.Run("SQL-B-T007-01_side_table_no_db_date_functions", func(t *testing.T) {
		banned := regexp.MustCompile(`(?i)\b(from_unixtime|unix_timestamp|strftime|to_char|extract|datetime|date)\s*\(`)
		for name, body := range map[string]string{
			"RunVipDailyStat":                 runBody,
			"sumTodayConsumptionByUsers":      todayBody,
			"sumCreditConsumptionByUsers":     byUsersBody,
			"sumCreditConsumptionByUserMonth": monthBody,
		} {
			assert.False(t, banned.MatchString(body), "%s 不得出现 DB 端日期函数: %v", name, banned.FindAllString(body, -1))
		}
	})

	t.Run("SQL-B-T007-02_window_range_and_params", func(t *testing.T) {
		assert.Contains(t, runBody, `Where("created_at >= ? AND created_at <= ?", startTs, endTs)`)
		assert.Contains(t, runBody, "startTs := t.Unix()")
		assert.Contains(t, runBody, "endTs := t.AddDate(0, 0, 1).Unix() - 1")
		assert.Contains(t, todayBody, "func sumTodayConsumptionByUsers(startTs, endTs int64, userIds []int)")
		assert.Contains(t, todayBody, `Where("created_at >= ? AND created_at <= ?", startTs, endTs)`)
		dateLiteral := regexp.MustCompile(`created_at\s*(>=|<=|>|<)\s*'`)
		assert.False(t, dateLiteral.MatchString(runBody+todayBody), "created_at 不得与字符串日期比较")
	})

	t.Run("SQL-B-T007-03_aggregation_expression", func(t *testing.T) {
		start := strings.Index(runBody, "Model(&CreditLogSnapshot{})")
		require.GreaterOrEqual(t, start, 0)
		end := strings.Index(runBody[start:], "Scan(&creditedRows)")
		require.Greater(t, end, 0)
		sideQuery := runBody[start : start+end]
		assert.Contains(t, sideQuery, `Where("user_id > 0")`)
		assert.Contains(t, sideQuery, `COALESCE(SUM(quota), 0) AS quota`)
		assert.Contains(t, sideQuery, `Group("user_id")`)
		assert.NotContains(t, sideQuery, "credited", "不得引用不存在的 credited 列")
		assert.NotContains(t, sideQuery, "Joins(", "不得 JOIN logs 造成行放大")
	})

	t.Run("SQL-B-T007-04_history_reads_credited_quota", func(t *testing.T) {
		// R-003 T-039：历史日/月度非 ClickHouse 默认读 credited_quota；ClickHouse 分支改读 SUM(quota)。
		assert.Contains(t, byUsersBody, `selectExpr := "user_id, COALESCE(SUM(credited_quota), 0) AS total"`, "非 CH 默认读 credited_quota")
		assert.Contains(t, byUsersBody, "if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {", "历史日 CH 分支须以 UsingLogDatabase(ClickHouse) 守卫")
		assert.Contains(t, byUsersBody, `selectExpr = "user_id, COALESCE(SUM(quota), 0) AS total"`, "历史日 CH 分支改读 SUM(quota)")
		assert.Contains(t, byUsersBody, `Where("stat_date <= ?", histEnd)`)
		assert.Contains(t, byUsersBody, `Where("stat_date >= ?", startDate)`)
		assert.Contains(t, byUsersBody, "tx.Select(selectExpr)")
		assert.Equal(t, 1, strings.Count(byUsersBody, "SUM(quota)"), "历史日仅 CH 分支一处 SUM(quota)")
		assert.Equal(t, 1, strings.Count(byUsersBody, "SUM(credited_quota)"), "历史日非 CH 默认一处 credited_quota")
		assert.Contains(t, monthBody, `selectExpr := "SUBSTR(stat_date, 1, 7) AS month, user_id, COALESCE(SUM(credited_quota), 0) AS total"`, "月度非 CH 默认读 credited_quota")
		assert.Contains(t, monthBody, "if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {", "月度 CH 分支须以 UsingLogDatabase(ClickHouse) 守卫")
		assert.Contains(t, monthBody, `selectExpr = "SUBSTR(stat_date, 1, 7) AS month, user_id, COALESCE(SUM(quota), 0) AS total"`, "月度 CH 分支改读 SUM(quota)")
		assert.Contains(t, monthBody, "SUBSTR(stat_date, 1, 7)")
		assert.Contains(t, monthBody, "Select(selectExpr)")
		assert.Equal(t, 1, strings.Count(monthBody, "SUM(quota)"), "月度仅 CH 分支一处 SUM(quota)")
		assert.Equal(t, 1, strings.Count(monthBody, "SUM(credited_quota)"), "月度非 CH 默认一处 credited_quota")
		assert.Equal(t, 2, strings.Count(byUsersBody+monthBody, "if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {"), "历史日/月度各一处 CH 分支")
		banned := regexp.MustCompile(`(?i)\b(strftime|from_unixtime|to_char|date_format|ifnull|nvl)\s*\(|::`)
		assert.False(t, banned.MatchString(byUsersBody+monthBody), "历史段不得用 SQLite/MySQL/PG 独有函数: %v", banned.FindAllString(byUsersBody+monthBody, -1))
	})

	t.Run("SQL-B-T007-05_upsert_and_column", func(t *testing.T) {
		assert.Regexp(t, `CreditedQuota\s+int64\s+`+"`json:\"credited_quota\" gorm:\"default:0\"`", dailyCode)
		assert.Contains(t, dailyCode, `DoUpdates: clause.AssignmentColumns([]string{"quota", "credited_quota"`)
		assert.Contains(t, dailyCode, "clause.OnConflict{")
		assert.NotContains(t, dailyCode, "ON DUPLICATE KEY")
		assert.NotContains(t, dailyCode, "ON CONFLICT DO")
		assert.NotContains(t, vipCode+dailyCode, "ALTER COLUMN")
	})

	t.Run("SQL-B-T007-06_table_ownership_and_handles", func(t *testing.T) {
		logsBody := t007bCFuncBody(t, vipCode, "func sumLogsByTimeRange(")
		assert.Contains(t, runBody, "LOG_DB.Model(&CreditLogSnapshot{})")
		assert.Contains(t, logsBody, "LOG_DB.Model(&Log{})")
		assert.Contains(t, dailyCode, "return DB.Clauses(clause.OnConflict{")
		assert.Contains(t, todayBody, "model.LOG_DB.Model(&model.CreditLogSnapshot{})")
		assert.Contains(t, byUsersBody, "model.DB.Model(&model.VipDailyConsumption{})")
		assert.Contains(t, monthBody, "model.DB.Model(&model.VipDailyConsumption{})")
		for name, body := range map[string]string{
			"RunVipDailyStat":                 runBody,
			"sumTodayConsumptionByUsers":      todayBody,
			"sumCreditConsumptionByUsers":     byUsersBody,
			"sumCreditConsumptionByUserMonth": monthBody,
		} {
			assert.NotContains(t, body, ".Transaction(", "%s 不依赖跨库事务", name)
			assert.NotContains(t, body, ".Begin()", "%s 不依赖跨库事务", name)
			assert.NotContains(t, strings.ToLower(body), "other", "%s 不读 logs.other", name)
		}
	})

	t.Run("SQL-B-T007-07_today_query", func(t *testing.T) {
		assert.Contains(t, todayBody, "if len(userIds) == 0")
		assert.Contains(t, todayBody, "return map[int]int64{}, nil")
		assert.Contains(t, todayBody, `Where("user_id IN ?", userIds)`)
		assert.Contains(t, todayBody, `Where("created_at >= ? AND created_at <= ?", startTs, endTs)`)
		assert.Contains(t, todayBody, `selectExpr := "user_id, COALESCE(SUM(quota), 0) AS total"`,
			"非 CH 默认 select 表达式保留")
		assert.Contains(t, todayBody, "Select(selectExpr)", "默认/CH 表达式统一经 Select(selectExpr) 执行")
		assert.Contains(t, todayBody, `Group("user_id")`)
		chBranch, nonCHPath := t007bCTodayCHAndNonCH(t, todayBody)
		assert.Contains(t, chBranch, "model.Log{", "ClickHouse 分支回退原 logs 口径")
		assert.Contains(t, chBranch, "NetQuotaSumExpr", "ClickHouse 分支回退原 logs 净消耗表达式")
		assert.Contains(t, nonCHPath, "model.LOG_DB.Model(&model.CreditLogSnapshot{})", "非 CH 路径仍读授信侧表")
		assert.NotContains(t, nonCHPath, "NetQuotaSumExpr", "非 CH 路径不套 logs 净消耗表达式")
		assert.NotContains(t, nonCHPath, "model.Log{", "非 CH 路径不读 logs 表")
		assert.NotContains(t, todayBody, `Table("logs")`)
		assert.NotContains(t, todayBody, "JOIN logs")
	})

	t.Run("SQL-B-T007-08_preserved_queries", func(t *testing.T) {
		logsBody := t007bCFuncBody(t, vipCode, "func sumLogsByTimeRange(")
		assert.Contains(t, logsBody, "NetQuotaSumExpr()")
		assert.Contains(t, logsBody, "ManageQuotaAmountsSelect(true)")
		assert.Contains(t, logsBody, "SumClaudeCacheTokensByUsers(startTs, endTs, nil)")

		rangeBody := t007bCFuncBody(t, dailyCode, "func GetVipDailyConsumptionInRange(")
		assert.Contains(t, rangeBody, "Quota:        r.Quota")
		assert.NotContains(t, rangeBody, "credited")
		aggBody := t007bCFuncBody(t, dailyCode, "func SumVipDailyAggregate(")
		assert.Contains(t, aggBody, "COALESCE(SUM(quota), 0) AS quota")
		assert.Contains(t, aggBody, "COALESCE(SUM(request_count), 0) AS request_count")
		assert.NotContains(t, aggBody, "credited")

		dailyAmt := t007bCFuncBody(t, ctrlCode, "func sumCreditAmountsFromDaily(")
		assert.Contains(t, dailyAmt, "recharge_amount")
		assert.Contains(t, dailyAmt, "gift_amount")
		assert.Contains(t, dailyAmt, "credit_amount")
		assert.Contains(t, dailyAmt, "repayment_amount")
		assert.NotContains(t, dailyAmt, "credited_quota")
		logsAmt := t007bCFuncBody(t, ctrlCode, "func sumCreditAmountsFromLogs(")
		assert.Contains(t, logsAmt, "ManageQuotaAmountsSelect(false)")
		assert.NotContains(t, logsAmt, "credited_quota")

		// 与 HEAD 对比：原有 logs 聚合/金额聚合/旧接口函数体逐字一致（若 git 可用）
		if headVip, err := t007bCGitShow("model/vip_stats.go"); err == nil {
			assert.Equal(t, t007bCFuncBody(t, headVip, "func sumLogsByTimeRange("),
				t007bCFuncBody(t, vip, "func sumLogsByTimeRange("), "sumLogsByTimeRange 与 HEAD 逐字一致")
		} else {
			t.Logf("git show HEAD:model/vip_stats.go 不可用，跳过 HEAD 对比: %v", err)
		}
		if headCtrl, err := t007bCGitShow("controller/credit_stats.go"); err == nil {
			assert.Equal(t, t007bCFuncBody(t, headCtrl, "func sumCreditAmountsFromDaily("),
				t007bCFuncBody(t, ctrl, "func sumCreditAmountsFromDaily("), "sumCreditAmountsFromDaily 与 HEAD 逐字一致")
			assert.Equal(t, t007bCFuncBody(t, headCtrl, "func sumCreditAmountsFromLogs("),
				t007bCFuncBody(t, ctrl, "func sumCreditAmountsFromLogs("), "sumCreditAmountsFromLogs 与 HEAD 逐字一致")
		} else {
			t.Logf("git show HEAD:controller/credit_stats.go 不可用，跳过 HEAD 对比: %v", err)
		}
		if headDaily, err := t007bCGitShow("model/vip_daily_consumption.go"); err == nil {
			assert.Equal(t, t007bCFuncBody(t, headDaily, "func GetVipDailyConsumptionInRange("),
				t007bCFuncBody(t, daily, "func GetVipDailyConsumptionInRange("), "GetVipDailyConsumptionInRange 与 HEAD 逐字一致")
			assert.Equal(t, t007bCFuncBody(t, headDaily, "func SumVipDailyAggregate("),
				t007bCFuncBody(t, daily, "func SumVipDailyAggregate("), "SumVipDailyAggregate 与 HEAD 逐字一致")
		} else {
			t.Logf("git show HEAD:model/vip_daily_consumption.go 不可用，跳过 HEAD 对比: %v", err)
		}
	})
}

func t007bCGitShow(path string) (string, error) {
	cmd := exec.Command("git", "-C", "..", "show", "HEAD:"+path)
	out, err := cmd.Output()
	if err != nil {
		return "", err
	}
	return string(out), nil
}

// ===== 来自 credit_stats_ch_r003_test.go =====
// T-036 后端红测（测试A，2026-12-22）——R-003 问题②：ClickHouse 历史日/月度查询口径。
//
// 契约依据（技术负责人 R-003 拆解，PM 已验收）：
//   - controller/credit_stats.go 历史日（sumCreditConsumptionByUsers）与历史月度
//     （sumCreditConsumptionByUserMonth）两处：ClickHouse 分支 SUM(quota)（旧库
//     credited_quota 未回填保持 0，必须沿用旧 quota 口径）；非 ClickHouse 保持
//     SUM(credited_quota)；零 DDL。
//
// 红基线口径：开发A T-039 已提前落盘两处 CH 分支（credit_stats.go 14:00:49），
// 本文件用例按当前磁盘实现预期为绿（锁契约），如实声明；真实 CH 引擎未实机，
// CH 分支用 SQLite 替身执行 SUM(quota)（两方言此处 SQL 同构）验证取数口径。
// 只写测试：不改生产、不改他人测试、不 commit/push。

// r003SeedVip 种一条历史日消费行：quota 有值、credited_quota 为 0（模拟 CH 旧库未回填）。
func r003SeedVip(t *testing.T, db *gorm.DB, userId int, statDate string, quota, credited int64) {
	t.Helper()
	require.NoError(t, db.Create(&model.VipDailyConsumption{
		UserId: userId, Username: "u", StatDate: statDate, Quota: quota, CreditedQuota: credited,
	}).Error)
}

// TC-036-07 历史日：非 CH 用 SUM(credited_quota)（credited=0 → 0），CH 用 SUM(quota)。
func TestR003CreditConsumptionHistoryDailyCHUsesQuota(t *testing.T) {
	db, _ := t003bSetup(t)
	require.NoError(t, db.AutoMigrate(&model.VipDailyConsumption{}))
	r003SeedVip(t, db, 42, "2026-12-10", 1000, 0)
	r003SeedVip(t, db, 43, "2026-12-10", 2000, 500)

	// 非 CH：credited_quota 口径。
	got, err := sumCreditConsumptionByUsers("2026-12-10", "2026-12-10", []int{42, 43})
	require.NoError(t, err)
	assert.InDelta(t, 0.0, got[42], 1e-9, "非 CH 历史日必须 SUM(credited_quota)")
	assert.InDelta(t, quotaToUSD(500), got[43], 1e-9)

	// CH：quota 口径（credited_quota 未回填=0 也不影响）。
	prev := common.LogDatabaseType()
	common.SetLogDatabaseType(common.DatabaseTypeClickHouse)
	t.Cleanup(func() { common.SetLogDatabaseType(prev) })
	gotCH, err := sumCreditConsumptionByUsers("2026-12-10", "2026-12-10", []int{42, 43})
	require.NoError(t, err)
	assert.InDelta(t, quotaToUSD(1000), gotCH[42], 1e-9, "CH 历史日必须 SUM(quota)")
	assert.InDelta(t, quotaToUSD(2000), gotCH[43], 1e-9)
}

// TC-036-08 历史月度：非 CH 用 SUM(credited_quota)，CH 用 SUM(quota)。
// 查询过去月份（2026-11），避开当日实时补段（CH 下当日补段走 CH 方言 SQL，SQLite 替身不适用）。
func TestR003CreditConsumptionHistoryMonthlyCHUsesQuota(t *testing.T) {
	db, _ := t003bSetup(t)
	require.NoError(t, db.AutoMigrate(&model.VipDailyConsumption{}))
	r003SeedVip(t, db, 42, "2026-11-10", 1000, 0)
	r003SeedVip(t, db, 42, "2026-11-20", 3000, 0)
	r003SeedVip(t, db, 43, "2026-11-10", 2000, 500)

	got, err := sumCreditConsumptionByUserMonth("2026-11", "2026-11", []int{42, 43})
	require.NoError(t, err)
	key42 := creditMonthKey{"2026-11", 42}
	key43 := creditMonthKey{"2026-11", 43}
	assert.InDelta(t, quotaToUSD(500), got[key43], 1e-9, "非 CH 历史月度必须 SUM(credited_quota)")
	assert.InDelta(t, 0.0, got[key42], 1e-9)

	prev := common.LogDatabaseType()
	common.SetLogDatabaseType(common.DatabaseTypeClickHouse)
	t.Cleanup(func() { common.SetLogDatabaseType(prev) })
	gotCH, err := sumCreditConsumptionByUserMonth("2026-11", "2026-11", []int{42, 43})
	require.NoError(t, err)
	assert.InDelta(t, quotaToUSD(4000), gotCH[key42], 1e-9, "CH 历史月度必须 SUM(quota) 跨日累加")
	assert.InDelta(t, quotaToUSD(2000), gotCH[key43], 1e-9)
}
