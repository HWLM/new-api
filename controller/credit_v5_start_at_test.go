package controller

import (
	"strconv"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func tCreditV5SetStartAt(t *testing.T, value string) {
	t.Helper()
	common.OptionMapRWMutex.Lock()
	previous, existed := common.OptionMap[model.CreditV5StartAtOptionKey]
	if common.OptionMap == nil {
		common.OptionMap = make(map[string]string)
	}
	if value == "" {
		delete(common.OptionMap, model.CreditV5StartAtOptionKey)
	} else {
		common.OptionMap[model.CreditV5StartAtOptionKey] = value
	}
	common.OptionMapRWMutex.Unlock()
	t.Cleanup(func() {
		common.OptionMapRWMutex.Lock()
		defer common.OptionMapRWMutex.Unlock()
		if existed {
			common.OptionMap[model.CreditV5StartAtOptionKey] = previous
		} else {
			delete(common.OptionMap, model.CreditV5StartAtOptionKey)
		}
	})
}

// TestCreditV5StartAtGatesConsumptionReadPaths 验证"生效时间之前走旧口径、到点自动走新口径"：
//   - D 之前：历史日读旧 quota；今天从 logs 聚合，不读快照；
//   - D 当天起：D 之前的历史日期仍读旧 quota，D 当天读 snapshot；
//   - 未配置：保持改造前的新口径行为（由现有全量测试覆盖）。
func TestCreditV5StartAtGatesConsumptionReadPaths(t *testing.T) {
	mainDB, logDB := t007bCSetup(t)
	now := time.Now()
	today := now.Format("2006-01-02")
	yesterday := now.AddDate(0, 0, -1).Format("2006-01-02")
	todayStart := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location()).Unix()
	tomorrowStart := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, now.Location()).Unix()

	t007bCSeedUser(t, mainDB, 1, "cutover")
	t007bCSeedCredit(t, mainDB, 1, model.CreditRecordTypeCredit, 100, now.Unix())
	// 历史行故意让 quota 与 credited_quota 不同：旧口径 18 美元，新口径 0.6 美元。
	t007bCSeedVip(t, mainDB, 1, yesterday, 9_000_000, 300_000)
	// 今日旧日志 500000（1 美元）；今日快照 200000（0.4 美元）。
	t007bCSeedLog(t, logDB, 1, model.LogTypeConsume, 500_000, now.Unix())
	t007bCSeedSnapshot(t, logDB, 1, 1, 200_000, now.Unix())

	// D = 次日 00:00：今天还没生效，必须走旧口径。
	tCreditV5SetStartAt(t, strconv.FormatInt(tomorrowStart, 10))
	todayQuota, err := sumTodayConsumptionByUsers(todayStart, now.Unix(), []int{1})
	require.NoError(t, err)
	assert.EqualValues(t, 500_000, todayQuota[1], "D 前今日读 logs 净消耗，不读快照")
	history, err := sumCreditConsumptionByUsers(yesterday, yesterday, []int{1})
	require.NoError(t, err)
	assert.InDelta(t, 18.0, history[1], 1e-9, "D 前历史日读旧 quota")
	monthlyBefore, err := sumCreditConsumptionByUserMonth(t007bCMonthOf(yesterday), t007bCMonthOf(today), []int{1})
	require.NoError(t, err)
	var monthlyBeforeTotal float64
	for _, v := range monthlyBefore {
		monthlyBeforeTotal += v
	}
	assert.InDelta(t, 19.0, monthlyBeforeTotal, 1e-9, "D 前月度=旧 quota 18+今日 logs 1")

	// D = 今天 00:00：今天开始走新口径；昨天仍保留旧口径。
	tCreditV5SetStartAt(t, strconv.FormatInt(todayStart, 10))
	todayQuota, err = sumTodayConsumptionByUsers(todayStart, now.Unix(), []int{1})
	require.NoError(t, err)
	assert.EqualValues(t, 200_000, todayQuota[1], "D 起今日读请求快照")
	history, err = sumCreditConsumptionByUsers(yesterday, yesterday, []int{1})
	require.NoError(t, err)
	assert.InDelta(t, 18.0, history[1], 1e-9, "D 之前的历史日期仍读旧 quota")
	monthlyAfter, err := sumCreditConsumptionByUserMonth(t007bCMonthOf(yesterday), t007bCMonthOf(today), []int{1})
	require.NoError(t, err)
	var monthlyAfterTotal float64
	for _, v := range monthlyAfter {
		monthlyAfterTotal += v
	}
	assert.InDelta(t, 18.4, monthlyAfterTotal, 1e-9, "D 起月度=旧日期 quota 18+今日快照 0.4")
}
