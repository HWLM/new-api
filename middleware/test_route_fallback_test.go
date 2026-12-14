package middleware

import (
	"errors"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"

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
