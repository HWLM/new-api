package service

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"

	"github.com/bytedance/gopkg/util/gopool"
)

const (
	// systemTaskRunnerIdleInterval is the fallback poll interval used to pick up
	// tasks created on other nodes and mark expired leases failed.
	systemTaskRunnerIdleInterval = 15 * time.Second
	systemTaskLockTTL            = 60 * time.Second
	logCleanupBatchSize          = 100

	// systemTaskSchedulerInterval throttles how often the scheduler/stale-lock
	// pass runs, independent of how often the runner wakes to claim tasks.
	systemTaskSchedulerInterval = 15 * time.Second
	systemTaskStaleLockInterval = 30 * time.Second

	// 首次 30 天回填失败后的当天有限重试：避免失败任务被"今天已建过"永久挡住，
	// 同时防止 30 秒调度周期下对永久故障无限重试。
	logStatsDailyFirstBackfillMaxAttempts   = 3
	logStatsDailyFirstBackfillRetryInterval = 5 * time.Minute
)

// SystemTaskHandler executes a claimed task of a specific type. Run owns the
// task lifecycle from claim to terminal state: it MUST call
// model.FinishSystemTask (succeeded/failed) before returning and MUST honor
// ctx cancellation, which the runner triggers if the per-type lock is lost.
type SystemTaskHandler interface {
	Type() string
	Run(ctx context.Context, task *model.SystemTask, runnerID string)
}

// ScheduledSystemTaskHandler is a SystemTaskHandler that the scheduler also
// creates periodically when enabled and the configured interval has elapsed
// since the last run.
type ScheduledSystemTaskHandler interface {
	SystemTaskHandler
	Enabled() bool
	Interval() time.Duration
	NewPayload() any
}

var (
	systemTaskHandlersMu sync.RWMutex
	systemTaskHandlers   = map[string]SystemTaskHandler{}
)

// RegisterSystemTaskHandler registers a handler keyed by its Type(). It must be
// called before StartSystemTaskRunner (or any time, since the runner snapshots
// the registry every pass). Re-registering a type replaces the previous handler.
func RegisterSystemTaskHandler(h SystemTaskHandler) {
	if h == nil {
		return
	}
	systemTaskHandlersMu.Lock()
	defer systemTaskHandlersMu.Unlock()
	systemTaskHandlers[h.Type()] = h
}

func registeredSystemTaskHandlers() []SystemTaskHandler {
	systemTaskHandlersMu.RLock()
	defer systemTaskHandlersMu.RUnlock()
	handlers := make([]SystemTaskHandler, 0, len(systemTaskHandlers))
	for _, h := range systemTaskHandlers {
		handlers = append(handlers, h)
	}
	return handlers
}

// logCleanupHandler wraps the existing on-demand log cleanup task as a
// registered (non-scheduled) handler. It is created via StartLogCleanupTask.
type logCleanupHandler struct{}

func (logCleanupHandler) Type() string { return model.SystemTaskTypeLogCleanup }

func (logCleanupHandler) Run(ctx context.Context, task *model.SystemTask, runnerID string) {
	runLogCleanupTask(ctx, task, runnerID)
}

func init() {
	RegisterSystemTaskHandler(logCleanupHandler{})
	RegisterSystemTaskHandler(logStatsDailyRefreshHandler{})
	RegisterSystemTaskHandler(logHotCleanupHandler{})
	RegisterSystemTaskHandler(creditSnapshotCleanupHandler{})
}

type LogCleanupPayload struct {
	TargetTimestamp int64 `json:"target_timestamp"`
	BatchSize       int   `json:"batch_size"`
}

type LogCleanupState struct {
	Total     int64 `json:"total"`
	Processed int64 `json:"processed"`
	Progress  int   `json:"progress"`
	Remaining int64 `json:"remaining"`
}

type LogCleanupResult struct {
	DeletedCount int64 `json:"deleted_count"`
}

var (
	systemTaskRunnerOnce sync.Once
	// systemTaskWakeup signals the runner to check for runnable tasks
	// immediately instead of waiting for the idle poll. Buffered so a signal
	// raised while the runner is busy is not lost and is handled on the next loop.
	systemTaskWakeup = make(chan struct{}, 1)
)

// notifySystemTaskRunner wakes the runner without blocking. If a wakeup is
// already pending it is a no-op, which is fine since one pass drains all work.
func notifySystemTaskRunner() {
	select {
	case systemTaskWakeup <- struct{}{}:
	default:
	}
}

func StartSystemTaskRunner() {
	systemTaskRunnerOnce.Do(func() {
		if !common.IsMasterNode {
			return
		}

		runnerID := fmt.Sprintf("%s-%s", common.NodeName, common.GetRandomString(8))
		gopool.Go(func() {
			logger.LogInfo(context.Background(), fmt.Sprintf("system task runner started: runner=%s idle_interval=%s", runnerID, systemTaskRunnerIdleInterval))

			ticker := time.NewTicker(systemTaskRunnerIdleInterval)
			defer ticker.Stop()

			var lastScheduler time.Time
			var lastStaleLockCleanup time.Time
			runPass := func() {
				// The scheduler/stale-lock pass is throttled independently of the
				// claim pass: wakeups (e.g. a manual log cleanup) should claim
				// immediately without re-running the scheduler every time.
				now := time.Now()
				if now.Sub(lastStaleLockCleanup) >= systemTaskStaleLockInterval {
					lastStaleLockCleanup = now
					if err := model.ExpireStaleSystemTaskLocks(common.GetTimestamp()); err != nil {
						logger.LogWarn(context.Background(), fmt.Sprintf("system task stale lock cleanup failed: %v", err))
					}
				}
				if now.Sub(lastScheduler) >= systemTaskSchedulerInterval {
					lastScheduler = now
					runSystemTaskScheduler()
				}
				runSystemTaskClaimPass(runnerID)
			}

			runPass()
			for {
				select {
				case <-ticker.C:
				case <-systemTaskWakeup:
				}
				runPass()
			}
		})
		startSystemTaskDailyTrigger()
	})
}

// 每日任务轻量触发器（方案 §12）：不改 ScheduledSystemTaskHandler 语义，
// 在允许时间窗内创建当天的一次性任务，实际执行仍由 system_task 抢占与租约锁保障。
// 窗口错过也会补建：refresh 任意时间（当天未建过即可）、cleanup 在 02:00–06:00 内。
const (
	systemTaskDailyTriggerInterval = 30 * time.Second

	logHotCleanupTriggerStartHour = 2 // 02:00–06:00 允许创建/补建 log_hot_cleanup（冷表开关开启时）
	logHotCleanupTriggerEndHour   = 6
)

// startSystemTaskDailyTrigger 启动轻量每日触发器 goroutine（在 StartSystemTaskRunner 启动流程中调用）。
func startSystemTaskDailyTrigger() {
	gopool.Go(func() {
		ticker := time.NewTicker(systemTaskDailyTriggerInterval)
		defer ticker.Stop()
		for range ticker.C {
			runSystemTaskDailyTriggerPass(time.Now())
		}
	})
}

// runSystemTaskDailyTriggerPass 按上海时间判定是否创建当天的一次性任务（窗口错过可补建）：
//   - log_stats_daily_refresh：当天还没建过（无 pending/running 且当天未创建）时任意时间都可补建；
//   - log_hot_cleanup：允许窗口 02:00–06:00 内未建过时补建（冷表开关关闭不建）。
func runSystemTaskDailyTriggerPass(now time.Time) {
	shanghaiNow := now.In(model.LogShanghaiLocation())
	todayStart := model.LogDayStartUnix(shanghaiNow.Unix())
	if model.LogStatsBackfillAvailable() {
		// 汇总表 log_stats_daily 仅 PG 日志库使用：非 PG 或表不存在时不创建刷新任务。
		payload := LogStatsDailyRefreshPayload{}
		if logStatsDailyFirstRunBackfillNeeded() {
			// 首次运行同时回填最近 30 个完整自然日（方案 §16 步骤 1 初始回填）。
			payload.BackfillDays = logStatsDailyBackfillDays
		}
		ensureLogStatsDailyRefreshTask(todayStart, payload, now.Unix())
	} else if model.LogStatsDailyEnabled() {
		logger.LogWarn(context.Background(), "system task daily trigger skipped: log_stats_daily_enabled is on but log_stats_daily table is missing")
	}
	if inLogHotCleanupTriggerWindow(shanghaiNow) && model.LogArchiveRoutingAvailable() && model.LogHotDeleteEnabled() {
		ensureDailySystemTask(model.SystemTaskTypeLogHotCleanup, todayStart, LogHotCleanupPayload{})
	}
	// 过期授信快照清理独立于热表删除开关：只要冷表读取可用就每天清理，
	// 避免业务侧暂不删热表时 90 天前的归档快照长期堆积。
	if model.LogArchiveRoutingAvailable() && model.LogArchiveTableAvailable() {
		ensureDailySystemTask(model.SystemTaskTypeCreditSnapshotCleanup, todayStart, CreditSnapshotCleanupPayload{})
	}
}

// inLogHotCleanupTriggerWindow 清理任务允许创建/补建的时间窗：[02:00, 06:00) 上海时间。
func inLogHotCleanupTriggerWindow(now time.Time) bool {
	elapsed := time.Duration(now.Hour())*time.Hour + time.Duration(now.Minute())*time.Minute + time.Duration(now.Second())*time.Second
	return elapsed >= time.Duration(logHotCleanupTriggerStartHour)*time.Hour &&
		elapsed < time.Duration(logHotCleanupTriggerEndHour)*time.Hour
}

// logStatsDailyFirstRunBackfillNeeded 首次运行判定：尚未记录完整回填水位时返回 true，
// 由触发器任务顺带完成最近 30 个完整自然日回填（方案 §16 步骤 1）。
// 水位只在 30 天回填/自动补缺成功完成后写入；首次失败不会留下水位，当天会在指数退避后
// 做有限次重试，仍未成功则由下一个自然日的每日触发继续回填。
func logStatsDailyFirstRunBackfillNeeded() bool {
	_, ok := logStatsDailyWatermarkDay(common.GetTimestamp())
	return !ok
}

// EnqueueLogStatsDailyBackfill 手动创建一次「回填最近 days 个完整自然日汇总」任务
// （默认 30 天，可重跑，幂等 upsert）。供运维在方案 §16 步骤 1 初始化汇总表时触发；
// 已有同类型 pending/running 任务时返回该任务、不重复创建。
func EnqueueLogStatsDailyBackfill(days int) (*model.SystemTask, bool, error) {
	if days <= 0 {
		days = logStatsDailyBackfillDays
	}
	if days > logStatsDailyMaxBackfillDays {
		days = logStatsDailyMaxBackfillDays
	}
	return EnqueueSystemTask(model.SystemTaskTypeLogStatsDailyRefresh, LogStatsDailyRefreshPayload{BackfillDays: days})
}

// ensureDailySystemTask 创建当天的一次性任务：
//   - 已有同类型 pending/running 任务时不建；
//   - 当天已经建过同类型任务（含已结束）时不重复建；
//   - CreateSystemTask 的 active_key 唯一索引保证多实例并发只成功一个，重复创建错误忽略。
func ensureDailySystemTask(taskType string, todayStart int64, payload any) {
	active, err := model.GetActiveSystemTask(taskType)
	if err != nil {
		logger.LogWarn(context.Background(), fmt.Sprintf("system task daily trigger active lookup failed: type=%s err=%v", taskType, err))
		return
	}
	if active != nil {
		return
	}
	latest, err := model.GetLatestSystemTask(taskType)
	if err != nil {
		logger.LogWarn(context.Background(), fmt.Sprintf("system task daily trigger latest lookup failed: type=%s err=%v", taskType, err))
		return
	}
	if latest != nil && latest.CreatedAt >= todayStart {
		return
	}
	if _, err := model.CreateSystemTask(taskType, payload, nil); err != nil {
		// active_key 唯一索引冲突（其它实例已创建）等错误直接忽略。
		return
	}
	notifySystemTaskRunner()
}

// ensureLogStatsDailyRefreshTask 在普通每日去重基础上，为「首次 30 天回填失败」增加
// 当天有限重试：失败任务不再因为今天已建过而压到次日；重试需满足指数退避间隔，
// 且当天失败次数达到上限后停止，交由次日每日触发继续。
func ensureLogStatsDailyRefreshTask(todayStart int64, payload LogStatsDailyRefreshPayload, nowUnix int64) {
	active, err := model.GetActiveSystemTask(model.SystemTaskTypeLogStatsDailyRefresh)
	if err != nil {
		logger.LogWarn(context.Background(), fmt.Sprintf("system task daily trigger active lookup failed: type=%s err=%v", model.SystemTaskTypeLogStatsDailyRefresh, err))
		return
	}
	if active != nil {
		return
	}
	latest, err := model.GetLatestSystemTask(model.SystemTaskTypeLogStatsDailyRefresh)
	if err != nil {
		logger.LogWarn(context.Background(), fmt.Sprintf("system task daily trigger latest lookup failed: type=%s err=%v", model.SystemTaskTypeLogStatsDailyRefresh, err))
		return
	}
	if payload.BackfillDays > 0 {
		payload.Attempt = 1
	}
	if latest != nil && latest.Status == model.SystemTaskStatusFailed && latest.Result != "" {
		var failure logStatsBackfillFailure
		if common.UnmarshalJsonStr(latest.Result, &failure) == nil && failure.Blocked {
			// 永久错误不在当天重试。跨日后先确认汇总表及写权限已恢复。
			if latest.CreatedAt >= todayStart {
				return
			}
			var ready bool
			if err := model.LOG_DB.Raw(`SELECT COALESCE(bool_and(has_table_privilege(to_regclass('log_stats_daily'), p)), false)
				FROM unnest(ARRAY['SELECT','INSERT','UPDATE','DELETE']) AS required(p)`).Scan(&ready).Error; err != nil || !ready {
				return
			}
		}
	}
	if latest != nil && latest.CreatedAt >= todayStart {
		retryFirstBackfill := payload.BackfillDays > 0 && latest.Status == model.SystemTaskStatusFailed
		if !retryFirstBackfill {
			return
		}
		failedCount, countErr := model.CountSystemTasksSince(
			model.SystemTaskTypeLogStatsDailyRefresh, model.SystemTaskStatusFailed, todayStart)
		if countErr != nil {
			logger.LogWarn(context.Background(), fmt.Sprintf("system task daily trigger failed-count lookup failed: type=%s err=%v", model.SystemTaskTypeLogStatsDailyRefresh, countErr))
			return
		}
		if failedCount >= logStatsDailyFirstBackfillMaxAttempts {
			return
		}
		lastFinished := latest.UpdatedAt
		if lastFinished <= 0 {
			lastFinished = latest.CreatedAt
		}
		payload.Attempt = int(failedCount) + 1
		backoff := logStatsDailyFirstBackfillRetryInterval * (1 << max(0, failedCount-1))
		if nowUnix < lastFinished+int64(backoff/time.Second) {
			return
		}
	}
	if _, err := model.CreateSystemTask(model.SystemTaskTypeLogStatsDailyRefresh, payload, nil); err != nil {
		// active_key 唯一索引冲突（其它实例已创建）等错误直接忽略。
		return
	}
	notifySystemTaskRunner()
}

// 旧任务按时间排空快照，不能与归档日志共存；已排队任务也必须在执行时检查。
func checkLegacyLogCleanup() error {
	if model.LogArchiveRoutingAvailable() || model.LogArchiveHasData() {
		return errors.New("已启用日志归档或存在冷表数据，禁止旧日志清理，请使用归档清理任务")
	}
	return nil
}

func StartLogCleanupTask(targetTimestamp int64) (*model.SystemTask, error) {
	if err := checkLegacyLogCleanup(); err != nil {
		return nil, err
	}
	if targetTimestamp <= 0 {
		return nil, errors.New("target timestamp is required")
	}

	activeTask, err := model.GetActiveSystemTask(model.SystemTaskTypeLogCleanup)
	if err != nil {
		return nil, err
	}
	if activeTask != nil {
		return activeTask, nil
	}

	payload := LogCleanupPayload{
		TargetTimestamp: targetTimestamp,
		BatchSize:       logCleanupBatchSize,
	}
	state := LogCleanupState{}
	task, err := model.CreateSystemTask(model.SystemTaskTypeLogCleanup, payload, state)
	if err != nil {
		activeTask, activeErr := model.GetActiveSystemTask(model.SystemTaskTypeLogCleanup)
		if activeErr == nil && activeTask != nil {
			return activeTask, nil
		}
		return nil, err
	}
	notifySystemTaskRunner()
	return task, nil
}

// EnqueueSystemTask creates an on-demand task of the given type. The returned
// bool is true only when a new pending row was created; false means an active
// task of the same type already exists and was returned.
func EnqueueSystemTask(taskType string, payload any) (*model.SystemTask, bool, error) {
	activeTask, err := model.GetActiveSystemTask(taskType)
	if err != nil {
		return nil, false, err
	}
	if activeTask != nil {
		return activeTask, false, nil
	}

	task, err := model.CreateSystemTask(taskType, payload, nil)
	if err != nil {
		activeTask, activeErr := model.GetActiveSystemTask(taskType)
		if activeErr == nil && activeTask != nil {
			return activeTask, false, nil
		}
		return nil, false, err
	}
	notifySystemTaskRunner()
	return task, true, nil
}

// runSystemTaskClaimPass tries to claim one pending task per registered type
// and dispatches each claimed task in its own goroutine so a long-running
// handler (e.g. channel test) never blocks another type (e.g. log cleanup).
func runSystemTaskClaimPass(runnerID string) {
	handlers := registeredSystemTaskHandlers()
	taskTypes := make([]string, 0, len(handlers))
	for _, handler := range handlers {
		taskTypes = append(taskTypes, handler.Type())
	}
	pendingTasks, err := model.FindEarliestPendingSystemTasks(taskTypes)
	if err != nil {
		logger.LogWarn(context.Background(), fmt.Sprintf("system task runner query failed: %v", err))
		return
	}
	for _, handler := range handlers {
		task := pendingTasks[handler.Type()]
		if task == nil {
			continue
		}
		claimedTask, claimed, err := model.ClaimSystemTask(task.ID, handler.Type(), runnerID, systemTaskLockUntil())
		if err != nil {
			logger.LogWarn(context.Background(), fmt.Sprintf("system task claim failed: %v", err))
			continue
		}
		if !claimed {
			continue
		}
		dispatchHandler := handler
		dispatchTask := claimedTask
		gopool.Go(func() {
			runWithLeaseHeartbeat(dispatchTask, runnerID, func(ctx context.Context) {
				dispatchHandler.Run(ctx, dispatchTask, runnerID)
			})
		})
	}
}

// runSystemTaskScheduler creates a new task row for each enabled scheduled
// handler whose interval has elapsed since its last run and that has no active
// row. The task active_key unique index deduplicates concurrent creation while
// the per-type lock guarantees only one runner executes the task.
func runSystemTaskScheduler() {
	now := common.GetTimestamp()
	handlers := registeredSystemTaskHandlers()
	scheduledHandlers := make([]ScheduledSystemTaskHandler, 0, len(handlers))
	taskTypes := make([]string, 0, len(handlers))
	for _, handler := range handlers {
		scheduled, ok := handler.(ScheduledSystemTaskHandler)
		if !ok || !scheduled.Enabled() {
			continue
		}
		scheduledHandlers = append(scheduledHandlers, scheduled)
		taskTypes = append(taskTypes, scheduled.Type())
	}
	latestTasks, err := model.GetLatestSystemTasks(taskTypes)
	if err != nil {
		logger.LogWarn(context.Background(), fmt.Sprintf("system task scheduler query failed: %v", err))
		return
	}
	for _, scheduled := range scheduledHandlers {
		latest := latestTasks[scheduled.Type()]
		if latest != nil {
			if latest.Status == model.SystemTaskStatusPending || latest.Status == model.SystemTaskStatusRunning {
				continue // an active row already exists
			}
			if now-latest.UpdatedAt < int64(scheduled.Interval().Seconds()) {
				continue // not due yet
			}
		}
		if _, err := model.CreateSystemTask(scheduled.Type(), scheduled.NewPayload(), nil); err != nil {
			activeTask, activeErr := model.GetActiveSystemTask(scheduled.Type())
			if activeErr == nil && activeTask != nil {
				continue
			}
			if activeErr != nil {
				logger.LogWarn(context.Background(), fmt.Sprintf("system task scheduler active lookup failed: type=%s err=%v", scheduled.Type(), activeErr))
			}
			logger.LogWarn(context.Background(), fmt.Sprintf("system task scheduler create failed: type=%s err=%v", scheduled.Type(), err))
			continue
		}
	}
}

// runWithLeaseHeartbeat renews the per-type lock on a background ticker while
// fn runs. The TTL is a crash-detection window, not a task time limit: an
// arbitrarily long handler stays alive as long as the heartbeat succeeds.
func runWithLeaseHeartbeat(task *model.SystemTask, runnerID string, fn func(ctx context.Context)) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	interval := systemTaskLockTTL / 3
	if interval <= 0 {
		interval = systemTaskLockTTL
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	done := make(chan struct{})

	go func() {
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				if err := model.RenewSystemTaskLock(task.TaskID, runnerID, systemTaskLockUntil()); err != nil {
					cancel()
					return
				}
			}
		}
	}()

	fn(ctx)
	close(done)
}

func runLogCleanupTask(ctx context.Context, task *model.SystemTask, runnerID string) {
	payload := LogCleanupPayload{}
	if err := task.DecodePayload(&payload); err != nil {
		failSystemTask(task, runnerID, err)
		return
	}
	if payload.TargetTimestamp <= 0 {
		failSystemTask(task, runnerID, errors.New("target timestamp is required"))
		return
	}
	if payload.BatchSize <= 0 {
		payload.BatchSize = logCleanupBatchSize
	}

	state := LogCleanupState{}
	if err := task.DecodeState(&state); err != nil {
		failSystemTask(task, runnerID, err)
		return
	}

	// 先确认授信侧表可用，避免侧表缺失时日志已删而侧行无法清理。
	if err := model.EnsureCreditLogSnapshotTableReady(); err != nil {
		failSystemTask(task, runnerID, err)
		return
	}

	for {
		remaining, err := model.CountOldLog(ctx, payload.TargetTimestamp)
		if err != nil {
			failSystemTask(task, runnerID, err)
			return
		}
		syncLogCleanupStateFromRemaining(&state, remaining)
		if err := model.UpdateSystemTaskState(task.TaskID, runnerID, state); err != nil {
			logSystemTaskLockError(ctx, task, err)
			return
		}
		if state.Remaining == 0 {
			break
		}

		// Track whether this pass deleted anything so a fresh recount that still
		// reports remaining rows resumes immediately instead of waiting for the
		// lock to expire. If a whole pass deletes nothing while rows remain, the
		// rows cannot be removed and we fail instead of busy-looping.
		progressed := false
		for state.Remaining > 0 {
			if err := checkLegacyLogCleanup(); err != nil {
				failSystemTask(task, runnerID, err)
				return
			}
			rowsAffected, logIds, err := model.DeleteOldLogBatch(ctx, payload.TargetTimestamp, payload.BatchSize)
			if err != nil {
				failSystemTask(task, runnerID, err)
				return
			}
			if rowsAffected == 0 {
				break
			}
			progressed = true
			// 先删日志再按 log_id 清理对应授信侧行；中断后最多残留快照，不会出现日志在而快照已清空。
			if _, err := model.DeleteCreditSnapshotsByLogIds(ctx, logIds, payload.TargetTimestamp); err != nil {
				failSystemTask(task, runnerID, err)
				return
			}

			state.Processed += rowsAffected
			if state.Total < state.Processed {
				state.Total = state.Processed
			}
			if state.Remaining > rowsAffected {
				state.Remaining -= rowsAffected
			} else {
				state.Remaining = 0
			}
			state.Progress = logCleanupProgress(state.Processed, state.Total)

			if err := model.UpdateSystemTaskState(task.TaskID, runnerID, state); err != nil {
				logSystemTaskLockError(ctx, task, err)
				return
			}
		}

		if !progressed {
			failSystemTask(task, runnerID, errors.New("no log rows were deleted"))
			return
		}
	}

	// 日志已清空后，再排空无对应日志的遗留侧行；日志与快照均已过保留窗，不影响保留窗数据。
	for {
		if err := checkLegacyLogCleanup(); err != nil {
			failSystemTask(task, runnerID, err)
			return
		}
		deleted, err := model.DeleteOldCreditSnapshotBatch(ctx, payload.TargetTimestamp, payload.BatchSize)
		if err != nil {
			failSystemTask(task, runnerID, err)
			return
		}
		if deleted == 0 {
			break
		}
	}

	state.Remaining = 0
	state.Progress = 100
	if state.Total < state.Processed {
		state.Total = state.Processed
	}
	if err := model.UpdateSystemTaskState(task.TaskID, runnerID, state); err != nil {
		logSystemTaskLockError(ctx, task, err)
		return
	}

	result := LogCleanupResult{DeletedCount: state.Processed}
	if err := model.FinishSystemTask(task.TaskID, runnerID, model.SystemTaskStatusSucceeded, result, ""); err != nil {
		logSystemTaskLockError(ctx, task, err)
	}
}

func syncLogCleanupStateFromRemaining(state *LogCleanupState, remaining int64) {
	if state.Total <= 0 {
		state.Total = remaining
		state.Processed = 0
	} else {
		processedFromRemaining := state.Total - remaining
		if processedFromRemaining > state.Processed {
			state.Processed = processedFromRemaining
		}
	}
	if state.Processed < 0 {
		state.Processed = 0
	}
	state.Remaining = remaining
	state.Progress = logCleanupProgress(state.Processed, state.Total)
}

func logCleanupProgress(processed int64, total int64) int {
	if total <= 0 {
		return 100
	}
	if processed <= 0 {
		return 0
	}
	if processed >= total {
		return 100
	}
	return int(processed * 100 / total)
}

func systemTaskLockUntil() int64 {
	return common.GetTimestamp() + int64(systemTaskLockTTL.Seconds())
}

// SystemTaskProgress is the state shape used by handlers that report percentage
// progress (channel test, model update). The frontend reads the progress field
// (0-100) to render a per-task progress indicator.
type SystemTaskProgress struct {
	Total     int `json:"total"`
	Processed int `json:"processed"`
	Progress  int `json:"progress"`
}

// NewSystemTaskProgressReporter returns a throttled progress callback bound to a
// running task. Handlers call it with (processed, total) as they iterate work;
// it persists a {processed,total,progress} state at most once every ~2s, always
// emitting the first update and the final 100%.
// Lock-loss errors are ignored: the lease heartbeat cancels the handler ctx on
// loss, so progress writes are best-effort and never abort the run themselves.
// The returned func is single-goroutine only (call it from the handler loop).
func NewSystemTaskProgressReporter(task *model.SystemTask, runnerID string) func(processed, total int) {
	const minWriteInterval = 2 * time.Second
	var (
		lastWriteAt  time.Time
		lastProgress = -1
	)
	return func(processed, total int) {
		progress := 100
		if total > 0 {
			progress = processed * 100 / total
		}
		if progress < 0 {
			progress = 0
		} else if progress > 100 {
			progress = 100
		}

		if progress < 100 {
			if progress == lastProgress {
				return
			}
			if !lastWriteAt.IsZero() && time.Since(lastWriteAt) < minWriteInterval {
				return
			}
		}
		lastProgress = progress
		lastWriteAt = time.Now()

		state := SystemTaskProgress{Total: total, Processed: processed, Progress: progress}
		_ = model.UpdateSystemTaskState(task.TaskID, runnerID, state)
	}
}

type logStatsBackfillFailure struct {
	Attempt   int  `json:"attempt"`
	Blocked   bool `json:"blocked"`
	Exhausted bool `json:"exhausted"`
}

func failSystemTask(task *model.SystemTask, runnerID string, err error) {
	var result any
	message := err.Error()
	if task.Type == model.SystemTaskTypeLogStatsDailyRefresh {
		var payload LogStatsDailyRefreshPayload
		if task.DecodePayload(&payload) == nil && payload.Attempt > 0 {
			var sqlErr interface{ SQLState() string }
			blocked := errors.As(err, &sqlErr) && (sqlErr.SQLState() == "42P01" || sqlErr.SQLState() == "42501")
			exhausted := !blocked && payload.Attempt >= logStatsDailyFirstBackfillMaxAttempts
			result = logStatsBackfillFailure{Attempt: payload.Attempt, Blocked: blocked, Exhausted: exhausted}
			reason := "等待重试"
			if blocked {
				reason = "blocked：缺表或权限不足，暂停自动重试"
			} else if exhausted {
				reason = "当日重试已耗尽"
			}
			message = fmt.Sprintf("log_stats_daily 首次回填 %d/%d，%s：%s", payload.Attempt, logStatsDailyFirstBackfillMaxAttempts, reason, message)
		}
	}
	if finishErr := model.FinishSystemTask(task.TaskID, runnerID, model.SystemTaskStatusFailed, result, message); finishErr != nil {
		logger.LogWarn(context.Background(), fmt.Sprintf("system task %s failed to save failure state: %v (cause: %s)", task.TaskID, finishErr, message))
		return
	}
	logger.LogWarn(context.Background(), fmt.Sprintf("system task %s failed: %s", task.TaskID, message))
}

func logSystemTaskLockError(ctx context.Context, task *model.SystemTask, err error) {
	if errors.Is(err, model.ErrSystemTaskLockLost) {
		logger.LogWarn(ctx, fmt.Sprintf("system task %s lock lost", task.TaskID))
		return
	}
	logger.LogWarn(ctx, fmt.Sprintf("system task %s update failed: %v", task.TaskID, err))
}
