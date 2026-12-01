package service

import (
	"fmt"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/bytedance/gopkg/util/gopool"
)

// Jev 调用记录（distill_jev_calls）的后台维护：过期清理 + 每日花费告警。
//
// 每天约 2.8 万行，不清理会无限增长。主节点每 6 小时按「保留天数」分批删除
// 过期记录；保留天数为 0 时不删。写法参照请求指标的 TTL 清理，但改成分批：
// 一次删几十万行会长时间持锁、产生大量 WAL。
//
// 花费告警搭这个任务的车：每 10 分钟检查一次，不新增定时任务。
const (
	distillJevMaintenanceTick     = 10 * time.Minute
	distillJevCleanupInterval     = 6 * time.Hour
	distillJevCleanupInitialDelay = 2 * time.Minute
	distillJevCleanupBatchSize    = 5000
	// 批与批之间稍停，给正常读写让出资源。
	distillJevCleanupBatchPause = 200 * time.Millisecond
	// 单轮最多删这么多批（500 万行），防止异常情况下一轮跑太久；剩余的下一轮再删。
	distillJevCleanupMaxBatches = 1000
)

var distillJevCleanupOnce sync.Once

// StartDistillJevCallCleanup 启动 Jev 调用记录的后台维护任务（仅主节点执行）：
// 每 10 分钟检查一次每日花费告警，每 6 小时做一次过期清理。
func StartDistillJevCallCleanup() {
	distillJevCleanupOnce.Do(func() {
		if !common.IsMasterNode {
			return
		}
		gopool.Go(func() {
			common.SysLog(fmt.Sprintf("distill jev call maintenance task started: cleanup every %s, cost check every %s",
				distillJevCleanupInterval, distillJevMaintenanceTick))
			time.Sleep(distillJevCleanupInitialDelay)
			ticker := time.NewTicker(distillJevMaintenanceTick)
			defer ticker.Stop()
			for {
				// 先查告警再清理：一次大清理可能要跑几分钟，不能把告警拖在后面。
				CheckDistillJevDailyCost(time.Now())
				now := time.Now()
				if distillJevCleanupDue(now) {
					CleanupExpiredDistillJevCalls(now, distillJevCleanupBatchPause)
				}
				<-ticker.C
			}
		})
	})
}

// distillJevCleanupDue 判断现在是否该清理：以 options 里记录的上次清理时间为准，
// 距今满 6 小时才清理。进程重启后也沿用这个时间，不会每次启动都全表扫一遍；
// 从没清理过、或者记录读不出来时立即清理。
func distillJevCleanupDue(now time.Time) bool {
	last := GetDistillJevCleanupLastRun()
	if last == nil {
		return true
	}
	ranAt, err := time.Parse(time.RFC3339, last.RanAt)
	if err != nil {
		return true
	}
	return now.Sub(ranAt) >= distillJevCleanupInterval
}

// distillJevCleanupLastRunKey 记录最近一次清理的结果（JSON），设置页据此显示
// 「上次清理：时间，删除 N 条」。存在 options 表，多节点、重启后都能看到。
const distillJevCleanupLastRunKey = "distill_jev_cleanup_last_run"

// DistillJevCleanupLastRun 最近一次清理的结果。
type DistillJevCleanupLastRun struct {
	// RanAt 清理时间（RFC3339）。
	RanAt string `json:"ran_at"`
	// Deleted 本次删除的行数。
	Deleted int64 `json:"deleted"`
	// RetentionDays 当时的保留天数。
	RetentionDays int `json:"retention_days"`
	// Error 失败时的错误摘要；成功时为空。
	Error string `json:"error,omitempty"`
}

// GetDistillJevCleanupLastRun 读取最近一次清理结果；从未清理过返回 nil。
func GetDistillJevCleanupLastRun() *DistillJevCleanupLastRun {
	raw := model.GetOptionString(distillJevCleanupLastRunKey)
	if raw == "" {
		return nil
	}
	var r DistillJevCleanupLastRun
	if err := common.UnmarshalJsonStr(raw, &r); err != nil {
		return nil
	}
	return &r
}

func saveDistillJevCleanupLastRun(r DistillJevCleanupLastRun) {
	buf, err := common.Marshal(r)
	if err != nil {
		return
	}
	if err := model.UpdateOption(distillJevCleanupLastRunKey, string(buf)); err != nil {
		common.SysError("distill jev call cleanup: save last run failed: " + err.Error())
	}
}

// CleanupExpiredDistillJevCalls 按当前保留天数删除 now 之前过期的调用记录，返回删除行数。
// 保留天数 <= 0 表示永久保留，直接返回 0（不记录清理结果）。
func CleanupExpiredDistillJevCalls(now time.Time, batchPause time.Duration) int64 {
	days := operation_setting.GetDistillDetectSetting().JevCallRetentionDays
	if days <= 0 || model.DB == nil {
		return 0
	}
	// 改版前可能已经存过 1 天：按下限 2 天处理，保证零点后补查前一天时数据还在。
	if days < operation_setting.MinJevCallRetentionDays {
		days = operation_setting.MinJevCallRetentionDays
	}
	before := now.Add(-time.Duration(days) * 24 * time.Hour)
	var total int64
	for i := 0; i < distillJevCleanupMaxBatches; i++ {
		n, err := model.DeleteDistillJevCallsBefore(before, distillJevCleanupBatchSize)
		if err != nil {
			common.SysError(fmt.Sprintf("distill jev call cleanup failed after %d rows: %v", total, err))
			saveDistillJevCleanupLastRun(DistillJevCleanupLastRun{
				RanAt: now.Format(time.RFC3339), Deleted: total, RetentionDays: days, Error: err.Error(),
			})
			return total
		}
		total += n
		if n < distillJevCleanupBatchSize {
			break
		}
		if batchPause > 0 {
			time.Sleep(batchPause)
		}
	}
	if total > 0 {
		common.SysLog(fmt.Sprintf("distill jev call cleanup: deleted %d rows older than %d days", total, days))
	}
	saveDistillJevCleanupLastRun(DistillJevCleanupLastRun{
		RanAt: now.Format(time.RFC3339), Deleted: total, RetentionDays: days,
	})
	return total
}
