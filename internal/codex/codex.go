// Package codex implements the native Codex technical-lead adapter.
//
// MVP-11 builds on the MVP-03 managed process runner and the accepted MVP-07
// execution contract. The adapter translates one controller-supplied review or
// bounded lead-implementation turn into a managed subprocess invocation and
// returns typed observations. The controller remains the sole workflow and
// snapshot writer; this package keeps all invocation state, stream buffers and
// session observations local to each operation and never writes snapshots.
//
// Compatibility baseline: Codex CLI 0.172.0 as observed in ADR 0001.
// Native event names stay in this package. Health checks are bounded managed
// subprocesses with zero inference.
//
// Pinned-version evidence (synthetic, labeled; authoritative sources are the
// pinned upstream release `rust-v0.172.0` and `main` for the files below):
//   - `codex-rs/exec/src/exec_events.rs`: top-level JSONL `ThreadEvent` with
//     `#[serde(tag = "type")]` renames `thread.started` ({thread_id}),
//     `turn.started` ({}), `turn.completed` ({usage:{input_tokens,
//     cached_input_tokens, cache_write_input_tokens, output_tokens,
//     reasoning_output_tokens}}), `turn.failed` ({error:{message}}),
//     `item.started/updated/completed` ({item:{id,type,...}}),
//     `error` ({message}). See testdata/pinned-0.172.0-protocol.txt.
//   - `codex-rs/exec/src/cli.rs`: `exec` fresh vs `exec resume SESSION_ID`,
//     `--json`, `--output-schema FILE`, `--output-last-message FILE`, prompt
//     `-` from stdin, `--model`, `-c/--config` overrides, `--strict-config`.
//     Shared options (`--model`, `--sandbox`) in
//     `codex-rs/utils/cli/src/shared_options.rs`.
//   - Docs samples: `developers.openai.com/codex/noninteractive` JSONL sample
//     and `exec resume <SESSION_ID>` reuse; `cli/reference` for `--no-daemon`.
//   - Error prose for structured terminal classification only (never stderr
//     prose): `codex-rs/protocol/src/error.rs` (`UsageLimitReached`,
//     `QuotaExceeded`, `RateLimitExceeded`, `ServerOverloaded`, ...).
//   - Fresh turns use a zero baseline; resumed turns without a cursor yield
//     unknown usage; deltas come only from comparable nondecreasing counters
//     in the same scope/session; interrupted deltas are labeled unattributed.
package codex

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/FraOre/doit/internal/process"
)

// Bounds from the agent protocol.
const (
	// MaxPromptBytes bounds one prompt including envelope and evidence.
	MaxPromptBytes = 16 << 10
	// MaxLineBytes bounds one JSONL line.
	MaxLineBytes = 256 << 10
	// MaxParsedBytes bounds total parsed output per invocation.
	MaxParsedBytes = 32 << 10 << 10
	// MaxEnvelopeBytes bounds the final envelope object.
	MaxEnvelopeBytes = 16 << 10
	// PinnedVersion is the ADR 0001 compatibility baseline.
	PinnedVersion = "0.172.0"
	// ProbeTimeout bounds each inference-free probe.
	ProbeTimeout = 15 * time.Second
	// ProbeMaxOutput bounds probe capture per stream.
	ProbeMaxOutput = 64 << 10
	// RunMaxOutput bounds each paid stream (matches the 32 MiB parsed bound).
	RunMaxOutput = 32 << 10 << 10
)

// Error kinds returned in Result.ErrorKind. Empty means a valid payload
// (approved/changes_requested/blocked for review, ready/blocked for lead)
// with no transport/protocol failure.
const (
	KindOK         = ""
	KindProtocol   = "protocol"
	KindTransport  = "transport"
	KindPermission = "permission"
	KindProvider   = "provider"
	KindQuota      = "quota"
	KindInvocation = "invocation"
	KindCancelled  = "cancelled"
)

// Purposes supported by this adapter.
const (
	// PurposeReview validates against the review verdict schema with
	// read-only sandbox overrides.
	PurposeReview = "review"
	// PurposeImplement validates against the developer envelope with
	// narrowly scoped workspace-write overrides.
	PurposeImplement = "implement"
)

// Config is the approved operator profile for one Codex turn.
type Config struct {
	// EntryPath is the resolved absolute entry executable.
	EntryPath string
	// EntrySHA256 pins the approved executable identity. When non-empty the
	// adapter rechecks it before use and refuses drift.
	EntrySHA256 string
	// WrapperArgs are literal entrypoint arguments placed before native args.
	WrapperArgs []string
	// CliArgs follows the Codex allowlist: only --strict-config at most once.
	// It must not override prompt, workspace, protocol, sandbox or isolation.
	CliArgs []string
	// Model is the operator native CLI value (for example gpt-6.2-sol).
	Model string
	// Reasoning is the configured model_reasoning_effort level. Empty uses
	// the native default.
	Reasoning string
	// InheritEnv and Env build the child-scoped environment.
	InheritEnv []string
	Env        map[string]string
}

// Request is one controller-supplied Codex turn.
type Request struct {
	RunID           string
	TaskID          string
	OpID            string
	Purpose         string // "review" or "implement"
	WorkDir         string // canonical task worktree (review checkout or implementation worktree)
	PrivateDir      string // operation private dir outside WorkDir for schema + final file
	Prompt          string
	ResumeSessionID string
	// CandidateCommit binds review verdicts to the immutable candidate.
	// Required for review, must be empty for implement.
	CandidateCommit string
	// CriteriaCount bounds finding criterion indices for review.
	CriteriaCount int
	// Baseline is the optional valid cursor for cumulative usage deltas.
	// Nil means no cursor: fresh turns use a zero baseline, resumed turns
	// without a cursor yield unknown usage.
	Baseline  *Usage
	Deadline  time.Duration
	ParentEnv []string
	// OnStart observes the paid subprocess only, after any metadata lookup.
	OnStart    func(pid int)
	StartGuard func(start func() error) error
}

// Usage scopes and quota kinds for MVP-13 native observations.
//
// Codex turn.completed usage carries per-turn cumulative session counters
// from the same scope and session. Deltas come only from comparable
// nondecreasing counters with a valid baseline: fresh turns use a zero
// baseline, resumed turns require the caller-supplied cursor, and resumed
// turns without a cursor yield unknown usage. OpenCode step_finish tokens
// are per-step sums (see opencode package); the scope labels keep the two
// families distinct so the durable ledger never mixes a cumulative resume
// observation with a per-step sum. Cached and reasoning tokens are
// supplemental breakdowns: the chargeable metric is input plus output only
// where both map reliably, and cached/reasoning are never summed into
// input/output.
const (
	// UsageScopeCumulativeDelta labels a delta of cumulative session
	// counters for this turn (fresh zero-baseline or resumed minus cursor).
	UsageScopeCumulativeDelta = "cumulative-delta"
	// UsageScopeCumulativeSnapshot labels the validated absolute cumulative
	// counters for the thread at this turn. It is thread-scoped like the
	// delta but never mixes a per-turn delta with a reusable resume cursor.
	UsageScopeCumulativeSnapshot = "cumulative-snapshot"
	// QuotaKindQuota labels an explicit quota/usage-limit signal.
	QuotaKindQuota = "quota"
	// QuotaKindRateLimit labels an explicit rate-limit signal.
	QuotaKindRateLimit = "rate-limit"
	// maxQuotaDetail bounds the retained structured quota excerpt.
	maxQuotaDetail = 512
	// maxObservationID bounds the stable observation identity.
	maxObservationID = 512
	// maxResetHint bounds the retained reset hint excerpt.
	maxResetHint = 128
)

// Observer synchronously records the first trustworthy session ID during the
// stream for durable recording. If persistence fails it returns an error and
// the adapter cancels through the runner.
type Observer func(sessionID string) error

// Usage is normalized per-invocation token observation. Nil means the
// measurement was missing and is recorded explicitly as unknown.
//
// Scope is UsageScopeCumulativeDelta when the counters below derive from
// cumulative session counters for this turn; it is empty when no thread
// was evidenced. SessionID is the native thread the counters belong to,
// empty when unknown or ambiguous. ObservationID is the stable bounded
// identity "<thread>#turns:<count>#op:<opID>" distinguishing this
// cumulative turn observation from per-step sums and from other operations
// reusing the same thread with equal turn counts; empty when no thread was
// evidenced.
// Turns is the number of turn.completed events observed. Incomplete marks
// partial or unknown coverage; absent counters stay nil and are never
// zero-filled. Unattributed marks deltas spanning an interrupted
// invocation.
type Usage struct {
	InputTokens     *int64
	OutputTokens    *int64
	CachedTokens    *int64
	ReasoningTokens *int64
	Incomplete      bool
	Unattributed    bool
	Scope           string
	SessionID       string
	ObservationID   string
	Turns           int
}

// Quota is a bounded structured quota or rate-limit observation. Known is
// true only when a reliable structured terminal error (turn.failed/error
// message) carries an explicit quota or rate-limit signal; arbitrary
// stdout/stderr prose never sets it. Kind is QuotaKindQuota or
// QuotaKindRateLimit when Known. Detail is the bounded excerpt of the
// structured message, SessionID is the thread where the signal was
// observed, and ResetHint is the bounded reset hint (for example
// "resets at 12:00") when evidenced, else empty. Quota never predicts
// billing and never unlocks work on a timer.
type Quota struct {
	Known     bool
	Kind      string
	Detail    string
	SessionID string
	ResetHint string
}

// Finding is one normalized review finding.
type Finding struct {
	ID        string `json:"id"`
	Severity  string `json:"severity"`
	Criterion int    `json:"criterion"`
	Evidence  string `json:"evidence"`
	Action    string `json:"action"`
}

// Handoff is the self-contained correction payload every changes_requested
// verdict must carry.
type Handoff struct {
	Defects                 string `json:"defects"`
	AffectedFiles           string `json:"affected_files"`
	RecommendedFixes        string `json:"recommended_fixes"`
	PreservationConstraints string `json:"preservation_constraints"`
	AcceptanceCriteria      string `json:"acceptance_criteria"`
	RegressionTests         string `json:"regression_tests"`
}

// Result is the typed observation for one invocation.
type Result struct {
	SessionID   string
	Verdict     string // review only: approved|changes_requested|blocked
	Outcome     string // implement only: ready|blocked
	Summary     string
	BlockReason string
	Findings    []Finding
	Decisions   []string
	Correction  Handoff
	Usage       Usage
	// Snapshot is the validated thread-scoped cumulative counters observed
	// in this turn's single turn.completed. It is nil when no single
	// valid cumulative observation exists (missing, ambiguous or
	// contradictory streams). When non-nil it can seed the next resumed
	// turn's Baseline cursor while the current no-baseline delta stays
	// unknown. Cached and reasoning tokens stay supplemental and absent
	// counters stay nil.
	Snapshot      *Usage
	Quota         Quota
	ExitCode      int
	Exited        bool
	Signaled      bool
	Signal        string
	TimedOut      bool
	Cancelled     bool
	Cleanup       string // "confirmed", "uncertain", "unknown"
	CleanupDetail string
	ErrorKind     string // one of the Kind* constants
	Detail        string // bounded diagnostics, never carries secrets
	Version       string // observed CLI version for session evidence
	Warning       string // unknown-version warning, empty when pinned
	Started       bool
	// InvalidPayload distinguishes model output from native protocol failure.
	InvalidPayload bool
}

// Capabilities reports the inference-free preflight for MVP-12 wiring.
type Capabilities struct {
	Version                string
	UnknownVersion         bool
	Warning                string
	SupportsNoDaemon       bool
	SupportsJSON           bool
	SupportsResume         bool
	SupportsSchema         bool
	SupportsFinalFile      bool
	SupportsConfigOverride bool
	SupportsStrictConfig   bool
}

var versionLine = regexp.MustCompile(`(?m)^[ \t]*(?:codex-cli[ \t]+)?v?(\d+\.\d+\.\d+(?:[-+][\w.+-]+)?)[ \t\r]*$`)

var reasoningRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// ReviewSchemaJSON embeds the protocol review verdict schema passed to Codex.
const ReviewSchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "version": {"type": "integer", "enum": [1]},
    "task_id": {"type": "string"},
    "operation_id": {"type": "string"},
    "candidate_commit": {"type": "string"},
    "verdict": {"type": "string", "enum": ["approved", "changes_requested", "blocked"]},
    "summary": {"type": "string"},
    "block_reason": {"type": "string"},
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "id": {"type": "string"},
          "severity": {"type": "string", "enum": ["blocking", "improvement", "suggestion"]},
          "criterion": {"type": "integer"},
          "evidence": {"type": "string"},
          "action": {"type": "string"}
        },
        "required": ["id", "severity", "criterion", "evidence", "action"]
      }
    },
    "decisions": {"type": "array", "items": {"type": "string"}},
    "correction_handoff": {
      "type": "object",
      "additionalProperties": false,
      "properties": {
        "defects": {"type": "string"},
        "affected_files": {"type": "string"},
        "recommended_fixes": {"type": "string"},
        "preservation_constraints": {"type": "string"},
        "acceptance_criteria": {"type": "string"},
        "regression_tests": {"type": "string"}
      },
      "required": [
        "defects", "affected_files", "recommended_fixes",
        "preservation_constraints", "acceptance_criteria", "regression_tests"
      ]
    }
  },
  "required": [
    "version", "task_id", "operation_id", "candidate_commit", "verdict",
    "summary", "block_reason", "findings", "decisions", "correction_handoff"
  ]
}`

// DeveloperSchemaJSON embeds the developer final envelope schema passed to
// Codex for bounded lead corrections. It mirrors the protocol developer
// envelope validation (version 1, bound IDs, ready/blocked semantics).
const DeveloperSchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "version": {"type": "integer", "enum": [1]},
    "task_id": {"type": "string"},
    "operation_id": {"type": "string"},
    "outcome": {"type": "string", "enum": ["ready", "blocked"]},
    "summary": {"type": "string"},
    "block_reason": {"type": "string"}
  },
  "required": ["version", "task_id", "operation_id", "outcome", "summary", "block_reason"]
}`

// SchemaForPurpose returns the embedded schema for the request purpose.
func SchemaForPurpose(purpose string) (string, error) {
	switch purpose {
	case PurposeReview:
		return ReviewSchemaJSON, nil
	case PurposeImplement:
		return DeveloperSchemaJSON, nil
	default:
		return "", fmt.Errorf("codex: unknown purpose %q", purpose)
	}
}

// SchemaPath renders the private schema file path for the operation.
func SchemaPath(privateDir, opID string) string {
	return filepath.Join(privateDir, "schema-"+opID+".json")
}

// FinalPath renders the private final output path for the operation.
func FinalPath(privateDir, opID string) string {
	return filepath.Join(privateDir, "final-"+opID+".json")
}

// ClaimPath renders the single-use operation claim path for the operation.
func ClaimPath(privateDir, opID string) string {
	return filepath.Join(privateDir, "claim-"+opID+".lock")
}

// ensurePrivateDir creates the operation directory when absent and verifies
// it is genuinely private: a real directory with no group or other access.
// MkdirAll alone cannot verify an existing directory, so the permission
// check applies in all cases.
func ensurePrivateDir(privateDir string) error {
	if err := os.MkdirAll(privateDir, 0o700); err != nil {
		return fmt.Errorf("codex: private directory is not writable: %v", err)
	}
	fi, err := os.Lstat(privateDir)
	if err != nil {
		return fmt.Errorf("codex: private directory is not writable: %v", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return fmt.Errorf("codex: private directory must not be a symlink")
	}
	if !fi.IsDir() {
		return fmt.Errorf("codex: private directory is not a directory")
	}
	if fi.Mode().Perm()&0o077 != 0 {
		return fmt.Errorf("codex: private directory is not private")
	}
	return nil
}

// claimOperation establishes an atomic exclusive single-use claim for the
// operation. The O_EXCL creation fails when the claim already exists,
// including concurrent invocations racing on the same path.
func claimOperation(claimPath string) error {
	f, err := os.OpenFile(claimPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if os.IsExist(err) {
			return fmt.Errorf("codex: duplicate operation claim (preexists before launch)")
		}
		return fmt.Errorf("codex: cannot allocate operation claim: %v", err)
	}
	_, _ = f.WriteString("claimed")
	_ = f.Close()
	return nil
}

// ValidateCliArgs enforces the Codex extras allowlist: only --strict-config
// at most once.
func ValidateCliArgs(args []string) error {
	if len(args) == 0 {
		return nil
	}
	if len(args) == 1 && args[0] == "--strict-config" {
		return nil
	}
	for i, tok := range args {
		if tok != "--strict-config" {
			return fmt.Errorf("codex: unsupported flag %q", tok)
		}
		if i != 0 || len(args) != 1 {
			return fmt.Errorf("codex: duplicate flag \"--strict-config\"")
		}
	}
	return nil
}

// VerifyIdentity rechecks the approved executable fingerprint before use.
func VerifyIdentity(path, expectedSHA string) error {
	if path == "" {
		return fmt.Errorf("codex: executable path is empty")
	}
	if strings.Contains(path, "\x00") {
		return fmt.Errorf("codex: executable path must not contain NUL")
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("codex: executable path must be absolute")
	}
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("codex: cannot inspect executable: %v", err)
	}
	if fi.IsDir() {
		return fmt.Errorf("codex: executable must not be a directory")
	}
	if fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("codex: executable must have an execute bit")
	}
	if expectedSHA == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("codex: cannot inspect executable: %v", err)
	}
	defer f.Close()
	h := sha256.New()
	buf := make([]byte, 32<<10)
	for {
		n, rerr := f.Read(buf)
		if n > 0 {
			h.Write(buf[:n])
		}
		if rerr != nil {
			break
		}
	}
	got := hex.EncodeToString(h.Sum(nil))
	if got != strings.ToLower(expectedSHA) {
		return fmt.Errorf("codex: executable drift: identity mismatch")
	}
	return nil
}

func validSessionID(id string) bool {
	return len(id) <= 256 && utf8.ValidString(id) && strings.TrimSpace(id) != "" && !strings.ContainsRune(id, 0)
}

func validIDField(s string) bool {
	return strings.TrimSpace(s) != "" && utf8.ValidString(s) && !strings.Contains(s, "\x00") && len(s) <= 1024
}

func tomlQuoted(s string) string {
	// Basic TOML string quoting for the fixed override values.
	r := strings.ReplaceAll(s, `\`, `\\`)
	r = strings.ReplaceAll(r, `"`, `\"`)
	return `"` + r + `"`
}

func validateConfig(cfg Config) error {
	if strings.TrimSpace(cfg.Model) == "" {
		return fmt.Errorf("codex: model must be nonblank")
	}
	if !utf8.ValidString(cfg.Model) || strings.Contains(cfg.Model, "\x00") {
		return fmt.Errorf("codex: model is not valid UTF-8")
	}
	if cfg.Reasoning != "" {
		if !reasoningRe.MatchString(cfg.Reasoning) {
			return fmt.Errorf("codex: reasoning effort must be a simple token")
		}
	}
	if err := ValidateCliArgs(cfg.CliArgs); err != nil {
		return err
	}
	for _, a := range append(append([]string{}, cfg.WrapperArgs...), cfg.CliArgs...) {
		if strings.Contains(a, "\x00") {
			return fmt.Errorf("codex: argv must not contain NUL")
		}
	}
	return nil
}

// validateRequest checks the bounded request fields shared by fresh and
// resumed turns.
func validateRequest(cfg Config, req Request) error {
	if req.Purpose != PurposeReview && req.Purpose != PurposeImplement {
		return fmt.Errorf("codex: purpose must be %q or %q", PurposeReview, PurposeImplement)
	}
	if len(req.Prompt) > MaxPromptBytes {
		return fmt.Errorf("codex: prompt exceeds 16 KiB")
	}
	if !utf8.ValidString(req.Prompt) {
		return fmt.Errorf("codex: prompt is not valid UTF-8")
	}
	if strings.Contains(req.Prompt, "\x00") {
		return fmt.Errorf("codex: prompt must not contain NUL")
	}
	if strings.TrimSpace(req.TaskID) == "" || strings.TrimSpace(req.OpID) == "" {
		return fmt.Errorf("codex: task and operation IDs are required")
	}
	if strings.Contains(req.TaskID, "\x00") || strings.Contains(req.OpID, "\x00") {
		return fmt.Errorf("codex: task or operation ID must not contain NUL")
	}
	if strings.Contains(req.OpID, "/") || strings.Contains(req.OpID, "\x00") {
		return fmt.Errorf("codex: operation ID must be a safe file name")
	}
	if err := validateConfig(cfg); err != nil {
		return err
	}
	if req.ResumeSessionID != "" && !validSessionID(req.ResumeSessionID) {
		return fmt.Errorf("codex: invalid resume session ID")
	}
	if req.Purpose == PurposeReview {
		if strings.TrimSpace(req.CandidateCommit) == "" {
			return fmt.Errorf("codex: review requires a candidate commit")
		}
		if !validIDField(req.CandidateCommit) {
			return fmt.Errorf("codex: candidate commit is invalid")
		}
		if req.CriteriaCount < 0 {
			return fmt.Errorf("codex: criteria count must not be negative")
		}
	} else {
		if strings.TrimSpace(req.CandidateCommit) != "" {
			return fmt.Errorf("codex: implement must not bind a candidate commit")
		}
	}
	if strings.TrimSpace(req.WorkDir) == "" || strings.TrimSpace(req.PrivateDir) == "" {
		return fmt.Errorf("codex: work and private directories are required")
	}
	if !filepath.IsAbs(req.WorkDir) || !filepath.IsAbs(req.PrivateDir) {
		return fmt.Errorf("codex: work and private directories must be absolute")
	}
	if filepath.Clean(req.PrivateDir) == filepath.Clean(req.WorkDir) {
		return fmt.Errorf("codex: private directory must be outside the worktree")
	}
	// Private dir must not live inside the worktree.
	rel, err := filepath.Rel(req.WorkDir, req.PrivateDir)
	if err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("codex: private directory must be outside the worktree")
	}
	return nil
}

// BuildArgs renders the full native argv after the entry executable.
// Schema and final paths must already be allocated under the private dir.
func BuildArgs(cfg Config, req Request, schemaPath, finalPath string) ([]string, error) {
	if err := validateRequest(cfg, req); err != nil {
		return nil, err
	}
	if strings.TrimSpace(schemaPath) == "" || strings.TrimSpace(finalPath) == "" {
		return nil, fmt.Errorf("codex: schema and final paths are required")
	}
	if !filepath.IsAbs(schemaPath) || !filepath.IsAbs(finalPath) {
		return nil, fmt.Errorf("codex: schema and final paths must be absolute")
	}
	if filepath.Clean(filepath.Dir(schemaPath)) != filepath.Clean(req.PrivateDir) {
		return nil, fmt.Errorf("codex: schema path must be in the private directory")
	}
	if filepath.Clean(filepath.Dir(finalPath)) != filepath.Clean(req.PrivateDir) {
		return nil, fmt.Errorf("codex: final path must be in the private directory")
	}
	args := append([]string{}, cfg.WrapperArgs...)
	args = append(args, "--no-daemon", "exec")
	if req.ResumeSessionID != "" {
		args = append(args, "resume", req.ResumeSessionID)
	}
	// Fixed sandbox overrides: read-only for review (both review paths),
	// narrowly scoped workspace-write for bounded lead corrections.
	sandbox := "read-only"
	if req.Purpose == PurposeImplement {
		sandbox = "workspace-write"
	}
	args = append(args, "-c", "sandbox_mode="+tomlQuoted(sandbox))
	args = append(args, "-c", "approval_policy="+tomlQuoted("never"))
	if cfg.Reasoning != "" {
		args = append(args, "-c", "model_reasoning_effort="+tomlQuoted(cfg.Reasoning))
	}
	args = append(args, "--model", cfg.Model)
	args = append(args, "--json", "--output-schema", schemaPath, "--output-last-message", finalPath)
	args = append(args, cfg.CliArgs...)
	args = append(args, "-")
	return args, nil
}

// BuildSpec constructs the managed child spec for a paid turn. It validates
// directories and identity but does not write the schema file; Run writes the
// embedded schema before launch so schema consistency is checked end to end.
func BuildSpec(cfg Config, req Request, schemaPath, finalPath string) (process.Spec, error) {
	if fi, err := os.Stat(req.WorkDir); err != nil || !fi.IsDir() {
		return process.Spec{}, fmt.Errorf("codex: work directory is not a directory")
	}
	if fi, err := os.Stat(req.PrivateDir); err != nil || !fi.IsDir() {
		return process.Spec{}, fmt.Errorf("codex: private directory is not a directory")
	}
	if err := VerifyIdentity(cfg.EntryPath, cfg.EntrySHA256); err != nil {
		return process.Spec{}, err
	}
	args, err := BuildArgs(cfg, req, schemaPath, finalPath)
	if err != nil {
		return process.Spec{}, err
	}
	childEnv, err := process.BuildEnv(req.ParentEnv, cfg.InheritEnv, cfg.Env)
	if err != nil {
		return process.Spec{}, err
	}
	return process.Spec{
		Path: cfg.EntryPath, Args: args, Dir: req.WorkDir, Env: childEnv,
		Stdin: []byte(req.Prompt), Timeout: req.Deadline, MaxOutput: RunMaxOutput,
	}, nil
}

// probeSpec builds a bounded inference-free probe spec through the same
// wrapper, canonical worktree and native profile.
func probeSpec(cfg Config, workDir string, parentEnv []string, extraArgs []string) (process.Spec, error) {
	if strings.TrimSpace(workDir) == "" {
		return process.Spec{}, fmt.Errorf("codex: work directory is empty")
	}
	if fi, err := os.Stat(workDir); err != nil || !fi.IsDir() {
		return process.Spec{}, fmt.Errorf("codex: work directory is not a directory")
	}
	if err := VerifyIdentity(cfg.EntryPath, cfg.EntrySHA256); err != nil {
		return process.Spec{}, err
	}
	childEnv, err := process.BuildEnv(parentEnv, cfg.InheritEnv, cfg.Env)
	if err != nil {
		return process.Spec{}, err
	}
	args := append(append([]string{}, cfg.WrapperArgs...), extraArgs...)
	return process.Spec{
		Path: cfg.EntryPath, Args: args, Dir: workDir, Env: childEnv,
		Timeout: ProbeTimeout, MaxOutput: ProbeMaxOutput,
	}, nil
}

// ProbeVersion runs <entry> <wrapperArgs...> --version.
func ProbeVersion(ctx context.Context, runner *process.Runner, cfg Config, workDir string, parentEnv []string) (version, warning string, err error) {
	if runner == nil {
		return "", "", fmt.Errorf("codex: runner is required")
	}
	spec, err := probeSpec(cfg, workDir, parentEnv, []string{"--version"})
	if err != nil {
		return "", "", err
	}
	res, runErr := runner.Run(ctx, spec)
	if runErr != nil {
		return "", "", fmt.Errorf("codex: version probe: %v", runErr)
	}
	if !res.Started {
		return "", "", fmt.Errorf("codex: version probe did not start: %s", res.LaunchError)
	}
	if res.Cleanup != process.CleanupConfirmed {
		return "", "", fmt.Errorf("codex: version probe cleanup %s: %s", res.Cleanup, res.CleanupDetail)
	}
	if res.StdoutTruncated || res.StderrTruncated {
		return "", "", fmt.Errorf("codex: version probe output truncated")
	}
	if !res.Exited || res.ExitCode != 0 {
		return "", "", fmt.Errorf("codex: version probe exit %d", res.ExitCode)
	}
	matches := versionLine.FindAllStringSubmatch(string(res.Stdout)+"\n"+string(res.Stderr), -1)
	if len(matches) != 1 {
		return "", "codex: unknown version (unparseable version output)", nil
	}
	m := matches[0][1]
	if m != PinnedVersion {
		return m, fmt.Sprintf("codex: unknown version %s (baseline %s)", m, PinnedVersion), nil
	}
	return m, "", nil
}

// ProbeRootHelp runs <entry> <wrapperArgs...> --help.
func ProbeRootHelp(ctx context.Context, runner *process.Runner, cfg Config, workDir string, parentEnv []string) (string, error) {
	if runner == nil {
		return "", fmt.Errorf("codex: runner is required")
	}
	spec, err := probeSpec(cfg, workDir, parentEnv, []string{"--help"})
	if err != nil {
		return "", err
	}
	res, runErr := runner.Run(ctx, spec)
	if runErr != nil {
		return "", fmt.Errorf("codex: root help probe: %v", runErr)
	}
	if !res.Started {
		return "", fmt.Errorf("codex: root help probe did not start: %s", res.LaunchError)
	}
	if res.Cleanup != process.CleanupConfirmed {
		return "", fmt.Errorf("codex: root help probe cleanup %s", res.Cleanup)
	}
	if res.StdoutTruncated || res.StderrTruncated {
		return "", fmt.Errorf("codex: root help probe output truncated")
	}
	if !res.Exited || res.ExitCode != 0 {
		return "", fmt.Errorf("codex: root help probe exit %d", res.ExitCode)
	}
	return string(res.Stdout) + "\n" + string(res.Stderr), nil
}

// ProbeExecHelp runs <entry> <wrapperArgs...> exec --help.
func ProbeExecHelp(ctx context.Context, runner *process.Runner, cfg Config, workDir string, parentEnv []string) (string, error) {
	if runner == nil {
		return "", fmt.Errorf("codex: runner is required")
	}
	spec, err := probeSpec(cfg, workDir, parentEnv, []string{"exec", "--help"})
	if err != nil {
		return "", err
	}
	res, runErr := runner.Run(ctx, spec)
	if runErr != nil {
		return "", fmt.Errorf("codex: exec help probe: %v", runErr)
	}
	if !res.Started {
		return "", fmt.Errorf("codex: exec help probe did not start: %s", res.LaunchError)
	}
	if res.Cleanup != process.CleanupConfirmed {
		return "", fmt.Errorf("codex: exec help probe cleanup %s", res.Cleanup)
	}
	if res.StdoutTruncated || res.StderrTruncated {
		return "", fmt.Errorf("codex: exec help probe output truncated")
	}
	if !res.Exited || res.ExitCode != 0 {
		return "", fmt.Errorf("codex: exec help probe exit %d", res.ExitCode)
	}
	return string(res.Stdout) + "\n" + string(res.Stderr), nil
}

// Preflight establishes --no-daemon, fresh and resumed JSONL, schema and
// final-file flags, and the fixed `-c` review overrides before inference.
// Unknown versions warn; missing mandatory capabilities fail before inference.
func Preflight(ctx context.Context, runner *process.Runner, cfg Config, workDir string, parentEnv []string) (Capabilities, error) {
	var caps Capabilities
	if err := validateConfig(cfg); err != nil {
		return caps, err
	}
	version, warning, err := ProbeVersion(ctx, runner, cfg, workDir, parentEnv)
	if err != nil {
		return caps, err
	}
	caps.Version = version
	caps.Warning = warning
	caps.UnknownVersion = warning != ""
	rootHelp, err := ProbeRootHelp(ctx, runner, cfg, workDir, parentEnv)
	if err != nil {
		return caps, err
	}
	execHelp, err := ProbeExecHelp(ctx, runner, cfg, workDir, parentEnv)
	if err != nil {
		return caps, err
	}
	caps.SupportsNoDaemon = strings.Contains(rootHelp, "--no-daemon")
	caps.SupportsJSON = strings.Contains(execHelp, "--json")
	caps.SupportsResume = strings.Contains(execHelp, "resume")
	caps.SupportsSchema = strings.Contains(execHelp, "--output-schema")
	caps.SupportsFinalFile = strings.Contains(execHelp, "--output-last-message") || strings.Contains(execHelp, "-o")
	caps.SupportsConfigOverride = strings.Contains(execHelp, "--config") || strings.Contains(execHelp, "\"-c\"") || strings.Contains(execHelp, " -c")
	// Fall back to root help for the global -c flag.
	if !caps.SupportsConfigOverride {
		caps.SupportsConfigOverride = strings.Contains(rootHelp, "--config") || strings.Contains(rootHelp, " -c")
	}
	caps.SupportsStrictConfig = strings.Contains(execHelp, "--strict-config") || strings.Contains(rootHelp, "--strict-config")
	var missing []string
	if !caps.SupportsNoDaemon {
		missing = append(missing, "no-daemon mode")
	}
	if !caps.SupportsJSON {
		missing = append(missing, "JSONL output")
	}
	if !caps.SupportsResume {
		missing = append(missing, "resumed JSONL")
	}
	if !caps.SupportsSchema {
		missing = append(missing, "schema output")
	}
	if !caps.SupportsFinalFile {
		missing = append(missing, "final-file output")
	}
	if !caps.SupportsConfigOverride {
		missing = append(missing, "fixed review overrides (-c)")
	}
	if len(missing) != 0 {
		return caps, fmt.Errorf("codex: missing mandatory capability: %s", strings.Join(missing, ", "))
	}
	if needsStrict(cfg) && !caps.SupportsStrictConfig {
		return caps, fmt.Errorf("codex: missing mandatory capability: --strict-config")
	}
	return caps, nil
}

func needsStrict(cfg Config) bool {
	for _, a := range cfg.CliArgs {
		if a == "--strict-config" {
			return true
		}
	}
	return false
}

// streamState accumulates one invocation's observations locally.
type streamState struct {
	sessions         []string
	seen             map[string]bool
	turnStarted      int
	turnCompleted    int
	completedUsage   []rawUsage
	turnFailed       *terminalError
	errorEvent       *terminalError
	quotaObservation *terminalError
	incomplete       bool
	parsedB          int64
}

type terminalError struct {
	message string
	session string
}

type rawUsage struct {
	input      *int64
	cachedIn   *int64
	cacheWrite *int64
	output     *int64
	reasoning  *int64
	present    bool
	incomplete bool
}

var recognizedTypes = map[string]bool{
	"thread.started": true, "turn.started": true, "turn.completed": true,
	"turn.failed": true, "item.started": true, "item.updated": true,
	"item.completed": true, "error": true,
}

func (s *streamState) observeSession(id string) {
	if id == "" {
		return
	}
	if s.seen == nil {
		s.seen = map[string]bool{}
	}
	if !s.seen[id] {
		s.seen[id] = true
		s.sessions = append(s.sessions, id)
	}
}

// extractThreadID requires the pinned thread.started shape.
func extractThreadID(m map[string]json.RawMessage) string {
	raw, ok := m["thread_id"]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	if !validSessionID(s) {
		return ""
	}
	return s
}

func extractErrorMessage(m map[string]json.RawMessage) (string, bool) {
	raw, ok := m["error"]
	if !ok {
		// Top-level error event carries message directly.
		if r, has := m["message"]; has {
			var s string
			if err := json.Unmarshal(r, &s); err == nil && strings.TrimSpace(s) != "" {
				return s, true
			}
		}
		return "", false
	}
	// turn.failed carries error:{message}.
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		// Allow error as plain string.
		var s string
		if jerr := json.Unmarshal(raw, &s); jerr == nil && strings.TrimSpace(s) != "" {
			return s, true
		}
		return "", false
	}
	if r, has := obj["message"]; has {
		var s string
		if err := json.Unmarshal(r, &s); err == nil && strings.TrimSpace(s) != "" {
			return s, true
		}
	}
	return "", false
}

func extractUsage(m map[string]json.RawMessage) rawUsage {
	var ru rawUsage
	raw, ok := m["usage"]
	if !ok {
		ru.incomplete = true
		return ru
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		ru.incomplete = true
		return ru
	}
	ru.present = true
	get := func(key string) *int64 {
		r, has := obj[key]
		if !has {
			return nil
		}
		trim := strings.TrimSpace(string(bytes.TrimSpace(r)))
		if trim == "" || trim == "null" {
			return nil
		}
		// Strict integer, no floats.
		p := trim
		if strings.HasPrefix(p, "-") || strings.HasPrefix(p, "+") {
			p = p[1:]
		}
		if p == "" {
			return nil
		}
		for i := 0; i < len(p); i++ {
			if p[i] < '0' || p[i] > '9' {
				return nil
			}
		}
		var n json.Number = json.Number(trim)
		v, err := n.Int64()
		if err != nil || v < 0 {
			return nil
		}
		return &v
	}
	ru.input = get("input_tokens")
	ru.cachedIn = get("cached_input_tokens")
	ru.cacheWrite = get("cache_write_input_tokens")
	ru.output = get("output_tokens")
	ru.reasoning = get("reasoning_output_tokens")
	if ru.input == nil || ru.output == nil || ru.cachedIn == nil || ru.cacheWrite == nil || ru.reasoning == nil {
		ru.incomplete = true
	}
	return ru
}

// parseStreamLine processes one stdout line. It returns a fatal transport or
// protocol detail when the line itself violates the contract; unknown
// well-formed types return ok=true with no state change. Codex uses strict
// JSONL: any non-empty non-JSON line is a transport error.
func parseStreamLine(line []byte, st *streamState) (fatal string) {
	if int64(len(line)) > MaxLineBytes {
		return "output-limit: JSONL line exceeds 256 KiB"
	}
	st.parsedB += int64(len(line)) + 1
	if st.parsedB > MaxParsedBytes {
		return "output-limit: parsed output exceeds 32 MiB"
	}
	trim := bytes.TrimSpace(line)
	if len(trim) == 0 {
		return ""
	}
	if !bytes.HasPrefix(trim, []byte("{")) && !bytes.HasPrefix(trim, []byte("[")) {
		return "transport: non-JSON line in strict JSONL stream"
	}
	var probe any
	if err := json.Unmarshal(trim, &probe); err != nil {
		return "transport: malformed JSON line: " + shortErr(err)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(trim, &obj); err != nil {
		return ""
	}
	typeRaw, has := obj["type"]
	if !has {
		return ""
	}
	var typ string
	if err := json.Unmarshal(typeRaw, &typ); err != nil || typ == "" {
		return ""
	}
	if !recognizedTypes[typ] {
		return ""
	}
	switch typ {
	case "thread.started":
		id := extractThreadID(obj)
		if id == "" {
			return "protocol: thread.started is missing thread evidence"
		}
		st.observeSession(id)
		return ""
	case "turn.started":
		st.turnStarted++
		return ""
	case "turn.completed":
		st.turnCompleted++
		ru := extractUsage(obj)
		st.completedUsage = append(st.completedUsage, ru)
		if ru.incomplete {
			st.incomplete = true
		}
		return ""
	case "turn.failed":
		msg, ok := extractErrorMessage(obj)
		if !ok {
			return "protocol: turn.failed is missing error detail"
		}
		if st.quotaObservation == nil && quotaKind(msg) != "" {
			st.quotaObservation = &terminalError{message: msg}
		}
		if st.turnFailed == nil {
			st.turnFailed = &terminalError{message: msg}
		}
		return ""
	case "error":
		msg, ok := extractErrorMessage(obj)
		if !ok {
			return "protocol: error event is missing error detail"
		}
		if st.quotaObservation == nil && quotaKind(msg) != "" {
			st.quotaObservation = &terminalError{message: msg}
		}
		if st.errorEvent == nil {
			st.errorEvent = &terminalError{message: msg}
		}
		return ""
	case "item.started", "item.updated", "item.completed":
		raw, ok := obj["item"]
		if !ok {
			return "protocol: item event is missing item detail"
		}
		var item map[string]json.RawMessage
		if err := json.Unmarshal(raw, &item); err != nil {
			return "protocol: item event has unreadable item"
		}
		if _, has := item["id"]; !has {
			return "protocol: item event is missing item id"
		}
		if _, has := item["type"]; !has {
			return "protocol: item event is missing item type"
		}
		return ""
	default:
		return ""
	}
}

// quotaKind maps a structured terminal message to a bounded quota signal.
// It returns QuotaKindQuota, QuotaKindRateLimit, or "" when the signal is
// not an explicit quota or rate-limit. Only structured turn.failed/error
// messages reach this function; arbitrary prose never does.
//
// Matching is strict: bare "quota" or a bare "429" substring is not enough.
// Explicit multi-word phrases (for example "quota exceeded", "usage limit",
// "rate limit") are required, and "429" must appear as a standalone token.
func quotaKind(message string) string {
	lower := strings.ToLower(message)
	normalized := strings.ReplaceAll(strings.ReplaceAll(lower, "_", " "), "-", " ")
	for _, m := range []string{
		"you've hit your usage limit", "you have hit your usage limit",
		"usage limit", "quota exceeded", "out of credits",
		"spend cap", "usage not included",
		"upgrade to plus", "check your plan and billing",
		"shared rollout token budget exhausted", "rollout budget",
		"budget exhausted",
	} {
		if strings.Contains(normalized, m) {
			return QuotaKindQuota
		}
	}
	for _, m := range []string{
		"rate limit", "too many requests",
	} {
		if strings.Contains(normalized, m) {
			return QuotaKindRateLimit
		}
	}
	if explicitHTTP429(lower) {
		return QuotaKindRateLimit
	}
	return ""
}

var explicit429Status = regexp.MustCompile(`(?i)\b(?:http(?:[ -]status)?[ :=#]*|status[ :=#]+)429\b`)

func explicitHTTP429(message string) bool { return explicit429Status.MatchString(message) }

// containsStandalone429 reports whether "429" appears as a standalone token
// rather than as part of a longer digit run (for example "14290").
// classifyTerminal maps reliable structured native signals to
// permission/provider/quota. Arbitrary prose is never consulted here; only
// structured turn.failed/error messages reach this function.
func classifyTerminal(message string) string {
	lower := strings.ToLower(message)
	normalized := strings.ReplaceAll(strings.ReplaceAll(lower, "_", " "), "-", " ")
	// Quota first: usage limits, billing, credits, spend caps.
	quotaMarkers := []string{
		"you've hit your usage limit", "you have hit your usage limit",
		"usage limit", "quota exceeded", "out of credits",
		"spend cap", "usage not included",
		"upgrade to plus", "check your plan and billing",
		"shared rollout token budget exhausted", "rollout budget",
		"budget exhausted",
	}
	for _, m := range quotaMarkers {
		if strings.Contains(normalized, m) {
			return KindQuota
		}
	}
	permissionMarkers := []string{
		"permission denied", "permission required", "approval required",
		"needs approval", "eacces", "operation not permitted", "requires approval",
		"permission ask", "approval needed",
	}
	for _, m := range permissionMarkers {
		if strings.Contains(lower, m) {
			return KindPermission
		}
	}
	providerMarkers := []string{
		"rate limit exceeded", "rate limit", "over capacity", "at capacity",
		"server overloaded", "service unavailable", "overloaded",
		"authentication", "unauthorized", "invalid api key",
		"connection failed", "stream disconnected", "model unavailable",
		"payment required", "too many requests",
	}
	for _, m := range providerMarkers {
		if strings.Contains(lower, m) {
			return KindProvider
		}
	}
	return ""
}

// classifyStderrPermission maps reliable stderr evidence (nonzero exit
// without a structured error) to permission only. It never returns provider
// or quota so arbitrary prose cannot trigger a provider hold.
func classifyStderrPermission(tail string) string {
	lower := strings.ToLower(tail)
	for _, m := range []string{
		"permission denied", "permission required", "approval required",
		"needs approval", "eacces", "operation not permitted", "requires approval",
		"permission ask", "approval needed",
	} {
		if strings.Contains(lower, m) {
			return KindPermission
		}
	}
	return ""
}

func shortErr(err error) string {
	s := err.Error()
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}

// objectFieldsStrict decodes one JSON object with duplicate-key rejection.
func objectFieldsStrict(raw json.RawMessage) (map[string]json.RawMessage, error) {
	trim := bytes.TrimSpace(raw)
	if string(trim) == "null" {
		return nil, fmt.Errorf("payload: must not be null")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("payload: must be an object")
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '{' {
		return nil, fmt.Errorf("payload: must be an object")
	}
	fields := map[string]json.RawMessage{}
	for dec.More() {
		ktok, err := dec.Token()
		if err != nil {
			return nil, fmt.Errorf("payload: malformed object")
		}
		key, ok := ktok.(string)
		if !ok {
			return nil, fmt.Errorf("payload: malformed object key")
		}
		if _, exists := fields[key]; exists {
			return nil, fmt.Errorf("payload: %s: duplicate key", key)
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, fmt.Errorf("payload: %s: malformed value: %s", key, shortErr(err))
		}
		fields[key] = v
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("payload: malformed object")
	}
	return fields, nil
}

func expectString(raw json.RawMessage, path string) (string, error) {
	if string(bytes.TrimSpace(raw)) == "null" {
		return "", fmt.Errorf("payload: %s: must not be null", path)
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return "", fmt.Errorf("payload: %s: must be a string", path)
	}
	if !utf8.ValidString(s) {
		return "", fmt.Errorf("payload: %s: is not valid UTF-8", path)
	}
	if strings.Contains(s, "\x00") {
		return "", fmt.Errorf("payload: %s: must not contain NUL", path)
	}
	return s, nil
}

func expectInt(raw json.RawMessage, path string) (int64, error) {
	if string(bytes.TrimSpace(raw)) == "null" {
		return 0, fmt.Errorf("payload: %s: must not be null", path)
	}
	trim := string(bytes.TrimSpace(raw))
	p := trim
	if strings.HasPrefix(p, "-") || strings.HasPrefix(p, "+") {
		p = p[1:]
	}
	if p == "" {
		return 0, fmt.Errorf("payload: %s: must be an integer", path)
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return 0, fmt.Errorf("payload: %s: must be an integer", path)
		}
	}
	var n json.Number = json.Number(trim)
	i64, err := n.Int64()
	if err != nil {
		return 0, fmt.Errorf("payload: %s: must be an integer", path)
	}
	return i64, nil
}

func decodeOne(data []byte, what string) (json.RawMessage, error) {
	if len(data) > MaxEnvelopeBytes {
		return nil, fmt.Errorf("payload: %s exceeds 16 KiB", what)
	}
	if !utf8.Valid(data) {
		return nil, fmt.Errorf("payload: %s is not valid UTF-8", what)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	var v json.RawMessage
	if err := dec.Decode(&v); err != nil {
		return nil, fmt.Errorf("payload: %s is malformed: %s", what, shortErr(err))
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != nil {
		if err.Error() != "EOF" {
			return nil, fmt.Errorf("payload: %s is malformed: %s", what, shortErr(err))
		}
	} else {
		return nil, fmt.Errorf("payload: %s has trailing JSON content", what)
	}
	return v, nil
}

// validateDeveloperEnvelope strictly validates one developer final envelope.
func validateDeveloperEnvelope(raw []byte, taskID, opID string) (outcome, summary, blockReason string, err error) {
	v, err := decodeOne(raw, "developer envelope")
	if err != nil {
		return "", "", "", err
	}
	fields, err := objectFieldsStrict(v)
	if err != nil {
		return "", "", "", err
	}
	allowed := map[string]bool{"version": true, "task_id": true, "operation_id": true, "outcome": true, "summary": true, "block_reason": true}
	for k := range fields {
		if !allowed[k] {
			return "", "", "", fmt.Errorf("payload: %s: unknown field", k)
		}
	}
	for _, k := range []string{"version", "task_id", "operation_id", "outcome", "summary", "block_reason"} {
		if _, ok := fields[k]; !ok {
			return "", "", "", fmt.Errorf("payload: %s: missing required field", k)
		}
	}
	ver, err := expectInt(fields["version"], "version")
	if err != nil {
		return "", "", "", err
	}
	if ver != 1 {
		return "", "", "", fmt.Errorf("payload: version: unsupported version")
	}
	gotTask, err := expectString(fields["task_id"], "task_id")
	if err != nil {
		return "", "", "", err
	}
	if gotTask != taskID {
		return "", "", "", fmt.Errorf("payload: task_id: does not match the active task")
	}
	gotOp, err := expectString(fields["operation_id"], "operation_id")
	if err != nil {
		return "", "", "", err
	}
	if gotOp != opID {
		return "", "", "", fmt.Errorf("payload: operation_id: does not match the active operation")
	}
	outcome, err = expectString(fields["outcome"], "outcome")
	if err != nil {
		return "", "", "", err
	}
	if outcome != "ready" && outcome != "blocked" {
		return "", "", "", fmt.Errorf("payload: outcome: must be \"ready\" or \"blocked\"")
	}
	summary, err = expectString(fields["summary"], "summary")
	if err != nil {
		return "", "", "", err
	}
	if strings.TrimSpace(summary) == "" {
		return "", "", "", fmt.Errorf("payload: summary: must be nonblank")
	}
	if len(summary) > 1024 {
		return "", "", "", fmt.Errorf("payload: summary: exceeds 1 KiB")
	}
	blockReason, err = expectString(fields["block_reason"], "block_reason")
	if err != nil {
		return "", "", "", err
	}
	if len(blockReason) > 1024 {
		return "", "", "", fmt.Errorf("payload: block_reason: exceeds 1 KiB")
	}
	if outcome == "ready" && strings.TrimSpace(blockReason) != "" {
		return "", "", "", fmt.Errorf("payload: block_reason: must be empty when outcome is ready")
	}
	if outcome == "blocked" && strings.TrimSpace(blockReason) == "" {
		return "", "", "", fmt.Errorf("payload: block_reason: must be nonblank when outcome is blocked")
	}
	return outcome, summary, blockReason, nil
}

// validateReviewVerdict strictly validates one structured review verdict.
func validateReviewVerdict(raw []byte, taskID, opID, candidate string, criteriaCount int) (verdict, summary, blockReason string, findings []Finding, decisions []string, handoff Handoff, err error) {
	v, err := decodeOne(raw, "review verdict")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	fields, err := objectFieldsStrict(v)
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	allowed := map[string]bool{"version": true, "task_id": true, "operation_id": true, "candidate_commit": true, "verdict": true, "summary": true, "block_reason": true, "findings": true, "decisions": true, "correction_handoff": true}
	for k := range fields {
		if !allowed[k] {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: %s: unknown field", k)
		}
	}
	for _, k := range []string{"version", "task_id", "operation_id", "candidate_commit", "verdict", "summary", "block_reason", "findings", "decisions", "correction_handoff"} {
		if _, ok := fields[k]; !ok {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: %s: missing required field", k)
		}
	}
	ver, err := expectInt(fields["version"], "version")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if ver != 1 {
		return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: version: unsupported version")
	}
	gotTask, err := expectString(fields["task_id"], "task_id")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if gotTask != taskID {
		return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: task_id: does not match the active task")
	}
	gotOp, err := expectString(fields["operation_id"], "operation_id")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if gotOp != opID {
		return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: operation_id: does not match the active review")
	}
	gotCand, err := expectString(fields["candidate_commit"], "candidate_commit")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if gotCand != candidate {
		return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: candidate_commit: does not match the reviewed candidate")
	}
	verdict, err = expectString(fields["verdict"], "verdict")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if verdict != "approved" && verdict != "changes_requested" && verdict != "blocked" {
		return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: verdict: must be \"approved\", \"changes_requested\" or \"blocked\"")
	}
	summary, err = expectString(fields["summary"], "summary")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if strings.TrimSpace(summary) == "" {
		return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: summary: must be nonblank")
	}
	if len(summary) > 1024 {
		return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: summary: exceeds 1 KiB")
	}
	blockReason, err = expectString(fields["block_reason"], "block_reason")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if len(blockReason) > 1024 {
		return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: block_reason: exceeds 1 KiB")
	}
	// Findings.
	fRaw, err := arrayStrict(fields["findings"], "findings")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if len(fRaw) > 12 {
		return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: findings: must have at most 12 entries")
	}
	seenIDs := map[string]bool{}
	for i, r := range fRaw {
		base := fmt.Sprintf("findings[%d]", i)
		fm, err := objectFieldsStrict(r)
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: %s: %v", base, err)
		}
		for _, k := range []string{"id", "severity", "criterion", "evidence", "action"} {
			if _, ok := fm[k]; !ok {
				return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: %s.%s: missing required field", base, k)
			}
		}
		for k := range fm {
			switch k {
			case "id", "severity", "criterion", "evidence", "action":
			default:
				return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: %s.%s: unknown field", base, k)
			}
		}
		id, err := expectString(fm["id"], base+".id")
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if strings.TrimSpace(id) == "" {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: %s.id: must be nonblank", base)
		}
		if seenIDs[id] {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: %s.id: duplicate finding ID", base)
		}
		seenIDs[id] = true
		sev, err := expectString(fm["severity"], base+".severity")
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if sev != "blocking" && sev != "improvement" && sev != "suggestion" {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: %s.severity: must be \"blocking\", \"improvement\" or \"suggestion\"", base)
		}
		crit, err := expectInt(fm["criterion"], base+".criterion")
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if crit < 0 || (criteriaCount >= 0 && crit > int64(criteriaCount)) {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: %s.criterion: criterion is out of range", base)
		}
		ev, err := expectString(fm["evidence"], base+".evidence")
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if strings.TrimSpace(ev) == "" {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: %s.evidence: must be nonblank", base)
		}
		if len(ev) > 1024 {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: %s.evidence: exceeds 1 KiB", base)
		}
		act, err := expectString(fm["action"], base+".action")
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if strings.TrimSpace(act) == "" {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: %s.action: must be nonblank", base)
		}
		if len(act) > 1024 {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: %s.action: exceeds 1 KiB", base)
		}
		findings = append(findings, Finding{ID: id, Severity: sev, Criterion: int(crit), Evidence: ev, Action: act})
	}
	// Decisions.
	dRaw, err := arrayStrict(fields["decisions"], "decisions")
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	if len(dRaw) > 8 {
		return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: decisions: must have at most 8 entries")
	}
	for i, r := range dRaw {
		p := fmt.Sprintf("decisions[%d]", i)
		s, err := expectString(r, p)
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		if strings.TrimSpace(s) == "" {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: %s: must be nonblank", p)
		}
		if len(s) > 1024 {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: %s: exceeds 1 KiB", p)
		}
		decisions = append(decisions, s)
	}
	if decisions == nil {
		decisions = []string{}
	}
	if findings == nil {
		findings = []Finding{}
	}
	// Handoff.
	hm, err := objectFieldsStrict(fields["correction_handoff"])
	if err != nil {
		return "", "", "", nil, nil, Handoff{}, err
	}
	for _, k := range []string{"defects", "affected_files", "recommended_fixes", "preservation_constraints", "acceptance_criteria", "regression_tests"} {
		if _, ok := hm[k]; !ok {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: correction_handoff.%s: missing required field", k)
		}
	}
	for k := range hm {
		switch k {
		case "defects", "affected_files", "recommended_fixes", "preservation_constraints", "acceptance_criteria", "regression_tests":
		default:
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: correction_handoff.%s: unknown field", k)
		}
	}
	getH := func(k string) (string, error) {
		s, err := expectString(hm[k], "correction_handoff."+k)
		if err != nil {
			return "", err
		}
		if len(s) > 1024 {
			return "", fmt.Errorf("payload: correction_handoff.%s: exceeds 1 KiB", k)
		}
		return s, nil
	}
	for _, k := range []string{"defects", "affected_files", "recommended_fixes", "preservation_constraints", "acceptance_criteria", "regression_tests"} {
		v, err := getH(k)
		if err != nil {
			return "", "", "", nil, nil, Handoff{}, err
		}
		switch k {
		case "defects":
			handoff.Defects = v
		case "affected_files":
			handoff.AffectedFiles = v
		case "recommended_fixes":
			handoff.RecommendedFixes = v
		case "preservation_constraints":
			handoff.PreservationConstraints = v
		case "acceptance_criteria":
			handoff.AcceptanceCriteria = v
		case "regression_tests":
			handoff.RegressionTests = v
		}
	}
	handoffEmpty := strings.TrimSpace(handoff.Defects) == "" && strings.TrimSpace(handoff.AffectedFiles) == "" && strings.TrimSpace(handoff.RecommendedFixes) == "" && strings.TrimSpace(handoff.PreservationConstraints) == "" && strings.TrimSpace(handoff.AcceptanceCriteria) == "" && strings.TrimSpace(handoff.RegressionTests) == ""
	handoffComplete := strings.TrimSpace(handoff.Defects) != "" && strings.TrimSpace(handoff.AffectedFiles) != "" && strings.TrimSpace(handoff.RecommendedFixes) != "" && strings.TrimSpace(handoff.PreservationConstraints) != "" && strings.TrimSpace(handoff.AcceptanceCriteria) != "" && strings.TrimSpace(handoff.RegressionTests) != ""
	blocking := 0
	for _, f := range findings {
		if f.Severity == "blocking" {
			blocking++
		}
	}
	switch verdict {
	case "approved":
		if blocking != 0 {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: verdict: approved must not contain blocking findings")
		}
		if strings.TrimSpace(blockReason) != "" {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: block_reason: must be empty when verdict is approved")
		}
		if !handoffEmpty {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: correction_handoff: must be empty when verdict is approved")
		}
	case "changes_requested":
		if blocking == 0 {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: verdict: changes_requested requires at least one blocking finding")
		}
		if strings.TrimSpace(blockReason) != "" {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: block_reason: must be empty when verdict is changes_requested")
		}
		if !handoffComplete {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: correction_handoff: changes_requested requires a complete handoff")
		}
	case "blocked":
		if strings.TrimSpace(blockReason) == "" {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: block_reason: must be nonblank when verdict is blocked")
		}
		if !handoffEmpty {
			return "", "", "", nil, nil, Handoff{}, fmt.Errorf("payload: correction_handoff: must be empty when verdict is blocked")
		}
	}
	return verdict, summary, blockReason, findings, decisions, handoff, nil
}

func arrayStrict(raw json.RawMessage, path string) ([]json.RawMessage, error) {
	trim := bytes.TrimSpace(raw)
	if string(trim) == "null" {
		return nil, fmt.Errorf("payload: %s: must not be null", path)
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	tok, err := dec.Token()
	if err != nil {
		return nil, fmt.Errorf("payload: %s: must be an array", path)
	}
	d, ok := tok.(json.Delim)
	if !ok || d != '[' {
		return nil, fmt.Errorf("payload: %s: must be an array", path)
	}
	var out []json.RawMessage
	for dec.More() {
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, fmt.Errorf("payload: %s: malformed array element: %s", path, shortErr(err))
		}
		out = append(out, v)
	}
	if _, err := dec.Token(); err != nil {
		return nil, fmt.Errorf("payload: %s: malformed array", path)
	}
	if out == nil {
		out = []json.RawMessage{}
	}
	return out, nil
}

// checkFinalFile enforces path identity, symlink rejection, regular-file
// type, permissions and size before the final file is read. Freshness is
// established by construction: Run reserves a single-use final path before
// launch and rejects any preexisting path, so a file present after confirmed
// cleanup must have been created by this turn. No timestamps are consulted;
// coarse filesystem granularity must not affect validity.
func checkFinalFile(finalPath, privateDir string) ([]byte, error) {
	cleanFinal := filepath.Clean(finalPath)
	cleanPriv := filepath.Clean(privateDir)
	if filepath.Dir(cleanFinal) != cleanPriv {
		return nil, fmt.Errorf("protocol: final path escapes the private directory")
	}
	// Lstat first so symlinks are rejected before following them.
	fi, err := os.Lstat(cleanFinal)
	if err != nil {
		return nil, fmt.Errorf("protocol: final file is missing: %v", err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		return nil, fmt.Errorf("protocol: final file must not be a symlink")
	}
	if !fi.Mode().IsRegular() {
		return nil, fmt.Errorf("protocol: final file must be a regular file")
	}
	if fi.Mode().Perm()&0o002 != 0 {
		return nil, fmt.Errorf("protocol: final file must not be world-writable")
	}
	if fi.Size() > MaxEnvelopeBytes {
		return nil, fmt.Errorf("protocol: final file exceeds 16 KiB")
	}
	data, err := os.ReadFile(cleanFinal)
	if err != nil {
		return nil, fmt.Errorf("protocol: final file is unreadable: %v", err)
	}
	if int64(len(data)) > MaxEnvelopeBytes {
		return nil, fmt.Errorf("protocol: final file exceeds 16 KiB")
	}
	return data, nil
}

func fillUsage(out *Result, st *streamState, req Request, interrupted bool) {
	annotateUsageScope(out, st, req.OpID)
	maybeFillQuotaFromState(out, st)
	// Conflicting session identities can never report complete coverage.
	conflictingSessions := len(st.sessions) != 1
	if conflictingSessions {
		out.Usage.Incomplete = true
	}
	if st.incomplete {
		out.Usage.Incomplete = true
	}
	// A mismatched resumed thread cannot produce either a delta or a reusable cursor.
	if req.ResumeSessionID != "" && (len(st.sessions) != 1 || st.sessions[0] != req.ResumeSessionID) {
		out.Usage.Incomplete = true
		return
	}
	if req.ResumeSessionID != "" && req.Baseline != nil &&
		(req.Baseline.SessionID != "" || req.Baseline.Scope != "") &&
		(req.Baseline.SessionID != req.ResumeSessionID || req.Baseline.Scope != UsageScopeCumulativeSnapshot) {
		out.Usage.Incomplete = true
		return
	}
	// Derive the observed cumulative counters from the single turn.completed.
	var obs *rawUsage
	if len(st.completedUsage) == 1 {
		ru := st.completedUsage[0]
		obs = &ru
	} else if len(st.completedUsage) > 1 {
		// Multiple completions are a protocol error; usage is contradictory.
		out.Usage.Incomplete = true
		return
	}
	if obs == nil || !obs.present {
		out.Usage.Incomplete = true
		if interrupted {
			out.Usage.Unattributed = true
		}
		return
	}
	// Normalize cached as read+write.
	var obsInput, obsOutput, obsCached, obsReason *int64
	obsInput = obs.input
	obsOutput = obs.output
	if obs.cachedIn != nil && obs.cacheWrite != nil {
		sum := *obs.cachedIn + *obs.cacheWrite
		obsCached = &sum
	} else if obs.cachedIn != nil {
		obsCached = obs.cachedIn
	} else if obs.cacheWrite != nil {
		obsCached = obs.cacheWrite
	}
	obsReason = obs.reasoning
	if obs.incomplete {
		out.Usage.Incomplete = true
	}
	// Populate the thread-scoped cumulative snapshot alongside the delta.
	// It carries the absolute observed counters so the next resumed turn
	// can seed its Baseline cursor, even when the current delta stays
	// unknown (for example a resumed turn without a cursor).
	populateSnapshot(out, st, req, obsInput, obsOutput, obsCached, obsReason, obs.incomplete)
	isFresh := req.ResumeSessionID == ""
	if isFresh {
		// Zero baseline.
		if obsInput != nil {
			v := *obsInput
			out.Usage.InputTokens = &v
		} else {
			out.Usage.Incomplete = true
		}
		if obsOutput != nil {
			v := *obsOutput
			out.Usage.OutputTokens = &v
		} else {
			out.Usage.Incomplete = true
		}
		if obsCached != nil {
			v := *obsCached
			out.Usage.CachedTokens = &v
		}
		if obsReason != nil {
			v := *obsReason
			out.Usage.ReasoningTokens = &v
		}
		if interrupted && (out.Usage.InputTokens != nil || out.Usage.OutputTokens != nil) {
			out.Usage.Unattributed = true
			out.Usage.Incomplete = true
		}
		return
	}
	// Resumed: require a cursor.
	if req.Baseline == nil {
		out.Usage.Incomplete = true
		if interrupted {
			out.Usage.Unattributed = true
		}
		return
	}
	base := req.Baseline
	if (base.SessionID != "" || base.Scope != "") &&
		(base.SessionID != st.sessions[0] || base.Scope != UsageScopeCumulativeSnapshot) {
		out.Usage.Incomplete = true
		return
	}
	delta := func(o, b *int64) (*int64, bool) {
		if o == nil || b == nil {
			return nil, false
		}
		if *o < *b {
			return nil, false
		}
		v := *o - *b
		return &v, true
	}
	if v, ok := delta(obsInput, base.InputTokens); ok {
		out.Usage.InputTokens = v
	} else {
		out.Usage.Incomplete = true
	}
	if v, ok := delta(obsOutput, base.OutputTokens); ok {
		out.Usage.OutputTokens = v
	} else {
		out.Usage.Incomplete = true
	}
	// Cached/reasoning are supplemental: missing baselines leave them unknown
	// without invalidating the chargeable delta, but mark incomplete.
	if base.CachedTokens != nil && obsCached != nil {
		if v, ok := delta(obsCached, base.CachedTokens); ok {
			out.Usage.CachedTokens = v
		} else {
			out.Usage.Incomplete = true
		}
	} else if obsCached != nil && base.CachedTokens == nil {
		// No baseline for supplemental: carry observed as lower bound?
		// Keep unknown to avoid inventing a delta.
		out.Usage.Incomplete = true
	} else if obsCached == nil {
		out.Usage.Incomplete = true
	}
	if base.ReasoningTokens != nil && obsReason != nil {
		if v, ok := delta(obsReason, base.ReasoningTokens); ok {
			out.Usage.ReasoningTokens = v
		} else {
			out.Usage.Incomplete = true
		}
	} else if obsReason != nil && base.ReasoningTokens == nil {
		out.Usage.Incomplete = true
	} else if obsReason == nil {
		out.Usage.Incomplete = true
	}
	if interrupted && (out.Usage.InputTokens != nil || out.Usage.OutputTokens != nil) {
		out.Usage.Unattributed = true
		out.Usage.Incomplete = true
	}
	if out.Usage.InputTokens == nil && out.Usage.OutputTokens == nil {
		out.Usage.Incomplete = true
	}
}

// annotateUsageScope preserves the cumulative scope and stable identity for
// this turn. It is set whenever exactly one native thread was evidenced,
// even when counters are unknown (for example a resumed turn without a
// cursor), so the ledger can distinguish a cumulative resume observation
// from per-step sums. The operation suffix keeps consecutive observations
// in one reused thread distinct. Absent counters stay nil.
func annotateUsageScope(out *Result, st *streamState, opID string) {
	out.Usage.Turns = st.turnCompleted
	if len(st.sessions) == 1 {
		out.Usage.SessionID = st.sessions[0]
		out.Usage.Scope = UsageScopeCumulativeDelta
		obs := st.sessions[0] + "#turns:" + fmt.Sprint(st.turnCompleted)
		if strings.TrimSpace(opID) != "" {
			obs += "#op:" + strings.TrimSpace(opID)
		}
		out.Usage.ObservationID = truncateBounded(obs, maxObservationID)
	} else {
		out.Usage.SessionID = ""
		out.Usage.Scope = ""
		out.Usage.ObservationID = ""
	}
}

// populateSnapshot records the validated absolute cumulative counters for
// the thread so the next resumed turn can seed its Baseline cursor. It is
// populated only when exactly one thread and one turn.completed with usable
// counters were evidenced; otherwise Snapshot stays nil. Absent counters
// stay nil and cached/reasoning stay supplemental.
func populateSnapshot(out *Result, st *streamState, req Request, obsInput, obsOutput, obsCached, obsReason *int64, obsIncomplete bool) {
	out.Snapshot = nil
	if len(st.sessions) != 1 || st.incomplete || (req.ResumeSessionID != "" && st.sessions[0] != req.ResumeSessionID) {
		return
	}
	if len(st.completedUsage) != 1 {
		return
	}
	ru := st.completedUsage[0]
	if !ru.present {
		return
	}
	if obsInput == nil && obsOutput == nil && obsCached == nil && obsReason == nil {
		return
	}
	snap := &Usage{
		SessionID: st.sessions[0],
		Scope:     UsageScopeCumulativeSnapshot,
		Turns:     st.turnCompleted,
	}
	if obsInput != nil {
		v := *obsInput
		snap.InputTokens = &v
	}
	if obsOutput != nil {
		v := *obsOutput
		snap.OutputTokens = &v
	}
	if obsCached != nil {
		v := *obsCached
		snap.CachedTokens = &v
	}
	if obsReason != nil {
		v := *obsReason
		snap.ReasoningTokens = &v
	}
	snap.Incomplete = obsIncomplete || obsInput == nil || obsOutput == nil
	obsID := st.sessions[0] + "#snapshot:" + fmt.Sprint(st.turnCompleted)
	if strings.TrimSpace(req.OpID) != "" {
		obsID += "#op:" + strings.TrimSpace(req.OpID)
	}
	snap.ObservationID = truncateBounded(obsID, maxObservationID)
	out.Snapshot = snap
}

func terminalMessageFromState(st *streamState) string {
	if st.turnFailed != nil {
		return st.turnFailed.message
	}
	if st.errorEvent != nil {
		return st.errorEvent.message
	}
	return ""
}

// quotaSignalFromState returns the first explicit quota/rate-limit signal
// found in either structured terminal event, independently of which arrived
// first. Generic terminals never hide an explicit quota signal carried by
// the other event.
func quotaSignalFromState(st *streamState) (kind, detail, session string) {
	if st.quotaObservation != nil {
		return quotaKind(st.quotaObservation.message), strings.TrimSpace(st.quotaObservation.message), st.quotaObservation.session
	}
	if st.turnFailed != nil {
		if k := quotaKind(st.turnFailed.message); k != "" {
			return k, strings.TrimSpace(st.turnFailed.message), st.turnFailed.session
		}
	}
	if st.errorEvent != nil {
		if k := quotaKind(st.errorEvent.message); k != "" {
			return k, strings.TrimSpace(st.errorEvent.message), st.errorEvent.session
		}
	}
	return "", "", ""
}

func maybeFillQuotaFromState(out *Result, st *streamState) {
	kind, detail, session := quotaSignalFromState(st)
	if kind == "" {
		return
	}
	out.Quota.Known = true
	out.Quota.Kind = kind
	out.Quota.Detail = truncateBounded(detail, maxQuotaDetail)
	if len(st.sessions) == 1 {
		out.Quota.SessionID = st.sessions[0]
	} else if session != "" {
		out.Quota.SessionID = session
	} else if out.SessionID != "" {
		out.Quota.SessionID = out.SessionID
	}
	// The reset hint may arrive in either terminal event (turn.failed vs
	// error) when both are present; retain it from whichever evidences it.
	out.Quota.ResetHint = extractResetHint(detail)
	if out.Quota.ResetHint == "" {
		if st.turnFailed != nil {
			out.Quota.ResetHint = extractResetHint(st.turnFailed.message)
		}
		if out.Quota.ResetHint == "" && st.errorEvent != nil {
			out.Quota.ResetHint = extractResetHint(st.errorEvent.message)
		}
	}
}

// fillQuota retains a bounded structured quota observation when either
// structured terminal message carries an explicit quota or rate-limit
// signal. It collects the first explicit signal independently of terminal
// precedence so a generic terminal cannot hide a later quota signal.
// Permission and generic provider terminals leave Quota unknown, and
// arbitrary prose never populates it.
func fillQuota(out *Result, st *streamState, terminalMsg string) {
	out.Quota = Quota{}
	// Prefer an explicit signal from either terminal event over the
	// precedence-chosen message.
	if kind, detail, session := quotaSignalFromState(st); kind != "" {
		out.Quota.Known = true
		out.Quota.Kind = kind
		out.Quota.Detail = truncateBounded(detail, maxQuotaDetail)
		if len(st.sessions) == 1 {
			out.Quota.SessionID = st.sessions[0]
		} else if session != "" {
			out.Quota.SessionID = session
		} else if out.SessionID != "" {
			out.Quota.SessionID = out.SessionID
		}
		out.Quota.ResetHint = extractResetHint(detail)
		if out.Quota.ResetHint == "" {
			if st.turnFailed != nil {
				out.Quota.ResetHint = extractResetHint(st.turnFailed.message)
			}
			if out.Quota.ResetHint == "" && st.errorEvent != nil {
				out.Quota.ResetHint = extractResetHint(st.errorEvent.message)
			}
		}
		return
	}
	kind := quotaKind(terminalMsg)
	if kind == "" {
		return
	}
	out.Quota.Known = true
	out.Quota.Kind = kind
	out.Quota.Detail = truncateBounded(strings.TrimSpace(terminalMsg), maxQuotaDetail)
	if len(st.sessions) == 1 {
		out.Quota.SessionID = st.sessions[0]
	} else if st.turnFailed != nil && st.turnFailed.session != "" {
		out.Quota.SessionID = st.turnFailed.session
	} else if st.errorEvent != nil && st.errorEvent.session != "" {
		out.Quota.SessionID = st.errorEvent.session
	} else if out.SessionID != "" {
		out.Quota.SessionID = out.SessionID
	}
	out.Quota.ResetHint = extractResetHint(terminalMsg)
	if out.Quota.ResetHint == "" {
		if st.turnFailed != nil {
			out.Quota.ResetHint = extractResetHint(st.turnFailed.message)
		}
		if out.Quota.ResetHint == "" && st.errorEvent != nil {
			out.Quota.ResetHint = extractResetHint(st.errorEvent.message)
		}
	}
}

var resetHintRe = regexp.MustCompile(`(?i)resets?\s+(?:at|in)\s+[^\n\r]{1,64}`)

// extractResetHint retains a bounded reset hint (for example
// "resets at 12:00") when the structured message evidences one.
func extractResetHint(message string) string {
	m := resetHintRe.FindString(message)
	if m == "" {
		return ""
	}
	m = strings.TrimSpace(m)
	return truncateBounded(m, maxResetHint)
}

func truncateBounded(s string, max int) string {
	s = strings.ReplaceAll(s, "\x00", "�")
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
	}
	if len(s) <= max {
		return s
	}
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

func boundedDetail(s string) string {
	s = strings.ReplaceAll(s, "\x00", "�")
	if !utf8.ValidString(s) {
		s = strings.ToValidUTF8(s, "�")
	}
	if len(s) > 2048 {
		limit := 2048
		for limit > 0 && !utf8.RuneStart(s[limit]) {
			limit--
		}
		s = s[:limit]
	}
	return s
}

func firstNonEmpty(vs ...string) string {
	for _, v := range vs {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func mapErr(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// Run executes one Codex review or bounded lead-implementation turn through
// the managed runner.
//
// Invocation state, stream buffers and session observations stay local to this
// call. Probes and the paid launch use the same wrapper, canonical worktree
// and native profile. A missing mandatory capability blocks the paid launch.
func Run(ctx context.Context, runner *process.Runner, cfg Config, req Request, caps Capabilities, observe Observer) (Result, error) {
	var out Result
	out.Cleanup = process.CleanupUnknown.String()
	if runner == nil {
		return out, fmt.Errorf("codex: runner is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Capability gate before paid work.
	if !caps.SupportsNoDaemon || !caps.SupportsJSON || !caps.SupportsResume || !caps.SupportsSchema || !caps.SupportsFinalFile || !caps.SupportsConfigOverride {
		out.ErrorKind = KindInvocation
		out.Detail = boundedDetail("codex: missing mandatory capability: preflight required before paid launch")
		return out, nil
	}
	if needsStrict(cfg) && !caps.SupportsStrictConfig {
		out.ErrorKind = KindInvocation
		out.Detail = boundedDetail("codex: missing mandatory capability: --strict-config required before paid launch")
		return out, nil
	}
	out.Version = caps.Version
	out.Warning = caps.Warning
	if err := validateRequest(cfg, req); err != nil {
		out.ErrorKind = KindInvocation
		out.Detail = boundedDetail("codex: " + shortErr(err))
		return out, nil
	}
	schemaPath := SchemaPath(req.PrivateDir, req.OpID)
	finalPath := FinalPath(req.PrivateDir, req.OpID)
	schemaText, serr := SchemaForPurpose(req.Purpose)
	if serr != nil {
		out.ErrorKind = KindInvocation
		out.Detail = boundedDetail("codex: " + shortErr(serr))
		return out, nil
	}
	// Allocate the schema and a single-use final output path in the private
	// dir. Freshness is established by construction: an atomic exclusive
	// claim is created before launch and any preexisting final path is
	// rejected before launch, so a file present after confirmed cleanup
	// must have been created by this turn. No timestamps are consulted.
	// The final file must not be followed if it is a symlink.
	if err := ensurePrivateDir(req.PrivateDir); err != nil {
		out.ErrorKind = KindInvocation
		out.Detail = boundedDetail(shortErr(err))
		return out, nil
	}
	claimPath := ClaimPath(req.PrivateDir, req.OpID)
	if err := claimOperation(claimPath); err != nil {
		msg := shortErr(err)
		if strings.Contains(msg, "duplicate") {
			out.ErrorKind = KindProtocol
		} else {
			out.ErrorKind = KindInvocation
		}
		out.Detail = boundedDetail(msg)
		return out, nil
	}
	if err := os.WriteFile(schemaPath, []byte(schemaText), 0o600); err != nil {
		out.ErrorKind = KindInvocation
		out.Detail = boundedDetail("codex: cannot allocate schema file")
		return out, nil
	}
	if fi, err := os.Lstat(finalPath); err == nil {
		if fi.Mode()&os.ModeSymlink != 0 {
			out.ErrorKind = KindProtocol
			out.Detail = boundedDetail("codex: invalid final file: protocol: final file must not be a symlink (preexists before launch)")
			return out, nil
		}
		out.ErrorKind = KindProtocol
		out.Detail = boundedDetail("codex: invalid final file: protocol: final file is stale (preexists before launch)")
		return out, nil
	} else if !os.IsNotExist(err) {
		out.ErrorKind = KindInvocation
		out.Detail = boundedDetail("codex: cannot allocate final file")
		return out, nil
	}
	spec, berr := BuildSpec(cfg, req, schemaPath, finalPath)
	if berr != nil {
		out.ErrorKind = KindInvocation
		out.Detail = boundedDetail("codex: " + shortErr(berr))
		return out, nil
	}
	// Synchronous first-ID reporting with cancellation on persistence failure.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	var observedFirst string
	var observerFailed string
	var streamLimit string
	var streamParsed int64
	var lineBuf []byte
	validateFrame := func(line []byte) (sess string, ok bool) {
		if int64(len(line)) > MaxLineBytes {
			return "", false
		}
		trim := bytes.TrimSpace(line)
		if len(trim) == 0 {
			return "", false
		}
		if !bytes.HasPrefix(trim, []byte("{")) && !bytes.HasPrefix(trim, []byte("[")) {
			return "", false
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trim, &obj); err != nil {
			return "", false
		}
		typeRaw, has := obj["type"]
		if !has {
			return "", false
		}
		var typ string
		if err := json.Unmarshal(typeRaw, &typ); err != nil || typ != "thread.started" {
			return "", false
		}
		id := extractThreadID(obj)
		if id == "" || !validSessionID(id) {
			return "", false
		}
		return id, true
	}
	spec.OnStdout = func(chunk []byte) {
		mu.Lock()
		defer mu.Unlock()
		if streamLimit != "" {
			return
		}
		streamParsed += int64(len(chunk))
		if streamParsed > MaxParsedBytes {
			streamLimit = "output-limit: parsed output exceeds 32 MiB"
			cancel()
			return
		}
		lineBuf = append(lineBuf, chunk...)
		if int64(len(lineBuf)) > MaxLineBytes && bytes.IndexByte(lineBuf, '\n') < 0 {
			streamLimit = "output-limit: JSONL line exceeds 256 KiB"
			cancel()
			return
		}
		for {
			idx := bytes.IndexByte(lineBuf, '\n')
			if idx < 0 {
				break
			}
			line := append([]byte(nil), lineBuf[:idx]...)
			lineBuf = append([]byte(nil), lineBuf[idx+1:]...)
			if int64(len(line)) > MaxLineBytes {
				streamLimit = "output-limit: JSONL line exceeds 256 KiB"
				cancel()
				return
			}
			sess, ok := validateFrame(line)
			if !ok {
				continue
			}
			if req.ResumeSessionID != "" && sess != req.ResumeSessionID {
				continue
			}
			if observedFirst == "" {
				observedFirst = sess
				if observe != nil {
					if oerr := observe(sess); oerr != nil {
						observerFailed = shortErr(oerr)
						cancel()
					}
				}
			}
		}
		if int64(len(lineBuf)) > MaxLineBytes {
			if int64(len(lineBuf)) > MaxLineBytes+1024 {
				lineBuf = lineBuf[len(lineBuf)-int(MaxLineBytes):]
			}
		}
	}
	spec.OnStart = req.OnStart
	spec.StartGuard = req.StartGuard
	pres, runErr := runner.Run(runCtx, spec)
	out.Started = pres.Started
	if runErr != nil {
		out.ErrorKind = KindCancelled
		out.Detail = boundedDetail("codex: launch fenced: " + shortErr(runErr))
		out.Cleanup = process.CleanupUnknown.String()
		return out, nil
	}
	out.ExitCode = pres.ExitCode
	out.Exited = pres.Exited
	out.Signaled = pres.Signaled
	out.Signal = pres.Signal
	out.TimedOut = pres.TimedOut
	out.Cancelled = pres.Cancelled
	out.Cleanup = pres.Cleanup.String()
	out.CleanupDetail = boundedDetail(pres.CleanupDetail)
	mu.Lock()
	obsFail := observerFailed
	limitFail := streamLimit
	mu.Unlock()
	if limitFail != "" {
		out.ErrorKind = KindTransport
		out.Detail = boundedDetail("codex: " + limitFail)
		fillUsage(&out, &streamState{}, req, true)
		return out, nil
	}
	if obsFail != "" {
		out.ErrorKind = KindCancelled
		out.Cancelled = true
		out.Detail = boundedDetail("codex: session observer persistence failed, cancelled: " + obsFail)
		return out, nil
	}
	if ctx.Err() != nil && !pres.Started {
		out.ErrorKind = KindCancelled
		out.Detail = boundedDetail("codex: execution interrupted before launch")
		return out, nil
	}
	if !pres.Started {
		out.ErrorKind = KindInvocation
		out.Detail = boundedDetail("codex: not started: " + pres.LaunchError)
		return out, nil
	}
	if pres.Cleanup != process.CleanupConfirmed {
		out.ErrorKind = KindCancelled
		out.Detail = boundedDetail("codex: cleanup unconfirmed: " + pres.CleanupDetail)
		st := parseAll(pres.Stdout)
		fillUsage(&out, st, req, true)
		if len(st.sessions) == 1 {
			out.SessionID = st.sessions[0]
		}
		return out, nil
	}
	if pres.StdoutTruncated || pres.StderrTruncated {
		out.ErrorKind = KindTransport
		out.Detail = boundedDetail("codex: output-limit: stream truncated")
		st := parseAll(pres.Stdout)
		fillUsage(&out, st, req, true)
		return out, nil
	}
	if pres.TimedOut {
		out.ErrorKind = KindCancelled
		out.Detail = boundedDetail("codex: timed out")
		st := parseAll(pres.Stdout)
		fillUsage(&out, st, req, true)
		if len(st.sessions) == 1 {
			out.SessionID = st.sessions[0]
		}
		return out, nil
	}
	if pres.Cancelled {
		// Observer-triggered cancels already returned; remaining cancels
		// are deadline/parent cancellations.
		out.ErrorKind = KindCancelled
		out.Detail = boundedDetail("codex: cancelled")
		st := parseAll(pres.Stdout)
		fillUsage(&out, st, req, true)
		if len(st.sessions) == 1 {
			out.SessionID = st.sessions[0]
		}
		return out, nil
	}
	if pres.Signaled {
		out.ErrorKind = KindCancelled
		out.Detail = boundedDetail("codex: exited by signal: " + pres.Signal)
		st := parseAll(pres.Stdout)
		fillUsage(&out, st, req, true)
		return out, nil
	}
	// Drain stdout strictly; stderr stays independent.
	st := &streamState{}
	lines := bytes.Split(pres.Stdout, []byte("\n"))
	trailingPartial := false
	if len(pres.Stdout) > 0 && pres.Stdout[len(pres.Stdout)-1] != '\n' {
		trailingPartial = true
	}
	for i, line := range lines {
		if i == len(lines)-1 && len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if len(bytes.TrimSpace(line)) == 0 {
			st.parsedB += int64(len(line)) + 1
			continue
		}
		fatal := parseStreamLine(line, st)
		if fatal != "" {
			// Any fatal after validated usage marks the stream incomplete
			// so a malformed tail after valid usage never reports complete
			// coverage.
			st.incomplete = true
			if strings.HasPrefix(fatal, "transport:") || strings.HasPrefix(fatal, "output-limit:") {
				out.ErrorKind = KindTransport
			} else {
				out.ErrorKind = KindProtocol
			}
			if trailingPartial && i == len(lines)-1 && strings.HasPrefix(fatal, "transport:") {
				out.Detail = boundedDetail("codex: partial terminal frame: " + fatal)
			} else {
				out.Detail = boundedDetail("codex: " + fatal)
			}
			fillUsage(&out, st, req, false)
			if len(st.sessions) == 1 {
				out.SessionID = st.sessions[0]
			}
			return out, nil
		}
	}
	if st.parsedB > MaxParsedBytes {
		out.ErrorKind = KindTransport
		out.Detail = boundedDetail("codex: output-limit: parsed output exceeds 32 MiB")
		return out, nil
	}
	// Session evidence: exactly one valid thread ID, matching resume.
	if len(st.sessions) == 0 {
		out.ErrorKind = KindProtocol
		out.Detail = boundedDetail("codex: session_unverified: missing required session evidence")
		fillUsage(&out, st, req, false)
		return out, nil
	}
	if len(st.sessions) > 1 {
		out.ErrorKind = KindProtocol
		out.Detail = boundedDetail("codex: session_unverified: conflicting session identities")
		out.SessionID = st.sessions[0]
		fillUsage(&out, st, req, false)
		return out, nil
	}
	out.SessionID = st.sessions[0]
	if req.ResumeSessionID != "" && out.SessionID != req.ResumeSessionID {
		out.ErrorKind = KindProtocol
		out.Detail = boundedDetail("codex: session_unverified: returned session does not match resumed session")
		fillUsage(&out, st, req, false)
		return out, nil
	}
	// Recognized terminal errors take precedence over any envelope.
	terminalMsg := firstNonEmpty(mapErr(nil), "")
	if st.turnFailed != nil {
		terminalMsg = st.turnFailed.message
	} else if st.errorEvent != nil {
		terminalMsg = st.errorEvent.message
	}
	if terminalMsg != "" {
		kind := classifyTerminal(terminalMsg)
		// An explicit quota/rate-limit signal collected from either
		// terminal event survives a generic terminal that arrived first.
		if qk, _, _ := quotaSignalFromState(st); qk != "" {
			if qk == QuotaKindQuota {
				kind = KindQuota
			} else {
				kind = KindProvider
			}
		}
		switch kind {
		case KindQuota:
			out.ErrorKind = KindQuota
		case KindProvider:
			out.ErrorKind = KindProvider
		case KindPermission:
			out.ErrorKind = KindPermission
		default:
			out.ErrorKind = KindProtocol
		}
		out.Detail = boundedDetail("codex: terminal error: " + strings.TrimSpace(terminalMsg))
		if !pres.Exited || pres.ExitCode != 0 {
			out.Detail = boundedDetail(out.Detail + fmt.Sprintf(" (exit %d)", pres.ExitCode))
		}
		fillUsage(&out, st, req, false)
		fillQuota(&out, st, terminalMsg)
		return out, nil
	}
	// Fallback for nonzero exit without a structured error. Stderr prose
	// maps to permission only; it never triggers provider/quota.
	if !pres.Exited || pres.ExitCode != 0 {
		tail := string(pres.Stderr)
		if len(tail) > 8<<10 {
			tail = tail[len(tail)-8<<10:]
		}
		if k := classifyStderrPermission(tail); k != "" {
			out.ErrorKind = k
			out.Detail = boundedDetail("codex: " + k + " error: exit " + fmt.Sprint(pres.ExitCode))
		} else {
			out.ErrorKind = KindInvocation
			out.Detail = boundedDetail(fmt.Sprintf("codex: process exit %d", pres.ExitCode))
		}
		fillUsage(&out, st, req, false)
		return out, nil
	}
	// Require zero exit (checked), confirmed cleanup (checked) and matching
	// thread (checked) plus exactly one turn.completed before the final file.
	if st.turnCompleted != 1 {
		out.ErrorKind = KindProtocol
		if st.turnCompleted == 0 {
			out.Detail = boundedDetail("codex: missing turn.completed evidence")
		} else {
			out.Detail = boundedDetail("codex: multiple turn.completed events")
		}
		fillUsage(&out, st, req, false)
		return out, nil
	}
	data, ferr := checkFinalFile(finalPath, req.PrivateDir)
	if ferr != nil {
		out.ErrorKind = KindProtocol
		out.Detail = boundedDetail("codex: invalid final file: " + shortErr(ferr))
		fillUsage(&out, st, req, false)
		return out, nil
	}
	if req.Purpose == PurposeReview {
		verdict, summary, reason, findings, decisions, handoff, verr := validateReviewVerdict(data, req.TaskID, req.OpID, req.CandidateCommit, req.CriteriaCount)
		if verr != nil {
			out.ErrorKind = KindProtocol
			out.InvalidPayload = true
			out.Detail = boundedDetail("codex: invalid review verdict: " + shortErr(verr))
			fillUsage(&out, st, req, false)
			return out, nil
		}
		out.Verdict = verdict
		out.Summary = summary
		out.BlockReason = reason
		out.Findings = findings
		out.Decisions = decisions
		out.Correction = handoff
		out.ErrorKind = KindOK
		out.Detail = boundedDetail("codex: " + verdict)
		fillUsage(&out, st, req, false)
		return out, nil
	}
	outcome, summary, reason, verr := validateDeveloperEnvelope(data, req.TaskID, req.OpID)
	if verr != nil {
		out.ErrorKind = KindProtocol
		out.InvalidPayload = true
		out.Detail = boundedDetail("codex: invalid implementation payload: " + shortErr(verr))
		fillUsage(&out, st, req, false)
		return out, nil
	}
	out.Outcome = outcome
	out.Summary = summary
	out.BlockReason = reason
	out.ErrorKind = KindOK
	out.Detail = boundedDetail("codex: " + outcome)
	fillUsage(&out, st, req, false)
	return out, nil
}

func parseAll(stdout []byte) *streamState {
	st := &streamState{}
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		_ = parseStreamLine(line, st)
	}
	return st
}
