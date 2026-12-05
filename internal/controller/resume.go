package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
	"github.com/FraOre/doit/internal/workspace"
)

var (
	ErrResumeInapplicable = errors.New("controller: resume inapplicable")
	ErrResumeApproval     = errors.New("controller: approval drift")
	ErrResumeIntegrity    = errors.New("controller: recovery integrity failure")
)

// RecoverMode selects the operator attestation for unresolved execution.
type RecoverMode string

const (
	// RecoverNone holds without attesting unresolved process cleanup.
	RecoverNone RecoverMode = ""
	// RecoverRetry attests unresolved cleanup and retries at a safe gate.
	RecoverRetry RecoverMode = "retry"
	// RecoverBlock attests unresolved cleanup and blocks the affected task.
	RecoverBlock RecoverMode = "block"
)

// ResumeOptions carries the foreground resume inputs. Developers and
// Reviewers select the deterministic execution backend for continuation.
// A nil backend means continuation needs an execution backend that is
// unavailable: reconciliation and settlement still run, but the run stays
// paused with a durable hold. Native selects the supervised native adapters.
type ResumeOptions struct {
	StateRoot  string
	RunID      string
	Recover    RecoverMode
	ParentEnv  []string
	Native     bool
	Developers map[string]*FakeDeveloper
	Reviewers  map[string]*FakeReviewer
	// Single-task convenience for tests exercising one task.
	Developer *FakeDeveloper
	Reviewer  *FakeReviewer
	// Now overrides the wall clock for deterministic budget tests.
	Now func() time.Time
}

// ResumeOutcome summarizes a foreground resume.
type ResumeOutcome struct {
	RunID       string
	RunStatus   string
	ApprovedTip string
	StopReason  string
	Tasks       []state.TaskState
	// BackendUnavailable reports that continuation needs an execution
	// backend that is unavailable. The run is left paused with a durable
	// hold.
	BackendUnavailable string
	IntegrityHold      bool
}

// ResumePlan continues the same approved run from durable evidence. It
// acquires the state-root writer before inspecting execution eligibility
// and keeps it through reconciliation and continuation.
func ResumePlan(ctx context.Context, opts ResumeOptions) (*ResumeOutcome, error) {
	if err := state.ValidateRunID(opts.RunID); err != nil {
		return nil, err
	}
	if opts.Recover != RecoverNone && opts.Recover != RecoverRetry && opts.Recover != RecoverBlock {
		return nil, fmt.Errorf("controller: invalid recover mode %q", opts.Recover)
	}
	w, err := state.Acquire(opts.StateRoot, opts.RunID)
	if err != nil {
		return nil, err
	}
	defer w.Close()
	initial := w.Snapshot()
	switch initial.RunStatus {
	case state.RunCreated, state.RunPaused, state.RunRunning:
	default:
		return nil, fmt.Errorf("%w for run status %q", ErrResumeInapplicable, initial.RunStatus)
	}
	// Preserve the original start time and exclude elapsed time between
	// writers by seeding clocks from the stored totals.
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	// Verify the approved inputs before any launch. A safely settled
	// pending stop wins without reopening the original config and
	// executables.
	pendingStop := isPendingStop(initial)
	if err := validate.CheckStoredApproval(resumeValidationResult(initial)); err != nil {
		return nil, fmt.Errorf("controller: inconsistent durable approval: %w", err)
	}
	if !pendingStop {
		if err := verifyResumeInputs(initial); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrResumeApproval, err)
		}
	}
	// Reconcile provably settled transitions first, without launches.
	if _, err := reconcileHeld(w); err != nil {
		return nil, err
	}
	snap := w.Snapshot()
	if snap.HasUnresolvedExecution() && opts.Recover != RecoverNone {
		revision := snap.Revision
		if err := attestUnresolved(ctx, w, opts); err != nil {
			return nil, err
		}
		snap = w.Snapshot()
		if snap.Revision != revision {
			snap, err = reconcileHeld(w)
			if err != nil {
				return nil, err
			}
		}
	}
	if snap.RecoveryIntegrityHold {
		return resumeOutcome(snap), ErrResumeIntegrity
	}
	if snap.HasUnresolvedExecution() {
		return resumeOutcome(snap), nil
	}
	if pendingStop {
		if err := settlePendingStop(w); err != nil {
			return nil, err
		}
		return resumeOutcome(w.Snapshot()), nil
	}
	if err := rehydrateAcceptedDispositions(w); err != nil {
		return nil, err
	}
	snap = w.Snapshot()
	if done, err := finishSettledResume(w); done || err != nil {
		if err != nil {
			return nil, err
		}
		return resumeOutcome(w.Snapshot()), nil
	}
	acceptedTask, err := acceptedPublicationTask(snap)
	if err != nil {
		return nil, err
	}
	if !hasBackend(opts, snap) && snap.PendingPublication == nil && acceptedTask == "" {
		if err := pauseResume(w, "continuation needs an execution backend that is unavailable"); err != nil {
			return nil, err
		}
		out := resumeOutcome(w.Snapshot())
		out.BackendUnavailable = out.StopReason
		return out, nil
	}
	if err := w.CheckLaunchAllowed(); err != nil {
		if !errors.Is(err, state.ErrFenced) || errors.Is(err, state.ErrMaybeVisible) {
			return nil, err
		}
		if err := pauseResume(w, "reconciliation_required: another run retains an execution fence"); err != nil {
			return nil, err
		}
		return resumeOutcome(w.Snapshot()), nil
	}
	return continueResumed(ctx, w, opts, nowFn)
}

func resumeOutcome(snap state.Snapshot) *ResumeOutcome {
	return &ResumeOutcome{
		RunID: snap.RunID, RunStatus: snap.RunStatus, ApprovedTip: verifiedTip(snap),
		StopReason: snap.StopReason, Tasks: snap.Tasks, IntegrityHold: snap.RecoveryIntegrityHold,
	}
}

func finishSettledResume(w *state.Writer) (bool, error) {
	snap := w.Snapshot()
	if len(snap.Tasks) != len(snap.Approval.Plan.Tasks) || snap.PendingPublication != nil || verifiedTip(snap) == "" {
		return false, nil
	}
	order, err := acceptanceOrderFromSnapshot(snap)
	if err != nil {
		return false, err
	}
	status := state.RunCompleted
	for _, id := range order {
		task := taskSnapshot(&snap, id)
		if task == nil {
			return false, fmt.Errorf("controller: approved task %q missing from checkpoint", id)
		}
		switch task.State {
		case state.TaskApproved:
		case state.TaskBlocked:
			status = state.RunCompletedWithBlocked
		case state.TaskPending:
			var blocker string
			for _, approved := range snap.Approval.Plan.Tasks {
				if approved.ID == id {
					blocker = blockedDependency(&snap, approved)
					break
				}
			}
			if blocker == "" {
				return false, nil
			}
			task.WaitReason = "dependency_blocked: " + blocker
			status = state.RunCompletedWithBlocked
		default:
			return false, nil
		}
	}
	snap.RunStatus, snap.StopReason = status, ""
	snap.Revision++
	return true, w.Save(snap)
}

func isPendingStop(snap state.Snapshot) bool {
	switch snap.StopReason {
	case "stop requested", "stop requested by operator":
		return true
	default:
		return false
	}
}

func settlePendingStop(w *state.Writer) error {
	snap := w.Snapshot()
	if snap.HasUnresolvedExecution() {
		return fmt.Errorf("controller: pending stop cannot settle with unresolved execution")
	}
	snap.RunStatus = state.RunStopped
	snap.PendingPublication = nil
	if snap.StopReason == "" {
		snap.StopReason = "stop requested"
	}
	snap.Revision++
	return w.Save(snap)
}

func verifiedTip(snap state.Snapshot) string {
	if snap.ApprovedTip == "" {
		return ""
	}
	runDir := state.RunDir(snap.Approval.StateRoot, snap.RunID)
	if workspace.CheckRecoveredApprovedTip(runDir, snap.Approval.RepoRoot, snap.ApprovedTip) != nil {
		return ""
	}
	return snap.ApprovedTip
}

func hasBackend(opts ResumeOptions, snap state.Snapshot) bool {
	if opts.Native {
		return true
	}
	for _, task := range snap.Approval.Plan.Tasks {
		cur := taskSnapshot(&snap, task.ID)
		if cur != nil && (cur.State == state.TaskApproved || cur.State == state.TaskBlocked) {
			continue
		}
		if snap.PendingPublication != nil && snap.PendingPublication.TaskID == task.ID {
			continue
		}
		dev, rev := opts.Developers[task.ID], opts.Reviewers[task.ID]
		if len(snap.Approval.Plan.Tasks) == 1 {
			if dev == nil {
				dev = opts.Developer
			}
			if rev == nil {
				rev = opts.Reviewer
			}
		}
		if dev == nil || rev == nil {
			return false
		}
	}
	return true
}

func pauseResume(w *state.Writer, reason string) error {
	next := w.Snapshot()
	next.RunStatus, next.StopReason = state.RunPaused, reason
	next.Revision++
	return w.Save(next)
}

// verifyResumeInputs reloads the approved plan and config from the snapshot
// and verifies the original canonical config file and fingerprint, stored
// root and base, and every pinned Git, agent and gate executable path and
// fingerprint. Filesystem-only checks run while fenced.
func verifyResumeInputs(snap state.Snapshot) error {
	appr := snap.Approval
	if appr.StateRoot == "" || appr.RepoRoot == "" || appr.BaseCommit == "" {
		return fmt.Errorf("controller: approval inputs are incomplete")
	}
	// Stored root must match the canonical state root.
	canon, err := state.CanonicalRoot(appr.StateRoot)
	if err != nil {
		return fmt.Errorf("controller: cannot resolve stored state root: %v", err)
	}
	if canon != appr.StateRoot {
		return fmt.Errorf("controller: approval drift: stored state root mismatch")
	}
	for _, path := range append([]string{appr.RepoRoot, appr.ConfigPath, appr.GitPath, appr.DevPath, appr.RevPath}, appr.GatePaths...) {
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || resolved != path {
			return fmt.Errorf("controller: approved path is missing or redirected")
		}
	}
	// Original canonical config file and fingerprint.
	configData, err := os.ReadFile(appr.ConfigPath)
	if err != nil {
		return fmt.Errorf("controller: approval drift: cannot read original config: %v", err)
	}
	sum := sha256.Sum256(configData)
	if hex.EncodeToString(sum[:]) != appr.ConfigSHA256 {
		return fmt.Errorf("controller: approval drift: config fingerprint mismatch")
	}
	// Every pinned executable path and fingerprint.
	if err := verifyExeIdentity(appr.GitPath, appr.GitSHA256); err != nil {
		return fmt.Errorf("controller: approval drift: %v", err)
	}
	if err := verifyExeIdentity(appr.DevPath, appr.DevSHA256); err != nil {
		return fmt.Errorf("controller: approval drift: %v", err)
	}
	if err := verifyExeIdentity(appr.RevPath, appr.RevSHA256); err != nil {
		return fmt.Errorf("controller: approval drift: %v", err)
	}
	if len(appr.GatePaths) != len(appr.GateSHA256) {
		return fmt.Errorf("controller: approval drift: gate fingerprint length mismatch")
	}
	for i := range appr.GatePaths {
		if err := verifyExeIdentity(appr.GatePaths[i], appr.GateSHA256[i]); err != nil {
			return fmt.Errorf("controller: approval drift: %v", err)
		}
	}
	return nil
}

// attestUnresolved binds the durable disposition for --recover retry|block
// to the affected operation sequences and action under the lock. An
// attestation covers unresolved process cleanup and external effects in the
// named run. It cannot resolve a foreign ref, missing candidate, unowned
// workspace or state corruption.
func attestUnresolved(ctx context.Context, w *state.Writer, opts ResumeOptions) error {
	snap := w.Snapshot()
	root := snap.Approval.StateRoot
	runID := snap.RunID
	runDir := state.RunDir(root, runID)
	ops := append([]*state.Operation{}, snap.Operations...)
	if snap.CurrentOperation != nil {
		ops = append([]*state.Operation{snap.CurrentOperation}, ops...)
	}
	slices.SortFunc(ops, func(a, b *state.Operation) int {
		if a.Seq < b.Seq {
			return -1
		}
		if a.Seq > b.Seq {
			return 1
		}
		return 0
	})
	action := string(opts.Recover)
	for _, op := range ops {
		cur := w.Snapshot().FindOperation(op.Seq)
		if cur == nil {
			continue
		}
		if cur.State == state.OpCompleted && cur.Cleanup == state.CleanupConfirmed {
			// Already settled by a previous attestation; dispose if the
			// safe task disposition is still pending.
			if cur.AttestedAction != action {
				continue
			}
			if err := checkSharedEvidence(w, runDir, cur, false); err != nil {
				continue
			}
			if err := disposeAttested(w, cur, action); err != nil {
				return err
			}
			continue
		}
		// Shared checks first: approved tip, candidate and workspace
		// ownership must hold before an attestation can release work.
		if err := checkSharedEvidence(w, runDir, cur, false); err != nil {
			continue
		}
		result, err := state.LoadResult(root, runID, cur.Seq)
		switch {
		case err == nil && result.Cleanup == state.CleanupConfirmed && result.Phase != "attested-interruption":
			// Provably settled; reconciliation already handles it.
			continue
		case err == nil && cur.State == state.OpCompleted:
			// Completed uncertain result: reuse the explicit
			// reconciliation path for later cleanup proof.
			detail := fmt.Sprintf("operator attested cleanup for %s: operation %d", action, cur.Seq)
			if err := w.ReconcileOperation(cur.Seq, detail, action); err != nil {
				return err
			}
			if err := disposeAttested(w, w.Snapshot().FindOperation(cur.Seq), action); err != nil {
				return err
			}
		case err == nil && result.Phase == "attested-interruption":
			// The result was durably installed before the snapshot update.
			// Adopt it only when its immutable detail exactly binds this
			// operation sequence and the requested action.
			detail := fmt.Sprintf("attested interruption for %s without phase success: operation %d", action, cur.Seq)
			cleanupDetail := fmt.Sprintf("operator attested cleanup for %s: operation %d", action, cur.Seq)
			if result.Passed || result.Cleanup != state.CleanupConfirmed || result.Detail != detail || result.CleanupDetail != cleanupDetail {
				continue
			}
			if err := w.SettleAttestedInterruption(cur.Seq, action, detail, cleanupDetail); err != nil {
				return err
			}
			if err := disposeAttested(w, w.Snapshot().FindOperation(cur.Seq), action); err != nil {
				return err
			}
		case errors.Is(err, os.ErrNotExist):
			// Intent without a result: narrow settlement expressing an
			// attested interruption without phase success.
			detail := fmt.Sprintf("attested interruption for %s without phase success: operation %d", action, cur.Seq)
			cleanupDetail := fmt.Sprintf("operator attested cleanup for %s: operation %d", action, cur.Seq)
			if err := w.SettleAttestedInterruption(cur.Seq, action, detail, cleanupDetail); err != nil {
				// A partially written reconciliation (crash after the
				// result write) adopts the orphan attested result.
				return err
			}
			if err := disposeAttested(w, w.Snapshot().FindOperation(cur.Seq), action); err != nil {
				return err
			}
		default:
			if err != nil {
				return err
			}
			// Uncertain result that is not completed: hold.
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
	}
	return nil
}

// checkSharedEvidence verifies the approved tip, candidate anchor and
// workspace ownership for one operation. An attestation cannot resolve a
// foreign ref, missing candidate, unowned workspace or state corruption.
func checkSharedEvidence(w *state.Writer, runDir string, op *state.Operation, allowNewTip bool) error {
	snap := w.Snapshot()
	expected := snap.ApprovedTip
	if op.Kind == state.OpPublish {
		if err := validateRecoveredPublication(snap, op); err != nil {
			return err
		}
		if publicationAcknowledged(op) {
			return fmt.Errorf("controller: acknowledged publication %d requires successful transaction recovery", op.Seq)
		}
		// Publication binds both tips; check the old tip for shared
		// integrity and the candidate anchor below.
		expected = op.ExpectedOld
		if expected == "" {
			expected = snap.Approval.BaseCommit
		}
	}
	if expected == "" {
		expected = snap.Approval.BaseCommit
	}
	if expected == "" {
		return fmt.Errorf("controller: missing expected tip for operation %d", op.Seq)
	}
	if err := workspace.CheckRecoveredApprovedTip(runDir, snap.Approval.RepoRoot, expected); err != nil {
		// In inspection an intact new tip without a receipt is unresolved
		// execution. Attestation and pending retry still require the old tip.
		if !allowNewTip || op.Kind != state.OpPublish ||
			workspace.CheckRecoveredApprovedTip(runDir, snap.Approval.RepoRoot, op.ExpectedNew) != nil {
			return err
		}
	}
	if err := workspace.CheckRecoveredBase(runDir, snap.Approval.RepoRoot, snap.Approval.BaseCommit); err != nil {
		return err
	}
	task := taskSnapshot(&snap, op.TaskID)
	if op.TaskID != "" && task == nil {
		return fmt.Errorf("controller: operation has no approved task binding")
	}
	if task == nil {
		return nil
	}
	if task.State == state.TaskApproved {
		return fmt.Errorf("controller: outstanding operation conflicts with an approved task")
	}
	if op.Kind == state.OpReview || op.Kind == state.OpVerify || op.Kind == state.OpPublish {
		if task.Attempt == "" || op.Candidate != task.Candidate || op.TaskParent != task.TaskParent ||
			(op.Attempt != "" && op.Attempt != task.Attempt) {
			return fmt.Errorf("controller: operation lacks a matching candidate binding")
		}
		if err := workspace.CheckRecoveredCandidate(runDir, snap.Approval.RepoRoot, task.ID, task.Attempt, task.Candidate); err != nil {
			return err
		}
		checkout := nonEmptyOr(task.VerificationCheckout, task.Attempt)
		if err := workspace.VerifyRecoveredVerification(runDir, snap.Approval.RepoRoot, task.ID, checkout, task.Candidate); err != nil {
			return err
		}
	} else if op.Candidate != "" && op.Attempt != "" {
		if err := workspace.CheckRecoveredCandidate(runDir, snap.Approval.RepoRoot, op.TaskID, op.Attempt, op.Candidate); err != nil {
			return err
		}
	}
	if task.WorkspacePath != "" {
		if err := workspace.VerifyRecoveredWorkspace(runDir, snap.Approval.RepoRoot, task.ID, task.WorktreeGeneration, task.WorkspacePath); err != nil {
			return err
		}
	}
	if op.Kind == state.OpReview || op.Kind == state.OpPublish {
		if err := workspace.VerifyRecoveredReview(runDir, snap.Approval.RepoRoot, task.ID, op.Candidate); err != nil {
			return err
		}
	}
	if err := checkRecoveryVerificationSetup(snap, runDir, op, false); err != nil {
		return err
	}
	if generation, ok := interruptedDeveloperCreation(task, op); ok {
		_, _, err := workspace.RecoverDeveloperCreation(runDir, snap.Approval.RepoRoot, task.ID, generation, op.TaskParent)
		return err
	}

	return nil
}

func checkRecoveryVerificationSetup(snap state.Snapshot, runDir string, op *state.Operation, succeeded bool) error {
	if op.VerificationCheckout == "" {
		return nil
	}
	task := taskSnapshot(&snap, op.TaskID)
	if task == nil || task.State != state.TaskVerifying || task.Attempt != op.Attempt ||
		task.TaskParent != op.TaskParent || task.Candidate != op.Candidate {
		return fmt.Errorf("controller: verification setup lacks its original task and candidate binding")
	}
	if succeeded {
		return workspace.VerifyRecoveredVerification(runDir, snap.Approval.RepoRoot, op.TaskID, op.VerificationCheckout, op.Candidate)
	}
	return workspace.VerifyRecoveredVerificationSetup(runDir, snap.Approval.RepoRoot, op.TaskID, op.VerificationCheckout, op.Candidate)
}

func interruptedDeveloperCreation(task *state.TaskState, op *state.Operation) (string, bool) {
	if op.Kind != state.OpGit || op.Attempt != "" || op.TaskParent == "" {
		return "", false
	}
	if task.WorkspacePath == "" {
		return "", task.State == state.TaskPending
	}
	return fmt.Sprintf("w%d", op.Seq), task.WorktreeParent != task.TaskParent
}

func adoptDeveloperCreation(snap *state.Snapshot, task *state.TaskState, op *state.Operation) error {
	generation, ok := interruptedDeveloperCreation(task, op)
	if !ok {
		return nil
	}
	path, exists, err := workspace.RecoverDeveloperCreation(state.RunDir(snap.Approval.StateRoot, snap.RunID),
		snap.Approval.RepoRoot, task.ID, generation, op.TaskParent)
	if err != nil || !exists {
		return err
	}
	task.WorkspacePath, task.WorktreeGeneration, task.WorktreeParent = path, generation, op.TaskParent
	task.TaskParent = op.TaskParent
	if task.State == state.TaskPending {
		task.State, task.RememberedParent = state.TaskImplementing, op.TaskParent
	}
	return nil
}

// disposeAttested records the safe task disposition for an attested
// operation. A block marks the affected task blocked and clears the
// operation when shared checks pass, preserving work and evidence. A retry
// clears the operation and leaves the task for re-execution at a safe gate
// under the recorded correction policy and remaining limits.
func disposeAttested(w *state.Writer, op *state.Operation, action string) error {
	if op == nil {
		return nil
	}
	snap := w.Snapshot()
	cur := snap.FindOperation(op.Seq)
	if cur == nil {
		return nil
	}
	if cur.AttestedAction != action {
		return fmt.Errorf("controller: operation %d is not bound to attested action %q", cur.Seq, action)
	}
	if err := checkSharedEvidence(w, state.RunDir(snap.Approval.StateRoot, snap.RunID), cur, false); err != nil {
		return err
	}
	task := taskSnapshot(&snap, cur.TaskID)
	if task == nil && cur.TaskID != "" {
		return fmt.Errorf("controller: attested operation %d refers to an unknown task", cur.Seq)
	}
	next := w.Snapshot()
	target := next.FindOperation(cur.Seq)
	if target == nil {
		return nil
	}
	// Retain the root fence until the next filesystem-only pass checks the
	// run-wide evidence, including workspaces unconnected to this operation.
	next.RecoveryIntegrityHold = true
	switch action {
	case string(RecoverBlock):
		if task != nil {
			t := taskSnapshot(&next, task.ID)
			t.State = state.TaskBlocked
			if t.BlockReason == "" {
				t.BlockReason = fmt.Sprintf("operator block after attested interruption of operation %d", cur.Seq)
			}
			t.WaitReason = ""
		}
		clearOperation(&next, cur.Seq)
		next.Revision++
		return w.Save(next)
	case string(RecoverRetry):
		if cur.Kind == state.OpPublish {
			if next.PendingPublication != nil {
				return fmt.Errorf("controller: multiple pending publications")
			}
			next.PendingPublication = target
		}
		// Retry preserves the checkout and historical evidence; the next
		// launch spends a new reservation within the remaining limits.
		// Keep the task in a runnable phase so continuation re-enters at
		// a safe gate (integration, verification or review).
		if task != nil {
			t := taskSnapshot(&next, task.ID)
			if err := adoptDeveloperCreation(&next, t, cur); err != nil {
				return err
			}
			if cur.Kind == state.OpVerify || cur.Kind == state.OpReview {
				t.GateOpSeqs, t.ReviewOpSeq, t.VerificationCheckout = nil, 0, ""
			}
			if cur.Kind == state.OpReview {
				t.ReviewHead = cur.Candidate
			}
			switch t.State {
			case state.TaskPending:
			case state.TaskApproved, state.TaskBlocked:
				return fmt.Errorf("controller: cannot retry terminal task %q", t.ID)
			default:
				// Leave implementing/verifying/reviewing/correcting for
				// the scheduler to retry at the ordered gate suite.
				if t.State == "" {
					t.State = state.TaskImplementing
				}
				t.WaitReason = ""
			}
		}
		clearOperation(&next, cur.Seq)
		next.Revision++
		return w.Save(next)
	default:
		return fmt.Errorf("controller: unknown recover action %q", action)
	}
}

func clearOperation(snap *state.Snapshot, seq uint64) {
	if snap.CurrentOperation != nil && snap.CurrentOperation.Seq == seq {
		snap.CurrentOperation = nil
		return
	}
	snap.Operations = slices.DeleteFunc(snap.Operations, func(active *state.Operation) bool {
		return active.Seq == seq
	})
}

// continueResumed rehydrates scheduler state from task records and matching
// referenced results, then reuses planExecution and its normal acceptance
// path.
func continueResumed(ctx context.Context, w *state.Writer, opts ResumeOptions, nowFn func() time.Time) (*ResumeOutcome, error) {
	snap := w.Snapshot()
	initialize := untouchedCreatedRun(snap)
	if snap.RunStatus == state.RunCreated && !initialize {
		return nil, fmt.Errorf("controller: created run has ambiguous workspace evidence")
	}
	tmp := snap
	tmp.Generation++
	tmp.RunDebitAtStartMs = snap.UncertainBudgetMs
	tmp.RunStatus, tmp.StopReason = state.RunRunning, ""
	if tmp.StartedAt == "" {
		tmp.StartedAt = nowFn().UTC().Format(time.RFC3339Nano)
	}
	if initialize && len(tmp.Tasks) == 0 {
		for _, approved := range tmp.Approval.Plan.Tasks {
			tmp.Tasks = append(tmp.Tasks, state.TaskState{ID: approved.ID, State: state.TaskPending, Implementer: "developer"})
		}
	}
	tmp.Revision++
	if err := w.Save(tmp); err != nil {
		return nil, err
	}
	snap = w.Snapshot()
	order, err := acceptanceOrderFromSnapshot(snap)
	if err != nil {
		return nil, err
	}
	limits := approvalLimits(snap)
	limits.ConcurrentDevelopers = max(1, limits.ConcurrentDevelopers)
	runClock := newActiveClocks(snap.RunActiveMs, 0)
	runClock.runStart = nowFn()
	runClock.now = nowFn
	runClock.runDebitMs = snap.UncertainBudgetMs
	p := &planExecution{
		env: opts.ParentEnv, order: order, tasks: make(map[string]*scheduledTask),
		running: make(map[uint64]developerJob), resumed: true,
	}
	// A new controller generation retires stale pause/stop requests bound to
	// the previous writer. Stop still wins among current-generation requests.
	state.ClearStaleControlRequests(snap.Approval.StateRoot, snap.RunID, snap.Generation)
	p.ctx, p.cancel = context.WithCancel(ctx)
	defer p.cancel()
	p.ctx = context.WithValue(p.ctx, planContextKey{}, p)
	p.w = w
	p.limits = limits
	p.clock = runClock
	p.clock.plan = p
	p.events = make(chan developerEvent, 2*min(len(order), limits.ConcurrentDevelopers))
	if opts.Native {
		go controlWatcher(p.ctx, p.cancel, snap.Approval.StateRoot, snap.RunID, snap.Generation)
	}
	gateOffsets := make(map[string]int)
	gateOffset := 0
	for _, approvedTask := range snap.Approval.Plan.Tasks {
		gateOffsets[approvedTask.ID] = gateOffset
		gateOffset += len(approvedTask.Verification)
	}
	devs := opts.Developers
	revs := opts.Reviewers
	if devs == nil {
		devs = map[string]*FakeDeveloper{}
	}
	if revs == nil {
		revs = map[string]*FakeReviewer{}
	}
	if len(order) == 1 {
		if opts.Developer != nil {
			devs[order[0]] = opts.Developer
		}
		if opts.Reviewer != nil {
			revs[order[0]] = opts.Reviewer
		}
	}
	for _, id := range order {
		var planTask validate.Task
		found := false
		for _, t := range snap.Approval.Plan.Tasks {
			if t.ID == id {
				planTask = t
				found = true
				break
			}
		}
		if !found {
			return nil, fmt.Errorf("controller: approved task %q is missing", id)
		}
		dev, rev := devs[id], revs[id]
		cur := taskSnapshot(&snap, id)
		if cur == nil {
			return nil, fmt.Errorf("controller: approved task %q missing from durable checkpoint", id)
		}
		taskClock := newActiveClocks(snap.RunActiveMs, cur.ActiveMs)
		taskClock.runStart, taskClock.now, taskClock.plan = runClock.runStart, runClock.now, p
		taskClock.runDebitMs = runClock.runDebitMs
		taskClock.taskDebitMs = cur.UncertainBudgetMs
		st := &scheduledTask{task: planTask, gateOffset: gateOffsets[id], clock: taskClock, developer: dev, reviewer: rev}
		// Restore the selected implementer, candidate and parent,
		// checkouts, and any durably accepted correction handoff or gate
		// failure from the task record and matching referenced results.
		if err := restoreTaskState(snap, st); err != nil {
			return nil, err
		}
		p.tasks[id] = st
	}
	if initialize {
		if err := p.initialize(resumeValidationResult(snap), snap.Approval.StateRoot); err != nil {
			return nil, err
		}
	} else {
		store, err := reopenStore(snap)
		if err != nil {
			return nil, err
		}
		p.store = store
	}
	// Restore anchored candidates for the normal acceptance path, including
	// a candidate whose accepted review already permits publication.
	if err := restoreSealedCandidates(p); err != nil {
		return nil, err
	}
	if err := resumePendingPublication(p); err != nil {
		return nil, err
	}
	if p.hold == "" && p.ctx.Err() == nil && !w.Snapshot().HasUnresolvedExecution() {
		if err := resumeAcceptedPublication(p); err != nil {
			return nil, err
		}
	}
	if p.hold == "" && !w.Snapshot().HasUnresolvedExecution() && !hasBackend(opts, w.Snapshot()) {
		if done, err := finishSettledResume(w); done || err != nil {
			if err != nil {
				return nil, err
			}
			return resumeOutcome(w.Snapshot()), nil
		}
		if err := pauseResume(w, "continuation needs an execution backend that is unavailable"); err != nil {
			return nil, err
		}
		out := resumeOutcome(w.Snapshot())
		out.BackendUnavailable = out.StopReason
		return out, nil
	}
	if opts.Native && p.hold == "" && p.ctx.Err() == nil && !p.checkControls() {
		if err := p.preflightNative(resumeValidationResult(w.Snapshot())); err != nil {
			return nil, err
		}
		if p.hold != "" {
			if err := p.finish(); err != nil {
				return nil, err
			}
			final := w.Snapshot()
			return &ResumeOutcome{
				RunID: final.RunID, RunStatus: final.RunStatus,
				ApprovedTip: verifiedTip(final), StopReason: final.StopReason, Tasks: final.Tasks,
			}, nil
		}
	}
	runErr := p.run()
	if runErr != nil {
		p.cancel()
	}
	p.drain()
	if runErr != nil && p.hold == "" && !errors.Is(runErr, context.Canceled) && !errors.Is(runErr, context.DeadlineExceeded) {
		return nil, runErr
	}
	if err := p.collect(); err != nil {
		return nil, err
	}
	if err := p.finish(); err != nil {
		return nil, err
	}
	final := w.Snapshot()
	return &ResumeOutcome{
		RunID: final.RunID, RunStatus: final.RunStatus,
		ApprovedTip: verifiedTip(final), StopReason: final.StopReason, Tasks: final.Tasks,
	}, nil
}

func acceptanceOrderFromSnapshot(snap state.Snapshot) ([]string, error) {
	return acceptanceOrder(resumeValidationResult(snap))
}

func acceptedPublicationTask(snap state.Snapshot) (string, error) {
	order, err := acceptanceOrderFromSnapshot(snap)
	if err != nil {
		return "", err
	}
	for _, id := range order {
		cur := taskSnapshot(&snap, id)
		if cur == nil {
			break
		}
		if cur.State == state.TaskApproved || cur.State == state.TaskBlocked {
			continue
		}
		if cur.State == state.TaskPending && strings.HasPrefix(cur.WaitReason, "dependency_blocked: ") {
			continue
		}
		if cur.State == state.TaskReviewing && cur.ReviewOpSeq != 0 && cur.TaskParent == snap.ApprovedTip {
			return id, nil
		}
		break
	}
	return "", nil
}

func resumeAcceptedPublication(p *planExecution) error {
	id, err := acceptedPublicationTask(p.w.Snapshot())
	if err != nil || id == "" {
		return err
	}
	task := p.tasks[id]
	if task.ready == nil {
		return fmt.Errorf("controller: accepted review for %s has no recovered candidate", id)
	}
	return p.accept(id, task)
}

// rehydrateAcceptedDispositions applies only normalized, candidate-bound
// evidence that crossed its durable acceptance boundary.
func rehydrateAcceptedDispositions(w *state.Writer) error {
	snap := w.Snapshot()
	changed := false
	for i := range snap.Tasks {
		task := &snap.Tasks[i]
		if task.Attempt == "" || task.LastOperationSeq == 0 || !snap.ReferencesResult(task.LastOperationSeq) {
			continue
		}
		if snap.PendingPublication != nil && snap.PendingPublication.TaskID == task.ID {
			continue
		}
		switch task.State {
		case state.TaskVerifying:
			result, err := state.LoadResult(snap.Approval.StateRoot, snap.RunID, task.LastOperationSeq)
			if err != nil {
				return err
			}
			gateFailure := result.Kind == state.OpVerify && strings.HasPrefix(result.Phase, "verify:")
			scratchFailure := result.Kind == state.OpGit && result.Phase == "git" &&
				strings.HasPrefix(result.Detail, "verification failed: scratch tree drifted: ")
			if (gateFailure || scratchFailure) && !result.Passed &&
				result.Cleanup == state.CleanupConfirmed && result.TaskID == task.ID && result.TaskParent == task.TaskParent &&
				result.Candidate == task.Candidate && result.Attempt == task.Attempt {
				task.State, task.Attempt, task.GateFailure = state.TaskCorrecting, "", boundedText(result.Detail, 4096)
				task.GateOpSeqs, task.ReviewOpSeq, task.VerificationCheckout = nil, 0, ""
				changed = true
			}
		case state.TaskReviewing:
			for _, review := range snap.ReviewHistory {
				if review.TaskID != task.ID || review.Candidate != task.Candidate || review.CheckoutCheckSeq != task.LastOperationSeq {
					continue
				}
				if _, err := recoverAcceptedReview(snap, *task, review); err != nil {
					return err
				}
				switch review.Verdict {
				case state.VerdictApproved:
					task.ReviewOpSeq = review.OpSeq
				case state.VerdictChangesRequested:
					task.State, task.Attempt, task.GateFailure = state.TaskCorrecting, "", ""
					task.GateOpSeqs, task.ReviewOpSeq, task.VerificationCheckout = nil, 0, ""
					task.HandoffResultSeq = review.ResultSeq
				case state.VerdictBlocked:
					task.State, task.BlockReason = state.TaskBlocked, "accepted review blocked the task"
				}
				changed = true
				break
			}
		}
	}
	if !changed {
		return nil
	}
	snap.Revision++
	return w.Save(snap)
}

func recoverAcceptedReview(snap state.Snapshot, task state.TaskState, evidence state.VerdictEvidence) (state.Result, error) {
	if evidence.OpSeq != evidence.ResultSeq || evidence.CheckoutCheckSeq <= evidence.ResultSeq ||
		!snap.ReferencesResult(evidence.ResultSeq) || !snap.ReferencesResult(evidence.CheckoutCheckSeq) {
		return state.Result{}, fmt.Errorf("controller: accepted review lacks its referenced checkout proof")
	}
	root, runID := snap.Approval.StateRoot, snap.RunID
	result, err := state.LoadResult(root, runID, evidence.ResultSeq)
	if err != nil {
		return state.Result{}, err
	}
	if result.TaskID != task.ID || result.TaskParent != task.TaskParent || result.Candidate != task.Candidate ||
		result.Attempt == "" || (task.Attempt != "" && result.Attempt != task.Attempt) ||
		result.Kind != state.OpReview || result.Cleanup != state.CleanupConfirmed {
		return state.Result{}, fmt.Errorf("controller: accepted review result does not match the checkpoint")
	}
	check, err := state.LoadResult(root, runID, evidence.CheckoutCheckSeq)
	if err != nil {
		return state.Result{}, err
	}
	if check.Kind != state.OpGit || check.Phase != "git:review-checkout" || !check.Passed || check.Cleanup != state.CleanupConfirmed ||
		check.TaskID != task.ID || check.TaskParent != result.TaskParent || check.Candidate != result.Candidate || check.Attempt != result.Attempt {
		return state.Result{}, fmt.Errorf("controller: checkout proof does not match the accepted review")
	}
	return result, nil
}

// restoreTaskState rehydrates the in-memory scheduler fields from durable
// task records and matching referenced results.
func restoreTaskState(snap state.Snapshot, st *scheduledTask) error {
	cur := taskSnapshot(&snap, st.task.ID)
	if cur == nil {
		return fmt.Errorf("controller: task %q is missing from durable state", st.task.ID)
	}
	if cur.HandoffResultSeq != 0 {
		index := slices.IndexFunc(snap.ReviewHistory, func(review state.VerdictEvidence) bool {
			return review.TaskID == cur.ID && review.ResultSeq == cur.HandoffResultSeq &&
				review.Verdict == state.VerdictChangesRequested && review.Candidate == cur.Candidate
		})
		if index < 0 {
			return fmt.Errorf("controller: correction handoff lacks a durable accepted verdict")
		}
		result, err := recoverAcceptedReview(snap, *cur, snap.ReviewHistory[index])
		if err != nil {
			return err
		}
		var detail struct {
			Verdict string  `json:"verdict"`
			Handoff Handoff `json:"handoff"`
		}
		if json.Unmarshal([]byte(result.Detail), &detail) != nil || detail.Verdict != "changes_requested" || !HandoffComplete(detail.Handoff) {
			return fmt.Errorf("controller: invalid durable correction handoff")
		}
		st.handoff = detail.Handoff
	}
	// A settled paid turn may have crashed before its separate seal intent.
	if (cur.State == state.TaskImplementing || cur.State == state.TaskCorrecting) && cur.Attempt != "" && cur.WaitReason == "integration_lane" {
		for _, seq := range snap.ResultRefs {
			if fmt.Sprintf("a%d", seq) != cur.Attempt {
				continue
			}
			result, err := state.LoadResult(snap.Approval.StateRoot, snap.RunID, seq)
			if err != nil {
				return err
			}
			if result.Kind == state.OpDevelop && result.TaskID == cur.ID && result.TaskParent == cur.TaskParent && result.Passed && result.Cleanup == state.CleanupConfirmed {
				st.ready = &runImplOut{record: InvocationRecord{Seq: seq, Passed: true}}
			}
		}
	}

	return nil
}

// restoreSealedCandidates provides the small entry point for
// already-sealed candidates: a durably successful developer turn resumes at
// its seal boundary without spending a second turn.
func restoreSealedCandidates(p *planExecution) error {
	snap := p.w.Snapshot()
	for _, id := range p.order {
		task := p.tasks[id]
		cur := taskSnapshot(&snap, id)
		if snap.PendingPublication != nil && snap.PendingPublication.TaskID == id {
			continue
		}
		if cur == nil || cur.Candidate == "" || cur.TaskParent == "" || cur.Attempt == "" {
			continue
		}
		if cur.State != state.TaskVerifying && cur.State != state.TaskReviewing {
			continue
		}
		runDir := state.RunDir(snap.Approval.StateRoot, snap.RunID)
		if err := proveRecoveredCandidate(snap, *cur, runDir); err != nil {
			return fmt.Errorf("controller: cannot recover candidate for %s: %w", id, err)
		}
		// Mark the sealed candidate ready for integration/verification.
		// The attempt string binds the exact anchored candidate.
		task.ready = &runImplOut{
			record:     InvocationRecord{Passed: true},
			candidate:  cur.Candidate,
			taskParent: cur.TaskParent,
			attempt:    cur.Attempt,
		}
		// Prefer the recorded phase and evidence over an in-memory queue:
		// an incomplete verification or review restarts at the ordered
		// gate suite unless a later transition already has complete
		// durable proof. The accept path reruns the full suite.
	}
	return nil
}

func reopenStore(snap state.Snapshot) (*workspace.Store, error) {
	runDir := state.RunDir(snap.Approval.StateRoot, snap.RunID)
	store, err := workspace.ReopenStore(runDir, snap.Approval.RepoRoot, snap.Approval.GitPath, snap.Approval.BaseCommit)
	if err != nil {
		return nil, fmt.Errorf("controller: cannot reopen private store: %v", err)
	}
	// Filesystem-only tip check while fenced; deeper checkout rechecks run
	// through the existing workspace helpers during continuation.
	if snap.ApprovedTip != "" {
		if err := workspace.CheckRecoveredApprovedTip(runDir, snap.Approval.RepoRoot, snap.ApprovedTip); err != nil {
			return nil, err
		}
	} else if err := workspace.CheckRecoveredApprovedTip(runDir, snap.Approval.RepoRoot, snap.Approval.BaseCommit); err != nil {
		return nil, err
	}
	return store, nil
}

func untouchedCreatedRun(snap state.Snapshot) bool {
	if snap.CurrentOperation != nil || len(snap.Operations) != 0 ||
		len(snap.ResultRefs) != 0 || snap.OpSeqHighWater != 0 || snap.ApprovedTip != "" {
		return false
	}
	for _, task := range snap.Tasks {
		if task.State != state.TaskPending || task.WorkspacePath != "" || task.LastOperationSeq != 0 ||
			task.Candidate != "" || task.Attempt != "" || task.TaskParent != "" {
			return false
		}
	}
	runDir := state.RunDir(snap.Approval.StateRoot, snap.RunID)
	for _, name := range []string{"git", "tasks"} {
		if _, err := os.Lstat(filepath.Join(runDir, name)); !os.IsNotExist(err) {
			return false
		}
	}
	results, err := os.ReadDir(state.ResultsDir(snap.Approval.StateRoot, snap.RunID))
	return err == nil && len(results) == 0
}

func resumeValidationResult(snap state.Snapshot) *validate.Result {
	a := snap.Approval
	return &validate.Result{
		PlanBytes: []byte(a.PlanBytes), ConfigBytes: []byte(a.ConfigBytes), PlanSHA256: a.PlanSHA256,
		ConfigSHA256: a.ConfigSHA256, Plan: a.Plan, Config: a.Config, RepoRoot: a.RepoRoot,
		BaseCommit: a.BaseCommit, ConfigPath: a.ConfigPath, StateRoot: a.StateRoot,
		GitPath: a.GitPath, GitSHA256: a.GitSHA256, DevPath: a.DevPath, DevSHA256: a.DevSHA256,
		RevPath: a.RevPath, RevSHA256: a.RevSHA256, GatePaths: append([]string(nil), a.GatePaths...),
		GateSHA256: append([]string(nil), a.GateSHA256...), ApprovalDigest: a.Digest,
		TaskOrder: append([]string(nil), a.TaskOrder...),
	}
}

// resumePendingPublication reuses only the exact, attested old-tip transaction.
func resumePendingPublication(p *planExecution) error {
	snap := p.w.Snapshot()
	op := snap.PendingPublication
	if op == nil {
		return nil
	}
	if err := validateRecoveredPublication(snap, op); err != nil {
		return err
	}
	if err := workspace.CheckRecoveredCandidate(state.RunDir(snap.Approval.StateRoot, snap.RunID), snap.Approval.RepoRoot, op.TaskID, op.Attempt, op.Candidate); err != nil {
		return err
	}
	task := p.tasks[op.TaskID]
	task.clock.startTask()
	defer task.clock.stopTask()
	if task.clock.remainingTask(p.limits) <= 0 || task.clock.remainingRun(p.limits) <= 0 {
		cur := taskSnapshot(&snap, op.TaskID)
		cur.State, cur.BlockReason = state.TaskBlocked, "limit_reached: active budget exhausted before publication"
		snap.PendingPublication = nil
		return p.save(snap)
	}
	return publishApproved(p.ctx, p.w, p.store, task.task, op.TaskID, op.Candidate, op.TaskParent,
		op.GateOpSeqs, *op.ReviewOpSeq, op.Attempt, task.clock, p.env)
}
