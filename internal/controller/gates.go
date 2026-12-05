package controller

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/FraOre/doit/internal/process"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
	"github.com/FraOre/doit/internal/workspace"
)

type runGateArgs struct {
	w          *state.Writer
	store      *workspace.Store
	runner     *process.Runner
	task       validate.Task
	taskID     string
	candidate  string
	taskParent string
	parentEnv  []string
	// attempt scopes the verification checkout per implementation attempt,
	// so the same commit sealed from different attempts gets fresh checkouts.
	attempt       string
	clocks        *activeClocks
	gateOffset    int
	freshCheckout bool
}

type runGateOut struct {
	passed         bool
	blocked        bool
	failureDetail  string
	failureCommand string
	uncertain      bool
	records        []InvocationRecord
	gateSeqs       []uint64
}

func runGateSuite(ctx context.Context, a *runGateArgs) (*runGateOut, error) {
	w := a.w
	snap := w.Snapshot()
	snap.Revision++
	for i := range snap.Tasks {
		if snap.Tasks[i].ID == a.taskID {
			snap.Tasks[i].Candidate, snap.Tasks[i].TaskParent, snap.Tasks[i].Attempt = a.candidate, a.taskParent, a.attempt
			snap.Tasks[i].GateOpSeqs, snap.Tasks[i].ReviewOpSeq = nil, 0
			snap.Tasks[i].State = state.TaskVerifying
			snap.Tasks[i].WaitReason = ""
		}
	}
	a.clocks.applyActive(&snap, a.taskID)
	if err := w.Save(snap); err != nil {
		return nil, err
	}
	lim := approvalLimits(snap)
	checkout := a.attempt
	if a.freshCheckout {
		checkout = fmt.Sprintf("v%d", snap.OpSeqHighWater+1)
	}
	seq, err := runBoundGitIntent(w, &state.Operation{
		TaskID: a.taskID, TaskParent: a.taskParent, Candidate: a.candidate, Attempt: a.attempt, VerificationCheckout: checkout,
	}, a.clocks)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	workCtx, cancelWork, git := a.clocks.gitContext(ctx, w, lim)
	verifyPath, err := a.store.EnsureVerify(workCtx, a.taskID, a.candidate, checkout, a.parentEnv)
	cancelWork()
	if git.err != nil {
		return nil, git.err
	}
	detail := "verification checkout ready"
	if err != nil {
		detail = "verification setup failed: " + shortMsg(err)
	}
	if saveErr := completeGitIntent(w, seq, a.taskID, a.taskParent, a.candidate, detail, time.Since(start).Milliseconds(), err == nil, a.clocks); saveErr != nil {
		return nil, saveErr
	}
	if err != nil {
		return &runGateOut{failureDetail: detail, uncertain: a.store.ExecutionUncertain()}, nil
	}

	approval := snap.Approval
	if len(approval.GatePaths) != len(approval.GateSHA256) || a.gateOffset+len(a.task.Verification) > len(approval.GatePaths) {
		return nil, fmt.Errorf("controller: gate fingerprint mismatch")
	}
	childEnv, err := process.BuildEnv(a.parentEnv, approval.Config.Verification.InheritEnv, approval.Config.Verification.Env)
	if err != nil {
		return nil, err
	}
	out := &runGateOut{}
	for i, gate := range a.task.Verification {
		if ctx.Err() != nil || (a.clocks.plan != nil && a.clocks.plan.checkControls()) {
			return out, nil
		}
		command := fmt.Sprintf("gate %s command %q cwd %q", gate.Name, gate.Argv, gate.Cwd)
		dir, err := gateDirectory(verifyPath, gate.Cwd)
		if err != nil {
			out.failureCommand = command
			out.failureDetail = command + ": " + shortMsg(err)
			return out, nil
		}
		exe := approval.GatePaths[a.gateOffset+i]
		if err := verifyExeIdentity(exe, approval.GateSHA256[a.gateOffset+i]); err != nil {
			out.failureDetail, out.blocked = command+": "+shortMsg(err), true
			return out, nil
		}
		if err := a.clocks.checkLaunch(w); err != nil {
			return nil, err
		}
		deadline := clampGate(lim, gate, a.clocks.remainingTask(lim), a.clocks.remainingRun(lim))
		if deadline <= 0 {
			out.failureDetail = "limit_reached: active budget exhausted during verification"
			return out, nil
		}
		nxt := w.Snapshot()
		seq := nxt.OpSeqHighWater + 1
		nxt.Revision++
		nxt.CurrentOperation = &state.Operation{
			Seq: seq, Kind: state.OpVerify, TaskID: a.taskID, State: state.OpIntended,
			InFlightAllowanceMs: allowanceMs(deadline), TaskParent: a.taskParent, Candidate: a.candidate,
			Attempt: a.attempt,
		}
		a.clocks.anchorIntent(nxt.CurrentOperation)
		a.clocks.applyActive(&nxt, a.taskID)
		launchCtx, cancelLaunch := context.WithTimeout(ctx, deadline)
		if err := w.Save(nxt); err != nil {
			cancelLaunch()
			return nil, err
		}
		start := time.Now()
		pres, runErr, startErr := runManaged(launchCtx, w, a.runner, process.Spec{
			Path: exe, Args: gate.Argv[1:], Dir: dir, Env: childEnv, Timeout: deadline, MaxOutput: 1 << 20,
		})
		cancelLaunch()
		if startErr != nil {
			return nil, startErr
		}
		duration := time.Since(start).Milliseconds()
		failure, uncertain := processFailure(pres, runErr)
		passed := failure == ""
		result := state.Result{
			Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpVerify, TaskID: a.taskID,
			TaskParent: a.taskParent, Candidate: a.candidate, Phase: "verify:" + gate.Name, DurationMs: duration,
			PID: pres.Pid, PGID: pres.Pid, Passed: passed, Cleanup: state.CleanupConfirmed, CleanupDetail: pres.CleanupDetail,
			Detail: "gate " + gate.Name + " passed", OutputExcerpt: boundedExcerpt(append(pres.Stdout, pres.Stderr...)),
		}
		if !passed {
			out.failureCommand = command
			out.failureDetail = "verification failed: " + command + ": " + failure
			if result.OutputExcerpt != "" {
				out.failureDetail += "\n" + result.OutputExcerpt
			}
			result.Detail = boundedText(out.failureDetail, 8<<10)
		}
		if uncertain {
			out.uncertain = true
			result.Cleanup, result.CleanupDetail = state.CleanupUncertain, failure
		}
		nxt = w.Snapshot()
		nxt.GateHistory = append(nxt.GateHistory, state.GateEvidence{
			OpSeq: seq, TaskID: a.taskID, GateName: gate.Name, Passed: passed, ResultSeq: seq,
		})
		if err := finishProcess(w, nxt, result, a.clocks); err != nil {
			return nil, err
		}
		out.records = append(out.records, InvocationRecord{Seq: seq, Phase: result.Phase, Deadline: deadline, DurationMs: duration, Passed: passed})
		if !passed {
			return out, nil
		}
		out.gateSeqs = append(out.gateSeqs, seq)
	}

	seq, err = runGitIntent(w, a.taskID, a.taskParent, a.candidate, a.attempt, a.clocks)
	if err != nil {
		return nil, err
	}
	start = time.Now()
	workCtx, cancelWork, git = a.clocks.gitContext(ctx, w, lim)
	err = a.store.CheckCheckout(workCtx, verifyPath, a.candidate, a.parentEnv)
	cancelWork()
	if git.err != nil {
		return nil, git.err
	}
	detail = "verification checkout unchanged"
	if err != nil {
		detail = "verification failed: scratch tree drifted: " + shortMsg(err)
		out.failureDetail = detail
		out.uncertain = a.store.ExecutionUncertain()
	}
	if saveErr := completeGitIntent(w, seq, a.taskID, a.taskParent, a.candidate, detail, time.Since(start).Milliseconds(), err == nil, a.clocks); saveErr != nil {
		return nil, saveErr
	}
	out.passed = err == nil
	return out, nil
}

func gateDirectory(checkout, cwd string) (string, error) {
	root, err := filepath.EvalSymlinks(checkout)
	if err != nil {
		return "", err
	}
	dir, err := filepath.EvalSymlinks(filepath.Join(root, cwd))
	if err != nil {
		return "", err
	}
	rel, err := filepath.Rel(root, dir)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("gate cwd escapes checkout")
	}
	return dir, nil
}

func shortMsg(err error) string {
	return boundedText(err.Error(), 300)
}

func clearCompletedOp(w *state.Writer) error {
	snap := w.Snapshot()
	if snap.CurrentOperation == nil {
		return nil
	}
	if snap.CurrentOperation.State != state.OpCompleted || snap.CurrentOperation.Cleanup != state.CleanupConfirmed {
		return fmt.Errorf("controller: cannot clear unresolved execution")
	}
	nxt := snap
	nxt.Revision++
	nxt.CurrentOperation = nil
	return w.Save(nxt)
}
