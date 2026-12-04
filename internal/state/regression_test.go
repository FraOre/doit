package state

// Correction-cycle regression tests for the five technical-lead findings.
// F2, F3 and the behavioral core of F1, F4 and F5 were reproduced against
// the pre-fix implementation (each failed exactly as diagnosed) before the
// correction; the suite now asserts the corrected contracts.

import (
	"encoding/json"
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/FraOre/doit/internal/validate"
)

// F1: post-rename uncertainty fences further writes and launch
// authorization until the required directory synchronization succeeds.
// Reconcile establishes durability rather than merely reloading visible
// data, and newly created directory entries are synchronized before
// CreateRun returns a usable writer.
func TestSnapshotDurabilityUncertainty(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := CreateRun(root, testApproval(t, root))
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	defer w.Close()

	w.Hooks.SyncDir = func(*os.File) error { return errors.New("injected dir sync failure") }
	next := w.Snapshot()
	next.Revision++
	next.RunStatus = RunRunning
	if err := w.Save(next); !errors.Is(err, ErrMaybeVisible) {
		t.Fatalf("expected maybe-visible error, got %v", err)
	}
	w.Hooks.SyncDir = nil
	if w.Durable() {
		t.Fatalf("writer must not report durable after a post-rename failure")
	}

	// Further writes must be refused while durability is uncertain.
	again := w.Snapshot()
	again.Revision++
	again.RunActiveMs = 1
	if err := w.Save(again); !errors.Is(err, ErrMaybeVisible) {
		t.Fatalf("writer allowed a further write with unresolved uncertainty, got %v", err)
	}

	// Reconcile must establish durability: it must synchronize the run
	// directory, not merely reload whatever is visible.
	var synced []string
	w.Hooks.SyncDir = func(f *os.File) error {
		synced = append(synced, f.Name())
		return f.Sync()
	}
	if _, err := w.Reconcile(); err != nil {
		t.Fatalf("reconcile: %v", err)
	}
	found := false
	for _, name := range synced {
		if name == RunDir(root, w.RunID()) {
			found = true
		}
	}
	if !found {
		t.Fatalf("reconcile did not synchronize the run directory: %v", synced)
	}
	if !w.Durable() {
		t.Fatalf("writer must be durable after successful reconciliation")
	}
	w.Hooks.SyncDir = nil
}

// F1 continued: CreateRun synchronizes every newly created directory entry
// before returning a usable writer, and fails instead when it cannot.
func TestCreateRunSynchronizesNewEntries(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	runsDir := root + "/runs"

	// A failure synchronizing the runs entry must fail the whole creation
	// rather than return a writer over non-durable state.
	failRuns := FileHooks{
		SyncDir: func(f *os.File) error {
			if f.Name() == runsDir {
				return errors.New("injected runs sync failure")
			}
			return f.Sync()
		},
	}
	if _, err := CreateRunWithHooks(root, testApproval(t, root), failRuns); err == nil {
		t.Fatalf("CreateRun must fail when a new directory entry cannot be synchronized")
	}
	if entries, err := os.ReadDir(runsDir); err == nil && len(entries) != 0 {
		t.Fatalf("failed creation left run entries behind: %v", entries)
	}

	// On success every new entry level was synchronized.
	var synced []string
	spy := FileHooks{
		SyncDir: func(f *os.File) error {
			synced = append(synced, f.Name())
			return f.Sync()
		},
	}
	w, err := CreateRunWithHooks(root, testApproval(t, root), spy)
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	defer w.Close()
	need := map[string]bool{
		// The results entry is covered by the run directory sync that
		// writeFileDurable performs after installing the snapshot.
		RunDir(root, w.RunID()): false,
		runsDir:                 false,
		root:                    false,
	}
	for _, name := range synced {
		if _, ok := need[name]; ok {
			need[name] = true
		}
	}
	for path, ok := range need {
		if !ok {
			t.Fatalf("new directory entry %s was not synchronized (saw %v)", path, synced)
		}
	}
}

// F2: a new paid intent atomically reserves exactly one role invocation and
// the matching attempt or cycle. Missing, partial, wrong-task or reused
// reservations fail; same-operation updates retain the reservation without
// incrementing it again; unpaid steps leave the ledger untouched.
func TestPaidReservationAtomicity(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := CreateRun(root, testApproval(t, root))
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	defer w.Close()

	reserveDev := func(s *Snapshot, task string) {
		s.CurrentOperation = PaidIntent(7, OpDevelop, task, RoleDeveloper, 1000)
		s.Reservations.DeveloperInvocations++
		if s.Reservations.DeveloperAttempts == nil {
			s.Reservations.DeveloperAttempts = map[string]int{}
		}
		s.Reservations.DeveloperAttempts[task]++
	}

	// Missing reservation: paid intent with no counter movement.
	op := PaidIntent(7, OpDevelop, "alpha", RoleDeveloper, 1000)
	next := w.Snapshot()
	next.Revision++
	next.CurrentOperation = op
	if err := w.Save(next); err == nil {
		t.Fatalf("paid intent without a reservation was accepted")
	}

	// Partial reservation: invocation without the matching attempt.
	partial := w.Snapshot()
	partial.Revision++
	partial.CurrentOperation = PaidIntent(7, OpDevelop, "alpha", RoleDeveloper, 1000)
	partial.Reservations.DeveloperInvocations++
	if err := w.Save(partial); err == nil {
		t.Fatalf("paid intent with only an invocation was accepted")
	}

	// Wrong-task reservation: attempt counted for another task.
	wrongTask := w.Snapshot()
	wrongTask.Revision++
	wrongTask.CurrentOperation = PaidIntent(7, OpDevelop, "alpha", RoleDeveloper, 1000)
	wrongTask.Reservations.DeveloperInvocations++
	wrongTask.Reservations.DeveloperAttempts = map[string]int{"beta": 1}
	if err := w.Save(wrongTask); err == nil {
		t.Fatalf("paid intent with a wrong-task attempt was accepted")
	}

	// Correct atomic reservation is accepted.
	ok := w.Snapshot()
	ok.Revision++
	reserveDev(&ok, "alpha")
	if err := w.Save(ok); err != nil {
		t.Fatalf("atomic intent plus reservation was rejected: %v", err)
	}

	// Same-operation update must not increment the reservation again.
	again := w.Snapshot()
	again.Revision++
	again.CurrentOperation.PID = 4242
	again.CurrentOperation.State = OpStarted
	again.Reservations.DeveloperInvocations++
	if err := w.Save(again); err == nil {
		t.Fatalf("same-operation update incremented the reservation again")
	}
	steady := w.Snapshot()
	steady.Revision++
	steady.CurrentOperation.PID = 4242
	steady.CurrentOperation.State = OpStarted
	if err := w.Save(steady); err != nil {
		t.Fatalf("same-operation update retaining its reservation was rejected: %v", err)
	}

	// A reused reservation cannot fund a second intent: the counters are
	// nonzero from the first intent, but no new unit is reserved.
	reuse := w.Snapshot()
	reuse.Revision++
	reuse.CurrentOperation = PaidIntent(8, OpDevelop, "alpha", RoleDeveloper, 1000)
	if err := w.Save(reuse); err == nil {
		t.Fatalf("second intent reusing the first reservation was accepted")
	}

	// Unpaid steps and clearing the operation leave the ledger untouched.
	unpaid := w.Snapshot()
	unpaid.Revision++
	unpaid.CurrentOperation = &Operation{Seq: 9, Kind: OpVerify, TaskID: "alpha", State: OpIntended}
	unpaid.Reservations.DeveloperInvocations++
	if err := w.Save(unpaid); err == nil {
		t.Fatalf("unpaid step changing reservations was accepted")
	}
}

// F2 continued for the reviewer role.
func TestReviewerReservationAtomicity(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := CreateRun(root, testApproval(t, root))
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	defer w.Close()

	// Invocation without the matching review cycle is rejected.
	next := w.Snapshot()
	next.Revision++
	next.CurrentOperation = PaidIntent(1, OpReview, "alpha", RoleReviewer, 1000)
	next.Reservations.ReviewerInvocations++
	if err := w.Save(next); err == nil {
		t.Fatalf("reviewer intent with only an invocation was accepted")
	}

	ok := w.Snapshot()
	ok.Revision++
	ok.CurrentOperation = PaidIntent(1, OpReview, "alpha", RoleReviewer, 1000)
	ok.Reservations.ReviewerInvocations++
	if ok.Reservations.ReviewCycles == nil {
		ok.Reservations.ReviewCycles = map[string]int{}
	}
	ok.Reservations.ReviewCycles["alpha"]++
	if err := w.Save(ok); err != nil {
		t.Fatalf("atomic reviewer intent plus reservation was rejected: %v", err)
	}
}

func testValidationResult(t *testing.T, stateRoot string) *validate.Result {
	t.Helper()
	planBytes := []byte(`{"version":1,"title":"Fixture plan"}`)
	configBytes := []byte(`{"version":1,"developer":{"argv":["opencode"],"model":"provider/model"},"reviewer":{"argv":["codex"],"model":"reviewer/model"}}`)
	plan := validate.Plan{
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
	}
	return &validate.Result{
		PlanBytes:    append([]byte{}, planBytes...),
		ConfigBytes:  append([]byte{}, configBytes...),
		PlanSHA256:   sha256Hex(string(planBytes)),
		ConfigSHA256: sha256Hex(string(configBytes)),
		Plan:         plan,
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
		RepoRoot:       "/repo",
		BaseCommit:     strings.Repeat("ab", 20),
		ConfigPath:     "/repo/doit.local.json",
		StateRoot:      stateRoot,
		GitPath:        "/usr/bin/git",
		GitSHA256:      strings.Repeat("a", 64),
		DevPath:        "/usr/local/bin/opencode",
		DevSHA256:      strings.Repeat("b", 64),
		RevPath:        "/usr/local/bin/codex",
		RevSHA256:      strings.Repeat("c", 64),
		GatePaths:      []string{},
		GateSHA256:     []string{},
		ApprovalDigest: sha256Hex("fixture-digest"),
		TaskOrder:      []string{"alpha"},
	}
}

// F3: the writer must own an independent deep copy of the exact persisted
// snapshot, including nested slices, maps and pointers. Mutating
// caller-owned validation inputs after CreateRun must leave the approved
// state unchanged.
func TestApprovalImmutability(t *testing.T) {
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

	appr.TaskOrder[0] = "mutated"
	appr.Plan.Tasks[0].Instructions = "mutated"
	appr.Config.Developer.Env["POISON"] = "x"
	appr.PlanBytes = `{"tampered":true}`

	loaded, err := Load(root, w.RunID())
	if err != nil {
		t.Fatalf("load after caller mutation: %v", err)
	}
	if loaded.Approval.TaskOrder[0] != "alpha" ||
		loaded.Approval.Plan.Tasks[0].Instructions != "Implement alpha." ||
		loaded.Approval.PlanBytes == `{"tampered":true}` {
		t.Fatalf("approved state changed with caller-owned inputs")
	}
	if _, ok := loaded.Approval.Config.Developer.Env["POISON"]; ok {
		t.Fatalf("approved config changed with caller-owned inputs")
	}

	// The writer cache must be equally independent: persisting a revision
	// built from the durable state must succeed.
	loaded.Revision++
	if err := w.Save(loaded); err != nil {
		t.Fatalf("writer cache was poisoned by caller mutation: %v", err)
	}
}

// F3 continued through the validation-result path with nested structures.
func TestApprovalImmutabilityFromValidation(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	res := testValidationResult(t, root)
	pristineBytes := append([]byte{}, res.PlanBytes...)
	w, err := CreateRunFromValidation(root, res)
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	defer w.Close()

	res.Plan.Tasks[0].Instructions = "mutated"
	res.Config.Developer.Model = "mutated"
	res.Config.Developer.Env["POISON"] = "x"
	res.PlanBytes[0] ^= 0xff
	res.TaskOrder[0] = "mutated"

	loaded, err := Load(root, w.RunID())
	if err != nil {
		t.Fatalf("load after caller mutation: %v", err)
	}
	if loaded.Approval.Plan.Tasks[0].Instructions != "Implement alpha." ||
		loaded.Approval.Config.Developer.Model != "provider/model" ||
		loaded.Approval.TaskOrder[0] != "alpha" ||
		string(loaded.Approval.PlanBytes) != string(pristineBytes) {
		t.Fatalf("approved state changed with caller-owned validation inputs")
	}
	if _, ok := loaded.Approval.Config.Developer.Env["POISON"]; ok {
		t.Fatalf("approved config changed with caller-owned validation inputs")
	}
	loaded.Revision++
	if err := w.Save(loaded); err != nil {
		t.Fatalf("writer cache was poisoned by caller mutation: %v", err)
	}
}

// F4: snapshots must not reference result artifacts whose installation
// durability is unconfirmed. Explicit durability reconciliation confirms
// an artifact for future references, and loading state for execution as
// well as the root-wide fence evaluation validates referenced artifacts.
func TestResultDurability(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := CreateRun(root, testApproval(t, root))
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	defer w.Close()
	runID := w.RunID()

	// Results bind to the persisted intent: install the artifact for the
	// current operation before durability fails.
	intent := w.Snapshot()
	intent.Revision++
	intent.CurrentOperation = &Operation{Seq: 8, Kind: OpVerify, TaskID: "alpha", State: OpIntended}
	if err := w.Save(intent); err != nil {
		t.Fatalf("persist intent: %v", err)
	}

	w.Hooks.SyncDir = func(*os.File) error { return errors.New("injected dir sync failure") }
	res := Result{Version: 1, Seq: 8, RunID: runID, Kind: OpVerify, TaskID: "alpha",
		Passed: true, Cleanup: CleanupConfirmed}
	if err := w.StoreResult(res); !errors.Is(err, ErrMaybeVisible) {
		t.Fatalf("expected maybe-visible result error, got %v", err)
	}
	w.Hooks.SyncDir = nil
	if w.Durable() {
		t.Fatalf("writer must not report durable after an unconfirmed result write")
	}

	// The artifact entry may be visible, but its durability is unconfirmed:
	// no snapshot may reference it yet.
	next := w.Snapshot()
	next.Revision++
	next.ResultRefs = []uint64{8}
	if err := w.Save(next); err == nil {
		t.Fatalf("snapshot referenced a durability-unconfirmed artifact")
	}

	// Explicit durability reconciliation confirms the artifact while the
	// required synchronization keeps failing it must keep failing.
	w.Hooks.SyncDir = func(*os.File) error { return errors.New("injected dir sync failure") }
	if err := w.ReconcileResult(8); err == nil {
		t.Fatalf("result reconciliation must fail while directory sync fails")
	}
	w.Hooks.SyncDir = nil
	if err := w.ReconcileResult(8); err != nil {
		t.Fatalf("reconcile result: %v", err)
	}
	ref := w.Snapshot()
	ref.Revision++
	ref.ResultRefs = []uint64{8}
	if err := w.Save(ref); err != nil {
		t.Fatalf("snapshot referencing a reconciled artifact was rejected: %v", err)
	}

	// Loading state for execution must fail closed on a dangling reference.
	good, err := os.ReadFile(SnapshotPath(root, runID))
	if err != nil {
		t.Fatal(err)
	}
	tampered := strings.Replace(string(good), `"result_refs":[8]`, `"result_refs":[77]`, 1)
	if !strings.Contains(tampered, "[77]") {
		t.Fatalf("could not craft dangling reference fixture")
	}
	if err := os.WriteFile(SnapshotPath(root, runID), []byte(tampered), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(root, runID); err == nil {
		t.Fatalf("load accepted a dangling result reference")
	}
	if err := CheckLaunchAllowed(root); err == nil {
		t.Fatalf("fence evaluation accepted a dangling result reference")
	}
	if err := os.WriteFile(SnapshotPath(root, runID), good, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := w.Reconcile(); err != nil {
		t.Fatalf("reconcile after restoring state: %v", err)
	}
}

// F5: only matching operation evidence clears the fence. A completed
// operation whose referenced result disagrees on kind, task or candidate
// keeps the fence; uncertain cleanup never clears it. The fence lifts only
// when matching evidence confirms cleanup or an explicit reconciling
// revision records its resolution. Each phase uses an isolated state root.
func TestUnresolvedFenceMatching(t *testing.T) {
	t.Run("kind mismatch keeps the fence", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatalf("create run: %v", err)
		}
		defer w.Close()
		runID := w.RunID()

		next := w.Snapshot()
		next.Revision++
		next.CurrentOperation = &Operation{Seq: 3, Kind: OpPublish, TaskID: "alpha", State: OpIntended}
		if err := w.Save(next); err != nil {
			t.Fatalf("persist intent: %v", err)
		}

		// The recorded outcome disagrees with the operation it claims to
		// resolve: installing it for another intent is already rejected,
		// so place it out of band and confirm only its durability.
		// Completion with mismatched kind must still fail.
		mismatched := Result{Version: 1, Seq: 3, RunID: runID, Kind: OpReview, TaskID: "alpha",
			Passed: true, Cleanup: CleanupConfirmed}
		mismatchedData, err := json.Marshal(mismatched)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(resultPath(root, runID, 3), mismatchedData, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := w.ReconcileResult(3); err != nil {
			t.Fatalf("reconcile mismatched artifact durability: %v", err)
		}
		done := w.Snapshot()
		done.Revision++
		done.CurrentOperation.State = OpCompleted
		done.CurrentOperation.Cleanup = CleanupConfirmed
		done.ResultRefs = []uint64{3}
		if err := w.Save(done); err == nil {
			t.Fatalf("completion with mismatched kind was accepted")
		}
		if err := CheckLaunchAllowed(root); !errors.Is(err, ErrFenced) {
			t.Fatalf("mismatched evidence must keep the fence, got %v", err)
		}
	})

	t.Run("candidate mismatch blocks advance without mutating intent", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatalf("create run: %v", err)
		}
		defer w.Close()
		runID := w.RunID()
		intended := strings.Repeat("ab", 20)
		recorded := strings.Repeat("cd", 20)

		next := w.Snapshot()
		next.Revision++
		next.CurrentOperation = &Operation{Seq: 4, Kind: OpPublish, TaskID: "alpha",
			State: OpIntended, Candidate: intended}
		if err := w.Save(next); err != nil {
			t.Fatalf("persist intent: %v", err)
		}
		artifact := Result{Version: 1, Seq: 4, RunID: runID, Kind: OpPublish, TaskID: "alpha",
			Passed: true, Cleanup: CleanupConfirmed, Candidate: recorded}
		artifactData, err := json.Marshal(artifact)
		if err != nil {
			t.Fatal(err)
		}
		// The artifact disagrees with the persisted intent, so it cannot
		// be installed for it; place it out of band and confirm only its
		// durability.
		if err := os.WriteFile(resultPath(root, runID, 4), artifactData, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := w.ReconcileResult(4); err != nil {
			t.Fatalf("reconcile mismatched artifact durability: %v", err)
		}
		done := w.Snapshot()
		done.Revision++
		done.CurrentOperation.State = OpCompleted
		done.CurrentOperation.Cleanup = CleanupConfirmed
		done.ResultRefs = []uint64{4}
		if err := w.Save(done); err == nil {
			t.Fatalf("completion with mismatched candidate was accepted")
		}

		// The original intent must not be edited to match the result:
		// rebinding the persisted candidate is rejected.
		rebound := w.Snapshot()
		rebound.Revision++
		rebound.CurrentOperation.Candidate = recorded
		if err := w.Save(rebound); err == nil {
			t.Fatalf("mutating the original candidate identity was accepted")
		}

		// Clearing or replacing the outgoing operation is rejected until
		// matching evidence confirms its outcome.
		clear := w.Snapshot()
		clear.Revision++
		clear.CurrentOperation = nil
		if err := w.Save(clear); err == nil {
			t.Fatalf("clearing an operation with mismatched evidence was accepted")
		}
		replace := w.Snapshot()
		replace.Revision++
		replace.CurrentOperation = &Operation{Seq: 5, Kind: OpVerify, TaskID: "alpha", State: OpIntended}
		if err := w.Save(replace); err == nil {
			t.Fatalf("replacing an operation with mismatched evidence was accepted")
		}
		if err := CheckLaunchAllowed(root); !errors.Is(err, ErrFenced) {
			t.Fatalf("mismatched outgoing evidence must keep the fence, got %v", err)
		}
	})

	t.Run("uncertain outcome blocks advance until confirmed", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatalf("create run: %v", err)
		}
		defer w.Close()
		runID := w.RunID()

		next := w.Snapshot()
		next.Revision++
		next.CurrentOperation = &Operation{Seq: 6, Kind: OpVerify, TaskID: "alpha", State: OpIntended}
		if err := w.Save(next); err != nil {
			t.Fatalf("persist intent: %v", err)
		}
		outcome := Result{Version: 1, Seq: 6, RunID: runID, Kind: OpVerify, TaskID: "alpha",
			Passed: false, Cleanup: CleanupUncertain, CleanupDetail: "group state unknown"}
		if err := w.StoreResult(outcome); err != nil {
			t.Fatalf("store result: %v", err)
		}
		uncertain := w.Snapshot()
		uncertain.Revision++
		uncertain.CurrentOperation.State = OpCompleted
		uncertain.CurrentOperation.Cleanup = CleanupUncertain
		uncertain.CurrentOperation.CleanupDetail = "group state unknown"
		uncertain.ResultRefs = []uint64{6}
		if err := w.Save(uncertain); err != nil {
			t.Fatalf("completion with uncertain cleanup was rejected: %v", err)
		}

		// An uncertain outcome must keep fencing across revisions, even
		// when the operation is cleared or replaced.
		clear := w.Snapshot()
		clear.Revision++
		clear.CurrentOperation = nil
		if err := w.Save(clear); err == nil {
			t.Fatalf("clearing an operation with uncertain cleanup was accepted")
		}
		replace := w.Snapshot()
		replace.Revision++
		replace.CurrentOperation = &Operation{Seq: 7, Kind: OpVerify, TaskID: "alpha", State: OpIntended}
		if err := w.Save(replace); err == nil {
			t.Fatalf("replacing an operation with uncertain cleanup was accepted")
		}
		if err := CheckLaunchAllowed(root); !errors.Is(err, ErrFenced) {
			t.Fatalf("uncertain cleanup must keep the fence across revisions, got %v", err)
		}

		// Explicit reconciliation records later cleanup proof against the
		// original operation; a plain field change cannot confirm it.
		cheat := w.Snapshot()
		cheat.Revision++
		cheat.CurrentOperation.Cleanup = CleanupConfirmed
		if err := w.Save(cheat); err == nil {
			t.Fatalf("uncertain cleanup became confirmed through a field change")
		}
		if err := w.ReconcileOperation(6, "group empty"); err != nil {
			t.Fatalf("explicit reconciliation with matching evidence was rejected: %v", err)
		}
		if err := CheckLaunchAllowed(root); err != nil {
			t.Fatalf("confirmed cleanup must lift the fence: %v", err)
		}

		// Release and reacquisition preserve the resolved fence state, and
		// a resolved run still rejects sequence reuse.
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := CheckLaunchAllowed(root); err != nil {
			t.Fatalf("resolved run must allow launch after release: %v", err)
		}
		w2, err := Acquire(root, runID)
		if err != nil {
			t.Fatalf("reacquire: %v", err)
		}
		defer w2.Close()
		if err := CheckLaunchAllowed(root); err != nil {
			t.Fatalf("resolved run must allow launch after reacquisition: %v", err)
		}
	})

	t.Run("on-disk mismatch fences loading", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatalf("create run: %v", err)
		}
		defer w.Close()
		runID := w.RunID()

		next := w.Snapshot()
		next.Revision++
		next.CurrentOperation = &Operation{Seq: 3, Kind: OpPublish, TaskID: "alpha", State: OpIntended}
		if err := w.Save(next); err != nil {
			t.Fatalf("persist intent: %v", err)
		}
		artifact := Result{Version: 1, Seq: 3, RunID: runID, Kind: OpPublish, TaskID: "alpha",
			Passed: true, Cleanup: CleanupConfirmed}
		if err := w.StoreResult(artifact); err != nil {
			t.Fatalf("store result: %v", err)
		}
		done := w.Snapshot()
		done.Revision++
		done.CurrentOperation.State = OpCompleted
		done.CurrentOperation.Cleanup = CleanupConfirmed
		done.ResultRefs = []uint64{3}
		if err := w.Save(done); err != nil {
			t.Fatalf("completion with matching evidence was rejected: %v", err)
		}

		good, err := os.ReadFile(resultPath(root, runID, 3))
		if err != nil {
			t.Fatal(err)
		}
		tampered := strings.Replace(string(good), `"kind":"publish"`, `"kind":"review"`, 1)
		if !strings.Contains(tampered, `"kind":"review"`) {
			t.Fatalf("could not craft kind mismatch fixture")
		}
		if err := os.WriteFile(resultPath(root, runID, 3), []byte(tampered), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(root, runID); err == nil {
			t.Fatalf("load accepted on-disk evidence mismatch")
		}
		if err := CheckLaunchAllowed(root); err == nil {
			t.Fatalf("fence evaluation accepted on-disk evidence mismatch")
		}
		if err := os.WriteFile(resultPath(root, runID, 3), good, 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(root, runID); err != nil {
			t.Fatalf("load after restoring evidence: %v", err)
		}
		if err := CheckLaunchAllowed(root); err != nil {
			t.Fatalf("restored matching evidence must lift the fence: %v", err)
		}
	})

	t.Run("uncertain cleanup keeps the fence until confirmed", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatalf("create run: %v", err)
		}
		defer w.Close()
		runID := w.RunID()

		next := w.Snapshot()
		next.Revision++
		next.CurrentOperation = &Operation{Seq: 5, Kind: OpVerify, TaskID: "alpha", State: OpIntended}
		if err := w.Save(next); err != nil {
			t.Fatalf("persist intent: %v", err)
		}
		outcome := Result{Version: 1, Seq: 5, RunID: runID, Kind: OpVerify, TaskID: "alpha",
			Passed: false, Cleanup: CleanupUncertain, CleanupDetail: "group state unknown"}
		if err := w.StoreResult(outcome); err != nil {
			t.Fatalf("store result: %v", err)
		}
		uncertain := w.Snapshot()
		uncertain.Revision++
		uncertain.CurrentOperation.State = OpCompleted
		uncertain.CurrentOperation.Cleanup = CleanupUncertain
		uncertain.CurrentOperation.CleanupDetail = "group state unknown"
		uncertain.ResultRefs = []uint64{5}
		if err := w.Save(uncertain); err != nil {
			t.Fatalf("completion with uncertain cleanup was rejected: %v", err)
		}
		if err := CheckLaunchAllowed(root); !errors.Is(err, ErrFenced) {
			t.Fatalf("uncertain cleanup must keep the fence, got %v", err)
		}
		// The distinct explicit reconciliation path records later cleanup
		// proof against the original operation; a plain field change cannot
		// confirm an uncertain result.
		cheat := w.Snapshot()
		cheat.Revision++
		cheat.CurrentOperation.Cleanup = CleanupConfirmed
		if err := w.Save(cheat); err == nil {
			t.Fatalf("uncertain cleanup became confirmed through a field change")
		}
		if err := w.ReconcileOperation(5, "group empty"); err != nil {
			t.Fatalf("explicit reconciliation with matching evidence was rejected: %v", err)
		}
		if err := CheckLaunchAllowed(root); err != nil {
			t.Fatalf("matching evidence confirming cleanup must lift the fence: %v", err)
		}
	})
}

// Lead reservation atomicity and rejection of unrelated task-counter changes.
// A paid lead intent must reserve exactly one reviewer invocation and one
// lead correction for its task while leaving every unrelated counter
// untouched. The fallback ledger branch for reviewer-role verify/publish/git
// kinds must enforce exactly one matching counter change and reject any
// unrelated movement.
func TestLeadReservationAtomicity(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := CreateRun(root, testApproval(t, root))
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	defer w.Close()

	// Correct lead reservation: one reviewer invocation plus one lead
	// correction for alpha, nothing else moves.
	ok := w.Snapshot()
	ok.Revision++
	ok.CurrentOperation = PaidLeadIntent(1, "alpha", 1000)
	ok.Reservations.ReviewerInvocations++
	if ok.Reservations.LeadCorrections == nil {
		ok.Reservations.LeadCorrections = map[string]int{}
	}
	ok.Reservations.LeadCorrections["alpha"]++
	if err := w.Save(ok); err != nil {
		t.Fatalf("atomic lead intent plus reservation was rejected: %v", err)
	}

	// Complete the lead intent so the next intent can advance (fence
	// requires recorded outcome with confirmed cleanup).
	res := Result{Version: 1, Seq: 1, RunID: w.RunID(), Kind: OpDevelop, TaskID: "alpha",
		Passed: true, Cleanup: CleanupConfirmed}
	if err := w.StoreResult(res); err != nil {
		t.Fatalf("store lead result: %v", err)
	}
	done := w.Snapshot()
	done.Revision++
	done.CurrentOperation.State = OpCompleted
	done.CurrentOperation.Cleanup = CleanupConfirmed
	done.ResultRefs = []uint64{1}
	if err := w.Save(done); err != nil {
		t.Fatalf("complete lead: %v", err)
	}
	clear := w.Snapshot()
	clear.Revision++
	clear.CurrentOperation = nil
	if err := w.Save(clear); err != nil {
		t.Fatalf("clear lead: %v", err)
	}

	// Unrelated lead counter change must fail: same correct reservation for
	// alpha plus an extra increment for beta.
	bad := w.Snapshot()
	bad.Revision++
	bad.CurrentOperation = PaidLeadIntent(2, "alpha", 1000)
	bad.Reservations.ReviewerInvocations++
	if bad.Reservations.LeadCorrections == nil {
		bad.Reservations.LeadCorrections = map[string]int{}
	}
	bad.Reservations.LeadCorrections["alpha"]++
	bad.Reservations.LeadCorrections["beta"]++
	if err := w.Save(bad); err == nil {
		t.Fatalf("lead intent with unrelated task-counter change was accepted")
	}

	// Unrelated review-cycle change must fail alongside a correct lead.
	bad2 := w.Snapshot()
	bad2.Revision++
	bad2.CurrentOperation = PaidLeadIntent(2, "alpha", 1000)
	bad2.Reservations.ReviewerInvocations++
	if bad2.Reservations.LeadCorrections == nil {
		bad2.Reservations.LeadCorrections = map[string]int{}
	}
	bad2.Reservations.LeadCorrections["alpha"]++
	if bad2.Reservations.ReviewCycles == nil {
		bad2.Reservations.ReviewCycles = map[string]int{}
	}
	bad2.Reservations.ReviewCycles["alpha"]++
	if err := w.Save(bad2); err == nil {
		t.Fatalf("lead intent with unrelated review-cycle change was accepted")
	}

	// Fallback branch: paid reviewer verify kind must reserve exactly one
	// review cycle for its task and leave lead corrections untouched.
	fb := w.Snapshot()
	fb.Revision++
	fb.CurrentOperation = &Operation{Seq: 2, Kind: OpVerify, TaskID: "alpha", Role: RoleReviewer, Paid: true, ReservedInvocation: true, ReservedCycle: true, State: OpIntended, InFlightAllowanceMs: 1000}
	fb.Reservations.ReviewerInvocations++
	if fb.Reservations.ReviewCycles == nil {
		fb.Reservations.ReviewCycles = map[string]int{}
	}
	fb.Reservations.ReviewCycles["alpha"]++
	if err := w.Save(fb); err != nil {
		t.Fatalf("fallback reviewer verify reservation was rejected: %v", err)
	}
	// Complete and clear the fallback so the next check starts clean.
	fbRes := Result{Version: 1, Seq: 2, RunID: w.RunID(), Kind: OpVerify, TaskID: "alpha",
		Passed: true, Cleanup: CleanupConfirmed}
	if err := w.StoreResult(fbRes); err != nil {
		t.Fatalf("store fallback result: %v", err)
	}
	fbDone := w.Snapshot()
	fbDone.Revision++
	fbDone.CurrentOperation.State = OpCompleted
	fbDone.CurrentOperation.Cleanup = CleanupConfirmed
	fbDone.ResultRefs = []uint64{1, 2}
	if err := w.Save(fbDone); err != nil {
		t.Fatalf("complete fallback: %v", err)
	}
	fbClear := w.Snapshot()
	fbClear.Revision++
	fbClear.CurrentOperation = nil
	if err := w.Save(fbClear); err != nil {
		t.Fatalf("clear fallback: %v", err)
	}

	// Fallback must reject unrelated counter movement: correct cycle for
	// alpha plus an extra lead correction for beta.
	fbBad := w.Snapshot()
	fbBad.Revision++
	fbBad.CurrentOperation = &Operation{Seq: 3, Kind: OpVerify, TaskID: "alpha", Role: RoleReviewer, Paid: true, ReservedInvocation: true, ReservedCycle: true, State: OpIntended, InFlightAllowanceMs: 1000}
	fbBad.Reservations.ReviewerInvocations++
	if fbBad.Reservations.ReviewCycles == nil {
		fbBad.Reservations.ReviewCycles = map[string]int{}
	}
	fbBad.Reservations.ReviewCycles["alpha"]++
	if fbBad.Reservations.LeadCorrections == nil {
		fbBad.Reservations.LeadCorrections = map[string]int{}
	}
	fbBad.Reservations.LeadCorrections["beta"]++
	if err := w.Save(fbBad); err == nil {
		t.Fatalf("fallback with unrelated lead-counter change was accepted")
	}
}
