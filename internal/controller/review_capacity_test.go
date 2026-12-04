package controller

import (
	"os"
	"strings"
	"testing"

	"github.com/FraOre/doit/internal/state"
)

func TestSchedulePlanReviewCapacity(t *testing.T) {
	for _, tc := range []struct {
		name          string
		tasks         []planTestTask
		limit         string
		wantAttempts  map[string]int
		wantApprovals int
		correctFirst  bool
	}{
		{
			name:  "review spent before second developer",
			tasks: []planTestTask{{id: "alpha"}, {id: "beta"}},
			limit: "1", wantAttempts: map[string]int{"alpha": 1, "beta": 0}, wantApprovals: 1,
		},
		{
			name:  "blocked task releases claim",
			tasks: []planTestTask{{id: "alpha", blocked: true}, {id: "beta"}},
			limit: "1", wantAttempts: map[string]int{"alpha": 1, "beta": 1}, wantApprovals: 1,
		},
		{
			name:  "earlier dependent reserves its review",
			tasks: []planTestTask{{id: "alpha"}, {id: "child", deps: []string{"alpha"}}, {id: "beta"}},
			limit: "2", wantAttempts: map[string]int{"alpha": 1, "child": 1, "beta": 0}, wantApprovals: 2,
		},
		{
			name:  "earlier dependent keeps priority after an extra review",
			tasks: []planTestTask{{id: "alpha"}, {id: "child", deps: []string{"alpha"}}, {id: "beta"}},
			limit: "3", wantAttempts: map[string]int{"alpha": 2, "child": 1}, wantApprovals: 2, correctFirst: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, _, devs, revs := planFixture(t, tc.tasks, 2, nil)
			config, err := os.ReadFile(f.configPath)
			if err != nil {
				t.Fatal(err)
			}
			config = []byte(strings.Replace(string(config), `"concurrent_developers": 2`, `"concurrent_developers": 2, "reviewer_invocations": `+tc.limit, 1))
			if err := os.WriteFile(f.configPath, config, 0o600); err != nil {
				t.Fatal(err)
			}
			res := validateSingle(t, f)
			if tc.correctFirst {
				revs["alpha"].Steps = []ReviewStep{
					{Verdict: "changes_requested", Findings: []Finding{validFinding()}, Handoff: validHandoff()},
					{Verdict: "approved"},
				}
				devs["alpha"].Steps = append(devs["alpha"].Steps, DeveloperStep{})
			}
			out := runPlanTest(t, f, res, devs, revs)
			for id, want := range tc.wantAttempts {
				if got := out.Reservations.DeveloperAttempts[id]; got != want {
					t.Errorf("developer attempts for %s = %d, want %d", id, got, want)
				}
			}
			approvals := 0
			for _, task := range out.Tasks {
				if task.State == state.TaskApproved {
					approvals++
				}
			}
			wantReviews := tc.wantApprovals
			if tc.correctFirst {
				wantReviews++
			}
			if approvals != tc.wantApprovals || out.Reservations.ReviewerInvocations != wantReviews {
				t.Fatalf("approvals = %d, reservations = %d, want %d and %d: %+v", approvals, out.Reservations.ReviewerInvocations, tc.wantApprovals, wantReviews, out)
			}
		})
	}
}
