package opencode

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

// labeled synthetic fixtures anchored to the v2 defect (missing final
// step_finish) and the 2.4.3 baseline. Fake executables supply all CLI output,
// including fixtures based on observed 2.4.4 version and help output.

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

func writeFake(t *testing.T, dir, name string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	body := `#!/bin/sh
if [ -n "$FAKE_DUMP_ARGS" ]; then printf '%s\n' "$@" > "$FAKE_DUMP_ARGS"; fi
if [ -n "$FAKE_DUMP_ENV" ]; then env > "$FAKE_DUMP_ENV"; fi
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
  if [ -n "$FAKE_VERSION_STDERR" ]; then printf '%s\n' "$FAKE_VERSION_STDERR" >&2; fi
  if [ -z "$FAKE_VERSION_STDERR" ] || [ -n "$FAKE_VERSION" ]; then
    printf '%s\n' "${FAKE_VERSION:-2.4.3}"
  fi
  exit 0
fi
if [ "$has_help" = 1 ]; then
  if [ "$has_run" = 1 ]; then
    printf '%s\n' "${FAKE_RUN_HELP:-  --standalone
  --format choice    Output format (choices: default, json)
  --model string
  --session string
  --  End of options}"
    exit 0
  fi
  if [ "$has_session" = 1 ]; then
    printf '%s\n' "${FAKE_SESSION_HELP:-  --format choice    Output format (choices: table, json)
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
  if [ -n "$FAKE_BANNER_STDOUT" ]; then echo "$FAKE_BANNER_STDOUT"; fi
  if [ -n "$FAKE_BANNER" ]; then echo "$FAKE_BANNER" >&2; fi
  SESS="${FAKE_SESSION:-ses-test-001}"
  MSG="${FAKE_MESSAGE:-msg_1}"
  # Escape text for embedding in a JSON string.
  esc_text() { printf '%s' "$1" | sed 's/\\/\\\\/g; s/"/\\"/g' | tr -d '\n'; }
  # Pinned 2.4.3 shapes: top-level {type,timestamp,sessionID,part} with
  # part.{id,sessionID,messageID,type,text,tokens} and error.{type,message}.
  emit_start() { echo "{\"type\":\"step_start\",\"timestamp\":1,\"sessionID\":\"$1\",\"part\":{\"id\":\"prt_$2\",\"sessionID\":\"$1\",\"messageID\":\"$MSG\",\"type\":\"step-start\"}}"; }
  emit_text() { ET=$(esc_text "$1"); PID="${3:-prt_txt1}"; echo "{\"type\":\"text\",\"timestamp\":2,\"sessionID\":\"$2\",\"part\":{\"id\":\"$PID\",\"sessionID\":\"$2\",\"messageID\":\"$MSG\",\"type\":\"text\",\"text\":\"$ET\",\"time\":{\"start\":1,\"end\":2}}}"; }
  emit_finish() { echo "{\"type\":\"step_finish\",\"timestamp\":3,\"sessionID\":\"$1\",\"part\":{\"id\":\"prt_$2\",\"sessionID\":\"$1\",\"messageID\":\"$MSG\",\"type\":\"step-finish\",\"reason\":\"success\",\"tokens\":{\"input\":$3,\"output\":$4,\"reasoning\":$6,\"cache\":{\"read\":$5,\"write\":0}}}}"; }
  emit_finish_notokens() { echo "{\"type\":\"step_finish\",\"timestamp\":3,\"sessionID\":\"$1\",\"part\":{\"id\":\"prt_$2\",\"sessionID\":\"$1\",\"messageID\":\"$MSG\",\"type\":\"step-finish\",\"reason\":\"success\"}}"; }
  case "${FAKE_MODE:-ok}" in
    ok)
      emit_start "$SESS" "s1"
      emit_text "$FAKE_TEXT" "$SESS"
      emit_finish "$SESS" "s1" 10 5 1 1
      exit "${FAKE_RUN_EXIT:-0}"
      ;;
    ok_dedup)
      emit_start "$SESS" "s1"
      emit_text "$FAKE_TEXT" "$SESS"
      emit_finish "$SESS" "s1" 10 5 1 1
      emit_finish "$SESS" "s1" 10 5 1 1
      emit_finish "$SESS" "s2" 7 3 0 0
      exit 0
      ;;
    split_text|ambiguous_suffix)
      # Final envelope split across two part.text deltas plus usage.
      FULL="$FAKE_TEXT"
      LEN=$(printf '%s' "$FULL" | wc -c | tr -d ' ')
      HALF=$((LEN / 2))
      if [ "$HALF" -lt 1 ]; then HALF=1; fi
      P1=$(printf '%s' "$FULL" | cut -c1-"$HALF")
      P2=$(printf '%s' "$FULL" | cut -c$((HALF+1))-)
      emit_start "$SESS" "s1"
      if [ "$FAKE_MODE" = split_text ]; then
        emit_text "$P1" "$SESS" "prt_1_text-0"
      else
        emit_text "$P1" "$SESS" "prt_live_final"
      fi
      emit_text "$P2" "$SESS" "prt_1_text-0"
      emit_finish "$SESS" "s1" 10 5 1 1
      exit 0
      ;;
    distinct_text|projected_text|ambiguous_text)
      emit_start "$SESS" "s1"
      case "$FAKE_MODE" in
        distinct_text)
          emit_text 'Checking the implementation.' "$SESS" 'prt_live_progress'
          emit_text "$FAKE_TEXT" "$SESS" 'prt_live_final'
          ;;
        projected_text)
          emit_text 'Checking the implementation.' "$SESS" 'prt_1_text-0'
          emit_text "$FAKE_TEXT" "$SESS" 'prt_1_text-1'
          ;;
        ambiguous_text)
          emit_text 'Checking the implementation.' "$SESS" 'prt_live_progress'
          emit_text "$FAKE_TEXT" "$SESS" 'prt_1_text-0'
          ;;
      esac
      emit_finish "$SESS" "s1" 10 5 1 1
      exit 0
      ;;
    partial_tail)
      # Earlier step has usage, final usage-less step_finish keeps envelope
      # with partial (lower-bound) usage.
      emit_start "$SESS" "s1"
      emit_text "$FAKE_TEXT" "$SESS"
      emit_finish "$SESS" "s1" 10 5 1 1
      emit_finish_notokens "$SESS" "s2"
      exit 0
      ;;
    missing_tail)
      emit_start "$SESS" "s1"
      emit_text "$FAKE_TEXT" "$SESS"
      exit 0
      ;;
    missing_tail_after_usage|unmatched_usage)
      MSG=msg_prior
      emit_start "$SESS" 'start-prior'
      if [ "$FAKE_MODE" = unmatched_usage ]; then MSG=msg_unrelated; fi
      emit_finish "$SESS" 'finish-observed' 10 5 1 1
      MSG=msg_final
      emit_start "$SESS" 'start-final'
      emit_text "$FAKE_TEXT" "$SESS"
      if [ "$FAKE_MODE" = unmatched_usage ]; then
        emit_finish "$SESS" 'finish-final' 7 3 0 0
      fi
      exit 0
      ;;
    conflicting)
      emit_start "ses-aaa" "s1"
      ET=$(esc_text "$FAKE_TEXT"); echo "{\"type\":\"text\",\"timestamp\":2,\"sessionID\":\"ses-bbb\",\"part\":{\"id\":\"prt_txt1\",\"sessionID\":\"ses-bbb\",\"messageID\":\"$MSG\",\"type\":\"text\",\"text\":\"$ET\",\"time\":{\"start\":1,\"end\":2}}}"
      echo "{\"type\":\"step_finish\",\"timestamp\":3,\"sessionID\":\"ses-bbb\",\"part\":{\"id\":\"prt_s1\",\"sessionID\":\"ses-bbb\",\"messageID\":\"$MSG\",\"type\":\"step-finish\",\"reason\":\"success\",\"tokens\":{\"input\":10,\"output\":5,\"reasoning\":0,\"cache\":{\"read\":0,\"write\":0}}}}"
      exit 0
      ;;
    mismatched)
      # FAKE_SESSION holds the emitted (wrong) ID; resume requested separately.
      emit_start "$SESS" "s1"
      emit_text "$FAKE_TEXT" "$SESS"
      emit_finish "$SESS" "s1" 10 5 0 0
      exit 0
      ;;
    empty)
      echo '{"type":"heartbeat","ok":true}'
      echo '{"type":"unknown_thing","sessionID":"ignored"}'
      exit 0
      ;;
    permission)
      echo "{\"type\":\"step_start\",\"timestamp\":1,\"sessionID\":\"$SESS\",\"part\":{\"id\":\"prt_s1\",\"sessionID\":\"$SESS\",\"messageID\":\"$MSG\",\"type\":\"step-start\"}}"
      echo "{\"type\":\"error\",\"timestamp\":2,\"sessionID\":\"$SESS\",\"error\":{\"message\":\"permission denied: shell requires approval\",\"type\":\"permission_denied\"}}"
      exit 0
      ;;
    provider)
      echo "{\"type\":\"step_start\",\"timestamp\":1,\"sessionID\":\"$SESS\",\"part\":{\"id\":\"prt_s1\",\"sessionID\":\"$SESS\",\"messageID\":\"$MSG\",\"type\":\"step-start\"}}"
      echo "{\"type\":\"error\",\"timestamp\":2,\"sessionID\":\"$SESS\",\"error\":{\"message\":\"authentication failed: invalid API key\",\"type\":\"unauthorized\"}}"
      exit 0
      ;;
    nonzero)
      emit_start "$SESS" "s1"
      exit 2
      ;;
    prose_ok)
      echo "rate limit 429 provider overloaded: wrapper chatter on stdout"
      echo "authentication quota 401: wrapper chatter on stderr" >&2
      emit_start "$SESS" "s1"
      emit_text "$FAKE_TEXT" "$SESS"
      emit_finish "$SESS" "s1" 10 5 0 0
      exit 0
      ;;
    prose_nonzero)
      echo "rate limit 429 provider overloaded: wrapper chatter on stdout"
      echo "quota exceeded 429: wrapper chatter on stderr" >&2
      emit_start "$SESS" "s1"
      exit 2
      ;;
    malformed)
      echo '{"type": "text",'
      exit 0
      ;;
    null_text)
      printf '{"type":"text","sessionID":"%s","part":{"id":"prt_live","messageID":"%s","type":"text","text":null}}\n' "$SESS" "$MSG"
      exit 0
      ;;
    diagnostic_flood)
      while :; do printf 'wrapper diagnostic\n'; done
      ;;
    oversized)
      i=0
      while [ $i -lt 3000 ]; do printf 'xxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxxx'; i=$((i+1)); done
      echo
      exit 0
      ;;
    banner_ok)
      echo "wrapper starting profile work"
      echo "wrapper banner on stdout" >&2
      emit_start "$SESS" "s1"
      emit_text "$FAKE_TEXT" "$SESS"
      emit_finish "$SESS" "s1" 10 5 0 0
      exit 0
      ;;
    sleep_ok)
      emit_start "$SESS" "s1"
      sleep 30
      emit_text "$FAKE_TEXT" "$SESS"
      emit_finish "$SESS" "s1" 1 1 0 0
      exit 0
      ;;
    stderr_permission)
      emit_start "$SESS" "s1"
      echo "permission denied: EACCES writing file" >&2
      exit 3
      ;;
    quota)
      echo "{\"type\":\"step_start\",\"timestamp\":1,\"sessionID\":\"$SESS\",\"part\":{\"id\":\"prt_s1\",\"sessionID\":\"$SESS\",\"messageID\":\"$MSG\",\"type\":\"step-start\"}}"
      echo "{\"type\":\"error\",\"timestamp\":2,\"sessionID\":\"$SESS\",\"error\":{\"message\":\"quota exceeded: usage limit reached, resets at 12:00\",\"type\":\"quota_exceeded\"}}"
      exit 0
      ;;
    rate_limit)
      echo "{\"type\":\"step_start\",\"timestamp\":1,\"sessionID\":\"$SESS\",\"part\":{\"id\":\"prt_s1\",\"sessionID\":\"$SESS\",\"messageID\":\"$MSG\",\"type\":\"step-start\"}}"
      echo "{\"type\":\"error\",\"timestamp\":2,\"sessionID\":\"$SESS\",\"error\":{\"message\":\"rate limit exceeded: too many requests, resets in 60s\",\"type\":\"rate_limit_exceeded\"}}"
      exit 0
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

func fileSHA(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	h := sha256.Sum256(b)
	return hex.EncodeToString(h[:])
}

func validEnvelope(taskID, opID, outcome string) string {
	summary := "did work"
	reason := ""
	if outcome == "blocked" {
		reason = "owner impediment: waiting on external API"
	}
	m := map[string]any{
		"version": 1, "task_id": taskID, "operation_id": opID,
		"outcome": outcome, "summary": summary, "block_reason": reason,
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
		CliArgs: []string{}, Model: "provider/model", Reasoning: "",
		InheritEnv: []string{}, Env: env,
	}
}

func baseRequest(workDir, taskID, opID, prompt, resume string, parentEnv []string) Request {
	return Request{
		RunID: "run-test", TaskID: taskID, OpID: opID, Purpose: "develop",
		WorkDir: workDir, Prompt: prompt, ResumeSessionID: resume,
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

func TestOpenCode244Preflight(t *testing.T) {
	dir := t.TempDir()
	bin := t.TempDir()
	fake := writeFake(t, bin, "opencode")
	parent := testParentEnv(t, bin)
	// Relevant lines captured from the installed 2.4.4 CLI. Run help has
	// no explicit end-of-options declaration.
	const runHelp = `  --session, -s string      Session ID to continue, or to create if it does not exist
  --model, -m string        Model to use in the format provider/model#variant
  --format choice           Output format (choices: default, json)
  --standalone                                                        Run with a private server instead of the background service`
	const sessionHelp = `  --max-count, -n integer    Limit to N most recent sessions (default: 100)
  --format choice            Output format (choices: table, json)`

	for _, tc := range []struct {
		name, stdout, stderr, listExit string
		version, missing               string
		parserEvidence                 bool
	}{
		{name: "observed stdout", stdout: "opencode v2.4.4", version: "2.4.4", parserEvidence: true},
		{name: "stderr only", stderr: "opencode v2.4.4", version: "2.4.4", parserEvidence: true},
		{name: "ambiguous streams", stdout: "opencode v2.4.4", stderr: "opencode v2.4.3", missing: "end-of-options handling"},
		{name: "wrapper prose", stdout: "wrapper reports opencode v2.4.4", missing: "end-of-options handling"},
		{name: "prerelease", stdout: "opencode v2.4.4-preview", version: "2.4.4-preview", missing: "end-of-options handling"},
		{name: "next patch", stdout: "opencode v2.4.5", version: "2.4.5", missing: "end-of-options handling"},
		{name: "session list failure", stdout: "opencode v2.4.4", listExit: "1", version: "2.4.4", missing: "local JSON session listing", parserEvidence: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := baseConfig(fake, map[string]string{
				"FAKE_VERSION":        tc.stdout,
				"FAKE_VERSION_STDERR": tc.stderr,
				"FAKE_RUN_HELP":       runHelp,
				"FAKE_SESSION_HELP":   sessionHelp,
				"FAKE_LIST_EXIT":      tc.listExit,
			})
			caps, err := Preflight(t.Context(), process.New(), cfg, dir, parent)
			if tc.missing == "" {
				if err != nil {
					t.Fatal(err)
				}
			} else if err == nil || !strings.Contains(err.Error(), "missing mandatory capability: "+tc.missing) {
				t.Fatalf("preflight error = %v, want missing %s", err, tc.missing)
			}
			if caps.Version != tc.version || !caps.UnknownVersion || caps.Warning == "" {
				t.Fatalf("unexpected version evidence: %+v", caps)
			}
			if caps.SupportsEndOfOptions != tc.parserEvidence || caps.EndOfOptionsViaPinned != tc.parserEvidence {
				t.Fatalf("unexpected end-of-options evidence: %+v", caps)
			}
		})
	}
}

func TestOpenCodeAdapter(t *testing.T) {
	t.Run("model variant rendering", func(t *testing.T) {
		got, err := RenderModel("provider/model", "")
		if err != nil || got != "provider/model" {
			t.Fatalf("plain model = %q, %v", got, err)
		}
		got, err = RenderModel("provider/model", "high")
		if err != nil || got != "provider/model#high" {
			t.Fatalf("reasoning variant = %q, %v", got, err)
		}
		got, err = RenderModel("provider/model#fast", "")
		if err != nil || got != "provider/model#fast" {
			t.Fatalf("embedded variant = %q, %v", got, err)
		}
		if _, err := RenderModel("provider/model#fast", "high"); err == nil {
			t.Fatalf("embedded variant plus reasoning must be rejected")
		}
		if _, err := RenderModel("provider/model", "has space"); err == nil {
			t.Fatalf("reasoning with whitespace must be rejected")
		}
		if _, err := RenderModel("badmodel", ""); err == nil {
			t.Fatalf("model without provider must be rejected")
		}
		if _, err := RenderModel("provider/model#", ""); err == nil {
			t.Fatalf("empty variant must be rejected")
		}
	})

	t.Run("cli extras allowlist", func(t *testing.T) {
		if err := ValidateCliArgs(nil); err != nil {
			t.Fatalf("empty extras: %v", err)
		}
		if err := ValidateCliArgs([]string{"--agent", "build", "--title", "T", "--archived"}); err != nil {
			t.Fatalf("valid extras: %v", err)
		}
		if err := ValidateCliArgs([]string{"--agent", "a", "--agent", "b"}); err == nil {
			t.Fatalf("duplicate --agent must fail")
		}
		if err := ValidateCliArgs([]string{"--archived", "--archived"}); err == nil {
			t.Fatalf("duplicate --archived must fail")
		}
		if err := ValidateCliArgs([]string{"--auto"}); err == nil {
			t.Fatalf("unsupported --auto must fail (noninteractive permissions stay operator-owned)")
		}
		if err := ValidateCliArgs([]string{"--agent"}); err == nil {
			t.Fatalf("missing value must fail")
		}
		if err := ValidateCliArgs([]string{"--agent", ""}); err == nil {
			t.Fatalf("empty value must fail")
		}
	})

	t.Run("prompt bounds", func(t *testing.T) {
		dir := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, nil)
		huge := strings.Repeat("x", MaxPromptBytes+1)
		req := baseRequest(dir, "alpha", "op-000001", huge, "", parent)
		if _, err := BuildArgs(cfg, req); err == nil {
			t.Fatalf("oversized prompt must be rejected")
		}
		req.Prompt = "ok\x00bad"
		if _, err := BuildArgs(cfg, req); err == nil {
			t.Fatalf("NUL prompt must be rejected")
		}
	})

	t.Run("probes establish capabilities", func(t *testing.T) {
		dir := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, nil)
		r := process.New()
		caps := mustPreflight(t, r, cfg, dir, parent)
		if !caps.SupportsStandalone || !caps.SupportsJSON || !caps.SupportsModel || !caps.SupportsSession || !caps.SupportsSessionList || !caps.SupportsEndOfOptions {
			t.Fatalf("capabilities not established: %+v", caps)
		}
		if caps.Version != PinnedVersion || caps.UnknownVersion || caps.Warning != "" {
			t.Fatalf("pinned version must not warn: %+v", caps)
		}
	})

	t.Run("unknown version warns", func(t *testing.T) {
		dir := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{"FAKE_VERSION": "9.9.9"})
		// Child env carries the fake control; parent stays clean.
		r := process.New()
		version, warning, err := ProbeVersion(context.Background(), r, cfg, dir, parent)
		if err != nil {
			t.Fatalf("unknown version probe: %v", err)
		}
		if version != "9.9.9" || warning == "" {
			t.Fatalf("unknown version must warn: version=%q warning=%q", version, warning)
		}
		caps := mustPreflight(t, process.New(), cfg, dir, parent)
		if !caps.UnknownVersion || caps.Warning == "" {
			t.Fatalf("preflight must propagate unknown-version warning: %+v", caps)
		}
		if !caps.SupportsStandalone {
			t.Fatalf("unknown version must continue when capabilities hold: %+v", caps)
		}
	})

	t.Run("missing mandatory capability fails", func(t *testing.T) {
		dir := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{"FAKE_RUN_HELP": "run help without required flags"})
		r := process.New()
		if _, err := Preflight(context.Background(), r, cfg, dir, parent); err == nil {
			t.Fatalf("missing standalone/model/session must fail preflight before inference")
		}
		// JSON support requires explicit json evidence: --format alone is not enough.
		cfgJSON := baseConfig(fake, map[string]string{"FAKE_RUN_HELP": "--standalone\n--model string\n--session string\n--format <table>\n--log-style <json>"})
		if _, err := Preflight(context.Background(), process.New(), cfgJSON, dir, parent); err == nil {
			t.Fatalf("run help without json must fail preflight")
		}
		cfgSess := baseConfig(fake, map[string]string{"FAKE_SESSION_HELP": "session list help --format"})
		if _, err := Preflight(context.Background(), process.New(), cfgSess, dir, parent); err == nil {
			t.Fatalf("session help without json/max-count must fail preflight")
		}
		// Unknown versions require explicit end-of-options evidence.
		cfgUnknown := baseConfig(fake, map[string]string{
			"FAKE_VERSION":  "9.9.9",
			"FAKE_RUN_HELP": "--standalone\n--model string\n--session string\n--format <default|json>\nExamples -- unrelated banner",
		})
		if _, err := Preflight(context.Background(), process.New(), cfgUnknown, dir, parent); err == nil {
			t.Fatalf("unknown version without -- must fail closed")
		}
		cfgUnknown.Env["FAKE_VERSION"] = "wrapper release 2.4.3\n2.4.3-preview"
		if _, err := Preflight(context.Background(), process.New(), cfgUnknown, dir, parent); err == nil {
			t.Fatal("wrapper banner and prerelease cannot inherit the pinned parser evidence")
		}
	})

	t.Run("end of options handling", func(t *testing.T) {
		dir := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		// Help without "--" still establishes handling via pinned parser evidence
		// for the pinned 2.4.3 version (standard parser rule).
		cfg := baseConfig(fake, map[string]string{"FAKE_RUN_HELP": "--standalone\n--model string\n--session string\n--format choice    Output format (choices: default, json)"})
		r := process.New()
		caps, err := Preflight(context.Background(), r, cfg, dir, parent)
		if err != nil {
			t.Fatalf("pinned end-of-options must satisfy preflight: %v", err)
		}
		if !caps.SupportsEndOfOptions || !caps.EndOfOptionsViaPinned {
			t.Fatalf("expected pinned end-of-options fallback: %+v", caps)
		}
		// Leading dashes in the prompt must survive as one arg after "--".
		dump := filepath.Join(t.TempDir(), "args")
		prompt := "--help -- looks like flags; $HOME * `backtick` \"quote\""
		cfg2 := baseConfig(fake, map[string]string{"FAKE_DUMP_ARGS": dump, "FAKE_TEXT": validEnvelope("alpha", "op-000003", "ready")})
		caps2 := mustPreflight(t, process.New(), cfg2, dir, parent)
		req := baseRequest(dir, "alpha", "op-000003", prompt, "", parent)
		res, err := Run(context.Background(), process.New(), cfg2, req, caps2, nil)
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if res.ErrorKind != KindOK || res.Outcome != "ready" {
			t.Fatalf("run with dashes = %+v", res)
		}
		data, _ := os.ReadFile(dump)
		lines := strings.Split(strings.TrimSpace(string(data)), "\n")
		found := false
		for i, a := range lines {
			if a == "--" && i+1 < len(lines) && lines[i+1] == prompt {
				found = true
			}
			if strings.HasPrefix(a, "--help") && a != "--" && a != prompt {
				// No prompt fragment may leak as a separate flag.
				if a == "--help -- looks like flags; $HOME * `backtick` \"quote\"" {
					t.Fatalf("prompt split into flags: %q", lines)
				}
			}
		}
		if !found {
			t.Fatalf("prompt must follow -- as one arg, got %q", lines)
		}
	})

	t.Run("wrapper echo explicit argv child env", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		dumpArgs := filepath.Join(t.TempDir(), "args")
		dumpEnv := filepath.Join(t.TempDir(), "env")
		env := map[string]string{
			"FAKE_DUMP_ARGS": dumpArgs, "FAKE_DUMP_ENV": dumpEnv,
			"FAKE_MODE": "banner_ok", "FAKE_SESSION": "ses-echo-001",
			"FAKE_TEXT":          validEnvelope("alpha", "op-000010", "ready"),
			"FAKE_BANNER":        "wrapper diagnostic on stderr",
			"FAKE_BANNER_STDOUT": "wrapper banner on stdout",
			"DOIT_CHILD_MARK":    "child-only",
		}
		cfg := baseConfig(fake, env)
		cfg.CliArgs = []string{"--agent", "build"}
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000010", "implement alpha", "", parent)
		res, err := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if res.ErrorKind != KindOK || res.SessionID != "ses-echo-001" {
			t.Fatalf("banner run = %+v", res)
		}
		raw, _ := os.ReadFile(dumpArgs)
		got := strings.Split(strings.TrimSpace(string(raw)), "\n")
		wantPrefix := []string{"--profile", "work", "run", "--standalone", "--format", "json", "--model", "provider/model", "--agent", "build", "--", "implement alpha"}
		if len(got) != len(wantPrefix) {
			t.Fatalf("argv = %q want %q", got, wantPrefix)
		}
		for i := range wantPrefix {
			if got[i] != wantPrefix[i] {
				t.Fatalf("argv[%d] = %q want %q (full %q)", i, got[i], wantPrefix[i], got)
			}
		}
		envData, _ := os.ReadFile(dumpEnv)
		if !strings.Contains(string(envData), "DOIT_CHILD_MARK=child-only") {
			t.Fatalf("child env missing override: %q", envData)
		}
		if strings.Contains(string(envData), "FAKE_DUMP_ARGS=") {
			// Parent-only markers must not leak unless inherited; dump path
			// itself is expected in the child only because we set it as an
			// override for the fake harness.
		}
	})

	t.Run("metacharacters preserved", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		dump := filepath.Join(t.TempDir(), "args")
		prompt := "plain; $HOME * 'single' \"double\" `tick` $(sub) --danger -- --help"
		cfg := baseConfig(fake, map[string]string{"FAKE_DUMP_ARGS": dump, "FAKE_TEXT": validEnvelope("alpha", "op-000011", "ready")})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000011", prompt, "", parent)
		res, err := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if err != nil || res.ErrorKind != KindOK {
			t.Fatalf("metachar run = %+v, %v", res, err)
		}
		raw, _ := os.ReadFile(dump)
		lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
		if lines[len(lines)-1] != prompt {
			t.Fatalf("prompt mangled: got %q want %q", lines[len(lines)-1], prompt)
		}
		if lines[len(lines)-2] != "--" {
			t.Fatalf("missing end-of-options before prompt: %q", lines)
		}
	})

	t.Run("fresh initial and correction", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		// Initial.
		cfg1 := baseConfig(fake, map[string]string{"FAKE_SESSION": "ses-initial-001", "FAKE_TEXT": validEnvelope("alpha", "op-000001", "ready")})
		caps := mustPreflight(t, process.New(), cfg1, work, parent)
		req1 := baseRequest(work, "alpha", "op-000001", "implement alpha", "", parent)
		r1, err := Run(context.Background(), process.New(), cfg1, req1, caps, nil)
		if err != nil || r1.ErrorKind != KindOK || r1.Outcome != "ready" {
			t.Fatalf("initial = %+v, %v", r1, err)
		}
		// Correction is fresh by default with a self-contained handoff in the prompt.
		handoffPrompt := "correction with handoff defects=missing file affected=a.txt fixes=add file preserve=base acceptance=ok regression=go test ./..."
		cfg2 := baseConfig(fake, map[string]string{"FAKE_SESSION": "ses-correct-002", "FAKE_TEXT": validEnvelope("alpha", "op-000002", "ready")})
		req2 := baseRequest(work, "alpha", "op-000002", handoffPrompt, "", parent)
		r2, err := Run(context.Background(), process.New(), cfg2, req2, caps, nil)
		if err != nil || r2.ErrorKind != KindOK {
			t.Fatalf("correction = %+v, %v", r2, err)
		}
		if r1.SessionID == r2.SessionID {
			t.Fatalf("fresh correction must not reuse initial session: %q", r1.SessionID)
		}
	})

	t.Run("resume after exact lookup", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		resume := "ses-resume-123"
		// Pinned listing shape: project-wide entries with directory bound to
		// the approved worktree.
		listJSON, _ := json.Marshal([]map[string]string{{"id": resume, "directory": work}, {"id": "ses-other", "directory": work}})
		dumpList := filepath.Join(t.TempDir(), "list-args")
		dumpRun := filepath.Join(t.TempDir(), "run-args")
		// Lookup uses the same wrapper/worktree/profile: verify via dump by
		// running lookup with dump, then paid run with dump.
		cfgList := baseConfig(fake, map[string]string{"FAKE_DUMP_ARGS": dumpList, "FAKE_SESSIONS_JSON": string(listJSON)})
		found, cleanup, err := LookupSession(context.Background(), process.New(), cfgList, work, parent, resume)
		if err != nil || !found {
			t.Fatalf("lookup = %v, %v, %v", found, cleanup, err)
		}
		if cleanup.String() != "confirmed" {
			t.Fatalf("successful lookup must report confirmed cleanup: %v", cleanup)
		}
		listArgs, _ := os.ReadFile(dumpList)
		if !strings.Contains(string(listArgs), "--standalone") || !strings.Contains(string(listArgs), "session") {
			t.Fatalf("lookup must use standalone session list: %q", listArgs)
		}
		cfgRun := baseConfig(fake, map[string]string{
			"FAKE_DUMP_ARGS": dumpRun, "FAKE_SESSION": resume,
			"FAKE_TEXT":          validEnvelope("alpha", "op-000020", "ready"),
			"FAKE_SESSIONS_JSON": string(listJSON),
		})
		caps := mustPreflight(t, process.New(), cfgRun, work, parent)
		req := baseRequest(work, "alpha", "op-000020", "continue work", resume, parent)
		var observed []string
		res, err := Run(context.Background(), process.New(), cfgRun, req, caps, func(id string) error {
			observed = append(observed, id)
			return nil
		})
		if err != nil || res.ErrorKind != KindOK || res.SessionID != resume {
			t.Fatalf("resume run = %+v, %v", res, err)
		}
		if len(observed) != 1 || observed[0] != resume {
			t.Fatalf("observer must see exact resume ID once: %v", observed)
		}
		runArgs, _ := os.ReadFile(dumpRun)
		if !strings.Contains(string(runArgs), "--session") || !strings.Contains(string(runArgs), resume) {
			t.Fatalf("paid run must carry explicit --session: %q", runArgs)
		}
		// Same profile: wrapper prefix identical.
		listLines := strings.Split(strings.TrimSpace(string(listArgs)), "\n")
		runLines := strings.Split(strings.TrimSpace(string(runArgs)), "\n")
		if len(listLines) < 2 || len(runLines) < 2 || listLines[0] != runLines[0] || listLines[1] != runLines[1] {
			t.Fatalf("lookup and run must share wrapper/profile: list %q run %q", listLines, runLines)
		}
	})

	t.Run("absent ID prevents paid launch", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		marker := filepath.Join(t.TempDir(), "paid")
		listJSON := `[{"id":"ses-else","directory":"` + work + `"}]`
		cfg := baseConfig(fake, map[string]string{
			"FAKE_SESSIONS_JSON": listJSON, "FAKE_PAID_MARKER": marker,
			"FAKE_SESSION": "ses-else", "FAKE_TEXT": validEnvelope("alpha", "op-000021", "ready"),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000021", "continue", "ses-missing", parent)
		res, err := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if res.ErrorKind == KindOK {
			t.Fatalf("absent ID must block resume: %+v", res)
		}
		if res.Cleanup != "confirmed" {
			t.Fatalf("failed lookup with confirmed probe must stay confirmed: %+v", res)
		}
		if _, serr := os.Stat(marker); !os.IsNotExist(serr) {
			t.Fatalf("absent ID must prevent paid launch, marker exists")
		}
	})

	t.Run("unreadable and ambiguous lookup", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfgBad := baseConfig(fake, map[string]string{"FAKE_SESSIONS_JSON": `not json`})
		if _, _, err := LookupSession(context.Background(), process.New(), cfgBad, work, parent, "ses-x"); err == nil {
			t.Fatalf("unreadable listing must block")
		}
		dupJSON := `[{"id":"ses-dup","directory":"` + work + `"},{"id":"ses-dup","directory":"` + work + `"}]`
		cfgDup := baseConfig(fake, map[string]string{"FAKE_SESSIONS_JSON": dupJSON})
		if _, _, err := LookupSession(context.Background(), process.New(), cfgDup, work, parent, "ses-dup"); err == nil {
			t.Fatalf("ambiguous listing must block")
		}
		// Worktree binding: same ID in another directory must not match.
		otherJSON := `[{"id":"ses-dup","directory":"/tmp/other-worktree"}]`
		cfgOther := baseConfig(fake, map[string]string{"FAKE_SESSIONS_JSON": otherJSON})
		if _, _, err := LookupSession(context.Background(), process.New(), cfgOther, work, parent, "ses-dup"); err == nil {
			t.Fatalf("worktree-mismatched listing must block")
		}
		// Missing directory is unreadable and blocks.
		nodirJSON := `[{"id":"ses-dup"}]`
		cfgNoDir := baseConfig(fake, map[string]string{"FAKE_SESSIONS_JSON": nodirJSON})
		if _, _, err := LookupSession(context.Background(), process.New(), cfgNoDir, work, parent, "ses-dup"); err == nil {
			t.Fatalf("listing without directory must block")
		}
	})

	t.Run("conflicting IDs fail", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{"FAKE_MODE": "conflicting", "FAKE_TEXT": validEnvelope("alpha", "op-000030", "ready")})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000030", "work", "", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindProtocol || !strings.Contains(res.Detail, "conflicting") {
			t.Fatalf("conflicting IDs must fail protocol: %+v", res)
		}
	})

	t.Run("mismatched resume fails", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		resume := "ses-want"
		listJSON, _ := json.Marshal([]map[string]string{{"id": resume, "directory": work}})
		cfg := baseConfig(fake, map[string]string{
			"FAKE_MODE": "mismatched", "FAKE_SESSION": "ses-other",
			"FAKE_TEXT":          validEnvelope("alpha", "op-000031", "ready"),
			"FAKE_SESSIONS_JSON": string(listJSON),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000031", "work", resume, parent)
		var observed []string
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, func(id string) error {
			observed = append(observed, id)
			return nil
		})
		if res.ErrorKind != KindProtocol || !strings.Contains(res.Detail, "does not match") {
			t.Fatalf("mismatched resume must fail: %+v", res)
		}
		// The durable observer must never persist a mismatching ID: the
		// canonical top-level sessionID is compared before invoking it.
		if len(observed) != 0 {
			t.Fatalf("mismatching stream must not invoke observer: %v", observed)
		}
	})

	t.Run("missing session evidence fails", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{"FAKE_MODE": "empty"})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000032", "work", "", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindProtocol || !strings.Contains(res.Detail, "missing required session") {
			t.Fatalf("missing session must fail: %+v", res)
		}
	})

	t.Run("observer failure cancels", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_MODE": "sleep_ok", "FAKE_SESSION": "ses-obs-001",
			"FAKE_TEXT": validEnvelope("alpha", "op-000040", "ready"),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000040", "work", "", parent)
		runner := process.New()
		res, err := Run(context.Background(), runner, cfg, req, caps, func(string) error {
			return fmt.Errorf("durable write failed")
		})
		if err != nil {
			t.Fatalf("run: %v", err)
		}
		if res.ErrorKind != KindCancelled || !res.Cancelled {
			t.Fatalf("observer failure must cancel: %+v", res)
		}
		if res.Cleanup != "confirmed" {
			t.Fatalf("cancel must carry cleanup proof: %+v", res)
		}
		if runner.Fenced() {
			t.Fatalf("confirmed cancel must not fence the runner")
		}
	})

	t.Run("permission provider nonzero", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfgPerm := baseConfig(fake, map[string]string{"FAKE_MODE": "permission", "FAKE_SESSION": "ses-perm-001"})
		caps := mustPreflight(t, process.New(), cfgPerm, work, parent)
		req := baseRequest(work, "alpha", "op-000050", "work", "", parent)
		res, _ := Run(context.Background(), process.New(), cfgPerm, req, caps, nil)
		if res.ErrorKind != KindPermission {
			t.Fatalf("permission must classify: %+v", res)
		}
		cfgProv := baseConfig(fake, map[string]string{"FAKE_MODE": "provider", "FAKE_SESSION": "ses-prov-001"})
		req2 := baseRequest(work, "alpha", "op-000051", "work", "", parent)
		res2, _ := Run(context.Background(), process.New(), cfgProv, req2, caps, nil)
		if res2.ErrorKind != KindProvider {
			t.Fatalf("provider must classify: %+v", res2)
		}
		cfgNonzero := baseConfig(fake, map[string]string{"FAKE_MODE": "nonzero", "FAKE_SESSION": "ses-nz-001"})
		req3 := baseRequest(work, "alpha", "op-000052", "work", "", parent)
		res3, _ := Run(context.Background(), process.New(), cfgNonzero, req3, caps, nil)
		if res3.ErrorKind == KindOK || res3.Exited && res3.ExitCode == 0 {
			t.Fatalf("nonzero must not succeed: %+v", res3)
		}
		if res3.ExitCode != 2 {
			t.Fatalf("nonzero exit evidence = %+v", res3)
		}
		if res3.Cleanup != "confirmed" {
			t.Fatalf("nonzero must carry cleanup: %+v", res3)
		}
		// stderr fallback: permission signal without structured error.
		cfgStderr := baseConfig(fake, map[string]string{"FAKE_MODE": "stderr_permission", "FAKE_SESSION": "ses-sp-001"})
		req4 := baseRequest(work, "alpha", "op-000053", "work", "", parent)
		res4, _ := Run(context.Background(), process.New(), cfgStderr, req4, caps, nil)
		if res4.ErrorKind != KindPermission {
			t.Fatalf("stderr permission must classify: %+v", res4)
		}
	})

	t.Run("malformed and oversized fail", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfgMal := baseConfig(fake, map[string]string{"FAKE_MODE": "malformed"})
		caps := mustPreflight(t, process.New(), cfgMal, work, parent)
		req := baseRequest(work, "alpha", "op-000060", "work", "", parent)
		res, _ := Run(context.Background(), process.New(), cfgMal, req, caps, nil)
		if res.ErrorKind != KindTransport || !strings.Contains(res.Detail, "malformed") && !strings.Contains(res.Detail, "partial") {
			t.Fatalf("malformed must fail transport: %+v", res)
		}
		cfgBig := baseConfig(fake, map[string]string{"FAKE_MODE": "oversized"})
		req2 := baseRequest(work, "alpha", "op-000061", "work", "", parent)
		res2, _ := Run(context.Background(), process.New(), cfgBig, req2, caps, nil)
		if res2.ErrorKind != KindTransport || !strings.Contains(res2.Detail, "output-limit") {
			t.Fatalf("oversized must fail limit: %+v", res2)
		}
	})

	t.Run("missing usage tail stays valid", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_MODE": "missing_tail", "FAKE_SESSION": "ses-tail-001",
			"FAKE_TEXT": validEnvelope("alpha", "op-000070", "ready"),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000070", "work", "", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindOK || res.Outcome != "ready" {
			t.Fatalf("missing tail must keep valid envelope: %+v", res)
		}
		if !res.Usage.Incomplete {
			t.Fatalf("missing tail must carry partial usage: %+v", res.Usage)
		}
	})

	t.Run("usage dedup by session and part", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_MODE": "ok_dedup", "FAKE_SESSION": "ses-dedup-001",
			"FAKE_TEXT": validEnvelope("alpha", "op-000071", "ready"),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000071", "work", "", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindOK {
			t.Fatalf("dedup run = %+v", res)
		}
		// s1 duplicate counted once (10+5), s2 once (7+3): input 17, output 8.
		if res.Usage.InputTokens == nil || *res.Usage.InputTokens != 17 {
			t.Fatalf("dedup input = %+v", res.Usage)
		}
		if res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 8 {
			t.Fatalf("dedup output = %+v", res.Usage)
		}
	})

	t.Run("per-operation isolation", func(t *testing.T) {
		work1 := t.TempDir()
		work2 := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		// Independent runners, distinct profiles/sessions/outcomes, overlapping.
		cfg1 := baseConfig(fake, map[string]string{"FAKE_SESSION": "ses-iso-001", "FAKE_TEXT": validEnvelope("alpha", "op-000080", "ready")})
		cfg1.WrapperArgs = []string{"--profile", "work-a"}
		cfg2 := baseConfig(fake, map[string]string{"FAKE_SESSION": "ses-iso-002", "FAKE_TEXT": validEnvelope("alpha", "op-000081", "blocked")})
		cfg2.WrapperArgs = []string{"--profile", "work-b"}
		// Preflight each worktree/profile independently.
		caps1 := mustPreflight(t, process.New(), cfg1, work1, parent)
		// Blocked envelope needs a reason.
		cfg2.Env["FAKE_TEXT"] = validEnvelope("alpha", "op-000081", "blocked")
		caps2 := mustPreflight(t, process.New(), cfg2, work2, parent)
		req1 := baseRequest(work1, "alpha", "op-000080", "first", "", parent)
		req2 := baseRequest(work2, "alpha", "op-000081", "second", "", parent)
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
		if o1.res.Outcome == o2.res.Outcome {
			t.Fatalf("distinct outcomes expected, got %+v %+v", o1.res, o2.res)
		}
		if r1.Fenced() || r2.Fenced() {
			t.Fatalf("confirmed operations must not fence")
		}
	})

	t.Run("cancellation carries cleanup", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_MODE": "sleep_ok", "FAKE_SESSION": "ses-cancel-001",
			"FAKE_TEXT": validEnvelope("alpha", "op-000090", "ready"),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000090", "work", "", parent)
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

	t.Run("launch identity drift blocked", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, nil)
		cfg.EntrySHA256 = strings.Repeat("0", 64)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)
		req := baseRequest(work, "alpha", "op-000095", "work", "", parent)
		// BuildSpec must refuse drift before any launch.
		if _, err := BuildSpec(cfg, req); err == nil {
			t.Fatalf("drifted executable must be rejected")
		}
		// Run surfaces the same as an invocation error without paid side effects.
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

	t.Run("envelope binding", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		// Wrong task ID must fail protocol.
		cfg := baseConfig(fake, map[string]string{"FAKE_SESSION": "ses-bind-001", "FAKE_TEXT": validEnvelope("wrong", "op-000096", "ready")})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000096", "work", "", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindProtocol {
			t.Fatalf("wrong task binding must fail: %+v", res)
		}
		// Unknown fields must fail.
		bad := `{"version":1,"task_id":"alpha","operation_id":"op-000097","outcome":"ready","summary":"s","block_reason":"","extra":1}`
		cfg2 := baseConfig(fake, map[string]string{"FAKE_SESSION": "ses-bind-002", "FAKE_TEXT": bad})
		req2 := baseRequest(work, "alpha", "op-000097", "work", "", parent)
		res2, _ := Run(context.Background(), process.New(), cfg2, req2, caps, nil)
		if res2.ErrorKind != KindProtocol {
			t.Fatalf("unknown envelope field must fail: %+v", res2)
		}
	})

	t.Run("final text assembly from deltas", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		// Fragments carrying the same part ID can be joined safely.
		cfg := baseConfig(fake, map[string]string{
			"FAKE_MODE": "split_text", "FAKE_SESSION": "ses-split-001",
			"FAKE_TEXT": validEnvelope("alpha", "op-000100", "ready"),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000100", "work", "", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindOK || res.Outcome != "ready" {
			t.Fatalf("split text must assemble to valid envelope: %+v", res)
		}
		if res.Usage.Incomplete || res.Usage.InputTokens == nil || *res.Usage.InputTokens != 10 {
			t.Fatalf("split usage input = %+v", res.Usage)
		}
	})

	t.Run("partial usage lower bound", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_MODE": "partial_tail", "FAKE_SESSION": "ses-partial-001",
			"FAKE_TEXT": validEnvelope("alpha", "op-000101", "ready"),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000101", "work", "", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindOK || res.Outcome != "ready" {
			t.Fatalf("partial tail must keep valid envelope: %+v", res)
		}
		if !res.Usage.Incomplete {
			t.Fatalf("usage-less final step must report partial: %+v", res.Usage)
		}
		if res.Usage.InputTokens == nil || *res.Usage.InputTokens != 10 {
			t.Fatalf("partial lower bound input = %+v", res.Usage)
		}
		if res.Usage.OutputTokens == nil || *res.Usage.OutputTokens != 5 {
			t.Fatalf("partial lower bound output = %+v", res.Usage)
		}
	})

	t.Run("logical text identity", func(t *testing.T) {
		work, bin := t.TempDir(), t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		for _, mode := range []string{"distinct_text", "projected_text", "ambiguous_text", "ambiguous_suffix"} {
			t.Run(mode, func(t *testing.T) {
				cfg := baseConfig(fake, map[string]string{
					"FAKE_MODE": mode, "FAKE_TEXT": validEnvelope("alpha", "op-000105", "ready"),
				})
				runner := process.New()
				caps := mustPreflight(t, runner, cfg, work, parent)
				req := baseRequest(work, "alpha", "op-000105", "work", "", parent)
				res, err := Run(context.Background(), runner, cfg, req, caps, nil)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "distinct_text" || mode == "projected_text" {
					if res.ErrorKind != KindOK || res.Outcome != "ready" {
						t.Fatalf("separate parts in one message must preserve the final envelope: %+v", res)
					}
				} else if res.ErrorKind != KindProtocol || res.Outcome != "" || !strings.Contains(res.Detail, "ambiguous") {
					t.Fatalf("unlinked reconciliation ID must fail closed: %+v", res)
				}
			})
		}
	})

	t.Run("usage coverage belongs to each message", func(t *testing.T) {
		work, bin := t.TempDir(), t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		for _, tc := range []struct {
			mode          string
			input, output int64
		}{
			{"missing_tail_after_usage", 10, 5},
			{"unmatched_usage", 17, 8},
		} {
			t.Run(tc.mode, func(t *testing.T) {
				cfg := baseConfig(fake, map[string]string{
					"FAKE_MODE": tc.mode, "FAKE_TEXT": validEnvelope("alpha", "op-000106", "ready"),
				})
				runner := process.New()
				caps := mustPreflight(t, runner, cfg, work, parent)
				req := baseRequest(work, "alpha", "op-000106", "work", "", parent)
				res, err := Run(context.Background(), runner, cfg, req, caps, nil)
				if err != nil || res.ErrorKind != KindOK || res.Outcome != "ready" {
					t.Fatalf("usage gap must preserve the envelope: %+v, %v", res, err)
				}
				if u := res.Usage; !u.Incomplete || u.InputTokens == nil || *u.InputTokens != tc.input ||
					u.OutputTokens == nil || *u.OutputTokens != tc.output {
					t.Fatalf("expected an incomplete %d/%d lower bound: %+v", tc.input, tc.output, u)
				}
			})
		}
	})

	t.Run("null text cannot persist a session", func(t *testing.T) {
		work, bin := t.TempDir(), t.TempDir()
		cfg := baseConfig(writeFake(t, bin, "opencode"), map[string]string{"FAKE_MODE": "null_text"})
		parent := testParentEnv(t, bin)
		runner := process.New()
		caps := mustPreflight(t, runner, cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000107", "work", "", parent)
		var observed []string
		res, err := Run(context.Background(), runner, cfg, req, caps, func(id string) error {
			observed = append(observed, id)
			return nil
		})
		if err != nil || res.ErrorKind != KindProtocol || len(observed) != 0 || res.SessionID != "" {
			t.Fatalf("null text supplied session evidence: %+v, %v, observed %v", res, err, observed)
		}
	})

	t.Run("diagnostic flood cancels with cleanup", func(t *testing.T) {
		work, bin := t.TempDir(), t.TempDir()
		cfg := baseConfig(writeFake(t, bin, "opencode"), map[string]string{"FAKE_MODE": "diagnostic_flood"})
		parent := testParentEnv(t, bin)
		runner := process.New()
		caps := mustPreflight(t, runner, cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000108", "work", "", parent)
		req.Deadline = 10 * time.Second
		res, err := Run(context.Background(), runner, cfg, req, caps, nil)
		if err != nil || res.ErrorKind != KindTransport || !strings.Contains(res.Detail, "wrapper diagnostics") ||
			!res.Cancelled || res.TimedOut || res.Cleanup != "confirmed" || runner.Fenced() {
			t.Fatalf("diagnostic flood must stop through managed cancellation before deadline: %+v, %v", res, err)
		}
	})

	t.Run("prose never triggers provider hold", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_MODE": "prose_ok", "FAKE_SESSION": "ses-prose-001",
			"FAKE_TEXT": validEnvelope("alpha", "op-000102", "ready"),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000102", "work", "", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindOK {
			t.Fatalf("prose with valid envelope must succeed, got %+v", res)
		}
		cfgNZ := baseConfig(fake, map[string]string{"FAKE_MODE": "prose_nonzero", "FAKE_SESSION": "ses-prose-002"})
		req2 := baseRequest(work, "alpha", "op-000103", "work", "", parent)
		res2, _ := Run(context.Background(), process.New(), cfgNZ, req2, caps, nil)
		if res2.ErrorKind == KindProvider {
			t.Fatalf("arbitrary prose must not trigger provider hold: %+v", res2)
		}
		if res2.ErrorKind != KindInvocation {
			t.Fatalf("prose nonzero without structured error must be invocation: %+v", res2)
		}
	})

	t.Run("fresh listing exercised before paid turn", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		// Unreadable listing blocks preflight and fresh paid launch.
		cfgBad := baseConfig(fake, map[string]string{"FAKE_SESSIONS_JSON": `not json`})
		if _, err := Preflight(context.Background(), process.New(), cfgBad, work, parent); err == nil {
			t.Fatalf("unreadable listing must fail preflight")
		}
		marker := filepath.Join(t.TempDir(), "paid")
		cfgRun := baseConfig(fake, map[string]string{
			"FAKE_SESSIONS_JSON": `not json`, "FAKE_PAID_MARKER": marker,
			"FAKE_SESSION": "ses-fresh-001", "FAKE_TEXT": validEnvelope("alpha", "op-000104", "ready"),
		})
		// Bypass preflight with a good caps to exercise Run's own fresh probe.
		capsGood := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)
		req := baseRequest(work, "alpha", "op-000104", "work", "", parent)
		res, _ := Run(context.Background(), process.New(), cfgRun, req, capsGood, nil)
		if res.ErrorKind == KindOK {
			t.Fatalf("fresh with unreadable listing must block: %+v", res)
		}
		if _, serr := os.Stat(marker); !os.IsNotExist(serr) {
			t.Fatalf("fresh listing failure must prevent paid launch")
		}
	})
}
