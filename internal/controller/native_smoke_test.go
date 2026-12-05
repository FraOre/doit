package controller

import (
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/FraOre/doit/internal/native"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
)

func TestRealNativeSmoke(t *testing.T) {
	if !native.ShouldRunSmoke() {
		t.Skip("supervised native smoke requires separate owner authorization")
	}
	res, err := native.PrepareSmoke()
	if err != nil {
		t.Fatalf("smoke refused: %v", err)
	}
	ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	out, err := RunSingleTask(ctx, StartOptions{
		Validation: res, StateRoot: res.StateRoot, ParentEnv: os.Environ(), Native: true,
		ReportNativePreflight: func(evidence native.PreflightResult) {
			t.Logf("versions: OpenCode=%s Codex=%s; warnings: %s %s",
				evidence.OpenCodeVersion, evidence.CodexVersion, evidence.OpenCodeWarning, evidence.CodexWarning)
		},
	})
	if err != nil {
		t.Fatalf("smoke stopped: %v; inspect the private state for evidence", err)
	}
	if out.NativeEvidence == nil {
		t.Log("versions unavailable; inspect the private state")
	}
	var openCode, codex int
	for _, invocation := range out.Invocations {
		if !invocation.Started {
			continue
		}
		switch invocation.Role {
		case state.RoleDeveloper:
			openCode++
		case state.RoleReviewer:
			codex++
		}
	}
	t.Logf("run=%s status=%s task=%s state=%s hold=%s OpenCode=%d Codex=%d reservations=%d/%d active_ms=%d",
		out.RunID, out.RunStatus, out.TaskID, out.TaskState, out.BlockReason, openCode, codex,
		out.Reservations.DeveloperInvocations, out.Reservations.ReviewerInvocations, out.RunActiveMs)
	for _, gate := range out.GateHistory {
		t.Logf("gate %s passed=%t", gate.GateName, gate.Passed)
	}
	for _, review := range out.ReviewHistory {
		t.Logf("candidate %s verdict=%s", review.Candidate, review.Verdict)
	}
	if out.TaskState != state.TaskApproved || out.NoChange {
		t.Log("development through publication of a changed candidate remains unverified")
	}
}

func TestNativeSmokeGuards(t *testing.T) {
	t.Setenv("DOIT_REAL_AGENT_TESTS", "")
	t.Setenv("DOIT_REAL_SMOKE_AUTHORIZATION", "1")
	if native.ShouldRunSmoke() {
		t.Fatal("smoke enabled by default")
	}
	if _, err := native.PrepareSmoke(); err == nil {
		t.Fatal("missing opt-in accepted")
	}
	t.Setenv("DOIT_REAL_AGENT_TESTS", "1")
	t.Setenv("DOIT_REAL_SMOKE_AUTHORIZATION", "")
	if _, err := native.PrepareSmoke(); err == nil {
		t.Fatal("missing separate authorization accepted")
	}
	if err := native.RequireDisposable(t.TempDir()); err == nil {
		t.Fatal("non-disposable target accepted")
	}
	res := &validate.Result{Plan: validate.Plan{Tasks: []validate.Task{{}}}, TaskOrder: []string{"task"}, Config: validate.Config{Limits: validate.Limits{DeveloperInvocations: 2, ReviewerInvocations: 2, AgentTimeout: 5 * time.Minute, VerificationTimeout: 5 * time.Minute, TaskTimeout: 20 * time.Minute, RunTimeout: 20 * time.Minute}}}
	if err := native.ValidateSmokeLimits(res); err != nil {
		t.Fatal(err)
	}
	for _, mutate := range []func(*validate.Limits){
		func(l *validate.Limits) { l.DeveloperInvocations = 3 },
		func(l *validate.Limits) { l.ReviewerInvocations = 3 },
		func(l *validate.Limits) { l.AgentTimeout++ },
		func(l *validate.Limits) { l.VerificationTimeout++ },
		func(l *validate.Limits) { l.TaskTimeout++ },
		func(l *validate.Limits) { l.RunTimeout++ },
	} {
		copy := *res
		mutate(&copy.Config.Limits)
		if err := native.ValidateSmokeLimits(&copy); err == nil {
			t.Fatalf("unsafe limits accepted: %+v", copy.Config.Limits)
		}
	}
}

func TestNativeSmokeApprovalClaim(t *testing.T) {
	f := setupSingle(t, `,"limits":{"developer_invocations":2,"reviewer_invocations":2,"agent_timeout":"5m","verification_timeout":"5m","task_timeout":"20m","run_timeout":"20m"}`, []validate.Gate{{Name: "check", Argv: []string{"check"}}}, nil)
	res := validateSingle(t, f)
	root := res.StateRoot
	t.Setenv("PATH", strings.TrimPrefix(envPath(f.parentEnv), "PATH="))
	if err := os.Mkdir(root, 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("DOIT_REAL_AGENT_TESTS", "1")
	t.Setenv("DOIT_REAL_SMOKE_AUTHORIZATION", "1")
	t.Setenv("DOIT_REAL_SMOKE_REPO", res.RepoRoot)
	t.Setenv("DOIT_REAL_SMOKE_PLAN", f.planPath)
	t.Setenv("DOIT_REAL_SMOKE_CONFIG", res.ConfigPath)
	t.Setenv("DOIT_REAL_SMOKE_STATE", root)
	t.Setenv("DOIT_REAL_SMOKE_APPROVAL_DIGEST", res.ApprovalDigest)
	if _, err := native.PrepareSmoke(); err == nil {
		t.Fatal("repository without disposable marker was accepted")
	}
	if err := os.WriteFile(filepath.Join(res.RepoRoot, ".doit-disposable"), []byte("disposable\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	testGit(t, res.RepoRoot, "remote", "add", "origin", "/unused")
	if _, err := native.PrepareSmoke(); err == nil {
		t.Fatal("repository with a remote was accepted")
	}
	testGit(t, res.RepoRoot, "remote", "remove", "origin")
	t.Setenv("DOIT_REAL_SMOKE_APPROVAL_DIGEST", "different")
	if _, err := native.PrepareSmoke(); err == nil {
		t.Fatal("unapproved digest was accepted")
	}
	t.Setenv("DOIT_REAL_SMOKE_APPROVAL_DIGEST", res.ApprovalDigest)
	got, err := native.PrepareSmoke()
	if err != nil || got.ApprovalDigest != res.ApprovalDigest {
		t.Fatalf("approved disposable repository refused: %v", err)
	}
	if _, err := native.PrepareSmoke(); err == nil {
		t.Fatal("approval was reusable")
	}
}
