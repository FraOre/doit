package controller

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/FraOre/doit/internal/codex"
	"github.com/FraOre/doit/internal/native"
	"github.com/FraOre/doit/internal/opencode"
	"github.com/FraOre/doit/internal/process"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
)

type nativeAgents struct {
	developer opencode.Config
	reviewer  codex.Config
	evidence  native.PreflightResult
}

func preflightNative(ctx context.Context, w *state.Writer, runner *process.Runner, res *validate.Result, taskID, devDir, reviewDir string, env []string, clocks *activeClocks) (*nativeAgents, string, error) {
	agents := &nativeAgents{}
	snap := w.Snapshot()
	deadline := clocks.remaining(approvalLimits(snap))
	if deadline <= 0 {
		return agents, "limit_reached: active budget exhausted before preflight", nil
	}
	if err := clocks.checkLaunch(w); err != nil {
		return nil, "", err
	}
	seq := snap.OpSeqHighWater + 1
	op := &state.Operation{
		Seq: seq, Kind: state.OpPreflight, TaskID: taskID, State: state.OpIntended,
		InFlightAllowanceMs: allowanceMs(deadline),
	}
	snap.CurrentOperation = op
	snap.Revision++
	clocks.anchorIntent(op)
	clocks.applyActive(&snap, taskID)
	probeCtx, cancel := context.WithTimeout(ctx, deadline)
	defer cancel()
	if err := w.Save(snap); err != nil {
		return nil, "", err
	}
	start := time.Now()
	err := native.CheckApprovalDrift(res)
	if err == nil {
		agents.developer, err = native.OpenCodeConfig(res)
	}
	if err == nil {
		agents.reviewer, err = native.CodexConfig(res)
	}
	if err == nil {
		agents.evidence, err = native.PreflightAll(probeCtx, runner, agents.developer, agents.reviewer, devDir, reviewDir, env)
	}
	if err == nil {
		err = native.CheckApprovalDrift(res)
	}
	if err == nil {
		err = probeCtx.Err()
	}
	detail, hold := "native compatibility confirmed", ""
	if err != nil {
		hold = "native preflight: " + shortMsg(err)
		detail = hold
	}
	cleanup, cleanupDetail := state.CleanupConfirmed, "no active native probe"
	if fenceDetail, fenced := runner.FenceDetail(); fenced {
		const reason = "native probe cleanup unconfirmed"
		cleanup = state.CleanupUncertain
		cleanupDetail = nonEmptyOr(boundedText(fenceDetail, 1024), reason)
		hold = "process_uncertain: " + reason
	}
	evidence, err := json.Marshal(agents.evidence)
	if err != nil {
		return nil, "", err
	}
	result := state.Result{
		Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpPreflight, TaskID: taskID,
		Phase: "native:preflight", DurationMs: time.Since(start).Milliseconds(), Passed: hold == "",
		Detail: detail, OutputExcerpt: string(evidence), Cleanup: cleanup, CleanupDetail: cleanupDetail,
	}
	if err := finishProcess(w, w.Snapshot(), result, clocks); err != nil {
		return nil, "", err
	}
	return agents, hold, nil
}

func nativeSession(version, dir, resumeID string, childEnv []string, developer bool) (*state.NativeSession, error) {
	selectors := map[string]string{}
	for _, entry := range childEnv {
		key, value, _ := strings.Cut(entry, "=")
		switch key {
		case "HOME":
		case "CODEX_HOME":
			if developer {
				continue
			}
		case "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME", "OPENCODE_CONFIG", "OPENCODE_CONFIG_DIR":
			if !developer {
				continue
			}
		default:
			continue
		}
		if value == "" {
			continue
		}
		if !filepath.IsAbs(value) {
			return nil, fmt.Errorf("native profile selector %s must be absolute", key)
		}
		value = filepath.Clean(value)
		// Native stores can be created on first use. Resolve existing
		// aliases and keep the absolute selection for a new store.
		if canonical, err := filepath.EvalSymlinks(value); err == nil {
			value = canonical
		}
		selectors[key] = value
	}
	return &state.NativeSession{AdapterVersion: version, Workspace: dir, ResumeID: resumeID, StoreSelectors: selectors}, nil
}

type nativeTurn struct {
	started, invalid, uncertain                bool
	session, outcome, verdict, summary, reason string
	kind, detail, cleanupDetail                string
	input, output, cached                      *int64
	handoff                                    Handoff
	findings                                   []Finding
	decisions                                  []string
}

type nativeRequest struct {
	dev, review                              bool
	taskID, dir, prompt, candidate, resumeID string
	criteria                                 int
	deadline                                 time.Duration
	parentEnv                                []string
	privateDir                               string
}

func (n *nativeAgents) run(ctx context.Context, w *state.Writer, runner *process.Runner, seq uint64, key string, req nativeRequest) (nativeTurn, error) {
	runID := w.RunID()
	if !req.dev {
		privateDir, err := native.CodexPrivateDir(state.RunDir(w.Snapshot().Approval.StateRoot, runID), FormatOpID(seq))
		if err != nil {
			return nativeTurn{}, err
		}
		req.privateDir = privateDir
	}
	var guard func(func() error) error
	if p, _ := ctx.Value(planContextKey{}).(*planExecution); p != nil {
		guard = p.guardStart
	}
	return observeNative(ctx, w, seq, key, !req.review, req.resumeID, func(ctx context.Context, onStart func(int), observe func(string) error) nativeTurn {
		return n.launch(ctx, runner, runID, seq, req, onStart, observe, guard)
	})
}

func (n *nativeAgents) launch(ctx context.Context, runner *process.Runner, runID string, seq uint64, req nativeRequest, onStart func(int), observe func(string) error, guard func(func() error) error) nativeTurn {
	opID := FormatOpID(seq)
	if req.dev {
		result, err := opencode.Run(ctx, runner, n.developer, opencode.Request{
			RunID: runID, TaskID: req.taskID, OpID: opID, Purpose: "develop", WorkDir: req.dir,
			Prompt: req.prompt, ResumeSessionID: req.resumeID, Deadline: req.deadline, ParentEnv: req.parentEnv,
			OnStart: onStart, StartGuard: guard,
		}, n.evidence.OpenCodeCaps, observe)
		return nativeTurn{
			started: result.Started, invalid: result.InvalidPayload,
			uncertain: nativeCleanup(runner, result.Started, result.Cleanup, err),
			session:   result.SessionID, outcome: result.Outcome, summary: result.Summary, reason: result.BlockReason,
			kind: result.ErrorKind, detail: nativeDetail(result.Detail, err), cleanupDetail: result.CleanupDetail,
			input: result.Usage.InputTokens, output: result.Usage.OutputTokens, cached: result.Usage.CachedTokens,
		}
	}
	purpose := codex.PurposeImplement
	if req.review {
		purpose = codex.PurposeReview
	}
	result, err := codex.Run(ctx, runner, n.reviewer, codex.Request{
		RunID: runID, TaskID: req.taskID, OpID: opID, Purpose: purpose, WorkDir: req.dir, PrivateDir: req.privateDir,
		Prompt: req.prompt, ResumeSessionID: req.resumeID, CandidateCommit: req.candidate, CriteriaCount: req.criteria,
		Deadline: req.deadline, ParentEnv: req.parentEnv, OnStart: onStart, StartGuard: guard,
	}, n.evidence.CodexCaps, observe)
	findings := make([]Finding, 0, len(result.Findings))
	for _, finding := range result.Findings {
		findings = append(findings, Finding(finding))
	}
	return nativeTurn{
		started: result.Started, invalid: result.InvalidPayload,
		uncertain: nativeCleanup(runner, result.Started, result.Cleanup, err),
		session:   result.SessionID, outcome: result.Outcome, verdict: result.Verdict, summary: result.Summary, reason: result.BlockReason,
		kind: result.ErrorKind, detail: nativeDetail(result.Detail, err), cleanupDetail: result.CleanupDetail,
		input: result.Usage.InputTokens, output: result.Usage.OutputTokens, cached: result.Usage.CachedTokens,
		handoff: Handoff(result.Correction), findings: findings, decisions: result.Decisions,
	}
}

func nativeDetail(detail string, err error) string {
	if err != nil {
		return shortMsg(err)
	}
	return detail
}

func nativeCleanup(runner *process.Runner, started bool, cleanup string, err error) bool {
	return err != nil || runner.Fenced() || (started && cleanup != state.CleanupConfirmed) || cleanup == state.CleanupUncertain
}

// observeNative keeps snapshot writes on the controller goroutine. The
// runner's start callback cannot stall its deadline. The session callback
// waits until the observed ID has been durably recorded.
func observeNative(ctx context.Context, w *state.Writer, seq uint64, key string, implementation bool, resumeID string, launch func(context.Context, func(int), func(string) error) nativeTurn) (nativeTurn, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	started := make(chan int, 1)
	sessions := make(chan string)
	ack := make(chan error, 1)
	done := make(chan nativeTurn, 1)
	p, _ := ctx.Value(planContextKey{}).(*planExecution)
	var events <-chan developerEvent
	if p != nil {
		events = p.events
	}
	go func() {
		turn := launch(ctx, func(pid int) { started <- pid }, func(id string) error {
			sessions <- id
			return <-ack
		})
		if turn.uncertain && p != nil {
			p.closeAdmissions()
		}
		done <- turn
	}()
	var saveErr, identityErr error
	saveStart := func(pid int) {
		snap := w.Snapshot()
		snap.Revision++
		snap.CurrentOperation.State = state.OpStarted
		snap.CurrentOperation.PID, snap.CurrentOperation.PGID = pid, pid
		saveErr = w.Save(snap)
		if saveErr != nil {
			cancel()
		}
	}
	drainStart := func() {
		select {
		case pid := <-started:
			saveStart(pid)
		default:
		}
	}
	for {
		select {
		case pid := <-started:
			saveStart(pid)
		case event := <-events:
			p.consume(event)
		case id := <-sessions:
			drainStart()
			if saveErr == nil {
				identityErr, saveErr = saveNativeSession(w, seq, key, implementation, resumeID, id)
			}
			if saveErr != nil {
				cancel()
				ack <- saveErr
			} else {
				ack <- identityErr
			}
		case turn := <-done:
			drainStart()
			if saveErr != nil {
				return turn, saveErr
			}
			turn.confirmSession(w.Snapshot().FindOperation(seq).SessionID, identityErr)
			return turn, nil
		}
	}
}

func saveNativeSession(w *state.Writer, seq uint64, key string, implementation bool, resumeID, id string) (identityErr, saveErr error) {
	snap := w.Snapshot()
	op := snap.FindOperation(seq)
	implIDs, reviewIDs := collectImplSessions(snap.Sessions), collectReviewSessions(snap.Sessions)
	switch {
	case op == nil || op.PID == 0:
		return fmt.Errorf("session observed without matching process intent"), nil
	case !validSessionID(id) || (resumeID != "" && resumeID != id):
		return fmt.Errorf("session does not match the requested identity"), nil
	case implementation && (reviewIDs[id] || (resumeID == "" && implIDs[id])):
		return fmt.Errorf("implementation session was already used"), nil
	case !implementation && (implIDs[id] || (resumeID == "" && reviewIDs[id])):
		return fmt.Errorf("review session was already used"), nil
	}
	snap.Revision++
	op.SessionID = id
	snap.Sessions[key] = id
	if implementation {
		recordImplSession(snap.Sessions, id)
	} else {
		recordReviewSession(snap.Sessions, id)
	}
	return nil, w.Save(snap)
}

func (t *nativeTurn) confirmSession(observed string, identityErr error) {
	if identityErr != nil {
		t.kind, t.detail = "protocol", shortMsg(identityErr)
	} else if t.kind == "" && (observed == "" || t.session != observed) {
		t.kind, t.detail = "protocol", "native session was not durably observed"
	}
	t.session = observed
}

func (t nativeTurn) record(snap *state.Snapshot, result *state.Result, record *InvocationRecord) (hold, blocked string) {
	op := snap.FindOperation(result.Seq)
	result.PID, result.PGID, result.Native = op.PID, op.PGID, op.Native
	result.SessionID, record.SessionID = t.session, t.session
	result.InputTokens, result.OutputTokens, result.CachedTokens = t.input, t.output, t.cached
	result.CleanupDetail = boundedText(t.cleanupDetail, 1024)
	record.Started = t.started
	record.Input, record.Output, record.Cached = t.input, t.output, t.cached
	if t.started {
		addUsage(snap, record.Role, t.input, t.output, t.cached)
	}
	if t.kind != "" {
		result.Detail = boundedText(t.detail, 4096)
	}
	switch {
	case t.uncertain:
		result.Cleanup = state.CleanupUncertain
		result.CleanupDetail = nonEmptyOr(result.CleanupDetail, "native cleanup unconfirmed")
	case !t.invalid && (t.kind == "transport" || t.kind == "protocol"):
		hold = "native_incompatible: " + t.detail
	case t.kind == "provider" || t.kind == "quota":
		hold = "native_" + t.kind + ": " + t.detail
	case t.kind == "invocation" && strings.Contains(t.detail, "executable drift:"):
		hold = "approval drift: " + t.detail
	case t.kind == "invocation" && strings.Contains(t.detail, "session_unverified:"):
		blocked = t.detail
	}
	return hold, blocked
}

func checkNativeResume(snap state.Snapshot, launch *state.NativeSession) error {
	if launch.ResumeID == "" {
		return nil
	}
	recorded := false
	for _, sessionID := range snap.Sessions {
		if sessionID == launch.ResumeID {
			recorded = true
			break
		}
	}
	if !recorded {
		return fmt.Errorf("session_unverified: session is not recorded in the approved run")
	}
	for i := len(snap.ResultRefs) - 1; i >= 0; i-- {
		r, err := state.LoadResult(snap.Approval.StateRoot, snap.RunID, snap.ResultRefs[i])
		if err != nil {
			return err
		}
		if r.SessionID != launch.ResumeID || r.Native == nil {
			continue
		}
		if !sameNativeContext(r.Native, launch) {
			return fmt.Errorf("session_unverified: native workspace or profile selectors changed")
		}
		return nil
	}
	return fmt.Errorf("session_unverified: no durable native session evidence for resume")
}

// A resumed fake adapter exercises the same persisted native context checks
// without executing or preflighting a provider.
func verifyRecoveredSession(snap state.Snapshot, taskID, phase, key, path string, env []string, developer bool) error {
	id := snap.Sessions[key]
	kind := state.OpDevelop
	if phase == phaseName(false) || phase == phaseName(true) {
		kind = state.OpReview
	}
	var fakeMatch, interruptedNative bool
	for i := len(snap.ResultRefs) - 1; i >= 0; i-- {
		r, err := state.LoadResult(snap.Approval.StateRoot, snap.RunID, snap.ResultRefs[i])
		if err != nil {
			return fmt.Errorf("session_unverified: cannot read durable session evidence")
		}
		if r.TaskID != taskID || r.Kind != kind {
			continue
		}
		if r.Phase == "attested-interruption" && id != "" && r.SessionID == id && r.Native != nil {
			interruptedNative = true
		}
		if r.Phase != phase {
			continue
		}
		if r.Native == nil {
			// A deterministic backend also records task- and role-bound
			// session results. Only those can corroborate its reuse IDs.
			fakeMatch = fakeMatch || (id != "" && validSessionID(id) && r.SessionID == id)
			continue
		}
		if id == "" || !validSessionID(id) || r.SessionID != id {
			return fmt.Errorf("session_unverified: required session is missing or differs from its durable role evidence")
		}
		launch, err := nativeSession(r.Native.AdapterVersion, path, id, env, developer)
		if err != nil || !sameNativeContext(r.Native, launch) {
			return fmt.Errorf("session_unverified: native workspace or profile selectors changed")
		}
		return nil
	}
	if id != "" && (!fakeMatch || interruptedNative) {
		return fmt.Errorf("session_unverified: no durable result for the recorded task and role session")
	}
	return nil
}

func sameNativeContext(recorded, launch *state.NativeSession) bool {
	return recorded.AdapterVersion == launch.AdapterVersion &&
		sameCanonicalPath(recorded.Workspace, launch.Workspace) &&
		sameCanonicalSelectors(recorded.StoreSelectors, launch.StoreSelectors)
}

func sameCanonicalPath(a, b string) bool {
	if a == "" || b == "" || !filepath.IsAbs(a) || !filepath.IsAbs(b) {
		return false
	}
	resolved, err := filepath.EvalSymlinks(b)
	return err == nil && filepath.Clean(resolved) == filepath.Clean(a)
}

func sameCanonicalSelectors(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for key, av := range a {
		bv, ok := b[key]
		if !ok || !filepath.IsAbs(av) || !filepath.IsAbs(bv) {
			return false
		}
		bv, err := canonicalSelector(bv)
		if err != nil || filepath.Clean(av) != bv {
			return false
		}
	}
	return true
}

func canonicalSelector(path string) (string, error) {
	clean := filepath.Clean(path)
	if resolved, err := filepath.EvalSymlinks(clean); err == nil {
		return filepath.Clean(resolved), nil
	} else if !os.IsNotExist(err) {
		return "", err
	}
	return clean, nil
}

func settleNativeImplementation(a *runImplArgs, invocation *implementationProcess, start time.Time) (*runImplOut, error) {
	turn, err := a.native.run(invocation.ctx, a.w, a.runner, invocation.seq, invocation.key, nativeImplementationRequest(a, invocation))
	if err != nil {
		return nil, err
	}
	return recordNativeImplementation(a, invocation, turn, time.Since(start).Milliseconds())
}

func nativeImplementationRequest(a *runImplArgs, invocation *implementationProcess) nativeRequest {
	return nativeRequest{
		dev: invocation.role == state.RoleDeveloper, taskID: a.taskID, dir: invocation.spec.Dir,
		prompt: invocation.prompt, deadline: invocation.deadline, resumeID: invocation.resumeID, parentEnv: a.parentEnv,
	}
}

func recordNativeImplementation(a *runImplArgs, invocation *implementationProcess, turn nativeTurn, duration int64) (*runImplOut, error) {
	out := &runImplOut{}
	seq := invocation.seq
	out.record = InvocationRecord{
		Seq: seq, Role: invocation.role, Phase: invocation.phase, Deadline: invocation.deadline,
		ResumeID: invocation.resumeID, Model: invocation.model, DurationMs: duration,
	}
	result := state.Result{
		Version: state.SnapshotVersion, Seq: seq, RunID: a.w.RunID(), Kind: state.OpDevelop, TaskID: a.taskID,
		TaskParent: invocation.parent, Phase: invocation.phase, Model: invocation.model, DurationMs: duration,
		Cleanup: state.CleanupConfirmed,
	}
	snap := a.w.Snapshot()
	out.pauseReason, out.blockReason = turn.record(&snap, &result, &out.record)
	switch {
	case turn.uncertain:
		out.uncertain, out.diagnostics = true, result.CleanupDetail
	case out.pauseReason != "":
	case out.blockReason != "":
		out.blocked = true
	case turn.kind != "":
		out.launchFailed, out.diagnostics = true, result.Detail
	case turn.outcome == "blocked":
		out.blocked, out.blockReason = true, turn.reason
		result.Detail = turn.summary
	case turn.outcome == "ready":
		result.Passed, out.record.Passed, result.Detail = true, true, turn.summary
		if a.clocks.plan != nil {
			task := taskSnapshot(&snap, a.taskID)
			task.Attempt = fmt.Sprintf("a%d", seq)
			task.WaitReason = "integration_lane"
		}
	default:
		out.pauseReason = "native_incompatible: unexpected implementation outcome"
		result.Detail = out.pauseReason
	}
	return out, finishProcess(a.w, snap, result, a.clocks)
}

func settleNativeReview(ctx context.Context, a *runReviewArgs, seq uint64, key, model, resumeID, path, prompt string, deadline time.Duration) (*runReviewOut, error) {
	start := time.Now()
	turn, err := a.native.run(ctx, a.w, a.runner, seq, key, nativeRequest{
		review: true, taskID: a.taskID, dir: path, prompt: prompt, candidate: a.candidate,
		criteria: len(a.task.AcceptanceCriteria), deadline: deadline, resumeID: resumeID, parentEnv: a.parentEnv,
	})
	if err != nil {
		return nil, err
	}
	duration, phase := time.Since(start).Milliseconds(), phaseName(a.independent)
	out := &runReviewOut{reviewSeq: seq, record: InvocationRecord{
		Seq: seq, Role: state.RoleReviewer, Phase: phase, Deadline: deadline, ResumeID: resumeID, Model: model, DurationMs: duration,
	}}
	result := state.Result{
		Version: state.SnapshotVersion, Seq: seq, RunID: a.w.RunID(), Kind: state.OpReview, TaskID: a.taskID,
		TaskParent: a.taskParent, Candidate: a.candidate, Phase: phase, Model: model, DurationMs: duration,
		Cleanup: state.CleanupConfirmed,
	}
	snap := a.w.Snapshot()
	out.pauseReason, out.blockReason = turn.record(&snap, &result, &out.record)
	switch {
	case turn.uncertain:
		out.uncertain, out.diagnostics = true, result.CleanupDetail
	case out.pauseReason != "" || out.blockReason != "":
	case turn.kind != "":
		out.malformed, out.launchFailed, out.diagnostics = turn.invalid, !turn.invalid, result.Detail
	case turn.verdict == "approved" || turn.verdict == "changes_requested" || turn.verdict == "blocked":
		out.verdict, out.handoff, out.blockReason = turn.verdict, turn.handoff, turn.reason
		result.Passed = turn.verdict == "approved"
		result.Detail = buildReviewDetail(turn.verdict, turn.summary, turn.handoff, turn.findings, turn.decisions)
		if len(turn.findings) > 0 {
			data, err := json.Marshal(turn.findings)
			if err != nil {
				return nil, err
			}
			out.priorFindings = string(data)
		}
	default:
		out.pauseReason = "native_incompatible: unexpected review outcome"
		result.Detail = out.pauseReason
	}
	out.record.Passed = result.Passed
	return out, finishProcess(a.w, snap, result, a.clocks)
}

func formatGateEvidence(gates []InvocationRecord) string {
	var b strings.Builder
	for _, gate := range gates {
		fmt.Fprintf(&b, "%s passed (operation %s, %d ms)\n", gate.Phase, FormatOpID(gate.Seq), gate.DurationMs)
	}
	return b.String()
}
