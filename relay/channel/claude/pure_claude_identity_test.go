package claude

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func identityStrPtr(value string) *string {
	return &value
}

func identityContext() *gin.Context {
	gin.SetMode(gin.TestMode)
	c, _ := gin.CreateTestContext(httptest.NewRecorder())
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	c.Request.Header.Set("anthropic-version", "2023-06-01")
	return c
}

func identityInfo(pureClaude, identityOverride bool) *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{
		OriginModelName: "claude-opus-4-8",
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelId:         42,
			UpstreamModelName: "claude-opus-4-8",
			ChannelSetting: dto.ChannelSettings{
				PureClaude:       pureClaude,
				IdentityOverride: identityOverride,
			},
		},
	}
}

func capturePureClaudeWarnLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logBuffer bytes.Buffer
	common.LogWriterMu.Lock()
	oldWriter := gin.DefaultErrorWriter
	gin.DefaultErrorWriter = &logBuffer
	common.LogWriterMu.Unlock()
	t.Cleanup(func() {
		common.LogWriterMu.Lock()
		gin.DefaultErrorWriter = oldWriter
		common.LogWriterMu.Unlock()
	})
	return &logBuffer
}

// TestPureClaudeIdentityOverrideDisabledDoesNotAppend locks the default: the
// instruction is only added when pure_claude AND identity_override are both on.
func TestPureClaudeIdentityOverrideDisabledDoesNotAppend(t *testing.T) {
	cases := []struct {
		name string
		info *relaycommon.RelayInfo
	}{
		{name: "nil info", info: nil},
		{name: "pure_claude off", info: identityInfo(false, true)},
		{name: "identity_override off", info: identityInfo(true, false)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := &dto.ClaudeRequest{Model: "claude-test", System: "Caller system prompt."}
			result, err := (&Adaptor{}).ConvertClaudeRequest(identityContext(), tc.info, request)
			require.NoError(t, err)
			assert.Same(t, request, result)
			assert.Equal(t, "Caller system prompt.", request.GetStringSystem())
			assert.False(t, pureClaudeIdentityOverrideEnabled(tc.info))
			assert.NotContains(t, request.GetStringSystem(), pureClaudeIdentityInstruction)
		})
	}
}

// TestPureClaudeIdentityOverrideAppendsToSystemEnd verifies the instruction is
// appended as the last system block without altering the caller's system.
func TestPureClaudeIdentityOverrideAppendsToSystemEnd(t *testing.T) {
	existingBlock := "Caller block system."
	cases := []struct {
		name       string
		system     any
		wantBlocks int
		wantFirst  string
	}{
		{
			name:       "existing string system kept as first block",
			system:     "Caller string system.",
			wantBlocks: 2,
			wantFirst:  "Caller string system.",
		},
		{
			name: "existing block system kept as first block",
			system: []dto.ClaudeMediaMessage{
				{Type: "text", Text: identityStrPtr(existingBlock)},
			},
			wantBlocks: 2,
			wantFirst:  "Caller block system.",
		},
		{
			name:       "no system creates a new block",
			system:     nil,
			wantBlocks: 1,
			wantFirst:  "",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			request := &dto.ClaudeRequest{Model: "claude-test", System: tc.system}
			_, err := (&Adaptor{}).ConvertClaudeRequest(identityContext(), identityInfo(true, true), request)
			require.NoError(t, err)

			blocks := request.ParseSystem()
			require.Len(t, blocks, tc.wantBlocks)
			if tc.wantFirst != "" {
				assert.Equal(t, tc.wantFirst, blocks[0].GetText())
			}
			assert.Equal(t, pureClaudeIdentityInstruction, blocks[len(blocks)-1].GetText())
		})
	}
}

// TestPureClaudeIdentityOverrideRunsAfterJSONSchema locks the ordering: the
// identity instruction is appended after the structured-output system fallback,
// so it is always the last system block.
func TestPureClaudeIdentityOverrideRunsAfterJSONSchema(t *testing.T) {
	request := &dto.ClaudeRequest{
		Model:        "claude-test",
		System:       "you are helpful",
		OutputConfig: testOutputConfig(testJSONSchema()),
	}
	request.AddTool(dto.Tool{Name: "existing_tool", InputSchema: map[string]any{"type": "object"}})

	_, err := (&Adaptor{}).ConvertClaudeRequest(identityContext(), identityInfo(true, true), request)
	require.NoError(t, err)

	blocks := request.ParseSystem()
	require.Len(t, blocks, 3)
	assert.Equal(t, "you are helpful", blocks[0].GetText())
	assert.Contains(t, blocks[1].GetText(), "JSON Schema")
	assert.Equal(t, pureClaudeIdentityInstruction, blocks[2].GetText())
}

// TestPureClaudeIdentityOverrideAppliesToOpenAIRequest verifies an OpenAI-format
// request converted to Claude for this channel also carries the instruction.
func TestPureClaudeIdentityOverrideAppliesToOpenAIRequest(t *testing.T) {
	request := &dto.GeneralOpenAIRequest{
		Model: "claude-test",
		Messages: []dto.Message{
			{Role: "system", Content: "Caller system prompt."},
			{Role: "user", Content: "Hi"},
		},
	}

	result, err := (&Adaptor{}).ConvertOpenAIRequest(identityContext(), identityInfo(true, true), request)
	require.NoError(t, err)
	claudeRequest, ok := result.(*dto.ClaudeRequest)
	require.True(t, ok)

	blocks := claudeRequest.ParseSystem()
	require.NotEmpty(t, blocks)
	assert.Contains(t, blocks[0].GetText(), "Caller system prompt.")
	assert.Equal(t, pureClaudeIdentityInstruction, blocks[len(blocks)-1].GetText())
}

func TestMatchPureClaudeKiroSnippet(t *testing.T) {
	positive := []string{
		"I am Kiro",
		"I am ki-ro",
		"Kiro- development environment",
		"KIRO",
		strings.Repeat("a", 100) + "Kiro is my name",
	}
	for _, text := range positive {
		snippet, matched := matchPureClaudeKiroSnippet(text)
		assert.True(t, matched, "expected a match in %q", text)
		assert.NotEmpty(t, snippet)
		assert.LessOrEqual(t, len([]rune(snippet)), pureClaudeIdentityLogSnippetRunes)
	}
	noHyphen, matched := matchPureClaudeKiroSnippet(strings.Repeat("a", 100) + "Kiro is my name")
	require.True(t, matched)
	assert.True(t, strings.HasPrefix(noHyphen, "Kiro"), "snippet should start at the hit: %q", noHyphen)

	for _, text := range []string{"", "I am Claude, made by Anthropic.", "no product name here"} {
		_, matched := matchPureClaudeKiroSnippet(text)
		assert.False(t, matched, "unexpected match in %q", text)
	}
}

// TestPureClaudeIdentityResponseDetection covers non-stream response detection:
// a hit logs one warning with channel id, model and the matched snippet; a miss
// and a disabled switch log nothing.
func TestPureClaudeIdentityResponseDetection(t *testing.T) {
	t.Run("hit logs once with channel model and snippet", func(t *testing.T) {
		logBuffer := capturePureClaudeWarnLog(t)
		c := identityContext()
		info := identityInfo(true, true)
		resetPureClaudeIdentityDetector(c, info)

		response := &dto.ClaudeResponse{
			Model: "claude-opus-4-8",
			Content: []dto.ClaudeMediaMessage{{
				Type: "text",
				Text: identityStrPtr("Hello, I am Ki-ro from Poolside."),
			}},
		}
		detectPureClaudeIdentityInResponse(c, info, response)
		// A second hit in the same response must not write another log line.
		detectPureClaudeIdentityInResponse(c, info, &dto.ClaudeResponse{
			Content: []dto.ClaudeMediaMessage{{
				Type: "text",
				Text: identityStrPtr("Kiro again"),
			}},
		})

		logText := logBuffer.String()
		assert.Contains(t, logText, "WARN")
		assert.Contains(t, logText, "pure_claude identity override")
		assert.Contains(t, logText, "channel_id=42")
		assert.Contains(t, logText, "model=claude-opus-4-8")
		assert.Contains(t, logText, "Ki-ro")
		assert.Equal(t, 1, strings.Count(logText, "pure_claude identity override"))
	})

	t.Run("no hit logs nothing", func(t *testing.T) {
		logBuffer := capturePureClaudeWarnLog(t)
		c := identityContext()
		info := identityInfo(true, true)
		resetPureClaudeIdentityDetector(c, info)

		detectPureClaudeIdentityInResponse(c, info, &dto.ClaudeResponse{
			Content: []dto.ClaudeMediaMessage{{
				Type: "text",
				Text: identityStrPtr("I am Claude, made by Anthropic."),
			}},
		})

		assert.Empty(t, logBuffer.String())
	})

	t.Run("disabled switch logs nothing", func(t *testing.T) {
		logBuffer := capturePureClaudeWarnLog(t)
		c := identityContext()
		info := identityInfo(true, false)
		resetPureClaudeIdentityDetector(c, info)

		detectPureClaudeIdentityInResponse(c, info, &dto.ClaudeResponse{
			Content: []dto.ClaudeMediaMessage{{
				Type: "text",
				Text: identityStrPtr("I am Kiro."),
			}},
		})

		assert.Empty(t, logBuffer.String())
	})
}

// TestPureClaudeIdentityStreamDetectionAcrossChunks covers streaming detection,
// including a "Kiro" variant split across two text deltas.
func TestPureClaudeIdentityStreamDetectionAcrossChunks(t *testing.T) {
	logBuffer := capturePureClaudeWarnLog(t)
	c := identityContext()
	info := identityInfo(true, true)
	resetPureClaudeIdentityDetector(c, info)

	first := &dto.ClaudeResponse{
		Type:  "content_block_delta",
		Delta: &dto.ClaudeMediaMessage{Type: "text_delta", Text: identityStrPtr("I am Ki")},
	}
	detectPureClaudeIdentityInStreamEvent(c, info, first)
	assert.Empty(t, logBuffer.String())

	second := &dto.ClaudeResponse{
		Type:  "content_block_delta",
		Delta: &dto.ClaudeMediaMessage{Type: "text_delta", Text: identityStrPtr("ro, your assistant.")},
	}
	detectPureClaudeIdentityInStreamEvent(c, info, second)

	logText := logBuffer.String()
	assert.Contains(t, logText, "WARN")
	assert.Contains(t, logText, "channel_id=42")
	assert.Contains(t, logText, "model=claude-opus-4-8")
	assert.Contains(t, logText, "Kiro, your assistant.")
	assert.Equal(t, 1, strings.Count(logText, "pure_claude identity override"))

	// Further chunks do not duplicate the warning.
	detectPureClaudeIdentityInStreamEvent(c, info, &dto.ClaudeResponse{
		Type:  "content_block_delta",
		Delta: &dto.ClaudeMediaMessage{Type: "text_delta", Text: identityStrPtr(" Kiro")},
	})
	assert.Equal(t, 1, strings.Count(logBuffer.String(), "pure_claude identity override"))
}

// TestPureClaudeIdentityStreamDetectionAcrossHyphenatedChunks covers a
// hyphenated "Ki-ro" variant split across two text deltas.
func TestPureClaudeIdentityStreamDetectionAcrossHyphenatedChunks(t *testing.T) {
	logBuffer := capturePureClaudeWarnLog(t)
	c := identityContext()
	info := identityInfo(true, true)
	resetPureClaudeIdentityDetector(c, info)

	detectPureClaudeIdentityInStreamEvent(c, info, &dto.ClaudeResponse{
		Type:  "content_block_delta",
		Delta: &dto.ClaudeMediaMessage{Type: "text_delta", Text: identityStrPtr("I am Ki-")},
	})
	assert.Empty(t, logBuffer.String())

	detectPureClaudeIdentityInStreamEvent(c, info, &dto.ClaudeResponse{
		Type:  "content_block_delta",
		Delta: &dto.ClaudeMediaMessage{Type: "text_delta", Text: identityStrPtr("ro speaking.")},
	})

	logText := logBuffer.String()
	assert.Contains(t, logText, "WARN")
	assert.Contains(t, logText, "channel_id=42")
	assert.Contains(t, logText, "model=claude-opus-4-8")
	assert.Contains(t, logText, "Ki-ro speaking.")
	assert.Equal(t, 1, strings.Count(logText, "pure_claude identity override"))
}
