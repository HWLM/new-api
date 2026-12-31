package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"gorm.io/gorm"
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

// LogHotCleanupAbnormalDay 记录整日核对异常、本次被跳过的自然日。
type LogHotCleanupAbnormalDay struct {
	Date   string `json:"date"`
	Reason string `json:"reason"`
}

// LogHotCleanupState 是热表清理任务的断点（存 system_tasks.state，不新建状态表）。
type LogHotCleanupState struct {
	Phase          string                     `json:"phase"`          // verify / delete / vacuum / done
	DayStart       int64                      `json:"dayStart"`       // 当前处理自然日起点（Unix 秒）
	DayEnd         int64                      `json:"dayEnd"`         // 当前处理自然日终点（右开）
	VerifyPassed   bool                       `json:"verifyPassed"`   // 当天整日校验是否已通过
	DeleteCursorID int64                      `json:"deleteCursorID"` // 当天已删除到的 id
	Unfinished     bool                       `json:"unfinished"`     // 跨天续跑标记
	DeletedRows    int64                      `json:"deletedRows"`    // 累计已删除行数
	VerifiedDays   int64                      `json:"verifiedDays"`   // 累计已校验通过并清理完成的自然日数
	CurrentDate    string                     `json:"currentDate,omitempty"`
	LagAlert       bool                       `json:"lagAlert,omitempty"`   // 本轮启动时检测到热表存在多日积压过期数据（落后告警）
	ScanBefore     int64                      `json:"scanBefore,omitempty"` // 倒序扫描上界：只找 created_at < ScanBefore 的过期日（异常日跳过后防止重复命中）
	AbnormalDays   []LogHotCleanupAbnormalDay `json:"abnormalDays,omitempty"`
}

// LogHotCleanupResult 是任务结果。
type LogHotCleanupResult struct {
	DeletedRows      int64                      `json:"deleted_rows"`
	VerifiedDays     int64                      `json:"verified_days"`
	LastDay          string                     `json:"last_day,omitempty"`
	Unfinished       bool                       `json:"unfinished"`
	Vacuum           string                     `json:"vacuum,omitempty"`
	Skipped          bool                       `json:"skipped,omitempty"`
	Reason           string                     `json:"reason,omitempty"`
	AbnormalDays     []LogHotCleanupAbnormalDay `json:"abnormal_days,omitempty"`
	AbnormalDayCount int                        `json:"abnormal_day_count"`
	FinishedAt       int64                      `json:"finished_at"`
}

// logHotCleanupDayMismatchError 标记整日核对发现的数据不一致（可跳过当天继续其他日期），
// 与数据库查询失败等基础设施错误区分开。
type logHotCleanupDayMismatchError struct {
	msg string
}

func (e logHotCleanupDayMismatchError) Error() string { return e.msg }

func addLogHotCleanupAbnormalDay(state *LogHotCleanupState, date, reason string) {
	for i := range state.AbnormalDays {
		if state.AbnormalDays[i].Date == date {
			state.AbnormalDays[i].Reason = reason
			return
		}
	}
	state.AbnormalDays = append(state.AbnormalDays, LogHotCleanupAbnormalDay{Date: date, Reason: reason})
}

type logHotCleanupHandler struct{}

func (logHotCleanupHandler) Type() string { return model.SystemTaskTypeLogHotCleanup }

func (logHotCleanupHandler) Run(ctx context.Context, task *model.SystemTask, runnerID string) {
	runLogHotCleanupWithOptions(ctx, task, runnerID,
		func() int64 { return common.GetTimestamp() },
		model.LogArchiveRoutingAvailable,
		model.LogHotDeleteEnabled,
		runLogArchiveVacuum)
}

// logHotCleanupQuoteIdentifier 按当前日志库方言引用列名。
func logHotCleanupQuoteIdentifier(name string) string {
	if common.UsingLogDatabase(common.DatabaseTypePostgreSQL) {
		return `"` + strings.ReplaceAll(name, `"`, `""`) + `"`
	}
	return "`" + strings.ReplaceAll(name, "`", "``") + "`"
}

// logHotCleanupTableColumns 从实际表结构读取列清单，避免新增日志列时漏拷且校验无法发现。
func logHotCleanupTableColumns(ctx context.Context, table string) ([]string, error) {
	rows, err := model.LOG_DB.WithContext(ctx).Raw("SELECT * FROM " + table + " WHERE 1 = 0").Rows()
	if err != nil {
		return nil, fmt.Errorf("read column list of %s: %w", table, err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, fmt.Errorf("read columns of %s: %w", table, err)
	}
	if len(columns) == 0 {
		return nil, fmt.Errorf("%s has no columns", table)
	}
	return columns, nil
}

// logHotCleanupSharedColumns 读取并校验热表/冷表实际列结构一致，返回热表列顺序。
// 两表新增列不同步时直接失败，避免只复制部分列或静默漏字段。
func logHotCleanupSharedColumns(ctx context.Context) ([]string, error) {
	hotColumns, err := logHotCleanupTableColumns(ctx, "logs")
	if err != nil {
		return nil, err
	}
	coldColumns, err := logHotCleanupTableColumns(ctx, model.LogArchiveTableName)
	if err != nil {
		return nil, err
	}
	hotSet := make(map[string]struct{}, len(hotColumns))
	coldSet := make(map[string]struct{}, len(coldColumns))
	for _, column := range hotColumns {
		hotSet[column] = struct{}{}
	}
	for _, column := range coldColumns {
		coldSet[column] = struct{}{}
	}
	var missingInArchive, missingInLogs []string
	for _, column := range hotColumns {
		if _, ok := coldSet[column]; !ok {
			missingInArchive = append(missingInArchive, column)
		}
	}
	for _, column := range coldColumns {
		if _, ok := hotSet[column]; !ok {
			missingInLogs = append(missingInLogs, column)
		}
	}
	if len(missingInArchive) > 0 || len(missingInLogs) > 0 {
		return nil, fmt.Errorf("logs/%s column schema mismatch: missing_in_archive=%v missing_in_logs=%v",
			model.LogArchiveTableName, missingInArchive, missingInLogs)
	}
	for _, required := range []string{"id", "created_at"} {
		if _, ok := hotSet[required]; !ok {
			return nil, fmt.Errorf("logs table missing required column %q", required)
		}
	}
	if err := verifyLogHotCleanupColumnTypes(ctx); err != nil {
		return nil, err
	}
	return hotColumns, nil
}

// logHotCleanupColumnInfo 是用于结构比对的列元数据。
type logHotCleanupColumnInfo struct {
	DataType     string
	Nullable     bool
	HasDefault   bool
	DefaultValue string
}

// logHotCleanupTableColumnInfo 读取表列的类型、可空性与默认值（按列名索引）。
func logHotCleanupTableColumnInfo(table string) (map[string]logHotCleanupColumnInfo, error) {
	if common.UsingLogDatabase(common.DatabaseTypeSQLite) {
		return logHotCleanupSQLiteColumnInfo(table)
	}
	var columns []struct {
		Name          string  `gorm:"column:column_name"`
		DataType      string  `gorm:"column:data_type"`
		IsNullable    string  `gorm:"column:is_nullable"`
		ColumnDefault *string `gorm:"column:column_default"`
	}
	q := model.LOG_DB.Table("information_schema.columns").
		Select("column_name, data_type, is_nullable, column_default").
		Where("table_name = ?", table)
	if common.UsingLogDatabase(common.DatabaseTypeMySQL) {
		q = q.Where("table_schema = DATABASE()")
	} else {
		q = q.Where("table_schema = current_schema()")
	}
	if err := q.Scan(&columns).Error; err != nil {
		return nil, fmt.Errorf("read column metadata of %s: %w", table, err)
	}
	if len(columns) == 0 {
		return nil, fmt.Errorf("%s has no column metadata", table)
	}
	info := make(map[string]logHotCleanupColumnInfo, len(columns))
	for _, column := range columns {
		item := logHotCleanupColumnInfo{
			DataType: strings.ToLower(strings.TrimSpace(column.DataType)),
			Nullable: strings.EqualFold(column.IsNullable, "YES"),
		}
		if column.ColumnDefault != nil {
			item.HasDefault = true
			item.DefaultValue = strings.TrimSpace(*column.ColumnDefault)
		}
		info[column.Name] = item
	}
	return info, nil
}

// logHotCleanupSQLiteColumnInfo 用 PRAGMA table_info 读取 SQLite 列元数据
// （SQLite 没有 information_schema.columns）。
func logHotCleanupSQLiteColumnInfo(table string) (map[string]logHotCleanupColumnInfo, error) {
	var rows []struct {
		Name    string  `gorm:"column:name"`
		Type    string  `gorm:"column:type"`
		NotNull int     `gorm:"column:notnull"`
		Dflt    *string `gorm:"column:dflt_value"`
	}
	if err := model.LOG_DB.Raw("PRAGMA table_info(" + table + ")").Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("read column metadata of %s: %w", table, err)
	}
	if len(rows) == 0 {
		return nil, fmt.Errorf("%s has no column metadata", table)
	}
	info := make(map[string]logHotCleanupColumnInfo, len(rows))
	for _, row := range rows {
		item := logHotCleanupColumnInfo{
			DataType: strings.ToLower(strings.TrimSpace(row.Type)),
			Nullable: row.NotNull == 0,
		}
		if row.Dflt != nil {
			item.HasDefault = true
			item.DefaultValue = strings.TrimSpace(*row.Dflt)
		}
		info[row.Name] = item
	}
	return info, nil
}

// verifyLogHotCleanupColumnTypes 比较热表/冷表的数据库类型、可空性与默认值。
// 列名一致但类型/默认值不同会导致复制时精度丢失、隐式转换或未来写入失败，必须提前失败。
func verifyLogHotCleanupColumnTypes(ctx context.Context) error {
	hotInfo, err := logHotCleanupTableColumnInfo("logs")
	if err != nil {
		return err
	}
	coldInfo, err := logHotCleanupTableColumnInfo(model.LogArchiveTableName)
	if err != nil {
		return err
	}
	var problems []string
	for name, hot := range hotInfo {
		cold, ok := coldInfo[name]
		if !ok {
			problems = append(problems, fmt.Sprintf("%s: missing_in_archive", name))
			continue
		}
		if hot.DataType != cold.DataType {
			problems = append(problems, fmt.Sprintf("%s: data_type hot=%s archive=%s", name, hot.DataType, cold.DataType))
		}
		if hot.Nullable != cold.Nullable {
			problems = append(problems, fmt.Sprintf("%s: nullable hot=%t archive=%t", name, hot.Nullable, cold.Nullable))
		}
		if hot.HasDefault != cold.HasDefault {
			// logs.id 在生产冷表按迁移脚本显式 DROP DEFAULT（避免两表共用热表序列），
			// 这是预期差异，不能作为结构不一致处理。
			if !(name == "id" && hot.DataType == cold.DataType && hot.Nullable == cold.Nullable) {
				problems = append(problems, fmt.Sprintf("%s: default_exists hot=%t archive=%t", name, hot.HasDefault, cold.HasDefault))
			}
		} else if hot.HasDefault && hot.DefaultValue != cold.DefaultValue {
			if !(name == "id" && hot.DataType == cold.DataType && hot.Nullable == cold.Nullable) {
				problems = append(problems, fmt.Sprintf("%s: default_value hot=%s archive=%s", name, hot.DefaultValue, cold.DefaultValue))
			}
		}
	}
	if len(problems) > 0 {
		return fmt.Errorf("logs/%s column metadata mismatch: %v", model.LogArchiveTableName, problems)
	}
	return nil
}

// logHotCleanupColumnList 把列清单按当前方言引用，并可给每个列加表别名前缀（如 "l."）。
func logHotCleanupColumnList(columns []string, prefix string) string {
	quoted := make([]string, len(columns))
	for i, column := range columns {
		quoted[i] = prefix + logHotCleanupQuoteIdentifier(column)
	}
	return strings.Join(quoted, ", ")
}

// logHotCleanupNullSafeEqualOp 返回对 NULL 安全的等值比较运算符。
func logHotCleanupNullSafeEqualOp() string {
	switch {
	case common.UsingLogDatabase(common.DatabaseTypePostgreSQL):
		return "IS NOT DISTINCT FROM"
	case common.UsingLogDatabase(common.DatabaseTypeMySQL):
		return "<=>"
	default:
		return "IS"
	}
}

// logHotCleanupRowMismatchQuery 构造“热表行在冷表不存在，或任一字段不同”的查询。
func logHotCleanupRowMismatchQuery(ctx context.Context, columns []string) *gorm.DB {
	op := logHotCleanupNullSafeEqualOp()
	conditions := []string{"a." + logHotCleanupQuoteIdentifier("id") + " = l." + logHotCleanupQuoteIdentifier("id")}
	for _, column := range columns {
		if column == "id" {
			continue
		}
		conditions = append(conditions,
			"a."+logHotCleanupQuoteIdentifier(column)+" "+op+" l."+logHotCleanupQuoteIdentifier(column))
	}
	return model.LOG_DB.WithContext(ctx).Table("logs AS l").
		Where("NOT EXISTS (SELECT 1 FROM " + model.LogArchiveTableName + " a WHERE " + strings.Join(conditions, " AND ") + ")")
}

// findLogHotCleanupDayMismatchIDs 返回某自然日热表与冷表整行不一致的少量热表 id。
func findLogHotCleanupDayMismatchIDs(ctx context.Context, columns []string, dayStart, dayEnd int64, limit int) ([]int64, error) {
	if limit <= 0 {
		limit = 20
	}
	var ids []int64
	err := logHotCleanupRowMismatchQuery(ctx, columns).
		Where("l.created_at >= ? AND l.created_at < ?", dayStart, dayEnd).
		Order("l."+logHotCleanupQuoteIdentifier("id")+" ASC").
		Limit(limit).
		Pluck("l."+logHotCleanupQuoteIdentifier("id"), &ids).Error
	if err != nil {
		return nil, fmt.Errorf("compare log rows for natural day [%d,%d): %w", dayStart, dayEnd, err)
	}
	return ids, nil
}

// findLogHotCleanupIDMismatchIDs 返回给定 id 集合中与冷表不一致的热表 id。
func findLogHotCleanupIDMismatchIDs(ctx context.Context, columns []string, ids []int, limit int) ([]int64, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if limit <= 0 {
		limit = 20
	}
	var mismatch []int64
	err := logHotCleanupRowMismatchQuery(ctx, columns).
		Where("l."+logHotCleanupQuoteIdentifier("id")+" IN ?", ids).
		Order("l."+logHotCleanupQuoteIdentifier("id")+" ASC").
		Limit(limit).
		Pluck("l."+logHotCleanupQuoteIdentifier("id"), &mismatch).Error
	if err != nil {
		return nil, fmt.Errorf("compare log rows by ids: %w", err)
	}
	return mismatch, nil
}

// verifyLogHotCleanupIDBatch 在删除每批热表行前再次按 id 做全字段校验：
// 只删除冷表中确实存在且完全一致的行，避免校验后新增/变更的行被误删。
func verifyLogHotCleanupIDBatch(ctx context.Context, columns []string, ids []int) error {
	mismatch, err := findLogHotCleanupIDMismatchIDs(ctx, columns, ids, 20)
	if err != nil {
		return err
	}
	if len(mismatch) > 0 {
		return logHotCleanupDayMismatchError{msg: fmt.Sprintf("log batch verify mismatch before delete: ids=%v", mismatch)}
	}
	return nil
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

// queryLogDayIDRange 返回热表某自然日的 id 下界/上界；当天无数据时返回 0,0。
// 拷贝和删除批次都先限定在 [minID,maxID] 内，避免按 id 排序时分页扫描热表
// 整个主键/索引范围再过滤 created_at。
func queryLogDayIDRange(ctx context.Context, dayStart, dayEnd int64) (minID int64, maxID int64, err error) {
	var row struct {
		MinID int64 `gorm:"column:min_id"`
		MaxID int64 `gorm:"column:max_id"`
	}
	if err := model.LOG_DB.WithContext(ctx).Table("logs").
		Select("COALESCE(MIN(id), 0) AS min_id, COALESCE(MAX(id), 0) AS max_id").
		Where("created_at >= ? AND created_at < ?", dayStart, dayEnd).
		Scan(&row).Error; err != nil {
		return 0, 0, fmt.Errorf("query log id range for day [%d,%d): %w", dayStart, dayEnd, err)
	}
	return row.MinID, row.MaxID, nil
}

// copyLogDayToArchive 把热表某个自然日的行幂等写入冷表（按 id 不重复）。
// 业务方迁移任务已写入的行不会重复，也不会被覆盖（NOT EXISTS + ON CONFLICT DO NOTHING）。
//
// 按 id 升序分批拷贝（每批 batchSize 行，批间独立提交），避免整日单条 INSERT ... SELECT
// 在 ~120 万行/日时造成超长事务 / WAL 峰值。拷贝循环内同样检查 06:00 截止：
// 到点返回 errLogHotCleanupDeadlineReached，由调用方保存断点后结束（不删、不 VACUUM）。
func copyLogDayToArchive(ctx context.Context, dayStart, dayEnd int64, batchSize int, nowFn func() int64, deadline int64, columns []string) error {
	columnList := logHotCleanupColumnList(columns, "")
	selectColumns := logHotCleanupColumnList(columns, "l.")
	prefix := "INSERT INTO " + model.LogArchiveTableName + " (" + columnList + ") SELECT " + selectColumns +
		" FROM logs l WHERE l.created_at >= ? AND l.created_at < ? AND l.id >= ? AND l.id <= ?" +
		" AND NOT EXISTS (SELECT 1 FROM " + model.LogArchiveTableName + " a WHERE a.id = l.id)"
	suffix := " ON CONFLICT (id) DO NOTHING"
	if common.UsingLogDatabase(common.DatabaseTypeMySQL) {
		prefix = "INSERT IGNORE INTO " + model.LogArchiveTableName + " (" + columnList + ") SELECT " + selectColumns +
			" FROM logs l WHERE l.created_at >= ? AND l.created_at < ? AND l.id >= ? AND l.id <= ?" +
			" AND NOT EXISTS (SELECT 1 FROM " + model.LogArchiveTableName + " a WHERE a.id = l.id)"
		suffix = ""
	}

	minID, maxID, err := queryLogDayIDRange(ctx, dayStart, dayEnd)
	if err != nil {
		return err
	}
	if minID == 0 || maxID == 0 {
		return nil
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
			Where("created_at >= ? AND created_at < ? AND id >= ? AND id <= ? AND id > ?", dayStart, dayEnd, minID, maxID, lastID).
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
// type 缺失视为 0），并且逐 id 比对全部列，任一字段不同也失败。
// 任一不一致即返回错误，调用方绝不删除。
func verifyLogDayHotEqualsCold(ctx context.Context, dayStart, dayEnd int64, columns []string) error {
	hot, err := queryLogDayStats(ctx, "logs", dayStart, dayEnd)
	if err != nil {
		return err
	}
	cold, err := queryLogDayStats(ctx, model.LogArchiveTableName, dayStart, dayEnd)
	if err != nil {
		return err
	}
	if hot != cold {
		reason := fmt.Sprintf(
			"log day verify mismatch date=%s hot=[count=%d quota=%d prompt=%d completion=%d claude_cache=%d sum_id=%d min_id=%d max_id=%d] "+
				"cold=[count=%d quota=%d prompt=%d completion=%d claude_cache=%d sum_id=%d min_id=%d max_id=%d]",
			model.LogStatsDateLowerBound(dayStart),
			hot.RowCount, hot.QuotaSum, hot.PromptTokensSum, hot.CompletionTokensSum, hot.ClaudeCacheTokensSum, hot.IdSum, hot.IdMin, hot.IdMax,
			cold.RowCount, cold.QuotaSum, cold.PromptTokensSum, cold.CompletionTokensSum, cold.ClaudeCacheTokensSum, cold.IdSum, cold.IdMin, cold.IdMax,
		)
		return logHotCleanupDayMismatchError{msg: reason}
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
		return logHotCleanupDayMismatchError{msg: fmt.Sprintf(
			"log day verify type count mismatch date=%s hot=%v cold=%v",
			model.LogStatsDateLowerBound(dayStart), hotTypes, coldTypes,
		)}
	}
	diffIDs, err := findLogHotCleanupDayMismatchIDs(ctx, columns, dayStart, dayEnd, 20)
	if err != nil {
		return err
	}
	if len(diffIDs) > 0 {
		return logHotCleanupDayMismatchError{msg: fmt.Sprintf(
			"log day full-row verify mismatch date=%s hot_ids=%v (cold missing or field differs)",
			model.LogStatsDateLowerBound(dayStart), diffIDs,
		)}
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

// selectLogDayBatchIDs 取该自然日 id 在 [minID,maxID] 内、id > afterID 的下一批热表 id（按 id 升序）。
func selectLogDayBatchIDs(ctx context.Context, dayStart, dayEnd, minID, maxID, afterID int64, limit int) ([]int, error) {
	if minID <= 0 || maxID <= 0 || maxID < minID || afterID >= maxID {
		return nil, nil
	}
	var ids []int
	err := model.LOG_DB.WithContext(ctx).Table("logs").
		Where("created_at >= ? AND created_at < ? AND id >= ? AND id <= ? AND id > ?", dayStart, dayEnd, minID, maxID, afterID).
		Order("id ASC").
		Limit(limit).
		Pluck("id", &ids).Error
	if err != nil {
		return nil, fmt.Errorf("select logs batch for delete [%d,%d) id=[%d,%d] after=%d: %w", dayStart, dayEnd, minID, maxID, afterID, err)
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

// latestLogCreatedBefore 返回热表中早于 before 的最新一条日志时间；没有则 0。
// 倒序清理用它从当前热窗边界前一自然日开始往回处理。
func latestLogCreatedBefore(ctx context.Context, before int64) (int64, error) {
	var latest int64
	err := model.LOG_DB.WithContext(ctx).Table("logs").
		Select("COALESCE(MAX(created_at), 0)").
		Where("created_at < ?", before).
		Scan(&latest).Error
	if err != nil {
		return 0, fmt.Errorf("find latest log before %d: %w", before, err)
	}
	return latest, nil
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
		DeletedRows:      deletedThisRun,
		VerifiedDays:     state.VerifiedDays,
		LastDay:          state.CurrentDate,
		Unfinished:       true,
		Vacuum:           vacuumStatus,
		Reason:           lagReason,
		AbnormalDays:     state.AbnormalDays,
		AbnormalDayCount: len(state.AbnormalDays),
		FinishedAt:       common.GetTimestamp(),
	}
	if err := model.FinishSystemTask(task.TaskID, runnerID, model.SystemTaskStatusSucceeded, result, lagReason); err != nil {
		logSystemTaskLockError(ctx, task, err)
	}
}

// runLogHotCleanupWithClock 是 handler 主体；时钟 / 冷表开关 / VACUUM 可注入便于测试
// （06:00 停止、开关关闭跳过、VACUUM 失败不阻塞结论）。
// 该入口默认允许删除（供已有单测使用）；生产 handler 使用 runLogHotCleanupWithOptions 并注入删除开关。
func runLogHotCleanupWithClock(ctx context.Context, task *model.SystemTask, runnerID string, nowFn func() int64, archiveAvailable func() bool, vacuumFn func(context.Context) (string, error)) {
	runLogHotCleanupWithOptions(ctx, task, runnerID, nowFn, archiveAvailable, func() bool { return true }, vacuumFn)
}

// runLogHotCleanupWithOptions 是热表归档清理任务主体：
//   - archiveAvailable=false 或 deleteEnabled=false 时跳过，不删除任何数据；
//   - 运行中删除开关被关闭时保存断点停止，不再删除、不执行 VACUUM。
func runLogHotCleanupWithOptions(ctx context.Context, task *model.SystemTask, runnerID string, nowFn func() int64, archiveAvailable func() bool, deleteEnabled func() bool, vacuumFn func(context.Context) (string, error)) {
	payload := LogHotCleanupPayload{}
	if err := task.DecodePayload(&payload); err != nil {
		failSystemTask(task, runnerID, err)
		return
	}
	batchSize := payload.BatchSize
	if batchSize < logHotCleanupMinBatchSize || batchSize > logHotCleanupMaxBatchSize {
		batchSize = logHotCleanupDefaultBatchSize
	}
	if deleteEnabled == nil {
		deleteEnabled = func() bool { return false }
	}

	// 冷表路由不可用（开关关闭或非 PG 日志库）时直接结束，不做任何清理。
	if archiveAvailable == nil || !archiveAvailable() {
		finishLogHotCleanupSkipped(task, runnerID, "log_archive_read_enabled is off")
		return
	}
	// 热表删除开关默认关闭：未开启时即使任务被手动/历史排队创建，也不删除热表数据。
	if !deleteEnabled() {
		finishLogHotCleanupSkipped(task, runnerID, "log_hot_delete_enabled is off")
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
	// 本轮从倒序扫描重新选日；若上次任务在日间断点，ScanBefore 会归零，先重新校验上次异常日期。
	if state.DayStart > 0 && !state.VerifyPassed && state.DeleteCursorID == 0 {
		state.DayStart = 0
		state.DayEnd = 0
		state.CurrentDate = ""
	}
	if state.DayStart == 0 {
		state.ScanBefore = 0
	}
	// 运行期间保持 unfinished=true（只在本窗口真正 done 时清 false）：
	// 任何中途失败/崩溃/lock lost 后，最新任务行上仍有可恢复断点。
	state.Unfinished = true
	if state.Phase == "" {
		state.Phase = logHotCleanupPhaseVerify
	}
	columns, err := logHotCleanupSharedColumns(ctx)
	if err != nil {
		failSystemTask(task, runnerID, err)
		return
	}
	if err := model.EnsureLogArchiveStateTables(model.LOG_DB); err != nil {
		failSystemTask(task, runnerID, fmt.Errorf("ensure log archive state tables: %w", err))
		return
	}
	if logHotCleanupStateError(ctx, task, runnerID, state) {
		return
	}
	// 上线前已手工迁移到冷表的历史日期先标记 ready，避免状态表首次有记录后被路由回空热表。
	if state.DayStart == 0 && state.Phase == logHotCleanupPhaseVerify {
		if err := model.SeedLogArchiveDaysReadyForExistingArchive(ctx); err != nil {
			failSystemTask(task, runnerID, fmt.Errorf("seed log_archive_days from existing archive: %w", err))
			return
		}
	}
	// 归档前一次性校验：VIP 日/小时统计表必须已覆盖到最早待归档自然日，
	// 否则删完热表后历史 VIP 统计无法补齐。校验不通过时本次跳过归档清理。
	if state.DayStart == 0 && state.Phase == logHotCleanupPhaseVerify {
		coverage := model.CheckLogArchiveVipCoverage()
		if !coverage.OK {
			reason := fmt.Sprintf("vip stats coverage does not reach earliest archive day %s (daily start=%s, hourly start=%s); backfill vip stats before archiving",
				coverage.EarliestArchiveDay, coverage.DailyStatsStart, coverage.HourlyStatsStart)
			logger.LogWarn(ctx, "system task log_hot_cleanup blocked: "+reason)
			finishLogHotCleanupSkipped(task, runnerID, reason)
			return
		}
	}

	var deletedThisRun int64
	for state.Phase != logHotCleanupPhaseDone && state.Phase != logHotCleanupPhaseVacuum {
		if err := ctx.Err(); err != nil {
			logSystemTaskLockError(ctx, task, err)
			return
		}
		// 运行中冷表开关或热表删除开关被关闭：立即停止并保存断点，不再删除，也不 VACUUM。
		if archiveAvailable == nil || !archiveAvailable() {
			finishLogHotCleanupUnfinished(ctx, task, runnerID, state, deletedThisRun, false, "", vacuumFn)
			return
		}
		if !deleteEnabled() {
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

		// 1. 选日期：继续断点日期，或从热窗前一自然日往旧倒序取最新一条过期日志所在自然日。
		if state.DayStart == 0 {
			scanBefore := hotStart
			if state.ScanBefore > 0 && state.ScanBefore < scanBefore {
				scanBefore = state.ScanBefore
			}
			latest, err := latestLogCreatedBefore(ctx, scanBefore)
			if err != nil {
				failSystemTask(task, runnerID, err)
				return
			}
			if latest == 0 || latest >= scanBefore {
				state.Phase = logHotCleanupPhaseDone
				break
			}
			state.DayStart = model.LogDayStartUnix(latest)
			state.DayEnd = state.DayStart + model.LogSecondsPerDay
			state.VerifyPassed = false
			state.DeleteCursorID = 0
			state.CurrentDate = model.LogStatsDateLowerBound(state.DayStart)
			// 落后检测：仍按最早过期日是否早于 hotStart-1天 判断是否存在多日积压。
			if !state.LagAlert {
				earliest, err := earliestLogCreatedBefore(ctx, hotStart)
				if err != nil {
					failSystemTask(task, runnerID, err)
					return
				}
				if earliest > 0 && earliest < hotStart-model.LogSecondsPerDay {
					state.LagAlert = true
					logger.LogWarn(ctx, fmt.Sprintf("system task log_hot_cleanup lag: %s earliest=%d hotStart=%d",
						logHotCleanupLagReasonBacklog, earliest, hotStart))
					if logHotCleanupStateError(ctx, task, runnerID, state) {
						return
					}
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
			// 热表当天数据已不存在：检查冷表是否已有该日数据。
			// 冷表有数据时按校验可读后标记 ready，避免该日未 ready 被路由回空热表而查不到；
			// 冷表也没有数据（空白日）则只推进游标跳过。
			coldCount, err := countLogDayRows(ctx, model.LogArchiveTableName, state.DayStart, state.DayEnd)
			if err != nil {
				failSystemTask(task, runnerID, err)
				return
			}
			if coldCount > 0 {
				if verifyErr := model.VerifyLogArchiveDayCompleteness(state.DayStart); verifyErr != nil {
					addLogHotCleanupAbnormalDay(&state, state.CurrentDate, verifyErr.Error())
					logger.LogWarn(ctx, fmt.Sprintf("system task log_hot_cleanup abnormal day skipped date=%s: %s",
						state.CurrentDate, verifyErr.Error()))
				} else if err := model.MarkLogArchiveDayReady(ctx, state.DayStart); err != nil {
					failSystemTask(task, runnerID, fmt.Errorf("mark archive day ready [%d,%d): %w", state.DayStart, state.DayEnd, err))
					return
				}
			}
			state.ScanBefore = state.DayStart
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
			if err := copyLogDayToArchive(ctx, state.DayStart, state.DayEnd, batchSize, nowFn, deadline, columns); err != nil {
				if errors.Is(err, errLogHotCleanupDeadlineReached) {
					// 拷贝到 06:00 截止：保存断点，以成功（未完成）结束，次日继续（幂等重拷）；
					// 若本窗口此前已删除过数据，照样执行 VACUUM。
					finishLogHotCleanupUnfinished(ctx, task, runnerID, state, deletedThisRun, true, logHotCleanupLagReasonDeadline, vacuumFn)
					return
				}
				failSystemTask(task, runnerID, err)
				return
			}
			if err := verifyLogDayHotEqualsCold(ctx, state.DayStart, state.DayEnd, columns); err != nil {
				var mismatch logHotCleanupDayMismatchError
				if errors.As(err, &mismatch) {
					// 已 ready 的日期说明冷表副本已校验完整，当前热表只是残留行；
					// 不把整天判为异常，进入删除阶段，由按批校验只删除与冷表一致的行。
					if ready, hasState := model.LogArchiveDayReadyStatus(state.DayStart); hasState && ready {
						logger.LogWarn(ctx, fmt.Sprintf("system task log_hot_cleanup ready day residual hot rows date=%s: %s",
							state.CurrentDate, mismatch.Error()))
					} else {
						// 数据核对不一致：跳过当天（不标 ready、不删热表），记录异常原因继续处理其他日期。
						abnormal := LogHotCleanupAbnormalDay{Date: state.CurrentDate, Reason: mismatch.Error()}
						addLogHotCleanupAbnormalDay(&state, abnormal.Date, abnormal.Reason)
						logger.LogWarn(ctx, fmt.Sprintf("system task log_hot_cleanup abnormal day skipped date=%s: %s",
							abnormal.Date, abnormal.Reason))
						state.ScanBefore = state.DayStart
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
				} else {
					// 基础设施错误（数据库查询失败等）：仍然失败停机，避免把整段日期误判为异常。
					state.Unfinished = false
					_ = model.UpdateSystemTaskState(task.TaskID, runnerID, state)
					failSystemTask(task, runnerID, err)
					return
				}
			}
			// 整日校验通过：该日冷表副本完整，先标记 ready 再删除热表。
			// 查询路由只信任 ready 的日期，未 ready 前继续读热表，消除归档空档。
			if err := model.MarkLogArchiveDayReady(ctx, state.DayStart); err != nil {
				failSystemTask(task, runnerID, fmt.Errorf("mark archive day ready [%d,%d): %w", state.DayStart, state.DayEnd, err))
				return
			}
			state.VerifyPassed = true
			state.Phase = logHotCleanupPhaseDelete
			if logHotCleanupStateError(ctx, task, runnerID, state) {
				return
			}
		} else {
			// 断点恢复时为已验证通过的日期补上 ready 标记（幂等），兼容升级前的旧断点。
			if err := model.MarkLogArchiveDayReady(ctx, state.DayStart); err != nil {
				failSystemTask(task, runnerID, fmt.Errorf("mark archive day ready [%d,%d): %w", state.DayStart, state.DayEnd, err))
				return
			}
		}

		// 5. 按 id 分批删除该自然日热表数据，批间检查 06:00 与冷表开关。
		minID, maxID, err := queryLogDayIDRange(ctx, state.DayStart, state.DayEnd)
		if err != nil {
			failSystemTask(task, runnerID, err)
			return
		}
		for {
			if err := ctx.Err(); err != nil {
				logSystemTaskLockError(ctx, task, err)
				return
			}
			if archiveAvailable == nil || !archiveAvailable() {
				finishLogHotCleanupUnfinished(ctx, task, runnerID, state, deletedThisRun, false, "", vacuumFn)
				return
			}
			if !deleteEnabled() {
				finishLogHotCleanupUnfinished(ctx, task, runnerID, state, deletedThisRun, false, "", vacuumFn)
				return
			}
			ids, err := selectLogDayBatchIDs(ctx, state.DayStart, state.DayEnd, minID, maxID, state.DeleteCursorID, batchSize)
			if err != nil {
				failSystemTask(task, runnerID, err)
				return
			}
			if len(ids) == 0 {
				// 当天清理完成：清掉已选日期，倒序扫描继续处理更早的过期日。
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
			if err := verifyLogHotCleanupIDBatch(ctx, columns, ids); err != nil {
				var mismatch logHotCleanupDayMismatchError
				if errors.As(err, &mismatch) {
					if ready, hasState := model.LogArchiveDayReadyStatus(state.DayStart); hasState && ready {
						// 已 ready 日期的残留热表行：跳过当前不一致批次（推进游标），
						// 继续删除后面与冷表一致的热表批次，避免剩余热表行永远无人清理。
						logger.LogWarn(ctx, fmt.Sprintf("system task log_hot_cleanup ready day residual batch skipped date=%s ids=%v: %s",
							state.CurrentDate, ids, mismatch.Error()))
						state.DeleteCursorID = int64(ids[len(ids)-1])
						if logHotCleanupStateError(ctx, task, runnerID, state) {
							return
						}
						continue
					}
					// 待删批次与冷表不一致：记录异常日并跳过该日剩余删除，不删除不一致行。
					addLogHotCleanupAbnormalDay(&state, state.CurrentDate, mismatch.Error())
					logger.LogWarn(ctx, fmt.Sprintf("system task log_hot_cleanup abnormal day skipped date=%s: %s",
						state.CurrentDate, mismatch.Error()))
					state.ScanBefore = state.DayStart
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
				// 基础设施错误：保留当前断点（Unfinished=true、VerifyPassed、DeleteCursorID），
				// 下次任务从当前批次继续尝试删除。
				if logHotCleanupStateError(ctx, task, runnerID, state) {
					return
				}
				failSystemTask(task, runnerID, err)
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
	// 过期授信快照清理已拆到独立任务 credit_snapshot_cleanup，不随本任务停用。
	vacuumStatus := "skipped"
	if state.Phase == logHotCleanupPhaseVacuum || deletedThisRun > 0 || state.DeletedRows > 0 {
		state.Phase = logHotCleanupPhaseVacuum
		if logHotCleanupStateError(ctx, task, runnerID, state) {
			return
		}
		if archiveAvailable == nil || !archiveAvailable() || !deleteEnabled() {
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
		DeletedRows:      deletedThisRun,
		VerifiedDays:     state.VerifiedDays,
		LastDay:          state.CurrentDate,
		Unfinished:       false,
		Vacuum:           vacuumStatus,
		Reason:           lagReason,
		AbnormalDays:     state.AbnormalDays,
		AbnormalDayCount: len(state.AbnormalDays),
		FinishedAt:       common.GetTimestamp(),
	}
	if err := model.FinishSystemTask(task.TaskID, runnerID, model.SystemTaskStatusSucceeded, result, lagReason); err != nil {
		logSystemTaskLockError(ctx, task, err)
	}
}
