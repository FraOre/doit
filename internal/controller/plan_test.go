package controller

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
)

type planTestTask struct {
	id      string
	deps    []string
	gates   []string
	blocked bool
}

func planFixture(t *testing.T, tasks []planTestTask, concurrency int, gateBodies map[string]string) (singleFixture, *validate.Result, map[string]*FakeDeveloper, map[string]*FakeReviewer) {
	t.Helper()
	for i := range tasks {
		if len(tasks[i].gates) == 0 {
			tasks[i].gates = []string{"common"}
		}
	}
	gates := []validate.Gate{}
	seen := map[string]bool{}
	for _, task := range tasks {
		for _, name := range task.gates {
			if !seen[name] {
				gates = append(gates, validate.Gate{Name: name, Argv: []string{"gate"}, Cwd: "."})
				seen[name] = true
			}
		}
	}
	extra := ""
	if concurrency > 0 {
		extra = fmt.Sprintf(`, "limits": {"concurrent_developers": %d}`, concurrency)
	}
	f := setupSingle(t, extra, gates, gateBodies)
	planTasks := []any{}
	devs, revs := map[string]*FakeDeveloper{}, map[string]*FakeReviewer{}
	for _, task := range tasks {
		deps := task.deps
		if deps == nil {
			deps = []string{}
		}
		ver := []any{}
		for _, name := range task.gates {
			ver = append(ver, map[string]any{"name": name, "argv": []string{filepath.Join(f.binDir, "gate-"+name)}, "cwd": "."})
		}
		planTasks = append(planTasks, map[string]any{"id": task.id, "title": task.id, "instructions": "Implement " + task.id, "depends_on": deps, "acceptance_criteria": []string{"works: Works."}, "constraints": []string{}, "commit_message": "feat: " + task.id, "verification": ver})
		step := DeveloperStep{Action: writeFileAction(task.id+".txt", task.id+"\n")}
		if task.blocked {
			step.Outcome, step.BlockReason = "blocked", "cannot implement"
		}
		devs[task.id] = &FakeDeveloper{Steps: []DeveloperStep{step}}
		revs[task.id] = &FakeReviewer{Steps: []ReviewStep{{Verdict: "approved"}}}
	}
	data, err := json.Marshal(map[string]any{"version": 1, "title": "Plan", "objectives": []string{"o"}, "tasks": planTasks})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f.planPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	return f, validateSingle(t, f), devs, revs
}

func runPlanTest(t *testing.T, f singleFixture, res *validate.Result, devs map[string]*FakeDeveloper, revs map[string]*FakeReviewer) *PlanOutcome {
	t.Helper()
	out, err := RunPlan(t.Context(), StartOptions{Validation: res, StateRoot: f.stateDir, ParentEnv: f.parentEnv, Developers: devs, Reviewers: revs})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func TestSchedulePlan(t *testing.T) {
	t.Run("forward diamond and per-task gates", func(t *testing.T) {
		tasks := []planTestTask{{id: "delta", deps: []string{"beta", "gamma"}, gates: []string{"d"}}, {id: "beta", deps: []string{"alpha"}, gates: []string{"b1", "b2"}}, {id: "gamma", deps: []string{"alpha"}, gates: []string{"c"}}, {id: "alpha", gates: []string{"a"}}}
		f, res, devs, revs := planFixture(t, tasks, 1, nil)
		out := runPlanTest(t, f, res, devs, revs)
		if out.RunStatus != state.RunCompleted {
			t.Fatalf("run: %+v", out)
		}
		for _, task := range out.Tasks {
			if task.State != state.TaskApproved {
				t.Fatalf("task: %+v", task)
			}
		}
		got := strings.Fields(testGit(t, filepath.Join(state.RunDir(f.stateDir, out.RunID), "git"), "log", "--format=%s", out.ApprovedTip, "^"+f.head))
		want := strings.Fields("feat: delta feat: gamma feat: beta feat: alpha")
		if !reflect.DeepEqual(got, want) {
			t.Fatalf("approved order: %v", got)
		}
		var gateOrder []string
		for _, gate := range out.GateHistory {
			if !gate.Passed {
				t.Fatalf("failed gate: %+v", gate)
			}
			gateOrder = append(gateOrder, gate.TaskID+":"+gate.GateName)
		}
		if want := []string{"alpha:a", "beta:b1", "beta:b2", "gamma:c", "delta:d"}; !reflect.DeepEqual(gateOrder, want) {
			t.Fatalf("gate order: %v", gateOrder)
		}
		snap := mustLoadSnapshot(t, f.stateDir, out.RunID)
		if snap.RunStatus != out.RunStatus || snap.ApprovedTip != out.ApprovedTip || len(snap.ReviewHistory) != 4 {
			t.Fatalf("aggregate snapshot: %+v", snap)
		}
	})
	t.Run("blocked dependency preserves independent work", func(t *testing.T) {
		tasks := []planTestTask{{id: "alpha", blocked: true}, {id: "beta", deps: []string{"alpha"}}, {id: "gamma"}}
		f, res, devs, revs := planFixture(t, tasks, 1, nil)
		out := runPlanTest(t, f, res, devs, revs)
		if out.RunStatus != state.RunCompletedWithBlocked {
			t.Fatalf("run: %+v", out)
		}
		states := map[string]state.TaskState{}
		for _, task := range out.Tasks {
			states[task.ID] = task
		}
		if states["alpha"].State != state.TaskBlocked || states["beta"].State != state.TaskPending || !strings.Contains(states["beta"].WaitReason, "dependency_blocked") || states["gamma"].State != state.TaskApproved {
			t.Fatalf("tasks: %+v", states)
		}
		if out.Reservations.DeveloperAttempts["beta"] != 0 {
			t.Fatal("dependent task launched")
		}
		log := testGit(t, filepath.Join(state.RunDir(f.stateDir, out.RunID), "git"), "log", "--format=%s", out.ApprovedTip, "^"+f.head)
		if strings.TrimSpace(log) != "feat: gamma" {
			t.Fatalf("approved commits: %s", log)
		}
	})
	t.Run("blocked dependency chain stays pending and independent work continues", func(t *testing.T) {
		tasks := []planTestTask{{id: "alpha", blocked: true}, {id: "beta", deps: []string{"alpha"}}, {id: "delta", deps: []string{"beta"}}, {id: "gamma"}}
		f, res, devs, revs := planFixture(t, tasks, 2, nil)
		out := runPlanTest(t, f, res, devs, revs)
		if out.RunStatus != state.RunCompletedWithBlocked {
			t.Fatalf("run: %+v", out)
		}
		states := map[string]state.TaskState{}
		for _, task := range out.Tasks {
			states[task.ID] = task
		}
		if states["alpha"].State != state.TaskBlocked || states["beta"].State != state.TaskPending ||
			states["delta"].State != state.TaskPending || states["gamma"].State != state.TaskApproved {
			t.Fatalf("task states: %+v", states)
		}
		for _, id := range []string{"beta", "delta"} {
			if !strings.Contains(states[id].WaitReason, "dependency_blocked: alpha") {
				t.Fatalf("task %s missing transitive wait reason: %q", id, states[id].WaitReason)
			}
			if out.Reservations.DeveloperAttempts[id] != 0 {
				t.Fatalf("waiting task %s launched", id)
			}
		}
		if out.Reservations.DeveloperAttempts["gamma"] != 1 {
			t.Fatalf("independent task did not run: %+v", out.Reservations.DeveloperAttempts)
		}
	})
}

func TestSchedulePlanConcurrency(t *testing.T) {
	markers := t.TempDir()
	gate := fmt.Sprintf(`#!/bin/sh
for f in %q/active-*; do [ ! -e "$f" ] || exit 91; done
printf 'gate\n' >> %q/gates
`, markers, markers)
	tasks := []planTestTask{{id: "alpha", gates: []string{"common"}}, {id: "beta", gates: []string{"common"}}, {id: "gamma", gates: []string{"common"}}}
	f, _, devs, revs := planFixture(t, tasks, 2, map[string]string{"common": gate})
	dev := fmt.Sprintf(`#!/bin/sh
root=%q
task=${PWD%%/*}; task=${task##*/}
touch "$root/active-$task"
trap 'rm -f "$root/active-$task"' EXIT
waitfile() { n=0; while [ ! -f "$1" ]; do n=$((n+1)); [ "$n" -lt 1000 ] || exit 92; sleep 0.01; done; }
case "$task" in
 alpha) waitfile "$root/active-beta"; touch "$root/overlap" ;;
 beta) waitfile "$root/alpha-done" ;;
 gamma) waitfile "$root/review-alpha" ;;
esac
`, markers)
	review := fmt.Sprintf(`#!/bin/sh
root=%q
task=${PWD%%/*}; task=${task##*/}
if [ "$task" = alpha ]; then
 n=0; while [ ! -f "$root/active-gamma" ]; do n=$((n+1)); [ "$n" -lt 1000 ] || exit 93; sleep 0.01; done
 touch "$root/review-overlap" "$root/review-alpha"
fi
`, markers)
	// Beta exits only once the controller sees alpha's process settle.
	// This makes gamma wait for admission alongside alpha's review.
	devs["alpha"].Steps[0].Action = func(request DeveloperRequest) error {
		if err := writeFileAction("alpha.txt", "alpha\n")(request); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(markers, "alpha-done"), nil, 0o600)
	}
	var waiting state.TaskState
	revs["alpha"].Steps[0].Diagnostic = func(string) error {
		snap := mustLoadSnapshot(t, f.stateDir, currentRunIDForState(t, f.stateDir))
		waiting = *taskSnapshot(&snap, "beta")
		return nil
	}
	testWriteExe(t, f.binDir, "dev-tool", dev)
	testWriteExe(t, f.binDir, "rev-tool", review)
	res := validateSingle(t, f)
	out := runPlanTest(t, f, res, devs, revs)
	if out.RunStatus != state.RunCompleted {
		t.Fatalf("run: %+v", out)
	}
	if waiting.WaitReason != "integration_lane" || waiting.LastOperationSeq == 0 || waiting.IntegratedCheckpoint != "" {
		t.Fatalf("ready beta did not persist its integration wait and operation: %+v", waiting)
	}
	snap := mustLoadSnapshot(t, f.stateDir, out.RunID)
	if !slices.IsSorted(snap.ResultRefs) {
		t.Fatalf("result references are not in sequence order: %v", snap.ResultRefs)
	}
	for _, marker := range []string{"overlap", "review-overlap", "gates"} {
		if _, err := os.Stat(filepath.Join(markers, marker)); err != nil {
			t.Fatalf("missing %s: %v", marker, err)
		}
	}
	if len(out.GateHistory) != 3 || len(out.ReviewHistory) != 3 {
		t.Fatalf("evidence: gates=%+v reviews=%+v", out.GateHistory, out.ReviewHistory)
	}
	for _, task := range out.Tasks {
		if task.State != state.TaskApproved {
			t.Fatalf("task: %+v", task)
		}
	}
	log := testGit(t, filepath.Join(state.RunDir(f.stateDir, out.RunID), "git"), "log", "--format=%s", out.ApprovedTip, "^"+f.head)
	if strings.TrimSpace(log) != "feat: gamma\nfeat: beta\nfeat: alpha" {
		t.Fatalf("approved order: %s", log)
	}
}

func TestSchedulePlanIntegrationConflict(t *testing.T) {
	markers := t.TempDir()
	tasks := []planTestTask{{id: "alpha"}, {id: "beta"}, {id: "gamma"}}
	f, _, devs, revs := planFixture(t, tasks, 2, nil)
	script := fmt.Sprintf(`#!/bin/sh
root=%q
task=${PWD%%/*}; task=${task##*/}
touch "$root/started-$task"
if [ "$task" = alpha ] || [ "$task" = beta ]; then
 n=0; while [ ! -f "$root/started-alpha" ] || [ ! -f "$root/started-beta" ]; do n=$((n+1)); [ "$n" -lt 1000 ] || exit 92; sleep 0.01; done
fi
`, markers)
	testWriteExe(t, f.binDir, "dev-tool", script)
	devs["alpha"].Steps[0].Action = writeFileAction("base.txt", "alpha\n")
	devs["beta"].Steps[0].Action = writeFileAction("base.txt", "beta\n")
	res := validateSingle(t, f)
	out := runPlanTest(t, f, res, devs, revs)
	if out.RunStatus != state.RunCompletedWithBlocked {
		t.Fatalf("run: %+v", out)
	}
	states := map[string]state.TaskState{}
	for _, task := range out.Tasks {
		states[task.ID] = task
	}
	if states["alpha"].State != state.TaskApproved || states["beta"].State != state.TaskBlocked || !strings.Contains(states["beta"].BlockReason, "integration_conflict") || states["gamma"].State != state.TaskApproved {
		t.Fatalf("tasks: %+v", states)
	}
	log := testGit(t, filepath.Join(state.RunDir(f.stateDir, out.RunID), "git"), "log", "--format=%s", out.ApprovedTip, "^"+f.head)
	if strings.TrimSpace(log) != "feat: gamma\nfeat: alpha" {
		t.Fatalf("approved order: %s", log)
	}
}
