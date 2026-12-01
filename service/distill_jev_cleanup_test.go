package service

import (
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Jev 调用记录过期清理：只删超过保留天数的记录；保留天数为 0 时永久保留；
// 过期行多于一批时要分批删完。

func seedJevCallsAt(t *testing.T, at time.Time, n int, requestPrefix string) {
	t.Helper()
	rows := make([]model.DistillJevCall, n)
	for i := range rows {
		rows[i] = model.DistillJevCall{UserId: 1, RequestId: requestPrefix, Outcome: "success", CreatedAt: at}
	}
	require.NoError(t, model.DB.CreateInBatches(rows, 500).Error)
}

func countJevCalls(t *testing.T, requestID string) int64 {
	t.Helper()
	var n int64
	require.NoError(t, model.DB.Model(&model.DistillJevCall{}).Where("request_id = ?", requestID).Count(&n).Error)
	return n
}

func withJevCallRetention(t *testing.T, days int) {
	t.Helper()
	withDistillTestSetting(t, func(s *operation_setting.DistillDetectSetting) {
		s.JevCallRetentionDays = days
	})
}

func TestCleanupDeletesOnlyCallsOlderThanRetention(t *testing.T) {
	setupJevCallTestDB(t)
	withJevCallRetention(t, 90)
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.Local)
	seedJevCallsAt(t, now.AddDate(0, 0, -91), 3, "expired")
	seedJevCallsAt(t, now.AddDate(0, 0, -89), 2, "kept")
	seedJevCallsAt(t, now, 1, "today")

	deleted := CleanupExpiredDistillJevCalls(now, 0)

	assert.Equal(t, int64(3), deleted)
	assert.Equal(t, int64(0), countJevCalls(t, "expired"))
	assert.Equal(t, int64(2), countJevCalls(t, "kept"))
	assert.Equal(t, int64(1), countJevCalls(t, "today"))

	// 设置页要显示「上次清理：时间，删除 N 条」。
	last := GetDistillJevCleanupLastRun()
	require.NotNil(t, last)
	assert.Equal(t, int64(3), last.Deleted)
	assert.Equal(t, 90, last.RetentionDays)
	assert.Equal(t, now.Format(time.RFC3339), last.RanAt)
	assert.Empty(t, last.Error)
}

// 保留天数为 0（永久保留）时不清理，也不写清理结果。
func TestCleanupRecordsNothingWhenRetentionIsZero(t *testing.T) {
	setupJevCallTestDB(t)
	withJevCallRetention(t, 0)
	CleanupExpiredDistillJevCalls(time.Now(), 0)
	assert.Nil(t, GetDistillJevCleanupLastRun())
}

// 是否该清理以库里记录的上次清理时间为准：进程重启后不会立刻再清一遍。
func TestCleanupDueFollowsThePersistedLastRun(t *testing.T) {
	setupJevCallTestDB(t)
	withJevCallRetention(t, 90)
	now := time.Date(2026, 11, 30, 12, 0, 0, 0, time.Local)

	assert.True(t, distillJevCleanupDue(now), "never cleaned: clean now")

	CleanupExpiredDistillJevCalls(now, 0)
	assert.False(t, distillJevCleanupDue(now.Add(5*time.Hour)), "within 6h of the recorded run: skip")
	assert.True(t, distillJevCleanupDue(now.Add(6*time.Hour)), "6h after the recorded run: clean")
}

func TestCleanupKeepsEverythingWhenRetentionIsZero(t *testing.T) {
	setupJevCallTestDB(t)
	withJevCallRetention(t, 0)
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.Local)
	seedJevCallsAt(t, now.AddDate(-3, 0, 0), 4, "ancient")

	assert.Equal(t, int64(0), CleanupExpiredDistillJevCalls(now, 0))
	assert.Equal(t, int64(4), countJevCalls(t, "ancient"))
}

// 过期行超过一批（5000）时必须循环删完，不能只删第一批。
func TestCleanupDeletesAcrossMultipleBatches(t *testing.T) {
	setupJevCallTestDB(t)
	withJevCallRetention(t, 30)
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.Local)
	seedJevCallsAt(t, now.AddDate(0, 0, -40), distillJevCleanupBatchSize+1200, "expired")
	seedJevCallsAt(t, now.AddDate(0, 0, -1), 5, "kept")

	deleted := CleanupExpiredDistillJevCalls(now, 0)

	assert.Equal(t, int64(distillJevCleanupBatchSize+1200), deleted)
	assert.Equal(t, int64(0), countJevCalls(t, "expired"))
	assert.Equal(t, int64(5), countJevCalls(t, "kept"))
}

// 单批删除只删 batchSize 行，且只删过期的。
func TestDeleteDistillJevCallsBeforeRespectsBatchSize(t *testing.T) {
	setupJevCallTestDB(t)
	now := time.Date(2026, 11, 27, 12, 0, 0, 0, time.Local)
	seedJevCallsAt(t, now.AddDate(0, 0, -10), 7, "expired")
	seedJevCallsAt(t, now, 3, "kept")

	n, err := model.DeleteDistillJevCallsBefore(now.AddDate(0, 0, -1), 5)
	require.NoError(t, err)
	assert.Equal(t, int64(5), n)
	assert.Equal(t, int64(2), countJevCalls(t, "expired"))
	assert.Equal(t, int64(3), countJevCalls(t, "kept"))
}

// 改版前存过 1 天的配置：按下限 2 天清理，前一天的数据要留给零点后的补查。
func TestCleanupTreatsOneDayRetentionAsTwoDays(t *testing.T) {
	setupJevCallTestDB(t)
	withJevCallRetention(t, 1)
	now := time.Date(2026, 11, 30, 0, 15, 0, 0, time.Local)
	seedJevCallsAt(t, time.Date(2026, 11, 29, 0, 5, 0, 0, time.Local), 2, "yesterday")
	seedJevCallsAt(t, time.Date(2026, 11, 27, 12, 0, 0, 0, time.Local), 3, "old")

	deleted := CleanupExpiredDistillJevCalls(now, 0)

	assert.Equal(t, int64(3), deleted)
	assert.Equal(t, int64(2), countJevCalls(t, "yesterday"), "yesterday must survive for the catch-up check")
	assert.Equal(t, int64(0), countJevCalls(t, "old"))
}
