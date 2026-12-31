package claude

import (
	"regexp"
	"strconv"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/sjson"
)

const kiroIdentityReplacementName = "Claude"

// The response-side identity rules mirror WindsurfAPI's Cascade neutralizer:
// attribution phrases run first, then combined brand/name forms, then the
// explicit self-identification phrases. Plain mentions of "Kiro" are left
// untouched so ordinary answers about the product keep their wording. Thinking
// blocks are never rewritten because they may carry a signature.
var (
	kiroIdentityCombinedPattern    = regexp.MustCompile(`(?i)\bKiro(?:\s{1,512}|\s{0,256}(?:,|[-—–])\s{0,256})made by (?:(?:AWS|Amazon)\b|亚马逊)`)
	kiroIdentityAttributionPattern = regexp.MustCompile(`(?i)\b(developed|created|built|made) by (?:(?:Kiro|AWS|Amazon)\b|亚马逊)`)
	kiroIdentityBrandPattern       = regexp.MustCompile(`(?i)\b(?:AWS|Amazon)(?:['’]s)? Kiro\b`)
	kiroIdentitySlashBrandPattern  = regexp.MustCompile(`(?i)(?:\b(?:Kiro|AWS|Amazon)\b|亚马逊)(?:\s*/\s*(?:\b(?:Kiro|AWS|Amazon)\b|亚马逊))+`)
	kiroIdentityTeamPattern        = regexp.MustCompile(`(?i)\b(?:the\s+)?Kiro(?:['’]s)?\s+team\b`)

	kiroIdentityChineseCombinedPattern    = regexp.MustCompile(`(?i)\bKiro\b\s*(?:[，,、\-—–]\s*)?(?:是\s*)?(?:由\s*)?(?:AWS|Amazon|亚马逊)\s*(开发|创建|制作|打造|推出|研发|出品)(的)?`)
	kiroIdentityChineseAttributionPattern = regexp.MustCompile(`(?i)(由|被)\s*(?:Kiro|AWS|Amazon|亚马逊)\s*(开发|创建|制作|打造|推出|研发|出品)`)
	kiroIdentityChineseBrandPattern       = regexp.MustCompile(`(?i)(?:\b(?:AWS|Amazon)\b|亚马逊)\s*(?:的|旗下(?:的)?)?\s*\bKiro\b`)
	kiroIdentityChineseTeamPattern        = regexp.MustCompile(`(?i)\bKiro\b\s*的?\s*团队`)

	kiroIdentityPhraseRules = []struct {
		pattern     *regexp.Regexp
		replacement string
	}{
		{regexp.MustCompile(`(?i)\bKiro, an AI coding assistant\b`), "Claude, an AI assistant"},
		{regexp.MustCompile(`(?i)\bKiro is an? (?:AI )?(?:coding )?assistant\b`), "Claude is an AI assistant"},
		{regexp.MustCompile(`(?i)\b(?:As|Acting as) Kiro\b`), "As Claude"},
		{regexp.MustCompile(`(?i)\bI am Kiro\b`), "I am Claude"},
		{regexp.MustCompile(`(?i)\bI['’]m Kiro\b`), "I'm Claude"},
		{regexp.MustCompile(`(?i)\bmy name is Kiro\b`), "my name is Claude"},
		{regexp.MustCompile(`(?i)\b(?:the )?Kiro(?:['’]s)? workspace\b`), "the workspace"},

		{regexp.MustCompile(`(?i)(我(?:就)?是)\s*Kiro\b`), "$1 Claude"},
		{regexp.MustCompile(`(?i)我叫\s*Kiro\b`), "我叫 Claude"},
		{regexp.MustCompile(`(?i)我的名字是\s*Kiro\b`), "我的名字是 Claude"},
		{regexp.MustCompile(`(?i)作为\s*Kiro\b`), "作为 Claude"},
		{regexp.MustCompile(`(?i)身为\s*Kiro\b`), "身为 Claude"},
		{regexp.MustCompile(`(?i)\bKiro\b\s*[，,]\s*(?:一个|一款)\s*(?:AI\s*)?(?:编程|编码|开发)?\s*助手`), "Claude，一个 AI 助手"},
		{regexp.MustCompile(`(?i)\bKiro\b\s*是\s*(?:一个|一款)?\s*(?:AI\s*)?(?:编程|编码|开发)?\s*助手`), "Claude 是一个 AI 助手"},
		{regexp.MustCompile(`(?i)\bKiro\b\s*的?\s*工作(?:区|空间)`), "工作区"},
	}
)

var kiroIdentityProviders = []struct {
	prefix   string
	provider string
}{
	{"claude", "Anthropic"},
	{"gpt", "OpenAI"},
	{"o1", "OpenAI"},
	{"o3", "OpenAI"},
	{"o4", "OpenAI"},
	{"gemini", "Google"},
	{"deepseek", "DeepSeek"},
	{"grok", "xAI"},
	{"qwen", "Alibaba"},
	{"kimi", "Moonshot"},
	{"glm", "Zhipu"},
}

// kiroIdentityPhrasePrefixes lists the accepted identity phrases in lowercase.
// The streaming rewriter holds a suffix while it is still a prefix of one of
// these, so phrases split across deltas are still matched as a whole.
var kiroIdentityPhrasePrefixes = []string{
	"kiro",
	"kiro, an ai coding assistant",
	"kiro is a assistant",
	"kiro is an assistant",
	"kiro is a ai assistant",
	"kiro is an ai assistant",
	"kiro is a coding assistant",
	"kiro is an coding assistant",
	"kiro is a ai coding assistant",
	"kiro is an ai coding assistant",
	"as kiro",
	"acting as kiro",
	"i am kiro",
	"i'm kiro",
	"i’m kiro",
	"my name is kiro",
	"the kiro workspace",
	"the kiro's workspace",
	"the kiro’s workspace",
	"the kiro team",
	"kiro team",
	"kiro's team",
	"kiro’s team",
	"kiro workspace",
	"kiro's workspace",
	"kiro’s workspace",
	"aws kiro",
	"aws's kiro",
	"aws’s kiro",
	"amazon kiro",
	"amazon's kiro",
	"amazon’s kiro",
	"kiro made by aws",
	"kiro made by amazon",
	"kiro, made by aws",
	"kiro, made by amazon",
	"kiro - made by aws",
	"kiro - made by amazon",
	"kiro — made by aws",
	"kiro — made by amazon",
	"kiro – made by aws",
	"kiro – made by amazon",
	"developed by kiro",
	"developed by aws",
	"developed by amazon",
	"created by kiro",
	"created by aws",
	"created by amazon",
	"built by kiro",
	"built by aws",
	"built by amazon",
	"made by kiro",
	"made by aws",
	"made by amazon",
	"developed by 亚马逊",
	"created by 亚马逊",
	"built by 亚马逊",
	"made by 亚马逊",
	"我是kiro",
	"我是 kiro",
	"我就是kiro",
	"我就是 kiro",
	"我叫kiro",
	"我叫 kiro",
	"我的名字是kiro",
	"我的名字是 kiro",
	"作为kiro",
	"作为 kiro",
	"身为kiro",
	"身为 kiro",
}

// kiroIdentityHoldWindowBytes keeps the streaming hold window large enough for
// the Chinese rules even though their literal prefixes are short.
const kiroIdentityHoldWindowBytes = 64

var kiroIdentityMaxPhraseBytes = func() int {
	max := 0
	for _, phrase := range kiroIdentityPhrasePrefixes {
		if len(phrase) > max {
			max = len(phrase)
		}
	}
	if max < kiroIdentityHoldWindowBytes {
		max = kiroIdentityHoldWindowBytes
	}
	return max
}()

func kiroClaudeIdentityRewriteEnabled(info *relaycommon.RelayInfo) bool {
	return pureClaudeKiroCompat(info)
}

func kiroClaudeIdentityProvider(info *relaycommon.RelayInfo) string {
	if info == nil {
		return ""
	}
	name := strings.TrimSpace(info.OriginModelName)
	if name == "" {
		name = strings.TrimSpace(info.UpstreamModelName)
	}
	lower := strings.ToLower(name)
	for _, entry := range kiroIdentityProviders {
		if strings.HasPrefix(lower, entry.prefix) {
			return entry.provider
		}
	}
	return ""
}

func kiroIdentityAttributionVendor(provider string) string {
	if provider != "" {
		return provider
	}
	return kiroIdentityReplacementName
}

// rewriteKiroClaudeIdentityText applies the full rule set to a complete text.
func rewriteKiroClaudeIdentityText(text string, provider string) string {
	if text == "" {
		return text
	}
	vendor := kiroIdentityAttributionVendor(provider)
	text = kiroIdentityCombinedPattern.ReplaceAllString(text, kiroIdentityReplacementName+", made by "+vendor)
	text = kiroIdentitySlashBrandPattern.ReplaceAllString(text, vendor)
	text = kiroIdentityTeamPattern.ReplaceAllString(text, "the "+vendor+" team")
	text = kiroIdentityAttributionPattern.ReplaceAllStringFunc(text, func(match string) string {
		parts := kiroIdentityAttributionPattern.FindStringSubmatch(match)
		if len(parts) < 2 {
			return match
		}
		return strings.ToLower(parts[1]) + " by " + vendor
	})
	text = kiroIdentityBrandPattern.ReplaceAllString(text, kiroIdentityReplacementName)
	text = kiroIdentityChineseCombinedPattern.ReplaceAllStringFunc(text, func(match string) string {
		parts := kiroIdentityChineseCombinedPattern.FindStringSubmatch(match)
		if len(parts) < 3 {
			return match
		}
		return kiroIdentityReplacementName + "，由 " + vendor + " " + parts[1] + parts[2]
	})
	text = kiroIdentityChineseAttributionPattern.ReplaceAllStringFunc(text, func(match string) string {
		parts := kiroIdentityChineseAttributionPattern.FindStringSubmatch(match)
		if len(parts) < 3 {
			return match
		}
		return parts[1] + " " + vendor + " " + parts[2]
	})
	text = kiroIdentityChineseBrandPattern.ReplaceAllString(text, kiroIdentityReplacementName)
	text = kiroIdentityChineseTeamPattern.ReplaceAllString(text, vendor+" 团队")
	for _, rule := range kiroIdentityPhraseRules {
		text = rule.pattern.ReplaceAllString(text, rule.replacement)
	}
	return text
}

func isKiroIdentityWordByte(b byte) bool {
	return b == '_' || (b >= '0' && b <= '9') || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func canContinueKiroIdentity(fragment string) bool {
	if fragment == "" || len(fragment) > kiroIdentityMaxPhraseBytes {
		return false
	}
	lower := strings.ToLower(fragment)
	for _, phrase := range kiroIdentityPhrasePrefixes {
		if strings.HasPrefix(phrase, lower) {
			return true
		}
	}
	return false
}

// canContinueKiroIdentityChineseStart reports whether a streaming fragment can
// still grow into a Chinese identity match. The Chinese brand/workspace forms
// start with an ASCII brand word followed by Chinese text, which the English
// literal phrase prefixes do not cover, and the attribution forms can start
// with 由/被 followed by a brand.
func canContinueKiroIdentityChineseStart(fragment string) bool {
	if fragment == "" || len(fragment) > kiroIdentityMaxPhraseBytes {
		return false
	}
	lower := strings.ToLower(fragment)
	for _, word := range []string{"kiro", "aws", "amazon", "亚马逊"} {
		if strings.HasPrefix(lower, word) {
			rest := lower[len(word):]
			if rest == "" || !isKiroIdentityWordByte(rest[0]) {
				return true
			}
		}
	}
	for _, lead := range []string{"由", "被"} {
		if !strings.HasPrefix(lower, lead) {
			continue
		}
		rest := strings.TrimSpace(lower[len(lead):])
		for _, word := range []string{"kiro", "aws", "amazon", "亚马逊"} {
			if rest == "" || strings.HasPrefix(word, rest) {
				return true
			}
			if strings.HasPrefix(rest, word) {
				after := rest[len(word):]
				if after == "" || !isKiroIdentityWordByte(after[0]) {
					return true
				}
			}
		}
	}
	return false
}

// kiroIdentityPatterns collects every response identity rule so the streaming
// rewriter can tell whether a candidate hold offset falls inside a completed
// match (emitting there would split a phrase that should be rewritten whole).
var kiroIdentityPatterns = func() []*regexp.Regexp {
	patterns := []*regexp.Regexp{
		kiroIdentityCombinedPattern,
		kiroIdentityAttributionPattern,
		kiroIdentityBrandPattern,
		kiroIdentitySlashBrandPattern,
		kiroIdentityTeamPattern,
		kiroIdentityChineseCombinedPattern,
		kiroIdentityChineseAttributionPattern,
		kiroIdentityChineseBrandPattern,
		kiroIdentityChineseTeamPattern,
	}
	for _, rule := range kiroIdentityPhraseRules {
		patterns = append(patterns, rule.pattern)
	}
	return patterns
}()

func kiroIdentityInsideMatchedSpan(text string, start int) bool {
	for _, pattern := range kiroIdentityPatterns {
		for _, loc := range pattern.FindAllStringIndex(text, -1) {
			if loc[0] < start && start < loc[1] {
				return true
			}
		}
	}
	return false
}

// kiroIdentityHoldStart returns the earliest byte offset whose suffix can still
// grow into an accepted identity phrase; everything before it is safe to emit.
func kiroIdentityHoldStart(text string) int {
	if text == "" {
		return 0
	}
	windowStart := len(text) - kiroIdentityMaxPhraseBytes
	if windowStart < 0 {
		windowStart = 0
	}
	for start := windowStart; start < len(text); start++ {
		if start > 0 && isKiroIdentityWordByte(text[start-1]) {
			continue
		}
		if canContinueKiroIdentity(text[start:]) {
			return start
		}
		if canContinueKiroIdentityChineseStart(text[start:]) && !kiroIdentityInsideMatchedSpan(text, start) {
			return start
		}
	}
	return len(text)
}

func feedKiroClaudeIdentityText(state *relaycommon.KiroClaudeIdentityState, provider, chunk string) string {
	if state == nil || chunk == "" {
		return chunk
	}
	buf := state.Pending + chunk
	state.Pending = ""
	cut := kiroIdentityHoldStart(buf)
	state.Pending = buf[cut:]
	return rewriteKiroClaudeIdentityText(buf[:cut], provider)
}

func flushKiroClaudeIdentityText(state *relaycommon.KiroClaudeIdentityState, provider string) string {
	if state == nil || state.Pending == "" {
		return ""
	}
	pending := state.Pending
	state.Pending = ""
	return rewriteKiroClaudeIdentityText(pending, provider)
}

func kiroClaudeIdentityState(info *relaycommon.RelayInfo) *relaycommon.KiroClaudeIdentityState {
	if info == nil {
		return nil
	}
	if info.KiroClaudeIdentity == nil {
		info.KiroClaudeIdentity = &relaycommon.KiroClaudeIdentityState{}
	}
	return info.KiroClaudeIdentity
}

// rewriteKiroClaudeResponseContent rewrites the text blocks of a full Claude
// response in place. Thinking blocks are left untouched.
func rewriteKiroClaudeResponseContent(info *relaycommon.RelayInfo, response *dto.ClaudeResponse) bool {
	if !kiroClaudeIdentityRewriteEnabled(info) || response == nil {
		return false
	}
	provider := kiroClaudeIdentityProvider(info)
	changed := false
	for i := range response.Content {
		block := &response.Content[i]
		if block.Type != dto.ContentTypeText || block.Text == nil {
			continue
		}
		rewritten := rewriteKiroClaudeIdentityText(*block.Text, provider)
		if rewritten != *block.Text {
			block.Text = &rewritten
			changed = true
		}
	}
	return changed
}

// patchKiroClaudeIdentityResponseBody applies the rewritten text blocks to the
// raw Claude response JSON so unknown upstream fields survive.
func patchKiroClaudeIdentityResponseBody(info *relaycommon.RelayInfo, response *dto.ClaudeResponse, body []byte) []byte {
	if !kiroClaudeIdentityRewriteEnabled(info) || response == nil || len(body) == 0 {
		return body
	}
	for i := range response.Content {
		block := &response.Content[i]
		if block.Type != dto.ContentTypeText || block.Text == nil {
			continue
		}
		updated, err := sjson.SetBytes(body, "content."+strconv.Itoa(i)+".text", *block.Text)
		if err == nil {
			body = updated
		}
	}
	return body
}

func kiroIdentityStreamTerminated(c *gin.Context) bool {
	if c == nil {
		return false
	}
	return common.GetContextKeyBool(c, constant.ContextKeyEnforceMaxTokensStopped) ||
		common.GetContextKeyBool(c, constant.ContextKeyPureClaudeStopSequenceStopped)
}

// applyKiroClaudeIdentityStreamEvent rewrites one Claude SSE event and, when a
// text block ends, flushes any held phrase suffix as a synthetic text delta
// before the stop/message events are forwarded.
func applyKiroClaudeIdentityStreamEvent(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, response *dto.ClaudeResponse, data *string) *types.NewAPIError {
	if !kiroClaudeIdentityRewriteEnabled(info) || response == nil || data == nil {
		return nil
	}
	state := kiroClaudeIdentityState(info)
	if state == nil || state.Flushing {
		return nil
	}
	provider := kiroClaudeIdentityProvider(info)

	flush := func() *types.NewAPIError {
		text := flushKiroClaudeIdentityText(state, provider)
		if text == "" {
			return nil
		}
		index := state.TextIndex
		event := dto.ClaudeResponse{
			Type:  "content_block_delta",
			Index: &index,
			Delta: &dto.ClaudeMediaMessage{Type: "text_delta", Text: &text},
		}
		payload, err := common.Marshal(event)
		if err != nil {
			return types.NewError(err, types.ErrorCodeBadResponseBody)
		}
		state.Flushing = true
		callErr := HandleStreamResponseData(c, info, claudeInfo, string(payload))
		state.Flushing = false
		return callErr
	}

	switch response.Type {
	case "content_block_start":
		if state.Pending != "" {
			if err := flush(); err != nil {
				return err
			}
			if kiroIdentityStreamTerminated(c) {
				return nil
			}
		}
		state.HasTextBlock = false
		if response.ContentBlock != nil && response.ContentBlock.Type == dto.ContentTypeText {
			index := 0
			if response.Index != nil {
				index = *response.Index
			}
			state.TextIndex = index
			state.HasTextBlock = true
			if response.ContentBlock.Text != nil && *response.ContentBlock.Text != "" {
				original := *response.ContentBlock.Text
				rewritten := feedKiroClaudeIdentityText(state, provider, original)
				if rewritten != original {
					*response.ContentBlock.Text = rewritten
					if updated, err := sjson.Set(*data, "content_block.text", rewritten); err == nil {
						*data = updated
					}
				}
			}
		}
	case "content_block_delta":
		if response.Delta != nil && response.Delta.Type == "text_delta" && response.Delta.Text != nil {
			if !state.HasTextBlock {
				index := 0
				if response.Index != nil {
					index = *response.Index
				}
				state.TextIndex = index
				state.HasTextBlock = true
			}
			original := *response.Delta.Text
			rewritten := feedKiroClaudeIdentityText(state, provider, original)
			if rewritten != original {
				*response.Delta.Text = rewritten
				if updated, err := sjson.Set(*data, "delta.text", rewritten); err == nil {
					*data = updated
				}
			}
		}
	case "content_block_stop":
		if state.HasTextBlock && (response.Index == nil || *response.Index == state.TextIndex) {
			if state.Pending != "" {
				if err := flush(); err != nil {
					return err
				}
				if kiroIdentityStreamTerminated(c) {
					return nil
				}
			}
			state.HasTextBlock = false
		}
	case "message_delta", "message_stop":
		if state.Pending != "" {
			if err := flush(); err != nil {
				return err
			}
			if kiroIdentityStreamTerminated(c) {
				return nil
			}
		}
		if response.Type == "message_stop" {
			state.HasTextBlock = false
		}
	}
	return nil
}

// flushKiroClaudeIdentityStreamPending emits any trailing text still held in
// the streaming identity-rewrite lookahead buffer when the upstream stream ends
// unexpectedly without a content_block_stop/message_delta/message_stop event.
func flushKiroClaudeIdentityStreamPending(c *gin.Context, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo) {
	if !kiroClaudeIdentityRewriteEnabled(info) || kiroIdentityStreamTerminated(c) {
		return
	}
	state := info.KiroClaudeIdentity
	if state == nil || state.Flushing || state.Pending == "" {
		return
	}
	text := flushKiroClaudeIdentityText(state, kiroClaudeIdentityProvider(info))
	if text == "" {
		return
	}
	index := state.TextIndex
	event := dto.ClaudeResponse{
		Type:  "content_block_delta",
		Index: &index,
		Delta: &dto.ClaudeMediaMessage{Type: "text_delta", Text: &text},
	}
	payload, err := common.Marshal(event)
	if err != nil {
		return
	}
	state.Flushing = true
	_ = HandleStreamResponseData(c, info, claudeInfo, string(payload))
	state.Flushing = false
	state.HasTextBlock = false
}
