package model

import (
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// tCreditV5SetOption 临时写入/清理授信 v5 生效时间配置，不影响同包其他用例。
func tCreditV5SetOption(t *testing.T, value string) {
	t.Helper()
	common.OptionMapRWMutex.Lock()
	previous, existed := common.OptionMap[CreditV5StartAtOptionKey]
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	if value == "" {
		delete(common.OptionMap, CreditV5StartAtOptionKey)
	} else {
		common.OptionMap[CreditV5StartAtOptionKey] = value
	}
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		defer common.OptionMapRWMutex.Unlock()
		if existed {
			common.OptionMap[CreditV5StartAtOptionKey] = previous
		} else {
			delete(common.OptionMap, CreditV5StartAtOptionKey)
		}
	})
}

func TestCreditV5StartAtMissingKeepsCurrentBehavior(t *testing.T) {
	tCreditV5SetOption(t, "")
	assert.Zero(t, CreditV5StartAt())
	assert.Empty(t, CreditV5CutoverDate())
	assert.True(t, CreditV5Active(time.Now()), "未配置时保持改造前的原有行为")
}

func TestCreditV5StartAtBoundary(t *testing.T) {
	now := time.Now()
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).AddDate(0, 0, 1)
	tCreditV5SetOption(t, strconv.FormatInt(start.Unix(), 10))

	require.EqualValues(t, start.Unix(), CreditV5StartAt())
	assert.Equal(t, start.Format("2006-01-02"), CreditV5CutoverDate())
	assert.False(t, CreditV5Active(start.Add(-time.Second)), "生效前仍是旧口径")
	assert.True(t, CreditV5Active(start), "生效时刻起进入新口径")
	assert.True(t, CreditV5Active(start.Add(time.Second)))
}

func TestCreditV5StartAtInvalidValueDoesNotActivateSwitch(t *testing.T) {
	tCreditV5SetOption(t, "not-a-time")
	assert.Zero(t, CreditV5StartAt())
	assert.Empty(t, CreditV5CutoverDate())
	assert.True(t, CreditV5Active(time.Now()))
}

func TestValidateCreditV5StartAt(t *testing.T) {
	now := time.Now()
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())

	assert.NoError(t, ValidateCreditV5StartAt(""))
	assert.NoError(t, ValidateCreditV5StartAt("0"))
	assert.NoError(t, ValidateCreditV5StartAt(strconv.FormatInt(midnight.Unix(), 10)))
	assert.NoError(t, ValidateCreditV5StartAt(" "+strconv.FormatInt(midnight.Unix(), 10)+" "))

	for _, invalid := range []string{"not-a-time", "-1", "0.5"} {
		assert.Error(t, ValidateCreditV5StartAt(invalid), invalid)
	}
	notMidnight := midnight.Add(18 * time.Hour)
	assert.Error(t, ValidateCreditV5StartAt(strconv.FormatInt(notMidnight.Unix(), 10)),
		"口径按自然日整天切，不能指定一天中间的时分秒")
}

func TestValidateCreditV5MutationFrozen(t *testing.T) {
	for _, valid := range []string{"", "true", "false", "1", "0", " TRUE "} {
		assert.NoError(t, ValidateCreditV5MutationFrozen(valid), valid)
	}
	assert.Error(t, ValidateCreditV5MutationFrozen("yes"))
	assert.Error(t, ValidateCreditV5MutationFrozen("2"))
}
