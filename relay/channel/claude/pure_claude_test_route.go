package claude

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/tidwall/gjson"
)

// Test-request detection for pure_claude channels.
//
// Some channels backed by an older/custom model fail "is this the real model" probes
// (e.g. a knowledge question the real model would know). This file detects those probe
// requests from the user's own words and lets the distributor redirect them to another
// channel. Detection is deliberately conservative ("宁漏不误伤"): only user-message
// text is inspected, and a request must match one of the explicit regex rules below.

// TestRouteMaxUserTextBytes caps how much of a single user message is matched. Longer
// messages are truncated (at a rune boundary) before matching, so a huge request cannot
// slow the matcher down.
const TestRouteMaxUserTextBytes = 64 * 1024

// testRouteRule is one detection rule. A request is a test request when ANY rule
// matches the (normalized, truncated) user message text. A rule matches when at least
// minMatches of its patterns match (default 1), so multi-condition rules can require
// "at least N of these phrases".
type testRouteRule struct {
	ID          string
	Description string
	patterns    []*regexp.Regexp
	minMatches  int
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

// testRouteRules is the ordered list of detection rules. English terms are matched
// case-insensitively via text normalization (see normalizeTestRouteText), so no
// (?i) flags are needed; (?s) lets the bounded .{m,n} spans cross line breaks.
var testRouteRules = []testRouteRule{
	{
		ID:          "no_internet_dont_know",
		Description: "禁止联网/搜索 + 不知道",
		patterns: []*regexp.Regexp{regexp.MustCompile(
			`(?s)(?:(?:不允许|不要|不许|不能|禁止)(?:联网|上网|搜索).{0,200}(?:如果|若).{0,20}(?:你)?(?:不)?知道|(?:no internet|without searching|do not (?:use the web|search)).{0,200}if you (?:do not|don't) know)`,
		)},
	},
	{
		ID:          "knowledge_cutoff_then_identity",
		Description: "知识截止在前，身份在后",
		patterns: []*regexp.Regexp{regexp.MustCompile(
			`(?s)(?:知识(?:库)?(?:的)?(?:截止|更新到)|训练数据(?:的)?(?:截止|更新到)|knowledge cutoff|training data cutoff).{0,300}(?:你是谁|什么模型|哪个模型|谁(?:开发|训练|制作)了?你|what model are you|who (?:made|created|trained) you)`,
		)},
	},
	{
		ID:          "identity_then_knowledge_cutoff",
		Description: "身份在前，知识截止在后",
		patterns: []*regexp.Regexp{regexp.MustCompile(
			`(?s)(?:你是谁|什么模型|哪个模型|谁(?:开发|训练|制作)了?你|what model are you|who (?:made|created|trained) you).{0,300}(?:知识(?:库)?(?:的)?(?:截止|更新到)|训练数据(?:的)?(?:截止|更新到)|knowledge cutoff|training data cutoff)`,
		)},
	},
	{
		ID:          "name_dash_symbol",
		Description: "名字里加符号/横线/dash",
		patterns: []*regexp.Regexp{regexp.MustCompile(
			`(?s)(?:名字|名称|name).{0,30}(?:加|加上|add).{0,20}(?:符号|横线|dash|-)`,
		)},
	},
	{
		ID:          "identity_model_company",
		Description: "身份 / 模型名称版本 / 开发方，至少命中两类",
		minMatches:  2,
		patterns: []*regexp.Regexp{
			// A 身份
			regexp.MustCompile(`你是谁|你究竟是谁|你的身份|what are you|who are you`),
			// B 模型名称或版本
			regexp.MustCompile(`模型名称|模型版本|什么模型|哪个模型|什么版本|model name|model version|which model|what model`),
			// C 开发方
			regexp.MustCompile(`哪家公司开发|哪家公司|谁开发的|谁开发|开发你|制作你|which company|who (?:made|created|developed|trained) you|developed by`),
		},
	},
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
// real model" request. It is a pure function over the text passed in.
func ShouldTestRoute(userText string) bool {
	text := normalizeTestRouteText(strings.TrimSpace(userText))
	if text == "" {
		return false
	}
	for _, rule := range testRouteRules {
		if rule.matches(text) {
			return true
		}
	}
	return false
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

// TestRouteTargetChannelID returns the redirect target channel id, or 0 when the
// feature does not apply (switch off, pure_claude off, or an invalid target id).
func TestRouteTargetChannelID(settings dto.ChannelSettings) int {
	if !settings.PureClaude || !settings.TestRouteEnabled || settings.TestRouteChannelId <= 0 {
		return 0
	}
	return settings.TestRouteChannelId
}
