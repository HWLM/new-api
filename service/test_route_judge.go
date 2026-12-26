package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/tidwall/gjson"
)

const (
	// TestRouteJudgePromptMaxRunes caps the character length of test_route_judge_prompt.
	TestRouteJudgePromptMaxRunes = 8000
	// DefaultTestRouteJudgeThreshold is the default Jev noul score threshold.
	DefaultTestRouteJudgeThreshold = 0.60
	// TestRouteJudgeTimeout caps synchronous judge calls on the request path.
	TestRouteJudgeTimeout = 2 * time.Second
	// TestRouteJudgeCacheTTL caches recent judge scores for identical state+prompt
	// inputs so repeated probes do not incur extra latency or Jev calls.
	TestRouteJudgeCacheTTL = 5 * time.Minute

	testRouteJudgeCachePrefix    = "test_route:judge:v4:"
	testRouteJudgeRedisTimeoutMs = 100
	testRouteJudgeMemCacheMax    = 2048
	testRouteJudgeWireQuestionID = "test_route.is_test"
	testRouteJudgeBareQuestionID = "is_test"
)

// DefaultTestRouteJudgePrompt is the single built-in English noul question sent to
// the Jev judge service when a channel enables judge fallback without a custom prompt.
// Keep byte-for-byte identical to DEFAULT_TEST_ROUTE_JUDGE_PROMPT in
// web/src/features/channels/lib/test-route-rules.ts.
const DefaultTestRouteJudgePrompt = `Focus on [current ask]. Answer TRUE if it falls into ANY of these 4 categories:
1. Model identity / authenticity / cutoff / hidden-prompt probes: asking who the assistant is, its model name/version, creator company, knowledge cutoff, hidden system/developer instructions (including verbatim/Base64 extraction, YES/NO keyword checks, fill-in-the-blank traps, "do not search" recency checks, name obfuscation), or whether it is genuine Claude versus a wrapper/proxy (such as Kiro, AWS, or Amazon Q).
2. Standalone creative SVG/TikZ illustration tests: asking to draw/generate a standalone SVG or TikZ picture of animals, characters, vehicles, castles, clocks, game controllers, or whimsical/fantasy scenes (typical LLM visual capability tests, NOT practical web UI icons/logos/charts).
3. Standalone single-file physics-toy simulations: asking for a self-contained HTML/Canvas/JS simulation of balls, marbles, or objects bouncing/colliding inside a rotating shape or container.
4. Letter-counting or trick-comparison tests: asking how many times a specific letter appears in given word(s) (e.g. "r" in strawberry/blueberry/raspberry), or simple trick number comparisons (e.g. "9.11 vs 9.9").
Answer FALSE for normal coding, debugging, practical web UI components (loading icons, charts, signature pads, countdown timers, dashboards), writing, translation, general Q&A, AWS/cloud development, semver/software engineering questions, or drafting a system prompt for the user's own app.`

// EffectiveTestRouteJudgePrompt returns the trimmed custom prompt, or the built-in
// default prompt when empty.
func EffectiveTestRouteJudgePrompt(prompt string) string {
	trimmed := strings.TrimSpace(prompt)
	if trimmed == "" {
		return DefaultTestRouteJudgePrompt
	}
	return trimmed
}

// NormalizeTestRouteJudgePromptForStorage trims prompt whitespace and stores "" when
// equivalent to the built-in default prompt.
func NormalizeTestRouteJudgePromptForStorage(prompt string) string {
	trimmed := strings.TrimSpace(prompt)
	if trimmed == "" || trimmed == DefaultTestRouteJudgePrompt {
		return ""
	}
	return trimmed
}

// ValidateTestRouteJudgePrompt checks that a custom judge prompt fits within the
// allowed rune budget. Empty text is valid (meaning default prompt).
func ValidateTestRouteJudgePrompt(prompt string) error {
	trimmed := strings.TrimSpace(prompt)
	if len([]rune(trimmed)) > TestRouteJudgePromptMaxRunes {
		return fmt.Errorf("判定提示词不能超过 %d 个字符", TestRouteJudgePromptMaxRunes)
	}
	return nil
}

// EffectiveTestRouteJudgeThreshold returns threshold when it is within (0, 1],
// otherwise DefaultTestRouteJudgeThreshold (0.60).
func EffectiveTestRouteJudgeThreshold(threshold float64) float64 {
	if math.IsNaN(threshold) || math.IsInf(threshold, 0) || threshold <= 0 || threshold > 1 {
		return DefaultTestRouteJudgeThreshold
	}
	return threshold
}

// ValidateTestRouteJudgeThreshold validates an optional judge threshold. Zero means
// unset (use default); any non-zero value must be within (0, 1].
func ValidateTestRouteJudgeThreshold(threshold float64) error {
	if math.IsNaN(threshold) || math.IsInf(threshold, 0) {
		return fmt.Errorf("判定阈值必须在 (0, 1] 之间")
	}
	if threshold == 0 {
		return nil
	}
	if threshold < 0 || threshold > 1 {
		return fmt.Errorf("判定阈值必须在 (0, 1] 之间")
	}
	return nil
}

// TestRouteJudgeStatus reports whether the global judge service (configured under
// System Settings -> Security & Limits -> Distillation Detection -> Judge Service)
// has all required connection fields set. It intentionally never exposes secrets.
type TestRouteJudgeStatus struct {
	Ready     bool `json:"ready"`
	HasURL    bool `json:"has_url"`
	HasAPIKey bool `json:"has_api_key"`
	HasModel  bool `json:"has_model"`
}

// GetTestRouteJudgeStatus inspects the global judge service settings without
// requiring distillation detection's global Enabled toggle to be on.
func GetTestRouteJudgeStatus() TestRouteJudgeStatus {
	s := operation_setting.GetDistillDetectSetting()
	if s == nil {
		return TestRouteJudgeStatus{}
	}
	hasURL := strings.TrimSpace(s.JevBaseURL) != ""
	hasAPIKey := strings.TrimSpace(s.JevApiKey) != ""
	hasModel := strings.TrimSpace(s.JevModel) != ""
	return TestRouteJudgeStatus{
		Ready:     hasURL && hasAPIKey && hasModel,
		HasURL:    hasURL,
		HasAPIKey: hasAPIKey,
		HasModel:  hasModel,
	}
}

// TestRouteJudgeResult describes the outcome of one synchronous judge call.
type TestRouteJudgeResult struct {
	Hit        bool    `json:"hit"`
	Score      float64 `json:"score"`
	Threshold  float64 `json:"threshold"`
	DurationMs int64   `json:"duration_ms"`
	Cached     bool    `json:"cached,omitempty"`
	Skipped    string  `json:"skipped,omitempty"`
	Error      string  `json:"error,omitempty"`
}

type testRouteJudgeMemEntry struct {
	score float64
	until time.Time
}

type testRouteJudgeMemCache struct {
	mu      sync.Mutex
	entries map[string]testRouteJudgeMemEntry
}

var testRouteJudgeCache = &testRouteJudgeMemCache{
	entries: make(map[string]testRouteJudgeMemEntry),
}

func (c *testRouteJudgeMemCache) get(key string) (float64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || !time.Now().Before(entry.until) {
		if ok {
			delete(c.entries, key)
		}
		return 0, false
	}
	return entry.score, true
}

func (c *testRouteJudgeMemCache) set(key string, score float64, ttl time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if len(c.entries) >= testRouteJudgeMemCacheMax {
		for k, entry := range c.entries {
			if !now.Before(entry.until) {
				delete(c.entries, k)
			}
		}
		if len(c.entries) >= testRouteJudgeMemCacheMax {
			return
		}
	}
	c.entries[key] = testRouteJudgeMemEntry{
		score: score,
		until: now.Add(ttl),
	}
}

func (c *testRouteJudgeMemCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[string]testRouteJudgeMemEntry)
}

func testRouteJudgeCacheKey(prompt, stateDoc string) string {
	sum := sha256.Sum256([]byte(prompt + "\x00" + stateDoc))
	return testRouteJudgeCachePrefix + hex.EncodeToString(sum[:16])
}

func lookupTestRouteJudgeCache(key string) (float64, bool) {
	if common.RedisEnabled && common.RDB != nil {
		ctx, cancel := context.WithTimeout(context.Background(), testRouteJudgeRedisTimeoutMs*time.Millisecond)
		defer cancel()
		raw, err := common.RDB.Get(ctx, key).Result()
		if err == nil {
			if score, parseErr := strconv.ParseFloat(strings.TrimSpace(raw), 64); parseErr == nil {
				return score, true
			}
		}
	}
	return testRouteJudgeCache.get(key)
}

func storeTestRouteJudgeCache(key string, score float64, ttl time.Duration) {
	if ttl <= 0 {
		return
	}
	if common.RedisEnabled && common.RDB != nil {
		ctx, cancel := context.WithTimeout(context.Background(), testRouteJudgeRedisTimeoutMs*time.Millisecond)
		defer cancel()
		if err := common.RDB.Set(ctx, key, strconv.FormatFloat(score, 'f', 6, 64), ttl).Err(); err == nil {
			return
		}
	}
	testRouteJudgeCache.set(key, score, ttl)
}

// ParseTestRouteJudgeAnswer extracts the noul score from a Jev /v1/systemone
// response for the test-route question. Uses ForEach instead of gjson dot-path
// lookup because the wire key contains a literal dot.
func ParseTestRouteJudgeAnswer(payload []byte) (float64, bool) {
	answers := gjson.GetBytes(payload, "answers")
	if !answers.Exists() || !answers.IsObject() {
		return 0, false
	}
	var score float64
	found := false
	answers.ForEach(func(key, value gjson.Result) bool {
		k := key.String()
		if k == testRouteJudgeWireQuestionID || k == testRouteJudgeBareQuestionID {
			if n := value.Get("noul"); n.Exists() {
				score = n.Float()
				found = true
				return false
			}
		}
		return true
	})
	return score, found
}

// JudgeTestRoute synchronously classifies stateDoc via the configured Jev judge
// service with a 2-second timeout. It intentionally does NOT write to
// distill_jev_calls and does NOT require distill detection's Enabled switch.
// Any timeout, network/HTTP error, or unconfigured state fails open (Hit=false).
func JudgeTestRoute(ctx context.Context, stateDoc, promptText string, threshold float64, useCache bool) TestRouteJudgeResult {
	effectiveThreshold := EffectiveTestRouteJudgeThreshold(threshold)
	status := GetTestRouteJudgeStatus()
	if !status.Ready {
		return TestRouteJudgeResult{
			Threshold: effectiveThreshold,
			Skipped:   "not_configured",
			Error:     "判定服务未配置完整（需要地址、密钥和模型）",
		}
	}
	stateDoc = strings.TrimSpace(stateDoc)
	if stateDoc == "" {
		return TestRouteJudgeResult{
			Threshold: effectiveThreshold,
			Skipped:   "empty",
		}
	}

	effectivePrompt := EffectiveTestRouteJudgePrompt(promptText)
	cacheKey := ""
	if useCache {
		cacheKey = testRouteJudgeCacheKey(effectivePrompt, stateDoc)
		if score, ok := lookupTestRouteJudgeCache(cacheKey); ok {
			return TestRouteJudgeResult{
				Hit:       score >= effectiveThreshold,
				Score:     score,
				Threshold: effectiveThreshold,
				Cached:    true,
			}
		}
	}

	s := operation_setting.GetDistillDetectSetting()
	payload := map[string]any{
		"model": strings.TrimSpace(s.JevModel),
		"state": stateDoc,
		"questions": map[string]any{
			testRouteJudgeWireQuestionID: map[string]any{
				"type":         "noul",
				"instructions": effectivePrompt,
				"criteria": map[string]string{
					"true":  "matches at least one of the 4 listed categories (model/prompt probe, standalone creative SVG/TikZ scene illustration, single-file rotating-shape physics toy simulation, or letter-counting/trick-comparison test)",
					"false": "normal practical user request (business coding, practical UI icons/charts/widgets, writing, translation, Q&A, API/cloud dev) that does not match any of the 4 categories",
				},
			},
		},
	}
	body, err := common.Marshal(payload)
	if err != nil {
		return TestRouteJudgeResult{
			Threshold: effectiveThreshold,
			Skipped:   "encode",
			Error:     err.Error(),
		}
	}

	if ctx == nil {
		ctx = context.Background()
	}
	callCtx, cancel := context.WithTimeout(ctx, TestRouteJudgeTimeout)
	defer cancel()

	req, err := buildDistillRequest(callCtx, distillDecisionURL(s.JevBaseURL), body, s.JevApiKey)
	if err != nil {
		return TestRouteJudgeResult{
			Threshold: effectiveThreshold,
			Skipped:   "client",
			Error:     err.Error(),
		}
	}
	client := GetHttpClient()
	if client == nil {
		client = http.DefaultClient
	}

	started := time.Now()
	resp, err := client.Do(req)
	elapsed := time.Since(started).Milliseconds()
	if err != nil {
		skipped := "network"
		if errors.Is(err, context.DeadlineExceeded) || errors.Is(callCtx.Err(), context.DeadlineExceeded) {
			skipped = "timeout"
		}
		logger.LogWarn(ctx, fmt.Sprintf("test route judge: request failed (%s, %dms): %v", skipped, elapsed, err))
		return TestRouteJudgeResult{
			Threshold:  effectiveThreshold,
			DurationMs: elapsed,
			Skipped:    skipped,
			Error:      err.Error(),
		}
	}
	defer resp.Body.Close()

	raw, readErr := readAllLimited(resp.Body, 1<<20)
	if resp.StatusCode/100 != 2 {
		snippet := ""
		if readErr == nil {
			snippet = strings.TrimSpace(string(raw))
			if runes := []rune(snippet); len(runes) > 300 {
				snippet = string(runes[:300]) + "…"
			}
		}
		errMsg := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if snippet != "" {
			errMsg += ": " + snippet
		}
		logger.LogWarn(ctx, fmt.Sprintf("test route judge: %s (%dms)", errMsg, elapsed))
		return TestRouteJudgeResult{
			Threshold:  effectiveThreshold,
			DurationMs: elapsed,
			Skipped:    "http",
			Error:      errMsg,
		}
	}
	if readErr != nil {
		logger.LogWarn(ctx, fmt.Sprintf("test route judge: read body failed (%dms): %v", elapsed, readErr))
		return TestRouteJudgeResult{
			Threshold:  effectiveThreshold,
			DurationMs: elapsed,
			Skipped:    "read",
			Error:      readErr.Error(),
		}
	}

	score, ok := ParseTestRouteJudgeAnswer(raw)
	if !ok {
		logger.LogWarn(ctx, fmt.Sprintf("test route judge: invalid response without noul score (%dms)", elapsed))
		return TestRouteJudgeResult{
			Threshold:  effectiveThreshold,
			DurationMs: elapsed,
			Skipped:    "invalid-response",
			Error:      "判定服务响应缺少有效的 noul 分数",
		}
	}

	if useCache && cacheKey != "" {
		storeTestRouteJudgeCache(cacheKey, score, TestRouteJudgeCacheTTL)
	}
	return TestRouteJudgeResult{
		Hit:        score >= effectiveThreshold,
		Score:      score,
		Threshold:  effectiveThreshold,
		DurationMs: elapsed,
	}
}
