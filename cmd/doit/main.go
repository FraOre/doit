// Command doit is a deterministic CLI orchestrator for plan-driven
// software development across AI coding agents.
package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/FraOre/doit/internal/controller"
	"github.com/FraOre/doit/internal/native"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
)

// version is the deterministic bootstrap version.
const version = "dev"

const topHelp = `Usage: doit <command>

Commands
  help [COMMAND]  Show help
  version         Show the doit version
  init            Create a private local configuration template
  validate        Validate a plan and print approval inputs
  resume          Resume a paused or interrupted run
`

const helpHelpUsage = "Usage: doit help [COMMAND]\n"
const versionUsage = "Usage: doit version\n"
const initUsage = "Usage: doit [--state-dir DIR] init [--repo DIR] [--config FILE]\n"
const validateUsage = "Usage: doit [--state-dir DIR] validate --plan FILE [--repo DIR] [--config FILE] [--base REV] [--json]\n"
const resumeUsage = "Usage: doit [--state-dir DIR] resume RUN_ID [--recover retry|block]\n"

// run dispatches CLI arguments and reports the process exit status.
// Success writes only to stdout, invalid usage only to stderr.
func run(args []string, stdout, stderr io.Writer) int {
	globalStateDir := ""
	rest := args
	if len(rest) >= 1 && rest[0] == "--state-dir" {
		if len(rest) < 2 {
			fmt.Fprintln(stderr, "missing value for --state-dir")
			return 2
		}
		globalStateDir = rest[1]
		rest = rest[2:]
	}
	if len(rest) == 0 {
		fmt.Fprint(stdout, topHelp)
		return 0
	}
	switch rest[0] {
	case "help":
		return runHelp(rest[1:], stdout, stderr)
	case "version":
		if len(rest) > 1 {
			fmt.Fprintf(stderr, "too many arguments %q\n", rest[1])
			return 2
		}
		if globalStateDir != "" {
			fmt.Fprintln(stderr, "--state-dir is not supported for version")
			return 2
		}
		fmt.Fprintf(stdout, "doit %s\n", version)
		return 0
	case "init":
		return runInit(globalStateDir, rest[1:], stdout, stderr)
	case "validate":
		return runValidate(globalStateDir, rest[1:], stdout, stderr)
	case "resume":
		return runResume(globalStateDir, rest[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "unknown command %q\n", rest[0])
		return 2
	}
}

func runHelp(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stdout, topHelp)
		return 0
	}
	if len(args) > 1 {
		fmt.Fprintf(stderr, "too many arguments %q\n", args[1])
		return 2
	}
	switch args[0] {
	case "help":
		fmt.Fprint(stdout, helpHelpUsage)
		return 0
	case "version":
		fmt.Fprint(stdout, versionUsage)
		return 0
	case "init":
		fmt.Fprint(stdout, initUsage)
		return 0
	case "validate":
		fmt.Fprint(stdout, validateUsage)
		return 0
	case "resume":
		fmt.Fprint(stdout, resumeUsage)
		return 0
	default:
		fmt.Fprintf(stderr, "unknown help topic %q\n", args[0])
		return 2
	}
}

type validateFlags struct {
	stateDir string
	plan     string
	repo     string
	config   string
	base     string
	json     bool
}

func runInit(globalStateDir string, args []string, stdout, stderr io.Writer) int {
	_ = globalStateDir
	repo := ""
	config := ""
	stateDir := ""
	i := 0
	for i < len(args) {
		a := args[i]
		switch a {
		case "--repo":
			if repo != "" {
				fmt.Fprintln(stderr, "duplicate --repo")
				return 2
			}
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --repo")
				return 2
			}
			repo = args[i+1]
			i += 2
		case "--config":
			if config != "" {
				fmt.Fprintln(stderr, "duplicate --config")
				return 2
			}
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --config")
				return 2
			}
			config = args[i+1]
			i += 2
		case "--state-dir":
			if stateDir != "" {
				fmt.Fprintln(stderr, "duplicate --state-dir")
				return 2
			}
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --state-dir")
				return 2
			}
			stateDir = args[i+1]
			_ = stateDir
			i += 2
		case "--":
			i++
			if i < len(args) {
				fmt.Fprintf(stderr, "too many arguments %q\n", args[i])
				return 2
			}
		default:
			if strings.HasPrefix(a, "-") {
				fmt.Fprintf(stderr, "unknown flag %q\n", a)
				return 2
			}
			fmt.Fprintf(stderr, "too many arguments %q\n", a)
			return 2
		}
	}
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(stderr, "init: cannot determine working directory")
		return 2
	}
	repoInput := repo
	if repoInput == "" {
		repoInput = wd
	}
	repoAbs := repoInput
	if !filepath.IsAbs(repoAbs) {
		repoAbs = filepath.Join(wd, repoAbs)
	}
	repoAbs = filepath.Clean(repoAbs)
	repoRoot, err := gitRoot(repoAbs)
	if err != nil {
		fmt.Fprintf(stderr, "init: %s\n", err.Error())
		return 2
	}
	configPath := config
	if configPath == "" {
		configPath = filepath.Join(repoRoot, "doit.local.json")
	} else if !filepath.IsAbs(configPath) {
		configPath = filepath.Join(wd, configPath)
	}
	configPath = filepath.Clean(configPath)
	if _, err := os.Lstat(configPath); err == nil {
		fmt.Fprintf(stderr, "init: config file already exists: %s\n", configPath)
		return 2
	} else if !os.IsNotExist(err) {
		fmt.Fprintf(stderr, "init: cannot inspect config path: %v\n", err)
		return 2
	}
	if warn := initLocationWarning(repoRoot, configPath); warn != "" {
		fmt.Fprintln(stderr, warn)
	}
	if err := native.WriteInitFile(configPath); err != nil {
		fmt.Fprintf(stderr, "init: %s\n", err.Error())
		return 2
	}
	fmt.Fprintf(stdout, "init: created %s\n", configPath)
	return 0
}

func gitRoot(dir string) (string, error) {
	cmd := exec.Command("git", "rev-parse", "--show-toplevel")
	cmd.Dir = dir
	cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "PATH=" + os.Getenv("PATH")}
	out, err := cmd.Output()
	if err != nil {
		return "", fmt.Errorf("cannot resolve git repository root")
	}
	root := strings.TrimSpace(string(out))
	if root == "" || !filepath.IsAbs(root) {
		return "", fmt.Errorf("cannot resolve git repository root")
	}
	clean := filepath.Clean(root)
	resolved, err := filepath.EvalSymlinks(clean)
	if err == nil {
		clean = filepath.Clean(resolved)
	}
	return clean, nil
}

func initLocationWarning(repoRoot, configPath string) string {
	parent := filepath.Dir(configPath)
	for dir := parent; ; dir = filepath.Dir(dir) {
		resolved, err := filepath.EvalSymlinks(dir)
		if err == nil {
			tail, _ := filepath.Rel(dir, configPath)
			configPath = filepath.Join(resolved, tail)
			break
		}
		if !os.IsNotExist(err) || filepath.Dir(dir) == dir {
			break
		}
	}
	rel, err := filepath.Rel(repoRoot, configPath)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	tracked := gitIsTracked(repoRoot, rel)
	ignored := gitIsIgnored(repoRoot, rel)
	return native.WarnUntracked(tracked, ignored, configPath)
}

func gitIsTracked(repoRoot, rel string) bool {
	cmd := exec.Command("git", "--literal-pathspecs", "ls-files", "-z", "--", rel)
	cmd.Dir = repoRoot
	cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "PATH=" + os.Getenv("PATH")}
	out, err := cmd.Output()
	if err != nil {
		return false
	}
	for _, path := range strings.Split(string(out), "\x00") {
		if path == rel {
			return true
		}
	}
	return false
}

func gitIsIgnored(repoRoot, rel string) bool {
	cmd := exec.Command("git", "check-ignore", "-q", "--", rel)
	cmd.Dir = repoRoot
	cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "PATH=" + os.Getenv("PATH")}
	err := cmd.Run()
	return err == nil
}

func runValidate(globalStateDir string, args []string, stdout, stderr io.Writer) int {
	f := validateFlags{stateDir: globalStateDir}
	i := 0
	for i < len(args) {
		a := args[i]
		switch a {
		case "--plan":
			if f.plan != "" {
				fmt.Fprintln(stderr, "duplicate --plan")
				return 2
			}
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --plan")
				return 2
			}
			f.plan = args[i+1]
			i += 2
		case "--repo":
			if f.repo != "" {
				fmt.Fprintln(stderr, "duplicate --repo")
				return 2
			}
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --repo")
				return 2
			}
			f.repo = args[i+1]
			i += 2
		case "--config":
			if f.config != "" {
				fmt.Fprintln(stderr, "duplicate --config")
				return 2
			}
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --config")
				return 2
			}
			f.config = args[i+1]
			i += 2
		case "--base":
			if f.base != "" {
				fmt.Fprintln(stderr, "duplicate --base")
				return 2
			}
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --base")
				return 2
			}
			f.base = args[i+1]
			i += 2
		case "--json":
			if f.json {
				fmt.Fprintln(stderr, "duplicate --json")
				return 2
			}
			f.json = true
			i++
		case "--state-dir":
			if f.stateDir != "" {
				fmt.Fprintln(stderr, "duplicate --state-dir")
				return 2
			}
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --state-dir")
				return 2
			}
			f.stateDir = args[i+1]
			i += 2
		case "--":
			i++
			if i < len(args) {
				fmt.Fprintf(stderr, "too many arguments %q\n", args[i])
				return 2
			}
		default:
			if strings.HasPrefix(a, "-") {
				fmt.Fprintf(stderr, "unknown flag %q\n", a)
				return 2
			}
			fmt.Fprintf(stderr, "too many arguments %q\n", a)
			return 2
		}
	}
	if f.plan == "" {
		fmt.Fprintln(stderr, "missing required --plan")
		return 2
	}
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(stderr, "validate: cannot determine working directory")
		return 2
	}
	res, err := validate.Validate(validate.Options{
		InvokingDir: wd,
		PlanFile:    f.plan,
		RepoDir:     f.repo,
		ConfigFile:  f.config,
		BaseRev:     f.base,
		StateDir:    f.stateDir,
		ParentEnv:   os.Environ(),
	})
	if err != nil {
		fmt.Fprintf(stderr, "validate: %s\n", err.Error())
		return 2
	}
	if f.json {
		obj := map[string]any{
			"version":         1,
			"approval_digest": res.ApprovalDigest,
			"plan_sha256":     res.PlanSHA256,
			"config_sha256":   res.ConfigSHA256,
			"base_commit":     res.BaseCommit,
			"task_order":      res.TaskOrder,
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(obj); err != nil {
			fmt.Fprintln(stderr, "validate: cannot render output")
			return 2
		}
		fmt.Fprint(stdout, buf.String())
		return 0
	}
	fmt.Fprintf(stdout, "approval_digest: %s\n", res.ApprovalDigest)
	fmt.Fprintf(stdout, "plan_sha256: %s\n", res.PlanSHA256)
	fmt.Fprintf(stdout, "config_sha256: %s\n", res.ConfigSHA256)
	fmt.Fprintf(stdout, "base_commit: %s\n", res.BaseCommit)
	fmt.Fprintf(stdout, "task_order: %s\n", strings.Join(res.TaskOrder, ","))
	fmt.Fprintf(stdout, "repo_root: %s\n", res.RepoRoot)
	fmt.Fprintf(stdout, "config_path: %s\n", res.ConfigPath)
	fmt.Fprintf(stdout, "state_root: %s\n", res.StateRoot)
	fmt.Fprintf(stdout, "git_path: %s\n", res.GitPath)
	fmt.Fprintf(stdout, "git_sha256: %s\n", res.GitSHA256)
	fmt.Fprintf(stdout, "developer_path: %s\n", res.DevPath)
	fmt.Fprintf(stdout, "developer_sha256: %s\n", res.DevSHA256)
	fmt.Fprintf(stdout, "reviewer_path: %s\n", res.RevPath)
	fmt.Fprintf(stdout, "reviewer_sha256: %s\n", res.RevSHA256)
	for i := range res.GatePaths {
		fmt.Fprintf(stdout, "verification[%d]_path: %s\n", i, res.GatePaths[i])
		fmt.Fprintf(stdout, "verification[%d]_sha256: %s\n", i, res.GateSHA256[i])
	}
	return 0
}

// resumeTestBackend injects a deterministic execution backend for tests
// exercising foreground continuation through the same command path. A nil
// backend means continuation needs an execution backend that is
// unavailable: reconciliation and settlement still run, and the run stays
// paused with a durable hold.
var resumeTestBackend *resumeBackend

type resumeBackend struct {
	Developers map[string]*controller.FakeDeveloper
	Reviewers  map[string]*controller.FakeReviewer
	Developer  *controller.FakeDeveloper
	Reviewer   *controller.FakeReviewer
}

func runResume(globalStateDir string, args []string, stdout, stderr io.Writer) int {
	stateDir := globalStateDir
	stateDirSeen := globalStateDir != ""
	var runID, recoverFlag string
	runSeen, recoverSeen := false, false
	i := 0
	for i < len(args) {
		a := args[i]
		switch a {
		case "--state-dir":
			if stateDirSeen {
				fmt.Fprintln(stderr, "duplicate --state-dir")
				return 2
			}
			stateDirSeen = true
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --state-dir")
				return 2
			}
			stateDir = args[i+1]
			i += 2
		case "--recover":
			if recoverSeen {
				fmt.Fprintln(stderr, "duplicate --recover")
				return 2
			}
			recoverSeen = true
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --recover")
				return 2
			}
			recoverFlag = args[i+1]
			if recoverFlag != "retry" && recoverFlag != "block" {
				fmt.Fprintln(stderr, "invalid --recover value; expected retry or block")
				return 2
			}
			i += 2
		case "--":
			i++
			if i < len(args) {
				fmt.Fprintf(stderr, "too many arguments %q\n", args[i])
				return 2
			}
		default:
			if strings.HasPrefix(a, "-") {
				fmt.Fprintf(stderr, "unknown flag %q\n", a)
				return 2
			}
			if runSeen {
				fmt.Fprintf(stderr, "too many arguments %q\n", a)
				return 2
			}
			runID, runSeen = a, true
			i++
		}
	}
	if !runSeen {
		fmt.Fprintln(stderr, "missing required RUN_ID")
		return 2
	}
	if err := state.ValidateRunID(runID); err != nil {
		fmt.Fprintln(stderr, "resume: invalid run ID")
		return 2
	}
	resolvedRoot, err := resolveResumeStateRoot(stateDir)
	if err != nil {
		fmt.Fprintln(stderr, "resume: cannot resolve state directory")
		return 2
	}
	var mode controller.RecoverMode
	switch recoverFlag {
	case "":
		mode = controller.RecoverNone
	case "retry":
		mode = controller.RecoverRetry
	case "block":
		mode = controller.RecoverBlock
	}
	opts := controller.ResumeOptions{
		StateRoot: resolvedRoot, RunID: runID, Recover: mode, ParentEnv: os.Environ(),
	}
	if resumeTestBackend != nil {
		opts.Developers = resumeTestBackend.Developers
		opts.Reviewers = resumeTestBackend.Reviewers
		opts.Developer = resumeTestBackend.Developer
		opts.Reviewer = resumeTestBackend.Reviewer
	}
	out, err := controller.ResumePlan(context.Background(), opts)
	integrityFailure := out != nil && errors.Is(err, controller.ErrResumeIntegrity)
	if err != nil && !integrityFailure {
		if errors.Is(err, state.ErrLocked) {
			fmt.Fprintf(stderr, "resume: state root is held by another writer: %s\n", runID)
			return 6
		}
		switch {
		case errors.Is(err, controller.ErrResumeInapplicable):
			fmt.Fprintln(stderr, "resume: inapplicable resume")
			return 6
		case errors.Is(err, controller.ErrResumeApproval):
			fmt.Fprintln(stderr, "resume: approval mismatch; inspect approved inputs")
			return 2
		default:
			fmt.Fprintln(stderr, "resume: storage, integrity or internal failure; inspect the local run state")
		}
		return 1
	}
	switch out.RunStatus {
	case state.RunCompleted:
		fmt.Fprintf(stdout, "run_id: %s\n", out.RunID)
		fmt.Fprintf(stdout, "disposition: completed\n")
		if out.ApprovedTip != "" {
			fmt.Fprintf(stdout, "approved_tip: %s\n", out.ApprovedTip)
		}
		return 0
	case state.RunCompletedWithBlocked:
		fmt.Fprintf(stdout, "run_id: %s\n", out.RunID)
		fmt.Fprintf(stdout, "disposition: completed_with_blocked_tasks\n")
		if out.ApprovedTip != "" {
			fmt.Fprintf(stdout, "approved_tip: %s\n", out.ApprovedTip)
		}
		fmt.Fprintf(stdout, "next_action: inspect blocked tasks\n")
		return 3
	case state.RunStopped:
		fmt.Fprintf(stdout, "run_id: %s\n", out.RunID)
		fmt.Fprintf(stdout, "disposition: stopped\n")
		if out.ApprovedTip != "" {
			fmt.Fprintf(stdout, "approved_tip: %s\n", out.ApprovedTip)
		}
		return 5
	default:
		// Paused or interrupted: print the run ID, disposition, verified
		// tip where available, and the safe next action. Keep raw
		// prompts, native session IDs and profile data out of output.
		fmt.Fprintf(stdout, "run_id: %s\n", out.RunID)
		fmt.Fprintf(stdout, "disposition: paused\n")
		if out.ApprovedTip != "" {
			fmt.Fprintf(stdout, "approved_tip: %s\n", out.ApprovedTip)
		}
		if reason := safeResumeReason(out.StopReason); reason != "" {
			fmt.Fprintf(stdout, "reason: %s\n", reason)
		}
		if out.BackendUnavailable != "" {
			fmt.Fprintf(stdout, "next_action: provide an execution backend or inspect the paused run\n")
		} else if out.IntegrityHold {
			fmt.Fprintln(stdout, "next_action: inspect and repair local Git or workspace evidence before resuming")
		} else if recoverFlag == "" {
			fmt.Fprintf(stdout, "next_action: rerun with --recover retry|block after resolving child processes\n")
		} else {
			fmt.Fprintf(stdout, "next_action: inspect the paused run\n")
		}
		if integrityFailure {
			fmt.Fprintln(stderr, "resume: recovery integrity failure")
			return 1
		}
		return 4
	}
}

func safeResumeReason(reason string) string {
	for _, code := range []string{
		"approval_mismatch", "workspace_drift", "verification_failed", "invalid_verdict",
		"session_unverified", "native_incompatible", "process_uncertain", "quota_limited",
		"usage_incomplete", "limit_reached", "reconciliation_required",
	} {
		if strings.HasPrefix(reason, code) {
			return code
		}
	}
	return ""
}

func resolveResumeStateRoot(stateDir string) (string, error) {
	raw := stateDir
	if raw == "" {
		cfgDir, err := os.UserConfigDir()
		if err != nil || cfgDir == "" {
			return "", fmt.Errorf("cannot determine default state directory")
		}
		raw = filepath.Join(cfgDir, "doit")
	}
	if !filepath.IsAbs(raw) {
		return "", fmt.Errorf("state-dir must be an absolute path")
	}
	canon, err := state.CanonicalRoot(raw)
	if err != nil {
		return "", fmt.Errorf("cannot resolve state root: %v", err)
	}
	return canon, nil
}

func main() {
	os.Exit(run(os.Args[1:], os.Stdout, os.Stderr))
}
