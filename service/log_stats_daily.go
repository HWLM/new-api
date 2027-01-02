package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"golang.org/x/sync/singleflight"
	"gorm.io/gorm"
)

// 日汇总刷新任务（方案 §10）：
// 把热表 logs 的已结束自然日按 §4.3 维度聚合，幂等 upsert 到 log_stats_daily，
// 并按滚动保留策略删除过期汇总行。今天不落表（Today 实时查 logs）。

const (
	// logStatsDailyBackfillDays 汇总表滚动保留 / 回填的完整自然日数。
	logStatsDailyBackfillDays = 30
	// logStatsDailyMaxBackfillDays 单次回填允许的最大天数。
	logStatsDailyMaxBackfillDays = 30
	// logStatsDailyRefreshDays 每次刷新重算的最近已完成自然日数（补偿迟到写入/前一日失败）。
	logStatsDailyRefreshDays = 3
	// logStatsDailyUpsertBatchSize 汇总 upsert 每批行数（22 列/行，控制在 SQLite 参数上限内）。
	logStatsDailyUpsertBatchSize = 200
	// logStatsDailyRecomputeDayTimeout 明细改动触发重算时单个自然日的超时上限（避免长时间占用请求线程）。
	logStatsDailyRecomputeDayTimeout = 20 * time.Second
	// logStatsDailyRecomputeTotalTimeout 一次触发重算（可能涉及多个自然日）的总时间预算。
	logStatsDailyRecomputeTotalTimeout = 30 * time.Second
	// logStatsDailyWatermarkKey 记录「已完整覆盖到哪一天」的 options key（值 YYYY-MM-DD，上海时间）。
	// 缺失水位时首次任务自动携带 30 天回填；失败不写水位，下一个自然日的每日触发会再次携带完整回填。
	logStatsDailyWatermarkKey = "log_stats_daily_watermark"
)

// logStatsDailyRecomputeGroup 按自然日去重并发重算（同一自然日同时只跑一个聚合）。
var logStatsDailyRecomputeGroup singleflight.Group

func init() {
	// model 层在 PatchLogAccountIDs / BackfillClaudeCacheTokens 改动汇总保留窗内明细后
	// 回调本函数重算对应自然日（model 不能反向依赖 service，用 hook 注入）。
	model.LogStatsDailyRecomputeHook = recomputeLogStatsDailyDays
}

// recomputeLogStatsDailyDays 对给定自然日起点重算汇总。汇总表不可用时跳过。
// 每个自然日按 singleflight 去重（并发请求同一天只聚合一次），并带超时避免长时间阻塞调用方；
// 单日重算在一个事务内「先删该 stat_date 旧行再写入新聚合结果」，保证重算=替换整天。
func recomputeLogStatsDailyDays(dayStarts []int64) error {
	return recomputeLogStatsDailyDaysWithAvailability(dayStarts, model.LogStatsBackfillAvailable)
}

func recomputeLogStatsDailyDaysWithAvailability(dayStarts []int64, statsAvailable func() bool) error {
	if !statsAvailable() {
		return nil
	}
	deadline := time.Now().Add(logStatsDailyRecomputeTotalTimeout)
	var firstErr error
	for _, dayStart := range dayStarts {
		if !time.Now().Before(deadline) {
			if firstErr == nil {
				firstErr = context.DeadlineExceeded
			}
			break
		}
		if err := recomputeLogStatsDailyDay(dayStart); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// recomputeLogStatsDailyDay 重算单个自然日；同一自然日的并发调用共享一次执行。
func recomputeLogStatsDailyDay(dayStart int64) error {
	_, err, _ := logStatsDailyRecomputeGroup.Do(strconv.FormatInt(dayStart, 10), func() (any, error) {
		ctx, cancel := context.WithTimeout(context.Background(), logStatsDailyRecomputeDayTimeout)
		defer cancel()
		return nil, refreshLogStatsDailyForDay(ctx, dayStart)
	})
	return err
}

// LogStatsDailyRefreshPayload 是 log_stats_daily_refresh 任务的 payload。
// 默认每次重算最近 logStatsDailyRefreshDays 个已完成自然日（补偿迟到写入/前一日失败）；
// BackfillDays > 0 表示回填最近 N 个完整自然日（可重跑）。
type LogStatsDailyRefreshPayload struct {
	Attempt      int `json:"attempt,omitempty"` // 仅自动首次回填设置，从 1 开始
	BackfillDays int `json:"backfill_days,omitempty"`
}

// LogStatsDailyState 是任务的进度 / 断点（存 system_tasks.state）。
type LogStatsDailyState struct {
	Phase           string `json:"phase"` // aggregate / cleanup / done
	Backfill        bool   `json:"backfill"`
	TotalDays       int    `json:"total_days"`
	ProcessedDays   int    `json:"processed_days"`
	CurrentDay      string `json:"current_day,omitempty"`
	CurrentDayStart int64  `json:"current_day_start,omitempty"`
	DeletedRows     int64  `json:"deleted_rows"`
	Progress        int    `json:"progress"`
}

// LogStatsDailyResult 是任务结果。
type LogStatsDailyResult struct {
	Days        int    `json:"days"`
	DeletedRows int64  `json:"deleted_rows"`
	FinishedAt  int64  `json:"finished_at"`
	Skipped     bool   `json:"skipped,omitempty"`
	Reason      string `json:"reason,omitempty"`
}

type logStatsDailyRefreshHandler struct{}

func (logStatsDailyRefreshHandler) Type() string { return model.SystemTaskTypeLogStatsDailyRefresh }

func (logStatsDailyRefreshHandler) Run(ctx context.Context, task *model.SystemTask, runnerID string) {
	runLogStatsDailyRefreshTask(ctx, task, runnerID)
}

// logStatsGroupColumn 返回 "group" 保留字列在当前日志库方言下的引用写法。
func logStatsGroupColumn() string {
	if common.UsingLogDatabase(common.DatabaseTypePostgreSQL) {
		return `"group"`
	}
	return "`group`"
}

// logStatsCacheTokenExpr 返回从 other JSON 提取单个 cache token 字段的 SQL 表达式
// （与方案 §4.3 的 cache_tokens / cache_creation_tokens 口径一致，保留非 JSON 行保护）。
func logStatsCacheTokenExpr(column string) string {
	switch {
	case common.UsingLogDatabase(common.DatabaseTypePostgreSQL):
		return `CASE WHEN other ~ '^\s*\{' THEN COALESCE(NULLIF(other::jsonb->>'` + column + `','')::bigint, 0) ELSE 0 END`
	case common.UsingLogDatabase(common.DatabaseTypeMySQL):
		return `CASE WHEN JSON_VALID(other) THEN COALESCE(JSON_EXTRACT(other, '$.` + column + `') + 0, 0) ELSE 0 END`
	default:
		// SQLite：json_extract 对非 JSON 字符串会报 malformed JSON，先用 json_valid 保护。
		return `CASE WHEN json_valid(other) THEN IFNULL(CAST(json_extract(other, '$.` + column + `') AS INTEGER), 0) ELSE 0 END`
	}
}

// logStatsAmountExpr 返回金额列聚合表达式：
// type = 3（manage）且 operation_type = '额度' 时按 quota_type 对 recharge_input_amount 求和。
func logStatsAmountExpr(quotaType string) string {
	return fmt.Sprintf(
		"COALESCE(SUM(CASE WHEN type = %d AND operation_type = '%s' AND quota_type = '%s' THEN recharge_input_amount ELSE 0 END), 0)",
		model.LogTypeManage, model.OperationTypeQuota, quotaType,
	)
}

// logStatsDailyAggregateSelectSQL 返回按 §4.3 维度聚合热表 logs 的 SELECT 列（不含 stat_date / dims_hash）。
// 维度列全部 COALESCE 成非空值（NULL→0/”），与 Go 侧 dims_hash 计算保持一致。
func logStatsDailyAggregateSelectSQL() string {
	groupCol := logStatsGroupColumn()
	return "COALESCE(user_id, 0) AS user_id, COALESCE(username, '') AS username, COALESCE(channel_id, 0) AS channel_id, " +
		"COALESCE(model_name, '') AS model_name, COALESCE(token_name, '') AS token_name, " +
		"COALESCE(" + groupCol + ", '') AS " + groupCol + ", COALESCE(type, 0) AS type, COALESCE(account_id, 0) AS account_id, " +
		"COUNT(*) AS log_count, " +
		fmt.Sprintf("COALESCE(SUM(CASE WHEN type = %d THEN 1 ELSE 0 END), 0) AS request_count, ", model.LogTypeConsume) +
		fmt.Sprintf("COALESCE(SUM(CASE WHEN type = %d THEN quota WHEN type = %d THEN -quota ELSE 0 END), 0) AS quota, ",
			model.LogTypeConsume, model.LogTypeRefund) +
		fmt.Sprintf("COALESCE(SUM(CASE WHEN type = %d THEN prompt_tokens ELSE 0 END), 0) AS prompt_tokens, ", model.LogTypeConsume) +
		fmt.Sprintf("COALESCE(SUM(CASE WHEN type = %d THEN completion_tokens ELSE 0 END), 0) AS completion_tokens, ", model.LogTypeConsume) +
		fmt.Sprintf("COALESCE(SUM(CASE WHEN type = %d THEN claude_cache_tokens ELSE 0 END), 0) AS claude_cache_tokens, ", model.LogTypeConsume) +
		"COALESCE(SUM(" + logStatsCacheTokenExpr("cache_tokens") + "), 0) AS cache_tokens, " +
		"COALESCE(SUM(" + logStatsCacheTokenExpr("cache_creation_tokens") + "), 0) AS cache_creation_tokens, " +
		logStatsAmountExpr(model.QuotaTypeRecharge) + " AS recharge_amount, " +
		logStatsAmountExpr(model.QuotaTypeCredit) + " AS credit_amount, " +
		logStatsAmountExpr(model.QuotaTypeGift) + " AS gift_amount, " +
		logStatsAmountExpr(model.QuotaTypeRepayment) + " AS repayment_amount"
}

// logStatsDailyAggregateGroupSQL 返回聚合 GROUP BY 表达式（与 SELECT 列一一对应）。
func logStatsDailyAggregateGroupSQL() string {
	groupCol := logStatsGroupColumn()
	return "COALESCE(user_id, 0), COALESCE(username, ''), COALESCE(channel_id, 0), " +
		"COALESCE(model_name, ''), COALESCE(token_name, ''), COALESCE(" + groupCol + ", ''), " +
		"COALESCE(type, 0), COALESCE(account_id, 0)"
}

// logStatsDailyAggregateRow 是一天的聚合结果行（含 Go 侧计算的维度摘要 dims_hash）。
type logStatsDailyAggregateRow struct {
	UserId              int     `gorm:"column:user_id"`
	Username            string  `gorm:"column:username"`
	ChannelId           int     `gorm:"column:channel_id"`
	ModelName           string  `gorm:"column:model_name"`
	TokenName           string  `gorm:"column:token_name"`
	Group               string  `gorm:"column:group"`
	Type                int     `gorm:"column:type"`
	AccountId           int64   `gorm:"column:account_id"`
	LogCount            int64   `gorm:"column:log_count"`
	RequestCount        int64   `gorm:"column:request_count"`
	Quota               int64   `gorm:"column:quota"`
	PromptTokens        int64   `gorm:"column:prompt_tokens"`
	CompletionTokens    int64   `gorm:"column:completion_tokens"`
	ClaudeCacheTokens   int64   `gorm:"column:claude_cache_tokens"`
	CacheTokens         int64   `gorm:"column:cache_tokens"`
	CacheCreationTokens int64   `gorm:"column:cache_creation_tokens"`
	RechargeAmount      float64 `gorm:"column:recharge_amount"`
	CreditAmount        float64 `gorm:"column:credit_amount"`
	GiftAmount          float64 `gorm:"column:gift_amount"`
	RepaymentAmount     float64 `gorm:"column:repayment_amount"`
	DimsHash            string  `gorm:"column:dims_hash"`
}

// logStatsDailyDimsHash 计算维度摘要（sha256 hex，64 位）：
// 输入为归一后的维度值（stat_date 之外的 user_id/username/channel_id/model_name/token_name/
// "group"/type/account_id）。每段按 len:value 长度前缀编码（先写长度再写内容）后拼接再哈希，
// 与 model 的 statSubCacheKey 写法一致，保证拼接边界唯一、无分隔符碰撞（维度值含任意字符
// 如 U+001F 时不同元组也不会得到相同摘要）。唯一键为 (stat_date, dims_hash)。
func logStatsDailyDimsHash(row *logStatsDailyAggregateRow) string {
	var b strings.Builder
	writeString := func(value string) {
		fmt.Fprintf(&b, "%d:%s", len(value), value)
	}
	for _, part := range []string{
		strconv.Itoa(row.UserId),
		row.Username,
		strconv.Itoa(row.ChannelId),
		row.ModelName,
		row.TokenName,
		row.Group,
		strconv.Itoa(row.Type),
		strconv.FormatInt(row.AccountId, 10),
	} {
		writeString(part)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// logStatsDailyRowUpsertSQL 构造批量 VALUES upsert 到 log_stats_daily 的 SQL：
// 冲突键为 (stat_date, dims_hash)（PG/SQLite: ON CONFLICT DO UPDATE；MySQL: ON DUPLICATE KEY UPDATE）。
// 每行 22 个占位符，顺序与 logStatsDailyUpsertArgs 一致。
func logStatsDailyRowUpsertSQL(rowCount int) string {
	groupCol := logStatsGroupColumn()
	columns := "stat_date, dims_hash, user_id, username, channel_id, model_name, token_name, " + groupCol + ", type, account_id, " +
		"log_count, request_count, quota, prompt_tokens, completion_tokens, claude_cache_tokens, cache_tokens, cache_creation_tokens, " +
		"recharge_amount, credit_amount, gift_amount, repayment_amount"
	rowPlaceholder := "(" + strings.TrimSuffix(strings.Repeat("?,", 22), ",") + ")"
	values := strings.TrimSuffix(strings.Repeat(rowPlaceholder+",", rowCount), ",")
	metrics := []string{
		"log_count", "request_count", "quota", "prompt_tokens", "completion_tokens",
		"claude_cache_tokens", "cache_tokens", "cache_creation_tokens",
		"recharge_amount", "credit_amount", "gift_amount", "repayment_amount",
	}
	updates := make([]string, 0, len(metrics))
	if common.UsingLogDatabase(common.DatabaseTypeMySQL) {
		for _, metric := range metrics {
			updates = append(updates, metric+" = VALUES("+metric+")")
		}
		return "INSERT INTO " + model.LogStatsDailyTableName + " (" + columns + ") VALUES " + values +
			" ON DUPLICATE KEY UPDATE " + strings.Join(updates, ", ")
	}
	for _, metric := range metrics {
		updates = append(updates, metric+" = excluded."+metric)
	}
	return "INSERT INTO " + model.LogStatsDailyTableName + " (" + columns + ") VALUES " + values +
		" ON CONFLICT (stat_date, dims_hash) DO UPDATE SET " + strings.Join(updates, ", ")
}

func logStatsDailyRowUpsertArgs(statDate string, row *logStatsDailyAggregateRow) []any {
	return []any{
		statDate, row.DimsHash,
		row.UserId, row.Username, row.ChannelId, row.ModelName, row.TokenName, row.Group, row.Type, row.AccountId,
		row.LogCount, row.RequestCount, row.Quota, row.PromptTokens, row.CompletionTokens, row.ClaudeCacheTokens,
		row.CacheTokens, row.CacheCreationTokens,
		row.RechargeAmount, row.CreditAmount, row.GiftAmount, row.RepaymentAmount,
	}
}

// logStatsDailyWatermarkDay 读取已完整覆盖的汇总水位（最后一个已结束自然日）。
// 缺失、非法或晚于昨天的水位按无效处理。
func logStatsDailyWatermarkDay(now int64) (int64, bool) {
	raw := strings.TrimSpace(model.GetOptionString(logStatsDailyWatermarkKey))
	if raw == "" {
		return 0, false
	}
	parsed, err := time.ParseInLocation("2006-01-02", raw, model.LogShanghaiLocation())
	if err != nil {
		return 0, false
	}
	dayStart := parsed.Unix()
	_, coverEnd := model.LogStatsCoverRange(now)
	if dayStart > coverEnd-model.LogSecondsPerDay {
		return 0, false
	}
	return dayStart, true
}

// CompletedLogStatsRange 返回保留窗口内、已通过完整回填水位确认的上海自然日闭区间。
func CompletedLogStatsRange(now int64) (string, string, bool) {
	if !model.LogStatsRoutingAvailable() {
		return "", "", false
	}
	last, ok := logStatsDailyWatermarkDay(now)
	first, _ := model.LogStatsCoverRange(now)
	if !ok || last < first || !model.LOG_DB.Migrator().HasTable(model.LogStatsDailyTableName) {
		return "", "", false
	}
	return model.LogStatsDateLowerBound(first), model.LogStatsDateLowerBound(last), true
}

// logStatsDailyDaysToProcess 返回本次任务需要重算的自然日（升序）。
//   - BackfillDays > 0：最近 N 个完整自然日；
//   - 否则：最近 logStatsDailyRefreshDays 天，加上水位之后到昨天的缺口（限制在汇总保留窗内）。
func logStatsDailyDaysToProcess(now int64, payload LogStatsDailyRefreshPayload, watermarkDay int64, hasWatermark bool) []int64 {
	todayStart := model.LogTodayStartUnix(now)
	coverStart, _ := model.LogStatsCoverRange(now)
	yesterday := todayStart - model.LogSecondsPerDay
	selected := make(map[int64]struct{})
	if payload.BackfillDays > 0 {
		days := payload.BackfillDays
		if days > logStatsDailyMaxBackfillDays {
			days = logStatsDailyMaxBackfillDays
		}
		for i := 0; i < days; i++ {
			selected[todayStart-int64(i+1)*model.LogSecondsPerDay] = struct{}{}
		}
	} else {
		for i := 0; i < logStatsDailyRefreshDays; i++ {
			selected[todayStart-int64(i+1)*model.LogSecondsPerDay] = struct{}{}
		}
		if hasWatermark {
			gapStart := watermarkDay + model.LogSecondsPerDay
			if gapStart < coverStart {
				gapStart = coverStart
			}
			for dayStart := gapStart; dayStart <= yesterday; dayStart += model.LogSecondsPerDay {
				selected[dayStart] = struct{}{}
			}
		}
	}
	out := make([]int64, 0, len(selected))
	for dayStart := coverStart; dayStart <= yesterday; dayStart += model.LogSecondsPerDay {
		if _, ok := selected[dayStart]; ok {
			out = append(out, dayStart)
		}
	}
	return out
}

// logStatsDailyShouldAdvanceWatermark 判断本次成功处理的日期是否补上了必须覆盖的缺口：
// 无水位时要求覆盖整个汇总保留窗；有水位时要求覆盖 max(水位次日, 保留窗起点) 起的所有日期。
func logStatsDailyShouldAdvanceWatermark(now int64, watermarkDay int64, hasWatermark bool, daysToProcess []int64) bool {
	if len(daysToProcess) == 0 {
		return false
	}
	coverStart, _ := model.LogStatsCoverRange(now)
	requiredStart := coverStart
	if hasWatermark {
		requiredStart = watermarkDay + model.LogSecondsPerDay
		if requiredStart < coverStart {
			requiredStart = coverStart
		}
	}
	return daysToProcess[0] <= requiredStart
}

// logStatsDailySource 描述日汇总聚合需要扫描的一路数据源。
// excludeHot 为 true 时表示只读取热表中不存在的冷表行（用于两表同时存在时的去重并集）。
type logStatsDailySource struct {
	table      string
	excludeHot bool
}

// logStatsDailySources 返回日汇总聚合的数据源列表：
//   - 状态表存在时：已 ready 的日期只读冷表，未 ready 的日期只读热表；
//   - 状态表尚不存在（兼容旧数据）：早于热窗且冷表存在时合并热表与冷表，冷表只取热表没有的 id；
//   - 热窗内日期只读热表。
func logStatsDailySources(ctx context.Context, now, dayStart int64) ([]logStatsDailySource, error) {
	const hotTable = "logs"
	if dayStart >= model.LogHotStartUnix(now) {
		return []logStatsDailySource{{table: hotTable}}, nil
	}
	if !model.LogArchiveRoutingAvailable() {
		return []logStatsDailySource{{table: hotTable}}, nil
	}
	if !model.LOG_DB.WithContext(ctx).Migrator().HasTable(model.LogArchiveTableName) {
		return []logStatsDailySource{{table: hotTable}}, nil
	}
	// 过渡期并集兜底只用于临近热窗的少量日期（保留旧行为），更早的历史日按探测结果单选一张表，
	// 避免每天执行热/冷双表去重扫描。
	const logStatsDailyLegacyUnionDays = 3
	hotStart := model.LogHotStartUnix(now)
	if ready, hasState := model.LogArchiveDayReadyStatus(dayStart); hasState {
		if ready {
			return []logStatsDailySource{{table: model.LogArchiveTableName}}, nil
		}
		return []logStatsDailySource{{table: hotTable}}, nil
	}
	if dayStart >= hotStart-logStatsDailyLegacyUnionDays*model.LogSecondsPerDay {
		return []logStatsDailySource{
			{table: hotTable},
			{table: model.LogArchiveTableName, excludeHot: true},
		}, nil
	}
	hotHas, err := logStatsTableHasDay(ctx, hotTable, dayStart)
	if err != nil {
		return nil, err
	}
	coldHas, err := logStatsTableHasDay(ctx, model.LogArchiveTableName, dayStart)
	if err != nil {
		return nil, err
	}
	switch {
	case hotHas && coldHas:
		// 尚未归档的日期以热表为权威副本。
		return []logStatsDailySource{{table: hotTable}}, nil
	case coldHas:
		return []logStatsDailySource{{table: model.LogArchiveTableName}}, nil
	default:
		return []logStatsDailySource{{table: hotTable}}, nil
	}
}

// logStatsTableHasDay 判断指定日志表是否存在落在该自然日内的行。
func logStatsTableHasDay(ctx context.Context, table string, dayStart int64) (bool, error) {
	var one int
	err := model.LOG_DB.WithContext(ctx).Table(table).
		Select("1").
		Where("created_at >= ? AND created_at < ?", dayStart, dayStart+model.LogSecondsPerDay).
		Limit(1).
		Scan(&one).Error
	if err != nil {
		return false, fmt.Errorf("probe %s for %s: %w", table, model.LogStatsDateLowerBound(dayStart), err)
	}
	return one != 0, nil
}

// combineLogStatsDailyAggregateRows 按维度摘要合并多路聚合结果（相同维度累加指标）。
func combineLogStatsDailyAggregateRows(groups ...[]logStatsDailyAggregateRow) []logStatsDailyAggregateRow {
	index := make(map[string]int)
	out := make([]logStatsDailyAggregateRow, 0)
	for _, group := range groups {
		for i := range group {
			row := &group[i]
			row.DimsHash = logStatsDailyDimsHash(row)
			if pos, ok := index[row.DimsHash]; ok {
				dst := &out[pos]
				dst.LogCount += row.LogCount
				dst.RequestCount += row.RequestCount
				dst.Quota += row.Quota
				dst.PromptTokens += row.PromptTokens
				dst.CompletionTokens += row.CompletionTokens
				dst.ClaudeCacheTokens += row.ClaudeCacheTokens
				dst.CacheTokens += row.CacheTokens
				dst.CacheCreationTokens += row.CacheCreationTokens
				dst.RechargeAmount += row.RechargeAmount
				dst.CreditAmount += row.CreditAmount
				dst.GiftAmount += row.GiftAmount
				dst.RepaymentAmount += row.RepaymentAmount
				continue
			}
			index[row.DimsHash] = len(out)
			out = append(out, *row)
		}
	}
	return out
}

// refreshLogStatsDailyForDay 聚合 [dayStart, dayEnd) 这一天并写入汇总表（整天替换）：
// 先按维度聚合到内存并计算 dims_hash，再在同一事务内先删除该 stat_date 的旧汇总行、
// 分批 upsert 新聚合结果（冲突键 (stat_date, dims_hash)）。重算 = 替换整天，
// 维度值被改动（如 PatchLogAccountIDs 改 account_id）后旧维度组不会残留造成双计；
// 重复执行结果一致。
func refreshLogStatsDailyForDay(ctx context.Context, dayStart int64) error {
	dayEnd := dayStart + model.LogSecondsPerDay
	statDate := model.LogStatsDateLowerBound(dayStart)
	now := common.GetTimestamp()
	sources, err := logStatsDailySources(ctx, now, dayStart)
	if err != nil {
		return err
	}
	var rows []logStatsDailyAggregateRow
	for _, source := range sources {
		tableExpr := source.table
		if source.excludeHot {
			// 冷表只补热表中不存在的 id，保证两表并存时每行只计一次，且以热表（可能包含最新回填）为准。
			tableExpr = model.LogArchiveTableName + " AS arc"
		}
		var partRows []logStatsDailyAggregateRow
		tx := model.LOG_DB.WithContext(ctx).Table(tableExpr).
			Select(logStatsDailyAggregateSelectSQL()).
			Where("created_at >= ? AND created_at < ?", dayStart, dayEnd).
			Group(logStatsDailyAggregateGroupSQL())
		if source.excludeHot {
			tx = tx.Where("NOT EXISTS (SELECT 1 FROM logs hot WHERE hot.id = arc.id)")
		}
		if err := tx.Scan(&partRows).Error; err != nil {
			return fmt.Errorf("aggregate %s for %s: %w", source.table, statDate, err)
		}
		rows = combineLogStatsDailyAggregateRows(rows, partRows)
	}
	return model.LOG_DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec("DELETE FROM "+model.LogStatsDailyTableName+" WHERE stat_date = ?", statDate).Error; err != nil {
			return fmt.Errorf("delete %s for %s: %w", model.LogStatsDailyTableName, statDate, err)
		}
		for start := 0; start < len(rows); start += logStatsDailyUpsertBatchSize {
			end := min(start+logStatsDailyUpsertBatchSize, len(rows))
			batch := rows[start:end]
			args := make([]any, 0, len(batch)*22)
			for i := range batch {
				args = append(args, logStatsDailyRowUpsertArgs(statDate, &batch[i])...)
			}
			if err := tx.Exec(logStatsDailyRowUpsertSQL(len(batch)), args...).Error; err != nil {
				return fmt.Errorf("upsert %s for %s: %w", model.LogStatsDailyTableName, statDate, err)
			}
		}
		return model.MarkLogStatsDailyDayCompleted(tx, dayStart)
	})
}

// deleteExpiredLogStatsDaily 删除 stat_date < 今天(上海) - 30 天的旧汇总行。
func deleteExpiredLogStatsDaily(ctx context.Context, now int64) (int64, error) {
	todayStart := model.LogTodayStartUnix(now)
	cutoff := model.LogStatsDateLowerBound(todayStart - logStatsDailyBackfillDays*model.LogSecondsPerDay)
	result := model.LOG_DB.WithContext(ctx).
		Exec("DELETE FROM "+model.LogStatsDailyTableName+" WHERE stat_date < ?", cutoff)
	if result.Error != nil {
		return 0, fmt.Errorf("delete expired %s: %w", model.LogStatsDailyTableName, result.Error)
	}
	if model.LOG_DB.Migrator().HasTable(model.LogStatsDailyDayTableName) {
		model.LOG_DB.WithContext(ctx).
			Exec("DELETE FROM "+model.LogStatsDailyDayTableName+" WHERE day_start < ?", todayStart-logStatsDailyBackfillDays*model.LogSecondsPerDay)
	}
	return result.RowsAffected, nil
}

// BackfillLogStatsDaily 回填最近 days 个完整自然日（默认 30），可重跑。
// progress 可选，回调 (done, total)。仅 PG 日志库可用（汇总表 log_stats_daily 仅 PG 使用）。
func BackfillLogStatsDaily(ctx context.Context, days int, progress func(done, total int)) (int, error) {
	return backfillLogStatsDailyWithAvailability(ctx, days, progress, model.LogStatsBackfillAvailable)
}

func backfillLogStatsDailyWithAvailability(ctx context.Context, days int, progress func(done, total int), statsAvailable func() bool) (int, error) {
	if !statsAvailable() {
		return 0, errors.New("log_stats_daily table is unavailable")
	}
	if days <= 0 {
		days = logStatsDailyBackfillDays
	}
	if days > logStatsDailyMaxBackfillDays {
		days = logStatsDailyMaxBackfillDays
	}
	if err := model.SeedLogStatsDailyDaysFromExisting(ctx); err != nil {
		return 0, err
	}
	now := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(now)
	// 覆盖整个汇总保留窗（30 天）。最老一天早于热窗起点，由 refreshLogStatsDailyForDay
	// 按日路由选择热表/冷表数据源，不再直接跳过。
	daysToProcess := make([]int64, 0, days)
	for i := days - 1; i >= 0; i-- {
		daysToProcess = append(daysToProcess, todayStart-int64(i+1)*model.LogSecondsPerDay)
	}
	total := len(daysToProcess)
	processed := 0
	for _, dayStart := range daysToProcess {
		if err := ctx.Err(); err != nil {
			return processed, err
		}
		if err := refreshLogStatsDailyForDay(ctx, dayStart); err != nil {
			return processed, err
		}
		processed++
		if progress != nil {
			progress(processed, total)
		}
	}
	return processed, nil
}

func finishLogStatsDailySkipped(task *model.SystemTask, runnerID string, reason string) {
	result := LogStatsDailyResult{
		Skipped:    true,
		Reason:     reason,
		FinishedAt: common.GetTimestamp(),
	}
	if err := model.FinishSystemTask(task.TaskID, runnerID, model.SystemTaskStatusSucceeded, result, ""); err != nil {
		logSystemTaskLockError(context.Background(), task, err)
	}
}

func runLogStatsDailyRefreshTask(ctx context.Context, task *model.SystemTask, runnerID string) {
	runLogStatsDailyRefreshTaskWithAvailability(ctx, task, runnerID, model.LogStatsBackfillAvailable)
}

// runLogStatsDailyRefreshTaskWithAvailability 是 handler 主体；汇总表可用性可注入便于测试
// （非 PG 日志库直接以成功（跳过）结束，不访问不存在的 log_stats_daily）。
func runLogStatsDailyRefreshTaskWithAvailability(ctx context.Context, task *model.SystemTask, runnerID string, statsAvailable func() bool) {
	if !statsAvailable() {
		finishLogStatsDailySkipped(task, runnerID, "log_stats_daily table is unavailable")
		return
	}
	if err := model.SeedLogStatsDailyDaysFromExisting(ctx); err != nil {
		failSystemTask(task, runnerID, err)
		return
	}
	payload := LogStatsDailyRefreshPayload{}
	if err := task.DecodePayload(&payload); err != nil {
		failSystemTask(task, runnerID, err)
		return
	}
	state := LogStatsDailyState{}
	if err := task.DecodeState(&state); err != nil {
		failSystemTask(task, runnerID, err)
		return
	}

	now := common.GetTimestamp()
	todayStart := model.LogTodayStartUnix(now)
	watermarkDay, hasWatermark := logStatsDailyWatermarkDay(now)
	// 默认重算最近 logStatsDailyRefreshDays 个已完成自然日，并自动补齐水位之后的缺口；
	// BackfillDays > 0 时按最近 N 个完整自然日回填。
	daysToProcess := logStatsDailyDaysToProcess(now, payload, watermarkDay, hasWatermark)
	days := len(daysToProcess)

	state.Backfill = payload.BackfillDays > 0
	state.TotalDays = days
	state.Phase = "aggregate"
	if state.ProcessedDays > days {
		state.ProcessedDays = days
	}
	for i := state.ProcessedDays; i < days; i++ {
		if err := ctx.Err(); err != nil {
			logSystemTaskLockError(ctx, task, err)
			return
		}
		dayStart := daysToProcess[i]
		state.CurrentDay = model.LogStatsDateLowerBound(dayStart)
		state.CurrentDayStart = dayStart
		state.Progress = state.ProcessedDays * 100 / days
		if err := model.UpdateSystemTaskState(task.TaskID, runnerID, state); err != nil {
			logSystemTaskLockError(ctx, task, err)
			return
		}
		if err := refreshLogStatsDailyForDay(ctx, dayStart); err != nil {
			failSystemTask(task, runnerID, err)
			return
		}
		state.ProcessedDays = i + 1
	}

	if logStatsDailyShouldAdvanceWatermark(now, watermarkDay, hasWatermark, daysToProcess) {
		yesterday := model.LogStatsDateLowerBound(todayStart - model.LogSecondsPerDay)
		if err := model.UpdateOption(logStatsDailyWatermarkKey, yesterday); err != nil {
			failSystemTask(task, runnerID, fmt.Errorf("update %s: %w", logStatsDailyWatermarkKey, err))
			return
		}
		// 首次完整回填成功（水位推进）后自动开启汇总表读取开关；默认关闭，避免表缺失或
		// 回填不完整时统计路由到空汇总表。
		if !model.LogStatsDailyEnabled() {
			if err := model.UpdateOption(model.OptionKeyLogStatsDailyEnabled, "true"); err != nil {
				failSystemTask(task, runnerID, fmt.Errorf("enable %s: %w", model.OptionKeyLogStatsDailyEnabled, err))
				return
			}
		}
	}

	state.Phase = "cleanup"
	if err := model.UpdateSystemTaskState(task.TaskID, runnerID, state); err != nil {
		logSystemTaskLockError(ctx, task, err)
		return
	}
	deleted, err := deleteExpiredLogStatsDaily(ctx, now)
	if err != nil {
		failSystemTask(task, runnerID, err)
		return
	}
	state.DeletedRows = deleted
	state.Phase = "done"
	state.Progress = 100
	if err := model.UpdateSystemTaskState(task.TaskID, runnerID, state); err != nil {
		logSystemTaskLockError(ctx, task, err)
		return
	}

	result := LogStatsDailyResult{
		Days:        days,
		DeletedRows: deleted,
		FinishedAt:  common.GetTimestamp(),
	}
	if err := model.FinishSystemTask(task.TaskID, runnerID, model.SystemTaskStatusSucceeded, result, ""); err != nil {
		logSystemTaskLockError(ctx, task, err)
	}
}
