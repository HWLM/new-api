package claude

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func testJSONSchema() map[string]any {
	return map[string]any{
		"type":     "object",
		"required": []any{"customer", "items"},
		"properties": map[string]any{
			"customer": map[string]any{"type": "string"},
			"items": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type":     "object",
					"required": []any{"name", "quantity"},
					"properties": map[string]any{
						"name":     map[string]any{"type": "string"},
						"quantity": map[string]any{"type": "integer"},
					},
				},
			},
		},
	}
}

func testOutputConfig(schema map[string]any) json.RawMessage {
	raw, _ := json.Marshal(map[string]any{
		"format": map[string]any{
			"type":   "json_schema",
			"schema": schema,
		},
	})
	return raw
}

func testSchemaContext() (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	common.SetContextKey(c, constant.ContextKeyPureClaudeJSONSchema, testJSONSchema())
	return c, w
}

func sseBody(events ...string) string {
	var b strings.Builder
	for _, e := range events {
		b.WriteString("data: ")
		b.WriteString(e)
		b.WriteString("\n")
	}
	b.WriteString("data: [DONE]\n")
	return b.String()
}

func TestPureClaudeExtractJSONSchema(t *testing.T) {
	schema := testJSONSchema()
	tests := []struct {
		name       string
		outputCfg  json.RawMessage
		wantOK     bool
		wantSchema bool
	}{
		{name: "nil", outputCfg: nil, wantOK: false},
		{name: "empty", outputCfg: json.RawMessage(`{}`), wantOK: false},
		{name: "effort only", outputCfg: json.RawMessage(`{"effort":"low"}`), wantOK: false},
		{name: "wrong type", outputCfg: json.RawMessage(`{"format":{"type":"text","schema":{}}}`), wantOK: false},
		{name: "json_schema with schema", outputCfg: testOutputConfig(schema), wantOK: true, wantSchema: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, ok := pureClaudeExtractJSONSchema(tt.outputCfg)
			assert.Equal(t, tt.wantOK, ok)
			if tt.wantSchema {
				assert.Equal(t, "object", got["type"])
			}
		})
	}
}

func TestApplyPureClaudeJSONSchemaInjectsTool(t *testing.T) {
	c, _ := testSchemaContext()
	req := &dto.ClaudeRequest{
		Model:        "claude-test",
		OutputConfig: testOutputConfig(testJSONSchema()),
	}
	originalCfg := string(req.OutputConfig)

	require.True(t, applyPureClaudeJSONSchema(c, req, true))

	// Tool path: one system instruction added, output_config preserved.
	assert.Equal(t, originalCfg, string(req.OutputConfig))
	blocks, ok := req.System.([]dto.ClaudeMediaMessage)
	require.True(t, ok)
	require.Len(t, blocks, 1)
	assert.Contains(t, blocks[0].GetText(), pureClaudeJSONSchemaToolName)
	// One tool injected with the schema as input_schema. Kiro rejects forced
	// tool_choice, so the choice stays "auto" and the instruction asks for the call.
	tools := req.GetTools()
	require.Len(t, tools, 1)
	tool, ok := tools[0].(dto.Tool)
	require.True(t, ok)
	assert.Equal(t, pureClaudeJSONSchemaToolName, tool.Name)
	assert.Equal(t, "object", tool.InputSchema["type"])
	assert.Equal(t, map[string]any{"type": "auto"}, req.ToolChoice)
}

func TestApplyPureClaudeJSONSchemaKiroCompatOffForcesInjectedTool(t *testing.T) {
	c, _ := testSchemaContext()
	req := &dto.ClaudeRequest{
		Model:        "claude-test",
		OutputConfig: testOutputConfig(testJSONSchema()),
	}

	require.True(t, applyPureClaudeJSONSchema(c, req, false))

	// Without the Kiro compatibility switch the injected tool is forced, as before
	// the compatibility extras were introduced.
	assert.Nil(t, req.System)
	require.Len(t, req.GetTools(), 1)
	assert.Equal(t, map[string]any{"type": "tool", "name": pureClaudeJSONSchemaToolName}, req.ToolChoice)
}

func TestApplyPureClaudeJSONSchemaFallsBackToPromptWithTools(t *testing.T) {
	c, _ := testSchemaContext()
	req := &dto.ClaudeRequest{
		Model:        "claude-test",
		System:       "you are helpful",
		OutputConfig: testOutputConfig(testJSONSchema()),
	}
	req.AddTool(dto.Tool{Name: "existing_tool", InputSchema: map[string]any{"type": "object"}})

	require.True(t, applyPureClaudeJSONSchema(c, req, false))

	// Fallback: no forced tool_choice, no injected tool; system gets the instruction.
	assert.Nil(t, req.ToolChoice)
	assert.Len(t, req.GetTools(), 1)

	blocks, ok := req.System.([]dto.ClaudeMediaMessage)
	require.True(t, ok)
	require.Len(t, blocks, 2)
	assert.Equal(t, "you are helpful", blocks[0].GetText())
	assert.Contains(t, blocks[1].GetText(), "JSON Schema")
}

func TestApplyPureClaudeJSONSchemaNotTriggered(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	req := &dto.ClaudeRequest{Model: "claude-test"}
	assert.False(t, applyPureClaudeJSONSchema(c, req, false))
	assert.Nil(t, req.System)
	_, ok := pureClaudeJSONSchemaFromContext(c)
	assert.False(t, ok)
}

func TestExtractCompactJSON(t *testing.T) {
	obj := `{"customer":"张三","items":[{"name":"苹果","quantity":2}]}`
	tests := []struct {
		name string
		text string
		want string
		ok   bool
	}{
		{name: "pure json", text: obj, want: obj, ok: true},
		{name: "fenced", text: "```json\n" + obj + "\n```", want: obj, ok: true},
		{name: "surrounded text", text: "结果是：\n" + obj + "\n以上。", want: obj, ok: true},
		{name: "not json", text: "随便一句话", ok: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			compact, value, ok := extractCompactJSON(tt.text)
			if !tt.ok {
				assert.False(t, ok)
				return
			}
			assert.True(t, ok)
			assert.JSONEq(t, tt.want, compact)
			_, isMap := value.(map[string]any)
			assert.True(t, isMap)
		})
	}
}

func TestValidateJSONAgainstSchema(t *testing.T) {
	schema := testJSONSchema()
	valid := map[string]any{
		"customer": "张三",
		"items": []any{
			map[string]any{"name": "苹果", "quantity": float64(2)},
		},
	}
	missingRequired := map[string]any{"customer": "张三"}
	wrongType := map[string]any{
		"customer": "张三",
		"items":    []any{map[string]any{"name": "苹果", "quantity": "not-an-int"}},
	}

	assert.NoError(t, validateJSONAgainstSchema(valid, schema))
	assert.Error(t, validateJSONAgainstSchema(missingRequired, schema))
	assert.Error(t, validateJSONAgainstSchema(wrongType, schema))
}

func TestValidateJSONAgainstSchemaEnum(t *testing.T) {
	schema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"mode": map[string]any{"type": "string", "enum": []any{"a", "b"}},
		},
	}
	assert.NoError(t, validateJSONAgainstSchema(map[string]any{"mode": "a"}, schema))
	assert.Error(t, validateJSONAgainstSchema(map[string]any{"mode": "c"}, schema))
}

func TestValidateJSONAgainstSchemaAdditionalProperties(t *testing.T) {
	strict := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
		},
		"additionalProperties": false,
	}
	assert.NoError(t, validateJSONAgainstSchema(map[string]any{"name": "苹果"}, strict))
	assert.Error(t, validateJSONAgainstSchema(map[string]any{"name": "苹果", "extra": "x"}, strict))

	// Unset additionalProperties → extra fields allowed.
	permissive := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name": map[string]any{"type": "string"},
		},
	}
	assert.NoError(t, validateJSONAgainstSchema(map[string]any{"name": "苹果", "extra": "x"}, permissive))

	// Recursively enforced on nested objects.
	nested := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"items": map[string]any{
				"type": "array",
				"items": map[string]any{
					"type": "object",
					"properties": map[string]any{
						"name": map[string]any{"type": "string"},
					},
					"additionalProperties": false,
				},
			},
		},
	}
	assert.NoError(t, validateJSONAgainstSchema(map[string]any{"items": []any{map[string]any{"name": "苹果"}}}, nested))
	assert.Error(t, validateJSONAgainstSchema(map[string]any{"items": []any{map[string]any{"name": "苹果", "qty": float64(2)}}}, nested))
}

func TestPureClaudeEnforceJSONSchemaNonStreamRewrite(t *testing.T) {
	c, _ := testSchemaContext()
	resp := &dto.ClaudeResponse{
		Type: "message",
		Content: []dto.ClaudeMediaMessage{
			{Type: dto.ContentTypeText, Text: stringPtr(`{"customer":"张三","items":[{"name":"苹果","quantity":2}]}`)},
		},
		StopReason: "end_turn",
	}

	rewritten, err := pureClaudeEnforceJSONSchemaNonStream(c, resp)
	require.Nil(t, err)
	assert.True(t, rewritten)
	require.Len(t, resp.Content, 1)
	assert.Equal(t, dto.ContentTypeText, resp.Content[0].Type)
	assert.JSONEq(t, `{"customer":"张三","items":[{"name":"苹果","quantity":2}]}`, resp.Content[0].GetText())
}

func TestPureClaudeEnforceJSONSchemaNonStreamInvalid(t *testing.T) {
	c, _ := testSchemaContext()
	freeText := "这是自由格式的列表，不是 JSON。"
	resp := &dto.ClaudeResponse{
		Type:       "message",
		Content:    []dto.ClaudeMediaMessage{{Type: dto.ContentTypeText, Text: &freeText}},
		StopReason: "end_turn",
	}

	rewritten, err := pureClaudeEnforceJSONSchemaNonStream(c, resp)
	require.Error(t, err)
	assert.False(t, rewritten)
	assert.Equal(t, http.StatusBadGateway, err.StatusCode)
	// The error must not leak the upstream text.
	assert.NotContains(t, err.Error(), "自由格式")
}

func TestPureClaudeEnforceJSONSchemaNonStreamToolUsePass(t *testing.T) {
	c, _ := testSchemaContext()
	resp := &dto.ClaudeResponse{
		Type: "message",
		Content: []dto.ClaudeMediaMessage{
			{Type: "tool_use", Name: pureClaudeJSONSchemaToolName, Input: map[string]any{
				"customer": "张三",
				"items":    []any{map[string]any{"name": "苹果", "quantity": float64(2)}},
			}},
		},
		StopReason: "tool_use",
	}

	rewritten, err := pureClaudeEnforceJSONSchemaNonStream(c, resp)
	require.Nil(t, err)
	assert.True(t, rewritten)
	require.Len(t, resp.Content, 1)
	assert.Equal(t, dto.ContentTypeText, resp.Content[0].Type)
	assert.Equal(t, "end_turn", resp.StopReason)
	assert.JSONEq(t, `{"customer":"张三","items":[{"name":"苹果","quantity":2}]}`, resp.Content[0].GetText())
}

func TestPureClaudeEnforceJSONSchemaNonStreamUnexpectedToolUse(t *testing.T) {
	c, _ := testSchemaContext()
	resp := &dto.ClaudeResponse{
		Type: "message",
		Content: []dto.ClaudeMediaMessage{
			{Type: "tool_use", Name: "lookup", Input: map[string]any{"q": "x"}},
		},
	}

	// No injected tool_use → falls back to text extraction; there is no text.
	rewritten, err := pureClaudeEnforceJSONSchemaNonStream(c, resp)
	require.Error(t, err)
	assert.False(t, rewritten)
}

func TestPureClaudeAddJSONSchemaNullFields(t *testing.T) {
	out, err := pureClaudeAddJSONSchemaNullFields([]byte(`{"type":"message","content":[]}`))
	require.NoError(t, err)
	assert.JSONEq(t, `{"type":"message","content":[],"container":null,"stop_details":null,"diagnostics":null}`, string(out))
}

func TestHandleClaudeResponseDataSchemaDisablesTruncation(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	// Structured output triggers.
	common.SetContextKey(c, constant.ContextKeyPureClaudeJSONSchema, testJSONSchema())
	// enforce-max-tokens would truncate to 5 tokens if it ran.
	common.SetContextKey(c, constant.ContextKeyCallerMaxTokens, 5)

	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			UpstreamModelName: "claude-opus-4-8",
			ChannelSetting: dto.ChannelSettings{
				EnforceMaxTokens:          true,
				EnforceMaxTokensThreshold: 64,
			},
		},
		RelayFormat: types.RelayFormatClaude,
	}
	claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}

	longText := `{"customer":"张三张三张三张三张三张三张三张三张三张三","items":[{"name":"苹果","quantity":2}]}`
	resp := dto.ClaudeResponse{
		Type:       "message",
		Content:    []dto.ClaudeMediaMessage{{Type: dto.ContentTypeText, Text: &longText}},
		StopReason: "end_turn",
		Usage:      &dto.ClaudeUsage{InputTokens: 20, OutputTokens: 30},
	}
	body, _ := common.Marshal(resp)

	require.Nil(t, HandleClaudeResponseData(c, info, claudeInfo, nil, body))

	// Not truncated: the full JSON is preserved and stop_reason stays end_turn.
	out := w.Body.String()
	// The customer value is inside a JSON string in the response, so assert on the
	// unescaped Chinese value (not the surrounding quotes).
	assert.Contains(t, out, "张三张三张三张三张三张三张三张三张三张三")
	assert.Contains(t, out, `"stop_reason":"end_turn"`)
	assert.NotContains(t, out, `"stop_reason":"max_tokens"`)
}

func TestReduceClaudeStream(t *testing.T) {
	events := []string{
		`{"type":"message_start","message":{"id":"msg_1","type":"message","role":"assistant","model":"claude-test","usage":{"input_tokens":100,"output_tokens":1}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"{\"customer\":\"张三\""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":",\"items\":[]}"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":12}}`,
		`{"type":"message_stop"}`,
	}
	r := reduceClaudeStream(events)
	assert.Equal(t, "msg_1", r.id)
	assert.Equal(t, "claude-test", r.model)
	assert.Equal(t, 100, r.inputTokens)
	assert.Equal(t, 12, r.outputTokens)
	assert.Equal(t, `{"customer":"张三","items":[]}`, r.text)
	assert.Equal(t, "", r.toolUseName)
}

func TestReduceClaudeStreamToolUse(t *testing.T) {
	events := []string{
		`{"type":"message_start","message":{"id":"msg_1","model":"claude-test","usage":{"input_tokens":10}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"submit_result","input":{}}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"customer\":\"张三\",\"items\":[]}"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":20}}`,
	}
	r := reduceClaudeStream(events)
	assert.Equal(t, pureClaudeJSONSchemaToolName, r.toolUseName)
	assert.Equal(t, `{"customer":"张三","items":[]}`, r.toolInput)
	assert.Equal(t, 20, r.outputTokens)
}

func TestReplayCanonicalClaudeStream(t *testing.T) {
	c, w := testSchemaContext()
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{},
		RelayFormat: types.RelayFormatClaude,
	}
	compact := `{"customer":"张三","items":[]}`
	r := &pureClaudeStreamReduction{
		id:           "msg_1",
		model:        "claude-test",
		inputTokens:  100,
		outputTokens: 12,
	}

	require.Nil(t, replayCanonicalClaudeStream(c, info, r, compact))

	body := w.Body.String()
	assert.Contains(t, body, "event: message_start")
	assert.Contains(t, body, "event: content_block_delta")
	assert.Contains(t, body, "event: message_stop")
	// content is the compact JSON (parse the stream's text deltas and deep-compare).
	assert.JSONEq(t, compact, extractStreamText(t, body))

	// message_start message object must mirror the non-stream message shape, with the
	// three null fields inside the message (not at the event top level).
	start := extractMessageStart(t, body)
	msg, ok := start["message"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, []any{}, msg["content"])
	assert.Nil(t, msg["stop_reason"])
	assert.Nil(t, msg["stop_sequence"])
	assert.Contains(t, msg, "usage")
	for _, k := range []string{"container", "stop_details", "diagnostics"} {
		v, present := msg[k]
		assert.True(t, present, "message.%s should be present", k)
		assert.Nil(t, v, "message.%s should be null", k)
	}
	// message_delta must carry the output token usage.
	assert.Contains(t, body, `"output_tokens":12`)
}

func TestPureClaudeStreamWithJSONSchemaFailZeroBytes(t *testing.T) {
	c, w := testSchemaContext()
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{},
		RelayFormat: types.RelayFormatClaude,
	}
	claudeInfo := &ClaudeResponseInfo{ResponseId: "x", Usage: &dto.Usage{}}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body: io.NopCloser(strings.NewReader(sseBody(
			`{"type":"message_start","message":{"id":"msg_1","model":"claude-test","usage":{"input_tokens":10}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"这是自由格式，不是 JSON。"}}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":5}}`,
			`{"type":"message_stop"}`,
		))),
	}

	err := pureClaudeStreamWithJSONSchema(c, resp, info, claudeInfo)
	require.Error(t, err)
	assert.Equal(t, http.StatusBadGateway, err.StatusCode)
	// Nothing was written to the client before validation failed.
	assert.Equal(t, 0, w.Body.Len())
}

func TestPureClaudeStreamWithJSONSchemaPass(t *testing.T) {
	c, w := testSchemaContext()
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{},
		RelayFormat: types.RelayFormatClaude,
	}
	claudeInfo := &ClaudeResponseInfo{ResponseId: "x", Usage: &dto.Usage{}}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body: io.NopCloser(strings.NewReader(sseBody(
			`{"type":"message_start","message":{"id":"msg_1","model":"claude-test","usage":{"input_tokens":10}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"{\"customer\":\"张三\",\"items\":[{\"name\":\"苹果\",\"quantity\":2}]}"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":30}}`,
			`{"type":"message_stop"}`,
		))),
	}

	require.Nil(t, pureClaudeStreamWithJSONSchema(c, resp, info, claudeInfo))
	body := w.Body.String()
	assert.Contains(t, body, `"container":null`)
	// Content is the compact JSON (parse the stream's text deltas and deep-compare).
	assert.JSONEq(t, `{"customer":"张三","items":[{"name":"苹果","quantity":2}]}`, extractStreamText(t, body))
	// Completion tokens were populated for billing.
	assert.Equal(t, 30, claudeInfo.Usage.CompletionTokens)
	require.NotNil(t, claudeInfo.Usage.BillingUsage)
	require.NotNil(t, claudeInfo.Usage.BillingUsage.ClaudeUsage)
	assert.Equal(t, claudeInfo.Usage.CompletionTokens, claudeInfo.Usage.BillingUsage.ClaudeUsage.OutputTokens)
	assert.Greater(t, claudeInfo.Usage.BillingUsage.ClaudeUsage.OutputTokens, 0)
}

func TestPureClaudeStreamWithJSONSchemaToolUsePass(t *testing.T) {
	c, w := testSchemaContext()
	info := &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{},
		RelayFormat: types.RelayFormatClaude,
	}
	claudeInfo := &ClaudeResponseInfo{ResponseId: "x", Usage: &dto.Usage{}}
	resp := &http.Response{
		StatusCode: http.StatusOK,
		Body: io.NopCloser(strings.NewReader(sseBody(
			`{"type":"message_start","message":{"id":"msg_1","model":"claude-test","usage":{"input_tokens":10}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"t1","name":"submit_result","input":{}}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"input_json_delta","partial_json":"{\"customer\":\"张三\",\"items\":[{\"name\":\"苹果\",\"quantity\":2}]}"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":30}}`,
			`{"type":"message_stop"}`,
		))),
	}

	require.Nil(t, pureClaudeStreamWithJSONSchema(c, resp, info, claudeInfo))
	body := w.Body.String()
	assert.Contains(t, body, `"container":null`)
	// Content is the compact JSON (parse the stream's text deltas and deep-compare).
	assert.JSONEq(t, `{"customer":"张三","items":[{"name":"苹果","quantity":2}]}`, extractStreamText(t, body))
	// The replayed message_delta must report end_turn, not tool_use.
	assert.Contains(t, body, `"stop_reason":"end_turn"`)
	assert.NotContains(t, body, `"stop_reason":"tool_use"`)
	assert.Equal(t, 30, claudeInfo.Usage.CompletionTokens)
	require.NotNil(t, claudeInfo.Usage.BillingUsage)
	require.NotNil(t, claudeInfo.Usage.BillingUsage.ClaudeUsage)
	assert.Equal(t, claudeInfo.Usage.CompletionTokens, claudeInfo.Usage.BillingUsage.ClaudeUsage.OutputTokens)
	assert.Greater(t, claudeInfo.Usage.BillingUsage.ClaudeUsage.OutputTokens, 0)
}

func extractMessageStart(t *testing.T, body string) map[string]any {
	t.Helper()
	idx := strings.Index(body, "event: message_start")
	require.GreaterOrEqual(t, idx, 0)
	start := strings.Index(body[idx:], "data: {")
	require.GreaterOrEqual(t, start, 0)
	start += idx + len("data: ")
	end := strings.Index(body[start:], "\n\n")
	require.GreaterOrEqual(t, end, 0)
	end += start
	var ev map[string]any
	require.NoError(t, json.Unmarshal([]byte(body[start:end]), &ev))
	return ev
}

// extractStreamText concatenates the text of every content_block_delta/text_delta
// event in an SSE body and returns the concatenated string (unparsed).
func extractStreamText(t *testing.T, body string) string {
	t.Helper()
	var text strings.Builder
	for _, line := range strings.Split(body, "\n") {
		line = strings.TrimSpace(line)
		if !strings.HasPrefix(line, "data: ") {
			continue
		}
		data := strings.TrimPrefix(line, "data: ")
		var ev dto.ClaudeResponse
		if err := json.Unmarshal([]byte(data), &ev); err != nil {
			continue
		}
		if ev.Type == "content_block_delta" && ev.Delta != nil && ev.Delta.Type == "text_delta" && ev.Delta.Text != nil {
			text.WriteString(*ev.Delta.Text)
		}
	}
	return text.String()
}

func stringPtr(s string) *string { return &s }
