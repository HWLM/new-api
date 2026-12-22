package claude

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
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
)

// Claude 响应标识脱敏：把上游返回的 Message ID、Tool Use ID、Request ID
// 替换为 HMAC-SHA256 确定性别名（同一源 ID 稳定映射同一别名，保持 Claude
// 官方格式/长度）。Tool Use ID 额外保存 7 天逆向映射，客户端下一轮请求带回
// 别名时在转发上游前还原。
//
// 语义与 sub2api / hw_gateway 的 claude_id_sanitization 对齐：
//   - Message ID: 固定 msg_01 + 22 位 base62
//   - Tool Use ID: 普通工具固定 toolu_01 + 22 位，服务端工具固定 srvtoolu_01 + 22 位
//   - Request ID: 固定 req_01 + 22 位
//   - 后缀由 HMAC-SHA256(kind + 0x00 + 原始 ID) 确定性生成，输出长度固定
//
// 所有路径 fail-open：密钥/数据库不可用时保留上游原 ID。
// 仅在渠道同时开启 pure_claude 与 claude_id_sanitization 时生效。

const (
	claudeIDAliasTTL       = 7 * 24 * time.Hour
	claudeIDPruneBatch     = 1000
	claudeIDSecretRetryGap = 5 * time.Second
	claudeIDDBOpTimeout    = 3 * time.Second
	claudeIDAlphabet       = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789"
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

type claudeIDSanitizer struct {
	store claudeIDAliasStore

	secret            atomic.Pointer[[32]byte]
	secretMu          sync.Mutex
	lastSecretAttempt time.Time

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

// ── HMAC 别名生成 ────────────────────────────────────────────────────────────

func claudeIDHMACDigest(secret *[32]byte, kind, original string) [32]byte {
	mac := hmac.New(sha256.New, secret[:])
	mac.Write([]byte(kind))
	mac.Write([]byte{0})
	mac.Write([]byte(original))
	var out [32]byte
	copy(out[:], mac.Sum(nil))
	return out
}

func encodeClaudeIDBase62Suffix(digest [32]byte, length int) string {
	var b strings.Builder
	b.Grow(length)
	for i := 0; i < length; i++ {
		b.WriteByte(claudeIDAlphabet[int(digest[i%32])%len(claudeIDAlphabet)])
	}
	return b.String()
}

func aliasClaudeMessageID(secret *[32]byte, original string) string {
	digest := claudeIDHMACDigest(secret, "msg", original)
	return "msg_01" + encodeClaudeIDBase62Suffix(digest, claudeIDFixedSuffixLen)
}

func aliasClaudeRequestID(secret *[32]byte, original string) string {
	digest := claudeIDHMACDigest(secret, "req", original)
	return "req_01" + encodeClaudeIDBase62Suffix(digest, claudeIDFixedSuffixLen)
}

func aliasClaudeToolID(secret *[32]byte, original string, serverHint bool) string {
	prefix := "toolu_01"
	if serverHint {
		prefix = "srvtoolu_01"
	}
	digest := claudeIDHMACDigest(secret, "tool", original)
	return prefix + encodeClaudeIDBase62Suffix(digest, claudeIDFixedSuffixLen)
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

func (s *claudeIDSanitizer) applyClaudeIDSites(ctx context.Context, root any, sites []claudeIDSite) int {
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
			alias := aliasClaudeMessageID(secret, site.original)
			computed[key] = &alias
		case claudeIDKindRequest:
			alias := aliasClaudeRequestID(secret, site.original)
			computed[key] = &alias
		case claudeIDKindTool:
			computed[key] = s.aliasToolAndPersist(ctx, secret, site.original, site.serverHint)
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

func (s *claudeIDSanitizer) aliasToolAndPersist(ctx context.Context, secret *[32]byte, upstreamID string, serverHint bool) *string {
	alias := aliasClaudeToolID(secret, upstreamID, serverHint)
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

func (s *claudeIDSanitizer) sanitizeBufferedValue(ctx context.Context, value any) int {
	sites := make([]claudeIDSite, 0, 4)
	appendClaudeMessageSite(value, &sites)
	walkClaudeIDSites(value, nil, &sites)
	if len(sites) == 0 {
		return 0
	}
	return s.applyClaudeIDSites(ctx, value, sites)
}

func (s *claudeIDSanitizer) sanitizeSSEValue(ctx context.Context, value any) int {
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
	return s.applyClaudeIDSites(ctx, value, sites)
}

// SanitizeBufferedJSON masks identifiers in a complete JSON response body.
// Unchanged or unparseable bodies are returned as-is.
func (s *claudeIDSanitizer) SanitizeBufferedJSON(ctx context.Context, body []byte) []byte {
	if s == nil || len(body) == 0 {
		return body
	}
	value, ok := common.DecodeJsonValue(body)
	if !ok {
		return body
	}
	if s.sanitizeBufferedValue(ctx, value) == 0 {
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
	if s == nil || data == "" {
		return data
	}
	value, ok := common.DecodeJsonValue([]byte(data))
	if !ok {
		return data
	}
	if s.sanitizeSSEValue(ctx, value) == 0 {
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
	if s == nil || value == "" {
		return value
	}
	secret := s.ensureSecret(ctx)
	if secret == nil {
		return value
	}
	return aliasClaudeRequestID(secret, value)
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
	return currentClaudeIDSanitizer().SanitizeBufferedJSON(requestContext(c), body)
}

// SanitizeClaudeStreamEventData masks identifiers in one Claude-format SSE data
// payload when the channel switch is on. Other formats pass through.
func SanitizeClaudeStreamEventData(c *gin.Context, info *relaycommon.RelayInfo, data string) string {
	if !ClaudeIDSanitizationEnabled(info) || info.RelayFormat != types.RelayFormatClaude {
		return data
	}
	return currentClaudeIDSanitizer().SanitizeStreamEventData(requestContext(c), data)
}

// EnsureClaudeRequestIDHeader generates an Anthropic-shaped Request-Id for a
// claude_id_sanitization channel when no upstream or earlier value exists. It
// runs after channel selection so channels without the switch keep their
// previous headers. An upstream Request-Id still overrides this on the
// non-streaming path and is HMAC-aliased when sanitization is on.
func EnsureClaudeRequestIDHeader(c *gin.Context, info *relaycommon.RelayInfo) {
	if c == nil || c.Writer == nil {
		return
	}
	enabled := info != nil && info.RelayFormat == types.RelayFormatClaude && ClaudeIDSanitizationEnabled(info)
	if !enabled {
		if c.GetBool(claudeLocalRequestIDContextKey) {
			c.Writer.Header().Del(claudeLocalRequestIDHeader)
			c.Set(claudeLocalRequestIDContextKey, false)
		}
		return
	}
	if headerNonEmpty(c.Writer.Header(), claudeLocalRequestIDHeader) {
		return
	}
	c.Writer.Header().Set(claudeLocalRequestIDHeader, common.NewClaudeRequestId())
	c.Set(claudeLocalRequestIDContextKey, true)
}

// EnsureClaudeOrganizationIDHeader fills Anthropic-Organization-Id with a
// standard lowercase UUID v4 when the response lacks it, under the same
// pure_claude + claude_id_sanitization switch as the other Claude identifier
// handling. An upstream value, when present, is kept as-is.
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
	c.Writer.Header().Set(claudeOrganizationIDHeader, uuid.NewString())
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
	for key, values := range resp.Header {
		if !strings.EqualFold(key, "request-id") && !strings.EqualFold(key, "x-request-id") {
			continue
		}
		masked := make([]string, len(values))
		for i, value := range values {
			masked[i] = sanitizer.SanitizeRequestIDHeader(ctx, value)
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
