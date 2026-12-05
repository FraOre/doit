package main

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FraOre/doit/internal/controller"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
	"github.com/FraOre/doit/internal/workspace"
)

func TestVersionAndHelp(t *testing.T) {
	topHelp := "Usage: doit <command>\n\nCommands\n  help [COMMAND]  Show help\n  version         Show the doit version\n  init            Create a private local configuration template\n  validate        Validate a plan and print approval inputs\n  start           Start an approved run with native execution\n  logs            Inspect normalized run events without taking the writer lock\n  status          Inspect a run without taking the writer lock\n  pause           Request a pause at the next durable boundary\n  stop            Request cancellation and a stopped run\n  resume          Resume a paused or interrupted run\n  report          Render run and per-task outcomes without inference\n"
	tests := []struct {
		name       string
		args       []string
		wantStatus int
		wantStdout string
		wantStderr string
	}{
		{name: "no args prints top help", args: nil, wantStatus: 0, wantStdout: topHelp},
		{name: "help prints top help", args: []string{"help"}, wantStatus: 0, wantStdout: topHelp},
		{name: "help help prints usage", args: []string{"help", "help"}, wantStatus: 0, wantStdout: "Usage: doit help [COMMAND]\n"},
		{name: "help version prints usage", args: []string{"help", "version"}, wantStatus: 0, wantStdout: "Usage: doit version\n"},
		{name: "help init prints usage", args: []string{"help", "init"}, wantStatus: 0, wantStdout: "Usage: doit [--state-dir DIR] init [--repo DIR] [--config FILE]\n"},
		{name: "help validate prints usage", args: []string{"help", "validate"}, wantStatus: 0, wantStdout: "Usage: doit [--state-dir DIR] validate --plan FILE [--repo DIR] [--config FILE] [--base REV] [--json]\n"},
		{name: "help start prints usage", args: []string{"help", "start"}, wantStatus: 0, wantStdout: "Usage: doit [--state-dir DIR] start --plan FILE --approve DIGEST [--repo DIR] [--config FILE] [--base REV]\n"},
		{name: "help logs prints usage", args: []string{"help", "logs"}, wantStatus: 0, wantStdout: "Usage: doit [--state-dir DIR] logs RUN_ID [--task ID] [--follow] [--json]\n"},
		{name: "help status prints usage", args: []string{"help", "status"}, wantStatus: 0, wantStdout: "Usage: doit [--state-dir DIR] status RUN_ID [--json]\n"},
		{name: "help pause prints usage", args: []string{"help", "pause"}, wantStatus: 0, wantStdout: "Usage: doit [--state-dir DIR] pause RUN_ID\n"},
		{name: "help stop prints usage", args: []string{"help", "stop"}, wantStatus: 0, wantStdout: "Usage: doit [--state-dir DIR] stop RUN_ID\n"},
		{name: "help resume prints usage", args: []string{"help", "resume"}, wantStatus: 0, wantStdout: "Usage: doit [--state-dir DIR] resume RUN_ID [--recover retry|block]\n"},
		{name: "help report prints usage", args: []string{"help", "report"}, wantStatus: 0, wantStdout: "Usage: doit [--state-dir DIR] report RUN_ID [--json]\n"},
		{name: "version prints release", args: []string{"version"}, wantStatus: 0, wantStdout: "doit 0.1.0\n"},
		{name: "unknown help topic", args: []string{"help", "unknown"}, wantStatus: 2, wantStderr: "unknown"},
		{name: "help version extra", args: []string{"help", "version", "extra"}, wantStatus: 2, wantStderr: "extra"},
		{name: "version extra", args: []string{"version", "extra"}, wantStatus: 2, wantStderr: "extra"},
		{name: "unknown command", args: []string{"unknown"}, wantStatus: 2, wantStderr: "unknown"},
		{name: "start without flags rejected", args: []string{"start"}, wantStatus: 2, wantStderr: "missing required"},
	}

	var helpOutputs []string
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var stdout, stderr bytes.Buffer
			got := run(tt.args, &stdout, &stderr)
			if got != tt.wantStatus {
				t.Fatalf("run(%q) status = %d, want %d", tt.args, got, tt.wantStatus)
			}
			if stdout.String() != tt.wantStdout {
				t.Fatalf("run(%q) stdout = %q, want %q", tt.args, stdout.String(), tt.wantStdout)
			}
			if tt.wantStatus == 0 {
				if stderr.String() != "" {
					t.Fatalf("run(%q) stderr = %q, want empty", tt.args, stderr.String())
				}
				if stdout.String() == "" {
					t.Fatalf("run(%q) stdout is empty", tt.args)
				}
			} else {
				if stdout.String() != "" {
					t.Fatalf("run(%q) stdout = %q, want empty on error", tt.args, stdout.String())
				}
				if stderr.String() != tt.wantStderr && !strings.Contains(stderr.String(), tt.wantStderr) {
					t.Fatalf("run(%q) stderr = %q, want it to mention %q", tt.args, stderr.String(), tt.wantStderr)
				}
				if !strings.HasSuffix(stderr.String(), "\n") {
					t.Fatalf("run(%q) stderr = %q, want trailing newline", tt.args, stderr.String())
				}
			}
			if tt.name == "no args prints top help" || tt.name == "help prints top help" {
				helpOutputs = append(helpOutputs, stdout.String())
			}
		})
	}

	if len(helpOutputs) == 2 && helpOutputs[0] != helpOutputs[1] {
		t.Fatalf("top-level help differs between empty argv and help: %q vs %q", helpOutputs[0], helpOutputs[1])
	}
}

func gitForCLI(t *testing.T, dir string, args ...string) string {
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

func cleanPATHForCLI(t *testing.T, extra string) {
	t.Helper()
	orig := os.Getenv("PATH")
	var keep []string
	for _, p := range filepath.SplitList(orig) {
		if p != "" && filepath.IsAbs(p) {
			keep = append(keep, p)
		}
	}
	if extra != "" {
		keep = append([]string{extra}, keep...)
	}
	t.Setenv("PATH", strings.Join(keep, ":"))
}

func setupCLIRepo(t *testing.T) (repoDir, planPath, configPath, stateDir, head string) {
	t.Helper()
	repoDir = t.TempDir()
	gitForCLI(t, repoDir, "init", "-q")
	gitForCLI(t, repoDir, "config", "user.email", "t@t.t")
	gitForCLI(t, repoDir, "config", "user.name", "t")
	os.WriteFile(filepath.Join(repoDir, "f.txt"), []byte("hello\n"), 0o644)
	gitForCLI(t, repoDir, "add", ".")
	gitForCLI(t, repoDir, "commit", "-qm", "feat: init")
	head = strings.TrimSpace(gitForCLI(t, repoDir, "rev-parse", "HEAD"))
	binDir := t.TempDir()
	for _, n := range []string{"dev-tool", "rev-tool", "gate-tool"} {
		os.WriteFile(filepath.Join(binDir, n), []byte("#!/bin/sh\nexit 0\n"), 0o755)
	}
	cleanPATHForCLI(t, binDir)
	gateAbs := filepath.Join(binDir, "gate-tool")
	devAbs := filepath.Join(binDir, "dev-tool")
	revAbs := filepath.Join(binDir, "rev-tool")
	planJSON := `{"version": 1, "title": "Test plan", "objectives": ["Provide stable validation."], "tasks": [
	  {"id": "alpha", "title": "Alpha", "instructions": "Implement alpha.", "depends_on": ["beta"], "acceptance_criteria": ["alpha-ok: Works."], "constraints": [], "commit_message": "feat: implement alpha", "verification": [{"name": "tests", "argv": ["` + gateAbs + `", "--ok"], "cwd": "."}]},
	  {"id": "beta", "title": "Beta", "instructions": "Implement beta.", "depends_on": [], "acceptance_criteria": ["beta-ok: Works."], "constraints": [], "commit_message": "feat: implement beta", "verification": [{"name": "build", "argv": ["` + gateAbs + `", "build"], "cwd": "."}]}
	]}`
	planPath = filepath.Join(t.TempDir(), "plan.json")
	os.WriteFile(planPath, []byte(planJSON), 0o644)
	configJSON := `{"version": 1, "developer": {"argv": ["` + devAbs + `"], "model": "provider/model"}, "reviewer": {"argv": ["` + revAbs + `"], "model": "gpt-6.2-sol"}}`
	configPath = filepath.Join(t.TempDir(), "doit.local.json")
	os.WriteFile(configPath, []byte(configJSON), 0o644)
	stateDir = filepath.Join(t.TempDir(), "state")
	return repoDir, planPath, configPath, stateDir, head
}

func TestValidateCLI(t *testing.T) {
	repoDir, planPath, configPath, stateDir, head := setupCLIRepo(t)

	runValidate := func(extra ...string) (int, string, string) {
		args := append([]string{"--state-dir", stateDir, "validate", "--plan", planPath, "--repo", repoDir, "--config", configPath}, extra...)
		var stdout, stderr bytes.Buffer
		status := run(args, &stdout, &stderr)
		return status, stdout.String(), stderr.String()
	}

	t.Run("human mode", func(t *testing.T) {
		status, out, errOut := runValidate()
		if status != 0 {
			t.Fatalf("status=%d stderr=%q", status, errOut)
		}
		if errOut != "" {
			t.Fatalf("stderr=%q want empty", errOut)
		}
		for _, want := range []string{"approval_digest:", "plan_sha256:", "config_sha256:", "base_commit:", "task_order:"} {
			if !strings.Contains(out, want) {
				t.Fatalf("human output missing %q in %q", want, out)
			}
		}
		// Executable fingerprints required: digest inputs must be displayed.
		for _, want := range []string{"git_path:", "git_sha256:", "developer_path:", "developer_sha256:", "reviewer_path:", "reviewer_sha256:", "verification[0]_path:", "verification[0]_sha256:"} {
			if !strings.Contains(out, want) {
				t.Fatalf("human output missing executable fingerprint %q in %q", want, out)
			}
		}
		if !strings.Contains(out, "alpha,beta") {
			t.Fatalf("task order not in plan order: %q", out)
		}
		if !strings.Contains(out, head) {
			t.Fatalf("base %q not in output %q", head, out)
		}
		if !strings.Contains(out, "warning: review_cycles") {
			t.Fatalf("human output missing limit warning: %q", out)
		}
	})

	t.Run("json mode reproducible", func(t *testing.T) {
		status, out, errOut := runValidate("--json")
		if status != 0 {
			t.Fatalf("status=%d stderr=%q", status, errOut)
		}
		if errOut != "" {
			t.Fatalf("stderr not empty: %q", errOut)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(out), &got); err != nil {
			t.Fatalf("invalid JSON: %v in %q", err, out)
		}
		if int(got["version"].(float64)) != 1 {
			t.Fatalf("version != 1")
		}
		for _, k := range []string{"approval_digest", "plan_sha256", "config_sha256", "base_commit", "task_order"} {
			if _, ok := got[k]; !ok {
				t.Fatalf("missing field %s", k)
			}
		}
		if got["base_commit"] != head {
			t.Fatalf("base %v != %s", got["base_commit"], head)
		}
		warnings, ok := got["warnings"].([]any)
		if !ok || len(warnings) != 1 || !strings.Contains(warnings[0].(string), "review_cycles") {
			t.Fatalf("JSON warnings = %#v", got["warnings"])
		}
		order := got["task_order"].([]any)
		if len(order) != 2 || order[0] != "alpha" || order[1] != "beta" {
			t.Fatalf("task order = %v", order)
		}
		status2, out2, _ := runValidate("--json")
		if status2 != 0 || out2 != out {
			t.Fatalf("not reproducible: %q vs %q", out, out2)
		}
		// Human and JSON digests agree.
		_, humanOut, _ := runValidate()
		var humanDigest string
		for _, line := range strings.Split(humanOut, "\n") {
			if strings.HasPrefix(line, "approval_digest:") {
				humanDigest = strings.TrimSpace(strings.TrimPrefix(line, "approval_digest:"))
			}
		}
		if humanDigest != got["approval_digest"] {
			t.Fatalf("human %q != json %q", humanDigest, got["approval_digest"])
		}
	})

	t.Run("misuse", func(t *testing.T) {
		cases := [][]string{
			{"validate"},
			{"validate", "--plan", planPath, "--unknown"},
			{"validate", "--plan", planPath, "--repo", repoDir, "--config", configPath, "extra"},
			{"--state-dir", stateDir, "validate", "--plan", planPath, "--json", "--json"},
			{"validate", "--plan", planPath, "--repo", repoDir, "--config", configPath, "--state-dir", "../doit-review-state"},
			{"--state-dir", "../doit-review-state", "validate", "--plan", planPath, "--repo", repoDir, "--config", configPath},
		}
		for i, c := range cases {
			var stdout, stderr bytes.Buffer
			// Prepend global state-dir handling: cases already include validate; ensure state-dir present for isolation.
			args := c
			if len(c) == 0 || c[0] != "--state-dir" {
				// run() supports --state-dir inside validate flags too.
				args = append([]string{"--state-dir", stateDir}, c...)
			}
			_ = i
			if got := run(args, &stdout, &stderr); got != 2 {
				t.Fatalf("case %v status=%d want 2", c, got)
			} else {
				if stdout.String() != "" {
					t.Fatalf("case %v stdout=%q want empty", c, stdout.String())
				}
				if stderr.String() == "" || !strings.HasSuffix(stderr.String(), "\n") {
					t.Fatalf("case %v stderr=%q want newline-terminated", c, stderr.String())
				}
			}
		}
	})

	t.Run("invalid input", func(t *testing.T) {
		bad := filepath.Join(t.TempDir(), "bad.json")
		os.WriteFile(bad, []byte(`{"version": 1}`), 0o644)
		var stdout, stderr bytes.Buffer
		if got := run([]string{"--state-dir", stateDir, "validate", "--plan", bad, "--repo", repoDir, "--config", configPath}, &stdout, &stderr); got != 2 {
			t.Fatalf("status=%d want 2", got)
		}
		if stdout.String() != "" {
			t.Fatalf("stdout=%q want empty", stdout.String())
		}
		if !strings.Contains(stderr.String(), "validate:") {
			t.Fatalf("stderr=%q want validate prefix", stderr.String())
		}
	})

	t.Run("secret redaction", func(t *testing.T) {
		sentinel := "SECRET-SENTINEL-cli-xyz-12345"
		raw, _ := os.ReadFile(configPath)
		var m map[string]any
		json.Unmarshal(raw, &m)
		m["developer"].(map[string]any)["env"] = map[string]any{"TOKEN": sentinel}
		b, _ := json.Marshal(m)
		secretCfg := filepath.Join(t.TempDir(), "secret.json")
		os.WriteFile(secretCfg, b, 0o644)
		for _, extra := range [][]string{{}, {"--json"}} {
			args := append([]string{"--state-dir", stateDir, "validate", "--plan", planPath, "--repo", repoDir, "--config", secretCfg}, extra...)
			var stdout, stderr bytes.Buffer
			if got := run(args, &stdout, &stderr); got != 0 {
				t.Fatalf("status=%d stderr=%q", got, stderr.String())
			}
			if strings.Contains(stdout.String(), sentinel) || strings.Contains(stderr.String(), sentinel) {
				t.Fatalf("secret leaked in CLI output")
			}
		}
	})
}

func TestInitCLI(t *testing.T) {
	repoDir := t.TempDir()
	gitForCLI(t, repoDir, "init", "-q")
	gitForCLI(t, repoDir, "config", "user.email", "t@t.t")
	gitForCLI(t, repoDir, "config", "user.name", "t")
	os.WriteFile(filepath.Join(repoDir, "f.txt"), []byte("hello\n"), 0o644)
	gitForCLI(t, repoDir, "add", ".")
	gitForCLI(t, repoDir, "commit", "-qm", "feat: init")
	stateDir := filepath.Join(t.TempDir(), "state")

	t.Run("creates private template and refuses overwrite", func(t *testing.T) {
		target := filepath.Join(t.TempDir(), "doit.local.json")
		var stdout, stderr bytes.Buffer
		if got := run([]string{"--state-dir", stateDir, "init", "--repo", repoDir, "--config", target}, &stdout, &stderr); got != 0 {
			t.Fatalf("init status=%d stderr=%q", got, stderr.String())
		}
		if !strings.Contains(stdout.String(), target) {
			t.Fatalf("init stdout=%q want target", stdout.String())
		}
		fi, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm()&0o077 != 0 {
			t.Fatalf("init file must be owner-only, got %o", fi.Mode().Perm())
		}
		before, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		var stdout2, stderr2 bytes.Buffer
		if got := run([]string{"--state-dir", stateDir, "init", "--repo", repoDir, "--config", target}, &stdout2, &stderr2); got != 2 {
			t.Fatalf("overwrite status=%d want 2", got)
		}
		if !strings.Contains(stderr2.String(), "already exists") {
			t.Fatalf("overwrite stderr=%q", stderr2.String())
		}
		after, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if string(after) != string(before) {
			t.Fatalf("overwrite changed existing config")
		}
	})

	t.Run("warns on unignored location through repository alias", func(t *testing.T) {
		alias := filepath.Join(t.TempDir(), "alias")
		if err := os.Symlink(repoDir, alias); err != nil {
			t.Fatal(err)
		}
		target := filepath.Join(alias, "nested", "config.json")
		var stdout, stderr bytes.Buffer
		if got := run([]string{"init", "--repo", repoDir, "--config", target}, &stdout, &stderr); got != 0 {
			t.Fatalf("init status=%d stderr=%q", got, stderr.String())
		}
		if !strings.Contains(stderr.String(), "not ignored") {
			t.Fatalf("expected unignored warning, got %q", stderr.String())
		}
		if err := os.Remove(target); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("warns on tracked location", func(t *testing.T) {
		tracked := filepath.Join(repoDir, "doit.local.json")
		os.WriteFile(tracked, []byte("{}\n"), 0o644)
		gitForCLI(t, repoDir, "add", "doit.local.json")
		os.Remove(tracked)
		var stdout, stderr bytes.Buffer
		if got := run([]string{"--state-dir", stateDir, "init", "--repo", repoDir}, &stdout, &stderr); got != 0 {
			t.Fatalf("init status=%d stderr=%q", got, stderr.String())
		}
		if !strings.Contains(stderr.String(), "tracked") {
			t.Fatalf("tracked init must warn, stderr=%q", stderr.String())
		}
		os.Remove(filepath.Join(repoDir, "doit.local.json"))
	})

	t.Run("misuse", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if got := run([]string{"--state-dir", stateDir, "init", "--repo", repoDir, "extra"}, &stdout, &stderr); got != 2 {
			t.Fatalf("status=%d want 2", got)
		}
	})
}

func TestResumeCLI(t *testing.T) {
	setup := func(t *testing.T) (stateDir string) {
		t.Helper()
		return t.TempDir()
	}

	t.Run("parsing and exit codes", func(t *testing.T) {
		stateDir := setup(t)
		cases := []struct {
			name string
			args []string
		}{
			{"missing run id", []string{"resume"}},
			{"malformed id", []string{"resume", "not-hex"}},
			{"short id", []string{"resume", "abc"}},
			{"duplicate recover", []string{"resume", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "--recover", "retry", "--recover", "block"}},
			{"invalid recover", []string{"resume", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "--recover", "sometimes"}},
			{"extra arg", []string{"resume", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "extra"}},
			{"empty ID with extra arg", []string{"resume", "", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}},
			{"unknown flag", []string{"resume", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "--unknown"}},
			{"missing recover value", []string{"resume", "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "--recover"}},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				args := append([]string{"--state-dir", stateDir}, tc.args...)
				var stdout, stderr bytes.Buffer
				if got := run(args, &stdout, &stderr); got != 2 {
					t.Fatalf("status=%d want 2, stderr=%q", got, stderr.String())
				}
				if stdout.String() != "" {
					t.Fatalf("stdout=%q want empty on invalid args", stdout.String())
				}
			})
		}
	})

	t.Run("unknown run fails closed", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if got := run([]string{"--state-dir", t.TempDir(), "resume", "ffffffffffffffffffffffffffffffff"}, &stdout, &stderr); got != 1 {
			t.Fatalf("unknown run status=%d, stderr=%q", got, stderr.String())
		}
	})

	t.Run("locked recovery hold and backend", func(t *testing.T) {
		repoDir, planPath, configPath, stateDir, _ := setupCLIRepo(t)
		wd, _ := os.Getwd()
		res, err := validate.Validate(validate.Options{InvokingDir: wd, PlanFile: planPath, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: os.Environ(), StateDir: stateDir})
		if err != nil {
			t.Fatal(err)
		}
		w, err := state.CreateRunFromValidation(stateDir, res)
		if err != nil {
			t.Fatal(err)
		}
		runID := w.RunID()
		runDir := state.RunDir(res.StateRoot, runID)
		if _, err := workspace.InitStore(t.Context(), res, runDir, os.Environ()); err != nil {
			t.Fatal(err)
		}
		snap := w.Snapshot()
		snap.RunStatus = state.RunRunning
		snap.ApprovedTip = res.BaseCommit
		snap.Tasks = []state.TaskState{{ID: "alpha", State: state.TaskPending}, {ID: "beta", State: state.TaskImplementing, TaskParent: res.BaseCommit}}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		// Unresolved intent without result.
		snap = w.Snapshot()
		op := state.PaidIntent(snap.OpSeqHighWater+1, state.OpDevelop, "beta", state.RoleDeveloper, 60000)
		op.TaskParent = res.BaseCommit
		snap.Operations = append(snap.Operations, op)
		snap.Reservations.DeveloperAttempts["beta"]++
		snap.Reservations.DeveloperInvocations++
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		// Live writer fences a second resume.
		var stdout, stderr bytes.Buffer
		if got := run([]string{"--state-dir", stateDir, "resume", runID}, &stdout, &stderr); got != 6 {
			t.Fatalf("live writer status=%d want 6, stderr=%q", got, stderr.String())
		}
		if stdout.String() != "" {
			t.Fatalf("live writer stdout=%q want empty", stdout.String())
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		// A verified approved tip can coexist with a damaged pinned base.
		// Report the integrity error and keep the durable pause visible.
		baseRef := filepath.Join(runDir, "git", filepath.FromSlash(workspace.BaseRef))
		baseData, err := os.ReadFile(baseRef)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(baseRef); err != nil {
			t.Fatal(err)
		}
		stdout.Reset()
		stderr.Reset()
		if got := run([]string{"--state-dir", stateDir, "resume", runID, "--recover", "block"}, &stdout, &stderr); got != 1 ||
			!strings.Contains(stdout.String(), "disposition: paused") ||
			!strings.Contains(stdout.String(), "approved_tip: "+res.BaseCommit) ||
			!strings.Contains(stdout.String(), "repair local Git or workspace evidence") ||
			!strings.Contains(stderr.String(), "recovery integrity failure") {
			t.Fatalf("integrity hold status=%d stdout=%q stderr=%q", got, stdout.String(), stderr.String())
		}
		held, err := state.Load(stateDir, runID)
		if err != nil || held.RunStatus != state.RunPaused || !held.RecoveryIntegrityHold || held.ReferencesResult(1) {
			t.Fatalf("integrity error did not leave the operation fenced: %+v %v", held, err)
		}
		if err := os.WriteFile(baseRef, baseData, 0600); err != nil {
			t.Fatal(err)
		}
		// Plain resume holds without launches and fences a second run.
		stdout.Reset()
		stderr.Reset()
		if got := run([]string{"--state-dir", stateDir, "resume", runID}, &stdout, &stderr); got != 4 {
			t.Fatalf("plain hold status=%d want 4, stdout=%q stderr=%q", got, stdout.String(), stderr.String())
		}
		out := stdout.String()
		for _, want := range []string{"run_id: " + runID, "disposition: paused", "approved_tip:", "next_action:"} {
			if !strings.Contains(out, want) {
				t.Fatalf("hold output missing %q in %q", want, out)
			}
		}
		if strings.Contains(out, "sess-") || strings.Contains(stderr.String(), "sess-") {
			t.Fatalf("leaked session identifier in hold output")
		}
		// Continuation without a backend leaves a durable paused hold.
		stdout.Reset()
		stderr.Reset()
		resumeTestBackend = nil
		if got := run([]string{"--state-dir", stateDir, "resume", runID, "--recover", "retry"}, &stdout, &stderr); got != 4 {
			t.Fatalf("backend-unavailable status=%d want 4, stdout=%q stderr=%q", got, stdout.String(), stderr.String())
		}
		// Injected fake backend exercises foreground continuation.
		resumeTestBackend = &resumeBackend{
			Developers: map[string]*controller.FakeDeveloper{"alpha": {Steps: []controller.DeveloperStep{{Summary: "retry"}}}, "beta": {Steps: []controller.DeveloperStep{{Summary: "beta"}}}},
			Reviewers:  map[string]*controller.FakeReviewer{"alpha": {Steps: []controller.ReviewStep{{Verdict: "approved", Summary: "ok", Decisions: []string{"ship"}}}}, "beta": {Steps: []controller.ReviewStep{{Verdict: "approved", Summary: "ok", Decisions: []string{"ship"}}}}},
		}
		t.Cleanup(func() { resumeTestBackend = nil })
		invoke := func(id string, want int, extra ...string) {
			t.Helper()
			stdout.Reset()
			stderr.Reset()
			args := append([]string{"--state-dir", stateDir, "resume", id}, extra...)
			if got := run(args, &stdout, &stderr); got != want {
				t.Fatalf("status=%d want %d, stdout=%q stderr=%q", got, want, stdout.String(), stderr.String())
			}
		}
		invoke(runID, 0)
		invoke(runID, 6)
		created, err := state.CreateRunFromValidation(stateDir, res)
		if err != nil {
			t.Fatal(err)
		}
		createdID := created.RunID()
		if err := created.Close(); err != nil {
			t.Fatal(err)
		}
		resumeTestBackend = nil
		invoke(createdID, 4)
		checkpoint, err := state.Load(stateDir, createdID)
		if err != nil || checkpoint.RunStatus != state.RunPaused || checkpoint.OpSeqHighWater != 0 {
			t.Fatalf("created run did not durably hold without a backend: %+v %v", checkpoint, err)
		}
		if err := os.Remove(configPath); err != nil {
			t.Fatal(err)
		}
		invoke(createdID, 2)
		w, err = state.Acquire(stateDir, createdID)
		if err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.StopReason = "stop requested by operator"
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		invoke(createdID, 5)
		invoke(createdID, 6)
		w, err = state.Acquire(stateDir, runID)
		if err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.RunStatus, snap.StopReason = state.RunPaused, ""
		snap.Tasks[0].State, snap.Tasks[1].State = state.TaskBlocked, state.TaskBlocked
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(configPath, res.ConfigBytes, 0600); err != nil {
			t.Fatal(err)
		}
		invoke(runID, 3)
		invoke(runID, 6)
	})
}
