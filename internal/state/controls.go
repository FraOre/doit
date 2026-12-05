// Package state controls carry generation-bound pause and stop requests.
//
// The controller is the sole snapshot writer. Operators queue one-shot
// requests from another terminal without taking the writer lock. Each request
// binds to the active controller generation so duplicates have no additional
// effect, stale requests cannot control a replacement writer, and stop wins
// over pause. The controller polls the sidecars on its own goroutine and
// applies them at durable boundaries.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

const (
	controlPauseFile   = "control-pause.json"
	controlStopFile    = "control-stop.json"
	writerIdentityFile = "writer.active"
)

// ErrControlInapplicable reports a control request for a run that cannot be
// controlled in its current status.
var ErrControlInapplicable = errors.New("state: control request inapplicable for run status")

// ControlRequest is one atomic one-shot pause or stop request bound to the
// active controller generation.
type ControlRequest struct {
	Version     int    `json:"version"`
	Generation  uint64 `json:"generation"`
	RequestedAt string `json:"requested_at"`
}

// ControlPausePath returns the pause request sidecar for a run.
func ControlPausePath(root, runID string) string {
	return filepath.Join(RunDir(root, runID), controlPauseFile)
}

// ControlStopPath returns the stop request sidecar for a run.
func ControlStopPath(root, runID string) string {
	return filepath.Join(RunDir(root, runID), controlStopFile)
}

// WriterActive reports whether the state root currently has a live writer.
// It opens the existing lock inode without creating one and attempts a
// non-blocking exclusive lock. A held lock means another writer is active;
// a free lock (or missing inode) means no writer is present.
func WriterActive(root string) bool {
	canon, err := CanonicalRoot(root)
	if err != nil {
		return false
	}
	path := LockPath(canon)
	f, err := os.OpenFile(path, os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := tryLockExclusive(f); err != nil {
		return true
	}
	_ = unlockExclusive(f)
	return false
}

// WriterActiveFor reports whether the active state-root writer owns the
// requested run. The stable lock remains the authority; the atomically
// replaced identity sidecar only distinguishes which run holds it.
func WriterActiveFor(root, runID string) bool {
	if err := ValidateRunID(runID); err != nil {
		return false
	}
	canon, err := CanonicalRoot(root)
	if err != nil {
		return false
	}
	f, err := os.OpenFile(LockPath(canon), os.O_RDWR, 0o600)
	if err != nil {
		return false
	}
	defer f.Close()
	if err := tryLockExclusive(f); err == nil {
		_ = unlockExclusive(f)
		return false
	}
	data, err := os.ReadFile(filepath.Join(canon, writerIdentityFile))
	return err == nil && string(data) == runID
}

// setWriterIdentity publishes the lock holder's run ID atomically. It is
// diagnostic metadata only; flock continues to determine writer ownership.
func setWriterIdentity(lock *os.File, runID string) error {
	path := filepath.Join(filepath.Dir(lock.Name()), writerIdentityFile)
	fail := func(err error) error {
		// The lock is still held by the caller. If publication fails, remove
		// any older run ID so readers do not mistake it for this lock holder.
		_ = os.Remove(path)
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".writer-active-*")
	if err != nil {
		return fail(err)
	}
	tmpPath := tmp.Name()
	defer os.Remove(tmpPath)
	if err := tmp.Chmod(0o600); err != nil {
		tmp.Close()
		return fail(err)
	}
	if _, err := tmp.WriteString(runID); err != nil {
		tmp.Close()
		return fail(err)
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return fail(err)
	}
	if err := tmp.Close(); err != nil {
		return fail(err)
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return fail(err)
	}
	return nil
}

// ReadControlRequests returns the bound generations for queued pause and stop
// requests. A missing or unreadable sidecar means no request. Corrupt
// sidecars are ignored so a torn control write can never fence execution.
func ReadControlRequests(root, runID string) (pauseGen, stopGen uint64) {
	if err := ValidateRunID(runID); err != nil {
		return 0, 0
	}
	canon, err := CanonicalRoot(root)
	if err != nil {
		return 0, 0
	}
	pauseGen = readControlGen(ControlPausePath(canon, runID))
	stopGen = readControlGen(ControlStopPath(canon, runID))
	return pauseGen, stopGen
}

func readControlGen(path string) uint64 {
	data, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	var req ControlRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return 0
	}
	if req.Version != SnapshotVersion || req.Generation == 0 {
		return 0
	}
	return req.Generation
}

// ClearControlRequests removes queued pause and stop sidecars. The controller
// calls it after applying a request or discarding a stale one.
func ClearControlRequests(root, runID string) {
	if err := ValidateRunID(runID); err != nil {
		return
	}
	canon, err := CanonicalRoot(root)
	if err != nil {
		return
	}
	_ = os.Remove(ControlPausePath(canon, runID))
	_ = os.Remove(ControlStopPath(canon, runID))
}

// ClearStaleControlRequests removes sidecars that do not match the active
// generation so a replacement writer never observes a stale request.
func ClearStaleControlRequests(root, runID string, generation uint64) {
	pauseGen, stopGen := ReadControlRequests(root, runID)
	canon, err := CanonicalRoot(root)
	if err != nil {
		return
	}
	if pauseGen != 0 && pauseGen != generation {
		_ = os.Remove(ControlPausePath(canon, runID))
	}
	if stopGen != 0 && stopGen != generation {
		_ = os.Remove(ControlStopPath(canon, runID))
	}
}

// NativeMarkerFile is the empty sidecar marking a run created through public
// native execution. Resume uses it to select the native backend without
// reopening the original config for fake runs.
const NativeMarkerFile = "native"

// MarkNativeRun records that a run uses the public native backend.
func MarkNativeRun(root, runID string) {
	if err := ValidateRunID(runID); err != nil {
		return
	}
	canon, err := CanonicalRoot(root)
	if err != nil {
		return
	}
	path := filepath.Join(RunDir(canon, runID), NativeMarkerFile)
	_ = os.WriteFile(path, []byte("native\n"), 0o600)
}

// IsNativeRun reports whether a run was created through public native
// execution.
func IsNativeRun(root, runID string) bool {
	if err := ValidateRunID(runID); err != nil {
		return false
	}
	canon, err := CanonicalRoot(root)
	if err != nil {
		return false
	}
	_, err = os.Lstat(filepath.Join(RunDir(canon, runID), NativeMarkerFile))
	return err == nil
}

func writeControlRequest(root, runID, path string, generation uint64) (duplicate bool, err error) {
	if generation == 0 {
		return false, fmt.Errorf("state: control request requires a generation")
	}
	canon, err := CanonicalRoot(root)
	if err != nil {
		return false, err
	}
	runDir := RunDir(canon, runID)
	if _, err := os.Lstat(runDir); err != nil {
		return false, fmt.Errorf("state: cannot inspect run directory: %w", err)
	}
	if existing := readControlGen(path); existing == generation {
		return true, nil
	}
	req := ControlRequest{
		Version:     SnapshotVersion,
		Generation:  generation,
		RequestedAt: time.Now().UTC().Format(time.RFC3339Nano),
	}
	data, err := json.Marshal(req)
	if err != nil {
		return false, fmt.Errorf("state: cannot encode control request: %w", err)
	}
	if err := writeFileDurable(runDir, path, data, defaultHooks()); err != nil {
		return false, err
	}
	return false, nil
}

// RequestPause queues an atomic one-shot pause bound to the snapshot's active
// generation. Pause is only applicable to a running run. Duplicate requests
// for the same generation have no additional effect.
func RequestPause(root, runID string) (duplicate bool, err error) {
	if err := ValidateRunID(runID); err != nil {
		return false, err
	}
	canon, err := CanonicalRoot(root)
	if err != nil {
		return false, err
	}
	snap, err := Load(canon, runID)
	if err != nil {
		return false, err
	}
	if snap.RunStatus != RunRunning {
		return false, fmt.Errorf("%w: pause requires a running run", ErrControlInapplicable)
	}
	return writeControlRequest(canon, runID, ControlPausePath(canon, runID), snap.Generation)
}

// RequestStop queues an atomic one-shot stop bound to the snapshot's active
// generation. Stop applies to created, paused and running runs. Terminal runs
// reject the request. Duplicates for the same generation have no effect.
func RequestStop(root, runID string) (duplicate bool, err error) {
	if err := ValidateRunID(runID); err != nil {
		return false, err
	}
	canon, err := CanonicalRoot(root)
	if err != nil {
		return false, err
	}
	snap, err := Load(canon, runID)
	if err != nil {
		return false, err
	}
	switch snap.RunStatus {
	case RunCreated, RunPaused, RunRunning:
	default:
		return false, fmt.Errorf("%w: stop requires an active run", ErrControlInapplicable)
	}
	return writeControlRequest(canon, runID, ControlStopPath(canon, runID), snap.Generation)
}
