package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/FraOre/doit/internal/native"
	"github.com/FraOre/doit/internal/process"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
	"github.com/FraOre/doit/internal/workspace"
)

// InvocationRecord retains observed usage, phase and timing for one
// subprocess. Missing token measurements stay nil to record unknown
// explicitly.
type InvocationRecord struct {
	Started    bool
	Seq        uint64
	Role       string
	Phase      string
	Deadline   time.Duration
	SessionID  string
	ResumeID   string
	Model      string
	DurationMs int64
	Input      *int64
	Output     *int64
	Cached     *int64
	Passed     bool
}

// Outcome is the durable single-task result.
type Outcome struct {
	NativeEvidence *native.PreflightResult
	RunID          string
	RunStatus      string
	TaskID         string
	TaskState      string
	Candidate      string
	TaskParent     string
	ApprovedTip    string
	NoChange       bool
	BlockReason    string
	GateHistory    []state.GateEvidence
	ReviewHistory  []state.VerdictEvidence
	Reservations   state.Reservations
	Usage          map[string]state.RoleUsage
	Invocations    []InvocationRecord
	RunActiveMs    int64
	TaskActiveMs   int64
}

// StartOptions carries the approved inputs and agent selection for the
// internal single-task entry point.
type StartOptions struct {
	// Native enables the supervised native adapters for RunSingleTask.
	Native bool
	// ReportNativePreflight reports durable compatibility evidence before paid work.
	ReportNativePreflight func(native.PreflightResult)
	// OnRunCreated reports the durable run ID before execution so an
	// operator can inspect from another terminal.
	OnRunCreated func(runID string)
	Validation   *validate.Result
	StateRoot    string
	ParentEnv    []string
	Developer    *FakeDeveloper
	Reviewer     *FakeReviewer
	Developers   map[string]*FakeDeveloper
	Reviewers    map[string]*FakeReviewer
	// Now overrides the wall clock for deterministic budget tests.
	Now func() time.Time
}

func sessionKey(role, taskID string) string {
	return role + ":" + taskID
}

func devSessionKey(taskID string) string  { return sessionKey("developer", taskID) }
func revSessionKey(taskID string) string  { return sessionKey("review", taskID) }
func leadSessionKey(taskID string) string { return sessionKey("lead", taskID) }
func indepSessionKey(taskID string) string {
	return sessionKey("independent-review", taskID)
}

func clampAgent(lim validate.Limits, remainingTask, remainingRun time.Duration) time.Duration {
	d := min(remainingTask, lim.AgentTimeout)
	if remainingRun < d {
		d = remainingRun
	}
	return d
}

func clampGate(lim validate.Limits, gate validate.Gate, remainingTask, remainingRun time.Duration) time.Duration {
	d := lim.VerificationTimeout
	if gate.HasTime && gate.Timeout < d {
		d = gate.Timeout
	}
	if remainingTask < d {
		d = remainingTask
	}
	if remainingRun < d {
		d = remainingRun
	}
	return d
}

// RunSingleTask executes the accepted single-task workflow with the selected
// supervised native or simulated adapters.
func RunSingleTask(ctx context.Context, opts StartOptions) (*Outcome, error) {
	if opts.Validation == nil {
		return nil, fmt.Errorf("controller: validation result is required")
	}
	res := opts.Validation
	if len(res.Plan.Tasks) != 1 || len(res.TaskOrder) != 1 {
		return nil, fmt.Errorf("controller: multi-task plans are not supported in this slice")
	}
	task := res.Plan.Tasks[0]
	taskID := task.ID
	if res.TaskOrder[0] != taskID {
		return nil, fmt.Errorf("controller: task order mismatch")
	}
	if !opts.Native && (opts.Developer == nil || opts.Reviewer == nil) {
		return nil, fmt.Errorf("controller: fake harnesses are required")
	}
	canonState, err := state.CanonicalRoot(opts.StateRoot)
	if err != nil {
		return nil, err
	}
	if opts.Native {
		if canonState != res.StateRoot || res.ApprovalDigest == "" || opts.Developer != nil || opts.Reviewer != nil {
			return nil, fmt.Errorf("controller: native execution requires validated inputs and the approved state root")
		}
		opts.ParentEnv = slices.Clone(opts.ParentEnv)
	}
	w, err := state.CreateRunFromValidation(canonState, res)
	if err != nil {
		return nil, err
	}
	defer w.Close()
	runID := w.RunID()

	snap := w.Snapshot()
	snap.Revision++
	snap.RunStatus = state.RunRunning
	snap.Tasks = []state.TaskState{{
		ID: taskID, State: state.TaskPending, TaskParent: res.BaseCommit, Implementer: "developer",
	}}
	clocks := newActiveClocks(0, 0)
	if err := w.Save(snap); err != nil {
		return nil, err
	}
	limits := approvalLimits(snap)
	if clocks.remaining(limits) <= 0 {
		if err := blockTask(w, nil, taskID, "limit_reached: active run budget exhausted before private Git setup", clocks); err != nil {
			return nil, err
		}
		return singleTaskOutcome(w, nil, nil, clocks)
	}
	if _, err := runGitIntent(w, taskID, res.BaseCommit, "", "", clocks); err != nil {
		return nil, err
	}
	start := time.Now()
	workCtx, cancelWork, git := clocks.gitContext(ctx, w, limits)
	store, err := workspace.InitStore(workCtx, res, state.RunDir(canonState, runID), opts.ParentEnv)
	workErr := workCtx.Err()
	cancelWork()
	if git.err != nil {
		return nil, git.err
	}
	if settleErr := finishSetup(ctx, w, store, "private Git store", "git init", start, workErr, err, clocks); settleErr != nil || err != nil {
		if settleErr != nil {
			return nil, settleErr
		}
		return singleTaskOutcome(w, store, nil, clocks)
	}

	clocks.startTask()
	if _, err := runGitIntent(w, taskID, res.BaseCommit, "", "", clocks); err != nil {
		return nil, err
	}
	start = time.Now()
	workCtx, cancelWork, git = clocks.gitContext(ctx, w, limits)
	devPath, parent, err := store.PrepareDev(workCtx, taskID, opts.ParentEnv)
	workErr = workCtx.Err()
	cancelWork()
	if git.err != nil {
		return nil, git.err
	}
	if err == nil && parent != res.BaseCommit {
		err = fmt.Errorf("controller: prepared worktree from unexpected tip %s", parent)
	}
	if settleErr := finishSetup(ctx, w, store, "developer checkout", "git worktree", start, workErr, err, clocks); settleErr != nil || err != nil {
		if settleErr != nil {
			return nil, settleErr
		}
		return singleTaskOutcome(w, store, nil, clocks)
	}
	snap = w.Snapshot()
	snap.Revision++
	snap.Tasks[0].State = state.TaskImplementing
	snap.Tasks[0].WorkspacePath = devPath
	clocks.applyActive(&snap, taskID)
	if err := w.Save(snap); err != nil {
		return nil, err
	}

	runner := process.New()
	var invocations []InvocationRecord
	var handoff Handoff
	var gateFailure, gateCommand, agentFailure, reviewHead, priorFindings string
	var agents *nativeAgents
	if opts.Native {
		var reviewPath string
		reviewPath, reviewSetup, err := prepareReviewCheckout(ctx, &runReviewArgs{
			w: w, store: store, taskID: taskID, taskParent: parent, candidate: parent,
			parentEnv: opts.ParentEnv, clocks: clocks, reviewHead: &reviewHead,
		})
		if err != nil {
			return nil, err
		}
		if reviewSetup != nil {
			if reviewSetup.uncertain {
				err = pauseTask(w, taskID, reviewSetup.diagnostics, clocks)
			} else {
				err = blockTask(w, store, taskID, reviewSetup.blockReason, clocks)
			}
			if err != nil {
				return nil, err
			}
			return singleTaskOutcome(w, store, nil, clocks)
		}
		var hold string
		agents, hold, err = preflightNative(ctx, w, runner, res, taskID, devPath, reviewPath, opts.ParentEnv, clocks)
		if err != nil {
			return nil, err
		}
		if opts.ReportNativePreflight != nil {
			opts.ReportNativePreflight(agents.evidence)
		}
		if hold != "" {
			if err := pauseTask(w, taskID, hold, clocks); err != nil {
				return nil, err
			}
			return outcomeWithNative(w, store, nil, clocks, agents)
		}
	}
	for {
		snap = w.Snapshot()
		if ctx.Err() != nil {
			err = pauseTask(w, taskID, "execution interrupted", clocks)
			break
		}
		if clocks.remainingTask(limits) <= 0 || clocks.remainingRun(limits) <= 0 {
			err = blockTask(w, store, taskID, "limit_reached: active budget exhausted", clocks)
			break
		}
		implementer := snap.Tasks[0].Implementer
		if implementer == "developer" && snap.Reservations.DeveloperAttempts[taskID] >= limits.DevelopmentAttempts {
			implementer = "lead"
		}
		role := state.RoleDeveloper
		requiredReviews := 1
		if implementer == "lead" {
			role = state.RoleReviewer
			requiredReviews = 2 // Lead implementation shares the reviewer budget.
			if snap.Reservations.LeadCorrections[taskID] >= limits.TechnicalLeadCorrections {
				err = blockTask(w, store, taskID, "limit_reached: lead corrections exhausted", clocks)
				break
			}
		} else if snap.Reservations.DeveloperInvocations >= limits.DeveloperInvocations {
			err = blockTask(w, store, taskID, "limit_reached: developer invocations exhausted", clocks)
			break
		}
		if reason := reviewCapacity(snap, limits, taskID, requiredReviews); reason != "" {
			err = blockTask(w, store, taskID, reason, clocks)
			break
		}
		if reason := usageHold(snap.Usage[state.RoleReviewer], limits.ReviewerTokens); reason != "" {
			err = pauseTask(w, taskID, "reviewer "+reason, clocks)
			break
		}
		if role == state.RoleDeveloper {
			if reason := usageHold(snap.Usage[role], limits.DeveloperTokens); reason != "" {
				err = pauseTask(w, taskID, "developer "+reason, clocks)
				break
			}
		}
		if implementer != snap.Tasks[0].Implementer {
			snap.Revision++
			snap.Tasks[0].Implementer = implementer
			snap.Tasks[0].State = state.TaskCorrecting
			clocks.applyActive(&snap, taskID)
			if err := w.Save(snap); err != nil {
				return nil, err
			}
		}
		turn, err := runImplementationTurn(ctx, &runImplArgs{
			w: w, store: store, runner: runner, task: task, taskID: taskID, implementer: implementer,
			parentEnv: opts.ParentEnv, dev: opts.Developer, clocks: clocks,
			lastHandoff: handoff, lastGateFailure: gateFailure, lastGateCommand: gateCommand,
			lastAgentFailure: agentFailure, native: agents,
		})
		if err != nil {
			return nil, err
		}
		if turn.record.Seq != 0 {
			invocations = append(invocations, turn.record)
		}
		if turn.uncertain {
			err = integrityHold(w, taskID, "process_uncertain: "+turn.diagnostics, clocks)
			if err != nil {
				return nil, err
			}
			break
		}
		if ctx.Err() != nil {
			if err := pauseTask(w, taskID, "execution interrupted", clocks); err != nil {
				return nil, err
			}
			break
		}
		if turn.pauseReason != "" {
			err = pauseTask(w, taskID, turn.pauseReason, clocks)
			break
		}
		if turn.blocked {
			if err := blockTask(w, store, taskID, turn.blockReason, clocks); err != nil {
				return nil, err
			}
			break
		}
		if turn.launchFailed {
			// Retain the last review handoff until another candidate is
			// ready. The fresh correction also gets this failure evidence.
			if agents == nil {
				gateFailure = turn.diagnostics
			} else {
				agentFailure = turn.diagnostics
			}
			continue
		}
		handoff, gateFailure, gateCommand, agentFailure = Handoff{}, "", "", ""
		gates, err := runGateSuite(ctx, &runGateArgs{
			w: w, store: store, runner: runner, task: task, taskID: taskID,
			candidate: turn.candidate, taskParent: turn.taskParent, attempt: turn.attempt,
			parentEnv: opts.ParentEnv, clocks: clocks,
		})
		if err != nil {
			return nil, err
		}
		invocations = append(invocations, gates.records...)
		if gates.uncertain {
			if err := integrityHold(w, taskID, "process_uncertain: "+gates.failureDetail, clocks); err != nil {
				return nil, err
			}
			break
		}
		if ctx.Err() != nil {
			if err := pauseTask(w, taskID, "execution interrupted", clocks); err != nil {
				return nil, err
			}
			break
		}
		if !gates.passed {
			if gates.blocked {
				if err := blockTask(w, store, taskID, gates.failureDetail, clocks); err != nil {
					return nil, err
				}
				break
			}
			gateFailure, gateCommand = gates.failureDetail, gates.failureCommand
			if agents != nil && gateCommand == "" {
				agentFailure, gateFailure = gateFailure, ""
			}
			continue
		}

		for {
			review, err := runReviewTurn(ctx, &runReviewArgs{
				w: w, store: store, runner: runner, task: task, taskID: taskID, candidate: turn.candidate,
				taskParent: turn.taskParent, attempt: turn.attempt, parentEnv: opts.ParentEnv, reviewer: opts.Reviewer,
				independent: implementer == "lead", reviewHead: &reviewHead, clocks: clocks,
				native: agents, gateCount: len(gates.gateSeqs), gateEvidence: formatGateEvidence(gates.records), priorFindings: priorFindings,
			})
			if err != nil {
				return nil, err
			}
			if review.record.Seq != 0 {
				invocations = append(invocations, review.record)
			}
			switch {
			case review.uncertain:
				err = integrityHold(w, taskID, "process_uncertain: "+review.diagnostics, clocks)
			case ctx.Err() != nil:
				err = pauseTask(w, taskID, "execution interrupted", clocks)
			case review.pauseReason != "":
				err = pauseTask(w, taskID, review.pauseReason, clocks)
			case review.launchFailed || review.malformed:
				continue
			case review.verdict == "changes_requested":
				handoff = review.handoff
				priorFindings = review.priorFindings
			case review.verdict == "approved":
				err = publishApproved(ctx, w, store, task, taskID, turn.candidate, turn.taskParent, gates.gateSeqs, review.reviewSeq, turn.attempt, clocks, opts.ParentEnv)
			default:
				err = blockTask(w, store, taskID, review.blockReason, clocks)
			}
			if err != nil {
				return nil, err
			}
			break
		}
		if w.Snapshot().RunStatus != state.RunRunning {
			break
		}
	}
	if err != nil {
		return nil, err
	}
	return outcomeWithNative(w, store, invocations, clocks, agents)
}

func outcomeWithNative(w *state.Writer, store *workspace.Store, invocations []InvocationRecord, clocks *activeClocks, agents *nativeAgents) (*Outcome, error) {
	out, err := singleTaskOutcome(w, store, invocations, clocks)
	if err == nil && agents != nil {
		out.NativeEvidence = &agents.evidence
	}
	return out, err
}

func finishSetup(ctx context.Context, w *state.Writer, store *workspace.Store, step, mutation string, start time.Time, workErr, setupErr error, clocks *activeClocks) error {
	op := w.Snapshot().CurrentOperation
	detail := step + " ready"
	cleanup, _ := gitCleanup(w)
	if setupErr != nil {
		detail = step + ": " + shortMsg(setupErr)
		if cleanup == state.CleanupConfirmed && (gitCommandStarted(w, mutation) || (store != nil && workErr == nil)) {
			return errors.Join(setupErr, pauseTask(w, op.TaskID, step+" setup requires reconciliation: "+shortMsg(setupErr), clocks))
		}
	}
	if err := completeGitIntent(w, op.Seq, op.TaskID, op.TaskParent, "", detail, time.Since(start).Milliseconds(), setupErr == nil, clocks); err != nil || setupErr == nil {
		return err
	}
	switch {
	case cleanup == state.CleanupUncertain:
		return integrityHold(w, op.TaskID, "process_uncertain: "+detail, clocks)
	case ctx.Err() != nil:
		return pauseTask(w, op.TaskID, "execution interrupted", clocks)
	case workErr == context.DeadlineExceeded:
		return blockTask(w, store, op.TaskID, "limit_reached: active budget exhausted before "+step+" setup", clocks)
	default:
		return errors.Join(setupErr, saveStop(w, op.TaskID, detail, state.RunFailed, clocks))
	}
}

func singleTaskOutcome(w *state.Writer, store *workspace.Store, invocations []InvocationRecord, clocks *activeClocks) (*Outcome, error) {
	final := w.Snapshot()
	ftask := final.Tasks[0]
	tip := ""
	if store != nil && !final.HasUnresolvedExecution() {
		expected := ftask.TaskParent
		if ftask.State == state.TaskApproved {
			expected = ftask.Candidate
		}
		if err := store.CheckApprovedTip(expected); err != nil {
			if final.RunStatus == state.RunCompleted || final.RunStatus == state.RunCompletedWithBlocked {
				return nil, fmt.Errorf("controller: cannot report approved tip: %w", err)
			}
			if err := holdApprovedTip(w, ftask.ID, expected, err, clocks); err != nil {
				return nil, err
			}
			final = w.Snapshot()
			ftask = final.Tasks[0]
		} else {
			tip = expected
		}
	}
	return &Outcome{
		RunID: final.RunID, RunStatus: final.RunStatus, TaskID: ftask.ID, TaskState: ftask.State,
		Candidate: ftask.Candidate, TaskParent: ftask.TaskParent, ApprovedTip: tip,
		NoChange:    ftask.State == state.TaskApproved && ftask.Candidate == ftask.TaskParent,
		BlockReason: ftask.BlockReason, GateHistory: final.GateHistory, ReviewHistory: final.ReviewHistory,
		Reservations: final.Reservations, Usage: final.Usage, Invocations: invocations,
		RunActiveMs: final.RunActiveMs, TaskActiveMs: ftask.ActiveMs,
	}, nil
}

func approvalLimits(snap state.Snapshot) validate.Limits {
	lim := snap.Approval.Config.Limits
	if lim.DevelopmentAttempts == 0 {
		lim.DevelopmentAttempts = 3
	}
	if lim.TechnicalLeadCorrections == 0 {
		lim.TechnicalLeadCorrections = 2
	}
	if lim.ReviewCycles == 0 {
		lim.ReviewCycles = 2
	}
	return lim
}

func usageHold(usage state.RoleUsage, limit *int64) string {
	if limit == nil {
		return ""
	}
	if usage.Incomplete {
		return "usage_incomplete: token telemetry unknown"
	}
	if usage.InputTokens >= *limit || usage.OutputTokens >= *limit-usage.InputTokens {
		return "limit_reached: tokens exhausted"
	}
	return ""
}

func reviewCapacity(snap state.Snapshot, lim validate.Limits, taskID string, invocations int) string {
	if snap.Reservations.ReviewerInvocations+invocations > lim.ReviewerInvocations {
		return "limit_reached: reviewer invocations exhausted"
	}
	if snap.Reservations.ReviewCycles[taskID] >= lim.ReviewCycles {
		return "limit_reached: review cycles exhausted"
	}
	return ""
}

func blockTask(w *state.Writer, store *workspace.Store, taskID, reason string, clocks *activeClocks) error {
	if clocks.plan != nil {
		return clocks.plan.block(taskID, reason)
	}
	if store != nil {
		expected := candidateParentOf(w, taskID)
		if err := store.CheckApprovedTip(expected); err != nil {
			return holdApprovedTip(w, taskID, expected, err, clocks)
		}
	}
	return saveStop(w, taskID, reason, state.RunCompletedWithBlocked, clocks)
}

func holdApprovedTip(w *state.Writer, taskID, expected string, cause error, clocks *activeClocks) error {
	if _, err := saveGitIntent(w, &state.Operation{TaskID: taskID, TaskParent: expected}, clocks); err != nil {
		return err
	}
	return integrityHold(w, taskID, "approved tip integrity: "+shortMsg(cause), clocks)
}

func pauseTask(w *state.Writer, taskID, reason string, clocks *activeClocks) error {
	if clocks.plan != nil {
		clocks.plan.hold = reason
		return nil
	}
	return saveStop(w, taskID, reason, state.RunPaused, clocks)
}

func saveStop(w *state.Writer, taskID, reason, runStatus string, clocks *activeClocks) error {
	snap := w.Snapshot()
	snap.Revision++
	snap.RunStatus = runStatus
	for i := range snap.Tasks {
		if snap.Tasks[i].ID == taskID {
			snap.Tasks[i].BlockReason = boundedText(reason, 4096)
			if runStatus == state.RunCompletedWithBlocked {
				snap.Tasks[i].State = state.TaskBlocked
			}
		}
	}
	clocks.applyActive(&snap, taskID)
	return w.Save(snap)
}

func integrityHold(w *state.Writer, taskID, reason string, clocks *activeClocks) error {
	if clocks.plan != nil {
		clocks.plan.integrityHold(reason)
		return nil
	}
	if !w.Snapshot().HasUnresolvedExecution() {
		return fmt.Errorf("controller: missing durable intent for integrity hold: %s", reason)
	}
	return pauseTask(w, taskID, reason, clocks)
}

// runImplArgs bundles one implementation turn.
type runImplArgs struct {
	w                *state.Writer
	store            *workspace.Store
	runner           *process.Runner
	task             validate.Task
	taskID           string
	implementer      string
	parentEnv        []string
	dev              *FakeDeveloper
	lastHandoff      Handoff
	lastGateFailure  string
	lastGateCommand  string
	lastAgentFailure string
	native           *nativeAgents
	generation       string
	clocks           *activeClocks
}

type runImplOut struct {
	record       InvocationRecord
	candidate    string
	taskParent   string
	attempt      string
	blocked      bool
	blockReason  string
	launchFailed bool
	diagnostics  string
	uncertain    bool
	pauseReason  string
}

type implementationProcess struct {
	seq                     uint64
	role, key, phase, model string
	resumeID, parent        string
	deadline                time.Duration
	ctx                     context.Context
	cancel                  context.CancelFunc
	spec                    process.Spec
	prompt                  string
}

func runImplementationTurn(ctx context.Context, a *runImplArgs) (*runImplOut, error) {
	invocation, out, err := prepareImplementation(ctx, a, false)
	if invocation == nil {
		return out, err
	}
	defer invocation.cancel()
	start := time.Now()
	if a.native != nil {
		out, err = settleNativeImplementation(a, invocation, start)
	} else {
		pres, runErr, startErr := runManaged(invocation.ctx, a.w, a.runner, invocation.spec)
		if startErr != nil {
			return nil, startErr
		}
		out, err = settleImplementation(a, invocation, pres, runErr, time.Since(start).Milliseconds())
	}
	if err != nil || !out.record.Passed {
		return out, err
	}
	return sealImplementation(ctx, a, invocation.seq, invocation.parent, out)
}

func prepareImplementation(ctx context.Context, a *runImplArgs, background bool) (*implementationProcess, *runImplOut, error) {
	w := a.w
	snap := w.Snapshot()
	lim := approvalLimits(snap)
	knownParent := candidateParentOf(w, a.taskID)
	devPath := a.store.DevPathAt(a.taskID, a.generation)
	role, key, policy := state.RoleDeveloper, devSessionKey(a.taskID), snap.Approval.Config.Sessions.Developer
	cfg, exe, hash := snap.Approval.Config.Developer, snap.Approval.DevPath, snap.Approval.DevSHA256
	if a.implementer == "lead" {
		role, key, policy = state.RoleReviewer, leadSessionKey(a.taskID), snap.Approval.Config.Sessions.LeadImplementation
		cfg, exe, hash = snap.Approval.Config.Reviewer, snap.Approval.RevPath, snap.Approval.RevSHA256
	}
	if err := verifyExeIdentity(snap.Approval.GitPath, snap.Approval.GitSHA256); err != nil {
		return nil, &runImplOut{blocked: true, blockReason: shortMsg(err)}, nil
	}
	checkSeq, err := runGitIntent(w, a.taskID, knownParent, "", "", a.clocks)
	if err != nil {
		return nil, nil, err
	}
	checkStart := time.Now()
	workCtx, cancelWork, git := a.clocks.gitContext(ctx, w, lim)
	if a.clocks.plan == nil {
		err = a.store.CheckDev(workCtx, a.taskID, knownParent, a.parentEnv)
	} else {
		err = a.store.CheckDevAt(workCtx, a.taskID, a.generation, knownParent, a.parentEnv)
	}
	workExpired := workCtx.Err() != nil
	cancelWork()
	if git.err != nil {
		return nil, nil, git.err
	}
	if errors.Is(err, workspace.ErrApprovedTipChanged) {
		// Retain the Git intent until the operator reconciles the ref.
		return nil, &runImplOut{uncertain: true, diagnostics: shortMsg(err)}, nil
	}
	checkDetail := "implementation checkout validated"
	if err != nil {
		checkDetail = "implementation checkout: " + shortMsg(err)
	}
	if saveErr := completeGitIntent(w, checkSeq, a.taskID, knownParent, "", checkDetail, time.Since(checkStart).Milliseconds(), err == nil, a.clocks); saveErr != nil {
		return nil, nil, saveErr
	}
	if err != nil {
		if a.store.ExecutionUncertain() {
			return nil, &runImplOut{uncertain: true, diagnostics: "implementation checkout inspection: " + shortMsg(err)}, nil
		}
		if workExpired {
			return nil, &runImplOut{blocked: true, blockReason: "limit_reached: active budget exhausted before implementation"}, nil
		}
		return nil, &runImplOut{blocked: true, blockReason: "implementation checkout drift: " + shortMsg(err)}, nil
	}
	if ctx.Err() != nil {
		return nil, &runImplOut{launchFailed: true, diagnostics: "execution interrupted"}, nil
	}
	snap = w.Snapshot()
	if a.clocks.plan != nil && role == state.RoleDeveloper {
		if reason := usageHold(snap.Usage[role], lim.DeveloperTokens); reason != "" {
			return nil, &runImplOut{pauseReason: "developer " + reason}, nil
		}
	}
	if err := verifyExeIdentity(exe, hash); err != nil {
		return nil, &runImplOut{blocked: true, blockReason: shortMsg(err)}, nil
	}
	childEnv, err := process.BuildEnv(a.parentEnv, cfg.InheritEnv, cfg.Env)
	if err != nil {
		return nil, nil, err
	}
	resumeID := ""
	if policy == "reuse" {
		resumeID = snap.Sessions[key]
	}
	if a.clocks.plan != nil && a.clocks.plan.resumed && policy == "reuse" {
		if err := verifyRecoveredSession(snap, a.taskID, phaseFor(a.implementer), key, devPath, childEnv, role == state.RoleDeveloper); err != nil {
			return nil, &runImplOut{blocked: true, blockReason: err.Error()}, nil
		}
	}
	if resumeID != "" && collectReviewSessions(snap.Sessions)[resumeID] {
		return nil, &runImplOut{blocked: true, blockReason: "session_unverified: implementation resume uses a review session"}, nil
	}
	if err := a.clocks.checkLaunch(w); err != nil {
		return nil, nil, err
	}
	deadline := clampAgent(lim, a.clocks.remainingTask(lim), a.clocks.remainingRun(lim))
	if deadline <= 0 {
		return nil, &runImplOut{blocked: true, blockReason: "limit_reached: active budget exhausted"}, nil
	}
	nxt := w.Snapshot()
	seq := nxt.OpSeqHighWater + 1
	var prompt string
	var nativeEvidence *state.NativeSession
	if a.native != nil {
		if err := verifyExeIdentity(snap.Approval.ConfigPath, snap.Approval.ConfigSHA256); err != nil {
			return nil, &runImplOut{pauseReason: "approval drift: " + shortMsg(err)}, nil
		}
		developer := role == state.RoleDeveloper
		version := a.native.evidence.CodexVersion
		if developer {
			version = a.native.evidence.OpenCodeVersion
		}
		nativeEvidence, err = nativeSession(version, devPath, resumeID, childEnv, developer)
		if err != nil {
			return nil, &runImplOut{blocked: true, blockReason: shortMsg(err)}, nil
		}
		if err := checkNativeResume(snap, nativeEvidence); err != nil {
			return nil, &runImplOut{blocked: true, blockReason: shortMsg(err)}, nil
		}
		var handoff *native.Handoff
		if HandoffComplete(a.lastHandoff) {
			h := native.Handoff(a.lastHandoff)
			handoff = &h
		}
		prompt, err = native.BuildDeveloperPrompt(a.task, FormatOpID(seq), handoff, a.lastGateCommand, a.lastGateFailure, a.lastAgentFailure)
		if err != nil {
			return nil, &runImplOut{blocked: true, blockReason: shortMsg(err)}, nil
		}
		deadline = clampAgent(lim, a.clocks.remainingTask(lim), a.clocks.remainingRun(lim))
		if deadline <= 0 {
			return nil, &runImplOut{blocked: true, blockReason: "limit_reached: active budget exhausted"}, nil
		}
	}
	nxt.Revision++
	var op *state.Operation
	if role == state.RoleDeveloper {
		op = state.PaidIntent(seq, state.OpDevelop, a.taskID, role, allowanceMs(deadline))
		nxt.Reservations.DeveloperInvocations++
		nxt.Reservations.DeveloperAttempts[a.taskID]++
	} else {
		op = state.PaidLeadIntent(seq, a.taskID, allowanceMs(deadline))
		nxt.Reservations.ReviewerInvocations++
		nxt.Reservations.LeadCorrections[a.taskID]++
	}
	op.TaskParent, op.Native = knownParent, nativeEvidence
	a.clocks.anchorIntent(op)
	if background {
		nxt.Operations = append(nxt.Operations, op)
	} else {
		nxt.CurrentOperation = op
	}
	for i := range nxt.Tasks {
		if nxt.Tasks[i].ID == a.taskID && (a.implementer == "lead" || nxt.Reservations.DeveloperAttempts[a.taskID] > 1) {
			nxt.Tasks[i].State = state.TaskCorrecting
		}
	}
	a.clocks.applyActive(&nxt, a.taskID)
	launchCtx, cancelLaunch := context.WithTimeout(ctx, deadline)
	if err := w.Save(nxt); err != nil {
		cancelLaunch()
		return nil, nil, err
	}
	return &implementationProcess{
		seq: seq, role: role, key: key, phase: phaseFor(a.implementer), model: cfg.Model,
		resumeID: resumeID, parent: knownParent, deadline: deadline, ctx: launchCtx, cancel: cancelLaunch, prompt: prompt,
		spec: process.Spec{Path: exe, Args: cfg.Argv[1:], Dir: devPath, Env: childEnv, Timeout: deadline, MaxOutput: 1 << 20},
	}, nil, nil
}

func settleImplementation(a *runImplArgs, invocation *implementationProcess, pres process.Result, runErr error, duration int64) (*runImplOut, error) {
	w := a.w
	seq, role, key, phase := invocation.seq, invocation.role, invocation.key, invocation.phase
	resumeID, knownParent, deadline := invocation.resumeID, invocation.parent, invocation.deadline
	failure, uncertain := processFailure(pres, runErr)
	out := &runImplOut{record: InvocationRecord{
		Seq: seq, Role: role, Phase: phase, Deadline: deadline, ResumeID: resumeID, Model: invocation.model, DurationMs: duration, Started: pres.Started,
	}}
	result := state.Result{
		Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID,
		TaskParent: knownParent, Phase: phase, Model: invocation.model, DurationMs: duration,
		PID: pres.Pid, PGID: pres.Pid, Cleanup: state.CleanupConfirmed, CleanupDetail: pres.CleanupDetail,
	}
	nxt := w.Snapshot()
	if failure == "" && a.dev.next >= len(a.dev.Steps) {
		failure = "fake implementer produced no payload"
	}
	if failure == "" {
		step := a.dev.Steps[a.dev.next]
		a.dev.next++
		result.InputTokens, result.OutputTokens, result.CachedTokens = step.InputTokens, step.OutputTokens, step.CachedTokens
		sessionID := fakeSession(step.Session, resumeID, phase, seq)
		result.SessionID, out.record.SessionID = sessionID, sessionID
		implSessions := collectImplSessions(nxt.Sessions)
		reviewSessions := collectReviewSessions(nxt.Sessions)
		switch {
		case step.SimulateUncertain:
			failure, uncertain = "simulated uncertain cleanup", true
		case step.SimulateLaunchErr:
			failure = "simulated launch failure"
		case step.SimulateTimeout:
			failure = "simulated agent timeout"
		case !validSessionID(sessionID):
			failure = "session_unverified: invalid implementation session"
			result.SessionID = ""
		case resumeID != "" && sessionID != resumeID:
			failure = "session_unverified: returned session does not match resumed session"
		case reviewSessions[sessionID] || (resumeID == "" && implSessions[sessionID]):
			failure = "session_unverified: implementation session was already used"
		default:
			nxt.Sessions[key] = sessionID
			recordImplSession(nxt.Sessions, sessionID)
			raw := []byte(step.RawEnvelope)
			if step.RawEnvelope == "" {
				raw, _ = json.Marshal(map[string]any{
					"version": 1, "task_id": a.taskID, "operation_id": FormatOpID(seq),
					"outcome": nonEmptyOr(step.Outcome, "ready"), "summary": nonEmptyOr(step.Summary, "did work"),
					"block_reason": step.BlockReason,
				})
			}
			if step.Action != nil {
				request := DeveloperRequest{
					WorkDir: invocation.spec.Dir, Task: copyTask(a.task), ResumeID: resumeID,
					GateFailure: boundedText(a.lastGateFailure, 8<<10),
				}
				if HandoffComplete(a.lastHandoff) {
					handoff := a.lastHandoff
					request.Handoff = &handoff
				}
				if err := step.Action(request); err != nil {
					failure = "implementation action failed: " + shortMsg(err)
				}
			}
			if failure == "" {
				outcome, summary, reason, err := ValidateDeveloperEnvelope(raw, a.taskID, FormatOpID(seq))
				if err != nil {
					failure = "invalid implementation payload: " + shortMsg(err)
					result.OutputExcerpt = boundedExcerpt(raw)
				} else {
					result.Detail = summary
					result.Passed = outcome == "ready"
					out.blocked, out.blockReason = outcome == "blocked", reason
				}
			}
		}
		// Record every observed identity that could have participated, even
		// when its protocol result or identity confirmation was rejected.
		recordImplSession(nxt.Sessions, result.SessionID)
	}
	out.record.Input, out.record.Output, out.record.Cached = result.InputTokens, result.OutputTokens, result.CachedTokens
	if pres.Started {
		addUsage(&nxt, role, result.InputTokens, result.OutputTokens, result.CachedTokens)
	}
	if failure != "" {
		result.Detail = failure
		if result.OutputExcerpt == "" {
			result.OutputExcerpt = boundedExcerpt(append(pres.Stdout, pres.Stderr...))
		}
		out.launchFailed, out.uncertain, out.diagnostics = !uncertain, uncertain, failure
		if uncertain {
			result.Cleanup, result.CleanupDetail = state.CleanupUncertain, failure
		}
	}
	if result.Passed {
		out.record.Passed = true
		if a.clocks.plan != nil {
			task := taskSnapshot(&nxt, a.taskID)
			task.Attempt = fmt.Sprintf("a%d", seq)
			task.WaitReason = "integration_lane"
		}
	}
	if err := finishProcess(w, nxt, result, a.clocks); err != nil {
		return nil, err
	}
	return out, nil
}

func sealImplementation(ctx context.Context, a *runImplArgs, seq uint64, knownParent string, out *runImplOut) (*runImplOut, error) {
	w := a.w
	if ctx.Err() != nil {
		return out, nil
	}
	// The paid turn is settled. Seal under a separate unpaid Git intent.
	attempt := fmt.Sprintf("a%d", seq)
	gitSeq, err := runGitIntent(w, a.taskID, knownParent, "", attempt, a.clocks)
	if err != nil {
		return nil, err
	}
	gitStart := time.Now()
	sealCtx, cancelSeal, git := a.clocks.gitContext(ctx, w, approvalLimits(w.Snapshot()))
	var candidate string
	if a.clocks.plan == nil {
		candidate, _, err = a.store.Seal(sealCtx, a.taskID, attempt, a.task.CommitMessage, a.parentEnv)
	} else {
		candidate, _, err = a.store.SealAt(sealCtx, a.taskID, a.generation, knownParent, attempt, a.task.CommitMessage, a.parentEnv)
	}
	cancelSeal()
	if git.err != nil {
		return nil, git.err
	}
	detail := "sealed"
	if err != nil {
		detail = "seal failed: " + shortMsg(err)
		out.launchFailed, out.diagnostics = true, detail
		if a.store.ExecutionUncertain() {
			out.launchFailed, out.uncertain = false, true
		}
	}
	if err := completeGitIntent(w, gitSeq, a.taskID, knownParent, candidate, detail, time.Since(gitStart).Milliseconds(), err == nil, a.clocks); err != nil {
		return nil, err
	}
	out.candidate, out.taskParent, out.attempt = candidate, knownParent, attempt
	return out, nil
}

func phaseFor(implementer string) string {
	if implementer == "lead" {
		return "develop:lead"
	}
	return "develop"
}

func candidateParentOf(w *state.Writer, taskID string) string {
	for _, t := range w.Snapshot().Tasks {
		if t.ID == taskID {
			return t.TaskParent
		}
	}
	return ""
}

func nonEmptyOr(s, def string) string {
	if strings.TrimSpace(s) == "" {
		return def
	}
	return s
}

func boundedExcerpt(b []byte) string {
	return boundedText(string(b), 512)
}

func boundedText(s string, limit int) string {
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "�"), "\x00", "�")
	if len(s) <= limit {
		return s
	}
	for !utf8.RuneStart(s[limit]) {
		limit--
	}
	return s[:limit]
}

func validSessionID(id string) bool {
	return len(id) <= 256 && utf8.ValidString(id) && strings.TrimSpace(id) != "" && !strings.ContainsRune(id, 0)
}

func fakeSession(explicit, resumeID, phase string, seq uint64) string {
	if explicit != "" {
		return explicit
	}
	if resumeID != "" {
		return resumeID
	}
	return fmt.Sprintf("sess-%s-%d", phase, seq)
}

func addUsage(snap *state.Snapshot, role string, in, out, cached *int64) {
	if snap.Usage == nil {
		snap.Usage = map[string]state.RoleUsage{}
	}
	u := snap.Usage[role]
	u.Invocations++
	u.Incomplete = u.Incomplete || in == nil || out == nil
	u.InputTokens = sumObservation(u.InputTokens, in)
	u.OutputTokens = sumObservation(u.OutputTokens, out)
	u.CachedTokens = sumObservation(u.CachedTokens, cached)
	snap.Usage[role] = u
}

func sumObservation(total int64, observation *int64) int64 {
	if observation == nil || *observation < 0 {
		return total
	}
	return total + min(math.MaxInt64-total, *observation)
}
