package service

import (
	"context"
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

const (
	// creditSnapshotRetentionDays 授信快照必须覆盖 VIP 回填的 90 个完整自然日和当天，
	// 不能随 30 天热窗同步删除。
	creditSnapshotRetentionDays = 90
	creditSnapshotCleanupBatch  = 3000
)

// CreditSnapshotCleanupPayload 是 credit_snapshot_cleanup 任务的 payload（无参数）。
type CreditSnapshotCleanupPayload struct{}

// CreditSnapshotCleanupResult 是任务结果。
type CreditSnapshotCleanupResult struct {
	ExpiredSnapshots int64 `json:"expired_snapshots"`
	FinishedAt       int64 `json:"finished_at"`
}

type creditSnapshotCleanupHandler struct{}

func (creditSnapshotCleanupHandler) Type() string {
	return model.SystemTaskTypeCreditSnapshotCleanup
}

func (creditSnapshotCleanupHandler) Run(ctx context.Context, task *model.SystemTask, runnerID string) {
	runCreditSnapshotCleanupTaskWithClock(ctx, task, runnerID, common.GetTimestamp(), model.LogArchiveRoutingAvailable)
}

// runCreditSnapshotCleanupTaskWithClock 清理 90 天前且已迁入冷表、热表不再持有的授信快照。
// 仅从日志冷表迁移完成（archiveAvailable=true）后执行，避免误删仍由热表持有的快照。
func runCreditSnapshotCleanupTaskWithClock(ctx context.Context, task *model.SystemTask, runnerID string, now int64, archiveAvailable func() bool) {
	if archiveAvailable == nil || !archiveAvailable() {
		finishCreditSnapshotCleanupSkipped(task, runnerID, "log_archive_read_enabled is off")
		return
	}
	cutoff := model.LogTodayStartUnix(now) - creditSnapshotRetentionDays*model.LogSecondsPerDay
	var expired int64
	for {
		if err := ctx.Err(); err != nil {
			failSystemTask(task, runnerID, err)
			return
		}
		if archiveAvailable != nil && !archiveAvailable() {
			finishCreditSnapshotCleanupSkipped(task, runnerID, "log_archive_read_enabled is off")
			return
		}
		deleted, err := model.DeleteArchivedCreditSnapshotBatch(ctx, cutoff, creditSnapshotCleanupBatch)
		if err != nil {
			failSystemTask(task, runnerID, fmt.Errorf("清理过期授信快照: %w", err))
			return
		}
		expired += deleted
		if deleted < creditSnapshotCleanupBatch {
			break
		}
	}
	result := CreditSnapshotCleanupResult{
		ExpiredSnapshots: expired,
		FinishedAt:       common.GetTimestamp(),
	}
	if err := model.FinishSystemTask(task.TaskID, runnerID, model.SystemTaskStatusSucceeded, result, ""); err != nil {
		logSystemTaskLockError(ctx, task, err)
	}
}

func finishCreditSnapshotCleanupSkipped(task *model.SystemTask, runnerID string, reason string) {
	result := CreditSnapshotCleanupResult{
		ExpiredSnapshots: 0,
		FinishedAt:       common.GetTimestamp(),
	}
	if err := model.FinishSystemTask(task.TaskID, runnerID, model.SystemTaskStatusSucceeded, result, reason); err != nil {
		logSystemTaskLockError(context.Background(), task, err)
	}
}
