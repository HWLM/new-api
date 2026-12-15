package model

import (
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
)

// jsonCacheTTL 是「可接受几十秒滞后」的统计类缓存的统一有效期。
// 这类数字原本每次请求都实时聚合（线上单条 SQL 均值 2.5~8.9 秒），
// 换成 60 秒滞后换一次命中，是文档明确接受的取舍。
const jsonCacheTTL = 60 * time.Second

// jsonCacheSweepEvery 是「每写入多少次触发一次过期清理」。
// 只用 Goroutine/定时器也能做，但那会在测试里留下后台协程；
// 写入计数触发的清理没有生命周期问题，代价是每 512 次写多一次遍历。
const jsonCacheSweepEvery = 512

type jsonCacheEntry struct {
	raw     string
	expires time.Time
}

// jsonMemCache 是 Redis 不可用（或读失败）时的进程内兜底。
// ⚠️ 条目不会自己消失，必须靠 sweepExpiredJSONCache 清过期项：
// stat:sub:* 的 key 带 start/end，前端轮询时每次 end=now 都是新 key。
var jsonMemCache sync.Map

var jsonCacheWrites int64

// sweepExpiredJSONCache 删除已过期的条目；未过期的保留。
func sweepExpiredJSONCache() {
	now := time.Now()
	jsonMemCache.Range(func(key, value any) bool {
		if entry, ok := value.(jsonCacheEntry); ok && now.After(entry.expires) {
			jsonMemCache.Delete(key)
		}
		return true
	})
}

// cacheGetJSON 先读 Redis（可用时），再退回进程内缓存。
// 任何错误都按 miss 处理：缓存不可用绝不能让接口报错。
func cacheGetJSON(key string, target any) bool {
	if common.RedisEnabled && common.RDB != nil {
		if raw, err := common.RedisGet(key); err == nil && raw != "" {
			if common.UnmarshalJsonStr(raw, target) == nil {
				return true
			}
		}
	}
	if entry, ok := jsonMemCache.Load(key); ok {
		if cached, ok := entry.(jsonCacheEntry); ok && time.Now().Before(cached.expires) {
			return common.UnmarshalJsonStr(cached.raw, target) == nil
		}
	}
	return false
}

// cacheSetJSON 同时写进程内缓存与 Redis（可用时）。写失败只影响下一次是否命中。
func cacheSetJSON(key string, value any) {
	raw, err := common.Marshal(value)
	if err != nil {
		return
	}
	jsonMemCache.Store(key, jsonCacheEntry{raw: string(raw), expires: time.Now().Add(jsonCacheTTL)})
	if atomic.AddInt64(&jsonCacheWrites, 1)%jsonCacheSweepEvery == 0 {
		sweepExpiredJSONCache()
	}
	if common.RedisEnabled && common.RDB != nil {
		_ = common.RedisSet(key, string(raw), jsonCacheTTL)
	}
}
