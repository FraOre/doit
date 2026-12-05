// Run stores and the writer lifecycle for package state.

package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/FraOre/doit/internal/validate"
)

// Writer holds exclusive execution ownership for a state root. Only one
// writer exists at a time; the lock is acquired before any run identity is
// inspected so a second writer is rejected even when it targets another
// run. The lock file is released on Close but never removed, keeping the
// inode stable across release and recovery.
//
// The writer tracks post-rename durability uncertainty: after a failure
// past the rename step, further writes are refused and Durable reports
// false until reconciliation synchronizes the required directories and
// reloads the durable state. It also tracks which result artifacts have
// confirmed durable installation, and snapshots may reference only those.
type Writer struct {
	root          string
	runID         string
	lock          *os.File
	Hooks         FileHooks
	snap          Snapshot
	snapUncertain bool
	resUncertain  bool
	confirmed     map[uint64]bool
	ownedAfter    uint64
}

// RunID returns the writer's run ID.
func (w *Writer) RunID() string {
	return w.runID
}

// Snapshot returns an isolated copy of the writer's cached snapshot.
func (w *Writer) Snapshot() Snapshot {
	return cloneSnapshot(w.snap)
}

// CheckEvidenceCapacity reports whether the current snapshot can retain the
// requested additional durable evidence without exceeding package limits.
func (w *Writer) CheckEvidenceCapacity(additionalResults, additionalGates, additionalReviews, additionalSessions int) error {
	if w.lock == nil {
		return fmt.Errorf("state: writer is closed")
	}
	for _, n := range []int{additionalResults, additionalGates, additionalReviews, additionalSessions} {
		if n < 0 {
			return fmt.Errorf("state: additional evidence counts must not be negative")
		}
	}
	s := w.snap
	if additionalResults > maxRefs-len(s.ResultRefs) {
		return fmt.Errorf("state: result evidence capacity exhausted")
	}
	if additionalGates > maxHistory-len(s.GateHistory) {
		return fmt.Errorf("state: gate evidence capacity exhausted")
	}
	if additionalReviews > maxHistory-len(s.ReviewHistory) {
		return fmt.Errorf("state: review evidence capacity exhausted")
	}
	if additionalSessions > maxMapEntries-len(s.Sessions) {
		return fmt.Errorf("state: session evidence capacity exhausted")
	}
	return nil
}

func cloneSnapshot(s Snapshot) Snapshot {
	data, err := json.Marshal(s)
	if err != nil {
		return Snapshot{}
	}
	var out Snapshot
	if err := json.Unmarshal(data, &out); err != nil {
		return Snapshot{}
	}
	return out
}

// cloneApproval deep-copies approval inputs, including nested slices, maps
// and pointers, so the writer owns state the caller cannot mutate.
func cloneApproval(a Approval) (Approval, error) {
	data, err := json.Marshal(a)
	if err != nil {
		return Approval{}, fmt.Errorf("state: cannot encode approval inputs: %w", err)
	}
	var out Approval
	if err := json.Unmarshal(data, &out); err != nil {
		return Approval{}, fmt.Errorf("state: cannot copy approval inputs: %w", err)
	}
	return out, nil
}

func openLockFile(root string) (*os.File, error) {
	f, err := os.OpenFile(LockPath(root), os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return nil, fmt.Errorf("state: cannot open writer lock: %w", err)
	}
	// Enforce owner-only permissions on the stable inode we own.
	if err := f.Chmod(0o600); err != nil {
		f.Close()
		return nil, fmt.Errorf("state: cannot secure writer lock: %w", err)
	}
	return f, nil
}

func (w *Writer) closeLock() {
	if w.lock != nil {
		unlockExclusive(w.lock)
		w.lock.Close()
		w.lock = nil
	}
}

// Close releases exclusive ownership. The lock inode is kept in place.
func (w *Writer) Close() error {
	if w.lock == nil {
		return nil
	}
	unlockErr := unlockExclusive(w.lock)
	closeErr := w.lock.Close()
	w.lock = nil
	if unlockErr != nil {
		return fmt.Errorf("state: cannot release writer lock: %w", unlockErr)
	}
	if closeErr != nil {
		return fmt.Errorf("state: cannot close writer lock: %w", closeErr)
	}
	return nil
}

// mkdirAllDurable creates a directory chain, synchronizing every parent
// directory that gains a new entry so the chain survives a crash. Each
// missing component is created one level at a time and its parent is
// synced before continuing; pre-existing directories keep their
// permissions untouched. If any step fails, directories created by this
// call are removed again so a later attempt recreates and synchronizes
// every unverified entry instead of inheriting it.
func mkdirAllDurable(path string, perm os.FileMode, hooks FileHooks) (err error) {
	clean := filepath.Clean(path)
	cur := clean
	var tail []string
	for {
		fi, serr := os.Stat(cur)
		if serr == nil {
			if !fi.IsDir() {
				return fmt.Errorf("state: path component %s is not a directory", cur)
			}
			break
		}
		if !os.IsNotExist(serr) {
			return fmt.Errorf("state: cannot inspect path %s: %w", cur, serr)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return fmt.Errorf("state: cannot create path %s", clean)
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
	var created []string
	defer func() {
		if err != nil {
			for i := len(created) - 1; i >= 0; i-- {
				os.Remove(created[i])
			}
		}
	}()
	for _, comp := range tail {
		child := filepath.Join(cur, comp)
		// Obtain a sync handle before publishing an entry. A cooperating
		// creator cannot leave an unsynced child in a traversal-only parent.
		parentFile, err := os.Open(cur)
		if err != nil {
			return fmt.Errorf("state: cannot open parent directory %s: %w", cur, err)
		}
		if merr := os.Mkdir(child, perm); merr != nil {
			if os.IsExist(merr) {
				if fi, serr := os.Stat(child); serr != nil || !fi.IsDir() {
					parentFile.Close()
					return fmt.Errorf("state: path component %s is not a directory", child)
				}
			} else {
				parentFile.Close()
				return fmt.Errorf("state: cannot create directory %s: %w", child, merr)
			}
		} else {
			created = append(created, child)
			if cerr := os.Chmod(child, perm); cerr != nil {
				parentFile.Close()
				return fmt.Errorf("state: cannot secure directory %s: %w", child, cerr)
			}
		}
		if serr := syncAndCloseDir(parentFile, hooks); serr != nil {
			return fmt.Errorf("state: cannot synchronize parent directory %s: %w", cur, serr)
		}
		cur = child
	}
	return nil
}

// CreateRun durably creates a run directory and its initial snapshot while
// holding the state-root writer lock. The returned writer keeps the lock
// until Close; the caller must not launch work before CreateRun succeeds.
// Every newly created directory entry, including the run entry in the
// runs directory and the runs entry in the state root, is synchronized
// before the usable writer is returned.
func CreateRun(root string, appr Approval) (*Writer, error) {
	return CreateRunWithHooks(root, appr, defaultHooks())
}

// syncRootAncestors establishes durability for entries a concurrent creator
// may have installed. A traversal-only ancestor is a pre-existing boundary:
// mkdirAllDurable opens the parent before creating a child, and creates
// directories readable by the owner. The state root itself must be readable.
func syncRootAncestors(path string, hooks FileHooks) error {
	cur := filepath.Clean(path)
	for {
		f, err := os.Open(cur)
		if err != nil {
			if cur != path && errors.Is(err, os.ErrPermission) {
				return nil
			}
			return fmt.Errorf("state: cannot open directory %s for sync: %w", cur, err)
		}
		if err := syncAndCloseDir(f, hooks); err != nil {
			return fmt.Errorf("state: cannot synchronize directory %s: %w", cur, err)
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil
		}
		cur = parent
	}
}

// CreateRunWithHooks is CreateRun with injectable durability behavior for
// tests proving that new directory entries are synchronized.
func CreateRunWithHooks(root string, appr Approval, hooks FileHooks) (*Writer, error) {
	canon, err := CanonicalRoot(root)
	if err != nil {
		return nil, err
	}
	// Phase 1 (unserialized): best-effort chain so the lock file can be
	// opened. Failed attempts roll their new entries back.
	if err := mkdirAllDurable(canon, 0o700, hooks); err != nil {
		return nil, err
	}
	owned, err := cloneApproval(appr)
	if err != nil {
		return nil, err
	}
	if err := validateApproval(owned); err != nil {
		return nil, err
	}
	if owned.StateRoot != canon {
		return nil, fmt.Errorf("state: approval state root must match canonical state root")
	}
	runID, err := NewRunID()
	if err != nil {
		return nil, err
	}
	lockF, err := openLockFile(canon)
	if err != nil {
		return nil, err
	}
	if err := tryLockExclusive(lockF); err != nil {
		lockF.Close()
		return nil, err
	}
	// This identity only helps read-only log followers. flock remains the
	// authority, so diagnostic metadata failure must not block execution.
	_ = setWriterIdentity(lockF, runID)
	w := &Writer{root: canon, runID: runID, lock: lockF, Hooks: hooks.withDefaults(), confirmed: map[uint64]bool{}}
	// Phase 2 (serialized by the lock): the winner establishes durability
	// for ancestor entries a racing creator may have installed.
	if err := syncRootAncestors(canon, w.Hooks); err != nil {
		w.closeLock()
		return nil, err
	}
	runDir := RunDir(canon, runID)
	cleanup := func() {
		os.RemoveAll(runDir)
		w.closeLock()
	}
	if _, err := os.Lstat(runDir); err == nil {
		w.closeLock()
		return nil, fmt.Errorf("state: run directory already exists")
	}
	if err := mkdirAllDurable(runDir, 0o700, hooks); err != nil {
		cleanup()
		return nil, err
	}
	if err := os.Chmod(runDir, 0o700); err != nil {
		cleanup()
		return nil, fmt.Errorf("state: cannot secure run directory: %w", err)
	}
	resDir := ResultsDir(canon, runID)
	if err := mkdirAllDurable(resDir, 0o700, hooks); err != nil {
		cleanup()
		return nil, err
	}
	if err := os.Chmod(resDir, 0o700); err != nil {
		cleanup()
		return nil, fmt.Errorf("state: cannot secure results directory: %w", err)
	}
	now := time.Now().UTC().Format(time.RFC3339)
	snap := Snapshot{
		Version:           SnapshotVersion,
		RunID:             runID,
		Revision:          1,
		Generation:        1,
		CreatedAt:         now,
		UpdatedAt:         now,
		Approval:          owned,
		RunStatus:         RunCreated,
		Tasks:             []TaskState{},
		Sessions:          map[string]string{},
		Reservations:      Reservations{DeveloperAttempts: map[string]int{}, LeadCorrections: map[string]int{}, ReviewCycles: map[string]int{}},
		Usage:             map[string]RoleUsage{},
		UsageScopes:       map[string]RoleUsage{},
		UsageBaselines:    map[string]UsageCursor{},
		TurnEvidence:      []TurnRecord{},
		QuotaObservations: []QuotaObservation{},
		ObservedSteps:     map[string]bool{},
		GateHistory:       []GateEvidence{},
		ReviewHistory:     []VerdictEvidence{},
		ResultRefs:        []uint64{},
	}
	if err := validateSnapshot(snap); err != nil {
		cleanup()
		return nil, err
	}
	data, err := json.Marshal(snap)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("state: cannot encode snapshot: %w", err)
	}
	if err := writeFileDurable(runDir, SnapshotPath(canon, runID), data, w.Hooks); err != nil {
		cleanup()
		return nil, err
	}
	// Synchronize the entries created above the run directory before the
	// writer becomes usable.
	runsDir := filepath.Join(canon, runsDirName)
	if err := syncDir(runsDir, w.Hooks); err != nil {
		cleanup()
		return nil, fmt.Errorf("state: cannot synchronize runs directory: %w", err)
	}
	if err := syncDir(canon, w.Hooks); err != nil {
		cleanup()
		return nil, fmt.Errorf("state: cannot synchronize state root: %w", err)
	}
	w.snap = snap
	// Best-effort run creation event; the snapshot remains authoritative.
	_ = w.AppendEvent("run", "", 0, "created", "")
	return w, nil
}

// CreateRunFromValidation creates a run from MVP-02 validation output.
func CreateRunFromValidation(root string, res *validate.Result) (*Writer, error) {
	if res == nil {
		return nil, fmt.Errorf("state: validation result is required")
	}
	return CreateRun(root, ApprovalFromValidation(res))
}

// Acquire takes the state-root writer lock for an existing run and loads
// its durable snapshot. The lock precedes every run check, so a held lock
// rejects the acquisition even for a different run ID. The directory entries
// holding the loaded state are synchronized, establishing durability of
// the recovered snapshot before the writer becomes usable.
func Acquire(root, runID string) (*Writer, error) {
	if err := ValidateRunID(runID); err != nil {
		return nil, err
	}
	canon, err := CanonicalRoot(root)
	if err != nil {
		return nil, err
	}
	lockF, err := openLockFile(canon)
	if err != nil {
		return nil, err
	}
	if err := tryLockExclusive(lockF); err != nil {
		lockF.Close()
		return nil, err
	}
	// This identity only helps read-only log followers. flock remains the
	// authority, so diagnostic metadata failure must not block recovery.
	_ = setWriterIdentity(lockF, runID)
	w := &Writer{root: canon, runID: runID, lock: lockF, Hooks: defaultHooks(), confirmed: map[uint64]bool{}}
	snap, err := loadFrom(canon, runID)
	if err != nil {
		w.closeLock()
		return nil, err
	}
	if snap.Approval.StateRoot != canon {
		w.closeLock()
		return nil, fmt.Errorf("state: snapshot state root mismatch")
	}
	// Establish durability of the recovered state before handing out the
	// writer: a crash may have left visible but unsynchronized entries.
	if err := syncDir(RunDir(canon, runID), w.Hooks); err != nil {
		w.closeLock()
		return nil, fmt.Errorf("state: cannot establish snapshot durability: %w", err)
	}
	if err := syncDir(ResultsDir(canon, runID), w.Hooks); err != nil {
		w.closeLock()
		return nil, fmt.Errorf("state: cannot establish result durability: %w", err)
	}
	for _, seq := range snap.ResultRefs {
		w.confirmed[seq] = true
	}
	w.snap = snap
	w.ownedAfter = snap.OpSeqHighWater
	// A crash may have left a partial trailing event record. Truncate it
	// before handing out the writer so resumed writes never append onto a
	// fragment. Best-effort: the snapshot remains authoritative.
	_, _ = truncatePartialEvents(eventsPathFor(canon, runID))
	return w, nil
}

func loadFrom(root, runID string) (Snapshot, error) {
	var zero Snapshot
	path := SnapshotPath(root, runID)
	data, err := os.ReadFile(path)
	if err != nil {
		return zero, fmt.Errorf("state: cannot read snapshot: %w", err)
	}
	snap, err := parseSnapshot(data)
	if err != nil {
		return zero, err
	}
	if snap.RunID != runID {
		return zero, fmt.Errorf("state: snapshot run mismatch")
	}
	// Execution-grade loading validates every referenced artifact and the
	// operation evidence: dangling or mismatched references fence
	// execution instead of authorizing it.
	if err := CheckResultRefs(root, runID, snap); err != nil {
		return zero, err
	}
	if err := checkOperationEvidence(root, runID, snap); err != nil {
		return zero, err
	}
	return snap, nil
}

// Load reads one run snapshot without taking the writer lock. Malformed or
// incompatible state is an error and must fence execution.
func Load(root, runID string) (Snapshot, error) {
	if err := ValidateRunID(runID); err != nil {
		return Snapshot{}, err
	}
	canon, err := CanonicalRoot(root)
	if err != nil {
		return Snapshot{}, err
	}
	return loadFrom(canon, runID)
}

// Durable reports whether the writer has no outstanding durability
// uncertainty. Launch work only when the governing write returned nil and
// Durable reports true.
func (w *Writer) Durable() bool {
	return w.lock != nil && !w.snapUncertain && !w.resUncertain
}

// Reconcile establishes durability after a durability failure: it
// synchronizes the directories holding the snapshot and result entries,
// then reloads the durable state and refreshes the writer cache. It fails
// while the required synchronization fails, keeping further writes and
// launch authorization barred. Call it before treating an operation as
// durable or launching work.
func (w *Writer) Reconcile() (Snapshot, error) {
	if w.lock == nil {
		return Snapshot{}, fmt.Errorf("state: writer is closed")
	}
	if err := syncDir(RunDir(w.root, w.runID), w.Hooks); err != nil {
		return Snapshot{}, fmt.Errorf("state: cannot establish snapshot durability: %w", err)
	}
	if err := syncDir(ResultsDir(w.root, w.runID), w.Hooks); err != nil {
		return Snapshot{}, fmt.Errorf("state: cannot establish result durability: %w", err)
	}
	snap, err := loadFrom(w.root, w.runID)
	if err != nil {
		return Snapshot{}, err
	}
	if w.confirmed == nil {
		w.confirmed = map[uint64]bool{}
	}
	for _, seq := range snap.ResultRefs {
		w.confirmed[seq] = true
	}
	w.snapUncertain = false
	w.resUncertain = false
	w.snap = snap
	return cloneSnapshot(snap), nil
}

// ReconcileResult explicitly establishes durability for one installed
// result artifact and confirms it for future references. Use it when a
// result write reported uncertainty, or when an artifact reached the
// results directory without StoreResult confirming it.
func (w *Writer) ReconcileResult(seq uint64) error {
	if w.lock == nil {
		return fmt.Errorf("state: writer is closed")
	}
	if seq == 0 {
		return fmt.Errorf("state: result seq must be positive")
	}
	if err := syncDir(ResultsDir(w.root, w.runID), w.Hooks); err != nil {
		return fmt.Errorf("state: cannot establish result durability: %w", err)
	}
	res, err := LoadResult(w.root, w.runID, seq)
	if err != nil {
		return err
	}
	if res.RunID != w.runID || res.Seq != seq {
		return fmt.Errorf("state: result %d identity mismatch", seq)
	}
	if w.confirmed == nil {
		w.confirmed = map[uint64]bool{}
	}
	w.confirmed[seq] = true
	w.resUncertain = false
	return nil
}

// ReconcileOperation records later cleanup proof against the original
// operation. It is the only path that moves a completed operation from
// uncertain to confirmed cleanup: the persisted intent, its binding and
// its reservation stay untouched, the matching result artifact is
// re-validated, and the supplied proof is recorded in the same atomic
// revision. A supplied operator action keeps the operation fenced until
// its disposition is persisted. The writer must be free of durability
// uncertainty.
func (w *Writer) ReconcileOperation(seq uint64, detail string, attestedAction ...string) error {
	if w.lock == nil {
		return fmt.Errorf("state: writer is closed")
	}
	if w.snapUncertain || w.resUncertain {
		return fmt.Errorf("state: writer has unresolved durability uncertainty, reconcile first: %w", ErrMaybeVisible)
	}
	if seq == 0 {
		return fmt.Errorf("state: result seq must be positive")
	}
	if strings.TrimSpace(detail) == "" {
		return fmt.Errorf("state: reconciliation requires cleanup proof")
	}
	if err := checkText(detail, "reconciliation detail", maxCleanupDetail); err != nil {
		return err
	}
	op := w.snap.operation(seq)
	if op == nil {
		return fmt.Errorf("state: operation %d is not outstanding", seq)
	}
	if op.State != OpCompleted || op.Cleanup != CleanupUncertain {
		return fmt.Errorf("state: operation %d has no uncertain cleanup to reconcile", seq)
	}
	if !w.confirmed[seq] {
		return fmt.Errorf("state: result %d installation durability is unconfirmed; reconcile it before referencing", seq)
	}
	res, err := LoadResult(w.root, w.runID, seq)
	if err != nil {
		return fmt.Errorf("state: completed operation %d lacks its result artifact: %w", seq, err)
	}
	if res.Cleanup != CleanupUncertain {
		return fmt.Errorf("state: result %d cleanup is not uncertain", seq)
	}
	if err := operationMatchesResult(op, res); err != nil {
		return err
	}
	next := cloneSnapshot(w.snap)
	next.Revision++
	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	next.operation(seq).Cleanup = CleanupConfirmed
	next.operation(seq).CleanupDetail = detail
	if len(attestedAction) != 0 {
		if len(attestedAction) != 1 || (attestedAction[0] != "retry" && attestedAction[0] != "block") {
			return fmt.Errorf("state: invalid attested action")
		}
		next.operation(seq).AttestedAction = attestedAction[0]
	}
	if err := validateSnapshot(next); err != nil {
		return err
	}
	if err := checkReservationAdvance(w.snap.Reservations, next.Reservations, op, next.operation(seq)); err != nil {
		return err
	}
	data, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("state: cannot encode snapshot: %w", err)
	}
	if len(data) > maxSnapshotBytes {
		return fmt.Errorf("state: snapshot exceeds size bound")
	}
	if err := writeFileDurable(RunDir(w.root, w.runID), SnapshotPath(w.root, w.runID), data, w.Hooks); err != nil {
		if errors.Is(err, ErrMaybeVisible) {
			w.snapUncertain = true
		}
		return err
	}
	prevEv := w.snap
	w.snap = next
	emitSaveEvents(w, prevEv, next)
	return nil
}

// intOrZero reads a ledger entry with a missing key counting as zero.
func intOrZero(m map[string]int, task string) int {
	if m == nil {
		return 0
	}
	return m[task]
}

// ledgerEqual compares ledgers with missing keys counting as zero, so a nil
// map and an empty map compare equal.
func ledgerEqual(a, b map[string]int) bool {
	for k, v := range a {
		if bv, ok := b[k]; ok {
			if bv != v {
				return false
			}
		} else if v != 0 {
			return false
		}
	}
	for k, v := range b {
		if _, ok := a[k]; !ok && v != 0 {
			return false
		}
	}
	return true
}

// ledgerEqualExcept compares ledgers while skipping one key that carries an
// expected reservation movement.
func ledgerEqualExcept(a, b map[string]int, except string) bool {
	for k, v := range a {
		if k == except {
			continue
		}
		if bv, ok := b[k]; ok {
			if bv != v {
				return false
			}
		} else if v != 0 {
			return false
		}
	}
	for k, v := range b {
		if k == except {
			continue
		}
		if _, ok := a[k]; !ok && v != 0 {
			return false
		}
	}
	return true
}

func reservationsEqual(a, b Reservations) bool {
	return a.DeveloperInvocations == b.DeveloperInvocations &&
		a.ReviewerInvocations == b.ReviewerInvocations &&
		ledgerEqual(a.DeveloperAttempts, b.DeveloperAttempts) &&
		ledgerEqual(a.LeadCorrections, b.LeadCorrections) &&
		ledgerEqual(a.ReviewCycles, b.ReviewCycles)
}

// isNewIntent reports whether next starts a new operation identity: a
// non-nil operation whose sequence differs from the persisted one, or the
// first operation after none.
func isNewIntent(prevOp, nextOp *Operation) bool {
	return nextOp != nil && (prevOp == nil || prevOp.Seq != nextOp.Seq)
}

// checkSeqAdvance enforces the monotonic per-run operation sequence
// high-water mark and stamps it. A new intent must take a sequence above
// the mark; any other save must preserve it. Reused sequences fail closed,
// including after a completed operation was cleared.
func checkSeqAdvance(prevHW uint64, prevOp, nextOp *Operation, submittedHW uint64) (uint64, error) {
	if isNewIntent(prevOp, nextOp) {
		if nextOp.Seq <= prevHW {
			return 0, fmt.Errorf("state: operation seq %d was already used", nextOp.Seq)
		}
		return nextOp.Seq, nil
	}
	if submittedHW != prevHW {
		return 0, fmt.Errorf("state: operation sequence high-water mark must be preserved")
	}
	return prevHW, nil
}

func addedOperation(prev, next Snapshot) *Operation {
	for _, op := range next.allOperations() {
		if op != nil && prev.operation(op.Seq) == nil {
			return op
		}
	}
	return nil
}

func checkAllOperationTransitions(root, runID string, prev, next Snapshot) error {
	if old, pending := prev.PendingPublication, next.PendingPublication; old == nil && pending != nil {
		if !reflect.DeepEqual(prev.operation(pending.Seq), pending) {
			return fmt.Errorf("state: pending publication must retain the outgoing attested operation")
		}
	} else if old != nil && pending != nil && !reflect.DeepEqual(old, pending) {
		return fmt.Errorf("state: pending publication binding is immutable")
	} else if old != nil && pending == nil && next.RunStatus != RunStopped {
		fresh := addedOperation(prev, next)
		if fresh == nil {
			for _, task := range next.Tasks {
				if task.ID == old.TaskID && task.State == TaskBlocked {
					return checkActiveOperationTransitions(root, runID, prev, next)
				}
			}
			return fmt.Errorf("state: pending publication requires a replacement intent or a terminal disposition")
		}
		if fresh.Kind != OpPublish || fresh.TaskID != old.TaskID || fresh.Attempt != old.Attempt ||
			fresh.Candidate != old.Candidate || fresh.TaskParent != old.TaskParent ||
			fresh.ExpectedOld != old.ExpectedOld || fresh.ExpectedNew != old.ExpectedNew ||
			!slices.Equal(fresh.GateOpSeqs, old.GateOpSeqs) || !uint64PtrEqual(fresh.ReviewOpSeq, old.ReviewOpSeq) {
			return fmt.Errorf("state: replacement publication changed the original transaction binding")
		}
	}
	return checkActiveOperationTransitions(root, runID, prev, next)
}

func checkActiveOperationTransitions(root, runID string, prev, next Snapshot) error {
	if added := addedOperation(prev, next); added != nil {
		// One allocation per save keeps sequence allocation and its matching
		// reservation indivisible and easy to recover.
		for _, op := range next.allOperations() {
			if op != nil && prev.operation(op.Seq) == nil && op.Seq != added.Seq {
				return fmt.Errorf("state: only one operation may be added per save")
			}
		}
	}
	for _, old := range prev.allOperations() {
		if old == nil {
			continue
		}
		fresh := next.operation(old.Seq)
		if err := checkOperationAdvance(root, runID, old, fresh, next.ResultRefs); err != nil {
			return err
		}
		if fresh != nil {
			if err := checkSameOperationBinding(old, fresh); err != nil {
				return err
			}
		}
	}
	for _, op := range next.allOperations() {
		if op != nil && prev.operation(op.Seq) == nil && op.State != OpIntended {
			return fmt.Errorf("state: new operation %d must begin as intended", op.Seq)
		}
	}
	// Retained background operations must stay sorted. CurrentOperation may
	// coexist as the foreground slot and is not included in that ordering.
	return nil
}

func checkApprovedTipAdvance(root, runID string, prev, next Snapshot) error {
	op := prev.CurrentOperation
	if op == nil || op.Kind != OpPublish || op.Candidate == "" || op.Candidate != next.ApprovedTip {
		return fmt.Errorf("state: approved_tip may advance only with its outgoing publish operation and bound candidate")
	}
	if !next.ReferencesResult(op.Seq) {
		return fmt.Errorf("state: approved_tip advance requires the publish result reference")
	}
	res, err := LoadResult(root, runID, op.Seq)
	if err != nil {
		return fmt.Errorf("state: approved_tip advance lacks its publish result: %w", err)
	}
	if err := operationMatchesResult(op, res); err != nil {
		return err
	}
	if !res.Passed || res.Candidate != next.ApprovedTip {
		return fmt.Errorf("state: approved_tip advance requires a successful publish of the bound candidate")
	}
	for _, task := range next.Tasks {
		if task.ID == op.TaskID && task.State == TaskApproved && task.Candidate == next.ApprovedTip {
			return nil
		}
	}
	return fmt.Errorf("state: approved_tip advance requires its task to be approved at the published candidate")
}

// uint64PtrEqual compares optional operation references with nil counting
// as absent on both sides.
func uint64PtrEqual(a, b *uint64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

// checkSameOperationBinding pins a persisted operation's identity and
// binding. Same-sequence updates may record lifecycle and evidence (state,
// process identity, session, allowance, cleanup) but must not change the
// reservation, the bound task and role, or the identifying kind, candidate,
// parent, gate and review references and expected tips.
func checkSameOperationBinding(prevOp, nextOp *Operation) error {
	if prevOp.AttestedAction != "" && nextOp.AttestedAction != prevOp.AttestedAction {
		return fmt.Errorf("state: operation %d must retain its attested action", nextOp.Seq)
	}
	if nextOp.Paid != prevOp.Paid || nextOp.Role != prevOp.Role ||
		nextOp.ReservedInvocation != prevOp.ReservedInvocation ||
		nextOp.ReservedAttempt != prevOp.ReservedAttempt ||
		nextOp.ReservedLead != prevOp.ReservedLead ||
		nextOp.ReservedCycle != prevOp.ReservedCycle {
		return fmt.Errorf("state: operation %d must retain its original reservation", nextOp.Seq)
	}
	if nextOp.TaskID != prevOp.TaskID {
		return fmt.Errorf("state: operation %d must remain bound to task %q", nextOp.Seq, prevOp.TaskID)
	}
	if nextOp.Kind != prevOp.Kind {
		return fmt.Errorf("state: operation %d must retain its kind %q", nextOp.Seq, prevOp.Kind)
	}
	if nextOp.Candidate != prevOp.Candidate {
		return fmt.Errorf("state: operation %d must retain its original candidate identity", nextOp.Seq)
	}
	if nextOp.TaskParent != prevOp.TaskParent {
		return fmt.Errorf("state: operation %d must retain its task parent", nextOp.Seq)
	}
	if nextOp.ExpectedOld != prevOp.ExpectedOld || nextOp.ExpectedNew != prevOp.ExpectedNew {
		return fmt.Errorf("state: operation %d must retain its expected tips", nextOp.Seq)
	}
	if nextOp.Attempt != prevOp.Attempt {
		return fmt.Errorf("state: operation %d must retain its attempt", nextOp.Seq)
	}
	if nextOp.VerificationCheckout != prevOp.VerificationCheckout {
		return fmt.Errorf("state: operation %d must retain its verification checkout", nextOp.Seq)
	}
	if nextOp.RunActiveAtIntentMs != prevOp.RunActiveAtIntentMs || nextOp.TaskActiveAtIntentMs != prevOp.TaskActiveAtIntentMs {
		return fmt.Errorf("state: operation %d must retain its active-time intent baseline", nextOp.Seq)
	}
	if prevOp.InFlightAllowanceMs != 0 && nextOp.InFlightAllowanceMs != prevOp.InFlightAllowanceMs {
		return fmt.Errorf("state: operation %d must retain its in-flight allowance", nextOp.Seq)
	}
	if (prevOp.PID != 0 && nextOp.PID != prevOp.PID) || (prevOp.PGID != 0 && nextOp.PGID != prevOp.PGID) {
		return fmt.Errorf("state: operation %d must retain its started process identity", nextOp.Seq)
	}
	if !nativeSessionEqual(prevOp.Native, nextOp.Native) || (prevOp.Native != nil && prevOp.SessionID != "" && nextOp.SessionID != prevOp.SessionID) {
		return fmt.Errorf("state: operation %d must retain its native launch and session evidence", nextOp.Seq)
	}
	if !slices.Equal(nextOp.GateOpSeqs, prevOp.GateOpSeqs) {
		return fmt.Errorf("state: operation %d must retain its gate references", nextOp.Seq)
	}
	if !uint64PtrEqual(nextOp.ReviewOpSeq, prevOp.ReviewOpSeq) {
		return fmt.Errorf("state: operation %d must retain its review reference", nextOp.Seq)
	}
	if !validGitProcessAdvance(prevOp.GitProcesses, nextOp.GitProcesses) {
		return fmt.Errorf("state: operation %d must retain its Git process evidence", nextOp.Seq)
	}
	return nil
}

func nativeSessionEqual(a, b *NativeSession) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.AdapterVersion == b.AdapterVersion && a.Workspace == b.Workspace &&
		a.ResumeID == b.ResumeID && maps.Equal(a.StoreSelectors, b.StoreSelectors)
}

func validGitProcessAdvance(previous, next []GitProcess) bool {
	if slices.Equal(previous, next) {
		return true
	}
	if len(previous) == 0 || previous[len(previous)-1].Cleanup == CleanupConfirmed {
		return len(next) == len(previous)+1 && slices.Equal(previous, next[:len(previous)]) && next[len(previous)].Cleanup == ""
	}
	if len(next) != len(previous) || !slices.Equal(previous[:len(previous)-1], next[:len(next)-1]) {
		return false
	}
	old, updated := previous[len(previous)-1], next[len(next)-1]
	return old.Cleanup == "" && updated.Cleanup != "" &&
		old.PID == updated.PID && old.PGID == updated.PGID && old.Command == updated.Command
}

// checkReservationAdvance enforces atomic paid reservations: a new paid
// intent reserves exactly one role invocation and the matching developer
// attempt, lead correction or review cycle in the same revision, while
// updates to the same operation and all unpaid steps leave the ledger
// untouched. Missing, reused or double-counted reservations fail closed.
func checkReservationAdvance(prevRes, nextRes Reservations, prevOp, nextOp *Operation) error {
	if prevOp != nil && nextOp != nil && prevOp.Seq == nextOp.Seq {
		// Updates to the same operation retain its original reservation
		// and binding without incrementing either again.
		if err := checkSameOperationBinding(prevOp, nextOp); err != nil {
			return err
		}
		if !reservationsEqual(prevRes, nextRes) {
			return fmt.Errorf("state: operation %d must retain its reservation without change", nextOp.Seq)
		}
		return nil
	}
	if nextOp != nil && nextOp.Paid {
		if nextOp.TaskID == "" {
			return fmt.Errorf("state: paid operation requires a task for its reservation")
		}
		switch nextOp.Role {
		case RoleDeveloper:
			if nextRes.DeveloperInvocations != prevRes.DeveloperInvocations+1 ||
				nextRes.ReviewerInvocations != prevRes.ReviewerInvocations {
				return fmt.Errorf("state: paid developer operation %d must reserve exactly one new developer invocation", nextOp.Seq)
			}
			if intOrZero(nextRes.DeveloperAttempts, nextOp.TaskID) != intOrZero(prevRes.DeveloperAttempts, nextOp.TaskID)+1 ||
				!ledgerEqualExcept(nextRes.DeveloperAttempts, prevRes.DeveloperAttempts, nextOp.TaskID) ||
				!ledgerEqual(nextRes.ReviewCycles, prevRes.ReviewCycles) ||
				!ledgerEqual(nextRes.LeadCorrections, prevRes.LeadCorrections) {
				return fmt.Errorf("state: paid developer operation %d must reserve exactly one new attempt for task %q", nextOp.Seq, nextOp.TaskID)
			}
			if nextOp.ReservedAttempt != true || nextOp.ReservedCycle || nextOp.ReservedLead {
				return fmt.Errorf("state: paid developer operation %d has invalid reservation flags", nextOp.Seq)
			}
		case RoleReviewer:
			if nextRes.ReviewerInvocations != prevRes.ReviewerInvocations+1 ||
				nextRes.DeveloperInvocations != prevRes.DeveloperInvocations {
				return fmt.Errorf("state: paid reviewer operation %d must reserve exactly one new reviewer invocation", nextOp.Seq)
			}
			if !ledgerEqual(nextRes.DeveloperAttempts, prevRes.DeveloperAttempts) {
				return fmt.Errorf("state: paid reviewer operation %d must not change developer attempts", nextOp.Seq)
			}
			isReview := nextOp.Kind == OpReview
			isLead := nextOp.Kind == OpDevelop
			if isReview {
				if intOrZero(nextRes.ReviewCycles, nextOp.TaskID) != intOrZero(prevRes.ReviewCycles, nextOp.TaskID)+1 ||
					!ledgerEqualExcept(nextRes.ReviewCycles, prevRes.ReviewCycles, nextOp.TaskID) ||
					!ledgerEqual(nextRes.LeadCorrections, prevRes.LeadCorrections) {
					return fmt.Errorf("state: paid reviewer operation %d must reserve exactly one new review cycle for task %q", nextOp.Seq, nextOp.TaskID)
				}
				if nextOp.ReservedCycle != true || nextOp.ReservedLead || nextOp.ReservedAttempt {
					return fmt.Errorf("state: paid reviewer operation %d has invalid reservation flags", nextOp.Seq)
				}
			} else if isLead {
				if intOrZero(nextRes.LeadCorrections, nextOp.TaskID) != intOrZero(prevRes.LeadCorrections, nextOp.TaskID)+1 ||
					!ledgerEqualExcept(nextRes.LeadCorrections, prevRes.LeadCorrections, nextOp.TaskID) ||
					!ledgerEqual(nextRes.ReviewCycles, prevRes.ReviewCycles) {
					return fmt.Errorf("state: paid lead operation %d must reserve exactly one new lead correction for task %q", nextOp.Seq, nextOp.TaskID)
				}
				if nextOp.ReservedLead != true || nextOp.ReservedCycle || nextOp.ReservedAttempt {
					return fmt.Errorf("state: paid lead operation %d has invalid reservation flags", nextOp.Seq)
				}
			} else {
				// Unpaid-kind reviewer steps must still reserve exactly one
				// of cycle or lead and leave the other untouched. Paid
				// verify/publish/git under reviewer role are not used by the
				// single-task controller but are constrained here. Exactly
				// one matching task-counter change is allowed; unrelated
				// task counters must not move.
				cycleDelta := intOrZero(nextRes.ReviewCycles, nextOp.TaskID) - intOrZero(prevRes.ReviewCycles, nextOp.TaskID)
				leadDelta := intOrZero(nextRes.LeadCorrections, nextOp.TaskID) - intOrZero(prevRes.LeadCorrections, nextOp.TaskID)
				if nextOp.ReservedCycle && !nextOp.ReservedLead {
					if cycleDelta != 1 || leadDelta != 0 {
						return fmt.Errorf("state: paid reviewer operation %d must reserve exactly one new review cycle for task %q", nextOp.Seq, nextOp.TaskID)
					}
					if !ledgerEqualExcept(nextRes.ReviewCycles, prevRes.ReviewCycles, nextOp.TaskID) {
						return fmt.Errorf("state: paid reviewer operation %d must not change unrelated review cycles", nextOp.Seq)
					}
					if !ledgerEqual(nextRes.LeadCorrections, prevRes.LeadCorrections) {
						return fmt.Errorf("state: paid reviewer operation %d must not change lead corrections", nextOp.Seq)
					}
				} else if nextOp.ReservedLead && !nextOp.ReservedCycle {
					if leadDelta != 1 || cycleDelta != 0 {
						return fmt.Errorf("state: paid reviewer operation %d must reserve exactly one new lead correction for task %q", nextOp.Seq, nextOp.TaskID)
					}
					if !ledgerEqualExcept(nextRes.LeadCorrections, prevRes.LeadCorrections, nextOp.TaskID) {
						return fmt.Errorf("state: paid reviewer operation %d must not change unrelated lead corrections", nextOp.Seq)
					}
					if !ledgerEqual(nextRes.ReviewCycles, prevRes.ReviewCycles) {
						return fmt.Errorf("state: paid reviewer operation %d must not change review cycles", nextOp.Seq)
					}
				} else {
					return fmt.Errorf("state: paid reviewer operation %d has invalid reservation flags", nextOp.Seq)
				}
			}
		default:
			return fmt.Errorf("state: paid operation %d requires a known role", nextOp.Seq)
		}
		return nil
	}
	if !reservationsEqual(prevRes, nextRes) {
		return fmt.Errorf("state: reservations must not change without a new paid intent")
	}
	return nil
}

// checkOperationAdvance requires the previous operation outcome and cleanup
// evidence to be recorded before the snapshot moves on: clearing the
// current operation or replacing it with another sequence is allowed only
// when the previous sequence is referenced, the referenced outcome matches
// the persisted outgoing intent, and cleanup is confirmed either by the
// intent or by the matching durable evidence. A completed operation must
// reference its own result in the same snapshot.
func checkOperationAdvance(root, runID string, prevOp, nextOp *Operation, refs []uint64) error {
	if isNewIntent(prevOp, nextOp) && nextOp.State != OpIntended {
		return fmt.Errorf("state: new operation %d must begin as intended", nextOp.Seq)
	}
	if prevOp != nil && nextOp != nil && prevOp.Seq == nextOp.Seq {
		if (prevOp.State == OpStarted && nextOp.State == OpIntended) ||
			(prevOp.State == OpCompleted && nextOp.State != OpCompleted) {
			return fmt.Errorf("state: operation %d cannot move from %s back to %s", prevOp.Seq, prevOp.State, nextOp.State)
		}
		if prevOp.AttestedAction == "" && nextOp.AttestedAction != "" {
			if nextOp.State != OpCompleted || nextOp.Cleanup != CleanupConfirmed {
				return fmt.Errorf("state: attested action requires completed confirmed cleanup")
			}
			result, err := LoadResult(root, runID, nextOp.Seq)
			if err != nil {
				return fmt.Errorf("state: attested action lacks its result: %w", err)
			}
			if result.Phase == "attested-interruption" {
				if result.Passed || result.Cleanup != CleanupConfirmed || !strings.HasPrefix(result.Detail, "attested interruption for "+nextOp.AttestedAction+" ") {
					return fmt.Errorf("state: attested action does not match the interruption result")
				}
			} else if result.Cleanup != CleanupUncertain || !strings.Contains(nextOp.CleanupDetail, "operator attested cleanup for "+nextOp.AttestedAction) {
				return fmt.Errorf("state: attested action does not match cleanup evidence")
			}
		}
	}
	refSet := map[uint64]bool{}
	for _, r := range refs {
		refSet[r] = true
	}
	if nextOp != nil && nextOp.State == OpCompleted && !refSet[nextOp.Seq] {
		return fmt.Errorf("state: completed operation %d requires its result artifact", nextOp.Seq)
	}
	if prevOp != nil && (nextOp == nil || nextOp.Seq != prevOp.Seq) {
		if !refSet[prevOp.Seq] {
			return fmt.Errorf("state: operation %d outcome must be recorded before advancing", prevOp.Seq)
		}
		res, err := LoadResult(root, runID, prevOp.Seq)
		if err != nil {
			return fmt.Errorf("state: outgoing operation %d lacks its result artifact: %w", prevOp.Seq, err)
		}
		if err := operationMatchesResult(prevOp, res); err != nil {
			return err
		}
		if res.Phase == "attested-interruption" && prevOp.AttestedAction == "" {
			return fmt.Errorf("state: operation %d has no durable attested disposition", prevOp.Seq)
		}
		// The outgoing operation stays fenced until cleanup is confirmed:
		// either the persisted intent already records confirmed cleanup,
		// or the matching durable evidence itself confirms it. An
		// uncertain outcome on both sides keeps fencing, so a durable
		// intent with confirming evidence still finalizes in one update
		// while an uncertain result waits for explicit reconciliation.
		if prevOp.Cleanup != CleanupConfirmed && res.Cleanup != CleanupConfirmed {
			return fmt.Errorf("state: operation %d has no confirmed cleanup", prevOp.Seq)
		}
	}
	return nil
}

// operationMatchesResult requires the recorded outcome to match the
// operation it resolves: kind, task and applicable candidate and parent
// identity must agree.
func operationMatchesResult(op *Operation, res Result) error {
	if res.Kind != op.Kind {
		return fmt.Errorf("state: result %d kind %q does not match operation kind %q", op.Seq, res.Kind, op.Kind)
	}
	if res.TaskID != op.TaskID {
		return fmt.Errorf("state: result %d task %q does not match operation task %q", op.Seq, res.TaskID, op.TaskID)
	}
	if op.TaskParent != "" && res.TaskParent != op.TaskParent {
		return fmt.Errorf("state: result %d does not match operation task parent", op.Seq)
	}
	if op.Candidate != "" && res.Candidate != op.Candidate {
		return fmt.Errorf("state: result %d does not match operation candidate", op.Seq)
	}
	if op.Attempt != "" && res.Attempt != op.Attempt {
		return fmt.Errorf("state: result %d does not match operation attempt", op.Seq)
	}
	if res.VerificationCheckout != op.VerificationCheckout {
		return fmt.Errorf("state: result %d does not match its verification checkout", op.Seq)
	}
	if !nativeSessionEqual(op.Native, res.Native) || (op.Native != nil && (op.SessionID != res.SessionID || op.PID != res.PID || op.PGID != res.PGID)) {
		return fmt.Errorf("state: result %d does not match the native launch or session evidence", op.Seq)
	}
	if !slices.Equal(op.GitProcesses, res.GitProcesses) {
		return fmt.Errorf("state: result %d does not match its Git process evidence", op.Seq)
	}
	return nil
}

// checkOperationEvidence requires the recorded outcome to match the
// operation it resolves in kind, task and applicable candidate and parent
// identity. A mismatch keeps the execution fence, and uncertain cleanup
// never clears it (see HasUnresolvedExecution). Cleanup preservation is
// enforced separately when an operation first completes.
func checkOperationEvidence(root, runID string, snap Snapshot) error {
	for _, op := range append(snap.allOperations(), snap.PendingPublication) {
		if op == nil || op.State != OpCompleted {
			continue
		}
		res, err := LoadResult(root, runID, op.Seq)
		if err != nil {
			return fmt.Errorf("state: completed operation %d lacks its result artifact: %w", op.Seq, err)
		}
		if err := operationMatchesResult(op, res); err != nil {
			return err
		}
	}
	return nil
}

// checkCompletionPreservation enforces the cleanup lifecycle around the
// initial completion: marking an operation completed preserves the cleanup
// status recorded in its matching immutable result artifact, so an
// uncertain result never becomes confirmed through a snapshot field
// change. Once completed, cleanup evidence is immutable through Save; only
// the explicit reconciliation path records later cleanup proof.
func checkCompletionPreservation(root, runID string, prevOp, nextOp *Operation) error {
	if nextOp == nil || nextOp.State != OpCompleted {
		return nil
	}
	if prevOp != nil && prevOp.Seq == nextOp.Seq && prevOp.State == OpCompleted {
		if nextOp.Cleanup != prevOp.Cleanup || nextOp.CleanupDetail != prevOp.CleanupDetail {
			return fmt.Errorf("state: operation %d cleanup evidence is immutable; use explicit reconciliation", nextOp.Seq)
		}
		return nil
	}
	res, err := LoadResult(root, runID, nextOp.Seq)
	if err != nil {
		return fmt.Errorf("state: completed operation %d lacks its result artifact: %w", nextOp.Seq, err)
	}
	if nextOp.Cleanup != res.Cleanup {
		return fmt.Errorf("state: result %d cleanup %q does not match operation cleanup %q", nextOp.Seq, res.Cleanup, nextOp.Cleanup)
	}
	if nextOp.AttestedAction != "" && (res.Phase != "attested-interruption" || res.Passed || res.Cleanup != CleanupConfirmed) {
		return fmt.Errorf("state: operation %d attested action lacks its matching interruption result", nextOp.Seq)
	}
	return nil
}

// Save atomically persists the next snapshot revision. The writer must be
// free of durability uncertainty; the revision must be the direct
// successor; a new intent must take an unused operation sequence above the
// high-water mark, which Save stamps; the generation must not decrease;
// approval inputs and creation time are immutable; a new paid intent
// atomically reserves exactly one matching invocation and attempt or cycle
// while every other update leaves the ledger untouched; same-sequence
// updates retain the operation's reservation and binding and cannot move
// backward in its lifecycle. Completing an operation preserves the cleanup
// status recorded in its matching result
// artifact; clearing or replacing an operation requires the referenced
// outcome to match the persisted intent with confirmed cleanup on either
// side; every referenced result must already be installed with confirmed
// durability. The writer stamps UpdatedAt and the high-water mark itself.
func (w *Writer) Save(next Snapshot) error {
	if w.lock == nil {
		return fmt.Errorf("state: writer is closed")
	}
	if w.snapUncertain || w.resUncertain {
		return fmt.Errorf("state: writer has unresolved durability uncertainty, reconcile first: %w", ErrMaybeVisible)
	}
	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	// Operation results may settle out of order when developer work overlaps.
	// Keep the durable index canonical independently of completion order.
	slices.Sort(next.ResultRefs)
	slices.SortFunc(next.TurnEvidence, func(a, b TurnRecord) int {
		switch {
		case a.Seq < b.Seq:
			return -1
		case a.Seq > b.Seq:
			return 1
		default:
			return 0
		}
	})
	newOp := addedOperation(w.snap, next)
	var seqPrev *Operation
	if newOp == nil {
		seqPrev = w.snap.CurrentOperation
	}
	var seqNext *Operation
	if newOp != nil {
		seqNext = newOp
	}
	nextHW, err := checkSeqAdvance(w.snap.OpSeqHighWater, seqPrev, seqNext, next.OpSeqHighWater)
	if err != nil {
		return err
	}
	next.OpSeqHighWater = nextHW
	if err := validateSnapshot(next); err != nil {
		return err
	}
	if next.RunID != w.runID {
		return fmt.Errorf("state: snapshot run mismatch")
	}
	if next.Revision != w.snap.Revision+1 {
		return fmt.Errorf("state: snapshot revision %d does not follow %d: %w", next.Revision, w.snap.Revision, ErrConflict)
	}
	if next.RecoveryAccountedSeq < w.snap.RecoveryAccountedSeq {
		return fmt.Errorf("state: recovery_accounted_seq must not decrease")
	}
	if next.Generation < w.snap.Generation {
		return fmt.Errorf("state: snapshot generation must not decrease")
	}
	if next.CreatedAt != w.snap.CreatedAt {
		return fmt.Errorf("state: snapshot created_at is immutable")
	}
	if w.snap.StartedAt != "" && next.StartedAt != w.snap.StartedAt {
		return fmt.Errorf("state: snapshot started_at is immutable once set")
	}
	if !snapApprovalEqual(next.Approval, w.snap.Approval) {
		return fmt.Errorf("state: approval inputs are immutable")
	}
	if w.snap.ApprovedTip != "" && next.ApprovedTip != "" && w.snap.ApprovedTip != next.ApprovedTip {
		if err := checkApprovedTipAdvance(w.root, w.runID, w.snap, next); err != nil {
			return err
		}
	}
	if err := checkReservationAdvance(w.snap.Reservations, next.Reservations, nil, newOp); err != nil {
		return err
	}
	if err := checkAllOperationTransitions(w.root, w.runID, w.snap, next); err != nil {
		return err
	}
	if err := w.checkConfirmed(next.ResultRefs); err != nil {
		return err
	}
	if err := CheckResultRefs(w.root, w.runID, next); err != nil {
		return err
	}
	if err := checkOperationEvidence(w.root, w.runID, next); err != nil {
		return err
	}
	for _, op := range next.allOperations() {
		if op != nil {
			if err := checkCompletionPreservation(w.root, w.runID, w.snap.operation(op.Seq), op); err != nil {
				return err
			}
		}
	}
	data, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("state: cannot encode snapshot: %w", err)
	}
	if len(data) > maxSnapshotBytes {
		return fmt.Errorf("state: snapshot exceeds size bound")
	}
	if err := writeFileDurable(RunDir(w.root, w.runID), SnapshotPath(w.root, w.runID), data, w.Hooks); err != nil {
		if errors.Is(err, ErrMaybeVisible) {
			w.snapUncertain = true
		}
		return err
	}
	prev := w.snap
	w.snap = cloneSnapshot(next)
	emitSaveEvents(w, prev, next)
	return nil
}

func snapApprovalEqual(a, b Approval) bool {
	aj, err := json.Marshal(a)
	if err != nil {
		return false
	}
	bj, err := json.Marshal(b)
	if err != nil {
		return false
	}
	return string(aj) == string(bj)
}

// checkConfirmed requires every referenced result to have confirmed
// durable installation by this writer. Artifacts confirmed through
// StoreResult, ReconcileResult, Acquire or Reconcile qualify; a merely
// visible file never authorizes a reference.
func (w *Writer) checkConfirmed(refs []uint64) error {
	for _, seq := range refs {
		if !w.confirmed[seq] {
			return fmt.Errorf("state: result %d installation durability is unconfirmed; reconcile it before referencing", seq)
		}
	}
	return nil
}

// StoreResult durably installs one immutable result artifact for the
// writer's persisted operation intent, selected by sequence. The artifact must match the
// durable intent in sequence, kind, task and applicable candidate and
// parent identity: results cannot be preinstalled before their intent
// exists, and a new intent can never adopt a foreign artifact. The artifact
// must be synced before any snapshot references it, and an existing
// sequence is never overwritten. A post-rename failure marks the writer
// uncertain; ReconcileResult establishes the artifact's durability.
func (w *Writer) StoreResult(res Result) error {
	if w.lock == nil {
		return fmt.Errorf("state: writer is closed")
	}
	if w.snapUncertain || w.resUncertain {
		return fmt.Errorf("state: writer has unresolved durability uncertainty, reconcile first: %w", ErrMaybeVisible)
	}
	if res.Phase == "attested-interruption" {
		return fmt.Errorf("state: attested interruptions require explicit settlement")
	}
	if err := validateResult(res); err != nil {
		return err
	}
	if res.RunID != w.runID {
		return fmt.Errorf("state: result run mismatch")
	}
	op := w.snap.operation(res.Seq)
	if op == nil {
		return fmt.Errorf("state: result seq %d has no matching operation intent", res.Seq)
	}
	if err := operationMatchesResult(op, res); err != nil {
		return err
	}
	path := resultPath(w.root, w.runID, res.Seq)
	if _, err := os.Lstat(path); err == nil {
		return fmt.Errorf("state: result seq %d is immutable: %w", res.Seq, ErrResultExists)
	}
	data, err := json.Marshal(res)
	if err != nil {
		return fmt.Errorf("state: cannot encode result: %w", err)
	}
	if err := writeFileDurable(ResultsDir(w.root, w.runID), path, data, w.Hooks); err != nil {
		if errors.Is(err, ErrMaybeVisible) {
			w.resUncertain = true
		}
		return err
	}
	if w.confirmed == nil {
		w.confirmed = map[uint64]bool{}
	}
	w.confirmed[res.Seq] = true
	return nil
}

// LoadResult reads one installed result artifact without taking the lock.
func LoadResult(root, runID string, seq uint64) (Result, error) {
	var zero Result
	if seq == 0 {
		return zero, fmt.Errorf("state: result seq must be positive")
	}
	if err := ValidateRunID(runID); err != nil {
		return zero, err
	}
	canon, err := CanonicalRoot(root)
	if err != nil {
		return zero, err
	}
	data, err := os.ReadFile(resultPath(canon, runID, seq))
	if err != nil {
		return zero, fmt.Errorf("state: cannot read result %d: %w", seq, err)
	}
	r, err := parseResult(data)
	if err != nil {
		return zero, err
	}
	if r.RunID != runID || r.Seq != seq {
		return zero, fmt.Errorf("state: result %d identity mismatch", seq)
	}
	return r, nil
}

// CheckResultRefs verifies that every result referenced by the snapshot is
// installed and valid. Unreferenced artifacts are ignored: they can never
// authorize a transition on their own.
func CheckResultRefs(root, runID string, snap Snapshot) error {
	for _, seq := range snap.ResultRefs {
		if _, err := LoadResult(root, runID, seq); err != nil {
			return fmt.Errorf("state: referenced result %d is not installed: %w", seq, err)
		}
	}
	return nil
}

// RequireResult reports whether a result sequence authorizes progress under
// the snapshot. An orphaned artifact left by an interrupted write is not
// referenced and fails closed here.
func RequireResult(snap Snapshot, seq uint64) error {
	if !snap.ReferencesResult(seq) {
		return fmt.Errorf("state: result %d is not referenced and cannot authorize a transition", seq)
	}
	return nil
}

// CheckLaunchAllowed checks the root-wide execution fence using the writer's
// exclusive ownership. A visibility-only reconciliation from any run is
// insufficient until its snapshot directory is synced.
func (w *Writer) CheckLaunchAllowed() error {
	if !w.Durable() {
		return fmt.Errorf("state: writer has no durable execution ownership: %w", ErrFenced)
	}
	return checkLaunchAllowed(w.root, w.Hooks)
}

// CheckOwnedLaunchAllowed permits explicitly listed, durable operations in
// this writer's run while preserving the root-wide fence for every other
// run and every unlisted or uncertain operation.
func (w *Writer) CheckOwnedLaunchAllowed(owned []uint64) error {
	if !w.Durable() {
		return fmt.Errorf("state: writer has no durable execution ownership: %w", ErrFenced)
	}
	allow := map[uint64]bool{}
	for _, seq := range owned {
		if seq <= w.ownedAfter {
			return fmt.Errorf("state: operation %d predates this writer's ownership: %w", seq, ErrFenced)
		}
		if seq == 0 || allow[seq] {
			return fmt.Errorf("state: invalid owned operation list: %w", ErrFenced)
		}
		allow[seq] = true
	}
	canon := w.root
	runs, err := os.ReadDir(filepath.Join(canon, runsDirName))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("state: cannot list runs: %w", err)
	}
	for _, e := range runs {
		if !e.IsDir() || ValidateRunID(e.Name()) != nil {
			continue
		}
		snap, err := loadFrom(canon, e.Name())
		if err != nil {
			return fmt.Errorf("state: run %s snapshot unreadable, execution fenced: %v", e.Name(), err)
		}
		if e.Name() != w.runID {
			if snap.HasUnresolvedExecution() {
				return fmt.Errorf("state: run %s has unresolved execution: %w", e.Name(), ErrFenced)
			}
		} else {
			if snap.RecoveryIntegrityHold {
				return fmt.Errorf("state: run %s has an unresolved integrity hold: %w", e.Name(), ErrFenced)
			}
			seen := map[uint64]bool{}
			for _, op := range snap.allOperations() {
				if op == nil {
					continue
				}
				if !allow[op.Seq] || (op.State != OpIntended && op.State != OpStarted) {
					return fmt.Errorf("state: operation %d is not an allowed owned launch: %w", op.Seq, ErrFenced)
				}
				seen[op.Seq] = true
			}
			for seq := range allow {
				if !seen[seq] {
					return fmt.Errorf("state: operation %d is not an outstanding owned launch: %w", seq, ErrFenced)
				}
			}
		}
		if err := syncDir(RunDir(canon, e.Name()), w.Hooks); err != nil {
			return fmt.Errorf("state: cannot establish run %s snapshot durability: %w: %w: %w", e.Name(), err, ErrFenced, ErrMaybeVisible)
		}
	}
	return nil
}

// CheckLaunchAllowed checks the root-wide fence without acquiring a lock.
// A caller authorizing execution must already hold the writer lock. Use
// Load for lock-free inspection without synchronizing snapshot directories.
func CheckLaunchAllowed(root string) error {
	return checkLaunchAllowed(root, defaultHooks())
}

func checkLaunchAllowed(root string, hooks FileHooks) error {
	canon, err := CanonicalRoot(root)
	if err != nil {
		return err
	}
	runs := filepath.Join(canon, runsDirName)
	dirEntries, err := os.ReadDir(runs)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return fmt.Errorf("state: cannot list runs: %w", err)
	}
	for _, e := range dirEntries {
		if !e.IsDir() {
			continue
		}
		if ValidateRunID(e.Name()) != nil {
			continue
		}
		snap, err := loadFrom(canon, e.Name())
		if err != nil {
			return fmt.Errorf("state: run %s snapshot unreadable, execution fenced: %v", e.Name(), err)
		}
		if snap.HasUnresolvedExecution() {
			return fmt.Errorf("state: run %s has unresolved execution: %w", e.Name(), ErrFenced)
		}
		// A previous writer may have released the lock after a failed
		// post-rename sync. Establish durability before trusting the
		// visible snapshot that lifts the fence, even for another run.
		if err := syncDir(RunDir(canon, e.Name()), hooks); err != nil {
			return fmt.Errorf("state: cannot establish run %s snapshot durability: %w: %w: %w", e.Name(), err, ErrFenced, ErrMaybeVisible)
		}
	}
	return nil
}

// PaidIntent records a paid intent together with its reservation so a test
// or controller can persist both atomically in one snapshot revision.
func PaidIntent(seq uint64, kind, taskID, role string, allowanceMs int64) *Operation {
	op := &Operation{
		Seq:                 seq,
		Kind:                kind,
		TaskID:              taskID,
		Role:                role,
		Paid:                true,
		ReservedInvocation:  true,
		InFlightAllowanceMs: allowanceMs,
		State:               OpIntended,
	}
	switch role {
	case RoleDeveloper:
		op.ReservedAttempt = true
	case RoleReviewer:
		if kind == OpDevelop {
			op.ReservedLead = true
		} else {
			op.ReservedCycle = true
		}
	}
	return op
}

// PaidLeadIntent records a direct technical-lead implementation intent: the
// reviewer invocation budget is shared with review while the task counter is
// the separate lead correction ledger.
func PaidLeadIntent(seq uint64, taskID string, allowanceMs int64) *Operation {
	return &Operation{
		Seq:                 seq,
		Kind:                OpDevelop,
		TaskID:              taskID,
		Role:                RoleReviewer,
		Paid:                true,
		ReservedInvocation:  true,
		ReservedLead:        true,
		InFlightAllowanceMs: allowanceMs,
		State:               OpIntended,
	}
}

// PaidReviewIntent records a structured review intent.
func PaidReviewIntent(seq uint64, taskID string, allowanceMs int64) *Operation {
	return &Operation{
		Seq:                 seq,
		Kind:                OpReview,
		TaskID:              taskID,
		Role:                RoleReviewer,
		Paid:                true,
		ReservedInvocation:  true,
		ReservedCycle:       true,
		InFlightAllowanceMs: allowanceMs,
		State:               OpIntended,
	}
}

// SettleAttestedInterruption records an attested interruption for an
// outstanding intent that has no result artifact. It expresses an
// interruption without phase success, preserves the original binding and
// reservation, and obeys result-before-snapshot durability.
//
// The operation must be outstanding (intended or started) with no referenced
// result, or a previously stored attested interruption from an interrupted
// settlement. The supplied detail must name the attested action (retry or
// block) and the cleanup proof must be non-empty. Cleanup attestation stays
// distinct from the original outcome: the new result is Passed=false with
// confirmed cleanup. On success the operation is marked completed with
// confirmed cleanup and referenced, but it is left in place for the caller
// to clear while recording the safe task disposition. A crash between the
// result write and the snapshot write leaves an orphan attested result that
// a later settlement can adopt deterministically.
func (w *Writer) SettleAttestedInterruption(seq uint64, action, detail, cleanupDetail string) error {
	if w.lock == nil {
		return fmt.Errorf("state: writer is closed")
	}
	if w.snapUncertain || w.resUncertain {
		return fmt.Errorf("state: writer has unresolved durability uncertainty, reconcile first: %w", ErrMaybeVisible)
	}
	if seq == 0 {
		return fmt.Errorf("state: result seq must be positive")
	}
	if action != "retry" && action != "block" {
		return fmt.Errorf("state: attested action must be retry or block")
	}
	if strings.TrimSpace(detail) == "" {
		return fmt.Errorf("state: attested interruption requires detail")
	}
	if strings.TrimSpace(cleanupDetail) == "" {
		return fmt.Errorf("state: attested interruption requires cleanup proof")
	}
	if err := checkText(detail, "attested interruption detail", maxResultDetail); err != nil {
		return err
	}
	if err := checkText(cleanupDetail, "attested cleanup detail", maxCleanupDetail); err != nil {
		return err
	}
	op := w.snap.operation(seq)
	if op == nil {
		return fmt.Errorf("state: operation %d is not outstanding", seq)
	}
	if op.State == OpCompleted {
		if op.AttestedAction == action {
			// Idempotent continuation after the result and snapshot were
			// durably written but before task disposition completed.
			return nil
		}
		return fmt.Errorf("state: operation %d is already completed", seq)
	}
	if w.snap.ReferencesResult(seq) {
		return fmt.Errorf("state: operation %d already references a result", seq)
	}
	res := Result{
		Version: SnapshotVersion, Seq: seq, RunID: w.runID, Kind: op.Kind,
		TaskID: op.TaskID, TaskParent: op.TaskParent, Candidate: op.Candidate, Attempt: op.Attempt,
		VerificationCheckout: op.VerificationCheckout,
		Passed:               false, Phase: "attested-interruption", Detail: detail,
		DurationMs: 0, PID: op.PID, PGID: op.PGID, SessionID: op.SessionID, Native: op.Native,
		GitProcesses: append([]GitProcess(nil), op.GitProcesses...),
		Cleanup:      CleanupConfirmed, CleanupDetail: cleanupDetail,
	}
	if err := validateResult(res); err != nil {
		return err
	}
	if err := operationMatchesResult(op, res); err != nil {
		return err
	}
	path := resultPath(w.root, w.runID, seq)
	if _, err := os.Lstat(path); err == nil {
		existing, err := LoadResult(w.root, w.runID, seq)
		if err != nil {
			return fmt.Errorf("state: attested interruption %d is unreadable: %w", seq, err)
		}
		if existing.Phase != "attested-interruption" || existing.Passed || existing.Cleanup != CleanupConfirmed {
			return fmt.Errorf("state: result seq %d is immutable: %w", seq, ErrResultExists)
		}
		if existing.Detail != detail || existing.CleanupDetail != cleanupDetail {
			return fmt.Errorf("state: existing attested result does not match action evidence")
		}
		if err := operationMatchesResult(op, existing); err != nil {
			return fmt.Errorf("state: existing attested result does not match operation %d: %w", seq, err)
		}
		if err := w.ReconcileResult(seq); err != nil {
			return err
		}
		res = existing
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("state: cannot inspect result %d: %w", seq, err)
	} else {
		data, err := json.Marshal(res)
		if err != nil {
			return fmt.Errorf("state: cannot encode result: %w", err)
		}
		if err := writeFileDurable(ResultsDir(w.root, w.runID), path, data, w.Hooks); err != nil {
			if errors.Is(err, ErrMaybeVisible) {
				w.resUncertain = true
			}
			return err
		}
		if w.confirmed == nil {
			w.confirmed = map[uint64]bool{}
		}
		w.confirmed[seq] = true
	}
	next := cloneSnapshot(w.snap)
	next.Revision++
	next.UpdatedAt = time.Now().UTC().Format(time.RFC3339Nano)
	target := next.operation(seq)
	target.State = OpCompleted
	target.Cleanup = CleanupConfirmed
	target.CleanupDetail = cleanupDetail
	target.AttestedAction = action
	if !next.ReferencesResult(seq) {
		next.ResultRefs = append(next.ResultRefs, seq)
	}
	for i := range next.Tasks {
		if next.Tasks[i].ID == op.TaskID {
			if next.Tasks[i].LastOperationSeq < seq {
				next.Tasks[i].LastOperationSeq = seq
			}
			break
		}
	}
	if err := validateSnapshot(next); err != nil {
		return err
	}
	if err := checkReservationAdvance(w.snap.Reservations, next.Reservations, op, target); err != nil {
		return err
	}
	if err := checkCompletionPreservation(w.root, w.runID, op, target); err != nil {
		return err
	}
	data, err := json.Marshal(next)
	if err != nil {
		return fmt.Errorf("state: cannot encode snapshot: %w", err)
	}
	if len(data) > maxSnapshotBytes {
		return fmt.Errorf("state: snapshot exceeds size bound")
	}
	if err := writeFileDurable(RunDir(w.root, w.runID), SnapshotPath(w.root, w.runID), data, w.Hooks); err != nil {
		if errors.Is(err, ErrMaybeVisible) {
			w.snapUncertain = true
		}
		return err
	}
	prevEv := w.snap
	w.snap = next
	emitSaveEvents(w, prevEv, next)
	return nil
}
