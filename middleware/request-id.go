package middleware

import (
	"context"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/gin-gonic/gin"
)

func RequestId() func(c *gin.Context) {
	return func(c *gin.Context) {
		id := common.NewRequestId()
		c.Set(common.RequestIdKey, id)
		ctx := context.WithValue(c.Request.Context(), common.RequestIdKey, id)
		c.Request = c.Request.WithContext(ctx)
		c.Header(common.RequestIdKey, id)
		// Claude /v1/messages clients expect an Anthropic-style Request-Id
		// header. Kiro-backed upstreams do not return one, and claude_id_sanitization
		// only rewrites an existing upstream header, so generate a local one here.
		// An upstream Request-Id, when present, still overrides this on the
		// non-streaming path (and is HMAC-aliased when sanitization is on).
		if strings.HasPrefix(c.Request.URL.Path, "/v1/messages") {
			c.Header("Request-Id", common.NewClaudeRequestId())
		}
		c.Next()
	}
}
