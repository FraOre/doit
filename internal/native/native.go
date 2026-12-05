// Package native wires the accepted OpenCode and Codex adapters into the
// supervised single-task harness for MVP-12.
//
// The package keeps native execution inside the supervised harness: every
// paid turn runs through the shared managed runner, bounded inference-free
// probes run before the first paid launch, prompts are bounded, Codex
// operations use private artifact directories with fresh operation IDs, and
// review stays bound to the immutable candidate. The controller's
// single-writer, reservation, deadline, verification and
// candidate-publication boundaries are preserved by construction: the harness
// checks the execution fence, reserves invocations before spawn, clamps
// deadlines, runs gates directly with no LLM active and requires exact
// candidate, gate and review evidence before publication.
//
// Compatibility baselines are OpenCode 2.4.3 and Codex CLI 0.172.0 per
// ADR 0001. Unknown versions warn; missing mandatory capabilities or
// approval drift fail closed before inference.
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
