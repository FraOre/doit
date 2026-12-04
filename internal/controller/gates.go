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
	attempt string
	clocks  *activeClocks
}

type runGateOut struct {
	passed        bool
	failureDetail string
	uncertain     bool
	records       []InvocationRecord
	gateSeqs      []uint64
}

func runGateSuite(ctx context.Context, a *runGateArgs) (*runGateOut, error) {
	w, store, runner := a.w, a.store, a.runner
	out := &runGateOut{passed: true}
	// Mark task verifying.
	nxt := w.Snapshot()
	nxt.Revision++
	for i := range nxt.Tasks {
		if nxt.Tasks[i].ID == a.taskID {
			nxt.Tasks[i].State = state.TaskVerifying
		}
	}
	if a.clocks != nil {
		a.clocks.applyActive(&nxt, a.taskID)
	}
	if err := w.Save(nxt); err != nil {
		return nil, err
	}
	// Fresh detached verification checkout for this implementation attempt.
	// Attempt-scoped paths guarantee each sealed attempt runs the full
	// suite even when different attempts produce the identical commit.
	// The checkout setup runs under its own durable Git intent persisted
	// before side effects.
	attempt := a.attempt
	if attempt == "" {
		attempt = "v" + shortCommit(a.candidate)
	}
	setupSeq, serr := runGitIntent(w, a.taskID, a.taskParent, a.candidate, a.clocks)
	if serr != nil {
		return nil, serr
	}
	verifyPath, err := store.EnsureVerify(ctx, a.taskID, a.candidate, attempt, a.parentEnv)
	if err != nil {
		_ = completeGitIntent(w, setupSeq, a.taskID, a.taskParent, a.candidate, "verification setup failed: "+shortMsg(err), 0, false, state.CleanupConfirmed, "process group empty", a.clocks)
		// EnsureVerify failure (for example path already exists) is a
		// verification failure with diagnostics.
		return &runGateOut{passed: false, failureDetail: "verification setup failed: " + shortMsg(err)}, nil
	}
	if err := store.CheckCheckout(ctx, verifyPath, a.candidate, a.parentEnv); err != nil {
		_ = completeGitIntent(w, setupSeq, a.taskID, a.taskParent, a.candidate, "verification checkout drift: "+shortMsg(err), 0, false, state.CleanupConfirmed, "process group empty", a.clocks)
		return &runGateOut{passed: false, failureDetail: "verification checkout drift: " + shortMsg(err)}, nil
	}
	if serr := completeGitIntent(w, setupSeq, a.taskID, a.taskParent, a.candidate, "verification checkout ready", 0, true, state.CleanupConfirmed, "process group empty", a.clocks); serr != nil {
		return nil, serr
	}
	// Resolve gate executables in plan order from the approval fingerprint.
	snap := w.Snapshot()
	gatePaths := snap.Approval.GatePaths
	gateHashes := snap.Approval.GateSHA256
	if len(gatePaths) < len(a.task.Verification) {
		return nil, fmt.Errorf("controller: gate fingerprint mismatch")
	}
	// Gate paths are in task and command order across all tasks; for a
	// single-task plan the order matches the task verification order.
	// Compute the offset for this task (zero in the single-task slice).
	for gi, gate := range a.task.Verification {
		snap = w.Snapshot()
		lim := approvalLimits(snap)
		var remainingTask, remainingRun time.Duration
		if a.clocks != nil {
			remainingTask = a.clocks.remainingTask(lim)
			remainingRun = a.clocks.remainingRun(lim)
		} else {
			var tms int64
			for _, t := range snap.Tasks {
				if t.ID == a.taskID {
					tms = t.ActiveMs
				}
			}
			remainingTask = lim.TaskTimeout - time.Duration(tms)*time.Millisecond
			remainingRun = lim.RunTimeout - time.Duration(snap.RunActiveMs)*time.Millisecond
		}
		if remainingTask <= 0 || remainingRun <= 0 {
			out.passed = false
			out.failureDetail = "limit_reached: active budget exhausted during verification"
			return out, nil
		}
		deadline := clampGate(lim, gate, remainingTask, remainingRun)
		if deadline <= 0 {
			out.passed = false
			out.failureDetail = "limit_reached: no budget for gate " + gate.Name
			return out, nil
		}
		// Recheck approved executable identity before use: a replaced
		// gate binary must never pass as the approved one. Drift is checked
		// before persisting the gate intent so no reservation is consumed;
		// the failure is reported as verification setup drift and the
		// correction policy applies (persistent drift eventually blocks).
		exe := gatePaths[gi]
		if gi < len(gateHashes) && gateHashes[gi] != "" {
			if err := verifyExeIdentity(exe, gateHashes[gi]); err != nil {
				detail := "verification failed: gate " + gate.Name + " executable drift: " + shortMsg(err)
				out.passed = false
				out.failureDetail = detail
				return out, nil
			}
		}
		allowMs := deadline.Milliseconds()
		seq := snap.OpSeqHighWater + 1
		op := &state.Operation{Seq: seq, Kind: state.OpVerify, TaskID: a.taskID, State: state.OpIntended, InFlightAllowanceMs: allowMs, TaskParent: a.taskParent, Candidate: a.candidate}
		if err := w.CheckLaunchAllowed(); err != nil {
			return nil, err
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation = op
		for i := range nxt2.Tasks {
			if nxt2.Tasks[i].ID == a.taskID {
				nxt2.Tasks[i].State = state.TaskVerifying
			}
		}
		if a.clocks != nil {
			a.clocks.applyActive(&nxt2, a.taskID)
		}
		if err := w.Save(nxt2); err != nil {
			return nil, err
		}
		// Resolve working directory inside the verification checkout.
		dir := verifyPath
		if gate.Cwd != "." && gate.Cwd != "" {
			// Reject escapes; keep inside the checkout.
			clean := filepath.Clean(gate.Cwd)
			if clean == ".." || strings.HasPrefix(clean, "../") || filepath.IsAbs(clean) {
				if err := finishGate(w, seq, a, gate, allowMs, false, "verification failed: gate cwd escapes checkout", "", deadline, out, false, process.Result{}, a.clocks); err != nil {
					return nil, err
				}
				out.passed = false
				out.failureDetail = "verification failed: gate " + gate.Name + " cwd escapes checkout"
				return out, nil
			}
			dir = filepath.Join(verifyPath, clean)
		}
		args := []string{}
		if len(gate.Argv) > 1 {
			args = gate.Argv[1:]
		}
		childEnv, err := process.BuildEnv(a.parentEnv, snap.Approval.Config.Verification.InheritEnv, snap.Approval.Config.Verification.Env)
		if err != nil {
			return nil, err
		}
		start := time.Now()
		spec := process.Spec{Path: exe, Args: args, Dir: dir, Env: childEnv, Timeout: deadline, MaxOutput: 1 << 20}
		pres, runErr := runner.Run(ctx, spec)
		duration := time.Since(start)
		durationMs := duration.Milliseconds()
		if durationMs < 0 {
			durationMs = 0
		}
		cmdDesc := "gate " + gate.Name + " command " + exe
		if len(args) > 0 {
			cmdDesc += " " + strings.Join(args, " ")
		}
		cmdDesc += " cwd " + dir
		// Classify real launch, exit, cancellation, timeout and cleanup
		// evidence before acting. Cleanup is checked first: an uncertain
		// group fences even when the deadline also fired.
		if runErr != nil {
			detail := "verification failed: " + cmdDesc + " launch failed: " + shortMsg(runErr)
			if len(detail) > 512 {
				detail = detail[:512]
			}
			if err := finishGateWithDuration(w, seq, a, gate, durationMs, false, detail, "", deadline, out, false, pres, a.clocks); err != nil {
				return nil, err
			}
			out.passed = false
			out.failureDetail = detail
			// Clear the completed gate operation so the next correction
			// can proceed (fence lifted for confirmed cleanup).
			if err := clearCompletedOp(w); err != nil {
				return nil, err
			}
			return out, nil
		}
		if !pres.Started {
			detail := "verification failed: " + cmdDesc + " not started: " + pres.LaunchError
			if len(detail) > 512 {
				detail = detail[:512]
			}
			if err := finishGateWithDuration(w, seq, a, gate, durationMs, false, detail, "", deadline, out, false, pres, a.clocks); err != nil {
				return nil, err
			}
			out.passed = false
			out.failureDetail = detail
			if err := clearCompletedOp(w); err != nil {
				return nil, err
			}
			return out, nil
		}
		if pres.Cleanup != process.CleanupConfirmed {
			detail := "verification failed: " + cmdDesc + " cleanup " + pres.CleanupDetail
			excerpt := boundedExcerpt(append(pres.Stdout, pres.Stderr...))
			if len(detail) > 512 {
				detail = detail[:512]
			}
			if err := finishGateWithDuration(w, seq, a, gate, durationMs, false, detail, excerpt, deadline, out, true, pres, a.clocks); err != nil {
				return nil, err
			}
			out.passed = false
			out.uncertain = true
			out.failureDetail = detail
			return out, nil
		}
		if pres.TimedOut || pres.Cancelled {
			detail := "verification failed: " + cmdDesc + " timed out"
			excerpt := boundedExcerpt(append(pres.Stdout, pres.Stderr...))
			if len(excerpt) > 0 {
				detail += ": " + excerpt
			}
			if len(detail) > 512 {
				detail = detail[:512]
			}
			if err := finishGateWithDuration(w, seq, a, gate, durationMs, false, detail, excerpt, deadline, out, false, pres, a.clocks); err != nil {
				return nil, err
			}
			out.passed = false
			out.failureDetail = detail
			if err := clearCompletedOp(w); err != nil {
				return nil, err
			}
			return out, nil
		}
		// Truncation fails closed.
		if pres.StdoutTruncated || pres.StderrTruncated {
			detail := "verification failed: " + cmdDesc + " output truncated"
			if err := finishGateWithDuration(w, seq, a, gate, durationMs, false, detail, "", deadline, out, false, pres, a.clocks); err != nil {
				return nil, err
			}
			out.passed = false
			out.failureDetail = detail
			if err := clearCompletedOp(w); err != nil {
				return nil, err
			}
			return out, nil
		}
		if pres.ExitCode != 0 || pres.Signaled {
			detail := "verification failed: " + cmdDesc + " exit " + fmt.Sprint(pres.ExitCode)
			if pres.Signaled {
				detail += " signal " + pres.Signal
			}
			excerpt := boundedExcerpt(append(pres.Stdout, pres.Stderr...))
			if len(excerpt) > 0 {
				detail += ": " + excerpt
			}
			if len(detail) > 512 {
				detail = detail[:512]
			}
			if err := finishGateWithDuration(w, seq, a, gate, durationMs, false, detail, excerpt, deadline, out, false, pres, a.clocks); err != nil {
				return nil, err
			}
			out.passed = false
			out.failureDetail = detail
			if err := clearCompletedOp(w); err != nil {
				return nil, err
			}
			return out, nil
		}
		// Success: record gate evidence.
		excerpt := boundedExcerpt(append(pres.Stdout, pres.Stderr...))
		if err := finishGateWithDuration(w, seq, a, gate, durationMs, true, "gate "+gate.Name+" passed", excerpt, deadline, out, false, pres, a.clocks); err != nil {
			return nil, err
		}
		out.gateSeqs = append(out.gateSeqs, seq)
		if err := clearCompletedOp(w); err != nil {
			return nil, err
		}
		// Active time accounting happens in finishGate.
	}
	// After the suite, the checkout must still be clean and at the candidate.
	if err := store.CheckCheckout(ctx, verifyPath, a.candidate, a.parentEnv); err != nil {
		out.passed = false
		out.failureDetail = "verification failed: scratch tree drifted"
		return out, nil
	}
	return out, nil
}

func finishGateWithDuration(w *state.Writer, seq uint64, a *runGateArgs, gate validate.Gate, durationMs int64, passed bool, detail, excerpt string, deadline time.Duration, out *runGateOut, uncertain bool, pres process.Result, clocks *activeClocks) error {
	cleanup := state.CleanupConfirmed
	cleanupDetail := "process group empty"
	if uncertain {
		cleanup = state.CleanupUncertain
		cleanupDetail = "process group has survivors"
		if pres.CleanupDetail != "" {
			cleanupDetail = pres.CleanupDetail
		}
	} else if pres.Started && pres.CleanupDetail != "" && pres.Cleanup == process.CleanupConfirmed {
		cleanupDetail = pres.CleanupDetail
	}
	res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpVerify, TaskID: a.taskID, Passed: passed, DurationMs: durationMs, Detail: detail, OutputExcerpt: excerpt, Cleanup: cleanup, CleanupDetail: cleanupDetail, TaskParent: a.taskParent, Candidate: a.candidate, Phase: "verify:" + gate.Name}
	// StoreResult requires the current operation to match.
	if err := w.StoreResult(res); err != nil {
		return err
	}
	nxt := w.Snapshot()
	nxt.Revision++
	nxt.CurrentOperation.State = state.OpCompleted
	nxt.CurrentOperation.Cleanup = cleanup
	nxt.CurrentOperation.CleanupDetail = cleanupDetail
	if pres.Started {
		nxt.CurrentOperation.PID = pres.Pid
		nxt.CurrentOperation.PGID = pres.Pid
	}
	nxt.ResultRefs = append(append([]uint64{}, nxt.ResultRefs...), seq)
	nxt.GateHistory = append(append([]state.GateEvidence{}, nxt.GateHistory...), state.GateEvidence{OpSeq: seq, TaskID: a.taskID, GateName: gate.Name, Passed: passed, ResultSeq: seq})
	if clocks != nil {
		clocks.applyActive(&nxt, a.taskID)
	} else {
		nxt.RunActiveMs += durationMs
		for i := range nxt.Tasks {
			if nxt.Tasks[i].ID == a.taskID {
				nxt.Tasks[i].ActiveMs += durationMs
				if uncertain {
					nxt.Tasks[i].ActiveIncomplete = true
				}
			}
		}
	}
	if uncertain {
		nxt.RunActiveIncomplete = true
		for i := range nxt.Tasks {
			if nxt.Tasks[i].ID == a.taskID {
				nxt.Tasks[i].ActiveIncomplete = true
			}
		}
		if allowMsFor(w, seq) > durationMs {
			nxt.UncertainBudgetMs += allowMsFor(w, seq) - durationMs
		}
	}
	if err := w.Save(nxt); err != nil {
		return err
	}
	rec := InvocationRecord{Seq: seq, Role: "", Phase: "verify:" + gate.Name, Deadline: deadline, DurationMs: durationMs, Passed: passed}
	out.records = append(out.records, rec)
	return nil
}

func allowMsFor(w *state.Writer, seq uint64) int64 {
	if op := w.Snapshot().CurrentOperation; op != nil && op.Seq == seq {
		return op.InFlightAllowanceMs
	}
	return 0
}

func finishGate(w *state.Writer, seq uint64, a *runGateArgs, gate validate.Gate, allowMs int64, passed bool, detail, excerpt string, deadline time.Duration, out *runGateOut, uncertain bool, pres process.Result, clocks *activeClocks) error {
	return finishGateWithDuration(w, seq, a, gate, 0, passed, detail, excerpt, deadline, out, uncertain, pres, clocks)
}

func addGateRecord() {}

func shortCommit(s string) string {
	if len(s) > 12 {
		return s[:12]
	}
	if s == "" {
		return "none"
	}
	return s
}

func shortMsg(err error) string {
	s := err.Error()
	if len(s) > 300 {
		s = s[:300]
	}
	return s
}

func clearCompletedOp(w *state.Writer) error {
	snap := w.Snapshot()
	if snap.CurrentOperation == nil {
		return nil
	}
	if snap.HasUnresolvedExecution() {
		return fmt.Errorf("controller: cannot clear unresolved execution")
	}
	nxt := snap
	nxt.Revision++
	nxt.CurrentOperation = nil
	return w.Save(nxt)
}
