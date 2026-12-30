package model

import (
	"context"
	"database/sql"
	"fmt"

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
	// 从当前连续 ready 边界之后继续补种；批量写入中途失败时下次可从新的边界续跑，
	// 不再因为“已有 ready 记录”而永久跳过剩余日期。
	if boundary, ok := LogArchiveReadyBefore(); ok {
		if boundary >= hotStart {
			return nil
		}
		if boundary > startDay {
			startDay = boundary
		}
	}
	// 热表无数据的日期标记 ready（包括两表都为空的空白日）；遇到第一个热表仍有数据的日期
	// 立即停止，保证 ready 始终是从最早日期开始的连续前缀，避免断层阻断后续冷表路由。
	const maxDays = 5000
	now := common.GetTimestamp()
	days := make([]LogArchiveDay, 0)
	truncated := false
	for day := startDay; day < hotStart; day += LogSecondsPerDay {
		if len(days) >= maxDays {
			truncated = true
			break
		}
		if logTableHasDay("logs", day) {
			break
		}
		days = append(days, LogArchiveDay{
			DayStart:   day,
			Status:     LogArchiveDayStatusReady,
			VerifiedAt: now,
			UpdatedAt:  now,
		})
	}
	if truncated {
		common.SysError("seed log_archive_days: more than 5000 candidate days; remaining days will be marked during cleanup")
	}
	if len(days) == 0 {
		return nil
	}
	common.SysLog(fmt.Sprintf("seed log_archive_days ready: days=%d from=%s to=%s",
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
