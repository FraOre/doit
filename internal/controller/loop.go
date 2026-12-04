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

// InvocationRecord retains observed usage, phase and timing for one
// subprocess. Missing token measurements stay nil to record unknown
// explicitly.
type InvocationRecord struct {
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
	RunID         string
	TaskID        string
	TaskState     string
	Candidate     string
	TaskParent    string
	ApprovedTip   string
	NoChange      bool
	BlockReason   string
	GateHistory   []state.GateEvidence
	ReviewHistory []state.VerdictEvidence
	Reservations  state.Reservations
	Usage         map[string]state.RoleUsage
	Invocations   []InvocationRecord
	RunActiveMs   int64
	TaskActiveMs  int64
}

// StartOptions carries the approved inputs and fake harnesses for the
// internal single-task entry point.
type StartOptions struct {
	Validation *validate.Result
	StateRoot  string
	ParentEnv  []string
	Developer  *FakeDeveloper
	Reviewer   *FakeReviewer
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

func ensureMap(m map[string]int) map[string]int {
	if m == nil {
		return map[string]int{}
	}
	return m
}

func copyTokens(v *int64) *int64 {
	if v == nil {
		return nil
	}
	n := *v
	return &n
}

// RunSingleTask executes the first simulated single-task workflow. It
// rejects multitask plans in this slice.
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
	if opts.Developer == nil || opts.Reviewer == nil {
		return nil, fmt.Errorf("controller: fake harnesses are required")
	}
	canonState, err := state.CanonicalRoot(opts.StateRoot)
	if err != nil {
		return nil, err
	}
	w, err := state.CreateRunFromValidation(canonState, res)
	if err != nil {
		return nil, err
	}
	defer w.Close()
	runID := w.RunID()
	runDir := state.RunDir(canonState, runID)
	store, err := workspace.InitStore(ctx, res, runDir, opts.ParentEnv)
	if err != nil {
		return nil, err
	}
	runner := process.New()
	// Initial task record.
	snap := w.Snapshot()
	snap.Revision++
	snap.RunStatus = state.RunRunning
	snap.Tasks = []state.TaskState{{ID: taskID, State: state.TaskPending}}
	// Ensure reservation maps are non-nil for later increments.
	if snap.Reservations.DeveloperAttempts == nil {
		snap.Reservations.DeveloperAttempts = map[string]int{}
	}
	if snap.Reservations.LeadCorrections == nil {
		snap.Reservations.LeadCorrections = map[string]int{}
	}
	if snap.Reservations.ReviewCycles == nil {
		snap.Reservations.ReviewCycles = map[string]int{}
	}
	if snap.Sessions == nil {
		snap.Sessions = map[string]string{}
	}
	if snap.Usage == nil {
		snap.Usage = map[string]state.RoleUsage{}
	}
	if err := w.Save(snap); err != nil {
		return nil, err
	}
	// Prepare developer worktree from the current approved tip with a durable
	// Git intent persisted before side effects. The intent preserves
	// evidence for recovery and its durability failures are propagated.
	// The run and task clocks start when the controller enters running and
	// the task activates; all subsequent active accounting uses live clocks
	// so sub-millisecond segments and controller work are accumulated
	// before rounding.
	clocks := newActiveClocks(0, 0)
	if err := verifyExeIdentity(res.GitPath, res.GitSHA256); err != nil {
		return nil, err
	}
	gitSeq, err := runGitIntent(w, taskID, res.BaseCommit, "", clocks)
	if err != nil {
		return nil, err
	}
	gitStart := time.Now()
	devPath, taskParent, err := store.PrepareDev(ctx, taskID, opts.ParentEnv)
	gitDur := time.Since(gitStart)
	gitDurMs := gitDur.Milliseconds()
	if gitDurMs < 0 {
		gitDurMs = 0
	}
	if err != nil {
		_ = completeGitIntent(w, gitSeq, taskID, res.BaseCommit, "", "workspace setup failed: "+shortMsg(err), gitDurMs, false, state.CleanupConfirmed, "process group empty", clocks)
		return nil, err
	}
	if err := completeGitIntent(w, gitSeq, taskID, res.BaseCommit, "", "workspace ready", gitDurMs, true, state.CleanupConfirmed, "process group empty", clocks); err != nil {
		return nil, err
	}
	snap = w.Snapshot()
	snap.Revision++
	for i := range snap.Tasks {
		if snap.Tasks[i].ID == taskID {
			snap.Tasks[i].State = state.TaskImplementing
			snap.Tasks[i].WorkspacePath = devPath
			snap.Tasks[i].TaskParent = taskParent
			snap.Tasks[i].Implementer = "developer"
		}
	}
	clocks.applyActive(&snap, taskID)
	if err := w.Save(snap); err != nil {
		return nil, err
	}
	lim := res.ApprovalDigest // placeholder to avoid unused; real limits below
	_ = lim
	cfg := res.Plan // placeholder
	_ = cfg
	limits := approvalLimits(w.Snapshot())

	var invocations []InvocationRecord
	// Track unknown usage per role when a token limit is configured.
	unknownUsage := map[string]bool{}
	// Track whether lead has taken over.
	implementer := "developer"
	candidate := ""
	candidateParent := taskParent
	lastHandoff := Handoff{}
	hasHandoff := false
	lastGateFailure := ""
	reviewHead := ""
	// Review session continuity: remember first review session to assert reuse.
	// Main loop bounded by total paid budgets plus a safety margin.
	for range 500 {
		snap = w.Snapshot()
		var tstate *state.TaskState
		for i := range snap.Tasks {
			if snap.Tasks[i].ID == taskID {
				tstate = &snap.Tasks[i]
				break
			}
		}
		if tstate == nil {
			return nil, fmt.Errorf("controller: task %q is missing", taskID)
		}
		if tstate.State == state.TaskApproved || tstate.State == state.TaskBlocked {
			break
		}
		limits = approvalLimits(snap)
		// Remaining active budgets from live monotonic clocks, accumulated
		// before rounding so controller work reduces the next allowance.
		remainingTask := clocks.remainingTask(limits)
		remainingRun := clocks.remainingRun(limits)
		if remainingTask <= 0 || remainingRun <= 0 {
			if err := blockTask(w, store, taskID, "limit_reached: active budget exhausted", clocks); err != nil {
				return nil, err
			}
			break
		}
		// Decide implementer: switch once ordinary attempts are exhausted
		// and mandatory defects remain.
		snapRes := snap.Reservations
		devAttempts := snapRes.DeveloperAttempts[taskID]
		leadCorr := 0
		if snapRes.LeadCorrections != nil {
			leadCorr = snapRes.LeadCorrections[taskID]
		}
		_ = snapRes.ReviewCycles
		defectsRemain := candidate == "" || lastGateFailure != "" || hasHandoff
		// If developer budget is exhausted and defects remain, take over.
		if implementer == "developer" && devAttempts >= limits.DevelopmentAttempts && defectsRemain {
			// Need mandatory defects: gate failure or handoff. If no
			// candidate yet (initial never ran?) defects remain true.
			// Switch to lead if lead budget allows a path.
			if leadCorr >= limits.TechnicalLeadCorrections {
				if err := blockTask(w, store, taskID, "limit_reached: ordinary attempts exhausted and no lead corrections remain", clocks); err != nil {
					return nil, err
				}
				break
			}
			// Require enough shared reviewer capacity for lead
			// implementation plus the subsequent review: at least two
			// reviewer invocations and one review cycle must remain.
			// A single remaining invocation is insufficient and must block
			// before buying the lead turn.
			rc := 0
			if snapRes.ReviewCycles != nil {
				rc = snapRes.ReviewCycles[taskID]
			}
			if snapRes.ReviewerInvocations+2 > limits.ReviewerInvocations || rc+1 > limits.ReviewCycles {
				if err := blockTask(w, store, taskID, "limit_reached: reviewer invocations exhausted", clocks); err != nil {
					return nil, err
				}
				break
			}
			if lim := approvalLimits(snap); lim.ReviewerTokens != nil {
				if unknownUsage["reviewer"] {
					if err := blockTask(w, store, taskID, "usage_incomplete: reviewer token telemetry unknown", clocks); err != nil {
						return nil, err
					}
					break
				}
				if usageSum(snap.Usage, "reviewer") >= *lim.ReviewerTokens {
					if err := blockTask(w, store, taskID, "limit_reached: reviewer tokens exhausted", clocks); err != nil {
						return nil, err
					}
					break
				}
			}
			implementer = "lead"
			// Persist implementer role before next paid turn.
			nxt := w.Snapshot()
			nxt.Revision++
			for i := range nxt.Tasks {
				if nxt.Tasks[i].ID == taskID {
					nxt.Tasks[i].Implementer = "lead"
					nxt.Tasks[i].State = state.TaskCorrecting
				}
			}
			clocks.applyActive(&nxt, taskID)
			if err := w.Save(nxt); err != nil {
				return nil, err
			}
			continue
		}
		// If implementer is lead and lead budget exhausted with defects,
		// block.
		if implementer == "lead" && leadCorr >= limits.TechnicalLeadCorrections && defectsRemain && candidateNeedsWork(snap, taskID) {
			// Only block if the last phase actually failed. If the last
			// candidate passed gates and review is pending, do not block
			// here; let review proceed.
			// candidateNeedsWork checks whether approval is still outstanding.
			if err := blockTask(w, store, taskID, "limit_reached: lead corrections exhausted", clocks); err != nil {
				return nil, err
			}
			break
		}
		// Next is an implementation turn (developer or lead).
		// Check invocation and task counters before buying the turn.
		if implementer == "developer" {
			if devAttempts >= limits.DevelopmentAttempts {
				// No ordinary path; will switch above on next iteration if
				// defects remain, else block.
				if err := blockTask(w, store, taskID, "limit_reached: development attempts exhausted", clocks); err != nil {
					return nil, err
				}
				break
			}
			if snapRes.DeveloperInvocations >= limits.DeveloperInvocations {
				if err := blockTask(w, store, taskID, "limit_reached: developer invocations exhausted", clocks); err != nil {
					return nil, err
				}
				break
			}
			if limits.DeveloperTokens != nil {
				if unknownUsage["developer"] {
					if err := blockTask(w, store, taskID, "usage_incomplete: developer token telemetry unknown", clocks); err != nil {
						return nil, err
					}
					break
				}
				if usageSum(snap.Usage, "developer") >= *limits.DeveloperTokens {
					if err := blockTask(w, store, taskID, "limit_reached: developer tokens exhausted", clocks); err != nil {
						return nil, err
					}
					break
				}
			}
		} else {
			if leadCorr >= limits.TechnicalLeadCorrections {
				if err := blockTask(w, store, taskID, "limit_reached: lead corrections exhausted", clocks); err != nil {
					return nil, err
				}
				break
			}
			if snapRes.ReviewerInvocations >= limits.ReviewerInvocations {
				if err := blockTask(w, store, taskID, "limit_reached: reviewer invocations exhausted", clocks); err != nil {
					return nil, err
				}
				break
			}
			if limits.ReviewerTokens != nil {
				if unknownUsage["reviewer"] {
					if err := blockTask(w, store, taskID, "usage_incomplete: reviewer token telemetry unknown", clocks); err != nil {
						return nil, err
					}
					break
				}
				if usageSum(snap.Usage, "reviewer") >= *limits.ReviewerTokens {
					if err := blockTask(w, store, taskID, "limit_reached: reviewer tokens exhausted", clocks); err != nil {
						return nil, err
					}
					break
				}
			}
		}
		// Run one implementation turn.
		turnOut, err := runImplementationTurn(ctx, &runImplArgs{
			w: w, store: store, runner: runner,
			task: task, taskID: taskID, implementer: implementer,
			parentEnv: opts.ParentEnv, dev: opts.Developer,
			remainingTask: remainingTask, remainingRun: remainingRun,
			lastHandoff: lastHandoff, hasHandoff: hasHandoff,
			lastGateFailure: lastGateFailure,
			clocks:          clocks, unknownUsage: unknownUsage,
		})
		if err != nil {
			return nil, err
		}
		invocations = append(invocations, turnOut.record)
		if turnOut.unknownTokens {
			if implementer == "developer" {
				unknownUsage["developer"] = true
			} else {
				unknownUsage["reviewer"] = true
			}
		}
		// Envelope blocked -> task blocked.
		if turnOut.blocked {
			if err := blockTask(w, store, taskID, turnOut.blockReason, clocks); err != nil {
				return nil, err
			}
			break
		}
		if turnOut.launchFailed {
			// Safely settled invocation failure: apply correction policy
			// with compact diagnostics. Consumed attempt already.
			lastGateFailure = turnOut.diagnostics
			hasHandoff = false
			// If no path remains, block on next iteration via budget checks.
			// Detect terminal exhaustion early.
			snap2 := w.Snapshot()
			devA := snap2.Reservations.DeveloperAttempts[taskID]
			leadC := 0
			if snap2.Reservations.LeadCorrections != nil {
				leadC = snap2.Reservations.LeadCorrections[taskID]
			}
			lim2 := approvalLimits(snap2)
			if implementer == "developer" && devA >= lim2.DevelopmentAttempts && leadC >= lim2.TechnicalLeadCorrections {
				if err := blockTask(w, store, taskID, "limit_reached: no correction path after invocation failure", clocks); err != nil {
					return nil, err
				}
				break
			}
			if implementer == "lead" && leadC >= lim2.TechnicalLeadCorrections {
				if err := blockTask(w, store, taskID, "limit_reached: no correction path after lead invocation failure", clocks); err != nil {
					return nil, err
				}
				break
			}
			continue
		}
		if turnOut.uncertain {
			// Uncertain execution preserves the fence; stop with workspace
			// intact and correction role preserved.
			if err := blockTask(w, store, taskID, "process_uncertain: implementation cleanup uncertain", clocks); err != nil {
				return nil, err
			}
			break
		}
		candidate = turnOut.candidate
		candidateParent = turnOut.taskParent
		candidateAttempt := turnOut.attempt
		// Reset per-candidate failure state; gates will repopulate.
		lastGateFailure = ""
		hasHandoff = false
		// Run mandatory gates with no agent active. Each sealed attempt
		// gets a fresh attempt-scoped checkout so identical commits still
		// run the full suite.
		gateOut, err := runGateSuite(ctx, &runGateArgs{
			w: w, store: store, runner: runner,
			task: task, taskID: taskID, candidate: candidate, taskParent: candidateParent,
			parentEnv: opts.ParentEnv, attempt: candidateAttempt, clocks: clocks,
		})
		if err != nil {
			return nil, err
		}
		invocations = append(invocations, gateOut.records...)
		if gateOut.uncertain {
			if err := blockTask(w, store, taskID, "process_uncertain: verification cleanup uncertain", clocks); err != nil {
				return nil, err
			}
			break
		}
		if !gateOut.passed {
			lastGateFailure = gateOut.failureDetail
			// Failed gate skips review. Apply correction policy: if
			// another correction and review are possible, continue;
			// otherwise block. Budget checks at the top will block when
			// no path remains; detect terminal case now for a stable
			// reason.
			snap2 := w.Snapshot()
			if !canCorrect(snap2, taskID, implementer) {
				if err := blockTask(w, store, taskID, "limit_reached: "+lastGateFailure, clocks); err != nil {
					return nil, err
				}
				break
			}
			continue
		}
		// Gates passed: request structured review. First and retried
		// lead-candidate reviews use the independent review policy.
		independent := implementer == "lead"
		// Check applicable invocation, cycle, duration and usage limits
		// before every paid review intent, including the first review.
		{
			snap2 := w.Snapshot()
			lim2 := approvalLimits(snap2)
			if reason := checkReviewLimits(snap2, lim2, taskID, unknownUsage); reason != "" {
				if err := blockTask(w, store, taskID, reason, clocks); err != nil {
					return nil, err
				}
				break
			}
			liveTask := clocks.remainingTask(lim2)
			liveRun := clocks.remainingRun(lim2)
			if liveTask <= 0 || liveRun <= 0 {
				if err := blockTask(w, store, taskID, "limit_reached: active budget exhausted", clocks); err != nil {
					return nil, err
				}
				break
			}
		}
		revOut, err := runReviewTurn(ctx, &runReviewArgs{
			w: w, store: store, runner: runner,
			task: task, taskID: taskID, candidate: candidate, taskParent: candidateParent,
			parentEnv: opts.ParentEnv, reviewer: opts.Reviewer,
			remainingTask: clocks.remainingTask(limits), remainingRun: clocks.remainingRun(limits),
			implementer: implementer, independent: independent, reviewHead: &reviewHead,
			clocks: clocks, unknownUsage: unknownUsage,
		})
		if err != nil {
			return nil, err
		}
		// A limit-block without reservation carries no invocation record.
		if revOut.verdict == "blocked" && revOut.reviewSeq == 0 && revOut.record.Seq == 0 {
			if err := blockTask(w, store, taskID, revOut.blockReason, clocks); err != nil {
				return nil, err
			}
			break
		}
		invocations = append(invocations, revOut.record)
		if revOut.unknownTokens {
			unknownUsage["reviewer"] = true
		}
		if revOut.launchFailed || revOut.malformed {
			// Retryable review failure or invalid verdict under an
			// established protocol: retry on the same candidate if a
			// review cycle remains, else block.
			snap2 := w.Snapshot()
			rc := 0
			if snap2.Reservations.ReviewCycles != nil {
				rc = snap2.Reservations.ReviewCycles[taskID]
			}
			lim2 := approvalLimits(snap2)
			if rc >= lim2.ReviewCycles || snap2.Reservations.ReviewerInvocations >= lim2.ReviewerInvocations {
				if err := blockTask(w, store, taskID, "limit_reached: review retries exhausted", clocks); err != nil {
					return nil, err
				}
				break
			}
			if reason := checkReviewLimits(snap2, lim2, taskID, unknownUsage); reason != "" {
				if err := blockTask(w, store, taskID, reason, clocks); err != nil {
					return nil, err
				}
				break
			}
			// Stay on the same candidate and retry review.
			// Preserve candidate for the next loop's review retry by
			// priming a synthetic correction state that re-enters review
			// without a new implementation. Simplest: run review again
			// immediately in the next iteration by stashing the candidate
			// and skipping implementation. We implement retry by looping
			// to a direct review retry here. The exact ordered gate suite
			// is carried through retries, never recomputed.
			retryOut, err := retryReviewUntilVerdict(ctx, w, store, runner, task, taskID, candidate, candidateParent, opts.ParentEnv, opts.Reviewer, &invocations, unknownUsage, &reviewHead, gateOut.gateSeqs, clocks)
			if err != nil {
				return nil, err
			}
			if retryOut.approved {
				candidate = retryOut.candidate
				candidateParent = retryOut.taskParent
				if err := publishApproved(ctx, w, store, task, taskID, candidate, candidateParent, retryOut.gateSeqs, retryOut.reviewSeq, candidateAttempt, clocks); err != nil {
					return nil, err
				}
				break
			}
			if retryOut.terminal != "" {
				break
			}
			if retryOut.handoffValid {
				lastHandoff = retryOut.handoff
				hasHandoff = true
				lastGateFailure = ""
				if !canCorrect(w.Snapshot(), taskID, implementer) {
					if err := blockTask(w, store, taskID, "limit_reached: correction budget exhausted after review", clocks); err != nil {
						return nil, err
					}
					break
				}
				continue
			}
			// If retry helper blocked, state already reflects it.
			break
		}
		if revOut.uncertain {
			if err := blockTask(w, store, taskID, "process_uncertain: review cleanup uncertain", clocks); err != nil {
				return nil, err
			}
			break
		}
		switch revOut.verdict {
		case "approved":
			if err := publishApproved(ctx, w, store, task, taskID, candidate, candidateParent, gateOut.gateSeqs, revOut.reviewSeq, candidateAttempt, clocks); err != nil {
				return nil, err
			}
		case "changes_requested":
			lastHandoff = revOut.handoff
			hasHandoff = true
			lastGateFailure = ""
			snap2 := w.Snapshot()
			if !canCorrect(snap2, taskID, implementer) {
				if err := blockTask(w, store, taskID, "limit_reached: correction budget exhausted after review", clocks); err != nil {
					return nil, err
				}
				break
			}
			// Next loop will implement a correction (possibly with
			// takeover if ordinary attempts are now exhausted).
			continue
		case "blocked":
			if err := blockTask(w, store, taskID, revOut.blockReason, clocks); err != nil {
				return nil, err
			}
		}
		// After approval or block, exit loop; state check at top will end.
		snap = w.Snapshot()
		for _, t := range snap.Tasks {
			if t.ID == taskID && (t.State == state.TaskApproved || t.State == state.TaskBlocked) {
				goto done
			}
		}
	}
done:
	final := w.Snapshot()
	var ftask state.TaskState
	for _, t := range final.Tasks {
		if t.ID == taskID {
			ftask = t
		}
	}
	tip := ""
	if store != nil {
		if v, err := store.ApprovedTip(ctx, opts.ParentEnv); err == nil {
			tip = v
		}
	}
	out := &Outcome{
		RunID:         runID,
		TaskID:        taskID,
		TaskState:     ftask.State,
		Candidate:     ftask.Candidate,
		TaskParent:    ftask.TaskParent,
		ApprovedTip:   tip,
		BlockReason:   ftask.BlockReason,
		GateHistory:   append([]state.GateEvidence{}, final.GateHistory...),
		ReviewHistory: append([]state.VerdictEvidence{}, final.ReviewHistory...),
		Reservations:  final.Reservations,
		Usage:         final.Usage,
		Invocations:   invocations,
		RunActiveMs:   final.RunActiveMs,
		TaskActiveMs:  ftask.ActiveMs,
	}
	if ftask.State == state.TaskApproved && tip != "" && ftask.Candidate != "" {
		out.Candidate = ftask.Candidate
		if tip == ftask.Candidate || (ftask.Candidate == ftask.TaskParent) {
			// NoChange or change both record the verified candidate.
			out.NoChange = ftask.Candidate == ftask.TaskParent
		}
	}
	// The published checkpoint must be the exact verified and reviewed candidate.
	return out, nil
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

func usageSum(m map[string]state.RoleUsage, role string) int64 {
	u, ok := m[role]
	if !ok {
		return 0
	}
	return u.InputTokens + u.OutputTokens
}

func remainingTaskFor(w *state.Writer, taskID string) time.Duration {
	snap := w.Snapshot()
	lim := approvalLimits(snap)
	var tms int64
	for _, t := range snap.Tasks {
		if t.ID == taskID {
			tms = t.ActiveMs
		}
	}
	return lim.TaskTimeout - time.Duration(tms)*time.Millisecond
}

func remainingRunFor(w *state.Writer) time.Duration {
	snap := w.Snapshot()
	lim := approvalLimits(snap)
	return lim.RunTimeout - time.Duration(snap.RunActiveMs)*time.Millisecond
}

func candidateNeedsWork(snap state.Snapshot, taskID string) bool {
	for _, t := range snap.Tasks {
		if t.ID == taskID {
			return t.State != state.TaskApproved && t.State != state.TaskBlocked
		}
	}
	return true
}

func canCorrect(snap state.Snapshot, taskID, implementer string) bool {
	lim := approvalLimits(snap)
	devA := snap.Reservations.DeveloperAttempts[taskID]
	leadC := 0
	if snap.Reservations.LeadCorrections != nil {
		leadC = snap.Reservations.LeadCorrections[taskID]
	}
	rc := 0
	if snap.Reservations.ReviewCycles != nil {
		rc = snap.Reservations.ReviewCycles[taskID]
	}
	// Need at least one future implementation and one future review.
	// Ordinary corrections need one reviewer invocation for the review;
	// takeover needs two (lead implementation plus the subsequent review).
	hasOneReview := rc < lim.ReviewCycles && snap.Reservations.ReviewerInvocations < lim.ReviewerInvocations
	hasTakeoverReview := rc+1 <= lim.ReviewCycles && snap.Reservations.ReviewerInvocations+2 <= lim.ReviewerInvocations
	if implementer == "developer" {
		if devA < lim.DevelopmentAttempts && hasOneReview {
			return true
		}
		// Takeover path requires shared capacity for lead plus review.
		if devA >= lim.DevelopmentAttempts && leadC < lim.TechnicalLeadCorrections && hasTakeoverReview {
			return true
		}
		return false
	}
	return leadC < lim.TechnicalLeadCorrections && hasOneReview
}

func blockTask(w *state.Writer, store *workspace.Store, taskID, reason string, clocks ...*activeClocks) error {
	nxt := w.Snapshot()
	nxt.Revision++
	for i := range nxt.Tasks {
		if nxt.Tasks[i].ID == taskID {
			nxt.Tasks[i].State = state.TaskBlocked
			nxt.Tasks[i].BlockReason = reason
			if nxt.Tasks[i].Summary == "" {
				nxt.Tasks[i].Summary = reason
			}
		}
	}
	// Preserve correction role (Implementer) and spent reservations by
	// leaving them untouched. Clear only a non-fenced operation; if an
	// uncertain operation fences, keep it to preserve the fence.
	if nxt.CurrentOperation != nil && nxt.CurrentOperation.State == state.OpCompleted && nxt.CurrentOperation.Cleanup == state.CleanupConfirmed {
		// Operation already resolved; keep refs.
	} else if nxt.CurrentOperation != nil && nxt.HasUnresolvedExecution() {
		// Keep the fence; do not clear uncertain execution.
	} else {
		// No unresolved fence; clear any quiescent intent.
		if nxt.CurrentOperation != nil && !nxt.HasUnresolvedExecution() {
			// Keep completed confirmed ops referenced; clearing is only
			// safe when the outcome is recorded. For a simple block with
			// no pending intent, nil is fine.
			if nxt.CurrentOperation.State != state.OpCompleted {
				nxt.CurrentOperation = nil
			}
		}
	}
	if len(clocks) > 0 && clocks[0] != nil {
		clocks[0].applyActive(&nxt, taskID)
	}
	if nxt.RunStatus == state.RunRunning || nxt.RunStatus == state.RunCreated {
		nxt.RunStatus = state.RunCompletedWithBlocked
	}
	return w.Save(nxt)
}

// runImplArgs bundles one implementation turn.
type runImplArgs struct {
	w               *state.Writer
	store           *workspace.Store
	runner          *process.Runner
	task            validate.Task
	taskID          string
	implementer     string
	parentEnv       []string
	dev             *FakeDeveloper
	remainingTask   time.Duration
	remainingRun    time.Duration
	lastHandoff     Handoff
	hasHandoff      bool
	lastGateFailure string
	clocks          *activeClocks
	unknownUsage    map[string]bool
}

type runImplOut struct {
	record        InvocationRecord
	candidate     string
	taskParent    string
	attempt       string
	blocked       bool
	blockReason   string
	launchFailed  bool
	diagnostics   string
	uncertain     bool
	unknownTokens bool
}

func runImplementationTurn(ctx context.Context, a *runImplArgs) (*runImplOut, error) {
	w, store, runner := a.w, a.store, a.runner
	snap := w.Snapshot()
	lim := approvalLimits(snap)
	deadline := clampAgent(lim, a.remainingTask, a.remainingRun)
	if deadline <= 0 {
		return nil, fmt.Errorf("controller: no active budget for implementation")
	}
	// Recheck approved executable identities before use. A replaced binary
	// must never run as the approved one.
	devExe := snap.Approval.DevPath
	devHash := snap.Approval.DevSHA256
	revExe := snap.Approval.RevPath
	revHash := snap.Approval.RevSHA256
	if a.implementer == "developer" {
		if err := verifyExeIdentity(devExe, devHash); err != nil {
			return &runImplOut{blocked: true, blockReason: "executable drift: developer executable identity mismatch"}, nil
		}
	} else {
		if err := verifyExeIdentity(revExe, revHash); err != nil {
			return &runImplOut{blocked: true, blockReason: "executable drift: lead executable identity mismatch"}, nil
		}
	}
	if err := verifyExeIdentity(snap.Approval.GitPath, snap.Approval.GitSHA256); err != nil {
		return &runImplOut{blocked: true, blockReason: "executable drift: git executable identity mismatch"}, nil
	}
	allowMs := deadline.Milliseconds()
	seq := snap.OpSeqHighWater + 1
	knownParent := ""
	for _, t := range snap.Tasks {
		if t.ID == a.taskID {
			knownParent = t.TaskParent
		}
	}
	var op *state.Operation
	if a.implementer == "developer" {
		op = state.PaidIntent(seq, state.OpDevelop, a.taskID, state.RoleDeveloper, allowMs)
	} else {
		op = state.PaidLeadIntent(seq, a.taskID, allowMs)
	}
	op.TaskParent = knownParent
	// Session policy.
	sessCfg := snap.Approval.Config.Sessions
	if sessCfg.Developer == "" {
		sessCfg.Developer = "fresh"
	}
	if sessCfg.LeadImplementation == "" {
		sessCfg.LeadImplementation = "fresh"
	}
	var resumeID, sessKey string
	if a.implementer == "developer" {
		sessKey = devSessionKey(a.taskID)
		if sessCfg.Developer == "reuse" {
			if v, ok := snap.Sessions[sessKey]; ok && v != "" {
				resumeID = v
			}
		}
	} else {
		sessKey = leadSessionKey(a.taskID)
		if sessCfg.LeadImplementation == "reuse" {
			if v, ok := snap.Sessions[sessKey]; ok && v != "" {
				resumeID = v
			}
		}
	}
	// Enforce implementation/review separation even after override: the
	// implementation resume must never equal a stored review session.
	for _, k := range []string{revSessionKey(a.taskID), indepSessionKey(a.taskID)} {
		if v, ok := snap.Sessions[k]; ok && v != "" && resumeID != "" && v == resumeID {
			return nil, fmt.Errorf("controller: implementation and review sessions must remain separate")
		}
	}
	// Atomically persist intent and reservation before any paid spawn.
	// The root-wide fence is checked before persisting: a persisted
	// unresolved intent authorizes its own spawn but fences all new work.
	if err := w.CheckLaunchAllowed(); err != nil {
		return nil, err
	}
	nxt := w.Snapshot()
	nxt.Revision++
	nxt.CurrentOperation = op
	if nxt.Reservations.DeveloperAttempts == nil {
		nxt.Reservations.DeveloperAttempts = map[string]int{}
	}
	if nxt.Reservations.LeadCorrections == nil {
		nxt.Reservations.LeadCorrections = map[string]int{}
	}
	if nxt.Reservations.ReviewCycles == nil {
		nxt.Reservations.ReviewCycles = map[string]int{}
	}
	if a.implementer == "developer" {
		nxt.Reservations.DeveloperInvocations++
		nxt.Reservations.DeveloperAttempts[a.taskID]++
	} else {
		nxt.Reservations.ReviewerInvocations++
		nxt.Reservations.LeadCorrections[a.taskID]++
	}
	for i := range nxt.Tasks {
		if nxt.Tasks[i].ID == a.taskID {
			if a.implementer == "developer" {
				nxt.Tasks[i].State = state.TaskImplementing
			} else {
				nxt.Tasks[i].State = state.TaskCorrecting
				nxt.Tasks[i].Implementer = "lead"
			}
		}
	}
	if err := w.Save(nxt); err != nil {
		return nil, err
	}
	// Paid subprocess: run the configured executable to prove sequential
	// execution, deadline clamping and cleanup.
	exePath := snap.Approval.DevPath
	model := snap.Approval.Config.Developer.Model
	envOverride := snap.Approval.Config.Developer.Env
	inherit := snap.Approval.Config.Developer.InheritEnv
	role := state.RoleDeveloper
	if a.implementer == "lead" {
		exePath = snap.Approval.RevPath
		model = snap.Approval.Config.Reviewer.Model
		envOverride = snap.Approval.Config.Reviewer.Env
		inherit = snap.Approval.Config.Reviewer.InheritEnv
		role = state.RoleReviewer
	}
	// Re-validate worktree ownership before handoff.
	devPath := ""
	for _, t := range w.Snapshot().Tasks {
		if t.ID == a.taskID {
			devPath = t.WorkspacePath
		}
	}
	if devPath == "" {
		return nil, fmt.Errorf("controller: workspace path is missing")
	}
	// Validate the implementation checkout before each handoff: the
	// worktree must still prove ownership and expected parent. Drift
	// blocks the handoff without consuming a new attempt beyond the
	// already-reserved one.
	if _, _, err := store.PrepareDev(ctx, a.taskID, a.parentEnv); err != nil {
		detail := "workspace drift: " + shortMsg(err)
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID, Passed: false, DurationMs: 0, TaskParent: knownParent, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", Phase: phaseFor(a.implementer), Model: model}
		// The paid intent is already reserved; record the drift as a
		// launch failure so correction policy applies.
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
		// Consume a fake step to keep the harness aligned, recording no handoff.
		if a.dev.next < len(a.dev.Steps) {
			a.dev.next++
		}
		rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, Model: model}
		return &runImplOut{record: rec, launchFailed: true, diagnostics: detail}, nil
	}
	childEnv, err := process.BuildEnv(a.parentEnv, inherit, envOverride)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	spec := process.Spec{Path: exePath, Args: []string{}, Dir: devPath, Env: childEnv, Timeout: deadline, MaxOutput: 1 << 20}
	pres, runErr := runner.Run(ctx, spec)
	duration := time.Since(start)
	durationMs := duration.Milliseconds()
	if durationMs < 0 {
		durationMs = 0
	}
	// Real evidence is retained for classification before fake payloads.
	// Scripted harness step.
	if a.dev.next >= len(a.dev.Steps) {
		return nil, fmt.Errorf("controller: fake developer has no step for turn %d", a.dev.next+1)
	}
	step := a.dev.Steps[a.dev.next]
	a.dev.next++
	// Durably deliver the correction context to the fresh invocation with
	// approved task context. The fake harness records delivery so tests can
	// prove the complete six-field handoff and gate diagnostics reached the
	// next turn. For gate failures the exact command and bounded
	// diagnostics are included via lastGateFailure.
	if a.dev != nil {
		a.dev.ReceivedHandoffs = append(a.dev.ReceivedHandoffs, a.lastHandoff)
		a.dev.ReceivedHasHandoff = append(a.dev.ReceivedHasHandoff, a.hasHandoff)
		a.dev.ReceivedGateFailures = append(a.dev.ReceivedGateFailures, a.lastGateFailure)
	}
	sessionID := step.Session
	if sessionID == "" {
		if resumeID != "" {
			sessionID = resumeID
		} else if a.implementer == "developer" {
			sessionID = fmt.Sprintf("sess-dev-%d", seq)
		} else {
			sessionID = fmt.Sprintf("sess-lead-%d", seq)
		}
	}
	// Classify real launch, exit, cancellation, timeout and cleanup
	// evidence before acting on fake payloads. A nonzero exit, surviving
	// group or uncertain cleanup must never let a scripted payload seal a
	// candidate.
	if runErr != nil {
		detail := "launch failed: " + runErr.Error()
		if len(detail) > 512 {
			detail = detail[:512]
		}
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID, Passed: false, DurationMs: durationMs, TaskParent: op.TaskParent, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", Phase: phaseFor(a.implementer), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if err := w.StoreResult(res); err != nil {
			return nil, err
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
		nxt2.CurrentOperation.SessionID = sessionID
		if pres.Started {
			nxt2.CurrentOperation.PID = pres.Pid
			nxt2.CurrentOperation.PGID = pres.Pid
		}
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		if a.clocks != nil {
			a.clocks.applyActive(&nxt2, a.taskID)
		} else {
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
		}
		addUsage(&nxt2, role, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if err := w.Save(nxt2); err != nil {
			return nil, err
		}
		nxt3 := w.Snapshot()
		nxt3.Revision++
		nxt3.CurrentOperation = nil
		if err := w.Save(nxt3); err != nil {
			return nil, err
		}
		rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		return &runImplOut{record: rec, launchFailed: true, diagnostics: detail, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	if !pres.Started {
		detail := "launch failed: not started"
		if pres.LaunchError != "" {
			detail += ": " + pres.LaunchError
		}
		if len(detail) > 512 {
			detail = detail[:512]
		}
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID, Passed: false, DurationMs: durationMs, TaskParent: op.TaskParent, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", Phase: phaseFor(a.implementer), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if err := w.StoreResult(res); err != nil {
			return nil, err
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
		nxt2.CurrentOperation.SessionID = sessionID
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		if a.clocks != nil {
			a.clocks.applyActive(&nxt2, a.taskID)
		} else {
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
		}
		addUsage(&nxt2, role, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if err := w.Save(nxt2); err != nil {
			return nil, err
		}
		nxt3 := w.Snapshot()
		nxt3.Revision++
		nxt3.CurrentOperation = nil
		if err := w.Save(nxt3); err != nil {
			return nil, err
		}
		rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		return &runImplOut{record: rec, launchFailed: true, diagnostics: detail, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	if pres.Cleanup != process.CleanupConfirmed {
		cleanupU := state.CleanupUncertain
		cleanupDetailU := pres.CleanupDetail
		if cleanupDetailU == "" {
			cleanupDetailU = "process group has survivors"
		}
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID, Passed: false, DurationMs: durationMs, TaskParent: op.TaskParent, Detail: "uncertain execution: " + cleanupDetailU, Cleanup: cleanupU, CleanupDetail: cleanupDetailU, Phase: phaseFor(a.implementer), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if err := w.StoreResult(res); err != nil {
			return nil, err
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = cleanupU
		nxt2.CurrentOperation.CleanupDetail = cleanupDetailU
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
		}
		if allowMs > durationMs {
			nxt2.UncertainBudgetMs += allowMs - durationMs
		}
		addUsage(&nxt2, role, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if nxt2.Sessions == nil {
			nxt2.Sessions = map[string]string{}
		}
		nxt2.Sessions[sessKey] = sessionID
		recordImplSession(nxt2.Sessions, sessionID)
		if err := w.Save(nxt2); err != nil {
			return nil, err
		}
		rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		return &runImplOut{record: rec, uncertain: true, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	if pres.TimedOut || pres.Cancelled {
		detail := "implementation timed out"
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID, Passed: false, DurationMs: durationMs, TaskParent: op.TaskParent, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", Phase: phaseFor(a.implementer), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if err := w.StoreResult(res); err != nil {
			return nil, err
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
		}
		addUsage(&nxt2, role, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if err := w.Save(nxt2); err != nil {
			return nil, err
		}
		nxt3 := w.Snapshot()
		nxt3.Revision++
		nxt3.CurrentOperation = nil
		if err := w.Save(nxt3); err != nil {
			return nil, err
		}
		rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		return &runImplOut{record: rec, launchFailed: true, diagnostics: detail, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	if pres.ExitCode != 0 || pres.Signaled {
		detail := fmt.Sprintf("implementation process exit %d", pres.ExitCode)
		if pres.Signaled {
			detail += " signal " + pres.Signal
		}
		if len(detail) > 512 {
			detail = detail[:512]
		}
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID, Passed: false, DurationMs: durationMs, TaskParent: op.TaskParent, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", Phase: phaseFor(a.implementer), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if err := w.StoreResult(res); err != nil {
			return nil, err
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
		}
		addUsage(&nxt2, role, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if nxt2.Sessions == nil {
			nxt2.Sessions = map[string]string{}
		}
		nxt2.Sessions[sessKey] = sessionID
		recordImplSession(nxt2.Sessions, sessionID)
		if err := w.Save(nxt2); err != nil {
			return nil, err
		}
		nxt3 := w.Snapshot()
		nxt3.Revision++
		nxt3.CurrentOperation = nil
		if err := w.Save(nxt3); err != nil {
			return nil, err
		}
		rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		return &runImplOut{record: rec, launchFailed: true, diagnostics: detail, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	// Native identity check on resume.
	if resumeID != "" && sessionID != resumeID {
		// Conflicting IDs invalidate the result: record a malformed
		// outcome that consumes the reserved attempt and routes to the
		// correction policy.
		detail := "session_unverified: returned session does not match resumed session"
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID, Passed: false, DurationMs: durationMs, TaskParent: op.TaskParent, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", Phase: phaseFor(a.implementer), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if step.InputTokens == nil || step.OutputTokens == nil {
			// Missing measurements recorded explicitly via nil.
		}
		if err := w.StoreResult(res); err != nil {
			return nil, err
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
		nxt2.CurrentOperation.CleanupDetail = "process group empty"
		nxt2.CurrentOperation.SessionID = sessionID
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
		addUsage(&nxt2, role, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if err := w.Save(nxt2); err != nil {
			return nil, err
		}
		rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		return &runImplOut{record: rec, launchFailed: true, diagnostics: detail, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	// Implementation and review sessions must stay separate: a fresh
	// implementation session must not equal any stored review session,
	// including historical ones. Enforce the approved resume policy: fresh
	// requires a never-seen session, reuse requires resuming.
	snapSess := w.Snapshot().Sessions
	revSeen := collectReviewSessions(snapSess)
	for _, k := range []string{revSessionKey(a.taskID), indepSessionKey(a.taskID)} {
		if v, ok := snapSess[k]; ok && v != "" {
			revSeen[v] = true
		}
	}
	if revSeen[sessionID] {
		detail := "session_unverified: implementation session collides with review session"
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID, Passed: false, DurationMs: durationMs, TaskParent: op.TaskParent, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", Phase: phaseFor(a.implementer), Model: model}
		if err := w.StoreResult(res); err != nil {
			return nil, err
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
		nxt2.CurrentOperation.SessionID = sessionID
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		if err := w.Save(nxt2); err != nil {
			return nil, err
		}
		rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs}
		return &runImplOut{record: rec, launchFailed: true, diagnostics: detail}, nil
	}
	// Enforce fresh implementation policy: a fresh turn must not reuse any
	// prior implementation session.
	if resumeID == "" {
		implSeen := collectImplSessions(snapSess)
		for _, k := range []string{devSessionKey(a.taskID), leadSessionKey(a.taskID)} {
			if v, ok := snapSess[k]; ok && v != "" {
				implSeen[v] = true
			}
		}
		policy := sessCfg.Developer
		if a.implementer == "lead" {
			policy = sessCfg.LeadImplementation
		}
		if policy == "" {
			policy = "fresh"
		}
		if policy == "fresh" && implSeen[sessionID] {
			detail := "session_unverified: implementation policy requires a fresh session"
			res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID, Passed: false, DurationMs: durationMs, TaskParent: op.TaskParent, Detail: detail, Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", Phase: phaseFor(a.implementer), Model: model}
			if err := w.StoreResult(res); err != nil {
				return nil, err
			}
			nxt2 := w.Snapshot()
			nxt2.Revision++
			nxt2.CurrentOperation.State = state.OpCompleted
			nxt2.CurrentOperation.Cleanup = state.CleanupConfirmed
			nxt2.CurrentOperation.SessionID = sessionID
			nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
			if err := w.Save(nxt2); err != nil {
				return nil, err
			}
			rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs}
			return &runImplOut{record: rec, launchFailed: true, diagnostics: detail}, nil
		}
	}
	// Fault injection overrides on top of a real sequential execution.
	cleanup := state.CleanupConfirmed
	cleanupDetail := "process group empty"
	passed := true
	if step.SimulateLaunchErr {
		detail := "simulated launch failure"
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID, Passed: false, DurationMs: durationMs, TaskParent: op.TaskParent, Detail: detail, Cleanup: cleanup, CleanupDetail: cleanupDetail, Phase: phaseFor(a.implementer), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if err := w.StoreResult(res); err != nil {
			return nil, err
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = cleanup
		nxt2.CurrentOperation.CleanupDetail = cleanupDetail
		nxt2.CurrentOperation.SessionID = sessionID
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
		addUsage(&nxt2, role, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if err := w.Save(nxt2); err != nil {
			return nil, err
		}
		rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		return &runImplOut{record: rec, launchFailed: true, diagnostics: detail, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	if step.SimulateTimeout {
		detail := "simulated agent timeout"
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID, Passed: false, DurationMs: durationMs, TaskParent: op.TaskParent, Detail: detail, Cleanup: cleanup, CleanupDetail: cleanupDetail, Phase: phaseFor(a.implementer), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if err := w.StoreResult(res); err != nil {
			return nil, err
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = cleanup
		nxt2.CurrentOperation.CleanupDetail = cleanupDetail
		nxt2.CurrentOperation.SessionID = sessionID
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
		addUsage(&nxt2, role, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if err := w.Save(nxt2); err != nil {
			return nil, err
		}
		rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		_ = passed
		return &runImplOut{record: rec, launchFailed: true, diagnostics: detail, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	if step.SimulateUncertain {
		cleanup = state.CleanupUncertain
		cleanupDetail = "simulated uncertain cleanup"
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID, Passed: false, DurationMs: durationMs, TaskParent: op.TaskParent, Detail: "uncertain execution", Cleanup: cleanup, CleanupDetail: cleanupDetail, Phase: phaseFor(a.implementer), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if err := w.StoreResult(res); err != nil {
			return nil, err
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = cleanup
		nxt2.CurrentOperation.CleanupDetail = cleanupDetail
		nxt2.CurrentOperation.SessionID = sessionID
		nxt2.ResultRefs = append(append([]uint64{}, nxt2.ResultRefs...), seq)
		nxt2.RunActiveMs += durationMs
		for i := range nxt2.Tasks {
			if nxt2.Tasks[i].ID == a.taskID {
				nxt2.Tasks[i].ActiveMs += durationMs
				nxt2.Tasks[i].ActiveIncomplete = true
			}
		}
		nxt2.RunActiveIncomplete = true
		// Conservatively debit the unused allowance.
		if allowMs > durationMs {
			nxt2.UncertainBudgetMs += allowMs - durationMs
		}
		addUsage(&nxt2, role, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if err := w.Save(nxt2); err != nil {
			return nil, err
		}
		rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		return &runImplOut{record: rec, uncertain: true, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	// Apply worktree action after confirmed agent exit, before sealing.
	if step.Action != nil {
		if err := step.Action(devPath); err != nil {
			return nil, fmt.Errorf("controller: fake developer action: %w", err)
		}
	}
	// Build envelope.
	var raw []byte
	if step.RawEnvelope != "" {
		raw = []byte(step.RawEnvelope)
	} else {
		outcome := step.Outcome
		if outcome == "" {
			outcome = "ready"
		}
		env := map[string]any{
			"version": 1, "task_id": a.taskID, "operation_id": FormatOpID(seq),
			"outcome": outcome, "summary": nonEmptyOr(step.Summary, "did work"),
			"block_reason": step.BlockReason,
		}
		// Ensure block_reason key exists even when empty.
		_ = env
		b, _ := json.Marshal(env)
		raw = b
	}
	outcome, summary, blockReason, verr := ValidateDeveloperEnvelope(raw, a.taskID, FormatOpID(seq))
	detail := ""
	if verr != nil {
		detail = "invalid implementation payload: " + verr.Error()
		if len(detail) > 512 {
			detail = detail[:512]
		}
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID, Passed: false, DurationMs: durationMs, TaskParent: op.TaskParent, Detail: detail, OutputExcerpt: boundedExcerpt(raw), Cleanup: cleanup, CleanupDetail: cleanupDetail, Phase: phaseFor(a.implementer), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if err := w.StoreResult(res); err != nil {
			return nil, err
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = cleanup
		nxt2.CurrentOperation.CleanupDetail = cleanupDetail
		nxt2.CurrentOperation.SessionID = sessionID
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
		addUsage(&nxt2, role, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if sessKey != "" {
			if nxt2.Sessions == nil {
				nxt2.Sessions = map[string]string{}
			}
			nxt2.Sessions[sessKey] = sessionID
			recordImplSession(nxt2.Sessions, sessionID)
		}
		if err := w.Save(nxt2); err != nil {
			return nil, err
		}
		rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		// Invalid payload under an established protocol follows the
		// correction policy with compact diagnostics.
		return &runImplOut{record: rec, launchFailed: true, diagnostics: detail, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	if outcome == "blocked" {
		res := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID, Passed: false, DurationMs: durationMs, TaskParent: op.TaskParent, Detail: summary + ": " + blockReason, Cleanup: cleanup, CleanupDetail: cleanupDetail, Phase: phaseFor(a.implementer), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
		if err := w.StoreResult(res); err != nil {
			return nil, err
		}
		nxt2 := w.Snapshot()
		nxt2.Revision++
		nxt2.CurrentOperation.State = state.OpCompleted
		nxt2.CurrentOperation.Cleanup = cleanup
		nxt2.CurrentOperation.CleanupDetail = cleanupDetail
		nxt2.CurrentOperation.SessionID = sessionID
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
		addUsage(&nxt2, role, step.InputTokens, step.OutputTokens, step.CachedTokens)
		if nxt2.Sessions == nil {
			nxt2.Sessions = map[string]string{}
		}
		nxt2.Sessions[sessKey] = sessionID
		recordImplSession(nxt2.Sessions, sessionID)
		if err := w.Save(nxt2); err != nil {
			return nil, err
		}
		rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		return &runImplOut{record: rec, blocked: true, blockReason: blockReason, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	// Ready: complete the paid implementation turn before sealing, then seal
	// under a separate durable Git intent. The paid intent covers agent
	// execution; the Git intent covers candidate creation. Both persist
	// before side effects and propagate durability failures.
	_ = summary
	attempt := fmt.Sprintf("a%d", seq)
	subject := a.task.CommitMessage
	// Complete the paid develop/lead turn first (agent exit already proven
	// with confirmed cleanup, exit 0, no timeout). No candidate yet.
	devRes := state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID, Passed: true, DurationMs: durationMs, Detail: summary, Cleanup: cleanup, CleanupDetail: cleanupDetail, TaskParent: knownParent, Phase: phaseFor(a.implementer), Model: model, InputTokens: step.InputTokens, OutputTokens: step.OutputTokens, CachedTokens: step.CachedTokens}
	if err := w.StoreResult(devRes); err != nil {
		return nil, err
	}
	nxtDev := w.Snapshot()
	nxtDev.Revision++
	nxtDev.CurrentOperation.State = state.OpCompleted
	nxtDev.CurrentOperation.Cleanup = cleanup
	nxtDev.CurrentOperation.CleanupDetail = cleanupDetail
	nxtDev.CurrentOperation.SessionID = sessionID
	if pres.Started {
		nxtDev.CurrentOperation.PID = pres.Pid
		nxtDev.CurrentOperation.PGID = pres.Pid
	}
	nxtDev.ResultRefs = append(append([]uint64{}, nxtDev.ResultRefs...), seq)
	if a.clocks != nil {
		a.clocks.applyActive(&nxtDev, a.taskID)
	} else {
		nxtDev.RunActiveMs += durationMs
		for i := range nxtDev.Tasks {
			if nxtDev.Tasks[i].ID == a.taskID {
				nxtDev.Tasks[i].ActiveMs += durationMs
			}
		}
	}
	addUsage(&nxtDev, role, step.InputTokens, step.OutputTokens, step.CachedTokens)
	if nxtDev.Sessions == nil {
		nxtDev.Sessions = map[string]string{}
	}
	nxtDev.Sessions[sessKey] = sessionID
	recordImplSession(nxtDev.Sessions, sessionID)
	if err := w.Save(nxtDev); err != nil {
		return nil, err
	}
	if err := clearCompletedOp(w); err != nil {
		return nil, err
	}
	// Separate durable Git intent for sealing.
	if err := verifyExeIdentity(snap.Approval.GitPath, snap.Approval.GitSHA256); err != nil {
		detail := "executable drift: git executable identity mismatch"
		rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens), Passed: true}
		return &runImplOut{record: rec, launchFailed: true, diagnostics: detail, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	gitSeq, gerr := runGitIntent(w, a.taskID, knownParent, "", a.clocks)
	if gerr != nil {
		return nil, gerr
	}
	gitStart := time.Now()
	cand, _, err := store.Seal(ctx, a.taskID, attempt, subject, a.parentEnv)
	gitDurMs := time.Since(gitStart).Milliseconds()
	if gitDurMs < 0 {
		gitDurMs = 0
	}
	if err != nil {
		detail := "seal failed: " + err.Error()
		if len(detail) > 512 {
			detail = detail[:512]
		}
		cleanupG := state.CleanupConfirmed
		cleanupDetailG := "process group empty"
		uncertainGit := strings.Contains(err.Error(), "uncertain")
		if uncertainGit {
			cleanupG = state.CleanupUncertain
			cleanupDetailG = err.Error()
			if len(cleanupDetailG) > 512 {
				cleanupDetailG = cleanupDetailG[:512]
			}
		}
		resG := state.Result{Version: state.SnapshotVersion, Seq: gitSeq, RunID: w.RunID(), Kind: state.OpGit, TaskID: a.taskID, Passed: false, DurationMs: gitDurMs, TaskParent: knownParent, Detail: detail, Cleanup: cleanupG, CleanupDetail: cleanupDetailG, Phase: "git"}
		if serr := w.StoreResult(resG); serr != nil {
			return nil, serr
		}
		nxtG := w.Snapshot()
		nxtG.Revision++
		nxtG.CurrentOperation.State = state.OpCompleted
		nxtG.CurrentOperation.Cleanup = cleanupG
		nxtG.CurrentOperation.CleanupDetail = cleanupDetailG
		nxtG.ResultRefs = append(append([]uint64{}, nxtG.ResultRefs...), gitSeq)
		if a.clocks != nil {
			a.clocks.applyActive(&nxtG, a.taskID)
		}
		if uncertainGit {
			nxtG.RunActiveIncomplete = true
			for i := range nxtG.Tasks {
				if nxtG.Tasks[i].ID == a.taskID {
					nxtG.Tasks[i].ActiveIncomplete = true
				}
			}
		}
		if serr := w.Save(nxtG); serr != nil {
			return nil, serr
		}
		if uncertainGit {
			rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
			return &runImplOut{record: rec, uncertain: true, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
		}
		if err := clearCompletedOp(w); err != nil {
			return nil, err
		}
		rec := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens)}
		return &runImplOut{record: rec, launchFailed: true, diagnostics: detail, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
	}
	tp := knownParent
	resG2 := state.Result{Version: state.SnapshotVersion, Seq: gitSeq, RunID: w.RunID(), Kind: state.OpGit, TaskID: a.taskID, Passed: true, DurationMs: gitDurMs, Detail: "sealed", Cleanup: state.CleanupConfirmed, CleanupDetail: "process group empty", TaskParent: knownParent, Candidate: cand, Phase: "git"}
	if serr := w.StoreResult(resG2); serr != nil {
		return nil, serr
	}
	nxtG2 := w.Snapshot()
	nxtG2.Revision++
	nxtG2.CurrentOperation.State = state.OpCompleted
	nxtG2.CurrentOperation.Cleanup = state.CleanupConfirmed
	nxtG2.CurrentOperation.CleanupDetail = "process group empty"
	nxtG2.ResultRefs = append(append([]uint64{}, nxtG2.ResultRefs...), gitSeq)
	for i := range nxtG2.Tasks {
		if nxtG2.Tasks[i].ID == a.taskID {
			nxtG2.Tasks[i].Candidate = cand
			nxtG2.Tasks[i].TaskParent = tp
		}
	}
	if a.clocks != nil {
		a.clocks.applyActive(&nxtG2, a.taskID)
	}
	if serr := w.Save(nxtG2); serr != nil {
		return nil, serr
	}
	if err := clearCompletedOp(w); err != nil {
		return nil, err
	}
	rec2 := InvocationRecord{Seq: seq, Role: role, Phase: phaseFor(a.implementer), Deadline: deadline, SessionID: sessionID, ResumeID: resumeID, Model: model, DurationMs: durationMs, Input: copyTokens(step.InputTokens), Output: copyTokens(step.OutputTokens), Cached: copyTokens(step.CachedTokens), Passed: true}
	return &runImplOut{record: rec2, candidate: cand, taskParent: tp, attempt: attempt, unknownTokens: step.InputTokens == nil || step.OutputTokens == nil}, nil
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
	if len(b) > 512 {
		return string(b[:512])
	}
	return string(b)
}

func addUsage(snap *state.Snapshot, role string, in, out, cached *int64) {
	if snap.Usage == nil {
		snap.Usage = map[string]state.RoleUsage{}
	}
	u := snap.Usage[role]
	u.Invocations++
	if in != nil {
		u.InputTokens += *in
	}
	if out != nil {
		u.OutputTokens += *out
	}
	if cached != nil {
		u.CachedTokens += *cached
	}
	snap.Usage[role] = u
}
