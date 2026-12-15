package pricing_group_setting

import (
	"errors"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestMigrationToolsUsesEnvironmentAtInitialization(t *testing.T) {
	previous := MigrationToolsEnabled
	t.Cleanup(func() { MigrationToolsEnabled = previous })
	t.Setenv("PRICING_GROUP_MIGRATION_TOOLS_ENABLED", "")
	InitEnv()
	assert.False(t, MigrationToolsEnabled, "migration tools must default to disabled")
	t.Setenv("PRICING_GROUP_MIGRATION_TOOLS_ENABLED", "false")
	InitEnv()
	assert.False(t, MigrationToolsEnabled)
	t.Setenv("PRICING_GROUP_MIGRATION_TOOLS_ENABLED", "true")
	InitEnv()
	assert.True(t, MigrationToolsEnabled)
}

func TestValidateRatio(t *testing.T) {
	tests := []struct {
		name      string
		ratio     float64
		allowZero bool
		want      error
	}{
		{name: "valid", ratio: 1.5},
		{name: "min boundary", ratio: MinRatio},
		{name: "max boundary", ratio: MaxRatio},
		{name: "NaN", ratio: math.NaN(), want: ErrRatioNotFinite},
		{name: "positive infinity", ratio: math.Inf(1), want: ErrRatioNotFinite},
		{name: "negative", ratio: -0.1, want: ErrRatioNegative},
		{name: "zero without switch", ratio: 0, want: ErrRatioZeroNotAllowed},
		{name: "zero with switch", ratio: 0, allowZero: true},
		{name: "below min", ratio: 0.001, want: ErrRatioOutOfRange},
		{name: "above max", ratio: MaxRatio + 1, want: ErrRatioOutOfRange},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := ValidateRatio(test.ratio, test.allowZero)
			if test.want == nil {
				assert.NoError(t, err)
				return
			}
			assert.True(t, errors.Is(err, test.want), "unexpected error: %v", err)
		})
	}
}

func TestValidateFixedRatio(t *testing.T) {
	previous := IsAllowZeroRatioEnabled()
	t.Cleanup(func() { SetAllowZeroRatioEnabled(previous) })
	SetAllowZeroRatioEnabled(false)
	assert.ErrorIs(t, ValidateFixedRatio(0), ErrRatioZeroNotAllowed)
	assert.ErrorIs(t, ValidateFixedRatio(0.00001), ErrRatioZeroNotAllowed)
	SetAllowZeroRatioEnabled(true)
	assert.NoError(t, ValidateFixedRatio(0))
	// 用户专属倍率与分组默认倍率同口径：[0.01, 100]（需求：倍率取值范围 0.01～100）。
	assert.ErrorIs(t, ValidateFixedRatio(1000), ErrRatioOutOfRange)
	assert.ErrorIs(t, ValidateFixedRatio(0.005), ErrRatioOutOfRange)
	assert.ErrorIs(t, ValidateFixedRatio(100.01), ErrRatioOutOfRange)
	assert.NoError(t, ValidateFixedRatio(MinRatio))
	assert.NoError(t, ValidateFixedRatio(MaxRatio))
	assert.ErrorIs(t, ValidateFixedRatio(-0.01), ErrRatioNegative)
	assert.ErrorIs(t, ValidateFixedRatio(math.NaN()), ErrRatioNotFinite)
	assert.ErrorIs(t, ValidateFixedRatio(math.Inf(1)), ErrRatioNotFinite)
}

func TestValidateSpreadAgainstBase(t *testing.T) {
	assert.NoError(t, ValidateSpreadAgainstBase(0.5, 1))
	previous := IsAllowZeroRatioEnabled()
	t.Cleanup(func() { SetAllowZeroRatioEnabled(previous) })
	SetAllowZeroRatioEnabled(false)
	assert.ErrorIs(t, ValidateSpreadAgainstBase(-1, 1), ErrRatioZeroNotAllowed)
	SetAllowZeroRatioEnabled(true)
	assert.NoError(t, ValidateSpreadAgainstBase(-1, 1))
	assert.ErrorIs(t, ValidateSpreadAgainstBase(-1.01, 1), ErrSpreadBelowZero)
	assert.ErrorIs(t, ValidateSpreadAgainstBase(math.Inf(1), 1), ErrSpreadNotFinite)
	// 生效倍率（基础 + 点差）必须落在 [0.01, 100]。
	assert.NoError(t, ValidateSpreadAgainstBase(99, 1), "生效 100 为上边界")
	assert.NoError(t, ValidateSpreadAgainstBase(-0.99, 1), "生效 0.01 为下边界")
	assert.ErrorIs(t, ValidateSpreadAgainstBase(100, 1), ErrRatioOutOfRange, "生效 101 超上限")
	assert.ErrorIs(t, ValidateSpreadAgainstBase(-0.995, 1), ErrRatioOutOfRange, "生效 0.005 低于下限")
}
