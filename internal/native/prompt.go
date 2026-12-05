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

func (h Handoff) Complete() bool {
	return strings.TrimSpace(h.Defects) != "" && strings.TrimSpace(h.AffectedFiles) != "" && strings.TrimSpace(h.RecommendedFixes) != "" && strings.TrimSpace(h.PreservationConstraints) != "" && strings.TrimSpace(h.AcceptanceCriteria) != "" && strings.TrimSpace(h.RegressionTests) != ""
}

// boundUTF8 truncates s to at most limit bytes at a UTF-8 boundary.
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

type promptBuilder struct {
	b        strings.Builder
	evidence strings.Builder
}

func (p *promptBuilder) optional(label, value string) {
	if value != "" {
		fmt.Fprintf(&p.evidence, "%s%s\n", label, strings.ToValidUTF8(value, "�"))
	}
}

func requiredString(name, value string) error {
	if !utf8.ValidString(value) {
		return fmt.Errorf("native: %s is not valid UTF-8", name)
	}
	return nil
}

func requiredHandoffField(name, value string) error {
	if err := requiredString("handoff "+name, value); err != nil {
		return err
	}
	if len(value) > 1<<10 {
		return fmt.Errorf("native: handoff %s exceeds 1 KiB", name)
	}
	return nil
}

func requiredTask(task validate.Task) error {
	for _, field := range []struct{ name, value string }{{"task ID", task.ID}, {"title", task.Title}, {"instructions", task.Instructions}} {
		if err := requiredString(field.name, field.value); err != nil {
			return err
		}
	}
	for _, c := range task.AcceptanceCriteria {
		if err := requiredString("acceptance criterion", c); err != nil {
			return err
		}
	}
	for _, c := range task.Constraints {
		if err := requiredString("constraint", c); err != nil {
			return err
		}
	}
	return nil
}

func finishPrompt(kind string, p *promptBuilder) (string, error) {
	out := p.b.String()
	if !utf8.ValidString(out) {
		return "", fmt.Errorf("native: %s prompt is not valid UTF-8", kind)
	}
	if len(out) > MaxPromptBytes {
		return "", fmt.Errorf("native: %s prompt exceeds 16 KiB (%d bytes)", kind, len(out))
	}
	evidence := p.evidence.String()
	remaining := MaxPromptBytes - len(out)
	if len(evidence) <= remaining {
		return out + evidence, nil
	}
	const marker = "\n[optional evidence truncated]\n"
	if remaining < len(marker) {
		return out, nil
	}
	evidence, _ = boundUTF8(evidence, remaining-len(marker))
	return out + evidence + marker, nil
}

// BuildDeveloperPrompt renders a bounded developer prompt. Approved task
// content and all handoff fields are required and never truncated. Optional
// gate diagnostics may be trimmed; the failed gate command is preserved.
func BuildDeveloperPrompt(task validate.Task, opID string, handoff *Handoff, gateCommand, gateDiagnostics string, priorDiagnostics ...string) (string, error) {
	if strings.TrimSpace(task.ID) == "" || strings.TrimSpace(opID) == "" {
		return "", fmt.Errorf("native: task and operation IDs are required")
	}
	if err := requiredTask(task); err != nil {
		return "", err
	}
	var fields []struct{ name, value string }
	if handoff != nil {
		if !handoff.Complete() {
			return "", fmt.Errorf("native: incomplete correction handoff cannot drive a fresh turn")
		}
		fields = []struct{ name, value string }{
			{"defects", handoff.Defects},
			{"affected_files", handoff.AffectedFiles},
			{"recommended_fixes", handoff.RecommendedFixes},
			{"preservation_constraints", handoff.PreservationConstraints},
			{"acceptance_criteria", handoff.AcceptanceCriteria},
			{"regression_tests", handoff.RegressionTests},
		}
		for _, field := range fields {
			if err := requiredHandoffField(field.name, field.value); err != nil {
				return "", err
			}
		}
	}
	if strings.TrimSpace(gateCommand) == "" && strings.TrimSpace(gateDiagnostics) != "" {
		return "", fmt.Errorf("native: gate diagnostics require a failed gate command")
	} else if err := requiredString("gate command", gateCommand); err != nil {
		return "", err
	}

	var p promptBuilder
	fmt.Fprintf(&p.b, "Task %s (operation %s)\n", task.ID, opID)
	if strings.TrimSpace(task.Title) != "" {
		fmt.Fprintf(&p.b, "Title: %s\n", task.Title)
	}
	fmt.Fprintf(&p.b, "Instructions:\n%s\n", task.Instructions)
	if len(task.AcceptanceCriteria) > 0 {
		p.b.WriteString("Acceptance criteria:\n")
		for i, c := range task.AcceptanceCriteria {
			fmt.Fprintf(&p.b, "%d. %s\n", i+1, c)
		}
	}
	if len(task.Constraints) > 0 {
		p.b.WriteString("Constraints:\n")
		for _, c := range task.Constraints {
			fmt.Fprintf(&p.b, "- %s\n", c)
		}
	}
	if len(task.Verification) > 0 {
		p.b.WriteString("Verification (orchestrator runs the full suite after your turn; run only the minimum targeted tests):\n")
		for _, g := range task.Verification {
			fmt.Fprintf(&p.b, "- %s: %q (cwd %q)\n", g.Name, g.Argv, g.Cwd)
		}
	}
	p.b.WriteString("Report exactly one final JSON envelope {version, task_id, operation_id, outcome, summary, block_reason}.\n")
	p.b.WriteString("Outcome is \"ready\" (sealable) or \"blocked\" (owner-level impediment in block_reason). Do not change approved requirements.\n")
	if len(fields) > 0 {
		p.b.WriteString("Correction handoff (self-contained, from structured review):\n")
		for _, field := range fields {
			fmt.Fprintf(&p.b, "%s: %s\n", field.name, field.value)
		}
	}
	if strings.TrimSpace(gateCommand) != "" {
		p.b.WriteString("Gate failure:\ncommand: ")
		p.b.WriteString(gateCommand)
		p.b.WriteByte('\n')
		p.optional("Gate diagnostics: ", gateDiagnostics)
	}
	for _, evidence := range priorDiagnostics {
		p.optional("Prior attempt diagnostics: ", evidence)
	}
	return finishPrompt("developer", &p)
}

// BuildReviewPrompt preserves the required gate-pass summary. Gate details
// and prior findings are supplemental evidence and may be truncated.
func BuildReviewPrompt(task validate.Task, opID, taskParent, candidate string, gateCount int, gateEvidence string, priorFindings ...string) (string, error) {
	if strings.TrimSpace(task.ID) == "" || strings.TrimSpace(opID) == "" {
		return "", fmt.Errorf("native: task and operation IDs are required")
	}
	if strings.TrimSpace(candidate) == "" {
		return "", fmt.Errorf("native: review requires a candidate commit")
	}
	if gateCount <= 0 {
		return "", fmt.Errorf("native: review requires passing gate evidence")
	}
	if err := requiredTask(task); err != nil {
		return "", err
	}
	if err := requiredString("candidate commit", candidate); err != nil {
		return "", err
	}
	var p promptBuilder
	fmt.Fprintf(&p.b, "Review task %s (operation %s)\n", task.ID, opID)
	if strings.TrimSpace(task.Title) != "" {
		fmt.Fprintf(&p.b, "Title: %s\n", task.Title)
	}
	fmt.Fprintf(&p.b, "Task instructions:\n%s\n", task.Instructions)
	if strings.TrimSpace(taskParent) != "" {
		fmt.Fprintf(&p.b, "Previous approved commit: %s\n", strings.TrimSpace(taskParent))
	}
	fmt.Fprintf(&p.b, "Candidate commit under review (immutable): %s\n", strings.TrimSpace(candidate))
	p.b.WriteString("Inspect the candidate and its diff locally. Run only targeted diagnostic tests within the review checkout isolation.\n")
	p.b.WriteString("Block only concrete defects that affect core functionality, data integrity, essential safety guarantees, or cause uncontrolled resource consumption. Put minor defects, rare edge cases with limited impact, speculative concerns, optional improvements, refactoring, and optimizations in the backlog. Approve when no blocking defect remains.\n")
	if len(task.AcceptanceCriteria) > 0 {
		p.b.WriteString("Acceptance criteria:\n")
		for i, c := range task.AcceptanceCriteria {
			fmt.Fprintf(&p.b, "%d. %s\n", i+1, c)
		}
	}
	if len(task.Constraints) > 0 {
		p.b.WriteString("Constraints:\n")
		for _, c := range task.Constraints {
			fmt.Fprintf(&p.b, "- %s\n", c)
		}
	}
	p.b.WriteString("Return exactly one review verdict JSON object per the embedded schema (version, task_id, operation_id, candidate_commit, verdict, summary, block_reason, findings, decisions, correction_handoff).\n")
	p.b.WriteString("Use block_reason only for verdict=blocked: provide a nonblank reason then, and an empty string for approved or changes_requested.\n")
	fmt.Fprintf(&p.b, "Mandatory verification passed. Gates passed: %d.\n", gateCount)
	if strings.TrimSpace(gateEvidence) != "" {
		p.optional("Gate details:\n", gateEvidence)
	}
	for _, finding := range priorFindings {
		p.optional("Prior finding: ", finding)
	}
	return finishPrompt("review", &p)
}
