package model

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// 合并日/周窗的那条 SQL 必须与原来「各查一次」的结果逐 token 相等。
func TestGetTokenPeriodUsageMap_MatchesSeparateWindows(t *testing.T) {
	truncateTables(t)

	// 固定到周三，保证「本周更早」和「今天」不重叠。
	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local)
	dayStart, dayEnd := tokenDayWindowRange(now)
	weekStart, weekEnd := tokenWeekWindowRange(now)
	require.Less(t, weekStart, dayStart, "周三应当有本周更早的时间")

	insert := func(tokenId int, createdAt int64, quota int) {
		require.NoError(t, DB.Create(&Log{
			UserId: 1, TokenId: tokenId, CreatedAt: createdAt,
			Type: LogTypeConsume, Quota: quota,
		}).Error)
	}
	insert(101, dayStart+3600, 100)   // 今天：日 + 周
	insert(101, weekStart+60, 200)    // 本周更早：仅周
	insert(101, weekStart-86400, 400) // 上周：都不算
	insert(102, dayStart+10, 50)      // 另一个令牌
	// 退款不应改变这里：GetTokenPeriodUsageMap 只统计消费日志。

	daily, weekly, err := GetTokenPeriodUsageMap([]int{101, 102, 999}, now)
	require.NoError(t, err)

	wantDaily, err := SumTokenConsumedQuotaMapInRange([]int{101, 102, 999}, dayStart, dayEnd)
	require.NoError(t, err)
	wantWeekly, err := SumTokenConsumedQuotaMapInRange([]int{101, 102, 999}, weekStart, weekEnd)
	require.NoError(t, err)

	for _, tokenId := range []int{101, 102, 999} {
		assert.Equal(t, wantDaily[tokenId], daily[tokenId], "daily token %d", tokenId)
		assert.Equal(t, wantWeekly[tokenId], weekly[tokenId], "weekly token %d", tokenId)
	}
	assert.Equal(t, 100, daily[101])
	assert.Equal(t, 300, weekly[101])
	assert.Equal(t, 50, daily[102])
	assert.Equal(t, 0, daily[999], "没有记录的令牌应为 0")
}

// 60 秒缓存：窗口内新增的消费在缓存过期前不会反映；清掉缓存后能看到。
func TestGetTokenPeriodUsageMap_CachesWithinTTL(t *testing.T) {
	truncateTables(t)
	jsonMemCache.Range(func(key, _ any) bool {
		jsonMemCache.Delete(key)
		return true
	})

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local)
	dayStart, _ := tokenDayWindowRange(now)
	weekStart, _ := tokenWeekWindowRange(now)

	require.NoError(t, DB.Create(&Log{UserId: 1, TokenId: 201, CreatedAt: dayStart + 60, Type: LogTypeConsume, Quota: 100}).Error)
	daily, weekly, err := GetTokenPeriodUsageMap([]int{201}, now)
	require.NoError(t, err)
	assert.Equal(t, 100, daily[201])
	assert.Equal(t, 100, weekly[201])

	// 窗口内再写一笔：缓存命中，所以仍返回旧值
	require.NoError(t, DB.Create(&Log{UserId: 1, TokenId: 201, CreatedAt: dayStart + 120, Type: LogTypeConsume, Quota: 50}).Error)
	daily, weekly, err = GetTokenPeriodUsageMap([]int{201}, now)
	require.NoError(t, err)
	assert.Equal(t, 100, daily[201], "缓存命中时不应重新聚合")

	// 清掉缓存后重新聚合
	jsonMemCache.Delete(tokenPeriodCacheKey(201, dayStart, weekStart))
	daily, _, err = GetTokenPeriodUsageMap([]int{201}, now)
	require.NoError(t, err)
	assert.Equal(t, 150, daily[201])
}

// Redis 打开但没有可用连接（RDB == nil）时必须退回进程内缓存，不能报错。
func TestGetTokenPeriodUsageMap_FallsBackWhenRedisUnavailable(t *testing.T) {
	truncateTables(t)
	previous := common.RedisEnabled
	common.RedisEnabled = true
	t.Cleanup(func() { common.RedisEnabled = previous })
	require.Nil(t, common.RDB, "测试环境不应有 Redis 连接")

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local)
	dayStart, _ := tokenDayWindowRange(now)
	require.NoError(t, DB.Create(&Log{UserId: 1, TokenId: 301, CreatedAt: dayStart + 60, Type: LogTypeConsume, Quota: 70}).Error)

	daily, weekly, err := GetTokenPeriodUsageMap([]int{301}, now)
	require.NoError(t, err)
	assert.Equal(t, 70, daily[301])
	assert.Equal(t, 70, weekly[301])

	// 第二次走内存缓存
	daily, _, err = GetTokenPeriodUsageMap([]int{301}, now)
	require.NoError(t, err)
	assert.Equal(t, 70, daily[301])
}

// 按 token 取日志改成 created_at 倒序后，仍必须取到最新的 N 条。
func TestGetLogByTokenId_ReturnsNewestByCreatedAt(t *testing.T) {
	truncateTables(t)
	base := int64(1786086000)
	for i := 0; i < 3; i++ {
		require.NoError(t, DB.Create(&Log{
			UserId: 1, TokenId: 401, CreatedAt: base + int64(i), Type: LogTypeConsume,
			Content: string(rune('a' + i)),
		}).Error)
	}
	logs, err := GetLogByTokenId(401)
	require.NoError(t, err)
	require.Len(t, logs, 3)
	assert.Equal(t, base+2, logs[0].CreatedAt, "最新的一条应排在最前")
	assert.Equal(t, base+1, logs[1].CreatedAt)
	assert.Equal(t, base, logs[2].CreatedAt)
}

// 合并后的统计必须保持原口径：quota 为净消耗（消费减退款）且受时间窗限制，
// rpm/tpm 只统计最近 60 秒、不受窗口下界放大。
func TestSumUsedQuota_MergedQueryKeepsSemantics(t *testing.T) {
	truncateTables(t)

	now := time.Now().Unix()
	require.NoError(t, DB.Create(&Log{UserId: 1, CreatedAt: now - 120, Type: LogTypeConsume,
		Quota: 50, PromptTokens: 10, CompletionTokens: 5}).Error)
	require.NoError(t, DB.Create(&Log{UserId: 1, CreatedAt: now - 10, Type: LogTypeConsume,
		Quota: 20, PromptTokens: 3, CompletionTokens: 7}).Error)
	require.NoError(t, DB.Create(&Log{UserId: 1, CreatedAt: now - 10, Type: LogTypeRefund,
		Quota: 30}).Error)

	stat, err := SumUsedQuota([]int{1}, LogTypeUnknown, 0, 0, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 40, stat.Quota, "净消耗 = 50 + 20 - 30")
	assert.Equal(t, 1, stat.Rpm, "只有 60 秒内的那条消费算 rpm")
	assert.Equal(t, 10, stat.Tpm, "该条 prompt+completion = 3+7")

	// 窗口起点晚于 now-60：quota 只算窗口内（消费 20、退款 30），
	// 但 rpm/tpm 仍必须看到 now-60 起的数据，不受窗口下界影响而漏算。
	stat, err = SumUsedQuota([]int{1}, LogTypeUnknown, now-60, 0, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, -10, stat.Quota)
	assert.Equal(t, 1, stat.Rpm)
	assert.Equal(t, 10, stat.Tpm)
}

// 精确 ID 查询：管理端（userIds=nil）命中全集；带用户范围时只返回范围内的行，不越权。
func TestGetUserLogsByRequestId_ScopesAfterLookup(t *testing.T) {
	truncateTables(t)

	now := time.Now().Unix()
	for _, userId := range []int{1, 2, 3} {
		require.NoError(t, DB.Create(&Log{
			UserId: userId, CreatedAt: now, Type: LogTypeConsume,
			RequestId: "req-shared", UpstreamRequestId: "up-shared",
		}).Error)
	}
	require.NoError(t, DB.Create(&Log{
		UserId: 9, CreatedAt: now, Type: LogTypeConsume, RequestId: "req-other",
	}).Error)

	all, total, err := GetUserLogs(nil, LogTypeUnknown, 0, 0, "", "", "", 0, 10, "", "req-shared", "", false)
	require.NoError(t, err)
	assert.Equal(t, int64(3), total)
	assert.Len(t, all, 3)

	scoped, total, err := GetUserLogs([]int{1, 3}, LogTypeUnknown, 0, 0, "", "", "", 0, 10, "", "req-shared", "", false)
	require.NoError(t, err)
	assert.Equal(t, int64(2), total, "只应命中范围内的用户")
	for _, row := range scoped {
		assert.Contains(t, []int{1, 3}, row.UserId)
	}

	// 范围里没有命中时返回空，而不是把其它用户的行带出来
	none, total, err := GetUserLogs([]int{42}, LogTypeUnknown, 0, 0, "", "", "", 0, 10, "", "req-shared", "", false)
	require.NoError(t, err)
	assert.Equal(t, int64(0), total)
	assert.Empty(t, none)

	// upstream_request_id 同样走这条路径
	byUpstream, total, err := GetUserLogs([]int{2}, LogTypeUnknown, 0, 0, "", "", "", 0, 10, "", "", "up-shared", false)
	require.NoError(t, err)
	assert.Equal(t, int64(1), total)
	require.Len(t, byUpstream, 1)
	assert.Equal(t, 2, byUpstream[0].UserId)
}

// 进程内缓存必须清理过期条目，否则 stat:sub:* 这种带时间窗的 key 会无限增长。
func TestSweepExpiredJSONCache(t *testing.T) {
	jsonMemCache.Store("expired-entry", jsonCacheEntry{raw: "{}", expires: time.Now().Add(-time.Second)})
	jsonMemCache.Store("live-entry", jsonCacheEntry{raw: "{}", expires: time.Now().Add(time.Minute)})
	t.Cleanup(func() {
		jsonMemCache.Delete("expired-entry")
		jsonMemCache.Delete("live-entry")
	})

	sweepExpiredJSONCache()

	_, expired := jsonMemCache.Load("expired-entry")
	_, live := jsonMemCache.Load("live-entry")
	assert.False(t, expired, "过期条目应被清理")
	assert.True(t, live, "未过期条目应保留")
}

// 写满一个清扫周期后应自动触发清理（不依赖后台 goroutine）。
func TestCacheSetJSON_SweepsAfterInterval(t *testing.T) {
	jsonMemCache.Store("stale-sweep", jsonCacheEntry{raw: "{}", expires: time.Now().Add(-time.Second)})
	t.Cleanup(func() { jsonMemCache.Delete("stale-sweep") })

	atomic.StoreInt64(&jsonCacheWrites, jsonCacheSweepEvery-1)
	cacheSetJSON("fresh-sweep", map[string]int{"v": 1})
	t.Cleanup(func() { jsonMemCache.Delete("fresh-sweep") })

	_, stale := jsonMemCache.Load("stale-sweep")
	assert.False(t, stale, "第 512 次写入应触发一次过期清理")
	_, fresh := jsonMemCache.Load("fresh-sweep")
	assert.True(t, fresh)
}

// A：日窗必须有上界。同周「明天」的消费不能算进今天，但应计入周窗。
func TestGetTokenPeriodUsageMap_DailyExcludesLaterInWeek(t *testing.T) {
	truncateTables(t)
	jsonMemCache.Range(func(key, _ any) bool { jsonMemCache.Delete(key); return true })

	now := time.Date(2026, 12, 2, 12, 0, 0, 0, time.Local) // 周三
	dayStart, _ := tokenDayWindowRange(now)

	require.NoError(t, DB.Create(&Log{UserId: 1, TokenId: 501, CreatedAt: dayStart + 3600,
		Type: LogTypeConsume, Quota: 10}).Error)
	// 同周次日（周四）
	require.NoError(t, DB.Create(&Log{UserId: 1, TokenId: 501, CreatedAt: dayStart + 86400 + 3600,
		Type: LogTypeConsume, Quota: 20}).Error)

	daily, weekly, err := GetTokenPeriodUsageMap([]int{501}, now)
	require.NoError(t, err)
	assert.Equal(t, 10, daily[501], "次日消费不能计入今天")
	assert.Equal(t, 30, weekly[501], "次日仍在同一周，应计入周窗")
}

// B：sub 统计的时间窗右端按分钟对齐，否则默认视图每次 end=now 都无法命中缓存。
func TestStatSubWindowEnd_BucketsByMinute(t *testing.T) {
	base := int64(1796000040) // 60 的整数倍，代表「桶上界」
	// 右端向上取整到分钟边界：落在 (base-60, base] 的请求共用同一个桶。
	for _, ts := range []int64{base - 59, base - 30, base - 1, base} {
		assert.Equal(t, base, statSubWindowEnd(ts), "同一分钟应落在同一个桶")
	}
	assert.Equal(t, base+60, statSubWindowEnd(base+1), "跨分钟应换桶")
	assert.Equal(t, int64(0), statSubWindowEnd(0), "0 表示不限，不应被换算")
}

// C：缓存 key 必须无歧义：拼接歧义、nil/空切片、顺序都不能撞。
func TestStatSubCacheKey_NoAmbiguity(t *testing.T) {
	base := func(modelName, username string) string {
		return statSubCacheKey([]int{1}, 100, 200, modelName, username, "", 0, "", []int{7})
	}
	assert.NotEqual(t, base("a|b", "c"), base("a", "b|c"), "分隔符拼接不能撞 key")

	assert.NotEqual(t,
		statSubCacheKey(nil, 100, 200, "", "", "", 0, "", []int{7}),
		statSubCacheKey([]int{}, 100, 200, "", "", "", 0, "", []int{7}),
		"nil（全集）与空切片（空集）必须不同")

	assert.Equal(t,
		statSubCacheKey([]int{2, 1}, 100, 200, "", "", "", 0, "", []int{7}),
		statSubCacheKey([]int{1, 2}, 100, 200, "", "", "", 0, "", []int{7}),
		"用户范围顺序无语义，key 应一致")
}

// D：权限过滤必须在 SQL 里、在 LIMIT 之前；否则自己的记录会被别人的行挤出前 10000 条。
func TestGetUserLogsByRequestId_FiltersBeforeLimit(t *testing.T) {
	truncateTables(t)

	now := time.Now().Unix()
	// ⛔ 顺序很重要：先插自己的（id 最小），再插 10000 条别人的。
	// 排序是 id DESC，自己的那条因此排在最后面——如果用户范围没有进 SQL、
	// 而是先取前 N 条再过滤，这条测试就会返回 0（这正是它要防的回归）。
	require.NoError(t, DB.Create(&Log{
		UserId: 1, CreatedAt: now - 1000, Type: LogTypeConsume, RequestId: "req-heavy",
	}).Error)
	others := make([]Log, 0, logSearchCountLimit)
	for i := 0; i < logSearchCountLimit; i++ {
		others = append(others, Log{
			UserId: 2, CreatedAt: now, Type: LogTypeConsume, RequestId: "req-heavy",
		})
	}
	require.NoError(t, DB.CreateInBatches(others, 500).Error)

	logs, total, err := GetUserLogs([]int{1}, LogTypeUnknown, 0, 0, "", "", "", 0, 10, "", "req-heavy", "", false)
	require.NoError(t, err)
	assert.Equal(t, int64(1), total, "SQL 过滤后应命中自己的那条")
	require.Len(t, logs, 1)
	assert.Equal(t, 1, logs[0].UserId)

	// 管理端（nil 范围）看到的是全部，total 不受范围影响
	_, allTotal, err := GetUserLogs(nil, LogTypeUnknown, 0, 0, "", "", "", 0, 10, "", "req-heavy", "", false)
	require.NoError(t, err)
	assert.Equal(t, int64(logSearchCountLimit+1), allTotal)
}

// 可见记录超过一万条时，total 必须准确，最后一页也要能取到（不能拿截断长度当总数）。
func TestGetUserLogsByRequestId_TotalAndPaginationBeyondLimit(t *testing.T) {
	truncateTables(t)

	now := time.Now().Unix()
	rows := make([]Log, 0, logSearchCountLimit+1)
	for i := 0; i < logSearchCountLimit+1; i++ {
		rows = append(rows, Log{
			UserId: 1, CreatedAt: now, Type: LogTypeConsume, RequestId: "req-paged",
		})
	}
	require.NoError(t, DB.CreateInBatches(rows, 500).Error)

	_, total, err := GetUserLogs([]int{1}, LogTypeUnknown, 0, 0, "", "", "", 0, 10, "", "req-paged", "", false)
	require.NoError(t, err)
	assert.Equal(t, int64(logSearchCountLimit+1), total, "total 必须是真实可见行数")

	lastPage, _, err := GetUserLogs([]int{1}, LogTypeUnknown, 0, 0, "", "", "", logSearchCountLimit, 10, "", "req-paged", "", false)
	require.NoError(t, err)
	assert.Len(t, lastPage, 1, "offset 超过一万时仍应能取到最后一条")
}

// sub 聚合的端到端用例：走 ResolveSubChannelIdsByType → 拼 SQL → 缓存 → singleflight。
//
// 前提说明：statSubWindowEnd 把 end 向上取整到分钟末，所以同一分钟桶内会包含
// 「查询时刻之后、本分钟结束之前」的行。测试里所有行的 created_at 都早于窗口右端，
// 不依赖这个“未来段”为空的前提，否则边界时刻会出偏差。
func TestSumUsedQuota_SubPathCachesWithinMinuteBucket(t *testing.T) {
	truncateTables(t)
	jsonMemCache.Range(func(key, _ any) bool { jsonMemCache.Delete(key); return true })
	t.Cleanup(func() {
		jsonMemCache.Range(func(key, _ any) bool { jsonMemCache.Delete(key); return true })
	})

	// 默认 sub tag 是 subapi：插两条 sub 渠道（一条 OpenAI type=1、一条其它）和一条非 sub 渠道
	subTag := "subapi"
	require.NoError(t, DB.Create(&Channel{Id: 1001, Type: 1, Key: "k", Tag: &subTag}).Error)
	require.NoError(t, DB.Create(&Channel{Id: 1002, Type: 2, Key: "k", Tag: &subTag}).Error)
	require.NoError(t, DB.Create(&Channel{Id: 1003, Type: 2, Key: "k"}).Error)

	now := time.Now().Unix()
	minuteStart := now - now%60
	end1 := minuteStart + 10 // 与下面的 end2 同属一个分钟桶
	end2 := minuteStart + 15
	end3 := minuteStart + 61 // 下一个桶

	insertLog := func(userId, channelId int, username string, quota, prompt, completion int, other string) {
		require.NoError(t, DB.Create(&Log{
			UserId: userId, Username: username, ChannelId: channelId, CreatedAt: now - 120,
			Type: LogTypeConsume, Quota: quota, PromptTokens: prompt, CompletionTokens: completion, Other: other,
		}).Error)
	}
	subCacheOther := `{"cache_tokens":100,"cache_creation_tokens":50}`
	insertLog(1, 1001, "alice", 100, 10, 5, subCacheOther)    // OpenAI sub：只算 prompt+completion = 15
	insertLog(2, 1002, "bob", 200, 7, 3, subCacheOther)       // 其它 sub：7+3+100+50 = 160
	insertLog(3, 1003, "carol", 999, 100, 100, subCacheOther) // 非 sub：不计入 sub 统计

	stat, err := SumUsedQuotaDefaultWindow(nil, LogTypeUnknown, 0, end1, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 300, stat.SubQuota, "两条 sub 渠道的净消耗")
	assert.Equal(t, int64(175), stat.SubTokens, "15 + 160，非 sub 渠道不计")

	// 同桶：插入新行后用 end2 再查，应命中缓存、看不到新行
	insertLog(2, 1002, "bob", 50, 1, 1, subCacheOther)
	stat, err = SumUsedQuotaDefaultWindow(nil, LogTypeUnknown, 0, end2, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 300, stat.SubQuota, "同一分钟桶应复用缓存")
	assert.Equal(t, int64(175), stat.SubTokens)

	// 换桶：重新聚合，能看到新行
	stat, err = SumUsedQuotaDefaultWindow(nil, LogTypeUnknown, 0, end3, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 350, stat.SubQuota)
	assert.Equal(t, int64(175+1+1+150), stat.SubTokens)

	// 不同筛选条件必须用不同 key，不能串用上面的结果
	stat, err = SumUsedQuotaDefaultWindow(nil, LogTypeUnknown, 0, end3, "", "alice", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 100, stat.SubQuota, "只应看到 alice 那条")
	assert.Equal(t, int64(15), stat.SubTokens)

	// 清掉进程内缓存后，同条件重新聚合，结果与换桶那次一致（证明前面命中的是缓存）
	jsonMemCache.Range(func(key, _ any) bool { jsonMemCache.Delete(key); return true })
	stat, err = SumUsedQuotaDefaultWindow(nil, LogTypeUnknown, 0, end1, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 350, stat.SubQuota, "清缓存后能看到新增行，说明差异来自缓存")
}

// H：分钟桶只能用于默认实时窗口。显式历史 end 必须精确，否则 end 之后、
// 分钟末之前的行会被算进 sub 统计。
func TestSumUsedQuota_ExplicitHistoryWindowKeepsExactEnd(t *testing.T) {
	truncateTables(t)
	jsonMemCache.Range(func(key, _ any) bool { jsonMemCache.Delete(key); return true })
	t.Cleanup(func() {
		jsonMemCache.Range(func(key, _ any) bool { jsonMemCache.Delete(key); return true })
	})

	subTag := "subapi"
	require.NoError(t, DB.Create(&Channel{Id: 2001, Type: 2, Key: "k", Tag: &subTag}).Error)

	base := int64(1796000040) // 60 的整数倍，方便构造分钟边界
	end := base + 10          // 显式历史窗口截止到本分钟第 10 秒
	for _, row := range []struct {
		at    int64
		quota int
	}{{base + 5, 100}, {base + 30, 200}} { // 后一条在 end 之后、桶末之前
		require.NoError(t, DB.Create(&Log{
			UserId: 1, ChannelId: 2001, CreatedAt: row.at, Type: LogTypeConsume, Quota: row.quota,
			// other 必须是合法 JSON：SQLite 分支的 json_extract 对空串会报错（PG 分支有正则保护）。
			Other: `{"cache_tokens":0,"cache_creation_tokens":0}`,
		}).Error)
	}

	// 显式窗口：精确到 end，sub 只算 100
	explicit, err := SumUsedQuota(nil, LogTypeUnknown, 0, end, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 100, explicit.Quota)
	assert.Equal(t, 100, explicit.SubQuota, "显式历史窗口不能把 end 之后的行算进来")

	// 默认实时窗口：允许对齐到分钟末，sub 能看到 100 + 200
	bucketed, err := SumUsedQuotaDefaultWindow(nil, LogTypeUnknown, 0, end, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 100, bucketed.Quota, "quota 始终用精确 end")
	assert.Equal(t, 300, bucketed.SubQuota, "默认窗口按分钟桶对齐")
}

// K：前端默认参数带 end = now+1h，这种「现在及以后」的窗口也算实时窗口，
// 必须走分钟桶缓存，否则默认视图每刷新一次都会重新聚合。
func TestSumUsedQuota_RealtimeEndPastNowStillBuckets(t *testing.T) {
	truncateTables(t)
	jsonMemCache.Range(func(key, _ any) bool { jsonMemCache.Delete(key); return true })
	t.Cleanup(func() {
		jsonMemCache.Range(func(key, _ any) bool { jsonMemCache.Delete(key); return true })
	})

	subTag := "subapi"
	require.NoError(t, DB.Create(&Channel{Id: 3001, Type: 2, Key: "k", Tag: &subTag}).Error)

	now := time.Now().Unix()
	// end 取“现在 + 1h”，再按分钟桶给出同一桶内的两个 end 与下一个桶的 end
	future := now + 3600
	bucket := future - future%60
	end1, end2, end3 := bucket+10, bucket+15, bucket+61

	insert := func(quota int) {
		require.NoError(t, DB.Create(&Log{
			UserId: 1, ChannelId: 3001, CreatedAt: now - 60, Type: LogTypeConsume, Quota: quota,
			Other: `{"cache_tokens":0,"cache_creation_tokens":0}`,
		}).Error)
	}
	insert(100)

	stat, err := SumUsedQuotaDefaultWindow(nil, LogTypeUnknown, 0, end1, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 100, stat.SubQuota)

	insert(50) // 新行
	stat, err = SumUsedQuotaDefaultWindow(nil, LogTypeUnknown, 0, end2, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 100, stat.SubQuota, "同桶内 +1h 的 end 应命中缓存")

	stat, err = SumUsedQuotaDefaultWindow(nil, LogTypeUnknown, 0, end3, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 150, stat.SubQuota, "跨桶后重新聚合")
}

// M 的配套：DefaultWindow 与精确版在实时 end 下的 quota 必须一致（未来没有数据）。
func TestSumUsedQuota_RealtimeEndQuotaUnaffectedByBucketing(t *testing.T) {
	truncateTables(t)
	jsonMemCache.Range(func(key, _ any) bool { jsonMemCache.Delete(key); return true })

	now := time.Now().Unix()
	require.NoError(t, DB.Create(&Log{
		UserId: 1, CreatedAt: now - 30, Type: LogTypeConsume, Quota: 42,
		Other: `{"cache_tokens":0,"cache_creation_tokens":0}`,
	}).Error)

	future := now + 3600
	exact, err := SumUsedQuota(nil, LogTypeUnknown, 0, future, "", "", "", 0, "")
	require.NoError(t, err)
	bucketed, err := SumUsedQuotaDefaultWindow(nil, LogTypeUnknown, 0, future, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, exact.Quota, bucketed.Quota, "桶化只影响 sub 缓存键与右端，不影响 quota")
	assert.Equal(t, 42, exact.Quota)
}

// R3 只读补充证据：SQLite（非 PG）下 sub_tokens 走单表回退路径。
// 今日段与历史段（>30 天前）都只查 logs（subTokensExpr 解析 other 缓存 token），
// 不引用 logs_archive / log_stats_daily，无 PANIC / 越界。
func TestSumUsedQuota_SubTokensSQLiteSingleTableNoArchiveReference(t *testing.T) {
	truncateTables(t)
	jsonMemCache.Range(func(key, _ any) bool { jsonMemCache.Delete(key); return true })
	t.Cleanup(func() {
		jsonMemCache.Range(func(key, _ any) bool { jsonMemCache.Delete(key); return true })
	})

	subTag := "subapi"
	require.NoError(t, DB.Create(&Channel{Id: 4001, Type: 1, Key: "k", Tag: &subTag}).Error) // OpenAI 系
	require.NoError(t, DB.Create(&Channel{Id: 4002, Type: 2, Key: "k", Tag: &subTag}).Error) // 其它

	now := common.GetTimestamp()
	todayStart := LogTodayStartUnix(now)
	// 历史段（>30 天前）：SQLite 非 PG 下单表回退，仍走 logs，用 subTokensExpr 解析 other 缓存 token
	histAt := todayStart - 40*LogSecondsPerDay
	cacheOther := `{"cache_tokens":100,"cache_creation_tokens":50}`
	require.NoError(t, DB.Create(&[]Log{
		{Id: 1, UserId: 1, ChannelId: 4001, CreatedAt: histAt, Type: LogTypeConsume, Quota: 100, PromptTokens: 10, CompletionTokens: 5, Other: cacheOther},
		{Id: 2, UserId: 1, ChannelId: 4002, CreatedAt: histAt, Type: LogTypeConsume, Quota: 200, PromptTokens: 7, CompletionTokens: 3, Other: cacheOther},
	}).Error)

	// SQLite 非 PG 下路由：整窗只落 Hot(logs)，无 Stats（汇总不可用）、无 Cold（冷表路由不可用）。
	route := RouteLogAggregateWindow(now, todayStart-45*LogSecondsPerDay, todayStart-35*LogSecondsPerDay)
	assert.False(t, route.StatsAvailable, "SQLite 下汇总表不可用")
	assert.Empty(t, route.Stats, "SQLite 下不路由到汇总表")
	assert.Empty(t, route.Cold, "SQLite 下不路由到冷表")
	require.NotEmpty(t, route.Hot, "SQLite 下整窗回退热表 logs")

	// 口径对账：历史段（>30 天前）单表回退走 logs，用 subTokensExpr 解析 other 缓存 token
	stat, err := SumUsedQuota(nil, LogTypeUnknown, todayStart-45*LogSecondsPerDay, todayStart-35*LogSecondsPerDay, "", "", "", 0, "")
	require.NoError(t, err)
	assert.Equal(t, 300, stat.SubQuota, "两条 sub 渠道的净消耗")
	// OpenAI sub（4001）：10+5=15；其它 sub（4002）：7+3+100+50=160 → 175
	assert.Equal(t, int64(175), stat.SubTokens, "历史段单表回退仍解析 other 缓存 token，口径与热表一致")
}
