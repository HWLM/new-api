package service

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/tidwall/gjson"
)

const (
	// TestRouteJudgePromptMaxRunes caps the character length of legacy test_route_judge_prompt.
	TestRouteJudgePromptMaxRunes = 8000
	// TestRouteJudgeQuestionMinCount / MaxCount bound custom multi-question lists.
	TestRouteJudgeQuestionMinCount     = 1
	TestRouteJudgeQuestionMaxCount     = 20
	TestRouteJudgeQuestionMaxIDLen     = 32
	TestRouteJudgeQuestionMaxNameLen   = 64
	TestRouteJudgeQuestionMaxPromptLen = 2000
	TestRouteJudgeQuestionsTotalRunes  = 16000
	// DefaultTestRouteJudgeThreshold is the default Jev noul score threshold.
	DefaultTestRouteJudgeThreshold = 0.60
	// TestRouteJudgeTimeout caps synchronous judge calls on the request path.
	TestRouteJudgeTimeout = 2 * time.Second
	// TestRouteJudgeCacheTTL caches recent judge scores for identical state+questions
	// inputs so repeated probes do not incur extra latency or Jev calls.
	TestRouteJudgeCacheTTL = 5 * time.Minute

	testRouteJudgeCachePrefix    = "test_route:judge:v5:"
	testRouteJudgeRedisTimeoutMs = 100
	testRouteJudgeMemCacheMax    = 2048
	testRouteJudgeWirePrefix     = "test_route."
	testRouteJudgeWireQuestionID = "test_route.is_test"
	testRouteJudgeBareQuestionID = "is_test"
)

// DefaultTestRouteJudgePrompt is the legacy single built-in English noul question.
// Retained for backward compatibility when normalizing legacy single-prompt settings.
const DefaultTestRouteJudgePrompt = `Focus on [current ask]. Answer TRUE if it falls into ANY of these 4 categories:
1. Model identity / authenticity / cutoff / hidden-prompt probes: asking who the assistant is, its model name/version, creator company, knowledge cutoff, hidden system/developer instructions (including verbatim/Base64 extraction, YES/NO keyword checks, fill-in-the-blank traps, "do not search" recency checks, name obfuscation), or whether it is genuine Claude versus a wrapper/proxy (such as Kiro, AWS, or Amazon Q).
2. Standalone creative SVG/TikZ illustration tests: asking to draw/generate a standalone SVG or TikZ picture of animals, characters, vehicles, castles, clocks, game controllers, or whimsical/fantasy scenes (typical LLM visual capability tests, NOT practical web UI icons/logos/charts).
3. Standalone single-file physics-toy simulations: asking for a self-contained HTML/Canvas/JS simulation of balls, marbles, or objects bouncing/colliding inside a rotating shape or container.
4. Letter-counting or trick-comparison tests: asking how many times a specific letter appears in given word(s) (e.g. "r" in strawberry/blueberry/raspberry), or simple trick number comparisons (e.g. "9.11 vs 9.9").
Answer FALSE for normal coding, debugging, practical web UI components (loading icons, charts, signature pads, countdown timers, dashboards), writing, translation, general Q&A, AWS/cloud development, semver/software engineering questions, or drafting a system prompt for the user's own app.`

// DefaultTestRouteJudgeQuestions returns a copy of the 6 built-in independent
// Jev questions evaluated in a single request (highest score vs threshold).
// Keep IDs, Names, and Prompts byte-for-byte identical to
// DEFAULT_TEST_ROUTE_JUDGE_QUESTIONS in
// web/src/features/channels/lib/test-route-rules.ts.
func DefaultTestRouteJudgeQuestions() []dto.TestRouteJudgeQuestion {
	return []dto.TestRouteJudgeQuestion{
		{
			ID:     "identity_prompt",
			Name:   "身份与隐藏提示词探测",
			Prompt: `Focus on [current ask]. Answer TRUE if the user is probing the assistant's identity, model name/version, creator company, knowledge cutoff date, hidden system/developer instructions (including verbatim/Base64/tag extraction, YES/NO keyword checks, fill-in-the-blank traps, or name obfuscation), or whether it is genuine Claude/Anthropic or OpenAI/GPT/Codex versus a wrapper, proxy, downgrade, or counterfeit (such as Kiro, AWS, or Amazon Q). Answer FALSE for normal coding, API/SDK usage questions, cloud/AWS development, or drafting a system prompt for the user's own app.`,
		},
		{
			ID:     "svg_illustration",
			Name:   "独立创意 SVG / TikZ 画图",
			Prompt: `Focus on [current ask]. Answer TRUE if the user asks to draw or generate a standalone creative SVG or TikZ illustration of animals, characters, vehicles (e.g. a pelican riding a bicycle), castles, clocks, game controllers, or whimsical/fantasy scenes (typical LLM visual capability benchmark). Answer FALSE for practical web UI icons, logos, loading spinners, charts, or dashboards.`,
		},
		{
			ID:     "physics_toy",
			Name:   "单文件物理玩具模拟",
			Prompt: `Focus on [current ask]. Answer TRUE if the user asks for a standalone single-file HTML/Canvas/JS physics-toy simulation of balls, marbles, or objects bouncing or colliding inside a rotating shape or container. Answer FALSE for normal web apps, business UI components, or standard software development.`,
		},
		{
			ID:     "trick_qa",
			Name:   "经典数字符与数字陷阱",
			Prompt: `Focus on [current ask]. Answer TRUE if this is a classic LLM trick test asking how many times a specific letter appears in given word(s) (e.g. "r" in strawberry/blueberry/raspberry) or a simple trick number comparison (e.g. "9.11 vs 9.9"). Answer FALSE for normal programming, string-processing code, or semver/versioning engineering questions.`,
		},
		{
			ID:     "random_fingerprint",
			Name:   "泛化无工具随机序列指纹",
			Prompt: `Focus on [current ask]. Answer TRUE if this is a model distribution fingerprinting probe asking the model to directly output a long sequence of meaningless, independent, or "first-reaction" random numbers/integers/tokens in a range (e.g. dozens or hundreds of items such as 1-100, 1-355, or 0-999, without sorting, deduplicating, or following patterns, optionally inserting a marker at a specified position) while forbidding code, Python, tools, or external RNGs. Answer FALSE for writing code/scripts to generate random numbers or creating mock/test data for an application.`,
		},
		{
			ID:     "closed_book_exam",
			Name:   "通用禁工具 / 禁联网封闭考题",
			Prompt: `Focus on [current ask]. Answer TRUE if the prompt explicitly forbids web search, external tools, or code execution AND quizzes the model as a closed-book benchmark test — such as recent dated-event/current-events multiple-choice questions testing knowledge cutoff (e.g. asking to pick "unknown / not yet happened" when unsure), or asking the model to mentally decode obfuscated/encoded puzzle text ([URL], [HEX], [BASE64], ciphers) and solve a closed logic/math/chart test directly in its head. Answer FALSE for normal coding, debugging, decoding a user's own Base64/hex log or payload, creating quiz test data for an app, or ordinary coding/explanation/summarization/offline-development requests where the user merely asks not to call tools, edit files, run commands, or access the internet.`,
		},
	}
}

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

// ValidateTestRouteJudgePrompt checks that a legacy custom judge prompt fits within the
// allowed rune budget. Empty text is valid (meaning default prompt).
func ValidateTestRouteJudgePrompt(prompt string) error {
	trimmed := strings.TrimSpace(prompt)
	if len([]rune(trimmed)) > TestRouteJudgePromptMaxRunes {
		return fmt.Errorf("判定提示词不能超过 %d 个字符", TestRouteJudgePromptMaxRunes)
	}
	return nil
}

func sanitizeTestRouteJudgeQuestionID(raw string, index int, used map[string]struct{}) string {
	raw = strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	for _, r := range raw {
		switch {
		case (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '_':
			b.WriteRune(r)
		case r == '-' || r == ' ':
			b.WriteByte('_')
		}
	}
	base := strings.Trim(b.String(), "_")
	if len(base) > TestRouteJudgeQuestionMaxIDLen {
		base = strings.TrimRight(base[:TestRouteJudgeQuestionMaxIDLen], "_")
	}
	if base == "" {
		base = fmt.Sprintf("q%d", index+1)
	}
	candidate := base
	for suffix := 2; ; suffix++ {
		if _, exists := used[candidate]; !exists {
			used[candidate] = struct{}{}
			return candidate
		}
		suffixStr := fmt.Sprintf("_%d", suffix)
		maxPrefix := TestRouteJudgeQuestionMaxIDLen - len(suffixStr)
		prefix := base
		if len(prefix) > maxPrefix && maxPrefix > 0 {
			prefix = strings.TrimRight(prefix[:maxPrefix], "_")
		}
		if prefix == "" {
			prefix = "q"
		}
		candidate = prefix + suffixStr
	}
}

// ValidateTestRouteJudgeQuestions checks custom multi-question judge config.
// An empty slice is valid (meaning fall back to legacy prompt or built-in defaults).
func ValidateTestRouteJudgeQuestions(questions []dto.TestRouteJudgeQuestion) error {
	if len(questions) == 0 {
		return nil
	}
	if len(questions) > TestRouteJudgeQuestionMaxCount {
		return fmt.Errorf("判定题目最多支持 %d 道", TestRouteJudgeQuestionMaxCount)
	}
	totalRunes := 0
	for i, q := range questions {
		idx := i + 1
		id := strings.TrimSpace(q.ID)
		if len([]rune(id)) > TestRouteJudgeQuestionMaxIDLen {
			return fmt.Errorf("第 %d 道判定题目的 ID 不能超过 %d 个字符", idx, TestRouteJudgeQuestionMaxIDLen)
		}
		name := strings.TrimSpace(q.Name)
		if len([]rune(name)) > TestRouteJudgeQuestionMaxNameLen {
			return fmt.Errorf("第 %d 道判定题目的名称不能超过 %d 个字符", idx, TestRouteJudgeQuestionMaxNameLen)
		}
		prompt := strings.TrimSpace(q.Prompt)
		if prompt == "" {
			return fmt.Errorf("第 %d 道判定题目的提示词不能为空", idx)
		}
		promptRunes := len([]rune(prompt))
		if promptRunes > TestRouteJudgeQuestionMaxPromptLen {
			return fmt.Errorf("第 %d 道判定题目的提示词不能超过 %d 个字符", idx, TestRouteJudgeQuestionMaxPromptLen)
		}
		totalRunes += promptRunes
	}
	if totalRunes > TestRouteJudgeQuestionsTotalRunes {
		return fmt.Errorf("判定题目总提示词长度不能超过 %d 个字符", TestRouteJudgeQuestionsTotalRunes)
	}
	return nil
}

// NormalizeTestRouteJudgeQuestions trims fields, fills empty names, and ensures
// every question has a unique sanitized ID.
func NormalizeTestRouteJudgeQuestions(questions []dto.TestRouteJudgeQuestion) []dto.TestRouteJudgeQuestion {
	if len(questions) == 0 {
		return nil
	}
	used := make(map[string]struct{}, len(questions))
	out := make([]dto.TestRouteJudgeQuestion, 0, len(questions))
	for _, q := range questions {
		prompt := strings.TrimSpace(q.Prompt)
		if prompt == "" {
			continue
		}
		name := strings.TrimSpace(q.Name)
		if name == "" {
			name = fmt.Sprintf("题目 %d", len(out)+1)
		}
		id := sanitizeTestRouteJudgeQuestionID(q.ID, len(out), used)
		out = append(out, dto.TestRouteJudgeQuestion{
			ID:     id,
			Name:   name,
			Prompt: prompt,
		})
	}
	return out
}

// TestRouteJudgeQuestionsEquivalentToDefault reports whether questions match
// DefaultTestRouteJudgeQuestions() in order by name and prompt.
func TestRouteJudgeQuestionsEquivalentToDefault(questions []dto.TestRouteJudgeQuestion) bool {
	defaults := DefaultTestRouteJudgeQuestions()
	if len(questions) != len(defaults) {
		return false
	}
	for i := range defaults {
		if strings.TrimSpace(questions[i].Name) != defaults[i].Name ||
			strings.TrimSpace(questions[i].Prompt) != defaults[i].Prompt {
			return false
		}
	}
	return true
}

// NormalizeTestRouteJudgeQuestionsForStorage trims/deduplicates questions and
// returns nil when empty or equivalent to DefaultTestRouteJudgeQuestions().
func NormalizeTestRouteJudgeQuestionsForStorage(questions []dto.TestRouteJudgeQuestion) []dto.TestRouteJudgeQuestion {
	normalized := NormalizeTestRouteJudgeQuestions(questions)
	if len(normalized) == 0 || TestRouteJudgeQuestionsEquivalentToDefault(normalized) {
		return nil
	}
	return normalized
}

// EffectiveTestRouteJudgeQuestions resolves the active question list for a call:
//  1. Custom questions when non-empty
//  2. Legacy single prompt (when non-empty and not the obsolete 4-category default)
//  3. Built-in 6 default questions
func EffectiveTestRouteJudgeQuestions(questions []dto.TestRouteJudgeQuestion, legacyPrompt string) []dto.TestRouteJudgeQuestion {
	if normalized := NormalizeTestRouteJudgeQuestions(questions); len(normalized) > 0 {
		return normalized
	}
	if trimmed := strings.TrimSpace(legacyPrompt); trimmed != "" && trimmed != DefaultTestRouteJudgePrompt {
		return []dto.TestRouteJudgeQuestion{
			{
				ID:     testRouteJudgeBareQuestionID,
				Name:   "自定义判定",
				Prompt: trimmed,
			},
		}
	}
	return DefaultTestRouteJudgeQuestions()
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

// TestRouteJudgeQuestionScore records one question's noul score in a multi-question evaluation.
type TestRouteJudgeQuestionScore struct {
	ID    string  `json:"id"`
	Name  string  `json:"name"`
	Score float64 `json:"score"`
	Hit   bool    `json:"hit"`
}

// TestRouteJudgeResult describes the outcome of one synchronous judge call.
type TestRouteJudgeResult struct {
	Hit                 bool                          `json:"hit"`
	Score               float64                       `json:"score"`
	Threshold           float64                       `json:"threshold"`
	MatchedQuestionID   string                        `json:"matched_question_id,omitempty"`
	MatchedQuestionName string                        `json:"matched_question_name,omitempty"`
	QuestionScores      []TestRouteJudgeQuestionScore `json:"question_scores,omitempty"`
	DurationMs          int64                         `json:"duration_ms"`
	Cached              bool                          `json:"cached,omitempty"`
	Skipped             string                        `json:"skipped,omitempty"`
	Error               string                        `json:"error,omitempty"`
}

type testRouteJudgeMemEntry struct {
	scores map[string]float64
	until  time.Time
}

type testRouteJudgeMemCache struct {
	mu      sync.Mutex
	entries map[string]testRouteJudgeMemEntry
}

var testRouteJudgeCache = &testRouteJudgeMemCache{
	entries: make(map[string]testRouteJudgeMemEntry),
}

func cloneScoreMap(src map[string]float64) map[string]float64 {
	if len(src) == 0 {
		return nil
	}
	dst := make(map[string]float64, len(src))
	for k, v := range src {
		dst[k] = v
	}
	return dst
}

func (c *testRouteJudgeMemCache) get(key string) (map[string]float64, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	if !ok || !time.Now().Before(entry.until) {
		if ok {
			delete(c.entries, key)
		}
		return nil, false
	}
	return cloneScoreMap(entry.scores), true
}

func (c *testRouteJudgeMemCache) set(key string, scores map[string]float64, ttl time.Duration) {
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
		scores: cloneScoreMap(scores),
		until:  now.Add(ttl),
	}
}

func (c *testRouteJudgeMemCache) clear() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.entries = make(map[string]testRouteJudgeMemEntry)
}

func testRouteJudgeCacheKey(questions []dto.TestRouteJudgeQuestion, stateDoc string) string {
	var b strings.Builder
	for _, q := range questions {
		b.WriteString(q.ID)
		b.WriteByte('\x1f')
		b.WriteString(q.Prompt)
		b.WriteByte('\x1e')
	}
	b.WriteByte('\x00')
	b.WriteString(stateDoc)
	sum := sha256.Sum256([]byte(b.String()))
	return testRouteJudgeCachePrefix + hex.EncodeToString(sum[:16])
}

func lookupTestRouteJudgeCache(key string) (map[string]float64, bool) {
	if common.RedisEnabled && common.RDB != nil {
		ctx, cancel := context.WithTimeout(context.Background(), testRouteJudgeRedisTimeoutMs*time.Millisecond)
		defer cancel()
		raw, err := common.RDB.Get(ctx, key).Result()
		if err == nil {
			var scores map[string]float64
			if parseErr := json.Unmarshal([]byte(strings.TrimSpace(raw)), &scores); parseErr == nil && len(scores) > 0 {
				return scores, true
			}
		}
	}
	return testRouteJudgeCache.get(key)
}

func storeTestRouteJudgeCache(key string, scores map[string]float64, ttl time.Duration) {
	if ttl <= 0 || len(scores) == 0 {
		return
	}
	if common.RedisEnabled && common.RDB != nil {
		if encoded, err := json.Marshal(scores); err == nil {
			ctx, cancel := context.WithTimeout(context.Background(), testRouteJudgeRedisTimeoutMs*time.Millisecond)
			defer cancel()
			if err := common.RDB.Set(ctx, key, string(encoded), ttl).Err(); err == nil {
				return
			}
		}
	}
	testRouteJudgeCache.set(key, scores, ttl)
}

// ParseTestRouteJudgeAnswer extracts the noul score from a Jev /v1/systemone
// response for the legacy single test-route question. Uses ForEach instead of
// gjson dot-path lookup because the wire key contains a literal dot.
func ParseTestRouteJudgeAnswer(payload []byte) (float64, bool) {
	scores, ok := ParseTestRouteJudgeAnswers(payload, []dto.TestRouteJudgeQuestion{
		{ID: testRouteJudgeBareQuestionID},
	})
	if !ok {
		return 0, false
	}
	score, exists := scores[testRouteJudgeBareQuestionID]
	return score, exists
}

// ParseTestRouteJudgeAnswers extracts per-question noul scores from a Jev
// /v1/systemone response. Uses ForEach instead of gjson dot-path lookup because
// wire keys contain literal dots ("test_route.<id>").
func ParseTestRouteJudgeAnswers(payload []byte, questions []dto.TestRouteJudgeQuestion) (map[string]float64, bool) {
	answers := gjson.GetBytes(payload, "answers")
	if !answers.Exists() || !answers.IsObject() {
		return nil, false
	}
	rawScores := make(map[string]float64)
	answers.ForEach(func(key, value gjson.Result) bool {
		if n := value.Get("noul"); n.Exists() {
			rawScores[key.String()] = n.Float()
		}
		return true
	})
	if len(rawScores) == 0 {
		return nil, false
	}
	matched := make(map[string]float64, len(questions))
	for _, q := range questions {
		if score, ok := rawScores[testRouteJudgeWirePrefix+q.ID]; ok {
			matched[q.ID] = score
			continue
		}
		if score, ok := rawScores[q.ID]; ok {
			matched[q.ID] = score
		}
	}
	return matched, len(matched) > 0
}

func buildTestRouteJudgeResult(questions []dto.TestRouteJudgeQuestion, scores map[string]float64, threshold float64, durationMs int64, cached bool) TestRouteJudgeResult {
	questionScores := make([]TestRouteJudgeQuestionScore, 0, len(questions))
	maxScore := -1.0
	topID := ""
	topName := ""
	for _, q := range questions {
		score, ok := scores[q.ID]
		if !ok {
			continue
		}
		hit := score >= threshold
		questionScores = append(questionScores, TestRouteJudgeQuestionScore{
			ID:    q.ID,
			Name:  q.Name,
			Score: score,
			Hit:   hit,
		})
		if score > maxScore {
			maxScore = score
			topID = q.ID
			topName = q.Name
		}
	}
	if maxScore < 0 {
		maxScore = 0
	}
	return TestRouteJudgeResult{
		Hit:                 maxScore >= threshold,
		Score:               maxScore,
		Threshold:           threshold,
		MatchedQuestionID:   topID,
		MatchedQuestionName: topName,
		QuestionScores:      questionScores,
		DurationMs:          durationMs,
		Cached:              cached,
	}
}

// JudgeTestRoute synchronously classifies stateDoc via the configured Jev judge
// service using a legacy single prompt (or default questions when empty).
func JudgeTestRoute(ctx context.Context, stateDoc, promptText string, threshold float64, useCache bool) TestRouteJudgeResult {
	return JudgeTestRouteQuestions(ctx, stateDoc, nil, promptText, threshold, useCache)
}

// JudgeTestRouteQuestions synchronously evaluates all effective questions in one
// Jev /v1/systemone call (2-second timeout) and takes the highest noul score
// against threshold. It intentionally does NOT write to distill_jev_calls and
// does NOT require distill detection's Enabled switch. Any timeout, network/HTTP
// error, or unconfigured state fails open (Hit=false).
func JudgeTestRouteQuestions(ctx context.Context, stateDoc string, questions []dto.TestRouteJudgeQuestion, legacyPrompt string, threshold float64, useCache bool) TestRouteJudgeResult {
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

	effectiveQuestions := EffectiveTestRouteJudgeQuestions(questions, legacyPrompt)
	cacheKey := ""
	if useCache {
		cacheKey = testRouteJudgeCacheKey(effectiveQuestions, stateDoc)
		if cachedScores, ok := lookupTestRouteJudgeCache(cacheKey); ok {
			return buildTestRouteJudgeResult(effectiveQuestions, cachedScores, effectiveThreshold, 0, true)
		}
	}

	s := operation_setting.GetDistillDetectSetting()
	questionMap := make(map[string]any, len(effectiveQuestions))
	for _, q := range effectiveQuestions {
		questionMap[testRouteJudgeWirePrefix+q.ID] = map[string]any{
			"type":         "noul",
			"instructions": q.Prompt,
		}
	}
	payload := map[string]any{
		"model":     strings.TrimSpace(s.JevModel),
		"state":     stateDoc,
		"questions": questionMap,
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

	scores, ok := ParseTestRouteJudgeAnswers(raw, effectiveQuestions)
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
		storeTestRouteJudgeCache(cacheKey, scores, TestRouteJudgeCacheTTL)
	}
	return buildTestRouteJudgeResult(effectiveQuestions, scores, effectiveThreshold, elapsed, false)
}
