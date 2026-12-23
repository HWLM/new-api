package controller

// R-001 TC-019 补缺：历史回填 → 旧欠款回款 端到端组合用例（测试A，2026-12-17）。
//
// 场景（契约 §2.5/§3/§5，验收清单-授信-测试A.md TC-019）：
// 历史期初：U1 授信 200（cycle0）+ 回款 120（cycle0，applied=NULL 历史行）→ 历史未结清=80；
// T-011 确认回填（cycle_no 0→1）→ 启用 → 回款 30 → 新 type=2 行 applied=30、未结清=50、
// 不触发 type=3 结清事件；历史回款行按 COALESCE(applied,amount)=120 全额核销口径。
//
// 复用既有 fixture：setupR001ConfirmationDB / r001ConfSeedCredit / r001ConfPost（T-011）
// 与 r001Post（T-003 回款入口，credit_stats_r001_test.go）。不改既有测试文件、不改生产。
// T-016 兼容：流程含 enable=true，T-016 挂接后冻结门禁对已启用态放行，本用例无需改。

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestT019ABackfillThenRepayOldDebt(t *testing.T) {
	db := setupR001ConfirmationDB(t)
	r001SeedUser(t, db, 1, common.RoleCommonUser)

	// 历史期初：授信 200、回款 120（历史行 applied=NULL），均为 cycle0
	r001ConfSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 200, 0)
	r001ConfSeedCredit(t, db, 1, model.CreditRecordTypeRepayment, 120, 0)

	// freeze → 版本；confirm [1] → 回填
	_, resp := r001ConfPost(t, db, "/api/credit_stats/confirmation/freeze", "{}")
	versionJSON, err := json.Marshal(resp["data"].(map[string]interface{})["version"])
	require.NoError(t, err)
	code, _ := r001ConfPost(t, db, "/api/credit_stats/confirmation/confirm",
		fmt.Sprintf(`{"version":%s,"user_ids":[1]}`, versionJSON))
	require.Equal(t, http.StatusOK, code)

	// 回填后：两行 cycle_no 均=1；历史回款 applied 仍 NULL（COALESCE 口径=120）
	var backfilled []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", 1).Order("id").Find(&backfilled).Error)
	require.Len(t, backfilled, 2)
	assert.Equal(t, 1, backfilled[0].CycleNo, "历史授信行应回填为轮 1")
	assert.Equal(t, 1, backfilled[1].CycleNo, "历史回款行应回填为轮 1")
	assert.Nil(t, backfilled[1].AppliedAmount, "历史回款行 applied 保持 NULL（COALESCE 口径全额核销）")

	// 启用（含 T-016 兼容：enable=true 后回款不受冻结门禁拦）
	code, _ = r001ConfPost(t, db, "/api/credit_stats/confirmation/enable", "{}")
	require.Equal(t, http.StatusOK, code)

	// 旧欠款回款 30
	w, repayResp := r001Post(t, db, "/api/credit_stats/repayment",
		`{"user_id":1,"amount":30,"business_no":"R-019-30"}`, 1, common.RoleAdminUser)
	require.Equal(t, http.StatusOK, w.Code, "回款应成功: %v", repayResp)

	// 断言：新 type=2 行 applied=30、cycle=1；无 type=3；未结清=200-120-30=50
	var rows []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", 1).Order("id").Find(&rows).Error)
	require.Len(t, rows, 3, "回款后应恰 3 行（授信+历史回款+新回款）")
	newRepay := rows[2]
	assert.Equal(t, model.CreditRecordTypeRepayment, newRepay.Type)
	assert.InDelta(t, 30, newRepay.Amount, 1e-9)
	require.NotNil(t, newRepay.AppliedAmount)
	assert.InDelta(t, 30, *newRepay.AppliedAmount, 1e-9, "核销 30 落当前轮")
	assert.Equal(t, 1, newRepay.CycleNo, "回款核销回填后的轮 1")
	require.NotNil(t, newRepay.BusinessNo)
	assert.Equal(t, "R-019-30", *newRepay.BusinessNo)

	for _, r := range rows {
		assert.NotEqual(t, model.CreditRecordTypeSettle, r.Type, "未结清 50>0 不得产生结清事件")
	}

	var outstanding float64
	require.NoError(t, db.Model(&model.CreditRecord{}).
		Select("COALESCE(SUM(CASE WHEN type = ? THEN amount ELSE 0 END), 0) - "+
			"COALESCE(SUM(CASE WHEN type = ? THEN COALESCE(applied_amount, amount) ELSE 0 END), 0)",
			model.CreditRecordTypeCredit, model.CreditRecordTypeRepayment).
		Where("user_id = ? AND cycle_no = ?", 1, 1).
		Scan(&outstanding).Error)
	assert.InDelta(t, 50, outstanding, 1e-9, "未结清=200-120-30=50（历史行按 COALESCE 全额核销）")
}

// 可选补充：回填启用后超额回款——核销封顶当前轮未结清、同事务结清、超额不跨轮。
func TestT019ABackfillThenExcessRepayCapsAtOutstanding(t *testing.T) {
	db := setupR001ConfirmationDB(t)
	r001SeedUser(t, db, 1, common.RoleCommonUser)

	r001ConfSeedCredit(t, db, 1, model.CreditRecordTypeCredit, 200, 0)
	r001ConfSeedCredit(t, db, 1, model.CreditRecordTypeRepayment, 120, 0)

	_, resp := r001ConfPost(t, db, "/api/credit_stats/confirmation/freeze", "{}")
	versionJSON, err := json.Marshal(resp["data"].(map[string]interface{})["version"])
	require.NoError(t, err)
	code, _ := r001ConfPost(t, db, "/api/credit_stats/confirmation/confirm",
		fmt.Sprintf(`{"version":%s,"user_ids":[1]}`, versionJSON))
	require.Equal(t, http.StatusOK, code)
	code, _ = r001ConfPost(t, db, "/api/credit_stats/confirmation/enable", "{}")
	require.Equal(t, http.StatusOK, code)

	// 未结清=80，超额回款 100 → applied=80、同事务 type=3、待处理派生 20
	w, repayResp := r001Post(t, db, "/api/credit_stats/repayment",
		`{"user_id":1,"amount":100,"business_no":"R-019-100"}`, 1, common.RoleAdminUser)
	require.Equal(t, http.StatusOK, w.Code, "超额回款应成功: %v", repayResp)

	var rows []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", 1).Order("id").Find(&rows).Error)
	require.Len(t, rows, 4, "授信+历史回款+新回款+结清事件")
	newRepay := rows[2]
	require.NotNil(t, newRepay.AppliedAmount)
	assert.InDelta(t, 80, *newRepay.AppliedAmount, 1e-9, "核销封顶未结清 80")
	assert.Equal(t, model.CreditRecordTypeSettle, rows[3].Type, "恰结清应产生同事务结清事件")
	assert.Equal(t, 1, rows[3].CycleNo)

	var outstanding float64
	require.NoError(t, db.Model(&model.CreditRecord{}).
		Select("COALESCE(SUM(CASE WHEN type = ? THEN amount ELSE 0 END), 0) - "+
			"COALESCE(SUM(CASE WHEN type = ? THEN COALESCE(applied_amount, amount) ELSE 0 END), 0)",
			model.CreditRecordTypeCredit, model.CreditRecordTypeRepayment).
		Where("user_id = ? AND cycle_no = ?", 1, 1).
		Scan(&outstanding).Error)
	assert.InDelta(t, 0, outstanding, 1e-9, "轮 1 未结清归零（不出现负数）")
}
