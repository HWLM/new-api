package claude

import (
	"net/http/httptest"
	"testing"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/constant"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestApplyPureClaudeToolChoiceRewritesForcedChoices(t *testing.T) {
	t.Run("tool choice becomes auto with instruction", func(t *testing.T) {
		request := &dto.ClaudeRequest{
			System:     "you are helpful",
			ToolChoice: map[string]any{"type": "tool", "name": "get_weather"},
		}

		ApplyPureClaudeTransforms(request)

		assert.Equal(t, map[string]any{"type": "auto"}, request.ToolChoice)
		blocks := request.ParseSystem()
		require.Len(t, blocks, 2)
		assert.Equal(t, "you are helpful", blocks[0].GetText())
		assert.Contains(t, blocks[1].GetText(), "get_weather")
	})

	t.Run("any becomes auto with instruction", func(t *testing.T) {
		request := &dto.ClaudeRequest{
			ToolChoice: map[string]any{"type": "any", "disable_parallel_tool_use": true},
		}

		ApplyPureClaudeTransforms(request)

		assert.Equal(t, map[string]any{"type": "auto", "disable_parallel_tool_use": true}, request.ToolChoice)
		blocks := request.ParseSystem()
		require.Len(t, blocks, 1)
		assert.Contains(t, blocks[0].GetText(), "tool")
	})

	t.Run("auto and none pass through", func(t *testing.T) {
		for _, choice := range []map[string]any{
			{"type": "auto"},
			{"type": "none"},
		} {
			request := &dto.ClaudeRequest{ToolChoice: choice}

			ApplyPureClaudeTransforms(request)

			assert.Equal(t, choice, request.ToolChoice)
			assert.Nil(t, request.System)
		}
	})
}

func TestConvertClaudeRequestDisablesThinkingForTinyEnforcedMaxTokens(t *testing.T) {
	newContext := func(callerMaxTokens int) *gin.Context {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		common.SetContextKey(c, constant.ContextKeyCallerMaxTokens, callerMaxTokens)
		return c
	}
	settings := dto.ChannelSettings{
		PureClaude:                true,
		EnforceMaxTokens:          true,
		EnforceMaxTokensThreshold: 64,
	}
	info := &relaycommon.RelayInfo{ChannelMeta: &relaycommon.ChannelMeta{ChannelSetting: settings}}

	t.Run("within threshold sends disabled thinking", func(t *testing.T) {
		c := newContext(16)
		request := &dto.ClaudeRequest{
			MaxTokens: uintPtr(16),
			Thinking:  &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(2000)},
			Messages:  []dto.ClaudeMessage{{Role: "user", Content: "hi"}},
		}

		_, err := (&Adaptor{}).ConvertClaudeRequest(c, info, request)

		require.NoError(t, err)
		require.NotNil(t, request.Thinking)
		assert.Equal(t, "disabled", request.Thinking.Type)
		require.NotNil(t, request.MaxTokens)
		assert.Equal(t, uint(16), *request.MaxTokens)
	})

	t.Run("within threshold adds disabled when caller sent no thinking", func(t *testing.T) {
		c := newContext(16)
		request := &dto.ClaudeRequest{
			MaxTokens: uintPtr(16),
			Messages:  []dto.ClaudeMessage{{Role: "user", Content: "hi"}},
		}

		_, err := (&Adaptor{}).ConvertClaudeRequest(c, info, request)

		require.NoError(t, err)
		require.NotNil(t, request.Thinking)
		assert.Equal(t, "disabled", request.Thinking.Type)
	})

	t.Run("within threshold keeps explicit disabled", func(t *testing.T) {
		c := newContext(16)
		request := &dto.ClaudeRequest{
			MaxTokens: uintPtr(16),
			Thinking:  &dto.Thinking{Type: "disabled"},
			Messages:  []dto.ClaudeMessage{{Role: "user", Content: "hi"}},
		}

		_, err := (&Adaptor{}).ConvertClaudeRequest(c, info, request)

		require.NoError(t, err)
		require.NotNil(t, request.Thinking)
		assert.Equal(t, "disabled", request.Thinking.Type)
	})

	t.Run("above threshold keeps thinking and floor", func(t *testing.T) {
		c := newContext(128)
		request := &dto.ClaudeRequest{
			MaxTokens: uintPtr(256),
			Thinking:  &dto.Thinking{Type: "enabled", BudgetTokens: intPtr(2000)},
			Messages:  []dto.ClaudeMessage{{Role: "user", Content: "hi"}},
		}

		_, err := (&Adaptor{}).ConvertClaudeRequest(c, info, request)

		require.NoError(t, err)
		require.NotNil(t, request.Thinking)
		assert.Equal(t, "adaptive", request.Thinking.Type)
	})
}
