package controller

import (
	"bytes"
	"encoding/json"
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

func TestProjectPlanStatusSummarizesUsageWithoutSessionDetails(t *testing.T) {
	snap := state.Snapshot{
		RunStatus: state.RunPaused, StopReason: "native_quota: provider hold",
		Usage:             map[string]state.RoleUsage{state.RoleReviewer: {Invocations: 2, InputTokens: 50, Unknown: 1, Incomplete: true}},
		UsageScopes:       map[string]state.RoleUsage{"reviewer:private-provider-scope": {InputTokens: 50}},
		UsageBaselines:    map[string]state.UsageCursor{"private-session-id": {Session: "private-session-id"}},
		TurnEvidence:      []state.TurnRecord{{Seq: 1, Model: "private-model"}},
		QuotaObservations: []state.QuotaObservation{{Seq: 1, Role: state.RoleReviewer, Scope: "private-scope", Kind: "rate_limit", Detail: "private provider detail"}},
	}
	got := ProjectPlanStatus(snap, time.Now())
	if got.Usage[state.RoleReviewer].Unknown != 1 || got.UsageScopeCount != 1 || got.UsageBaselineCount != 1 ||
		got.TurnEvidenceCount != 1 || got.QuotaObservationCount != 1 || !got.QuotaHold {
		t.Fatalf("usage summary = %+v", got)
	}
	b, err := json.Marshal(got)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"private-session-id", "private-provider-scope", "private-model", "private provider detail"} {
		if bytes.Contains(b, []byte(secret)) {
			t.Fatalf("status leaked %q: %s", secret, b)
		}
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
