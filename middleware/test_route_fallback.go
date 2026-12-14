package middleware

import (
	"fmt"

	"github.com/gin-gonic/gin"

	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/relaykit/types"
)

// testRouteFallbackKey holds the pending "target channel failed, go back to the
// original channel" marker for the current request (set by redirectToTestRouteChannel).
const testRouteFallbackKey = "pure_claude_test_route_fallback"

// testRouteFallback remembers which channel a test request was redirected away
// from, so the relay retry loop can send it back there when the target fails.
type testRouteFallback struct {
	originalChannelID int
	targetChannelID   int
}

// markTestRouteRedirect records the original channel of a redirected test request.
// It only stores ids; the request body is never modified.
func markTestRouteRedirect(c *gin.Context, originalChannelID, targetChannelID int) {
	c.Set(testRouteFallbackKey, testRouteFallback{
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
