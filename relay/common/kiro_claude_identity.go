package common

// KiroClaudeIdentityState holds the per-attempt streaming state for rewriting
// the upstream Kiro identity to Claude in Claude response text.
type KiroClaudeIdentityState struct {
	Pending      string
	TextIndex    int
	HasTextBlock bool
	Flushing     bool
}
