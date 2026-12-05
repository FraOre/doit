package native

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/FraOre/doit/internal/codex"
	"github.com/FraOre/doit/internal/opencode"
	"github.com/FraOre/doit/internal/process"
)

// PreflightResult records the bounded inference-free capability evidence
// for both adapters before the first paid launch.
type PreflightResult struct {
	OpenCodeVersion string
	CodexVersion    string
	OpenCodeWarning string
	CodexWarning    string
	OpenCodeCaps    opencode.Capabilities
	CodexCaps       codex.Capabilities
}

// PreflightAll runs bounded, inference-free adapter probes before the first
// paid launch on start or resume. It uses the approved executable, wrapper,
// worktree and profile for each adapter, records actual versions and
// capability evidence, warns on unknown versions and fails closed on
// missing mandatory capabilities or approval drift. The caller must hold
// the run when this returns an error and launch no further agent.
func PreflightAll(ctx context.Context, runner *process.Runner, devCfg opencode.Config, revCfg codex.Config, workDir string, parentEnv []string, approvalDrift error) (PreflightResult, error) {
	var out PreflightResult
	if runner == nil {
		return out, fmt.Errorf("native: runner is required")
	}
	if runner.Fenced() {
		return out, fmt.Errorf("native: execution fence is set; reconcile before probing")
	}
	if approvalDrift != nil {
		return out, approvalDrift
	}
	if strings.TrimSpace(workDir) == "" {
		return out, fmt.Errorf("native: work directory is required")
	}
	devCaps, err := opencode.Preflight(ctx, runner, devCfg, workDir, parentEnv)
	if err != nil {
		return out, fmt.Errorf("native: opencode preflight: %v", err)
	}
	revCaps, err := codex.Preflight(ctx, runner, revCfg, workDir, parentEnv)
	if err != nil {
		return out, fmt.Errorf("native: codex preflight: %v", err)
	}
	out.OpenCodeVersion = devCaps.Version
	out.CodexVersion = revCaps.Version
	out.OpenCodeWarning = devCaps.Warning
	out.CodexWarning = revCaps.Warning
	out.OpenCodeCaps = devCaps
	out.CodexCaps = revCaps
	return out, nil
}

// FormatOpID renders the operation identifier carried in agent envelopes.
// It matches controller.FormatOpID so native and simulated paths share the
// same single-writer sequence space.
func FormatOpID(seq uint64) string {
	return fmt.Sprintf("op-%06d", seq)
}

// CodexPrivateDir returns the operation-private artifact directory for one
// Codex operation. It is always outside the worktree and gets a fresh
// directory per operation ID. The caller creates it with owner-only
// permissions via the adapter.
func CodexPrivateDir(runDir, opID string) (string, error) {
	if strings.TrimSpace(runDir) == "" || strings.TrimSpace(opID) == "" {
		return "", fmt.Errorf("native: run directory and operation ID are required")
	}
	if !filepath.IsAbs(runDir) {
		return "", fmt.Errorf("native: run directory must be absolute")
	}
	if strings.Contains(opID, "/") || strings.Contains(opID, "\x00") {
		return "", fmt.Errorf("native: operation ID must be a safe file name")
	}
	return filepath.Join(runDir, "codex-"+opID), nil
}

// ResolveDeveloperResume selects the resume ID for a developer turn.
// Developers start fresh by default, including corrections. A "reuse"
// policy reuses the stored task-local session. Review sessions never leak
// into developer turns: a stored developer resume that collides with a
// known review session is rejected as unverified.
func ResolveDeveloperResume(policy, stored string, reviewSessions map[string]bool) (string, error) {
	switch policy {
	case "", "fresh":
		return "", nil
	case "reuse":
		if strings.TrimSpace(stored) == "" {
			return "", fmt.Errorf("native: session_unverified: missing developer session for required resume")
		}
		if reviewSessions[stored] {
			return "", fmt.Errorf("native: session_unverified: developer resume uses a review session")
		}
		return stored, nil
	default:
		return "", fmt.Errorf("native: unknown developer session policy %q", policy)
	}
}

// ResolveReviewResume selects the resume ID for a review turn. Reviews reuse
// the task-local session by default. A "fresh" policy starts a new review
// session. An implementation session never satisfies a review resume.
func ResolveReviewResume(policy, stored string, implSessions map[string]bool) (string, error) {
	switch policy {
	case "", "reuse":
		if strings.TrimSpace(stored) == "" {
			return "", nil
		}
		if implSessions[stored] {
			return "", fmt.Errorf("native: session_unverified: review resume uses an implementation session")
		}
		return stored, nil
	case "fresh":
		return "", nil
	default:
		return "", fmt.Errorf("native: unknown review session policy %q", policy)
	}
}

// ClampDeadline returns the shortest applicable subprocess deadline from the
// configured phase timeout and remaining active budgets, mirroring the
// controller's clamping. Non-positive budgets refuse the launch.
func ClampDeadline(phaseTimeout, remainingTask, remainingRun time.Duration) (time.Duration, error) {
	d := phaseTimeout
	if remainingTask < d {
		d = remainingTask
	}
	if remainingRun < d {
		d = remainingRun
	}
	if d <= 0 {
		return 0, fmt.Errorf("native: limit_reached: active budget exhausted")
	}
	return d, nil
}
