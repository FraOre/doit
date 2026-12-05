package controller

import (
	"fmt"
	"time"

	"github.com/FraOre/doit/internal/process"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
)

// planOutcome builds the public outcome from the durable snapshot.
func planOutcome(p *planExecution, snap state.Snapshot) *PlanOutcome {
	tip := snap.ApprovedTip
	if snap.HasUnresolvedExecution() {
		tip = ""
	}
	return &PlanOutcome{
		RunID: snap.RunID, RunStatus: snap.RunStatus, ApprovedTip: tip, StopReason: snap.StopReason, Tasks: snap.Tasks,
		GateHistory: snap.GateHistory, ReviewHistory: snap.ReviewHistory, Reservations: snap.Reservations,
		Usage: snap.Usage, Invocations: p.invocations, RunActiveMs: snap.RunActiveMs,
		ElapsedMs: ProjectPlanStatus(snap, time.Now()).ElapsedMs,
	}
}

// preflightNative runs bounded inference-free capability checks before the
// first paid native launch. It uses the approved executables, wrappers,
// run directory and profiles, warns on unknown versions, and holds on
// incompatible capabilities, protocol drift or an execution fence. Approved
// fingerprints are rechecked before and after the probes.
func (p *planExecution) preflightNative(res *validate.Result) error {
	if p.w == nil || res == nil {
		return fmt.Errorf("controller: native preflight requires validation")
	}
	snap := p.w.Snapshot()
	if err := p.w.CheckLaunchAllowed(); err != nil {
		p.integrityHold("reconciliation_required: another run retains an execution fence")
		return nil
	}
	runDir := state.RunDir(snap.Approval.StateRoot, snap.RunID)
	runner := process.New()
	taskID := ""
	if len(p.order) > 0 {
		taskID = p.order[0]
	}
	agents, hold, err := preflightNative(p.ctx, p.w, runner, res, taskID, runDir, runDir, p.env, p.clock)
	if err != nil {
		return err
	}
	if hold != "" {
		p.hold = hold
		return nil
	}
	p.native = agents
	return nil
}
