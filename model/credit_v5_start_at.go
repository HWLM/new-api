package model

import (
	"errors"
	"strconv"
	"strings"
	"time"
)

// CreditV5StartAtOptionKey 是"授信 v5 口径生效时间"的 options 键，值为 Unix 秒。
//
// 迁移方案用它把"取快照/回填旧账"和"新口径对外生效"分开：
//   - 未配置（或空值）：不启用手动生效时间，保持原有行为（新口径立即生效）；
//   - 配置为未来时间 D：D 之前新口径统计仍走旧 quota/logs 口径；到 D（含）起
//     切到 credited_quota/credit_log_snapshot 口径。
//
// 所有实例读同一个 options 值，不依赖各实例的本地配置；到点自动生效，不需要重启。
const CreditV5StartAtOptionKey = "credit_v5_start_at"

// CreditV5MutationFrozenOptionKey 是授信 v5 迁移期间"管理端授信写冻结"的 options 键。
// 取快照、回填旧账到 D 日生效之间，管理员不能再新增/冲回/回款/补录授信，
// 否则回填结果会立刻过期。客户普通请求不受影响。
const CreditV5MutationFrozenOptionKey = "credit_v5_mutation_frozen"

// CreditV5StartAt 返回授信 v5 新口径的生效时间（Unix 秒）。0 表示没有配置。
// 无效值一律按未配置处理（保持当前代码的原有行为），避免一个错字让所有节点行为突变。
func CreditV5StartAt() int64 {
	raw := strings.TrimSpace(GetOptionString(CreditV5StartAtOptionKey))
	if raw == "" {
		return 0
	}
	value, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || value <= 0 {
		return 0
	}
	return value
}

// ValidateCreditV5StartAt 校验 options 接口写入的生效时间。
// 允许空值或 "0"（关闭生效时间开关）；其余必须是本地时间 00:00:00 的 Unix 秒，
// 因为统计口径按自然日整天切换，不能设在一天中间。
func ValidateCreditV5StartAt(value string) error {
	raw := strings.TrimSpace(value)
	if raw == "" || raw == "0" {
		return nil
	}
	startAt, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || startAt <= 0 {
		return errors.New("credit_v5_start_at 必须是 Unix 秒时间戳")
	}
	local := time.Unix(startAt, 0).In(time.Local)
	if local.Hour() != 0 || local.Minute() != 0 || local.Second() != 0 {
		return errors.New("credit_v5_start_at 必须是本地时间 00:00:00，口径按自然日整天切换")
	}
	return nil
}

func creditV5BoolOptionEnabled(value string) bool {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "true", "1":
		return true
	default:
		return false
	}
}

// CreditV5MutationsFrozen 返回当前是否处在迁移冻结窗口（管理端授信写禁止）。
//
// 冻结开关由管理端按钮即时修改：各个实例的 OptionMap 刷新有间隔，所以这里
// 直接读 options 表拿当前值，保证刚点完冻结后其他实例的下一个授信写也会被拦住。
// 读不到数据库时退回本实例的 OptionMap（正常路径下 DB 可用）。
func CreditV5MutationsFrozen() bool {
	if DB != nil {
		var values []string
		if err := DB.Model(&Option{}).
			Where("key = ?", CreditV5MutationFrozenOptionKey).
			Pluck("value", &values).Error; err == nil && len(values) > 0 {
			return creditV5BoolOptionEnabled(values[0])
		}
	}
	return creditV5BoolOptionEnabled(GetOptionString(CreditV5MutationFrozenOptionKey))
}

// ValidateCreditV5MutationFrozen 校验冻结开关只能是布尔字符串。
func ValidateCreditV5MutationFrozen(value string) error {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "true", "false", "1", "0":
		return nil
	default:
		return errors.New("credit_v5_mutation_frozen 只能是 true 或 false")
	}
}

// CreditV5CutoverDate 返回生效日 D 的本地日期（YYYY-MM-DD）。
// vip_daily_consumptions.stat_date 用的是业务本地自然日，这里必须用同一时区。
// 未配置时返回空串。
func CreditV5CutoverDate() string {
	startAt := CreditV5StartAt()
	if startAt == 0 {
		return ""
	}
	return time.Unix(startAt, 0).In(time.Local).Format("2006-01-02")
}

// CreditV5Active 返回在 now 这一刻是否已经进入新口径。
// 未配置生效时间时为 true，保持不配置时的原有行为（与改造前的代码一致）。
func CreditV5Active(now time.Time) bool {
	startAt := CreditV5StartAt()
	return startAt == 0 || now.Unix() >= startAt
}

// CreditV5ActiveNow 是 CreditV5Active 的当前时间版本。
func CreditV5ActiveNow() bool {
	return CreditV5Active(time.Now())
}

// SumNetQuotaByUsersFromLogs 是授信 v5 生效前的“旧口径”当日净消耗：
// 直接从 logs 的消费/退款日志按用户聚合，不读 credit_log_snapshot。
// 生效后同一统计改读请求开始时冻结的授信快照（见 controller.sumTodayConsumptionByUsers）。
func SumNetQuotaByUsersFromLogs(startTs, endTs int64, userIds []int) (map[int]int64, error) {
	type row struct {
		UserId int
		Total  int64
	}
	var rows []row
	if len(userIds) == 0 {
		return map[int]int64{}, nil
	}
	if err := LOG_DB.Model(&Log{}).
		Where("type IN ?", NetQuotaSumTypes()).
		Where("user_id IN ?", userIds).
		Where("created_at >= ? AND created_at <= ?", startTs, endTs).
		Select("user_id, " + NetQuotaSumExpr() + " AS total").
		Group("user_id").
		Scan(&rows).Error; err != nil {
		return nil, err
	}
	result := make(map[int]int64, len(rows))
	for _, r := range rows {
		result[r.UserId] = r.Total
	}
	return result, nil
}
