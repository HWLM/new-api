// R-012 合并测试文件（测试A，2026-12-23）：由 credit_frozen_t016a_test.go + credit_freeze_t016b_test.go 合并而来。
// 只合并未改断言语义；生产代码零改动。
package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/middleware"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/service/authz"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// ===== 来自 credit_frozen_t016a_test.go =====
// R-001 T-016 写入口冻结/争议拒绝 用例（测试A，2026-12-17，T-016 落码后去 Skip 执行）。
//
// 被测：controller/user.go ManageUser 授信 add/subtract、controller/credit_stats.go
// CreateCreditRepayment / CreateCreditDisposal / CreateCreditBackfill 五写入口的冻结与争议门禁。
// 契约依据：D:\test\契约-授信.md §5/§6——credit_v4_enabled 缺失或 false=冻结，
// 写入口事务内 403 CREDIT_CONFIRMATION_FROZEN；命中 credit_v4_disputed_user_ids 同码并提示
// 「该客户历史待核对」；已启用原逻辑放行；参数 400 优先；冻结期跳过幂等回查。
// 失败关闭（CreditFrozenCheck 返回 err）与并发边界由测试B T016B 覆盖，本文件不重复实现。
// 只写测试：不改生产、不改既有断言、不 commit/push。

// t016aSetupDB 复用既有 ManageUser 私有库 fixture，补 CreditRecord/Option 迁移；
// F-2 方案A：subtract 授信 value 须=权威值 round(amount/Price×QuotaPerUnit)，统一 Price=1。
func t016aSetupDB(t *testing.T) {
	t.Helper()
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}, &model.Option{}))
	previous := operation_setting.Price
	operation_setting.Price = 1
	t.Cleanup(func() { operation_setting.Price = previous })
}

func t016aSeedOption(t *testing.T, key, value string) {
	t.Helper()
	// Option.Key 是主键：Save 幂等落值，消除 TC-02/03/04 的重复键冲突（责任表 §3.3-B1）。
	require.NoError(t, model.DB.Save(&model.Option{Key: key, Value: value}).Error)
}

// t016aSeedRound 种一条授信流水，使冻结/争议被拒绝时「零副作用」断言有实际基数。
func t016aSeedRound(t *testing.T, userId int, amount float64) {
	t.Helper()
	require.NoError(t, model.DB.Create(&model.CreditRecord{
		UserId: userId, Type: model.CreditRecordTypeCredit, Amount: amount, CycleNo: 1,
	}).Error)
}

type t016aResp struct {
	Code int
	Body map[string]interface{}
}

func t016aParse(t *testing.T, w *httptest.ResponseRecorder) *t016aResp {
	t.Helper()
	var body map[string]interface{}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return &t016aResp{Code: w.Code, Body: body}
}

func t016aAdd(t *testing.T, userId int, amount float64) *t016aResp {
	return t016aParse(t, performManageUserRequest(t,
		fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":%v,"ratio":1}`, userId, amount)))
}

func t016aSubtract(t *testing.T, userId int, amount float64) *t016aResp {
	// F-2 权威值：Price=1 下 round(amount/1×500000)=amount×500000。
	return t016aParse(t, performManageUserRequest(t,
		fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"subtract","value":%d,"quota_type":"授信","recharge_amount":%v}`, userId, int(amount*500000), amount)))
}

func t016aCreditPost(t *testing.T, path, body string) *t016aResp {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Set("id", 9999)
	switch path {
	case "/api/credit_stats/repayment":
		CreateCreditRepayment(c)
	case "/api/credit_stats/disposal":
		CreateCreditDisposal(c)
	case "/api/credit_stats/backfill":
		CreateCreditBackfill(c)
	default:
		t.Fatalf("unknown credit path %s", path)
	}
	return t016aParse(t, w)
}

func t016aRepay(t *testing.T, userId int, businessNo string, amount float64) *t016aResp {
	return t016aCreditPost(t, "/api/credit_stats/repayment",
		fmt.Sprintf(`{"user_id":%d,"amount":%v,"business_no":"%s"}`, userId, amount, businessNo))
}

func t016aDispose(t *testing.T, userId int, businessNo string, amount float64) *t016aResp {
	return t016aCreditPost(t, "/api/credit_stats/disposal",
		fmt.Sprintf(`{"user_id":%d,"amount":%v,"business_no":"%s","disposal_no":"D-%s"}`, userId, amount, businessNo, businessNo))
}

func t016aBackfill(t *testing.T, userId, recordType int, amount float64, occurredAt string) *t016aResp {
	return t016aCreditPost(t, "/api/credit_stats/backfill",
		fmt.Sprintf(`{"user_id":%d,"type":%d,"amount":%v,"occurred_at":"%s"}`, userId, recordType, amount, occurredAt))
}

func t016aUser(t *testing.T, id int, quota int) *model.User {
	t.Helper()
	user := seedSubtractTestUser(t, model.DB, fmt.Sprintf("t016a-u%d", id), quota)
	// seedSubtractTestUser 的 AffCode 为空串，多用户会撞 users.aff_code UNIQUE——补唯一值。
	require.NoError(t, model.DB.Model(user).Update("aff_code", fmt.Sprintf("t016a-%d", id)).Error)
	return user
}

func t016aRows(t *testing.T, userId int) []model.CreditRecord {
	t.Helper()
	var rows []model.CreditRecord
	require.NoError(t, model.DB.Where("user_id = ?", userId).Order("id").Find(&rows).Error)
	return rows
}

func t016aQuota(t *testing.T, userId int) int {
	t.Helper()
	var u model.User
	require.NoError(t, model.DB.First(&u, userId).Error)
	return u.Quota
}

// t016aAssertFrozenReject 冻结/争议拒绝统一断言：403 + CREDIT_CONFIRMATION_FROZEN + 零副作用。
func t016aAssertFrozenReject(t *testing.T, userId int, fn func(t *testing.T, uid int) *t016aResp) {
	t.Helper()
	quotaBefore := t016aQuota(t, userId)
	rowsBefore := len(t016aRows(t, userId))

	resp := fn(t, userId)
	assert.Equal(t, http.StatusForbidden, resp.Code)
	assert.Equal(t, "CREDIT_CONFIRMATION_FROZEN", resp.Body["code"])

	assert.Equal(t, quotaBefore, t016aQuota(t, userId), "冻结拒绝不得改额度")
	assert.Len(t, t016aRows(t, userId), rowsBefore, "冻结拒绝零流水")
}

// t016aFiveEntries 五写入口统一驱动表（含 backfill，契约 §6 Q-B2 纳入冻结检查）。
func t016aFiveEntries() []struct {
	Name string
	Fn   func(t *testing.T, uid int) *t016aResp
} {
	return []struct {
		Name string
		Fn   func(t *testing.T, uid int) *t016aResp
	}{
		{"授信 add", func(t *testing.T, uid int) *t016aResp { return t016aAdd(t, uid, 100) }},
		{"授信 subtract", func(t *testing.T, uid int) *t016aResp { return t016aSubtract(t, uid, 20) }},
		{"回款", func(t *testing.T, uid int) *t016aResp { return t016aRepay(t, uid, "R-01", 40) }},
		{"处置", func(t *testing.T, uid int) *t016aResp { return t016aDispose(t, uid, "D-01", 10) }},
		{"补录 backfill", func(t *testing.T, uid int) *t016aResp {
			return t016aBackfill(t, uid, model.CreditRecordTypeCredit, 50, "2026-12-01")
		}},
	}
}

// TC-01：credit_v4_enabled 缺失（未启用=冻结）→ 五写入口全部 403 CREDIT_CONFIRMATION_FROZEN 且零副作用。
func TestT016AFrozenMissingOptionRejectsFiveEntries(t *testing.T) {
	t016aSetupDB(t)
	// 显式清掉开关行：缺省无 Option 断言自包含（责任表 §3.3-B2）。
	require.NoError(t, model.DB.Delete(&model.Option{Key: "credit_v4_enabled"}).Error)
	for i, entry := range t016aFiveEntries() {
		t.Run(entry.Name, func(t *testing.T) {
			user := t016aUser(t, 100+i, 5_000_000)
			t016aSeedRound(t, user.Id, 100)
			t016aAssertFrozenReject(t, user.Id, entry.Fn)
		})
	}
}

// TC-02：credit_v4_enabled=false（显式未启用）→ 与缺失同语义，五写入口全部拒绝且零副作用。
func TestT016AFrozenExplicitFalseRejectsFiveEntries(t *testing.T) {
	t016aSetupDB(t)
	t016aSeedOption(t, "credit_v4_enabled", "false")
	for i, entry := range t016aFiveEntries() {
		t.Run(entry.Name, func(t *testing.T) {
			user := t016aUser(t, 200+i, 5_000_000)
			t016aSeedRound(t, user.Id, 100)
			t016aAssertFrozenReject(t, user.Id, entry.Fn)
		})
	}
}

// TC-03：已启用但命中争议清单 → 同 403 CREDIT_CONFIRMATION_FROZEN + 提示「该客户历史待核对」；
// 非争议用户原逻辑放行。
func TestT016ADisputedUserRejectedWithHint(t *testing.T) {
	t016aSetupDB(t)
	t016aSeedOption(t, "credit_v4_enabled", "true")

	disputed := t016aUser(t, 900, 5_000_000)
	// 争议清单必须写用户实际 Id（seed 用户 Id 由 DB 自增回填，非 900）
	t016aSeedOption(t, "credit_v4_disputed_user_ids", fmt.Sprintf("[%d]", disputed.Id))
	t016aSeedRound(t, disputed.Id, 100)
	for _, entry := range t016aFiveEntries() {
		t.Run("争议用户-"+entry.Name, func(t *testing.T) {
			quotaBefore := t016aQuota(t, disputed.Id)
			rowsBefore := len(t016aRows(t, disputed.Id))
			resp := entry.Fn(t, disputed.Id)
			assert.Equal(t, http.StatusForbidden, resp.Code)
			assert.Equal(t, "CREDIT_CONFIRMATION_FROZEN", resp.Body["code"])
			assert.Contains(t, fmt.Sprint(resp.Body["message"]), "该客户历史待核对")
			assert.Equal(t, quotaBefore, t016aQuota(t, disputed.Id))
			assert.Len(t, t016aRows(t, disputed.Id), rowsBefore)
		})
	}

	t.Run("非争议用户-放行", func(t *testing.T) {
		normal := t016aUser(t, 901, 5_000_000)
		resp := t016aAdd(t, normal.Id, 100)
		assert.Equal(t, http.StatusOK, resp.Code, "非争议用户不得被争议清单误伤")
		rows := t016aRows(t, normal.Id)
		require.Len(t, rows, 1)
		assert.Equal(t, model.CreditRecordTypeCredit, rows[0].Type)
	})
}

// TC-04：已启用且无争议 → 五写入口原逻辑放行（add→回款→subtract→超额回款→处置→backfill 全 200）。
func TestT016AEnabledPassesThroughAllEntries(t *testing.T) {
	t016aSetupDB(t)
	t016aSeedOption(t, "credit_v4_enabled", "true")
	user := t016aUser(t, 700, 5_000_000)

	resp := t016aAdd(t, user.Id, 100)
	assert.Equal(t, http.StatusOK, resp.Code)
	require.Len(t, t016aRows(t, user.Id), 1)

	resp = t016aRepay(t, user.Id, "R-04", 40)
	assert.Equal(t, http.StatusOK, resp.Code)
	require.Len(t, t016aRows(t, user.Id), 2)

	resp = t016aSubtract(t, user.Id, 20)
	assert.Equal(t, http.StatusOK, resp.Code, "未结清 60 冲回 20 应放行")

	// 超额回款：未结清 40 实收 80 → applied=40、结清、待处理 40
	resp = t016aRepay(t, user.Id, "R-04B", 80)
	assert.Equal(t, http.StatusOK, resp.Code)

	resp = t016aDispose(t, user.Id, "R-04B", 10)
	assert.Equal(t, http.StatusOK, resp.Code, "待处理 40 处置 10 应放行")

	quotaBefore := t016aQuota(t, user.Id)
	resp = t016aBackfill(t, user.Id, model.CreditRecordTypeCredit, 50, "2026-12-01")
	assert.Equal(t, http.StatusOK, resp.Code, "启用态补录应放行")
	assert.Equal(t, quotaBefore, t016aQuota(t, user.Id), "backfill 不改变额度")
}

// TC-05（原 O-4 失败关闭：CreditFrozenCheck/State 返回 err 不可解析状态 → 先判 err 不误放行、
// 四写入口全部失败且零副作用）：与测试B T016B-T03 同契约——由测试B T016B-T03 覆盖，
// 不重复实现（Chief W86 去重裁定，2026-12-17）。执行阶段如需接口码侧佐证，以测试B 用例结论为准。

// ===== 来自 credit_freeze_t016b_test.go =====
// 测试B T-016 写入口冻结/争议隔离 边界 / 并发 / 回滚 / 权限 验收用例（owner：测试B，2026-12-17）。
//
// 状态：**已启用实跑**。T-016 已挂接（controller/user.go、controller/credit_stats.go 经
// requireCreditWriteEnabled / CreditConfirmationState 在事务内判定）；断言口径=契约 §6 裁定 + 验收准备-T016。
//
// 依据：
//   - D:\test\验收准备-授信-测试B-T016.md（T016-01..16，16 条；P0 11 / P1 5）
//   - D:\test\契约-授信.md §4（T-011 状态读取 CreditConfirmationState / RunCreditTransaction）、
//     §5（403 CREDIT_CONFIRMATION_FROZEN；已启用后再次 freeze=409 CREDIT_CONFIRMATION_ENABLED）、
//     §6（冻结期裁定：四+backfill 五写入口一律 403 且跳过 creditBusinessRetry 幂等回查；
//         参数 400 优先；争议命中复用同 403 +「该客户历史待核对」；非授信写与 GET 读不拦）
//   - T-016 派工（技术负责人 2026-12-17）：仅写测试B owner 测试文件，不改生产代码，不 commit/push。
//
// 修订记录：T016-08 原期望（enabled=true 后并发 freeze 可 200 并把状态置 false）与契约 §5
// BUG-授信-002 修复后语义冲突（已启用后再次 freeze=409 CREDIT_CONFIRMATION_ENABLED，不改写状态/
// 快照/争议清单），本骨架按契约 §5 拆为两个子场景：
//   A) 未启用（frozen）下 re-freeze 刷新快照 × 写入口：写一律 403，快照只含既有行；
//   B) 已启用下 freeze 尝试 × 写入口（轮换 add/repayment/subtract/disposal，6 轮）：
//      freeze 必 409 CREDIT_CONFIRMATION_ENABLED 且零状态改写，写 200 且落 1 行，enabled 保持 true。
// 修订记录（2026-12-22 R-003 ①）：t016bSeedCreditRound 种子补 QuotaDelta（原授予额度），
// 冲回改由服务端按 Σquota_delta/Σamount 分摊；各断言（行数/金额/结清/额度）语义不变。
// 仅定向 -run '^TestT016B'，不跑全量、不 commit。

// t016bSetup 复用 t011bSetup（User/CreditRecord/Option + 独立日志库/多连接），补 T-007 读面依赖表：
// GET summary/trend/details_* 走 LOG_DB 侧表与主库 vip_daily_consumptions。
func t016bSetup(t *testing.T) (*gorm.DB, *gorm.DB) {
	t.Helper()
	mainDB, logDB := t011bSetup(t)
	require.NoError(t, mainDB.AutoMigrate(&model.VipDailyConsumption{}))
	require.NoError(t, logDB.AutoMigrate(&model.CreditLogSnapshot{}))
	return mainDB, logDB
}

func t016bSetOption(t *testing.T, db *gorm.DB, key, value string) {
	t.Helper()
	require.NoError(t, db.Save(&model.Option{Key: key, Value: value}).Error)
}

// t016bEnableOptions 直接置启用态（绕过 freeze/confirm，用于隔离测试写入口门禁本身）；
// 争议清单传 "[]" 或 JSON int 数组。enable 流程自身由 TestT016BEnabledRestoresT003AndT004Behavior 真实走通。
func t016bEnableOptions(t *testing.T, db *gorm.DB, disputedJSON string) {
	t.Helper()
	if disputedJSON == "" {
		disputedJSON = "[]"
	}
	t016bSetOption(t, db, "credit_v4_enabled", "true")
	t016bSetOption(t, db, "credit_v4_disputed_user_ids", disputedJSON)
	t016bSetOption(t, db, "credit_fill_version", `{"count":0,"max_id":0}`)
}

// t016bSeedCreditRound 种子授信行。R-003 ①起 type=1 行须携带实际授予额度 quota_delta
// （冲回服务端按 Σquota_delta / Σamount 分摊）；本文件各用例统一以 Price=1、ratio=1 种轮，
// 故授予额度 = amount × QuotaPerUnit。
func t016bSeedCreditRound(t *testing.T, db *gorm.DB, userId, cycleNo int, amount float64) *model.CreditRecord {
	t.Helper()
	quotaDelta := int(math.Round(amount * float64(common.QuotaPerUnit)))
	rec := &model.CreditRecord{UserId: userId, Type: model.CreditRecordTypeCredit, CycleNo: cycleNo, Amount: amount, QuotaDelta: int64(quotaDelta)}
	require.NoError(t, db.Create(rec).Error)
	return rec
}

func t016bSeedRepayment(t *testing.T, db *gorm.DB, userId int, amount, applied float64, cycleNo int, businessNo string) *model.CreditRecord {
	t.Helper()
	rec := &model.CreditRecord{UserId: userId, Type: model.CreditRecordTypeRepayment, CycleNo: cycleNo,
		Amount: amount, AppliedAmount: &applied, BusinessNo: &businessNo}
	require.NoError(t, db.Create(rec).Error)
	return rec
}

func t016bSeedDisposal(t *testing.T, db *gorm.DB, userId, parentId int, amount float64, cycleNo int, disposalNo string) *model.CreditRecord {
	t.Helper()
	rec := &model.CreditRecord{UserId: userId, Type: model.CreditRecordTypeDisposal, CycleNo: cycleNo,
		Amount: amount, ParentId: parentId, BusinessNo: &disposalNo}
	require.NoError(t, db.Create(rec).Error)
	return rec
}

func t016bRepaymentBody(userId int, amount float64, businessNo string) string {
	return fmt.Sprintf(`{"user_id":%d,"amount":%v,"business_no":%q}`, userId, amount, businessNo)
}

func t016bDisposalBody(userId int, businessNo, disposalNo string, amount float64) string {
	return fmt.Sprintf(`{"user_id":%d,"business_no":%q,"disposal_no":%q,"amount":%v,"method":"转账"}`, userId, businessNo, disposalNo, amount)
}

func t016bBackfillBody(userId, recordType int, amount float64, occurredAt string) string {
	return fmt.Sprintf(`{"user_id":%d,"type":%d,"amount":%v,"occurred_at":%q}`, userId, recordType, amount, occurredAt)
}

// t016bPostJSON 直接调用 credit_stats 三个写 handler（root 操作者，仅供非并发场景；并发用 t004bCallManage/t004bCallRepayment）。
func t016bPostJSON(path, body string) t004bResult {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("id", 9999)
	c.Set("role", common.RoleRootUser)
	switch path {
	case "/api/credit_stats/repayment":
		CreateCreditRepayment(c)
	case "/api/credit_stats/disposal":
		CreateCreditDisposal(c)
	case "/api/credit_stats/backfill":
		CreateCreditBackfill(c)
	default:
		panic("t016bPostJSON: unexpected path " + path)
	}
	return t004bParse(w)
}

func t016bCallRepaymentBody(body string) t004bResult {
	return t016bPostJSON("/api/credit_stats/repayment", body)
}

func t016bCallDisposal(body string) t004bResult {
	return t016bPostJSON("/api/credit_stats/disposal", body)
}

func t016bCallBackfill(body string) t004bResult {
	return t016bPostJSON("/api/credit_stats/backfill", body)
}

// t016bCallGet 直接调用 credit_stats 读 handler（根路径映射见 router/api-router.go:460-473；支持查询串）。
func t016bCallGet(path string) t004bResult {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, path, nil)
	c.Set("id", 9999)
	c.Set("role", common.RoleRootUser)
	base := strings.SplitN(path, "?", 2)[0]
	switch base {
	case "/api/credit_stats/summary":
		GetCreditStatsSummary(c)
	case "/api/credit_stats/trend":
		GetCreditStatsTrend(c)
	case "/api/credit_stats/details_summary":
		GetCreditDetailsSummary(c)
	case "/api/credit_stats/details_monthly":
		GetCreditDetailsMonthly(c)
	case "/api/credit_stats/records":
		GetCreditRepaymentRecords(c)
	case "/api/credit_stats/amount_details":
		GetCreditAmountDetails(c)
	case "/api/credit_stats/confirmation":
		GetCreditConfirmation(c)
	default:
		panic("t016bCallGet: unexpected path " + path)
	}
	return t004bParse(w)
}

// t016bReadPaths 构造 7 个 credit_stats GET 读入口的合法请求（按各 handler 参数校验：日期区间/维度/月份/user_id）。
func t016bReadPaths(userId int) []string {
	return []string{
		"/api/credit_stats/summary?start_date=2026-12-01&end_date=2026-12-17",
		"/api/credit_stats/trend?start_date=2026-12-01&end_date=2026-12-17",
		"/api/credit_stats/details_summary",
		"/api/credit_stats/details_monthly?start_month=2026-11&end_month=2026-12",
		fmt.Sprintf("/api/credit_stats/records?user_id=%d", userId),
		"/api/credit_stats/amount_details?dimension=credit&start_date=2026-12-01&end_date=2026-12-17",
		"/api/credit_stats/confirmation",
	}
}

type t016bWriteCall struct {
	name string
	body string
}

func t016bReversalBody(userId int, amount float64) string {
	return t004bReversalBody(userId, amount, t004bAuthorityValue(amount))
}

// t016bFourWriteBodies 四写入口统一驱动表：授信 add、授信 subtract、回款、处置（sourceNo=既有回款单号，供处置引用）。
func t016bFourWriteBodies(userId int, sourceNo, tag string) []t016bWriteCall {
	return []t016bWriteCall{
		{"add", t004bAddBody(userId, 10)},
		{"subtract", t016bReversalBody(userId, 10)},
		{"repayment", t016bRepaymentBody(userId, 10, fmt.Sprintf("T016B-PAY-%s-%d", tag, userId))},
		{"disposal", t016bDisposalBody(userId, sourceNo, fmt.Sprintf("T016B-DSP-%s-%d", tag, userId), 10)},
	}
}

func t016bCallFour(name, body string) t004bResult {
	switch name {
	case "add", "subtract":
		return t004bCallManage(body)
	case "repayment":
		return t016bCallRepaymentBody(body)
	case "disposal":
		return t016bCallDisposal(body)
	}
	panic("t016bCallFour: unexpected entry " + name)
}

func t016bRequireFrozen(t *testing.T, r t004bResult) {
	t.Helper()
	require.Equal(t, http.StatusForbidden, r.status, "冻结期应 403: %v", r.body)
	assert.False(t, r.success(), "冻结期不得 success:true: %v", r.body)
	assert.Equal(t, "CREDIT_CONFIRMATION_FROZEN", r.code(), "冻结期错误码应 CREDIT_CONFIRMATION_FROZEN: %v", r.body)
}

// t016bSnapshot 零副作用快照：额度、全部授信流水、Option 三行、管理日志计数、五类成功审计计数、侧表行数。
type t016bSnapshot struct {
	Quota        int
	TotalQuota   *int64
	Rows         []model.CreditRecord
	Options      map[string]string
	ManageLogs   int64
	Audits       map[string]int64
	LogSnapshots int64
}

func t016bTakeSnapshot(t *testing.T, db, logDB *gorm.DB, userId int) t016bSnapshot {
	t.Helper()
	var user model.User
	require.NoError(t, db.First(&user, userId).Error)
	var rows []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", userId).Order("id").Find(&rows).Error)
	var opts []model.Option
	require.NoError(t, db.Find(&opts).Error)
	optMap := make(map[string]string, len(opts))
	for _, o := range opts {
		optMap[o.Key] = o.Value
	}
	var manageLogs int64
	require.NoError(t, logDB.Model(&model.Log{}).Where("type = ?", model.LogTypeManage).Count(&manageLogs).Error)
	audits := map[string]int64{}
	for _, action := range []string{
		"user.quota_add", "user.quota_subtract", "user.credit_repayment",
		"user.credit_disposal", "user.credit_reversal_review", "user.credit_backfill",
	} {
		audits[action] = t004bActionCount(t, logDB, action)
	}
	var snapshots int64
	require.NoError(t, logDB.Model(&model.CreditLogSnapshot{}).Count(&snapshots).Error)
	var total *int64
	if user.TotalQuota != nil {
		v := *user.TotalQuota
		total = &v
	}
	return t016bSnapshot{
		Quota: user.Quota, TotalQuota: total, Rows: rows, Options: optMap,
		ManageLogs: manageLogs, Audits: audits, LogSnapshots: snapshots,
	}
}

func t016bDataID(r t004bResult) int {
	data, ok := r.body["data"].(map[string]interface{})
	if !ok {
		return 0
	}
	v, _ := data["id"].(float64)
	return int(v)
}

func t016bCountRows(t *testing.T, db *gorm.DB, userId int) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Model(&model.CreditRecord{}).Where("user_id = ?", userId).Count(&n).Error)
	return n
}

func t016bCountType(t *testing.T, db *gorm.DB, userId, recordType int) int64 {
	t.Helper()
	var n int64
	require.NoError(t, db.Model(&model.CreditRecord{}).Where("user_id = ? AND type = ?", userId, recordType).Count(&n).Error)
	return n
}

func t016bApplied(t *testing.T, db *gorm.DB, userId int, businessNo string) float64 {
	t.Helper()
	var row model.CreditRecord
	require.NoError(t, db.Where("user_id = ? AND type = ? AND business_no = ?", userId, model.CreditRecordTypeRepayment, businessNo).First(&row).Error)
	require.NotNil(t, row.AppliedAmount, "回款行必须记录 applied_amount")
	return *row.AppliedAmount
}

func t016bAsCall(fn func() t004bResult) func() t011bResult {
	return func() t011bResult {
		r := fn()
		return t011bResult{status: r.status, body: r.body}
	}
}

// t016bPermissionEngine 构建最小真实中间件链：identity 中间件注入 id/role（unauth 时不注入），
// 组内挂真实 RequirePermission（与 router/api-router.go 一致）。
func t016bPermissionEngine(uid, role int, withIdentity bool) *gin.Engine {
	gin.SetMode(gin.TestMode)
	e := gin.New()
	group := e.Group("/api/credit_stats")
	if withIdentity {
		group.Use(func(c *gin.Context) {
			c.Set("id", uid)
			c.Set("role", role)
			c.Set("username", fmt.Sprintf("t016b-op-%d", uid))
		})
	}
	group.POST("/repayment", middleware.RequirePermission(authz.CreditStatsRepaymentEdit), CreateCreditRepayment)
	group.POST("/disposal", middleware.RequirePermission(authz.CreditStatsRepaymentEdit), CreateCreditDisposal)
	group.POST("/backfill", middleware.RequirePermission(authz.CreditStatsRepaymentEdit), CreateCreditBackfill)
	group.POST("/confirmation/freeze", middleware.RequirePermission(authz.CreditStatsConfirmationEdit), FreezeCreditConfirmation)
	return e
}

func t016bPermPost(e *gin.Engine, path, body string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	e.ServeHTTP(w, req)
	return w
}

// ============================================================================
// A. 冻结态 / 非法状态（零写入）
// ============================================================================

// 【TC T016-01】credit_v4_enabled 缺失（未初始化=冻结）：四写入口全 403 CREDIT_CONFIRMATION_FROZEN 零写入；
// 占位插入随事务回滚不残留；随后 freeze→confirm→enable 仍可正常启用。
func TestT016BFrozenMissingOptionRejectsFourEntries(t *testing.T) {
	db, logDB := t016bSetup(t)
	t004bUsePriceOne(t)
	u := t004bSeedUser(t, db, "t016b-u1", "t16bU001", 1000000)
	t016bSeedCreditRound(t, db, u.Id, 1, 100)
	t016bSeedRepayment(t, db, u.Id, 60, 10, 1, "T016B-SRC-1")

	before := t016bTakeSnapshot(t, db, logDB, u.Id)
	for _, call := range t016bFourWriteBodies(u.Id, "T016B-SRC-1", "FRZ1") {
		r := t016bCallFour(call.name, call.body)
		t016bRequireFrozen(t, r)
	}
	assert.Equal(t, before, t016bTakeSnapshot(t, db, logDB, u.Id), "冻结拒绝必须零写入")
	var optCount int64
	require.NoError(t, db.Model(&model.Option{}).
		Where("key IN ?", []string{"credit_v4_enabled", "credit_v4_disputed_user_ids", "credit_fill_version"}).
		Count(&optCount).Error)
	assert.Zero(t, optCount, "拒绝路径不得残留 Option 行（占位须随事务回滚）")

	// 拒绝后完整 freeze→confirm→enable 流程仍可走通
	f := t011bFreeze()
	require.Equal(t, http.StatusOK, f.status, "freeze 应成功: %v", f.body)
	require.True(t, f.success())
	version := t011bVersionJSON(t, f)
	require.Equal(t, http.StatusOK, t011bConfirm(version, fmt.Sprintf("[%d]", u.Id)).status, "confirm 应成功")
	require.Equal(t, http.StatusOK, t011bEnable().status, "enable 应成功")
	enabled, _ := t011bOption(t, db, "credit_v4_enabled")
	assert.Equal(t, "true", enabled)
	r := t004bCallManage(t004bAddBody(u.Id, 10))
	require.True(t, r.success(), "启用后授信 add 应放行: %v", r.body)
}

// 【TC T016-02】credit_v4_enabled="false"/"" 同 T016-01；非授信（充值/赠送）add/subtract 与 GET 读接口全部放行。
func TestT016BExplicitFalseAndEmptyRejectNonCreditWritesAndReads(t *testing.T) {
	for _, tc := range []struct{ name, value string }{
		{"false", "false"},
		{"empty", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, logDB := t016bSetup(t)
			t004bUsePriceOne(t)
			t016bSetOption(t, db, "credit_v4_enabled", tc.value)
			u := t004bSeedUser(t, db, "t016b-u2-"+tc.name, "t16b2"+tc.name, 1000000)
			t016bSeedCreditRound(t, db, u.Id, 1, 100)
			t016bSeedRepayment(t, db, u.Id, 60, 10, 1, "T016B-SRC-2-"+tc.name)

			before := t016bTakeSnapshot(t, db, logDB, u.Id)
			for _, call := range t016bFourWriteBodies(u.Id, "T016B-SRC-2-"+tc.name, "FRZ2"+tc.name) {
				t016bRequireFrozen(t, t016bCallFour(call.name, call.body))
			}
			assert.Equal(t, before, t016bTakeSnapshot(t, db, logDB, u.Id), "冻结拒绝必须零写入")
			enabled, _ := t011bOption(t, db, "credit_v4_enabled")
			assert.Equal(t, tc.value, enabled, "拒绝路径不得改写 credit_v4_enabled")

			// 非授信额度调整不受冻结影响（充值/赠送 add + subtract）
			for _, quotaType := range []string{"充值", "赠送"} {
				addBody := fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"add","quota_type":%q,"recharge_amount":10,"ratio":1}`, u.Id, quotaType)
				r := t004bCallManage(addBody)
				require.Equal(t, http.StatusOK, r.status, "%s add 应放行: %v", quotaType, r.body)
				require.True(t, r.success(), "%s add 应成功: %v", quotaType, r.body)
				subBody := fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":%q,"recharge_amount":10,"value":10}`, u.Id, quotaType)
				r = t004bCallManage(subBody)
				require.Equal(t, http.StatusOK, r.status, "%s subtract 应放行: %v", quotaType, r.body)
				require.True(t, r.success(), "%s subtract 应成功: %v", quotaType, r.body)
			}

			// GET 读接口全部放行
			for _, path := range t016bReadPaths(u.Id) {
				r := t016bCallGet(path)
				require.Equal(t, http.StatusOK, r.status, "GET %s 应 200: %v", path, r.body)
				require.True(t, r.success(), "GET %s 应 success:true: %v", path, r.body)
			}
		})
	}
}

// 【TC T016-03】非法状态值 / 损坏 Option：失败关闭（不得 success:true），零写入；修复后可正常放行。
func TestT016BInvalidStateAndCorruptOptionsFailClosed(t *testing.T) {
	cases := []struct {
		name    string
		options map[string]string
	}{
		{"garbage_enabled", map[string]string{"credit_v4_enabled": "garbage"}},
		{"uppercase_TRUE_enabled", map[string]string{"credit_v4_enabled": "TRUE"}},
		{"corrupt_version_and_disputed", map[string]string{
			"credit_v4_enabled": "false", "credit_fill_version": "{bad", "credit_v4_disputed_user_ids": "not-json",
		}},
		{"corrupt_disputed_with_enabled", map[string]string{
			"credit_v4_enabled": "true", "credit_v4_disputed_user_ids": `[1,"x"]`,
		}},
		{"disputed_not_array", map[string]string{
			"credit_v4_enabled": "true", "credit_v4_disputed_user_ids": "123",
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db, logDB := t016bSetup(t)
			t004bUsePriceOne(t)
			for k, v := range tc.options {
				t016bSetOption(t, db, k, v)
			}
			u := t004bSeedUser(t, db, "t016b-u3-"+tc.name, "t16b3"+tc.name, 1000000)
			t016bSeedCreditRound(t, db, u.Id, 1, 100)
			t016bSeedRepayment(t, db, u.Id, 60, 10, 1, "T016B-SRC-3-"+tc.name)

			before := t016bTakeSnapshot(t, db, logDB, u.Id)
			for _, call := range t016bFourWriteBodies(u.Id, "T016B-SRC-3-"+tc.name, "BAD"+tc.name) {
				r := t016bCallFour(call.name, call.body)
				assert.False(t, r.success(), "损坏/非法状态不得放行 %s: status=%d body=%v", call.name, r.status, r.body)
			}
			assert.Equal(t, before, t016bTakeSnapshot(t, db, logDB, u.Id), "失败关闭必须零写入")

			// 修复 Option 后可正常执行
			t016bEnableOptions(t, db, "[]")
			r := t004bCallManage(t004bAddBody(u.Id, 10))
			require.True(t, r.success(), "修复状态后授信 add 应放行: %v", r.body)
		})
	}
}

// 【TC T016-04】判定顺序：冻结 403 优先于业务轮次校验；冻结期重放既有成功单据一律 403 且跳过事务外
// creditBusinessRetry 幂等回查（Q-B3）；参数 400 优先于冻结 403（Q-B4）；启用后同单同额 200 幂等。
func TestT016BFrozenBeatsBusinessAndIdempotentReplayRejected(t *testing.T) {
	db, logDB := t016bSetup(t)
	t004bUsePriceOne(t)
	uA := t004bSeedUser(t, db, "t016b-u4a", "t16b4a", 1000000) // 无当前轮
	uB := t004bSeedUser(t, db, "t016b-u4b", "t16b4b", 1000000)
	t016bSeedCreditRound(t, db, uB.Id, 1, 100)
	r1 := t016bSeedRepayment(t, db, uB.Id, 40, 40, 1, "T016B-R1")
	d1 := t016bSeedDisposal(t, db, uB.Id, r1.Id, 10, 1, "T016B-D1")
	t016bSetOption(t, db, "credit_v4_enabled", "false")

	// ① 冻结期 A 新回款 → 403 冻结（不得返回 CREDIT_NO_ACTIVE_ROUND）
	t016bRequireFrozen(t, t016bCallRepaymentBody(t016bRepaymentBody(uA.Id, 10, "T016B-A1")))

	before := t016bTakeSnapshot(t, db, logDB, uB.Id)
	// ② B 新回款
	t016bRequireFrozen(t, t016bCallRepaymentBody(t016bRepaymentBody(uB.Id, 10, "T016B-B1")))
	// ③④ 冻结期重放既有回款 R1 / 处置 D1：Q-B3=一律 403，不得走事务外幂等回查变 200
	t016bRequireFrozen(t, t016bCallRepaymentBody(t016bRepaymentBody(uB.Id, 40, "T016B-R1")))
	t016bRequireFrozen(t, t016bCallDisposal(t016bDisposalBody(uB.Id, "T016B-R1", "T016B-D1", 10)))
	assert.Equal(t, before, t016bTakeSnapshot(t, db, logDB, uB.Id), "冻结期拒绝/重放不得产生任何写入")

	// 参数 400 优先于冻结 403（Q-B4）
	r := t016bCallRepaymentBody(`{"user_id":0,"amount":10,"business_no":"X"}`)
	assert.Equal(t, http.StatusBadRequest, r.status, "非法参数应 400 优先: %v", r.body)
	r = t016bCallDisposal(`{"user_id":0,"amount":10}`)
	assert.Equal(t, http.StatusBadRequest, r.status, "非法处置参数应 400 优先: %v", r.body)
	r = t004bCallManage(fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":0,"ratio":1}`, uB.Id))
	assert.Equal(t, http.StatusBadRequest, r.status, "非法授信参数应 400 优先于冻结 403: %v", r.body)

	// ⑤ 启用后同单同额重放 → 200 既有 id（幂等），不新增写入；异额 409
	t016bEnableOptions(t, db, "[]")
	afterEnable := t016bTakeSnapshot(t, db, logDB, uB.Id)
	rr := t016bCallRepaymentBody(t016bRepaymentBody(uB.Id, 40, "T016B-R1"))
	require.Equal(t, http.StatusOK, rr.status, "启用后幂等重放应 200: %v", rr.body)
	require.True(t, rr.success())
	assert.Equal(t, r1.Id, t016bDataID(rr), "幂等重放应返回既有回款 id")
	rd := t016bCallDisposal(t016bDisposalBody(uB.Id, "T016B-R1", "T016B-D1", 10))
	require.Equal(t, http.StatusOK, rd.status, "启用后处置幂等重放应 200: %v", rd.body)
	require.True(t, rd.success())
	assert.Equal(t, d1.Id, t016bDataID(rd), "幂等重放应返回既有处置 id")
	assert.Equal(t, afterEnable, t016bTakeSnapshot(t, db, logDB, uB.Id), "幂等重放不得新增写入")
	rc := t016bCallRepaymentBody(t016bRepaymentBody(uB.Id, 41, "T016B-R1"))
	assert.Equal(t, http.StatusConflict, rc.status, "同单异额应 409: %v", rc.body)
	assert.Equal(t, "CREDIT_BIZNO_CONFLICT", rc.code())
}

// 【TC T016-05】启用后四写入口放行：T-003/T-004 既有行为无回归（走真实 freeze→confirm→enable）。
func TestT016BEnabledRestoresT003AndT004Behavior(t *testing.T) {
	db, _ := t016bSetup(t)
	t004bUsePriceOne(t)
	u := t004bSeedUser(t, db, "t016b-u5", "t16b5a", 1000000)
	t016bSeedCreditRound(t, db, u.Id, 0, 100)

	f := t011bFreeze()
	require.Equal(t, http.StatusOK, f.status, "freeze 应成功: %v", f.body)
	require.True(t, f.success())
	version := t011bVersionJSON(t, f)
	confirm := t011bConfirm(version, fmt.Sprintf("[%d]", u.Id))
	require.Equal(t, http.StatusOK, confirm.status, "confirm 应成功: %v", confirm.body)
	require.Equal(t, http.StatusOK, t011bEnable().status, "enable 应成功")
	enabled, _ := t011bOption(t, db, "credit_v4_enabled")
	require.Equal(t, "true", enabled)
	require.Equal(t, int64(1), t016bCountRows(t, db, u.Id), "回填不应新增流水")
	assert.Equal(t, 1, t004bCreditRows(t, db, u.Id)[0].CycleNo, "确认后 cycle0 回填为 cycle1")

	// 回款：部分 60 → applied=60；再 40 → 结清写 type=3
	r := t004bCallRepayment(u.Id, 60, "T016B-E-R1")
	require.True(t, r.success(), "回款 60 应成功: %v", r.body)
	assert.InDelta(t, 60.0, t016bApplied(t, db, u.Id, "T016B-E-R1"), 1e-9)
	r = t004bCallRepayment(u.Id, 40, "T016B-E-R2")
	require.True(t, r.success(), "回款 40 应结清: %v", r.body)
	assert.Equal(t, int64(1), t016bCountType(t, db, u.Id, model.CreditRecordTypeSettle), "结清应写 1 条 type=3")

	// 结清后 add 30 → 开轮 2
	r = t004bCallManage(t004bAddBody(u.Id, 30))
	require.True(t, r.success(), "结清后授信 add 应开轮 2: %v", r.body)
	assert.Contains(t, t011bCycles(t, db, u.Id), 2)

	// subtract 部分 10 成功；再超限 21 → 400 CREDIT_REVERSAL_EXCEED 零写
	r = t004bCallManage(t016bReversalBody(u.Id, 10))
	require.True(t, r.success(), "sub 10 应成功: %v", r.body)
	rowsBefore := t016bCountRows(t, db, u.Id)
	r = t004bCallManage(t016bReversalBody(u.Id, 21))
	assert.Equal(t, http.StatusBadRequest, r.status, "超限冲回应 400: %v", r.body)
	assert.Equal(t, "CREDIT_REVERSAL_EXCEED", r.code(), "body=%v", r.body)
	assert.Equal(t, rowsBefore, t016bCountRows(t, db, u.Id), "超限拒绝零写")

	// 处置：用户 2 源单实收 120/applied 100 → 处置 20 成功；再 1 → 400 CREDIT_DISPOSAL_EXCEED
	u2 := t004bSeedUser(t, db, "t016b-u5b", "t16b5b", 1000000)
	t016bSeedCreditRound(t, db, u2.Id, 1, 100)
	t016bSeedRepayment(t, db, u2.Id, 120, 100, 1, "T016B-E-SRC")
	r = t016bCallDisposal(t016bDisposalBody(u2.Id, "T016B-E-SRC", "T016B-E-D1", 20))
	require.True(t, r.success(), "处置 20 应成功: %v", r.body)
	r = t016bCallDisposal(t016bDisposalBody(u2.Id, "T016B-E-SRC", "T016B-E-D2", 1))
	assert.Equal(t, http.StatusBadRequest, r.status, "超剩余处置应 400: %v", r.body)
	assert.Equal(t, "CREDIT_DISPOSAL_EXCEED", r.code(), "body=%v", r.body)

	// 业务写不得改写 Option 状态
	enabled, _ = t011bOption(t, db, "credit_v4_enabled")
	assert.Equal(t, "true", enabled, "业务写不得改写 credit_v4_enabled")
	disputed, _ := t011bOption(t, db, "credit_v4_disputed_user_ids")
	assert.Equal(t, "[]", disputed)
}

// ============================================================================
// B. 争议隔离
// ============================================================================

// 【TC T016-06】freeze 生成的争议用户四写入口 403（同码 + 「该客户历史待核对」）零写入；
// 非争议用户四入口放行；争议清单与 U_D 的 cycle0 行数不变。
func TestT016BDisputedUserRejectedWithHintOthersPass(t *testing.T) {
	db, logDB := t016bSetup(t)
	t004bUsePriceOne(t)

	// U_D：cycle0 先授信 100 → 回款 150（running=-50）→ 再授信 100（crossed=true，未结清 50）→ 争议
	uD := t004bSeedUser(t, db, "t016b-u6d", "t16b6d", 1000000)
	t016bSeedCreditRound(t, db, uD.Id, 0, 100)
	t016bSeedRepayment(t, db, uD.Id, 150, 0, 0, "T016B-6D-OLD-R")
	t016bSeedCreditRound(t, db, uD.Id, 0, 100)
	uN := t004bSeedUser(t, db, "t016b-u6n", "t16b6n", 1000000)
	t016bSeedCreditRound(t, db, uN.Id, 0, 100)

	f := t011bFreeze()
	require.Equal(t, http.StatusOK, f.status, "freeze 应成功: %v", f.body)
	version := t011bVersionJSON(t, f)
	confirm := t011bConfirm(version, fmt.Sprintf("[%d]", uN.Id))
	require.Equal(t, http.StatusOK, confirm.status, "确认非争议用户应成功: %v", confirm.body)
	require.Equal(t, http.StatusOK, t011bEnable().status, "enable 应成功")
	disputed, _ := t011bOption(t, db, "credit_v4_disputed_user_ids")
	require.Equal(t, fmt.Sprintf("[%d]", uD.Id), disputed, "freeze 应把 U_D 写入争议清单（跨过零线且仍有未结清）")

	// U_D 补正轮 + 处置源单，验证四入口均被争议门禁拦截
	t016bSeedCreditRound(t, db, uD.Id, 1, 100)
	t016bSeedRepayment(t, db, uD.Id, 60, 10, 1, "T016B-6D-SRC")
	beforeD := t016bTakeSnapshot(t, db, logDB, uD.Id)
	for _, call := range t016bFourWriteBodies(uD.Id, "T016B-6D-SRC", "DIS") {
		r := t016bCallFour(call.name, call.body)
		require.Equal(t, http.StatusForbidden, r.status, "争议用户 %s 应 403: %v", call.name, r.body)
		assert.False(t, r.success())
		assert.Equal(t, "CREDIT_CONFIRMATION_FROZEN", r.code(), "争议同码 Q-B1 %s: %v", call.name, r.body)
		assert.Contains(t, r.message(), "该客户历史待核对", "争议提示 %s: %v", call.name, r.body)
	}
	assert.Equal(t, beforeD, t016bTakeSnapshot(t, db, logDB, uD.Id), "争议拒绝必须零写入")
	disputedAfter, _ := t011bOption(t, db, "credit_v4_disputed_user_ids")
	assert.Equal(t, disputed, disputedAfter, "争议清单不得被写入口改写")

	// 非争议 U_N：四入口全部放行（确认后已有 cycle1 100；补源单供处置）
	t016bSeedCreditRound(t, db, uN.Id, 1, 100)
	t016bSeedRepayment(t, db, uN.Id, 60, 10, 1, "T016B-6N-SRC")
	for _, call := range t016bFourWriteBodies(uN.Id, "T016B-6N-SRC", "OK") {
		r := t016bCallFour(call.name, call.body)
		require.True(t, r.success(), "非争议用户 %s 应放行: %v", call.name, r.body)
	}
	enabled, _ := t011bOption(t, db, "credit_v4_enabled")
	assert.Equal(t, "true", enabled)
}

// 【TC T016-07】争议清单边界：空 / 未知 id / 重复 id；刷新清单后实时生效（无需重启/清缓存）。
func TestT016BDisputedListBoundariesAndRefresh(t *testing.T) {
	db, _ := t016bSetup(t)
	t004bUsePriceOne(t)
	u1 := t004bSeedUser(t, db, "t016b-u7a", "t16b7a", 1000000)
	u2 := t004bSeedUser(t, db, "t016b-u7b", "t16b7b", 1000000)
	t016bSeedCreditRound(t, db, u1.Id, 1, 100)
	t016bSeedCreditRound(t, db, u2.Id, 1, 100)

	// A. 空清单：普通用户放行
	t016bEnableOptions(t, db, "[]")
	r := t004bCallRepayment(u1.Id, 10, "T016B-7-A")
	require.True(t, r.success(), "空争议清单应放行: %v", r.body)

	// B. 未知/边界 id 不误拒普通用户
	t016bEnableOptions(t, db, "[0,-1,999999]")
	r = t004bCallRepayment(u1.Id, 10, "T016B-7-B")
	require.True(t, r.success(), "未知 id 不应误拒: %v", r.body)

	// C. 重复 id：命中即拒
	t016bEnableOptions(t, db, fmt.Sprintf("[%d,%d]", u1.Id, u1.Id))
	t016bRequireFrozen(t, t004bCallRepayment(u1.Id, 10, "T016B-7-C"))

	// D. 刷新清单（等价重新 freeze 写入最新清单）：U1 恢复可写、U2 命中被拒
	t016bEnableOptions(t, db, fmt.Sprintf("[%d]", u2.Id))
	r = t004bCallRepayment(u1.Id, 10, "T016B-7-D")
	require.True(t, r.success(), "刷新后非命中 U1 应恢复可写: %v", r.body)
	rr := t004bCallRepayment(u2.Id, 10, "T016B-7-E")
	require.Equal(t, http.StatusForbidden, rr.status, "刷新后 U2 应被拒: %v", rr.body)
	assert.Contains(t, rr.message(), "该客户历史待核对")

	// E. 清空清单后 U2 恢复
	t016bEnableOptions(t, db, "[]")
	r = t004bCallRepayment(u2.Id, 10, "T016B-7-F")
	require.True(t, r.success(), "清空清单后 U2 应恢复可写: %v", r.body)
}

// ============================================================================
// C. 并发 / 锁竞争（SQLite 文件库多连接）
// ============================================================================

// 【TC T016-08】freeze 与写入口并发（Option 行锁）：
// A) 未启用（冻结态）re-freeze 刷新快照 × 写入口：写 403 零写，快照只含既有行；
// B) 已启用下 freeze 尝试 × 写入口（轮换 add/repayment/subtract/disposal，6 轮）：按契约 §5
//
//	已启用后再次 freeze=409 CREDIT_CONFIRMATION_ENABLED、零状态改写；写 200 落 1 行；
//	enabled 保持 true、credit_fill_version 不变；全程无 500 / database is locked。
func TestT016BFreezeRacesCreditWritesSnapshotConsistent(t *testing.T) {

	t.Run("refreeze_while_disabled_blocks_write_and_snapshot_has_no_new_row", func(t *testing.T) {
		db, _ := t016bSetup(t)
		t004bUsePriceOne(t)
		u := t004bSeedUser(t, db, "t016b-u8a", "t16b8a", 1000000)
		t016bSeedCreditRound(t, db, u.Id, 1, 100)
		t016bSeedRepayment(t, db, u.Id, 60, 10, 1, "T016B-SRC8A")
		t016bSetOption(t, db, "credit_v4_enabled", "false")
		preCount := t016bCountRows(t, db, u.Id)

		results := t011bRunConcurrently(
			func() t011bResult { return t011bFreeze() },
			t016bAsCall(func() t004bResult { return t004bCallManage(t004bAddBody(u.Id, 10)) }),
		)
		freezeRes, writeRes := results[0], results[1]
		require.Equal(t, http.StatusOK, freezeRes.status, "未启用时 freeze 应成功: %v", freezeRes.body)
		t016bRequireFrozen(t, t004bResult{status: writeRes.status, body: writeRes.body})
		assert.Equal(t, preCount, t016bCountRows(t, db, u.Id), "冻结态写不得落行")
		var snap struct {
			Count int64 `json:"count"`
			MaxID int   `json:"max_id"`
		}
		require.NoError(t, json.Unmarshal([]byte(t011bVersionJSON(t, freezeRes)), &snap))
		assert.Equal(t, preCount, snap.Count, "冻结态快照只能包含既有行")
		enabled, _ := t011bOption(t, db, "credit_v4_enabled")
		assert.Equal(t, "false", enabled)
	})

	writes := []struct {
		name string
		body func(u int, src string, round int) string
	}{
		{"add", func(u int, _ string, _ int) string { return t004bAddBody(u, 10) }},
		{"repayment", func(u int, _ string, round int) string {
			return t016bRepaymentBody(u, 10, fmt.Sprintf("T016B-RACE-R%d", round))
		}},
		{"subtract", func(u int, _ string, _ int) string { return t016bReversalBody(u, 5) }},
		{"disposal", func(u int, src string, round int) string {
			return t016bDisposalBody(u, src, fmt.Sprintf("T016B-RACE-D%d", round), 10)
		}},
	}
	outcomes := map[string]int{}
	for round := 0; round < 6; round++ {
		w := writes[round%len(writes)]
		t.Run(fmt.Sprintf("enabled_freeze_attempt_vs_%s_round_%d", w.name, round), func(t *testing.T) {
			db, _ := t016bSetup(t)
			t004bUsePriceOne(t)
			u := t004bSeedUser(t, db, fmt.Sprintf("t016b-u8-%d", round), fmt.Sprintf("t16b8r%d", round), 1000000)
			t016bSeedCreditRound(t, db, u.Id, 1, 100)
			src := fmt.Sprintf("T016B-SRC8-%d", round)
			t016bSeedRepayment(t, db, u.Id, 60, 10, 1, src)
			t016bEnableOptions(t, db, "[]")
			body := w.body(u.Id, src, round)
			preCount := t016bCountRows(t, db, u.Id)
			preVersion, _ := t011bOption(t, db, "credit_fill_version")

			results := t011bRunConcurrently(
				func() t011bResult { return t011bFreeze() },
				t016bAsCall(func() t004bResult { return t016bCallFour(w.name, body) }),
			)
			freezeRes, writeRes := results[0], results[1]

			// 契约 §5：已启用后再次 freeze 必须 409 CREDIT_CONFIRMATION_ENABLED，绝不静默回写 false
			require.Equal(t, http.StatusConflict, freezeRes.status, "已启用后 freeze 应 409: %v", freezeRes.body)
			assert.Equal(t, "CREDIT_CONFIRMATION_ENABLED", freezeRes.code(), "freeze body=%v", freezeRes.body)
			enabled, _ := t011bOption(t, db, "credit_v4_enabled")
			assert.Equal(t, "true", enabled, "并发 freeze 尝试不得把 enabled 写回 false")
			versionAfter, _ := t011bOption(t, db, "credit_fill_version")
			assert.Equal(t, preVersion, versionAfter, "409 freeze 不得改写快照版本")

			// 写入口应成功且恰新增 1 行（add/repayment/subtract/disposal 各 1 行）
			require.Equal(t, http.StatusOK, writeRes.status, "写入口应成功: %v", writeRes.body)
			require.True(t, writeRes.success(), "写入口应 success:true: %v", writeRes.body)
			assert.Equal(t, preCount+1, t016bCountRows(t, db, u.Id), "写入口应恰新增 1 行")
			outcomes["write_ok_freeze_409"]++
		})
	}
	t.Logf("并发结局统计: %v", outcomes)
}

// 【TC T016-09】冻结期并发写（5 入口混合）+ confirm 串行化：写全部 403 零写、confirm 200；
// enable 200 后同一批写重发全部 200 且数据守恒；最终 enabled=true。
func TestT016BConcurrentWritesDuringFreezeConfirmEnable(t *testing.T) {
	db, _ := t016bSetup(t)
	t004bUsePriceOne(t)
	users := make([]*model.User, 5)
	for i := range users {
		users[i] = t004bSeedUser(t, db, fmt.Sprintf("t016b-u9-%d", i), fmt.Sprintf("t16b9u%d", i), 1000000)
		t016bSeedCreditRound(t, db, users[i].Id, 1, 100)
		t016bSeedRepayment(t, db, users[i].Id, 60, 10, 1, fmt.Sprintf("T016B-SRC9-%d", i))
	}
	f := t011bFreeze()
	require.Equal(t, http.StatusOK, f.status, "freeze 应成功: %v", f.body)
	version := t011bVersionJSON(t, f)

	// 5 个写入口：add / repayment / disposal / subtract / add
	calls := []t016bWriteCall{
		{"add", t004bAddBody(users[0].Id, 10)},
		{"repayment", t016bRepaymentBody(users[1].Id, 10, "T016B-9-PAY")},
		{"disposal", t016bDisposalBody(users[2].Id, "T016B-SRC9-2", "T016B-9-DSP", 10)},
		{"subtract", t016bReversalBody(users[3].Id, 10)},
		{"add", t004bAddBody(users[4].Id, 10)},
	}
	beforeCounts := make([]int64, len(users))
	for i, u := range users {
		beforeCounts[i] = t016bCountRows(t, db, u.Id)
	}

	fns := make([]func() t011bResult, 0, len(calls)+1)
	fns = append(fns, func() t011bResult { return t011bConfirm(version, fmt.Sprintf("[%d]", users[0].Id)) })
	for _, call := range calls {
		call := call
		fns = append(fns, t016bAsCall(func() t004bResult { return t016bCallFour(call.name, call.body) }))
	}
	results := t011bRunConcurrently(fns...)

	require.Equal(t, http.StatusOK, results[0].status, "冻结期 confirm 应成功: %v", results[0].body)
	for i, call := range calls {
		r := t004bResult{status: results[i+1].status, body: results[i+1].body}
		require.Equal(t, http.StatusForbidden, r.status, "冻结期 %s 应 403: %v", call.name, r.body)
		assert.Equal(t, "CREDIT_CONFIRMATION_FROZEN", r.code(), "冻结期 %s 码: %v", call.name, r.body)
	}
	for i, u := range users {
		assert.Equal(t, beforeCounts[i], t016bCountRows(t, db, u.Id), "冻结期并发写不得落行 user=%d", u.Id)
	}
	enabled, _ := t011bOption(t, db, "credit_v4_enabled")
	assert.Equal(t, "false", enabled, "confirm 后尚未 enable 应仍为冻结")

	require.Equal(t, http.StatusOK, t011bEnable().status, "enable 应成功")
	enabled, _ = t011bOption(t, db, "credit_v4_enabled")
	require.Equal(t, "true", enabled)

	// 同一批写请求重发：全部 200 且每个用户恰 +1 行
	for i, call := range calls {
		r := t016bCallFour(call.name, call.body)
		require.True(t, r.success(), "启用后 %s 重发应成功: %v", call.name, r.body)
		idx := i
		if i == 4 {
			idx = 4
		}
		assert.Equal(t, beforeCounts[idx]+1, t016bCountRows(t, db, users[idx].Id), "启用后 %s 应恰 +1 行", call.name)
	}
	// 数据守恒抽查：U1 回款 10 applied=10（not settled）；U2 处置 10 唯一；U4 冲回 10 负流水
	assert.InDelta(t, 10.0, t016bApplied(t, db, users[1].Id, "T016B-9-PAY"), 1e-9)
	assert.Equal(t, int64(1), t016bCountType(t, db, users[2].Id, model.CreditRecordTypeDisposal))
	assert.Equal(t, int64(0), t016bCountType(t, db, users[1].Id, model.CreditRecordTypeSettle), "回款 10 不应结清")
}

// 【TC T016-10】启用后并发写不丢失（每笔多一次 Option 行锁读取/占位）：复用 T-003B/T-004B 断言。
func TestT016BEnabledConcurrentWritesNoLostUpdate(t *testing.T) {
	t.Run("concurrent_repayments_settle_once", func(t *testing.T) {
		for i := 0; i < 3; i++ {
			t.Run(fmt.Sprintf("iter_%d", i), func(t *testing.T) {
				db, logDB := t016bSetup(t)
				t004bUsePriceOne(t)
				u := t004bSeedUser(t, db, fmt.Sprintf("t016b-u10a-%d", i), fmt.Sprintf("t16b10a%d", i), 1000000)
				t016bSeedCreditRound(t, db, u.Id, 1, 100)
				t016bEnableOptions(t, db, "[]")
				results := t011bRunConcurrently(
					t016bAsCall(func() t004bResult { return t004bCallRepayment(u.Id, 60, fmt.Sprintf("T016B-10A-%d", i)) }),
					t016bAsCall(func() t004bResult { return t004bCallRepayment(u.Id, 60, fmt.Sprintf("T016B-10B-%d", i)) }),
				)
				for _, r := range results {
					require.Equal(t, http.StatusOK, r.status, "并发回款应 200: %v", r.body)
					require.True(t, r.success(), "并发回款应成功: %v", r.body)
				}
				rows := t004bCreditRows(t, db, u.Id)
				var applied []float64
				settles := 0
				for _, row := range rows {
					switch row.Type {
					case model.CreditRecordTypeRepayment:
						require.NotNil(t, row.AppliedAmount)
						applied = append(applied, *row.AppliedAmount)
					case model.CreditRecordTypeSettle:
						settles++
					}
				}
				require.Len(t, applied, 2)
				sum := applied[0] + applied[1]
				assert.InDelta(t, 100.0, sum, 1e-9, "两笔合计核销恰为 100（不丢更新/不超额）")
				assert.ElementsMatch(t, []float64{40, 60}, []float64{applied[0], applied[1]}, "applied 应为 {40,60}")
				assert.Equal(t, 1, settles, "恰 1 条结清")
				assert.Equal(t, int64(2), t004bActionCount(t, logDB, "user.credit_repayment"), "两笔成功各 1 条审计")
				enabled, _ := t011bOption(t, db, "credit_v4_enabled")
				assert.Equal(t, "true", enabled, "并发写不得改写 enabled")
			})
		}
	})

	t.Run("concurrent_repayment_and_reversal_never_exceed", func(t *testing.T) {
		for i := 0; i < 3; i++ {
			t.Run(fmt.Sprintf("iter_%d", i), func(t *testing.T) {
				db, _ := t016bSetup(t)
				t004bUsePriceOne(t)
				u := t004bSeedUser(t, db, fmt.Sprintf("t016b-u10b-%d", i), fmt.Sprintf("t16b10b%d", i), 100000000)
				t016bSeedCreditRound(t, db, u.Id, 1, 100)
				t016bEnableOptions(t, db, "[]")
				results := t011bRunConcurrently(
					t016bAsCall(func() t004bResult { return t004bCallRepayment(u.Id, 70, fmt.Sprintf("T016B-10-RP-%d", i)) }),
					t016bAsCall(func() t004bResult { return t004bCallManage(t016bReversalBody(u.Id, 70)) }),
				)
				rp := t004bResult{status: results[0].status, body: results[0].body}
				rv := t004bResult{status: results[1].status, body: results[1].body}
				require.Equal(t, http.StatusOK, rp.status, "回款总能找到未结清轮（冲回 70 后仍余 30）: %v", rp.body)
				require.True(t, rp.success(), "回款应成功: %v", rp.body)

				rows := t004bCreditRows(t, db, u.Id)
				var creditSum, appliedSum, reversalSum float64
				reversals, settles, repayments := 0, 0, 0
				for _, row := range rows {
					switch row.Type {
					case model.CreditRecordTypeCredit:
						creditSum += row.Amount
						if row.Amount < 0 {
							reversals++
							reversalSum += row.Amount
						}
					case model.CreditRecordTypeRepayment:
						repayments++
						require.NotNil(t, row.AppliedAmount)
						assert.GreaterOrEqual(t, *row.AppliedAmount, 0.0)
						assert.LessOrEqual(t, *row.AppliedAmount, row.Amount+1e-9)
						appliedSum += *row.AppliedAmount
					case model.CreditRecordTypeSettle:
						settles++
					}
				}
				outstanding := creditSum - appliedSum
				assert.GreaterOrEqual(t, outstanding, -1e-9, "未结清不得为负")
				assert.Equal(t, 1, repayments, "并发下回款只落 1 行")
				var userRow model.User
				require.NoError(t, db.First(&userRow, u.Id).Error)
				if rv.success() {
					assert.Equal(t, http.StatusOK, rv.status)
					assert.Equal(t, 1, reversals)
					assert.InDelta(t, -70.0, reversalSum, 1e-9)
					assert.InDelta(t, 30.0, appliedSum, 1e-9, "回款 70 只能核销冲回后的剩余 30")
					assert.InDelta(t, 0.0, outstanding, 1e-9)
					assert.Equal(t, 1, settles, "核销至 0 必须同事务写 1 条结清")
					assert.Equal(t, 100000000-t004bAuthorityValue(70), userRow.Quota, "仅成功的 70 冲回扣减权威额度")
				} else {
					assert.Equal(t, http.StatusBadRequest, rv.status, "reversal=%v", rv.body)
					assert.Equal(t, "CREDIT_REVERSAL_EXCEED", rv.code(), "reversal=%v", rv.body)
					assert.Zero(t, reversals)
					assert.InDelta(t, 70.0, appliedSum, 1e-9)
					assert.InDelta(t, 30.0, outstanding, 1e-9)
					assert.Zero(t, settles, "未结清仍为 30 不应结清")
					assert.Equal(t, 100000000, userRow.Quota, "拒绝的冲回不得扣减额度")
				}
				enabled, _ := t011bOption(t, db, "credit_v4_enabled")
				assert.Equal(t, "true", enabled)
			})
		}
	})
}

// 【TC T016-11】状态读取在事务内且重试重读：
// ① 冻结态写 403 → 不重启直接 enable → 同一请求体 200（无陈旧状态/无包级缓存）；
// ② 另一连接持写锁 5.6s：启用态授信 add 首轮 BEGIN IMMEDIATE 超时后重试重读状态成功，仅落 1 行，
//
//	结束后 busy_timeout 恢复（由 RunCreditTransaction defer 保证）、无重复写入。
func TestT016BStateReadInsideTransactionAndRereadOnRetry(t *testing.T) {
	mainDB, _ := t016bSetup(t)
	t004bUsePriceOne(t)
	u := t004bSeedUser(t, mainDB, "t016b-u11", "t16b11", 1000000)
	t016bSeedCreditRound(t, mainDB, u.Id, 1, 100)
	body := t004bAddBody(u.Id, 10)

	// ① 冻结态 403 → 启用后同请求 200
	t016bRequireFrozen(t, t004bCallManage(body))
	t016bEnableOptions(t, mainDB, "[]")
	r := t004bCallManage(body)
	require.True(t, r.success(), "启用后同一请求应放行（状态须实时读取）: %v", r.body)
	preRows := t016bCountRows(t, mainDB, u.Id)

	// ② 外部连接持写锁 5.6s（> busy_timeout 5000ms），验证重试重读状态且仅落 1 行
	sqlDB, err := mainDB.DB()
	require.NoError(t, err)
	ctx := context.Background()
	conn, err := sqlDB.Conn(ctx)
	require.NoError(t, err)
	_, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE")
	require.NoError(t, err, "测试连接应能拿到 SQLite 写锁")
	release := make(chan struct{})
	go func() {
		time.Sleep(5600 * time.Millisecond)
		_, _ = conn.ExecContext(ctx, "ROLLBACK")
		_ = conn.Close()
		close(release)
	}()
	retryBody := t004bAddBody(u.Id, 20)
	r = t004bCallManage(retryBody)
	<-release
	require.True(t, r.success(), "busy 重试后应成功（重读当前启用态）: %v", r.body)
	assert.Equal(t, preRows+1, t016bCountRows(t, mainDB, u.Id), "重试只应落 1 行，不得重复写入")
	enabled, _ := t011bOption(t, mainDB, "credit_v4_enabled")
	assert.Equal(t, "true", enabled)
}

// ============================================================================
// D. 回滚注入与副作用边界
// ============================================================================

// 【TC T016-12】enabled=true 写入口中途失败整事务回滚（SQLite 触发器注入 5 类）：
// ① add 授信流水失败；② subtract 流水失败；③ 回款 type=2 失败；④ 回款结清 type=3 失败；
// ⑤ 处置 type=4 失败 → 非 success、额度/流水零残留、无成功审计、enabled 保持 true；移除故障重试成功。
func TestT016BEnabledRollbackInjectionZeroResidue(t *testing.T) {

	t.Run("add_credit_record_insert_fails", func(t *testing.T) {
		db, logDB := t016bSetup(t)
		t004bUsePriceOne(t)
		u := t004bSeedUser(t, db, "t016b-u12a", "t16b12a", 1000000)
		t016bEnableOptions(t, db, "[]")
		before := t016bTakeSnapshot(t, db, logDB, u.Id)
		require.NoError(t, db.Exec(`CREATE TRIGGER t016b_fail_add BEFORE INSERT ON credit_records
			WHEN NEW.user_id = `+fmt.Sprint(u.Id)+` AND NEW.type = 1 AND NEW.amount > 0
			BEGIN SELECT RAISE(ABORT, 'injected add credit insert failure'); END`).Error)
		r := t004bCallManage(t004bAddBody(u.Id, 10))
		assert.False(t, r.success(), "注入失败后不得 success:true: %v", r.body)
		assert.Equal(t, before, t016bTakeSnapshot(t, db, logDB, u.Id), "add 失败整事务回滚零残留")
		enabled, _ := t011bOption(t, db, "credit_v4_enabled")
		assert.Equal(t, "true", enabled)
		require.NoError(t, db.Exec(`DROP TRIGGER t016b_fail_add`).Error)
		r = t004bCallManage(t004bAddBody(u.Id, 10))
		require.True(t, r.success(), "移除故障后重试应成功: %v", r.body)
	})
	t.Run("subtract_credit_record_insert_fails", func(t *testing.T) {
		db, logDB := t016bSetup(t)
		t004bUsePriceOne(t)
		u := t004bSeedUser(t, db, "t016b-u12b", "t16b12b", 1000000)
		t016bSeedCreditRound(t, db, u.Id, 1, 100)
		t016bEnableOptions(t, db, "[]")
		before := t016bTakeSnapshot(t, db, logDB, u.Id)
		require.NoError(t, db.Exec(`CREATE TRIGGER t016b_fail_sub BEFORE INSERT ON credit_records
			WHEN NEW.user_id = `+fmt.Sprint(u.Id)+` AND NEW.type = 1 AND NEW.amount < 0
			BEGIN SELECT RAISE(ABORT, 'injected subtract credit insert failure'); END`).Error)
		r := t004bCallManage(t016bReversalBody(u.Id, 10))
		assert.False(t, r.success(), "注入失败后不得 success:true: %v", r.body)
		assert.Equal(t, before, t016bTakeSnapshot(t, db, logDB, u.Id), "subtract 失败整事务回滚零残留")
		require.NoError(t, db.Exec(`DROP TRIGGER t016b_fail_sub`).Error)
		r = t004bCallManage(t016bReversalBody(u.Id, 10))
		require.True(t, r.success(), "移除故障后重试应成功: %v", r.body)
	})
	t.Run("repayment_insert_fails", func(t *testing.T) {
		db, logDB := t016bSetup(t)
		t004bUsePriceOne(t)
		u := t004bSeedUser(t, db, "t016b-u12c", "t16b12c", 1000000)
		t016bSeedCreditRound(t, db, u.Id, 1, 100)
		t016bEnableOptions(t, db, "[]")
		before := t016bTakeSnapshot(t, db, logDB, u.Id)
		require.NoError(t, db.Exec(`CREATE TRIGGER t016b_fail_repay BEFORE INSERT ON credit_records
			WHEN NEW.user_id = `+fmt.Sprint(u.Id)+` AND NEW.type = 2
			BEGIN SELECT RAISE(ABORT, 'injected repayment insert failure'); END`).Error)
		r := t004bCallRepayment(u.Id, 30, "T016B-12-R1")
		assert.False(t, r.success(), "注入失败后不得 success:true: %v", r.body)
		assert.Equal(t, before, t016bTakeSnapshot(t, db, logDB, u.Id), "回款失败整事务回滚零残留")
		require.NoError(t, db.Exec(`DROP TRIGGER t016b_fail_repay`).Error)
		r = t004bCallRepayment(u.Id, 30, "T016B-12-R1")
		require.True(t, r.success(), "移除故障后重试应成功: %v", r.body)
		assert.InDelta(t, 30.0, t016bApplied(t, db, u.Id, "T016B-12-R1"), 1e-9)
	})
	t.Run("repayment_settle_insert_fails", func(t *testing.T) {
		db, logDB := t016bSetup(t)
		t004bUsePriceOne(t)
		u := t004bSeedUser(t, db, "t016b-u12d", "t16b12d", 1000000)
		t016bSeedCreditRound(t, db, u.Id, 1, 100)
		t016bEnableOptions(t, db, "[]")
		before := t016bTakeSnapshot(t, db, logDB, u.Id)
		require.NoError(t, db.Exec(`CREATE TRIGGER t016b_fail_settle BEFORE INSERT ON credit_records
			WHEN NEW.user_id = `+fmt.Sprint(u.Id)+` AND NEW.type = 3
			BEGIN SELECT RAISE(ABORT, 'injected settle insert failure'); END`).Error)
		r := t004bCallRepayment(u.Id, 100, "T016B-12-R2")
		assert.False(t, r.success(), "结清插入失败不得 success:true: %v", r.body)
		assert.Equal(t, before, t016bTakeSnapshot(t, db, logDB, u.Id), "结清失败必须连同回款行整体回滚")
		require.NoError(t, db.Exec(`DROP TRIGGER t016b_fail_settle`).Error)
		r = t004bCallRepayment(u.Id, 100, "T016B-12-R2")
		require.True(t, r.success(), "移除故障后重试应成功: %v", r.body)
		assert.Equal(t, int64(1), t016bCountType(t, db, u.Id, model.CreditRecordTypeSettle))
	})
	t.Run("disposal_insert_fails", func(t *testing.T) {
		db, logDB := t016bSetup(t)
		t004bUsePriceOne(t)
		u := t004bSeedUser(t, db, "t016b-u12e", "t16b12e", 1000000)
		t016bSeedCreditRound(t, db, u.Id, 1, 100)
		t016bSeedRepayment(t, db, u.Id, 60, 10, 1, "T016B-12-SRC")
		t016bEnableOptions(t, db, "[]")
		before := t016bTakeSnapshot(t, db, logDB, u.Id)
		require.NoError(t, db.Exec(`CREATE TRIGGER t016b_fail_dispose BEFORE INSERT ON credit_records
			WHEN NEW.user_id = `+fmt.Sprint(u.Id)+` AND NEW.type = 4
			BEGIN SELECT RAISE(ABORT, 'injected disposal insert failure'); END`).Error)
		r := t016bCallDisposal(t016bDisposalBody(u.Id, "T016B-12-SRC", "T016B-12-D1", 10))
		assert.False(t, r.success(), "注入失败后不得 success:true: %v", r.body)
		assert.Equal(t, before, t016bTakeSnapshot(t, db, logDB, u.Id), "处置失败零残留")
		require.NoError(t, db.Exec(`DROP TRIGGER t016b_fail_dispose`).Error)
		r = t016bCallDisposal(t016bDisposalBody(u.Id, "T016B-12-SRC", "T016B-12-D1", 10))
		require.True(t, r.success(), "移除故障后重试应成功: %v", r.body)
	})
}

// 【TC T016-13】冻结/争议拒绝路径零副作用：逐项对比额度/流水全行/Option 三行/审计计数/管理日志/侧表行数，
// 均须严格相等；不得写 user.credit_reversal_review 待核审计。
func TestT016BRejectPathsZeroSideEffects(t *testing.T) {
	for _, state := range []struct {
		name      string
		setupFunc func(t *testing.T, db *gorm.DB, userId int)
	}{
		{"frozen", func(t *testing.T, db *gorm.DB, _ int) {
			t016bSetOption(t, db, "credit_v4_enabled", "false")
		}},
		{"disputed", func(t *testing.T, db *gorm.DB, userId int) {
			t016bEnableOptions(t, db, fmt.Sprintf("[%d]", userId))
		}},
	} {
		t.Run(state.name, func(t *testing.T) {
			db, logDB := t016bSetup(t)
			t004bUsePriceOne(t)
			u := t004bSeedUser(t, db, "t016b-u13-"+state.name, "t16b13"+state.name, 1000000)
			t016bSeedCreditRound(t, db, u.Id, 1, 100)
			t016bSeedRepayment(t, db, u.Id, 60, 10, 1, "T016B-SRC13-"+state.name)
			state.setupFunc(t, db, u.Id)

			before := t016bTakeSnapshot(t, db, logDB, u.Id)
			for _, call := range t016bFourWriteBodies(u.Id, "T016B-SRC13-"+state.name, "ZERO"+state.name) {
				r := t016bCallFour(call.name, call.body)
				require.Equal(t, http.StatusForbidden, r.status, "%s 应 403: %v", call.name, r.body)
				require.Equal(t, "CREDIT_CONFIRMATION_FROZEN", r.code(), "%s 码: %v", call.name, r.body)
			}
			after := t016bTakeSnapshot(t, db, logDB, u.Id)
			assert.Equal(t, before, after, "%s 拒绝路径必须零副作用", state.name)
			assert.Zero(t, after.Audits["user.credit_reversal_review"], "拒绝路径不得写待核审计")
			assert.Zero(t, after.Audits["user.credit_repayment"])
			assert.Zero(t, after.Audits["user.credit_disposal"])
			assert.Equal(t, before.ManageLogs, after.ManageLogs, "拒绝路径不得写管理额度日志")
		})
	}
}

// 【TC T016-14】只读接口 / 非授信写 / backfill：
// 冻结态 GET 全 200、充值/赠送写 200；backfill 纳入冻结检查（Q-B2）：冻结期 403 零写、参数 400 优先；
// 启用 + 争议用户 backfill 403 同提示；启用 + 非争议 backfill 200 且落 occurredAt=当日 12:00 的历史行。
func TestT016BReadsNonCreditAndBackfill(t *testing.T) {
	db, logDB := t016bSetup(t)
	t004bUsePriceOne(t)
	u := t004bSeedUser(t, db, "t016b-u14", "t16b14", 1000000)
	t016bSeedCreditRound(t, db, u.Id, 1, 100)
	t016bSetOption(t, db, "credit_v4_enabled", "false")

	// 冻结态 GET 放行
	for _, path := range t016bReadPaths(u.Id) {
		r := t016bCallGet(path)
		require.Equal(t, http.StatusOK, r.status, "冻结态 GET %s 应 200: %v", path, r.body)
		require.True(t, r.success(), "冻结态 GET %s 应 success:true: %v", path, r.body)
	}
	// 冻结态非授信写放行
	r := t004bCallManage(fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"add","quota_type":"赠送","recharge_amount":10,"ratio":1}`, u.Id))
	require.True(t, r.success(), "冻结态赠送 add 应放行: %v", r.body)

	// backfill：冻结期一律 403 CREDIT_CONFIRMATION_FROZEN 零写入（Q-B2）
	before := t016bTakeSnapshot(t, db, logDB, u.Id)
	t016bRequireFrozen(t, t016bCallBackfill(t016bBackfillBody(u.Id, model.CreditRecordTypeCredit, 10, "2026-12-01")))
	t016bRequireFrozen(t, t016bCallBackfill(t016bBackfillBody(u.Id, model.CreditRecordTypeRepayment, 5, "2026-12-01")))
	assert.Equal(t, before, t016bTakeSnapshot(t, db, logDB, u.Id), "冻结期 backfill 拒绝零写入")
	// 参数 400 优先于冻结 403
	bad := t016bCallBackfill(t016bBackfillBody(u.Id, 99, 10, "2026-12-01"))
	assert.Equal(t, http.StatusBadRequest, bad.status, "非法 backfill 参数应 400 优先: %v", bad.body)

	// 启用 + 争议用户：backfill 403 同提示零写入
	t016bEnableOptions(t, db, fmt.Sprintf("[%d]", u.Id))
	disputedBefore := t016bTakeSnapshot(t, db, logDB, u.Id)
	rd := t016bCallBackfill(t016bBackfillBody(u.Id, model.CreditRecordTypeCredit, 10, "2026-12-01"))
	require.Equal(t, http.StatusForbidden, rd.status, "争议用户 backfill 应 403: %v", rd.body)
	assert.Equal(t, "CREDIT_CONFIRMATION_FROZEN", rd.code())
	assert.Contains(t, rd.message(), "该客户历史待核对")
	assert.Equal(t, disputedBefore, t016bTakeSnapshot(t, db, logDB, u.Id), "争议 backfill 拒绝零写入")

	// 启用 + 非争议：backfill 200，落 cycle0 历史行（occurred_at 当日 12:00）
	t016bEnableOptions(t, db, "[]")
	rb := t016bCallBackfill(t016bBackfillBody(u.Id, model.CreditRecordTypeCredit, 10, "2026-12-01"))
	require.Equal(t, http.StatusOK, rb.status, "启用后非争议 backfill 应 200: %v", rb.body)
	require.True(t, rb.success())
	var row model.CreditRecord
	require.NoError(t, db.Where("user_id = ? AND type = ? AND amount = ?", u.Id, model.CreditRecordTypeCredit, 10).First(&row).Error)
	assert.Equal(t, 0, row.CycleNo, "backfill 历史行 cycle_no 应为 0")
	assert.Equal(t, int64(1), t004bActionCount(t, logDB, "user.credit_backfill"), "成功 backfill 应写 1 条审计")
}

// ============================================================================
// E. 范围 / 权限 / 兼容
// ============================================================================

// 【TC T016-15】路由与权限不变：真实中间件链（RequirePermission）下
// 未登录 401、普通用户 403、显式关闭 repayment_edit 的管理员 403；
// 有 repayment_edit 的管理员进入 handler（冻结态返回业务 403 + code，而非中间件裸 403）；
// 显式 confirmation_edit 管理员 freeze 200；GET confirmation 不受影响。
func TestT016BRoutesAndPermissionUnchanged(t *testing.T) {
	db, _ := t016bSetup(t)
	require.NoError(t, db.AutoMigrate(&model.CasbinRule{}, &model.AuthzRole{}))
	prevMaster := common.IsMasterNode
	common.IsMasterNode = true
	t.Cleanup(func() { common.IsMasterNode = prevMaster })
	require.NoError(t, authz.Init(db))
	t016bSetOption(t, db, "credit_v4_enabled", "false")

	// 未登录：AdminAuth 401（真实挂载链）
	unauth := gin.New()
	unauth.GET("/api/credit_stats/confirmation", middleware.AdminAuth(), GetCreditConfirmation)
	unauth.POST("/api/credit_stats/repayment", middleware.AdminAuth(), CreateCreditRepayment)
	unauth.POST("/api/credit_stats/disposal", middleware.AdminAuth(), CreateCreditDisposal)
	unauth.POST("/api/credit_stats/backfill", middleware.AdminAuth(), CreateCreditBackfill)
	for _, call := range []struct{ method, path string }{
		{http.MethodGet, "/api/credit_stats/confirmation"},
		{http.MethodPost, "/api/credit_stats/repayment"},
		{http.MethodPost, "/api/credit_stats/disposal"},
		{http.MethodPost, "/api/credit_stats/backfill"},
	} {
		w := httptest.NewRecorder()
		var req *http.Request
		if call.method == http.MethodGet {
			req = httptest.NewRequest(call.method, call.path, nil)
		} else {
			req = httptest.NewRequest(call.method, call.path, strings.NewReader("{}"))
		}
		unauth.ServeHTTP(w, req)
		assert.Equal(t, http.StatusUnauthorized, w.Code, "未登录 %s %s 应 401", call.method, call.path)
	}

	// 普通用户：四写路由中间件 403
	normal := t016bPermissionEngine(5, common.RoleCommonUser, true)
	for _, path := range []string{"/api/credit_stats/repayment", "/api/credit_stats/disposal", "/api/credit_stats/backfill", "/api/credit_stats/confirmation/freeze"} {
		assert.Equal(t, http.StatusForbidden, t016bPermPost(normal, path, "{}").Code, "普通用户 %s 应 403", path)
	}

	// 显式关闭 repayment_edit 的管理员：三写路由 403；confirmation_edit 默认 nil 亦 403
	require.NoError(t, authz.SetUserPermissions(6, authz.PermissionsMap{
		authz.ResourceCreditStats: {authz.ActionRead: true, authz.ActionRepaymentEdit: false},
	}))
	noPermAdmin := t016bPermissionEngine(6, common.RoleAdminUser, true)
	for _, path := range []string{"/api/credit_stats/repayment", "/api/credit_stats/disposal", "/api/credit_stats/backfill", "/api/credit_stats/confirmation/freeze"} {
		assert.Equal(t, http.StatusForbidden, t016bPermPost(noPermAdmin, path, "{}").Code, "无 repayment_edit 管理员 %s 应 403", path)
	}

	// 有 repayment_edit 的管理员：通过中间件进入 handler；冻结态返回业务 403 + code（与中间件 403 区分）
	// 注意：RunCreditTransaction 会先锁用户行，须用已存在用户才能到达冻结门禁。
	u15 := t004bSeedUser(t, db, "t016b-u15", "t16b15", 1000000)
	t016bSeedCreditRound(t, db, u15.Id, 1, 100)
	require.NoError(t, authz.SetUserPermissions(7, authz.PermissionsMap{
		authz.ResourceCreditStats: {authz.ActionRead: true, authz.ActionRepaymentEdit: true},
	}))
	repaymentAdmin := t016bPermissionEngine(7, common.RoleAdminUser, true)
	w := t016bPermPost(repaymentAdmin, "/api/credit_stats/repayment", t016bRepaymentBody(u15.Id, 10, "T016B-15-PAY"))
	assert.Equal(t, http.StatusForbidden, w.Code, "冻结态应业务 403: %s", w.Body.String())
	var resp map[string]interface{}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	assert.Equal(t, "CREDIT_CONFIRMATION_FROZEN", resp["code"], "必须带业务码（证明进入 handler 而非中间件 403）: %s", w.Body.String())

	// 显式 confirmation_edit 管理员：freeze 200（已启用？此处未启用，应成功）
	require.NoError(t, authz.SetUserPermissions(8, authz.PermissionsMap{
		authz.ResourceCreditStats: {authz.ActionCreditStatsConfirmationEdit: true},
	}))
	granted := t016bPermissionEngine(8, common.RoleAdminUser, true)
	w = t016bPermPost(granted, "/api/credit_stats/confirmation/freeze", "{}")
	require.Equal(t, http.StatusOK, w.Code, "显式授权管理员 freeze 应放行: %s", w.Body.String())

	// GET confirmation：AdminAuth 后任意管理员可读（这里用身份中间件验证 handler 本身）
	require.True(t, t016bCallGet("/api/credit_stats/confirmation").success(), "GET confirmation 不受冻结/权限改动影响")
}

// t016bFuncBody 截取 Go 源文件中指定签名的函数体（到下一个顶层 func 前），用于静态断言。
func t016bFuncBody(t *testing.T, src, signature string) string {
	t.Helper()
	start := strings.Index(src, signature)
	require.GreaterOrEqual(t, start, 0, "源码缺少函数 %s", signature)
	rest := src[start+len(signature):]
	if end := strings.Index(rest, "\nfunc "); end >= 0 {
		return rest[:end]
	}
	return rest
}

// 【TC T016-16】范围与静态质量（技术负责人 12:20 裁定=行为口径，不要求 CreditConfirmationState 字面出现在两文件）：
//   - ① 五写入口均经共享门禁 helper requireCreditWriteEnabled；helper 内复用 CreditConfirmationState
//     （model/credit_tx.go 内对其开关行 lockForUpdate）并返回冻结/争议 403 CREDIT_CONFIRMATION_FROZEN + 争议提示；
//   - ② 门禁调用位于业务查询/写入之前（含失败后幂等回查 creditBusinessRetryAfterGuard 重新过门禁），无绕开路径；
//   - ③ 两文件不得直接解析 Option 字面量（credit_v4_enabled / credit_v4_disputed_user_ids / credit_fill_version）；
//   - 文件范围（仅 user.go / credit_stats.go）、gofmt、git diff --check、包编译由 Review-T016 执行并留证。
func TestT016BScopeAndStaticQuality(t *testing.T) {
	userSrc, err := os.ReadFile("user.go")
	require.NoError(t, err, "读取 controller/user.go 失败")
	statsSrc, err := os.ReadFile("credit_stats.go")
	require.NoError(t, err, "读取 controller/credit_stats.go 失败")
	txSrc, err := os.ReadFile(filepath.Join("..", "model", "credit_tx.go"))
	require.NoError(t, err, "读取 model/credit_tx.go 失败")
	userText, statsText, txText := string(userSrc), string(statsSrc), string(txSrc)

	// ① 门禁 helper 内部复用 CreditConfirmationState（行锁由 CreditConfirmationState 内 lockForUpdate 保证）
	helperBody := t016bFuncBody(t, statsText, "func requireCreditWriteEnabled(tx *gorm.DB, userId int) error {")
	assert.Contains(t, helperBody, "model.CreditConfirmationState(tx)", "门禁 helper 必须复用 CreditConfirmationState")
	assert.Contains(t, helperBody, "CREDIT_CONFIRMATION_FROZEN", "冻结/争议必须返回 403 CREDIT_CONFIRMATION_FROZEN")
	assert.Contains(t, helperBody, "该客户历史待核对", "争议命中 message 应含「该客户历史待核对」")
	assert.Contains(t, txText, "func CreditConfirmationState(tx *gorm.DB)", "model 必须提供 CreditConfirmationState")
	assert.Contains(t, txText, "lockForUpdate(base)", "CreditConfirmationState 必须对 credit_v4_enabled 行加锁")

	// ② 五写入口均调用门禁 helper，且 helper 调用先于轮次读取/任何写入（无绕开路径）
	changeBody := t016bFuncBody(t, userText, "func changeUserCreditQuota(userId, quotaDelta int, amount float64, targetQuota int, operatorId int, remark string) (beforeQuota, cycleNo, appliedDelta int, appliedAmount float64, err error) {")
	guard := strings.Index(changeBody, "requireCreditWriteEnabled(tx, userId)")
	require.GreaterOrEqual(t, guard, 0, "授信 add/subtract（changeUserCreditQuota）必须调用门禁 helper")
	assert.Less(t, guard, strings.Index(changeBody, "GetCreditRoundInTx(tx, userId)"), "门禁必须先于轮次读取")
	assert.Less(t, guard, strings.Index(changeBody, "CreateCreditRecordInTx(tx"), "门禁必须先于授信流水写入")
	assert.Less(t, guard, strings.Index(changeBody, "tx.Model(&model.User{})"), "门禁必须先于额度写入")
	manageBody := t016bFuncBody(t, userText, "func ManageUser(c *gin.Context) {")
	assert.Equal(t, 2, strings.Count(manageBody, "changeUserCreditQuota(user.Id"), "授信 add 与 subtract 两个分支都必须走 changeUserCreditQuota 门禁路径")

	for _, sig := range []string{
		"func CreateCreditRepayment(c *gin.Context) {",
		"func CreateCreditDisposal(c *gin.Context) {",
		"func CreateCreditBackfill(c *gin.Context) {",
	} {
		body := t016bFuncBody(t, statsText, sig)
		g := strings.Index(body, "requireCreditWriteEnabled(tx, req.UserId)")
		require.GreaterOrEqual(t, g, 0, "%s 必须调用门禁 helper", sig)
		for _, write := range []string{"tx.Create(record)", "tx.Create(&model.CreditRecord{", "CreateCreditRecordInTx(tx"} {
			if w := strings.Index(body, write); w >= 0 {
				assert.Less(t, g, w, "%s 门禁必须先于写入 %s", sig, write)
			}
		}
	}
	retryBody := t016bFuncBody(t, statsText, "func creditBusinessRetryAfterGuard(userId, recordType int, businessNo string, amount float64, parentId int) (*model.CreditRecord, error) {")
	assert.Contains(t, retryBody, "requireCreditWriteEnabled(tx, userId)", "失败后幂等回查必须在新事务重新过门禁")

	// ③ 两文件不得直接解析 Option 字面量（状态读取唯一入口 CreditConfirmationState）
	for _, literal := range []string{`"credit_v4_enabled"`, `"credit_v4_disputed_user_ids"`, `"credit_fill_version"`} {
		assert.NotContains(t, userText, literal, "user.go 不得直接解析 Option 字面量 %s", literal)
		assert.NotContains(t, statsText, literal, "credit_stats.go 不得直接解析 Option 字面量 %s", literal)
	}
}
