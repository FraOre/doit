package controller

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/FraOre/doit/internal/process"
	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
	"github.com/FraOre/doit/internal/workspace"
)

func mustResumeSave(t *testing.T, w *state.Writer, mutate func(*state.Snapshot)) state.Snapshot {
	t.Helper()
	next := w.Snapshot()
	next.Revision++
	mutate(&next)
	if err := w.Save(next); err != nil {
		t.Fatal(err)
	}
	return w.Snapshot()
}

func resumeFixture(t *testing.T, tasks []planTestTask, concurrency int) (singleFixture, *validate.Result, map[string]*FakeDeveloper, map[string]*FakeReviewer) {
	t.Helper()
	f, res, devs, revs := planFixture(t, tasks, concurrency, nil)
	return f, res, devs, revs
}

func createRunningForResume(t *testing.T, f singleFixture, res *validate.Result) *state.Writer {
	t.Helper()
	w, err := state.CreateRunFromValidation(f.stateDir, res)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { w.Close() })
	runDir := state.RunDir(res.StateRoot, w.RunID())
	if _, err := workspace.InitStore(t.Context(), res, runDir, f.parentEnv); err != nil {
		t.Fatal(err)
	}
	snap := w.Snapshot()
	snap.RunStatus = state.RunRunning
	snap.ApprovedTip = res.BaseCommit
	snap.StartedAt = time.Now().UTC().Format(time.RFC3339Nano)
	snap.Tasks = nil
	for _, task := range res.Plan.Tasks {
		snap.Tasks = append(snap.Tasks, state.TaskState{ID: task.ID, State: state.TaskPending, TaskParent: res.BaseCommit})
	}
	snap.Revision++
	if err := w.Save(snap); err != nil {
		t.Fatal(err)
	}
	return w
}

func saveResumeSeal(t *testing.T, w *state.Writer, id, parent, candidate, attempt string) {
	t.Helper()
	snap := w.Snapshot()
	seq := snap.OpSeqHighWater + 1
	snap.CurrentOperation = &state.Operation{Seq: seq, Kind: state.OpGit, TaskID: id, State: state.OpIntended,
		TaskParent: parent, Candidate: candidate, Attempt: attempt}
	saveRecoveryFixture(t, w, snap)
	if err := w.StoreResult(state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: w.RunID(), Kind: state.OpGit,
		TaskID: id, TaskParent: parent, Candidate: candidate, Attempt: attempt, Phase: "git:seal",
		Passed: true, Cleanup: state.CleanupConfirmed}); err != nil {
		t.Fatal(err)
	}
	snap = w.Snapshot()
	snap.ResultRefs = append(snap.ResultRefs, seq)
	snap.CurrentOperation = nil
	saveRecoveryFixture(t, w, snap)
}

func prepareResumeCandidate(t *testing.T, f singleFixture, res *validate.Result) (string, *workspace.Store, string) {
	t.Helper()
	w := createRunningForResume(t, f, res)
	store, err := reopenStore(w.Snapshot())
	if err != nil {
		t.Fatal(err)
	}
	path, err := store.PrepareDevAt(t.Context(), "alpha", "", res.BaseCommit, f.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	if err := writeFileAction("candidate.txt", "candidate\n")(DeveloperRequest{WorkDir: path}); err != nil {
		t.Fatal(err)
	}
	candidate, _, err := store.SealAt(t.Context(), "alpha", "", res.BaseCommit, "a1", "feat: alpha", f.parentEnv)
	if err != nil {
		t.Fatal(err)
	}
	saveResumeSeal(t, w, "alpha", res.BaseCommit, candidate, "a1")
	mustResumeSave(t, w, func(s *state.Snapshot) {
		task := &s.Tasks[0]
		task.State, task.Implementer, task.Attempt, task.Candidate = state.TaskVerifying, "developer", "a1", candidate
		task.WorkspacePath, task.WorktreeParent = path, res.BaseCommit
	})
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return w.RunID(), store, candidate
}

func crashResumeWriter(t *testing.T, root, runID, mode string, seq uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestResumeWriterCrashHelper$")
	cmd.Env = append(os.Environ(), "DOIT_TEST_CRASH_ROOT="+root, "DOIT_TEST_CRASH_RUN="+runID,
		"DOIT_TEST_CRASH_MODE="+mode, fmt.Sprintf("DOIT_TEST_CRASH_SEQ=%d", seq))
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	reader := bufio.NewReader(out)
	line, readErr := reader.ReadString('\n')
	if readErr != nil || line != "durable\n" {
		rest, _ := io.ReadAll(reader)
		err := cmd.Wait()
		t.Fatalf("helper boundary %q: %s%s (read=%v, wait=%v)", mode, line, rest, readErr, err)
	}
	killErr := cmd.Process.Kill()
	waitErr := cmd.Wait()
	if killErr != nil || waitErr == nil {
		t.Fatalf("helper boundary %q: kill=%v wait=%v", mode, killErr, waitErr)
	}
}

// The parent owns this fixture-only gate so it can reap the process after
// killing the writer. Resume sees only the persisted diagnostic PID.
func crashRunningGate(t *testing.T, f singleFixture, res *validate.Result, runID string, seq uint64) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/bin/sh", "-c", "echo started; read proceed")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			cancel()
			_ = cmd.Wait()
		}
	}()
	line, err := bufio.NewReader(stdout).ReadString('\n')
	if err != nil || line != "started\n" {
		t.Fatalf("gate start barrier: %q %v", line, err)
	}
	t.Setenv("DOIT_TEST_CRASH_GATE_PID", strconv.Itoa(cmd.Process.Pid))
	crashResumeWriter(t, res.StateRoot, runID, "gate started", seq)
	out, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: res.StateRoot, RunID: runID, ParentEnv: f.parentEnv})
	if err != nil || out.RunStatus != state.RunPaused {
		t.Fatalf("running gate escaped recovery hold: %+v %v", out, err)
	}
	if _, err := fmt.Fprintln(stdin, "continue"); err != nil {
		t.Fatal(err)
	}
	if err := stdin.Close(); err != nil {
		t.Fatal(err)
	}
	err = cmd.Wait()
	waited = true
	if err != nil {
		t.Fatalf("fixture gate was not allowed to exit normally: %v", err)
	}
}

func TestResumeWriterCrashHelper(t *testing.T) {
	root := os.Getenv("DOIT_TEST_CRASH_ROOT")
	if root == "" {
		return
	}
	runID := os.Getenv("DOIT_TEST_CRASH_RUN")
	seq, err := strconv.ParseUint(os.Getenv("DOIT_TEST_CRASH_SEQ"), 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	w, err := state.Acquire(root, runID)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	barrier := func() {
		fmt.Println("durable")
		time.Sleep(time.Minute) // Parent kills the writer at this boundary.
	}
	switch os.Getenv("DOIT_TEST_CRASH_MODE") {
	case "reconciled result":
		w.Hooks.SyncDir = func(f *os.File) error {
			if err := f.Sync(); err != nil {
				return err
			}
			if f.Name() == state.RunDir(root, runID) {
				snap, err := state.Load(root, runID)
				if err != nil {
					return err
				}
				if snap.FindOperation(seq) == nil && snap.ReferencesResult(seq) {
					barrier()
				}
			}
			return nil
		}
		if _, err := reconcileHeld(w); err != nil {
			t.Fatal(err)
		}
		t.Fatal("recovery did not reach the intermediate snapshot")
	case "review setup result", "legacy review setup", "scratch drift result":
		mode := os.Getenv("DOIT_TEST_CRASH_MODE")
		snap := w.Snapshot()
		task := snap.Tasks[0]
		approved := snap.Approval.Plan.Tasks[0]
		store, err := reopenStore(snap)
		if err != nil {
			t.Fatal(err)
		}
		clock := newActiveClocks(0, 0)
		clock.startTask()
		env := testParentEnv(t, filepath.Dir(snap.Approval.DevPath))
		if mode != "legacy review setup" {
			w.Hooks.SyncDir = func(f *os.File) error {
				if err := f.Sync(); err != nil {
					return err
				}
				if f.Name() == state.ResultsDir(root, runID) {
					onDisk, err := state.Load(root, runID)
					if err != nil {
						return err
					}
					result, err := state.LoadResult(root, runID, onDisk.CurrentOperation.Seq)
					if err != nil {
						return err
					}
					if reviewCheckoutPrepared(result) || strings.HasPrefix(result.Detail, "verification failed: scratch tree drifted: ") {
						barrier()
					}
				}
				return nil
			}
		}
		if mode == "scratch drift result" {
			_, err := runGateSuite(t.Context(), &runGateArgs{w: w, store: store, runner: process.New(), task: approved,
				taskID: task.ID, candidate: task.Candidate, taskParent: task.TaskParent, attempt: task.Attempt, parentEnv: env, clocks: clock})
			t.Fatalf("scratch failure boundary was not reached: %v", err)
		}
		clock.plan = &planExecution{ctx: t.Context(), tasks: map[string]*scheduledTask{task.ID: {clock: clock}}}
		_, setup, err := prepareReviewCheckout(t.Context(), &runReviewArgs{w: w, store: store, task: approved,
			taskID: task.ID, candidate: task.Candidate, taskParent: task.TaskParent, attempt: task.Attempt,
			reviewHead: &task.ReviewHead, parentEnv: env, clocks: clock})
		if err != nil || setup != nil || mode != "legacy review setup" {
			t.Fatalf("review setup boundary was not reached: %+v %v", setup, err)
		}
		if w.Snapshot().Tasks[0].ReviewHead != task.Candidate {
			t.Fatal("review setup did not save its checkout binding with the result")
		}
		mustResumeSave(t, w, func(s *state.Snapshot) {
			s.Tasks[0].ReviewHead = snap.Tasks[0].ReviewHead
		})
	case "verification scratch created", "accepted review before publication":
		mode := os.Getenv("DOIT_TEST_CRASH_MODE")
		snap := w.Snapshot()
		task, approved := snap.Tasks[0], snap.Approval.Plan.Tasks[0]
		store, err := reopenStore(snap)
		if err != nil {
			t.Fatal(err)
		}
		env := testParentEnv(t, filepath.Dir(snap.Approval.DevPath))
		clock := newActiveClocks(0, 0)
		clock.startTask()
		clock.plan = &planExecution{ctx: t.Context(), tasks: map[string]*scheduledTask{task.ID: {clock: clock}}}
		for _, other := range snap.Tasks[1:] {
			clock.plan.tasks[other.ID] = &scheduledTask{clock: newActiveClocks(0, other.ActiveMs)}
		}
		w.Hooks.SyncDir = func(f *os.File) error {
			if err := f.Sync(); err != nil {
				return err
			}
			if f.Name() != state.RunDir(root, runID) {
				return nil
			}
			next, err := state.Load(root, runID)
			if err != nil {
				return err
			}
			if mode == "accepted review before publication" && len(next.ReviewHistory) == 1 {
				barrier()
			}
			if op := next.CurrentOperation; mode == "verification scratch created" && op != nil &&
				op.VerificationCheckout != "" && len(op.GitProcesses) > 0 {
				last := op.GitProcesses[len(op.GitProcesses)-1]
				if last.Command == "git worktree" && last.Cleanup == state.CleanupConfirmed && last.ExitCode == 0 {
					barrier()
				}
			}
			return nil
		}
		gates, err := runGateSuite(t.Context(), &runGateArgs{w: w, store: store, runner: process.New(), task: approved,
			taskID: task.ID, candidate: task.Candidate, taskParent: task.TaskParent, attempt: task.Attempt,
			parentEnv: env, clocks: clock, freshCheckout: true})
		if err != nil || mode != "accepted review before publication" || !gates.passed {
			t.Fatalf("verification setup boundary or gates failed: %+v %v", gates, err)
		}
		mustResumeSave(t, w, func(s *state.Snapshot) {
			s.Tasks[0].State, s.Tasks[0].GateOpSeqs = state.TaskReviewing, gates.gateSeqs
		})
		_, err = runReviewTurn(t.Context(), &runReviewArgs{w: w, store: store, runner: process.New(), task: approved,
			taskID: task.ID, candidate: task.Candidate, taskParent: task.TaskParent, attempt: task.Attempt, parentEnv: env,
			reviewer: &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved"}}}, reviewHead: &task.ReviewHead, clocks: clock})
		t.Fatalf("accepted review boundary was not reached: %v", err)
	case "attestation result", "attestation snapshot":
		if os.Getenv("DOIT_TEST_CRASH_MODE") == "attestation result" {
			w.Hooks.SyncDir = func(f *os.File) error {
				if err := f.Sync(); err != nil {
					return err
				}
				if f.Name() == state.ResultsDir(root, runID) {
					barrier()
				}
				return nil
			}
		}
		detail := fmt.Sprintf("attested interruption for block without phase success: operation %d", seq)
		cleanup := fmt.Sprintf("operator attested cleanup for block: operation %d", seq)
		if err := w.SettleAttestedInterruption(seq, "block", detail, cleanup); err != nil {
			t.Fatal(err)
		}
	case "pending publication":
		if _, err := reconcileHeld(w); err != nil {
			t.Fatal(err)
		}
		if err := attestUnresolved(t.Context(), w, ResumeOptions{Recover: RecoverRetry}); err != nil {
			t.Fatal(err)
		}
		snap := w.Snapshot()
		if snap.PendingPublication == nil || snap.PendingPublication.Seq != seq || !snap.HasUnresolvedExecution() {
			t.Fatal("original publication binding was not carried forward")
		}
	case "completed cleanup":
		detail := fmt.Sprintf("operator attested cleanup for block: operation %d", seq)
		if err := w.ReconcileOperation(seq, detail, "block"); err != nil {
			t.Fatal(err)
		}
	case "native session recorded":
		snap := w.Snapshot()
		op := snap.FindOperation(seq)
		op.SessionID = "required-fixture-session"
		snap.Sessions[devSessionKey(op.TaskID)] = op.SessionID
		recordImplSession(snap.Sessions, op.SessionID)
		saveRecoveryFixture(t, w, snap)
	case "developer intent":
		snap := w.Snapshot()
		task := taskSnapshot(&snap, "alpha")
		op := state.PaidIntent(seq, state.OpDevelop, task.ID, state.RoleDeveloper, 60000)
		op.TaskParent, op.RunActiveAtIntentMs = task.TaskParent, snap.RunActiveMs
		snap.Operations = append(snap.Operations, op)
		snap.Reservations.DeveloperAttempts[task.ID]++
		snap.Reservations.DeveloperInvocations++
		saveRecoveryFixture(t, w, snap)
	case "gate started":
		snap := w.Snapshot()
		op := snap.FindOperation(seq)
		pid, err := strconv.Atoi(os.Getenv("DOIT_TEST_CRASH_GATE_PID"))
		if err != nil || pid <= 0 || op == nil || op.Kind != state.OpVerify {
			t.Fatal("missing gate process or intent")
		}
		op.State, op.PID, op.PGID = state.OpStarted, pid, pid
		saveRecoveryFixture(t, w, snap)
	case "publish before CAS", "publish after CAS", "publish after acknowledgement", "publish after result":
		mode := os.Getenv("DOIT_TEST_CRASH_MODE")
		snap := w.Snapshot()
		op := snap.CurrentOperation
		store, err := reopenStore(snap)
		if err != nil {
			t.Fatal(err)
		}
		if mode == "publish after CAS" {
			w.Hooks.Rename = func(oldPath, newPath string) error {
				if newPath != state.SnapshotPath(root, runID) {
					return os.Rename(oldPath, newPath)
				}
				data, err := os.ReadFile(oldPath)
				if err != nil {
					return err
				}
				var next state.Snapshot
				if err := json.Unmarshal(data, &next); err != nil {
					return err
				}
				children := next.CurrentOperation.GitProcesses
				if len(children) > 0 && children[len(children)-1].RefTransactionCommitted {
					// The production Git runner observed commit, but its
					// acknowledgement is still absent from the durable snapshot.
					barrier()
				}
				return os.Rename(oldPath, newPath)
			}
		}
		if mode == "publish before CAS" {
			w.Hooks.SyncDir = func(f *os.File) error {
				if err := f.Sync(); err != nil {
					return err
				}
				if f.Name() == state.RunDir(root, runID) {
					next, err := state.Load(root, runID)
					if err != nil {
						return err
					}
					children := next.CurrentOperation.GitProcesses
					if len(children) == 1 && children[0].Cleanup == "" {
						barrier()
					}
				}
				return nil
			}
		}
		ctx, cancel, git := newActiveClocks(0, 0).gitContext(t.Context(), w, approvalLimits(snap))
		defer cancel()
		if _, err := store.Publish(ctx, op.TaskID, op.Attempt, op.TaskParent, op.Candidate, op.ExpectedOld, testParentEnv(t, filepath.Dir(snap.Approval.DevPath))); err != nil {
			t.Fatal(err)
		}
		children := w.Snapshot().CurrentOperation.GitProcesses
		if git.err != nil || len(children) == 0 || !children[len(children)-1].RefTransactionCommitted {
			t.Fatalf("missing final transaction acknowledgement: %v", git.err)
		}
		if mode == "publish after result" {
			if err := w.StoreResult(state.Result{Version: state.SnapshotVersion, Seq: op.Seq, RunID: runID,
				Kind: state.OpPublish, TaskID: op.TaskID, TaskParent: op.TaskParent, Candidate: op.Candidate,
				Attempt: op.Attempt, Phase: "publish", Passed: true, Cleanup: state.CleanupConfirmed, GitProcesses: children}); err != nil {
				t.Fatal(err)
			}
		}
	case "uncertain orphan", "successful developer orphan":
		op := w.Snapshot().FindOperation(seq)
		passed, cleanup := false, state.CleanupUncertain
		detail := "process group has survivors"
		if os.Getenv("DOIT_TEST_CRASH_MODE") == "successful developer orphan" {
			passed, cleanup, detail = true, state.CleanupConfirmed, "ready"
		}
		if err := w.StoreResult(state.Result{Version: state.SnapshotVersion, Seq: seq, RunID: runID, Kind: op.Kind,
			TaskID: op.TaskID, TaskParent: op.TaskParent, PID: op.PID, PGID: op.PGID,
			Phase: "develop", DurationMs: 200, Detail: detail, Passed: passed,
			InputTokens: Int64Ptr(7), Cleanup: cleanup, CleanupDetail: detail}); err != nil {
			t.Fatal(err)
		}
	default:
		t.Fatal("unknown writer boundary")
	}
	barrier()
}

func TestResumeAfterCrash(t *testing.T) {
	t.Run("dangling verification checkout fences independent work", func(t *testing.T) {
		f, res, devs, revs := resumeFixture(t, []planTestTask{{id: "alpha"}, {id: "beta"}}, 1)
		runID, store, candidate := prepareResumeCandidate(t, f, res)
		crashResumeWriter(t, res.StateRoot, runID, "verification scratch created", 0)
		before := mustLoadSnapshot(t, f.stateDir, runID)
		op := before.CurrentOperation
		if op == nil || op.VerificationCheckout != fmt.Sprintf("v%d", op.Seq) || before.Tasks[0].VerificationCheckout != "" {
			t.Fatalf("scratch creation did not persist its identity in the intent: %+v", before)
		}
		scratch := store.VerifyPath("alpha", op.VerificationCheckout)
		preserved := scratch + "-preserved"
		if err := os.Rename(scratch, preserved); err != nil {
			t.Fatal(err)
		}
		opts := ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv, Developers: devs, Reviewers: revs}
		for _, action := range []RecoverMode{RecoverNone, RecoverRetry, RecoverBlock} {
			opts.Recover = action
			out, err := ResumePlan(t.Context(), opts)
			after := mustLoadSnapshot(t, f.stateDir, runID)
			if !errors.Is(err, ErrResumeIntegrity) || out == nil || !out.IntegrityHold ||
				after.OpSeqHighWater != op.Seq || after.ReferencesResult(op.Seq) || after.Reservations.DeveloperInvocations != 0 ||
				after.Tasks[0].State == state.TaskBlocked || !errors.Is(state.CheckLaunchAllowed(f.stateDir), state.ErrFenced) {
				t.Fatalf("%q released the dangling scratch or launched independent work: %+v %v", action, out, err)
			}
		}
		if err := os.Rename(preserved, scratch); err != nil {
			t.Fatal(err)
		}
		out, err := ResumePlan(t.Context(), opts)
		after := mustLoadSnapshot(t, f.stateDir, runID)
		result, resultErr := state.LoadResult(f.stateDir, runID, op.Seq)
		checkoutErr := workspace.VerifyRecoveredVerification(state.RunDir(res.StateRoot, runID), res.RepoRoot, "alpha", op.VerificationCheckout, candidate)
		if err != nil || out.RunStatus != state.RunCompletedWithBlocked || after.Tasks[0].State != state.TaskBlocked ||
			after.Tasks[1].State != state.TaskApproved || after.Tasks[1].TaskParent != res.BaseCommit ||
			after.Reservations.DeveloperInvocations != 1 || resultErr != nil || result.VerificationCheckout != op.VerificationCheckout ||
			checkoutErr != nil {
			t.Fatalf("repaired registration did not preserve scratch and admit independent work: %+v %v, result %v, checkout %v", out, err, resultErr, checkoutErr)
		}
	})

	t.Run("accepted final review publishes without replay", func(t *testing.T) {
		f := setupSingle(t, `, "limits": {"review_cycles": 1}`, []validate.Gate{{Name: "common", Argv: []string{"gate"}, Cwd: "."}}, nil)
		res := validateSingle(t, f)
		runID, _, candidate := prepareResumeCandidate(t, f, res)
		crashResumeWriter(t, res.StateRoot, runID, "accepted review before publication", 0)
		before := mustLoadSnapshot(t, f.stateDir, runID)
		if before.CurrentOperation != nil || before.Tasks[0].ReviewOpSeq != 0 || len(before.ReviewHistory) != 1 ||
			before.ReviewHistory[0].Verdict != state.VerdictApproved || before.Reservations.ReviewCycles["alpha"] != res.Config.Limits.ReviewCycles {
			t.Fatalf("fixture did not stop after accepting the final review: %+v", before)
		}
		out, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv})
		after := mustLoadSnapshot(t, f.stateDir, runID)
		if err != nil || out.RunStatus != state.RunCompleted || out.ApprovedTip != candidate ||
			after.Tasks[0].State != state.TaskApproved || after.Tasks[0].ReviewOpSeq != before.ReviewHistory[0].OpSeq ||
			after.OpSeqHighWater != before.OpSeqHighWater+1 || !slices.Equal(after.GateHistory, before.GateHistory) ||
			!slices.Equal(after.ReviewHistory, before.ReviewHistory) || after.Reservations.DeveloperInvocations != before.Reservations.DeveloperInvocations ||
			after.Reservations.ReviewerInvocations != before.Reservations.ReviewerInvocations || after.Reservations.ReviewCycles["alpha"] != res.Config.Limits.ReviewCycles {
			t.Fatalf("accepted review did not publish exactly once without launches for development, gates or review: %+v %v", out, err)
		}
	})
	t.Run("reconciliation fences a second run before shared workspace checks", func(t *testing.T) {
		f, res, devs, revs := resumeFixture(t, []planTestTask{{id: "alpha"}, {id: "beta"}}, 1)
		other, err := state.CreateRunFromValidation(f.stateDir, res)
		if err != nil {
			t.Fatal(err)
		}
		otherID := other.RunID()
		if err := other.Close(); err != nil {
			t.Fatal(err)
		}
		w := createRunningForResume(t, f, res)
		runID := w.RunID()
		store, err := reopenStore(w.Snapshot())
		if err != nil {
			t.Fatal(err)
		}
		foreign := store.DevPathAt("beta", "")
		if err := os.MkdirAll(foreign, 0700); err != nil {
			t.Fatal(err)
		}
		mustResumeSave(t, w, func(s *state.Snapshot) {
			s.Tasks[1].WorkspacePath = foreign
			s.CurrentOperation = &state.Operation{Seq: 1, State: state.OpIntended, Kind: state.OpGit, TaskID: "alpha", TaskParent: res.BaseCommit}
		})
		if err := w.StoreResult(state.Result{Version: state.SnapshotVersion, Seq: 1, Kind: state.OpGit, RunID: runID,
			TaskID: "alpha", TaskParent: res.BaseCommit, Phase: "git", Passed: true, Cleanup: state.CleanupConfirmed}); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		crashResumeWriter(t, res.StateRoot, runID, "reconciled result", 1)
		boundary := mustLoadSnapshot(t, f.stateDir, runID)
		if boundary.CurrentOperation != nil || !boundary.ReferencesResult(1) || !boundary.HasUnresolvedExecution() {
			t.Fatalf("intermediate recovery snapshot lost its fence: %+v", boundary)
		}
		out, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: otherID,
			ParentEnv: f.parentEnv, Developers: devs, Reviewers: revs})
		if err != nil || out.RunStatus != state.RunPaused || mustLoadSnapshot(t, f.stateDir, otherID).OpSeqHighWater != 0 {
			t.Fatalf("second run launched during recovery: %+v %v", out, err)
		}
		out, err = ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID})
		if !errors.Is(err, ErrResumeIntegrity) || out == nil || !out.IntegrityHold ||
			!mustLoadSnapshot(t, f.stateDir, runID).HasUnresolvedExecution() {
			t.Fatalf("workspace fault did not retain the root fence: %+v %v", out, err)
		}
	})

	t.Run("dangling worktree registration prevents attestation", func(t *testing.T) {
		f, res, _, _ := resumeFixture(t, []planTestTask{{id: "alpha"}}, 1)
		w := createRunningForResume(t, f, res)
		store, err := reopenStore(w.Snapshot())
		if err != nil {
			t.Fatal(err)
		}
		path, err := store.PrepareDevAt(t.Context(), "alpha", "", res.BaseCommit, f.parentEnv)
		if err != nil {
			t.Fatal(err)
		}
		saved := path + "-preserved"
		if err := os.Rename(path, saved); err != nil {
			t.Fatal(err)
		}
		mustResumeSave(t, w, func(s *state.Snapshot) {
			s.CurrentOperation = &state.Operation{Seq: 1, State: state.OpIntended, Kind: state.OpGit, TaskID: "alpha", TaskParent: res.BaseCommit}
		})
		runID := w.RunID()
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		opts := ResumeOptions{StateRoot: f.stateDir, RunID: runID, Recover: RecoverBlock, ParentEnv: f.parentEnv}
		out, err := ResumePlan(t.Context(), opts)
		after := mustLoadSnapshot(t, f.stateDir, runID)
		if !errors.Is(err, ErrResumeIntegrity) || out == nil || !out.IntegrityHold ||
			!after.HasUnresolvedExecution() || after.ReferencesResult(1) || after.Tasks[0].State == state.TaskBlocked {
			t.Fatalf("attestation accepted a dangling registration: %+v %v", out, err)
		}
		if err := os.Rename(saved, path); err != nil {
			t.Fatal(err)
		}
		out, err = ResumePlan(t.Context(), opts)
		if err != nil || out.RunStatus != state.RunCompletedWithBlocked {
			t.Fatalf("owned checkout did not permit settlement after repair: %+v %v", out, err)
		}
	})

	for _, mode := range []string{"review setup result", "legacy review setup", "scratch drift result"} {
		t.Run(mode, func(t *testing.T) {
			f, res, _, _ := planFixture(t, []planTestTask{{id: "alpha", gates: []string{"common"}}}, 1, map[string]string{
				"common": "#!/bin/sh\nif test -f needs-fix && ! test -f fixed; then printf drift > scratch-drift; fi\n",
			})
			w := createRunningForResume(t, f, res)
			runID := w.RunID()
			store, err := reopenStore(w.Snapshot())
			if err != nil {
				t.Fatal(err)
			}
			path, err := store.PrepareDevAt(t.Context(), "alpha", "", res.BaseCommit, f.parentEnv)
			if err != nil {
				t.Fatal(err)
			}
			file := "changes.txt"
			if mode == "scratch drift result" {
				file = "needs-fix"
			}
			if err := os.WriteFile(filepath.Join(path, file), []byte("candidate\n"), 0600); err != nil {
				t.Fatal(err)
			}
			candidate, _, err := store.SealAt(t.Context(), "alpha", "", res.BaseCommit, "a1", "feat: alpha", f.parentEnv)
			if err != nil {
				t.Fatal(err)
			}
			saveResumeSeal(t, w, "alpha", res.BaseCommit, candidate, "a1")
			mustResumeSave(t, w, func(s *state.Snapshot) {
				task := &s.Tasks[0]
				task.Attempt, task.Implementer, task.Candidate = "a1", "developer", candidate
				task.WorkspacePath, task.WorktreeParent = path, res.BaseCommit
				if mode == "scratch drift result" {
					task.State = state.TaskVerifying
				} else {
					task.State, task.ReviewHead = state.TaskReviewing, res.BaseCommit
				}
			})
			if mode != "scratch drift result" {
				if _, err := store.EnsureReview(t.Context(), "alpha", "", res.BaseCommit, f.parentEnv); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.Close(); err != nil {
				t.Fatal(err)
			}
			crashResumeWriter(t, res.StateRoot, runID, mode, 0)
			snap := mustLoadSnapshot(t, f.stateDir, runID)
			var seq uint64
			if mode == "legacy review setup" {
				seq = snap.Tasks[0].LastOperationSeq
				if snap.CurrentOperation != nil || !snap.ReferencesResult(seq) || snap.Tasks[0].ReviewHead != res.BaseCommit {
					t.Fatal("legacy setup fixture did not retain a stale ReviewHead")
				}
			} else {
				if snap.CurrentOperation == nil || snap.ReferencesResult(snap.CurrentOperation.Seq) {
					t.Fatal("fixture did not stop after the orphan result")
				}
				seq = snap.CurrentOperation.Seq
			}
			proof, err := state.LoadResult(res.StateRoot, runID, seq)
			if err != nil || proof.Candidate != candidate || proof.Attempt != "a1" || proof.Cleanup != state.CleanupConfirmed {
				t.Fatalf("wrong recovery evidence: %+v %v", proof, err)
			}
			var diagnostic string
			dev := &FakeDeveloper{Steps: []DeveloperStep{{Action: func(req DeveloperRequest) error {
				diagnostic = req.GateFailure
				return writeFileAction("fixed", "corrected\n")(req)
			}}}}
			out, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv,
				Developer: dev, Reviewer: &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved"}}}})
			if err != nil || out.RunStatus != state.RunCompleted {
				t.Fatalf("continuation failed: %+v %v", out, err)
			}
			after := mustLoadSnapshot(t, f.stateDir, runID)
			if mode == "scratch drift result" {
				if proof.Passed || proof.Kind != state.OpGit || diagnostic != proof.Detail ||
					after.Reservations.DeveloperInvocations != 1 || len(after.GateHistory) != 2 || len(after.ReviewHistory) != 1 ||
					after.ApprovedTip == candidate || after.ReviewHistory[0].Candidate == candidate {
					t.Fatalf("scratch failure did not reach correction before review: %q, %+v", diagnostic, after.Tasks[0])
				}
			} else if !reviewCheckoutPrepared(proof) || diagnostic != "" || after.ApprovedTip != candidate ||
				after.Reservations.DeveloperInvocations != 0 || after.Reservations.ReviewerInvocations != 1 {
				t.Fatalf("restored review replayed development or lost its candidate: %+v", after.Tasks[0])
			}
		})
	}

	t.Run("launch intent dirty developer work holds fences second run", func(t *testing.T) {
		f, res, devs, revs := resumeFixture(t, []planTestTask{{id: "alpha"}, {id: "beta"}}, 1)
		w := createRunningForResume(t, f, res)
		runID := w.RunID()
		runDir := state.RunDir(res.StateRoot, runID)
		store, err := workspace.ReopenStore(runDir, res.RepoRoot, res.GitPath, res.BaseCommit)
		if err != nil {
			t.Fatal(err)
		}
		// Prepare alpha checkout with staged, unstaged and untracked work.
		devPath, err := store.PrepareDevAt(t.Context(), "alpha", "", res.BaseCommit, f.parentEnv)
		if err != nil {
			t.Fatal(err)
		}
		snap := w.Snapshot()
		for i := range snap.Tasks {
			if snap.Tasks[i].ID == "alpha" {
				snap.Tasks[i].State = state.TaskImplementing
				snap.Tasks[i].WorkspacePath = devPath
				snap.Tasks[i].TaskParent = res.BaseCommit
				snap.Tasks[i].WorktreeParent = res.BaseCommit
				snap.Tasks[i].RememberedParent = res.BaseCommit
			}
		}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(devPath, "staged.txt"), []byte("staged\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		testGit(t, devPath, "add", "staged.txt")
		if err := os.WriteFile(filepath.Join(devPath, "unstaged.txt"), []byte("unstaged\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		testGit(t, devPath, "add", "unstaged.txt")
		if err := os.WriteFile(filepath.Join(devPath, "unstaged.txt"), []byte("unstaged-dirty\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(devPath, "untracked.txt"), []byte("untracked\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		// Kill a writer after its paid intent is durable and before launch.
		seq := w.Snapshot().OpSeqHighWater + 1
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		crashResumeWriter(t, res.StateRoot, runID, "developer intent", seq)
		// Plain resume holds without an attestation and fences a second run.
		out, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv, Developers: devs, Reviewers: revs})
		if err != nil {
			t.Fatal(err)
		}
		if out.RunStatus != state.RunPaused {
			t.Fatalf("plain resume status = %q, want paused", out.RunStatus)
		}
		if err := state.CheckLaunchAllowed(f.stateDir); !errors.Is(err, state.ErrFenced) {
			t.Fatalf("unproven intent did not fence the root: %v", err)
		}
		// Record both index entries and working-tree status before the
		// resumed developer receives the original checkout.
		index := testGit(t, devPath, "ls-files", "--stage")
		status := testGit(t, devPath, "status", "--porcelain")
		devs["alpha"] = &FakeDeveloper{Steps: []DeveloperStep{{Action: func(r DeveloperRequest) error {
			if r.WorkDir != devPath || index != testGit(t, r.WorkDir, "ls-files", "--stage") ||
				status != testGit(t, r.WorkDir, "status", "--porcelain") {
				return fmt.Errorf("resumed developer did not receive the preserved checkout and index")
			}
			return nil
		}, Summary: "retry"}}}
		revs["alpha"] = &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved", Summary: "ok", Decisions: []string{"ship"}}}}
		devs["beta"] = &FakeDeveloper{Steps: []DeveloperStep{{Action: writeFileAction("beta.txt", "beta\n"), Summary: "beta"}}}
		revs["beta"] = &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved", Summary: "ok", Decisions: []string{"ship"}}}}
		beforeAttempts := mustLoadSnapshot(t, f.stateDir, runID).Reservations.DeveloperAttempts["alpha"]
		out, err = ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, Recover: RecoverRetry, ParentEnv: f.parentEnv, Developers: devs, Reviewers: revs})
		if err != nil {
			t.Fatal(err)
		}
		after := mustLoadSnapshot(t, f.stateDir, runID)
		if after.Reservations.DeveloperAttempts["alpha"] != beforeAttempts+1 || out.RunStatus != state.RunCompleted {
			t.Fatalf("retry did not spend a new reservation: %+v", after.Reservations)
		}
		for _, name := range []string{"staged.txt", "unstaged.txt", "untracked.txt"} {
			if _, err := os.Stat(filepath.Join(devPath, name)); err != nil {
				t.Fatalf("retry lost %s: %v", name, err)
			}
		}
		_ = out
	})

	t.Run("rehydrates successful developer and approved DAG tasks", func(t *testing.T) {
		tasks := []planTestTask{
			{id: "gamma", deps: []string{"alpha"}, gates: []string{"gamma"}},
			{id: "beta", gates: []string{"beta"}},
			{id: "alpha", gates: []string{"alpha"}},
		}
		gates := map[string]string{
			"alpha": "#!/bin/sh\nexit 99",
			"beta":  "#!/bin/sh\nprintf beta-gate",
			"gamma": "#!/bin/sh\nprintf gamma-gate",
		}
		f, res, devs, revs := planFixture(t, tasks, 2, gates)
		w := createRunningForResume(t, f, res)
		runID := w.RunID()
		store, err := reopenStore(w.Snapshot())
		if err != nil {
			t.Fatal(err)
		}
		path, err := store.PrepareDevAt(t.Context(), "beta", "", res.BaseCommit, f.parentEnv)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(path, "from-settled-turn.txt"), []byte("preserved\n"), 0600); err != nil {
			t.Fatal(err)
		}
		snap := w.Snapshot()
		alpha := taskSnapshot(&snap, "alpha")
		alpha.State, alpha.Candidate = state.TaskApproved, res.BaseCommit
		beta := taskSnapshot(&snap, "beta")
		beta.State, beta.Implementer, beta.WorktreeParent, beta.WorkspacePath = state.TaskImplementing, "developer", res.BaseCommit, path
		op := state.PaidIntent(1, state.OpDevelop, "beta", state.RoleDeveloper, 1000)
		op.TaskParent = res.BaseCommit
		snap.Operations = append(snap.Operations, op)
		snap.Reservations.DeveloperInvocations++
		snap.Reservations.DeveloperAttempts["beta"]++
		saveRecoveryFixture(t, w, snap)
		snap = w.Snapshot()
		snap.Operations[0].State, snap.Operations[0].PID, snap.Operations[0].PGID = state.OpStarted, 12345, 12345
		saveRecoveryFixture(t, w, snap)
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		crashResumeWriter(t, res.StateRoot, runID, "successful developer orphan", 1)
		delete(devs, "alpha")
		delete(revs, "alpha")
		devs["beta"] = &FakeDeveloper{}
		out, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv, Developers: devs, Reviewers: revs})
		if err != nil || out.RunStatus != state.RunCompleted {
			t.Fatalf("resume DAG: %+v %v", out, err)
		}
		after := mustLoadSnapshot(t, f.stateDir, runID)
		if after.Reservations.DeveloperAttempts["alpha"] != 0 || after.Reservations.DeveloperAttempts["beta"] != 1 ||
			after.Reservations.DeveloperAttempts["gamma"] != 1 || after.Usage[state.RoleDeveloper].InputTokens != 7 {
			t.Fatalf("replayed work or lost durable usage: %+v", after.Reservations)
		}
		if len(after.GateHistory) != 2 {
			t.Fatalf("gate history: %+v", after.GateHistory)
		}
		for i, id := range []string{"beta", "gamma"} {
			gate := after.GateHistory[i]
			result, err := state.LoadResult(f.stateDir, runID, gate.ResultSeq)
			if err != nil || gate.TaskID != id || !strings.Contains(result.OutputExcerpt, id+"-gate") {
				t.Fatalf("misbound gate for %s: %+v %v", id, gate, err)
			}
		}
		if got := strings.TrimSpace(testGit(t, filepath.Join(state.RunDir(res.StateRoot, runID), "git"), "show", out.ApprovedTip+":from-settled-turn.txt")); got != "preserved" {
			t.Fatalf("recovered implementation was replaced: %q", got)
		}
	})

	t.Run("gate and review interruption reruns full suite", func(t *testing.T) {
		for _, name := range []string{"pass", "fail"} {
			t.Run(name, func(t *testing.T) {
				gates := map[string]string{
					"first":  "#!/bin/sh\nprintf first",
					"second": "#!/bin/sh\nprintf second",
					"third":  "#!/bin/sh\nprintf third",
				}
				if name == "fail" {
					gates["second"] += "\nexit 1\n"
				}
				f, res, devs, revs := planFixture(t, []planTestTask{{id: "alpha", gates: []string{"first", "second", "third"}}}, 1, gates)
				w := createRunningForResume(t, f, res)
				runID := w.RunID()
				runDir := state.RunDir(res.StateRoot, runID)
				store, err := workspace.ReopenStore(runDir, res.RepoRoot, res.GitPath, res.BaseCommit)
				if err != nil {
					t.Fatal(err)
				}
				devPath, err := store.PrepareDevAt(t.Context(), "alpha", "", res.BaseCommit, f.parentEnv)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(devPath, "a.txt"), []byte("v\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				candidate, _, err := store.SealAt(t.Context(), "alpha", "", res.BaseCommit, "a1", "feat: alpha", f.parentEnv)
				if err != nil {
					t.Fatal(err)
				}
				saveResumeSeal(t, w, "alpha", res.BaseCommit, candidate, "a1")
				oldCheckout, err := store.EnsureVerify(t.Context(), "alpha", candidate, "a1", f.parentEnv)
				if err != nil {
					t.Fatal(err)
				}
				snap := w.Snapshot()
				for i := range snap.Tasks {
					if snap.Tasks[i].ID == "alpha" {
						snap.Tasks[i].State = state.TaskVerifying
						snap.Tasks[i].Candidate = candidate
						snap.Tasks[i].TaskParent = res.BaseCommit
						snap.Tasks[i].Attempt = "a1"
						snap.Tasks[i].WorkspacePath = devPath
					}
				}
				snap.Revision++
				if err := w.Save(snap); err != nil {
					t.Fatal(err)
				}
				// Gate intent without outcome: crash during verification.
				snap = w.Snapshot()
				seq := snap.OpSeqHighWater + 1
				snap.CurrentOperation = &state.Operation{Seq: seq, Kind: state.OpVerify, TaskID: "alpha", State: state.OpIntended, TaskParent: res.BaseCommit, Candidate: candidate, Attempt: "a1"}
				snap.Revision++
				if err := w.Save(snap); err != nil {
					t.Fatal(err)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				crashRunningGate(t, f, res, runID, seq)
				beforeGates := len(mustLoadSnapshot(t, f.stateDir, runID).GateHistory)
				devs["alpha"] = &FakeDeveloper{Steps: []DeveloperStep{{Outcome: "blocked", BlockReason: "fixture correction blocked"}}}
				revs["alpha"] = &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved", Summary: "ok", Decisions: []string{"ship"}}}}
				out, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, Recover: RecoverRetry, ParentEnv: f.parentEnv, Developers: devs, Reviewers: revs})
				if err != nil {
					t.Fatal(err)
				}
				after := mustLoadSnapshot(t, f.stateDir, runID)
				wantGates := []string{"first", "second", "third"}
				if name == "fail" {
					wantGates = wantGates[:2]
					if out.RunStatus != state.RunCompletedWithBlocked || len(after.ReviewHistory) != 0 || after.Reservations.ReviewerInvocations != 0 {
						t.Fatalf("failed gate admitted review: status=%q reservations=%+v", out.RunStatus, after.Reservations)
					}
				} else if out.RunStatus != state.RunCompleted || len(after.ReviewHistory) != 1 || after.ApprovedTip != candidate ||
					after.Tasks[0].Attempt != "a1" || after.Tasks[0].VerificationCheckout == "a1" || after.Reservations.DeveloperInvocations != 0 {
					t.Fatalf("successful retry changed candidate or replayed implementation: status=%q task=%+v", out.RunStatus, after.Tasks[0])
				}
				history := after.GateHistory[beforeGates:]
				if len(history) != len(wantGates) {
					t.Fatalf("gate history: %+v", history)
				}
				for i, gate := range history {
					result, err := state.LoadResult(f.stateDir, runID, gate.ResultSeq)
					if err != nil || gate.GateName != wantGates[i] || result.Candidate != candidate || result.Attempt != "a1" ||
						!strings.Contains(result.OutputExcerpt, wantGates[i]) {
						t.Fatalf("misbound gate %d: %+v %v", i, gate, err)
					}
				}
				if _, err := os.Stat(oldCheckout); err != nil {
					t.Fatal(err)
				}
			})
		}
	})

	t.Run("smoke shaped uncertain review holds retries blocks", func(t *testing.T) {
		for _, action := range []RecoverMode{RecoverRetry, RecoverBlock} {
			t.Run(string(action), func(t *testing.T) {
				// Recreate the smoke evidence shape with synthetic IDs via the
				// normal scheduler: one developer turn, passing gate, uncertain
				// review with survivors. Durable review history stays empty.
				f, res, devs0, revs0 := resumeFixture(t, []planTestTask{{id: "alpha"}}, 1)
				devs0["alpha"] = &FakeDeveloper{Steps: []DeveloperStep{{Action: writeFileAction("palindrome.go", "package main\n"), Summary: "impl"}}}
				revs0["alpha"] = &FakeReviewer{Steps: []ReviewStep{{SimulateUncertain: true}}}
				out0 := runPlanTest(t, f, res, devs0, revs0)
				if out0.RunStatus != state.RunPaused {
					t.Fatalf("setup run status = %q, want paused", out0.RunStatus)
				}
				runID := out0.RunID
				before := mustLoadSnapshot(t, f.stateDir, runID)
				op := before.CurrentOperation
				if op == nil || op.Kind != state.OpReview || op.Cleanup != state.CleanupUncertain {
					t.Fatalf("missing uncertain review: %+v", op)
				}
				original := before.Tasks[0]
				runDir := state.RunDir(res.StateRoot, runID)
				rawDir := filepath.Join(runDir, fmt.Sprintf("codex-op-%06d", op.Seq))
				if err := os.Mkdir(rawDir, 0700); err != nil {
					t.Fatal(err)
				}
				rawPath := filepath.Join(rawDir, "final.json")
				raw := fakeVerdict(ReviewStep{Verdict: "changes_requested", Handoff: validHandoff(),
					Findings: []Finding{{ID: "unicode-fold", Severity: "blocking", Criterion: 1,
						Evidence: "palindrome.go compares lowercased code points", Action: "Fold equivalent code points"}}},
					&runReviewArgs{taskID: "alpha", candidate: op.Candidate}, op.Seq)
				if err := os.WriteFile(rawPath, raw, 0600); err != nil {
					t.Fatal(err)
				}
				resultPath := filepath.Join(state.ResultsDir(f.stateDir, runID), fmt.Sprintf("%08d.json", op.Seq))
				result, err := state.LoadResult(f.stateDir, runID, op.Seq)
				if err != nil {
					t.Fatal(err)
				}
				// Recreate the v1 evidence before reopening the disposable
				// fixture. The native session was recorded before cleanup failed.
				if res.Config.Sessions.Review != "reuse" {
					t.Fatal("smoke requires approved review-session reuse")
				}
				env, err := process.BuildEnv(f.parentEnv, res.Config.Reviewer.InheritEnv, res.Config.Reviewer.Env)
				if err != nil {
					t.Fatal(err)
				}
				native, err := nativeSession("synthetic-codex", filepath.Join(runDir, "tasks", "alpha", "review"), "", env, false)
				if err != nil {
					t.Fatal(err)
				}
				const session = "smoke-synthetic-review"
				result.Native, result.SessionID = native, session
				result.Detail, result.CleanupDetail = "process group has survivors", "process group has survivors"
				originalResult, err := json.Marshal(result)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(resultPath, originalResult, 0600); err != nil {
					t.Fatal(err)
				}
				snap := before
				snap.CurrentOperation.Native, snap.CurrentOperation.SessionID = native, session
				snap.CurrentOperation.CleanupDetail = result.CleanupDetail
				snap.Sessions[revSessionKey("alpha")] = session
				recordReviewSession(snap.Sessions, session)
				snap.RunActiveMs = 62362
				snap.RunActiveIncomplete = true
				snap.UncertainBudgetMs = 254271
				task := &snap.Tasks[0]
				task.ActiveMs, task.UncertainBudgetMs, task.ActiveIncomplete = 61753, 254271, true
				// These v1 single-task fields were absent in the smoke checkpoint.
				snap.ApprovedTip = ""
				task.Attempt, task.VerificationCheckout, task.WorktreeParent, task.ReviewHead = "", "", "", ""
				task.GateOpSeqs, task.LastOperationSeq = nil, 0
				snapshotData, err := json.Marshal(snap)
				if err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(state.SnapshotPath(f.stateDir, runID), snapshotData, 0600); err != nil {
					t.Fatal(err)
				}
				// Corroborate the base and recover the attempt on plain resume.
				// Plain resume must hold without launches.
				devs := map[string]*FakeDeveloper{"alpha": {Steps: []DeveloperStep{{Summary: "should not run"}}}}
				revs := map[string]*FakeReviewer{"alpha": {Steps: []ReviewStep{{Verdict: "approved"}}}}
				opts := ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv, Developers: devs, Reviewers: revs}
				for range 2 {
					out, err := ResumePlan(t.Context(), opts)
					if err != nil || out.RunStatus != state.RunPaused {
						t.Fatalf("smoke plain resume did not hold: %+v %v", out, err)
					}
				}
				after := mustLoadSnapshot(t, f.stateDir, runID)
				if len(after.ReviewHistory) != 0 {
					t.Fatalf("plain resume accepted the raw verdict: %+v", after.ReviewHistory)
				}
				if after.UncertainBudgetMs != 254271 || after.Tasks[0].UncertainBudgetMs != 254271 ||
					after.RunActiveMs != 62362 || after.Tasks[0].ActiveMs != 61753 || after.OpSeqHighWater != op.Seq ||
					after.Sessions[revSessionKey("alpha")] != session || after.Reservations.ReviewCycles["alpha"] != 1 {
					t.Fatal("plain resume changed the smoke ledger")
				}
				if after.ApprovedTip != res.BaseCommit || after.Reservations.ReviewerInvocations != 1 || after.Reservations.DeveloperInvocations != 1 {
					t.Fatalf("plain resume did not corroborate the base tip")
				}
				if after.Tasks[0].Attempt != original.Attempt || after.Tasks[0].Candidate != original.Candidate {
					t.Fatalf("plain resume did not recover the attempt from the seal binding")
				}
				// Attested retry preserves the original failure and budget debit.
				devs["alpha"] = &FakeDeveloper{Steps: []DeveloperStep{{Summary: "retry"}}}
				revs["alpha"] = &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved", Session: session, Summary: "ok", Decisions: []string{"ship"}}}}
				beforeHistory := len(after.GateHistory)
				opts.Recover = action
				out, err := ResumePlan(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				settled := mustLoadSnapshot(t, f.stateDir, runID)
				if settled.UncertainBudgetMs != 254271 || settled.Tasks[0].UncertainBudgetMs != 254271 ||
					settled.Reservations.DeveloperInvocations != 1 || settled.Sessions[revSessionKey("alpha")] != session {
					t.Fatalf("settlement changed budget or repeated development: %+v", settled.Reservations)
				}
				if resultBytes, err := os.ReadFile(resultPath); err != nil || string(resultBytes) != string(originalResult) {
					t.Fatalf("uncertain review result changed: %v", err)
				}
				if rawBytes, err := os.ReadFile(rawPath); err != nil || string(rawBytes) != string(raw) {
					t.Fatalf("raw final artifact changed: %v", err)
				}
				if err := workspace.CheckRecoveredCandidate(runDir, res.RepoRoot, "alpha", original.Attempt, original.Candidate); err != nil {
					t.Fatal(err)
				}
				switch action {
				case RecoverRetry:
					if out.RunStatus != state.RunCompleted || settled.ApprovedTip != original.Candidate ||
						settled.Tasks[0].Attempt != original.Attempt || len(settled.GateHistory) != beforeHistory+1 ||
						settled.Reservations.ReviewerInvocations != 2 || settled.Reservations.ReviewCycles["alpha"] != 2 || len(settled.ReviewHistory) != 1 {
						t.Fatalf("retry did not verify and approve only the anchored candidate: %+v", settled.Tasks)
					}
				case RecoverBlock:
					if out.RunStatus != state.RunCompletedWithBlocked || settled.ApprovedTip != res.BaseCommit ||
						settled.Tasks[0].State != state.TaskBlocked || len(settled.GateHistory) != beforeHistory ||
						settled.Reservations.ReviewerInvocations != 1 || settled.Reservations.ReviewCycles["alpha"] != 1 || len(settled.ReviewHistory) != 0 {
						t.Fatalf("block consumed or accepted held review evidence: %+v", settled.Tasks)
					}
				}
			})
		}
	})

	t.Run("writer killed at publication boundaries", func(t *testing.T) {
		testReconcilePlanPublication(t, true)
	})

	t.Run("publication crash windows settle once", func(t *testing.T) {
		f, res, _, _ := resumeFixture(t, []planTestTask{{id: "alpha"}}, 1)
		w := createRunningForResume(t, f, res)
		runID := w.RunID()
		runDir := state.RunDir(res.StateRoot, runID)
		store, err := workspace.ReopenStore(runDir, res.RepoRoot, res.GitPath, res.BaseCommit)
		if err != nil {
			t.Fatal(err)
		}
		devPath, err := store.PrepareDevAt(t.Context(), "alpha", "", res.BaseCommit, f.parentEnv)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(devPath, "approved.txt"), []byte("approved\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		candidate, _, err := store.SealAt(t.Context(), "alpha", "", res.BaseCommit, "a1", "feat: alpha", f.parentEnv)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnsureVerify(t.Context(), "alpha", candidate, "a1", f.parentEnv); err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnsureReview(t.Context(), "alpha", "", candidate, f.parentEnv); err != nil {
			t.Fatal(err)
		}
		snap := w.Snapshot()
		snap.ApprovedTip = res.BaseCommit
		for i := range snap.Tasks {
			if snap.Tasks[i].ID == "alpha" {
				snap.Tasks[i].State = state.TaskReviewing
				snap.Tasks[i].Candidate = candidate
				snap.Tasks[i].TaskParent = res.BaseCommit
				snap.Tasks[i].Attempt = "a1"
				snap.Tasks[i].WorkspacePath = devPath
				snap.Tasks[i].GateOpSeqs = []uint64{1}
				snap.Tasks[i].ReviewOpSeq = 2
			}
		}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		// Gate + review proof.
		snap = w.Snapshot()
		snap.CurrentOperation = &state.Operation{Seq: 1, Kind: state.OpVerify, State: state.OpIntended, TaskID: "alpha", TaskParent: res.BaseCommit, Candidate: candidate, Attempt: "a1"}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.StoreResult(state.Result{Version: state.SnapshotVersion, Seq: 1, RunID: runID, Kind: state.OpVerify, TaskID: "alpha", TaskParent: res.BaseCommit, Candidate: candidate, Attempt: "a1", Phase: "verify:common", Passed: true, Cleanup: state.CleanupConfirmed}); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.ResultRefs = append(snap.ResultRefs, 1)
		snap.GateHistory = append(snap.GateHistory, state.GateEvidence{OpSeq: 1, TaskID: "alpha", GateName: "common", Passed: true, ResultSeq: 1})
		snap.CurrentOperation = nil
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		reviewOp := state.PaidReviewIntent(2, "alpha", 1000)
		reviewOp.TaskParent, reviewOp.Candidate, reviewOp.Attempt = res.BaseCommit, candidate, "a1"
		snap.CurrentOperation = reviewOp
		snap.Reservations.ReviewerInvocations++
		snap.Reservations.ReviewCycles["alpha"]++
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.StoreResult(state.Result{Version: state.SnapshotVersion, Seq: 2, RunID: runID, Kind: state.OpReview, TaskID: "alpha", TaskParent: res.BaseCommit, Candidate: candidate, Attempt: "a1", Phase: "review", Passed: true, Detail: "approved", Cleanup: state.CleanupConfirmed, SessionID: "sess-review-2"}); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.ResultRefs = append(snap.ResultRefs, 2)
		snap.CurrentOperation = nil
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.CurrentOperation = &state.Operation{Seq: 3, Kind: state.OpGit, State: state.OpIntended, TaskID: "alpha", TaskParent: res.BaseCommit, Candidate: candidate, Attempt: "a1"}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.StoreResult(state.Result{Version: state.SnapshotVersion, Seq: 3, RunID: runID, Kind: state.OpGit, TaskID: "alpha", TaskParent: res.BaseCommit, Candidate: candidate, Attempt: "a1", Phase: "git:review-checkout", Passed: true, Cleanup: state.CleanupConfirmed}); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.ResultRefs = append(snap.ResultRefs, 3)
		snap.ReviewHistory = append(snap.ReviewHistory, state.VerdictEvidence{OpSeq: 2, TaskID: "alpha", Verdict: state.VerdictApproved, Candidate: candidate, ResultSeq: 2, CheckoutCheckSeq: 3})
		snap.CurrentOperation = nil
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		// Publish intent, crash before ref CAS (old tip).
		snap = w.Snapshot()
		reviewSeq := uint64(2)
		snap.CurrentOperation = &state.Operation{Seq: 4, Kind: state.OpPublish, State: state.OpIntended, TaskID: "alpha", TaskParent: res.BaseCommit, Candidate: candidate, GateOpSeqs: []uint64{1}, ReviewOpSeq: &reviewSeq, ExpectedOld: res.BaseCommit, ExpectedNew: candidate, Attempt: "a1", InFlightAllowanceMs: 1000}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		crashResumeWriter(t, res.StateRoot, runID, "pending publication", 4)
		opts := ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv}
		out, err := ResumePlan(t.Context(), opts)
		if err != nil {
			t.Fatal(err)
		}
		after := mustLoadSnapshot(t, f.stateDir, out.RunID)
		if out.RunStatus != state.RunCompleted || after.ApprovedTip != candidate || after.Tasks[0].State != state.TaskApproved ||
			after.PendingPublication != nil || after.OpSeqHighWater != 5 || after.Reservations.ReviewerInvocations != 1 {
			t.Fatalf("did not recover exactly the pending publication: %+v", after)
		}
		if _, err := ResumePlan(t.Context(), opts); !errors.Is(err, ErrResumeInapplicable) {
			t.Fatalf("published transaction replayed: %v", err)
		}
	})

	t.Run("budgets sessions and fake clock exclude between writer time", func(t *testing.T) {
		fixed := time.Now()
		f, res, devs, revs := resumeFixture(t, []planTestTask{{id: "alpha"}}, 1)
		w := createRunningForResume(t, f, res)
		runID := w.RunID()
		snap := w.Snapshot()
		snap.RunActiveMs = 1000
		snap.Tasks[0].ActiveMs = 800
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		later := fixed.Add(10 * time.Hour)
		devs["alpha"] = &FakeDeveloper{Steps: []DeveloperStep{{Action: writeFileAction("a.txt", "v\n"), Summary: "v"}}}
		revs["alpha"] = &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved", Summary: "ok", Decisions: []string{"ship"}}}}
		out, err := ResumePlan(context.Background(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv, Developers: devs, Reviewers: revs, Now: func() time.Time { return later }})
		if err != nil {
			t.Fatal(err)
		}
		_ = out
		after := mustLoadSnapshot(t, f.stateDir, runID)
		if after.RunActiveMs != 1000 || after.Tasks[0].ActiveMs != 800 || out.RunStatus != state.RunCompleted {
			t.Fatalf("between-writer interval or real subprocess clock changed measured totals: run=%d task=%d status=%s",
				after.RunActiveMs, after.Tasks[0].ActiveMs, out.RunStatus)
		}
	})

	t.Run("entry and integrity", func(t *testing.T) {
		f, res, _, _ := resumeFixture(t, []planTestTask{{id: "alpha"}}, 1)
		w := createRunningForResume(t, f, res)
		runID := w.RunID()
		// Live writer blocks resume.
		if _, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv}); err == nil {
			t.Fatalf("live writer did not block resume")
		} else if !errors.Is(err, state.ErrLocked) {
			t.Fatalf("live writer error = %v, want ErrLocked", err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		// Created, paused and writerless running are eligible; each
		// terminal status is inapplicable.
		for _, status := range []string{state.RunCreated, state.RunPaused, state.RunRunning} {
			w2, err := state.Acquire(f.stateDir, runID)
			if err != nil {
				t.Fatal(err)
			}
			snap := w2.Snapshot()
			snap.RunStatus = status
			snap.Revision++
			if err := w2.Save(snap); err != nil {
				t.Fatal(err)
			}
			w2.Close()
			if _, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv, Developers: map[string]*FakeDeveloper{"alpha": {}}, Reviewers: map[string]*FakeReviewer{"alpha": {}}}); err != nil && strings.Contains(err.Error(), "inapplicable") {
				t.Fatalf("eligible status %q rejected: %v", status, err)
			}
		}
		for _, status := range []string{state.RunCompleted, state.RunCompletedWithBlocked, state.RunFailed, state.RunStopped} {
			w2, err := state.Acquire(f.stateDir, runID)
			if err != nil {
				t.Fatal(err)
			}
			snap := w2.Snapshot()
			snap.RunStatus = status
			snap.Revision++
			if err := w2.Save(snap); err != nil {
				t.Fatal(err)
			}
			w2.Close()
			if _, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv}); err == nil || !strings.Contains(err.Error(), "inapplicable") {
				t.Fatalf("terminal %q resume error = %v, want inapplicable", status, err)
			}
		}
		// Config drift fails with approval mismatch.
		w3, err := state.Acquire(f.stateDir, runID)
		if err != nil {
			t.Fatal(err)
		}
		snap := w3.Snapshot()
		snap.RunStatus = state.RunPaused
		snap.Revision++
		if err := w3.Save(snap); err != nil {
			t.Fatal(err)
		}
		w3.Close()
		os.Remove(res.ConfigPath)
		if _, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv}); err == nil || !strings.Contains(err.Error(), "approval drift") {
			t.Fatalf("drift error = %v, want approval drift", err)
		}
		// Stop survives a plain hold and wins after attestation without
		// reopening config or either of the pinned agent executables.
		w4, err := state.Acquire(f.stateDir, runID)
		if err != nil {
			t.Fatal(err)
		}
		snap = w4.Snapshot()
		snap.RunStatus, snap.StopReason = state.RunPaused, "stop requested by operator"
		seq := snap.OpSeqHighWater + 1
		op := state.PaidIntent(seq, state.OpDevelop, "alpha", state.RoleDeveloper, 1000)
		op.TaskParent = res.BaseCommit
		snap.Tasks[0].State = state.TaskImplementing
		snap.Operations = append(snap.Operations, op)
		snap.Reservations.DeveloperInvocations++
		snap.Reservations.DeveloperAttempts["alpha"]++
		saveRecoveryFixture(t, w4, snap)
		if err := w4.Close(); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{res.DevPath, res.RevPath} {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
		opts := ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv}
		out, err := ResumePlan(t.Context(), opts)
		if err != nil || out.RunStatus != state.RunPaused {
			t.Fatalf("unsettled stop: %+v %v", out, err)
		}
		opts.Recover = RecoverRetry
		out, err = ResumePlan(t.Context(), opts)
		if err != nil || out.RunStatus != state.RunStopped {
			t.Fatalf("pending stop after attestation: %+v %v", out, err)
		}
		stopped := mustLoadSnapshot(t, f.stateDir, runID)
		if stopped.OpSeqHighWater != seq || stopped.HasUnresolvedExecution() {
			t.Fatalf("stop continued execution: %+v", stopped)
		}
		// Corrupt state fails closed with an integrity error.
		snapPath := state.SnapshotPath(f.stateDir, runID)
		if err := os.WriteFile(snapPath, []byte("{invalid"), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv}); err == nil {
			t.Fatalf("corrupt state did not fail")
		}
	})

	t.Run("executable drift and unsafe worktree fail closed", func(t *testing.T) {
		f, res, _, _ := resumeFixture(t, []planTestTask{{id: "alpha"}}, 1)
		w := createRunningForResume(t, f, res)
		runID := w.RunID()
		snap := w.Snapshot()
		seq := snap.OpSeqHighWater + 1
		op := state.PaidIntent(seq, state.OpDevelop, "alpha", state.RoleDeveloper, 60000)
		op.TaskParent = res.BaseCommit
		snap.Operations = append(snap.Operations, op)
		snap.Reservations.DeveloperAttempts["alpha"]++
		snap.Reservations.DeveloperInvocations++
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		// Executable drift blocks before any launch.
		orig, _ := os.ReadFile(res.DevPath)
		os.WriteFile(res.DevPath, []byte("#!/bin/sh\nexit 0\ndrift\n"), 0o755)
		if _, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, Recover: RecoverRetry, ParentEnv: f.parentEnv, Developers: map[string]*FakeDeveloper{"alpha": {}}, Reviewers: map[string]*FakeReviewer{"alpha": {}}}); err == nil || !strings.Contains(err.Error(), "approval drift") {
			t.Fatalf("executable drift error = %v, want approval drift", err)
		}
		os.WriteFile(res.DevPath, orig, 0o755)
		// Unsafe worktree ownership retains the hold; attestation cannot resolve it.
		w2, err := state.Acquire(f.stateDir, runID)
		if err != nil {
			t.Fatal(err)
		}
		snap = w2.Snapshot()
		foreign := filepath.Join(state.RunDir(res.StateRoot, runID), "tasks", "alpha", "dev")
		if err := os.MkdirAll(foreign, 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(foreign, ".git"), []byte("gitdir: "+filepath.Join(f.repoDir, ".git")+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		snap.Tasks[0].WorkspacePath = foreign
		snap.Revision++
		if err := w2.Save(snap); err != nil {
			t.Fatal(err)
		}
		w2.Close()
		out, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, Recover: RecoverBlock, ParentEnv: f.parentEnv, Developers: map[string]*FakeDeveloper{"alpha": {}}, Reviewers: map[string]*FakeReviewer{"alpha": {}}})
		if !errors.Is(err, ErrResumeIntegrity) {
			t.Fatal(err)
		}
		if out.RunStatus != state.RunPaused {
			t.Fatalf("unsafe worktree status = %q, want paused hold", out.RunStatus)
		}
		after := mustLoadSnapshot(t, f.stateDir, runID)
		if after.Tasks[0].State == state.TaskBlocked {
			t.Fatalf("unsafe worktree must not block without repairing evidence")
		}
	})

	t.Run("launch block preserves files independent task proceeds", func(t *testing.T) {
		f, res, _, _ := resumeFixture(t, []planTestTask{{id: "alpha"}, {id: "beta"}}, 1)
		w := createRunningForResume(t, f, res)
		runID := w.RunID()
		runDir := state.RunDir(res.StateRoot, runID)
		store, err := workspace.ReopenStore(runDir, res.RepoRoot, res.GitPath, res.BaseCommit)
		if err != nil {
			t.Fatal(err)
		}
		devPath, err := store.PrepareDevAt(t.Context(), "alpha", "", res.BaseCommit, f.parentEnv)
		if err != nil {
			t.Fatal(err)
		}
		snap := w.Snapshot()
		for i := range snap.Tasks {
			if snap.Tasks[i].ID == "alpha" {
				snap.Tasks[i].State = state.TaskImplementing
				snap.Tasks[i].WorkspacePath = devPath
				snap.Tasks[i].TaskParent = res.BaseCommit
				snap.Tasks[i].WorktreeParent = res.BaseCommit
			}
		}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(devPath, "keep.txt"), []byte("keep\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		testGit(t, devPath, "add", "keep.txt")
		snap = w.Snapshot()
		seq := snap.OpSeqHighWater + 1
		op := state.PaidIntent(seq, state.OpDevelop, "alpha", state.RoleDeveloper, 60000)
		op.TaskParent = res.BaseCommit
		snap.Operations = append(snap.Operations, op)
		snap.Reservations.DeveloperAttempts["alpha"]++
		snap.Reservations.DeveloperInvocations++
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		devs := map[string]*FakeDeveloper{
			"alpha": {Steps: []DeveloperStep{{Summary: "should not run"}}},
			"beta":  {Steps: []DeveloperStep{{Action: writeFileAction("beta.txt", "beta\n"), Summary: "beta"}}},
		}
		revs := map[string]*FakeReviewer{
			"alpha": {Steps: []ReviewStep{{Verdict: "approved"}}},
			"beta":  {Steps: []ReviewStep{{Verdict: "approved", Summary: "ok", Decisions: []string{"ship"}}}},
		}
		out, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, Recover: RecoverBlock, ParentEnv: f.parentEnv, Developers: devs, Reviewers: revs})
		if err != nil {
			t.Fatal(err)
		}
		_ = out
		after := mustLoadSnapshot(t, f.stateDir, runID)
		var alpha, beta state.TaskState
		for _, task := range after.Tasks {
			if task.ID == "alpha" {
				alpha = task
			}
			if task.ID == "beta" {
				beta = task
			}
		}
		if alpha.State != state.TaskBlocked {
			t.Fatalf("alpha state = %q, want blocked", alpha.State)
		}
		if got := strings.TrimSpace(testGit(t, devPath, "diff", "--cached", "--name-only")); got != "keep.txt" {
			t.Fatalf("block changed the index: %q", got)
		}
		if _, err := os.Stat(filepath.Join(devPath, "keep.txt")); err != nil {
			t.Fatalf("block removed files: %v", err)
		}
		if beta.State != state.TaskApproved || beta.TaskParent != res.BaseCommit {
			t.Fatalf("independent beta state = %q, want approved from the approved tip", beta.State)
		}
	})

	t.Run("multiple outstanding deterministic no duplicate usage second interruption", func(t *testing.T) {
		f, res, _, _ := resumeFixture(t, []planTestTask{{id: "alpha"}, {id: "beta"}}, 2)
		w := createRunningForResume(t, f, res)
		runID := w.RunID()
		// Two outstanding intents: one provably settled (seal with
		// confirmed result), one uncertain (develop without result).
		runDir := state.RunDir(res.StateRoot, runID)
		store, err := workspace.ReopenStore(runDir, res.RepoRoot, res.GitPath, res.BaseCommit)
		if err != nil {
			t.Fatal(err)
		}
		devPath, err := store.PrepareDevAt(t.Context(), "alpha", "", res.BaseCommit, f.parentEnv)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(devPath, "a.txt"), []byte("a\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		candidate, _, err := store.SealAt(t.Context(), "alpha", "", res.BaseCommit, "a1", "feat: alpha", f.parentEnv)
		if err != nil {
			t.Fatal(err)
		}
		_ = candidate
		snap := w.Snapshot()
		snap.ApprovedTip = res.BaseCommit
		snap.RunActiveMs = 3000
		for i := range snap.Tasks {
			snap.Tasks[i].ActiveMs = 1000
		}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		// Settled seal for alpha (seq1) with confirmed result.
		snap = w.Snapshot()
		snap.CurrentOperation = &state.Operation{Seq: 1, Kind: state.OpGit, TaskID: "alpha", State: state.OpIntended, TaskParent: res.BaseCommit, Candidate: candidate, Attempt: "a1"}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.StoreResult(state.Result{Version: state.SnapshotVersion, Seq: 1, RunID: runID, Kind: state.OpGit, TaskID: "alpha", TaskParent: res.BaseCommit, Candidate: candidate, Attempt: "a1", Phase: "git", Detail: "sealed", Passed: true, Cleanup: state.CleanupConfirmed}); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.ResultRefs = append(snap.ResultRefs, 1)
		snap.CurrentOperation = nil
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		// Uncertain develop for beta (seq2) without result, under Operations.
		snap = w.Snapshot()
		op := state.PaidIntent(2, state.OpDevelop, "beta", state.RoleDeveloper, 5000)
		op.TaskParent = res.BaseCommit
		op.RunActiveAtIntentMs = 1200
		op.TaskActiveAtIntentMs = 200
		snap.Operations = append(snap.Operations, op)
		snap.Reservations.DeveloperAttempts["beta"]++
		snap.Reservations.DeveloperInvocations++
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		devs := map[string]*FakeDeveloper{"alpha": {}, "beta": {}}
		revs := map[string]*FakeReviewer{"alpha": {}, "beta": {}}
		first, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv, Developers: devs, Reviewers: revs})
		if err != nil {
			t.Fatal(err)
		}
		if first.RunStatus != state.RunPaused {
			t.Fatalf("first pass status = %q, want paused", first.RunStatus)
		}
		second, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv, Developers: devs, Reviewers: revs})
		if err != nil {
			t.Fatal(err)
		}
		if second.RunStatus != first.RunStatus || len(second.Tasks) != len(first.Tasks) {
			t.Fatalf("reconciliation not deterministic: %+v vs %+v", first, second)
		}
		after := mustLoadSnapshot(t, f.stateDir, runID)
		// No duplicate usage for the settled seal (unpaid Git records none).
		if len(after.Usage) != 0 && after.Usage[state.RoleDeveloper].Invocations != 0 {
			t.Fatalf("duplicate usage: %+v", after.Usage)
		}
		if err := state.CheckLaunchAllowed(f.stateDir); !errors.Is(err, state.ErrFenced) {
			t.Fatalf("shared hold did not fence the root: %v", err)
		}
		// Second interruption between attestation and settlement.
		attested, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, Recover: RecoverRetry, ParentEnv: f.parentEnv, Developers: map[string]*FakeDeveloper{"alpha": {}, "beta": {Steps: []DeveloperStep{{Action: writeFileAction("b.txt", "b\n")}}}}, Reviewers: map[string]*FakeReviewer{"alpha": {}, "beta": {Steps: []ReviewStep{{Verdict: "approved", Summary: "ok", Decisions: []string{"ship"}}}}}})
		if err != nil {
			// Attestation may hold if the beta checkout is not yet prepared;
			// the durable fence must still hold.
			if !strings.Contains(err.Error(), "execution backend") && !strings.Contains(err.Error(), "checkout") {
				t.Fatal(err)
			}
		}
		_ = attested
		afterAttest := mustLoadSnapshot(t, f.stateDir, runID)
		if afterAttest.HasUnresolvedExecution() {
			// Plain resume after the interruption must still hold.
			plain, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv, Developers: devs, Reviewers: revs})
			if err != nil {
				t.Fatal(err)
			}
			if plain.RunStatus != state.RunPaused {
				t.Fatalf("post-interruption plain resume = %q, want paused", plain.RunStatus)
			}
		}
	})

	t.Run("writer killed during attestation", func(t *testing.T) {
		for _, mode := range []string{"attestation result", "attestation snapshot", "uncertain orphan"} {
			t.Run(mode, func(t *testing.T) {
				f, res, _, _ := resumeFixture(t, []planTestTask{{id: "alpha"}}, 1)
				other, err := state.CreateRunFromValidation(f.stateDir, res)
				if err != nil {
					t.Fatal(err)
				}
				otherID := other.RunID()
				if err := other.Close(); err != nil {
					t.Fatal(err)
				}
				w := createRunningForResume(t, f, res)
				runID := w.RunID()
				snap := w.Snapshot()
				op := state.PaidIntent(1, state.OpDevelop, "alpha", state.RoleDeveloper, 1000)
				op.TaskParent = res.BaseCommit
				snap.Operations = append(snap.Operations, op)
				snap.Reservations.DeveloperInvocations++
				snap.Reservations.DeveloperAttempts["alpha"]++
				saveRecoveryFixture(t, w, snap)
				if mode == "uncertain orphan" {
					snap = w.Snapshot()
					op = snap.Operations[0]
					op.PID, op.PGID, op.State = 12345, 12345, state.OpStarted
					saveRecoveryFixture(t, w, snap)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				crashResumeWriter(t, f.stateDir, runID, mode, 1)
				opts := ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv}
				for i := 0; i < 2; i++ {
					out, err := ResumePlan(t.Context(), opts)
					if err != nil || out.RunStatus != state.RunPaused {
						t.Fatalf("plain pass %d: %+v, %v", i, out, err)
					}
				}
				if mode == "uncertain orphan" {
					crashResumeWriter(t, res.StateRoot, runID, "completed cleanup", 1)
				}
				opts.Recover = RecoverRetry
				out, err := ResumePlan(t.Context(), opts)
				if err != nil || out.RunStatus != state.RunPaused {
					t.Fatalf("conflicting action replaced block: %+v, %v", out, err)
				}
				launched := false
				out, err = ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: otherID, ParentEnv: f.parentEnv,
					Developer: &FakeDeveloper{Steps: []DeveloperStep{{Action: func(DeveloperRequest) error { launched = true; return nil }}}},
					Reviewer:  &FakeReviewer{}})
				if err != nil || out.RunStatus != state.RunPaused || launched || mustLoadSnapshot(t, f.stateDir, otherID).OpSeqHighWater != 0 {
					t.Fatalf("second run admitted before settlement: %+v %v", out, err)
				}
				opts.Recover = RecoverBlock
				out, err = ResumePlan(t.Context(), opts)
				if err != nil || out.RunStatus != state.RunCompletedWithBlocked {
					t.Fatalf("recorded block did not settle: %+v %v", out, err)
				}
				after := mustLoadSnapshot(t, f.stateDir, runID)
				if after.HasUnresolvedExecution() || after.Reservations.DeveloperInvocations != 1 || !slices.Equal(after.ResultRefs, []uint64{1}) {
					t.Fatalf("settlement changed durable ledger: %+v", after)
				}
				if mode == "uncertain orphan" && (after.Usage[state.RoleDeveloper].InputTokens != 7 || after.UncertainBudgetMs != 800) {
					t.Fatalf("uncertain orphan observed more or less than once: usage=%+v debit=%d", after.Usage, after.UncertainBudgetMs)
				}
			})
		}
	})

	t.Run("persisted uncertainty enforces exhausted budget", func(t *testing.T) {
		for _, scope := range []string{"run", "task"} {
			t.Run(scope, func(t *testing.T) {
				f, res, devs, revs := resumeFixture(t, []planTestTask{{id: "alpha"}}, 1)
				w := createRunningForResume(t, f, res)
				runID := w.RunID()
				snap := w.Snapshot()
				if scope == "run" {
					snap.UncertainBudgetMs = res.Config.Limits.RunTimeout.Milliseconds()
				} else {
					snap.Tasks[0].UncertainBudgetMs = res.Config.Limits.TaskTimeout.Milliseconds()
				}
				saveRecoveryFixture(t, w, snap)
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				fixed := time.Now().Add(12 * time.Hour)
				out, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv,
					Developers: devs, Reviewers: revs, Now: func() time.Time { return fixed }})
				if err != nil || out.RunStatus != state.RunCompletedWithBlocked {
					t.Fatalf("exhausted %s budget: %+v %v", scope, out, err)
				}
				after := mustLoadSnapshot(t, f.stateDir, runID)
				if after.Reservations.DeveloperInvocations != 0 || after.Reservations.ReviewerInvocations != 0 ||
					after.RunActiveMs != 0 || after.Tasks[0].ActiveMs != 0 || after.UncertainBudgetMs != snap.UncertainBudgetMs ||
					after.Tasks[0].UncertainBudgetMs != snap.Tasks[0].UncertainBudgetMs {
					t.Fatalf("exhausted %s budget changed measured time or paid ledger: %+v", scope, after.Reservations)
				}
			})
		}
	})

	t.Run("required fake-native implementation session", func(t *testing.T) {
		for _, mode := range []string{"match", "missing", "workspace mismatch", "selector mismatch", "crash before result"} {
			t.Run(mode, func(t *testing.T) {
				f := setupSingle(t, `, "sessions": {"developer": "reuse"}`, []validate.Gate{{Name: "common", Argv: []string{"gate"}, Cwd: "."}}, nil)
				res := validateSingle(t, f)
				w := createRunningForResume(t, f, res)
				runID := w.RunID()
				runDir := state.RunDir(res.StateRoot, runID)
				store, err := reopenStore(w.Snapshot())
				if err != nil {
					t.Fatal(err)
				}
				path, err := store.PrepareDevAt(t.Context(), "alpha", "", res.BaseCommit, f.parentEnv)
				if err != nil {
					t.Fatal(err)
				}
				env, err := process.BuildEnv(f.parentEnv, res.Config.Developer.InheritEnv, res.Config.Developer.Env)
				if err != nil {
					t.Fatal(err)
				}
				native, err := nativeSession("fixture-adapter", path, "", env, true)
				if err != nil {
					t.Fatal(err)
				}
				if mode == "workspace mismatch" {
					native.Workspace = runDir
				}
				if mode == "selector mismatch" {
					native.StoreSelectors["HOME"] = runDir
				}
				id := "required-fixture-session"
				snap := w.Snapshot()
				task := &snap.Tasks[0]
				task.State, task.Implementer, task.WorkspacePath, task.WorktreeParent = state.TaskImplementing, "developer", path, res.BaseCommit
				if mode != "missing" && mode != "crash before result" {
					snap.Sessions[devSessionKey("alpha")] = id
				}
				op := state.PaidIntent(1, state.OpDevelop, "alpha", state.RoleDeveloper, 1000)
				op.TaskParent, op.Native = res.BaseCommit, native
				snap.Operations = append(snap.Operations, op)
				snap.Reservations.DeveloperInvocations++
				snap.Reservations.DeveloperAttempts["alpha"]++
				saveRecoveryFixture(t, w, snap)
				snap = w.Snapshot()
				op = snap.Operations[0]
				op.State, op.PID, op.PGID = state.OpStarted, 12345, 12345
				saveRecoveryFixture(t, w, snap)
				if mode != "crash before result" {
					snap = w.Snapshot()
					snap.Operations[0].SessionID = id
					saveRecoveryFixture(t, w, snap)
					if err := w.StoreResult(state.Result{Version: state.SnapshotVersion, Seq: 1, RunID: runID, Kind: state.OpDevelop,
						TaskID: "alpha", TaskParent: res.BaseCommit, Native: native, SessionID: id, PID: 12345, PGID: 12345,
						Phase: "develop", Cleanup: state.CleanupConfirmed}); err != nil {
						t.Fatal(err)
					}
					snap = w.Snapshot()
					snap.Operations = nil
					snap.ResultRefs = append(snap.ResultRefs, 1)
					saveRecoveryFixture(t, w, snap)
				}
				if err := w.Close(); err != nil {
					t.Fatal(err)
				}
				if mode == "crash before result" {
					crashResumeWriter(t, res.StateRoot, runID, "native session recorded", 1)
					if _, err := state.LoadResult(f.stateDir, runID, 1); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("fixture unexpectedly settled its native turn: %v", err)
					}
				}
				var received string
				dev := &FakeDeveloper{Steps: []DeveloperStep{{Action: func(r DeveloperRequest) error {
					received = r.ResumeID
					return writeFileAction("resumed.txt", "resumed\n")(r)
				}}}}
				rev := &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved"}}}
				opts := ResumeOptions{StateRoot: f.stateDir, RunID: runID, ParentEnv: f.parentEnv, Developer: dev, Reviewer: rev}
				if mode == "crash before result" {
					opts.Recover = RecoverRetry
				}
				out, err := ResumePlan(t.Context(), opts)
				if err != nil {
					t.Fatal(err)
				}
				after := mustLoadSnapshot(t, f.stateDir, runID)
				if mode == "crash before result" {
					result, err := state.LoadResult(f.stateDir, runID, 1)
					if err != nil || result.Phase != "attested-interruption" || result.Native == nil ||
						result.SessionID != id || !after.ReferencesResult(1) {
						t.Fatalf("fixture lost session evidence from interrupted native launch: %+v %v", result, err)
					}
				}
				if mode == "match" {
					if received != id || out.RunStatus != state.RunCompleted || after.Reservations.DeveloperInvocations != 2 {
						t.Fatalf("approved session was not reused: received=%q status=%s", received, out.RunStatus)
					}
				} else if out.RunStatus != state.RunCompletedWithBlocked || received != "" ||
					!strings.Contains(after.Tasks[0].BlockReason, "session_unverified") || after.Reservations.DeveloperInvocations != 1 {
					t.Fatalf("unverified session admitted a paid turn: status=%s task=%+v", out.RunStatus, after.Tasks[0])
				}
			})
		}
	})

	t.Run("publication foreign and no-change holds", func(t *testing.T) {
		f, res, _, _ := resumeFixture(t, []planTestTask{{id: "alpha"}}, 1)
		w := createRunningForResume(t, f, res)
		runID := w.RunID()
		runDir := state.RunDir(res.StateRoot, runID)
		store, err := workspace.ReopenStore(runDir, res.RepoRoot, res.GitPath, res.BaseCommit)
		if err != nil {
			t.Fatal(err)
		}
		devPath, err := store.PrepareDevAt(t.Context(), "alpha", "", res.BaseCommit, f.parentEnv)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(devPath, "x.txt"), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		candidate, _, err := store.SealAt(t.Context(), "alpha", "", res.BaseCommit, "a1", "feat: alpha", f.parentEnv)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnsureVerify(t.Context(), "alpha", candidate, "a1", f.parentEnv); err != nil {
			t.Fatal(err)
		}
		if _, err := store.EnsureReview(t.Context(), "alpha", "", candidate, f.parentEnv); err != nil {
			t.Fatal(err)
		}
		snap := w.Snapshot()
		snap.ApprovedTip = res.BaseCommit
		for i := range snap.Tasks {
			snap.Tasks[i].State = state.TaskReviewing
			snap.Tasks[i].Candidate = candidate
			snap.Tasks[i].TaskParent = res.BaseCommit
			snap.Tasks[i].Attempt = "a1"
			snap.Tasks[i].WorkspacePath = devPath
			snap.Tasks[i].GateOpSeqs = []uint64{1}
			snap.Tasks[i].ReviewOpSeq = 2
		}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.CurrentOperation = &state.Operation{Seq: 1, Kind: state.OpVerify, State: state.OpIntended, TaskID: "alpha", TaskParent: res.BaseCommit, Candidate: candidate, Attempt: "a1"}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.StoreResult(state.Result{Version: state.SnapshotVersion, Seq: 1, RunID: runID, Kind: state.OpVerify, TaskID: "alpha", TaskParent: res.BaseCommit, Candidate: candidate, Attempt: "a1", Phase: "verify:common", Passed: true, Cleanup: state.CleanupConfirmed}); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.ResultRefs = append(snap.ResultRefs, 1)
		snap.GateHistory = append(snap.GateHistory, state.GateEvidence{OpSeq: 1, TaskID: "alpha", GateName: "common", Passed: true, ResultSeq: 1})
		snap.CurrentOperation = nil
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		reviewOp := state.PaidReviewIntent(2, "alpha", 1000)
		reviewOp.TaskParent, reviewOp.Candidate, reviewOp.Attempt = res.BaseCommit, candidate, "a1"
		snap.CurrentOperation = reviewOp
		snap.Reservations.ReviewerInvocations++
		snap.Reservations.ReviewCycles["alpha"]++
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.StoreResult(state.Result{Version: state.SnapshotVersion, Seq: 2, RunID: runID, Kind: state.OpReview, TaskID: "alpha", TaskParent: res.BaseCommit, Candidate: candidate, Attempt: "a1", Phase: "review", Passed: true, Detail: "approved", Cleanup: state.CleanupConfirmed, SessionID: "sess-review-2"}); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.ResultRefs = append(snap.ResultRefs, 2)
		snap.CurrentOperation = nil
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.CurrentOperation = &state.Operation{Seq: 3, Kind: state.OpGit, State: state.OpIntended, TaskID: "alpha", TaskParent: res.BaseCommit, Candidate: candidate, Attempt: "a1"}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.StoreResult(state.Result{Version: state.SnapshotVersion, Seq: 3, RunID: runID, Kind: state.OpGit, TaskID: "alpha", TaskParent: res.BaseCommit, Candidate: candidate, Attempt: "a1", Phase: "git:review-checkout", Passed: true, Cleanup: state.CleanupConfirmed}); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.ResultRefs = append(snap.ResultRefs, 3)
		snap.ReviewHistory = append(snap.ReviewHistory, state.VerdictEvidence{OpSeq: 2, TaskID: "alpha", Verdict: state.VerdictApproved, Candidate: candidate, ResultSeq: 2, CheckoutCheckSeq: 3})
		snap.CurrentOperation = nil
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		// Foreign tip: move the approved ref to a foreign commit, then
		// crash with a pending publish. Attested retry must retain the hold.
		foreign := strings.TrimSpace(testGit(t, devPath, "-c", "user.name=Test", "-c", "user.email=t@t.t", "commit-tree", "HEAD^{tree}", "-p", res.BaseCommit, "-m", "foreign"))
		testGit(t, devPath, "update-ref", workspace.ApprovedRef, foreign)
		snap = w.Snapshot()
		reviewSeq := uint64(2)
		snap.CurrentOperation = &state.Operation{Seq: 4, Kind: state.OpPublish, State: state.OpIntended, TaskID: "alpha", TaskParent: res.BaseCommit, Candidate: candidate, GateOpSeqs: []uint64{1}, ReviewOpSeq: &reviewSeq, ExpectedOld: res.BaseCommit, ExpectedNew: candidate, Attempt: "a1"}
		snap.Revision++
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		devs := map[string]*FakeDeveloper{"alpha": {}}
		revs := map[string]*FakeReviewer{"alpha": {}}
		out, err := ResumePlan(t.Context(), ResumeOptions{StateRoot: f.stateDir, RunID: runID, Recover: RecoverRetry, ParentEnv: f.parentEnv, Developers: devs, Reviewers: revs})
		if !errors.Is(err, ErrResumeIntegrity) {
			t.Fatal(err)
		}
		if out.RunStatus != state.RunPaused {
			t.Fatalf("foreign tip retry status = %q, want paused hold", out.RunStatus)
		}
		after := mustLoadSnapshot(t, f.stateDir, runID)
		if after.ApprovedTip == candidate {
			t.Fatalf("foreign tip granted approval")
		}
		if err := state.CheckLaunchAllowed(f.stateDir); !errors.Is(err, state.ErrFenced) {
			t.Fatalf("foreign tip did not retain the root fence: %v", err)
		}
	})
}
