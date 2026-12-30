package model

import (
	"context"
	"fmt"
	"time"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const (
	LogStatsDailyDayTableName  = "log_stats_daily_days"
	LogStatsDailyDayStatusDone = "completed"
)

// LogStatsDailyDay 记录 log_stats_daily 某自然日是否已完整聚合，避免只看“该日有任意一行”
// 就误判为完整汇总。
type LogStatsDailyDay struct {
	DayStart    int64  `json:"day_start" gorm:"primaryKey;autoIncrement:false"`
	Status      string `json:"status" gorm:"size:16;not null;default:'';index"`
	CompletedAt int64  `json:"completed_at" gorm:"not null;default:0"`
	UpdatedAt   int64  `json:"updated_at" gorm:"not null;default:0"`
}

func (LogStatsDailyDay) TableName() string {
	return LogStatsDailyDayTableName
}

func MarkLogStatsDailyDayCompleted(tx *gorm.DB, dayStart int64) error {
	if dayStart <= 0 {
		return fmt.Errorf("invalid log stats day start %d", dayStart)
	}
	if tx == nil {
		tx = LOG_DB
	}
	if err := EnsureLogArchiveStateTables(tx); err != nil {
		return err
	}
	now := common.GetTimestamp()
	return tx.WithContext(context.Background()).Clauses(clause.OnConflict{
		Columns: []clause.Column{{Name: "day_start"}},
		DoUpdates: clause.Assignments(map[string]any{
			"status":       LogStatsDailyDayStatusDone,
			"completed_at": now,
			"updated_at":   now,
		}),
	}).Create(&LogStatsDailyDay{
		DayStart:    dayStart,
		Status:      LogStatsDailyDayStatusDone,
		CompletedAt: now,
		UpdatedAt:   now,
	}).Error
}

// SeedLogStatsDailyDaysFromExisting 在状态表尚无记录时，把 log_stats_daily 中已存在的
// stat_date 全部标记为 completed，兼容升级前已完整回填的历史汇总数据；否则状态表首次
// 出现记录后，这些历史日期会被判为未完成而不再路由到汇总表。
func SeedLogStatsDailyDaysFromExisting(ctx context.Context) error {
	if LOG_DB == nil || !LOG_DB.Migrator().HasTable(LogStatsDailyTableName) {
		return nil
	}
	if err := EnsureLogArchiveStateTables(LOG_DB); err != nil {
		return err
	}
	var count int64
	if err := LOG_DB.Model(&LogStatsDailyDay{}).Count(&count).Error; err != nil {
		return err
	}
	if count > 0 {
		return nil
	}
	type dayRow struct {
		StatDate      string
		TotalLogCount int64
	}
	var rows []dayRow
	if err := LOG_DB.Table(LogStatsDailyTableName).
		Select("CAST(stat_date AS TEXT) AS stat_date, COALESCE(SUM(log_count), 0) AS total_log_count").
		Group("stat_date").
		Scan(&rows).Error; err != nil {
		return err
	}
	if len(rows) == 0 {
		return nil
	}
	now := common.GetTimestamp()
	days := make([]LogStatsDailyDay, 0, len(rows))
	skipped := 0
	for _, r := range rows {
		raw := r.StatDate
		if len(raw) > 10 {
			raw = raw[:10]
		}
		parsed, err := time.ParseInLocation("2006-01-02", raw, logShanghaiLocation)
		if err != nil {
			skipped++
			continue
		}
		// 轻量完整性校验：汇总日 log_count 合计必须为正，避免把中断留下的空/残缺日期标成 completed。
		if r.TotalLogCount <= 0 {
			skipped++
			continue
		}
		days = append(days, LogStatsDailyDay{
			DayStart:    parsed.Unix(),
			Status:      LogStatsDailyDayStatusDone,
			CompletedAt: now,
			UpdatedAt:   now,
		})
	}
	if skipped > 0 {
		common.SysError("seed log_stats_daily_days: skipped " + fmt.Sprintf("%d", skipped) + " incomplete/invalid stat_date rows")
	}
	if len(days) == 0 {
		return nil
	}
	common.SysLog("seed log_stats_daily_days completed: days=" + fmt.Sprintf("%d", len(days)))
	return LOG_DB.WithContext(ctx).Clauses(clause.OnConflict{
		Columns:   []clause.Column{{Name: "day_start"}},
		DoNothing: true,
	}).CreateInBatches(&days, 200).Error
}

// LogStatsDailyCompletedDays 返回区间内已标记 completed 的日期（上海日界字符串）。
// 状态表缺失或为空时返回 hasState=false，调用方回退到旧 log_stats_daily 存在性判断，
// 兼容升级前的历史汇总数据。
func LogStatsDailyCompletedDays(start, end int64) (completed map[string]struct{}, hasState bool, err error) {
	completed = make(map[string]struct{})
	if LOG_DB == nil {
		return completed, false, nil
	}
	if !LOG_DB.Migrator().HasTable(LogStatsDailyDayTableName) {
		return completed, false, nil
	}
	var rows []LogStatsDailyDay
	if err := LOG_DB.Model(&LogStatsDailyDay{}).
		Where("day_start >= ? AND day_start < ? AND status = ?", start, end, LogStatsDailyDayStatusDone).
		Find(&rows).Error; err != nil {
		return completed, false, err
	}
	if len(rows) == 0 {
		var total int64
		if err := LOG_DB.Model(&LogStatsDailyDay{}).Count(&total).Error; err == nil && total > 0 {
			return completed, true, nil
		}
		return completed, false, nil
	}
	for _, row := range rows {
		completed[LogStatsDateLowerBound(row.DayStart)] = struct{}{}
	}
	return completed, true, nil
}
