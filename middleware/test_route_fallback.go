package middleware

import (
	"fmt"

	"github.com/gin-gonic/gin"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
)

// testRouteErrorFallbackKey holds the optional "original channel failed, retry once
// on test_route_channel_id" marker for normal requests when
// test_route_fallback_on_error is enabled on the original channel.
const (
	testRouteErrorFallbackKey     = "test_route_error_fallback"
	testRouteErrorFallbackUsedKey = "test_route_error_fallback_used"
)

// testRouteChannelLoader allows unit tests to stub channel cache lookups.
var testRouteChannelLoader = model.CacheGetChannel

// testRouteErrorFallback remembers the target channel configured for error
// fallback when a normal request stays on its original channel.
type testRouteErrorFallback struct {
	originalChannelID int
	targetChannelID   int
	triggered         bool
}

// markTestRouteStripThinking marks the redirected test-route target channel ID
// when stripThinking is enabled so the relay layer strips historical assistant
// thinking / redacted_thinking blocks before forwarding to the target channel.
func markTestRouteStripThinking(c *gin.Context, targetChannelID int, stripThinking bool) {
	if stripThinking && targetChannelID > 0 {
		common.SetContextKey(c, constant.ContextKeyTestRouteStripThinkingTargetChannelId, targetChannelID)
	} else {
		common.SetContextKey(c, constant.ContextKeyTestRouteStripThinkingTargetChannelId, 0)
	}
}

// markTestRouteErrorFallback records that a normal (non-test-redirected) request
// on originalChannelID may fall back once to targetChannelID if originalChannelID
// fails with a fallback-eligible upstream error.
func markTestRouteErrorFallback(c *gin.Context, originalChannelID, targetChannelID int) {
	if c == nil || originalChannelID <= 0 || targetChannelID <= 0 || originalChannelID == targetChannelID {
		return
	}
	c.Set(testRouteErrorFallbackKey, testRouteErrorFallback{
		originalChannelID: originalChannelID,
		targetChannelID:   targetChannelID,
	})
}

// ShouldFallbackFromTestRouteTarget reports whether a failure on the redirected
// target channel should send the request back to the original channel:
//   - upstream errors 401 / 403 / 408 / 429 and every 5xx (includes connection
//     errors and timeouts, which surface as 5xx);
//   - channel errors and errors without a valid HTTP status.
//
// Other 4xx (400 invalid request, 404 unknown model, 413 too large, ...) are caused
// by the request itself and would fail on the original channel too, so they are
// returned to the client as-is.
func ShouldFallbackFromTestRouteTarget(err *types.NewAPIError) bool {
	if err == nil {
		return false
	}
	if types.IsChannelError(err) {
		return true
	}
	code := err.StatusCode
	if code < 100 || code > 599 {
		return true
	}
	if code >= 500 {
		return true
	}
	switch code {
	case 401, 403, 408, 429:
		return true
	}
	return false
}

// ShouldFallbackToTestRouteTarget reports whether a failed normal request on its
// original channel should fall back once to its configured test_route_channel_id.
//
// Preconditions:
//   - the request has not already used an error fallback (strictly at most 1 hop);
//   - channelID matches the original channel recorded by redirectToTestRouteChannel;
//   - err qualifies under ShouldFallbackFromTestRouteTarget (5xx, 429, 401/403/408, channel err);
//   - target channel exists, is enabled, supports modelName, and supports request path.
func ShouldFallbackToTestRouteTarget(c *gin.Context, channelID int, modelName string, err *types.NewAPIError) bool {
	if c == nil || channelID <= 0 || UsedTestRouteErrorFallback(c) {
		return false
	}
	marker, ok := getTestRouteErrorFallback(c)
	if !ok || marker.triggered || channelID != marker.originalChannelID {
		return false
	}
	if !ShouldFallbackFromTestRouteTarget(err) {
		return false
	}
	target, loadErr := testRouteChannelLoader(marker.targetChannelID)
	if loadErr != nil || target == nil || target.Status != common.ChannelStatusEnabled {
		logger.LogInfo(c, fmt.Sprintf("test route error fallback: target channel %d unavailable for original channel %d, skipping fallback",
			marker.targetChannelID, marker.originalChannelID))
		return false
	}
	if modelName != "" && !channelSupportsModel(target, modelName) {
		logger.LogInfo(c, fmt.Sprintf("test route error fallback: target channel %d does not support model %q, skipping fallback",
			marker.targetChannelID, modelName))
		return false
	}
	if c.Request != nil && c.Request.URL != nil && !channelSupportsRequestPath(target, c.Request.URL.Path, modelName) {
		logger.LogInfo(c, fmt.Sprintf("test route error fallback: target channel %d does not support request path %q, skipping fallback",
			marker.targetChannelID, c.Request.URL.Path))
		return false
	}
	marker.triggered = true
	c.Set(testRouteErrorFallbackKey, marker)
	logger.LogInfo(c, fmt.Sprintf("test route error fallback: original channel %d failed (status code: %d, error code: %s), falling back to target channel %d",
		marker.originalChannelID, err.StatusCode, err.GetErrorCode(), marker.targetChannelID))
	return true
}

// TakeTestRouteErrorFallbackChannelID consumes the triggered error-fallback target
// channel id at most once and marks the request as having used error fallback
// (preventing loops and suppressing channel-affinity overwrite on success).
func TakeTestRouteErrorFallbackChannelID(c *gin.Context) int {
	marker, ok := getTestRouteErrorFallback(c)
	if !ok || !marker.triggered {
		return 0
	}
	c.Set(testRouteErrorFallbackKey, nil)
	c.Set(testRouteErrorFallbackUsedKey, true)
	return marker.targetChannelID
}

// UsedTestRouteErrorFallback reports whether the current request has fallen back
// from its original channel to its test_route_channel_id on upstream failure.
func UsedTestRouteErrorFallback(c *gin.Context) bool {
	return c != nil && c.GetBool(testRouteErrorFallbackUsedKey)
}

func getTestRouteErrorFallback(c *gin.Context) (testRouteErrorFallback, bool) {
	if c == nil {
		return testRouteErrorFallback{}, false
	}
	value, ok := c.Get(testRouteErrorFallbackKey)
	if !ok {
		return testRouteErrorFallback{}, false
	}
	marker, ok := value.(testRouteErrorFallback)
	if !ok {
		return testRouteErrorFallback{}, false
	}
	return marker, marker.targetChannelID > 0 && marker.originalChannelID > 0 && marker.originalChannelID != marker.targetChannelID
}
