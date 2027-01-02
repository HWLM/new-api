package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 管理员按历史日期筛选额度历史时，查询窗结束后的额度变动也必须计入 newerDelta，
// 否则用当前额度倒推的历史区间余额会整体偏移。
func TestGetUserQuotaHistoryHistoricalRangeIncludesPostRangeDelta(t *testing.T) {
	db := setupManageUserTestDB(t)
	user := model.User{
		Username: "quota-balance-user", Password: "password",
		Role: common.RoleCommonUser, Status: common.UserStatusEnabled,
		Group: "default", Quota: 1000, AffCode: "quotabal1",
	}
	require.NoError(t, db.Create(&user).Error)

	now := time.Now().Unix()
	rangeStart := now - 10*86400
	rangeEnd := now - 9*86400
	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{UserId: user.Id, Type: model.LogTypeConsume, Quota: 100, Content: "in-range", CreatedAt: rangeStart + 10},
		{UserId: user.Id, Type: model.LogTypeConsume, Quota: 50, Content: "after-range", CreatedAt: now - 3600},
	}).Error)

	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Params = gin.Params{{Key: "id", Value: strconv.Itoa(user.Id)}}
	c.Set("role", common.RoleRootUser)
	c.Request = httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/api/user/%d/quota-history?start_timestamp=%d&end_timestamp=%d&p=1&page_size=10",
			user.Id, rangeStart, rangeEnd), nil)
	GetUserQuotaHistory(c)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	var body struct {
		Success bool `json:"success"`
		Data    struct {
			Items []struct {
				Content     string `json:"content"`
				BeforeQuota *int64 `json:"before_quota"`
				AfterQuota  *int64 `json:"after_quota"`
			} `json:"items"`
		} `json:"data"`
	}
	require.NoError(t, common.Unmarshal(recorder.Body.Bytes(), &body))
	require.True(t, body.Success, recorder.Body.String())
	require.Len(t, body.Data.Items, 1)
	item := body.Data.Items[0]
	assert.Equal(t, "in-range", item.Content)
	require.NotNil(t, item.BeforeQuota)
	require.NotNil(t, item.AfterQuota)
	assert.EqualValues(t, 1050, *item.AfterQuota, "当前额度 1000 - 区间结束后的变动(-50)")
	assert.EqualValues(t, 1150, *item.BeforeQuota)
}
