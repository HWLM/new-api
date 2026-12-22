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
	kiroIdentityCombinedPattern    = regexp.MustCompile(`(?i)\bKiro(?:\s{1,512}|\s{0,256}(?:,|[-—–])\s{0,256})made by (?:AWS|Amazon)\b`)
	kiroIdentityAttributionPattern = regexp.MustCompile(`(?i)\b(developed|created|built|made) by (?:Kiro|AWS|Amazon)\b`)
	kiroIdentityBrandPattern       = regexp.MustCompile(`(?i)\b(?:AWS|Amazon)(?:['’]s)? Kiro\b`)
	kiroIdentityPhraseRules        = []struct {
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
}

var kiroIdentityMaxPhraseBytes = func() int {
	max := 0
	for _, phrase := range kiroIdentityPhrasePrefixes {
		if len(phrase) > max {
			max = len(phrase)
		}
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
	text = kiroIdentityAttributionPattern.ReplaceAllStringFunc(text, func(match string) string {
		parts := kiroIdentityAttributionPattern.FindStringSubmatch(match)
		if len(parts) < 2 {
			return match
		}
		return strings.ToLower(parts[1]) + " by " + vendor
	})
	text = kiroIdentityBrandPattern.ReplaceAllString(text, kiroIdentityReplacementName)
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
