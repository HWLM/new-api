package claude

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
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

func signatureGuardInfo(mode string) *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{
		OriginModelName: "claude-opus-4-8",
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelId:         42,
			UpstreamModelName: "claude-opus-4-8",
			ChannelSetting: dto.ChannelSettings{
				PureClaude:     true,
				SignatureGuard: mode,
			},
		},
	}
}

func signatureGuardContext(requestID string) *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Request.Header.Set("anthropic-version", "2023-06-01")
	if requestID != "" {
		c.Set(common.RequestIdKey, requestID)
	}
	return c
}

func captureSignatureGuardLogs(t *testing.T) (infoBuffer, warnBuffer *bytes.Buffer) {
	t.Helper()
	infoBuffer = &bytes.Buffer{}
	warnBuffer = &bytes.Buffer{}
	common.LogWriterMu.Lock()
	oldWriter := gin.DefaultWriter
	oldErrorWriter := gin.DefaultErrorWriter
	gin.DefaultWriter = infoBuffer
	gin.DefaultErrorWriter = warnBuffer
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultWriter = oldWriter
		gin.DefaultErrorWriter = oldErrorWriter
		common.LogWriterMu.Unlock()
	})
	return infoBuffer, warnBuffer
}

func thinkingContentBlock(signature any, includeSignature bool) map[string]any {
	block := map[string]any{
		"type":     "thinking",
		"thinking": "some private reasoning",
	}
	if includeSignature {
		block["signature"] = signature
	}
	return block
}

func signatureRequest(messages ...dto.ClaudeMessage) *dto.ClaudeRequest {
	// Claude 4.6+ rejects trailing assistant prefill; append a follow-up user turn
	// so multi-turn thinking-signature replay tests represent valid conversations
	// while keeping all prior message indices unchanged.
	if len(messages) > 0 && strings.EqualFold(messages[len(messages)-1].Role, "assistant") {
		messages = append(messages, userSignatureMessage())
	}
	return &dto.ClaudeRequest{
		Model:    "claude-opus-4-8",
		Messages: messages,
	}
}

func userSignatureMessage() dto.ClaudeMessage {
	return dto.ClaudeMessage{Role: "user", Content: "hello"}
}

func assistantSignatureMessage(blocks ...any) dto.ClaudeMessage {
	return dto.ClaudeMessage{Role: "assistant", Content: blocks}
}

func encodedSignatureOfLen(t *testing.T, length int, firstByte byte) string {
	t.Helper()
	decoded := make([]byte, length)
	decoded[0] = firstByte
	if length > 1 {
		decoded[1] = 0x01
	}
	for i := 2; i < length; i++ {
		decoded[i] = byte(i % 251)
	}
	return base64.StdEncoding.EncodeToString(decoded)
}

func signatureGuardErrorMessage(messageIndex, blockIndex int) string {
	return "messages." + itoa(messageIndex) + ".content." + itoa(blockIndex) + ": Invalid `signature` in `thinking` block"
}

func itoa(value int) string {
	if value == 0 {
		return "0"
	}
	digits := make([]byte, 0, 8)
	for value > 0 {
		digits = append([]byte{byte('0' + value%10)}, digits...)
		value /= 10
	}
	return string(digits)
}

// TestPureClaudeSignatureGuardReasonMatrix covers every blocking reason plus
// the soft bad_header case at request level, for enforce mode.
func TestPureClaudeSignatureGuardReasonMatrix(t *testing.T) {
	cases := []struct {
		name           string
		block          map[string]any
		wantReason     string
		wantError      bool
		wantWarningLog bool
	}{
		{
			name:           "missing signature field",
			block:          thinkingContentBlock(nil, false),
			wantReason:     pureClaudeSignatureGuardReasonMissing,
			wantError:      true,
			wantWarningLog: true,
		},
		{
			name:           "signature not a string",
			block:          thinkingContentBlock(12345, true),
			wantReason:     pureClaudeSignatureGuardReasonMissing,
			wantError:      true,
			wantWarningLog: true,
		},
		{
			name:           "signature empty after trim",
			block:          thinkingContentBlock("   \t ", true),
			wantReason:     pureClaudeSignatureGuardReasonMissing,
			wantError:      true,
			wantWarningLog: true,
		},
		{
			name:           "not base64",
			block:          thinkingContentBlock("fake-secret-signature-value", true),
			wantReason:     pureClaudeSignatureGuardReasonNotBase64,
			wantError:      true,
			wantWarningLog: true,
		},
		{
			name:           "too short after decode",
			block:          thinkingContentBlock(base64.StdEncoding.EncodeToString([]byte{0x08, 0x01, 0x02}), true),
			wantReason:     pureClaudeSignatureGuardReasonTooShort,
			wantError:      true,
			wantWarningLog: true,
		},
		{
			name:           "bad protobuf header is soft in enforce",
			block:          thinkingContentBlock(encodedSignatureOfLen(t, 64, 0x09), true),
			wantReason:     pureClaudeSignatureGuardReasonBadHeader,
			wantError:      false,
			wantWarningLog: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			infoBuffer, warnBuffer := captureSignatureGuardLogs(t)
			c := signatureGuardContext("")
			request := signatureRequest(
				userSignatureMessage(),
				assistantSignatureMessage(tc.block),
			)
			result, err := (&Adaptor{}).ConvertClaudeRequest(c, signatureGuardInfo(pureClaudeSignatureGuardModeEnforce), request)

			logText := warnBuffer.String()
			assert.Contains(t, logText, "pure_claude signature guard hit")
			assert.Contains(t, logText, "channel_id=42")
			assert.Contains(t, logText, "model=claude-opus-4-8")
			assert.Contains(t, logText, "mode=enforce")
			assert.Contains(t, logText, "reason="+tc.wantReason)
			assert.Contains(t, logText, "message_index=1")
			assert.Contains(t, logText, "block_index=0")
			assert.Contains(t, logText, "signature_len=")
			assert.NotContains(t, logText, "fake-secret-signature-value")
			assert.Empty(t, infoBuffer.String())

			if !tc.wantError {
				require.NoError(t, err)
				assert.Same(t, request, result)
				return
			}
			require.Error(t, err)
			apiErr, ok := err.(*types.NewAPIError)
			require.True(t, ok, "expected *types.NewAPIError, got %T", err)
			assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
			assert.True(t, apiErr.IsLocalError())
			assert.False(t, IsUpstreamDerivedError(apiErr))
			assert.True(t, apiErr.IncludeRequestIdInBody())
			assert.True(t, types.IsSkipRetryError(apiErr))
			claudeErr := apiErr.ToClaudeError()
			assert.Equal(t, "invalid_request_error", claudeErr.Type)
			assert.Equal(t, signatureGuardErrorMessage(1, 0), claudeErr.Message)
		})
	}
}

// TestPureClaudeSignatureGuardTooLongDecodedReason covers too_long at the
// decoded-byte classifier level. The 200,000-char encoded precheck in the
// request path makes a >1 MiB decoded signature unreachable directly.
func TestPureClaudeSignatureGuardTooLongDecodedReason(t *testing.T) {
	assert.Equal(t, pureClaudeSignatureGuardReasonTooLong,
		pureClaudeSignatureDecodedReason(make([]byte, pureClaudeSignatureGuardMaxDecodedBytes+1)))
	assert.Equal(t, pureClaudeSignatureGuardReasonTooShort,
		pureClaudeSignatureDecodedReason(make([]byte, pureClaudeSignatureGuardMinDecodedBytes-1)))
	assert.Equal(t, pureClaudeSignatureGuardReasonBadHeader,
		pureClaudeSignatureDecodedReason(append([]byte{0x09}, make([]byte, 63)...)))
	assert.Equal(t, "", pureClaudeSignatureDecodedReason(append([]byte{0x08, 0x01}, make([]byte, 62)...)))
	assert.Equal(t, "", pureClaudeSignatureDecodedReason(append([]byte{0x12, 0x02}, make([]byte, 62)...)))
}

func TestPureClaudeSignatureGuardEncodedLengthLimit(t *testing.T) {
	reason, length := pureClaudeSignatureBlockReason(pureClaudeSignatureBlock{
		blockType: "thinking",
		signature: strings.Repeat("A", pureClaudeSignatureGuardMaxEncodedChars+1),
		present:   true,
		isString:  true,
	})
	assert.Equal(t, pureClaudeSignatureGuardReasonTooLong, reason)
	assert.Equal(t, pureClaudeSignatureGuardMaxEncodedChars+1, length)
}

// TestSignatureGuardMessagePreservedAndUpstreamStillMasked locks the masking
// boundary: the local signature-guard message keeps messages.N.content.M
// intact, while upstream-derived error messages still go through
// MaskSensitiveInfo.
func TestSignatureGuardMessagePreservedAndUpstreamStillMasked(t *testing.T) {
	local := pureClaudeSignatureGuardError(1, 0)
	localClaude := local.ToClaudeError()
	assert.Equal(t, signatureGuardErrorMessage(1, 0), localClaude.Message)
	localOpenAI := local.ToOpenAIError()
	assert.Equal(t, signatureGuardErrorMessage(1, 0), localOpenAI.Message)

	upstream := types.WithOpenAIError(types.OpenAIError{
		Message: "dial upstream host api.example.com failed",
		Type:    string(types.ErrorTypeUpstreamError),
		Code:    string(types.ErrorCodeBadResponseStatusCode),
	}, http.StatusBadGateway)
	upstreamClaude := upstream.ToClaudeError()
	assert.NotContains(t, upstreamClaude.Message, "api.example.com")
	assert.Contains(t, upstreamClaude.Message, "***")
	upstreamOpenAI := upstream.ToOpenAIError()
	assert.NotContains(t, upstreamOpenAI.Message, "api.example.com")
	assert.Contains(t, upstreamOpenAI.Message, "***")
}

// TestPureClaudeSignatureGuardValidSignaturesPass locks the accepting case:
// valid StdEncoding and unpadded RawStdEncoding signatures pass with no error
// and no log.
func TestPureClaudeSignatureGuardValidSignaturesPass(t *testing.T) {
	padded := encodedSignatureOfLen(t, 64, 0x08)
	unpadded := strings.TrimRight(padded, "=")
	require.NotEqual(t, padded, unpadded)
	for _, tc := range []struct {
		name      string
		signature string
	}{
		{name: "std encoding", signature: padded},
		{name: "raw std encoding without padding", signature: unpadded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			infoBuffer, warnBuffer := captureSignatureGuardLogs(t)
			request := signatureRequest(
				userSignatureMessage(),
				assistantSignatureMessage(thinkingContentBlock(tc.signature, true)),
			)
			_, err := (&Adaptor{}).ConvertClaudeRequest(signatureGuardContext(""), signatureGuardInfo(pureClaudeSignatureGuardModeEnforce), request)
			require.NoError(t, err)
			assert.Empty(t, infoBuffer.String())
			assert.Empty(t, warnBuffer.String())
		})
	}
}

// TestPureClaudeSignatureGuardObserveLogsAndForwards covers observe mode: the
// hit is logged at info level with reason/indices and the request continues
// (even identity_override runs afterwards).
func TestPureClaudeSignatureGuardObserveLogsAndForwards(t *testing.T) {
	infoBuffer, warnBuffer := captureSignatureGuardLogs(t)
	info := signatureGuardInfo(pureClaudeSignatureGuardModeObserve)
	info.ChannelSetting.IdentityOverride = true
	request := signatureRequest(
		userSignatureMessage(),
		assistantSignatureMessage(thinkingContentBlock("not-base64***", true)),
	)
	result, err := (&Adaptor{}).ConvertClaudeRequest(signatureGuardContext(""), info, request)
	require.NoError(t, err)
	assert.Same(t, request, result)

	logText := infoBuffer.String()
	assert.Contains(t, logText, "pure_claude signature guard hit")
	assert.Contains(t, logText, "mode=observe")
	assert.Contains(t, logText, "reason=not_base64")
	assert.Contains(t, logText, "message_index=1")
	assert.Contains(t, logText, "block_index=0")
	assert.Contains(t, logText, "channel_id=42")
	assert.Contains(t, logText, "model=claude-opus-4-8")
	assert.Empty(t, warnBuffer.String())
	// Observe continues normal request preparation.
	blocks := request.ParseSystem()
	require.Len(t, blocks, 1)
	assert.Equal(t, pureClaudeIdentityInstruction, blocks[0].GetText())
}

// TestPureClaudeSignatureGuardOffDoesNotCheck covers off/default/unknown values
// and pure_claude=false: no error, no log.
func TestPureClaudeSignatureGuardOffDoesNotCheck(t *testing.T) {
	cases := []struct {
		name            string
		mode            string
		pureClaude      bool
	}{
		{name: "empty default", mode: "", pureClaude: true},
		{name: "off", mode: "off", pureClaude: true},
		{name: "unknown", mode: "block", pureClaude: true},
		{name: "pure_claude off", mode: pureClaudeSignatureGuardModeEnforce, pureClaude: false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			infoBuffer, warnBuffer := captureSignatureGuardLogs(t)
			info := signatureGuardInfo(tc.mode)
			info.ChannelSetting.PureClaude = tc.pureClaude
			request := signatureRequest(
				userSignatureMessage(),
				assistantSignatureMessage(thinkingContentBlock(nil, false)),
			)
			_, err := (&Adaptor{}).ConvertClaudeRequest(signatureGuardContext(""), info, request)
			require.NoError(t, err)
			assert.Empty(t, infoBuffer.String())
			assert.Empty(t, warnBuffer.String())
		})
	}
}

// TestPureClaudeSignatureGuardIgnoresRedactedThinkingData verifies
// redacted_thinking.data is never checked (official accepts non-base64 data).
func TestPureClaudeSignatureGuardIgnoresRedactedThinkingData(t *testing.T) {
	for _, mode := range []string{pureClaudeSignatureGuardModeObserve, pureClaudeSignatureGuardModeEnforce} {
		t.Run(mode, func(t *testing.T) {
			infoBuffer, warnBuffer := captureSignatureGuardLogs(t)
			request := signatureRequest(
				userSignatureMessage(),
				assistantSignatureMessage(
					map[string]any{"type": "redacted_thinking", "data": "not-valid-base64!!!"},
				),
			)
			_, err := (&Adaptor{}).ConvertClaudeRequest(signatureGuardContext(""), signatureGuardInfo(mode), request)
			require.NoError(t, err)
			assert.Empty(t, infoBuffer.String())
			assert.Empty(t, warnBuffer.String())
		})
	}
}

// TestPureClaudeSignatureGuardIndexesSecondAssistantSecondBlock locks the
// actual messages/content array indices in both the error message and the log.
func TestPureClaudeSignatureGuardIndexesSecondAssistantSecondBlock(t *testing.T) {
	infoBuffer, warnBuffer := captureSignatureGuardLogs(t)
	valid := encodedSignatureOfLen(t, 64, 0x08)
	request := signatureRequest(
		userSignatureMessage(),
		assistantSignatureMessage(thinkingContentBlock(valid, true)),
		userSignatureMessage(),
		assistantSignatureMessage(
			map[string]any{"type": "text", "text": "final answer"},
			thinkingContentBlock(nil, false),
		),
	)
	_, err := (&Adaptor{}).ConvertClaudeRequest(signatureGuardContext(""), signatureGuardInfo(pureClaudeSignatureGuardModeEnforce), request)
	require.Error(t, err)
	apiErr, ok := err.(*types.NewAPIError)
	require.True(t, ok)
	require.NotNil(t, apiErr)
	assert.Equal(t, http.StatusBadRequest, apiErr.StatusCode)
	assert.Equal(t, signatureGuardErrorMessage(3, 1), apiErr.ToClaudeError().Message)

	logText := warnBuffer.String()
	assert.Contains(t, logText, "message_index=3")
	assert.Contains(t, logText, "block_index=1")
	assert.Empty(t, infoBuffer.String())
}

// TestPureClaudeSignatureGuardEnforceBeforeIdentityOverride verifies the guard
// fires before the identity instruction is appended and the request stops.
func TestPureClaudeSignatureGuardEnforceBeforeIdentityOverride(t *testing.T) {
	_, _ = captureSignatureGuardLogs(t)
	info := signatureGuardInfo(pureClaudeSignatureGuardModeEnforce)
	info.ChannelSetting.IdentityOverride = true
	request := signatureRequest(
		userSignatureMessage(),
		assistantSignatureMessage(thinkingContentBlock("invalid-fake-signature-for-probe", true)),
	)
	request.System = "caller system"
	_, err := (&Adaptor{}).ConvertClaudeRequest(signatureGuardContext(""), info, request)
	require.Error(t, err)
	assert.Equal(t, "caller system", request.GetStringSystem())
	assert.NotContains(t, request.GetStringSystem(), pureClaudeIdentityInstruction)
}

// TestPureClaudeSignatureGuardEnforceResponseBody locks the client-facing 400
// body: Claude error envelope with the exact official message, top-level
// request_id, and no sanitization replacement.
func TestPureClaudeSignatureGuardEnforceResponseBody(t *testing.T) {
	_, _ = captureSignatureGuardLogs(t)
	request := signatureRequest(
		userSignatureMessage(),
		assistantSignatureMessage(thinkingContentBlock("invalid-fake-signature-for-probe", true)),
	)
	info := signatureGuardInfo(pureClaudeSignatureGuardModeEnforce)
	_, err := (&Adaptor{}).ConvertClaudeRequest(signatureGuardContext(""), info, request)
	require.Error(t, err)
	apiErr, ok := err.(*types.NewAPIError)
	require.True(t, ok)
	require.NotNil(t, apiErr)

	// The relay handler wraps the conversion error with types.NewError; the
	// existing *NewAPIError (local marker, status, message) must survive that.
	wrapped := types.NewError(apiErr, types.ErrorCodeConvertRequestFailed, types.ErrOptionWithSkipRetry())
	assert.Same(t, apiErr, wrapped)
	assert.True(t, wrapped.IsLocalError())
	assert.True(t, wrapped.IncludeRequestIdInBody())

	c := signatureGuardContext("req-signature-guard-1")
	common.SetContextKey(c, constant.ContextKeyChannelSetting, dto.ChannelSettings{PureClaude: true})
	sanitized := PreparePureClaudeErrorResponse(c, apiErr, types.RelayFormatClaude)
	require.NotSame(t, apiErr, sanitized, "local signature-guard error should be cloned when appending platform request id")
	assert.Equal(t, signatureGuardErrorMessage(1, 0), apiErr.ToClaudeError().Message, "original error must remain unmutated")

	body := ClaudeErrorResponseBody(sanitized, "req_01sanitized")
	raw, marshalErr := json.Marshal(body)
	require.NoError(t, marshalErr)

	var parsed map[string]any
	require.NoError(t, json.Unmarshal(raw, &parsed))
	assert.Equal(t, "error", parsed["type"])
	assert.Equal(t, "req_01sanitized", parsed["request_id"])
	errorObj, ok := parsed["error"].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "invalid_request_error", errorObj["type"])
	assert.Equal(t, signatureGuardErrorMessage(1, 0)+" (request id: req-signature-guard-1)", errorObj["message"])
}

// TestPureClaudeSignatureGuardOpenAIFormatNotChecked verifies OpenAI-format
// requests are not checked by the signature guard.
func TestPureClaudeSignatureGuardOpenAIFormatNotChecked(t *testing.T) {
	infoBuffer, warnBuffer := captureSignatureGuardLogs(t)
	request := &dto.GeneralOpenAIRequest{
		Model: "claude-opus-4-8",
		Messages: []dto.Message{
			{Role: "user", Content: "hello"},
			{Role: "assistant", Content: "hi"},
		},
	}
	result, err := (&Adaptor{}).ConvertOpenAIRequest(signatureGuardContext(""), signatureGuardInfo(pureClaudeSignatureGuardModeEnforce), request)
	require.NoError(t, err)
	_, ok := result.(*dto.ClaudeRequest)
	require.True(t, ok)
	assert.Empty(t, infoBuffer.String())
	assert.Empty(t, warnBuffer.String())
}
