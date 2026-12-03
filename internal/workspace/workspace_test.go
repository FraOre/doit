package workspace

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/FraOre/doit/internal/process"
	"github.com/FraOre/doit/internal/validate"
)

func testGit(t *testing.T) string {
	t.Helper()
	p, err := exec.LookPath("git")
	if err != nil {
		t.Fatalf("git not found: %v", err)
	}
	out, err := exec.Command(p, "--version").CombinedOutput()
	if err != nil || !strings.Contains(string(out), "git version") {
		if fallback, ferr := exec.LookPath("/usr/bin/git"); ferr == nil {
			return fallback
		}
		t.Fatalf("git --version failed: %v %s", err, out)
	}
	return p
}

func sh(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "PATH=" + os.Getenv("PATH")}
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v in %s: %v: %s", args, dir, err, errb.String())
	}
	return out.String()
}

func shFail(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "PATH=" + os.Getenv("PATH")}
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err == nil {
		t.Fatalf("git %v in %s unexpectedly succeeded", args, dir)
	}
	return errb.String() + out.String()
}

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func writeExe(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// cleanParentEnv mirrors the trusted PATH rules: absolute components only.
func cleanParentEnv(t *testing.T, binDir string) []string {
	t.Helper()
	var parts []string
	for _, p := range filepath.SplitList(os.Getenv("PATH")) {
		if p != "" && filepath.IsAbs(p) {
			parts = append(parts, p)
		}
	}
	if binDir != "" {
		parts = append([]string{binDir}, parts...)
	}
	newPath := strings.Join(parts, ":")
	env := os.Environ()
	for i, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			env[i] = "PATH=" + newPath
		}
	}
	return env
}

func planJSON(gate string) string {
	return `{"version": 1, "title": "Test plan", "objectives": ["Provide stable validation."], "tasks": [{"id": "alpha", "title": "Alpha", "instructions": "Implement alpha.", "depends_on": [], "acceptance_criteria": ["alpha-ok: Works."], "constraints": [], "commit_message": "feat: implement alpha", "verification": [{"name": "tests", "argv": ["` + gate + `"], "cwd": "."}]}]}`
}

func configJSON(dev, rev string) string {
	return `{"version": 1, "developer": {"argv": ["` + dev + `"], "model": "provider/model"}, "reviewer": {"argv": ["` + rev + `"], "model": "gpt-6.2-sol"}}`
}

type fixture struct {
	git       string
	src       string
	head      string
	parentEnv []string
	res       *validate.Result
}

func setupFixture(t *testing.T) fixture {
	t.Helper()
	return setupFixtureAt(t, t.TempDir())
}

func setupFixtureAt(t *testing.T, src string) fixture {
	t.Helper()
	git := testGit(t)
	if err := os.MkdirAll(src, 0o755); err != nil {
		t.Fatal(err)
	}
	sh(t, src, "init", "-q")
	sh(t, src, "config", "user.email", "t@t.t")
	sh(t, src, "config", "user.name", "t")
	writeFile(t, filepath.Join(src, "f.txt"), "hello\n")
	writeFile(t, filepath.Join(src, "del.txt"), "delete me\n")
	writeFile(t, filepath.Join(src, ".gitignore"), "*.ignored\n")
	sh(t, src, "add", ".")
	sh(t, src, "commit", "-qm", "feat: init")
	head := strings.TrimSpace(sh(t, src, "rev-parse", "HEAD"))
	// Dirty the source: unstaged edit, staged addition and untracked file.
	writeFile(t, filepath.Join(src, "f.txt"), "hello\ndirty\n")
	writeFile(t, filepath.Join(src, "staged-new.txt"), "staged\n")
	sh(t, src, "add", "staged-new.txt")
	writeFile(t, filepath.Join(src, "untracked.txt"), "untracked\n")

	binDir := t.TempDir()
	dev := writeExe(t, binDir, "dev-tool")
	rev := writeExe(t, binDir, "rev-tool")
	gate := writeExe(t, binDir, "gate-tool")
	planPath := filepath.Join(t.TempDir(), "plan.json")
	writeFile(t, planPath, planJSON(gate))
	configPath := filepath.Join(t.TempDir(), "doit.local.json")
	writeFile(t, configPath, configJSON(dev, rev))
	parentEnv := cleanParentEnv(t, binDir)
	res, err := validate.Validate(validate.Options{
		InvokingDir: src,
		PlanFile:    planPath,
		RepoDir:     src,
		ConfigFile:  configPath,
		ParentEnv:   parentEnv,
		StateDir:    filepath.Join(t.TempDir(), "state"),
		GitExe:      git,
	})
	if err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
	if res.BaseCommit != head {
		t.Fatalf("base %q != HEAD %q", res.BaseCommit, head)
	}
	return fixture{git: git, src: src, head: head, parentEnv: parentEnv, res: res}
}

type sourceSnap struct {
	head     string
	status   string
	refs     string
	worktree string
	index    string
	config   string
	content  string
}

func hashFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func snapSource(t *testing.T, src string) sourceSnap {
	t.Helper()
	content, err := os.ReadFile(filepath.Join(src, "f.txt"))
	if err != nil {
		t.Fatal(err)
	}
	return sourceSnap{
		head:     strings.TrimSpace(sh(t, src, "rev-parse", "HEAD")),
		status:   sh(t, src, "--no-optional-locks", "status", "--porcelain"),
		refs:     sh(t, src, "show-ref"),
		worktree: sh(t, src, "worktree", "list", "--porcelain"),
		index:    hashFile(t, filepath.Join(src, ".git", "index")),
		config:   hashFile(t, filepath.Join(src, ".git", "config")),
		content:  string(content),
	}
}

func assertSourceUnchanged(t *testing.T, src string, before sourceSnap) {
	t.Helper()
	after := snapSource(t, src)
	if after != before {
		t.Fatalf("source checkout changed:\nbefore=%+v\nafter=%+v", before, after)
	}
}

func devIndexHash(t *testing.T, devPath string) string {
	t.Helper()
	gitDir := strings.TrimSpace(sh(t, devPath, "rev-parse", "--absolute-git-dir"))
	return hashFile(t, filepath.Join(gitDir, "index"))
}

func mustContain(t *testing.T, err error, substr string) {
	t.Helper()
	if err == nil {
		t.Fatalf("expected error containing %q, got nil", substr)
	}
	if !strings.Contains(strings.ToLower(err.Error()), strings.ToLower(substr)) {
		t.Fatalf("error %q does not contain %q", err.Error(), substr)
	}
}

func TestPrivateCheckpoint(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	before := snapSource(t, fx.src)

	runDir := filepath.Join(t.TempDir(), "run")
	store, err := InitStore(ctx, fx.res, runDir, fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	// Private store uses the pinned base and carries no remote or alternates.
	if tip, err := store.ApprovedTip(ctx, fx.parentEnv); err != nil || tip != fx.head {
		t.Fatalf("approved tip = %q, %v; want %q", tip, err, fx.head)
	}
	if got := strings.TrimSpace(sh(t, store.storePath, "rev-parse", "--verify", BaseRef+"^{commit}")); got != fx.head {
		t.Fatalf("base ref = %q, want %q", got, fx.head)
	}
	_ = shFail(t, store.storePath, "config", "--get-regexp", `^remote\.`)
	if _, err := os.Lstat(filepath.Join(store.storePath, "objects", "info", "alternates")); !os.IsNotExist(err) {
		t.Fatalf("alternates file must not exist")
	}
	assertSourceUnchanged(t, fx.src, before)

	// Developer worktree from the approved parent.
	devPath, parent, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	if parent != fx.head {
		t.Fatalf("task parent = %q, want %q", parent, fx.head)
	}

	// Work product: edit, deletion, mode change and NUL-hostile filename.
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev change\n")
	if err := os.Remove(filepath.Join(devPath, "del.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(devPath, "f.txt"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(devPath, "added.txt"), "new\n")
	weird := "weird \n newline \u2603.txt"
	writeFile(t, filepath.Join(devPath, weird), "weird\n")
	writeFile(t, filepath.Join(devPath, "dev-only.ignored"), "ignored\n")
	indexBefore := devIndexHash(t, devPath)

	candidate, noChange, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	if noChange || candidate == fx.head {
		t.Fatalf("expected a change candidate, got noChange=%v candidate=%q", noChange, candidate)
	}
	if got := strings.TrimSpace(sh(t, store.storePath, "rev-parse", "--verify", CandidateRef("alpha", "1"))); got != candidate {
		t.Fatalf("attempt ref = %q, want %q", got, candidate)
	}
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("sealing moved the approved tip to %q", tip)
	}
	if got := devIndexHash(t, devPath); got != indexBefore {
		t.Fatalf("developer index changed by sealing")
	}

	// Unfinished work after sealing must not enter the candidate.
	writeFile(t, filepath.Join(devPath, "unfinished.txt"), "later\n")

	verifyPath, err := store.EnsureVerify(ctx, "alpha", candidate, "1", fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureVerify failed: %v", err)
	}
	reviewPath, err := store.EnsureReview(ctx, "alpha", "", candidate, fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureReview failed: %v", err)
	}
	if verifyPath == reviewPath {
		t.Fatalf("verify and review checkouts must be separate")
	}
	for _, p := range []string{verifyPath, reviewPath} {
		if got := strings.TrimSpace(sh(t, p, "rev-parse", "HEAD")); got != candidate {
			t.Fatalf("checkout %s HEAD = %q, want %q", p, got, candidate)
		}
		if b, err := os.ReadFile(filepath.Join(p, "f.txt")); err != nil || string(b) != "hello\ndev change\n" {
			t.Fatalf("checkout %s f.txt = %q, %v", p, b, err)
		}
		fi, err := os.Stat(filepath.Join(p, "f.txt"))
		if err != nil || fi.Mode().Perm()&0o111 == 0 {
			t.Fatalf("checkout %s lost the mode change", p)
		}
		if _, err := os.Lstat(filepath.Join(p, "del.txt")); !os.IsNotExist(err) {
			t.Fatalf("checkout %s still contains the deleted file", p)
		}
		if b, err := os.ReadFile(filepath.Join(p, "added.txt")); err != nil || string(b) != "new\n" {
			t.Fatalf("checkout %s added.txt = %q, %v", p, b, err)
		}
		if b, err := os.ReadFile(filepath.Join(p, weird)); err != nil || string(b) != "weird\n" {
			t.Fatalf("checkout %s weird file = %q, %v", p, b, err)
		}
		if _, err := os.Lstat(filepath.Join(p, "dev-only.ignored")); !os.IsNotExist(err) {
			t.Fatalf("checkout %s contains the ignored developer file", p)
		}
		if _, err := os.Lstat(filepath.Join(p, "unfinished.txt")); !os.IsNotExist(err) {
			t.Fatalf("checkout %s contains unfinished work", p)
		}
	}
	assertSourceUnchanged(t, fx.src, before)

	// No-change candidate: clean worktree seals to the parent itself.
	if _, _, err := store.PrepareDev(ctx, "beta", fx.parentEnv); err != nil {
		t.Fatalf("PrepareDev beta failed: %v", err)
	}
	betaDev := store.DevPath("beta")
	nc, noChange, err := store.Seal(ctx, "beta", "1", "feat: beta checkpoint", fx.parentEnv)
	if err != nil {
		t.Fatalf("no-change Seal failed: %v", err)
	}
	if !noChange || nc != fx.head {
		t.Fatalf("expected no-change candidate %q, got noChange=%v %q", fx.head, noChange, nc)
	}
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("no-change seal moved the approved tip")
	}
	if _, err := store.EnsureVerify(ctx, "beta", nc, "1", fx.parentEnv); err != nil {
		t.Fatalf("no-change EnsureVerify failed: %v", err)
	}

	// Private path and escape rejection preserves work and the approved tip.
	symlink := filepath.Join(betaDev, "evil-link")
	if err := os.Symlink("/etc/passwd", symlink); err != nil {
		t.Fatal(err)
	}
	_, _, err = store.Seal(ctx, "beta", "2", "feat: beta checkpoint", fx.parentEnv)
	mustContain(t, err, "symlink")
	if _, lerr := os.Lstat(symlink); lerr != nil {
		t.Fatalf("symlink was not preserved: %v", lerr)
	}
	if err := os.Remove(symlink); err != nil {
		t.Fatal(err)
	}
	relEscape := filepath.Join(betaDev, "rel-escape")
	if err := os.Symlink("../outside", relEscape); err != nil {
		t.Fatal(err)
	}
	_, _, err = store.Seal(ctx, "beta", "2", "feat: beta checkpoint", fx.parentEnv)
	mustContain(t, err, "symlink")
	if err := os.Remove(relEscape); err != nil {
		t.Fatal(err)
	}
	doitDir := filepath.Join(betaDev, ".doit")
	if err := os.MkdirAll(doitDir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(doitDir, "state.json"), "{}\n")
	_, _, err = store.Seal(ctx, "beta", "2", "feat: beta checkpoint", fx.parentEnv)
	mustContain(t, err, "private")
	if _, lerr := os.Lstat(filepath.Join(doitDir, "state.json")); lerr != nil {
		t.Fatalf("private runtime file was not preserved: %v", lerr)
	}
	if err := os.RemoveAll(doitDir); err != nil {
		t.Fatal(err)
	}
	envFile := filepath.Join(betaDev, ".env")
	writeFile(t, envFile, "SECRET=x\n")
	_, _, err = store.Seal(ctx, "beta", "2", "feat: beta checkpoint", fx.parentEnv)
	mustContain(t, err, "private")
	if err := os.Remove(envFile); err != nil {
		t.Fatal(err)
	}
	submod := filepath.Join(betaDev, "submod")
	if err := os.MkdirAll(submod, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(submod, "nested.txt"), "nested\n")
	sh(t, submod, "init", "-q")
	sh(t, submod, "config", "user.email", "t@t.t")
	sh(t, submod, "config", "user.name", "t")
	sh(t, submod, "add", ".")
	sh(t, submod, "commit", "-qm", "feat: nested")
	_, _, err = store.Seal(ctx, "beta", "2", "feat: beta checkpoint", fx.parentEnv)
	mustContain(t, err, "gitlink")
	if _, lerr := os.Lstat(filepath.Join(submod, ".git")); lerr != nil {
		t.Fatalf("gitlink was not preserved: %v", lerr)
	}
	if err := os.RemoveAll(submod); err != nil {
		t.Fatal(err)
	}
	if got := strings.TrimSpace(sh(t, betaDev, "rev-parse", "HEAD")); got != fx.head {
		t.Fatalf("beta HEAD moved to %q", got)
	}
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("rejected seals moved the approved tip to %q", tip)
	}

	// Expected-tip publication advances the approved ref.
	pub, err := store.Publish(ctx, "alpha", "1", fx.head, candidate, fx.head, fx.parentEnv)
	if err != nil {
		t.Fatalf("Publish failed: %v", err)
	}
	if pub.NoChange || pub.Tip != candidate {
		t.Fatalf("publish result = %+v, want tip %q", pub, candidate)
	}
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != candidate {
		t.Fatalf("approved tip = %q, want %q", tip, candidate)
	}

	// A foreign approved tip survives a stale compare-and-swap.
	if _, _, err := store.PrepareDev(ctx, "gamma", fx.parentEnv); err != nil {
		t.Fatalf("PrepareDev gamma failed: %v", err)
	}
	gammaDev := store.DevPath("gamma")
	writeFile(t, filepath.Join(gammaDev, "g.txt"), "gamma\n")
	candidate2, _, err := store.Seal(ctx, "gamma", "1", "feat: gamma change", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal gamma failed: %v", err)
	}
	writeFile(t, filepath.Join(gammaDev, "gamma-unfinished.txt"), "wip\n")
	tree := strings.TrimSpace(sh(t, store.storePath, "rev-parse", candidate+"^{tree}"))
	foreign := strings.TrimSpace(sh(t, store.storePath, "-c", "user.email=t@t.t", "-c", "user.name=t", "commit-tree", tree, "-m", "foreign"))
	sh(t, store.storePath, "update-ref", ApprovedRef, foreign)
	_, err = store.Publish(ctx, "gamma", "1", candidate, candidate2, candidate, fx.parentEnv)
	mustContain(t, err, "compare-and-swap")
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != foreign {
		t.Fatalf("foreign tip was clobbered: %q", tip)
	}
	if b, err := os.ReadFile(filepath.Join(gammaDev, "gamma-unfinished.txt")); err != nil || string(b) != "wip\n" {
		t.Fatalf("unfinished work did not survive: %q %v", b, err)
	}
	assertSourceUnchanged(t, fx.src, before)
}

func TestWorktreeDrift(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	before := snapSource(t, fx.src)
	runDir := filepath.Join(t.TempDir(), "run")
	store, err := InitStore(ctx, fx.res, runDir, fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}

	devPath, _, err := store.PrepareDev(ctx, "drift", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}

	// A moved HEAD cannot seal; the suspect commit is preserved.
	sh(t, devPath, "-c", "user.email=t@t.t", "-c", "user.name=t", "commit", "--allow-empty", "-qm", "feat: sneaky")
	_, _, err = store.Seal(ctx, "drift", "1", "feat: implement alpha", fx.parentEnv)
	mustContain(t, err, "HEAD")
	if got := strings.TrimSpace(sh(t, devPath, "rev-parse", "HEAD")); got == fx.head {
		t.Fatalf("suspect commit was discarded")
	}
	sh(t, devPath, "reset", "--hard", "-q", fx.head)

	// Merge and rebase state block a handoff and are preserved.
	gitDir := strings.TrimSpace(sh(t, devPath, "rev-parse", "--absolute-git-dir"))
	writeFile(t, filepath.Join(gitDir, "MERGE_HEAD"), fx.head+"\n")
	_, _, err = store.Seal(ctx, "drift", "1", "feat: implement alpha", fx.parentEnv)
	mustContain(t, err, "merge")
	if _, lerr := os.Lstat(filepath.Join(gitDir, "MERGE_HEAD")); lerr != nil {
		t.Fatalf("merge evidence was not preserved: %v", lerr)
	}
	if err := os.Remove(filepath.Join(gitDir, "MERGE_HEAD")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(gitDir, "rebase-merge"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, _, err = store.Seal(ctx, "drift", "1", "feat: implement alpha", fx.parentEnv)
	mustContain(t, err, "rebase")
	if err := os.RemoveAll(filepath.Join(gitDir, "rebase-merge")); err != nil {
		t.Fatal(err)
	}

	// Scratch drift: tracked and unexpected non-ignored changes fail,
	// ignored verification output stays confined.
	reviewPath, err := store.EnsureReview(ctx, "drift", "", fx.head, fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureReview failed: %v", err)
	}
	writeFile(t, filepath.Join(reviewPath, "f.txt"), "hello\nreview drift\n")
	mustContain(t, store.CheckCheckout(ctx, reviewPath, fx.head, fx.parentEnv), "unstaged")
	sh(t, reviewPath, "add", "f.txt")
	mustContain(t, store.CheckCheckout(ctx, reviewPath, fx.head, fx.parentEnv), "staged")
	if b, err := os.ReadFile(filepath.Join(reviewPath, "f.txt")); err != nil || string(b) != "hello\nreview drift\n" {
		t.Fatalf("suspect scratch content was not preserved: %q %v", b, err)
	}
	sh(t, reviewPath, "reset", "-q")
	writeFile(t, filepath.Join(reviewPath, "f.txt"), "hello\n")
	writeFile(t, filepath.Join(reviewPath, "scratch.txt"), "scratch\n")
	mustContain(t, store.CheckCheckout(ctx, reviewPath, fx.head, fx.parentEnv), "untracked")
	if err := os.Remove(filepath.Join(reviewPath, "scratch.txt")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(reviewPath, "out.ignored"), "build output\n")
	if err := store.CheckCheckout(ctx, reviewPath, fx.head, fx.parentEnv); err != nil {
		t.Fatalf("ignored scratch output must stay allowed: %v", err)
	}

	verifyPath, err := store.EnsureVerify(ctx, "drift", fx.head, "v1", fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureVerify failed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(verifyPath, "out.ignored")); !os.IsNotExist(err) {
		t.Fatalf("ignored verification output leaked into the other checkout")
	}
	if err := store.CheckCheckout(ctx, verifyPath, fx.head, fx.parentEnv); err != nil {
		t.Fatalf("clean verification checkout rejected: %v", err)
	}
	writeFile(t, filepath.Join(verifyPath, "f.txt"), "hello\nverify drift\n")
	mustContain(t, store.CheckCheckout(ctx, verifyPath, fx.head, fx.parentEnv), "unstaged")
	writeFile(t, filepath.Join(verifyPath, "f.txt"), "hello\n")
	if _, err := store.EnsureVerify(ctx, "drift", fx.head, "v1", fx.parentEnv); err == nil {
		t.Fatalf("reusing a verification path must fail")
	}
	if got := strings.TrimSpace(sh(t, verifyPath, "rev-parse", "HEAD")); got != fx.head {
		t.Fatalf("suspect verification checkout was not preserved")
	}

	// Ordinary developer edits stay eligible for sealing.
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\nordinary\n")
	writeFile(t, filepath.Join(devPath, "new-ok.txt"), "ok\n")
	candidate, noChange, err := store.Seal(ctx, "drift", "2", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("ordinary edits must seal: %v", err)
	}
	if noChange {
		t.Fatalf("expected a change candidate")
	}
	// The stable review checkout follows the new candidate once clean.
	moved, err := store.EnsureReview(ctx, "drift", fx.head, candidate, fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureReview move failed: %v", err)
	}
	if moved != reviewPath {
		t.Fatalf("review path moved: %q", moved)
	}
	if got := strings.TrimSpace(sh(t, reviewPath, "rev-parse", "HEAD")); got != candidate {
		t.Fatalf("review HEAD = %q, want %q", got, candidate)
	}

	// A candidate or worktree with the wrong identity cannot advance the
	// private approved ref.
	tree := strings.TrimSpace(sh(t, store.storePath, "rev-parse", fx.head+"^{tree}"))
	foreignParent := strings.TrimSpace(sh(t, store.storePath, "-c", "user.email=t@t.t", "-c", "user.name=t", "commit-tree", tree, "-m", "foreign"))
	if _, err := store.Publish(ctx, "drift", "2", foreignParent, candidate, foreignParent, fx.parentEnv); err == nil {
		t.Fatalf("wrong-parent publish must fail")
	} else if !strings.Contains(strings.ToLower(err.Error()), "parent") {
		t.Fatalf("wrong-parent error = %v", err)
	}
	bogus := strings.Repeat("1", 40)
	if _, err := store.Publish(ctx, "drift", "2", fx.head, bogus, fx.head, fx.parentEnv); err == nil {
		t.Fatalf("unknown-candidate publish must fail")
	}
	mustContain(t, store.CheckCheckout(ctx, reviewPath, foreignParent, fx.parentEnv), "HEAD")
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("wrong-identity handoff moved the approved tip to %q", tip)
	}
	if got := strings.TrimSpace(sh(t, reviewPath, "rev-parse", "HEAD")); got != candidate {
		t.Fatalf("suspect review checkout was not preserved")
	}
	assertSourceUnchanged(t, fx.src, before)
}

// Finding 1: a registered path alone is not ownership. Replacing a review
// checkout with an independent clone must fail every inspection, and the
// foreign clone must be preserved, never moved.
func TestForeignCloneRejected(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	reviewPath, err := store.EnsureReview(ctx, "alpha", "", fx.head, fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureReview failed: %v", err)
	}
	if err := os.RemoveAll(reviewPath); err != nil {
		t.Fatal(err)
	}
	// Independent clone: same HEAD commit, but no metadata link to the store.
	sh(t, t.TempDir(), "clone", "-q", fx.src, reviewPath)
	if got := strings.TrimSpace(sh(t, reviewPath, "rev-parse", "HEAD")); got != fx.head {
		t.Fatalf("clone HEAD = %q, want %q", got, fx.head)
	}
	mustContain(t, store.CheckCheckout(ctx, reviewPath, fx.head, fx.parentEnv), "owned")
	if _, err := store.EnsureReview(ctx, "alpha", "", fx.head, fx.parentEnv); err == nil {
		t.Fatalf("EnsureReview moved a foreign clone")
	} else if !strings.Contains(strings.ToLower(err.Error()), "owned") {
		t.Fatalf("EnsureReview error = %v, want ownership refusal", err)
	}
	// The foreign clone is preserved untouched.
	if fi, err := os.Lstat(filepath.Join(reviewPath, ".git")); err != nil || !fi.IsDir() {
		t.Fatalf("foreign clone was modified: %v", err)
	}
	if got := strings.TrimSpace(sh(t, reviewPath, "rev-parse", "HEAD")); got != fx.head {
		t.Fatalf("foreign clone HEAD moved to %q", got)
	}
}

// Finding 2: index flags must not bypass checkout verification, and a
// flagged developer index must not seal.
func TestAssumeUnchangedRejected(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	reviewPath, err := store.EnsureReview(ctx, "alpha", "", fx.head, fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureReview failed: %v", err)
	}
	// Hide a tracked modification behind assume-unchanged: diff-based
	// inspection sees nothing.
	sh(t, reviewPath, "update-index", "--assume-unchanged", "f.txt")
	writeFile(t, filepath.Join(reviewPath, "f.txt"), "hello\nsneaky\n")
	if got := sh(t, reviewPath, "diff", "--name-only"); got != "" {
		t.Fatalf("fixture setup leaked: diff = %q", got)
	}
	mustContain(t, store.CheckCheckout(ctx, reviewPath, fx.head, fx.parentEnv), "hides tracked content")
	if b, err := os.ReadFile(filepath.Join(reviewPath, "f.txt")); err != nil || string(b) != "hello\nsneaky\n" {
		t.Fatalf("suspect content was not preserved: %q %v", b, err)
	}
	sh(t, reviewPath, "update-index", "--no-assume-unchanged", "f.txt")
	writeFile(t, filepath.Join(reviewPath, "f.txt"), "hello\n")
	// Skip-worktree is the same bypass through a different flag.
	sh(t, reviewPath, "update-index", "--skip-worktree", "f.txt")
	writeFile(t, filepath.Join(reviewPath, "f.txt"), "hello\nsneaky\n")
	mustContain(t, store.CheckCheckout(ctx, reviewPath, fx.head, fx.parentEnv), "hides tracked content")
	sh(t, reviewPath, "update-index", "--no-skip-worktree", "f.txt")
	writeFile(t, filepath.Join(reviewPath, "f.txt"), "hello\n")
	// A flagged developer index must not seal either.
	sh(t, devPath, "update-index", "--assume-unchanged", "f.txt")
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev\n")
	_, _, err = store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	mustContain(t, err, "hides tracked content")
	sh(t, devPath, "update-index", "--no-assume-unchanged", "f.txt")
	if _, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv); err != nil {
		t.Fatalf("ordinary edits must seal after flags are cleared: %v", err)
	}
}

// Finding 2: an absolute symlink into the developer worktree would let
// verification and review observe mutable ignored files through the
// candidate. Sealing must reject every absolute symlink.
func TestAbsoluteSymlinkRejected(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "ignored-dir", "note.ignored"), "mutable\n")
	target, err := canonicalize(filepath.Join(devPath, "ignored-dir", "note.ignored"))
	if err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(devPath, "abs-link")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	_, _, err = store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	mustContain(t, err, "symlink")
	if _, lerr := os.Lstat(link); lerr != nil {
		t.Fatalf("symlink was not preserved: %v", lerr)
	}
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("rejected seal moved the approved tip to %q", tip)
	}
}

// Finding 3: a gitlink staged only in the developer index (with no
// worktree directory) must still fail sealing.
func TestIndexOnlyGitlinkRejected(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	blob := strings.TrimSpace(sh(t, fx.src, "rev-parse", "HEAD:f.txt"))
	sh(t, devPath, "update-index", "--add", "--cacheinfo", "160000", blob, "phantom")
	_, _, err = store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	mustContain(t, err, "gitlink")
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("rejected seal moved the approved tip to %q", tip)
	}
}

// Finding 3: dotenv variants and the local MVP-02 configuration file are
// private paths at any depth.
func TestPrivatePathVariantsRejected(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	for _, tc := range []struct{ task, path string }{
		{"dotenv", ".env.production"},
		{"dotenv", "sub/.env"},
		{"dotenv", "sub/.env.local"},
		{"config", "doit.local.json"},
		{"config", "sub/doit.local.json"},
	} {
		devPath, _, err := store.PrepareDev(ctx, tc.task, fx.parentEnv)
		if err != nil {
			t.Fatalf("PrepareDev %s failed: %v", tc.task, err)
		}
		writeFile(t, filepath.Join(devPath, tc.path), "SECRET=x\n")
		_, _, err = store.Seal(ctx, tc.task, "1", "feat: implement alpha", fx.parentEnv)
		mustContain(t, err, "private")
		if _, lerr := os.Lstat(filepath.Join(devPath, tc.path)); lerr != nil {
			t.Fatalf("private path was not preserved: %v", lerr)
		}
		if err := os.RemoveAll(filepath.Join(devPath, strings.Split(tc.path, "/")[0])); err != nil {
			t.Fatal(err)
		}
	}
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("rejected seals moved the approved tip to %q", tip)
	}
}

// Finding 3: an inconclusive nested-repository scan fails closed instead
// of treating unchecked content as clean.
func TestIncompleteNestedScanRejected(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	// More top-level entries than the scan bound, with a nested repository
	// past the bound and ignored so `git add` would otherwise skip it.
	const dirs = 5000
	for i := 0; i < dirs; i++ {
		if err := os.MkdirAll(filepath.Join(devPath, "big", "d"+strconv.Itoa(i)), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	nested := filepath.Join(devPath, "big", "zzz-repo")
	if err := os.MkdirAll(nested, 0o755); err != nil {
		t.Fatal(err)
	}
	sh(t, nested, "init", "-q")
	writeFile(t, filepath.Join(devPath, ".gitignore"), "*.ignored\nbig/\n")
	_, _, err = store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	mustContain(t, err, "cannot verify")
	if _, lerr := os.Lstat(filepath.Join(nested, ".git")); lerr != nil {
		t.Fatalf("unchecked content was not preserved: %v", lerr)
	}
}

// Finding 3: truncated safety-check output fails closed instead of
// silently skipping unchecked content.
func TestTruncationFailsClosed(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	store.maxOutput = 1024
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	for i := 0; i < 100; i++ {
		writeFile(t, filepath.Join(devPath, "filler", strings.Repeat("x", 8)+string(rune('a'+i%26))+string(rune('a'+(i/26)%26))+string(rune('0'+(i/676)%10))+".txt"), "filler\n")
	}
	_, _, err = store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	mustContain(t, err, "truncated")
}

// Finding 4: an unanchored commit with the correct parent must not advance
// the approved tip.
func TestUnanchoredPublishRejected(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	tree := strings.TrimSpace(sh(t, store.storePath, "rev-parse", candidate+"^{tree}"))
	crafted := strings.TrimSpace(sh(t, store.storePath, "-c", "user.email=t@t.t", "-c", "user.name=t", "commit-tree", tree, "-p", candidate, "-m", "feat: unanchored"))
	_, err = store.Publish(ctx, "alpha", "1", candidate, crafted, candidate, fx.parentEnv)
	mustContain(t, err, "sealed attempt")
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("unanchored publish moved the approved tip to %q", tip)
	}
}

// Finding 4: a symbolic approved ref must never relay publication onto the
// pinned base ref.
func TestSymbolicApprovedRejected(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	sh(t, store.storePath, "symbolic-ref", ApprovedRef, BaseRef)
	_, err = store.Publish(ctx, "alpha", "1", fx.head, candidate, fx.head, fx.parentEnv)
	mustContain(t, err, "direct")
	if got := strings.TrimSpace(sh(t, store.storePath, "rev-parse", "--verify", BaseRef)); got != fx.head {
		t.Fatalf("pinned base ref moved to %q", got)
	}
	if got := strings.TrimSpace(sh(t, store.storePath, "symbolic-ref", "-q", ApprovedRef)); got != BaseRef {
		t.Fatalf("approved ref was rewritten to %q", got)
	}
}

// Finding 5: an operational failure during the second-parent probe must
// abort publication instead of reading as a single parent, and the shared
// runner fence must bar every later operation.
func TestPublishAbortsOnUncertainCleanup(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	// Fake git: the second-parent probe exits nonzero with a live
	// same-group descendant, so cleanup is uncertain. Everything else
	// delegates to the real binary.
	pidFile := filepath.Join(t.TempDir(), "sleeper.pid")
	wrapper := "#!/bin/sh\nfor a in \"$@\"; do\n  case \"$a\" in\n  *\"^2\") ( exec sleep 30 >/dev/null 2>&1 ) &\n    echo $! > \"" + pidFile + "\"\n    exit 1;;\n  esac\ndone\nexec \"" + fx.git + "\" \"$@\"\n"
	wrapperPath := filepath.Join(t.TempDir(), "git-fake")
	if err := os.WriteFile(wrapperPath, []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	store.gitExe = wrapperPath
	_, err = store.Publish(ctx, "alpha", "1", fx.head, candidate, fx.head, fx.parentEnv)
	mustContain(t, err, "uncertain cleanup")
	store.gitExe = fx.git
	if tip, terr := store.ApprovedTip(ctx, fx.parentEnv); terr == nil || tip != "" {
		t.Fatalf("fenced runner allowed a later operation: tip=%q err=%v", tip, terr)
	} else if !errors.Is(terr, process.ErrFenced) {
		t.Fatalf("fence error = %v, want ErrFenced", terr)
	}
	raw, err := os.ReadFile(pidFile)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || pid <= 0 {
		t.Fatalf("bad sleeper pid %q: %v", raw, err)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err != nil {
			break
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Finding 6: user and system Git configuration must not change doit-owned
// behavior, while the private repository configuration still applies.
func TestUserConfigIsolation(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	badHome := t.TempDir()
	excludes := filepath.Join(badHome, "excludes")
	writeFile(t, excludes, "*.work\n")
	writeFile(t, filepath.Join(badHome, ".gitconfig"), "[core]\n\texcludesFile = "+excludes+"\n")
	env := append([]string{}, fx.parentEnv...)
	replaced := false
	for i, kv := range env {
		if strings.HasPrefix(kv, "HOME=") {
			env[i] = "HOME=" + badHome
			replaced = true
		}
	}
	if !replaced {
		env = append(env, "HOME="+badHome)
	}
	// The only change is excluded by user configuration: sealing must
	// still snapshot it as a change candidate.
	writeFile(t, filepath.Join(devPath, "x.work"), "work\n")
	candidate, noChange, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", env)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	if noChange || candidate == fx.head {
		t.Fatalf("user excludesFile omitted new work: noChange=%v", noChange)
	}
	verifyPath, err := store.EnsureVerify(ctx, "alpha", candidate, "1", fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureVerify failed: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(verifyPath, "x.work")); err != nil || string(b) != "work\n" {
		t.Fatalf("excluded work missing from candidate: %q %v", b, err)
	}
	// The private repository configuration still applies to doit-owned
	// commands run under the hostile HOME.
	if out, err := store.git(ctx, store.storePath, env, nil, "config", "core.hooksPath"); err != nil || strings.TrimSpace(string(out)) != "/dev/null" {
		t.Fatalf("private repository configuration lost: %q %v", out, err)
	}
}

// Finding 7: source paths with URL metacharacters must survive the local
// transport exactly.
func TestEncodedSourcePath(t *testing.T) {
	ctx := context.Background()
	src := filepath.Join(t.TempDir(), "literal%20source")
	fx := setupFixtureAt(t, src)
	if !strings.Contains(fx.src, "literal%20source") {
		t.Fatalf("fixture path missing encoding probe: %q", fx.src)
	}
	before := snapSource(t, fx.src)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed for encoded source path: %v", err)
	}
	if tip, err := store.ApprovedTip(ctx, fx.parentEnv); err != nil || tip != fx.head {
		t.Fatalf("approved tip = %q, %v; want %q", tip, err, fx.head)
	}
	assertSourceUnchanged(t, fx.src, before)
}

// Finding 1: a symbolic attempt ref must never relay an anchor write to
// another ref. Seal must refuse to anchor through it, and Publish must
// refuse to read through one planted after sealing.
func TestSymbolicAttemptRefRejected(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev\n")
	attemptRef := CandidateRef("alpha", "1")
	sh(t, store.storePath, "symbolic-ref", attemptRef, ApprovedRef)
	_, _, err = store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	mustContain(t, err, "direct")
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("anchoring through a symbolic ref moved the approved tip to %q", tip)
	}
	if err := os.Remove(filepath.Join(store.storePath, attemptRef)); err != nil {
		t.Fatal(err)
	}
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed after removing the symbolic ref: %v", err)
	}
	if err := os.Remove(filepath.Join(store.storePath, attemptRef)); err != nil {
		t.Fatal(err)
	}
	sh(t, store.storePath, "symbolic-ref", attemptRef, ApprovedRef)
	_, err = store.Publish(ctx, "alpha", "1", fx.head, candidate, fx.head, fx.parentEnv)
	mustContain(t, err, "direct")
	if got := strings.TrimSpace(sh(t, store.storePath, "rev-parse", "--verify", BaseRef)); got != fx.head {
		t.Fatalf("pinned base ref moved to %q", got)
	}
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("publish through a symbolic ref moved the approved tip to %q", tip)
	}
}

// Finding 2: task destinations must stay outside the source checkout even
// when the source itself lives under the run directory.
func TestDestinationInsideSourceRejected(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	runDir := filepath.Join(base, "run")
	fx := setupFixtureAt(t, filepath.Join(runDir, "tasks"))
	before := snapSource(t, fx.src)
	store, err := InitStore(ctx, fx.res, runDir, fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	_, _, err = store.PrepareDev(ctx, "alpha", fx.parentEnv)
	mustContain(t, err, "source checkout")
	if _, err := os.Lstat(store.DevPath("alpha")); !os.IsNotExist(err) {
		t.Fatalf("worktree destination was created inside the source checkout")
	}
	assertSourceUnchanged(t, fx.src, before)
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("approved tip moved to %q", tip)
	}
}

// Finding 3: EnsureReview verifies the expected previous HEAD and refuses
// transitions that would overwrite ignored local state.
func TestReviewTransitionGuards(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	reviewPath, err := store.EnsureReview(ctx, "alpha", "", fx.head, fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureReview failed: %v", err)
	}
	// An unexpected previous HEAD refuses the move, even onto the
	// currently checked-out commit.
	if _, err := store.EnsureReview(ctx, "alpha", candidate, fx.head, fx.parentEnv); err == nil {
		t.Fatalf("EnsureReview accepted an unexpected previous HEAD")
	} else {
		mustContain(t, err, "unexpected")
	}
	if got := strings.TrimSpace(sh(t, reviewPath, "rev-parse", "HEAD")); got != fx.head {
		t.Fatalf("refused transition moved the review checkout to %q", got)
	}
	// A noncolliding ignored file stays local to the review checkout.
	writeFile(t, filepath.Join(reviewPath, "notes.ignored"), "local\n")
	moved, err := store.EnsureReview(ctx, "alpha", fx.head, candidate, fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureReview move failed: %v", err)
	}
	if moved != reviewPath {
		t.Fatalf("review path moved: %q", moved)
	}
	if got := strings.TrimSpace(sh(t, reviewPath, "rev-parse", "HEAD")); got != candidate {
		t.Fatalf("review HEAD = %q, want %q", got, candidate)
	}
	if b, err := os.ReadFile(filepath.Join(reviewPath, "notes.ignored")); err != nil || string(b) != "local\n" {
		t.Fatalf("noncolliding ignored file did not survive the transition: %q %v", b, err)
	}
	verifyPath, err := store.EnsureVerify(ctx, "alpha", candidate, "1", fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(verifyPath, "notes.ignored")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("ignored review file leaked into verification: %v", err)
	}
}

func TestReviewTransitionIgnoredCollisions(t *testing.T) {
	for _, tc := range []struct{ name, incoming, ignored string }{
		{"file over directory", "sub/clash", "sub/clash/local.txt"},
		{"directory over file", "sub/clash/tracked.txt", "sub/clash"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			fx := setupFixture(t)
			store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
			if err != nil {
				t.Fatal(err)
			}
			devPath, parent, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(devPath, tc.incoming), "tracked\n")
			candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
			if err != nil {
				t.Fatal(err)
			}
			reviewPath, err := store.EnsureReview(ctx, "alpha", "", parent, fx.parentEnv)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(reviewPath, "sub", ".gitignore"), "clash\n.gitignore\n")
			ignoredPath := filepath.Join(reviewPath, tc.ignored)
			writeFile(t, ignoredPath, "local\n")
			indexBefore := devIndexHash(t, reviewPath)

			_, err = store.EnsureReview(ctx, "alpha", parent, candidate, fx.parentEnv)
			mustContain(t, err, "transition refused")
			if got := strings.TrimSpace(sh(t, reviewPath, "rev-parse", "HEAD")); got != parent {
				t.Fatalf("refused transition moved the review checkout to %q", got)
			}
			if got := devIndexHash(t, reviewPath); got != indexBefore {
				t.Fatal("refused transition rewrote the review index")
			}
			if b, err := os.ReadFile(ignoredPath); err != nil || string(b) != "local\n" {
				t.Fatalf("ignored local state was not preserved: %q %v", b, err)
			}
		})
	}
}

// Finding 4: symlink containment uses resolved paths, so an ignored
// intermediate symlink cannot smuggle the target outside the worktree,
// even when parent-directory components make the raw target look local.
func TestResolvedSymlinkEscapeRejected(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	// A legitimate relative symlink inside the worktree seals normally.
	writeFile(t, filepath.Join(devPath, "sub", "file.txt"), "data\n")
	if err := os.Symlink(filepath.Join("sub", "file.txt"), filepath.Join(devPath, "ok-link")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv); err != nil {
		t.Fatalf("legitimate symlink must seal: %v", err)
	}
	if err := os.Remove(filepath.Join(devPath, "ok-link")); err != nil {
		t.Fatal(err)
	}
	outside := t.TempDir()
	// Ignored intermediate: never staged itself, but resolved on disk.
	if err := os.Symlink(outside, filepath.Join(devPath, "deep.ignored")); err != nil {
		t.Fatal(err)
	}
	// Lexically inside after cleaning ("deep.ignored/../victim.txt"
	// collapses to "victim.txt"), actually outside once the intermediate
	// symlink resolves first. The victim stays absent to prove the check
	// does not depend on the target existing. Note: the target is built
	// with raw concatenation because filepath.Join would collapse the
	// parent-directory component before the filesystem ever sees it.
	if err := os.Symlink("deep.ignored/../victim.txt", filepath.Join(devPath, "l")); err != nil {
		t.Fatal(err)
	}
	_, _, err = store.Seal(ctx, "alpha", "2", "feat: implement alpha", fx.parentEnv)
	mustContain(t, err, "escapes the worktree")
	if _, lerr := os.Lstat(filepath.Join(devPath, "l")); lerr != nil {
		t.Fatalf("symlink was not preserved: %v", lerr)
	}
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("rejected seal moved the approved tip to %q", tip)
	}
}

// Finding 5: a source that became shallow or partial after validation is
// rejected before fetching.
func TestPartialSourceRejected(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	sh(t, fx.src, "config", "extensions.partialClone", "true")
	if _, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv); err == nil {
		t.Fatalf("InitStore accepted a partial source")
	} else {
		mustContain(t, err, "partial")
	}
	fx = setupFixture(t)
	sh(t, fx.src, "config", "remote.mypromisor.url", "file:///nonexistent-promisor")
	sh(t, fx.src, "config", "remote.mypromisor.promisor", "true")
	if _, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv); err == nil {
		t.Fatalf("InitStore accepted a promisor source")
	} else {
		mustContain(t, err, "partial")
	}
}

// Finding 6: example templates stay permitted while real `.env` files
// are rejected.
func TestEnvExamplePermitted(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, ".env.example"), "TEMPLATE=1\n")
	writeFile(t, filepath.Join(devPath, ".env.production.example"), "TEMPLATE=1\n")
	candidate, noChange, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal rejected example templates: %v", err)
	}
	if noChange {
		t.Fatalf("example templates must enter the candidate")
	}
	verifyPath, err := store.EnsureVerify(ctx, "alpha", candidate, "1", fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureVerify failed: %v", err)
	}
	for _, name := range []string{".env.example", ".env.production.example"} {
		if b, err := os.ReadFile(filepath.Join(verifyPath, name)); err != nil || string(b) != "TEMPLATE=1\n" {
			t.Fatalf("template %s missing from candidate: %q %v", name, b, err)
		}
	}
}

// Finding 7: a timed-out Git subprocess aborts instead of reading as a
// legitimate negative result.
func TestTimeoutNotNegative(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	wrapper := "#!/bin/sh\nfor a in \"$@\"; do\n  case \"$a\" in\n  *\"^2\") sleep 30;;\n  esac\ndone\nexec \"" + fx.git + "\" \"$@\"\n"
	wrapperPath := filepath.Join(t.TempDir(), "git-fake")
	if err := os.WriteFile(wrapperPath, []byte(wrapper), 0o755); err != nil {
		t.Fatal(err)
	}
	store.gitExe = wrapperPath
	timeout, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_, err = store.Publish(timeout, "alpha", "1", fx.head, candidate, fx.head, fx.parentEnv)
	mustContain(t, err, "timed out")
	store.gitExe = fx.git
	if tip, terr := store.ApprovedTip(ctx, fx.parentEnv); terr != nil || tip != fx.head {
		t.Fatalf("timed-out publish moved the approved tip: %q %v", tip, terr)
	}
}

// Finding 1: the anchor write itself must not dereference. Even if a
// symbolic attempt ref appears between the directness check and the write,
// --no-deref lands the value on the attempt ref instead of following it.
func TestNoDerefAnchorGuarantee(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	// Replace the anchored ref with a symbolic one pointing at approved,
	// then write through the same native primitive Seal uses.
	attemptRef := CandidateRef("alpha", "1")
	if err := os.Remove(filepath.Join(store.storePath, attemptRef)); err != nil {
		t.Fatal(err)
	}
	sh(t, store.storePath, "symbolic-ref", attemptRef, ApprovedRef)
	if _, err := store.git(ctx, store.storePath, fx.parentEnv, nil, "update-ref", "--no-deref", attemptRef, candidate); err != nil {
		t.Fatalf("no-deref anchor write failed: %v", err)
	}
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("anchor write moved the approved tip to %q", tip)
	}
	if out, err := store.git(ctx, store.storePath, fx.parentEnv, nil, "rev-parse", "--verify", attemptRef); err != nil || strings.TrimSpace(string(out)) != candidate {
		t.Fatalf("attempt ref was not updated in place: %q %v", out, err)
	}
	if _, ok, err := store.gitProbe(ctx, store.storePath, fx.parentEnv, nil, "symbolic-ref", "-q", attemptRef); err != nil || ok {
		t.Fatalf("attempt ref is still symbolic: ok=%v err=%v", ok, err)
	}
}

// Finding 2: run-directory containment uses filesystem identity, so a
// differently spelled path to the same directory cannot evade it. The
// case-variant check runs only where the filesystem folds case.
func TestRunDirIdentityContainment(t *testing.T) {
	ctx := context.Background()
	if caseInsensitive(t.TempDir()) {
		base := t.TempDir()
		fx := setupFixtureAt(t, filepath.Join(base, "AA"))
		if _, err := InitStore(ctx, fx.res, filepath.Join(base, "aa", "run"), fx.parentEnv); err == nil {
			t.Fatalf("InitStore accepted a case-variant of the source checkout")
		} else {
			mustContain(t, err, "outside the source checkout")
		}
	} else {
		t.Log("filesystem is case-sensitive; case-folding check skipped")
	}
	// Identity holds across symlink spellings on every filesystem: the
	// same directory reached through a symlink is still the same place.
	base := t.TempDir()
	real := filepath.Join(base, "real")
	if err := os.MkdirAll(filepath.Join(real, "run"), 0o755); err != nil {
		t.Fatal(err)
	}
	fx := setupFixtureAt(t, filepath.Join(real, "src"))
	link := filepath.Join(base, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if _, err := InitStore(ctx, fx.res, filepath.Join(link, "run", "..", "run"), fx.parentEnv); err != nil {
		t.Fatalf("InitStore rejected a legitimate run directory: %v", err)
	}
	if _, err := InitStore(ctx, fx.res, filepath.Join(link, "src", "run"), fx.parentEnv); err == nil {
		t.Fatalf("InitStore accepted a run directory inside the source checkout")
	} else {
		mustContain(t, err, "outside the source checkout")
	}
}

// caseInsensitive reports whether dir lives on a case-folding filesystem.
func caseInsensitive(dir string) bool {
	probe := filepath.Join(dir, "CaSePrObE")
	if err := os.WriteFile(probe, []byte("x"), 0o644); err != nil {
		return false
	}
	defer os.Remove(probe)
	_, err := os.Stat(filepath.Join(dir, "caseprobe"))
	return err == nil
}

// Item 1: every derived destination stays beneath the anchored run
// directory and outside the source checkout. Symlinks in derived
// components (including dangling ones) are refused before anything is
// created, and preserved source state and worktree registrations prove
// that refusal precedes mutation.
func TestDestinationPreflight(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	runDir := filepath.Join(base, "run")
	srcSub := filepath.Join(base, "src", "sub")
	if err := os.MkdirAll(srcSub, 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(srcSub, "keep.txt"), "keep\n")
	fx := setupFixtureAt(t, filepath.Join(base, "src"))
	before := snapSource(t, fx.src)
	registrations := func() string {
		return sh(t, filepath.Join(runDir, "git"), "worktree", "list", "--porcelain")
	}

	// run/tasks points into a subdirectory of the dirty source.
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(srcSub, filepath.Join(runDir, "tasks")); err != nil {
		t.Fatal(err)
	}
	store, err := InitStore(ctx, fx.res, runDir, fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	regBefore := registrations()
	operations := []struct {
		name string
		run  func() error
	}{
		{"PrepareDev", func() error { _, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv); return err }},
		{"EnsureVerify", func() error { _, err := store.EnsureVerify(ctx, "alpha", fx.head, "1", fx.parentEnv); return err }},
		{"EnsureReview", func() error { _, err := store.EnsureReview(ctx, "alpha", "", fx.head, fx.parentEnv); return err }},
	}
	outside := t.TempDir()
	dangling := filepath.Join(base, "no-such-dir")
	tasks := filepath.Join(runDir, "tasks")
	for _, tc := range []struct{ name, target, absent string }{
		{"inside source", srcSub, filepath.Join(srcSub, "alpha")},
		{"outside run", outside, filepath.Join(outside, "alpha")},
		{"dangling", dangling, dangling},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.Remove(tasks); err != nil {
				t.Fatal(err)
			}
			if err := os.Symlink(tc.target, tasks); err != nil {
				t.Fatal(err)
			}
			for _, op := range operations {
				t.Run(op.name, func(t *testing.T) {
					mustContain(t, op.run(), "symlink")
					if got := registrations(); got != regBefore {
						t.Fatalf("worktree registrations changed: %q", got)
					}
					if _, err := os.Lstat(tc.absent); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("refused destination was created at %q: %v", tc.absent, err)
					}
					assertSourceUnchanged(t, fx.src, before)
				})
			}
		})
	}

	// A symlink at the final checkout path is refused, not followed.
	if err := os.Remove(filepath.Join(runDir, "tasks")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(runDir, "tasks", "alpha"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(runDir, "tasks", "alpha", "dev")); err != nil {
		t.Fatal(err)
	}
	if _, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv); err == nil {
		t.Fatalf("PrepareDev followed a final-path symlink")
	} else {
		mustContain(t, err, "symlink")
	}

	// An existing owned checkout reached through a substituted ancestor
	// is refused before any ownership inspection.
	if err := os.Remove(filepath.Join(runDir, "tasks", "alpha", "dev")); err != nil {
		t.Fatal(err)
	}
	reviewPath, err := store.EnsureReview(ctx, "review", "", fx.head, fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureReview failed: %v", err)
	}
	if err := os.Rename(filepath.Join(runDir, "tasks", "review"), filepath.Join(runDir, "tasks", "review-real")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(runDir, "tasks", "review-real"), filepath.Join(runDir, "tasks", "review")); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckCheckout(ctx, reviewPath, fx.head, fx.parentEnv); err == nil {
		t.Fatalf("CheckCheckout accepted a substituted ancestor")
	} else {
		mustContain(t, err, "symlink")
	}
	if err := os.Remove(filepath.Join(runDir, "tasks", "review")); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(filepath.Join(runDir, "tasks", "review-real"), filepath.Join(runDir, "tasks", "review")); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckCheckout(ctx, reviewPath, fx.head, fx.parentEnv); err != nil {
		t.Fatalf("restored checkout must pass: %v", err)
	}
	assertSourceUnchanged(t, fx.src, before)
}

// A caller-supplied run path may use a symlink spelling of a valid
// location, and ordinary missing tails keep working.
func TestRunDirAlias(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	realRun := filepath.Join(base, "real", "run")
	alias := filepath.Join(base, "alias")
	if err := os.MkdirAll(realRun, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(base, "real"), alias); err != nil {
		t.Fatal(err)
	}
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(alias, "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore rejected a symlinked run spelling: %v", err)
	}
	resolvedRun, err := filepath.EvalSymlinks(filepath.Join(base, "real", "run"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(store.DevPath("alpha"), resolvedRun) {
		t.Fatalf("run directory was not anchored at the resolved location: %q", store.DevPath("alpha"))
	}
	if _, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv); err != nil {
		t.Fatalf("PrepareDev failed under a symlinked run spelling: %v", err)
	}
}

// Case aliases of the source refuse on case-insensitive filesystems and
// keep working where spellings name distinct directories.
func TestRunDirCaseAlias(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	fx := setupFixtureAt(t, filepath.Join(base, "AA"))
	if !caseInsensitive(t.TempDir()) {
		t.Log("filesystem is case-sensitive; alias is a distinct directory")
		if _, err := InitStore(ctx, fx.res, filepath.Join(base, "aa", "run"), fx.parentEnv); err != nil {
			t.Fatalf("InitStore rejected a distinct run directory: %v", err)
		}
		return
	}
	if _, err := InitStore(ctx, fx.res, filepath.Join(base, "aa", "run"), fx.parentEnv); err == nil {
		t.Fatalf("InitStore accepted a case-aliased run directory inside the source")
	} else {
		mustContain(t, err, "outside the source checkout")
	}
}

// Item 2: a case-only collision between ignored review content and the
// incoming candidate is refused on case-insensitive filesystems.
func TestReviewCaseCollision(t *testing.T) {
	if !caseInsensitive(t.TempDir()) {
		t.Skip("filesystem is case-sensitive")
	}
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	if err := os.MkdirAll(filepath.Join(devPath, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(devPath, "sub", "keep.txt"), "tracked\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	reviewPath, err := store.EnsureReview(ctx, "alpha", "", fx.head, fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureReview failed: %v", err)
	}
	writeFile(t, filepath.Join(reviewPath, "sub", ".gitignore"), "KEEP.txt\n.gitignore\n")
	writeFile(t, filepath.Join(reviewPath, "sub", "KEEP.txt"), "local\n")
	indexBefore := devIndexHash(t, reviewPath)
	if _, err := store.EnsureReview(ctx, "alpha", fx.head, candidate, fx.parentEnv); err == nil {
		t.Fatalf("EnsureReview overwrote a case-colliding ignored file")
	} else {
		mustContain(t, err, "transition refused")
	}
	if b, err := os.ReadFile(filepath.Join(reviewPath, "sub", "KEEP.txt")); err != nil || string(b) != "local\n" {
		t.Fatalf("ignored content was not preserved: %q %v", b, err)
	}
	if got := strings.TrimSpace(sh(t, reviewPath, "rev-parse", "HEAD")); got != fx.head {
		t.Fatalf("refused transition moved the review checkout to %q", got)
	}
	if got := devIndexHash(t, reviewPath); got != indexBefore {
		t.Fatalf("refused transition rewrote the review index")
	}
}

// Item 3: a force-staged ignored addition enters the candidate with the
// current worktree bytes and mode, while an untracked ignored sibling
// stays out and the developer index bytes are preserved.
func TestForceStagedIgnoredAddition(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	weird := "we\nird*.ignored"
	writeFile(t, filepath.Join(devPath, weird), "v1\n")
	sh(t, devPath, "add", "--force", "--", ":(literal)"+weird)
	writeFile(t, filepath.Join(devPath, weird), "v1\nv2\n")
	if err := os.Chmod(filepath.Join(devPath, weird), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(devPath, "sibling.ignored"), "sibling\n")
	indexBefore := devIndexHash(t, devPath)
	candidate, noChange, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	if noChange || candidate == fx.head {
		t.Fatalf("candidate with only the force-staged addition must be a change")
	}
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("sealing moved the approved tip to %q", tip)
	}
	if got := devIndexHash(t, devPath); got != indexBefore {
		t.Fatalf("sealing rewrote the developer index")
	}
	for _, tc := range []struct{ name, path string }{
		{"verify", ""},
		{"review", ""},
	} {
		_ = tc
	}
	verifyPath, err := store.EnsureVerify(ctx, "alpha", candidate, "1", fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureVerify failed: %v", err)
	}
	reviewPath, err := store.EnsureReview(ctx, "alpha", "", candidate, fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureReview failed: %v", err)
	}
	for _, p := range []string{verifyPath, reviewPath} {
		if got := strings.TrimSpace(sh(t, p, "rev-parse", "HEAD")); got != candidate {
			t.Fatalf("checkout HEAD = %q, want %q", got, candidate)
		}
		b, err := os.ReadFile(filepath.Join(p, weird))
		if err != nil || string(b) != "v1\nv2\n" {
			t.Fatalf("checkout candidate content = %q, %v", b, err)
		}
		if fi, err := os.Stat(filepath.Join(p, weird)); err != nil || fi.Mode().Perm()&0o111 == 0 {
			t.Fatalf("checkout lost the executable mode bit")
		}
		if _, err := os.Lstat(filepath.Join(p, "sibling.ignored")); !os.IsNotExist(err) {
			t.Fatalf("untracked ignored sibling entered the candidate")
		}
	}
	// Refusal also preserves the developer index bytes.
	writeFile(t, filepath.Join(devPath, ".env"), "SECRET=x\n")
	if _, _, err := store.Seal(ctx, "alpha", "2", "feat: implement alpha", fx.parentEnv); err == nil {
		t.Fatalf("Seal accepted a private path")
	}
	if got := devIndexHash(t, devPath); got != indexBefore {
		t.Fatalf("refusal rewrote the developer index")
	}
	if err := os.Remove(filepath.Join(devPath, ".env")); err != nil {
		t.Fatal(err)
	}
}

// Item 3: a force-staged path deleted from the worktree stays deleted,
// and one replaced by a directory with ignored descendants stays out.
func TestForceStagedDeletionAndReplacement(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "beta", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "gone.ignored"), "gone\n")
	sh(t, devPath, "add", "--force", "--", ":(literal)gone.ignored")
	if err := os.Remove(filepath.Join(devPath, "gone.ignored")); err != nil {
		t.Fatal(err)
	}
	candidate, noChange, err := store.Seal(ctx, "beta", "1", "feat: implement beta", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	if !noChange || candidate != fx.head {
		t.Fatalf("deleted staged path must stay deleted: noChange=%v candidate=%q", noChange, candidate)
	}
	verifyPath, err := store.EnsureVerify(ctx, "beta", candidate, "1", fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureVerify failed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(verifyPath, "gone.ignored")); !os.IsNotExist(err) {
		t.Fatalf("deleted path reappeared in the candidate")
	}

	devPath, _, err = store.PrepareDev(ctx, "gamma", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "swap.ignored"), "swap\n")
	sh(t, devPath, "add", "--force", "--", ":(literal)swap.ignored")
	if err := os.Remove(filepath.Join(devPath, "swap.ignored")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(devPath, "swap.ignored"), 0o755); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(devPath, "swap.ignored", "inner.ignored"), "inner\n")
	if _, noChange, err := store.Seal(ctx, "gamma", "1", "feat: implement gamma", fx.parentEnv); err != nil {
		t.Fatalf("Seal failed: %v", err)
	} else if !noChange {
		t.Fatalf("replaced path with only ignored descendants must not change the tree")
	}
	verifyPath, err = store.EnsureVerify(ctx, "gamma", fx.head, "1", fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureVerify failed: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(verifyPath, "swap.ignored")); !os.IsNotExist(err) {
		t.Fatalf("ignored descendants entered the candidate")
	}
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("approved tip moved to %q", tip)
	}
}

// txnWrapper builds a fake Git that delegates every invocation to the
// real binary except the update-ref --stdin transaction, where it runs
// plant (a shell fragment executed before delegating) or emulation
// (a shell fragment replacing the transaction, reading its script from
// stdin). $REAL, $STORE and $REFS placeholders expand in the fragment.
func txnWrapper(t *testing.T, realGit, storePath, mode, body string) string {
	t.Helper()
	script := "#!/bin/sh\n" +
		"REAL=" + realGit + "\n" +
		"STORE=" + storePath + "\n" +
		"is_txn=0\n" +
		"for a in \"$@\"; do case \"$a\" in --stdin) is_txn=1;; esac; done\n" +
		"if [ \"$is_txn\" = 1 ]; then\n" +
		body + "\n" +
		"fi\n" +
		"exec \"$REAL\" \"$@\"\n"
	path := filepath.Join(t.TempDir(), "git-txn-fake")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	_ = mode
	return path
}

// Item 4: a symbolic approved ref planted immediately before the
// transaction cannot redirect the update, whether its referent matches
// the expected tip or points elsewhere.
func TestPublishSymlinkSwapRefused(t *testing.T) {
	for _, tc := range []struct{ name, referent string }{
		{"expected-referent", BaseRef},
		{"unrelated-referent", "refs/doit/other"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			fx := setupFixture(t)
			store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
			if err != nil {
				t.Fatalf("InitStore failed: %v", err)
			}
			devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
			if err != nil {
				t.Fatalf("PrepareDev failed: %v", err)
			}
			writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev\n")
			candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
			if err != nil {
				t.Fatalf("Seal failed: %v", err)
			}
			if tc.referent != BaseRef {
				sh(t, store.storePath, "update-ref", tc.referent, fx.head)
			}
			plant := "\"$REAL\" -C \"$STORE\" symbolic-ref " + ApprovedRef + " " + tc.referent + " || exit 1"
			wrapper := txnWrapper(t, fx.git, store.storePath, tc.name, plant+"\nexec \"$REAL\" \"$@\"")
			store.gitExe = wrapper
			_, err = store.Publish(ctx, "alpha", "1", fx.head, candidate, fx.head, fx.parentEnv)
			if err == nil {
				t.Fatalf("Publish advanced through a swapped symbolic ref")
			}
			store.gitExe = fx.git
			if got := strings.TrimSpace(sh(t, store.storePath, "symbolic-ref", "--no-recurse", ApprovedRef)); got != tc.referent {
				t.Fatalf("symbolic approved ref target = %q, want %q", got, tc.referent)
			}
			if got := strings.TrimSpace(sh(t, store.storePath, "rev-parse", "--verify", tc.referent)); got != fx.head {
				t.Fatalf("symbolic ref target %q moved to %q, want %q", tc.referent, got, fx.head)
			}
			if got := strings.TrimSpace(sh(t, store.storePath, "rev-parse", "--verify", BaseRef)); got != fx.head {
				t.Fatalf("pinned base ref moved to %q", got)
			}
			if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip == candidate {
				t.Fatalf("approved tip advanced to the candidate")
			}
			if len(collectLocks(t, store.storePath)) != 0 {
				t.Fatalf("transaction left locks behind")
			}
		})
	}
}

func TestPublishRefDirectoryEscapeRefused(t *testing.T) {
	for _, timing := range []string{"before transaction", "during transaction launch"} {
		t.Run(timing, func(t *testing.T) {
			ctx := context.Background()
			fx := setupFixture(t)
			store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
			if err != nil {
				t.Fatal(err)
			}
			dev, parent, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
			if err != nil {
				t.Fatal(err)
			}
			writeFile(t, filepath.Join(dev, "f.txt"), "new content\n")
			candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: capture change", fx.parentEnv)
			if err != nil {
				t.Fatal(err)
			}

			// A regular source ref with the expected OID passes the
			// transaction's OID checks if its parent directory is followed.
			sh(t, fx.src, "update-ref", ApprovedRef, parent)
			sourceBefore := snapSource(t, fx.src)
			sourceRef := filepath.Join(fx.src, ".git", filepath.FromSlash(ApprovedRef))
			sourceRefBefore := hashFile(t, sourceRef)
			sourceHeads := filepath.Dir(sourceRef)
			privateHeads := filepath.Dir(filepath.Join(store.storePath, filepath.FromSlash(ApprovedRef)))
			savedHeads := privateHeads + "-saved"

			var body string
			if timing == "before transaction" {
				if err := os.Rename(privateHeads, savedHeads); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(sourceHeads, privateHeads); err != nil {
					t.Fatal(err)
				}
				// Preflight must refuse before launching update-ref.
				body = "echo 'unexpected transaction launch' >&2; exit 97"
			} else {
				// Install the symlink after preflight and let real Git
				// prepare, so the check under the locks must catch it.
				quotedHeads := "'" + strings.ReplaceAll(sourceHeads, "'", "'\\''") + "'"
				body = "mv \"$STORE/refs/heads\" \"$STORE/refs/heads-saved\" && " +
					"ln -s " + quotedHeads + " \"$STORE/refs/heads\" || exit 1"
			}
			store.gitExe = txnWrapper(t, fx.git, store.storePath, timing, body)
			_, err = store.Publish(ctx, "alpha", "1", parent, candidate, parent, fx.parentEnv)
			mustContain(t, err, "unsafe ref directory for "+ApprovedRef)
			mustContain(t, err, "symlink")
			if errors.Is(err, ErrPublicationUncertain) {
				t.Fatalf("refusal before commit reported an uncertain outcome: %v", err)
			}
			if got, err := os.Readlink(privateHeads); err != nil || got != sourceHeads {
				t.Fatalf("ref directory symlink = %q, %v, want %q", got, err, sourceHeads)
			}
			if got := hashFile(t, sourceRef); got != sourceRefBefore {
				t.Fatal("publication changed the source ref")
			}
			assertSourceUnchanged(t, fx.src, sourceBefore)
			if locks := collectLocks(t, sourceHeads); len(locks) != 0 {
				t.Fatalf("transaction left source ref locks behind: %v", locks)
			}
			if locks := collectLocks(t, store.storePath); len(locks) != 0 {
				t.Fatalf("transaction left private ref locks behind: %v", locks)
			}
		})
	}
}

// Item 4: an attempt ref changed before preparation aborts the
// transaction without moving the approved tip.
func TestPublishAttemptSwapRefused(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	foreign := strings.TrimSpace(sh(t, store.storePath, "-c", "user.email=t@t.t", "-c", "user.name=t", "commit-tree", fx.head+"^{tree}", "-m", "foreign"))
	wrapper := txnWrapper(t, fx.git, store.storePath, "attempt",
		"\"$REAL\" -C \"$STORE\" update-ref "+CandidateRef("alpha", "1")+" "+foreign+"\nexec \"$REAL\" \"$@\"")
	store.gitExe = wrapper
	_, err = store.Publish(ctx, "alpha", "1", fx.head, candidate, fx.head, fx.parentEnv)
	mustContain(t, err, "compare-and-swap")
	store.gitExe = fx.git
	if got := strings.TrimSpace(sh(t, store.storePath, "rev-parse", "--verify", CandidateRef("alpha", "1"))); got != foreign {
		t.Fatalf("attempt swap did not happen: %q", got)
	}
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("approved tip moved to %q", tip)
	}
}

// Item 4: a packed-refs store publishes successfully, and an ordinary
// publication moves only the approved ref.
func TestPublishPackedAndIsolated(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	sh(t, store.storePath, "pack-refs", "--all")
	if _, err := os.Lstat(filepath.Join(store.storePath, ApprovedRef)); !os.IsNotExist(err) {
		t.Fatalf("packed-refs fixture is not packed")
	}
	baseBefore, err := os.ReadFile(filepath.Join(store.storePath, filepath.FromSlash(BaseRef)))
	if err != nil {
		// Packed: base has no loose file; the transaction verifies it.
		baseBefore = nil
	}
	pub, err := store.Publish(ctx, "alpha", "1", fx.head, candidate, fx.head, fx.parentEnv)
	if err != nil {
		t.Fatalf("packed-ref Publish failed: %v", err)
	}
	if pub.NoChange || pub.Tip != candidate {
		t.Fatalf("publish result = %+v, want tip %q", pub, candidate)
	}
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != candidate {
		t.Fatalf("approved tip = %q, want %q", tip, candidate)
	}
	afterBase, err := os.ReadFile(filepath.Join(store.storePath, filepath.FromSlash(BaseRef)))
	if baseBefore == nil {
		if err == nil {
			t.Fatalf("packed base ref gained a loose file")
		}
	} else if err != nil || string(afterBase) != string(baseBefore) {
		t.Fatalf("publication rewrote the base ref")
	}
	if got := strings.TrimSpace(sh(t, store.storePath, "rev-parse", "--verify", CandidateRef("alpha", "1"))); got != candidate {
		t.Fatalf("attempt ref moved to %q", got)
	}
	if len(collectLocks(t, store.storePath)) != 0 {
		t.Fatalf("transaction left locks behind")
	}
}

func collectLocks(t *testing.T, root string) []string {
	t.Helper()
	var locks []string
	_ = filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() && strings.HasSuffix(d.Name(), ".lock") {
			locks = append(locks, p)
		}
		return nil
	})
	return locks
}

// Item 4: cancelling before commit aborts the transaction, moves nothing
// and leaves no locks behind. The fake child sleeps past the context
// deadline instead of acknowledging prepare.
func TestPublishCancellation(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	wrapper := txnWrapper(t, fx.git, store.storePath, "sleep",
		"while IFS= read -r line; do case \"$line\" in prepare) sleep 30;; esac; done\nexit 0")
	store.gitExe = wrapper
	timeout, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, err = store.Publish(timeout, "alpha", "1", fx.head, candidate, fx.head, fx.parentEnv)
	if err == nil {
		t.Fatalf("cancelled Publish succeeded")
	}
	if !strings.Contains(err.Error(), "timed out") && !strings.Contains(err.Error(), "cancelled") {
		t.Fatalf("cancellation reported as success path: %v", err)
	}
	if errors.Is(err, ErrPublicationUncertain) {
		t.Fatalf("cancellation before commit reported uncertain publication: %v", err)
	}
	store.gitExe = fx.git
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("cancelled publish moved the approved tip to %q", tip)
	}
	if len(collectLocks(t, store.storePath)) != 0 {
		t.Fatalf("cancelled transaction left locks behind")
	}
	if _, err := store.ApprovedTip(ctx, fx.parentEnv); err != nil {
		t.Fatalf("store unusable after cancellation: %v", err)
	}
}

// Item 4: the prepare acknowledgement split across output chunks is still
// recognized, and the commit acknowledgement completes the transaction.
func TestPublishSplitAck(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	emulate := "while IFS= read -r line; do\n" +
		"case \"$line\" in\n" +
		"start) printf 'start: ok\\n';;\n" +
		"prepare) printf 'prepare'; sleep 0.5; printf ': ok\\n';;\n" +
		"commit) printf 'commit: ok\\n'; exit 0;;\n" +
		"abort) printf 'abort: ok\\n'; exit 0;;\n" +
		"esac\ndone\nexit 0"
	wrapper := txnWrapper(t, fx.git, store.storePath, "split", emulate)
	store.gitExe = wrapper
	pub, err := store.Publish(ctx, "alpha", "1", fx.head, candidate, fx.head, fx.parentEnv)
	if err != nil {
		t.Fatalf("split-ack Publish failed: %v", err)
	}
	if pub.NoChange || pub.Tip != candidate {
		t.Fatalf("publish result = %+v, want tip %q", pub, candidate)
	}
}

// Item 4: a no-change candidate checks the same identities and succeeds
// without a ref update or reflog append; a stale expected tip refuses
// and preserves the foreign tip.
func TestPublishNoChangeIdentities(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	if _, _, err := store.PrepareDev(ctx, "gamma", fx.parentEnv); err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	nc, noChange, err := store.Seal(ctx, "gamma", "1", "feat: gamma checkpoint", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	if !noChange || nc != fx.head {
		t.Fatalf("expected a no-change candidate, got %v %q", noChange, nc)
	}
	verifyPath, err := store.EnsureVerify(ctx, "gamma", nc, "1", fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureVerify failed: %v", err)
	}
	reviewPath, err := store.EnsureReview(ctx, "gamma", "", nc, fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureReview failed: %v", err)
	}
	approvedBefore, err := os.ReadFile(filepath.Join(store.storePath, filepath.FromSlash(ApprovedRef)))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(filepath.Join(store.storePath, "logs")); !os.IsNotExist(err) {
		t.Fatalf("unexpected reflog directory before publication")
	}
	pub, err := store.Publish(ctx, "gamma", "1", fx.head, nc, fx.head, fx.parentEnv)
	if err != nil {
		t.Fatalf("no-change Publish failed: %v", err)
	}
	if !pub.NoChange || pub.Tip != fx.head {
		t.Fatalf("publish result = %+v, want no-change tip %q", pub, fx.head)
	}
	approvedAfter, err := os.ReadFile(filepath.Join(store.storePath, filepath.FromSlash(ApprovedRef)))
	if err != nil || string(approvedAfter) != string(approvedBefore) {
		t.Fatalf("no-change publication rewrote the approved ref")
	}
	if _, err := os.Lstat(filepath.Join(store.storePath, "logs")); !os.IsNotExist(err) {
		t.Fatalf("no-change publication appended to the reflog")
	}
	if got := strings.TrimSpace(sh(t, verifyPath, "rev-parse", "HEAD")); got != nc {
		t.Fatalf("verify HEAD = %q, want %q", got, nc)
	}
	if got := strings.TrimSpace(sh(t, reviewPath, "rev-parse", "HEAD")); got != nc {
		t.Fatalf("review HEAD = %q, want %q", got, nc)
	}
	// A stale expected tip refuses and preserves the foreign tip.
	foreign := strings.TrimSpace(sh(t, store.storePath, "-c", "user.email=t@t.t", "-c", "user.name=t", "commit-tree", fx.head+"^{tree}", "-m", "foreign"))
	sh(t, store.storePath, "update-ref", ApprovedRef, foreign)
	if _, err := store.Publish(ctx, "gamma", "1", fx.head, nc, fx.head, fx.parentEnv); err == nil {
		t.Fatalf("stale no-change publish succeeded")
	} else {
		mustContain(t, err, "approved tip changed")
	}
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != foreign {
		t.Fatalf("foreign tip was clobbered: %q", tip)
	}
	if _, err := os.Lstat(filepath.Join(store.storePath, "logs")); !os.IsNotExist(err) {
		t.Fatalf("refused publication appended to the reflog")
	}
}

// Finding 1: a run directory spelled with a missing component followed by
// parent-directory components resolves before validation, so a path that
// lands inside the source is refused and nothing is created there.
func TestRunDirMissingDotDot(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	fx := setupFixtureAt(t, filepath.Join(base, "src"))
	// base/missing does not exist; the resolved location is base/src/evil,
	// inside the source. Build the path with string concatenation:
	// filepath.Join would collapse the parent reference first.
	if _, err := InitStore(ctx, fx.res, base+"/missing/../src/evil", fx.parentEnv); err == nil {
		t.Fatalf("InitStore accepted a run directory inside the source")
	} else {
		mustContain(t, err, "outside the source checkout")
	}
	if _, err := os.Lstat(filepath.Join(base, "missing")); !os.IsNotExist(err) {
		t.Fatalf("refused run directory created content: %v", err)
	}
	assertSourceUnchanged(t, fx.src, snapSource(t, fx.src))
}

// Finding 1: a run directory reached through a symlink resolves before
// any following "..", so validation sees the real location.
func TestRunDirSymlinkDotDot(t *testing.T) {
	ctx := context.Background()
	base := t.TempDir()
	real, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(real, "deep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(real, "deep"), filepath.Join(real, "link")); err != nil {
		t.Fatal(err)
	}
	fx := setupFixtureAt(t, filepath.Join(base, "src"))
	// base/link/../run2 resolves to base/run2 only after following the
	// symlink first: link points one level deeper than its own parent.
	// Build the path without filepath.Join, which would collapse the
	// parent reference before the filesystem ever sees it.
	store, err := InitStore(ctx, fx.res, base+"/link/../run2", fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore rejected a valid resolved location: %v", err)
	}
	want := filepath.Join(real, "run2")
	if got := store.runDir; got != want {
		t.Fatalf("run directory = %q, want resolved %q", got, want)
	}
	if _, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv); err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
}

// Finding 1: pathWithinDir follows actual resolution, so a ".." after a
// symlink cannot hide an escape from containment. Paths are built with
// string concatenation: filepath.Join would collapse the parent
// reference before the filesystem ever sees it.
func TestPathWithinDirSymlinkDotDot(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	if err := os.MkdirAll(filepath.Join(base, "wt"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(base, "wt", "link")); err != nil {
		t.Fatal(err)
	}
	// Kernel resolution: link -> outside, ".." -> outside's parent, then
	// anchor. The anchor directory is outside of base/wt, so containment
	// must fail even though a lexical walk passes through base/wt.
	inside, err := pathWithinDir(filepath.Join(base, "wt"), base+"/wt/link/../anchor")
	if err != nil {
		t.Fatalf("pathWithinDir failed: %v", err)
	}
	if inside {
		t.Fatalf("pathWithinDir reported an escaped path as contained")
	}
	// A plain parent reference that stays inside resolves fine.
	inside, err = pathWithinDir(filepath.Join(base, "wt"), base+"/wt/../wt")
	if err != nil {
		t.Fatalf("pathWithinDir failed: %v", err)
	}
	if !inside {
		t.Fatalf("pathWithinDir rejected a contained path")
	}
}

// Finding 1: a dangling symlink anywhere on the resolved path fails the
// containment check instead of being skipped.
func TestPathWithinDirDangling(t *testing.T) {
	base := t.TempDir()
	if err := os.Symlink(filepath.Join(base, "nope"), filepath.Join(base, "dangling")); err != nil {
		t.Fatal(err)
	}
	if _, err := pathWithinDir(base, filepath.Join(base, "dangling", "sub")); err == nil {
		t.Fatalf("pathWithinDir accepted a dangling symlink")
	}
}

// Finding 1: a crafted admin directory reached through a symlink plus
// ".." must not pass worktree ownership, even when lexical cleaning
// would place it inside the private store.
func TestLinkedGitDirSymlinkDotDot(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	// Point the worktree metadata at an attacker directory whose raw
	// spelling passes through the store but whose resolved location is
	// outside it. The path is built with string concatenation:
	// filepath.Join would collapse the ".." before the filesystem ever
	// sees it.
	outside := t.TempDir()
	evilBase := filepath.Dir(outside)
	admin := filepath.Join(evilBase, "evil-test-admin", "admin")
	if err := os.MkdirAll(admin, 0o755); err != nil {
		t.Fatal(err)
	}
	canon, err := canonicalize(devPath)
	if err != nil {
		t.Fatal(err)
	}
	gitFile := filepath.Join(canon, ".git")
	orig, err := os.ReadFile(gitFile)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(admin, "commondir"), []byte(store.storePath+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(admin, "gitdir"), []byte(gitFile+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outside, filepath.Join(store.storePath, "sub")); err != nil {
		t.Fatal(err)
	}
	defer os.Remove(filepath.Join(store.storePath, "sub"))
	if err := os.WriteFile(gitFile, []byte("gitdir: "+store.storePath+"/sub/../evil-test-admin/admin"+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckCheckout(ctx, devPath, fx.head, fx.parentEnv); err == nil {
		_ = os.WriteFile(gitFile, orig, 0o644)
		t.Fatalf("ownership check accepted a symlinked admin outside the store")
	} else {
		mustContain(t, err, "owned")
	}
	// A benign parent reference that still resolves inside the store
	// keeps working. Derive it from the real admin path so the target
	// is exact.
	realGitdir := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(orig)), "gitdir: "))
	benignAdmin, _ := strings.CutPrefix(realGitdir, store.storePath+"/worktrees/")
	if benignAdmin == realGitdir {
		t.Fatal("unexpected gitdir layout")
	}
	benign := "gitdir: " + store.storePath + "/worktrees/../worktrees/" + benignAdmin + "\n"
	if err := os.WriteFile(gitFile, []byte(benign), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckCheckout(ctx, devPath, fx.head, fx.parentEnv); err != nil {
		t.Fatalf("resolving gitdir with .. was rejected: %v", err)
	}
	if err := os.WriteFile(gitFile, orig, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := store.CheckCheckout(ctx, devPath, fx.head, fx.parentEnv); err != nil {
		t.Fatalf("restored worktree must pass: %v", err)
	}
}

// Finding 2: a force-staged path whose ancestor directory was replaced
// by a regular file must not abort sealing. The staged leaf stays
// deleted while the replacement file enters the candidate.
func TestForceStagedAncestorReplaced(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "beta", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "sub", "keep.ignored"), "keep\n")
	sh(t, devPath, "add", "--force", "--", ":(literal)sub/keep.ignored")
	indexBefore := devIndexHash(t, devPath)
	// Replace the ancestor directory with a regular file.
	if err := os.RemoveAll(filepath.Join(devPath, "sub")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(devPath, "sub"), "replacement\n")
	candidate, noChange, err := store.Seal(ctx, "beta", "1", "feat: implement beta", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed after ancestor replacement: %v", err)
	}
	if noChange || candidate == fx.head {
		t.Fatalf("expected a change candidate, got noChange=%v", fx.head)
	}
	if got := devIndexHash(t, devPath); got != indexBefore {
		t.Fatalf("sealing rewrote the developer index")
	}
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("sealing moved the approved tip to %q", tip)
	}
	verifyPath, err := store.EnsureVerify(ctx, "beta", candidate, "1", fx.parentEnv)
	if err != nil {
		t.Fatalf("EnsureVerify failed: %v", err)
	}
	fi, err := os.Lstat(filepath.Join(verifyPath, "sub"))
	if err != nil || !fi.Mode().IsRegular() {
		t.Fatalf("replacement file missing from candidate: %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(verifyPath, "sub")); err != nil || string(b) != "replacement\n" {
		t.Fatalf("replacement content = %q, %v", b, err)
	}
	if _, err := os.Lstat(filepath.Join(verifyPath, "sub", "keep.ignored")); err == nil {
		t.Fatalf("deleted staged leaf reappeared in the candidate")
	}
	if out := strings.TrimSpace(sh(t, store.storePath, "ls-tree", "-r", "--name-only", candidate)); strings.Contains(out, "keep.ignored") {
		t.Fatalf("deleted staged leaf is tracked in the candidate: %q", out)
	}
}

// Finding 3: a transaction acknowledgement must be an exact line. A
// substring decoy must not count as the prepare acknowledgement, and the
// transaction must fail instead of reporting success.
func TestPublishDecoyAckRejected(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	// The decoy lines contain "prepare: ok" and "commit: ok" as
	// substrings but are not exact acknowledgement lines.
	decoy := "printf 'not prepare: ok\\n'; printf 'not commit: ok\\n'; exit 0"
	wrapper := txnWrapper(t, fx.git, store.storePath, "decoy", decoy)
	store.gitExe = wrapper
	_, err = store.Publish(ctx, "alpha", "1", fx.head, candidate, fx.head, fx.parentEnv)
	mustContain(t, err, "acknowledgement")
	store.gitExe = fx.git
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("decoy acknowledgement moved the approved tip to %q", tip)
	}
	if len(collectLocks(t, store.storePath)) != 0 {
		t.Fatalf("refused transaction left locks behind")
	}
}

// Finding 3: a transaction that ends without any acknowledgement must
// fail instead of reporting success.
func TestPublishNoAckRejected(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatalf("InitStore failed: %v", err)
	}
	devPath, _, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("PrepareDev failed: %v", err)
	}
	writeFile(t, filepath.Join(devPath, "f.txt"), "hello\ndev\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: implement alpha", fx.parentEnv)
	if err != nil {
		t.Fatalf("Seal failed: %v", err)
	}
	wrapper := txnWrapper(t, fx.git, store.storePath, "silent", "exit 0")
	store.gitExe = wrapper
	_, err = store.Publish(ctx, "alpha", "1", fx.head, candidate, fx.head, fx.parentEnv)
	mustContain(t, err, "acknowledgement")
	store.gitExe = fx.git
	if tip, _ := store.ApprovedTip(ctx, fx.parentEnv); tip != fx.head {
		t.Fatalf("unacknowledged transaction moved the approved tip to %q", tip)
	}
}

func TestPublishRequiresOrderedCompleteAcknowledgements(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	dev, parent, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dev, "f.txt"), "new content\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: capture change", fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name, script string
		uncertain    bool
	}{
		{"unterminated commit", `while IFS= read -r line; do
case "$line" in
start) printf 'start: ok\n';;
prepare) printf 'prepare: ok\n';;
commit) printf 'commit: ok'; exit 0;;
esac
done`, true},
		{"commit without prepare", `printf 'start: ok\ncommit: ok\n'; exit 0`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store.gitExe = txnWrapper(t, fx.git, store.storePath, "bad-ack", tc.script)
			defer func() { store.gitExe = fx.git }()
			_, err := store.Publish(ctx, "alpha", "1", parent, candidate, parent, fx.parentEnv)
			mustContain(t, err, "acknowledgement")
			if uncertain := errors.Is(err, ErrPublicationUncertain); uncertain != tc.uncertain {
				t.Fatalf("publication uncertainty = %t, want %t: %v", uncertain, tc.uncertain, err)
			}
			if got := strings.TrimSpace(sh(t, store.storePath, "rev-parse", ApprovedRef)); got != parent {
				t.Fatalf("approved tip = %s, want %s", got, parent)
			}
		})
	}
}

func TestPublishUncertainAfterCommit(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	dev, parent, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dev, "f.txt"), "new content\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: capture change", fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	// Let real Git update the approved ref before failing the managed command.
	store.gitExe = txnWrapper(t, fx.git, store.storePath, "exit-after-commit", `"$REAL" "$@" || exit $?; exit 23`)
	_, err = store.Publish(ctx, "alpha", "1", parent, candidate, parent, fx.parentEnv)
	if !errors.Is(err, ErrPublicationUncertain) {
		t.Fatalf("Publish error = %v, want ErrPublicationUncertain", err)
	}
	mustContain(t, err, "exit 23")
	if got := strings.TrimSpace(sh(t, store.storePath, "rev-parse", ApprovedRef)); got != candidate {
		t.Fatalf("approved tip = %s, want committed candidate %s", got, candidate)
	}
}

func TestReviewRejectsRelativeAdminEscape(t *testing.T) {
	ctx := context.Background()
	fx := setupFixture(t)
	store, err := InitStore(ctx, fx.res, filepath.Join(t.TempDir(), "run"), fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	dev, parent, err := store.PrepareDev(ctx, "alpha", fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(dev, "f.txt"), "new content\n")
	candidate, _, err := store.Seal(ctx, "alpha", "1", "feat: capture change", fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	review, err := store.EnsureReview(ctx, "alpha", "", parent, fx.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	admin := strings.TrimSpace(sh(t, review, "rev-parse", "--absolute-git-dir"))
	rel, err := filepath.Rel(review, filepath.Dir(admin))
	if err != nil {
		t.Fatal(err)
	}
	gitFile := filepath.Join(review, ".git")
	writeFile(t, gitFile, "gitdir: "+rel+"/"+filepath.Base(admin)+"\n")
	if err := store.CheckCheckout(ctx, review, parent, fx.parentEnv); err != nil {
		t.Fatalf("valid relative Git pointer refused: %v", err)
	}

	foreign := filepath.Join(fx.src, ".git", filepath.Base(admin))
	if err := os.CopyFS(foreign, os.DirFS(admin)); err != nil {
		t.Fatal(err)
	}
	writeFile(t, filepath.Join(foreign, "commondir"), store.storePath+"\n")
	aliasTarget := filepath.Join(fx.src, ".git", "deeper")
	if err := os.Mkdir(aliasTarget, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(aliasTarget, filepath.Join(filepath.Dir(admin), "alias")); err != nil {
		t.Fatal(err)
	}
	writeFile(t, gitFile, "gitdir: "+rel+"/alias/../"+filepath.Base(admin)+"\n")
	gotAdmin := strings.TrimSpace(sh(t, review, "rev-parse", "--absolute-git-dir"))
	if !samePath(gotAdmin, foreign) {
		t.Fatalf("Git resolves fixture to %q, want %q", gotAdmin, foreign)
	}
	indexPath := filepath.Join(foreign, "index")
	indexBefore := hashFile(t, indexPath)
	headPath := filepath.Join(foreign, "HEAD")
	headBefore := hashFile(t, headPath)
	_, err = store.EnsureReview(ctx, "alpha", parent, candidate, fx.parentEnv)
	mustContain(t, err, "owned")
	if hashFile(t, indexPath) != indexBefore || hashFile(t, headPath) != headBefore {
		t.Fatal("refusal changed escaped index or HEAD")
	}
}

// Finding 1: the run-directory resolver follows symlinks before
// collapsing parent references, tolerates only genuinely missing tails,
// and refuses dangling links and non-absolute paths.
func TestResolveSuppliedPath(t *testing.T) {
	base := t.TempDir()
	real, err := filepath.EvalSymlinks(base)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(real, "deep", "nested"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(real, "deep", "nested"), filepath.Join(real, "link")); err != nil {
		t.Fatal(err)
	}
	// A ".." after a symlink pops the resolved location, not the
	// lexical spelling.
	got, err := resolveSuppliedPath(real + "/link/../run2")
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if want := filepath.Join(real, "deep", "run2"); got != want {
		t.Fatalf("resolved = %q, want %q", got, want)
	}
	// A missing component followed by ".." resolves through the
	// existing prefix.
	if err := os.MkdirAll(filepath.Join(real, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	got, err = resolveSuppliedPath(real + "/missing/../src")
	if err != nil {
		t.Fatalf("resolve failed: %v", err)
	}
	if want := filepath.Join(real, "src"); got != want {
		t.Fatalf("resolved = %q, want %q", got, want)
	}
	// A plain missing tail is preserved for the caller to create.
	if got, err := resolveSuppliedPath(filepath.Join(real, "newdir", "sub")); err != nil || got != filepath.Join(real, "newdir", "sub") {
		t.Fatalf("missing tail = %q, %v", got, err)
	}
	// Dangling symlinks are errors, not skippable components.
	if err := os.Symlink(filepath.Join(real, "nope"), filepath.Join(real, "dangling")); err != nil {
		t.Fatal(err)
	}
	if _, err := resolveSuppliedPath(filepath.Join(real, "dangling", "x")); err == nil {
		t.Fatalf("dangling symlink was not rejected")
	}
	// Non-absolute paths are rejected.
	if _, err := resolveSuppliedPath(filepath.Join("relative", "path")); err == nil {
		t.Fatalf("relative path was accepted")
	}
}
