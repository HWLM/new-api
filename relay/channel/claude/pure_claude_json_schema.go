package claude

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"math"
	"net/http"
	"reflect"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relay/helper"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/sjson"
)

const (
	// pureClaudeJSONSchemaMaxBufferBytes caps the in-memory buffering of an upstream
	// stream when the structured-output fallback is active. Output beyond this is
	// treated as invalid rather than allowed to grow without bound.
	pureClaudeJSONSchemaMaxBufferBytes = 8 << 20 // 8 MiB

	// pureClaudeJSONSchemaInstruction is appended to the system prompt (as a text
	// block) as a fallback when the request already carries its own tools.
	pureClaudeJSONSchemaInstruction = "You must respond with a single JSON object that strictly conforms to the following JSON Schema. Output only the JSON object: no Markdown code fences, no explanation, and no text before or after it.\n\nJSON Schema:\n%s"

	// pureClaudeJSONSchemaToolName is the fixed internal tool name used to ask the
	// model for a structured result. The channel (Kiro) proved far more reliable at
	// emitting schema-conforming JSON through a tool call than through a prompt,
	// so this is the primary path.
	pureClaudeJSONSchemaToolName = "submit_result"

	// pureClaudeJSONSchemaToolInstruction asks the model to call the injected tool.
	// Kiro rejects forced tool_choice, so tool_choice stays "auto" and this system
	// instruction carries the request instead.
	pureClaudeJSONSchemaToolInstruction = "You must call the submit_result tool with the final structured result conforming to the required JSON Schema. Do not answer with plain text."

	// pureClaudeJSONSchemaToolDescription is the tool description sent upstream.
	pureClaudeJSONSchemaToolDescription = "Submit the final structured result, conforming to the required JSON Schema."

	// pureClaudeJSONSchemaInvalidMessage is the fixed, Chinese error message returned
	// to the caller when the upstream output does not conform. It never contains the
	// upstream text, which is logged separately.
	pureClaudeJSONSchemaInvalidMessage = "上游返回的内容不符合要求的 JSON Schema"
)

// pureClaudeJSONSchemaFormat mirrors output_config.format for structured output.
type pureClaudeJSONSchemaFormat struct {
	Type   string         `json:"type"`
	Schema map[string]any `json:"schema"`
}

// pureClaudeExtractJSONSchema reports whether the caller asked for structured output
// (output_config.format.type == "json_schema" with a non-empty schema), returning the
// schema when it did.
func pureClaudeExtractJSONSchema(outputConfig json.RawMessage) (map[string]any, bool) {
	if len(outputConfig) == 0 {
		return nil, false
	}
	var cfg struct {
		Format pureClaudeJSONSchemaFormat `json:"format"`
	}
	if err := json.Unmarshal(outputConfig, &cfg); err != nil {
		return nil, false
	}
	if cfg.Format.Type != "json_schema" || len(cfg.Format.Schema) == 0 {
		return nil, false
	}
	return cfg.Format.Schema, true
}

// pureClaudeJSONSchemaInstructionText renders the schema instruction that asks the
// model for a bare JSON object.
func pureClaudeJSONSchemaInstructionText(schema map[string]any) string {
	schemaJSON, err := json.Marshal(schema)
	if err != nil {
		return ""
	}
	return fmt.Sprintf(pureClaudeJSONSchemaInstruction, string(schemaJSON))
}

// appendPureClaudeSystemText appends a text block to the system prompt, or creates a
// system prompt when none exists.
func appendPureClaudeSystemText(request *dto.ClaudeRequest, text string) {
	block := dto.ClaudeMediaMessage{Type: dto.ContentTypeText}
	block.SetText(text)
	if request.System == nil {
		request.System = []dto.ClaudeMediaMessage{block}
		return
	}
	if request.IsStringSystem() {
		existing := request.GetStringSystem()
		if existing == "" {
			request.System = []dto.ClaudeMediaMessage{block}
		} else {
			request.System = []dto.ClaudeMediaMessage{
				{Type: dto.ContentTypeText, Text: &existing},
				block,
			}
		}
		return
	}
	request.System = append(request.ParseSystem(), block)
}

// pureClaudeHasTools reports whether the request already carries tools, in which case
// the fallback must not inject its own forced tool (it would block the caller's tools).
func pureClaudeHasTools(request *dto.ClaudeRequest) bool {
	return request != nil && len(request.GetTools()) > 0
}

// applyPureClaudeJSONSchema rewrites the request for the structured-output fallback.
// It keeps output_config untouched and asks the model for a schema-conforming JSON
// result: by default it injects a tool whose input_schema is the caller's schema;
// with kiroCompat it also adds a system instruction to call it and keeps
// tool_choice "auto" (Kiro rejects forced tool_choice); without kiroCompat it
// forces the injected tool as before. When the request already has tools it falls
// back to a system prompt instruction. It stashes the schema in the gin context so
// the response phase can validate and reshape the output. It returns true when the
// fallback triggered.
func applyPureClaudeJSONSchema(c *gin.Context, request *dto.ClaudeRequest, kiroCompat bool) bool {
	if request == nil {
		return false
	}
	schema, ok := pureClaudeExtractJSONSchema(request.OutputConfig)
	if !ok {
		return false
	}
	if pureClaudeHasTools(request) {
		// Existing tools: forcing our injected tool would prevent the model from
		// calling the caller's own tools, so fall back to the prompt approach.
		instruction := pureClaudeJSONSchemaInstructionText(schema)
		if instruction == "" {
			return false
		}
		appendPureClaudeSystemText(request, instruction)
	} else {
		request.AddTool(dto.Tool{
			Name:        pureClaudeJSONSchemaToolName,
			Description: pureClaudeJSONSchemaToolDescription,
			InputSchema: schema,
		})
		if kiroCompat {
			request.ToolChoice = map[string]any{"type": "auto"}
			appendPureClaudeSystemText(request, pureClaudeJSONSchemaToolInstruction)
		} else {
			request.ToolChoice = map[string]any{"type": "tool", "name": pureClaudeJSONSchemaToolName}
		}
	}
	common.SetContextKey(c, constant.ContextKeyPureClaudeJSONSchema, schema)
	return true
}

// pureClaudeJSONSchemaFromContext returns the schema stored by the request phase,
// reporting whether the structured-output fallback is active for this request.
func pureClaudeJSONSchemaFromContext(c *gin.Context) (map[string]any, bool) {
	if c == nil {
		return nil, false
	}
	schema, ok := common.GetContextKeyType[map[string]any](c, constant.ContextKeyPureClaudeJSONSchema)
	if !ok || len(schema) == 0 {
		return nil, false
	}
	return schema, true
}

// stripMarkdownCodeFence removes a single leading/trailing ``` or ```json fence.
func stripMarkdownCodeFence(text string) string {
	trimmed := strings.TrimSpace(text)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "```json") {
		trimmed = strings.TrimSpace(trimmed[len("```json"):])
	} else if strings.HasPrefix(lower, "```") {
		trimmed = strings.TrimSpace(trimmed[len("```"):])
	}
	if strings.HasSuffix(strings.ToLower(trimmed), "```") {
		trimmed = strings.TrimSpace(trimmed[:len(trimmed)-len("```")])
	}
	return trimmed
}

// extractCompactJSON pulls the JSON out of the model text and returns it as compact
// JSON (whitespace removed, key order preserved) plus the parsed value.
func extractCompactJSON(text string) (string, any, bool) {
	raw, ok := extractJSONRaw(strings.TrimSpace(text))
	if !ok {
		return "", nil, false
	}
	var buf bytes.Buffer
	if err := json.Compact(&buf, []byte(raw)); err != nil {
		return "", nil, false
	}
	compact := buf.String()
	var value any
	if err := json.Unmarshal([]byte(compact), &value); err != nil {
		return "", nil, false
	}
	return compact, value, true
}

// extractJSONRaw returns the raw JSON text: whole text first, then with fences
// stripped, then the span from the first '{' to the last '}'.
func extractJSONRaw(text string) (string, bool) {
	if text == "" {
		return "", false
	}
	if parseJSONText(text) {
		return text, true
	}
	stripped := stripMarkdownCodeFence(text)
	if parseJSONText(stripped) {
		return stripped, true
	}
	start := strings.Index(stripped, "{")
	end := strings.LastIndex(stripped, "}")
	if start >= 0 && end > start {
		candidate := stripped[start : end+1]
		if parseJSONText(candidate) {
			return candidate, true
		}
	}
	return "", false
}

func parseJSONText(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	var v any
	return json.Unmarshal([]byte(trimmed), &v) == nil
}

// validateJSONAgainstSchema implements a basic JSON Schema validator: type, required,
// properties (recursive), items (recursive), and enum. Unsupported keywords ($ref,
// format, min/max, oneOf/anyOf/allOf, pattern, additionalProperties) are ignored, so
// validation is permissive rather than rejective.
func validateJSONAgainstSchema(v any, schema map[string]any) error {
	if schema == nil {
		return nil
	}
	return validateJSONValue(v, schema, "")
}

func validateJSONValue(v any, schema map[string]any, path string) error {
	if enum, ok := schema["enum"].([]any); ok {
		if !jsonValueInEnum(v, enum) {
			return fmt.Errorf("%s not in enum", pathLabel(path))
		}
	}
	if schemaType, ok := schema["type"]; ok {
		if err := checkJSONType(v, schemaType); err != nil {
			return fmt.Errorf("%s %w", pathLabel(path), err)
		}
	}
	switch typed := v.(type) {
	case map[string]any:
		return validateJSONObject(typed, schema, path)
	case []any:
		return validateJSONArray(typed, schema, path)
	}
	return nil
}

func validateJSONObject(obj map[string]any, schema map[string]any, path string) error {
	if required, ok := schema["required"].([]any); ok {
		for _, req := range required {
			key, ok := req.(string)
			if !ok {
				continue
			}
			if _, present := obj[key]; !present {
				return fmt.Errorf("%s missing required field %q", pathLabel(path), key)
			}
		}
	}
	props, hasProps := schema["properties"].(map[string]any)
	if hasProps {
		for key, sub := range props {
			childSchema, ok := sub.(map[string]any)
			if !ok {
				continue
			}
			childValue, present := obj[key]
			if !present {
				continue
			}
			if err := validateJSONValue(childValue, childSchema, joinPath(path, key)); err != nil {
				return err
			}
		}
	}
	// additionalProperties: false rejects any field not declared in properties.
	// Unset or true (or a schema) keeps the permissive behaviour.
	if rejectExtra, ok := schema["additionalProperties"].(bool); ok && !rejectExtra {
		for key := range obj {
			if _, declared := props[key]; !declared {
				return fmt.Errorf("%s unexpected field %q", pathLabel(path), key)
			}
		}
	}
	return nil
}

func validateJSONArray(arr []any, schema map[string]any, path string) error {
	if itemSchema, ok := schema["items"].(map[string]any); ok {
		for i, item := range arr {
			if err := validateJSONValue(item, itemSchema, fmt.Sprintf("%s[%d]", path, i)); err != nil {
				return err
			}
		}
	}
	return nil
}

func checkJSONType(v any, schemaType any) error {
	allowed := schemaTypes(schemaType)
	if len(allowed) == 0 {
		return nil
	}
	for _, t := range allowed {
		if jsonValueMatchesType(v, t) {
			return nil
		}
	}
	return fmt.Errorf("value %s does not match type %s", jsonPreview(v), strings.Join(allowed, "|"))
}

func schemaTypes(schemaType any) []string {
	switch t := schemaType.(type) {
	case string:
		return []string{t}
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

func jsonValueMatchesType(v any, t string) bool {
	switch t {
	case "object":
		_, ok := v.(map[string]any)
		return ok
	case "array":
		_, ok := v.([]any)
		return ok
	case "string":
		_, ok := v.(string)
		return ok
	case "number":
		_, ok := v.(float64)
		return ok
	case "integer":
		f, ok := v.(float64)
		return ok && f == math.Trunc(f)
	case "boolean":
		_, ok := v.(bool)
		return ok
	case "null":
		return v == nil
	default:
		// Unknown type keyword: permissive.
		return true
	}
}

func jsonValueInEnum(v any, enum []any) bool {
	for _, item := range enum {
		if reflect.DeepEqual(v, item) {
			return true
		}
	}
	return false
}

func jsonPreview(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return fmt.Sprintf("%v", v)
	}
	s := string(b)
	if len(s) > 80 {
		s = s[:80] + "…"
	}
	return s
}

func pathLabel(path string) string {
	if path == "" {
		return "value"
	}
	return path
}

func joinPath(path, key string) string {
	if path == "" {
		return key
	}
	return path + "." + key
}

// pureClaudeJSONSchemaInvalid logs the raw upstream text and failure reason, then
// returns a 502 Anthropic-style error. The fixed message never exposes upstream text;
// billing is not charged because the controller refunds on error.
func pureClaudeJSONSchemaInvalid(c *gin.Context, reason, upstreamText string) *types.NewAPIError {
	logger.LogError(c, fmt.Sprintf("pure_claude json_schema fallback failed: %s; upstream text: %s", reason, upstreamText))
	return types.WithClaudeError(types.ClaudeError{
		Type:    "api_error",
		Message: pureClaudeJSONSchemaInvalidMessage,
	}, http.StatusBadGateway, types.ErrOptionWithSkipRetry(), types.ErrOptionWithLocalError())
}

// pureClaudeRewriteClaudeResponseForSchema replaces the response content with a single
// text block carrying the compact JSON, and normalizes the stop reason to end_turn.
func pureClaudeRewriteClaudeResponseForSchema(claudeResponse *dto.ClaudeResponse, compactJSON string) {
	claudeResponse.Content = []dto.ClaudeMediaMessage{{
		Type: dto.ContentTypeText,
		Text: &compactJSON,
	}}
	claudeResponse.StopReason = "end_turn"
}

// pureClaudeAddJSONSchemaNullFields adds container/stop_details/diagnostics=null to a
// marshaled Claude response, matching the reference upstream that supports structured
// output.
func pureClaudeAddJSONSchemaNullFields(data []byte) ([]byte, error) {
	str := string(data)
	var err error
	if str, err = sjson.SetRaw(str, "container", "null"); err != nil {
		return data, err
	}
	if str, err = sjson.SetRaw(str, "stop_details", "null"); err != nil {
		return data, err
	}
	if str, err = sjson.SetRaw(str, "diagnostics", "null"); err != nil {
		return data, err
	}
	return []byte(str), nil
}

// pureClaudeAddMessageStartFields fills the message object inside a message_start
// event to mirror the non-stream message shape: content=[], stop_reason=null,
// stop_sequence=null, plus the three null fields (container/stop_details/diagnostics).
func pureClaudeAddMessageStartFields(data []byte) ([]byte, error) {
	str := string(data)
	var err error
	if str, err = sjson.SetRaw(str, "message.content", "[]"); err != nil {
		return data, err
	}
	if str, err = sjson.SetRaw(str, "message.stop_reason", "null"); err != nil {
		return data, err
	}
	if str, err = sjson.SetRaw(str, "message.stop_sequence", "null"); err != nil {
		return data, err
	}
	if str, err = sjson.SetRaw(str, "message.container", "null"); err != nil {
		return data, err
	}
	if str, err = sjson.SetRaw(str, "message.stop_details", "null"); err != nil {
		return data, err
	}
	if str, err = sjson.SetRaw(str, "message.diagnostics", "null"); err != nil {
		return data, err
	}
	return []byte(str), nil
}

// pureClaudeCollectText concatenates the text blocks of a full response (thinking
// blocks are skipped: they are not part of the validated output).
func pureClaudeCollectText(claudeResponse *dto.ClaudeResponse) string {
	var builder strings.Builder
	for _, block := range claudeResponse.Content {
		if block.Type == dto.ContentTypeText && block.Text != nil {
			builder.WriteString(*block.Text)
		}
	}
	return builder.String()
}

// pureClaudeFindToolUseInput returns the input of the injected tool_use block, if the
// response called it.
func pureClaudeFindToolUseInput(claudeResponse *dto.ClaudeResponse) (any, bool) {
	if claudeResponse == nil {
		return nil, false
	}
	for _, block := range claudeResponse.Content {
		if block.Type == "tool_use" && block.Name == pureClaudeJSONSchemaToolName {
			return block.Input, true
		}
	}
	return nil, false
}

// compactJSONValue marshals a parsed JSON value into compact JSON.
func compactJSONValue(v any) (string, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// pureClaudeEnforceJSONSchemaNonStream validates a full (non-streaming) Claude
// response against the schema stored in context, then reshapes it. It prefers the
// injected tool_use input and falls back to extracting JSON from text blocks. It
// returns true when it rewrote the response, and an error when the output is invalid.
func pureClaudeEnforceJSONSchemaNonStream(c *gin.Context, claudeResponse *dto.ClaudeResponse) (bool, *types.NewAPIError) {
	schema, ok := pureClaudeJSONSchemaFromContext(c)
	if !ok || claudeResponse == nil {
		return false, nil
	}

	// Preferred path: the injected tool_use block.
	if input, found := pureClaudeFindToolUseInput(claudeResponse); found {
		compact, err := compactJSONValue(input)
		if err != nil {
			return false, pureClaudeJSONSchemaInvalid(c, "tool_use input is not valid JSON: "+err.Error(), "")
		}
		if err := validateJSONAgainstSchema(input, schema); err != nil {
			return false, pureClaudeJSONSchemaInvalid(c, err.Error(), compact)
		}
		pureClaudeRewriteClaudeResponseForSchema(claudeResponse, compact)
		return true, nil
	}

	// Fallback: extract JSON from text blocks.
	text := pureClaudeCollectText(claudeResponse)
	compact, value, ok := extractCompactJSON(text)
	if !ok {
		return false, pureClaudeJSONSchemaInvalid(c, "no JSON object found in response", text)
	}
	if err := validateJSONAgainstSchema(value, schema); err != nil {
		return false, pureClaudeJSONSchemaInvalid(c, err.Error(), text)
	}
	pureClaudeRewriteClaudeResponseForSchema(claudeResponse, compact)
	return true, nil
}

// pureClaudeStreamReduction is the collapsed, format-independent view of a buffered
// Claude stream, ready for validation and canonical replay.
type pureClaudeStreamReduction struct {
	id              string
	model           string
	text            string
	toolUseName     string
	toolInput       string
	inputTokens         int
	outputTokens        int
	outputTokensDetails *dto.ClaudeOutputTokensDetails
	cacheRead           int
	cacheCreation   int
	cacheCreation5m int
	cacheCreation1h int
	thinking        []claudeEmitEvent
	// enrichedUsage is set when the Kiro-compatible cache simulator filled the
	// usage; replay uses it instead of the upstream's sparse numbers.
	enrichedUsage *dto.ClaudeUsage
}

// claudeEmitEvent is one replayed SSE event: the parsed response (for its type) and
// the raw data string to forward.
type claudeEmitEvent struct {
	resp dto.ClaudeResponse
	data string
}

// reduceClaudeStream parses buffered SSE events into a single reduction. Unparseable
// events are skipped; the text and the (first) tool_use input are accumulated.
func reduceClaudeStream(events []string) *pureClaudeStreamReduction {
	r := &pureClaudeStreamReduction{}
	pendingThinking := false
	for _, data := range events {
		var ev dto.ClaudeResponse
		if err := common.UnmarshalJsonStr(data, &ev); err != nil {
			continue
		}
		switch ev.Type {
		case "message_start":
			if ev.Message != nil {
				r.id = ev.Message.Id
				r.model = ev.Message.Model
				if ev.Message.Usage != nil {
					r.inputTokens = ev.Message.Usage.InputTokens
					r.cacheRead = ev.Message.Usage.CacheReadInputTokens
					r.cacheCreation = ev.Message.Usage.CacheCreationInputTokens
					r.cacheCreation5m = ev.Message.Usage.GetCacheCreation5mTokens()
					r.cacheCreation1h = ev.Message.Usage.GetCacheCreation1hTokens()
				}
			}
		case "content_block_start":
			if ev.ContentBlock == nil {
				continue
			}
			switch ev.ContentBlock.Type {
			case dto.ContentTypeText:
				pendingThinking = false
			case "thinking":
				pendingThinking = true
				r.thinking = append(r.thinking, claudeEmitEvent{resp: ev, data: data})
			case "tool_use":
				pendingThinking = false
				if r.toolUseName == "" {
					r.toolUseName = ev.ContentBlock.Name
					// Some upstreams put the whole input inline in the start block.
					if ev.ContentBlock.Input != nil {
						if b, err := json.Marshal(ev.ContentBlock.Input); err == nil && string(b) != "{}" && string(b) != "null" {
							r.toolInput = string(b)
						}
					}
				}
			default:
				pendingThinking = false
			}
		case "content_block_delta":
			if ev.Delta == nil {
				continue
			}
			switch ev.Delta.Type {
			case "text_delta":
				if ev.Delta.Text != nil {
					r.text += *ev.Delta.Text
				}
			case "input_json_delta":
				if ev.Delta.PartialJson != nil {
					r.toolInput += *ev.Delta.PartialJson
				}
			default:
				// thinking_delta / signature_delta and other non-text deltas.
				r.thinking = append(r.thinking, claudeEmitEvent{resp: ev, data: data})
			}
		case "content_block_stop":
			if pendingThinking {
				r.thinking = append(r.thinking, claudeEmitEvent{resp: ev, data: data})
			}
			pendingThinking = false
		case "message_delta":
			if ev.Usage != nil {
				if ev.Usage.OutputTokens > 0 {
					r.outputTokens = ev.Usage.OutputTokens
				}
				if ev.Usage.OutputTokensDetails != nil {
					details := *ev.Usage.OutputTokensDetails
					r.outputTokensDetails = &details
				}
			}
		}
	}
	return r
}

// bufferClaudeSSEEvents reads SSE data payloads from the upstream body into memory,
// bounded by maxBytes. It reports an error when the limit is exceeded.
func bufferClaudeSSEEvents(resp *http.Response, maxBytes int) ([]string, error) {
	if resp == nil || resp.Body == nil {
		return nil, nil
	}
	scanner := bufio.NewScanner(resp.Body)
	scanner.Buffer(make([]byte, 64<<10), 128<<20)
	var events []string
	total := 0
	for scanner.Scan() {
		line := scanner.Text()
		if len(line) < 6 {
			continue
		}
		if line[:5] != "data:" && line[:6] != "[DONE]" {
			continue
		}
		data := line[5:]
		data = strings.TrimSpace(data)
		if data == "" {
			continue
		}
		if strings.HasPrefix(data, "[DONE]") {
			break
		}
		total += len(data)
		if total > maxBytes {
			return nil, fmt.Errorf("stream exceeds %d bytes buffering limit", maxBytes)
		}
		events = append(events, data)
	}
	if err := scanner.Err(); err != nil && err != io.EOF {
		return nil, err
	}
	return events, nil
}

// populateClaudeInfoForJSONSchemaStream fills the billing usage from the reduced
// stream, so HandleStreamFinalResponse skips fallback estimation.
func populateClaudeInfoForJSONSchemaStream(info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo, r *pureClaudeStreamReduction) {
	if r.id != "" {
		claudeInfo.ResponseId = r.id
	}
	if r.model != "" {
		claudeInfo.Model = r.model
		info.UpstreamModelName = r.model
	}
	if claudeInfo.Usage == nil {
		claudeInfo.Usage = &dto.Usage{}
	}
	claudeInfo.Usage.PromptTokens = r.inputTokens
	claudeInfo.Usage.PromptTokensDetails.CachedTokens = r.cacheRead
	claudeInfo.Usage.PromptTokensDetails.CachedCreationTokens = r.cacheCreation
	claudeInfo.Usage.ClaudeCacheCreation5mTokens = r.cacheCreation5m
	claudeInfo.Usage.ClaudeCacheCreation1hTokens = r.cacheCreation1h
	if r.outputTokens > 0 {
		claudeInfo.Usage.CompletionTokens = r.outputTokens
	} else {
		claudeInfo.Usage.CompletionTokens = service.EstimateTokenByModel(info.GetUpstreamModelName(), r.text)
	}
	claudeInfo.Usage.TotalTokens = claudeInfo.Usage.PromptTokens + claudeInfo.Usage.CompletionTokens
	claudeInfo.Usage.UsageSemantic = "anthropic"
	// Build the billing usage here so settlement records the actual output tokens;
	// HandleStreamFinalResponse only rebuilds BillingUsage when it is nil, and its
	// rebuild path does not carry output tokens.
	claudeInfo.Usage.BillingUsage = pureClaudeBillingUsageFromSemantic(claudeInfo.Usage)
	claudeInfo.Done = true
}

// pureClaudeBillingUsageFromSemantic builds a Claude billing usage from the semantic
// usage, mirroring claudeBillingUsageFromSemanticUsage so the output token count is
// preserved.
func pureClaudeBillingUsageFromSemantic(usage *dto.Usage) *dto.BillingUsage {
	if usage == nil {
		return nil
	}
	claudeUsage := &dto.ClaudeUsage{
		InputTokens:              usage.PromptTokens,
		CacheCreationInputTokens: usage.PromptTokensDetails.CachedCreationTokens,
		CacheReadInputTokens:     usage.PromptTokensDetails.CachedTokens,
		OutputTokens:             usage.CompletionTokens,
	}
	if usage.ClaudeCacheCreation5mTokens > 0 || usage.ClaudeCacheCreation1hTokens > 0 {
		claudeUsage.CacheCreation = &dto.ClaudeCacheCreationUsage{
			Ephemeral5mInputTokens: usage.ClaudeCacheCreation5mTokens,
			Ephemeral1hInputTokens: usage.ClaudeCacheCreation1hTokens,
		}
	}
	return dto.NewClaudeMessagesBillingUsage(claudeUsage)
}

// pureClaudeStreamWithJSONSchema buffers the whole upstream stream, validates the
// final result against the schema, then either replays a canonical stream (pass) or
// returns a 502 error (fail). It writes nothing to the client until validation
// completes. Structured output disables enforce-max-tokens truncation: a truncated
// JSON would be invalid, so this path never truncates.
func pureClaudeStreamWithJSONSchema(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo, claudeInfo *ClaudeResponseInfo) *types.NewAPIError {
	schema, ok := pureClaudeJSONSchemaFromContext(c)
	if !ok {
		return nil
	}
	defer service.CloseResponseBodyGracefully(resp)

	events, bufferErr := bufferClaudeSSEEvents(resp, pureClaudeJSONSchemaMaxBufferBytes)
	if bufferErr != nil {
		return pureClaudeJSONSchemaInvalid(c, bufferErr.Error(), "")
	}

	reduced := reduceClaudeStream(events)
	captureClaudeSignaturesFromStreamReduction(info, reduced)

	var compact string
	if reduced.toolUseName == pureClaudeJSONSchemaToolName && reduced.toolInput != "" {
		var value any
		if err := json.Unmarshal([]byte(reduced.toolInput), &value); err != nil {
			return pureClaudeJSONSchemaInvalid(c, "tool_use input is not valid JSON: "+err.Error(), reduced.toolInput)
		}
		compactJSON, err := compactJSONValue(value)
		if err != nil {
			return pureClaudeJSONSchemaInvalid(c, "tool_use input is not valid JSON: "+err.Error(), reduced.toolInput)
		}
		if err := validateJSONAgainstSchema(value, schema); err != nil {
			return pureClaudeJSONSchemaInvalid(c, err.Error(), compactJSON)
		}
		compact = compactJSON
	} else {
		var value any
		var ok bool
		compact, value, ok = extractCompactJSON(reduced.text)
		if !ok {
			return pureClaudeJSONSchemaInvalid(c, "no JSON object found in response", reduced.text)
		}
		if err := validateJSONAgainstSchema(value, schema); err != nil {
			return pureClaudeJSONSchemaInvalid(c, err.Error(), reduced.text)
		}
	}

	applyKiroClaudeCacheToStreamReduction(info, reduced)
	applyClaudeDBSignatureToStreamReduction(c, info, reduced)
	populateClaudeInfoForJSONSchemaStream(info, claudeInfo, reduced)

	detectPureClaudeIdentityOverride(c, info, pureClaudeIdentityStructuredStreamText(reduced, compact), reduced.model)

	if err := replayCanonicalClaudeStream(c, info, reduced, compact); err != nil {
		return err
	}
	return nil
}

// replayCanonicalClaudeStream writes the canonical event sequence: message_start
// (with the three null fields), preserved thinking blocks, the merged JSON text block,
// message_delta, and message_stop. It writes headers only once and here.
func replayCanonicalClaudeStream(c *gin.Context, info *relaycommon.RelayInfo, r *pureClaudeStreamReduction, compactJSON string) *types.NewAPIError {
	helper.SetEventStreamHeaders(c)

	emit := func(ev claudeEmitEvent) *types.NewAPIError {
		data := ev.data
		if data == "" {
			b, err := common.Marshal(ev.resp)
			if err != nil {
				return types.NewError(err, types.ErrorCodeBadResponseBody)
			}
			data = string(b)
		}
		if info.RelayFormat == types.RelayFormatClaude {
			data = SanitizeClaudeStreamEventData(c, info, data)
			data = stripPureClaudePrivateUsageFields(info, data)
			helper.ClaudeChunkData(c, ev.resp, data)
			return nil
		}
		oai := StreamResponseClaude2OpenAI(&ev.resp)
		if oai == nil {
			return nil
		}
		if err := helper.ObjectData(c, oai); err != nil {
			logger.LogError(c, "send_stream_response_failed: "+err.Error())
		}
		return nil
	}

	// message_start
	msg := &dto.ClaudeMediaMessage{
		Id:    r.id,
		Type:  "message",
		Role:  "assistant",
		Model: r.model,
	}
	if r.enrichedUsage != nil {
		usage := &dto.ClaudeUsage{
			InputTokens:              r.enrichedUsage.InputTokens,
			CacheReadInputTokens:     r.enrichedUsage.CacheReadInputTokens,
			CacheCreationInputTokens: r.enrichedUsage.CacheCreationInputTokens,
			ServiceTier:              r.enrichedUsage.ServiceTier,
			InferenceGeo:             r.enrichedUsage.InferenceGeo,
			Speed:                    r.enrichedUsage.Speed,
		}
		if r.enrichedUsage.CacheCreation != nil {
			cacheCreation := *r.enrichedUsage.CacheCreation
			usage.CacheCreation = &cacheCreation
		}
		msg.Usage = usage
	} else if r.inputTokens > 0 || r.cacheRead > 0 || r.cacheCreation > 0 || r.cacheCreation5m > 0 || r.cacheCreation1h > 0 {
		usage := &dto.ClaudeUsage{
			InputTokens:              r.inputTokens,
			CacheReadInputTokens:     r.cacheRead,
			CacheCreationInputTokens: r.cacheCreation,
		}
		if r.cacheCreation5m > 0 || r.cacheCreation1h > 0 {
			usage.CacheCreation = &dto.ClaudeCacheCreationUsage{
				Ephemeral5mInputTokens: r.cacheCreation5m,
				Ephemeral1hInputTokens: r.cacheCreation1h,
			}
		}
		msg.Usage = usage
	}
	startResp := dto.ClaudeResponse{Type: "message_start", Message: msg}
	startData, err := common.Marshal(startResp)
	if err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	startData, err = pureClaudeAddMessageStartFields(startData)
	if err != nil {
		return types.NewError(err, types.ErrorCodeBadResponseBody)
	}
	if err := emit(claudeEmitEvent{resp: startResp, data: string(startData)}); err != nil {
		return err
	}

	// preserved thinking blocks
	for _, ev := range r.thinking {
		if err := emit(ev); err != nil {
			return err
		}
	}

	// merged JSON text block
	index := nextClaudeStreamBlockIndex(r.thinking)
	emptyText := ""
	text := compactJSON
	if err := emit(claudeEmitEvent{resp: dto.ClaudeResponse{
		Type:         "content_block_start",
		Index:        &index,
		ContentBlock: &dto.ClaudeMediaMessage{Type: dto.ContentTypeText, Text: &emptyText},
	}}); err != nil {
		return err
	}
	if err := emit(claudeEmitEvent{resp: dto.ClaudeResponse{
		Type:  "content_block_delta",
		Index: &index,
		Delta: &dto.ClaudeMediaMessage{Type: "text_delta", Text: &text},
	}}); err != nil {
		return err
	}
	if err := emit(claudeEmitEvent{resp: dto.ClaudeResponse{Type: "content_block_stop", Index: &index}}); err != nil {
		return err
	}

	// message_delta (structured output is never truncated, so always end_turn)
	stopReason := "end_turn"
	deltaResp := dto.ClaudeResponse{
		Type:  "message_delta",
		Delta: &dto.ClaudeMediaMessage{StopReason: &stopReason},
	}
	if r.enrichedUsage != nil {
		usage := &dto.ClaudeUsage{
			OutputTokens:             r.outputTokens,
			InputTokens:              r.enrichedUsage.InputTokens,
			CacheCreationInputTokens: r.enrichedUsage.CacheCreationInputTokens,
			CacheReadInputTokens:     r.enrichedUsage.CacheReadInputTokens,
			OutputTokensDetails:      r.enrichedUsage.OutputTokensDetails,
		}
		if r.enrichedUsage.CacheCreation != nil {
			cacheCreation := *r.enrichedUsage.CacheCreation
			usage.CacheCreation = &cacheCreation
		}
		deltaResp.Usage = usage
	} else if r.outputTokens > 0 || r.outputTokensDetails != nil {
		deltaResp.Usage = &dto.ClaudeUsage{
			OutputTokens:        r.outputTokens,
			OutputTokensDetails: r.outputTokensDetails,
		}
	}
	if err := emit(claudeEmitEvent{resp: deltaResp}); err != nil {
		return err
	}

	// message_stop
	if err := emit(claudeEmitEvent{resp: dto.ClaudeResponse{Type: "message_stop"}}); err != nil {
		return err
	}
	return nil
}
