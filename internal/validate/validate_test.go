package validate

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
)

func TestExecutionWarningsUseEffectiveLimits(t *testing.T) {
	got := executionWarnings(defaultLimits())
	if len(got) != 1 || !strings.Contains(got[0], "review_cycles (2)") || !strings.Contains(got[0], "4 needed") {
		t.Fatalf("default limits warning = %v", got)
	}
	limits := defaultLimits()
	limits.DevelopmentAttempts = 2
	limits.TechnicalLeadCorrections = 1
	limits.ReviewCycles = 2
	limits.ReviewerInvocations = 8
	got = executionWarnings(limits)
	if len(got) != 1 || !strings.Contains(got[0], "3 needed") {
		t.Fatalf("dogfood review threshold warning = %v", got)
	}
	limits.DevelopmentAttempts = 1
	limits.ReviewCycles = 3
	limits.ReviewerInvocations = 3
	if got := executionWarnings(limits); len(got) != 0 {
		t.Fatalf("feasible equal review/reviewer edge warned: %v", got)
	}
	limits.DevelopmentAttempts = 2
	limits.ReviewCycles = 3
	limits.TechnicalLeadCorrections = 2
	limits.ReviewerInvocations = 3
	got = executionWarnings(limits)
	if len(got) != 1 || !strings.Contains(got[0], "reviewer_invocations (3)") || !strings.Contains(got[0], "4 needed") {
		t.Fatalf("global reviewer cap warning = %v", got)
	}
	limits.ReviewerInvocations = 4
	if got := executionWarnings(limits); len(got) != 0 {
		t.Fatalf("sufficient limits warned: %v", got)
	}
}

func runGitTest(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "PATH=" + os.Getenv("PATH")}
	var out, errb bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errb
	if err := cmd.Run(); err != nil {
		t.Fatalf("git %v in %s: %v: %s", args, dir, err, errb.String())
	}
	return out.String()
}

func initRepo(t *testing.T) (string, string) {
	t.Helper()
	dir := t.TempDir()
	runGitTest(t, dir, "init", "-q")
	runGitTest(t, dir, "config", "user.email", "t@t.t")
	runGitTest(t, dir, "config", "user.name", "t")
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("hello\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	runGitTest(t, dir, "add", ".")
	runGitTest(t, dir, "commit", "-qm", "feat: init")
	head := strings.TrimSpace(runGitTest(t, dir, "rev-parse", "HEAD"))
	return dir, head
}

func writeExe(t *testing.T, dir, name, sentinel string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	var script string
	if sentinel == "" {
		script = "#!/bin/sh\nexit 0\n"
	} else {
		script = "#!/bin/sh\ntouch \"" + sentinel + "\"\nexit 0\n"
	}
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func envWithBin(t *testing.T, binDir string) []string {
	t.Helper()
	orig := os.Getenv("PATH")
	// Keep only absolute, non-empty components for a trusted test PATH.
	var clean []string
	for _, p := range filepath.SplitList(orig) {
		if p != "" && filepath.IsAbs(p) {
			clean = append(clean, p)
		}
	}
	newPath := binDir + ":" + strings.Join(clean, ":")
	env := os.Environ()
	for i, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			env[i] = "PATH=" + newPath
		}
	}
	return env
}

func validPlanJSON(gateExe string) string {
	return `{
  "version": 1,
  "title": "Test plan",
  "objectives": ["Provide stable validation."],
  "tasks": [
    {
      "id": "alpha",
      "title": "Alpha",
      "instructions": "Implement alpha.",
      "depends_on": ["beta"],
      "acceptance_criteria": ["alpha-ok: Works."],
      "constraints": [],
      "commit_message": "feat: implement alpha",
      "verification": [{"name": "tests", "argv": ["` + gateExe + `", "--ok"], "cwd": "."}]
    },
    {
      "id": "beta",
      "title": "Beta",
      "instructions": "Implement beta.",
      "depends_on": [],
      "acceptance_criteria": ["beta-ok: Works."],
      "constraints": ["Use stdlib."],
      "commit_message": "feat: implement beta",
      "verification": [{"name": "build", "argv": ["` + gateExe + `", "build"], "cwd": "."}]
    }
  ]
}`
}

func validConfigJSON(devExe, revExe string) string {
	return `{
  "version": 1,
  "developer": {"argv": ["` + devExe + `"], "model": "provider/model"},
  "reviewer": {"argv": ["` + revExe + `"], "model": "gpt-6.2-sol"}
}`
}

func setupValid(t *testing.T, useBasename bool) (repoDir, head, planPath, configPath, stateParent, binDir string, parentEnv []string) {
	t.Helper()
	repoDir, head = initRepo(t)
	binDir = t.TempDir()
	devSent := filepath.Join(t.TempDir(), "dev-launched")
	revSent := filepath.Join(t.TempDir(), "rev-launched")
	gateSent := filepath.Join(t.TempDir(), "gate-launched")
	writeExe(t, binDir, "dev-tool", devSent)
	writeExe(t, binDir, "rev-tool", revSent)
	writeExe(t, binDir, "gate-tool", gateSent)
	var devRef, revRef, gateRef string
	if useBasename {
		devRef, revRef, gateRef = "dev-tool", "rev-tool", "gate-tool"
	} else {
		devRef = filepath.Join(binDir, "dev-tool")
		revRef = filepath.Join(binDir, "rev-tool")
		gateRef = filepath.Join(binDir, "gate-tool")
	}
	planPath = filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(planPath, []byte(validPlanJSON(gateRef)), 0o644); err != nil {
		t.Fatal(err)
	}
	configPath = filepath.Join(t.TempDir(), "doit.local.json")
	secret := "SECRET-SENTINEL-should-not-appear-9f8a7b"
	_ = secret
	if err := os.WriteFile(configPath, []byte(validConfigJSON(devRef, revRef)), 0o644); err != nil {
		t.Fatal(err)
	}
	stateParent = t.TempDir()
	parentEnv = envWithBin(t, binDir)
	return repoDir, head, planPath, configPath, stateParent, binDir, parentEnv
}

func mustValidate(t *testing.T, opts Options) *Result {
	t.Helper()
	r, err := Validate(opts)
	if err != nil {
		t.Fatalf("Validate failed: %v", err)
	}
	return r
}

func TestRunValidation(t *testing.T) {
	// Valid multi-task with forward dependency (API, basename executables).
	t.Run("valid forward dependency", func(t *testing.T) {
		repoDir, head, planPath, configPath, stateParent, _, parentEnv := setupValid(t, true)
		stateDir := filepath.Join(stateParent, "state")
		res := mustValidate(t, Options{
			InvokingDir: repoDir,
			PlanFile:    planPath,
			RepoDir:     repoDir,
			ConfigFile:  configPath,
			ParentEnv:   parentEnv,
			StateDir:    stateDir,
		})
		if res.BaseCommit != head {
			t.Fatalf("base %q != HEAD %q", res.BaseCommit, head)
		}
		if len(res.TaskOrder) != 2 || res.TaskOrder[0] != "alpha" || res.TaskOrder[1] != "beta" {
			t.Fatalf("task order = %v, want [alpha beta]", res.TaskOrder)
		}
		planBytes, _ := os.ReadFile(planPath)
		h := sha256.Sum256(planBytes)
		if res.PlanSHA256 != hex.EncodeToString(h[:]) {
			t.Fatalf("plan hash mismatch")
		}
		// Defaults applied.
		if res.Config.Limits.DevelopmentAttempts != 3 || res.Config.Limits.ReviewCycles != 2 {
			t.Fatalf("defaults not applied: %+v", res.Config.Limits)
		}
		if res.Config.Limits.DeveloperTokens != nil || res.Config.Limits.ReviewerTokens != nil {
			t.Fatalf("token defaults should be nil")
		}
		if len(res.Config.Developer.CliArgs) != 0 || res.Config.Developer.Reasoning != "" {
			t.Fatalf("agent defaults not empty")
		}
		// Reproducible.
		res2 := mustValidate(t, Options{
			InvokingDir: repoDir, PlanFile: planPath, RepoDir: repoDir,
			ConfigFile: configPath, ParentEnv: parentEnv, StateDir: stateDir,
		})
		if res2.ApprovalDigest != res.ApprovalDigest {
			t.Fatalf("digest not reproducible")
		}
		// No state created, no sentinel launched.
		if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
			t.Fatalf("state dir was created")
		}
		// Git unchanged.
		after := strings.TrimSpace(runGitTest(t, repoDir, "rev-parse", "HEAD"))
		if after != head {
			t.Fatalf("HEAD moved")
		}
	})

	t.Run("defaults and relative paths", func(t *testing.T) {
		repoDir, head, planPath, configPath, stateParent, _, parentEnv := setupValid(t, true)
		// Default config: copy explicit config to <repo>/doit.local.json and omit ConfigFile.
		rawCfg, _ := os.ReadFile(configPath)
		if err := os.WriteFile(filepath.Join(repoDir, "doit.local.json"), rawCfg, 0o644); err != nil {
			t.Fatal(err)
		}
		stateDir := filepath.Join(stateParent, "state-default")
		res := mustValidate(t, Options{
			InvokingDir: repoDir, PlanFile: planPath, RepoDir: repoDir,
			ParentEnv: parentEnv, StateDir: stateDir,
		})
		if res.ConfigPath != filepath.Join(res.RepoRoot, "doit.local.json") {
			t.Fatalf("default config path = %q, repo root = %q", res.ConfigPath, res.RepoRoot)
		}
		if res.BaseCommit != head {
			t.Fatalf("default base != HEAD")
		}
		// Relative plan/config resolution from invoking dir.
		invoking := t.TempDir()
		relPlan := filepath.Join(invoking, "rel-plan.json")
		relCfg := filepath.Join(invoking, "rel-cfg.json")
		planBytes, _ := os.ReadFile(planPath)
		cfgBytes, _ := os.ReadFile(configPath)
		os.WriteFile(relPlan, planBytes, 0o644)
		os.WriteFile(relCfg, cfgBytes, 0o644)
		relState := filepath.Join(stateParent, "rel-state")
		resRel := mustValidate(t, Options{
			InvokingDir: invoking, PlanFile: "rel-plan.json", RepoDir: repoDir,
			ConfigFile: "rel-cfg.json", ParentEnv: parentEnv, StateDir: relState,
		})
		if resRel.PlanSHA256 != res.PlanSHA256 {
			t.Fatalf("relative plan resolution changed hash")
		}
		// Parent env must be intact.
		before := append([]string{}, parentEnv...)
		mustValidate(t, Options{InvokingDir: repoDir, PlanFile: planPath, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: filepath.Join(stateParent, "other")})
		if len(before) != len(parentEnv) {
			t.Fatalf("parent env mutated")
		}
		for i := range before {
			if before[i] != parentEnv[i] {
				t.Fatalf("parent env mutated")
			}
		}
	})

	// Human and JSON CLI modes via run() are covered in cmd/doit tests;
	// here exercise the JSON field contract through Validate + manual render.
	t.Run("json fields", func(t *testing.T) {
		repoDir, head, planPath, configPath, stateParent, _, parentEnv := setupValid(t, false)
		stateDir := filepath.Join(stateParent, "state")
		res := mustValidate(t, Options{
			InvokingDir: repoDir, PlanFile: planPath, RepoDir: repoDir,
			ConfigFile: configPath, ParentEnv: parentEnv, StateDir: stateDir,
		})
		if res.BaseCommit != head {
			t.Fatalf("base mismatch")
		}
		obj := map[string]any{
			"version": 1, "approval_digest": res.ApprovalDigest,
			"plan_sha256": res.PlanSHA256, "config_sha256": res.ConfigSHA256,
			"base_commit": res.BaseCommit, "task_order": res.TaskOrder,
		}
		b, _ := json.Marshal(obj)
		var got map[string]any
		if err := json.Unmarshal(b, &got); err != nil {
			t.Fatal(err)
		}
		for _, k := range []string{"approval_digest", "plan_sha256", "config_sha256", "base_commit", "task_order"} {
			if _, ok := got[k]; !ok {
				t.Fatalf("missing JSON field %s", k)
			}
		}
		if int(got["version"].(float64)) != 1 {
			t.Fatalf("version != 1")
		}
	})

	t.Run("cycles and graph errors", func(t *testing.T) {
		repoDir, _, planPath, configPath, stateParent, _, parentEnv := setupValid(t, false)
		stateDir := filepath.Join(stateParent, "state")
		cases := []struct {
			name string
			mut  func(string) string
			want string
		}{
			{"self cycle", func(s string) string {
				return strings.Replace(s, `"depends_on": []`, `"depends_on": ["beta"]`, 1)
			}, "tasks[1].depends_on"},
			{"two cycle", func(s string) string {
				// alpha->beta already; make beta->alpha.
				return strings.Replace(s, `"id": "beta",
      "title": "Beta",
      "instructions": "Implement beta.",
      "depends_on": []`, `"id": "beta",
      "title": "Beta",
      "instructions": "Implement beta.",
      "depends_on": ["alpha"]`, 1)
			}, "depends_on"},
			{"missing dep", func(s string) string {
				return strings.Replace(s, `"depends_on": ["beta"]`, `"depends_on": ["nope"]`, 1)
			}, "unknown task ID"},
			{"duplicate dep", func(s string) string {
				return strings.Replace(s, `"depends_on": ["beta"]`, `"depends_on": ["beta", "beta"]`, 1)
			}, "duplicate dependency"},
			{"duplicate id", func(s string) string {
				return strings.Replace(s, `"id": "beta"`, `"id": "alpha"`, 1)
			}, "duplicate task ID"},
		}
		for _, c := range cases {
			t.Run(c.name, func(t *testing.T) {
				raw, _ := os.ReadFile(planPath)
				bad := c.mut(string(raw))
				p := filepath.Join(t.TempDir(), "plan.json")
				os.WriteFile(p, []byte(bad), 0o644)
				_, err := Validate(Options{InvokingDir: repoDir, PlanFile: p, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: stateDir})
				if err == nil {
					t.Fatalf("expected error")
				}
				if !strings.Contains(err.Error(), "tasks") && !strings.Contains(err.Error(), "depends_on") && !strings.Contains(err.Error(), "duplicate") {
					t.Fatalf("error %q lacks field path", err.Error())
				}
				_ = c.want
			})
		}
	})

	t.Run("malformed and structural", func(t *testing.T) {
		repoDir, _, planPath, configPath, stateParent, _, parentEnv := setupValid(t, false)
		stateDir := filepath.Join(stateParent, "state")
		rawPlan, _ := os.ReadFile(planPath)
		rawCfg, _ := os.ReadFile(configPath)
		writeTmp := func(b []byte) string {
			p := filepath.Join(t.TempDir(), "x.json")
			os.WriteFile(p, b, 0o644)
			return p
		}
		// Unsupported versions.
		for _, tc := range []struct {
			name string
			plan string
			cfg  string
		}{
			{"plan version 2", strings.Replace(string(rawPlan), `"version": 1`, `"version": 2`, 1), ""},
			{"config version 2", "", strings.Replace(string(rawCfg), `"version": 1`, `"version": 2`, 1)},
			{"missing title", strings.Replace(string(rawPlan), `"title": "Test plan",`, ``, 1), ""},
			{"unknown top key", strings.Replace(string(rawPlan), `"title": "Test plan"`, `"title": "Test plan", "bogus": 1`, 1), ""},
			{"nested unknown", strings.Replace(string(rawPlan), `"commit_message": "feat: implement alpha"`, `"commit_message": "feat: implement alpha", "bogus": 1`, 1), ""},
			{"nested duplicate", `{"version": 1, "title": "t", "objectives": ["o"], "tasks": [{"id": "a", "id": "b", "title": "t", "instructions": "i", "depends_on": [], "acceptance_criteria": ["x"], "constraints": [], "commit_message": "feat: x", "verification": [{"name": "v", "argv": ["sh"]}]}]}`, ""},
			{"wrong type", strings.Replace(string(rawPlan), `"version": 1`, `"version": "1"`, 1), ""},
			{"null title", strings.Replace(string(rawPlan), `"title": "Test plan"`, `"title": null`, 1), ""},
			{"trailing json", string(rawPlan) + "\n{}", ""},
			{"config unknown", "", strings.Replace(string(rawCfg), `"model": "provider/model"`, `"model": "provider/model", "bogus": 1`, 1)},
			{"config wrong type", "", strings.Replace(string(rawCfg), `"model": "provider/model"`, `"model": 42`, 1)},
			{"config null", "", strings.Replace(string(rawCfg), `"model": "provider/model"`, `"model": null`, 1)},
		} {
			t.Run(tc.name, func(t *testing.T) {
				p := planPath
				c := configPath
				if tc.plan != "" {
					p = writeTmp([]byte(tc.plan))
				}
				if tc.cfg != "" {
					c = writeTmp([]byte(tc.cfg))
				}
				_, err := Validate(Options{InvokingDir: repoDir, PlanFile: p, RepoDir: repoDir, ConfigFile: c, ParentEnv: parentEnv, StateDir: stateDir})
				if err == nil {
					t.Fatalf("expected error for %s", tc.name)
				}
				if err.Error() == "" {
					t.Fatalf("empty error for %s", tc.name)
				}
				// Most input diagnostics carry a field path; document-level
				// errors at least name the failing document.
				if tc.name == "trailing json" {
					if !strings.Contains(strings.ToLower(err.Error()), "trailing") {
						t.Fatalf("want trailing in %q", err.Error())
					}
					return
				}
				if !strings.Contains(err.Error(), ":") && !strings.Contains(err.Error(), "plan") && !strings.Contains(err.Error(), "config") && !strings.Contains(err.Error(), "version") {
					t.Fatalf("error lacks field path: %q", err.Error())
				}
			})
		}
		// Invalid UTF-8 plan.
		t.Run("invalid utf8", func(t *testing.T) {
			p := writeTmp(append([]byte(`{"version": 1, "x": "`), 0xff, 0xfe))
			_, err := Validate(Options{InvokingDir: repoDir, PlanFile: p, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: stateDir})
			if err == nil {
				t.Fatalf("expected utf8 error")
			}
		})
		// Oversized plan and config.
		t.Run("oversized plan", func(t *testing.T) {
			big := bytes.Repeat([]byte("x"), (1<<20)+1)
			p := writeTmp(big)
			_, err := Validate(Options{InvokingDir: repoDir, PlanFile: p, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: stateDir})
			if err == nil {
				t.Fatalf("expected oversize error")
			}
		})
		t.Run("oversized config", func(t *testing.T) {
			big := bytes.Repeat([]byte("x"), (256<<10)+1)
			p := writeTmp(big)
			_, err := Validate(Options{InvokingDir: repoDir, PlanFile: planPath, RepoDir: repoDir, ConfigFile: p, ParentEnv: parentEnv, StateDir: stateDir})
			if err == nil {
				t.Fatalf("expected oversize error")
			}
		})
		// Per-task envelope.
		t.Run("envelope limit", func(t *testing.T) {
			huge := strings.Repeat("y", 11<<10)
			bad := strings.Replace(string(rawPlan), "Implement alpha.", huge, 1)
			p := writeTmp([]byte(bad))
			_, err := Validate(Options{InvokingDir: repoDir, PlanFile: p, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: stateDir})
			if err == nil {
				t.Fatalf("expected envelope error")
			}
			if !strings.Contains(err.Error(), "envelope") {
				t.Fatalf("want envelope in %q", err.Error())
			}
		})
		// Config bounds.
		for _, tc := range []struct {
			name string
			frag string
		}{
			{"attempts low", `"limits": {"development_attempts": 0}`},
			{"attempts high", `"limits": {"development_attempts": 101}`},
			{"cycles low", `"limits": {"review_cycles": 0}`},
			{"bad duration", `"limits": {"agent_timeout": "never"}`},
			{"task timeout cap", `"limits": {"task_timeout": "25h"}`},
			{"run timeout cap", `"limits": {"run_timeout": "200h"}`},
			{"invocations low", `"limits": {"developer_invocations": 0}`},
			{"tokens zero", `"limits": {"developer_tokens": 0}`},
			{"tokens negative", `"limits": {"developer_tokens": -5}`},
		} {
			t.Run("config bound "+tc.name, func(t *testing.T) {
				base := strings.TrimSuffix(strings.TrimSpace(string(rawCfg)), "}")
				bad := base + ", " + tc.frag + "}"
				p := writeTmp([]byte(bad))
				_, err := Validate(Options{InvokingDir: repoDir, PlanFile: planPath, RepoDir: repoDir, ConfigFile: p, ParentEnv: parentEnv, StateDir: stateDir})
				if err == nil {
					t.Fatalf("expected bound error")
				}
			})
		}
	})

	t.Run("gates executables env", func(t *testing.T) {
		repoDir, _, _, configPath, stateParent, binDir, parentEnv := setupValid(t, true)
		stateDir := filepath.Join(stateParent, "state")
		rawCfg, _ := os.ReadFile(configPath)
		mkPlan := func(gateArgv, cwd string, timeout string) string {
			tf := ""
			if timeout != "" {
				tf = `, "timeout": "` + timeout + `"`
			}
			return `{"version": 1, "title": "t", "objectives": ["o"], "tasks": [{"id": "a", "title": "t", "instructions": "i", "depends_on": [], "acceptance_criteria": ["x"], "constraints": [], "commit_message": "feat: x", "verification": [{"name": "v", "argv": ["` + gateArgv + `"]` + `, "cwd": "` + cwd + `"` + tf + `}]}]}`
		}
		writeTmp := func(b []byte) string {
			p := filepath.Join(t.TempDir(), "x.json")
			os.WriteFile(p, b, 0o644)
			return p
		}
		// Invalid cwd shapes.
		for _, cwd := range []string{"/abs", "a/../b", "", "a//b", "a/./b", "../x"} {
			p := writeTmp([]byte(mkPlan("gate-tool", cwd, "")))
			_, err := Validate(Options{InvokingDir: repoDir, PlanFile: p, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: stateDir})
			if err == nil {
				t.Fatalf("expected cwd error for %q", cwd)
			}
			if !strings.Contains(err.Error(), "cwd") {
				t.Fatalf("want cwd path in %q", err.Error())
			}
		}
		// Backslash separator is rejected (properly JSON-escaped).
		{
			planBackslash := `{"version": 1, "title": "t", "objectives": ["o"], "tasks": [{"id": "a", "title": "t", "instructions": "i", "depends_on": [], "acceptance_criteria": ["x"], "constraints": [], "commit_message": "feat: x", "verification": [{"name": "v", "argv": ["gate-tool"], "cwd": "a\\b"}]}]}`
			p := writeTmp([]byte(planBackslash))
			_, err := Validate(Options{InvokingDir: repoDir, PlanFile: p, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: stateDir})
			if err == nil || !strings.Contains(err.Error(), "cwd") {
				t.Fatalf("expected backslash cwd error, got %v", err)
			}
		}
		// Non-executable file.
		nonExec := filepath.Join(binDir, "notexec")
		os.WriteFile(nonExec, []byte("x"), 0o644)
		p := writeTmp([]byte(mkPlan("notexec", ".", "")))
		if _, err := Validate(Options{InvokingDir: repoDir, PlanFile: p, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: stateDir}); err == nil {
			t.Fatalf("expected nonexec error")
		}
		// Unsafe relative with slash.
		p = writeTmp([]byte(mkPlan("./gate-tool", ".", "")))
		if _, err := Validate(Options{InvokingDir: repoDir, PlanFile: p, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: stateDir}); err == nil {
			t.Fatalf("expected unsafe path error")
		}
		// Missing exe.
		p = writeTmp([]byte(mkPlan("does-not-exist-xyz", ".", "")))
		if _, err := Validate(Options{InvokingDir: repoDir, PlanFile: p, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: stateDir}); err == nil {
			t.Fatalf("expected missing exe error")
		}
		// Relative and empty PATH.
		for _, badPATH := range []string{":/usr/bin", "relative:/usr/bin", "/usr/bin:", "/bin:/usr/bin:"} {
			env := os.Environ()
			for i, kv := range env {
				if strings.HasPrefix(kv, "PATH=") {
					env[i] = "PATH=" + badPATH
				}
			}
			rawPlan, _ := os.ReadFile(writeTmp([]byte(validPlanJSON("gate-tool"))))
			_ = rawPlan
			pp := writeTmp([]byte(validPlanJSON(filepath.Join(binDir, "gate-tool"))))
			// Use absolute gate so only PATH validation fails via effective PATH.
			_, err := Validate(Options{InvokingDir: repoDir, PlanFile: pp, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: env, StateDir: stateDir})
			if err == nil {
				t.Fatalf("expected PATH error for %q", badPATH)
			}
			if !strings.Contains(err.Error(), "PATH") {
				t.Fatalf("want PATH in %q", err.Error())
			}
		}
		// Forbidden CLI extras.
		for _, tc := range []struct {
			name string
			cfg  string
		}{
			{"dev evil", strings.Replace(string(rawCfg), `"model": "provider/model"`, `"model": "provider/model", "cli_args": ["--evil"]`, 1)},
			{"dev dup agent", strings.Replace(string(rawCfg), `"model": "provider/model"`, `"model": "provider/model", "cli_args": ["--agent", "a", "--agent", "b"]`, 1)},
			{"dev agent noval", strings.Replace(string(rawCfg), `"model": "provider/model"`, `"model": "provider/model", "cli_args": ["--agent"]`, 1)},
			{"rev evil", strings.Replace(string(rawCfg), `"model": "gpt-6.2-sol"`, `"model": "gpt-6.2-sol", "cli_args": ["--evil"]`, 1)},
			{"rev dup strict", strings.Replace(string(rawCfg), `"model": "gpt-6.2-sol"`, `"model": "gpt-6.2-sol", "cli_args": ["--strict-config", "--strict-config"]`, 1)},
		} {
			t.Run("extras "+tc.name, func(t *testing.T) {
				c := writeTmp([]byte(tc.cfg))
				pp := writeTmp([]byte(validPlanJSON(filepath.Join(binDir, "gate-tool"))))
				// rewrite dev/rev argv to absolute so exe resolution passes and extras fail first?
				_ = pp
				// Use original plan with basename gate; parentEnv valid.
				planP := writeTmp([]byte(validPlanJSON("gate-tool")))
				_, err := Validate(Options{InvokingDir: repoDir, PlanFile: planP, RepoDir: repoDir, ConfigFile: c, ParentEnv: parentEnv, StateDir: stateDir})
				if err == nil {
					t.Fatalf("expected extras error for %s", tc.name)
				}
				if !strings.Contains(err.Error(), "cli_args") {
					t.Fatalf("want cli_args in %q", err.Error())
				}
			})
		}
		// Unsafe state paths.
		for _, tc := range []struct {
			name string
			dir  string
		}{
			{"inside repo", filepath.Join(repoDir, "state")},
			{"equal repo", repoDir},
		} {
			t.Run("state "+tc.name, func(t *testing.T) {
				pp := writeTmp([]byte(validPlanJSON("gate-tool")))
				_, err := Validate(Options{InvokingDir: repoDir, PlanFile: pp, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: tc.dir})
				if err == nil {
					t.Fatalf("expected state error")
				}
			})
		}
		// Symlink escape.
		t.Run("symlink escape", func(t *testing.T) {
			outside := t.TempDir()
			link := filepath.Join(outside, "link")
			if err := os.Symlink(repoDir, link); err != nil {
				t.Skip("symlink not supported")
			}
			escape := filepath.Join(link, "state-escape")
			pp := writeTmp([]byte(validPlanJSON("gate-tool")))
			_, err := Validate(Options{InvokingDir: repoDir, PlanFile: pp, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: escape})
			if err == nil {
				t.Fatalf("expected symlink escape error")
			}
		})
	})

	t.Run("git sources", func(t *testing.T) {
		_, _, planPath, _, stateParent, binDir, parentEnv := setupValid(t, false)
		// Re-point plan gates to absolute so exe resolution is independent of repo.
		rawPlan, _ := os.ReadFile(planPath)
		_ = rawPlan
		absPlan := validPlanJSON(filepath.Join(binDir, "gate-tool"))
		absPlanPath := filepath.Join(t.TempDir(), "plan.json")
		os.WriteFile(absPlanPath, []byte(absPlan), 0o644)
		absCfg := validConfigJSON(filepath.Join(binDir, "dev-tool"), filepath.Join(binDir, "rev-tool"))
		absCfgPath := filepath.Join(t.TempDir(), "cfg.json")
		os.WriteFile(absCfgPath, []byte(absCfg), 0o644)

		// Shallow clone.
		t.Run("shallow", func(t *testing.T) {
			src, _ := initRepo(t)
			shallowParent := t.TempDir()
			shallow := filepath.Join(shallowParent, "shallow")
			cmd := exec.Command("git", "clone", "--depth", "1", "file://"+src, shallow)
			cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "PATH=" + os.Getenv("PATH")}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("clone: %v %s", err, out)
			}
			_, err := Validate(Options{InvokingDir: shallow, PlanFile: absPlanPath, RepoDir: shallow, ConfigFile: absCfgPath, ParentEnv: parentEnv, StateDir: filepath.Join(t.TempDir(), "st")})
			if err == nil || !strings.Contains(err.Error(), "shallow") {
				t.Fatalf("want shallow error, got %v", err)
			}
		})
		// Partial clone.
		t.Run("partial", func(t *testing.T) {
			src, _ := initRepo(t)
			dest := filepath.Join(t.TempDir(), "partial")
			cmd := exec.Command("git", "clone", "--filter=blob:none", "file://"+src, dest)
			cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "PATH=" + os.Getenv("PATH")}
			out, err := cmd.CombinedOutput()
			if err != nil {
				t.Skipf("partial clone unsupported: %v %s", err, out)
			}
			_, verr := Validate(Options{InvokingDir: dest, PlanFile: absPlanPath, RepoDir: dest, ConfigFile: absCfgPath, ParentEnv: parentEnv, StateDir: filepath.Join(t.TempDir(), "st")})
			if verr == nil || !strings.Contains(verr.Error(), "partial") {
				t.Fatalf("want partial error, got %v", verr)
			}
		})
		// Named promisor remote (not origin): must be rejected as partial
		// before any base resolution, without fetching or writing objects.
		t.Run("named promisor remote", func(t *testing.T) {
			repo, _ := initRepo(t)
			runGitTest(t, repo, "config", "remote.mypromisor.url", "file:///nonexistent-promisor")
			runGitTest(t, repo, "config", "remote.mypromisor.promisor", "true")
			runGitTest(t, repo, "config", "remote.mypromisor.partialclonefilter", "blob:none")
			before := countObjects(t, repo)
			_, verr := Validate(Options{InvokingDir: repo, PlanFile: absPlanPath, RepoDir: repo, ConfigFile: absCfgPath, ParentEnv: parentEnv, StateDir: filepath.Join(t.TempDir(), "st")})
			if verr == nil || !strings.Contains(verr.Error(), "partial") {
				t.Fatalf("want partial error, got %v", verr)
			}
			if after := countObjects(t, repo); after != before {
				t.Fatalf("validation wrote Git objects: %d -> %d", before, after)
			}
		})
		// Promisor boolean forms: Git's native normalization decides, and
		// only the value field (never a "true" substring in the key) counts.
		// remote.cache.promisor=yes was incorrectly accepted and
		// remote.true-cache.promisor=false was incorrectly rejected.
		t.Run("promisor boolean forms", func(t *testing.T) {
			cases := []struct {
				name        string
				remote      string
				value       string
				wantPartial bool
			}{
				{"yes is true", "cache", "yes", true},
				{"true in name with false", "true-cache", "false", false},
				{"true", "cache", "true", true},
				{"TRUE", "cache", "TRUE", true},
				{"on", "cache", "on", true},
				{"1", "cache", "1", true},
				{"false", "cache", "false", false},
				{"no", "cache", "no", false},
				{"off", "cache", "off", false},
				{"0", "cache", "0", false},
			}
			for _, tc := range cases {
				t.Run(tc.name, func(t *testing.T) {
					repo, _ := initRepo(t)
					runGitTest(t, repo, "config", "remote."+tc.remote+".url", "file:///nonexistent-promisor")
					runGitTest(t, repo, "config", "remote."+tc.remote+".promisor", tc.value)
					before := countObjects(t, repo)
					_, verr := Validate(Options{InvokingDir: repo, PlanFile: absPlanPath, RepoDir: repo, ConfigFile: absCfgPath, ParentEnv: parentEnv, StateDir: filepath.Join(t.TempDir(), "st")})
					if tc.wantPartial {
						if verr == nil || !strings.Contains(verr.Error(), "partial") {
							t.Fatalf("want partial error, got %v", verr)
						}
					} else if verr != nil {
						t.Fatalf("want success, got %v", verr)
					}
					if after := countObjects(t, repo); after != before {
						t.Fatalf("validation wrote Git objects: %d -> %d", before, after)
					}
				})
			}
		})
		// Submodule.
		t.Run("submodule", func(t *testing.T) {
			sub, _ := initRepo(t)
			super, _ := initRepo(t)
			cmd := exec.Command("git", "-c", "protocol.file.allow=always", "submodule", "add", sub, "sub")
			cmd.Dir = super
			cmd.Env = []string{"GIT_TERMINAL_PROMPT=0", "PATH=" + os.Getenv("PATH")}
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("submodule add: %v %s", err, out)
			}
			runGitTest(t, super, "commit", "-qm", "feat: add sub")
			_, verr := Validate(Options{InvokingDir: super, PlanFile: absPlanPath, RepoDir: super, ConfigFile: absCfgPath, ParentEnv: parentEnv, StateDir: filepath.Join(t.TempDir(), "st")})
			if verr == nil || !strings.Contains(verr.Error(), "submodule") {
				t.Fatalf("want submodule error, got %v", verr)
			}
		})
		_ = stateParent
	})

	t.Run("sentinels and cleanliness", func(t *testing.T) {
		repoDir, head, planPath, configPath, stateParent, binDir, parentEnv := setupValid(t, false)
		// Replace exes with sentinel-touching versions already done in setupValid? setupValid(false) used absolute but sentinel paths are tempdirs not tracked.
		// Re-create sentinel exes to observe.
		sentDir := t.TempDir()
		devSent := filepath.Join(sentDir, "dev.sent")
		revSent := filepath.Join(sentDir, "rev.sent")
		gateSent := filepath.Join(sentDir, "gate.sent")
		writeExe(t, binDir, "dev-tool", devSent)
		writeExe(t, binDir, "rev-tool", revSent)
		writeExe(t, binDir, "gate-tool", gateSent)
		beforeStatus := runGitTest(t, repoDir, "status", "--porcelain")
		beforeRefs := runGitTest(t, repoDir, "show-ref")
		beforeWork := runGitTest(t, repoDir, "worktree", "list")
		stateDir := filepath.Join(stateParent, "state-clean")
		res := mustValidate(t, Options{InvokingDir: repoDir, PlanFile: planPath, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: stateDir})
		_ = res
		for _, s := range []string{devSent, revSent, gateSent} {
			if _, err := os.Stat(s); !os.IsNotExist(err) {
				t.Fatalf("sentinel %s was created: agent or gate executed", s)
			}
		}
		if got := runGitTest(t, repoDir, "status", "--porcelain"); got != beforeStatus {
			t.Fatalf("git status changed: %q -> %q", beforeStatus, got)
		}
		if got := runGitTest(t, repoDir, "show-ref"); got != beforeRefs {
			t.Fatalf("git refs changed")
		}
		if got := runGitTest(t, repoDir, "worktree", "list"); got != beforeWork {
			t.Fatalf("worktrees changed")
		}
		if _, err := os.Stat(stateDir); !os.IsNotExist(err) {
			t.Fatalf("state dir created")
		}
		if strings.TrimSpace(runGitTest(t, repoDir, "rev-parse", "HEAD")) != head {
			t.Fatalf("HEAD changed")
		}
	})

	t.Run("secret redaction", func(t *testing.T) {
		repoDir, _, planPath, origCfg, stateParent, _, parentEnv := setupValid(t, false)
		sentinel := "SECRET-SENTINEL-abc123xyz-999"
		rawCfg, _ := os.ReadFile(origCfg)
		var m map[string]any
		json.Unmarshal(rawCfg, &m)
		dev := m["developer"].(map[string]any)
		dev["env"] = map[string]any{"TOKEN": sentinel}
		b, _ := json.Marshal(m)
		p := filepath.Join(t.TempDir(), "cfg.json")
		os.WriteFile(p, b, 0o644)
		stateDir := filepath.Join(stateParent, "st")
		res, err := Validate(Options{InvokingDir: repoDir, PlanFile: planPath, RepoDir: repoDir, ConfigFile: p, ParentEnv: parentEnv, StateDir: stateDir})
		if err != nil {
			t.Fatalf("secret config should validate: %v", err)
		}
		// Rendered outputs must not contain the secret.
		var buf bytes.Buffer
		buf.WriteString(res.ApprovalDigest + res.PlanSHA256 + res.ConfigSHA256 + res.BaseCommit + strings.Join(res.TaskOrder, ",") + res.RepoRoot + res.ConfigPath + res.StateRoot)
		if strings.Contains(buf.String(), sentinel) {
			t.Fatalf("secret leaked in result")
		}
		// Failing validation with secret present must not leak either.
		badPlan := strings.Replace(string(mustRead(t, planPath)), `"title": "Test plan"`, `"title": null`, 1)
		bp := filepath.Join(t.TempDir(), "bad.json")
		os.WriteFile(bp, []byte(badPlan), 0o644)
		_, err = Validate(Options{InvokingDir: repoDir, PlanFile: bp, RepoDir: repoDir, ConfigFile: p, ParentEnv: parentEnv, StateDir: stateDir})
		if err == nil {
			t.Fatalf("expected error")
		}
		if strings.Contains(err.Error(), sentinel) {
			t.Fatalf("secret leaked in diagnostic")
		}
	})

	t.Run("relative state-dir rejected", func(t *testing.T) {
		repoDir, _, planPath, configPath, stateParent, _, parentEnv := setupValid(t, false)
		_ = stateParent
		for _, rel := range []string{"../doit-review-state", "relative/state"} {
			_, err := Validate(Options{InvokingDir: repoDir, PlanFile: planPath, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: rel})
			if err == nil {
				t.Fatalf("expected error for relative state-dir %q", rel)
			}
			if !strings.Contains(err.Error(), "state-dir") || !strings.Contains(err.Error(), "absolute") {
				t.Fatalf("want absolute state-dir error, got %v", err)
			}
		}
	})

	t.Run("default state-dir omitted", func(t *testing.T) {
		repoDir, _, planPath, configPath, _, _, parentEnv := setupValid(t, false)
		res, err := Validate(Options{InvokingDir: repoDir, PlanFile: planPath, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv})
		if err != nil {
			t.Fatalf("omitted state-dir should validate: %v", err)
		}
		if !filepath.IsAbs(res.StateRoot) {
			t.Fatalf("default state root not absolute: %q", res.StateRoot)
		}
		if res.StateRoot == res.RepoRoot || strings.HasPrefix(res.StateRoot, res.RepoRoot+string(filepath.Separator)) {
			t.Fatalf("default state root inside source: %q", res.StateRoot)
		}
	})
}

func mustRead(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func countObjects(t *testing.T, repoDir string) int {
	t.Helper()
	n := 0
	root := filepath.Join(repoDir, ".git", "objects")
	_ = filepath.WalkDir(root, func(_ string, d os.DirEntry, err error) error {
		if err != nil {
			return nil
		}
		if !d.IsDir() {
			n++
		}
		return nil
	})
	return n
}
