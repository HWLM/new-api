package common

// KiroClaudeCacheBreakpoint is one cache_control breakpoint planned by the
// local prompt-cache simulator for a Kiro-compatible Claude channel.
type KiroClaudeCacheBreakpoint struct {
	Key           string
	TTL           string // "5m" or "1h" requested when the entry would be created
	SegmentTokens int
	Hit           bool
	HitTTL        string // TTL stored on a hit entry ("5m" or "1h")
}

// KiroClaudeCacheState holds the per-attempt simulated prompt-cache plan and
// the resolved usage numbers for a Kiro-compatible pure-Claude request.
//
// The simulated numbers are kept separate from the resolved ones so the final
// usage can be scaled to the total input tokens reported by the upstream,
// keeping input + cache_read + cache_creation equal to that total.
type KiroClaudeCacheState struct {
	TotalSimulatedInput         int
	SimulatedUncachedInput      int
	SimulatedCacheReadInput     int
	SimulatedCacheCreationInput int
	SimulatedEphemeral5mInput   int
	SimulatedEphemeral1hInput   int
	Breakpoints                 []KiroClaudeCacheBreakpoint

	// IdentityOverrideTokens is the estimated token count of the internal
	// identity prompt injected by ApplyPureClaudeIdentityOverride. When set,
	// it is subtracted from upstream-reported total input_tokens before
	// resolving the simulated cache split so callers are not charged for the
	// proxy's own identity instruction.
	IdentityOverrideTokens int

	Resolved                 bool
	InputTokens              int
	CacheReadInputTokens     int
	CacheCreationInputTokens int
	Ephemeral5mInputTokens   int
	Ephemeral1hInputTokens   int
	Applied                  bool
	Committed                bool
	// SimulationSuppressed is set when the upstream response already carries
	// real cache usage, so later events must not overwrite it with simulated
	// numbers.
	SimulationSuppressed bool
}
