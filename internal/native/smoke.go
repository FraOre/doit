package native

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/FraOre/doit/internal/process"

	"github.com/FraOre/doit/internal/validate"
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
	return os.Getenv("DOIT_REAL_SMOKE_REPO")
}

// RequireDisposable refuses a non-disposable smoke target. The target must
// be a clean standalone Git root with one commit, no remotes, and a
// `.doit-disposable` marker whose trimmed content is exactly "disposable".
func RequireDisposable(repo string) error {
	git, err := exec.LookPath("git")
	if err != nil {
		return err
	}
	return requireDisposable(repo, git, "")
}

func requireDisposable(repo, gitPath, expectedBase string) error {
	if strings.TrimSpace(repo) == "" {
		return fmt.Errorf("native: smoke target is required (set DOIT_REAL_SMOKE_REPO to a disposable repository)")
	}
	fi, err := os.Stat(repo)
	if err != nil || !fi.IsDir() {
		return fmt.Errorf("native: smoke target is not a directory: %s", repo)
	}
	marker := filepath.Join(repo, ".doit-disposable")
	markerInfo, err := os.Lstat(marker)
	if err != nil || !markerInfo.Mode().IsRegular() || markerInfo.Size() > 64 {
		return fmt.Errorf("native: smoke target %s is not disposable (missing .doit-disposable marker)", repo)
	}
	b, err := os.ReadFile(marker)
	if err != nil || strings.TrimSpace(string(b)) != "disposable" {
		return fmt.Errorf("native: smoke target %s is not disposable (marker must contain exactly \"disposable\")", repo)
	}
	gitDir, err := os.Lstat(filepath.Join(repo, ".git"))
	if err != nil || !gitDir.IsDir() {
		return fmt.Errorf("native: smoke target must be a standalone Git root")
	}
	runner := process.New()
	git := func(args ...string) (string, error) {
		res, err := runner.Run(context.Background(), process.Spec{
			Path: gitPath, Dir: repo, Args: append([]string{"--no-lazy-fetch", "-c", "core.fsmonitor=false"}, args...),
			Env:     []string{"GIT_OPTIONAL_LOCKS=0", "GIT_CONFIG_NOSYSTEM=1", "GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1"},
			Timeout: 15 * time.Second, MaxOutput: 16 << 10,
		})
		if err != nil || !res.SafeHandoff() || !res.Exited || res.ExitCode != 0 || res.StdoutTruncated || res.StderrTruncated {
			return "", fmt.Errorf("native: disposable Git inspection failed")
		}
		return strings.TrimSpace(string(res.Stdout)), nil
	}
	root, err := git("rev-parse", "--show-toplevel")
	canonicalRepo, repoErr := filepath.EvalSymlinks(repo)
	canonicalRoot, rootErr := filepath.EvalSymlinks(root)
	if err != nil || repoErr != nil || rootErr != nil || canonicalRepo != canonicalRoot {
		return fmt.Errorf("native: smoke target must be the Git root")
	}
	count, err := git("rev-list", "--all", "--count", "HEAD")
	if err != nil || count != "1" {
		return fmt.Errorf("native: smoke target must have exactly one initial commit")
	}
	if expectedBase != "" {
		head, err := git("rev-parse", "HEAD")
		if err != nil || head != expectedBase {
			return fmt.Errorf("native: disposable target HEAD differs from approved base")
		}
	}

	remotes, err := git("remote")
	if err != nil || remotes != "" {
		return fmt.Errorf("native: smoke target must have no remotes")
	}
	status, err := git("status", "--porcelain", "--untracked-files=all")
	if err != nil {
		return fmt.Errorf("native: cannot check smoke target status")
	}
	for _, line := range strings.Split(status, "\n") {
		if line != "" && line != "?? .doit-disposable" {
			return fmt.Errorf("native: smoke target must be clean")
		}
	}
	return nil
}

// ValidateSmokeLimits checks the approved budgets without changing them.
func ValidateSmokeLimits(res *validate.Result) error {
	if res == nil || len(res.Plan.Tasks) != 1 || len(res.TaskOrder) != 1 {
		return fmt.Errorf("native: smoke requires one validated task")
	}
	l := res.Config.Limits
	if l.DeveloperInvocations < 1 || l.DeveloperInvocations > MaxSmokeOpenCodeInvocations || l.ReviewerInvocations < 1 || l.ReviewerInvocations > MaxSmokeCodexInvocations {
		return fmt.Errorf("native: smoke invocation limits must be between 1 and 2 per role")
	}
	if l.AgentTimeout <= 0 || l.AgentTimeout > SmokePerProcessTimeout || l.VerificationTimeout <= 0 || l.VerificationTimeout > SmokePerProcessTimeout || l.TaskTimeout <= 0 || l.TaskTimeout > SmokeTotalActiveTimeout || l.RunTimeout <= 0 || l.RunTimeout > SmokeTotalActiveTimeout {
		return fmt.Errorf("native: smoke requires subprocess limits at most 5m and active limits at most 20m")
	}
	return nil
}

// PrepareSmoke validates the explicit experiment inputs and claims its one
// permitted execution. Authorization is bound to the validation digest.
func PrepareSmoke() (*validate.Result, error) {
	if !ShouldRunSmoke() || os.Getenv("DOIT_REAL_SMOKE_AUTHORIZATION") != "1" {
		return nil, fmt.Errorf("native: smoke requires opt-in and separate owner authorization")
	}
	repo, plan, config, root := SmokeRepo(), os.Getenv("DOIT_REAL_SMOKE_PLAN"), os.Getenv("DOIT_REAL_SMOKE_CONFIG"), os.Getenv("DOIT_REAL_SMOKE_STATE")
	for _, p := range []string{repo, plan, config, root} {
		if !filepath.IsAbs(p) {
			return nil, fmt.Errorf("native: smoke repository, plan, config and state must be explicit absolute paths")
		}
	}
	res, err := validate.Validate(validate.Options{RepoDir: repo, PlanFile: plan, ConfigFile: config, StateDir: root, ParentEnv: os.Environ()})
	if err != nil {
		return nil, err
	}
	if err := ValidateSmokeLimits(res); err != nil {
		return nil, err
	}
	if os.Getenv("DOIT_REAL_SMOKE_APPROVAL_DIGEST") == "" || os.Getenv("DOIT_REAL_SMOKE_APPROVAL_DIGEST") != res.ApprovalDigest {
		return nil, fmt.Errorf("native: smoke approval digest does not match validated inputs")
	}
	if err := requireDisposable(repo, res.GitPath, res.BaseCommit); err != nil {
		return nil, err
	}
	fi, err := os.Lstat(root)
	if err != nil || !fi.IsDir() || fi.Mode().Perm() != 0700 {
		return nil, fmt.Errorf("native: smoke state must be an existing private 0700 directory")
	}
	entries, err := os.ReadDir(root)
	if err != nil || len(entries) != 0 {
		return nil, fmt.Errorf("native: smoke state must be empty and unused")
	}
	claim, err := os.OpenFile(filepath.Join(root, ".native-smoke-claimed"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return nil, fmt.Errorf("native: smoke authorization already claimed: %w", err)
	}
	if _, err = fmt.Fprintln(claim, res.ApprovalDigest); err != nil {
		claim.Close()
		return nil, err
	}
	if err = claim.Sync(); err != nil {
		claim.Close()
		return nil, err
	}
	if err = claim.Close(); err != nil {
		return nil, err
	}
	dir, err := os.Open(root)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	if err := dir.Sync(); err != nil {
		return nil, err
	}
	return res, nil
}
