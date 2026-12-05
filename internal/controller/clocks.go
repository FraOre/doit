package controller

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/FraOre/doit/internal/process"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
	"github.com/FraOre/doit/internal/workspace"
)

// activeClocks tracks monotonic run and task execution budgets from their
// approved activation boundaries. The run clock starts when the controller
// enters running; the task clock starts when the task activates and runs
// while the controller is working on it. Live budgets are derived from the
// persisted base plus exact elapsed time, accumulated before rounding, so
// sub-millisecond segments and controller work (checkout preparation,
// sealing, verification setup, publication) are included. Uncertain
// debits stay separate in UncertainBudgetMs.
type activeClocks struct {
	runBaseMs   int64
	taskBaseMs  int64
	runDebitMs  int64
	taskDebitMs int64
	runStart    time.Time
	taskStart   time.Time
	now         func() time.Time
	taskElapsed time.Duration
	plan        *planExecution
}

func newActiveClocks(runBaseMs, taskBaseMs int64) *activeClocks {
	return &activeClocks{
		runBaseMs:  runBaseMs,
		taskBaseMs: taskBaseMs,
		runStart:   time.Now(),
		now:        time.Now,
	}
}

func (c *activeClocks) startTask() { c.taskStart = c.now() }

func (c *activeClocks) stopTask() { c.stopTaskAt(c.now()) }

func (c *activeClocks) stopTaskAt(at time.Time) {
	if !c.taskStart.IsZero() {
		c.taskElapsed += max(0, at.Sub(c.taskStart))
		c.taskStart = time.Time{}
	}
}

func (c *activeClocks) checkLaunch(w *state.Writer) error {
	if c == nil || c.plan == nil {
		return w.CheckLaunchAllowed()
	}
	p := c.plan
	if err := p.ctx.Err(); err != nil {
		return err
	}
	if p.hold != "" {
		return fmt.Errorf("controller: launches stopped: %w", state.ErrFenced)
	}
	owned := make([]uint64, 0, len(p.running))
	for seq := range p.running {
		owned = append(owned, seq)
	}
	return w.CheckOwnedLaunchAllowed(owned)
}

// anchorIntent records the measured checkpoints underlying a subprocess's
// allowance so crash recovery can subtract already observed active time.
func (c *activeClocks) anchorIntent(op *state.Operation) {
	if c != nil && c.plan != nil {
		op.RunActiveAtIntentMs = c.liveRunMs()
		op.TaskActiveAtIntentMs = c.liveTaskMs()
	}
}

func (c *activeClocks) liveRun() time.Duration {
	if c == nil {
		return 0
	}
	d := time.Duration(c.runBaseMs)*time.Millisecond + c.now().Sub(c.runStart)
	if d < 0 {
		return 0
	}
	return d
}

func (c *activeClocks) liveTask() time.Duration {
	if c == nil {
		return 0
	}
	d := time.Duration(c.taskBaseMs)*time.Millisecond + c.taskElapsed
	if !c.taskStart.IsZero() {
		d += c.now().Sub(c.taskStart)
	}
	if d < 0 {
		return 0
	}
	return d
}

func (c *activeClocks) liveRunMs() int64 {
	ms := c.liveRun().Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
}

func (c *activeClocks) liveTaskMs() int64 {
	ms := c.liveTask().Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
}

func (c *activeClocks) remainingRun(lim validate.Limits) time.Duration {
	return lim.RunTimeout - c.liveRun() - time.Duration(max(0, c.runDebitMs))*time.Millisecond
}

func (c *activeClocks) remainingTask(lim validate.Limits) time.Duration {
	return lim.TaskTimeout - c.liveTask() - time.Duration(max(0, c.taskDebitMs))*time.Millisecond
}

func (c *activeClocks) budgetContext(ctx context.Context, lim validate.Limits) (context.Context, context.CancelFunc) {
	return context.WithTimeout(ctx, c.remaining(lim))
}

func (c *activeClocks) remaining(lim validate.Limits) time.Duration {
	remaining := c.remainingRun(lim)
	if !c.taskStart.IsZero() {
		remaining = min(remaining, c.remainingTask(lim))
	}
	return remaining
}

// applyActive persists the live measured totals at a durable boundary. It
// takes the maximum to keep the ledger monotonic even if the clock is
// queried twice within the same millisecond.
func (c *activeClocks) applyActive(snap *state.Snapshot, taskID string) {
	if c == nil || snap == nil {
		return
	}
	liveRun := c.liveRunMs()
	if liveRun > snap.RunActiveMs {
		snap.RunActiveMs = liveRun
	}
	for i := range snap.Tasks {
		task := &snap.Tasks[i]
		switch {
		case c.plan != nil:
			task.ActiveMs = max(task.ActiveMs, c.plan.tasks[task.ID].clock.liveTaskMs())
		case task.ID == taskID:
			task.ActiveMs = max(task.ActiveMs, c.liveTaskMs())
		}
	}
}

// verifyExeIdentity rechecks an approved executable fingerprint before use.
// A replaced executable must never be executed as the approved one.
func verifyExeIdentity(path, expectedSHA string) error {
	if path == "" || expectedSHA == "" {
		return fmt.Errorf("controller: executable fingerprint is missing")
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("controller: cannot inspect executable: %v", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("controller: cannot hash executable: %v", err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != strings.ToLower(expectedSHA) {
		return fmt.Errorf("controller: executable drift: %s identity mismatch", path)
	}
	return nil
}

// session history keys: implementation sessions are retained durably so a
// fresh review cannot reuse any earlier implementation identity. The
// Sessions map stays backward compatible: history entries use a distinct
// prefix and ordinary role keys keep their latest value.
const implHistoryPrefix = "impl-history:"
const reviewHistoryPrefix = "review-history:"

func recordImplSession(sessions map[string]string, sessionID string) {
	if sessions == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	// Keep the latest role keys intact; add a history entry keyed by the
	// session itself so earlier identities are never forgotten.
	key := historyKey(implHistoryPrefix, sessionID)
	if _, ok := sessions[key]; !ok {
		sessions[key] = sessionID
	}
}

func recordReviewSession(sessions map[string]string, sessionID string) {
	if sessions == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	key := historyKey(reviewHistoryPrefix, sessionID)
	if _, ok := sessions[key]; !ok {
		sessions[key] = sessionID
	}
}

func historyKey(prefix, sessionID string) string {
	h := sha256.Sum256([]byte(sessionID))
	return prefix + hex.EncodeToString(h[:])
}

func collectImplSessions(sessions map[string]string) map[string]bool {
	out := map[string]bool{}
	for k, v := range sessions {
		if strings.HasPrefix(k, implHistoryPrefix) && v != "" {
			out[v] = true
		}
	}
	return out
}

func collectReviewSessions(sessions map[string]string) map[string]bool {
	out := map[string]bool{}
	for k, v := range sessions {
		if strings.HasPrefix(k, reviewHistoryPrefix) && v != "" {
			out[v] = true
		}
	}
	return out
}

// runGitIntent persists a durable unpaid Git intent before a side-effecting
// Git operation (workspace creation, sealing, verification setup). The
// intent authorizes the operation's process group and preserves evidence
// for recovery. It returns the operation sequence to be completed after the
// Git work.
func runGitIntent(w *state.Writer, taskID, taskParent, candidate, attempt string, clocks *activeClocks) (uint64, error) {
	return runBoundGitIntent(w, &state.Operation{TaskID: taskID, TaskParent: taskParent, Candidate: candidate, Attempt: attempt}, clocks)
}

func runBoundGitIntent(w *state.Writer, op *state.Operation, clocks *activeClocks) (uint64, error) {
	snap := w.Snapshot()
	if err := verifyExeIdentity(snap.Approval.GitPath, snap.Approval.GitSHA256); err != nil {
		return 0, err
	}
	return saveGitIntent(w, op, clocks)
}

func saveGitIntent(w *state.Writer, op *state.Operation, clocks *activeClocks) (uint64, error) {
	snap := w.Snapshot()
	seq := snap.OpSeqHighWater + 1
	op.Seq, op.Kind, op.State = seq, state.OpGit, state.OpIntended
	if clocks != nil {
		lim := approvalLimits(snap)
		op.InFlightAllowanceMs = allowanceMs(clocks.remaining(lim))
		clocks.anchorIntent(op)
	}
	if err := clocks.checkLaunch(w); err != nil {
		return 0, err
	}
	nxt := w.Snapshot()
	nxt.Revision++
	nxt.CurrentOperation = op
	if clocks != nil && clocks.plan != nil && op.Attempt != "" && op.Candidate == "" {
		if task := taskSnapshot(&nxt, op.TaskID); task != nil && task.WaitReason == "integration_lane" {
			task.WaitReason = ""
		}
	}
	if clocks != nil {
		clocks.applyActive(&nxt, op.TaskID)
	}
	if err := w.Save(nxt); err != nil {
		return 0, err
	}
	return seq, nil
}

// completeGitIntent records the Git outcome and clears the intent when
// cleanup is confirmed. Uncertain cleanup keeps the root-wide fence intact
// for reconciliation. Durability failures are propagated.
func completeGitIntent(w *state.Writer, seq uint64, taskID, taskParent, candidate, detail string, durationMs int64, passed bool, clocks *activeClocks) error {
	cleanup, cleanupDetail := gitCleanup(w)
	res := state.Result{
		Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(),
		Kind: state.OpGit, TaskID: taskID, Passed: passed,
		DurationMs: durationMs, Detail: detail,
		Cleanup: cleanup, CleanupDetail: cleanupDetail,
		TaskParent: taskParent, Candidate: candidate, Phase: "git",
	}
	snap := w.Snapshot()
	if clocks.plan != nil && passed && cleanup == state.CleanupConfirmed {
		switch detail {
		case "sealed":
			res.Phase = "git:seal"
		case "integrate candidate":
			res.Phase = "git:integrate"
		}
		res.Attempt = snap.CurrentOperation.Attempt
		applyCandidateResult(&snap, res)
		if reviewCheckoutPrepared(res) {
			taskSnapshot(&snap, taskID).ReviewHead = candidate
		}
	}
	return finishProcess(w, snap, res, clocks)
}

// applyCandidateResult installs the anchored candidate in the same revision
// that references the Git result. A recovery pass can apply it again safely.
func applyCandidateResult(snap *state.Snapshot, result state.Result) {
	transition := candidateTransition(result)
	if transition == "" {
		return
	}
	task := taskSnapshot(snap, result.TaskID)
	if task == nil {
		return
	}
	if transition == "git:seal" {
		task.GateOpSeqs, task.ReviewOpSeq, task.HandoffResultSeq, task.GateFailure = nil, 0, 0, ""
		task.VerificationCheckout = ""
	}
	task.TaskParent, task.Candidate, task.Attempt = result.TaskParent, result.Candidate, result.Attempt
	task.IntegratedCheckpoint = ""
	if transition == "git:integrate" || result.TaskParent == snap.ApprovedTip {
		task.IntegratedCheckpoint = result.Candidate
	}
	task.State = state.TaskVerifying
	task.WaitReason = ""
}

func candidateTransition(result state.Result) string {
	if result.Kind != state.OpGit || !result.Passed || result.Cleanup != state.CleanupConfirmed ||
		result.TaskParent == "" || result.Attempt == "" || result.Candidate == "" {
		return ""
	}
	switch {
	case result.Phase == "git:seal" || (result.Phase == "git" && result.Detail == "sealed"):
		return "git:seal"
	case result.Phase == "git:integrate" || (result.Phase == "git" && result.Detail == "integrate candidate"):
		return "git:integrate"
	default:
		return ""
	}
}

// gitExecution keeps storage failures distinct from Git errors even when a
// workspace diagnostic formats an underlying command error as text.
type gitExecution struct {
	err error
}

func (c *activeClocks) gitContext(ctx context.Context, w *state.Writer, lim validate.Limits) (context.Context, context.CancelFunc, *gitExecution) {
	ctx, cancel := c.budgetContext(ctx, lim)
	execution := &gitExecution{}
	ctx = workspace.WithGitProcessRunner(ctx, func(ctx context.Context, runner *process.Runner, command string, spec process.Spec) (process.Result, error) {
		if execution.err != nil {
			return process.Result{}, execution.err
		}
		result, runErr, saveErr := runObserved(ctx, runner, spec, func(pid int) error {
			snap := w.Snapshot()
			op := snap.CurrentOperation
			op.State = state.OpStarted
			op.GitProcesses = append(op.GitProcesses, state.GitProcess{
				Command: command, PID: pid, PGID: pid,
			})
			snap.Revision++
			c.applyActive(&snap, op.TaskID)
			return w.Save(snap)
		})
		if saveErr != nil {
			execution.err = saveErr
			return result, saveErr
		}
		if result.Started {
			snap := w.Snapshot()
			op := snap.CurrentOperation
			child := &op.GitProcesses[len(op.GitProcesses)-1]
			child.Cleanup = result.Cleanup.String()
			child.CleanupDetail = boundedText(result.CleanupDetail, 4096)
			child.Exited, child.ExitCode = result.Exited, result.ExitCode
			child.TimedOut, child.Cancelled, child.Signal = result.TimedOut, result.Cancelled, result.Signal
			child.RefTransactionCommitted = op.Kind == state.OpPublish && command == "git update-ref" &&
				workspace.RefTransactionCommitted(result, runErr)
			snap.Revision++
			c.applyActive(&snap, op.TaskID)
			if err := w.Save(snap); err != nil {
				execution.err = err
				return result, err
			}
		}
		return result, runErr
	})
	return ctx, cancel, execution
}

func gitCommandStarted(w *state.Writer, command string) bool {
	for _, child := range w.Snapshot().CurrentOperation.GitProcesses {
		if child.Command == command {
			return true
		}
	}
	return false
}

func gitCleanup(w *state.Writer) (string, string) {
	children := w.Snapshot().CurrentOperation.GitProcesses
	if len(children) > 0 {
		last := children[len(children)-1]
		return last.Cleanup, last.CleanupDetail
	}
	return state.CleanupConfirmed, "no Git subprocess started"
}

func allowanceMs(d time.Duration) int64 {
	if d <= 0 {
		return 0
	}
	return (d + time.Millisecond - 1).Milliseconds()
}

func markUncertain(snap *state.Snapshot, op *state.Operation, durationMs int64, concurrent bool) {
	snap.RunActiveIncomplete = true
	debit := max(0, op.InFlightAllowanceMs-durationMs)
	if concurrent {
		snap.UncertainBudgetMs = max(snap.UncertainBudgetMs, snap.RunDebitAtStartMs+debit)
	} else {
		snap.UncertainBudgetMs += debit
	}
	for i := range snap.Tasks {
		if snap.Tasks[i].ID == op.TaskID {
			snap.Tasks[i].ActiveIncomplete = true
			snap.Tasks[i].UncertainBudgetMs += debit
		}
	}
}

// runManaged makes process identity durable while the intent is current.
// If the write fails, cancel through the runner's owned group and return
// the durability error after cleanup. The unresolved intent remains fenced.
func runManaged(ctx context.Context, w *state.Writer, runner *process.Runner, spec process.Spec) (process.Result, error, error) {
	return runObserved(ctx, runner, spec, func(pid int) error {
		snap := w.Snapshot()
		snap.Revision++
		snap.CurrentOperation.State = state.OpStarted
		snap.CurrentOperation.PID = pid
		snap.CurrentOperation.PGID = pid
		return w.Save(snap)
	})
}

type processCompletion struct {
	result process.Result
	err    error
}

type planContextKey struct{}

// The controller persists events while a worker owns the subprocess. Disk
// latency cannot delay the subprocess's deadline or stream draining.
func runObserved(ctx context.Context, runner *process.Runner, spec process.Spec, saveStart func(int) error) (process.Result, error, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	started := make(chan int, 1)
	done := make(chan processCompletion, 1)
	spec.OnStart = func(pid int) { started <- pid }
	var events <-chan developerEvent
	p, _ := ctx.Value(planContextKey{}).(*planExecution)
	if p != nil {
		p.poll()
		events = p.events
		spec.StartGuard = p.guardStart
	}
	go func() {
		result, err := runner.Run(ctx, spec)
		if p != nil {
			p.observeCleanup(result, err)
		}
		done <- processCompletion{result, err}
	}()
	var saveErr error
	save := func(pid int) {
		saveErr = saveStart(pid)
		if saveErr != nil {
			cancel()
		}
		started = nil
	}
	for {
		select {
		case pid := <-started:
			save(pid)
		case event := <-events:
			p.consume(event)
			if p.err != nil {
				cancel()
			}
		case completion := <-done:
			if completion.result.Started && started != nil {
				save(<-started)
			}
			if p != nil && saveErr == nil {
				p.poll()
				saveErr = p.err
			}
			return completion.result, completion.err, saveErr
		}
	}
}

func processFailure(result process.Result, runErr error) (detail string, uncertain bool) {
	switch {
	case runErr != nil:
		return shortMsg(runErr), true
	case !result.Started:
		return "not started: " + result.LaunchError, false
	case result.Cleanup != process.CleanupConfirmed:
		return "cleanup unconfirmed: " + result.CleanupDetail, true
	case result.TimedOut:
		return "timed out", false
	case result.Cancelled:
		return "cancelled", false
	case result.Signaled:
		return "exited by signal: " + result.Signal, false
	case !result.Exited || result.ExitCode != 0:
		return fmt.Sprintf("process exit %d", result.ExitCode), false
	case result.StdoutTruncated || result.StderrTruncated:
		return "output truncated", false
	default:
		return "", false
	}
}

func finishProcess(w *state.Writer, snap state.Snapshot, result state.Result, clocks *activeClocks) error {
	op := snap.CurrentOperation
	background := op == nil || op.Seq != result.Seq
	index := -1
	if background {
		for i, pending := range snap.Operations {
			if pending.Seq == result.Seq {
				op, index = pending, i
				break
			}
		}
		if index < 0 {
			return fmt.Errorf("controller: no intent for result %d", result.Seq)
		}
	}
	result.Attempt = op.Attempt
	result.VerificationCheckout = op.VerificationCheckout
	result.GitProcesses = op.GitProcesses
	if result.VerificationCheckout != "" && result.Passed && result.Cleanup == state.CleanupConfirmed {
		taskSnapshot(&snap, result.TaskID).VerificationCheckout = result.VerificationCheckout
	}
	if err := w.StoreResult(result); err != nil {
		return err
	}
	snap.Revision++
	op.State = state.OpCompleted
	op.Cleanup = result.Cleanup
	op.CleanupDetail = result.CleanupDetail
	op.SessionID = result.SessionID
	snap.ResultRefs = append(snap.ResultRefs, result.Seq)
	if clocks.plan != nil {
		if task := taskSnapshot(&snap, result.TaskID); task != nil {
			task.LastOperationSeq = max(task.LastOperationSeq, result.Seq)
		}
	}
	clocks.applyActive(&snap, result.TaskID)
	if result.Cleanup == state.CleanupUncertain {
		markUncertain(&snap, op, result.DurationMs, clocks.plan != nil)
	}
	if err := w.Save(snap); err != nil {
		return err
	}
	if result.Cleanup == state.CleanupUncertain {
		return nil
	}
	if !background {
		return clearCompletedOp(w)
	}
	snap = w.Snapshot()
	snap.Revision++
	snap.Operations = append(snap.Operations[:index], snap.Operations[index+1:]...)
	return w.Save(snap)
}
