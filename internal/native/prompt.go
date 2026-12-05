package native

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/FraOre/doit/internal/validate"
)

// Handoff carries the self-contained correction payload a fresh developer
// turn needs. It mirrors the protocol correction_handoff fields.
type Handoff struct {
	Defects                 string
	AffectedFiles           string
	RecommendedFixes        string
	PreservationConstraints string
	AcceptanceCriteria      string
	RegressionTests         string
}

// Complete reports whether every handoff field is nonblank.
func (h Handoff) Complete() bool {
	return strings.TrimSpace(h.Defects) != "" &&
		strings.TrimSpace(h.AffectedFiles) != "" &&
		strings.TrimSpace(h.RecommendedFixes) != "" &&
		strings.TrimSpace(h.PreservationConstraints) != "" &&
		strings.TrimSpace(h.AcceptanceCriteria) != "" &&
		strings.TrimSpace(h.RegressionTests) != ""
}

// Empty reports whether every handoff field is blank.
func (h Handoff) Empty() bool {
	return strings.TrimSpace(h.Defects) == "" &&
		strings.TrimSpace(h.AffectedFiles) == "" &&
		strings.TrimSpace(h.RecommendedFixes) == "" &&
		strings.TrimSpace(h.PreservationConstraints) == "" &&
		strings.TrimSpace(h.AcceptanceCriteria) == "" &&
		strings.TrimSpace(h.RegressionTests) == ""
}

// boundUTF8 truncates s to at most limit bytes at a UTF-8 boundary.
// It reports whether truncation occurred.
func boundUTF8(s string, limit int) (string, bool) {
	if len(s) <= limit {
		return s, false
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut], true
}

// gateSection renders bounded gate evidence for a correction prompt.
func gateSection(command, diagnostics string) string {
	var b strings.Builder
	b.WriteString("Gate failure:\n")
	cmd, cmdTrunc := boundUTF8(command, 1024)
	b.WriteString("command: " + cmd + "\n")
	if cmdTrunc {
		b.WriteString("[command truncated]\n")
	}
	diag, diagTrunc := boundUTF8(diagnostics, 4<<10)
	b.WriteString("diagnostics:\n" + diag + "\n")
	if diagTrunc {
		b.WriteString("[diagnostics truncated]\n")
	}
	return b.String()
}

// BuildDeveloperPrompt renders the bounded developer prompt for one turn.
// It carries the approved task context needed for a fresh session. A
// correction carries either the self-contained review handoff or the failed
// gate command with bounded diagnostics. Identity, approved requirements
// and blocking actions come first; evidence is bounded with truncation
// signals. An oversized required envelope is an input failure.
func BuildDeveloperPrompt(task validate.Task, opID string, handoff *Handoff, gateCommand, gateDiagnostics string) (string, error) {
	if strings.TrimSpace(task.ID) == "" || strings.TrimSpace(opID) == "" {
		return "", fmt.Errorf("native: task and operation IDs are required")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Task %s (operation %s)\n", task.ID, opID)
	if strings.TrimSpace(task.Title) != "" {
		t, trunc := boundUTF8(task.Title, 1024)
		fmt.Fprintf(&b, "Title: %s\n", t)
		if trunc {
			b.WriteString("[title truncated]\n")
		}
	}
	instr, instrTrunc := boundUTF8(task.Instructions, 4<<10)
	b.WriteString("Instructions:\n" + instr + "\n")
	if instrTrunc {
		b.WriteString("[instructions truncated]\n")
	}
	if len(task.AcceptanceCriteria) > 0 {
		b.WriteString("Acceptance criteria:\n")
		for i, c := range task.AcceptanceCriteria {
			v, trunc := boundUTF8(c, 1024)
			fmt.Fprintf(&b, "%d. %s\n", i+1, v)
			if trunc {
				b.WriteString("[criterion truncated]\n")
			}
		}
	}
	if len(task.Constraints) > 0 {
		b.WriteString("Constraints:\n")
		for _, c := range task.Constraints {
			v, trunc := boundUTF8(c, 1024)
			fmt.Fprintf(&b, "- %s\n", v)
			if trunc {
				b.WriteString("[constraint truncated]\n")
			}
		}
	}
	if len(task.Verification) > 0 {
		b.WriteString("Verification (orchestrator runs the full suite after your turn; run only the minimum targeted tests):\n")
		for _, g := range task.Verification {
			argv, trunc := boundUTF8(strings.Join(g.Argv, " "), 1024)
			fmt.Fprintf(&b, "- %s: %s (cwd %s)\n", g.Name, argv, g.Cwd)
			if trunc {
				b.WriteString("[verification truncated]\n")
			}
		}
	}
	b.WriteString("Report exactly one final JSON envelope {version, task_id, operation_id, outcome, summary, block_reason}.\n")
	b.WriteString("Outcome is \"ready\" (sealable) or \"blocked\" (owner-level impediment in block_reason). Do not change approved requirements.\n")
	if handoff != nil && !handoff.Empty() {
		if !handoff.Complete() {
			return "", fmt.Errorf("native: incomplete correction handoff cannot drive a fresh turn")
		}
		b.WriteString("Correction handoff (self-contained, from structured review):\n")
		fields := []struct {
			name  string
			value string
		}{
			{"defects", handoff.Defects},
			{"affected_files", handoff.AffectedFiles},
			{"recommended_fixes", handoff.RecommendedFixes},
			{"preservation_constraints", handoff.PreservationConstraints},
			{"acceptance_criteria", handoff.AcceptanceCriteria},
			{"regression_tests", handoff.RegressionTests},
		}
		for _, f := range fields {
			v, trunc := boundUTF8(f.value, 1024)
			fmt.Fprintf(&b, "%s: %s\n", f.name, v)
			if trunc {
				fmt.Fprintf(&b, "[%s truncated]\n", f.name)
			}
		}
	} else if strings.TrimSpace(gateCommand) != "" || strings.TrimSpace(gateDiagnostics) != "" {
		b.WriteString(gateSection(gateCommand, gateDiagnostics))
	}
	out := b.String()
	if !utf8.ValidString(out) {
		return "", fmt.Errorf("native: prompt is not valid UTF-8")
	}
	if len(out) > MaxPromptBytes {
		return "", fmt.Errorf("native: prompt exceeds 16 KiB (%d bytes)", len(out))
	}
	return out, nil
}

// BuildReviewPrompt renders the bounded review prompt for the immutable
// candidate. It carries the task, previous approved commit, candidate ID
// and bounded gate evidence so the reviewer can inspect the candidate and
// Git diff locally.
func BuildReviewPrompt(task validate.Task, opID, taskParent, candidate, gateEvidence string) (string, error) {
	if strings.TrimSpace(task.ID) == "" || strings.TrimSpace(opID) == "" {
		return "", fmt.Errorf("native: task and operation IDs are required")
	}
	if strings.TrimSpace(candidate) == "" {
		return "", fmt.Errorf("native: review requires a candidate commit")
	}
	var b strings.Builder
	fmt.Fprintf(&b, "Review task %s (operation %s)\n", task.ID, opID)
	if strings.TrimSpace(task.Title) != "" {
		t, trunc := boundUTF8(task.Title, 1024)
		fmt.Fprintf(&b, "Title: %s\n", t)
		if trunc {
			b.WriteString("[title truncated]\n")
		}
	}
	instr, instrTrunc := boundUTF8(task.Instructions, 4<<10)
	b.WriteString("Task instructions:\n" + instr + "\n")
	if instrTrunc {
		b.WriteString("[instructions truncated]\n")
	}
	if strings.TrimSpace(taskParent) != "" {
		fmt.Fprintf(&b, "Previous approved commit: %s\n", strings.TrimSpace(taskParent))
	}
	fmt.Fprintf(&b, "Candidate commit under review (immutable): %s\n", strings.TrimSpace(candidate))
	b.WriteString("Inspect the candidate and its diff locally. Run only targeted diagnostic tests within the review checkout isolation.\n")
	if strings.TrimSpace(gateEvidence) != "" {
		ev, trunc := boundUTF8(gateEvidence, 4<<10)
		b.WriteString("Gate evidence (mandatory suite passed):\n" + ev + "\n")
		if trunc {
			b.WriteString("[gate evidence truncated]\n")
		}
	}
	if len(task.AcceptanceCriteria) > 0 {
		b.WriteString("Acceptance criteria:\n")
		for i, c := range task.AcceptanceCriteria {
			v, trunc := boundUTF8(c, 1024)
			fmt.Fprintf(&b, "%d. %s\n", i+1, v)
			if trunc {
				b.WriteString("[criterion truncated]\n")
			}
		}
	}
	b.WriteString("Return exactly one review verdict JSON object per the embedded schema (version, task_id, operation_id, candidate_commit, verdict, summary, block_reason, findings, decisions, correction_handoff).\n")
	out := b.String()
	if !utf8.ValidString(out) {
		return "", fmt.Errorf("native: review prompt is not valid UTF-8")
	}
	if len(out) > MaxPromptBytes {
		return "", fmt.Errorf("native: review prompt exceeds 16 KiB (%d bytes)", len(out))
	}
	return out, nil
}
