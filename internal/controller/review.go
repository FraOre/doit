package controller

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/FraOre/doit/internal/native"
	"github.com/FraOre/doit/internal/process"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
	"github.com/FraOre/doit/internal/workspace"
)

type runReviewArgs struct {
	w                           *state.Writer
	store                       *workspace.Store
	runner                      *process.Runner
	task                        validate.Task
	taskID                      string
	candidate                   string
	taskParent                  string
	attempt                     string
	parentEnv                   []string
	reviewer                    *FakeReviewer
	native                      *nativeAgents
	gateCount                   int
	gateEvidence, priorFindings string
	// For independent review after takeover, the caller sets independent=true
	// and the session handling uses a fresh independent key.
	independent bool
	// reviewHead tracks the review checkout HEAD across retries in this run.
	// When non-nil, it overrides history-derived expectedPrev and is updated
	// after each successful checkout transition, so a retry on the same
	// candidate does not fail the HEAD check after a prior attempt already
	// moved the checkout.
	reviewHead *string
	clocks     *activeClocks
}

type runReviewOut struct {
	record        InvocationRecord
	verdict       string
	handoff       Handoff
	blockReason   string
	reviewSeq     uint64
	launchFailed  bool
	malformed     bool
	uncertain     bool
	pauseReason   string
	diagnostics   string
	priorFindings string
}

func runReviewTurn(ctx context.Context, a *runReviewArgs) (*runReviewOut, error) {
	w := a.w
	snap := w.Snapshot()
	lim := approvalLimits(snap)
	if reason := reviewCapacity(snap, lim, a.taskID, 1); reason != "" {
		return &runReviewOut{verdict: "blocked", blockReason: reason}, nil
	}
	if reason := usageHold(snap.Usage[state.RoleReviewer], lim.ReviewerTokens); reason != "" {
		return &runReviewOut{pauseReason: "reviewer " + reason}, nil
	}
	if a.clocks.remainingTask(lim) <= 0 || a.clocks.remainingRun(lim) <= 0 {
		return &runReviewOut{verdict: "blocked", blockReason: "limit_reached: active budget exhausted"}, nil
	}
	cfg := snap.Approval.Config.Reviewer
	exe := snap.Approval.RevPath
	if err := verifyExeIdentity(exe, snap.Approval.RevSHA256); err != nil {
		return &runReviewOut{verdict: "blocked", blockReason: shortMsg(err)}, nil
	}
	childEnv, err := process.BuildEnv(a.parentEnv, cfg.InheritEnv, cfg.Env)
	if err != nil {
		return nil, err
	}
	key := revSessionKey(a.taskID)
	if a.independent {
		key = indepSessionKey(a.taskID)
	}
	resumeID := ""
	if snap.Approval.Config.Sessions.Review != "fresh" {
		resumeID = snap.Sessions[key]
	}

	reviewPath, setup, err := prepareReviewCheckout(ctx, a)
	if err != nil || setup != nil {
		return setup, err
	}

	if a.clocks.plan != nil && a.clocks.plan.resumed && snap.Approval.Config.Sessions.Review != "fresh" {
		if err := verifyRecoveredSession(snap, a.taskID, phaseName(a.independent), key, reviewPath, childEnv, false); err != nil {
			return &runReviewOut{verdict: "blocked", blockReason: err.Error()}, nil
		}
	}

	deadline := clampAgent(lim, a.clocks.remainingTask(lim), a.clocks.remainingRun(lim))
	if deadline <= 0 {
		return &runReviewOut{verdict: "blocked", blockReason: "limit_reached: active budget exhausted"}, nil
	}
	if err := verifyExeIdentity(exe, snap.Approval.RevSHA256); err != nil {
		return &runReviewOut{verdict: "blocked", blockReason: shortMsg(err)}, nil
	}
	if err := a.clocks.checkLaunch(w); err != nil {
		return nil, err
	}
	nxt := w.Snapshot()
	seq := nxt.OpSeqHighWater + 1
	var prompt string
	var nativeEvidence *state.NativeSession
	if a.native != nil {
		if err := verifyExeIdentity(snap.Approval.ConfigPath, snap.Approval.ConfigSHA256); err != nil {
			return &runReviewOut{pauseReason: "approval drift: " + shortMsg(err)}, nil
		}
		nativeEvidence, err = nativeSession(a.native.evidence.CodexVersion, reviewPath, resumeID, childEnv, false)
		if err != nil {
			return &runReviewOut{verdict: "blocked", blockReason: shortMsg(err)}, nil
		}
		if err := checkNativeResume(snap, nativeEvidence); err != nil {
			return &runReviewOut{verdict: "blocked", blockReason: shortMsg(err)}, nil
		}
		prompt, err = native.BuildReviewPrompt(a.task, FormatOpID(seq), a.taskParent, a.candidate, a.gateCount, a.gateEvidence, a.priorFindings)
		if err != nil {
			return &runReviewOut{verdict: "blocked", blockReason: shortMsg(err)}, nil
		}
		deadline = clampAgent(lim, a.clocks.remainingTask(lim), a.clocks.remainingRun(lim))
		if deadline <= 0 {
			return &runReviewOut{verdict: "blocked", blockReason: "limit_reached: active budget exhausted"}, nil
		}
	}
	nxt.Revision++
	nxt.CurrentOperation = state.PaidReviewIntent(seq, a.taskID, allowanceMs(deadline))
	nxt.CurrentOperation.TaskParent, nxt.CurrentOperation.Candidate = a.taskParent, a.candidate
	nxt.CurrentOperation.Attempt, nxt.CurrentOperation.Native = a.attempt, nativeEvidence
	nxt.Reservations.ReviewerInvocations++
	nxt.Reservations.ReviewCycles[a.taskID]++
	for i := range nxt.Tasks {
		if nxt.Tasks[i].ID == a.taskID {
			nxt.Tasks[i].State = state.TaskReviewing
		}
	}
	a.clocks.anchorIntent(nxt.CurrentOperation)
	a.clocks.applyActive(&nxt, a.taskID)
	launchCtx, cancelLaunch := context.WithTimeout(ctx, deadline)
	defer cancelLaunch()
	if err := w.Save(nxt); err != nil {
		return nil, err
	}

	var out *runReviewOut
	if a.native != nil {
		out, err = settleNativeReview(launchCtx, a, seq, key, cfg.Model, resumeID, reviewPath, prompt, deadline)
	} else {
		out, err = settleFakeReview(launchCtx, a, seq, key, cfg.Model, resumeID, deadline, process.Spec{
			Path: exe, Args: cfg.Argv[1:], Dir: reviewPath, Env: childEnv,
		})
	}
	if err != nil || out.uncertain || !out.record.Started || (a.clocks.plan != nil && ctx.Err() != nil) {
		return out, err
	}

	// The paid result is durable before Git starts. Only a separate, settled
	// checkout check can make the recorded payload an accepted verdict.
	checkSeq, err := runGitIntent(w, a.taskID, a.taskParent, a.candidate, a.attempt, a.clocks)
	if err != nil {
		return nil, err
	}
	checkStart := time.Now()
	workCtx, cancelWork, git := a.clocks.gitContext(ctx, w, lim)
	err = a.store.CheckCheckout(workCtx, reviewPath, a.candidate, a.parentEnv)
	expired := workCtx.Err() == context.DeadlineExceeded
	cancelWork()
	if git.err != nil {
		return nil, git.err
	}
	detail := "review checkout unchanged"
	if err != nil {
		detail = "review checkout integrity: " + shortMsg(err)
	}
	cleanup, cleanupDetail := gitCleanup(w)
	checkResult := state.Result{
		Version: state.SnapshotVersion, Seq: checkSeq, RunID: w.RunID(), Kind: state.OpGit, TaskID: a.taskID,
		TaskParent: a.taskParent, Candidate: a.candidate, Phase: "git:review-checkout",
		DurationMs: time.Since(checkStart).Milliseconds(), Passed: err == nil,
		Detail: detail, Cleanup: cleanup, CleanupDetail: cleanupDetail,
	}
	if saveErr := finishProcess(w, w.Snapshot(), checkResult, a.clocks); saveErr != nil {
		return nil, saveErr
	}
	if err != nil {
		switch {
		case a.store.ExecutionUncertain():
			out.uncertain, out.diagnostics = true, detail
		case expired:
			out.blockReason = "limit_reached: active budget exhausted during review checkout verification"
		default:
			out.blockReason = detail
		}
		out.verdict, out.launchFailed, out.malformed, out.record.Passed = "", false, false, false
		return out, nil
	}
	if out.verdict != "" {
		nxt = w.Snapshot()
		nxt.Revision++
		nxt.ReviewHistory = append(nxt.ReviewHistory, state.VerdictEvidence{
			OpSeq: seq, TaskID: a.taskID, Verdict: out.verdict, Candidate: a.candidate, ResultSeq: seq, CheckoutCheckSeq: checkSeq,
		})
		a.clocks.applyActive(&nxt, a.taskID)
		if err := w.Save(nxt); err != nil {
			return nil, err
		}
	}
	return out, nil
}

func prepareReviewCheckout(ctx context.Context, a *runReviewArgs) (string, *runReviewOut, error) {
	// Prepare the review checkout under a separate unpaid Git intent.
	w := a.w
	lim := approvalLimits(w.Snapshot())
	gitSeq, err := runGitIntent(w, a.taskID, a.taskParent, a.candidate, a.attempt, a.clocks)
	if err != nil {
		return "", nil, err
	}
	gitStart := time.Now()
	workCtx, cancelWork, git := a.clocks.gitContext(ctx, w, lim)
	reviewPath, err := a.store.EnsureReview(workCtx, a.taskID, *a.reviewHead, a.candidate, a.parentEnv)
	expired := workCtx.Err() == context.DeadlineExceeded
	cancelWork()
	if git.err != nil {
		return "", nil, git.err
	}
	detail := "review checkout ready"
	if err != nil {
		detail = "review checkout: " + shortMsg(err)
	}
	if saveErr := completeGitIntent(w, gitSeq, a.taskID, a.taskParent, a.candidate, detail, time.Since(gitStart).Milliseconds(), err == nil, a.clocks); saveErr != nil {
		return "", nil, saveErr
	}
	if a.store.ExecutionUncertain() {
		return "", &runReviewOut{uncertain: true, diagnostics: detail}, nil
	}
	if err != nil {
		if expired {
			detail = "limit_reached: active budget exhausted before review"
		}
		return "", &runReviewOut{verdict: "blocked", blockReason: detail}, nil
	}
	*a.reviewHead = a.candidate

	return reviewPath, nil, nil
}

func settleFakeReview(launchCtx context.Context, a *runReviewArgs, seq uint64, key, model, resumeID string, deadline time.Duration, spec process.Spec) (*runReviewOut, error) {
	w := a.w
	start := time.Now()
	spec.Timeout, spec.MaxOutput = deadline, 1<<20
	pres, runErr, startErr := runManaged(launchCtx, w, a.runner, spec)
	if startErr != nil {
		return nil, startErr
	}
	duration := time.Since(start).Milliseconds()
	failure, uncertain := processFailure(pres, runErr)
	phase := phaseName(a.independent)
	out := &runReviewOut{reviewSeq: seq, record: InvocationRecord{
		Seq: seq, Role: state.RoleReviewer, Phase: phase, Deadline: deadline, ResumeID: resumeID, Model: model, DurationMs: duration, Started: pres.Started,
	}}
	result := state.Result{
		Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID,
		TaskParent: a.taskParent, Candidate: a.candidate, Phase: phase, Model: model, DurationMs: duration,
		PID: pres.Pid, PGID: pres.Pid, Cleanup: state.CleanupConfirmed, CleanupDetail: pres.CleanupDetail,
	}
	nxt := w.Snapshot()
	if failure == "" && a.reviewer.next >= len(a.reviewer.Steps) {
		failure = "fake reviewer produced no verdict"
	}
	var step ReviewStep
	if failure == "" {
		step = a.reviewer.Steps[a.reviewer.next]
		a.reviewer.next++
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
			failure = "simulated review timeout"
		case !validSessionID(sessionID):
			failure = "session_unverified: invalid review session"
			result.SessionID = ""
		case resumeID != "" && sessionID != resumeID:
			failure = "session_unverified: returned review session does not match resumed session"
		case implSessions[sessionID] || (resumeID == "" && reviewSessions[sessionID]):
			failure = "session_unverified: review session was already used"
		default:
			nxt.Sessions[key] = sessionID
			if step.Diagnostic != nil {
				// Diagnostics are supplemental evidence. The checkout
				// integrity check below still runs when they fail.
				_ = step.Diagnostic(spec.Dir)
			}
		}
		recordReviewSession(nxt.Sessions, result.SessionID)
	}
	if pres.Started {
		addUsage(&nxt, state.RoleReviewer, result.InputTokens, result.OutputTokens, result.CachedTokens)
	}
	out.record.Input, out.record.Output, out.record.Cached = result.InputTokens, result.OutputTokens, result.CachedTokens
	if failure == "" {
		raw := fakeVerdict(step, a, seq)
		verdict, summary, reason, findings, decisions, handoff, err := ValidateReviewVerdict(raw, a.taskID, FormatOpID(seq), a.candidate, len(a.task.AcceptanceCriteria))
		result.OutputExcerpt = boundedExcerpt(raw)
		if err != nil {
			result.Detail = "invalid verdict: " + shortMsg(err)
			out.malformed, out.diagnostics = true, result.Detail
		} else {
			result.Detail = buildReviewDetail(verdict, summary, handoff, findings, decisions)
			result.Passed = verdict == "approved"
			out.verdict, out.handoff, out.blockReason = verdict, handoff, reason
		}
	} else {
		result.Detail = failure
		result.OutputExcerpt = boundedExcerpt(append(pres.Stdout, pres.Stderr...))
		out.launchFailed, out.uncertain, out.diagnostics = !uncertain, uncertain, failure
		if uncertain {
			result.Cleanup, result.CleanupDetail = state.CleanupUncertain, failure
		}
	}
	if err := finishProcess(w, nxt, result, a.clocks); err != nil {
		return nil, err
	}
	out.record.Passed = result.Passed
	return out, nil

}

func fakeVerdict(step ReviewStep, a *runReviewArgs, seq uint64) []byte {
	if step.RawVerdict != "" {
		return []byte(step.RawVerdict)
	}
	findings := step.Findings
	if findings == nil {
		findings = []Finding{}
	}
	decisions := step.Decisions
	if decisions == nil {
		decisions = []string{}
	}
	raw, _ := json.Marshal(map[string]any{
		"version": 1, "task_id": a.taskID, "operation_id": FormatOpID(seq),
		"candidate_commit": nonEmptyOr(step.Candidate, a.candidate),
		"verdict":          nonEmptyOr(step.Verdict, "approved"), "summary": nonEmptyOr(step.Summary, "review summary"),
		"block_reason": step.BlockReason, "findings": findings, "decisions": decisions,
		"correction_handoff": step.Handoff,
	})
	return raw
}

func buildReviewDetail(verdict, summary string, handoff Handoff, findings []Finding, decisions []string) string {
	var detail bytes.Buffer
	enc := json.NewEncoder(&detail)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(map[string]any{
		"verdict": verdict, "summary": summary, "handoff": handoff, "findings": findings, "decisions": decisions,
	})
	return detail.String()
}

func phaseName(independent bool) string {
	if independent {
		return "review:independent"
	}
	return "review"
}

// retryResult carries the outcome of bounded review retries on one candidate.
// publishApproved checks durable current-attempt evidence, then publishes
// exactly the anchored candidate using the workspace compare-and-swap.
func publishApproved(ctx context.Context, w *state.Writer, store *workspace.Store, task validate.Task, taskID, candidate, taskParent string, gateSeqs []uint64, reviewSeq uint64, attempt string, clocks *activeClocks, parentEnv []string) error {
	snap := w.Snapshot()
	lim := approvalLimits(snap)
	if clocks.remainingTask(lim) <= 0 || clocks.remainingRun(lim) <= 0 {
		return blockTask(w, store, taskID, "limit_reached: active budget exhausted before publication", clocks)
	}
	if err := checkPublicationEvidence(snap, task, taskID, candidate, taskParent, gateSeqs, reviewSeq, attempt); err != nil {
		return err
	}
	if err := verifyExeIdentity(snap.Approval.GitPath, snap.Approval.GitSHA256); err != nil {
		return blockTask(w, store, taskID, shortMsg(err), clocks)
	}
	if err := clocks.checkLaunch(w); err != nil {
		return err
	}
	seq := snap.OpSeqHighWater + 1
	nxt := w.Snapshot()
	nxt.Revision++
	nxt.PendingPublication = nil
	nxt.CurrentOperation = &state.Operation{
		Seq: seq, Kind: state.OpPublish, State: state.OpIntended, TaskID: taskID,
		TaskParent: taskParent, Candidate: candidate, GateOpSeqs: gateSeqs, ReviewOpSeq: &reviewSeq,
		ExpectedOld: taskParent, ExpectedNew: candidate, Attempt: attempt,
		InFlightAllowanceMs: allowanceMs(min(clocks.remainingTask(lim), clocks.remainingRun(lim))),
	}
	clocks.anchorIntent(nxt.CurrentOperation)
	clocks.applyActive(&nxt, taskID)
	if err := w.Save(nxt); err != nil {
		return err
	}
	start := time.Now()
	workCtx, cancelWork, git := clocks.gitContext(ctx, w, lim)
	defer cancelWork()
	finishFailedCheck := func(detail string) error {
		cleanup, cleanupDetail := gitCleanup(w)
		result := state.Result{
			Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpPublish, TaskID: taskID,
			TaskParent: taskParent, Candidate: candidate, Phase: "publish", DurationMs: time.Since(start).Milliseconds(),
			Detail: detail, Cleanup: cleanup, CleanupDetail: cleanupDetail,
		}
		if err := finishProcess(w, w.Snapshot(), result, clocks); err != nil {
			return err
		}
		switch {
		case cleanup == state.CleanupUncertain:
			return integrityHold(w, taskID, detail, clocks)
		case ctx.Err() != nil:
			return pauseTask(w, taskID, "execution interrupted", clocks)
		case workCtx.Err() == context.DeadlineExceeded:
			return blockTask(w, store, taskID, "limit_reached: active budget exhausted during publication", clocks)
		default:
			return blockTask(w, store, taskID, detail, clocks)
		}
	}
	verifyCheckout := nonEmptyOr(taskSnapshot(&snap, taskID).VerificationCheckout, attempt)
	for _, path := range []string{store.VerifyPath(taskID, verifyCheckout), store.ReviewPath(taskID)} {
		if err := store.CheckCheckout(workCtx, path, candidate, parentEnv); err != nil {
			if git.err != nil {
				return git.err
			}
			return finishFailedCheck("publication checkout integrity: " + shortMsg(err))
		}
	}
	pub, err := store.Publish(workCtx, taskID, attempt, taskParent, candidate, taskParent, parentEnv)
	if git.err != nil {
		return git.err
	}
	if err != nil {
		detail := "publication requires reconciliation: " + shortMsg(err)
		if store.ExecutionUncertain() || (workCtx.Err() != nil && !errors.Is(err, workspace.ErrPublicationUncertain)) {
			return finishFailedCheck(detail)
		}
		return integrityHold(w, taskID, detail, clocks)
	}
	if pub.Tip != candidate {
		return integrityHold(w, taskID, "publication returned an unexpected tip", clocks)
	}
	if err := store.CheckApprovedTip(candidate); err != nil {
		return integrityHold(w, taskID, "publication approved tip integrity: "+shortMsg(err), clocks)
	}
	cleanup, cleanupDetail := gitCleanup(w)
	result := state.Result{
		Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpPublish, TaskID: taskID,
		TaskParent: taskParent, Candidate: candidate, Phase: "publish", DurationMs: time.Since(start).Milliseconds(),
		Passed: true, Cleanup: cleanup, CleanupDetail: cleanupDetail, Detail: "published",
	}
	if pub.NoChange {
		result.Detail = "approved without changes"
	}
	nxt = w.Snapshot()
	published := taskSnapshot(&nxt, taskID)
	published.State = state.TaskApproved
	published.Summary = result.Detail
	published.WaitReason = ""
	if clocks.plan == nil {
		nxt.RunStatus = state.RunCompleted
	} else {
		nxt.ApprovedTip = candidate
		published.LastOperationSeq = seq
	}
	result.Attempt = attempt
	result.GitProcesses = nxt.CurrentOperation.GitProcesses
	if err := w.StoreResult(result); err != nil {
		return err
	}
	nxt.Revision++
	nxt.ResultRefs = append(nxt.ResultRefs, seq)
	nxt.CurrentOperation = nil
	clocks.applyActive(&nxt, taskID)
	return w.Save(nxt)
}

// checkPublicationEvidence is shared by initial publication and recovery of
// an already executed transaction with a durable successful result.
func checkPublicationEvidence(snap state.Snapshot, task validate.Task, taskID, candidate, taskParent string, gateSeqs []uint64, reviewSeq uint64, attempt string) error {
	if len(gateSeqs) == 0 || len(gateSeqs) != len(task.Verification) || attempt == "" {
		return fmt.Errorf("controller: publication requires the current attempt and complete ordered gate suite")
	}
	var previous uint64
	for i, seq := range gateSeqs {
		if seq <= previous || seq >= reviewSeq || !snap.ReferencesResult(seq) {
			return fmt.Errorf("controller: invalid publication gate sequence")
		}
		result, err := state.LoadResult(snap.Approval.StateRoot, snap.RunID, seq)
		if err != nil {
			return err
		}
		if result.Kind != state.OpVerify || result.TaskID != taskID || result.TaskParent != taskParent ||
			result.Candidate != candidate || result.Attempt != attempt || !result.Passed || result.Cleanup != state.CleanupConfirmed ||
			result.Phase != "verify:"+task.Verification[i].Name {
			return fmt.Errorf("controller: gate evidence does not match the ordered candidate suite")
		}
		previous = seq
	}
	var reviewCheckSeq uint64
	for _, v := range snap.ReviewHistory {
		if v.OpSeq == reviewSeq && v.ResultSeq == reviewSeq && v.TaskID == taskID &&
			v.Verdict == state.VerdictApproved && v.Candidate == candidate {
			reviewCheckSeq = v.CheckoutCheckSeq
			break
		}
	}
	if !snap.ReferencesResult(reviewSeq) || reviewCheckSeq <= reviewSeq || !snap.ReferencesResult(reviewCheckSeq) {
		return fmt.Errorf("controller: publication requires a referenced approval verdict")
	}
	review, err := state.LoadResult(snap.Approval.StateRoot, snap.RunID, reviewSeq)
	if err != nil {
		return err
	}
	taskState := *taskSnapshot(&snap, taskID)
	phase := phaseName(taskState.Implementer == "lead")
	if review.Kind != state.OpReview || review.TaskID != taskID || review.TaskParent != taskParent ||
		review.Candidate != candidate || review.Attempt != attempt || !review.Passed || review.Cleanup != state.CleanupConfirmed ||
		review.Phase != phase || review.SessionID == "" || collectImplSessions(snap.Sessions)[review.SessionID] {
		return fmt.Errorf("controller: review evidence does not prove independent approval of the candidate")
	}
	check, err := state.LoadResult(snap.Approval.StateRoot, snap.RunID, reviewCheckSeq)
	if err != nil {
		return err
	}
	if check.Kind != state.OpGit || check.TaskID != taskID || check.TaskParent != taskParent ||
		check.Candidate != candidate || check.Attempt != attempt || !check.Passed || check.Cleanup != state.CleanupConfirmed ||
		check.Phase != "git:review-checkout" {
		return fmt.Errorf("controller: review checkout evidence does not match the candidate")
	}
	return nil
}
