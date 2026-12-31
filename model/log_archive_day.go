package model

import (
	"context"
	"database/sql"
	"fmt"
	"math"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	LogArchiveDayTableName   = "log_archive_days"
	LogArchiveDayStatusReady = "ready"
)

// LogArchiveDay 记录每个自然日是否已经完整归档并通过热/冷整日校验。
// 查询路由只信任 ready 的日期；未 ready 的日期继续读热表，避免午夜到清理完成之间的空档。
type LogArchiveDay struct {
	DayStart   int64  `json:"day_start" gorm:"primaryKey;autoIncrement:false"`
	Status     string `json:"status" gorm:"size:16;not null;default:'';index"`
	VerifiedAt int64  `json:"verified_at" gorm:"not null;default:0"`
	UpdatedAt  int64  `json:"updated_at" gorm:"not null;default:0"`
}

func (LogArchiveDay) TableName() string {
	return LogArchiveDayTableName
}

func EnsureLogArchiveStateTables(db *gorm.DB) error {
	if db == nil {
		return nil
	}
	if !db.Migrator().HasTable(LogArchiveDayTableName) {
		if err := db.AutoMigrate(&LogArchiveDay{}); err != nil {
			return err
		}
	}
	if !db.Migrator().HasTable(LogStatsDailyDayTableName) {
		if err := db.AutoMigrate(&LogStatsDailyDay{}); err != nil {
			return err
		}
	}
	return nil
}

func logArchiveDayTableExists() bool {
	return LOG_DB != nil && LOG_DB.Migrator().HasTable(LogArchiveDayTableName)
}

// MarkLogArchiveDaysReadyBetween 把 [startDay, endDay) 内每个自然日标记为 ready。
// 用于清理任务跳过无热表数据的空白日期时补齐连续归档边界，避免空白日阻断后续日期的冷表路由。
func MarkLogArchiveDaysReadyBetween(ctx context.Context, startDay, endDay int64) error {
	if endDay <= startDay || startDay <= 0 {
		return nil
	}
	if err := EnsureLogArchiveStateTables(LOG_DB); err != nil {
		return err
	}
	const maxDays = 400
	now := common.GetTimestamp()
	days := make([]LogArchiveDay, 0)
	for day := startDay; day < endDay && len(days) < maxDays; day += LogSecondsPerDay {
		days = append(days, LogArchiveDay{
			DayStart:   day,
			Status:     LogArchiveDayStatusReady,
			VerifiedAt: now,
			UpdatedAt:  now,
		})
	}
	if len(days) == 0 {
		return nil
	}
	return LOG_DB.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "day_start"}},
		DoUpdates: clause.Assignments(map[string]any{
			"status":      LogArchiveDayStatusReady,
			"verified_at": now,
			"updated_at":  now,
		}),
	}).Create(&days).Error
}

// MarkLogArchiveDayReady 在整日热/冷校验通过后标记该日可安全从冷表读取。
func MarkLogArchiveDayReady(ctx context.Context, dayStart int64) error {
	if dayStart <= 0 {
		return fmt.Errorf("invalid archive day start %d", dayStart)
	}
	if err := EnsureLogArchiveStateTables(LOG_DB); err != nil {
		return err
	}
	now := common.GetTimestamp()
	return LOG_DB.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "day_start"}},
		DoUpdates: clause.Assignments(map[string]any{
			"status":      LogArchiveDayStatusReady,
			"verified_at": now,
			"updated_at":  now,
		}),
	}).Create(&LogArchiveDay{
		DayStart:   dayStart,
		Status:     LogArchiveDayStatusReady,
		VerifiedAt: now,
		UpdatedAt:  now,
	}).Error
}

// SeedLogArchiveDaysReadyForExistingArchive 在清理任务开始前，把「冷表已有数据、热表已无数据」
// 的历史自然日标记为 ready。用于上线前已手工迁移过冷表数据的场景：状态表首次出现记录后，
// 这些日期不能被判为未 ready 而路由回已清空的热表。
func SeedLogArchiveDaysReadyForExistingArchive(ctx context.Context) error {
	if LOG_DB == nil || !common.UsingLogDatabase(common.DatabaseTypePostgreSQL) {
		return nil
	}
	if !LOG_DB.Migrator().HasTable(LogArchiveTableName) || !LOG_DB.Migrator().HasTable("logs") {
		return nil
	}
	var minCreated int64
	if err := LOG_DB.Table(LogArchiveTableName).
		Select("COALESCE(MIN(created_at), 0)").
		Scan(&minCreated).Error; err != nil {
		return err
	}
	if minCreated <= 0 {
		return nil
	}
	if err := EnsureLogArchiveStateTables(LOG_DB); err != nil {
		return err
	}
	hotStart := LogHotStartUnix(common.GetTimestamp())
	startDay := LogDayStartUnix(minCreated)
	if startDay >= hotStart {
		return nil
	}
	// 不依赖连续前缀：遍历整个候选区间，已有 ready 的日期跳过；热表无数据的日期全部标记 ready
	// （包括乱序、异常日空洞之后的历史日期），保证倒序清理后不会遗漏“热表已空、冷表有数据”的日期。
	maxDays := 5000
	now := common.GetTimestamp()
	existingReady := make(map[int64]struct{})
	if readyDays, hasState := LogArchiveReadyDayStarts(startDay, hotStart); hasState {
		for _, d := range readyDays {
			existingReady[d] = struct{}{}
		}
	}
	days := make([]LogArchiveDay, 0)
	truncated := false
	unverified := 0
	firstUnverified := ""
	for day := startDay; day < hotStart; day += LogSecondsPerDay {
		if len(days) >= maxDays {
			truncated = true
			break
		}
		if _, ok := existingReady[day]; ok {
			continue
		}
		if logTableHasDay("logs", day) {
			continue
		}
		// 热表已无数据的日期，只有冷表确实有数据且通过日汇总完整性校验时才补种 ready；
		// 两边都为空的空白日或无法校验完整性的日期不自动标记，避免未确认数据被直接信任。
		if !logTableHasDay(LogArchiveTableName, day) {
			continue
		}
		if err := VerifyLogArchiveDayCompleteness(day); err != nil {
			unverified++
			if firstUnverified == "" {
				firstUnverified = LogStatsDateLowerBound(day) + ": " + err.Error()
			}
			continue
		}
		days = append(days, LogArchiveDay{
			DayStart:   day,
			Status:     LogArchiveDayStatusReady,
			VerifiedAt: now,
			UpdatedAt:  now,
		})
	}
	if unverified > 0 {
		common.SysError(fmt.Sprintf("seed log_archive_days: skipped %d unverified hot-empty days (first: %s)", unverified, firstUnverified))
	}
	if truncated {
		common.SysError("seed log_archive_days: more than 5000 candidate days; remaining days will be marked during cleanup")
	}
	if len(days) == 0 {
		return nil
	}
	common.SysLog(fmt.Sprintf("seed log_archive_days ready from existing archive (please verify archive data completeness): days=%d from=%s to=%s",
		len(days), LogStatsDateLowerBound(days[0].DayStart), LogStatsDateLowerBound(days[len(days)-1].DayStart)))
	return LOG_DB.WithContext(ctx).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "day_start"}},
		DoUpdates: clause.Assignments(map[string]any{
			"status":      LogArchiveDayStatusReady,
			"verified_at": now,
			"updated_at":  now,
		}),
	}).CreateInBatches(&days, 200).Error
}

// VerifyLogArchiveDayCompleteness 在热表已无该日数据时，用 daily_summaries 的日汇总指标
// 校验冷表该日数据是否完整。冷表无数据、daily_summaries 无该日记录或关键指标不一致均返回错误。
func VerifyLogArchiveDayCompleteness(dayStart int64) error {
	if LOG_DB == nil || DB == nil {
		return fmt.Errorf("log database is not initialized")
	}
	statDate := LogStatsDateLowerBound(dayStart)
	if !DB.Migrator().HasTable(&DailySummary{}) {
		return fmt.Errorf("cold day %s cannot be verified: daily_summaries table is missing", statDate)
	}
	var summary DailySummary
	if err := DB.Where("stat_date = ?", statDate).Limit(1).Find(&summary).Error; err != nil {
		return fmt.Errorf("read daily summary for %s: %w", statDate, err)
	}
	if summary.StatDate == "" {
		return fmt.Errorf("cold day %s cannot be verified: daily summary not found", statDate)
	}
	var cold struct {
		RowCount       int64
		Quota          int64
		RequestCount   int64
		RechargeAmount float64
	}
	err := LOG_DB.Table(LogArchiveTableName).
		Where("created_at >= ? AND created_at < ?", dayStart, dayStart+LogSecondsPerDay).
		Select(fmt.Sprintf(
			"COUNT(*) AS row_count, %s AS quota, "+
				"COUNT(CASE WHEN type = %d THEN 1 END) AS request_count, "+
				"COALESCE(SUM(CASE WHEN type = %d AND operation_type = ? AND quota_type = ? THEN recharge_input_amount ELSE 0 END), 0) AS recharge_amount",
			NetQuotaSumExpr(), LogTypeConsume, LogTypeManage,
		), OperationTypeQuota, QuotaTypeRecharge).
		Scan(&cold).Error
	if err != nil {
		return fmt.Errorf("aggregate cold day %s: %w", statDate, err)
	}
	if cold.RowCount <= 0 {
		return fmt.Errorf("cold day %s has no rows", statDate)
	}
	if cold.Quota != summary.Quota || cold.RequestCount != summary.RequestCount ||
		math.Abs(cold.RechargeAmount-summary.RechargeAmount) > 1e-6 {
		return fmt.Errorf("cold day %s does not match daily summary: cold=[quota=%d requests=%d recharge=%.6f] summary=[quota=%d requests=%d recharge=%.6f]",
			statDate, cold.Quota, cold.RequestCount, cold.RechargeAmount,
			summary.Quota, summary.RequestCount, summary.RechargeAmount)
	}
	return nil
}

// LogArchiveReadyDayStarts 返回区间 [start, end) 内状态为 ready 的自然日起点（升序）。
// start<=0 表示不设下界，end<=0 表示不设上界。第二个返回值表示状态表是否已有 ready 记录；
// 状态表缺失、不可用或无任何 ready 记录时返回 hasState=false，调用方沿用旧的时间边界逻辑。
func LogArchiveReadyDayStarts(start, end int64) ([]int64, bool) {
	if LOG_DB == nil || !common.UsingLogDatabase(common.DatabaseTypePostgreSQL) {
		return nil, false
	}
	if !logArchiveDayTableExists() {
		return nil, false
	}
	q := LOG_DB.Model(&LogArchiveDay{}).Where("status = ?", LogArchiveDayStatusReady)
	if start > 0 {
		q = q.Where("day_start >= ?", start)
	}
	if end > 0 {
		q = q.Where("day_start < ?", end)
	}
	var days []int64
	if err := q.Order("day_start ASC").Pluck("day_start", &days).Error; err != nil {
		common.SysError("failed to read log_archive_days ready days: " + err.Error())
		return nil, false
	}
	if len(days) > 0 {
		return days, true
	}
	var total int64
	if err := LOG_DB.Model(&LogArchiveDay{}).
		Where("status = ?", LogArchiveDayStatusReady).
		Count(&total).Error; err != nil {
		common.SysError("failed to count log_archive_days ready days: " + err.Error())
		return nil, false
	}
	return nil, total > 0
}

// LogArchiveReadyRanges 返回所有 ready 日期组成的连续时间区间（升序）。
// 第二个返回值表示状态表是否已有 ready 记录；没有 ready 记录时返回 nil,false。
func LogArchiveReadyRanges() ([]LogTimeRange, bool) {
	days, hasState := LogArchiveReadyDayStarts(0, 0)
	if !hasState {
		return nil, false
	}
	ranges := make([]LogTimeRange, 0, len(days))
	for _, day := range days {
		if len(ranges) > 0 && ranges[len(ranges)-1].End == day {
			ranges[len(ranges)-1].End = day + LogSecondsPerDay
			continue
		}
		ranges = append(ranges, LogTimeRange{Start: day, End: day + LogSecondsPerDay})
	}
	return ranges, true
}

// logArchiveColdQueryRanges 返回查冷表时应加的时间区间：
//   - 状态表已有 ready 记录：只查 ready 日期对应的区间（未 ready 日期由热表查询负责）；
//   - 状态表尚无 ready 记录：返回不设界的单区间（兼容旧逻辑，调用方仍会查热表合并去重）。
func logArchiveColdQueryRanges() []LogTimeRange {
	ranges, hasState := LogArchiveReadyRanges()
	if !hasState {
		return []LogTimeRange{{}}
	}
	return ranges
}

// LogArchiveReadyBefore 返回从最早 ready 日期开始、连续 ready 的自然日边界（右开）。
// 清理任务按最早日期顺序推进，正常情况下 ready 日期是连续前缀；这里逐个自然日
// 校验连续性，遇到第一个未 ready 的日期即停止，避免把中间未 ready 的日期误路由到冷表。
// 状态表不存在或尚无 ready 记录时返回 false，由调用方沿用旧的时间窗口降级逻辑。
func LogArchiveReadyBefore() (int64, bool) {
	if LOG_DB == nil || !common.UsingLogDatabase(common.DatabaseTypePostgreSQL) {
		return 0, false
	}
	if !logArchiveDayTableExists() {
		return 0, false
	}
	// 用窗口函数在数据库侧直接找出连续前缀的结束边界（右开），避免每次查询把全部 ready 日期
	// 拉回 Go 逐日遍历：首个不连续日期返回 prev+1 天，否则返回最大 ready 日期+1 天。
	var boundary sql.NullInt64
	if err := LOG_DB.Raw(
		"SELECT COALESCE("+
			"MIN(CASE WHEN day_start <> prev_day + "+fmt.Sprintf("%d", LogSecondsPerDay)+" THEN prev_day + "+fmt.Sprintf("%d", LogSecondsPerDay)+" END), "+
			"MAX(day_start) + "+fmt.Sprintf("%d", LogSecondsPerDay)+") AS boundary "+
			"FROM (SELECT day_start, LAG(day_start) OVER (ORDER BY day_start) AS prev_day FROM "+LogArchiveDayTableName+" WHERE status = ?) t",
		LogArchiveDayStatusReady,
	).Scan(&boundary).Error; err != nil {
		common.SysError("failed to read log_archive_days ready boundary: " + err.Error())
		return 0, false
	}
	if !boundary.Valid || boundary.Int64 <= 0 {
		return 0, false
	}
	return boundary.Int64, true
}

// LogArchiveDayReadyStatus 返回指定自然日是否 ready，以及状态表是否已有记录。
// 状态表缺失或尚无 ready 记录时第二返回值为 false，调用方走旧的整窗逻辑。
func LogArchiveDayReadyStatus(dayStart int64) (ready bool, hasState bool) {
	if dayStart <= 0 || LOG_DB == nil || !common.UsingLogDatabase(common.DatabaseTypePostgreSQL) {
		return false, false
	}
	if !logArchiveDayTableExists() {
		return false, false
	}
	var day LogArchiveDay
	err := LOG_DB.Where("day_start = ? AND status = ?", dayStart, LogArchiveDayStatusReady).First(&day).Error
	if err == nil {
		return true, true
	}
	var count int64
	if err := LOG_DB.Model(&LogArchiveDay{}).Where("status = ?", LogArchiveDayStatusReady).Count(&count).Error; err == nil && count > 0 {
		return false, true
	}
	return false, false
}
