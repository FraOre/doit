package state

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/FraOre/doit/internal/validate"
)

func testApproval(t *testing.T, stateRoot string) Approval {
	t.Helper()
	planBytes := `{"version":1,"title":"Fixture plan"}`
	configBytes := `{"version":1,"developer":{"argv":["opencode"],"model":"provider/model"},"reviewer":{"argv":["codex"],"model":"reviewer/model"}}`
	a := Approval{
		PlanBytes:    planBytes,
		PlanSHA256:   sha256Hex(planBytes),
		ConfigBytes:  configBytes,
		ConfigSHA256: sha256Hex(configBytes),
		RepoRoot:     "/repo",
		BaseCommit:   strings.Repeat("ab", 20),
		ConfigPath:   "/repo/doit.local.json",
		StateRoot:    stateRoot,
		GitPath:      "/usr/bin/git",
		GitSHA256:    strings.Repeat("a", 64),
		DevPath:      "/usr/local/bin/opencode",
		DevSHA256:    strings.Repeat("b", 64),
		RevPath:      "/usr/local/bin/codex",
		RevSHA256:    strings.Repeat("c", 64),
		GatePaths:    []string{},
		GateSHA256:   []string{},
		Digest:       sha256Hex("fixture-digest"),
		TaskOrder:    []string{"alpha"},
		Plan: validate.Plan{
			Version:    1,
			Title:      "Fixture plan",
			Objectives: []string{"Provide stable validation."},
			Tasks: []validate.Task{{
				ID:                 "alpha",
				Title:              "Alpha",
				Instructions:       "Implement alpha.",
				DependsOn:          []string{},
				AcceptanceCriteria: []string{"alpha-ok"},
				Constraints:        []string{},
				CommitMessage:      "feat: implement alpha",
				Verification:       []validate.Gate{{Name: "tests", Argv: []string{"/bin/true"}, Cwd: "."}},
			}},
			TaskOrder: []string{"alpha"},
		},
		Config: validate.Config{
			Version: 1,
			Developer: validate.AgentConfig{
				Argv: []string{"opencode"}, CliArgs: []string{}, Model: "provider/model",
				InheritEnv: []string{}, Env: map[string]string{},
			},
			Reviewer: validate.AgentConfig{
				Argv: []string{"codex"}, CliArgs: []string{}, Model: "reviewer/model",
				InheritEnv: []string{}, Env: map[string]string{},
			},
			Verification: validate.VerificationConfig{InheritEnv: []string{}, Env: map[string]string{}},
		},
	}
	if err := validateApproval(a); err != nil {
		t.Fatalf("test approval is invalid: %v", err)
	}
	return a
}

func assertOwnerOnly(t *testing.T, path string) {
	t.Helper()
	fi, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat %s: %v", path, err)
	}
	if fi.Mode().Perm()&0o077 != 0 {
		t.Fatalf("%s permissions %o are not owner-only", path, fi.Mode().Perm())
	}
}

// mustSave persists the next revision after applying mut.
func mustSave(t *testing.T, w *Writer, mut func(*Snapshot)) Snapshot {
	t.Helper()
	next := w.Snapshot()
	next.Revision++
	mut(&next)
	if err := w.Save(next); err != nil {
		t.Fatalf("save revision %d: %v", next.Revision, err)
	}
	return w.Snapshot()
}

func TestAtomicState(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	appr := testApproval(t, root)
	w, err := CreateRun(root, appr)
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	defer w.Close()
	runID := w.RunID()

	// Approved run ID format: 128 random bits as lowercase hex.
	if !runIDRe.MatchString(runID) {
		t.Fatalf("run ID %q is not lowercase hex", runID)
	}
	raw, err := hex.DecodeString(runID)
	if err != nil || len(raw) != 16 {
		t.Fatalf("run ID %q is not 128 bits", runID)
	}

	// Owner-only state directories and files.
	assertOwnerOnly(t, RunDir(root, runID))
	assertOwnerOnly(t, ResultsDir(root, runID))
	assertOwnerOnly(t, SnapshotPath(root, runID))
	assertOwnerOnly(t, LockPath(root))

	// Readers load the durable snapshot without the writer lock.
	snap0, err := Load(root, runID)
	if err != nil {
		t.Fatalf("reader load during writer lifetime: %v", err)
	}
	if snap0.Revision != 1 || snap0.Generation != 1 || snap0.RunStatus != RunCreated {
		t.Fatalf("unexpected initial snapshot: %+v", snap0)
	}
	if snap0.Approval.Digest != appr.Digest {
		t.Fatalf("approval inputs not retained")
	}

	// An interrupted temporary write and stray files never affect readers.
	runDir := RunDir(root, runID)
	if err := os.WriteFile(filepath.Join(runDir, ".tmp-interrupted.json"), []byte(`{"version":1,"bogus":`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(ResultsDir(root, runID), ".tmp-partial.json"), []byte(`{"ver`), 0o600); err != nil {
		t.Fatal(err)
	}
	orphan := Result{Version: 1, Seq: 99, RunID: runID, Kind: OpVerify, TaskID: "alpha", Passed: true, Cleanup: CleanupConfirmed}
	orphanData, _ := json.Marshal(orphan)
	if err := os.WriteFile(resultPath(root, runID, 99), orphanData, 0o600); err != nil {
		t.Fatal(err)
	}
	snap, err := Load(root, runID)
	if err != nil {
		t.Fatalf("load with stray temp files: %v", err)
	}
	if snap.Revision != 1 {
		t.Fatalf("stray temp files changed the snapshot")
	}
	if err := CheckResultRefs(root, runID, snap); err != nil {
		t.Fatalf("orphaned artifact must be ignored: %v", err)
	}
	if err := RequireResult(snap, 99); err == nil {
		t.Fatalf("orphaned artifact must not authorize a transition")
	}

	// A failed file sync cannot authorize execution: the old snapshot stays.
	w.Hooks.SyncFile = func(*os.File) error { return errors.New("injected sync failure") }
	next := w.Snapshot()
	next.Revision++
	next.RunStatus = RunRunning
	if err := w.Save(next); err == nil {
		t.Fatalf("expected injected sync failure")
	}
	if got, _ := Load(root, runID); got.Revision != 1 {
		t.Fatalf("failed sync changed the durable snapshot")
	}
	w.Hooks.SyncFile = nil

	// A failed rename cannot authorize execution either.
	w.Hooks.Rename = func(oldpath, newpath string) error { return errors.New("injected rename failure") }
	next = w.Snapshot()
	next.Revision++
	next.RunStatus = RunRunning
	if err := w.Save(next); err == nil {
		t.Fatalf("expected injected rename failure")
	}
	if got, _ := Load(root, runID); got.Revision != 1 {
		t.Fatalf("failed rename changed the durable snapshot")
	}
	w.Hooks.Rename = nil

	// A failed parent directory sync surfaces ErrMaybeVisible and marks the
	// writer uncertain: further writes are refused until reconciliation
	// establishes durability.
	w.Hooks.SyncDir = func(*os.File) error { return errors.New("injected dir sync failure") }
	next = w.Snapshot()
	next.Revision++
	next.RunStatus = RunRunning
	if err := w.Save(next); !errors.Is(err, ErrMaybeVisible) {
		t.Fatalf("expected maybe-visible durability error, got %v", err)
	}
	if w.Durable() {
		t.Fatalf("writer must not report durable after a post-rename failure")
	}
	stalled := w.Snapshot()
	stalled.Revision++
	stalled.RunActiveMs = 1
	if err := w.Save(stalled); !errors.Is(err, ErrMaybeVisible) {
		t.Fatalf("further writes must wait for reconciliation, got %v", err)
	}
	// Reconciliation keeps failing while the required synchronization
	// fails, so launch authorization stays barred.
	if _, err := w.Reconcile(); err == nil {
		t.Fatalf("reconcile must fail while directory sync fails")
	}
	if w.Durable() {
		t.Fatalf("writer must stay uncertain until sync succeeds")
	}
	w.Hooks.SyncDir = nil
	rec, err := w.Reconcile()
	if err != nil {
		t.Fatalf("reconcile after dir sync failure: %v", err)
	}
	if !w.Durable() {
		t.Fatalf("writer must be durable after successful reconciliation")
	}
	if rec.Revision != 1 && rec.Revision != 2 {
		t.Fatalf("reader saw partial snapshot revision %d", rec.Revision)
	}
	if _, err := Load(root, runID); err != nil {
		t.Fatalf("reader saw incomplete snapshot: %v", err)
	}
	w.Hooks.SyncDir = nil
	if rec.Revision == 1 {
		mustSave(t, w, func(s *Snapshot) { s.RunStatus = RunRunning })
	}
	if got, _ := Load(root, runID); got.Revision != 2 || got.RunStatus != RunRunning {
		t.Fatalf("durable revision was not reconciled")
	}

	// Revisions advance monotonically and conflicts fail closed.
	cur := w.Snapshot()
	dup := cur
	if err := w.Save(dup); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected revision conflict for duplicate revision, got %v", err)
	}
	skip := cur
	skip.Revision += 2
	if err := w.Save(skip); !errors.Is(err, ErrConflict) {
		t.Fatalf("expected revision conflict for skipped revision, got %v", err)
	}
	if err := CheckResultRefs(root, runID, cur); err != nil {
		t.Fatalf("valid snapshot must authorize its references: %v", err)
	}

	// Malformed and incompatible state fail closed and cannot authorize.
	good, err := os.ReadFile(SnapshotPath(root, runID))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(SnapshotPath(root, runID), []byte(`{"version":1,`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(root, runID); err == nil {
		t.Fatalf("malformed state must fail closed")
	}
	if err := os.WriteFile(SnapshotPath(root, runID), []byte(`{"version":2,"run_id":"`+runID+`"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(root, runID); err == nil || !strings.Contains(err.Error(), "incompatible") {
		t.Fatalf("incompatible version must fail closed, got %v", err)
	}
	if err := os.WriteFile(SnapshotPath(root, runID), []byte(`{"version":1,"run_id":"nope"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(root, runID); err == nil {
		t.Fatalf("bad run ID must fail closed")
	}
	if err := os.WriteFile(SnapshotPath(root, runID), good, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Reconcile(); err != nil {
		t.Fatalf("reconcile after restoring state: %v", err)
	}

	// Lock-free reads during a writer update always see complete snapshots.
	startRev := w.Snapshot().Revision
	const updates = 40
	var wg sync.WaitGroup
	errCh := make(chan error, 64)
	stop := make(chan struct{})
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for {
				select {
				case <-stop:
					return
				default:
				}
				s, err := Load(root, runID)
				if err != nil {
					errCh <- fmt.Errorf("concurrent reader: %w", err)
					return
				}
				if s.RunID != runID || s.Version != SnapshotVersion {
					errCh <- fmt.Errorf("concurrent reader saw torn snapshot")
					return
				}
				if s.Revision < startRev || s.Revision > startRev+updates {
					errCh <- fmt.Errorf("concurrent reader saw revision %d out of range", s.Revision)
					return
				}
			}
		}()
	}
	for i := 0; i < updates; i++ {
		i := i
		mustSave(t, w, func(s *Snapshot) { s.UncertainBudgetMs = int64(i) })
	}
	close(stop)
	wg.Wait()
	close(errCh)
	for err := range errCh {
		t.Fatal(err)
	}
	if got, _ := Load(root, runID); got.Revision != startRev+updates {
		t.Fatalf("expected revision %d, got %d", startRev+updates, got.Revision)
	}

	// A paid launch is gated on durable persistence of both intent and
	// reservation in a single revision.
	before := w.Snapshot()
	op := PaidIntent(3, OpDevelop, "alpha", RoleDeveloper, 300000)
	op.PID = 999999999
	op.PGID = 999999999
	op.SessionID = "sess-alpha-1"
	mustSave(t, w, func(s *Snapshot) {
		s.Generation = 2
		s.RunActiveMs = 90000
		s.RunActiveIncomplete = true
		s.UncertainBudgetMs = 5000
		s.Tasks = []TaskState{{
			ID: "alpha", State: TaskImplementing, ActiveMs: 60000,
			ActiveIncomplete: true, WorkspacePath: "/repo-work/alpha", Summary: "working",
		}}
		s.CurrentOperation = op
		s.Reservations.DeveloperInvocations++
		if s.Reservations.DeveloperAttempts == nil {
			s.Reservations.DeveloperAttempts = map[string]int{}
		}
		s.Reservations.DeveloperAttempts["alpha"]++
	})
	got, err := Load(root, runID)
	if err != nil {
		t.Fatal(err)
	}
	if got.CurrentOperation == nil || got.CurrentOperation.Seq != 3 || !got.CurrentOperation.Paid {
		t.Fatalf("paid intent was not persisted")
	}
	if !got.CurrentOperation.ReservedInvocation || !got.CurrentOperation.ReservedAttempt {
		t.Fatalf("paid reservation was not persisted with the intent")
	}
	if got.Reservations.DeveloperInvocations != before.Reservations.DeveloperInvocations+1 {
		t.Fatalf("invocation reservation was not persisted")
	}
	if got.Generation != 2 || got.RunActiveMs != 90000 || !got.RunActiveIncomplete || got.UncertainBudgetMs != 5000 {
		t.Fatalf("generation and timing were not persisted: %+v", got)
	}
	if got.CurrentOperation.InFlightAllowanceMs != 300000 || got.CurrentOperation.PID != 999999999 || got.CurrentOperation.SessionID != "sess-alpha-1" {
		t.Fatalf("in-flight evidence was not persisted")
	}
	if len(got.Tasks) != 1 || got.Tasks[0].ActiveMs != 60000 || !got.Tasks[0].ActiveIncomplete {
		t.Fatalf("task active time was not persisted")
	}
	// The PID refers to no live process, yet unresolved execution fences:
	// a stored PID alone authorizes nothing and liveness is never consulted.
	if err := CheckLaunchAllowed(root); !errors.Is(err, ErrFenced) {
		t.Fatalf("unresolved execution must fence new work, got %v", err)
	}

	// A failed durability step bars the new intent: only the old intent
	// remains durable, so no launch for the new operation is authorized.
	w.Hooks.Rename = func(oldpath, newpath string) error { return errors.New("injected rename failure") }
	op4 := PaidIntent(4, OpDevelop, "alpha", RoleDeveloper, 300000)
	next4 := w.Snapshot()
	next4.Revision++
	next4.CurrentOperation = op4
	if err := w.Save(next4); err == nil {
		t.Fatalf("expected injected failure for second intent")
	}
	w.Hooks.Rename = nil
	if got, _ := Load(root, runID); got.CurrentOperation == nil || got.CurrentOperation.Seq != 3 {
		t.Fatalf("failed intent must not displace the durable intent")
	}

	// Approval inputs, generation and reservations only move forward.
	cur = w.Snapshot()
	lower := cur
	lower.Revision++
	lower.Generation--
	if err := w.Save(lower); err == nil {
		t.Fatalf("generation must not decrease")
	}
	mutApproval := cur
	mutApproval.Revision++
	mutApproval.Approval.Digest = strings.Repeat("e", 64)
	if err := w.Save(mutApproval); err == nil {
		t.Fatalf("approval inputs must be immutable")
	}
	dec := cur
	dec.Revision++
	dec.Reservations.DeveloperInvocations--
	if err := w.Save(dec); err == nil {
		t.Fatalf("reservations must not decrease")
	}

	// The outcome and cleanup evidence must be recorded before advancing:
	// clearing the operation without its result fails.
	clr := w.Snapshot()
	clr.Revision++
	clr.CurrentOperation = nil
	if err := w.Save(clr); err == nil {
		t.Fatalf("advancing without a recorded outcome must fail")
	}

	// Results are immutable and referenced only after installation.
	res3 := Result{Version: 1, Seq: 3, RunID: runID, Kind: OpDevelop, TaskID: "alpha",
		Passed: true, DurationMs: 1200, Detail: "ok", Cleanup: CleanupConfirmed, CleanupDetail: "group empty"}
	if err := w.StoreResult(res3); err != nil {
		t.Fatalf("store result: %v", err)
	}
	if err := w.StoreResult(res3); !errors.Is(err, ErrResultExists) {
		t.Fatalf("result rewrite must be rejected, got %v", err)
	}
	if got, err := LoadResult(root, runID, 3); err != nil || !got.Passed || got.Cleanup != CleanupConfirmed {
		t.Fatalf("installed result was not retained: %v %+v", err, got)
	}
	missing := w.Snapshot()
	missing.Revision++
	missing.ResultRefs = []uint64{42}
	if err := w.Save(missing); err == nil {
		t.Fatalf("snapshot must reference only installed artifacts")
	}

	// Record completion with cleanup proof, then advance to a new intent.
	mustSave(t, w, func(s *Snapshot) {
		s.CurrentOperation.State = OpCompleted
		s.CurrentOperation.Cleanup = CleanupConfirmed
		s.CurrentOperation.CleanupDetail = "group empty"
		s.ResultRefs = []uint64{3}
	})
	if got, _ := Load(root, runID); got.HasUnresolvedExecution() {
		t.Fatalf("confirmed completion must resolve the fence")
	}
	if err := CheckLaunchAllowed(root); err != nil {
		t.Fatalf("resolved execution must allow launch: %v", err)
	}
	op4b := PaidIntent(4, OpReview, "alpha", RoleReviewer, 120000)
	mustSave(t, w, func(s *Snapshot) {
		s.CurrentOperation = op4b
		s.Reservations.ReviewerInvocations++
		if s.Reservations.ReviewCycles == nil {
			s.Reservations.ReviewCycles = map[string]int{}
		}
		s.Reservations.ReviewCycles["alpha"]++
	})
	res4 := Result{Version: 1, Seq: 4, RunID: runID, Kind: OpReview, TaskID: "alpha",
		Passed: true, DurationMs: 800, Detail: "approved", Cleanup: CleanupConfirmed}
	if err := w.StoreResult(res4); err != nil {
		t.Fatalf("store review result: %v", err)
	}
	mustSave(t, w, func(s *Snapshot) {
		s.CurrentOperation.State = OpCompleted
		s.CurrentOperation.Cleanup = CleanupConfirmed
		s.ResultRefs = []uint64{3, 4}
	})
	mustSave(t, w, func(s *Snapshot) { s.CurrentOperation = nil })
	if err := CheckLaunchAllowed(root); err != nil {
		t.Fatalf("cleared operation must allow launch: %v", err)
	}

	// Generation, active time, in-flight allowance and unresolved execution
	// survive reopening the state.
	op5 := &Operation{Seq: 5, Kind: OpVerify, TaskID: "alpha", State: OpIntended,
		InFlightAllowanceMs: 60000}
	mustSave(t, w, func(s *Snapshot) {
		s.Generation = 7
		s.RunActiveMs = 120000
		s.RunActiveIncomplete = true
		s.UncertainBudgetMs = 9000
		s.CurrentOperation = op5
	})
	mustSave(t, w, func(s *Snapshot) {
		s.CurrentOperation.State = OpStarted
		s.CurrentOperation.PID = 12345
		s.CurrentOperation.SessionID = "sess-verify-1"
	})
	if err := w.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	reopened, err := Load(root, runID)
	if err != nil {
		t.Fatalf("reader load after release: %v", err)
	}
	if reopened.Generation != 7 || reopened.RunActiveMs != 120000 || !reopened.RunActiveIncomplete || reopened.UncertainBudgetMs != 9000 {
		t.Fatalf("timing did not survive reopen: %+v", reopened)
	}
	if reopened.CurrentOperation == nil || reopened.CurrentOperation.Seq != 5 ||
		reopened.CurrentOperation.InFlightAllowanceMs != 60000 || reopened.CurrentOperation.SessionID != "sess-verify-1" {
		t.Fatalf("operation did not survive reopen: %+v", reopened.CurrentOperation)
	}
	if err := CheckLaunchAllowed(root); !errors.Is(err, ErrFenced) {
		t.Fatalf("unresolved execution must fence after release, got %v", err)
	}
	w2, err := Acquire(root, runID)
	if err != nil {
		t.Fatalf("reacquire after release: %v", err)
	}
	defer w2.Close()
	if w2.Snapshot().Generation != 7 {
		t.Fatalf("reacquired writer lost generation")
	}
}

func TestOutstandingOperationsAndOwnedLaunch(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := CreateRun(root, testApproval(t, root))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	add := func(seq uint64, task string) {
		n := w.Snapshot()
		n.Revision++
		n.OpSeqHighWater = seq
		n.Operations = append(n.Operations, PaidIntent(seq, OpDevelop, task, RoleDeveloper, 1000))
		n.Reservations.DeveloperInvocations++
		n.Reservations.DeveloperAttempts[task]++
		if err := w.Save(n); err != nil {
			t.Fatalf("add operation %d: %v", seq, err)
		}
	}
	add(1, "alpha")
	add(2, "beta")
	if err := w.CheckLaunchAllowed(); !errors.Is(err, ErrFenced) {
		t.Fatalf("strict launch check should fence outstanding operations: %v", err)
	}
	if err := w.CheckOwnedLaunchAllowed([]uint64{1, 2}); err != nil {
		t.Fatalf("owned intents should be launchable: %v", err)
	}
	if err := w.CheckOwnedLaunchAllowed([]uint64{1}); !errors.Is(err, ErrFenced) {
		t.Fatalf("unlisted operation should fence launch: %v", err)
	}
	runID := w.RunID()
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	w, err = Acquire(root, runID)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.CheckOwnedLaunchAllowed([]uint64{1, 2}); !errors.Is(err, ErrFenced) {
		t.Fatalf("reopened writer must fence inherited operations: %v", err)
	}
	for _, seq := range []uint64{2, 1} {
		op := w.Snapshot().operation(seq)
		if err := w.StoreResult(Result{Version: 1, Seq: seq, RunID: w.RunID(), Kind: op.Kind, TaskID: op.TaskID, Passed: true, DurationMs: 1, Cleanup: CleanupConfirmed, CleanupDetail: "finished"}); err != nil {
			t.Fatalf("store result %d: %v", seq, err)
		}
		n := w.Snapshot()
		n.Revision++
		n.ResultRefs = append(n.ResultRefs, seq)
		n.operation(seq).State = OpCompleted
		n.operation(seq).Cleanup = CleanupConfirmed
		n.operation(seq).CleanupDetail = "finished"
		if err := w.Save(n); err != nil {
			t.Fatalf("complete operation %d out of order: %v", seq, err)
		}
	}
	got, err := Load(root, w.RunID())
	if err != nil {
		t.Fatal(err)
	}
	if got.HasUnresolvedExecution() {
		t.Fatal("all completed operations should clear execution fence")
	}
	if len(got.ResultRefs) != 2 || got.ResultRefs[0] != 1 || got.ResultRefs[1] != 2 {
		t.Fatalf("result references must be sequence ordered after reverse completion: %v", got.ResultRefs)
	}
	raw, err := os.ReadFile(SnapshotPath(root, w.RunID()))
	if err != nil {
		t.Fatal(err)
	}
	var persisted Snapshot
	if err := json.Unmarshal(raw, &persisted); err != nil || len(persisted.ResultRefs) != 2 ||
		persisted.ResultRefs[0] != 1 || persisted.ResultRefs[1] != 2 {
		t.Fatalf("durable JSON order = %v, decode error = %v", persisted.ResultRefs, err)
	}
	persisted.ResultRefs = []uint64{2, 1}
	legacy, err := json.Marshal(persisted)
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := parseSnapshot(legacy)
	if err != nil || len(loaded.ResultRefs) != 2 || loaded.ResultRefs[0] != 1 || loaded.ResultRefs[1] != 2 {
		t.Fatalf("legacy result order = %v, decode error = %v", loaded.ResultRefs, err)
	}
}

func TestRecoveryAccountingCapacityAndTipAdvance(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := CreateRun(root, testApproval(t, root))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	if err := w.CheckEvidenceCapacity(0, 0, 0, 0); err != nil {
		t.Fatal(err)
	}
	if err := w.CheckEvidenceCapacity(maxRefs+1, 0, 0, 0); err == nil {
		t.Fatal("expected result capacity exhaustion")
	}
	if err := w.CheckEvidenceCapacity(-1, 0, 0, 0); err == nil {
		t.Fatal("negative capacity request must fail")
	}

	oldTip, newTip := strings.Repeat("a", 40), strings.Repeat("b", 40)
	mustSave(t, w, func(s *Snapshot) { s.ApprovedTip = oldTip })
	op := &Operation{Seq: 1, Kind: OpPublish, TaskID: "alpha", Candidate: newTip, ExpectedOld: oldTip, ExpectedNew: newTip, InFlightAllowanceMs: 1000, RunActiveAtIntentMs: 17, TaskActiveAtIntentMs: 9, State: OpIntended}
	mustSave(t, w, func(s *Snapshot) { s.CurrentOperation = op })
	if err := w.StoreResult(Result{Version: 1, Seq: 1, RunID: w.RunID(), Kind: OpPublish, TaskID: "alpha", Candidate: newTip, Passed: true, DurationMs: 1, Cleanup: CleanupConfirmed, CleanupDetail: "finished"}); err != nil {
		t.Fatal(err)
	}
	n := w.Snapshot()
	n.Revision++
	n.ResultRefs = append(n.ResultRefs, 1)
	n.CurrentOperation.State = OpCompleted
	n.CurrentOperation.Cleanup = CleanupConfirmed
	n.CurrentOperation.CleanupDetail = "finished"
	n.ApprovedTip = newTip
	if err := w.Save(n); err == nil {
		t.Fatal("tip advance without approved task must fail")
	}
	n.Tasks = []TaskState{{ID: "alpha", State: TaskApproved, Candidate: newTip}}
	if err := w.Save(n); err != nil {
		t.Fatalf("publish evidence should authorize tip advance: %v", err)
	}
	changedBaseline := w.Snapshot()
	changedBaseline.Revision++
	changedBaseline.CurrentOperation.RunActiveAtIntentMs++
	if err := w.Save(changedBaseline); err == nil {
		t.Fatal("intent active-time baseline must be immutable")
	}

	accounted := w.Snapshot()
	accounted.Revision++
	accounted.RecoveryAccountedSeq = 1
	if err := w.Save(accounted); err != nil {
		t.Fatalf("recovery accounting save: %v", err)
	}
	decreased := w.Snapshot()
	decreased.Revision++
	decreased.RecoveryAccountedSeq = 0
	if err := w.Save(decreased); err == nil {
		t.Fatal("recovery accounting sequence must not regress")
	}
	ahead := w.Snapshot()
	ahead.Revision++
	ahead.RecoveryAccountedSeq = ahead.OpSeqHighWater + 1
	if err := w.Save(ahead); err == nil {
		t.Fatal("recovery accounting sequence must not exceed high-water mark")
	}
}

// TestStateHelperAcquire is re-executed as a separate controller process by
// TestWriterLock. It does nothing unless the helper environment is set.
func TestStateHelperAcquire(t *testing.T) {
	if os.Getenv("DOIT_STATE_HELPER") != "acquire" {
		return
	}
	root := os.Getenv("DOIT_STATE_ROOT")
	runID := os.Getenv("DOIT_STATE_RUN")
	w, err := Acquire(root, runID)
	if err != nil {
		if errors.Is(err, ErrLocked) {
			os.Exit(3)
		}
		fmt.Fprintln(os.Stderr, "helper acquire:", err)
		os.Exit(1)
	}
	w.Close()
	os.Exit(0)
}

func helperAcquire(t *testing.T, root, runID string) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^TestStateHelperAcquire$")
	cmd.Env = append(os.Environ(),
		"DOIT_STATE_HELPER=acquire",
		"DOIT_STATE_ROOT="+root,
		"DOIT_STATE_RUN="+runID,
	)
	out, err := cmd.CombinedOutput()
	if err == nil {
		return 0
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		t.Logf("helper exit %d output: %s", ee.ExitCode(), strings.TrimSpace(string(out)))
		return ee.ExitCode()
	}
	t.Fatalf("helper process failed: %v output: %s", err, out)
	return -1
}

func TestWriterLock(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w1, err := CreateRun(root, testApproval(t, root))
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	runA := w1.RunID()
	runB, err := NewRunID()
	if err != nil {
		t.Fatal(err)
	}

	// A second writer is rejected in-process.
	if _, err := Acquire(root, runA); !errors.Is(err, ErrLocked) {
		t.Fatalf("second in-process writer must be rejected, got %v", err)
	}

	// Separate controller processes are rejected for the same state root,
	// including when targeting a different run.
	if code := helperAcquire(t, root, runA); code != 3 {
		t.Fatalf("second writer for same run exited %d, want locked (3)", code)
	}
	if code := helperAcquire(t, root, runB); code != 3 {
		t.Fatalf("second writer for another run exited %d, want locked (3)", code)
	}

	// The lock inode stays in place across release.
	before, err := os.Stat(LockPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if err := w1.Close(); err != nil {
		t.Fatalf("close writer: %v", err)
	}
	after, err := os.Stat(LockPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, after) {
		t.Fatalf("writer lock inode was not kept in place")
	}

	// A later writer acquires the same lock inode after release.
	if code := helperAcquire(t, root, runA); code != 0 {
		t.Fatalf("writer after release exited %d, want success", code)
	}
	afterAcquire, err := os.Stat(LockPath(root))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(before, afterAcquire) {
		t.Fatalf("reacquired lock is not the same inode")
	}

	// Readers inspect the durable snapshot without the writer lock.
	if snap, err := Load(root, runA); err != nil || snap.Revision != 1 {
		t.Fatalf("reader load after release: %v %+v", err, snap)
	}

	// Persisted unresolved execution fences new work after reacquisition.
	w2, err := Acquire(root, runA)
	if err != nil {
		t.Fatalf("reacquire: %v", err)
	}
	op := PaidIntent(1, OpDevelop, "alpha", RoleDeveloper, 60000)
	next := w2.Snapshot()
	next.Revision++
	next.CurrentOperation = op
	next.Reservations.DeveloperInvocations = 1
	next.Reservations.DeveloperAttempts = map[string]int{"alpha": 1}
	if err := w2.Save(next); err != nil {
		t.Fatalf("persist intent: %v", err)
	}
	if err := w2.Close(); err != nil {
		t.Fatal(err)
	}
	if err := CheckLaunchAllowed(root); !errors.Is(err, ErrFenced) {
		t.Fatalf("unresolved execution must fence after release, got %v", err)
	}
	w3, err := Acquire(root, runA)
	if err != nil {
		t.Fatalf("reacquire with unresolved execution: %v", err)
	}
	defer w3.Close()
	if err := CheckLaunchAllowed(root); !errors.Is(err, ErrFenced) {
		t.Fatalf("fence must persist after reacquisition, got %v", err)
	}
	// The durable snapshot stays readable while the fence holds.
	r, err := Load(root, runA)
	if err != nil {
		t.Fatalf("reader load under fence: %v", err)
	}
	if r.CurrentOperation == nil || r.CurrentOperation.Seq != 1 {
		t.Fatalf("durable intent was not retained under fence")
	}
}
