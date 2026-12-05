package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/FraOre/doit/internal/process"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
	"github.com/FraOre/doit/internal/workspace"
)

// PlanOutcome summarizes a simulated run. Result artifacts remain the
// authoritative record of operation identities, cleanup, and observations.
type PlanOutcome struct {
	RunID, RunStatus, ApprovedTip string
	StopReason                    string
	Tasks                         []state.TaskState
	GateHistory                   []state.GateEvidence
	ReviewHistory                 []state.VerdictEvidence
	Reservations                  state.Reservations
	Usage                         map[string]state.RoleUsage
	Invocations                   []InvocationRecord
	RunActiveMs                   int64
	ElapsedMs                     int64
}

type scheduledTask struct {
	task       validate.Task
	gateOffset int
	clock      *activeClocks
	developer  *FakeDeveloper
	reviewer   *FakeReviewer
	inFlight   bool
	ready      *runImplOut
	handoff    Handoff
	completed  *runImplOut
}

type developerEvent struct {
	seq        uint64
	pid        int
	session    string
	ack        chan error
	native     *nativeTurn
	completion processCompletion
	elapsed    time.Duration
	finished   time.Time
}

type developerJob struct {
	args        *runImplArgs
	invocation  *implementationProcess
	identityErr error
}

// All state writes and decisions run on the calling goroutine, including
// start and settlement events handled while a foreground process runs.
type planExecution struct {
	ctx          context.Context
	cancel       context.CancelFunc
	w            *state.Writer
	store        *workspace.Store
	env          []string
	limits       validate.Limits
	clock        *activeClocks
	tasks        map[string]*scheduledTask
	order        []string
	running      map[uint64]developerJob
	events       chan developerEvent
	invocations  []InvocationRecord
	hold         string
	err          error
	launchMu     sync.Mutex
	launchClosed bool
	resumed      bool
	native       *nativeAgents
	nowFn        func() time.Time
}

// RunPlan executes approved inputs through the simulated multi-task controller.
// Each task can supply its own fake scripts. Single-task callers may use the
// original Developer and Reviewer options. When Native is set the supervised
// native adapters drive implementation and review instead of fakes.
func RunPlan(ctx context.Context, opts StartOptions) (*PlanOutcome, error) {
	order, err := acceptanceOrder(opts.Validation)
	if err != nil {
		return nil, err
	}
	res := opts.Validation
	p := &planExecution{
		env: opts.ParentEnv, order: order, tasks: make(map[string]*scheduledTask),
		running: make(map[uint64]developerJob), nowFn: opts.Now,
	}
	offset := 0
	devScripts, reviewScripts := map[*FakeDeveloper]bool{}, map[*FakeReviewer]bool{}
	for _, task := range res.Plan.Tasks {
		dev, lead := opts.Developers[task.ID], opts.Reviewers[task.ID]
		if len(order) == 1 {
			if dev == nil {
				dev = opts.Developer
			}
			if lead == nil {
				lead = opts.Reviewer
			}
		}
		if opts.Native {
			if dev != nil || lead != nil {
				return nil, fmt.Errorf("controller: native execution does not use fake scripts")
			}
			p.tasks[task.ID] = &scheduledTask{task: copyTask(task), gateOffset: offset}
			offset += len(task.Verification)
			continue
		}
		if dev == nil || lead == nil || devScripts[dev] || reviewScripts[lead] {
			return nil, fmt.Errorf("controller: task %s requires its own fake developer and reviewer scripts", task.ID)
		}
		devScripts[dev], reviewScripts[lead] = true, true
		p.tasks[task.ID] = &scheduledTask{task: copyTask(task), gateOffset: offset, developer: dev, reviewer: lead}
		offset += len(task.Verification)
	}
	if offset != len(res.GatePaths) || offset != len(res.GateSHA256) {
		return nil, fmt.Errorf("controller: approved gate fingerprints do not match the plan")
	}
	canon, err := state.CanonicalRoot(opts.StateRoot)
	if err != nil {
		return nil, err
	}
	p.w, err = state.CreateRunFromValidation(canon, res)
	if err != nil {
		return nil, err
	}
	defer p.w.Close()
	// The writer stays held for the foreground run so another terminal can
	// inspect via lock-free reads and queue generation-bound controls.
	// Only public native runs carry the marker; fake scheduler tests reuse
	// the fake backend on resume.
	if opts.Native {
		state.MarkNativeRun(canon, p.w.RunID())
	}
	if opts.OnRunCreated != nil {
		opts.OnRunCreated(p.w.RunID())
	}
	ctx, p.cancel = context.WithCancel(ctx)
	defer p.cancel()
	p.ctx = context.WithValue(ctx, planContextKey{}, p)

	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	snap := p.w.Snapshot()
	p.limits = approvalLimits(snap)
	p.limits.ConcurrentDevelopers = max(1, p.limits.ConcurrentDevelopers)
	p.clock = newActiveClocks(0, 0)
	p.clock.plan = p
	p.clock.now = nowFn
	p.clock.runStart = nowFn()
	p.events = make(chan developerEvent, 2*min(len(order), p.limits.ConcurrentDevelopers))
	for _, task := range res.Plan.Tasks {
		clock := newActiveClocks(0, 0)
		clock.runStart, clock.now, clock.plan = p.clock.runStart, nowFn, p
		p.tasks[task.ID].clock = clock
		snap.Tasks = append(snap.Tasks, state.TaskState{ID: task.ID, State: state.TaskPending, Implementer: "developer"})
	}
	snap.RunStatus = state.RunRunning
	snap.StartedAt = p.clock.runStart.UTC().Format(time.RFC3339Nano)
	if err := p.save(snap); err != nil {
		return nil, err
	}
	if opts.Native {
		go controlWatcher(p.ctx, p.cancel, canon, p.w.RunID(), p.w.Snapshot().Generation)
	}
	// A persisted unresolved operation fences all new execution under the
	// root, including Git setup and preflight probes. Hold without paid
	// launches instead of failing.
	if err := p.w.CheckLaunchAllowed(); err != nil {
		p.hold = "reconciliation_required: another run retains an execution fence"
		if ferr := p.finish(); ferr != nil {
			return nil, ferr
		}
		return planOutcome(p, p.w.Snapshot()), nil
	}
	if err := p.initialize(res, canon); err != nil {
		if errors.Is(err, state.ErrFenced) {
			p.hold = "reconciliation_required: another run retains an execution fence"
			if ferr := p.finish(); ferr != nil {
				return nil, ferr
			}
			return planOutcome(p, p.w.Snapshot()), nil
		}
		return nil, err
	}
	if opts.Native && p.hold == "" && p.ctx.Err() == nil && !p.checkControls() {
		if err := p.preflightNative(res); err != nil {
			return nil, err
		}
		if p.hold != "" {
			if err := p.finish(); err != nil {
				return nil, err
			}
			snap = p.w.Snapshot()
			return planOutcome(p, snap), nil
		}
	}
	err = p.run()
	if err != nil {
		p.cancel()
	}
	p.drain()
	if collectErr := p.collect(); collectErr != nil {
		return nil, collectErr
	}
	if err != nil && p.hold == "" && !errors.Is(err, context.Canceled) && !errors.Is(err, context.DeadlineExceeded) {
		return nil, err
	}
	if err := p.finish(); err != nil {
		return nil, err
	}
	snap = p.w.Snapshot()
	tip := snap.ApprovedTip
	if snap.HasUnresolvedExecution() {
		tip = ""
	}
	slices.SortFunc(p.invocations, func(a, b InvocationRecord) int {
		if a.Seq < b.Seq {
			return -1
		}
		if a.Seq > b.Seq {
			return 1
		}
		return 0
	})
	return &PlanOutcome{
		RunID: snap.RunID, RunStatus: snap.RunStatus, ApprovedTip: tip, StopReason: snap.StopReason, Tasks: snap.Tasks,
		GateHistory: snap.GateHistory, ReviewHistory: snap.ReviewHistory, Reservations: snap.Reservations,
		Usage: snap.Usage, Invocations: p.invocations, RunActiveMs: snap.RunActiveMs,
		ElapsedMs: ProjectPlanStatus(snap, time.Now()).ElapsedMs,
	}, nil
}

// The declared order breaks ties among tasks that can follow the same
// approved prefix. Process exit ordering cannot reorder publication.
func acceptanceOrder(res *validate.Result) ([]string, error) {
	if res == nil || len(res.Plan.Tasks) == 0 || len(res.TaskOrder) != len(res.Plan.Tasks) {
		return nil, fmt.Errorf("controller: a validated nonempty plan is required")
	}
	tasks := make(map[string]validate.Task, len(res.Plan.Tasks))
	for i, task := range res.Plan.Tasks {
		if task.ID != res.TaskOrder[i] {
			return nil, fmt.Errorf("controller: approved task order mismatch")
		}
		tasks[task.ID] = task
	}
	done := make(map[string]bool, len(tasks))
	order := make([]string, 0, len(tasks))
	for len(order) < len(tasks) {
		previous := len(order)
	nextTask:
		for _, id := range res.TaskOrder {
			if done[id] {
				continue
			}
			for _, dep := range tasks[id].DependsOn {
				if !done[dep] {
					continue nextTask
				}
			}
			done[id] = true
			order = append(order, id)
			break
		}
		if len(order) == previous {
			return nil, fmt.Errorf("controller: invalid approved dependency graph")
		}
	}
	return order, nil
}

func taskSnapshot(snap *state.Snapshot, taskID string) *state.TaskState {
	for i := range snap.Tasks {
		if snap.Tasks[i].ID == taskID {
			return &snap.Tasks[i]
		}
	}
	return nil
}

func (p *planExecution) save(snap state.Snapshot) error {
	snap.Revision++
	p.clock.applyActive(&snap, "")
	return p.w.Save(snap)
}

func (p *planExecution) initialize(res *validate.Result, canon string) error {
	if p.clock.remainingRun(p.limits) <= 0 || p.ctx.Err() != nil {
		return nil
	}
	seq, err := runGitIntent(p.w, "", res.BaseCommit, "", "", p.clock)
	if err != nil {
		return err
	}
	start := time.Now()
	ctx, cancel, git := p.clock.gitContext(p.ctx, p.w, p.limits)
	p.store, err = workspace.InitStore(ctx, res, state.RunDir(canon, p.w.RunID()), p.env)
	expired := ctx.Err() == context.DeadlineExceeded
	cancel()
	if git.err != nil {
		return git.err
	}
	cleanup, _ := gitCleanup(p.w)
	if err != nil && cleanup == state.CleanupConfirmed && gitCommandStarted(p.w, "git init") {
		p.integrityHold("private Git store initialization requires reconciliation: " + shortMsg(err))
		return nil
	}
	detail := "private Git store ready"
	if err != nil {
		detail = "private Git store: " + shortMsg(err)
	}
	snap := p.w.Snapshot()
	if err == nil {
		snap.ApprovedTip = res.BaseCommit
	}
	_, cleanupDetail := gitCleanup(p.w)
	result := state.Result{
		Version: state.SnapshotVersion, Seq: seq, RunID: p.w.RunID(), Kind: state.OpGit,
		TaskParent: res.BaseCommit, Passed: err == nil, DurationMs: time.Since(start).Milliseconds(),
		Detail: detail, Phase: "git:init", Cleanup: cleanup, CleanupDetail: cleanupDetail,
	}
	if saveErr := finishProcess(p.w, snap, result, p.clock); saveErr != nil {
		return saveErr
	}
	if cleanup == state.CleanupUncertain {
		p.integrityHold(detail)
		return nil
	}
	if expired || p.ctx.Err() != nil {
		return nil
	}
	return err
}

func (p *planExecution) run() error {
	for p.hold == "" && p.err == nil && p.ctx.Err() == nil {
		p.checkControls()
		if p.hold != "" || p.ctx.Err() != nil {
			break
		}
		if err := p.collect(); err != nil {
			return err
		}
		if p.hold != "" || p.ctx.Err() != nil {
			break
		}
		if p.clock.remainingRun(p.limits) <= 0 {
			return p.blockUnfinished("limit_reached: active run budget exhausted")
		}
		head, err := p.head()
		if err != nil || head == "" {
			return err
		}
		task := p.tasks[head]
		if !p.hasCapacity(task) {
			break
		}
		if task.ready != nil {
			if err := p.accept(head, task); err != nil {
				return err
			}
			continue
		}
		if err := p.fillDevelopers(head); err != nil {
			return err
		}
		if err := p.collect(); err != nil {
			return err
		}
		if task.ready != nil || p.hold != "" || p.ctx.Err() != nil {
			continue
		}
		snap := p.w.Snapshot()
		if s := taskSnapshot(&snap, head); s.State == state.TaskBlocked || s.State == state.TaskApproved {
			continue
		} else if s.Implementer == "lead" && !task.inFlight {
			if err := p.leadCorrection(head, task); err != nil {
				return err
			}
			continue
		}
		if len(p.running) == 0 {
			if s := taskSnapshot(&snap, head); s.State == state.TaskCorrecting && s.Attempt == "" {
				continue
			}
			// A pending pause leaves an in-flight gate's deadline in force:
			// gates run through checkControls without cancellation, so a
			// quiescent run with no runnable phase pauses instead of erroring
			// when controls are pending.
			if p.checkControls() && p.hold != "" {
				break
			}
			return fmt.Errorf("controller: eligible task %s has no runnable phase", head)
		}
		select {
		case event := <-p.events:
			p.consume(event)
		case <-p.ctx.Done():
		case <-time.After(50 * time.Millisecond):
			// Poll generation-bound controls while waiting for developer
			// completions so pause stops new launches and stop cancels
			// every active managed operation promptly.
		}
	}
	return p.err
}

func (p *planExecution) head() (string, error) {
	for _, id := range p.order {
		snap := p.w.Snapshot()
		cur := taskSnapshot(&snap, id)
		if cur.State == state.TaskApproved || cur.State == state.TaskBlocked {
			continue
		}
		blocker := blockedDependency(&snap, p.tasks[id].task)
		if blocker != "" {
			reason := "dependency_blocked: " + blocker
			if cur.WaitReason != reason {
				cur.WaitReason = reason
				if err := p.save(snap); err != nil {
					return "", err
				}
			}
			continue
		}
		if strings.HasPrefix(cur.WaitReason, "dependency_blocked: ") {
			cur.WaitReason = ""
			if err := p.save(snap); err != nil {
				return "", err
			}
		}
		return id, nil
	}
	return "", nil
}

func blockedDependency(snap *state.Snapshot, task validate.Task) string {
	for _, dep := range task.DependsOn {
		dependency := taskSnapshot(snap, dep)
		if dependency.State == state.TaskBlocked {
			return dep
		}
		if strings.HasPrefix(dependency.WaitReason, "dependency_blocked: ") {
			return strings.TrimPrefix(dependency.WaitReason, "dependency_blocked: ")
		}
	}
	return ""
}

func (p *planExecution) fillDevelopers(head string) error {
	for _, id := range p.order {
		if err := p.collect(); err != nil {
			return err
		}
		if p.tasks[head].ready != nil || p.hold != "" || p.ctx.Err() != nil || len(p.running) >= p.limits.ConcurrentDevelopers {
			return p.err
		}
		if p.limits.ConcurrentDevelopers == 1 && id != head {
			continue
		}
		task := p.tasks[id]
		snap := p.w.Snapshot()
		cur := taskSnapshot(&snap, id)
		if task.inFlight || task.ready != nil || cur.State == state.TaskApproved || cur.State == state.TaskBlocked ||
			cur.State == state.TaskReviewing || cur.State == state.TaskVerifying || cur.Implementer == "lead" {
			continue
		}
		eligible := true
		for _, dep := range task.task.DependsOn {
			if taskSnapshot(&snap, dep).State != state.TaskApproved {
				eligible = false
				break
			}
		}
		if !eligible {
			continue
		}
		if !p.hasCapacity(task) {
			return nil
		}
		if err := p.launchDeveloper(id, task); err != nil {
			return err
		}
	}
	return nil
}

func (p *planExecution) implementationArgs(snap *state.Snapshot, task *scheduledTask) *runImplArgs {
	cur := taskSnapshot(snap, task.task.ID)
	return &runImplArgs{
		w: p.w, store: p.store, runner: process.New(), task: task.task, taskID: task.task.ID,
		implementer: cur.Implementer, parentEnv: p.env, dev: task.developer, clocks: task.clock,
		lastHandoff: task.handoff, lastGateFailure: cur.GateFailure, generation: cur.WorktreeGeneration,
		native: p.native,
	}
}

func (p *planExecution) launchDeveloper(id string, task *scheduledTask) error {
	if p.checkControls() {
		return nil
	}
	snap := p.w.Snapshot()
	if snap.Reservations.DeveloperAttempts[id] >= p.limits.DevelopmentAttempts {
		cur := taskSnapshot(&snap, id)
		cur.Implementer, cur.State = "lead", state.TaskCorrecting
		return p.save(snap)
	}
	if snap.Reservations.DeveloperInvocations >= p.limits.DeveloperInvocations {
		return p.block(id, "limit_reached: developer invocations exhausted")
	}
	if reason := reviewCapacity(snap, p.limits, id, 1); reason != "" {
		return p.block(id, reason)
	}
	if !p.reviewAdmissionAvailable(snap, id) {
		cur := taskSnapshot(&snap, id)
		if cur.WaitReason != "review_capacity" {
			cur.WaitReason = "review_capacity"
			return p.save(snap)
		}
		return nil
	}
	if reason := paidUsageHold(snap, state.RoleReviewer, p.limits.ReviewerTokens); reason != "" {
		p.hold = "reviewer " + reason
		return nil
	}
	if reason := paidUsageHold(snap, state.RoleDeveloper, p.limits.DeveloperTokens); reason != "" {
		p.hold = "developer " + reason
		return nil
	}
	task.clock.startTask()
	ready, err := p.prepareWorkspace(id, task)
	if err != nil || !ready {
		task.clock.stopTask()
		return err
	}
	if p.checkControls() {
		task.clock.stopTask()
		return nil
	}
	snap = p.w.Snapshot()
	args := p.implementationArgs(&snap, task)
	inv, outcome, err := prepareImplementation(p.ctx, args, true)
	if inv == nil {
		task.clock.stopTask()
		if err != nil {
			return err
		}
		return p.implementationOutcome(id, task, outcome)
	}
	task.inFlight = true
	p.running[inv.seq] = developerJob{args: args, invocation: inv}
	runID := p.w.RunID()
	go p.runDeveloper(runID, args, inv)
	return nil
}

func (p *planExecution) runDeveloper(runID string, args *runImplArgs, inv *implementationProcess) {
	start := time.Now()
	onStart := func(pid int) { p.events <- developerEvent{seq: inv.seq, pid: pid} }
	event := developerEvent{seq: inv.seq}
	if args.native == nil {
		spec := inv.spec
		spec.OnStart, spec.StartGuard = onStart, p.guardStart
		result, err := args.runner.Run(inv.ctx, spec)
		p.observeCleanup(result, err)
		event.completion = processCompletion{result, err}
	} else {
		observe := func(id string) error {
			ack := make(chan error, 1)
			p.events <- developerEvent{seq: inv.seq, session: id, ack: ack}
			return <-ack
		}
		turn := args.native.launch(inv.ctx, args.runner, runID, inv.seq, nativeImplementationRequest(args, inv), onStart, observe, p.guardStart)
		if turn.uncertain {
			p.closeAdmissions()
		}
		event.native = &turn
	}
	event.finished = p.clock.now()
	event.elapsed = time.Since(start)
	p.events <- event
}

func (p *planExecution) consume(event developerEvent) {
	job, ok := p.running[event.seq]
	if !ok {
		p.fail(fmt.Errorf("controller: event for unknown operation %d", event.seq))
		return
	}
	if event.pid > 0 {
		if p.err != nil {
			return
		}
		snap := p.w.Snapshot()
		for _, op := range snap.Operations {
			if op.Seq == event.seq {
				op.PID, op.PGID, op.State = event.pid, event.pid, state.OpStarted
				p.fail(p.save(snap))
				return
			}
		}
		p.fail(fmt.Errorf("controller: no durable intent for operation %d", event.seq))
		return
	}
	if event.ack != nil {
		if p.err == nil {
			var saveErr error
			job.identityErr, saveErr = saveNativeSession(p.w, event.seq, job.invocation.key, true, job.invocation.resumeID, event.session)
			p.running[event.seq] = job
			p.fail(saveErr)
		}
		if p.err != nil {
			event.ack <- p.err
		} else {
			event.ack <- job.identityErr
		}
		return
	}
	delete(p.running, event.seq)
	id := job.args.taskID
	task := p.tasks[id]
	task.inFlight = false
	task.clock.stopTaskAt(event.finished)
	task.clock.startTask()
	defer task.clock.stopTask()
	job.invocation.cancel()
	if p.err != nil {
		return
	}
	var out *runImplOut
	var err error
	if event.native != nil {
		event.native.confirmSession(p.w.Snapshot().FindOperation(event.seq).SessionID, job.identityErr)
		out, err = recordNativeImplementation(job.args, job.invocation, *event.native, event.elapsed.Milliseconds())
	} else {
		out, err = settleImplementation(job.args, job.invocation, event.completion.result, event.completion.err, event.elapsed.Milliseconds())
	}
	if err != nil {
		p.fail(err)
		return
	}
	p.invocations = append(p.invocations, out.record)
	if out.uncertain {
		p.integrityHold("process_uncertain: " + out.diagnostics)
	} else {
		task.completed = out
	}
}

// Apply task-level transitions only between foreground operations. In
// particular, do not inspect the approved ref while publication may be
// between its compare-and-swap and the corresponding snapshot write.
func (p *planExecution) collect() error {
	p.poll()
	if p.err != nil || p.hold != "" || p.ctx.Err() != nil {
		return p.err
	}
	for _, id := range p.order {
		task := p.tasks[id]
		if task.completed != nil {
			out := task.completed
			task.completed = nil
			if err := p.implementationOutcome(id, task, out); err != nil {
				return err
			}
			if p.hold != "" || p.ctx.Err() != nil {
				break
			}
		}
	}
	return p.err
}

func (p *planExecution) implementationOutcome(id string, task *scheduledTask, out *runImplOut) error {
	if out.record.Seq != 0 && out.record.Role != state.RoleDeveloper {
		p.invocations = append(p.invocations, out.record)
	}
	switch {
	case out.uncertain:
		p.integrityHold("process_uncertain: " + out.diagnostics)
	case p.ctx.Err() != nil:
		return nil
	case out.pauseReason != "":
		p.hold = out.pauseReason
	case out.blocked:
		return p.block(id, out.blockReason)
	case out.launchFailed:
		return p.correct(id, out.diagnostics, 0)
	case out.record.Passed:
		task.ready = out
	default:
		return fmt.Errorf("controller: implementation ended without a task outcome")
	}
	return nil
}

// Reserve room for the settled results of all admitted jobs and one full
// visit through the acceptance lane before admitting more work.
func (p *planExecution) hasCapacity(task *scheduledTask) bool {
	gates := len(task.task.Verification)
	err := p.w.CheckEvidenceCapacity(len(p.running)+gates+14, gates, 1, 2*(len(p.running)+2))
	if err == nil {
		return true
	}
	p.hold = "limit_reached: durable evidence capacity"
	return false
}

func (p *planExecution) poll() {
	for {
		select {
		case event := <-p.events:
			p.consume(event)
		default:
			return
		}
	}
}

func (p *planExecution) drain() {
	for len(p.running) > 0 {
		p.consume(<-p.events)
	}
}

func (p *planExecution) fail(err error) {
	if err != nil && p.err == nil {
		p.err = err
		p.closeAdmissions()
		p.cancel()
	}
}

func (p *planExecution) integrityHold(reason string) {
	p.hold = reason
	p.closeAdmissions()
	p.cancel()
}

func (p *planExecution) closeAdmissions() {
	p.launchMu.Lock()
	p.launchClosed = true
	p.launchMu.Unlock()
}

func (p *planExecution) observeCleanup(result process.Result, err error) {
	if err != nil || result.Cleanup == process.CleanupUncertain {
		p.closeAdmissions()
	}
}

func (p *planExecution) guardStart(start func() error) error {
	p.launchMu.Lock()
	defer p.launchMu.Unlock()
	if p.launchClosed {
		return state.ErrFenced
	}
	return start()
}

// holdObservedNativeUsage evaluates the controller's next snapshot before it
// is committed. A blocking observation closes admission under the launch
// fence first, while already-started work is allowed to settle.
func (p *planExecution) holdObservedNativeUsage(snap state.Snapshot, role, invocationHold string) {
	reason := invocationHold
	if reason == "" {
		limit := p.limits.DeveloperTokens
		if role == state.RoleReviewer {
			limit = p.limits.ReviewerTokens
		}
		reason = paidUsageHold(snap, role, limit)
	}
	if reason != "" {
		p.closeAdmissions()
		p.hold = role + " " + reason
	}
}
