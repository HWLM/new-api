package middleware

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/setting/ratio_setting"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestGetModelRequestStripsClaudeCode1MSuffix(t *testing.T) {
	gin.SetMode(gin.TestMode)

	t.Run("json messages body normalized in-place for routing and pass-through", func(t *testing.T) {
		raw := `{"model":"claude-sonnet-5[1m]","max_tokens":1024,"messages":[{"role":"user","content":"ping"}]}`
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(raw))
		c.Request.Header.Set("Content-Type", "application/json")
		t.Cleanup(func() { common.CleanupBodyStorage(c) })

		req, shouldSelect, err := getModelRequest(c)
		require.NoError(t, err)
		require.True(t, shouldSelect)
		require.Equal(t, "claude-sonnet-5", req.Model)

		// Pass-through body storage must also contain the normalized model.
		storage, err := common.GetBodyStorage(c)
		require.NoError(t, err)
		bodyBytes, err := storage.Bytes()
		require.NoError(t, err)
		require.Equal(t, "claude-sonnet-5", gjson.GetBytes(bodyBytes, "model").String())
		require.Equal(t, int64(1024), gjson.GetBytes(bodyBytes, "max_tokens").Int())
		require.Equal(t, "ping", gjson.GetBytes(bodyBytes, "messages.0.content").String())
	})

	t.Run("duplicated uppercase and lowercase 1m suffix", func(t *testing.T) {
		raw := `{"model":"claude-opus-5-6[1M][1m]","messages":[{"role":"user","content":"hi"}]}`
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(raw))
		c.Request.Header.Set("Content-Type", "application/json; charset=utf-8")
		t.Cleanup(func() { common.CleanupBodyStorage(c) })

		req, shouldSelect, err := getModelRequest(c)
		require.NoError(t, err)
		require.True(t, shouldSelect)
		require.Equal(t, "claude-opus-5-6", req.Model)

		storage, err := common.GetBodyStorage(c)
		require.NoError(t, err)
		bodyBytes, err := storage.Bytes()
		require.NoError(t, err)
		require.Equal(t, "claude-opus-5-6", gjson.GetBytes(bodyBytes, "model").String())
	})

	t.Run("plain model body stays byte-identical", func(t *testing.T) {
		raw := `{"model":"claude-sonnet-5","max_tokens":16}`
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(raw))
		c.Request.Header.Set("Content-Type", "application/json")
		t.Cleanup(func() { common.CleanupBodyStorage(c) })

		req, shouldSelect, err := getModelRequest(c)
		require.NoError(t, err)
		require.True(t, shouldSelect)
		require.Equal(t, "claude-sonnet-5", req.Model)

		storage, err := common.GetBodyStorage(c)
		require.NoError(t, err)
		bodyBytes, err := storage.Bytes()
		require.NoError(t, err)
		require.Equal(t, raw, string(bodyBytes))
	})

	t.Run("responses compact strips 1m before appending compact suffix", func(t *testing.T) {
		raw := `{"model":"claude-opus-5-5[1m]"}`
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/responses/compact", strings.NewReader(raw))
		c.Request.Header.Set("Content-Type", "application/json")
		t.Cleanup(func() { common.CleanupBodyStorage(c) })

		req, shouldSelect, err := getModelRequest(c)
		require.NoError(t, err)
		require.True(t, shouldSelect)
		require.Equal(t, ratio_setting.WithCompactModelSuffix("claude-opus-5-5"), req.Model)
	})
}
