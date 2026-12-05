package controller

import (
	"errors"
	"fmt"
	"os"
	"slices"
	"strings"

	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/workspace"
)

// ReconcilePlan records only evidence that survives a controller
// interruption. It starts no commands, sends no signals, and leaves the run
// paused. Missing cleanup or publication proof keeps the root fenced.
func ReconcilePlan(root, runID string) (state.Snapshot, error) {
	w, err := state.Acquire(root, runID)
	if err != nil {
		return state.Snapshot{}, err
	}
	defer w.Close()
	return reconcileHeld(w)
}

// reconcileHeld performs the writer-held portion of ReconcilePlan. The
// caller must already hold the state-root writer through reconciliation.
// It preserves transaction-first ref resolution and reconciles
// sequence-addressed operations deterministically across both
// CurrentOperation and Operations.
func reconcileHeld(w *state.Writer) (state.Snapshot, error) {
	initial := w.Snapshot()
	switch initial.RunStatus {
	case state.RunRunning, state.RunPaused:
	default:
		return initial, nil
	}
	root := initial.Approval.StateRoot
	runID := initial.RunID
	runDir := state.RunDir(root, runID)
	ops := append([]*state.Operation{}, initial.Operations...)
	if initial.CurrentOperation != nil {
		// Publication may already have changed the ref. Resolve that
		// transition before using the ref to corroborate other results.
		ops = append([]*state.Operation{initial.CurrentOperation}, ops...)
	}
	// Resolve publication transactions before other results whose evidence
	// depends on the approved ref; otherwise preserve operation sequence order.
	changesRef := func(op *state.Operation) bool {
		return op.Kind == state.OpPublish && op.ExpectedNew != "" && op.ExpectedNew != op.ExpectedOld &&
			workspace.CheckRecoveredApprovedTip(runDir, initial.Approval.RepoRoot, op.ExpectedNew) == nil
	}
	slices.SortFunc(ops, func(a, b *state.Operation) int {
		if changesRef(a) != changesRef(b) {
			if changesRef(a) {
				return -1
			}
			return 1
		}
		if a.Seq < b.Seq {
			return -1
		}
		if a.Seq > b.Seq {
			return 1
		}
		return 0
	})
	var unresolved []*state.Operation
	sharedFault := false
	// v1 single-task snapshots may omit the top-level approved tip and the
	// task attempt. Corroborate the base with the pinned approval and the
	// private ref evidence, and recover the attempt from the matching
	// referenced, cleanup-confirmed seal result and its exact anchor
	// binding before reconciling operations.
	if err := backfillMissingTipAndAttempt(w, root, runID, runDir); err != nil {
		return w.Snapshot(), err
	}
	for _, op := range ops {
		snap := w.Snapshot()
		result, err := state.LoadResult(root, runID, op.Seq)
		if errors.Is(err, os.ErrNotExist) && op.Kind == state.OpPublish {
			// The final Git child can be durable before the controller
			// has written the operation result. Its commit acknowledgement
			// proves more than an observed ref value or a zero exit alone.
			if receipt, ok := publicationReceipt(snap, runDir, op); ok {
				if err := w.StoreResult(receipt); err != nil {
					return w.Snapshot(), err
				}
				result, err = receipt, nil
			}
		}
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return w.Snapshot(), err
		}
		if publicationAcknowledged(op) && (workspace.CheckRecoveredApprovedTip(runDir, snap.Approval.RepoRoot, op.ExpectedNew) != nil ||
			(err == nil && !result.Passed)) {
			sharedFault = true
			unresolved = append(unresolved, op)
			continue
		}
		if err == nil && (op.AttestedAction != "" || result.Phase == "attested-interruption") {
			sharedFault = sharedFault || checkSharedEvidence(w, runDir, op, true) != nil
			unresolved = append(unresolved, op)
			continue
		}
		if errors.Is(err, os.ErrNotExist) {
			if checkSharedEvidence(w, runDir, op, true) != nil {
				sharedFault = true
			}
			unresolved = append(unresolved, op)
			continue
		}
		if task := taskSnapshot(&snap, op.TaskID); task != nil && task.State == state.TaskApproved {
			sharedFault = true
			unresolved = append(unresolved, op)
			continue
		}
		if result.Cleanup == state.CleanupUncertain {
			sharedFault = sharedFault || checkSharedEvidence(w, runDir, op, true) != nil
			if !snap.ReferencesResult(op.Seq) {
				if err := recoverUncertainResult(w, snap, op, result); err != nil {
					return w.Snapshot(), err
				}
			}
			unresolved = append(unresolved, w.Snapshot().FindOperation(op.Seq))
			continue
		}
		expected := snap.ApprovedTip
		if op.Kind == state.OpPublish && result.Passed {
			expected = op.ExpectedNew
		}
		if expected == "" && op.Kind == state.OpGit && op.TaskID == "" && result.Phase == "git:init" && result.Passed {
			expected = snap.Approval.BaseCommit
		}
		// v1 snapshots without a top-level approved tip fall back to the
		// pinned base for the first corroboration. The private ref must
		// still match the expected tip.
		if expected == "" {
			expected = snap.Approval.BaseCommit
		}
		if expected == "" || workspace.CheckRecoveredApprovedTip(runDir, snap.Approval.RepoRoot, expected) != nil ||
			workspace.CheckRecoveredBase(runDir, snap.Approval.RepoRoot, snap.Approval.BaseCommit) != nil {
			sharedFault = true
			unresolved = append(unresolved, op)
			continue
		}
		if (op.Kind == state.OpPublish && result.Passed) || candidateTransition(result) != "" {
			if err := workspace.CheckRecoveredCandidate(runDir, snap.Approval.RepoRoot, op.TaskID, result.Attempt, result.Candidate); err != nil {
				sharedFault = true
				unresolved = append(unresolved, op)
				continue
			}
		}
		if err := checkRecoveryVerificationSetup(snap, runDir, op, result.Passed); err != nil {
			sharedFault = true
			unresolved = append(unresolved, op)
			continue
		}
		if result.Passed && result.Detail == "prepare developer checkout" {
			task := taskSnapshot(&snap, op.TaskID)
			if task == nil {
				return w.Snapshot(), fmt.Errorf("controller: workspace result has no task binding")
			}
			if generation, ok := interruptedDeveloperCreation(task, op); ok {
				if _, exists, err := workspace.RecoverDeveloperCreation(runDir, snap.Approval.RepoRoot, task.ID, generation, op.TaskParent); err != nil || !exists {
					sharedFault = true
					unresolved = append(unresolved, op)
					continue
				}
			}
		}
		if reviewCheckoutPrepared(result) {
			task := taskSnapshot(&snap, op.TaskID)
			if task == nil || task.State != state.TaskReviewing || !reviewCheckoutMatches(result, *task) ||
				workspace.VerifyRecoveredReview(runDir, snap.Approval.RepoRoot, result.TaskID, result.Candidate) != nil {
				sharedFault = true
				unresolved = append(unresolved, op)
				continue
			}
		}
		if op.Kind == state.OpPublish && result.Passed && validateRecoveredPublication(snap, op) != nil {
			sharedFault = true
			unresolved = append(unresolved, op)
			continue
		}
		if err := recoverResult(w, snap, op, result, expected); err != nil {
			return w.Snapshot(), err
		}
	}
	snap := w.Snapshot()
	if pending := snap.PendingPublication; pending != nil {
		sharedFault = sharedFault || checkSharedEvidence(w, runDir, pending, false) != nil
	}
	if snap.ApprovedTip != "" && len(unresolved) == 0 {
		sharedFault = sharedFault || workspace.CheckRecoveredApprovedTip(runDir, snap.Approval.RepoRoot, snap.ApprovedTip) != nil ||
			workspace.CheckRecoveredBase(runDir, snap.Approval.RepoRoot, snap.Approval.BaseCommit) != nil
	}
	if !sharedFault && len(unresolved) == 0 {
		for i := range snap.Tasks {
			task := &snap.Tasks[i]
			if task.State == state.TaskApproved || task.State == state.TaskBlocked {
				continue
			}
			if task.WorkspacePath != "" && workspace.VerifyRecoveredWorkspace(runDir, snap.Approval.RepoRoot, task.ID,
				task.WorktreeGeneration, task.WorkspacePath) != nil {
				sharedFault = true
				break
			}
			if (task.State == state.TaskVerifying || task.State == state.TaskReviewing) &&
				(snap.PendingPublication == nil || snap.PendingPublication.TaskID != task.ID) {
				if err := proveRecoveredCandidate(snap, *task, runDir); err != nil {
					sharedFault = true
					break
				}
			}
			if task.State == state.TaskReviewing {
				if err := restoreReviewCheckout(snap, task, runDir); err != nil {
					sharedFault = true
					break
				}
			}
		}
	}
	snap.RecoveryIntegrityHold = sharedFault
	if len(unresolved) != 0 {
		recordRecoveryDebit(&snap, unresolved)
	}
	if !isPendingStop(snap) && (len(unresolved) != 0 || sharedFault) {
		snap.StopReason = "reconciliation_required: operation cleanup or Git effects remain unresolved"
	}
	if snap.StopReason == "" {
		snap.StopReason = "execution interrupted; durable results reconciled"
	}
	snap.RunStatus = state.RunPaused
	snap.Revision++
	if err := w.Save(snap); err != nil {
		return w.Snapshot(), err
	}
	return w.Snapshot(), nil
}

// Keep an orphan uncertain result immutable and fenced while installing
// its observation and cleanup state exactly once.
func recoverUncertainResult(w *state.Writer, snap state.Snapshot, op *state.Operation, result state.Result) error {
	if op.PID > 0 && (op.PID != result.PID || op.PGID != result.PGID) {
		return fmt.Errorf("controller: recovered process identity differs for operation %d", op.Seq)
	}
	if err := w.ReconcileResult(op.Seq); err != nil {
		return err
	}
	target := snap.FindOperation(op.Seq)
	target.State, target.Cleanup, target.CleanupDetail = state.OpCompleted, result.Cleanup, result.CleanupDetail
	target.SessionID = result.SessionID
	snap.ResultRefs = append(snap.ResultRefs, op.Seq)
	if err := recordRecoveredObservation(&snap, op, result); err != nil {
		return err
	}
	if task := taskSnapshot(&snap, op.TaskID); task != nil {
		task.LastOperationSeq = max(task.LastOperationSeq, op.Seq)
	}
	markUncertain(&snap, op, result.DurationMs, true)
	snap.Revision++
	return w.Save(snap)
}

func recoverResult(w *state.Writer, snap state.Snapshot, op *state.Operation, result state.Result, expected string) error {
	if op.PID > 0 && (op.PID != result.PID || op.PGID != result.PGID) {
		return fmt.Errorf("controller: recovered process identity differs for operation %d", op.Seq)
	}
	if op.Kind == state.OpPublish && result.Passed {
		if err := recoverPublication(&snap, op, result); err != nil {
			return err
		}
	}
	if snap.ApprovedTip == "" {
		snap.ApprovedTip = expected
	}
	if !snap.ReferencesResult(op.Seq) {
		if err := w.ReconcileResult(op.Seq); err != nil {
			return err
		}
		snap.ResultRefs = append(snap.ResultRefs, op.Seq)
		if err := recordRecoveredObservation(&snap, op, result); err != nil {
			return err
		}
	}
	applyCandidateResult(&snap, result)
	if task := taskSnapshot(&snap, op.TaskID); task != nil {
		if op.VerificationCheckout != "" && result.Passed {
			task.VerificationCheckout = op.VerificationCheckout
		}
		if reviewCheckoutPrepared(result) {
			task.ReviewHead = result.Candidate
		}
		if result.Passed && result.Detail == "prepare developer checkout" {
			if err := adoptDeveloperCreation(&snap, task, op); err != nil {
				return err
			}
		}
		task.LastOperationSeq = max(task.LastOperationSeq, op.Seq)
	}
	if snap.CurrentOperation != nil && snap.CurrentOperation.Seq == op.Seq {
		snap.CurrentOperation = nil
	} else {
		snap.Operations = slices.DeleteFunc(snap.Operations, func(active *state.Operation) bool {
			return active.Seq == op.Seq
		})
	}
	// Clearing the final operation must not expose a launchable snapshot
	// before reconciliation checks the other recorded workspaces.
	snap.RecoveryIntegrityHold = true
	snap.Revision++
	return w.Save(snap)
}

func reviewCheckoutPrepared(result state.Result) bool {
	return result.Kind == state.OpGit && result.Phase == "git" && result.Detail == "review checkout ready" &&
		result.Passed && result.Cleanup == state.CleanupConfirmed && result.Candidate != "" && result.Attempt != ""
}

func reviewCheckoutMatches(result state.Result, task state.TaskState) bool {
	return result.TaskID == task.ID && result.Attempt == task.Attempt &&
		result.TaskParent == task.TaskParent && result.Candidate == task.Candidate
}

func restoreReviewCheckout(snap state.Snapshot, task *state.TaskState, runDir string) error {
	for i := len(snap.ResultRefs) - 1; i >= 0; i-- {
		result, err := state.LoadResult(snap.Approval.StateRoot, snap.RunID, snap.ResultRefs[i])
		if err != nil {
			return err
		}
		if !reviewCheckoutPrepared(result) || !reviewCheckoutMatches(result, *task) {
			continue
		}
		if err := workspace.VerifyRecoveredReview(runDir, snap.Approval.RepoRoot, task.ID, result.Candidate); err != nil {
			return err
		}
		task.ReviewHead = result.Candidate
		break
	}
	return nil
}

func recoverPublication(snap *state.Snapshot, op *state.Operation, result state.Result) error {
	if err := validateRecoveredPublication(*snap, op); err != nil {
		return err
	}
	cur := taskSnapshot(snap, op.TaskID)
	cur.State, cur.Summary = state.TaskApproved, result.Detail
	cur.WaitReason = ""
	snap.ApprovedTip = op.ExpectedNew
	return nil
}

func validateRecoveredPublication(snap state.Snapshot, op *state.Operation) error {
	cur := taskSnapshot(&snap, op.TaskID)
	if cur == nil || cur.State != state.TaskReviewing || op.ReviewOpSeq == nil || snap.ApprovedTip != op.ExpectedOld ||
		!slices.Equal(cur.GateOpSeqs, op.GateOpSeqs) || cur.ReviewOpSeq != *op.ReviewOpSeq ||
		op.TaskParent != op.ExpectedOld || op.Candidate != op.ExpectedNew || cur.Attempt != op.Attempt ||
		cur.Candidate != op.Candidate || cur.TaskParent != op.TaskParent {
		return fmt.Errorf("controller: publication %d is missing the exact task and candidate binding", op.Seq)
	}
	for _, task := range snap.Approval.Plan.Tasks {
		if task.ID == op.TaskID {
			return checkPublicationEvidence(snap, task, op.TaskID, op.Candidate, op.TaskParent, op.GateOpSeqs, *op.ReviewOpSeq, op.Attempt)
		}
	}
	return fmt.Errorf("controller: publication %d refers to an unknown approved task", op.Seq)
}

func publicationReceipt(snap state.Snapshot, runDir string, op *state.Operation) (state.Result, bool) {
	children := op.GitProcesses
	if op.State != state.OpStarted || !publicationAcknowledged(op) {
		return state.Result{}, false
	}
	if validateRecoveredPublication(snap, op) != nil ||
		workspace.CheckRecoveredApprovedTip(runDir, snap.Approval.RepoRoot, op.ExpectedNew) != nil ||
		workspace.CheckRecoveredCandidate(runDir, snap.Approval.RepoRoot, op.TaskID, op.Attempt, op.Candidate) != nil {
		return state.Result{}, false
	}
	detail := "published"
	if op.ExpectedOld == op.ExpectedNew {
		detail = "approved without changes"
	}
	return state.Result{
		Version: state.SnapshotVersion, Seq: op.Seq, RunID: snap.RunID, Kind: state.OpPublish,
		TaskID: op.TaskID, TaskParent: op.TaskParent, Candidate: op.Candidate, Attempt: op.Attempt,
		Passed: true, Phase: "publish", Detail: detail, GitProcesses: children,
		Cleanup: state.CleanupConfirmed, CleanupDetail: children[len(children)-1].CleanupDetail,
		DurationMs: max(0, taskSnapshot(&snap, op.TaskID).ActiveMs-op.TaskActiveAtIntentMs),
	}, true
}

func publicationAcknowledged(op *state.Operation) bool {
	children := op.GitProcesses
	return op.Kind == state.OpPublish && len(children) != 0 && children[len(children)-1].RefTransactionCommitted
}

func recordRecoveredObservation(snap *state.Snapshot, op *state.Operation, result state.Result) error {
	task := taskSnapshot(snap, op.TaskID)
	if op.Paid && result.PID > 0 {
		if result.UsageSession != "" || result.UsageSnapshot != nil || len(result.UsageSteps) != 0 {
			if err := applyResultUsage(snap, result, op.Role, result.Phase, result.Model, result.DurationMs); err != nil {
				return err
			}
		} else {
			addUsage(snap, op.Role, result.InputTokens, result.OutputTokens, result.CachedTokens)
		}
	}
	if task != nil {
		task.ActiveMs = max(task.ActiveMs, op.TaskActiveAtIntentMs+result.DurationMs)
	}
	snap.RunActiveMs = max(snap.RunActiveMs, op.RunActiveAtIntentMs+result.DurationMs)
	switch op.Kind {
	case state.OpDevelop:
		recordImplSession(snap.Sessions, result.SessionID)
		if task != nil && result.Passed && result.Cleanup == state.CleanupConfirmed {
			task.Attempt = fmt.Sprintf("a%d", op.Seq)
			task.WaitReason = "integration_lane"
		}
	case state.OpReview:
		recordReviewSession(snap.Sessions, result.SessionID)
	case state.OpVerify:
		snap.GateHistory = append(snap.GateHistory, state.GateEvidence{
			OpSeq: op.Seq, TaskID: op.TaskID, GateName: strings.TrimPrefix(result.Phase, "verify:"),
			Passed: result.Passed, ResultSeq: op.Seq,
		})
	}
	return nil
}

func recordRecoveryDebit(snap *state.Snapshot, unresolved []*state.Operation) {
	var runDebit int64
	for _, op := range unresolved {
		// A completed uncertain operation was debited when its result
		// was committed. An interrupted intent is charged once here.
		if op.Seq <= snap.RecoveryAccountedSeq || op.State == state.OpCompleted {
			continue
		}
		snap.RunActiveIncomplete = true
		runElapsed := max(0, snap.RunActiveMs-op.RunActiveAtIntentMs)
		runDebit = max(runDebit, max(0, op.InFlightAllowanceMs-runElapsed))
		if task := taskSnapshot(snap, op.TaskID); task != nil {
			task.ActiveIncomplete = true
			taskElapsed := max(0, task.ActiveMs-op.TaskActiveAtIntentMs)
			task.UncertainBudgetMs += max(0, op.InFlightAllowanceMs-taskElapsed)
		}
		if op.Paid {
			usage := snap.Usage[op.Role]
			usage.Incomplete = true
			snap.Usage[op.Role] = usage
			if op.Native != nil && op.Native.ResumeID != "" {
				if cursor, ok := snap.UsageBaselines[op.Native.ResumeID]; ok && cursor.CursorVerified && cursor.ThreadSessionID == op.Native.ResumeID {
					cursor.Unattributed = true
					cursor.InterruptionTask = op.TaskID
					cursor.InterruptionKind = "process"
					cursor.InterruptionReason = "paid resume interrupted before usage result was durable"
					snap.UsageBaselines[op.Native.ResumeID] = cursor
				}
			}
		}
	}
	// Uncertainty recorded just before the same crash overlaps the run's
	// last active interval too. Keep the longest remaining allowance.
	snap.UncertainBudgetMs = max(snap.UncertainBudgetMs, snap.RunDebitAtStartMs+runDebit)
	snap.RecoveryAccountedSeq = snap.OpSeqHighWater
}

// backfillMissingTipAndAttempt covers v1 single-task snapshots that omit
// the top-level approved tip or the task attempt. It corroborates the base
// with the pinned approval and private ref evidence, and recovers the
// attempt from the matching referenced, cleanup-confirmed seal result and
// its exact anchor binding. Consistent evidence is required; otherwise the
// hold is retained for the main reconciliation pass.
func proveRecoveredCandidate(snap state.Snapshot, task state.TaskState, runDir string) error {
	if task.TaskParent == "" {
		return fmt.Errorf("controller: candidate has no durable parent")
	}
	if err := workspace.CheckRecoveredCandidate(runDir, snap.Approval.RepoRoot, task.ID, task.Attempt, task.Candidate); err != nil {
		return err
	}
	for i := len(snap.ResultRefs) - 1; i >= 0; i-- {
		r, err := state.LoadResult(snap.Approval.StateRoot, snap.RunID, snap.ResultRefs[i])
		if err != nil {
			return err
		}
		if candidateTransition(r) != "" && r.TaskID == task.ID && r.Attempt == task.Attempt &&
			r.Candidate == task.Candidate && r.TaskParent == task.TaskParent {
			return nil
		}
	}
	return fmt.Errorf("controller: candidate has no matching referenced seal or integration")
}

func backfillMissingTipAndAttempt(w *state.Writer, root, runID, runDir string) error {
	snap := w.Snapshot()
	needsTip := snap.ApprovedTip == ""
	needsAttempt := false
	for _, t := range snap.Tasks {
		if t.Attempt == "" {
			needsAttempt = true
			break
		}
	}
	if !needsTip && !needsAttempt {
		return nil
	}
	// Corroborate the base with the pinned approval and private ref.
	if needsTip {
		if snap.Approval.BaseCommit == "" {
			return nil
		}
		if workspace.CheckRecoveredApprovedTip(runDir, snap.Approval.RepoRoot, snap.Approval.BaseCommit) != nil {
			return nil
		}
		next := w.Snapshot()
		next.ApprovedTip = next.Approval.BaseCommit
		next.Revision++
		if err := w.Save(next); err != nil {
			return err
		}
		snap = w.Snapshot()
	}
	if !needsAttempt {
		return nil
	}
	// Only the interrupted candidate can supply the missing v1 attempt.
	// An unrelated historical seal, even with the same commit, supplies no proof.
	next := w.Snapshot()
	changed := false
	for i := range next.Tasks {
		task := &next.Tasks[i]
		if task.Attempt != "" || task.Candidate == "" || task.TaskParent == "" ||
			(task.State != state.TaskReviewing && task.State != state.TaskVerifying) {
			continue
		}
		var expectedAttempt string
		consistent := true
		for _, op := range append([]*state.Operation{next.CurrentOperation}, next.Operations...) {
			if op == nil || op.TaskID != task.ID || op.Candidate != task.Candidate || op.Attempt == "" {
				continue
			}
			if expectedAttempt != "" && expectedAttempt != op.Attempt {
				consistent = false
				break
			}
			expectedAttempt = op.Attempt
		}
		if !consistent {
			continue
		}
		var boundAttempt string
		var sealSeq uint64
		for _, seq := range next.ResultRefs {
			result, err := state.LoadResult(root, runID, seq)
			if err != nil {
				return err
			}
			if candidateTransition(result) == "" || result.TaskID != task.ID ||
				result.TaskParent != task.TaskParent || result.Candidate != task.Candidate ||
				(expectedAttempt != "" && result.Attempt != expectedAttempt) {
				continue
			}
			if boundAttempt != "" && boundAttempt != result.Attempt {
				consistent = false
				break
			}
			boundAttempt, sealSeq = result.Attempt, seq
		}
		if !consistent || boundAttempt == "" ||
			workspace.CheckRecoveredCandidate(runDir, next.Approval.RepoRoot, task.ID, boundAttempt, task.Candidate) != nil {
			continue
		}
		task.Attempt = boundAttempt
		task.LastOperationSeq = max(task.LastOperationSeq, sealSeq)
		changed = true
	}
	if changed {
		next.Revision++
		return w.Save(next)
	}
	return nil
}
