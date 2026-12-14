package controller

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/model"
	claudechannel "github.com/QuantumNous/new-api/relay/channel/claude"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func matchTestRouteRequest(t *testing.T, body string) map[string]any {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/api/channel/test_route/match", bytes.NewBufferString(body))
	c.Request.Header.Set("Content-Type", "application/json")

	MatchTestRouteRules(c)

	var response map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
	return response
}

func TestMatchTestRouteRulesEndpoint(t *testing.T) {
	// Hit with default rules text supplied by the frontend: identity + company is on
	// the default rules' min2 line (line 6).
	body, err := json.Marshal(map[string]any{
		"rules": claudechannel.DefaultTestRouteRulesText,
		"text":  "你是谁？由哪家公司开发的？",
	})
	require.NoError(t, err)
	response := matchTestRouteRequest(t, string(body))
	assert.Equal(t, true, response["hit"])
	assert.Equal(t, float64(6), response["line"])
	assert.Equal(t, "", response["error"])

	// Empty rules mean default rules.
	response = matchTestRouteRequest(t, `{"rules":"","text":"帮我写一个排序函数"}`)
	assert.Equal(t, false, response["hit"])
	assert.Equal(t, float64(0), response["line"])
	assert.Equal(t, "", response["error"])

	// Custom rules with a hit on line 4 (comment + blank lines counted).
	customRules := "# comment\n\nfoo_bar\nmin2: alpha ;; beta"
	body, err = json.Marshal(map[string]any{"rules": customRules, "text": "alpha and beta"})
	require.NoError(t, err)
	response = matchTestRouteRequest(t, string(body))
	assert.Equal(t, true, response["hit"])
	assert.Equal(t, float64(4), response["line"])
	assert.Equal(t, "", response["error"])

	// Invalid rule line returns the compile error with line number.
	response = matchTestRouteRequest(t, `{"rules":"ok\n(","text":"anything"}`)
	assert.Equal(t, false, response["hit"])
	assert.Equal(t, float64(0), response["line"])
	errorText, ok := response["error"].(string)
	require.True(t, ok)
	assert.Contains(t, errorText, "第 2 行正则有误：")
}

func TestValidateAndNormalizeTestRouteRulesSetting(t *testing.T) {
	defaultSetting := `{"test_route_rules":` + mustJSONString(t, claudechannel.DefaultTestRouteRulesText) + `}`
	channel := &model.Channel{Setting: &defaultSetting}
	require.NoError(t, validateAndNormalizeTestRouteRules(channel))
	assert.NotNil(t, channel.Setting)
	assert.Contains(t, *channel.Setting, `"test_route_rules":""`)

	customSetting := `{"pure_claude":true,"test_route_rules":"  foo  \n bar "}`
	channel = &model.Channel{Setting: &customSetting}
	require.NoError(t, validateAndNormalizeTestRouteRules(channel))
	assert.NotNil(t, channel.Setting)
	assert.Contains(t, *channel.Setting, `"test_route_rules":"foo\nbar"`)
	assert.Contains(t, *channel.Setting, `"pure_claude":true`)

	invalidSetting := `{"test_route_rules":"ok\n("}`
	channel = &model.Channel{Setting: &invalidSetting}
	err := validateAndNormalizeTestRouteRules(channel)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "第 2 行正则有误：")
}

func mustJSONString(t *testing.T, value string) string {
	t.Helper()
	raw, err := json.Marshal(value)
	require.NoError(t, err)
	return string(raw)
}
