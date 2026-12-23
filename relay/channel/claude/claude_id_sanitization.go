package claude

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/QuantumNous/new-api/common"
	"github.com/QuantumNous/new-api/logger"
	"github.com/QuantumNous/new-api/model"
	relaycommon "github.com/QuantumNous/new-api/relay/common"
	"github.com/QuantumNous/new-api/relaykit/types"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

const (
	claudeOrganizationIDHeader     = "Anthropic-Organization-Id"
	claudeLocalRequestIDHeader     = "Request-Id"
	claudeLocalRequestIDContextKey = "claude_local_request_id_generated"
	claudeIDRequestStateContextKey = "claude_id_sanitization_request_state"
)

// claudeOrganizationIDNamespace is the fixed RFC 4122 namespace UUID used to
// derive deterministic per-channel Anthropic-Organization-Id (UUIDv5) values.
var claudeOrganizationIDNamespace = uuid.MustParse("7c9e6679-7425-40de-944b-e07fc1f90ae7")

// Claude 响应标识脱敏：把上游返回的 Message ID、Tool Use ID、Request ID
// 替换为符合 Anthropic 官方规范的 RFC 9562 UUIDv7 + Bitcoin Base58 标识，
// 并为 Anthropic-Organization-Id 提供渠道级稳定的 RFC 4122 UUIDv5（支持渠道配置覆盖）。
//
// 编码规则：
//   - Message ID: msg_01 + 22 位 Bitcoin Base58（UUIDv7，与同请求 Request-Id 时间前缀一致且略晚）
//   - Tool Use ID: 普通工具 toolu_01 + 22 位，服务端工具 srvtoolu_01 + 22 位（UUIDv7，落库 7 天逆向映射）
//   - Request ID: req_01 + 22 位 Bitcoin Base58（UUIDv7，时间单调递增）
//   - Organization ID: 上游透传 > 渠道配置 claude_organization_id > 渠道级确定性 UUIDv5
//
// 所有路径 fail-open：密钥/数据库不可用时保留上游原 ID。
// 仅在渠道同时开启 pure_claude 与 claude_id_sanitization 时生效。

const (
	claudeIDAliasTTL       = 7 * 24 * time.Hour
	claudeIDPruneBatch     = 1000
	claudeIDSecretRetryGap = 5 * time.Second
	claudeIDDBOpTimeout    = 3 * time.Second
	claudeIDAlphabet       = common.ClaudeIDBase58Alphabet
	claudeIDFixedSuffixLen = 22
)

type claudeIDAliasStore interface {
	LoadOrCreateSecret(ctx context.Context, candidateHex string) (string, error)
	UpsertAlias(ctx context.Context, aliasID, upstreamID string, expiresAt time.Time) error
	LookupAndRenewAliases(ctx context.Context, aliases []string, now, renewTo time.Time) (map[string]string, error)
	DeleteExpiredAliases(ctx context.Context, now time.Time, limit int) (int64, error)
}

type modelClaudeIDAliasStore struct{}

func (modelClaudeIDAliasStore) LoadOrCreateSecret(ctx context.Context, candidateHex string) (string, error) {
	return model.LoadOrCreateClaudeIDSecret(ctx, candidateHex)
}

func (modelClaudeIDAliasStore) UpsertAlias(ctx context.Context, aliasID, upstreamID string, expiresAt time.Time) error {
	return model.UpsertClaudeIDAlias(ctx, aliasID, upstreamID, expiresAt)
}

func (modelClaudeIDAliasStore) LookupAndRenewAliases(ctx context.Context, aliases []string, now, renewTo time.Time) (map[string]string, error) {
	return model.LookupAndRenewClaudeIDAliases(ctx, aliases, now, renewTo)
}

func (modelClaudeIDAliasStore) DeleteExpiredAliases(ctx context.Context, now time.Time, limit int) (int64, error) {
	return model.DeleteExpiredClaudeIDAliases(ctx, now, limit)
}

type claudeIDKind uint8

const (
	claudeIDKindMessage claudeIDKind = iota
	claudeIDKindTool
	claudeIDKindRequest
)

type claudeIDPathSeg struct {
	key     string
	index   int
	isIndex bool
}

type claudeIDSite struct {
	path       []claudeIDPathSeg
	kind       claudeIDKind
	original   string
	serverHint bool
}

type claudeIDCacheEntry struct {
	upstreamID string
	expiresAt  time.Time
}

type claudeIDToolKey struct {
	original   string
	serverHint bool
}

type claudeIDRequestState struct {
	mu          sync.Mutex
	reqTsMs     int64
	reqID       string
	msgAliases  map[string]string
	reqAliases  map[string]string
	toolAliases map[claudeIDToolKey]string
}

func getClaudeIDRequestState(c *gin.Context) *claudeIDRequestState {
	if c == nil {
		return nil
	}
	v, ok := c.Get(claudeIDRequestStateContextKey)
	if !ok || v == nil {
		return nil
	}
	state, _ := v.(*claudeIDRequestState)
	return state
}

func getOrCreateClaudeIDRequestState(c *gin.Context) *claudeIDRequestState {
	if c == nil {
		return nil
	}
	if state := getClaudeIDRequestState(c); state != nil {
		return state
	}
	state := &claudeIDRequestState{}
	c.Set(claudeIDRequestStateContextKey, state)
	return state
}

type claudeIDSanitizer struct {
	store claudeIDAliasStore

	secret            atomic.Pointer[[32]byte]
	secretMu          sync.Mutex
	lastSecretAttempt time.Time

	v7Mu      sync.Mutex
	lastV7Ms  int64
	lastV7Seq uint16

	cache sync.Map // alias -> claudeIDCacheEntry

	pruneMu   sync.Mutex
	lastPrune time.Time

	now func() time.Time
}

func newClaudeIDSanitizer(store claudeIDAliasStore) *claudeIDSanitizer {
	return &claudeIDSanitizer{store: store, now: time.Now}
}

var defaultClaudeIDSanitizer = newClaudeIDSanitizer(modelClaudeIDAliasStore{})

// claudeIDSanitizerOverride lets tests replace the runtime sanitizer with one
// backed by an in-memory store; nil means the default DB-backed sanitizer.
var claudeIDSanitizerOverride atomic.Pointer[claudeIDSanitizer]

func withClaudeIDSanitizerForTest(s *claudeIDSanitizer) func() {
	previous := claudeIDSanitizerOverride.Swap(s)
	return func() {
		claudeIDSanitizerOverride.Store(previous)
	}
}

func currentClaudeIDSanitizer() *claudeIDSanitizer {
	if s := claudeIDSanitizerOverride.Load(); s != nil {
		return s
	}
	return defaultClaudeIDSanitizer
}

// ClaudeIDSanitizationEnabled reports whether this channel masks Claude
// response identifiers. The switch only takes effect together with PureClaude.
func ClaudeIDSanitizationEnabled(info *relaycommon.RelayInfo) bool {
	if info == nil || !info.HasChannelMeta() {
		return false
	}
	return info.ChannelSetting.PureClaude && info.ChannelSetting.ClaudeIDSanitization
}

func requestContext(c *gin.Context) context.Context {
	if c != nil && c.Request != nil {
		return c.Request.Context()
	}
	return context.Background()
}

func (s *claudeIDSanitizer) clock() time.Time {
	if s != nil && s.now != nil {
		return s.now()
	}
	return time.Now()
}

// ensureSecret loads or first creates the deployment HMAC secret. On failure it
// returns nil (callers fail open) and backs off for claudeIDSecretRetryGap so a
// broken database is not hit on every request.
func (s *claudeIDSanitizer) ensureSecret(ctx context.Context) *[32]byte {
	if s == nil {
		return nil
	}
	if key := s.secret.Load(); key != nil {
		return key
	}
	if ctx == nil {
		ctx = context.Background()
	}
	s.secretMu.Lock()
	defer s.secretMu.Unlock()
	if key := s.secret.Load(); key != nil {
		return key
	}
	if s.store == nil {
		return nil
	}
	now := s.clock()
	if !s.lastSecretAttempt.IsZero() && now.Sub(s.lastSecretAttempt) < claudeIDSecretRetryGap {
		return nil
	}
	s.lastSecretAttempt = now

	candidate := make([]byte, 32)
	if _, err := rand.Read(candidate); err != nil {
		logger.LogWarn(ctx, "claude_id_sanitization.secret_rand_failed: "+err.Error())
		return nil
	}
	dbCtx, cancel := context.WithTimeout(ctx, claudeIDDBOpTimeout)
	defer cancel()
	storedHex, err := s.store.LoadOrCreateSecret(dbCtx, hex.EncodeToString(candidate))
	if err != nil {
		logger.LogWarn(ctx, "claude_id_sanitization.secret_load_failed: "+err.Error())
		return nil
	}
	decoded, err := hex.DecodeString(strings.TrimSpace(storedHex))
	if err != nil || len(decoded) != 32 {
		logger.LogWarn(ctx, "claude_id_sanitization.secret_malformed")
		return nil
	}
	var key [32]byte
	copy(key[:], decoded)
	s.secret.Store(&key)
	return &key
}

// ── RFC 9562 UUIDv7 + Base58 标识生成 ───────────────────────────────────────

func claudeCryptoRandBytes(buf []byte) {
	if _, err := rand.Read(buf); err != nil {
		u := uuid.New()
		for i := range buf {
			buf[i] = u[i%len(u)]
		}
	}
}

func claudeCryptoRandUint16() uint16 {
	var b [2]byte
	claudeCryptoRandBytes(b[:])
	return binary.BigEndian.Uint16(b[:])
}

func (s *claudeIDSanitizer) nextV7IDWithMin(prefix string, minMs int64) (string, int64) {
	nowMs := s.clock().UnixMilli()
	if nowMs < minMs {
		nowMs = minMs
	}

	s.v7Mu.Lock()
	if nowMs > s.lastV7Ms {
		s.lastV7Ms = nowMs
		// Clear top bit of 12-bit rand_a so up to 2048 sequential calls in the
		// same millisecond stay monotonic without advancing the millisecond.
		s.lastV7Seq = claudeCryptoRandUint16() & 0x07ff
	} else {
		s.lastV7Seq++
		if s.lastV7Seq > 0x0fff {
			s.lastV7Ms++
			s.lastV7Seq = claudeCryptoRandUint16() & 0x07ff
		}
	}
	ms := s.lastV7Ms
	seq := s.lastV7Seq
	s.v7Mu.Unlock()

	var randB [8]byte
	claudeCryptoRandBytes(randB[:])
	return common.FormatClaudeUUIDv7(prefix, ms, seq, randB), ms
}

func (s *claudeIDSanitizer) nextV7ID(prefix string) (string, int64) {
	return s.nextV7IDWithMin(prefix, 0)
}

func (s *claudeIDSanitizer) newV7IDAtMs(prefix string, tsMs int64) string {
	var raw [10]byte
	claudeCryptoRandBytes(raw[:])
	randA := binary.BigEndian.Uint16(raw[0:2]) & 0x0fff
	var randB [8]byte
	copy(randB[:], raw[2:10])
	return common.FormatClaudeUUIDv7(prefix, tsMs, randA, randB)
}

func (s *claudeIDSanitizer) resolveMessageID(state *claudeIDRequestState, original string) string {
	if state != nil {
		state.mu.Lock()
		if existing, ok := state.msgAliases[original]; ok {
			state.mu.Unlock()
			return existing
		}
		reqTsMs := state.reqTsMs
		state.mu.Unlock()

		var alias string
		if reqTsMs > 0 {
			nowMs := s.clock().UnixMilli()
			var targetMs int64
			if nowMs > reqTsMs && nowMs <= reqTsMs+50 {
				targetMs = nowMs
			} else {
				// Anchor message creation 1..4ms after Request-Id so non-streaming
				// responses match official req_ -> msg_ timestamp alignment.
				targetMs = reqTsMs + 1 + int64(claudeCryptoRandUint16()%4)
			}
			alias = s.newV7IDAtMs("msg_01", targetMs)
		} else {
			alias, _ = s.nextV7ID("msg_01")
		}

		state.mu.Lock()
		if state.msgAliases == nil {
			state.msgAliases = make(map[string]string, 2)
		}
		if existing, ok := state.msgAliases[original]; ok {
			state.mu.Unlock()
			return existing
		}
		state.msgAliases[original] = alias
		state.mu.Unlock()
		return alias
	}
	alias, _ := s.nextV7ID("msg_01")
	return alias
}

func (s *claudeIDSanitizer) resolveRequestID(state *claudeIDRequestState, original string) string {
	if state != nil {
		state.mu.Lock()
		if existing, ok := state.reqAliases[original]; ok {
			state.mu.Unlock()
			return existing
		}
		var alias string
		if state.reqID != "" && len(state.reqAliases) == 0 {
			alias = state.reqID
		} else if state.reqTsMs > 0 {
			alias = s.newV7IDAtMs("req_01", state.reqTsMs)
		} else {
			var tsMs int64
			alias, tsMs = s.nextV7ID("req_01")
			state.reqTsMs = tsMs
			if state.reqID == "" {
				state.reqID = alias
			}
		}
		if state.reqAliases == nil {
			state.reqAliases = make(map[string]string, 2)
		}
		state.reqAliases[original] = alias
		state.mu.Unlock()
		return alias
	}
	alias, _ := s.nextV7ID("req_01")
	return alias
}

func (s *claudeIDSanitizer) channelOrganizationID(ctx context.Context, channelID int) string {
	ns := claudeOrganizationIDNamespace
	if secret := s.ensureSecret(ctx); secret != nil {
		ns = uuid.NewSHA1(claudeOrganizationIDNamespace, secret[:])
	}
	return uuid.NewSHA1(ns, []byte(fmt.Sprintf("channel:%d", channelID))).String()
}

// ── JSON 站点扫描 ────────────────────────────────────────────────────────────

func isClaudeServerToolType(typ string) bool {
	return strings.Contains(typ, "server_tool_use") ||
		strings.HasPrefix(typ, "web_search_tool_result") ||
		strings.HasPrefix(typ, "web_fetch_tool_result") ||
		strings.HasPrefix(typ, "code_execution_tool_result") ||
		strings.HasPrefix(typ, "bash_code_execution_tool_result") ||
		strings.HasPrefix(typ, "text_editor_code_execution_tool_result") ||
		strings.HasPrefix(typ, "tool_search_tool_result")
}

func claudeIDPathKey(path []claudeIDPathSeg, key string) []claudeIDPathSeg {
	next := make([]claudeIDPathSeg, len(path)+1)
	copy(next, path)
	next[len(path)] = claudeIDPathSeg{key: key}
	return next
}

func claudeIDPathIndex(path []claudeIDPathSeg, index int) []claudeIDPathSeg {
	next := make([]claudeIDPathSeg, len(path)+1)
	copy(next, path)
	next[len(path)] = claudeIDPathSeg{index: index, isIndex: true}
	return next
}

func walkClaudeIDSites(value any, path []claudeIDPathSeg, out *[]claudeIDSite) {
	switch node := value.(type) {
	case map[string]any:
		blockType, _ := node["type"].(string)
		if strings.Contains(blockType, "tool_use") {
			if id, ok := node["id"].(string); ok && id != "" {
				*out = append(*out, claudeIDSite{
					path:       claudeIDPathKey(path, "id"),
					kind:       claudeIDKindTool,
					original:   id,
					serverHint: isClaudeServerToolType(blockType),
				})
			}
		}
		if toolUseID, ok := node["tool_use_id"].(string); ok && toolUseID != "" {
			*out = append(*out, claudeIDSite{
				path:       claudeIDPathKey(path, "tool_use_id"),
				kind:       claudeIDKindTool,
				original:   toolUseID,
				serverHint: isClaudeServerToolType(blockType),
			})
		}
		for key, child := range node {
			if key == "request_id" || key == "request-id" {
				if s, ok := child.(string); ok && s != "" {
					*out = append(*out, claudeIDSite{
						path:     claudeIDPathKey(path, key),
						kind:     claudeIDKindRequest,
						original: s,
					})
					continue
				}
			}
			walkClaudeIDSites(child, claudeIDPathKey(path, key), out)
		}
	case []any:
		for i, child := range node {
			walkClaudeIDSites(child, claudeIDPathIndex(path, i), out)
		}
	}
}

func claudeIDSetStringAt(root any, path []claudeIDPathSeg, expected, replacement string) bool {
	if len(path) == 0 {
		return false
	}
	seg := path[0]
	switch node := root.(type) {
	case map[string]any:
		if seg.isIndex {
			return false
		}
		child, ok := node[seg.key]
		if !ok {
			return false
		}
		if len(path) == 1 {
			s, ok := child.(string)
			if !ok || s != expected {
				return false
			}
			node[seg.key] = replacement
			return true
		}
		return claudeIDSetStringAt(child, path[1:], expected, replacement)
	case []any:
		if !seg.isIndex || seg.index < 0 || seg.index >= len(node) {
			return false
		}
		if len(path) == 1 {
			s, ok := node[seg.index].(string)
			if !ok || s != expected {
				return false
			}
			node[seg.index] = replacement
			return true
		}
		return claudeIDSetStringAt(node[seg.index], path[1:], expected, replacement)
	default:
		return false
	}
}

// ── 脱敏 ─────────────────────────────────────────────────────────────────────

type claudeIDSiteKey struct {
	kind       claudeIDKind
	original   string
	serverHint bool
}

func (s *claudeIDSanitizer) applyClaudeIDSites(ctx context.Context, state *claudeIDRequestState, root any, sites []claudeIDSite) int {
	if s == nil || len(sites) == 0 {
		return 0
	}
	computed := make(map[claudeIDSiteKey]*string)
	for _, site := range sites {
		key := claudeIDSiteKey{kind: site.kind, original: site.original, serverHint: site.serverHint}
		if _, exists := computed[key]; exists {
			continue
		}
		secret := s.ensureSecret(ctx)
		if secret == nil {
			computed[key] = nil
			continue
		}
		switch site.kind {
		case claudeIDKindMessage:
			alias := s.resolveMessageID(state, site.original)
			computed[key] = &alias
		case claudeIDKindRequest:
			alias := s.resolveRequestID(state, site.original)
			computed[key] = &alias
		case claudeIDKindTool:
			computed[key] = s.aliasToolAndPersist(ctx, state, site.original, site.serverHint)
		}
	}

	changed := 0
	for _, site := range sites {
		key := claudeIDSiteKey{kind: site.kind, original: site.original, serverHint: site.serverHint}
		alias := computed[key]
		if alias == nil {
			continue
		}
		if claudeIDSetStringAt(root, site.path, site.original, *alias) {
			changed++
		}
	}
	return changed
}

func (s *claudeIDSanitizer) aliasToolAndPersist(ctx context.Context, state *claudeIDRequestState, upstreamID string, serverHint bool) *string {
	toolKey := claudeIDToolKey{original: upstreamID, serverHint: serverHint}
	var minMs int64
	if state != nil {
		state.mu.Lock()
		if existing, ok := state.toolAliases[toolKey]; ok {
			state.mu.Unlock()
			return &existing
		}
		if state.reqTsMs > 0 {
			minMs = state.reqTsMs + 2
		}
		state.mu.Unlock()
	}

	prefix := "toolu_01"
	if serverHint {
		prefix = "srvtoolu_01"
	}
	alias, _ := s.nextV7IDWithMin(prefix, minMs)
	expiresAt := s.clock().Add(claudeIDAliasTTL)
	if s.store == nil {
		logger.LogWarn(ctx, "claude_id_sanitization.store_unavailable_keep_tool_id")
		return nil
	}
	s.maybePruneExpired(ctx)
	dbCtx, cancel := context.WithTimeout(ctx, claudeIDDBOpTimeout)
	defer cancel()
	if err := s.store.UpsertAlias(dbCtx, alias, upstreamID, expiresAt); err != nil {
		logger.LogWarn(ctx, "claude_id_sanitization.persist_tool_alias_failed: "+err.Error())
		return nil
	}
	s.cache.Store(alias, claudeIDCacheEntry{upstreamID: upstreamID, expiresAt: expiresAt})
	if state != nil {
		state.mu.Lock()
		if state.toolAliases == nil {
			state.toolAliases = make(map[claudeIDToolKey]string, 4)
		}
		state.toolAliases[toolKey] = alias
		state.mu.Unlock()
	}
	return &alias
}

// maybePruneExpired removes expired tool alias rows at most once per hour.
func (s *claudeIDSanitizer) maybePruneExpired(ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	s.pruneMu.Lock()
	defer s.pruneMu.Unlock()
	now := s.clock()
	if !s.lastPrune.IsZero() && now.Sub(s.lastPrune) < time.Hour {
		return
	}
	s.lastPrune = now
	for i := 0; i < 10; i++ {
		dbCtx, cancel := context.WithTimeout(ctx, claudeIDDBOpTimeout)
		n, err := s.store.DeleteExpiredAliases(dbCtx, now, claudeIDPruneBatch)
		cancel()
		if err != nil {
			logger.LogWarn(ctx, "claude_id_sanitization.prune_failed: "+err.Error())
			return
		}
		if n < claudeIDPruneBatch {
			return
		}
	}
	now = s.clock()
	s.cache.Range(func(key, value any) bool {
		entry, ok := value.(claudeIDCacheEntry)
		if ok && !entry.expiresAt.After(now) {
			s.cache.Delete(key)
		}
		return true
	})
}

func appendClaudeMessageSite(value any, sites *[]claudeIDSite) {
	root, ok := value.(map[string]any)
	if !ok {
		return
	}
	if typ, _ := root["type"].(string); typ != "message" {
		return
	}
	if id, ok := root["id"].(string); ok && id != "" {
		*sites = append(*sites, claudeIDSite{
			path:     []claudeIDPathSeg{{key: "id"}},
			kind:     claudeIDKindMessage,
			original: id,
		})
	}
}

func (s *claudeIDSanitizer) sanitizeBufferedValue(ctx context.Context, state *claudeIDRequestState, value any) int {
	sites := make([]claudeIDSite, 0, 4)
	appendClaudeMessageSite(value, &sites)
	walkClaudeIDSites(value, nil, &sites)
	if len(sites) == 0 {
		return 0
	}
	return s.applyClaudeIDSites(ctx, state, value, sites)
}

func (s *claudeIDSanitizer) sanitizeSSEValue(ctx context.Context, state *claudeIDRequestState, value any) int {
	sites := make([]claudeIDSite, 0, 4)
	if root, ok := value.(map[string]any); ok {
		if typ, _ := root["type"].(string); typ == "message_start" {
			if message, ok := root["message"].(map[string]any); ok {
				if id, ok := message["id"].(string); ok && id != "" {
					sites = append(sites, claudeIDSite{
						path:     []claudeIDPathSeg{{key: "message"}, {key: "id"}},
						kind:     claudeIDKindMessage,
						original: id,
					})
				}
			}
		}
	}
	walkClaudeIDSites(value, nil, &sites)
	if len(sites) == 0 {
		return 0
	}
	return s.applyClaudeIDSites(ctx, state, value, sites)
}

// SanitizeBufferedJSON masks identifiers in a complete JSON response body.
// Unchanged or unparseable bodies are returned as-is.
func (s *claudeIDSanitizer) SanitizeBufferedJSON(ctx context.Context, body []byte) []byte {
	return s.sanitizeBufferedJSONWithState(ctx, nil, body)
}

func (s *claudeIDSanitizer) sanitizeBufferedJSONWithState(ctx context.Context, state *claudeIDRequestState, body []byte) []byte {
	if s == nil || len(body) == 0 {
		return body
	}
	value, ok := common.DecodeJsonValue(body)
	if !ok {
		return body
	}
	if s.sanitizeBufferedValue(ctx, state, value) == 0 {
		return body
	}
	encoded, err := common.MarshalNoEscapeHTML(value)
	if err != nil {
		return body
	}
	return encoded
}

// SanitizeStreamEventData masks identifiers in one SSE data payload (the JSON
// after "data:"). The original string is returned when nothing changes.
func (s *claudeIDSanitizer) SanitizeStreamEventData(ctx context.Context, data string) string {
	return s.sanitizeStreamEventDataWithState(ctx, nil, data)
}

func (s *claudeIDSanitizer) sanitizeStreamEventDataWithState(ctx context.Context, state *claudeIDRequestState, data string) string {
	if s == nil || data == "" {
		return data
	}
	value, ok := common.DecodeJsonValue([]byte(data))
	if !ok {
		return data
	}
	if s.sanitizeSSEValue(ctx, state, value) == 0 {
		return data
	}
	encoded, err := common.MarshalNoEscapeHTML(value)
	if err != nil {
		return data
	}
	return string(encoded)
}

// SanitizeRequestIDHeader returns the alias for a request-id / x-request-id
// response header value; it fails open when the secret is unavailable.
func (s *claudeIDSanitizer) SanitizeRequestIDHeader(ctx context.Context, value string) string {
	return s.sanitizeRequestIDHeaderWithState(ctx, nil, value)
}

func (s *claudeIDSanitizer) sanitizeRequestIDHeaderWithState(ctx context.Context, state *claudeIDRequestState, value string) string {
	if s == nil || value == "" {
		return value
	}
	secret := s.ensureSecret(ctx)
	if secret == nil {
		return value
	}
	return s.resolveRequestID(state, value)
}

// ── 请求还原 ─────────────────────────────────────────────────────────────────

func (s *claudeIDSanitizer) lookupAliases(ctx context.Context, aliases []string, renewTo time.Time) map[string]string {
	if len(aliases) == 0 {
		return nil
	}
	if s.store != nil {
		dbCtx, cancel := context.WithTimeout(ctx, claudeIDDBOpTimeout)
		defer cancel()
		found, err := s.store.LookupAndRenewAliases(dbCtx, aliases, s.clock(), renewTo)
		if err == nil {
			for alias, upstream := range found {
				s.cache.Store(alias, claudeIDCacheEntry{upstreamID: upstream, expiresAt: renewTo})
			}
			return found
		}
		logger.LogWarn(ctx, "claude_id_sanitization.lookup_alias_failed: "+err.Error())
	}
	now := s.clock()
	fallback := make(map[string]string)
	for _, alias := range aliases {
		if value, ok := s.cache.Load(alias); ok {
			if entry, ok := value.(claudeIDCacheEntry); ok && entry.expiresAt.After(now) {
				fallback[alias] = entry.upstreamID
			}
		}
	}
	return fallback
}

// RestoreRequestToolIDs replaces tool-use aliases echoed back by the client in
// messages with their upstream original IDs. Unknown or expired aliases pass
// through untouched.
func (s *claudeIDSanitizer) RestoreRequestToolIDs(ctx context.Context, body []byte) []byte {
	if s == nil || len(body) == 0 {
		return body
	}
	value, ok := common.DecodeJsonValue(body)
	if !ok {
		return body
	}
	root, ok := value.(map[string]any)
	if !ok {
		return body
	}
	messages, exists := root["messages"]
	if !exists {
		return body
	}
	sites := make([]claudeIDSite, 0, 8)
	walkClaudeIDSites(messages, []claudeIDPathSeg{{key: "messages"}}, &sites)
	toolSites := sites[:0]
	seen := make(map[string]struct{}, len(sites))
	aliases := make([]string, 0, len(sites))
	for _, site := range sites {
		if site.kind != claudeIDKindTool {
			continue
		}
		toolSites = append(toolSites, site)
		if _, ok := seen[site.original]; !ok {
			seen[site.original] = struct{}{}
			aliases = append(aliases, site.original)
		}
	}
	if len(toolSites) == 0 {
		return body
	}
	renewTo := s.clock().Add(claudeIDAliasTTL)
	mapping := s.lookupAliases(ctx, aliases, renewTo)
	if len(mapping) == 0 {
		return body
	}
	changed := 0
	for _, site := range toolSites {
		upstream, ok := mapping[site.original]
		if !ok {
			continue
		}
		if claudeIDSetStringAt(root, site.path, site.original, upstream) {
			changed++
		}
	}
	if changed == 0 {
		return body
	}
	encoded, err := common.MarshalNoEscapeHTML(root)
	if err != nil {
		return body
	}
	return encoded
}

// ── 渠道侧入口（开关关闭时完全透传）────────────────────────────────────────

// SanitizeClaudeResponseBody masks identifiers in a non-streaming Claude-format
// response body when the channel switch is on. Other formats pass through.
func SanitizeClaudeResponseBody(c *gin.Context, info *relaycommon.RelayInfo, body []byte) []byte {
	if !ClaudeIDSanitizationEnabled(info) || info.RelayFormat != types.RelayFormatClaude {
		return body
	}
	return currentClaudeIDSanitizer().sanitizeBufferedJSONWithState(requestContext(c), getOrCreateClaudeIDRequestState(c), body)
}

// SanitizeClaudeStreamEventData masks identifiers in one Claude-format SSE data
// payload when the channel switch is on. Other formats pass through.
func SanitizeClaudeStreamEventData(c *gin.Context, info *relaycommon.RelayInfo, data string) string {
	if !ClaudeIDSanitizationEnabled(info) || info.RelayFormat != types.RelayFormatClaude {
		return data
	}
	return currentClaudeIDSanitizer().sanitizeStreamEventDataWithState(requestContext(c), getOrCreateClaudeIDRequestState(c), data)
}

// EnsureClaudeRequestIDHeader generates an Anthropic-shaped RFC 9562 UUIDv7
// Request-Id for a claude_id_sanitization channel when no upstream or earlier
// value exists. It runs after channel selection so channels without the switch
// keep their previous headers, and records the timestamp on gin.Context so
// downstream msg_01 identifiers share the same time-ordered prefix.
func EnsureClaudeRequestIDHeader(c *gin.Context, info *relaycommon.RelayInfo) {
	if c == nil || c.Writer == nil {
		return
	}
	enabled := info != nil && info.RelayFormat == types.RelayFormatClaude && ClaudeIDSanitizationEnabled(info)
	if !enabled {
		if c.GetBool(claudeLocalRequestIDContextKey) {
			c.Writer.Header().Del(claudeLocalRequestIDHeader)
			c.Set(claudeLocalRequestIDContextKey, false)
			c.Set(claudeIDRequestStateContextKey, nil)
		}
		return
	}
	if headerNonEmpty(c.Writer.Header(), claudeLocalRequestIDHeader) {
		return
	}
	reqID, tsMs := currentClaudeIDSanitizer().nextV7ID("req_01")
	c.Writer.Header().Set(claudeLocalRequestIDHeader, reqID)
	c.Set(claudeLocalRequestIDContextKey, true)
	c.Set(claudeIDRequestStateContextKey, &claudeIDRequestState{
		reqTsMs: tsMs,
		reqID:   reqID,
	})
}

// EffectiveClaudeErrorRequestID returns the Request-Id generated under
// claude_id_sanitization when present on the response header, falling back to
// fallbackID so non-sanitized channels keep their existing error body behavior.
func EffectiveClaudeErrorRequestID(c *gin.Context, fallbackID string) string {
	if c != nil && c.GetBool(claudeLocalRequestIDContextKey) && c.Writer != nil {
		if id := headerValue(c.Writer.Header(), claudeLocalRequestIDHeader); id != "" {
			return id
		}
	}
	return fallbackID
}

// EnsureClaudeOrganizationIDHeader fills Anthropic-Organization-Id under the
// same pure_claude + claude_id_sanitization switch:
//  1. existing header or upstream response header is kept as-is;
//  2. optional valid UUID in ChannelSetting.ClaudeOrganizationID is used;
//  3. otherwise a stable deterministic channel-scoped RFC 4122 UUIDv5 is derived.
func EnsureClaudeOrganizationIDHeader(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) {
	if !ClaudeIDSanitizationEnabled(info) || info.RelayFormat != types.RelayFormatClaude {
		return
	}
	if c == nil || c.Writer == nil {
		return
	}
	if headerNonEmpty(c.Writer.Header(), claudeOrganizationIDHeader) {
		return
	}
	if resp != nil {
		if value := headerValue(resp.Header, claudeOrganizationIDHeader); value != "" {
			c.Writer.Header().Set(claudeOrganizationIDHeader, value)
			return
		}
	}
	if configured := strings.TrimSpace(info.ChannelSetting.ClaudeOrganizationID); configured != "" {
		if parsed, err := uuid.Parse(configured); err == nil {
			c.Writer.Header().Set(claudeOrganizationIDHeader, parsed.String())
			return
		}
	}
	orgID := currentClaudeIDSanitizer().channelOrganizationID(requestContext(c), info.GetChannelID())
	c.Writer.Header().Set(claudeOrganizationIDHeader, orgID)
}

func headerNonEmpty(header http.Header, name string) bool {
	return headerValue(header, name) != ""
}

func headerValue(header http.Header, name string) string {
	for key, values := range header {
		if !strings.EqualFold(key, name) {
			continue
		}
		for _, value := range values {
			if trimmed := strings.TrimSpace(value); trimmed != "" {
				return trimmed
			}
		}
	}
	return ""
}

// SanitizeClaudeResponseIDHeaders rewrites upstream request-id / x-request-id
// response headers to their aliases when the channel switch is on.
func SanitizeClaudeResponseIDHeaders(c *gin.Context, resp *http.Response, info *relaycommon.RelayInfo) {
	if resp == nil || !ClaudeIDSanitizationEnabled(info) || info.RelayFormat != types.RelayFormatClaude {
		return
	}
	sanitizer := currentClaudeIDSanitizer()
	ctx := requestContext(c)
	state := getOrCreateClaudeIDRequestState(c)
	for key, values := range resp.Header {
		if !strings.EqualFold(key, "request-id") && !strings.EqualFold(key, "x-request-id") {
			continue
		}
		masked := make([]string, len(values))
		for i, value := range values {
			masked[i] = sanitizer.sanitizeRequestIDHeaderWithState(ctx, state, value)
		}
		resp.Header[key] = masked
	}
}

// RestoreClaudeRequestToolIDs restores masked tool-use IDs in an outbound
// Claude-format request body when the channel switch is on.
func RestoreClaudeRequestToolIDs(c *gin.Context, info *relaycommon.RelayInfo, body []byte) []byte {
	if !ClaudeIDSanitizationEnabled(info) || info.RelayFormat != types.RelayFormatClaude {
		return body
	}
	return currentClaudeIDSanitizer().RestoreRequestToolIDs(requestContext(c), body)
}
