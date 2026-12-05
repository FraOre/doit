package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/FraOre/doit/internal/state"
	"github.com/FraOre/doit/internal/validate"
)

func TestLogFollow(t *testing.T) {
	secret := "SECRET-SENTINEL-logs-xyz-12345"
	ctrlRaw := "ok\x00bad\x1b[31mred\x07bell\nnewline\rcarriage\ttab"
	repoDir, planPath, configPath, stateDir, _ := setupCLIRepo(t)

	// Zero adapter calls: rewrite the approved executables with counting
	// wrappers that would fail loudly if invoked. Logs must never exec them.
	rawCfg, err := os.ReadFile(configPath)
	if err != nil {
		t.Fatal(err)
	}
	var cfgMap map[string]any
	if err := json.Unmarshal(rawCfg, &cfgMap); err != nil {
		t.Fatal(err)
	}
	launches := filepath.Join(t.TempDir(), "launches")
	devPath := cfgMap["developer"].(map[string]any)["argv"].([]any)[0].(string)
	revPath := cfgMap["reviewer"].(map[string]any)["argv"].([]any)[0].(string)
	for _, p := range []string{devPath, revPath} {
		if err := os.WriteFile(p, []byte("#!/bin/sh\necho called >> "+launches+"\nexit 1\n"), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	wd, _ := os.Getwd()
	res, err := validate.Validate(validate.Options{
		InvokingDir: wd, PlanFile: planPath, RepoDir: repoDir, ConfigFile: configPath,
		ParentEnv: os.Environ(), StateDir: stateDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	w, err := state.CreateRunFromValidation(stateDir, res)
	if err != nil {
		t.Fatal(err)
	}
	runID := w.RunID()
	// Plant a secret in snapshot fields that logs must never render:
	// session identity and a non-allowlisted stop reason. Control characters
	// go through the sanitized event detail path.
	snap := w.Snapshot()
	snap.Tasks = []state.TaskState{
		{ID: "alpha", State: state.TaskImplementing, WorkspacePath: "/tmp/should-never-appear"},
		{ID: "beta", State: state.TaskPending},
	}
	snap.StopReason = "private failure: " + secret
	snap.Revision++
	if err := w.Save(snap); err != nil {
		t.Fatal(err)
	}
	// Explicit lifecycle/operation events through the writer path.
	if err := w.AppendEvent("task", "alpha", 1, "implementing", "alpha started"); err != nil {
		t.Fatal(err)
	}
	if err := w.AppendEvent("task", "beta", 2, "pending", ctrlRaw); err != nil {
		t.Fatal(err)
	}
	if err := w.AppendEvent("operation", "alpha", 3, "completed", "phase verify passed"); err != nil {
		t.Fatal(err)
	}
	// Hold the writer to simulate a live writer for follow.
	// w stays open here; closing signals writer exit.

	t.Run("human and json filtering", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if got := run([]string{"--state-dir", stateDir, "logs", runID}, &stdout, &stderr); got != 0 {
			t.Fatalf("logs status=%d stderr=%q", got, stderr.String())
		}
		human := stdout.String()
		if !strings.Contains(human, "alpha") || !strings.Contains(human, "beta") {
			t.Fatalf("human missing tasks: %q", human)
		}
		assertNoLogsLeak(t, human+stderr.String(), secret)

		var jout, jerr bytes.Buffer
		if got := run([]string{"--state-dir", stateDir, "logs", runID, "--json"}, &jout, &jerr); got != 0 {
			t.Fatalf("logs json status=%d stderr=%q", got, jerr.String())
		}
		lines := nonEmptyLines(jout.String())
		if len(lines) == 0 {
			t.Fatalf("no JSON records")
		}
		var last uint64
		for i, line := range lines {
			var obj map[string]any
			if err := json.Unmarshal([]byte(line), &obj); err != nil {
				t.Fatalf("line %d invalid JSON %q: %v", i, line, err)
			}
			for _, k := range []string{"seq", "time", "run_id", "task_id", "operation_id", "kind", "reason_code", "detail"} {
				if _, ok := obj[k]; !ok {
					t.Fatalf("line %d missing field %q: %v", i, k, obj)
				}
			}
			if int(obj["version"].(float64)) != 1 {
				t.Fatalf("line %d version != 1", i)
			}
			if obj["run_id"] != runID {
				t.Fatalf("line %d run mismatch", i)
			}
			seq := uint64(obj["seq"].(float64))
			if seq <= last {
				t.Fatalf("records not ordered: %d after %d", seq, last)
			}
			last = seq
		}
		assertNoLogsLeak(t, jout.String()+jerr.String(), secret)
		// Task filtering in both modes.
		var fout, ferr bytes.Buffer
		if got := run([]string{"--state-dir", stateDir, "logs", runID, "--task", "alpha"}, &fout, &ferr); got != 0 {
			t.Fatalf("filter status=%d", got)
		}
		if strings.Contains(fout.String(), "beta") {
			t.Fatalf("human filter leaked beta: %q", fout.String())
		}
		if !strings.Contains(fout.String(), "alpha") {
			t.Fatalf("human filter missing alpha: %q", fout.String())
		}
		var jfout, jferr bytes.Buffer
		if got := run([]string{"--state-dir", stateDir, "logs", runID, "--task", "alpha", "--json"}, &jfout, &jferr); got != 0 {
			t.Fatalf("json filter status=%d", got)
		}
		for _, line := range nonEmptyLines(jfout.String()) {
			var obj map[string]any
			_ = json.Unmarshal([]byte(line), &obj)
			if obj["task_id"] != "alpha" {
				t.Fatalf("json filter leaked %v", obj)
			}
		}
		if strings.Contains(jfout.String()+jferr.String(), "beta") {
			t.Fatalf("json filter output mentions beta task")
		}
	})

	t.Run("append follow incomplete writer exit", func(t *testing.T) {
		var fout, ferr bytes.Buffer
		done := make(chan int, 1)
		go func() {
			done <- run([]string{"--state-dir", stateDir, "logs", runID, "--follow", "--json"}, &fout, &ferr)
		}()
		// Give follow time to publish the initial snapshot.
		time.Sleep(150 * time.Millisecond)
		// Append new complete records while following.
		if err := w.AppendEvent("task", "alpha", 4, "verifying", "followed alpha"); err != nil {
			t.Fatal(err)
		}
		if err := w.AppendEvent("task", "beta", 5, "verifying", "followed beta"); err != nil {
			t.Fatal(err)
		}
		// Incomplete trailing fragment: no newline, truncated JSON.
		evPath := state.EventsPath(stateDir, runID)
		f, err := os.OpenFile(evPath, os.O_WRONLY|os.O_APPEND, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		_, _ = f.WriteString(`{"version":1,"seq":9999,"incomplete":`)
		f.Close()
		// Allow follow to serve the new records and observe the fragment.
		time.Sleep(300 * time.Millisecond)
		// Writer exit must stop follow, including before reuse.
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case code := <-done:
			if code != 0 {
				t.Fatalf("follow status=%d stdout=%q stderr=%q", code, fout.String(), ferr.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("follow did not exit on writer exit; stdout=%q stderr=%q", fout.String(), ferr.String())
		}
		out := fout.String()
		if !strings.Contains(out, "followed alpha") || !strings.Contains(out, "followed beta") {
			t.Fatalf("follow missed appended records: %q", out)
		}
		// Incomplete tail skipped and reported without spoiling JSON stdout.
		for _, line := range nonEmptyLines(out) {
			var obj map[string]any
			if err := json.Unmarshal([]byte(line), &obj); err != nil {
				t.Fatalf("follow JSON spoiled by partial: %q err %v", line, err)
			}
			if _, ok := obj["seq"]; !ok {
				t.Fatalf("follow record missing seq: %q", line)
			}
		}
		if !strings.Contains(ferr.String(), "incomplete") {
			t.Fatalf("follow did not report partial tail: stderr=%q", ferr.String())
		}
		assertNoLogsLeak(t, out+ferr.String(), secret)
		// Reader never took the writer lock: a new writer can be acquired
		// immediately after follow exits (no reuse confusion).
		w2, err := state.Acquire(stateDir, runID)
		if err != nil {
			t.Fatalf("acquire after follow: %v", err)
		}
		// Resumed writer truncates the fragment and continues without replay.
		if err := w2.AppendEvent("task", "alpha", 0, "reviewing", "after resume"); err != nil {
			t.Fatal(err)
		}
		if err := w2.Close(); err != nil {
			t.Fatal(err)
		}
		var afterOut, afterErr bytes.Buffer
		if got := run([]string{"--state-dir", stateDir, "logs", runID, "--json"}, &afterOut, &afterErr); got != 0 {
			t.Fatalf("logs after resume status=%d", got)
		}
		if strings.Contains(afterOut.String(), `"seq":9999`) || strings.Contains(afterOut.String(), "incomplete") {
			t.Fatalf("fragment was replayed after resume: %q", afterOut.String())
		}
		if !strings.Contains(afterOut.String(), "after resume") {
			t.Fatalf("resumed event missing: %q", afterOut.String())
		}
		// Sequences stay ordered after resume.
		var last uint64
		for _, line := range nonEmptyLines(afterOut.String()) {
			var obj map[string]any
			_ = json.Unmarshal([]byte(line), &obj)
			seq := uint64(obj["seq"].(float64))
			if seq <= last {
				t.Fatalf("post-resume order violation %d after %d", seq, last)
			}
			last = seq
		}
		// Filtered follow serves only the requested task.
		wf, err := state.Acquire(stateDir, runID)
		if err != nil {
			t.Fatal(err)
		}
		var ffout, fferr bytes.Buffer
		fdone := make(chan int, 1)
		go func() {
			fdone <- run([]string{"--state-dir", stateDir, "logs", runID, "--task", "alpha", "--follow"}, &ffout, &fferr)
		}()
		time.Sleep(150 * time.Millisecond)
		if err := wf.AppendEvent("task", "alpha", 0, "correcting", "filtered alpha follow"); err != nil {
			t.Fatal(err)
		}
		if err := wf.AppendEvent("task", "beta", 0, "correcting", "filtered beta follow"); err != nil {
			t.Fatal(err)
		}
		time.Sleep(300 * time.Millisecond)
		if err := wf.Close(); err != nil {
			t.Fatal(err)
		}
		select {
		case code := <-fdone:
			if code != 0 {
				t.Fatalf("filtered follow status=%d stdout=%q stderr=%q", code, ffout.String(), fferr.String())
			}
		case <-time.After(5 * time.Second):
			t.Fatalf("filtered follow did not exit")
		}
		if !strings.Contains(ffout.String(), "filtered alpha follow") {
			t.Fatalf("filtered follow missed alpha: %q", ffout.String())
		}
		if strings.Contains(ffout.String(), "filtered beta follow") {
			t.Fatalf("filtered follow leaked beta: %q", ffout.String())
		}
	})

	t.Run("legacy run without stream", func(t *testing.T) {
		w3, err := state.CreateRunFromValidation(stateDir, res)
		if err != nil {
			t.Fatal(err)
		}
		legacyID := w3.RunID()
		if err := w3.Close(); err != nil {
			t.Fatal(err)
		}
		_ = os.Remove(state.EventsPath(stateDir, legacyID))
		var out, errb bytes.Buffer
		if got := run([]string{"--state-dir", stateDir, "logs", legacyID}, &out, &errb); got != 0 {
			t.Fatalf("legacy logs status=%d stderr=%q", got, errb.String())
		}
		if !strings.Contains(errb.String(), "no events") {
			t.Fatalf("legacy run not handled explicitly: stdout=%q stderr=%q", out.String(), errb.String())
		}
		if strings.TrimSpace(out.String()) != "" {
			t.Fatalf("legacy stdout must stay empty for machine readability, got %q", out.String())
		}
		var jout, jerr bytes.Buffer
		if got := run([]string{"--state-dir", stateDir, "logs", legacyID, "--json"}, &jout, &jerr); got != 0 {
			t.Fatalf("legacy json status=%d", got)
		}
		if strings.TrimSpace(jout.String()) != "" {
			t.Fatalf("legacy json stdout must stay empty, got %q", jout.String())
		}
	})

	// Zero adapter calls across the whole test.
	if data, err := os.ReadFile(launches); err == nil && len(bytes.TrimSpace(data)) != 0 {
		t.Fatalf("adapter invoked during logs: %q", string(data))
	}
}

func TestLogFollowStopsWhenDifferentRunOwnsRoot(t *testing.T) {
	repoDir, planPath, configPath, stateDir, _ := setupCLIRepo(t)
	wd, _ := os.Getwd()
	validated, err := validate.Validate(validate.Options{
		InvokingDir: wd, PlanFile: planPath, RepoDir: repoDir, ConfigFile: configPath,
		ParentEnv: os.Environ(), StateDir: stateDir,
	})
	if err != nil {
		t.Fatal(err)
	}
	target, err := state.CreateRunFromValidation(stateDir, validated)
	if err != nil {
		t.Fatal(err)
	}
	defer target.Close()
	targetID := target.RunID()
	snap := target.Snapshot()
	snap.Revision++
	snap.RunStatus = state.RunRunning
	if err := target.Save(snap); err != nil {
		t.Fatal(err)
	}
	lastSeq, _, err := state.ReadEvents(stateDir, targetID)
	if err != nil {
		t.Fatal(err)
	}
	last := lastLogSeq(lastSeq)
	if err := target.Close(); err != nil {
		t.Fatal(err)
	}

	other, err := state.CreateRunFromValidation(stateDir, validated)
	if err != nil {
		t.Fatal(err)
	}
	defer other.Close()
	if !state.WriterActive(stateDir) || state.WriterActiveFor(stateDir, targetID) || !state.WriterActiveFor(stateDir, other.RunID()) {
		t.Fatal("writer liveness was not scoped to the active run")
	}
	var stdout, stderr bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- followLogEvents(stateDir, targetID, "", true, last, &stdout, &stderr)
	}()
	select {
	case code := <-done:
		if code != 0 {
			t.Fatalf("follow status=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
		}
	case <-time.After(500 * time.Millisecond):
		t.Fatalf("follow waited on a different run's writer lock")
	}
	if err := other.Close(); err != nil {
		t.Fatal(err)
	}

	noStream, err := state.CreateRunFromValidation(stateDir, validated)
	if err != nil {
		t.Fatal(err)
	}
	defer noStream.Close()
	noStreamID := noStream.RunID()
	if err := os.Remove(state.EventsPath(stateDir, noStreamID)); err != nil {
		t.Fatal(err)
	}
	var noStreamOut, noStreamErr bytes.Buffer
	noStreamDone := make(chan int, 1)
	go func() {
		noStreamDone <- runLogs(stateDir, []string{noStreamID, "--follow"}, &noStreamOut, &noStreamErr)
	}()
	time.Sleep(150 * time.Millisecond)
	select {
	case code := <-noStreamDone:
		t.Fatalf("follow returned before the live writer created its stream: code=%d stderr=%q", code, noStreamErr.String())
	default:
	}
	if err := noStream.AppendEvent("run", "", 0, "progress", "stream created"); err != nil {
		t.Fatal(err)
	}
	if err := noStream.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case code := <-noStreamDone:
		if code != 0 || !strings.Contains(noStreamOut.String(), "stream created") {
			t.Fatalf("follow did not serve initial stream: code=%d stdout=%q stderr=%q", code, noStreamOut.String(), noStreamErr.String())
		}
	case <-time.After(2 * time.Second):
		t.Fatalf("follow did not exit after initial stream writer closed")
	}
}

func nonEmptyLines(s string) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		if strings.TrimSpace(line) != "" {
			out = append(out, line)
		}
	}
	return out
}

func assertNoLogsLeak(t *testing.T, s, secret string) {
	t.Helper()
	if strings.Contains(s, secret) {
		t.Fatalf("logs leaked planted secret")
	}
	if strings.Contains(s, "should-never-appear") {
		t.Fatalf("logs leaked workspace path")
	}
	if strings.Contains(s, "sess-") {
		t.Fatalf("logs leaked session identifier")
	}
	if strings.Contains(s, "\x00") || strings.Contains(s, "\x1b") || strings.Contains(s, "\x07") {
		t.Fatalf("logs leaked control characters")
	}
}
