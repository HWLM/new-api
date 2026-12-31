package model

import (
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
)

// 日志冷热分层路由 helper（方案 §7）。
//
// 时间口径（Asia/Shanghai，无夏令时）：
//
//	todayStart = 今天 00:00
//	hotStart   = todayStart - 29 天（热窗 = 最近 30 个自然日，含今天）
//	冷表段     = created_at < hotStart（超过 30 天）
//	汇总覆盖   = [todayStart - 30 天, todayStart)（最近 30 个已结束自然日）
//
// 所有 LogTimeRange 都是半开区间 [Start, End)，与 created_at（Unix 秒）对齐：
// 传入接口的闭区间上界 endTimestamp 会被转换成 End = endTimestamp + 1。
// Start == 0 表示不设下界，End == 0 表示不设上界；这两个哨兵只会出现在
// 冷热路由不可用（非 PG 或开关关闭）时的整窗口回退，保持原查询语义不变。
const (
	// OptionKeyLogArchiveReadEnabled 冷表路由开关在 options 表里的 key，默认关闭。
	OptionKeyLogArchiveReadEnabled = "log_archive_read_enabled"
	// OptionKeyLogStatsDailyEnabled 日汇总读取开关，默认关闭，首次完整回填成功后开启。
	OptionKeyLogStatsDailyEnabled = "log_stats_daily_enabled"
	// OptionKeyLogHotDeleteEnabled 热表过期日志删除开关，默认关闭；开启后才创建并执行 log_hot_cleanup。
	OptionKeyLogHotDeleteEnabled = "log_hot_delete_enabled"

	LogArchiveTableName    = "logs_archive"
	LogStatsDailyTableName = "log_stats_daily"

	LogHotWindowDays        = int64(30)
	LogStatsRetentionDays   = int64(30)
	LogHistoryDetailMaxDays = int64(31)

	LogSecondsPerDay = int64(24 * 60 * 60)

	// 内部按账号 / 按渠道统计的缺省时间窗（方案 §8 第 17、18 条）。
	LogAccountStatDefaultDays = int64(90)
	LogChannelStatDefaultDays = int64(30)
)

// 游标分页方向与页大小约束（方案 §9）。
const (
	LogCursorDirectionNext = "next"
	LogCursorDirectionPrev = "prev"

	DefaultLogPageSize = 20
	MaxLogPageSize     = 100
)

var logShanghaiLocation = time.FixedZone("Asia/Shanghai", 8*60*60)

// LogShanghaiLocation 返回统一时区 Asia/Shanghai（UTC+8，无夏令时）。
func LogShanghaiLocation() *time.Location {
	return logShanghaiLocation
}

// LogDayStartUnix 返回 ts 所在上海自然日的 00:00（Unix 秒）。
func LogDayStartUnix(ts int64) int64 {
	loc := logShanghaiLocation
	year, month, day := time.Unix(ts, 0).In(loc).Date()
	return time.Date(year, month, day, 0, 0, 0, 0, loc).Unix()
}

// LogDayEndUnix 返回 ts 所在上海自然日的次日 00:00（Unix 秒，右开）。
func LogDayEndUnix(ts int64) int64 {
	return LogDayStartUnix(ts) + LogSecondsPerDay
}

// LogTodayStartUnix 返回今天（上海）00:00；now<=0 时取当前时间。
func LogTodayStartUnix(now int64) int64 {
	if now <= 0 {
		now = common.GetTimestamp()
	}
	return LogDayStartUnix(now)
}

// LogHotStartUnix 返回热窗起点 hotStart = 今天 00:00 - 29 天。
// created_at < hotStart 即超过 30 天，属于热表清理范围。
func LogHotStartUnix(now int64) int64 {
	return LogTodayStartUnix(now) - (LogHotWindowDays-1)*LogSecondsPerDay
}

// LogStatsCoverRange 返回汇总表 log_stats_daily 覆盖的已结束自然日区间
// [todayStart-30 天, todayStart)。
func LogStatsCoverRange(now int64) (start int64, end int64) {
	todayStart := LogTodayStartUnix(now)
	return todayStart - LogStatsRetentionDays*LogSecondsPerDay, todayStart
}

// LogArchiveReadEnabled 读取冷表路由开关（options：log_archive_read_enabled）。
// 缺省/空值/解析失败一律视为关闭。
func LogArchiveReadEnabled() bool {
	common.OptionMapRWMutex.RLock()
	value := common.OptionMap[OptionKeyLogArchiveReadEnabled]
	common.OptionMapRWMutex.RUnlock()
	value = strings.ToLower(strings.TrimSpace(value))
	return value == "true" || value == "1"
}

// LogArchiveRoutingAvailable 冷热路由是否生效：仅当日志库为 PostgreSQL 且冷表开关开启。
// SQLite / MySQL / ClickHouse 一律走原单表逻辑。
func LogArchiveRoutingAvailable() bool {
	return common.UsingLogDatabase(common.DatabaseTypePostgreSQL) && LogArchiveReadEnabled()
}

// LogStatsDailyEnabled 读取日汇总开关（options：log_stats_daily_enabled），默认关闭。
func LogStatsDailyEnabled() bool {
	common.OptionMapRWMutex.RLock()
	value := common.OptionMap[OptionKeyLogStatsDailyEnabled]
	common.OptionMapRWMutex.RUnlock()
	value = strings.ToLower(strings.TrimSpace(value))
	return value == "true" || value == "1"
}

// LogHotDeleteEnabled 读取热表过期日志删除开关（options：log_hot_delete_enabled），默认关闭。
func LogHotDeleteEnabled() bool {
	common.OptionMapRWMutex.RLock()
	value := common.OptionMap[OptionKeyLogHotDeleteEnabled]
	common.OptionMapRWMutex.RUnlock()
	value = strings.ToLower(strings.TrimSpace(value))
	return value == "true" || value == "1"
}

// LogArchiveTableAvailable 日志库是否为 PostgreSQL 且 logs_archive 表存在。
func LogArchiveTableAvailable() bool {
	if LOG_DB == nil || !common.UsingLogDatabase(common.DatabaseTypePostgreSQL) {
		return false
	}
	return LOG_DB.Migrator().HasTable(LogArchiveTableName)
}

// LogStatsRoutingAvailable 汇总表 log_stats_daily 是否可用于读取：
// PostgreSQL 日志库 + 独立开关 log_stats_daily_enabled 开启（默认关闭，首次完整回填成功后开启）。
// 表是否存在的预检在启动阶段和回填任务中执行，避免热路径每次查元数据。
func LogStatsRoutingAvailable() bool {
	return common.UsingLogDatabase(common.DatabaseTypePostgreSQL) && LogStatsDailyEnabled()
}

// LogStatsBackfillAvailable 日汇总任务可执行条件：只需 PG 且表存在；
// 即使读取开关尚未打开，也允许首次回填成功后再开启独立开关。
func LogStatsBackfillAvailable() bool {
	if !common.UsingLogDatabase(common.DatabaseTypePostgreSQL) {
		return false
	}
	return LOG_DB != nil && LOG_DB.Migrator().HasTable(LogStatsDailyTableName)
}

// LogCursorPagingSupported 当前日志库是否支持新的 (created_at,id) 游标分页。
// ClickHouse 仍使用旧 OFFSET 分页；前端需据此回退旧分页控件。
func LogCursorPagingSupported() bool {
	return !common.UsingLogDatabase(common.DatabaseTypeClickHouse)
}

// LogArchiveHasData 判断日志库是否可能存在已迁移的历史冷表数据：
// 仅 PostgreSQL 且 logs_archive 表存在且非空时返回 true。
// 用于区分「已启用冷热分层、历史可能只在冷表」与「仍保持旧单表语义」；
// 探测失败时保守返回 true，避免把不可见的历史数据重新按热表近似回填。
func LogArchiveHasData() bool {
	if LOG_DB == nil || !common.UsingLogDatabase(common.DatabaseTypePostgreSQL) {
		return false
	}
	if !LOG_DB.Migrator().HasTable(LogArchiveTableName) {
		return false
	}
	var exists bool
	if err := LOG_DB.Raw("SELECT EXISTS (SELECT 1 FROM " + LogArchiveTableName + ")").Scan(&exists).Error; err != nil {
		common.SysError("failed to probe " + LogArchiveTableName + ": " + err.Error())
		return true
	}
	return exists
}

// LogHistoryReadTable 返回历史（超过热窗）数据该读的表名：
// 冷热路由可用时是 logs_archive，否则回退 logs。
func LogHistoryReadTable() string {
	if LogArchiveRoutingAvailable() {
		return LogArchiveTableName
	}
	return "logs"
}

// LogHistoryReadTableForDay 返回某个自然日应读取的表名：
// 归档状态表存在时严格按该日是否 ready 选择；未 ready 前继续读热表。
// 状态表尚无记录（兼容旧数据）时才回退到 hotStart 时间边界判断。
func LogHistoryReadTableForDay(dayStart, now int64) string {
	if !LogArchiveRoutingAvailable() {
		return "logs"
	}
	if LOG_DB == nil || !LOG_DB.Migrator().HasTable(LogArchiveTableName) {
		return "logs"
	}
	if now <= 0 {
		now = common.GetTimestamp()
	}
	if ready, hasState := LogArchiveDayReadyStatus(dayStart); hasState {
		if ready {
			return LogArchiveTableName
		}
		return "logs"
	}
	if dayStart < LogHotStartUnix(now) && logTableHasDay(LogArchiveTableName, dayStart) {
		return LogArchiveTableName
	}
	return "logs"
}

// LogRouteTarget 描述一个时间窗查询的目标。
type LogRouteTarget string

const (
	LogRouteTargetNone  LogRouteTarget = "none"
	LogRouteTargetHot   LogRouteTarget = "hot"   // 只查热表 logs
	LogRouteTargetCold  LogRouteTarget = "cold"  // 只查冷表 logs_archive
	LogRouteTargetMixed LogRouteTarget = "mixed" // 跨热窗边界：冷热两表合并
	LogRouteTargetStats LogRouteTarget = "stats" // 汇总表 log_stats_daily
)

// LogTimeRange 是半开区间 [Start, End)。
// Start==0 表示不设下界；End==0 表示不设上界（仅整窗口回退时出现）。
type LogTimeRange struct {
	Start int64 `json:"start"`
	End   int64 `json:"end"`
}

// IsEmpty 判断区间是否为空。
func (r LogTimeRange) IsEmpty() bool {
	if r.End == 0 {
		return false
	}
	return r.End <= r.Start
}

// Contains 判断 ts 是否落在区间内。
func (r LogTimeRange) Contains(ts int64) bool {
	if r.Start > 0 && ts < r.Start {
		return false
	}
	if r.End > 0 && ts >= r.End {
		return false
	}
	return true
}

// Overlaps 判断两个区间是否有交集。
func (r LogTimeRange) Overlaps(other LogTimeRange) bool {
	lower := r.Start
	if other.Start > lower {
		lower = other.Start
	}
	upper := r.End
	if upper == 0 || (other.End != 0 && other.End < upper) {
		upper = other.End
	}
	if upper == 0 {
		return true
	}
	return upper > lower
}

// LogTimeRoute 是明细 / 聚合查询按时间窗路由的结果。
// HotRanges / ColdRanges 支持按自然日 ready 状态拆分出的多段区间（时间升序）；
// Hot / Cold 在仅有一段对应区间时保留兼容指针。
type LogTimeRoute struct {
	Target         LogRouteTarget `json:"target"`
	Hot            *LogTimeRange  `json:"hot,omitempty"`  // logs 热表段（必带 created_at 范围）
	Cold           *LogTimeRange  `json:"cold,omitempty"` // logs_archive 冷表段
	HotRanges      []LogTimeRange `json:"hot_ranges,omitempty"`
	ColdRanges     []LogTimeRange `json:"cold_ranges,omitempty"`
	ArchiveEnabled bool           `json:"archive_enabled"`
	HotStart       int64          `json:"hot_start"`
	QueryStart     int64          `json:"query_start"`
	QueryEnd       int64          `json:"query_end"`
}

func appendMergedLogTimeRange(list []LogTimeRange, r LogTimeRange) []LogTimeRange {
	if r.IsEmpty() {
		return list
	}
	if len(list) > 0 && list[len(list)-1].End == r.Start && r.Start > 0 {
		list[len(list)-1].End = r.End
		return list
	}
	return append(list, r)
}

func finalizeLogTimeRoute(route LogTimeRoute, hotRanges, coldRanges []LogTimeRange) LogTimeRoute {
	route.HotRanges = hotRanges
	route.ColdRanges = coldRanges
	route.Hot = nil
	route.Cold = nil
	if len(hotRanges) == 1 {
		r := hotRanges[0]
		route.Hot = &r
	}
	if len(coldRanges) == 1 {
		r := coldRanges[0]
		route.Cold = &r
	}
	switch {
	case len(hotRanges) == 0 && len(coldRanges) == 0:
		route.Target = LogRouteTargetNone
	case len(hotRanges) > 0 && len(coldRanges) > 0:
		route.Target = LogRouteTargetMixed
	case len(hotRanges) > 0:
		route.Target = LogRouteTargetHot
	default:
		route.Target = LogRouteTargetCold
	}
	return route
}

// RouteLogTimeWindow 判定查询窗 [startTimestamp, endTimestamp]（Unix 秒，0 表示不限）的路由。
// now<=0 取当前时间。
//
// 规则：
//   - 冷表路由不可用（非 PG 或开关关闭）：整窗回退 logs（保持原逻辑，不裁剪时间窗）；
//   - 可用：窗口与热窗求交，created_at >= hotStart 的部分走热表，< hotStart 的部分走冷表。
func RouteLogTimeWindow(now, startTimestamp, endTimestamp int64) LogTimeRoute {
	if now <= 0 {
		now = common.GetTimestamp()
	}
	// 负值边界按「不设界」处理，避免直调方传负数导致空窗口 / 缺下界。
	if startTimestamp < 0 {
		startTimestamp = 0
	}
	if endTimestamp < 0 {
		endTimestamp = 0
	}
	// 冷表读取边界：状态表尚无 ready 记录时兼容旧的 hotStart 边界；
	// 状态表已有 ready 记录时按自然日逐个判断（支持倒序清理与异常日跳过造成的非连续 ready）。
	hotStart := LogHotStartUnix(now)
	queryEnd := endTimestamp + 1
	if endTimestamp == 0 {
		queryEnd = now + 1
	}
	route := LogTimeRoute{
		HotStart:       hotStart,
		QueryStart:     startTimestamp,
		QueryEnd:       queryEnd,
		ArchiveEnabled: LogArchiveRoutingAvailable(),
	}
	if !route.ArchiveEnabled {
		// 回退整窗查询：end=0 保持「不设上界」的旧语义。
		fallbackEnd := int64(0)
		if endTimestamp != 0 {
			fallbackEnd = endTimestamp + 1
		}
		if startTimestamp != 0 && fallbackEnd != 0 && fallbackEnd <= startTimestamp {
			route.Target = LogRouteTargetNone
			return route
		}
		return finalizeLogTimeRoute(route,
			[]LogTimeRange{{Start: startTimestamp, End: fallbackEnd}}, nil)
	}

	oldEnd := queryEnd
	if oldEnd > hotStart {
		oldEnd = hotStart
	}
	// ready 状态按自然日存储；查询起点不是零点时要向下对齐到当天零点，否则会漏掉起始当天已 ready 的冷表数据。
	readyQueryStart := startTimestamp
	if readyQueryStart > 0 {
		readyQueryStart = LogDayStartUnix(readyQueryStart)
	}
	readyDays, hasState := LogArchiveReadyDayStarts(readyQueryStart, oldEnd)
	var hotRanges, coldRanges []LogTimeRange
	if !hasState {
		// 状态表无 ready 记录：旧逻辑按 hotStart 切冷/热；但冷表该范围实际没有数据时，
		// 对应时间应继续读热表，避免新过期日期在冷表缺失时被路由到冷表查空。
		coldEnd := oldEnd
		if coldEnd > startTimestamp && LOG_DB != nil && LOG_DB.Migrator().HasTable(LogArchiveTableName) {
			var maxCold int64
			q := LOG_DB.Table(LogArchiveTableName).
				Select("COALESCE(MAX(created_at), 0)").
				Where("created_at < ?", coldEnd)
			if startTimestamp > 0 {
				q = q.Where("created_at >= ?", startTimestamp)
			}
			if err := q.Scan(&maxCold).Error; err != nil {
				common.SysError("failed to read logs_archive max created_at: " + err.Error())
			} else if maxCold == 0 {
				coldEnd = startTimestamp
			} else {
				dayEnd := LogDayEndUnix(maxCold)
				if dayEnd < coldEnd {
					coldEnd = dayEnd
				}
			}
		}
		if coldEnd > startTimestamp {
			coldRanges = appendMergedLogTimeRange(coldRanges, LogTimeRange{Start: startTimestamp, End: coldEnd})
		}
		if coldEnd < oldEnd {
			hotRanges = appendMergedLogTimeRange(hotRanges, LogTimeRange{Start: coldEnd, End: oldEnd})
		}
	} else {
		cursor := startTimestamp
		for _, day := range readyDays {
			if day >= oldEnd {
				break
			}
			dayEnd := day + LogSecondsPerDay
			if dayEnd <= startTimestamp {
				continue
			}
			dayStart := day
			if dayStart < startTimestamp {
				dayStart = startTimestamp
			}
			if dayEnd > oldEnd {
				dayEnd = oldEnd
			}
			if dayStart > cursor {
				hotRanges = appendMergedLogTimeRange(hotRanges, LogTimeRange{Start: cursor, End: dayStart})
				cursor = dayStart
			}
			if dayEnd > cursor {
				coldRanges = appendMergedLogTimeRange(coldRanges, LogTimeRange{Start: cursor, End: dayEnd})
				cursor = dayEnd
			}
		}
		if cursor < oldEnd {
			hotRanges = appendMergedLogTimeRange(hotRanges, LogTimeRange{Start: cursor, End: oldEnd})
		}
	}
	hotBegin := startTimestamp
	if hotBegin < hotStart {
		hotBegin = hotStart
	}
	if queryEnd > hotBegin {
		hotRanges = appendMergedLogTimeRange(hotRanges, LogTimeRange{Start: hotBegin, End: queryEnd})
	}
	return finalizeLogTimeRoute(route, hotRanges, coldRanges)
}

// LogAggregateRoute 描述统计聚合（可用汇总表预聚合）按时间窗的拆分结果。
//
//	Stats：log_stats_daily 覆盖的已结束自然日段（仅 PG 可用）
//	Hot  ：logs 实时段（今天，以及未启用冷表开关时回退到 logs 的历史段）
//	Cold ：logs_archive 历史段（仅冷表路由可用时出现）
type LogAggregateRoute struct {
	Stats             []LogTimeRange `json:"stats,omitempty"`
	Hot               []LogTimeRange `json:"hot,omitempty"`
	Cold              []LogTimeRange `json:"cold,omitempty"`
	ArchiveEnabled    bool           `json:"archive_enabled"`
	StatsAvailable    bool           `json:"stats_available"`
	HotStart          int64          `json:"hot_start"`
	ArchiveReadBefore int64          `json:"archive_read_before,omitempty"`
	StatsCoverStart   int64          `json:"stats_cover_start"`
	TodayStart        int64          `json:"today_start"`
}

// RouteLogAggregateWindow 判定聚合窗口 [startTimestamp, endTimestamp]（Unix 秒，0 表示不限）的拆分。
//
// 规则（方案 §7 / §8 第 5 条）：
//   - 已结束且在汇总覆盖 [todayStart-30 天, todayStart) 内的部分走 log_stats_daily；
//   - 今天（[todayStart, now]）实时查热表 logs；
//   - 超出汇总覆盖的更早历史：冷表路由可用时查 logs_archive，否则回退 logs；
//   - 汇总表不可用（非 PG）：整窗回退 logs，与旧逻辑一致。
func RouteLogAggregateWindow(now, startTimestamp, endTimestamp int64) LogAggregateRoute {
	if now <= 0 {
		now = common.GetTimestamp()
	}
	if startTimestamp < 0 {
		startTimestamp = 0
	}
	if endTimestamp < 0 {
		endTimestamp = 0
	}
	todayStart := LogTodayStartUnix(now)
	hotStart := LogHotStartUnix(now)
	statsStart, statsEnd := LogStatsCoverRange(now)
	queryEnd := endTimestamp + 1
	if endTimestamp == 0 {
		queryEnd = now + 1
	}
	route := LogAggregateRoute{
		ArchiveEnabled:    LogArchiveRoutingAvailable(),
		StatsAvailable:    LogStatsRoutingAvailable(),
		HotStart:          hotStart,
		ArchiveReadBefore: hotStart,
		StatsCoverStart:   statsStart,
		TodayStart:        todayStart,
	}
	if !route.ArchiveEnabled {
		route.ArchiveReadBefore = 0
	}
	if readyBefore, ok := LogArchiveReadyBefore(); ok && route.ArchiveEnabled {
		route.ArchiveReadBefore = readyBefore
	}
	if !route.StatsAvailable {
		fallbackEnd := int64(0)
		if endTimestamp != 0 {
			fallbackEnd = endTimestamp + 1
		}
		if route.ArchiveEnabled {
			// 汇总表不可用时仍按冷热路由拆分历史段，避免热表已删除的旧数据在统计中缺失。
			endTs := int64(0)
			if fallbackEnd > 0 {
				endTs = fallbackEnd - 1
			}
			live := RouteLogTimeWindow(now, startTimestamp, endTs)
			route.Hot = append(route.Hot, live.HotRanges...)
			route.Cold = append(route.Cold, live.ColdRanges...)
			return route
		}
		route.Hot = append(route.Hot, LogTimeRange{Start: startTimestamp, End: fallbackEnd})
		return route
	}

	// 超过汇总覆盖的更早历史段
	historyEnd := queryEnd
	if historyEnd > statsStart {
		historyEnd = statsStart
	}
	if historyEnd > startTimestamp {
		appendAggregateLiveSegment(&route, now, LogTimeRange{Start: startTimestamp, End: historyEnd})
	}

	// 汇总覆盖段（只能使用完整自然日）：
	// [max(start, statsStart), min(queryEnd, statsEnd)) 中整日对齐的部分走汇总表，
	// 首尾不足一日的零头回退到日志明细表（按热/冷窗路由）。
	statsBegin := startTimestamp
	if statsBegin < statsStart {
		statsBegin = statsStart
	}
	statsCoverEnd := queryEnd
	if statsCoverEnd > statsEnd {
		statsCoverEnd = statsEnd
	}
	if statsCoverEnd > statsBegin {
		alignedStart := statsBegin
		if alignedStart != LogDayStartUnix(alignedStart) {
			alignedStart = LogDayEndUnix(alignedStart)
		}
		alignedEnd := LogDayStartUnix(statsCoverEnd)
		if alignedEnd > alignedStart {
			route.Stats = append(route.Stats, LogTimeRange{Start: alignedStart, End: alignedEnd})
			if alignedStart > statsBegin {
				appendAggregateLiveSegment(&route, now, LogTimeRange{Start: statsBegin, End: alignedStart})
			}
			if statsCoverEnd > alignedEnd {
				appendAggregateLiveSegment(&route, now, LogTimeRange{Start: alignedEnd, End: statsCoverEnd})
			}
		} else {
			// 不足一个完整自然日：整段回退明细表。
			appendAggregateLiveSegment(&route, now, LogTimeRange{Start: statsBegin, End: statsCoverEnd})
		}
	}

	// 实时段（今天及以后）：只查热表 logs
	realtimeBegin := startTimestamp
	if realtimeBegin < todayStart {
		realtimeBegin = todayStart
	}
	if queryEnd > realtimeBegin {
		route.Hot = append(route.Hot, LogTimeRange{Start: realtimeBegin, End: queryEnd})
	}
	return route
}

// appendAggregateLiveSegment 把不能用汇总表的区间按自然日 ready 状态拆到 Hot（logs）/ Cold（logs_archive）。
func appendAggregateLiveSegment(route *LogAggregateRoute, now int64, r LogTimeRange) {
	if r.IsEmpty() {
		return
	}
	if !route.ArchiveEnabled {
		route.Hot = append(route.Hot, r)
		return
	}
	endTs := int64(0)
	if r.End > 0 {
		endTs = r.End - 1
	}
	live := RouteLogTimeWindow(now, r.Start, endTs)
	for _, hr := range live.HotRanges {
		route.Hot = append(route.Hot, hr)
	}
	for _, cr := range live.ColdRanges {
		route.Cold = append(route.Cold, cr)
	}
}

// LogStatsDateLowerBound 把汇总表 stat_date 段的半开 Unix 区间换算成上海自然日日界字符串，
// 供 log_stats_daily.stat_date（date 列）比较使用。调用方保证 range 两端都是自然日边界。
func LogStatsDateLowerBound(startUnix int64) string {
	return time.Unix(startUnix, 0).In(logShanghaiLocation).Format("2006-01-02")
}

// LogCursor 是列表游标：排序键 (created_at, id) DESC。
type LogCursor struct {
	CreatedAt int64 `json:"created_at"`
	ID        int   `json:"id"`
}

// LogListPage 是游标分页列表的统一返回结构（方案 §9）。
type LogListPage struct {
	Items      []*Log     `json:"items"`
	Total      int64      `json:"total"`
	HasMore    bool       `json:"has_more"`
	NextCursor *LogCursor `json:"next_cursor"`
	PrevCursor *LogCursor `json:"prev_cursor,omitempty"`
}

// NormalizeLogPageSize 规整页大小：<=0 用默认值，超过上限按上限截断。
func NormalizeLogPageSize(size int) int {
	if size <= 0 {
		return DefaultLogPageSize
	}
	if size > MaxLogPageSize {
		return MaxLogPageSize
	}
	return size
}

// NormalizeLogCursorDirection 规整翻页方向，非法值按 next（向更旧）处理。
func NormalizeLogCursorDirection(direction string) string {
	if strings.EqualFold(strings.TrimSpace(direction), LogCursorDirectionPrev) {
		return LogCursorDirectionPrev
	}
	return LogCursorDirectionNext
}
