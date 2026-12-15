package controller

import (
	"fmt"
	"net/http"
	"strings"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/model"
	claudechannel "github.com/QuantumNous/new-api/relay/channel/claude"

	"github.com/gin-gonic/gin"
	"github.com/tidwall/sjson"
)

// validateAndNormalizeTestRouteRules validates a channel's optional test route rule
// text and normalizes it for storage: each line is trimmed and a text equivalent to
// the built-in default rules is stored as an empty string (empty means use default).
func validateAndNormalizeTestRouteRules(channel *model.Channel) error {
	if channel == nil || channel.Setting == nil || strings.TrimSpace(*channel.Setting) == "" {
		return nil
	}
	settings := channel.GetSetting()
	if settings.TestRouteRules == "" {
		return nil
	}
	if err := claudechannel.ValidateTestRouteRules(settings.TestRouteRules); err != nil {
		return err
	}
	normalized := claudechannel.NormalizeTestRouteRulesForStorage(settings.TestRouteRules)
	if normalized == settings.TestRouteRules {
		return nil
	}
	updated, err := sjson.Set(*channel.Setting, "test_route_rules", normalized)
	if err != nil {
		return fmt.Errorf("failed to normalize test_route_rules: %w", err)
	}
	channel.Setting = common.GetPointer[string](updated)
	return nil
}

type matchTestRouteRequest struct {
	Rules string `json:"rules"`
	Text  string `json:"text"`
}

// MatchTestRouteRules is the admin test endpoint for test-request detection rules:
// POST /api/channel/test_route/match with {"rules":"...","text":"..."}. It evaluates
// the supplied rules text (empty means default rules) against one message and returns
// whether it hits, the 1-based line number of the first matching rule, and a compile
// error string when any rule line is invalid. It does not depend on any channel's
// test_route_enabled switch.
func MatchTestRouteRules(c *gin.Context) {
	var request matchTestRouteRequest
	if err := c.ShouldBindJSON(&request); err != nil {
		c.JSON(http.StatusBadRequest, gin.H{
			"hit":   false,
			"line":  0,
			"error": err.Error(),
		})
		return
	}
	hit, line, err := claudechannel.TestRouteMatchText(request.Rules, request.Text)
	errorText := ""
	if err != nil {
		errorText = err.Error()
	}
	c.JSON(http.StatusOK, gin.H{
		"hit":   hit,
		"line":  line,
		"error": errorText,
	})
}
