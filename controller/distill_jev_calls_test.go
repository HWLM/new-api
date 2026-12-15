package controller

import (
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"

	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

// Jev 调用记录接口：时间筛选格式错误必须报错（不能静默返回全部）；
// 来源筛选区分自动检测与手工试判；按用户汇总默认按花费降序；
// 汇总里统计「失败但已计费」的次数。

func setupJevCallsControllerDB(t *testing.T) {
	t.Helper()
	previousDB := model.DB
	// 用户名走用户缓存；显式关掉 Redis，避免同包其它测试留下的 Redis 状态影响这里。
	previousRedis := common.RedisEnabled
	common.RedisEnabled = false
	db, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	require.NoError(t, err)
	sqlDB, err := db.DB()
	require.NoError(t, err)
	sqlDB.SetMaxOpenConns(1)
	require.NoError(t, db.AutoMigrate(&model.DistillJevCall{}, &model.User{}))
	model.DB = db
	t.Cleanup(func() {
		model.DB = previousDB
		common.RedisEnabled = previousRedis
	})
}

func seedJevCall(t *testing.T, userID, channelID int, outcome string, cost *float64, inputTokens *int, at time.Time) {
	t.Helper()
	require.NoError(t, model.DB.Create(&model.DistillJevCall{
		UserId: userID, ChannelId: channelID, Outcome: outcome,
		CostUsd: cost, InputTokens: inputTokens, CreatedAt: at,
	}).Error)
}

func callJevCallsAPI(t *testing.T, handler gin.HandlerFunc, query url.Values) (bool, string, map[string]any) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest("GET", "/?"+query.Encode(), nil)
	handler(c)
	var body struct {
		Success bool           `json:"success"`
		Message string         `json:"message"`
		Data    map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	return body.Success, body.Message, body.Data
}

func ptrFloat(v float64) *float64 { return &v }
func ptrInt(v int) *int           { return &v }

func TestJevCallsRejectsMalformedTimeFilters(t *testing.T) {
	setupJevCallsControllerDB(t)
	now := time.Now()
	seedJevCall(t, 1, 1, "success", ptrFloat(0.1), ptrInt(100), now)

	for _, tc := range []struct {
		name  string
		query url.Values
	}{
		{"bad from", url.Values{"from": {"not-a-date"}}},
		{"bad to", url.Values{"to": {"2026/11/30"}}},
		{"from after to", url.Values{"from": {"2026-11-30T10:00:00+08:00"}, "to": {"2026-11-30T09:00:00+08:00"}}},
		{"bad source", url.Values{"source": {"other"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ok, msg, _ := callJevCallsAPI(t, ListDistillJevCalls, tc.query)
			assert.False(t, ok, "must fail instead of silently returning everything")
			assert.NotEmpty(t, msg)
			ok, _, _ = callJevCallsAPI(t, ListDistillJevCallsByUser, tc.query)
			assert.False(t, ok)
		})
	}
}

// 结束时间包含这一整秒：23:59:59.400 写入的记录，按「到 23:59:59」筛选必须能查到；
// 下一秒的记录不能混进来。
func TestJevCallsEndTimeIncludesTheWholeLastSecond(t *testing.T) {
	setupJevCallsControllerDB(t)
	day := time.Date(2026, 11, 30, 0, 0, 0, 0, time.Local)
	seedJevCall(t, 1, 1, "success", ptrFloat(0.1), ptrInt(100), day.Add(23*time.Hour+59*time.Minute+59*time.Second+400*time.Millisecond))
	seedJevCall(t, 1, 1, "success", ptrFloat(0.1), ptrInt(100), day.Add(24*time.Hour)) // 第二天 00:00:00

	ok, _, data := callJevCallsAPI(t, ListDistillJevCalls, url.Values{
		"from": {day.Format(time.RFC3339)},
		"to":   {day.Add(23*time.Hour + 59*time.Minute + 59*time.Second).Format(time.RFC3339)},
	})
	require.True(t, ok)
	assert.Equal(t, float64(1), data["total"])
}

// 浏览器时区和服务器时区不同（SQLite 按字符串比较时间）：同一个时刻用不同偏移表示，
// 查询结果必须一致。
func TestJevCallsTimeFilterIgnoresTheCallersOffset(t *testing.T) {
	setupJevCallsControllerDB(t)
	previousLocal := time.Local
	time.Local = time.FixedZone("server-utc+8", 8*3600)
	t.Cleanup(func() { time.Local = previousLocal })

	at := time.Date(2026, 11, 30, 10, 0, 0, 0, time.Local) // 服务器时间 10:00 = UTC 02:00
	seedJevCall(t, 1, 1, "success", ptrFloat(0.1), ptrInt(100), at)

	for name, zone := range map[string]*time.Location{
		"server offset":  time.Local,
		"utc offset":     time.UTC,
		"browser -05:00": time.FixedZone("us-east", -5*3600),
	} {
		from := at.Add(-time.Minute).In(zone).Format(time.RFC3339)
		to := at.Add(time.Minute).In(zone).Format(time.RFC3339)
		ok, _, data := callJevCallsAPI(t, ListDistillJevCalls, url.Values{"from": {from}, "to": {to}})
		require.True(t, ok, name)
		assert.Equal(t, float64(1), data["total"], name)
	}
}

func TestJevCallsSourceFilterSeparatesManualTrials(t *testing.T) {
	setupJevCallsControllerDB(t)
	now := time.Now()
	seedJevCall(t, 1, 7, "success", ptrFloat(0.1), ptrInt(100), now)
	seedJevCall(t, 1, 7, "success", ptrFloat(0.1), ptrInt(100), now)
	seedJevCall(t, 2, 0, "success", ptrFloat(0.1), ptrInt(100), now) // 手工试判：channel_id = 0

	for source, want := range map[string]float64{"": 3, "auto": 2, "manual": 1} {
		ok, _, data := callJevCallsAPI(t, ListDistillJevCalls, url.Values{"source": {source}})
		require.True(t, ok)
		assert.Equal(t, want, data["total"], "source=%q", source)
	}
}

func TestJevCallsSummaryCountsFailedButBilled(t *testing.T) {
	setupJevCallsControllerDB(t)
	now := time.Now()
	seedJevCall(t, 1, 1, "success", ptrFloat(0.1), ptrInt(100), now)
	seedJevCall(t, 1, 1, "parse_error", ptrFloat(0.05), ptrInt(50), now) // 失败但已计费
	seedJevCall(t, 1, 1, "timeout", nil, nil, now)                       // 失败且未计费

	ok, _, data := callJevCallsAPI(t, ListDistillJevCalls, url.Values{})
	require.True(t, ok)
	summary := data["summary"].(map[string]any)
	assert.Equal(t, float64(2), summary["failed"])
	assert.Equal(t, float64(1), summary["failed_billed"])
	assert.Equal(t, float64(1), summary["unbilled_timeout"])
}

func TestJevCallsByUserSortsByCostDescending(t *testing.T) {
	setupJevCallsControllerDB(t)
	now := time.Now()
	seedJevCall(t, 1, 1, "success", ptrFloat(0.10), ptrInt(1000), now)
	seedJevCall(t, 2, 1, "success", ptrFloat(0.30), ptrInt(3000), now)
	seedJevCall(t, 2, 1, "success", ptrFloat(0.20), ptrInt(2000), now)
	seedJevCall(t, 3, 1, "timeout", nil, nil, now)

	ok, _, data := callJevCallsAPI(t, ListDistillJevCallsByUser, url.Values{})
	require.True(t, ok)
	assert.Equal(t, float64(3), data["total"])
	items := data["items"].([]any)
	require.Len(t, items, 3)
	first := items[0].(map[string]any)
	assert.Equal(t, float64(2), first["user_id"])
	assert.Equal(t, float64(2), first["calls"])
	assert.Equal(t, float64(5000), first["input_tokens"])
	assert.InDelta(t, 0.5, first["cost_usd"], 1e-9)
	last := items[2].(map[string]any)
	assert.Equal(t, float64(3), last["user_id"])
	assert.Equal(t, float64(0), last["cost_usd"])

	ok, _, data = callJevCallsAPI(t, ListDistillJevCallsByUser, url.Values{"sort": {"calls_asc"}})
	require.True(t, ok)
	assert.Equal(t, float64(1), data["items"].([]any)[0].(map[string]any)["calls"])

	ok, _, _ = callJevCallsAPI(t, ListDistillJevCallsByUser, url.Values{"sort": {"drop table"}})
	assert.False(t, ok, "unknown sort must be rejected")
}

// token 排序按「输入 + 输出」合计：输入少但输出多的用户，合计更大时要排在前面。
func TestJevCallsByUserSortsTokensByInputPlusOutput(t *testing.T) {
	setupJevCallsControllerDB(t)
	now := time.Now()
	require.NoError(t, model.DB.Create(&model.DistillJevCall{UserId: 1, ChannelId: 1, Outcome: "success",
		InputTokens: ptrInt(1000), OutputTokens: ptrInt(10), CostUsd: ptrFloat(0.1), CreatedAt: now}).Error)
	require.NoError(t, model.DB.Create(&model.DistillJevCall{UserId: 2, ChannelId: 1, Outcome: "success",
		InputTokens: ptrInt(800), OutputTokens: ptrInt(500), CostUsd: ptrFloat(0.1), CreatedAt: now}).Error)

	ok, _, data := callJevCallsAPI(t, ListDistillJevCallsByUser, url.Values{"sort": {"tokens_desc"}})
	require.True(t, ok)
	first := data["items"].([]any)[0].(map[string]any)
	assert.Equal(t, float64(2), first["user_id"], "800+500 must rank above 1000+10")
}

// 用户名一次批量查出：存在的用户带用户名，已删除（查不到）的用户不报错、用户名为空。
func TestJevCallsFillUsernamesInOneBatch(t *testing.T) {
	setupJevCallsControllerDB(t)
	require.NoError(t, model.DB.Create(&model.User{Id: 11, Username: "alice", Password: "x", AccessToken: nil}).Error)
	now := time.Now()
	seedJevCall(t, 11, 1, "success", ptrFloat(0.1), ptrInt(100), now)
	seedJevCall(t, 99, 1, "success", ptrFloat(0.2), ptrInt(100), now) // 不存在的用户

	ok, _, data := callJevCallsAPI(t, ListDistillJevCalls, url.Values{})
	require.True(t, ok)
	names := map[float64]any{}
	for _, it := range data["items"].([]any) {
		row := it.(map[string]any)
		names[row["user_id"].(float64)] = row["username"]
	}
	assert.Equal(t, "alice", names[11])
	assert.Nil(t, names[99], "missing users must not break the list")

	ok, _, data = callJevCallsAPI(t, ListDistillJevCallsByUser, url.Values{})
	require.True(t, ok)
	for _, it := range data["items"].([]any) {
		row := it.(map[string]any)
		if row["user_id"].(float64) == 11 {
			assert.Equal(t, "alice", row["username"])
		}
	}
}

// 视图层：token_id / token_name 必须出现在 Jev 调用记录响应里；老行 token_id=0
// 也照常输出（token_name 是 omitempty，空时省略）。
func TestJevCallViewSerializesTokenFields(t *testing.T) {
	raw, err := json.Marshal(DistillJevCallView{Id: 1, TokenId: 7, TokenName: "my-token"})
	require.NoError(t, err)
	assert.Contains(t, string(raw), `"token_id":7`)
	assert.Contains(t, string(raw), `"token_name":"my-token"`)

	legacy, err := json.Marshal(DistillJevCallView{Id: 2})
	require.NoError(t, err)
	assert.Contains(t, string(legacy), `"token_id":0`)
}

// 设置页回显的保留天数与清理时实际生效的值一致：改版前存过的 1 天显示为 2，
// 负数显示为 0（永久保留）。否则设置页表单校验不通过，整页其它设置都无法保存。
func TestDistillSettingShowsEffectiveRetentionDays(t *testing.T) {
	s := operation_setting.GetDistillDetectSetting()
	previous := s.JevCallRetentionDays
	t.Cleanup(func() { s.JevCallRetentionDays = previous })

	cases := []struct {
		stored int
		want   float64
	}{
		{stored: -5, want: 0},
		{stored: 0, want: 0},
		{stored: 1, want: 2},
		{stored: 2, want: 2},
		{stored: 90, want: 90},
	}
	for _, tc := range cases {
		s.JevCallRetentionDays = tc.stored
		success, _, data := callJevCallsAPI(t, GetDistillDetectSetting, url.Values{})
		require.True(t, success)
		assert.Equal(t, tc.want, data["jev_call_retention_days"], "stored=%d", tc.stored)
	}
}
