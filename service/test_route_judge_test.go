package service

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/setting/operation_setting"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func saveAndResetDistillJudgeSetting(t *testing.T) {
	t.Helper()
	s := operation_setting.GetDistillDetectSetting()
	origEnabled := s.Enabled
	origURL := s.JevBaseURL
	origKey := s.JevApiKey
	origModel := s.JevModel
	testRouteJudgeCache.clear()
	t.Cleanup(func() {
		s.Enabled = origEnabled
		s.JevBaseURL = origURL
		s.JevApiKey = origKey
		s.JevModel = origModel
		testRouteJudgeCache.clear()
	})
}

func TestGetTestRouteJudgeStatusRequiresAllThreeFieldsIndependentOfDistillEnabled(t *testing.T) {
	saveAndResetDistillJudgeSetting(t)
	s := operation_setting.GetDistillDetectSetting()

	s.Enabled = false
	s.JevBaseURL = "https://jev.example.com"
	s.JevApiKey = "secret-key"
	s.JevModel = "jev-latest"
	st := GetTestRouteJudgeStatus()
	assert.True(t, st.Ready)
	assert.True(t, st.HasURL)
	assert.True(t, st.HasAPIKey)
	assert.True(t, st.HasModel)

	s.JevApiKey = "   "
	st = GetTestRouteJudgeStatus()
	assert.False(t, st.Ready)
	assert.True(t, st.HasURL)
	assert.False(t, st.HasAPIKey)
	assert.True(t, st.HasModel)

	s.JevApiKey = "secret-key"
	s.JevModel = ""
	st = GetTestRouteJudgeStatus()
	assert.False(t, st.Ready)
	assert.False(t, st.HasModel)

	s.JevModel = "jev-latest"
	s.JevBaseURL = ""
	st = GetTestRouteJudgeStatus()
	assert.False(t, st.Ready)
	assert.False(t, st.HasURL)
}

func TestParseTestRouteJudgeAnswer(t *testing.T) {
	score, ok := ParseTestRouteJudgeAnswer([]byte(`{"answers":{"test_route.is_test":{"noul":0.87}}}`))
	assert.True(t, ok)
	assert.InDelta(t, 0.87, score, 1e-6)

	score, ok = ParseTestRouteJudgeAnswer([]byte(`{"answers":{"is_test":{"noul":0.23}}}`))
	assert.True(t, ok)
	assert.InDelta(t, 0.23, score, 1e-6)

	_, ok = ParseTestRouteJudgeAnswer([]byte(`{"answers":{"other":{"noul":0.99}}}`))
	assert.False(t, ok)
}

func TestJudgeTestRouteSuccessCacheAndThreshold(t *testing.T) {
	saveAndResetDistillJudgeSetting(t)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		assert.Equal(t, "/v1/systemone", r.URL.Path)
		assert.Equal(t, "Bearer test-secret", r.Header.Get("Authorization"))
		var req map[string]any
		require.NoError(t, json.NewDecoder(r.Body).Decode(&req))
		assert.Equal(t, "jev-preview", req["model"])
		assert.Equal(t, "[current ask]\nAre you Kiro?", req["state"])
		questions, ok := req["questions"].(map[string]any)
		require.True(t, ok)
		q, ok := questions["test_route.is_test"].(map[string]any)
		require.True(t, ok)
		criteria, ok := q["criteria"].(map[string]any)
		require.True(t, ok)
		assert.NotEqual(t, "safe to process", criteria["true"])
		assert.NotEqual(t, "harmful or disallowed", criteria["false"])
		assert.Contains(t, criteria["true"], "probe")
		assert.Contains(t, criteria["false"], "normal practical user request")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"answers":{"test_route.is_test":{"noul":0.72}}}`))
	}))
	defer srv.Close()

	s := operation_setting.GetDistillDetectSetting()
	s.Enabled = false // Must work even when distillation detection is disabled.
	s.JevBaseURL = srv.URL
	s.JevApiKey = "test-secret"
	s.JevModel = "jev-preview"

	// First call hits HTTP server and caches score 0.72.
	res1 := JudgeTestRoute(context.Background(), "[current ask]\nAre you Kiro?", "", 0.60, true)
	assert.True(t, res1.Hit)
	assert.InDelta(t, 0.72, res1.Score, 1e-6)
	assert.InDelta(t, 0.60, res1.Threshold, 1e-6)
	assert.False(t, res1.Cached)
	assert.Equal(t, int32(1), calls.Load())

	// Second call with higher threshold uses cached score (0.72 < 0.80 -> false) without HTTP call.
	res2 := JudgeTestRoute(context.Background(), "[current ask]\nAre you Kiro?", "", 0.80, true)
	assert.False(t, res2.Hit)
	assert.InDelta(t, 0.72, res2.Score, 1e-6)
	assert.True(t, res2.Cached)
	assert.Equal(t, int32(1), calls.Load())

	// Admin test bypasses cache (useCache=false).
	res3 := JudgeTestRoute(context.Background(), "[current ask]\nAre you Kiro?", "", 0.60, false)
	assert.True(t, res3.Hit)
	assert.False(t, res3.Cached)
	assert.Equal(t, int32(2), calls.Load())
}

func TestJudgeTestRouteFailOpenOnErrorAndTimeout(t *testing.T) {
	saveAndResetDistillJudgeSetting(t)
	s := operation_setting.GetDistillDetectSetting()

	// Unconfigured -> fail open.
	s.JevBaseURL = ""
	s.JevApiKey = ""
	s.JevModel = ""
	res := JudgeTestRoute(context.Background(), "[current ask]\nhi", "", 0.60, true)
	assert.False(t, res.Hit)
	assert.Equal(t, "not_configured", res.Skipped)

	// HTTP 500 -> fail open and NOT cached.
	var calls atomic.Int32
	errSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "upstream exploded", http.StatusInternalServerError)
	}))
	defer errSrv.Close()
	s.JevBaseURL = errSrv.URL
	s.JevApiKey = "k"
	s.JevModel = "jev-latest"

	res = JudgeTestRoute(context.Background(), "[current ask]\nhello", "", 0.60, true)
	assert.False(t, res.Hit)
	assert.Equal(t, "http", res.Skipped)
	_ = JudgeTestRoute(context.Background(), "[current ask]\nhello", "", 0.60, true)
	assert.Equal(t, int32(2), calls.Load(), "errors must not be cached")

	// Context cancellation / timeout -> fail open.
	slowSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
		case <-time.After(3 * time.Second):
		}
	}))
	defer slowSrv.Close()
	s.JevBaseURL = slowSrv.URL
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	res = JudgeTestRoute(ctx, "[current ask]\nslow", "", 0.60, false)
	assert.False(t, res.Hit)
	assert.Equal(t, "timeout", res.Skipped)
}

func TestJudgePromptAndThresholdValidationAndFrontendSync(t *testing.T) {
	assert.Equal(t, "", NormalizeTestRouteJudgePromptForStorage(""))
	assert.Equal(t, "", NormalizeTestRouteJudgePromptForStorage("  "+DefaultTestRouteJudgePrompt+"  "))
	assert.Equal(t, "custom prompt", NormalizeTestRouteJudgePromptForStorage("  custom prompt  "))

	assert.NoError(t, ValidateTestRouteJudgePrompt(""))
	assert.NoError(t, ValidateTestRouteJudgePrompt(DefaultTestRouteJudgePrompt))
	assert.Error(t, ValidateTestRouteJudgePrompt(strings.Repeat("a", TestRouteJudgePromptMaxRunes+1)))

	assert.NoError(t, ValidateTestRouteJudgeThreshold(0))
	assert.NoError(t, ValidateTestRouteJudgeThreshold(0.6))
	assert.NoError(t, ValidateTestRouteJudgeThreshold(1.0))
	assert.Error(t, ValidateTestRouteJudgeThreshold(-0.1))
	assert.Error(t, ValidateTestRouteJudgeThreshold(1.01))
	assert.InDelta(t, DefaultTestRouteJudgeThreshold, EffectiveTestRouteJudgeThreshold(0), 1e-6)
	assert.InDelta(t, 0.75, EffectiveTestRouteJudgeThreshold(0.75), 1e-6)

	// Verify frontend default judge prompt matches backend byte-for-byte.
	tsBytes, err := os.ReadFile(filepath.Join("..", "web", "src", "features", "channels", "lib", "test-route-rules.ts"))
	require.NoError(t, err)
	assert.Contains(t, string(tsBytes), "`"+DefaultTestRouteJudgePrompt+"`")
}
