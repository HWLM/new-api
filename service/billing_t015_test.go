package service

import (
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func t015Context() *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(nil)
	c.Request = httptest.NewRequest("GET", "/", nil)
	return c
}

func TestT015EnsureCreditSnapshotReusesRequestSnapshot(t *testing.T) {
	require.NoError(t, model.DB.AutoMigrate(&model.CreditRecord{}))
	userID := 910015
	require.NoError(t, model.DB.Where("user_id = ?", userID).Delete(&model.CreditRecord{}).Error)
	t.Cleanup(func() { model.DB.Where("user_id = ?", userID).Delete(&model.CreditRecord{}) })
	require.NoError(t, model.DB.Create(&model.CreditRecord{UserId: userID, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100}).Error)

	c := t015Context()
	info := &relaycommon.RelayInfo{UserId: userID}
	EnsureCreditSnapshot(c, info)
	assert.Equal(t, 1, info.CreditCycleNo)
	assert.True(t, info.CreditedAtStart)
	assert.True(t, info.CreditSnapshotCaptured)

	// The user's active round changes after the request snapshot; a second call must not re-read it.
	settledCycle := 1
	require.NoError(t, model.DB.Create(&model.CreditRecord{UserId: userID, Type: model.CreditRecordTypeSettle, CycleNo: 1, SettleKey: &settledCycle}).Error)
	require.NoError(t, model.DB.Create(&model.CreditRecord{UserId: userID, Type: model.CreditRecordTypeCredit, CycleNo: 2, Amount: 50}).Error)
	EnsureCreditSnapshot(c, info)
	assert.Equal(t, 1, info.CreditCycleNo)
	snapshotValue, ok := c.Get(common.CreditSnapshotContextKey)
	require.True(t, ok)
	snapshot, ok := snapshotValue.(relaycommon.CreditSnapshot)
	require.True(t, ok)
	assert.Equal(t, 1, snapshot.CycleNo)
}

func TestT015EnsureCreditSnapshotFailureMarksAndDoesNotBlock(t *testing.T) {
	previousDB := model.DB
	require.NoError(t, previousDB.AutoMigrate(&model.CreditRecord{}))
	userID := 910016
	require.NoError(t, previousDB.Where("user_id = ?", userID).Delete(&model.CreditRecord{}).Error)
	require.NoError(t, previousDB.Create(&model.CreditRecord{UserId: userID, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100}).Error)
	brokenDB, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	model.DB = brokenDB // no credit_records table: exercise the lookup failure path.
	t.Cleanup(func() {
		model.DB = previousDB
		_ = previousDB.Where("user_id = ?", userID).Delete(&model.CreditRecord{}).Error
		sqlDB, dbErr := brokenDB.DB()
		if dbErr == nil {
			_ = sqlDB.Close()
		}
	})

	c := t015Context()
	info := &relaycommon.RelayInfo{UserId: userID}
	EnsureCreditSnapshot(c, info)
	assert.True(t, info.CreditSnapshotCaptureFailed)
	assert.False(t, info.CreditSnapshotCaptured)
	assert.True(t, c.GetBool(common.CreditSnapshotCaptureFailedContextKey))

	// A later database recovery must not retry or replace the failure marker with the current round.
	model.DB = previousDB
	EnsureCreditSnapshot(c, info)
	assert.True(t, info.CreditSnapshotCaptureFailed)
	assert.False(t, info.CreditSnapshotCaptured)
	_, ok := c.Get(common.CreditSnapshotContextKey)
	assert.False(t, ok)
}

func TestT015CaptureFailedPersistsToTaskOther(t *testing.T) {
	privateData := model.TaskPrivateData{CreditSnapshot: &relaycommon.CreditSnapshot{CaptureFailed: true}}
	serialized, err := common.Marshal(privateData)
	require.NoError(t, err)
	assert.Contains(t, string(serialized), `"capture_failed":true`)

	task := &model.Task{PrivateData: privateData}
	other := taskBillingOther(task)
	assert.Equal(t, true, other["credit_snapshot_capture_failed"])
	snapshot, ok := other["credit_snapshot"].(relaycommon.CreditSnapshot)
	require.True(t, ok)
	assert.True(t, snapshot.CaptureFailed)
}

func TestT015EnsureCreditSnapshotWithoutContextUsesRelayInfoMemo(t *testing.T) {
	require.NoError(t, model.DB.AutoMigrate(&model.CreditRecord{}))
	userID := 910017
	require.NoError(t, model.DB.Where("user_id = ?", userID).Delete(&model.CreditRecord{}).Error)
	t.Cleanup(func() { model.DB.Where("user_id = ?", userID).Delete(&model.CreditRecord{}) })
	require.NoError(t, model.DB.Create(&model.CreditRecord{UserId: userID, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100}).Error)

	info := &relaycommon.RelayInfo{UserId: userID}
	EnsureCreditSnapshot(nil, info)
	assert.True(t, info.CreditSnapshotCaptured)
	assert.Equal(t, 1, info.CreditCycleNo)

	cycle := 1
	require.NoError(t, model.DB.Create(&model.CreditRecord{UserId: userID, Type: model.CreditRecordTypeSettle, CycleNo: 1, SettleKey: &cycle}).Error)
	require.NoError(t, model.DB.Create(&model.CreditRecord{UserId: userID, Type: model.CreditRecordTypeCredit, CycleNo: 2, Amount: 50}).Error)
	EnsureCreditSnapshot(nil, info)
	assert.Equal(t, 1, info.CreditCycleNo)
}

func TestT015RelayInfoSnapshotAndUncreditedMemo(t *testing.T) {
	require.NoError(t, model.DB.AutoMigrate(&model.CreditRecord{}))
	userID := 910019
	require.NoError(t, model.DB.Where("user_id = ?", userID).Delete(&model.CreditRecord{}).Error)
	t.Cleanup(func() { model.DB.Where("user_id = ?", userID).Delete(&model.CreditRecord{}) })

	// A previously captured RelayInfo snapshot is copied into the context without re-querying.
	c := t015Context()
	info := &relaycommon.RelayInfo{UserId: userID, CreditCycleNo: 5, CreditedAtStart: true}
	EnsureCreditSnapshot(c, info)
	assert.True(t, info.CreditSnapshotCaptured)
	snapshotValue, ok := c.Get(common.CreditSnapshotContextKey)
	require.True(t, ok)
	snapshot, ok := snapshotValue.(relaycommon.CreditSnapshot)
	require.True(t, ok)
	assert.Equal(t, 5, snapshot.CycleNo)

	// A captured non-credit result (cycle 0 / false) must also be memoized.
	nonCredited := &relaycommon.RelayInfo{UserId: userID}
	EnsureCreditSnapshot(nil, nonCredited)
	assert.True(t, nonCredited.CreditSnapshotCaptured)
	assert.False(t, nonCredited.CreditedAtStart)
	require.NoError(t, model.DB.Create(&model.CreditRecord{UserId: userID, Type: model.CreditRecordTypeCredit, CycleNo: 1, Amount: 100}).Error)
	EnsureCreditSnapshot(nil, nonCredited)
	assert.Equal(t, 0, nonCredited.CreditCycleNo)
	assert.False(t, nonCredited.CreditedAtStart)
}
