package state

// Cycle-2 reproduction tests. Each test asserts the corrected contract and
// fails against the pre-fix implementation exactly as diagnosed.

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// F1: every parent directory that gains a new directory entry during
// state-root creation is synchronized, including intermediate components of
// a nonexistent state root. No usable writer returns until the required
// synchronization steps succeed.
func TestDirectoryCreationDurability(t *testing.T) {
	base := t.TempDir()
	root, err := CanonicalRoot(filepath.Join(base, "a", "b", "c"))
	if err != nil {
		t.Fatal(err)
	}
	appr := testApproval(t, root)

	// A failure synchronizing a middle parent must fail the whole creation
	// instead of returning a writer over non-durable entries.
	middle := filepath.Dir(filepath.Dir(root))
	failMiddle := FileHooks{
		SyncDir: func(f *os.File) error {
			if f.Name() == middle {
				return errors.New("injected middle sync failure")
			}
			return f.Sync()
		},
	}
	if _, err := CreateRunWithHooks(root, appr, failMiddle); err == nil {
		t.Fatalf("CreateRun must fail when a new parent entry cannot be synchronized")
	}
	// A failed creation rolls its new entries back instead of leaving
	// unverified directories behind for the next attempt to inherit.
	if _, err := os.Lstat(filepath.Join(base, "a")); !os.IsNotExist(err) {
		t.Fatalf("failed creation left unverified entries behind")
	}

	// Success synchronizes every new parent before the writer is usable.
	var synced []string
	spy := FileHooks{
		SyncDir: func(f *os.File) error {
			synced = append(synced, f.Name())
			return f.Sync()
		},
	}
	w, err := CreateRunWithHooks(root, appr, spy)
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	defer w.Close()
	canonBase := filepath.Dir(filepath.Dir(filepath.Dir(root)))
	for _, want := range []string{
		canonBase,
		filepath.Join(canonBase, "a"),
		filepath.Join(canonBase, "a", "b"),
		root,
		filepath.Join(root, "runs"),
		RunDir(root, w.RunID()),
	} {
		found := false
		for _, name := range synced {
			if name == want {
				found = true
				break
			}
		}
		if !found {
			t.Fatalf("new parent entry %s was not synchronized (saw %v)", want, synced)
		}
	}
	next := w.Snapshot()
	next.Revision++
	next.RunStatus = RunRunning
	if err := w.Save(next); err != nil {
		t.Fatalf("usable writer must persist after durable creation: %v", err)
	}
	if got, err := Load(root, w.RunID()); err != nil || got.Revision != 2 {
		t.Fatalf("durable creation did not persist: %v %+v", err, got)
	}
}

// F2: same-sequence operation updates must not change the task associated
// with an existing reservation. A paid operation stays bound to the task
// and role for which its reservation was persisted.
func TestOperationTaskBinding(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := CreateRun(root, testApproval(t, root))
	if err != nil {
		t.Fatalf("create run: %v", err)
	}
	defer w.Close()

	next := w.Snapshot()
	next.Revision++
	next.CurrentOperation = PaidIntent(3, OpDevelop, "alpha", RoleDeveloper, 1000)
	next.Reservations.DeveloperInvocations++
	if next.Reservations.DeveloperAttempts == nil {
		next.Reservations.DeveloperAttempts = map[string]int{}
	}
	next.Reservations.DeveloperAttempts["alpha"]++
	if err := w.Save(next); err != nil {
		t.Fatalf("persist intent: %v", err)
	}

	// Reassigning the reservation to another task must fail.
	reassigned := w.Snapshot()
	reassigned.Revision++
	reassigned.CurrentOperation.TaskID = "beta"
	if err := w.Save(reassigned); err == nil {
		t.Fatalf("alpha-to-beta task reassignment was accepted")
	}

	// The persisted reservation is untouched by the rejected update.
	got, err := Load(root, w.RunID())
	if err != nil {
		t.Fatal(err)
	}
	if got.CurrentOperation == nil || got.CurrentOperation.TaskID != "alpha" {
		t.Fatalf("durable intent was disturbed: %+v", got.CurrentOperation)
	}
	if got.Reservations.DeveloperAttempts["alpha"] != 1 {
		t.Fatalf("durable reservation was disturbed: %+v", got.Reservations)
	}
	if _, ok := got.Reservations.DeveloperAttempts["beta"]; ok {
		t.Fatalf("rejected task gained a reservation: %+v", got.Reservations)
	}
}

// F6: the run persists a monotonic per-run operation sequence high-water
// mark. Reused sequences are rejected when creating new intents, including
// after clearing a completed operation. A retry involving the same
// candidate has its own operation identity and result evidence; it must
// not piggyback on an earlier successful result.
func TestOperationSequenceReuse(t *testing.T) {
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
	candidate := strings.Repeat("ab", 20)

	next := w.Snapshot()
	next.Revision++
	next.CurrentOperation = &Operation{Seq: 3, Kind: OpPublish, TaskID: "alpha",
		State: OpIntended, Candidate: candidate}
	if err := w.Save(next); err != nil {
		t.Fatalf("persist intent: %v", err)
	}
	outcome := Result{Version: 1, Seq: 3, RunID: runID, Kind: OpPublish, TaskID: "alpha",
		Passed: true, Cleanup: CleanupConfirmed, Candidate: candidate}
	if err := w.StoreResult(outcome); err != nil {
		t.Fatalf("store result: %v", err)
	}
	done := w.Snapshot()
	done.Revision++
	done.CurrentOperation.State = OpCompleted
	done.CurrentOperation.Cleanup = CleanupConfirmed
	done.ResultRefs = []uint64{3}
	if err := w.Save(done); err != nil {
		t.Fatalf("complete with matching evidence: %v", err)
	}
	cleared := w.Snapshot()
	cleared.Revision++
	cleared.CurrentOperation = nil
	if err := w.Save(cleared); err != nil {
		t.Fatalf("clear completed operation: %v", err)
	}
	if err := CheckLaunchAllowed(root); err != nil {
		t.Fatalf("resolved run must allow launch: %v", err)
	}

	// Reusing the earlier sequence would piggyback on its successful
	// result without fresh evidence: reject it.
	reuse := w.Snapshot()
	reuse.Revision++
	reuse.CurrentOperation = &Operation{Seq: 3, Kind: OpPublish, TaskID: "alpha",
		State: OpIntended, Candidate: candidate}
	if err := w.Save(reuse); err == nil {
		t.Fatalf("reused operation sequence was accepted")
	}

	// A retry for the same candidate uses a new identity and new evidence.
	retry := w.Snapshot()
	retry.Revision++
	retry.CurrentOperation = &Operation{Seq: 4, Kind: OpPublish, TaskID: "alpha",
		State: OpIntended, Candidate: candidate}
	if err := w.Save(retry); err != nil {
		t.Fatalf("retry with a new operation identity was rejected: %v", err)
	}
	fresh := Result{Version: 1, Seq: 4, RunID: runID, Kind: OpPublish, TaskID: "alpha",
		Passed: true, Cleanup: CleanupConfirmed, Candidate: candidate}
	if err := w.StoreResult(fresh); err != nil {
		t.Fatalf("store retry result: %v", err)
	}
	complete := w.Snapshot()
	complete.Revision++
	complete.CurrentOperation.State = OpCompleted
	complete.CurrentOperation.Cleanup = CleanupConfirmed
	complete.ResultRefs = []uint64{3, 4}
	if err := w.Save(complete); err != nil {
		t.Fatalf("complete retry with fresh evidence was rejected: %v", err)
	}
	if err := CheckLaunchAllowed(root); err != nil {
		t.Fatalf("retry with matching evidence must lift the fence: %v", err)
	}
}

// F1 continued: two cooperating controllers initializing the same state
// root. The loser pauses mid-creation at a parent sync with a new entry
// left unsynchronized; the winner must still establish the required
// durability for the whole chain before returning a usable writer, and the
// loser must be rejected once the winner holds the lock.
func TestConcurrentRootInitialization(t *testing.T) {
	canonBase, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root := filepath.Join(canonBase, "r")
	appr := testApproval(t, root)

	paused := make(chan string, 1)
	release := make(chan struct{})
	var once sync.Once
	hookA := FileHooks{
		SyncDir: func(f *os.File) error {
			if f.Name() == canonBase {
				once.Do(func() {
					paused <- f.Name()
					<-release
				})
			}
			return f.Sync()
		},
	}
	var mu sync.Mutex
	var syncedB []string
	hookB := FileHooks{
		SyncDir: func(f *os.File) error {
			mu.Lock()
			syncedB = append(syncedB, f.Name())
			mu.Unlock()
			return f.Sync()
		},
	}

	aErr := make(chan error, 1)
	go func() {
		_, err := CreateRunWithHooks(root, appr, hookA)
		aErr <- err
	}()
	select {
	case <-paused:
	case <-time.After(30 * time.Second):
		t.Fatalf("first creator never reached the paused parent sync")
	}

	// The second creator races the paused first creator. It must establish
	// the full chain durability itself; it must not return a writer that
	// inherits the unsynchronized entry.
	wB, err := CreateRunWithHooks(root, appr, hookB)
	if err != nil {
		t.Fatalf("second creator must establish durability itself, got %v", err)
	}
	mu.Lock()
	found := false
	for _, name := range syncedB {
		if name == canonBase {
			found = true
			break
		}
	}
	saw := append([]string{}, syncedB...)
	mu.Unlock()
	if !found {
		t.Fatalf("winner did not synchronize the raced parent entry (saw %v)", saw)
	}
	if !wB.Durable() {
		wB.Close()
		t.Fatalf("winner must report durable state")
	}

	// The paused creator resumes and must lose the lock to the winner.
	close(release)
	if err := <-aErr; !errors.Is(err, ErrLocked) {
		wB.Close()
		t.Fatalf("paused creator must be rejected once the winner holds the lock, got %v", err)
	}
	if got, err := Load(root, wB.RunID()); err != nil || got.Revision != 1 {
		wB.Close()
		t.Fatalf("winner run is not durable: %v %+v", err, got)
	}
	if err := wB.Close(); err != nil {
		t.Fatal(err)
	}
}

// F7: the approved publication contract. A durable publication intent with
// matching durable evidence confirming cleanup allows approval and intent
// removal in one atomic snapshot update, without an intermediate snapshot
// solely to confirm cleanup. An uncertain result prevents finalization
// until explicit reconciliation succeeds.
func TestPublicationFinalization(t *testing.T) {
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
	base := strings.Repeat("ab", 20)
	candidate := strings.Repeat("cd", 20)

	next := w.Snapshot()
	next.Revision++
	next.CurrentOperation = &Operation{Seq: 2, Kind: OpPublish, TaskID: "alpha",
		State: OpIntended, TaskParent: base, Candidate: candidate,
		ExpectedOld: base, ExpectedNew: candidate}
	if err := w.Save(next); err != nil {
		t.Fatalf("persist publication intent: %v", err)
	}
	published := Result{Version: 1, Seq: 2, RunID: runID, Kind: OpPublish, TaskID: "alpha",
		Passed: true, Cleanup: CleanupConfirmed, TaskParent: base, Candidate: candidate}
	if err := w.StoreResult(published); err != nil {
		t.Fatalf("store publication outcome: %v", err)
	}

	// Approval and intent removal in one atomic update, straight from the
	// durable intent: no intermediate snapshot solely to confirm cleanup.
	fin := w.Snapshot()
	fin.Revision++
	fin.CurrentOperation = nil
	fin.ResultRefs = []uint64{2}
	fin.Tasks = []TaskState{{ID: "alpha", State: TaskApproved, Summary: "shipped"}}
	fin.RunStatus = RunCompleted
	if err := w.Save(fin); err != nil {
		t.Fatalf("atomic approval and intent removal was rejected: %v", err)
	}
	got, err := Load(root, runID)
	if err != nil {
		t.Fatal(err)
	}
	if got.CurrentOperation != nil || got.RunStatus != RunCompleted {
		t.Fatalf("finalized run not recorded: %+v", got.CurrentOperation)
	}
	if err := CheckLaunchAllowed(root); err != nil {
		t.Fatalf("finalized run must allow launch: %v", err)
	}

	// An uncertain result prevents finalization until explicit
	// reconciliation succeeds, even with a persisted intent.
	retry := w.Snapshot()
	retry.Revision++
	retry.CurrentOperation = &Operation{Seq: 3, Kind: OpPublish, TaskID: "alpha",
		State: OpIntended, TaskParent: base, Candidate: candidate,
		ExpectedOld: candidate, ExpectedNew: candidate}
	if err := w.Save(retry); err != nil {
		t.Fatalf("persist retry intent: %v", err)
	}
	uncertain := Result{Version: 1, Seq: 3, RunID: runID, Kind: OpPublish, TaskID: "alpha",
		Passed: false, Cleanup: CleanupUncertain, CleanupDetail: "ref state unknown",
		TaskParent: base, Candidate: candidate}
	if err := w.StoreResult(uncertain); err != nil {
		t.Fatalf("store uncertain outcome: %v", err)
	}
	hold := w.Snapshot()
	hold.Revision++
	hold.CurrentOperation.State = OpCompleted
	hold.CurrentOperation.Cleanup = CleanupUncertain
	hold.CurrentOperation.CleanupDetail = "ref state unknown"
	hold.ResultRefs = []uint64{2, 3}
	if err := w.Save(hold); err != nil {
		t.Fatalf("completion preserving uncertain cleanup was rejected: %v", err)
	}
	rush := w.Snapshot()
	rush.Revision++
	rush.CurrentOperation = nil
	if err := w.Save(rush); err == nil {
		t.Fatalf("finalization with an uncertain result was accepted")
	}
	if err := CheckLaunchAllowed(root); !errors.Is(err, ErrFenced) {
		t.Fatalf("uncertain result must keep the fence, got %v", err)
	}
	if err := w.ReconcileOperation(3, "ref verified, group empty"); err != nil {
		t.Fatalf("explicit reconciliation was rejected: %v", err)
	}
	clear := w.Snapshot()
	clear.Revision++
	clear.CurrentOperation = nil
	if err := w.Save(clear); err != nil {
		t.Fatalf("finalization after explicit reconciliation was rejected: %v", err)
	}
	if err := CheckLaunchAllowed(root); err != nil {
		t.Fatalf("reconciled run must allow launch: %v", err)
	}
}
