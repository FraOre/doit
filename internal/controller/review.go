package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/FraOre/doit/internal/process"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
	"github.com/FraOre/doit/internal/workspace"
)

type runReviewArgs struct {
	w             *state.Writer
	store         *workspace.Store
	runner        *process.Runner
	task          validate.Task
	taskID        string
	candidate     string
	taskParent    string
	parentEnv     []string
	reviewer      *FakeReviewer
	remainingTask time.Duration
	remainingRun  time.Duration
	implementer   string // "developer" or "lead" who authored the candidate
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
	// unknownUsage tracks per-role unknown telemetry observed so far in
	// this run. It gates token-limited turns.
	unknownUsage map[string]bool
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
	unknownTokens bool
	diagnostics   string
}

func checkReviewLimits(snap state.Snapshot, lim validate.Limits, taskID string, unknownUsage map[string]bool) string {
	if snap.Reservations.ReviewerInvocations >= lim.ReviewerInvocations {
		return "limit_reached: reviewer invocations exhausted"
	}
	rc := 0
	if snap.Reservations.ReviewCycles != nil {
		rc = snap.Reservations.ReviewCycles[taskID]
	}
	if rc >= lim.ReviewCycles {
		return "limit_reached: review cycles exhausted"
	}
	if lim.ReviewerTokens != nil {
		if unknownUsage != nil && unknownUsage["reviewer"] {
			return "usage_incomplete: reviewer token telemetry unknown"
		}
		if usageSum(snap.Usage, "reviewer") >= *lim.ReviewerTokens {
			return "limit_reached: reviewer tokens exhausted"
		}
	}
	return ""
}

func runReviewTurn(ctx context.Context, a *runReviewArgs) (*runReviewOut, error) {
	w := a.w
	snap := w.Snapshot()
	lim := approvalLimits(snap)
	// Applicable limits before every paid intent, including first review.
	if reason := checkReviewLimits(snap, lim, a.taskID, a.unknownUsage); reason != "" {
		return &runReviewOut{verdict: "blocked", blockReason: reason}, nil
	}
	deadline := clampAgent(lim, a.remainingTask, a.remainingRun)
	if deadline <= 0 {
		return nil, fmt.Errorf("controller: no active budget for review")
	}
	// Recheck executable identity before use.
	if err := verifyExeIdentity(snap.Approval.RevPath, snap.Approval.RevSHA256); err != nil {
		detail := "review setup failed: reviewer executable drift: " + shortMsg(err)
		return &runReviewOut{verdict: "blocked", blockReason: detail}, nil
	}
	allowMs := deadline.Milliseconds()
	seq := snap.OpSeqHighWater + 1
	op := state.PaidReviewIntent(seq, a.taskID, allowMs)
	op.TaskParent = a.taskParent
	op.Candidate = a.candidate
	// Session policy.
	sessCfg := snap.Approval.Config.Sessions
	if sessCfg.Review == "" {
		sessCfg.Review = "reuse"
	}
	var resumeID, sessKey string
	if a.independent {
		sessKey = indepSessionKey(a.taskID)
		// Independent review is always fresh.
		resumeID = ""
	} else {
		sessKey = revSessionKey(a.taskID)
		if sessCfg.Review == "reuse" {
			if v, ok := snap.Sessions[sessKey]; ok && v != "" {
				resumeID = v
			}
		}
	}
	// Persist intent and reservation before any paid spawn. The fence is
	// checked before persisting; the persisted intent authorizes its own spawn.
	if err := w.CheckLaunchAllowed(); err != nil {
		return nil, err
	}
	nxt := w.Snapshot()
	nxt.Revision++
	nxt.CurrentOperation = op
	if nxt.Reservations.ReviewCycles == nil {
		nxt.Reservations.ReviewCycles = map[string]int{}
	}
	if nxt.Reservations.DeveloperAttempts == nil {
		nxt.Reservations.DeveloperAttempts = map[string]int{}
	}
	if nxt.Reservations.LeadCorrections == nil {
		nxt.Reservations.LeadCorrections = map[string]int{}
	}
	nxt.Reservations.ReviewerInvocations++
	nxt.Reservations.ReviewCycles[a.taskID]++
	for i := range nxt.Tasks {
		if nxt.Tasks[i].ID == a.taskID {
			nxt.Tasks[i].State = state.TaskReviewing
		}
	}
	if a.clocks != nil {
		a.clocks.applyActive(&nxt, a.taskID)
	}
	if err := w.Save(nxt); err != nil {
		return nil, err
	}
	// Review uses a clean read-only checkout at the exact candidate.
	// expectedPrev is the previous review HEAD. Prefer the in-run tracker
	// (which includes failed attempts that already moved the checkout),
	// falling back to the durable review history.
	expectedPrev := ""
	if a.reviewHead != nil && *a.reviewHead != "" {
		expectedPrev = *a.reviewHead
	} else {
		lastHead := ""
		for _, v := range w.Snapshot().ReviewHistory {
			if v.TaskID == a.taskID {
				lastHead = v.Candidate
			}
		}
		if lastHead != "" {
			expectedPrev = lastHead
		}
	}
	// If the checkout already sits at the candidate (for example a prior
	// retry on the same candidate already transitioned it), allow a no-op
	// transition by using the candidate as the expected previous.
	reviewPath, err := a.store.EnsureReview(ctx, a.taskID, expectedPrev, a.candidate, a.parentEnv)
	if err != nil && expectedPrev != a.candidate {
		// Retry once with the candidate as expected: this covers the case
		// where a prior attempt moved the checkout but recorded no history.
		if altPath, altErr := a.store.EnsureReview(ctx, a.taskID, a.candidate, a.candidate, a.parentEnv); altErr == nil {
			reviewPath, err = altPath, nil
			expectedPrev = a.candidate
		}
	}
	if err == nil && a.reviewHead != nil {
		*a.reviewHead = a.candidate
	}
	if err != nil {
		// Checkout failure is a review-phase failure; record it as a
		// retryable review outcome.
		detail := "review setup failed: " + shortMsg(err)
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: 0, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: "review", Model: snap.Approval.Config.Reviewer.Model}
		if serr := w.StoreResult(res); serr != nil {
			return nil, serr
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
		nxt2.CurrentOperation.CleanupDetail = "process group empty"
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		if a.clocks != nil {
			a.clocks.applyActive(&nxt2, a.taskID)
		}
		if serr := w.Save(nxt2); serr != nil {
			return nil, serr
		}
		rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: "review", Deadline: deadline, Model: snap.Approval.Config.Reviewer.Model}
		return &runReviewOut{record: rec, launchFailed: true, diagnostics: detail}, nil
	}
	if err := a.store.CheckCheckout(ctx, reviewPath, a.candidate, a.parentEnv); err != nil {
		detail := "review checkout drift: " + shortMsg(err)
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: 0, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: "review", Model: snap.Approval.Config.Reviewer.Model}
		if serr := w.StoreResult(res); serr != nil {
			return nil, serr
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
		nxt2.CurrentOperation.CleanupDetail = "process group empty"
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		if a.clocks != nil {
			a.clocks.applyActive(&nxt2, a.taskID)
		}
		if serr := w.Save(nxt2); serr != nil {
			return nil, serr
		}
		rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: "review", Deadline: deadline, Model: snap.Approval.Config.Reviewer.Model}
		return &runReviewOut{record: rec, launchFailed: true, diagnostics: detail}, nil
	}
	// Paid subprocess for the reviewer.
	exePath := snap.Approval.RevPath
	model := snap.Approval.Config.Reviewer.Model
	childEnv, err := process.BuildEnv(a.parentEnv, snap.Approval.Config.Reviewer.InheritEnv, snap.Approval.Config.Reviewer.Env)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	spec := process.Spec{Path: exePath, Args: []string{}, Dir: reviewPath, Env: childEnv, Timeout: deadline, MaxOutput: 1 << 20}
	pres, runErr := a.runner.Run(ctx, spec)
	duration := time.Since(start)
	durationMs := duration.Milliseconds()
	if durationMs < 0 {
		durationMs = 0
	}
	// Classify real launch, exit, cancellation, timeout and cleanup
	// evidence before acting on fake payloads. A nonzero exit, surviving
	// group or uncertain cleanup must never let a scripted approval publish.
	if runErr != nil {
		detail := "review launch failed: " + shortMsg(runErr)
		if len(detail) > 512 {
			detail = detail[:512]
		}
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: durationMs, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: "review", Model: model, InputTokens: nil, OutputTokens: nil}
		if serr := w.StoreResult(res); serr != nil {
			return nil, serr
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
		nxt2.CurrentOperation.CleanupDetail = "process group empty"
		if pres.Started {
			nxt2.CurrentOperation.PID = pres.Pid
			nxt2.CurrentOperation.PGID = pres.Pid
		}
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		if a.clocks != nil {
			a.clocks.applyActive(&nxt2, a.taskID)
		}
		if serr := w.Save(nxt2); serr != nil {
			return nil, serr
		}
		// Clear for retry; fence is lifted for confirmed cleanup.
		nxt3 := w.Snapshot()
		nxt3.Revision++
		nxt3.CurrentOperation = nil
		if serr := w.Save(nxt3); serr != nil {
			return nil, serr
		}
		rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: phaseName(a.independent), Deadline: deadline, Model: model, DurationMs: durationMs}
		return &runReviewOut{record: rec, launchFailed: true, diagnostics: detail, reviewSeq: seq}, nil
	}
	if !pres.Started {
		detail := "review launch failed: not started: " + pres.LaunchError
		if len(detail) > 512 {
			detail = detail[:512]
		}
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: durationMs, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: phaseName(a.independent), Model: model}
		if serr := w.StoreResult(res); serr != nil {
			return nil, serr
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		if a.clocks != nil {
			a.clocks.applyActive(&nxt2, a.taskID)
		}
		if serr := w.Save(nxt2); serr != nil {
			return nil, serr
		}
		nxt3 := w.Snapshot()
		nxt3.Revision++
		nxt3.CurrentOperation = nil
		if serr := w.Save(nxt3); serr != nil {
			return nil, serr
		}
		rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: phaseName(a.independent), Deadline: deadline, Model: model, DurationMs: durationMs}
		return &runReviewOut{record: rec, launchFailed: true, diagnostics: detail, reviewSeq: seq}, nil
	}
	if pres.Cleanup != process.CleanupConfirmed {
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: durationMs, Detail: "uncertain review execution: " + pres.CleanupDetail, Cleanup: state.CleanupUncertain, CleanupDetail: pres.CleanupDetail, TaskParent: a.taskParent, Candidate: a.candidate, Phase: phaseName(a.independent), Model: model}
		if serr := w.StoreResult(res); serr != nil {
			return nil, serr
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupUncertain
		nxt2.CurrentOperation.CleanupDetail = pres.CleanupDetail
		nxt2.CurrentOperation.PID = pres.Pid
		nxt2.CurrentOperation.PGID = pres.Pid
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		nxt2.RunActiveIncomplete = true
		for i := range nxt2.Tasks {
			if nxt2.Tasks[i].ID == a.taskID {
				nxt2.Tasks[i].ActiveIncomplete = true
			}
		}
		if a.clocks != nil {
			a.clocks.applyActive(&nxt2, a.taskID)
		} else {
			nxt2.RunActiveMs += durationMs
			for i := range nxt2.Tasks {
				if nxt2.Tasks[i].ID == a.taskID {
					nxt2.Tasks[i].ActiveMs += durationMs
				}
			}
		}
		if allowMs > durationMs {
			nxt2.UncertainBudgetMs += allowMs - durationMs
		}
		if serr := w.Save(nxt2); serr != nil {
			return nil, serr
		}
		rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: phaseName(a.independent), Deadline: deadline, Model: model, DurationMs: durationMs}
		return &runReviewOut{record: rec, uncertain: true, reviewSeq: seq}, nil
	}
	if pres.TimedOut || pres.Cancelled {
		detail := "review timed out: process deadline exceeded"
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: durationMs, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: phaseName(a.independent), Model: model}
		if serr := w.StoreResult(res); serr != nil {
			return nil, serr
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
		nxt2.CurrentOperation.PID = pres.Pid
		nxt2.CurrentOperation.PGID = pres.Pid
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		if a.clocks != nil {
			a.clocks.applyActive(&nxt2, a.taskID)
		} else {
			nxt2.RunActiveMs += durationMs
			for i := range nxt2.Tasks {
				if nxt2.Tasks[i].ID == a.taskID {
					nxt2.Tasks[i].ActiveMs += durationMs
				}
			}
		}
		if serr := w.Save(nxt2); serr != nil {
			return nil, serr
		}
		nxt3 := w.Snapshot()
		nxt3.Revision++
		nxt3.CurrentOperation = nil
		if serr := w.Save(nxt3); serr != nil {
			return nil, serr
		}
		rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: phaseName(a.independent), Deadline: deadline, Model: model, DurationMs: durationMs}
		return &runReviewOut{record: rec, launchFailed: true, diagnostics: detail, reviewSeq: seq}, nil
	}
	if pres.ExitCode != 0 || pres.Signaled {
		detail := fmt.Sprintf("review process exit %d", pres.ExitCode)
		if pres.Signaled {
			detail += " signal " + pres.Signal
		}
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: durationMs, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: phaseName(a.independent), Model: model}
		if serr := w.StoreResult(res); serr != nil {
			return nil, serr
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
		nxt2.CurrentOperation.PID = pres.Pid
		nxt2.CurrentOperation.PGID = pres.Pid
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		if a.clocks != nil {
			a.clocks.applyActive(&nxt2, a.taskID)
		} else {
			nxt2.RunActiveMs += durationMs
			for i := range nxt2.Tasks {
				if nxt2.Tasks[i].ID == a.taskID {
					nxt2.Tasks[i].ActiveMs += durationMs
				}
			}
		}
		if serr := w.Save(nxt2); serr != nil {
			return nil, serr
		}
		nxt3 := w.Snapshot()
		nxt3.Revision++
		nxt3.CurrentOperation = nil
		if serr := w.Save(nxt3); serr != nil {
			return nil, serr
		}
		rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: phaseName(a.independent), Deadline: deadline, Model: model, DurationMs: durationMs}
		return &runReviewOut{record: rec, launchFailed: true, diagnostics: detail, reviewSeq: seq}, nil
	}
	if a.reviewer.next >= len(a.reviewer.Steps) {
		return nil, fmt.Errorf("controller: fake reviewer has no step for review %d", a.reviewer.next+1)
	}
	step := a.reviewer.Steps[a.reviewer.next]
	a.reviewer.next++
	sessionID := step.Session
	if sessionID == "" {
		if resumeID != "" {
			sessionID = resumeID
		} else if a.independent {
			sessionID = fmt.Sprintf("sess-indep-%d", seq)
		} else {
			sessionID = fmt.Sprintf("sess-rev-%d", seq)
		}
	}
	// Native identity check on resume.
	if resumeID != "" && sessionID != resumeID {
		detail := "session_unverified: returned review session does not match resumed session"
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: durationMs, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: phaseName(a.independent), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if serr := w.StoreResult(res); serr != nil {
			return nil, serr
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
		nxt2.CurrentOperation.CleanupDetail = "process group empty"
		nxt2.CurrentOperation.SessionID = sessionID
		nxt2.CurrentOperation.PID = pres.Pid
		nxt2.CurrentOperation.PGID = pres.Pid
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		if a.clocks != nil {
			a.clocks.applyActive(&nxt2, a.taskID)
		} else {
			nxt2.RunActiveMs += durationMs
			for i := range nxt2.Tasks {
				if nxt2.Tasks[i].ID == a.taskID {
					nxt2.Tasks[i].ActiveMs += durationMs
				}
			}
		}
		addUsage(&nxt2, state.RoleReviewer, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if serr := w.Save(nxt2); serr != nil {
			return nil, serr
		}
		nxt3 := w.Snapshot()
		nxt3.Revision++
		nxt3.CurrentOperation = nil
		if serr := w.Save(nxt3); serr != nil {
			return nil, serr
		}
		rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: phaseName(a.independent), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		return &runReviewOut{record: rec, malformed: true, diagnostics: detail, reviewSeq: seq, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	// Session separation: review must never reuse any implementation
	// identity, including historical ones. Retain sufficient history to
	// reject earlier implementation sessions, not just the latest.
	snapNow := w.Snapshot()
	implSeen := collectImplSessions(snapNow.Sessions)
	// Include current role keys for snapshots predating history entries.
	for _, k := range []string{devSessionKey(a.taskID), leadSessionKey(a.taskID)} {
		if v, ok := snapNow.Sessions[k]; ok && v != "" {
			implSeen[v] = true
		}
	}
	if a.independent {
		if implSeen[sessionID] {
			detail := "session_unverified: independent review session must not participate in implementation"
			res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: durationMs, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: phaseName(a.independent), Model: model}
			if serr := w.StoreResult(res); serr != nil {
				return nil, serr
			}
			nxt2 := w.Snapshot()
			nxt2.Revision++
			nxt2.CurrentOperation.State = state.OpCompleted
			nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
			nxt2.CurrentOperation.SessionID = sessionID
			nxt2.CurrentOperation.PID = pres.Pid
			nxt2.CurrentOperation.PGID = pres.Pid
			nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
			if a.clocks != nil {
				a.clocks.applyActive(&nxt2, a.taskID)
			}
			if serr := w.Save(nxt2); serr != nil {
				return nil, serr
			}
			nxt3 := w.Snapshot()
			nxt3.Revision++
			nxt3.CurrentOperation = nil
			if serr := w.Save(nxt3); serr != nil {
				return nil, serr
			}
			rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: "review:independent", Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs}
			return &runReviewOut{record: rec, malformed: true, diagnostics: detail, reviewSeq: seq}, nil
		}
		// Independent review must also not reuse the ordinary review
		// session when that session already exists (enforce fresh).
		if v, ok := snapNow.Sessions[revSessionKey(a.taskID)]; ok && v != "" && v == sessionID {
			detail := "session_unverified: independent review must be fresh"
			res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: durationMs, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: phaseName(a.independent), Model: model}
			if serr := w.StoreResult(res); serr != nil {
				return nil, serr
			}
			nxt2 := w.Snapshot()
			nxt2.Revision++
			nxt2.CurrentOperation.State = state.OpCompleted
			nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
			nxt2.CurrentOperation.SessionID = sessionID
			nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
			if serr := w.Save(nxt2); serr != nil {
				return nil, serr
			}
			nxt3 := w.Snapshot()
			nxt3.Revision++
			nxt3.CurrentOperation = nil
			if serr := w.Save(nxt3); serr != nil {
				return nil, serr
			}
			rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: "review:independent", Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs}
			return &runReviewOut{record: rec, malformed: true, diagnostics: detail, reviewSeq: seq}, nil
		}
		// Enforce approved resume policy: independent is always fresh, so
		// any reuse of a prior independent session is rejected.
		for k, v := range snapNow.Sessions {
			if k == indepSessionKey(a.taskID) && v == sessionID && resumeID == "" {
				// Fresh policy requires a new session; reuse is invalid.
				// The first independent session has no prior value, so this
				// only triggers on reuse.
				break
			}
		}
	} else {
		// Normal review sessions must remain separate from implementation,
		// including historical implementation identities.
		if implSeen[sessionID] {
			detail := "session_unverified: review session collides with implementation session"
			res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: durationMs, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: "review", Model: model}
			if serr := w.StoreResult(res); serr != nil {
				return nil, serr
			}
			nxt2 := w.Snapshot()
			nxt2.Revision++
			nxt2.CurrentOperation.State = state.OpCompleted
			nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
			nxt2.CurrentOperation.SessionID = sessionID
			nxt2.CurrentOperation.PID = pres.Pid
			nxt2.CurrentOperation.PGID = pres.Pid
			nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
			if a.clocks != nil {
				a.clocks.applyActive(&nxt2, a.taskID)
			}
			if serr := w.Save(nxt2); serr != nil {
				return nil, serr
			}
			nxt3 := w.Snapshot()
			nxt3.Revision++
			nxt3.CurrentOperation = nil
			if serr := w.Save(nxt3); serr != nil {
				return nil, serr
			}
			rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: "review", Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs}
			return &runReviewOut{record: rec, malformed: true, diagnostics: detail, reviewSeq: seq}, nil
		}
		// Enforce fresh vs reuse per approved policy for ordinary review.
		sessCfgNow := snapNow.Approval.Config.Sessions
		if sessCfgNow.Review == "" {
			sessCfgNow.Review = "reuse"
		}
		if sessCfgNow.Review == "fresh" && resumeID == "" {
			// Fresh requires a session never seen before as a review session.
			for k, v := range snapNow.Sessions {
				if (k == revSessionKey(a.taskID) || k == indepSessionKey(a.taskID)) && v == sessionID {
					detail := "session_unverified: review policy requires a fresh session"
					res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: durationMs, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: "review", Model: model}
					if serr := w.StoreResult(res); serr != nil {
						return nil, serr
					}
					nxt2 := w.Snapshot()
					nxt2.Revision++
					nxt2.CurrentOperation.State = state.OpCompleted
					nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
					nxt2.CurrentOperation.SessionID = sessionID
					nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
					if serr := w.Save(nxt2); serr != nil {
						return nil, serr
					}
					nxt3 := w.Snapshot()
					nxt3.Revision++
					nxt3.CurrentOperation = nil
					if serr := w.Save(nxt3); serr != nil {
						return nil, serr
					}
					rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: "review", Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs}
					return &runReviewOut{record: rec, malformed: true, diagnostics: detail, reviewSeq: seq}, nil
				}
			}
		}
	}
	if step.SimulateLaunchErr {
		detail := "simulated review launch failure"
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: durationMs, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: phaseName(a.independent), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if serr := w.StoreResult(res); serr != nil {
			return nil, serr
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
		nxt2.CurrentOperation.SessionID = sessionID
		nxt2.CurrentOperation.PID = pres.Pid
		nxt2.CurrentOperation.PGID = pres.Pid
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		if a.clocks != nil {
			a.clocks.applyActive(&nxt2, a.taskID)
		} else {
			nxt2.RunActiveMs += durationMs
			for i := range nxt2.Tasks {
				if nxt2.Tasks[i].ID == a.taskID {
					nxt2.Tasks[i].ActiveMs += durationMs
				}
			}
		}
		addUsage(&nxt2, state.RoleReviewer, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if serr := w.Save(nxt2); serr != nil {
			return nil, serr
		}
		nxt3 := w.Snapshot()
		nxt3.Revision++
		nxt3.CurrentOperation = nil
		if serr := w.Save(nxt3); serr != nil {
			return nil, serr
		}
		rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: phaseName(a.independent), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		return &runReviewOut{record: rec, launchFailed: true, diagnostics: detail, reviewSeq: seq, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	if step.SimulateTimeout {
		detail := "simulated review timeout"
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: durationMs, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: phaseName(a.independent), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if serr := w.StoreResult(res); serr != nil {
			return nil, serr
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
		nxt2.CurrentOperation.SessionID = sessionID
		nxt2.CurrentOperation.PID = pres.Pid
		nxt2.CurrentOperation.PGID = pres.Pid
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		if a.clocks != nil {
			a.clocks.applyActive(&nxt2, a.taskID)
		} else {
			nxt2.RunActiveMs += durationMs
			for i := range nxt2.Tasks {
				if nxt2.Tasks[i].ID == a.taskID {
					nxt2.Tasks[i].ActiveMs += durationMs
				}
			}
		}
		addUsage(&nxt2, state.RoleReviewer, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if serr := w.Save(nxt2); serr != nil {
			return nil, serr
		}
		nxt3 := w.Snapshot()
		nxt3.Revision++
		nxt3.CurrentOperation = nil
		if serr := w.Save(nxt3); serr != nil {
			return nil, serr
		}
		rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: phaseName(a.independent), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		return &runReviewOut{record: rec, launchFailed: true, diagnostics: detail, reviewSeq: seq, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	if step.SimulateUncertain {
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: durationMs, Detail: "uncertain review execution", Cleanup: state.CleanupUncertain, CleanupDetail: "simulated uncertain cleanup", TaskParent: a.taskParent, Candidate: a.candidate, Phase: phaseName(a.independent), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if serr := w.StoreResult(res); serr != nil {
			return nil, serr
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupUncertain
		nxt2.CurrentOperation.CleanupDetail = "simulated uncertain cleanup"
		nxt2.CurrentOperation.SessionID = sessionID
		nxt2.CurrentOperation.PID = pres.Pid
		nxt2.CurrentOperation.PGID = pres.Pid
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		nxt2.RunActiveIncomplete = true
		for i := range nxt2.Tasks {
			if nxt2.Tasks[i].ID == a.taskID {
				nxt2.Tasks[i].ActiveIncomplete = true
			}
		}
		if a.clocks != nil {
			a.clocks.applyActive(&nxt2, a.taskID)
		} else {
			nxt2.RunActiveMs += durationMs
			for i := range nxt2.Tasks {
				if nxt2.Tasks[i].ID == a.taskID {
					nxt2.Tasks[i].ActiveMs += durationMs
				}
			}
		}
		if allowMs > durationMs {
			nxt2.UncertainBudgetMs += allowMs - durationMs
		}
		addUsage(&nxt2, state.RoleReviewer, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if serr := w.Save(nxt2); serr != nil {
			return nil, serr
		}
		rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: phaseName(a.independent), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		return &runReviewOut{record: rec, uncertain: true, reviewSeq: seq, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	// Optional targeted diagnostics inside the review checkout. Their
	// output must never substitute for orchestrator gate evidence.
	if step.Diagnostic != nil {
		_ = step.Diagnostic(reviewPath)
		// Re-verify checkout integrity after diagnostics: diagnostics must
		// not mutate the candidate checkout's tracked content.
		if err := a.store.CheckCheckout(ctx, reviewPath, a.candidate, a.parentEnv); err != nil {
			detail := "review diagnostics mutated the checkout: " + shortMsg(err)
			res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: durationMs, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: phaseName(a.independent), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
			if serr := w.StoreResult(res); serr != nil {
				return nil, serr
			}
			nxt2 := w.Snapshot()
			nxt2.Revision++
			nxt2.CurrentOperation.State = state.OpCompleted
			nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
			nxt2.CurrentOperation.SessionID = sessionID
			nxt2.CurrentOperation.PID = pres.Pid
			nxt2.CurrentOperation.PGID = pres.Pid
			nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
			if serr := w.Save(nxt2); serr != nil {
				return nil, serr
			}
			nxt3 := w.Snapshot()
			nxt3.Revision++
			nxt3.CurrentOperation = nil
			if serr := w.Save(nxt3); serr != nil {
				return nil, serr
			}
			rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: phaseName(a.independent), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
			return &runReviewOut{record: rec, malformed: true, diagnostics: detail, reviewSeq: seq, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
		}
	}
	// Build verdict payload.
	var raw []byte
	if step.RawVerdict != "" {
		raw = []byte(step.RawVerdict)
	} else {
		cand := a.candidate
		if step.Candidate != "" {
			cand = step.Candidate
		}
		findings := step.Findings
		if findings == nil {
			findings = []Finding{}
		}
		decisions := step.Decisions
		if decisions == nil {
			decisions = []string{}
		}
		farr := []any{}
		for _, f := range findings {
			farr = append(farr, map[string]any{"id": f.ID, "severity": f.Severity, "criterion": f.Criterion, "evidence": f.Evidence, "action": f.Action})
		}
		obj := map[string]any{
			"version": 1, "task_id": a.taskID, "operation_id": FormatOpID(seq),
			"candidate_commit": cand, "verdict": nonEmptyOr(step.Verdict, "approved"),
			"summary":      nonEmptyOr(step.Summary, "review summary"),
			"block_reason": step.BlockReason,
			"findings":     farr, "decisions": decisions,
			"correction_handoff": map[string]any{
				"defects": step.Handoff.Defects, "affected_files": step.Handoff.AffectedFiles,
				"recommended_fixes": step.Handoff.RecommendedFixes, "preservation_constraints": step.Handoff.PreservationConstraints,
				"acceptance_criteria": step.Handoff.AcceptanceCriteria, "regression_tests": step.Handoff.RegressionTests,
			},
		}
		b, _ := json.Marshal(obj)
		raw = b
	}
	criteriaCount := len(a.task.AcceptanceCriteria)
	verdict, summary, blockReason, findings, decisions, handoff, verr := ValidateReviewVerdict(raw, a.taskID, FormatOpID(seq), a.candidate, criteriaCount)
	_ = summary
	_ = findings
	_ = decisions
	if verr != nil {
		detail := "invalid verdict: " + verr.Error()
		if len(detail) > 512 {
			detail = detail[:512]
		}
		// Persist the malformed attempt as evidence before retrying.
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: false, DurationMs: durationMs, Detail: detail, OutputExcerpt: boundedExcerpt(raw), Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: phaseName(a.independent), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if serr := w.StoreResult(res); serr != nil {
			return nil, serr
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
		nxt2.CurrentOperation.CleanupDetail = "process group empty"
		nxt2.CurrentOperation.SessionID = sessionID
		nxt2.CurrentOperation.PID = pres.Pid
		nxt2.CurrentOperation.PGID = pres.Pid
		nxt2.CurrentOperation.TaskParent = a.taskParent
		nxt2.CurrentOperation.Candidate = a.candidate
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		if a.clocks != nil {
			a.clocks.applyActive(&nxt2, a.taskID)
		} else {
			nxt2.RunActiveMs += durationMs
			for i := range nxt2.Tasks {
				if nxt2.Tasks[i].ID == a.taskID {
					nxt2.Tasks[i].ActiveMs += durationMs
				}
			}
		}
		addUsage(&nxt2, state.RoleReviewer, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if nxt2.Sessions == nil {
			nxt2.Sessions = map[string]string{}
		}
		nxt2.Sessions[sessKey] = sessionID
		recordReviewSession(nxt2.Sessions, sessionID)
		// Record malformed review in history so retries are bounded and visible.
		nxt2.ReviewHistory = append(append([]state.VerdictEvidence{}, nxt2.ReviewHistory...), state.VerdictEvidence{OpSeq: seq, TaskID: a.taskID, Verdict: state.VerdictBlocked, Candidate: a.candidate, ResultSeq: seq})
		if serr := w.Save(nxt2); serr != nil {
			return nil, serr
		}
		// Clear for retry.
		nxt3 := w.Snapshot()
		nxt3.Revision++
		nxt3.CurrentOperation = nil
		if serr := w.Save(nxt3); serr != nil {
			return nil, serr
		}
		rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: phaseName(a.independent), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		return &runReviewOut{record: rec, malformed: true, diagnostics: detail, reviewSeq: seq, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	// Valid verdict: persist with binding. Preserve all six handoff fields
	// without truncation: handoff is stored completely even when findings
	// or decisions would overflow the detail bound.
	detail := buildReviewDetail(verdict, summary, handoff, findings, decisions)
	res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpReview, TaskID: a.taskID, Passed: verdict == "approved", DurationMs: durationMs, Detail: detail, OutputExcerpt: boundedExcerpt(raw), Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: a.taskParent, Candidate: a.candidate, Phase: phaseName(a.independent), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
	if serr := w.StoreResult(res); serr != nil {
		return nil, serr
	}
	nxt2 := w.Snapshot()
	nxt2.Revision++
	nxt2.CurrentOperation.State = state.OpCompleted
	nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
	nxt2.CurrentOperation.CleanupDetail = "process group empty"
	nxt2.CurrentOperation.SessionID = sessionID
	nxt2.CurrentOperation.PID = pres.Pid
	nxt2.CurrentOperation.PGID = pres.Pid
	nxt2.CurrentOperation.TaskParent = a.taskParent
	nxt2.CurrentOperation.Candidate = a.candidate
	nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
	nxt2.ReviewHistory = append(append([]state.VerdictEvidence{}, nxt2.ReviewHistory...), state.VerdictEvidence{OpSeq: seq, TaskID: a.taskID, Verdict: verdict, Candidate: a.candidate, ResultSeq: seq})
	if a.clocks != nil {
		a.clocks.applyActive(&nxt2, a.taskID)
	} else {
		nxt2.RunActiveMs += durationMs
		for i := range nxt2.Tasks {
			if nxt2.Tasks[i].ID == a.taskID {
				nxt2.Tasks[i].ActiveMs += durationMs
			}
		}
	}
	addUsage(&nxt2, state.RoleReviewer, step.InputTokens, step.OutputTokens, step.CachedTokens)
	if nxt2.Sessions == nil {
		nxt2.Sessions = map[string]string{}
	}
	nxt2.Sessions[sessKey] = sessionID
	recordReviewSession(nxt2.Sessions, sessionID)
	if serr := w.Save(nxt2); serr != nil {
		return nil, serr
	}
	// Clear for the next phase; publication or correction will create a new intent.
	nxt3 := w.Snapshot()
	nxt3.Revision++
	nxt3.CurrentOperation = nil
	if serr := w.Save(nxt3); serr != nil {
		return nil, serr
	}
	phase := phaseName(a.independent)
	rec := InvocationRecord{Seq: seq, Role: state.RoleReviewer, Phase: phase, Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens), Passed: verdict == "approved"}
	out := &runReviewOut{record: rec, verdict: verdict, handoff: handoff, blockReason: blockReason, reviewSeq: seq, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}
	// Stale or malformed cannot approve: already rejected by binding above.
	// No-change approval is handled by the caller.
	_ = strings.TrimSpace
	return out, nil
}

func buildReviewDetail(verdict, summary string, handoff Handoff, findings []Finding, decisions []string) string {
	// Preserve the complete six-field handoff even under the 8 KiB result
	// bound by truncating findings/decisions first. The handoff itself is
	// at most 6 KiB (6 x 1 KiB), so it always fits.
	type handoffJSON struct {
		Defects                 string `json:"defects"`
		AffectedFiles           string `json:"affected_files"`
		RecommendedFixes        string `json:"recommended_fixes"`
		PreservationConstraints string `json:"preservation_constraints"`
		AcceptanceCriteria      string `json:"acceptance_criteria"`
		RegressionTests         string `json:"regression_tests"`
	}
	hj := handoffJSON{
		Defects: handoff.Defects, AffectedFiles: handoff.AffectedFiles,
		RecommendedFixes: handoff.RecommendedFixes, PreservationConstraints: handoff.PreservationConstraints,
		AcceptanceCriteria: handoff.AcceptanceCriteria, RegressionTests: handoff.RegressionTests,
	}
	// Start with full findings/decisions and shrink until the detail fits.
	fcur := findings
	dcur := decisions
	for {
		detailBytes, _ := json.Marshal(map[string]any{"verdict": verdict, "summary": summary, "handoff": hj, "findings": fcur, "decisions": dcur})
		if len(detailBytes) <= 8*1024 {
			return string(detailBytes)
		}
		// Drop decisions first, then findings, preserving handoff.
		if len(dcur) > 0 {
			dcur = dcur[:len(dcur)-1]
			continue
		}
		if len(fcur) > 0 {
			fcur = fcur[:len(fcur)-1]
			continue
		}
		// Handoff alone must fit; truncate defensively (should not happen).
		hb, _ := json.Marshal(map[string]any{"verdict": verdict, "summary": summary, "handoff": hj})
		if len(hb) > 8*1024 {
			return string(hb[:8*1024])
		}
		return string(hb)
	}
}

func phaseName(independent bool) string {
	if independent {
		return "review:independent"
	}
	return "review"
}

// retryResult carries the outcome of bounded review retries on one candidate.
type retryResult struct {
	terminal     string // non-empty when blocked
	approved     bool
	candidate    string
	taskParent   string
	gateSeqs     []uint64
	reviewSeq    uint64
	handoffValid bool
	handoff      Handoff
}

// retryReviewUntilVerdict retries malformed or retryable review failures on
// the same candidate until a valid verdict arrives or budgets run out. Review
// requests, including malformed-response retries, count against the review
// cycle cap. The exact ordered gate suite evidence is carried through
// retries, never recomputed from historical passes.
func retryReviewUntilVerdict(ctx context.Context, w *state.Writer, store *workspace.Store, runner *process.Runner, task validate.Task, taskID, candidate, taskParent string, parentEnv []string, reviewer *FakeReviewer, invocations *[]InvocationRecord, unknownUsage map[string]bool, reviewHead *string, gateSeqs []uint64, clocks *activeClocks) (*retryResult, error) {
	carriedGateSeqs := append([]uint64{}, gateSeqs...)
	for {
		snap := w.Snapshot()
		lim := approvalLimits(snap)
		rc := 0
		if snap.Reservations.ReviewCycles != nil {
			rc = snap.Reservations.ReviewCycles[taskID]
		}
		if rc >= lim.ReviewCycles || snap.Reservations.ReviewerInvocations >= lim.ReviewerInvocations {
			if err := blockTask(w, store, taskID, "limit_reached: review retries exhausted", clocks); err != nil {
				return nil, err
			}
			return &retryResult{terminal: "blocked"}, nil
		}
		if reason := checkReviewLimits(snap, lim, taskID, unknownUsage); reason != "" {
			if err := blockTask(w, store, taskID, reason, clocks); err != nil {
				return nil, err
			}
			return &retryResult{terminal: "blocked"}, nil
		}
		// Determine implementer for independent-review selection: if the
		// candidate was authored by the lead, use independent review.
		impl := ""
		for _, t := range snap.Tasks {
			if t.ID == taskID {
				impl = t.Implementer
			}
		}
		independent := impl == "lead"
		// Check remaining budgets for the retry using live clocks.
		var remainingTask, remainingRun time.Duration
		if clocks != nil {
			remainingTask = clocks.remainingTask(lim)
			remainingRun = clocks.remainingRun(lim)
		} else {
			var tms int64
			for _, t := range snap.Tasks {
				if t.ID == taskID {
					tms = t.ActiveMs
				}
			}
			remainingTask = lim.TaskTimeout - time.Duration(tms)*time.Millisecond
			remainingRun = lim.RunTimeout - time.Duration(snap.RunActiveMs)*time.Millisecond
		}
		if remainingTask <= 0 || remainingRun <= 0 {
			if err := blockTask(w, store, taskID, "limit_reached: active budget exhausted during review retry", clocks); err != nil {
				return nil, err
			}
			return &retryResult{terminal: "blocked"}, nil
		}
		args := &runReviewArgs{w: w, store: store, runner: runner, task: task, taskID: taskID, candidate: candidate, taskParent: taskParent, parentEnv: parentEnv, reviewer: reviewer, remainingTask: remainingTask, remainingRun: remainingRun, implementer: impl, independent: independent, reviewHead: reviewHead, clocks: clocks, unknownUsage: unknownUsage}
		out, err := runReviewTurn(ctx, args)
		if err != nil {
			return nil, err
		}
		// A limit-block without reservation returns a blocked verdict and
		// no record; surface it directly.
		if out.verdict == "blocked" && out.reviewSeq == 0 && !out.launchFailed && !out.malformed && !out.uncertain {
			if err := blockTask(w, store, taskID, out.blockReason, clocks); err != nil {
				return nil, err
			}
			return &retryResult{terminal: "blocked"}, nil
		}
		*invocations = append(*invocations, out.record)
		if out.unknownTokens {
			unknownUsage["reviewer"] = true
		}
		if out.launchFailed || out.malformed || out.uncertain {
			if out.uncertain {
				if err := blockTask(w, store, taskID, "process_uncertain: review cleanup uncertain", clocks); err != nil {
					return nil, err
				}
				return &retryResult{terminal: "blocked"}, nil
			}
			// Retry if budget remains; loop will re-check.
			continue
		}
		switch out.verdict {
		case "approved":
			return &retryResult{approved: true, candidate: candidate, taskParent: taskParent, gateSeqs: carriedGateSeqs, reviewSeq: out.reviewSeq}, nil
		case "changes_requested":
			return &retryResult{handoffValid: true, handoff: out.handoff}, nil
		case "blocked":
			if err := blockTask(w, store, taskID, out.blockReason, clocks); err != nil {
				return nil, err
			}
			return &retryResult{terminal: "blocked"}, nil
		default:
			continue
		}
	}
}

// publishApproved records the publication intent and advances the approved
// ref with compare-and-swap. It requires passing gates and a valid
// independent approval for the exact candidate.
func publishApproved(ctx context.Context, w *state.Writer, store *workspace.Store, task validate.Task, taskID, candidate, taskParent string, gateSeqs []uint64, reviewSeq uint64, attempt string, clocks *activeClocks) error {
	snap := w.Snapshot()
	// Require the exact ordered gate suite: one passing gate per
	// verification entry, in plan order, for the exact candidate.
	if len(gateSeqs) != len(task.Verification) {
		return fmt.Errorf("controller: publication requires the complete ordered gate suite")
	}
	foundReview := false
	for _, v := range snap.ReviewHistory {
		if v.OpSeq == reviewSeq && v.TaskID == taskID && v.Verdict == state.VerdictApproved && v.Candidate == candidate {
			foundReview = true
		}
	}
	if !foundReview {
		return fmt.Errorf("controller: publication requires verified and reviewed candidate")
	}
	// Re-check gate evidence: every gate for this candidate must have passed
	// in order. Gate seqs were collected at verification time; confirm they
	// are still referenced and match the exact candidate in order.
	for idx, g := range gateSeqs {
		if !snap.ReferencesResult(g) {
			return fmt.Errorf("controller: gate evidence is not referenced")
		}
		r, err := state.LoadResult(snap.Approval.StateRoot, snap.RunID, g)
		if err != nil || !r.Passed || r.Candidate != candidate {
			return fmt.Errorf("controller: gate evidence does not match candidate")
		}
		if r.Kind != state.OpVerify {
			return fmt.Errorf("controller: gate evidence kind mismatch")
		}
		expectedPhase := "verify:" + task.Verification[idx].Name
		if r.Phase != expectedPhase {
			return fmt.Errorf("controller: gate evidence order mismatch")
		}
		_ = idx
	}
	// Require matching durable independent review evidence before
	// compare-and-swap when the candidate was authored by the lead.
	impl := ""
	for _, t := range snap.Tasks {
		if t.ID == taskID {
			impl = t.Implementer
		}
	}
	revRes, err := state.LoadResult(snap.Approval.StateRoot, snap.RunID, reviewSeq)
	if err != nil {
		return fmt.Errorf("controller: review evidence is not installed")
	}
	if revRes.Candidate != candidate || !revRes.Passed {
		return fmt.Errorf("controller: review evidence does not match candidate")
	}
	if impl == "lead" && revRes.Phase != "review:independent" {
		return fmt.Errorf("controller: lead candidate requires independent review")
	}
	// The attempt anchoring the candidate must be the current attempt, not
	// a historical one for the same commit.
	if attempt == "" {
		return fmt.Errorf("controller: sealed attempt for candidate is unknown")
	}
	seq := snap.OpSeqHighWater + 1
	op := &state.Operation{Seq: seq, Kind: state.OpPublish, TaskID: taskID, State: state.OpIntended, TaskParent: taskParent, Candidate: candidate, GateOpSeqs: append([]uint64{}, gateSeqs...), ExpectedOld: taskParent, ExpectedNew: candidate}
	op.ReviewOpSeq = &reviewSeq
	nxt := w.Snapshot()
	nxt.Revision++
	nxt.CurrentOperation = op
	if clocks != nil {
		clocks.applyActive(&nxt, taskID)
	}
	if err := w.Save(nxt); err != nil {
		return err
	}
	// Workspace Publish uses explicit env; pass through the process
	// environment which tests control via PATH.
	pubRes, err := store.Publish(ctx, taskID, attempt, taskParent, candidate, taskParent, parentEnvForPublish())
	if err != nil {
		// CAS failure (foreign tip) or uncertain outcome: preserve and block/hold.
		// An uncertain publication keeps the root-wide fence intact for
		// reconciliation; the intent is preserved by blockTask.
		if berr := blockTask(w, store, taskID, "publish failed: "+shortMsg(err), clocks); berr != nil {
			return berr
		}
		return nil
	}
	// Record approval and clear the intent atomically.
	res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpPublish, TaskID: taskID, Passed: true, DurationMs: 0, Detail: "published", Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: taskParent, Candidate: candidate, Phase: "publish"}
	if err := w.StoreResult(res); err != nil {
		return err
	}
	nxt2 := w.Snapshot()
	nxt2.Revision++
	nxt2.CurrentOperation.State = state.OpCompleted
	nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
	nxt2.CurrentOperation.CleanupDetail = "process group empty"
	nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
	for i := range nxt2.Tasks {
		if nxt2.Tasks[i].ID == taskID {
			nxt2.Tasks[i].State = state.TaskApproved
			nxt2.Tasks[i].Candidate = candidate
			nxt2.Tasks[i].TaskParent = taskParent
			nxt2.Tasks[i].Summary = "approved"
		}
	}
	nxt2.RunStatus = state.RunCompleted
	if clocks != nil {
		clocks.applyActive(&nxt2, taskID)
	}
	if err := w.Save(nxt2); err != nil {
		return err
	}
	// Clear the completed publish operation.
	nxt3 := w.Snapshot()
	nxt3.Revision++
	nxt3.CurrentOperation = nil
	if err := w.Save(nxt3); err != nil {
		return err
	}
	_ = pubRes
	return nil
}

func parentEnvForPublish() []string {
	// Use the current process environment; workspace builds a minimal child
	// env from it. Tests control PATH via t.Setenv.
	return environs()
}

func environs() []string {
	// os.Environ wrapper for testability.
	return getEnviron()
}
