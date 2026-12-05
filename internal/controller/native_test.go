package controller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/FraOre/doit/internal/codex"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
)

// These synthetic executables use the pinned protocol shapes documented in
// opencode/testdata/pinned-2.4.3-parser.txt and codex/testdata/pinned-0.172.0-protocol.txt.
const fakeOpenCode = `#!/bin/sh
set -eu
[ "$1" = --personal-profile ] && shift
[ "${CODEX_HOME:-}" = "" ] && [ "$XDG_DATA_HOME" = "$FAKE_DIR/dev-profile" ]
case "$*" in
  --version) echo "${FAKE_VERSION:-2.4.3}"; exit ;;
  'run --help')
    if [ "$FAKE_MODE" != capability ]; then echo '  --standalone'; fi
    printf '%s\n' '  --format choice    Output (choices: default, json)' '  --model string' '  --session string' '  --  End of options'
    exit ;;
  *'session list --help'*) printf '%s\n' '  --format choice    Output (choices: table, json)' '  --max-count integer'; exit ;;
  *'session list'*)
    if [ -f "$FAKE_DIR/session" ] && [ "$FAKE_MODE" != missing-session ]; then
      printf '[{"id":"%s","directory":"%s"}]\n' "$(cat "$FAKE_DIR/session")" "$(pwd -P)"
    else echo '[]'; fi
    exit ;;
esac
[ "$1" = run ]
printf '%s\n' developer >> "$FAKE_DIR/launches"
session=''; prompt=''
while [ "$#" -gt 0 ]; do
  case "$1" in
    --model) [ "$2" = provider/model#xhigh ]; shift ;;
    --session) session="$2"; shift ;;
    --) shift; prompt="$1"; break ;;
  esac
  shift
done
op=$(printf '%s\n' "$prompt" | sed -n '1s/.*operation \(op-[0-9]*\)).*/\1/p')
[ -n "$op" ]
if [ -z "$session" ]; then session="ses-$op"; fi
printf '%s\n' "$session" > "$FAKE_DIR/session"
printf '%s\n' "$prompt" > "$FAKE_DIR/prompt-$op"
if [ "$FAKE_MODE" = timeout ]; then sleep 10; fi
if [ "$FAKE_MODE" = incompatible ]; then printf '{bad\n'; exit; fi
printf '{"type":"step_start","timestamp":1,"sessionID":"%s","part":{"id":"prt_start","sessionID":"%s","messageID":"msg_1","type":"step-start"}}\n' "$session" "$session"
# Confirm the start and session are visible to another process before exit.
for attempt in $(seq 1 200); do
  if grep -q "\"session_id\":[[:space:]]*\"$session\"" "$FAKE_STATE"/runs/*/snapshot.json 2>/dev/null; then break; fi
  sleep 0.01
done
grep -q "\"session_id\":[[:space:]]*\"$session\"" "$FAKE_STATE"/runs/*/snapshot.json
printf '%s\n' "$session" >> "$FAKE_DIR/observed"
if [ -f alpha.txt ]; then
  printf 'second\n' > alpha.txt
else
  printf 'first\n' > alpha.txt
fi
printf '{"type":"text","timestamp":2,"sessionID":"%s","part":{"id":"prt_text","sessionID":"%s","messageID":"msg_1","type":"text","time":{"start":1,"end":2},"text":"{\\"version\\":1,\\"task_id\\":\\"alpha\\",\\"operation_id\\":\\"%s\\",\\"outcome\\":\\"ready\\",\\"summary\\":\\"updated alpha\\",\\"block_reason\\":\\"\\"}"}}\n' "$session" "$session" "$op"
`

const fakeCodex = `#!/bin/sh
set -eu
[ "$1" = --isolated-review ] && shift
[ "${XDG_DATA_HOME:-}" = "" ] && [ "$CODEX_HOME" = "$FAKE_DIR/review-profile" ]
case "$*" in
  --version)
    if [ "$FAKE_MODE" = probe-survivors ]; then
      for member in 1 2 3 4 5; do
        /bin/sh -c 'read -r release < "$1"' helper "$FAKE_DIR/release" </dev/null >/dev/null 2>&1 &
      done
    fi
    echo '0.172.0'; exit ;;
  *'exec --help')
    if [ "$FAKE_MODE" = probe-gate-drift ]; then
      [ -x "$FAKE_GATE_PATH" ]
      printf '\n# changed during native preflight\n' >> "$FAKE_GATE_PATH"
    fi
    printf '%s\n' ' --json --model --output-schema --output-last-message --config --strict-config resume'
    exit ;;
  *--help*) echo ' --no-daemon --config'; exit ;;
esac
[ "$1" = --no-daemon ] && [ "$2" = exec ]
printf '%s\n' reviewer >> "$FAKE_DIR/launches"
prompt=$(cat)
op=$(printf '%s\n' "$prompt" | sed -n '1s/.*operation \(op-[0-9]*\)).*/\1/p')
[ -n "$op" ]
printf '%s\n' "$prompt" > "$FAKE_DIR/prompt-$op"
requested=''; final=''; lead=0; effort=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --model) [ "$2" = gpt-6.2-sol ]; shift ;;
    resume) requested="$2"; shift ;;
    --output-last-message|-o) final="$2"; shift ;;
    'model_reasoning_effort="medium"') effort=1 ;;
    *workspace-write*) lead=1 ;;
  esac
  shift
done
[ "$effort" = 1 ]
session="${requested:-thr-$op}"
printf '{"type":"thread.started","thread_id":"%s"}\n' "$session"
if [ "$FAKE_MODE" = quota ]; then
  printf '%s\n' '{"type":"turn.failed","error":{"message":"UsageLimitReached"}}'
  exit 1
fi
printf '%s\n' '{"type":"turn.started"}' '{"type":"turn.completed","usage":{"input_tokens":5,"cached_input_tokens":0,"output_tokens":2}}'
if [ "$lead" = 1 ]; then
  printf 'second\n' > alpha.txt
  printf '{"version":1,"task_id":"alpha","operation_id":"%s","outcome":"ready","summary":"lead corrected","block_reason":""}\n' "$op" > "$final"
  exit
fi
candidate=$(git rev-parse HEAD)
printf '%s\n' "$prompt" | grep -q "$candidate"
printf '%s\n' "$prompt" | grep -q 'Mandatory verification passed. Gates passed: 1.'
printf '%s\n' "$prompt" | grep -q 'verify:check passed'
verdict=approved
findings='[]'
handoff='{"defects":"","affected_files":"","recommended_fixes":"","preservation_constraints":"","acceptance_criteria":"","regression_tests":""}'
if [ "$FAKE_MODE" = dirty-review ]; then printf 'mutated\n' > alpha.txt; fi
if [ "$FAKE_MODE" != approved ] && [ "$(git show HEAD:alpha.txt)" = first ]; then
  verdict=changes_requested
  findings='[{"id":"fix","severity":"blocking","criterion":2,"evidence":"first is incorrect","action":"write second"}]'
  handoff='{"defects":"first is incorrect","affected_files":"alpha.txt","recommended_fixes":"write second","preservation_constraints":"preserve base.txt","acceptance_criteria":"alpha contains second","regression_tests":"check alpha"}'
fi
if [ "$FAKE_MODE" = stale-candidate ]; then candidate=deadbeefdeadbeefdeadbeefdeadbeefdeadbeef; fi
if [ "$FAKE_MODE" = malformed-verdict ]; then
  printf '{"version":1}\n' > "$final"
  exit
fi
block_reason=''
if [ "$FAKE_MODE" = sol-handoff-interrupt ] && [ "$verdict" = changes_requested ]; then
  block_reason='The blocking correction must be completed before approval.'
fi
printf '{"version":1,"task_id":"alpha","operation_id":"%s","candidate_commit":"%s","verdict":"%s","summary":"checked alpha","block_reason":"%s","findings":%s,"decisions":[],"correction_handoff":%s}\n' "$op" "$candidate" "$verdict" "$block_reason" "$findings" "$handoff" > "$final"
if [ "$FAKE_MODE" = sol-handoff-interrupt ] && [ "$verdict" = changes_requested ]; then
  DOIT_TEST_PAUSE_HELPER=1 DOIT_TEST_STATE_ROOT="$FAKE_STATE" "$DOIT_TEST_BINARY" -test.run='^TestNativePauseRequestHelper$' >/dev/null 2>&1
fi
`

func nativeFixture(t *testing.T, mode, version, settings string) (singleFixture, *validate.Result, string) {
	t.Helper()
	gate := "#!/bin/sh\ntest -f alpha.txt"
	if mode == "gate-correction" {
		gate = "#!/bin/sh\ngrep -qx second alpha.txt"
	}
	if mode == "over-limit" {
		gate = "#!/bin/sh\nexit 1"
	}
	f := setupSingle(t, settings, []validate.Gate{{Name: "check", Argv: []string{"check"}}}, map[string]string{"check": gate})
	dir := t.TempDir()
	put := func(path, contents string) {
		t.Helper()
		if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	testWriteExe(t, f.binDir, "dev-tool", fakeOpenCode)
	testWriteExe(t, f.binDir, "rev-tool", fakeCodex)
	// The second criterion exercises the actual task-specific verdict bound.
	plan, err := os.ReadFile(f.planPath)
	if err != nil {
		t.Fatal(err)
	}
	put(f.planPath, strings.Replace(string(plan), `"alpha-ok: Works."`, `"alpha-ok: Works.","alpha-exact: Exact content."`, 1))
	cfg, err := os.ReadFile(f.configPath)
	if err != nil {
		t.Fatal(err)
	}
	var obj map[string]any
	if err := json.Unmarshal(cfg, &obj); err != nil {
		t.Fatal(err)
	}
	for role, roleCfg := range map[string]struct{ path, wrapper, reasoning, selector, profile string }{
		"developer": {f.devAbs, "--personal-profile", "xhigh", "XDG_DATA_HOME", "dev-profile"},
		"reviewer":  {f.revAbs, "--isolated-review", "medium", "CODEX_HOME", "review-profile"},
	} {
		c := obj[role].(map[string]any)
		c["argv"] = []string{roleCfg.path, roleCfg.wrapper}
		c["reasoning"] = roleCfg.reasoning
		if role == "reviewer" && mode == "invalid-profile" {
			c["reasoning"] = "invalid effort"
		}
		env := map[string]string{
			roleCfg.selector: filepath.Join(dir, roleCfg.profile),
			"FAKE_DIR":       dir, "FAKE_STATE": f.stateDir, "FAKE_MODE": mode, "FAKE_VERSION": version,
		}
		if role == "reviewer" && mode == "sol-handoff-interrupt" {
			env["DOIT_TEST_BINARY"], err = os.Executable()
			if err != nil {
				t.Fatal(err)
			}
		}
		if role == "reviewer" && mode == "probe-gate-drift" {
			env["FAKE_GATE_PATH"] = filepath.Join(f.binDir, "gate-check")
		}
		c["env"] = env
	}
	data, err := json.Marshal(obj)
	if err != nil {
		t.Fatal(err)
	}
	put(f.configPath, string(data))
	return f, validateSingle(t, f), dir
}

func TestNativePreflightPersistsCleanupDiagnostics(t *testing.T) {
	f, v, dir := nativeFixture(t, "probe-survivors", "", "")
	release := filepath.Join(dir, "release")
	if err := syscall.Mkfifo(release, 0o600); err != nil {
		t.Fatal(err)
	}
	control, err := os.OpenFile(release, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = control.WriteString("\n\n\n\n\n")
		_ = control.Close()
	})

	out, err := RunSingleTask(t.Context(), StartOptions{Validation: v, StateRoot: v.StateRoot, ParentEnv: f.parentEnv, Native: true})
	if err != nil {
		t.Fatal(err)
	}
	snap := mustLoadSnapshot(t, v.StateRoot, out.RunID)
	op := snap.CurrentOperation
	if out.RunStatus != state.RunPaused || !strings.HasPrefix(out.BlockReason, "process_uncertain: ") ||
		!snap.HasUnresolvedExecution() || op == nil || op.Kind != state.OpPreflight || op.Cleanup != state.CleanupUncertain {
		t.Fatalf("expected a durable preflight fence, got status %q, reason %q, operation %+v", out.RunStatus, out.BlockReason, op)
	}
	if snap.Reservations.DeveloperInvocations != 0 || snap.Reservations.ReviewerInvocations != 0 {
		t.Fatalf("preflight allowed a native turn reservation: %+v", snap.Reservations)
	}
	result, err := state.LoadResult(v.StateRoot, out.RunID, op.Seq)
	if err != nil {
		t.Fatal(err)
	}
	detail := result.CleanupDetail
	if result.Passed || result.Cleanup != state.CleanupUncertain || detail != op.CleanupDetail || len(detail) <= 300 || len(detail) > 1024 ||
		!strings.Contains(detail, "final group probe: present; group snapshot: ") ||
		strings.Count(detail, ` exe="sh"`) != 4 || !strings.HasSuffix(detail, "more members omitted") {
		t.Fatalf("expected matching bounded cleanup diagnostics in the operation and failed result, got %q and %q", op.CleanupDetail, detail)
	}
}

func TestNativeAdapterFlow(t *testing.T) {
	for _, tc := range []struct {
		name, mode, settings, version string
		developer, reviewer           int
		approved                      bool
	}{
		{name: "fresh correction and resumed review", version: "9.9.9", developer: 2, reviewer: 2, approved: true},
		{name: "developer reuse and fresh review", settings: `,"sessions":{"developer":"reuse","review":"fresh"}`, developer: 2, reviewer: 2, approved: true},
		{name: "lead takes over and review stays independent", settings: `,"limits":{"development_attempts":1}`, developer: 1, reviewer: 3, approved: true},
		{name: "failed gate carries approved command", mode: "gate-correction", developer: 2, reviewer: 1, approved: true},
		{name: "unverified explicit resume stops", mode: "missing-session", settings: `,"sessions":{"developer":"reuse"}`, developer: 1, reviewer: 1},
		{name: "dirty review cannot publish", mode: "dirty-review", developer: 1, reviewer: 1},
		{name: "capability missing before inference", mode: "capability"},
		{name: "transport incompatibility fences later paid work", mode: "incompatible", developer: 1},
		{name: "approval drift before inference", mode: "drift"},
		{name: "gate approval drift during preflight", mode: "probe-gate-drift"},
		{name: "invalid reviewer configuration before inference", mode: "invalid-profile"},
		{name: "actual timeout and exhausted limit", mode: "timeout", settings: `,"limits":{"agent_timeout":"350ms","developer_invocations":1}`, developer: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, v, dir := nativeFixture(t, tc.mode, tc.version, tc.settings)
			if tc.mode == "drift" {
				testWriteExe(t, f.binDir, "dev-tool", fakeOpenCode+"\n# changed after approval\n")
			}
			out, err := RunSingleTask(t.Context(), StartOptions{Validation: v, StateRoot: v.StateRoot, ParentEnv: f.parentEnv, Native: true})
			if err != nil {
				t.Fatal(err)
			}
			read := func(name string) string {
				t.Helper()
				b, err := os.ReadFile(filepath.Join(dir, name))
				if err != nil && !os.IsNotExist(err) {
					t.Fatal(err)
				}
				return string(b)
			}
			launches := read("launches")
			if strings.Count(launches, "developer\n") != tc.developer || strings.Count(launches, "reviewer\n") != tc.reviewer {
				t.Fatalf("paid launch trace %q, want developer=%d reviewer=%d, outcome=%+v", launches, tc.developer, tc.reviewer, out)
			}
			snap := mustLoadSnapshot(t, v.StateRoot, out.RunID)
			if snap.Reservations.DeveloperInvocations != tc.developer+boolCount(tc.mode == "missing-session") || snap.Reservations.ReviewerInvocations != tc.reviewer {
				t.Fatalf("unexpected durable reservations: %+v", snap.Reservations)
			}
			if tc.mode == "capability" || tc.mode == "drift" || tc.mode == "incompatible" || tc.mode == "invalid-profile" {
				if out.RunStatus != state.RunPaused || out.BlockReason == "" {
					t.Fatalf("expected durable hold, got %+v", out)
				}
			}
			if tc.mode == "probe-gate-drift" {
				if out.RunStatus != state.RunPaused || !strings.Contains(out.BlockReason, "gate 0 approval drift") ||
					out.NativeEvidence == nil || !out.NativeEvidence.CodexCaps.SupportsSchema {
					t.Fatalf("expected gate approval hold after successful probes: %+v", out)
				}
			}
			if tc.version != "" && (out.NativeEvidence.OpenCodeVersion != tc.version || out.NativeEvidence.OpenCodeWarning == "") {
				t.Fatalf("preflight version evidence: %+v", out.NativeEvidence)
			}
			if (out.TaskState == state.TaskApproved) != tc.approved {
				t.Fatalf("unexpected run outcome %+v", out)
			}
			if !tc.approved {
				if out.ApprovedTip != f.head {
					t.Fatalf("approved tip advanced to %s", out.ApprovedTip)
				}
				if tc.mode == "timeout" && (len(out.Invocations) != 1 || out.Invocations[0].Deadline > 350*time.Millisecond || out.Invocations[0].DurationMs >= 5000) {
					t.Fatalf("paid deadline not enforced: %+v", out)
				}
				return
			}
			if out.Candidate == f.head || out.ApprovedTip != out.Candidate || strings.TrimSpace(testGit(t, f.repoDir, "rev-parse", "HEAD")) != f.head {
				t.Fatalf("publication did not advance exactly the private approved tip: %+v", out)
			}
			observed := read("observed")
			var developer, review []InvocationRecord
			seenPaths := map[string]string{}
			for _, call := range out.Invocations {
				if call.Role == "" {
					continue
				}
				result, err := state.LoadResult(v.StateRoot, out.RunID, call.Seq)
				if err != nil || result.Native == nil || result.Native.AdapterVersion == "" || result.PID == 0 || !call.Started || copySessionMismatch(snap.Sessions, result.SessionID) {
					t.Fatalf("missing durable launch or session evidence: %+v, %v", result, err)
				}
				prompt := read("prompt-" + FormatOpID(call.Seq))
				seenPaths[call.Phase] = result.Native.Workspace
				if call.Role == state.RoleDeveloper {
					developer = append(developer, call)
					if !strings.Contains(observed, call.SessionID+"\n") || !strings.Contains(result.Native.StoreSelectors["XDG_DATA_HOME"], "dev-profile") {
						t.Fatalf("developer session/profile not observed: %+v", result)
					}
					if len(developer) > 1 {
						want := "Correction handoff"
						if tc.mode == "gate-correction" {
							want = "Gate failure:"
						}
						if !strings.Contains(prompt, want) {
							t.Fatalf("missing %q in correction prompt %s", want, prompt)
						}
						if tc.mode != "gate-correction" && !strings.Contains(prompt, "regression_tests: check alpha") {
							t.Fatalf("incomplete handoff: %s", prompt)
						}
					}
					continue
				}
				private := filepath.Join(state.RunDir(v.StateRoot, out.RunID), "codex-"+FormatOpID(call.Seq))
				fi, err := os.Stat(private)
				if err != nil || fi.Mode().Perm() != 0o700 {
					t.Fatalf("Codex private directory %s: %v %v", private, fi, err)
				}
				if strings.HasPrefix(private, result.Native.Workspace+string(filepath.Separator)) || result.Native.StoreSelectors["XDG_DATA_HOME"] != "" {
					t.Fatalf("review artifact or profile escaped role isolation: %+v", result)
				}
				review = append(review, call)
			}
			if seenPaths["review"] == seenPaths["develop"] || len(out.GateHistory) == 0 || !out.GateHistory[len(out.GateHistory)-1].Passed {
				t.Fatalf("review or gate isolation evidence missing: %+v", out)
			}
			switch tc.name {
			case "fresh correction and resumed review":
				if developer[1].ResumeID != "" || developer[1].SessionID == developer[0].SessionID || review[1].ResumeID != review[0].SessionID {
					t.Fatalf("default resume policy violated: %+v %+v", developer, review)
				}
				if !strings.Contains(read("prompt-"+FormatOpID(review[1].Seq)), "first is incorrect") {
					t.Fatal("review prompt lost prior findings")
				}
			case "developer reuse and fresh review":
				if developer[1].ResumeID != developer[0].SessionID || review[1].ResumeID != "" || review[1].SessionID == review[0].SessionID {
					t.Fatalf("configured resume policy violated: %+v %+v", developer, review)
				}
			case "lead takes over and review stays independent":
				if review[1].Phase != "develop:lead" || review[2].Phase != "review:independent" || review[2].ResumeID != "" || review[2].SessionID == review[1].SessionID || review[2].SessionID == review[0].SessionID {
					t.Fatalf("independent review evidence: %+v", review)
				}
			}
		})
	}
}

func boolCount(b bool) int {
	if b {
		return 1
	}
	return 0
}

func TestMVPFailureMatrix(t *testing.T) {
	t.Run("success approves exact integrated candidate", func(t *testing.T) {
		f, v, _ := nativeFixture(t, "approved", "2.4.3", "")
		out, err := RunSingleTask(t.Context(), StartOptions{Validation: v, StateRoot: v.StateRoot, ParentEnv: f.parentEnv, Native: true})
		if err != nil {
			t.Fatal(err)
		}
		if out.RunStatus != state.RunCompleted || out.TaskState != state.TaskApproved || out.ApprovedTip != out.Candidate || out.Candidate == f.head {
			t.Fatalf("unexpected success outcome: %+v", out)
		}
	})

	t.Run("malformed and stale verdicts cannot approve", func(t *testing.T) {
		for _, mode := range []string{"malformed-verdict", "stale-candidate"} {
			t.Run(mode, func(t *testing.T) {
				settings := ",\"limits\":{\"review_cycles\":2,\"reviewer_invocations\":2}"
				f, v, _ := nativeFixture(t, mode, "2.4.3", settings)
				out, err := RunSingleTask(t.Context(), StartOptions{Validation: v, StateRoot: v.StateRoot, ParentEnv: f.parentEnv, Native: true})
				if err != nil {
					t.Fatal(err)
				}
				if out.TaskState != state.TaskBlocked || out.ApprovedTip != f.head || out.Reservations.ReviewerInvocations != 2 {
					t.Fatalf("invalid review output crossed the approval boundary: %+v", out)
				}
			})
		}
	})

	t.Run("quota signal holds before another paid turn", func(t *testing.T) {
		f, v, _ := nativeFixture(t, "quota", "2.4.3", ",\"limits\":{\"developer_invocations\":1,\"reviewer_invocations\":1}")
		out, err := RunSingleTask(t.Context(), StartOptions{Validation: v, StateRoot: v.StateRoot, ParentEnv: f.parentEnv, Native: true})
		if err != nil {
			t.Fatal(err)
		}
		if out.RunStatus != state.RunPaused || out.Reservations.DeveloperInvocations != 1 || out.Reservations.ReviewerInvocations != 1 {
			t.Fatalf("quota did not hold the run at its reservation boundary: %+v", out)
		}
	})

	t.Run("input drift stops before paid launch", func(t *testing.T) {
		f, v, _ := nativeFixture(t, "drift", "2.4.3", "")
		testWriteExe(t, f.binDir, "dev-tool", fakeOpenCode+"\n# changed after approval\n")
		out, err := RunSingleTask(t.Context(), StartOptions{Validation: v, StateRoot: v.StateRoot, ParentEnv: f.parentEnv, Native: true})
		if err != nil {
			t.Fatal(err)
		}
		if out.RunStatus != state.RunPaused || len(out.Invocations) != 0 || out.Reservations.DeveloperInvocations != 0 || out.Reservations.ReviewerInvocations != 0 {
			t.Fatalf("approval drift allowed a paid turn: %+v", out)
		}
	})

	t.Run("blocked task does not stop independent sibling", func(t *testing.T) {
		f := setupSingle(t, "", []validate.Gate{{Name: "check", Argv: []string{"check"}}}, nil)
		gate := filepath.Join(f.binDir, "gate-check")
		plan := map[string]any{
			"version": 1, "title": "Blocked sibling matrix", "objectives": []string{"Keep independent tasks moving."},
			"tasks": []any{
				map[string]any{"id": "alpha", "title": "Blocked task", "instructions": "Stop on an owner-level impediment.", "depends_on": []string{}, "acceptance_criteria": []string{"blocked: Owner input is unavailable."}, "constraints": []string{}, "commit_message": "feat: attempt blocked task", "verification": []any{map[string]any{"name": "check", "argv": []string{gate}, "cwd": "."}}},
				map[string]any{"id": "beta", "title": "Independent task", "instructions": "Write beta.txt.", "depends_on": []string{}, "acceptance_criteria": []string{"beta: beta.txt exists."}, "constraints": []string{}, "commit_message": "feat: write beta task", "verification": []any{map[string]any{"name": "check", "argv": []string{gate}, "cwd": "."}}},
			},
		}
		raw, err := json.Marshal(plan)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(f.planPath, raw, 0o600); err != nil {
			t.Fatal(err)
		}
		v := validateSingle(t, f)
		out, err := RunPlan(t.Context(), StartOptions{
			Validation: v, StateRoot: f.stateDir, ParentEnv: f.parentEnv,
			Developers: map[string]*FakeDeveloper{
				"alpha": {Steps: []DeveloperStep{{Outcome: "blocked", Summary: "waiting for owner input", BlockReason: "owner input is unavailable"}}},
				"beta":  {Steps: []DeveloperStep{{Action: writeFileAction("beta.txt", "ready\n"), Summary: "wrote beta.txt"}}},
			},
			Reviewers: map[string]*FakeReviewer{"alpha": {}, "beta": {Steps: []ReviewStep{{Verdict: "approved", Summary: "beta is ready"}}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		states := map[string]string{}
		for _, task := range out.Tasks {
			states[task.ID] = task.State
		}
		if states["alpha"] != state.TaskBlocked || states["beta"] != state.TaskApproved || out.ApprovedTip == f.head {
			t.Fatalf("blocked sibling stopped independent work: states=%v outcome=%+v", states, out)
		}
	})

	t.Run("hard invocation limit prevents another developer launch", func(t *testing.T) {
		f, v, _ := nativeFixture(t, "over-limit", "2.4.3", ",\"limits\":{\"developer_invocations\":1}")
		out, err := RunSingleTask(t.Context(), StartOptions{Validation: v, StateRoot: v.StateRoot, ParentEnv: f.parentEnv, Native: true})
		if err != nil {
			t.Fatal(err)
		}
		if out.TaskState != state.TaskBlocked || out.Reservations.DeveloperInvocations != 1 || out.Reservations.ReviewerInvocations != 0 {
			t.Fatalf("hard invocation limit was exceeded: %+v", out)
		}
	})

	t.Run("Sol correction handoff survives pause and resumes", func(t *testing.T) {
		f, v, dir := nativeFixture(t, "sol-handoff-interrupt", "2.4.3", "")
		first, err := RunPlan(t.Context(), StartOptions{Validation: v, StateRoot: v.StateRoot, ParentEnv: f.parentEnv, Native: true})
		if err != nil {
			t.Fatal(err)
		}
		if first.RunStatus != state.RunPaused || first.ApprovedTip != f.head || len(first.ReviewHistory) != 1 || first.ReviewHistory[0].Verdict != state.VerdictChangesRequested {
			t.Fatalf("pause did not preserve the accepted native handoff: %+v", first)
		}
		if first.Reservations.DeveloperInvocations != 1 || first.Reservations.ReviewerInvocations != 1 {
			t.Fatalf("pause allowed a correction launch before resume: %+v", first.Reservations)
		}
		resumed, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: v.StateRoot, RunID: first.RunID, ParentEnv: f.parentEnv, Native: true})
		if err != nil {
			t.Fatal(err)
		}
		if resumed.RunStatus != state.RunCompleted || len(resumed.Tasks) != 1 || resumed.Tasks[0].State != state.TaskApproved || resumed.ApprovedTip == f.head {
			t.Fatalf("resumed correction did not complete: %+v", resumed)
		}
		files, err := filepath.Glob(filepath.Join(dir, "prompt-*"))
		if err != nil {
			t.Fatal(err)
		}
		foundHandoff := false
		for _, path := range files {
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if strings.Contains(string(data), "regression_tests: check alpha") {
				foundHandoff = true
			}
		}
		if !foundHandoff {
			t.Fatal("resumed fresh developer prompt did not receive the persisted complete handoff")
		}
	})
}

func TestNativePauseRequestHelper(t *testing.T) {
	if os.Getenv("DOIT_TEST_PAUSE_HELPER") != "1" {
		return
	}
	root := os.Getenv("DOIT_TEST_STATE_ROOT")
	entries, err := os.ReadDir(filepath.Join(root, "runs"))
	if err != nil {
		t.Fatal(err)
	}
	runID := ""
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		snapshot, loadErr := state.Load(root, entry.Name())
		if loadErr == nil && snapshot.RunStatus == state.RunRunning {
			if runID != "" {
				t.Fatalf("expected one running fixture, found multiple")
			}
			runID = snapshot.RunID
		}
	}
	if runID == "" {
		t.Fatal("running fixture was not visible to pause helper")
	}
	if _, err := state.RequestPause(root, runID); err != nil {
		t.Fatal(err)
	}
}

func copySessionMismatch(sessions map[string]string, id string) bool {
	for _, value := range sessions {
		if id == value {
			return false
		}
	}
	return true
}

func TestNativeSessionObserverFailure(t *testing.T) {
	f := setupSingle(t, "", []validate.Gate{{Name: "check", Argv: []string{"check"}}}, nil)
	res := validateSingle(t, f)
	writer, err := state.CreateRunFromValidation(res.StateRoot, res)
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()

	snap := writer.Snapshot()
	snap.Revision++
	snap.CurrentOperation = state.PaidIntent(1, state.OpDevelop, "alpha", state.RoleDeveloper, 1000)
	snap.CurrentOperation.Native = &state.NativeSession{AdapterVersion: "2.4.3", Workspace: res.RepoRoot}
	snap.Reservations.DeveloperInvocations++
	snap.Reservations.DeveloperAttempts["alpha"]++
	if err := writer.Save(snap); err != nil {
		t.Fatal(err)
	}

	saves := 0
	writer.Hooks.Rename = func(from, to string) error {
		saves++
		if saves == 2 {
			return errors.New("injected session persistence failure")
		}
		return os.Rename(from, to)
	}
	var cancelled bool
	_, err = observeNative(t.Context(), writer, 1, devSessionKey("alpha"), true, "", func(ctx context.Context, start func(int), observe func(string) error) nativeTurn {
		start(123)
		callbackErr := observe("ses-native")
		cancelled = callbackErr != nil && ctx.Err() != nil
		return nativeTurn{started: true}
	})
	if err == nil || !strings.Contains(err.Error(), "injected session persistence failure") || !cancelled {
		t.Fatalf("session persistence failure did not cancel: err=%v cancelled=%t", err, cancelled)
	}
	snap = writer.Snapshot()
	if snap.CurrentOperation.SessionID != "" || snap.CurrentOperation.PID != 123 || !snap.HasUnresolvedExecution() {
		t.Fatalf("failed session write did not retain the fenced launch intent: %+v", snap.CurrentOperation)
	}
	if err := writer.CheckLaunchAllowed(); !errors.Is(err, state.ErrFenced) {
		t.Fatalf("later launches are not fenced: %v", err)
	}
}

func TestUsageBudgetVerifiedCodexResumeCursor(t *testing.T) {
	f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
	res := validateSingle(t, f)
	w, err := state.CreateRunFromValidation(f.stateDir, res)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	input, output := int64(100), int64(20)
	turn := nativeTurn{session: "thread-1", started: true, codexUsage: &codex.Usage{
		SessionID: "thread-1", Scope: codex.UsageScopeCumulativeDelta,
		InputTokens: &input, OutputTokens: &output,
	}, codexSnapshot: &codex.Usage{SessionID: "thread-1", Scope: codex.UsageScopeCumulativeSnapshot, InputTokens: &input, OutputTokens: &output}}
	result := state.Result{Seq: 1, TaskID: "alpha", Native: &state.NativeSession{}}
	record := InvocationRecord{Seq: 1, Role: state.RoleReviewer, Phase: "review", Model: "review-model", DurationMs: 1}
	snap := w.Snapshot()
	if err := recordNativeUsage(&snap, &result, &record, turn); err != nil {
		t.Fatal(err)
	}
	snap.Revision++
	if err := w.Save(snap); err != nil {
		t.Fatal(err)
	}
	baseline := verifiedCodexBaseline(w.Snapshot(), "thread-1")
	if baseline == nil || baseline.Scope != codex.UsageScopeCumulativeSnapshot || baseline.SessionID != "thread-1" || *baseline.InputTokens != input {
		t.Fatalf("verified baseline = %+v", baseline)
	}
	changed := w.Snapshot()
	cursor := changed.UsageBaselines["thread-1"]
	cursor.CursorVerified = false
	changed.UsageBaselines["thread-1"] = cursor
	if got := verifiedCodexBaseline(changed, "thread-1"); got != nil {
		t.Fatalf("unverified baseline was passed to Codex: %+v", got)
	}
	interrupted := nativeTurn{session: "thread-1", started: true, uncertain: true, cleanupDetail: "process was interrupted",
		codexUsage: &codex.Usage{SessionID: "thread-1", Scope: codex.UsageScopeCumulativeDelta, Incomplete: true}}
	result = state.Result{Seq: 2, TaskID: "alpha", Native: &state.NativeSession{ResumeID: "thread-1"}, Cleanup: state.CleanupUncertain, CleanupDetail: "process was interrupted"}
	record.Seq = 2
	snap = w.Snapshot()
	if err := recordNativeUsage(&snap, &result, &record, interrupted); err != nil {
		t.Fatal(err)
	}
	snap.Revision++
	if err := w.Save(snap); err != nil {
		t.Fatal(err)
	}
	if cursor := w.Snapshot().UsageBaselines["thread-1"]; !cursor.Unattributed {
		t.Fatalf("interrupted cursor was not tainted: %+v", cursor)
	}
	nextInput, nextOutput := int64(130), int64(30)
	resumed := nativeTurn{session: "thread-1", started: true, codexUsage: &codex.Usage{SessionID: "thread-1", Scope: codex.UsageScopeCumulativeDelta},
		codexSnapshot: &codex.Usage{SessionID: "thread-1", Scope: codex.UsageScopeCumulativeSnapshot, InputTokens: &nextInput, OutputTokens: &nextOutput}}
	result = state.Result{Seq: 3, TaskID: "alpha", Native: &state.NativeSession{ResumeID: "thread-1"}}
	record.Seq = 3
	snap = w.Snapshot()
	if err := recordNativeUsage(&snap, &result, &record, resumed); err != nil {
		t.Fatal(err)
	}
	if usage := snap.Usage[state.RoleReviewer]; usage.InputTokens != 130 || usage.OutputTokens != 30 || usage.Invocations != 3 {
		t.Fatalf("cumulative resume usage = %+v", usage)
	}
	if turn := snap.TurnEvidence[2]; turn.Input == nil || *turn.Input != 30 || !turn.Incomplete || !turn.Unattributed {
		t.Fatalf("resumed delta did not retain the interrupted gap: %+v", turn)
	}
}

func TestUsageBudgetReplaysDurableResultBeforeSnapshotOnce(t *testing.T) {
	f := setupSingle(t, `, "limits": {"review_cycles": 5, "reviewer_invocations": 20}`, []validate.Gate{{Name: "tests", Argv: []string{"gate"}, Cwd: "."}}, nil)
	res := validateSingle(t, f)
	w, err := state.CreateRunFromValidation(f.stateDir, res)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	input, output := int64(100), int64(20)
	snap := w.Snapshot()
	op := state.PaidReviewIntent(1, "alpha", 1000)
	snap.Reservations.ReviewerInvocations++
	snap.Reservations.ReviewCycles["alpha"]++
	snap.CurrentOperation = op
	snap.Revision++
	if err := w.Save(snap); err != nil {
		t.Fatal(err)
	}
	result := state.Result{Version: state.SnapshotVersion, Seq: 1, RunID: w.RunID(), Kind: state.OpReview, TaskID: "alpha",
		Phase: "review", Model: "review-model", DurationMs: 25, Cleanup: state.CleanupConfirmed, PID: 123, PGID: 123,
		UsageSession: "thread-replay", UsageScope: codex.UsageScopeCumulativeSnapshot, UsageFresh: true,
		UsageCounters: state.UsageCounters{Input: &input, Output: &output},
		UsageSnapshot: &state.UsageCursor{Session: "thread-replay", Role: state.RoleReviewer, Scope: codex.UsageScopeCumulativeSnapshot,
			Input: &input, Output: &output, UpdatedSeq: 1}}
	if err := w.StoreResult(result); err != nil {
		t.Fatal(err)
	}
	loaded, err := state.LoadResult(f.stateDir, w.RunID(), 1)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a crash after the immutable result artifact is durable but
	// before the snapshot ledger and result reference are saved.
	snap = w.Snapshot()
	if len(snap.Usage) != 0 || snap.ReferencesResult(1) {
		t.Fatalf("test setup already persisted result state: %+v", snap)
	}
	if err := recordRecoveredObservation(&snap, op, loaded); err != nil {
		t.Fatal(err)
	}
	if err := recordRecoveredObservation(&snap, op, loaded); err != nil {
		t.Fatal(err)
	}
	if usage := snap.Usage[state.RoleReviewer]; usage.InputTokens != 100 || usage.OutputTokens != 20 || usage.Invocations != 1 {
		t.Fatalf("replayed usage = %+v", usage)
	}
	if cursor := snap.UsageBaselines["thread-replay"]; !cursor.CursorVerified || cursor.UpdatedSeq != 1 {
		t.Fatalf("replayed cursor = %+v", cursor)
	}
}

func TestUsageBudgetRecoveryTaintsVerifiedCursorWithoutResult(t *testing.T) {
	snap := state.Snapshot{
		Usage: map[string]state.RoleUsage{state.RoleReviewer: {}},
		UsageBaselines: map[string]state.UsageCursor{"thread-gap": {
			Session: "thread-gap", ThreadSessionID: "thread-gap", CursorVerified: true,
			Role: state.RoleReviewer, Scope: codex.UsageScopeCumulativeSnapshot, UpdatedSeq: 1,
		}},
	}
	op := &state.Operation{Seq: 2, Paid: true, Role: state.RoleReviewer, TaskID: "alpha", Native: &state.NativeSession{ResumeID: "thread-gap"}, InFlightAllowanceMs: 1000}
	recordRecoveryDebit(&snap, []*state.Operation{op})
	cursor := snap.UsageBaselines["thread-gap"]
	if !cursor.Unattributed || cursor.InterruptionTask != "alpha" || cursor.InterruptionKind != "process" {
		t.Fatalf("recovery left the prior cursor clean: %+v", cursor)
	}
}
