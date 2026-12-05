package codex

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FraOre/doit/internal/process"
)

// Labeled synthetic fixtures anchored to Codex 0.172.0 evidence. All native
// output below is synthetic and produced by fake executables; no paid
// inference runs in tests. Each FAKE_MODE models one native behavior from
// testdata/pinned-0.172.0-protocol.txt.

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

func tempPrivateDir(t *testing.T) string {
	t.Helper()
	d := t.TempDir()
	if err := os.Chmod(d, 0o700); err != nil {
		t.Fatal(err)
	}
	return d
}

func writeFake(t *testing.T, dir, name string) string {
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
  printf '%s\n' "${FAKE_VERSION:-0.172.0}"
  if [ -n "$FAKE_VERSION_STDERR" ]; then printf '%s\n' "$FAKE_VERSION_STDERR" >&2; fi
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
  --model reasoning
  resume SESSION_ID
  - prompt from stdin with -}"
    exit 0
  fi
  printf '%s\n' "${FAKE_ROOT_HELP:-  --no-daemon
  --model string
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
  emit_turn_done_nousage() { echo '{"type":"turn.completed","usage":{}}'; }
  emit_item() { echo '{"type":"item.completed","item":{"id":"item_1","type":"agent_message","text":"working"}}'; }
  emit_failed() { echo "{\"type\":\"turn.failed\",\"error\":{\"message\":\"$1\"}}"; }
  emit_error() { echo "{\"type\":\"error\",\"message\":\"$1\"}"; }
  write_final() {
    if [ -n "$FINAL" ] && [ -n "$FAKE_FINAL" ] && [ "${FAKE_MODE:-ok}" != "no_final" ]; then
      case "${FAKE_MODE:-ok}" in
        nonzero|stderr_permission) ;;
        *) printf '%s' "$FAKE_FINAL" > "$FINAL" ;;
      esac
    fi
  }
  case "${FAKE_MODE:-ok}" in
    ok)
      emit_thread "$SESS"; emit_turn_start; emit_item; emit_turn_done
      write_final; exit "${FAKE_RUN_EXIT:-0}" ;;
    missing_thread)
      emit_turn_start; emit_item; emit_turn_done
      write_final; exit 0 ;;
    conflicting)
      emit_thread "thr-aaa"; echo "{\"type\":\"thread.started\",\"thread_id\":\"thr-bbb\"}"
      emit_turn_start; emit_turn_done; write_final; exit 0 ;;
    mismatched)
      emit_thread "$SESS"; emit_turn_start; emit_item; emit_turn_done
      write_final; exit 0 ;;
    empty)
      echo '{"type":"heartbeat","ok":true}'
      echo '{"type":"unknown_thing","x":1}'
      exit 0 ;;
    malformed)
      echo '{"type": "thread.started",'
      exit 0 ;;
    oversized)
      i=0
      while [ $i -lt 3000 ]; do printf 'xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx'; i=$((i+1)); done
      echo
      exit 0 ;;
    prose_stdout)
      echo "wrapper banner, not JSONL (strict stream must reject)"
      emit_thread "$SESS"; emit_turn_start; emit_turn_done; write_final; exit 0 ;;
    terminal_quota)
      emit_thread "$SESS"; emit_turn_start
      emit_error "You've hit your usage limit. Switch to another model now, resets at 12:00."
      emit_failed "You've hit your usage limit. Switch to another model now."
      write_final; exit 1 ;;
    terminal_provider)
      emit_thread "$SESS"; emit_turn_start
      emit_failed "rate limit exceeded: please retry after 30s"
      write_final; exit 1 ;;
    terminal_permission)
      emit_thread "$SESS"; emit_turn_start
      emit_failed "permission denied: shell requires approval"
      write_final; exit 1 ;;
    terminal_generic)
      emit_thread "$SESS"; emit_turn_start
      emit_failed "something went wrong: transient failure"
      write_final; exit 1 ;;
    quota_stderr_only)
      emit_thread "$SESS"; emit_turn_start
      echo "You've hit your usage limit" >&2
      exit 3 ;;
    nonzero)
      emit_thread "$SESS"; emit_turn_start
      exit 2 ;;
    stderr_permission)
      emit_thread "$SESS"; emit_turn_start
      echo "permission denied: EACCES writing file" >&2
      exit 3 ;;
    no_final)
      emit_thread "$SESS"; emit_turn_start; emit_item; emit_turn_done
      exit 0 ;;
    multi_completed)
      emit_thread "$SESS"; emit_turn_start; emit_turn_done; emit_turn_done
      write_final; exit 0 ;;
    no_usage)
      emit_thread "$SESS"; emit_turn_start; emit_item; emit_turn_done_nousage
      write_final; exit 0 ;;
    regressive)
      # Emit small usage that will regress against a larger baseline.
      INP=5; OUTP=2; CIN=1; CWR=0; REAS=0
      emit_thread "$SESS"; emit_turn_start; emit_turn_done
      write_final; exit 0 ;;
    rounded_mtime)
      # Fresh file with a coarsely rounded timestamp: write then backdate
      # mtime to simulate a filesystem that truncates timestamps. Must still
      # validate because freshness is by construction, not by mtime.
      emit_thread "$SESS"; emit_turn_start; emit_item; emit_turn_done
      write_final; touch -t 200001010000 "$FINAL" 2>/dev/null || true; exit 0 ;;
    sleep_ok)
      emit_thread "$SESS"
      sleep 30
      emit_turn_start; emit_turn_done; write_final; exit 0 ;;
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
		findings = []map[string]any{}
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

func validDeveloperEnvelope(taskID, opID, outcome string) string {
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

func baseConfig(entry string, env map[string]string) Config {
	if env == nil {
		env = map[string]string{}
	}
	return Config{
		EntryPath: entry, WrapperArgs: []string{"--profile", "work"},
		CliArgs: []string{}, Model: "gpt-6.2-sol", Reasoning: "medium",
		InheritEnv: []string{}, Env: env,
	}
}

func baseReviewRequest(workDir, privateDir, taskID, opID, candidate, prompt, resume string, parentEnv []string) Request {
	return Request{
		RunID: "run-test", TaskID: taskID, OpID: opID, Purpose: PurposeReview,
		WorkDir: workDir, PrivateDir: privateDir, Prompt: prompt,
		ResumeSessionID: resume, CandidateCommit: candidate, CriteriaCount: 2,
		Deadline: 10 * time.Second, ParentEnv: parentEnv,
	}
}

func baseImplementRequest(workDir, privateDir, taskID, opID, prompt string, parentEnv []string) Request {
	return Request{
		RunID: "run-test", TaskID: taskID, OpID: opID, Purpose: PurposeImplement,
		WorkDir: workDir, PrivateDir: privateDir, Prompt: prompt,
		Deadline: 10 * time.Second, ParentEnv: parentEnv,
	}
}

func mustPreflight(t *testing.T, runner *process.Runner, cfg Config, workDir string, parentEnv []string) Capabilities {
	t.Helper()
	caps, err := Preflight(context.Background(), runner, cfg, workDir, parentEnv)
	if err != nil {
		t.Fatalf("preflight: %v", err)
	}
	return caps
}

func TestCodexAdapter(t *testing.T) {
	t.Run("fresh and resumed argv placement", func(t *testing.T) {
		work := t.TempDir()
		priv := tempPrivateDir(t)
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		dump := filepath.Join(t.TempDir(), "args")
		cfg := baseConfig(fake, map[string]string{
			"FAKE_DUMP_ARGS": dump, "FAKE_SESSION": "thr-fresh-001",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000001", "cand-abc", "approved"),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseReviewRequest(work, priv, "alpha", "op-000001", "cand-abc", "review candidate", "", parent)
		res, err := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if err != nil || res.ErrorKind != KindOK || res.Verdict != "approved" {
			t.Fatalf("fresh review = %+v, %v", res, err)
		}
		raw, _ := os.ReadFile(dump)
		got := strings.Split(strings.TrimSpace(string(raw)), "\n")
		// Wrapper ahead of native args.
		if len(got) < 4 || got[0] != "--profile" || got[1] != "work" || got[2] != "--no-daemon" || got[3] != "exec" {
			t.Fatalf("fresh prefix = %q", got)
		}
		// No resume segment on fresh path.
		for _, a := range got {
			if a == "resume" {
				t.Fatalf("fresh must not contain resume: %q", got)
			}
		}
		if got[len(got)-1] != "-" {
			t.Fatalf("prompt operand must be last `-`: %q", got)
		}
		// TOML -c values are single argv elements.
		foundSandbox, foundApproval, foundEffort := false, false, false
		for i, a := range got {
			if a == "-c" && i+1 < len(got) {
				v := got[i+1]
				if v == `sandbox_mode="read-only"` {
					foundSandbox = true
				}
				if v == `approval_policy="never"` {
					foundApproval = true
				}
				if v == `model_reasoning_effort="medium"` {
					foundEffort = true
				}
			}
		}
		if !foundSandbox || !foundApproval || !foundEffort {
			t.Fatalf("fixed -c overrides missing: %q", got)
		}
		// Resumed placement: exec resume SESSION_ID.
		dump2 := filepath.Join(t.TempDir(), "args2")
		priv2 := tempPrivateDir(t)
		cfg2 := baseConfig(fake, map[string]string{
			"FAKE_DUMP_ARGS": dump2, "FAKE_SESSION": "thr-resume-009",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000002", "cand-abc", "approved"),
		})
		req2 := baseReviewRequest(work, priv2, "alpha", "op-000002", "cand-abc", "review again", "thr-resume-009", parent)
		res2, err := Run(context.Background(), process.New(), cfg2, req2, caps, nil)
		if err != nil || res2.ErrorKind != KindOK || res2.SessionID != "thr-resume-009" {
			t.Fatalf("resumed review = %+v, %v", res2, err)
		}
		raw2, _ := os.ReadFile(dump2)
		got2 := strings.Split(strings.TrimSpace(string(raw2)), "\n")
		idxExec, idxResume := -1, -1
		for i, a := range got2 {
			if a == "exec" {
				idxExec = i
			}
			if a == "resume" {
				idxResume = i
			}
		}
		if idxExec < 0 || idxResume != idxExec+1 {
			t.Fatalf("resume must follow exec: %q", got2)
		}
		if idxResume+1 >= len(got2) || got2[idxResume+1] != "thr-resume-009" {
			t.Fatalf("resume ID placement: %q", got2)
		}
		// Equivalent verdict semantics for fresh and resumed.
		if res.Verdict != res2.Verdict {
			t.Fatalf("fresh/resumed verdicts differ: %q vs %q", res.Verdict, res2.Verdict)
		}
	})

	t.Run("stdin prompt and strict TOML", func(t *testing.T) {
		work := t.TempDir()
		priv := tempPrivateDir(t)
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		dumpArgs := filepath.Join(t.TempDir(), "args")
		dumpStdin := filepath.Join(t.TempDir(), "stdin")
		prompt := "review --dangerous $HOME `tick` \"quote\"; $VAR"
		cfg := baseConfig(fake, map[string]string{
			"FAKE_DUMP_ARGS": dumpArgs, "FAKE_DUMP_STDIN": dumpStdin,
			"FAKE_SESSION": "thr-stdin-001",
			"FAKE_FINAL":   validReviewVerdict("alpha", "op-000010", "cand-abc", "approved"),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseReviewRequest(work, priv, "alpha", "op-000010", "cand-abc", prompt, "", parent)
		res, err := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if err != nil || res.ErrorKind != KindOK {
			t.Fatalf("stdin run = %+v, %v", res, err)
		}
		stdin, _ := os.ReadFile(dumpStdin)
		if string(stdin) != prompt {
			t.Fatalf("stdin prompt mangled: got %q want %q", stdin, prompt)
		}
		raw, _ := os.ReadFile(dumpArgs)
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if lines[len(lines)-1] != "-" {
			t.Fatalf("missing `-` operand: %q", lines)
		}
		// Prompt must not appear as argv.
		for _, a := range lines[:len(lines)-1] {
			if strings.Contains(a, "--dangerous") && a != "-" {
				// The prompt contains --dangerous but must not leak as a flag
				// except via stdin; no argv element may equal the prompt.
				if a == prompt {
					t.Fatalf("prompt leaked into argv: %q", lines)
				}
			}
		}
	})

	t.Run("review and correction permissions with thread separation", func(t *testing.T) {
		workReview := t.TempDir()
		workImpl := t.TempDir()
		privR := tempPrivateDir(t)
		privI := tempPrivateDir(t)
		privIR := tempPrivateDir(t)
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), workReview, parent)

		dumpR := filepath.Join(t.TempDir(), "argsR")
		cfgR := baseConfig(fake, map[string]string{
			"FAKE_DUMP_ARGS": dumpR, "FAKE_SESSION": "thr-review-001",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000020", "cand-abc", "changes_requested"),
		})
		reqR := baseReviewRequest(workReview, privR, "alpha", "op-000020", "cand-abc", "review", "", parent)
		resR, _ := Run(context.Background(), process.New(), cfgR, reqR, caps, nil)
		if resR.ErrorKind != KindOK || resR.Verdict != "changes_requested" {
			t.Fatalf("review = %+v", resR)
		}
		rawR, _ := os.ReadFile(dumpR)
		if !strings.Contains(string(rawR), "sandbox_mode=\"read-only\"") {
			t.Fatalf("review must be read-only: %q", rawR)
		}

		dumpI := filepath.Join(t.TempDir(), "argsI")
		cfgI := baseConfig(fake, map[string]string{
			"FAKE_DUMP_ARGS": dumpI, "FAKE_SESSION": "thr-lead-002",
			"FAKE_FINAL": validDeveloperEnvelope("alpha", "op-000021", "ready"),
		})
		reqI := baseImplementRequest(workImpl, privI, "alpha", "op-000021", "fix defects", parent)
		resI, _ := Run(context.Background(), process.New(), cfgI, reqI, caps, nil)
		if resI.ErrorKind != KindOK || resI.Outcome != "ready" {
			t.Fatalf("lead correction = %+v", resI)
		}
		rawI, _ := os.ReadFile(dumpI)
		if !strings.Contains(string(rawI), "sandbox_mode=\"workspace-write\"") {
			t.Fatalf("lead correction must use narrowly scoped write: %q", rawI)
		}
		if resR.SessionID == resI.SessionID {
			t.Fatalf("review and implementation threads must be separate: %q", resR.SessionID)
		}

		// Independent review after takeover uses a fresh thread.
		dumpIR := filepath.Join(t.TempDir(), "argsIR")
		cfgIR := baseConfig(fake, map[string]string{
			"FAKE_DUMP_ARGS": dumpIR, "FAKE_SESSION": "thr-indep-003",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000022", "cand-def", "approved"),
		})
		reqIR := baseReviewRequest(workReview, privIR, "alpha", "op-000022", "cand-def", "independent", "", parent)
		resIR, _ := Run(context.Background(), process.New(), cfgIR, reqIR, caps, nil)
		if resIR.ErrorKind != KindOK {
			t.Fatalf("independent review = %+v", resIR)
		}
		if resIR.SessionID == resI.SessionID || resIR.SessionID == resR.SessionID {
			t.Fatalf("independent review thread must take no part in implementation: %q vs %q %q", resIR.SessionID, resI.SessionID, resR.SessionID)
		}
	})

	t.Run("schema consistency", func(t *testing.T) {
		work := t.TempDir()
		priv := tempPrivateDir(t)
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_SESSION": "thr-schema-001",
			"FAKE_FINAL":   validReviewVerdict("alpha", "op-000030", "cand-abc", "approved"),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseReviewRequest(work, priv, "alpha", "op-000030", "cand-abc", "review", "", parent)
		if _, err := Run(context.Background(), process.New(), cfg, req, caps, nil); err != nil {
			t.Fatal(err)
		}
		data, err := os.ReadFile(SchemaPath(priv, "op-000030"))
		if err != nil {
			t.Fatalf("schema file missing: %v", err)
		}
		if string(data) != ReviewSchemaJSON {
			t.Fatalf("review schema drift from embedded protocol schema")
		}
		var js any
		if err := json.Unmarshal(data, &js); err != nil {
			t.Fatalf("schema is not JSON: %v", err)
		}
		priv2 := tempPrivateDir(t)
		cfg2 := baseConfig(fake, map[string]string{
			"FAKE_SESSION": "thr-schema-002",
			"FAKE_FINAL":   validDeveloperEnvelope("alpha", "op-000031", "ready"),
		})
		req2 := baseImplementRequest(work, priv2, "alpha", "op-000031", "fix", parent)
		if _, err := Run(context.Background(), process.New(), cfg2, req2, caps, nil); err != nil {
			t.Fatal(err)
		}
		data2, _ := os.ReadFile(SchemaPath(priv2, "op-000031"))
		if string(data2) != DeveloperSchemaJSON {
			t.Fatalf("developer schema drift")
		}
	})

	t.Run("observer failure cancels", func(t *testing.T) {
		work := t.TempDir()
		priv := tempPrivateDir(t)
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_MODE": "sleep_ok", "FAKE_SESSION": "thr-obs-001",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000040", "cand-abc", "approved"),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseReviewRequest(work, priv, "alpha", "op-000040", "cand-abc", "review", "", parent)
		runner := process.New()
		res, err := Run(context.Background(), runner, cfg, req, caps, func(string) error {
			return fmt.Errorf("durable write failed")
		})
		if err != nil {
			t.Fatal(err)
		}
		if res.ErrorKind != KindCancelled || !res.Cancelled {
			t.Fatalf("observer failure must cancel: %+v", res)
		}
		if res.Cleanup != "confirmed" {
			t.Fatalf("cancel must carry cleanup proof: %+v", res)
		}
		if runner.Fenced() {
			t.Fatalf("confirmed cancel must not fence")
		}
	})

	t.Run("missing and mismatched threads", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)

		cfgMiss := baseConfig(fake, map[string]string{"FAKE_MODE": "missing_thread"})
		req := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000050", "cand-abc", "review", "", parent)
		res, _ := Run(context.Background(), process.New(), cfgMiss, req, caps, nil)
		if res.ErrorKind != KindProtocol || !strings.Contains(res.Detail, "missing required session") {
			t.Fatalf("missing thread must fail: %+v", res)
		}

		cfgConf := baseConfig(fake, map[string]string{"FAKE_MODE": "conflicting", "FAKE_FINAL": validReviewVerdict("alpha", "op-000051", "cand-abc", "approved")})
		req2 := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000051", "cand-abc", "review", "", parent)
		res2, _ := Run(context.Background(), process.New(), cfgConf, req2, caps, nil)
		if res2.ErrorKind != KindProtocol || !strings.Contains(res2.Detail, "conflicting") {
			t.Fatalf("conflicting threads must fail: %+v", res2)
		}

		cfgMis := baseConfig(fake, map[string]string{
			"FAKE_MODE": "mismatched", "FAKE_SESSION": "thr-other",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000052", "cand-abc", "approved"),
		})
		req3 := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000052", "cand-abc", "review", "thr-want", parent)
		var observed []string
		res3, _ := Run(context.Background(), process.New(), cfgMis, req3, caps, func(id string) error {
			observed = append(observed, id)
			return nil
		})
		if res3.ErrorKind != KindProtocol || !strings.Contains(res3.Detail, "does not match") {
			t.Fatalf("mismatched resume must fail: %+v", res3)
		}
		if len(observed) != 0 {
			t.Fatalf("mismatching stream must not invoke observer: %v", observed)
		}
	})

	t.Run("malformed and oversized frames", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)

		cfgMal := baseConfig(fake, map[string]string{"FAKE_MODE": "malformed"})
		req := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000060", "cand-abc", "review", "", parent)
		res, _ := Run(context.Background(), process.New(), cfgMal, req, caps, nil)
		if res.ErrorKind != KindTransport {
			t.Fatalf("malformed must fail transport: %+v", res)
		}

		cfgBig := baseConfig(fake, map[string]string{"FAKE_MODE": "oversized"})
		req2 := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000061", "cand-abc", "review", "", parent)
		res2, _ := Run(context.Background(), process.New(), cfgBig, req2, caps, nil)
		if res2.ErrorKind != KindTransport || !strings.Contains(res2.Detail, "output-limit") {
			t.Fatalf("oversized must fail limit: %+v", res2)
		}

		cfgStrict := baseConfig(fake, map[string]string{"FAKE_MODE": "prose_stdout", "FAKE_SESSION": "thr-strict-001"})
		req3 := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000062", "cand-abc", "review", "", parent)
		res3, _ := Run(context.Background(), process.New(), cfgStrict, req3, caps, nil)
		if res3.ErrorKind != KindTransport || !strings.Contains(res3.Detail, "strict") {
			t.Fatalf("non-JSON stdout must fail strict transport: %+v", res3)
		}
	})

	t.Run("terminal errors take precedence", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)

		cfgQ := baseConfig(fake, map[string]string{
			"FAKE_MODE": "terminal_quota", "FAKE_SESSION": "thr-q-001",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000070", "cand-abc", "approved"),
		})
		req := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000070", "cand-abc", "review", "", parent)
		res, _ := Run(context.Background(), process.New(), cfgQ, req, caps, nil)
		if res.ErrorKind != KindQuota {
			t.Fatalf("quota terminal must classify quota: %+v", res)
		}

		cfgP := baseConfig(fake, map[string]string{"FAKE_MODE": "terminal_provider", "FAKE_SESSION": "thr-p-001"})
		req2 := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000071", "cand-abc", "review", "", parent)
		res2, _ := Run(context.Background(), process.New(), cfgP, req2, caps, nil)
		if res2.ErrorKind != KindProvider {
			t.Fatalf("provider terminal must classify provider: %+v", res2)
		}

		cfgPerm := baseConfig(fake, map[string]string{"FAKE_MODE": "terminal_permission", "FAKE_SESSION": "thr-perm-001"})
		req3 := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000072", "cand-abc", "review", "", parent)
		res3, _ := Run(context.Background(), process.New(), cfgPerm, req3, caps, nil)
		if res3.ErrorKind != KindPermission {
			t.Fatalf("permission terminal must classify: %+v", res3)
		}

		cfgGen := baseConfig(fake, map[string]string{"FAKE_MODE": "terminal_generic", "FAKE_SESSION": "thr-gen-001"})
		req4 := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000073", "cand-abc", "review", "", parent)
		res4, _ := Run(context.Background(), process.New(), cfgGen, req4, caps, nil)
		if res4.ErrorKind != KindProtocol {
			t.Fatalf("generic terminal must be protocol: %+v", res4)
		}
	})

	t.Run("nonzero and stderr prose", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)

		cfgNZ := baseConfig(fake, map[string]string{"FAKE_MODE": "nonzero", "FAKE_SESSION": "thr-nz-001"})
		req := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000080", "cand-abc", "review", "", parent)
		res, _ := Run(context.Background(), process.New(), cfgNZ, req, caps, nil)
		if res.ErrorKind == KindOK || res.ExitCode != 2 {
			t.Fatalf("nonzero must not succeed: %+v", res)
		}
		if res.Cleanup != "confirmed" {
			t.Fatalf("nonzero must carry cleanup: %+v", res)
		}

		cfgSP := baseConfig(fake, map[string]string{"FAKE_MODE": "stderr_permission", "FAKE_SESSION": "thr-sp-001"})
		req2 := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000081", "cand-abc", "review", "", parent)
		res2, _ := Run(context.Background(), process.New(), cfgSP, req2, caps, nil)
		if res2.ErrorKind != KindPermission {
			t.Fatalf("stderr permission must classify: %+v", res2)
		}

		// Stderr quota prose alone must never trigger provider/quota hold.
		cfgQErr := baseConfig(fake, map[string]string{"FAKE_MODE": "quota_stderr_only", "FAKE_SESSION": "thr-qe-001"})
		req3 := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000082", "cand-abc", "review", "", parent)
		res3, _ := Run(context.Background(), process.New(), cfgQErr, req3, caps, nil)
		if res3.ErrorKind == KindQuota || res3.ErrorKind == KindProvider {
			t.Fatalf("stderr prose must not trigger quota/provider: %+v", res3)
		}
		if res3.ErrorKind != KindInvocation {
			t.Fatalf("stderr-only quota with nonzero must be invocation: %+v", res3)
		}
	})

	t.Run("stale and symlink final output", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)

		// Stale: pre-create final file, fake does not overwrite.
		priv := tempPrivateDir(t)
		opID := "op-000090"
		stalePath := FinalPath(priv, opID)
		if err := os.WriteFile(stalePath, []byte(validReviewVerdict("alpha", opID, "cand-abc", "approved")), 0o600); err != nil {
			t.Fatal(err)
		}
		old := time.Now().Add(-2 * time.Hour)
		if err := os.Chtimes(stalePath, old, old); err != nil {
			t.Fatal(err)
		}
		cfg := baseConfig(fake, map[string]string{"FAKE_MODE": "no_final", "FAKE_SESSION": "thr-stale-001"})
		req := baseReviewRequest(work, priv, "alpha", opID, "cand-abc", "review", "", parent)
		// Ensure fake does not overwrite: FAKE_FINAL empty.
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindProtocol || !strings.Contains(res.Detail, "stale") {
			t.Fatalf("stale final must be rejected: %+v", res)
		}

		// Symlink: pre-create symlink at final path.
		priv2 := tempPrivateDir(t)
		op2 := "op-000091"
		linkPath := FinalPath(priv2, op2)
		target := filepath.Join(t.TempDir(), "target.json")
		if err := os.WriteFile(target, []byte(validReviewVerdict("alpha", op2, "cand-abc", "approved")), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, linkPath); err != nil {
			t.Fatal(err)
		}
		cfg2 := baseConfig(fake, map[string]string{
			"FAKE_MODE": "ok", "FAKE_SESSION": "thr-sym-001",
			"FAKE_FINAL": validReviewVerdict("alpha", op2, "cand-abc", "approved"),
		})
		req2 := baseReviewRequest(work, priv2, "alpha", op2, "cand-abc", "review", "", parent)
		res2, _ := Run(context.Background(), process.New(), cfg2, req2, caps, nil)
		if res2.ErrorKind != KindProtocol || !strings.Contains(res2.Detail, "symlink") {
			t.Fatalf("symlink final must be rejected: %+v", res2)
		}
	})

	t.Run("fresh file with rounded timestamp reaches validation", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)

		// Fresh single-use output whose mtime is coarsely rounded down
		// (backdated by the fake to year 2000). Must still reach candidate
		// validation because freshness is by construction, not by mtime.
		priv := tempPrivateDir(t)
		opID := "op-000092"
		cfg := baseConfig(fake, map[string]string{
			"FAKE_MODE": "rounded_mtime", "FAKE_SESSION": "thr-round-001",
			"FAKE_FINAL": validReviewVerdict("alpha", opID, "cand-abc", "approved"),
		})
		req := baseReviewRequest(work, priv, "alpha", opID, "cand-abc", "review", "", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindOK || res.Verdict != "approved" {
			t.Fatalf("rounded-mtime fresh final must validate: %+v", res)
		}
		fi, err := os.Stat(FinalPath(priv, opID))
		if err != nil {
			t.Fatalf("fresh final missing: %v", err)
		}
		if !fi.ModTime().Before(time.Now().Add(-time.Hour)) {
			t.Fatalf("rounded-mtime fixture did not backdate: mtime=%v", fi.ModTime())
		}
	})

	t.Run("preexisting file rejected even with newer timestamp", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)

		// Preexisting output with a newer mtime (future) that the old
		// mtime comparison would have accepted. Must be rejected because
		// the single-use path was not fresh, without launching the child.
		priv := tempPrivateDir(t)
		opID := "op-000093"
		prePath := FinalPath(priv, opID)
		if err := os.WriteFile(prePath, []byte(validReviewVerdict("alpha", opID, "cand-abc", "approved")), 0o600); err != nil {
			t.Fatal(err)
		}
		future := time.Now().Add(2 * time.Hour)
		if err := os.Chtimes(prePath, future, future); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(t.TempDir(), "paid")
		cfg := baseConfig(fake, map[string]string{
			"FAKE_MODE": "no_final", "FAKE_SESSION": "thr-pre-001",
			"FAKE_PAID_MARKER": marker,
		})
		req := baseReviewRequest(work, priv, "alpha", opID, "cand-abc", "review", "", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindProtocol || !strings.Contains(res.Detail, "preexists") {
			t.Fatalf("preexisting final with newer mtime must be rejected: %+v", res)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("preexisting final must be rejected before launch")
		}
	})

	t.Run("candidate binding", func(t *testing.T) {
		work := t.TempDir()
		priv := tempPrivateDir(t)
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_SESSION": "thr-bind-001",
			"FAKE_FINAL":   validReviewVerdict("alpha", "op-000100", "cand-WRONG", "approved"),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseReviewRequest(work, priv, "alpha", "op-000100", "cand-abc", "review", "", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindProtocol || !strings.Contains(res.Detail, "candidate_commit") {
			t.Fatalf("wrong candidate must fail binding: %+v", res)
		}
		// Unknown fields and trailing content fail.
		bad := `{"version":1,"task_id":"alpha","operation_id":"op-000101","candidate_commit":"cand-abc","verdict":"approved","summary":"s","block_reason":"","findings":[],"decisions":[],"correction_handoff":{"defects":"","affected_files":"","recommended_fixes":"","preservation_constraints":"","acceptance_criteria":"","regression_tests":""},"extra":1}`
		cfg2 := baseConfig(fake, map[string]string{"FAKE_SESSION": "thr-bind-002", "FAKE_FINAL": bad})
		req2 := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000101", "cand-abc", "review", "", parent)
		res2, _ := Run(context.Background(), process.New(), cfg2, req2, caps, nil)
		if res2.ErrorKind != KindProtocol {
			t.Fatalf("unknown field must fail: %+v", res2)
		}
	})

	t.Run("cumulative usage with and without cursor", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)

		// Fresh: zero baseline, delta equals observed.
		priv := tempPrivateDir(t)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_SESSION": "thr-use-001", "FAKE_INPUT": "120", "FAKE_CACHED_IN": "30",
			"FAKE_CACHE_WRITE": "10", "FAKE_OUTPUT": "25", "FAKE_REASONING": "7",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000110", "cand-abc", "approved"),
		})
		req := baseReviewRequest(work, priv, "alpha", "op-000110", "cand-abc", "review", "", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindOK {
			t.Fatalf("fresh usage = %+v", res)
		}
		if res.Usage.InputTokens == nil || *res.Usage.InputTokens != 120 {
			t.Fatalf("fresh input delta = %+v", res.Usage)
		}
		if res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 25 {
			t.Fatalf("fresh output delta = %+v", res.Usage)
		}
		// Cached is read+write.
		if res.Usage.CachedTokens == nil || *res.Usage.CachedTokens != 40 {
			t.Fatalf("fresh cached delta = %+v", res.Usage)
		}
		if res.Usage.Incomplete {
			t.Fatalf("fresh complete usage must not be incomplete: %+v", res.Usage)
		}

		// Resumed with cursor: delta = observed - baseline.
		priv2 := tempPrivateDir(t)
		baseIn, baseOut, baseCached, baseReason := int64(100), int64(20), int64(30), int64(5)
		cfg2 := baseConfig(fake, map[string]string{
			"FAKE_SESSION": "thr-use-002", "FAKE_INPUT": "150", "FAKE_CACHED_IN": "50",
			"FAKE_CACHE_WRITE": "10", "FAKE_OUTPUT": "35", "FAKE_REASONING": "9",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000111", "cand-abc", "approved"),
		})
		req2 := baseReviewRequest(work, priv2, "alpha", "op-000111", "cand-abc", "review", "thr-use-002", parent)
		req2.Baseline = &Usage{InputTokens: &baseIn, OutputTokens: &baseOut, CachedTokens: &baseCached, ReasoningTokens: &baseReason}
		res2, _ := Run(context.Background(), process.New(), cfg2, req2, caps, nil)
		if res2.ErrorKind != KindOK {
			t.Fatalf("resumed usage = %+v", res2)
		}
		if res2.Usage.InputTokens == nil || *res2.Usage.InputTokens != 50 {
			t.Fatalf("resumed input delta want 50, got %+v", res2.Usage)
		}
		if res2.Usage.OutputTokens == nil || *res2.Usage.OutputTokens != 15 {
			t.Fatalf("resumed output delta want 15, got %+v", res2.Usage)
		}

		// Resumed without cursor yields unknown usage.
		priv3 := tempPrivateDir(t)
		cfg3 := baseConfig(fake, map[string]string{
			"FAKE_SESSION": "thr-use-003", "FAKE_FINAL": validReviewVerdict("alpha", "op-000112", "cand-abc", "approved"),
		})
		req3 := baseReviewRequest(work, priv3, "alpha", "op-000112", "cand-abc", "review", "thr-use-003", parent)
		res3, _ := Run(context.Background(), process.New(), cfg3, req3, caps, nil)
		if res3.ErrorKind != KindOK {
			t.Fatalf("resumed without cursor must keep verdict: %+v", res3)
		}
		if !res3.Usage.Incomplete || res3.Usage.InputTokens != nil {
			t.Fatalf("resumed without cursor must be unknown: %+v", res3.Usage)
		}

		// Regressing counters yield incomplete.
		priv4 := tempPrivateDir(t)
		bigIn, bigOut := int64(1000), int64(500)
		cfg4 := baseConfig(fake, map[string]string{
			"FAKE_MODE": "regressive", "FAKE_SESSION": "thr-use-004",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000113", "cand-abc", "approved"),
		})
		req4 := baseReviewRequest(work, priv4, "alpha", "op-000113", "cand-abc", "review", "thr-use-004", parent)
		req4.Baseline = &Usage{InputTokens: &bigIn, OutputTokens: &bigOut}
		res4, _ := Run(context.Background(), process.New(), cfg4, req4, caps, nil)
		if res4.ErrorKind != KindOK {
			t.Fatalf("regressing must keep verdict: %+v", res4)
		}
		if !res4.Usage.Incomplete {
			t.Fatalf("regressing must be incomplete: %+v", res4.Usage)
		}
	})

	t.Run("typed quota signals", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)
		for _, tc := range []struct {
			mode string
			kind string
		}{
			{"terminal_quota", KindQuota},
			{"terminal_provider", KindProvider},
			{"terminal_permission", KindPermission},
		} {
			cfg := baseConfig(fake, map[string]string{"FAKE_MODE": tc.mode, "FAKE_SESSION": "thr-typed-001"})
			req := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000120", "cand-abc", "review", "", parent)
			res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
			if res.ErrorKind != tc.kind {
				t.Fatalf("mode %s want %s got %+v", tc.mode, tc.kind, res)
			}
		}
	})

	t.Run("cancellation carries cleanup", func(t *testing.T) {
		work := t.TempDir()
		priv := tempPrivateDir(t)
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_MODE": "sleep_ok", "FAKE_SESSION": "thr-cancel-001",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000130", "cand-abc", "approved"),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseReviewRequest(work, priv, "alpha", "op-000130", "cand-abc", "review", "", parent)
		req.Deadline = 400 * time.Millisecond
		runner := process.New()
		start := time.Now()
		res, _ := Run(context.Background(), runner, cfg, req, caps, nil)
		elapsed := time.Since(start)
		if res.ErrorKind != KindCancelled {
			t.Fatalf("deadline must cancel: %+v", res)
		}
		if res.Cleanup != "confirmed" {
			t.Fatalf("cancel must prove cleanup: %+v", res)
		}
		if elapsed > 15*time.Second {
			t.Fatalf("cancel cleanup exceeded bound: %v", elapsed)
		}
		if runner.Fenced() {
			t.Fatalf("confirmed cancel must not fence")
		}
	})

	t.Run("probes establish capabilities", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, nil)
		r := process.New()
		caps := mustPreflight(t, r, cfg, work, parent)
		if !caps.SupportsNoDaemon || !caps.SupportsJSON || !caps.SupportsResume || !caps.SupportsSchema || !caps.SupportsFinalFile || !caps.SupportsConfigOverride {
			t.Fatalf("capabilities not established: %+v", caps)
		}
		if caps.Version != PinnedVersion || caps.UnknownVersion || caps.Warning != "" {
			t.Fatalf("pinned version must not warn: %+v", caps)
		}
	})

	t.Run("unknown version warns", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{"FAKE_VERSION": "9.9.9"})
		r := process.New()
		version, warning, err := ProbeVersion(context.Background(), r, cfg, work, parent)
		if err != nil {
			t.Fatalf("unknown version probe: %v", err)
		}
		if version != "9.9.9" || warning == "" {
			t.Fatalf("unknown version must warn: version=%q warning=%q", version, warning)
		}
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		if !caps.UnknownVersion || caps.Warning == "" {
			t.Fatalf("preflight must propagate warning: %+v", caps)
		}
		if !caps.SupportsNoDaemon {
			t.Fatalf("unknown version must continue when capabilities hold: %+v", caps)
		}
	})

	t.Run("version output forms", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		const unparseable = "codex: unknown version (unparseable version output)"
		for _, tc := range []struct {
			name, stdout, stderr, version, warning string
		}{
			{name: "native", stdout: "codex-cli 0.172.0", stderr: "WARNING: could not create PATH aliases", version: PinnedVersion},
			{name: "bare", stdout: "0.172.0", version: PinnedVersion},
			{name: "legacy prefix and whitespace", stdout: "\tv0.172.0 \r", version: PinnedVersion},
			{name: "native prerelease", stdout: "codex-cli 0.172.1-beta.1+build", version: "0.172.1-beta.1+build", warning: "codex: unknown version 0.172.1-beta.1+build (baseline 0.172.0)"},
			{name: "unrelated prefix", stdout: "other-cli 0.172.0", warning: unparseable},
			{name: "ambiguous across streams", stdout: "codex-cli 0.172.0", stderr: "0.172.0", warning: unparseable},
			{name: "ambiguous on stdout", stdout: "codex-cli 0.172.0\n9.9.9", warning: unparseable},
		} {
			t.Run(tc.name, func(t *testing.T) {
				cfg := baseConfig(fake, map[string]string{"FAKE_VERSION": tc.stdout, "FAKE_VERSION_STDERR": tc.stderr})
				version, warning, err := ProbeVersion(context.Background(), process.New(), cfg, work, parent)
				if err != nil || version != tc.version || warning != tc.warning {
					t.Fatalf("ProbeVersion = (%q, %q, %v), want (%q, %q, nil)", version, warning, err, tc.version, tc.warning)
				}
			})
		}
	})

	t.Run("missing mandatory capability fails", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{"FAKE_ROOT_HELP": "help without daemon flag"})
		if _, err := Preflight(context.Background(), process.New(), cfg, work, parent); err == nil {
			t.Fatalf("missing no-daemon must fail preflight")
		}
		cfgJSON := baseConfig(fake, map[string]string{"FAKE_EXEC_HELP": "exec help without json"})
		if _, err := Preflight(context.Background(), process.New(), cfgJSON, work, parent); err == nil {
			t.Fatalf("missing json must fail preflight")
		}
	})

	t.Run("launch identity drift blocked", func(t *testing.T) {
		work := t.TempDir()
		priv := tempPrivateDir(t)
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, nil)
		cfg.EntrySHA256 = strings.Repeat("0", 64)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)
		req := baseReviewRequest(work, priv, "alpha", "op-000140", "cand-abc", "review", "", parent)
		if _, err := BuildSpec(cfg, req, SchemaPath(priv, req.OpID), FinalPath(priv, req.OpID)); err == nil {
			t.Fatalf("drifted executable must be rejected")
		}
		marker := filepath.Join(t.TempDir(), "paid")
		cfgPaid := cfg
		cfgPaid.Env = map[string]string{"FAKE_PAID_MARKER": marker}
		res, _ := Run(context.Background(), process.New(), cfgPaid, req, caps, nil)
		if res.ErrorKind != KindInvocation {
			t.Fatalf("drift must be invocation error: %+v", res)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("drift must not launch paid turn")
		}
	})

	t.Run("lead envelope validation", func(t *testing.T) {
		work := t.TempDir()
		priv := tempPrivateDir(t)
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_SESSION": "thr-lead-010",
			"FAKE_FINAL":   validDeveloperEnvelope("alpha", "op-000150", "ready"),
		})
		req := baseImplementRequest(work, priv, "alpha", "op-000150", "fix", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindOK || res.Outcome != "ready" {
			t.Fatalf("lead ready = %+v", res)
		}
		// Blocked envelope.
		priv2 := tempPrivateDir(t)
		cfg2 := baseConfig(fake, map[string]string{
			"FAKE_SESSION": "thr-lead-011",
			"FAKE_FINAL":   validDeveloperEnvelope("alpha", "op-000151", "blocked"),
		})
		req2 := baseImplementRequest(work, priv2, "alpha", "op-000151", "fix", parent)
		res2, _ := Run(context.Background(), process.New(), cfg2, req2, caps, nil)
		if res2.ErrorKind != KindOK || res2.Outcome != "blocked" {
			t.Fatalf("lead blocked = %+v", res2)
		}
	})

	t.Run("per-operation isolation", func(t *testing.T) {
		work1 := t.TempDir()
		priv1 := tempPrivateDir(t)
		work2 := t.TempDir()
		priv2 := tempPrivateDir(t)
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		cfg1 := baseConfig(fake, map[string]string{"FAKE_SESSION": "thr-iso-001", "FAKE_FINAL": validReviewVerdict("alpha", "op-000160", "cand-abc", "approved")})
		cfg2 := baseConfig(fake, map[string]string{"FAKE_SESSION": "thr-iso-002", "FAKE_FINAL": validReviewVerdict("alpha", "op-000161", "cand-abc", "blocked")})
		caps1 := mustPreflight(t, process.New(), cfg1, work1, parent)
		caps2 := mustPreflight(t, process.New(), cfg2, work2, parent)
		req1 := baseReviewRequest(work1, priv1, "alpha", "op-000160", "cand-abc", "first", "", parent)
		req2 := baseReviewRequest(work2, priv2, "alpha", "op-000161", "cand-abc", "second", "", parent)
		type outcome struct {
			res Result
			err error
		}
		ch1 := make(chan outcome, 1)
		ch2 := make(chan outcome, 1)
		r1 := process.New()
		r2 := process.New()
		go func() {
			res, err := Run(context.Background(), r1, cfg1, req1, caps1, nil)
			ch1 <- outcome{res, err}
		}()
		go func() {
			res, err := Run(context.Background(), r2, cfg2, req2, caps2, nil)
			ch2 <- outcome{res, err}
		}()
		o1 := <-ch1
		o2 := <-ch2
		if o1.err != nil || o2.err != nil {
			t.Fatalf("isolated runs err: %v %v", o1.err, o2.err)
		}
		if o1.res.ErrorKind != KindOK || o2.res.ErrorKind != KindOK {
			t.Fatalf("isolated turns = %+v %+v", o1.res, o2.res)
		}
		if o1.res.SessionID == o2.res.SessionID {
			t.Fatalf("operations must not share session state: %q", o1.res.SessionID)
		}
		if r1.Fenced() || r2.Fenced() {
			t.Fatalf("confirmed operations must not fence")
		}
	})

	t.Run("nonprivate directory blocks paid launch", func(t *testing.T) {
		work := t.TempDir()
		priv := tempPrivateDir(t)
		if err := os.Chmod(priv, 0o777); err != nil {
			t.Fatal(err)
		}
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)
		marker := filepath.Join(t.TempDir(), "paid")
		cfg := baseConfig(fake, map[string]string{
			"FAKE_SESSION":     "thr-priv-001",
			"FAKE_FINAL":       validReviewVerdict("alpha", "op-000170", "cand-abc", "approved"),
			"FAKE_PAID_MARKER": marker,
		})
		req := baseReviewRequest(work, priv, "alpha", "op-000170", "cand-abc", "review", "", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind == KindOK {
			t.Fatalf("nonprivate directory must not launch: %+v", res)
		}
		if !strings.Contains(res.Detail, "private") {
			t.Fatalf("nonprivate directory must report privacy: %+v", res)
		}
		if _, err := os.Stat(marker); !os.IsNotExist(err) {
			t.Fatalf("nonprivate directory must prevent paid launch")
		}
		if _, err := os.Stat(ClaimPath(priv, "op-000170")); !os.IsNotExist(err) {
			t.Fatalf("nonprivate directory must not establish a claim")
		}
	})

	t.Run("concurrent duplicate claims launch once", func(t *testing.T) {
		work := t.TempDir()
		priv := tempPrivateDir(t)
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)
		opID := "op-000171"
		final := validReviewVerdict("alpha", opID, "cand-abc", "approved")
		dump1 := filepath.Join(t.TempDir(), "args1")
		dump2 := filepath.Join(t.TempDir(), "args2")
		cfg1 := baseConfig(fake, map[string]string{
			"FAKE_DUMP_ARGS": dump1, "FAKE_SESSION": "thr-dup-001", "FAKE_FINAL": final,
		})
		cfg2 := baseConfig(fake, map[string]string{
			"FAKE_DUMP_ARGS": dump2, "FAKE_SESSION": "thr-dup-001", "FAKE_FINAL": final,
		})
		req1 := baseReviewRequest(work, priv, "alpha", opID, "cand-abc", "review", "", parent)
		req2 := baseReviewRequest(work, priv, "alpha", opID, "cand-abc", "review", "", parent)
		type outcome struct {
			res Result
		}
		ch1 := make(chan outcome, 1)
		ch2 := make(chan outcome, 1)
		start := make(chan struct{})
		go func() {
			<-start
			res, _ := Run(context.Background(), process.New(), cfg1, req1, caps, nil)
			ch1 <- outcome{res}
		}()
		go func() {
			<-start
			res, _ := Run(context.Background(), process.New(), cfg2, req2, caps, nil)
			ch2 <- outcome{res}
		}()
		close(start)
		o1 := <-ch1
		o2 := <-ch2
		okCount := 0
		dupCount := 0
		for _, o := range []outcome{o1, o2} {
			if o.res.ErrorKind == KindOK {
				okCount++
			} else if o.res.ErrorKind == KindProtocol && strings.Contains(o.res.Detail, "duplicate") {
				dupCount++
			} else {
				t.Fatalf("duplicate race must be ok or duplicate: %+v", o.res)
			}
		}
		if okCount != 1 || dupCount != 1 {
			t.Fatalf("concurrent claims must launch once: ok=%d dup=%d (%+v %+v)", okCount, dupCount, o1.res, o2.res)
		}
		_, err1 := os.Stat(dump1)
		_, err2 := os.Stat(dump2)
		launched := 0
		if err1 == nil {
			launched++
		}
		if err2 == nil {
			launched++
		}
		if launched != 1 {
			t.Fatalf("concurrent claims must launch exactly one child: dump1=%v dump2=%v", err1, err2)
		}
		// Sequential reuse of the same operation claim must also fail
		// without launching a second child.
		dump3 := filepath.Join(t.TempDir(), "args3")
		cfg3 := baseConfig(fake, map[string]string{
			"FAKE_DUMP_ARGS": dump3, "FAKE_SESSION": "thr-dup-001", "FAKE_FINAL": final,
		})
		req3 := baseReviewRequest(work, priv, "alpha", opID, "cand-abc", "review", "", parent)
		res3, _ := Run(context.Background(), process.New(), cfg3, req3, caps, nil)
		if res3.ErrorKind != KindProtocol || !strings.Contains(res3.Detail, "duplicate") {
			t.Fatalf("sequential reuse must be duplicate: %+v", res3)
		}
		if _, err := os.Stat(dump3); !os.IsNotExist(err) {
			t.Fatalf("sequential reuse must not launch a second child")
		}
	})

	t.Run("private directory allows paid launch", func(t *testing.T) {
		work := t.TempDir()
		priv := tempPrivateDir(t)
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)
		opID := "op-000172"
		cfg := baseConfig(fake, map[string]string{
			"FAKE_SESSION": "thr-ok-001",
			"FAKE_FINAL":   validReviewVerdict("alpha", opID, "cand-abc", "approved"),
		})
		req := baseReviewRequest(work, priv, "alpha", opID, "cand-abc", "review", "", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindOK || res.Verdict != "approved" {
			t.Fatalf("private directory must allow paid launch: %+v", res)
		}
		if res.Cleanup != "confirmed" {
			t.Fatalf("paid launch must carry cleanup proof: %+v", res)
		}
		fi, err := os.Lstat(ClaimPath(priv, opID))
		if err != nil || !fi.Mode().IsRegular() {
			t.Fatalf("claim must exist as a regular file: %v", err)
		}
		if fi.Mode().Perm()&0o077 != 0 {
			t.Fatalf("claim must not be group/other accessible: %v", fi.Mode())
		}
		if _, err := os.Stat(FinalPath(priv, opID)); err != nil {
			t.Fatalf("final file must exist after paid launch: %v", err)
		}
	})
}

func TestCodexSchemaFilesArePinned(t *testing.T) {
	// The embedded schemas must stay consistent with the protocol validation.
	var review any
	if err := json.Unmarshal([]byte(ReviewSchemaJSON), &review); err != nil {
		t.Fatalf("review schema is not JSON: %v", err)
	}
	var dev any
	if err := json.Unmarshal([]byte(DeveloperSchemaJSON), &dev); err != nil {
		t.Fatalf("developer schema is not JSON: %v", err)
	}
}

func TestCodexChangesRequestedIgnoresBlockReason(t *testing.T) {
	// This matches the sanitized MVP-14 Sol response shape: a valid correction
	// verdict and complete handoff, with extra prose in the otherwise unused
	// block_reason field.
	var payload map[string]any
	if err := json.Unmarshal([]byte(validReviewVerdict("alpha", "op-000201", "cand-abc", "changes_requested")), &payload); err != nil {
		t.Fatal(err)
	}
	payload["block_reason"] = "The blocking correction must be completed before approval."
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	verdict, _, blockReason, findings, _, handoff, err := validateReviewVerdict(raw, "alpha", "op-000201", "cand-abc", 1)
	if err != nil {
		t.Fatalf("valid changes_requested verdict was rejected: %v", err)
	}
	if verdict != "changes_requested" || blockReason != "" || len(findings) != 1 || handoff.Defects == "" {
		t.Fatalf("normalized verdict = %q, block reason %q, findings %+v, handoff %+v", verdict, blockReason, findings, handoff)
	}
}
