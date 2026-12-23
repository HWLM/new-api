// R-012 合并测试文件（测试A，2026-12-23）：由 credit_repayment_t008a_test.go + credit_repayment_t008b_test.go 合并而来。
// 只合并未改断言语义；生产代码零改动。
package controller

import (
	"bytes"
	"encoding/json"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/xuri/excelize/v2"
	"gorm.io/gorm"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"
)

// ===== 来自 credit_repayment_t008a_test.go =====
// R-001 T-008 日报「授信回款（实收）」列 功能验收用例先行骨架（测试A，2026-12-17）。
//
// 被测：controller/dashboard_user_stats_details.go（detailsRow.TotalRepaymentCny /
// detailsDailyRow.DailyRepaymentCny / detailsDailyResp.TotalRepaymentCny / 每日聚合与排序）、
// controller/dashboard_user_stats_export.go（单日导出表头 9→10 列）。
// 依据：D:\test\验收准备-授信-测试A-T008T009T010.md CP08-01~06；契约 §2.5/§4（回款列=
// credit_records type=2 Amount 按登记日 created_at 应用时区日界，实收不扣核销）。
//
// T-008 尚未正式交付（开发B 在途，导出 10 列未落盘）：全部用例 t.Skip("待 D-008 交付")，
// 除 Skip 外必须编译通过；交付后去 Skip 实跑。
// 与测试B 的 12 条 SQL 方言核验去重：本文件=运行时行为断言（分桶/纯回款日/汇总/排序/导出
// 列值与表头）；测试B=静态源码核验（数据源 SQL、时间谓词、索引计划、GROUP BY 方言、禁用
// 清单、跨接口对账），断言互不重复。
// 只写测试：不改生产、不改既有测试文件、不 commit/push。

func t008aSeedUser(t *testing.T, db *gorm.DB, id int, username string) {
	t.Helper()
	// aff_code 有 UNIQUE 约束：多用户种子里必须逐用户唯一
	require.NoError(t, db.Create(&model.User{
		Id: id, Username: username, DisplayName: username, AffCode: username,
	}).Error)
}

// t008aSeedRepay 种回款流水（type=2，实收），created_at=at（unix 秒）。
func t008aSeedRepay(t *testing.T, db *gorm.DB, userId int, amount float64, at time.Time) {
	t.Helper()
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: userId, Type: model.CreditRecordTypeRepayment, Amount: amount, CreatedAt: at.Unix(),
	}).Error)
}

// t008aSeedCredit 种授信流水（type=1，已确认轮），created_at=at（unix 秒）。
func t008aSeedCredit(t *testing.T, db *gorm.DB, userId int, amount float64, at time.Time) {
	t.Helper()
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: userId, Type: model.CreditRecordTypeCredit, Amount: amount, CycleNo: 1, CreatedAt: at.Unix(),
	}).Error)
}

// t008aMidnight 截断到当地时区当日 00:00，避免 Add(h) 从任意时刻起算在跨 0 点运行时
// 落到错误分桶日（测试B W121 全量预跑 14:21 发现的夹具时间依赖缺陷，非生产回归）。
func t008aMidnight(at time.Time) time.Time {
	loc := at.Location()
	return time.Date(at.Year(), at.Month(), at.Day(), 0, 0, 0, 0, loc)
}

// t008aDailyResp 走真实 gin 路由调按天明细，返回完整响应（含未分页汇总与排序参数）。
func t008aDailyResp(t *testing.T, query string) *detailsDailyResp {
	t.Helper()
	router := gin.New()
	router.GET("/api/user_stats/details_daily", GetUserStatsDetailsDaily)
	req := httptest.NewRequest(http.MethodGet, "/api/user_stats/details_daily"+query, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Success bool             `json:"success"`
		Data    detailsDailyResp `json:"data"`
	}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &body))
	require.True(t, body.Success, w.Body.String())
	return &body.Data
}

// t008aRowOf 取某用户某日的行（无则返回 nil）。
func t008aRowOf(rows []detailsDailyRow, userId int, date string) *detailsDailyRow {
	for i := range rows {
		if rows[i].UserId == userId && rows[i].Date == date {
			return &rows[i]
		}
	}
	return nil
}

// t008aExport 走真实 gin 路由调单日导出，解析返回的 xlsx。
func t008aExport(t *testing.T, date string) *excelize.File {
	t.Helper()
	router := gin.New()
	router.GET("/api/user_stats/details_singleday/export", ExportUserStatsDetailsSingleDay)
	req := httptest.NewRequest(http.MethodGet,
		"/api/user_stats/details_singleday/export?date="+date, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	file, err := excelize.OpenReader(bytes.NewReader(w.Body.Bytes()))
	require.NoError(t, err, "导出应为合法 xlsx")
	t.Cleanup(func() { _ = file.Close() })
	return file
}

// CP08-02：回款按登记日 created_at 应用时区日界分桶；口径=实收 Amount（120 实收≠100 授信）。
func TestT008ARepaymentBucketByRegistrationDay(t *testing.T) {
	db := setupDetailsCreditTestDB(t)
	loc := time.Now().Location()
	dayA := t008aMidnight(time.Now().AddDate(0, 0, -2))
	dayAEnd := time.Date(dayA.Year(), dayA.Month(), dayA.Day(), 23, 59, 59, 0, loc)
	dayB := dayA.AddDate(0, 0, 1)
	dayBStart := time.Date(dayB.Year(), dayB.Month(), dayB.Day(), 0, 0, 0, 0, loc)

	t008aSeedUser(t, db, 1, "t008a-u1")
	t008aSeedUser(t, db, 2, "t008a-u2")
	// 超额实收例：授信 100、回款 120 → 回款列必须 120（实收不扣核销）
	t008aSeedCredit(t, db, 1, 100, dayA.Add(8*time.Hour))
	t008aSeedRepay(t, db, 1, 120, dayA.Add(9*time.Hour))
	t008aSeedRepay(t, db, 1, 40, dayB.Add(9*time.Hour))
	// 日界边界：dayA 23:59:59 归 dayA；dayB 00:00:00 归 dayB
	t008aSeedRepay(t, db, 2, 30, dayAEnd)
	t008aSeedRepay(t, db, 2, 20, dayBStart)

	data := t008aDailyResp(t, fmt.Sprintf("?start_date=%s&end_date=%s&page_size=200",
		dayA.Format("2006-01-02"), dayB.Format("2006-01-02")))
	rowA1 := t008aRowOf(data.Rows, 1, dayA.Format("2006-01-02"))
	rowB1 := t008aRowOf(data.Rows, 1, dayB.Format("2006-01-02"))
	rowA2 := t008aRowOf(data.Rows, 2, dayA.Format("2006-01-02"))
	rowB2 := t008aRowOf(data.Rows, 2, dayB.Format("2006-01-02"))
	require.NotNil(t, rowA1, "u1 dayA 行缺失")
	require.NotNil(t, rowB1, "u1 dayB 行缺失")
	require.NotNil(t, rowA2, "u2 dayA 行缺失")
	require.NotNil(t, rowB2, "u2 dayB 行缺失")
	assert.InDelta(t, 120, *rowA1.DailyRepaymentCny, 1e-9, "回款列=实收 120，不是授信 100")
	assert.InDelta(t, 100, *rowA1.DailyCreditCny, 1e-9)
	assert.InDelta(t, 40, *rowB1.DailyRepaymentCny, 1e-9)
	assert.InDelta(t, 30, *rowA2.DailyRepaymentCny, 1e-9, "dayA 23:59:59 必须归 dayA")
	assert.InDelta(t, 20, *rowB2.DailyRepaymentCny, 1e-9, "dayB 00:00:00 必须归 dayB")
}

// CP08-02（纯回款日）：某用户某天只有回款（无授信/无消耗/无充值）也必须出现在结果里。
func TestT008ARepaymentOnlyDayStillAppears(t *testing.T) {
	db := setupDetailsCreditTestDB(t)
	dayA := t008aMidnight(time.Now().AddDate(0, 0, -2))
	t008aSeedUser(t, db, 1, "t008a-only-repay")
	t008aSeedRepay(t, db, 1, 55, dayA.Add(10*time.Hour))

	data := t008aDailyResp(t, fmt.Sprintf("?start_date=%s&end_date=%s&page_size=200",
		dayA.Format("2006-01-02"), dayA.Format("2006-01-02")))
	row := t008aRowOf(data.Rows, 1, dayA.Format("2006-01-02"))
	require.NotNil(t, row, "仅回款日（TotalCredit==0）不得被跳过")
	assert.InDelta(t, 55, *row.DailyRepaymentCny, 1e-9)
	assert.Nil(t, row.DailyCreditCny, "无授信日 daily_credit_cny 应 omitempty 不输出")
}

// CP08-01/03：全时间与按天汇总口径=Σ type=2 Amount（实收），分页不影响未分页汇总。
func TestT008ARepaymentTotalsAndSummary(t *testing.T) {
	db := setupDetailsCreditTestDB(t)
	dayA := t008aMidnight(time.Now().AddDate(0, 0, -2))
	t008aSeedUser(t, db, 1, "t008a-sum1")
	t008aSeedUser(t, db, 2, "t008a-sum2")
	t008aSeedCredit(t, db, 1, 100, dayA.Add(8*time.Hour))
	t008aSeedRepay(t, db, 1, 120, dayA.Add(9*time.Hour))
	t008aSeedRepay(t, db, 2, 40, dayA.Add(9*time.Hour))

	// 全时间明细：每用户 total_repayment_cny = 该用户 Σ type=2 Amount
	rows := callDetailsSummary(t)
	byId := map[int]detailsRow{}
	for _, r := range rows {
		byId[r.UserId] = r
	}
	require.Contains(t, byId, 1)
	require.Contains(t, byId, 2)
	assert.InDelta(t, 120, byId[1].TotalRepaymentCny, 1e-9, "实收 120 不扣核销 100")
	assert.InDelta(t, 40, byId[2].TotalRepaymentCny, 1e-9)

	// 按天响应：TotalRepaymentCny = 查询范围未分页 Σ（120+40=160）
	data := t008aDailyResp(t, fmt.Sprintf("?start_date=%s&end_date=%s&page_size=200",
		dayA.Format("2006-01-02"), dayA.Format("2006-01-02")))
	assert.InDelta(t, 160, data.TotalRepaymentCny, 1e-9)

	// 分页不得改变汇总（未分页口径）
	paged := t008aDailyResp(t, fmt.Sprintf("?start_date=%s&end_date=%s&page_size=1",
		dayA.Format("2006-01-02"), dayA.Format("2006-01-02")))
	assert.InDelta(t, 160, paged.TotalRepaymentCny, 1e-9, "分页后汇总仍为全范围")
}

// CP08-03：sort_by=repayment 白名单内存排序（nil 视为 0），asc/desc 均正确。
func TestT008ASortByRepaymentAscDesc(t *testing.T) {
	db := setupDetailsCreditTestDB(t)
	dayA := t008aMidnight(time.Now().AddDate(0, 0, -2))
	t008aSeedUser(t, db, 1, "t008a-sort1")
	t008aSeedUser(t, db, 2, "t008a-sort2")
	t008aSeedUser(t, db, 3, "t008a-sort3")
	t008aSeedRepay(t, db, 1, 120, dayA.Add(9*time.Hour))
	t008aSeedRepay(t, db, 2, 40, dayA.Add(9*time.Hour))
	// u3 该日只有授信无回款 → 出现在结果但回款视为 0
	t008aSeedCredit(t, db, 3, 10, dayA.Add(9*time.Hour))

	asc := t008aDailyResp(t, fmt.Sprintf("?start_date=%s&end_date=%s&page_size=200&sort_by=repayment&sort_dir=asc",
		dayA.Format("2006-01-02"), dayA.Format("2006-01-02")))
	gotAsc := []int{}
	for _, r := range asc.Rows {
		v := 0.0
		if r.DailyRepaymentCny != nil {
			v = *r.DailyRepaymentCny
		}
		gotAsc = append(gotAsc, int(v))
	}
	assert.Equal(t, []int{0, 40, 120}, gotAsc, "repayment asc 应为 0,40,120")

	desc := t008aDailyResp(t, fmt.Sprintf("?start_date=%s&end_date=%s&page_size=200&sort_by=repayment&sort_dir=desc",
		dayA.Format("2006-01-02"), dayA.Format("2006-01-02")))
	gotDesc := []int{}
	for _, r := range desc.Rows {
		v := 0.0
		if r.DailyRepaymentCny != nil {
			v = *r.DailyRepaymentCny
		}
		gotDesc = append(gotDesc, int(v))
	}
	assert.Equal(t, []int{120, 40, 0}, gotDesc, "repayment desc 应为 120,40,0")
}

// CP08-04：单日导出表头 9→10 列，「当日回款(¥)」插在「当日授信(¥)」后；行值与汇总对齐。
func TestT008AExportHeaderAndColumns(t *testing.T) {
	db := setupDetailsCreditTestDB(t)
	today := t008aMidnight(time.Now())
	t008aSeedUser(t, db, 1, "t008a-exp1")
	t008aSeedUser(t, db, 2, "t008a-exp2")
	// 基础时间截断到当日 00:00 整点（原 today.Add(-1h) 在 00:00-01:00 运行会落前一天）
	t008aSeedRepay(t, db, 1, 120, today)
	t008aSeedRepay(t, db, 2, 40, today)

	file := t008aExport(t, today.Format("2006-01-02"))
	sheet := "Sheet1"

	// 表头：10 列、既有列序不变、回款列在授信后余额前
	headers := []string{}
	for i := 1; i <= 10; i++ {
		cell, err := excelize.CoordinatesToCellName(i, 1)
		require.NoError(t, err)
		v, err := file.GetCellValue(sheet, cell)
		require.NoError(t, err)
		if v == "" {
			break
		}
		headers = append(headers, v)
	}
	assert.Equal(t, []string{
		"日期", "商务渠道", "客户账号", "客户名称", "客户类型",
		"当日消耗($)", "当日充值(¥)", "当日授信(¥)", "当日回款(¥)", "账户余额($)",
	}, headers, "表头必须 10 列且回款列插在授信后")

	// 表头样式覆盖到 J1（A1:J1 而非 A1:I1）
	styleJ, err := file.GetCellStyle(sheet, "J1")
	require.NoError(t, err)
	assert.NotZero(t, styleJ, "J1 必须有表头样式")

	// 行值：u1 回款 120 落在「当日回款(¥)」列（I 列）
	foundU1 := false
	rows, err := file.GetRows(sheet)
	require.NoError(t, err)
	repaymentSum := 0.0
	for _, r := range rows {
		if len(r) >= 9 && r[2] == "t008a-exp1" && len(r) > 8 {
			foundU1 = true
			assert.Equal(t, "120", r[8], "u1 回款列值=120")
		}
		if len(r) == 10 && r[0] == "汇总" {
			fmt.Sscanf(r[8], "%f", &repaymentSum)
		}
	}
	require.True(t, foundU1, "导出必须包含 u1 行")
	assert.InDelta(t, 160, repaymentSum, 1e-9, "汇总行回款=Σ=160")

	// 数据汇总块「总回款：¥…」文案行（W94 预检注记 2 补断言）
	totalRowFound := false
	for _, r := range rows {
		if len(r) >= 1 && strings.HasPrefix(r[0], "总回款：") {
			totalRowFound = true
			assert.Contains(t, r[0], "160.00", "总回款文案行应含汇总值")
		}
	}
	assert.True(t, totalRowFound, "导出应含「总回款：¥…」文案行")
}

// CP08-05：日报回款列与「充值-授信统计」卡 repayment_amount 同日同源（均=Σ type=2 Amount 按登记日）。
// （测试B 12 条方言核验做静态/方言面；本用例做实跑对账面，断言互不重复。）
func TestT008ARepaymentConsistentWithCreditStatsCard(t *testing.T) {
	db := setupDetailsCreditTestDB(t)
	// T-007 口径：summary 今日消耗读 LOG_DB 侧表，夹具需补侧表迁移
	require.NoError(t, db.AutoMigrate(&model.CreditLogSnapshot{}))
	today := t008aMidnight(time.Now())
	todayStr := today.Format("2006-01-02")
	t008aSeedUser(t, db, 1, "t008a-ck1")
	t008aSeedUser(t, db, 2, "t008a-ck2")
	// 基础时间截断到当日 00:00 整点（原 today.Add(-1h) 在 00:00-01:00 运行会落前一天）
	t008aSeedRepay(t, db, 1, 120, today)
	t008aSeedRepay(t, db, 2, 40, today)

	// 授信统计卡：GET /api/credit_stats/summary（真实路由）
	router := gin.New()
	router.GET("/api/credit_stats/summary", GetCreditStatsSummary)
	req := httptest.NewRequest(http.MethodGet,
		"/api/credit_stats/summary?start_date="+todayStr+"&end_date="+todayStr, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var summary struct {
		Success bool `json:"success"`
		Data    struct {
			RepaymentAmount float64 `json:"repayment_amount"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &summary))
	require.True(t, summary.Success)
	assert.InDelta(t, 160, summary.Data.RepaymentAmount, 1e-9, "授信统计卡同日回款=160")

	// 日报（按天）：同日 TotalRepaymentCny 必须与卡片同源一致
	data := t008aDailyResp(t, "?start_date="+todayStr+"&end_date="+todayStr+"&page_size=200")
	assert.InDelta(t, 160, data.TotalRepaymentCny, 1e-9, "日报回款汇总与授信统计卡同源")

	// 并入自 dashboard_repayment_r001_test.go（G-1，弱独有断言）：
	// ① 单日接口 JSON 行值=实收（不扣核销）
	single := callDetailsSingleDay(t, todayStr)
	var singleSum float64
	for _, r := range single {
		if r.DailyRepaymentCny != nil {
			singleSum += *r.DailyRepaymentCny
		}
	}
	assert.InDelta(t, 160, singleSum, 1e-9, "单日接口回款行值合计=160")

	// ② model.SumCreditByUserDay 双算对账
	dayStart := time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, today.Location()).Unix()
	dayAggs, err := model.SumCreditByUserDay(dayStart, time.Now().Unix(), nil)
	require.NoError(t, err)
	var modelSum float64
	for _, a := range dayAggs {
		modelSum += a.TotalRepayment
	}
	assert.InDelta(t, 160, modelSum, 1e-9, "credit_records 按天聚合与卡片同源")
	assert.InDelta(t, modelSum, data.TotalRepaymentCny, 1e-9, "日报回款列与授信统计同源对账一致")
}

// ===== 来自 credit_repayment_t008b_test.go =====
// 测试B T-008 日报/单日「授信回款」列 边界 / 导出结构 / SQL 计划独立验收用例（owner：测试B，2026-12-17）。
//
// 被测：controller/dashboard_user_stats_details.go、controller/dashboard_user_stats_export.go
// （D-008 交付两文件）及既有 model/credit_record.go 聚合函数（SumCreditByUsers /
// SumCreditByUserDay / SumCreditByUsersInRange）。
// 依据：D:\test\验收准备-授信-测试B-T016.md §4 SQL-B-T008-01..12；
// 与测试A（credit_repayment_t008a_test.go / dashboard_repayment_r001_test.go）功能用例互补不重叠：
// 本文件主测空候选集不退化、非 type=2 记录排除、历史补录/跨月跨年跨闰日分桶、空/零回款导出边界、
// 导出分组块结构、详情排序注入防护、SQLite EXPLAIN QUERY PLAN 与模型空集语义。
// 只写测试：不改生产、不改测试A/开发B/基线测试文件、不 commit/push。

func t008bF(v float64) *float64 { return &v }

func t008bSeedUser(t *testing.T, user model.User) {
	t.Helper()
	if user.Status == 0 {
		user.Status = common.UserStatusEnabled
	}
	if user.AffCode == "" {
		user.AffCode = fmt.Sprintf("t008b-a%d", user.Id)
	}
	require.NoError(t, model.DB.Create(&user).Error)
}

func t008bSeedRecord(t *testing.T, userId, recordType int, amount float64, applied *float64, at time.Time) {
	t.Helper()
	require.NoError(t, model.DB.Create(&model.CreditRecord{
		UserId: userId, Type: recordType, Amount: amount, AppliedAmount: applied, CreatedAt: at.Unix(),
	}).Error)
}

func t008bDetails(t *testing.T, query string) detailsResp {
	t.Helper()
	router := gin.New()
	router.GET("/api/user_stats/details", GetUserStatsDetails)
	req := httptest.NewRequest(http.MethodGet, "/api/user_stats/details"+query, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Success bool        `json:"success"`
		Data    detailsResp `json:"data"`
	}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &body))
	require.True(t, body.Success, w.Body.String())
	return body.Data
}

func t008bDaily(t *testing.T, query string) detailsDailyResp {
	t.Helper()
	router := gin.New()
	router.GET("/api/user_stats/details_daily", GetUserStatsDetailsDaily)
	req := httptest.NewRequest(http.MethodGet, "/api/user_stats/details_daily"+query, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Success bool             `json:"success"`
		Data    detailsDailyResp `json:"data"`
	}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &body))
	require.True(t, body.Success, w.Body.String())
	return body.Data
}

func t008bSingle(t *testing.T, query string) detailsSingleDayResp {
	t.Helper()
	router := gin.New()
	router.GET("/api/user_stats/details_singleday", GetUserStatsDetailsSingleDay)
	req := httptest.NewRequest(http.MethodGet, "/api/user_stats/details_singleday"+query, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	var body struct {
		Success bool                 `json:"success"`
		Data    detailsSingleDayResp `json:"data"`
	}
	require.NoError(t, common.Unmarshal(w.Body.Bytes(), &body))
	require.True(t, body.Success, w.Body.String())
	return body.Data
}

func t008bExport(t *testing.T, query string) *excelize.File {
	t.Helper()
	router := gin.New()
	router.GET("/api/user_stats/details_singleday/export", ExportUserStatsDetailsSingleDay)
	req := httptest.NewRequest(http.MethodGet, "/api/user_stats/details_singleday/export"+query, nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	file, err := excelize.OpenReader(bytes.NewReader(w.Body.Bytes()))
	require.NoError(t, err, "导出应为合法 xlsx")
	t.Cleanup(func() { _ = file.Close() })
	return file
}

func t008bRowOf(rows []detailsDailyRow, userId int, date string) *detailsDailyRow {
	for i := range rows {
		if rows[i].UserId == userId && rows[i].Date == date {
			return &rows[i]
		}
	}
	return nil
}

func t008bParseFloat(t *testing.T, s string) float64 {
	t.Helper()
	v, err := strconv.ParseFloat(strings.TrimSpace(s), 64)
	require.NoError(t, err, "单元格 %q 应为数值", s)
	return v
}

// SQL-B-T008-04：空候选集（过滤命中 0 用户）不得把回款列退化为全平台；候选外用户不参与聚合。
func TestT008BEmptyCandidateAndFilterIsolation(t *testing.T) {
	setupDetailsCreditTestDB(t)
	now := time.Now()
	today := now.Format("2006-01-02")

	// 邀请人 chA（渠道=chA）+ 客户 u1（归属 chA，回款 120）；客户 u2（无渠道，回款 40）。
	t008bSeedUser(t, model.User{Id: 10, Username: "t008b-inv", DisplayName: "salesA", BusinessChannel: "chA"})
	t008bSeedUser(t, model.User{Id: 1, Username: "t008b-cand1", InviterId: 10})
	t008bSeedUser(t, model.User{Id: 2, Username: "t008b-other2"})
	t008bSeedRecord(t, 1, model.CreditRecordTypeRepayment, 120, t008bF(120), now)
	t008bSeedRecord(t, 2, model.CreditRecordTypeRepayment, 40, t008bF(40), now)

	t.Run("按天空候选不得退化为全平台", func(t *testing.T) {
		for _, q := range []string{
			"?start_date=" + today + "&end_date=" + today + "&page_size=200&channel=no-such-channel",
			"?start_date=" + today + "&end_date=" + today + "&page_size=200&username=no-such-user-zzz",
		} {
			data := t008bDaily(t, q)
			assert.Empty(t, data.Rows, "过滤命中 0 用户应返回空行: %s", q)
			assert.Zero(t, data.Total, q)
			assert.InDelta(t, 0, data.TotalRepaymentCny, 1e-9, "空候选不得退化为全平台回款 160: %s", q)
		}
	})

	t.Run("按天候选子集仅含命中用户", func(t *testing.T) {
		data := t008bDaily(t, "?start_date="+today+"&end_date="+today+"&page_size=200&channel=chA")
		require.Len(t, data.Rows, 1, "channel=chA 只应包含 u1")
		assert.Equal(t, 1, data.Rows[0].UserId)
		require.NotNil(t, data.Rows[0].DailyRepaymentCny)
		assert.InDelta(t, 120, *data.Rows[0].DailyRepaymentCny, 1e-9)
		assert.InDelta(t, 120, data.TotalRepaymentCny, 1e-9, "候选外 u2 的 40 不得计入")
	})

	t.Run("明细全时间空候选与候选子集", func(t *testing.T) {
		empty := t008bDetails(t, "?channel=no-such-channel&page_size=200")
		assert.Empty(t, empty.Rows)
		assert.Zero(t, empty.Total)

		sub := t008bDetails(t, "?channel=chA&page_size=200")
		require.Len(t, sub.Rows, 1)
		assert.Equal(t, 1, sub.Rows[0].UserId)
		assert.InDelta(t, 120, sub.Rows[0].TotalRepaymentCny, 1e-9, "候选外 u2 的 40 不得计入")

		all := t008bDetails(t, "?page_size=200")
		require.Len(t, all.Rows, 3, "明细含 2 个客户 + 1 个邀请人用户")
		byID := map[int]detailsRow{}
		for _, r := range all.Rows {
			byID[r.UserId] = r
		}
		assert.InDelta(t, 120, byID[1].TotalRepaymentCny, 1e-9)
		assert.InDelta(t, 40, byID[2].TotalRepaymentCny, 1e-9)
		assert.InDelta(t, 0, byID[10].TotalRepaymentCny, 1e-9, "邀请人自身无回款")
	})

	t.Run("模型层空切片短路语义", func(t *testing.T) {
		start := now.Add(-24 * time.Hour).Unix()
		end := now.Add(24 * time.Hour).Unix()

		agg, err := model.SumCreditByUsers([]int{})
		require.NoError(t, err)
		assert.Empty(t, agg, "SumCreditByUsers 空切片应返回空 map")

		dayRows, err := model.SumCreditByUserDay(start, end, []int{})
		require.NoError(t, err)
		assert.Empty(t, dayRows, "SumCreditByUserDay 空切片应返回空")

		rangeAgg, err := model.SumCreditByUsersInRange(start, end, []int{})
		require.NoError(t, err)
		assert.Empty(t, rangeAgg, "SumCreditByUsersInRange 空切片应返回空 map")
	})
}

// SQL-B-T008-01/07：回款列=type=2 Amount 实收（不扣 applied/处置）；type=1/3/4 不计入。
func TestT008BRepaymentAmountExcludesOtherRecordTypes(t *testing.T) {
	setupDetailsCreditTestDB(t)
	day := time.Date(2024, 5, 15, 12, 0, 0, 0, time.Local)
	dayStr := day.Format("2006-01-02")
	t008bSeedUser(t, model.User{Id: 1, Username: "t008b-mix1"})

	// 授信 100、冲回 -30（type=1 负额不冲减回款）。
	t008bSeedRecord(t, 1, model.CreditRecordTypeCredit, 100, nil, day)
	t008bSeedRecord(t, 1, model.CreditRecordTypeCredit, -30, nil, day.Add(1*time.Hour))
	// 回款：超额实收 120（核销 100、待处理 20）+ 33.45 + 0.01。
	t008bSeedRecord(t, 1, model.CreditRecordTypeRepayment, 120, t008bF(100), day.Add(2*time.Hour))
	t008bSeedRecord(t, 1, model.CreditRecordTypeRepayment, 33.45, t008bF(33.45), day.Add(3*time.Hour))
	t008bSeedRecord(t, 1, model.CreditRecordTypeRepayment, 0.01, t008bF(0.01), day.Add(4*time.Hour))
	// 处置 20（type=4 不冲减回款列）；结清事件 0（type=3 不计入）。
	t008bSeedRecord(t, 1, model.CreditRecordTypeDisposal, 20, nil, day.Add(5*time.Hour))
	t008bSeedRecord(t, 1, model.CreditRecordTypeSettle, 0, nil, day.Add(6*time.Hour))

	const wantRepay = 120 + 33.45 + 0.01 // 153.46，实收不扣核销/处置
	const wantCredit = 70.0              // 100 - 30，仅用于 sanity

	t.Run("daily 行与未分页汇总", func(t *testing.T) {
		data := t008bDaily(t, "?start_date="+dayStr+"&end_date="+dayStr+"&page_size=200")
		require.Len(t, data.Rows, 1)
		row := t008bRowOf(data.Rows, 1, dayStr)
		require.NotNil(t, row)
		require.NotNil(t, row.DailyRepaymentCny)
		assert.InDelta(t, wantRepay, *row.DailyRepaymentCny, 1e-9, "回款应=Σ type=2 Amount（120+33.45+0.01）")
		assert.InDelta(t, wantRepay, data.TotalRepaymentCny, 1e-9)
		require.NotNil(t, row.DailyCreditCny)
		assert.InDelta(t, wantCredit, *row.DailyCreditCny, 1e-9)
	})

	t.Run("details 全时间", func(t *testing.T) {
		data := t008bDetails(t, "?page_size=200")
		require.Len(t, data.Rows, 1)
		assert.InDelta(t, wantRepay, data.Rows[0].TotalRepaymentCny, 1e-9)
		assert.InDelta(t, wantCredit, data.Rows[0].TotalCreditCny, 1e-9)
	})

	t.Run("single day 与导出", func(t *testing.T) {
		single := t008bSingle(t, "?date="+dayStr+"&page_size=200")
		require.Len(t, single.Rows, 1)
		require.NotNil(t, single.Rows[0].DailyRepaymentCny)
		assert.InDelta(t, wantRepay, *single.Rows[0].DailyRepaymentCny, 1e-9)

		file := t008bExport(t, "?date="+dayStr)
		rows, err := file.GetRows("Sheet1")
		require.NoError(t, err)
		foundRow, foundTotal := false, false
		for _, r := range rows {
			if len(r) >= 10 && r[2] == "t008b-mix1" {
				foundRow = true
				assert.InDelta(t, wantRepay, t008bParseFloat(t, r[8]), 1e-9, "导出行回款列应为实收 153.46")
			}
			if len(r) >= 10 && r[0] == "汇总" {
				foundTotal = true
				assert.InDelta(t, wantRepay, t008bParseFloat(t, r[8]), 1e-9, "导出汇总行回款=153.46")
			}
			if len(r) >= 1 && strings.HasPrefix(r[0], "总回款：") {
				assert.Contains(t, r[0], "153.46", "总回款文案行应含 153.46")
			}
		}
		assert.True(t, foundRow, "导出应包含 t008b-mix1 行")
		assert.True(t, foundTotal, "导出应包含汇总行")
	})
}

// SQL-B-T008-02/03/12：按 created_at 应用时区日界由 Go 侧分桶；历史补录（occurred_at 当日 12:00）、
// 闰日、跨月/跨年、00:00:00/23:59:59 闭区间各归各日；日报/单日/导出/授信统计卡同日一致。
func TestT008BBackfillHistoricalDayAndCrossBoundary(t *testing.T) {
	db := setupDetailsCreditTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.CreditLogSnapshot{}))
	t008bSeedUser(t, model.User{Id: 1, Username: "t008b-hist1"})

	at := func(y int, m time.Month, d, hh, mm, ss int) time.Time {
		return time.Date(y, m, d, hh, mm, ss, 0, time.Local)
	}
	// 闰日 2024-02-29：00:00:00 / 12:00（补录落点）/ 23:59:59；次日 00:00:00。
	t008bSeedRecord(t, 1, model.CreditRecordTypeRepayment, 10, t008bF(10), at(2024, 2, 29, 0, 0, 0))
	t008bSeedRecord(t, 1, model.CreditRecordTypeRepayment, 50, t008bF(50), at(2024, 2, 29, 12, 0, 0))
	t008bSeedRecord(t, 1, model.CreditRecordTypeRepayment, 5, t008bF(5), at(2024, 2, 29, 23, 59, 59))
	t008bSeedRecord(t, 1, model.CreditRecordTypeRepayment, 7, t008bF(7), at(2024, 3, 1, 0, 0, 0))
	// 跨年边界：2025-12-31 23:59:59 与 2026-01-01 00:00:00。
	t008bSeedRecord(t, 1, model.CreditRecordTypeRepayment, 20, t008bF(20), at(2025, 12, 31, 23, 59, 59))
	t008bSeedRecord(t, 1, model.CreditRecordTypeRepayment, 30, t008bF(30), at(2026, 1, 1, 0, 0, 0))

	t.Run("闰日/跨月边界分桶", func(t *testing.T) {
		data := t008bDaily(t, "?start_date=2024-02-28&end_date=2024-03-01&page_size=200")
		leap := t008bRowOf(data.Rows, 1, "2024-02-29")
		require.NotNil(t, leap, "闰日 2024-02-29 应有行")
		require.NotNil(t, leap.DailyRepaymentCny)
		assert.InDelta(t, 65, *leap.DailyRepaymentCny, 1e-9, "00:00:00+12:00+23:59:59 全归 2024-02-29")
		next := t008bRowOf(data.Rows, 1, "2024-03-01")
		require.NotNil(t, next)
		require.NotNil(t, next.DailyRepaymentCny)
		assert.InDelta(t, 7, *next.DailyRepaymentCny, 1e-9, "次日 00:00:00 归次日")
		assert.Nil(t, t008bRowOf(data.Rows, 1, "2024-02-28"), "无数据日不得出现")
		assert.InDelta(t, 72, data.TotalRepaymentCny, 1e-9, "汇总仅含查询区间 65+7")
	})

	t.Run("跨年边界分桶", func(t *testing.T) {
		data := t008bDaily(t, "?start_date=2025-12-31&end_date=2026-01-01&page_size=200")
		d1 := t008bRowOf(data.Rows, 1, "2025-12-31")
		d2 := t008bRowOf(data.Rows, 1, "2026-01-01")
		require.NotNil(t, d1)
		require.NotNil(t, d2)
		assert.InDelta(t, 20, *d1.DailyRepaymentCny, 1e-9)
		assert.InDelta(t, 30, *d2.DailyRepaymentCny, 1e-9)
		assert.InDelta(t, 50, data.TotalRepaymentCny, 1e-9)
	})

	t.Run("全时间明细与单日/导出", func(t *testing.T) {
		details := t008bDetails(t, "?page_size=200")
		require.Len(t, details.Rows, 1)
		assert.InDelta(t, 122, details.Rows[0].TotalRepaymentCny, 1e-9, "全时间 Σ=10+50+5+7+20+30")

		single := t008bSingle(t, "?date=2024-02-29&page_size=200")
		require.Len(t, single.Rows, 1)
		require.NotNil(t, single.Rows[0].DailyRepaymentCny)
		assert.InDelta(t, 65, *single.Rows[0].DailyRepaymentCny, 1e-9, "补录 12:00 归补录日")

		file := t008bExport(t, "?date=2024-02-29")
		rows, err := file.GetRows("Sheet1")
		require.NoError(t, err)
		found := false
		for _, r := range rows {
			if len(r) >= 10 && r[2] == "t008b-hist1" {
				found = true
				assert.InDelta(t, 65, t008bParseFloat(t, r[8]), 1e-9, "导出补录日回款=65")
			}
			if len(r) >= 1 && strings.HasPrefix(r[0], "总回款：") {
				assert.Contains(t, r[0], "65.00")
			}
		}
		assert.True(t, found)
	})

	t.Run("与授信统计卡同日对账", func(t *testing.T) {
		for _, tc := range []struct {
			start, end string
			want       float64
		}{
			{"2024-02-29", "2024-02-29", 65},
			{"2024-03-01", "2024-03-01", 7},
			{"2025-12-31", "2026-01-01", 50},
		} {
			router := gin.New()
			router.GET("/api/credit_stats/summary", GetCreditStatsSummary)
			req := httptest.NewRequest(http.MethodGet,
				"/api/credit_stats/summary?start_date="+tc.start+"&end_date="+tc.end, nil)
			w := httptest.NewRecorder()
			router.ServeHTTP(w, req)
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			var body struct {
				Success bool `json:"success"`
				Data    struct {
					RepaymentAmount float64 `json:"repayment_amount"`
				} `json:"data"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			require.True(t, body.Success, w.Body.String())
			assert.InDelta(t, tc.want, body.Data.RepaymentAmount, 1e-9, "%s..%s 同日回款口径一致", tc.start, tc.end)
		}
	})
}

// SQL-B-T008-07：无数据时聚合返回 0/空集且不出现 NULL Scan 错误；非法日期范围返回 400。
func TestT008BModelAggregatesZeroAndEmpty(t *testing.T) {
	db := setupDetailsCreditTestDB(t)
	now := time.Now()
	start := now.AddDate(0, 0, -1).Unix()
	end := now.AddDate(0, 0, 1).Unix()

	agg, err := model.SumCreditByUsers(nil)
	require.NoError(t, err)
	assert.Empty(t, agg)

	dayRows, err := model.SumCreditByUserDay(start, end, nil)
	require.NoError(t, err)
	assert.Empty(t, dayRows)

	rangeAgg, err := model.SumCreditByUsersInRange(start, end, nil)
	require.NoError(t, err)
	assert.Empty(t, rangeAgg)

	total, err := model.SumCreditInRange(start, end)
	require.NoError(t, err)
	assert.InDelta(t, 0, total.TotalRepayment, 1e-9, "空区间回款应为 0 而非 NULL/报错")
	assert.InDelta(t, 0, total.TotalCredit, 1e-9)

	// 明细/日报无数据：200 success、回款汇总 0，不因 NULL 报错。
	today := now.Format("2006-01-02")
	daily := t008bDaily(t, "?start_date="+today+"&end_date="+today+"&page_size=200")
	assert.Empty(t, daily.Rows)
	assert.InDelta(t, 0, daily.TotalRepaymentCny, 1e-9)
	details := t008bDetails(t, "?page_size=200")
	assert.Empty(t, details.Rows)

	// 非法日期（start>end）由既有 parseCreditDateRange 拒绝（common.ApiErrorI18n → HTTP 200 success:false）。
	router := gin.New()
	router.GET("/api/credit_stats/summary", GetCreditStatsSummary)
	req := httptest.NewRequest(http.MethodGet,
		"/api/credit_stats/summary?start_date="+today+"&end_date=2020-01-01", nil)
	w := httptest.NewRecorder()
	router.ServeHTTP(w, req)
	assert.Equal(t, http.StatusOK, w.Code)
	var errBody struct {
		Success bool   `json:"success"`
		Message string `json:"message"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &errBody))
	assert.False(t, errBody.Success, "start_date>end_date 应返回 success:false")
	assert.NotEmpty(t, errBody.Message)
	_ = db
}

// SQL-B-T008-06/11：details 全时间 sort_by=repayment 走内存排序（detailsSortColumnUserTable 返回空串），
// 分页在排序后；未知/注入 sort_by 回落默认且不拼 SQL、不破坏数据。
func TestT008BDetailsSortInjectionAndPagination(t *testing.T) {
	setupDetailsCreditTestDB(t)
	now := time.Now()
	t008bSeedUser(t, model.User{Id: 1, Username: "t008b-sort1"})
	t008bSeedUser(t, model.User{Id: 2, Username: "t008b-sort2"})
	t008bSeedUser(t, model.User{Id: 3, Username: "t008b-sort3"})
	t008bSeedRecord(t, 1, model.CreditRecordTypeRepayment, 120, t008bF(120), now)
	t008bSeedRecord(t, 2, model.CreditRecordTypeRepayment, 40, t008bF(40), now)
	t008bSeedRecord(t, 3, model.CreditRecordTypeCredit, 10, nil, now) // 无回款 → 视为 0 参与排序

	t.Run("repayment 不进入 SQL 排序列", func(t *testing.T) {
		assert.Equal(t, "", detailsSortColumnUserTable("repayment"), "repayment 必须返回空串走内存排序")
		assert.Equal(t, "", detailsSortColumnUserTable("consumed"))
		assert.Equal(t, "", detailsSortColumnUserTable("recharge"))
		assert.Equal(t, "", detailsSortColumnUserTable("credit"))
		assert.Equal(t, "quota", detailsSortColumnUserTable("remaining"))
		assert.Equal(t, "username", detailsSortColumnUserTable("username"))
		assert.Equal(t, "", detailsSortColumnUserTable("no-such-sort"))
	})

	t.Run("repayment 降序与分页在内存排序后", func(t *testing.T) {
		data := t008bDetails(t, "?sort_by=repayment&sort_dir=desc&page_size=10")
		require.Len(t, data.Rows, 3)
		assert.Equal(t, []int{1, 2, 3}, []int{data.Rows[0].UserId, data.Rows[1].UserId, data.Rows[2].UserId})

		paged := t008bDetails(t, "?sort_by=repayment&sort_dir=desc&page=2&page_size=1")
		assert.Equal(t, int64(3), paged.Total)
		require.Len(t, paged.Rows, 1)
		assert.Equal(t, 2, paged.Rows[0].UserId, "分页第 2 页应为回款第二 40 的 u2")

		asc := t008bDetails(t, "?sort_by=repayment&sort_dir=asc&page_size=10")
		require.Len(t, asc.Rows, 3)
		assert.Equal(t, 3, asc.Rows[0].UserId, "无回款（nil）视为 0 排最前")
	})

	t.Run("注入/未知 sort_by 回落默认且不执行 SQL 片段", func(t *testing.T) {
		for _, raw := range []string{"repayment;DROP TABLE users", "repayment desc--", "evil_sort"} {
			q := "?page_size=200&sort_by=" + url.QueryEscape(raw)
			data := t008bDetails(t, q)
			assert.Equal(t, int64(3), data.Total, "未知排序不应报错或丢失数据: %s", raw)
			assert.Len(t, data.Rows, 3)
		}
		var count int64
		require.NoError(t, model.DB.Model(&model.User{}).Count(&count).Error)
		assert.Equal(t, int64(3), count, "users 表仍完整（未被 SQL 片段破坏）")
	})

	t.Run("日报未知 sort_by 回落且分页稳定", func(t *testing.T) {
		today := now.Format("2006-01-02")
		data := t008bDaily(t, "?start_date="+today+"&end_date="+today+"&page_size=200&sort_by=evil_sort")
		assert.Equal(t, int64(3), data.Total)
		assert.Len(t, data.Rows, 3)

		paged := t008bDaily(t, "?start_date="+today+"&end_date="+today+"&page_size=1&page=2&sort_by=repayment&sort_dir=desc")
		assert.Equal(t, int64(3), paged.Total)
		require.Len(t, paged.Rows, 1)
		assert.Equal(t, 2, paged.Rows[0].UserId)
	})
}

// SQL-B-T008-08：导出表头/样式边界（A1:J1、K1 无样式）、空筛选结果仍导出合法 xlsx、
// 零回款用户导出 0、汇总行 10 列对齐。
func TestT008BExportZeroAndEmptyBoundaries(t *testing.T) {
	setupDetailsCreditTestDB(t)
	day := time.Date(2025, 6, 15, 12, 0, 0, 0, time.Local)
	dayStr := day.Format("2006-01-02")
	t008bSeedUser(t, model.User{Id: 1, Username: "t008b-exp-pay", Group: "vip"})
	t008bSeedUser(t, model.User{Id: 2, Username: "t008b-exp-zero", Group: "default"})
	t008bSeedRecord(t, 1, model.CreditRecordTypeRepayment, 40, t008bF(40), day)

	wantHeaders := []string{"日期", "商务渠道", "客户账号", "客户名称", "客户类型", "当日消耗($)", "当日充值(¥)", "当日授信(¥)", "当日回款(¥)", "账户余额($)"}

	t.Run("有数据日：表头/样式/零回款行/汇总行", func(t *testing.T) {
		file := t008bExport(t, "?date="+dayStr)
		sheet := "Sheet1"
		headers := []string{}
		for i := 1; i <= 11; i++ {
			cell, err := excelize.CoordinatesToCellName(i, 1)
			require.NoError(t, err)
			v, err := file.GetCellValue(sheet, cell)
			require.NoError(t, err)
			headers = append(headers, v)
		}
		assert.Equal(t, append(wantHeaders, ""), headers, "表头应恰 10 列（K1 为空），列序不变")

		styleA, err := file.GetCellStyle(sheet, "A1")
		require.NoError(t, err)
		styleJ, err := file.GetCellStyle(sheet, "J1")
		require.NoError(t, err)
		styleK, err := file.GetCellStyle(sheet, "K1")
		require.NoError(t, err)
		assert.NotZero(t, styleA)
		assert.NotZero(t, styleJ, "J1 必须有表头样式（A1:J1）")
		assert.Zero(t, styleK, "K1 不得越界套用表头样式")

		rows, err := file.GetRows(sheet)
		require.NoError(t, err)
		foundPay, foundZero, foundSummary := false, false, false
		for idx, r := range rows {
			if len(r) >= 10 && r[2] == "t008b-exp-pay" {
				foundPay = true
				assert.InDelta(t, 40, t008bParseFloat(t, r[8]), 1e-9, "有回款用户回款列=40")
			}
			if len(r) >= 10 && r[2] == "t008b-exp-zero" {
				foundZero = true
				assert.InDelta(t, 0, t008bParseFloat(t, r[8]), 1e-9, "无回款用户回款列应导出 0")
			}
			if len(r) >= 10 && r[0] == "汇总" {
				foundSummary = true
				assert.InDelta(t, 40, t008bParseFloat(t, r[8]), 1e-9, "汇总行回款=40")
				rowNum := idx + 1
				sJ, err := file.GetCellStyle(sheet, fmt.Sprintf("J%d", rowNum))
				require.NoError(t, err)
				assert.NotZero(t, sJ, "汇总行样式应覆盖到 J 列")
				sK, err := file.GetCellStyle(sheet, fmt.Sprintf("K%d", rowNum))
				require.NoError(t, err)
				assert.Zero(t, sK, "汇总行样式不得越界到 K 列")
			}
		}
		assert.True(t, foundPay, "应含 t008b-exp-pay 行")
		assert.True(t, foundZero, "应含 t008b-exp-zero 行")
		assert.True(t, foundSummary, "应含汇总行")

		totalFound := false
		for _, r := range rows {
			if len(r) >= 1 && strings.HasPrefix(r[0], "总回款：") {
				totalFound = true
				assert.Contains(t, r[0], "40.00")
			}
		}
		assert.True(t, totalFound, "数据汇总块应含「总回款：¥40.00」")
	})

	t.Run("筛选命中 0 用户：空导出仍为合法 xlsx", func(t *testing.T) {
		file := t008bExport(t, "?date="+dayStr+"&username=no-such-user-zzz")
		sheet := "Sheet1"
		headers := []string{}
		for i := 1; i <= 10; i++ {
			cell, err := excelize.CoordinatesToCellName(i, 1)
			require.NoError(t, err)
			v, err := file.GetCellValue(sheet, cell)
			require.NoError(t, err)
			headers = append(headers, v)
		}
		assert.Equal(t, wantHeaders, headers, "空导出表头仍为 10 列")

		styleJ, err := file.GetCellStyle(sheet, "J1")
		require.NoError(t, err)
		assert.NotZero(t, styleJ)

		rows, err := file.GetRows(sheet)
		require.NoError(t, err)
		summaryFound, totalZeroFound := false, false
		for _, r := range rows {
			assert.False(t, len(r) >= 10 && r[0] == "汇总", "无数据不应出现渠道汇总行")
			if len(r) >= 1 && r[0] == "总回款：¥0.00" {
				totalZeroFound = true
			}
			if len(r) >= 1 && r[0] == "客户数：0" {
				summaryFound = true
			}
		}
		assert.True(t, summaryFound, "空导出数据汇总块客户数应为 0")
		assert.True(t, totalZeroFound, "空导出总回款应为 ¥0.00")
	})
}

// SQL-B-T008-08 + BUG-授信-004 回归：多渠道路径的分组/渠道汇总块回款对齐与总额守恒。
// BUG-授信-004 修复前：数据汇总块分组行含回款，渠道明细块渠道内分组行缺「回款 ¥%s」；
// 本用例锁死「两块 4 条分组行都必须带正确回款金额」，修前红、修后绿。
func TestT008BExportChannelBlocksAlignment(t *testing.T) {
	setupDetailsCreditTestDB(t)
	day := time.Date(2025, 6, 15, 10, 0, 0, 0, time.Local)
	dayStr := day.Format("2006-01-02")
	t008bSeedUser(t, model.User{Id: 10, Username: "t008b-invA", DisplayName: "salesA", BusinessChannel: "chA"})
	t008bSeedUser(t, model.User{Id: 1, Username: "t008b-ch1", InviterId: 10, Group: "vip"})
	t008bSeedUser(t, model.User{Id: 2, Username: "t008b-ch2", Group: "default"})
	t008bSeedRecord(t, 1, model.CreditRecordTypeRepayment, 120, t008bF(120), day)
	t008bSeedRecord(t, 2, model.CreditRecordTypeRepayment, 40, t008bF(40), day)

	file := t008bExport(t, "?date="+dayStr)
	rows, err := file.GetRows("Sheet1")
	require.NoError(t, err)

	// 渠道路径汇总行：chA 组 120、无渠道组 40（有渠道在前，无渠道最后）。
	summaryRows := []float64{}
	for _, r := range rows {
		if len(r) >= 10 && r[0] == "汇总" {
			summaryRows = append(summaryRows, t008bParseFloat(t, r[8]))
		}
	}
	require.Len(t, summaryRows, 2, "两个渠道各一行汇总")
	assert.InDelta(t, 120, summaryRows[0], 1e-9, "chA 组汇总行回款=120")
	assert.InDelta(t, 40, summaryRows[1], 1e-9, "无渠道组汇总行回款=40")

	totalLines := []string{}
	chATotal, noChTotal := false, false
	groupLines := []string{}
	for _, r := range rows {
		if len(r) == 0 {
			continue
		}
		line := r[0]
		if strings.HasPrefix(line, "总回款：") {
			totalLines = append(totalLines, line)
		}
		if strings.HasPrefix(line, "vip：") || strings.HasPrefix(line, "default：") {
			groupLines = append(groupLines, line)
		}
	}
	// 数据汇总块=160.00；渠道明细 chA=120.00、无渠道=40.00。
	assert.Contains(t, totalLines, "总回款：¥160.00", "数据汇总总回款=160.00")
	assert.Contains(t, totalLines, "总回款：¥120.00", "渠道明细 chA 总回款=120.00")
	assert.Contains(t, totalLines, "总回款：¥40.00", "渠道明细 无渠道 总回款=40.00")

	// 分组行 = 数据汇总块 2 行（default 40 / vip 120）+ 渠道明细块 2 行（chA vip 120 / 无渠道 default 40）。
	// BUG-授信-004 回归：两块的分组文字都必须输出回款金额（修前渠道明细块缺「回款 ¥%s」）。
	require.Len(t, groupLines, 4, "应输出 4 条分组行（数据汇总块 2 + 渠道明细块 2）")
	vipLines, defaultLines := 0, 0
	for _, line := range groupLines {
		assert.Contains(t, line, "回款 ¥", "分组行必须显示回款金额（数据汇总块与渠道明细块一致）: %s", line)
		switch {
		case strings.HasPrefix(line, "vip："):
			vipLines++
			assert.Contains(t, line, "回款 ¥120.00", "vip 分组回款应为 120.00: %s", line)
		case strings.HasPrefix(line, "default："):
			defaultLines++
			assert.Contains(t, line, "回款 ¥40.00", "default 分组回款应为 40.00: %s", line)
		}
	}
	assert.Equal(t, 2, vipLines, "vip 分组行应出现 2 次（数据汇总块 + chA 渠道明细块）")
	assert.Equal(t, 2, defaultLines, "default 分组行应出现 2 次（数据汇总块 + 无渠道渠道明细块）")

	// 渠道明细块每个渠道的总回款文案行。
	for _, line := range totalLines {
		if line == "总回款：¥120.00" {
			chATotal = true
		}
		if line == "总回款：¥40.00" {
			noChTotal = true
		}
	}
	assert.True(t, chATotal, "渠道明细 chA 块应含 总回款：¥120.00")
	assert.True(t, noChTotal, "渠道明细 无渠道 块应含 总回款：¥40.00")

	// 记录渠道明细块的分组行实际输出（若缺失回款由报告披露，不将缺陷锁进断言）。
	for i, line := range groupLines {
		t.Logf("分组行[%d]: %s", i, line)
	}
}

// SQL-B-T008-09：SQLite EXPLAIN QUERY PLAN 核验——按时间窗的 credit_records 查询走索引，
// 全时间 GROUP BY 计划记录在案（不扫 logs/vip_daily_consumptions）。
func TestT008BQueryPlanSQLite(t *testing.T) {
	db := setupDetailsCreditTestDB(t)
	base := time.Date(2025, 1, 1, 0, 0, 0, 0, time.Local)
	// 种入跨用户/跨日数据，保证索引选择有代表性。
	for i := 0; i < 40; i++ {
		require.NoError(t, db.Create(&model.CreditRecord{
			UserId:    i%5 + 1,
			Type:      model.CreditRecordTypeRepayment,
			Amount:    float64(10 + i),
			CreatedAt: base.AddDate(0, 0, i).Unix(),
		}).Error)
	}

	plan := func(query string, args ...interface{}) []string {
		t.Helper()
		sqlRows, err := db.Raw("EXPLAIN QUERY PLAN "+query, args...).Rows()
		require.NoError(t, err)
		defer sqlRows.Close()
		var out []string
		for sqlRows.Next() {
			var id, parent, notUsed int
			var detail string
			require.NoError(t, sqlRows.Scan(&id, &parent, &notUsed, &detail))
			out = append(out, detail)
		}
		require.NoError(t, sqlRows.Err())
		require.NotEmpty(t, out, "EXPLAIN QUERY PLAN 应返回计划行")
		return out
	}

	start := base.AddDate(0, 0, 5).Unix()
	end := base.AddDate(0, 0, 25).Unix()
	selectExpr := "user_id, COALESCE(SUM(CASE WHEN type = ? THEN amount ELSE 0 END), 0) AS total_credit, " +
		"COALESCE(SUM(CASE WHEN type = ? THEN amount ELSE 0 END), 0) AS total_repayment, " +
		"COALESCE(SUM(CASE WHEN type = ? THEN COALESCE(applied_amount, amount) ELSE 0 END), 0) AS total_applied"

	t.Run("loadCreditRecordRows 时间窗走索引", func(t *testing.T) {
		detail := plan("SELECT user_id, type, amount, COALESCE(applied_amount, amount) AS applied_amount, created_at "+
			"FROM credit_records WHERE created_at >= ? AND created_at <= ?", start, end)
		t.Logf("plan(range): %v", detail)
		hasIndex := false
		for _, d := range detail {
			if strings.Contains(d, "USING INDEX") || strings.Contains(d, "USING COVERING INDEX") {
				hasIndex = true
			}
			assert.NotEqual(t, "SCAN credit_records", strings.TrimSpace(d), "时间窗查询不得全表扫描")
		}
		assert.True(t, hasIndex, "时间窗查询应使用 created_at/user 索引: %v", detail)
	})

	t.Run("loadCreditRecordRows 时间窗+user_id IN 走索引", func(t *testing.T) {
		detail := plan("SELECT user_id, type, amount, COALESCE(applied_amount, amount) AS applied_amount, created_at "+
			"FROM credit_records WHERE created_at >= ? AND created_at <= ? AND user_id IN (?,?)", start, end, 1, 2)
		t.Logf("plan(range+IN): %v", detail)
		hasIndex := false
		for _, d := range detail {
			if strings.Contains(d, "USING INDEX") || strings.Contains(d, "USING COVERING INDEX") {
				hasIndex = true
			}
			assert.NotEqual(t, "SCAN credit_records", strings.TrimSpace(d), "时间窗+IN 查询不得全表扫描")
		}
		assert.True(t, hasIndex, "时间窗+IN 查询应使用索引: %v", detail)
	})

	t.Run("SumCreditByUsersInRange 时间窗 GROUP BY 计划", func(t *testing.T) {
		detail := plan("SELECT user_id, "+strings.TrimPrefix(selectExpr, "user_id, ")+
			" FROM credit_records WHERE created_at >= ? AND created_at <= ? GROUP BY user_id",
			model.CreditRecordTypeCredit, model.CreditRecordTypeRepayment, model.CreditRecordTypeRepayment, start, end)
		t.Logf("plan(range group): %v", detail)
		hasIndex := false
		for _, d := range detail {
			if strings.Contains(d, "USING INDEX") || strings.Contains(d, "USING COVERING INDEX") {
				hasIndex = true
			}
		}
		assert.True(t, hasIndex, "时间窗 GROUP BY 应使用索引: %v", detail)
	})

	t.Run("SumCreditByUsers 全时间 GROUP BY 计划记录", func(t *testing.T) {
		detail := plan("SELECT "+selectExpr+" FROM credit_records GROUP BY user_id",
			model.CreditRecordTypeCredit, model.CreditRecordTypeRepayment, model.CreditRecordTypeRepayment)
		t.Logf("plan(all group): %v", detail)
		// 全时间口径无 WHERE，管理操作级小表允许全表/覆盖索引聚合；此处只要求计划可观测且不涉及 logs/vip 表。
		for _, d := range detail {
			assert.NotContains(t, d, "logs", "回款聚合不得扫描 logs")
			assert.NotContains(t, d, "vip_daily_consumptions", "回款聚合不得扫描 vip_daily_consumptions")
		}
	})
}
