package controller

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/FraOre/doit/internal/process"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/workspace"
)

func (p *planExecution) prepareWorkspace(id string, task *scheduledTask) (bool, error) {
	if !p.verifyTip() {
		return false, p.err
	}
	snap := p.w.Snapshot()
	cur := taskSnapshot(&snap, id)
	if cur.WorkspacePath != "" && cur.WorktreeParent == cur.TaskParent {
		return true, nil
	}
	parent, generation := snap.ApprovedTip, ""
	correction := cur.WorkspacePath != ""
	if correction {
		parent, generation = cur.TaskParent, fmt.Sprintf("w%d", snap.OpSeqHighWater+1)
	}
	var path string
	ok, err := p.gitStep(task.clock, id, parent, cur.Candidate, "", "prepare developer checkout", func(ctx context.Context) (string, error) {
		var err error
		if correction {
			path, err = p.store.PrepareCorrection(ctx, id, generation, parent, cur.Candidate, p.env)
		} else {
			path, err = p.store.PrepareDevAt(ctx, id, generation, parent, p.env)
		}
		return cur.Candidate, err
	})
	if err != nil || !ok {
		return false, err
	}
	snap = p.w.Snapshot()
	cur = taskSnapshot(&snap, id)
	cur.WorkspacePath, cur.WorktreeGeneration, cur.WorktreeParent, cur.TaskParent = path, generation, parent, parent
	if cur.State == state.TaskPending {
		cur.State = state.TaskImplementing
		cur.RememberedParent = parent
		cur.WaitReason = ""
		cur.ActivatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	}
	return true, p.save(snap)
}

func (p *planExecution) gitStep(clock *activeClocks, id, parent, candidate, attempt, phase string, work func(context.Context) (string, error)) (bool, error) {
	seq, err := runGitIntent(p.w, id, parent, candidate, attempt, clock)
	if err != nil {
		return false, err
	}
	start := time.Now()
	ctx, cancel, git := clock.gitContext(p.ctx, p.w, p.limits)
	resultCandidate, err := work(ctx)
	expired := ctx.Err() == context.DeadlineExceeded
	cancel()
	if git.err != nil {
		return false, git.err
	}
	detail := phase
	if err != nil {
		detail += ": " + shortMsg(err)
	}
	cleanup, _ := gitCleanup(p.w)
	if cleanup == state.CleanupConfirmed && (errors.Is(err, workspace.ErrPublicationUncertain) || errors.Is(err, workspace.ErrApprovedTipChanged)) {
		p.integrityHold("Git integrity: " + detail)
		return false, nil
	}
	if saveErr := completeGitIntent(p.w, seq, id, parent, resultCandidate, detail, time.Since(start).Milliseconds(), err == nil, clock); saveErr != nil {
		return false, saveErr
	}
	if p.store.ExecutionUncertain() {
		p.integrityHold("process_uncertain: " + detail)
		return false, nil
	}
	if p.ctx.Err() != nil {
		return false, nil
	}
	if err != nil {
		switch {
		case expired:
			detail = "limit_reached: active budget exhausted during " + phase
		case errors.Is(err, workspace.ErrIntegrationConflict):
			detail = "integration_conflict: " + shortMsg(err)
		}
		return false, p.block(id, detail)
	}
	return true, nil
}

func (p *planExecution) accept(id string, task *scheduledTask) error {
	// Sealing and integration can overlap implementation. The gate barrier
	// begins once the exact candidate has been anchored.
	task.clock.startTask()
	ready := task.ready
	task.ready = nil
	alreadySealed := ready.candidate != ""
	snap := p.w.Snapshot()
	args := p.implementationArgs(&snap, task)
	if !p.verifyTip() {
		task.clock.stopTask()
		return p.err
	}
	cur := taskSnapshot(&snap, id)
	if alreadySealed && cur.State == state.TaskReviewing && cur.ReviewOpSeq != 0 &&
		cur.TaskParent == snap.ApprovedTip && len(p.running) == 0 {
		defer task.clock.stopTask()
		return publishApproved(p.ctx, p.w, p.store, task.task, id, cur.Candidate, cur.TaskParent,
			cur.GateOpSeqs, cur.ReviewOpSeq, cur.Attempt, task.clock, p.env)
	}
	out := ready
	var err error
	if !alreadySealed {
		out, err = sealImplementation(p.ctx, args, ready.record.Seq, taskSnapshot(&snap, id).TaskParent, ready)
	}
	if err != nil || p.ctx.Err() != nil {
		task.clock.stopTask()
		return err
	}
	if out.uncertain {
		task.clock.stopTask()
		p.integrityHold("process_uncertain: " + out.diagnostics)
		return nil
	}
	if out.launchFailed {
		task.clock.stopTask()
		return p.correct(id, out.diagnostics, 0)
	}
	snap = p.w.Snapshot()
	task.handoff = Handoff{}
	if out.taskParent != snap.ApprovedTip {
		if ok, err := p.integrate(id, task, snap.ApprovedTip); err != nil || !ok {
			task.clock.stopTask()
			return err
		}
	}
	task.clock.stopTask()
	if len(p.running) > 0 {
		snap = p.w.Snapshot()
		taskSnapshot(&snap, id).WaitReason = "gate_barrier"
		if err := p.save(snap); err != nil {
			return err
		}
	}
	p.drain()
	if err := p.collect(); err != nil {
		return err
	}
	if p.checkControls() || p.hold != "" || p.ctx.Err() != nil {
		return p.err
	}
	if !p.verifyTip() {
		return p.err
	}
	task.clock.startTask()
	snap = p.w.Snapshot()
	cur = taskSnapshot(&snap, id)
	candidate, parent, attempt := cur.Candidate, cur.TaskParent, cur.Attempt
	gates, err := runGateSuite(p.ctx, &runGateArgs{
		w: p.w, store: p.store, runner: process.New(), task: task.task, taskID: id,
		candidate: candidate, taskParent: parent, attempt: attempt, parentEnv: p.env,
		clocks: task.clock, gateOffset: task.gateOffset, freshCheckout: alreadySealed,
	})
	task.clock.stopTask()
	if err != nil {
		return err
	}
	p.invocations = append(p.invocations, gates.records...)
	if gates.uncertain {
		p.integrityHold("process_uncertain: " + gates.failureDetail)
		return nil
	}
	if p.hold != "" || p.ctx.Err() != nil {
		return nil
	}
	if !gates.passed {
		switch {
		case gates.blocked || task.clock.remainingTask(p.limits) <= 0 || p.clock.remainingRun(p.limits) <= 0:
			return p.block(id, gates.failureDetail)
		default:
			return p.correct(id, gates.failureDetail, 0)
		}
	}
	snap = p.w.Snapshot()
	cur = taskSnapshot(&snap, id)
	cur.GateOpSeqs, cur.State = gates.gateSeqs, state.TaskReviewing
	if err := p.save(snap); err != nil {
		return err
	}
	return p.review(id, task, candidate, parent, attempt, gates.gateSeqs)
}

func (p *planExecution) integrate(id string, task *scheduledTask, tip string) (bool, error) {
	snap := p.w.Snapshot()
	cur := taskSnapshot(&snap, id)
	// Source identity remains in the previous seal result and attempt ref.
	// An intended integration binds the new parent and fresh destination ref.
	attempt := fmt.Sprintf("i%d", snap.OpSeqHighWater+1)
	ok, err := p.gitStep(task.clock, id, tip, "", attempt, "integrate candidate", func(ctx context.Context) (string, error) {
		candidate, _, err := p.store.Integrate(ctx, id, cur.Attempt, attempt, cur.TaskParent, cur.Candidate, tip, task.task.CommitMessage, p.env)
		return candidate, err
	})
	return ok, err
}

func (p *planExecution) review(id string, task *scheduledTask, candidate, parent, attempt string, gates []uint64) error {
	for p.hold == "" && p.ctx.Err() == nil {
		if !p.hasCapacity(task) {
			return nil
		}
		if err := p.fillDevelopers(id); err != nil {
			return err
		}
		if p.hold != "" || p.ctx.Err() != nil || !p.verifyTip() {
			return p.err
		}
		if p.checkControls() {
			return nil
		}
		snap := p.w.Snapshot()
		cur := taskSnapshot(&snap, id)
		reviewHead := cur.ReviewHead
		var gateEvidence string
		if p.native != nil {
			var recs []InvocationRecord
			for _, seq := range gates {
				for _, rec := range p.invocations {
					if rec.Seq == seq {
						recs = append(recs, rec)
						break
					}
				}
			}
			gateEvidence = formatGateEvidence(recs)
		}
		task.clock.startTask()
		review, err := runReviewTurn(p.ctx, &runReviewArgs{
			w: p.w, store: p.store, runner: process.New(), task: task.task, taskID: id,
			candidate: candidate, taskParent: parent, attempt: attempt, parentEnv: p.env,
			reviewer: task.reviewer, native: p.native, independent: cur.Implementer == "lead", reviewHead: &reviewHead, clocks: task.clock,
			gateCount: len(gates), gateEvidence: gateEvidence,
		})
		task.clock.stopTask()
		if err != nil {
			return err
		}
		if review.record.Seq != 0 {
			p.invocations = append(p.invocations, review.record)
		}
		if review.uncertain {
			p.integrityHold("process_uncertain: " + review.diagnostics)
			return nil
		}
		if p.ctx.Err() != nil {
			return nil
		}
		if reviewHead != cur.ReviewHead {
			snap = p.w.Snapshot()
			taskSnapshot(&snap, id).ReviewHead = reviewHead
			if err := p.save(snap); err != nil {
				return err
			}
		}
		switch {
		case review.pauseReason != "":
			p.hold = review.pauseReason
			return nil
		case review.launchFailed || review.malformed:
			continue
		case review.verdict == "changes_requested":
			task.handoff = review.handoff
			return p.correct(id, "", review.reviewSeq)
		case review.verdict == "approved":
			snap = p.w.Snapshot()
			taskSnapshot(&snap, id).ReviewOpSeq = review.reviewSeq
			if err := p.save(snap); err != nil {
				return err
			}
			if p.checkControls() {
				return nil
			}
			task.clock.startTask()
			err := publishApproved(p.ctx, p.w, p.store, task.task, id, candidate, parent, gates, review.reviewSeq, attempt, task.clock, p.env)
			task.clock.stopTask()
			return err
		default:
			return p.block(id, review.blockReason)
		}
	}
	return nil
}

func (p *planExecution) leadCorrection(id string, task *scheduledTask) error {
	if p.checkControls() {
		return nil
	}
	snap := p.w.Snapshot()
	if snap.Reservations.LeadCorrections[id] >= p.limits.TechnicalLeadCorrections {
		return p.block(id, "limit_reached: lead corrections exhausted")
	}
	if reason := reviewCapacity(snap, p.limits, id, 2); reason != "" {
		return p.block(id, reason)
	}
	if reason := usageHold(snap.Usage[state.RoleReviewer], p.limits.ReviewerTokens); reason != "" {
		p.hold = "reviewer " + reason
		return nil
	}
	task.clock.startTask()
	defer task.clock.stopTask()
	ready, err := p.prepareWorkspace(id, task)
	if err != nil || !ready {
		return err
	}
	snap = p.w.Snapshot()
	args := p.implementationArgs(&snap, task)
	inv, out, err := prepareImplementation(p.ctx, args, false)
	if err != nil {
		return err
	}
	if inv != nil {
		defer inv.cancel()
		if p.native != nil {
			start := time.Now()
			out, err = settleNativeImplementation(args, inv, start)
			if err != nil {
				return err
			}
		} else {
			start := time.Now()
			pres, runErr, startErr := runManaged(inv.ctx, p.w, args.runner, inv.spec)
			if startErr != nil {
				return startErr
			}
			out, err = settleImplementation(args, inv, pres, runErr, time.Since(start).Milliseconds())
			if err != nil {
				return err
			}
		}
	}
	return p.implementationOutcome(id, task, out)
}

func (p *planExecution) correct(id, detail string, handoffSeq uint64) error {
	snap := p.w.Snapshot()
	cur := taskSnapshot(&snap, id)
	cur.State, cur.Attempt = state.TaskCorrecting, ""
	cur.WaitReason = ""
	cur.GateOpSeqs, cur.ReviewOpSeq = nil, 0
	cur.VerificationCheckout = ""
	if handoffSeq != 0 {
		cur.HandoffResultSeq = handoffSeq
	}
	cur.GateFailure = boundedText(detail, 4096)
	return p.save(snap)
}

func (p *planExecution) verifyTip() bool {
	if p.store == nil {
		return true
	}
	if p.hold != "" || p.ctx.Err() != nil || p.err != nil {
		return false
	}
	snap := p.w.Snapshot()
	if err := p.store.CheckApprovedTip(snap.ApprovedTip); err != nil {
		p.holdApprovedTip(snap, err)
		return false
	}
	return true
}

func (p *planExecution) holdApprovedTip(snap state.Snapshot, err error) {
	if snap.CurrentOperation == nil {
		// This is an integrity record. It never authorizes a Git spawn.
		snap.CurrentOperation = &state.Operation{
			Seq: snap.OpSeqHighWater + 1, Kind: state.OpGit, TaskParent: snap.ApprovedTip, State: state.OpIntended,
		}
		p.fail(p.save(snap))
	}
	p.integrityHold("approved tip integrity: " + shortMsg(err))
}

func (p *planExecution) block(id, reason string) error {
	if !p.verifyTip() {
		return p.err
	}
	snap := p.w.Snapshot()
	cur := taskSnapshot(&snap, id)
	cur.State, cur.BlockReason = state.TaskBlocked, boundedText(nonEmptyOr(reason, "task blocked"), 4096)
	cur.WaitReason = ""
	return p.save(snap)
}

func (p *planExecution) blockUnfinished(reason string) error {
	p.drain()
	if err := p.collect(); err != nil {
		return err
	}
	for _, id := range p.order {
		if p.hold != "" || p.err != nil || p.ctx.Err() != nil {
			break
		}
		snap := p.w.Snapshot()
		cur := taskSnapshot(&snap, id)
		if cur.State == state.TaskApproved || cur.State == state.TaskBlocked {
			continue
		}
		detail := reason
		if dep := blockedDependency(&snap, p.tasks[id].task); dep != "" {
			cur.WaitReason = "dependency_blocked: " + dep
			if err := p.save(snap); err != nil {
				return err
			}
			continue
		}
		if err := p.block(id, detail); err != nil {
			return err
		}
	}
	return p.err
}

func (p *planExecution) finish() error {
	if p.err != nil {
		return p.err
	}
	snap := p.w.Snapshot()
	if p.store != nil && !snap.HasUnresolvedExecution() {
		if err := p.store.CheckApprovedTip(snap.ApprovedTip); err != nil {
			p.holdApprovedTip(snap, err)
			if p.err != nil {
				return p.err
			}
			snap = p.w.Snapshot()
		}
	}
	p.checkControls()
	snap = p.w.Snapshot()
	if isStopHold(p.hold) {
		snap.RunStatus, snap.StopReason = state.RunStopped, "stop requested by operator"
		if snap.HasUnresolvedExecution() {
			snap.RunStatus = state.RunPaused
		} else {
			snap.PendingPublication = nil
		}
		return p.saveDisposition(snap)
	}
	switch {
	case p.hold != "":
		snap.RunStatus, snap.StopReason = state.RunPaused, boundedText(p.hold, 4096)
	case p.ctx.Err() != nil:
		snap.RunStatus, snap.StopReason = state.RunPaused, "execution interrupted"
	case snap.HasUnresolvedExecution():
		return fmt.Errorf("controller: terminal run has unresolved execution")
	default:
		snap.RunStatus = state.RunCompleted
		for _, task := range snap.Tasks {
			switch task.State {
			case state.TaskBlocked:
				snap.RunStatus = state.RunCompletedWithBlocked
			case state.TaskPending:
				if strings.HasPrefix(task.WaitReason, "dependency_blocked: ") {
					snap.RunStatus = state.RunCompletedWithBlocked
					continue
				}
				return fmt.Errorf("controller: task %s is pending without a dependency explanation at terminal exit", task.ID)
			case state.TaskApproved:
			default:
				return fmt.Errorf("controller: task %s is %s at terminal exit", task.ID, task.State)
			}
		}
	}
	return p.saveDisposition(snap)
}

func (p *planExecution) saveDisposition(snap state.Snapshot) error {
	if err := p.save(snap); err != nil {
		return err
	}
	state.ClearControlRequests(snap.Approval.StateRoot, snap.RunID)
	return nil
}
