package controller

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
)

// activeClocks tracks monotonic run and task execution budgets from their
// approved activation boundaries. The run clock starts when the controller
// enters running; the task clock starts when the task activates and runs
// while the controller is working on it. Live budgets are derived from the
// persisted base plus exact elapsed time, accumulated before rounding, so
// sub-millisecond segments and controller work (checkout preparation,
// sealing, verification setup, publication) are included. Uncertain
// debits stay separate in UncertainBudgetMs.
type activeClocks struct {
	runBaseMs  int64
	taskBaseMs int64
	runStart   time.Time
	taskStart  time.Time
}

func newActiveClocks(runBaseMs, taskBaseMs int64) *activeClocks {
	now := time.Now()
	return &activeClocks{
		runBaseMs:  runBaseMs,
		taskBaseMs: taskBaseMs,
		runStart:   now,
		taskStart:  now,
	}
}

func (c *activeClocks) liveRun() time.Duration {
	if c == nil {
		return 0
	}
	d := time.Duration(c.runBaseMs)*time.Millisecond + time.Since(c.runStart)
	if d < 0 {
		return 0
	}
	return d
}

func (c *activeClocks) liveTask() time.Duration {
	if c == nil {
		return 0
	}
	d := time.Duration(c.taskBaseMs)*time.Millisecond + time.Since(c.taskStart)
	if d < 0 {
		return 0
	}
	return d
}

func (c *activeClocks) liveRunMs() int64 {
	ms := c.liveRun().Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
}

func (c *activeClocks) liveTaskMs() int64 {
	ms := c.liveTask().Milliseconds()
	if ms < 0 {
		return 0
	}
	return ms
}

func (c *activeClocks) remainingRun(lim validate.Limits) time.Duration {
	return lim.RunTimeout - c.liveRun()
}

func (c *activeClocks) remainingTask(lim validate.Limits) time.Duration {
	return lim.TaskTimeout - c.liveTask()
}

// applyActive persists the live measured totals at a durable boundary. It
// takes the maximum to keep the ledger monotonic even if the clock is
// queried twice within the same millisecond.
func (c *activeClocks) applyActive(snap *state.Snapshot, taskID string) {
	if c == nil || snap == nil {
		return
	}
	liveRun := c.liveRunMs()
	if liveRun > snap.RunActiveMs {
		snap.RunActiveMs = liveRun
	}
	liveTask := c.liveTaskMs()
	for i := range snap.Tasks {
		if snap.Tasks[i].ID == taskID {
			if liveTask > snap.Tasks[i].ActiveMs {
				snap.Tasks[i].ActiveMs = liveTask
			}
		}
	}
}

// verifyExeIdentity rechecks an approved executable fingerprint before use.
// A replaced executable must never be executed as the approved one.
func verifyExeIdentity(path, expectedSHA string) error {
	if path == "" || expectedSHA == "" {
		return fmt.Errorf("controller: executable fingerprint is missing")
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("controller: cannot inspect executable: %v", err)
	}
	defer f.Close()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return fmt.Errorf("controller: cannot hash executable: %v", err)
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != strings.ToLower(expectedSHA) {
		return fmt.Errorf("controller: executable drift: %s identity mismatch", path)
	}
	return nil
}

// session history keys: implementation sessions are retained durably so a
// fresh review cannot reuse any earlier implementation identity. The
// Sessions map stays backward compatible: history entries use a distinct
// prefix and ordinary role keys keep their latest value.
const implHistoryPrefix = "impl-history:"
const reviewHistoryPrefix = "review-history:"

func recordImplSession(sessions map[string]string, sessionID string) {
	if sessions == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	// Keep the latest role keys intact; add a history entry keyed by the
	// session itself so earlier identities are never forgotten.
	key := implHistoryPrefix + sessionID
	if _, ok := sessions[key]; !ok {
		sessions[key] = sessionID
	}
}

func recordReviewSession(sessions map[string]string, sessionID string) {
	if sessions == nil || strings.TrimSpace(sessionID) == "" {
		return
	}
	key := reviewHistoryPrefix + sessionID
	if _, ok := sessions[key]; !ok {
		sessions[key] = sessionID
	}
}

func isImplSession(sessions map[string]string, sessionID string) bool {
	if strings.TrimSpace(sessionID) == "" {
		return false
	}
	for k, v := range sessions {
		if strings.HasPrefix(k, implHistoryPrefix) && v == sessionID {
			return true
		}
	}
	// Also consider the current role keys for backward compatibility with
	// snapshots written before history entries existed.
	return false
}

func collectImplSessions(sessions map[string]string) map[string]bool {
	out := map[string]bool{}
	for k, v := range sessions {
		if strings.HasPrefix(k, implHistoryPrefix) && v != "" {
			out[v] = true
		}
	}
	return out
}

func collectReviewSessions(sessions map[string]string) map[string]bool {
	out := map[string]bool{}
	for k, v := range sessions {
		if strings.HasPrefix(k, reviewHistoryPrefix) && v != "" {
			out[v] = true
		}
	}
	return out
}

// runGitIntent persists a durable unpaid Git intent before a side-effecting
// Git operation (workspace creation, sealing, verification setup). The
// intent authorizes the operation's process group and preserves evidence
// for recovery. It returns the operation sequence to be completed after the
// Git work.
func runGitIntent(w *state.Writer, taskID, taskParent, candidate string, clocks *activeClocks) (uint64, error) {
	snap := w.Snapshot()
	seq := snap.OpSeqHighWater + 1
	op := &state.Operation{
		Seq: seq, Kind: state.OpGit, TaskID: taskID, State: state.OpIntended,
		TaskParent: taskParent, Candidate: candidate,
	}
	if err := w.CheckLaunchAllowed(); err != nil {
		return 0, err
	}
	nxt := w.Snapshot()
	nxt.Revision++
	nxt.CurrentOperation = op
	if clocks != nil {
		clocks.applyActive(&nxt, taskID)
	}
	if err := w.Save(nxt); err != nil {
		return 0, err
	}
	return seq, nil
}

// completeGitIntent records the Git outcome and clears the intent when
// cleanup is confirmed. Uncertain cleanup keeps the root-wide fence intact
// for reconciliation. Durability failures are propagated.
func completeGitIntent(w *state.Writer, seq uint64, taskID, taskParent, candidate, detail string, durationMs int64, passed bool, cleanup, cleanupDetail string, clocks *activeClocks) error {
	res := state.Result{
		Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(),
		Kind: state.OpGit, TaskID: taskID, Passed: passed,
		DurationMs: durationMs, Detail: detail,
		Cleanup: cleanup, CleanupDetail: cleanupDetail,
		TaskParent: taskParent, Candidate: candidate, Phase: "git",
	}
	if err := w.StoreResult(res); err != nil {
		return err
	}
	nxt := w.Snapshot()
	nxt.Revision++
	nxt.CurrentOperation.State = state.OpCompleted
	nxt.CurrentOperation.Cleanup = cleanup
	nxt.CurrentOperation.CleanupDetail = cleanupDetail
	nxt.ResultRefs = append(append([]uint64{}, nxt.ResultRefs...), seq)
	if clocks != nil {
		clocks.applyActive(&nxt, taskID)
	} else {
		nxt.RunActiveMs += durationMs
		for i := range nxt.Tasks {
			if nxt.Tasks[i].ID == taskID {
				nxt.Tasks[i].ActiveMs += durationMs
			}
		}
	}
	if err := w.Save(nxt); err != nil {
		return err
	}
	// Clear only when cleanup is confirmed; uncertain keeps the fence.
	if cleanup != state.CleanupConfirmed {
		return nil
	}
	return clearCompletedOp(w)
}
