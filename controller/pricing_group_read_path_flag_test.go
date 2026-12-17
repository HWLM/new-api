package controller

import (
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/pricing_group_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 用户级定价分组接口必须带出 v4 读路径状态，供普通管理员判断是否渲染授权编辑器，
// 不能再依赖仅超管可读的 /api/option/。
func TestUserPricingGroupsAdminReportsPricingGroupV2Read(t *testing.T) {
	db := setupR001ControllerDB(t)
	seedR001Group(t, db, "g1", model.PricingGroupStatusEnabled, 1, 0)
	seedR001User(t, db, 1, "default", common.RoleCommonUser)
	seedR001Grant(t, db, 1, "g1", true, true, "", nil, nil)

	previous := pricing_group_setting.IsPricingGroupV2ReadEnabled()
	t.Cleanup(func() {
		pricing_group_setting.SetPricingGroupV2ReadEnabled(previous)
	})

	for _, enabled := range []bool{true, false} {
		pricing_group_setting.SetPricingGroupV2ReadEnabled(enabled)
		code, resp := callR001SettingsPage(t, 1)
		require.Equal(t, 200, code)
		require.Equal(t, true, resp["success"])
		assert.Equal(t, enabled, resp["pricing_group_v2_read"], resp)
	}
}
