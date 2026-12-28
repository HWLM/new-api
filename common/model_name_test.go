package common

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

func TestNormalizeClaudeCodeLongContextModel(t *testing.T) {
	tests := []struct {
		name  string
		model string
		want  string
	}{
		{name: "empty", model: "", want: ""},
		{name: "plain model", model: "claude-sonnet-5", want: "claude-sonnet-5"},
		{name: "lowercase 1m suffix", model: "claude-sonnet-5[1m]", want: "claude-sonnet-5"},
		{name: "uppercase 1M suffix", model: "claude-opus-5-6[1M]", want: "claude-opus-5-6"},
		{name: "duplicated mixed suffix", model: "claude-sonnet-5[1M][1m]", want: "claude-sonnet-5"},
		{name: "suffix in middle untouched", model: "claude-sonnet-5[1m]-preview", want: "claude-sonnet-5[1m]-preview"},
		{name: "bare lowercase suffix untouched", model: "[1m]", want: "[1m]"},
		{name: "bare uppercase suffix untouched", model: "[1M]", want: "[1M]"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, NormalizeClaudeCodeLongContextModel(tc.model))
		})
	}
}

func TestReplaceBodyStorage(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"claude-sonnet-5[1m]"}`))
	c.Request.Header.Set("Content-Type", "application/json")

	origStorage, err := GetBodyStorage(c)
	require.NoError(t, err)
	origBytes, err := origStorage.Bytes()
	require.NoError(t, err)
	require.Equal(t, `{"model":"claude-sonnet-5[1m]"}`, string(origBytes))

	updated := []byte(`{"model":"claude-sonnet-5"}`)
	require.NoError(t, ReplaceBodyStorage(c, updated))
	t.Cleanup(func() { CleanupBodyStorage(c) })

	require.Equal(t, int64(len(updated)), c.Request.ContentLength)

	gotStorage, err := GetBodyStorage(c)
	require.NoError(t, err)
	gotBytes, err := gotStorage.Bytes()
	require.NoError(t, err)
	require.Equal(t, string(updated), string(gotBytes))

	var decoded struct {
		Model string `json:"model"`
	}
	require.NoError(t, UnmarshalBodyReusable(c, &decoded))
	require.Equal(t, "claude-sonnet-5", decoded.Model)
}

func TestReplaceBodyStorageNilRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)

	updated := []byte(`{"model":"claude-sonnet-5"}`)
	require.NoError(t, ReplaceBodyStorage(c, updated))
	t.Cleanup(func() { CleanupBodyStorage(c) })

	gotStorage, err := GetBodyStorage(c)
	require.NoError(t, err)
	gotBytes, err := gotStorage.Bytes()
	require.NoError(t, err)
	require.Equal(t, string(updated), string(gotBytes))
}
