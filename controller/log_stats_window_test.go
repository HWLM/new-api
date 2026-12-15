package controller

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// setupLogStatTest 给 controller 级的统计用例准备独立的内存库。
// handler 本身不读登录态（AdminAuth 在路由层），所以直接调用即可。
func setupLogStatTest(t *testing.T) *gorm.DB {
	t.Helper()
	previousDB, previousLogDB := model.DB, model.LOG_DB
	previousMain, previousLog := common.MainDatabaseType(), common.LogDatabaseType()
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	require.NoError(t, db.AutoMigrate(&model.Log{}, &model.Channel{}))
	model.DB = db
	model.LOG_DB = db
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	t.Cleanup(func() {
		model.DB = previousDB
		model.LOG_DB = previousLogDB
		common.SetDatabaseTypes(previousMain, previousLog)
	})
	return db
}

// callLogsStat 走真实的 GetLogsStat 入口，返回 sub_quota。
func callLogsStat(t *testing.T, startTimestamp, endTimestamp int64) int {
	t.Helper()
	gin.SetMode(gin.TestMode)
	recorder := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(recorder)
	c.Request = httptest.NewRequest(http.MethodGet,
		fmt.Sprintf("/api/log/stat?start_timestamp=%d&end_timestamp=%d", startTimestamp, endTimestamp), nil)
	GetLogsStat(c)
	require.Equal(t, http.StatusOK, recorder.Code, recorder.Body.String())

	var payload struct {
		Success bool `json:"success"`
		Data    struct {
			SubQuota int `json:"sub_quota"`
		} `json:"data"`
	}
	require.NoError(t, common.UnmarshalJsonStr(recorder.Body.String(), &payload))
	require.True(t, payload.Success, recorder.Body.String())
	return payload.Data.SubQuota
}

// 从 controller 真实入口验证：前端默认参数（end = now+1h）必须被判为实时窗口、
// 走分钟桶缓存。
//
// 这是上一轮回归的守门用例：只测 model.SumUsedQuotaDefaultWindow 防不住
// 「handler 根本不进这个分支」——那次 bug 就是模型测试全绿、线上没生效。
func TestGetLogsStat_RealtimeWindowBucketed(t *testing.T) {
	db := setupLogStatTest(t)

	subTag := "subapi"
	require.NoError(t, db.Create(&model.Channel{Id: 4101, Type: 2, Key: "k", Tag: &subTag}).Error)

	now := time.Now().Unix()
	start := now - 7200 // 显式 start，避免跨零点时被默认窗口切掉
	insert := func(createdAt int64, quota int) {
		require.NoError(t, db.Create(&model.Log{
			UserId: 1, ChannelId: 4101, CreatedAt: createdAt, Type: model.LogTypeConsume, Quota: quota,
			Other: `{"cache_tokens":0,"cache_creation_tokens":0}`,
		}).Error)
	}

	// end = now + 1h，正是前端日志页的默认参数
	future := (now+3600)/60*60 + 10 // 落在「现在+1h」所在的那一分钟
	insert(now-60, 100)
	assert.Equal(t, 100, callLogsStat(t, start, future), "首次应实时聚合")

	insert(now-50, 50)
	assert.Equal(t, 100, callLogsStat(t, start, future+5),
		"同一分钟桶应命中缓存：说明 handler 走的是 DefaultWindow 分支")
	assert.Equal(t, 150, callLogsStat(t, start, future+61), "跨桶后应重新聚合")
}

// 显式历史 end 必须用精确边界：同一分钟内不同秒的两次查询不共用缓存，
// 所以第二次能看到新插入的行。如果被错误地桶化，第二次会停在旧值。
//
// 时间全部派生自一个固定基准，不依赖真实时钟，也不与实时段的行重叠。
func TestGetLogsStat_HistoryWindowExact(t *testing.T) {
	db := setupLogStatTest(t)

	subTag := "subapi"
	require.NoError(t, db.Create(&model.Channel{Id: 4201, Type: 2, Key: "k", Tag: &subTag}).Error)

	// 固定基准：30 天前取整到分钟，远离实时窗口，也与实时段的行不重叠
	base := time.Now().Add(-30 * 24 * time.Hour).Unix()
	base = base - base%60
	start := base - 3600
	historyEnd1 := base - 30
	historyEnd2 := base - 25

	insert := func(createdAt int64, quota int) {
		require.NoError(t, db.Create(&model.Log{
			UserId: 1, ChannelId: 4201, CreatedAt: createdAt, Type: model.LogTypeConsume, Quota: quota,
			Other: `{"cache_tokens":0,"cache_creation_tokens":0}`,
		}).Error)
	}

	insert(base-60, 200)
	first := callLogsStat(t, start, historyEnd1)
	assert.Equal(t, 200, first)

	insert(base-40, 70)
	second := callLogsStat(t, start, historyEnd2)
	assert.Equal(t, first+70, second,
		"历史窗口不做分钟桶：同分钟不同秒应重新聚合，能看到新行")
}
