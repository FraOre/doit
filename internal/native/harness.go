package native

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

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
// paid launch. It uses each approved entrypoint, worktree and profile,
// records version and capability evidence, and fails closed when mandatory
// capabilities cannot be established. The caller must hold
// the run when this returns an error and launch no further agent.
func PreflightAll(ctx context.Context, runner *process.Runner, devCfg opencode.Config, revCfg codex.Config, devDir, reviewDir string, parentEnv []string) (PreflightResult, error) {
	var out PreflightResult
	if runner == nil {
		return out, fmt.Errorf("native: runner is required")
	}
	if runner.Fenced() {
		return out, fmt.Errorf("native: execution fence is set; reconcile before probing")
	}
	if strings.TrimSpace(devDir) == "" || strings.TrimSpace(reviewDir) == "" {
		return out, fmt.Errorf("native: work directory is required")
	}
	devCaps, err := opencode.Preflight(ctx, runner, devCfg, devDir, parentEnv)
	out.OpenCodeVersion, out.OpenCodeWarning, out.OpenCodeCaps = devCaps.Version, devCaps.Warning, devCaps
	if err != nil {
		return out, fmt.Errorf("native: opencode preflight: %w", err)
	}
	revCaps, err := codex.Preflight(ctx, runner, revCfg, reviewDir, parentEnv)
	out.CodexVersion, out.CodexWarning, out.CodexCaps = revCaps.Version, revCaps.Warning, revCaps
	if err != nil {
		return out, fmt.Errorf("native: codex preflight: %w", err)
	}
	return out, nil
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
	if opID == "." || opID == ".." || strings.ContainsAny(opID, "/\x00") {
		return "", fmt.Errorf("native: operation ID must be a safe file name")
	}
	return filepath.Join(runDir, "codex-"+opID), nil
}
