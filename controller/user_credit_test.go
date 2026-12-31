// R-012 合并测试文件（测试A，2026-12-23）：由 user_credit_r001_test.go + user_credit_t004_test.go 合并而来。
// 只合并未改断言语义；生产代码零改动。
package controller

import (
	"encoding/json"
	"fmt"
	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"math"
	"net/http"
	"sync"
	"testing"
)

// ===== 来自 user_credit_r001_test.go =====
// R-001 T-004 授信开轮/并轮/冲回上限 独立验收测试（测试A，2026-12-17）。
//
// 被测：controller/user.go ManageUser 授信 add/subtract（changeUserCreditQuota）。
// 契约依据：D:\test\契约-授信.md v1.0 §2.5/§5/§7（A 裁定）；验收准备 D:\test\验收准备-授信-测试A-T004.md CP04-01~12。
// 与开发B 专项（user_credit_t004_test.go）独立：本文件走接口+流水/额度断言，不重复其实现细节。
// 只写测试：不改生产、不改既有断言、不 commit/push。
// 注：2026-12-22 R-003 契约更新——subtract 授信改服务端按该轮 quota_delta 分摊、忽略客户端 value；
// 本文件冲回用例的 type=1 授信行补种 QuotaDelta（Price=1 下 100 元 → 50,000,000），
// 与 add 实际授予额度同口径（r001CreditManageDB 内设置 Price=1）。

func r001CreditManageDB(t *testing.T) {
	t.Helper()
	// T-016：授信写入口要求启用态。
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	// F-2 方案A：subtract 授信 value 须=权威值 round(amount/Price×QuotaPerUnit)；统一 Price=1。
	previous := operation_setting.Price
	operation_setting.Price = 1
	t.Cleanup(func() { operation_setting.Price = previous })
}

func r001UserCreditRows(t *testing.T, userId int) []model.CreditRecord {
	t.Helper()
	var rows []model.CreditRecord
	require.NoError(t, model.DB.Where("user_id = ?", userId).Order("id").Find(&rows).Error)
	return rows
}

type r001CreditResp struct {
	Code int
	Body map[string]interface{}
}

func r001ManageCredit(t *testing.T, body string) *r001CreditResp {
	t.Helper()
	recorder := performManageUserRequest(t, body)
	var resp map[string]interface{}
	_ = json.Unmarshal(recorder.Body.Bytes(), &resp)
	return &r001CreditResp{Code: recorder.Code, Body: resp}
}

func r001AddCredit(t *testing.T, userId int, amount float64) *r001CreditResp {
	return r001ManageCredit(t, fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":%v,"ratio":1}`, userId, amount))
}

func r001SubtractCredit(t *testing.T, userId int, amount float64) *r001CreditResp {
	// R-003：value 被服务端忽略（按 quota_delta 分摊）；仍传 amount×500000 保持旧调用形态。
	return r001ManageCredit(t, fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"subtract","value":%d,"quota_type":"授信","recharge_amount":%v}`, userId, int(amount*500000), amount))
}

// CP04-01/02：add 无轮开新轮；有未结清轮并轮。
func TestR001CreditAddOpensAndJoinsRound(t *testing.T) {
	r001CreditManageDB(t)
	user := seedSubtractTestUser(t, model.DB, "r001-credit-add", 5_000_000)

	resp := r001AddCredit(t, user.Id, 100)
	assert.Equal(t, http.StatusOK, resp.Code)
	rows := r001UserCreditRows(t, user.Id)
	require.Len(t, rows, 1)
	assert.Equal(t, 1, rows[0].CycleNo, "无轮授信应开新轮 1")

	resp = r001AddCredit(t, user.Id, 50)
	assert.Equal(t, http.StatusOK, resp.Code)
	rows = r001UserCreditRows(t, user.Id)
	require.Len(t, rows, 2)
	assert.Equal(t, 1, rows[1].CycleNo, "有未结清轮应并入当前轮")
}

// CP04-01：已结清后再次授信开新轮。
func TestR001CreditAddAfterSettleOpensNewRound(t *testing.T) {
	r001CreditManageDB(t)
	user := seedSubtractTestUser(t, model.DB, "r001-credit-reopen", 5_000_000)
	require.NoError(t, model.DB.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeCredit, Amount: 100, CycleNo: 1,
	}).Error)
	require.NoError(t, model.DB.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeRepayment, Amount: 100, AppliedAmount: r001F(100), CycleNo: 1,
	}).Error)
	require.NoError(t, model.DB.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeSettle, CycleNo: 1, SettleKey: r001I(1),
	}).Error)

	resp := r001AddCredit(t, user.Id, 30)
	assert.Equal(t, http.StatusOK, resp.Code)
	rows := r001UserCreditRows(t, user.Id)
	require.Len(t, rows, 4)
	assert.Equal(t, 2, rows[3].CycleNo, "结清后授信应开轮 2")
}

// CP04-03：冲回=未结清（等于上限）→ 允许，负流水+同事务 type=3 结清。
func TestR001CreditSubtractEqualOutstandingSettles(t *testing.T) {
	r001CreditManageDB(t)
	user := seedSubtractTestUser(t, model.DB, "r001-credit-settle", 5_000_000)
	require.NoError(t, model.DB.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeCredit, Amount: 100, CycleNo: 1,
		QuotaDelta: 50_000_000, // Price=1 下 100 元的实际授予额度（R-003 分摊基线）
	}).Error)
	require.NoError(t, model.DB.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeRepayment, Amount: 80, AppliedAmount: r001F(80), CycleNo: 1,
	}).Error)

	resp := r001SubtractCredit(t, user.Id, 20)
	assert.Equal(t, http.StatusOK, resp.Code)
	rows := r001UserCreditRows(t, user.Id)
	require.Len(t, rows, 4, "授信+回款+负流水+结清事件")
	assert.InDelta(t, -20.0, rows[2].Amount, 1e-9)
	assert.Equal(t, model.CreditRecordTypeCredit, rows[2].Type)
	assert.Equal(t, 1, rows[2].CycleNo)
	assert.EqualValues(t, -10_000_000, rows[2].QuotaDelta, "冲回按授予额度分摊：20/100×50,000,000")
	assert.Equal(t, model.CreditRecordTypeSettle, rows[3].Type)
	require.NotNil(t, rows[3].SettleKey)
	assert.Equal(t, 1, *rows[3].SettleKey, "等额冲回同事务写结清事件")

	_, cred, err := model.GetActiveCreditSnapshot(user.Id)
	require.NoError(t, err)
	assert.False(t, cred, "结清后撤标")
}

// CP04-04：冲回<未结清 → 欠款变小，无结清事件。
func TestR001CreditSubtractBelowOutstanding(t *testing.T) {
	r001CreditManageDB(t)
	user := seedSubtractTestUser(t, model.DB, "r001-credit-partial", 5_000_000)
	require.NoError(t, model.DB.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeCredit, Amount: 100, CycleNo: 1,
		QuotaDelta: 50_000_000, // Price=1 下 100 元的实际授予额度（R-003 分摊基线）
	}).Error)
	require.NoError(t, model.DB.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeRepayment, Amount: 40, AppliedAmount: r001F(40), CycleNo: 1,
	}).Error)

	resp := r001SubtractCredit(t, user.Id, 30)
	assert.Equal(t, http.StatusOK, resp.Code)
	rows := r001UserCreditRows(t, user.Id)
	require.Len(t, rows, 3)
	assert.InDelta(t, -30.0, rows[2].Amount, 1e-9)
	assert.EqualValues(t, -15_000_000, rows[2].QuotaDelta, "部分冲回按授予额度分摊：30/100×50,000,000")
	assert.NotEqual(t, model.CreditRecordTypeSettle, rows[2].Type, "未结清未归零不得写结清事件")
}

// CP04-05：超限整笔拒绝 400 CREDIT_REVERSAL_EXCEED 零副作用。
func TestR001CreditSubtractExceededRejectsWithZeroSideEffects(t *testing.T) {
	r001CreditManageDB(t)
	user := seedSubtractTestUser(t, model.DB, "r001-credit-exceed", 5_000_000)
	require.NoError(t, model.DB.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeCredit, Amount: 100, CycleNo: 1,
		QuotaDelta: 50_000_000, // Price=1 下 100 元的实际授予额度（R-003 分摊基线；缺则被 R-006 MissingBaseline 先拦）
	}).Error)
	require.NoError(t, model.DB.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeRepayment, Amount: 80, AppliedAmount: r001F(80), CycleNo: 1,
	}).Error)
	var userBefore model.User
	require.NoError(t, model.DB.First(&userBefore, user.Id).Error)
	rowsBefore := len(r001UserCreditRows(t, user.Id))

	resp := r001SubtractCredit(t, user.Id, 30)
	assert.Equal(t, http.StatusBadRequest, resp.Code)
	assert.Equal(t, "CREDIT_REVERSAL_EXCEED", resp.Body["code"])
	assert.Contains(t, fmt.Sprint(resp.Body["message"]), "上限", "必须提示当前可冲回上限")

	var userAfter model.User
	require.NoError(t, model.DB.First(&userAfter, user.Id).Error)
	assert.Equal(t, userBefore.Quota, userAfter.Quota, "拒绝不得改额度")
	assert.Len(t, r001UserCreditRows(t, user.Id), rowsBefore, "拒绝零流水")
}

// CP04-06：已结清轮冲回 403 CREDIT_ROUND_SETTLED，零流水、额度不变、audit 待核。
func TestR001CreditSubtractSettledRoundRejected(t *testing.T) {
	r001CreditManageDB(t)
	user := seedSubtractTestUser(t, model.DB, "r001-credit-settled-rej", 5_000_000)
	require.NoError(t, model.DB.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeCredit, Amount: 100, CycleNo: 1,
	}).Error)
	require.NoError(t, model.DB.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeRepayment, Amount: 100, AppliedAmount: r001F(100), CycleNo: 1,
	}).Error)
	require.NoError(t, model.DB.Create(&model.CreditRecord{
		UserId: user.Id, Type: model.CreditRecordTypeSettle, CycleNo: 1, SettleKey: r001I(1),
	}).Error)
	var userBefore model.User
	require.NoError(t, model.DB.First(&userBefore, user.Id).Error)

	resp := r001SubtractCredit(t, user.Id, 10)
	assert.Equal(t, http.StatusForbidden, resp.Code)
	assert.Equal(t, "CREDIT_ROUND_SETTLED", resp.Body["code"])

	var userAfter model.User
	require.NoError(t, model.DB.First(&userAfter, user.Id).Error)
	assert.Equal(t, userBefore.Quota, userAfter.Quota, "拦截不得改额度")
	assert.Len(t, r001UserCreditRows(t, user.Id), 3, "拦截零流水")
	// audit 待核：CREDIT_ROUND_SETTLED 分支应写 user.credit_reversal_review 审计（logs）
	var auditCount int64
	require.NoError(t, model.LOG_DB.Model(&model.Log{}).Count(&auditCount).Error)
	assert.GreaterOrEqual(t, auditCount, int64(1), "已结清轮拦截应登记 audit 待核")
}

// CP04-07：无任何授信轮 subtract → 403 CREDIT_NO_ACTIVE_ROUND 零写。
func TestR001CreditSubtractNoRoundRejected(t *testing.T) {
	r001CreditManageDB(t)
	user := seedSubtractTestUser(t, model.DB, "r001-credit-noround", 5_000_000)
	var userBefore model.User
	require.NoError(t, model.DB.First(&userBefore, user.Id).Error)

	resp := r001SubtractCredit(t, user.Id, 10)
	assert.Equal(t, http.StatusForbidden, resp.Code)
	assert.Equal(t, "CREDIT_NO_ACTIVE_ROUND", resp.Body["code"])

	var userAfter model.User
	require.NoError(t, model.DB.First(&userAfter, user.Id).Error)
	assert.Equal(t, userBefore.Quota, userAfter.Quota)
	assert.Empty(t, r001UserCreditRows(t, user.Id))
}

// CP04-08：流水写入失败整体回滚（额度不变、零流水）。
func TestR001CreditAddRollbackOnRecordFailure(t *testing.T) {
	r001CreditManageDB(t)
	user := seedSubtractTestUser(t, model.DB, "r001-credit-rollback", 5_000_000)
	require.NoError(t, model.DB.Exec(`CREATE TRIGGER inject_credit_fail BEFORE INSERT ON credit_records
		BEGIN SELECT RAISE(ABORT, 'inject credit fail'); END`).Error)
	var userBefore model.User
	require.NoError(t, model.DB.First(&userBefore, user.Id).Error)

	resp := r001AddCredit(t, user.Id, 100)
	// 非业务错误沿用 common.ApiError（HTTP 200 + success:false，已知 O-3 口径）
	assert.Equal(t, false, resp.Body["success"], "流水失败必须返回失败响应")

	var userAfter model.User
	require.NoError(t, model.DB.First(&userAfter, user.Id).Error)
	assert.Equal(t, userBefore.Quota, userAfter.Quota, "流水失败额度必须回滚")
	assert.Empty(t, r001UserCreditRows(t, user.Id))
}

// ===== 来自 user_credit_t004_test.go =====
func TestT004OpenMergeSettleAndReopen(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	user := seedSubtractTestUser(t, db, "t004-rounds", 1000000)
	previous := operation_setting.Price
	operation_setting.Price = 1
	t.Cleanup(func() { operation_setting.Price = previous })
	for _, amount := range []int{60, 40} {
		response := performManageUserRequest(t, fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":%d,"ratio":1}`, user.Id, amount))
		require.Equal(t, http.StatusOK, response.Code)
		require.Contains(t, response.Body.String(), `"success":true`)
	}
	var rows []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", user.Id).Order("id").Find(&rows).Error)
	require.Len(t, rows, 2)
	assert.Equal(t, 1, rows[0].CycleNo)
	assert.Equal(t, 1, rows[1].CycleNo)
	// F-2 方案A：Value 须=服务端权威值 round(100/1*500000)=50,000,000，否则写前 400。
	response := performManageUserRequest(t, fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":100,"value":50000000}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code)
	require.Contains(t, response.Body.String(), `"success":true`)
	var settled model.CreditRecord
	require.NoError(t, db.Where("user_id = ? AND type = ?", user.Id, model.CreditRecordTypeSettle).First(&settled).Error)
	require.NotNil(t, settled.SettleKey)
	assert.Equal(t, 1, *settled.SettleKey)
	// R-007 收口①：changeUserCreditQuota 新签名 (userId, quotaDelta, amount, targetQuota, operatorId, remark)
	// 返回 (beforeQuota, cycleNo, appliedDelta, appliedAmount, err)；add 路径 targetQuota=0。
	_, cycle, appliedDelta, appliedAmount, err := changeUserCreditQuota(user.Id, 10, 10, 0, 9999, "")
	require.NoError(t, err)
	assert.Equal(t, 2, cycle)
	assert.Equal(t, int64(10), appliedDelta, "add 返回事务内实际入账额度 delta（quotaDelta=10）")
	assert.Equal(t, 10.0, appliedAmount, "add 返回事务内实际入账金额（amount=10）")
}

func TestT004ReversalLimitAndRejectedSideEffects(t *testing.T) {
	previous := operation_setting.Price
	operation_setting.Price = 1
	t.Cleanup(func() { operation_setting.Price = previous })
	// R-003 ①：冲回由服务端按原授信记录分摊（Σquota_delta / Σamount），客户端 value 仅保留
	// 兼容旧 payload 的 >0 门禁、不再作为权威值。本表金额对按 100 元原授予 50,000,000 种轮，
	// 使各用例触达原目标分支（成功/超额/结清），而非被写前 400 拦截。
	authority := func(amount float64) int {
		return int(math.Round(amount / operation_setting.Price * float64(common.QuotaPerUnit)))
	}
	for _, tc := range []struct {
		name    string
		amount  float64
		settled bool
		status  int
		code    string
		value   int
	}{
		{"exact", 40, false, 200, "", authority(40)},
		{"partial", 20, false, 200, "", authority(20)},
		{"over_by_cent", 40.01, false, 400, "CREDIT_REVERSAL_EXCEED", authority(40.01)},
		{"settled", 1, true, 403, "CREDIT_ROUND_SETTLED", authority(1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			db := setupManageUserTestDBEnabled(t)
			require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
			user := seedSubtractTestUser(t, db, "t004-limit", 1000000)
			applied := 60.0
			require.NoError(t, db.Create(&model.CreditRecord{UserId: user.Id, Type: 1, CycleNo: 1, Amount: 100, QuotaDelta: 50_000_000}).Error)
			require.NoError(t, db.Create(&model.CreditRecord{UserId: user.Id, Type: 2, CycleNo: 1, Amount: 80, AppliedAmount: &applied}).Error)
			if tc.settled {
				cycle := 1
				require.NoError(t, db.Create(&model.CreditRecord{UserId: user.Id, Type: 3, CycleNo: 1, SettleKey: &cycle}).Error)
			}
			var beforeCount int64
			require.NoError(t, db.Model(&model.CreditRecord{}).Count(&beforeCount).Error)
			response := performManageUserRequest(t, fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":%v,"value":%d}`, user.Id, tc.amount, tc.value))
			require.Equal(t, tc.status, response.Code, response.Body.String())
			var updated model.User
			require.NoError(t, db.First(&updated, user.Id).Error)
			var afterCount int64
			require.NoError(t, db.Model(&model.CreditRecord{}).Count(&afterCount).Error)
			if tc.code != "" {
				assert.Contains(t, response.Body.String(), tc.code)
				assert.Equal(t, beforeCount, afterCount)
				assert.Equal(t, user.Quota, updated.Quota)
				var moneyLogs int64
				require.NoError(t, db.Model(&model.Log{}).Where("recharge_input_amount IS NOT NULL").Count(&moneyLogs).Error)
				assert.Zero(t, moneyLogs)
			} else {
				assert.Contains(t, response.Body.String(), `"success":true`)
				assert.Equal(t, user.Quota-tc.value, updated.Quota)
				expected := beforeCount + 1
				if tc.amount == 40 {
					expected++
				}
				assert.Equal(t, expected, afterCount)
				var reversal model.CreditRecord
				require.NoError(t, db.Where("user_id = ? AND type = ? AND amount < 0", user.Id, model.CreditRecordTypeCredit).First(&reversal).Error)
				assert.InDelta(t, -tc.amount, reversal.Amount, 1e-9)
				assert.EqualValues(t, -tc.value, reversal.QuotaDelta, "负授信流水应记录服务端按原授予额度分摊的实际冲回额度")
			}
		})
	}
}

// R-003 ①：原「Value 与服务端重算值不一致 → 拒绝」语义已被服务端权威分摊取代。
// 历史函数名保留；现断言：Value 与 RechargeAmount 无换算关系时，客户端 value 被忽略，
// 服务端按原授予额度（Σquota_delta / Σamount = 50,000,000 / 100）分摊 40 元 → 冲回 20,000,000。
func TestT004ReversalRejectsInconsistentValuePair(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	previous := operation_setting.Price
	operation_setting.Price = 1
	t.Cleanup(func() { operation_setting.Price = previous })
	user := seedSubtractTestUser(t, db, "t004-inconsistent", 100000000)
	require.NoError(t, db.Create(&model.CreditRecord{UserId: user.Id, Type: 1, CycleNo: 1, Amount: 100, QuotaDelta: 50_000_000}).Error)
	// RechargeAmount=40 的权威换算本应为 20,000,000；Value=100 与之不一致。
	// R-003 后服务端不信任/不校验客户端 value，只按 40/100 × 50,000,000 = 20,000,000 扣减。
	response := performManageUserRequest(t, fmt.Sprintf(`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":40,"value":100}`, user.Id))
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Contains(t, response.Body.String(), `"success":true`)
	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.Equal(t, user.Quota-20_000_000, updated.Quota, "按原授予额度分摊扣减，不受客户端 value 影响")
	var rows []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", user.Id).Order("id").Find(&rows).Error)
	require.Len(t, rows, 2, "新增 1 条冲回流水")
	assert.InDelta(t, -40.0, rows[1].Amount, 1e-9)
	assert.EqualValues(t, -20_000_000, rows[1].QuotaDelta, "负流水记录实际冲回额度")
	var logs []model.Log
	require.NoError(t, db.Where("user_id = ? AND type = ?", user.Id, model.LogTypeManage).Find(&logs).Error)
	require.Len(t, logs, 1, "成功冲回写 1 条额度管理日志")
	assert.Equal(t, -20_000_000, logs[0].Quota)
	require.NotNil(t, logs[0].RechargeInputAmount)
	assert.InDelta(t, -40.0, *logs[0].RechargeInputAmount, 1e-9)
}

func TestT004CreditWriteFailureRollsBackQuota(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	user := seedSubtractTestUser(t, db, "t004-rollback", 1000000)
	require.NoError(t, db.Callback().Create().Before("gorm:create").Register("t004_fail_credit", func(tx *gorm.DB) {
		if tx.Statement.Table == "credit_records" {
			tx.AddError(fmt.Errorf("injected credit write failure"))
		}
	}))
	defer db.Callback().Create().Remove("t004_fail_credit")
	// R-007 收口①：新签名 targetQuota=0（add 金额路径），接收 5 返回值。
	_, _, appliedDelta, appliedAmount, err := changeUserCreditQuota(user.Id, 100, 100, 0, 9999, "")
	require.ErrorContains(t, err, "injected credit write failure")
	assert.Zero(t, appliedDelta, "事务回滚失败时不得返回实际额度 delta")
	assert.Zero(t, appliedAmount, "事务回滚失败时不得返回实际金额")
	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.Equal(t, user.Quota, updated.Quota)
	assert.Equal(t, *user.TotalQuota, *updated.TotalQuota)
	var count int64
	require.NoError(t, db.Model(&model.CreditRecord{}).Count(&count).Error)
	assert.Zero(t, count)
}

func TestT004ConcurrentReversalsRecomputeLimit(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	user := seedSubtractTestUser(t, db, "t004-concurrent", 20_000_000)
	// 原授予额度 40 元 = 20,000,000 quota（ratio=1、Price=1）；每次成功冲回 30 元按比例分摊 15,000,000。
	require.NoError(t, db.Create(&model.CreditRecord{UserId: user.Id, Type: 1, CycleNo: 1, Amount: 40, QuotaDelta: 20_000_000}).Error)
	type reversalResult struct {
		appliedDelta int64
		err          error
	}
	results := make(chan reversalResult, 2)
	start := make(chan struct{})
	var workers sync.WaitGroup
	for i := 0; i < 2; i++ {
		workers.Add(1)
		go func() {
			defer workers.Done()
			<-start
			// R-007 收口①：新签名 targetQuota=0（按金额冲回路径），接收 5 返回值。
			_, _, appliedDelta, _, err := changeUserCreditQuota(user.Id, -10, -30, 0, 9999, "")
			results <- reversalResult{appliedDelta: appliedDelta, err: err}
		}()
	}
	close(start)
	workers.Wait()
	close(results)
	successes, rejections := 0, 0
	for result := range results {
		if result.err == nil {
			successes++
			assert.Equal(t, int64(-15_000_000), result.appliedDelta, "成功冲回返回事务内实际额度 delta（30/40×20,000,000）")
		} else {
			var businessErr *creditWriteError
			require.ErrorAs(t, result.err, &businessErr)
			assert.Equal(t, "CREDIT_REVERSAL_EXCEED", businessErr.code)
			assert.Zero(t, result.appliedDelta, "被拒绝的冲回不得返回非零实际额度 delta")
			rejections++
		}
	}
	assert.Equal(t, 1, successes)
	assert.Equal(t, 1, rejections)
	var balance float64
	require.NoError(t, db.Model(&model.CreditRecord{}).Select("SUM(amount)").Scan(&balance).Error)
	assert.Equal(t, 10.0, balance)
	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.Equal(t, 20_000_000-15_000_000, updated.Quota, "仅成功一笔按原授予额度分摊扣减 15,000,000")
	var quotaDelta int64
	require.NoError(t, db.Model(&model.CreditRecord{}).Where("user_id = ? AND type = ? AND amount < 0", user.Id, model.CreditRecordTypeCredit).Select("COALESCE(SUM(quota_delta), 0)").Scan(&quotaDelta).Error)
	assert.EqualValues(t, -15_000_000, quotaDelta, "负授信流水记录服务端分摊的实际冲回额度")
}
