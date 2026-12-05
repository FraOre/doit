package state

import (
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Usage ledger and baseline cursors.
//
// The ledger is state-owned and provider-neutral: adapters report token
// counters through UsageCounters without importing adapter packages, and the
// controller (or a later wiring task) records them here before saving. All
// mutations happen through Record functions on a Snapshot that the single
// snapshot writer persists atomically with Save; reservations are untouched
// by usage accounting.
//
// Two observation styles are supported:
//
//   - Cumulative session counters (Codex): the adapter reports the current
//     cumulative totals for a session and the ledger derives the delta
//     against the durable baseline cursor for that session. Callers state
//     explicitly whether the session is fresh or a resume; a resume without
//     a comparable cursor records unknown while still establishing the
//     baseline. Repeating the same cumulative observation is idempotent,
//     regressing counters keep the high-water baseline and preserve honest
//     partial coverage, and an interrupted baseline taints the next delta as
//     incomplete for one hop.
//   - Step deltas (OpenCode): the adapter reports per-step deltas with a
//     session and step identity. Repeating the same session step is
//     idempotent across operations.
//
// Chargeable tokens (input/output) gate token budgets. Supplemental tokens
// (cached/reasoning) are tracked separately in SupplementalIncomplete and
// never gate budgets. Missing chargeable counters, regressing chargeable
// counters and explicit incomplete/interrupted flags all preserve Incomplete
// coverage rather than inventing exact billing. Quota observations are bounded and gate the next
// paid turn after observation, including delayed signals. Per-invocation
// turn evidence retains operation identity, role, phase, usage, coverage
// and timing for later strategy comparison with bounded durable state.

const (
	// MaxResultUsageSteps bounds step observations retained in one immutable
	// result artifact. Callers must mark usage incomplete when trimming beyond it.
	MaxResultUsageSteps  = 2048
	maxUsageScopes       = 1024
	maxUsageCursors      = 1024
	maxTurnRecords       = 4096
	maxQuotaObservations = 64
	maxObservedSteps     = 8192
	maxQuotaDetail       = 1024
	maxPhaseLen          = 128
	maxModelLen          = 256
	maxStepIDLen         = 128
	maxQuotaKindLen      = 64
)

// UsageCounters holds provider-neutral token counters. Nil means the
// measurement was missing and is recorded explicitly as unknown.
type UsageCounters struct {
	Input     *int64 `json:"input,omitempty"`
	Output    *int64 `json:"output,omitempty"`
	Cached    *int64 `json:"cached,omitempty"`
	Reasoning *int64 `json:"reasoning,omitempty"`
}

// UsageStep is a normalized per-step usage observation retained in a durable
// operation result for idempotent recovery.
type UsageStep struct {
	Session  string        `json:"session"`
	Part     string        `json:"part"`
	Counters UsageCounters `json:"counters"`
}

// UsageCursor is the durable baseline for one cumulative session. It stores
// the last observed cumulative counters so later observations can derive an
// idempotent delta. Incomplete/Unattributed record chargeable (input/output)
// gaps in the observation establishing the cursor; the next delta derived
// from such a baseline stays incomplete for exactly one hop to preserve
// honest partial coverage without tainting later turns forever.
// SupplementalIncomplete records supplemental (cached/reasoning) gaps
// separately and never gates token budgets.
type UsageCursor struct {
	Session                string `json:"session"`
	Role                   string `json:"role"`
	Scope                  string `json:"scope,omitempty"`
	Input                  *int64 `json:"input,omitempty"`
	Output                 *int64 `json:"output,omitempty"`
	Cached                 *int64 `json:"cached,omitempty"`
	Reasoning              *int64 `json:"reasoning,omitempty"`
	Incomplete             bool   `json:"incomplete,omitempty"`
	Unattributed           bool   `json:"unattributed,omitempty"`
	SupplementalIncomplete bool   `json:"supplemental_incomplete,omitempty"`
	ThreadSessionID        string `json:"thread_session_id,omitempty"`
	CursorVerified         bool   `json:"cursor_verified,omitempty"`
	InterruptionTask       string `json:"interruption_task,omitempty"`
	InterruptionKind       string `json:"interruption_kind,omitempty"`
	InterruptionReason     string `json:"interruption_reason,omitempty"`
	UpdatedSeq             uint64 `json:"updated_seq"`
}

// TurnRecord is bounded per-invocation evidence for later strategy
// comparison. It retains the operation identity, role, phase, delta usage,
// coverage and timing. Tokens are deltas attributable to the invocation;
// nil means unknown for that counter. Incomplete/Unattributed record
// chargeable (input/output) gaps; SupplementalIncomplete preserves
// supplemental (cached/reasoning) gaps without gating token budgets.
type TurnRecord struct {
	Seq                    uint64 `json:"seq"`
	OpID                   string `json:"op_id"`
	Role                   string `json:"role"`
	Scope                  string `json:"scope,omitempty"`
	Phase                  string `json:"phase"`
	Model                  string `json:"model,omitempty"`
	Input                  *int64 `json:"input,omitempty"`
	Output                 *int64 `json:"output,omitempty"`
	Cached                 *int64 `json:"cached,omitempty"`
	Reasoning              *int64 `json:"reasoning,omitempty"`
	Incomplete             bool   `json:"incomplete,omitempty"`
	Unattributed           bool   `json:"unattributed,omitempty"`
	SupplementalIncomplete bool   `json:"supplemental_incomplete,omitempty"`
	DurationMs             int64  `json:"duration_ms"`
	InterruptionTask       string `json:"interruption_task,omitempty"`
	InterruptionKind       string `json:"interruption_kind,omitempty"`
	InterruptionReason     string `json:"interruption_reason,omitempty"`
}

// QuotaObservation is a bounded provider quota signal. Delayed signals are
// supported: they may be recorded after the turns they govern and still gate
// the next paid turn.
type QuotaObservation struct {
	Seq    uint64 `json:"seq"`
	Role   string `json:"role"`
	Scope  string `json:"scope,omitempty"`
	Kind   string `json:"kind"`
	Detail string `json:"detail,omitempty"`
	At     string `json:"at"`
}

// FormatOpID renders the operation identifier retained in turn evidence.
func FormatOpID(seq uint64) string {
	return fmt.Sprintf("op-%06d", seq)
}

// ScopeKey encodes a per-scope ledger key as "role:scope".
func ScopeKey(role, scope string) string {
	return role + ":" + scope
}

// ParseScopeKey splits a per-scope ledger key.
func ParseScopeKey(key string) (role, scope string, ok bool) {
	parts := strings.SplitN(key, ":", 2)
	if len(parts) != 2 {
		return "", "", false
	}
	return parts[0], parts[1], true
}

func validateUsageRole(role string) error {
	switch role {
	case RoleDeveloper, RoleReviewer:
		return nil
	default:
		return fmt.Errorf("state: usage role %q is unknown", role)
	}
}

func validateUsageScope(scope string) error {
	if !slugRe.MatchString(scope) {
		return fmt.Errorf("state: usage scope %q is not a task ID", scope)
	}
	return nil
}

func validateUsagePhase(phase string) error {
	if strings.TrimSpace(phase) == "" {
		return fmt.Errorf("state: usage phase must be nonblank")
	}
	return checkText(phase, "usage phase", maxPhaseLen)
}

func validateUsageSession(session string) error {
	if strings.TrimSpace(session) == "" {
		return fmt.Errorf("state: usage session must be nonblank")
	}
	return checkText(session, "usage session", maxSessionID)
}

func validateUsageModel(model string) error {
	return checkText(model, "usage model", maxModelLen)
}

func validateUsageStepID(stepID string) error {
	if strings.TrimSpace(stepID) == "" {
		return fmt.Errorf("state: usage step must be nonblank")
	}
	if strings.Contains(stepID, ":") || strings.Contains(stepID, "\x00") {
		return fmt.Errorf("state: usage step must not contain ':' or NUL")
	}
	if !utf8.ValidString(stepID) {
		return fmt.Errorf("state: usage step is not valid UTF-8")
	}
	if len(stepID) > maxStepIDLen {
		return fmt.Errorf("state: usage step exceeds %d bytes", maxStepIDLen)
	}
	return nil
}

func validateCounterPtr(v *int64, field string) error {
	if v != nil && *v < 0 {
		return fmt.Errorf("state: %s must not be negative", field)
	}
	return nil
}

func validateUsageCounters(c UsageCounters) error {
	if err := validateCounterPtr(c.Input, "usage input"); err != nil {
		return err
	}
	if err := validateCounterPtr(c.Output, "usage output"); err != nil {
		return err
	}
	if err := validateCounterPtr(c.Cached, "usage cached"); err != nil {
		return err
	}
	if err := validateCounterPtr(c.Reasoning, "usage reasoning"); err != nil {
		return err
	}
	return nil
}

func validateResultUsage(r Result) error {
	if r.UsageSession != "" {
		if err := validateUsageSession(r.UsageSession); err != nil {
			return err
		}
	}
	if r.UsageScope != "" {
		if err := validateUsageScope(r.UsageScope); err != nil {
			return err
		}
		if r.UsageSession == "" {
			return fmt.Errorf("state: usage scope requires a usage session")
		}
	}
	if r.UsageObservationID != "" {
		if err := validateUsageStepID(r.UsageObservationID); err != nil {
			return err
		}
		if r.UsageSession == "" {
			return fmt.Errorf("state: usage observation ID requires a usage session")
		}
	}
	if err := validateUsageCounters(r.UsageCounters); err != nil {
		return err
	}
	if r.UsageFresh && r.UsageSession == "" {
		return fmt.Errorf("state: fresh usage requires a usage session")
	}
	if r.UsageUnattributed && !r.UsageIncomplete {
		return fmt.Errorf("state: unattributed usage must be incomplete")
	}
	if r.UsageSnapshot != nil {
		if err := validateUsageCursor(*r.UsageSnapshot); err != nil {
			return err
		}
		if r.UsageSession == "" || r.UsageSnapshot.Session != r.UsageSession {
			return fmt.Errorf("state: usage snapshot session does not match usage session")
		}
		if r.UsageScope != "" && r.UsageSnapshot.Scope != r.UsageScope {
			return fmt.Errorf("state: usage snapshot scope does not match usage scope")
		}
		if r.UsageSnapshot.UpdatedSeq != r.Seq {
			return fmt.Errorf("state: usage snapshot sequence does not match result")
		}
	}
	if len(r.UsageSteps) > MaxResultUsageSteps {
		return fmt.Errorf("state: result usage steps exceed %d entries", MaxResultUsageSteps)
	}
	seen := map[string]bool{}
	for _, step := range r.UsageSteps {
		if err := validateUsageSession(step.Session); err != nil {
			return err
		}
		if err := validateUsageStepID(step.Part); err != nil {
			return err
		}
		if err := validateUsageCounters(step.Counters); err != nil {
			return err
		}
		key := step.Session + ":" + step.Part
		if seen[key] {
			return fmt.Errorf("state: duplicate result usage step %q", key)
		}
		seen[key] = true
	}
	if r.UsageQuotaKnown {
		if r.QuotaKind == "" {
			return fmt.Errorf("state: known usage quota requires a quota kind")
		}
		if r.UsageQuotaScope != "" {
			if err := validateUsageScope(r.UsageQuotaScope); err != nil {
				return err
			}
		}
		if err := checkText(r.UsageQuotaDetail, "usage quota detail", maxQuotaDetail); err != nil {
			return err
		}
	} else if r.UsageQuotaScope != "" || r.UsageQuotaDetail != "" {
		return fmt.Errorf("state: usage quota details require a known quota observation")
	}
	return nil
}

func validateUsageCursor(c UsageCursor) error {
	if err := validateUsageSession(c.Session); err != nil {
		return err
	}
	if err := validateUsageRole(c.Role); err != nil {
		return err
	}
	if c.Scope != "" {
		if err := validateUsageScope(c.Scope); err != nil {
			return err
		}
	}
	if err := validateUsageCounters(UsageCounters{Input: c.Input, Output: c.Output, Cached: c.Cached, Reasoning: c.Reasoning}); err != nil {
		return err
	}
	if c.UpdatedSeq == 0 {
		return fmt.Errorf("state: usage baseline sequence must be positive")
	}
	if c.ThreadSessionID != "" {
		if err := validateUsageSession(c.ThreadSessionID); err != nil {
			return err
		}
	}
	if err := validateInterruptionFields(c.InterruptionTask, c.InterruptionKind, c.InterruptionReason); err != nil {
		return err
	}
	return nil
}

func validateTurnRecord(r TurnRecord) error {
	if r.Seq == 0 {
		return fmt.Errorf("state: turn evidence seq must be positive")
	}
	if r.OpID != FormatOpID(r.Seq) {
		return fmt.Errorf("state: turn evidence operation identity mismatch")
	}
	if err := validateUsageRole(r.Role); err != nil {
		return err
	}
	if r.Scope != "" {
		if err := validateUsageScope(r.Scope); err != nil {
			return err
		}
	}
	if err := validateUsagePhase(r.Phase); err != nil {
		return err
	}
	if err := validateUsageModel(r.Model); err != nil {
		return err
	}
	if err := validateUsageCounters(UsageCounters{Input: r.Input, Output: r.Output, Cached: r.Cached, Reasoning: r.Reasoning}); err != nil {
		return err
	}
	if r.DurationMs < 0 || r.DurationMs > maxTimeoutMs {
		return fmt.Errorf("state: turn evidence duration is out of range")
	}
	if err := validateInterruptionFields(r.InterruptionTask, r.InterruptionKind, r.InterruptionReason); err != nil {
		return err
	}
	return nil
}

func validateInterruptionFields(task, kind, reason string) error {
	if task != "" {
		if err := validateUsageScope(task); err != nil {
			return err
		}
	}
	for name, value := range map[string]string{"interruption kind": kind, "interruption reason": reason} {
		if err := checkText(value, name, maxResultDetail); err != nil {
			return err
		}
	}
	return nil
}

// SetUsageCursorMetadata persists exact native session identity and
// verification status alongside an existing cumulative cursor.
func SetUsageCursorMetadata(snap *Snapshot, session, threadSessionID string, verified bool) error {
	if snap == nil {
		return fmt.Errorf("state: snapshot is required")
	}
	if err := validateUsageSession(session); err != nil {
		return err
	}
	if err := validateUsageSession(threadSessionID); err != nil {
		return err
	}
	cursor, ok := snap.UsageBaselines[session]
	if !ok {
		return fmt.Errorf("state: usage cursor %q does not exist", session)
	}
	cursor.ThreadSessionID, cursor.CursorVerified = threadSessionID, verified
	snap.UsageBaselines[session] = cursor
	return nil
}

// SetUsageInterruption associates an incomplete turn with its interruption
// source and retains that attribution on the session cursor while its
// counters remain below their prior high-water baseline.
func SetUsageInterruption(snap *Snapshot, seq uint64, session, task, kind, reason string) error {
	if snap == nil {
		return fmt.Errorf("state: snapshot is required")
	}
	if err := validateUsageSession(session); err != nil {
		return err
	}
	if err := validateInterruptionFields(task, kind, reason); err != nil {
		return err
	}
	turn := findTurn(snap, seq)
	if turn == nil {
		return fmt.Errorf("state: turn evidence %d does not exist", seq)
	}
	if !turn.Incomplete {
		return fmt.Errorf("state: interruption attribution requires incomplete usage")
	}
	cursor, ok := snap.UsageBaselines[session]
	if !ok {
		return fmt.Errorf("state: usage cursor %q does not exist", session)
	}
	turn.Unattributed = true
	turn.InterruptionTask, turn.InterruptionKind, turn.InterruptionReason = task, kind, reason
	cursor.Unattributed = true
	cursor.InterruptionTask, cursor.InterruptionKind, cursor.InterruptionReason = task, kind, reason
	snap.UsageBaselines[session] = cursor
	return nil
}

func validateQuotaObservation(q QuotaObservation) error {
	if err := validateUsageRole(q.Role); err != nil {
		return err
	}
	if q.Scope != "" {
		if err := validateUsageScope(q.Scope); err != nil {
			return err
		}
	}
	if strings.TrimSpace(q.Kind) == "" {
		return fmt.Errorf("state: quota kind must be nonblank")
	}
	if err := checkText(q.Kind, "quota kind", maxQuotaKindLen); err != nil {
		return err
	}
	if err := checkText(q.Detail, "quota detail", maxQuotaDetail); err != nil {
		return err
	}
	if err := checkTimestamp(q.At, "quota at"); err != nil {
		return err
	}
	return nil
}

func validateUsageScopes(m map[string]RoleUsage) error {
	if len(m) > maxUsageScopes {
		return fmt.Errorf("state: usage scopes exceed %d entries", maxUsageScopes)
	}
	for k, u := range m {
		role, scope, ok := ParseScopeKey(k)
		if !ok {
			return fmt.Errorf("state: usage scope key %q is invalid", k)
		}
		if err := validateUsageRole(role); err != nil {
			return err
		}
		if err := validateUsageScope(scope); err != nil {
			return err
		}
		if err := validateRoleUsage(u); err != nil {
			return err
		}
	}
	return nil
}

func validateRoleUsage(u RoleUsage) error {
	if u.Invocations < 0 || u.Unknown < 0 {
		return fmt.Errorf("state: usage invocation counts must not be negative")
	}
	if u.InputTokens < 0 || u.OutputTokens < 0 || u.CachedTokens < 0 || u.ReasoningTokens < 0 {
		return fmt.Errorf("state: usage tokens must not be negative")
	}
	return nil
}

func validateUsageBaselines(m map[string]UsageCursor) error {
	if len(m) > maxUsageCursors {
		return fmt.Errorf("state: usage baselines exceed %d entries", maxUsageCursors)
	}
	for k, c := range m {
		if err := checkText(k, "usage baseline key", maxSessionID); err != nil {
			return err
		}
		if strings.TrimSpace(k) == "" {
			return fmt.Errorf("state: usage baseline key must be nonblank")
		}
		if c.Session != k {
			return fmt.Errorf("state: usage baseline session must match its key")
		}
		if err := validateUsageCursor(c); err != nil {
			return err
		}
	}
	return nil
}

func validateTurnEvidence(turns []TurnRecord) error {
	if len(turns) > maxTurnRecords {
		return fmt.Errorf("state: turn evidence exceeds %d entries", maxTurnRecords)
	}
	seen := map[uint64]bool{}
	last := uint64(0)
	for i := range turns {
		if err := validateTurnRecord(turns[i]); err != nil {
			return err
		}
		if seen[turns[i].Seq] {
			return fmt.Errorf("state: duplicate turn evidence seq %d", turns[i].Seq)
		}
		seen[turns[i].Seq] = true
		if i > 0 && turns[i].Seq <= last {
			return fmt.Errorf("state: turn evidence must be sorted by sequence")
		}
		last = turns[i].Seq
	}
	return nil
}

func validateQuotaObservations(qs []QuotaObservation) error {
	if len(qs) > maxQuotaObservations {
		return fmt.Errorf("state: quota observations exceed %d entries", maxQuotaObservations)
	}
	for i := range qs {
		if err := validateQuotaObservation(qs[i]); err != nil {
			return err
		}
	}
	return nil
}

func validateObservedSteps(m map[string]bool) error {
	if len(m) > maxObservedSteps {
		return fmt.Errorf("state: observed steps exceed %d entries", maxObservedSteps)
	}
	for k := range m {
		if err := checkText(k, "observed step key", maxSessionID+1+maxStepIDLen); err != nil {
			return err
		}
		// Keys are "session:stepID" produced by RecordStep. Legacy
		// snapshots used "seq:stepID"; both remain readable. The step
		// part never contains a colon, so split on the last colon and
		// validate the step part strictly while accepting any nonblank
		// session prefix (numeric legacy seqs included).
		sep := strings.LastIndex(k, ":")
		if sep <= 0 || sep == len(k)-1 {
			return fmt.Errorf("state: observed step key %q is invalid", k)
		}
		if strings.Contains(k[sep+1:], "\x00") || !utf8.ValidString(k) {
			return fmt.Errorf("state: observed step key %q is invalid", k)
		}
		if err := validateUsageStepID(k[sep+1:]); err != nil {
			return fmt.Errorf("state: observed step key %q is invalid", k)
		}
		sessionPart := k[:sep]
		if strings.TrimSpace(sessionPart) == "" {
			return fmt.Errorf("state: observed step key %q is invalid", k)
		}
		if err := checkText(sessionPart, "observed step session", maxSessionID); err != nil {
			return fmt.Errorf("state: observed step key %q is invalid", k)
		}
	}
	return nil
}

// saturatingAdd adds an optional observation to a total without overflow and
// without double-counting missing measurements. Nil or negative observations
// contribute nothing; totals saturate at MaxInt64.
func saturatingAdd(total int64, observation *int64) int64 {
	if observation == nil || *observation < 0 {
		return total
	}
	if *observation > math.MaxInt64-total {
		return math.MaxInt64
	}
	return total + *observation
}

func countersEqual(a, b UsageCounters) bool {
	return int64PtrEqual(a.Input, b.Input) && int64PtrEqual(a.Output, b.Output) &&
		int64PtrEqual(a.Cached, b.Cached) && int64PtrEqual(a.Reasoning, b.Reasoning)
}

func int64PtrEqual(a, b *int64) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

func cloneCounters(c UsageCounters) UsageCounters {
	out := UsageCounters{}
	if c.Input != nil {
		v := *c.Input
		out.Input = &v
	}
	if c.Output != nil {
		v := *c.Output
		out.Output = &v
	}
	if c.Cached != nil {
		v := *c.Cached
		out.Cached = &v
	}
	if c.Reasoning != nil {
		v := *c.Reasoning
		out.Reasoning = &v
	}
	return out
}

func ensureUsageMaps(snap *Snapshot) {
	if snap.Usage == nil {
		snap.Usage = map[string]RoleUsage{}
	}
	if snap.UsageScopes == nil {
		snap.UsageScopes = map[string]RoleUsage{}
	}
	if snap.UsageBaselines == nil {
		snap.UsageBaselines = map[string]UsageCursor{}
	}
	if snap.ObservedSteps == nil {
		snap.ObservedSteps = map[string]bool{}
	}
}

func findTurn(snap *Snapshot, seq uint64) *TurnRecord {
	for i := range snap.TurnEvidence {
		if snap.TurnEvidence[i].Seq == seq {
			return &snap.TurnEvidence[i]
		}
	}
	return nil
}

func sortTurnEvidence(snap *Snapshot) {
	slices.SortFunc(snap.TurnEvidence, func(a, b TurnRecord) int {
		switch {
		case a.Seq < b.Seq:
			return -1
		case a.Seq > b.Seq:
			return 1
		default:
			return 0
		}
	})
}

// addDelta applies one invocation delta to per-role and per-scope totals.
// Supplemental counters are tracked separately and never added to chargeable
// totals. Nil chargeable deltas contribute nothing but preserve chargeable
// Incomplete coverage; supplemental gaps set SupplementalIncomplete without
// gating token budgets.
func addDelta(snap *Snapshot, role, scope string, delta UsageCounters, newInvocation bool, deltaIncomplete, deltaUnattributed, deltaSupplementalIncomplete bool) error {
	// Per-role totals.
	u := snap.Usage[role]
	if newInvocation {
		u.Invocations++
		if delta.Input == nil || delta.Output == nil {
			u.Unknown++
		}
	}
	u.Incomplete = u.Incomplete || deltaIncomplete || deltaUnattributed
	u.SupplementalIncomplete = u.SupplementalIncomplete || deltaSupplementalIncomplete
	u.InputTokens = saturatingAdd(u.InputTokens, delta.Input)
	u.OutputTokens = saturatingAdd(u.OutputTokens, delta.Output)
	u.CachedTokens = saturatingAdd(u.CachedTokens, delta.Cached)
	u.ReasoningTokens = saturatingAdd(u.ReasoningTokens, delta.Reasoning)
	if err := validateRoleUsage(u); err != nil {
		return err
	}
	snap.Usage[role] = u
	// Per-scope breakdown when a task scope is present.
	if scope != "" {
		key := ScopeKey(role, scope)
		su := snap.UsageScopes[key]
		if newInvocation {
			su.Invocations++
			if delta.Input == nil || delta.Output == nil {
				su.Unknown++
			}
		}
		su.Incomplete = su.Incomplete || deltaIncomplete || deltaUnattributed
		su.SupplementalIncomplete = su.SupplementalIncomplete || deltaSupplementalIncomplete
		su.InputTokens = saturatingAdd(su.InputTokens, delta.Input)
		su.OutputTokens = saturatingAdd(su.OutputTokens, delta.Output)
		su.CachedTokens = saturatingAdd(su.CachedTokens, delta.Cached)
		su.ReasoningTokens = saturatingAdd(su.ReasoningTokens, delta.Reasoning)
		if err := validateRoleUsage(su); err != nil {
			return err
		}
		snap.UsageScopes[key] = su
	}
	return nil
}

// deltaFromCumulative derives the attributable delta between observed
// cumulative counters and the durable baseline. Nil deltas mean unknown for
// that counter. Regressing counters keep the high-water baseline and report
// unknown with incomplete coverage rather than a negative delta. Chargeable
// (input/output) gaps set newIncomplete/newUnattributed and gate budgets;
// supplemental (cached/reasoning) gaps set newSupplementalIncomplete and are
// preserved in evidence without gating budgets.
func deltaFromCumulative(observed, baseline UsageCounters, hasBaseline bool, baselineIncomplete, baselineUnattributed, baselineSupplementalIncomplete bool, observedIncomplete, observedUnattributed bool) (delta UsageCounters, newIncomplete, newUnattributed, newSupplementalIncomplete bool) {
	newUnattributed = observedUnattributed || (hasBaseline && baselineUnattributed)
	// Fresh turns have no baseline: deltas equal observations.
	if !hasBaseline {
		delta = cloneCounters(observed)
		newIncomplete = observedIncomplete || observedUnattributed || delta.Input == nil || delta.Output == nil
		// A fresh observation establishes what supplemental exists; a missing
		// supplemental counter on a first observation is not a gap.
		newSupplementalIncomplete = false
		return delta, newIncomplete, newUnattributed, newSupplementalIncomplete
	}
	// Resumed turns require present counters on both sides; missing or
	// regressing chargeable counters yield unknown with honest partial
	// coverage. Baseline taint spans exactly one hop: the next delta after
	// a tainted baseline stays partial, but later turns recover.
	newIncomplete = observedIncomplete || observedUnattributed || baselineIncomplete || baselineUnattributed
	diff := func(o, b *int64) *int64 {
		if o == nil || b == nil {
			return nil
		}
		if *o < *b {
			return nil
		}
		v := *o - *b
		return &v
	}
	delta.Input = diff(observed.Input, baseline.Input)
	delta.Output = diff(observed.Output, baseline.Output)
	delta.Cached = diff(observed.Cached, baseline.Cached)
	delta.Reasoning = diff(observed.Reasoning, baseline.Reasoning)
	if delta.Input == nil || delta.Output == nil {
		newIncomplete = true
	}
	// Any regressing chargeable counter (observed present, baseline present,
	// observed below baseline) is contradictory and keeps chargeable coverage
	// partial even when the other chargeable counter is complete.
	if (observed.Input != nil && baseline.Input != nil && *observed.Input < *baseline.Input) ||
		(observed.Output != nil && baseline.Output != nil && *observed.Output < *baseline.Output) {
		newIncomplete = true
	}
	// Supplemental gaps never gate budgets. A resumed delta whose
	// supplemental part is unknown while either side expected supplemental
	// data, a regressing supplemental counter, or a tainted supplemental
	// baseline all preserve supplemental partial coverage in evidence.
	supplementalExpected := observed.Cached != nil || observed.Reasoning != nil || baseline.Cached != nil || baseline.Reasoning != nil
	if delta.Cached == nil || delta.Reasoning == nil {
		if supplementalExpected {
			newSupplementalIncomplete = true
		}
	}
	if (observed.Cached != nil && baseline.Cached != nil && *observed.Cached < *baseline.Cached) ||
		(observed.Reasoning != nil && baseline.Reasoning != nil && *observed.Reasoning < *baseline.Reasoning) {
		newSupplementalIncomplete = true
	}
	if baselineSupplementalIncomplete {
		newSupplementalIncomplete = true
	}
	return delta, newIncomplete, newUnattributed, newSupplementalIncomplete
}

// RecordCumulative records one cumulative session observation (Codex style).
// Callers state explicitly whether the session is fresh (no prior history
// outside the ledger) or a resume that may carry unattributed prior history.
// A fresh session with no comparable cursor charges its observation; a resume
// without a comparable cursor (legacy resume or incompatible role/scope)
// records unknown with unattributed coverage while still establishing the
// baseline for subsequent turns. The session baseline advances only forward
// to the high-water observed counters; regressing observations keep the old
// baseline and report unknown with incomplete coverage. A tainted baseline
// makes the next delta partial for exactly one hop, preserving attribution
// gaps without tainting later turns forever. Repeating the same seq is
// idempotent and never double-counts.
func RecordCumulative(snap *Snapshot, seq uint64, role, scope, phase, session, model string, durationMs int64, observed UsageCounters, observedIncomplete, observedUnattributed, fresh bool) error {
	if snap == nil {
		return fmt.Errorf("state: snapshot is required")
	}
	if seq == 0 {
		return fmt.Errorf("state: usage seq must be positive")
	}
	if err := validateUsageRole(role); err != nil {
		return err
	}
	if scope != "" {
		if err := validateUsageScope(scope); err != nil {
			return err
		}
	}
	if err := validateUsagePhase(phase); err != nil {
		return err
	}
	if err := validateUsageSession(session); err != nil {
		return err
	}
	if err := validateUsageModel(model); err != nil {
		return err
	}
	if durationMs < 0 || durationMs > maxTimeoutMs {
		return fmt.Errorf("state: usage duration is out of range")
	}
	if err := validateUsageCounters(observed); err != nil {
		return err
	}
	ensureUsageMaps(snap)
	// Idempotent repeat: the same operation already has turn evidence and
	// the baseline already reflects these exact counters.
	if existing := findTurn(snap, seq); existing != nil {
		if existing.Role != role || existing.Scope != scope || existing.Phase != phase {
			return fmt.Errorf("state: turn evidence %d binding must not change", seq)
		}
		if cur, ok := snap.UsageBaselines[session]; ok && cur.UpdatedSeq == seq &&
			int64PtrEqual(cur.Input, observed.Input) && int64PtrEqual(cur.Output, observed.Output) &&
			int64PtrEqual(cur.Cached, observed.Cached) && int64PtrEqual(cur.Reasoning, observed.Reasoning) {
			return nil
		}
		// Same seq already accounted: never double-count.
		return nil
	}
	if len(snap.TurnEvidence) >= maxTurnRecords {
		return fmt.Errorf("state: turn evidence exceeds %d entries", maxTurnRecords)
	}
	cursor, hasBaseline := snap.UsageBaselines[session]
	comparable := hasBaseline && cursor.Role == role && cursor.Scope == scope
	scopeTransition := hasBaseline && cursor.Role == role && cursor.Scope != scope
	var baselineCounters UsageCounters
	var baselineIncomplete, baselineUnattributed, baselineSupplementalIncomplete bool
	if comparable {
		baselineCounters = UsageCounters{Input: cursor.Input, Output: cursor.Output, Cached: cursor.Cached, Reasoning: cursor.Reasoning}
		baselineIncomplete, baselineUnattributed = cursor.Incomplete, cursor.Unattributed
		baselineSupplementalIncomplete = cursor.SupplementalIncomplete
	}
	var delta UsageCounters
	var newIncomplete, newUnattributed, newSupplementalIncomplete bool
	isNewCursor := !hasBaseline
	if !comparable {
		// No comparable cursor: a fresh session with no prior baseline
		// charges its observation, while any resume without a comparable
		// cursor (legacy resume or incompatible role/scope reuse) records
		// unknown with unattributed coverage and still establishes the
		// baseline for subsequent turns. Foreign counters are never
		// borrowed: an existing but incompatible baseline can never be
		// charged, even when the caller claims fresh.
		if isNewCursor && fresh {
			delta = cloneCounters(observed)
			newIncomplete = observedIncomplete || observedUnattributed || delta.Input == nil || delta.Output == nil
			newUnattributed = observedUnattributed
			newSupplementalIncomplete = false
		} else {
			delta = UsageCounters{}
			newIncomplete = true
			newUnattributed = true
			newSupplementalIncomplete = true
		}
	} else {
		delta, newIncomplete, newUnattributed, newSupplementalIncomplete = deltaFromCumulative(observed, baselineCounters, true, baselineIncomplete, baselineUnattributed, baselineSupplementalIncomplete, observedIncomplete, observedUnattributed)
	}
	// Capacity for a new scope or cursor.
	if scope != "" {
		key := ScopeKey(role, scope)
		if _, ok := snap.UsageScopes[key]; !ok && len(snap.UsageScopes) >= maxUsageScopes {
			return fmt.Errorf("state: usage scopes exceed %d entries", maxUsageScopes)
		}
	}
	if isNewCursor && len(snap.UsageBaselines) >= maxUsageCursors {
		return fmt.Errorf("state: usage baselines exceed %d entries", maxUsageCursors)
	}
	if err := addDelta(snap, role, scope, delta, true, newIncomplete, newUnattributed, newSupplementalIncomplete); err != nil {
		return err
	}
	// Advance the baseline only forward: keep the high-water counters so a
	// regressing observation cannot shrink the cursor and inflate the next
	// delta. A tainted baseline makes the next delta partial for exactly one
	// hop; the new cursor reflects only the current observation's gap so the
	// gap is consumed rather than retained forever.
	next := UsageCursor{Session: session, Role: role, Scope: scope, UpdatedSeq: seq}
	maxPtr := func(old, obs *int64) *int64 {
		if obs == nil {
			return old
		}
		if old == nil {
			v := *obs
			return &v
		}
		if *obs < *old {
			return old
		}
		v := *obs
		return &v
	}
	if comparable {
		next.Input = maxPtr(cursor.Input, observed.Input)
		next.Output = maxPtr(cursor.Output, observed.Output)
		next.Cached = maxPtr(cursor.Cached, observed.Cached)
		next.Reasoning = maxPtr(cursor.Reasoning, observed.Reasoning)
		chargeableGap := (observed.Input == nil && baselineCounters.Input != nil) ||
			(observed.Output == nil && baselineCounters.Output != nil) ||
			(observed.Input != nil && baselineCounters.Input != nil && *observed.Input < *baselineCounters.Input) ||
			(observed.Output != nil && baselineCounters.Output != nil && *observed.Output < *baselineCounters.Output)
		next.Incomplete = observedIncomplete || observedUnattributed || chargeableGap
		next.Unattributed = observedUnattributed || (chargeableGap && cursor.Unattributed)
		supplementalGap := (observed.Cached == nil && baselineCounters.Cached != nil) ||
			(observed.Reasoning == nil && baselineCounters.Reasoning != nil) ||
			(observed.Cached != nil && baselineCounters.Cached != nil && *observed.Cached < *baselineCounters.Cached) ||
			(observed.Reasoning != nil && baselineCounters.Reasoning != nil && *observed.Reasoning < *baselineCounters.Reasoning)
		next.SupplementalIncomplete = supplementalGap
	} else {
		next.Input, next.Output, next.Cached, next.Reasoning = observed.Input, observed.Output, observed.Cached, observed.Reasoning
		if scopeTransition {
			// A scope transition is not comparable, but counters still belong
			// to this cumulative session. Keep the high-water mark to prevent
			// charging tokens again when a new scope starts below it.
			next.Input = maxPtr(cursor.Input, observed.Input)
			next.Output = maxPtr(cursor.Output, observed.Output)
			next.Cached = maxPtr(cursor.Cached, observed.Cached)
			next.Reasoning = maxPtr(cursor.Reasoning, observed.Reasoning)
			next.Incomplete, next.Unattributed, next.SupplementalIncomplete = true, true, true
			next.ThreadSessionID, next.CursorVerified = cursor.ThreadSessionID, cursor.CursorVerified
			next.InterruptionTask, next.InterruptionKind, next.InterruptionReason = cursor.InterruptionTask, cursor.InterruptionKind, cursor.InterruptionReason
		}
		// A fresh or resumed first observation establishes the cursor from
		// the observed flags; a missing chargeable counter on the first
		// observation still leaves an incomplete cursor so the gap is
		// honest. Supplemental absence on a first observation is not a
		// gap: there is no prior supplemental expectation.
		next.Incomplete = observedIncomplete || observedUnattributed || observed.Input == nil || observed.Output == nil
		if scopeTransition {
			next.Incomplete = true
		}
		// A resume without a comparable cursor already recorded unknown
		// with unattributed totals; the new cursor itself carries only the
		// observed interruption flags so the next delta can be exact.
		// Preserve explicit unattributed observations.
		if !fresh && !observedUnattributed && !scopeTransition {
			// Resumed baseline established: keep cursor unattributed only
			// if the observation itself was unattributed. Totals already
			// retain the unattributed history.
			next.Unattributed = false
			// If the resumed observation was complete, the cursor is clean
			// and the next delta can be exact; if it was incomplete, the
			// cursor stays incomplete via the rule above.
			if !observedIncomplete && observed.Input != nil && observed.Output != nil {
				next.Incomplete = false
			}
		} else if !scopeTransition {
			next.Unattributed = observedUnattributed
		}
		next.SupplementalIncomplete = false
	}
	// Clone pointer values so later caller mutation cannot alias durable state.
	if next.Input != nil {
		v := *next.Input
		next.Input = &v
	}
	if next.Output != nil {
		v := *next.Output
		next.Output = &v
	}
	if next.Cached != nil {
		v := *next.Cached
		next.Cached = &v
	}
	if next.Reasoning != nil {
		v := *next.Reasoning
		next.Reasoning = &v
	}
	if err := validateUsageCursor(next); err != nil {
		return err
	}
	if hasBaseline && cursor.Role == role {
		next.ThreadSessionID, next.CursorVerified = cursor.ThreadSessionID, cursor.CursorVerified
		if next.Unattributed {
			next.InterruptionTask, next.InterruptionKind, next.InterruptionReason = cursor.InterruptionTask, cursor.InterruptionKind, cursor.InterruptionReason
		}
	}
	snap.UsageBaselines[session] = next
	rec := TurnRecord{
		Seq: seq, OpID: FormatOpID(seq), Role: role, Scope: scope, Phase: phase, Model: model,
		Input: delta.Input, Output: delta.Output, Cached: delta.Cached, Reasoning: delta.Reasoning,
		Incomplete: newIncomplete, Unattributed: newUnattributed, SupplementalIncomplete: newSupplementalIncomplete, DurationMs: durationMs,
	}
	if err := validateTurnRecord(rec); err != nil {
		return err
	}
	snap.TurnEvidence = append(snap.TurnEvidence, rec)
	sortTurnEvidence(snap)
	return nil
}

// RecordStep records one per-step delta (OpenCode style) with deduplication
// by session and part. The step key "session:stepID" is durable, so repeating
// the same session step is idempotent across serialization, resume and
// operations: a session step contributes tokens at most once even when
// replayed under a new sequence. Legacy "seq:stepID" keys remain readable
// and still deduplicate same-sequence replays. Steps for the same seq
// accumulate into one turn record; invocations are counted once per seq.
// Supplemental counters are tracked separately and never gate budgets.
func RecordStep(snap *Snapshot, seq uint64, role, scope, phase, session, stepID, model string, durationMs int64, delta UsageCounters, deltaIncomplete bool) error {
	if snap == nil {
		return fmt.Errorf("state: snapshot is required")
	}
	if seq == 0 {
		return fmt.Errorf("state: usage seq must be positive")
	}
	if err := validateUsageRole(role); err != nil {
		return err
	}
	if scope != "" {
		if err := validateUsageScope(scope); err != nil {
			return err
		}
	}
	if err := validateUsagePhase(phase); err != nil {
		return err
	}
	if err := validateUsageSession(session); err != nil {
		return err
	}
	if err := validateUsageStepID(stepID); err != nil {
		return err
	}
	if err := validateUsageModel(model); err != nil {
		return err
	}
	if durationMs < 0 || durationMs > maxTimeoutMs {
		return fmt.Errorf("state: usage duration is out of range")
	}
	if err := validateUsageCounters(delta); err != nil {
		return err
	}
	ensureUsageMaps(snap)
	key := session + ":" + stepID
	legacyKey := fmt.Sprintf("%d:%s", seq, stepID)
	replayed := snap.ObservedSteps[key] || snap.ObservedSteps[legacyKey]
	if !replayed && len(snap.ObservedSteps) >= maxObservedSteps {
		return fmt.Errorf("state: observed steps exceed %d entries", maxObservedSteps)
	}
	existing := findTurn(snap, seq)
	if replayed && existing != nil {
		return nil
	}
	isNewInvocation := existing == nil
	if existing != nil && (existing.Role != role || existing.Scope != scope || existing.Phase != phase) {
		return fmt.Errorf("state: turn evidence %d binding must not change", seq)
	}
	if scope != "" {
		skey := ScopeKey(role, scope)
		if _, ok := snap.UsageScopes[skey]; !ok && len(snap.UsageScopes) >= maxUsageScopes {
			return fmt.Errorf("state: usage scopes exceed %d entries", maxUsageScopes)
		}
	}
	if isNewInvocation && len(snap.TurnEvidence) >= maxTurnRecords {
		return fmt.Errorf("state: turn evidence exceeds %d entries", maxTurnRecords)
	}
	stepIncomplete := deltaIncomplete || delta.Input == nil || delta.Output == nil || replayed
	accountedDelta := delta
	if replayed {
		accountedDelta = UsageCounters{}
	}
	if err := addDelta(snap, role, scope, accountedDelta, isNewInvocation, stepIncomplete, replayed, false); err != nil {
		return err
	}
	if !replayed {
		snap.ObservedSteps[key] = true
	}
	if isNewInvocation {
		rec := TurnRecord{
			Seq: seq, OpID: FormatOpID(seq), Role: role, Scope: scope, Phase: phase, Model: model,
			Input: accountedDelta.Input, Output: accountedDelta.Output, Cached: accountedDelta.Cached, Reasoning: accountedDelta.Reasoning,
			Incomplete: stepIncomplete, Unattributed: replayed, DurationMs: durationMs,
		}
		if err := validateTurnRecord(rec); err != nil {
			return err
		}
		snap.TurnEvidence = append(snap.TurnEvidence, rec)
		sortTurnEvidence(snap)
		return nil
	}
	// Accumulate additional steps into the existing turn record without
	// counting another invocation. Supplemental counters accumulate
	// separately and never inflate chargeable totals.
	target := findTurn(snap, seq)
	target.Input = mergeOptional(target.Input, delta.Input)
	target.Output = mergeOptional(target.Output, delta.Output)
	target.Cached = mergeOptional(target.Cached, delta.Cached)
	target.Reasoning = mergeOptional(target.Reasoning, delta.Reasoning)
	// If either the existing record or the new step is partial, the whole
	// invocation stays partial; nil deltas already contribute nothing.
	target.Incomplete = target.Incomplete || stepIncomplete
	target.DurationMs = saturatingDuration(target.DurationMs, durationMs)
	if err := validateTurnRecord(*target); err != nil {
		return err
	}
	sortTurnEvidence(snap)
	return nil
}

func derefOrZero(v *int64) int64 {
	if v == nil {
		return 0
	}
	return *v
}

// mergeOptional combines two optional deltas without double-counting unknown.
// Nil+nil stays nil (unknown); nil+known adopts the known value; known+nil
// keeps the known value; known+known saturates.
func mergeOptional(a, b *int64) *int64 {
	if a == nil && b == nil {
		return nil
	}
	if a == nil {
		v := *b
		return &v
	}
	if b == nil {
		return a
	}
	v := saturatingAdd(*a, b)
	return &v
}

func int64PtrOrNil(v int64) *int64 {
	// Preserve nil for unknown only when the sum is zero from all-unknown?
	// Callers pass saturating sums that started at zero, so zero is a valid
	// known delta of zero. Keep the pointer to retain explicit zeros; nil is
	// only produced when both sides were unknown, which saturatingAdd cannot
	// distinguish. Maintain explicit zeros for step accumulation: a zero step
	// delta is still an observed zero.
	out := v
	return &out
}

func saturatingDuration(a, b int64) int64 {
	if b < 0 {
		return a
	}
	if a > math.MaxInt64-b {
		return math.MaxInt64
	}
	sum := a + b
	if sum < 0 || sum > maxTimeoutMs*1024 {
		// Keep bounded: durations saturate rather than overflow, but remain
		// validatable. Validation caps at maxTimeoutMs for single records;
		// accumulated multi-step durations may exceed one timeout allowance,
		// so cap at the snapshot timeout bound times a small factor and let
		// validation accept larger accumulated totals via turn validation?
		// Turn validation caps at maxTimeoutMs, so saturate there.
		if sum > maxTimeoutMs {
			return maxTimeoutMs
		}
	}
	if sum > maxTimeoutMs {
		return maxTimeoutMs
	}
	return sum
}

// RecordQuota records a bounded provider quota observation. Kind is
// provider-neutral ("quota" gates paid turns; "provider" is also treated as
// blocking). Repeating the same seq/kind/role/scope is idempotent. Delayed
// signals recorded after the turns they govern still gate the next paid turn.
func RecordQuota(snap *Snapshot, seq uint64, role, scope, kind, detail string) error {
	if snap == nil {
		return fmt.Errorf("state: snapshot is required")
	}
	if err := validateUsageRole(role); err != nil {
		return err
	}
	if scope != "" {
		if err := validateUsageScope(scope); err != nil {
			return err
		}
	}
	if strings.TrimSpace(kind) == "" {
		return fmt.Errorf("state: quota kind must be nonblank")
	}
	if err := checkText(kind, "quota kind", maxQuotaKindLen); err != nil {
		return err
	}
	if err := checkText(detail, "quota detail", maxQuotaDetail); err != nil {
		return err
	}
	// Deduplicate identical signals so retries cannot exhaust the bound.
	for _, q := range snap.QuotaObservations {
		if q.Seq == seq && q.Role == role && q.Scope == scope && q.Kind == kind && q.Detail == detail {
			return nil
		}
	}
	if len(snap.QuotaObservations) >= maxQuotaObservations {
		return fmt.Errorf("state: quota observations exceed %d entries", maxQuotaObservations)
	}
	rec := QuotaObservation{
		Seq: seq, Role: role, Scope: scope, Kind: kind, Detail: detail,
		At: time.Now().UTC().Format(time.RFC3339Nano),
	}
	if err := validateQuotaObservation(rec); err != nil {
		return err
	}
	snap.QuotaObservations = append(snap.QuotaObservations, rec)
	slices.SortFunc(snap.QuotaObservations, func(a, b QuotaObservation) int {
		switch {
		case a.Seq < b.Seq:
			return -1
		case a.Seq > b.Seq:
			return 1
		default:
			if a.Role != b.Role {
				return strings.Compare(a.Role, b.Role)
			}
			if a.Scope != b.Scope {
				return strings.Compare(a.Scope, b.Scope)
			}
			return strings.Compare(a.Kind, b.Kind)
		}
	})
	return nil
}

// TokenBudgetBlocked reports whether chargeable usage (input/output only)
// exhausts the configured limit or is incomplete/unknown after activity.
// Cached and reasoning counters never gate budgets: SupplementalIncomplete
// is preserved in evidence but ignored here, and exact billing is never
// inferred. Zero activity (no invocations) never blocks, distinguishing it
// from absent telemetry after activity.
func TokenBudgetBlocked(usage RoleUsage, limit *int64) (string, bool) {
	if limit == nil {
		return "", false
	}
	if usage.Invocations == 0 {
		return "", false
	}
	if usage.Incomplete {
		return "usage_incomplete: token telemetry unknown", true
	}
	if usage.InputTokens >= *limit || usage.OutputTokens >= *limit-usage.InputTokens {
		return "limit_reached: tokens exhausted", true
	}
	return "", false
}

// QuotaBlocked reports whether a durable quota/provider signal fences the
// role. Scope-specific signals fence their role globally to prevent
// uncontrolled expensive turns.
func QuotaBlocked(snap Snapshot, role string) (string, bool) {
	for _, q := range snap.QuotaObservations {
		if q.Role != role {
			continue
		}
		switch q.Kind {
		case "quota", "provider", "rate-limit":
			return "quota_exhausted: provider quota observed", true
		}
	}
	return "", false
}

// ShouldBlockPaidTurn reports whether the next paid turn for the role must
// pause: a durable quota signal or an exhausted/unknown token meter. It
// checks shared per-role totals so concurrently active tasks share the same
// budget. Cached and reasoning counters never gate.
func ShouldBlockPaidTurn(snap Snapshot, role string, limit *int64) (string, bool) {
	if reason, blocked := QuotaBlocked(snap, role); blocked {
		return reason, true
	}
	if reason, blocked := TokenBudgetBlocked(snap.Usage[role], limit); blocked {
		return reason, true
	}
	return "", false
}

// CheckUsageCapacity reports whether additional durable usage evidence fits
// within package bounds without mutating the snapshot.
func CheckUsageCapacity(snap Snapshot, additionalScopes, additionalCursors, additionalTurns, additionalQuota, additionalSteps int) error {
	for _, n := range []int{additionalScopes, additionalCursors, additionalTurns, additionalQuota, additionalSteps} {
		if n < 0 {
			return fmt.Errorf("state: additional usage evidence counts must not be negative")
		}
	}
	if additionalScopes > maxUsageScopes-len(snap.UsageScopes) {
		return fmt.Errorf("state: usage scope evidence capacity exhausted")
	}
	if additionalCursors > maxUsageCursors-len(snap.UsageBaselines) {
		return fmt.Errorf("state: usage baseline evidence capacity exhausted")
	}
	if additionalTurns > maxTurnRecords-len(snap.TurnEvidence) {
		return fmt.Errorf("state: turn evidence capacity exhausted")
	}
	if additionalQuota > maxQuotaObservations-len(snap.QuotaObservations) {
		return fmt.Errorf("state: quota evidence capacity exhausted")
	}
	if additionalSteps > maxObservedSteps-len(snap.ObservedSteps) {
		return fmt.Errorf("state: observed step evidence capacity exhausted")
	}
	return nil
}
