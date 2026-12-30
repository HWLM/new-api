package service

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestFormatLogAlertTelegramWithRequestsUsesPlainLink(t *testing.T) {
	ackLink := "https://example.com/api/error-log-alerts/events/1/ack?t=token"
	message := FormatLogAlertTelegramWithRequests(
		"rule **name**",
		"user",
		"alice",
		3,
		5,
		ackLink,
		"req-1,req-2",
		false,
	)

	require.Contains(t, message, "rule **name**")
	require.Contains(t, message, "相关请求id：req-1,req-2")
	require.Contains(t, message, "链接："+ackLink)
	require.NotContains(t, message, "["+ackLink+"]("+ackLink+")")
	require.Equal(t, 1, strings.Count(message, ackLink))
}

// 告警扫描窗口跨热窗边界时，先扫冷表旧段，再扫热表新段。
func TestBuildLogAlertScanPartsRoutesColdThenHot(t *testing.T) {
	setPostgresArchiveRoutingForServiceTest(t, true)
	now := common.GetTimestamp()
	hotStart := model.LogHotStartUnix(now)
	from := hotStart - 2*model.LogSecondsPerDay

	parts := buildLogAlertScanParts(now, from, now)
	require.Len(t, parts, 2)
	assert.Equal(t, model.LogArchiveTableName, parts[0].table)
	assert.Equal(t, from, parts[0].rng.Start)
	assert.Equal(t, hotStart, parts[0].rng.End)
	assert.Equal(t, "logs", parts[1].table)
	assert.Equal(t, hotStart, parts[1].rng.Start)
	assert.Equal(t, now, parts[1].rng.End)
}

// 告警查询构造在冷表上依赖统一的 Log 模型字段映射，必须实际可执行。
func TestBuildLogAlertBaseQueryOnArchiveTable(t *testing.T) {
	seedLogStatsDailyArchiveTableForTest(t)
	now := common.GetTimestamp()
	require.NoError(t, model.LOG_DB.Table(model.LogArchiveTableName).Create(&model.Log{
		Id: 1, UserId: 1, Type: model.LogTypeError, Content: "archived error",
		CreatedAt: now - 10, Other: `{}`,
	}).Error)

	q, ok := buildLogAlertBaseQueryOnTable(context.Background(),
		&model.LogAlertRule{ScopeType: "all"}, model.LogArchiveTableName, now-60, now)
	require.True(t, ok)
	var count int64
	require.NoError(t, q.Count(&count).Error)
	assert.Equal(t, int64(1), count)
}

func TestScanLogAlertPartUsesCreatedAtIDKeyset(t *testing.T) {
	truncate(t)
	now := common.GetTimestamp()
	require.NoError(t, model.LOG_DB.Create(&[]model.Log{
		{Id: 5, UserId: 1, Type: model.LogTypeError, Content: "newest", CreatedAt: now - 10, Other: `{}`},
		{Id: 10, UserId: 1, Type: model.LogTypeError, Content: "old-a", CreatedAt: now - 30, Other: `{}`},
		{Id: 20, UserId: 1, Type: model.LogTypeError, Content: "old-b", CreatedAt: now - 30, Other: `{}`},
		{Id: 30, UserId: 1, Type: model.LogTypeError, Content: "middle", CreatedAt: now - 20, Other: `{}`},
		{Id: 40, UserId: 1, Type: model.LogTypeConsume, Content: "non-error", CreatedAt: now - 15, Other: `{}`},
	}).Error)

	rule := &model.LogAlertRule{Id: 1, ScopeType: "all"}
	part := logAlertScanPart{table: "logs", rng: model.LogTimeRange{Start: now - 60, End: now}}
	ids := make([]int, 0, 4)
	batches := make([][]int, 0, 2)
	err := scanLogAlertPart(context.Background(), rule, part, 2, func(batch []model.Log) error {
		batchIDs := make([]int, 0, len(batch))
		for i := range batch {
			batchIDs = append(batchIDs, batch[i].Id)
			ids = append(ids, batch[i].Id)
		}
		batches = append(batches, batchIDs)
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, []int{10, 20, 30, 5}, ids)
	assert.Equal(t, [][]int{{10, 20}, {30, 5}}, batches)
}

func TestAddRequestIDDeduplicatesAndCapsAtTen(t *testing.T) {
	ids := make([]string, 0, 12)
	for i := 0; i < 12; i++ {
		addRequestID(&ids, "req-"+string(rune('a'+i)))
	}
	addRequestID(&ids, "req-a")

	require.Len(t, ids, 10)
	require.Equal(t, "req-a", ids[0])
	require.NotContains(t, ids, "req-k")
}

func TestSendLogAlertPlatformsContinuesAfterPlatformFailure(t *testing.T) {
	originalWeCom := sendLogAlertWeCom
	originalTelegram := sendLogAlertTelegram
	t.Cleanup(func() {
		sendLogAlertWeCom = originalWeCom
		sendLogAlertTelegram = originalTelegram
	})

	var telegramCalls atomic.Int32
	sendLogAlertWeCom = func(string, string) error {
		return errors.New("wecom unavailable")
	}
	sendLogAlertTelegram = func(string, string, string) error {
		telegramCalls.Add(1)
		return nil
	}
	rule := &model.LogAlertRule{Platforms: []model.LogAlertPlatformConfig{
		{Type: model.LogAlertPlatformWeComGroup, WebhookURL: "https://example.com/wecom"},
		{Type: model.LogAlertPlatformTelegram, BotToken: "token", ChatID: "-100"},
	}}

	failures := SendLogAlertPlatforms(rule, "wecom", "telegram")

	require.Equal(t, int32(1), telegramCalls.Load())
	assert.Equal(t, []LogAlertPlatformFailure{{
		PlatformType: model.LogAlertPlatformWeComGroup,
		Index:        0,
		Reason:       "wecom unavailable",
	}}, failures)
}

func TestSendLogAlertPlatformsRedactsDestinationSecrets(t *testing.T) {
	originalWeCom := sendLogAlertWeCom
	t.Cleanup(func() { sendLogAlertWeCom = originalWeCom })
	webhookURL := "https://example.com/webhook?key=secret"
	sendLogAlertWeCom = func(string, string) error {
		return errors.New("request to " + webhookURL + " failed")
	}

	failures := SendLogAlertPlatforms(&model.LogAlertRule{Platforms: []model.LogAlertPlatformConfig{{
		Type:       model.LogAlertPlatformWeComGroup,
		WebhookURL: webhookURL,
	}}}, "content", "")

	require.Len(t, failures, 1)
	assert.Equal(t, "request to [redacted] failed", failures[0].Reason)
}
