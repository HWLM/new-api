package model

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
)

func cacheSetToken(token Token) error {
	key := common.GenerateHMAC(token.Key)
	token.Clean()
	// Redis hashes decode empty pointer values as nil. A comma parses as
	// zero candidates and can never match an individual group name.
	emptyGroupList := ","
	if token.LegacyGroupCandidates != nil && *token.LegacyGroupCandidates == "" {
		token.LegacyGroupCandidates = &emptyGroupList
	}
	if token.LegacyGroupPlaceholder != nil && *token.LegacyGroupPlaceholder == "" {
		token.LegacyGroupPlaceholder = &emptyGroupList
	}
	err := common.RedisHSetObj(fmt.Sprintf("token:%s", key), &token, time.Duration(common.RedisKeyCacheSeconds())*time.Second)
	if err != nil {
		return err
	}
	return nil
}

func cacheDeleteToken(key string) error {
	key = common.GenerateHMAC(key)
	err := common.RedisDelKey(fmt.Sprintf("token:%s", key))
	if err != nil {
		return err
	}
	return nil
}

// InvalidateTokenCachesByKeys 在定价分组改名提交后同步批量删除受影响令牌的 Redis 缓存。
// 改名已经提交，缓存清理失败不能回滚数据库；调用方记录错误并交由 TTL/重试兜底。
func InvalidateTokenCachesByKeys(keys []string) error {
	if len(keys) == 0 || !common.RedisEnabled || common.RDB == nil {
		return nil
	}
	seen := make(map[string]struct{}, len(keys))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	pipe := common.RDB.Pipeline()
	queued := 0
	for _, key := range keys {
		key = strings.TrimSpace(key)
		if key == "" {
			continue
		}
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		pipe.Del(ctx, fmt.Sprintf("token:%s", common.GenerateHMAC(key)))
		queued++
	}
	if queued == 0 {
		return nil
	}
	_, err := pipe.Exec(ctx)
	return err
}

func cacheIncrTokenQuota(key string, increment int64) error {
	key = common.GenerateHMAC(key)
	err := common.RedisHIncrBy(fmt.Sprintf("token:%s", key), constant.TokenFiledRemainQuota, increment)
	if err != nil {
		return err
	}
	return nil
}

func cacheDecrTokenQuota(key string, decrement int64) error {
	return cacheIncrTokenQuota(key, -decrement)
}

func cacheSetTokenField(key string, field string, value string) error {
	key = common.GenerateHMAC(key)
	err := common.RedisHSetField(fmt.Sprintf("token:%s", key), field, value)
	if err != nil {
		return err
	}
	return nil
}

// CacheGetTokenByKey 从缓存中获取 token，如果缓存中不存在，则从数据库中获取
func cacheGetTokenByKey(key string) (*Token, error) {
	hmacKey := common.GenerateHMAC(key)
	if !common.RedisEnabled {
		return nil, fmt.Errorf("redis is not enabled")
	}
	var token Token
	err := common.RedisHGetObj(fmt.Sprintf("token:%s", hmacKey), &token)
	if err != nil {
		return nil, err
	}
	token.Key = key
	if token.LegacyGroupCandidates != nil && *token.LegacyGroupCandidates == "," {
		empty := ""
		token.LegacyGroupCandidates = &empty
	}
	if token.LegacyGroupPlaceholder != nil && *token.LegacyGroupPlaceholder == "," {
		empty := ""
		token.LegacyGroupPlaceholder = &empty
	}
	return &token, nil
}
