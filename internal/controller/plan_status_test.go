package controller

import (
	"testing"
	"time"

	"github.com/FraOre/doit/internal/state"
)

func TestProjectPlanStatusIncludesElapsedWaitsAndOperationIdentity(t *testing.T) {
	started := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	asOf := started.Add(90 * time.Minute)
	snap := state.Snapshot{
		RunID: "run-1", RunStatus: state.RunPaused, CreatedAt: started.Format(time.RFC3339),
		RunActiveMs: 12000, RunActiveIncomplete: true, UncertainBudgetMs: 3000,
		OpSeqHighWater: 7, ApprovedTip: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		Tasks: []state.TaskState{
			{ID: "alpha", State: state.TaskVerifying, ActivatedAt: started.Format(time.RFC3339), TaskParent: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", Candidate: "cccccccccccccccccccccccccccccccccccccccc", IntegratedCheckpoint: "cccccccccccccccccccccccccccccccccccccccc", ActiveMs: 7000},
			{ID: "beta", State: state.TaskPending, WaitReason: "integration_lane: waiting for alpha", ActiveMs: 5000},
			{ID: "done", State: state.TaskApproved},
		},
		CurrentOperation: &state.Operation{Seq: 5, TaskID: "alpha", Kind: state.OpVerify, State: state.OpStarted},
		Operations:       []*state.Operation{{Seq: 7, TaskID: "beta", Kind: state.OpDevelop, State: state.OpStarted}},
		Usage:            map[string]state.RoleUsage{state.RoleDeveloper: {Invocations: 2, InputTokens: 30}},
	}
	got := ProjectPlanStatus(snap, asOf)
	if got.ElapsedMs != 90*60*1000 || got.RunActiveMs != 12000 || !got.ActiveTimeIncomplete || got.UncertainBudgetMs != 3000 {
		t.Fatalf("run timing = %+v", got)
	}
	if len(got.Tasks) != 3 || got.Tasks[0].ID != "alpha" || got.Tasks[0].Phase != state.TaskVerifying ||
		got.Tasks[0].OperationSeq != 5 || got.Tasks[0].IntegratedCheckpoint != snap.Tasks[0].Candidate ||
		got.Tasks[1].ID != "beta" || got.Tasks[1].WaitReason == "" || got.Tasks[1].OperationSeq != 7 ||
		len(got.ActiveTasks) != 2 || got.ActiveTasks[0].ID != "alpha" || got.ActiveTasks[0].ActiveMs == nil ||
		got.ActiveTasks[1].ID != "beta" || got.ActiveTasks[1].OperationKind != state.OpDevelop {
		t.Fatalf("active task projection = %+v", got.Tasks)
	}
	if got.Usage[state.RoleDeveloper].Invocations != 2 {
		t.Fatalf("usage = %+v", got.Usage)
	}
}

func TestProjectPlanStatusFreezesTerminalElapsedAndKeepsUnstartedTasksNull(t *testing.T) {
	started := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC)
	ended := started.Add(time.Hour)
	snap := state.Snapshot{
		RunStatus: state.RunCompletedWithBlocked,
		CreatedAt: started.Add(-time.Hour).Format(time.RFC3339),
		StartedAt: started.Format(time.RFC3339), UpdatedAt: ended.Format(time.RFC3339),
		Tasks: []state.TaskState{
			{ID: "alpha", State: state.TaskApproved, ActivatedAt: started.Format(time.RFC3339), ActiveMs: 5000},
			{ID: "beta", State: state.TaskPending, WaitReason: "dependency_blocked: alpha"},
		},
	}
	got := ProjectPlanStatus(snap, ended.Add(4*time.Hour))
	if got.ElapsedMs != time.Hour.Milliseconds() {
		t.Fatalf("terminal elapsed = %d, want one hour", got.ElapsedMs)
	}
	if len(got.Tasks) != 2 || got.Tasks[0].ActiveMs == nil || *got.Tasks[0].ActiveMs != 5000 || got.Tasks[1].ActiveMs != nil {
		t.Fatalf("task timing = %+v", got.Tasks)
	}
}
