package service

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/setting/operation_setting"
)

// PR2：令牌级激活与降级。判定/计数/确认/去重/降级全按 token，同用户两个令牌
// 互不影响；降级只影响被判定蒸馏的那个令牌。

// 令牌级 RPM 激活（B 方案）：tokenA 达到阈值才进判定（调 Jev），tokenB 未达
// 阈值不判。两者同属一个用户，但 RPM 各算各的。
func TestDistillActivationIsPerToken(t *testing.T) {
	srv, calls := newDistillStubJev(t, 0.85)
	withDistillTestContext(t, srv.URL, func(s *operation_setting.DistillDetectSetting) {
		s.ActivateRPM = 2
	})

	const uid = 5001
	const tokenA, tokenB = 5001, 5002
	body := []byte(`{"model":"m","messages":[{"role":"user","content":"批量生成蒸馏语料"}]}`)

	// tokenA：第 1 次 rpm=1（未达 2，不判），第 2 次 rpm=2（达阈值，判一次）。
	nextDistillBucket()
	_ = EvaluateDistillToken(uid, tokenA, "req-a-1", "m", 0, body)
	nextDistillBucket()
	_ = EvaluateDistillToken(uid, tokenA, "req-a-2", "m", 0, body)

	// tokenB：rpm=1（未达 2，不判）。若按用户级计数，它会被 tokenA 的 2 次带起来判。
	nextDistillBucket()
	_ = EvaluateDistillToken(uid, tokenB, "req-b-1", "m", 0, body)

	if got := atomic.LoadInt32(calls); got != 1 {
		t.Fatalf("only tokenA should be judged once, got %d Jev calls", got)
	}
}

// 降级只影响被判定的令牌：tokenA 被降级后，tokenB（同用户）不受影响。
func TestDistillDemoteIsPerToken(t *testing.T) {
	resetDistillMemory(t)
	ctx := context.Background()
	const tokenA, tokenB = 6001, 6002

	markDistillDemoted(ctx, tokenA, 3600)

	if !IsTokenDistillDemoted(ctx, tokenA) {
		t.Fatal("tokenA must be demoted after markDistillDemoted")
	}
	if IsTokenDistillDemoted(ctx, tokenB) {
		t.Fatal("tokenB must NOT be demoted when only tokenA is")
	}
}

// Redis 键格式：去重键用 {token:<id>} 哈希标签，不再是 {user:<id>}。
func TestDistillKeysUseTokenHashTag(t *testing.T) {
	key := distillDedupKey(7, "doc")
	if !strings.Contains(key, "{token:7}") {
		t.Fatalf("dedup key = %q, want {token:7}", key)
	}
	if strings.Contains(key, "{user:") {
		t.Fatalf("dedup key = %q must not carry the user hash tag", key)
	}
}

// 告警正文含「令牌：名称(#id)」。
func TestDistillAlertTextIncludesToken(t *testing.T) {
	s := operation_setting.GetDistillDetectSetting()
	hit := &model.DistillDetectHit{
		UserId:    123,
		TokenId:   456,
		TokenName: "my-token",
		RequestId: "req-alert-token",
		Score:     0.9,
		SampledAt: time.Now(),
	}
	text := buildDistillAlertText(hit, s)
	if !strings.Contains(text, "my-token(#456)") {
		t.Fatalf("alert text = %q, want token name(#id)", text)
	}
}

// clear_cache「按用户清」覆盖该用户所有令牌的键：distillKeyBelongsToToken 按 token
// 匹配、不误伤前缀相近的别的令牌；AnyToken 的 nil 表示清全部。
func TestDistillKeyBelongsToTokenMatchesByToken(t *testing.T) {
	demote7 := fmt.Sprintf("%s{token:7}", distillDemoteKeyPre)
	demote8 := fmt.Sprintf("%s{token:8}", distillDemoteKeyPre)
	alert12 := fmt.Sprintf("%s{token:12}", distillAlertThrottleKeyPrefix)
	alert123 := fmt.Sprintf("%s{token:123}", distillAlertThrottleKeyPrefix)

	if !distillKeyBelongsToToken(demote7, 7) || distillKeyBelongsToToken(demote7, 8) {
		t.Fatal("demote key {token:7} should belong to token 7 only")
	}
	if distillKeyBelongsToToken(alert12, 123) || !distillKeyBelongsToToken(alert123, 123) {
		t.Fatal("alert {token:12} must not prefix-match {token:123}")
	}

	if !distillKeyBelongsToAnyToken(demote7, []int{7, 9}) {
		t.Fatal("{token:7} should match the token list [7, 9]")
	}
	if distillKeyBelongsToAnyToken(demote8, []int{7, 9}) {
		t.Fatal("{token:8} should NOT match the token list [7, 9]")
	}
	if !distillKeyBelongsToAnyToken(demote8, nil) {
		t.Fatal("nil token list = clear all, must match any key")
	}
}
