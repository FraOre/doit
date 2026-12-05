package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"strings"
	"time"

	"github.com/FraOre/doit/internal/state"
)

const logsUsage = "Usage: doit [--state-dir DIR] logs RUN_ID [--task ID] [--follow] [--json]\n"

var logsTaskRe = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)

func runLogs(globalStateDir string, args []string, stdout, stderr io.Writer) int {
	stateDir := globalStateDir
	stateDirSeen := globalStateDir != ""
	var runID, taskFilter string
	runSeen := false
	follow, jsonOut := false, false
	followSeen, jsonSeen, taskSeen := false, false, false
	i := 0
	for i < len(args) {
		a := args[i]
		switch a {
		case "--state-dir":
			if stateDirSeen {
				fmt.Fprintln(stderr, "duplicate --state-dir")
				return 2
			}
			stateDirSeen = true
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --state-dir")
				return 2
			}
			stateDir = args[i+1]
			i += 2
		case "--task":
			if taskSeen {
				fmt.Fprintln(stderr, "duplicate --task")
				return 2
			}
			taskSeen = true
			if i+1 >= len(args) {
				fmt.Fprintln(stderr, "missing value for --task")
				return 2
			}
			taskFilter = args[i+1]
			i += 2
		case "--follow":
			if followSeen {
				fmt.Fprintln(stderr, "duplicate --follow")
				return 2
			}
			followSeen = true
			follow = true
			i++
		case "--json":
			if jsonSeen {
				fmt.Fprintln(stderr, "duplicate --json")
				return 2
			}
			jsonSeen = true
			jsonOut = true
			i++
		case "--":
			i++
			if i < len(args) {
				fmt.Fprintf(stderr, "too many arguments %q\n", args[i])
				return 2
			}
		default:
			if strings.HasPrefix(a, "-") {
				fmt.Fprintf(stderr, "unknown flag %q\n", a)
				return 2
			}
			if runSeen {
				fmt.Fprintf(stderr, "too many arguments %q\n", a)
				return 2
			}
			runID, runSeen = a, true
			i++
		}
	}
	if !runSeen {
		fmt.Fprintln(stderr, "missing required RUN_ID")
		return 2
	}
	if err := state.ValidateRunID(runID); err != nil {
		fmt.Fprintln(stderr, "logs: invalid run ID")
		return 2
	}
	if taskFilter != "" && !logsTaskRe.MatchString(taskFilter) {
		fmt.Fprintln(stderr, "logs: invalid task ID")
		return 2
	}
	resolvedRoot, err := resolveResumeStateRoot(stateDir)
	if err != nil {
		fmt.Fprintln(stderr, "logs: cannot resolve state directory")
		return 2
	}
	// Verify the run exists without taking the writer lock. Readers never
	// mutate state.
	if _, err := state.Load(resolvedRoot, runID); err != nil {
		fmt.Fprintln(stderr, "logs: storage, integrity or internal failure; inspect the local run state")
		return 1
	}
	events, truncated, err := state.ReadEvents(resolvedRoot, runID)
	if err != nil {
		if errors.Is(err, state.ErrNoEvents) {
			if follow {
				return followLogEvents(resolvedRoot, runID, taskFilter, jsonOut, 0, stdout, stderr)
			}
			fmt.Fprintf(stderr, "logs: no events for run %s\n", runID)
			return 0
		}
		fmt.Fprintln(stderr, "logs: storage, integrity or internal failure; inspect the local run state")
		return 1
	}
	filtered := filterLogEvents(events, taskFilter)
	if jsonOut {
		for _, ev := range filtered {
			var buf bytes.Buffer
			enc := json.NewEncoder(&buf)
			enc.SetEscapeHTML(false)
			if err := enc.Encode(logJSONRecord(ev)); err != nil {
				fmt.Fprintln(stderr, "logs: cannot render output")
				return 1
			}
			fmt.Fprint(stdout, buf.String())
		}
	} else {
		for _, ev := range filtered {
			fmt.Fprintln(stdout, formatLogHuman(ev))
		}
	}
	if truncated {
		fmt.Fprintln(stderr, "logs: skipped incomplete trailing record")
	}
	if !follow {
		return 0
	}
	return followLogEvents(resolvedRoot, runID, taskFilter, jsonOut, lastLogSeq(events), stdout, stderr)
}

func logJSONRecord(ev state.Event) map[string]any {
	return map[string]any{
		"version":      1,
		"seq":          ev.Seq,
		"time":         ev.Time,
		"run_id":       ev.RunID,
		"task_id":      ev.TaskID,
		"operation_id": ev.OperationID,
		"kind":         ev.Kind,
		"reason_code":  ev.ReasonCode,
		"detail":       ev.Detail,
	}
}

func filterLogEvents(events []state.Event, task string) []state.Event {
	if task == "" {
		return events
	}
	out := make([]state.Event, 0, len(events))
	for _, ev := range events {
		if ev.TaskID == task {
			out = append(out, ev)
		}
	}
	return out
}

func lastLogSeq(events []state.Event) uint64 {
	var max uint64
	for _, ev := range events {
		if ev.Seq > max {
			max = ev.Seq
		}
	}
	return max
}

func formatLogHuman(ev state.Event) string {
	task := ev.TaskID
	if task == "" {
		task = "-"
	}
	op := ev.OperationID
	if op == "" {
		op = "-"
	}
	reason := ev.ReasonCode
	if reason == "" {
		reason = "-"
	}
	base := fmt.Sprintf("%d %s %s %s %s %s", ev.Seq, ev.Time, ev.Kind, task, op, reason)
	if strings.TrimSpace(ev.Detail) == "" {
		return base
	}
	return base + " " + ev.Detail
}

func logQuiescent(status string) bool {
	switch status {
	case state.RunPaused, state.RunCompleted, state.RunCompletedWithBlocked, state.RunFailed, state.RunStopped:
		return true
	default:
		return false
	}
}

// followLogEvents serves new complete records until the target writer exits
// or the run quiesces. It is read-only and scoped to this run: it never takes
// the writer lock, never mutates state, and exits on terminal or paused
// status even if a later run reuses the same state root.
func followLogEvents(root, runID, taskFilter string, jsonOut bool, lastSeq uint64, stdout, stderr io.Writer) int {
	reportedTruncated := false
	for {
		time.Sleep(50 * time.Millisecond)
		events, truncated, err := state.ReadEvents(root, runID)
		if err != nil {
			if errors.Is(err, state.ErrNoEvents) {
				// No stream yet: keep waiting only while a writer is live
				// and the run is not quiescent.
				snap, lerr := state.Load(root, runID)
				if lerr != nil {
					fmt.Fprintln(stderr, "logs: storage, integrity or internal failure; inspect the local run state")
					return 1
				}
				if logQuiescent(snap.RunStatus) {
					fmt.Fprintf(stderr, "logs: no events for run %s\n", runID)
					return 0
				}
				if !state.WriterActiveFor(root, runID) {
					fmt.Fprintf(stderr, "logs: no events for run %s\n", runID)
					return 0
				}
				continue
			}
			fmt.Fprintln(stderr, "logs: storage, integrity or internal failure; inspect the local run state")
			return 1
		}
		var fresh []state.Event
		for _, ev := range events {
			if ev.Seq > lastSeq {
				if taskFilter == "" || ev.TaskID == taskFilter {
					fresh = append(fresh, ev)
				}
				if ev.Seq > lastSeq {
					// Track the highest observed seq regardless of filter so
					// filtered-out records are not re-served.
					lastSeq = ev.Seq
				}
			}
		}
		// Emit in seq order (ReadEvents already orders).
		if jsonOut {
			for _, ev := range fresh {
				var buf bytes.Buffer
				enc := json.NewEncoder(&buf)
				enc.SetEscapeHTML(false)
				if err := enc.Encode(logJSONRecord(ev)); err != nil {
					fmt.Fprintln(stderr, "logs: cannot render output")
					return 1
				}
				fmt.Fprint(stdout, buf.String())
			}
		} else {
			for _, ev := range fresh {
				fmt.Fprintln(stdout, formatLogHuman(ev))
			}
		}
		if truncated && !reportedTruncated {
			fmt.Fprintln(stderr, "logs: skipped incomplete trailing record")
			reportedTruncated = true
		}
		snap, err := state.Load(root, runID)
		if err != nil {
			fmt.Fprintln(stderr, "logs: storage, integrity or internal failure; inspect the local run state")
			return 1
		}
		if logQuiescent(snap.RunStatus) {
			return 0
		}
		if !state.WriterActiveFor(root, runID) {
			return 0
		}
	}
}
