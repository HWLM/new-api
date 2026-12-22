package middleware

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRequestIdAddsClaudeRequestIdOnMessages(t *testing.T) {
	gin.SetMode(gin.TestMode)
	router := gin.New()
	router.Use(RequestId())
	router.POST("/v1/messages", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})
	router.GET("/api/status", func(c *gin.Context) {
		c.Status(http.StatusOK)
	})

	rec := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code)
	require.NotEmpty(t, rec.Header().Get("X-Oneapi-Request-Id"))
	assert.Regexp(t, regexp.MustCompile(`^req_01[A-Za-z0-9]{22}$`), rec.Header().Get("Request-Id"))

	rec = httptest.NewRecorder()
	req = httptest.NewRequest(http.MethodGet, "/api/status", nil)
	router.ServeHTTP(rec, req)
	require.Equal(t, http.StatusOK, rec.Code)
	require.NotEmpty(t, rec.Header().Get("X-Oneapi-Request-Id"))
	assert.Empty(t, rec.Header().Get("Request-Id"), "non-Claude endpoints should keep their existing headers")
}

func TestNewClaudeRequestIdShapeAndUniqueness(t *testing.T) {
	shape := regexp.MustCompile(`^req_01[A-Za-z0-9]{22}$`)
	first := common.NewClaudeRequestId()
	second := common.NewClaudeRequestId()
	require.Regexp(t, shape, first)
	require.Regexp(t, shape, second)
	assert.NotEqual(t, first, second)
}
