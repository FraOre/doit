package validate

import (
	"fmt"
	"os"
	"path/filepath"
	"reflect"
)

// Options selects validation inputs. Paths in PlanFile, RepoDir, ConfigFile
// and StateDir may be absolute or relative to InvokingDir.
type Options struct {
	InvokingDir string
	PlanFile    string
	RepoDir     string
	ConfigFile  string
	BaseRev     string
	StateDir    string
	ParentEnv   []string
	// GitExe overrides the resolved git binary (tests may pin a real git).
	GitExe string
}

// Result is the reusable typed validation outcome for a later start.
type Result struct {
	Warnings       []string
	PlanBytes      []byte
	ConfigBytes    []byte
	PlanSHA256     string
	ConfigSHA256   string
	Plan           Plan
	Config         Config
	RepoRoot       string
	BaseCommit     string
	ConfigPath     string
	StateRoot      string
	GitPath        string
	GitSHA256      string
	DevPath        string
	DevSHA256      string
	RevPath        string
	RevSHA256      string
	GatePaths      []string
	GateSHA256     []string
	ApprovalDigest string
	TaskOrder      []string
}

// CheckStoredApproval verifies the immutable validation inputs without
// resolving PATH, consulting source HEAD, or starting Git.
func CheckStoredApproval(res *Result) error {
	plan, _, err := parsePlan(res.PlanBytes)
	if err != nil || !reflect.DeepEqual(plan, res.Plan) || !reflect.DeepEqual(plan.TaskOrder, res.TaskOrder) {
		return fmt.Errorf("approved plan differs from its stored bytes")
	}
	cfg, err := parseConfig(res.ConfigBytes)
	if err != nil || !reflect.DeepEqual(cfg, res.Config) {
		return fmt.Errorf("approved config differs from its stored bytes")
	}
	var gates int
	for _, task := range plan.Tasks {
		gates += len(task.Verification)
	}
	if len(res.GatePaths) != gates || len(res.GateSHA256) != gates {
		return fmt.Errorf("ordered approval gate fingerprints do not match the plan")
	}
	fp := fingerprints{
		gitPath: res.GitPath, gitHash: res.GitSHA256,
		devPath: res.DevPath, devHash: res.DevSHA256,
		revPath: res.RevPath, revHash: res.RevSHA256,
		gatePath: res.GatePaths, gateHash: res.GateSHA256,
	}
	digest := approvalDigest(res.RepoRoot, res.BaseCommit, res.PlanSHA256, res.ConfigPath, res.ConfigSHA256, res.StateRoot, fp)
	if digest != res.ApprovalDigest {
		return fmt.Errorf("stored approval digest differs from its pinned identities")
	}
	return nil
}

// Validate implements the full MVP-02 validation contract without executing
// agents or verification commands and without mutating inputs.
func Validate(opts Options) (*Result, error) {
	invoking := opts.InvokingDir
	if invoking == "" {
		wd, err := os.Getwd()
		if err != nil {
			return nil, fail("", "cannot determine working directory")
		}
		invoking = wd
	}
	if opts.PlanFile == "" {
		return nil, fail("plan", "missing required --plan")
	}
	planAbs, err := resolveInvokingPath(opts.PlanFile, invoking, "plan")
	if err != nil {
		return nil, err
	}
	planBytes, err := readBounded(planAbs, maxPlanBytes+1)
	if err != nil {
		return nil, errPlanFile(err)
	}
	if len(planBytes) > maxPlanBytes {
		return nil, fail("plan", fmt.Sprintf("plan exceeds %d bytes", maxPlanBytes))
	}
	plan, _, err := parsePlan(planBytes)
	if err != nil {
		return nil, err
	}
	planHash := hashBytes(planBytes)

	parent := envMap(opts.ParentEnv)
	if opts.ParentEnv == nil {
		parent = envMap(os.Environ())
	}

	// Resolve git executable early using the trusted parent PATH.
	gitExe := opts.GitExe
	if gitExe == "" {
		gitPATH, err := effectivePATH(parent, nil, "PATH")
		if err != nil {
			return nil, err
		}
		gp, err := resolveExecutable("git", gitPATH, "git")
		if err != nil {
			return nil, err
		}
		gitExe = gp
	} else {
		if canon, err := canonicalizeExisting(gitExe); err == nil {
			gitExe = canon
		}
	}

	repoInput := opts.RepoDir
	if repoInput == "" {
		repoInput = invoking
	}
	repoAbs, err := resolveInvokingPath(repoInput, invoking, "repo")
	if err != nil {
		return nil, err
	}
	repoRoot, err := resolveRepoRoot(gitExe, repoAbs)
	if err != nil {
		return nil, err
	}

	baseRev := opts.BaseRev
	// Reject shallow or partial sources before resolving the base commit so
	// no lazy fetch can write objects into the source repository.
	if err := checkShallow(gitExe, repoRoot); err != nil {
		return nil, err
	}
	if err := checkPartial(gitExe, repoRoot); err != nil {
		return nil, err
	}
	baseCommit, err := resolveBaseCommit(gitExe, repoRoot, baseRev)
	if err != nil {
		return nil, err
	}
	if err := checkSubmodules(gitExe, repoRoot, baseCommit); err != nil {
		return nil, err
	}

	configAbs := opts.ConfigFile
	if configAbs == "" {
		configAbs = filepath.Join(repoRoot, "doit.local.json")
	} else {
		configAbs, err = resolveInvokingPath(configAbs, invoking, "config")
		if err != nil {
			return nil, err
		}
	}
	configAbs = filepath.Clean(configAbs)
	configCano, err := canonicalizeExisting(configAbs)
	if err != nil {
		return nil, fail("config", "cannot resolve config path")
	}
	// Canonical config path: absolute cleaned form (resolved symlinks where possible).
	configPath := filepath.Clean(configCano)
	configBytes, err := readBounded(configAbs, maxConfigBytes+1)
	if err != nil {
		return nil, errConfigFile(err)
	}
	if len(configBytes) > maxConfigBytes {
		return nil, fail("config", fmt.Sprintf("config exceeds %d bytes", maxConfigBytes))
	}
	cfg, err := parseConfig(configBytes)
	if err != nil {
		return nil, err
	}
	configHash := hashBytes(configBytes)

	stateRoot, err := resolveStateRoot(opts.StateDir, invoking, repoRoot)
	if err != nil {
		return nil, err
	}

	fp, err := fingerprintAll(cfg, plan, parent)
	if err != nil {
		return nil, err
	}
	// If GitExe was pinned, prefer its fingerprint for the digest.
	gitPath := fp.gitPath
	gitHash := fp.gitHash
	if opts.GitExe != "" {
		h, herr := hashFile(gitExe)
		if herr != nil {
			return nil, fail("git", "cannot hash executable")
		}
		gitPath, gitHash = gitExe, h
		fp.gitPath, fp.gitHash = gitExe, h
	}

	digest := approvalDigest(repoRoot, baseCommit, planHash, configPath, configHash, stateRoot, fp)

	return &Result{
		Warnings:       executionWarnings(cfg.Limits),
		PlanBytes:      planBytes,
		ConfigBytes:    configBytes,
		PlanSHA256:     planHash,
		ConfigSHA256:   configHash,
		Plan:           plan,
		Config:         cfg,
		RepoRoot:       repoRoot,
		BaseCommit:     baseCommit,
		ConfigPath:     configPath,
		StateRoot:      stateRoot,
		GitPath:        gitPath,
		GitSHA256:      gitHash,
		DevPath:        fp.devPath,
		DevSHA256:      fp.devHash,
		RevPath:        fp.revPath,
		RevSHA256:      fp.revHash,
		GatePaths:      append([]string{}, fp.gatePath...),
		GateSHA256:     append([]string{}, fp.gateHash...),
		ApprovalDigest: digest,
		TaskOrder:      append([]string{}, plan.TaskOrder...),
	}, nil
}

func executionWarnings(l Limits) []string {
	var warnings []string
	firstTakeoverReviews := l.DevelopmentAttempts + 1
	firstTakeoverReviewerInvocations := l.DevelopmentAttempts + 2
	if l.TechnicalLeadCorrections > 0 && l.ReviewCycles < firstTakeoverReviews {
		warnings = append(warnings, fmt.Sprintf("review_cycles (%d) is below the %d needed to reach review-driven lead takeover after all %d ordinary development attempts; increase review_cycles to at least %d", l.ReviewCycles, firstTakeoverReviews, l.DevelopmentAttempts, firstTakeoverReviews))
	}
	if l.TechnicalLeadCorrections > 0 && l.ReviewerInvocations < firstTakeoverReviewerInvocations {
		warnings = append(warnings, fmt.Sprintf("reviewer_invocations (%d) is below the global minimum of %d needed to reach review-driven lead takeover after all %d ordinary development attempts; increase reviewer_invocations to at least %d", l.ReviewerInvocations, firstTakeoverReviewerInvocations, l.DevelopmentAttempts, firstTakeoverReviewerInvocations))
	}
	return warnings
}

func readBounded(path string, limit int) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, 0, 4096)
	tmp := make([]byte, 4096)
	total := 0
	for {
		n, rerr := f.Read(tmp)
		total += n
		if total > limit {
			// Read one byte over the limit to report oversize.
			buf = append(buf, tmp[:n]...)
			return buf, nil
		}
		if n > 0 {
			buf = append(buf, tmp[:n]...)
		}
		if rerr != nil {
			break
		}
	}
	return buf, nil
}

func errPlanFile(err error) error {
	if os.IsNotExist(err) {
		return fail("plan", "plan file not found")
	}
	return fail("plan", "cannot read plan file")
}

func errConfigFile(err error) error {
	if os.IsNotExist(err) {
		return fail("config", "config file not found")
	}
	return fail("config", "cannot read config file")
}
