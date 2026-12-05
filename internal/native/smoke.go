package native

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// ShouldRunSmoke reports whether the disposable native smoke is opted in.
// Default test runs skip the experiment; only an explicit
// DOIT_REAL_AGENT_TESTS=1 opts in. Implementation approval and the flag
// alone never authorize inference: the caller must also obtain separate
// owner authorization for the experiment itself.
func ShouldRunSmoke() bool {
	return os.Getenv("DOIT_REAL_AGENT_TESTS") == "1"
}

// SmokeRepo returns the configured disposable repository for the smoke.
func SmokeRepo() string {
	if v := os.Getenv("DOIT_REAL_SMOKE_REPO"); v != "" {
		return v
	}
	return os.Getenv("DOIT_REAL_AGENT_REPO")
}

// RequireDisposable refuses a non-disposable smoke target. The target must
// be an existing directory carrying a `.doit-disposable` marker file whose
// trimmed content is exactly "disposable". This keeps the opt-in harness
// from ever pointing paid agents at a real checkout.
func RequireDisposable(repo string) error {
	if strings.TrimSpace(repo) == "" {
		return fmt.Errorf("native: smoke target is required (set DOIT_REAL_SMOKE_REPO to a disposable repository)")
	}
	fi, err := os.Stat(repo)
	if err != nil || !fi.IsDir() {
		return fmt.Errorf("native: smoke target is not a directory: %s", repo)
	}
	marker := filepath.Join(repo, ".doit-disposable")
	b, err := os.ReadFile(marker)
	if err != nil {
		return fmt.Errorf("native: smoke target %s is not disposable (missing .doit-disposable marker)", repo)
	}
	if strings.TrimSpace(string(b)) != "disposable" {
		return fmt.Errorf("native: smoke target %s is not disposable (marker must contain exactly \"disposable\")", repo)
	}
	return nil
}

// SmokeInvocationBudget tracks exact paid invocation accounting for the
// smoke. The fixed limits are upper bounds: at most two OpenCode and two
// Codex invocations per authorization, with no automatic rerun.
type SmokeInvocationBudget struct {
	OpenCode int
	Codex    int
}

// CheckEnforcesFixedLimits verifies the fixed smoke invocation limits.
// It fails when either role would exceed its two-invocation cap.
func (b SmokeInvocationBudget) Check() error {
	if b.OpenCode > MaxSmokeOpenCodeInvocations {
		return fmt.Errorf("native: smoke exceeds OpenCode invocation cap (%d > %d)", b.OpenCode, MaxSmokeOpenCodeInvocations)
	}
	if b.Codex > MaxSmokeCodexInvocations {
		return fmt.Errorf("native: smoke exceeds Codex invocation cap (%d > %d)", b.Codex, MaxSmokeCodexInvocations)
	}
	return nil
}

// AllowOpenCode reports whether another OpenCode turn fits the fixed cap.
func (b SmokeInvocationBudget) AllowOpenCode() bool {
	return b.OpenCode < MaxSmokeOpenCodeInvocations
}

// AllowCodex reports whether another Codex turn fits the fixed cap.
func (b SmokeInvocationBudget) AllowCodex() bool {
	return b.Codex < MaxSmokeCodexInvocations
}
