package claude

import (
	"context"
	"encoding/binary"
	"io"
	"math/big"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/QuantumNous/new-api/common"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/dto"
	"github.com/QuantumNous/new-api/relaykit/types"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const testClaudeIDSecretHex = "000102030405060708090a0b0c0d0e0f101112131415161718191a1b1c1d1e1f"

type memoryClaudeIDAliasEntry struct {
	upstreamID string
	expiresAt  time.Time
}

type memoryClaudeIDAliasStore struct {
	mu         sync.Mutex
	secret     string
	aliases    map[string]memoryClaudeIDAliasEntry
	loadErr    error
	upsertErr  error
	lookupErr  error
	pruneCalls int
}

func newMemoryClaudeIDAliasStore() *memoryClaudeIDAliasStore {
	return &memoryClaudeIDAliasStore{aliases: map[string]memoryClaudeIDAliasEntry{}}
}

func (m *memoryClaudeIDAliasStore) LoadOrCreateSecret(_ context.Context, candidateHex string) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.loadErr != nil {
		return "", m.loadErr
	}
	if m.secret == "" {
		m.secret = candidateHex
	}
	return m.secret, nil
}

func (m *memoryClaudeIDAliasStore) UpsertAlias(_ context.Context, aliasID, upstreamID string, expiresAt time.Time) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.upsertErr != nil {
		return m.upsertErr
	}
	m.aliases[aliasID] = memoryClaudeIDAliasEntry{upstreamID: upstreamID, expiresAt: expiresAt}
	return nil
}

func (m *memoryClaudeIDAliasStore) LookupAndRenewAliases(_ context.Context, aliases []string, now, renewTo time.Time) (map[string]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.lookupErr != nil {
		return nil, m.lookupErr
	}
	found := make(map[string]string, len(aliases))
	for _, alias := range aliases {
		entry, ok := m.aliases[alias]
		if !ok || !entry.expiresAt.After(now) {
			continue
		}
		found[alias] = entry.upstreamID
		entry.expiresAt = renewTo
		m.aliases[alias] = entry
	}
	return found, nil
}

func (m *memoryClaudeIDAliasStore) DeleteExpiredAliases(_ context.Context, now time.Time, limit int) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pruneCalls++
	var removed int64
	for alias, entry := range m.aliases {
		if removed >= int64(limit) {
			break
		}
		if !entry.expiresAt.After(now) {
			delete(m.aliases, alias)
			removed++
		}
	}
	return removed, nil
}

func newTestClaudeIDSanitizer(store claudeIDAliasStore, clock *time.Time) *claudeIDSanitizer {
	s := newClaudeIDSanitizer(store)
	s.now = func() time.Time { return *clock }
	return s
}

func decodeClaudeBase58UUID(t *testing.T, alias, prefix string) ([16]byte, int64) {
	t.Helper()
	require.True(t, strings.HasPrefix(alias, prefix), "alias %q must start with %q", alias, prefix)
	suffix := strings.TrimPrefix(alias, prefix)
	require.Len(t, suffix, claudeIDFixedSuffixLen, "alias suffix length")

	n := new(big.Int)
	base := big.NewInt(58)
	for i := 0; i < len(suffix); i++ {
		idx := strings.IndexByte(claudeIDAlphabet, suffix[i])
		require.NotEqual(t, -1, idx, "char %q in %q must be Bitcoin Base58 (no 0/O/I/l)", suffix[i], alias)
		n.Mul(n, base)
		n.Add(n, big.NewInt(int64(idx)))
	}
	raw := n.Bytes()
	require.LessOrEqual(t, len(raw), 16, "decoded UUID must fit in 16 bytes")
	var b [16]byte
	copy(b[16-len(raw):], raw)

	// RFC 9562 UUIDv7 version (0111) and variant (10xx) checks.
	require.Equal(t, byte(0x70), b[6]&0xf0, "alias %q must encode UUID version 7", alias)
	require.Equal(t, byte(0x80), b[8]&0xc0, "alias %q must encode RFC 9562 variant 10xx", alias)

	tsMs := int64(binary.BigEndian.Uint64([]byte{0, 0, b[0], b[1], b[2], b[3], b[4], b[5]}))
	return b, tsMs
}

func assertClaudeIDAliasShape(t *testing.T, alias, prefix string) {
	t.Helper()
	decodeClaudeBase58UUID(t, alias, prefix)
}

func decodeClaudeIDTestJSON(t *testing.T, data string) map[string]any {
	t.Helper()
	value, ok := common.DecodeJsonValue([]byte(data))
	require.True(t, ok, "response must stay valid JSON")
	root, ok := value.(map[string]any)
	require.True(t, ok)
	return root
}

func TestClaudeIDSanitizationMasksResponseIdentifiers(t *testing.T) {
	store := newMemoryClaudeIDAliasStore()
	store.secret = testClaudeIDSecretHex
	clock := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	sanitizer := newTestClaudeIDSanitizer(store, &clock)
	ctx := context.Background()

	body := []byte(`{"id":"msg_01UpstreamMessage","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_01UpstreamTool","name":"get_weather","input":{}},{"type":"server_tool_use","id":"srvtoolu_01UpstreamServer","name":"web_search","input":{}},{"type":"web_search_tool_result","tool_use_id":"srvtoolu_01UpstreamServer","content":[]}],"request_id":"req_upstream-1","sequence":9007199254740993}`)

	masked := string(sanitizer.SanitizeBufferedJSON(ctx, body))
	require.NotEqual(t, string(body), masked)

	value := decodeClaudeIDTestJSON(t, masked)
	assertClaudeIDAliasShape(t, value["id"].(string), "msg_01")
	assertClaudeIDAliasShape(t, value["request_id"].(string), "req_01")
	assert.Contains(t, masked, `"sequence":9007199254740993`, "large integers must not lose precision")

	content := value["content"].([]any)
	toolUse := content[0].(map[string]any)
	serverUse := content[1].(map[string]any)
	serverResult := content[2].(map[string]any)
	assertClaudeIDAliasShape(t, toolUse["id"].(string), "toolu_01")
	assertClaudeIDAliasShape(t, serverUse["id"].(string), "srvtoolu_01")
	assert.Equal(t, serverUse["id"], serverResult["tool_use_id"], "same source id must map to the same alias")
	assert.NotContains(t, masked, "UpstreamTool")
	assert.NotContains(t, masked, "req_upstream-1")

	_, msgTs1 := decodeClaudeBase58UUID(t, value["id"].(string), "msg_01")
	assert.Equal(t, clock.UnixMilli(), msgTs1)

	// A later request must produce strictly time-ordered UUIDv7 identifiers.
	clock = clock.Add(5 * time.Second)
	masked2 := string(sanitizer.SanitizeBufferedJSON(ctx, body))
	value2 := decodeClaudeIDTestJSON(t, masked2)
	_, msgTs2 := decodeClaudeBase58UUID(t, value2["id"].(string), "msg_01")
	assert.Greater(t, msgTs2, msgTs1)
	assert.Greater(t, value2["id"].(string), value["id"].(string), "UUIDv7 Base58 IDs must sort chronologically")

	// The tool alias mappings must be persisted for request restoration.
	require.GreaterOrEqual(t, len(store.aliases), 2)
	assert.Equal(t, "toolu_01UpstreamTool", store.aliases[toolUse["id"].(string)].upstreamID)
	assert.Equal(t, "srvtoolu_01UpstreamServer", store.aliases[serverUse["id"].(string)].upstreamID)
}

func TestClaudeIDSanitizationStreamEventData(t *testing.T) {
	store := newMemoryClaudeIDAliasStore()
	store.secret = testClaudeIDSecretHex
	clock := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	sanitizer := newTestClaudeIDSanitizer(store, &clock)
	ctx := context.Background()

	messageStart := `{"type":"message_start","message":{"id":"msg_01StreamMessage","type":"message","role":"assistant","content":[],"model":"claude-opus-4-8"}}`
	maskedStart := sanitizer.SanitizeStreamEventData(ctx, messageStart)
	require.NotEqual(t, messageStart, maskedStart)
	startValue := decodeClaudeIDTestJSON(t, maskedStart)
	message := startValue["message"].(map[string]any)
	assertClaudeIDAliasShape(t, message["id"].(string), "msg_01")
	assert.Equal(t, "claude-opus-4-8", message["model"])

	blockStart := `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_01StreamTool","name":"read_file","input":{}}}`
	maskedBlock := sanitizer.SanitizeStreamEventData(ctx, blockStart)
	require.NotEqual(t, blockStart, maskedBlock)
	blockValue := decodeClaudeIDTestJSON(t, maskedBlock)
	block := blockValue["content_block"].(map[string]any)
	assertClaudeIDAliasShape(t, block["id"].(string), "toolu_01")

	unchangedDelta := `{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"hello <world>"}}`
	assert.Equal(t, unchangedDelta, sanitizer.SanitizeStreamEventData(ctx, unchangedDelta))
	invalidJSON := `{"type":"message_start",`
	assert.Equal(t, invalidJSON, sanitizer.SanitizeStreamEventData(ctx, invalidJSON))
}

func TestClaudeIDSanitizationRestoresRequestToolIDs(t *testing.T) {
	store := newMemoryClaudeIDAliasStore()
	store.secret = testClaudeIDSecretHex
	clock := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	sanitizer := newTestClaudeIDSanitizer(store, &clock)
	ctx := context.Background()

	response := []byte(`{"id":"msg_01Resp","type":"message","content":[{"type":"tool_use","id":"toolu_01UpTool","name":"read_file","input":{}}]}`)
	masked := string(sanitizer.SanitizeBufferedJSON(ctx, response))
	require.NotEqual(t, string(response), masked)
	maskedValue := decodeClaudeIDTestJSON(t, masked)
	alias := maskedValue["content"].([]any)[0].(map[string]any)["id"].(string)

	request := `{"model":"claude-opus-4-8","messages":[{"role":"assistant","content":[{"type":"tool_use","id":"` + alias + `","name":"read_file","input":{}}]},{"role":"user","content":[{"type":"tool_result","tool_use_id":"` + alias + `","content":"ok"},{"type":"tool_result","tool_use_id":"toolu_unknown","content":"x"}]}]}`

	// A fresh sanitizer instance must restore through the persisted alias.
	fresh := newTestClaudeIDSanitizer(store, &clock)
	restored := string(fresh.RestoreRequestToolIDs(ctx, []byte(request)))
	assert.Contains(t, restored, `"id":"toolu_01UpTool"`)
	assert.Contains(t, restored, `"tool_use_id":"toolu_01UpTool"`)
	assert.Contains(t, restored, `"tool_use_id":"toolu_unknown"`, "unknown aliases pass through untouched")

	// After the 7-day TTL the mapping is gone and the alias stays untouched.
	clock = clock.Add(claudeIDAliasTTL + time.Minute)
	expired := string(newTestClaudeIDSanitizer(store, &clock).RestoreRequestToolIDs(ctx, []byte(request)))
	assert.Contains(t, expired, alias)
	assert.NotContains(t, expired, "toolu_01UpTool")
}

func TestClaudeIDSanitizationFailsOpen(t *testing.T) {
	ctx := context.Background()
	clock := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	body := []byte(`{"id":"msg_01Resp","type":"message","content":[{"type":"tool_use","id":"toolu_01Up","name":"t","input":{}}]}`)

	// No secret available: the body is byte-for-byte unchanged.
	brokenSecret := newMemoryClaudeIDAliasStore()
	brokenSecret.loadErr = assert.AnError
	sanitizer := newTestClaudeIDSanitizer(brokenSecret, &clock)
	assert.Equal(t, string(body), string(sanitizer.SanitizeBufferedJSON(ctx, body)))

	// Secret works but persisting the tool alias fails: the tool id stays
	// upstream's, while Message ID (no persistence needed) is still masked.
	failingUpsert := newMemoryClaudeIDAliasStore()
	failingUpsert.secret = testClaudeIDSecretHex
	failingUpsert.upsertErr = assert.AnError
	sanitizer = newTestClaudeIDSanitizer(failingUpsert, &clock)
	partial := string(sanitizer.SanitizeBufferedJSON(ctx, body))
	assert.Contains(t, partial, `"id":"toolu_01Up"`)
	partialValue := decodeClaudeIDTestJSON(t, partial)
	assertClaudeIDAliasShape(t, partialValue["id"].(string), "msg_01")
}

func newClaudeIDTestRelayInfo(format types.RelayFormat, pureClaude, sanitization bool) *relaycommon.RelayInfo {
	return &relaycommon.RelayInfo{
		ChannelMeta: &relaycommon.ChannelMeta{
			ChannelSetting: dto.ChannelSettings{
				PureClaude:           pureClaude,
				ClaudeIDSanitization: sanitization,
			},
		},
		RelayFormat: format,
	}
}

func TestClaudeIDSanitizationSwitchRequiresPureClaudeAndClaudeFormat(t *testing.T) {
	clock := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	store := newMemoryClaudeIDAliasStore()
	store.secret = testClaudeIDSecretHex
	restore := withClaudeIDSanitizerForTest(newTestClaudeIDSanitizer(store, &clock))
	t.Cleanup(restore)

	body := []byte(`{"type":"message","id":"msg_01Plain","content":[]}`)
	enabled := newClaudeIDTestRelayInfo(types.RelayFormatClaude, true, true)
	raw := newClaudeIDTestRelayInfo(types.RelayFormatClaude, false, false)

	assert.Equal(t, string(body), string(SanitizeClaudeResponseBody(nil, raw, body)), "switch off must pass through")
	assert.Equal(t, "data", SanitizeClaudeStreamEventData(nil, raw, "data"))
	assert.True(t, ClaudeIDSanitizationEnabled(enabled))
	assert.False(t, ClaudeIDSanitizationEnabled(raw))

	// PureClaude off, sanitization on: still off.
	pureOff := newClaudeIDTestRelayInfo(types.RelayFormatClaude, false, true)
	assert.False(t, ClaudeIDSanitizationEnabled(pureOff))

	masked := SanitizeClaudeResponseBody(nil, enabled, body)
	assert.NotEqual(t, string(body), string(masked))
	maskedValue := decodeClaudeIDTestJSON(t, string(masked))
	assertClaudeIDAliasShape(t, maskedValue["id"].(string), "msg_01")

	// Non-Claude client formats are out of scope.
	openAI := newClaudeIDTestRelayInfo(types.RelayFormatOpenAI, true, true)
	assert.Equal(t, string(body), string(SanitizeClaudeResponseBody(nil, openAI, body)))
}

func TestClaudeIDSanitizationWiredIntoNonStreamResponseAndHeaders(t *testing.T) {
	gin.SetMode(gin.TestMode)
	clock := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	store := newMemoryClaudeIDAliasStore()
	store.secret = testClaudeIDSecretHex
	t.Cleanup(withClaudeIDSanitizerForTest(newTestClaudeIDSanitizer(store, &clock)))

	body := []byte(`{"id":"msg_01UpstreamNonStream","type":"message","role":"assistant","content":[{"type":"tool_use","id":"toolu_01UpTool","name":"read_file","input":{}}],"request_id":"req_upstream-body","usage":{"input_tokens":2,"output_tokens":1}}`)

	run := func(pureClaude, sanitization bool) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		info := newClaudeIDTestRelayInfo(types.RelayFormatClaude, pureClaude, sanitization)
		info.OriginModelName = "claude-opus-4-8"
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header: http.Header{
				"Content-Type": {"application/json"},
				"Request-Id":   {"upstream-req-1"},
				"X-Request-Id": {"upstream-xreq-1"},
			},
		}
		err := HandleClaudeResponseData(c, info, &ClaudeResponseInfo{Usage: &dto.Usage{}}, resp, body)
		require.Nil(t, err)
		return w
	}

	enabled := run(true, true)
	out := enabled.Body.String()
	require.NotEqual(t, string(body), out)
	value := decodeClaudeIDTestJSON(t, out)
	assertClaudeIDAliasShape(t, value["id"].(string), "msg_01")
	assertClaudeIDAliasShape(t, value["request_id"].(string), "req_01")
	block := value["content"].([]any)[0].(map[string]any)
	assertClaudeIDAliasShape(t, block["id"].(string), "toolu_01")
	assertClaudeIDAliasShape(t, enabled.Header().Get("Request-Id"), "req_01")
	assertClaudeIDAliasShape(t, enabled.Header().Get("X-Request-Id"), "req_01")
	assert.NotContains(t, out, "msg_01UpstreamNonStream")

	disabled := run(true, false)
	assert.Equal(t, string(body), disabled.Body.String(), "switch off must pass the body through byte-for-byte")
	assert.Equal(t, "upstream-req-1", disabled.Header().Get("Request-Id"))
	assert.Equal(t, "upstream-xreq-1", disabled.Header().Get("X-Request-Id"))
}

func TestEnsureClaudeRequestIDHeaderFollowsSanitizationSwitch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	clock := time.Date(2026, 12, 23, 5, 30, 0, 0, time.UTC)
	store := newMemoryClaudeIDAliasStore()
	store.secret = testClaudeIDSecretHex
	t.Cleanup(withClaudeIDSanitizerForTest(newTestClaudeIDSanitizer(store, &clock)))

	run := func(info *relaycommon.RelayInfo, existing string) string {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		if existing != "" {
			c.Writer.Header().Set(claudeLocalRequestIDHeader, existing)
		}
		EnsureClaudeRequestIDHeader(c, info)
		return w.Header().Get(claudeLocalRequestIDHeader)
	}
	enabled := newClaudeIDTestRelayInfo(types.RelayFormatClaude, true, true)
	req1 := run(enabled, "")
	_, ts1 := decodeClaudeBase58UUID(t, req1, "req_01")
	assert.Equal(t, clock.UnixMilli(), ts1)

	clock = clock.Add(2 * time.Second)
	req2 := run(enabled, "")
	_, ts2 := decodeClaudeBase58UUID(t, req2, "req_01")
	assert.Greater(t, ts2, ts1)
	assert.Greater(t, req2, req1, "Request-Id must be time-ordered")

	assert.Equal(t, "upstream-req", run(enabled, "upstream-req"), "existing header must be kept")
	assert.Empty(t, run(newClaudeIDTestRelayInfo(types.RelayFormatClaude, true, false), ""))
	assert.Empty(t, run(newClaudeIDTestRelayInfo(types.RelayFormatClaude, false, true), ""))
	assert.Empty(t, run(newClaudeIDTestRelayInfo(types.RelayFormatOpenAI, true, true), ""))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	EnsureClaudeRequestIDHeader(c, enabled)
	generated := w.Header().Get(claudeLocalRequestIDHeader)
	assertClaudeIDAliasShape(t, generated, "req_01")
	assert.Equal(t, generated, EffectiveClaudeErrorRequestID(c, "fallback-req"))
	EnsureClaudeRequestIDHeader(c, newClaudeIDTestRelayInfo(types.RelayFormatClaude, true, false))
	assert.Empty(t, w.Header().Get(claudeLocalRequestIDHeader), "a retry onto a channel without the switch must not keep the generated header")
	assert.Equal(t, "fallback-req", EffectiveClaudeErrorRequestID(c, "fallback-req"))
}

func TestSameRequestAlignmentBetweenRequestIDAndMessageID(t *testing.T) {
	gin.SetMode(gin.TestMode)
	clock := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	store := newMemoryClaudeIDAliasStore()
	store.secret = testClaudeIDSecretHex
	t.Cleanup(withClaudeIDSanitizerForTest(newTestClaudeIDSanitizer(store, &clock)))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	info := newClaudeIDTestRelayInfo(types.RelayFormatClaude, true, true)
	info.ChannelMeta.ChannelId = 73

	EnsureClaudeRequestIDHeader(c, info)
	reqID := w.Header().Get(claudeLocalRequestIDHeader)
	_, reqTs := decodeClaudeBase58UUID(t, reqID, "req_01")

	// Simulate a slow 3-second non-streaming upstream response.
	clock = clock.Add(3 * time.Second)
	body := []byte(`{"id":"msg_upstream","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}]}`)
	masked := SanitizeClaudeResponseBody(c, info, body)
	value := decodeClaudeIDTestJSON(t, string(masked))
	msgID := value["id"].(string)
	_, msgTs := decodeClaudeBase58UUID(t, msgID, "msg_01")

	assert.Greater(t, msgTs, reqTs, "msg_ timestamp must be strictly after Request-Id")
	assert.LessOrEqual(t, msgTs-reqTs, int64(50), "msg_ must share the request's millisecond window")
	assert.Equal(t, reqID[4:11], msgID[4:11], "req_ and msg_ must share the same time-ordered Base58 prefix")
}

func TestEnsureClaudeOrganizationIDHeader(t *testing.T) {
	gin.SetMode(gin.TestMode)
	clock := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	store := newMemoryClaudeIDAliasStore()
	store.secret = testClaudeIDSecretHex
	t.Cleanup(withClaudeIDSanitizerForTest(newTestClaudeIDSanitizer(store, &clock)))

	uuidV5 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-5[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	run := func(info *relaycommon.RelayInfo, upstream string) string {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		resp := &http.Response{StatusCode: http.StatusOK, Header: http.Header{}}
		if upstream != "" {
			resp.Header.Set(claudeOrganizationIDHeader, upstream)
		}
		EnsureClaudeOrganizationIDHeader(c, resp, info)
		return w.Header().Get(claudeOrganizationIDHeader)
	}
	ch73 := newClaudeIDTestRelayInfo(types.RelayFormatClaude, true, true)
	ch73.ChannelMeta.ChannelId = 73
	org1 := run(ch73, "")
	org2 := run(ch73, "")
	assert.Regexp(t, uuidV5, org1)
	assert.Equal(t, org1, org2, "same channel must produce a stable deterministic UUIDv5")

	ch74 := newClaudeIDTestRelayInfo(types.RelayFormatClaude, true, true)
	ch74.ChannelMeta.ChannelId = 74
	org74 := run(ch74, "")
	assert.Regexp(t, uuidV5, org74)
	assert.NotEqual(t, org1, org74, "different channels must derive distinct organization IDs")

	const configuredOrg = "550e8400-e29b-41d4-a716-446655440000"
	chConfigured := newClaudeIDTestRelayInfo(types.RelayFormatClaude, true, true)
	chConfigured.ChannelMeta.ChannelId = 73
	chConfigured.ChannelMeta.ChannelSetting.ClaudeOrganizationID = "  550E8400-E29B-41D4-A716-446655440000  "
	assert.Equal(t, configuredOrg, run(chConfigured, ""), "valid channel override must be normalized and used")

	chInvalidCfg := newClaudeIDTestRelayInfo(types.RelayFormatClaude, true, true)
	chInvalidCfg.ChannelMeta.ChannelId = 73
	chInvalidCfg.ChannelMeta.ChannelSetting.ClaudeOrganizationID = "not-a-uuid"
	assert.Equal(t, org1, run(chInvalidCfg, ""), "invalid configured UUID must fall back to deterministic UUIDv5")

	const upstreamOrg = "1e6ed43a-ba93-48e8-bc1d-54adbae1b371"
	assert.Equal(t, upstreamOrg, run(chConfigured, upstreamOrg), "upstream value must take precedence")
	assert.Empty(t, run(newClaudeIDTestRelayInfo(types.RelayFormatClaude, true, false), ""))
	assert.Empty(t, run(newClaudeIDTestRelayInfo(types.RelayFormatClaude, false, true), ""))
	assert.Empty(t, run(newClaudeIDTestRelayInfo(types.RelayFormatOpenAI, true, true), ""))
}

func TestDoResponseFillsOrganizationIDUnderSanitizationSwitch(t *testing.T) {
	gin.SetMode(gin.TestMode)
	clock := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	store := newMemoryClaudeIDAliasStore()
	store.secret = testClaudeIDSecretHex
	t.Cleanup(withClaudeIDSanitizerForTest(newTestClaudeIDSanitizer(store, &clock)))
	uuidV5 := regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-5[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)
	body := `{"id":"msg_01UpstreamOrg","type":"message","role":"assistant","content":[{"type":"text","text":"hi"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`

	run := func(sanitization bool) *httptest.ResponseRecorder {
		resp := &http.Response{
			StatusCode: http.StatusOK,
			Header:     http.Header{"Content-Type": {"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		info := newClaudeIDTestRelayInfo(types.RelayFormatClaude, true, sanitization)
		info.ChannelMeta.ChannelId = 73
		info.ChannelMeta.UpstreamModelName = "claude-x"
		_, err := (&Adaptor{}).DoResponse(c, resp, info)
		require.Nil(t, err)
		return w
	}

	firstOrg := run(true).Header().Get(claudeOrganizationIDHeader)
	secondOrg := run(true).Header().Get(claudeOrganizationIDHeader)
	assert.Regexp(t, uuidV5, firstOrg)
	assert.Equal(t, firstOrg, secondOrg)
	assert.Empty(t, run(false).Header().Get(claudeOrganizationIDHeader), "switch off must not add the header")
}

func TestClaudeIDSanitizationStreamKeepsServerToolConsistentAcrossEvents(t *testing.T) {
	gin.SetMode(gin.TestMode)
	clock := time.Date(2026, 12, 23, 6, 0, 0, 0, time.UTC)
	store := newMemoryClaudeIDAliasStore()
	store.secret = testClaudeIDSecretHex
	t.Cleanup(withClaudeIDSanitizerForTest(newTestClaudeIDSanitizer(store, &clock)))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
	info := newClaudeIDTestRelayInfo(types.RelayFormatClaude, true, true)

	EnsureClaudeRequestIDHeader(c, info)
	reqID := w.Header().Get(claudeLocalRequestIDHeader)
	_, reqTs := decodeClaudeBase58UUID(t, reqID, "req_01")

	evStart := SanitizeClaudeStreamEventData(c, info, `{"type":"message_start","message":{"id":"msg_up","type":"message","role":"assistant","content":[]}}`)
	msgID := decodeClaudeIDTestJSON(t, evStart)["message"].(map[string]any)["id"].(string)
	_, msgTs := decodeClaudeBase58UUID(t, msgID, "msg_01")
	assert.Greater(t, msgTs, reqTs)

	evToolUse := SanitizeClaudeStreamEventData(c, info, `{"type":"content_block_start","index":0,"content_block":{"type":"server_tool_use","id":"srvtoolu_up_1","name":"web_search","input":{}}}`)
	evToolResult := SanitizeClaudeStreamEventData(c, info, `{"type":"content_block_start","index":1,"content_block":{"type":"web_search_tool_result","tool_use_id":"srvtoolu_up_1","content":[]}}`)

	useID := decodeClaudeIDTestJSON(t, evToolUse)["content_block"].(map[string]any)["id"].(string)
	resultID := decodeClaudeIDTestJSON(t, evToolResult)["content_block"].(map[string]any)["tool_use_id"].(string)
	assertClaudeIDAliasShape(t, useID, "srvtoolu_01")
	assert.Equal(t, useID, resultID, "server_tool_use and web_search_tool_result in the same stream must map to the exact same UUIDv7 alias")
}

func TestClaudeIDSanitizationWiredIntoStreamEvents(t *testing.T) {
	gin.SetMode(gin.TestMode)
	clock := time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC)
	store := newMemoryClaudeIDAliasStore()
	store.secret = testClaudeIDSecretHex
	t.Cleanup(withClaudeIDSanitizerForTest(newTestClaudeIDSanitizer(store, &clock)))

	messageStart := `{"type":"message_start","message":{"id":"msg_01UpstreamStream","type":"message","role":"assistant","content":[],"model":"claude-opus-4-8","usage":{"input_tokens":2,"output_tokens":0}}}`
	blockStart := `{"type":"content_block_start","index":0,"content_block":{"type":"tool_use","id":"toolu_01UpStreamTool","name":"read_file","input":{}}}`

	run := func(pureClaude, sanitization bool, data string) string {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Request = httptest.NewRequest(http.MethodPost, "/v1/messages", nil)
		info := newClaudeIDTestRelayInfo(types.RelayFormatClaude, pureClaude, sanitization)
		info.OriginModelName = "claude-opus-4-8"
		info.IsStream = true
		claudeInfo := &ClaudeResponseInfo{ResponseText: strings.Builder{}, Usage: &dto.Usage{}}
		err := HandleStreamResponseData(c, info, claudeInfo, data)
		require.Nil(t, err)
		return w.Body.String()
	}

	enabledStart := run(true, true, messageStart)
	assert.NotContains(t, enabledStart, "msg_01UpstreamStream")
	assert.Contains(t, enabledStart, "msg_01")
	enabledBlock := run(true, true, blockStart)
	assert.NotContains(t, enabledBlock, "toolu_01UpStreamTool")
	assert.Contains(t, enabledBlock, "toolu_01")

	disabledStart := run(true, false, messageStart)
	assert.Contains(t, disabledStart, "msg_01UpstreamStream", "switch off must pass stream data through")
}
