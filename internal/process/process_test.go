package process

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestProcessGroupSignalHelper is launched as a child by the lifecycle test.
// Its marker is written only after signal.Notify has subscribed to SIGTERM.
func TestProcessGroupSignalHelper(t *testing.T) {
	if os.Getenv("DOIT_PROCESS_SIGNAL_HELPER") != "1" {
		return
	}
	_ = syscall.Close(1)
	_ = syscall.Close(2)
	term := make(chan os.Signal, 1)
	signal.Notify(term, syscall.SIGTERM)
	dir := os.Getenv("DOIT_PROCESS_SIGNAL_DIR")
	if err := os.WriteFile(filepath.Join(dir, "ready"), []byte("ready\n"), 0o600); err != nil {
		os.Exit(3)
	}
	<-term
	time.Sleep(400 * time.Millisecond)
	if err := os.WriteFile(filepath.Join(dir, "clean"), []byte("cleaned\n"), 0o600); err != nil {
		os.Exit(4)
	}
	os.Exit(0)
}

func writeScript(t *testing.T, name, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), name)
	if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return p
}

func lookPath(t *testing.T, name string) string {
	t.Helper()
	p, err := exec.LookPath(name)
	if err != nil {
		t.Skipf("%s not available: %v", name, err)
	}
	abs, err := filepath.EvalSymlinks(p)
	if err != nil {
		abs = p
	}
	if !filepath.IsAbs(abs) {
		// LookPath may return a bare name when found via relative PATH entry.
		cwd, cerr := os.Getwd()
		if cerr != nil {
			t.Fatal(cerr)
		}
		abs = filepath.Join(cwd, abs)
	}
	return abs
}

func cleanParent(t *testing.T) []string {
	t.Helper()
	parent := os.Environ()
	for i, kv := range parent {
		if strings.HasPrefix(kv, "PATH=") {
			var clean []string
			for _, p := range filepath.SplitList(strings.TrimPrefix(kv, "PATH=")) {
				if p != "" && filepath.IsAbs(p) {
					clean = append(clean, p)
				}
			}
			if len(clean) == 0 {
				t.Fatal("no absolute PATH components available")
			}
			parent[i] = "PATH=" + strings.Join(clean, ":")
		}
	}
	return parent
}

func testEnv(t *testing.T, inherit []string, overrides map[string]string) []string {
	t.Helper()
	env, err := BuildEnv(cleanParent(t), inherit, overrides)
	if err != nil {
		t.Fatalf("BuildEnv: %v", err)
	}
	return env
}

// waitFor polls cond until true or the timeout expires.
func waitFor(t *testing.T, timeout time.Duration, cond func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func TestGroupSnapshot(t *testing.T) {
	const member = " 42 100 1 S+ Sat Dec  5 15:15:11 2026 /example/path/test helper\n"
	table := " 43 200 1 S Sat Dec  5 15:15:11 2026 /example/other-group\n" +
		" 42 200 1 S invalid start time fields here /example/malformed\n" +
		strings.Repeat(member, groupSnapshotMembers+1)
	const wantMember = `pid=100 ppid=1 state=S+ start=2026-12-05T15:15:11Z exe="test helper"`
	want := strings.Repeat(wantMember+", ", groupSnapshotMembers) + "more members omitted"
	if got := formatGroupMembers(table, 42); got != want {
		t.Fatalf("group snapshot = %q, want %q", got, want)
	}
	if got := formatGroupMembers(table, 44); got != "no members observed" {
		t.Fatalf("empty snapshot = %q", got)
	}

	var output processTable
	if _, err := output.Write(make([]byte, groupSnapshotBytes)); err != nil {
		t.Fatal(err)
	}
	if _, err := output.Write([]byte("overflow")); err == nil || !output.limitReached || output.data.Len() != groupSnapshotBytes {
		t.Fatalf("output cap failed: err=%v limitReached=%v length=%d", err, output.limitReached, output.data.Len())
	}
}

func TestProcessGroupLifecycle(t *testing.T) {
	sleepBin := lookPath(t, "sleep")

	t.Run("normal exit and competing launch", func(t *testing.T) {
		dir := t.TempDir()
		r := New()
		started := make(chan Result, 1)
		script := writeScript(t, "hold.sh", "#!/bin/sh\necho ready\nsleep 30\n")
		var mu sync.Mutex
		var sawReady bool
		spec := Spec{
			Path: script,
			Dir:  dir,
			Env:  testEnv(t, nil, nil),
			OnStdout: func(b []byte) {
				if bytes.Contains(b, []byte("ready")) {
					mu.Lock()
					sawReady = true
					mu.Unlock()
				}
			},
		}
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		go func() {
			res, err := r.Run(ctx, spec)
			if err != nil {
				t.Errorf("background Run: %v", err)
				started <- Result{}
				return
			}
			started <- res
		}()
		waitFor(t, 10*time.Second, func() bool {
			mu.Lock()
			defer mu.Unlock()
			return sawReady
		}, "child readiness")

		// A competing launch during an active invocation must not start.
		if _, err := r.Run(context.Background(), Spec{Path: script, Dir: dir, Env: testEnv(t, nil, nil)}); !errors.Is(err, ErrBusy) {
			t.Fatalf("competing launch: got %v, want ErrBusy", err)
		}
		cancel()
		var res Result
		select {
		case res = <-started:
		case <-time.After(15 * time.Second):
			t.Fatal("background run did not settle after cancel")
		}
		if !res.Started || !res.Cancelled || !res.TermSent {
			t.Fatalf("cancel outcome: %+v", res)
		}
		if !res.SafeHandoff() || res.Cleanup != CleanupConfirmed {
			t.Fatalf("expected confirmed cleanup, got %+v", res)
		}

		// A quick normally exiting process reports status and confirmed cleanup.
		echo := writeScript(t, "ok.sh", "#!/bin/sh\nexit 3\n")
		res, err := r.Run(context.Background(), Spec{Path: echo, Dir: dir, Env: testEnv(t, nil, nil)})
		if err != nil {
			t.Fatal(err)
		}
		if !res.Exited || res.ExitCode != 3 {
			t.Fatalf("exit status: %+v", res)
		}
		if !res.SafeHandoff() {
			t.Fatalf("expected safe handoff, got %+v", res)
		}
	})

	t.Run("timeout escalates TERM to KILL", func(t *testing.T) {
		dir := t.TempDir()
		// Ignores TERM and holds the stdout pipe open in a grandchild.
		script := writeScript(t, "ignore.sh", "#!/bin/sh\ntrap '' TERM\nsleep 30 &\necho ready\nwait\n")
		var mu sync.Mutex
		var sawReady bool
		r := New()
		start := time.Now()
		res, err := r.Run(context.Background(), Spec{
			Path:    script,
			Dir:     dir,
			Env:     testEnv(t, nil, nil),
			Timeout: 300 * time.Millisecond,
			OnStdout: func(b []byte) {
				if bytes.Contains(b, []byte("ready")) {
					mu.Lock()
					sawReady = true
					mu.Unlock()
				}
			},
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		mu.Lock()
		ready := sawReady
		mu.Unlock()
		if !ready {
			t.Fatal("never observed readiness output")
		}
		if !res.TimedOut || !res.TermSent || !res.KillSent {
			t.Fatalf("escalation: %+v", res)
		}
		if !res.SafeHandoff() {
			t.Fatalf("expected safe handoff after KILL, got %+v", res)
		}
		// Enforcement plus drain must finish within bounded time.
		if elapsed > 15*time.Second {
			t.Fatalf("run took too long: %v", elapsed)
		}
		if elapsed < 1500*time.Millisecond {
			t.Fatalf("KILL arrived before the TERM grace elapsed: %v", elapsed)
		}
	})

	t.Run("deadline cancels a plain sleeper", func(t *testing.T) {
		dir := t.TempDir()
		r := New()
		start := time.Now()
		res, err := r.Run(context.Background(), Spec{
			Path:    sleepBin,
			Args:    []string{"30"},
			Dir:     dir,
			Env:     testEnv(t, nil, nil),
			Timeout: 300 * time.Millisecond,
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		// The escalation KILL below is issued unconditionally after the
		// grace; whether a zombie-only group reports it as accepted is
		// platform-specific, so only TERM delivery is asserted here.
		if !res.TimedOut || !res.TermSent {
			t.Fatalf("cancel must TERM: %+v", res)
		}
		if !res.SafeHandoff() {
			t.Fatalf("expected safe handoff, got %+v", res)
		}
		if elapsed > 10*time.Second {
			t.Fatalf("run took too long: %v", elapsed)
		}
	})

	t.Run("drain completion keeps the deadline armed", func(t *testing.T) {
		dir := t.TempDir()
		// The leader closes stdio at once, completing the drain while it
		// still sleeps. A closed drain channel must not spin the settle
		// loop past the deadline.
		script := writeScript(t, "early_eof.sh", "#!/bin/sh\nexec 1>&- 2>&-\nsleep 2\n")
		r := New()
		start := time.Now()
		res, err := r.Run(context.Background(), Spec{
			Path: script, Dir: dir,
			Env: testEnv(t, nil, nil), Timeout: 150 * time.Millisecond,
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		if !res.TimedOut {
			t.Fatalf("deadline must win while the leader sleeps: %+v", res)
		}
		if !res.SafeHandoff() {
			t.Fatalf("expected safe handoff, got %+v", res)
		}
		if elapsed > 6*time.Second {
			t.Fatalf("cleanup exceeded its bound: %v", elapsed)
		}
	})

	t.Run("TERM grace survives closed streams", func(t *testing.T) {
		dir := t.TempDir()
		// The leader closes stdio at once, so the drain completes
		// immediately, then handles TERM with a 400ms cleanup that
		// records itself. Cutting the grace short would KILL the
		// handler mid-cleanup. The Go helper closes its streams and
		// signals readiness only after subscribing to TERM.
		r := New()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		type runOut struct {
			res Result
			err error
		}
		done := make(chan runOut, 1)
		go func() {
			res, err := r.Run(ctx, Spec{
				Path: os.Args[0], Args: []string{"-test.run=^TestProcessGroupSignalHelper$"}, Dir: dir,
				Env: testEnv(t, nil, map[string]string{
					"DOIT_PROCESS_SIGNAL_HELPER": "1", "DOIT_PROCESS_SIGNAL_DIR": dir,
					"GORACE": "atexit_sleep_ms=0",
				}),
			})
			done <- runOut{res: res, err: err}
		}()
		// Synchronize on confirmed TERM subscription via the ready marker.
		waitFor(t, 10*time.Second, func() bool {
			b, err := os.ReadFile(filepath.Join(dir, "ready"))
			return err == nil && string(b) == "ready\n"
		}, "trap installation")
		// Streams were closed before the trap was installed, so the
		// drain is already complete here; cancellation now must still
		// honor the full TERM grace.
		start := time.Now()
		cancel()
		var out runOut
		select {
		case out = <-done:
		case <-time.After(15 * time.Second):
			t.Fatal("background run did not settle after cancel")
		}
		elapsed := time.Since(start)
		res, err := out.res, out.err
		if err != nil {
			t.Fatal(err)
		}
		if res.TimedOut {
			t.Fatalf("cancel must not report timeout: %+v", res)
		}
		if !res.Cancelled {
			t.Fatalf("cancel must be reported: %+v", res)
		}
		if !res.TermSent {
			t.Fatalf("cancel must TERM: %+v", res)
		}
		if res.Signaled || res.ExitCode != 0 {
			t.Fatalf("handler must exit normally, not by signal: %+v", res)
		}
		clean, cerr := os.ReadFile(filepath.Join(dir, "clean"))
		if cerr != nil || string(clean) != "cleaned\n" {
			t.Fatalf("handler cleanup interrupted: content=%q err=%v", clean, cerr)
		}
		if !res.SafeHandoff() {
			t.Fatalf("expected safe handoff, got %+v", res)
		}
		if elapsed < 2*time.Second {
			t.Fatalf("TERM grace bypassed by closed streams: %v", elapsed)
		}
		if elapsed > 8*time.Second {
			t.Fatalf("cleanup exceeded its bound: %v", elapsed)
		}
	})

	t.Run("leader exits during start observation", func(t *testing.T) {
		dir := t.TempDir()
		script := writeScript(t, "instant-exit.sh", "#!/bin/sh\nexit 0\n")
		r := New()
		observed := false
		res, err := r.Run(context.Background(), Spec{
			Path: script, Dir: dir, Env: testEnv(t, nil, nil), Timeout: 5 * time.Second,
			OnStart: func(pid int) {
				watch, exited, err := newExitWatch(pid)
				if err != nil {
					t.Errorf("observe start: %v", err)
					return
				}
				if watch != nil {
					defer watch.close()
					exited = watch.exited(2 * time.Second)
				}
				observed = exited
			},
		})
		if err != nil || !observed || !res.Exited || res.ExitCode != 0 || !res.SafeHandoff() {
			t.Fatalf("exit during start callback did not settle: observed=%t result=%+v err=%v", observed, res, err)
		}
	})

	t.Run("deadline stays active while the drain is held", func(t *testing.T) {
		dir := t.TempDir()
		ready := filepath.Join(dir, "ready")
		// The leader exits at once while a same-group descendant holds
		// stdout open past the deadline. The deadline must still win
		// instead of reporting a clean natural exit. The descendant
		// dies on TERM, so the follow-up KILL reports nothing left.
		script := writeScript(t, "early.sh", "#!/bin/sh\n( echo ok > \"$1\"; sleep 30 ) &\nwhile [ ! -f \"$1\" ]; do sleep 0.05; done\nexit 0\n")
		r := New()
		start := time.Now()
		res, err := r.Run(context.Background(), Spec{
			Path: script, Args: []string{ready}, Dir: dir,
			Env: testEnv(t, nil, nil), Timeout: 400 * time.Millisecond,
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		if !res.TimedOut {
			t.Fatalf("deadline must win during drain: %+v", res)
		}
		// KILL acceptance on a zombie-only group is platform-specific,
		// so only TERM delivery is asserted here.
		if !res.TermSent {
			t.Fatalf("cancel must TERM: %+v", res)
		}
		if !res.SafeHandoff() {
			t.Fatalf("expected safe handoff, got %+v", res)
		}
		if elapsed > 6*time.Second {
			t.Fatalf("cleanup exceeded one post-KILL bound: %v", elapsed)
		}
	})

	t.Run("reap honors the absolute bound", func(t *testing.T) {
		dir := t.TempDir()
		// An exited child reaps within the bound.
		quick := exec.Command(writeScript(t, "ok.sh", "#!/bin/sh\nexit 0\n"))
		quick.Dir = dir
		quick.Env = testEnv(t, nil, nil)
		if err := quick.Start(); err != nil {
			t.Fatal(err)
		}
		done := &invocation{cmd: quick, pgid: quick.Process.Pid}
		if !done.reapBefore(time.Now().Add(5 * time.Second)) {
			t.Fatalf("reap of an exited child unconfirmed")
		}
		// A live child with an expired bound reports unconfirmed
		// without hanging; the background reap still finishes.
		linger := exec.Command(sleepBin, "30")
		linger.Dir = dir
		linger.Env = testEnv(t, nil, nil)
		if err := linger.Start(); err != nil {
			t.Fatal(err)
		}
		live := &invocation{cmd: linger, pgid: linger.Process.Pid}
		if live.reapBefore(time.Now().Add(-time.Second)) {
			_ = linger.Process.Kill()
			_, _ = linger.Process.Wait()
			t.Fatalf("reap of a live child past its bound must be unconfirmed")
		}
		_ = linger.Process.Kill()
		_, _ = linger.Process.Wait()
	})

	t.Run("deadline drain with TERM-ignoring descendant", func(t *testing.T) {
		dir := t.TempDir()
		ready := filepath.Join(dir, "ready")
		// Same as above, but the pipe holder ignores TERM: the fixed
		// grace must pass before the single bounded KILL cleanup.
		script := writeScript(t, "early_ignore.sh", "#!/bin/sh\n( trap '' TERM; echo ok > \"$1\"; sleep 30 ) &\nwhile [ ! -f \"$1\" ]; do sleep 0.05; done\nexit 0\n")
		r := New()
		start := time.Now()
		res, err := r.Run(context.Background(), Spec{
			Path: script, Args: []string{ready}, Dir: dir,
			Env: testEnv(t, nil, nil), Timeout: 400 * time.Millisecond,
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		if !res.TimedOut {
			t.Fatalf("deadline must win during drain: %+v", res)
		}
		if !res.TermSent || !res.KillSent {
			t.Fatalf("cancel must TERM then KILL: %+v", res)
		}
		if !res.SafeHandoff() {
			t.Fatalf("expected safe handoff, got %+v", res)
		}
		if elapsed < 1500*time.Millisecond {
			t.Fatalf("KILL arrived before the TERM grace elapsed: %v", elapsed)
		}
		if elapsed > 6*time.Second {
			t.Fatalf("cleanup exceeded one post-KILL bound: %v", elapsed)
		}
	})

	t.Run("leader exit with live group is uncertain and fences", func(t *testing.T) {
		dir := t.TempDir()
		release := filepath.Join(dir, "release")
		if err := syscall.Mkfifo(release, 0o600); err != nil {
			t.Fatal(err)
		}
		control, err := os.OpenFile(release, os.O_RDWR, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer control.Close()
		defer func() { _, _ = control.WriteString("exit\n") }()
		// The descendant releases the runner's pipes and waits for the
		// test to release it, independent of cleanup and sampling timing.
		script := writeScript(t, "orphan.sh", `#!/bin/sh
/bin/sh -c 'read -r release < "$1"' helper "$1" </dev/null >/dev/null 2>&1 &
echo $!
exit 0
`)
		r := New()
		res, err := r.Run(context.Background(), Spec{Path: script, Args: []string{release}, Dir: dir, Env: testEnv(t, nil, nil)})
		if err != nil {
			t.Fatal(err)
		}
		if !res.Exited || res.ExitCode != 0 {
			t.Fatalf("leader status: %+v", res)
		}
		if res.Cleanup != CleanupUncertain || res.SafeHandoff() {
			t.Fatalf("expected explicit uncertainty, got %+v", res)
		}
		gpid, cerr := strconv.Atoi(strings.TrimSpace(string(res.Stdout)))
		if cerr != nil || gpid <= 0 {
			t.Fatalf("cannot parse grandchild pid from %q", res.Stdout)
		}
		if !strings.HasPrefix(res.CleanupDetail, "process group has survivors; final group probe: present; group snapshot: ") {
			t.Fatalf("expected the last group probe and snapshot in cleanup detail: %q", res.CleanupDetail)
		}
		member := regexp.MustCompile(`\bpid=` + strconv.Itoa(gpid) +
			` ppid=[0-9]+ state=\S+ start=\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}Z exe="sh"`)
		if !member.MatchString(res.CleanupDetail) {
			t.Fatalf("snapshot lacks metadata for descendant %d: %q", gpid, res.CleanupDetail)
		}
		// Ownership was released with the reap and no signal may follow,
		// so the survivor must still be alive here.
		if err := syscall.Kill(gpid, 0); err != nil {
			t.Fatalf("survivor should still be alive after uncertain cleanup: %v", err)
		}
		// Uncertainty bars the next launch on this runner.
		if _, err := r.Run(context.Background(), Spec{Path: script, Dir: dir, Env: testEnv(t, nil, nil)}); !errors.Is(err, ErrFenced) {
			t.Fatalf("post-uncertainty launch: got %v, want ErrFenced", err)
		}
	})

	t.Run("done context rejected before spawn", func(t *testing.T) {
		dir := t.TempDir()
		r := New()
		script := writeScript(t, "ok.sh", "#!/bin/sh\nexit 0\n")
		spec := Spec{Path: script, Dir: dir, Env: testEnv(t, nil, nil)}

		cancelled, stop := context.WithCancel(context.Background())
		stop()
		res, err := r.Run(cancelled, spec)
		if err != nil {
			t.Fatal(err)
		}
		if res.Started || !res.Cancelled {
			t.Fatalf("canceled context must not spawn: %+v", res)
		}
		if res.SafeHandoff() {
			t.Fatalf("rejected launch reports safe handoff")
		}

		expired, stopExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
		defer stopExpired()
		res, err = r.Run(expired, spec)
		if err != nil {
			t.Fatal(err)
		}
		if res.Started || !res.TimedOut {
			t.Fatalf("expired context must not spawn: %+v", res)
		}

		// A rejected pre-done context leaves the runner usable.
		res, err = r.Run(context.Background(), spec)
		if err != nil {
			t.Fatal(err)
		}
		if !res.SafeHandoff() {
			t.Fatalf("runner unusable after rejection: %+v", res)
		}
	})

	t.Run("cancel escalates KILL for surviving descendant", func(t *testing.T) {
		dir := t.TempDir()
		ready := filepath.Join(dir, "ready")
		// A TERM-ignoring descendant outlives the leader but holds no
		// pipes, isolating group survival from drain behavior.
		script := writeScript(t, "mixed.sh", "#!/bin/sh\n( trap '' TERM\necho ready > \"$1\"\nsleep 30 >/dev/null 2>&1 ) &\nwhile [ ! -f \"$1\" ]; do sleep 0.05; done\nsleep 30\n")
		r := New()
		start := time.Now()
		res, err := r.Run(context.Background(), Spec{
			Path: script, Args: []string{ready}, Dir: dir,
			Env: testEnv(t, nil, nil), Timeout: 300 * time.Millisecond,
		})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		if !res.TimedOut || !res.TermSent {
			t.Fatalf("deadline not reported as timeout: %+v", res)
		}
		if !res.KillSent {
			t.Fatalf("KILL escalation missing for surviving descendant: %+v", res)
		}
		if !res.SafeHandoff() {
			t.Fatalf("expected safe handoff after KILL, got %+v", res)
		}
		if elapsed > 20*time.Second {
			t.Fatalf("escalation took too long: %v", elapsed)
		}
	})

	t.Run("late output after drain timeout", func(t *testing.T) {
		dir := t.TempDir()
		// The grandchild holds the pipe past the drain grace and keeps
		// writing; collection must stay synchronized and the outcome
		// uncertain. Under -race any unsynchronized capture access
		// fails the test binary.
		script := writeScript(t, "drip.sh", "#!/bin/sh\n( i=0; while [ $i -lt 50 ]; do echo drip-$i; sleep 0.1; i=$((i+1)); done ) &\necho $!\nexit 0\n")
		r := New()
		start := time.Now()
		res, err := r.Run(context.Background(), Spec{Path: script, Dir: dir, Env: testEnv(t, nil, nil)})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		gpid, cerr := strconv.Atoi(strings.TrimSpace(strings.SplitN(string(res.Stdout), "\n", 2)[0]))
		if cerr != nil || gpid <= 0 {
			t.Fatalf("cannot parse grandchild pid from %q", res.Stdout)
		}
		// Hygiene for the SIGPIPEd writer: it was reparented, so signal
		// and poll only.
		defer func() {
			_ = syscall.Kill(gpid, syscall.SIGKILL)
		}()
		if !res.Exited || res.ExitCode != 0 {
			t.Fatalf("leader exit misreported: %+v", res)
		}
		if res.Cleanup != CleanupUncertain || res.SafeHandoff() {
			t.Fatalf("held pipe must be uncertain, got %+v", res)
		}
		if elapsed > 20*time.Second {
			t.Fatalf("drain took too long: %v", elapsed)
		}
	})

	t.Run("absence observed after expiry cannot confirm", func(t *testing.T) {
		// A reaped group is provably empty, yet an already-expired
		// deadline must still refuse to confirm: the old ordering
		// probed absence first and returned success.
		cmd := exec.Command(sleepBin, "0")
		cmd.Dir = t.TempDir()
		cmd.Env = testEnv(t, nil, nil)
		setGroupAttr(cmd)
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		pgid := cmd.Process.Pid
		if err := cmd.Wait(); err != nil {
			t.Fatal(err)
		}
		if check := awaitAbsent(pgid, time.Now().Add(-time.Second)); check.confirmed || check.lastProbe != "" {
			t.Fatalf("expired cleanup window must prevent probing or confirming: %+v", check)
		}
		// Control: the same empty group confirms under a live deadline.
		if check := awaitAbsent(pgid, time.Now().Add(5*time.Second)); !check.confirmed || check.lastProbe != groupAbsent {
			t.Fatalf("empty group with a live deadline must confirm: %+v", check)
		}
	})

	t.Run("unrelated process survives cancel", func(t *testing.T) {
		dir := t.TempDir()
		outsider := exec.Command(sleepBin, "60")
		if err := outsider.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			_ = outsider.Process.Kill()
			_, _ = outsider.Process.Wait()
		}()
		r := New()
		res, err := r.Run(context.Background(), Spec{
			Path:    sleepBin,
			Args:    []string{"30"},
			Dir:     dir,
			Env:     testEnv(t, nil, nil),
			Timeout: 300 * time.Millisecond,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !res.SafeHandoff() {
			t.Fatalf("expected safe handoff, got %+v", res)
		}
		if err := outsider.Process.Signal(syscall.Signal(0)); err != nil {
			t.Fatalf("unrelated process died during runner cleanup: %v", err)
		}
	})
}

func TestChildIsolation(t *testing.T) {
	sleepBin := lookPath(t, "sleep")
	_ = sleepBin

	t.Run("argv cwd stdin", func(t *testing.T) {
		dir := t.TempDir()
		args := []string{"plain", "with space", "semi;colon", "$HOME", "star*star", "quote\"q", "back\\slash", "`backtick`", "(paren)", "--", "", "unicode-☃"}
		script := writeScript(t, "args.sh", "#!/bin/sh\nprintf '<%s>\\n' \"$@\"\n")
		r := New()
		res, err := r.Run(context.Background(), Spec{Path: script, Args: args, Dir: dir, Env: testEnv(t, nil, nil)})
		if err != nil {
			t.Fatal(err)
		}
		if !res.SafeHandoff() {
			t.Fatalf("expected safe handoff, got %+v", res)
		}
		var want strings.Builder
		for _, a := range args {
			want.WriteString("<" + a + ">\n")
		}
		if string(res.Stdout) != want.String() {
			t.Fatalf("argv mismatch:\ngot  %q\nwant %q", res.Stdout, want.String())
		}

		// Requested working directory.
		pwd := writeScript(t, "pwd.sh", "#!/bin/sh\npwd -P\n")
		workdir := t.TempDir()
		res, err = r.Run(context.Background(), Spec{Path: pwd, Dir: workdir, Env: testEnv(t, nil, nil)})
		if err != nil {
			t.Fatal(err)
		}
		gotDir := strings.TrimSpace(string(res.Stdout))
		wantDir, derr := filepath.EvalSymlinks(workdir)
		if derr != nil {
			t.Fatal(derr)
		}
		if gotDir != wantDir {
			t.Fatalf("cwd: got %q want %q", gotDir, wantDir)
		}

		// Exact stdin bytes, including NUL and trailing newline-free data.
		stdin := []byte("hello\x00binary\nline2-no-newline")
		res, err = r.Run(context.Background(), Spec{
			Path: lookPath(t, "cat"), Dir: dir, Env: testEnv(t, nil, nil), Stdin: stdin,
		})
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(res.Stdout, stdin) {
			t.Fatalf("stdin round-trip: got %q want %q", res.Stdout, stdin)
		}
	})

	t.Run("streams and flood", func(t *testing.T) {
		dir := t.TempDir()
		r := New()
		script := writeScript(t, "streams.sh", "#!/bin/sh\necho line-one\nsleep 0.2\necho err-one >&2\necho line-two\n")
		var mu sync.Mutex
		var outChunks, errChunks [][]byte
		res, err := r.Run(context.Background(), Spec{
			Path:     script,
			Dir:      dir,
			Env:      testEnv(t, nil, nil),
			OnStdout: func(b []byte) { mu.Lock(); outChunks = append(outChunks, b); mu.Unlock() },
			OnStderr: func(b []byte) { mu.Lock(); errChunks = append(errChunks, b); mu.Unlock() },
		})
		if err != nil {
			t.Fatal(err)
		}
		if string(res.Stdout) != "line-one\nline-two\n" {
			t.Fatalf("stdout: %q", res.Stdout)
		}
		if string(res.Stderr) != "err-one\n" {
			t.Fatalf("stderr: %q", res.Stderr)
		}
		mu.Lock()
		joinedOut := bytes.Join(outChunks, nil)
		joinedErr := bytes.Join(errChunks, nil)
		mu.Unlock()
		if !bytes.Equal(joinedOut, res.Stdout) {
			t.Fatalf("incremental stdout mismatch: %q vs %q", joinedOut, res.Stdout)
		}
		if !bytes.Equal(joinedErr, res.Stderr) {
			t.Fatalf("incremental stderr mismatch: %q vs %q", joinedErr, res.Stderr)
		}

		// Output flood on both streams: bounded capture, bounded completion.
		flood := writeScript(t, "flood.sh", "#!/bin/sh\ni=1\nwhile [ $i -le 4000 ]; do\nprintf 'out-%06d-abcdefghijklmnopqrstuvwxyz-0123456789-abcdefghijklmnopqrstuvwxyz-0123456789-abcdefghijklmnopqrstuvwxyz\\n' \"$i\"\nprintf 'err-%06d-abcdefghijklmnopqrstuvwxyz-0123456789-abcdefghijklmnopqrstuvwxyz-0123456789-abcdefghijklmnopqrstuvwxyz\\n' \"$i\" >&2\ni=$((i+1))\ndone\n")
		const capBytes = 32 << 10
		start := time.Now()
		res, err = r.Run(context.Background(), Spec{Path: flood, Dir: dir, Env: testEnv(t, nil, nil), MaxOutput: capBytes})
		elapsed := time.Since(start)
		if err != nil {
			t.Fatal(err)
		}
		if !res.Exited || res.ExitCode != 0 {
			t.Fatalf("flood exit: %+v", res)
		}
		if !res.StdoutTruncated || !res.StderrTruncated {
			t.Fatalf("flood should truncate both streams: %+v", res)
		}
		if len(res.Stdout) != capBytes || len(res.Stderr) != capBytes {
			t.Fatalf("flood capture sizes: %d %d, want %d", len(res.Stdout), len(res.Stderr), capBytes)
		}
		if !res.SafeHandoff() {
			t.Fatalf("expected safe handoff, got %+v", res)
		}
		if elapsed > 30*time.Second {
			t.Fatalf("flood took too long: %v", elapsed)
		}
	})

	t.Run("explicit environment required", func(t *testing.T) {
		r := New()
		envBin := lookPath(t, "env")
		// An omitted environment is rejected before spawn: it must
		// never implicitly inherit the parent.
		res, err := r.Run(context.Background(), Spec{Path: envBin, Dir: t.TempDir()})
		if err != nil {
			t.Fatal(err)
		}
		if res.Started || res.LaunchError == "" {
			t.Fatalf("nil env must be rejected before spawn: %+v", res)
		}
		if res.Cleanup != CleanupUnknown || res.SafeHandoff() {
			t.Fatalf("rejected launch misreported: %+v", res)
		}
		// An explicitly empty environment reaches the child as empty.
		res, err = r.Run(context.Background(), Spec{Path: envBin, Dir: t.TempDir(), Env: []string{}})
		if err != nil {
			t.Fatal(err)
		}
		if !res.Started {
			t.Fatalf("empty env must spawn: %+v", res)
		}
		if len(res.Stdout) != 0 {
			t.Fatalf("empty env inherited parent variables: %q", res.Stdout)
		}
		if !res.SafeHandoff() {
			t.Fatalf("empty env cleanup misreported: %+v", res)
		}
	})

	t.Run("environment", func(t *testing.T) {
		const secret = "s3cr3t-mvp03-do-not-log"
		parent := append(append([]string(nil), cleanParent(t)...),
			"DOIT_MVP03_SECRET="+secret,
			"DOIT_MVP03_KEEP=yes",
			"DOIT_MVP03_DROP=no",
		)
		parentCopy := append([]string(nil), parent...)

		env, err := BuildEnv(parent, []string{"DOIT_MVP03_KEEP"}, map[string]string{"DOIT_MVP03_EXTRA": "1"})
		if err != nil {
			t.Fatal(err)
		}
		if !equalStringSlices(parent, parentCopy) {
			t.Fatal("BuildEnv modified the parent slice")
		}
		childMap := map[string]string{}
		for _, kv := range env {
			i := strings.Index(kv, "=")
			childMap[kv[:i]] = kv[i+1:]
		}
		if childMap["DOIT_MVP03_KEEP"] != "yes" {
			t.Fatalf("inherited key missing: %v", childMap)
		}
		if childMap["DOIT_MVP03_EXTRA"] != "1" {
			t.Fatalf("override missing: %v", childMap)
		}
		if _, ok := childMap["DOIT_MVP03_DROP"]; ok {
			t.Fatal("non-inherited parent key leaked into child")
		}
		if _, ok := childMap["DOIT_MVP03_SECRET"]; ok {
			t.Fatal("secret parent key leaked into child")
		}
		if p := childMap["PATH"]; p == "" {
			t.Fatal("child PATH missing")
		}

		// Overrides stay scoped to the child that requested them.
		other, err := BuildEnv(parent, nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		for _, kv := range other {
			if strings.HasPrefix(kv, "DOIT_MVP03_EXTRA=") {
				t.Fatal("override leaked into another child environment")
			}
		}

		// Malformed values are rejected without rendering secrets.
		badCases := []struct {
			name      string
			inherit   []string
			overrides map[string]string
		}{
			{"bad key", nil, map[string]string{"1BAD": "x"}},
			{"nul value", nil, map[string]string{"DOIT_MVP03_OK": "a\x00b", "DOIT_MVP03_SECRET": secret}},
			{"empty path", nil, map[string]string{"PATH": ""}},
			{"relative path", nil, map[string]string{"PATH": "rel:/usr/bin"}},
			{"empty component", nil, map[string]string{"PATH": "/usr/bin:"}},
			{"bad inherit", []string{"HAS-DASH"}, nil},
		}
		for _, tc := range badCases {
			if tc.overrides == nil {
				tc.overrides = map[string]string{}
			}
			if _, ok := tc.overrides["DOIT_MVP03_SECRET"]; !ok {
				tc.overrides["DOIT_MVP03_SECRET"] = secret
			}
			_, err := BuildEnv(parent, tc.inherit, tc.overrides)
			if err == nil {
				t.Fatalf("%s: expected error", tc.name)
			}
			if strings.Contains(err.Error(), secret) {
				t.Fatalf("%s: diagnostics render a secret value: %v", tc.name, err)
			}
		}

		// Live child sees exactly the constructed environment.
		envBin := lookPath(t, "env")
		r := New()
		res, err := r.Run(context.Background(), Spec{Path: envBin, Dir: t.TempDir(), Env: env})
		if err != nil {
			t.Fatal(err)
		}
		if !res.SafeHandoff() {
			t.Fatalf("expected safe handoff, got %+v", res)
		}
		seen := map[string]string{}
		for _, line := range strings.Split(string(res.Stdout), "\n") {
			if i := strings.Index(line, "="); i > 0 {
				seen[line[:i]] = line[i+1:]
			}
		}
		if seen["DOIT_MVP03_KEEP"] != "yes" || seen["DOIT_MVP03_EXTRA"] != "1" {
			t.Fatalf("child env mismatch: %v", seen)
		}
		if _, ok := seen["DOIT_MVP03_SECRET"]; ok {
			t.Fatal("secret visible in child environment")
		}
		if _, ok := seen["DOIT_MVP03_DROP"]; ok {
			t.Fatal("non-inherited key visible in child environment")
		}
		if strings.Contains(string(res.Stdout)+res.CleanupDetail+res.LaunchError, secret) {
			t.Fatal("secret visible in runner output")
		}

		// Runner launch failures and diagnostics carry no secret values.
		res, err = r.Run(context.Background(), Spec{Path: envBin, Dir: filepath.Join(t.TempDir(), "missing"), Env: env})
		if err != nil {
			t.Fatal(err)
		}
		if res.Started || res.Cleanup != CleanupUnknown {
			t.Fatalf("bad dir should fail before spawn: %+v", res)
		}
		if res.LaunchError == "" || strings.Contains(res.LaunchError, secret) {
			t.Fatalf("bad launch diagnostics: %q", res.LaunchError)
		}
	})
}

func equalStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestStdinPipeFile(t *testing.T) {
	dir := t.TempDir()
	r := New()
	script := writeScript(t, "upper.sh", "#!/bin/sh\ntr a-z A-Z\n")

	t.Run("mutually exclusive", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pr.Close()
		defer pw.Close()
		got, runErr := r.Run(context.Background(), Spec{
			Path: script, Dir: dir, Env: testEnv(t, nil, nil),
			Stdin: []byte("x"), StdinFile: pr,
		})
		if runErr != nil || got.Started || !strings.Contains(got.LaunchError, "mutually exclusive") {
			t.Fatalf("expected mutual-exclusion rejection, got res=%+v err=%v", got, runErr)
		}
		// An explicitly empty byte slice is still a Stdin value and
		// must also be rejected alongside a pipe.
		got, runErr = r.Run(context.Background(), Spec{
			Path: script, Dir: dir, Env: testEnv(t, nil, nil),
			Stdin: []byte{}, StdinFile: pr,
		})
		if runErr != nil || got.Started || !strings.Contains(got.LaunchError, "mutually exclusive") {
			t.Fatalf("expected mutual-exclusion rejection for empty slice, got res=%+v err=%v", got, runErr)
		}
	})

	t.Run("pipe delivery", func(t *testing.T) {
		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer pr.Close()
		done := make(chan struct{})
		go func() {
			defer close(done)
			defer pw.Close()
			_, _ = pw.Write([]byte("hello pipe"))
		}()
		res, err := r.Run(context.Background(), Spec{
			Path: script, Dir: dir, Env: testEnv(t, nil, nil), StdinFile: pr,
		})
		if err != nil {
			t.Fatal(err)
		}
		<-done
		if !res.SafeHandoff() {
			t.Fatalf("expected safe handoff, got %+v", res)
		}
		if string(res.Stdout) != "HELLO PIPE" {
			t.Fatalf("pipe stdin mismatch: %q", res.Stdout)
		}
		// The read end remains caller-owned after the child exits.
		if _, err := pr.Stat(); err != nil {
			t.Fatalf("caller read end was closed by the runner: %v", err)
		}
	})
}

func TestStdinPipeFileInheritedOnce(t *testing.T) {
	const childArg = "stdin-descriptor-check"
	if os.Args[len(os.Args)-1] == childArg {
		var stdin syscall.Stat_t
		if err := syscall.Fstat(0, &stdin); err != nil {
			t.Fatal(err)
		}
		for fd := 3; fd < 128; fd++ {
			var other syscall.Stat_t
			if syscall.Fstat(fd, &other) == nil && other.Dev == stdin.Dev && other.Ino == stdin.Ino {
				t.Fatalf("stdin pipe also inherited as fd %d", fd)
			}
		}
		return
	}

	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pr.Close()
	defer pw.Close()
	result, err := New().Run(context.Background(), Spec{
		Path: executable, Args: []string{"-test.run=^TestStdinPipeFileInheritedOnce$", "--", childArg},
		Dir: t.TempDir(), Env: testEnv(t, nil, nil), StdinFile: pr, Timeout: 5 * time.Second,
	})
	if err != nil || !result.SafeHandoff() || result.ExitCode != 0 {
		t.Fatalf("child descriptor check failed: result=%+v err=%v\n%s%s", result, err, result.Stdout, result.Stderr)
	}
}

func TestStartGuardDeniesSpawn(t *testing.T) {
	dir := t.TempDir()
	marker := filepath.Join(dir, "started")
	script := writeScript(t, "guarded.sh", "#!/bin/sh\n: > \"$1\"\n")
	res, err := New().Run(t.Context(), Spec{
		Path: script, Args: []string{marker}, Dir: dir, Env: testEnv(t, nil, nil),
		StartGuard: func(func() error) error { return errors.New("launch fenced") },
	})
	if err != nil || res.Started || !strings.Contains(res.LaunchError, "launch fenced") {
		t.Fatalf("guarded launch = %+v, %v", res, err)
	}
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("denied invocation created a process marker: %v", err)
	}
}
