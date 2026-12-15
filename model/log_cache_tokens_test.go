package model

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Claude 语义请求的 other：含 usage_semantic + cache_tokens（读）+ cache_write_tokens（写）
const claudeOtherModern = `{"claude":true,"usage_semantic":"anthropic","cache_tokens":9506,"cache_write_tokens":28088,"cache_creation_tokens":28088,"cache_creation_tokens_5m":28088}`

// 老数据：无 cache_write_tokens，只有 cache_creation_tokens（无 5m/1h 拆分）
const claudeOtherLegacy = `{"claude":true,"usage_semantic":"anthropic","cache_tokens":9506,"cache_creation_tokens":28088}`

// OpenAI 语义请求的 other：有 cache_tokens 但只是明细拆分，prompt_tokens 已含缓存，绝不能重复加
const openaiOther = `{"cache_tokens":167680,"usage_semantic":"openai","billing_mode":"tiered_expr"}`

func TestClaudeCacheTokensFromOther_Modern(t *testing.T) {
	assert.Equal(t, int64(9506+28088), ClaudeCacheTokensFromOther(claudeOtherModern))
}

func TestClaudeCacheTokensFromOther_LegacyFallback(t *testing.T) {
	// 无 cache_write_tokens 时回退到 cache_creation_tokens
	assert.Equal(t, int64(9506+28088), ClaudeCacheTokensFromOther(claudeOtherLegacy))
}

func TestClaudeCacheTokensFromOther_OpenAICacheTokensIgnored(t *testing.T) {
	// OpenAI 请求即使有 cache_tokens 也返回 0，避免与已含缓存的 prompt_tokens 重复
	assert.Equal(t, int64(0), ClaudeCacheTokensFromOther(openaiOther))
}

func TestClaudeCacheTokensFromOther_SplitTakesMaxOfSum(t *testing.T) {
	// 5m+1h 拆分之和大于 cache_creation_tokens 时取拆分之和
	other := `{"claude":true,"cache_tokens":100,"cache_creation_tokens":1000,"cache_creation_tokens_5m":600,"cache_creation_tokens_1h":500}`
	assert.Equal(t, int64(100+1100), ClaudeCacheTokensFromOther(other))
}

func TestClaudeCacheTokensFromOther_CreationLargerThanSplit(t *testing.T) {
	// cache_creation_tokens 大于 5m+1h 之和时取 cache_creation_tokens
	other := `{"claude":true,"cache_tokens":100,"cache_creation_tokens":2000,"cache_creation_tokens_5m":600,"cache_creation_tokens_1h":500}`
	assert.Equal(t, int64(100+2000), ClaudeCacheTokensFromOther(other))
}

func TestClaudeCacheTokensFromOther_OnlyClaudeMarker(t *testing.T) {
	// 老数据可能只有 claude:true 没有 usage_semantic，仍应识别为 Claude
	other := `{"claude":true,"cache_tokens":30,"cache_write_tokens":50}`
	assert.Equal(t, int64(80), ClaudeCacheTokensFromOther(other))
}

func TestClaudeCacheTokensFromOther_EmptyAndGarbage(t *testing.T) {
	assert.Equal(t, int64(0), ClaudeCacheTokensFromOther(""))
	assert.Equal(t, int64(0), ClaudeCacheTokensFromOther("not-json"))
}

func TestClaudeCacheTokensFromOther_NegativeClamped(t *testing.T) {
	other := `{"claude":true,"cache_tokens":-5,"cache_write_tokens":-10}`
	assert.Equal(t, int64(0), ClaudeCacheTokensFromOther(other))
}

// ---------------------------------------------------------------------------
// sumLogsByTimeRange / SumClaudeCacheTokensByUsers 集成测试（内存 SQLite）
// ---------------------------------------------------------------------------

func insertConsumeLog(t *testing.T, userID int, createdAt int64, prompt, completion int, other string) {
	t.Helper()
	require.NoError(t, DB.Create(&Log{
		UserId:           userID,
		CreatedAt:        createdAt,
		Type:             LogTypeConsume,
		PromptTokens:     prompt,
		CompletionTokens: completion,
		Other:            other,
		// 线上写入路径就是这么落列的（RecordConsumeLog 从 other map 算）。
		ClaudeCacheTokens: ClaudeCacheTokensFromOther(other),
	}).Error)
}

func TestSumLogsByTimeRange_ClaudeCacheAddedOpenAIUnchanged(t *testing.T) {
	truncateTables(t)

	const dayStart = 1786086000                                       // 2026-08-07 07:00 UTC 附近
	insertConsumeLog(t, 140, dayStart, 1, 241, claudeOtherModern)     // Claude：补 9506+28088
	insertConsumeLog(t, 66, dayStart, 169227, 145, openaiOther)       // OpenAI：不补
	insertConsumeLog(t, 140, dayStart, 10, 20, claudeOtherLegacy)     // 老数据 fallback：补 9506+28088
	insertConsumeLog(t, 999, dayStart-86400, 5, 5, claudeOtherModern) // 窗口外：不计入

	agg, err := sumLogsByTimeRange(dayStart, dayStart+86399)
	require.NoError(t, err)

	// Claude 用户：基础 tokens + 缓存补加
	assert.Equal(t, int64((1+241+9506+28088)+(10+20+9506+28088)), agg[140].Tokens)
	// OpenAI 用户：基础 tokens，不补 cache（prompt_tokens 已含）
	assert.Equal(t, int64(169227+145), agg[66].Tokens)
	// 窗口外用户不存在
	_, ok := agg[999]
	assert.False(t, ok)
}

func TestSumClaudeCacheTokensByUsers_UserFilter(t *testing.T) {
	truncateTables(t)

	const dayStart = 1786086000
	insertConsumeLog(t, 140, dayStart, 1, 241, claudeOtherModern)
	insertConsumeLog(t, 66, dayStart, 5, 5, claudeOtherLegacy)
	insertConsumeLog(t, 66, dayStart, 100, 100, openaiOther) // OpenAI 行应被过滤

	// 全部用户
	all, err := SumClaudeCacheTokensByUsers(dayStart, dayStart+86399, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(9506+28088), all[140])
	assert.Equal(t, int64(9506+28088), all[66], "OpenAI 行不应累加 cache")

	// 只看 user 140
	subset, err := SumClaudeCacheTokensByUsers(dayStart, dayStart+86399, []int{140})
	require.NoError(t, err)
	assert.Equal(t, int64(9506+28088), subset[140])
	_, ok := subset[66]
	assert.False(t, ok)

	// 时间窗口外
	out, err := SumClaudeCacheTokensByUsers(dayStart+86400, dayStart+2*86400, nil)
	require.NoError(t, err)
	assert.Empty(t, out)
}

// ---------------------------------------------------------------------------
// 写入时落列（logs.claude_cache_tokens）
// ---------------------------------------------------------------------------

// 写日志时从 other map 直接算，回填/展示走 JSON 字符串解析，两条路径必须等值。
func TestClaudeCacheTokensFromOtherMap_MatchesStringParser(t *testing.T) {
	cases := []map[string]interface{}{
		{"claude": true, "usage_semantic": "anthropic", "cache_tokens": 9506, "cache_write_tokens": 28088,
			"cache_creation_tokens": 28088, "cache_creation_tokens_5m": 28088},
		{"claude": true, "usage_semantic": "anthropic", "cache_tokens": 9506, "cache_creation_tokens": 28088},
		{"claude": true, "cache_tokens": 100, "cache_creation_tokens": 1000,
			"cache_creation_tokens_5m": 600, "cache_creation_tokens_1h": 500},
		{"claude": true, "cache_tokens": 100, "cache_creation_tokens": 2000,
			"cache_creation_tokens_5m": 600, "cache_creation_tokens_1h": 500},
		{"claude": true, "cache_tokens": -5, "cache_write_tokens": -10},
		{"claude": true, "cache_tokens": 30, "cache_write_tokens": 50},
		{"cache_tokens": 167680, "usage_semantic": "openai"},
		{"claude": true, "cache_tokens": 12.9, "cache_write_tokens": json.Number("34")},
		// 字符串与 json.Number 的各种形态：两边必须给出同一个值。
		{"claude": true, "cache_tokens": "12", "cache_write_tokens": "34"},
		{"claude": true, "cache_tokens": "12.9", "cache_write_tokens": "12abc"},
		{"claude": true, "cache_tokens": json.Number("12.9"), "cache_write_tokens": json.Number("34")},
		{"claude": true, "cache_tokens": json.Number("1e3")},
		{"claude": true, "cache_tokens": json.Number("1e400")},
		// 超 int64 与布尔：gjson 会把前者回绕成负数、把 true 读成 1，统一走 map 路径后不会分叉。
		{"claude": true, "cache_tokens": json.Number("9223372036854775808")},
		{"claude": true, "cache_tokens": true, "cache_write_tokens": false},
		{"claude": true, "cache_tokens": "9007199254740993"},
		{"claude": true, "cache_tokens": int64(9007199254740992)},
		{"claude": true, "cache_tokens": int64(9007199254740993), "cache_write_tokens": int64(9007199254740993)},
		{"claude": true, "cache_tokens": 1},
		{},
	}
	for _, other := range cases {
		fromMap := ClaudeCacheTokensFromOtherMap(other)
		fromJSON := ClaudeCacheTokensFromOther(common.MapToJsonStr(other))
		assert.Equal(t, fromJSON, fromMap, "%v", other)
	}
}

// 同一用户两行各自顶到 2^53：合计必须钳到 2^53，不能让 SUM 溢出。
func TestSumClaudeCacheTokensByUsers_ClampsGroupTotal(t *testing.T) {
	truncateTables(t)

	const dayStart = 1786086000
	for i := 0; i < 2; i++ {
		require.NoError(t, DB.Create(&Log{
			UserId:            900,
			CreatedAt:         dayStart,
			Type:              LogTypeConsume,
			ClaudeCacheTokens: claudeCacheTokenMax,
		}).Error)
	}
	got, err := SumClaudeCacheTokensByUsers(dayStart, dayStart+86399, nil)
	require.NoError(t, err)
	assert.Equal(t, claudeCacheTokenMax, got[900])
}

// 回填：只补 claude_cache_tokens = 0 且有 Claude 标记的行，已有值不动。
func TestBackfillClaudeCacheTokens_FillsZeroRowsOnly(t *testing.T) {
	truncateTables(t)

	const dayStart = 1786086000
	require.NoError(t, DB.Create(&Log{UserId: 1, CreatedAt: dayStart, Type: LogTypeConsume,
		Other: claudeOtherModern, ClaudeCacheTokens: 0}).Error)
	require.NoError(t, DB.Create(&Log{UserId: 2, CreatedAt: dayStart, Type: LogTypeConsume,
		Other: claudeOtherLegacy, ClaudeCacheTokens: 0}).Error)
	require.NoError(t, DB.Create(&Log{UserId: 3, CreatedAt: dayStart, Type: LogTypeConsume,
		Other: openaiOther, ClaudeCacheTokens: 0}).Error)
	// 已有值：回填不许覆盖
	require.NoError(t, DB.Create(&Log{UserId: 4, CreatedAt: dayStart, Type: LogTypeConsume,
		Other: claudeOtherModern, ClaudeCacheTokens: 777}).Error)

	written, err := BackfillClaudeCacheTokens(2, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(2), written, "只有前两条需要补")

	var rows []Log
	require.NoError(t, DB.Order("user_id").Find(&rows).Error)
	require.Len(t, rows, 4)
	assert.Equal(t, int64(9506+28088), rows[0].ClaudeCacheTokens)
	assert.Equal(t, int64(9506+28088), rows[1].ClaudeCacheTokens)
	assert.Equal(t, int64(0), rows[2].ClaudeCacheTokens, "OpenAI 语义行保持 0")
	assert.Equal(t, int64(777), rows[3].ClaudeCacheTokens, "已有值不被覆盖")

	// 再跑一次不应该再写任何行（幂等）
	again, err := BackfillClaudeCacheTokens(2, nil)
	require.NoError(t, err)
	assert.Equal(t, int64(0), again)
}

// SQLite 的 SUM 是整数累加：1024 行 × 2^53 会先溢出再被钳制，所以查询用的是
// TOTAL()（REAL 累加，2^53 以内精确）。这条用例就是防它回退成 SUM。
func TestSumClaudeCacheTokensByUsers_SqliteTotalDoesNotOverflow(t *testing.T) {
	truncateTables(t)

	const dayStart = 1786086000
	rows := make([]Log, 0, 1024)
	for i := 0; i < 1024; i++ {
		rows = append(rows, Log{
			UserId:            901,
			CreatedAt:         dayStart,
			Type:              LogTypeConsume,
			ClaudeCacheTokens: claudeCacheTokenMax,
		})
	}
	require.NoError(t, DB.CreateInBatches(rows, 128).Error)

	got, err := SumClaudeCacheTokensByUsers(dayStart, dayStart+86399, nil)
	require.NoError(t, err)
	assert.Equal(t, claudeCacheTokenMax, got[901])
}

// 真正走生产写入入口：RecordConsumeLog 必须自己把列算好，而不是靠测试帮忙填。
func TestRecordConsumeLogWritesClaudeCacheColumn(t *testing.T) {
	truncateTables(t)
	require.NoError(t, DB.Exec("DELETE FROM logs").Error)

	gin.SetMode(gin.TestMode)
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	ctx.Request = httptest.NewRequest(http.MethodPost, "/", nil)

	other := map[string]interface{}{
		"claude":             true,
		"usage_semantic":     "anthropic",
		"cache_tokens":       100,
		"cache_write_tokens": 200,
	}
	RecordConsumeLog(ctx, 42, RecordConsumeLogParams{
		ModelName:        "claude-test",
		PromptTokens:     1,
		CompletionTokens: 2,
		Other:            other,
	})

	var row Log
	require.NoError(t, DB.Where("user_id = ?", 42).First(&row).Error)
	assert.Equal(t, int64(300), row.ClaudeCacheTokens)
	assert.Equal(t, ClaudeCacheTokensFromOther(row.Other), row.ClaudeCacheTokens,
		"落库值必须和 other 的解析结果一致，回填才不会写出不同的数")
}

// ClickHouse 是手工建表 + 手工补列，新增字段必须两处都在，否则 createLog 会整条失败。
func TestClickHouseLogSchemaCarriesClaudeCacheTokens(t *testing.T) {
	assert.Contains(t, clickHouseLogCreateTableSQL(0), "claude_cache_tokens Int64 DEFAULT 0",
		"新建的 ClickHouse logs 表必须有这一列")
	assert.Contains(t, strings.Join(clickHouseLogAddedColumns, "\n"), "claude_cache_tokens Int64 DEFAULT 0",
		"老 ClickHouse 表的补列清单也必须有，否则老库缺列")

	t.Cleanup(func() {
		common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeSQLite)
	})
	common.SetDatabaseTypes(common.DatabaseTypeSQLite, common.DatabaseTypeClickHouse)
	expr := claudeCacheTokensSumExpr(strconv.FormatInt(claudeCacheTokenMax, 10))
	// ClickHouse 的 SUM(Int64) 会溢出，必须先升到 Int128；也不能落到 SQLite 的 TOTAL/MIN 分支。
	assert.Contains(t, expr, "toInt128(claude_cache_tokens)")
	assert.Contains(t, expr, "least(")
	assert.NotContains(t, expr, "TOTAL(")
}
