// Package pricing_group_setting 保存定价分组 v4 中与运行时开关、倍率取值
// 校验相关的全局设置。
package pricing_group_setting

import (
	"errors"
	"fmt"
	"math"
	"sync/atomic"

	"github.com/QuantumNous/new-api/common"
)

// 倍率来源（v4）：日志 other 里的 ratio_source。
const (
	RatioSourceUser     = "user"     // 用户级倍率（固定倍率或点差算出的结果）
	RatioSourceDefault  = "default"  // 定价分组 default_ratio
	RatioSourceFallback = "fallback" // 兜底 1.0，需告警
)

// 用户级定价模式（单选）：
//   - fixed 固定倍率：设置多少就是多少，不跟随分组基础倍率
//   - spread 倍率点差：实际倍率 = 基础倍率 + 点差，基础倍率变化时跟随变化
const (
	PricingModeFixed  = "fixed"
	PricingModeSpread = "spread"
)

// 分组默认倍率取值范围（v4）：[0.01, 100]。
const (
	MinRatio = 0.01
	MaxRatio = 100.0
)

// PricingGroupV2ReadOption 控制是否切到定价分组新表的读取路径。
// 关闭时保持旧的 GroupRatio / GroupGroupRatio 读取逻辑，用于回滚。
const PricingGroupV2ReadOption = "PricingGroupV2Read"

var pricingGroupV2Read atomic.Bool

// MigrationToolsEnabled controls operator access to the migration APIs.
var MigrationToolsEnabled = false

// InitEnv must run after common.InitEnv has loaded .env.
func InitEnv() {
	MigrationToolsEnabled = common.GetEnvOrDefaultBool("PRICING_GROUP_MIGRATION_TOOLS_ENABLED", false)
}

func IsPricingGroupV2ReadEnabled() bool {
	return pricingGroupV2Read.Load()
}

func SetPricingGroupV2ReadEnabled(enabled bool) {
	pricingGroupV2Read.Store(enabled)
}

// AllowZeroRatioOption 是「分组默认倍率允许填 0」的全局开关。
// 0 倍率即免费分组，默认关闭，避免管理员误填 0 把一整组渠道打成免费。
const AllowZeroRatioOption = "PricingGroupAllowZeroRatio"

var allowZeroRatio atomic.Bool

func IsAllowZeroRatioEnabled() bool {
	return allowZeroRatio.Load()
}

func SetAllowZeroRatioEnabled(enabled bool) {
	allowZeroRatio.Store(enabled)
}

// 校验失败一律返回 sentinel error，由 controller 映射成 i18n 文案。
// 这里不拼中文：错误的展示语言取决于请求方，与校验逻辑无关。
var (
	ErrRatioNotFinite      = errors.New("pricing ratio must be a finite number")
	ErrRatioNegative       = errors.New("pricing ratio must not be negative")
	ErrRatioZeroNotAllowed = errors.New("zero ratio requires the free-group switch")
	ErrRatioOutOfRange     = errors.New("pricing ratio out of range")
	ErrSpreadNotFinite     = errors.New("pricing spread must be a finite number")
	ErrSpreadBelowZero     = errors.New("base ratio plus spread must not be negative")
)

// ValidateRatio 校验分组默认倍率（v4）：[0.01, 100]。
func ValidateRatio(ratio float64, allowZero bool) error {
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) {
		return ErrRatioNotFinite
	}
	if ratio < 0 {
		return ErrRatioNegative
	}
	if ratio == 0 {
		if allowZero {
			return nil
		}
		return ErrRatioZeroNotAllowed
	}
	if ratio < MinRatio || ratio > MaxRatio {
		return ErrRatioOutOfRange
	}
	return nil
}

// ValidateFixedRatio 校验用户级固定倍率：[0.01, 100]，0 需开启免费开关。
// 不要求与分组基础倍率比较大小。
func ValidateFixedRatio(ratio float64) error {
	if math.IsNaN(ratio) || math.IsInf(ratio, 0) {
		return ErrRatioNotFinite
	}
	if ratio < 0 {
		return ErrRatioNegative
	}
	if math.Round(ratio*10000) == 0 {
		// 与计价侧同一口径：4 位小数取整后为 0 就是免费分组，必须显式开启开关。
		if !IsAllowZeroRatioEnabled() {
			return ErrRatioZeroNotAllowed
		}
		return nil
	}
	if ratio < MinRatio || ratio > MaxRatio {
		return ErrRatioOutOfRange
	}
	return nil
}

// ValidateSpread 校验倍率点差：实际倍率 = 基础倍率 + 点差（加减，不是百分比）。
// 点差可为负数（向下调整），生效倍率须在 [0.01, 100] 内，0 需开启免费开关。
func ValidateSpreadAgainstBase(spread, baseRatio float64) error {
	if math.IsNaN(spread) || math.IsInf(spread, 0) {
		return ErrSpreadNotFinite
	}
	// 与计价侧一致：先按 4 位小数取整，再做区间判断。
	effective := math.Round((baseRatio+spread)*10000) / 10000
	if effective < 0 {
		return ErrSpreadBelowZero
	}
	if effective == 0 {
		if !IsAllowZeroRatioEnabled() {
			return ErrRatioZeroNotAllowed
		}
		return nil
	}
	if effective < MinRatio || effective > MaxRatio {
		return ErrRatioOutOfRange
	}
	return nil
}

// NormalizePricingMode 空值按固定倍率处理，兼容老数据。
func NormalizePricingMode(mode string) string {
	if mode == PricingModeSpread {
		return PricingModeSpread
	}
	return PricingModeFixed
}

// WarnRatioFallback 记录一次倍率兜底，供监控「倍率回退 fallback」告警。
func WarnRatioFallback(userId int, groupName string) {
	common.SysError(fmt.Sprintf("pricing ratio fallback to 1.0: user_id=%d group=%s", userId, groupName))
}
