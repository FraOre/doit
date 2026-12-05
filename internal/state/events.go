// Event log for package state.
//
// Each run owns an append-only, owner-only JSON-lines file with normalized,
// bounded lifecycle and operation outcomes. The snapshot, operation result
// artifacts and publication transaction remain authoritative; the event log
// is an auxiliary, human-auditable projection emitted through the existing
// writer path.
//
// Writer behavior:
//   - The writer holds the state-root lock while appending. Appends use
//     O_APPEND with a single JSON line plus newline followed by fsync.
//   - A crash may leave a partial trailing record without a terminating
//     newline or with truncated JSON. Readers skip the partial tail and
//     report it without touching JSON stdout. A writer (including a resumed
//     writer after Acquire) truncates a partial tail before appending, so it
//     never appends onto a fragment.
//   - Sequence numbers are monotonic per run starting at 1. The writer
//     derives the next sequence from the durable file (max complete seq + 1)
//     so a resumed writer cannot replay an already-emitted sequence
//     misleadingly. Gaps are allowed when an event write is lost; the
//     snapshot remains authoritative.
//
// Reader behavior:
//   - Readers never take the writer lock and never mutate state. They read
//     the snapshot lock-free and the events file with plain reads.
//   - Task filtering applies to both human and JSON modes. Run-level events
//     carry an empty task_id and are excluded when a task filter is set.
//   - Resource use is bounded: each record and its detail are bounded, lines
//     are capped, and oversized files fail closed instead of exhausting
//     memory.
//
// Privacy:
//   - Events never carry prompts, environment values, provider transcripts,
//     auth data, native session identifiers, PIDs/PGIDs, store selectors or
//     workspace paths. Detail is a bounded, control-sanitized excerpt of an
//     already-normalized outcome. When safe redaction is unavailable the
//     writer emits a normalized reason code with an empty or generic detail
//     instead of raw text.
package state

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

const (
	// EventVersion is the version carried by every event record.
	EventVersion = 1
	// eventsFileName is the per-run append-only event log.
	eventsFileName = "events.jsonl"
	// maxEventDetailBytes bounds the sanitized detail per record.
	maxEventDetailBytes = 1024
	// maxEventLineBytes bounds one JSON line while reading.
	maxEventLineBytes = 16 << 10
	// maxEventsPerRun bounds the number of retained events per run.
	maxEventsPerRun = 8192
	// maxEventFileBytes bounds the events file while reading.
	maxEventFileBytes = 2 << 20
)

// ErrNoEvents reports that a run has no event stream. Runs created before
// event logging was introduced have a durable snapshot but no events file;
// readers handle them explicitly instead of failing as storage corruption.
var ErrNoEvents = errors.New("state: no event stream for run")

// Event is one normalized, bounded run event.
type Event struct {
	Version     int    `json:"version"`
	Seq         uint64 `json:"seq"`
	Time        string `json:"time"`
	RunID       string `json:"run_id"`
	TaskID      string `json:"task_id"`
	OperationID string `json:"operation_id"`
	Kind        string `json:"kind"`
	ReasonCode  string `json:"reason_code"`
	Detail      string `json:"detail"`
}

// EventsPath returns the per-run event log path.
func EventsPath(root, runID string) string {
	return filepath.Join(RunDir(root, runID), eventsFileName)
}

func eventsPathFor(canon, runID string) string {
	return filepath.Join(RunDir(canon, runID), eventsFileName)
}

// FormatOperationID renders the operation identifier used in event records.
func FormatOperationID(seq uint64) string {
	if seq == 0 {
		return ""
	}
	return FormatOpID(seq)
}

// sanitizeEventText replaces control characters, enforces valid UTF-8 and
// truncates to limit bytes on a rune boundary. Newlines become spaces so one
// record stays on one line.
func sanitizeEventText(s string, limit int) string {
	s = strings.ToValidUTF8(s, "�")
	s = strings.ReplaceAll(s, "\x00", "�")
	var b strings.Builder
	b.Grow(len(s))
	for _, r := range s {
		if r == utf8.RuneError {
			b.WriteRune(r)
			continue
		}
		if unicode.IsControl(r) {
			b.WriteRune(' ')
			continue
		}
		b.WriteRune(r)
	}
	out := b.String()
	if len(out) <= limit {
		return out
	}
	cut := limit
	for cut > 0 && !utf8.RuneStart(out[cut]) {
		cut--
	}
	return out[:cut]
}

// sanitizeEventDetail bounds and sanitizes an event detail excerpt.
func sanitizeEventDetail(s string) string {
	return sanitizeEventText(strings.TrimSpace(s), maxEventDetailBytes)
}

// normalizeEventReason maps a raw reason to a stable, low-cardinality code
// without echoing diagnostic free text. Unknown reasons map to a generic
// hold code so callers never leak secrets through the code itself.
func normalizeEventReason(raw string) string {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return ""
	}
	switch raw {
	case "stop requested by operator", "stop requested":
		return "stop_requested"
	case "operator pause requested":
		return "operator_pause"
	case "execution interrupted":
		return "execution_interrupted"
	}
	code, _, _ := strings.Cut(raw, ":")
	code = strings.TrimSpace(code)
	switch code {
	case "approval_mismatch", "workspace_drift", "verification_failed", "invalid_verdict",
		"session_unverified", "native_incompatible", "native_provider", "native_quota",
		"process_uncertain", "quota_limited", "usage_incomplete", "limit_reached",
		"reconciliation_required", "integration_conflict", "stop_requested", "operator_pause",
		"execution_interrupted", "writer_gone", "run_held", "task_blocked",
		"created", "running", "paused", "completed", "completed_with_blocked_tasks",
		"failed", "stopped", "interrupted", "started", "approved",
		"pending", "implementing", "verifying", "reviewing", "correcting",
		"blocked", "published", "recovered", "progress":
		return code
	case "approval drift":
		return "approval_mismatch"
	case "native preflight":
		return "native_incompatible"
	case "gate", "verify", "review", "publish", "git", "develop", "preflight":
		return code
	}
	return "held"
}

// normalizeEventKind allows only the documented kinds.
func normalizeEventKind(kind string) string {
	switch kind {
	case "run", "task", "operation":
		return kind
	default:
		return "run"
	}
}

// ReadEvents loads the complete event records for a run without taking the
// writer lock and without mutating state. It returns the ordered records and
// whether a partial trailing record was skipped. A missing events file
// returns ErrNoEvents so callers can handle runs predating event logging
// explicitly. Middle corruption (an invalid non-trailing line or an
// oversized file) is a storage error.
func ReadEvents(root, runID string) ([]Event, bool, error) {
	if err := ValidateRunID(runID); err != nil {
		return nil, false, err
	}
	canon, err := CanonicalRoot(root)
	if err != nil {
		return nil, false, err
	}
	path := eventsPathFor(canon, runID)
	fi, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, ErrNoEvents
		}
		return nil, false, fmt.Errorf("state: cannot inspect event log: %w", err)
	}
	if fi.Size() > maxEventFileBytes {
		return nil, false, fmt.Errorf("state: event log exceeds size bound")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, false, ErrNoEvents
		}
		return nil, false, fmt.Errorf("state: cannot read event log: %w", err)
	}
	if len(data) == 0 {
		return nil, false, nil
	}
	endsNewline := data[len(data)-1] == '\n'
	text := string(data)
	// Split after newlines, keeping the trailing fragment visible.
	var lines []string
	start := 0
	for i, c := range data {
		if c == '\n' {
			lines = append(lines, text[start:i])
			start = i + 1
		}
	}
	var trailing string
	if start < len(text) {
		trailing = text[start:]
	}
	truncated := false
	events := make([]Event, 0, len(lines)+1)
	for idx, line := range lines {
		if line == "" {
			continue
		}
		if len(line) > maxEventLineBytes {
			return nil, false, fmt.Errorf("state: event record exceeds size bound")
		}
		var ev Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			return nil, false, fmt.Errorf("state: event record %d is malformed", idx+1)
		}
		if err := validateEvent(ev, runID); err != nil {
			return nil, false, err
		}
		events = append(events, ev)
	}
	if trailing != "" {
		// No terminating newline: a torn write. Skip and report.
		truncated = true
	} else if !endsNewline && len(data) > 0 {
		truncated = true
	}
	// A trailing fragment that happens to parse is still incomplete because
	// the writer always terminates records with newline.
	_ = trailing
	// Validate ordering and sequence monotonicity for complete records.
	last := uint64(0)
	for _, ev := range events {
		if ev.Seq <= last {
			return nil, false, fmt.Errorf("state: event log sequence is not ordered")
		}
		last = ev.Seq
	}
	if len(events) > maxEventsPerRun {
		return nil, false, fmt.Errorf("state: event log exceeds event bound")
	}
	return events, truncated, nil
}

func validateEvent(ev Event, runID string) error {
	if ev.Version != EventVersion {
		return fmt.Errorf("state: event has incompatible version %d", ev.Version)
	}
	if ev.Seq == 0 {
		return fmt.Errorf("state: event seq must be positive")
	}
	if ev.RunID != runID {
		return fmt.Errorf("state: event run mismatch")
	}
	if _, err := time.Parse(time.RFC3339, ev.Time); err != nil {
		return fmt.Errorf("state: event time is not an RFC 3339 timestamp")
	}
	switch ev.Kind {
	case "run", "task", "operation":
	default:
		return fmt.Errorf("state: event kind %q is unknown", ev.Kind)
	}
	if ev.TaskID != "" && !slugRe.MatchString(ev.TaskID) {
		return fmt.Errorf("state: event task_id is not a task ID")
	}
	if len(ev.Detail) > maxEventDetailBytes {
		return fmt.Errorf("state: event detail exceeds bound")
	}
	if strings.Contains(ev.Detail, "\x00") || strings.Contains(ev.Detail, "\n") {
		return fmt.Errorf("state: event detail must be a single line without NUL")
	}
	return nil
}

// truncatePartialEvents removes a partial trailing record (bytes after the
// last newline) so a writer never appends onto a fragment. It returns the
// highest complete sequence observed. Callers must hold the writer lock.
func truncatePartialEvents(path string) (uint64, error) {
	f, err := os.OpenFile(path, os.O_RDWR|os.O_CREATE, 0o600)
	if err != nil {
		return 0, fmt.Errorf("state: cannot open event log: %w", err)
	}
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		return 0, fmt.Errorf("state: cannot secure event log: %w", err)
	}
	fi, err := f.Stat()
	if err != nil {
		return 0, fmt.Errorf("state: cannot inspect event log: %w", err)
	}
	if fi.Size() == 0 {
		return 0, nil
	}
	if fi.Size() > maxEventFileBytes+maxEventLineBytes {
		return 0, fmt.Errorf("state: event log exceeds size bound")
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return 0, fmt.Errorf("state: cannot read event log: %w", err)
	}
	if len(data) == 0 {
		return 0, nil
	}
	if data[len(data)-1] == '\n' {
		return maxCompleteSeq(data), nil
	}
	lastNL := strings.LastIndexByte(string(data), '\n')
	var keep int64
	if lastNL < 0 {
		keep = 0
	} else {
		keep = int64(lastNL + 1)
	}
	if err := f.Truncate(keep); err != nil {
		return 0, fmt.Errorf("state: cannot truncate partial event record: %w", err)
	}
	if err := f.Sync(); err != nil {
		return 0, fmt.Errorf("state: cannot sync truncated event log: %w", err)
	}
	kept := data[:keep]
	return maxCompleteSeq(kept), nil
}

func maxCompleteSeq(data []byte) uint64 {
	var max uint64
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	sc.Buffer(make([]byte, 0, 4096), maxEventLineBytes+1024)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" {
			continue
		}
		var ev Event
		if err := json.Unmarshal([]byte(line), &ev); err != nil {
			continue
		}
		if ev.Seq > max {
			max = ev.Seq
		}
	}
	return max
}

// appendEventRecord appends one sanitized record with the given sequence.
// It truncates any partial tail first and fsyncs the file.
func appendEventRecord(path string, ev Event) error {
	// Truncate a torn tail before appending.
	if _, err := truncatePartialEvents(path); err != nil {
		return err
	}
	data, err := json.Marshal(ev)
	if err != nil {
		return fmt.Errorf("state: cannot encode event: %w", err)
	}
	data = append(data, '\n')
	if len(data) > maxEventLineBytes {
		return fmt.Errorf("state: event record exceeds size bound")
	}
	fi, err := os.Stat(path)
	if err != nil {
		return fmt.Errorf("state: cannot inspect event log: %w", err)
	}
	// Measure after repairing a partial tail: only the retained complete
	// prefix counts toward the reader's file-size bound.
	if fi.Size() > maxEventFileBytes || int64(len(data)) > maxEventFileBytes-fi.Size() {
		return fmt.Errorf("state: event log exceeds size bound")
	}
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND, 0o600)
	if err != nil {
		return fmt.Errorf("state: cannot open event log: %w", err)
	}
	defer f.Close()
	if err := f.Chmod(0o600); err != nil {
		return fmt.Errorf("state: cannot secure event log: %w", err)
	}
	if _, err := f.Write(data); err != nil {
		return fmt.Errorf("state: cannot append event: %w", err)
	}
	if err := f.Sync(); err != nil {
		return fmt.Errorf("state: cannot sync event log: %w", err)
	}
	return nil
}

// AppendEvent appends one normalized event through the writer lock. It never
// records prompts, environment values, provider transcripts, auth data,
// session identifiers, process identities or workspace paths. Detail is
// bounded and control-sanitized; an unsafe raw reason falls back to a
// normalized code with an empty detail.
func (w *Writer) AppendEvent(kind, taskID string, opSeq uint64, reason, detail string) error {
	if w.lock == nil {
		return fmt.Errorf("state: writer is closed")
	}
	kind = normalizeEventKind(kind)
	if taskID != "" && !slugRe.MatchString(taskID) {
		return fmt.Errorf("state: event task_id is not a task ID")
	}
	reasonCode := normalizeEventReason(reason)
	if reasonCode == "held" && strings.TrimSpace(detail) != "" {
		// A held code means the raw reason was not allowlisted: do not echo
		// raw text that may carry secrets. Keep only a generic detail.
		detail = ""
	}
	detail = sanitizeEventDetail(detail)
	path := eventsPathFor(w.root, w.runID)
	maxSeq, err := truncatePartialEvents(path)
	if err != nil {
		return err
	}
	if maxSeq >= maxEventsPerRun {
		return fmt.Errorf("state: event log exceeds event bound")
	}
	ev := Event{
		Version:     EventVersion,
		Seq:         maxSeq + 1,
		Time:        time.Now().UTC().Format(time.RFC3339Nano),
		RunID:       w.runID,
		TaskID:      taskID,
		OperationID: FormatOperationID(opSeq),
		Kind:        kind,
		ReasonCode:  reasonCode,
		Detail:      detail,
	}
	if err := validateEvent(ev, w.runID); err != nil {
		return err
	}
	return appendEventRecord(path, ev)
}

// emitSaveEvents derives bounded lifecycle and operation events from a
// durable snapshot transition. It is best-effort: event failures never fail
// the authoritative snapshot write.
func emitSaveEvents(w *Writer, prev, next Snapshot) {
	if w == nil || w.lock == nil {
		return
	}
	// Run status change.
	if prev.RunStatus != next.RunStatus {
		detail := normalizeEventReason(next.StopReason)
		if detail == "held" {
			detail = ""
		}
		_ = w.AppendEvent("run", "", 0, next.RunStatus, detail)
	}
	// Approved tip advance (publication).
	if prev.ApprovedTip != next.ApprovedTip && next.ApprovedTip != "" {
		_ = w.AppendEvent("run", "", 0, "published", next.ApprovedTip)
	}
	// New operations.
	for _, op := range next.allOperations() {
		if op == nil || prev.operation(op.Seq) != nil {
			continue
		}
		_ = w.AppendEvent("operation", op.TaskID, op.Seq, "started", "kind "+op.Kind)
	}
	// Operation state advances. Only fixed structured metadata is suitable
	// for event details: result detail can contain arbitrary parsed agent
	// output and is not safe to copy into the event stream.
	for _, op := range next.allOperations() {
		if op == nil {
			continue
		}
		old := prev.operation(op.Seq)
		if old == nil || old.State == op.State {
			continue
		}
		reason := op.State
		detail := "kind " + op.Kind
		if op.State == OpCompleted {
			// Prefer the durable result outcome when available.
			if res, err := LoadResult(w.root, w.runID, op.Seq); err == nil {
				if res.Passed {
					reason = "completed"
				} else {
					reason = "failed"
				}
			}
		}
		_ = w.AppendEvent("operation", op.TaskID, op.Seq, reason, detail)
	}
	// Some saves both complete and remove an operation. Preserve its outcome
	// event from the previous snapshot when the new snapshot references its
	// durable result artifact.
	for _, op := range prev.allOperations() {
		if op == nil || next.operation(op.Seq) != nil || op.State == OpCompleted || !containsResultRef(next.ResultRefs, op.Seq) {
			continue
		}
		res, err := LoadResult(w.root, w.runID, op.Seq)
		if err != nil {
			continue
		}
		reason := "failed"
		if res.Passed {
			reason = "completed"
		}
		_ = w.AppendEvent("operation", op.TaskID, op.Seq, reason, "kind "+op.Kind)
	}
	// Task state changes (bounded: at most a few per save).
	emitted := 0
	for i := range next.Tasks {
		if emitted >= 4 {
			break
		}
		var old *TaskState
		for j := range prev.Tasks {
			if prev.Tasks[j].ID == next.Tasks[i].ID {
				old = &prev.Tasks[j]
				break
			}
		}
		cur := &next.Tasks[i]
		if old != nil && old.State == cur.State && old.BlockReason == cur.BlockReason {
			continue
		}
		if old == nil && cur.State == TaskPending {
			continue
		}
		detail := ""
		if cur.BlockReason != "" {
			if code := normalizeEventReason(cur.BlockReason); code != "" && code != "held" {
				detail = code
			} else {
				detail = "task_blocked"
			}
		}
		_ = w.AppendEvent("task", cur.ID, cur.LastOperationSeq, cur.State, detail)
		emitted++
	}
}

func containsResultRef(refs []uint64, seq uint64) bool {
	for _, ref := range refs {
		if ref == seq {
			return true
		}
	}
	return false
}
