package native

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FraOre/doit/internal/codex"
	"github.com/FraOre/doit/internal/opencode"
	"github.com/FraOre/doit/internal/process"
	"github.com/FraOre/doit/internal/validate"
)

// Pinned fixtures: recorded shapes from the accepted adapters. All native
// output below is synthetic and produced by fake executables; no paid
// inference runs in these tests. OpenCode shapes follow the pinned 2.4.3
// renderer (top-level {type, sessionID, part}) and Codex shapes follow the
// pinned 0.172.0 ThreadEvent ({thread.started, turn.started,
// turn.completed, item.*, error} with final-file output).

func testParentEnv(t *testing.T, binDir string) []string {
	t.Helper()
	orig := os.Getenv("PATH")
	var keep []string
	for _, p := range filepath.SplitList(orig) {
		if p != "" && filepath.IsAbs(p) {
			keep = append(keep, p)
		}
	}
	newPath := strings.Join(append([]string{binDir}, keep...), ":")
	env := os.Environ()
	found := false
	for i, kv := range env {
		if strings.HasPrefix(kv, "PATH=") {
			env[i] = "PATH=" + newPath
			found = true
		}
	}
	if !found {
		env = append(env, "PATH="+newPath)
	}
	return env
}

func writeOpenCodeFake(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	body := `#!/bin/sh
if [ -n "$FAKE_DUMP_ARGS" ]; then printf '%s\n' "$@" > "$FAKE_DUMP_ARGS"; fi
has_version=0; has_help=0; has_run=0; has_session=0; has_list=0
for a in "$@"; do
  case "$a" in
    --version) has_version=1 ;;
    --help) has_help=1 ;;
    run) has_run=1 ;;
    session) has_session=1 ;;
    list) has_list=1 ;;
  esac
done
if [ "$has_version" = 1 ]; then
  echo "${FAKE_VERSION:-2.4.3}"
  exit 0
fi
if [ "$has_help" = 1 ]; then
  if [ "$has_run" = 1 ]; then
    printf '%s\n' "${FAKE_RUN_HELP:-  --standalone
  --format choice    Output (choices: default, json)
  --model string
  --session string
  --  End of options}"
    exit 0
  fi
  if [ "$has_session" = 1 ]; then
    printf '%s\n' "${FAKE_SESSION_HELP:-  --format choice    Output (choices: table, json)
  --max-count integer}"
    exit 0
  fi
  echo "help"
  exit 0
fi
if [ "$has_session" = 1 ] && [ "$has_list" = 1 ]; then
  if [ -n "$FAKE_SESSIONS_JSON" ]; then printf '%s\n' "$FAKE_SESSIONS_JSON"; else echo "[]"; fi
  exit "${FAKE_LIST_EXIT:-0}"
fi
if [ "$has_run" = 1 ]; then
  if [ -n "$FAKE_PAID_MARKER" ]; then touch "$FAKE_PAID_MARKER"; fi
  SESS="${FAKE_SESSION:-ses-test-001}"
  MSG="${FAKE_MESSAGE:-msg_1}"
  esc_text() { printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g' | tr -d '\n'; }
  emit_start() { echo "{\"type\":\"step_start\",\"timestamp\":1,\"sessionID\":\"$1\",\"part\":{\"id\":\"prt_$2\",\"sessionID\":\"$1\",\"messageID\":\"$MSG\",\"type\":\"step-start\"}}"; }
  emit_text() { ET=$(esc_text "$1"); PID="${3:-prt_txt1}"; echo "{\"type\":\"text\",\"timestamp\":2,\"sessionID\":\"$2\",\"part\":{\"id\":\"$PID\",\"sessionID\":\"$2\",\"messageID\":\"$MSG\",\"type\":\"text\",\"text\":\"$ET\",\"time\":{\"start\":1,\"end\":2}}}"; }
  emit_finish() { echo "{\"type\":\"step_finish\",\"timestamp\":3,\"sessionID\":\"$1\",\"part\":{\"id\":\"prt_$2\",\"sessionID\":\"$1\",\"messageID\":\"$MSG\",\"type\":\"step-finish\",\"reason\":\"success\",\"tokens\":{\"input\":$3,\"output\":$4,\"reasoning\":$6,\"cache\":{\"read\":$5,\"write\":0}}}}"; }
  case "${FAKE_MODE:-ok}" in
    ok)
      emit_start "$SESS" "s1"
      emit_text "$FAKE_TEXT" "$SESS"
      emit_finish "$SESS" "s1" 10 5 1 1
      exit "${FAKE_RUN_EXIT:-0}"
      ;;
    conflicting)
      emit_start "ses-aaa" "s1"
      ET=$(esc_text "$FAKE_TEXT"); echo "{\"type\":\"text\",\"timestamp\":2,\"sessionID\":\"ses-bbb\",\"part\":{\"id\":\"prt_txt1\",\"sessionID\":\"ses-bbb\",\"messageID\":\"$MSG\",\"type\":\"text\",\"text\":\"$ET\",\"time\":{\"start\":1,\"end\":2}}}"
      exit 0
      ;;
    mismatched)
      emit_start "$SESS" "s1"
      emit_text "$FAKE_TEXT" "$SESS"
      emit_finish "$SESS" "s1" 10 5 0 0
      exit 0
      ;;
    malformed)
      echo '{"type": "text",'
      exit 0
      ;;
    permission)
      echo "{\"type\":\"step_start\",\"timestamp\":1,\"sessionID\":\"$SESS\",\"part\":{\"id\":\"prt_s1\",\"sessionID\":\"$SESS\",\"messageID\":\"$MSG\",\"type\":\"step-start\"}}"
      echo "{\"type\":\"error\",\"timestamp\":2,\"sessionID\":\"$SESS\",\"error\":{\"message\":\"permission denied: shell requires approval\",\"type\":\"permission_denied\"}}"
      exit 0
      ;;
    nonzero)
      emit_start "$SESS" "s1"
      exit 2
      ;;
    *)
      emit_start "$SESS" "s1"
      emit_text "$FAKE_TEXT" "$SESS"
      emit_finish "$SESS" "s1" 10 5 0 0
      exit 0
      ;;
  esac
fi
echo "fake: unknown invocation $*" >&2
exit 1
`
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func writeCodexFake(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	body := `#!/bin/sh
if [ -n "$FAKE_DUMP_ARGS" ]; then printf '%s\n' "$@" > "$FAKE_DUMP_ARGS"; fi
if [ -n "$FAKE_DUMP_STDIN" ]; then cat > "$FAKE_DUMP_STDIN"; else cat > /dev/null; fi
has_version=0; has_help=0; has_exec=0
for a in "$@"; do
  case "$a" in
    --version) has_version=1 ;;
    --help) has_help=1 ;;
    exec) has_exec=1 ;;
  esac
done
if [ "$has_version" = 1 ]; then
  echo "${FAKE_VERSION:-0.172.0}"
  exit 0
fi
if [ "$has_help" = 1 ]; then
  if [ "$has_exec" = 1 ]; then
    printf '%s\n' "${FAKE_EXEC_HELP:-  --json
  --model string
  --output-schema FILE
  --output-last-message FILE
  -o FILE
  -c key=value
  --config key=value
  --strict-config
  resume SESSION_ID
  - prompt from stdin with -}"
    exit 0
  fi
  printf '%s\n' "${FAKE_ROOT_HELP:-  --no-daemon
  -c key=value
  --strict-config}"
  exit 0
fi
if [ "$has_exec" = 1 ]; then
  if [ -n "$FAKE_PAID_MARKER" ]; then touch "$FAKE_PAID_MARKER"; fi
  FINAL=""; SCHEMA=""
  PREV=""
  for a in "$@"; do
    if [ "$PREV" = "--output-last-message" ] || [ "$PREV" = "-o" ]; then FINAL="$a"; fi
    if [ "$PREV" = "--output-schema" ]; then SCHEMA="$a"; fi
    PREV="$a"
  done
  SESS="${FAKE_SESSION:-thr-test-001}"
  INP="${FAKE_INPUT:-100}"
  CIN="${FAKE_CACHED_IN:-40}"
  CWR="${FAKE_CACHE_WRITE:-5}"
  OUTP="${FAKE_OUTPUT:-20}"
  REAS="${FAKE_REASONING:-3}"
  emit_thread() { echo "{\"type\":\"thread.started\",\"thread_id\":\"$1\"}"; }
  emit_turn_start() { echo '{"type":"turn.started"}'; }
  emit_turn_done() { echo "{\"type\":\"turn.completed\",\"usage\":{\"input_tokens\":$INP,\"cached_input_tokens\":$CIN,\"cache_write_input_tokens\":$CWR,\"output_tokens\":$OUTP,\"reasoning_output_tokens\":$REAS}}"; }
  emit_item() { echo '{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"working"}}'; }
  write_final() {
    if [ -n "$FINAL" ] && [ -n "$FAKE_FINAL" ] && [ "${FAKE_MODE:-ok}" != "no_final" ]; then
      case "${FAKE_MODE:-ok}" in
        nonzero) ;;
        *) printf '%s' "$FAKE_FINAL" > "$FINAL" ;;
      esac
    fi
  }
  case "${FAKE_MODE:-ok}" in
    ok)
      emit_thread "$SESS"; emit_turn_start; emit_item; emit_turn_done
      write_final; exit "${FAKE_RUN_EXIT:-0}" ;;
    mismatched)
      emit_thread "$SESS"; emit_turn_start; emit_item; emit_turn_done
      write_final; exit 0 ;;
    conflicting)
      emit_thread "thr-aaa"; echo "{\"type\":\"thread.started\",\"thread_id\":\"thr-bbb\"}"
      emit_turn_start; emit_turn_done; write_final; exit 0 ;;
    malformed)
      echo '{"type": "thread.started",'
      exit 0 ;;
    missing_thread)
      emit_turn_start; emit_item; emit_turn_done
      write_final; exit 0 ;;
    no_final)
      emit_thread "$SESS"; emit_turn_start; emit_item; emit_turn_done
      exit 0 ;;
    nonzero)
      emit_thread "$SESS"; emit_turn_start
      exit 2 ;;
    multi_completed)
      emit_thread "$SESS"; emit_turn_start; emit_turn_done; emit_turn_done
      write_final; exit 0 ;;
    *)
      emit_thread "$SESS"; emit_turn_start; emit_turn_done
      write_final; exit 0 ;;
  esac
fi
echo "fake: unknown invocation $*" >&2
exit 1
`
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func fileSHA(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func validOpenCodeEnvelope(taskID, opID, outcome string) string {
	reason := ""
	if outcome == "blocked" {
		reason = "owner impediment: waiting on external API"
	}
	m := map[string]any{
		"version": 1, "task_id": taskID, "operation_id": opID,
		"outcome": outcome, "summary": "did work", "block_reason": reason,
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func validReviewVerdict(taskID, opID, candidate, verdict string) string {
	var findings []map[string]any
	blockReason := ""
	handoff := map[string]string{
		"defects": "", "affected_files": "", "recommended_fixes": "",
		"preservation_constraints": "", "acceptance_criteria": "", "regression_tests": "",
	}
	switch verdict {
	case "approved":
		findings = []map[string]any{}
	case "changes_requested":
		findings = []map[string]any{{
			"id": "F1", "severity": "blocking", "criterion": 1,
			"evidence": "missing check", "action": "add check",
		}}
		handoff = map[string]string{
			"defects": "missing check", "affected_files": "a.txt",
			"recommended_fixes": "add check", "preservation_constraints": "keep API",
			"acceptance_criteria": "tests pass", "regression_tests": "go test ./...",
		}
	case "blocked":
		blockReason = "owner impediment: waiting on external API"
	}
	m := map[string]any{
		"version": 1, "task_id": taskID, "operation_id": opID,
		"candidate_commit": candidate, "verdict": verdict,
		"summary": "review summary", "block_reason": blockReason,
		"findings": findings, "decisions": []string{"ship"},
		"correction_handoff": handoff,
	}
	b, _ := json.Marshal(m)
	return string(b)
}

func baseOpenCodeConfig(entry string, env map[string]string) opencode.Config {
	if env == nil {
		env = map[string]string{}
	}
	return opencode.Config{
		EntryPath: entry, WrapperArgs: []string{"--profile", "work"},
		CliArgs: []string{}, Model: "provider/model", Reasoning: "",
		InheritEnv: []string{}, Env: env,
	}
}

func baseCodexConfig(entry string, env map[string]string) codex.Config {
	if env == nil {
		env = map[string]string{}
	}
	return codex.Config{
		EntryPath: entry, WrapperArgs: []string{"--profile", "work"},
		CliArgs: []string{}, Model: "gpt-6.2-sol", Reasoning: "medium",
		InheritEnv: []string{}, Env: env,
	}
}

func testTask() validate.Task {
	return validate.Task{
		ID: "alpha", Title: "Alpha", Instructions: "Implement alpha.",
		AcceptanceCriteria: []string{"alpha-ok: Works."},
		Constraints:        []string{},
		CommitMessage:      "feat: implement alpha",
		Verification:       []validate.Gate{{Name: "tests", Argv: []string{"gate", "--ok"}, Cwd: "."}},
	}
}

// TestNativeAdapterFlow exercises sequential development, verification and
// structured review against fake executables speaking native formats. It
// covers fresh correction handoffs, resumed review, configurable session
// reuse, compatible unknown versions, missing mandatory capabilities,
// incompatible native output, exact invocation accounting and approval
// drift before inference. An unsafe outcome prevents the next launch.
func TestNativeAdapterFlow(t *testing.T) {
	t.Run("init template refuses overwrite and warns on tracked location", func(t *testing.T) {
		if err := ValidateTemplate(); err != nil {
			t.Fatalf("template invalid: %v", err)
		}
		dir := t.TempDir()
		target := filepath.Join(dir, "doit.local.json")
		if err := WriteInitFile(target); err != nil {
			t.Fatalf("write init: %v", err)
		}
		fi, err := os.Stat(target)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm()&0o077 != 0 {
			t.Fatalf("init file must be owner-only, got %o", fi.Mode().Perm())
		}
		if err := WriteInitFile(target); err == nil || !strings.Contains(err.Error(), "already exists") {
			t.Fatalf("overwrite must be refused, got %v", err)
		}
		if got := WarnUntracked(true, false, target); !strings.Contains(got, "tracked") {
			t.Fatalf("tracked warning missing: %q", got)
		}
		if got := WarnUntracked(false, false, target); !strings.Contains(got, "not ignored") {
			t.Fatalf("unignored warning missing: %q", got)
		}
		if got := WarnUntracked(false, true, target); got != "" {
			t.Fatalf("ignored private location must not warn, got %q", got)
		}
	})

	t.Run("bounded prompts carry handoff and gate evidence", func(t *testing.T) {
		task := testTask()
		p, err := BuildDeveloperPrompt(task, "op-000001", nil, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(p, "alpha") || !strings.Contains(p, "op-000001") {
			t.Fatalf("developer prompt must carry identity: %q", p)
		}
		h := &Handoff{
			Defects: "missing check", AffectedFiles: "a.txt",
			RecommendedFixes: "add check", PreservationConstraints: "keep API",
			AcceptanceCriteria: "tests pass", RegressionTests: "go test ./...",
		}
		p2, err := BuildDeveloperPrompt(task, "op-000003", h, "", "")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"missing check", "a.txt", "add check"} {
			if !strings.Contains(p2, want) {
				t.Fatalf("correction prompt must carry handoff %q in %q", want, p2)
			}
		}
		if _, err := BuildDeveloperPrompt(task, "op-000003", &Handoff{Defects: "only"}, "", ""); err == nil {
			t.Fatalf("incomplete handoff must fail for a fresh turn")
		}
		p3, err := BuildDeveloperPrompt(task, "op-000003", nil, "gate tests", "exit 1: missing file")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(p3, "exit 1") {
			t.Fatalf("gate failure must be carried: %q", p3)
		}
		rp, err := BuildReviewPrompt(task, "op-000002", "abc123", "def456", "tests passed")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(rp, "def456") || !strings.Contains(rp, "op-000002") {
			t.Fatalf("review prompt must bind candidate: %q", rp)
		}
		// Oversized envelope fails as an input error.
		bigCriteria := make([]string, 20)
		for i := range bigCriteria {
			bigCriteria[i] = strings.Repeat("y", 2000)
		}
		big := validate.Task{ID: "alpha", Instructions: strings.Repeat("x", 8<<10), AcceptanceCriteria: bigCriteria}
		if _, err := BuildDeveloperPrompt(big, "op-000001", nil, "", ""); err == nil {
			t.Fatalf("oversized prompt must fail")
		}
	})

	t.Run("sequential development verification and structured review", func(t *testing.T) {
		bin := t.TempDir()
		devFake := writeOpenCodeFake(t, bin, "opencode")
		revFake := writeCodexFake(t, bin, "codex")
		work := t.TempDir()
		runDir := t.TempDir()
		parent := testParentEnv(t, bin)
		candidate := "0123456789abcdef0123456789abcdef01234567"
		// Precompute operation IDs: develop op-000001, review op-000002.
		devEnv := map[string]string{
			"FAKE_SESSION": "ses-dev-001",
			"FAKE_TEXT":    validOpenCodeEnvelope("alpha", "op-000001", "ready"),
		}
		revEnv := map[string]string{
			"FAKE_SESSION": "thr-rev-001",
			"FAKE_FINAL":   validReviewVerdict("alpha", "op-000002", candidate, "approved"),
		}
		flow := NewFlow(process.New(), baseOpenCodeConfig(devFake, devEnv), baseCodexConfig(revFake, revEnv), work, runDir, parent, 2, 2)
		if err := flow.Preflight(context.Background(), nil); err != nil {
			t.Fatalf("preflight: %v", err)
		}
		if flow.Versions["opencode"] != OpenCodeBaseline || flow.Versions["codex"] != CodexBaseline {
			t.Fatalf("versions not recorded: %+v", flow.Versions)
		}
		devPrompt, err := BuildDeveloperPrompt(testTask(), "op-000001", nil, "", "")
		if err != nil {
			t.Fatal(err)
		}
		dev, err := flow.Develop(context.Background(), "alpha", devPrompt, "", 10*time.Second, nil)
		if err != nil {
			t.Fatalf("develop: %v", err)
		}
		if dev.ErrorKind != "" || dev.Outcome != "ready" {
			t.Fatalf("develop result = %+v", dev)
		}
		if dev.SessionID != "ses-dev-001" {
			t.Fatalf("developer session = %q", dev.SessionID)
		}
		// Verification runs directly with no LLM active: a simple gate.
		gateExe := writeGate(t, 0)
		gateRes, err := flow.VerifyGate(context.Background(), gateExe, []string{"gate"}, work, parent, 10*time.Second)
		if err != nil || !gateRes.Started || gateRes.ExitCode != 0 || gateRes.Cleanup != process.CleanupConfirmed {
			t.Fatalf("gate = %+v, %v", gateRes, err)
		}
		revPrompt, err := BuildReviewPrompt(testTask(), "op-000002", "base", candidate, "tests passed")
		if err != nil {
			t.Fatal(err)
		}
		rev, err := flow.Review(context.Background(), "alpha", candidate, revPrompt, "", 10*time.Second, nil)
		if err != nil {
			t.Fatalf("review: %v", err)
		}
		if rev.ErrorKind != "" || rev.Verdict != "approved" {
			t.Fatalf("review result = %+v", rev)
		}
		if rev.SessionID != "thr-rev-001" {
			t.Fatalf("review session = %q", rev.SessionID)
		}
		// Exact invocation accounting: one develop, one review, fresh
		// operation IDs and separate private dirs.
		if flow.DevCount != 1 || flow.RevCount != 1 {
			t.Fatalf("invocation counts = %d/%d, want 1/1", flow.DevCount, flow.RevCount)
		}
		if flow.OpSeq != 2 {
			t.Fatalf("operation sequence = %d, want 2", flow.OpSeq)
		}
		if flow.Hold != "" {
			t.Fatalf("hold = %q, want empty", flow.Hold)
		}
		// Private dirs differ per Codex operation.
		d1, _ := CodexPrivateDir(runDir, "op-000002")
		d2, _ := CodexPrivateDir(runDir, "op-000004")
		if d1 == d2 {
			t.Fatalf("private dirs must differ per operation")
		}
		// Review and implementation sessions stay separate.
		if flow.ImplIDs["thr-rev-001"] {
			t.Fatalf("review session leaked into implementation set")
		}
	})

	t.Run("fresh correction handoff with resumed review", func(t *testing.T) {
		bin := t.TempDir()
		devFake := writeOpenCodeFake(t, bin, "opencode")
		revFake := writeCodexFake(t, bin, "codex")
		work := t.TempDir()
		runDir := t.TempDir()
		parent := testParentEnv(t, bin)
		candidate := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
		flow := NewFlow(process.New(), baseOpenCodeConfig(devFake, map[string]string{}), baseCodexConfig(revFake, map[string]string{}), work, runDir, parent, 5, 5)
		if err := flow.Preflight(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		// Develop 1 (op-000001) fresh.
		flow.DevCfg.Env["FAKE_SESSION"] = "ses-dev-001"
		flow.DevCfg.Env["FAKE_TEXT"] = validOpenCodeEnvelope("alpha", "op-000001", "ready")
		p1, _ := BuildDeveloperPrompt(testTask(), "op-000001", nil, "", "")
		if _, err := flow.Develop(context.Background(), "alpha", p1, "", 10*time.Second, nil); err != nil {
			t.Fatalf("develop1: %v", err)
		}
		// Review 1 (op-000002) changes_requested with a complete handoff.
		flow.RevCfg.Env["FAKE_SESSION"] = "thr-rev-001"
		flow.RevCfg.Env["FAKE_FINAL"] = validReviewVerdict("alpha", "op-000002", candidate, "changes_requested")
		rp1, _ := BuildReviewPrompt(testTask(), "op-000002", "base", candidate, "tests passed")
		rev1, err := flow.Review(context.Background(), "alpha", candidate, rp1, "", 10*time.Second, nil)
		if err != nil || rev1.Verdict != "changes_requested" {
			t.Fatalf("review1 = %+v, %v", rev1, err)
		}
		handoff := Handoff{
			Defects: "missing check", AffectedFiles: "a.txt",
			RecommendedFixes: "add check", PreservationConstraints: "keep API",
			AcceptanceCriteria: "tests pass", RegressionTests: "go test ./...",
		}
		// Develop 2 (op-000003) must be fresh and carry the handoff.
		if got := flow.DevSessions["alpha"]; got != "ses-dev-001" {
			t.Fatalf("first developer session = %q", got)
		}
		flow.DevCfg.Env["FAKE_SESSION"] = "ses-dev-002"
		flow.DevCfg.Env["FAKE_TEXT"] = validOpenCodeEnvelope("alpha", "op-000003", "ready")
		p2, err := BuildDeveloperPrompt(testTask(), "op-000003", &handoff, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(p2, "missing check") {
			t.Fatalf("fresh correction must carry handoff: %q", p2)
		}
		dev2, err := flow.Develop(context.Background(), "alpha", p2, "", 10*time.Second, nil)
		if err != nil || dev2.SessionID == "ses-dev-001" {
			t.Fatalf("fresh correction must use a new session: %+v, %v", dev2, err)
		}
		// Review 2 resumes the task-local review session and approves.
		flow.RevCfg.Env["FAKE_SESSION"] = "thr-rev-001"
		flow.RevCfg.Env["FAKE_FINAL"] = validReviewVerdict("alpha", "op-000004", candidate, "approved")
		rp2, _ := BuildReviewPrompt(testTask(), "op-000004", "base", candidate, "tests passed")
		rev2, err := flow.Review(context.Background(), "alpha", candidate, rp2, "thr-rev-001", 10*time.Second, nil)
		if err != nil || rev2.Verdict != "approved" || rev2.SessionID != "thr-rev-001" {
			t.Fatalf("resumed review = %+v, %v", rev2, err)
		}
	})

	t.Run("configurable session reuse", func(t *testing.T) {
		if _, err := ResolveDeveloperResume("fresh", "ses-old", map[string]bool{}); err != nil {
			t.Fatal(err)
		}
		got, err := ResolveDeveloperResume("reuse", "ses-old", map[string]bool{})
		if err != nil || got != "ses-old" {
			t.Fatalf("developer reuse = %q, %v", got, err)
		}
		if _, err := ResolveDeveloperResume("reuse", "", map[string]bool{}); err == nil {
			t.Fatalf("missing developer resume must block")
		}
		if _, err := ResolveDeveloperResume("reuse", "ses-x", map[string]bool{"ses-x": true}); err == nil {
			t.Fatalf("developer resume colliding with review must be rejected")
		}
		got, err = ResolveReviewResume("reuse", "thr-old", map[string]bool{})
		if err != nil || got != "thr-old" {
			t.Fatalf("review reuse = %q, %v", got, err)
		}
		if _, err := ResolveReviewResume("reuse", "thr-x", map[string]bool{"thr-x": true}); err == nil {
			t.Fatalf("review resume colliding with implementation must be rejected")
		}
		got, err = ResolveReviewResume("fresh", "thr-old", map[string]bool{})
		if err != nil || got != "" {
			t.Fatalf("fresh review must start new: %q, %v", got, err)
		}
		// Clamp to the shortest applicable deadline.
		d, err := ClampDeadline(20*time.Minute, 60*time.Minute, 6*time.Hour)
		if err != nil || d != 20*time.Minute {
			t.Fatalf("clamp = %v, %v", d, err)
		}
		if _, err := ClampDeadline(time.Minute, 0, time.Hour); err == nil {
			t.Fatalf("exhausted budget must refuse launch")
		}
	})

	t.Run("compatible unknown versions warn but proceed", func(t *testing.T) {
		bin := t.TempDir()
		devFake := writeOpenCodeFake(t, bin, "opencode")
		revFake := writeCodexFake(t, bin, "codex")
		work := t.TempDir()
		runDir := t.TempDir()
		parent := testParentEnv(t, bin)
		devCfg := baseOpenCodeConfig(devFake, map[string]string{
			"FAKE_VERSION": "2.5.0",
			"FAKE_SESSION": "ses-new-001",
			"FAKE_TEXT":    validOpenCodeEnvelope("alpha", "op-000001", "ready"),
		})
		revCfg := baseCodexConfig(revFake, map[string]string{
			"FAKE_VERSION": "0.173.1",
			"FAKE_SESSION": "thr-new-001",
			"FAKE_FINAL":   validReviewVerdict("alpha", "op-000002", "cand", "approved"),
		})
		flow := NewFlow(process.New(), devCfg, revCfg, work, runDir, parent, 2, 2)
		if err := flow.Preflight(context.Background(), nil); err != nil {
			t.Fatalf("unknown compatible versions must not fail preflight: %v", err)
		}
		if len(flow.Warnings) != 2 {
			t.Fatalf("unknown versions must warn: %v", flow.Warnings)
		}
		devPrompt, _ := BuildDeveloperPrompt(testTask(), "op-000001", nil, "", "")
		dev, err := flow.Develop(context.Background(), "alpha", devPrompt, "", 10*time.Second, nil)
		if err != nil || dev.ErrorKind != "" {
			t.Fatalf("unknown compatible version must allow paid turn: %+v, %v", dev, err)
		}
		if !strings.Contains(flow.Warnings[0], "2.5.0") {
			t.Fatalf("opencode warning must name version: %v", flow.Warnings)
		}
	})

	t.Run("missing mandatory capability fails closed before inference", func(t *testing.T) {
		bin := t.TempDir()
		devFake := writeOpenCodeFake(t, bin, "opencode")
		revFake := writeCodexFake(t, bin, "codex")
		work := t.TempDir()
		runDir := t.TempDir()
		parent := testParentEnv(t, bin)
		marker := filepath.Join(t.TempDir(), "paid")
		devCfg := baseOpenCodeConfig(devFake, map[string]string{
			"FAKE_RUN_HELP":    "  --format string\n  --model string\n",
			"FAKE_PAID_MARKER": marker,
			"FAKE_SESSION":     "ses-x",
			"FAKE_TEXT":        validOpenCodeEnvelope("alpha", "op-000001", "ready"),
		})
		flow := NewFlow(process.New(), devCfg, baseCodexConfig(revFake, nil), work, runDir, parent, 2, 2)
		if err := flow.Preflight(context.Background(), nil); err == nil {
			t.Fatalf("missing standalone/JSON capability must fail preflight")
		}
		if flow.Hold == "" {
			t.Fatalf("failed preflight must hold the run")
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("failed preflight must not reach a paid launch")
		}
		// Codex side: missing --no-daemon.
		revCfg := baseCodexConfig(revFake, map[string]string{"FAKE_ROOT_HELP": "  --model string\n"})
		flow2 := NewFlow(process.New(), baseOpenCodeConfig(devFake, nil), revCfg, work, t.TempDir(), parent, 2, 2)
		if err := flow2.Preflight(context.Background(), nil); err == nil {
			t.Fatalf("missing no-daemon must fail preflight")
		}
	})

	t.Run("incompatible native output holds before the next launch", func(t *testing.T) {
		bin := t.TempDir()
		devFake := writeOpenCodeFake(t, bin, "opencode")
		revFake := writeCodexFake(t, bin, "codex")
		work := t.TempDir()
		runDir := t.TempDir()
		parent := testParentEnv(t, bin)
		flow := NewFlow(process.New(),
			baseOpenCodeConfig(devFake, map[string]string{
				"FAKE_MODE": "conflicting", "FAKE_SESSION": "ses-a",
				"FAKE_TEXT": validOpenCodeEnvelope("alpha", "op-000001", "ready"),
			}),
			baseCodexConfig(revFake, nil), work, runDir, parent, 2, 2)
		if err := flow.Preflight(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		p, _ := BuildDeveloperPrompt(testTask(), "op-000001", nil, "", "")
		res, err := flow.Develop(context.Background(), "alpha", p, "", 10*time.Second, nil)
		if err != nil {
			t.Fatalf("protocol error returns a typed result, got err %v", err)
		}
		if res.ErrorKind != "protocol" {
			t.Fatalf("conflicting sessions must be protocol: %+v", res)
		}
		if flow.Hold == "" {
			t.Fatalf("protocol incompatibility must hold the run")
		}
		secondMarker := filepath.Join(t.TempDir(), "paid-second")
		flow.DevCfg.Env["FAKE_PAID_MARKER"] = secondMarker
		flow.DevCfg.Env["FAKE_MODE"] = "ok"
		if _, err := flow.Develop(context.Background(), "alpha", p, "", 10*time.Second, nil); err == nil {
			t.Fatalf("held run must bar the next launch")
		}
		if _, err := os.Stat(secondMarker); !os.IsNotExist(err) {
			t.Fatalf("held run launched another agent")
		}
		// Malformed JSONL is a transport error with the same hold.
		flow2 := NewFlow(process.New(),
			baseOpenCodeConfig(devFake, map[string]string{
				"FAKE_MODE": "malformed",
			}),
			baseCodexConfig(revFake, nil), t.TempDir(), t.TempDir(), parent, 2, 2)
		if err := flow2.Preflight(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		p2, _ := BuildDeveloperPrompt(testTask(), "op-000001", nil, "", "")
		res2, _ := flow2.Develop(context.Background(), "alpha", p2, "", 10*time.Second, nil)
		if res2.ErrorKind != "transport" || flow2.Hold == "" {
			t.Fatalf("malformed output must hold: %+v hold=%q", res2, flow2.Hold)
		}
	})

	t.Run("exact invocation accounting and approval drift before inference", func(t *testing.T) {
		bin := t.TempDir()
		devFake := writeOpenCodeFake(t, bin, "opencode")
		revFake := writeCodexFake(t, bin, "codex")
		work := t.TempDir()
		runDir := t.TempDir()
		parent := testParentEnv(t, bin)
		flow := NewFlow(process.New(),
			baseOpenCodeConfig(devFake, map[string]string{
				"FAKE_SESSION": "ses-1", "FAKE_TEXT": validOpenCodeEnvelope("alpha", "op-000001", "ready"),
			}),
			baseCodexConfig(revFake, nil), work, runDir, parent, 1, 1)
		if err := flow.Preflight(context.Background(), nil); err != nil {
			t.Fatal(err)
		}
		p, _ := BuildDeveloperPrompt(testTask(), "op-000001", nil, "", "")
		if _, err := flow.Develop(context.Background(), "alpha", p, "", 10*time.Second, nil); err != nil {
			t.Fatal(err)
		}
		flow.DevCfg.Env["FAKE_SESSION"] = "ses-2"
		flow.DevCfg.Env["FAKE_TEXT"] = validOpenCodeEnvelope("alpha", "op-000002", "ready")
		if _, err := flow.Develop(context.Background(), "alpha", p, "", 10*time.Second, nil); err == nil {
			t.Fatalf("second develop must exceed the fixed cap")
		}
		// Approval drift: tamper the entry executable after approval.
		tampered := filepath.Join(bin, "tampered")
		if err := os.WriteFile(tampered, []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		goodSHA := fileSHA(t, devFake)
		drifted := baseOpenCodeConfig(tampered, nil)
		drifted.EntrySHA256 = goodSHA
		res := &validate.Result{DevPath: tampered, DevSHA256: goodSHA, RevPath: revFake, RevSHA256: fileSHA(t, revFake)}
		_ = res
		if err := opencode.VerifyIdentity(tampered, goodSHA); err == nil {
			// Same content hash would pass; rewrite to force drift.
			os.WriteFile(tampered, []byte("#!/bin/sh\necho drifted\n"), 0o755)
			if err := opencode.VerifyIdentity(tampered, goodSHA); err == nil {
				t.Fatalf("drifted executable must fail identity")
			}
		}
		// Preflight with explicit drift fails before inference.
		flow3 := NewFlow(process.New(), baseOpenCodeConfig(devFake, nil), baseCodexConfig(revFake, nil), work, t.TempDir(), parent, 2, 2)
		marker := filepath.Join(t.TempDir(), "paid-drift")
		flow3.DevCfg.Env["FAKE_PAID_MARKER"] = marker
		if err := flow3.Preflight(context.Background(), context.DeadlineExceeded); err == nil {
			// context.DeadlineExceeded stands in for a drift error in this
			// unit check; the real drift error comes from CheckApprovalDrift.
			t.Fatalf("drift must fail preflight")
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("drift must prevent paid launch")
		}
	})

	t.Run("codex operations keep private dirs, claims and session separation", func(t *testing.T) {
		bin := t.TempDir()
		revFake := writeCodexFake(t, bin, "codex")
		work := t.TempDir()
		runDir := t.TempDir()
		parent := testParentEnv(t, bin)
		candidate := "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
		cfg := baseCodexConfig(revFake, map[string]string{
			"FAKE_SESSION": "thr-op-001",
			"FAKE_FINAL":   validReviewVerdict("alpha", "op-000001", candidate, "approved"),
		})
		caps, err := codex.Preflight(context.Background(), process.New(), cfg, work, parent)
		if err != nil {
			t.Fatal(err)
		}
		priv1, _ := CodexPrivateDir(runDir, "op-000001")
		req1 := codex.Request{
			RunID: "run-test", TaskID: "alpha", OpID: "op-000001", Purpose: codex.PurposeReview,
			WorkDir: work, PrivateDir: priv1, Prompt: "review", CandidateCommit: candidate,
			CriteriaCount: 1, Deadline: 10 * time.Second, ParentEnv: parent,
		}
		res1, err := codex.Run(context.Background(), process.New(), cfg, req1, caps, nil)
		if err != nil || res1.ErrorKind != "" || res1.Verdict != "approved" {
			t.Fatalf("review1 = %+v, %v", res1, err)
		}
		// Duplicate claim on the same operation ID is rejected.
		dupRes, _ := codex.Run(context.Background(), process.New(), cfg, req1, caps, nil)
		if dupRes.ErrorKind == "" {
			t.Fatalf("duplicate operation claim must fail: %+v", dupRes)
		}
		// Preexisting final output is rejected before launch.
		priv2, _ := CodexPrivateDir(runDir, "op-000002")
		if err := os.MkdirAll(priv2, 0o700); err != nil {
			t.Fatal(err)
		}
		stale := codex.FinalPath(priv2, "op-000002")
		if err := os.WriteFile(stale, []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg2 := baseCodexConfig(revFake, map[string]string{
			"FAKE_SESSION": "thr-op-002",
			"FAKE_FINAL":   validReviewVerdict("alpha", "op-000002", candidate, "approved"),
		})
		req2 := codex.Request{
			RunID: "run-test", TaskID: "alpha", OpID: "op-000002", Purpose: codex.PurposeReview,
			WorkDir: work, PrivateDir: priv2, Prompt: "review", CandidateCommit: candidate,
			CriteriaCount: 1, Deadline: 10 * time.Second, ParentEnv: parent,
		}
		staleRes, _ := codex.Run(context.Background(), process.New(), cfg2, req2, caps, nil)
		if staleRes.ErrorKind != "protocol" {
			t.Fatalf("stale final file must be protocol: %+v", staleRes)
		}
		// Symlink final output is rejected.
		priv3, _ := CodexPrivateDir(runDir, "op-000003")
		if err := os.MkdirAll(priv3, 0o700); err != nil {
			t.Fatal(err)
		}
		link := codex.FinalPath(priv3, "op-000003")
		if err := os.Symlink("/tmp/target", link); err != nil {
			t.Fatal(err)
		}
		cfg3 := baseCodexConfig(revFake, map[string]string{
			"FAKE_SESSION": "thr-op-003",
			"FAKE_FINAL":   validReviewVerdict("alpha", "op-000003", candidate, "approved"),
		})
		req3 := codex.Request{
			RunID: "run-test", TaskID: "alpha", OpID: "op-000003", Purpose: codex.PurposeReview,
			WorkDir: work, PrivateDir: priv3, Prompt: "review", CandidateCommit: candidate,
			CriteriaCount: 1, Deadline: 10 * time.Second, ParentEnv: parent,
		}
		symRes, _ := codex.Run(context.Background(), process.New(), cfg3, req3, caps, nil)
		if symRes.ErrorKind != "protocol" {
			t.Fatalf("symlink final file must be protocol: %+v", symRes)
		}
		// Lead implementation uses a separate session from review.
		priv4, _ := CodexPrivateDir(runDir, "op-000004")
		cfg4 := baseCodexConfig(revFake, map[string]string{
			"FAKE_SESSION": "thr-lead-001",
			"FAKE_FINAL":   `{"version":1,"task_id":"alpha","operation_id":"op-000004","outcome":"ready","summary":"did work","block_reason":""}`,
		})
		req4 := codex.Request{
			RunID: "run-test", TaskID: "alpha", OpID: "op-000004", Purpose: codex.PurposeImplement,
			WorkDir: work, PrivateDir: priv4, Prompt: "implement",
			Deadline: 10 * time.Second, ParentEnv: parent,
		}
		lead, err := codex.Run(context.Background(), process.New(), cfg4, req4, caps, nil)
		if err != nil || lead.ErrorKind != "" || lead.Outcome != "ready" {
			t.Fatalf("lead = %+v, %v", lead, err)
		}
		if lead.SessionID == res1.SessionID {
			t.Fatalf("lead and review sessions must stay separate")
		}
	})

	t.Run("smoke guards skip by default refuse non-disposable and enforce caps", func(t *testing.T) {
		if ShouldRunSmoke() {
			t.Skip("smoke is opted in; guard test applies to default runs")
		}
		if err := RequireDisposable(filepath.Join(t.TempDir(), "missing")); err == nil {
			t.Fatalf("missing target must be refused")
		}
		plain := t.TempDir()
		if err := RequireDisposable(plain); err == nil {
			t.Fatalf("non-disposable target must be refused")
		}
		disp := t.TempDir()
		if err := os.WriteFile(filepath.Join(disp, ".doit-disposable"), []byte("disposable\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := RequireDisposable(disp); err != nil {
			t.Fatalf("disposable target must pass: %v", err)
		}
		bad := t.TempDir()
		os.WriteFile(filepath.Join(bad, ".doit-disposable"), []byte("prod\n"), 0o644)
		if err := RequireDisposable(bad); err == nil {
			t.Fatalf("wrong marker must be refused")
		}
		var over SmokeInvocationBudget
		over.OpenCode = MaxSmokeOpenCodeInvocations + 1
		if err := over.Check(); err == nil {
			t.Fatalf("opencode cap must be enforced")
		}
		over = SmokeInvocationBudget{Codex: MaxSmokeCodexInvocations + 1}
		if err := over.Check(); err == nil {
			t.Fatalf("codex cap must be enforced")
		}
		ok := SmokeInvocationBudget{OpenCode: 2, Codex: 2}
		if err := ok.Check(); err != nil {
			t.Fatalf("fixed caps must allow 2+2: %v", err)
		}
		if SmokePerProcessTimeout != 5*time.Minute || SmokeTotalActiveTimeout != 20*time.Minute {
			t.Fatalf("smoke timeouts changed: %v / %v", SmokePerProcessTimeout, SmokeTotalActiveTimeout)
		}
	})

	t.Run("approval drift blocks paid launch", func(t *testing.T) {
		bin := t.TempDir()
		devFake := writeOpenCodeFake(t, bin, "opencode")
		good := fileSHA(t, devFake)
		// Tamper after approval.
		f, err := os.OpenFile(devFake, os.O_WRONLY|os.O_APPEND, 0o755)
		if err != nil {
			t.Fatal(err)
		}
		f.WriteString("# drift\n")
		f.Close()
		if err := opencode.VerifyIdentity(devFake, good); err == nil {
			t.Fatalf("drifted entry must fail identity")
		}
		marker := filepath.Join(t.TempDir(), "paid")
		cfg := baseOpenCodeConfig(devFake, map[string]string{
			"FAKE_PAID_MARKER": marker,
			"FAKE_SESSION":     "ses-x",
			"FAKE_TEXT":        validOpenCodeEnvelope("alpha", "op-000001", "ready"),
		})
		cfg.EntrySHA256 = good
		work := t.TempDir()
		parent := testParentEnv(t, bin)
		if _, _, err := opencode.ProbeVersion(context.Background(), process.New(), cfg, work, parent); err == nil {
			t.Fatalf("drifted probe must fail")
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("drift must prevent paid launch")
		}
	})
}

func writeGate(t *testing.T, exit int) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "gate")
	body := "#!/bin/sh\nexit 0\n"
	if exit != 0 {
		body = "#!/bin/sh\nexit 1\n"
	}
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

// TestRealNativeSmoke is the first supervised disposable native experiment.
// It is skipped by default. Opt in with DOIT_REAL_AGENT_TESTS=1 and point
// DOIT_REAL_SMOKE_REPO at a disposable repository carrying a
// `.doit-disposable` marker. The harness refuses any non-disposable target
// and enforces the fixed limits: at most two OpenCode and two Codex
// invocations, five minutes per subprocess and twenty minutes total active
// time. Stop on hold, candidate approval or budget exhaustion. Run once per
// authorization with no automatic rerun. No real paid invocations run in
// this change; without separate owner authorization the test records the
// experiment as pending.
func TestRealNativeSmoke(t *testing.T) {
	if !ShouldRunSmoke() {
		t.Skip("skipping supervised native smoke: set DOIT_REAL_AGENT_TESTS=1 with explicit owner authorization")
	}
	repo := SmokeRepo()
	if err := RequireDisposable(repo); err != nil {
		t.Fatalf("smoke refused non-disposable target: %v", err)
	}
	budget := SmokeInvocationBudget{}
	if err := budget.Check(); err != nil {
		t.Fatal(err)
	}
	if SmokePerProcessTimeout != 5*time.Minute {
		t.Fatalf("per-process cap changed: %v", SmokePerProcessTimeout)
	}
	if SmokeTotalActiveTimeout != 20*time.Minute {
		t.Fatalf("total active cap changed: %v", SmokeTotalActiveTimeout)
	}
	// The experiment itself requires separate explicit owner authorization
	// for this launch. Implementation approval and the opt-in flag do not
	// authorize inference. Record pending until that authorization is given.
	if os.Getenv("DOIT_REAL_SMOKE_AUTHORIZED") != "1" {
		t.Skip("smoke pending: separate explicit owner authorization is required before launching paid agents")
	}
	t.Fatalf("smoke authorized but not executed in this change: no paid invocations are authorized here")
}
