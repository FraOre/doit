// Package state provides local persistence primitives for run execution.
//
// A state root holds one advisory writer lock plus one directory per run.
// The writer lock is a single flock on a stable state-root inode, held for
// the writer's lifetime; a second writer is rejected even when it targets a
// different run. The lock inode is never removed. The winning creator
// synchronizes the whole ancestor chain after acquiring the lock, so no
// usable writer is ever returned over entries left unsynchronized by a
// racing creator. Readers load snapshots without taking the lock and
// always observe a complete old or new file because updates are installed
// with an atomic rename.
//
// Each run keeps one versioned JSON snapshot with a monotonic revision,
// the controller generation, immutable approval inputs, reservations,
// timing evidence, one foreground operation and sorted background operation
// intents. Operation results are
// stored as immutable owner-only artifacts keyed by operation sequence;
// a snapshot may reference only installed artifacts, and an unreferenced
// artifact can never authorize a transition.
//
// Durability uses write-to-temp, sync, close, rename, sync-parent. Any
// failure is surfaced; a failure after the rename marks the writer
// uncertain, refuses further writes, and bars launch authorization until
// reconciliation synchronizes the required directories and reloads the
// durable state. Readers always observe a complete old or new file, and
// newly created directory entries are synchronized before a run becomes
// usable.
//
// A paid intent reserves its role invocation and matching developer
// attempt or review cycle in the same atomic revision. Reservations change
// only when a new paid intent is created; updates to the same operation
// retain the original reservation. A paid operation stays bound to the
// task and role for which its reservation was persisted: same-sequence
// updates may record lifecycle and evidence but must not change the
// operation's identity or binding.
//
// A persisted unresolved operation fences new work across the whole state
// root even after the writer lock is released. Clearing or replacing an
// operation validates the persisted outgoing operation first: its outcome
// must be recorded with matching evidence, including its original candidate
// identity, and cleanup must be confirmed either by the intent or by the
// matching durable evidence, so a durable publication intent finalizes
// approval and intent removal in one atomic update. An uncertain result
// never becomes confirmed through a snapshot field change; only the
// explicit reconciliation path records later cleanup proof. A monotonic
// per-run operation sequence high-water mark rejects reused sequences, so
// a retry gets its own identity and evidence. Only a completed operation
// whose referenced result matches it clears the fence, and uncertain
// cleanup never does.
// A persisted PID is evidence only: this package never signals a process
// based on a stored PID.
package state

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/FraOre/doit/internal/validate"
)

// SnapshotVersion is the only snapshot and result version this package reads.
const SnapshotVersion = 1

// Run statuses carried by snapshots. Transition policy belongs to later tasks.
const (
	RunCreated              = "created"
	RunRunning              = "running"
	RunPaused               = "paused"
	RunCompleted            = "completed"
	RunCompletedWithBlocked = "completed_with_blocked_tasks"
	RunFailed               = "failed"
	RunStopped              = "stopped"
)

// Task states carried by snapshots. Transition policy belongs to later tasks.
const (
	TaskPending      = "pending"
	TaskImplementing = "implementing"
	TaskVerifying    = "verifying"
	TaskReviewing    = "reviewing"
	TaskCorrecting   = "correcting"
	TaskApproved     = "approved"
	TaskBlocked      = "blocked"
)

// Operation kinds that may carry an intent.
const (
	OpDevelop   = "develop"
	OpVerify    = "verify"
	OpReview    = "review"
	OpPublish   = "publish"
	OpGit       = "git"
	OpPreflight = "preflight"
)

// Operation lifecycle states.
const (
	OpIntended  = "intended"
	OpStarted   = "started"
	OpCompleted = "completed"
)

// Cleanup proofs. Only confirmed cleanup allows a handoff.
const (
	CleanupConfirmed = "confirmed"
	CleanupUncertain = "uncertain"
)

// Paid roles.
const (
	RoleDeveloper = "developer"
	RoleReviewer  = "reviewer"
)

// Review verdicts recorded in verdict evidence.
const (
	VerdictApproved         = "approved"
	VerdictChangesRequested = "changes_requested"
	VerdictBlocked          = "blocked"
)

var (
	// ErrLocked reports a second writer for the same state root.
	ErrLocked = errors.New("state: state root is held by another writer")
	// ErrConflict reports a snapshot save with a non-successor revision.
	ErrConflict = errors.New("state: snapshot revision conflict")
	// ErrFenced reports persisted unresolved execution blocking new work.
	ErrFenced = errors.New("state: unresolved execution fences new work")
	// ErrResultExists reports an attempt to overwrite an immutable result.
	ErrResultExists = errors.New("state: result artifact already exists")
	// ErrMaybeVisible reports a durability failure after the rename step.
	// The new snapshot may already be visible; reconcile before treating
	// the operation as durable or launching work.
	ErrMaybeVisible = errors.New("state: durability uncertain after rename; reconcile before launching work")
)

var (
	runIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)
	hex40Re = regexp.MustCompile(`^[0-9a-f]{40}$`)
	hex64Re = regexp.MustCompile(`^[0-9a-f]{64}$`)
	slugRe  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
)

const (
	maxSnapshotBytes = 4 << 20
	maxPlanBytes     = 1 << 20
	maxConfigBytes   = 256 << 10
	maxResultDetail  = 8 << 10
	maxSummaryLen    = 4 << 10
	maxCleanupDetail = 4 << 10
	maxSessionID     = 256
	maxPathLen       = 4096
	maxRefs          = 8192
	maxHistory       = 4096
	maxGateOps       = 64
	maxGitProcesses  = 64
	maxMapEntries    = 1024
	maxTimeoutMs     = int64(7 * 24 * time.Hour / time.Millisecond)
)

const (
	lockFileName     = "writer.lock"
	runsDirName      = "runs"
	snapshotFileName = "snapshot.json"
	resultsDirName   = "results"
)

// Approval carries the immutable validated inputs a run was approved with.
// PlanBytes and ConfigBytes retain the exact approved bytes; the digests and
// pinned executable identities bind resume to the same inputs.
type Approval struct {
	PlanBytes    string          `json:"plan_bytes"`
	PlanSHA256   string          `json:"plan_sha256"`
	ConfigBytes  string          `json:"config_bytes"`
	ConfigSHA256 string          `json:"config_sha256"`
	RepoRoot     string          `json:"repo_root"`
	BaseCommit   string          `json:"base_commit"`
	ConfigPath   string          `json:"config_path"`
	StateRoot    string          `json:"state_root"`
	GitPath      string          `json:"git_path"`
	GitSHA256    string          `json:"git_sha256"`
	DevPath      string          `json:"dev_path"`
	DevSHA256    string          `json:"dev_sha256"`
	RevPath      string          `json:"rev_path"`
	RevSHA256    string          `json:"rev_sha256"`
	GatePaths    []string        `json:"gate_paths"`
	GateSHA256   []string        `json:"gate_sha256"`
	Digest       string          `json:"approval_digest"`
	TaskOrder    []string        `json:"task_order"`
	Plan         validate.Plan   `json:"plan"`
	Config       validate.Config `json:"config"`
}

// ApprovalFromValidation maps MVP-02 validation output to snapshot approval inputs.
func ApprovalFromValidation(res *validate.Result) Approval {
	var a Approval
	if res == nil {
		return a
	}
	a.PlanBytes = string(res.PlanBytes)
	a.PlanSHA256 = res.PlanSHA256
	a.ConfigBytes = string(res.ConfigBytes)
	a.ConfigSHA256 = res.ConfigSHA256
	a.RepoRoot = res.RepoRoot
	a.BaseCommit = res.BaseCommit
	a.ConfigPath = res.ConfigPath
	a.StateRoot = res.StateRoot
	a.GitPath = res.GitPath
	a.GitSHA256 = res.GitSHA256
	a.DevPath = res.DevPath
	a.DevSHA256 = res.DevSHA256
	a.RevPath = res.RevPath
	a.RevSHA256 = res.RevSHA256
	a.GatePaths = append([]string{}, res.GatePaths...)
	a.GateSHA256 = append([]string{}, res.GateSHA256...)
	a.Digest = res.ApprovalDigest
	a.TaskOrder = append([]string{}, res.TaskOrder...)
	a.Plan = res.Plan
	a.Config = res.Config
	return a
}

// TaskState is the persisted per-task record with compact evidence.
type TaskState struct {
	ID               string `json:"id"`
	State            string `json:"state"`
	ActiveMs         int64  `json:"active_ms"`
	ActiveIncomplete bool   `json:"active_incomplete"`
	ActivatedAt      string `json:"activated_at,omitempty"`
	WaitReason       string `json:"wait_reason,omitempty"`
	LastOperationSeq uint64 `json:"last_operation_seq,omitempty"`
	WorkspacePath    string `json:"workspace_path,omitempty"`
	Summary          string `json:"summary,omitempty"`
	// Implementer records the current correction role: "" or "developer"
	// means the economical developer owns implementation; "lead" means the
	// technical lead has taken over and remains implementer for the task.
	Implementer string `json:"implementer,omitempty"`
	// BlockReason records the stable reason a task became blocked.
	BlockReason string `json:"block_reason,omitempty"`
	// Candidate is the latest sealed candidate commit for the task.
	Candidate            string `json:"candidate,omitempty"`
	IntegratedCheckpoint string `json:"integrated_checkpoint,omitempty"`
	RememberedParent     string `json:"remembered_parent,omitempty"`
	// TaskParent is the approved tip the current candidate was sealed from.
	TaskParent           string   `json:"task_parent,omitempty"`
	WorktreeParent       string   `json:"worktree_parent,omitempty"`
	UncertainBudgetMs    int64    `json:"uncertain_budget_ms,omitempty"`
	Attempt              string   `json:"attempt,omitempty"`
	WorktreeGeneration   string   `json:"worktree_generation,omitempty"`
	GateOpSeqs           []uint64 `json:"gate_op_seqs,omitempty"`
	ReviewOpSeq          uint64   `json:"review_op_seq,omitempty"`
	HandoffResultSeq     uint64   `json:"handoff_result_seq,omitempty"`
	GateFailure          string   `json:"gate_failure,omitempty"`
	ReviewHead           string   `json:"review_head,omitempty"`
	VerificationCheckout string   `json:"verification_checkout,omitempty"`
}

// Reservations is the durable paid-work ledger. A paid spawn reserves its
// role invocation and matching developer attempt, lead correction or review
// cycle in the same atomic revision, so the reservation survives interruption
// or launch failure. Lead implementation shares the reviewer invocation
// budget with review but consumes the separate lead correction counter.
type Reservations struct {
	DeveloperInvocations int            `json:"developer_invocations"`
	ReviewerInvocations  int            `json:"reviewer_invocations"`
	DeveloperAttempts    map[string]int `json:"developer_attempts"`
	LeadCorrections      map[string]int `json:"lead_corrections"`
	ReviewCycles         map[string]int `json:"review_cycles"`
}

// RoleUsage is a small normalized usage record per role.
// ReasoningTokens tracks supplemental reasoning separately and never gates
// budgets. Unknown counts invocations with unknown chargeable (input/output)
// tokens so partial coverage survives serialization. Incomplete records
// chargeable (input/output) gaps and gates token budgets; supplemental
// (cached/reasoning) gaps are tracked separately in
// SupplementalIncomplete and never gate budgets.
type RoleUsage struct {
	Invocations            int   `json:"invocations"`
	InputTokens            int64 `json:"input_tokens"`
	OutputTokens           int64 `json:"output_tokens"`
	CachedTokens           int64 `json:"cached_tokens"`
	ReasoningTokens        int64 `json:"reasoning_tokens,omitempty"`
	Unknown                int   `json:"unknown,omitempty"`
	Incomplete             bool  `json:"incomplete,omitempty"`
	SupplementalIncomplete bool  `json:"supplemental_incomplete,omitempty"`
}

// GateEvidence binds a verification outcome to its installed result artifact.
type GateEvidence struct {
	OpSeq     uint64 `json:"op_seq"`
	TaskID    string `json:"task_id"`
	GateName  string `json:"gate_name"`
	Passed    bool   `json:"passed"`
	ResultSeq uint64 `json:"result_seq"`
}

// VerdictEvidence binds a review verdict to its installed result artifact.
type VerdictEvidence struct {
	OpSeq            uint64 `json:"op_seq"`
	TaskID           string `json:"task_id"`
	Verdict          string `json:"verdict"`
	Candidate        string `json:"candidate,omitempty"`
	ResultSeq        uint64 `json:"result_seq"`
	CheckoutCheckSeq uint64 `json:"checkout_check_seq,omitempty"`
}

// GitProcess records one managed subprocess within a compound Git operation.
// Its identity is evidence only and never authorizes a signal.
type GitProcess struct {
	Command                 string `json:"command"`
	PID                     int    `json:"pid"`
	PGID                    int    `json:"pgid"`
	Cleanup                 string `json:"cleanup,omitempty"`
	CleanupDetail           string `json:"cleanup_detail,omitempty"`
	Exited                  bool   `json:"exited,omitempty"`
	ExitCode                int    `json:"exit_code"`
	TimedOut                bool   `json:"timed_out,omitempty"`
	Cancelled               bool   `json:"cancelled,omitempty"`
	Signal                  string `json:"signal,omitempty"`
	RefTransactionCommitted bool   `json:"ref_transaction_committed,omitempty"`
}

// Operation is the persisted intent for one agent, verification or Git step.
// Gate, review and publication bindings preserve the fields needed for publication.
// NativeSession records the role-specific launch context for a native turn.
type NativeSession struct {
	AdapterVersion string            `json:"adapter_version"`
	Workspace      string            `json:"workspace"`
	ResumeID       string            `json:"resume_id,omitempty"`
	StoreSelectors map[string]string `json:"store_selectors,omitempty"`
}

type Operation struct {
	Seq                  uint64         `json:"seq"`
	Kind                 string         `json:"kind"`
	TaskID               string         `json:"task_id,omitempty"`
	Role                 string         `json:"role,omitempty"`
	Paid                 bool           `json:"paid"`
	ReservedInvocation   bool           `json:"reserved_invocation,omitempty"`
	ReservedAttempt      bool           `json:"reserved_attempt,omitempty"`
	ReservedLead         bool           `json:"reserved_lead_correction,omitempty"`
	ReservedCycle        bool           `json:"reserved_cycle,omitempty"`
	InFlightAllowanceMs  int64          `json:"in_flight_allowance_ms"`
	RunActiveAtIntentMs  int64          `json:"run_active_at_intent_ms,omitempty"`
	TaskActiveAtIntentMs int64          `json:"task_active_at_intent_ms,omitempty"`
	PID                  int            `json:"pid,omitempty"`
	PGID                 int            `json:"pgid,omitempty"`
	SessionID            string         `json:"session_id,omitempty"`
	Native               *NativeSession `json:"native,omitempty"`
	GitProcesses         []GitProcess   `json:"git_processes,omitempty"`
	TaskParent           string         `json:"task_parent,omitempty"`
	Candidate            string         `json:"candidate,omitempty"`
	GateOpSeqs           []uint64       `json:"gate_op_seqs,omitempty"`
	ReviewOpSeq          *uint64        `json:"review_op_seq,omitempty"`
	ExpectedOld          string         `json:"expected_old,omitempty"`
	ExpectedNew          string         `json:"expected_new,omitempty"`
	Attempt              string         `json:"attempt,omitempty"`
	VerificationCheckout string         `json:"verification_checkout,omitempty"`
	State                string         `json:"state"`
	Cleanup              string         `json:"cleanup,omitempty"`
	CleanupDetail        string         `json:"cleanup_detail,omitempty"`
	AttestedAction       string         `json:"attested_action,omitempty"`
}

// Snapshot is one versioned run record. Revision increases by one per
// save; approval inputs are immutable across revisions. OpSeqHighWater is
// the monotonic per-run operation sequence mark maintained by Save: a new
// intent must take a sequence above it, and Save stamps it.
type Snapshot struct {
	Version               int                    `json:"version"`
	RunID                 string                 `json:"run_id"`
	Revision              uint64                 `json:"revision"`
	Generation            uint64                 `json:"generation"`
	OpSeqHighWater        uint64                 `json:"op_seq_high_water"`
	RecoveryAccountedSeq  uint64                 `json:"recovery_accounted_seq,omitempty"`
	CreatedAt             string                 `json:"created_at"`
	StartedAt             string                 `json:"started_at,omitempty"`
	UpdatedAt             string                 `json:"updated_at"`
	Approval              Approval               `json:"approval"`
	RunStatus             string                 `json:"run_status"`
	RunActiveMs           int64                  `json:"run_active_ms"`
	RunActiveIncomplete   bool                   `json:"run_active_incomplete"`
	UncertainBudgetMs     int64                  `json:"uncertain_budget_ms"`
	RunDebitAtStartMs     int64                  `json:"run_debit_at_start_ms,omitempty"`
	Tasks                 []TaskState            `json:"tasks"`
	Sessions              map[string]string      `json:"sessions"`
	Reservations          Reservations           `json:"reservations"`
	Usage                 map[string]RoleUsage   `json:"usage"`
	UsageScopes           map[string]RoleUsage   `json:"usage_scopes,omitempty"`
	UsageBaselines        map[string]UsageCursor `json:"usage_baselines,omitempty"`
	TurnEvidence          []TurnRecord           `json:"turn_evidence,omitempty"`
	QuotaObservations     []QuotaObservation     `json:"quota_observations,omitempty"`
	ObservedSteps         map[string]bool        `json:"observed_steps,omitempty"`
	GateHistory           []GateEvidence         `json:"gate_history"`
	ReviewHistory         []VerdictEvidence      `json:"review_history"`
	ResultRefs            []uint64               `json:"result_refs"`
	CurrentOperation      *Operation             `json:"current_operation"`
	Operations            []*Operation           `json:"operations,omitempty"`
	RecoveryIntegrityHold bool                   `json:"recovery_integrity_hold,omitempty"`
	PendingPublication    *Operation             `json:"pending_publication,omitempty"`
	ApprovedTip           string                 `json:"approved_tip,omitempty"`
	StopReason            string                 `json:"stop_reason,omitempty"`
}

// Result is one bounded normalized operation outcome stored as an
// immutable owner-only artifact keyed by operation sequence.
type Result struct {
	Version              int            `json:"version"`
	Seq                  uint64         `json:"seq"`
	RunID                string         `json:"run_id"`
	Kind                 string         `json:"kind"`
	TaskID               string         `json:"task_id,omitempty"`
	Passed               bool           `json:"passed"`
	DurationMs           int64          `json:"duration_ms"`
	Detail               string         `json:"detail,omitempty"`
	OutputExcerpt        string         `json:"output_excerpt,omitempty"`
	Cleanup              string         `json:"cleanup"`
	CleanupDetail        string         `json:"cleanup_detail,omitempty"`
	TaskParent           string         `json:"task_parent,omitempty"`
	Candidate            string         `json:"candidate,omitempty"`
	Attempt              string         `json:"attempt,omitempty"`
	VerificationCheckout string         `json:"verification_checkout,omitempty"`
	PID                  int            `json:"pid,omitempty"`
	PGID                 int            `json:"pgid,omitempty"`
	SessionID            string         `json:"session_id,omitempty"`
	Native               *NativeSession `json:"native,omitempty"`
	GitProcesses         []GitProcess   `json:"git_processes,omitempty"`
	// Observed usage and timing evidence per invocation. Nil means the
	// measurement was missing and is recorded explicitly as unknown.
	InputTokens     *int64 `json:"input_tokens,omitempty"`
	OutputTokens    *int64 `json:"output_tokens,omitempty"`
	CachedTokens    *int64 `json:"cached_tokens,omitempty"`
	ReasoningTokens *int64 `json:"reasoning_tokens,omitempty"`
	// UsageReplay carries normalized adapter observations so recovery can
	// rebuild the ledger from an installed result before advancing state.
	UsageSession       string        `json:"usage_session,omitempty"`
	UsageScope         string        `json:"usage_scope,omitempty"`
	UsageObservationID string        `json:"usage_observation_id,omitempty"`
	UsageCounters      UsageCounters `json:"usage_counters,omitempty"`
	UsageIncomplete    bool          `json:"usage_incomplete,omitempty"`
	UsageUnattributed  bool          `json:"usage_unattributed,omitempty"`
	UsageFresh         bool          `json:"usage_fresh,omitempty"`
	UsageSnapshot      *UsageCursor  `json:"usage_snapshot,omitempty"`
	UsageSteps         []UsageStep   `json:"usage_steps,omitempty"`
	UsageQuotaKnown    bool          `json:"usage_quota_known,omitempty"`
	UsageQuotaScope    string        `json:"usage_quota_scope,omitempty"`
	UsageQuotaDetail   string        `json:"usage_quota_detail,omitempty"`
	// Incomplete marks partial coverage without inventing exact billing.
	// Unattributed marks interrupted observations that cannot be attributed
	// to their scope. QuotaKind carries a provider-neutral quota signal
	// observed with the invocation ("quota" or "provider" fence later turns).
	Incomplete   bool   `json:"incomplete,omitempty"`
	Unattributed bool   `json:"unattributed,omitempty"`
	QuotaKind    string `json:"quota_kind,omitempty"`
	// Phase names the controller phase that produced the result
	// (for example "develop", "verify:<gate>", "review", "publish").
	Phase string `json:"phase,omitempty"`
	// Model records the operator-configured model identity for paid turns.
	Model string `json:"model,omitempty"`
}

// HasUnresolvedExecution reports whether the snapshot fences new work: any
// outstanding operation that has not completed with confirmed cleanup blocks
// launches. An attested retry or block keeps its sequence-bound fence until
// the corresponding task disposition clears the operation.
func (s Snapshot) HasUnresolvedExecution() bool {
	if s.RecoveryIntegrityHold {
		return true
	}
	for _, op := range s.allOperations() {
		if op != nil && (op.AttestedAction != "" || !(op.State == OpCompleted && op.Cleanup == CleanupConfirmed)) {
			return true
		}
	}
	return false
}

func (s Snapshot) allOperations() []*Operation {
	ops := append([]*Operation(nil), s.Operations...)
	if s.CurrentOperation != nil {
		ops = append(ops, s.CurrentOperation)
	}
	return ops
}

func (s Snapshot) operation(seq uint64) *Operation {
	if s.CurrentOperation != nil && s.CurrentOperation.Seq == seq {
		return s.CurrentOperation
	}
	for _, op := range s.Operations {
		if op != nil && op.Seq == seq {
			return op
		}
	}
	return nil
}

// FindOperation returns the outstanding operation with the given sequence,
// searching the foreground slot and the background list. It reports nil
// when no such operation exists.
func (s Snapshot) FindOperation(seq uint64) *Operation {
	return s.operation(seq)
}

// ReferencesResult reports whether the snapshot references the result
// sequence. Only referenced results can authorize a transition.
func (s Snapshot) ReferencesResult(seq uint64) bool {
	for _, r := range s.ResultRefs {
		if r == seq {
			return true
		}
	}
	return false
}

// NewRunID generates 128 random bits encoded as lowercase hex.
func NewRunID() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("state: cannot generate run ID: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

// ValidateRunID checks the approved run ID format.
func ValidateRunID(id string) error {
	if !runIDRe.MatchString(id) {
		return fmt.Errorf("state: invalid run ID")
	}
	return nil
}

// CanonicalRoot resolves the state root to an absolute symlink-free path.
func CanonicalRoot(p string) (string, error) {
	if p == "" {
		return "", fmt.Errorf("state: state root is empty")
	}
	if !filepath.IsAbs(p) {
		return "", fmt.Errorf("state: state root must be an absolute path")
	}
	clean := filepath.Clean(p)
	cur := clean
	var tail []string
	for {
		if _, err := os.Lstat(cur); err == nil {
			break
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return clean, nil
		}
		tail = append([]string{filepath.Base(cur)}, tail...)
		cur = parent
	}
	resolved, err := filepath.EvalSymlinks(cur)
	if err != nil {
		return "", fmt.Errorf("state: cannot resolve state root: %w", err)
	}
	out := resolved
	for _, t := range tail {
		out = filepath.Join(out, t)
	}
	return filepath.Clean(out), nil
}

// LockPath returns the stable writer-lock inode path for a state root.
func LockPath(root string) string {
	return filepath.Join(filepath.Clean(root), lockFileName)
}

// RunDir returns the private run directory for a run ID.
func RunDir(root, runID string) string {
	return filepath.Join(filepath.Clean(root), runsDirName, runID)
}

// ResultsDir returns the immutable result artifact directory for a run.
func ResultsDir(root, runID string) string {
	return filepath.Join(RunDir(root, runID), resultsDirName)
}

// SnapshotPath returns the versioned snapshot path for a run.
func SnapshotPath(root, runID string) string {
	return filepath.Join(RunDir(root, runID), snapshotFileName)
}

func resultPath(root, runID string, seq uint64) string {
	return filepath.Join(ResultsDir(root, runID), fmt.Sprintf("%08d.json", seq))
}

func sha256Hex(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func checkText(s, field string, maxLen int) error {
	if strings.Contains(s, "\x00") {
		return fmt.Errorf("state: %s must not contain NUL", field)
	}
	if !utf8.ValidString(s) {
		return fmt.Errorf("state: %s is not valid UTF-8", field)
	}
	if len(s) > maxLen {
		return fmt.Errorf("state: %s exceeds %d bytes", field, maxLen)
	}
	return nil
}

func checkAbsPath(s, field string) error {
	if s == "" {
		return fmt.Errorf("state: %s is empty", field)
	}
	if len(s) > maxPathLen {
		return fmt.Errorf("state: %s exceeds %d bytes", field, maxPathLen)
	}
	if strings.Contains(s, "\x00") {
		return fmt.Errorf("state: %s must not contain NUL", field)
	}
	if !filepath.IsAbs(s) {
		return fmt.Errorf("state: %s must be an absolute path", field)
	}
	return nil
}

func checkHex(s, field string, allow40 bool) error {
	if s == "" {
		return fmt.Errorf("state: %s is empty", field)
	}
	if hex64Re.MatchString(s) {
		return nil
	}
	if allow40 && hex40Re.MatchString(s) {
		return nil
	}
	return fmt.Errorf("state: %s is not an object ID", field)
}

func checkTimestamp(s, field string) error {
	if s == "" {
		return fmt.Errorf("state: %s is empty", field)
	}
	if _, err := time.Parse(time.RFC3339, s); err != nil {
		return fmt.Errorf("state: %s is not an RFC 3339 timestamp", field)
	}
	return nil
}

func validateApproval(a Approval) error {
	if len(a.PlanBytes) > maxPlanBytes {
		return fmt.Errorf("state: approval plan_bytes exceeds %d bytes", maxPlanBytes)
	}
	if len(a.ConfigBytes) > maxConfigBytes {
		return fmt.Errorf("state: approval config_bytes exceeds %d bytes", maxConfigBytes)
	}
	if !utf8.ValidString(a.PlanBytes) {
		return fmt.Errorf("state: approval plan_bytes is not valid UTF-8")
	}
	if !utf8.ValidString(a.ConfigBytes) {
		return fmt.Errorf("state: approval config_bytes is not valid UTF-8")
	}
	if !hex64Re.MatchString(a.PlanSHA256) {
		return fmt.Errorf("state: approval plan_sha256 is not a SHA-256 hex digest")
	}
	if !hex64Re.MatchString(a.ConfigSHA256) {
		return fmt.Errorf("state: approval config_sha256 is not a SHA-256 hex digest")
	}
	if sha256Hex(a.PlanBytes) != a.PlanSHA256 {
		return fmt.Errorf("state: approval plan_sha256 does not match plan_bytes")
	}
	if sha256Hex(a.ConfigBytes) != a.ConfigSHA256 {
		return fmt.Errorf("state: approval config_sha256 does not match config_bytes")
	}
	if err := checkAbsPath(a.RepoRoot, "approval repo_root"); err != nil {
		return err
	}
	if err := checkHex(a.BaseCommit, "approval base_commit", true); err != nil {
		return err
	}
	if err := checkAbsPath(a.ConfigPath, "approval config_path"); err != nil {
		return err
	}
	if err := checkAbsPath(a.StateRoot, "approval state_root"); err != nil {
		return err
	}
	if err := checkAbsPath(a.GitPath, "approval git_path"); err != nil {
		return err
	}
	if !hex64Re.MatchString(a.GitSHA256) {
		return fmt.Errorf("state: approval git_sha256 is not a SHA-256 hex digest")
	}
	if err := checkAbsPath(a.DevPath, "approval dev_path"); err != nil {
		return err
	}
	if !hex64Re.MatchString(a.DevSHA256) {
		return fmt.Errorf("state: approval dev_sha256 is not a SHA-256 hex digest")
	}
	if err := checkAbsPath(a.RevPath, "approval rev_path"); err != nil {
		return err
	}
	if !hex64Re.MatchString(a.RevSHA256) {
		return fmt.Errorf("state: approval rev_sha256 is not a SHA-256 hex digest")
	}
	if len(a.GatePaths) != len(a.GateSHA256) {
		return fmt.Errorf("state: approval gate paths and fingerprints differ in length")
	}
	for i := range a.GatePaths {
		if err := checkAbsPath(a.GatePaths[i], fmt.Sprintf("approval gate_paths[%d]", i)); err != nil {
			return err
		}
		if !hex64Re.MatchString(a.GateSHA256[i]) {
			return fmt.Errorf("state: approval gate_sha256[%d] is not a SHA-256 hex digest", i)
		}
	}
	if !hex64Re.MatchString(a.Digest) {
		return fmt.Errorf("state: approval digest is not a SHA-256 hex digest")
	}
	if len(a.TaskOrder) == 0 || len(a.TaskOrder) > 256 {
		return fmt.Errorf("state: approval task_order must list 1-256 tasks")
	}
	for i, id := range a.TaskOrder {
		if !slugRe.MatchString(id) {
			return fmt.Errorf("state: approval task_order[%d] is not a task ID", i)
		}
	}
	if a.Plan.Version != 1 {
		return fmt.Errorf("state: approval plan has incompatible version")
	}
	if !reflect.DeepEqual(a.TaskOrder, a.Plan.TaskOrder) {
		return fmt.Errorf("state: approval task_order does not match the plan")
	}
	if a.Config.Version != 1 {
		return fmt.Errorf("state: approval config has incompatible version")
	}
	if len(a.Config.Developer.Argv) == 0 || strings.TrimSpace(a.Config.Developer.Model) == "" {
		return fmt.Errorf("state: approval developer config is incomplete")
	}
	if len(a.Config.Reviewer.Argv) == 0 || strings.TrimSpace(a.Config.Reviewer.Model) == "" {
		return fmt.Errorf("state: approval reviewer config is incomplete")
	}
	if v := a.Config.Limits.ConcurrentDevelopers; v < 0 || v > validate.MaxConcurrentDevelopers {
		return fmt.Errorf("state: approval concurrent_developers is out of range")
	}
	// MVP-06 additions: allow zero as legacy (pre-MVP-06 snapshots) while
	// requiring in-range values when present.
	if v := a.Config.Limits.TechnicalLeadCorrections; v != 0 && (v < 1 || v > 100) {
		return fmt.Errorf("state: approval technical_lead_corrections is out of range")
	}
	for _, s := range []string{a.Config.Sessions.Developer, a.Config.Sessions.Review, a.Config.Sessions.LeadImplementation} {
		if s != "" && s != "fresh" && s != "reuse" {
			return fmt.Errorf("state: approval session policy must be fresh or reuse")
		}
	}
	return nil
}

func validateOperation(op *Operation) error {
	if op.Seq == 0 {
		return fmt.Errorf("state: operation seq must be positive")
	}
	switch op.Kind {
	case OpDevelop, OpVerify, OpReview, OpPublish, OpGit, OpPreflight:
	default:
		return fmt.Errorf("state: operation kind %q is unknown", op.Kind)
	}
	if op.TaskID != "" && !slugRe.MatchString(op.TaskID) {
		return fmt.Errorf("state: operation task_id is not a task ID")
	}
	switch op.Role {
	case "", RoleDeveloper, RoleReviewer:
	default:
		return fmt.Errorf("state: operation role %q is unknown", op.Role)
	}
	if op.Paid {
		if op.Role == "" {
			return fmt.Errorf("state: paid operation requires a role")
		}
		if op.TaskID == "" {
			return fmt.Errorf("state: paid operation requires a task for its reservation")
		}
		if !op.ReservedInvocation {
			return fmt.Errorf("state: paid operation requires a reserved role invocation")
		}
		if op.Role == RoleDeveloper {
			if !op.ReservedAttempt {
				return fmt.Errorf("state: paid developer operation requires a reserved attempt")
			}
			if op.ReservedCycle || op.ReservedLead {
				return fmt.Errorf("state: paid developer operation must not reserve a review cycle or lead correction")
			}
		}
		if op.Role == RoleReviewer {
			// Reviewer role covers both structured review (ReservedCycle)
			// and direct lead implementation (ReservedLead). Exactly one of
			// the two task counters must be reserved.
			hasCycle := op.ReservedCycle
			hasLead := op.ReservedLead
			if op.Kind == OpReview {
				if !hasCycle || hasLead {
					return fmt.Errorf("state: paid reviewer operation requires a reserved review cycle")
				}
			} else if op.Kind == OpDevelop {
				if !hasLead || hasCycle {
					return fmt.Errorf("state: paid lead operation requires a reserved lead correction")
				}
			} else {
				// Publish, verify and git reviewer steps, if ever paid,
				// must still reserve exactly one applicable counter.
				if hasCycle == hasLead {
					return fmt.Errorf("state: paid reviewer operation must reserve exactly one cycle or lead correction")
				}
			}
			if op.ReservedAttempt {
				return fmt.Errorf("state: paid reviewer operation must not reserve a developer attempt")
			}
		}
		if op.Role != RoleDeveloper && op.Role != RoleReviewer {
			return fmt.Errorf("state: paid operation role %q is unknown", op.Role)
		}
	} else if op.ReservedInvocation || op.ReservedAttempt || op.ReservedCycle || op.ReservedLead {
		return fmt.Errorf("state: unpaid operation must not carry a reservation")
	}
	if op.InFlightAllowanceMs < 0 || op.InFlightAllowanceMs > maxTimeoutMs {
		return fmt.Errorf("state: operation in_flight_allowance_ms is out of range")
	}
	if op.RunActiveAtIntentMs < 0 || op.RunActiveAtIntentMs > maxTimeoutMs {
		return fmt.Errorf("state: operation run_active_at_intent_ms is out of range")
	}
	if op.TaskActiveAtIntentMs < 0 || op.TaskActiveAtIntentMs > maxTimeoutMs {
		return fmt.Errorf("state: operation task_active_at_intent_ms is out of range")
	}
	if op.PID < 0 || op.PGID < 0 {
		return fmt.Errorf("state: operation PID/PGID must not be negative")
	}
	if err := checkText(op.SessionID, "operation session_id", maxSessionID); err != nil {
		return err
	}
	if op.Native != nil {
		if !op.Paid {
			return fmt.Errorf("state: native launch evidence requires a paid operation")
		}
		if err := validateNativeSession(op.Native); err != nil {
			return err
		}
	}
	if op.TaskParent != "" {
		if err := checkHex(op.TaskParent, "operation task_parent", true); err != nil {
			return err
		}
	}
	if op.Candidate != "" {
		if err := checkHex(op.Candidate, "operation candidate", true); err != nil {
			return err
		}
	}
	if checkout := op.VerificationCheckout; checkout != "" {
		if op.Kind != OpGit || op.Paid || op.TaskID == "" || op.TaskParent == "" || op.Candidate == "" || op.Attempt == "" ||
			!validVerificationCheckout(checkout, op.Attempt, op.Seq) {
			return fmt.Errorf("state: invalid verification checkout intent")
		}
	}
	if len(op.GateOpSeqs) > maxGateOps {
		return fmt.Errorf("state: operation gate_op_seqs exceeds %d entries", maxGateOps)
	}
	for i, s := range op.GateOpSeqs {
		if s == 0 {
			return fmt.Errorf("state: operation gate_op_seqs[%d] must be positive", i)
		}
	}
	if op.ReviewOpSeq != nil && *op.ReviewOpSeq == 0 {
		return fmt.Errorf("state: operation review_op_seq must be positive")
	}
	if op.ExpectedOld != "" {
		if err := checkHex(op.ExpectedOld, "operation expected_old", true); err != nil {
			return err
		}
	}
	if op.ExpectedNew != "" {
		if err := checkHex(op.ExpectedNew, "operation expected_new", true); err != nil {
			return err
		}
	}
	if op.Attempt != "" && !slugRe.MatchString(op.Attempt) {
		return fmt.Errorf("state: operation attempt is not a valid name")
	}
	switch op.State {
	case OpIntended, OpStarted, OpCompleted:
	default:
		return fmt.Errorf("state: operation state %q is unknown", op.State)
	}
	if op.State == OpCompleted {
		switch op.Cleanup {
		case CleanupConfirmed, CleanupUncertain:
		default:
			return fmt.Errorf("state: completed operation requires cleanup proof")
		}
	} else if op.Cleanup != "" && op.Cleanup != CleanupUncertain {
		return fmt.Errorf("state: operation cleanup %q is unknown", op.Cleanup)
	}
	if err := checkText(op.CleanupDetail, "operation cleanup_detail", maxCleanupDetail); err != nil {
		return err
	}
	if op.AttestedAction != "" && op.AttestedAction != "retry" && op.AttestedAction != "block" {
		return fmt.Errorf("state: operation attested_action must be retry or block")
	}
	if op.AttestedAction != "" && (op.State != OpCompleted || op.Cleanup != CleanupConfirmed) {
		return fmt.Errorf("state: an attested action requires a completed operation with confirmed cleanup")
	}
	if op.State == OpIntended && len(op.GitProcesses) != 0 {
		return fmt.Errorf("state: intended operation cannot record started Git processes")
	}
	return validateGitProcesses(op.Kind, op.GitProcesses, op.State == OpCompleted && op.AttestedAction == "")
}

func validVerificationCheckout(checkout, attempt string, seq uint64) bool {
	return slugRe.MatchString(checkout) && (checkout == attempt || checkout == fmt.Sprintf("v%d", seq))
}

func validateGitProcesses(kind string, processes []GitProcess, completed bool) error {
	if len(processes) == 0 {
		return nil
	}
	if (kind != OpGit && kind != OpPublish) || len(processes) > maxGitProcesses {
		return fmt.Errorf("state: invalid Git process list")
	}
	for i, child := range processes {
		if child.PID <= 0 || child.PGID <= 0 || child.Command == "" {
			return fmt.Errorf("state: Git process requires a command and process identity")
		}
		if err := checkText(child.Command, "Git process command", 128); err != nil {
			return err
		}
		if err := checkText(child.Signal, "Git process signal", 128); err != nil {
			return err
		}
		if err := checkText(child.CleanupDetail, "Git process cleanup detail", maxCleanupDetail); err != nil {
			return err
		}
		if child.RefTransactionCommitted && (kind != OpPublish || i != len(processes)-1 ||
			child.Command != "git update-ref" || !child.Exited || child.ExitCode != 0 ||
			child.Cleanup != CleanupConfirmed || child.TimedOut || child.Cancelled || child.Signal != "") {
			return fmt.Errorf("state: invalid completed publication ref transaction evidence")
		}
		if child.Cleanup == CleanupConfirmed {
			continue
		}
		if i != len(processes)-1 || (child.Cleanup != CleanupUncertain && (child.Cleanup != "" || completed)) {
			return fmt.Errorf("state: invalid Git process cleanup")
		}
	}
	return nil
}

func validateNativeSession(s *NativeSession) error {
	if !filepath.IsAbs(s.Workspace) || len(s.StoreSelectors) > 8 {
		return fmt.Errorf("state: native launch context is invalid")
	}
	if err := checkText(s.Workspace, "native workspace", 4096); err != nil {
		return err
	}
	if err := checkText(s.AdapterVersion, "native adapter version", 256); err != nil {
		return err
	}
	if err := checkText(s.ResumeID, "native resume ID", maxSessionID); err != nil {
		return err
	}
	for key, path := range s.StoreSelectors {
		switch key {
		case "HOME", "CODEX_HOME", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "OPENCODE_CONFIG", "OPENCODE_CONFIG_DIR":
		default:
			return fmt.Errorf("state: unknown native store selector")
		}
		if !filepath.IsAbs(path) {
			return fmt.Errorf("state: native store selector must be absolute")
		}
		if err := checkText(path, "native store selector path", 4096); err != nil {
			return err
		}
	}
	return nil
}

func validateResult(r Result) error {
	if r.Version != SnapshotVersion {
		return fmt.Errorf("state: result has incompatible version %d", r.Version)
	}
	if r.Seq == 0 {
		return fmt.Errorf("state: result seq must be positive")
	}
	if err := ValidateRunID(r.RunID); err != nil {
		return err
	}
	switch r.Kind {
	case OpDevelop, OpVerify, OpReview, OpPublish, OpGit, OpPreflight:
	default:
		return fmt.Errorf("state: result kind %q is unknown", r.Kind)
	}
	if r.TaskID != "" && !slugRe.MatchString(r.TaskID) {
		return fmt.Errorf("state: result task_id is not a task ID")
	}
	if r.DurationMs < 0 || r.DurationMs > maxTimeoutMs {
		return fmt.Errorf("state: result duration_ms is out of range")
	}
	detailLimit := maxResultDetail
	if r.Kind == OpReview {
		// A validated verdict is bounded to 16 KiB on input. JSON
		// re-encoding can expand some characters.
		detailLimit = 64 << 10
	}
	if err := checkText(r.Detail, "result detail", detailLimit); err != nil {
		return err
	}
	if r.PID < 0 || r.PGID < 0 {
		return fmt.Errorf("state: result PID/PGID must not be negative")
	}
	if err := checkText(r.SessionID, "result session_id", maxSessionID); err != nil {
		return err
	}
	if r.Native != nil {
		if r.Kind != OpDevelop && r.Kind != OpReview {
			return fmt.Errorf("state: native result requires a development or review operation")
		}
		if err := validateNativeSession(r.Native); err != nil {
			return err
		}
	}
	if r.Attempt != "" && !slugRe.MatchString(r.Attempt) {
		return fmt.Errorf("state: result attempt is not a valid name")
	}
	if checkout := r.VerificationCheckout; checkout != "" && (r.Kind != OpGit || r.TaskID == "" || r.TaskParent == "" ||
		r.Candidate == "" || r.Attempt == "" || !validVerificationCheckout(checkout, r.Attempt, r.Seq)) {
		return fmt.Errorf("state: invalid verification checkout result binding")
	}
	if err := checkText(r.OutputExcerpt, "result output_excerpt", maxResultDetail); err != nil {
		return err
	}
	switch r.Cleanup {
	case CleanupConfirmed, CleanupUncertain:
	default:
		return fmt.Errorf("state: result requires cleanup proof")
	}
	if err := checkText(r.CleanupDetail, "result cleanup_detail", maxCleanupDetail); err != nil {
		return err
	}
	if r.TaskParent != "" {
		if err := checkHex(r.TaskParent, "result task_parent", true); err != nil {
			return err
		}
	}
	if r.Candidate != "" {
		if err := checkHex(r.Candidate, "result candidate", true); err != nil {
			return err
		}
	}
	for _, tok := range []*int64{r.InputTokens, r.OutputTokens, r.CachedTokens, r.ReasoningTokens} {
		if tok != nil && *tok < 0 {
			return fmt.Errorf("state: result token observations must not be negative")
		}
	}
	if err := checkText(r.QuotaKind, "result quota kind", maxQuotaKindLen); err != nil {
		return err
	}
	if r.QuotaKind != "" && r.QuotaKind != "quota" && r.QuotaKind != "provider" {
		return fmt.Errorf("state: result quota kind %q is unknown", r.QuotaKind)
	}
	if err := checkText(r.Phase, "result phase", 128); err != nil {
		return err
	}
	if err := checkText(r.Model, "result model", 256); err != nil {
		return err
	}
	if err := validateResultUsage(r); err != nil {
		return err
	}
	if r.Phase == "attested-interruption" {
		if r.Passed || r.Cleanup != CleanupConfirmed || r.CleanupDetail == "" {
			return fmt.Errorf("state: attested interruption requires confirmed cleanup without phase success")
		}
		// The attestation settles the operation. Child observations remain
		// exactly as recorded at interruption, including an unfinished child.
		return validateGitProcesses(r.Kind, r.GitProcesses, false)
	}
	if len(r.GitProcesses) > 0 && r.Cleanup != r.GitProcesses[len(r.GitProcesses)-1].Cleanup {
		return fmt.Errorf("state: result cleanup differs from its final Git process")
	}
	return validateGitProcesses(r.Kind, r.GitProcesses, true)
}

var snapshotFields = map[string]bool{
	"version": true, "run_id": true, "revision": true, "generation": true,
	"op_seq_high_water":      true,
	"recovery_accounted_seq": true,
	"created_at":             true, "started_at": true, "updated_at": true, "approval": true, "run_status": true,
	"run_active_ms": true, "run_active_incomplete": true, "uncertain_budget_ms": true,
	"tasks": true, "sessions": true, "reservations": true, "usage": true,
	"usage_scopes": true, "usage_baselines": true, "turn_evidence": true, "quota_observations": true, "observed_steps": true,
	"gate_history": true, "review_history": true, "result_refs": true,
	"current_operation": true,
	"operations":        true, "approved_tip": true, "stop_reason": true, "pending_publication": true, "recovery_integrity_hold": true, "run_debit_at_start_ms": true,
}

var resultFields = map[string]bool{
	"version": true, "seq": true, "run_id": true, "kind": true, "task_id": true,
	"passed": true, "duration_ms": true, "detail": true, "output_excerpt": true,
	"cleanup": true, "cleanup_detail": true, "task_parent": true, "candidate": true,
	"input_tokens": true, "output_tokens": true, "cached_tokens": true, "reasoning_tokens": true,
	"usage_session": true, "usage_scope": true, "usage_observation_id": true, "usage_counters": true,
	"usage_incomplete": true, "usage_unattributed": true, "usage_fresh": true, "usage_snapshot": true,
	"usage_steps": true, "usage_quota_known": true, "usage_quota_scope": true, "usage_quota_detail": true,
	"incomplete": true, "unattributed": true, "quota_kind": true,
	"phase": true, "model": true,
	"pid": true, "pgid": true, "session_id": true, "attempt": true,
	"git_processes": true, "native": true, "verification_checkout": true,
}

func checkTopFields(data []byte, allowed map[string]bool, what string) error {
	var raw map[string]json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(data))
	if err := dec.Decode(&raw); err != nil {
		return fmt.Errorf("state: %s is malformed", what)
	}
	var extra json.RawMessage
	if err := dec.Decode(&extra); err != nil {
		if err.Error() != "EOF" {
			return fmt.Errorf("state: %s is malformed", what)
		}
	} else {
		return fmt.Errorf("state: %s has trailing JSON content", what)
	}
	for k := range raw {
		if !allowed[k] {
			return fmt.Errorf("state: %s has unknown field %q", what, k)
		}
	}
	return nil
}

func validateSnapshot(s Snapshot) error {
	if s.Version != SnapshotVersion {
		return fmt.Errorf("state: snapshot has incompatible version %d", s.Version)
	}
	if err := ValidateRunID(s.RunID); err != nil {
		return err
	}
	if s.Revision == 0 {
		return fmt.Errorf("state: snapshot revision must be positive")
	}
	if s.Generation == 0 {
		return fmt.Errorf("state: snapshot generation must be positive")
	}
	if s.CurrentOperation != nil && s.CurrentOperation.Seq > s.OpSeqHighWater {
		return fmt.Errorf("state: operation seq exceeds high-water mark")
	}
	if s.RecoveryAccountedSeq > s.OpSeqHighWater {
		return fmt.Errorf("state: recovery_accounted_seq exceeds operation high-water mark")
	}
	if len(s.Operations) > maxGitProcesses {
		return fmt.Errorf("state: outstanding operations exceed %d", maxGitProcesses)
	}
	lastSeq := uint64(0)
	seenOps := map[uint64]bool{}
	if s.CurrentOperation != nil {
		seenOps[s.CurrentOperation.Seq] = true
	}
	seenTasksBySeq := map[string]bool{}
	for i, op := range s.Operations {
		if op == nil {
			return fmt.Errorf("state: operations[%d] is null", i)
		}
		if op.Seq > s.OpSeqHighWater || op.Seq == 0 {
			return fmt.Errorf("state: operation seq exceeds high-water mark")
		}
		if i > 0 && op.Seq <= lastSeq {
			return fmt.Errorf("state: operations must be sorted by sequence")
		}
		lastSeq = op.Seq
		if seenOps[op.Seq] {
			return fmt.Errorf("state: duplicate operation seq %d", op.Seq)
		}
		seenOps[op.Seq] = true
		if err := validateOperation(op); err != nil {
			return err
		}
	}
	for _, op := range s.allOperations() {
		if op != nil && op.TaskID != "" {
			key := fmt.Sprintf("%d:%s", op.Seq, op.TaskID)
			if seenTasksBySeq[key] {
				return fmt.Errorf("state: duplicate operation task")
			}
			seenTasksBySeq[key] = true
		}
	}
	foregroundGitPublish := 0
	for _, op := range s.allOperations() {
		if op != nil && (op.Kind == OpGit || op.Kind == OpPublish) && !(op.State == OpCompleted && op.Cleanup == CleanupConfirmed) {
			foregroundGitPublish++
		}
	}
	if foregroundGitPublish > 1 {
		return fmt.Errorf("state: only one unresolved Git or publish operation may run at a time")
	}
	paidReviewers := 0
	for _, op := range s.allOperations() {
		if op != nil && op.Paid && op.Role == RoleReviewer && !(op.State == OpCompleted && op.Cleanup == CleanupConfirmed) {
			paidReviewers++
		}
	}
	if paidReviewers > 1 {
		return fmt.Errorf("state: only one unresolved paid reviewer operation may be outstanding")
	}
	for _, op := range s.Operations {
		if op != nil && (!op.Paid || op.Role != RoleDeveloper || op.Kind != OpDevelop || !op.ReservedAttempt || op.ReservedLead || op.ReservedCycle) {
			return fmt.Errorf("state: background operation %d must be an ordinary paid developer operation", op.Seq)
		}
	}
	if s.ApprovedTip != "" {
		if err := checkHex(s.ApprovedTip, "approved_tip", true); err != nil {
			return err
		}
	}
	if err := checkText(s.StopReason, "stop_reason", maxCleanupDetail); err != nil {
		return err
	}
	if err := checkTimestamp(s.CreatedAt, "snapshot created_at"); err != nil {
		return err
	}
	if s.StartedAt != "" {
		if err := checkTimestamp(s.StartedAt, "snapshot started_at"); err != nil {
			return err
		}
	}
	if err := checkTimestamp(s.UpdatedAt, "snapshot updated_at"); err != nil {
		return err
	}
	if err := validateApproval(s.Approval); err != nil {
		return err
	}
	if op := s.PendingPublication; op != nil {
		if err := validateOperation(op); err != nil {
			return err
		}
		if op.Kind != OpPublish || op.AttestedAction != "retry" || !s.ReferencesResult(op.Seq) || s.operation(op.Seq) != nil {
			return fmt.Errorf("state: invalid pending publication")
		}
	}
	switch s.RunStatus {
	case RunCreated, RunRunning, RunPaused, RunCompleted, RunCompletedWithBlocked, RunFailed, RunStopped:
	default:
		return fmt.Errorf("state: run status %q is unknown", s.RunStatus)
	}
	if s.RunActiveMs < 0 || s.RunActiveMs > maxTimeoutMs {
		return fmt.Errorf("state: run_active_ms is out of range")
	}
	if s.UncertainBudgetMs < 0 || s.UncertainBudgetMs > maxTimeoutMs || s.RunDebitAtStartMs < 0 || s.RunDebitAtStartMs > s.UncertainBudgetMs {
		return fmt.Errorf("state: uncertain_budget_ms is out of range")
	}
	if len(s.Tasks) > 256 {
		return fmt.Errorf("state: snapshot tasks exceed 256 entries")
	}
	seenTasks := map[string]bool{}
	for i := range s.Tasks {
		t := &s.Tasks[i]
		if !slugRe.MatchString(t.ID) {
			return fmt.Errorf("state: tasks[%d] is not a task ID", i)
		}
		if seenTasks[t.ID] {
			return fmt.Errorf("state: duplicate task %q", t.ID)
		}
		seenTasks[t.ID] = true
		if t.VerificationCheckout != "" && !slugRe.MatchString(t.VerificationCheckout) {
			return fmt.Errorf("state: invalid verification checkout identity")
		}
		switch t.State {
		case TaskPending, TaskImplementing, TaskVerifying, TaskReviewing, TaskCorrecting, TaskApproved, TaskBlocked:
		default:
			return fmt.Errorf("state: task %q has unknown state %q", t.ID, t.State)
		}
		if t.ActiveMs < 0 || t.ActiveMs > maxTimeoutMs {
			return fmt.Errorf("state: task %q active_ms is out of range", t.ID)
		}
		if t.ActivatedAt != "" {
			if err := checkTimestamp(t.ActivatedAt, fmt.Sprintf("task %q activated_at", t.ID)); err != nil {
				return err
			}
		}
		if err := checkText(t.WaitReason, fmt.Sprintf("task %q wait_reason", t.ID), maxSummaryLen); err != nil {
			return err
		}
		if t.UncertainBudgetMs < 0 || t.UncertainBudgetMs > maxTimeoutMs {
			return fmt.Errorf("state: task %q uncertain_budget_ms is out of range", t.ID)
		}
		if len(t.GateOpSeqs) > maxGateOps {
			return fmt.Errorf("state: task %q gate_op_seqs exceed %d", t.ID, maxGateOps)
		}
		seenGateSeqs := map[uint64]bool{}
		for i, seq := range t.GateOpSeqs {
			if seq == 0 || seenGateSeqs[seq] {
				return fmt.Errorf("state: task %q gate_op_seqs[%d] is invalid", t.ID, i)
			}
			seenGateSeqs[seq] = true
		}
		if t.Attempt != "" {
			if err := checkText(t.Attempt, "task attempt", maxSessionID); err != nil {
				return err
			}
		}
		if t.WorktreeGeneration != "" {
			if err := checkText(t.WorktreeGeneration, "worktree generation", 256); err != nil {
				return err
			}
		}
		if t.GateFailure != "" {
			if err := checkText(t.GateFailure, "gate failure", maxSummaryLen); err != nil {
				return err
			}
		}
		if t.ReviewHead != "" {
			if err := checkHex(t.ReviewHead, "review head", true); err != nil {
				return err
			}
		}
		if t.WorkspacePath != "" {
			if err := checkAbsPath(t.WorkspacePath, fmt.Sprintf("task %q workspace_path", t.ID)); err != nil {
				return err
			}
		}
		if err := checkText(t.Summary, fmt.Sprintf("task %q summary", t.ID), maxSummaryLen); err != nil {
			return err
		}
		switch t.Implementer {
		case "", "developer", "lead":
		default:
			return fmt.Errorf("state: task %q has unknown implementer %q", t.ID, t.Implementer)
		}
		if err := checkText(t.BlockReason, fmt.Sprintf("task %q block_reason", t.ID), maxSummaryLen); err != nil {
			return err
		}
		if t.Candidate != "" {
			if err := checkHex(t.Candidate, fmt.Sprintf("task %q candidate", t.ID), true); err != nil {
				return err
			}
		}
		if t.IntegratedCheckpoint != "" {
			if err := checkHex(t.IntegratedCheckpoint, fmt.Sprintf("task %q integrated_checkpoint", t.ID), true); err != nil {
				return err
			}
		}
		if t.RememberedParent != "" {
			if err := checkHex(t.RememberedParent, fmt.Sprintf("task %q remembered_parent", t.ID), true); err != nil {
				return err
			}
		}
		if t.LastOperationSeq > s.OpSeqHighWater {
			return fmt.Errorf("state: task %q last operation exceeds the sequence high-water mark", t.ID)
		}
		if t.TaskParent != "" {
			if err := checkHex(t.TaskParent, fmt.Sprintf("task %q task_parent", t.ID), true); err != nil {
				return err
			}
		}
		if t.WorktreeParent != "" {
			if err := checkHex(t.WorktreeParent, fmt.Sprintf("task %q worktree_parent", t.ID), true); err != nil {
				return err
			}
		}
	}
	if len(s.Sessions) > maxMapEntries {
		return fmt.Errorf("state: snapshot sessions exceed %d entries", maxMapEntries)
	}
	for k, v := range s.Sessions {
		if err := checkText(k, "session key", maxSessionID); err != nil {
			return err
		}
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("state: session key must be nonblank")
		}
		if err := checkText(v, "session value", maxSessionID); err != nil {
			return err
		}
	}
	if s.Reservations.DeveloperInvocations < 0 || s.Reservations.DeveloperInvocations > 1000000 {
		return fmt.Errorf("state: developer_invocations is out of range")
	}
	if s.Reservations.ReviewerInvocations < 0 || s.Reservations.ReviewerInvocations > 1000000 {
		return fmt.Errorf("state: reviewer_invocations is out of range")
	}
	if len(s.Reservations.DeveloperAttempts) > maxMapEntries || len(s.Reservations.ReviewCycles) > maxMapEntries || len(s.Reservations.LeadCorrections) > maxMapEntries {
		return fmt.Errorf("state: reservation maps exceed %d entries", maxMapEntries)
	}
	for k, v := range s.Reservations.DeveloperAttempts {
		if !slugRe.MatchString(k) {
			return fmt.Errorf("state: developer_attempts has invalid task ID")
		}
		if v < 0 || v > 1000000 {
			return fmt.Errorf("state: developer_attempts is out of range")
		}
	}
	for k, v := range s.Reservations.LeadCorrections {
		if !slugRe.MatchString(k) {
			return fmt.Errorf("state: lead_corrections has invalid task ID")
		}
		if v < 0 || v > 1000000 {
			return fmt.Errorf("state: lead_corrections is out of range")
		}
	}
	for k, v := range s.Reservations.ReviewCycles {
		if !slugRe.MatchString(k) {
			return fmt.Errorf("state: review_cycles has invalid task ID")
		}
		if v < 0 || v > 1000000 {
			return fmt.Errorf("state: review_cycles is out of range")
		}
	}
	if len(s.Usage) > maxMapEntries {
		return fmt.Errorf("state: snapshot usage exceeds %d entries", maxMapEntries)
	}
	for k, u := range s.Usage {
		if err := checkText(k, "usage key", 64); err != nil {
			return err
		}
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("state: usage key must be nonblank")
		}
		if err := validateRoleUsage(u); err != nil {
			return fmt.Errorf("state: usage for %q is invalid: %v", k, err)
		}
		// Legacy per-role keys remain readable; new code also accepts the
		// known paid roles explicitly.
	}
	if err := validateUsageScopes(s.UsageScopes); err != nil {
		return err
	}
	if err := validateUsageBaselines(s.UsageBaselines); err != nil {
		return err
	}
	if err := validateTurnEvidence(s.TurnEvidence); err != nil {
		return err
	}
	if err := validateQuotaObservations(s.QuotaObservations); err != nil {
		return err
	}
	if err := validateObservedSteps(s.ObservedSteps); err != nil {
		return err
	}
	if len(s.ResultRefs) > maxRefs {
		return fmt.Errorf("state: result_refs exceed %d entries", maxRefs)
	}
	refSet := map[uint64]bool{}
	for i, r := range s.ResultRefs {
		if r == 0 {
			return fmt.Errorf("state: result_refs[%d] must be positive", i)
		}
		if refSet[r] {
			return fmt.Errorf("state: duplicate result_ref %d", r)
		}
		refSet[r] = true
	}
	if len(s.GateHistory) > maxHistory {
		return fmt.Errorf("state: gate_history exceeds %d entries", maxHistory)
	}
	for i := range s.GateHistory {
		g := &s.GateHistory[i]
		if g.OpSeq == 0 {
			return fmt.Errorf("state: gate_history[%d] op_seq must be positive", i)
		}
		if !slugRe.MatchString(g.TaskID) {
			return fmt.Errorf("state: gate_history[%d] task_id is not a task ID", i)
		}
		if !slugRe.MatchString(g.GateName) {
			return fmt.Errorf("state: gate_history[%d] gate_name is not a name", i)
		}
		if g.ResultSeq == 0 || !refSet[g.ResultSeq] {
			return fmt.Errorf("state: gate_history[%d] result is not referenced", i)
		}
	}
	if len(s.ReviewHistory) > maxHistory {
		return fmt.Errorf("state: review_history exceeds %d entries", maxHistory)
	}
	for i := range s.ReviewHistory {
		v := &s.ReviewHistory[i]
		if v.OpSeq == 0 {
			return fmt.Errorf("state: review_history[%d] op_seq must be positive", i)
		}
		if !slugRe.MatchString(v.TaskID) {
			return fmt.Errorf("state: review_history[%d] task_id is not a task ID", i)
		}
		switch v.Verdict {
		case VerdictApproved, VerdictChangesRequested, VerdictBlocked:
		default:
			return fmt.Errorf("state: review_history[%d] verdict %q is unknown", i, v.Verdict)
		}
		if v.Candidate != "" {
			if err := checkHex(v.Candidate, fmt.Sprintf("review_history[%d] candidate", i), true); err != nil {
				return err
			}
		}
		if v.ResultSeq == 0 || !refSet[v.ResultSeq] {
			return fmt.Errorf("state: review_history[%d] result is not referenced", i)
		}
		if v.CheckoutCheckSeq != 0 && (v.CheckoutCheckSeq <= v.ResultSeq || !refSet[v.CheckoutCheckSeq]) {
			return fmt.Errorf("state: review_history[%d] has an invalid checkout result reference", i)
		}
	}
	for _, op := range s.allOperations() {
		if op != nil {
			if err := validateOperation(op); err != nil {
				return err
			}
			if op.State == OpCompleted && !refSet[op.Seq] {
				return fmt.Errorf("state: completed operation %d requires its result artifact", op.Seq)
			}
		}
	}
	return nil
}

func parseSnapshot(data []byte) (Snapshot, error) {
	var s Snapshot
	if len(data) > maxSnapshotBytes {
		return s, fmt.Errorf("state: snapshot exceeds size bound")
	}
	if !utf8.Valid(data) {
		return s, fmt.Errorf("state: snapshot is not valid UTF-8")
	}
	if err := checkTopFields(data, snapshotFields, "snapshot"); err != nil {
		return s, err
	}
	if err := json.Unmarshal(data, &s); err != nil {
		return s, fmt.Errorf("state: snapshot is malformed")
	}
	// Canonicalize turn ordering before validation so out-of-order durable
	// writes from concurrent tasks remain readable; Save writes sorted.
	slices.SortFunc(s.TurnEvidence, func(a, b TurnRecord) int {
		switch {
		case a.Seq < b.Seq:
			return -1
		case a.Seq > b.Seq:
			return 1
		default:
			return 0
		}
	})
	if err := validateSnapshot(s); err != nil {
		return s, err
	}
	// Older concurrent snapshots could list references in completion order.
	slices.Sort(s.ResultRefs)
	return s, nil
}

func parseResult(data []byte) (Result, error) {
	var r Result
	if len(data) > maxSnapshotBytes {
		return r, fmt.Errorf("state: result exceeds size bound")
	}
	if err := checkTopFields(data, resultFields, "result"); err != nil {
		return r, err
	}
	if err := json.Unmarshal(data, &r); err != nil {
		return r, fmt.Errorf("state: result is malformed")
	}
	if err := validateResult(r); err != nil {
		return r, err
	}
	return r, nil
}
