// Package controller implements the MVP-06 single-task deterministic loop.
//
// It drives one approved task from initial developer implementation through
// mandatory gates, structured technical-lead review, bounded ordinary and
// lead corrections, independent final approval and guarded publication. All
// paid spawns reserve their invocation and task counter atomically before
// launch, subprocesses run sequentially through one shared runner with
// shortest-deadline clamping, and mandatory gate evidence comes only from
// the orchestrator.
package controller

import (
	"fmt"
)

// FormatOpID renders the operation identifier carried in agent envelopes.
func FormatOpID(seq uint64) string {
	return fmt.Sprintf("op-%06d", seq)
}
