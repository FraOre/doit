package controller

import (
	"errors"
	"strings"
	"testing"

	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/workspace"
)

func saveRecoveryFixture(t *testing.T, w *state.Writer, snap state.Snapshot) {
	t.Helper()
	snap.Revision++
	if err := w.Save(snap); err != nil {
		t.Fatal(err)
	}
}

func TestReconcilePlanConcurrentOperations(t *testing.T) {
	f, res, _, _ := planFixture(t, []planTestTask{{id: "alpha"}, {id: "beta"}, {id: "gamma"}}, 3, nil)
	w, err := state.CreateRunFromValidation(f.stateDir, res)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if _, err := workspace.InitStore(t.Context(), res, state.RunDir(res.StateRoot, w.RunID()), f.parentEnv); err != nil {
		t.Fatal(err)
	}
	snap := w.Snapshot()
	snap.RunStatus, snap.ApprovedTip, snap.RunActiveMs = state.RunRunning, f.head, 3000
	snap.Tasks = []state.TaskState{
		{ID: "alpha", State: state.TaskImplementing, ActiveMs: 1750},
		{ID: "beta", State: state.TaskImplementing, ActiveMs: 1000},
		{ID: "gamma", State: state.TaskImplementing, ActiveMs: 800},
	}
	saveRecoveryFixture(t, w, snap)
	for i, entry := range []struct {
		id                       string
		allowance, runAt, taskAt int64
	}{
		{"alpha", 4000, 1000, 500},
		{"beta", 5000, 1200, 200},
		{"gamma", 9000, 2000, 200},
	} {
		snap = w.Snapshot()
		op := state.PaidIntent(uint64(i+1), state.OpDevelop, entry.id, state.RoleDeveloper, entry.allowance)
		op.RunActiveAtIntentMs, op.TaskActiveAtIntentMs, op.TaskParent = entry.runAt, entry.taskAt, f.head
		snap.Operations = append(snap.Operations, op)
		snap.Reservations.DeveloperAttempts[entry.id]++
		snap.Reservations.DeveloperInvocations++
		saveRecoveryFixture(t, w, snap)
		snap = w.Snapshot()
		op = snap.Operations[i]
		op.State, op.PID, op.PGID = state.OpStarted, 1000+i, 1000+i
		saveRecoveryFixture(t, w, snap)
	}
	runID := w.RunID()
	if err := w.StoreResult(state.Result{
		Version: state.SnapshotVersion, Seq: 2, RunID: runID, Kind: state.OpDevelop, TaskID: "beta",
		TaskParent: f.head, PID: 1001, PGID: 1001, SessionID: "beta-session", DurationMs: 700,
		Passed: true, Cleanup: state.CleanupConfirmed, InputTokens: Int64Ptr(7),
		OutputTokens: Int64Ptr(3), CachedTokens: Int64Ptr(0),
	}); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 2; i++ {
		got, err := ReconcilePlan(f.stateDir, runID)
		if err != nil {
			t.Fatal(err)
		}
		if got.RunStatus != state.RunPaused || got.UncertainBudgetMs != 8000 || got.RecoveryAccountedSeq != 3 ||
			got.Tasks[0].UncertainBudgetMs != 2750 || got.Tasks[1].UncertainBudgetMs != 0 || got.Tasks[2].UncertainBudgetMs != 8400 {
			t.Fatalf("recovery debit or state differs on pass %d: %+v", i, got)
		}
		if len(got.Operations) != 2 || got.Operations[0].Seq != 1 || got.Operations[1].Seq != 3 ||
			!got.ReferencesResult(2) || got.Tasks[1].Attempt != "a2" || got.Reservations.DeveloperInvocations != 3 {
			t.Fatalf("recovery lost operation evidence: %+v", got)
		}
		usage := got.Usage[state.RoleDeveloper]
		if usage.InputTokens != 7 || usage.OutputTokens != 3 || !usage.Incomplete {
			t.Fatalf("recovered usage: %+v", usage)
		}
		if err := state.CheckLaunchAllowed(f.stateDir); !errors.Is(err, state.ErrFenced) {
			t.Fatalf("unproven live operations did not fence the root: %v", err)
		}
	}
}

func TestReconcilePlanPublication(t *testing.T) {
	for _, step := range []struct {
		name, tip        string
		result, approved bool
	}{
		{"old ref without receipt", "old", false, false},
		{"new ref without receipt", "new", false, false},
		{"new ref with receipt", "new", true, true},
		{"foreign ref with receipt", "foreign", true, false},
	} {
		t.Run(step.name, func(t *testing.T) {
			f, res, _, _ := planFixture(t, []planTestTask{{id: "alpha"}}, 1, nil)
			w, err := state.CreateRunFromValidation(f.stateDir, res)
			if err != nil {
				t.Fatal(err)
			}
			defer w.Close()
			runDir := state.RunDir(res.StateRoot, w.RunID())
			store, err := workspace.InitStore(t.Context(), res, runDir, f.parentEnv)
			if err != nil {
				t.Fatal(err)
			}
			path, err := store.PrepareDevAt(t.Context(), "alpha", "", f.head, f.parentEnv)
			if err != nil {
				t.Fatal(err)
			}
			if err := writeFileAction("approved.txt", "approved\n")(DeveloperRequest{WorkDir: path}); err != nil {
				t.Fatal(err)
			}
			candidate, _, err := store.SealAt(t.Context(), "alpha", "", f.head, "a1", "feat: alpha", f.parentEnv)
			if err != nil {
				t.Fatal(err)
			}
			snap := w.Snapshot()
			snap.RunStatus, snap.ApprovedTip = state.RunRunning, f.head
			snap.Tasks = []state.TaskState{{
				ID: "alpha", State: state.TaskReviewing, Candidate: candidate, TaskParent: f.head,
				Attempt: "a1", Implementer: "developer", GateOpSeqs: []uint64{1}, ReviewOpSeq: 2,
			}}
			saveRecoveryFixture(t, w, snap)
			addProof := func(op *state.Operation, phase string) {
				t.Helper()
				op.TaskID, op.TaskParent, op.Candidate, op.Attempt = "alpha", f.head, candidate, "a1"
				snap := w.Snapshot()
				snap.CurrentOperation = op
				if op.Paid {
					snap.Reservations.ReviewerInvocations++
					snap.Reservations.ReviewCycles["alpha"]++
				}
				saveRecoveryFixture(t, w, snap)
				var session string
				if op.Kind == state.OpReview {
					session = "independent-session"
				}
				if err := w.StoreResult(state.Result{
					Version: state.SnapshotVersion, Seq: op.Seq, RunID: w.RunID(), Kind: op.Kind,
					TaskID: "alpha", TaskParent: f.head, Candidate: candidate, Attempt: "a1",
					Phase: phase, SessionID: session, Passed: true, Cleanup: state.CleanupConfirmed,
				}); err != nil {
					t.Fatal(err)
				}
				snap = w.Snapshot()
				snap.ResultRefs = append(snap.ResultRefs, op.Seq)
				snap.CurrentOperation = nil
				saveRecoveryFixture(t, w, snap)
			}
			addProof(&state.Operation{Seq: 1, Kind: state.OpVerify, State: state.OpIntended}, "verify:common")
			addProof(state.PaidReviewIntent(2, "alpha", 1000), "review")
			addProof(&state.Operation{Seq: 3, Kind: state.OpGit, State: state.OpIntended}, "git:review-checkout")
			snap = w.Snapshot()
			snap.ReviewHistory = []state.VerdictEvidence{{
				OpSeq: 2, TaskID: "alpha", Verdict: state.VerdictApproved, Candidate: candidate, ResultSeq: 2, CheckoutCheckSeq: 3,
			}}
			reviewSeq := uint64(2)
			snap.CurrentOperation = &state.Operation{
				Seq: 4, Kind: state.OpPublish, State: state.OpIntended, TaskID: "alpha", TaskParent: f.head,
				Candidate: candidate, ExpectedOld: f.head, ExpectedNew: candidate, ReviewOpSeq: &reviewSeq,
				GateOpSeqs: []uint64{1}, Attempt: "a1", InFlightAllowanceMs: 1000,
			}
			saveRecoveryFixture(t, w, snap)
			if step.tip != "old" {
				if _, err := store.Publish(t.Context(), "alpha", "a1", f.head, candidate, f.head, f.parentEnv); err != nil {
					t.Fatal(err)
				}
			}
			if step.result {
				if err := w.StoreResult(state.Result{
					Version: state.SnapshotVersion, Seq: 4, RunID: w.RunID(), Kind: state.OpPublish, TaskID: "alpha",
					TaskParent: f.head, Candidate: candidate, Attempt: "a1", Phase: "publish", Passed: true, Cleanup: state.CleanupConfirmed,
				}); err != nil {
					t.Fatal(err)
				}
			}
			if step.tip == "foreign" {
				foreign := strings.TrimSpace(testGit(t, path, "-c", "user.name=Test", "-c", "user.email=t@t.t",
					"commit-tree", "HEAD^{tree}", "-p", f.head, "-m", "foreign"))
				testGit(t, path, "update-ref", workspace.ApprovedRef, foreign)
			}
			runID := w.RunID()
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			got, err := ReconcilePlan(f.stateDir, runID)
			if err != nil {
				t.Fatal(err)
			}
			if step.approved {
				if got.ApprovedTip != candidate || got.Tasks[0].State != state.TaskApproved || !got.ReferencesResult(4) || got.HasUnresolvedExecution() {
					t.Fatalf("did not recover exact publication: %+v", got)
				}
			} else if got.ApprovedTip != f.head || got.Tasks[0].State == state.TaskApproved || !got.HasUnresolvedExecution() {
				t.Fatalf("guessed a publication outcome: %+v", got)
			}
		})
	}
}
