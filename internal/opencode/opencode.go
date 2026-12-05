// Package opencode implements the native OpenCode developer adapter.
//
// MVP-10 builds on the MVP-03 managed process runner and the accepted MVP-07
// execution contract. The adapter translates one controller-supplied developer
// turn into a managed subprocess invocation and returns typed observations.
// The controller remains the sole workflow and snapshot writer; this package
// keeps all invocation state, stream buffers and session observations local
// to each operation and never writes snapshots.
//
// Compatibility baseline: OpenCode CLI 2.4.3 as observed in ADR 0001.
// Native event names stay in this package. Health checks and session metadata
// lookups are bounded managed subprocesses with zero inference.
//
// Pinned-version evidence (synthetic, labeled; authoritative source is the
// pinned OpenCode v2.4.3 upstream: packages/cli/src/run/noninteractive.ts
// renderer and packages/cli/src/commands/handlers/session/list.ts):
//   - OpenCode v2.4.3 run --format json emits newline-delimited JSON objects
//     {type, timestamp, sessionID, part?, error?}. Recognized top-level types
//     used here are "step_start", "step_finish", "text", "reasoning",
//     "tool_use" and "error". Unknown well-formed types (for example
//     "background_wait", "retry") are ignored after bounds checks.
//   - Each recognized event carries the canonical top-level "sessionID". No
//     alternative key is accepted for stream events; the validated top-level
//     session ID is the native session reference and must match the requested
//     resume ID before the durable observer is invoked.
//   - Text fragments belong to an assistant message and an emitted part ID.
//     Reconciliation can emit a different ID for the same logical part. The
//     CLI omits the live ordinal, so an ambiguous final projected part cannot
//     be joined to a live part. See testdata/pinned-2.4.3-parser.txt.
//   - "step_finish" optionally carries per-step usage under part.tokens with
//     the pinned TokenUsage.Info shape {input, output, reasoning,
//     cache:{read,write}} and the step identity under part.id. Deduplication
//     is by (sessionID, part.id) when present; a repeated part.id counts once.
//     Earlier steps with usage and a final usage-less step_finish (or a missing
//     tail, cf. anomalyco/opencode#53207 where 9/9 completed runs ended on
//     text) keep a valid envelope with partial (Incomplete) usage as a lower
//     bound rather than failing.
//   - Terminal failures are carried under error:{type,message} and the
//     structured error.type (not code) drives permission/provider
//     classification. Arbitrary stdout/stderr prose never drives a provider
//     hold; nonzero-exit fallback consults stderr for permission signals only.
//   - Session listing is project-wide and each entry carries {id, directory
//     (plus title/updated/created/projectId)}. Resume lookup binds the exact
//     ID match to the approved worktree directory and to the same wrapper and
//     profile used for the paid turn, and rejects ambiguous (duplicate-ID)
//     records.
//   - Effect 4.1.0 forwards operands after "--" to the active subcommand.
//     OpenCode 2.4.3 and 2.4.4 pin the same parser artifact (see testdata).
//     Other versions require explicit end-of-options help. JSON must be
//     listed on the "--format" declaration in both commands' help.
package opencode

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
	// MaxPromptBytes bounds one developer prompt including envelope and evidence.
	MaxPromptBytes = 16 << 10
	// MaxLineBytes bounds one JSONL line.
	MaxLineBytes = 256 << 10
	// MaxParsedBytes bounds total parsed output per invocation.
	MaxParsedBytes = 32 << 10 << 10
	// MaxEnvelopeBytes bounds the final developer envelope object.
	MaxEnvelopeBytes = 16 << 10
	// MaxDiagnosticsBytes bounds tolerated non-JSON wrapper diagnostics.
	MaxDiagnosticsBytes = 256 << 10
	// MaxDiagnosticsLines bounds the number of tolerated diagnostics lines.
	MaxDiagnosticsLines = 1000
	// MaxStepUsageRecords bounds normalized per-part records returned per call.
	MaxStepUsageRecords = 4096
	// SessionListMaxCount is the approved listing bound for resume lookup.
	SessionListMaxCount = 100
	// PinnedVersion is the ADR 0001 compatibility baseline.
	PinnedVersion = "2.4.3"
	// ProbeTimeout bounds each inference-free probe.
	ProbeTimeout = 15 * time.Second
	// ProbeMaxOutput bounds probe capture per stream.
	ProbeMaxOutput = 64 << 10
	// RunMaxOutput bounds each paid stream (matches the 32 MiB parsed bound).
	RunMaxOutput = 32 << 10 << 10
)

// Error kinds returned in Result.ErrorKind. Empty means a valid envelope
// (ready or blocked) with no transport/protocol failure.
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

// Usage scopes and quota kinds for MVP-13 native observations.
//
// OpenCode step_finish tokens are per-step deltas summed within one
// invocation (scope per-step-sum). They are disjoint by (session, part)
// identity; a repeated part counts once. Codex turn.completed tokens are
// cumulative session counters requiring a baseline delta (see codex
// package); the scope labels here keep the two families distinct so the
// durable ledger never mixes a resume-cumulative observation with a
// per-step sum. Cached and reasoning tokens are supplemental breakdowns:
// the chargeable metric is input plus output only where both map reliably,
// and cached/reasoning are never summed into input/output.
const (
	// UsageScopePerStepSum labels a sum of disjoint per-step observations
	// from a single invocation.
	UsageScopePerStepSum = "per-step-sum"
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

// Config is the approved operator profile for one developer turn.
type Config struct {
	// EntryPath is the resolved absolute entry executable.
	EntryPath string
	// EntrySHA256 pins the approved executable identity. When non-empty the
	// adapter rechecks it before use and refuses drift.
	EntrySHA256 string
	// WrapperArgs are literal entrypoint arguments placed before native args.
	WrapperArgs []string
	// CliArgs follows the OpenCode allowlist: --agent NAME, --title TITLE and
	// --archived at most once each. It must not override prompt, workspace,
	// protocol, sandbox or isolation.
	CliArgs []string
	// Model is the operator native CLI value provider/model with an optional
	// embedded #variant.
	Model string
	// Reasoning is the configured variant. It must be empty when Model embeds
	// a variant.
	Reasoning string
	// InheritEnv and Env build the child-scoped environment.
	InheritEnv []string
	Env        map[string]string
}

// Request is one controller-supplied developer turn.
type Request struct {
	RunID           string
	TaskID          string
	OpID            string
	Purpose         string
	WorkDir         string
	Prompt          string
	ResumeSessionID string
	Deadline        time.Duration
	ParentEnv       []string
	// OnStart observes the paid subprocess only, after any metadata lookup.
	OnStart    func(pid int)
	StartGuard func(start func() error) error
}

// Observer synchronously records the first trustworthy session ID during the
// stream for durable recording. If persistence fails it returns an error and
// the adapter cancels through the runner.
type Observer func(sessionID string) error

// Usage is normalized per-invocation token observation. Nil means the
// measurement was missing and is recorded explicitly as unknown.
//
// Scope is UsageScopePerStepSum when the counters below sum disjoint
// per-step step_finish observations from this invocation; it is empty when
// no session was evidenced. SessionID is the native session the counters
// belong to (exactly one validated sessionID), empty when unknown or
// ambiguous. ObservationID is the stable bounded identity
// "<session>#steps:<counted>#op:<opID>" distinguishing this per-step sum
// from a cumulative resume observation and from other operations reusing
// the same session with equal step counts; empty when no session was
// evidenced. CountedSteps is the number of distinct (session, part)
// step_finish records summed. Incomplete marks partial or lower-bound
// coverage; absent counters stay nil and are never zero-filled.
// Unattributed marks deltas spanning an interrupted invocation.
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
	CountedSteps    int
}

// StepUsageObservation is one validated, deduplicated native step_finish
// measurement. SessionID+PartID is its stable cross-invocation identity.
// Nil counters were absent in the native event and remain unknown.
type StepUsageObservation struct {
	SessionID                                                string
	PartID                                                   string
	InputTokens, OutputTokens, CachedTokens, ReasoningTokens *int64
}

// Quota is a bounded structured quota or rate-limit observation. Known is
// true only when a reliable structured native error (error.type/message)
// carries an explicit quota or rate-limit signal; arbitrary stdout/stderr
// prose never sets it. Kind is QuotaKindQuota or QuotaKindRateLimit when
// Known. Detail is the bounded excerpt of the structured message, SessionID
// is the session where the signal was observed, and ResetHint is the bounded
// reset hint (for example "resets at 12:00") when evidenced, else empty.
// Quota never predicts billing and never unlocks work on a timer.
type Quota struct {
	Known     bool
	Kind      string
	Detail    string
	SessionID string
	ResetHint string
}

// Result is the typed observation for one invocation.
type Result struct {
	SessionID   string
	Outcome     string // "ready", "blocked" or "" when no valid envelope
	Summary     string
	BlockReason string
	Usage       Usage
	// StepUsage contains at most MaxStepUsageRecords unique native parts.
	// When truncated, Usage.Incomplete is true. Mixed sessions or contradictory
	// duplicates suppress the collection entirely.
	StepUsage     []StepUsageObservation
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
	Version               string
	UnknownVersion        bool
	Warning               string
	SupportsStandalone    bool
	SupportsJSON          bool
	SupportsModel         bool
	SupportsSession       bool
	SupportsSessionList   bool
	SupportsEndOfOptions  bool
	EndOfOptionsViaPinned bool
}

var versionLine = regexp.MustCompile(`(?m)^[ \t]*(?:opencode[ \t]+)?v?(\d+\.\d+\.\d+(?:[-+][\w.+-]+)?)[ \t\r]*$`)

// RenderModel renders provider/model[#variant] and rejects an embedded
// variant combined with a separate reasoning setting.
func RenderModel(model, reasoning string) (string, error) {
	if !utf8.ValidString(model) || strings.Contains(model, "\x00") {
		return "", fmt.Errorf("opencode: model is not valid UTF-8")
	}
	if strings.TrimSpace(model) == "" {
		return "", fmt.Errorf("opencode: model must be nonblank")
	}
	if strings.Contains(model, "#") {
		if reasoning != "" {
			return "", fmt.Errorf("opencode: reasoning must be empty when model embeds a variant")
		}
		parts := strings.Split(model, "#")
		if len(parts) != 2 {
			return "", fmt.Errorf("opencode: model must contain at most one variant separator")
		}
		base, variant := parts[0], parts[1]
		if err := checkModelBase(base); err != nil {
			return "", err
		}
		if err := checkVariant(variant); err != nil {
			return "", err
		}
		return model, nil
	}
	if err := checkModelBase(model); err != nil {
		return "", err
	}
	if reasoning == "" {
		return model, nil
	}
	if !utf8.ValidString(reasoning) || strings.Contains(reasoning, "\x00") {
		return "", fmt.Errorf("opencode: reasoning is not valid UTF-8")
	}
	if err := checkVariant(reasoning); err != nil {
		return "", err
	}
	return model + "#" + reasoning, nil
}

func checkModelBase(base string) error {
	if !strings.Contains(base, "/") {
		return fmt.Errorf("opencode: model must be provider/model")
	}
	slash := strings.Index(base, "/")
	provider, rest := base[:slash], base[slash+1:]
	if strings.TrimSpace(provider) == "" || strings.TrimSpace(rest) == "" {
		return fmt.Errorf("opencode: model must be provider/model")
	}
	if strings.Contains(provider, "#") || strings.Contains(rest, "#") {
		return fmt.Errorf("opencode: model base must not contain variant separator")
	}
	if strings.ContainsAny(provider, " \t\n\r") || strings.ContainsAny(rest, " \t\n\r") {
		return fmt.Errorf("opencode: model must not contain whitespace")
	}
	return nil
}

func checkVariant(v string) error {
	if strings.TrimSpace(v) == "" {
		return fmt.Errorf("opencode: variant must be nonblank")
	}
	if strings.ContainsAny(v, "#/ \t\n\r") {
		return fmt.Errorf("opencode: variant must not contain separators or whitespace")
	}
	return nil
}

// ValidateCliArgs enforces the OpenCode extras allowlist at most once each.
func ValidateCliArgs(args []string) error {
	seen := map[string]bool{}
	i := 0
	for i < len(args) {
		tok := args[i]
		switch tok {
		case "--agent", "--title":
			if seen[tok] {
				return fmt.Errorf("opencode: duplicate flag %q", tok)
			}
			seen[tok] = true
			if i+1 >= len(args) {
				return fmt.Errorf("opencode: flag %q requires a value", tok)
			}
			val := args[i+1]
			if val == "" {
				return fmt.Errorf("opencode: flag %q requires a nonempty value", tok)
			}
			if strings.Contains(val, "\x00") {
				return fmt.Errorf("opencode: flag %q value must not contain NUL", tok)
			}
			i += 2
		case "--archived":
			if seen[tok] {
				return fmt.Errorf("opencode: duplicate flag %q", tok)
			}
			seen[tok] = true
			i++
		default:
			return fmt.Errorf("opencode: unsupported flag %q", tok)
		}
	}
	return nil
}

// VerifyIdentity rechecks the approved executable fingerprint before use.
func VerifyIdentity(path, expectedSHA string) error {
	if path == "" {
		return fmt.Errorf("opencode: executable path is empty")
	}
	if strings.Contains(path, "\x00") {
		return fmt.Errorf("opencode: executable path must not contain NUL")
	}
	if !filepath.IsAbs(path) {
		return fmt.Errorf("opencode: executable path must be absolute")
	}
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("opencode: cannot inspect executable: %v", err)
	}
	if fi.IsDir() {
		return fmt.Errorf("opencode: executable must not be a directory")
	}
	if fi.Mode().Perm()&0o111 == 0 {
		return fmt.Errorf("opencode: executable must have an execute bit")
	}
	if expectedSHA == "" {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("opencode: cannot inspect executable: %v", err)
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
		return fmt.Errorf("opencode: executable drift: identity mismatch")
	}
	return nil
}

// BuildArgs renders the full native argv after the entry executable.
func BuildArgs(cfg Config, req Request) ([]string, error) {
	if len(req.Prompt) > MaxPromptBytes {
		return nil, fmt.Errorf("opencode: prompt exceeds 16 KiB")
	}
	if !utf8.ValidString(req.Prompt) {
		return nil, fmt.Errorf("opencode: prompt is not valid UTF-8")
	}
	if strings.Contains(req.Prompt, "\x00") {
		return nil, fmt.Errorf("opencode: prompt must not contain NUL")
	}
	if strings.TrimSpace(req.TaskID) == "" || strings.TrimSpace(req.OpID) == "" {
		return nil, fmt.Errorf("opencode: task and operation IDs are required")
	}
	modelArg, err := RenderModel(cfg.Model, cfg.Reasoning)
	if err != nil {
		return nil, err
	}
	if err := ValidateCliArgs(cfg.CliArgs); err != nil {
		return nil, err
	}
	for _, a := range append(append([]string{}, cfg.WrapperArgs...), cfg.CliArgs...) {
		if strings.Contains(a, "\x00") {
			return nil, fmt.Errorf("opencode: argv must not contain NUL")
		}
	}
	args := append([]string{}, cfg.WrapperArgs...)
	args = append(args, "run", "--standalone", "--format", "json", "--model", modelArg)
	if req.ResumeSessionID != "" {
		if !validSessionID(req.ResumeSessionID) {
			return nil, fmt.Errorf("opencode: invalid resume session ID")
		}
		args = append(args, "--session", req.ResumeSessionID)
	}
	args = append(args, cfg.CliArgs...)
	args = append(args, "--", req.Prompt)
	return args, nil
}

func validSessionID(id string) bool {
	return len(id) <= 256 && utf8.ValidString(id) && strings.TrimSpace(id) != "" && !strings.ContainsRune(id, 0)
}

// BuildSpec constructs the managed child spec for a paid turn.
func BuildSpec(cfg Config, req Request) (process.Spec, error) {
	if strings.TrimSpace(req.WorkDir) == "" {
		return process.Spec{}, fmt.Errorf("opencode: work directory is empty")
	}
	fi, err := os.Stat(req.WorkDir)
	if err != nil || !fi.IsDir() {
		return process.Spec{}, fmt.Errorf("opencode: work directory is not a directory")
	}
	if err := VerifyIdentity(cfg.EntryPath, cfg.EntrySHA256); err != nil {
		return process.Spec{}, err
	}
	args, err := BuildArgs(cfg, req)
	if err != nil {
		return process.Spec{}, err
	}
	childEnv, err := process.BuildEnv(req.ParentEnv, cfg.InheritEnv, cfg.Env)
	if err != nil {
		return process.Spec{}, err
	}
	timeout := req.Deadline
	return process.Spec{
		Path: cfg.EntryPath, Args: args, Dir: req.WorkDir, Env: childEnv,
		Timeout: timeout, MaxOutput: RunMaxOutput,
	}, nil
}

// probeSpec builds a bounded inference-free probe spec through the same
// wrapper, canonical worktree and native profile.
func probeSpec(cfg Config, workDir string, parentEnv []string, extraArgs []string) (process.Spec, error) {
	if strings.TrimSpace(workDir) == "" {
		return process.Spec{}, fmt.Errorf("opencode: work directory is empty")
	}
	if fi, err := os.Stat(workDir); err != nil || !fi.IsDir() {
		return process.Spec{}, fmt.Errorf("opencode: work directory is not a directory")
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
		return "", "", fmt.Errorf("opencode: runner is required")
	}
	spec, err := probeSpec(cfg, workDir, parentEnv, []string{"--version"})
	if err != nil {
		return "", "", err
	}
	res, runErr := runner.Run(ctx, spec)
	if runErr != nil {
		return "", "", fmt.Errorf("opencode: version probe: %v", runErr)
	}
	if !res.Started {
		return "", "", fmt.Errorf("opencode: version probe did not start: %s", res.LaunchError)
	}
	if res.Cleanup != process.CleanupConfirmed {
		return "", "", fmt.Errorf("opencode: version probe cleanup %s: %s", res.Cleanup, res.CleanupDetail)
	}
	if res.StdoutTruncated || res.StderrTruncated {
		return "", "", fmt.Errorf("opencode: version probe output truncated")
	}
	if !res.Exited || res.ExitCode != 0 {
		return "", "", fmt.Errorf("opencode: version probe exit %d", res.ExitCode)
	}
	matches := versionLine.FindAllStringSubmatch(string(res.Stdout)+"\n"+string(res.Stderr), -1)
	if len(matches) != 1 {
		return "", "opencode: unknown version (unparseable version output)", nil
	}
	m := matches[0][1]
	if m != PinnedVersion {
		return m, fmt.Sprintf("opencode: unknown version %s (baseline %s)", m, PinnedVersion), nil
	}
	return m, "", nil
}

// ProbeRunHelp runs <entry> <wrapperArgs...> run --help.
func ProbeRunHelp(ctx context.Context, runner *process.Runner, cfg Config, workDir string, parentEnv []string) (string, error) {
	if runner == nil {
		return "", fmt.Errorf("opencode: runner is required")
	}
	spec, err := probeSpec(cfg, workDir, parentEnv, []string{"run", "--help"})
	if err != nil {
		return "", err
	}
	res, runErr := runner.Run(ctx, spec)
	if runErr != nil {
		return "", fmt.Errorf("opencode: run help probe: %v", runErr)
	}
	if !res.Started {
		return "", fmt.Errorf("opencode: run help probe did not start: %s", res.LaunchError)
	}
	if res.Cleanup != process.CleanupConfirmed {
		return "", fmt.Errorf("opencode: run help probe cleanup %s", res.Cleanup)
	}
	if res.StdoutTruncated || res.StderrTruncated {
		return "", fmt.Errorf("opencode: run help probe output truncated")
	}
	if !res.Exited || res.ExitCode != 0 {
		return "", fmt.Errorf("opencode: run help probe exit %d", res.ExitCode)
	}
	return string(res.Stdout) + "\n" + string(res.Stderr), nil
}

// ProbeSessionHelp runs <entry> <wrapperArgs...> session list --help.
func ProbeSessionHelp(ctx context.Context, runner *process.Runner, cfg Config, workDir string, parentEnv []string) (string, error) {
	if runner == nil {
		return "", fmt.Errorf("opencode: runner is required")
	}
	spec, err := probeSpec(cfg, workDir, parentEnv, []string{"session", "list", "--help"})
	if err != nil {
		return "", err
	}
	res, runErr := runner.Run(ctx, spec)
	if runErr != nil {
		return "", fmt.Errorf("opencode: session help probe: %v", runErr)
	}
	if !res.Started {
		return "", fmt.Errorf("opencode: session help probe did not start: %s", res.LaunchError)
	}
	if res.Cleanup != process.CleanupConfirmed {
		return "", fmt.Errorf("opencode: session help probe cleanup %s", res.Cleanup)
	}
	if res.StdoutTruncated || res.StderrTruncated {
		return "", fmt.Errorf("opencode: session help probe output truncated")
	}
	if !res.Exited || res.ExitCode != 0 {
		return "", fmt.Errorf("opencode: session help probe exit %d", res.ExitCode)
	}
	return string(res.Stdout) + "\n" + string(res.Stderr), nil
}

// sessionListExtra is the approved metadata lookup suffix after the wrapper.
func sessionListExtra() []string {
	return []string{"--standalone", "session", "list", "--format", "json", "--max-count", fmt.Sprint(SessionListMaxCount)}
}

// sessionListArgs renders the approved metadata lookup argv.
func sessionListArgs(cfg Config) []string {
	args := append([]string{}, cfg.WrapperArgs...)
	return append(args, sessionListExtra()...)
}

// sessionEntry is one local listing record in the pinned 2.4.3 shape:
// {id, directory, ...}. The directory binds the project-wide listing to the
// approved worktree.
type sessionEntry struct {
	ID        string
	Directory string
}

// parseSessionList parses local JSON session listing output. It accepts a
// top-level array (the pinned `session list --format json` shape) or
// {"sessions":[...]}. Each element must carry the canonical "id" and the
// pinned "directory"; missing or invalid fields fail as unreadable so a
// worktree mismatch can never be mistaken for a match.
func parseSessionList(data []byte) ([]sessionEntry, error) {
	trim := bytes.TrimSpace(data)
	if len(trim) == 0 {
		return nil, fmt.Errorf("opencode: session list is empty")
	}
	var arr []json.RawMessage
	if bytes.HasPrefix(trim, []byte("[")) {
		if err := json.Unmarshal(trim, &arr); err != nil {
			return nil, fmt.Errorf("opencode: session list is unreadable: %v", shortErr(err))
		}
	} else {
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trim, &obj); err != nil {
			return nil, fmt.Errorf("opencode: session list is unreadable: %v", shortErr(err))
		}
		raw, ok := obj["sessions"]
		if !ok {
			return nil, fmt.Errorf("opencode: session list is unreadable: missing sessions")
		}
		if err := json.Unmarshal(raw, &arr); err != nil {
			return nil, fmt.Errorf("opencode: session list is unreadable: %v", shortErr(err))
		}
		// Reject unknown top-level shape strictly: only "sessions" allowed
		// to avoid silent schema drift.
		for k := range obj {
			if k != "sessions" {
				return nil, fmt.Errorf("opencode: session list has unknown field %q", k)
			}
		}
	}
	var out []sessionEntry
	for i, raw := range arr {
		var m map[string]json.RawMessage
		if err := json.Unmarshal(raw, &m); err != nil {
			return nil, fmt.Errorf("opencode: session list entry %d is unreadable", i)
		}
		id := extractListingID(m)
		if id == "" {
			return nil, fmt.Errorf("opencode: session list entry %d has no session ID", i)
		}
		if !validSessionID(id) {
			return nil, fmt.Errorf("opencode: session list entry %d has invalid session ID", i)
		}
		dir := extractListingDir(m)
		if dir == "" {
			return nil, fmt.Errorf("opencode: session list entry %d has no directory", i)
		}
		out = append(out, sessionEntry{ID: id, Directory: dir})
	}
	return out, nil
}

func extractListingID(m map[string]json.RawMessage) string {
	// Pinned shape uses "id". Accept the canonical stream key as tolerance
	// but never the snake_case variants.
	for _, k := range []string{"id", "sessionID"} {
		raw, ok := m[k]
		if !ok {
			continue
		}
		var s string
		if err := json.Unmarshal(raw, &s); err != nil {
			continue
		}
		if strings.TrimSpace(s) != "" {
			return s
		}
	}
	return ""
}

func extractListingDir(m map[string]json.RawMessage) string {
	raw, ok := m["directory"]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return s
}

// extractCanonicalSessionID requires the canonical top-level "sessionID" for
// native stream events. No alternative key is accepted.
func extractCanonicalSessionID(m map[string]json.RawMessage) string {
	raw, ok := m["sessionID"]
	if !ok {
		return ""
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return ""
	}
	if strings.TrimSpace(s) == "" {
		return ""
	}
	return s
}

func shortErr(err error) string {
	s := err.Error()
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}

// ProbeSessionList runs the local JSON listing and parses it. It is
// inference-free (metadata only) and uses the same wrapper, worktree and
// native profile as a paid turn. It returns the parsed entries and the
// subprocess cleanup status so callers never report "confirmed" when the
// probe itself was uncertain.
func ProbeSessionList(ctx context.Context, runner *process.Runner, cfg Config, workDir string, parentEnv []string) ([]sessionEntry, process.Cleanup, error) {
	if runner == nil {
		return nil, process.CleanupUnknown, fmt.Errorf("opencode: runner is required")
	}
	spec, err := probeSpec(cfg, workDir, parentEnv, sessionListExtra())
	if err != nil {
		return nil, process.CleanupUnknown, err
	}
	res, runErr := runner.Run(ctx, spec)
	if runErr != nil {
		return nil, process.CleanupUnknown, fmt.Errorf("opencode: session list probe: %v", runErr)
	}
	if !res.Started {
		return nil, res.Cleanup, fmt.Errorf("opencode: session list probe did not start: %s", res.LaunchError)
	}
	if res.Cleanup != process.CleanupConfirmed {
		return nil, res.Cleanup, fmt.Errorf("opencode: session list probe cleanup %s: %s", res.Cleanup, res.CleanupDetail)
	}
	if res.StdoutTruncated || res.StderrTruncated {
		return nil, res.Cleanup, fmt.Errorf("opencode: session list probe output truncated")
	}
	if !res.Exited || res.ExitCode != 0 {
		return nil, res.Cleanup, fmt.Errorf("opencode: session list probe exit %d", res.ExitCode)
	}
	entries, perr := parseSessionList(res.Stdout)
	if perr != nil {
		return nil, res.Cleanup, perr
	}
	return entries, res.Cleanup, nil
}

// Preflight establishes standalone mode, JSONL, explicit model and session
// selection and local JSON listing before paid use. Unknown versions warn;
// missing mandatory capabilities fail before inference.
//
// JSON support requires evidence that "json" is an accepted value of
// "--format" in both run and session help (a bare "--format" with "table"
// plus an unrelated "--json-log" elsewhere is not enough) and a successful
// local JSON listing probe through the same wrapper, worktree and profile.
// End-of-options requires an explicit declaration in run help or the
// verified parser dependency shipped with the release.
func Preflight(ctx context.Context, runner *process.Runner, cfg Config, workDir string, parentEnv []string) (Capabilities, error) {
	var caps Capabilities
	if _, err := RenderModel(cfg.Model, cfg.Reasoning); err != nil {
		return caps, err
	}
	if err := ValidateCliArgs(cfg.CliArgs); err != nil {
		return caps, err
	}
	version, warning, err := ProbeVersion(ctx, runner, cfg, workDir, parentEnv)
	if err != nil {
		return caps, err
	}
	caps.Version = version
	caps.Warning = warning
	caps.UnknownVersion = warning != ""
	runHelp, err := ProbeRunHelp(ctx, runner, cfg, workDir, parentEnv)
	if err != nil {
		return caps, err
	}
	sessionHelp, err := ProbeSessionHelp(ctx, runner, cfg, workDir, parentEnv)
	if err != nil {
		return caps, err
	}
	runHasJSON := formatAcceptsJSON(runHelp)
	sessHasJSON := formatAcceptsJSON(sessionHelp)
	caps.SupportsStandalone = strings.Contains(runHelp, "--standalone")
	caps.SupportsJSON = runHasJSON && sessHasJSON
	caps.SupportsModel = strings.Contains(runHelp, "--model")
	caps.SupportsSession = strings.Contains(runHelp, "--session")
	caps.SupportsSessionList = sessHasJSON && strings.Contains(sessionHelp, "--max-count")
	// See testdata/pinned-2.4.3-parser.txt for both releases' lockfile
	// integrity and the Effect 4.1.0 lexer and parser source locations.
	documentsEndOfOptions := endOfOptionsDeclaration.MatchString(ansiStyle.ReplaceAllString(runHelp, ""))
	caps.EndOfOptionsViaPinned = !documentsEndOfOptions && (version == PinnedVersion || version == "2.4.4")
	caps.SupportsEndOfOptions = documentsEndOfOptions || caps.EndOfOptionsViaPinned
	var missing []string
	if !caps.SupportsStandalone {
		missing = append(missing, "standalone mode")
	}
	if !caps.SupportsJSON {
		missing = append(missing, "JSONL output")
	}
	if !caps.SupportsModel {
		missing = append(missing, "explicit model selection")
	}
	if !caps.SupportsSession {
		missing = append(missing, "explicit session selection")
	}
	if !caps.SupportsSessionList {
		missing = append(missing, "local JSON session listing")
	}
	if !caps.SupportsEndOfOptions {
		missing = append(missing, "end-of-options handling")
	}
	if len(missing) != 0 {
		return caps, fmt.Errorf("opencode: missing mandatory capability: %s", strings.Join(missing, ", "))
	}
	// Exercise the local JSON listing before any paid turn: the same wrapper,
	// canonical worktree and profile must produce parseable JSON.
	if _, cleanup, lerr := ProbeSessionList(ctx, runner, cfg, workDir, parentEnv); lerr != nil {
		_ = cleanup
		return caps, fmt.Errorf("opencode: missing mandatory capability: local JSON session listing is unreadable: %v", lerr)
	}
	return caps, nil
}

// LookupSession positively matches the exact prior ID using the same wrapper,
// canonical worktree and native profile. The native listing is project-wide,
// so the match is additionally bound to the approved worktree directory.
// Missing, unreadable, ambiguous or worktree-mismatched evidence blocks the
// required resume before the paid turn. The returned cleanup preserves the
// lookup subprocess status: an uncertain probe never reports confirmed.
func LookupSession(ctx context.Context, runner *process.Runner, cfg Config, workDir string, parentEnv []string, resumeID string) (bool, process.Cleanup, error) {
	if !validSessionID(resumeID) {
		return false, process.CleanupUnknown, fmt.Errorf("opencode: invalid resume session ID")
	}
	entries, cleanup, err := ProbeSessionList(ctx, runner, cfg, workDir, parentEnv)
	if err != nil {
		return false, cleanup, fmt.Errorf("opencode: session lookup is unreadable: %v", err)
	}
	matches := 0
	matchedDir := ""
	for _, e := range entries {
		if e.ID == resumeID {
			matches++
			matchedDir = e.Directory
		}
	}
	switch {
	case matches == 0:
		return false, cleanup, fmt.Errorf("opencode: session_unverified: resume session %q not found in local listing", resumeID)
	case matches > 1:
		return false, cleanup, fmt.Errorf("opencode: session_unverified: ambiguous resume session %q matches %d entries", resumeID, matches)
	default:
		// Bind to the approved worktree: the project-wide listing includes
		// directory and must equal the canonical workDir.
		if filepath.Clean(matchedDir) != filepath.Clean(workDir) {
			return false, cleanup, fmt.Errorf("opencode: session_unverified: resume session %q belongs to %q, not the approved worktree", resumeID, matchedDir)
		}
		return true, cleanup, nil
	}
}

// pinnedTokens mirrors the OpenCode 2.4.3 TokenUsage.Info shape carried
// under part.tokens: {input, output, reasoning, cache:{read,write}}.
// Legacy fixtures may carry a flat {input,output,cached,reasoning} shape;
// both are accepted with the pinned shape preferred.
type pinnedTokens struct {
	Input     *int64 `json:"input"`
	Output    *int64 `json:"output"`
	Reasoning *int64 `json:"reasoning"`
	Cache     *struct {
		Read  *int64 `json:"read"`
		Write *int64 `json:"write"`
	} `json:"cache"`
	// Legacy flat alias.
	Cached       *int64 `json:"cached"`
	InputAlt     *int64 `json:"input_tokens"`
	OutputAlt    *int64 `json:"output_tokens"`
	CachedAlt    *int64 `json:"cached_tokens"`
	ReasoningAlt *int64 `json:"reasoning_tokens"`
}

func (t *pinnedTokens) normalized() (input, output, cached, reasoning *int64) {
	if t == nil {
		return nil, nil, nil, nil
	}
	input = firstNonNil(t.Input, t.InputAlt)
	output = firstNonNil(t.Output, t.OutputAlt)
	reasoning = firstNonNil(t.Reasoning, t.ReasoningAlt)
	switch {
	case t.Cache != nil && (t.Cache.Read != nil || t.Cache.Write != nil):
		var sum int64
		has := false
		if t.Cache.Read != nil {
			sum += *t.Cache.Read
			has = true
		}
		if t.Cache.Write != nil {
			sum += *t.Cache.Write
			has = true
		}
		if has {
			v := sum
			cached = &v
		}
	case t.Cached != nil:
		cached = t.Cached
	case t.CachedAlt != nil:
		cached = t.CachedAlt
	}
	return input, output, cached, reasoning
}

// pinnedTokensSnapshot is the comparable per-step token record used to
// detect contradictory repeats of the same (session, part) identity.
// Nil means the counter was absent in that record.
type pinnedTokensSnapshot struct {
	input, output, cached, reasoning *int64
	hasTokens                        bool
}

func snapshotTokens(t *pinnedTokens) pinnedTokensSnapshot {
	if t == nil {
		return pinnedTokensSnapshot{}
	}
	in, out, cached, reason := t.normalized()
	return pinnedTokensSnapshot{input: copyPtr(in), output: copyPtr(out), cached: copyPtr(cached), reasoning: copyPtr(reason), hasTokens: true}
}

func copyPtr(v *int64) *int64 {
	if v == nil {
		return nil
	}
	c := *v
	return &c
}

func equalPtr(a, b *int64) bool {
	if a == nil && b == nil {
		return true
	}
	if a == nil || b == nil {
		return false
	}
	return *a == *b
}

func (s pinnedTokensSnapshot) equal(o pinnedTokensSnapshot) bool {
	if s.hasTokens != o.hasTokens {
		return false
	}
	return equalPtr(s.input, o.input) && equalPtr(s.output, o.output) && equalPtr(s.cached, o.cached) && equalPtr(s.reasoning, o.reasoning)
}

func firstNonNil(vs ...*int64) *int64 {
	for _, v := range vs {
		if v != nil {
			return v
		}
	}
	return nil
}

var recognizedTypes = map[string]bool{
	"step_start": true, "step_finish": true, "text": true, "reasoning": true,
	"tool_use": true, "error": true,
}

// streamState accumulates one invocation's observations locally.
type streamState struct {
	sessions           []string
	seen               map[string]bool
	seenParts          map[string]bool
	seenTokens         map[string]pinnedTokensSnapshot
	contradictory      bool
	quotaSignal        *terminalError
	inputSum           int64
	outputSum          int64
	cachedSum          int64
	reasonSum          int64
	hasInput           bool
	hasOutput          bool
	hasCached          bool
	hasReason          bool
	countedSteps       int
	stepUsage          []StepUsageObservation
	stepUsageTruncated bool
	incomplete         bool
	text               map[textPartID][]byte
	lastText           textPartID
	pendingUsage       map[string]bool
	completedUsage     map[string]bool
	terminal           *terminalError
	// terminalType carries the structured error.type for classification.
	diagnLines int
	diagnBytes int64
	parsedB    int64
}

type terminalError struct {
	message string
	errType string
	session string
}

type textPartID struct {
	message string
	part    string
}

var projectedTextOrdinal = regexp.MustCompile(`^(0|[1-9][0-9]*)$`)

func (id textPartID) projected() bool {
	prefix := "prt_" + strings.TrimPrefix(id.message, "msg_") + "_text-"
	ordinal, ok := strings.CutPrefix(id.part, prefix)
	return ok && projectedTextOrdinal.MatchString(ordinal)
}

func (s *streamState) expectUsage(message string) {
	if message == "" {
		s.incomplete = true
	} else if !s.completedUsage[message] {
		if s.pendingUsage == nil {
			s.pendingUsage = make(map[string]bool)
		}
		s.pendingUsage[message] = true
	}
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

// extractPartObject returns the native part object for stream events.
func extractPartObject(m map[string]json.RawMessage) (map[string]json.RawMessage, bool) {
	raw, ok := m["part"]
	if !ok {
		return nil, false
	}
	var inner map[string]json.RawMessage
	if err := json.Unmarshal(raw, &inner); err != nil {
		return nil, false
	}
	return inner, true
}

// extractTextFragment requires the native text part shape. A nil string
// pointer detects JSON null as well as an absent field.
func extractTextFragment(m map[string]json.RawMessage) (string, textPartID, bool) {
	var part struct {
		ID        string  `json:"id"`
		MessageID string  `json:"messageID"`
		Type      string  `json:"type"`
		Text      *string `json:"text"`
	}
	if err := json.Unmarshal(m["part"], &part); err != nil || part.Text == nil || part.Type != "text" ||
		!validSessionID(part.ID) || !validSessionID(part.MessageID) {
		return "", textPartID{}, false
	}
	return *part.Text, textPartID{message: part.MessageID, part: part.ID}, true
}

func legacyPartID(m map[string]json.RawMessage) string {
	for _, k := range []string{"stepID", "step_id", "partID", "part_id", "partId"} {
		if raw, ok := m[k]; ok {
			var s string
			if err := json.Unmarshal(raw, &s); err == nil && s != "" {
				return s
			}
		}
	}
	if inner, has := extractPartObject(m); has {
		for _, k := range []string{"id", "partID", "stepID"} {
			if raw, ok := inner[k]; ok {
				var s string
				if err := json.Unmarshal(raw, &s); err == nil && s != "" {
					return s
				}
			}
		}
	}
	return ""
}

func extractPartID(m map[string]json.RawMessage) string {
	if inner, has := extractPartObject(m); has {
		if r, ok := inner["id"]; ok {
			var s string
			if err := json.Unmarshal(r, &s); err == nil && strings.TrimSpace(s) != "" {
				return s
			}
		}
		for _, k := range []string{"partID", "stepID", "step_id", "part_id", "partId"} {
			if r, ok := inner[k]; ok {
				var s string
				if err := json.Unmarshal(r, &s); err == nil && strings.TrimSpace(s) != "" {
					return s
				}
			}
		}
	}
	return legacyPartID(m)
}

// extractPartMessageID returns the assistant message identity for step and
// text events. The pinned shape carries it under part.messageID.
func extractPartMessageID(m map[string]json.RawMessage) string {
	if inner, has := extractPartObject(m); has {
		for _, k := range []string{"messageID", "messageId", "msgID"} {
			if r, ok := inner[k]; ok {
				var s string
				if err := json.Unmarshal(r, &s); err == nil && strings.TrimSpace(s) != "" {
					return s
				}
			}
		}
	}
	for _, k := range []string{"messageID", "messageId", "assistantMessageID"} {
		if raw, ok := m[k]; ok {
			var s string
			if err := json.Unmarshal(raw, &s); err == nil && strings.TrimSpace(s) != "" {
				return s
			}
		}
	}
	return ""
}

// validateStreamObject is the single shared frame validator for observation
// and result parsing. It reports the event type and canonical session ID and
// whether the frame is trustworthy for durable observation. Text frames
// require part.text and error frames require error detail, mirroring the
// final parser's fatal checks, so an invalid text frame is never persisted
// before the final parser rejects it. Unknown well-formed types are ignored
// (trustworthy=false, fatal=""). Recognized events with missing session or
// missing required detail return a protocol fatal.
func validateStreamObject(obj map[string]json.RawMessage) (typ, sess string, trustworthy bool, fatal string) {
	typeRaw, has := obj["type"]
	if !has {
		return "", "", false, ""
	}
	var t string
	if err := json.Unmarshal(typeRaw, &t); err != nil || t == "" {
		return "", "", false, ""
	}
	if !recognizedTypes[t] {
		return "", "", false, ""
	}
	s := extractCanonicalSessionID(obj)
	if s == "" {
		return t, "", false, "protocol: recognized event is missing session evidence"
	}
	if !validSessionID(s) {
		return t, "", false, "protocol: invalid session ID"
	}
	switch t {
	case "text":
		if _, _, ok := extractTextFragment(obj); !ok {
			return t, s, false, "protocol: invalid text part (expected identity and string text)"
		}
		return t, s, true, ""
	case "error":
		if _, _, ok := extractError(obj); !ok {
			return t, s, false, "protocol: error event is missing error detail"
		}
		return t, s, true, ""
	default:
		return t, s, true, ""
	}
}

var (
	formatDeclaration       = regexp.MustCompile(`^--format[ \t]+(<[a-z]+(?:[|,][ \t]*[a-z]+)*>|[a-z]+)(?:[ \t]{2,}(.*))?$`)
	formatChoices           = regexp.MustCompile(`\(choices:[ \t]*([a-z]+(?:,[ \t]*[a-z]+)*)\)$`)
	ansiStyle               = regexp.MustCompile(`\x1b\[[0-9;]*m`)
	endOfOptionsDeclaration = regexp.MustCompile(`(?mi)^[ \t]*--[ \t]+(?:end of options|end-of-options|terminate option parsing|stop option parsing)\b`)
)

// Effect renders the flag, its type and a description ending in a choices
// list on the same row. Also accept explicit literal declarations in help
// from other versions. Tokens on other rows or in ordinary prose are inert.
func formatAcceptsJSON(help string) bool {
	for _, line := range strings.Split(ansiStyle.ReplaceAllString(help, ""), "\n") {
		row := formatDeclaration.FindStringSubmatch(strings.TrimSpace(line))
		if row == nil {
			continue
		}
		values := strings.Trim(row[1], "<>")
		if row[1] == "choice" {
			choices := formatChoices.FindStringSubmatch(row[2])
			if choices == nil {
				continue
			}
			values = choices[1]
		}
		for _, value := range strings.FieldsFunc(values, func(r rune) bool { return r == '|' || r == ',' }) {
			if strings.TrimSpace(value) == "json" {
				return true
			}
		}
	}
	return false
}

// extractError returns the structured native error message and type.
// The pinned shape is error:{type,message}; error.code is accepted as a
// legacy alias for type.
func extractError(m map[string]json.RawMessage) (message, errType string, ok bool) {
	raw, has := m["error"]
	if !has {
		return "", "", false
	}
	var s string
	if err := json.Unmarshal(raw, &s); err == nil {
		if strings.TrimSpace(s) == "" {
			return "", "", false
		}
		return s, "", true
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return "", "", false
	}
	if r, has := obj["message"]; has {
		_ = json.Unmarshal(r, &message)
	}
	if r, has := obj["type"]; has {
		_ = json.Unmarshal(r, &errType)
	}
	if errType == "" {
		if r, has := obj["code"]; has {
			_ = json.Unmarshal(r, &errType)
		}
	}
	if strings.TrimSpace(message) == "" && strings.TrimSpace(errType) == "" {
		return "", "", false
	}
	return message, errType, true
}

// extractTokens returns the pinned part.tokens usage. Legacy top-level
// tokens/usage shapes are tolerated with the pinned shape preferred.
func extractTokens(m map[string]json.RawMessage) *pinnedTokens {
	if inner, has := extractPartObject(m); has {
		if raw, ok := inner["tokens"]; ok {
			var t pinnedTokens
			if err := json.Unmarshal(raw, &t); err == nil {
				return &t
			}
		}
	}
	for _, k := range []string{"tokens", "usage", "tokenUsage"} {
		if raw, ok := m[k]; ok {
			var t pinnedTokens
			if err := json.Unmarshal(raw, &t); err == nil {
				return &t
			}
		}
	}
	return nil
}

// quotaKind maps a structured terminal message to a bounded quota signal.
// It returns QuotaKindRateLimit, QuotaKindQuota, or "" when the signal is
// not an explicit quota or rate-limit. Only structured error.type/message
// reach this function; arbitrary prose never does.
//
// Matching is deliberately strict to avoid false positives from incidental
// text: bare "quota" or a bare "429" substring is not enough. Explicit
// multi-word phrases (for example "quota exceeded", "usage limit",
// "rate limit") or the normalized underscore forms (for example
// "quota_exceeded", "rate_limit_exceeded") are required, and "429" must
// appear as a standalone token.
func quotaKind(message, errType string) string {
	lower := strings.ToLower(message + " " + errType)
	// Normalize separators so "quota_exceeded" and "quota-exceeded" match
	// the spaced phrase forms below.
	normalized := strings.ReplaceAll(strings.ReplaceAll(lower, "_", " "), "-", " ")
	for _, m := range []string{"rate limit", "too many requests"} {
		if strings.Contains(normalized, m) {
			return QuotaKindRateLimit
		}
	}
	if explicitHTTP429(lower) {
		return QuotaKindRateLimit
	}
	for _, m := range []string{
		"quota exceeded", "usage limit", "usage not included",
		"out of credits", "spend cap", "rollout budget", "budget exhausted",
	} {
		if strings.Contains(normalized, m) {
			return QuotaKindQuota
		}
	}
	return ""
}

var explicit429Status = regexp.MustCompile(`(?i)\b(?:http(?:[ -]status)?[ :=#]*|status[ :=#]+)429\b`)

func explicitHTTP429(message string) bool { return explicit429Status.MatchString(message) }

// classifyTerminal maps reliable structured native signals to
// permission/quota/provider. It consults the structured error.type and
// message; arbitrary prose is never consulted here. Explicit quota or
// rate-limit signals classify as quota to keep them distinct from generic
// provider failures; other provider markers stay provider.
func classifyTerminal(message, errType string) string {
	lower := strings.ToLower(message + " " + errType)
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
	if quotaKind(message, errType) != "" {
		return KindQuota
	}
	providerMarkers := []string{
		"authentication", "unauthorized", "invalid api key",
		"payment required", "overloaded", "service unavailable",
		"model unavailable",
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
// so arbitrary prose cannot trigger a provider hold.
func classifyStderrPermission(stderrTail string) string {
	lower := strings.ToLower(stderrTail)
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
	return ""
}

// parseStreamLine processes one stdout line. It returns a fatal transport or
// protocol detail when the line itself violates the contract; unknown
// well-formed events return ok=true with no state change.
//
// Pinned 2.4.3 shapes: canonical top-level sessionID, part.text deltas with
// part.id, part.tokens TokenUsage.Info with part.id, error.type. Session
// observation uses the shared frame validator, so only trustworthy frames
// (text with part.text, error with detail) are recorded.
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
		st.diagnLines++
		st.diagnBytes += int64(len(line)) + 1
		if st.diagnLines > MaxDiagnosticsLines || int64(st.diagnBytes) > MaxDiagnosticsBytes {
			return "output-limit: wrapper diagnostics exceed bound"
		}
		return ""
	}
	var raw json.RawMessage = trim
	// Malformed JSON-looking lines fail as transport errors.
	var probe any
	if err := json.Unmarshal(raw, &probe); err != nil {
		return "transport: malformed JSON line: " + shortErr(err)
	}
	// Well-formed JSON that is not an object with a string type is ignored.
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return ""
	}
	typ, sess, trustworthy, vfatal := validateStreamObject(obj)
	if vfatal != "" {
		return vfatal
	}
	if !trustworthy {
		return ""
	}
	st.observeSession(sess)
	switch typ {
	case "step_start", "tool_use", "reasoning":
		st.expectUsage(extractPartMessageID(obj))
		return ""
	case "text":
		frag, id, _ := extractTextFragment(obj) // validated before observing the session
		if st.text == nil {
			st.text = make(map[textPartID][]byte)
		}
		st.text[id] = append(st.text[id], frag...)
		st.lastText = id
		st.expectUsage(id.message)
		return ""
	case "step_finish":
		toks := extractTokens(obj)
		part := extractPartID(obj)
		if part == "" {
			st.incomplete = true
			return ""
		}
		key := sess + "\x00" + part
		if st.seenParts == nil {
			st.seenParts = map[string]bool{}
		}
		if st.seenTokens == nil {
			st.seenTokens = map[string]pinnedTokensSnapshot{}
		}
		curSnap := snapshotTokens(toks)
		if st.seenParts[key] {
			// Repeated part: a contradictory repeat with different token
			// values invalidates complete coverage. Identical repeats
			// still count once.
			if prev, ok := st.seenTokens[key]; ok && !prev.equal(curSnap) {
				st.contradictory = true
				st.incomplete = true
			}
			return ""
		}
		st.seenParts[key] = true
		st.seenTokens[key] = curSnap
		if toks == nil {
			st.incomplete = true
			return ""
		}
		in, out, cached, reason := toks.normalized()
		if in == nil && out == nil && cached == nil && reason == nil {
			st.incomplete = true
			return ""
		}
		for _, v := range []*int64{in, out, cached, reason} {
			if v != nil && *v < 0 {
				st.incomplete = true
				return ""
			}
		}
		if len(st.stepUsage) < MaxStepUsageRecords {
			st.stepUsage = append(st.stepUsage, StepUsageObservation{
				SessionID: sess, PartID: part, InputTokens: copyPtr(in), OutputTokens: copyPtr(out),
				CachedTokens: copyPtr(cached), ReasoningTokens: copyPtr(reason),
			})
		} else {
			st.stepUsageTruncated = true
			st.incomplete = true
		}
		complete := in != nil && out != nil
		if in != nil {
			st.inputSum += *in
			st.hasInput = true
		} else {
			st.incomplete = true
		}
		if out != nil {
			st.outputSum += *out
			st.hasOutput = true
		} else {
			st.incomplete = true
		}
		if cached != nil {
			st.cachedSum += *cached
			st.hasCached = true
		}
		if reason != nil {
			st.reasonSum += *reason
			st.hasReason = true
		}
		// Count this distinct (session, part) record once toward the
		// per-step-sum identity, even when it is usage-partial: the sum
		// remains a lower bound and Incomplete carries the coverage gap.
		// Cached/reasoning stay supplemental and are never folded into
		// input/output.
		st.countedSteps++
		// A usage-only tail without input/output still leaves coverage
		// incomplete (carried, not failed).
		if in == nil || out == nil {
			st.incomplete = true
		}
		if complete {
			mid := extractPartMessageID(obj)
			if mid == "" {
				st.incomplete = true
			} else {
				if st.completedUsage == nil {
					st.completedUsage = map[string]bool{}
				}
				st.completedUsage[mid] = true
				delete(st.pendingUsage, mid)
			}
		}
		return ""
	case "error":
		msg, errType, ok := extractError(obj)
		if !ok {
			return "protocol: error event is missing error detail"
		}
		if st.terminal == nil {
			st.terminal = &terminalError{message: msg, errType: errType, session: sess}
		}
		// Collect reliable quota evidence independently of terminal
		// precedence: the first explicit quota/rate-limit signal is
		// retained even when a generic terminal arrived first.
		if st.quotaSignal == nil && quotaKind(msg, errType) != "" {
			st.quotaSignal = &terminalError{message: msg, errType: errType, session: sess}
		}
		return ""
	default:
		return ""
	}
}

// validateEnvelope strictly validates the final assistant text.
func validateEnvelope(raw []byte, taskID, opID string) (outcome, summary, blockReason string, err error) {
	if len(raw) > MaxEnvelopeBytes {
		return "", "", "", fmt.Errorf("payload: developer envelope exceeds 16 KiB")
	}
	if !utf8.Valid(raw) {
		return "", "", "", fmt.Errorf("payload: developer envelope is not valid UTF-8")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	var v json.RawMessage
	if err := dec.Decode(&v); err != nil {
		return "", "", "", fmt.Errorf("payload: developer envelope is malformed: %s", shortErr(err))
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != nil {
		if err.Error() != "EOF" {
			return "", "", "", fmt.Errorf("payload: developer envelope is malformed: %s", shortErr(err))
		}
	} else {
		return "", "", "", fmt.Errorf("payload: developer envelope has trailing JSON content")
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

// Run executes one developer turn through the managed runner.
//
// Invocation state, stream buffers and session observations stay local to this
// call. Probes and the session lookup (when resume is required) use the same
// wrapper, canonical worktree and native profile as the paid launch and run
// before any inference. A missing, unreadable or ambiguous lookup blocks the
// required resume without a paid launch.
func Run(ctx context.Context, runner *process.Runner, cfg Config, req Request, caps Capabilities, observe Observer) (Result, error) {
	var out Result
	out.Cleanup = process.CleanupUnknown.String()
	if runner == nil {
		return out, fmt.Errorf("opencode: runner is required")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	// Capability gate before paid work.
	if !caps.SupportsStandalone || !caps.SupportsJSON || !caps.SupportsModel || !caps.SupportsSession || !caps.SupportsSessionList || !caps.SupportsEndOfOptions {
		out.ErrorKind = KindInvocation
		out.Detail = "opencode: missing mandatory capability: preflight required before paid launch"
		return out, nil
	}
	out.Version = caps.Version
	out.Warning = caps.Warning
	// Fresh correction and initial turns share the same fresh path but still
	// exercise the local JSON listing before paid inference; resume requires
	// positive lookup evidence first. Both use the same wrapper, canonical
	// worktree and native profile.
	if req.ResumeSessionID != "" {
		found, cleanup, lerr := LookupSession(ctx, runner, cfg, req.WorkDir, req.ParentEnv, req.ResumeSessionID)
		if lerr != nil || !found {
			out.ErrorKind = KindInvocation
			out.Detail = boundedDetail(firstNonEmpty(mapErr(lerr), "opencode: session_unverified: resume session not established"))
			out.Cleanup = cleanup.String()
			if cleanup == process.CleanupConfirmed {
				out.CleanupDetail = "no paid launch after failed resume lookup"
			} else {
				out.CleanupDetail = boundedDetail(firstNonEmpty(mapErr(lerr), "lookup probe cleanup unconfirmed"))
			}
			return out, nil
		}
	} else {
		if _, cleanup, lerr := ProbeSessionList(ctx, runner, cfg, req.WorkDir, req.ParentEnv); lerr != nil {
			out.ErrorKind = KindInvocation
			out.Detail = boundedDetail("opencode: session_unverified: local JSON listing unreadable before fresh turn: " + shortErr(lerr))
			out.Cleanup = cleanup.String()
			if cleanup == process.CleanupConfirmed {
				out.CleanupDetail = "no paid launch after failed fresh listing probe"
			} else {
				out.CleanupDetail = boundedDetail(firstNonEmpty(mapErr(lerr), "listing probe cleanup unconfirmed"))
			}
			return out, nil
		}
	}
	spec, berr := BuildSpec(cfg, req)
	if berr != nil {
		out.ErrorKind = KindInvocation
		out.Detail = boundedDetail("opencode: " + shortErr(berr))
		return out, nil
	}
	// Synchronous first-ID reporting with cancellation on persistence failure.
	// Streaming enforces the same 256 KiB line and 32 MiB output bounds as
	// final parsing and cancels through the managed runner; session
	// observation uses the same validated frames as final parsing.
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var mu sync.Mutex
	var observedFirst string
	var observerFailed string
	var streamLimit string
	var streamParsed int64
	var streamDiagnLines int
	var streamDiagnBytes int64
	var lineBuf []byte
	// validateFrame is the single shared frame validator for observation and
	// result parsing. It mirrors parseStreamLine's fatal checks via
	// validateStreamObject without mutating usage/text state, so an invalid
	// text frame (session ID but no part.text) is never persisted before the
	// final parser rejects it.
	validateFrame := func(line []byte) (sess string, ok bool, limitFatal string) {
		if int64(len(line)) > MaxLineBytes {
			return "", false, "output-limit: JSONL line exceeds 256 KiB"
		}
		trim := bytes.TrimSpace(line)
		if len(trim) == 0 {
			return "", false, ""
		}
		if !bytes.HasPrefix(trim, []byte("{")) && !bytes.HasPrefix(trim, []byte("[")) {
			return "", false, ""
		}
		var obj map[string]json.RawMessage
		if err := json.Unmarshal(trim, &obj); err != nil {
			return "", false, ""
		}
		_, s, trustworthy, _ := validateStreamObject(obj)
		if !trustworthy {
			return "", false, ""
		}
		if s == "" || !validSessionID(s) {
			return "", false, ""
		}
		return s, true, ""
	}
	spec.OnStdout = func(chunk []byte) {
		mu.Lock()
		defer mu.Unlock()
		if streamLimit != "" {
			return
		}
		// Enforce the 32 MiB total output bound during streaming.
		streamParsed += int64(len(chunk))
		if streamParsed > MaxParsedBytes {
			streamLimit = "output-limit: parsed output exceeds 32 MiB"
			cancel()
			return
		}
		lineBuf = append(lineBuf, chunk...)
		// A single line growing past the bound without a newline is already
		// oversized: fail and cancel through the runner rather than letting
		// the subprocess keep running.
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
			// Enforce the wrapper-diagnostic cap during streaming so a
			// child that keeps writing non-JSON banners is cancelled through
			// the runner with cleanup evidence instead of running to deadline.
			trim := bytes.TrimSpace(line)
			if len(trim) > 0 && !bytes.HasPrefix(trim, []byte("{")) && !bytes.HasPrefix(trim, []byte("[")) {
				streamDiagnLines++
				streamDiagnBytes += int64(len(line)) + 1
				if streamDiagnLines > MaxDiagnosticsLines || streamDiagnBytes > MaxDiagnosticsBytes {
					streamLimit = "output-limit: wrapper diagnostics exceed bound"
					cancel()
					return
				}
				continue
			}
			sess, ok, _ := validateFrame(line)
			if !ok {
				continue
			}
			// Compare with the requested resume before invoking the durable
			// observer so a mismatching ID is never persisted.
			if req.ResumeSessionID != "" && sess != req.ResumeSessionID {
				continue
			}
			if observedFirst == "" {
				observedFirst = sess
				if observe != nil {
					if oerr := observe(sess); oerr != nil {
						observerFailed = shortErr(oerr)
						// Cancel through the runner's owned group.
						cancel()
					}
				}
			}
		}
		if int64(len(lineBuf)) > MaxLineBytes {
			// Hold the oversized tail for post-hoc limit evidence; do not
			// grow without bound in the streaming path.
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
		out.Detail = boundedDetail("opencode: launch fenced: " + shortErr(runErr))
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
		// Streaming already cancelled through the runner; surface the bound
		// rather than a generic cancellation.
		out.ErrorKind = KindTransport
		out.Detail = boundedDetail("opencode: " + limitFail)
		return out, nil
	}
	if obsFail != "" {
		out.ErrorKind = KindCancelled
		out.Cancelled = true
		out.Detail = boundedDetail("opencode: session observer persistence failed, cancelled: " + obsFail)
		return out, nil
	}
	if ctx.Err() != nil && !pres.Started {
		out.ErrorKind = KindCancelled
		out.Detail = boundedDetail("opencode: execution interrupted before launch")
		return out, nil
	}
	if !pres.Started {
		out.ErrorKind = KindInvocation
		out.Detail = boundedDetail("opencode: not started: " + pres.LaunchError)
		return out, nil
	}
	if pres.Cleanup != process.CleanupConfirmed {
		out.ErrorKind = KindCancelled
		out.Detail = boundedDetail("opencode: cleanup unconfirmed: " + pres.CleanupDetail)
		st := parsePartialUsage(pres.Stdout)
		fillUsage(&out, st, req.OpID, true)
		fillQuota(&out, st)
		if len(st.sessions) == 1 {
			out.SessionID = st.sessions[0]
		}
		return out, nil
	}
	if pres.StdoutTruncated || pres.StderrTruncated {
		out.ErrorKind = KindTransport
		out.Detail = boundedDetail("opencode: output-limit: stream truncated")
		st := parsePartialUsage(pres.Stdout)
		fillUsage(&out, st, req.OpID, true)
		fillQuota(&out, st)
		if len(st.sessions) == 1 {
			out.SessionID = st.sessions[0]
		}
		return out, nil
	}
	if pres.TimedOut {
		out.ErrorKind = KindCancelled
		out.Detail = boundedDetail("opencode: timed out")
		st := parsePartialUsage(pres.Stdout)
		fillUsage(&out, st, req.OpID, true)
		fillQuota(&out, st)
		if len(st.sessions) == 1 {
			out.SessionID = st.sessions[0]
		}
		return out, nil
	}
	if pres.Cancelled {
		out.ErrorKind = KindCancelled
		out.Detail = boundedDetail("opencode: cancelled")
		st := parsePartialUsage(pres.Stdout)
		fillUsage(&out, st, req.OpID, true)
		fillQuota(&out, st)
		if len(st.sessions) == 1 {
			out.SessionID = st.sessions[0]
		}
		return out, nil
	}
	if pres.Signaled {
		out.ErrorKind = KindCancelled
		out.Detail = boundedDetail("opencode: exited by signal: " + pres.Signal)
		st := parsePartialUsage(pres.Stdout)
		fillUsage(&out, st, req.OpID, true)
		fillQuota(&out, st)
		if len(st.sessions) == 1 {
			out.SessionID = st.sessions[0]
		}
		return out, nil
	}
	// Drain stdout and stderr independently; the runner already captured both.
	// Parse stdout JSONL with strict bounds.
	st := &streamState{}
	lines := bytes.Split(pres.Stdout, []byte("\n"))
	// Handle a trailing partial frame: bytes.Split leaves a final empty
	// element when output ends with newline; a non-empty tail without a
	// newline is a complete last line only when it parses, otherwise it is a
	// partial terminal frame.
	trailingPartial := false
	if len(pres.Stdout) > 0 && pres.Stdout[len(pres.Stdout)-1] != '\n' {
		trailingPartial = true
	}
	for i, line := range lines {
		// Skip the synthetic final empty slice from a trailing newline.
		if i == len(lines)-1 && len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		if len(bytes.TrimSpace(line)) == 0 {
			st.parsedB += int64(len(line)) + 1
			continue
		}
		fatal := parseStreamLine(line, st)
		if fatal != "" {
			// Malformed JSON-looking lines, partial frames and limit
			// violations fail; unknown well-formed events were ignored.
			// A trailing partial that fails to parse is a partial frame.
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
				out.Detail = boundedDetail("opencode: partial terminal frame: " + fatal)
			} else {
				out.Detail = boundedDetail("opencode: " + fatal)
			}
			fillUsage(&out, st, req.OpID, false)
			if len(st.sessions) == 1 {
				out.SessionID = st.sessions[0]
			}
			return out, nil
		}
	}
	if st.parsedB > MaxParsedBytes {
		out.ErrorKind = KindTransport
		out.Detail = boundedDetail("opencode: output-limit: parsed output exceeds 32 MiB")
		return out, nil
	}
	// Session evidence: exactly one valid ID, matching resume when required.
	if len(st.sessions) == 0 {
		out.ErrorKind = KindProtocol
		out.Detail = boundedDetail("opencode: session_unverified: missing required session evidence")
		fillUsage(&out, st, req.OpID, false)
		return out, nil
	}
	if len(st.sessions) > 1 {
		out.ErrorKind = KindProtocol
		out.Detail = boundedDetail("opencode: session_unverified: conflicting session identities")
		out.SessionID = st.sessions[0]
		fillUsage(&out, st, req.OpID, false)
		return out, nil
	}
	out.SessionID = st.sessions[0]
	if req.ResumeSessionID != "" && out.SessionID != req.ResumeSessionID {
		out.ErrorKind = KindProtocol
		out.Detail = boundedDetail("opencode: session_unverified: returned session does not match resumed session")
		fillUsage(&out, st, req.OpID, false)
		return out, nil
	}
	// Recognized terminal errors take precedence over any envelope. The
	// structured error.type (not code) drives classification. An explicit
	// quota/rate-limit signal collected later in the stream survives a
	// generic terminal that arrived first.
	if st.terminal != nil {
		kind := classifyTerminal(st.terminal.message, st.terminal.errType)
		if kind == "" || kind == KindProtocol {
			if st.quotaSignal != nil {
				if qk := quotaKind(st.quotaSignal.message, st.quotaSignal.errType); qk != "" {
					kind = KindQuota
				}
			}
		}
		switch kind {
		case KindPermission:
			out.ErrorKind = KindPermission
		case KindQuota:
			out.ErrorKind = KindQuota
		case KindProvider:
			out.ErrorKind = KindProvider
		default:
			out.ErrorKind = KindProtocol
		}
		out.Detail = boundedDetail("opencode: terminal error: " + strings.TrimSpace(firstNonEmpty(st.terminal.message, st.terminal.errType)))
		// Nonzero exit with a terminal error keeps the classified kind.
		if !pres.Exited || pres.ExitCode != 0 {
			out.Detail = boundedDetail(out.Detail + fmt.Sprintf(" (exit %d)", pres.ExitCode))
		}
		fillUsage(&out, st, req.OpID, false)
		fillQuota(&out, st)
		return out, nil
	}
	// Fallback classification for nonzero exit without a structured error,
	// using reliable stderr evidence for permission signals only. Arbitrary
	// stdout or stderr prose never triggers a provider hold.
	if !pres.Exited || pres.ExitCode != 0 {
		tail := string(pres.Stderr)
		if len(tail) > 8<<10 {
			tail = tail[len(tail)-8<<10:]
		}
		if k := classifyStderrPermission(tail); k != "" {
			out.ErrorKind = k
			out.Detail = boundedDetail("opencode: " + k + " error: exit " + fmt.Sprint(pres.ExitCode))
		} else {
			out.ErrorKind = KindInvocation
			out.Detail = boundedDetail(fmt.Sprintf("opencode: process exit %d", pres.ExitCode))
		}
		fillUsage(&out, st, req.OpID, false)
		return out, nil
	}
	// Require zero exit (checked), confirmed cleanup (checked) and matching
	// session (checked) before using the assembled assistant text.
	if len(st.text) == 0 {
		out.ErrorKind = KindProtocol
		out.Detail = boundedDetail("opencode: missing final assistant text")
		fillUsage(&out, st, req.OpID, false)
		return out, nil
	}
	// Projected IDs encode the ordinal. Live IDs encode an event ID and
	// never expose their ordinal. If both kinds occur in the same final
	// message, the final projected text may be a suffix of an earlier part.
	if st.lastText.projected() {
		for id := range st.text {
			if id.message == st.lastText.message && !id.projected() {
				out.ErrorKind = KindProtocol
				out.Detail = "opencode: final text has ambiguous live and reconciliation part identity"
				fillUsage(&out, st, req.OpID, false)
				return out, nil
			}
		}
	}
	finalText := st.text[st.lastText]
	if len(finalText) > MaxEnvelopeBytes {
		out.ErrorKind = KindProtocol
		out.InvalidPayload = true
		out.Detail = boundedDetail("opencode: developer envelope exceeds 16 KiB")
		fillUsage(&out, st, req.OpID, false)
		return out, nil
	}
	outcome, summary, blockReason, verr := validateEnvelope(finalText, req.TaskID, req.OpID)
	if verr != nil {
		out.ErrorKind = KindProtocol
		out.InvalidPayload = true
		out.Detail = boundedDetail("opencode: invalid implementation payload: " + shortErr(verr))
		fillUsage(&out, st, req.OpID, false)
		return out, nil
	}
	out.Outcome = outcome
	out.Summary = summary
	out.BlockReason = blockReason
	out.ErrorKind = KindOK
	out.Detail = boundedDetail("opencode: " + outcome)
	fillUsage(&out, st, req.OpID, false)
	// A missing usage-only tail after a valid envelope leaves partial usage
	// but does not invalidate the envelope (v2 defect tolerance).
	return out, nil
}

func observationID(session string, counted int, opID string) string {
	if session == "" {
		return ""
	}
	obs := session + "#steps:" + fmt.Sprint(counted)
	if strings.TrimSpace(opID) != "" {
		obs += "#op:" + strings.TrimSpace(opID)
	}
	return truncateBounded(obs, maxObservationID)
}

func fillUsage(out *Result, st *streamState, opID string, interrupted bool) {
	// Contributions from multiple sessions cannot be attributed to one usage
	// observation; contradictory duplicates likewise have no safe lower bound.
	if len(st.sessions) != 1 || st.contradictory {
		st.hasInput, st.hasOutput, st.hasCached, st.hasReason = false, false, false, false
		out.StepUsage = nil
	} else {
		out.StepUsage = append([]StepUsageObservation(nil), st.stepUsage...)
	}
	if st.hasInput {
		v := st.inputSum
		out.Usage.InputTokens = &v
	}
	if st.hasOutput {
		v := st.outputSum
		out.Usage.OutputTokens = &v
	}
	if st.hasCached {
		v := st.cachedSum
		out.Usage.CachedTokens = &v
	}
	if st.hasReason {
		v := st.reasonSum
		out.Usage.ReasoningTokens = &v
	}
	out.Usage.Incomplete = st.incomplete || st.contradictory || st.stepUsageTruncated || len(st.pendingUsage) != 0 || !st.hasInput || !st.hasOutput
	// Conflicting session identities can never report complete coverage:
	// the sums below span sessions and stay a lower bound at best.
	if len(st.sessions) != 1 {
		out.Usage.Incomplete = true
	}
	// Scope and stable identity distinguish this per-step sum from a
	// cumulative resume observation. They are set whenever exactly one
	// native session was evidenced, even when counters are unknown, so a
	// resumed observation keeps its scope. The operation suffix keeps
	// consecutive observations in one reused session distinct. Absent
	// counters stay nil.
	if len(st.sessions) == 1 {
		out.Usage.SessionID = st.sessions[0]
		out.Usage.Scope = UsageScopePerStepSum
		out.Usage.CountedSteps = st.countedSteps
		out.Usage.ObservationID = observationID(st.sessions[0], st.countedSteps, opID)
	} else {
		out.Usage.SessionID = ""
		out.Usage.Scope = ""
		out.Usage.ObservationID = ""
		out.Usage.CountedSteps = st.countedSteps
	}
	// Interrupted invocations keep any partial sum as a lower bound but
	// mark it unattributed so the ledger never treats it as a clean delta.
	if interrupted && (st.hasInput || st.hasOutput || st.hasCached || st.hasReason) {
		out.Usage.Unattributed = true
		out.Usage.Incomplete = true
	}
	// Retain any explicit quota/rate-limit signal observed in the same
	// stream, independently of terminal precedence. Generic provider and
	// permission terminals leave Quota unknown. The first explicit signal
	// wins; incidental text never matches quotaKind.
	if st.quotaSignal != nil {
		kind := quotaKind(st.quotaSignal.message, st.quotaSignal.errType)
		if kind != "" {
			detail := firstNonEmpty(st.quotaSignal.message, st.quotaSignal.errType)
			out.Quota.Known = true
			out.Quota.Kind = kind
			out.Quota.Detail = truncateBounded(strings.TrimSpace(detail), maxQuotaDetail)
			if len(st.sessions) == 1 {
				out.Quota.SessionID = st.sessions[0]
			} else if st.quotaSignal.session != "" {
				out.Quota.SessionID = st.quotaSignal.session
			}
			out.Quota.ResetHint = extractResetHint(detail)
		}
	} else if st.terminal != nil {
		if kind := quotaKind(st.terminal.message, st.terminal.errType); kind != "" {
			detail := firstNonEmpty(st.terminal.message, st.terminal.errType)
			out.Quota.Known = true
			out.Quota.Kind = kind
			out.Quota.Detail = truncateBounded(strings.TrimSpace(detail), maxQuotaDetail)
			if len(st.sessions) == 1 {
				out.Quota.SessionID = st.sessions[0]
			} else if st.terminal.session != "" {
				out.Quota.SessionID = st.terminal.session
			}
			out.Quota.ResetHint = extractResetHint(detail)
		}
	}
}

// fillQuota retains a bounded structured quota observation when a terminal
// error carries an explicit quota or rate-limit signal. It collects the
// first explicit signal independently of terminal precedence so a generic
// terminal arriving first cannot hide a later quota signal. Permission and
// generic provider terminals leave Quota unknown, and arbitrary prose never
// populates it.
func fillQuota(out *Result, st *streamState) {
	out.Quota = Quota{}
	signal := st.quotaSignal
	if signal == nil {
		signal = st.terminal
	}
	if signal == nil {
		return
	}
	kind := quotaKind(signal.message, signal.errType)
	if kind == "" {
		return
	}
	detail := firstNonEmpty(signal.message, signal.errType)
	out.Quota.Known = true
	out.Quota.Kind = kind
	out.Quota.Detail = truncateBounded(strings.TrimSpace(detail), maxQuotaDetail)
	if len(st.sessions) == 1 {
		out.Quota.SessionID = st.sessions[0]
	} else if signal.session != "" {
		out.Quota.SessionID = signal.session
	}
	out.Quota.ResetHint = extractResetHint(detail)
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
		// Truncate at a UTF-8 boundary.
		limit := 2048
		for limit > 0 && !utf8.RuneStart(s[limit]) {
			limit--
		}
		s = s[:limit]
	}
	return s
}

// parsePartialUsage best-effort parses stdout for interrupted paths. It
// accumulates whatever validated per-step sums preceded the interruption
// and ignores malformed tails so the caller can retain a lower bound as
// unattributed rather than unknown.
func parsePartialUsage(stdout []byte) *streamState {
	st := &streamState{}
	for _, line := range bytes.Split(stdout, []byte("\n")) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		_ = parseStreamLine(line, st)
	}
	return st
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
