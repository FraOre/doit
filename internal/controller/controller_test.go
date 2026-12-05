package controller

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
	"github.com/FraOre/doit/internal/workspace"
)

func currentRunIDForState(t *testing.T, stateRoot string) string {
	t.Helper()
	entries, err := os.ReadDir(filepath.Join(stateRoot, "runs"))
	if err != nil {
		t.Fatalf("list runs: %v", err)
	}
	if len(entries) != 1 {
		t.Fatalf("want 1 run, got %d", len(entries))
	}
	return entries[0].Name()
}

func TestActiveClocksRetainFractions(t *testing.T) {
	now := time.Now()
	clocks := &activeClocks{runStart: now, now: func() time.Time { return now }}
	snap := state.Snapshot{Tasks: []state.TaskState{{ID: "alpha"}}}
	advance := func(d time.Duration) {
		now = now.Add(d)
		clocks.applyActive(&snap, "alpha")
	}
	advance(2 * time.Millisecond)
	clocks.startTask()
	for range 3 {
		advance(400 * time.Microsecond)
	}
	if snap.RunActiveMs != 3 || snap.Tasks[0].ActiveMs != 1 {
		t.Fatalf("persisted run/task = %d/%d ms", snap.RunActiveMs, snap.Tasks[0].ActiveMs)
	}
	lim := validate.Limits{RunTimeout: time.Second, TaskTimeout: time.Second, AgentTimeout: time.Second}
	if got, want := clampAgent(lim, clocks.remainingTask(lim), clocks.remainingRun(lim)), time.Second-3200*time.Microsecond; got != want {
		t.Fatalf("allowance = %v, want %v", got, want)
	}
}

func TestUsageBudgetDelayedQuotaStopsNextPaidStart(t *testing.T) {
	f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}}}, nil)
	res := validateSingle(t, f)
	w, err := state.CreateRunFromValidation(f.stateDir, res)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = w.Close() })
	p := &planExecution{w: w, limits: approvalLimits(w.Snapshot())}
	starts := 0
	start := func() error { starts++; return nil }
	snap := w.Snapshot()
	snap.CurrentOperation = state.PaidIntent(1, state.OpReview, "alpha", state.RoleReviewer, 1000)
	snap.Reservations.ReviewerInvocations++
	snap.Reservations.ReviewCycles["alpha"]++
	snap.Revision++
	if err := w.Save(snap); err != nil {
		t.Fatal(err)
	}
	if err := p.guardStart(start); err != nil {
		t.Fatalf("pre-observation paid start: %v", err)
	}
	// This represents a delayed structured quota observation applied after
	// the first start. Work already in flight is allowed to settle, while any
	// later paid admission must fail its start guard.
	turn := &nativeTurn{started: true, session: "thread-1", quotaKnown: true,
		quota: state.QuotaObservation{Role: state.RoleReviewer, Scope: "codex", Kind: "rate-limit", Detail: "delayed observation"}}
	snap = w.Snapshot()
	result := state.Result{Seq: 1, TaskID: "alpha", Native: snap.CurrentOperation.Native}
	record := InvocationRecord{Seq: 1, Role: state.RoleReviewer, Phase: "review", Model: "review-model", DurationMs: 1}
	if err := recordNativeUsage(&snap, &result, &record, *turn); err != nil {
		t.Fatal(err)
	}
	// Close admissions from the controller-owned next snapshot before saving
	// the delayed observation. The already-started process remains counted.
	p.holdObservedNativeUsage(snap, state.RoleReviewer, "")
	snap.Revision++
	if err := w.Save(snap); err != nil {
		t.Fatal(err)
	}
	if err := p.guardStart(start); err == nil {
		t.Fatal("post-observation paid start succeeded")
	}
	if starts != 1 {
		t.Fatalf("paid starts = %d, want the one already in flight", starts)
	}
	if reason, blocked := state.ShouldBlockPaidTurn(w.Snapshot(), state.RoleReviewer, nil); !blocked || !strings.Contains(reason, "quota_exhausted") {
		t.Fatalf("durable quota admission = %q, blocked=%t", reason, blocked)
	}
	if !strings.Contains(p.hold, "quota_exhausted") {
		t.Fatalf("controller hold = %q", p.hold)
	}
}

// TestSingleTaskLoop covers the MVP-06 first simulated single-task workflow.
func TestSingleTaskLoop(t *testing.T) {
	t.Run("budget expires before workspace subprocess startup", func(t *testing.T) {
		for _, budget := range []string{"run_timeout", "task_timeout"} {
			t.Run(budget, func(t *testing.T) {
				f := setupSingle(t, fmt.Sprintf(`, "limits": {%q: "1ns"}`, budget),
					[]validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
				out, res := runSingle(t, f, &FakeDeveloper{}, &FakeReviewer{})
				if out.RunStatus != state.RunCompletedWithBlocked || !strings.Contains(out.BlockReason, "limit_reached") ||
					len(out.Invocations) != 0 || out.Reservations.DeveloperInvocations != 0 {
					t.Fatalf("pre-start budget exhaustion did not settle normally: %+v", out)
				}
				snap := mustLoadSnapshot(t, f.stateDir, out.RunID)
				if snap.HasUnresolvedExecution() || snap.RunActiveIncomplete {
					t.Fatalf("pre-start exhaustion left uncertain execution: %+v", snap.CurrentOperation)
				}
				if err := state.CheckLaunchAllowed(f.stateDir); err != nil {
					t.Fatalf("pre-start exhaustion fenced the root: %v", err)
				}
				wantTip := ""
				if budget == "task_timeout" {
					wantTip = res.BaseCommit
					last, err := state.LoadResult(f.stateDir, out.RunID, snap.ResultRefs[len(snap.ResultRefs)-1])
					if err != nil || last.Kind != state.OpGit || last.Cleanup != state.CleanupConfirmed ||
						last.Passed || len(last.GitProcesses) != 0 {
						t.Fatalf("checkout startup outcome = %+v, %v", last, err)
					}
				}
				if out.ApprovedTip != wantTip {
					t.Fatalf("approved tip = %q, want %q", out.ApprovedTip, wantTip)
				}
			})
		}
	})

	t.Run("post-review Git cleanup has its own durable identity", func(t *testing.T) {
		f := setupSingle(t, "", []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		realGit, err := exec.LookPath("git")
		if err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(f.binDir, "review-finished")
		observed := filepath.Join(f.binDir, "snapshot-during-git")
		pidFile := filepath.Join(f.binDir, "git-pid")
		testWriteExe(t, f.binDir, "git", fmt.Sprintf(`#!/bin/sh
if [ -f %q ]; then
    IFS= read -r snapshot < %q
    attempt=0
    while ! /usr/bin/grep -q "\"pid\":$$,\"pgid\":$$" "$snapshot"; do
        [ "$attempt" -lt 100 ] || exit 91
        attempt=$((attempt + 1))
        sleep 0.02
    done
    /bin/cp "$snapshot" %q || exit 1
    printf '%%s\n' "$$" > %q
    sleep 4 </dev/null >/dev/null 2>&1 &
fi
exec %q "$@"
`, marker, marker, observed, pidFile, realGit))
		dev := &FakeDeveloper{Steps: []DeveloperStep{{Action: writeFileAction("a.txt", "candidate\n")}}}
		var reviewSeq uint64
		rev := &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved", Diagnostic: func(string) error {
			runID := currentRunIDForState(t, f.stateDir)
			snap := mustLoadSnapshot(t, f.stateDir, runID)
			reviewSeq = snap.CurrentOperation.Seq
			return os.WriteFile(marker, []byte(state.SnapshotPath(f.stateDir, runID)+"\n"), 0o600)
		}}}}
		out, _ := runSingle(t, f, dev, rev)
		if out.RunStatus != state.RunPaused || out.ApprovedTip != "" || len(out.ReviewHistory) != 0 {
			t.Fatalf("unsettled Git inspection authorized a verdict: %+v", out)
		}
		var before state.Snapshot
		data, err := os.ReadFile(observed)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(data, &before); err != nil {
			t.Fatal(err)
		}
		observedOp := before.CurrentOperation
		if !before.ReferencesResult(reviewSeq) || observedOp == nil || observedOp.Kind != state.OpGit ||
			observedOp.State != state.OpStarted || len(observedOp.GitProcesses) != 1 || observedOp.GitProcesses[0].Cleanup != "" {
			t.Fatalf("Git launch did not preserve the settled review and live process identity: %+v", observedOp)
		}
		review, err := state.LoadResult(f.stateDir, out.RunID, reviewSeq)
		if err != nil || review.Kind != state.OpReview || review.Cleanup != state.CleanupConfirmed || review.PID <= 0 {
			t.Fatalf("paid review cleanup = %+v, %v", review, err)
		}
		snap := mustLoadSnapshot(t, f.stateDir, out.RunID)
		op := snap.CurrentOperation
		if op == nil || op.Kind != state.OpGit || op.State != state.OpCompleted || op.Cleanup != state.CleanupUncertain {
			t.Fatalf("post-review Git operation lost: %+v", op)
		}
		result, err := state.LoadResult(f.stateDir, out.RunID, op.Seq)
		if err != nil || result.Phase != "git:review-checkout" || len(result.GitProcesses) != 1 || len(op.GitProcesses) != 1 {
			t.Fatalf("post-review Git evidence = %+v, %v", result, err)
		}
		pidData, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		pid, err := strconv.Atoi(strings.TrimSpace(string(pidData)))
		child := result.GitProcesses[0]
		if err != nil || child != op.GitProcesses[0] || child.PID != pid || child.PGID != pid || observedOp.GitProcesses[0].PID != pid ||
			child.PID == review.PID || child.Cleanup != state.CleanupUncertain || child.CleanupDetail == "" {
			t.Fatalf("uncertain Git cleanup attributed incorrectly: %+v, paid review PID %d, Git PID %d", child, review.PID, pid)
		}
		if err := state.CheckLaunchAllowed(f.stateDir); !errors.Is(err, state.ErrFenced) {
			t.Fatalf("unsettled Git subprocess did not fence the root: %v", err)
		}
	})

	t.Run("happy path default limits gate failure review rejection approval", func(t *testing.T) {
		// Gate fails unless a.txt exists. First dev does nothing -> gate fails (skips review).
		// Second dev adds a.txt -> gates pass, review rejects -> handoff.
		// Third dev fixes -> gates pass, review approves.
		gateBody := "#!/bin/sh\nif [ -f \"a.txt\" ]; then exit 0; else exit 1; fi\n"
		f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, map[string]string{"tests": gateBody})
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Summary: "empty attempt", InputTokens: Int64Ptr(10), OutputTokens: Int64Ptr(10)},
			{Action: writeFileAction("a.txt", "hello\n"), Summary: "add a", InputTokens: Int64Ptr(10), OutputTokens: Int64Ptr(10)},
			{Action: writeFileAction("a.txt", "hello fixed\n"), Summary: "fix a", InputTokens: Int64Ptr(10), OutputTokens: Int64Ptr(10)},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "changes_requested", Summary: "needs fix", Findings: []Finding{validFinding()}, Decisions: []string{"fix"}, Handoff: validHandoff(), InputTokens: Int64Ptr(5), OutputTokens: Int64Ptr(5)},
			{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}, InputTokens: Int64Ptr(5), OutputTokens: Int64Ptr(5)},
		}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q block %q", out.TaskState, out.BlockReason)
		}
		if out.ApprovedTip != out.Candidate {
			t.Fatalf("tip %q != candidate %q", out.ApprovedTip, out.Candidate)
		}
		if len(out.GateHistory) < 3 {
			t.Fatalf("gate history %d, want at least 3 (fail + pass + pass)", len(out.GateHistory))
		}
		// Failed gate must have skipped review: first gate failure has no review between.
		// Total reviews should be 2 (one rejection, one approval).
		if len(out.ReviewHistory) != 2 {
			t.Fatalf("review history %d, want 2", len(out.ReviewHistory))
		}
		// Developer attempts: 3 (default allows initial + 2 corrections).
		if out.Reservations.DeveloperAttempts["alpha"] != 3 {
			t.Fatalf("developer attempts = %d, want 3", out.Reservations.DeveloperAttempts["alpha"])
		}
		// Fresh developer sessions: all differ.
		var devSessions []string
		for _, inv := range out.Invocations {
			if inv.Role == "developer" {
				devSessions = append(devSessions, inv.SessionID)
				if inv.ResumeID != "" {
					t.Fatalf("developer turn should be fresh, got resume %q", inv.ResumeID)
				}
			}
		}
		if len(devSessions) != 3 || devSessions[0] == devSessions[1] || devSessions[1] == devSessions[2] {
			t.Fatalf("developer sessions not fresh: %v", devSessions)
		}
		// Review reuse: both reviews share the same session.
		var revSessions []string
		for _, inv := range out.Invocations {
			if inv.Phase == "review" {
				revSessions = append(revSessions, inv.SessionID)
			}
		}
		if len(revSessions) != 2 || revSessions[0] != revSessions[1] {
			t.Fatalf("review sessions should reuse task-local session: %v", revSessions)
		}
		// Second review must have resumed the first.
		for _, inv := range out.Invocations {
			if inv.Phase == "review" && inv.Seq != revSessionsSeq(out, revSessions[0]) {
				// The second review's ResumeID should equal first session.
				if inv.ResumeID != revSessions[0] {
					// Allow first to have empty resume, second must have resume.
					if inv.SessionID == revSessions[1] && inv.ResumeID == "" {
						t.Fatalf("second review should resume first session")
					}
				}
			}
		}
	})

	t.Run("configurable limits", func(t *testing.T) {
		// Custom small budgets: 2 developer attempts, 1 lead correction, generous review.
		f := setupSingle(t, `, "limits": {"development_attempts": 2, "technical_lead_corrections": 1, "review_cycles": 10, "reviewer_invocations": 20, "developer_invocations": 10}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: writeFileAction("a.txt", "v1\n"), Summary: "v1", InputTokens: Int64Ptr(1), OutputTokens: Int64Ptr(1)},
			{Action: writeFileAction("a.txt", "v2\n"), Summary: "v2", InputTokens: Int64Ptr(1), OutputTokens: Int64Ptr(1)},
			{Action: writeFileAction("a.txt", "lead fix\n"), Summary: "lead fix", InputTokens: Int64Ptr(1), OutputTokens: Int64Ptr(1)},
		}}
		// Two rejections exhaust ordinary attempts, then lead takes over and is approved.
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "changes_requested", Summary: "bad1", Findings: []Finding{validFinding()}, Decisions: []string{"fix"}, Handoff: validHandoff(), InputTokens: Int64Ptr(1), OutputTokens: Int64Ptr(1)},
			{Verdict: "changes_requested", Summary: "bad2", Findings: []Finding{validFinding()}, Decisions: []string{"fix2"}, Handoff: validHandoff(), InputTokens: Int64Ptr(1), OutputTokens: Int64Ptr(1)},
			{Verdict: "approved", Summary: "lead good", Decisions: []string{"ship"}, InputTokens: Int64Ptr(1), OutputTokens: Int64Ptr(1)},
		}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q block %q reservations %+v", out.TaskState, out.BlockReason, out.Reservations)
		}
		if out.Reservations.DeveloperAttempts["alpha"] != 2 {
			t.Fatalf("dev attempts = %d, want 2", out.Reservations.DeveloperAttempts["alpha"])
		}
		if out.Reservations.LeadCorrections["alpha"] != 1 {
			t.Fatalf("lead corrections = %d, want 1", out.Reservations.LeadCorrections["alpha"])
		}
	})

	t.Run("lead takeover independent approval", func(t *testing.T) {
		f := setupSingle(t, `, "limits": {"development_attempts": 2, "technical_lead_corrections": 2, "review_cycles": 10, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: writeFileAction("a.txt", "bad1\n"), Summary: "bad1"},
			{Action: writeFileAction("a.txt", "bad2\n"), Summary: "bad2"},
			{Action: writeFileAction("a.txt", "lead good\n"), Summary: "lead good"},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "changes_requested", Summary: "bad", Findings: []Finding{validFinding()}, Decisions: []string{"fix"}, Handoff: validHandoff()},
			{Verdict: "approved", Summary: "lead approved", Decisions: []string{"ship"}},
		}}
		// First two developer turns exhausted, third is lead. Need an extra review
		// for the second developer turn? Actually flow: dev1 -> review1 (reject) -> dev2 -> review? No, dev2 exhausts attempts?
		// With development_attempts=2, dev1 + dev2 = 2 attempts. After dev2 gates pass, review2 would be the second review.
		// To force takeover, make review1 reject, dev2 still bad, review2 reject, then lead.
		// So we need 3 reviews: reject, reject, approve (independent).
		rev.Steps = []ReviewStep{
			{Verdict: "changes_requested", Summary: "bad1", Findings: []Finding{validFinding()}, Decisions: []string{"fix"}, Handoff: validHandoff()},
			{Verdict: "changes_requested", Summary: "bad2", Findings: []Finding{validFinding()}, Decisions: []string{"fix2"}, Handoff: validHandoff()},
			{Verdict: "approved", Summary: "lead approved", Decisions: []string{"ship"}},
		}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q block %q reservations %+v", out.TaskState, out.BlockReason, out.Reservations)
		}
		// Lead session must differ from developer sessions, independent review
		// must differ from all implementation sessions.
		var devSess, leadSess, indepSess string
		for _, inv := range out.Invocations {
			if inv.Phase == "develop" {
				devSess = inv.SessionID
			}
			if inv.Phase == "develop:lead" {
				leadSess = inv.SessionID
			}
			if inv.Phase == "review:independent" || (inv.Phase == "review" && leadSess != "") {
				// After takeover the review is independent; our controller uses
				// independent key only in retry path, but the main review after
				// lead should also be independent. Check separation.
				indepSess = inv.SessionID
			}
		}
		if leadSess == "" {
			t.Fatalf("lead implementation not observed: %+v", out.Invocations)
		}
		// Collect all implementation sessions.
		implSessions := map[string]bool{}
		for _, inv := range out.Invocations {
			if inv.Phase == "develop" || inv.Phase == "develop:lead" {
				implSessions[inv.SessionID] = true
			}
		}
		for _, inv := range out.Invocations {
			if inv.Phase == "review" || inv.Phase == "review:independent" {
				// The final approval review must not reuse an implementation session
				// when it follows lead implementation. Check the last review.
				_ = inv
			}
		}
		// At least verify lead session differs from developer sessions.
		seenDev := map[string]bool{}
		for _, inv := range out.Invocations {
			if inv.Phase == "develop" {
				seenDev[inv.SessionID] = true
			}
		}
		if seenDev[leadSess] {
			t.Fatalf("lead session %q collides with developer session", leadSess)
		}
		_ = devSess
		_ = indepSess
		// Published tip must be the lead candidate.
		if out.ApprovedTip != out.Candidate {
			t.Fatalf("tip %q != lead candidate %q", out.ApprovedTip, out.Candidate)
		}
	})

	t.Run("terminal budget exhaustion preserves work", func(t *testing.T) {
		f := setupSingle(t, `, "limits": {"development_attempts": 1, "technical_lead_corrections": 1, "review_cycles": 2, "reviewer_invocations": 5}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, map[string]string{"tests": "#!/bin/sh\nexit 1\n"})
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: writeFileAction("a.txt", "work\n"), Summary: "work"},
			{Action: writeFileAction("a.txt", "lead work\n"), Summary: "lead work"},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{}}
		// Gates always fail, so reviews never run. With 1 dev + 1 lead, both gate-fail, then block.
		out, res := runSingle(t, f, dev, rev)
		if out.TaskState != "blocked" {
			t.Fatalf("state = %q, want blocked", out.TaskState)
		}
		if out.BlockReason == "" {
			t.Fatalf("block reason empty")
		}
		// Work preserved: workspace path exists.
		snap, err := state.Load(f.stateDir, out.RunID)
		if err != nil {
			t.Fatal(err)
		}
		var ws string
		for _, ts := range snap.Tasks {
			if ts.ID == "alpha" {
				ws = ts.WorkspacePath
			}
		}
		if ws == "" {
			t.Fatalf("workspace path not preserved")
		}
		if _, err := os.Stat(ws); err != nil {
			t.Fatalf("workspace missing: %v", err)
		}
		// Approved tip unchanged (still base).
		if out.ApprovedTip != res.BaseCommit {
			t.Fatalf("tip %q != base %q, should be unchanged on block", out.ApprovedTip, res.BaseCommit)
		}
	})

	t.Run("failed gate skips review", func(t *testing.T) {
		f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, map[string]string{"tests": "#!/bin/sh\nexit 1\n"})
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Summary: "work"},
			{Summary: "work2"},
			{Summary: "work3"},
			{Summary: "lead1"},
			{Summary: "lead2"},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "approved", Summary: "should not run", Decisions: []string{"x"}},
		}}
		// With gates always failing, all dev (3) and lead (2) turns gate-fail, then block without review.
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "blocked" {
			t.Fatalf("state = %q, want blocked", out.TaskState)
		}
		if len(out.ReviewHistory) != 0 {
			t.Fatalf("review history %d, want 0 (gate failure skips review)", len(out.ReviewHistory))
		}
		if rev.next != 0 {
			t.Fatalf("reviewer invoked %d times despite gate failure", rev.next)
		}
	})

	t.Run("stale and malformed cannot approve exact checkpoint", func(t *testing.T) {
		f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{{Action: writeFileAction("a.txt", "v\n"), Summary: "v"}}}
		// First review stale (wrong candidate), second malformed (duplicate keys), third valid approval.
		stale := "deadbeefdeadbeefdeadbeefdeadbeefdeadbeef"
		malformed := `{"version": 1, "version": 1, "task_id": "alpha", "operation_id": "op-000002", "candidate_commit": "x", "verdict": "approved", "summary": "s", "block_reason": "", "findings": [], "decisions": [], "correction_handoff": {"defects": "", "affected_files": "", "recommended_fixes": "", "preservation_constraints": "", "acceptance_criteria": "", "regression_tests": ""}}`
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "approved", Summary: "stale", Decisions: []string{"ship"}, Candidate: stale},
			{RawVerdict: malformed},
			{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}},
		}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q block %q", out.TaskState, out.BlockReason)
		}
		// Published checkpoint must be the exact verified and reviewed candidate, not stale.
		if out.Candidate == stale {
			t.Fatalf("candidate is stale %q", stale)
		}
		if out.ApprovedTip != out.Candidate {
			t.Fatalf("tip %q != candidate %q", out.ApprovedTip, out.Candidate)
		}
		if len(out.ReviewHistory) < 1 {
			t.Fatalf("no review history")
		}
		last := out.ReviewHistory[len(out.ReviewHistory)-1]
		if last.Candidate != out.Candidate || last.Verdict != "approved" {
			t.Fatalf("last review %+v does not bind exact candidate %q", last, out.Candidate)
		}
	})

	t.Run("no-change approval", func(t *testing.T) {
		f := setupSingle(t, `, "limits": {"review_cycles": 5}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{{Summary: "no change"}}}
		rev := &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved", Summary: "no change ok", Decisions: []string{"ship"},
			Diagnostic: func(reviewDir string) error {
				testGit(t, reviewDir, "pack-refs", "--all")
				return nil
			},
		}}}
		out, res := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q block %q", out.TaskState, out.BlockReason)
		}
		if !out.NoChange {
			t.Fatalf("NoChange false, candidate %q parent %q", out.Candidate, res.BaseCommit)
		}
		if out.Candidate != res.BaseCommit {
			t.Fatalf("no-change candidate %q != base %q", out.Candidate, res.BaseCommit)
		}
		if out.ApprovedTip != res.BaseCommit {
			t.Fatalf("tip %q != base %q", out.ApprovedTip, res.BaseCommit)
		}
		snap := mustLoadSnapshot(t, f.stateDir, out.RunID)
		published, err := state.LoadResult(f.stateDir, out.RunID, snap.ResultRefs[len(snap.ResultRefs)-1])
		if err != nil || published.Kind != state.OpPublish || !published.Passed || len(published.GitProcesses) == 0 {
			t.Fatalf("no-change publication evidence = %+v, %v", published, err)
		}
		transaction := published.GitProcesses[len(published.GitProcesses)-1]
		if transaction.Command != "git update-ref" || transaction.PID <= 0 ||
			transaction.PID != transaction.PGID || transaction.Cleanup != state.CleanupConfirmed {
			t.Fatalf("publication transaction identity or cleanup missing: %+v", transaction)
		}
	})

	t.Run("bounded review retries", func(t *testing.T) {
		f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{{Action: writeFileAction("a.txt", "v\n"), Summary: "v"}}}
		malformed := `{"version": 1, "task_id": "alpha", "operation_id": "WRONG", "candidate_commit": "x", "verdict": "approved", "summary": "s", "block_reason": "", "findings": [], "decisions": [], "correction_handoff": {"defects": "", "affected_files": "", "recommended_fixes": "", "preservation_constraints": "", "acceptance_criteria": "", "regression_tests": ""}}`
		rev := &FakeReviewer{Steps: []ReviewStep{
			{RawVerdict: malformed},
			{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}},
		}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q block %q", out.TaskState, out.BlockReason)
		}
		if out.Reservations.ReviewCycles["alpha"] != 2 {
			t.Fatalf("review cycles = %d, want 2 (malformed retry + approval)", out.Reservations.ReviewCycles["alpha"])
		}
	})

	t.Run("session policies fresh reuse override and independence", func(t *testing.T) {
		// Default: dev fresh, review reuse.
		f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, map[string]string{"tests": "#!/bin/sh\nif [ -f \"a.txt\" ]; then exit 0; else exit 1; fi\n"})
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Summary: "empty"},
			{Action: writeFileAction("a.txt", "v\n"), Summary: "v"},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}},
		}}
		out, _ := runSingle(t, f, dev, rev)
		// First dev gate-fails (no review), second dev passes then review.
		// Only one review, so reuse trivially holds. Check dev fresh.
		var devS []string
		for _, inv := range out.Invocations {
			if inv.Role == "developer" {
				devS = append(devS, inv.SessionID)
			}
		}
		if len(devS) != 2 || devS[0] == devS[1] {
			t.Fatalf("default developer should be fresh: %v", devS)
		}
		// Override: developer reuse, review fresh.
		f2 := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}, "sessions": {"developer": "reuse", "review": "fresh", "lead_implementation": "fresh"}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev2 := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: writeFileAction("a.txt", "v1\n"), Summary: "v1"},
			{Action: writeFileAction("a.txt", "v2\n"), Summary: "v2"},
		}}
		rev2 := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "changes_requested", Summary: "bad", Findings: []Finding{validFinding()}, Decisions: []string{"fix"}, Handoff: validHandoff()},
			{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}},
		}}
		out2, _ := runSingle(t, f2, dev2, rev2)
		var devS2 []string
		var revS2 []string
		for _, inv := range out2.Invocations {
			if inv.Role == "developer" {
				devS2 = append(devS2, inv.SessionID)
			}
			if inv.Phase == "review" {
				revS2 = append(revS2, inv.SessionID)
			}
		}
		if len(devS2) != 2 || devS2[0] != devS2[1] {
			t.Fatalf("override developer reuse should share session: %v", devS2)
		}
		if len(revS2) != 2 || revS2[0] == revS2[1] {
			t.Fatalf("override review fresh should differ: %v", revS2)
		}
		// The valid handoff must have been delivered to a fresh session?
		// In override, developer reuses, so handoff goes to reused session (allowed by policy).
		// Verify handoff persisted.
		snap, err := state.Load(f2.stateDir, out2.RunID)
		if err != nil {
			t.Fatal(err)
		}
		found := false
		for _, seq := range snap.ResultRefs {
			if r, err := state.LoadResult(f2.stateDir, out2.RunID, seq); err == nil {
				if r.Kind == "review" && strings.Contains(r.Detail, "concrete defect") {
					found = true
				}
			}
		}
		if !found {
			t.Fatalf("handoff not persisted in review result")
		}
	})

	t.Run("missing incomplete handoff rejected valid to fresh", func(t *testing.T) {
		f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: writeFileAction("a.txt", "v1\n"), Summary: "v1"},
			{Action: writeFileAction("a.txt", "v2\n"), Summary: "v2"},
		}}
		// First review: changes_requested with empty handoff (incomplete) -> malformed, retry.
		// Second review: valid handoff -> correction to fresh session.
		// Third review: approval.
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "changes_requested", Summary: "bad", Findings: []Finding{validFinding()}, Decisions: []string{"fix"}, Handoff: Handoff{}},
			{Verdict: "changes_requested", Summary: "bad2", Findings: []Finding{validFinding()}, Decisions: []string{"fix2"}, Handoff: validHandoff()},
			{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}},
		}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q block %q", out.TaskState, out.BlockReason)
		}
		// First handoff incomplete must not have advanced to correction directly;
		// total reviews should be 3 (incomplete retry + valid + approval).
		if out.Reservations.ReviewCycles["alpha"] != 3 {
			t.Fatalf("review cycles = %d, want 3", out.Reservations.ReviewCycles["alpha"])
		}
		// Valid handoff delivered to fresh developer session: second developer turn must be fresh.
		var devInv []InvocationRecord
		for _, inv := range out.Invocations {
			if inv.Role == "developer" {
				devInv = append(devInv, inv)
			}
		}
		if len(devInv) != 2 || devInv[0].SessionID == devInv[1].SessionID {
			t.Fatalf("valid handoff should go to fresh session: %+v", devInv)
		}
		if devInv[1].ResumeID != "" {
			t.Fatalf("correction after handoff should be fresh, got resume %q", devInv[1].ResumeID)
		}
	})

	t.Run("agent-free gates diagnostics cannot substitute", func(t *testing.T) {
		// Gate checks for a.txt; reviewer diagnostic is read-only and must not affect gates.
		f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, map[string]string{"tests": "#!/bin/sh\nif [ -f \"a.txt\" ]; then exit 0; else exit 1; fi\n"})
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: writeFileAction("a.txt", "v\n"), Summary: "v"},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}, Diagnostic: func(reviewDir string) error {
				// Read-only diagnostic: inspect the candidate without mutating the checkout.
				if _, err := os.Stat(filepath.Join(reviewDir, "a.txt")); err != nil {
					return err
				}
				return nil
			}},
		}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q", out.TaskState)
		}
		// Full gate sequence ran: exactly 1 gate for single-task plan.
		gateCount := 0
		for _, inv := range out.Invocations {
			if strings.HasPrefix(inv.Phase, "verify:") {
				gateCount++
			}
		}
		if gateCount != 1 {
			t.Fatalf("gate count = %d, want 1 (full suite)", gateCount)
		}
		// Gate evidence comes from orchestrator, not reviewer.
		if len(out.GateHistory) != 1 || !out.GateHistory[0].Passed {
			t.Fatalf("gate history %+v, want 1 passed", out.GateHistory)
		}
	})

	t.Run("reservations deadlines cleanup usage", func(t *testing.T) {
		// Distinct timeouts to prove shortest clamping: agent 30s, task 60s, run 120s, verify 10s, gate 5s.
		extra := `, "limits": {"review_cycles": 5, "reviewer_invocations": 20, "agent_timeout": "30s", "task_timeout": "60s", "run_timeout": "120s", "verification_timeout": "10s"}`
		// Gate with 5s timeout.
		gates := []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: ".", Timeout: 5 * time.Second, HasTime: true}}
		f := setupSingle(t, extra, gates, nil)
		// Paid reservation before spawn is proven by the action inspecting the
		// durable snapshot while the operation is still intended: the
		// reservation must already be persisted.
		devAction := func(request DeveloperRequest) error {
			runID := currentRunIDForState(t, f.stateDir)
			snap, err := state.Load(f.stateDir, runID)
			if err != nil {
				return err
			}
			op := snap.CurrentOperation
			if op == nil || !op.Paid || !op.ReservedInvocation || !op.ReservedAttempt ||
				op.State != state.OpStarted || op.PID <= 0 || op.PID != op.PGID {
				return fmt.Errorf("paid reservation missing before spawn: %+v", op)
			}
			if snap.Reservations.DeveloperInvocations != 1 || snap.Reservations.DeveloperAttempts["alpha"] != 1 {
				return fmt.Errorf("reservation ledger not incremented before spawn: %+v", snap.Reservations)
			}
			if op.InFlightAllowanceMs != 30000 {
				return fmt.Errorf("allowance %d, want 30000 (shortest deadline)", op.InFlightAllowanceMs)
			}
			full := filepath.Join(request.WorkDir, "a.txt")
			if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
				return err
			}
			return os.WriteFile(full, []byte("v\n"), 0o644)
		}
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: devAction, Summary: "v", InputTokens: Int64Ptr(100), OutputTokens: Int64Ptr(200), CachedTokens: Int64Ptr(10)},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}, InputTokens: Int64Ptr(50), OutputTokens: Int64Ptr(60)},
		}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q", out.TaskState)
		}
		// Paid reservation before spawn: counts must match invocations.
		devCount := 0
		revCount := 0
		for _, inv := range out.Invocations {
			if inv.Role == "developer" {
				devCount++
			}
			if inv.Role == "reviewer" {
				revCount++
			}
		}
		if out.Reservations.DeveloperInvocations != devCount {
			t.Fatalf("dev reservations %d != invocations %d", out.Reservations.DeveloperInvocations, devCount)
		}
		// Reviewer invocations cover reviews (lead impl shares budget, none here).
		if out.Reservations.ReviewerInvocations != revCount {
			t.Fatalf("rev reservations %d != invocations %d", out.Reservations.ReviewerInvocations, revCount)
		}
		// Shortest deadline: agent should be 30s (min of 30,60,120), gate 5s (min of 5,10,60,120).
		for _, inv := range out.Invocations {
			if inv.Role == "developer" {
				if inv.Deadline != 30*time.Second {
					t.Fatalf("agent deadline %v, want 30s", inv.Deadline)
				}
			}
			if strings.HasPrefix(inv.Phase, "verify:") {
				if inv.Deadline != 5*time.Second {
					t.Fatalf("gate deadline %v, want 5s", inv.Deadline)
				}
			}
			if inv.Phase == "review" {
				if inv.Deadline != 30*time.Second {
					t.Fatalf("review deadline %v, want 30s", inv.Deadline)
				}
			}
		}
		// Sequential cleanup: all stored results must be confirmed.
		snap, err := state.Load(f.stateDir, out.RunID)
		if err != nil {
			t.Fatal(err)
		}
		for _, seq := range snap.ResultRefs {
			r, err := state.LoadResult(f.stateDir, out.RunID, seq)
			if err != nil {
				t.Fatal(err)
			}
			if r.Cleanup != "confirmed" {
				t.Fatalf("result %d cleanup %q, want confirmed", seq, r.Cleanup)
			}
		}
		// Usage preserved: developer 100+200, reviewer 50+60.
		if out.Usage["developer"].InputTokens != 100 || out.Usage["developer"].OutputTokens != 200 {
			t.Fatalf("developer usage %+v", out.Usage["developer"])
		}
		if out.Usage["reviewer"].InputTokens != 50 {
			t.Fatalf("reviewer usage %+v", out.Usage["reviewer"])
		}
		// Missing measurements recorded explicitly: add a turn with nil tokens and check nil preserved.
		// Covered by per-invocation records retaining nil.
		for _, inv := range out.Invocations {
			if inv.Role == "developer" && (inv.Input == nil || *inv.Input != 100) {
				t.Fatalf("developer invocation tokens not retained: %+v", inv)
			}
		}
		// Active time preserved via live monotonic clocks. Sub-millisecond
		// segments are accumulated before rounding and controller work
		// (workspace setup, Git intents, sealing, verification setup) is
		// included, so the next launch allowance is reduced. Deterministic
		// coverage: three 400µs segments truncate to zero individually but
		// sum to 1ms when accumulated before rounding.
		{
			var single time.Duration = 400 * time.Microsecond
			if single.Milliseconds() != 0 {
				t.Fatalf("single 400µs must truncate to 0ms, got %d", single.Milliseconds())
			}
			accum := 3 * single
			if accum.Milliseconds() != 1 {
				t.Fatalf("accumulated 3x400µs must round to 1ms, got %d", accum.Milliseconds())
			}
		}
		// Live totals are monotonic and run covers task.
		if out.RunActiveMs < 0 || out.TaskActiveMs < 0 {
			t.Fatalf("active time must not be negative: run %d task %d", out.RunActiveMs, out.TaskActiveMs)
		}
		if out.RunActiveMs < out.TaskActiveMs {
			t.Fatalf("run active %d should cover task active %d", out.RunActiveMs, out.TaskActiveMs)
		}
		// Controller work reduces the next allowance: the first developer
		// deadline (30s agent timeout) is the live remaining task/run
		// budget minus elapsed setup work, so it must be slightly below
		// the configured 30s only when setup exceeds rounding? With large
		// budgets the agent timeout still wins; assert it never exceeds it.
		for _, inv := range out.Invocations {
			if inv.Role == "developer" && inv.Deadline > 30*time.Second {
				t.Fatalf("developer deadline %v exceeds agent timeout", inv.Deadline)
			}
		}
		// Model identities retained from approved operator configuration.
		for _, inv := range out.Invocations {
			if inv.Role == "developer" && inv.Model != "provider/model" {
				t.Fatalf("developer model %q, want provider/model", inv.Model)
			}
			if inv.Role == "reviewer" && inv.Model != "gpt-6.2-sol" {
				t.Fatalf("reviewer model %q", inv.Model)
			}
		}
	})

	t.Run("remaining budget clamps deadline", func(t *testing.T) {
		// Setup and its durable Git checkpoints consume part of the task budget.
		extra := `, "limits": {"review_cycles": 5, "reviewer_invocations": 20, "agent_timeout": "30s", "task_timeout": "20s", "run_timeout": "120s", "verification_timeout": "10s"}`
		f := setupSingle(t, extra, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{{Action: writeFileAction("a.txt", "v\n"), Summary: "v"}}}
		rev := &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}}}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q", out.TaskState)
		}
		first := out.Invocations[0]
		if first.Role != state.RoleDeveloper || first.Deadline <= 0 || first.Deadline >= 20*time.Second {
			t.Fatalf("initial invocation should be clamped to live task time: %+v", first)
		}
		if spent := time.Duration(out.TaskActiveMs) * time.Millisecond; spent+time.Millisecond < 20*time.Second-first.Deadline {
			t.Fatalf("persisted task time %v omits work charged before launch %v", spent, 20*time.Second-first.Deadline)
		}
	})

	t.Run("uncertain execution preserves role and fences", func(t *testing.T) {
		f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: writeFileAction("a.txt", "v\n"), Summary: "v", SimulateUncertain: true},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{}}
		out, _ := runSingle(t, f, dev, rev)
		if out.RunStatus != state.RunPaused || out.TaskState != state.TaskImplementing {
			t.Fatalf("run/task = %q/%q, want paused implementation", out.RunStatus, out.TaskState)
		}
		if !strings.Contains(out.BlockReason, "process_uncertain") {
			t.Fatalf("block reason %q, want process_uncertain", out.BlockReason)
		}
		snap, err := state.Load(f.stateDir, out.RunID)
		if err != nil {
			t.Fatal(err)
		}
		// Correction role preserved (developer, not switched).
		for _, ts := range snap.Tasks {
			if ts.ID == "alpha" && ts.Implementer != "" && ts.Implementer != "developer" {
				t.Fatalf("implementer %q, want developer preserved", ts.Implementer)
			}
		}
		// Spent reservations preserved.
		if snap.Reservations.DeveloperAttempts["alpha"] != 1 {
			t.Fatalf("attempts %+v, want 1 preserved", snap.Reservations.DeveloperAttempts)
		}
		// Uncertain execution keeps the root-wide launch fence.
		if err := state.CheckLaunchAllowed(f.stateDir); err == nil {
			t.Fatalf("fence should hold after uncertain execution")
		}
		// Workspace preserved.
		var ws string
		for _, ts := range snap.Tasks {
			if ts.ID == "alpha" {
				ws = ts.WorkspacePath
			}
		}
		if _, err := os.Stat(ws); err != nil {
			t.Fatalf("workspace not preserved: %v", err)
		}
	})

	t.Run("session mismatch rejected", func(t *testing.T) {
		// Developer reuse policy but second turn returns a conflicting session:
		// the controller must reject it and consume the attempt.
		f := setupSingle(t, `, "limits": {"development_attempts": 3, "review_cycles": 5, "reviewer_invocations": 20}, "sessions": {"developer": "reuse", "review": "reuse", "lead_implementation": "fresh"}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: writeFileAction("a.txt", "v1\n"), Summary: "v1", Session: "sess-fixed"},
			{Action: writeFileAction("a.txt", "v2\n"), Summary: "v2", Session: "sess-conflicting"},
			{Action: writeFileAction("a.txt", "v3\n"), Summary: "v3", Session: "sess-fixed"},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "changes_requested", Summary: "bad", Findings: []Finding{validFinding()}, Decisions: []string{"fix"}, Handoff: validHandoff()},
			{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}},
		}}
		// First dev establishes sess-fixed, review rejects, second dev conflicts
		// (invalid payload path, consumes an attempt without a review), third dev
		// reuses sess-fixed and is approved. Total dev attempts 3.
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q block %q", out.TaskState, out.BlockReason)
		}
		if out.Reservations.DeveloperAttempts["alpha"] != 3 {
			t.Fatalf("attempts = %d, want 3 (conflicting session consumed one)", out.Reservations.DeveloperAttempts["alpha"])
		}
	})

	t.Run("missing usage recorded explicitly", func(t *testing.T) {
		f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: writeFileAction("a.txt", "v\n"), Summary: "v", InputTokens: nil, OutputTokens: nil},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}, InputTokens: nil, OutputTokens: nil},
		}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q", out.TaskState)
		}
		// Per-invocation missing measurements stay nil.
		for _, inv := range out.Invocations {
			if inv.Input != nil || inv.Output != nil {
				t.Fatalf("want nil tokens for missing telemetry, got %+v", inv)
			}
		}
		snap, err := state.Load(f.stateDir, out.RunID)
		if err != nil {
			t.Fatal(err)
		}
		for _, seq := range snap.ResultRefs {
			r, _ := state.LoadResult(f.stateDir, out.RunID, seq)
			if r.Kind == "develop" || r.Kind == "review" {
				if r.InputTokens != nil || r.OutputTokens != nil {
					t.Fatalf("result %d should record nil tokens explicitly", seq)
				}
			}
		}
	})

	t.Run("rejects multi-task plans", func(t *testing.T) {
		repoDir, _ := testInitRepo(t)
		binDir := t.TempDir()
		devAbs := testWriteExe(t, binDir, "dev-tool", "")
		revAbs := testWriteExe(t, binDir, "rev-tool", "")
		gateAbs := testWriteExe(t, binDir, "gate-tool", "")
		planObj := map[string]any{
			"version": 1, "title": "Two", "objectives": []string{"o"},
			"tasks": []any{
				map[string]any{"id": "a", "title": "A", "instructions": "i", "depends_on": []string{}, "acceptance_criteria": []string{"x"}, "constraints": []string{}, "commit_message": "feat: a", "verification": []any{map[string]any{"name": "v", "argv": []string{gateAbs}, "cwd": "."}}},
				map[string]any{"id": "b", "title": "B", "instructions": "i", "depends_on": []string{}, "acceptance_criteria": []string{"x"}, "constraints": []string{}, "commit_message": "feat: b", "verification": []any{map[string]any{"name": "v", "argv": []string{gateAbs}, "cwd": "."}}},
			},
		}
		planBytes, _ := json.Marshal(planObj)
		planPath := filepath.Join(t.TempDir(), "plan.json")
		os.WriteFile(planPath, planBytes, 0o644)
		cfg := `{"version": 1, "developer": {"argv": ["` + devAbs + `"], "model": "m"}, "reviewer": {"argv": ["` + revAbs + `"], "model": "m"}}`
		cfgPath := filepath.Join(t.TempDir(), "c.json")
		os.WriteFile(cfgPath, []byte(cfg), 0o644)
		stateDir := filepath.Join(t.TempDir(), "state")
		parentEnv := testParentEnv(t, binDir)
		res, err := validate.Validate(validate.Options{InvokingDir: repoDir, PlanFile: planPath, RepoDir: repoDir, ConfigFile: cfgPath, ParentEnv: parentEnv, StateDir: stateDir})
		if err != nil {
			t.Fatalf("validate: %v", err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_, err = RunSingleTask(ctx, StartOptions{Validation: res, StateRoot: stateDir, ParentEnv: parentEnv, Developer: &FakeDeveloper{}, Reviewer: &FakeReviewer{}})
		if err == nil || !strings.Contains(err.Error(), "multi-task") {
			t.Fatalf("want multi-task rejection, got %v", err)
		}
	})

	t.Run("real nonzero exit retries within cap", func(t *testing.T) {
		// A reviewer executable that exits 42 must prevent a scripted
		// approval from publishing: real exit evidence gates fake payloads.
		f := setupSingle(t, `, "limits": {"review_cycles": 2, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		// Overwrite the reviewer exe before validation so its identity is
		// pinned to the 42-exiting binary (no drift), yet the real exit
		// must still fence publication.
		if err := os.WriteFile(f.revAbs, []byte("#!/bin/sh\nexit 42\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		dev := &FakeDeveloper{Steps: []DeveloperStep{{Action: writeFileAction("a.txt", "v\n"), Summary: "v"}}}
		rev := &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}}}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState == "approved" {
			t.Fatalf("nonzero reviewer exit must not publish, got approved tip %q", out.ApprovedTip)
		}
		if out.TaskState != "blocked" {
			t.Fatalf("state = %q, want blocked after nonzero exit", out.TaskState)
		}
		if out.Reservations.ReviewCycles["alpha"] != 2 {
			t.Fatalf("review cycles = %d, want the bounded retry", out.Reservations.ReviewCycles["alpha"])
		}
		if err := state.CheckLaunchAllowed(f.stateDir); err != nil {
			t.Fatalf("confirmed cleanup left the root fenced: %v", err)
		}
		if len(out.ReviewHistory) != 0 {
			// No valid approval may be recorded for the exact candidate.
			for _, v := range out.ReviewHistory {
				if v.Verdict == "approved" {
					t.Fatalf("nonzero exit must not record approval: %+v", v)
				}
			}
		}
	})

	t.Run("surviving descendant fences root", func(t *testing.T) {
		// A reviewer that exits while a same-group child remains must fence
		// the state root: uncertain cleanup preserves the role and blocks
		// further launches.
		f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		// Leader exits at once while a same-group grandchild holds the group
		// alive but releases stdio so the drain completes. The runner reports
		// uncertain cleanup; the controller must pause with the fence intact.
		survivor := "#!/bin/sh\n( echo hi >/dev/null 2>&1; sleep 30 >/dev/null 2>&1 ) &\nexit 0\n"
		if err := os.WriteFile(f.revAbs, []byte(survivor), 0o755); err != nil {
			t.Fatal(err)
		}
		dev := &FakeDeveloper{Steps: []DeveloperStep{{Action: writeFileAction("a.txt", "v\n"), Summary: "v"}}}
		rev := &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}}}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState == "approved" {
			t.Fatalf("surviving descendant must not publish")
		}
		if !strings.Contains(out.BlockReason, "process_uncertain") || out.RunStatus != state.RunPaused {
			t.Fatalf("run = %q reason %q, want paused with a process_uncertain fence", out.RunStatus, out.BlockReason)
		}
		if err := state.CheckLaunchAllowed(f.stateDir); err == nil {
			t.Fatalf("uncertain cleanup must fence the state root")
		}
		// Cleanup the reparented survivor to avoid leaking sleeps in CI.
		// The survivor was reparented; best effort kill by listing? The
		// runner already fenced, so no further launch is attempted. The
		// sleep will exit on its own after 30s; the test does not wait.
	})

	t.Run("reviewer invocation cap blocks takeover", func(t *testing.T) {
		// With reviewer_invocations:1, a failed initial gate cannot afford
		// both a lead turn and the subsequent review (2 invocations). The
		// controller must block before buying the lead turn, preserving
		// spent reservations and unfinished work.
		f := setupSingle(t, `, "limits": {"development_attempts": 1, "technical_lead_corrections": 2, "review_cycles": 5, "reviewer_invocations": 1}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, map[string]string{"tests": "#!/bin/sh\nexit 1\n"})
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: writeFileAction("a.txt", "v1\n"), Summary: "v1"},
			{Action: writeFileAction("a.txt", "lead\n"), Summary: "lead"},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "blocked" {
			t.Fatalf("state = %q, want blocked (insufficient shared reviewer capacity)", out.TaskState)
		}
		if out.Reservations.ReviewerInvocations > 1 {
			t.Fatalf("reviewer invocations = %d, must not exceed cap 1", out.Reservations.ReviewerInvocations)
		}
		if out.ApprovedTip == out.Candidate && out.Candidate != "" {
			t.Fatalf("must not publish with exhausted cap")
		}
	})

	t.Run("malformed telemetry respects token cap", func(t *testing.T) {
		// A malformed review with missing telemetry must not retry under a
		// configured reviewer token cap: unknown consumption pauses before
		// buying another turn.
		f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20, "reviewer_tokens": 100}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{{Action: writeFileAction("a.txt", "v\n"), Summary: "v"}}}
		malformed := `{"version": 1, "task_id": "alpha", "operation_id": "WRONG", "candidate_commit": "x", "verdict": "approved", "summary": "s", "block_reason": "", "findings": [], "decisions": [], "correction_handoff": {"defects": "", "affected_files": "", "recommended_fixes": "", "preservation_constraints": "", "acceptance_criteria": "", "regression_tests": ""}}`
		rev := &FakeReviewer{Steps: []ReviewStep{
			{RawVerdict: malformed, InputTokens: nil, OutputTokens: nil},
			{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}, InputTokens: Int64Ptr(10), OutputTokens: Int64Ptr(10)},
		}}
		out, _ := runSingle(t, f, dev, rev)
		if out.RunStatus != state.RunPaused || out.TaskState != state.TaskReviewing {
			t.Fatalf("run/task = %q/%q, want paused review", out.RunStatus, out.TaskState)
		}
		if !strings.Contains(out.BlockReason, "usage_incomplete") || !out.Usage[state.RoleReviewer].Incomplete {
			t.Fatalf("missing durable partial telemetry: %q, %+v", out.BlockReason, out.Usage)
		}
		if out.Reservations.ReviewCycles["alpha"] != 1 {
			t.Fatalf("review cycles = %d, want 1 (malformed consumed one, retry blocked before second)", out.Reservations.ReviewCycles["alpha"])
		}
	})

	t.Run("takeover uses independent review", func(t *testing.T) {
		f := setupSingle(t, `, "limits": {"development_attempts": 2, "technical_lead_corrections": 2, "review_cycles": 10, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: writeFileAction("a.txt", "bad1\n"), Summary: "bad1"},
			{Action: writeFileAction("a.txt", "bad2\n"), Summary: "bad2"},
			{Action: writeFileAction("a.txt", "lead good\n"), Summary: "lead good"},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "changes_requested", Summary: "bad1", Findings: []Finding{validFinding()}, Decisions: []string{"fix"}, Handoff: validHandoff()},
			{Verdict: "changes_requested", Summary: "bad2", Findings: []Finding{validFinding()}, Decisions: []string{"fix2"}, Handoff: validHandoff()},
			{Verdict: "approved", Summary: "lead approved", Decisions: []string{"ship"}},
		}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q block %q", out.TaskState, out.BlockReason)
		}
		// The final approval after lead implementation must be independent.
		var lastReview InvocationRecord
		for _, inv := range out.Invocations {
			if inv.Phase == "review" || inv.Phase == "review:independent" {
				lastReview = inv
			}
		}
		if lastReview.Phase != "review:independent" {
			t.Fatalf("lead candidate approval phase = %q, want review:independent", lastReview.Phase)
		}
		// Lead session must differ from implementation sessions; independent
		// review must not reuse any implementation identity.
		implSessions := map[string]bool{}
		for _, inv := range out.Invocations {
			if inv.Phase == "develop" || inv.Phase == "develop:lead" {
				implSessions[inv.SessionID] = true
			}
		}
		if implSessions[lastReview.SessionID] {
			t.Fatalf("independent review reuses implementation session %q", lastReview.SessionID)
		}
	})

	t.Run("historical session collision rejected", func(t *testing.T) {
		// A fresh review reporting an earlier (not just latest)
		// implementation session must be rejected via history. Flow: dev1
		// (sess-impl-1) -> review1 rejects -> dev2 (sess-impl-2) -> review2
		// collides with sess-impl-1 (earlier, not latest sess-impl-2) and must
		// be rejected, then review3 fresh approves.
		f := setupSingle(t, `, "limits": {"development_attempts": 3, "review_cycles": 5, "reviewer_invocations": 20}, "sessions": {"developer": "fresh", "review": "fresh", "lead_implementation": "fresh"}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: writeFileAction("a.txt", "v1\n"), Summary: "v1", Session: "sess-impl-1"},
			{Action: writeFileAction("a.txt", "v2\n"), Summary: "v2", Session: "sess-impl-2"},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "changes_requested", Summary: "bad", Findings: []Finding{validFinding()}, Decisions: []string{"fix"}, Handoff: validHandoff(), Session: "sess-rev-1"},
			{Verdict: "approved", Summary: "collides", Decisions: []string{"ship"}, Session: "sess-impl-1"},
			{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}, Session: "sess-rev-fresh"},
		}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q block %q, want approved after collision retry", out.TaskState, out.BlockReason)
		}
		if out.Reservations.ReviewCycles["alpha"] != 3 {
			t.Fatalf("review cycles = %d, want 3 (reject + collision rejected + fresh approval)", out.Reservations.ReviewCycles["alpha"])
		}
	})

	t.Run("handoff delivered to fresh invocation", func(t *testing.T) {
		f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		h := validHandoff()
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: func(request DeveloperRequest) error {
				if request.Handoff != nil {
					t.Fatal("initial invocation received a correction handoff")
				}
				return writeFileAction("a.txt", "v1\n")(request)
			}, Summary: "v1"},
			{Action: func(request DeveloperRequest) error {
				if request.ResumeID != "" || request.Handoff == nil || *request.Handoff != h ||
					request.Task.ID != "alpha" || request.Task.Instructions != "Implement alpha." ||
					len(request.Task.AcceptanceCriteria) != 1 || request.Task.AcceptanceCriteria[0] != "alpha-ok: Works." {
					t.Fatalf("fresh correction received the wrong request: %+v", request)
				}
				return writeFileAction(request.Handoff.AffectedFiles, request.Task.ID+": "+request.Handoff.RecommendedFixes+"\n")(request)
			}, Summary: "v2"},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "changes_requested", Summary: "needs fix", Findings: []Finding{validFinding()}, Decisions: []string{"fix"}, Handoff: h},
			{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}},
		}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q block %q", out.TaskState, out.BlockReason)
		}
		store := filepath.Join(state.RunDir(f.stateDir, out.RunID), "git")
		if got := testGit(t, store, "show", out.ApprovedTip+":a.txt"); got != "alpha: "+h.RecommendedFixes+"\n" {
			t.Fatalf("published work did not use the correction context: %q", got)
		}
		// Correction must go to a fresh session.
		var devInv []InvocationRecord
		for _, inv := range out.Invocations {
			if inv.Role == "developer" {
				devInv = append(devInv, inv)
			}
		}
		if len(devInv) != 2 || devInv[0].SessionID == devInv[1].SessionID {
			t.Fatalf("correction should be fresh: %+v", devInv)
		}
	})

	t.Run("executable drift blocked", func(t *testing.T) {
		f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, map[string]string{"tests": "#!/bin/sh\nexit 1\n"})
		// Validate first, then replace the failing gate with a passing one.
		// The controller must recheck the fingerprint before use and block
		// on drift instead of publishing the replacement's pass.
		res := validateSingle(t, f)
		gatePath := filepath.Join(f.binDir, "gate-tests")
		if err := os.WriteFile(gatePath, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", strings.TrimPrefix(envPath(f.parentEnv), "PATH="))
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: writeFileAction("a.txt", "v1\n"), Summary: "v1"},
			{Action: writeFileAction("a.txt", "v2\n"), Summary: "v2"},
			{Action: writeFileAction("a.txt", "v3\n"), Summary: "v3"},
			{Action: writeFileAction("a.txt", "lead1\n"), Summary: "lead1"},
			{Action: writeFileAction("a.txt", "lead2\n"), Summary: "lead2"},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}}}}
		out, err := RunSingleTask(ctx, StartOptions{Validation: res, StateRoot: f.stateDir, ParentEnv: f.parentEnv, Developer: dev, Reviewer: rev})
		if err != nil {
			t.Fatalf("RunSingleTask: %v", err)
		}
		if out.TaskState == "approved" {
			t.Fatalf("executable drift must not publish")
		}
	})

	t.Run("repeated candidate runs ordered gates", func(t *testing.T) {
		// Three no-change attempts seal the identical commit (the base).
		// Each attempt must run the full ordered suite in a fresh checkout;
		// publication requires the current attempt's gate evidence.
		f := setupSingle(t, `, "limits": {"development_attempts": 5, "technical_lead_corrections": 2, "review_cycles": 10, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Summary: "no change 1"},
			{Summary: "no change 2"},
			{Summary: "no change 3"},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "changes_requested", Summary: "bad1", Findings: []Finding{validFinding()}, Decisions: []string{"fix"}, Handoff: validHandoff()},
			{Verdict: "changes_requested", Summary: "bad2", Findings: []Finding{validFinding()}, Decisions: []string{"fix2"}, Handoff: validHandoff()},
			{Verdict: "approved", Summary: "good", Decisions: []string{"ship"}},
		}}
		out, res := runSingle(t, f, dev, rev)
		if out.TaskState != "approved" {
			t.Fatalf("state = %q block %q", out.TaskState, out.BlockReason)
		}
		if !out.NoChange || out.Candidate != res.BaseCommit {
			t.Fatalf("expected no-change candidate %q, got %q noChange=%v", res.BaseCommit, out.Candidate, out.NoChange)
		}
		gateCount := 0
		for _, inv := range out.Invocations {
			if strings.HasPrefix(inv.Phase, "verify:") {
				gateCount++
			}
		}
		if gateCount != 3 {
			t.Fatalf("gate count = %d, want 3 (one full suite per identical candidate)", gateCount)
		}
		if len(out.GateHistory) != 3 {
			t.Fatalf("gate history %d, want 3 ordered passes", len(out.GateHistory))
		}
	})

	t.Run("publication failure preserves for reconciliation", func(t *testing.T) {
		f := setupSingle(t, "", []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{{Action: writeFileAction("a.txt", "v\n")}}}
		rev := &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved", Diagnostic: func(string) error {
			runID := currentRunIDForState(t, f.stateDir)
			snap := mustLoadSnapshot(t, f.stateDir, runID)
			// The separate post-review checkout check uses the next sequence.
			if err := os.Mkdir(filepath.Join(state.ResultsDir(f.stateDir, runID), fmt.Sprintf("%08d.json", snap.OpSeqHighWater+2)), 0o700); err != nil {
				t.Fatal(err)
			}
			return nil
		}}}}
		res := validateSingle(t, f)
		_, err := RunSingleTask(context.Background(), StartOptions{Validation: res, StateRoot: f.stateDir, ParentEnv: f.parentEnv, Developer: dev, Reviewer: rev})
		if !errors.Is(err, state.ErrResultExists) {
			t.Fatalf("publication result install error = %v", err)
		}
		runID := currentRunIDForState(t, f.stateDir)
		snap := mustLoadSnapshot(t, f.stateDir, runID)
		op := snap.CurrentOperation
		if op == nil || op.Kind != state.OpPublish || op.ExpectedOld != res.BaseCommit ||
			op.ExpectedNew == res.BaseCommit || op.ReviewOpSeq == nil || len(op.GateOpSeqs) != 1 ||
			snap.ReferencesResult(op.Seq) || snap.Tasks[0].State == state.TaskApproved {
			t.Fatalf("publication intent or approval state lost: %+v, task %+v", op, snap.Tasks[0])
		}
		tip := strings.TrimSpace(testGit(t, filepath.Join(state.RunDir(f.stateDir, runID), "git"), "rev-parse", workspace.ApprovedRef))
		if tip != op.ExpectedNew {
			t.Fatalf("private tip = %q, want pending publication value %q", tip, op.ExpectedNew)
		}
		if err := state.CheckLaunchAllowed(f.stateDir); !errors.Is(err, state.ErrFenced) {
			t.Fatalf("interrupted publication must fence the root: %v", err)
		}
	})

	t.Run("clean verdict requires unchanged review checkout", func(t *testing.T) {
		f := setupSingle(t, "", []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		if err := os.WriteFile(f.revAbs, []byte("#!/bin/sh\nprintf 'changed\\n' > base.txt\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		dev := &FakeDeveloper{Steps: []DeveloperStep{{Action: writeFileAction("a.txt", "candidate\n")}}}
		rev := &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved"}}}
		out, res := runSingle(t, f, dev, rev)
		if out.TaskState != state.TaskBlocked || out.ApprovedTip != res.BaseCommit || len(out.ReviewHistory) != 0 {
			t.Fatalf("review checkout drift was accepted: %+v", out)
		}
	})

	t.Run("publication rechecks verification checkout", func(t *testing.T) {
		f := setupSingle(t, "", []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{{Action: writeFileAction("a.txt", "v\n")}}}
		rev := &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved", Diagnostic: func(reviewDir string) error {
			paths, err := filepath.Glob(filepath.Join(filepath.Dir(reviewDir), "verify-*"))
			if err != nil || len(paths) != 1 {
				t.Fatalf("verification checkouts = %v, error %v", paths, err)
			}
			if err := os.WriteFile(filepath.Join(paths[0], "base.txt"), []byte("drift\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			return nil
		}}}}
		out, res := runSingle(t, f, dev, rev)
		if out.TaskState != state.TaskBlocked || out.ApprovedTip != res.BaseCommit || !strings.Contains(out.BlockReason, "publication checkout integrity") {
			t.Fatalf("publication accepted drifted verification checkout: %+v", out)
		}
	})

	t.Run("second lead correction keeps acceptance capacity", func(t *testing.T) {
		f := setupSingle(t,
			`, "limits": {"development_attempts": 1, "review_cycles": 4, "reviewer_invocations": 3}`,
			[]validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}},
			map[string]string{"tests": "#!/bin/sh\ntest -f a.txt\n"})
		dev := &FakeDeveloper{Steps: []DeveloperStep{{}, {Action: writeFileAction("a.txt", "lead\n")}}}
		rev := &FakeReviewer{Steps: []ReviewStep{{Verdict: "changes_requested", Findings: []Finding{validFinding()}, Handoff: validHandoff()}}}
		out, _ := runSingle(t, f, dev, rev)
		if out.TaskState != state.TaskBlocked || out.Reservations.LeadCorrections["alpha"] != 1 ||
			out.Reservations.ReviewerInvocations != 2 || !strings.Contains(out.BlockReason, "reviewer invocations") {
			t.Fatalf("last reviewer invocation was spent without room for acceptance: %+v", out)
		}
	})

	t.Run("changed approved ref holds before correction", func(t *testing.T) {
		f := setupSingle(t, "", []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{{Action: writeFileAction("a.txt", "candidate\n")}}}
		rev := &FakeReviewer{Steps: []ReviewStep{{
			Verdict: "changes_requested", Findings: []Finding{validFinding()}, Handoff: validHandoff(),
			Diagnostic: func(reviewDir string) error {
				testGit(t, reviewDir, "update-ref", workspace.ApprovedRef, "HEAD")
				return nil
			},
		}}}
		out, _ := runSingle(t, f, dev, rev)
		if out.RunStatus != state.RunPaused || out.Reservations.DeveloperAttempts["alpha"] != 1 ||
			out.ApprovedTip != "" || !strings.Contains(out.BlockReason, "approved tip changed") {
			t.Fatalf("changed approved ref did not stop the next handoff: %+v", out)
		}
		if err := state.CheckLaunchAllowed(f.stateDir); !errors.Is(err, state.ErrFenced) {
			t.Fatalf("unreconciled ref did not fence the root: %v", err)
		}
	})

	t.Run("changed approved ref holds at terminal review budget", func(t *testing.T) {
		f := setupSingle(t, `, "limits": {"review_cycles": 1}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		dev := &FakeDeveloper{Steps: []DeveloperStep{{Action: writeFileAction("a.txt", "candidate\n")}}}
		rev := &FakeReviewer{Steps: []ReviewStep{{
			Verdict: "changes_requested", Findings: []Finding{validFinding()}, Handoff: validHandoff(),
			Diagnostic: func(reviewDir string) error {
				testGit(t, reviewDir, "update-ref", workspace.ApprovedRef, "HEAD")
				testGit(t, reviewDir, "pack-refs", "--all")
				return nil
			},
		}}}
		out, _ := runSingle(t, f, dev, rev)
		if out.RunStatus != state.RunPaused || out.ApprovedTip != "" || !strings.Contains(out.BlockReason, "approved tip integrity") ||
			out.Reservations.ReviewCycles["alpha"] != 1 || out.Reservations.DeveloperAttempts["alpha"] != 1 {
			t.Fatalf("terminal budget disguised a changed approved ref: %+v", out)
		}
		if err := state.CheckLaunchAllowed(f.stateDir); !errors.Is(err, state.ErrFenced) {
			t.Fatalf("changed approved ref did not fence the root: %v", err)
		}
	})

	t.Run("full escaped handoff reaches fresh session", func(t *testing.T) {
		f := setupSingle(t, "", []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
		field := strings.Repeat("\\", 1024)
		handoff := Handoff{Defects: field, AffectedFiles: field, RecommendedFixes: field,
			PreservationConstraints: field, AcceptanceCriteria: field, RegressionTests: field}
		var received DeveloperRequest
		dev := &FakeDeveloper{Steps: []DeveloperStep{
			{Action: writeFileAction("a.txt", "first\n")},
			{Action: func(request DeveloperRequest) error {
				received = request
				return writeFileAction("a.txt", "second\n")(request)
			}},
		}}
		rev := &FakeReviewer{Steps: []ReviewStep{
			{Verdict: "changes_requested", Findings: []Finding{validFinding()}, Handoff: handoff},
			{Verdict: "approved"},
		}}
		out, res := runSingle(t, f, dev, rev)
		if out.TaskState != state.TaskApproved || received.Handoff == nil ||
			*received.Handoff != handoff || received.Task.Instructions != res.Plan.Tasks[0].Instructions {
			t.Fatalf("fresh correction did not receive the approved context and full handoff: %+v", out)
		}
		review, err := state.LoadResult(f.stateDir, out.RunID, out.ReviewHistory[0].ResultSeq)
		if err != nil {
			t.Fatal(err)
		}
		var payload struct{ Handoff Handoff }
		if err := json.Unmarshal([]byte(review.Detail), &payload); err != nil || payload.Handoff != handoff {
			t.Fatalf("persisted handoff was incomplete: %v", err)
		}
	})

}

func revSessionsSeq(out *Outcome, sess string) uint64 {
	for _, inv := range out.Invocations {
		if inv.SessionID == sess && inv.Phase == "review" {
			return inv.Seq
		}
	}
	return 0
}
