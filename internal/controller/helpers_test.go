package controller

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
)

func testGit(t *testing.T, dir string, args ...string) string {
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

func testInitRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	testGit(t, dir, "init", "-q")
	testGit(t, dir, "config", "user.email", "t@t.t")
	testGit(t, dir, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(dir, "base.txt"), []byte("base\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	testGit(t, dir, "add", ".")
	testGit(t, dir, "commit", "-qm", "feat: init")
	head := strings.TrimSpace(testGit(t, dir, "rev-parse", "HEAD"))
	return dir, head
}

func testWriteExe(t *testing.T, dir, name, body string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if body == "" {
		body = "#!/bin/sh\nexit 0\n"
	}
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func testParentEnv(t *testing.T, binDir string) []string {
	t.Helper()
	orig := os.Getenv("PATH")
	var keep []string
	for _, p := range filepath.SplitList(orig) {
		if p != "" && filepath.IsAbs(p) {
			keep = append(keep, p)
		}
	}
	newPath := binDir + ":" + strings.Join(keep, ":")
	env := os.Environ()
	for i, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			env[i] = "PATH=" + newPath
		}
	}
	return env
}

type singleFixture struct {
	repoDir    string
	head       string
	planPath   string
	configPath string
	stateDir   string
	parentEnv  []string
	binDir     string
	devAbs     string
	revAbs     string
}

func setupSingle(t *testing.T, configExtra string, gates []validate.Gate, gateBodies map[string]string) singleFixture {
	t.Helper()
	repoDir, head := testInitRepo(t)
	binDir := t.TempDir()
	devAbs := testWriteExe(t, binDir, "dev-tool", "")
	revAbs := testWriteExe(t, binDir, "rev-tool", "")
	// Gate executables: one per gate name.
	gateArgv := map[string]string{}
	for _, g := range gates {
		body := "#!/bin/sh\nexit 0\n"
		if gateBodies != nil {
			if b, ok := gateBodies[g.Name]; ok {
				body = b
			}
		}
		p := testWriteExe(t, binDir, "gate-"+g.Name, body)
		gateArgv[g.Name] = p
	}
	// Build plan with resolved gate paths.
	ver := []any{}
	for _, g := range gates {
		argv := []string{gateArgv[g.Name]}
		argv = append(argv, g.Argv[1:]...)
		entry := map[string]any{"name": g.Name, "argv": argv, "cwd": "."}
		if g.HasTime {
			entry["timeout"] = g.Timeout.String()
		}
		ver = append(ver, entry)
	}
	_ = ver
	planObj := map[string]any{
		"version": 1, "title": "Single task", "objectives": []string{"o"},
		"tasks": []any{map[string]any{
			"id": "alpha", "title": "Alpha", "instructions": "Implement alpha.",
			"depends_on": []string{}, "acceptance_criteria": []string{"alpha-ok: Works."},
			"constraints": []string{}, "commit_message": "feat: implement alpha",
			"verification": ver,
		}},
	}
	planBytes, _ := json.Marshal(planObj)
	planPath := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(planPath, planBytes, 0o644); err != nil {
		t.Fatal(err)
	}
	baseCfg := `{"version": 1, "developer": {"argv": ["` + devAbs + `"], "model": "provider/model"}, "reviewer": {"argv": ["` + revAbs + `"], "model": "gpt-6.2-sol"}}`
	if configExtra != "" {
		// configExtra is a fragment like `, "limits": {...}` inserted before closing brace.
		baseCfg = strings.TrimSuffix(strings.TrimSpace(baseCfg), "}") + configExtra + "}"
	}
	configPath := filepath.Join(t.TempDir(), "doit.local.json")
	if err := os.WriteFile(configPath, []byte(baseCfg), 0o644); err != nil {
		t.Fatal(err)
	}
	stateDir := filepath.Join(t.TempDir(), "state")
	parentEnv := testParentEnv(t, binDir)
	return singleFixture{repoDir: repoDir, head: head, planPath: planPath, configPath: configPath, stateDir: stateDir, parentEnv: parentEnv, binDir: binDir, devAbs: devAbs, revAbs: revAbs}
}

func validateSingle(t *testing.T, f singleFixture) *validate.Result {
	t.Helper()
	res, err := validate.Validate(validate.Options{
		InvokingDir: f.repoDir, PlanFile: f.planPath, RepoDir: f.repoDir,
		ConfigFile: f.configPath, ParentEnv: f.parentEnv, StateDir: f.stateDir,
	})
	if err != nil {
		t.Fatalf("validate: %v", err)
	}
	return res
}

func runSingle(t *testing.T, f singleFixture, dev *FakeDeveloper, rev *FakeReviewer) (*Outcome, *validate.Result) {
	t.Helper()
	res := validateSingle(t, f)
	// Ensure the controller's publish path sees the same PATH.
	t.Setenv("PATH", strings.TrimPrefix(envPath(f.parentEnv), "PATH="))
	// The approved budgets bound each workflow, and go test bounds the
	// suite. An extra wall-clock deadline here can interrupt healthy
	// fixtures on a busy host before they reach the behavior under test.
	out, err := RunSingleTask(t.Context(), StartOptions{Validation: res, StateRoot: f.stateDir, ParentEnv: f.parentEnv, Developer: dev, Reviewer: rev})
	if err != nil {
		t.Fatalf("RunSingleTask: %v", err)
	}
	return out, res
}

func envPath(env []string) string {
	for _, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			return kv
		}
	}
	return "PATH="
}

func shaHex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func mustLoadSnapshot(t *testing.T, stateRoot, runID string) state.Snapshot {
	t.Helper()
	snap, err := state.Load(stateRoot, runID)
	if err != nil {
		t.Fatalf("load snapshot: %v", err)
	}
	return snap
}

func writeFileAction(path, content string) DeveloperAction {
	return func(request DeveloperRequest) error {
		full := filepath.Join(request.WorkDir, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			return err
		}
		return os.WriteFile(full, []byte(content), 0o644)
	}
}

func validHandoff() Handoff {
	return Handoff{
		Defects: "concrete defect in alpha", AffectedFiles: "a.txt",
		RecommendedFixes: "fix a.txt", PreservationConstraints: "keep base.txt",
		AcceptanceCriteria: "alpha-ok passes", RegressionTests: "go test ./...",
	}
}

func validFinding() Finding {
	return Finding{ID: "f1", Severity: "blocking", Criterion: 1, Evidence: "missing file", Action: "add file"}
}
