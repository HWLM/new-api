package controller

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func tCreditV5SetFreeze(t *testing.T, value string) {
	t.Helper()
	common.OptionMapRWMutex.Lock()
	previous, existed := common.OptionMap[model.CreditV5MutationFrozenOptionKey]
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	if value == "" {
		delete(common.OptionMap, model.CreditV5MutationFrozenOptionKey)
	} else {
		common.OptionMap[model.CreditV5MutationFrozenOptionKey] = value
	}
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		defer common.OptionMapRWMutex.Unlock()
		if existed {
			common.OptionMap[model.CreditV5MutationFrozenOptionKey] = previous
		} else {
			delete(common.OptionMap, model.CreditV5MutationFrozenOptionKey)
		}
	})
}

func tCreditV5PostJSON(t *testing.T, handler gin.HandlerFunc, body string) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodPost, "/", strings.NewReader(body))
	c.Request.Header.Set("Content-Type", "application/json")
	handler(c)
	return recorder
}

// TestCreditV5MutationFreezeBlocksCreditWriteEntries 验证迁移冻结窗口内，管理端授信写入口
// 在解析/读写业务数据之前就以 503 + 稳定业务码拒绝；非授信用户额度调整不在冻结范围。
func TestCreditV5MutationFreezeBlocksCreditWriteEntries(t *testing.T) {
	tCreditV5SetFreeze(t, "true")
	require.True(t, model.CreditV5MutationsFrozen())

	for name, handler := range map[string]gin.HandlerFunc{
		"repayment": CreateCreditRepayment,
		"disposal":  CreateCreditDisposal,
		"backfill":  CreateCreditBackfill,
	} {
		rec := tCreditV5PostJSON(t, handler, `{}`)
		assert.Equal(t, http.StatusServiceUnavailable, rec.Code, name)
		var body struct {
			Success bool   `json:"success"`
			Code    string `json:"code"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), name)
		assert.False(t, body.Success, name)
		assert.Equal(t, "CREDIT_V5_MUTATION_FROZEN", body.Code, name)
	}

	manageCredit := `{"id":1,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":100,"ratio":1}`
	rec := tCreditV5PostJSON(t, ManageUser, manageCredit)
	assert.Equal(t, http.StatusServiceUnavailable, rec.Code, "授信新增入口必须被冻结")

	tCreditV5SetFreeze(t, "")
	assert.False(t, model.CreditV5MutationsFrozen(), "清掉冻结开关后恢复")
}

func TestCreditV5MutationFreezeButtonRoundTrip(t *testing.T) {
	_, _ = t007bCSetup(t)
	tCreditV5SetFreeze(t, "")

	rec := tCreditV5PostJSON(t, SetCreditV5MutationFreeze, `{"frozen":true}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.True(t, model.CreditV5MutationsFrozen())

	// 模拟另一台实例的 OptionMap 还没刷新：授信写入口仍必须立即看到 DB 里的冻结值。
	common.OptionMapRWMutex.Lock()
	common.OptionMap[model.CreditV5MutationFrozenOptionKey] = "false"
	common.OptionMapRWMutex.Unlock()
	assert.True(t, model.CreditV5MutationsFrozen(), "冻结以数据库当前值为准，不能等各实例缓存刷新")

	rec = tCreditV5PostJSON(t, GetCreditV5MutationFreeze, ``)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.Contains(t, rec.Body.String(), `"frozen":true`)

	rec = tCreditV5PostJSON(t, SetCreditV5MutationFreeze, `{"frozen":false}`)
	require.Equal(t, http.StatusOK, rec.Code)
	assert.False(t, model.CreditV5MutationsFrozen())

	rec = tCreditV5PostJSON(t, SetCreditV5MutationFreeze, `{}`)
	assert.Contains(t, rec.Body.String(), `"success":false`, "缺少 frozen 不能当成解除冻结")
	assert.False(t, model.CreditV5MutationsFrozen())
}
