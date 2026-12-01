package service

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Jev 每日告警：花费超阈值发一次、同一天不重复；零点后半小时内补查前一天；
// 用量数据缺失只看正常返回的调用、且不依赖花费阈值；同一轮命中多项合并成一条；
// 通道都发不出去时不记「已告警」；数据库没记住「已告警」时本进程也不重复发。

func setupCostAlertTest(t *testing.T, threshold float64) *[]string {
	t.Helper()
	setupJevCallTestDB(t)
	withDistillTestSetting(t, func(s *operation_setting.DistillDetectSetting) {
		s.JevDailyCostAlertUsd = threshold
	})
	distillJevAlertSentInMemory = sync.Map{}
	sent := []string{}
	previousSender := distillJevCostAlertSender
	distillJevCostAlertSender = func(text string) bool {
		sent = append(sent, text)
		return true
	}
	t.Cleanup(func() {
		distillJevCostAlertSender = previousSender
		distillJevAlertSentInMemory = sync.Map{}
	})
	return &sent
}

// seedJevCost / seedJevCalls 写的都是自动检测的调用（渠道 1）；告警只统计这类调用。
func seedJevCost(t *testing.T, at time.Time, cost float64) {
	t.Helper()
	c := cost
	require.NoError(t, model.DB.Create(&model.DistillJevCall{UserId: 1, ChannelId: 1, Outcome: "success", CostUsd: &c, CreatedAt: at}).Error)
}

// seedJevCalls 写 n 条某种结果、没有花费的调用。
func seedJevCalls(t *testing.T, at time.Time, n int, outcome string) {
	t.Helper()
	rows := make([]model.DistillJevCall, n)
	for i := range rows {
		rows[i] = model.DistillJevCall{UserId: 1, ChannelId: 1, Outcome: outcome, CreatedAt: at}
	}
	require.NoError(t, model.DB.CreateInBatches(rows, 200).Error)
}

// 设置页的手工试判（渠道 0）不计入告警：集中试判既不能稀释真实故障的失败率，
// 也不能单独把花费顶过阈值。
func TestAlertsIgnoreManualTrials(t *testing.T) {
	sent := setupCostAlertTest(t, 1.0)
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.Local)
	// 真实检测：120 次全部超时 → 应报失败率过高
	seedJevCalls(t, now.Add(-time.Hour), 120, "timeout")
	// 管理员集中试判 200 次，全部成功、各花 $0.01（合计 $2，超过阈值）
	trials := make([]model.DistillJevCall, 200)
	for i := range trials {
		c := 0.01
		trials[i] = model.DistillJevCall{UserId: 99, ChannelId: 0, Outcome: "success", CostUsd: &c, CreatedAt: now.Add(-time.Hour)}
	}
	require.NoError(t, model.DB.CreateInBatches(trials, 200).Error)

	assert.True(t, CheckDistillJevDailyCost(now))
	require.Len(t, *sent, 1)
	assert.Contains(t, (*sent)[0], "判定服务失败率过高")
	assert.Contains(t, (*sent)[0], "调用 120 次，正常返回 0 次")
	assert.NotContains(t, (*sent)[0], "花费超过阈值", "manual trials must not push the cost over the threshold")
}

func TestCostAlertFiresOnceWhenTodayExceedsThreshold(t *testing.T) {
	sent := setupCostAlertTest(t, 1.0)
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.Local)
	seedJevCost(t, now.Add(-2*time.Hour), 0.7)
	seedJevCost(t, now.Add(-1*time.Hour), 0.6)
	// 今天一次没有花费的调用（超时）：计入调用次数，不计入计费次数
	seedJevCalls(t, now.Add(-30*time.Minute), 1, "timeout")
	// 昨天的花费：15:00 不在零点后的补查窗口里，不会被检查，也不计入今天
	seedJevCost(t, now.AddDate(0, 0, -1), 5)

	assert.True(t, CheckDistillJevDailyCost(now))
	require.Len(t, *sent, 1)
	assert.Contains(t, (*sent)[0], "今日花费超过阈值（2026-11-30）")
	assert.Contains(t, (*sent)[0], "花费：$1.3000（阈值 $1.0000）")
	assert.Contains(t, (*sent)[0], "调用：3 次（其中计费 2 次）")
	assert.NotContains(t, (*sent)[0], "昨日")

	// 同一天再次检查不重复发送
	assert.False(t, CheckDistillJevDailyCost(now.Add(10*time.Minute)))
	assert.Len(t, *sent, 1)
}

func TestCostAlertSilentBelowThresholdOrWhenDisabled(t *testing.T) {
	sent := setupCostAlertTest(t, 1.0)
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.Local)
	seedJevCost(t, now.Add(-time.Hour), 0.9)
	assert.False(t, CheckDistillJevDailyCost(now))

	operation_setting.GetDistillDetectSetting().JevDailyCostAlertUsd = 0
	seedJevCost(t, now.Add(-time.Minute), 100)
	assert.False(t, CheckDistillJevDailyCost(now))
	assert.Empty(t, *sent)
}

// 通道都没配置（发送返回 false）：不记「今天已告警」，配好通道后同一天还能补发。
func TestCostAlertRetriesWhenNoChannelDelivered(t *testing.T) {
	sent := setupCostAlertTest(t, 1.0)
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.Local)
	seedJevCost(t, now.Add(-time.Hour), 2)

	distillJevCostAlertSender = func(string) bool { return false }
	assert.False(t, CheckDistillJevDailyCost(now))
	assert.Empty(t, model.GetOptionString(distillJevCostAlertDateKey))

	distillJevCostAlertSender = func(text string) bool { *sent = append(*sent, text); return true }
	assert.True(t, CheckDistillJevDailyCost(now.Add(10*time.Minute)))
	assert.Len(t, *sent, 1)
}

// 跨零点：23:55 才超限、下一次检查已是 00:05，前一天的告警必须补发，且只补一次。
func TestCostAlertCatchesUpThePreviousDayAfterMidnight(t *testing.T) {
	sent := setupCostAlertTest(t, 1.0)
	seedJevCost(t, time.Date(2026, 11, 29, 23, 55, 0, 0, time.Local), 2)

	next := time.Date(2026, 11, 30, 0, 5, 0, 0, time.Local)
	assert.True(t, CheckDistillJevDailyCost(next))
	require.Len(t, *sent, 1)
	assert.Contains(t, (*sent)[0], "昨日花费超过阈值（2026-11-29）")

	assert.False(t, CheckDistillJevDailyCost(next.Add(10*time.Minute)), "the previous day is reported only once")
	assert.Len(t, *sent, 1)
}

// 零点 30 分钟之后不再查前一天：前一天即使超限，00:40 也不会再去统计它。
func TestCostAlertOnlyChecksThePreviousDayRightAfterMidnight(t *testing.T) {
	sent := setupCostAlertTest(t, 1.0)
	seedJevCost(t, time.Date(2026, 11, 29, 23, 55, 0, 0, time.Local), 2)

	assert.False(t, CheckDistillJevDailyCost(time.Date(2026, 11, 30, 0, 40, 0, 0, time.Local)))
	assert.Empty(t, *sent)
}

// 同一轮命中多项（昨日花费 + 今日花费 + 今日用量缺失）合并成一条消息，各项分别记为已告警。
func TestAlertsInTheSameRoundAreMergedIntoOneMessage(t *testing.T) {
	sent := setupCostAlertTest(t, 1.0)
	seedJevCost(t, time.Date(2026, 11, 29, 22, 0, 0, 0, time.Local), 2)
	now := time.Date(2026, 11, 30, 0, 20, 0, 0, time.Local)
	seedJevCost(t, now.Add(-10*time.Minute), 3)
	seedJevCalls(t, now.Add(-5*time.Minute), 150, "success") // 正常返回但没有用量

	assert.True(t, CheckDistillJevDailyCost(now))
	require.Len(t, *sent, 1, "one message per round")
	msg := (*sent)[0]
	assert.Contains(t, msg, "昨日花费超过阈值")
	assert.Contains(t, msg, "今日花费超过阈值")
	assert.Contains(t, msg, "今日用量数据缺失")
	assert.Equal(t, 3, strings.Count(msg, "■ "))

	assert.False(t, CheckDistillJevDailyCost(now.Add(5*time.Minute)))
	assert.Len(t, *sent, 1)
}

// 已告警日期只保留最近两天，不会无限增长。
func TestCostAlertDedupKeepsOnlyTheLastTwoDays(t *testing.T) {
	setupCostAlertTest(t, 1.0)
	for _, d := range []string{"2026-11-27", "2026-11-28", "2026-11-29", "2026-11-30"} {
		markDistillJevAlertSent(distillJevCostAlertDateKey, d)
	}
	assert.Equal(t, "2026-11-30,2026-11-29", model.GetOptionString(distillJevCostAlertDateKey))
}

// 用量数据缺失：正常返回 ≥ 100 次、有用量的不到 10%，发一条提醒，且只发一次。
// 花费阈值为 0（默认关闭）时也要检查。
func TestUsageMissingAlertFiresEvenWithoutACostThreshold(t *testing.T) {
	sent := setupCostAlertTest(t, 0)
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.Local)
	seedJevCalls(t, now.Add(-time.Hour), 120, "success")
	seedJevCost(t, now.Add(-time.Hour), 0.01)

	assert.True(t, CheckDistillJevDailyCost(now))
	require.Len(t, *sent, 1)
	assert.Contains(t, (*sent)[0], "今日用量数据缺失")
	assert.Contains(t, (*sent)[0], "判定服务正常返回 121 次，其中有用量数据的只有 1 次")
	assert.NotContains(t, (*sent)[0], "花费超过阈值")

	assert.False(t, CheckDistillJevDailyCost(now.Add(10*time.Minute)))
	assert.Len(t, *sent, 1)
}

// Jev 宕机（大量超时 / HTTP 错误）不能被当成「改了字段名」：这些调用不计入用量比例；
// 但失败率过高这一项要单独报出来。
func TestUsageMissingAlertIgnoresTimeoutsAndHTTPErrors(t *testing.T) {
	sent := setupCostAlertTest(t, 0)
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.Local)
	seedJevCalls(t, now.Add(-time.Hour), 300, "timeout")
	seedJevCalls(t, now.Add(-time.Hour), 200, "http_error")
	for i := 0; i < 20; i++ { // 正常返回的 20 次全部有用量
		seedJevCost(t, now.Add(-time.Hour), 0.001)
	}

	assert.True(t, CheckDistillJevDailyCost(now))
	require.Len(t, *sent, 1)
	assert.NotContains(t, (*sent)[0], "用量数据缺失")
	assert.Contains(t, (*sent)[0], "判定服务失败率过高")
}

// 正常返回的调用里缺用量、同时还有失败：用量一项写明失败次数（不计入比例）。
func TestUsageMissingAlertMentionsFailures(t *testing.T) {
	sent := setupCostAlertTest(t, 0)
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.Local)
	seedJevCalls(t, now.Add(-time.Hour), 100, "success")
	seedJevCalls(t, now.Add(-time.Hour), 30, "timeout")

	assert.True(t, CheckDistillJevDailyCost(now))
	require.Len(t, *sent, 1)
	assert.Contains(t, (*sent)[0], "用量数据缺失")
	assert.Contains(t, (*sent)[0], "另有超时 / 错误 30 次")
	assert.NotContains(t, (*sent)[0], "失败率过高", "30/130 failed is below the failure threshold")
}

// Jev 全挂：花费为 0、正常返回为 0，花费与用量两项都不会触发，失败率一项必须报出来，且只报一次。
func TestFailureAlertFiresWhenTheJudgeIsCompletelyDown(t *testing.T) {
	sent := setupCostAlertTest(t, 1.0)
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.Local)
	seedJevCalls(t, now.Add(-time.Hour), 150, "timeout")

	assert.True(t, CheckDistillJevDailyCost(now))
	require.Len(t, *sent, 1)
	assert.Contains(t, (*sent)[0], "今日判定服务失败率过高")
	assert.Contains(t, (*sent)[0], "调用 150 次，正常返回 0 次，超时 / 错误 150 次")
	assert.Contains(t, (*sent)[0], "请先排查判定服务是否可用")
	assert.NotContains(t, (*sent)[0], "花费超过阈值")
	assert.NotContains(t, (*sent)[0], "用量数据缺失")

	assert.False(t, CheckDistillJevDailyCost(now.Add(10*time.Minute)))
	assert.Len(t, *sent, 1)
}

// 1000 次里只有 90 次正常返回（正常返回不到 100 次，用量一项不判断）：失败率一项照样报出。
func TestFailureAlertFiresWhenMostCallsFail(t *testing.T) {
	sent := setupCostAlertTest(t, 0)
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.Local)
	seedJevCalls(t, now.Add(-time.Hour), 910, "http_error")
	for i := 0; i < 90; i++ {
		seedJevCost(t, now.Add(-time.Hour), 0.0001)
	}

	assert.True(t, CheckDistillJevDailyCost(now))
	require.Len(t, *sent, 1)
	assert.Contains(t, (*sent)[0], "调用 1000 次，正常返回 90 次，超时 / 错误 910 次")
}

// 调用太少、或者失败不到一半时不报失败率。
func TestFailureAlertStaysQuietWhenFailuresAreFew(t *testing.T) {
	sent := setupCostAlertTest(t, 0)
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.Local)
	seedJevCalls(t, now.Add(-time.Hour), 80, "timeout") // 不到 100 次
	assert.False(t, CheckDistillJevDailyCost(now))

	for i := 0; i < 100; i++ { // 180 次里正常返回 100 次，超过一半
		seedJevCost(t, now.Add(-time.Hour), 0.0001)
	}
	assert.False(t, CheckDistillJevDailyCost(now))
	assert.Empty(t, *sent)
}

// 正常返回的调用太少、或者有用量的占比正常时不提醒。
func TestUsageMissingAlertStaysQuietWhenUsageIsNormal(t *testing.T) {
	sent := setupCostAlertTest(t, 1.0)
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.Local)
	seedJevCalls(t, now.Add(-time.Hour), 50, "success") // 不到 100 次
	assert.False(t, CheckDistillJevDailyCost(now))

	seedJevCalls(t, now.Add(-time.Hour), 60, "success")
	for i := 0; i < 20; i++ { // 20/130 ≈ 15%，高于 10%
		seedJevCost(t, now.Add(-time.Hour), 0.001)
	}
	assert.False(t, CheckDistillJevDailyCost(now))
	assert.Empty(t, *sent)
}

// 数据库没记住「已告警」（这里直接清掉 options 模拟写入失败 / 被同步覆盖）：
// 本进程的内存记录兜底，不会每一轮重发。
func TestCostAlertDoesNotResendWhenTheDedupRecordIsLost(t *testing.T) {
	sent := setupCostAlertTest(t, 1.0)
	now := time.Date(2026, 11, 30, 15, 0, 0, 0, time.Local)
	seedJevCost(t, now.Add(-time.Hour), 2)

	assert.True(t, CheckDistillJevDailyCost(now))
	require.NoError(t, model.UpdateOption(distillJevCostAlertDateKey, ""))

	assert.False(t, CheckDistillJevDailyCost(now.Add(10*time.Minute)))
	assert.Len(t, *sent, 1)
}

// 未开启、未配置的通道一律跳过，不报错：返回 false。
func TestSendCostAlertSkipsUnconfiguredChannels(t *testing.T) {
	withDistillTestSetting(t, func(s *operation_setting.DistillDetectSetting) {
		s.AlertTelegram = true
		s.TgBotToken = ""
		s.TgChatId = ""
		s.AlertWeCom = true
		s.WeComWebhookUrl = ""
	})
	assert.False(t, sendDistillJevCostAlert("text"))

	withDistillTestSetting(t, func(s *operation_setting.DistillDetectSetting) {
		s.AlertTelegram = false
		s.TgBotToken = "token"
		s.TgChatId = "chat"
		s.AlertWeCom = false
		s.WeComWebhookUrl = "https://qyapi.weixin.qq.com/cgi-bin/webhook/send?key=x"
	})
	assert.False(t, sendDistillJevCostAlert("text"))
}
