package helper

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	relayconstant "github.com/QuantumNous/new-api/relay/constant"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestGetAndValidateRequestStripsClaudeCode1MSuffix(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("claude request", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(
			http.MethodPost,
			"/v1/messages",
			strings.NewReader(`{"model":"claude-sonnet-5[1m]","max_tokens":64,"messages":[{"role":"user","content":"hi"}]}`),
		)
		c.Request.Header.Set("Content-Type", "application/json")
		t.Cleanup(func() { common.CleanupBodyStorage(c) })

		req, err := GetAndValidateClaudeRequest(c)
		require.NoError(t, err)
		require.Equal(t, "claude-sonnet-5", req.Model)
	})

	t.Run("openai chat request", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(
			http.MethodPost,
			"/v1/chat/completions",
			strings.NewReader(`{"model":"deepseek-flash[1m]","messages":[{"role":"user","content":"hi"}]}`),
		)
		c.Request.Header.Set("Content-Type", "application/json")
		t.Cleanup(func() { common.CleanupBodyStorage(c) })

		req, err := GetAndValidateTextRequest(c, relayconstant.RelayModeChatCompletions)
		require.NoError(t, err)
		require.Equal(t, "deepseek-flash", req.Model)
	})

	t.Run("openai responses request", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(
			http.MethodPost,
			"/v1/responses",
			strings.NewReader(`{"model":"claude-opus-5-5[1M]","input":"hi"}`),
		)
		c.Request.Header.Set("Content-Type", "application/json")
		t.Cleanup(func() { common.CleanupBodyStorage(c) })

		req, err := GetAndValidateResponsesRequest(c)
		require.NoError(t, err)
		require.Equal(t, "claude-opus-5-5", req.Model)
	})

	t.Run("openai responses compaction request", func(t *testing.T) {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(
			http.MethodPost,
			"/v1/responses/compact",
			strings.NewReader(`{"model":"claude-sonnet-5[1m]","input":"hi"}`),
		)
		c.Request.Header.Set("Content-Type", "application/json")
		t.Cleanup(func() { common.CleanupBodyStorage(c) })

		req, err := GetAndValidateResponsesCompactionRequest(c)
		require.NoError(t, err)
		require.Equal(t, "claude-sonnet-5", req.Model)
	})
}
