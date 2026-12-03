package validate

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

const gitTimeout = 15 * time.Second

var hex40 = regexp.MustCompile(`^[0-9a-f]{40}$`)
var hex64 = regexp.MustCompile(`^[0-9a-f]{64}$`)

// runGit runs a bounded, read-only local Git command with explicit argv.
// Lazy fetching is disabled so validation never fetches or writes objects.
func runGit(gitExe, dir string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(context.Background(), gitTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, gitExe, args...)
	cmd.Dir = dir
	// Keep Git local and noninteractive; do not inherit agent env.
	// GIT_NO_LAZY_FETCH disables on-demand promisor fetches.
	cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "GIT_NO_LAZY_FETCH=1"}
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(errb.String())
		if msg == "" {
			msg = err.Error()
		}
		if len(msg) > 300 {
			msg = msg[:300]
		}
		return "", fmt.Errorf("%s", msg)
	}
	return out.String(), nil
}

// resolveRepoRoot returns the canonical source Git root.
func resolveRepoRoot(gitExe, repoDir string) (string, error) {
	out, err := runGit(gitExe, repoDir, "--no-lazy-fetch", "rev-parse", "--show-toplevel")
	if err != nil {
		return "", fail("repo", "cannot resolve Git root: "+err.Error())
	}
	root := strings.TrimSpace(out)
	if root == "" || !isAbs(root) {
		return "", fail("repo", "cannot resolve Git root")
	}
	canon, err := canonicalizeExisting(root)
	if err != nil {
		return "", fail("repo", "cannot resolve Git root")
	}
	return canon, nil
}

func isAbs(p string) bool {
	return len(p) > 0 && p[0] == '/'
}

// resolveBaseCommit resolves a revision to a full commit object ID.
func resolveBaseCommit(gitExe, repoRoot, rev string) (string, error) {
	if rev == "" {
		rev = "HEAD"
	}
	if strings.Contains(rev, "\x00") {
		return "", fail("base", "must not contain NUL")
	}
	arg := rev
	if !strings.HasSuffix(rev, "^{commit}") {
		arg = rev + "^{commit}"
	}
	out, err := runGit(gitExe, repoRoot, "--no-lazy-fetch", "rev-parse", "--verify", "--end-of-options", arg)
	if err != nil {
		return "", fail("base", "cannot resolve base revision")
	}
	commit := strings.TrimSpace(out)
	if !hex40.MatchString(commit) && !hex64.MatchString(commit) {
		return "", fail("base", "cannot resolve base revision")
	}
	return commit, nil
}

func checkShallow(gitExe, repoRoot string) error {
	out, err := runGit(gitExe, repoRoot, "--no-lazy-fetch", "rev-parse", "--is-shallow-repository")
	if err != nil {
		return fail("base", "cannot inspect shallow state")
	}
	if strings.TrimSpace(out) == "true" {
		return fail("base", "shallow repositories are not supported")
	}
	return nil
}

func checkPartial(gitExe, repoRoot string) error {
	// extensions.partialClone set means a partial clone.
	out, err := runGit(gitExe, repoRoot, "config", "--get", "extensions.partialClone")
	if err == nil && strings.TrimSpace(out) != "" {
		return fail("base", "partial repositories are not supported")
	}
	// Any promisor remote marks a partial source, regardless of its name.
	if out, err := runGit(gitExe, repoRoot, "config", "--get-regexp", `^remote\..*\.partialclonefilter$`); err == nil && strings.TrimSpace(out) != "" {
		return fail("base", "partial repositories are not supported")
	}
	if out, err := runGit(gitExe, repoRoot, "config", "--bool", "--get-regexp", `^remote\..*\.promisor$`); err == nil {
		// Git normalizes every supported boolean spelling, so only the
		// value field (never the key) decides.
		for _, line := range strings.Split(out, "\n") {
			if f := strings.Fields(line); len(f) == 2 && f[1] == "true" {
				return fail("base", "partial repositories are not supported")
			}
		}
	}
	return nil
}

func checkSubmodules(gitExe, repoRoot, commit string) error {
	out, err := runGit(gitExe, repoRoot, "--no-lazy-fetch", "ls-tree", "-r", commit)
	if err != nil {
		return fail("base", "cannot inspect base tree")
	}
	for _, line := range strings.Split(out, "\n") {
		if strings.HasPrefix(line, "160000 commit ") {
			return fail("base", "submodules at the base commit are not supported")
		}
	}
	return nil
}
