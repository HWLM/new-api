package service

import (
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
)

// Jev 每日告警（主节点每 10 分钟检查一次）：
//
//  1. 花费超阈值：设置了阈值（> 0）时检查，当天累计花费超过阈值告警，每天最多一次。
//  2. 用量数据缺失：**始终检查**（与花费阈值无关）。只看判定服务正常返回的调用
//     （success / parse_error）：≥ 100 次但有用量数据的不到 10% 时告警，每天最多一次。
//     防的是 Jev 改了 usage 字段名——那时花费全是 NULL，花费告警永远不触发。
//     超时 / 网络错误 / HTTP 错误本来就没有用量，不计入，免得 Jev 宕机被误判成字段改名；
//     这些失败次数另外写进正文。
//  3. 判定服务失败率过高：**始终检查**。当天调用 ≥ 100 次、正常返回的不到一半时告警，
//     每天最多一次。Jev 全挂时花费和正常返回都是 0，前两项都不会触发，靠这一项报出来。
//
// 通道：蒸馏检测卡片里**已开启且已配置**的 Telegram / 企业微信；都没配置时什么也不发、
// 不报错。两个通道都发不出去时不记「已告警」，下一轮再试。
//
// 同一轮命中的多项（昨日 / 今日 × 花费 / 用量 / 失败率）合并成一条消息发出。
//
// 「一天」按服务器本地时区划分，时区名写进告警正文。
//
// 跨零点：零点后的前 30 分钟内每轮先补查前一天整天，再查当天；其余时间只查当天。
// 否则 23:55 才超限、或者 23:5x 发送失败 / 重启，前一天就永远不会告警。
// 主节点在 00:30 之后才恢复的话，前一天的告警不会补发（发布手册里注明）。
//
// 去重：已告警的日期记在 options 表（重启、切换主节点后都不会重复发），只保留最近两天；
// 另外在进程内存里也记一份，数据库写入失败时至少本进程不会反复重发。
const (
	distillJevCostAlertDateKey    = "distill_jev_cost_alert_date"
	distillJevUsageAlertDateKey   = "distill_jev_usage_alert_date"
	distillJevFailureAlertDateKey = "distill_jev_failure_alert_date"

	// 用量缺失告警的判定条件：正常返回的调用至少这么多次，且有用量的占比低于这个比例。
	distillJevUsageAlertMinCalls    = 100
	distillJevUsageAlertBilledRatio = 0.1
	// 失败率告警的判定条件：全部调用至少这么多次，且正常返回的占比低于这个比例。
	distillJevFailureAlertMinCalls       = 100
	distillJevFailureAlertRespondedRatio = 0.5
	// 零点后多长时间内补查前一天。
	distillJevAlertCatchUpWindow     = 30 * time.Minute
	distillJevAlertDedupKeepDays     = 2
	distillJevAlertDateLayout        = "2006-01-02"
	distillJevAlertDateListSeparator = ","
)

// distillJevCostAlertSender 发送一条告警文本，返回是否至少有一个通道发送成功。
// 测试里替换它来断言「发了什么、发了几次」。
var distillJevCostAlertSender = sendDistillJevCostAlert

// distillJevAlertSentInMemory 进程内已告警的 key|日期，数据库写入失败时兜底。
var distillJevAlertSentInMemory sync.Map

type distillJevDayStat struct {
	Calls int64
	// Responded 判定服务正常返回的次数（success / parse_error），用量缺失按它算分母。
	Responded int64
	// Billed 有花费记录的次数（SUM 只累加这些）。
	Billed int64
	Cost   float64
}

// distillJevAlertItem 一轮检查里命中的一项（待合并发送），发送成功后记下 key + date。
type distillJevAlertItem struct {
	key     string
	date    string
	section string
}

// CheckDistillJevDailyCost 检查前一天（仅零点后 30 分钟内）和当天的花费与用量数据，
// 把命中的项合并成一条告警发送。返回本轮是否发出了告警。
func CheckDistillJevDailyCost(now time.Time) bool {
	if model.DB == nil {
		return false
	}
	threshold := operation_setting.GetDistillDetectSetting().JevDailyCostAlertUsd
	today := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, now.Location())

	var items []distillJevAlertItem
	if now.Sub(today) < distillJevAlertCatchUpWindow {
		// 前一天：整天的数据已经完整，按整天判断（补发跨零点漏掉的告警）。
		items = append(items, collectDistillJevDayAlerts(today.AddDate(0, 0, -1), today, threshold, "昨日")...)
	}
	items = append(items, collectDistillJevDayAlerts(today, now, threshold, "今日")...)
	if len(items) == 0 {
		return false
	}

	sections := make([]string, 0, len(items))
	for _, it := range items {
		sections = append(sections, it.section)
	}
	text := "【蒸馏检测】Jev 告警（" + distillJevAlertZoneName(now) + "）\n\n" +
		strings.Join(sections, "\n\n") + "\n\n每项当天内不再重复提醒。"
	if !distillJevCostAlertSender(text) {
		return false
	}
	for _, it := range items {
		markDistillJevAlertSent(it.key, it.date)
		common.SysLog(fmt.Sprintf("distill jev alert sent: key=%s date=%s", it.key, it.date))
	}
	return true
}

// collectDistillJevDayAlerts 检查 [dayStart, until) 这一天，返回命中的项（不发送）。
func collectDistillJevDayAlerts(dayStart, until time.Time, threshold float64, dayLabel string) []distillJevAlertItem {
	date := dayStart.Format(distillJevAlertDateLayout)
	costDue := threshold > 0 && !distillJevAlertAlreadySent(distillJevCostAlertDateKey, date)
	usageDue := !distillJevAlertAlreadySent(distillJevUsageAlertDateKey, date)
	failureDue := !distillJevAlertAlreadySent(distillJevFailureAlertDateKey, date)
	if !costDue && !usageDue && !failureDue {
		return nil
	}

	// 只统计自动检测的调用（channel_id > 0）：设置页的手工试判记在管理员名下、渠道为 0，
	// 集中试判会稀释失败率、抬高花费，不应影响告警。与页面「只看自动检测」同一口径。
	var stat distillJevDayStat
	if err := model.DB.Model(&model.DistillJevCall{}).
		Select("COUNT(*) AS calls, "+
			"COALESCE(SUM(CASE WHEN outcome IN ('success', 'parse_error') THEN 1 ELSE 0 END), 0) AS responded, "+
			"COUNT(cost_usd) AS billed, COALESCE(SUM(cost_usd), 0) AS cost").
		Where("created_at >= ? AND created_at < ? AND channel_id > 0", dayStart, until).
		Scan(&stat).Error; err != nil {
		common.SysError("distill jev cost alert: query failed: " + err.Error())
		return nil
	}

	var items []distillJevAlertItem
	if costDue && stat.Cost > threshold {
		items = append(items, distillJevAlertItem{
			key:  distillJevCostAlertDateKey,
			date: date,
			section: fmt.Sprintf("■ %s花费超过阈值（%s）\n"+
				"花费：$%.4f（阈值 $%.4f）\n"+
				"调用：%d 次（其中计费 %d 次）",
				dayLabel, date, stat.Cost, threshold, stat.Calls, stat.Billed),
		})
	}

	if usageDue && stat.Responded >= distillJevUsageAlertMinCalls &&
		float64(stat.Billed) < float64(stat.Responded)*distillJevUsageAlertBilledRatio {
		section := fmt.Sprintf("■ %s用量数据缺失，花费统计可能失效（%s）\n"+
			"判定服务正常返回 %d 次，其中有用量数据的只有 %d 次。\n"+
			"可能是判定服务改了 usage 字段，花费与花费告警会一直显示为 0，请检查。",
			dayLabel, date, stat.Responded, stat.Billed)
		if failed := stat.Calls - stat.Responded; failed > 0 {
			section += fmt.Sprintf("\n另有超时 / 错误 %d 次（这些本来就没有用量，未计入上面的比例）。", failed)
		}
		items = append(items, distillJevAlertItem{key: distillJevUsageAlertDateKey, date: date, section: section})
	}

	// 判定服务失败率过高：与用量、花费无关，单独判断。Jev 全挂时花费是 0、正常返回是 0，
	// 花费告警和用量告警都不会触发，只有这一项能把故障报出来。
	failed := stat.Calls - stat.Responded
	if failureDue && stat.Calls >= distillJevFailureAlertMinCalls &&
		float64(stat.Responded) < float64(stat.Calls)*distillJevFailureAlertRespondedRatio {
		items = append(items, distillJevAlertItem{
			key:  distillJevFailureAlertDateKey,
			date: date,
			section: fmt.Sprintf("■ %s判定服务失败率过高（%s）\n"+
				"调用 %d 次，正常返回 %d 次，超时 / 错误 %d 次。\n"+
				"请先排查判定服务是否可用；失败期间花费与用量统计都不完整。",
				dayLabel, date, stat.Calls, stat.Responded, failed),
		})
	}
	return items
}

// DistillJevAlertTimeZone 告警划分「一天」所用的服务器时区，设置页展示用。
func DistillJevAlertTimeZone() string {
	return distillJevAlertZoneName(time.Now())
}

// DistillJevAlertTimeZoneName 返回服务器时区的 IANA 名称（如 Asia/Shanghai），
// 供前端按该时区精确计算「当天」的起止。
//
// ⛔ 只回偏移是不够的：偏移是「当前时刻」的值，前端拿它去推算历史日期时，
// 一旦服务器处在夏令时（DST）时区，切换日那一天的边界会差一小时，页面按天
// 求和的金额/条数就和每日花费告警对不上。区名可以让前端逐日算准。
// 容器里通常拿不到具体区名（time.Local 退化成 Local），此时返回空串，
// 前端退回按偏移的近似算法。
func DistillJevAlertTimeZoneName() string {
	if name := time.Local.String(); name != "" && name != "Local" {
		return name
	}
	if name := strings.TrimSpace(os.Getenv("TZ")); name != "" && name != "Local" {
		return name
	}
	return ""
}

// DistillJevAlertTimeZoneOffsetMinutes 服务器时区当前相对 UTC 的偏移（分钟，东八区为 480），
// 调用记录页用它把默认的「当天」对齐到服务器时区。
func DistillJevAlertTimeZoneOffsetMinutes() int {
	_, offset := time.Now().Zone()
	return offset / 60
}

// distillJevAlertZoneName 告警里显示的时区：优先时区名（如 Asia/Shanghai），
// 拿不到时显示缩写和偏移（如 UTC+00:00）。
func distillJevAlertZoneName(t time.Time) string {
	if name := t.Location().String(); name != "" && name != "Local" {
		return name
	}
	abbr, offset := t.Zone()
	sign := "+"
	if offset < 0 {
		sign = "-"
		offset = -offset
	}
	return fmt.Sprintf("%s UTC%s%02d:%02d", abbr, sign, offset/3600, offset%3600/60)
}

// distillJevAlertAlreadySent 某个告警在某天是否已经发过（数据库记录或进程内记录）。
func distillJevAlertAlreadySent(key, date string) bool {
	if _, ok := distillJevAlertSentInMemory.Load(key + "|" + date); ok {
		return true
	}
	for _, d := range strings.Split(model.GetOptionString(key), distillJevAlertDateListSeparator) {
		if strings.TrimSpace(d) == date {
			return true
		}
	}
	return false
}

// markDistillJevAlertSent 记下「某天已告警」：只保留最近两天的日期，写入后回读确认；
// 数据库没写进去时报错，但进程内照样记下，本进程不会反复重发。
func markDistillJevAlertSent(key, date string) {
	distillJevAlertSentInMemory.Store(key+"|"+date, struct{}{})

	dates := []string{date}
	for _, d := range strings.Split(model.GetOptionString(key), distillJevAlertDateListSeparator) {
		if d = strings.TrimSpace(d); d != "" && d != date {
			dates = append(dates, d)
		}
	}
	sort.Sort(sort.Reverse(sort.StringSlice(dates)))
	if len(dates) > distillJevAlertDedupKeepDays {
		dates = dates[:distillJevAlertDedupKeepDays]
	}
	value := strings.Join(dates, distillJevAlertDateListSeparator)
	if err := model.UpdateOption(key, value); err != nil {
		common.SysError(fmt.Sprintf("distill jev alert: save %s failed: %v", key, err))
		return
	}
	var stored model.Option
	if err := model.DB.Where(&model.Option{Key: key}).First(&stored).Error; err != nil || stored.Value != value {
		common.SysError(fmt.Sprintf("distill jev alert: %s was not persisted; this process will not resend for %s, but other nodes may", key, date))
	}
}

// sendDistillJevCostAlert 向已开启且已配置的通道发送；未配置的通道直接跳过。
func sendDistillJevCostAlert(text string) bool {
	s := operation_setting.GetDistillDetectSetting()
	sent := false
	token, chatID := strings.TrimSpace(s.TgBotToken), strings.TrimSpace(s.TgChatId)
	if s.AlertTelegram && token != "" && chatID != "" {
		if err := SendTelegramMessageNoPreview(token, chatID, text); err != nil {
			common.SysError("distill jev cost alert: telegram send failed: " + err.Error())
		} else {
			sent = true
		}
	}
	webhook := strings.TrimSpace(s.WeComWebhookUrl)
	if s.AlertWeCom && webhook != "" {
		if err := SendWeComMarkdown(webhook, text); err != nil {
			common.SysError("distill jev cost alert: wecom send failed: " + err.Error())
		} else {
			sent = true
		}
	}
	return sent
}
