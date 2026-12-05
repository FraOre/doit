package state

import (
	"encoding/json"
	"os"
	"strings"
	"testing"
)

func TestSaveEventsNormalizeResultAndEmitRemovedOperation(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := CreateRun(root, testApproval(t, root))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	next := w.Snapshot()
	next.Revision++
	next.OpSeqHighWater = 1
	next.CurrentOperation = &Operation{Seq: 1, Kind: OpVerify, TaskID: "alpha", State: OpIntended}
	if err := w.Save(next); err != nil {
		t.Fatal(err)
	}
	secret := "SECRET-SENTINEL-reviewer-text"
	if err := w.StoreResult(Result{
		Version: 1, Seq: 1, RunID: w.RunID(), Kind: OpVerify, TaskID: "alpha",
		Passed: true, Cleanup: CleanupConfirmed, Detail: secret,
	}); err != nil {
		t.Fatal(err)
	}

	// Complete and remove the operation in one durable save.
	finished := w.Snapshot()
	finished.Revision++
	finished.CurrentOperation = nil
	finished.ResultRefs = []uint64{1}
	if err := w.Save(finished); err != nil {
		t.Fatal(err)
	}

	events, _, err := ReadEvents(root, w.RunID())
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, event := range events {
		if event.Kind == "operation" && event.OperationID == FormatOperationID(1) && event.ReasonCode == "completed" {
			found = true
			if strings.Contains(event.Detail, secret) {
				t.Fatalf("event leaked result detail: %+v", event)
			}
			if event.Detail != "kind verify" {
				t.Fatalf("unexpected operation metadata: %q", event.Detail)
			}
		}
	}
	if !found {
		t.Fatal("missing completed outcome for operation removed in the same save")
	}
}

func TestAppendEventsStaysWithinReaderFileBoundAfterTailRepair(t *testing.T) {
	root, err := CanonicalRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	w, err := CreateRun(root, testApproval(t, root))
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	const padding = 128
	detail := strings.Repeat("x", maxEventDetailBytes)
	var data []byte
	for seq := uint64(1); ; seq++ {
		ev := Event{
			Version: EventVersion, Seq: seq, Time: "2026-01-01T00:00:00.000000000Z",
			RunID: w.RunID(), Kind: "run", ReasonCode: "progress", Detail: detail,
		}
		line, err := json.Marshal(ev)
		if err != nil {
			t.Fatal(err)
		}
		line = append(line, '\n')
		if len(data)+len(line) > maxEventFileBytes-padding {
			break
		}
		data = append(data, line...)
	}
	if err := os.WriteFile(EventsPath(root, w.RunID()), data, 0o600); err != nil {
		t.Fatal(err)
	}
	// Make the physical file exceed the reader limit, while the retained
	// complete prefix stays below it. AppendEvent repairs this fragment first.
	fragment := strings.Repeat("z", maxEventFileBytes-len(data)+padding)
	if err := os.WriteFile(EventsPath(root, w.RunID()), append(data, fragment...), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := w.AppendEvent("run", "", 0, "progress", detail); err == nil {
		t.Fatal("append crossing the reader file bound unexpectedly succeeded")
	}
	events, truncated, err := ReadEvents(root, w.RunID())
	if err != nil {
		t.Fatalf("retained event prefix became unreadable: %v", err)
	}
	if truncated || len(events) == 0 {
		t.Fatalf("expected the valid retained prefix, truncated=%t count=%d", truncated, len(events))
	}
}
