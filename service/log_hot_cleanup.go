package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
)

// errLogHotCleanupDeadlineReached 拷贝冷表过程中到达 06:00 截止：停止取新批次并保存断点。
var errLogHotCleanupDeadlineReached = errors.New("log hot cleanup deadline reached")

// 每日热表清理任务（方案 §11 + 用户最终修正口径）：
// 处理热表 logs 中所有早于热窗（created_at < hotStart）的数据，从最早未处理的自然日开始，
// 逐日执行「幂等写入冷表 logs_archive（按 id 不重复）→ 整日校验一致 → 通过后按 id 分批删除
// 热表该日数据 → 记断点」，连续处理直到没有更早数据或到 06:00 停止，次日从断点续跑。
// 校验失败或冷表写入异常立即失败，绝不删除任何数据。

const (
	logHotCleanupDefaultBatchSize = 3000
	logHotCleanupMinBatchSize     = 2000
	logHotCleanupMaxBatchSize     = 5000
	// logHotCleanupDeadlineHour 06:00（上海时间）后不再取新批次。
	logHotCleanupDeadlineHour = int64(6)
	// logHotCleanupResumeScanLimit 恢复断点时向前扫描的最近任务数上限。
	logHotCleanupResumeScanLimit = 10
	// logHotCleanupLagReasonDeadline 06:00 截止仍未清完时的落后告警文案
	// （写 warn 日志 + 任务 result.reason + 任务 error，在系统任务页 Detail 列可见）。
	logHotCleanupLagReasonDeadline = "清理落后：06:00 截止未清完，仍有早于热窗数据，次日续跑"
	// logHotCleanupLagReasonBacklog 启动/续跑时发现热表存在多日积压过期数据时的落后告警文案。
	logHotCleanupLagReasonBacklog = "落后：热表存在积压过期数据"
)

const (
	logHotCleanupPhaseVerify = "verify"
	logHotCleanupPhaseDelete = "delete"
	logHotCleanupPhaseVacuum = "vacuum"
	logHotCleanupPhaseDone   = "done"
)

// LogHotCleanupPayload 是 log_hot_cleanup 任务的 payload。
type LogHotCleanupPayload struct {
	BatchSize int `json:"batch_size,omitempty"`
}

// LogHotCleanupState 是热表清理任务的断点（存 system_tasks.state，不新建状态表）。
type LogHotCleanupState struct {
	Phase          string `json:"phase"`          // verify / delete / vacuum / done
	DayStart       int64  `json:"dayStart"`       // 当前处理自然日起点（Unix 秒）
	DayEnd         int64  `json:"dayEnd"`         // 当前处理自然日终点（右开）
	VerifyPassed   bool   `json:"verifyPassed"`   // 当天整日校验是否已通过
	DeleteCursorID int64  `json:"deleteCursorID"` // 当天已删除到的 id
	Unfinished     bool   `json:"unfinished"`     // 跨天续跑标记
	DeletedRows    int64  `json:"deletedRows"`    // 累计已删除行数
	VerifiedDays   int64  `json:"verifiedDays"`   // 累计已校验通过并清理完成的自然日数
	CurrentDate    string `json:"currentDate,omitempty"`
	LagAlert       bool   `json:"lagAlert,omitempty"` // 本轮启动时检测到热表存在多日积压过期数据（落后告警）
}

// LogHotCleanupResult 是任务结果。
type LogHotCleanupResult struct {
	DeletedRows  int64  `json:"deleted_rows"`
	VerifiedDays int64  `json:"verified_days"`
	LastDay      string `json:"last_day,omitempty"`
	Unfinished   bool   `json:"unfinished"`
	Vacuum       string `json:"vacuum,omitempty"`
	Skipped      bool   `json:"skipped,omitempty"`
	Reason       string `json:"reason,omitempty"`
	FinishedAt   int64  `json:"finished_at"`
}

type logHotCleanupHandler struct{}

func (logHotCleanupHandler) Type() string { return model.SystemTaskTypeLogHotCleanup }

func (logHotCleanupHandler) Run(ctx context.Context, task *model.SystemTask, runnerID string) {
	runLogHotCleanupWithClock(ctx, task, runnerID,
		func() int64 { return common.GetTimestamp() },
		model.LogArchiveRoutingAvailable,
		runLogArchiveVacuum)
}

// logHotCleanupColumnList 返回热表 / 冷表共有的列清单（与 Log 模型字段一致，含只读列 channel_name）。
// prefix 非空时给每个列加表别名前缀（如 "l."）。
func logHotCleanupColumnList(prefix string) string {
	groupCol := logStatsGroupColumn()
	columns := []string{
		"id", "user_id", "created_at", "type", "content", "username", "token_name", "model_name",
		"quota", "before_quota", "after_quota", "operation_type", "quota_type", "prompt_tokens",
		"completion_tokens", "claude_cache_tokens", "use_time", "is_stream", "channel_id", "channel_name",
		"token_id", groupCol, "ip", "request_id", "upstream_request_id", "other", "account_id",
		"recharge_input_amount", "recharge_after_ratio_amount",
	}
	for i, column := range columns {
		columns[i] = prefix + column
	}
	return strings.Join(columns, ", ")
}

// logHotCleanupCastBigInt 让 SUM 的结果在各种日志库下都能稳定扫描进 int64
// （PG 的 SUM(bigint) 返回 numeric，显式 CAST 到 BIGINT）。
func logHotCleanupCastBigInt(expr string) string {
	switch {
	case common.UsingLogDatabase(common.DatabaseTypePostgreSQL):
		return "CAST(" + expr + " AS BIGINT)"
	case common.UsingLogDatabase(common.DatabaseTypeMySQL):
		return "CAST(" + expr + " AS SIGNED)"
	default:
		return "(" + expr + ")"
	}
}

// copyLogDayToArchive 把热表某个自然日的行幂等写入冷表（按 id 不重复）。
// 业务方迁移任务已写入的行不会重复，也不会被覆盖（NOT EXISTS + ON CONFLICT DO NOTHING）。
//
// 按 id 升序分批拷贝（每批 batchSize 行，批间独立提交），避免整日单条 INSERT ... SELECT
// 在 ~120 万行/日时造成超长事务 / WAL 峰值。拷贝循环内同样检查 06:00 截止：
// 到点返回 errLogHotCleanupDeadlineReached，由调用方保存断点后结束（不删、不 VACUUM）。
func copyLogDayToArchive(ctx context.Context, dayStart, dayEnd int64, batchSize int, nowFn func() int64, deadline int64) error {
	columns := logHotCleanupColumnList("")
	selectColumns := logHotCleanupColumnList("l.")
	prefix := "INSERT INTO " + model.LogArchiveTableName + " (" + columns + ") SELECT " + selectColumns +
		" FROM logs l WHERE l.created_at >= ? AND l.created_at < ? AND l.id >= ? AND l.id <= ?" +
		" AND NOT EXISTS (SELECT 1 FROM " + model.LogArchiveTableName + " a WHERE a.id = l.id)"
	suffix := " ON CONFLICT (id) DO NOTHING"
	if common.UsingLogDatabase(common.DatabaseTypeMySQL) {
		prefix = "INSERT IGNORE INTO " + model.LogArchiveTableName + " (" + columns + ") SELECT " + selectColumns +
			" FROM logs l WHERE l.created_at >= ? AND l.created_at < ? AND l.id >= ? AND l.id <= ?" +
			" AND NOT EXISTS (SELECT 1 FROM " + model.LogArchiveTableName + " a WHERE a.id = l.id)"
		suffix = ""
	}

	var lastID int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if nowFn() >= deadline {
			return errLogHotCleanupDeadlineReached
		}
		var ids []int
		if err := model.LOG_DB.WithContext(ctx).Table("logs").
			Where("created_at >= ? AND created_at < ? AND id > ?", dayStart, dayEnd, lastID).
			Order("id ASC").
			Limit(batchSize).
			Pluck("id", &ids).Error; err != nil {
			return fmt.Errorf("select log ids to copy [%d,%d) after=%d: %w", dayStart, dayEnd, lastID, err)
		}
		if len(ids) == 0 {
			return nil
		}
		firstBatchID, lastBatchID := int64(ids[0]), int64(ids[len(ids)-1])
		if err := model.LOG_DB.WithContext(ctx).
			Exec(prefix+suffix, dayStart, dayEnd, firstBatchID, lastBatchID).Error; err != nil {
			return fmt.Errorf("copy logs batch [%d,%d] of day [%d,%d) to %s: %w", firstBatchID, lastBatchID, dayStart, dayEnd, model.LogArchiveTableName, err)
		}
		lastID = lastBatchID
	}
}

type logHotCleanupDayStats struct {
	RowCount             int64 `gorm:"column:row_count"`
	QuotaSum             int64 `gorm:"column:quota_sum"`
	PromptTokensSum      int64 `gorm:"column:prompt_tokens_sum"`
	CompletionTokensSum  int64 `gorm:"column:completion_tokens_sum"`
	ClaudeCacheTokensSum int64 `gorm:"column:claude_cache_tokens_sum"`
	IdSum                int64 `gorm:"column:id_sum"`
	IdMin                int64 `gorm:"column:id_min"`
	IdMax                int64 `gorm:"column:id_max"`
}

// queryLogDayStats 计算某表某自然日的整日校验指标：条数、quota/token 汇总、id 汇总与最值。
func queryLogDayStats(ctx context.Context, table string, dayStart, dayEnd int64) (logHotCleanupDayStats, error) {
	selectSQL := "COUNT(*) AS row_count, " +
		logHotCleanupCastBigInt("COALESCE(SUM(quota), 0)") + " AS quota_sum, " +
		logHotCleanupCastBigInt("COALESCE(SUM(prompt_tokens), 0)") + " AS prompt_tokens_sum, " +
		logHotCleanupCastBigInt("COALESCE(SUM(completion_tokens), 0)") + " AS completion_tokens_sum, " +
		logHotCleanupCastBigInt("COALESCE(SUM(claude_cache_tokens), 0)") + " AS claude_cache_tokens_sum, " +
		logHotCleanupCastBigInt("COALESCE(SUM(id), 0)") + " AS id_sum, " +
		"COALESCE(MIN(id), 0) AS id_min, COALESCE(MAX(id), 0) AS id_max"
	var stats logHotCleanupDayStats
	err := model.LOG_DB.WithContext(ctx).Table(table).
		Select(selectSQL).
		Where("created_at >= ? AND created_at < ?", dayStart, dayEnd).
		Scan(&stats).Error
	if err != nil {
		return stats, fmt.Errorf("query day stats (table=%s [%d,%d)): %w", table, dayStart, dayEnd, err)
	}
	return stats, nil
}

// queryLogDayTypeCounts 按 type 分组统计某表某自然日的行数（用于整日校验的 type 分布比对）。
// 返回 map[type]count；某 type 在表中没有行即视为 0（不在 map 中）。
// 历史数据可能存在 type IS NULL 的行：NULL 分组归 0（与「缺失 type 视为 0」口径一致），
// 避免 NULL 直接扫描进 int 报错导致整日校验失败、任务卡在该日。
func queryLogDayTypeCounts(ctx context.Context, table string, dayStart, dayEnd int64) (map[int]int64, error) {
	var rows []struct {
		Type  int   `gorm:"column:type"`
		Count int64 `gorm:"column:type_count"`
	}
	err := model.LOG_DB.WithContext(ctx).Table(table).
		Select("COALESCE(type, 0) AS type, COUNT(*) AS type_count").
		Where("created_at >= ? AND created_at < ?", dayStart, dayEnd).
		Group("type").
		Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("query day type counts (table=%s [%d,%d)): %w", table, dayStart, dayEnd, err)
	}
	counts := make(map[int]int64, len(rows))
	for _, row := range rows {
		if row.Count == 0 {
			continue
		}
		// GROUP BY type 下 NULL 分组与 0 分组仍是两行，归并到同一 type=0 计数。
		counts[row.Type] += row.Count
	}
	return counts, nil
}

// verifyLogDayHotEqualsCold 整日校验：热表与冷表该自然日的指标必须完全一致
// （COUNT、SUM(quota/prompt_tokens/completion_tokens/claude_cache_tokens)、
// SUM(id)、MIN(id)、MAX(id)，以及按 type 分组的 COUNT——逐 type 行数相等，
// type 缺失视为 0）。任一不一致即返回错误，调用方绝不删除。
func verifyLogDayHotEqualsCold(ctx context.Context, dayStart, dayEnd int64) error {
	hot, err := queryLogDayStats(ctx, "logs", dayStart, dayEnd)
	if err != nil {
		return err
	}
	cold, err := queryLogDayStats(ctx, model.LogArchiveTableName, dayStart, dayEnd)
	if err != nil {
		return err
	}
	if hot != cold {
		return fmt.Errorf(
			"log day verify mismatch date=%s hot=[count=%d quota=%d prompt=%d completion=%d claude_cache=%d sum_id=%d min_id=%d max_id=%d] "+
				"cold=[count=%d quota=%d prompt=%d completion=%d claude_cache=%d sum_id=%d min_id=%d max_id=%d]",
			model.LogStatsDateLowerBound(dayStart),
			hot.RowCount, hot.QuotaSum, hot.PromptTokensSum, hot.CompletionTokensSum, hot.ClaudeCacheTokensSum, hot.IdSum, hot.IdMin, hot.IdMax,
			cold.RowCount, cold.QuotaSum, cold.PromptTokensSum, cold.CompletionTokensSum, cold.ClaudeCacheTokensSum, cold.IdSum, cold.IdMin, cold.IdMax,
		)
	}
	hotTypes, err := queryLogDayTypeCounts(ctx, "logs", dayStart, dayEnd)
	if err != nil {
		return err
	}
	coldTypes, err := queryLogDayTypeCounts(ctx, model.LogArchiveTableName, dayStart, dayEnd)
	if err != nil {
		return err
	}
	if !logDayTypeCountsEqual(hotTypes, coldTypes) {
		return fmt.Errorf(
			"log day verify type count mismatch date=%s hot=%v cold=%v",
			model.LogStatsDateLowerBound(dayStart), hotTypes, coldTypes,
		)
	}
	return nil
}

// logDayTypeCountsEqual 比较热表与冷表的按 type 分组行数：逐 type 相等（缺失视为 0）。
func logDayTypeCountsEqual(hot, cold map[int]int64) bool {
	for logType, count := range hot {
		if cold[logType] != count {
			return false
		}
	}
	for logType, count := range cold {
		if hot[logType] != count {
			return false
		}
	}
	return true
}

// selectLogDayBatchIDs 取该自然日 id > afterID 的下一批热表 id（按 id 升序）。
func selectLogDayBatchIDs(ctx context.Context, dayStart, dayEnd, afterID int64, limit int) ([]int, error) {
	var ids []int
	err := model.LOG_DB.WithContext(ctx).Table("logs").
		Where("created_at >= ? AND created_at < ? AND id > ?", dayStart, dayEnd, afterID).
		Order("id ASC").
		Limit(limit).
		Pluck("id", &ids).Error
	if err != nil {
		return nil, fmt.Errorf("select logs batch for delete [%d,%d) after=%d: %w", dayStart, dayEnd, afterID, err)
	}
	return ids, nil
}

// deleteLogIDsBelowHotStart 按 id 删除已通过整日校验的热表行；始终带 created_at < hotStart 保护，
// 绝不删除热窗内数据。
func deleteLogIDsBelowHotStart(ctx context.Context, ids []int, hotStart int64) (int64, error) {
	if len(ids) == 0 {
		return 0, nil
	}
	result := model.LOG_DB.WithContext(ctx).
		Where("id IN ? AND created_at < ?", ids, hotStart).
		Delete(&model.Log{})
	if result.Error != nil {
		return 0, fmt.Errorf("delete logs batch (n=%d): %w", len(ids), result.Error)
	}
	return result.RowsAffected, nil
}

// earliestLogCreatedBefore 返回热表中早于 before 的最早一条日志时间；没有则 0。
func earliestLogCreatedBefore(ctx context.Context, before int64) (int64, error) {
	var earliest int64
	err := model.LOG_DB.WithContext(ctx).Table("logs").
		Select("COALESCE(MIN(created_at), 0)").
		Where("created_at < ?", before).
		Scan(&earliest).Error
	if err != nil {
		return 0, fmt.Errorf("find earliest log before %d: %w", before, err)
	}
	return earliest, nil
}

// countLogDayRows 统计热表某自然日的条数（用于跳过已空 / 无数据的自然日）。
func countLogDayRows(ctx context.Context, table string, dayStart, dayEnd int64) (int64, error) {
	var count int64
	err := model.LOG_DB.WithContext(ctx).Table(table).
		Where("created_at >= ? AND created_at < ?", dayStart, dayEnd).
		Count(&count).Error
	if err != nil {
		return 0, fmt.Errorf("count day rows (table=%s [%d,%d)): %w", table, dayStart, dayEnd, err)
	}
	return count, nil
}

// runLogArchiveVacuum 在独立连接、自动提交（非事务）下执行：
//
//	VACUUM (ANALYZE) public.logs;
//	ANALYZE public.logs_archive;
func runLogArchiveVacuum(ctx context.Context) (string, error) {
	sqlDB, err := model.LOG_DB.DB()
	if err != nil {
		return "failed", err
	}
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		return "failed", err
	}
	defer conn.Close()
	// *sql.Conn 在自动提交模式下执行，不包在任何事务里（VACUUM 不能运行在事务块内）。
	if _, err := conn.ExecContext(ctx, "VACUUM (ANALYZE) public.logs"); err != nil {
		return "failed", fmt.Errorf("vacuum logs: %w", err)
	}
	if _, err := conn.ExecContext(ctx, "ANALYZE public.logs_archive"); err != nil {
		return "failed", fmt.Errorf("analyze logs_archive: %w", err)
	}
	return "ok", nil
}

// loadUnfinishedLogHotCleanupState 读取最近一个未完成任务的断点：
// 自新到旧扫描最近 logHotCleanupResumeScanLimit 个已结束任务，
//   - 遇到最新一个已完成（phase=done）的任务即停止（更早的断点已被这次完成覆盖）；
//   - 遇到带进度但 Unfinished=false 的任务（例如整日校验失败）即停止，不自动续跑；
//   - 遇到 Unfinished=true 且有 DayStart 的任务则从该断点恢复。
//
// 运行期间 state.Unfinished 保持 true（仅 done 时清 false），因此续跑任务自身失败/崩溃后
// 下一个任务仍能恢复到它最新写下的断点（含已部分删除的日期与 deleteCursorID）。
func loadUnfinishedLogHotCleanupState(currentTaskID string) (LogHotCleanupState, bool) {
	var tasks []model.SystemTask
	err := model.DB.
		Where("type = ? AND task_id <> ? AND status IN ?", model.SystemTaskTypeLogHotCleanup, currentTaskID,
			[]model.SystemTaskStatus{model.SystemTaskStatusSucceeded, model.SystemTaskStatusFailed, model.SystemTaskStatusCancelled}).
		Order("id desc").
		Limit(logHotCleanupResumeScanLimit).
		Find(&tasks).Error
	if err != nil {
		return LogHotCleanupState{}, false
	}
	for _, task := range tasks {
		state := LogHotCleanupState{}
		if err := task.DecodeState(&state); err != nil {
			continue
		}
		if state.Phase == logHotCleanupPhaseDone {
			return LogHotCleanupState{}, false
		}
		if state.Unfinished && state.DayStart > 0 {
			return state, true
		}
		if state.Phase != "" || state.DayStart > 0 {
			// 有进度但明确不在续跑状态（如校验失败）：不自动续跑，也不再向前翻旧断点。
			return LogHotCleanupState{}, false
		}
	}
	return LogHotCleanupState{}, false
}

func logHotCleanupStateError(ctx context.Context, task *model.SystemTask, runnerID string, state LogHotCleanupState) bool {
	if err := model.UpdateSystemTaskState(task.TaskID, runnerID, state); err != nil {
		logSystemTaskLockError(ctx, task, err)
		return true
	}
	return false
}

func finishLogHotCleanupSkipped(task *model.SystemTask, runnerID string, reason string) {
	result := LogHotCleanupResult{
		Skipped:    true,
		Reason:     reason,
		Vacuum:     "skipped",
		FinishedAt: common.GetTimestamp(),
	}
	if err := model.FinishSystemTask(task.TaskID, runnerID, model.SystemTaskStatusSucceeded, result, ""); err != nil {
		logSystemTaskLockError(context.Background(), task, err)
	}
}

// finishLogHotCleanupUnfinished 结束当前窗口：标记 unfinished=true 并保存断点，
// 任务以成功（标记未完成）结束，次日从断点续跑。
// vacuumIfDeleted=true 时（06:00 截止 / 拷贝截止）：按用户口径，未清完停止取新批次后
// 若本次或历史已删除过数据，照样执行 VACUUM (ANALYZE) public.logs + ANALYZE public.logs_archive
// 再结束；开关关闭停止时传 false（不 VACUUM）。VACUUM 失败不影响任务结论。
// lagReason 非空（06:00 截止未清完）时写一条 warn 日志，并写入 result.reason 与任务 error
// （系统任务页 Detail 列可见告警）；开关关闭停止传 "" 不告警；本轮检测到多日积压
// （state.LagAlert）时同样在结果中体现落后告警。
func finishLogHotCleanupUnfinished(ctx context.Context, task *model.SystemTask, runnerID string, state LogHotCleanupState, deletedThisRun int64, vacuumIfDeleted bool, lagReason string, vacuumFn func(context.Context) (string, error)) {
	if lagReason == "" && state.LagAlert {
		lagReason = logHotCleanupLagReasonBacklog
	}
	if lagReason != "" {
		logger.LogWarn(ctx, fmt.Sprintf("system task log_hot_cleanup lag: %s", lagReason))
	}
	state.Unfinished = true
	if state.Phase == "" {
		state.Phase = logHotCleanupPhaseDelete
	}
	if err := model.UpdateSystemTaskState(task.TaskID, runnerID, state); err != nil {
		logSystemTaskLockError(ctx, task, err)
		return
	}
	vacuumStatus := "skipped"
	if vacuumIfDeleted && (deletedThisRun > 0 || state.DeletedRows > 0) {
		if status, err := vacuumFn(ctx); err != nil {
			vacuumStatus = status
			logger.LogWarn(ctx, fmt.Sprintf("system task log_hot_cleanup vacuum failed: %v", err))
		} else {
			vacuumStatus = status
		}
	}
	result := LogHotCleanupResult{
		DeletedRows:  deletedThisRun,
		VerifiedDays: state.VerifiedDays,
		LastDay:      state.CurrentDate,
		Unfinished:   true,
		Vacuum:       vacuumStatus,
		Reason:       lagReason,
		FinishedAt:   common.GetTimestamp(),
	}
	if err := model.FinishSystemTask(task.TaskID, runnerID, model.SystemTaskStatusSucceeded, result, lagReason); err != nil {
		logSystemTaskLockError(ctx, task, err)
	}
}

// runLogHotCleanupWithClock 是 handler 主体；时钟 / 冷表开关 / VACUUM 可注入便于测试
// （06:00 停止、开关关闭跳过、VACUUM 失败不阻塞结论）。
func runLogHotCleanupWithClock(ctx context.Context, task *model.SystemTask, runnerID string, nowFn func() int64, archiveAvailable func() bool, vacuumFn func(context.Context) (string, error)) {
	payload := LogHotCleanupPayload{}
	if err := task.DecodePayload(&payload); err != nil {
		failSystemTask(task, runnerID, err)
		return
	}
	batchSize := payload.BatchSize
	if batchSize < logHotCleanupMinBatchSize || batchSize > logHotCleanupMaxBatchSize {
		batchSize = logHotCleanupDefaultBatchSize
	}

	// 冷表路由不可用（开关关闭或非 PG 日志库）时直接结束，不做任何清理。
	if !archiveAvailable() {
		finishLogHotCleanupSkipped(task, runnerID, "log_archive_read_enabled is off")
		return
	}

	state := LogHotCleanupState{}
	if err := task.DecodeState(&state); err != nil {
		failSystemTask(task, runnerID, err)
		return
	}
	if state.DayStart == 0 && state.Phase == "" {
		if resumed, ok := loadUnfinishedLogHotCleanupState(task.TaskID); ok {
			state = resumed
		}
	}
	// 断点若停在「已选日但尚未通过整日校验」（未删任何行）：清掉已选日期，
	// 让本轮从热表最早早于热窗的自然日重新选起，避免中断期间新增的更早过期日被遗漏。
	if state.DayStart > 0 && !state.VerifyPassed && state.DeleteCursorID == 0 {
		state.DayStart = 0
		state.DayEnd = 0
		state.CurrentDate = ""
	}
	// 运行期间保持 unfinished=true（只在本窗口真正 done 时清 false）：
	// 任何中途失败/崩溃/lock lost 后，最新任务行上仍有可恢复断点。
	state.Unfinished = true
	if state.Phase == "" {
		state.Phase = logHotCleanupPhaseVerify
	}
	if logHotCleanupStateError(ctx, task, runnerID, state) {
		return
	}

	var deletedThisRun int64
	for state.Phase != logHotCleanupPhaseDone && state.Phase != logHotCleanupPhaseVacuum {
		if err := ctx.Err(); err != nil {
			logSystemTaskLockError(ctx, task, err)
			return
		}
		// 运行中开关被关闭（或日志库不再满足冷表路由条件）：立即停止并保存断点，不再删除，也不 VACUUM。
		if !archiveAvailable() {
			finishLogHotCleanupUnfinished(ctx, task, runnerID, state, deletedThisRun, false, "", vacuumFn)
			return
		}
		now := nowFn()
		hotStart := model.LogHotStartUnix(now)
		deadline := model.LogDayStartUnix(now) + logHotCleanupDeadlineHour*3600

		// 落后检测（条件 b·续跑断点）：恢复的断点日已早于 hotStart-1天（多日积压）时，
		// 即使本轮不经过下面的「选日」分支（state.DayStart != 0），也要标记告警并写 warn 日志。
		// 口径与选日时的 earliest < hotStart-1天 一致。
		if state.DayStart > 0 && state.DayStart < hotStart-model.LogSecondsPerDay && !state.LagAlert {
			state.LagAlert = true
			logger.LogWarn(ctx, fmt.Sprintf("system task log_hot_cleanup lag: %s dayStart=%d hotStart=%d",
				logHotCleanupLagReasonBacklog, state.DayStart, hotStart))
			if logHotCleanupStateError(ctx, task, runnerID, state) {
				return
			}
		}

		// 1. 选日期：继续断点日期，或取热表里最早早于热窗的日志所在自然日。
		if state.DayStart == 0 {
			earliest, err := earliestLogCreatedBefore(ctx, hotStart)
			if err != nil {
				failSystemTask(task, runnerID, err)
				return
			}
			if earliest == 0 || earliest >= hotStart {
				state.Phase = logHotCleanupPhaseDone
				break
			}
			state.DayStart = model.LogDayStartUnix(earliest)
			state.DayEnd = state.DayStart + model.LogSecondsPerDay
			state.VerifyPassed = false
			state.DeleteCursorID = 0
			state.CurrentDate = model.LogStatsDateLowerBound(state.DayStart)
			// 落后检测（条件 b）：正常每日清理后过期数据只落在 [hotStart-1天, hotStart) 这 1 天；
			// 若存在早于 hotStart-1天 的过期数据，说明之前有日期没清完（多日积压），写 warn 日志并标记告警。
			if earliest < hotStart-model.LogSecondsPerDay && !state.LagAlert {
				state.LagAlert = true
				logger.LogWarn(ctx, fmt.Sprintf("system task log_hot_cleanup lag: %s earliest=%d hotStart=%d",
					logHotCleanupLagReasonBacklog, earliest, hotStart))
				if logHotCleanupStateError(ctx, task, runnerID, state) {
					return
				}
			}
		}
		if state.DayEnd == 0 {
			state.DayEnd = state.DayStart + model.LogSecondsPerDay
		}
		// 只清理完整且早于热窗（dayEnd <= hotStart）的自然日。
		if state.DayEnd > hotStart {
			state.Phase = logHotCleanupPhaseDone
			break
		}
		// 2. 06:00 到点：不再取新批次，保存断点，以成功（标记未完成）结束；
		//    若已删除过数据，照样执行 VACUUM，剩余次日续跑。
		if now >= deadline {
			finishLogHotCleanupUnfinished(ctx, task, runnerID, state, deletedThisRun, true, logHotCleanupLagReasonDeadline, vacuumFn)
			return
		}

		// 3. 当天热表已无数据（历史空档 / 收尾）：直接进入下一自然日。
		hotCount, err := countLogDayRows(ctx, "logs", state.DayStart, state.DayEnd)
		if err != nil {
			failSystemTask(task, runnerID, err)
			return
		}
		if hotCount == 0 {
			// 该日已空（历史空档 / 收尾）：清掉已选日期，回到循环顶部重新取最早早于热窗的自然日。
			state.DayStart = 0
			state.DayEnd = 0
			state.CurrentDate = ""
			state.VerifyPassed = false
			state.DeleteCursorID = 0
			state.Phase = logHotCleanupPhaseVerify
			if logHotCleanupStateError(ctx, task, runnerID, state) {
				return
			}
			continue
		}

		// 4. 幂等写入冷表 + 整日校验（通过后才允许删除）。
		if !state.VerifyPassed {
			if err := copyLogDayToArchive(ctx, state.DayStart, state.DayEnd, batchSize, nowFn, deadline); err != nil {
				if errors.Is(err, errLogHotCleanupDeadlineReached) {
					// 拷贝到 06:00 截止：保存断点，以成功（未完成）结束，次日继续（幂等重拷）；
					// 若本窗口此前已删除过数据，照样执行 VACUUM。
					finishLogHotCleanupUnfinished(ctx, task, runnerID, state, deletedThisRun, true, logHotCleanupLagReasonDeadline, vacuumFn)
					return
				}
				failSystemTask(task, runnerID, err)
				return
			}
			if err := verifyLogDayHotEqualsCold(ctx, state.DayStart, state.DayEnd); err != nil {
				// 校验不一致或冷表缺失该日数据：立即停止并标记失败，绝不删除任何数据；
				// 清掉 unfinished（不自动续跑），等待人工核查冷表。
				state.Unfinished = false
				_ = model.UpdateSystemTaskState(task.TaskID, runnerID, state)
				failSystemTask(task, runnerID, err)
				return
			}
			state.VerifyPassed = true
			state.Phase = logHotCleanupPhaseDelete
			if logHotCleanupStateError(ctx, task, runnerID, state) {
				return
			}
		}

		// 5. 按 id 分批删除该自然日热表数据，批间检查 06:00 与冷表开关。
		for {
			if err := ctx.Err(); err != nil {
				logSystemTaskLockError(ctx, task, err)
				return
			}
			if !archiveAvailable() {
				finishLogHotCleanupUnfinished(ctx, task, runnerID, state, deletedThisRun, false, "", vacuumFn)
				return
			}
			ids, err := selectLogDayBatchIDs(ctx, state.DayStart, state.DayEnd, state.DeleteCursorID, batchSize)
			if err != nil {
				failSystemTask(task, runnerID, err)
				return
			}
			if len(ids) == 0 {
				// 当天清理完成：清掉已选日期，回到循环顶部重新取最早早于热窗的自然日，
				// 这样中断期间新增的更早过期日也会继续处理，直到没有更早数据。
				// 注意：该判定在 06:00 截止判定之前——最后一批已删完时即使已到 06:00，
				// 也会先发现无更多待删 id 而正常完成，不误报「06:00 截止未清完」。
				state.VerifiedDays++
				state.DayStart = 0
				state.DayEnd = 0
				state.CurrentDate = ""
				state.VerifyPassed = false
				state.DeleteCursorID = 0
				state.Phase = logHotCleanupPhaseVerify
				if logHotCleanupStateError(ctx, task, runnerID, state) {
					return
				}
				break
			}
			// 确实还有待删除批次时才检查 06:00 截止：到点保存断点、告警并停止，剩余次日续跑。
			now = nowFn()
			if now >= deadline {
				finishLogHotCleanupUnfinished(ctx, task, runnerID, state, deletedThisRun, true, logHotCleanupLagReasonDeadline, vacuumFn)
				return
			}
			// 删除保护边界：始终带 created_at < hotStart 保护，绝不删除热窗内数据。
			deleted, err := deleteLogIDsBelowHotStart(ctx, ids, model.LogHotStartUnix(now))
			if err != nil {
				failSystemTask(task, runnerID, err)
				return
			}
			deletedThisRun += deleted
			state.DeletedRows += deleted
			state.DeleteCursorID = int64(ids[len(ids)-1])
			if logHotCleanupStateError(ctx, task, runnerID, state) {
				return
			}
		}
	}

	// 6. 收尾：清理完成（无论是否早于 06:00）且本次或历史已删除过数据时，
	// 执行 VACUUM (ANALYZE) public.logs + ANALYZE public.logs_archive。
	// 06:00 到点未清完的路径已在 finishLogHotCleanupUnfinished 中照样执行 VACUUM。
	vacuumStatus := "skipped"
	if state.Phase == logHotCleanupPhaseVacuum || deletedThisRun > 0 || state.DeletedRows > 0 {
		state.Phase = logHotCleanupPhaseVacuum
		if logHotCleanupStateError(ctx, task, runnerID, state) {
			return
		}
		if !archiveAvailable() {
			// 运行中开关被关闭：不执行 VACUUM。
			vacuumStatus = "skipped_disabled"
		} else if status, err := vacuumFn(ctx); err != nil {
			// VACUUM 失败不阻塞数据清理结论，记录日志 / 结果，由次日任务或 autovacuum 兜底。
			vacuumStatus = status
			logger.LogWarn(ctx, fmt.Sprintf("system task log_hot_cleanup vacuum failed: %v", err))
		} else {
			vacuumStatus = status
		}
	}

	state.Phase = logHotCleanupPhaseDone
	state.Unfinished = false
	if logHotCleanupStateError(ctx, task, runnerID, state) {
		return
	}
	lagReason := ""
	if state.LagAlert {
		// 本轮启动时检测到热表存在多日积压过期数据：收尾时保留落后告警（result.reason + 任务 error）。
		lagReason = logHotCleanupLagReasonBacklog
	}
	result := LogHotCleanupResult{
		DeletedRows:  deletedThisRun,
		VerifiedDays: state.VerifiedDays,
		LastDay:      state.CurrentDate,
		Unfinished:   false,
		Vacuum:       vacuumStatus,
		Reason:       lagReason,
		FinishedAt:   common.GetTimestamp(),
	}
	if err := model.FinishSystemTask(task.TaskID, runnerID, model.SystemTaskStatusSucceeded, result, lagReason); err != nil {
		logSystemTaskLockError(ctx, task, err)
	}
}
