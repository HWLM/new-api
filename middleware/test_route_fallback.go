package middleware

import (
	"fmt"

	"github.com/gin-gonic/gin"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
)

// testRouteFallbackKey holds the pending "target channel failed, go back to the
// original channel" marker for the current request (set by redirectToTestRouteChannel).
const testRouteFallbackKey = "pure_claude_test_route_fallback"

// testRouteErrorFallbackKey holds the optional "original channel failed, retry once
// on test_route_channel_id" marker for normal requests when
// test_route_fallback_on_error is enabled on the original channel.
const (
	testRouteErrorFallbackKey     = "test_route_error_fallback"
	testRouteErrorFallbackUsedKey = "test_route_error_fallback_used"
)

// testRouteChannelLoader allows unit tests to stub channel cache lookups.
var testRouteChannelLoader = model.CacheGetChannel

// testRouteFallback remembers which channel a test request was redirected away
// from, so the relay retry loop can send it back there when the target fails.
type testRouteFallback struct {
	originalChannelID int
	targetChannelID   int
}

// testRouteErrorFallback remembers the target channel configured for error
// fallback when a normal request stays on its original channel.
type testRouteErrorFallback struct {
	originalChannelID int
	targetChannelID   int
	triggered         bool
}

// markTestRouteRedirect records the original channel of a redirected test request.
// It only stores ids; the request body is never modified.
func markTestRouteRedirect(c *gin.Context, originalChannelID, targetChannelID int) {
	c.Set(testRouteFallbackKey, testRouteFallback{
		originalChannelID: originalChannelID,
		targetChannelID:   targetChannelID,
	})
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

// ShouldFallbackToTestRouteOriginal reports whether the failed attempt was the
// redirected one (channelID is the target channel) and its error qualifies for
// going back to the original channel. It logs the decision; the marker itself is
// consumed by TakeTestRouteFallbackChannelID, so a request falls back at most once
// (A -> B -> A, never back to B).
func ShouldFallbackToTestRouteOriginal(c *gin.Context, channelID int, err *types.NewAPIError) bool {
	marker, ok := getTestRouteFallback(c)
	if !ok || channelID != marker.targetChannelID {
		return false
	}
	if !ShouldFallbackFromTestRouteTarget(err) {
		return false
	}
	logger.LogInfo(c, fmt.Sprintf("test route: target channel %d failed (status code: %d, error code: %s), falling back to original channel %d",
		marker.targetChannelID, err.StatusCode, err.GetErrorCode(), marker.originalChannelID))
	return true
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

// TakeTestRouteFallbackChannelID returns the original channel id recorded for a
// redirected test request and clears the marker, so the fallback is used at most
// once per request. It returns 0 when nothing is pending.
func TakeTestRouteFallbackChannelID(c *gin.Context) int {
	marker, ok := getTestRouteFallback(c)
	if !ok {
		return 0
	}
	c.Set(testRouteFallbackKey, nil)
	return marker.originalChannelID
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

func getTestRouteFallback(c *gin.Context) (testRouteFallback, bool) {
	value, ok := c.Get(testRouteFallbackKey)
	if !ok {
		return testRouteFallback{}, false
	}
	marker, ok := value.(testRouteFallback)
	if !ok {
		return testRouteFallback{}, false
	}
	return marker, marker.targetChannelID > 0 && marker.originalChannelID > 0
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
