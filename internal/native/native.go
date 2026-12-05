// Package native supplies approved adapter configuration, compatibility probes,
// and prompt rendering for the supervised single-task controller.
package native

import "time"

// Compatibility baselines from ADR 0001.
const (
	// OpenCodeBaseline is the experimentally verified OpenCode CLI version.
	OpenCodeBaseline = "2.4.3"
	// CodexBaseline is the experimentally verified Codex CLI version.
	CodexBaseline = "0.172.0"
)

// Fixed supervised smoke limits for MVP-12. These are upper bounds and the
// experiment has no automatic rerun.
const (
	// MaxSmokeOpenCodeInvocations caps paid OpenCode turns in one smoke run.
	MaxSmokeOpenCodeInvocations = 2
	// MaxSmokeCodexInvocations caps paid Codex turns in one smoke run.
	MaxSmokeCodexInvocations = 2
	// SmokePerProcessTimeout caps each paid subprocess.
	SmokePerProcessTimeout = 5 * time.Minute
	// SmokeTotalActiveTimeout caps total active time for one smoke run.
	SmokeTotalActiveTimeout = 20 * time.Minute
)

// MaxPromptBytes bounds one rendered prompt including envelope and evidence.
const MaxPromptBytes = 16 << 10
