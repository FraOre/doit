// Package workspace implements the MVP-04 private Git checkpoint primitives.
//
// Verification and review inspect the same immutable candidate commit while
// approved work advances a private ref. All Git work runs through the
// canonical process runner with explicit child environments;
// orchestrator-owned commands disable hooks and signing, never inherit
// repository, index or configuration overrides from the caller, and ignore
// user and system Git configuration while preserving the private
// repository configuration.
//
// The package supplies Git primitives and their evidence only. It adds no
// public command, talks to no agent and never publishes to the source
// repository. Orchestration, review verdict parsing, verification
// execution, durable publication intent and recovery belong to later tasks.
package workspace

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/FraOre/doit/internal/process"
	"github.com/FraOre/doit/internal/validate"
)

// BaseRef pins the validated source base commit inside the private store.
const BaseRef = "refs/doit/base"

// ApprovedRef is the only ref publication advances. Candidate attempt refs
// stay under refs/doit/ and are never presented as the approved result.
const ApprovedRef = "refs/heads/doit-approved"

// candidatePrefix scopes private attempt refs away from the approved ref.
const candidatePrefix = "refs/doit/candidates/"

const (
	gitTimeout       = 30 * time.Second
	defaultMaxOutput = 64 << 20
	storeDirName     = "git"
	// nestedScanBound caps the nested-repository filesystem walk. An
	// inconclusive walk fails sealing instead of skipping content.
	nestedScanBound = 4096
)

var (
	hex40     = regexp.MustCompile(`^[0-9a-f]{40}$`)
	hex64     = regexp.MustCompile(`^[0-9a-f]{64}$`)
	slugRe    = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
	attemptRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)
)

// CandidateRef returns the private attempt ref for a task attempt.
func CandidateRef(taskID, attempt string) string {
	return candidatePrefix + taskID + "/" + attempt
}

// Store is a private bare Git repository holding one linear approved tip
// plus immutable task candidates. All Git subprocesses share one process
// runner so an uncertain cleanup fences every later operation instead of
// being forgotten. runID and storeID pin the filesystem identity of the
// run and store directories so a substituted path is refused.
type Store struct {
	gitExe     string
	sourceRoot string
	baseCommit string
	runDir     string
	storePath  string
	runner     *process.Runner
	maxOutput  int64
	runID      os.FileInfo
	storeID    os.FileInfo
}

// PublishResult reports a publication attempt.
type PublishResult struct {
	// NoChange is true when the candidate equals the task parent. The
	// approved ref is left untouched and Tip carries the unchanged tip.
	NoChange bool
	// Tip is the approved tip after the call.
	Tip string
}

// ErrPublicationUncertain means commit was sent to the transaction and its
// outcome requires reconciliation before another publication attempt.
var ErrPublicationUncertain = errors.New("workspace: publication outcome uncertain")

// ErrApprovedTipChanged indicates that the run's approved parent no longer
// matches its private ref.
var ErrApprovedTipChanged = errors.New("workspace: approved tip changed")

// InitStore creates a private bare repository under the caller-supplied run
// directory, fetches the exact validated base commit into BaseRef and
// initializes ApprovedRef there as a direct ref. The run directory must be
// an absolute path outside the source checkout. The source checkout, its
// index, refs and configuration are left untouched.
func InitStore(ctx context.Context, res *validate.Result, runDir string, parentEnv []string) (*Store, error) {
	if res == nil {
		return nil, fmt.Errorf("workspace: validation result is required")
	}
	gitExe, sourceRoot, base := res.GitPath, res.RepoRoot, res.BaseCommit
	if gitExe == "" || !filepath.IsAbs(gitExe) {
		return nil, fmt.Errorf("workspace: pinned git executable is required")
	}
	if !isHexID(base) {
		return nil, fmt.Errorf("workspace: base commit is not an object ID")
	}
	if runDir == "" || !filepath.IsAbs(runDir) {
		return nil, fmt.Errorf("workspace: run directory must be an absolute path")
	}
	// Resolve the caller-supplied run path left to right so symlinks
	// resolve before any following ".." component; dangling symlinks
	// are errors and only a genuine missing component permits a tail.
	canonRun, err := resolveSuppliedPath(runDir)
	if err != nil {
		return nil, fmt.Errorf("workspace: cannot resolve run directory: %v", err)
	}
	canonSrc, err := canonicalize(sourceRoot)
	if err != nil {
		return nil, fmt.Errorf("workspace: cannot resolve source root: %v", err)
	}
	// The run directory must be outside the source checkout, compared by
	// filesystem identity so case-insensitive spellings of the same
	// directory cannot evade the check. Only the longest existing prefix
	// is compared, so a refusal never creates anything inside the source.
	if inside, err := pathWithinDir(canonSrc, longestExisting(canonRun)); err != nil {
		return nil, fmt.Errorf("workspace: cannot resolve run directory: %v", err)
	} else if inside {
		return nil, fmt.Errorf("workspace: run directory must be outside the source checkout")
	}
	s := &Store{gitExe: gitExe, sourceRoot: canonSrc, baseCommit: base, runDir: canonRun, storePath: filepath.Join(canonRun, storeDirName), runner: process.New(), maxOutput: defaultMaxOutput}
	// The source may have become shallow or partial after validation;
	// recheck the mandatory restrictions before fetching anything.
	if err := s.checkSourceRestrictions(ctx, parentEnv); err != nil {
		return nil, err
	}
	if err := os.MkdirAll(canonRun, 0o755); err != nil {
		return nil, fmt.Errorf("workspace: cannot create run directory: %v", err)
	}
	if fi, err := os.Stat(canonRun); err != nil {
		return nil, fmt.Errorf("workspace: cannot resolve run directory: %v", err)
	} else {
		s.runID = fi
	}
	storePath := s.storePath
	if err := s.preflightDestination(storePath); err != nil {
		return nil, err
	}
	if _, err := os.Lstat(storePath); err == nil {
		return nil, fmt.Errorf("workspace: private store already exists")
	}
	format := "sha1"
	if out, ok, err := s.gitProbe(ctx, canonSrc, parentEnv, nil, "rev-parse", "--show-object-format"); err != nil {
		return nil, fmt.Errorf("workspace: cannot inspect source object format: %v", err)
	} else if ok {
		if f := strings.TrimSpace(string(out)); f != "" {
			format = f
		}
	}
	if format != "sha1" && format != "sha256" {
		return nil, fmt.Errorf("workspace: unsupported object format %q", format)
	}
	if _, err := s.git(ctx, canonRun, parentEnv, nil, "init", "--bare", "--quiet", "--object-format="+format, "--ref-format=files", storePath); err != nil {
		return nil, fmt.Errorf("workspace: cannot init private store: %v", err)
	}
	if fi, err := os.Stat(storePath); err != nil {
		return nil, fmt.Errorf("workspace: cannot resolve private store: %v", err)
	} else {
		s.storeID = fi
	}
	// Recheck the destination after creating it, before launching Git
	// against it.
	if err := s.preflightDestination(storePath); err != nil {
		return nil, err
	}
	for _, kv := range [][2]string{
		{"maintenance.auto", "false"},
		{"gc.auto", "0"},
		{"core.hooksPath", "/dev/null"},
		{"commit.gpgsign", "false"},
	} {
		if _, err := s.git(ctx, storePath, parentEnv, nil, "config", kv[0], kv[1]); err != nil {
			return nil, fmt.Errorf("workspace: cannot configure private store: %v", err)
		}
	}
	// Fetch by explicit object ID over a correctly encoded file URL so
	// objects are copied rather than hard-linked and no remote, alternates
	// or source changes result.
	fileURL := (&url.URL{Scheme: "file", Path: canonSrc}).String()
	refspec := base + ":" + BaseRef
	if _, err := s.git(ctx, storePath, parentEnv, nil,
		"-c", "protocol.file.allow=always",
		"fetch", "--quiet", "--no-tags", "--no-recurse-submodules",
		"--no-write-fetch-head", "--no-auto-maintenance", "--no-auto-gc",
		"--no-progress", fileURL, refspec); err != nil {
		return nil, fmt.Errorf("workspace: cannot fetch base commit: %v", err)
	}
	if out, err := s.git(ctx, storePath, parentEnv, nil, "rev-parse", "--verify", BaseRef+"^{commit}"); err != nil || strings.TrimSpace(string(out)) != base {
		return nil, fmt.Errorf("workspace: fetched base object mismatch")
	}
	if out, err := s.git(ctx, storePath, parentEnv, nil, "ls-tree", "-r", base); err != nil {
		return nil, fmt.Errorf("workspace: cannot inspect base tree: %v", err)
	} else {
		for _, line := range strings.Split(string(out), "\n") {
			if strings.HasPrefix(line, "160000 commit ") {
				return nil, fmt.Errorf("workspace: submodules at the base commit are not supported")
			}
		}
	}
	if _, err := s.git(ctx, storePath, parentEnv, nil, "update-ref", ApprovedRef, base); err != nil {
		return nil, fmt.Errorf("workspace: cannot initialize approved ref: %v", err)
	}
	if err := s.requireDirectRef(ctx, ApprovedRef, parentEnv); err != nil {
		return nil, fmt.Errorf("workspace: approved ref must be direct: %v", err)
	}
	tip, err := s.ApprovedTip(ctx, parentEnv)
	if err != nil || tip != base {
		return nil, fmt.Errorf("workspace: approved ref verification failed")
	}
	if out, err := s.git(ctx, storePath, parentEnv, nil, "rev-parse", "--show-object-format"); err != nil || strings.TrimSpace(string(out)) != format {
		return nil, fmt.Errorf("workspace: private store object format mismatch")
	}
	if _, ok, err := s.gitProbe(ctx, storePath, parentEnv, nil, "config", "--get-regexp", `^remote\.`); err != nil {
		return nil, fmt.Errorf("workspace: cannot inspect store remotes: %v", err)
	} else if ok {
		return nil, fmt.Errorf("workspace: private store must not configure remotes")
	}
	if _, err := os.Lstat(filepath.Join(storePath, "objects", "info", "alternates")); err == nil {
		return nil, fmt.Errorf("workspace: private store must not use alternates")
	}
	return s, nil
}

// checkSourceRestrictions rechecks the mandatory source restrictions
// immediately before fetching: validation results may predate a source
// that became shallow or partial. All probes are read-only.
func (s *Store) checkSourceRestrictions(ctx context.Context, parentEnv []string) error {
	if out, ok, err := s.gitProbe(ctx, s.sourceRoot, parentEnv, nil, "rev-parse", "--is-shallow-repository"); err != nil {
		return fmt.Errorf("workspace: cannot inspect source shallowness: %v", err)
	} else if ok && strings.TrimSpace(string(out)) == "true" {
		return fmt.Errorf("workspace: shallow repositories are not supported")
	}
	if _, ok, err := s.gitProbe(ctx, s.sourceRoot, parentEnv, nil, "config", "--get", "extensions.partialClone"); err != nil {
		return fmt.Errorf("workspace: cannot inspect source partial state: %v", err)
	} else if ok {
		return fmt.Errorf("workspace: partial repositories are not supported")
	}
	if _, ok, err := s.gitProbe(ctx, s.sourceRoot, parentEnv, nil, "config", "--get-regexp", `^remote\..*\.partialclonefilter$`); err != nil {
		return fmt.Errorf("workspace: cannot inspect source partial state: %v", err)
	} else if ok {
		return fmt.Errorf("workspace: partial repositories are not supported")
	}
	out, ok, err := s.gitProbe(ctx, s.sourceRoot, parentEnv, nil, "config", "--bool", "--get-regexp", `^remote\..*\.promisor$`)
	if err != nil {
		return fmt.Errorf("workspace: cannot inspect source partial state: %v", err)
	}
	if ok {
		// Git normalizes every supported boolean spelling, so only the
		// value field (never the key) decides.
		for _, line := range strings.Split(string(out), "\n") {
			if f := strings.Fields(line); len(f) == 2 && f[1] == "true" {
				return fmt.Errorf("workspace: partial repositories are not supported")
			}
		}
	}
	return nil
}

// TaskDir returns the persistent per-task directory under the run directory.
func (s *Store) TaskDir(taskID string) string {
	return filepath.Join(s.runDir, "tasks", taskID)
}

// DevPath returns the persistent developer worktree path for a task.
func (s *Store) DevPath(taskID string) string {
	return filepath.Join(s.TaskDir(taskID), "dev")
}

// DevPathAt returns a distinct developer checkout for a generation.
func (s *Store) DevPathAt(taskID, generation string) string {
	if generation == "" {
		return s.DevPath(taskID)
	}
	return filepath.Join(s.TaskDir(taskID), "dev-"+generation)
}

// ExecutionUncertain reports whether a Git subprocess left its group unsettled.
func (s *Store) ExecutionUncertain() bool { return s.runner.Fenced() }

// CheckDev revalidates the existing developer checkout without creating it.
func (s *Store) CheckDev(ctx context.Context, taskID, parent string, parentEnv []string) error {
	if err := checkSlug(taskID); err != nil {
		return err
	}
	if err := s.CheckApprovedTip(parent); err != nil {
		return err
	}
	return s.CheckDevAt(ctx, taskID, "", parent, parentEnv)
}

// CheckDevAt checks a detached checkout against its recorded parent.
func (s *Store) CheckDevAt(ctx context.Context, taskID, generation, parent string, parentEnv []string) error {
	if err := checkSlug(taskID); err != nil {
		return err
	}
	if generation != "" {
		if err := checkAttempt(generation); err != nil {
			return err
		}
	}
	if err := checkCommitID(parent); err != nil {
		return err
	}
	devPath := s.DevPathAt(taskID, generation)
	if err := s.checkWorktreeHead(ctx, devPath, parent, parentEnv); err != nil {
		return err
	}
	if _, err := s.inspectDevIndex(ctx, devPath, parentEnv); err != nil {
		return err
	}
	return s.checkDevUntracked(ctx, devPath, parentEnv)
}

func (s *Store) inspectDevIndex(ctx context.Context, devPath string, parentEnv []string) ([]byte, error) {
	// The real developer index is read-only evidence: staged gitlinks,
	// private paths and index flags that would hide content fail the
	// handoff before anything is snapshotted.
	if err := s.checkIndexFlags(ctx, devPath, parentEnv); err != nil {
		return nil, err
	}
	var devStage []byte
	if out, err := s.git(ctx, devPath, parentEnv, nil, "ls-files", "--stage", "-z"); err != nil {
		return nil, fmt.Errorf("workspace: cannot inspect developer index: %v", err)
	} else {
		devStage = out
		for _, rec := range splitNUL(devStage) {
			mode, relPath, err := parseStageEntry(rec)
			if err != nil {
				return nil, fmt.Errorf("workspace: cannot parse developer index: %v", err)
			}
			if mode == "160000" {
				return nil, fmt.Errorf("workspace: gitlinks are not supported: %q", relPath)
			}
			if forbiddenCandidatePath(relPath) {
				return nil, fmt.Errorf("workspace: private path is not supported: %q", relPath)
			}
		}
	}
	return devStage, nil
}

func (s *Store) checkDevUntracked(ctx context.Context, devPath string, parentEnv []string) error {
	// Untracked paths (including ignored ones) must not hide private
	// runtime or credential files that `git add` would otherwise skip, nor
	// new nested repositories that `git add` cannot represent safely. An
	// inconclusive scan fails closed.
	untracked, err := s.git(ctx, devPath, parentEnv, nil, "ls-files", "--others", "-z")
	if err != nil {
		return fmt.Errorf("workspace: cannot list untracked paths: %v", err)
	}
	checkedDirs := map[string]bool{}
	for _, raw := range splitNUL(untracked) {
		name := strings.TrimSuffix(string(raw), "/")
		if forbiddenCandidatePath(name) {
			return fmt.Errorf("workspace: private path is not supported: %q", name)
		}
		top := name
		if i := strings.Index(top, "/"); i >= 0 {
			top = top[:i]
		}
		if checkedDirs[top] {
			continue
		}
		checkedDirs[top] = true
		full := filepath.Join(devPath, top)
		if fi, err := os.Lstat(full); err == nil && fi.IsDir() {
			found, complete := hasNestedGit(full)
			if !complete {
				return fmt.Errorf("workspace: cannot verify untracked content in %q", top)
			}
			if found {
				return fmt.Errorf("workspace: gitlinks are not supported: %q", top)
			}
		}
	}
	return nil
}

// ReviewPath returns the stable review checkout path for a task.
func (s *Store) ReviewPath(taskID string) string {
	return filepath.Join(s.TaskDir(taskID), "review")
}

// VerifyPath returns the fresh verification checkout path for a task attempt.
func (s *Store) VerifyPath(taskID, attempt string) string {
	return filepath.Join(s.TaskDir(taskID), "verify-"+attempt)
}

// ApprovedTip returns the current private approved tip.
func (s *Store) ApprovedTip(ctx context.Context, parentEnv []string) (string, error) {
	out, err := s.git(ctx, s.storePath, parentEnv, nil, "rev-parse", "--verify", ApprovedRef)
	if err != nil {
		return "", fmt.Errorf("workspace: cannot read approved ref: %w", err)
	}
	tip := strings.TrimSpace(string(out))
	if !isHexID(tip) {
		return "", fmt.Errorf("workspace: approved ref is not an object ID")
	}
	return tip, nil
}

// CheckApprovedTip verifies the direct approved ref in the owned files-format
// store, including when a budget has expired and Git cannot be spawned.
func (s *Store) CheckApprovedTip(expected string) error {
	if err := s.checkRecoveredRef(ApprovedRef, expected); err != nil {
		return fmt.Errorf("%w: %w", ErrApprovedTipChanged, err)
	}
	return nil
}

func (s *Store) checkRecoveredRef(ref, expected string) error {
	if err := checkCommitID(expected); err != nil {
		return err
	}
	if err := s.checkStoreIdentity(); err != nil {
		return err
	}
	path := filepath.Join(s.storePath, filepath.FromSlash(ref))
	if err := s.preflightDestination(filepath.Dir(path)); err != nil {
		return err
	}
	if _, err := os.Lstat(path + ".lock"); !os.IsNotExist(err) {
		return fmt.Errorf("ref %s lock is present or unreadable", ref)
	}
	found, err := checkLooseRef(s.storePath, ref, expected)
	if err != nil {
		return err
	}
	if found {
		return nil
	}
	packed := filepath.Join(s.storePath, "packed-refs")
	info, err := os.Lstat(packed)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("ref %s is missing or unreadable", ref)
	}
	file, err := os.Open(packed)
	if err != nil {
		return err
	}
	defer file.Close()
	scan := bufio.NewScanner(file)
	for scan.Scan() {
		oid, name, ok := strings.Cut(scan.Text(), " ")
		if !ok || name != ref {
			continue
		}
		if found || oid != expected {
			return fmt.Errorf("packed ref %s differs from the expected tip", ref)
		}
		found = true
	}
	if scan.Err() != nil || !found {
		return fmt.Errorf("packed ref %s is missing or unreadable", ref)
	}
	return nil
}

// PrepareDev creates a detached developer worktree from the current approved
// tip at the persistent task path. An existing worktree is kept only when
// its Git metadata proves ownership by this store, it is detached, at the
// expected parent and free of merge or rebase state; ordinary developer
// edits stay eligible for sealing.
func (s *Store) PrepareDev(ctx context.Context, taskID string, parentEnv []string) (devPath, parent string, err error) {
	if err := checkSlug(taskID); err != nil {
		return "", "", err
	}
	parent, err = s.ApprovedTip(ctx, parentEnv)
	if err != nil {
		return "", "", err
	}
	devPath, err = s.PrepareDevAt(ctx, taskID, "", parent, parentEnv)
	return devPath, parent, err
}

// PrepareDevAt creates or validates a checkout at a recorded local parent.
func (s *Store) PrepareDevAt(ctx context.Context, taskID, generation, parent string, parentEnv []string) (string, error) {
	if err := checkSlug(taskID); err != nil {
		return "", err
	}
	if generation != "" {
		if err := checkAttempt(generation); err != nil {
			return "", err
		}
	}
	if err := checkCommitID(parent); err != nil {
		return "", err
	}
	if err := s.checkCommit(ctx, parent, parentEnv); err != nil {
		return "", err
	}
	devPath := s.DevPathAt(taskID, generation)
	if err := s.preflightDestination(devPath); err != nil {
		return "", err
	}
	if _, err := os.Lstat(devPath); err == nil {
		if err := s.checkWorktreeHead(ctx, devPath, parent, parentEnv); err != nil {
			return "", err
		}
		return devPath, nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	if err := os.MkdirAll(s.TaskDir(taskID), 0755); err != nil {
		return "", err
	}
	if err := s.preflightDestination(devPath); err != nil {
		return "", err
	}
	if _, err := s.git(ctx, s.storePath, parentEnv, nil, "worktree", "add", "--quiet", "--detach", devPath, parent); err != nil {
		return "", fmt.Errorf("workspace: cannot create developer worktree: %w", err)
	}
	if err := s.CheckCheckout(ctx, devPath, parent, parentEnv); err != nil {
		return "", err
	}
	return devPath, nil
}

// Seal snapshots the complete tracked and non-ignored work product of the
// developer worktree into a single-parent private commit anchored at the
// task attempt ref. The developer index is never written: a temporary index
// initialized from the task parent carries the snapshot. The developer
// index itself is inspected read-only and must carry no staged gitlinks,
// private paths or assume-unchanged/skip-worktree flags. A tree identical
// to the parent returns the parent as an explicit no-change candidate that
// still requires verification and review. Sealing never moves the approved
// ref.
func (s *Store) Seal(ctx context.Context, taskID, attempt, subject string, parentEnv []string) (candidate string, noChange bool, err error) {
	parent, err := s.ApprovedTip(ctx, parentEnv)
	if err != nil {
		return "", false, err
	}
	return s.sealAt(ctx, taskID, "", parent, attempt, subject, parentEnv, false)
}

// SealAt seals the checkout against its recorded parent, even if the approved tip advanced.
func (s *Store) SealAt(ctx context.Context, taskID, generation, parent, attempt, subject string, parentEnv []string) (string, bool, error) {
	return s.sealAt(ctx, taskID, generation, parent, attempt, subject, parentEnv, true)
}

func (s *Store) sealAt(ctx context.Context, taskID, generation, parent, attempt, subject string, parentEnv []string, fresh bool) (candidate string, noChange bool, err error) {
	if err := checkSlug(taskID); err != nil {
		return "", false, err
	}
	if generation != "" {
		if err := checkAttempt(generation); err != nil {
			return "", false, err
		}
	}
	if err := checkCommitID(parent); err != nil {
		return "", false, err
	}
	if err := checkAttempt(attempt); err != nil {
		return "", false, err
	}
	if strings.TrimSpace(subject) == "" || strings.ContainsAny(subject, "\n\r") {
		return "", false, fmt.Errorf("workspace: commit subject must be a single nonblank line")
	}
	devPath := s.DevPathAt(taskID, generation)
	if err := s.preflightDestination(devPath); err != nil {
		return "", false, err
	}
	if fi, err := os.Lstat(devPath); err != nil || !fi.IsDir() {
		return "", false, fmt.Errorf("workspace: developer worktree is missing")
	}
	if err := s.checkWorktreeHead(ctx, devPath, parent, parentEnv); err != nil {
		return "", false, err
	}
	devStage, err := s.inspectDevIndex(ctx, devPath, parentEnv)
	if err != nil {
		return "", false, err
	}
	taskDir := s.TaskDir(taskID)
	tmp, err := os.CreateTemp(taskDir, ".tmp-index-*")
	if err != nil {
		return "", false, fmt.Errorf("workspace: cannot create temporary index: %v", err)
	}
	tmpIndex := tmp.Name()
	_ = tmp.Close()
	_ = os.Remove(tmpIndex)
	defer os.Remove(tmpIndex)
	extra := map[string]string{"GIT_INDEX_FILE": tmpIndex}
	if _, err := s.git(ctx, s.storePath, parentEnv, extra, "read-tree", parent); err != nil {
		return "", false, fmt.Errorf("workspace: cannot initialize temporary index: %v", err)
	}
	if _, err := s.git(ctx, devPath, parentEnv, extra, "add", "--all"); err != nil {
		return "", false, fmt.Errorf("workspace: cannot snapshot worktree content: %v", err)
	}
	// Force-stage developer-index paths the ordinary snapshot cannot
	// represent: staged additions whose names are ignored, so that the
	// candidate carries the current worktree bytes and mode. Staged blobs
	// themselves are never copied.
	if err := s.forceStageAdditions(ctx, devPath, parent, extra, devStage, parentEnv); err != nil {
		return "", false, err
	}
	staged, err := s.git(ctx, s.storePath, parentEnv, extra, "ls-files", "--stage", "-z")
	if err != nil {
		return "", false, fmt.Errorf("workspace: cannot inspect temporary index: %v", err)
	}
	devCanon, err := canonicalize(devPath)
	if err != nil {
		return "", false, fmt.Errorf("workspace: cannot resolve developer worktree: %v", err)
	}
	for _, rec := range splitNUL(staged) {
		mode, relPath, err := parseStageEntry(rec)
		if err != nil {
			return "", false, fmt.Errorf("workspace: cannot parse temporary index: %v", err)
		}
		if mode == "160000" {
			return "", false, fmt.Errorf("workspace: gitlinks are not supported: %q", relPath)
		}
		if forbiddenCandidatePath(relPath) {
			return "", false, fmt.Errorf("workspace: private path is not supported: %q", relPath)
		}
		if mode == "120000" {
			if err := checkSymlinkEscape(devCanon, relPath); err != nil {
				return "", false, err
			}
		}
	}
	if err := s.checkDevUntracked(ctx, devPath, parentEnv); err != nil {
		return "", false, err
	}
	treeOut, err := s.git(ctx, s.storePath, parentEnv, extra, "write-tree")
	if err != nil {
		return "", false, fmt.Errorf("workspace: cannot write candidate tree: %v", err)
	}
	tree := strings.TrimSpace(string(treeOut))
	if !isHexID(tree) {
		return "", false, fmt.Errorf("workspace: candidate tree is not an object ID")
	}
	parentTreeOut, err := s.git(ctx, s.storePath, parentEnv, nil, "rev-parse", "--verify", parent+"^{tree}")
	if err != nil {
		return "", false, fmt.Errorf("workspace: cannot read parent tree: %v", err)
	}
	attemptRef := CandidateRef(taskID, attempt)
	// The attempt ref must be direct or absent: a symbolic attempt ref
	// would relay the anchor write to another ref, including the
	// approved ref, before review.
	if err := s.requireDirectRef(ctx, attemptRef, parentEnv); err != nil {
		return "", false, fmt.Errorf("workspace: attempt ref must be direct: %v", err)
	}
	// The anchor write itself must not dereference: --no-deref makes
	// Git update the attempt ref in place, so even a symref planted
	// between the check and the write cannot redirect the new value to
	// another ref.
	anchor := func(commit string) error {
		args := []string{"update-ref", "--no-deref", attemptRef, commit}
		if fresh {
			args = append(args, strings.Repeat("0", len(parent)))
		}
		_, err := s.git(ctx, s.storePath, parentEnv, nil, args...)
		return err
	}
	if tree == strings.TrimSpace(string(parentTreeOut)) {
		if err := anchor(parent); err != nil {
			return "", false, fmt.Errorf("workspace: cannot anchor no-change candidate: %v", err)
		}
		return parent, true, nil
	}
	author := map[string]string{
		"GIT_INDEX_FILE":      tmpIndex,
		"GIT_AUTHOR_NAME":     "doit",
		"GIT_AUTHOR_EMAIL":    "doit@local.invalid",
		"GIT_COMMITTER_NAME":  "doit",
		"GIT_COMMITTER_EMAIL": "doit@local.invalid",
	}
	commitOut, err := s.git(ctx, s.storePath, parentEnv, author, "commit-tree", tree, "-p", parent, "-m", subject)
	if err != nil {
		return "", false, fmt.Errorf("workspace: cannot create candidate commit: %v", err)
	}
	candidate = strings.TrimSpace(string(commitOut))
	if !isHexID(candidate) {
		return "", false, fmt.Errorf("workspace: candidate commit is not an object ID")
	}
	if err := anchor(candidate); err != nil {
		return "", false, fmt.Errorf("workspace: cannot anchor candidate: %v", err)
	}
	return candidate, false, nil
}

// forceStageAdditions stages developer-index paths absent from both the
// parent tree and the temporary index, reading current worktree bytes and
// mode without copying staged blobs. Only existing regular files and leaf
// symlinks qualify, and ancestors are never traversed through a symlink:
// missing paths stay deleted, directories are skipped so ignored
// descendants cannot leak in, and unsupported types are rejected.
func (s *Store) forceStageAdditions(ctx context.Context, devPath, parent string, extra map[string]string, devStage []byte, parentEnv []string) error {
	parentOut, err := s.git(ctx, s.storePath, parentEnv, nil, "ls-tree", "-r", "--name-only", "-z", parent)
	if err != nil {
		return fmt.Errorf("workspace: cannot list parent tree: %v", err)
	}
	parentSet := make(map[string]bool)
	for _, rec := range splitNUL(parentOut) {
		parentSet[string(rec)] = true
	}
	tempOut, err := s.git(ctx, s.storePath, parentEnv, extra, "ls-files", "-z")
	if err != nil {
		return fmt.Errorf("workspace: cannot list temporary index: %v", err)
	}
	tempSet := make(map[string]bool)
	for _, rec := range splitNUL(tempOut) {
		tempSet[string(rec)] = true
	}
	var force [][]byte
	for _, rec := range splitNUL(devStage) {
		_, relPath, err := parseStageEntry(rec)
		if err != nil {
			return fmt.Errorf("workspace: cannot parse developer index: %v", err)
		}
		if parentSet[relPath] || tempSet[relPath] {
			continue
		}
		// Validate ancestors before inspecting the leaf: a missing
		// ancestor or a file or symlink in place of a directory means
		// the staged leaf stays deleted.
		ok, err := clearAncestors(devPath, relPath)
		if err != nil {
			return fmt.Errorf("workspace: cannot inspect worktree path %q: %v", relPath, err)
		}
		if !ok {
			continue
		}
		full := filepath.Join(devPath, relPath)
		st, err := os.Lstat(full)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return fmt.Errorf("workspace: cannot inspect worktree path %q: %v", relPath, err)
		}
		if st.IsDir() {
			continue
		}
		if st.Mode()&os.ModeSymlink == 0 && !st.Mode().IsRegular() {
			return fmt.Errorf("workspace: unsupported file type: %q", relPath)
		}
		force = append(force, []byte(relPath))
	}
	if len(force) == 0 {
		return nil
	}
	var stdin []byte
	for _, p := range force {
		stdin = append(stdin, p...)
		stdin = append(stdin, 0)
	}
	if _, err := s.gitStdin(ctx, devPath, parentEnv, extra, stdin, "--literal-pathspecs", "add", "--force", "--pathspec-from-file=-", "--pathspec-file-nul"); err != nil {
		return fmt.Errorf("workspace: cannot stage worktree content: %v", err)
	}
	return nil
}

// clearAncestors reports whether every ancestor directory of relPath
// beneath root is a real directory, walking top-down from the root so a
// missing ancestor or a file or symlink in place of a directory is
// detected before the leaf is ever inspected. Lookup errors other than
// absence propagate.
func clearAncestors(root, relPath string) (bool, error) {
	comps := strings.Split(relPath, "/")
	cur := root
	for _, c := range comps[:len(comps)-1] {
		if c == "" || c == "." || c == ".." {
			return false, nil
		}
		if cur == "/" {
			cur = "/" + c
		} else {
			cur += "/" + c
		}
		fi, err := os.Lstat(cur)
		if err != nil {
			if os.IsNotExist(err) {
				return false, nil
			}
			return false, err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return false, nil
		}
	}
	return true, nil
}

// EnsureVerify creates a fresh detached verification checkout at the exact
// candidate commit. The attempt-scoped path must not exist yet so no earlier
// scratch content can leak in.
func (s *Store) EnsureVerify(ctx context.Context, taskID, candidate, attempt string, parentEnv []string) (string, error) {
	if err := checkSlug(taskID); err != nil {
		return "", err
	}
	if err := checkAttempt(attempt); err != nil {
		return "", err
	}
	if err := checkCommitID(candidate); err != nil {
		return "", err
	}
	if err := s.checkCommit(ctx, candidate, parentEnv); err != nil {
		return "", err
	}
	symlinks, err := s.candidateSymlinks(ctx, candidate, parentEnv)
	if err != nil {
		return "", err
	}
	path := s.VerifyPath(taskID, attempt)
	if err := s.preflightDestination(path); err != nil {
		return "", err
	}
	if _, err := os.Lstat(path); err == nil {
		return "", fmt.Errorf("workspace: verification path already exists")
	}
	if err := os.MkdirAll(s.TaskDir(taskID), 0o755); err != nil {
		return "", fmt.Errorf("workspace: cannot create task directory: %v", err)
	}
	// Recheck after creating parent directories, before launching Git.
	if err := s.preflightDestination(path); err != nil {
		return "", err
	}
	if _, err := s.git(ctx, s.storePath, parentEnv, nil, "worktree", "add", "--quiet", "--detach", path, candidate); err != nil {
		return "", fmt.Errorf("workspace: cannot create verification checkout: %v", err)
	}
	if err := s.CheckCheckout(ctx, path, candidate, parentEnv); err != nil {
		return "", err
	}
	for _, rel := range symlinks {
		if err := checkSymlinkEscape(path, rel); err != nil {
			return "", err
		}
	}
	return path, nil
}

// EnsureReview creates or reuses the stable detached review checkout at the
// exact candidate commit. When the checkout already exists, its current HEAD
// must equal expectedPrev, it must be clean, and the transition must not
// overwrite ignored local state; suspect content is preserved on refusal.
// expectedPrev is ignored when creating a fresh checkout.
func (s *Store) EnsureReview(ctx context.Context, taskID, expectedPrev, candidate string, parentEnv []string) (string, error) {
	if err := checkSlug(taskID); err != nil {
		return "", err
	}
	if expectedPrev != "" {
		if err := checkCommitID(expectedPrev); err != nil {
			return "", fmt.Errorf("workspace: invalid expected previous HEAD: %v", err)
		}
	}
	if err := checkCommitID(candidate); err != nil {
		return "", err
	}
	if err := s.checkCommit(ctx, candidate, parentEnv); err != nil {
		return "", err
	}
	path := s.ReviewPath(taskID)
	if err := s.preflightDestination(path); err != nil {
		return "", err
	}
	if _, err := os.Lstat(path); err != nil {
		if err := os.MkdirAll(s.TaskDir(taskID), 0o755); err != nil {
			return "", fmt.Errorf("workspace: cannot create task directory: %v", err)
		}
		// Recheck after creating parent directories, before launching Git.
		if err := s.preflightDestination(path); err != nil {
			return "", err
		}
		if _, err := s.git(ctx, s.storePath, parentEnv, nil, "worktree", "add", "--quiet", "--detach", path, candidate); err != nil {
			return "", fmt.Errorf("workspace: cannot create review checkout: %v", err)
		}
		if err := s.CheckCheckout(ctx, path, candidate, parentEnv); err != nil {
			return "", err
		}
		return path, nil
	}
	head, err := s.worktreeBasics(ctx, path, parentEnv)
	if err != nil {
		return "", err
	}
	if expectedPrev == "" {
		return "", fmt.Errorf("workspace: review checkout requires an expected previous HEAD")
	}
	if head != expectedPrev {
		return "", fmt.Errorf("workspace: unexpected review HEAD: worktree is at %s, expected previous %s", shortID(head), shortID(expectedPrev))
	}
	if err := s.checkClean(ctx, path, parentEnv); err != nil {
		return "", err
	}
	if head != candidate {
		// Git itself refuses a transition that would overwrite ignored
		// files instead of silently clobbering them; the checkout is
		// preserved on refusal.
		if _, err := s.git(ctx, path, parentEnv, nil, "checkout", "--quiet", "--detach", "--no-overwrite-ignore", candidate); err != nil {
			return "", fmt.Errorf("workspace: review checkout transition refused: %v", err)
		}
	}
	if err := s.CheckCheckout(ctx, path, candidate, parentEnv); err != nil {
		return "", err
	}
	return path, nil
}

// CheckCheckout verifies that a scratch checkout is owned by this store,
// detached at the expected commit and free of merge or rebase state, index
// flags that hide content, tracked drift and unexpected non-ignored paths.
// Ignored scratch outputs stay confined to the checkout. Suspect content is
// preserved on error.
func (s *Store) CheckCheckout(ctx context.Context, worktreePath, expectedCommit string, parentEnv []string) error {
	if err := checkCommitID(expectedCommit); err != nil {
		return err
	}
	if err := s.checkWorktreeHead(ctx, worktreePath, expectedCommit, parentEnv); err != nil {
		return err
	}
	return s.checkClean(ctx, worktreePath, parentEnv)
}

// Publish advances only ApprovedRef with a compare-and-swap update once the
// caller has verified and reviewed the exact candidate and durably recorded
// intent. The candidate must be the exact commit anchored at the task
// attempt ref. A foreign approved tip is left unchanged. A no-change
// candidate verifies the expected tip and succeeds without moving the ref.
// Sealing alone never moves the approved ref.
func (s *Store) Publish(ctx context.Context, taskID, attempt, taskParent, candidate, expectedOld string, parentEnv []string) (PublishResult, error) {
	if err := checkSlug(taskID); err != nil {
		return PublishResult{}, err
	}
	if err := checkAttempt(attempt); err != nil {
		return PublishResult{}, err
	}
	if err := checkCommitID(taskParent); err != nil {
		return PublishResult{}, fmt.Errorf("workspace: invalid task parent: %v", err)
	}
	if err := checkCommitID(candidate); err != nil {
		return PublishResult{}, fmt.Errorf("workspace: invalid candidate: %v", err)
	}
	if err := checkCommitID(expectedOld); err != nil {
		return PublishResult{}, fmt.Errorf("workspace: invalid expected tip: %v", err)
	}
	// Bind publication to the exact sealed attempt identity: only a
	// commit anchored by Seal may advance the approved ref. The attempt
	// ref must be direct so the anchored value cannot relay through a
	// symbolic ref.
	if err := s.requireDirectRef(ctx, CandidateRef(taskID, attempt), parentEnv); err != nil {
		return PublishResult{}, fmt.Errorf("workspace: attempt ref must be direct: %v", err)
	}
	anchoredOut, err := s.git(ctx, s.storePath, parentEnv, nil, "rev-parse", "--verify", CandidateRef(taskID, attempt))
	if err != nil || strings.TrimSpace(string(anchoredOut)) != candidate {
		return PublishResult{}, fmt.Errorf("workspace: candidate is not the sealed attempt")
	}
	if err := s.checkCommit(ctx, taskParent, parentEnv); err != nil {
		return PublishResult{}, fmt.Errorf("workspace: unknown task parent: %v", err)
	}
	if err := s.checkCommit(ctx, candidate, parentEnv); err != nil {
		return PublishResult{}, fmt.Errorf("workspace: unknown candidate: %v", err)
	}
	// The pinned base ref is immutable; publication must never move it,
	// even through a redirected approved ref.
	if out, err := s.git(ctx, s.storePath, parentEnv, nil, "rev-parse", "--verify", BaseRef); err != nil || strings.TrimSpace(string(out)) != s.baseCommit {
		return PublishResult{}, fmt.Errorf("workspace: pinned base ref changed")
	}
	if err := s.requireDirectRef(ctx, ApprovedRef, parentEnv); err != nil {
		return PublishResult{}, fmt.Errorf("workspace: approved ref must be direct: %v", err)
	}
	current, err := s.ApprovedTip(ctx, parentEnv)
	if err != nil {
		return PublishResult{}, err
	}
	// The transaction script verifies the pinned base, the sealed
	// attempt and the expected tip under Git's prepared locks, then
	// either advances only the direct approved ref (change) or commits
	// an empty transaction (no-change).
	attemptRef := CandidateRef(taskID, attempt)
	script := []string{
		"start",
		"option no-deref",
		"verify " + BaseRef + " " + s.baseCommit,
		"option no-deref",
		"verify " + attemptRef + " " + candidate,
	}
	inspect := func() error {
		if err := inspectPreparedRef(s.storePath, BaseRef, s.baseCommit); err != nil {
			return err
		}
		if err := inspectPreparedRef(s.storePath, attemptRef, candidate); err != nil {
			return err
		}
		if err := inspectPreparedRef(s.storePath, ApprovedRef, expectedOld); err != nil {
			return err
		}
		return nil
	}
	if candidate == taskParent {
		if expectedOld != taskParent {
			return PublishResult{}, fmt.Errorf("workspace: expected tip does not match task parent")
		}
		if current != expectedOld {
			return PublishResult{}, fmt.Errorf("workspace: approved tip changed: expected %s, found %s", shortID(expectedOld), shortID(current))
		}
		script = append(script,
			"option no-deref",
			"verify "+ApprovedRef+" "+expectedOld,
			"prepare",
		)
		if err := s.runTxn(ctx, parentEnv, script, attemptRef, inspect); err != nil {
			return PublishResult{}, fmt.Errorf("workspace: no-change publication failed: %w", err)
		}
		return PublishResult{NoChange: true, Tip: current}, nil
	}
	if expectedOld != taskParent {
		return PublishResult{}, fmt.Errorf("workspace: expected tip does not match task parent")
	}
	parentOut, err := s.git(ctx, s.storePath, parentEnv, nil, "rev-parse", "--verify", candidate+"^")
	if err != nil || strings.TrimSpace(string(parentOut)) != taskParent {
		return PublishResult{}, fmt.Errorf("workspace: candidate does not follow the task parent")
	}
	// A missing second parent is the only acceptable negative here;
	// launch, timeout, truncation and cleanup failures abort instead.
	if _, ok, err := s.gitProbe(ctx, s.storePath, parentEnv, nil, "rev-parse", "--verify", candidate+"^2"); err != nil {
		return PublishResult{}, fmt.Errorf("workspace: cannot verify candidate parents: %v", err)
	} else if ok {
		return PublishResult{}, fmt.Errorf("workspace: candidate must have a single parent")
	}
	script = append(script,
		"option no-deref",
		"update "+ApprovedRef+" "+candidate+" "+expectedOld,
		"prepare",
	)
	if err := s.runTxn(ctx, parentEnv, script, attemptRef, inspect); err != nil {
		if errors.Is(err, ErrPublicationUncertain) {
			return PublishResult{}, err
		}
		return PublishResult{}, fmt.Errorf("workspace: approved ref compare-and-swap failed: %w", err)
	}
	return PublishResult{Tip: candidate}, nil
}

// checkCommit verifies that an object ID names a commit in the private store.
func (s *Store) checkCommit(ctx context.Context, id string, parentEnv []string) error {
	out, err := s.git(ctx, s.storePath, parentEnv, nil, "cat-file", "-t", id)
	if err != nil {
		return fmt.Errorf("workspace: unknown object %s: %v", shortID(id), err)
	}
	if strings.TrimSpace(string(out)) != "commit" {
		return fmt.Errorf("workspace: object %s is not a commit", shortID(id))
	}
	return nil
}

// childEnv builds the explicit child environment for doit-owned Git
// commands: hooks and signing stay disabled and user and system Git
// configuration is ignored while the private repository configuration
// applies.
func childEnv(parentEnv []string, extraEnv map[string]string) ([]string, error) {
	overrides := map[string]string{
		"GIT_TERMINAL_PROMPT": "0",
		"GIT_CONFIG_GLOBAL":   "/dev/null",
		"GIT_CONFIG_SYSTEM":   "/dev/null",
	}
	for k, v := range extraEnv {
		overrides[k] = v
	}
	return process.BuildEnv(parentEnv, nil, overrides)
}

// requireDirectRef rejects symbolic refs so a redirected ref can never
// relay a write to another ref. A clean negative (exit with confirmed
// cleanup) means the ref is direct.
func (s *Store) requireDirectRef(ctx context.Context, ref string, parentEnv []string) error {
	if _, ok, err := s.gitProbe(ctx, s.storePath, parentEnv, nil, "symbolic-ref", "-q", ref); err != nil {
		return err
	} else if ok {
		return fmt.Errorf("workspace: ref %s must not be symbolic", ref)
	}
	return nil
}

const (
	txnPreparedOutput  = "start: ok\nprepare: ok\n"
	txnCommittedOutput = txnPreparedOutput + "commit: ok\n"
)

// RefTransactionCommitted verifies the final Git acknowledgement and cleanup
// before the controller records a recoverable publication receipt.
func RefTransactionCommitted(res process.Result, runErr error) bool {
	return runErr == nil && res.Started && res.Exited && res.ExitCode == 0 &&
		!res.TimedOut && !res.Cancelled && !res.Signaled &&
		res.Cleanup == process.CleanupConfirmed && !res.StdoutTruncated &&
		!res.StderrTruncated && string(res.Stdout) == txnCommittedOutput
}

// runTxn executes one managed `git update-ref --stdin` transaction: it
// streams the script, waits for the prepare acknowledgement, runs
// inspect while Git holds the prepared locks, then commits or aborts.
// Success requires the commit acknowledgement, zero exit, complete
// output and confirmed cleanup. The runner retains its cleanup fence.
func (s *Store) runTxn(ctx context.Context, parentEnv []string, script []string, attemptRef string, inspect func() error) (txnErr error) {
	if err := s.checkPublicationRefDirectories(attemptRef); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	env, err := childEnv(parentEnv, nil)
	if err != nil {
		return err
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		return fmt.Errorf("workspace: cannot create transaction pipe: %v", err)
	}
	defer pr.Close()
	deadline, _ := ctx.Deadline()
	if err := pw.SetWriteDeadline(deadline); err != nil {
		pw.Close()
		return fmt.Errorf("workspace: cannot set transaction pipe deadline: %w", err)
	}
	prepared := make(chan bool, 1)
	remaining := txnPreparedOutput
	runDone := make(chan struct{})
	writerDone := make(chan struct{})
	var aborted, writeErr error
	var commitSent bool
	go func() {
		defer close(writerDone)
		defer pw.Close()
		for _, line := range script {
			if _, writeErr = pw.WriteString(line + "\n"); writeErr != nil {
				return
			}
		}
		select {
		case ok := <-prepared:
			if !ok {
				return
			}
		case <-ctx.Done():
			return
		case <-runDone:
			return
		}
		if err := s.checkPublicationRefDirectories(attemptRef); err != nil {
			aborted = err
			return // EOF aborts the explicit Git transaction.
		}
		if err := inspect(); err != nil {
			aborted = err
			return // EOF aborts the explicit Git transaction.
		}
		if ctx.Err() == nil {
			const commitCommand = "commit\n"
			var written int
			written, writeErr = pw.WriteString(commitCommand)
			commitSent = written == len(commitCommand)
		}
	}()
	globalFlags := []string{
		"--no-pager", "--no-optional-locks", "--no-lazy-fetch", "--no-replace-objects",
		"-c", "core.hooksPath=/dev/null",
		"-c", "commit.gpgsign=false",
	}
	res, runErr := runGitProcess(ctx, s.runner, "git update-ref", process.Spec{
		Path:      s.gitExe,
		Args:      append(globalFlags, "update-ref", "--stdin"),
		Dir:       s.storePath,
		Env:       env,
		Timeout:   gitTimeout,
		MaxOutput: s.maxOutput,
		StdinFile: pr,
		OnStdout: func(chunk []byte) {
			// The stdout pump consumes the fixed prefix in place and
			// signals the writer once without blocking.
			if remaining == "" {
				return
			}
			if !strings.HasPrefix(remaining, string(chunk)) {
				remaining = ""
				prepared <- false
				return
			}
			remaining = remaining[len(chunk):]
			if remaining == "" {
				prepared <- true
			}
		},
	})
	close(runDone)
	<-writerDone
	defer func() {
		if commitSent && txnErr != nil {
			txnErr = fmt.Errorf("%w: %w", ErrPublicationUncertain, txnErr)
		}
	}()
	if runErr != nil {
		return fmt.Errorf("workspace: update-ref: %w", runErr)
	}
	if !res.Started {
		return fmt.Errorf("workspace: update-ref: not started: %s", res.LaunchError)
	}
	if res.TimedOut {
		return fmt.Errorf("workspace: update-ref: timed out")
	}
	if res.Cancelled {
		return fmt.Errorf("workspace: update-ref: cancelled")
	}
	if res.Cleanup != process.CleanupConfirmed {
		return fmt.Errorf("workspace: update-ref: uncertain cleanup: %s", res.CleanupDetail)
	}
	if res.StdoutTruncated || res.StderrTruncated {
		return fmt.Errorf("workspace: update-ref: output truncated, refusing to proceed")
	}
	if res.ExitCode != 0 {
		msg := strings.TrimSpace(string(res.Stderr))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		if msg == "" {
			msg = fmt.Sprintf("exit %d", res.ExitCode)
		}
		return fmt.Errorf("workspace: update-ref: %s", msg)
	}
	if aborted != nil {
		return aborted
	}
	if writeErr != nil {
		return fmt.Errorf("workspace: update-ref: missing commit acknowledgement after pipe write failure: %w", writeErr)
	}
	if !commitSent || string(res.Stdout) != txnCommittedOutput {
		return fmt.Errorf("workspace: update-ref: missing commit acknowledgement")
	}
	return nil
}

// checkPublicationRefDirectories keeps Git's ref lock and update paths
// inside the owned private store, even when the loose ref itself is regular.
func (s *Store) checkPublicationRefDirectories(attemptRef string) error {
	if err := s.checkStoreIdentity(); err != nil {
		return err
	}
	for _, ref := range []string{BaseRef, attemptRef, ApprovedRef} {
		dir := filepath.Dir(filepath.Join(s.storePath, filepath.FromSlash(ref)))
		if err := s.preflightDestination(dir); err != nil {
			return fmt.Errorf("workspace: unsafe ref directory for %s: %w", ref, err)
		}
	}
	return nil
}

// inspectPreparedRef verifies one loose ref while Git holds the prepared
// transaction locks: it must be a regular file carrying exactly the
// expected direct OID. A missing loose ref is a packed direct ref, which
// Git verified against the required nonzero OID during preparation.
func inspectPreparedRef(storePath, ref, expected string) error {
	_, err := checkLooseRef(storePath, ref, expected)
	return err
}

func checkLooseRef(storePath, ref, expected string) (bool, error) {
	path := filepath.Join(storePath, filepath.FromSlash(ref))
	fi, err := os.Lstat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return false, nil
		}
		return false, fmt.Errorf("workspace: cannot inspect ref %s: %v", ref, err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return false, fmt.Errorf("workspace: ref %s is symbolic", ref)
	}
	if !fi.Mode().IsRegular() {
		return false, fmt.Errorf("workspace: ref %s is not a regular file", ref)
	}
	if fi.Size() > 4096 {
		return false, fmt.Errorf("workspace: ref %s has unexpected content", ref)
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return false, fmt.Errorf("workspace: cannot inspect ref %s: %v", ref, err)
	}
	if string(content) != expected+"\n" {
		return false, fmt.Errorf("workspace: ref %s differs from the expected tip", ref)
	}
	return true, nil
}

// checkWorktreeHead validates proven ownership, detached state, expected
// HEAD and Git operation state before acting on a worktree. Files and index
// are preserved on refusal.
func (s *Store) checkWorktreeHead(ctx context.Context, worktreePath, expectedHEAD string, parentEnv []string) error {
	head, err := s.worktreeBasics(ctx, worktreePath, parentEnv)
	if err != nil {
		return err
	}
	if head != expectedHEAD {
		return fmt.Errorf("workspace: moved HEAD: worktree is at %s, expected %s", shortID(head), shortID(expectedHEAD))
	}
	return nil
}

// worktreeBasics validates containment, proven ownership, detached state
// and merge or rebase state, returning the current HEAD. Ownership comes
// from the bidirectional Git metadata link between the worktree `.git`
// file and this store's worktree administration directory, never from a
// registered path alone.
func (s *Store) worktreeBasics(ctx context.Context, worktreePath string, parentEnv []string) (string, error) {
	if err := s.preflightDestination(worktreePath); err != nil {
		return "", err
	}
	fi, err := os.Lstat(worktreePath)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("workspace: worktree is missing")
	}
	canon, err := canonicalize(worktreePath)
	if err != nil {
		return "", fmt.Errorf("workspace: cannot resolve worktree path: %v", err)
	}
	gitDir, err := s.linkedGitDir(canon)
	if err != nil {
		return "", err
	}
	if err := checkOperationState(gitDir); err != nil {
		return "", err
	}
	headOut, err := s.git(ctx, worktreePath, parentEnv, nil, "rev-parse", "--verify", "HEAD")
	if err != nil {
		return "", fmt.Errorf("workspace: cannot read worktree HEAD: %v", err)
	}
	head := strings.TrimSpace(string(headOut))
	if !isHexID(head) {
		return "", fmt.Errorf("workspace: worktree HEAD is not an object ID")
	}
	if _, ok, err := s.gitProbe(ctx, worktreePath, parentEnv, nil, "symbolic-ref", "-q", "HEAD"); err != nil {
		return "", fmt.Errorf("workspace: cannot inspect worktree HEAD: %v", err)
	} else if ok {
		return "", fmt.Errorf("workspace: worktree is on a branch, expected detached HEAD")
	}
	return head, nil
}

// linkedGitDir proves worktree ownership from actual Git metadata. The
// worktree `.git` file must point into this store's worktree
// administration directory, that directory's commondir must resolve back
// to this store, and its gitdir pointer must resolve back to the
// worktree's own `.git` file. An independent clone or copy fails every
// one of these checks.
func (s *Store) linkedGitDir(canonWorktree string) (string, error) {
	notOwned := fmt.Errorf("workspace: worktree is not owned by the private store")
	// The administration directory is only trustworthy beneath the
	// actual private store.
	if err := s.checkStoreIdentity(); err != nil {
		return "", notOwned
	}
	gitFile := filepath.Join(canonWorktree, ".git")
	if fi, err := os.Lstat(gitFile); err != nil || !fi.Mode().IsRegular() {
		return "", notOwned
	}
	content, err := os.ReadFile(gitFile)
	if err != nil {
		return "", notOwned
	}
	rest, ok := strings.CutPrefix(strings.TrimRight(string(content), "\r\n"), "gitdir: ")
	if !ok || rest == "" {
		return "", notOwned
	}
	linked := rest
	if !filepath.IsAbs(linked) {
		// Preserve the spelling Git resolves. Join would erase ".."
		// before symlinks in a relative Git pointer can be resolved.
		linked = canonWorktree + "/" + linked
	}
	linked, err = filepath.EvalSymlinks(linked)
	if err != nil {
		return "", notOwned
	}
	adminRoot := filepath.Join(s.storePath, "worktrees")
	if fi, err := os.Lstat(adminRoot); err != nil || !fi.IsDir() || !samePath(filepath.Dir(linked), adminRoot) {
		return "", notOwned
	}
	if fi, err := os.Stat(linked); err != nil || !fi.IsDir() {
		return "", notOwned
	}
	commonRaw, err := os.ReadFile(filepath.Join(linked, "commondir"))
	if err != nil {
		return "", notOwned
	}
	common := strings.TrimRight(string(commonRaw), "\r\n")
	if !filepath.IsAbs(common) {
		common = linked + "/" + common
	}
	if !samePath(common, s.storePath) {
		return "", notOwned
	}
	backRaw, err := os.ReadFile(filepath.Join(linked, "gitdir"))
	if err != nil {
		return "", notOwned
	}
	back := strings.TrimRight(string(backRaw), "\r\n")
	if !filepath.IsAbs(back) {
		back = linked + "/" + back
	}
	if !samePath(back, gitFile) {
		return "", notOwned
	}
	return linked, nil
}

// checkClean rejects staged, unstaged and unexpected non-ignored paths with
// NUL-delimited Git output so unusual filenames are handled correctly.
// Index flags that would hide content (assume-unchanged, skip-worktree)
// fail the check. Ignored scratch outputs are allowed.
func (s *Store) checkClean(ctx context.Context, worktreePath string, parentEnv []string) error {
	staged, err := s.git(ctx, worktreePath, parentEnv, nil, "diff", "--cached", "--name-only", "-z", "--no-ext-diff", "--no-textconv")
	if err != nil {
		return fmt.Errorf("workspace: cannot inspect staged changes: %v", err)
	}
	if len(splitNUL(staged)) > 0 {
		return fmt.Errorf("workspace: worktree has staged changes")
	}
	unstaged, err := s.git(ctx, worktreePath, parentEnv, nil, "diff", "--name-only", "-z", "--no-ext-diff", "--no-textconv")
	if err != nil {
		return fmt.Errorf("workspace: cannot inspect unstaged changes: %v", err)
	}
	if len(splitNUL(unstaged)) > 0 {
		return fmt.Errorf("workspace: worktree has unstaged changes")
	}
	others, err := s.git(ctx, worktreePath, parentEnv, nil, "ls-files", "--others", "--exclude-standard", "-z")
	if err != nil {
		return fmt.Errorf("workspace: cannot list untracked paths: %v", err)
	}
	if len(splitNUL(others)) > 0 {
		return fmt.Errorf("workspace: worktree has unexpected untracked paths")
	}
	return s.checkIndexFlags(ctx, worktreePath, parentEnv)
}

// checkIndexFlags rejects assume-unchanged and skip-worktree flags, which
// hide tracked modifications from diff-based inspection. Every entry in a
// clean checkout is reported as `H`.
func (s *Store) checkIndexFlags(ctx context.Context, worktreePath string, parentEnv []string) error {
	out, err := s.git(ctx, worktreePath, parentEnv, nil, "ls-files", "-v", "-z")
	if err != nil {
		return fmt.Errorf("workspace: cannot inspect index flags: %v", err)
	}
	for _, rec := range splitNUL(out) {
		if len(rec) < 3 || rec[1] != ' ' || rec[0] != 'H' {
			return fmt.Errorf("workspace: worktree index hides tracked content")
		}
	}
	return nil
}

// checkOperationState rejects active merge, cherry-pick, revert or rebase
// state without touching the evidence.
func checkOperationState(gitDir string) error {
	for _, name := range []string{"MERGE_HEAD", "CHERRY_PICK_HEAD", "REVERT_HEAD"} {
		if _, err := os.Lstat(filepath.Join(gitDir, name)); err == nil {
			return fmt.Errorf("workspace: worktree has an active merge state")
		}
	}
	for _, dir := range []string{"rebase-merge", "rebase-apply"} {
		if fi, err := os.Lstat(filepath.Join(gitDir, dir)); err == nil && fi.IsDir() {
			return fmt.Errorf("workspace: worktree has an active rebase state")
		}
	}
	return nil
}

// forbiddenCandidatePath rejects gitlinks (handled by mode), known private
// runtime or credential paths and unsafe escapes. Besides the top-level
// private state directory and real `.env` files, dotenv variants such as
// `.env.production` and the local MVP-02 configuration file (which may
// carry secrets) are forbidden at any depth. Example templates ending in
// `.example` carry no secrets and stay permitted.
func forbiddenCandidatePath(p string) bool {
	if p == "" || strings.HasPrefix(p, "/") {
		return true
	}
	for _, seg := range strings.Split(p, "/") {
		if seg == "" || seg == "." || seg == ".." || seg == ".doit" {
			return true
		}
	}
	base := p
	if i := strings.LastIndex(p, "/"); i >= 0 {
		base = p[i+1:]
	}
	// Real `.env` files and their variants are private, but example
	// templates (which carry no secrets) stay permitted.
	if base == ".env" || strings.HasPrefix(base, ".env.") {
		return !strings.HasSuffix(base, ".example")
	}
	return base == "doit.local.json"
}

// checkSymlinkEscape rejects absolute symlinks, which cannot observe the
// same immutable content across checkouts. Relative targets are resolved
// through the actual filesystem: intermediate symlinks (including ignored
// ones) and parent-directory components resolve exactly as the kernel
// would, because no lexical normalization happens before resolution.
// worktreeRoot must be canonical.
func checkSymlinkEscape(worktreeRoot, relPath string) error {
	full := filepath.Join(worktreeRoot, relPath)
	st, err := os.Lstat(full)
	if err != nil || st.Mode()&os.ModeSymlink == 0 {
		return nil
	}
	target, err := os.Readlink(full)
	if err != nil {
		return fmt.Errorf("workspace: cannot read symlink %q", relPath)
	}
	if filepath.IsAbs(target) {
		return fmt.Errorf("workspace: absolute symlink is not supported: %q", relPath)
	}
	dirReal, err := filepath.EvalSymlinks(filepath.Dir(full))
	if err != nil {
		return fmt.Errorf("workspace: cannot resolve symlink location %q", relPath)
	}
	resolved, err := resolveTarget(dirReal, target)
	if err != nil {
		return fmt.Errorf("workspace: cannot resolve symlink %q", relPath)
	}
	if resolved != worktreeRoot && !strings.HasPrefix(resolved, worktreeRoot+string(os.PathSeparator)) {
		return fmt.Errorf("workspace: symlink escapes the worktree: %q", relPath)
	}
	return nil
}

// resolveTarget resolves a relative symlink target against an already
// resolved directory, preserving kernel resolution semantics. The join
// is never cleaned first: cleaning "a/../b" to "b" before resolving
// would misresolve ".." through symlinked components. An existing full
// path resolves directly; a dangling tail resolves through the longest
// existing prefix, which must itself be free of premature normalization.
func resolveTarget(dirReal, target string) (string, error) {
	raw := dirReal + "/" + target
	if resolved, err := filepath.EvalSymlinks(raw); err == nil {
		return resolved, nil
	}
	parts := strings.Split(raw, "/")
	for i := len(parts) - 1; i > 0; i-- {
		prefix := strings.Join(parts[:i], "/")
		if prefix == "" {
			prefix = "/"
		}
		if _, err := os.Lstat(prefix); err != nil {
			continue
		}
		resolved, err := filepath.EvalSymlinks(prefix)
		if err != nil {
			return "", err
		}
		out := resolved
		for _, c := range parts[i:] {
			out += "/" + c
		}
		return out, nil
	}
	return "", fmt.Errorf("no existing prefix")
}

// parseStageEntry splits one NUL-terminated `ls-files --stage` record at the
// first TAB so filenames containing tabs or newlines survive intact.
func parseStageEntry(rec []byte) (mode, relPath string, err error) {
	tab := bytes.IndexByte(rec, '\t')
	if tab < 0 {
		return "", "", fmt.Errorf("malformed index entry")
	}
	header, path := rec[:tab], rec[tab+1:]
	fields := bytes.Split(header, []byte(" "))
	if len(fields) != 3 {
		return "", "", fmt.Errorf("malformed index entry")
	}
	return string(fields[0]), string(path), nil
}

// splitNUL splits NUL-delimited Git output, dropping the trailing empty
// element after the final NUL.
func splitNUL(out []byte) [][]byte {
	if len(out) == 0 {
		return nil
	}
	var paths [][]byte
	for _, p := range bytes.Split(out, []byte{0}) {
		if len(p) == 0 {
			continue
		}
		paths = append(paths, p)
	}
	return paths
}

// hasNestedGit reports whether dir contains a nested `.git` entry, which
// `git add` would stage as a gitlink or refuse outright. The search is
// bounded; complete is false when the bound stops the walk, and callers
// must fail closed instead of treating unchecked content as clean.
func hasNestedGit(dir string) (found, complete bool) {
	seen := 0
	_ = filepath.WalkDir(dir, func(_ string, d os.DirEntry, err error) error {
		if err != nil || found {
			return errStopWalk
		}
		seen++
		if seen > nestedScanBound {
			return errStopWalk
		}
		if d.Name() == ".git" {
			found = true
			return errStopWalk
		}
		return nil
	})
	if found {
		return true, true
	}
	return false, seen <= nestedScanBound
}

var errStopWalk = fmt.Errorf("stop walk")

// splitPathComponents splits an absolute path into components, dropping
// empty segments and single dots but preserving parent references for
// explicit handling by the caller.
func splitPathComponents(p string) []string {
	var out []string
	for _, c := range strings.Split(strings.TrimPrefix(p, "/"), "/") {
		if c == "" || c == "." {
			continue
		}
		out = append(out, c)
	}
	return out
}

// resolvePrefix walks an absolute path left to right exactly as the
// kernel would: symlinks resolve before any following ".." component,
// and a ".." pops a preceding missing component before touching the
// resolved prefix. The walk stops at genuinely missing content, so the
// result never invents filesystem entries. Dangling symlinks and lookup
// failures other than absence are errors. It returns the deepest existing
// resolved prefix and the remaining missing tail.
func resolvePrefix(p string) (resolved string, rest []string, err error) {
	if p == "" || !filepath.IsAbs(p) {
		return "", nil, fmt.Errorf("workspace: path must be absolute")
	}
	comps := splitPathComponents(p)
	cur := "/"
	var missing []string
	for _, c := range comps {
		if c == ".." {
			if len(missing) > 0 {
				missing = missing[:len(missing)-1]
				continue
			}
			cur = filepath.Dir(cur)
			continue
		}
		if len(missing) > 0 {
			missing = append(missing, c)
			continue
		}
		var next string
		if cur == "/" {
			next = "/" + c
		} else {
			next = cur + "/" + c
		}
		fi, lerr := os.Lstat(next)
		if lerr != nil {
			if !os.IsNotExist(lerr) {
				return "", nil, lerr
			}
			missing = append(missing, c)
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			resolved, rerr := filepath.EvalSymlinks(next)
			if rerr != nil {
				return "", nil, rerr
			}
			cur = resolved
			continue
		}
		cur = next
	}
	return cur, missing, nil
}

// resolveSuppliedPath resolves a caller-supplied absolute path left to
// right: symlinks resolve before any following ".." component, dangling
// symlinks are errors, permission failures propagate, and only a genuine
// missing component permits appending the remaining tail.
func resolveSuppliedPath(p string) (string, error) {
	resolved, rest, err := resolvePrefix(p)
	if err != nil {
		return "", err
	}
	out := resolved
	for _, t := range rest {
		if out == "/" {
			out = "/" + t
		} else {
			out += "/" + t
		}
	}
	return out, nil
}

// longestExisting returns the longest existing prefix of a cleaned path
// without creating anything.
func longestExisting(p string) string {
	cur := filepath.Clean(p)
	for {
		if _, err := os.Lstat(cur); err == nil {
			return cur
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return cur
		}
		cur = parent
	}
}

// canonicalize resolves symlinks for the longest existing prefix without
// creating anything.
func canonicalize(p string) (string, error) {
	clean := filepath.Clean(p)
	if clean == "" {
		return "", fmt.Errorf("empty path")
	}
	cur := clean
	var tail []string
	for {
		if _, err := os.Lstat(cur); err == nil {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean, nil
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
	resolved, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", err
	}
	out := resolved
	for _, t := range tail {
		out = filepath.Join(out, t)
	}
	return filepath.Clean(out), nil
}

// preflightDestination validates a derived store or worktree destination
// before creating or mutating it: a strict relative path beneath the
// anchored run directory, walked component by component exactly as the
// kernel would resolve it. Symlinks (including dangling links) and
// non-directories are refused where a directory is expected, and every
// existing ancestor is checked for identity overlap with the source
// checkout. An absent tail is safe only after its existing prefix
// passes; permission and I/O errors propagate.
func (s *Store) preflightDestination(dest string) error {
	if err := s.checkRunAnchored(); err != nil {
		return err
	}
	if !filepath.IsAbs(dest) {
		return fmt.Errorf("workspace: destination must be absolute")
	}
	rel, err := filepath.Rel(s.runDir, dest)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return fmt.Errorf("workspace: destination is not strictly beneath the run directory")
	}
	// Walk the raw destination components, not the cleaned relative
	// form, so a ".." after a symlink cannot slip past containment.
	runComps := splitPathComponents(s.runDir)
	raw := splitPathComponents(dest)
	if len(raw) < len(runComps) {
		return fmt.Errorf("workspace: destination escapes the run directory")
	}
	for i, c := range runComps {
		if raw[i] != c {
			return fmt.Errorf("workspace: destination escapes the run directory")
		}
	}
	rest := raw[len(runComps):]
	if len(rest) == 0 {
		return fmt.Errorf("workspace: destination escapes the run directory")
	}
	cur := s.runDir
	var missing []string
	for _, c := range rest {
		if c == ".." {
			if len(missing) > 0 {
				missing = missing[:len(missing)-1]
				continue
			}
			if cur == s.runDir {
				return fmt.Errorf("workspace: destination escapes the run directory")
			}
			cur = filepath.Dir(cur)
			continue
		}
		if len(missing) > 0 {
			missing = append(missing, c)
			continue
		}
		var next string
		if cur == "/" {
			next = "/" + c
		} else {
			next = cur + "/" + c
		}
		fi, err := os.Lstat(next)
		if err != nil {
			if !os.IsNotExist(err) {
				return fmt.Errorf("workspace: cannot inspect destination: %v", err)
			}
			missing = append(missing, c)
			continue
		}
		if fi.Mode()&os.ModeSymlink != 0 {
			return fmt.Errorf("workspace: destination contains a symlink: %q", next)
		}
		if !fi.IsDir() {
			return fmt.Errorf("workspace: destination contains a non-directory: %q", next)
		}
		if inside, err := pathWithinDir(s.sourceRoot, next); err != nil {
			return fmt.Errorf("workspace: cannot resolve destination: %v", err)
		} else if inside {
			return fmt.Errorf("workspace: destination is inside the source checkout")
		}
		cur = next
	}
	return nil
}

// checkRunAnchored rejects a substituted run directory: the current path
// must still name the same filesystem object pinned at initialization.
func (s *Store) checkRunAnchored() error {
	fi, err := os.Stat(s.runDir)
	if err != nil || s.runID == nil || !os.SameFile(fi, s.runID) {
		return fmt.Errorf("workspace: run directory was substituted")
	}
	return nil
}

// checkStoreIdentity rejects a substituted private store directory before
// using it as a Git working directory.
func (s *Store) checkStoreIdentity() error {
	fi, err := os.Stat(s.storePath)
	if err != nil || s.storeID == nil || !os.SameFile(fi, s.storeID) {
		return fmt.Errorf("workspace: private store directory was substituted")
	}
	return nil
}

// pathWithinDir reports whether path is dir itself or beneath it, by
// filesystem identity along actually resolved ancestors. The path is
// resolved left to right exactly as the kernel would, so symlinks
// (dangling ones fail closed) resolve before any following ".."
// component and no lexical normalization can hide a symlink escape.
// Containment is then decided by walking up from the resolved location,
// since an intermediate match followed by ".." may still leave the
// directory. Missing trailing components end the walk; an unresolvable
// dir or a lookup error other than absence is an error.
func pathWithinDir(dir, path string) (bool, error) {
	dirInfo, err := os.Stat(dir)
	if err != nil {
		return false, err
	}
	resolved, _, err := resolvePrefix(path)
	if err != nil {
		return false, err
	}
	for cur := resolved; ; {
		if same, err := sameFileAt(cur, dirInfo); err != nil {
			return false, err
		} else if same {
			return true, nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false, nil
		}
		cur = parent
	}
}

// sameFileAt reports whether an existing path names the same file as
// the given FileInfo.
func sameFileAt(path string, info os.FileInfo) (bool, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return false, err
	}
	return os.SameFile(fi, info), nil
}

// samePath reports whether two paths name the same filesystem object.
func samePath(a, b string) bool {
	ai, err := os.Stat(a)
	if err != nil {
		return false
	}
	bi, err := os.Stat(b)
	if err != nil {
		return false
	}
	return os.SameFile(ai, bi)
}

func isHexID(s string) bool {
	return hex40.MatchString(s) || hex64.MatchString(s)
}

func checkCommitID(id string) error {
	if !isHexID(id) {
		return fmt.Errorf("workspace: object ID is malformed")
	}
	return nil
}

func checkSlug(taskID string) error {
	if !slugRe.MatchString(taskID) {
		return fmt.Errorf("workspace: task ID %q is malformed", taskID)
	}
	return nil
}

func checkAttempt(attempt string) error {
	if !attemptRe.MatchString(attempt) {
		return fmt.Errorf("workspace: attempt %q is malformed", attempt)
	}
	return nil
}

func shortID(id string) string {
	if len(id) > 12 {
		return id[:12]
	}
	return id
}

// git executes one managed Git subprocess that must succeed, with a
// deadline, bounded output and an explicit child environment. Truncated
// output fails closed: safety checks must never interpret a prefix as
// complete. Hooks and signing stay disabled for doit-owned operations, and
// user and system Git configuration is ignored while the private
// repository configuration applies. No repository, index or configuration
// override is inherited; callers pass GIT_INDEX_FILE only for the
// temporary-index children that need it.
func (s *Store) git(ctx context.Context, dir string, parentEnv []string, extraEnv map[string]string, args ...string) ([]byte, error) {
	if dir == s.storePath {
		if err := s.checkStoreIdentity(); err != nil {
			return nil, err
		}
	}
	out, stderr, ok, err := runGit(s.runner, s.maxOutput, s.gitExe, ctx, dir, parentEnv, extraEnv, nil, args...)
	if err != nil {
		return nil, err
	}
	if !ok {
		msg := strings.TrimSpace(string(stderr))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		if msg == "" {
			msg = "command failed"
		}
		return nil, fmt.Errorf("workspace: %s: %s", commandName(args), msg)
	}
	return out, nil
}

func (s *Store) gitStdin(ctx context.Context, dir string, parentEnv []string, extraEnv map[string]string, stdin []byte, args ...string) ([]byte, error) {
	if dir == s.storePath {
		if err := s.checkStoreIdentity(); err != nil {
			return nil, err
		}
	}
	out, stderr, ok, err := runGit(s.runner, s.maxOutput, s.gitExe, ctx, dir, parentEnv, extraEnv, stdin, args...)
	if err != nil {
		return nil, err
	}
	if !ok {
		msg := strings.TrimSpace(string(stderr))
		if len(msg) > 300 {
			msg = msg[:300]
		}
		if msg == "" {
			msg = "command failed"
		}
		return nil, fmt.Errorf("workspace: %s: %s", commandName(args), msg)
	}
	return out, nil
}

// gitProbe runs one managed Git subprocess where a clean non-zero exit is
// an expected negative outcome. It reports ok=false only for a non-zero
// exit with confirmed cleanup and complete output. Launch, timeout,
// truncation and cleanup failures return err so callers never mistake an
// operational failure for evidence.
func (s *Store) gitProbe(ctx context.Context, dir string, parentEnv []string, extraEnv map[string]string, args ...string) (out []byte, ok bool, err error) {
	if dir == s.storePath {
		if cerr := s.checkStoreIdentity(); cerr != nil {
			return nil, false, cerr
		}
	}
	return runGitProbe(s.runner, s.maxOutput, s.gitExe, ctx, dir, parentEnv, extraEnv, args...)
}

func runGit(runner *process.Runner, maxOut int64, gitExe string, ctx context.Context, dir string, parentEnv []string, extraEnv map[string]string, stdin []byte, args ...string) (stdout, stderr []byte, ok bool, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	ctx, cancel := context.WithTimeout(ctx, gitTimeout)
	defer cancel()
	env, err := childEnv(parentEnv, extraEnv)
	if err != nil {
		return nil, nil, false, err
	}
	full := []string{
		"--no-pager", "--no-optional-locks", "--no-lazy-fetch", "--no-replace-objects",
		"-c", "core.hooksPath=/dev/null",
		"-c", "commit.gpgsign=false",
	}
	full = append(full, args...)
	name := commandName(args)
	if maxOut <= 0 {
		maxOut = defaultMaxOutput
	}
	res, runErr := runGitProcess(ctx, runner, name, process.Spec{
		Path:      gitExe,
		Args:      full,
		Dir:       dir,
		Env:       env,
		Timeout:   gitTimeout,
		MaxOutput: maxOut,
		Stdin:     stdin,
	})
	if runErr != nil {
		return nil, nil, false, fmt.Errorf("workspace: %s: %w", name, runErr)
	}
	if !res.Started {
		return nil, nil, false, fmt.Errorf("workspace: %s: not started: %s", name, res.LaunchError)
	}
	// A timed-out or cancelled invocation proves nothing: its exit
	// status must never read as a legitimate negative result.
	if res.TimedOut {
		return nil, nil, false, fmt.Errorf("workspace: %s: timed out", name)
	}
	if res.Cancelled {
		return nil, nil, false, fmt.Errorf("workspace: %s: cancelled", name)
	}
	// An uncertain cleanup fences the shared runner; the outcome proves
	// nothing and must never read as a negative.
	if res.Cleanup == process.CleanupUncertain {
		return nil, nil, false, fmt.Errorf("workspace: %s: uncertain cleanup: %s", name, res.CleanupDetail)
	}
	if res.StdoutTruncated {
		return nil, nil, false, fmt.Errorf("workspace: %s: output truncated, refusing to proceed", name)
	}
	if res.ExitCode != 0 {
		if res.Cleanup != process.CleanupConfirmed {
			return nil, nil, false, fmt.Errorf("workspace: %s: cannot confirm cleanup", name)
		}
		return append([]byte(nil), res.Stdout...), append([]byte(nil), res.Stderr...), false, nil
	}
	if res.Cleanup != process.CleanupConfirmed {
		return nil, nil, false, fmt.Errorf("workspace: %s: cannot confirm cleanup", name)
	}
	return append([]byte(nil), res.Stdout...), nil, true, nil
}

// commandName names the subcommand for diagnostics, skipping global
// option pairs.
func commandName(args []string) string {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if a == "-c" {
			i++
			continue
		}
		if !strings.HasPrefix(a, "-") {
			return "git " + a
		}
	}
	return "git"
}

// runGitProbe reports a clean non-zero exit as ok=false. Any operational
// failure returns err.
func runGitProbe(runner *process.Runner, maxOut int64, gitExe string, ctx context.Context, dir string, parentEnv []string, extraEnv map[string]string, args ...string) ([]byte, bool, error) {
	out, _, ok, err := runGit(runner, maxOut, gitExe, ctx, dir, parentEnv, extraEnv, nil, args...)
	return out, ok, err
}
