// Command report renders a deterministic run report from durable data.
package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/FraOre/doit/internal/controller"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/workspace"
)

const reportUsage = "Usage: doit [--state-dir DIR] report RUN_ID [--json]\n"

// reportTestNow overrides the wall clock for deterministic tests. A nil
// value means the report samples the real UTC clock once per invocation.
var reportTestNow func() time.Time

func reportNow() time.Time {
	if reportTestNow != nil {
		return reportTestNow().UTC()
	}
	return time.Now().UTC()
}

// reportFinding is one bounded sanitized review finding.
type reportFinding struct {
	ID        string `json:"id"`
	Severity  string `json:"severity"`
	Criterion int    `json:"criterion"`
	Evidence  string `json:"evidence"`
	Action    string `json:"action"`
}

// reportGate is one normalized gate outcome. Raw diagnostic excerpts are
// never rendered; only the stable gate identity, pass flag and measured
// process duration are exposed.
type reportGate struct {
	OpSeq      uint64 `json:"op_seq"`
	GateName   string `json:"gate_name"`
	Passed     bool   `json:"passed"`
	DurationMs int64  `json:"duration_ms"`
	ResultSeq  uint64 `json:"result_seq"`
}

// reportReview is one normalized review outcome. The summary, findings and
// decisions come from the durable verdict payload after sanitization.
// Session identifiers, models, prompts, transcripts and handoff internals
// are never rendered.
type reportReview struct {
	OpSeq            uint64          `json:"op_seq"`
	Verdict          string          `json:"verdict"`
	Summary          string          `json:"summary,omitempty"`
	Findings         []reportFinding `json:"findings"`
	Decisions        []string        `json:"decisions"`
	DurationMs       int64           `json:"duration_ms"`
	ResultSeq        uint64          `json:"result_seq"`
	Candidate        string          `json:"candidate,omitempty"`
	CheckoutCheckSeq uint64          `json:"checkout_check_seq,omitempty"`
}

// reportTask is one deterministic per-task entry. ActiveMs is null until the
// task has activated so unavailable timing never renders as a misleading
// zero. Gate and review histories are in operation sequence order.
type reportTask struct {
	TaskID               string          `json:"task_id"`
	Phase                string          `json:"phase"`
	Disposition          string          `json:"disposition"`
	WaitReason           string          `json:"wait_reason,omitempty"`
	BlockReason          string          `json:"block_reason,omitempty"`
	WorkspacePath        string          `json:"workspace_path,omitempty"`
	RememberedParent     string          `json:"remembered_parent,omitempty"`
	CandidateParent      string          `json:"candidate_parent,omitempty"`
	WorktreeParent       string          `json:"worktree_parent,omitempty"`
	Candidate            string          `json:"candidate,omitempty"`
	IntegratedCheckpoint string          `json:"integrated_checkpoint,omitempty"`
	OperationKind        string          `json:"operation_kind,omitempty"`
	OperationSeq         uint64          `json:"operation_seq,omitempty"`
	ActiveMs             *int64          `json:"active_ms"`
	ActiveTimeIncomplete bool            `json:"active_time_incomplete"`
	UncertainBudgetMs    int64           `json:"uncertain_budget_ms"`
	ActivatedAt          string          `json:"activated_at,omitempty"`
	Summary              string          `json:"summary,omitempty"`
	GateHistory          []reportGate    `json:"gate_history"`
	ReviewHistory        []reportReview  `json:"review_history"`
	Decisions            []string        `json:"decisions"`
	Findings             []reportFinding `json:"findings"`
}

// reportDoc is the versioned JSON report. Field names extend the status
// projection with the checkpoint, timing and history fields named in the
// CLI specification.
type reportDoc struct {
	Version                     int                        `json:"version"`
	RunID                       string                     `json:"run_id"`
	Status                      string                     `json:"status"`
	Disposition                 string                     `json:"disposition"`
	ReasonCode                  any                        `json:"reason_code"`
	ApprovedCommit              any                        `json:"approved_commit"`
	BaseCommit                  string                     `json:"base_commit"`
	PrivateGitPath              string                     `json:"private_git_path"`
	ApprovedRef                 string                     `json:"approved_ref"`
	AsOf                        string                     `json:"as_of"`
	ActiveMs                    int64                      `json:"active_ms"`
	ElapsedMs                   int64                      `json:"elapsed_ms"`
	ActiveProcessMs             *int64                     `json:"active_process_ms"`
	ActiveProcessTimeIncomplete bool                       `json:"active_process_time_incomplete"`
	ActiveTimeIncomplete        bool                       `json:"active_time_incomplete"`
	UncertainBudgetMs           int64                      `json:"uncertain_budget_ms"`
	Usage                       map[string]state.RoleUsage `json:"usage"`
	UsageScopeCount             int                        `json:"usage_scope_count"`
	UsageBaselineCount          int                        `json:"usage_baseline_count"`
	TurnEvidenceCount           int                        `json:"turn_evidence_count"`
	QuotaObservationCount       int                        `json:"quota_observation_count"`
	QuotaHold                   bool                       `json:"quota_hold"`
	Reservations                map[string]any             `json:"reservations"`
	Tasks                       []reportTask               `json:"tasks"`
	ActiveTasks                 []reportTask               `json:"active_tasks"`
	NextAction                  string                     `json:"next_action"`
}

func runReport(globalStateDir string, args []string, stdout, stderr io.Writer) int {
	stateDir := globalStateDir
	stateDirSeen := globalStateDir != ""
	var runID string
	runSeen, jsonOut := false, false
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
		case "--json":
			if jsonOut {
				fmt.Fprintln(stderr, "duplicate --json")
				return 2
			}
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
		fmt.Fprintln(stderr, "report: invalid run ID")
		return 2
	}
	resolvedRoot, err := resolveResumeStateRoot(stateDir)
	if err != nil {
		fmt.Fprintln(stderr, "report: cannot resolve state directory")
		return 1
	}
	snap, err := state.Load(resolvedRoot, runID)
	if err != nil {
		fmt.Fprintln(stderr, "report: storage, integrity or internal failure; inspect the local run state")
		return 1
	}
	doc, err := buildReportDoc(resolvedRoot, snap)
	if err != nil {
		fmt.Fprintln(stderr, "report: storage, integrity or internal failure; inspect the local run state")
		return 1
	}
	if jsonOut {
		var buf bytes.Buffer
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		if err := enc.Encode(doc); err != nil {
			fmt.Fprintln(stderr, "report: cannot render output")
			return 1
		}
		fmt.Fprint(stdout, buf.String())
		return 0
	}
	renderReportHuman(stdout, doc)
	return 0
}

// buildReportDoc renders the deterministic report from durable data only.
// It reads the consistent snapshot plus referenced result artifacts, reuses
// the read-only status and timing projections and the filesystem-only
// approved-tip integrity check, and never writes or launches a subprocess.
func buildReportDoc(root string, snap state.Snapshot) (*reportDoc, error) {
	asOf := reportNow()
	writerActive := state.WriterActiveFor(root, snap.RunID)
	displayStatus := controller.DisplayRunStatus(snap, writerActive)
	reasonCode := controller.DisplayReasonCode(snap, writerActive)
	projection := controller.ProjectPlanStatus(snap, asOf)
	// Keep the projection consistent with writerless interruption.
	projection.RunStatus = displayStatus
	for idx := range projection.Tasks {
		projection.Tasks[idx].BlockReason = controller.DisplayTaskBlockReason(projection.Tasks[idx].BlockReason)
	}
	for idx := range projection.ActiveTasks {
		projection.ActiveTasks[idx].BlockReason = controller.DisplayTaskBlockReason(projection.ActiveTasks[idx].BlockReason)
	}
	// Verify the approved tip with the filesystem-only check. A candidate
	// or an inconsistent tip is never presented as approved.
	verifiedTip := ""
	if snap.ApprovedTip != "" {
		runDir := state.RunDir(snap.Approval.StateRoot, snap.RunID)
		if workspace.CheckRecoveredApprovedTip(runDir, snap.Approval.RepoRoot, snap.ApprovedTip) == nil {
			verifiedTip = snap.ApprovedTip
		}
	}
	privateGit := filepath.Join(state.RunDir(snap.Approval.StateRoot, snap.RunID), "git")
	// Sum managed process durations once per referenced result in sequence
	// order. Overlap counts twice here by design, unlike run active time.
	var processMs int64
	processMeasured := false
	processIncomplete := snap.HasUnresolvedExecution() || snap.RunActiveIncomplete
	secrets, unsafeExcerpts := reportSecretValues(snap)
	refs := append([]uint64(nil), snap.ResultRefs...)
	sort.Slice(refs, func(a, b int) bool { return refs[a] < refs[b] })
	results := make(map[uint64]state.Result, len(refs))
	for _, seq := range refs {
		res, err := state.LoadResult(root, snap.RunID, seq)
		if err != nil {
			return nil, err
		}
		results[seq] = res
		for _, value := range []string{res.SessionID, res.UsageSession, res.UsageScope} {
			if value != "" {
				secrets = append(secrets, value)
			}
		}
		if res.Native != nil && res.Native.ResumeID != "" {
			secrets = append(secrets, res.Native.ResumeID)
		}
		if processDurationEvidence(res) {
			processMeasured = true
			processMs = saturatingAddReport(processMs, res.DurationMs)
		} else if processDurationUnknown(res) {
			processIncomplete = true
		}
	}
	sort.Slice(secrets, func(i, j int) bool {
		if len(secrets[i]) != len(secrets[j]) {
			return len(secrets[i]) > len(secrets[j])
		}
		return secrets[i] < secrets[j]
	})
	// Order tasks by the approved plan for determinism.
	order := make(map[string]int, len(snap.Approval.TaskOrder))
	for idx, id := range snap.Approval.TaskOrder {
		order[id] = idx
	}
	projByID := make(map[string]controller.PlanTaskStatus, len(projection.Tasks))
	for _, t := range projection.Tasks {
		projByID[t.ID] = t
	}
	taskIDs := make([]string, 0, len(snap.Tasks))
	for _, t := range snap.Tasks {
		taskIDs = append(taskIDs, t.ID)
	}
	sort.SliceStable(taskIDs, func(a, b int) bool {
		ia, oka := order[taskIDs[a]]
		ib, okb := order[taskIDs[b]]
		if oka && okb {
			return ia < ib
		}
		if oka != okb {
			return oka
		}
		return taskIDs[a] < taskIDs[b]
	})
	snapByID := make(map[string]*state.TaskState, len(snap.Tasks))
	for idx := range snap.Tasks {
		snapByID[snap.Tasks[idx].ID] = &snap.Tasks[idx]
	}
	tasks := make([]reportTask, 0, len(taskIDs))
	for _, id := range taskIDs {
		proj, ok := projByID[id]
		if !ok {
			continue
		}
		st := snapByID[id]
		item := reportTask{
			TaskID:               proj.ID,
			Phase:                proj.Phase,
			Disposition:          proj.Phase,
			WaitReason:           proj.WaitReason,
			BlockReason:          proj.BlockReason,
			WorkspacePath:        proj.WorkspacePath,
			RememberedParent:     proj.Parent,
			CandidateParent:      proj.CandidateParent,
			WorktreeParent:       proj.WorktreeParent,
			Candidate:            proj.Candidate,
			IntegratedCheckpoint: proj.IntegratedCheckpoint,
			OperationKind:        proj.OperationKind,
			OperationSeq:         proj.OperationSeq,
			ActiveMs:             proj.ActiveMs,
			ActiveTimeIncomplete: proj.ActiveTimeIncomplete,
			UncertainBudgetMs:    proj.UncertainBudgetMs,
			ActivatedAt:          proj.ActivatedAt,
			GateHistory:          []reportGate{},
			ReviewHistory:        []reportReview{},
			Decisions:            []string{},
			Findings:             []reportFinding{},
		}
		if st != nil && st.Summary != "" {
			item.Summary = sanitizeExcerpt(st.Summary, 1024, secrets, unsafeExcerpts)
		}
		// Gate history in operation sequence order.
		var gates []state.GateEvidence
		for _, g := range snap.GateHistory {
			if g.TaskID == id {
				gates = append(gates, g)
			}
		}
		sort.Slice(gates, func(a, b int) bool { return gates[a].OpSeq < gates[b].OpSeq })
		for _, g := range gates {
			duration := int64(0)
			if res, ok := results[g.ResultSeq]; ok {
				duration = res.DurationMs
			} else if res, err := state.LoadResult(root, snap.RunID, g.ResultSeq); err == nil {
				duration = res.DurationMs
				results[g.ResultSeq] = res
				if processDurationEvidence(res) {
					processMeasured = true
					processMs = saturatingAddReport(processMs, res.DurationMs)
				} else {
					processIncomplete = true
				}
			} else {
				return nil, err
			}
			item.GateHistory = append(item.GateHistory, reportGate{
				OpSeq: g.OpSeq, GateName: g.GateName, Passed: g.Passed,
				DurationMs: duration, ResultSeq: g.ResultSeq,
			})
		}
		// Review history in operation sequence order.
		var verdicts []state.VerdictEvidence
		for _, v := range snap.ReviewHistory {
			if v.TaskID == id {
				verdicts = append(verdicts, v)
			}
		}
		sort.Slice(verdicts, func(a, b int) bool { return verdicts[a].OpSeq < verdicts[b].OpSeq })
		seenDecisions := map[string]bool{}
		seenFindings := map[string]bool{}
		for _, v := range verdicts {
			res, ok := results[v.ResultSeq]
			if !ok {
				loaded, err := state.LoadResult(root, snap.RunID, v.ResultSeq)
				if err != nil {
					return nil, err
				}
				res = loaded
				results[v.ResultSeq] = res
				appendReportResultSecrets(&secrets, res)
				if processDurationEvidence(res) {
					processMeasured = true
					processMs = saturatingAddReport(processMs, res.DurationMs)
				} else if processDurationUnknown(res) {
					processIncomplete = true
				}
			}
			summary, findings, decisions := parseReviewDetail(res.Detail, secrets, unsafeExcerpts)
			// Fall back to the durable verdict when the detail is not a
			// normalized review payload; never render the raw detail.
			verdict := v.Verdict
			if verdict == "" {
				verdict = "unknown"
			}
			rr := reportReview{
				OpSeq: v.OpSeq, Verdict: verdict, Summary: summary,
				Findings: []reportFinding{}, Decisions: []string{},
				DurationMs: res.DurationMs, ResultSeq: v.ResultSeq,
				Candidate: v.Candidate, CheckoutCheckSeq: v.CheckoutCheckSeq,
			}
			for _, f := range findings {
				rr.Findings = append(rr.Findings, f)
				key := f.ID + "\x00" + f.Severity + "\x00" + f.Evidence + "\x00" + f.Action
				if !seenFindings[key] {
					seenFindings[key] = true
					item.Findings = append(item.Findings, f)
				}
			}
			for _, d := range decisions {
				rr.Decisions = append(rr.Decisions, d)
				if !seenDecisions[d] {
					seenDecisions[d] = true
					item.Decisions = append(item.Decisions, d)
				}
			}
			item.ReviewHistory = append(item.ReviewHistory, rr)
		}
		if item.Decisions == nil {
			item.Decisions = []string{}
		}
		if item.Findings == nil {
			item.Findings = []reportFinding{}
		}
		// Workspace paths are durable local paths; keep them for manual
		// inspection. Session-derived paths are already excluded by the
		// projection (status blanks them, report keeps the recorded path).
		tasks = append(tasks, item)
	}
	// Active tasks share the same deterministic entries.
	activeSet := map[string]bool{}
	for _, t := range projection.ActiveTasks {
		activeSet[t.ID] = true
	}
	var active []reportTask
	for _, t := range tasks {
		if activeSet[t.TaskID] {
			active = append(active, t)
		}
	}
	if active == nil {
		active = []reportTask{}
	}
	usage := make(map[string]state.RoleUsage, len(projection.Usage))
	for role, u := range projection.Usage {
		usage[role] = u
	}
	reservations := map[string]any{
		"developer_invocations": snap.Reservations.DeveloperInvocations,
		"reviewer_invocations":  snap.Reservations.ReviewerInvocations,
		"developer_attempts":    copyLedger(snap.Reservations.DeveloperAttempts),
		"lead_corrections":      copyLedger(snap.Reservations.LeadCorrections),
		"review_cycles":         copyLedger(snap.Reservations.ReviewCycles),
	}
	var processMsValue *int64
	if processMeasured {
		processMsValue = &processMs
	}
	doc := &reportDoc{
		Version: 1, RunID: snap.RunID, Status: displayStatus, Disposition: reportDisposition(snap, displayStatus, verifiedTip, writerActive),
		ReasonCode: nullableString(reasonCode), ApprovedCommit: nullableString(verifiedTip),
		BaseCommit: snap.Approval.BaseCommit, PrivateGitPath: privateGit, ApprovedRef: workspace.ApprovedRef,
		AsOf:     projection.AsOf.Format(time.RFC3339Nano),
		ActiveMs: projection.RunActiveMs, ElapsedMs: projection.ElapsedMs, ActiveProcessMs: processMsValue, ActiveProcessTimeIncomplete: processIncomplete,
		ActiveTimeIncomplete: projection.ActiveTimeIncomplete, UncertainBudgetMs: projection.UncertainBudgetMs,
		Usage: usage, UsageScopeCount: projection.UsageScopeCount, UsageBaselineCount: projection.UsageBaselineCount,
		TurnEvidenceCount: projection.TurnEvidenceCount, QuotaObservationCount: projection.QuotaObservationCount,
		QuotaHold: projection.QuotaHold, Reservations: reservations,
		Tasks: tasks, ActiveTasks: active,
		NextAction: reportNextAction(snap, displayStatus, verifiedTip, projection.QuotaHold, writerActive),
	}
	return doc, nil
}

func copyLedger(m map[string]int) map[string]int {
	if m == nil {
		return map[string]int{}
	}
	out := make(map[string]int, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func nullableString(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func saturatingAddReport(total, delta int64) int64 {
	if delta < 0 {
		return total
	}
	const maxInt64 = int64(^uint64(0) >> 1)
	if delta > maxInt64-total {
		return maxInt64
	}
	return total + delta
}

func processDurationEvidence(res state.Result) bool {
	return processPhaseExpected(res) && res.DurationMs >= 0 && res.PID > 0 && res.PGID > 0
}

func processDurationUnknown(res state.Result) bool {
	return processPhaseExpected(res) && !processDurationEvidence(res)
}

func processPhaseExpected(res state.Result) bool {
	switch res.Kind {
	case state.OpDevelop:
		return res.Phase == "develop" || res.Phase == "develop:lead"
	case state.OpReview:
		return strings.HasPrefix(res.Phase, "review")
	case state.OpVerify:
		return strings.HasPrefix(res.Phase, "verify:")
	default:
		return false
	}
}

func reportSecretValues(snap state.Snapshot) ([]string, bool) {
	set := map[string]bool{}
	for _, env := range []map[string]string{snap.Approval.Config.Developer.Env, snap.Approval.Config.Reviewer.Env, snap.Approval.Config.Verification.Env} {
		for _, value := range env {
			if value != "" {
				set[value] = true
			}
		}
	}
	for _, value := range snap.Sessions {
		if value != "" {
			set[value] = true
		}
	}
	for _, op := range snap.Operations {
		if op != nil && op.SessionID != "" {
			set[op.SessionID] = true
		}
		if op != nil && op.Native != nil && op.Native.ResumeID != "" {
			set[op.Native.ResumeID] = true
		}
	}
	for _, op := range []*state.Operation{snap.CurrentOperation, snap.PendingPublication} {
		if op != nil && op.SessionID != "" {
			set[op.SessionID] = true
		}
		if op != nil && op.Native != nil && op.Native.ResumeID != "" {
			set[op.Native.ResumeID] = true
		}
	}
	for _, cursor := range snap.UsageBaselines {
		if cursor.Session != "" {
			set[cursor.Session] = true
		}
		if cursor.ThreadSessionID != "" {
			set[cursor.ThreadSessionID] = true
		}
	}
	keys := map[string]bool{}
	missingSelectedSecret := false
	for _, key := range snap.Approval.Config.Developer.InheritEnv {
		keys[key] = true
	}
	for _, key := range snap.Approval.Config.Reviewer.InheritEnv {
		keys[key] = true
	}
	for _, key := range snap.Approval.Config.Verification.InheritEnv {
		keys[key] = true
	}
	for _, entry := range os.Environ() {
		name, value, ok := strings.Cut(entry, "=")
		if ok && keys[name] && value != "" {
			set[value] = true
		}
	}
	for key := range keys {
		if _, ok := os.LookupEnv(key); !ok {
			missingSelectedSecret = true
		}
	}
	values := make([]string, 0, len(set))
	for value := range set {
		values = append(values, value)
	}
	sort.Slice(values, func(i, j int) bool {
		if len(values[i]) != len(values[j]) {
			return len(values[i]) > len(values[j])
		}
		return values[i] < values[j]
	})
	return values, missingSelectedSecret
}

func sanitizeExcerpt(s string, limit int, secrets []string, unsafe bool) string {
	if unsafe {
		return ""
	}
	for _, secret := range secrets {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[REDACTED]")
		}
	}
	return sanitizeBounded(s, limit)
}

func appendReportResultSecrets(secrets *[]string, res state.Result) {
	for _, value := range []string{res.SessionID, res.UsageSession, res.UsageScope} {
		if value != "" {
			*secrets = append(*secrets, value)
		}
	}
	if res.Native != nil && res.Native.ResumeID != "" {
		*secrets = append(*secrets, res.Native.ResumeID)
	}
	sort.Slice(*secrets, func(i, j int) bool {
		if len((*secrets)[i]) != len((*secrets)[j]) {
			return len((*secrets)[i]) > len((*secrets)[j])
		}
		return (*secrets)[i] < (*secrets)[j]
	})
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

// reportDisposition names the actionable run disposition. A verified tip is
// required to report completion; a candidate or an inconsistent tip never
// counts as approved.
func reportDisposition(snap state.Snapshot, displayStatus, verifiedTip string, writerActive bool) string {
	if (displayStatus == state.RunCompleted || displayStatus == state.RunCompletedWithBlocked) && verifiedTip == "" {
		return "hold"
	}
	if displayStatus == state.RunRunning && writerActive && !snap.RecoveryIntegrityHold {
		return "running"
	}
	switch displayStatus {
	case state.RunCompleted:
		if verifiedTip == "" {
			return "hold"
		}
		return "completed"
	case state.RunCompletedWithBlocked:
		return "completed_with_blocked_tasks"
	case state.RunFailed:
		return "failed"
	case state.RunStopped:
		return "stopped"
	case "interrupted":
		if snap.RecoveryIntegrityHold || snap.HasUnresolvedExecution() {
			return "hold"
		}
		return "interrupted"
	default:
		if snap.RecoveryIntegrityHold || snap.HasUnresolvedExecution() {
			return "hold"
		}
		for _, t := range snap.Tasks {
			if t.State == state.TaskBlocked {
				return "blocked"
			}
		}
		if displayStatus == state.RunPaused {
			return "paused"
		}
		return displayStatus
	}
}

func reportNextAction(snap state.Snapshot, displayStatus, verifiedTip string, quotaHold bool, writerActive bool) string {
	if (displayStatus == state.RunCompleted || displayStatus == state.RunCompletedWithBlocked) && verifiedTip == "" {
		return "checkpoint integrity hold; inspect and repair the private approved ref before any import"
	}
	if snap.RecoveryIntegrityHold {
		return "inspect and repair local Git or workspace evidence before resuming"
	}
	if snap.HasUnresolvedExecution() && !(displayStatus == state.RunRunning && writerActive) {
		return "resolve child processes and external effects, then resume with --recover retry|block after reconciliation"
	}
	switch displayStatus {
	case state.RunCompleted:
		if verifiedTip == "" {
			return "inspect and repair the private approved ref before importing; do not treat any candidate as approved"
		}
		return "inspect the private checkpoint and import the approved ref when ready"
	case state.RunCompletedWithBlocked:
		return "inspect blocked tasks and their recorded reasons before importing the approved checkpoint"
	case state.RunFailed:
		return "inspect failed tasks and gate or review outcomes, then start a new approved run"
	case state.RunStopped:
		return "run stopped; inspect the private checkpoint before any manual import"
	case "interrupted":
		return "writer is gone; reconcile the run with resume --recover retry|block after resolving child processes"
	default:
		if quotaHold {
			return "quota hold; wait for quota reset or adjust limits, then resume to continue"
		}
		for _, t := range snap.Tasks {
			if t.State == state.TaskBlocked {
				return "inspect blocked tasks and their recorded reasons; independent tasks may proceed when safe"
			}
		}
		if displayStatus == state.RunPaused {
			return "resume to continue or inspect the private checkpoint"
		}
		if displayStatus == state.RunRunning && writerActive {
			return "run is active; observe progress through status"
		}
		return "inspect the run and resume to continue when ready"
	}
}

func renderReportHuman(w io.Writer, doc *reportDoc) {
	fmt.Fprintf(w, "run_id: %s\n", doc.RunID)
	fmt.Fprintf(w, "status: %s\n", doc.Status)
	fmt.Fprintf(w, "disposition: %s\n", doc.Disposition)
	if s, ok := doc.ReasonCode.(string); ok && s != "" {
		fmt.Fprintf(w, "reason_code: %s\n", s)
	}
	fmt.Fprintf(w, "base_commit: %s\n", doc.BaseCommit)
	if s, ok := doc.ApprovedCommit.(string); ok && s != "" {
		fmt.Fprintf(w, "approved_commit: %s\n", s)
	} else {
		fmt.Fprintf(w, "approved_commit: unverified\n")
	}
	fmt.Fprintf(w, "private_git_path: %s\n", doc.PrivateGitPath)
	fmt.Fprintf(w, "approved_ref: %s\n", doc.ApprovedRef)
	fmt.Fprintf(w, "as_of: %s\n", doc.AsOf)
	fmt.Fprintf(w, "active_ms: %d\n", doc.ActiveMs)
	fmt.Fprintf(w, "elapsed_ms: %d\n", doc.ElapsedMs)
	if doc.ActiveProcessMs == nil {
		fmt.Fprintln(w, "active_process_ms: unknown")
	} else {
		fmt.Fprintf(w, "active_process_ms: %d\n", *doc.ActiveProcessMs)
	}
	if doc.ActiveProcessTimeIncomplete {
		fmt.Fprintln(w, "active_process_time_incomplete: true")
	}
	if doc.ActiveTimeIncomplete {
		fmt.Fprintf(w, "active_time_incomplete: true\n")
	}
	if doc.UncertainBudgetMs != 0 {
		fmt.Fprintf(w, "uncertain_budget_ms: %d\n", doc.UncertainBudgetMs)
	}
	fmt.Fprintf(w, "usage: scopes=%d baselines=%d turns=%d quota_observations=%d quota_hold=%t\n",
		doc.UsageScopeCount, doc.UsageBaselineCount, doc.TurnEvidenceCount, doc.QuotaObservationCount, doc.QuotaHold)
	for _, role := range []string{state.RoleDeveloper, state.RoleReviewer} {
		u, ok := doc.Usage[role]
		if !ok {
			continue
		}
		coverage := "complete"
		if u.Incomplete {
			coverage = "partial_or_unknown"
		}
		fmt.Fprintf(w, "usage %s: invocations=%d input=%d output=%d unknown=%d coverage=%s\n",
			role, u.Invocations, u.InputTokens, u.OutputTokens, u.Unknown, coverage)
	}
	for _, t := range doc.Tasks {
		line := "task " + t.TaskID + ": " + t.Disposition
		if t.OperationKind != "" {
			line += " (" + t.OperationKind + ")"
		}
		if t.WaitReason != "" {
			line += " waiting: " + t.WaitReason
		}
		if t.BlockReason != "" {
			line += " blocked: " + t.BlockReason
		}
		if t.IntegratedCheckpoint != "" {
			line += " checkpoint: " + t.IntegratedCheckpoint
		} else if t.Candidate != "" {
			line += " candidate: " + t.Candidate
		}
		if t.ActiveMs == nil {
			line += " active_ms: unknown"
		} else {
			line += fmt.Sprintf(" active_ms: %d", *t.ActiveMs)
		}
		if t.ActiveTimeIncomplete {
			line += " incomplete"
		}
		fmt.Fprintln(w, line)
		if t.Summary != "" {
			fmt.Fprintf(w, "  summary: %s\n", truncateHuman(t.Summary, 300))
		}
		for _, g := range t.GateHistory {
			outcome := "passed"
			if !g.Passed {
				outcome = "failed"
			}
			fmt.Fprintf(w, "  gate %s: %s (%d ms)\n", g.GateName, outcome, g.DurationMs)
		}
		for _, r := range t.ReviewHistory {
			fmt.Fprintf(w, "  review %d: %s (%d ms)\n", r.OpSeq, r.Verdict, r.DurationMs)
			if r.Summary != "" {
				fmt.Fprintf(w, "    summary: %s\n", truncateHuman(r.Summary, 300))
			}
			for _, f := range r.Findings {
				fmt.Fprintf(w, "    finding %s [%s]: %s -> %s\n", f.ID, f.Severity, truncateHuman(f.Evidence, 160), truncateHuman(f.Action, 160))
			}
		}
		if len(t.Decisions) > 0 {
			fmt.Fprintf(w, "  decisions: %s\n", strings.Join(truncateAllHuman(t.Decisions, 160), "; "))
		}
	}
	fmt.Fprintf(w, "next_action: %s\n", doc.NextAction)
	if s, ok := doc.ApprovedCommit.(string); ok && s != "" && doc.Disposition != "hold" {
		fmt.Fprintf(w, "inspect: git --git-dir %s show %s\n", shellQuote(doc.PrivateGitPath), s)
		fmt.Fprintf(w, "import: git fetch %s %s:refs/heads/imported-approved\n", shellQuote(doc.PrivateGitPath), s)
	} else {
		fmt.Fprintf(w, "inspect: git --git-dir %s rev-parse --verify %s\n", shellQuote(doc.PrivateGitPath), doc.ApprovedRef)
		fmt.Fprintf(w, "import: repair the private approved ref before any manual import; never import a candidate as approved\n")
	}
}

// parseReviewDetail extracts the normalized verdict payload from a durable
// review result detail. Raw diagnostic text is never returned; only the
// sanitized summary, findings and decisions are exposed. Unknown shapes
// yield empty normalized evidence.
func parseReviewDetail(detail string, secrets []string, unsafe bool) (string, []reportFinding, []string) {
	trimmed := strings.TrimSpace(detail)
	if trimmed == "" {
		return "", nil, nil
	}
	var raw struct {
		Verdict  string `json:"verdict"`
		Summary  string `json:"summary"`
		Findings []struct {
			ID        string `json:"id"`
			Severity  string `json:"severity"`
			Criterion int    `json:"criterion"`
			Evidence  string `json:"evidence"`
			Action    string `json:"action"`
		} `json:"findings"`
		Decisions []string `json:"decisions"`
	}
	if err := json.Unmarshal([]byte(trimmed), &raw); err != nil {
		return "", nil, nil
	}
	if raw.Verdict != state.VerdictApproved && raw.Verdict != state.VerdictChangesRequested && raw.Verdict != state.VerdictBlocked {
		// Not a normalized review payload (for example a launch failure);
		// omit the raw text rather than risk leaking transcripts.
		return "", nil, nil
	}
	if unsafe {
		return "", []reportFinding{}, []string{}
	}
	summary := sanitizeExcerpt(raw.Summary, 1024, secrets, false)
	var findings []reportFinding
	for _, f := range raw.Findings {
		if len(findings) >= 12 {
			break
		}
		findings = append(findings, reportFinding{
			ID: sanitizeExcerpt(f.ID, 128, secrets, false), Severity: sanitizeExcerpt(f.Severity, 32, secrets, false),
			Criterion: f.Criterion, Evidence: sanitizeExcerpt(f.Evidence, 1024, secrets, false), Action: sanitizeExcerpt(f.Action, 1024, secrets, false),
		})
	}
	if findings == nil {
		findings = []reportFinding{}
	}
	var decisions []string
	for _, d := range raw.Decisions {
		if len(decisions) >= 8 {
			break
		}
		s := sanitizeExcerpt(d, 1024, secrets, false)
		if strings.TrimSpace(s) == "" {
			continue
		}
		decisions = append(decisions, s)
	}
	if decisions == nil {
		decisions = []string{}
	}
	return summary, findings, decisions
}

// sanitizeBounded replaces NUL and control characters (except tab and
// newline), repairs invalid UTF-8 and bounds the result without splitting a
// rune. It never redacts printable content; callers omit raw excerpts that
// cannot be safely attributed instead of rendering them.
func sanitizeBounded(s string, limit int) string {
	if s == "" {
		return ""
	}
	s = strings.ReplaceAll(strings.ToValidUTF8(s, "�"), "\x00", "�")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == '\n' || r == '\t' {
			b.WriteRune(r)
			continue
		}
		if r == utf8.RuneError || unicode.IsControl(r) {
			b.WriteString("�")
			continue
		}
		b.WriteRune(r)
	}
	out := b.String()
	if len(out) <= limit {
		return out
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	return out[:cut]
}

func truncateHuman(s string, limit int) string {
	s = strings.ReplaceAll(s, "\n", " ")
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= limit {
		return s
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func truncateAllHuman(in []string, limit int) []string {
	out := make([]string, 0, len(in))
	for _, s := range in {
		out = append(out, truncateHuman(s, limit))
	}
	return out
}
