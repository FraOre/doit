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
	initial := w.Snapshot()
	switch initial.RunStatus {
	case state.RunRunning, state.RunPaused:
	default:
		return initial, nil
	}
	root = initial.Approval.StateRoot
	runDir := state.RunDir(root, runID)
	ops := append([]*state.Operation{}, initial.Operations...)
	if initial.CurrentOperation != nil {
		// Publication may already have changed the ref. Resolve that
		// transition before using the ref to corroborate other results.
		ops = append([]*state.Operation{initial.CurrentOperation}, ops...)
	}
	var unresolved []*state.Operation
	for _, op := range ops {
		result, err := state.LoadResult(root, runID, op.Seq)
		switch {
		case errors.Is(err, os.ErrNotExist), err == nil && result.Cleanup != state.CleanupConfirmed:
			unresolved = append(unresolved, op)
			continue
		case err != nil:
			return w.Snapshot(), err
		}
		snap := w.Snapshot()
		expected := snap.ApprovedTip
		if op.Kind == state.OpPublish && result.Passed {
			expected = op.ExpectedNew
		}
		if expected == "" && op.Kind == state.OpGit && op.TaskID == "" && result.Phase == "git:init" && result.Passed {
			expected = snap.Approval.BaseCommit
		}
		if expected == "" || workspace.CheckRecoveredApprovedTip(runDir, snap.Approval.RepoRoot, expected) != nil {
			unresolved = append(unresolved, op)
			continue
		}
		if err := recoverResult(w, snap, op, result, expected); err != nil {
			return w.Snapshot(), err
		}
	}
	snap := w.Snapshot()
	if snap.ApprovedTip != "" && len(unresolved) == 0 {
		if err := workspace.CheckRecoveredApprovedTip(runDir, snap.Approval.RepoRoot, snap.ApprovedTip); err != nil {
			// A ref-only hold is durable even if every child settled.
			nextSeq := snap.OpSeqHighWater + 1
			snap.CurrentOperation = &state.Operation{
				Seq: nextSeq, Kind: state.OpGit, TaskParent: snap.ApprovedTip, State: state.OpIntended,
			}
			snap.StopReason = "approved tip integrity: " + shortMsg(err)
		}
	}
	if len(unresolved) != 0 {
		recordRecoveryDebit(&snap, unresolved)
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
		recordRecoveredObservation(&snap, op, result)
	}
	if snap.CurrentOperation != nil && snap.CurrentOperation.Seq == op.Seq {
		snap.CurrentOperation = nil
	} else {
		snap.Operations = slices.DeleteFunc(snap.Operations, func(active *state.Operation) bool {
			return active.Seq == op.Seq
		})
	}
	snap.Revision++
	return w.Save(snap)
}

func recoverPublication(snap *state.Snapshot, op *state.Operation, result state.Result) error {
	cur := taskSnapshot(snap, op.TaskID)
	if cur == nil || op.ReviewOpSeq == nil || snap.ApprovedTip != op.ExpectedOld ||
		op.TaskParent != op.ExpectedOld || op.Candidate != op.ExpectedNew || cur.Attempt != op.Attempt ||
		cur.Candidate != op.Candidate || cur.TaskParent != op.TaskParent {
		return fmt.Errorf("controller: publication %d is missing the exact task and candidate binding", op.Seq)
	}
	for _, task := range snap.Approval.Plan.Tasks {
		if task.ID == op.TaskID {
			if err := checkPublicationEvidence(*snap, task, op.TaskID, op.Candidate, op.TaskParent, op.GateOpSeqs, *op.ReviewOpSeq, op.Attempt); err != nil {
				return err
			}
			cur.State, cur.Summary = state.TaskApproved, result.Detail
			snap.ApprovedTip = op.ExpectedNew
			return nil
		}
	}
	return fmt.Errorf("controller: publication %d refers to an unknown approved task", op.Seq)
}

func recordRecoveredObservation(snap *state.Snapshot, op *state.Operation, result state.Result) {
	task := taskSnapshot(snap, op.TaskID)
	if op.Paid && result.PID > 0 {
		addUsage(snap, op.Role, result.InputTokens, result.OutputTokens, result.CachedTokens)
	}
	if task != nil {
		task.ActiveMs = max(task.ActiveMs, op.TaskActiveAtIntentMs+result.DurationMs)
	}
	snap.RunActiveMs = max(snap.RunActiveMs, op.RunActiveAtIntentMs+result.DurationMs)
	switch op.Kind {
	case state.OpDevelop:
		recordImplSession(snap.Sessions, result.SessionID)
		if task != nil && result.Passed {
			task.Attempt = fmt.Sprintf("a%d", op.Seq)
		}
	case state.OpReview:
		recordReviewSession(snap.Sessions, result.SessionID)
	case state.OpGit:
		if task != nil && result.Passed && result.Attempt != "" && result.Candidate != "" {
			switch result.Detail {
			case "sealed", "integrate candidate":
				task.Attempt, task.Candidate = result.Attempt, result.Candidate
				task.TaskParent, task.State = result.TaskParent, state.TaskVerifying
			}
		}
	case state.OpVerify:
		snap.GateHistory = append(snap.GateHistory, state.GateEvidence{
			OpSeq: op.Seq, TaskID: op.TaskID, GateName: strings.TrimPrefix(result.Phase, "verify:"),
			Passed: result.Passed, ResultSeq: op.Seq,
		})
	}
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
		}
	}
	// Uncertainty recorded just before the same crash overlaps the run's
	// last active interval too. Keep the longest remaining allowance.
	snap.UncertainBudgetMs = max(snap.UncertainBudgetMs, runDebit)
	snap.RecoveryAccountedSeq = snap.OpSeqHighWater
}
