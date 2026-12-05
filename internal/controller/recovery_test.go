package controller

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strconv"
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

func TestReconcilePlanCandidateBoundaries(t *testing.T) {
	for _, integration := range []bool{false, true} {
		phase := "seal"
		if integration {
			phase = "integration"
		}
		for _, boundary := range []string{"result only", "referenced result", "cleared intent"} {
			t.Run(phase+"/"+boundary, func(t *testing.T) {
				f, res, _, _ := planFixture(t, []planTestTask{{id: "alpha"}, {id: "beta"}}, 2, nil)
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
				seal := func(id string) string {
					t.Helper()
					path, err := store.PrepareDevAt(t.Context(), id, "", f.head, f.parentEnv)
					if err != nil {
						t.Fatal(err)
					}
					if err := os.WriteFile(filepath.Join(path, id+".txt"), []byte(id), 0o600); err != nil {
						t.Fatal(err)
					}
					commit, _, err := store.SealAt(t.Context(), id, "", f.head, "a1", "feat: "+id, f.parentEnv)
					if err != nil {
						t.Fatal(err)
					}
					return commit
				}
				sealed := seal("beta")
				parent, candidate, attempt, detail := f.head, sealed, "a1", "sealed"
				alpha := state.TaskState{ID: "alpha", State: state.TaskPending}
				before := state.TaskState{ID: "beta", State: state.TaskImplementing, TaskParent: f.head}
				if integration {
					parent = seal("alpha")
					if _, err := store.Publish(t.Context(), "alpha", "a1", f.head, parent, f.head, f.parentEnv); err != nil {
						t.Fatal(err)
					}
					alpha.State, alpha.TaskParent, alpha.Candidate = state.TaskApproved, f.head, parent
					attempt, detail = "i1", "integrate candidate"
					candidate, _, err = store.Integrate(t.Context(), "beta", "a1", attempt, f.head, sealed, parent, "feat: beta", f.parentEnv)
					if err != nil {
						t.Fatal(err)
					}
					before.State, before.Candidate, before.Attempt = state.TaskVerifying, sealed, "a1"
				}
				snap := w.Snapshot()
				snap.RunStatus, snap.ApprovedTip = state.RunRunning, parent
				snap.Tasks = []state.TaskState{alpha, before}
				snap.CurrentOperation = &state.Operation{
					Seq: 1, Kind: state.OpGit, TaskID: "beta", State: state.OpIntended, TaskParent: parent, Attempt: attempt,
				}
				saveRecoveryFixture(t, w, snap)
				injected := errors.New("interrupted snapshot write")
				writes := 0
				if boundary != "cleared intent" {
					w.Hooks.Rename = func(from, to string) error {
						if to == state.SnapshotPath(res.StateRoot, w.RunID()) {
							writes++
							if boundary == "result only" || writes == 2 {
								return injected
							}
						}
						return os.Rename(from, to)
					}
				}
				clock := newActiveClocks(0, 0)
				clock.plan = &planExecution{tasks: map[string]*scheduledTask{
					"alpha": {clock: newActiveClocks(0, 0)}, "beta": {clock: clock},
				}}
				err = completeGitIntent(w, 1, "beta", parent, candidate, detail, 0, true, clock)
				if boundary == "cleared intent" {
					if err != nil {
						t.Fatal(err)
					}
				} else if !errors.Is(err, injected) {
					t.Fatalf("snapshot interruption: %v", err)
				}
				if boundary != "result only" {
					durable := w.Snapshot()
					if !durable.ReferencesResult(1) || durable.Tasks[1].Candidate != candidate {
						t.Fatalf("durable result lacks its candidate transition: %+v", durable)
					}
				}
				runID := w.RunID()
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				for pass := 0; pass < 2; pass++ {
					got, err := ReconcilePlan(f.stateDir, runID)
					if err != nil {
						t.Fatal(err)
					}
					task := got.Tasks[1]
					if got.RunStatus != state.RunPaused || got.CurrentOperation != nil || len(got.ResultRefs) != 1 ||
						got.Tasks[0].State != alpha.State || got.Tasks[0].Candidate != alpha.Candidate ||
						task.State != state.TaskVerifying || task.TaskParent != parent || task.Candidate != candidate || task.Attempt != attempt {
						t.Fatalf("recovery pass %d lost the transition: %+v", pass, got)
					}
				}
			})
		}
	}
}

func TestReconcilePlanPublication(t *testing.T) {
	testReconcilePlanPublication(t, false)
}

func testReconcilePlanPublication(t *testing.T, crash bool) {
	t.Helper()
	for _, step := range []struct {
		name, tip, damage                                     string
		result, child, noChange, packed, approved, rolledBack bool
	}{
		{name: "old ref without receipt", tip: "old"},
		{name: "no change without receipt", tip: "old", noChange: true},
		{name: "new ref without receipt", tip: "new"},
		{name: "new ref with receipt", tip: "new", result: true, approved: true},
		{name: "foreign ref with receipt", tip: "foreign", result: true},
		{name: "committed child before publish result", tip: "new", child: true, approved: true},
		{name: "committed child with ref rolled back", tip: "new", child: true, rolledBack: true},
		{name: "settled no-change transaction", tip: "new", child: true, noChange: true, packed: true, approved: true},
		{name: "committed child with valid packed candidate", tip: "new", child: true, packed: true, approved: true},
		{name: "committed child with corrupted packed candidate", tip: "new", child: true, packed: true, damage: "packed"},
		{name: "committed child with foreign ref", tip: "foreign", child: true},
		{name: "committed child with absent anchor", tip: "new", child: true, damage: "anchor"},
		{name: "committed child with absent commit object", tip: "new", child: true, damage: "commit"},
	} {
		if crash && (step.damage != "" || step.tip == "foreign" || step.packed) {
			continue
		}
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
			if !step.noChange {
				if err := writeFileAction("approved.txt", "approved\n")(DeveloperRequest{WorkDir: path}); err != nil {
					t.Fatal(err)
				}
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
			if crash {
				if _, err := store.EnsureVerify(t.Context(), "alpha", candidate, "a1", f.parentEnv); err != nil {
					t.Fatal(err)
				}
				if _, err := store.EnsureReview(t.Context(), "alpha", "", candidate, f.parentEnv); err != nil {
					t.Fatal(err)
				}
				runID := w.RunID()
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				mode := "publish before CAS"
				switch {
				case step.child:
					mode = "publish after acknowledgement"
				case step.result:
					mode = "publish after result"
				case step.tip == "new":
					mode = "publish after CAS"
				}
				crashResumeWriter(t, res.StateRoot, runID, mode, 4)
				interrupted := mustLoadSnapshot(t, res.StateRoot, runID)
				children := interrupted.CurrentOperation.GitProcesses
				if len(children) == 0 {
					t.Fatal("crash fixture lost managed Git child evidence")
				}
				last := children[len(children)-1]
				if step.rolledBack {
					if !last.RefTransactionCommitted || workspace.CheckRecoveredApprovedTip(runDir, res.RepoRoot, candidate) != nil {
						t.Fatalf("expected the committed transaction before restoring the old ref: %+v", last)
					}
					testGit(t, path, "update-ref", workspace.ApprovedRef, f.head, candidate)
					for _, action := range []RecoverMode{RecoverNone, RecoverRetry, RecoverBlock} {
						opts := ResumeOptions{StateRoot: res.StateRoot, RunID: runID, ParentEnv: f.parentEnv, Recover: action}
						out, err := ResumePlan(t.Context(), opts)
						got := mustLoadSnapshot(t, res.StateRoot, runID)
						if !errors.Is(err, ErrResumeIntegrity) || out == nil || !out.IntegrityHold ||
							got.OpSeqHighWater != 4 || got.PendingPublication != nil || got.CurrentOperation == nil ||
							got.CurrentOperation.AttestedAction != "" || !slices.Equal(got.CurrentOperation.GitProcesses, children) ||
							!errors.Is(state.CheckLaunchAllowed(res.StateRoot), state.ErrFenced) ||
							workspace.CheckRecoveredApprovedTip(runDir, res.RepoRoot, f.head) != nil {
							t.Fatalf("%q released the contradiction or replayed CAS: %+v %v", action, out, err)
						}
						if _, err := state.LoadResult(res.StateRoot, runID, 4); !errors.Is(err, os.ErrNotExist) {
							t.Fatalf("%q wrote a result over contradictory evidence: %v", action, err)
						}
					}
					testGit(t, path, "update-ref", workspace.ApprovedRef, candidate, f.head)
					out, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: res.StateRoot, RunID: runID, ParentEnv: f.parentEnv})
					got := mustLoadSnapshot(t, res.StateRoot, runID)
					if err != nil || out.RunStatus != state.RunCompleted || got.OpSeqHighWater != 4 || !got.ReferencesResult(4) {
						t.Fatalf("repair did not finalize the original transaction: %+v %v", out, err)
					}
					return
				}
				if mode == "publish before CAS" || mode == "publish after CAS" {
					expected := f.head
					if mode == "publish after CAS" {
						expected = candidate
					}
					if last.Cleanup != "" || last.RefTransactionCommitted ||
						(mode == "publish after CAS" && last.Command != "git update-ref") ||
						workspace.CheckRecoveredApprovedTip(runDir, res.RepoRoot, expected) != nil {
						t.Fatalf("wrong publication crash boundary: %+v", last)
					}
				}
				opts := ResumeOptions{StateRoot: res.StateRoot, RunID: runID, ParentEnv: f.parentEnv}
				out, err := ResumePlan(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				got := mustLoadSnapshot(t, res.StateRoot, runID)
				if step.approved {
					if out.RunStatus != state.RunCompleted || got.ApprovedTip != candidate || !got.ReferencesResult(4) ||
						got.HasUnresolvedExecution() || got.OpSeqHighWater != 4 {
						t.Fatalf("publication not finalized exactly once: status=%q tip=%q seq=%d", out.RunStatus, got.ApprovedTip, got.OpSeqHighWater)
					}
					if _, err := ResumePlan(t.Context(), opts); !errors.Is(err, ErrResumeInapplicable) {
						t.Fatalf("proved publication replayed: %v", err)
					}
				} else if out.RunStatus != state.RunPaused || got.ApprovedTip != f.head || !got.HasUnresolvedExecution() ||
					(step.tip == "new" && got.ReferencesResult(4)) {
					t.Fatalf("unproved publication escaped its fence: status=%q tip=%q", out.RunStatus, got.ApprovedTip)
				}
				if mode == "publish before CAS" && !step.noChange {
					crashResumeWriter(t, res.StateRoot, runID, "pending publication", 4)
					settled := mustLoadSnapshot(t, res.StateRoot, runID)
					attestation, err := state.LoadResult(res.StateRoot, runID, 4)
					if err != nil || attestation.Passed || attestation.Cleanup != state.CleanupConfirmed ||
						!slices.Equal(attestation.GitProcesses, children) ||
						settled.PendingPublication == nil || !settled.HasUnresolvedExecution() {
						t.Fatalf("lost interruption evidence or fence: %+v %v", attestation, err)
					}
					out, err = ResumePlan(t.Context(), opts)
					got = mustLoadSnapshot(t, res.StateRoot, runID)
					if err != nil || out.RunStatus != state.RunCompleted || got.ApprovedTip != candidate ||
						got.OpSeqHighWater != 5 || got.Reservations.ReviewerInvocations != 1 || got.HasUnresolvedExecution() {
						t.Fatalf("old-tip transaction was not recovered exactly once: %+v %v", out, err)
					}
				} else if mode == "publish before CAS" {
					opts.Recover = RecoverBlock
					out, err = ResumePlan(t.Context(), opts)
					got = mustLoadSnapshot(t, res.StateRoot, runID)
					result, resultErr := state.LoadResult(res.StateRoot, runID, 4)
					if err != nil || out.RunStatus != state.RunCompletedWithBlocked || got.ApprovedTip != f.head ||
						got.OpSeqHighWater != 4 || got.HasUnresolvedExecution() || resultErr != nil ||
						result.Passed || !slices.Equal(result.GitProcesses, children) {
						t.Fatalf("no-change publication was not safely blocked: %+v %v, result=%+v %v", out, err, result, resultErr)
					}
				} else if mode == "publish after CAS" {
					opts.Recover = RecoverRetry
					out, err = ResumePlan(t.Context(), opts)
					got = mustLoadSnapshot(t, res.StateRoot, runID)
					if err != nil || out.RunStatus != state.RunPaused || got.ApprovedTip != f.head ||
						got.OpSeqHighWater != 4 || got.ReferencesResult(4) || !got.HasUnresolvedExecution() ||
						got.PendingPublication != nil || !slices.Equal(got.CurrentOperation.GitProcesses, children) {
						t.Fatalf("attestation accepted the new tip without a durable acknowledgement: %+v %v", out, err)
					}
				}
				return
			}
			if step.child {
				clock := newActiveClocks(0, 0)
				ctx, cancel, git := clock.gitContext(t.Context(), w, approvalLimits(snap))
				_, err := store.Publish(ctx, "alpha", "a1", f.head, candidate, f.head, f.parentEnv)
				cancel()
				if err != nil || git.err != nil {
					t.Fatalf("managed publication: %v, %v", err, git.err)
				}
				children := w.Snapshot().CurrentOperation.GitProcesses
				if len(children) == 0 || !children[len(children)-1].RefTransactionCommitted {
					t.Fatalf("publish child acknowledgement not durable: %+v", children)
				}
			} else if step.tip != "old" {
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
			if step.rolledBack {
				testGit(t, path, "update-ref", workspace.ApprovedRef, f.head, candidate)
			}
			if step.packed {
				testGit(t, path, "repack", "-ad")
				object := filepath.Join(runDir, "git", "objects", candidate[:2], candidate[2:])
				if _, err := os.Stat(object); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("expected the candidate to be packed: %v", err)
				}
			}
			switch step.damage {
			case "anchor":
				testGit(t, path, "update-ref", "-d", workspace.CandidateRef("alpha", "a1"))
			case "commit":
				if err := os.Remove(filepath.Join(runDir, "git", "objects", candidate[:2], candidate[2:])); err != nil {
					t.Fatal(err)
				}
			case "packed":
				corruptPackedCandidate(t, runDir, path, candidate)
			}
			runID := w.RunID()
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 2; i++ {
				got, err := ReconcilePlan(f.stateDir, runID)
				if err != nil {
					t.Fatal(err)
				}
				if got.RunStatus != state.RunPaused || got.Reservations.ReviewerInvocations != 1 {
					t.Fatalf("recovery changed run admission or reservations: %+v", got)
				}
				if step.approved {
					if got.ApprovedTip != candidate || got.Tasks[0].State != state.TaskApproved || !got.ReferencesResult(4) || got.HasUnresolvedExecution() {
						t.Fatalf("did not recover exact publication: %+v", got)
					}
				} else if got.ApprovedTip != f.head || got.Tasks[0].State == state.TaskApproved || !got.HasUnresolvedExecution() {
					t.Fatalf("guessed a publication outcome: %+v", got)
				}
				if err := state.CheckLaunchAllowed(res.StateRoot); step.approved && err != nil ||
					!step.approved && !errors.Is(err, state.ErrFenced) {
					t.Fatalf("root launch fence after recovery pass %d: %v", i, err)
				}
				if step.damage == "packed" {
					if op := got.CurrentOperation; op == nil || op.Seq != 4 || op.Kind != state.OpPublish || got.ReferencesResult(4) {
						t.Fatalf("corrupted candidate changed the publication intent: %+v", got)
					}
					if _, err := state.LoadResult(res.StateRoot, runID, 4); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("corrupted candidate must leave the publication result absent: %v", err)
					}
				}
			}
		})
	}
}

func corruptPackedCandidate(t *testing.T, runDir, checkout, candidate string) {
	t.Helper()
	indexes, err := filepath.Glob(filepath.Join(runDir, "git", "objects", "pack", "pack-*.idx"))
	if err != nil || len(indexes) != 1 {
		t.Fatalf("expected one pack index after repack, got %v: %v", indexes, err)
	}
	for _, line := range strings.Split(testGit(t, checkout, "verify-pack", "-v", indexes[0]), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 || fields[0] != candidate || fields[1] != "commit" {
			continue
		}
		offset, err := strconv.ParseInt(fields[4], 10, 64)
		if err != nil || offset < 12 {
			t.Fatalf("invalid candidate offset in verify-pack output %q: %v", line, err)
		}
		packPath := strings.TrimSuffix(indexes[0], ".idx") + ".pack"
		if err := os.Chmod(packPath, 0o600); err != nil {
			t.Fatal(err)
		}
		pack, err := os.OpenFile(packPath, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer pack.Close()
		var header [1]byte
		if _, err := pack.ReadAt(header[:], offset); err != nil {
			t.Fatal(err)
		}
		// Invalidate the object type while preserving the index and both trailers.
		header[0] &^= 0x70
		if _, err := pack.WriteAt(header[:], offset); err != nil {
			t.Fatal(err)
		}
		return
	}
	t.Fatalf("commit %s missing from verify-pack output", candidate)
}
