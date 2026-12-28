package claude

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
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
	"github.com/QuantumNous/new-api/service"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	pureClaudeErr404Body = `{"error":{"code":"model_not_found","message":"This model is currently unavailable: none of the groups you can use has an available channel for it. Please switch to another model. (request id: 202612141041391937300068268d9d6XBmZqkOT)","type":"new_api_error"}}`
	pureClaudeErr503Body = `{"error":{"code":"model_group_suspended","message":"This model is temporarily suspended in the current group. Available groups: CC-MAX渠道1:￥1.8=$1 (ratio 0.2647), CC-MAX渠道2:￥3=$1 (ratio 0.4412), CC-Kiro:￥0.8=$1 (ratio 0.1176). Select one of these groups in API token settings. (request id: 202612141041391937300068268d9d6XBmZqkOT)","type":"new_api_error"}}`
)

func pureClaudeHeaderFixture() http.Header {
	header := make(http.Header)
	for _, name := range []string{
		"X-Routing-Group",
		"X-Routing-Priority",
		"X-Routing-Source",
		"X-New-Api-Version",
		"X-Oneapi-Request-Id",
	} {
		header.Set(name, "internal-"+name)
	}
	// Ordinary request-id headers must be preserved.
	header.Set("X-Request-Id", "req-1")
	header.Set("X-Api-Request-Id", "api-req-1")
	header.Set("X-Client-Request-Id", "client-req-1")
	header.Set("Content-Type", "application/json")
	return header
}

func pureClaudeUpstreamError(t *testing.T, status int, body string) *types.NewAPIError {
	t.Helper()
	resp := &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
	err := service.RelayErrorHandler(context.Background(), resp, false)
	require.NotNil(t, err)
	return err
}

func pureClaudeContext(pureClaude bool) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PureClaude: pureClaude})
	return c
}

// TestStripPureClaudeInternalHeadersIsCaseInsensitive locks the exact header
// list: the four upstream internal headers go away (in any casing, including
// non-canonical map keys), while request-id headers (including
// X-Oneapi-Request-Id) stay.
func TestStripPureClaudeInternalHeadersIsCaseInsensitive(t *testing.T) {
	header := pureClaudeHeaderFixture()
	// Simulate a non-canonical key as well.
	header["x-routing-group"] = []string{"lower-case-key"}
	header["x-new-api-version"] = []string{"lower-case-version"}

	StripPureClaudeInternalHeaders(header)

	for _, name := range []string{
		"X-Routing-Group",
		"X-Routing-Priority",
		"X-Routing-Source",
		"X-New-Api-Version",
		"x-routing-group",
		"x-new-api-version",
	} {
		assert.Empty(t, header.Values(name), "%s must be stripped", name)
	}
	assert.Equal(t, "internal-X-Oneapi-Request-Id", header.Get("X-Oneapi-Request-Id"))
	assert.Equal(t, "req-1", header.Get("X-Request-Id"))
	assert.Equal(t, "api-req-1", header.Get("X-Api-Request-Id"))
	assert.Equal(t, "client-req-1", header.Get("X-Client-Request-Id"))
	assert.Equal(t, "application/json", header.Get("Content-Type"))
	assert.False(t, IsPureClaudeInternalResponseHeader("X-Request-Id"))
	assert.False(t, IsPureClaudeInternalResponseHeader("X-Oneapi-Request-Id"))
	assert.True(t, IsPureClaudeInternalResponseHeader("  x-routing-group "))
}

// TestApplyPureClaudeResponseSanitizationRespectsSwitch locks both directions:
// switch off keeps upstream headers and the local request id header untouched;
// switch on removes the four internal headers and keeps the ordinary ones,
// including new-api's own X-Oneapi-Request-Id.
func TestApplyPureClaudeResponseSanitizationRespectsSwitch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Writer.Header().Set("X-Oneapi-Request-Id", "local-request-id")
	c.Writer.Header().Set("X-Client-Request-Id", "local-client-request-id")

	resp := &http.Response{StatusCode: http.StatusOK, Header: pureClaudeHeaderFixture()}
	offInfo := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelSetting: dto.ChannelSettings{}}}
	ApplyPureClaudeResponseSanitization(c, resp, offInfo)

	assert.Equal(t, "internal-X-Routing-Group", resp.Header.Get("X-Routing-Group"))
	assert.Equal(t, "internal-X-New-Api-Version", resp.Header.Get("X-New-Api-Version"))
	assert.Equal(t, "internal-X-Oneapi-Request-Id", resp.Header.Get("X-Oneapi-Request-Id"))
	assert.Equal(t, "local-request-id", w.Header().Get("X-Oneapi-Request-Id"))
	assert.Equal(t, "internal-X-Routing-Priority", resp.Header.Get("X-Routing-Priority"))

	onInfo := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelSetting: dto.ChannelSettings{PureClaude: true}}}
	ApplyPureClaudeResponseSanitization(c, resp, onInfo)

	for _, name := range []string{
		"X-Routing-Group",
		"X-Routing-Priority",
		"X-Routing-Source",
		"X-New-Api-Version",
	} {
		assert.Empty(t, resp.Header.Values(name), "%s must be stripped from upstream response", name)
		assert.Empty(t, w.Header().Values(name), "%s must be stripped from client response", name)
	}
	assert.Equal(t, "internal-X-Oneapi-Request-Id", resp.Header.Get("X-Oneapi-Request-Id"))
	assert.Equal(t, "local-request-id", w.Header().Get("X-Oneapi-Request-Id"))
	assert.Equal(t, "req-1", resp.Header.Get("X-Request-Id"))
	assert.Equal(t, "api-req-1", resp.Header.Get("X-Api-Request-Id"))
	assert.Equal(t, "client-req-1", resp.Header.Get("X-Client-Request-Id"))
	assert.Equal(t, "local-client-request-id", w.Header().Get("X-Client-Request-Id"))
}

func TestPureClaudePublicErrorMessageAndType(t *testing.T) {
	cases := []struct {
		status   int
		message  string
		errType  string
	}{
		{http.StatusNotFound, "该模型当前不可用，请更换模型或稍后重试", "not_found_error"},
		{http.StatusInternalServerError, "上游服务暂时不可用，请稍后重试", "api_error"},
		{http.StatusBadGateway, "上游服务暂时不可用，请稍后重试", "api_error"},
		{http.StatusServiceUnavailable, "上游服务暂时不可用，请稍后重试", "api_error"},
		{529, "上游服务暂时不可用，请稍后重试", "api_error"},
		{http.StatusBadRequest, "请求失败，请稍后重试", "invalid_request_error"},
		{http.StatusUnauthorized, "请求失败，请稍后重试", "invalid_request_error"},
		{http.StatusTooManyRequests, "请求失败，请稍后重试", "invalid_request_error"},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.message, PureClaudePublicErrorMessage(tc.status), "message for %d", tc.status)
		assert.Equal(t, tc.errType, PureClaudePublicErrorType(tc.status), "type for %d", tc.status)
	}
}

func assertNoUpstreamInternals(t *testing.T, payload string) {
	t.Helper()
	for _, forbidden := range []string{
		"Available groups",
		"ratio",
		"CC-",
		"CC-MAX",
		"new_api_error",
		"request id",
		"model_not_found",
		"model_group_suspended",
		"none of the groups",
		"Kiro",
		"202612141041391937300068268d9d6XBmZqkOT",
	} {
		assert.NotContains(t, payload, forbidden, "client payload must not leak %q: %s", forbidden, payload)
	}
}

// TestPreparePureClaudeErrorResponseSanitizesUpstreamErrors covers the two
// captured upstream errors (404 model unavailable and 503 model group
// suspended). The client body must not contain upstream internals, the status
// code must be preserved, and the original error must remain untouched for the
// error log and retry logic.
func TestPreparePureClaudeErrorResponseSanitizesUpstreamErrors(t *testing.T) {
	cases := []struct {
		name        string
		status      int
		body        string
		wantMessage string
		wantType    string
		// the original Upstream text that must remain on the original error.
		originalText string
		originalCode types.ErrorCode
	}{
		{
			name:         "404 model not found",
			status:       http.StatusNotFound,
			body:         pureClaudeErr404Body,
			wantMessage:  "该模型当前不可用，请更换模型或稍后重试",
			wantType:     "not_found_error",
			originalText: "none of the groups you can use",
			originalCode: "model_not_found",
		},
		{
			name:         "503 model group suspended",
			status:       http.StatusServiceUnavailable,
			body:         pureClaudeErr503Body,
			wantMessage:  "上游服务暂时不可用，请稍后重试",
			wantType:     "api_error",
			originalText: "Available groups",
			originalCode: "model_group_suspended",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			original := pureClaudeUpstreamError(t, tc.status, tc.body)
			// The original keeps the upstream message/code/status so the admin
			// error log and retry decisions see the real failure.
			assert.Equal(t, tc.status, original.StatusCode)
			assert.Equal(t, tc.originalCode, original.GetErrorCode())
			assert.Contains(t, original.Error(), tc.originalText)
			assert.Contains(t, original.Error(), "request id:")

			// Switch on: Claude format.
			c := pureClaudeContext(true)
			c.Writer.Header().Set("X-Oneapi-Request-Id", "local-request-id")
			c.Writer.Header().Set("X-Routing-Group", "leaked")
			sanitized := PreparePureClaudeErrorResponse(c, original, types.RelayFormatClaude)
			require.NotSame(t, original, sanitized, "a sanitized replacement must be returned")
			assert.Equal(t, tc.status, sanitized.StatusCode, "upstream status code must be preserved")

			claudeErr := sanitized.ToClaudeError()
			assert.Equal(t, tc.wantMessage, claudeErr.Message)
			assert.Equal(t, tc.wantType, claudeErr.Type)
			payload, err := json.Marshal(gin.H{"type": "error", "error": claudeErr})
			require.NoError(t, err)
			assertNoUpstreamInternals(t, string(payload))
			assert.Equal(t, "local-request-id", c.Writer.Header().Get("X-Oneapi-Request-Id"))
			assert.Empty(t, c.Writer.Header().Values("X-Routing-Group"))

			// The original error is not mutated by sanitization.
			assert.Equal(t, tc.status, original.StatusCode)
			assert.Equal(t, tc.originalCode, original.GetErrorCode())
			assert.Contains(t, original.Error(), tc.originalText)
			assert.Contains(t, original.Error(), "request id:")

			// Switch on: OpenAI format (pure_claude channel serving an
			// OpenAI-shaped response).
			openAISanitized := PreparePureClaudeErrorResponse(pureClaudeContext(true), original, types.RelayFormatOpenAI)
			require.NotSame(t, original, openAISanitized)
			assert.Equal(t, tc.status, openAISanitized.StatusCode)
			openAIPayload, err := json.Marshal(gin.H{"error": openAISanitized.ToOpenAIError()})
			require.NoError(t, err)
			assertNoUpstreamInternals(t, string(openAIPayload))
			assert.Equal(t, tc.wantMessage, openAISanitized.ToOpenAIError().Message)
		})
	}
}

// TestPreparePureClaudeErrorResponseRespectsSwitchAndLocalErrors locks the
// default: switch off passes the upstream error and headers through untouched;
// local (new-api) errors are never rewritten even on a pure_claude channel.
func TestPreparePureClaudeErrorResponseRespectsSwitchAndLocalErrors(t *testing.T) {
	original := pureClaudeUpstreamError(t, http.StatusServiceUnavailable, pureClaudeErr503Body)

	// Switch off: same error pointer, upstream message preserved.
	offCtx := pureClaudeContext(false)
	offCtx.Writer.Header().Set("X-Oneapi-Request-Id", "local-request-id")
	passedThrough := PreparePureClaudeErrorResponse(offCtx, original, types.RelayFormatClaude)
	assert.Same(t, original, passedThrough)
	assert.Contains(t, passedThrough.ToClaudeError().Message, "Available groups")
	assert.Equal(t, "local-request-id", offCtx.Writer.Header().Get("X-Oneapi-Request-Id"))

	// Switch on + local error (e.g. quota / validation): returned unchanged.
	localErr := types.NewErrorWithStatusCode(errors.New("分组 default 下模型 claude-x 的可用渠道不存在"), types.ErrorCodeGetChannelFailed, http.StatusInternalServerError)
	onCtx := pureClaudeContext(true)
	onCtx.Writer.Header().Set("X-Oneapi-Request-Id", "local-request-id")
	onCtx.Writer.Header().Set("X-Routing-Group", "leaked")
	localResult := PreparePureClaudeErrorResponse(onCtx, localErr, types.RelayFormatClaude)
	assert.Same(t, localErr, localResult)
	assert.Equal(t, localErr.Error(), localResult.Error())
	// The internal response header is still stripped on a pure_claude channel,
	// while new-api's own request-id header is preserved.
	assert.Empty(t, onCtx.Writer.Header().Values("X-Routing-Group"))
	assert.Equal(t, "local-request-id", onCtx.Writer.Header().Get("X-Oneapi-Request-Id"))
}

// TestPreparePureClaudeErrorResponseLogsOriginalError checks the admin log keeps
// the complete upstream error (message, code, status) before the client copy is
// replaced.
func TestPreparePureClaudeErrorResponseLogsOriginalError(t *testing.T) {
	var logBuffer bytes.Buffer
	common.LogWriterMu.Lock()
	oldWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &logBuffer
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = oldWriter
		common.LogWriterMu.Unlock()
	})

	original := pureClaudeUpstreamError(t, http.StatusServiceUnavailable, pureClaudeErr503Body)
	sanitized := PreparePureClaudeErrorResponse(pureClaudeContext(true), original, types.RelayFormatClaude)
	require.NotSame(t, original, sanitized)

	logText := logBuffer.String()
	assert.Contains(t, logText, "pure_claude upstream error")
	assert.Contains(t, logText, "status_code=503")
	assert.Contains(t, logText, "error_code=model_group_suspended")
	assert.Contains(t, logText, "Available groups")
	assert.Contains(t, logText, "202612141041391937300068268d9d6XBmZqkOT")
	// The client-facing message does not carry any of that.
	assert.NotContains(t, sanitized.ToClaudeError().Message, "Available groups")
}

func TestIsUpstreamDerivedError(t *testing.T) {
	assert.False(t, IsUpstreamDerivedError(nil))
	assert.False(t, IsUpstreamDerivedError(types.NewError(errors.New("local"), types.ErrorCodeGetChannelFailed)))
	assert.False(t, IsUpstreamDerivedError(types.NewErrorWithStatusCode(errors.New("local"), types.ErrorCodeInvalidRequest, http.StatusBadRequest)))
	assert.True(t, IsUpstreamDerivedError(types.WithOpenAIError(types.OpenAIError{Message: "upstream"}, http.StatusBadGateway)))
	assert.True(t, IsUpstreamDerivedError(types.WithClaudeError(types.ClaudeError{Type: "api_error", Message: "upstream"}, http.StatusBadGateway)))
	// Locally generated errors reuse the upstream envelope but are explicitly
	// marked, so they are never treated as upstream-derived.
	localClaudeErr := types.WithClaudeError(types.ClaudeError{Type: "api_error", Message: "local"}, http.StatusBadGateway, types.ErrOptionWithLocalError())
	assert.True(t, localClaudeErr.IsLocalError())
	assert.False(t, IsUpstreamDerivedError(localClaudeErr))
	localOpenAIErr := types.WithOpenAIError(types.OpenAIError{Message: "local"}, http.StatusBadGateway, types.ErrOptionWithLocalError())
	assert.True(t, localOpenAIErr.IsLocalError())
	assert.False(t, IsUpstreamDerivedError(localOpenAIErr))
	// Unmarked errors and nil keep the previous behaviour.
	assert.False(t, (&types.NewAPIError{}).IsLocalError())
	var nilErr *types.NewAPIError
	assert.False(t, nilErr.IsLocalError())
}

// TestPreparePureClaudeErrorResponsePreservesSchemaValidationError locks the
// distinction between errors derived from an upstream payload and errors that
// new-api generates locally. The structured-output validation 502 reuses the
// Claude error envelope, but on a pure_claude channel it must keep its own
// message and status code and must not leak the upstream text.
func TestPreparePureClaudeErrorResponsePreservesSchemaValidationError(t *testing.T) {
	c := pureClaudeContext(true)
	common.SetContextKey(c, constant.ContextKeyPureClaudeJSONSchema, testJSONSchema())
	upstreamText := `{"customer":"张三","secret":"upstream-only"}`
	claudeResponse := &dto.ClaudeResponse{
		Content: []dto.ClaudeMediaMessage{{Type: dto.ContentTypeText, Text: &upstreamText}},
	}
	rewritten, apiErr := pureClaudeEnforceJSONSchemaNonStream(c, claudeResponse)
	require.False(t, rewritten)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusBadGateway, apiErr.StatusCode)
	assert.True(t, apiErr.IsLocalError())
	assert.False(t, IsUpstreamDerivedError(apiErr))

	// pure_claude on: the local error is returned unchanged (same pointer).
	final := PreparePureClaudeErrorResponse(c, apiErr, types.RelayFormatClaude)
	assert.Same(t, apiErr, final)
	assert.Equal(t, http.StatusBadGateway, final.StatusCode)
	claudeErr := final.ToClaudeError()
	assert.Equal(t, pureClaudeJSONSchemaInvalidMessage, claudeErr.Message)
	payload, err := json.Marshal(gin.H{"type": "error", "error": claudeErr})
	require.NoError(t, err)
	assert.Contains(t, string(payload), pureClaudeJSONSchemaInvalidMessage)
	assert.NotContains(t, string(payload), "upstream-only")
	assert.NotContains(t, string(payload), "customer")
	assert.NotContains(t, string(payload), "张三")

	// OpenAI-shaped response format keeps the same local message too.
	openAIFinal := PreparePureClaudeErrorResponse(c, apiErr, types.RelayFormatOpenAI)
	assert.Same(t, apiErr, openAIFinal)
	assert.Equal(t, pureClaudeJSONSchemaInvalidMessage, openAIFinal.ToOpenAIError().Message)

	// pure_claude off: unchanged as before.
	offCtx := pureClaudeContext(false)
	offFinal := PreparePureClaudeErrorResponse(offCtx, apiErr, types.RelayFormatClaude)
	assert.Same(t, apiErr, offFinal)
}

// TestDoResponseStripsInternalHeadersForPureClaude exercises the integration
// point in the adaptor: a non-stream 200 response with the upstream's internal
// headers reaches the client without those headers when pure_claude is on, and
// with them intact when pure_claude is off.
func TestDoResponseStripsInternalHeadersForPureClaude(t *testing.T) {
	gin.SetMode(gin.TestMode)
	body := `{"id":"msg_1","type":"message","role":"assistant","model":"claude-x","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`

	run := func(pureClaude bool) *httptest.ResponseRecorder {
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     pureClaudeHeaderFixture(),
			Body:       io.NopCloser(strings.NewReader(body)),
		}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		c.Writer.Header().Set("X-Oneapi-Request-Id", "local-request-id")
		info := &relaycommon.RelayInfo{
			ChannelMeta: &relaycommon.ChannelMeta{
				ChannelSetting:    dto.ChannelSettings{PureClaude: pureClaude},
				UpstreamModelName: "claude-x",
			},
			RelayFormat: types.RelayFormatClaude,
			IsStream:    false,
		}
		_, err := (&Adaptor{}).DoResponse(c, resp, info)
		require.Nil(t, err)
		return w
	}

	on := run(true)
	for _, name := range []string{
		"X-Routing-Group",
		"X-Routing-Priority",
		"X-Routing-Source",
		"X-New-Api-Version",
	} {
		assert.Empty(t, on.Header().Values(name), "%s must be stripped for pure_claude", name)
	}
	assert.Equal(t, "local-request-id", on.Header().Get("X-Oneapi-Request-Id"))
	assert.Equal(t, "req-1", on.Header().Get("X-Request-Id"))
	assert.Equal(t, "api-req-1", on.Header().Get("X-Api-Request-Id"))
	assert.Equal(t, "client-req-1", on.Header().Get("X-Client-Request-Id"))
	assert.Equal(t, "application/json", on.Header().Get("Content-Type"))
	assert.Contains(t, on.Body.String(), `"text":"hi"`)

	off := run(false)
	// Switch off: upstream routing headers are passed through as before.
	assert.Equal(t, "internal-X-Routing-Group", off.Header().Get("X-Routing-Group"))
	assert.Equal(t, "internal-X-Routing-Priority", off.Header().Get("X-Routing-Priority"))
	assert.Equal(t, "internal-X-Routing-Source", off.Header().Get("X-Routing-Source"))
	assert.Equal(t, "internal-X-New-Api-Version", off.Header().Get("X-New-Api-Version"))
	// Local request id stays (upstream's own X-Oneapi-Request-Id is filtered by
	// the pre-existing ShouldCopyUpstreamHeader logic).
	assert.Equal(t, "local-request-id", off.Header().Get("X-Oneapi-Request-Id"))
	assert.Equal(t, "req-1", off.Header().Get("X-Request-Id"))
}

// TestPreparePureClaudeErrorResponseWhitelistsSignatureErrors verifies that
// upstream 400 thinking-signature errors pass through with their canonical
// Anthropic English message and request_id in the body (stripping upstream
// wrapper prefixes like Bedrock), while non-whitelisted 400s and non-400
// statuses keep the generic Chinese message without request_id.
func TestPreparePureClaudeErrorResponseWhitelistsSignatureErrors(t *testing.T) {
	whitelistedCases := []struct {
		name    string
		body    string
		wantMsg string
	}{
		{
			name:    "standard anthropic thinking signature error",
			body:    `{"type":"error","error":{"type":"invalid_request_error","message":"messages.1.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block"}}`,
			wantMsg: "messages.1.content.0: Invalid `signature` in `thinking` block",
		},
		{
			name:    "bedrock prefixed thinking signature error stripped",
			body:    `{"type":"error","error":{"type":"invalid_request_error","message":"Bedrock error message: The model returned the following errors: messages.1.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block"}}`,
			wantMsg: "messages.1.content.0: Invalid `signature` in `thinking` block",
		},
		{
			name:    "trailing upstream request id stripped",
			body:    `{"type":"error","error":{"type":"invalid_request_error","message":"messages.3.content.2: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block (request id: 20261224111410)"}}`,
			wantMsg: "messages.3.content.2: Invalid `signature` in `thinking` block",
		},
		{
			name:    "redacted_thinking signature error",
			body:    `{"type":"error","error":{"type":"invalid_request_error","message":"messages.2.content.1: Invalid ` + "`signature`" + ` in ` + "`redacted_thinking`" + ` block"}}`,
			wantMsg: "messages.2.content.1: Invalid `signature` in `redacted_thinking` block",
		},
		{
			name:    "signature error without message index prefix",
			body:    `{"type":"error","error":{"type":"invalid_request_error","message":"Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block"}}`,
			wantMsg: "Invalid `signature` in `thinking` block",
		},
		{
			name:    "standard anthropic tool input_schema error",
			body:    `{"type":"error","error":{"type":"invalid_request_error","message":"tools.0.custom.input_schema: input_schema does not support oneOf, allOf, or anyOf at the top level"}}`,
			wantMsg: "tools.0.custom.input_schema: input_schema does not support oneOf, allOf, or anyOf at the top level",
		},
		{
			name:    "bedrock prefixed tool input_schema error stripped",
			body:    `{"type":"error","error":{"type":"invalid_request_error","message":"Bedrock error message: The model returned the following errors: tools.0.custom.input_schema: input_schema does not support oneOf, allOf, or anyOf at the top level (request id: 20261224111410)"}}`,
			wantMsg: "tools.0.custom.input_schema: input_schema does not support oneOf, allOf, or anyOf at the top level",
		},
		{
			name:    "exact invalid request parameters error",
			body:    `{"type":"error","error":{"type":"invalid_request_error","message":"Invalid request parameters"}}`,
			wantMsg: "Invalid request parameters",
		},
		{
			name:    "invalid request parameters with upstream request id stripped",
			body:    `{"type":"error","error":{"type":"invalid_request_error","message":"Invalid request parameters (request id: 20261224111410)"}}`,
			wantMsg: "Invalid request parameters",
		},
		{
			name:    "standard anthropic image processing error",
			body:    `{"type":"error","error":{"type":"invalid_request_error","message":"Could not process image"}}`,
			wantMsg: "Could not process image",
		},
		{
			name:    "bedrock prefixed image processing error stripped",
			body:    `{"type":"error","error":{"type":"invalid_request_error","message":"Bedrock error message: The model returned the following errors: Could not process image (request id: 20261224111410)"}}`,
			wantMsg: "Could not process image",
		},
	}

	for _, tc := range whitelistedCases {
		t.Run(tc.name, func(t *testing.T) {
			original := pureClaudeUpstreamError(t, http.StatusBadRequest, tc.body)
			c := pureClaudeContext(true)
			c.Set(common.RequestIdKey, "20261224120000localreqid")
			sanitized := PreparePureClaudeErrorResponse(c, original, types.RelayFormatClaude)
			require.NotSame(t, original, sanitized)
			assert.Equal(t, http.StatusBadRequest, sanitized.StatusCode)
			assert.True(t, sanitized.IncludeRequestIdInBody(), "whitelisted error must include request_id in body")

			claudeErr := sanitized.ToClaudeError()
			assert.Equal(t, "invalid_request_error", claudeErr.Type)
			assert.Equal(t, tc.wantMsg+" (request id: 20261224120000localreqid)", claudeErr.Message)
			assert.NotContains(t, claudeErr.Message, "Bedrock")
			assert.NotContains(t, claudeErr.Message, "20261224111410")

			respBody := ClaudeErrorResponseBody(sanitized, "req_01TEST123")
			assert.Equal(t, "error", respBody["type"])
			assert.Equal(t, "req_01TEST123", respBody["request_id"])
			assert.Equal(t, claudeErr, respBody["error"])
		})
	}

	nonWhitelistedCases := []struct {
		name        string
		status      int
		body        string
		wantMessage string
		wantType    string
	}{
		{
			name:        "400 non-signature error stays generic without request_id",
			status:      http.StatusBadRequest,
			body:        `{"type":"error","error":{"type":"invalid_request_error","message":"Bedrock error message: ValidationException: Invalid input"}}`,
			wantMessage: "请求失败，请稍后重试",
			wantType:    "invalid_request_error",
		},
		{
			name:        "400 invalid request parameters with extra upstream detail stays generic",
			status:      http.StatusBadRequest,
			body:        `{"type":"error","error":{"type":"invalid_request_error","message":"Invalid request parameters: kiro internal failure"}}`,
			wantMessage: "请求失败，请稍后重试",
			wantType:    "invalid_request_error",
		},
		{
			name:        "400 image error with extra upstream detail stays generic",
			status:      http.StatusBadRequest,
			body:        `{"type":"error","error":{"type":"invalid_request_error","message":"Could not process image: kiro proxy failure"}}`,
			wantMessage: "请求失败，请稍后重试",
			wantType:    "invalid_request_error",
		},
		{
			name:        "500 containing image error does not match status whitelist",
			status:      http.StatusInternalServerError,
			body:        `{"type":"error","error":{"type":"api_error","message":"Could not process image"}}`,
			wantMessage: "上游服务暂时不可用，请稍后重试",
			wantType:    "api_error",
		},
		{
			name:        "500 containing invalid request parameters does not match status whitelist",
			status:      http.StatusInternalServerError,
			body:        `{"type":"error","error":{"type":"api_error","message":"Invalid request parameters"}}`,
			wantMessage: "上游服务暂时不可用，请稍后重试",
			wantType:    "api_error",
		},
		{
			name:        "500 containing tool schema keyword does not match status whitelist",
			status:      http.StatusInternalServerError,
			body:        `{"type":"error","error":{"type":"api_error","message":"tools.0.custom.input_schema: input_schema does not support oneOf, allOf, or anyOf at the top level"}}`,
			wantMessage: "上游服务暂时不可用，请稍后重试",
			wantType:    "api_error",
		},
		{
			name:        "500 containing signature keyword does not match status whitelist",
			status:      http.StatusInternalServerError,
			body:        `{"type":"error","error":{"type":"api_error","message":"messages.1.content.0: Invalid ` + "`signature`" + ` in ` + "`thinking`" + ` block"}}`,
			wantMessage: "上游服务暂时不可用，请稍后重试",
			wantType:    "api_error",
		},
		{
			name:        "404 error stays generic without request_id",
			status:      http.StatusNotFound,
			body:        pureClaudeErr404Body,
			wantMessage: "该模型当前不可用，请更换模型或稍后重试",
			wantType:    "not_found_error",
		},
	}

	for _, tc := range nonWhitelistedCases {
		t.Run(tc.name, func(t *testing.T) {
			original := pureClaudeUpstreamError(t, tc.status, tc.body)
			c := pureClaudeContext(true)
			c.Set(common.RequestIdKey, "20261224120000localreqid")
			sanitized := PreparePureClaudeErrorResponse(c, original, types.RelayFormatClaude)
			require.NotSame(t, original, sanitized)
			assert.Equal(t, tc.status, sanitized.StatusCode)
			assert.False(t, sanitized.IncludeRequestIdInBody(), "non-whitelisted error must NOT include request_id in body")

			claudeErr := sanitized.ToClaudeError()
			assert.Equal(t, tc.wantType, claudeErr.Type)
			assert.Equal(t, tc.wantMessage+" (request id: 20261224120000localreqid)", claudeErr.Message)
			assert.NotContains(t, claudeErr.Message, "202612141041391937300068268d9d6XBmZqkOT")

			respBody := ClaudeErrorResponseBody(sanitized, "req_01TEST123")
			_, hasReqID := respBody["request_id"]
			assert.False(t, hasReqID, "non-whitelisted error response body must not have request_id")
		})
	}
}

func TestPreparePureClaudeErrorResponseAppendsPlatformRequestIDToLocalSchemaError(t *testing.T) {
	c := pureClaudeContext(true)
	c.Set(common.RequestIdKey, "20261224120000schemaid")
	common.SetContextKey(c, constant.ContextKeyPureClaudeJSONSchema, testJSONSchema())
	upstreamText := `{"customer":"张三","secret":"upstream-only"}`
	claudeResponse := &dto.ClaudeResponse{
		Content: []dto.ClaudeMediaMessage{{Type: dto.ContentTypeText, Text: &upstreamText}},
	}
	rewritten, apiErr := pureClaudeEnforceJSONSchemaNonStream(c, claudeResponse)
	require.False(t, rewritten)
	require.NotNil(t, apiErr)

	final := PreparePureClaudeErrorResponse(c, apiErr, types.RelayFormatClaude)
	require.NotSame(t, apiErr, final)
	assert.Equal(t, http.StatusBadGateway, final.StatusCode)
	assert.False(t, final.IncludeRequestIdInBody())
	assert.Equal(t, pureClaudeJSONSchemaInvalidMessage+" (request id: 20261224120000schemaid)", final.ToClaudeError().Message)
	// Original error is not mutated.
	assert.Equal(t, pureClaudeJSONSchemaInvalidMessage, apiErr.ToClaudeError().Message)
}
