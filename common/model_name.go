package common

import "strings"

// ClaudeCodeLongContextModelSuffix is the client-side 1M context window
// selector suffix used by Claude Code (e.g. "claude-sonnet-5[1m]").
// It is not a valid upstream model identifier and should be stripped before
// routing, billing, and forwarding.
const ClaudeCodeLongContextModelSuffix = "[1m]"

// NormalizeClaudeCodeLongContextModel strips leaked trailing "[1m]" / "[1M]"
// suffixes (including repeated forms such as "claude-sonnet-5[1M][1m]").
// A bare "[1m]" is returned unchanged so a model name is never collapsed to "".
func NormalizeClaudeCodeLongContextModel(model string) string {
	suffixLen := len(ClaudeCodeLongContextModelSuffix)
	for len(model) > suffixLen &&
		strings.EqualFold(model[len(model)-suffixLen:], ClaudeCodeLongContextModelSuffix) {
		model = model[:len(model)-suffixLen]
	}
	return model
}
