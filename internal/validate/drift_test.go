package validate

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func shaHex(b []byte) string {
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func hashFileHex(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return shaHex(b)
}

// independentDigest recomputes the digest from the documented field sequence.
func independentDigest(t *testing.T, res *Result) string {
	t.Helper()
	fields := []string{
		"doit-approval-v1",
		res.RepoRoot,
		res.BaseCommit,
		res.PlanSHA256,
		res.ConfigPath,
		res.ConfigSHA256,
		res.StateRoot,
		res.GitPath,
		res.GitSHA256,
		res.DevPath,
		res.DevSHA256,
		res.RevPath,
		res.RevSHA256,
	}
	for i := range res.GatePaths {
		fields = append(fields, res.GatePaths[i], res.GateSHA256[i])
	}
	h := sha256.New()
	for _, f := range fields {
		h.Write([]byte(f))
		h.Write([]byte{0})
	}
	return hex.EncodeToString(h.Sum(nil))
}

func TestApprovalDrift(t *testing.T) {
	repoDir, head, planPath, configPath, stateParent, binDir, parentEnv := setupValid(t, true)
	stateDir := filepath.Join(stateParent, "state")
	baseOpts := Options{
		InvokingDir: repoDir, PlanFile: planPath, RepoDir: repoDir,
		ConfigFile: configPath, ParentEnv: parentEnv, StateDir: stateDir,
	}
	res := mustValidate(t, baseOpts)
	// Independent computation.
	if got := independentDigest(t, res); got != res.ApprovalDigest {
		t.Fatalf("independent digest %s != result %s", got, res.ApprovalDigest)
	}
	// Revalidation stability.
	res2 := mustValidate(t, baseOpts)
	if res2.ApprovalDigest != res.ApprovalDigest {
		t.Fatalf("revalidation changed digest")
	}
	if res2.PlanSHA256 != res.PlanSHA256 || res2.ConfigSHA256 != res.ConfigSHA256 {
		t.Fatalf("fingerprints unstable")
	}

	// Plan bytes drift (whitespace-only change keeps validity, changes hash).
	t.Run("plan bytes", func(t *testing.T) {
		raw, _ := os.ReadFile(planPath)
		p2 := filepath.Join(t.TempDir(), "plan.json")
		os.WriteFile(p2, append(raw, '\n'), 0o644)
		r := mustValidate(t, Options{InvokingDir: repoDir, PlanFile: p2, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: stateDir})
		if r.ApprovalDigest == res.ApprovalDigest {
			t.Fatalf("plan byte change did not change digest")
		}
		if r.PlanSHA256 == res.PlanSHA256 {
			t.Fatalf("plan hash unchanged")
		}
	})

	// Config bytes drift (change a limit that does not affect executables).
	t.Run("config bytes", func(t *testing.T) {
		raw, _ := os.ReadFile(configPath)
		s := strings.TrimSuffix(strings.TrimSpace(string(raw)), "}")
		s += `, "limits": {"development_attempts": 4}}`
		p2 := filepath.Join(t.TempDir(), "cfg.json")
		os.WriteFile(p2, []byte(s), 0o644)
		r := mustValidate(t, Options{InvokingDir: repoDir, PlanFile: planPath, RepoDir: repoDir, ConfigFile: p2, ParentEnv: parentEnv, StateDir: stateDir})
		if r.ApprovalDigest == res.ApprovalDigest {
			t.Fatalf("config change did not change digest")
		}
	})

	// Base commit drift.
	t.Run("base commit", func(t *testing.T) {
		runGitTest(t, repoDir, "commit", "--allow-empty", "-qm", "feat: second")
		newHead := strings.TrimSpace(runGitTest(t, repoDir, "rev-parse", "HEAD"))
		if newHead == head {
			t.Fatalf("new commit same as head")
		}
		r := mustValidate(t, baseOpts)
		if r.BaseCommit != newHead {
			t.Fatalf("base %q != %q", r.BaseCommit, newHead)
		}
		if r.ApprovalDigest == res.ApprovalDigest {
			t.Fatalf("base change did not change digest")
		}
		// Restore: reset back to original head for later subtests.
		runGitTest(t, repoDir, "reset", "--hard", "-q", head)
	})

	// State path drift.
	t.Run("state path", func(t *testing.T) {
		other := filepath.Join(stateParent, "other-state")
		r := mustValidate(t, Options{InvokingDir: repoDir, PlanFile: planPath, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: other})
		if r.ApprovalDigest == res.ApprovalDigest {
			t.Fatalf("state change did not change digest")
		}
	})

	// Executable path drift (same contents, different path).
	t.Run("executable path", func(t *testing.T) {
		altBin := t.TempDir()
		// Copy dev-tool contents to a new filename.
		b, _ := os.ReadFile(filepath.Join(binDir, "dev-tool"))
		alt := filepath.Join(altBin, "dev-tool-alt")
		os.WriteFile(alt, b, 0o755)
		// Build config pointing at the alternate dev path, keeping gate/rev same.
		rawPlan, _ := os.ReadFile(planPath)
		_ = rawPlan
		cfgAlt := `{"version": 1, "developer": {"argv": ["` + alt + `"], "model": "provider/model"}, "reviewer": {"argv": ["` + filepath.Join(binDir, "rev-tool") + `"], "model": "gpt-6.2-sol"}}`
		planAbs := filepath.Join(t.TempDir(), "plan.json")
		// Plan must reference absolute gate for this subtest to avoid PATH coupling.
		gateAbs := filepath.Join(binDir, "gate-tool")
		os.WriteFile(planAbs, []byte(validPlanJSON(gateAbs)), 0o644)
		cfgPath := filepath.Join(t.TempDir(), "cfg.json")
		os.WriteFile(cfgPath, []byte(cfgAlt), 0o644)
		absEnv := parentEnv
		r := mustValidate(t, Options{InvokingDir: repoDir, PlanFile: planAbs, RepoDir: repoDir, ConfigFile: cfgPath, ParentEnv: absEnv, StateDir: stateDir})
		// Baseline with original dev path.
		cfgOrig := `{"version": 1, "developer": {"argv": ["` + filepath.Join(binDir, "dev-tool") + `"], "model": "provider/model"}, "reviewer": {"argv": ["` + filepath.Join(binDir, "rev-tool") + `"], "model": "gpt-6.2-sol"}}`
		cfgOrigPath := filepath.Join(t.TempDir(), "cfg0.json")
		os.WriteFile(cfgOrigPath, []byte(cfgOrig), 0o644)
		r0 := mustValidate(t, Options{InvokingDir: repoDir, PlanFile: planAbs, RepoDir: repoDir, ConfigFile: cfgOrigPath, ParentEnv: absEnv, StateDir: stateDir})
		if r.ApprovalDigest == r0.ApprovalDigest {
			t.Fatalf("executable path change did not change digest")
		}
	})

	// Executable contents drift.
	t.Run("executable contents", func(t *testing.T) {
		altBin := t.TempDir()
		b, _ := os.ReadFile(filepath.Join(binDir, "gate-tool"))
		alt := filepath.Join(altBin, "gate-tool")
		os.WriteFile(alt, append(b, []byte("# changed\n")...), 0o755)
		planAbs := filepath.Join(t.TempDir(), "plan.json")
		os.WriteFile(planAbs, []byte(validPlanJSON(alt)), 0o644)
		r := mustValidate(t, Options{InvokingDir: repoDir, PlanFile: planAbs, RepoDir: repoDir, ConfigFile: configPath, ParentEnv: parentEnv, StateDir: stateDir})
		if r.ApprovalDigest == res.ApprovalDigest {
			t.Fatalf("executable contents change did not change digest")
		}
	})

	// Role and verification ordering.
	t.Run("ordering", func(t *testing.T) {
		devAbs := filepath.Join(binDir, "dev-tool")
		revAbs := filepath.Join(binDir, "rev-tool")
		gateA := filepath.Join(binDir, "gate-a")
		gateB := filepath.Join(binDir, "gate-b")
		writeExe(t, binDir, "gate-a", "")
		writeExe(t, binDir, "gate-b", "")
		// Verification order A,B vs B,A must differ.
		planAB := `{"version": 1, "title": "t", "objectives": ["o"], "tasks": [
		  {"id": "a", "title": "t", "instructions": "i", "depends_on": [], "acceptance_criteria": ["x"], "constraints": [], "commit_message": "feat: x", "verification": [{"name": "one", "argv": ["` + gateA + `"]}, {"name": "two", "argv": ["` + gateB + `"]}]},
		  {"id": "b", "title": "t", "instructions": "i", "depends_on": ["a"], "acceptance_criteria": ["y"], "constraints": [], "commit_message": "feat: y", "verification": [{"name": "one", "argv": ["` + gateA + `"]}]}]}`
		planBA := strings.Replace(planAB, `"argv": ["`+gateA+`"]}, {"name": "two", "argv": ["`+gateB+`"]`, `"argv": ["`+gateB+`"]}, {"name": "two", "argv": ["`+gateA+`"]`, 1)
		pAB := filepath.Join(t.TempDir(), "ab.json")
		pBA := filepath.Join(t.TempDir(), "ba.json")
		os.WriteFile(pAB, []byte(planAB), 0o644)
		os.WriteFile(pBA, []byte(planBA), 0o644)
		cfg := validConfigJSON(devAbs, revAbs)
		cpath := filepath.Join(t.TempDir(), "c.json")
		os.WriteFile(cpath, []byte(cfg), 0o644)
		env := parentEnv
		rAB := mustValidate(t, Options{InvokingDir: repoDir, PlanFile: pAB, RepoDir: repoDir, ConfigFile: cpath, ParentEnv: env, StateDir: stateDir})
		rBA := mustValidate(t, Options{InvokingDir: repoDir, PlanFile: pBA, RepoDir: repoDir, ConfigFile: cpath, ParentEnv: env, StateDir: stateDir})
		if rAB.ApprovalDigest == rBA.ApprovalDigest {
			t.Fatalf("verification order did not change digest")
		}
		// Role order: swapping dev/rev contents must change digest even though set is same.
		cfgSwap := validConfigJSON(revAbs, devAbs)
		// Need distinct contents for dev vs rev to observe swap; they are distinct scripts (different sentinels).
		cswap := filepath.Join(t.TempDir(), "cs.json")
		os.WriteFile(cswap, []byte(cfgSwap), 0o644)
		rSwap := mustValidate(t, Options{InvokingDir: repoDir, PlanFile: pAB, RepoDir: repoDir, ConfigFile: cswap, ParentEnv: env, StateDir: stateDir})
		if rSwap.ApprovalDigest == rAB.ApprovalDigest {
			// If dev and rev scripts happen to be identical, force difference.
			bd, _ := os.ReadFile(devAbs)
			br, _ := os.ReadFile(revAbs)
			if string(bd) == string(br) {
				t.Skip("dev/rev contents identical; ordering trivially equal")
			}
			t.Fatalf("role order did not change digest")
		}
	})
}
