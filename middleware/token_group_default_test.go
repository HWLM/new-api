package middleware

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// 默认定价分组只在「没有显式选择分组」时兜底：
// 令牌分组为空，或只写了用户分组自身；写了别的分组就以令牌为准。
func TestTokenUsesDefaultPricingGroup(t *testing.T) {
	assert.True(t, TokenUsesDefaultPricingGroup(nil, "vip"))
	assert.True(t, TokenUsesDefaultPricingGroup([]string{"vip"}, "vip"))
	assert.False(t, TokenUsesDefaultPricingGroup([]string{"vip", "premium"}, "vip"))
	assert.False(t, TokenUsesDefaultPricingGroup([]string{"premium"}, "vip"))
}
