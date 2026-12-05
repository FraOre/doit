// Package process runs one managed subprocess at a time on Darwin and Linux.
//
// It is the shared runner for fake or future native agents and verification
// commands. Each invocation owns a single process group: the child starts as
// a group leader, cancellation signals only that owned group, and every
// outcome reports whether cleanup establishes a safe handoff to the next
// process. A surviving or unverified group yields CleanupUncertain, which
// bars the runner from further launches.
//
// Ownership model: the leader is reaped exactly once, after the final
// group signal. Until that reap, the unreaped leader (live or zombie) pins
// its PID, so the PGID cannot be reused and every group signal addresses
// only owned descendants. Leader exit is observed without reaping through
// a small platform helper. Once the leader is reaped, no signal is ever
// sent by the stale numeric ID; absence is then evidence only. Any break
// in this chain yields uncertain cleanup and fences the runner.
//
// The runner passes literal argv and stdin bytes without shell
// interpretation, captures stdout and stderr independently with bounded
// per-stream buffers, and never renders child environment values in
// diagnostics.
package process

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	// termGrace bounds the settle wait after TERM before escalating to KILL.
	termGrace = 2 * time.Second
	// settleGrace is the absolute bound shared by leader-exit observation,
	// stream draining and group-absence confirmation, both for a
	// naturally exiting leader and for post-KILL cleanup.
	settleGrace = 2 * time.Second
	// defaultMaxOutput bounds each captured stream when Spec.MaxOutput is unset.
	defaultMaxOutput = 1 << 20
	// groupPollInterval paces group-absence probes in the settle loops.
	groupPollInterval = 25 * time.Millisecond
	// exitPollInterval paces leader-exit observation slices.
	exitPollInterval = 50 * time.Millisecond
)

// ErrBusy reports a launch attempted while another process is active.
var ErrBusy = errors.New("process: another process is active")

// ErrFenced reports a launch barred by an earlier uncertain cleanup.
var ErrFenced = errors.New("process: previous cleanup uncertain; handoff barred")

// Cleanup describes whether the managed process group is proven empty.
type Cleanup int

const (
	// CleanupUnknown means no process was started, so nothing was cleaned up.
	CleanupUnknown Cleanup = iota
	// CleanupConfirmed means the owned group is proven empty; handoff is safe.
	CleanupConfirmed
	// CleanupUncertain means survivors may remain or cleanup is unverified;
	// the caller must hold instead of starting another process.
	CleanupUncertain
)

func (c Cleanup) String() string {
	switch c {
	case CleanupConfirmed:
		return "confirmed"
	case CleanupUncertain:
		return "uncertain"
	default:
		return "unknown"
	}
}

// Spec describes one managed child process.
type Spec struct {
	// Path is the resolved absolute executable.
	Path string
	// Args are literal arguments; never interpreted by a shell.
	Args []string
	// Dir is the explicit working directory.
	Dir string
	// Env is the fully constructed child environment in KEY=VALUE form.
	// Build it with BuildEnv; it is never inherited implicitly. It must
	// be non-nil: use an explicitly empty slice for no variables.
	Env []string
	// Stdin carries exact input bytes; nil gives the child no stdin data.
	Stdin []byte
	// StdinFile supplies a caller-owned pipe read end as the child's
	// stdin for interactive protocols. It is mutually exclusive with
	// Stdin. The caller remains responsible for closing both pipe ends.
	StdinFile *os.File
	// Timeout bounds the run; zero means no runner deadline (context still applies).
	Timeout time.Duration
	// MaxOutput bounds each captured stream in bytes; <=0 selects the default.
	MaxOutput int64
	// StartGuard optionally coordinates the actual spawn with a shared
	// launch fence. It must either call start once or return an error.
	StartGuard func(start func() error) error
	// OnStart observes the owned group leader before waiting for the child.
	// Like the stream callbacks, it must return promptly.
	OnStart func(pid int)
	// OnStdout receives stdout chunks as they arrive; may be nil.
	// It must return quickly and never block.
	OnStdout func([]byte)
	// OnStderr receives stderr chunks as they arrive; may be nil.
	// It must return quickly and never block.
	OnStderr func([]byte)
}

// Result is the observable evidence for one invocation.
type Result struct {
	Started   bool
	Pid       int
	Exited    bool
	ExitCode  int // valid when Exited; -1 for signaled or unknown status
	Signaled  bool
	Signal    string // terminating signal name when Signaled
	TimedOut  bool
	Cancelled bool
	TermSent  bool
	// KillSent records that the escalation KILL was issued and accepted
	// by the kernel. Whether a zombie-only group reports accepted or
	// already gone is platform-specific (Darwin reports ESRCH, Linux
	// reports success), so callers must not read TERM sufficiency from
	// this flag; the cleanup verdict carries the handoff decision.
	KillSent        bool
	Duration        time.Duration
	Stdout          []byte
	Stderr          []byte
	StdoutTruncated bool
	StderrTruncated bool
	StdoutTotal     int64
	StderrTotal     int64
	Cleanup         Cleanup
	CleanupDetail   string // reason and bounded diagnostics; never carries environment values
	LaunchError     string // set when Started is false; never carries env values
}

// SafeHandoff reports whether the caller may start another process.
func (r Result) SafeHandoff() bool {
	return r.Started && r.Cleanup == CleanupConfirmed
}

// Runner serializes managed invocations and fences itself on uncertainty.
type Runner struct {
	mu          sync.Mutex
	active      bool
	fenced      bool
	fenceDetail string
}

// New returns an idle runner.
func New() *Runner {
	return &Runner{}
}

// Fenced reports whether a previous invocation left cleanup unconfirmed.
func (r *Runner) Fenced() bool {
	_, fenced := r.FenceDetail()
	return fenced
}

// FenceDetail returns the cleanup detail that established the execution fence.
func (r *Runner) FenceDetail() (detail string, fenced bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.fenceDetail, r.fenced
}

// Run starts one child, waits for it under the context and Spec timeout,
// cancels through the owned process group when needed, and returns evidence
// describing whether another process may start. It returns ErrBusy without
// spawning when another invocation is active, and ErrFenced after an earlier
// uncertain cleanup. All other outcomes, including launch failures, arrive
// in Result with a nil error.
func (r *Runner) Run(ctx context.Context, spec Spec) (res Result, err error) {
	if ctx == nil {
		ctx = context.Background()
	}
	r.mu.Lock()
	if r.fenced {
		detail := r.fenceDetail
		r.mu.Unlock()
		return Result{}, fmt.Errorf("%w: %s", ErrFenced, detail)
	}
	if r.active {
		r.mu.Unlock()
		return Result{}, ErrBusy
	}
	r.active = true
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		r.active = false
		if res.Cleanup == CleanupUncertain && !r.fenced {
			r.fenced = true
			r.fenceDetail = res.CleanupDetail
		}
		r.mu.Unlock()
	}()

	maxOut := spec.MaxOutput
	if maxOut <= 0 {
		maxOut = defaultMaxOutput
	}
	if msg, bad := checkSpec(spec, maxOut); bad {
		res.LaunchError = msg
		return res, nil
	}
	if cerr := ctx.Err(); cerr != nil {
		res.Cancelled = true
		if cerr == context.DeadlineExceeded {
			res.TimedOut = true
		}
		res.LaunchError = "process: context done before launch"
		return res, nil
	}

	return r.invoke(ctx, spec, maxOut)
}

// exitWatch reports leader exit without reaping it, preserving the group
// identity for later signals. newExitWatch is platform-specific: it
// returns exitedAtStart=true when the leader already exited, in which
// case the exit counts as observed and no watcher is returned.
type exitWatch interface {
	// exited reports whether the leader has exited, waiting up to timeout.
	exited(timeout time.Duration) bool
	close()
}

// invocation tracks one managed child. Signals are sent only by the
// driving goroutine and only before reap: the unreaped leader pins the
// group identity, so every signal addresses owned descendants.
type invocation struct {
	cmd          *exec.Cmd
	pgid         int
	reaped       bool
	waitErr      error
	exitObserved bool
	drained      bool
	exitCh       chan struct{}
	pumpDone     chan struct{}
	tick         *time.Ticker
}

func (in *invocation) progressDone() bool {
	return in.exitObserved && in.drained
}

func (in *invocation) noteExit() {
	in.exitObserved = true
}

// reap collects the leader exactly once. It must run only after the
// final group signal; until then the unreaped leader pins the group
// identity for safe signalling.
func (in *invocation) reap() {
	if !in.reaped {
		in.reaped = true
		in.waitErr = in.cmd.Wait()
	}
}

// reapBefore reaps the leader, waiting at most until the deadline. It
// reports whether the reap was confirmed; a late reap still completes in
// the background without further signals, and the caller must fence when
// confirmation is missing at expiry.
func (in *invocation) reapBefore(deadline time.Time) bool {
	if in.reaped {
		return true
	}
	done := make(chan struct{})
	go func() {
		in.reap()
		close(done)
	}()
	if remaining := time.Until(deadline); remaining > 0 {
		select {
		case <-done:
			return true
		case <-time.After(remaining):
			return false
		}
	}
	select {
	case <-done:
		return true
	default:
		return false
	}
}

// invoke drives the full lifecycle: natural settle, managed cancellation,
// a single reap after the final group signal, and the cleanup verdict.
func (r *Runner) invoke(ctx context.Context, spec Spec, maxOut int64) (res Result, err error) {
	var group groupCheck
	defer func() {
		if res.Cleanup == CleanupUncertain {
			// The cleanup decision is final and the runner is still busy.
			// A later snapshot is diagnostic only, even if the group is gone.
			res.CleanupDetail += group.diagnostics(res.Pid)
		}
	}()
	start := time.Now()

	var timeoutCh <-chan time.Time
	if spec.Timeout > 0 {
		timer := time.NewTimer(spec.Timeout)
		defer timer.Stop()
		timeoutCh = timer.C
	}

	stdoutR, stdoutW, err := os.Pipe()
	if err != nil {
		res.LaunchError = "process: cannot create stdout pipe"
		return res, nil
	}
	defer stdoutR.Close()
	stderrR, stderrW, err := os.Pipe()
	if err != nil {
		stdoutW.Close()
		res.LaunchError = "process: cannot create stderr pipe"
		return res, nil
	}
	defer stderrR.Close()

	cmd := exec.Command(spec.Path, spec.Args...)
	cmd.Dir = spec.Dir
	// checkSpec rejects a nil environment; the non-nil empty base keeps
	// an explicitly empty environment empty for exec.
	cmd.Env = append([]string{}, spec.Env...)
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	// Own a fresh group so signals reach exactly our descendants.
	setGroupAttr(cmd)
	var stdinR, stdinW *os.File
	if len(spec.Stdin) > 0 {
		stdinR, stdinW, err = os.Pipe()
		if err != nil {
			stdoutW.Close()
			stderrW.Close()
			res.LaunchError = "process: cannot create stdin pipe"
			return res, nil
		}
		cmd.Stdin = stdinR
	} else if spec.StdinFile != nil {
		cmd.Stdin = spec.StdinFile
	}
	startChild := func() error {
		if err := ctx.Err(); err != nil {
			res.Cancelled, res.TimedOut = true, err == context.DeadlineExceeded
			return err
		}
		select {
		case <-timeoutCh:
			res.Cancelled, res.TimedOut = true, true
			return context.DeadlineExceeded
		default:
			return cmd.Start()
		}
	}
	var startErr error
	if spec.StartGuard == nil {
		startErr = startChild()
	} else {
		startErr = spec.StartGuard(startChild)
	}
	// Close only the runner's pipe endpoints. The child has its own stdin
	// descriptor after start, and the caller retains any supplied file.
	stdoutW.Close()
	stderrW.Close()
	if stdinR != nil {
		stdinR.Close()
	}
	if startErr != nil {
		if stdinW != nil {
			stdinW.Close()
		}
		res.LaunchError = "process: launch failed: " + shortErr(startErr)
		return res, nil
	}

	in := &invocation{
		cmd:      cmd,
		pgid:     cmd.Process.Pid,
		exitCh:   make(chan struct{}, 1),
		pumpDone: make(chan struct{}),
		tick:     time.NewTicker(groupPollInterval),
	}
	defer in.tick.Stop()
	res.Started = true
	res.Pid = in.pgid
	if spec.OnStart != nil {
		spec.OnStart(res.Pid)
	}
	outCap := &streamCapture{limit: maxOut}
	errCap := &streamCapture{limit: maxOut}
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		pumpStream(stdoutR, maxOut, spec.OnStdout, outCap)
	}()
	go func() {
		defer wg.Done()
		pumpStream(stderrR, maxOut, spec.OnStderr, errCap)
	}()
	go func() {
		wg.Wait()
		close(in.pumpDone)
	}()
	if stdinW != nil {
		// Best effort: a child that exits early makes the write fail and
		// ends this goroutine; the pipe dies with the group on cancel.
		go func() {
			_, _ = stdinW.Write(spec.Stdin)
			_ = stdinW.Close()
		}()
	}

	// Observe leader exit without reaping it, so the group identity
	// stays pinned for later signals. A leader that already exited
	// still pins its PID as our unreaped zombie.
	watcher, exitedAtStart, werr := newExitWatch(in.pgid)
	if werr != nil {
		// Coordination is impossible without releasing the identity:
		// reap under a bound (no signal is ever sent afterwards) and
		// fence. A late reap still completes in the background.
		_ = in.reapBefore(time.Now().Add(settleGrace))
		res.Duration = time.Since(start)
		setUncertain(&res, "cannot observe leader exit")
		return res, nil
	}
	stopWatch := make(chan struct{})
	var stopOnce sync.Once
	stopWatcher := func() {
		stopOnce.Do(func() {
			close(stopWatch)
			if watcher != nil {
				watcher.close()
			}
		})
	}
	defer stopWatcher()
	go func() {
		if exitedAtStart {
			select {
			case in.exitCh <- struct{}{}:
			default:
			}
			return
		}
		for {
			if watcher.exited(exitPollInterval) {
				select {
				case in.exitCh <- struct{}{}:
				default:
				}
				return
			}
			select {
			case <-stopWatch:
				return
			default:
			}
		}
	}()

	// Natural settle: the leader exits and output drains. Group absence
	// cannot be probed yet: the unreaped leader pins the group, so the
	// probe reads alive until the single reap below. The deadline stays
	// armed until the invocation settles: a win there enters managed
	// cancellation below.
	var cancelled, timedOut bool
	var drainBound time.Time
	// Consume each notification once: selecting a closed channel would
	// otherwise spin here and disable the deadline below.
	exitWait := in.exitCh
	drainWait := in.pumpDone
naturalLoop:
	for {
		if in.progressDone() {
			break
		}
		if !drainBound.IsZero() && !time.Now().Before(drainBound) {
			break
		}
		// Prefer exit and drain progress over cancellation when both
		// are already available.
		select {
		case <-exitWait:
			in.noteExit()
			drainBound = time.Now().Add(settleGrace)
			exitWait = nil
			continue
		case <-drainWait:
			in.drained = true
			drainWait = nil
			continue
		default:
		}
		select {
		case <-exitWait:
			in.noteExit()
			drainBound = time.Now().Add(settleGrace)
			exitWait = nil
		case <-drainWait:
			in.drained = true
			drainWait = nil
		case <-in.tick.C:
		case <-ctx.Done():
			cancelled = true
			timedOut = ctx.Err() == context.DeadlineExceeded
			break naturalLoop
		case <-timeoutCh:
			cancelled = true
			timedOut = true
			break naturalLoop
		}
	}

	if cancelled {
		res.Cancelled = true
		res.TimedOut = timedOut
		// The leader is unreaped, so the group identity is pinned and
		// this signal addresses only owned descendants.
		res.TermSent = signalTerm(in.pgid)
		// The grace is fixed and unconditional: stream completion is not
		// evidence of process termination, so a closed drain must not
		// cut short a handler that is still terminating normally. TERM
		// sufficiency is unverifiable while the zombie pins the group,
		// so the escalation below is conservative and unconditional.
		time.Sleep(termGrace)
		// Still under the pinned identity: escalate.
		res.KillSent = signalKill(in.pgid)
		// One absolute bound shared by exit observation, reaping,
		// stream shutdown and group absence.
		killDeadline := time.Now().Add(settleGrace)
		exitWait = in.exitCh
		drainWait = in.pumpDone
		for !in.progressDone() && time.Now().Before(killDeadline) {
			select {
			case <-exitWait:
				in.noteExit()
				exitWait = nil
			case <-drainWait:
				in.drained = true
				drainWait = nil
			case <-in.tick.C:
			case <-time.After(time.Until(killDeadline)):
			}
		}
		// Reap under the same bound. A late reap still completes in the
		// background without further signals; anything unconfirmed at
		// expiry fences the runner.
		if !in.reapBefore(killDeadline) {
			outData, outTotal, outTrunc, _ := outCap.snapshot()
			errData, errTotal, errTrunc, _ := errCap.snapshot()
			res.Stdout, res.StdoutTotal, res.StdoutTruncated = outData, outTotal, outTrunc
			res.Stderr, res.StderrTotal, res.StderrTruncated = errData, errTotal, errTrunc
			res.ExitCode = -1
			res.Duration = time.Since(start)
			setUncertain(&res, "leader reap unconfirmed")
			return res, nil
		}
		in.exitObserved = true
		// Bound stream shutdown: close the owned read ends when the
		// drain is still incomplete, then take synchronized snapshots
		// that stay safe even if a pump or observer has not settled.
		drainedCleanly := closedChan(in.pumpDone)
		if !drainedCleanly {
			stdoutR.Close()
			stderrR.Close()
		}
		outData, outTotal, outTrunc, outFailed := outCap.snapshot()
		errData, errTotal, errTrunc, errFailed := errCap.snapshot()
		res.Stdout, res.StdoutTotal, res.StdoutTruncated = outData, outTotal, outTrunc
		res.Stderr, res.StderrTotal, res.StderrTruncated = errData, errTotal, errTrunc

		decodeExit(in.waitErr, &res)
		res.Duration = time.Since(start)
		// The zombie is gone after the reap, so this probe is accurate.
		// It shares the original post-KILL deadline and never signals.
		group = awaitAbsent(in.pgid, killDeadline)
		switch {
		case !drainedCleanly:
			// The abort closed the read ends, so capture errors from
			// that close carry no signal; the drain itself is the verdict.
			setUncertain(&res, "output drain timed out")
		case (outFailed || errFailed) && drainedCleanly:
			setUncertain(&res, "output capture failed")
		case !group.confirmed:
			setUncertain(&res, "process group has survivors")
		default:
			res.Cleanup = CleanupConfirmed
			if res.KillSent {
				res.CleanupDetail = "process group empty after KILL"
			} else {
				res.CleanupDetail = "process group empty after cancel"
			}
		}
		return res, nil
	}

	// Natural completion: no signal was or will be sent, so reap now and
	// probe the group accurately below. The leader already exited, so the
	// reap returns promptly.
	in.reap()
	in.exitObserved = true
	// Bound stream shutdown: close the owned read ends when the drain is
	// still incomplete, then take synchronized snapshots that stay safe
	// even if a pump or observer has not settled.
	drainedCleanly := closedChan(in.pumpDone)
	if !drainedCleanly {
		stdoutR.Close()
		stderrR.Close()
	}
	outData, outTotal, outTrunc, outFailed := outCap.snapshot()
	errData, errTotal, errTrunc, errFailed := errCap.snapshot()
	res.Stdout, res.StdoutTotal, res.StdoutTruncated = outData, outTotal, outTrunc
	res.Stderr, res.StderrTotal, res.StderrTruncated = errData, errTotal, errTrunc

	decodeExit(in.waitErr, &res)
	res.Duration = time.Since(start)
	// The zombie is gone after the reap, so this probe is accurate.
	// It shares the natural settle deadline and never signals.
	group = awaitAbsent(in.pgid, drainBound)
	switch {
	case !in.exitObserved:
		setUncertain(&res, "leader exit unconfirmed")
	case !drainedCleanly:
		// The abort closed the read ends, so capture errors from that
		// close carry no signal; the drain itself is the verdict.
		setUncertain(&res, "output drain timed out")
	case (outFailed || errFailed) && drainedCleanly:
		setUncertain(&res, "output capture failed")
	case !group.confirmed:
		setUncertain(&res, "process group has survivors")
	default:
		res.Cleanup = CleanupConfirmed
		res.CleanupDetail = "process group empty"
		if res.Cancelled {
			if res.KillSent {
				res.CleanupDetail = "process group empty after KILL"
			} else {
				res.CleanupDetail = "process group empty after cancel"
			}
		}
	}
	return res, nil
}

const groupAbsent = "absent (ESRCH)"

type groupCheck struct {
	confirmed bool
	lastProbe string
}

// awaitAbsent polls for an empty owned group until the absolute deadline.
// It runs after the single reap so the leader's zombie cannot skew the
// probe. The caller passes the phase deadline itself.
// The deadline is checked both before and after the probe: absence first
// observed at or after expiry must not confirm cleanup.
func awaitAbsent(pgid int, deadline time.Time) groupCheck {
	var check groupCheck
	for time.Now().Before(deadline) {
		check.lastProbe = probeGroup(pgid)
		if check.lastProbe == groupAbsent {
			check.confirmed = time.Now().Before(deadline)
			break
		}
		time.Sleep(groupPollInterval)
	}
	return check
}

func closedChan(ch chan struct{}) bool {
	select {
	case <-ch:
		return true
	default:
		return false
	}
}

// checkSpec rejects invalid specs before spawn; messages name keys only.
func checkSpec(spec Spec, maxOut int64) (string, bool) {
	if spec.Env == nil {
		return "process: child environment must be explicit", true
	}
	if spec.StdinFile != nil && spec.Stdin != nil {
		return "process: stdin pipe and stdin bytes are mutually exclusive", true
	}
	if spec.Path == "" {
		return "process: executable path is empty", true
	}
	if strings.Contains(spec.Path, "\x00") {
		return "process: executable path must not contain NUL", true
	}
	if !filepath.IsAbs(spec.Path) {
		return "process: executable path must be absolute", true
	}
	if spec.Dir == "" {
		return "process: working directory is empty", true
	}
	if fi, err := os.Stat(spec.Dir); err != nil || !fi.IsDir() {
		return "process: working directory is not a directory", true
	}
	if spec.Timeout < 0 {
		return "process: timeout must not be negative", true
	}
	if maxOut <= 0 {
		return "process: output bound must be positive", true
	}
	for _, a := range spec.Args {
		if strings.Contains(a, "\x00") {
			return "process: argv must not contain NUL", true
		}
	}
	for _, kv := range spec.Env {
		i := strings.Index(kv, "=")
		if i <= 0 {
			return "process: child env entry must be KEY=VALUE", true
		}
		key := kv[:i]
		if !envKeyRe.MatchString(key) {
			return "process: invalid child env key", true
		}
		if strings.Contains(kv[i+1:], "\x00") {
			return "process: child env value for " + key + " must not contain NUL", true
		}
	}
	return "", false
}

// streamCapture collects one stream up to a byte cap while counting every
// byte. All fields are guarded by mu so snapshots stay race-free even
// when a descendant writes after the drain bound.
type streamCapture struct {
	mu        sync.Mutex
	data      []byte
	total     int64
	truncated bool
	failed    bool
	limit     int64
}

// pumpStream drains one pipe, keeping the first maxOut bytes and
// discarding the rest so a flooding child never blocks. Every chunk also
// goes to sink. It returns on EOF or read error.
func pumpStream(r *os.File, maxOut int64, sink func([]byte), cap *streamCapture) {
	buf := make([]byte, 32<<10)
	for {
		n, rerr := r.Read(buf)
		if n > 0 {
			cp := make([]byte, n)
			copy(cp, buf[:n])
			cap.mu.Lock()
			cap.total += int64(n)
			if kept := int64(len(cap.data)); kept < maxOut {
				if room := maxOut - kept; int64(n) > room {
					cap.data = append(cap.data, buf[:room]...)
					cap.truncated = true
				} else {
					cap.data = append(cap.data, buf[:n]...)
				}
			} else {
				cap.truncated = true
			}
			cap.mu.Unlock()
			if sink != nil {
				sink(cp)
			}
		}
		if rerr != nil {
			cap.mu.Lock()
			if !errors.Is(rerr, io.EOF) {
				cap.failed = true
			}
			cap.mu.Unlock()
			return
		}
	}
}

// snapshot copies the captured state under the capture lock so result
// collection never races a late descendant write.
func (c *streamCapture) snapshot() (data []byte, total int64, truncated, failed bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]byte(nil), c.data...), c.total, c.truncated, c.failed
}

func setUncertain(res *Result, detail string) {
	res.Cleanup = CleanupUncertain
	res.CleanupDetail = detail
}

func decodeExit(werr error, res *Result) {
	if werr == nil {
		res.Exited = true
		res.ExitCode = 0
		return
	}
	var ee *exec.ExitError
	if errors.As(werr, &ee) {
		res.Exited = true
		res.ExitCode = ee.ExitCode()
		if sig, ok := exitSignal(ee.ProcessState); ok {
			res.Signaled = true
			res.Signal = sig
		}
		return
	}
	res.Exited = false
	res.ExitCode = -1
}

func shortErr(err error) string {
	s := err.Error()
	if len(s) > 160 {
		s = s[:160]
	}
	return s
}

var envKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// baselineKeys are always considered from the parent environment.
var baselineKeys = []string{"PATH", "HOME", "TMPDIR", "LANG", "LC_ALL"}

// BuildEnv constructs a fresh child environment: the approved baseline plus
// explicitly inherited keys from parent, then the child's own overrides.
// Keys are validated and PATH components must be absolute; error messages
// name keys only and never render values, so secrets stay out of diagnostics.
// The parent slice is never modified.
func BuildEnv(parent []string, inherit []string, overrides map[string]string) ([]string, error) {
	pm := make(map[string]string, len(parent))
	for _, kv := range parent {
		if i := strings.Index(kv, "="); i > 0 {
			pm[kv[:i]] = kv[i+1:]
		}
	}
	for _, k := range inherit {
		if !envKeyRe.MatchString(k) {
			return nil, fmt.Errorf("process: invalid inherit key %q", k)
		}
	}
	for k, v := range overrides {
		if !envKeyRe.MatchString(k) {
			return nil, fmt.Errorf("process: invalid env key %q", k)
		}
		if strings.Contains(v, "\x00") {
			return nil, fmt.Errorf("process: env value for %s must not contain NUL", k)
		}
	}
	out := make(map[string]string)
	for _, k := range baselineKeys {
		if v, ok := pm[k]; ok {
			if strings.Contains(v, "\x00") {
				return nil, fmt.Errorf("process: inherited %s must not contain NUL", k)
			}
			out[k] = v
		}
	}
	for _, k := range inherit {
		if _, ok := out[k]; ok {
			continue
		}
		if v, ok := pm[k]; ok {
			if strings.Contains(v, "\x00") {
				return nil, fmt.Errorf("process: inherited %s must not contain NUL", k)
			}
			out[k] = v
		}
	}
	for k, v := range overrides {
		out[k] = v
	}
	final, ok := out["PATH"]
	if !ok || final == "" {
		return nil, fmt.Errorf("process: PATH must not be empty")
	}
	if strings.Contains(final, "\x00") {
		return nil, fmt.Errorf("process: PATH must not contain NUL")
	}
	for _, part := range strings.Split(final, ":") {
		if part == "" {
			return nil, fmt.Errorf("process: PATH must not contain empty components")
		}
		if !filepath.IsAbs(part) {
			return nil, fmt.Errorf("process: PATH must contain only absolute components")
		}
	}
	keys := make([]string, 0, len(out))
	for k := range out {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	env := make([]string, 0, len(keys))
	for _, k := range keys {
		env = append(env, k+"="+out[k])
	}
	return env, nil
}
