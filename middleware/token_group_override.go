package middleware

import (
	"errors"
	"strings"

	"github.com/gin-gonic/gin"
)

// TokenGroupOverrideHeader 是外部请求用于本次调用指定令牌分组的 header 名。
// 命中后会覆盖 token 自身配置的 groups，进入原有的白名单校验 / 展开 / 分发流程。
const TokenGroupOverrideHeader = "X-Niu-Token-Group"

var (
	ErrTokenGroupOverrideNoUsableGroup = errors.New(TokenGroupOverrideHeader + " does not contain any usable token group")
	// ErrTokenGroupOverrideAutoNotAllowed 只用于旧读取路径：auto 与具体分组同时出现。
	ErrTokenGroupOverrideAutoNotAllowed = errors.New(TokenGroupOverrideHeader + " does not accept 'auto' together with explicit groups")
)

// TokenSupportsGroupOverride reports whether the token is associated with the
// user's group. Tokens directly associated with token groups ignore the header.
func TokenSupportsGroupOverride(tokenGroups []string, userGroup string) bool {
	for _, group := range tokenGroups {
		if group == userGroup {
			return true
		}
	}
	return false
}

// TokenUsesDefaultPricingGroup 判断本次请求是否「没有显式选择定价分组」：
// 令牌分组为空，或只写了用户分组自身。v4 的默认定价分组只在这种情况兜底，
// 一旦令牌指定了别的分组，就以令牌为准。
func TokenUsesDefaultPricingGroup(tokenGroups []string, userGroup string) bool {
	for _, group := range tokenGroups {
		if group != userGroup {
			return false
		}
	}
	return true
}

// ReadTokenGroupOverride 读取 header X-Niu-Token-Group 指定的令牌分组列表。
//
// 返回值：
//   - groups: 拆分、去空、去重后的分组名列表，与 token.GetGroups() 输出形态一致。
//   - ok:     是否需要覆盖；未传或全空白时为 false（旧路径下单独传 auto 也为 false）。
//   - err:    旧路径下 auto 与具体分组混用时非 nil；调用方应以 400 拒绝。
//
// v4 下 auto 就是普通分组名：「自动分组」本身是合法的计费分组，
// 不能被当成「恢复令牌默认分组」的关键字，否则 header 永远选不中它。
// 旧读取路径（含回滚态）保持原语义：单独 auto 等于未传，混用 auto 拒绝，
// 避免部署后已有客户端的行为在灰度开关之外就发生变化。
//
// 本函数只做形态标准化，不做用户分组关联校验；后者由 auth 主流程完成。
func ReadTokenGroupOverride(c *gin.Context, v4 bool) ([]string, bool, error) {
	raw := strings.TrimSpace(c.GetHeader(TokenGroupOverrideHeader))
	if raw == "" {
		return nil, false, nil
	}
	if !v4 && strings.EqualFold(raw, "auto") {
		return nil, false, nil
	}
	parts := strings.Split(raw, ",")
	seen := make(map[string]struct{}, len(parts))
	out := make([]string, 0, len(parts))
	for _, p := range parts {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		if !v4 && strings.EqualFold(p, "auto") {
			return nil, false, ErrTokenGroupOverrideAutoNotAllowed
		}
		// 分组名大小写敏感：与 token.GetGroups() / pricing_groups.name 保持一致，
		// 不做大小写折叠，避免把 "Auto" 和 "auto" 混成一个。
		if _, dup := seen[p]; dup {
			continue
		}
		seen[p] = struct{}{}
		out = append(out, p)
	}
	if len(out) == 0 {
		return nil, false, nil
	}
	return out, true, nil
}

// ResolveTokenGroupOverride applies a per-request group selection to tokens
// associated with the user's group. Unsupported entries are ignored so a
// request can still use the valid entries that remain.
//
// skipPlaceholder 只在旧读取路径为 true：那里用户分组名只是「展开可见分组」的占位符。
// v4 下用户分组名可能就是一个真实的定价分组（迁移自 GroupRatio 的 default/vip…），
// 必须允许 header 选中它，是否可用交给 usableGroups（授权集）判断。
func ResolveTokenGroupOverride(originalGroups, overrideGroups []string, userGroup string, usableGroups map[string]string, skipPlaceholder bool) ([]string, error) {
	if !TokenSupportsGroupOverride(originalGroups, userGroup) {
		return originalGroups, nil
	}

	resolvedGroups := make([]string, 0, len(overrideGroups))
	for _, group := range overrideGroups {
		if skipPlaceholder && group == userGroup {
			continue
		}
		if _, ok := usableGroups[group]; !ok {
			continue
		}
		resolvedGroups = append(resolvedGroups, group)
	}
	if len(resolvedGroups) == 0 {
		return nil, ErrTokenGroupOverrideNoUsableGroup
	}
	return resolvedGroups, nil
}
