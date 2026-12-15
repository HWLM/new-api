package controller

// BUG-056 批量接口「后端原子性」独立边界复核（测试B）。
//
// 定位：测试A 的 controller/pricing_group_batch_test.go 已交付四类功能验收
// （全成 / 非法字段 400 / RootAuth / 重复提交幂等），本文件不重复其用例、
// 也不修改其文件，只补原子性与异常输入的边界：
//   BD-01 事务中途失败（前两条写入已执行）→ 四键整体回滚、内存配置不派发；
//   BD-02 畸形请求体（空 body / 非法 JSON / 空对象 / JSON null / 类型错）→ 400 且四键不变；
//   BD-03 伪造凭据 → 401 且四键不变。
//
// 与测试A 的关键差异：她的非法输入用例证明的是「校验发生在写库之前」，
// 事务从未开启；BD-01 在事务内注入失败，证明「已有写入后仍整体回滚」。
//
// 端点：PUT /api/option/legacy-group-batch（optionRoute + RootAuth，
// router/api-router.go:287）→ controller/pricing_group_batch.go → model.UpdateOptionsBulk。
// 夹具复用测试A 的 setupPricingGroupBatchDB 等助手（同包），保证初始化方式一致。

import (
	"errors"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func batchBoundaryOldValues() map[string]string {
	return map[string]string{
		batchKeyGroupRatio:    `{"default":1}`,
		batchKeyUsableGroups:  `{"default":"默认"}`,
		batchKeyTopupRatio:    `{"default":1}`,
		batchKeyVisibleGroups: `{"default":["default"]}`,
	}
}

func batchBoundaryNewValues() map[string]string {
	return map[string]string{
		batchKeyGroupRatio:    `{"default":1,"vip":1.5}`,
		batchKeyUsableGroups:  `{"default":"默认","vip":"VIP"}`,
		batchKeyTopupRatio:    `{"default":1.2}`,
		batchKeyVisibleGroups: `{"default":["default","vip"]}`,
	}
}

// batchRuntimeJSON 采集四份旧运行时配置的 JSON 表示，用于断言失败路径不派发内存。
func batchRuntimeJSON() map[string]string {
	return map[string]string{
		batchKeyGroupRatio:    ratio_setting.GroupRatio2JSONString(),
		batchKeyUsableGroups:  setting.UserUsableGroups2JSONString(),
		batchKeyTopupRatio:    common.TopupGroupRatio2JSONString(),
		batchKeyVisibleGroups: ratio_setting.UserGroupVisibleGroups2JSONString(),
	}
}

// BD-01 事务中途失败必须整体回滚：在前两条 option 写入已执行后注入第 3 条失败，
// 断言四键全部保持旧值、每键单行、运行时配置未被派发、响应为 500。
func TestBug056BatchBoundaryMidTransactionFailureRollsBackAll(t *testing.T) {
	db := setupPricingGroupBatchDB(t)
	router := newBatchLegacyGroupRouter()
	rootToken := seedBatchUserWithToken(t, db, 810011, "qa056b-root", "qa056brootpat001", common.RoleRootUser)

	old := batchBoundaryOldValues()
	seedBatchOptionRows(t, db, old)

	// 确定性故障注入：batch 的 4 次 tx.Save 中第 3 次返回错误，
	// 此时前两条 UPDATE 已在同一事务内执行，用于验证回滚而非「未开始写」。
	updates := 0
	require.NoError(t, db.Callback().Update().Before("gorm:update").Register(
		"bug056_boundary_fail_third_update",
		func(tx *gorm.DB) {
			updates++
			if updates == 3 {
				tx.AddError(errors.New("bug056-injected-update-failure"))
			}
		},
	))
	t.Cleanup(func() {
		_ = db.Callback().Update().Remove("bug056_boundary_fail_third_update")
	})

	beforeRuntime := batchRuntimeJSON()
	newValues := batchBoundaryNewValues()
	body := batchPayload(
		newValues[batchKeyGroupRatio],
		newValues[batchKeyUsableGroups],
		newValues[batchKeyTopupRatio],
		newValues[batchKeyVisibleGroups],
	)

	code, resp := callBatchLegacyGroupOptions(t, router, rootToken, body)

	require.GreaterOrEqual(t, updates, 3, "注入点应已执行，确保失败发生在事务内而非校验阶段")
	require.Equal(t, http.StatusInternalServerError, code, "事务失败应返回 500：%v", resp)
	assert.Equal(t, false, resp["success"], "事务失败响应 success 应为 false")

	got := batchOptionValues(t, db)
	for _, key := range batchAllKeys {
		assert.Equal(t, old[key], got[key], "键 %s 必须回滚为旧值（前两条写入也不得残留）", key)
		assert.EqualValues(t, 1, batchOptionRowCount(t, db, key), "键 %s 回滚后应保持单行", key)
	}
	assert.Equal(t, beforeRuntime, batchRuntimeJSON(), "事务失败不得向运行时配置派发任何一件新值")
}

// BD-02 畸形请求体必须在写库前 400：空 body、非法 JSON、空对象、JSON null、
// 类型不符，且任何情况下四键保持旧值、不产生内存半写。
func TestBug056BatchBoundaryMalformedBodiesRejected(t *testing.T) {
	cases := []struct {
		name string
		body string
	}{
		{"空 body", ``},
		{"非法 JSON", `{"GroupRatio":`},
		{"空对象缺四字段", `{}`},
		{"四字段为 JSON null", `{"GroupRatio":null,"UserUsableGroups":null,"TopupGroupRatio":null,"UserGroupVisibleGroups":null}`},
		{"GroupRatio 为数组", `{"GroupRatio":[],"UserUsableGroups":{},"TopupGroupRatio":{},"UserGroupVisibleGroups":{}}`},
		{"UserUsableGroups 值非字符串", batchPayload(
			`{"default":1}`, `{"vip":1}`, `{"default":1}`, `{"default":["default"]}`)},
		{"TopupGroupRatio 为字符串", batchPayload(
			`{"default":1}`, `{"default":"默认"}`, `{"default":"1.2"}`, `{"default":["default"]}`)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			db := setupPricingGroupBatchDB(t)
			router := newBatchLegacyGroupRouter()
			rootToken := seedBatchUserWithToken(t, db, 810012, "qa056b-root2", "qa056brootpat002", common.RoleRootUser)

			old := batchBoundaryOldValues()
			seedBatchOptionRows(t, db, old)
			beforeRuntime := batchRuntimeJSON()

			code, resp := callBatchLegacyGroupOptions(t, router, rootToken, tc.body)

			require.Equal(t, http.StatusBadRequest, code, "畸形请求必须 400：%v", resp)
			assert.Equal(t, false, resp["success"], "响应 success 应为 false")

			got := batchOptionValues(t, db)
			for _, key := range batchAllKeys {
				assert.Equal(t, old[key], got[key], "键 %s 不得被畸形请求修改", key)
			}
			assert.Equal(t, beforeRuntime, batchRuntimeJSON(), "畸形请求不得修改运行时配置")
		})
	}
}

// BD-03 伪造凭据在 RootAuth 层即被拒绝：401，且四键与运行时配置不变。
func TestBug056BatchBoundaryForgedCredentialRejected(t *testing.T) {
	db := setupPricingGroupBatchDB(t)
	router := newBatchLegacyGroupRouter()

	old := batchBoundaryOldValues()
	seedBatchOptionRows(t, db, old)
	beforeRuntime := batchRuntimeJSON()

	newValues := batchBoundaryNewValues()
	body := batchPayload(
		newValues[batchKeyGroupRatio],
		newValues[batchKeyUsableGroups],
		newValues[batchKeyTopupRatio],
		newValues[batchKeyVisibleGroups],
	)
	code, resp := callBatchLegacyGroupOptions(t, router, "qa056b-forged-token", body)

	require.Equal(t, http.StatusUnauthorized, code, "伪造凭据必须 401：%v", resp)
	got := batchOptionValues(t, db)
	for _, key := range batchAllKeys {
		assert.Equal(t, old[key], got[key], "键 %s 在鉴权失败时不得被修改", key)
	}
	assert.Equal(t, beforeRuntime, batchRuntimeJSON(), "鉴权失败不得修改运行时配置")
}
