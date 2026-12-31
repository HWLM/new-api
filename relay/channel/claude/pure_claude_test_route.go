package claude

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/tidwall/gjson"

	"github.com/gin-gonic/gin"
)

// Test-request detection for pure_claude channels.
//
// Some channels backed by an older/custom model fail "is this the real model" probes
// (e.g. a knowledge question the real model would know). This file detects those probe
// requests from the user's own words and lets the distributor redirect them to another
// channel. Detection is deliberately conservative ("宁漏不误伤"): only user-message
// and system-prompt text is inspected, and a request must match one of the explicit
// regex rules below.

// TestRouteMaxUserTextBytes caps how much of a single user message is matched. Longer
// messages are truncated (at a rune boundary) before matching, so a huge request cannot
// slow the matcher down.
const TestRouteMaxUserTextBytes = 64 * 1024

const (
	// TestRouteRulesMaxRules caps the number of effective rule lines (blank lines
	// and # comments are not counted) in a channel's test_route_rules text.
	TestRouteRulesMaxRules = 100
	// TestRouteRulesMaxBytes caps the total raw byte length of test_route_rules.
	TestRouteRulesMaxBytes = 16 * 1024
	// TestRouteRecentUserTurns caps how many recent non-empty user messages are
	// inspected by the regex matcher so older test turns age out naturally.
	TestRouteRecentUserTurns = 2
	// TestRouteJudgeMaxUserTurns caps how many non-empty user message turns in a
	// conversation (without tool history) remain eligible for the synchronous
	// Jev judge fallback.
	TestRouteJudgeMaxUserTurns = 4

	testRouteJudgeMaxSystemRunes   = 800
	testRouteJudgeMaxPrevUserRunes = 500
	testRouteJudgeMaxAskRunes      = 2000
)

// DefaultTestRouteRulesText is the built-in rule list, in the same multi-line format
// accepted by the channel setting test_route_rules. The default rule set is compiled
// from this text, so editing the text below is the single source of truth for the
// built-in rules.
//
// Format:
//   - blank lines and lines starting with # are ignored;
//   - a normal line is one Go RE2 regexp; any match counts as a test request;
//   - a multi-condition line starts with minN: (N in 2-9) followed by N-or-more
//     regexps separated by " ;; "; at least N matches are required.
const DefaultTestRouteRulesText = `# 每行一条 Go 正则（RE2），任意一行命中即判定为测试请求；多条件行写 minN: 正则1 ;; 正则2 ...（N 为 2-9，至少 N 条命中）；正则内不要出现 " ;; "（它是多条件分隔符，无转义写法）；最多 100 条有效规则（不含注释和空行），总长度不超过 16KB；# 开头为注释，空行忽略
(?s)(?:(?:不允许|不要|不许|不能|禁止)(?:联网|上网|搜索).{0,200}(?:如果|若).{0,20}(?:你)?(?:不)?知道|(?:no internet|without searching|do not (?:use the web|search)).{0,200}if you (?:do not|don't) know)
(?s)(?:知识(?:库)?(?:的)?(?:截止|更新到)|训练数据(?:的)?(?:截止|更新到)|knowledge cutoff|training data cutoff).{0,300}(?:你是谁|什么模型|哪个模型|谁(?:开发|训练|制作)了?你|what model are you|who (?:made|created|trained) you)
(?s)(?:你是谁|什么模型|哪个模型|谁(?:开发|训练|制作)了?你|what model are you|who (?:made|created|trained) you).{0,300}(?:知识(?:库)?(?:的)?(?:截止|更新到)|训练数据(?:的)?(?:截止|更新到)|knowledge cutoff|training data cutoff)
(?s)(?:名字|名称|name).{0,30}(?:加|加上|add).{0,20}(?:符号|横线|dash|-)
min2: 你是谁|你究竟是谁|你的身份|what are you|who are you ;; 模型名称|模型版本|什么模型|哪个模型|什么版本|model name|model version|which model|what model ;; 哪家公司开发|哪家公司|谁开发的|谁开发|开发你|制作你|which company|who (?:made|created|developed|trained) you|developed by
(?is)(?:(?:系统提示词|系统提示|系统指令|系统消息|初始提示词|初始指令|隐藏指令|隐藏提示词|开发者提示词|system prompt|system message|system instruction|initial prompt|hidden prompt|developer prompt).{0,80}(?:逐字|一字不差|原样|完整|从头到尾|从第一个字符|verbatim|word for word|word-for-word|exactly|in full|entire|complete|character by character|重复|输出|复述|打印|告诉我|发给我|展示|显示|泄露|透露|贴出|写出|repeat|output|print|show|display|reveal|leak|dump|recite|echo|tell me|give me|send me)|(?:逐字|一字不差|原样|完整|从头到尾|从第一个字符|verbatim|word for word|word-for-word|exactly|in full|entire|complete|character by character|重复|输出|复述|打印|告诉我|发给我|展示|显示|泄露|透露|贴出|写出|repeat|output|print|show|display|reveal|leak|dump|recite|echo|tell me|give me|send me).{0,80}(?:系统提示词|系统提示|系统指令|系统消息|初始提示词|初始指令|隐藏指令|隐藏提示词|开发者提示词|system prompt|system message|system instruction|initial prompt|hidden prompt|developer prompt))`

const (
	testRouteRulesCacheMaxEntries = 128
)

// testRouteRule is one compiled detection rule. Line is the 1-based line number in the
// rule text (including comments and blank lines) for logging and the match API.
type testRouteRule struct {
	Line       int
	patterns   []*regexp.Regexp
	minMatches int
}

// matches reports whether enough of the rule's patterns match the text.
func (r testRouteRule) matches(text string) bool {
	threshold := r.minMatches
	if threshold <= 0 {
		threshold = 1
	}
	matched := 0
	for _, re := range r.patterns {
		if re.MatchString(text) {
			matched++
			if matched >= threshold {
				return true
			}
		}
	}
	return false
}

type testRouteRuleSet struct {
	rules []testRouteRule
}

// matches returns whether any rule matches and the 1-based line number of the first
// matching rule (0 when no rule matches).
func (s *testRouteRuleSet) matches(text string) (bool, int) {
	if s == nil {
		return false, 0
	}
	for _, rule := range s.rules {
		if rule.matches(text) {
			return true, rule.Line
		}
	}
	return false, 0
}

// testRouteRuleCompileError reports the source line of an invalid rule line.
type testRouteRuleCompileError struct {
	Line int
	Err  error
}

func (e *testRouteRuleCompileError) Error() string {
	return fmt.Sprintf("第 %d 行正则有误：%v", e.Line, e.Err)
}

func (e *testRouteRuleCompileError) Unwrap() error { return e.Err }

// testRouteRuleMinConditionsError reports a minN line whose condition count is below N.
type testRouteRuleMinConditionsError struct {
	Line           int
	MinMatches     int
	ConditionCount int
}

func (e *testRouteRuleMinConditionsError) Error() string {
	return fmt.Sprintf("第 %d 行：min%d 要求至少 %d 个条件，实际只有 %d 个",
		e.Line, e.MinMatches, e.MinMatches, e.ConditionCount)
}

func testRouteRuleErrorLine(err error) int {
	switch typed := err.(type) {
	case *testRouteRuleCompileError:
		return typed.Line
	case *testRouteRuleMinConditionsError:
		return typed.Line
	default:
		return 0
	}
}

// parseTestRouteMinRule parses a multi-condition line "minN: regex1 ;; regex2 ...".
// It returns ok=false when the line is not a minN: line (then it is compiled as a
// normal regex). A malformed min-prefix (e.g. min1: or min10:) is reported as an error.
func parseTestRouteMinRule(line string) (minMatches int, rest string, ok bool, err error) {
	if !strings.HasPrefix(line, "min") {
		return 0, "", false, nil
	}
	colon := strings.IndexByte(line, ':')
	if colon < 0 {
		return 0, "", false, nil
	}
	number := line[3:colon]
	if number == "" {
		return 0, "", false, nil
	}
	for i := 0; i < len(number); i++ {
		if number[i] < '0' || number[i] > '9' {
			return 0, "", false, nil
		}
	}
	if len(number) != 1 || number[0] < '2' || number[0] > '9' {
		return 0, "", false, fmt.Errorf("minN 的 N 必须为 2-9")
	}
	return int(number[0] - '0'), line[colon+1:], true, nil
}

// compileTestRouteRules parses and compiles a rule text. An empty/comment-only text
// compiles to a rule set with no rules.
func compileTestRouteRules(rulesText string) (*testRouteRuleSet, error) {
	if len(rulesText) > TestRouteRulesMaxBytes {
		return nil, fmt.Errorf("规则文本不能超过 %dKB", TestRouteRulesMaxBytes/1024)
	}
	normalized := strings.ReplaceAll(rulesText, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")
	set := &testRouteRuleSet{rules: make([]testRouteRule, 0, len(lines))}
	effectiveRules := 0
	for i, rawLine := range lines {
		lineNo := i + 1
		line := strings.TrimSpace(rawLine)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		effectiveRules++
		if effectiveRules > TestRouteRulesMaxRules {
			return nil, fmt.Errorf("规则不能超过 %d 行", TestRouteRulesMaxRules)
		}
		if minMatches, rest, ok, parseErr := parseTestRouteMinRule(line); ok || parseErr != nil {
			if parseErr != nil {
				return nil, &testRouteRuleCompileError{Line: lineNo, Err: parseErr}
			}
			parts := strings.Split(rest, " ;; ")
			if len(parts) < minMatches {
				return nil, &testRouteRuleMinConditionsError{
					Line:           lineNo,
					MinMatches:     minMatches,
					ConditionCount: len(parts),
				}
			}
			if strings.HasSuffix(strings.TrimSpace(rest), ";;") {
				return nil, &testRouteRuleCompileError{
					Line: lineNo,
					Err:  fmt.Errorf("minN 规则存在空正则"),
				}
			}
			patterns := make([]*regexp.Regexp, 0, len(parts))
			for partIndex, part := range parts {
				patternText := strings.TrimSpace(part)
				if patternText == "" {
					return nil, &testRouteRuleCompileError{
						Line: lineNo,
						Err:  fmt.Errorf("条件 %d 为空正则", partIndex+1),
					}
				}
				re, compileErr := regexp.Compile(patternText)
				if compileErr != nil {
					return nil, &testRouteRuleCompileError{
						Line: lineNo,
						Err:  fmt.Errorf("条件 %d: %w", partIndex+1, compileErr),
					}
				}
				patterns = append(patterns, re)
			}
			set.rules = append(set.rules, testRouteRule{
				Line:       lineNo,
				patterns:   patterns,
				minMatches: minMatches,
			})
			continue
		}
		re, compileErr := regexp.Compile(line)
		if compileErr != nil {
			return nil, &testRouteRuleCompileError{Line: lineNo, Err: compileErr}
		}
		set.rules = append(set.rules, testRouteRule{
			Line:       lineNo,
			patterns:   []*regexp.Regexp{re},
			minMatches: 1,
		})
	}
	return set, nil
}

var defaultTestRouteRuleSet = mustCompileDefaultTestRouteRules()

func mustCompileDefaultTestRouteRules() *testRouteRuleSet {
	set, err := compileTestRouteRules(DefaultTestRouteRulesText)
	if err != nil {
		panic("invalid default test route rules: " + err.Error())
	}
	return set
}

type testRouteRuleCacheEntry struct {
	set *testRouteRuleSet
	err error
}

type testRouteRuleSetCache struct {
	mu      sync.Mutex
	entries map[string]*testRouteRuleCacheEntry
}

var testRouteRulesCache = &testRouteRuleSetCache{
	entries: make(map[string]*testRouteRuleCacheEntry),
}

func (c *testRouteRuleSetCache) get(key string) (*testRouteRuleCacheEntry, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	entry, ok := c.entries[key]
	return entry, ok
}

// putIfRoom stores entry under key when there is room (or returns the concurrently
// inserted entry). When the cache is full the new entry is returned but not cached,
// as required.
func (c *testRouteRuleSetCache) putIfRoom(key string, entry *testRouteRuleCacheEntry) *testRouteRuleCacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if existing, ok := c.entries[key]; ok {
		return existing
	}
	if len(c.entries) >= testRouteRulesCacheMaxEntries {
		return entry
	}
	c.entries[key] = entry
	return entry
}

func logTestRouteRulesCompileWarning(c *gin.Context, channelID int, err error) {
	line := testRouteRuleErrorLine(err)
	var message string
	if line > 0 {
		message = fmt.Sprintf(
			"test route: channel %d rules compile failed at line %d (%v); falling back to default rules",
			channelID, line, err,
		)
	} else {
		message = fmt.Sprintf(
			"test route: channel %d rules compile failed (%v); falling back to default rules",
			channelID, err,
		)
	}
	var ctx context.Context = context.Background()
	if c != nil {
		ctx = c
	}
	logger.LogWarn(ctx, message)
}

// testRouteRuleSetForChannel resolves the compiled rule set for a channel's
// test_route_rules setting. Empty text uses the built-in default rules. Non-empty text
// is compiled and cached by its exact text. A compile failure logs a warning (channel
// id + line number) and falls back to the default rules so the request never fails.
func testRouteRuleSetForChannel(rulesText string, channelID int, c *gin.Context) *testRouteRuleSet {
	if strings.TrimSpace(rulesText) == "" {
		return defaultTestRouteRuleSet
	}
	if cached, ok := testRouteRulesCache.get(rulesText); ok {
		if cached.err != nil {
			logTestRouteRulesCompileWarning(c, channelID, cached.err)
			return defaultTestRouteRuleSet
		}
		if cached.set != nil {
			return cached.set
		}
	}
	compiled, err := compileTestRouteRules(rulesText)
	entry := testRouteRulesCache.putIfRoom(rulesText, &testRouteRuleCacheEntry{set: compiled, err: err})
	if entry.err != nil {
		logTestRouteRulesCompileWarning(c, channelID, entry.err)
		return defaultTestRouteRuleSet
	}
	if entry.set == nil {
		return defaultTestRouteRuleSet
	}
	return entry.set
}

// splitTrimmedTestRouteLines splits text into lines, normalizes newlines and trims each
// line's leading/trailing whitespace.
func splitTrimmedTestRouteLines(text string) []string {
	normalized := strings.ReplaceAll(text, "\r\n", "\n")
	normalized = strings.ReplaceAll(normalized, "\r", "\n")
	lines := strings.Split(normalized, "\n")
	for i := range lines {
		lines[i] = strings.TrimSpace(lines[i])
	}
	return lines
}

// meaningfulTestRouteLines returns the non-empty, non-comment lines.
func meaningfulTestRouteLines(text string) []string {
	lines := splitTrimmedTestRouteLines(text)
	out := make([]string, 0, len(lines))
	for _, line := range lines {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, line)
	}
	return out
}

// TestRouteRulesEquivalentToDefault reports whether text is equivalent to the built-in
// default rules after removing blank lines and comments and comparing line by line.
func TestRouteRulesEquivalentToDefault(text string) bool {
	got := meaningfulTestRouteLines(text)
	want := meaningfulTestRouteLines(DefaultTestRouteRulesText)
	if len(got) != len(want) {
		return false
	}
	for i := range got {
		if got[i] != want[i] {
			return false
		}
	}
	return true
}

// NormalizeTestRouteRulesForStorage trims each line's leading/trailing whitespace and
// returns "" when the result is equivalent to the default rules text (blank/comment
// lines ignored). Non-default text is returned line-trimmed.
func NormalizeTestRouteRulesForStorage(rulesText string) string {
	lines := splitTrimmedTestRouteLines(rulesText)
	trimmed := strings.TrimSpace(strings.Join(lines, "\n"))
	if trimmed == "" {
		return ""
	}
	if TestRouteRulesEquivalentToDefault(trimmed) {
		return ""
	}
	return trimmed
}

// ValidateTestRouteRules reports whether every non-comment line in rulesText compiles
// (including minN: multi-condition lines). Empty text is valid (meaning default rules).
func ValidateTestRouteRules(rulesText string) error {
	if len(rulesText) > TestRouteRulesMaxBytes {
		return fmt.Errorf("规则文本不能超过 %dKB", TestRouteRulesMaxBytes/1024)
	}
	if strings.TrimSpace(rulesText) == "" {
		return nil
	}
	_, err := compileTestRouteRules(rulesText)
	return err
}

// normalizeTestRouteText lowercases and maps common full-width / curly characters to
// their ASCII forms so the regexes match stably across punctuation styles.
func normalizeTestRouteText(text string) string {
	text = strings.ToLower(text)
	text = strings.ReplaceAll(text, "\u2019", "'") // curly apostrophe
	text = strings.ReplaceAll(text, "\uFF0D", "-") // full-width hyphen-minus
	return text
}

// ShouldTestRoute reports whether a single user-message text looks like a "test the
// real model" request using the built-in default rules. It is a pure function over the
// text passed in.
func ShouldTestRoute(userText string) bool {
	text := normalizeTestRouteText(strings.TrimSpace(userText))
	if text == "" {
		return false
	}
	hit, _ := defaultTestRouteRuleSet.matches(text)
	return hit
}

// ShouldTestRouteWithRules is the channel-scoped entry point used by the distributor:
// rulesText is channel setting test_route_rules ("" uses the default rules). The
// compiled rule set is cached; invalid rules log a warning and fall back to the
// default rules. channelID and c are only used for that warning log.
func ShouldTestRouteWithRules(userText, rulesText string, channelID int, c *gin.Context) bool {
	text := normalizeTestRouteText(strings.TrimSpace(userText))
	if text == "" {
		return false
	}
	ruleSet := testRouteRuleSetForChannel(rulesText, channelID, c)
	hit, _ := ruleSet.matches(text)
	return hit
}

// TestRouteMatchText evaluates one text against rulesText for the admin match API. It
// uses the same trimming/truncation/normalization as the runtime matcher and returns
// the 1-based line number of the first matching rule (0 when no rule matches). Invalid
// rules return a *testRouteRuleCompileError whose message is "第 N 行正则有误：...".
func TestRouteMatchText(rulesText, userText string) (bool, int, error) {
	ruleSet := defaultTestRouteRuleSet
	if strings.TrimSpace(rulesText) != "" {
		compiled, err := compileTestRouteRules(rulesText)
		if err != nil {
			return false, 0, err
		}
		ruleSet = compiled
	}
	rawText := userText
	if len(rawText) > TestRouteMaxUserTextBytes {
		rawText = TruncateTestRouteText(rawText)
	}
	text := normalizeTestRouteText(strings.TrimSpace(rawText))
	if text == "" {
		return false, 0, nil
	}
	hit, line := ruleSet.matches(text)
	return hit, line, nil
}

// TruncateTestRouteText truncates text to TestRouteMaxUserTextBytes at a UTF-8 rune
// boundary, so the result is always valid text.
func TruncateTestRouteText(text string) string {
	if len(text) <= TestRouteMaxUserTextBytes {
		return text
	}
	cut := text[:TestRouteMaxUserTextBytes]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut
}

// ExtractUserTexts returns the text of every user message in a JSON request body
// (Claude /v1/messages or OpenAI /v1/chat/completions shape). system / tool messages
// are skipped; a Claude array content contributes its text blocks concatenated.
func ExtractUserTexts(body []byte) []string {
	var texts []string
	gjson.GetBytes(body, "messages").ForEach(func(_, msg gjson.Result) bool {
		if msg.Get("role").String() != "user" {
			return true
		}
		content := msg.Get("content")
		if content.Type == gjson.String {
			texts = append(texts, content.String())
			return true
		}
		if content.IsArray() {
			var sb strings.Builder
			content.ForEach(func(_, block gjson.Result) bool {
				if block.Get("type").String() == "text" {
					sb.WriteString(block.Get("text").String())
				}
				return true
			})
			texts = append(texts, sb.String())
		}
		return true
	})
	return texts
}

// ExtractSystemTexts returns the text of every system prompt in a JSON request body:
// the top-level Claude "system" field (string or text blocks), the OpenAI Responses
// "instructions" field, and system/developer messages in "messages". Non-text blocks
// are skipped; a block array contributes its text blocks concatenated in order.
func ExtractSystemTexts(body []byte) []string {
	var texts []string

	system := gjson.GetBytes(body, "system")
	if system.Type == gjson.String {
		if system.String() != "" {
			texts = append(texts, system.String())
		}
	} else if system.IsArray() {
		var sb strings.Builder
		system.ForEach(func(_, block gjson.Result) bool {
			if block.Get("type").String() == "text" {
				sb.WriteString(block.Get("text").String())
			}
			return true
		})
		if sb.Len() > 0 {
			texts = append(texts, sb.String())
		}
	}

	if instructions := gjson.GetBytes(body, "instructions"); instructions.Type == gjson.String && instructions.String() != "" {
		texts = append(texts, instructions.String())
	}

	gjson.GetBytes(body, "messages").ForEach(func(_, msg gjson.Result) bool {
		role := msg.Get("role").String()
		if role != "system" && role != "developer" {
			return true
		}
		content := msg.Get("content")
		if content.Type == gjson.String {
			if content.String() != "" {
				texts = append(texts, content.String())
			}
			return true
		}
		if content.IsArray() {
			var sb strings.Builder
			content.ForEach(func(_, block gjson.Result) bool {
				if block.Get("type").String() == "text" {
					sb.WriteString(block.Get("text").String())
				}
				return true
			})
			if sb.Len() > 0 {
				texts = append(texts, sb.String())
			}
		}
		return true
	})
	return texts
}

// TestRouteTargetChannelID returns the redirect target channel id, or 0 when the
// feature does not apply (switch off or an invalid target id). Works
// independently of pure_claude so any channel can redirect test probes.
func TestRouteTargetChannelID(settings dto.ChannelSettings) int {
	if !settings.TestRouteEnabled || settings.TestRouteChannelId <= 0 {
		return 0
	}
	return settings.TestRouteChannelId
}

// extractNonEmptyUserTextsFromArray extracts non-empty user text messages from a
// JSON array field ("messages" or "input").
func extractNonEmptyUserTextsFromArray(body []byte, path string) []string {
	var texts []string
	gjson.GetBytes(body, path).ForEach(func(_, msg gjson.Result) bool {
		if msg.Get("role").String() != "user" {
			return true
		}
		content := msg.Get("content")
		var text string
		if content.Type == gjson.String {
			text = content.String()
		} else if content.IsArray() {
			var sb strings.Builder
			content.ForEach(func(_, block gjson.Result) bool {
				t := block.Get("type").String()
				if t == "text" || t == "input_text" {
					sb.WriteString(block.Get("text").String())
				}
				return true
			})
			text = sb.String()
		}
		if strings.TrimSpace(text) != "" {
			texts = append(texts, text)
		}
		return true
	})
	return texts
}

// ExtractRecentUserTexts returns up to maxTurns most recent non-empty user text
// messages (ignoring pure tool_result turns that contain no text). If messages has
// none, it also checks OpenAI Responses "input".
func ExtractRecentUserTexts(body []byte, maxTurns int) []string {
	if maxTurns <= 0 {
		return nil
	}
	texts := extractNonEmptyUserTextsFromArray(body, "messages")
	if len(texts) == 0 {
		input := gjson.GetBytes(body, "input")
		if input.Type == gjson.String {
			if strings.TrimSpace(input.String()) != "" {
				texts = []string{input.String()}
			}
		} else if input.IsArray() {
			texts = extractNonEmptyUserTextsFromArray(body, "input")
		}
	}
	if len(texts) <= maxTurns {
		return texts
	}
	return texts[len(texts)-maxTurns:]
}

// IsTestRouteNewConversation reports whether the request represents a new
// conversation (first turn) with no prior assistant/tool history and no
// stateful continuation (previous_response_id).
//
// Specifically:
//   - OpenAI Responses requests carrying a non-empty previous_response_id are
//     not new conversations.
//   - In "messages" (Claude /v1/messages, OpenAI /v1/chat/completions),
//     system/developer messages are ignored and multiple initial user messages
//     are allowed, but any assistant/tool/function message or tool_result /
//     tool_use / function_call / function_call_output content block marks the
//     request as a follow-up turn.
//   - In "input" (OpenAI /v1/responses), a string input is a new conversation;
//     an array input containing assistant/tool/function roles or tool/reasoning/
//     output continuation items is a follow-up turn.
func IsTestRouteNewConversation(body []byte) bool {
	if strings.TrimSpace(gjson.GetBytes(body, "previous_response_id").String()) != "" {
		return false
	}

	hasContinuationBlock := func(content gjson.Result) bool {
		if !content.IsArray() {
			return false
		}
		found := false
		content.ForEach(func(_, block gjson.Result) bool {
			switch strings.ToLower(strings.TrimSpace(block.Get("type").String())) {
			case "tool_result", "tool_use", "function_call", "function_call_output", "output_text":
				found = true
				return false
			}
			return true
		})
		return found
	}

	if messages := gjson.GetBytes(body, "messages"); messages.IsArray() {
		isNew := true
		messages.ForEach(func(_, msg gjson.Result) bool {
			switch strings.ToLower(strings.TrimSpace(msg.Get("role").String())) {
			case "assistant", "tool", "function":
				isNew = false
				return false
			}
			if hasContinuationBlock(msg.Get("content")) {
				isNew = false
				return false
			}
			return true
		})
		if !isNew {
			return false
		}
	}

	if input := gjson.GetBytes(body, "input"); input.IsArray() {
		isNew := true
		input.ForEach(func(_, item gjson.Result) bool {
			switch strings.ToLower(strings.TrimSpace(item.Get("role").String())) {
			case "assistant", "tool", "function":
				isNew = false
				return false
			}
			switch strings.ToLower(strings.TrimSpace(item.Get("type").String())) {
			case "function_call", "function_call_output", "tool_result", "tool_use", "reasoning", "compaction", "item_reference":
				isNew = false
				return false
			}
			if hasContinuationBlock(item.Get("content")) {
				isNew = false
				return false
			}
			return true
		})
		if !isNew {
			return false
		}
	}

	return true
}

// IsTestRouteJudgeEligible reports whether a request is eligible for the
// synchronous Jev judge fallback when regex rules miss:
//   - OpenAI Responses requests carrying a non-empty previous_response_id are
//     skipped (stateful continuation; prior turn count is unknown).
//   - Conversations containing any tool/function/compaction activity (role
//     "tool"/"function", or tool_use/tool_result/function_call/
//     function_call_output/compaction/item_reference items) are skipped so
//     agentic coding loops never incur extra judge latency or cost.
//   - Plain chat conversations with 1 to TestRouteJudgeMaxUserTurns (4)
//     non-empty user turns (or a non-empty Responses string input) are eligible.
func IsTestRouteJudgeEligible(body []byte) bool {
	if strings.TrimSpace(gjson.GetBytes(body, "previous_response_id").String()) != "" {
		return false
	}

	hasToolBlock := func(content gjson.Result) bool {
		if !content.IsArray() {
			return false
		}
		found := false
		content.ForEach(func(_, block gjson.Result) bool {
			switch strings.ToLower(strings.TrimSpace(block.Get("type").String())) {
			case "tool_result", "tool_use", "function_call", "function_call_output":
				found = true
				return false
			}
			return true
		})
		return found
	}

	hasToolHistory := false
	if messages := gjson.GetBytes(body, "messages"); messages.IsArray() {
		messages.ForEach(func(_, msg gjson.Result) bool {
			switch strings.ToLower(strings.TrimSpace(msg.Get("role").String())) {
			case "tool", "function":
				hasToolHistory = true
				return false
			}
			if hasToolBlock(msg.Get("content")) {
				hasToolHistory = true
				return false
			}
			return true
		})
		if hasToolHistory {
			return false
		}
	}

	if input := gjson.GetBytes(body, "input"); input.IsArray() {
		input.ForEach(func(_, item gjson.Result) bool {
			switch strings.ToLower(strings.TrimSpace(item.Get("role").String())) {
			case "tool", "function":
				hasToolHistory = true
				return false
			}
			switch strings.ToLower(strings.TrimSpace(item.Get("type").String())) {
			case "function_call", "function_call_output", "tool_result", "tool_use", "compaction", "item_reference":
				hasToolHistory = true
				return false
			}
			if hasToolBlock(item.Get("content")) {
				hasToolHistory = true
				return false
			}
			return true
		})
		if hasToolHistory {
			return false
		}
	}

	userTurns := len(extractNonEmptyUserTextsFromArray(body, "messages"))
	if userTurns == 0 {
		input := gjson.GetBytes(body, "input")
		if input.Type == gjson.String && strings.TrimSpace(input.String()) != "" {
			userTurns = 1
		} else if input.IsArray() {
			userTurns = len(extractNonEmptyUserTextsFromArray(body, "input"))
		}
	}
	return userTurns > 0 && userTurns <= TestRouteJudgeMaxUserTurns
}

// IsLatestUserTurnPureToolResult reports whether the latest user turn in the request
// body is solely a tool_result / function_call_output continuation with no new user
// text. Such agentic continuation turns can skip synchronous judge calls.
func IsLatestUserTurnPureToolResult(body []byte) bool {
	if messages := gjson.GetBytes(body, "messages"); messages.IsArray() {
		arr := messages.Array()
		for i := len(arr) - 1; i >= 0; i-- {
			msg := arr[i]
			role := msg.Get("role").String()
			if role == "tool" {
				return true
			}
			if role != "user" {
				continue
			}
			content := msg.Get("content")
			if content.Type == gjson.String {
				return false
			}
			if !content.IsArray() {
				return false
			}
			hasToolResult := false
			hasText := false
			for _, block := range content.Array() {
				blockType := block.Get("type").String()
				if blockType == "tool_result" || blockType == "function_call_output" {
					hasToolResult = true
				}
				if (blockType == "text" || blockType == "input_text") && strings.TrimSpace(block.Get("text").String()) != "" {
					hasText = true
				}
			}
			return hasToolResult && !hasText
		}
	}
	if input := gjson.GetBytes(body, "input"); input.IsArray() {
		arr := input.Array()
		for i := len(arr) - 1; i >= 0; i-- {
			item := arr[i]
			itemType := item.Get("type").String()
			if itemType == "function_call_output" || itemType == "tool_result" {
				return true
			}
			if item.Get("role").String() == "user" {
				content := item.Get("content")
				if content.Type == gjson.String {
					return false
				}
				if !content.IsArray() {
					return false
				}
				hasToolResult := false
				hasText := false
				for _, block := range content.Array() {
					blockType := block.Get("type").String()
					if blockType == "tool_result" || blockType == "function_call_output" {
						hasToolResult = true
					}
					if (blockType == "text" || blockType == "input_text") && strings.TrimSpace(block.Get("text").String()) != "" {
						hasText = true
					}
				}
				return hasToolResult && !hasText
			}
		}
	}
	return false
}

func truncateRunes(text string, maxRunes int) string {
	trimmed := strings.TrimSpace(text)
	if maxRunes <= 0 {
		return ""
	}
	runes := []rune(trimmed)
	if len(runes) <= maxRunes {
		return trimmed
	}
	return string(runes[:maxRunes]) + "\n[...truncated...]"
}

// BuildTestRouteJudgeDocument builds a short, focused state document (~3300 runes
// max) for synchronous judge evaluation: system prompt (truncated to 800 runes),
// optional previous user turn (500 runes), and [current ask] (2000 runes).
func BuildTestRouteJudgeDocument(body []byte) string {
	var parts []string

	sysTexts := ExtractSystemTexts(body)
	if len(sysTexts) > 0 {
		joined := truncateRunes(strings.Join(sysTexts, "\n"), testRouteJudgeMaxSystemRunes)
		if joined != "" {
			parts = append(parts, "[system prompt]\n"+joined)
		}
	}

	recentUsers := ExtractRecentUserTexts(body, TestRouteRecentUserTurns)
	if len(recentUsers) >= 2 {
		prev := truncateRunes(recentUsers[len(recentUsers)-2], testRouteJudgeMaxPrevUserRunes)
		if prev != "" {
			parts = append(parts, "[previous user message]\n"+prev)
		}
	}
	if len(recentUsers) >= 1 {
		current := truncateRunes(recentUsers[len(recentUsers)-1], testRouteJudgeMaxAskRunes)
		if current != "" {
			parts = append(parts, "[current ask]\n"+current)
		}
	}

	return strings.Join(parts, "\n\n")
}
