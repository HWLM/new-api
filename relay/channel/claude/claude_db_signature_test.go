package claude

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func newDBSigTestContext() (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	return c, w
}

func parseSSEDataPayloads(raw string) []string {
	var payloads []string
	for _, line := range strings.Split(raw, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "data:") {
			payloads = append(payloads, strings.TrimSpace(strings.TrimPrefix(line, "data:")))
		}
	}
	return payloads
}

func TestUseDBClaudeSignatureInactiveWhenSwitchOffOrNoThinking(t *testing.T) {
	var lookups atomic.Int32
	restore := SetClaudeDBSignatureLookupForTest(func(ctx context.Context, modelName string) (string, error) {
		lookups.Add(1)
		return "db_sig_should_not_be_used", nil
	})
	defer restore()

	body := []byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":10,"output_tokens":20}}`)

	// Case 1: switch OFF, even when thinking is passed
	c1, w1 := newDBSigTestContext()
	infoOff := newCaptureRelayInfo(73, "claude-opus-4-6", "claude-opus-4-6", types.RelayFormatClaude, dto.ChannelSettings{
		UseDBClaudeSignature: false,
	})
	PrepareClaudeDBSignature(c1, infoOff, &dto.ClaudeRequest{
		Model:    "claude-opus-4-6",
		Thinking: &dto.Thinking{Type: "adaptive"},
	})
	require.Nil(t, HandleClaudeResponseData(c1, infoOff, &ClaudeResponseInfo{Usage: &dto.Usage{}}, nil, body))
	assert.Equal(t, int32(0), lookups.Load())
	assert.Equal(t, 1, len(gjson.GetBytes(w1.Body.Bytes(), "content").Array()))
	assert.False(t, gjson.GetBytes(w1.Body.Bytes(), "usage.output_tokens_details").Exists())

	// Case 2: switch ON, but request omitted thinking
	c2, w2 := newDBSigTestContext()
	infoOn := newCaptureRelayInfo(73, "claude-opus-4-6", "claude-opus-4-6", types.RelayFormatClaude, dto.ChannelSettings{
		UseDBClaudeSignature: true,
	})
	PrepareClaudeDBSignature(c2, infoOn, &dto.ClaudeRequest{Model: "claude-opus-4-6"})
	require.Nil(t, HandleClaudeResponseData(c2, infoOn, &ClaudeResponseInfo{Usage: &dto.Usage{}}, nil, body))
	assert.Equal(t, int32(0), lookups.Load())
	assert.Equal(t, 1, len(gjson.GetBytes(w2.Body.Bytes(), "content").Array()))

	// Case 3: switch ON, thinking.type == "disabled"
	c3, w3 := newDBSigTestContext()
	PrepareClaudeDBSignature(c3, infoOn, &dto.ClaudeRequest{
		Model:    "claude-opus-4-6",
		Thinking: &dto.Thinking{Type: "disabled"},
	})
	require.Nil(t, HandleClaudeResponseData(c3, infoOn, &ClaudeResponseInfo{Usage: &dto.Usage{}}, nil, body))
	assert.Equal(t, int32(0), lookups.Load())
	assert.Equal(t, 1, len(gjson.GetBytes(w3.Body.Bytes(), "content").Array()))
}

func TestUseDBClaudeSignatureNonStreamCaseAAndNoSelfCapture(t *testing.T) {
	captured, _ := collectCapturedSignatures(t)
	var lookups atomic.Int32
	var queriedModel string
	restore := SetClaudeDBSignatureLookupForTest(func(ctx context.Context, modelName string) (string, error) {
		lookups.Add(1)
		queriedModel = modelName
		return "DB_REAL_SIG_CASE_A", nil
	})
	defer restore()

	c, w := newDBSigTestContext()
	// Both switches ON: must capture upstream's original signature, NOT the DB-injected one.
	info := newCaptureRelayInfo(73, "claude-opus-4-6", "claude-opus-4-6", types.RelayFormatClaude, dto.ChannelSettings{
		PureClaude:           false,
		UseDBClaudeSignature: true,
		SaveClaudeSignature:  true,
	})
	PrepareClaudeDBSignature(c, info, &dto.ClaudeRequest{
		Model:    "claude-opus-4-6",
		Thinking: &dto.Thinking{Type: "enabled"},
	})

	body := []byte(`{
		"id":"msg_a",
		"type":"message",
		"role":"assistant",
		"model":"claude-opus-4-6",
		"custom_field":"keep_me",
		"content":[
			{"type":"thinking","thinking":"step by step reasoning","signature":"fake_upstream_sig"},
			{"type":"text","text":"final answer","extra_tag":"ok"}
		],
		"stop_reason":"end_turn",
		"usage":{"input_tokens":100,"output_tokens":40}
	}`)

	require.Nil(t, HandleClaudeResponseData(c, info, &ClaudeResponseInfo{Usage: &dto.Usage{}}, nil, body))

	// Lookup happened once for claude-opus-4-6.
	assert.Equal(t, int32(1), lookups.Load())
	assert.Equal(t, "claude-opus-4-6", queriedModel)

	// SaveClaudeSignature captured upstream's original signature, not DB_REAL_SIG_CASE_A.
	require.Len(t, *captured, 1)
	assert.Equal(t, "fake_upstream_sig", (*captured)[0].Signature)

	out := w.Body.Bytes()
	assert.Equal(t, "keep_me", gjson.GetBytes(out, "custom_field").String())
	assert.Equal(t, "step by step reasoning", gjson.GetBytes(out, "content.0.thinking").String())
	assert.Equal(t, "DB_REAL_SIG_CASE_A", gjson.GetBytes(out, "content.0.signature").String())
	assert.Equal(t, "final answer", gjson.GetBytes(out, "content.1.text").String())
	assert.Equal(t, "ok", gjson.GetBytes(out, "content.1.extra_tag").String())
	// output_tokens untouched, thinking_tokens populated strictly in [1, output_tokens-1].
	assert.Equal(t, int64(40), gjson.GetBytes(out, "usage.output_tokens").Int())
	tt := gjson.GetBytes(out, "usage.output_tokens_details.thinking_tokens").Int()
	assert.GreaterOrEqual(t, tt, int64(1))
	assert.Less(t, tt, int64(40))
}

func TestUseDBClaudeSignatureNonStreamCaseBAndSingleTokenOmission(t *testing.T) {
	restore := SetClaudeDBSignatureLookupForTest(func(ctx context.Context, modelName string) (string, error) {
		return "DB_REAL_SIG_CASE_B", nil
	})
	defer restore()

	info := newCaptureRelayInfo(73, "claude-sonnet-5-5", "claude-sonnet-5-5", types.RelayFormatClaude, dto.ChannelSettings{
		UseDBClaudeSignature: true,
	})

	// Subcase 1: output_tokens > 1 -> prepends empty thinking + DB sig, fills thinking_tokens without changing output_tokens.
	c1, w1 := newDBSigTestContext()
	PrepareClaudeDBSignature(c1, info, &dto.ClaudeRequest{
		Model:    "claude-sonnet-5-5",
		Thinking: &dto.Thinking{Type: "between_tools"},
	})
	body1 := []byte(`{"id":"msg_b1","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"text","text":"Hello world!"}],"stop_reason":"end_turn","usage":{"input_tokens":50,"output_tokens":30}}`)
	require.Nil(t, HandleClaudeResponseData(c1, info, &ClaudeResponseInfo{Usage: &dto.Usage{}}, nil, body1))

	out1 := w1.Body.Bytes()
	require.Equal(t, 2, len(gjson.GetBytes(out1, "content").Array()))
	assert.Equal(t, "thinking", gjson.GetBytes(out1, "content.0.type").String())
	assert.True(t, gjson.GetBytes(out1, "content.0.thinking").Exists())
	assert.Equal(t, "", gjson.GetBytes(out1, "content.0.thinking").String())
	assert.Equal(t, "DB_REAL_SIG_CASE_B", gjson.GetBytes(out1, "content.0.signature").String())
	assert.Equal(t, "text", gjson.GetBytes(out1, "content.1.type").String())
	assert.Equal(t, "Hello world!", gjson.GetBytes(out1, "content.1.text").String())
	assert.Equal(t, int64(30), gjson.GetBytes(out1, "usage.output_tokens").Int())
	assert.Equal(t, int64(10), gjson.GetBytes(out1, "usage.output_tokens_details.thinking_tokens").Int())

	// Subcase 2: output_tokens == 1 -> prepends thinking + DB sig, keeps output_tokens == 1, omits output_tokens_details.
	c2, w2 := newDBSigTestContext()
	PrepareClaudeDBSignature(c2, info, &dto.ClaudeRequest{
		Model:    "claude-sonnet-5-5",
		Thinking: &dto.Thinking{Type: "adaptive"},
	})
	body2 := []byte(`{"id":"msg_b2","type":"message","role":"assistant","model":"claude-sonnet-5-5","content":[{"type":"text","text":"OK"}],"stop_reason":"end_turn","usage":{"input_tokens":50,"output_tokens":1}}`)
	require.Nil(t, HandleClaudeResponseData(c2, info, &ClaudeResponseInfo{Usage: &dto.Usage{}}, nil, body2))

	out2 := w2.Body.Bytes()
	require.Equal(t, 2, len(gjson.GetBytes(out2, "content").Array()))
	assert.Equal(t, "DB_REAL_SIG_CASE_B", gjson.GetBytes(out2, "content.0.signature").String())
	assert.Equal(t, int64(1), gjson.GetBytes(out2, "usage.output_tokens").Int())
	assert.False(t, gjson.GetBytes(out2, "usage.output_tokens_details").Exists())
}

func TestUseDBClaudeSignatureStreamCaseA(t *testing.T) {
	captured, _ := collectCapturedSignatures(t)
	var lookups atomic.Int32
	restore := SetClaudeDBSignatureLookupForTest(func(ctx context.Context, modelName string) (string, error) {
		lookups.Add(1)
		return "DB_STREAM_SIG_A", nil
	})
	defer restore()

	c, w := newDBSigTestContext()
	info := newCaptureRelayInfo(73, "claude-opus-4-6", "claude-opus-4-6", types.RelayFormatClaude, dto.ChannelSettings{
		UseDBClaudeSignature: true,
		SaveClaudeSignature:  true,
	})
	PrepareClaudeDBSignature(c, info, &dto.ClaudeRequest{
		Model:    "claude-opus-4-6",
		Thinking: &dto.Thinking{Type: "enabled"},
	})
	claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}

	upstreamEvents := []string{
		`{"type":"message_start","message":{"id":"msg_sa","type":"message","role":"assistant","model":"claude-opus-4-6","content":[],"usage":{"input_tokens":15,"output_tokens":0}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":"","signature":"inline_fake"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":"deep thought"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"_chunk1"}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"signature_delta","signature":"_chunk2"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"answer"}}`,
		`{"type":"content_block_stop","index":1}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":25}}`,
		`{"type":"message_stop"}`,
	}
	for _, ev := range upstreamEvents {
		require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, ev))
	}
	HandleStreamFinalResponse(c, info, claudeInfo)

	assert.Equal(t, int32(1), lookups.Load())
	// SaveClaudeSignature recorded original upstream signature, not DB_STREAM_SIG_A.
	require.Len(t, *captured, 1)
	assert.Equal(t, "inline_fake_chunk1_chunk2", (*captured)[0].Signature)

	payloads := parseSSEDataPayloads(w.Body.String())
	var sigDeltas []string
	var thinkingDeltas []string
	var msgDeltaPayload string
	for _, p := range payloads {
		typ := gjson.Get(p, "type").String()
		if typ == "content_block_start" && gjson.Get(p, "content_block.type").String() == "thinking" {
			assert.Equal(t, "", gjson.Get(p, "content_block.signature").String())
		}
		if typ == "content_block_delta" && gjson.Get(p, "delta.type").String() == "thinking_delta" {
			thinkingDeltas = append(thinkingDeltas, gjson.Get(p, "delta.thinking").String())
		}
		if typ == "content_block_delta" && gjson.Get(p, "delta.type").String() == "signature_delta" {
			assert.Equal(t, int64(0), gjson.Get(p, "index").Int())
			sigDeltas = append(sigDeltas, gjson.Get(p, "delta.signature").String())
		}
		if typ == "message_delta" {
			msgDeltaPayload = p
		}
	}
	assert.Equal(t, []string{"deep thought"}, thinkingDeltas)
	assert.Equal(t, []string{"DB_STREAM_SIG_A"}, sigDeltas)
	require.NotEmpty(t, msgDeltaPayload)
	assert.Equal(t, int64(25), gjson.Get(msgDeltaPayload, "usage.output_tokens").Int())
	tt := gjson.Get(msgDeltaPayload, "usage.output_tokens_details.thinking_tokens").Int()
	assert.GreaterOrEqual(t, tt, int64(1))
	assert.Less(t, tt, int64(25))
}

func TestUseDBClaudeSignatureStreamCaseBShiftsIndicesAndRespectsSingleToken(t *testing.T) {
	restore := SetClaudeDBSignatureLookupForTest(func(ctx context.Context, modelName string) (string, error) {
		return "DB_STREAM_SIG_B", nil
	})
	defer restore()

	runStream := func(outputTokens int) []string {
		c, w := newDBSigTestContext()
		info := newCaptureRelayInfo(73, "claude-opus-5-5", "claude-opus-5-5", types.RelayFormatClaude, dto.ChannelSettings{
			UseDBClaudeSignature: true,
		})
		PrepareClaudeDBSignature(c, info, &dto.ClaudeRequest{
			Model:    "claude-opus-5-5",
			Thinking: &dto.Thinking{Type: "adaptive"},
		})
		claudeInfo := &ClaudeResponseInfo{Usage: &dto.Usage{}}

		events := []string{
			`{"type":"message_start","message":{"id":"msg_sb","type":"message","role":"assistant","model":"claude-opus-5-5","content":[],"usage":{"input_tokens":12,"output_tokens":0}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"OK"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"content_block_start","index":1,"content_block":{"type":"tool_use","id":"toolu_1","name":"ping","input":{}}}`,
			`{"type":"content_block_stop","index":1}`,
			`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":` + strconv.Itoa(outputTokens) + `}}`,
			`{"type":"message_stop"}`,
		}
		for _, ev := range events {
			require.Nil(t, HandleStreamResponseData(c, info, claudeInfo, ev))
		}
		return parseSSEDataPayloads(w.Body.String())
	}

	// Subcase 1: output_tokens == 18 -> synthetic index 0, text shifted to 1, tool_use shifted to 2, thinking_tokens == 6.
	p1 := runStream(18)
	require.GreaterOrEqual(t, len(p1), 10)
	// Event 0: message_start
	assert.Equal(t, "message_start", gjson.Get(p1[0], "type").String())
	// Events 1..3: synthetic thinking block at index 0
	assert.Equal(t, "content_block_start", gjson.Get(p1[1], "type").String())
	assert.Equal(t, int64(0), gjson.Get(p1[1], "index").Int())
	assert.Equal(t, "thinking", gjson.Get(p1[1], "content_block.type").String())
	assert.Equal(t, "", gjson.Get(p1[1], "content_block.thinking").String())
	assert.Equal(t, "signature_delta", gjson.Get(p1[2], "delta.type").String())
	assert.Equal(t, int64(0), gjson.Get(p1[2], "index").Int())
	assert.Equal(t, "DB_STREAM_SIG_B", gjson.Get(p1[2], "delta.signature").String())
	assert.Equal(t, "content_block_stop", gjson.Get(p1[3], "type").String())
	assert.Equal(t, int64(0), gjson.Get(p1[3], "index").Int())
	// Events 4..6: upstream text block shifted to index 1
	assert.Equal(t, "content_block_start", gjson.Get(p1[4], "type").String())
	assert.Equal(t, int64(1), gjson.Get(p1[4], "index").Int())
	assert.Equal(t, "text", gjson.Get(p1[4], "content_block.type").String())
	assert.Equal(t, int64(1), gjson.Get(p1[5], "index").Int())
	assert.Equal(t, int64(1), gjson.Get(p1[6], "index").Int())
	// Events 7..8: upstream tool_use block shifted to index 2
	assert.Equal(t, int64(2), gjson.Get(p1[7], "index").Int())
	assert.Equal(t, int64(2), gjson.Get(p1[8], "index").Int())
	// Event 9: message_delta with output_tokens == 18 and thinking_tokens == 6
	assert.Equal(t, "message_delta", gjson.Get(p1[9], "type").String())
	assert.Equal(t, int64(18), gjson.Get(p1[9], "usage.output_tokens").Int())
	assert.Equal(t, int64(6), gjson.Get(p1[9], "usage.output_tokens_details.thinking_tokens").Int())

	// Subcase 2: output_tokens == 1 -> omits output_tokens_details
	p2 := runStream(1)
	assert.Equal(t, int64(1), gjson.Get(p2[9], "usage.output_tokens").Int())
	assert.False(t, gjson.Get(p2[9], "usage.output_tokens_details").Exists())
}

func TestUseDBClaudeSignatureFailOpenOnDBErrorOrEmpty(t *testing.T) {
	info := newCaptureRelayInfo(73, "claude-opus-4-6", "claude-opus-4-6", types.RelayFormatClaude, dto.ChannelSettings{
		UseDBClaudeSignature: true,
	})
	body := []byte(`{"id":"msg_e","type":"message","role":"assistant","model":"claude-opus-4-6","content":[{"type":"text","text":"hello"}],"stop_reason":"end_turn","usage":{"input_tokens":5,"output_tokens":10}}`)

	for _, tc := range []struct {
		name string
		sig  string
		err  error
	}{
		{name: "empty_table", sig: "", err: nil},
		{name: "db_error", sig: "", err: errors.New("db unavailable")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			restore := SetClaudeDBSignatureLookupForTest(func(ctx context.Context, modelName string) (string, error) {
				return tc.sig, tc.err
			})
			defer restore()

			c, w := newDBSigTestContext()
			PrepareClaudeDBSignature(c, info, &dto.ClaudeRequest{
				Model:    "claude-opus-4-6",
				Thinking: &dto.Thinking{Type: "adaptive"},
			})
			require.Nil(t, HandleClaudeResponseData(c, info, &ClaudeResponseInfo{Usage: &dto.Usage{}}, nil, body))
			assert.Equal(t, 1, len(gjson.GetBytes(w.Body.Bytes(), "content").Array()))
			assert.False(t, gjson.GetBytes(w.Body.Bytes(), "usage.output_tokens_details").Exists())
		})
	}
}

func TestUseDBClaudeSignatureJSONSchemaStreamReduction(t *testing.T) {
	restore := SetClaudeDBSignatureLookupForTest(func(ctx context.Context, modelName string) (string, error) {
		return "DB_SCHEMA_SIG", nil
	})
	defer restore()

	c, w := newDBSigTestContext()
	info := &relaycommon.RelayInfo{
		OriginModelName: "claude-opus-5-5",
		RelayFormat:     types.RelayFormatClaude,
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelId:         73,
			UpstreamModelName: "claude-opus-5-5",
			ChannelSetting: dto.ChannelSettings{
				PureClaude:           true,
				UseDBClaudeSignature: true,
			},
		},
	}
	PrepareClaudeDBSignature(c, info, &dto.ClaudeRequest{
		Model:    "claude-opus-5-5",
		Thinking: &dto.Thinking{Type: "adaptive"},
	})

	reduced := reduceClaudeStream([]string{
		`{"type":"message_start","message":{"id":"msg_js","model":"claude-opus-5-5","usage":{"input_tokens":10}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"{\"ok\":true}"}}`,
		`{"type":"content_block_stop","index":0}`,
		`{"type":"message_delta","delta":{"stop_reason":"end_turn"},"usage":{"output_tokens":15}}`,
	})
	applyClaudeDBSignatureToStreamReduction(c, info, reduced)
	require.Nil(t, replayCanonicalClaudeStream(c, info, reduced, `{"ok":true}`))

	payloads := parseSSEDataPayloads(w.Body.String())
	var sawSig bool
	var textIdx int64 = -1
	var thinkingTokens int64
	for _, p := range payloads {
		switch gjson.Get(p, "type").String() {
		case "content_block_delta":
			if gjson.Get(p, "delta.type").String() == "signature_delta" {
				sawSig = gjson.Get(p, "delta.signature").String() == "DB_SCHEMA_SIG" && gjson.Get(p, "index").Int() == 0
			}
		case "content_block_start":
			if gjson.Get(p, "content_block.type").String() == "text" {
				textIdx = gjson.Get(p, "index").Int()
			}
		case "message_delta":
			thinkingTokens = gjson.Get(p, "usage.output_tokens_details.thinking_tokens").Int()
		}
	}
	assert.True(t, sawSig)
	assert.Equal(t, int64(1), textIdx)
	assert.Equal(t, int64(5), thinkingTokens)
}
