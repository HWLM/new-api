package service

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/model"
)

// 一键清空运行态（规格 §20）。
//
// ⛔ 这里的用例只覆盖内存那份：测试环境没有 Redis，但线上真正在跑的也是这份
// 兜底 —— Redis 没配 / 连不上时整条链路都在这儿，只清 Redis 等于点了没点。
//
// PR2 后运行态按**令牌**建键，uid 在这些用例里就是「令牌 id」。

// seedDistillRuntime 给一个令牌塞满六类运行态。
func seedDistillRuntime(uid int, doc string) {
	distillMemoryRPM.bump(uid, time.Now().Unix()/60)
	distillMemoryRPM.buckets[uid] = time.Now().Unix()
	distillMemoryRPM.confirms[uid] = []time.Time{time.Now()}
	distillMemoryRPM.demoteUntil[uid] = time.Now().Add(time.Hour)
	distillDedupMark(uid, doc, 600, DistillVerdict{Hit: true, Score: 0.9})
	if !distillAlertTakeThrottle(uid, 600) {
		panic("seed: throttle must be free")
	}
}

func requireToken(t *testing.T, id, userID int) {
	t.Helper()
	if err := model.DB.Create(&model.Token{
		Id:     id,
		UserId: userID,
		Key:    fmt.Sprintf("ptx_distill_cache_%d", id),
		Name:   fmt.Sprintf("token-%d", id),
	}).Error; err != nil {
		t.Fatalf("seed token %d: %v", id, err)
	}
}

// 按用户清要覆盖该用户所有令牌（PR2）：先查令牌 id 列表，再逐个清；其他用户的
// 令牌不受影响。
func TestClearDistillRuntimeStateByUserCoversAllTokens(t *testing.T) {
	setupJevCallTestDB(t)
	requireToken(t, 101, 9401)
	requireToken(t, 102, 9401)
	requireToken(t, 201, 9402)

	resetDistillMemory(t)
	distillAlertClearThrottle(0)
	seedDistillRuntime(101, "body-a")
	seedDistillRuntime(102, "body-b")
	seedDistillRuntime(201, "body-c")

	result := ClearDistillRuntimeState(context.Background(), 9401)
	if result.UpgradedUsers != 2 {
		t.Fatalf("two demoted tokens of user 9401 should be released, got %d", result.UpgradedUsers)
	}

	distillMemoryRPM.mu.Lock()
	defer distillMemoryRPM.mu.Unlock()
	if _, ok := distillMemoryRPM.demoteUntil[101]; ok {
		t.Fatal("token 101's demotion must be cleared")
	}
	if _, ok := distillMemoryRPM.demoteUntil[102]; ok {
		t.Fatal("token 102's demotion must be cleared")
	}
	if _, ok := distillMemoryRPM.demoteUntil[201]; !ok {
		t.Fatal("another user's token 201 must survive")
	}
}

func TestClearDistillRuntimeStateAllUsersWipesEverything(t *testing.T) {
	resetDistillMemory(t)
	distillAlertClearThrottle(0)
	seedDistillRuntime(9411, "body-a")
	seedDistillRuntime(9412, "body-b")

	result := ClearDistillRuntimeState(context.Background(), 0)

	if result.UpgradedUsers != 2 {
		t.Fatalf("both demoted tokens should be released, got %d", result.UpgradedUsers)
	}
	distillMemoryRPM.mu.Lock()
	defer distillMemoryRPM.mu.Unlock()
	if len(distillMemoryRPM.rpm) != 0 || len(distillMemoryRPM.buckets) != 0 ||
		len(distillMemoryRPM.confirms) != 0 || len(distillMemoryRPM.demoteUntil) != 0 ||
		len(distillMemoryRPM.dedup) != 0 {
		t.Fatalf("a full clear must empty every structure: rpm=%d bucket=%d confirm=%d demote=%d dedup=%d",
			len(distillMemoryRPM.rpm), len(distillMemoryRPM.buckets),
			len(distillMemoryRPM.confirms), len(distillMemoryRPM.demoteUntil), len(distillMemoryRPM.dedup))
	}
	distillAlertThrottleMu.Lock()
	defer distillAlertThrottleMu.Unlock()
	if len(distillAlertThrottle) != 0 {
		t.Fatalf("a full clear must empty the alert throttle, got %d entries", len(distillAlertThrottle))
	}
}

// ⛔ 前缀匹配的经典坑（token 版）：`distill:alert:{token:12}` 是
// `distill:alert:{token:123}` 的前缀，照抄前缀匹配会把别人的键一起删掉。
func TestDistillKeyBelongsToTokenDoesNotOverMatch(t *testing.T) {
	cases := []struct {
		key   string
		token int
		match bool
	}{
		{"distill:rpm:12:28900000", 12, true},
		{"distill:rpm:123:28900000", 12, false},
		{"distill:bucket:12:9633", 12, true},
		{"distill:confirm:{token:12}", 12, true},
		{"distill:confirm:{token:123}", 12, false},
		{"distill:demote:{token:12}", 12, true},
		{"distill:alert:{token:12}", 12, true},
		{"distill:alert:{token:123}", 12, false},
		{"distill:dedup:{token:12}:abcdef", 12, true},
		{"distill:dedup:{token:123}:abcdef", 12, false},
	}
	for _, c := range cases {
		if got := distillKeyBelongsToToken(c.key, c.token); got != c.match {
			t.Fatalf("key %q for token %d: want %v, got %v", c.key, c.token, c.match, got)
		}
	}
}
