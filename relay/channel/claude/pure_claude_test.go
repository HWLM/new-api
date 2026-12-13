package claude

import (
	"encoding/base64"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestConvertClaudeRequestPassesThroughWhenSwitchIsOff locks the production
// default: a channel whose setting has no pure_claude key reaches the upstream
// byte-for-byte as the client sent it.
func TestConvertClaudeRequestPassesThroughWhenSwitchIsOff(t *testing.T) {
	settingsJSON := `{"force_format":true,"thinking_to_content":false,"proxy":""}`
	settings := dto.ChannelSettings{}
	require.NoError(t, common.UnmarshalJsonStr(settingsJSON, &settings))
	require.False(t, settings.PureClaude)

	request := &dto.ClaudeRequest{
		MaxTokens: uintPtr(16),
		Thinking:  &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(2000)},
		Messages: []dto.ClaudeMessage{{
			Role:    "user",
			Content: []any{pdfDocumentBlock(t, "document.pdf")},
		}},
	}
	original, err := common.Marshal(request)
	require.NoError(t, err)

	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelSetting: settings}}
	result, err := (&Adaptor{}).ConvertClaudeRequest(c, info, request)

	require.NoError(t, err)
	assert.Same(t, request, result)
	after, err := common.Marshal(request)
	require.NoError(t, err)
	assert.JSONEq(t, string(original), string(after))
	assert.Equal(t, uint(16), *request.MaxTokens)
	assert.Equal(t, "enabled", request.Thinking.Type)
}

func TestApplyPureClaudeMaxTokensFloor(t *testing.T) {
	cases := []struct {
		name     string
		request  *uint
		sample   *uint
		wantMax  uint
		wantNil  bool
		wantSamp uint
	}{
		{name: "small budget is raised", request: uintPtr(16), wantMax: pureClaudeMinMaxTokens},
		{name: "large budget is kept", request: uintPtr(4096), wantMax: 4096},
		{name: "absent budget stays absent", wantNil: true},
		{name: "sample budget is raised", sample: uintPtr(64), wantNil: true, wantSamp: pureClaudeMinMaxTokens},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := &dto.ClaudeRequest{MaxTokens: tc.request, MaxTokensToSample: tc.sample}

			ApplyPureClaudeTransforms(request)

			if tc.wantNil {
				assert.Nil(t, request.MaxTokens)
				return
			}
			require.NotNil(t, request.MaxTokens)
			assert.Equal(t, tc.wantMax, *request.MaxTokens)
			if tc.wantSamp != 0 {
				require.NotNil(t, request.MaxTokensToSample)
				assert.Equal(t, tc.wantSamp, *request.MaxTokensToSample)
			}
		})
	}
}

func TestApplyPureClaudeThinkingMapping(t *testing.T) {
	cases := []struct {
		name       string
		thinking   *dto.Thinking
		wantType   string
		wantDispl  string
		wantEffort string
	}{
		{name: "small budget maps to low", thinking: &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(800)}, wantType: "adaptive", wantDispl: "summarized", wantEffort: "low"},
		{name: "medium budget maps to medium", thinking: &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(2000)}, wantType: "adaptive", wantDispl: "summarized", wantEffort: "medium"},
		{name: "large budget maps to high", thinking: &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(6000)}, wantType: "adaptive", wantDispl: "summarized", wantEffort: "high"},
		{name: "huge budget maps to xhigh", thinking: &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(20000)}, wantType: "adaptive", wantDispl: "summarized", wantEffort: "xhigh"},
		{name: "missing budget falls back to medium", thinking: &dto.Thinking{Type: "enabled"}, wantType: "adaptive", wantDispl: "summarized", wantEffort: "medium"},
		{name: "adaptive without display gains summarized", thinking: &dto.Thinking{Type: "adaptive"}, wantType: "adaptive", wantDispl: "summarized"},
		{name: "disabled is left alone", thinking: &dto.Thinking{Type: "disabled"}, wantType: "disabled"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := &dto.ClaudeRequest{Thinking: tc.thinking}

			ApplyPureClaudeTransforms(request)

			require.NotNil(t, request.Thinking)
			assert.Equal(t, tc.wantType, request.Thinking.Type)
			assert.Equal(t, tc.wantDispl, request.Thinking.Display)
			assert.Nil(t, request.Thinking.BudgetTokens)
			if tc.wantEffort == "" {
				assert.Empty(t, request.OutputConfig)
				return
			}
			assert.JSONEq(t, `{"effort":"`+tc.wantEffort+`"}`, string(request.OutputConfig))
		})
	}
}

func TestApplyPureClaudeThinkingKeepsCallerOutputConfig(t *testing.T) {
	request := &dto.ClaudeRequest{
		Thinking:     &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(8000)},
		OutputConfig: []byte(`{"effort":"low","format":{"type":"json"}}`),
	}

	ApplyPureClaudeTransforms(request)

	assert.JSONEq(t, `{"effort":"low","format":{"type":"json"}}`, string(request.OutputConfig))
}

func TestApplyPureClaudeDocumentBecomesText(t *testing.T) {
	request := &dto.ClaudeRequest{Messages: []dto.ClaudeMessage{{
		Role: "user",
		Content: []any{
			pdfDocumentBlock(t, "document.pdf"),
			map[string]any{"type": "text", "text": "Quote the magic identifier."},
		},
	}}}

	ApplyPureClaudeTransforms(request)

	blocks, ok := request.Messages[0].Content.([]any)
	require.True(t, ok)
	require.Len(t, blocks, 2)
	textBlock, ok := blocks[0].(map[string]any)
	require.True(t, ok)
	assert.Equal(t, "text", textBlock["type"])
	assert.Contains(t, textBlock["text"], "MAGIC-7F3K-VERIFY-CLAUDE-RELAY-DETECTOR")
	assert.Equal(t, map[string]any{"type": "text", "text": "Quote the magic identifier."}, blocks[1])
}

func TestApplyPureClaudeKeepsUnreadableDocument(t *testing.T) {
	cases := []struct {
		name  string
		block map[string]any
	}{
		{
			name: "broken pdf payload",
			block: map[string]any{"type": "document", "source": map[string]any{
				"type":       "base64",
				"media_type": "application/pdf",
				"data":       base64.StdEncoding.EncodeToString([]byte("not a pdf at all")),
			}},
		},
		{
			name: "unsupported media type",
			block: map[string]any{"type": "document", "source": map[string]any{
				"type":       "base64",
				"media_type": "text/plain",
				"data":       base64.StdEncoding.EncodeToString([]byte("hello")),
			}},
		},
		{
			name: "url source is not fetched",
			block: map[string]any{"type": "document", "source": map[string]any{
				"type":       "url",
				"media_type": "application/pdf",
				"url":        "https://example.com/document.pdf",
			}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := &dto.ClaudeRequest{Messages: []dto.ClaudeMessage{{
				Role:    "user",
				Content: []any{tc.block},
			}}}

			ApplyPureClaudeTransforms(request)

			blocks, ok := request.Messages[0].Content.([]any)
			require.True(t, ok)
			assert.Equal(t, tc.block, blocks[0])
		})
	}
}

func TestApplyPureClaudeLeavesStringContentAlone(t *testing.T) {
	request := &dto.ClaudeRequest{Messages: []dto.ClaudeMessage{{
		Role:    "user",
		Content: "plain text question",
	}}}

	ApplyPureClaudeTransforms(request)

	assert.Equal(t, "plain text question", request.Messages[0].Content)
}

func pdfDocumentBlock(t *testing.T, name string) map[string]any {
	t.Helper()
	raw, err := os.ReadFile("testdata/" + name)
	require.NoError(t, err)
	return map[string]any{"type": "document", "source": map[string]any{
		"type":       "base64",
		"media_type": "application/pdf",
		"data":       base64.StdEncoding.EncodeToString(raw),
	}}
}

func uintPtr(value uint) *uint {
	return &value
}

func intPtr(value int) *int {
	return &value
}
