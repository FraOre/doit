package controller

import (
	"strings"
	"time"

	"github.com/FraOre/doit/internal/state"
)

// PlanStatus is the read-only, internal status projection for a simulated
// multi-task run. Durable operation artifacts remain authoritative.
type PlanStatus struct {
	RunID                 string                     `json:"run_id"`
	RunStatus             string                     `json:"status"`
	StopReason            string                     `json:"stop_reason,omitempty"`
	ApprovedTip           string                     `json:"approved_commit,omitempty"`
	AsOf                  time.Time                  `json:"as_of"`
	ElapsedMs             int64                      `json:"elapsed_ms"`
	RunActiveMs           int64                      `json:"active_ms"`
	ActiveTimeIncomplete  bool                       `json:"active_time_incomplete"`
	UncertainBudgetMs     int64                      `json:"uncertain_budget_ms"`
	OperationSeq          uint64                     `json:"operation_seq"`
	Tasks                 []PlanTaskStatus           `json:"tasks"`
	ActiveTasks           []PlanTaskStatus           `json:"active_tasks"`
	Usage                 map[string]state.RoleUsage `json:"usage"`
	UsageScopeCount       int                        `json:"usage_scope_count"`
	UsageBaselineCount    int                        `json:"usage_baseline_count"`
	TurnEvidenceCount     int                        `json:"turn_evidence_count"`
	QuotaObservationCount int                        `json:"quota_observation_count"`
	QuotaHold             bool                       `json:"quota_hold"`
}

// PlanTaskStatus identifies the current durable phase and checkpoint for a
// task. ActiveMs is nil until the task has activated.
type PlanTaskStatus struct {
	ID                   string `json:"task_id"`
	Phase                string `json:"phase"`
	WaitReason           string `json:"wait_reason,omitempty"`
	BlockReason          string `json:"block_reason,omitempty"`
	WorkspacePath        string `json:"workspace_path,omitempty"`
	Parent               string `json:"remembered_parent,omitempty"`
	CandidateParent      string `json:"candidate_parent,omitempty"`
	WorktreeParent       string `json:"worktree_parent,omitempty"`
	Candidate            string `json:"candidate,omitempty"`
	IntegratedCheckpoint string `json:"integrated_checkpoint,omitempty"`
	OperationKind        string `json:"operation_kind,omitempty"`
	OperationSeq         uint64 `json:"operation_seq,omitempty"`
	ActiveMs             *int64 `json:"active_ms"`
	ActiveTimeIncomplete bool   `json:"active_time_incomplete"`
	UncertainBudgetMs    int64  `json:"uncertain_budget_ms"`
	ActivatedAt          string `json:"activated_at,omitempty"`
}

// ProjectPlanStatus returns status at asOf. Elapsed time uses the run start
// timestamp and freezes at the terminal snapshot's last update.
func ProjectPlanStatus(snap state.Snapshot, asOf time.Time) PlanStatus {
	status := PlanStatus{
		RunID: snap.RunID, RunStatus: snap.RunStatus, StopReason: snap.StopReason, ApprovedTip: snap.ApprovedTip,
		AsOf: asOf.UTC(), RunActiveMs: snap.RunActiveMs, ActiveTimeIncomplete: snap.RunActiveIncomplete,
		UncertainBudgetMs: snap.UncertainBudgetMs, OperationSeq: snap.OpSeqHighWater,
		Tasks: make([]PlanTaskStatus, 0, len(snap.Tasks)), ActiveTasks: []PlanTaskStatus{}, Usage: cloneUsage(snap.Usage),
		UsageScopeCount: len(snap.UsageScopes), UsageBaselineCount: len(snap.UsageBaselines),
		TurnEvidenceCount: len(snap.TurnEvidence), QuotaObservationCount: len(snap.QuotaObservations),
		QuotaHold: snap.RunStatus == state.RunPaused && strings.Contains(snap.StopReason, "quota"),
	}
	startValue := snap.StartedAt
	if startValue == "" {
		startValue = snap.CreatedAt
	}
	end := asOf
	if snap.RunStatus == state.RunCompleted || snap.RunStatus == state.RunCompletedWithBlocked ||
		snap.RunStatus == state.RunFailed || snap.RunStatus == state.RunStopped {
		if updated, err := time.Parse(time.RFC3339, snap.UpdatedAt); err == nil {
			end = updated
		}
	}
	if started, err := time.Parse(time.RFC3339, startValue); err == nil && end.After(started) {
		status.ElapsedMs = end.Sub(started).Milliseconds()
	}
	operations := append([]*state.Operation(nil), snap.Operations...)
	if snap.CurrentOperation != nil {
		operations = append(operations, snap.CurrentOperation)
	}
	developerSlotsFull := len(snap.Operations) >= max(1, snap.Approval.Config.Limits.ConcurrentDevelopers)
	if snap.Approval.Config.Limits.ConcurrentDevelopers <= 1 && len(operations) > 0 {
		developerSlotsFull = true
	}
	for _, task := range snap.Tasks {
		parent := nonEmptyOr(task.RememberedParent, nonEmptyOr(task.WorktreeParent, task.TaskParent))
		checkpoint := task.IntegratedCheckpoint
		if checkpoint == "" && task.State == state.TaskApproved {
			checkpoint = task.Candidate // Legacy snapshots retained only the final candidate.
		}
		item := PlanTaskStatus{
			ID: task.ID, Phase: task.State, WaitReason: task.WaitReason, BlockReason: task.BlockReason,
			WorkspacePath: task.WorkspacePath, Parent: parent, CandidateParent: task.TaskParent, WorktreeParent: task.WorktreeParent,
			Candidate: task.Candidate, IntegratedCheckpoint: checkpoint,
			OperationSeq: task.LastOperationSeq, ActiveTimeIncomplete: task.ActiveIncomplete,
			UncertainBudgetMs: task.UncertainBudgetMs, ActivatedAt: task.ActivatedAt,
		}
		for _, op := range operations {
			if op != nil && op.TaskID == task.ID && op.Seq >= item.OperationSeq {
				item.OperationSeq = op.Seq
				if op.State != state.OpCompleted {
					item.OperationKind = op.Kind
					item.Parent = nonEmptyOr(item.Parent, op.TaskParent)
				}
			}
		}
		if task.State == state.TaskPending && item.WaitReason == "" {
			item.WaitReason = dependencyWaitReason(snap, task.ID)
			if item.WaitReason == "" && item.OperationKind == "" && snap.RunStatus == state.RunRunning && developerSlotsFull {
				item.WaitReason = "developer_slot"
			}
		}
		if task.State == state.TaskCorrecting && task.Implementer == "lead" && item.WaitReason == "" && item.OperationKind == "" {
			item.WaitReason = "technical_lead_slot"
		}
		activated := task.ActivatedAt != "" || item.OperationKind != ""
		if activated {
			active := task.ActiveMs
			item.ActiveMs = &active
		}
		status.Tasks = append(status.Tasks, item)
		if activated && task.State != state.TaskApproved && task.State != state.TaskBlocked {
			status.ActiveTasks = append(status.ActiveTasks, item)
		}
	}
	return status
}

func dependencyWaitReason(snap state.Snapshot, taskID string) string {
	for _, approvedTask := range snap.Approval.Plan.Tasks {
		if approvedTask.ID != taskID {
			continue
		}
		for _, dep := range approvedTask.DependsOn {
			dependency := taskSnapshot(&snap, dep)
			if dependency == nil || dependency.State != state.TaskApproved {
				if dependency != nil && dependency.WaitReason != "" {
					return "dependency_pending: " + dep + " (" + dependency.WaitReason + ")"
				}
				return "dependency_pending: " + dep
			}
		}
		return ""
	}
	return ""
}

func cloneUsage(usage map[string]state.RoleUsage) map[string]state.RoleUsage {
	if usage == nil {
		return map[string]state.RoleUsage{}
	}
	cloned := make(map[string]state.RoleUsage, len(usage))
	for role, value := range usage {
		cloned[role] = value
	}
	return cloned
}
