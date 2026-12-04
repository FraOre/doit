package workspace

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
)

// ErrIntegrationConflict identifies a content conflict in an otherwise valid merge.
var ErrIntegrationConflict = errors.New("workspace: integration conflict")

func (s *Store) candidateTopology(ctx context.Context, parent, candidate string, env []string) error {
	for _, id := range []string{parent, candidate} {
		if err := checkCommitID(id); err != nil {
			return err
		}
		if err := s.checkCommit(ctx, id, env); err != nil {
			return err
		}
	}
	if candidate == parent {
		return nil
	}
	out, err := s.git(ctx, s.storePath, env, nil, "rev-list", "--parents", "-n", "1", candidate)
	if err != nil {
		return err
	}
	fields := strings.Fields(string(out))
	if len(fields) != 2 || fields[0] != candidate || fields[1] != parent {
		return fmt.Errorf("workspace: candidate must have exactly the recorded parent")
	}
	return nil
}

// Integrate reapplies an anchored candidate to the approved tip as a linear candidate.
func (s *Store) Integrate(ctx context.Context, taskID, sourceAttempt, integratedAttempt, sourceParent, sourceCandidate, approvedTip, subject string, env []string) (string, bool, error) {
	if err := checkSlug(taskID); err != nil {
		return "", false, err
	}
	for _, a := range []string{sourceAttempt, integratedAttempt} {
		if err := checkAttempt(a); err != nil {
			return "", false, err
		}
	}
	if sourceAttempt == integratedAttempt {
		return "", false, fmt.Errorf("workspace: integration attempt must be distinct")
	}
	if strings.TrimSpace(subject) == "" || strings.ContainsAny(subject, "\n\r") {
		return "", false, fmt.Errorf("workspace: invalid commit subject")
	}
	if err := s.candidateTopology(ctx, sourceParent, sourceCandidate, env); err != nil {
		return "", false, err
	}
	if err := checkCommitID(approvedTip); err != nil {
		return "", false, err
	}
	if err := s.checkCommit(ctx, approvedTip, env); err != nil {
		return "", false, err
	}
	if err := s.CheckApprovedTip(approvedTip); err != nil {
		return "", false, err
	}
	sourceRef, destRef := CandidateRef(taskID, sourceAttempt), CandidateRef(taskID, integratedAttempt)
	for _, ref := range []string{sourceRef, destRef} {
		if err := s.requireDirectRef(ctx, ref, env); err != nil {
			return "", false, err
		}
	}
	out, err := s.git(ctx, s.storePath, env, nil, "rev-parse", "--verify", sourceRef)
	if err != nil || strings.TrimSpace(string(out)) != sourceCandidate {
		return "", false, fmt.Errorf("workspace: candidate is not the sealed attempt")
	}
	_, ok, err := s.gitProbe(ctx, s.storePath, env, nil, "merge-base", "--is-ancestor", sourceParent, approvedTip)
	if err != nil {
		return "", false, err
	}
	if !ok {
		return "", false, fmt.Errorf("workspace: source parent is not an ancestor of approved tip")
	}
	// The candidate is its source parent or has that single parent, and
	// the source parent is an ancestor of the approved tip. Git therefore
	// selects that base, or sees the candidate already in the approved tip.
	out, stderr, ok, err := runGit(s.runner, s.maxOutput, s.gitExe, ctx, s.storePath, env, map[string]string{"LC_ALL": "C"}, nil,
		"merge-tree", "--write-tree", approvedTip, sourceCandidate)
	if err != nil {
		return "", false, err
	}
	if !ok {
		lines := strings.Split(string(out), "\n")
		if len(lines) > 1 && isHexID(strings.TrimSpace(lines[0])) && strings.Contains(string(out), "CONFLICT (") && len(strings.TrimSpace(string(stderr))) == 0 {
			return "", false, ErrIntegrationConflict
		}
		return "", false, fmt.Errorf("workspace: merge-tree failed: %s", strings.TrimSpace(string(stderr)))
	}
	tree := strings.TrimSpace(string(out))
	if !isHexID(tree) {
		return "", false, fmt.Errorf("workspace: invalid merge tree")
	}
	tipTree, err := s.git(ctx, s.storePath, env, nil, "rev-parse", "--verify", approvedTip+"^{tree}")
	if err != nil {
		return "", false, err
	}
	noChange := tree == strings.TrimSpace(string(tipTree))
	candidate := approvedTip
	if !noChange {
		author := map[string]string{"GIT_AUTHOR_NAME": "doit", "GIT_AUTHOR_EMAIL": "doit@local.invalid", "GIT_COMMITTER_NAME": "doit", "GIT_COMMITTER_EMAIL": "doit@local.invalid"}
		out, err := s.git(ctx, s.storePath, env, author, "commit-tree", tree, "-p", approvedTip, "-m", subject)
		if err != nil {
			return "", false, err
		}
		candidate = strings.TrimSpace(string(out))
		if !isHexID(candidate) {
			return "", false, fmt.Errorf("workspace: invalid integrated commit")
		}
	}
	// Verify both inputs and create the new anchor atomically; an existing attempt is never replaced.
	script := []string{"start", "option no-deref", "verify " + sourceRef + " " + sourceCandidate, "option no-deref", "verify " + ApprovedRef + " " + approvedTip, "option no-deref", "create " + destRef + " " + candidate, "prepare"}
	inspect := func() error {
		if err := inspectPreparedRef(s.storePath, sourceRef, sourceCandidate); err != nil {
			return err
		}
		return inspectPreparedRef(s.storePath, ApprovedRef, approvedTip)
	}
	if err := s.runTxn(ctx, env, script, destRef, inspect); err != nil {
		return "", false, err
	}
	return candidate, noChange, nil
}

// PrepareCorrection creates a fresh checkout with the candidate tree staged against parent.
func (s *Store) PrepareCorrection(ctx context.Context, taskID, generation, parent, candidate string, env []string) (string, error) {
	if generation == "" {
		return "", fmt.Errorf("workspace: correction generation is required")
	}
	if err := checkSlug(taskID); err != nil {
		return "", err
	}
	if err := checkAttempt(generation); err != nil {
		return "", err
	}
	if err := s.candidateTopology(ctx, parent, candidate, env); err != nil {
		return "", err
	}
	path := s.DevPathAt(taskID, generation)
	if err := s.preflightDestination(path); err != nil {
		return "", err
	}
	if _, err := os.Lstat(path); err == nil {
		return "", fmt.Errorf("workspace: correction path already exists")
	} else if !os.IsNotExist(err) {
		return "", err
	}
	symlinks, err := s.candidateSymlinks(ctx, candidate, env)
	if err != nil {
		return "", err
	}
	path, err = s.PrepareDevAt(ctx, taskID, generation, parent, env)
	if err != nil {
		return "", err
	}
	if _, err := s.git(ctx, path, env, nil, "read-tree", "--reset", "-u", candidate); err != nil {
		return "", fmt.Errorf("workspace: cannot stage correction candidate: %w", err)
	}
	if err := s.CheckDevAt(ctx, taskID, generation, parent, env); err != nil {
		return "", err
	}
	for _, rel := range symlinks {
		if err := checkSymlinkEscape(path, rel); err != nil {
			return "", err
		}
	}
	return path, nil
}

// Validate every merged path before exposing the tree to a gate or a
// correction. A clean merge can change where another path's symlink leads.
func (s *Store) candidateSymlinks(ctx context.Context, candidate string, env []string) ([]string, error) {
	out, err := s.git(ctx, s.storePath, env, nil, "ls-tree", "-r", "-z", candidate)
	if err != nil {
		return nil, err
	}
	var symlinks []string
	for _, entry := range splitNUL(out) {
		fields := strings.SplitN(string(entry), "\t", 2)
		if len(fields) != 2 {
			return nil, fmt.Errorf("workspace: invalid candidate tree")
		}
		if strings.HasPrefix(fields[0], "160000 ") || forbiddenCandidatePath(fields[1]) {
			return nil, fmt.Errorf("workspace: unsupported candidate path %q", fields[1])
		}
		if strings.HasPrefix(fields[0], "120000 ") {
			symlinks = append(symlinks, fields[1])
		}
	}
	return symlinks, nil
}
