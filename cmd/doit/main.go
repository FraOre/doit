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
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/FraOre/doit/internal/controller"
	"github.com/FraOre/doit/internal/native"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
	"github.com/FraOre/doit/internal/workspace"
)

// version identifies the release unless the build overrides it with -X.
var version = "0.1.0"

const topHelp = `Usage: doit <command>

Commands
  help [COMMAND]  Show help
  version         Show the doit version
  init            Create a private local configuration template
  validate        Validate a plan and print approval inputs
  start           Start an approved run with native execution
  logs            Inspect normalized run events without taking the writer lock
  status          Inspect a run without taking the writer lock
  pause           Request a pause at the next durable boundary
  stop            Request cancellation and a stopped run
  resume          Resume a paused or interrupted run
  report          Render run and per-task outcomes without inference
`

const helpHelpUsage = "Usage: doit help [COMMAND]\n"
const versionUsage = "Usage: doit version\n"
const initUsage = "Usage: doit [--state-dir DIR] init [--repo DIR] [--config FILE]\n"
const validateUsage = "Usage: doit [--state-dir DIR] validate --plan FILE [--repo DIR] [--config FILE] [--base REV] [--json]\n"
const startUsage = "Usage: doit [--state-dir DIR] start --plan FILE --approve DIGEST [--repo DIR] [--config FILE] [--base REV]\n"
const statusUsage = "Usage: doit [--state-dir DIR] status RUN_ID [--json]\n"
const pauseUsage = "Usage: doit [--state-dir DIR] pause RUN_ID\n"
const stopUsage = "Usage: doit [--state-dir DIR] stop RUN_ID\n"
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
	case "start":
		return runStart(globalStateDir, rest[1:], stdout, stderr)
	case "logs":
		return runLogs(globalStateDir, rest[1:], stdout, stderr)
	case "status":
		return runStatus(globalStateDir, rest[1:], stdout, stderr)
	case "pause":
		return runPause(globalStateDir, rest[1:], stdout, stderr)
	case "stop":
		return runStop(globalStateDir, rest[1:], stdout, stderr)
	case "resume":
		return runResume(globalStateDir, rest[1:], stdout, stderr)
	case "report":
		return runReport(globalStateDir, rest[1:], stdout, stderr)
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
	case "start":
		fmt.Fprint(stdout, startUsage)
		return 0
	case "logs":
		fmt.Fprint(stdout, logsUsage)
		return 0
	case "status":
		fmt.Fprint(stdout, statusUsage)
		return 0
	case "pause":
		fmt.Fprint(stdout, pauseUsage)
		return 0
	case "stop":
		fmt.Fprint(stdout, stopUsage)
		return 0
	case "resume":
		fmt.Fprint(stdout, resumeUsage)
		return 0
	case "report":
		fmt.Fprint(stdout, reportUsage)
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
		if len(res.Warnings) > 0 {
			obj["warnings"] = res.Warnings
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
	for _, warning := range res.Warnings {
		fmt.Fprintf(stdout, "warning: %s\n", warning)
	}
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
// paused with a durable hold. Native runs (marked by public start) never
// use this fake backend.
var resumeTestBackend *resumeBackend

// startTestNow and resumeTestNow override the wall clock for deterministic
// budget tests exercising pause durations with fake time.
var startTestNow func() time.Time
var resumeTestNow func() time.Time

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
	nativeRun := state.IsNativeRun(resolvedRoot, runID)
	opts := controller.ResumeOptions{
		StateRoot: resolvedRoot, RunID: runID, Recover: mode, ParentEnv: os.Environ(),
		Native: nativeRun,
	}
	if resumeTestNow != nil {
		opts.Now = resumeTestNow
	}
	if resumeTestBackend != nil && !nativeRun {
		opts.Developers = resumeTestBackend.Developers
		opts.Reviewers = resumeTestBackend.Reviewers
		opts.Developer = resumeTestBackend.Developer
		opts.Reviewer = resumeTestBackend.Reviewer
	}
	ctx, cancel := signalContext()
	defer cancel()
	out, err := controller.ResumePlan(ctx, opts)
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

func signalContext() (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	ch := make(chan os.Signal, 2)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGTERM)
	go func() {
		select {
		case <-ch:
			// Managed cancellation: the runner signals only process
			// groups owned by the active runner. Never discover a
			// controller by process name or signal a persisted PID.
			cancel()
			// A second signal escalates after the first cancellation
			// has started cleanup; the runner still owns the groups.
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
			}
		case <-ctx.Done():
		}
		signal.Stop(ch)
	}()
	return ctx, cancel
}

func runStart(globalStateDir string, args []string, stdout, stderr io.Writer) int {
	var plan, approve, repo, config, base, stateDir string
	stateDir = globalStateDir
	stateDirSeen := globalStateDir != ""
	planSeen, approveSeen := false, false
	i := 0
	for i < len(args) {
		a := args[i]
		switch a {
		case "--plan":
			if planSeen {
				fmt.Fprintln(stderr, "duplicate --plan")
				return 2
			}
			planSeen = true
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --plan")
				return 2
			}
			plan = args[i+1]
			i += 2
		case "--approve":
			if approveSeen {
				fmt.Fprintln(stderr, "duplicate --approve")
				return 2
			}
			approveSeen = true
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --approve")
				return 2
			}
			approve = args[i+1]
			i += 2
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
		case "--base":
			if base != "" {
				fmt.Fprintln(stderr, "duplicate --base")
				return 2
			}
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --base")
				return 2
			}
			base = args[i+1]
			i += 2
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
	if !planSeen {
		fmt.Fprintln(stderr, "missing required --plan")
		return 2
	}
	if !approveSeen {
		fmt.Fprintln(stderr, "missing required --approve")
		return 2
	}
	wd, err := os.Getwd()
	if err != nil {
		fmt.Fprintln(stderr, "start: cannot determine working directory")
		return 2
	}
	res, err := validate.Validate(validate.Options{
		InvokingDir: wd, PlanFile: plan, RepoDir: repo, ConfigFile: config,
		BaseRev: base, StateDir: stateDir, ParentEnv: os.Environ(),
	})
	if err != nil {
		fmt.Fprintf(stderr, "start: %s\n", err.Error())
		return 2
	}
	if res.ApprovalDigest != approve {
		fmt.Fprintln(stderr, "start: approval mismatch; inspect approved inputs")
		return 2
	}
	// Enforce writer exclusivity and the root launch fence before paid
	// work. Creation holds the writer lock; the fence is rechecked before
	// every subprocess launch and preflight holds without paid launches.
	ctx, cancel := signalContext()
	defer cancel()
	nowFn := startTestNow
	opts := controller.StartOptions{
		Native: true, Validation: res, StateRoot: res.StateRoot,
		ParentEnv: os.Environ(), Now: nowFn,
		OnRunCreated: func(id string) {
			fmt.Fprintf(stdout, "run_id: %s\n", id)
		},
	}
	out, err := controller.RunPlan(ctx, opts)
	if err != nil {
		if errors.Is(err, state.ErrLocked) {
			fmt.Fprintf(stderr, "start: state root is held by another writer\n")
			return 6
		}
		fmt.Fprintln(stderr, "start: storage, integrity or internal failure; inspect the local run state")
		return 1
	}
	switch out.RunStatus {
	case state.RunCompleted:
		fmt.Fprintf(stdout, "disposition: completed\n")
		if out.ApprovedTip != "" {
			fmt.Fprintf(stdout, "approved_tip: %s\n", out.ApprovedTip)
		}
		return 0
	case state.RunCompletedWithBlocked:
		fmt.Fprintf(stdout, "disposition: completed_with_blocked_tasks\n")
		if out.ApprovedTip != "" {
			fmt.Fprintf(stdout, "approved_tip: %s\n", out.ApprovedTip)
		}
		fmt.Fprintf(stdout, "next_action: inspect blocked tasks\n")
		return 3
	case state.RunStopped:
		fmt.Fprintf(stdout, "disposition: stopped\n")
		if out.ApprovedTip != "" {
			fmt.Fprintf(stdout, "approved_tip: %s\n", out.ApprovedTip)
		}
		return 5
	default:
		fmt.Fprintf(stdout, "disposition: paused\n")
		if out.ApprovedTip != "" {
			fmt.Fprintf(stdout, "approved_tip: %s\n", out.ApprovedTip)
		}
		if reason := safeResumeReason(out.StopReason); reason != "" {
			fmt.Fprintf(stdout, "reason: %s\n", reason)
		}
		snap, lerr := state.Load(res.StateRoot, out.RunID)
		if lerr == nil && snap.RecoveryIntegrityHold {
			fmt.Fprintf(stdout, "next_action: inspect and repair local Git or workspace evidence before resuming\n")
			return 1
		}
		fmt.Fprintf(stdout, "next_action: inspect the paused run or resume to continue\n")
		return 4
	}
}

func runStatus(globalStateDir string, args []string, stdout, stderr io.Writer) int {
	stateDir := globalStateDir
	stateDirSeen := globalStateDir != ""
	var runID string
	runSeen, jsonOut := false, false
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
		case "--json":
			if jsonOut {
				fmt.Fprintln(stderr, "duplicate --json")
				return 2
			}
			jsonOut = true
			i++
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
		fmt.Fprintln(stderr, "status: invalid run ID")
		return 2
	}
	resolvedRoot, err := resolveResumeStateRoot(stateDir)
	if err != nil {
		fmt.Fprintln(stderr, "status: cannot resolve state directory")
		return 2
	}
	snap, err := state.Load(resolvedRoot, runID)
	if err != nil {
		fmt.Fprintln(stderr, "status: storage, integrity or internal failure; inspect the local run state")
		return 1
	}
	writerActive := state.WriterActive(resolvedRoot)
	displayStatus := controller.DisplayRunStatus(snap, writerActive)
	reasonCode := controller.DisplayReasonCode(snap, writerActive)
	verifiedTip := snap.ApprovedTip
	if verifiedTip != "" {
		runDir := state.RunDir(snap.Approval.StateRoot, snap.RunID)
		if workspace.CheckRecoveredApprovedTip(runDir, snap.Approval.RepoRoot, verifiedTip) != nil {
			verifiedTip = ""
		}
	}
	asOf := time.Now().UTC()
	projection := controller.ProjectPlanStatus(snap, asOf)
	// Keep the projection consistent with writerless interruption.
	projection.RunStatus = displayStatus
	for _, tasks := range [][]controller.PlanTaskStatus{projection.Tasks, projection.ActiveTasks} {
		for i := range tasks {
			tasks[i].BlockReason = controller.DisplayTaskBlockReason(tasks[i].BlockReason)
			tasks[i].WorkspacePath = ""
		}
	}
	if jsonOut {
		obj := map[string]any{
			"version": 1, "run_id": snap.RunID, "status": displayStatus,
			"reason_code": statusValue(reasonCode), "approved_commit": statusValue(verifiedTip),
			"active_tasks": projection.ActiveTasks, "tasks": projection.Tasks,
			"usage":                   projection.Usage,
			"usage_scope_count":       projection.UsageScopeCount,
			"usage_baseline_count":    projection.UsageBaselineCount,
			"turn_evidence_count":     projection.TurnEvidenceCount,
			"quota_observation_count": projection.QuotaObservationCount,
			"quota_hold":              projection.QuotaHold,
			"as_of":                   asOf.Format(time.RFC3339Nano),
		}
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(obj); err != nil {
			fmt.Fprintln(stderr, "status: cannot render output")
			return 1
		}
		fmt.Fprint(stdout, buf.String())
		return 0
	}
	fmt.Fprintf(stdout, "run_id: %s\n", snap.RunID)
	fmt.Fprintf(stdout, "status: %s\n", displayStatus)
	if verifiedTip != "" {
		fmt.Fprintf(stdout, "approved_commit: %s\n", verifiedTip)
	}
	if reasonCode != "" {
		fmt.Fprintf(stdout, "reason_code: %s\n", reasonCode)
	}
	fmt.Fprintf(stdout, "usage: scopes=%d baselines=%d turns=%d quota_observations=%d quota_hold=%t\n",
		projection.UsageScopeCount, projection.UsageBaselineCount, projection.TurnEvidenceCount,
		projection.QuotaObservationCount, projection.QuotaHold)
	for _, role := range []string{state.RoleDeveloper, state.RoleReviewer} {
		usage, ok := projection.Usage[role]
		if !ok {
			continue
		}
		coverage := "complete"
		if usage.Incomplete {
			coverage = "partial_or_unknown"
		}
		fmt.Fprintf(stdout, "usage %s: input=%d output=%d unknown=%d coverage=%s\n",
			role, usage.InputTokens, usage.OutputTokens, usage.Unknown, coverage)
	}
	for _, task := range projection.Tasks {
		line := "task " + task.ID + ": " + task.Phase
		if task.OperationKind != "" {
			line += " (" + task.OperationKind + ")"
		}
		if task.WaitReason != "" {
			line += " waiting: " + task.WaitReason
		}
		if task.BlockReason != "" {
			line += " blocked: " + task.BlockReason
		}
		if task.IntegratedCheckpoint != "" {
			line += " checkpoint: " + task.IntegratedCheckpoint
		} else if task.Candidate != "" {
			line += " candidate: " + task.Candidate
		}
		fmt.Fprintln(stdout, line)
	}
	return 0
}

func statusValue(value string) any {
	if value == "" {
		return nil
	}
	return value
}

func runPause(globalStateDir string, args []string, stdout, stderr io.Writer) int {
	stateDir := globalStateDir
	stateDirSeen := globalStateDir != ""
	var runID string
	runSeen := false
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
		fmt.Fprintln(stderr, "pause: invalid run ID")
		return 2
	}
	resolvedRoot, err := resolveResumeStateRoot(stateDir)
	if err != nil {
		fmt.Fprintln(stderr, "pause: cannot resolve state directory")
		return 2
	}
	snap, err := state.Load(resolvedRoot, runID)
	if err != nil {
		fmt.Fprintln(stderr, "pause: storage, integrity or internal failure; inspect the local run state")
		return 1
	}
	if snap.RunStatus != state.RunRunning {
		fmt.Fprintln(stderr, "pause: inapplicable pause for run status")
		return 6
	}
	if !state.WriterActive(resolvedRoot) {
		fmt.Fprintln(stderr, "pause: inapplicable pause for run status")
		return 6
	}
	duplicate, err := state.RequestPause(resolvedRoot, runID)
	if err != nil {
		if errors.Is(err, state.ErrControlInapplicable) {
			fmt.Fprintln(stderr, "pause: inapplicable pause for run status")
			return 6
		}
		fmt.Fprintln(stderr, "pause: storage, integrity or internal failure; inspect the local run state")
		return 1
	}
	fmt.Fprintf(stdout, "run_id: %s\n", runID)
	if duplicate {
		fmt.Fprintf(stdout, "pause: already queued\n")
	} else {
		fmt.Fprintf(stdout, "pause: queued; observe its effect through status\n")
	}
	return 0
}

func runStop(globalStateDir string, args []string, stdout, stderr io.Writer) int {
	stateDir := globalStateDir
	stateDirSeen := globalStateDir != ""
	var runID string
	runSeen := false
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
		fmt.Fprintln(stderr, "stop: invalid run ID")
		return 2
	}
	resolvedRoot, err := resolveResumeStateRoot(stateDir)
	if err != nil {
		fmt.Fprintln(stderr, "stop: cannot resolve state directory")
		return 2
	}
	snap, err := state.Load(resolvedRoot, runID)
	if err != nil {
		fmt.Fprintln(stderr, "stop: storage, integrity or internal failure; inspect the local run state")
		return 1
	}
	switch snap.RunStatus {
	case state.RunCreated, state.RunPaused, state.RunRunning:
	default:
		fmt.Fprintln(stderr, "stop: inapplicable stop for run status")
		return 6
	}
	if state.WriterActive(resolvedRoot) {
		duplicate, err := state.RequestStop(resolvedRoot, runID)
		if err != nil {
			if errors.Is(err, state.ErrControlInapplicable) {
				fmt.Fprintln(stderr, "stop: inapplicable stop for run status")
				return 6
			}
			fmt.Fprintln(stderr, "stop: storage, integrity or internal failure; inspect the local run state")
			return 1
		}
		fmt.Fprintf(stdout, "run_id: %s\n", runID)
		if duplicate {
			fmt.Fprintf(stdout, "stop: already queued\n")
		} else {
			fmt.Fprintf(stdout, "stop: queued; observe its effect through status\n")
		}
		return 0
	}
	// No writer: use the writer lock to stop a safe created or paused run
	// locally. Persist a pending stop when effects are uncertain and keep
	// the launch fence until recovery can settle it.
	w, err := state.Acquire(resolvedRoot, runID)
	if err != nil {
		if errors.Is(err, state.ErrLocked) {
			duplicate, rerr := state.RequestStop(resolvedRoot, runID)
			if rerr != nil {
				fmt.Fprintln(stderr, "stop: storage, integrity or internal failure; inspect the local run state")
				return 1
			}
			fmt.Fprintf(stdout, "run_id: %s\n", runID)
			if duplicate {
				fmt.Fprintf(stdout, "stop: already queued\n")
			} else {
				fmt.Fprintf(stdout, "stop: queued; observe its effect through status\n")
			}
			return 0
		}
		fmt.Fprintln(stderr, "stop: storage, integrity or internal failure; inspect the local run state")
		return 1
	}
	defer w.Close()
	current := w.Snapshot()
	switch current.RunStatus {
	case state.RunCreated, state.RunPaused, state.RunRunning:
	default:
		fmt.Fprintln(stderr, "stop: inapplicable stop for run status")
		return 6
	}
	if current.HasUnresolvedExecution() || current.RecoveryIntegrityHold {
		current.StopReason = "stop requested by operator"
		if current.RunStatus == state.RunRunning {
			current.RunStatus = state.RunPaused
		}
		current.Revision++
		if err := w.Save(current); err != nil {
			fmt.Fprintln(stderr, "stop: storage, integrity or internal failure; inspect the local run state")
			return 1
		}
		fmt.Fprintf(stdout, "run_id: %s\n", runID)
		fmt.Fprintf(stdout, "stop: pending; effects uncertain, fence retained until recovery settles it\n")
		return 0
	}
	current.RunStatus = state.RunStopped
	if current.StopReason == "" {
		current.StopReason = "stop requested by operator"
	}
	current.Revision++
	if err := w.Save(current); err != nil {
		fmt.Fprintln(stderr, "stop: storage, integrity or internal failure; inspect the local run state")
		return 1
	}
	state.ClearControlRequests(resolvedRoot, runID)
	fmt.Fprintf(stdout, "run_id: %s\n", runID)
	fmt.Fprintf(stdout, "disposition: stopped\n")
	if current.ApprovedTip != "" {
		fmt.Fprintf(stdout, "approved_tip: %s\n", current.ApprovedTip)
	}
	return 5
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
