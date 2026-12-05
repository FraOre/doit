package controller

import (
	"context"
	"strings"
	"time"

	"github.com/FraOre/doit/internal/state"
)

// reasonCodeOf exposes known controller reasons without publishing diagnostic
// text supplied by an agent, provider, or subprocess.
func reasonCodeOf(reason string) string {
	switch reason {
	case "":
		return ""
	case "stop requested by operator", "stop requested":
		return "stop_requested"
	case "operator pause requested":
		return "operator_pause"
	case "execution interrupted":
		return "execution_interrupted"
	}
	code, _, _ := strings.Cut(reason, ":")
	switch code {
	case "approval_mismatch", "workspace_drift", "verification_failed", "invalid_verdict",
		"session_unverified", "native_incompatible", "native_provider", "native_quota",
		"process_uncertain", "quota_limited", "usage_incomplete", "limit_reached",
		"reconciliation_required", "integration_conflict":
		return code
	case "approval drift":
		return "approval_mismatch"
	case "native preflight":
		return "native_incompatible"
	}
	return ""
}

// DisplayTaskBlockReason exposes the status code for a blocked task.
func DisplayTaskBlockReason(reason string) string {
	if reason == "" {
		return ""
	}
	if code := reasonCodeOf(reason); code != "" {
		return code
	}
	return "task_blocked"
}

// DisplayRunStatus maps a persisted snapshot plus writer liveness to the
// operator-visible status. A persisted running run without a writer is
// reported as interrupted.
func DisplayRunStatus(snap state.Snapshot, writerActive bool) string {
	if snap.RunStatus == state.RunRunning && !writerActive {
		return "interrupted"
	}
	return snap.RunStatus
}

// DisplayReasonCode returns the stable reason code for status output.
func DisplayReasonCode(snap state.Snapshot, writerActive bool) string {
	if snap.RunStatus == state.RunRunning && !writerActive {
		if code := reasonCodeOf(snap.StopReason); code != "" {
			return code
		}
		return "writer_gone"
	}
	if code := reasonCodeOf(snap.StopReason); code != "" {
		return code
	}
	if snap.StopReason != "" {
		return "run_held"
	}
	return ""
}

// checkControls polls generation-bound pause and stop sidecars on the
// controller goroutine. Stop wins over pause. A pause sets the run hold so
// no new work starts while in-flight phases reach durable boundaries with
// their deadlines still in force. A stop cancels the controller context so
// every active managed operation is cancelled; the caller records stopped
// only after cleanup is confirmed, or a pending stop when effects are
// uncertain. Duplicate requests for the same generation have no additional
// effect; stale requests for another generation are discarded.
func (p *planExecution) checkControls() bool {
	if p == nil || p.w == nil {
		return false
	}
	snap := p.w.Snapshot()
	gen := snap.Generation
	root, runID := snap.Approval.StateRoot, snap.RunID
	if root == "" || runID == "" {
		return false
	}
	pauseGen, stopGen := state.ReadControlRequests(root, runID)
	if stopGen != 0 && stopGen != gen {
		state.ClearStaleControlRequests(root, runID, gen)
		pauseGen, stopGen = state.ReadControlRequests(root, runID)
	} else if pauseGen != 0 && pauseGen != gen {
		state.ClearStaleControlRequests(root, runID, gen)
		pauseGen, stopGen = state.ReadControlRequests(root, runID)
	}
	if stopGen == gen {
		if p.hold == "" || !strings.HasPrefix(p.hold, "stop requested") {
			p.hold = "stop requested by operator"
		}
		p.cancel()
		return true
	}
	if pauseGen == gen {
		if p.hold == "" {
			p.hold = "operator pause requested"
		}
		return true
	}
	return false
}

// controlWatcher cancels the controller on a bound stop request observed
// from another terminal. It never writes snapshots; cancellation alone lets
// the managed runner signal only owned process groups. Pause needs no
// watcher: the controller checks before each launch and lets in-flight work
// finish with its deadline in force.
func controlWatcher(ctx context.Context, cancel context.CancelFunc, root, runID string, generation uint64) {
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_, stopGen := state.ReadControlRequests(root, runID)
			if stopGen == generation && stopGen != 0 {
				cancel()
				return
			}
		}
	}
}

// isStopHold reports whether the controller hold came from a stop request.
func isStopHold(hold string) bool {
	return strings.HasPrefix(hold, "stop requested")
}
