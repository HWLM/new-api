package model

import (
	"fmt"

	"github.com/QuantumNous/new-api/common"
	"gorm.io/gorm"
)

// LogArchivePreflightStatus 记录启动预检结果，供管理端和任务判断使用。
type LogArchivePreflightStatus struct {
	LogDBPostgres       bool   `json:"log_db_postgres"`
	ArchiveTableExists  bool   `json:"archive_table_exists"`
	StatsTableExists    bool   `json:"stats_table_exists"`
	StateTablesExist    bool   `json:"state_tables_exist"`
	ArchiveReadEnabled  bool   `json:"archive_read_enabled"`
	StatsDailyEnabled   bool   `json:"stats_daily_enabled"`
	ArchiveColumnsMatch bool   `json:"archive_columns_match"`
	VipStatsCovered     bool   `json:"vip_stats_covered"`
	VipStatsCoverStart  string `json:"vip_stats_cover_start,omitempty"`
	VipStatsEarliestDay string `json:"vip_stats_earliest_archive_day,omitempty"`
	Error               string `json:"error,omitempty"`
}

// LogArchiveVipCoverage 描述 VIP 日/小时统计表对最早待归档自然日的覆盖情况。
// 归档清理前要求两张统计表的最早 stat_date 不晚于最早待归档日，避免删完热表后
// 历史 VIP 统计无法补齐。
type LogArchiveVipCoverage struct {
	EarliestArchiveDay string `json:"earliest_archive_day,omitempty"`
	DailyStatsStart    string `json:"daily_stats_start,omitempty"`
	HourlyStatsStart   string `json:"hourly_stats_start,omitempty"`
	DailyCovered       bool   `json:"daily_covered"`
	HourlyCovered      bool   `json:"hourly_covered"`
	MissingDailyDays   int    `json:"missing_daily_days"`
	MissingHourlyDays  int    `json:"missing_hourly_days"`
	FirstMissingDay    string `json:"first_missing_day,omitempty"`
	OK                 bool   `json:"ok"`
}

func vipStatTableMinDate(modelValue any) string {
	if DB == nil || !DB.Migrator().HasTable(modelValue) {
		return ""
	}
	// 主库支持 SQLite/MySQL/PostgreSQL：PG 的 date 直接扫进 string 会带时间部分，
	// 必须用方言兼容的 CAST 得到 YYYY-MM-DD。
	castExpr := "CAST(MIN(stat_date) AS TEXT)"
	if common.UsingMainDatabase(common.DatabaseTypeMySQL) {
		castExpr = "CAST(MIN(stat_date) AS CHAR)"
	}
	var minDate string
	if err := DB.Model(modelValue).
		Select("COALESCE(" + castExpr + ", '')").
		Scan(&minDate).Error; err != nil {
		common.SysError("failed to read vip stats min stat_date: " + err.Error())
		return ""
	}
	if len(minDate) > 10 {
		minDate = minDate[:10]
	}
	return minDate
}

// CheckLogArchiveVipCoverage 检查 VIP 日/小时统计表是否已覆盖到热表最早待归档自然日。
// 热表没有早于热窗的数据、或无法判断时返回 OK=true，避免阻塞正常归档。
func CheckLogArchiveVipCoverage() LogArchiveVipCoverage {
	cov := LogArchiveVipCoverage{OK: true}
	if LOG_DB == nil || DB == nil {
		return cov
	}
	hotStart := LogHotStartUnix(common.GetTimestamp())
	var earliest int64
	if err := LOG_DB.Table("logs").
		Where("created_at < ?", hotStart).
		Select("COALESCE(MIN(created_at), 0)").
		Scan(&earliest).Error; err != nil {
		common.SysError("failed to read earliest archive candidate log: " + err.Error())
		return cov
	}
	if earliest <= 0 {
		return cov
	}
	earliestDayStart := LogDayStartUnix(earliest)
	hotStartDate := LogStatsDateLowerBound(hotStart)
	cov.EarliestArchiveDay = LogStatsDateLowerBound(earliestDayStart)
	cov.DailyStatsStart = vipStatTableMinDate(&VipDailyConsumption{})
	cov.HourlyStatsStart = vipStatTableMinDate(&VipHourlyConsumption{})
	cov.DailyCovered = cov.DailyStatsStart != "" && cov.DailyStatsStart <= cov.EarliestArchiveDay
	cov.HourlyCovered = cov.HourlyStatsStart != "" && cov.HourlyStatsStart <= cov.EarliestArchiveDay

	// 连续性校验：依赖 daily_summary（每日必有一行）检查每个待归档自然日是否都有日统计，
	// 再对有活动的日期检查小时统计是否存在。daily_summary 无数据时退回最早日期判断。
	if !DB.Migrator().HasTable(&DailySummary{}) {
		cov.OK = cov.DailyCovered && cov.HourlyCovered
		return cov
	}
	type dailyRow struct {
		StatDate       string
		Quota          int64
		RequestCount   int64
		Tokens         int64
		RechargeAmount float64
	}
	var dailyRows []dailyRow
	if err := DB.Model(&DailySummary{}).
		Select("CAST(stat_date AS TEXT) AS stat_date, quota, request_count, tokens, recharge_amount").
		Where("stat_date >= ? AND stat_date < ?", cov.EarliestArchiveDay, hotStartDate).
		Scan(&dailyRows).Error; err != nil {
		common.SysError("failed to read daily_summary coverage: " + err.Error())
		return cov
	}
	var totalDaily int64
	if err := DB.Model(&DailySummary{}).Count(&totalDaily).Error; err != nil {
		common.SysError("failed to count daily_summary: " + err.Error())
		return cov
	}
	if totalDaily == 0 {
		// 该表从未使用（旧环境/测试夹具）时退回最早日期判断。
		cov.OK = cov.DailyCovered && cov.HourlyCovered
		return cov
	}
	// 表已有数据但区间内无行时，后续逐日循环会把每个缺失日计入 MissingDailyDays。
	dailyActivity := make(map[string]bool, len(dailyRows))
	for _, r := range dailyRows {
		date := r.StatDate
		if len(date) > 10 {
			date = date[:10]
		}
		dailyActivity[date] = r.Quota != 0 || r.RequestCount != 0 || r.Tokens != 0 || r.RechargeAmount != 0
	}
	hourlyDates := make(map[string]struct{})
	if DB.Migrator().HasTable(&VipHourlyConsumption{}) {
		var hourly []string
		if err := DB.Table("vip_hourly_consumptions").
			Where("stat_date >= ? AND stat_date < ?", cov.EarliestArchiveDay, hotStartDate).
			Pluck("DISTINCT CAST(stat_date AS TEXT)", &hourly).Error; err != nil {
			common.SysError("failed to read vip_hourly_consumption coverage: " + err.Error())
		} else {
			for _, raw := range hourly {
				date := raw
				if len(date) > 10 {
					date = date[:10]
				}
				hourlyDates[date] = struct{}{}
			}
		}
	}
	vipDailyDates := make(map[string]struct{})
	if DB.Migrator().HasTable(&VipDailyConsumption{}) {
		var daily []string
		if err := DB.Table("vip_daily_consumptions").
			Where("stat_date >= ? AND stat_date < ?", cov.EarliestArchiveDay, hotStartDate).
			Pluck("DISTINCT CAST(stat_date AS TEXT)", &daily).Error; err != nil {
			common.SysError("failed to read vip_daily_consumption coverage: " + err.Error())
		} else {
			for _, raw := range daily {
				date := raw
				if len(date) > 10 {
					date = date[:10]
				}
				vipDailyDates[date] = struct{}{}
			}
		}
	}
	for day := earliestDayStart; day < hotStart; day += LogSecondsPerDay {
		date := LogStatsDateLowerBound(day)
		activity, hasDaily := dailyActivity[date]
		if !hasDaily {
			cov.MissingDailyDays++
			if cov.FirstMissingDay == "" {
				cov.FirstMissingDay = date
			}
			continue
		}
		if !activity {
			continue
		}
		if _, ok := vipDailyDates[date]; !ok {
			cov.MissingDailyDays++
			if cov.FirstMissingDay == "" {
				cov.FirstMissingDay = date
			}
			continue
		}
		if _, ok := hourlyDates[date]; !ok {
			cov.MissingHourlyDays++
			if cov.FirstMissingDay == "" {
				cov.FirstMissingDay = date
			}
		}
	}
	cov.DailyCovered = cov.MissingDailyDays == 0
	cov.HourlyCovered = cov.MissingHourlyDays == 0
	cov.OK = cov.DailyCovered && cov.HourlyCovered
	return cov
}

// RunLogArchivePreflight 在启动时检查冷热分层依赖的表、索引与开关状态，缺失时记录告警。
// 不自动创建 logs_archive / log_stats_daily（线上大表需运维低峰期手工 DDL），
// 只自动创建本功能新增的状态小表；状态表缺失或不可写会导致预检不通过。
func RunLogArchivePreflight() LogArchivePreflightStatus {
	status := LogArchivePreflightStatus{}
	if !common.UsingLogDatabase(common.DatabaseTypePostgreSQL) {
		return status
	}
	status.LogDBPostgres = true
	if LOG_DB == nil {
		status.Error = "log database is not initialized"
		common.SysError("[log-archive preflight] " + status.Error)
		return status
	}
	status.ArchiveReadEnabled = LogArchiveReadEnabled()
	status.StatsDailyEnabled = LogStatsDailyEnabled()
	status.ArchiveTableExists = LOG_DB.Migrator().HasTable(LogArchiveTableName)
	status.StatsTableExists = LOG_DB.Migrator().HasTable(LogStatsDailyTableName)
	if err := EnsureLogArchiveStateTables(LOG_DB); err != nil {
		status.Error = err.Error()
		common.SysError("[log-archive preflight] failed to ensure state tables: " + err.Error())
	} else {
		status.StateTablesExist = true
	}
	if status.ArchiveTableExists {
		var missing []string
		for _, column := range []string{"id", "created_at", "user_id", "type", "quota", "other"} {
			if !LOG_DB.Migrator().HasColumn(LogArchiveTableName, column) {
				missing = append(missing, column)
			}
		}
		status.ArchiveColumnsMatch = len(missing) == 0
		if len(missing) > 0 {
			common.SysError("[log-archive preflight] logs_archive missing columns: " + joinStrings(missing))
		}
	}
	if status.ArchiveReadEnabled && !status.ArchiveTableExists {
		common.SysError("[log-archive preflight] log_archive_read_enabled is on but logs_archive does not exist; create the table before enabling archive reads")
	}
	if status.StatsDailyEnabled && !status.StatsTableExists {
		common.SysError("[log-archive preflight] log_stats_daily_enabled is on but log_stats_daily does not exist; create the table before enabling stats reads")
	}
	if !status.StateTablesExist {
		common.SysError("[log-archive preflight] state tables (log_archive_days / log_stats_daily_days) are unavailable")
	}
	coverage := CheckLogArchiveVipCoverage()
	status.VipStatsCovered = coverage.OK
	status.VipStatsCoverStart = coverage.DailyStatsStart
	status.VipStatsEarliestDay = coverage.EarliestArchiveDay
	if status.ArchiveReadEnabled && !coverage.OK {
		common.SysError("[log-archive preflight] vip stats coverage does not reach earliest archive day " +
			coverage.EarliestArchiveDay + " (daily start=" + coverage.DailyStatsStart +
			", hourly start=" + coverage.HourlyStatsStart +
			", missing daily days=" + fmt.Sprintf("%d", coverage.MissingDailyDays) +
			", missing hourly days=" + fmt.Sprintf("%d", coverage.MissingHourlyDays) +
			", first missing=" + coverage.FirstMissingDay + "); backfill vip stats before archiving")
	}
	return status
}

func joinStrings(values []string) string {
	out := ""
	for i, value := range values {
		if i > 0 {
			out += ", "
		}
		out += value
	}
	return out
}

// EnsureLogArchiveStateTablesOn 允许调用方显式传入数据库（例如独立日志库初始化阶段）。
func EnsureLogArchiveStateTablesOn(db *gorm.DB) error {
	return EnsureLogArchiveStateTables(db)
}
