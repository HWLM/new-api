// R-012 合并测试文件（测试A，2026-12-23）：由 credit_reversal_t004b_test.go + credit_reverse_ratio_fix_test.go + fix_f2_reversal_test.go 合并而来。
// 只合并未改断言语义；生产代码零改动。
package controller

import (
	"encoding/json"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

// ===== 来自 credit_reversal_t004b_test.go =====
// 测试B T-004 边界 / 并发验收用例（owner：测试B，2026-12-17）。
//
// 被测：controller/user.go —— changeUserCreditQuota / ManageUser add_quota（授信 add/subtract）
// 契约依据：D:\test\契约-授信.md §4（add_quota subtract 冲回上限）、§5（CREDIT_REVERSAL_EXCEED /
// CREDIT_NO_ACTIVE_ROUND / CREDIT_ROUND_SETTLED）、§7（用户已裁定 A：上限=该轮未结清、超限整笔拒绝零副作用、
// 并发以事务内重算未结清为准）。
// 覆盖：REV-01 等额允许并结清 / 部分+余额累计；REV-02 超 0.000001 起各档整笔拒绝零副作用（额度/流水/日志/审计）；
// 无当前轮 403 零写；并轮/开轮边界（未结清=0 无结清事件属异常历史）；回款与冲回并发不越限。
// 只写测试：不改生产、不改开发A/开发B/测试A 文件、不 commit/push。
//
// 修订记录（2026-12-22 R-003 ①）：type=1 授信种子行补 QuotaDelta（原授予额度，Price=1 下
// amount×QuotaPerUnit）；冲回由服务端按 Σquota_delta/Σamount 分摊，客户端 value 仅保留 >0 兼容门禁。
// 断言口径仍为金额权威：等额/部分/余额累计与额度扣减金额不变。

type t004bResult struct {
	status int
	body   map[string]interface{}
}

func (r t004bResult) success() bool {
	v, _ := r.body["success"].(bool)
	return v
}

func (r t004bResult) code() string {
	v, _ := r.body["code"].(string)
	return v
}

func (r t004bResult) message() string {
	v, _ := r.body["message"].(string)
	return v
}

func t004bParse(w *httptest.ResponseRecorder) t004bResult {
	resp := map[string]interface{}{}
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	return t004bResult{status: w.Code, body: resp}
}

func t004bReversalBody(userId int, creditAmount float64, quotaValue int) string {
	return fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":%v,"value":%d}`,
		userId, creditAmount, quotaValue)
}

func t004bAddBody(userId int, amount float64) string {
	return fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":%v,"ratio":1}`, userId, amount)
}

// t004bCallManage 直接调用 ManageUser（root 操作者），不在测试失败时调用 t.FailNow，可安全用于并发 goroutine。
func t004bCallManage(body string) t004bResult {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/user/manage", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("id", 9999)
	c.Set("role", common.RoleRootUser)
	c.Set("username", "root-operator")
	ManageUser(c)
	return t004bParse(recorder)
}

func t004bCallRepayment(userId int, amount float64, businessNo string) t004bResult {
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/credit_stats/repayment",
		strings.NewReader(fmt.Sprintf(`{"user_id":%d,"amount":%v,"business_no":%q}`, userId, amount, businessNo)))
	c.Request.Header.Set("Content-Type", "application/json")
	c.Set("id", 9999)
	c.Set("role", common.RoleRootUser)
	CreateCreditRepayment(c)
	return t004bParse(recorder)
}

// t004bActionCount 统计隔离日志库中包含指定审计 action 的管理日志数（RecordOperationAuditLog 的 other.op.action）。
func t004bActionCount(t *testing.T, logDB *gorm.DB, action string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, logDB.Model(&model.Log{}).
		Where("type = ? AND other LIKE ?", model.LogTypeManage, fmt.Sprintf(`%%"action":%q%%`, action)).
		Count(&n).Error)
	return n
}

func t004bCreditRows(t *testing.T, db *gorm.DB, userId int) []model.CreditRecord {
	t.Helper()
	var rows []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", userId).Order("id").Find(&rows).Error)
	return rows
}

func t004bUsePriceOne(t *testing.T) {
	t.Helper()
	prev := operation_setting.Price
	operation_setting.Price = 1
	t.Cleanup(func() { operation_setting.Price = prev })
}

// t004bAuthorityValue 授信 subtract 旧 payload 的 value 值：round(RechargeAmount / Price * QuotaPerUnit)。
// R-003 ①后服务端不再采信该值（只按原授予额度分摊）；本文件种子以 ratio=1、Price=1 授予，
// 故 value 与分摊结果数值一致，仅保留作兼容 payload 的 >0 门禁。
func t004bAuthorityValue(amount float64) int {
	return int(math.Round(amount / operation_setting.Price * float64(common.QuotaPerUnit)))
}

// t004bSeedUser 显式指定 AffCode，避免同用例多个用户时随机 4 位邀请码碰撞（users.aff_code 唯一索引）。
func t004bSeedUser(t *testing.T, db *gorm.DB, username, affCode string, quota int) *model.User {
	t.Helper()
	total := int64(quota)
	user := model.User{
		Username: username, AffCode: affCode, Password: "password", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1,
		Quota: quota, TotalQuota: &total,
	}
	require.NoError(t, db.Create(&user).Error)
	return &user
}

// REV-01：冲回金额恰等于未结清（40）→ 允许；额度扣减 + 负授信流水 + 同事务结清；之后同轮再冲回 1 分 → 403
// CREDIT_ROUND_SETTLED 零写，并写 credit_reversal_review 待核审计。
func TestT004BReversalEqualLimitSettlesThenSettledRejectedAudit(t *testing.T) {
	t004bUsePriceOne(t)
	db, logDB := t003bSetup(t)
	user := t004bSeedUser(t, db, "t004b-equal", "t4bE001", 100000000)
	applied := 40.0
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100, QuotaDelta: 50_000_000,
	}).Error)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeRepayment, CycleNo: 1, Amount: 40, AppliedAmount: &applied,
	}).Error)

	res := t004bCallManage(t004bReversalBody(user.Id, 60, t004bAuthorityValue(60)))
	require.Equal(t, http.StatusOK, res.status, "resp=%v", res.body)
	require.True(t, res.success(), "resp=%v", res.body)

	rows := t004bCreditRows(t, db, user.Id)
	require.Len(t, rows, 4, "授信 + 回款 + 冲回 + 结清")
	assert.Equal(t, model.CreditRecordTypeCredit, rows[2].Type)
	assert.InDelta(t, -60.0, rows[2].Amount, 1e-9, "冲回以负额授信流水登记")
	assert.EqualValues(t, -30_000_000, rows[2].QuotaDelta, "按原授予额度 60/100×50,000,000 分摊")
	assert.Equal(t, 1, rows[2].CycleNo)
	assert.Equal(t, model.CreditRecordTypeSettle, rows[3].Type, "等额冲回后未结清=0，必须同事务写结清事件")
	assert.Equal(t, 1, rows[3].CycleNo)
	require.NotNil(t, rows[3].SettleKey)
	assert.Equal(t, 1, *rows[3].SettleKey)

	var u model.User
	require.NoError(t, db.First(&u, user.Id).Error)
	assert.Equal(t, 100000000-t004bAuthorityValue(60), u.Quota, "额度按服务端权威 quota 值扣减")
	require.NotNil(t, u.TotalQuota)
	assert.EqualValues(t, 100000000-t004bAuthorityValue(60), *u.TotalQuota)
	assert.Equal(t, int64(1), t004bActionCount(t, logDB, "user.quota_subtract"), "成功冲回写 1 条额度审计")

	// 已结清轮再次冲回（1 分）→ 403 CREDIT_ROUND_SETTLED，零写 + 待核审计。
	rej := t004bCallManage(t004bReversalBody(user.Id, 0.01, t004bAuthorityValue(0.01)))
	assert.Equal(t, http.StatusForbidden, rej.status, "resp=%v", rej.body)
	assert.Equal(t, "CREDIT_ROUND_SETTLED", rej.code())
	assert.Contains(t, rej.message(), "已结清")

	afterRows := t004bCreditRows(t, db, user.Id)
	assert.Equal(t, rows, afterRows, "已结清轮拒绝冲回不得新增任何流水/结清事件")
	var uAfter model.User
	require.NoError(t, db.First(&uAfter, user.Id).Error)
	assert.Equal(t, u.Quota, uAfter.Quota, "拒绝不得扣减额度")
	assert.Equal(t, int64(1), t004bActionCount(t, logDB, "user.quota_subtract"), "拒绝不得写额度成功审计")

	var reviewLogs []model.Log
	require.NoError(t, logDB.Where("type = ? AND other LIKE ?", model.LogTypeManage,
		`%"action":"user.credit_reversal_review"%`).Find(&reviewLogs).Error)
	require.Len(t, reviewLogs, 1, "已结清轮冲回拒绝应写 1 条待核审计")
	assert.Contains(t, reviewLogs[0].Other, `"status":"pending_review"`)
	assert.Contains(t, reviewLogs[0].Other, `"reason":"CREDIT_ROUND_SETTLED"`)
	assert.Contains(t, reviewLogs[0].Other, `"cycle_no":1`)
}

// REV-02：未结清 40（100 授信、回款实收 80 核销 60），冲回 40.000001/40.01/40.1/41/50 均整笔拒绝 400
// CREDIT_REVERSAL_EXCEED，提示上限 40；1e9 档按 F-2 饱和换算上界写前拒绝（不落越限分支）且同样零副作用：
// 额度、流水（逐字段）、额度日志、结清事件、审计全部零副作用。
func TestT004BReversalExceedRejectsWholeZeroSideEffects(t *testing.T) {
	t004bUsePriceOne(t)
	for _, tc := range []struct {
		name     string
		amount   float64
		overflow bool
	}{
		{"over_by_0.000001", 40.000001, false},
		{"over_by_cent", 40.01, false},
		{"over_by_0.1", 40.1, false},
		{"over_by_1", 41, false},
		{"over_by_10", 50, false},
		{"over_by_1e9", 1e9, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db, logDB := t003bSetup(t)
			user := t004bSeedUser(t, db, "t004b-exceed", "t4bX001", 1000000)
			applied := 60.0
			require.NoError(t, db.Create(&model.CreditRecord{
				UserId: user.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100, QuotaDelta: 50_000_000,
			}).Error)
			require.NoError(t, db.Create(&model.CreditRecord{
				UserId: user.Id, Type: model.CreditRecordTypeRepayment, CycleNo: 1, Amount: 80, AppliedAmount: &applied,
			}).Error)
			before := t004bCreditRows(t, db, user.Id)
			var uBefore model.User
			require.NoError(t, db.First(&uBefore, user.Id).Error)

			res := t004bCallManage(t004bReversalBody(user.Id, tc.amount, t004bAuthorityValue(tc.amount)))
			if tc.overflow {
				assert.False(t, res.success(), "resp=%v", res.body)
				assert.True(t, res.status == http.StatusOK || res.status == http.StatusBadRequest, "resp=%v", res.body)
			} else {
				require.Equal(t, http.StatusBadRequest, res.status, "resp=%v", res.body)
				assert.Equal(t, "CREDIT_REVERSAL_EXCEED", res.code())
				assert.Contains(t, res.message(), "40", "错误提示应包含当前可冲回上限 40")
			}

			after := t004bCreditRows(t, db, user.Id)
			assert.Equal(t, before, after, "整笔拒绝：credit_records 不得新增负流水/结清，既有行逐字段不变")
			var uAfter model.User
			require.NoError(t, db.First(&uAfter, user.Id).Error)
			assert.Equal(t, uBefore.Quota, uAfter.Quota, "拒绝不得改额度")
			assert.Equal(t, uBefore.TotalQuota, uAfter.TotalQuota, "拒绝不得改累计额度")

			var quotaOpLogs int64
			require.NoError(t, logDB.Model(&model.Log{}).
				Where("type = ? AND operation_type = ?", model.LogTypeManage, model.OperationTypeQuota).
				Count(&quotaOpLogs).Error)
			assert.Zero(t, quotaOpLogs, "拒绝不得写额度变更流水日志")
			assert.Zero(t, t004bActionCount(t, logDB, "user.quota_subtract"), "拒绝不得写成功审计")
			assert.Zero(t, t004bActionCount(t, logDB, "user.credit_reversal_review"), "未结清轮超限拒绝不属已结清待核")
		})
	}
}

// REV-01/02 邻界：未结清 40 先冲回 25（部分成功、不结清）→ 余 15；再冲回 15.000001 拒绝零写；再冲回 15 恰等额结清。
func TestT004BReversalPartialThenRemainderSettles(t *testing.T) {
	t004bUsePriceOne(t)
	db, _ := t003bSetup(t)
	user := t004bSeedUser(t, db, "t004b-partial", "t4bP001", 100000000)
	applied := 60.0
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100, QuotaDelta: 50_000_000,
	}).Error)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeRepayment, CycleNo: 1, Amount: 80, AppliedAmount: &applied,
	}).Error)

	part := t004bCallManage(t004bReversalBody(user.Id, 25, t004bAuthorityValue(25)))
	require.Equal(t, http.StatusOK, part.status, "resp=%v", part.body)
	require.True(t, part.success())
	rows := t004bCreditRows(t, db, user.Id)
	require.Len(t, rows, 3, "授信 + 回款 + 部分冲回；未结清 15 不结清")
	assert.Equal(t, model.CreditRecordTypeCredit, rows[2].Type)
	assert.InDelta(t, -25.0, rows[2].Amount, 1e-9)
	assert.EqualValues(t, -12_500_000, rows[2].QuotaDelta, "部分冲回 25/100×50,000,000")

	over := t004bCallManage(t004bReversalBody(user.Id, 15.000001, t004bAuthorityValue(15.000001)))
	require.Equal(t, http.StatusBadRequest, over.status, "resp=%v", over.body)
	assert.Equal(t, "CREDIT_REVERSAL_EXCEED", over.code())
	assert.Len(t, t004bCreditRows(t, db, user.Id), 3, "拒绝不得新增行")

	rest := t004bCallManage(t004bReversalBody(user.Id, 15, t004bAuthorityValue(15)))
	require.Equal(t, http.StatusOK, rest.status, "resp=%v", rest.body)
	require.True(t, rest.success())
	rows = t004bCreditRows(t, db, user.Id)
	require.Len(t, rows, 5, "再冲回 15 后余 0 应同事务写结清事件")
	assert.EqualValues(t, -7_500_000, rows[3].QuotaDelta, "余款 15/100×50,000,000")
	assert.Equal(t, model.CreditRecordTypeSettle, rows[4].Type)

	var u model.User
	require.NoError(t, db.First(&u, user.Id).Error)
	assert.Equal(t, 100000000-t004bAuthorityValue(25)-t004bAuthorityValue(15), u.Quota)
}

// 状态边界：无任何授信轮冲回 → 403 CREDIT_NO_ACTIVE_ROUND 零写；首次授信开 cycle1、并轮保持 cycle1；
// 回款结清后新授信开 cycle2；异常历史（cycle1 未结清=0 但无结清事件）冲回 1 → 400 超限、新授信开 cycle2。
func TestT004BNoActiveRoundOpenMergeBoundaries(t *testing.T) {
	db, logDB := t003bSetup(t)
	t004bUsePriceOne(t)
	user := t004bSeedUser(t, db, "t004b-rounds", "t4bR001", 1000000)

	// 无当前轮：403 零写。
	none := t004bCallManage(t004bReversalBody(user.Id, 10, t004bAuthorityValue(10)))
	assert.Equal(t, http.StatusForbidden, none.status, "resp=%v", none.body)
	assert.Equal(t, "CREDIT_NO_ACTIVE_ROUND", none.code())
	assert.Empty(t, t004bCreditRows(t, db, user.Id), "无当前轮拒绝冲回不得写流水")
	var u model.User
	require.NoError(t, db.First(&u, user.Id).Error)
	assert.Equal(t, 1000000, u.Quota, "拒绝不得扣减额度")
	assert.Zero(t, t004bActionCount(t, logDB, "user.quota_subtract"))

	// 开轮 + 并轮：add 60 → cycle1；add 40 → 仍 cycle1（未结清未为 0）。
	add1 := t004bCallManage(t004bAddBody(user.Id, 60))
	require.Equal(t, http.StatusOK, add1.status, "resp=%v", add1.body)
	require.True(t, add1.success())
	add2 := t004bCallManage(t004bAddBody(user.Id, 40))
	require.Equal(t, http.StatusOK, add2.status, "resp=%v", add2.body)
	require.True(t, add2.success())
	rows := t004bCreditRows(t, db, user.Id)
	require.Len(t, rows, 2)
	assert.Equal(t, 1, rows[0].CycleNo)
	assert.Equal(t, 1, rows[1].CycleNo, "仍有未结清时授信应并入当前轮 cycle1")
	assert.InDelta(t, 60.0, rows[0].Amount, 1e-9)
	assert.InDelta(t, 40.0, rows[1].Amount, 1e-9)

	// 回款 100 结清 cycle1；之后新授信 10 必须开 cycle2。
	rp := t004bCallRepayment(user.Id, 100, "T004B-RP-SETTLE-C1")
	require.Equal(t, http.StatusOK, rp.status, "resp=%v", rp.body)
	require.True(t, rp.success())
	add3 := t004bCallManage(t004bAddBody(user.Id, 10))
	require.Equal(t, http.StatusOK, add3.status, "resp=%v", add3.body)
	require.True(t, add3.success())
	rows = t004bCreditRows(t, db, user.Id)
	last := rows[len(rows)-1]
	assert.Equal(t, 2, last.CycleNo, "已结清后新增授信应开新轮 cycle2")
	assert.InDelta(t, 10.0, last.Amount, 1e-9)

	// 异常历史边界：cycle1 授信 100 已核销 100 但无 type=3 结清事件（未结清=0 未标结清）。
	// 冲回 1 → 越过上限 0，整笔拒绝 400；新增授信 → 未结清≤0 视为开新轮 cycle2。
	u2 := t004bSeedUser(t, db, "t004b-zero-unsettled", "t4bR002", 1000000)
	applied100 := 100.0
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: u2.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100, QuotaDelta: 50_000_000,
	}).Error)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: u2.Id, Type: model.CreditRecordTypeRepayment, CycleNo: 1, Amount: 100, AppliedAmount: &applied100,
	}).Error)

	revZero := t004bCallManage(t004bReversalBody(u2.Id, 1, t004bAuthorityValue(1)))
	assert.Equal(t, http.StatusBadRequest, revZero.status, "resp=%v", revZero.body)
	assert.Equal(t, "CREDIT_REVERSAL_EXCEED", revZero.code())
	assert.Contains(t, revZero.message(), "0", "上限应为 0")
	assert.Len(t, t004bCreditRows(t, db, u2.Id), 2, "拒绝不得新增冲回行")

	addU2 := t004bCallManage(t004bAddBody(u2.Id, 20))
	require.Equal(t, http.StatusOK, addU2.status, "resp=%v", addU2.body)
	rowsU2 := t004bCreditRows(t, db, u2.Id)
	require.Len(t, rowsU2, 3)
	assert.Equal(t, 2, rowsU2[2].CycleNo, "未结清≤0 的轮次不接受并轮，新增授信应开 cycle2")
}

// REV-03：回款 70 与冲回 70 并发（未结清 100）。两种串行化结果均合法，但绝不能越限：
//
//	A) 冲回先：-70 入账 → 回款仅核销剩余 30 并同事务结清，超额 40 保留待处理；未结清=0；额度扣 70；
//	B) 回款先：核销 70 → 余 30，冲回 70 超限整笔拒绝 400 CREDIT_REVERSAL_EXCEED；无负流水；额度不变。
func TestT004BConcurrentRepaymentAndReversalNeverExceedLimit(t *testing.T) {
	for i := 0; i < 6; i++ {
		t.Run(fmt.Sprintf("iter_%d", i), func(t *testing.T) {
			t004bUsePriceOne(t)
			db, _ := t003bSetup(t)
			user := t004bSeedUser(t, db, fmt.Sprintf("t004b-conc-%d", i), fmt.Sprintf("t4bC%03d", i), 100000000)
			require.NoError(t, db.Create(&model.CreditRecord{
				UserId: user.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100, QuotaDelta: 50_000_000,
			}).Error)

			start := make(chan struct{})
			var wg sync.WaitGroup
			var rp, rv t004bResult
			wg.Add(2)
			go func() {
				defer wg.Done()
				<-start
				rp = t004bCallRepayment(user.Id, 70, fmt.Sprintf("T004B-RP-%d", i))
			}()
			go func() {
				defer wg.Done()
				<-start
				rv = t004bCallManage(t004bReversalBody(user.Id, 70, t004bAuthorityValue(70)))
			}()
			close(start)
			wg.Wait()

			require.Equal(t, http.StatusOK, rp.status, "回款应总能找到未结清轮（冲回 70 后仍余 30）: %v", rp.body)
			require.True(t, rp.success(), "回款应成功: %v", rp.body)

			rows := t004bCreditRows(t, db, user.Id)
			var creditSum, appliedSum, reversalSum float64
			reversals, settles, repayments := 0, 0, 0
			for _, r := range rows {
				switch r.Type {
				case model.CreditRecordTypeCredit:
					creditSum += r.Amount
					if r.Amount < 0 {
						reversals++
						reversalSum += r.Amount
					}
				case model.CreditRecordTypeRepayment:
					repayments++
					require.NotNil(t, r.AppliedAmount, "回款行必须记录 applied_amount")
					assert.GreaterOrEqual(t, *r.AppliedAmount, 0.0)
					assert.LessOrEqual(t, *r.AppliedAmount, r.Amount+1e-9, "核销额不得超过实收")
					appliedSum += *r.AppliedAmount
				case model.CreditRecordTypeSettle:
					settles++
					assert.Equal(t, 1, r.CycleNo)
					require.NotNil(t, r.SettleKey)
					assert.Equal(t, 1, *r.SettleKey)
				}
			}
			outstanding := creditSum - appliedSum
			assert.GreaterOrEqual(t, outstanding, -1e-9, "未结清不得为负（不得越限冲回或超额核销）")
			assert.Equal(t, 1, repayments, "并发下回款只应落 1 行")

			var u model.User
			require.NoError(t, db.First(&u, user.Id).Error)
			if rv.success() {
				// A) 冲回先成功：回款只能核销剩余 30 并结清，超额 40 留待处理。
				assert.Equal(t, http.StatusOK, rv.status)
				assert.Equal(t, 1, reversals)
				assert.InDelta(t, -70.0, reversalSum, 1e-9)
				assert.InDelta(t, 30.0, appliedSum, 1e-9, "回款 70 只能核销冲回后的剩余 30")
				assert.InDelta(t, 0.0, outstanding, 1e-9)
				assert.Equal(t, 1, settles, "核销至 0 必须同事务写 1 条结清事件")
				assert.Equal(t, 100000000-t004bAuthorityValue(70), u.Quota, "仅成功的 70 冲回扣减权威额度")
			} else {
				// B) 回款先成功：核销 70 后余 30，冲回 70 超限整笔拒绝。
				assert.Equal(t, http.StatusBadRequest, rv.status, "reversal=%v", rv.body)
				assert.Equal(t, "CREDIT_REVERSAL_EXCEED", rv.code(), "reversal=%v", rv.body)
				assert.Zero(t, reversals, "拒绝不得留下负授信流水")
				assert.InDelta(t, -0.0, reversalSum, 1e-9)
				assert.InDelta(t, 70.0, appliedSum, 1e-9)
				assert.InDelta(t, 30.0, outstanding, 1e-9)
				assert.Zero(t, settles, "未结清仍为 30 不应结清")
				assert.Equal(t, 100000000, u.Quota, "拒绝的冲回不得扣减额度")
			}
		})
	}
}

// ===== 来自 credit_reverse_ratio_fix_test.go =====
// T-028 后端红测先行（测试A，2026-12-21）：新增4项缺陷 #1 比例对称（后端侧）契约用例。
//
// 【2026-12-22 R-003 契约更新（PM 已验收）】冲回改为服务端权威分摊：
// subtract 忽略客户端 ratio/value，D=round(A/TotalCredit×TotalQuota)（按该轮实际授予额度）；
// 前端已移除比例输入。本文件按新契约更新：ratio 越界/缺省/负值一律被忽略；
// 原「value 不一致写前拒绝」改为「value 被忽略、按授予额度冲回」。
// 非授信 subtract 仍按 value 原口径（未变）。锚点（price=7.3、QuotaPerUnit=500000）：
//   ratio=0.5、100 元 → round(100/0.5/7.3×500000) = 13,698,630
//   ratio=2  、100 元 → round(100/2/7.3×500000)   = 3,424,658
//   ratio=1  、100 元 → 6,849,315（与 BLOCKER-01 同锚点）
//   TOKENS：value=1000、recharge_amount=0.0146、ratio=1 → round(0.0146/7.3×500000)=1000
//
// 只写测试：不改生产、不改他人测试、不 commit/push。

// fixRatioPrice 预置价格并注册恢复（授信 add/subtract 均按 Price 换算）。
func fixRatioPrice(t *testing.T, price float64) {
	t.Helper()
	previous := operation_setting.Price
	operation_setting.Price = price
	t.Cleanup(func() { operation_setting.Price = previous })
}

// TestFixRatioCreditReverse ratio 对称冲回与等额结清（TC-028-01/02）：
// add 100 元（ratio=0.5/2）与 subtract 同参，必须同 quota 值、等额归零并结清。
func TestFixRatioCreditReverse(t *testing.T) {
	cases := []struct {
		name          string
		ratioJSON     string
		expectedQuota int
	}{
		{"RatioHalfSymmetricAndSettle", "0.5", 13698630},
		{"RatioDoubleSymmetricAndSettle", "2", 3424658},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupManageUserTestDBEnabled(t)
			require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
			fixRatioPrice(t, 7.3)
			user := seedSubtractTestUser(t, db, "fix-ratio-"+tc.name, 1000000)

			// add：入账公式已含 ratio（当前实现即绿），锁定授予额度锚点。
			response := performManageUserRequest(t, fmt.Sprintf(
				`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":100,"ratio":%s}`,
				user.Id, tc.ratioJSON))
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), `"success":true`)
			var afterAdd model.User
			require.NoError(t, db.First(&afterAdd, user.Id).Error)
			assert.Equal(t, 1000000+tc.expectedQuota, afterAdd.Quota,
				"add 锚点：100 元 ratio=%s → +%d", tc.ratioJSON, tc.expectedQuota)

			// subtract 同参（value=权威值）：R-003 服务端按该轮授予额度分摊，与 add 对称归零。
			response = performManageUserRequest(t, fmt.Sprintf(
				`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":100,"ratio":%s,"value":%d}`,
				user.Id, tc.ratioJSON, tc.expectedQuota))
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), `"success":true`)

			// 等额冲回：额度归零到授信前。
			var afterSub model.User
			require.NoError(t, db.First(&afterSub, user.Id).Error)
			assert.Equal(t, 1000000, afterSub.Quota, "等额冲回额度必须归零")

			// 两口径：额度 -creditQuota（log.quota）、金额 -recharge_amount（recharge_input_amount）。
			var logs []model.Log
			require.NoError(t, db.Where("user_id = ? AND type = ? AND quota_type = ? AND quota = ?",
				user.Id, model.LogTypeManage, model.QuotaTypeCredit, -tc.expectedQuota).Find(&logs).Error)
			require.Len(t, logs, 1, "冲回管理日志恰一条且额度=-creditQuota")
			require.NotNil(t, logs[0].RechargeInputAmount)
			assert.InDelta(t, -100.0, *logs[0].RechargeInputAmount, 1e-9, "流水金额仍按人民币元记账")

			// 流水净额归零 + 结清事件。
			var netAmount float64
			require.NoError(t, db.Model(&model.CreditRecord{}).Where("user_id = ?", user.Id).
				Select("COALESCE(SUM(amount), 0)").Scan(&netAmount).Error)
			assert.InDelta(t, 0.0, netAmount, 1e-9, "授信流水净额归零")
			var settled model.CreditRecord
			require.NoError(t, db.Where("user_id = ? AND type = ?", user.Id, model.CreditRecordTypeSettle).
				First(&settled).Error, "等额冲回必须落结清记录")
		})
	}
}

// TestFixRatioCreditReverseDefaultOneCompat ratio 缺省（请求不携带 ratio）（TC-028-03）。
// R-003：subtract 忽略 ratio，缺省字段不影响冲回，按授予额度归零（回归守卫）。
func TestFixRatioCreditReverseDefaultOneCompat(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	fixRatioPrice(t, 7.3)
	user := seedSubtractTestUser(t, db, "fix-ratio-default1", 1000000)

	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":100,"ratio":1}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)

	// 不带 ratio 字段：缺省 0 → 按 1。
	response = performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":100,"value":6849315}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)
	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.Equal(t, 1000000, updated.Quota, "缺省 ratio 按 1 冲回归零")
}

// TestFixRatioCreditReverseNonPositiveCompatToOne ratio≤0 被忽略（TC-028-04）。
// R-003：subtract 忽略 ratio，负值不参与换算，冲回按授予额度归零、不得 400（回归守卫）。
func TestFixRatioCreditReverseNonPositiveCompatToOne(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	fixRatioPrice(t, 7.3)
	user := seedSubtractTestUser(t, db, "fix-ratio-nonpos", 1000000)

	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":100,"ratio":1}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)

	response = performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":100,"ratio":-2,"value":6849315}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)
	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.Equal(t, 1000000, updated.Quota, "ratio≤0 按 1 冲回归零")
}

// TestFixRatioCreditReverseOutOfRangeRatioIgnored ratio 越界（>100 与 (0,0.1)）不再参与冲回换算（R-003）：
// 服务端忽略客户端 ratio，冲回仍按原授予额度成功归零，不得 400。
func TestFixRatioCreditReverseOutOfRangeRatioIgnored(t *testing.T) {
	for _, tc := range []struct {
		name      string
		ratioJSON string
	}{
		{"RatioOverMax101Ignored", "101"},
		{"RatioBelowMin005Ignored", "0.05"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupManageUserTestDBEnabled(t)
			require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
			fixRatioPrice(t, 7.3)
			user := seedSubtractTestUser(t, db, "fix-ratio-range-"+tc.name, 1000000)

			response := performManageUserRequest(t, fmt.Sprintf(
				`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":100,"ratio":1}`, user.Id))
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), `"success":true`)

			response = performManageUserRequest(t, fmt.Sprintf(
				`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":100,"ratio":%s,"value":1}`,
				user.Id, tc.ratioJSON))
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			require.Contains(t, response.Body.String(), `"success":true`)

			// 忽略越界 ratio：按原授予额度 6,849,315 整笔冲回归零。
			var afterSub model.User
			require.NoError(t, db.First(&afterSub, user.Id).Error)
			assert.Equal(t, 1000000, afterSub.Quota, "越界 ratio 被忽略，冲回仍按授予额度归零")
		})
	}
}

// TestFixRatioCreditReverseClientValueIgnoredServerApportions 客户端 value 不再参与换算（R-003）：
// 故意给与授予额度不一致的 value（6,849,315），服务端按该轮 Σquota_delta 分摊
// （ratio=0.5 授信 100 元 → 13,698,630）整笔冲回归零，不再写前拒绝。
func TestFixRatioCreditReverseClientValueIgnoredServerApportions(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	fixRatioPrice(t, 7.3)
	user := seedSubtractTestUser(t, db, "fix-ratio-mismatch", 1000000)

	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":100,"ratio":0.5}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)

	// value=6,849,315 与授予额度 13,698,630 不一致：R-003 后 value 被忽略，冲回成功。
	response = performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":100,"ratio":0.5,"value":6849315}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)

	var afterSub model.User
	require.NoError(t, db.First(&afterSub, user.Id).Error)
	assert.Equal(t, 1000000, afterSub.Quota, "value 被忽略，按授予额度 13,698,630 整笔冲回归零")

	// 流水与日志按服务端分摊值记账。
	var logs []model.Log
	require.NoError(t, db.Where("user_id = ? AND type = ? AND quota_type = ? AND quota = ?",
		user.Id, model.LogTypeManage, model.QuotaTypeCredit, -13698630).Find(&logs).Error)
	require.Len(t, logs, 1, "冲回管理日志额度=-授予额度（非客户端 value）")
	require.NotNil(t, logs[0].RechargeInputAmount)
	assert.InDelta(t, -100.0, *logs[0].RechargeInputAmount, 1e-9, "流水金额仍按人民币元记账")
}

// TestFixRatioCreditReverseTokensBackendAnchor TOKENS 后端锚点（TC-028-08）。
// R-003：value 不参与换算，冲回按授予额度（1000）整笔归零；前端 T-038 反算口径
// round(T×分组比例×price÷500000) 与之对齐（回归守卫，price=7.3）。
func TestFixRatioCreditReverseTokensBackendAnchor(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	fixRatioPrice(t, 7.3)
	user := seedSubtractTestUser(t, db, "fix-ratio-tokens", 1000000)

	// add 0.0146 元（ratio=1、price=7.3）→ +1000 token。
	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":0.0146,"ratio":1}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)
	var afterAdd model.User
	require.NoError(t, db.First(&afterAdd, user.Id).Error)
	assert.Equal(t, 1000000+1000, afterAdd.Quota, "TOKENS 锚点：add 0.0146 元 → +1000")

	// subtract 1000 token：value=1000、recharge_amount=0.0146、ratio=1。
	response = performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":0.0146,"ratio":1,"value":1000}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)
	var afterSub model.User
	require.NoError(t, db.First(&afterSub, user.Id).Error)
	assert.Equal(t, 1000000, afterSub.Quota, "TOKENS 冲回额度归零")

	// 两口径：额度 -1000、金额 -0.0146 元。
	var logs []model.Log
	require.NoError(t, db.Where("user_id = ? AND type = ? AND quota_type = ? AND quota = ?",
		user.Id, model.LogTypeManage, model.QuotaTypeCredit, -1000).Find(&logs).Error)
	require.Len(t, logs, 1)
	require.NotNil(t, logs[0].RechargeInputAmount)
	assert.InDelta(t, -0.0146, *logs[0].RechargeInputAmount, 1e-12, "流水金额按元反算")
}

// TestFixRatioCreditReverseNonCreditUnaffected 非授信 subtract 不误伤（TC-028-09，风险②守卫）：
// 携带 ratio 的非授信扣减仍按原 value 口径，ratio 不参与（当前即绿，T-029 后必须保持绿）。
func TestFixRatioCreditReverseNonCreditUnaffected(t *testing.T) {
	db := setupManageUserTestDB(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	user := seedSubtractTestUser(t, db, "fix-ratio-noncredit", 1000000)

	response := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"充值","recharge_amount":50,"ratio":0.5,"value":250000}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)
	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.Equal(t, 1000000-250000, updated.Quota, "非授信扣减仍按 value 原口径，ratio 不参与")

	// 附带校验：未写授信流水。
	var creditRecords int64
	require.NoError(t, db.Model(&model.CreditRecord{}).Count(&creditRecords).Error)
	assert.Zero(t, creditRecords)
}

// ===== 来自 fix_f2_reversal_test.go =====
// F-2（BUG-009 + BUG-020）测试B 独立复验（2026-12-21）：
// 方案A 权威金额 round(RechargeAmount / Price * QuotaPerUnit)、Value 不一致写前拒绝零写、
// add/subtract 对称、溢出/Price<=0 拒绝零写、非授信 subtract 不被误改。
// 实现先于本测试落盘，无法取修前红基线；按终版清单口径定向验证，实际为准。

func fixF2SetPrice(t *testing.T, price float64) {
	t.Helper()
	prev := operation_setting.Price
	operation_setting.Price = price
	t.Cleanup(func() { operation_setting.Price = prev })
}

func fixF2AuthorityValue(amount float64) int {
	return int(math.Round(amount / operation_setting.Price * float64(common.QuotaPerUnit)))
}

func fixF2Body(userID int, mode, quotaType string, recharge float64, extra string) string {
	return fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":%q,"quota_type":%q,"recharge_amount":%v%s}`,
		userID, mode, quotaType, recharge, extra,
	)
}

func fixF2AuditCount(t *testing.T, action string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, model.DB.Model(&model.Log{}).
		Where("type = ? AND other LIKE ?", model.LogTypeManage, fmt.Sprintf(`%%"action":%q%%`, action)).
		Count(&n).Error)
	return n
}

func fixF2QuotaOpLogCount(t *testing.T) int64 {
	t.Helper()
	var n int64
	require.NoError(t, model.DB.Model(&model.Log{}).
		Where("type = ? AND operation_type = ?", model.LogTypeManage, model.OperationTypeQuota).
		Count(&n).Error)
	return n
}

func TestFixF2RejectsInconsistentCreditValueZeroWrite(t *testing.T) {
	fixF2SetPrice(t, 1)
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	user := seedSubtractTestUser(t, db, "fixf2-mismatch", 100000000)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100,
	}).Error)
	authority20 := fixF2AuthorityValue(20)

	cases := []struct {
		name  string
		value int
	}{
		{"plus_1", authority20 + 1},
		{"minus_1", authority20 - 1},
		{"plus_5000", authority20 + 5000},
		{"legacy_pair_value_20", 20},
		{"zero_value", 0},
		{"negative_value", -1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rec := performManageUserRequest(t, fixF2Body(user.Id, "subtract", "授信", 20, fmt.Sprintf(`,"value":%d`, tc.value)))
			body := rec.Body.String()
			assert.NotContains(t, body, `"success":true`, "mismatched value must be rejected")
			assert.True(t, rec.Code == http.StatusBadRequest || strings.Contains(body, "invalid_params"),
				"expected 400 or invalid_params rejection, status=%d body=%s", rec.Code, body)
		})
	}

	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.Equal(t, 100000000, updated.Quota, "mismatch rejection must not change quota")
	require.NotNil(t, updated.TotalQuota)
	assert.EqualValues(t, 100000000, *updated.TotalQuota, "mismatch rejection must not change total_quota")
	var rows int64
	require.NoError(t, db.Model(&model.CreditRecord{}).Where("user_id = ?", user.Id).Count(&rows).Error)
	assert.EqualValues(t, 1, rows, "mismatch rejection must not insert credit records")
	assert.Zero(t, fixF2QuotaOpLogCount(t), "mismatch rejection must not write manage quota logs")
	assert.Zero(t, fixF2AuditCount(t, "user.quota_subtract"), "mismatch rejection must not write success audit")
}

func TestFixF2MatchingValueBooksAuthoritativeQuotaSymmetrically(t *testing.T) {
	fixF2SetPrice(t, 1)
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	user := seedSubtractTestUser(t, db, "fixf2-match", 100000000)

	addDelta := fixF2AuthorityValue(100)
	addRec := performManageUserRequest(t, fixF2Body(user.Id, "add", "授信", 100, `,"ratio":1`))
	require.Equal(t, http.StatusOK, addRec.Code, addRec.Body.String())
	require.Contains(t, addRec.Body.String(), `"success":true`)

	var afterAdd model.User
	require.NoError(t, db.First(&afterAdd, user.Id).Error)
	assert.Equal(t, 100000000+addDelta, afterAdd.Quota, "add uses same authoritative formula")

	subDelta := fixF2AuthorityValue(20)
	subRec := performManageUserRequest(t, fixF2Body(user.Id, "subtract", "授信", 20, fmt.Sprintf(`,"value":%d`, subDelta)))
	require.Equal(t, http.StatusOK, subRec.Code, subRec.Body.String())
	require.Contains(t, subRec.Body.String(), `"success":true`)

	var afterSub model.User
	require.NoError(t, db.First(&afterSub, user.Id).Error)
	assert.Equal(t, 100000000+addDelta-subDelta, afterSub.Quota, "subtract deducts authoritative quota")

	var rows []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", user.Id).Order("id").Find(&rows).Error)
	require.Len(t, rows, 2)
	assert.Equal(t, model.CreditRecordTypeCredit, rows[1].Type)
	assert.InDelta(t, -20.0, rows[1].Amount, 1e-9, "reversal amount is authoritative yuan value")
	assert.Equal(t, 1, rows[1].CycleNo)

	// 非整数金额同样按权威公式：0.1 元 → round(0.1/1*QuotaPerUnit)=50000。
	fractionDelta := fixF2AuthorityValue(0.1)
	fracRec := performManageUserRequest(t, fixF2Body(user.Id, "subtract", "授信", 0.1, fmt.Sprintf(`,"value":%d`, fractionDelta)))
	require.Equal(t, http.StatusOK, fracRec.Code, fracRec.Body.String())
	require.Contains(t, fracRec.Body.String(), `"success":true`)
	require.NoError(t, db.Where("user_id = ?", user.Id).Order("id").Find(&rows).Error)
	require.Len(t, rows, 3)
	assert.InDelta(t, -0.1, rows[2].Amount, 1e-9)
	assert.InDelta(t, -0.1, -float64(fractionDelta)/float64(common.QuotaPerUnit), 1e-9)

	var subLog model.Log
	require.NoError(t, db.Where("type = ? AND operation_type = ? AND quota_type = ? AND quota < 0",
		model.LogTypeManage, model.OperationTypeQuota, model.QuotaTypeCredit).
		Order("id DESC").First(&subLog).Error)
	assert.EqualValues(t, -fractionDelta, subLog.Quota)
	require.NotNil(t, subLog.RechargeInputAmount)
	assert.InDelta(t, -0.1, *subLog.RechargeInputAmount, 1e-9,
		"log recharge_input_amount must equal -authoritative quota/QuotaPerUnit")
	assert.Zero(t, fixF2AuditCount(t, "user.credit_reversal_review"), "partial reversal must not write settled review audit")
}

func TestFixF2OverflowTinyAndPriceInvalidRejectedZeroWrite(t *testing.T) {
	fixF2SetPrice(t, 1)
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	user := seedSubtractTestUser(t, db, "fixf2-overflow", 100000000)
	require.NoError(t, db.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100,
	}).Error)

	overflow := performManageUserRequest(t, fixF2Body(user.Id, "add", "授信", 1e300, `,"ratio":1`))
	assert.NotContains(t, overflow.Body.String(), `"success":true`, "overflow add must be rejected")
	assert.True(t, overflow.Code == http.StatusBadRequest || strings.Contains(overflow.Body.String(), "invalid_params"),
		"overflow add expected 400/invalid_params, status=%d body=%s", overflow.Code, overflow.Body.String())

	tiny := performManageUserRequest(t, fixF2Body(user.Id, "add", "授信", 1e-9, `,"ratio":1`))
	assert.NotContains(t, tiny.Body.String(), `"success":true`, "round-to-zero add must be rejected")

	t.Run("price_non_positive", func(t *testing.T) {
		fixF2SetPrice(t, 0)
		rec := performManageUserRequest(t, fixF2Body(user.Id, "subtract", "授信", 20, `,"value":10000000`))
		assert.NotContains(t, rec.Body.String(), `"success":true`, "Price<=0 subtract must be rejected")
	})

	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.Equal(t, 100000000, updated.Quota, "rejected operations must not silently write clamped quota")
	require.NotNil(t, updated.TotalQuota)
	assert.EqualValues(t, 100000000, *updated.TotalQuota)
	var rows int64
	require.NoError(t, db.Model(&model.CreditRecord{}).Where("user_id = ?", user.Id).Count(&rows).Error)
	assert.EqualValues(t, 1, rows, "rejected operations must not write credit records")
	assert.Zero(t, fixF2QuotaOpLogCount(t), "rejected operations must not write manage quota logs")
}

func TestFixF2NonUnitPriceCreditAmountMatchesAddYuan(t *testing.T) {
	// 真实价格口径（Price=7.3，对应 3001 锚点 100 元→6,849,315 quota）：
	// add 100 元记 +100 元流水；等额冲回 100 元也应记 -100 元并结清，
	// 不能因 quota 换算把流水写成 -100/7.3=-13.69863 元。
	fixF2SetPrice(t, 7.3)
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	user := seedSubtractTestUser(t, db, "fixf2-price73", 100000000)

	authority100 := fixF2AuthorityValue(100)
	require.Equal(t, 6849315, authority100, "3001 anchor: 100 yuan / 7.3 * 500000 = 6849315")

	addRec := performManageUserRequest(t, fixF2Body(user.Id, "add", "授信", 100, `,"ratio":1`))
	require.Equal(t, http.StatusOK, addRec.Code, addRec.Body.String())
	require.Contains(t, addRec.Body.String(), `"success":true`)

	subRec := performManageUserRequest(t, fixF2Body(user.Id, "subtract", "授信", 100, fmt.Sprintf(`,"value":%d`, authority100)))
	require.Equal(t, http.StatusOK, subRec.Code, subRec.Body.String())
	require.Contains(t, subRec.Body.String(), `"success":true`)

	var rows []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", user.Id).Order("id").Find(&rows).Error)
	require.GreaterOrEqual(t, len(rows), 2, "add 100 + reversal 100 records")
	assert.InDelta(t, 100.0, rows[0].Amount, 1e-9, "add credit records 100 yuan")
	assert.InDelta(t, -100.0, rows[1].Amount, 1e-9,
		"reversal credit records must be -100 yuan at Price=7.3, not -13.69863")
	var creditSum float64
	for _, row := range rows {
		if row.Type == model.CreditRecordTypeCredit {
			creditSum += row.Amount
		}
	}
	assert.InDelta(t, 0.0, creditSum, 1e-9, "net credit must return to zero after equal reversal")
	settles := 0
	for _, row := range rows {
		if row.Type == model.CreditRecordTypeSettle {
			settles++
			require.NotNil(t, row.SettleKey, "settle row must carry settle_key")
			assert.Equal(t, 1, *row.SettleKey, "equal reversal settles cycle 1")
		}
	}
	assert.Equal(t, 1, settles, "equal reversal must settle the round")

	var subLog model.Log
	require.NoError(t, db.Where("type = ? AND operation_type = ? AND quota_type = ? AND quota < 0",
		model.LogTypeManage, model.OperationTypeQuota, model.QuotaTypeCredit).
		Order("id DESC").First(&subLog).Error)
	assert.EqualValues(t, -authority100, subLog.Quota, "manage log quota is the authoritative quota delta")
	require.NotNil(t, subLog.RechargeInputAmount)
	assert.InDelta(t, -100.0, *subLog.RechargeInputAmount, 1e-9,
		"manage log recharge_input_amount must be -100 yuan at Price=7.3")
}

func TestFixF2NonCreditSubtractKeepsLegacyValueSemantics(t *testing.T) {
	fixF2SetPrice(t, 1)
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	user := seedSubtractTestUser(t, db, "fixf2-noncredit", 100000000)

	rec := performManageUserRequest(t, fixF2Body(user.Id, "subtract", model.QuotaTypeRecharge, 50, `,"value":250000`))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"success":true`, "non-credit subtract keeps legacy value semantics")

	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.Equal(t, 100000000-250000, updated.Quota, "non-credit subtract deducts legacy value")
	var rows int64
	require.NoError(t, db.Model(&model.CreditRecord{}).Where("user_id = ?", user.Id).Count(&rows).Error)
	assert.Zero(t, rows, "non-credit subtract must not write credit records")
}
