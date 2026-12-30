package model

import (
	"fmt"

	"github.com/QuantumNous/new-api/common"
)

// vipStatReadTableForDay 返回 VIP 日/小时统计按自然日重算时应读取的日志表。
//   - 冷表路由不可用：读热表 logs（保持旧语义）；
//   - 状态表已有记录：ready 的日期只读冷表，未 ready 的日期只读热表；
//   - 状态表尚无记录（升级过渡 / 旧数据）：早于热窗且热表已无该日数据时读冷表，
//     热表仍有该日数据时继续读热表，避免把空冷表当成完整数据覆盖历史统计。
func vipStatReadTableForDay(dayStart int64) string {
	if !LogArchiveRoutingAvailable() || LOG_DB == nil {
		return "logs"
	}
	if ready, hasState := LogArchiveDayReadyStatus(dayStart); hasState {
		if ready {
			return LogArchiveTableName
		}
		return "logs"
	}
	if dayStart < LogHotStartUnix(common.GetTimestamp()) && !logTableHasDay("logs", dayStart) {
		if LOG_DB.Migrator().HasTable(LogArchiveTableName) {
			return LogArchiveTableName
		}
	}
	return "logs"
}

// logTableHasDay 判断指定日志表是否存在落在该自然日内的行。
// 探测失败时保守返回 true（按热表处理），避免把查询路由到可能为空的冷表。
func logTableHasDay(table string, dayStart int64) bool {
	if LOG_DB == nil {
		return false
	}
	var one int
	err := LOG_DB.Table(table).
		Select("1").
		Where("created_at >= ? AND created_at < ?", dayStart, dayStart+LogSecondsPerDay).
		Limit(1).
		Scan(&one).Error
	if err != nil {
		common.SysError("failed to probe " + table + " day " + LogStatsDateLowerBound(dayStart) + ": " + err.Error())
		return true
	}
	return one != 0
}

// sumLogsByTimeRangeRouted 按自然日路由热/冷表聚合 VIP 统计口径的 per-user 数据。
// 冷表路由不可用或冷表尚未建表时直接回退原热表聚合 sumLogsByTimeRange。
func sumLogsByTimeRangeRouted(startTs, endTs int64) (map[int]cronLogAggregate, error) {
	if LOG_DB == nil || !LogArchiveRoutingAvailable() || !LOG_DB.Migrator().HasTable(LogArchiveTableName) {
		return sumLogsByTimeRange(startTs, endTs)
	}
	result := make(map[int]cronLogAggregate)
	if endTs < startTs {
		return result, nil
	}
	for segStart := startTs; segStart <= endTs; {
		dayStart := LogDayStartUnix(segStart)
		dayEnd := dayStart + LogSecondsPerDay
		segEnd := dayEnd - 1
		if segEnd > endTs {
			segEnd = endTs
		}
		part, err := sumLogsInTableForVip(vipStatReadTableForDay(dayStart), segStart, segEnd)
		if err != nil {
			return nil, err
		}
		for userId, agg := range part {
			dst := result[userId]
			dst.Quota += agg.Quota
			dst.Requests += agg.Requests
			dst.Tokens += agg.Tokens
			dst.Recharge += agg.Recharge
			dst.Credit += agg.Credit
			dst.Gift += agg.Gift
			dst.Repayment += agg.Repayment
			if agg.LastConsumedAt > dst.LastConsumedAt {
				dst.LastConsumedAt = agg.LastConsumedAt
			}
			if agg.LastRechargeAt > dst.LastRechargeAt {
				dst.LastRechargeAt = agg.LastRechargeAt
			}
			result[userId] = dst
		}
		segStart = segEnd + 1
	}
	return result, nil
}

// sumLogsInTableForVip 在指定日志表上聚合 [startTs, endTs] 的 per-user 统计，
// 口径与 sumLogsByTimeRange 完全一致（净消耗、Claude 缓存 token 补加、管理金额四口径）。
func sumLogsInTableForVip(table string, startTs, endTs int64) (map[int]cronLogAggregate, error) {
	result := make(map[int]cronLogAggregate)

	type consumeRow struct {
		UserId         int
		TotalQuota     int64
		RequestCount   int64
		TotalTokens    int64
		LastConsumedAt int64
	}
	var consumeRows []consumeRow
	if err := LOG_DB.Table(table).
		Where("type IN ?", NetQuotaSumTypes()).
		Where("user_id > 0").
		Where("created_at >= ? AND created_at <= ?", startTs, endTs).
		Select(fmt.Sprintf(
			"user_id, %s AS total_quota, "+
				"COUNT(CASE WHEN type = %d THEN 1 END) AS request_count, "+
				"COALESCE(SUM(CASE WHEN type = %d THEN prompt_tokens + completion_tokens ELSE 0 END), 0) AS total_tokens, "+
				"COALESCE(MAX(CASE WHEN type = %d THEN created_at END), 0) AS last_consumed_at",
			NetQuotaSumExpr(), LogTypeConsume, LogTypeConsume, LogTypeConsume)).
		Group("user_id").
		Scan(&consumeRows).Error; err != nil {
		return nil, err
	}
	for _, r := range consumeRows {
		agg := result[r.UserId]
		agg.Quota = r.TotalQuota
		agg.Requests = r.RequestCount
		agg.Tokens = r.TotalTokens
		agg.LastConsumedAt = r.LastConsumedAt
		result[r.UserId] = agg
	}

	claudeExtra, err := sumClaudeCacheTokensInTable(table, LogTimeRange{Start: startTs, End: endTs + 1}, nil)
	if err != nil {
		return nil, err
	}
	for userId, extra := range claudeExtra {
		agg := result[userId]
		agg.Tokens += extra
		result[userId] = agg
	}

	type rechargeRow struct {
		UserId         int
		TotalRecharge  float64
		TotalCredit    float64
		TotalGift      float64
		TotalRepayment float64
		LastRechargeAt int64
	}
	var rechargeRows []rechargeRow
	selectExpr, selectArgs := ManageQuotaAmountsSelect(true)
	if err := LOG_DB.Table(table).
		Where("type = ?", LogTypeManage).
		Where("operation_type = ?", OperationTypeQuota).
		Where("quota_type IN ?", ManageQuotaAmountTypes()).
		Where("user_id > 0").
		Where("created_at >= ? AND created_at <= ?", startTs, endTs).
		Select(selectExpr, selectArgs...).
		Group("user_id").
		Scan(&rechargeRows).Error; err != nil {
		return nil, err
	}
	for _, r := range rechargeRows {
		agg := result[r.UserId]
		agg.Recharge = r.TotalRecharge
		agg.Credit = r.TotalCredit
		agg.Gift = r.TotalGift
		agg.Repayment = r.TotalRepayment
		agg.LastRechargeAt = r.LastRechargeAt
		result[r.UserId] = agg
	}
	return result, nil
}

// sumVipDailyPerUser 选择 VIP 日统计的数据源：
//   - 汇总表读取开关开启且该日已标记 completed：直接按 user_id 聚合 log_stats_daily；
//   - 否则按日路由热/冷日志表聚合。
//
// 第二个返回值表示是否来自 log_stats_daily（该表不含 last_consumed_at/last_recharge_at，
// 调用方可用已有日表行保留这两个时间字段）。
func sumVipDailyPerUser(dayStart, dayEnd int64) (map[int]cronLogAggregate, bool, error) {
	if LogStatsRoutingAvailable() && LOG_DB != nil && LOG_DB.Migrator().HasTable(LogStatsDailyTableName) {
		completed, hasState, err := LogStatsDailyCompletedDays(dayStart, dayStart+LogSecondsPerDay)
		if err != nil {
			return nil, false, err
		}
		if hasState {
			if _, ok := completed[LogStatsDateLowerBound(dayStart)]; ok {
				perUser, err := sumVipDailyFromLogStatsDaily(dayStart)
				if err != nil {
					return nil, false, err
				}
				return perUser, true, nil
			}
		}
	}
	perUser, err := sumLogsByTimeRangeRouted(dayStart, dayEnd-1)
	return perUser, false, err
}

// sumVipDailyFromLogStatsDaily 从 log_stats_daily 按 user_id 聚合某一天的 VIP 日统计指标。
// 口径与日志聚合一致：quota 净额、request_count、tokens=prompt+completion+claude 缓存 token
// （claude 缓存按用户钳制到 claudeCacheTokenMax）、管理金额四口径。
func sumVipDailyFromLogStatsDaily(dayStart int64) (map[int]cronLogAggregate, error) {
	statDate := LogStatsDateLowerBound(dayStart)
	type row struct {
		UserId            int
		Quota             int64
		RequestCount      int64
		PromptTokens      int64
		CompletionTokens  int64
		ClaudeCacheTokens int64
		RechargeAmount    float64
		CreditAmount      float64
		GiftAmount        float64
		RepaymentAmount   float64
	}
	var rows []row
	if err := LOG_DB.Table(LogStatsDailyTableName).
		Select("user_id, COALESCE(SUM(quota), 0) AS quota, "+
			"COALESCE(SUM(request_count), 0) AS request_count, "+
			"COALESCE(SUM(prompt_tokens), 0) AS prompt_tokens, "+
			"COALESCE(SUM(completion_tokens), 0) AS completion_tokens, "+
			"COALESCE(SUM(claude_cache_tokens), 0) AS claude_cache_tokens, "+
			"COALESCE(SUM(recharge_amount), 0) AS recharge_amount, "+
			"COALESCE(SUM(credit_amount), 0) AS credit_amount, "+
			"COALESCE(SUM(gift_amount), 0) AS gift_amount, "+
			"COALESCE(SUM(repayment_amount), 0) AS repayment_amount").
		Where("stat_date = ? AND user_id > 0", statDate).
		Group("user_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	result := make(map[int]cronLogAggregate, len(rows))
	for _, r := range rows {
		result[r.UserId] = cronLogAggregate{
			Quota:     r.Quota,
			Requests:  r.RequestCount,
			Tokens:    r.PromptTokens + r.CompletionTokens + claudeTokenClamp(r.ClaudeCacheTokens),
			Recharge:  r.RechargeAmount,
			Credit:    r.CreditAmount,
			Gift:      r.GiftAmount,
			Repayment: r.RepaymentAmount,
		}
	}
	return result, nil
}

// ValidateVipStatRecomputeDay 校验某个自然日能否安全重算 VIP 日/小时统计。
//   - 热窗内日期、非归档模式：始终允许；
//   - 已 ready 的归档日：允许（重算会读冷表）；
//   - 未 ready 的日期：只有热表仍有该日数据时才允许，避免用空数据覆盖历史日表；
//   - 状态表尚无记录的过渡期：热表或冷表任一存在该日数据即可。
func ValidateVipStatRecomputeDay(dayStart int64) error {
	if dayStart >= LogHotStartUnix(common.GetTimestamp()) {
		return nil
	}
	routingEnabled := LogArchiveRoutingAvailable()
	archiveReadable := routingEnabled && LOG_DB != nil && LOG_DB.Migrator().HasTable(LogArchiveTableName)
	if !routingEnabled && !LogArchiveHasData() {
		return nil
	}
	ready, hasState := LogArchiveDayReadyStatus(dayStart)
	if hasState {
		// 只有冷表路由可用且冷表存在时，ready 状态才代表重算会真正读冷表；
		// 否则重算会回退到已清空的热表，必须拒绝。
		if archiveReadable && ready {
			return nil
		}
		if logTableHasDay("logs", dayStart) {
			return nil
		}
		return fmt.Errorf("date %s is not archived-ready or archive table is unavailable, and has no hot logs to recompute from", LogStatsDateLowerBound(dayStart))
	}
	if logTableHasDay("logs", dayStart) {
		return nil
	}
	if archiveReadable && logTableHasDay(LogArchiveTableName, dayStart) {
		return nil
	}
	return fmt.Errorf("date %s has no logs in hot or archive table", LogStatsDateLowerBound(dayStart))
}
