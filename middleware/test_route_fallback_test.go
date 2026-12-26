package middleware

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	"github.com/QuantumNous/new-api/relaykit/types"
)

func newTestRouteFallbackContext() *gin.Context {
	ctx, _ := gin.CreateTestContext(httptest.NewRecorder())
	return ctx
}

func upstreamError(statusCode int) *types.NewAPIError {
	return types.NewErrorWithStatusCode(errors.New("upstream failed"), types.ErrorCodeBadResponseStatusCode, statusCode)
}

func TestShouldFallbackFromTestRouteTarget(t *testing.T) {
	cases := []struct {
		name         string
		err          *types.NewAPIError
		wantFallback bool
	}{
		{name: "no error", err: nil, wantFallback: false},
		{name: "400 invalid request is the client's fault", err: upstreamError(400), wantFallback: false},
		{name: "404 unknown model is the client's fault", err: upstreamError(404), wantFallback: false},
		{name: "413 body too large is the client's fault", err: upstreamError(413), wantFallback: false},
		{name: "401 unauthorized", err: upstreamError(401), wantFallback: true},
		{name: "403 forbidden", err: upstreamError(403), wantFallback: true},
		{name: "408 upstream timeout", err: upstreamError(408), wantFallback: true},
		{name: "429 rate limited", err: upstreamError(429), wantFallback: true},
		{name: "500 upstream error", err: upstreamError(500), wantFallback: true},
		{name: "503 upstream unavailable", err: upstreamError(503), wantFallback: true},
		{name: "504 gateway timeout", err: upstreamError(504), wantFallback: true},
		{name: "599", err: upstreamError(599), wantFallback: true},
		{name: "no HTTP status (connection error)", err: upstreamError(0), wantFallback: true},
		{name: "status above 599", err: upstreamError(700), wantFallback: true},
		{name: "channel error regardless of status", err: types.NewErrorWithStatusCode(errors.New("bad key"), types.ErrorCodeChannelInvalidKey, 400), wantFallback: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ShouldFallbackFromTestRouteTarget(tc.err); got != tc.wantFallback {
				t.Fatalf("ShouldFallbackFromTestRouteTarget() = %v, want %v", got, tc.wantFallback)
			}
		})
	}
}

func TestShouldFallbackToTestRouteOriginalOnlyForRedirectedTarget(t *testing.T) {
	c := newTestRouteFallbackContext()
	markTestRouteRedirect(c, 1, 2)

	// Another channel failing (e.g. the original channel on a later retry) must not trigger the fallback.
	if ShouldFallbackToTestRouteOriginal(c, 1, upstreamError(503)) {
		t.Fatal("expected no fallback for a channel other than the test-route target")
	}
	// The target failing with a client-caused error keeps the error.
	if ShouldFallbackToTestRouteOriginal(c, 2, upstreamError(400)) {
		t.Fatal("expected no fallback for a 400 from the target channel")
	}
	if !ShouldFallbackToTestRouteOriginal(c, 2, upstreamError(503)) {
		t.Fatal("expected fallback for a 503 from the target channel")
	}
}

func TestShouldFallbackToTestRouteOriginalWithoutRedirect(t *testing.T) {
	c := newTestRouteFallbackContext()
	if ShouldFallbackToTestRouteOriginal(c, 2, upstreamError(503)) {
		t.Fatal("expected no fallback when the request was never redirected")
	}
}

func TestTakeTestRouteFallbackChannelIDIsConsumedOnce(t *testing.T) {
	c := newTestRouteFallbackContext()
	markTestRouteRedirect(c, 1, 2)

	if got := TakeTestRouteFallbackChannelID(c); got != 1 {
		t.Fatalf("first take = %d, want original channel 1", got)
	}
	// Second take returns nothing: A -> B -> A, never back to B.
	if got := TakeTestRouteFallbackChannelID(c); got != 0 {
		t.Fatalf("second take = %d, want 0", got)
	}
	if ShouldFallbackToTestRouteOriginal(c, 2, upstreamError(503)) {
		t.Fatal("expected the marker to be cleared after the fallback was taken")
	}
}

func TestTakeTestRouteFallbackChannelIDWithoutRedirect(t *testing.T) {
	c := newTestRouteFallbackContext()
	if got := TakeTestRouteFallbackChannelID(c); got != 0 {
		t.Fatalf("take without redirect = %d, want 0", got)
	}
}

func stubTestRouteChannelLoader(t *testing.T, channels map[int]*model.Channel) {
	t.Helper()
	orig := testRouteChannelLoader
	testRouteChannelLoader = func(id int) (*model.Channel, error) {
		ch, ok := channels[id]
		if !ok {
			return nil, errors.New("channel not found")
		}
		return ch, nil
	}
	t.Cleanup(func() { testRouteChannelLoader = orig })
}

func TestShouldFallbackToTestRouteTargetOnEligibleErrors(t *testing.T) {
	stubTestRouteChannelLoader(t, map[int]*model.Channel{
		147: {
			Id:     147,
			Status: common.ChannelStatusEnabled,
			Models: "claude-opus-4-6,claude-sonnet-4-5",
		},
	})

	c := newTestRouteFallbackContext()
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	markTestRouteErrorFallback(c, 116, 147)

	// Before triggering, Take returns 0 so attempt 0 is never hijacked.
	if got := TakeTestRouteErrorFallbackChannelID(c); got != 0 {
		t.Fatalf("untriggered take = %d, want 0", got)
	}
	// Non-retryable 400/404 does not trigger fallback.
	if ShouldFallbackToTestRouteTarget(c, 116, "claude-opus-4-6", upstreamError(400)) {
		t.Fatal("expected no fallback on 400")
	}
	if ShouldFallbackToTestRouteTarget(c, 116, "claude-opus-4-6", upstreamError(404)) {
		t.Fatal("expected no fallback on 404")
	}
	// Wrong channel ID does not trigger fallback.
	if ShouldFallbackToTestRouteTarget(c, 999, "claude-opus-4-6", upstreamError(503)) {
		t.Fatal("expected no fallback for unrelated channel")
	}
	// Unsupported model on target channel skips fallback.
	if ShouldFallbackToTestRouteTarget(c, 116, "claude-sonnet-4-6", upstreamError(503)) {
		t.Fatal("expected no fallback when target does not support model")
	}
	// Eligible 503 with supported model triggers fallback once.
	if !ShouldFallbackToTestRouteTarget(c, 116, "claude-opus-4-6", upstreamError(503)) {
		t.Fatal("expected fallback on 503 overloaded_error for supported model")
	}
	if got := TakeTestRouteErrorFallbackChannelID(c); got != 147 {
		t.Fatalf("first take = %d, want 147", got)
	}
	if !UsedTestRouteErrorFallback(c) {
		t.Fatal("expected UsedTestRouteErrorFallback to be true after consumption")
	}
	// Consumed strictly once: no loop back or second fallback.
	if got := TakeTestRouteErrorFallbackChannelID(c); got != 0 {
		t.Fatalf("second take = %d, want 0", got)
	}
	if ShouldFallbackToTestRouteTarget(c, 116, "claude-opus-4-6", upstreamError(503)) {
		t.Fatal("expected no second error fallback after already used")
	}
	if ShouldFallbackToTestRouteTarget(c, 147, "claude-opus-4-6", upstreamError(503)) {
		t.Fatal("expected no bounce back from target channel")
	}
}

func TestShouldFallbackToTestRouteTargetSkipsDisabledTarget(t *testing.T) {
	stubTestRouteChannelLoader(t, map[int]*model.Channel{
		147: {
			Id:     147,
			Status: common.ChannelStatusManuallyDisabled,
			Models: "claude-opus-4-6",
		},
	})
	c := newTestRouteFallbackContext()
	markTestRouteErrorFallback(c, 116, 147)
	if ShouldFallbackToTestRouteTarget(c, 116, "claude-opus-4-6", upstreamError(503)) {
		t.Fatal("expected no fallback when target channel is disabled")
	}
}
