package claude

import (
	"fmt"
	"net/http"
	"regexp"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
)

// pureClaudeInternalResponseHeaders lists the upstream response headers that
// expose the Kiro-backed upstream's internal routing / software details. They
// must not be forwarded to clients on a channel whose pure_claude switch is on.
// Matching is case-insensitive.
//
// Ordinary request-id headers (X-Request-Id, X-Api-Request-Id,
// X-Client-Request-Id) are deliberately NOT in this list and stay untouched.
// new-api's own X-Oneapi-Request-Id response header is also preserved on purpose:
// it is written by middleware/request-id.go as a local request id, not upstream
// internal information (the upstream's identically named header is already
// filtered by the pre-existing ShouldCopyUpstreamHeader logic).
var pureClaudeInternalResponseHeaders = []string{
	"X-Routing-Group",
	"X-Routing-Priority",
	"X-Routing-Source",
	"X-New-Api-Version",
}

// IsPureClaudeInternalResponseHeader reports whether name is one of the headers
// stripped on pure_claude channels (case-insensitive).
func IsPureClaudeInternalResponseHeader(name string) bool {
	trimmed := strings.TrimSpace(name)
	for _, internal := range pureClaudeInternalResponseHeaders {
		if strings.EqualFold(trimmed, internal) {
			return true
		}
	}
	return false
}

// StripPureClaudeInternalHeaders removes the internal headers from header in
// place. It matches each key case-insensitively, so non-canonical keys still
// get removed.
func StripPureClaudeInternalHeaders(header http.Header) {
	if header == nil {
		return
	}
	for key := range header {
		if IsPureClaudeInternalResponseHeader(key) {
			delete(header, key)
		}
	}
}

// SanitizePureClaudeResponseHeaders strips upstream internal headers from the
// upstream response (before the non-streaming path copies them to the client)
// and from headers already placed on the client response by middleware.
// new-api's own X-Oneapi-Request-Id is NOT stripped: it is a local request id,
// not upstream internal information.
func SanitizePureClaudeResponseHeaders(c *gin.Context, resp *http.Response) {
	if resp != nil {
		StripPureClaudeInternalHeaders(resp.Header)
	}
	if c != nil && c.Writer != nil {
		StripPureClaudeInternalHeaders(c.Writer.Header())
	}
}

// ApplyPureClaudeResponseSanitization applies the response-side protection when
// the channel's pure_claude switch is on. When the switch is off it is a no-op,
// so every other channel keeps its existing pass-through behaviour byte-for-byte.
func ApplyPureClaudeResponseSanitization(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) {
	if info == nil || !info.ChannelSetting.PureClaude {
		return
	}
	SanitizePureClaudeResponseHeaders(c, resp)
}

// IsPureClaudeRequest reports whether the currently selected channel for this
// request has the pure_claude switch on. SetupContextForSelectedChannel writes
// the selected channel's settings into the gin context on every attempt (and
// refreshes them on retry), so reading them at error-response time reflects the
// channel that produced the error.
func IsPureClaudeRequest(c *gin.Context) bool {
	if c == nil {
		return false
	}
	settings, ok := common.GetContextKeyType[dto.ChannelSettings](c, constant.ContextKeyChannelSetting)
	if !ok {
		return false
	}
	return settings.PureClaude
}

// IsUpstreamDerivedError reports whether err carries an upstream error payload
// rather than an error new-api generated locally (quota, validation, ...).
// Errors built from an upstream response body are ErrorTypeOpenAIError (non-2xx
// responses via RelayErrorHandler) or ErrorTypeClaudeError (error frames inside
// a 200 stream).
func IsUpstreamDerivedError(err *types.NewAPIError) bool {
	if err == nil {
		return false
	}
	// Errors explicitly marked as generated locally by new-api (e.g. the
	// structured-output validation 502) reuse the Claude error envelope but are
	// not derived from an upstream payload; they keep their own message.
	if err.IsLocalError() {
		return false
	}
	switch err.GetErrorType() {
	case types.ErrorTypeOpenAIError, types.ErrorTypeClaudeError:
		return true
	default:
		return false
	}
}

// PureClaudePublicErrorMessage returns the client-facing message for an upstream
// error on a pure_claude channel. It deliberately carries no upstream group
// names, prices, channel names, software names or request ids.
func PureClaudePublicErrorMessage(statusCode int) string {
	switch {
	case statusCode == http.StatusNotFound:
		return "该模型当前不可用，请更换模型或稍后重试"
	case statusCode >= 500 && statusCode <= 599:
		return "上游服务暂时不可用，请稍后重试"
	default:
		return "请求失败，请稍后重试"
	}
}

// PureClaudePublicErrorType maps an upstream status code to a generic,
// Anthropic-style error type that reveals nothing about the upstream.
func PureClaudePublicErrorType(statusCode int) string {
	switch {
	case statusCode == http.StatusNotFound:
		return "not_found_error"
	case statusCode >= 500 && statusCode <= 599:
		return "api_error"
	default:
		return "invalid_request_error"
	}
}

type pureClaudeUpstreamErrorWhitelistRule struct {
	statusCode int
	keywords   []string
	extract    func(raw string) (string, bool)
}

var pureClaudeSignatureErrorRe = regexp.MustCompile(
	`(?:(messages\.\d+\.content\.\d+):\s*)?(Invalid ` + "`signature`" + ` in ` + "`(?:thinking|redacted_thinking)`" + ` block)`,
)

var pureClaudeToolSchemaErrorRe = regexp.MustCompile(
	`(?:(tools\.\d+(?:\.[a-zA-Z0-9_]+)*\.input_schema):\s*)?(input_schema does not support [A-Za-z0-9_,\s` + "`" + `'"\-\.]+)`,
)

var pureClaudeInvalidRequestParametersRe = regexp.MustCompile(
	`^Invalid request parameters(?:\s*\(request id:\s*[^)]+\))?$`,
)

var pureClaudeImageErrorRe = regexp.MustCompile(
	`(?i)(?:^|:\s*)(Could not process image)\.?(?:\s*\(request id:\s*[^)]+\))?$`,
)

// pureClaudeUpstreamErrorWhitelist lists upstream errors that are allowed to
// pass through pure_claude sanitization as canonical Anthropic errors with
// request_id in the body. Every rule requires BOTH an exact HTTP status code
// match AND a keyword match, and extracts only the clean official message so
// upstream wrapper text (e.g. "Bedrock error message: ...") can never leak.
var pureClaudeUpstreamErrorWhitelist = []pureClaudeUpstreamErrorWhitelistRule{
	{
		statusCode: http.StatusBadRequest,
		keywords: []string{
			"Invalid `signature` in `thinking` block",
			"Invalid `signature` in `redacted_thinking` block",
		},
		extract: extractPureClaudeSignatureErrorMessage,
	},
	{
		statusCode: http.StatusBadRequest,
		keywords: []string{
			"input_schema does not support",
		},
		extract: extractPureClaudeToolSchemaErrorMessage,
	},
	{
		statusCode: http.StatusBadRequest,
		keywords: []string{
			"Invalid request parameters",
		},
		extract: extractPureClaudeInvalidRequestParametersMessage,
	},
	{
		statusCode: http.StatusBadRequest,
		keywords: []string{
			"Could not process image",
		},
		extract: extractPureClaudeImageErrorMessage,
	},
}

func extractPureClaudeSignatureErrorMessage(raw string) (string, bool) {
	matches := pureClaudeSignatureErrorRe.FindStringSubmatch(raw)
	if len(matches) < 3 {
		return "", false
	}
	if matches[1] != "" {
		return matches[1] + ": " + matches[2], true
	}
	return matches[2], true
}

func extractPureClaudeToolSchemaErrorMessage(raw string) (string, bool) {
	matches := pureClaudeToolSchemaErrorRe.FindStringSubmatch(raw)
	if len(matches) < 3 {
		return "", false
	}
	detail := strings.TrimSpace(matches[2])
	if detail == "" {
		return "", false
	}
	lower := strings.ToLower(detail)
	for _, forbidden := range []string{"bedrock", "kiro", "amazonaws", "codewhisperer"} {
		if strings.Contains(lower, forbidden) {
			return "", false
		}
	}
	if matches[1] != "" {
		return matches[1] + ": " + detail, true
	}
	return detail, true
}

func extractPureClaudeInvalidRequestParametersMessage(raw string) (string, bool) {
	if !pureClaudeInvalidRequestParametersRe.MatchString(strings.TrimSpace(raw)) {
		return "", false
	}
	return "Invalid request parameters", true
}

func extractPureClaudeImageErrorMessage(raw string) (string, bool) {
	if !pureClaudeImageErrorRe.MatchString(strings.TrimSpace(raw)) {
		return "", false
	}
	return "Could not process image", true
}

func matchPureClaudeUpstreamErrorWhitelist(apiErr *types.NewAPIError) (string, bool) {
	if apiErr == nil {
		return "", false
	}
	raw := strings.TrimSpace(apiErr.Error())
	if raw == "" {
		return "", false
	}
	for _, rule := range pureClaudeUpstreamErrorWhitelist {
		if apiErr.StatusCode != rule.statusCode {
			continue
		}
		matchedKeyword := false
		for _, kw := range rule.keywords {
			if strings.Contains(raw, kw) {
				matchedKeyword = true
				break
			}
		}
		if !matchedKeyword {
			continue
		}
		if msg, ok := rule.extract(raw); ok {
			return msg, true
		}
	}
	return "", false
}

func appendPureClaudePlatformRequestID(message, requestID string) string {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return message
	}
	suffix := fmt.Sprintf("(request id: %s)", requestID)
	if strings.Contains(message, suffix) {
		return message
	}
	return common.MessageWithRequestId(message, requestID)
}

func cloneLocalClaudeErrorWithRequestID(apiErr *types.NewAPIError, requestID string) *types.NewAPIError {
	if apiErr == nil || !apiErr.IsLocalError() || apiErr.GetErrorType() != types.ErrorTypeClaudeError {
		return apiErr
	}
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return apiErr
	}
	claudeErr := apiErr.ToClaudeError()
	updatedMsg := appendPureClaudePlatformRequestID(claudeErr.Message, requestID)
	opts := []types.NewAPIErrorOptions{types.ErrOptionWithLocalError()}
	if types.IsSkipRetryError(apiErr) {
		opts = append(opts, types.ErrOptionWithSkipRetry())
	}
	if apiErr.IncludeRequestIdInBody() {
		opts = append(opts, types.ErrOptionWithRequestIdInBody())
	}
	return types.WithClaudeError(types.ClaudeError{
		Type:    claudeErr.Type,
		Message: updatedMsg,
	}, apiErr.StatusCode, opts...)
}

// PureClaudePublicError builds the client-facing replacement for an upstream
// error on a pure_claude channel without a platform request ID suffix.
func PureClaudePublicError(apiErr *types.NewAPIError, relayFormat types.RelayFormat) *types.NewAPIError {
	return pureClaudePublicErrorWithRequestID(apiErr, relayFormat, "")
}

// pureClaudePublicErrorWithRequestID builds the client-facing replacement for
// an upstream error on a pure_claude channel. Whitelisted upstream errors
// (matched by status code + keyword, e.g. 400 invalid thinking signature) pass
// through with their canonical Anthropic message and request_id in the body;
// every other upstream error gets a generic Chinese message with no top-level
// request_id. When requestID is non-empty, the local platform request ID is
// appended to the client-facing message so support can look up the request in
// logs while still keeping upstream internals hidden. The original *NewAPIError
// is NOT modified.
func pureClaudePublicErrorWithRequestID(apiErr *types.NewAPIError, relayFormat types.RelayFormat, requestID string) *types.NewAPIError {
	if apiErr == nil {
		return nil
	}
	status := apiErr.StatusCode
	if whitelistedMsg, ok := matchPureClaudeUpstreamErrorWhitelist(apiErr); ok {
		msg := appendPureClaudePlatformRequestID(whitelistedMsg, requestID)
		if relayFormat == types.RelayFormatClaude {
			return types.WithClaudeError(types.ClaudeError{
				Type:    PureClaudePublicErrorType(status),
				Message: msg,
			}, status,
				types.ErrOptionWithLocalError(),
				types.ErrOptionWithRequestIdInBody(),
			)
		}
		return types.WithOpenAIError(types.OpenAIError{
			Message: msg,
			Type:    PureClaudePublicErrorType(status),
			Code:    string(types.ErrorCodeBadResponseStatusCode),
		}, status,
			types.ErrOptionWithLocalError(),
			types.ErrOptionWithRequestIdInBody(),
		)
	}
	message := appendPureClaudePlatformRequestID(PureClaudePublicErrorMessage(status), requestID)
	if relayFormat == types.RelayFormatClaude {
		return types.WithClaudeError(types.ClaudeError{
			Type:    PureClaudePublicErrorType(status),
			Message: message,
		}, status)
	}
	return types.WithOpenAIError(types.OpenAIError{
		Message: message,
		Type:    string(types.ErrorTypeUpstreamError),
		Code:    string(types.ErrorCodeBadResponseStatusCode),
	}, status)
}

// ClaudeErrorResponseBody builds the client-facing JSON body for Claude-format
// relay errors. It keeps the existing {"type":"error","error":...} envelope;
// errors marked with ErrOptionWithRequestIdInBody (the signature-guard 400)
// also carry the local request id at the top level.
func ClaudeErrorResponseBody(apiErr *types.NewAPIError, requestId string) gin.H {
	body := gin.H{"type": "error"}
	if apiErr == nil {
		return body
	}
	body["error"] = apiErr.ToClaudeError()
	if apiErr.IncludeRequestIdInBody() {
		body["request_id"] = requestId
	}
	return body
}

// PreparePureClaudeErrorResponse is the single entry point for the final
// client-facing error write. On a pure_claude channel it:
//   - removes the internal headers already queued on the client response,
//   - for local Claude-envelope errors, returns a non-mutating copy with the
//     platform request ID appended to the message, and
//   - for errors derived from an upstream payload, returns a sanitized
//     replacement with the same status code, platform request ID suffix, and
//     either the whitelisted canonical message or a generic Chinese message.
//
// The original error is never mutated. Off a pure_claude channel, the original
// error is returned unchanged.
func PreparePureClaudeErrorResponse(c *gin.Context, apiErr *types.NewAPIError, relayFormat types.RelayFormat) *types.NewAPIError {
	if apiErr == nil {
		return nil
	}
	if !IsPureClaudeRequest(c) {
		return apiErr
	}
	if c != nil && c.Writer != nil {
		StripPureClaudeInternalHeaders(c.Writer.Header())
	}
	platformRequestID := ""
	if c != nil {
		platformRequestID = strings.TrimSpace(c.GetString(common.RequestIdKey))
	}
	if !IsUpstreamDerivedError(apiErr) {
		return cloneLocalClaudeErrorWithRequestID(apiErr, platformRequestID)
	}
	// Keep the complete upstream error (message / code / status) in the admin
	// log before the client-facing copy replaces it. The relay loop has already
	// recorded it in the error log table (processChannelError) and decided retry
	// on the original; this line makes the original visible in the server log
	// even when the DB error log is disabled.
	logger.LogError(c, fmt.Sprintf(
		"pure_claude upstream error: status_code=%d error_code=%s message=%s",
		apiErr.StatusCode, apiErr.GetErrorCode(), apiErr.Error(),
	))
	return pureClaudePublicErrorWithRequestID(apiErr, relayFormat, platformRequestID)
}
