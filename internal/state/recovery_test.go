package state

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRootInitializationBelowTraversalOnlyAncestor(t *testing.T) {
	base, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	ancestor := filepath.Join(base, "traversal")
	parent := filepath.Join(ancestor, "writable")
	root := filepath.Join(parent, "state")
	if err := os.MkdirAll(parent, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(ancestor, 0o100); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Chmod(ancestor, 0o700); err != nil {
			t.Error(err)
		}
	})
	if f, err := os.Open(ancestor); err == nil {
		f.Close()
		t.Skip("test user can read the traversal-only directory")
	} else if !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}

	injected := errors.New("paused creator failed to sync the root entry")
	reached := make(chan struct{})
	release := make(chan struct{})
	finished := make(chan error, 1)
	var firstReleased bool
	defer func() {
		if !firstReleased {
			close(release)
			<-finished
		}
	}()
	approval := testApproval(t, root)
	go func() {
		w, err := CreateRunWithHooks(root, approval, FileHooks{
			SyncDir: func(f *os.File) error {
				if f.Name() == parent {
					close(reached)
					<-release
					return injected
				}
				return f.Sync()
			},
		})
		if w != nil {
			w.Close()
		}
		finished <- err
	}()
	select {
	case <-reached:
	case <-time.After(5 * time.Second):
		t.Fatal("first creator did not reach the parent sync")
	}

	var syncedParent bool
	winner, err := CreateRunWithHooks(root, approval, FileHooks{
		SyncDir: func(f *os.File) error {
			if f.Name() == parent {
				syncedParent = true
			}
			return f.Sync()
		},
	})
	if err != nil {
		t.Fatalf("create below traversal-only ancestor: %v", err)
	}
	defer winner.Close()
	close(release)
	firstReleased = true
	if err := <-finished; !errors.Is(err, injected) {
		t.Fatalf("first creator did not surface the sync failure: %v", err)
	}
	if !syncedParent || !winner.Durable() {
		t.Fatal("winning creator did not synchronize the inherited root entry")
	}
	if _, err := Acquire(root, winner.RunID()); !errors.Is(err, ErrLocked) {
		t.Fatalf("rollback disturbed the winning writer lock: %v", err)
	}
	if _, err := Load(root, winner.RunID()); err != nil {
		t.Fatalf("rollback disturbed the winning run: %v", err)
	}
}

func TestFailedReconciliationFencesOtherWriter(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	approval := testApproval(t, root)
	other, err := CreateRun(root, approval)
	if err != nil {
		t.Fatal(err)
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}
	source, err := CreateRun(root, approval)
	if err != nil {
		t.Fatal(err)
	}
	defer source.Close()
	mustSave(t, source, func(s *Snapshot) {
		s.CurrentOperation = &Operation{Seq: 1, Kind: OpVerify, TaskID: "alpha", State: OpIntended}
	})
	if err := source.StoreResult(Result{
		Version: 1, Seq: 1, RunID: source.RunID(), Kind: OpVerify, TaskID: "alpha", Cleanup: CleanupUncertain,
	}); err != nil {
		t.Fatal(err)
	}
	mustSave(t, source, func(s *Snapshot) {
		s.CurrentOperation.State = OpCompleted
		s.CurrentOperation.Cleanup = CleanupUncertain
		s.ResultRefs = []uint64{1}
	})
	injected := errors.New("source run directory sync failed")
	failSourceSync := func(f *os.File) error {
		if f.Name() == RunDir(root, source.RunID()) {
			return injected
		}
		return f.Sync()
	}
	source.Hooks.SyncDir = failSourceSync
	if err := source.ReconcileOperation(1, "operator verified group exit"); !errors.Is(err, ErrMaybeVisible) {
		t.Fatalf("reconciliation did not report uncertain durability: %v", err)
	}
	if err := source.CheckLaunchAllowed(); !errors.Is(err, ErrFenced) {
		t.Fatalf("source writer trusted its unconfirmed write: %v", err)
	}
	if err := source.Close(); err != nil {
		t.Fatal(err)
	}

	visible, err := Load(root, source.RunID())
	if err != nil || visible.HasUnresolvedExecution() {
		t.Fatalf("expected the reconciled snapshot to be visible before durability was established: %v", err)
	}
	replacement, err := Acquire(root, other.RunID())
	if err != nil {
		t.Fatal(err)
	}
	defer replacement.Close()
	replacement.Hooks.SyncDir = failSourceSync
	if err := replacement.CheckLaunchAllowed(); !errors.Is(err, ErrFenced) || !errors.Is(err, injected) {
		t.Fatalf("different-run writer bypassed the source run's durability failure: %v", err)
	}
	replacement.Hooks.SyncDir = nil
	if err := replacement.CheckLaunchAllowed(); err != nil {
		t.Fatalf("successful synchronization did not lift the fence: %v", err)
	}
	outcome, err := LoadResult(root, source.RunID(), 1)
	if err != nil || outcome.Cleanup != CleanupUncertain {
		t.Fatalf("reconciliation changed the immutable result: %+v, %v", outcome, err)
	}
}

func TestPaidOperationLifecycleIsMonotonic(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := CreateRun(root, testApproval(t, root))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	reserve := func(s *Snapshot, seq uint64) {
		s.CurrentOperation = PaidIntent(seq, OpDevelop, "alpha", RoleDeveloper, 1000)
		s.Reservations.DeveloperInvocations++
		s.Reservations.DeveloperAttempts["alpha"]++
	}
	reject := func(w *Writer, msg string, mutate func(*Snapshot)) {
		t.Helper()
		next := w.Snapshot()
		next.Revision++
		mutate(&next)
		if err := w.Save(next); err == nil || !strings.Contains(err.Error(), msg) {
			t.Fatalf("expected %q, got %v", msg, err)
		}
	}
	storeOutcome := func(w *Writer, seq uint64) {
		t.Helper()
		if err := w.StoreResult(Result{
			Version: 1, Seq: seq, RunID: w.RunID(), Kind: OpDevelop, TaskID: "alpha", Cleanup: CleanupConfirmed,
		}); err != nil {
			t.Fatal(err)
		}
	}
	complete := func(s *Snapshot, refs ...uint64) {
		s.CurrentOperation.State = OpCompleted
		s.CurrentOperation.Cleanup = CleanupConfirmed
		s.ResultRefs = refs
	}

	mustSave(t, w, func(s *Snapshot) { reserve(s, 1) })
	mustSave(t, w, func(s *Snapshot) {
		s.CurrentOperation.State = OpStarted
		s.CurrentOperation.PID = 1234
	})
	storeOutcome(w, 1)
	mustSave(t, w, func(s *Snapshot) { complete(s, 1) })
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	reopened, err := Acquire(root, w.RunID())
	if err != nil {
		t.Fatal(err)
	}
	defer reopened.Close()
	for _, earlier := range []string{OpIntended, OpStarted} {
		reject(reopened, "cannot move from completed back to "+earlier, func(s *Snapshot) {
			s.CurrentOperation.State = earlier
			s.CurrentOperation.Cleanup = ""
		})
	}
	mustSave(t, reopened, func(s *Snapshot) { s.RunStatus = RunRunning })
	mustSave(t, reopened, func(s *Snapshot) { s.CurrentOperation = nil })
	reject(reopened, "was already used", func(s *Snapshot) { reserve(s, 1) })
	reject(reopened, "must begin as intended", func(s *Snapshot) {
		reserve(s, 2)
		s.CurrentOperation.State = OpStarted
	})
	reject(reopened, "must reserve exactly one", func(s *Snapshot) {
		s.CurrentOperation = PaidIntent(2, OpDevelop, "alpha", RoleDeveloper, 1000)
	})
	mustSave(t, reopened, func(s *Snapshot) { reserve(s, 2) })
	reject(reopened, "requires its result artifact", func(s *Snapshot) { complete(s, 1) })
	storeOutcome(reopened, 2)
	// A process can finish before its identity is recorded, or fail to launch.
	// A matching outcome permits intended -> completed without a started write.
	got := mustSave(t, reopened, func(s *Snapshot) { complete(s, 1, 2) })
	if got.Reservations.DeveloperInvocations != 2 || got.Reservations.DeveloperAttempts["alpha"] != 2 {
		t.Fatalf("retry reservations were not retained: %+v", got.Reservations)
	}
	mustSave(t, reopened, func(s *Snapshot) { reserve(s, 3) })
	mustSave(t, reopened, func(s *Snapshot) { s.CurrentOperation.State = OpStarted })
	reject(reopened, "cannot move from started back to intended", func(s *Snapshot) {
		s.CurrentOperation.State = OpIntended
	})
}
