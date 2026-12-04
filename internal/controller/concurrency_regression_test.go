package controller

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FraOre/doit/internal/state"
)

func TestSchedulePlanCorrectsIntegratedCandidate(t *testing.T) {
	f, res, devs, revs := planFixture(t, []planTestTask{{id: "alpha"}, {id: "beta"}}, 2, nil)
	var original, correction string
	devs["beta"].Steps[0].Action = func(request DeveloperRequest) error {
		original = request.WorkDir
		if _, err := os.Stat(filepath.Join(original, "alpha.txt")); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("speculative checkout did not start at the approved base: %v", err)
		}
		return writeFileAction("beta.txt", "original\n")(request)
	}
	handoff := validHandoff()
	handoff.AffectedFiles = "beta.txt"
	revs["beta"].Steps = []ReviewStep{
		{Verdict: "changes_requested", Findings: []Finding{validFinding()}, Handoff: handoff},
		{Verdict: "approved"},
	}
	devs["beta"].Steps = append(devs["beta"].Steps, DeveloperStep{Action: func(request DeveloperRequest) error {
		correction = request.WorkDir
		if correction == original || request.ResumeID != "" || request.Handoff == nil || *request.Handoff != handoff {
			return fmt.Errorf("integrated correction did not receive a fresh checkout, session, and handoff")
		}
		alpha, err := os.ReadFile(filepath.Join(correction, "alpha.txt"))
		if err != nil || string(alpha) != "alpha\n" {
			return fmt.Errorf("integrated checkout lacks alpha work: %q, %v", alpha, err)
		}
		return writeFileAction("beta.txt", "corrected\n")(request)
	}})
	out := runPlanTest(t, f, res, devs, revs)
	if out.RunStatus != state.RunCompleted || out.Reservations.DeveloperAttempts["beta"] != 2 || original == "" || correction == "" {
		t.Fatalf("integrated correction failed: %+v", out)
	}
	content, err := os.ReadFile(filepath.Join(original, "beta.txt"))
	if err != nil || string(content) != "original\n" {
		t.Fatalf("original speculative work changed: %q, %v", content, err)
	}
	store := filepath.Join(state.RunDir(res.StateRoot, out.RunID), "git")
	if got := strings.TrimSpace(testGit(t, store, "show", out.ApprovedTip+":beta.txt")); got != "corrected" {
		t.Fatalf("published beta content = %q", got)
	}
}

func TestSchedulePlanHoldsAndDrainsAfterUncertainCleanup(t *testing.T) {
	f, _, devs, revs := planFixture(t, []planTestTask{{id: "alpha"}, {id: "beta"}, {id: "gamma"}}, 2, nil)
	betaStarted := filepath.Join(f.binDir, "beta-started")
	testWriteExe(t, f.binDir, "dev-tool", fmt.Sprintf(`#!/bin/sh
task=${PWD%%/*}
task=${task##*/}
case "$task" in
alpha)
    while [ ! -f %[1]q ]; do sleep 0.02; done
    ;;
beta)
    : > %[1]q
    exec sleep 30
    ;;
esac
`, betaStarted))
	devs["alpha"].Steps[0].SimulateUncertain = true
	res := validateSingle(t, f)
	out := runPlanTest(t, f, res, devs, revs)
	if out.RunStatus != state.RunPaused || out.ApprovedTip != "" || !strings.Contains(out.StopReason, "process_uncertain") ||
		out.Reservations.DeveloperInvocations != 2 || out.Reservations.DeveloperAttempts["gamma"] != 0 ||
		len(out.GateHistory) != 0 || len(out.ReviewHistory) != 0 {
		t.Fatalf("uncertain operation allowed another phase to advance: %+v", out)
	}
	snap := mustLoadSnapshot(t, f.stateDir, out.RunID)
	if len(snap.Operations) != 1 || snap.Operations[0].TaskID != "alpha" || snap.Operations[0].Cleanup != state.CleanupUncertain {
		t.Fatalf("hold did not preserve the uncertain operation: %+v", snap.Operations)
	}
	for _, inv := range out.Invocations {
		result, err := state.LoadResult(f.stateDir, out.RunID, inv.Seq)
		if err == nil && result.TaskID == "beta" && result.Cleanup == state.CleanupConfirmed {
			return
		}
	}
	t.Fatal("owned beta subprocess did not settle with durable cleanup evidence")
}

func TestSchedulePlanLeadTakeover(t *testing.T) {
	f, _, devs, revs := planFixture(t, []planTestTask{{id: "alpha"}, {id: "beta"}}, 2, nil)
	config, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatal(err)
	}
	withTakeover := strings.Replace(string(config), `"concurrent_developers": 2`,
		`"concurrent_developers": 2, "development_attempts": 1`, 1)
	if err := os.WriteFile(f.configPath, []byte(withTakeover), 0o600); err != nil {
		t.Fatal(err)
	}
	handoff := validHandoff()
	revs["alpha"].Steps = []ReviewStep{
		{Session: "alpha-review", Verdict: "changes_requested", Findings: []Finding{validFinding()}, Handoff: handoff},
		{Session: "alpha-acceptance", Verdict: "approved"},
	}
	devs["alpha"].Steps = append(devs["alpha"].Steps, DeveloperStep{
		Session: "alpha-lead",
		Action: func(request DeveloperRequest) error {
			if request.Handoff == nil || *request.Handoff != handoff || request.ResumeID != "" {
				return fmt.Errorf("lead takeover missing handoff or fresh session")
			}
			snap := mustLoadSnapshot(t, f.stateDir, currentRunIDForState(t, f.stateDir))
			op := snap.CurrentOperation
			if op == nil || op.Role != state.RoleReviewer || op.Kind != state.OpDevelop || !op.ReservedLead {
				return fmt.Errorf("lead takeover lacks its exclusive reviewer reservation")
			}
			for _, other := range snap.Operations {
				if other.Role == state.RoleReviewer {
					return fmt.Errorf("overlapping technical lead operation %d", other.Seq)
				}
			}
			return writeFileAction("alpha.txt", "takeover\n")(request)
		},
	})
	res := validateSingle(t, f)
	out := runPlanTest(t, f, res, devs, revs)
	if out.RunStatus != state.RunCompleted || out.Reservations.LeadCorrections["alpha"] != 1 {
		t.Fatalf("lead takeover did not settle: %+v", out)
	}
	for _, inv := range out.Invocations {
		if inv.Phase == "review:independent" && inv.SessionID == "alpha-acceptance" && inv.Passed {
			return
		}
	}
	t.Fatal("lead implementation was not independently reviewed")
}

func TestSchedulePlanActiveClocks(t *testing.T) {
	now := time.Unix(1, 0)
	newClock := func() *activeClocks {
		return &activeClocks{runStart: now, now: func() time.Time { return now }}
	}
	p := &planExecution{clock: newClock(), tasks: map[string]*scheduledTask{
		"alpha": {clock: newClock()}, "beta": {clock: newClock()},
	}}
	p.clock.plan = p
	alpha, beta := p.tasks["alpha"].clock, p.tasks["beta"].clock
	alpha.startTask()
	now = now.Add(2 * time.Second)
	beta.startTask()
	now = now.Add(3 * time.Second)
	alpha.stopTask()
	now = now.Add(3 * time.Second)
	beta.stopTask()
	now = now.Add(2 * time.Second)
	alpha.startTask()
	now = now.Add(2 * time.Second)
	alpha.stopTask()
	snap := state.Snapshot{Tasks: []state.TaskState{{ID: "alpha"}, {ID: "beta"}}}
	p.clock.applyActive(&snap, "")
	if snap.RunActiveMs != 12000 || snap.Tasks[0].ActiveMs != 7000 || snap.Tasks[1].ActiveMs != 6000 {
		t.Fatalf("run and task active time = %d, %d, %d", snap.RunActiveMs, snap.Tasks[0].ActiveMs, snap.Tasks[1].ActiveMs)
	}
}
