package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
	"github.com/FraOre/doit/internal/workspace"
)

const reportSentinel = "secret-sentinel-report-xyz-12345"

func reportGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "PATH=" + os.Getenv("PATH")}
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v: %v %s", args, err, errb.String())
	}
	return out.String()
}

func reportSetupRepo(t *testing.T) (repoDir, head string) {
	t.Helper()
	repoDir = t.TempDir()
	reportGit(t, repoDir, "init", "-q")
	reportGit(t, repoDir, "config", "user.email", "t@t.t")
	reportGit(t, repoDir, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(repoDir, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	reportGit(t, repoDir, "add", ".")
	reportGit(t, repoDir, "commit", "-qm", "feat: init")
	head = strings.TrimSpace(reportGit(t, repoDir, "rev-parse", "HEAD"))
	return repoDir, head
}

func reportWriteExe(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	marker := filepath.Join(dir, "adapter-calls.log")
	// Counting wrapper: report must never execute these. Any launch would
	// append to the marker and fail the zero-adapter assertion.
	script := "#!/bin/sh\necho " + name + " >> " + marker + "\nexit 0\n"
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func assertZeroAdapterCalls(t *testing.T, binDir string) {
	t.Helper()
	marker := filepath.Join(binDir, "adapter-calls.log")
	if data, err := os.ReadFile(marker); err == nil {
		if len(bytes.TrimSpace(data)) != 0 {
			t.Fatalf("report invoked adapters: %q", string(data))
		}
	}
}

func reportSetupPlan(t *testing.T, repoDir, binDir string, tasks []string) (planPath, configPath, stateDir string) {
	t.Helper()
	gateAbs := filepath.Join(binDir, "gate-tool")
	ver := []any{}
	// Each task gets one gate named check.
	_ = ver
	var taskObjs []any
	for _, id := range tasks {
		taskObjs = append(taskObjs, map[string]any{
			"id": id, "title": strings.Title(id), "instructions": "Implement " + id + ".",
			"depends_on": []string{}, "acceptance_criteria": []string{id + "-ok: Works."},
			"constraints": []string{}, "commit_message": "feat: implement " + id,
			"verification": []any{map[string]any{"name": "check", "argv": []string{gateAbs}, "cwd": "."}},
		})
	}
	planObj := map[string]any{
		"version": 1, "title": "Report plan", "objectives": []string{"o"},
		"tasks": taskObjs,
	}
	planBytes, _ := json.Marshal(planObj)
	planPath = filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(planPath, planBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	devAbs := filepath.Join(binDir, "dev-tool")
	revAbs := filepath.Join(binDir, "rev-tool")
	cfgObj := map[string]any{
		"version": 1,
		"developer": map[string]any{
			"argv": []string{devAbs}, "model": "provider/model",
			"env": map[string]string{"TOKEN": reportSentinel},
		},
		"reviewer": map[string]any{"argv": []string{revAbs}, "model": "gpt-6.2-sol"},
	}
	cfgBytes, _ := json.Marshal(cfgObj)
	configPath = filepath.Join(t.TempDir(), "doit.local.json")
	if err := os.WriteFile(configPath, cfgBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	stateDir = filepath.Join(t.TempDir(), "state")
	// Keep PATH absolute.
	orig := os.Getenv("PATH")
	var keep []string
	for _, p := range filepath.SplitList(orig) {
		if p != "" && filepath.IsAbs(p) {
			keep = append(keep, p)
		}
	}
	t.Setenv("PATH", strings.Join(keep, ":"))
	return planPath, configPath, stateDir
}

func reportValidate(t *testing.T, repoDir, planPath, configPath, stateDir string) *validate.Result {
	t.Helper()
	wd, _ := os.Getwd()
	res, err := validate.Validate(validate.Options{
		InvokingDir: wd, PlanFile: planPath, RepoDir: repoDir,
		ConfigFile: configPath, ParentEnv: os.Environ(), StateDir: stateDir,
	})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	return res
}

func reportCandidateHex(seed string) string {
	h := sha256.Sum256([]byte(seed))
	return hex.EncodeToString(h[:])[:40]
}

// reportWriteResult writes one immutable result artifact directly and
// confirms it through reconciliation so the snapshot can reference it
// without an outstanding operation. This keeps fixtures valid while
// exercising only read-only report inputs.
func reportWriteResult(t *testing.T, w *state.Writer, res state.Result) {
	t.Helper()
	if res.Version == 0 {
		res.Version = state.SnapshotVersion
	}
	data, err := json.Marshal(res)
	if err != nil {
		t.Fatal(err)
	}
	dir := state.ResultsDir(w.Snapshot().Approval.StateRoot, w.RunID())
	// Compute the canonical result path.
	p := filepath.Join(dir, resultSeqName(res.Seq))
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.ReconcileResult(res.Seq); err != nil {
		t.Fatalf("reconcile result %d: %v", res.Seq, err)
	}
}

func resultSeqName(seq uint64) string {
	// Matches state.resultPath naming: %08d.json.
	s := itoa(seq)
	for len(s) < 8 {
		s = "0" + s
	}
	return s + ".json"
}

func itoa(n uint64) string {
	if n == 0 {
		return "0"
	}
	var b [32]byte
	i := len(b)
	for n > 0 {
		i--
		b[i] = byte('0' + n%10)
		n /= 10
	}
	return string(b[i:])
}

func reportReviewDetail(t *testing.T, verdict, summary string, findings []map[string]any, decisions []string) string {
	t.Helper()
	if findings == nil {
		findings = []map[string]any{}
	}
	if decisions == nil {
		decisions = []string{}
	}
	handoff := map[string]any{
		"defects": "", "affected_files": "", "recommended_fixes": "",
		"preservation_constraints": "", "acceptance_criteria": "", "regression_tests": "",
	}
	if verdict == "changes_requested" {
		handoff = map[string]any{
			"defects": "concrete defect", "affected_files": "a.txt",
			"recommended_fixes": "fix a.txt", "preservation_constraints": "keep base.txt",
			"acceptance_criteria": "alpha-ok passes", "regression_tests": "go test ./...",
		}
	}
	raw, _ := json.Marshal(map[string]any{
		"version": 1, "task_id": "alpha", "operation_id": "op-000002",
		"candidate_commit": reportCandidateHex("candidate-alpha"),
		"verdict":          verdict, "summary": summary, "block_reason": "",
		"findings": findings, "decisions": decisions, "correction_handoff": handoff,
	})
	// Fix task_id/operation/candidate per caller by re-marshalling generic?
	_ = raw
	return string(raw)
}

func reportSnapshotHash(t *testing.T, stateDir, runID string) (string, int64) {
	t.Helper()
	p := state.SnapshotPath(stateDir, runID)
	data, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(data)
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	return hex.EncodeToString(h[:]), fi.ModTime().UnixNano()
}

func reportRunDirFiles(t *testing.T, stateDir, runID string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	root := state.RunDir(stateDir, runID)
	_ = filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err == nil {
			rel, _ := filepath.Rel(root, p)
			out[rel] = true
		}
		return nil
	})
	return out
}

func reportInvoke(t *testing.T, stateDir, runID string, jsonOut bool) (int, string, string) {
	t.Helper()
	args := []string{"--state-dir", stateDir, "report", runID}
	if jsonOut {
		args = append(args, "--json")
	}
	var stdout, stderr bytes.Buffer
	got := run(args, &stdout, &stderr)
	return got, stdout.String(), stderr.String()
}

func TestRunReport(t *testing.T) {
	fixedNow := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	reportTestNow = func() time.Time { return fixedNow }
	defer func() { reportTestNow = nil }()

	t.Run("parsing", func(t *testing.T) {
		stateDir := t.TempDir()
		cases := [][]string{
			{"report"},
			{"report", "not-hex"},
			{"report", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "extra"},
			{"report", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "--unknown"},
			{"report", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "--json", "--json"},
			{"--state-dir", stateDir, "report", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "--state-dir", stateDir},
		}
		for _, c := range cases {
			var stdout, stderr bytes.Buffer
			args := c
			// Ensure global state-dir handling: prepend if not present.
			if len(c) == 0 || c[0] != "--state-dir" {
				// run() supports --state-dir inside report flags too; keep as is.
			}
			_ = args
			if got := run(c, &stdout, &stderr); got != 2 {
				t.Fatalf("case %v status=%d want 2 stderr=%q", c, got, stderr.String())
			} else {
				if stdout.String() != "" {
					t.Fatalf("case %v stdout=%q want empty", c, stdout.String())
				}
			}
		}
		// Unknown run fails closed without leaking.
		var stdout, stderr bytes.Buffer
		if got := run([]string{"--state-dir", stateDir, "report", "ffffffffffffffffffffffffffffffff"}, &stdout, &stderr); got != 1 {
			t.Fatalf("unknown run status=%d stderr=%q", got, stderr.String())
		}
		if strings.Contains(stdout.String()+stderr.String(), reportSentinel) {
			t.Fatalf("leaked sentinel on unknown run")
		}
	})

	t.Run("success", func(t *testing.T) {
		repoDir, head := reportSetupRepo(t)
		binDir := t.TempDir()
		reportWriteExe(t, binDir, "dev-tool")
		reportWriteExe(t, binDir, "rev-tool")
		reportWriteExe(t, binDir, "gate-tool")
		// Count adapter launches: report must never execute these.
		launches := filepath.Join(t.TempDir(), "launches")
		_ = launches
		planPath, configPath, stateDir := reportSetupPlan(t, repoDir, binDir, []string{"alpha"})
		res := reportValidate(t, repoDir, planPath, configPath, stateDir)
		w, err := state.CreateRunFromValidation(stateDir, res)
		if err != nil {
			t.Fatal(err)
		}
		runID := w.RunID()
		runDir := state.RunDir(res.StateRoot, runID)
		if _, err := workspace.InitStore(t.Context(), res, runDir, os.Environ()); err != nil {
			t.Fatal(err)
		}
		candidate := head // no-change candidate reuses the base; verified.
		// Gate result seq 1 (unpaid verify).
		reportWriteResult(t, w, state.Result{
			Seq: 1, RunID: runID, Kind: state.OpVerify, TaskID: "alpha",
			TaskParent: head, Candidate: candidate, Attempt: "a1",
			Phase: "verify:check", Passed: true, DurationMs: 120, PID: 1001, PGID: 1001,
			Detail: "gate check passed", Cleanup: state.CleanupConfirmed, CleanupDetail: "no Git subprocess started",
			SessionID: reportSentinel, OutputExcerpt: reportSentinel,
		})
		// Review result seq 2 with decisions.
		reviewDetail, _ := json.Marshal(map[string]any{
			"version": 1, "task_id": "alpha", "operation_id": "op-000002",
			"candidate_commit": candidate, "verdict": "approved", "summary": "looks good",
			"block_reason": "", "findings": []any{}, "decisions": []any{"ship it", "keep base.txt"},
			"correction_handoff": map[string]any{
				"defects": "", "affected_files": "", "recommended_fixes": "",
				"preservation_constraints": "", "acceptance_criteria": "", "regression_tests": "",
			},
		})
		reportWriteResult(t, w, state.Result{
			Seq: 2, RunID: runID, Kind: state.OpReview, TaskID: "alpha",
			TaskParent: head, Candidate: candidate, Attempt: "a1",
			Phase: "review", Passed: true, DurationMs: 200, PID: 1002, PGID: 1002,
			Detail: string(reviewDetail), Cleanup: state.CleanupConfirmed, CleanupDetail: "confirmed",
			SessionID: reportSentinel, OutputExcerpt: reportSentinel,
			UsageSession: reportSentinel, UsageScope: "alpha",
		})
		// Native preflight duration is metadata work and publication duration
		// is recovery/task timing; neither is managed process time.
		reportWriteResult(t, w, state.Result{Seq: 3, RunID: runID, Kind: state.OpDevelop, Phase: "native:preflight", DurationMs: 5000, Cleanup: state.CleanupConfirmed})
		reportWriteResult(t, w, state.Result{Seq: 4, RunID: runID, Kind: state.OpPublish, Phase: "publish", DurationMs: 6000, Cleanup: state.CleanupConfirmed})
		snap := w.Snapshot()
		snap.StartedAt = fixedNow.Add(-5 * time.Minute).Format(time.RFC3339)
		snap.RunStatus = state.RunCompleted
		snap.ApprovedTip = candidate
		snap.RunActiveMs = 1500
		snap.Tasks = []state.TaskState{{
			ID: "alpha", State: state.TaskApproved, ActiveMs: 1200,
			ActivatedAt:   fixedNow.Add(-5 * time.Minute).Format(time.RFC3339),
			WorkspacePath: filepath.Join(runDir, "tasks", "alpha", "dev"),
			Summary:       "implemented alpha", RememberedParent: head,
			TaskParent: head, Candidate: candidate, IntegratedCheckpoint: candidate,
			Attempt: "a1", GateOpSeqs: []uint64{1}, ReviewOpSeq: 2,
		}}
		snap.GateHistory = []state.GateEvidence{{OpSeq: 1, TaskID: "alpha", GateName: "check", Passed: true, ResultSeq: 1}}
		snap.ReviewHistory = []state.VerdictEvidence{{OpSeq: 2, TaskID: "alpha", Verdict: state.VerdictApproved, Candidate: candidate, ResultSeq: 2}}
		snap.ResultRefs = []uint64{1, 2, 3, 4}
		snap.Usage = map[string]state.RoleUsage{
			state.RoleDeveloper: {Invocations: 1, InputTokens: 100, OutputTokens: 50},
			state.RoleReviewer:  {Invocations: 1, InputTokens: 80, OutputTokens: 20},
		}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		beforeHash, beforeTime := reportSnapshotHash(t, stateDir, runID)
		beforeFiles := reportRunDirFiles(t, stateDir, runID)
		codeJ, jsJSON, _ := reportInvoke(t, stateDir, runID, true)
		if codeJ != 0 {
			t.Fatalf("json status=%d out=%q", codeJ, jsJSON)
		}
		humanJSON := jsJSON
		codeH, human, _ := func() (int, string, string) {
			c, h, e := reportInvoke(t, stateDir, runID, false)
			return c, h, e
		}()
		if codeH != 0 {
			t.Fatalf("human status=%d", codeH)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(humanJSON), &obj); err != nil {
			t.Fatalf("invalid json: %v in %q", err, humanJSON)
		}
		if int(obj["version"].(float64)) != 1 || obj["run_id"] != runID {
			t.Fatalf("json identity: %v", obj)
		}
		if obj["status"] != state.RunCompleted || obj["disposition"] != "completed" {
			t.Fatalf("disposition: %v", obj)
		}
		if obj["approved_commit"] != candidate {
			t.Fatalf("approved_commit = %v want %s", obj["approved_commit"], candidate)
		}
		if obj["base_commit"] != head {
			t.Fatalf("base_commit = %v want %s", obj["base_commit"], head)
		}
		if obj["private_git_path"] == "" || obj["approved_ref"] != workspace.ApprovedRef {
			t.Fatalf("checkpoint fields: %v", obj)
		}
		if int64(obj["active_ms"].(float64)) != 1500 {
			t.Fatalf("active_ms = %v", obj["active_ms"])
		}
		if int64(obj["active_process_ms"].(float64)) != 320 {
			t.Fatalf("active_process_ms = %v want 320 (120+200)", obj["active_process_ms"])
		}
		tasks, _ := obj["tasks"].([]any)
		if len(tasks) != 1 {
			t.Fatalf("tasks = %v", obj["tasks"])
		}
		task0 := tasks[0].(map[string]any)
		if task0["task_id"] != "alpha" || task0["disposition"] != state.TaskApproved {
			t.Fatalf("task0 = %v", task0)
		}
		if task0["active_ms"].(float64) != 1200 {
			t.Fatalf("task active_ms = %v", task0["active_ms"])
		}
		gates, _ := task0["gate_history"].([]any)
		if len(gates) != 1 || gates[0].(map[string]any)["gate_name"] != "check" || gates[0].(map[string]any)["passed"] != true {
			t.Fatalf("gates = %v", task0["gate_history"])
		}
		reviews, _ := task0["review_history"].([]any)
		if len(reviews) != 1 || reviews[0].(map[string]any)["verdict"] != "approved" {
			t.Fatalf("reviews = %v", task0["review_history"])
		}
		decisions, _ := task0["decisions"].([]any)
		if len(decisions) != 2 || decisions[0] != "ship it" {
			t.Fatalf("decisions = %v", task0["decisions"])
		}
		usage, _ := obj["usage"].(map[string]any)
		if usage[state.RoleDeveloper].(map[string]any)["invocations"].(float64) != 1 {
			t.Fatalf("usage = %v", usage)
		}
		// Human and JSON agree on key fields.
		for _, want := range []string{runID, "completed", candidate, head, "ship it", "check", "approved", "active_ms: 1500", "active_process_ms: 320"} {
			if !strings.Contains(human, want) {
				t.Fatalf("human missing %q in %q", want, human)
			}
		}
		if !strings.Contains(human, "inspect: git --git-dir") || !strings.Contains(human, "import: git fetch") {
			t.Fatalf("human missing inspect/import guidance: %q", human)
		}
		// No secret leakage.
		combined := human + humanJSON
		if strings.Contains(combined, reportSentinel) {
			t.Fatalf("report leaked sentinel")
		}
		if strings.Contains(combined, "sess-") {
			t.Fatalf("report leaked session identifier")
		}
		// Stable across invocations with one clock sample.
		_, human2, _ := reportInvoke(t, stateDir, runID, false)
		_, json2, _ := reportInvoke(t, stateDir, runID, true)
		if human != human2 || humanJSON != json2 {
			t.Fatalf("report not stable:\n%q vs %q\n%q vs %q", human, human2, humanJSON, json2)
		}
		// No writes.
		afterHash, afterTime := reportSnapshotHash(t, stateDir, runID)
		if beforeHash != afterHash || beforeTime != afterTime {
			t.Fatalf("report modified the snapshot")
		}
		afterFiles := reportRunDirFiles(t, stateDir, runID)
		if len(beforeFiles) != len(afterFiles) {
			t.Fatalf("report created files: %v vs %v", beforeFiles, afterFiles)
		}
		for k := range beforeFiles {
			if !afterFiles[k] {
				t.Fatalf("report removed %s", k)
			}
		}
		assertZeroAdapterCalls(t, binDir)
	})

	t.Run("failure", func(t *testing.T) {
		repoDir, head := reportSetupRepo(t)
		binDir := t.TempDir()
		reportWriteExe(t, binDir, "dev-tool")
		reportWriteExe(t, binDir, "rev-tool")
		reportWriteExe(t, binDir, "gate-tool")
		planPath, configPath, stateDir := reportSetupPlan(t, repoDir, binDir, []string{"alpha"})
		res := reportValidate(t, repoDir, planPath, configPath, stateDir)
		w, err := state.CreateRunFromValidation(stateDir, res)
		if err != nil {
			t.Fatal(err)
		}
		runID := w.RunID()
		candidate := reportCandidateHex("candidate-failure-alpha")
		reportWriteResult(t, w, state.Result{
			Seq: 1, RunID: runID, Kind: state.OpVerify, TaskID: "alpha",
			TaskParent: head, Candidate: candidate, Attempt: "a1",
			Phase: "verify:check", Passed: false, DurationMs: 90, PID: 1101, PGID: 1101,
			Detail: "verification failed: gate check command: process exit 1", Cleanup: state.CleanupConfirmed, CleanupDetail: "confirmed",
			SessionID: reportSentinel,
		})
		snap := w.Snapshot()
		snap.StartedAt = fixedNow.Add(-8 * time.Minute).Format(time.RFC3339)
		snap.RunStatus = state.RunFailed
		snap.StopReason = "verification_failed: gate check failed"
		snap.RunActiveMs = 900
		snap.Tasks = []state.TaskState{{
			ID: "alpha", State: state.TaskBlocked, ActiveMs: 800,
			ActivatedAt: fixedNow.Add(-8 * time.Minute).Format(time.RFC3339),
			BlockReason: "verification_failed: gate check failed",
			TaskParent:  head, Candidate: candidate, Attempt: "a1",
			GateOpSeqs: []uint64{1}, GateFailure: "verification failed: gate check",
		}}
		snap.GateHistory = []state.GateEvidence{{OpSeq: 1, TaskID: "alpha", GateName: "check", Passed: false, ResultSeq: 1}}
		snap.ResultRefs = []uint64{1}
		snap.Usage = map[string]state.RoleUsage{
			state.RoleDeveloper: {Invocations: 1, InputTokens: 60, OutputTokens: 30},
		}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		code, human, _ := reportInvoke(t, stateDir, runID, false)
		if code != 0 {
			t.Fatalf("human exit=%d", code)
		}
		codeJ, js, _ := reportInvoke(t, stateDir, runID, true)
		if codeJ != 0 {
			t.Fatalf("json exit=%d", codeJ)
		}
		var obj map[string]any
		if err := json.Unmarshal([]byte(js), &obj); err != nil {
			t.Fatal(err)
		}
		if obj["status"] != state.RunFailed || obj["disposition"] != "failed" {
			t.Fatalf("failure disposition: %v", obj)
		}
		if obj["approved_commit"] != nil {
			t.Fatalf("failed run must not present approved commit: %v", obj["approved_commit"])
		}
		if obj["reason_code"] != "verification_failed" {
			t.Fatalf("reason_code = %v", obj["reason_code"])
		}
		tasks := obj["tasks"].([]any)
		task0 := tasks[0].(map[string]any)
		if task0["block_reason"] != "verification_failed" {
			t.Fatalf("task block_reason = %v", task0["block_reason"])
		}
		for _, want := range []string{"failed", "verification_failed", "check", "failed"} {
			if !strings.Contains(human, want) {
				t.Fatalf("human missing %q in %q", want, human)
			}
		}
		if strings.Contains(human, candidate) && strings.Contains(human, "approved_commit: "+candidate) {
			t.Fatalf("candidate presented as approved: %q", human)
		}
		if strings.Contains(human+js, reportSentinel) {
			t.Fatalf("leaked sentinel in failure")
		}
		if !strings.Contains(human, "next_action:") {
			t.Fatalf("human missing next_action")
		}
		assertZeroAdapterCalls(t, binDir)
	})

	t.Run("partial usage", func(t *testing.T) {
		repoDir, head := reportSetupRepo(t)
		binDir := t.TempDir()
		reportWriteExe(t, binDir, "dev-tool")
		reportWriteExe(t, binDir, "rev-tool")
		reportWriteExe(t, binDir, "gate-tool")
		planPath, configPath, stateDir := reportSetupPlan(t, repoDir, binDir, []string{"alpha"})
		res := reportValidate(t, repoDir, planPath, configPath, stateDir)
		w, err := state.CreateRunFromValidation(stateDir, res)
		if err != nil {
			t.Fatal(err)
		}
		runID := w.RunID()
		reportWriteResult(t, w, state.Result{
			Seq: 1, RunID: runID, Kind: state.OpDevelop, TaskID: "alpha",
			TaskParent: head, Attempt: "a1", Phase: "develop", Passed: true, DurationMs: 150, PID: 1201, PGID: 1201,
			Detail: "did work", Cleanup: state.CleanupConfirmed, CleanupDetail: "confirmed",
			SessionID: reportSentinel,
		})
		snap := w.Snapshot()
		snap.StartedAt = fixedNow.Add(-3 * time.Minute).Format(time.RFC3339)
		snap.RunStatus = state.RunPaused
		snap.StopReason = "usage_incomplete: token telemetry unknown"
		snap.RunActiveMs = 400
		snap.RunActiveIncomplete = true
		snap.UncertainBudgetMs = 250
		in1, out1 := int64(10), int64(5)
		snap.Usage = map[string]state.RoleUsage{
			state.RoleDeveloper: {Invocations: 1, InputTokens: 10, OutputTokens: 5, Unknown: 1, Incomplete: true},
		}
		snap.UsageScopes = map[string]state.RoleUsage{
			state.RoleDeveloper + ":secret-sentinel-report-xyz-12345": {Invocations: 1, InputTokens: 10, Unknown: 1, Incomplete: true},
		}
		snap.UsageBaselines = map[string]state.UsageCursor{
			reportSentinel: {Session: reportSentinel, Role: state.RoleDeveloper, Scope: "alpha", Input: &in1, Output: &out1, UpdatedSeq: 1},
		}
		snap.TurnEvidence = []state.TurnRecord{{
			Seq: 1, OpID: state.FormatOpID(1), Role: state.RoleDeveloper, Scope: "secret-sentinel-report-xyz-12345",
			Phase: "develop", Model: reportSentinel, Input: &in1, Output: &out1, Incomplete: true, DurationMs: 150,
		}}
		_ = state.RecordQuota(&snap, 1, state.RoleDeveloper, "secret-sentinel-report-xyz-12345", "quota", reportSentinel)
		snap.Tasks = []state.TaskState{{
			ID: "alpha", State: state.TaskImplementing, ActiveMs: 300,
			ActivatedAt:      fixedNow.Add(-3 * time.Minute).Format(time.RFC3339),
			ActiveIncomplete: true, UncertainBudgetMs: 250,
			TaskParent: head, Attempt: "a1",
		}}
		snap.ResultRefs = []uint64{1}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		code, human, _ := reportInvoke(t, stateDir, runID, false)
		if code != 0 {
			t.Fatalf("exit=%d", code)
		}
		_, js, _ := reportInvoke(t, stateDir, runID, true)
		var obj map[string]any
		if err := json.Unmarshal([]byte(js), &obj); err != nil {
			t.Fatal(err)
		}
		usage := obj["usage"].(map[string]any)[state.RoleDeveloper].(map[string]any)
		if usage["incomplete"] != true || usage["unknown"].(float64) != 1 {
			t.Fatalf("usage coverage = %v", usage)
		}
		if !strings.Contains(human, "coverage=partial_or_unknown") {
			t.Fatalf("human missing partial_or_unknown in %q", human)
		}
		tasks := obj["tasks"].([]any)
		task0 := tasks[0].(map[string]any)
		if task0["active_time_incomplete"] != true || int64(task0["uncertain_budget_ms"].(float64)) != 250 {
			t.Fatalf("task incomplete timing = %v", task0)
		}
		if obj["active_time_incomplete"] != true || int64(obj["uncertain_budget_ms"].(float64)) != 250 {
			t.Fatalf("run incomplete timing = %v", obj)
		}
		if strings.Contains(human+js, reportSentinel) {
			t.Fatalf("leaked sentinel in partial usage: %q %q", human, js)
		}
		assertZeroAdapterCalls(t, binDir)
	})

	t.Run("overlap", func(t *testing.T) {
		repoDir, head := reportSetupRepo(t)
		binDir := t.TempDir()
		reportWriteExe(t, binDir, "dev-tool")
		reportWriteExe(t, binDir, "rev-tool")
		reportWriteExe(t, binDir, "gate-tool")
		planPath, configPath, stateDir := reportSetupPlan(t, repoDir, binDir, []string{"alpha", "beta"})
		res := reportValidate(t, repoDir, planPath, configPath, stateDir)
		w, err := state.CreateRunFromValidation(stateDir, res)
		if err != nil {
			t.Fatal(err)
		}
		runID := w.RunID()
		candA := reportCandidateHex("candidate-alpha-overlap")
		candB := reportCandidateHex("candidate-beta-overlap")
		reportWriteResult(t, w, state.Result{
			Seq: 1, RunID: runID, Kind: state.OpVerify, TaskID: "alpha",
			TaskParent: head, Candidate: candA, Attempt: "a1",
			Phase: "verify:check", Passed: true, DurationMs: 6000, PID: 1301, PGID: 1301,
			Detail: "gate check passed", Cleanup: state.CleanupConfirmed, CleanupDetail: "confirmed",
		})
		reportWriteResult(t, w, state.Result{
			Seq: 2, RunID: runID, Kind: state.OpVerify, TaskID: "beta",
			TaskParent: head, Candidate: candB, Attempt: "a1",
			Phase: "verify:check", Passed: true, DurationMs: 6000, PID: 1302, PGID: 1302,
			Detail: "gate check passed", Cleanup: state.CleanupConfirmed, CleanupDetail: "confirmed",
		})
		snap := w.Snapshot()
		snap.StartedAt = fixedNow.Add(-10 * time.Minute).Format(time.RFC3339)
		snap.UpdatedAt = fixedNow.Add(-2 * time.Minute).Format(time.RFC3339)
		snap.RunStatus = state.RunPaused
		snap.StopReason = "operator pause requested"
		// Concurrent work counts once in run active time.
		snap.RunActiveMs = 7000
		snap.Tasks = []state.TaskState{
			{ID: "alpha", State: state.TaskVerifying, ActiveMs: 6000, ActivatedAt: fixedNow.Add(-10 * time.Minute).Format(time.RFC3339), TaskParent: head, Candidate: candA, Attempt: "a1", GateOpSeqs: []uint64{1}},
			{ID: "beta", State: state.TaskVerifying, ActiveMs: 6000, ActivatedAt: fixedNow.Add(-10 * time.Minute).Format(time.RFC3339), TaskParent: head, Candidate: candB, Attempt: "a1", GateOpSeqs: []uint64{2}},
		}
		snap.GateHistory = []state.GateEvidence{
			{OpSeq: 1, TaskID: "alpha", GateName: "check", Passed: true, ResultSeq: 1},
			{OpSeq: 2, TaskID: "beta", GateName: "check", Passed: true, ResultSeq: 2},
		}
		snap.ResultRefs = []uint64{1, 2}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		_, human, _ := reportInvoke(t, stateDir, runID, false)
		_, js, _ := reportInvoke(t, stateDir, runID, true)
		var obj map[string]any
		if err := json.Unmarshal([]byte(js), &obj); err != nil {
			t.Fatal(err)
		}
		if int64(obj["active_ms"].(float64)) != 7000 {
			t.Fatalf("run active_ms = %v want 7000 (counted once)", obj["active_ms"])
		}
		if int64(obj["active_process_ms"].(float64)) != 12000 {
			t.Fatalf("process_ms = %v want 12000 (summed overlap)", obj["active_process_ms"])
		}
		tasks := obj["tasks"].([]any)
		if len(tasks) != 2 || tasks[0].(map[string]any)["task_id"] != "alpha" || tasks[1].(map[string]any)["task_id"] != "beta" {
			t.Fatalf("task order = %v", tasks)
		}
		if tasks[0].(map[string]any)["active_ms"].(float64) != 6000 || tasks[1].(map[string]any)["active_ms"].(float64) != 6000 {
			t.Fatalf("per-task active = %v", tasks)
		}
		if !strings.Contains(human, "active_ms: 7000") || !strings.Contains(human, "active_process_ms: 12000") {
			t.Fatalf("human missing overlap timings: %q", human)
		}
		if strings.Contains(human+js, reportSentinel) {
			t.Fatalf("leaked sentinel in overlap")
		}
		assertZeroAdapterCalls(t, binDir)
	})

	t.Run("long paused interval", func(t *testing.T) {
		repoDir, head := reportSetupRepo(t)
		binDir := t.TempDir()
		reportWriteExe(t, binDir, "dev-tool")
		reportWriteExe(t, binDir, "rev-tool")
		reportWriteExe(t, binDir, "gate-tool")
		planPath, configPath, stateDir := reportSetupPlan(t, repoDir, binDir, []string{"alpha"})
		res := reportValidate(t, repoDir, planPath, configPath, stateDir)
		w, err := state.CreateRunFromValidation(stateDir, res)
		if err != nil {
			t.Fatal(err)
		}
		runID := w.RunID()
		snap := w.Snapshot()
		// Started 11h before the frozen clock; active budgets unchanged.
		snap.StartedAt = fixedNow.Add(-11 * time.Hour).Format(time.RFC3339)
		snap.RunStatus = state.RunPaused
		snap.StopReason = "operator pause requested"
		snap.RunActiveMs = 5000
		snap.Tasks = []state.TaskState{{
			ID: "alpha", State: state.TaskPending,
			// Never started: no activation, no misleading zero.
		}}
		_ = head
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		_, human, _ := reportInvoke(t, stateDir, runID, false)
		_, js, _ := reportInvoke(t, stateDir, runID, true)
		var obj map[string]any
		if err := json.Unmarshal([]byte(js), &obj); err != nil {
			t.Fatal(err)
		}
		elapsed := int64(obj["elapsed_ms"].(float64))
		active := int64(obj["active_ms"].(float64))
		if elapsed < 10*60*60*1000 {
			t.Fatalf("elapsed %d must include the long pause (>=10h)", elapsed)
		}
		if active != 5000 {
			t.Fatalf("active %d must preserve measured time, want 5000", active)
		}
		tasks := obj["tasks"].([]any)
		if tasks[0].(map[string]any)["active_ms"] != nil {
			t.Fatalf("unstarted task active_ms must be null, got %v", tasks[0])
		}
		if !strings.Contains(human, "active_ms: unknown") {
			t.Fatalf("human must show unknown for unstarted task: %q", human)
		}
		if !strings.Contains(human, "elapsed_ms:") {
			t.Fatalf("human missing elapsed_ms")
		}
		if strings.Contains(human+js, reportSentinel) {
			t.Fatalf("leaked sentinel in long pause")
		}
		// Elapsed uses one clock sample: two reports with the same frozen
		// clock are byte-identical.
		_, human2, _ := reportInvoke(t, stateDir, runID, false)
		_, js2, _ := reportInvoke(t, stateDir, runID, true)
		if human != human2 || js != js2 {
			t.Fatalf("long pause report not stable")
		}
		assertZeroAdapterCalls(t, binDir)
	})

	t.Run("redaction disposition checkpoint quoting and process evidence", func(t *testing.T) {
		t.Setenv("REPORT_SELECTED_SECRET", "explicit-env-secret-987")
		snap := state.Snapshot{}
		snap.Approval.Config.Developer.InheritEnv = []string{"REPORT_SELECTED_SECRET"}
		snap.Approval.Config.Developer.Env = map[string]string{"TOKEN": reportSentinel}
		snap.Sessions = map[string]string{"review:alpha": "persisted-session-54321"}
		secrets, unsafe := reportSecretValues(snap)
		if unsafe {
			t.Fatal("selected test environment secret should be available")
		}
		detail := reportReviewDetail(t, state.VerdictApproved,
			"summary explicit-env-secret-987 persisted-session-54321",
			[]map[string]any{{"id": "persisted-session-54321", "severity": "high", "evidence": "token=" + reportSentinel, "action": "use explicit-env-secret-987"}},
			[]string{"retain persisted-session-54321"})
		summary, findings, decisions := parseReviewDetail(detail, secrets, false)
		joined := summary + fmt.Sprint(findings) + fmt.Sprint(decisions)
		for _, secret := range []string{"explicit-env-secret-987", "persisted-session-54321", reportSentinel} {
			if strings.Contains(joined, secret) {
				t.Fatalf("review excerpt leaked %q: %s", secret, joined)
			}
		}
		if _, ok := os.LookupEnv("REPORT_SELECTED_SECRET"); !ok {
			t.Fatal("test secret env unexpectedly missing")
		}
		if got := sanitizeExcerpt("possibly secret", 100, secrets, true); got != "" {
			t.Fatalf("unsafe excerpt was retained: %q", got)
		}

		live := state.Snapshot{RunStatus: state.RunRunning, CurrentOperation: &state.Operation{Seq: 1, State: state.OpIntended}}
		if !live.HasUnresolvedExecution() || reportDisposition(live, state.RunRunning, "", true) != state.RunRunning {
			t.Fatal("healthy live writer should remain ordinary running disposition despite an in-flight operation")
		}
		if got := reportNextAction(live, state.RunRunning, "", false, true); !strings.Contains(got, "observe progress") {
			t.Fatalf("live next action = %q", got)
		}
		if got := reportDisposition(live, "interrupted", "", false); got != "hold" {
			t.Fatalf("unresolved recovery disposition = %q", got)
		}
		if got := reportNextAction(live, "interrupted", "", false, false); !strings.Contains(got, "resolve child processes") {
			t.Fatalf("uncertain recovery next action = %q", got)
		}
		if got := reportDisposition(state.Snapshot{}, state.RunCompletedWithBlocked, "", false); got != "hold" {
			t.Fatalf("unverified blocked completion disposition = %q", got)
		}
		if got := reportNextAction(state.Snapshot{}, state.RunCompletedWithBlocked, "", false, false); !strings.Contains(got, "checkpoint integrity hold") {
			t.Fatalf("checkpoint hold guidance = %q", got)
		}
		path := "/tmp/private repo's git"
		quoted := shellQuote(path)
		if quoted != "'/tmp/private repo'\\''s git'" {
			t.Fatalf("import path is not shell quoted or pinned: %q", quoted)
		}
		var human bytes.Buffer
		doc := &reportDoc{RunID: "run", Status: state.RunCompleted, Disposition: "completed", ApprovedCommit: headlessOID(), PrivateGitPath: path, ApprovedRef: workspace.ApprovedRef, NextAction: "inspect checkpoint"}
		renderReportHuman(&human, doc)
		wantFetch := "import: git fetch " + quoted + " " + headlessOID() + ":refs/heads/imported-approved"
		if !strings.Contains(human.String(), wantFetch) || strings.Contains(human.String(), "refs/heads/doit-approved:refs/heads/imported-approved") {
			t.Fatalf("import command not quoted and object-pinned: %q", human.String())
		}
		doc.Disposition = "hold"
		doc.ApprovedCommit = nil
		doc.NextAction = reportNextAction(state.Snapshot{}, state.RunCompletedWithBlocked, "", false, false)
		human.Reset()
		renderReportHuman(&human, doc)
		if !strings.Contains(human.String(), "checkpoint integrity hold") || !strings.Contains(human.String(), "repair the private approved ref") {
			t.Fatalf("human checkpoint repair guidance missing: %q", human.String())
		}
		encoded, _ := json.Marshal(doc)
		var jsonDoc reportDoc
		if err := json.Unmarshal(encoded, &jsonDoc); err != nil || jsonDoc.Disposition != "hold" || !strings.Contains(jsonDoc.NextAction, "checkpoint integrity hold") {
			t.Fatalf("json checkpoint repair guidance missing: %s (%v)", encoded, err)
		}
		if !processDurationEvidence(state.Result{Kind: state.OpVerify, Phase: "verify:check", DurationMs: 10, PID: 42, PGID: 42}) ||
			processDurationEvidence(state.Result{Kind: state.OpVerify, Phase: "verify:check", DurationMs: 10}) ||
			!processDurationUnknown(state.Result{Kind: state.OpVerify, Phase: "verify:check", DurationMs: 10}) ||
			processDurationEvidence(state.Result{Kind: state.OpDevelop, Phase: "native:preflight", DurationMs: 20}) ||
			processDurationEvidence(state.Result{Kind: state.OpPublish, Phase: "publish", DurationMs: 30}) {
			t.Fatal("process timing accepted non-process or metadata duration")
		}
	})
}

func headlessOID() string { return "0123456789abcdef0123456789abcdef01234567" }
