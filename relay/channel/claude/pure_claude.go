package claude

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/ledongthuc/pdf"
	"github.com/pdfcpu/pdfcpu/pkg/api"
	"github.com/pdfcpu/pdfcpu/pkg/pdfcpu/model"
)

const (
	// pureClaudeMinMaxTokens is the max_tokens floor applied to requests that
	// WILL enable extended thinking on a channel with the pure_claude switch on:
	// the upstream charges its internal reasoning against the caller's max_tokens,
	// so a small budget truncates the visible answer mid-sentence. Requests
	// without thinking (or with thinking disabled) pass max_tokens through
	// untouched — their whole budget is visible output, and probes such as
	// max_tokens=1 must stay small.
	pureClaudeMinMaxTokens = 512
	// pureClaudeDocumentTextLimit bounds how much extracted PDF text may replace
	// a document block, so one attachment cannot blow up the context window.
	pureClaudeDocumentTextLimit = 200000
	// pureClaudeOpus55ModelMarker identifies the Opus 5.5 family, which only
	// accepts adaptive thinking upstream.
	pureClaudeOpus55ModelMarker = "opus-5-5"
	// pureClaudeAdaptiveThinkingRequiredFmt mirrors the upstream 400 message
	// for a budget-based thinking request on Opus 5.5.
	pureClaudeAdaptiveThinkingRequiredFmt = "%s requires adaptive thinking; omit thinking or use thinking.type=adaptive and output_config.effort"
)

// pureClaudeRequestModelName returns the model the upstream request targets.
func pureClaudeRequestModelName(request *dto.ClaudeRequest, info *relaycommon.RelayInfo) string {
	if request != nil && request.Model != "" {
		return request.Model
	}
	if info != nil {
		if name := info.GetUpstreamModelName(); name != "" {
			return name
		}
		return info.GetOriginModelName()
	}
	return ""
}

func pureClaudeIsOpus55Model(model string) bool {
	return strings.Contains(strings.ToLower(model), pureClaudeOpus55ModelMarker)
}

// rejectPureClaudeOpus55EnabledThinking mirrors the upstream 400 for Opus 5.5:
// budget-based thinking ("enabled") is rejected; adaptive or omitted is allowed.
func rejectPureClaudeOpus55EnabledThinking(model string, request *dto.ClaudeRequest) *types.NewAPIError {
	if request == nil || request.Thinking == nil || request.Thinking.Type != "enabled" || !pureClaudeIsOpus55Model(model) {
		return nil
	}
	return types.WithClaudeError(types.ClaudeError{
		Type:    "invalid_request_error",
		Message: fmt.Sprintf(pureClaudeAdaptiveThinkingRequiredFmt, model),
	}, http.StatusBadRequest,
		types.ErrOptionWithSkipRetry(),
		types.ErrOptionWithLocalError(),
		types.ErrOptionWithRequestIdInBody(),
	)
}

// applyPureClaudeDefaultThinking enables adaptive thinking for models whose
// thinking policy requires thinking (AlwaysAdaptive or BetweenToolsOnly, such
// as Opus 5.5, Sonnet 5.5, Opus/Sonnet 5.6, Fable 5+, Mythos 5+) when the
// caller did not specify thinking, so upstream returns a thinking block and
// its signature. An explicit "disabled" stays off (or is rejected by validation).
func applyPureClaudeDefaultThinking(model string, request *dto.ClaudeRequest) {
	if request == nil || request.Thinking != nil {
		return
	}
	policy := resolvePureClaudeModelProfile(model).thinkingPolicy
	if policy != pureClaudeThinkingPolicyAlwaysAdaptive && policy != pureClaudeThinkingPolicyBetweenToolsOnly {
		return
	}
	request.Thinking = &dto.Thinking{Type: "adaptive"}
}

// pureClaudeKiroCompat reports whether the Kiro compatibility extras are enabled
// for this channel: PureClaude handling on and its Kiro compatibility switch on.
func pureClaudeKiroCompat(info *relaycommon.RelayInfo) bool {
	if info == nil || info.ChannelMeta == nil {
		return false
	}
	return info.ChannelSetting.PureClaude && info.ChannelSetting.PureClaudeKiroCompat
}

// ApplyPureClaudeTransforms rewrites an Anthropic-native request into the shape
// the Kiro-backed upstream actually accepts. It only ever touches the request;
// responses, including thinking signatures, are passed through untouched.
// kiroCompat enables the extras gated by pure_claude_kiro_compat (forced
// tool_choice rewrite).
func ApplyPureClaudeTransforms(request *dto.ClaudeRequest, kiroCompat bool) {
	if request == nil {
		return
	}
	applyPureClaudeMaxTokens(request)
	applyPureClaudeThinking(request)
	if kiroCompat {
		applyPureClaudeToolChoice(request)
	}
	applyPureClaudeDocuments(request)
}

func applyPureClaudeMaxTokens(request *dto.ClaudeRequest) {
	// 下限只在「请求会启用思考」时应用：思考会占用 max_tokens 预算，太小会截断
	// 可见正文。没传 thinking 或 thinking=disabled 的请求预算全给正文，原样透传
	// （探测/测试类 max_tokens=1 的请求不应被放大）。
	if !pureClaudeWillThink(request) {
		return
	}
	floor := uint(pureClaudeMinMaxTokens)
	if request.MaxTokens != nil && *request.MaxTokens < floor {
		request.MaxTokens = &floor
	}
	if request.MaxTokensToSample != nil && *request.MaxTokensToSample < floor {
		request.MaxTokensToSample = &floor
	}
}

// pureClaudeWillThink reports whether the request will enable extended thinking
// upstream. It reads the ORIGINAL thinking before applyPureClaudeThinking rewrites
// enabled → adaptive, so the max_tokens floor decision is stable regardless of
// transform order.
func pureClaudeWillThink(request *dto.ClaudeRequest) bool {
	if request == nil || request.Thinking == nil {
		return false
	}
	return request.Thinking.Type == "enabled" || request.Thinking.Type == "adaptive"
}

// applyPureClaudeThinking translates Anthropic's budget-based thinking switch
// into the adaptive form the upstream understands. Depth travels as
// output_config.effort, so an explicit output_config from the caller always wins.
func applyPureClaudeThinking(request *dto.ClaudeRequest) {
	thinking := request.Thinking
	if thinking == nil {
		return
	}
	switch thinking.Type {
	case "enabled":
		budget := 0
		if thinking.BudgetTokens != nil {
			budget = *thinking.BudgetTokens
		}
		request.Thinking = &dto.Thinking{Type: "adaptive", Display: "summarized"}
		if len(request.OutputConfig) == 0 {
			outputConfig, err := common.Marshal(map[string]string{"effort": pureClaudeEffortForBudget(budget)})
			if err == nil {
				request.OutputConfig = outputConfig
			}
		}
	case "adaptive":
		if thinking.Display == "" {
			thinking.Display = "summarized"
		}
	}
}

func pureClaudeEffortForBudget(budget int) string {
	switch {
	case budget <= 0:
		return "medium"
	case budget <= 1024:
		return "low"
	case budget <= 4096:
		return "medium"
	case budget <= 8192:
		return "high"
	default:
		return "xhigh"
	}
}

// applyPureClaudeToolChoice rewrites the two forced tool_choice modes the
// Kiro-backed upstream rejects ("tool" and "any") into "auto" plus a system
// instruction that asks for the same call. "auto", "none" and absent choices
// pass through untouched.
func applyPureClaudeToolChoice(request *dto.ClaudeRequest) {
	if request == nil || request.ToolChoice == nil {
		return
	}
	choice, ok := request.ToolChoice.(map[string]any)
	if !ok {
		return
	}
	kind, _ := choice["type"].(string)
	if kind != "tool" && kind != "any" {
		return
	}
	auto := map[string]any{"type": "auto"}
	if disableParallel, exists := choice["disable_parallel_tool_use"]; exists {
		auto["disable_parallel_tool_use"] = disableParallel
	}
	request.ToolChoice = auto
	if kind == "tool" {
		name, _ := choice["name"].(string)
		if name != "" {
			appendPureClaudeSystemText(request, "You must respond by calling the tool \""+name+"\". Do not answer with plain text.")
			return
		}
		kind = "any"
	}
	if kind == "any" {
		appendPureClaudeSystemText(request, "You must respond by calling one of the available tools. Do not answer with plain text.")
	}
}

// applyPureClaudeDocuments flattens base64 PDF document blocks into text blocks
// in place. The upstream hangs on document blocks, but a text-layer PDF carries
// the same content once extracted. A document whose text cannot be extracted is
// left byte-for-byte as the caller sent it: a scan is not worth an empty block.
func applyPureClaudeDocuments(request *dto.ClaudeRequest) {
	for index := range request.Messages {
		blocks, ok := request.Messages[index].Content.([]any)
		if !ok {
			continue
		}
		rewritten := false
		for blockIndex, block := range blocks {
			blockMap, ok := block.(map[string]any)
			if !ok || blockMap["type"] != "document" {
				continue
			}
			text, ok := pureClaudeDocumentText(blockMap)
			if !ok {
				continue
			}
			blocks[blockIndex] = map[string]any{"type": "text", "text": text}
			rewritten = true
		}
		if rewritten {
			request.Messages[index].Content = blocks
		}
	}
}

// pureClaudeDocumentText renders one document block as "<document>…</document>"
// text. It reports false for anything it cannot extract cleanly.
func pureClaudeDocumentText(block map[string]any) (string, bool) {
	source, ok := block["source"].(map[string]any)
	if !ok {
		return "", false
	}
	if source["type"] != "base64" || source["media_type"] != "application/pdf" {
		return "", false
	}
	encoded, ok := source["data"].(string)
	if !ok || encoded == "" {
		return "", false
	}
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return "", false
	}
	text := pureClaudePDFText(raw)
	if text == "" {
		return "", false
	}
	if len(text) > pureClaudeDocumentTextLimit {
		text = text[:pureClaudeDocumentTextLimit] + "\n…[truncated]"
	}
	return "<document>\n" + text + "\n</document>", true
}

// pureClaudePDFText extracts the text layer of a PDF. Real-world attachments
// often carry a damaged cross-reference table, which the plain text extractor
// rejects outright, so the document is first read and rewritten by pdfcpu in
// relaxed mode to rebuild its structure.
func pureClaudePDFText(raw []byte) (text string) {
	defer func() {
		if recover() != nil {
			text = ""
		}
	}()
	repaired, err := pureClaudeRepairPDF(raw)
	if err != nil {
		return ""
	}
	reader, err := pdf.NewReader(bytes.NewReader(repaired), int64(len(repaired)))
	if err != nil {
		return ""
	}
	var builder strings.Builder
	for pageNumber := 1; pageNumber <= reader.NumPage(); pageNumber++ {
		page := reader.Page(pageNumber)
		if page.V.IsNull() {
			continue
		}
		pageText, err := page.GetPlainText(nil)
		if err != nil {
			continue
		}
		builder.WriteString(pageText)
		builder.WriteString("\n")
	}
	return strings.TrimSpace(builder.String())
}

func pureClaudeRepairPDF(raw []byte) ([]byte, error) {
	configuration := model.NewDefaultConfiguration()
	configuration.ValidationMode = model.ValidationRelaxed
	ctx := context.Background()
	pdfContext, err := api.ReadContext(ctx, bytes.NewReader(raw), configuration)
	if err != nil {
		return nil, err
	}
	var buffer bytes.Buffer
	if err := api.Write(ctx, pdfContext, &buffer, configuration); err != nil {
		return nil, err
	}
	return buffer.Bytes(), nil
}
