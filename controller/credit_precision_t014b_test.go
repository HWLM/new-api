package controller

// 测试B T-014 PRC-01 / PRC-05 浮点残差行为锁定用例（owner：测试B，2026-12-18；纯 Go + SQLite，零新增依赖）。
//
// 背景：TC-B-PRC-01（0.1+0.2−0.3 残差不得自动结清/不抹零）与 TC-B-PRC-05（0.3−0.1−0.2 的 min 封顶
// 与 2.7755575615628914e-17 待处理残差保留）此前缺直接自动化用例；技术负责人 12-18 裁定补 1 个断言用例，
// 锁定「浮点残差=已知行为、符合既有精度口径」；不做金额计算/存储改造（不做定点化/舍入/阈值/扩展范围）。
//
// 被测：controller/credit_stats.go::CreateCreditRepayment（真实生产写入路径）——
// 核销 applied=min(amount, 当前未结清)、未结清-核销<=0 才写 type=3 结清事件、
// 待处理余额=amount-applied（records API GetCreditRepaymentRecords 派生）。
// 说明：结清/type=3/待处理行为在 controller 层（model 层仅 GetCreditRoundInTx 聚合），
// 故本用例放 controller 包以锁定真实行为而非复制公式。
//
// 断言口径：
//  1) PRC-01：授信 0.1+0.2、回款 0.3 → 未结清=5.551115123125783e-17>0 且 <1e-9，不写 type=3、
//     不清零/不抹零，用户仍带授信标（GetActiveCreditSnapshot），本笔待处理=0；
//  2) PRC-05：授信 0.3、回款 0.1 后再回款 0.2 → 第二笔 applied=0.19999999999999998（不四舍五入为 0.2），
//     未结清恰 0 → 恰好 1 条 type=3；待处理=2.7755575615628914e-17>0 且 <1e-9（保留不抹零）；
//     实收累计 0.1+0.2 原样、核销累计 0.1+(0.3-0.1)=0.3 原样，不因残差改写。
//
// 只写测试：不改生产、不改其他 owner 文件、不 commit/push。

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const (
	// 0.2-(0.3-0.1)（第二笔回款的待处理残差；单笔相减，结果确定；保留不抹零）
	t014bResidualB = 2.7755575615628914e-17
	// 0.3-0.1 的 float64 运行时结果（非编译期常量折叠；0.3-0.1 常量=0.2 会误导）
	t014bOutstandingB1 = 0.19999999999999998
	// 0.1+0.2 的 float64 运行时结果
	t014bTotalAmountB = 0.30000000000000004
)

// t014bOutstanding 通过生产事务入口重算当前轮未结清（与回款事务同一函数，不用请求快照/复制公式）。
func t014bOutstanding(t *testing.T, userId int) model.CreditRoundState {
	t.Helper()
	var state model.CreditRoundState
	require.NoError(t, model.RunCreditTransaction(userId, func(tx *gorm.DB) error {
		var err error
		state, err = model.GetCreditRoundInTx(tx, userId)
		return err
	}))
	return state
}

// t014bRecords 走生产 records API 读取回款流水（校验 applied_amount / pending_amount 的 API 展示）。
func t014bRecords(t *testing.T, userId int) []creditRecordRow {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/api/credit_stats/records?user_id=%d&type=repayment", userId), nil)
	c.Set("id", 1)
	c.Set("role", common.RoleAdminUser)
	GetCreditRepaymentRecords(c)
	require.Equal(t, http.StatusOK, w.Code, "records API 状态")
	var resp struct {
		Success bool `json:"success"`
		Data    struct {
			Rows []creditRecordRow `json:"rows"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.True(t, resp.Success, "records API success")
	return resp.Data.Rows
}

// TestT014BPrecisionResidualRepaymentSemantics 锁定 PRC-01 / PRC-05 两个浮点残差场景的既有精度口径。
func TestT014BPrecisionResidualRepaymentSemantics(t *testing.T) {
	t.Run("PRC-01_0.1+0.2_minus_0.3_residual_not_settled", func(t *testing.T) {
		db, logDB := t003bSetup(t)
		t003bSeedUser(t, db, 1, common.RoleAdminUser)
		t003bSeedUser(t, db, 21, common.RoleCommonUser)
		t003bSeedCredit(t, db, 21, 1, 0.1)
		t003bSeedCredit(t, db, 21, 1, 0.2)

		rep := t003bCallRepayment(`{"user_id":21,"amount":0.3,"business_no":"P-A-1"}`)
		require.Equal(t, http.StatusOK, rep.status, "回款应成功: %v", rep.body)
		require.True(t, rep.success(), "回款 success")

		rows := t003bRows(t, db, 21)
		require.Len(t, rows, 3, "2 授信 + 1 回款；残差 >0 不得写 type=3")
		assert.Empty(t, t003bByType(rows, model.CreditRecordTypeSettle), "残差 >0 不得产生虚假结清事件")
		credits := t003bByType(rows, model.CreditRecordTypeCredit)
		require.Len(t, credits, 2)
		assert.Equal(t, 0.1, credits[0].Amount, "授信 0.1 原样保留")
		assert.Equal(t, 0.2, credits[1].Amount, "授信 0.2 原样保留")
		reps := t003bByType(rows, model.CreditRecordTypeRepayment)
		require.Len(t, reps, 1)
		require.NotNil(t, reps[0].AppliedAmount)
		assert.Equal(t, 0.3, reps[0].Amount, "实收 0.3 原样保存")
		assert.Equal(t, 0.3, *reps[0].AppliedAmount, "核销=min(0.3, 0.1+0.2)=0.3，不舍入为 0.3 以外的值")
		assert.Equal(t, 0.0, reps[0].Amount-*reps[0].AppliedAmount, "本笔待处理=0")

		round := t014bOutstanding(t, 21)
		assert.Equal(t, 1, round.CycleNo)
		assert.False(t, round.Settled, "无结清事件")
		assert.Greater(t, round.Outstanding, 0.0, "浮点残差为正，不自动结清/不抹零")
		// 注：本机 SQLite SUM 对 0.1+0.2-0.3 返回 2.7755575615628914e-17（精确十进制差）；
		// 具体 bit 依赖 SQLite 求和实现，按裁定只断言「残差存在且 |残差|<1e-9」，不锁定具体值。
		assert.Less(t, math.Abs(round.Outstanding), 1e-9, "残差量级 <1e-9（已知浮点行为）")
		cycle, credited, err := model.GetActiveCreditSnapshot(21)
		require.NoError(t, err)
		assert.Equal(t, 1, cycle)
		assert.True(t, credited, "残差 >0 仍为未结清授信客户")
		assert.EqualValues(t, 1, t003bAuditCount(t, logDB), "1 笔成功回款记 1 条审计")

		apiRows := t014bRecords(t, 21)
		require.Len(t, apiRows, 1)
		require.NotNil(t, apiRows[0].AppliedAmount)
		assert.Equal(t, 0.3, *apiRows[0].AppliedAmount, "records API applied_amount=0.3")
		assert.Equal(t, 0.0, apiRows[0].PendingAmount, "records API 待处理=0")
	})

	t.Run("PRC-05_0.3_minus_0.1_minus_0.2_residual_pending_not_rounded", func(t *testing.T) {
		db, logDB := t003bSetup(t)
		t003bSeedUser(t, db, 1, common.RoleAdminUser)
		t003bSeedUser(t, db, 22, common.RoleCommonUser)
		t003bSeedCredit(t, db, 22, 1, 0.3)

		first := t003bCallRepayment(`{"user_id":22,"amount":0.1,"business_no":"P-B-1"}`)
		require.Equal(t, http.StatusOK, first.status, "首笔回款应成功: %v", first.body)
		require.True(t, first.success(), "首笔回款 success")
		rows := t003bRows(t, db, 22)
		require.Len(t, rows, 2, "授信 + 第 1 笔回款")
		assert.Empty(t, t003bByType(rows, model.CreditRecordTypeSettle), "未结清 0.19999999999999998 >0 不结清")
		reps := t003bByType(rows, model.CreditRecordTypeRepayment)
		require.Len(t, reps, 1)
		require.NotNil(t, reps[0].AppliedAmount)
		assert.Equal(t, 0.1, *reps[0].AppliedAmount, "首笔核销 0.1")
		round := t014bOutstanding(t, 22)
		assert.False(t, round.Settled, "首笔后未结清")
		assert.Equal(t, t014bOutstandingB1, round.Outstanding, "未结清=0.3-0.1=0.19999999999999998")

		second := t003bCallRepayment(`{"user_id":22,"amount":0.2,"business_no":"P-B-2"}`)
		require.Equal(t, http.StatusOK, second.status, "第二笔回款应成功: %v", second.body)
		require.True(t, second.success(), "第二笔回款 success")

		rows = t003bRows(t, db, 22)
		require.Len(t, rows, 4, "授信 + 2 回款 + 1 结清")
		reps = t003bByType(rows, model.CreditRecordTypeRepayment)
		require.Len(t, reps, 2)
		settles := t003bByType(rows, model.CreditRecordTypeSettle)
		require.Len(t, settles, 1, "未结清恰为 0 时恰好 1 条结清事件，不得重复/漏写")
		assert.Equal(t, 1, settles[0].CycleNo)
		require.NotNil(t, settles[0].SettleKey)
		assert.Equal(t, 1, *settles[0].SettleKey)
		assert.Equal(t, 0.0, settles[0].Amount, "结清事件金额为 0")

		require.NotNil(t, reps[0].AppliedAmount)
		require.NotNil(t, reps[1].AppliedAmount)
		assert.Equal(t, 0.1, reps[0].Amount, "首笔实收 0.1 原样")
		assert.Equal(t, 0.1, *reps[0].AppliedAmount, "首笔核销 0.1")
		assert.Equal(t, 0.2, reps[1].Amount, "第二笔实收 0.2 原样保存")
		assert.Equal(t, t014bOutstandingB1, *reps[1].AppliedAmount, "第二笔核销=min(0.2, 0.3-0.1)=0.19999999999999998")
		assert.NotEqual(t, 0.2, *reps[1].AppliedAmount, "未做抹零/四舍五入为 0.2")
		pending := reps[1].Amount - *reps[1].AppliedAmount
		assert.Equal(t, t014bResidualB, pending, "待处理残差=0.2-0.19999999999999998=2.7755575615628914e-17 保留")
		assert.Greater(t, pending, 0.0, "待处理残差存在")
		assert.Less(t, math.Abs(pending), 1e-9, "残差量级 <1e-9（已知浮点行为）")
		// 实收/核销累计不变：实收 0.1+0.2=0.30000000000000004；核销 0.1+(0.3-0.1)=0.3（等价授信额，不因残差改写）。
		assert.Equal(t, t014bTotalAmountB, reps[0].Amount+reps[1].Amount, "实收累计=0.1+0.2=0.30000000000000004 原样")
		assert.Equal(t, 0.3, *reps[0].AppliedAmount+*reps[1].AppliedAmount, "核销累计=0.1+(0.3-0.1)=0.3（等价授信额），不因残差改写")

		round = t014bOutstanding(t, 22)
		assert.Equal(t, 1, round.CycleNo)
		assert.True(t, round.Settled, "type=3 结清事件存在")
		assert.Equal(t, 0.0, round.Outstanding, "结清后轮未结清恰为 0（无负值/无残留正数）")
		_, credited, err := model.GetActiveCreditSnapshot(22)
		require.NoError(t, err)
		assert.False(t, credited, "结清后撤标")
		assert.EqualValues(t, 2, t003bAuditCount(t, logDB), "两笔成功回款各 1 条审计")

		apiRows := t014bRecords(t, 22)
		require.Len(t, apiRows, 2)
		var pendingRow *creditRecordRow
		for i := range apiRows {
			if apiRows[i].BusinessNo != nil && *apiRows[i].BusinessNo == "P-B-2" {
				pendingRow = &apiRows[i]
			}
		}
		require.NotNil(t, pendingRow, "records API 应返回第二笔回款 P-B-2")
		assert.Equal(t, t014bResidualB, pendingRow.PendingAmount, "records API 待处理余额保留 2.7755575615628914e-17，不抹零")
		assert.Less(t, math.Abs(pendingRow.PendingAmount), 1e-9, "records API 残差 <1e-9")
	})
}
