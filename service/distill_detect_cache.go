package service

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
)

// 一键清空蒸馏检测的**运行态**（规格 §20）。
//
// 误判之后运营要能立刻解除，不用等 TTL。清的是：
//   - 降级标记（distill:demote:*）
//   - 确认计数（distill:confirm:*，滑动窗口 ZSET）
//   - 时间桶（distill:bucket:*）
//   - 去重窗口（distill:dedup:*）
//   - 告警节流（distill:alert:*）
//   - 每分钟请求量计数（distill:rpm:*，不清的话刷新那一分钟还会顶着阈值）
//
// ⛔ distill_detect_hits 历史记录**不删**：那是判定证据，误判之后要能复盘
// 「到底判了他什么」。
//
// ⛔ 两套后端都要清：线上是 Redis，但 Redis 没配或连不上时整条链路跑在进程内
// 兜底上，只清 Redis 等于点了没点。
//
// ⛔ 运行态按**令牌**建键（PR2），「按用户清」要覆盖该用户所有令牌：先查 tokens
// 表拿该用户的令牌 id 列表，再逐个前缀/精确匹配清理。

// distillCacheScanBatch 每轮 SCAN 取的键数。
//
// ⛔ 用 SCAN 分批而不是 KEYS：KEYS 会扫全库并阻塞事件循环，线上有几十万键时
// 能把整个实例卡住。
const distillCacheScanBatch = 500

// distillCacheDeleteBatch 每次 DEL 的批量。太小网络往返多，太大阻塞主线程。
const distillCacheDeleteBatch = 200

// DistillCacheClearResult 是一次清理的结果。
type DistillCacheClearResult struct {
	// Cleared 实际清理的运行态条目数（Redis 键数 + 内存兜底条目数）。
	Cleared int `json:"cleared"`
	// Backend 本次用到的后端：redis / memory。
	Backend string `json:"backend"`
	// UpgradedUsers 被解除降级的用户数。
	UpgradedUsers int `json:"upgraded_users"`
}

// ClearDistillRuntimeState 清理运行态。userID <= 0 表示清全部用户。
func ClearDistillRuntimeState(ctx context.Context, userID int) DistillCacheClearResult {
	result := DistillCacheClearResult{Backend: "memory"}

	// 按用户清要覆盖该用户所有令牌：先查令牌 id 列表。userID <= 0 = 清全部
	// （tokenIDs 为 nil）。查询失败则保守返回（不清），让运营看到错误日志。
	tokenIDs, err := distillTokenIDsForClear(userID)
	if err != nil {
		common.SysError(fmt.Sprintf("distill_detect: 查询用户令牌失败 user=%d err=%v", userID, err))
		return result
	}

	if common.RedisEnabled && common.RDB != nil {
		keys, demoted, redisErr := clearDistillRedisState(ctx, tokenIDs)
		if redisErr != nil {
			// Redis 出错也要把内存那份清掉，并且让调用方知道这次没走到 Redis。
			common.SysError(fmt.Sprintf("distill_detect: 清理 Redis 运行态失败 user=%d err=%v", userID, redisErr))
		} else {
			result.Backend = "redis"
			result.Cleared += keys
			result.UpgradedUsers += demoted
		}
	}

	keys, demoted := clearDistillMemoryState(tokenIDs)
	result.Cleared += keys
	result.UpgradedUsers += demoted
	return result
}

// distillTokenIDsForClear 返回「按用户清」要覆盖的令牌 id 列表；userID <= 0 返回
// (nil, nil) 表示清全部。令牌有软删，查询会自动排除已删令牌。
func distillTokenIDsForClear(userID int) ([]int, error) {
	if userID <= 0 {
		return nil, nil
	}
	var ids []int
	if err := model.DB.Model(&model.Token{}).Where("user_id = ?", userID).Pluck("id", &ids).Error; err != nil {
		return nil, err
	}
	return ids, nil
}

// clearDistillRedisState 用 SCAN 找出本次范围内的键并分批删除。
// tokenIDs == nil 表示清全部；否则只清属于这些令牌的键。
func clearDistillRedisState(ctx context.Context, tokenIDs []int) (cleared int, demoted int, err error) {
	cursor := uint64(0)
	for {
		scanCtx, cancel := context.WithTimeout(ctx, time.Second)
		keys, next, scanErr := common.RDB.Scan(scanCtx, cursor, "distill:*", distillCacheScanBatch).Result()
		cancel()
		if scanErr != nil {
			return cleared, demoted, scanErr
		}
		targets := make([]string, 0, len(keys))
		for _, key := range keys {
			if !distillKeyBelongsToAnyToken(key, tokenIDs) {
				continue
			}
			targets = append(targets, key)
			if strings.HasPrefix(key, distillDemoteKeyPre) {
				demoted++
			}
		}
		for start := 0; start < len(targets); start += distillCacheDeleteBatch {
			end := start + distillCacheDeleteBatch
			if end > len(targets) {
				end = len(targets)
			}
			delCtx, cancel := context.WithTimeout(ctx, time.Second)
			n, delErr := common.RDB.Del(delCtx, targets[start:end]...).Result()
			cancel()
			if delErr != nil {
				return cleared, demoted, delErr
			}
			cleared += int(n)
		}
		if next == 0 {
			return cleared, demoted, nil
		}
		cursor = next
	}
}

// distillKeyBelongsToAnyToken 判断键是否属于这些令牌中的任意一个；tokenIDs == nil
// 表示清全部（恒 true）。空切片（该用户无令牌）返回 false，什么都不清。
func distillKeyBelongsToAnyToken(key string, tokenIDs []int) bool {
	if tokenIDs == nil {
		return true
	}
	for _, tokenID := range tokenIDs {
		if distillKeyBelongsToToken(key, tokenID) {
			return true
		}
	}
	return false
}

// distillKeyBelongsToToken 判断一个 distill:* 键是否属于该令牌。
//
// ⛔ 不能一律用前缀匹配：`distill:alert:{token:12}` 是 `distill:alert:{token:123}`
// 的前缀，前缀匹配会把别人的键一起删掉。带尾部 `:` 的（rpm/bucket/dedup）
// 才用前缀，其余必须精确相等。
func distillKeyBelongsToToken(key string, tokenID int) bool {
	prefixes := []string{
		fmt.Sprintf("%s%d:", distillRPMKeyPrefix, tokenID),
		fmt.Sprintf("%s%d:", distillBucketKeyPrefix, tokenID),
		fmt.Sprintf("%s{token:%d}:", distillDedupKeyPrefix, tokenID),
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(key, prefix) {
			return true
		}
	}
	exact := []string{
		fmt.Sprintf("%s{token:%d}", distillConfirmKeyPrefix, tokenID),
		fmt.Sprintf("%s{token:%d}", distillDemoteKeyPre, tokenID),
		fmt.Sprintf("%s{token:%d}", distillAlertThrottleKeyPrefix, tokenID),
	}
	for _, want := range exact {
		if key == want {
			return true
		}
	}
	return false
}

// clearDistillMemoryState 清进程内兜底那份。tokenIDs == nil 表示清全部。
func clearDistillMemoryState(tokenIDs []int) (cleared int, demoted int) {
	if tokenIDs == nil {
		keys, demotedUsers := distillMemoryRPM.clearState(0)
		cleared += keys
		demoted += demotedUsers
		cleared += distillAlertClearThrottle(0)
		return cleared, demoted
	}
	for _, tokenID := range tokenIDs {
		keys, demotedUsers := distillMemoryRPM.clearState(tokenID)
		cleared += keys
		demoted += demotedUsers
		cleared += distillAlertClearThrottle(tokenID)
	}
	return cleared, demoted
}
