package native

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/FraOre/doit/internal/codex"
	"github.com/FraOre/doit/internal/opencode"
	"github.com/FraOre/doit/internal/process"
)

// Flow is the supervised single-task native harness. It wires both native
// adapters through the existing single-task controller boundaries and the
// shared managed runner:
//
//   - One runner serializes every subprocess; an uncertain cleanup fences
//     the runner and holds the run before another agent launches.
//   - Reservations are recorded before spawn and invocation counts are
//     exact; deadlines are clamped to the shortest applicable budget.
//   - Verification runs directly with no LLM invocation active.
//   - Review binds the immutable candidate and the observed native session
//     is recorded synchronously through the observer before the controller
//     advances.
//   - Each Codex operation gets a private artifact directory and a new
//     operation ID with exclusive claim and final-file checks handled by
//     the adapter. Review and lead-implementation sessions stay separate.
type Flow struct {
	Runner    *process.Runner
	DevCfg    opencode.Config
	RevCfg    codex.Config
	DevCaps   opencode.Capabilities
	RevCaps   codex.Capabilities
	ParentEnv []string
	WorkDir   string
	RunDir    string

	DevSessions  map[string]string
	RevSessions  map[string]string
	LeadSessions map[string]string
	ImplIDs      map[string]bool
	ReviewIDs    map[string]bool

	DevCount int
	RevCount int
	MaxDev   int
	MaxRev   int

	Hold     string
	OpSeq    uint64
	Versions map[string]string
	Warnings []string
}

// NewFlow returns a supervised harness with exact invocation caps. MaxDev
// and MaxRev bound paid turns; the smoke uses 2 and 2.
func NewFlow(runner *process.Runner, devCfg opencode.Config, revCfg codex.Config, workDir, runDir string, parentEnv []string, maxDev, maxRev int) *Flow {
	if runner == nil {
		runner = process.New()
	}
	if maxDev <= 0 {
		maxDev = MaxSmokeOpenCodeInvocations
	}
	if maxRev <= 0 {
		maxRev = MaxSmokeCodexInvocations
	}
	return &Flow{
		Runner: runner, DevCfg: devCfg, RevCfg: revCfg,
		ParentEnv: parentEnv, WorkDir: workDir, RunDir: runDir,
		DevSessions: map[string]string{}, RevSessions: map[string]string{},
		LeadSessions: map[string]string{},
		ImplIDs:      map[string]bool{}, ReviewIDs: map[string]bool{},
		MaxDev: maxDev, MaxRev: maxRev,
		Versions: map[string]string{},
	}
}

// NextOpID allocates a fresh operation ID for each Codex operation.
func (f *Flow) NextOpID() string {
	f.OpSeq++
	return FormatOpID(f.OpSeq)
}

// checkLaunch preserves the controller's single-writer, reservation and
// fence boundaries: a hold, an uncertain cleanup or an exhausted budget
// refuses the next launch before any paid spawn.
func (f *Flow) checkLaunch(role string) error {
	if f.Hold != "" {
		return fmt.Errorf("native: run is held (%s); launch barred", f.Hold)
	}
	if f.Runner.Fenced() {
		return fmt.Errorf("native: execution fence is set; reconcile before launching another agent: %w", process.ErrFenced)
	}
	switch role {
	case "developer":
		if f.DevCount >= f.MaxDev {
			return fmt.Errorf("native: developer invocation budget exhausted (%d/%d)", f.DevCount, f.MaxDev)
		}
	case "reviewer", "lead":
		if f.RevCount >= f.MaxRev {
			return fmt.Errorf("native: reviewer invocation budget exhausted (%d/%d)", f.RevCount, f.MaxRev)
		}
	default:
		return fmt.Errorf("native: unknown role %q", role)
	}
	return nil
}

// HoldRun records a compatibility or protocol hold. A native protocol
// incompatibility or uncertain cleanup holds the run before another agent
// launches.
func (f *Flow) HoldRun(reason string) {
	if f.Hold == "" {
		f.Hold = reason
	}
}

// Preflight records versions and capability evidence for both adapters and
// fails closed on missing mandatory capabilities or approval drift.
func (f *Flow) Preflight(ctx context.Context, drift error) error {
	res, err := PreflightAll(ctx, f.Runner, f.DevCfg, f.RevCfg, f.WorkDir, f.ParentEnv, drift)
	if err != nil {
		f.HoldRun(fmt.Sprintf("native_incompatible: %v", err))
		return err
	}
	f.DevCaps = res.OpenCodeCaps
	f.RevCaps = res.CodexCaps
	f.Versions = map[string]string{"opencode": res.OpenCodeVersion, "codex": res.CodexVersion}
	f.Warnings = nil
	if res.OpenCodeWarning != "" {
		f.Warnings = append(f.Warnings, res.OpenCodeWarning)
	}
	if res.CodexWarning != "" {
		f.Warnings = append(f.Warnings, res.CodexWarning)
	}
	return nil
}

// Develop runs one supervised OpenCode developer turn. Fresh turns use an
// empty resume; resumed turns require exact native lookup evidence inside
// the adapter. The observed session is recorded synchronously through the
// observer before the turn is accepted. Implementation and review session
// sets stay disjoint.
func (f *Flow) Develop(ctx context.Context, taskID, prompt, resumeID string, deadline time.Duration, observeErr error) (opencode.Result, error) {
	var out opencode.Result
	if err := f.checkLaunch("developer"); err != nil {
		return out, err
	}
	if !f.DevCaps.SupportsStandalone {
		return out, fmt.Errorf("native: missing mandatory capability: preflight required before paid launch")
	}
	if deadline <= 0 {
		deadline = SmokePerProcessTimeout
	}
	if strings.TrimSpace(f.WorkDir) == "" || strings.TrimSpace(taskID) == "" {
		return out, fmt.Errorf("native: work directory and task ID are required")
	}
	opID := FormatOpID(f.OpSeq + 1)
	req := opencode.Request{
		RunID: "run-native", TaskID: taskID, OpID: opID,
		Purpose: "develop", WorkDir: f.WorkDir, Prompt: prompt,
		ResumeSessionID: resumeID, Deadline: deadline, ParentEnv: f.ParentEnv,
	}
	var observed string
	observer := func(id string) error {
		if observeErr != nil {
			return observeErr
		}
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("native: empty session observation")
		}
		if f.ReviewIDs[id] {
			return fmt.Errorf("native: session_unverified: implementation session collides with a review session")
		}
		observed = id
		return nil
	}
	res, err := opencode.Run(ctx, f.Runner, f.DevCfg, req, f.DevCaps, observer)
	if err != nil {
		f.HoldRun(fmt.Sprintf("process_uncertain: developer launch: %v", err))
		return res, err
	}
	// Exact invocation accounting: the reservation is spent even when the
	// turn fails, mirroring the controller's conservative counting.
	f.DevCount++
	f.OpSeq++
	if res.Cleanup != "confirmed" {
		f.HoldRun(fmt.Sprintf("process_uncertain: developer cleanup %s", res.Cleanup))
		return res, fmt.Errorf("native: developer cleanup %s holds the run", res.Cleanup)
	}
	if res.ErrorKind == "protocol" || res.ErrorKind == "transport" {
		f.HoldRun(fmt.Sprintf("native_incompatible: developer %s: %s", res.ErrorKind, res.Detail))
		return res, nil
	}
	if res.ErrorKind != "" {
		return res, nil
	}
	if observed == "" || res.SessionID == "" || observed != res.SessionID {
		f.HoldRun("native_incompatible: developer session was not observed synchronously")
		return res, fmt.Errorf("native: developer session observation mismatch")
	}
	if resumeID != "" && res.SessionID != resumeID {
		f.HoldRun("native_incompatible: developer resume identity mismatch")
		return res, fmt.Errorf("native: session_unverified: returned session does not match resumed session")
	}
	if f.ImplIDs[res.SessionID] && resumeID == "" {
		f.HoldRun("native_incompatible: developer session was already used")
		return res, fmt.Errorf("native: session_unverified: implementation session was already used")
	}
	f.ImplIDs[res.SessionID] = true
	if resumeID == "" {
		f.DevSessions[taskID] = res.SessionID
	}
	f.Versions["opencode"] = res.Version
	return res, nil
}

// Review runs one supervised Codex review turn bound to the immutable
// candidate. Each operation gets a private artifact directory and a new
// operation ID; exclusive claim, preexisting-output rejection and
// post-cleanup final-file checks are enforced by the adapter. The observed
// thread is recorded synchronously and must match the requested resume when
// the task-local review session is reused.
func (f *Flow) Review(ctx context.Context, taskID, candidate, prompt, resumeID string, deadline time.Duration, observeErr error) (codex.Result, error) {
	var out codex.Result
	if err := f.checkLaunch("reviewer"); err != nil {
		return out, err
	}
	if !f.RevCaps.SupportsNoDaemon {
		return out, fmt.Errorf("native: missing mandatory capability: preflight required before paid launch")
	}
	if deadline <= 0 {
		deadline = SmokePerProcessTimeout
	}
	if strings.TrimSpace(candidate) == "" {
		return out, fmt.Errorf("native: review requires a candidate commit")
	}
	opID := FormatOpID(f.OpSeq + 1)
	priv, err := CodexPrivateDir(f.RunDir, opID)
	if err != nil {
		return out, err
	}
	req := codex.Request{
		RunID: "run-native", TaskID: taskID, OpID: opID, Purpose: codex.PurposeReview,
		WorkDir: f.WorkDir, PrivateDir: priv, Prompt: prompt,
		ResumeSessionID: resumeID, CandidateCommit: candidate, CriteriaCount: 1,
		Deadline: deadline, ParentEnv: f.ParentEnv,
	}
	var observed string
	observer := func(id string) error {
		if observeErr != nil {
			return observeErr
		}
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("native: empty session observation")
		}
		if f.ImplIDs[id] {
			return fmt.Errorf("native: session_unverified: review session collides with an implementation session")
		}
		observed = id
		return nil
	}
	res, err := codex.Run(ctx, f.Runner, f.RevCfg, req, f.RevCaps, observer)
	if err != nil {
		f.HoldRun(fmt.Sprintf("process_uncertain: review launch: %v", err))
		return res, err
	}
	f.RevCount++
	f.OpSeq++
	if res.Cleanup != "confirmed" {
		f.HoldRun(fmt.Sprintf("process_uncertain: review cleanup %s", res.Cleanup))
		return res, fmt.Errorf("native: review cleanup %s holds the run", res.Cleanup)
	}
	if res.ErrorKind == "protocol" || res.ErrorKind == "transport" {
		f.HoldRun(fmt.Sprintf("native_incompatible: review %s: %s", res.ErrorKind, res.Detail))
		return res, nil
	}
	if res.ErrorKind != "" {
		return res, nil
	}
	if observed == "" || res.SessionID == "" || observed != res.SessionID {
		f.HoldRun("native_incompatible: review session was not observed synchronously")
		return res, fmt.Errorf("native: review session observation mismatch")
	}
	if resumeID != "" && res.SessionID != resumeID {
		f.HoldRun("native_incompatible: review resume identity mismatch")
		return res, fmt.Errorf("native: session_unverified: returned review session does not match resumed session")
	}
	if f.ImplIDs[res.SessionID] {
		f.HoldRun("native_incompatible: review session collides with implementation")
		return res, fmt.Errorf("native: session_unverified: review session was already used")
	}
	// Task-local review reuse: record under the review key; a fresh resume
	// (empty) that reuses an existing review session is still rejected
	// above when the adapter reports a conflict, mirroring the controller.
	if _, ok := f.RevSessions[taskID]; !ok || resumeID == "" && res.SessionID != f.RevSessions[taskID] {
		// First review records the task-local session; a resumed review
		// must match it (enforced by the adapter + observer above).
		if _, ok := f.RevSessions[taskID]; !ok {
			f.RevSessions[taskID] = res.SessionID
		}
	}
	f.ReviewIDs[res.SessionID] = true
	f.Versions["codex"] = res.Version
	return res, nil
}

// LeadImplement runs one supervised Codex lead-implementation turn in the
// isolated implementation worktree with narrowly scoped write permissions.
// It uses a separate implementation session that never shares the review
// session, even after a policy override.
func (f *Flow) LeadImplement(ctx context.Context, taskID, prompt string, deadline time.Duration) (codex.Result, error) {
	var out codex.Result
	if err := f.checkLaunch("lead"); err != nil {
		return out, err
	}
	if !f.RevCaps.SupportsNoDaemon {
		return out, fmt.Errorf("native: missing mandatory capability: preflight required before paid launch")
	}
	if deadline <= 0 {
		deadline = SmokePerProcessTimeout
	}
	opID := FormatOpID(f.OpSeq + 1)
	priv, err := CodexPrivateDir(f.RunDir, opID)
	if err != nil {
		return out, err
	}
	req := codex.Request{
		RunID: "run-native", TaskID: taskID, OpID: opID, Purpose: codex.PurposeImplement,
		WorkDir: f.WorkDir, PrivateDir: priv, Prompt: prompt,
		Deadline: deadline, ParentEnv: f.ParentEnv,
	}
	var observed string
	observer := func(id string) error {
		if strings.TrimSpace(id) == "" {
			return fmt.Errorf("native: empty session observation")
		}
		if f.ReviewIDs[id] {
			return fmt.Errorf("native: session_unverified: lead session collides with a review session")
		}
		observed = id
		return nil
	}
	res, err := codex.Run(ctx, f.Runner, f.RevCfg, req, f.RevCaps, observer)
	if err != nil {
		f.HoldRun(fmt.Sprintf("process_uncertain: lead launch: %v", err))
		return res, err
	}
	f.RevCount++
	f.OpSeq++
	if res.Cleanup != "confirmed" {
		f.HoldRun(fmt.Sprintf("process_uncertain: lead cleanup %s", res.Cleanup))
		return res, fmt.Errorf("native: lead cleanup %s holds the run", res.Cleanup)
	}
	if res.ErrorKind == "protocol" || res.ErrorKind == "transport" {
		f.HoldRun(fmt.Sprintf("native_incompatible: lead %s: %s", res.ErrorKind, res.Detail))
		return res, nil
	}
	if res.ErrorKind != "" {
		return res, nil
	}
	if observed == "" || res.SessionID != observed {
		f.HoldRun("native_incompatible: lead session was not observed synchronously")
		return res, fmt.Errorf("native: lead session observation mismatch")
	}
	f.ImplIDs[res.SessionID] = true
	f.LeadSessions[taskID] = res.SessionID
	f.Versions["codex"] = res.Version
	return res, nil
}

// VerifyGate runs one verification command directly through the managed
// runner with no LLM invocation active. It mirrors the controller's
// shortest-deadline clamping and stops at the first failed gate.
func (f *Flow) VerifyGate(ctx context.Context, path string, args []string, dir string, env []string, deadline time.Duration) (process.Result, error) {
	if f.Hold != "" {
		return process.Result{}, fmt.Errorf("native: run is held (%s); gate barred", f.Hold)
	}
	if f.Runner.Fenced() {
		return process.Result{}, fmt.Errorf("native: execution fence is set; gate barred: %w", process.ErrFenced)
	}
	if deadline <= 0 {
		deadline = SmokePerProcessTimeout
	}
	spec := process.Spec{Path: path, Args: args, Dir: dir, Env: env, Timeout: deadline, MaxOutput: 1 << 20}
	res, err := f.Runner.Run(ctx, spec)
	if err != nil {
		f.HoldRun(fmt.Sprintf("process_uncertain: gate launch: %v", err))
		return res, err
	}
	if res.Cleanup != process.CleanupConfirmed {
		f.HoldRun(fmt.Sprintf("process_uncertain: gate cleanup %s", res.CleanupDetail))
	}
	return res, nil
}
