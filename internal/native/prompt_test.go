package native

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/FraOre/doit/internal/validate"
)

func promptTestTask() validate.Task {
	return validate.Task{ID: "task-a", Title: "Prompt task", Instructions: "implement exactly this", AcceptanceCriteria: []string{"criterion ✓"}, Constraints: []string{"preserve the API"}}
}

func TestDeveloperPromptPreservesRequiredHandoff(t *testing.T) {
	h := &Handoff{Defects: "defect ✓", AffectedFiles: "internal/a.go", RecommendedFixes: "fix it", PreservationConstraints: "keep behavior", AcceptanceCriteria: "criterion", RegressionTests: "go test ./..."}
	p, err := BuildDeveloperPrompt(promptTestTask(), "op-1", h, "", "")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{h.Defects, h.AffectedFiles, h.RecommendedFixes, h.PreservationConstraints, h.AcceptanceCriteria, h.RegressionTests} {
		if !strings.Contains(p, want) {
			t.Fatalf("required handoff field %q missing", want)
		}
	}
}

func TestPromptRejectsOversizedRequiredContent(t *testing.T) {
	task := promptTestTask()
	task.Instructions = strings.Repeat("x", MaxPromptBytes)
	if _, err := BuildDeveloperPrompt(task, "op-1", nil, "", ""); err == nil || !strings.Contains(err.Error(), "exceeds 16 KiB") {
		t.Fatalf("oversized instructions must be rejected, got %v", err)
	}
	h := &Handoff{Defects: strings.Repeat("d", 2<<10), AffectedFiles: "a", RecommendedFixes: "f", PreservationConstraints: "p", AcceptanceCriteria: "c", RegressionTests: "r"}
	if _, err := BuildDeveloperPrompt(promptTestTask(), "op-1", h, "", ""); err == nil || !strings.Contains(err.Error(), "exceeds 1 KiB") {
		t.Fatalf("oversized required handoff must be rejected, got %v", err)
	}
}

func TestPromptTrimsOnlyOptionalEvidenceAtUTF8Boundary(t *testing.T) {
	optional := strings.Repeat("é", MaxPromptBytes)
	p, err := BuildDeveloperPrompt(promptTestTask(), "op-1", nil, "go test ./...", optional)
	if err != nil {
		t.Fatal(err)
	}
	if len(p) > MaxPromptBytes || !utf8.ValidString(p) || !strings.Contains(p, "truncated") {
		t.Fatalf("optional evidence must be bounded and marked: len=%d valid=%v", len(p), utf8.ValidString(p))
	}
	if !strings.Contains(p, "command: go test ./...") {
		t.Fatal("failed gate command was not preserved")
	}
}

func TestReviewPromptCarriesConstraintsAndPriorFindings(t *testing.T) {
	p, err := BuildReviewPrompt(promptTestTask(), "op-2", "parent", "candidate", 1, "verify:check passed", "prior blocking finding")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"preserve the API", "verify:check passed", "prior blocking finding", "Block only concrete defects", "Put minor defects", "Approve when no blocking defect remains", "Use block_reason only for verdict=blocked"} {
		if !strings.Contains(p, want) {
			t.Fatalf("review prompt missing %q", want)
		}
	}
}

func TestReviewPromptPreservesGateSummaryAtLimit(t *testing.T) {
	task := promptTestTask()
	task.Instructions = ""
	base, err := BuildReviewPrompt(task, "op-2", "parent", "candidate", 2, "")
	if err != nil {
		t.Fatal(err)
	}
	const summary = "Mandatory verification passed. Gates passed: 2."
	const marker = "[optional evidence truncated]"
	task.Instructions = strings.Repeat("x", MaxPromptBytes-len(base)-len(marker)-2)
	prompt, err := BuildReviewPrompt(task, "op-2", "parent", "candidate", 2, "verify:check passed")
	if err != nil {
		t.Fatal(err)
	}
	if len(prompt) != MaxPromptBytes || !strings.Contains(prompt, summary) ||
		!strings.Contains(prompt, marker) || strings.Contains(prompt, "verify:check passed") {
		t.Fatalf("expected required gate summary and trimmed detail at the limit, got %d bytes", len(prompt))
	}
	for _, tc := range []struct {
		name      string
		remaining int
	}{
		{name: "required content fills the limit", remaining: 0},
		{name: "one byte short of marker", remaining: len(marker) + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			task := task
			task.Instructions = strings.Repeat("x", MaxPromptBytes-len(base)-tc.remaining)
			required, err := BuildReviewPrompt(task, "op-2", "parent", "candidate", 2, "")
			if err != nil {
				t.Fatal(err)
			}
			prompt, err := BuildReviewPrompt(task, "op-2", "parent", "candidate", 2, strings.Repeat("é", 32))
			if err != nil {
				t.Fatal(err)
			}
			if prompt != required || len(prompt) != MaxPromptBytes-tc.remaining ||
				!utf8.ValidString(prompt) || !strings.Contains(prompt, summary) {
				t.Fatalf("expected the intact required review prompt, got %d bytes", len(prompt))
			}
		})
	}
	task.Instructions = strings.Repeat("x", MaxPromptBytes-len(base)+1)
	if _, err := BuildReviewPrompt(task, "op-2", "parent", "candidate", 2, ""); err == nil || !strings.Contains(err.Error(), "exceeds 16 KiB") {
		t.Fatalf("expected oversized required review prompt to be rejected, got %v", err)
	}
}
