package controller

import (
	"fmt"
	"net/http"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func seedAdmin64QuotaUser(t *testing.T, db *gorm.DB, username string, quota int64) *model.User {
	t.Helper()
	require.True(t, common.QuotaFitsInt(quota), "test quota must fit platform int")
	total := quota
	user := model.User{
		Username: username, Password: "password", Role: common.RoleCommonUser,
		Status: common.UserStatusEnabled, Group: "default", AuthVersion: 1,
		Quota: int(quota), TotalQuota: &total,
	}
	require.NoError(t, db.Create(&user).Error)
	return &user
}

func adminQuotaLogs(t *testing.T, db *gorm.DB, userId int) []model.Log {
	t.Helper()
	var logs []model.Log
	require.NoError(t, db.Where(
		"user_id = ? AND type = ? AND operation_type = ?",
		userId, model.LogTypeManage, model.OperationTypeQuota,
	).Order("id").Find(&logs).Error)
	return logs
}

func setAdminQuotaTestPrice(t *testing.T, price float64) {
	t.Helper()
	previous := operation_setting.Price
	operation_setting.Price = price
	t.Cleanup(func() { operation_setting.Price = previous })
}

func TestManageUserLargeRechargeAndGiftUse64BitAndWriteSingleLog(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	setAdminQuotaTestPrice(t, 1)
	user := seedAdmin64QuotaUser(t, db, "admin64-recharge-gift", 1_000_000)

	recorder := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"add","quota_type":"充值","recharge_amount":250000,"ratio":1}`,
		user.Id))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), `"success":true`)

	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.EqualValues(t, int64(125_001_000_000), updated.Quota)
	require.NotNil(t, updated.TotalQuota)
	assert.EqualValues(t, int64(125_001_000_000), *updated.TotalQuota)

	logs := adminQuotaLogs(t, db, user.Id)
	require.Len(t, logs, 1, "大额充值必须仍是一条记录")
	assert.EqualValues(t, int64(125_000_000_000), logs[0].Quota)
	require.NotNil(t, logs[0].QuotaType)
	assert.Equal(t, model.QuotaTypeRecharge, *logs[0].QuotaType)
	require.NotNil(t, logs[0].RechargeInputAmount)
	assert.InDelta(t, 250000.0, *logs[0].RechargeInputAmount, 1e-9)
	require.NotNil(t, logs[0].BeforeQuota)
	assert.EqualValues(t, int64(1_000_000), *logs[0].BeforeQuota)
	require.NotNil(t, logs[0].AfterQuota)
	assert.EqualValues(t, int64(125_001_000_000), *logs[0].AfterQuota)

	recorder = performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"add","quota_type":"赠送","recharge_amount":250000,"ratio":1}`,
		user.Id))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), `"success":true`)

	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.EqualValues(t, int64(250_001_000_000), updated.Quota)
	logs = adminQuotaLogs(t, db, user.Id)
	require.Len(t, logs, 2, "大额赠送也必须仍是一条记录")
	require.NotNil(t, logs[1].QuotaType)
	assert.Equal(t, model.QuotaTypeGift, *logs[1].QuotaType)
	assert.EqualValues(t, int64(125_000_000_000), logs[1].Quota)
}

func TestManageUserLargeCreditGrantAndReversalUse64Bit(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	require.NoError(t, db.AutoMigrate(&model.CreditRecord{}))
	tCreditV5SetFreeze(t, "")
	setAdminQuotaTestPrice(t, 1)
	user := seedAdmin64QuotaUser(t, db, "admin64-credit", 1_000_000)

	recorder := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"add","quota_type":"授信","recharge_amount":250000,"ratio":1}`,
		user.Id))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), `"success":true`)

	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.EqualValues(t, int64(125_001_000_000), updated.Quota)

	var credits []model.CreditRecord
	require.NoError(t, db.Where("user_id = ?", user.Id).Order("id").Find(&credits).Error)
	require.Len(t, credits, 1)
	assert.Equal(t, model.CreditRecordTypeCredit, credits[0].Type)
	assert.Equal(t, 1, credits[0].CycleNo)
	assert.InDelta(t, 250000.0, credits[0].Amount, 1e-9)
	assert.EqualValues(t, int64(125_000_000_000), credits[0].QuotaDelta)

	logs := adminQuotaLogs(t, db, user.Id)
	require.Len(t, logs, 1)
	assert.EqualValues(t, int64(125_000_000_000), logs[0].Quota)
	require.NotNil(t, logs[0].QuotaType)
	assert.Equal(t, model.QuotaTypeCredit, *logs[0].QuotaType)

	recorder = performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","quota_type":"授信","recharge_amount":125000}`,
		user.Id))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), `"success":true`)

	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.EqualValues(t, int64(62_501_000_000), updated.Quota)

	require.NoError(t, db.Where("user_id = ?", user.Id).Order("id").Find(&credits).Error)
	require.Len(t, credits, 2)
	assert.Equal(t, model.CreditRecordTypeCredit, credits[1].Type)
	assert.Equal(t, 1, credits[1].CycleNo)
	assert.InDelta(t, -125000.0, credits[1].Amount, 1e-9)
	assert.EqualValues(t, int64(-62_500_000_000), credits[1].QuotaDelta)

	logs = adminQuotaLogs(t, db, user.Id)
	require.Len(t, logs, 2)
	assert.EqualValues(t, int64(-62_500_000_000), logs[1].Quota)
	require.NotNil(t, logs[1].QuotaType)
	assert.Equal(t, model.QuotaTypeCredit, *logs[1].QuotaType)
	require.NotNil(t, logs[1].RechargeInputAmount)
	assert.InDelta(t, -125000.0, *logs[1].RechargeInputAmount, 1e-9)
}

func TestManageUserLargeSubtractAndOverrideUse64Bit(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	setAdminQuotaTestPrice(t, 1)
	user := seedAdmin64QuotaUser(t, db, "admin64-subtract-override", 200_000_000_000)

	recorder := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","value":125000000000,"quota_type":"充值","recharge_amount":250000}`,
		user.Id))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), `"success":true`)

	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.EqualValues(t, int64(75_000_000_000), updated.Quota)
	logs := adminQuotaLogs(t, db, user.Id)
	require.Len(t, logs, 1)
	assert.EqualValues(t, int64(-125_000_000_000), logs[0].Quota)
	require.NotNil(t, logs[0].QuotaType)
	assert.Equal(t, model.QuotaTypeRecharge, *logs[0].QuotaType)

	recorder = performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"override","value":150000000000}`,
		user.Id))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), `"success":true`)

	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.EqualValues(t, int64(150_000_000_000), updated.Quota)
	logs = adminQuotaLogs(t, db, user.Id)
	require.Len(t, logs, 2)
	assert.EqualValues(t, int64(75_000_000_000), logs[1].Quota)
	assert.Nil(t, logs[1].QuotaType)
	require.NotNil(t, logs[1].BeforeQuota)
	assert.EqualValues(t, int64(75_000_000_000), *logs[1].BeforeQuota)
	require.NotNil(t, logs[1].AfterQuota)
	assert.EqualValues(t, int64(150_000_000_000), *logs[1].AfterQuota)
}

func TestManageUserAdminQuotaRejectsAboveSafeLimitWithoutChanges(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	setAdminQuotaTestPrice(t, 1)
	user := seedAdmin64QuotaUser(t, db, "admin64-limit", 1_000_000)

	recorder := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"add","quota_type":"充值","recharge_amount":18014398510,"ratio":1}`,
		user.Id))
	assert.NotContains(t, recorder.Body.String(), `"success":true`)

	recorder = performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"add","quota_type":"赠送","recharge_amount":18014398510,"ratio":1}`,
		user.Id))
	assert.NotContains(t, recorder.Body.String(), `"success":true`)

	recorder = performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"override","value":%d}`,
		user.Id, common.MaxAdminQuota+1))
	assert.Equal(t, http.StatusBadRequest, recorder.Code)

	recorder = performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"subtract","value":%d,"quota_type":"充值","recharge_amount":250000}`,
		user.Id, common.MaxAdminQuota+1))
	assert.Equal(t, http.StatusBadRequest, recorder.Code)

	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.EqualValues(t, int64(1_000_000), updated.Quota)
	assert.Empty(t, adminQuotaLogs(t, db, user.Id))
}

func TestManageUserLargeRechargeAllowedWhileCreditIsFrozen(t *testing.T) {
	db := setupManageUserTestDBEnabled(t)
	tCreditV5SetFreeze(t, "true")
	setAdminQuotaTestPrice(t, 1)
	user := seedAdmin64QuotaUser(t, db, "admin64-frozen-recharge", 1_000_000)

	recorder := performManageUserRequest(t, fmt.Sprintf(
		`{"id":%d,"action":"add_quota","mode":"add","quota_type":"充值","recharge_amount":250000,"ratio":1}`,
		user.Id))
	require.Equal(t, http.StatusOK, recorder.Code)
	require.Contains(t, recorder.Body.String(), `"success":true`)

	var updated model.User
	require.NoError(t, db.First(&updated, user.Id).Error)
	assert.EqualValues(t, int64(125_001_000_000), updated.Quota)
}
