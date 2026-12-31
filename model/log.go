package model

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"math"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/QuantumNous/new-api/types"

	"github.com/gin-gonic/gin"

	"golang.org/x/sync/singleflight"

	"gorm.io/gorm"
)

func applyExplicitLogTextFilter(tx *gorm.DB, column string, value string) (*gorm.DB, error) {
	if value == "" {
		return tx, nil
	}
	if strings.Contains(value, "%") {
		condition, pattern, err := buildLogLikeCondition(column, value)
		if err != nil {
			return nil, err
		}
		return tx.Where(condition, pattern), nil
	}
	return tx.Where(column+" = ?", value), nil
}

func ApplyExplicitLogTextFilter(tx *gorm.DB, column string, value string) (*gorm.DB, error) {
	return applyExplicitLogTextFilter(tx, column, value)
}

// applyLogUsernameFilter 与 applyExplicitLogTextFilter 语义一致，只是在精确匹配路径上
// 额外去 users 表按 display_name 反查，让"输入 username 或显示名称都能查到同一个用户"。
// logs 表只存了 username 快照，没有 display_name 列，只能通过 users 表反查出对应 username 集合再 IN。
// 用户显式输入 % 通配符时保持模糊匹配语义不变（display_name 反查在这种高级用法下跳过）。
func applyLogUsernameFilter(tx *gorm.DB, column string, value string) (*gorm.DB, error) {
	if value == "" {
		return tx, nil
	}
	if strings.Contains(value, "%") {
		condition, pattern, err := buildLogLikeCondition(column, value)
		if err != nil {
			return nil, err
		}
		return tx.Where(condition, pattern), nil
	}
	usernames := resolveLogUsernameCandidates(value)
	if len(usernames) <= 1 {
		return tx.Where(column+" = ?", value), nil
	}
	return tx.Where(column+" IN ?", usernames), nil
}

func ApplyLogUsernameFilter(tx *gorm.DB, column string, value string) (*gorm.DB, error) {
	return applyLogUsernameFilter(tx, column, value)
}

// resolveLogUsernameCandidates 返回一个 username 集合：至少包含入参本身，
// 若主库 users 表中有 display_name 与之精确相等的其他用户，也把它们的 username 一并加入。
// 主库查询失败时静默降级为只返回入参本身，不影响日志过滤主流程。
func resolveLogUsernameCandidates(value string) []string {
	result := []string{value}
	if DB == nil {
		return result
	}
	var displayMatched []string
	if err := DB.Model(&User{}).
		Where("display_name = ?", value).
		Pluck("username", &displayMatched).Error; err != nil {
		return result
	}
	if len(displayMatched) == 0 {
		return result
	}
	seen := map[string]struct{}{value: {}}
	for _, name := range displayMatched {
		if name == "" {
			continue
		}
		if _, has := seen[name]; has {
			continue
		}
		seen[name] = struct{}{}
		result = append(result, name)
	}
	return result
}

func buildLogLikeCondition(column string, value string) (string, string, error) {
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		pattern, err := sanitizeClickHouseLikePattern(value)
		if err != nil {
			return "", "", err
		}
		return column + " LIKE ?", pattern, nil
	}

	pattern, err := sanitizeLikePattern(value)
	if err != nil {
		return "", "", err
	}
	return column + " LIKE ? ESCAPE '!'", pattern, nil
}

func sanitizeClickHouseLikePattern(input string) (string, error) {
	input = strings.ReplaceAll(input, `\`, `\\`)
	input = strings.ReplaceAll(input, `_`, `\_`)

	if err := validateLikePattern(input); err != nil {
		return "", err
	}
	return input, nil
}

type Log struct {
	Id               int     `json:"id" gorm:"index:idx_user_id_id,priority:2"`
	UserId           int     `json:"user_id" gorm:"index:idx_user_id_id,priority:1"`
	CreatedAt        int64   `json:"created_at" gorm:"bigint;index:idx_created_at_type"`
	Type             int     `json:"type" gorm:"index:idx_created_at_type"`
	Content          string  `json:"content"`
	Username         string  `json:"username"`
	TokenName        string  `json:"token_name" gorm:"index"`
	ModelName        string  `json:"model_name"`
	Quota            int     `json:"quota" gorm:"default:0"`
	BeforeQuota      *int64  `json:"before_quota,omitempty"`
	AfterQuota       *int64  `json:"after_quota,omitempty"`
	OperationType    *string `json:"operation_type,omitempty" gorm:"type:varchar(32)"`
	QuotaType        *string `json:"quota_type,omitempty" gorm:"type:varchar(16)"`
	PromptTokens     int     `json:"prompt_tokens" gorm:"default:0"`
	CompletionTokens int     `json:"completion_tokens" gorm:"default:0"`
	// ClaudeCacheTokens 是这条日志的 Claude 语义请求需要补加的缓存 token 总量
	// （缓存读 + 缓存写）。写入时从 other 的 map 直接算出落列，统计查询因此
	// 只需 SUM 这一列，不必再解析 other 里的 JSON。
	//
	// 口径见 ClaudeCacheTokensFromOther：read + write，write 优先
	// cache_write_tokens，否则取 max(cache_creation_tokens, 5m + 1h)，负数归零，
	// 单字段与合计都钳在 claudeCacheTokenMax。历史行为 0（未回填前不参与统计）。
	ClaudeCacheTokens int64  `json:"claude_cache_tokens" gorm:"default:0"`
	UseTime           int    `json:"use_time" gorm:"default:0"`
	IsStream          bool   `json:"is_stream"`
	ChannelId         int    `json:"channel" gorm:"index"`
	ChannelName       string `json:"channel_name" gorm:"->"`
	TokenId           int    `json:"token_id" gorm:"default:0"`
	Group             string `json:"group"`
	Ip                string `json:"ip"`
	RequestId         string `json:"request_id,omitempty" gorm:"type:varchar(64);index:idx_logs_request_id"`
	UpstreamRequestId string `json:"upstream_request_id,omitempty" gorm:"type:varchar(128)"`
	Other             string `json:"other"`
	// AccountId 由 sub2api 侧对账任务回填：sub2api usage_logs.account_id。
	// 未同步 / 非 sub2api 渠道 / 上游未选到号 时为 0。
	AccountId int64 `json:"account_id" gorm:"default:0;index:idx_logs_account_id"`
	// RechargeInputAmount 记录管理员在前端「调整额度」页面实际填写的金额（人民币 ¥）。
	// 仅在 action=add_quota + mode=add 时写入；其他场景为 NULL。
	RechargeInputAmount *float64 `json:"recharge_input_amount,omitempty" gorm:"default:NULL"`
	// RechargeAfterRatioAmount 记录按充值比例换算之后的金额（人民币 ¥），即 RechargeInputAmount / ratio。
	// 仅在 action=add_quota + mode=add 时写入；其他场景为 NULL。
	RechargeAfterRatioAmount *float64 `json:"recharge_after_ratio_amount,omitempty" gorm:"default:NULL"`
}

// don't use iota, avoid change log type value
const (
	LogTypeUnknown = 0
	LogTypeTopup   = 1
	LogTypeConsume = 2
	LogTypeManage  = 3
	LogTypeSystem  = 4
	LogTypeError   = 5
	LogTypeRefund  = 6
	LogTypeLogin   = 7
	LogTypeAsset   = 8
)

// OperationType 子类型标记：用于在 LogTypeManage 等大类下进一步区分具体业务动作。
// 写入到 logs.operation_type 列，未标记的历史/其他日志为 NULL。
// QuotaType 进一步区分「调整额度（add / subtract 模式）」的来源分类：充值 / 赠送 / 授信 / 回款。
// override 模式是覆盖语义、没有「充值了多少」的概念，留 NULL。
const (
	OperationTypeQuota = "额度" // 管理员调整用户额度（add / subtract / override）
	QuotaTypeRecharge  = "充值"
	QuotaTypeGift      = "赠送"
	QuotaTypeCredit    = "授信" // 换算规则同充值，但在日志与报表中单独统计
	// QuotaTypeRepayment 是「授信回款」记账日志：只登记客户还款金额（logs.recharge_input_amount），
	// 不改变用户额度（quota 恒为 0），因此不走 add_quota 流程，由充值-授信统计页的回款操作写入。
	QuotaTypeRepayment = "回款"
)

// ManageQuotaAddTypes 返回「调整额度-add 模式」允许的 quota_type 取值。
// 回款不在其中：它只记账不加额度，由专门的回款接口写入。
func ManageQuotaAddTypes() []string {
	return []string{QuotaTypeRecharge, QuotaTypeGift, QuotaTypeCredit}
}

// ManageQuotaSubtractTypes 返回「调整额度-subtract 模式」允许的 quota_type 取值。
//
// 减少额度时登记类型，是为了让金额口径能算出净额：减少会写一条
// recharge_input_amount 为负的日志，于是 ManageQuotaAmountsSelect 的
// SUM(CASE WHEN quota_type = ...) 直接得到「充值 - 退款」的净值，
// 所有读这些口径的报表（新用户统计、充值-授信统计、邀请人/推广统计、
// daily_summary 累计列）都不需要各自再减一次退款。
//
// 取值与 add 一致：回款不在其中（它只记账、不改额度）。
func ManageQuotaSubtractTypes() []string {
	return []string{QuotaTypeRecharge, QuotaTypeGift, QuotaTypeCredit}
}

// NetQuotaSumTypes 返回"净消耗"统计涉及的日志 type 列表。
// 视频等异步任务在完成时若实际扣费小于预扣，会写一条 LogTypeRefund 抵消差额；
// 因此运营向的消耗统计需要同时纳入 LogTypeConsume 和 LogTypeRefund，再靠符号累加。
func NetQuotaSumTypes() []int {
	return []int{LogTypeConsume, LogTypeRefund}
}

// NetQuotaSumExpr 返回"净消耗"求和 SQL 表达式（不含别名）：
//
//	COALESCE(SUM(CASE WHEN type=LogTypeConsume THEN quota
//	                  WHEN type=LogTypeRefund  THEN -quota END), 0)
//
// 调用方需自行在 WHERE 中限定 type IN NetQuotaSumTypes()，
// 并配合 request_count/tokens 的 type=LogTypeConsume 过滤（退款日志不算新请求、tokens 恒为 0）。
// CASE WHEN 是 SQL 标准语法，SQLite/MySQL/PostgreSQL 均支持。
func NetQuotaSumExpr() string {
	return fmt.Sprintf(
		"COALESCE(SUM(CASE WHEN type = %d THEN quota WHEN type = %d THEN -quota ELSE 0 END), 0)",
		LogTypeConsume, LogTypeRefund,
	)
}

// ManageQuotaAmountTypes 返回参与「管理员调整额度」金额聚合的 quota_type 取值。
// 四个口径都把管理员录入金额写在 logs.recharge_input_amount（赠送按 1:1 入账，金额仍然登记），
// 回款只记账不加额度，但同样复用这一列。
func ManageQuotaAmountTypes() []string {
	return []string{QuotaTypeRecharge, QuotaTypeCredit, QuotaTypeGift, QuotaTypeRepayment}
}

// ManageQuotaAmountsSelect 构造「管理员调整额度」按来源拆分的金额聚合 SELECT 片段
// （已含 user_id，配合 GROUP BY user_id 使用），以及对应的占位符参数。
//
// 充值 / 授信 / 赠送 / 回款共用 logs.recharge_input_amount 列、靠 quota_type 区分，
// 一次扫描即可产出四个口径。
//
// 产出的是**净额**：subtract 模式写入的 recharge_input_amount 为负数，
// 因此 SUM 自然等于「加的 - 减的」。例如今天充值 100、明天减少 50，
// 两天合计为 50，不需要调用方再单独扣减退款。
//
// 调用方需自行在 WHERE 中限定 type = LogTypeManage、operation_type = OperationTypeQuota、
// quota_type IN ManageQuotaAmountTypes() 以及时间窗。
//
// withLastRechargeAt = true 时额外产出 last_recharge_at —— 只看充值，其余口径不参与，
// 以免改变「最后一次充值时间」列的既有含义。注意减少额度的日志也带 quota_type=充值，
// 同样会参与 MAX，即「最后一次充值相关操作」的时间。
// CASE WHEN 是 SQL 标准语法，SQLite/MySQL/PostgreSQL 均支持。
func ManageQuotaAmountsSelect(withLastRechargeAt bool) (string, []interface{}) {
	expr := "user_id, " +
		"COALESCE(SUM(CASE WHEN quota_type = ? THEN recharge_input_amount ELSE 0 END), 0) AS total_recharge, " +
		"COALESCE(SUM(CASE WHEN quota_type = ? THEN recharge_input_amount ELSE 0 END), 0) AS total_credit, " +
		"COALESCE(SUM(CASE WHEN quota_type = ? THEN recharge_input_amount ELSE 0 END), 0) AS total_gift, " +
		"COALESCE(SUM(CASE WHEN quota_type = ? THEN recharge_input_amount ELSE 0 END), 0) AS total_repayment"
	args := []interface{}{QuotaTypeRecharge, QuotaTypeCredit, QuotaTypeGift, QuotaTypeRepayment}
	if withLastRechargeAt {
		expr += ", COALESCE(MAX(CASE WHEN quota_type = ? THEN created_at END), 0) AS last_recharge_at"
		args = append(args, QuotaTypeRecharge)
	}
	return expr, args
}

// claudeCacheTokenMax 是单条日志、以及按用户合计的缓存 token 上限（2^53）。
// 超过它的值按上限处理：token 计数不可能到这个量级，钳制能保证 SUM 不溢出。
const claudeCacheTokenMax = int64(1 << 53)

// ClaudeCacheTokensFromOtherMap 从写日志前已经构造好的 other map 直接算出缓存
// token 总量，避免把同一个 map 序列化成 JSON 再解析一遍。口径与
// ClaudeCacheTokensFromOther 相同：read + write，write 优先 cache_write_tokens，
// 否则取 max(cache_creation_tokens, 5m + 1h)，负数归零，单值合计都钳在
// claudeCacheTokenMax。
func ClaudeCacheTokensFromOtherMap(other map[string]interface{}) int64 {
	if len(other) == 0 {
		return 0
	}
	semantic, _ := other["usage_semantic"].(string)
	isClaude, _ := other["claude"].(bool)
	if semantic != "anthropic" && !isClaude {
		return 0
	}
	read := claudeTokenFromMap(other["cache_tokens"])
	if read < 0 {
		read = 0
	}
	write := claudeTokenFromMap(other["cache_write_tokens"])
	if write <= 0 {
		creation := claudeTokenFromMap(other["cache_creation_tokens"])
		split := claudeTokenFromMap(other["cache_creation_tokens_5m"]) +
			claudeTokenFromMap(other["cache_creation_tokens_1h"])
		if split > creation {
			write = split
		} else {
			write = creation
		}
	}
	if write < 0 {
		write = 0
	}
	if total := read + write; total < claudeCacheTokenMax {
		return total
	}
	return claudeCacheTokenMax
}

// claudeTokenFromMap 把 other map 里的一个值容错转成 token 数。
// 写入侧的类型不固定（int / int64 / float64 / json.Number / 数字字符串都可能），
// 非数字、非整数语义的值一律按 0 处理；超出 ±claudeCacheTokenMax 也归 0，
// 避免累加时溢出。
func claudeTokenFromMap(value interface{}) int64 {
	var token int64
	switch v := value.(type) {
	case nil:
		return 0
	case int:
		token = int64(v)
	case int8:
		token = int64(v)
	case int16:
		token = int64(v)
	case int32:
		token = int64(v)
	case int64:
		token = v
	case uint:
		if uint64(v) > uint64(math.MaxInt64) {
			return 0
		}
		token = int64(v)
	case uint8:
		token = int64(v)
	case uint16:
		token = int64(v)
	case uint32:
		token = int64(v)
	case uint64:
		if v > uint64(math.MaxInt64) {
			return 0
		}
		token = int64(v)
	case float32:
		return claudeTokenFromFloat(float64(v))
	case float64:
		return claudeTokenFromFloat(v)
	case json.Number:
		// 与 gjson 的口径对齐：整数字面量精确解析，带小数/指数的按浮点向零截断。
		if parsed, err := strconv.ParseInt(v.String(), 10, 64); err == nil {
			token = parsed
			break
		}
		asFloat, err := strconv.ParseFloat(v.String(), 64)
		if err != nil {
			return 0
		}
		return claudeTokenFromFloat(asFloat)
	case string:
		// 数字字符串：只接受可选负号 + 纯数字（"12.9"/"12abc"/" 12" 都是 0），
		// 与 gjson 对字符串字段的 parseInt 口径一致。
		digits := strings.TrimPrefix(v, "-")
		if digits == "" {
			return 0
		}
		for _, r := range digits {
			if r < '0' || r > '9' {
				return 0
			}
		}
		parsed, err := strconv.ParseInt(v, 10, 64)
		if err != nil {
			return 0
		}
		token = parsed
	default:
		return 0
	}
	if token > claudeCacheTokenMax || token < -claudeCacheTokenMax {
		return claudeTokenClamp(token)
	}
	return token
}

// claudeTokenFromFloat 把浮点值向零截断；NaN 与 1e400 这类越界值按上限处理。
func claudeTokenFromFloat(value float64) int64 {
	if math.IsNaN(value) {
		return 0
	}
	if value > float64(claudeCacheTokenMax) {
		return claudeCacheTokenMax
	}
	if value < -float64(claudeCacheTokenMax) {
		return -claudeCacheTokenMax
	}
	return int64(value)
}

// ClaudeCacheTokensFromOther 解析 logs.other 中 Claude 语义请求需要补加的缓存 token 总量（读 + 写）。
//
// 上游语义差异：OpenAI 系 API 的 input_tokens（→logs.prompt_tokens）已包含缓存读取；
// Anthropic 系 API 的 input_tokens 是净输入，缓存读取（cache_tokens）与缓存写入
// （cache_write_tokens，即 cache_creation 归一化总量）单独记账。因此只有 Claude 语义
// 的请求需要把缓存 token 补进"总 token 数"口径，OpenAI 语义请求直接返回 0，否则会重复计数。
//
// ⛔ 这里只做「解析成 map」，取值全部交给 ClaudeCacheTokensFromOtherMap：写入路径
// （从 map 直接算）和回填/展示路径（从 JSON 字符串算）共用同一套类型与越界规则，
// 两条路径不会对同一行给出不同的值。
//
// 早先用 gjson 逐字段取值的版本不能回来了：gjson 的 Int() 没有溢出检查，
// 9223372036854775808 会回绕成负数、true 会变成 1，与写入路径分叉。
// 代价是这里比 gjson 慢（每次多一次 JSON 解析），但日志列表每页几十行、
// 回填不在热路径，可以接受。
func ClaudeCacheTokensFromOther(other string) int64 {
	var fields map[string]interface{}
	if err := common.UnmarshalJsonStr(other, &fields); err != nil {
		return 0
	}
	return ClaudeCacheTokensFromOtherMap(fields)
}

// claudeTokenClamp 把单个缓存 token 值钳在 ±claudeCacheTokenMax。
//
// 钳制放在取值处而不是只放在合计处：字段之间要先相加（5m + 1h、read + write），
// 不先钳制的话两个接近 int64 上限的值一相加就回绕成负数。
// 写入路径的 map 取值（claudeTokenFromMap）用同一套规则，保证落库值与回填值一致。
func claudeTokenClamp(value int64) int64 {
	switch {
	case value > claudeCacheTokenMax:
		return claudeCacheTokenMax
	case value < -claudeCacheTokenMax:
		return -claudeCacheTokenMax
	default:
		return value
	}
}

// SumClaudeCacheTokensByUsers 计算给定时间窗口内（startTs/endTs 传 0 表示不限）
// 指定用户集合（userIDs 为空表示全部 user_id>0）的 Claude 语义请求
// 需要补加的缓存 token 总量，按 user_id 分组返回。
//
// 直接 SUM 写入时落好的 logs.claude_cache_tokens：没有任何 JSON 解析，过滤条件
// 只剩 type / 时间窗 / user_id。非 Claude 语义的行这一列就是 0，所以不再需要
// 按 other 里的标记粗筛。
//
// ⚠️ 历史行这一列是 0（未回填前不参与统计），所以上线后的统计从生效时刻起准确，
// 历史区间会偏小；需要时用 BackfillClaudeCacheTokens 手动补。
func SumClaudeCacheTokensByUsers(startTs, endTs int64, userIDs []int) (map[int]int64, error) {
	result := make(map[int]int64)
	tx := LOG_DB.Model(&Log{}).
		Where("type = ?", LogTypeConsume).
		Where("user_id > 0")
	if startTs > 0 {
		tx = tx.Where("created_at >= ?", startTs)
	}
	if endTs > 0 {
		tx = tx.Where("created_at <= ?", endTs)
	}
	if len(userIDs) > 0 {
		tx = tx.Where("user_id IN ?", userIDs)
	}
	limit := strconv.FormatInt(claudeCacheTokenMax, 10)
	totalExpr := claudeCacheTokensSumExpr(limit)
	var rows []struct {
		UserId int
		Total  int64
	}
	if err := tx.
		Select("user_id, " + totalExpr + " AS total").
		Group("user_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	for _, r := range rows {
		result[r.UserId] = r.Total
	}
	return result, nil
}

// claudeCacheTokensSumExpr 返回「按用户合计缓存 token」的 SQL 表达式，结果已钳到
// claudeCacheTokenMax。
//
// 每个方言的溢出处理都不一样，不能只写一个 MIN/LEAST 了事：
//   - PostgreSQL：SUM(bigint) 本身是 numeric，不会溢出，钳制后再收窄成 bigint；
//   - MySQL：SUM 返回 DECIMAL，同样宽于 int64；
//   - SQLite：SUM 是整数累加，1024 行 × 2^53 就会报 integer overflow —— 用 TOTAL()
//     在 REAL 里累加（2^53 以内精确），钳制后再转回整数；
//   - ClickHouse：SUM(Int64) 同样会溢出，先升到 Int128 累加再钳制。
func claudeCacheTokensSumExpr(limit string) string {
	switch {
	case common.UsingLogDatabase(common.DatabaseTypePostgreSQL):
		return "CAST(LEAST(COALESCE(SUM(claude_cache_tokens), 0), " + limit + ") AS BIGINT)"
	case common.UsingLogDatabase(common.DatabaseTypeMySQL):
		return "LEAST(COALESCE(SUM(claude_cache_tokens), 0), " + limit + ")"
	case common.UsingLogDatabase(common.DatabaseTypeClickHouse):
		return "toInt64(least(sum(toInt128(claude_cache_tokens)), toInt128(" + limit + ")))"
	default:
		return "CAST(MIN(TOTAL(claude_cache_tokens), " + limit + ") AS INTEGER)"
	}
}

// claudeCacheBackfillRunning 保证同一进程内只有一个回填在跑（1 = 正在跑）。
// ⚠️ 这只是进程内的防重入；多实例部署时并不构成全局互斥，需要外部协调。
var claudeCacheBackfillRunning int32

// BackfillClaudeCacheTokens 分批把历史日志的 claude_cache_tokens 补上。
//
// 只扫 claude_cache_tokens = 0 且 other 带 Claude 标记的行，按 id 游标前进，
// 每批一个事务；UPDATE 自带 claude_cache_tokens = 0 条件，已有非零值的行不会被
// 覆盖，返回的是实际影响行数（每批提交成功后才累计）。
// 不自动运行：由调用方（例如一个 AdminAuth 保护的接口）显式触发。
//
// ⚠️ 单进程防重入，不是跨实例互斥。
func BackfillClaudeCacheTokens(batchSize int, progress func(scanned, written int64)) (int64, error) {
	if !atomic.CompareAndSwapInt32(&claudeCacheBackfillRunning, 0, 1) {
		return 0, errors.New("claude cache token backfill is already running")
	}
	defer atomic.StoreInt32(&claudeCacheBackfillRunning, 0)
	if batchSize <= 0 {
		batchSize = 1000
	}
	var (
		cursor  int64
		scanned int64
		written int64
	)
	for {
		var rows []struct {
			Id    int64
			Other string
		}
		if err := LOG_DB.Model(&Log{}).
			Where("claude_cache_tokens = 0").
			Where("id > ?", cursor).
			Where("other LIKE ? OR other LIKE ?", `%"usage_semantic":"anthropic"%`, `%"claude":true%`).
			Order("id").
			Limit(batchSize).
			Select("id, other").
			Scan(&rows).Error; err != nil {
			return written, err
		}
		if len(rows) == 0 {
			return written, nil
		}
		var batchWritten int64
		err := LOG_DB.Transaction(func(tx *gorm.DB) error {
			for _, row := range rows {
				tokens := ClaudeCacheTokensFromOther(row.Other)
				if tokens == 0 {
					continue
				}
				// 再确认一次零值：批内这一行可能已被其它实例或新写入改过，
				// 无条件按 id 覆盖会把更新的值写回旧值。
				result := tx.Model(&Log{}).
					Where("id = ? AND claude_cache_tokens = 0", row.Id).
					Update("claude_cache_tokens", tokens)
				if result.Error != nil {
					return result.Error
				}
				batchWritten += result.RowsAffected
			}
			return nil
		})
		if err != nil {
			// 整批回滚，batchWritten 不能计入总数。
			return written, err
		}
		written += batchWritten
		cursor = rows[len(rows)-1].Id
		scanned += int64(len(rows))
		if progress != nil {
			progress(scanned, written)
		}
	}
}

// FillUsersTotalQuota initializes legacy users once from remaining quota plus
// consume-minus-refund history. Subsequent list requests use the persisted value.
func FillUsersTotalQuota(users []*User) error {
	if len(users) == 0 {
		return nil
	}

	userIDs := make([]int, 0, len(users))
	for _, user := range users {
		if user != nil && user.TotalQuota == nil {
			userIDs = append(userIDs, user.Id)
		}
	}
	if len(userIDs) == 0 {
		return nil
	}

	netQuotaDeltaByUser := make(map[int]int64, len(userIDs))
	if common.LogConsumeEnabled && LOG_DB != nil {
		type netUsedQuotaRow struct {
			UserId        int
			NetQuotaDelta int64
		}
		var rows []netUsedQuotaRow
		if err := LOG_DB.Model(&Log{}).
			Where("user_id IN ?", userIDs).
			Where("type IN ?", NetQuotaSumTypes()).
			Select("user_id, " + NetQuotaSumExpr() + " AS net_quota_delta").
			Group("user_id").
			Scan(&rows).Error; err != nil {
			return err
		}
		for _, row := range rows {
			netQuotaDeltaByUser[row.UserId] = max(row.NetQuotaDelta, 0)
		}
	} else {
		for _, user := range users {
			if user != nil && user.TotalQuota == nil {
				netQuotaDeltaByUser[user.Id] = int64(max(user.UsedQuota, 0))
			}
		}
	}
	for _, user := range users {
		if user == nil || user.TotalQuota != nil {
			continue
		}
		netQuotaDelta := netQuotaDeltaByUser[user.Id]
		totalQuota := int64(user.Quota) + netQuotaDelta
		if totalQuota < 0 {
			totalQuota = 0
		}
		result := DB.Model(&User{}).
			Where("id = ? AND total_quota IS NULL", user.Id).
			Update("total_quota", totalQuota)
		if result.Error != nil {
			return result.Error
		}
		if result.RowsAffected == 0 {
			if err := DB.Model(&User{}).Where("id = ?", user.Id).Select("total_quota").Scan(&totalQuota).Error; err != nil {
				return err
			}
		}
		user.TotalQuota = &totalQuota
	}
	return nil
}

func ensureLogRequestId(log *Log) {
	if log != nil && log.RequestId == "" {
		log.RequestId = common.NewRequestId()
	}
}

func createLog(log *Log) error {
	ensureLogRequestId(log)
	return LOG_DB.Create(log).Error
}

// creditLogOther 提取内部快照字段，持久化的 Other 保留其余业务字段。
func creditLogOther(other map[string]interface{}) (string, interface{}, bool) {
	snapshot, hasSnapshotField := other[common.CreditSnapshotContextKey]
	failedValue, hasFailedField := other["credit_snapshot_capture_failed"]
	failed, _ := failedValue.(bool)
	if !hasSnapshotField && !hasFailedField {
		return common.MapToJsonStr(other), nil, false
	}
	cleaned := make(map[string]interface{}, len(other))
	for key, value := range other {
		if key != common.CreditSnapshotContextKey && key != "credit_snapshot_capture_failed" {
			cleaned[key] = value
		}
	}
	return common.MapToJsonStr(cleaned), snapshot, failed
}

// createCreditLog 的归轮仅使用请求开始快照，当前授信状态只用于缺失告警。
func createCreditLog(log *Log, value interface{}, captureFailed bool) error {
	var snapshot struct {
		CycleNo       int  `json:"cycle_no"`
		Credited      bool `json:"credited"`
		CaptureFailed bool `json:"capture_failed"`
	}
	hasSnapshot := false
	if value != nil {
		if data, err := common.Marshal(value); err == nil {
			hasSnapshot = common.Unmarshal(data, &snapshot) == nil
		}
	}
	captureFailed = captureFailed || snapshot.CaptureFailed
	hasSnapshot = hasSnapshot && !captureFailed && (!snapshot.Credited || snapshot.CycleNo > 0)
	isNetQuota := log.Type == LogTypeConsume || log.Type == LogTypeRefund
	if !hasSnapshot && !captureFailed && isNetQuota && log.Quota != 0 {
		_, credited, err := GetActiveCreditSnapshot(log.UserId)
		if err != nil {
			common.SysError(fmt.Sprintf("CREDIT_SNAPSHOT_CHECK_FAILED: user %d: %s", log.UserId, err.Error()))
		} else if credited {
			common.SysError(fmt.Sprintf("CREDIT_SNAPSHOT_MISSING: user %d request %s", log.UserId, log.RequestId))
		}
	}
	if !hasSnapshot || !snapshot.Credited || !isNetQuota {
		return createLog(log)
	}
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		common.SysLog("CREDIT_SNAPSHOT_UNSUPPORTED: CH 不支持当前授信侧表方案，需另行方案")
		return createLog(log)
	}
	ensureLogRequestId(log)
	write := func(tx *gorm.DB) error {
		if err := tx.Create(log).Error; err != nil {
			return err
		}
		quota := log.Quota
		if log.Type == LogTypeRefund {
			quota = -quota
		}
		return tx.Create(&CreditLogSnapshot{
			LogId: log.Id, RequestId: log.RequestId, UserId: log.UserId,
			CycleNo: snapshot.CycleNo, Quota: quota, CreatedAt: log.CreatedAt,
		}).Error
	}
	if !common.UsingLogDatabase(common.DatabaseTypeSQLite) {
		return LOG_DB.Transaction(write)
	}
	var err error
	for attempt := 0; attempt < 3; attempt++ {
		// 回滚后的自增 id 不能带入下一次新事务。
		log.Id = 0
		err = LOG_DB.Connection(func(conn *gorm.DB) error {
			var previousTimeout int
			if err := conn.Session(&gorm.Session{NewDB: true}).Raw("PRAGMA busy_timeout").Scan(&previousTimeout).Error; err != nil {
				return err
			}
			if err := conn.Session(&gorm.Session{NewDB: true}).Exec("PRAGMA busy_timeout = 5000").Error; err != nil {
				return err
			}
			defer conn.Session(&gorm.Session{NewDB: true}).Exec(fmt.Sprintf("PRAGMA busy_timeout = %d", previousTimeout))
			// 首条语句即写日志，避免先读后写的 SQLite 锁升级。
			return conn.Transaction(write)
		})
		var coded interface{ Code() int }
		if err == nil || !errors.As(err, &coded) || (coded.Code()&0xff != 5 && coded.Code()&0xff != 6) {
			return err
		}
		if attempt < 2 {
			time.Sleep(time.Duration(attempt+1) * 10 * time.Millisecond)
		}
	}
	return err
}

// RefundStatusRow 是 LookupRefundStatusByRequestIDs 返回的最小字段集合，
// 只暴露对账所需字段，避免把 prompt 内容 / username / ip 等敏感字段带出。
// Other 会保留原始 JSON 字符串；调用方用 gjson 提取 refund_reason 或其他字段。
type RefundStatusRow struct {
	RequestID string `gorm:"column:request_id"`
	Type      int    `gorm:"column:type"`
	Quota     int    `gorm:"column:quota"`
	Other     string `gorm:"column:other"`
}

// LookupRefundStatusByRequestIDs 批量查询 logs 表，用于下游服务（sub2api）
// 对账判定「newApi 是否已计费/已退费」。
//
// 语义：
//   - 对每个 request_id 取「创建时间最早」的一行（历史约定：正常一次请求只
//     写一条日志；重试/边界场景可能多条，取最早的作为主判定，避免旧退费日志
//     被后写入的错误日志覆盖）。
//   - 只返回 request_id 匹配的行；未匹配的 request_id 由 controller 层
//     显式填 Found=false。
//
// 该函数不加限流；调用方（controller）自己控制批大小。
func LookupRefundStatusByRequestIDs(ctx context.Context, requestIDs []string) ([]RefundStatusRow, error) {
	if len(requestIDs) == 0 {
		return nil, nil
	}
	// 只 SELECT 对账所需的最少字段，避免把 prompt / ip / username 等敏感数据带出。
	// ORDER BY id ASC 表达「取最早写入的一条」，配合分组语义在应用层去重。
	var rows []RefundStatusRow
	err := LOG_DB.WithContext(ctx).
		Table("logs").
		Select("request_id, type, quota, other").
		Where("request_id IN ?", requestIDs).
		Order("id ASC").
		Scan(&rows).Error
	if err != nil {
		return nil, fmt.Errorf("lookup refund status by request_ids (n=%d): %w", len(requestIDs), err)
	}

	// 同一 request_id 若存在多条，只保留最早的一条（前面 ORDER BY id ASC）。
	seen := make(map[string]struct{}, len(rows))
	deduped := make([]RefundStatusRow, 0, len(rows))
	for _, r := range rows {
		if _, ok := seen[r.RequestID]; ok {
			continue
		}
		seen[r.RequestID] = struct{}{}
		deduped = append(deduped, r)
	}
	return deduped, nil
}

// LogAccountIDPatch 描述一条待回填的 (request_id → account_id) 映射。
// 由 sub2api 侧的 push_account_to_newapi 任务批量投递。
type LogAccountIDPatch struct {
	RequestID string
	AccountID int64
}

// patchLogAccountIDsChunkSize 单条 UPDATE 语句最多带多少个 request_id。
// 每条命中 3 个占位符（CASE WHEN request_id THEN account_id + IN(request_id)），
// 200 → 600 占位符，在 SQLite/MySQL/PostgreSQL 参数上限内保守。
const patchLogAccountIDsChunkSize = 200

// PatchLogAccountIDs 批量回填 logs 表的 account_id 字段。
//
// 语义：
//   - 只更新已存在的 request_id；未找到的通过 notFound 返回给调用方。
//   - 同一 request_id 若在 logs 中有多条，全部改为同一个 account_id（幂等）。
//   - ClickHouse 日志库不支持在线 UPDATE，直接返回错误，调用方（sub2api）
//     应把这类部署跳过。
//
// 单次调用最多不超过 sub2api 端约定的批大小；内部再按 patchLogAccountIDsChunkSize
// 分批执行以避免单条 SQL 参数过多。
func PatchLogAccountIDs(ctx context.Context, patches []LogAccountIDPatch) (matched, notFound []string, err error) {
	if len(patches) == 0 {
		return nil, nil, nil
	}
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		return nil, nil, errors.New("clickhouse log db does not support account_id patch")
	}

	dedup := make(map[string]int64, len(patches))
	for _, p := range patches {
		rid := strings.TrimSpace(p.RequestID)
		if rid == "" {
			continue
		}
		dedup[rid] = p.AccountID
	}
	if len(dedup) == 0 {
		return nil, nil, nil
	}

	ids := make([]string, 0, len(dedup))
	for rid := range dedup {
		ids = append(ids, rid)
	}

	type existingRow struct {
		RequestID string `gorm:"column:request_id"`
	}
	var existing []existingRow
	if err := LOG_DB.WithContext(ctx).
		Table("logs").
		Select("DISTINCT request_id").
		Where("request_id IN ?", ids).
		Scan(&existing).Error; err != nil {
		return nil, nil, fmt.Errorf("lookup existing logs for account patch: %w", err)
	}
	existSet := make(map[string]struct{}, len(existing))
	for _, e := range existing {
		existSet[e.RequestID] = struct{}{}
	}

	matched = make([]string, 0, len(existSet))
	for rid := range dedup {
		if _, ok := existSet[rid]; ok {
			matched = append(matched, rid)
		} else {
			notFound = append(notFound, rid)
		}
	}
	if len(matched) == 0 {
		return matched, notFound, nil
	}

	for offset := 0; offset < len(matched); offset += patchLogAccountIDsChunkSize {
		end := offset + patchLogAccountIDsChunkSize
		if end > len(matched) {
			end = len(matched)
		}
		chunk := matched[offset:end]

		var b strings.Builder
		args := make([]any, 0, len(chunk)*3)
		b.WriteString("UPDATE logs SET account_id = CASE request_id ")
		for _, rid := range chunk {
			b.WriteString("WHEN ? THEN ? ")
			args = append(args, rid, dedup[rid])
		}
		b.WriteString("END WHERE request_id IN (")
		for i, rid := range chunk {
			if i > 0 {
				b.WriteString(",")
			}
			b.WriteString("?")
			args = append(args, rid)
		}
		b.WriteString(")")

		if err := LOG_DB.WithContext(ctx).Exec(b.String(), args...).Error; err != nil {
			return nil, nil, fmt.Errorf("update logs account_id (chunk offset=%d n=%d): %w", offset, len(chunk), err)
		}
	}
	return matched, notFound, nil
}

func clickHouseLogOrder(prefix string) string {
	return prefix + "created_at desc, " + prefix + "request_id desc"
}

func assignDisplayLogIds(logs []*Log, startIdx int) {
	for i := range logs {
		logs[i].Id = startIdx + i + 1
	}
}

func formatUserLogs(logs []*Log, startIdx int) {
	for i := range logs {
		logs[i].ChannelName = ""
		var otherMap map[string]interface{}
		otherMap, _ = common.StrToMap(logs[i].Other)
		if otherMap != nil {
			// Remove admin-only debug fields.
			delete(otherMap, "admin_info")
			// Remove operation-audit details (operator/route info), admin-only.
			delete(otherMap, "audit_info")
			// delete(otherMap, "reject_reason")
			// delete(otherMap, "stream_status")
		}
		logs[i].Other = common.MapToJsonStr(otherMap)
	}
	assignDisplayLogIds(logs, startIdx)
}

func GetLogByTokenId(tokenId int) (logs []*Log, err error) {
	// 按 (created_at desc, id desc) 取而不是 id desc：现有索引
	// idx_logs_tokenid_createdat 是 (token_id, created_at)，按 id 排序用不上它，
	// 只能把这个 token 的所有行取出来再排（线上 35 次/天、均值 7.8 秒）。
	// id 与 created_at 同增，两种排序取到的「最新 N 条」集合一致。
	order := "created_at desc, id desc"
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		order = clickHouseLogOrder("")
	}
	err = LOG_DB.Model(&Log{}).Where("token_id = ?", tokenId).Order(order).Limit(common.MaxRecentItems).Find(&logs).Error
	formatUserLogs(logs, 0)
	return logs, err
}

func RecordLog(userId int, logType int, content string) {
	if logType == LogTypeConsume && !common.LogConsumeEnabled {
		return
	}
	username, _ := GetUsernameById(userId, false)
	log := &Log{
		UserId:    userId,
		Username:  username,
		CreatedAt: common.GetTimestamp(),
		Type:      logType,
		Content:   content,
	}
	err := createLog(log)
	if err != nil {
		common.SysLog("failed to record log: " + err.Error())
	}
}

// RecordLogWithAdminInfo 记录操作日志，并将管理员相关信息存入 Other.admin_info，
func RecordLogWithAdminInfo(userId int, logType int, content string, adminInfo map[string]interface{}) {
	if logType == LogTypeConsume && !common.LogConsumeEnabled {
		return
	}
	username, _ := GetUsernameById(userId, false)
	log := &Log{
		UserId:    userId,
		Username:  username,
		CreatedAt: common.GetTimestamp(),
		Type:      logType,
		Content:   content,
	}
	if len(adminInfo) > 0 {
		other := map[string]interface{}{
			"admin_info": adminInfo,
		}
		log.Other = common.MapToJsonStr(other)
	}
	if err := createLog(log); err != nil {
		common.SysLog("failed to record log: " + err.Error())
	}
}

// RecordManageLog 记录管理员操作类日志：type 固定为 LogTypeManage。
// opType 写入 operation_type 列作为子类型标记（如 OperationTypeQuota），便于按子类型筛选。
// quotaType 进一步区分 add 模式下的来源（充值/赠送），仅在 add 模式传入，否则传空。
// rechargeInputAmount / rechargeAfterRatioAmount 仅在「调整额度 add 模式」下传入有效值，
// 分别对应前端页面填写的原始金额与按充值比例换算之后的金额；其他场景传 nil 留空。
func RecordManageLog(userId int, content string, opType string, quotaType string, quota int64, adminInfo map[string]interface{}, rechargeInputAmount *float64, rechargeAfterRatioAmount *float64, beforeQuota *int64, afterQuota *int64) {
	if !common.QuotaFitsInt(quota) {
		common.SysError(fmt.Sprintf("failed to record manage log: quota %d exceeds platform integer range", quota))
		return
	}
	username, _ := GetUsernameById(userId, false)
	log := &Log{
		UserId:                   userId,
		Username:                 username,
		CreatedAt:                common.GetTimestamp(),
		Type:                     LogTypeManage,
		Content:                  content,
		Quota:                    int(quota),
		BeforeQuota:              beforeQuota,
		AfterQuota:               afterQuota,
		RechargeInputAmount:      rechargeInputAmount,
		RechargeAfterRatioAmount: rechargeAfterRatioAmount,
	}
	if opType != "" {
		t := opType
		log.OperationType = &t
	}
	if quotaType != "" {
		q := quotaType
		log.QuotaType = &q
	}
	if len(adminInfo) > 0 {
		other := map[string]interface{}{
			"admin_info": adminInfo,
		}
		log.Other = common.MapToJsonStr(other)
	}
	if err := createLog(log); err != nil {
		common.SysLog("failed to record log: " + err.Error())
	}
}

// buildOpField 构建语言无关的操作描述（写入 Other.op）。
// 前端依据 action(稳定操作标识) + params(结构化参数) 在渲染期用 i18n 本地化展示，
// 因此不在数据库中存储自然语言句子。
func buildOpField(action string, params map[string]interface{}) map[string]interface{} {
	op := map[string]interface{}{
		"action": action,
	}
	if len(params) > 0 {
		op["params"] = params
	}
	return op
}

// RecordLoginLog 记录用户登录成功的审计日志（type=LogTypeLogin）。
// username 由调用方传入（登录流程已持有用户对象），避免额外的数据库查询。
// content 为英文兜底文本（用于导出）；action+params 供前端本地化渲染。
// extra 可携带 login_method、user_agent 等附加信息（普通用户可见）。
func RecordLoginLog(userId int, username string, content string, ip string, action string, params map[string]interface{}, extra map[string]interface{}) {
	other := map[string]interface{}{}
	for k, v := range extra {
		other[k] = v
	}
	other["op"] = buildOpField(action, params)
	log := &Log{
		UserId:    userId,
		Username:  username,
		CreatedAt: common.GetTimestamp(),
		Type:      LogTypeLogin,
		Content:   content,
		Ip:        ip,
		Other:     common.MapToJsonStr(other),
	}
	if err := createLog(log); err != nil {
		common.SysLog("failed to record login log: " + err.Error())
	}
}

// RecordOperationAuditLog 记录管理/高危操作审计日志（type=LogTypeManage）。
// logUserId 为日志归属者，管理审计日志应归属实际操作者；目标资源/用户放入
// action params。username 内部按 logUserId 查询。content 为英文兜底文本（供导出使用）。
// action+params 写入 Other.op，供前端本地化渲染（普通用户可见，不含敏感信息）。
// adminInfo 存放操作者身份（写入 Other.admin_info，普通用户查询时剥离）；
// auditInfo 存放路由/方法/结果等中间件兜底信息（写入 Other.audit_info，普通用户查询时剥离）。
func RecordOperationAuditLog(logUserId int, content string, ip string, action string, params map[string]interface{}, adminInfo map[string]interface{}, auditInfo map[string]interface{}) {
	username, _ := GetUsernameById(logUserId, false)
	other := map[string]interface{}{
		"op": buildOpField(action, params),
	}
	if len(adminInfo) > 0 {
		other["admin_info"] = adminInfo
	}
	if len(auditInfo) > 0 {
		other["audit_info"] = auditInfo
	}
	log := &Log{
		UserId:    logUserId,
		Username:  username,
		CreatedAt: common.GetTimestamp(),
		Type:      LogTypeManage,
		Content:   content,
		Ip:        ip,
		Other:     common.MapToJsonStr(other),
	}
	if err := createLog(log); err != nil {
		common.SysLog("failed to record operation audit log: " + err.Error())
	}
}

func RecordTopupLog(userId int, quota int, content string, callerIp string, paymentMethod string, callbackPaymentMethod string) {
	username, _ := GetUsernameById(userId, false)
	var beforeQuota *int64
	var afterQuota *int64
	var currentQuota int
	if err := DB.Model(&User{}).Where("id = ?", userId).Select("quota").Scan(&currentQuota).Error; err == nil {
		after := int64(currentQuota)
		before := after - int64(quota)
		beforeQuota = &before
		afterQuota = &after
	}
	adminInfo := map[string]interface{}{
		"server_ip":               common.GetIp(),
		"node_name":               common.NodeName,
		"caller_ip":               callerIp,
		"payment_method":          paymentMethod,
		"callback_payment_method": callbackPaymentMethod,
		"version":                 common.Version,
	}
	other := map[string]interface{}{
		"admin_info": adminInfo,
	}
	log := &Log{
		UserId:      userId,
		Username:    username,
		CreatedAt:   common.GetTimestamp(),
		Type:        LogTypeTopup,
		Content:     content,
		Quota:       quota,
		BeforeQuota: beforeQuota,
		AfterQuota:  afterQuota,
		Ip:          callerIp,
		Other:       common.MapToJsonStr(other),
	}
	err := createLog(log)
	if err != nil {
		common.SysLog("failed to record topup log: " + err.Error())
	}
}

func RecordErrorLog(c *gin.Context, userId int, channelId int, modelName string, tokenName string, content string, tokenId int, useTimeSeconds int,
	isStream bool, group string, other map[string]interface{}) {
	logger.LogInfo(c, fmt.Sprintf("record error log: userId=%d, channelId=%d, modelName=%s, tokenName=%s, content=%s", userId, channelId, modelName, tokenName, common.LocalLogPreview(content)))
	username := c.GetString("username")
	requestId := c.GetString(common.RequestIdKey)
	upstreamRequestId := c.GetString(common.UpstreamRequestIdKey)
	otherStr := common.MapToJsonStr(other)
	// 判断是否需要记录 IP
	needRecordIp := false
	if settingMap, err := GetUserSetting(userId, false); err == nil {
		if settingMap.RecordIpLog {
			needRecordIp = true
		}
	}
	log := &Log{
		UserId:           userId,
		Username:         username,
		CreatedAt:        common.GetTimestamp(),
		Type:             LogTypeError,
		Content:          content,
		PromptTokens:     0,
		CompletionTokens: 0,
		TokenName:        tokenName,
		ModelName:        modelName,
		Quota:            0,
		ChannelId:        channelId,
		TokenId:          tokenId,
		UseTime:          useTimeSeconds,
		IsStream:         isStream,
		Group:            group,
		Ip: func() string {
			if needRecordIp {
				return c.ClientIP()
			}
			return ""
		}(),
		RequestId:         requestId,
		UpstreamRequestId: upstreamRequestId,
		Other:             otherStr,
	}
	err := createLog(log)
	if err != nil {
		logger.LogError(c, "failed to record log: "+err.Error())
	}
}

type RecordConsumeLogParams struct {
	ChannelId        int                    `json:"channel_id"`
	PromptTokens     int                    `json:"prompt_tokens"`
	CompletionTokens int                    `json:"completion_tokens"`
	ModelName        string                 `json:"model_name"`
	TokenName        string                 `json:"token_name"`
	Quota            int                    `json:"quota"`
	BeforeQuota      *int64                 `json:"before_quota,omitempty"`
	AfterQuota       *int64                 `json:"after_quota,omitempty"`
	Content          string                 `json:"content"`
	TokenId          int                    `json:"token_id"`
	UseTimeSeconds   int                    `json:"use_time_seconds"`
	IsStream         bool                   `json:"is_stream"`
	Group            string                 `json:"group"`
	Other            map[string]interface{} `json:"other"`
}

type RecordAssetLogParams struct {
	ChannelId      int
	ModelName      string
	TokenName      string
	Content        string
	TokenId        int
	UseTimeSeconds int
	Group          string
	Other          map[string]interface{}
}

// RecordAssetLog records a non-billing material upload result in common logs.
func RecordAssetLog(c *gin.Context, userId int, params RecordAssetLogParams) {
	if LOG_DB == nil {
		logger.LogError(c, "failed to record asset log: log database is not initialized")
		return
	}
	log := &Log{
		UserId:            userId,
		Username:          c.GetString("username"),
		CreatedAt:         common.GetTimestamp(),
		Type:              LogTypeAsset,
		Content:           params.Content,
		TokenName:         params.TokenName,
		ModelName:         params.ModelName,
		ChannelId:         params.ChannelId,
		TokenId:           params.TokenId,
		UseTime:           params.UseTimeSeconds,
		Group:             params.Group,
		RequestId:         c.GetString(common.RequestIdKey),
		UpstreamRequestId: c.GetString(common.UpstreamRequestIdKey),
		Other:             common.MapToJsonStr(params.Other),
	}
	if err := createLog(log); err != nil {
		logger.LogError(c, "failed to record asset log: "+err.Error())
	}
}

func RecordConsumeLog(c *gin.Context, userId int, params RecordConsumeLogParams) {
	if !common.LogConsumeEnabled {
		return
	}
	logger.LogInfo(c, fmt.Sprintf("record consume log: userId=%d, params=%s", userId, common.GetJsonString(params)))
	username := c.GetString("username")
	requestId := c.GetString(common.RequestIdKey)
	upstreamRequestId := c.GetString(common.UpstreamRequestIdKey)
	createdAt := common.GetTimestamp()
	otherStr, snapshot, captureFailed := creditLogOther(params.Other)
	if value, ok := c.Get(common.CreditSnapshotContextKey); ok {
		snapshot = value
	} else if c.Request != nil {
		if value := c.Request.Context().Value(common.CreditSnapshotContextKey); value != nil {
			snapshot = value
		}
	}
	captureFailed = captureFailed || c.GetBool("credit_snapshot_capture_failed")
	if c.Request != nil {
		failed, _ := c.Request.Context().Value("credit_snapshot_capture_failed").(bool)
		captureFailed = captureFailed || failed
	}
	// 判断是否需要记录 IP
	needRecordIp := false
	if settingMap, err := GetUserSetting(userId, false); err == nil {
		if settingMap.RecordIpLog {
			needRecordIp = true
		}
	}
	log := &Log{
		UserId:           userId,
		Username:         username,
		CreatedAt:        createdAt,
		Type:             LogTypeConsume,
		Content:          params.Content,
		PromptTokens:     params.PromptTokens,
		CompletionTokens: params.CompletionTokens,
		TokenName:        params.TokenName,
		ModelName:        params.ModelName,
		Quota:            params.Quota,
		BeforeQuota:      params.BeforeQuota,
		AfterQuota:       params.AfterQuota,
		ChannelId:        params.ChannelId,
		TokenId:          params.TokenId,
		UseTime:          params.UseTimeSeconds,
		IsStream:         params.IsStream,
		Group:            params.Group,
		Ip: func() string {
			if needRecordIp {
				return c.ClientIP()
			}
			return ""
		}(),
		RequestId:         requestId,
		UpstreamRequestId: upstreamRequestId,
		Other:             otherStr,
		// 直接从同一个 map 算出缓存 token 落列，不重复解析 otherStr。
		ClaudeCacheTokens: ClaudeCacheTokensFromOtherMap(params.Other),
	}
	err := createCreditLog(log, snapshot, captureFailed)
	if err != nil {
		logger.LogError(c, "failed to record log: "+err.Error())
	}
	if common.DataExportEnabled {
		tokenUsed := params.PromptTokens + params.CompletionTokens
		// Anthropic 语义下 prompt_tokens 是净输入，cache_tokens 和 cache_creation_tokens
		// 是额外单独记账的，需要补进总 token 统计；OpenAI 语义此函数返回 0，无副作用。
		if otherStr != "" {
			tokenUsed += int(ClaudeCacheTokensFromOther(otherStr))
		}
		LogQuotaData(QuotaDataLogParams{
			UserID:    userId,
			Username:  username,
			ModelName: params.ModelName,
			Quota:     params.Quota,
			CreatedAt: createdAt,
			TokenUsed: tokenUsed,
			UseGroup:  params.Group,
			TokenID:   params.TokenId,
			ChannelID: params.ChannelId,
			NodeName:  common.NodeName,
		})
	}
	// Key statistics are independent from the dashboard's quota_data export.
	LogTokenQuotaData(userId, params.TokenId, params.TokenName, params.Group, params.Quota, createdAt, params.PromptTokens+params.CompletionTokens)
}

type RecordTaskBillingLogParams struct {
	UserId      int
	LogType     int
	Content     string
	ChannelId   int
	ModelName   string
	Quota       int
	BeforeQuota *int64
	AfterQuota  *int64
	TokenId     int
	Group       string
	Other       map[string]interface{}
	NodeName    string // 任务发起节点；为空时回退当前节点
}

func RecordTaskBillingLog(params RecordTaskBillingLogParams) {
	if params.LogType == LogTypeConsume && !common.LogConsumeEnabled {
		return
	}
	username, _ := GetUsernameById(params.UserId, false)
	tokenName := ""
	if params.TokenId > 0 {
		if token, err := GetTokenById(params.TokenId); err == nil {
			tokenName = token.Name
		}
	}
	createdAt := common.GetTimestamp()
	otherStr, snapshot, captureFailed := creditLogOther(params.Other)
	log := &Log{
		UserId:      params.UserId,
		Username:    username,
		CreatedAt:   createdAt,
		Type:        params.LogType,
		Content:     params.Content,
		TokenName:   tokenName,
		ModelName:   params.ModelName,
		Quota:       params.Quota,
		BeforeQuota: params.BeforeQuota,
		AfterQuota:  params.AfterQuota,
		ChannelId:   params.ChannelId,
		TokenId:     params.TokenId,
		Group:       params.Group,
		Other:       otherStr,
		// 任务日志同样可能有 Claude 语义的缓存字段；没有就是 0。
		ClaudeCacheTokens: ClaudeCacheTokensFromOtherMap(params.Other),
	}
	err := createCreditLog(log, snapshot, captureFailed)
	if err != nil {
		common.SysLog("failed to record task billing log: " + err.Error())
	}
	if params.LogType == LogTypeConsume && common.DataExportEnabled {
		nodeName := params.NodeName
		if nodeName == "" {
			nodeName = common.NodeName
		}
		LogQuotaData(QuotaDataLogParams{
			UserID:    params.UserId,
			Username:  username,
			ModelName: params.ModelName,
			Quota:     params.Quota,
			CreatedAt: createdAt,
			UseGroup:  params.Group,
			TokenID:   params.TokenId,
			ChannelID: params.ChannelId,
			NodeName:  nodeName,
		})
	}
	if params.LogType == LogTypeConsume {
		// Key statistics are independent from the dashboard's quota_data export.
		LogTokenQuotaData(params.UserId, params.TokenId, tokenName, params.Group, params.Quota, createdAt, 0)
	}
}

func GetAllLogs(logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string, startIdx int, num int, channel int, group string, requestId string, upstreamRequestId string) (logs []*Log, total int64, err error) {
	var tx *gorm.DB
	if logType == LogTypeUnknown {
		tx = LOG_DB
	} else {
		tx = LOG_DB.Where("logs.type = ?", logType)
	}

	if tx, err = applyExplicitLogTextFilter(tx, "logs.model_name", modelName); err != nil {
		return nil, 0, err
	}
	if tx, err = applyLogUsernameFilter(tx, "logs.username", username); err != nil {
		return nil, 0, err
	}
	if tokenName != "" {
		tx = tx.Where("logs.token_name = ?", tokenName)
	}
	if requestId != "" {
		tx = tx.Where("logs.request_id = ?", requestId)
	}
	if upstreamRequestId != "" {
		tx = tx.Where("logs.upstream_request_id = ?", upstreamRequestId)
	}
	if startTimestamp != 0 {
		tx = tx.Where("logs.created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("logs.created_at <= ?", endTimestamp)
	}
	if channel != 0 {
		tx = tx.Where("logs.channel_id = ?", channel)
	}
	if group != "" {
		tx = tx.Where("logs."+logGroupCol+" = ?", group)
	}
	err = tx.Model(&Log{}).Count(&total).Error
	if err != nil {
		return nil, 0, err
	}
	order := "logs.created_at desc, logs.id desc"
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		order = clickHouseLogOrder("logs.")
	}
	err = tx.Order(order).Limit(num).Offset(startIdx).Find(&logs).Error
	if err != nil {
		return nil, 0, err
	}
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		assignDisplayLogIds(logs, startIdx)
	}

	channelIds := types.NewSet[int]()
	for _, log := range logs {
		if log.ChannelId != 0 {
			channelIds.Add(log.ChannelId)
		}
	}

	if channelIds.Len() > 0 {
		var channels []struct {
			Id   int    `gorm:"column:id"`
			Name string `gorm:"column:name"`
		}
		if common.MemoryCacheEnabled {
			// Cache get channel
			for _, channelId := range channelIds.Items() {
				if cacheChannel, err := CacheGetChannel(channelId); err == nil {
					channels = append(channels, struct {
						Id   int    `gorm:"column:id"`
						Name string `gorm:"column:name"`
					}{
						Id:   channelId,
						Name: cacheChannel.Name,
					})
				}
			}
		} else {
			// Bulk query channels from DB
			if err = DB.Table("channels").Select("id, name").Where("id IN ?", channelIds.Items()).Find(&channels).Error; err != nil {
				return logs, total, err
			}
		}
		channelMap := make(map[int]string, len(channels))
		for _, channel := range channels {
			channelMap[channel.Id] = channel.Name
		}
		for i := range logs {
			logs[i].ChannelName = channelMap[logs[i].ChannelId]
		}
	}

	return logs, total, err
}

func userQuotaHistoryQuery(userId int) *gorm.DB {
	return LOG_DB.Model(&Log{}).
		Where("user_id = ?", userId).
		Where(
			"(type IN ? OR (type = ? AND operation_type = ?))",
			[]int{LogTypeTopup, LogTypeConsume, LogTypeRefund},
			LogTypeManage,
			OperationTypeQuota,
		)
}

// userQuotaHistoryQueryWithType narrows the base quota-history query to a
// single log type. filterType == 0 means "no filter"; LogTypeManage is also
// pinned to operation_type = 额度 so unrelated manage logs (e.g. channel
// updates) are excluded. filterQuotaType, when non-empty, further narrows
// LogTypeManage rows by quota_type (充值/赠送/授信) — it is ignored for
// non-manage types.
func userQuotaHistoryQueryWithType(userId int, filterType int, filterQuotaType string) *gorm.DB {
	if filterType == 0 && filterQuotaType == "" {
		return userQuotaHistoryQuery(userId)
	}
	q := LOG_DB.Model(&Log{}).Where("user_id = ?", userId)
	if filterQuotaType != "" {
		// A quota_type filter implies the manage branch; non-manage types
		// never carry quota_type, so pin the row shape here regardless of
		// filterType.
		return q.Where(
			"type = ? AND operation_type = ? AND quota_type = ?",
			LogTypeManage, OperationTypeQuota, filterQuotaType,
		)
	}
	if filterType == LogTypeManage {
		return q.Where("type = ? AND operation_type = ?", LogTypeManage, OperationTypeQuota)
	}
	return q.Where("type = ?", filterType)
}

// IsUserQuotaHistoryFilterType reports whether t is a type the quota-history
// endpoint supports as a filter (topup / consume / refund / manage).
func IsUserQuotaHistoryFilterType(t int) bool {
	switch t {
	case LogTypeTopup, LogTypeConsume, LogTypeRefund, LogTypeManage:
		return true
	}
	return false
}

// IsUserQuotaHistoryFilterQuotaType reports whether q is a quota_type the
// quota-history endpoint accepts as a sub-filter under LogTypeManage.
func IsUserQuotaHistoryFilterQuotaType(q string) bool {
	switch q {
	case QuotaTypeRecharge, QuotaTypeGift, QuotaTypeCredit:
		return true
	}
	return false
}

func GetUserQuotaHistory(userId int, startIdx int, num int) (logs []*Log, total int64, err error) {
	return GetUserQuotaHistoryFiltered(userId, 0, "", startIdx, num)
}

func GetUserQuotaHistoryFiltered(userId int, filterType int, filterQuotaType string, startIdx int, num int) (logs []*Log, total int64, err error) {
	if LOG_DB == nil {
		return nil, 0, errors.New("log database is not initialized")
	}

	query := userQuotaHistoryQueryWithType(userId, filterType, filterQuotaType)
	if err = query.Count(&total).Error; err != nil {
		return nil, 0, err
	}

	err = query.
		Select("id, user_id, created_at, type, content, model_name, token_name, quota, before_quota, after_quota, operation_type, quota_type, request_id, recharge_input_amount, recharge_after_ratio_amount, other").
		Order("id DESC").
		Limit(num).
		Offset(startIdx).
		Find(&logs).Error
	return logs, total, err
}

func GetUserQuotaHistoryNewerDelta(userId int, beforeId int) (delta int64, hasUnknown bool, err error) {
	if LOG_DB == nil {
		return 0, false, errors.New("log database is not initialized")
	}

	type quotaHistoryDeltaRow struct {
		Delta        int64
		UnknownCount int64
	}
	var row quotaHistoryDeltaRow
	signedDeltaExpr := fmt.Sprintf(
		"CASE WHEN type = %d THEN -quota WHEN type = %d THEN quota WHEN type IN (%d, %d) AND quota <> 0 THEN quota ELSE 0 END",
		LogTypeConsume,
		LogTypeRefund,
		LogTypeTopup,
		LogTypeManage,
	)
	unknownExpr := fmt.Sprintf(
		"CASE WHEN type IN (%d, %d) AND quota = 0 THEN 1 ELSE 0 END",
		LogTypeTopup,
		LogTypeManage,
	)
	err = userQuotaHistoryQuery(userId).
		Where("id > ?", beforeId).
		Select(
			"COALESCE(SUM(" + signedDeltaExpr + "), 0) AS delta, COALESCE(SUM(" + unknownExpr + "), 0) AS unknown_count",
		).
		Scan(&row).Error
	return row.Delta, row.UnknownCount > 0, err
}

const logSearchCountLimit = 10000

func applyLogUserScope(tx *gorm.DB, column string, userIds []int) *gorm.DB {
	if userIds == nil {
		return tx
	}
	if len(userIds) == 0 {
		return tx.Where("1 = 0")
	}
	return tx.Where(column+" IN ?", userIds)
}

func GetUserLogs(userIds []int, logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string, startIdx int, num int, group string, requestId string, upstreamRequestId string, excludeManageType bool) (logs []*Log, total int64, err error) {
	if excludeManageType && logType == LogTypeManage {
		return []*Log{}, 0, nil
	}

	// 精确 request_id / upstream_request_id 的排查查询单独走一条路径：
	// 原来把调用方的整个用户范围（线上常见 170 个 user_id）和精确 ID 拼在一条 SQL 里，
	// 规划器会去走用户索引，单次 155 秒。这里先按 ID 命中，再按用户范围做权限过滤，
	// 结果与「带 user 范围过滤」等价，不会越权。
	if requestId != "" || upstreamRequestId != "" {
		return getUserLogsByRequestId(userIds, logType, startTimestamp, endTimestamp, modelName, username,
			tokenName, startIdx, num, group, requestId, upstreamRequestId, excludeManageType)
	}

	tx := applyLogUserScope(LOG_DB, "logs.user_id", userIds)
	if logType == LogTypeUnknown {
		if excludeManageType {
			tx = tx.Where("logs.type <> ?", LogTypeManage)
		}
	} else {
		tx = tx.Where("logs.type = ?", logType)
	}

	if tx, err = applyExplicitLogTextFilter(tx, "logs.model_name", modelName); err != nil {
		return nil, 0, err
	}
	if tx, err = applyLogUsernameFilter(tx, "logs.username", username); err != nil {
		return nil, 0, err
	}
	if tokenName != "" {
		tx = tx.Where("logs.token_name = ?", tokenName)
	}
	if requestId != "" {
		tx = tx.Where("logs.request_id = ?", requestId)
	}
	if upstreamRequestId != "" {
		tx = tx.Where("logs.upstream_request_id = ?", upstreamRequestId)
	}
	if startTimestamp != 0 {
		tx = tx.Where("logs.created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("logs.created_at <= ?", endTimestamp)
	}
	if group != "" {
		tx = tx.Where("logs."+logGroupCol+" = ?", group)
	}
	err = tx.Model(&Log{}).Limit(logSearchCountLimit).Count(&total).Error
	if err != nil {
		common.SysError("failed to count user logs: " + err.Error())
		return nil, 0, errors.New("查询日志失败")
	}
	order := "logs.created_at desc, logs.id desc"
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		order = clickHouseLogOrder("logs.")
	}
	err = tx.Order(order).Limit(num).Offset(startIdx).Find(&logs).Error
	if err != nil {
		common.SysError("failed to search user logs: " + err.Error())
		return nil, 0, errors.New("查询日志失败")
	}

	formatUserLogs(logs, startIdx)
	return logs, total, err
}

// getUserLogsByRequestId 处理带精确 request_id / upstream_request_id 的查询：
// 先按 ID 命中（命中行极少），再按调用方的用户范围过滤，最后在内存里分页。
//
// 这样既能用上 ID 索引，也不会越权：userIds 为 nil 表示不限（管理端全集），
// 非 nil 时逐行校验 user_id 是否在允许范围内。
func getUserLogsByRequestId(userIds []int, logType int, startTimestamp, endTimestamp int64, modelName, username, tokenName string,
	startIdx, num int, group, requestId, upstreamRequestId string, excludeManageType bool) ([]*Log, int64, error) {
	// ⛔ 用户范围必须进 SQL，不能只在取回后过滤：LIMIT 作用在「全体命中行」上，
	// 若同一 request_id 的最新若干条都属于别人，自己的记录会被截掉，返回空且 total=0。
	// nil = 管理端全集（不加过滤），空切片 = 空集（applyLogUserScope 会生成 1 = 0）。
	tx := applyLogUserScope(LOG_DB.Model(&Log{}), "logs.user_id", userIds)
	if logType == LogTypeUnknown {
		if excludeManageType {
			tx = tx.Where("logs.type <> ?", LogTypeManage)
		}
	} else {
		tx = tx.Where("logs.type = ?", logType)
	}
	if requestId != "" {
		tx = tx.Where("logs.request_id = ?", requestId)
	}
	if upstreamRequestId != "" {
		tx = tx.Where("logs.upstream_request_id = ?", upstreamRequestId)
	}
	var err error
	if tx, err = applyExplicitLogTextFilter(tx, "logs.model_name", modelName); err != nil {
		return nil, 0, err
	}
	if tx, err = applyLogUsernameFilter(tx, "logs.username", username); err != nil {
		return nil, 0, err
	}
	if tokenName != "" {
		tx = tx.Where("logs.token_name = ?", tokenName)
	}
	if startTimestamp != 0 {
		tx = tx.Where("logs.created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("logs.created_at <= ?", endTimestamp)
	}
	if group != "" {
		tx = tx.Where("logs."+logGroupCol+" = ?", group)
	}

	// 精确 request_id / upstream_request_id 通常只命中极少行，按 ID 索引定位时
	// 不需要从最新日志跳过大量时间窗外记录，因此保留原来的 id desc 和分页语义。
	// 实际索引选择仍需 EXPLAIN 确认，不能仅凭命中行少就保证查询计划。
	order := "logs.id desc"
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		order = clickHouseLogOrder("logs.")
	}
	// 用户范围已经进了 SQL，所以这里就是标准分页：Count 数的是「可见行」，
	// 不能再用「先取 10000 条、把切片长度当 total」——那样可见记录超过 10000 条时
	// total 会少报，最后一页也取不到。
	// ⚠️ `request_id`/`upstream_request_id` 是普通索引（不是唯一索引），并且这里同时
	// 带用户范围 IN，仍可能出现规划器选错索引；Count 是否便宜需要生产上 EXPLAIN 验证，
	// 不能当作已解决的结论。
	var total int64
	if err := tx.Model(&Log{}).Count(&total).Error; err != nil {
		common.SysError("failed to count logs by request id: " + err.Error())
		return nil, 0, errors.New("查询日志失败")
	}
	var logs []*Log
	if err := tx.Order(order).Offset(startIdx).Limit(num).Find(&logs).Error; err != nil {
		common.SysError("failed to search logs by request id: " + err.Error())
		return nil, 0, errors.New("查询日志失败")
	}
	formatUserLogs(logs, startIdx)
	return logs, total, nil
}

type Stat struct {
	Quota     int   `json:"quota"`
	SubQuota  int   `json:"sub_quota"`
	SubTokens int64 `json:"sub_tokens"`
	Rpm       int   `json:"rpm"`
	Tpm       int   `json:"tpm"`
}

// cacheTokensInnerExpr 返回 other.cache_tokens + other.cache_creation_tokens
// 在三种数据库下的等价 SQL 片段（不含外层 SUM/COALESCE）。
func cacheTokensInnerExpr() string {
	if common.UsingLogDatabase(common.DatabaseTypePostgreSQL) {
		// PostgreSQL：other 是 text，先用正则确认形如 JSON 对象再 cast，避免对非 JSON 行直接 cast 报错。
		return `CASE WHEN other ~ '^\s*\{' THEN COALESCE(NULLIF(other::jsonb->>'cache_tokens','')::bigint, 0) ELSE 0 END` +
			` + CASE WHEN other ~ '^\s*\{' THEN COALESCE(NULLIF(other::jsonb->>'cache_creation_tokens','')::bigint, 0) ELSE 0 END`
	}
	if common.UsingLogDatabase(common.DatabaseTypeMySQL) {
		// MySQL 5.7.8+：用 JSON_VALID 保护，JSON_EXTRACT 通过 + 0 隐式转 number。
		return `CASE WHEN JSON_VALID(other) THEN COALESCE(JSON_EXTRACT(other, '$.cache_tokens') + 0, 0) ELSE 0 END` +
			` + CASE WHEN JSON_VALID(other) THEN COALESCE(JSON_EXTRACT(other, '$.cache_creation_tokens') + 0, 0) ELSE 0 END`
	}
	// SQLite：json_extract 对非 JSON 字符串返回 NULL，IFNULL 处理即可。
	return `IFNULL(CAST(json_extract(other, '$.cache_tokens') AS INTEGER), 0)` +
		` + IFNULL(CAST(json_extract(other, '$.cache_creation_tokens') AS INTEGER), 0)`
}

// subTokensExpr 返回按 channel 类型分支聚合 token 的 SQL 表达式。
// openaiIds 命中的行（channels.type=1，OpenAI 系）只计 prompt+completion，避免与上游已含的 cache 双倍叠加；
// 其余 sub 渠道仍计 prompt+completion+cache_tokens+cache_creation_tokens。
// 仅在 sub 渠道过滤后的子集上调用。channel_id 是 int，直接拼接安全。
func subTokensExpr(openaiIds, otherIds []int) string {
	cacheExpr := cacheTokensInnerExpr()
	consumeType := fmt.Sprintf("%d", LogTypeConsume)
	if len(openaiIds) == 0 {
		return `COALESCE(SUM(CASE WHEN type = ` + consumeType +
			` THEN prompt_tokens + completion_tokens + ` + cacheExpr +
			` ELSE 0 END), 0) AS sub_tokens`
	}
	if len(otherIds) == 0 {
		return `COALESCE(SUM(CASE WHEN type = ` + consumeType +
			` THEN prompt_tokens + completion_tokens ELSE 0 END), 0) AS sub_tokens`
	}
	return `COALESCE(SUM(CASE WHEN type = ` + consumeType +
		` THEN CASE WHEN channel_id IN (` + intsToCSV(openaiIds) +
		`) THEN prompt_tokens + completion_tokens` +
		` ELSE prompt_tokens + completion_tokens + ` + cacheExpr +
		` END ELSE 0 END), 0) AS sub_tokens`
}

// intsToCSV 把 int 切片拼成逗号分隔字符串，用于直接嵌入 SQL 的 IN 列表。
func intsToCSV(ids []int) string {
	var b strings.Builder
	for i, id := range ids {
		if i > 0 {
			b.WriteByte(',')
		}
		fmt.Fprintf(&b, "%d", id)
	}
	return b.String()
}

// ResolveSubChannelIds 解析当前配置中 sub 渠道 tag 对应的渠道 ID 列表。
// 配置为空或没有任何匹配渠道时返回 nil（调用方据此跳过 sub 统计）。
func ResolveSubChannelIds() ([]int, error) {
	tags := operation_setting.GetSubChannelTags()
	if len(tags) == 0 {
		return nil, nil
	}
	var ids []int
	if err := DB.Model(&Channel{}).
		Where("tag IN ?", tags).
		Pluck("id", &ids).Error; err != nil {
		return nil, err
	}
	return ids, nil
}

// ResolveSubChannelIdsByType 解析 sub 渠道 ID 列表，并按 channels.type 拆成
// OpenAI 系（type=1）和其他两组。供 sub_tokens 按渠道类型差异化计算使用。
// 配置为空或没有任何匹配渠道时两个返回值均为 nil。
func ResolveSubChannelIdsByType() (openaiIds []int, otherIds []int, err error) {
	tags := operation_setting.GetSubChannelTags()
	if len(tags) == 0 {
		return nil, nil, nil
	}
	type row struct {
		Id   int
		Type int
	}
	var rows []row
	if err = DB.Model(&Channel{}).
		Where("tag IN ?", tags).
		Select("id, type").
		Scan(&rows).Error; err != nil {
		return nil, nil, err
	}
	const channelTypeOpenAI = 1
	for _, r := range rows {
		if r.Type == channelTypeOpenAI {
			openaiIds = append(openaiIds, r.Id)
		} else {
			otherIds = append(otherIds, r.Id)
		}
	}
	return openaiIds, otherIds, nil
}

// statSubCacheKey 把用户范围与全部筛选条件折成一个短 key（60 秒缓存）。
//
// 编码必须无歧义：每个变长字段先写长度再写内容，否则 ("a|b","c") 与 ("a","b|c")
// 会拼出同一个串，不同筛选条件就会共用一个统计结果。
// userIds 显式区分 nil（不限，管理端全集）与空切片（空集，查不到任何行），
// 并对 id 排序——顺序无语义，排序只是提高命中率。
func statSubCacheKey(userIds []int, startTimestamp, endTimestamp int64, modelName, username, tokenName string, channel int, group string, subIds []int) string {
	hash := fnv.New64a()
	writeString := func(value string) {
		fmt.Fprintf(hash, "%d:%s", len(value), value)
	}
	writeInts := func(values []int, nilMarker string) {
		if values == nil {
			writeString(nilMarker)
			return
		}
		sorted := append([]int(nil), values...)
		sort.Ints(sorted)
		fmt.Fprintf(hash, "%d", len(sorted))
		for _, value := range sorted {
			fmt.Fprintf(hash, ",%d", value)
		}
		writeString("")
	}
	writeInts(userIds, "all-users")
	fmt.Fprintf(hash, "|%d|%d|%d|", startTimestamp, endTimestamp, channel)
	writeString(modelName)
	writeString(username)
	writeString(tokenName)
	writeString(group)
	writeInts(subIds, "no-subs")
	return fmt.Sprintf("stat:sub:%x", hash.Sum64())
}

// statSubWindowEnd 把时间窗右端对齐到「分钟桶末尾」。
//
// 默认视图每次请求都带 end=now，精确到秒会让 sub 统计的缓存 key 每次都不同，
// 60 秒缓存永远命中不了，还会持续制造新 key。对齐到分钟末尾后，同一分钟内的请求
// 共用一次聚合；把右端向上取整只会放进「未来」的行（实际不存在），
// 与文档接受的 1 分钟粒度一致。
func statSubWindowEnd(endTimestamp int64) int64 {
	if endTimestamp <= 0 {
		return endTimestamp
	}
	return (endTimestamp + 59) / 60 * 60
}

// SumUsedQuota 汇总日志页顶部的统计卡。
//
// ⚠️ 行为变化（2026-12，合并查询带来的）：rpm/tpm 现在受 endTimestamp 约束。
// 合并前它们是独立一条 SQL，只有 created_at >= now-60，完全不看 start/end；
// 合并后外层窗口的上界同样作用于它们，所以查询一个 end 早于 now-60 的历史窗口时
// rpm/tpm 会返回 0，而不是旧版那种「历史 quota + 当前 60 秒实时 rpm」的混合值。
// 判定为有意为之：rpm/tpm 的定义就是「最近 60 秒」的实时指标，和历史的 quota 摆在一起
// 本身就是两套口径；而且保留窄上界能让历史窗口查询少扫一段数据。默认视图（end=now）
// 不受影响。如果将来前端需要在历史窗口里看实时 rpm，应当单独出一个只查 60 秒的接口。
// SumUsedQuota 用精确的时间窗边界，不做分钟桶对齐。
// 调用方显式传了 end（历史窗口）时必须用它：把 end 向上取整会把 end 之后、
// 分钟末之前的数据算进来。
func SumUsedQuota(userIds []int, logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string, channel int, group string) (Stat, error) {
	return sumUsedQuota(userIds, logType, startTimestamp, endTimestamp, modelName, username, tokenName, channel, group, false)
}

// SumUsedQuotaDefaultWindow 用于「end 由服务端补成 now」的默认实时视图：
// 时间窗右端按分钟桶对齐，让 sub 统计的 60 秒缓存能稳定命中。
// ⚠️ 只能用在默认窗口上；显式历史窗口请用 SumUsedQuota。
func SumUsedQuotaDefaultWindow(userIds []int, logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string, channel int, group string) (Stat, error) {
	return sumUsedQuota(userIds, logType, startTimestamp, endTimestamp, modelName, username, tokenName, channel, group, true)
}

func sumUsedQuota(userIds []int, logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string, channel int, group string, bucketEnd bool) (stat Stat, err error) {
	// quota 与 rpm/tpm 原来是两条谓词几乎相同的 SQL，合并成一条只扫一遍。
	// rpm/tpm 固定看最近 60 秒：外层下界取 min(startTimestamp, now-60)，
	// 再用 CASE 把 quota 自己的时间窗重新套回去，避免把 quota 算大。
	rpmStart := time.Now().Add(-60 * time.Second).Unix()
	quotaStart := startTimestamp
	lowerBound := startTimestamp
	if lowerBound > 0 && lowerBound > rpmStart {
		lowerBound = rpmStart
	}
	mergedExpr := fmt.Sprintf(
		"COALESCE(SUM(CASE WHEN type = %d AND created_at >= ? THEN quota WHEN type = %d AND created_at >= ? THEN -quota ELSE 0 END), 0) AS quota, "+
			"COALESCE(SUM(CASE WHEN type = ? AND created_at >= ? THEN 1 ELSE 0 END), 0) AS rpm, "+
			"COALESCE(SUM(CASE WHEN type = ? AND created_at >= ? THEN prompt_tokens + completion_tokens ELSE 0 END), 0) AS tpm",
		LogTypeConsume, LogTypeRefund,
	)
	tx := applyLogUserScope(LOG_DB.Table("logs"), "user_id", userIds).
		Select(mergedExpr, quotaStart, quotaStart, LogTypeConsume, rpmStart, LogTypeConsume, rpmStart)

	if tx, err = applyLogUsernameFilter(tx, "username", username); err != nil {
		return stat, err
	}
	if tokenName != "" {
		tx = tx.Where("token_name = ?", tokenName)
	}
	if lowerBound > 0 {
		tx = tx.Where("created_at >= ?", lowerBound)
	}
	if endTimestamp != 0 {
		tx = tx.Where("created_at <= ?", endTimestamp)
	}
	if tx, err = applyExplicitLogTextFilter(tx, "model_name", modelName); err != nil {
		return stat, err
	}
	if channel != 0 {
		tx = tx.Where("channel_id = ?", channel)
	}
	if group != "" {
		tx = tx.Where(logGroupCol+" = ?", group)
	}

	tx = tx.Where("type IN ?", NetQuotaSumTypes())

	if err := tx.Scan(&stat).Error; err != nil {
		common.SysError("failed to query log stat: " + err.Error())
		return stat, errors.New("查询统计数据失败")
	}

	// sub 渠道统计：复用相同筛选条件，再叠加 channel_id IN sub_ids。
	// 按 channels.type 拆开是为了让 OpenAI 系（type=1）只算 prompt+completion，
	// 其他渠道仍叠加 cache_tokens + cache_creation_tokens。
	openaiSubIds, otherSubIds, subErr := ResolveSubChannelIdsByType()
	if subErr != nil {
		common.SysError("failed to resolve sub channel ids: " + subErr.Error())
	} else if len(openaiSubIds)+len(otherSubIds) > 0 {
		subIds := make([]int, 0, len(openaiSubIds)+len(otherSubIds))
		subIds = append(subIds, openaiSubIds...)
		subIds = append(subIds, otherSubIds...)
		subQuery := applyLogUserScope(LOG_DB.Table("logs"), "user_id", userIds).
			Select(NetQuotaSumExpr() + " AS sub_quota, " + subTokensExpr(openaiSubIds, otherSubIds))
		if subQuery, err = applyLogUsernameFilter(subQuery, "username", username); err != nil {
			return stat, err
		}
		if tokenName != "" {
			subQuery = subQuery.Where("token_name = ?", tokenName)
		}
		if startTimestamp != 0 {
			subQuery = subQuery.Where("created_at >= ?", startTimestamp)
		}
		// 右端对齐到分钟桶：默认视图每次 end=now，精确到秒会让缓存永远命中不了。
		// 只有默认实时窗口才把右端对齐到分钟桶；显式历史窗口用精确 end，
		// 否则 end 之后到分钟末之间的行会被算进来。
		subEnd := endTimestamp
		if bucketEnd {
			subEnd = statSubWindowEnd(endTimestamp)
		}
		if subEnd != 0 {
			subQuery = subQuery.Where("created_at <= ?", subEnd)
		}
		if subQuery, err = applyExplicitLogTextFilter(subQuery, "model_name", modelName); err != nil {
			return stat, err
		}
		if channel != 0 {
			subQuery = subQuery.Where("channel_id = ?", channel)
		}
		if group != "" {
			subQuery = subQuery.Where(logGroupCol+" = ?", group)
		}
		subQuery = subQuery.Where("type IN ?", NetQuotaSumTypes()).
			Where("channel_id IN ?", subIds)

		// 这条统计线上平均扫 41 万行、554 次/天，60 秒内同条件的重复调用直接吃缓存；
		// 同一 key 的并发 miss 用 singleflight 合并，只让一个请求回源。
		cacheKey := statSubCacheKey(userIds, startTimestamp, subEnd, modelName, username, tokenName, channel, group, subIds)
		loaded, subErr, _ := statSubGroup.Do(cacheKey, func() (any, error) {
			var value statSubResult
			if cacheGetJSON(cacheKey, &value) {
				return value, nil
			}
			if err := subQuery.Scan(&value).Error; err != nil {
				return nil, err
			}
			cacheSetJSON(cacheKey, value)
			return value, nil
		})
		if subErr != nil {
			common.SysError("failed to query sub channel stat: " + subErr.Error())
			return stat, errors.New("查询统计数据失败")
		}
		subStat, _ := loaded.(statSubResult)
		stat.SubQuota = subStat.SubQuota
		stat.SubTokens = subStat.SubTokens
	}

	return stat, nil
}

// statSubResult 是 sub 渠道统计的结果，同时也是 60 秒缓存里存的值。
type statSubResult struct {
	SubQuota  int   `gorm:"column:sub_quota" json:"sub_quota"`
	SubTokens int64 `gorm:"column:sub_tokens" json:"sub_tokens"`
}

// statSubGroup 合并同一条件（同 cache key）的并发回源。
var statSubGroup singleflight.Group

// AccountQuotaEntry 单个账号在时间窗内的 quota 聚合结果。
// 只在 SumUsedQuotaByAccountIDs 返回值里使用,给 sub2api ROI 统计做「按账号看当日实际消耗」用。
type AccountQuotaEntry struct {
	AccountID int64 `gorm:"column:account_id" json:"account_id"`
	Quota     int64 `gorm:"column:quota" json:"quota"`
}

// statByAccountsChunkSize 单批查询的 account_id 上限。
// 避免超大 IN 列表让 PG 优化器变慢、同时规避 pgx 单条 SQL 参数上限;
// sub2api 侧一次调用可能传几千甚至上万个 id,内部分批更稳。
const statByAccountsChunkSize = 1000

// SumUsedQuotaByAccountIDs 按 account_id 集合聚合 [start, end] 时间窗内的消耗 quota。
// 返回 (总 quota, 每个账号的 quota) — 后者只包含 quota > 0 的账号(对齐 sub2api HAVING SUM > 0 语义)。
//
// 该内部 ROI 统计只统计 type = LogTypeConsume；公开的 SumUsedQuota 则返回消耗减退款的净用量。
// startTimestamp / endTimestamp 传 0 表示不加下/上界。
//
// 内部按 statByAccountsChunkSize 分批查库;不同 chunk 的 account_id 天然互不相交(sub2api 传的是
// 唯一集合),Go 层直接 append 无需 dedup。
func SumUsedQuotaByAccountIDs(ctx context.Context, accountIDs []int64, startTimestamp, endTimestamp int64) (int64, []AccountQuotaEntry, error) {
	if len(accountIDs) == 0 {
		return 0, nil, nil
	}

	perAccount := make([]AccountQuotaEntry, 0, len(accountIDs))
	var total int64

	for i := 0; i < len(accountIDs); i += statByAccountsChunkSize {
		end := i + statByAccountsChunkSize
		if end > len(accountIDs) {
			end = len(accountIDs)
		}
		batch := accountIDs[i:end]

		tx := LOG_DB.WithContext(ctx).Table("logs").
			Select("account_id, COALESCE(SUM(quota), 0) AS quota").
			Where("account_id IN ?", batch).
			Where("type = ?", LogTypeConsume)
		if startTimestamp != 0 {
			tx = tx.Where("created_at >= ?", startTimestamp)
		}
		if endTimestamp != 0 {
			tx = tx.Where("created_at <= ?", endTimestamp)
		}
		tx = tx.Group("account_id").Having("COALESCE(SUM(quota), 0) > 0")

		var batchRows []AccountQuotaEntry
		if err := tx.Scan(&batchRows).Error; err != nil {
			return 0, nil, fmt.Errorf("stat by accounts chunk offset=%d n=%d: %w", i, len(batch), err)
		}
		for _, r := range batchRows {
			total += r.Quota
			perAccount = append(perAccount, r)
		}
	}
	return total, perAccount, nil
}

// SumChannelQuota 按 channel_id + type + 时间窗聚合 logs.quota。
//
// **type 参数在这里真正生效**,与老对外接口 SumUsedQuota 的行为不同 —— 那个函数
// 声明了 logType 参数但固定统计 consume - refund 的净用量，参数不控制统计口径；
// 本函数按传入的 logType 精确过滤,供 sub2api ROI 上游分支分别拉:
//
//	consume = SumChannelQuota(ctx, channelID, LogTypeConsume, ...)
//	refund  = SumChannelQuota(ctx, channelID, LogTypeRefund,  ...)
//	净收入 = consume - refund
//
// 入参约束:controller 层已经校验 channelID > 0 且 logType > 0,这里再做一层防御性,
// 传 0 视为"参数缺失,直接返回 0" —— 避免 GORM `Where("channel_id = ?", 0)` 在某些版本
// 里被误优化成"不过滤"导致全库聚合。
//
// startTimestamp / endTimestamp 传 0 表示不加下/上界,与 SumUsedQuotaByAccountIDs 一致。
func SumChannelQuota(ctx context.Context, channelID int, logType int, startTimestamp, endTimestamp int64) (int64, error) {
	if channelID <= 0 || logType <= 0 {
		return 0, nil
	}
	tx := LOG_DB.WithContext(ctx).Table("logs").
		Select("COALESCE(SUM(quota), 0)").
		Where("channel_id = ?", channelID).
		Where("type = ?", logType)
	if startTimestamp != 0 {
		tx = tx.Where("created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("created_at <= ?", endTimestamp)
	}
	var quota int64
	if err := tx.Scan(&quota).Error; err != nil {
		return 0, fmt.Errorf("sum channel quota (channel=%d type=%d): %w", channelID, logType, err)
	}
	return quota, nil
}

func SumUsedToken(logType int, startTimestamp int64, endTimestamp int64, modelName string, username string, tokenName string) (token int) {
	tx := LOG_DB.Table("logs").Select("COALESCE(sum(prompt_tokens), 0) + COALESCE(sum(completion_tokens), 0)")
	if username != "" {
		tx = tx.Where("username = ?", username)
	}
	if tokenName != "" {
		tx = tx.Where("token_name = ?", tokenName)
	}
	if startTimestamp != 0 {
		tx = tx.Where("created_at >= ?", startTimestamp)
	}
	if endTimestamp != 0 {
		tx = tx.Where("created_at <= ?", endTimestamp)
	}
	if modelName != "" {
		tx = tx.Where("model_name = ?", modelName)
	}
	tx.Where("type = ?", LogTypeConsume).Scan(&token)
	return token
}

func CountOldLog(ctx context.Context, targetTimestamp int64) (int64, error) {
	var total int64
	if err := LOG_DB.WithContext(ctx).Model(&Log{}).Where("created_at < ?", targetTimestamp).Count(&total).Error; err != nil {
		return 0, err
	}
	return total, nil
}

// DeleteOldCreditSnapshotBatch 与日志保留窗一致；按主键批删以兼容三种数据库的 LIMIT 行为。
func DeleteOldCreditSnapshotBatch(ctx context.Context, targetTimestamp int64, limit int) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		return 0, nil
	}
	if limit <= 0 {
		limit = 100
	}
	var ids []int
	if err := LOG_DB.WithContext(ctx).Model(&CreditLogSnapshot{}).
		Where("created_at < ?", targetTimestamp).Order("created_at, id").Limit(limit).Pluck("id", &ids).Error; err != nil {
		return 0, err
	}
	if len(ids) == 0 {
		return 0, nil
	}
	result := LOG_DB.WithContext(ctx).Where("id IN ? AND created_at < ?", ids, targetTimestamp).Delete(&CreditLogSnapshot{})
	return result.RowsAffected, result.Error
}

// DeleteCreditSnapshotsByLogIds 按已删除日志的 id 清理对应授信侧行；ClickHouse 不维护侧表，直接跳过。
// 可选传入保留窗 cutoff 时只删除 created_at < cutoff 的侧行，保留窗内的行不动。
func DeleteCreditSnapshotsByLogIds(ctx context.Context, logIds []int, cutoff ...int64) (int64, error) {
	if err := ctx.Err(); err != nil {
		return 0, err
	}
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) || len(logIds) == 0 {
		return 0, nil
	}
	tx := LOG_DB.WithContext(ctx).Where("log_id IN ?", logIds)
	if len(cutoff) > 0 && cutoff[0] > 0 {
		tx = tx.Where("created_at < ?", cutoff[0])
	}
	result := tx.Delete(&CreditLogSnapshot{})
	return result.RowsAffected, result.Error
}

// EnsureCreditLogSnapshotTableReady 清理任务删除日志前确认授信侧表可用，避免侧表缺失时日志已删而侧行无法清理。
func EnsureCreditLogSnapshotTableReady() error {
	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		return nil
	}
	if !LOG_DB.Migrator().HasTable(&CreditLogSnapshot{}) {
		return fmt.Errorf("credit_log_snapshot table is missing")
	}
	return nil
}

// DeleteOldLogBatch 删除一批过期日志并返回被删日志 id（ClickHouse 走单次 mutation，不返回 id）。
func DeleteOldLogBatch(ctx context.Context, targetTimestamp int64, limit int) (int64, []int, error) {
	if limit <= 0 {
		limit = 100
	}
	if nil != ctx.Err() {
		return 0, nil, ctx.Err()
	}

	if common.UsingLogDatabase(common.DatabaseTypeClickHouse) {
		// ClickHouse DELETE is a heavy mutation that rewrites data parts, so
		// per-batch mutations would be pathologically slow. Remove all matching
		// rows in a single synchronous mutation regardless of limit; the reported
		// count lets the caller's progress loop complete in one pass.
		total, err := CountOldLog(ctx, targetTimestamp)
		if err != nil {
			return 0, nil, err
		}
		if total == 0 {
			return 0, nil, nil
		}
		if err := LOG_DB.WithContext(ctx).Exec(
			"ALTER TABLE logs DELETE WHERE created_at < ? SETTINGS mutations_sync = 1",
			targetTimestamp,
		).Error; err != nil {
			return 0, nil, err
		}
		return total, nil, nil
	}

	var deleted int64
	var ids []int
	err := LOG_DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		if err := tx.Model(&Log{}).Where("created_at < ?", targetTimestamp).
			Order("id").Limit(limit).Pluck("id", &ids).Error; err != nil {
			return err
		}
		if len(ids) == 0 {
			return nil
		}
		result := tx.Where("id IN ? AND created_at < ?", ids, targetTimestamp).Delete(&Log{})
		if result.Error != nil {
			return result.Error
		}
		deleted = result.RowsAffected
		return nil
	})
	if err != nil {
		return 0, nil, err
	}
	return deleted, ids, nil
}
