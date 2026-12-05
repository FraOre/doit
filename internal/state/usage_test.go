package state

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

func usagePtr(v int64) *int64 {
	n := v
	return &n
}

func TestUsageBudget(t *testing.T) {
	// durable-ledger: per-role and per-scope observations, baseline cursors,
	// quota and coverage survive serialization and resume; legacy snapshots
	// remain readable.
	t.Run("durable-ledger", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		runID := w.RunID()

		snap := w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 1, RoleDeveloper, "alpha", "develop", "sess-alpha-1", "provider/model", 1200, UsageCounters{Input: usagePtr(120), Output: usagePtr(25), Cached: usagePtr(40), Reasoning: usagePtr(7)}, false, false, true); err != nil {
			t.Fatalf("record cumulative fresh: %v", err)
		}
		if err := SetUsageCursorMetadata(&snap, "sess-alpha-1", "native-thread-1", true); err != nil {
			t.Fatalf("set verified cursor metadata: %v", err)
		}
		if err := RecordStep(&snap, 2, RoleReviewer, "alpha", "review", "sess-review-alpha", "step-1", "reviewer/model", 800, UsageCounters{Input: usagePtr(50), Output: usagePtr(60)}, false); err != nil {
			t.Fatalf("record step: %v", err)
		}
		if err := RecordQuota(&snap, 2, RoleDeveloper, "alpha", "quota", "delayed quota signal"); err != nil {
			t.Fatalf("record quota: %v", err)
		}
		if err := w.Save(snap); err != nil {
			t.Fatalf("save usage ledger: %v", err)
		}
		loaded, err := Load(root, runID)
		if err != nil {
			t.Fatalf("load after save: %v", err)
		}
		if loaded.Usage[RoleDeveloper].InputTokens != 120 || loaded.Usage[RoleDeveloper].OutputTokens != 25 {
			t.Fatalf("per-role totals not preserved: %+v", loaded.Usage[RoleDeveloper])
		}
		if loaded.Usage[RoleDeveloper].CachedTokens != 40 || loaded.Usage[RoleDeveloper].ReasoningTokens != 7 {
			t.Fatalf("supplemental not preserved: %+v", loaded.Usage[RoleDeveloper])
		}
		key := ScopeKey(RoleDeveloper, "alpha")
		if sc, ok := loaded.UsageScopes[key]; !ok || sc.InputTokens != 120 {
			t.Fatalf("per-scope not preserved: %+v", loaded.UsageScopes)
		}
		rkey := ScopeKey(RoleReviewer, "alpha")
		if sc, ok := loaded.UsageScopes[rkey]; !ok || sc.InputTokens != 50 || sc.OutputTokens != 60 {
			t.Fatalf("reviewer scope not preserved: %+v", loaded.UsageScopes)
		}
		cur, ok := loaded.UsageBaselines["sess-alpha-1"]
		if !ok || cur.Input == nil || *cur.Input != 120 || cur.UpdatedSeq != 1 {
			t.Fatalf("baseline cursor not preserved: %+v", loaded.UsageBaselines)
		}
		if cur.ThreadSessionID != "native-thread-1" || !cur.CursorVerified {
			t.Fatalf("verified thread cursor metadata not preserved: %+v", cur)
		}
		if len(loaded.QuotaObservations) != 1 || loaded.QuotaObservations[0].Kind != "quota" {
			t.Fatalf("quota not preserved: %+v", loaded.QuotaObservations)
		}
		if len(loaded.TurnEvidence) != 2 {
			t.Fatalf("turn evidence not preserved: %+v", loaded.TurnEvidence)
		}
		if !loaded.Usage[RoleDeveloper].Incomplete && loaded.QuotaObservations[0].Detail == "" {
			t.Fatalf("coverage/detail not preserved")
		}
		// Resume via Acquire preserves the same ledger.
		if err := w.Close(); err != nil {
			t.Fatal(err)
		}
		w2, err := Acquire(root, runID)
		if err != nil {
			t.Fatalf("acquire for resume: %v", err)
		}
		defer w2.Close()
		resumed := w2.Snapshot()
		if resumed.Usage[RoleDeveloper].InputTokens != 120 || resumed.UsageScopes[key].InputTokens != 120 {
			t.Fatalf("resume lost per-role/scope: %+v %+v", resumed.Usage, resumed.UsageScopes)
		}
		if _, ok := resumed.UsageBaselines["sess-alpha-1"]; !ok {
			t.Fatalf("resume lost baseline")
		}
		if len(resumed.TurnEvidence) != 2 || len(resumed.QuotaObservations) != 1 {
			t.Fatalf("resume lost bounded evidence")
		}
		// Existing snapshots without the new fields remain readable.
		legacy := map[string]any{
			"version": 1, "run_id": runID, "revision": uint64(1), "generation": uint64(1),
			"created_at": resumed.CreatedAt, "updated_at": resumed.UpdatedAt,
			"approval": resumed.Approval, "run_status": RunCreated,
			"run_active_ms": int64(0), "uncertain_budget_ms": int64(0),
			"tasks": []TaskState{}, "sessions": map[string]string{},
			"reservations":      Reservations{DeveloperAttempts: map[string]int{}, LeadCorrections: map[string]int{}, ReviewCycles: map[string]int{}},
			"usage":             map[string]RoleUsage{},
			"gate_history":      []GateEvidence{},
			"review_history":    []VerdictEvidence{},
			"result_refs":       []uint64{},
			"current_operation": nil,
		}
		raw, err := json.Marshal(legacy)
		if err != nil {
			t.Fatal(err)
		}
		parsed, err := parseSnapshot(raw)
		if err != nil {
			t.Fatalf("legacy snapshot without usage ledger must remain readable: %v", err)
		}
		if len(parsed.UsageScopes) != 0 || len(parsed.UsageBaselines) != 0 || len(parsed.TurnEvidence) != 0 {
			t.Fatalf("legacy snapshot must decode with empty ledger: %+v", parsed)
		}
		// Result artifacts without new fields remain readable; new fields round-trip.
		oldRes := Result{Version: SnapshotVersion, Seq: 99, RunID: "ffffffffffffffffffffffffffffffff", Kind: OpVerify, TaskID: "alpha", Passed: true, Cleanup: CleanupConfirmed}
		oldRaw, _ := json.Marshal(oldRes)
		if _, err := parseResult(oldRaw); err != nil {
			t.Fatalf("legacy result must remain readable: %v", err)
		}
		replayRes := Result{
			Version: SnapshotVersion, Seq: 99, RunID: "ffffffffffffffffffffffffffffffff", Kind: OpDevelop,
			TaskID: "alpha", Passed: true, Cleanup: CleanupConfirmed,
			UsageSession: "session-99", UsageScope: "alpha", UsageObservationID: "obs-1",
			UsageCounters: UsageCounters{Input: usagePtr(12), Output: usagePtr(3)}, UsageFresh: true,
			UsageSnapshot: &UsageCursor{Session: "session-99", Role: RoleDeveloper, Scope: "alpha", Input: usagePtr(12), Output: usagePtr(3), UpdatedSeq: 99},
			UsageSteps:    []UsageStep{{Session: "session-99", Part: "part-1", Counters: UsageCounters{Input: usagePtr(5), Output: usagePtr(1)}}},
			QuotaKind:     "quota", UsageQuotaKnown: true, UsageQuotaScope: "alpha", UsageQuotaDetail: "daily limit",
		}
		if err := validateResult(replayRes); err != nil {
			t.Fatalf("validate normalized replay result: %v", err)
		}
		replayRaw, err := json.Marshal(replayRes)
		if err != nil {
			t.Fatal(err)
		}
		replayLoaded, err := parseResult(replayRaw)
		if err != nil {
			t.Fatalf("parse normalized replay result: %v", err)
		}
		if replayLoaded.UsageSession != replayRes.UsageSession || replayLoaded.UsageObservationID != replayRes.UsageObservationID || replayLoaded.UsageSnapshot == nil || replayLoaded.UsageSnapshot.UpdatedSeq != 99 || len(replayLoaded.UsageSteps) != 1 || !replayLoaded.UsageQuotaKnown || replayLoaded.UsageQuotaDetail != "daily limit" {
			t.Fatalf("normalized usage replay evidence did not round-trip: %+v", replayLoaded)
		}
	})

	// usage-deltas: cumulative resume, repeats, regressing, interrupted
	// baselines, step dedup, and single-counted supplemental tokens.
	t.Run("usage-deltas", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()

		// Fresh cumulative establishes the baseline.
		snap := w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 1, RoleDeveloper, "alpha", "develop", "sess-1", "m", 100, UsageCounters{Input: usagePtr(120), Output: usagePtr(25), Cached: usagePtr(40), Reasoning: usagePtr(7)}, false, false, true); err != nil {
			t.Fatal(err)
		}
		if got := snap.Usage[RoleDeveloper]; got.InputTokens != 120 || got.OutputTokens != 25 || got.CachedTokens != 40 || got.ReasoningTokens != 7 || got.Invocations != 1 || got.Incomplete {
			t.Fatalf("fresh cumulative totals: %+v", got)
		}
		// Save intermediate so later reloads prove durability.
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 2, RoleDeveloper, "alpha", "develop", "sess-1", "m", 100, UsageCounters{Input: usagePtr(150), Output: usagePtr(35), Cached: usagePtr(60), Reasoning: usagePtr(9)}, false, false, false); err != nil {
			t.Fatal(err)
		}
		if got := snap.Usage[RoleDeveloper]; got.InputTokens != 150 || got.OutputTokens != 35 || got.CachedTokens != 60 || got.ReasoningTokens != 9 || got.Invocations != 2 {
			t.Fatalf("resumed cumulative totals want 150/35/60/9 inv=2, got %+v", got)
		}
		// Repeating the same cumulative observation is idempotent.
		before := snap.Usage[RoleDeveloper]
		beforeTurns := len(snap.TurnEvidence)
		// Use a clone to test idempotency without advancing revision on failure?
		// Record on the same snap with same seq/observed must be a no-op.
		dup := snap
		if err := RecordCumulative(&dup, 2, RoleDeveloper, "alpha", "develop", "sess-1", "m", 100, UsageCounters{Input: usagePtr(150), Output: usagePtr(35), Cached: usagePtr(60), Reasoning: usagePtr(9)}, false, false, false); err != nil {
			t.Fatal(err)
		}
		if dup.Usage[RoleDeveloper] != before || len(dup.TurnEvidence) != beforeTurns {
			t.Fatalf("repeated cumulative must be idempotent: %+v vs %+v turns %d vs %d", dup.Usage[RoleDeveloper], before, len(dup.TurnEvidence), beforeTurns)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		// Regressing counters keep high-water baseline and honest partial coverage.
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 3, RoleDeveloper, "alpha", "develop", "sess-1", "m", 100, UsageCounters{Input: usagePtr(100), Output: usagePtr(20), Cached: usagePtr(10), Reasoning: usagePtr(2)}, false, false, false); err != nil {
			t.Fatal(err)
		}
		got := snap.Usage[RoleDeveloper]
		if got.InputTokens != 150 || got.OutputTokens != 35 {
			t.Fatalf("regressing must not decrease totals: %+v", got)
		}
		if !got.Incomplete {
			t.Fatalf("regressing must preserve honest partial coverage: %+v", got)
		}
		if cur := snap.UsageBaselines["sess-1"]; cur.Input == nil || *cur.Input != 150 {
			t.Fatalf("regressing must keep high-water baseline: %+v", cur)
		}
		if tr := findTurn(&snap, 3); tr == nil || !tr.Incomplete || tr.Input != nil || tr.Output != nil {
			t.Fatalf("regressing turn must record unknown with partial coverage: %+v", tr)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		// Interrupted baselines taint the next delta as partial.
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 4, RoleDeveloper, "beta", "develop", "sess-interrupted", "m", 50, UsageCounters{Input: usagePtr(50), Output: usagePtr(10)}, false, true, true); err != nil {
			t.Fatal(err)
		}
		if !snap.Usage[RoleDeveloper].Incomplete {
			t.Fatalf("interrupted observation must mark totals partial")
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 5, RoleDeveloper, "beta", "develop", "sess-interrupted", "m", 60, UsageCounters{Input: usagePtr(80), Output: usagePtr(20)}, false, false, false); err != nil {
			t.Fatal(err)
		}
		tr5 := findTurn(&snap, 5)
		if tr5 == nil || !tr5.Incomplete {
			t.Fatalf("interrupted baseline must preserve honest partial coverage on next delta: %+v", tr5)
		}
		// Chargeable delta still applies (30/10) exactly once.
		if tr5.Input == nil || *tr5.Input != 30 || tr5.Output == nil || *tr5.Output != 10 {
			t.Fatalf("interrupted baseline delta want 30/10, got %+v", tr5)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		// Per-step deduplication: same step twice counts once; distinct steps accumulate once per seq.
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordStep(&snap, 6, RoleDeveloper, "alpha", "develop", "sess-steps-6", "step-1", "m", 10, UsageCounters{Input: usagePtr(10), Output: usagePtr(5), Cached: usagePtr(2), Reasoning: usagePtr(1)}, false); err != nil {
			t.Fatal(err)
		}
		afterFirst := snap.Usage[RoleDeveloper]
		turnsAfterFirst := len(snap.TurnEvidence)
		if err := RecordStep(&snap, 6, RoleDeveloper, "alpha", "develop", "sess-steps-6", "step-1", "m", 10, UsageCounters{Input: usagePtr(10), Output: usagePtr(5), Cached: usagePtr(2), Reasoning: usagePtr(1)}, false); err != nil {
			t.Fatal(err)
		}
		if snap.Usage[RoleDeveloper] != afterFirst || len(snap.TurnEvidence) != turnsAfterFirst {
			t.Fatalf("repeated step must be idempotent: %+v vs %+v", snap.Usage[RoleDeveloper], afterFirst)
		}
		if err := RecordStep(&snap, 6, RoleDeveloper, "alpha", "develop", "sess-steps-6", "step-2", "m", 10, UsageCounters{Input: usagePtr(7), Output: usagePtr(3)}, false); err != nil {
			t.Fatal(err)
		}
		tr6 := findTurn(&snap, 6)
		if tr6 == nil || tr6.Input == nil || *tr6.Input != 17 || tr6.Output == nil || *tr6.Output != 8 {
			t.Fatalf("steps for same seq must accumulate into one turn (17/8), got %+v", tr6)
		}
		// Supplemental from step-1 counted once; step-2 had none so cached stays 2+prior, not doubled.
		// Prior cached total before seq6: 60 (from earlier) + 0 (regressing nil) + 0 (interrupted? beta scope separate? per-role aggregates across scopes).
		// Per-role cached: 60 + 0 (seq3 regressing nil) + 0 (seq4? beta fresh 0? actually seq4 had no cached => 0) + 0 (seq5? no cached) + 2 (seq6 step-1) = 62.
		// Repeating step-1 must not double it; check by comparing to afterFirst.
		if snap.Usage[RoleDeveloper].CachedTokens != afterFirst.CachedTokens+0 {
			// afterFirst already includes step-1 cached 2; second step-1 repeat added 0, step-2 added 0 cached.
			// So cached should equal afterFirst (since step-2 had no cached).
			t.Fatalf("cache must not be added twice: afterFirst cached %d, now %d", afterFirst.CachedTokens, snap.Usage[RoleDeveloper].CachedTokens)
		}
		if tr6.Cached == nil || *tr6.Cached != 2 {
			t.Fatalf("turn cached must be single-counted 2, got %+v", tr6)
		}
		// Unknown/incomplete: step with missing chargeable marks partial.
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordStep(&snap, 7, RoleDeveloper, "alpha", "develop", "sess-steps-7", "only", "m", 5, UsageCounters{Input: nil, Output: usagePtr(5)}, false); err != nil {
			t.Fatal(err)
		}
		if !snap.Usage[RoleDeveloper].Incomplete {
			t.Fatalf("missing input must preserve incomplete coverage")
		}
		if tr7 := findTurn(&snap, 7); tr7 == nil || !tr7.Incomplete || tr7.Input != nil {
			t.Fatalf("unknown input turn must stay unknown with partial coverage: %+v", tr7)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		// Reload proves deltas survive serialization.
		loaded, err := Load(w.Snapshot().Approval.StateRoot, w.RunID())
		if err != nil {
			t.Fatal(err)
		}
		if loaded.Usage[RoleDeveloper].InputTokens != snap.Usage[RoleDeveloper].InputTokens {
			t.Fatalf("deltas not durable: %+v vs %+v", loaded.Usage[RoleDeveloper], snap.Usage[RoleDeveloper])
		}
		if len(loaded.TurnEvidence) != len(snap.TurnEvidence) {
			t.Fatalf("turn evidence not durable")
		}
	})

	// turn-evidence: operation identity, role, phase, usage, coverage and timing.
	t.Run("turn-evidence", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		snap := w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 1, RoleDeveloper, "alpha", "develop", "sess-a", "provider/model", 1200, UsageCounters{Input: usagePtr(100), Output: usagePtr(200), Cached: usagePtr(10), Reasoning: usagePtr(3)}, false, false, true); err != nil {
			t.Fatal(err)
		}
		if err := RecordStep(&snap, 2, RoleReviewer, "alpha", "review", "sess-review-a", "s1", "reviewer/model", 800, UsageCounters{Input: usagePtr(50), Output: usagePtr(60)}, false); err != nil {
			t.Fatal(err)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(root, w.RunID())
		if err != nil {
			t.Fatal(err)
		}
		if len(loaded.TurnEvidence) != 2 {
			t.Fatalf("want 2 turn records, got %d", len(loaded.TurnEvidence))
		}
		for _, tr := range loaded.TurnEvidence {
			if tr.OpID != FormatOpID(tr.Seq) {
				t.Fatalf("turn %d operation identity mismatch: %q", tr.Seq, tr.OpID)
			}
			if tr.Role == "" || tr.Phase == "" {
				t.Fatalf("turn %d missing role/phase: %+v", tr.Seq, tr)
			}
			if tr.DurationMs < 0 || tr.DurationMs > maxTimeoutMs {
				t.Fatalf("turn %d timing out of range: %+v", tr.Seq, tr)
			}
			// Usage and coverage explicitly retained (nil means unknown).
			if tr.Seq == 1 && (tr.Input == nil || *tr.Input != 100 || tr.Incomplete) {
				t.Fatalf("turn 1 evidence: %+v", tr)
			}
		}
		dev := findTurn(&loaded, 1)
		if dev.Scope != "alpha" || dev.Phase != "develop" || dev.Model != "provider/model" {
			t.Fatalf("turn 1 binding: %+v", dev)
		}
		rev := findTurn(&loaded, 2)
		if rev.Role != RoleReviewer || rev.Phase != "review" {
			t.Fatalf("turn 2 binding: %+v", rev)
		}
		// Bounded: capacity helper and oversized evidence fail closed.
		if err := CheckUsageCapacity(loaded, 1, 1, 1, 1, 1); err != nil {
			t.Fatalf("capacity should allow one more of each: %v", err)
		}
		oversized := loaded
		oversized.Revision++
		for i := 0; i < maxQuotaObservations+1; i++ {
			oversized.QuotaObservations = append(oversized.QuotaObservations, QuotaObservation{Seq: uint64(i + 10), Role: RoleDeveloper, Scope: "alpha", Kind: "quota", Detail: "x", At: loaded.CreatedAt})
		}
		if err := w.Save(oversized); err == nil {
			t.Fatalf("oversized quota must fail bounded save")
		}
		// Reload after failed save still shows durable 2 turns.
		again, err := Load(root, w.RunID())
		if err != nil {
			t.Fatal(err)
		}
		if len(again.TurnEvidence) != 2 {
			t.Fatalf("failed oversized save must not mutate durable state")
		}
	})

	// budgets, reservations and shared role budget with delayed quota.
	t.Run("budgets-reservations-quota", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()

		// Atomic reservation: new paid intent reserves exactly one invocation
		// and attempt without touching usage.
		prev := w.Snapshot()
		seq := prev.OpSeqHighWater + 1
		op := PaidIntent(seq, OpDevelop, "alpha", RoleDeveloper, 60000)
		next := prev
		next.Revision++
		next.CurrentOperation = op
		next.Reservations.DeveloperInvocations++
		if next.Reservations.DeveloperAttempts == nil {
			next.Reservations.DeveloperAttempts = map[string]int{}
		}
		next.Reservations.DeveloperAttempts["alpha"]++
		usageBefore := prev.Usage[RoleDeveloper]
		if err := w.Save(next); err != nil {
			t.Fatalf("save paid intent: %v", err)
		}
		afterIntent := w.Snapshot()
		if afterIntent.Reservations.DeveloperInvocations != prev.Reservations.DeveloperInvocations+1 {
			t.Fatalf("reservation must advance by one: %+v", afterIntent.Reservations)
		}
		if afterIntent.Usage[RoleDeveloper] != usageBefore {
			t.Fatalf("paid intent must not touch usage: %+v vs %+v", afterIntent.Usage[RoleDeveloper], usageBefore)
		}
		// Recording usage for the same seq leaves reservations untouched.
		snap := afterIntent
		snap.Revision++
		resBefore := snap.Reservations
		if err := RecordCumulative(&snap, seq, RoleDeveloper, "alpha", "develop", "sess-budget-1", "m", 100, UsageCounters{Input: usagePtr(60), Output: usagePtr(10)}, false, false, true); err != nil {
			t.Fatal(err)
		}
		if snap.Reservations.DeveloperInvocations != resBefore.DeveloperInvocations {
			t.Fatalf("usage accounting must not change reservations")
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		// Shared role budget across concurrently active tasks: alpha 60/10,
		// beta 50/5 share the same developer meter.
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, seq+1, RoleDeveloper, "beta", "develop", "sess-budget-2", "m", 100, UsageCounters{Input: usagePtr(50), Output: usagePtr(5)}, false, false, true); err != nil {
			t.Fatal(err)
		}
		if got := snap.Usage[RoleDeveloper]; got.InputTokens != 110 {
			t.Fatalf("shared role budget must sum across tasks/scopes, got %+v", got)
		}
		if sc := snap.UsageScopes[ScopeKey(RoleDeveloper, "alpha")]; sc.InputTokens != 60 {
			t.Fatalf("alpha scope: %+v", sc)
		}
		if sc := snap.UsageScopes[ScopeKey(RoleDeveloper, "beta")]; sc.InputTokens != 50 {
			t.Fatalf("beta scope: %+v", sc)
		}
		limit := int64(100)
		if reason, blocked := ShouldBlockPaidTurn(snap, RoleDeveloper, &limit); !blocked || !strings.Contains(reason, "limit_reached") {
			t.Fatalf("exhausted shared budget must block, got %q %v", reason, blocked)
		}
		// Zero extra paid spawns after exhaustion: helper blocks before a new
		// intent, so reservations and high-water stay put.
		hwBefore := w.Snapshot().OpSeqHighWater
		resBefore = w.Snapshot().Reservations
		if _, blocked := ShouldBlockPaidTurn(snap, RoleDeveloper, &limit); !blocked {
			t.Fatalf("must block new spawn")
		}
		// Prove no spawn happened: durable state unchanged without a Save.
		if got := w.Snapshot().OpSeqHighWater; got != hwBefore {
			t.Fatalf("blocked budget must cause zero extra spawns (high-water %d vs %d)", got, hwBefore)
		}
		if w.Snapshot().Reservations.DeveloperInvocations != resBefore.DeveloperInvocations {
			t.Fatalf("blocked budget must not reserve")
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		// Incomplete coverage also gates the next paid turn after activity,
		// distinguishing zero activity from absent telemetry.
		empty := RoleUsage{}
		if _, blocked := TokenBudgetBlocked(empty, &limit); blocked {
			t.Fatalf("zero activity must not block (distinguish from unknown)")
		}
		partial := RoleUsage{Invocations: 1, InputTokens: 10, Incomplete: true}
		if reason, blocked := TokenBudgetBlocked(partial, &limit); !blocked || !strings.Contains(reason, "usage_incomplete") {
			t.Fatalf("unknown coverage after activity must block: %q %v", reason, blocked)
		}
		// Cache/reasoning never gate: large supplemental with small chargeable stays unblocked.
		supplemental := RoleUsage{Invocations: 1, InputTokens: 10, OutputTokens: 10, CachedTokens: 1 << 30, ReasoningTokens: 1 << 30}
		if _, blocked := TokenBudgetBlocked(supplemental, &limit); blocked {
			t.Fatalf("cache/reasoning must not gate budgets: %+v", supplemental)
		}
		// Delayed quota gates even after turns settled.
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordQuota(&snap, seq+1, RoleDeveloper, "beta", "quota", "provider reports quota exhausted"); err != nil {
			t.Fatal(err)
		}
		if reason, blocked := ShouldBlockPaidTurn(snap, RoleDeveloper, &limit); !blocked || !strings.Contains(reason, "quota") {
			t.Fatalf("delayed quota must block: %q %v", reason, blocked)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(root, w.RunID())
		if err != nil {
			t.Fatal(err)
		}
		if reason, blocked := ShouldBlockPaidTurn(loaded, RoleDeveloper, &limit); !blocked || !strings.Contains(reason, "quota") {
			t.Fatalf("quota must survive reload: %q %v", reason, blocked)
		}
		// Quota is idempotent: repeating the same signal does not grow the bound.
		snap = loaded
		snap.Revision++
		nBefore := len(snap.QuotaObservations)
		if err := RecordQuota(&snap, seq+1, RoleDeveloper, "beta", "quota", "provider reports quota exhausted"); err != nil {
			t.Fatal(err)
		}
		if len(snap.QuotaObservations) != nBefore {
			t.Fatalf("repeated quota must be idempotent")
		}
	})

	// bounded durable state: oversized scopes/baselines/turns/steps fail closed.
	t.Run("bounded", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		snap := w.Snapshot()
		if err := CheckUsageCapacity(snap, maxUsageScopes+1, 0, 0, 0, 0); err == nil {
			t.Fatalf("scope capacity must exhaust")
		}
		if err := CheckUsageCapacity(snap, 0, 0, maxTurnRecords+1, 0, 0); err == nil {
			t.Fatalf("turn capacity must exhaust")
		}
		// Direct oversized mutation fails Save without mutating durable state.
		big := w.Snapshot()
		big.Revision++
		big.TurnEvidence = make([]TurnRecord, 0, maxTurnRecords+1)
		for i := uint64(1); i <= maxTurnRecords+1; i++ {
			scope := "alpha"
			if i%2 == 0 {
				// Keep scopes valid while generating many distinct seqs.
				scope = "alpha"
			}
			big.TurnEvidence = append(big.TurnEvidence, TurnRecord{Seq: i, OpID: FormatOpID(i), Role: RoleDeveloper, Scope: scope, Phase: "develop", DurationMs: 1})
		}
		if err := w.Save(big); err == nil {
			t.Fatalf("oversized turn evidence must fail bounded save")
		}
		if got, _ := Load(root, w.RunID()); len(got.TurnEvidence) != 0 {
			t.Fatalf("failed bounded save must not mutate durable turns")
		}
		big2 := w.Snapshot()
		big2.Revision++
		big2.UsageScopes = map[string]RoleUsage{}
		for i := 0; i < maxUsageScopes+1; i++ {
			// Generate distinct valid scopes: alpha, a0, a1, ... but slug must match.
			// Use alpha for first, then b0..; slugRe requires [a-z][a-z0-9-]{0,62}.
			name := fmt.Sprintf("task-%d", i)
			// task-0 is valid slug.
			big2.UsageScopes[ScopeKey(RoleDeveloper, name)] = RoleUsage{Invocations: 1, InputTokens: 1}
		}
		if err := w.Save(big2); err == nil {
			t.Fatalf("oversized scopes must fail bounded save")
		}
	})

	// Existing snapshots with old usage shape (no reasoning/unknown) stay readable.
	t.Run("legacy-usage-shape", func(t *testing.T) {
		raw := `{"invocations":2,"input_tokens":30,"output_tokens":10,"cached_tokens":5}`
		var u RoleUsage
		if err := json.Unmarshal([]byte(raw), &u); err != nil {
			t.Fatalf("legacy role usage must unmarshal: %v", err)
		}
		if u.Invocations != 2 || u.InputTokens != 30 || u.ReasoningTokens != 0 || u.Unknown != 0 {
			t.Fatalf("legacy usage defaults: %+v", u)
		}
		if err := validateRoleUsage(u); err != nil {
			t.Fatalf("legacy usage must validate: %v", err)
		}
	})

	// legacy-resume-without-cursor: a resume without a comparable cursor
	// records unknown usage and establishes the baseline for subsequent turns.
	t.Run("legacy-resume-without-cursor", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		snap := w.Snapshot()
		snap.Revision++
		// Legacy session with prior history outside the ledger: resumed
		// without a comparable cursor must not charge historical usage.
		if err := RecordCumulative(&snap, 1, RoleDeveloper, "alpha", "develop", "sess-legacy", "m", 100, UsageCounters{Input: usagePtr(120), Output: usagePtr(25), Cached: usagePtr(40), Reasoning: usagePtr(7)}, false, false, false); err != nil {
			t.Fatal(err)
		}
		tr := findTurn(&snap, 1)
		if tr == nil || tr.Input != nil || tr.Output != nil {
			t.Fatalf("legacy resume must record unknown chargeable: %+v", tr)
		}
		if !tr.Incomplete || !tr.Unattributed {
			t.Fatalf("legacy resume must retain unattributed coverage: %+v", tr)
		}
		if got := snap.Usage[RoleDeveloper]; got.Unknown != 1 || !got.Incomplete || got.InputTokens != 0 || got.OutputTokens != 0 {
			t.Fatalf("legacy resume totals must stay unknown without charging history: %+v", got)
		}
		cur := snap.UsageBaselines["sess-legacy"]
		if cur.Input == nil || *cur.Input != 120 || cur.Output == nil || *cur.Output != 25 {
			t.Fatalf("legacy resume must establish cursor for subsequent turns: %+v", cur)
		}
		if cur.Incomplete || cur.Unattributed {
			t.Fatalf("resumed cursor itself must be clean so the next delta can be exact: %+v", cur)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(root, w.RunID())
		if err != nil {
			t.Fatal(err)
		}
		if ltr := findTurn(&loaded, 1); ltr == nil || ltr.Input != nil || !ltr.Unattributed {
			t.Fatalf("legacy unknown must survive reload: %+v", ltr)
		}
		if _, ok := loaded.UsageBaselines["sess-legacy"]; !ok {
			t.Fatalf("legacy baseline must survive reload")
		}
		// The next resumed turn from the established baseline derives an
		// exact delta while totals stay sticky partial from the gap.
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 2, RoleDeveloper, "alpha", "develop", "sess-legacy", "m", 100, UsageCounters{Input: usagePtr(150), Output: usagePtr(35), Cached: usagePtr(60), Reasoning: usagePtr(9)}, false, false, false); err != nil {
			t.Fatal(err)
		}
		tr2 := findTurn(&snap, 2)
		if tr2 == nil || tr2.Input == nil || *tr2.Input != 30 || tr2.Output == nil || *tr2.Output != 10 {
			t.Fatalf("post-legacy resume delta want 30/10, got %+v", tr2)
		}
		if tr2.Incomplete || tr2.Unattributed {
			t.Fatalf("post-legacy delta spanning only ledger-tracked history must be exact: %+v", tr2)
		}
		if got := snap.Usage[RoleDeveloper]; !got.Incomplete || got.InputTokens != 30 || got.OutputTokens != 10 {
			t.Fatalf("totals must retain gap history while counting only the exact delta: %+v", got)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		reloaded, err := Load(root, w.RunID())
		if err != nil {
			t.Fatal(err)
		}
		if r2 := findTurn(&reloaded, 2); r2 == nil || r2.Input == nil || *r2.Input != 30 {
			t.Fatalf("post-legacy delta must survive reload: %+v", r2)
		}
	})

	// incompatible-scope: reusing a session for another role/scope cannot
	// borrow foreign counters.
	t.Run("incompatible-scope", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		snap := w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 1, RoleDeveloper, "alpha", "develop", "sess-shared", "m", 100, UsageCounters{Input: usagePtr(100), Output: usagePtr(50)}, false, false, true); err != nil {
			t.Fatal(err)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.Revision++
		// Same session, incompatible scope: must record unknown, not 150/70.
		if err := RecordCumulative(&snap, 2, RoleDeveloper, "beta", "develop", "sess-shared", "m", 100, UsageCounters{Input: usagePtr(150), Output: usagePtr(70)}, false, false, false); err != nil {
			t.Fatal(err)
		}
		tr := findTurn(&snap, 2)
		if tr == nil || tr.Input != nil || tr.Output != nil {
			t.Fatalf("incompatible scope must record unknown without borrowing: %+v", tr)
		}
		if !tr.Incomplete || !tr.Unattributed {
			t.Fatalf("incompatible scope must retain unattributed coverage: %+v", tr)
		}
		if sc := snap.UsageScopes[ScopeKey(RoleDeveloper, "beta")]; sc.Unknown != 1 || sc.InputTokens != 0 {
			t.Fatalf("incompatible scope totals must not charge foreign history: %+v", sc)
		}
		cur := snap.UsageBaselines["sess-shared"]
		if cur.Scope != "beta" || cur.Input == nil || *cur.Input != 150 {
			t.Fatalf("incompatible reuse must establish the new scope baseline: %+v", cur)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(root, w.RunID())
		if err != nil {
			t.Fatal(err)
		}
		if ltr := findTurn(&loaded, 2); ltr == nil || ltr.Input != nil || !ltr.Unattributed {
			t.Fatalf("incompatible unknown must survive reload: %+v", ltr)
		}
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 3, RoleDeveloper, "beta", "develop", "sess-shared", "m", 100, UsageCounters{Input: usagePtr(180), Output: usagePtr(90)}, false, false, false); err != nil {
			t.Fatal(err)
		}
		tr3 := findTurn(&snap, 3)
		if tr3 == nil || tr3.Input == nil || *tr3.Input != 30 || tr3.Output == nil || *tr3.Output != 20 {
			t.Fatalf("post-reuse beta delta want 30/20, got %+v", tr3)
		}
		if !tr3.Incomplete || !tr3.Unattributed {
			t.Fatalf("post-reuse delta must remain partial across the scope transition: %+v", tr3)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(root, w.RunID()); err != nil {
			t.Fatal(err)
		}
	})

	// gap-then-higher: deltas spanning an observation gap (missing or
	// regressing sample) retain partial coverage; high-water is preserved.
	t.Run("gap-then-higher", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		snap := w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 1, RoleDeveloper, "alpha", "develop", "sess-gap", "m", 100, UsageCounters{Input: usagePtr(100), Output: usagePtr(50), Cached: usagePtr(20), Reasoning: usagePtr(5)}, false, false, true); err != nil {
			t.Fatal(err)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		// Missing input sample: delta unknown for input, honest partial.
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 2, RoleDeveloper, "alpha", "develop", "sess-gap", "m", 100, UsageCounters{Input: nil, Output: usagePtr(60), Cached: usagePtr(25), Reasoning: usagePtr(6)}, false, false, false); err != nil {
			t.Fatal(err)
		}
		tr2 := findTurn(&snap, 2)
		if tr2 == nil || tr2.Input != nil || !tr2.Incomplete {
			t.Fatalf("missing sample must record unknown with partial coverage: %+v", tr2)
		}
		if cur := snap.UsageBaselines["sess-gap"]; cur.Input == nil || *cur.Input != 100 || !cur.Incomplete {
			t.Fatalf("missing sample must keep high-water and taint cursor: %+v", cur)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(root, w.RunID())
		if err != nil {
			t.Fatal(err)
		}
		if ltr := findTurn(&loaded, 2); ltr == nil || ltr.Input != nil || !ltr.Incomplete {
			t.Fatalf("missing gap must survive reload: %+v", ltr)
		}
		// Higher sample spanning the gap: exact difference but partial.
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 3, RoleDeveloper, "alpha", "develop", "sess-gap", "m", 100, UsageCounters{Input: usagePtr(150), Output: usagePtr(80), Cached: usagePtr(30), Reasoning: usagePtr(8)}, false, false, false); err != nil {
			t.Fatal(err)
		}
		tr3 := findTurn(&snap, 3)
		if tr3 == nil || tr3.Input == nil || *tr3.Input != 50 || tr3.Output == nil || *tr3.Output != 20 {
			t.Fatalf("gap-spanning delta want 50/20, got %+v", tr3)
		}
		if !tr3.Incomplete {
			t.Fatalf("gap-spanning delta must retain partial coverage: %+v", tr3)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		// Regressing sample on a separate session, then a higher sample.
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 4, RoleDeveloper, "beta", "develop", "sess-regress", "m", 100, UsageCounters{Input: usagePtr(200), Output: usagePtr(100)}, false, false, true); err != nil {
			t.Fatal(err)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 5, RoleDeveloper, "beta", "develop", "sess-regress", "m", 100, UsageCounters{Input: usagePtr(150), Output: usagePtr(80)}, false, false, false); err != nil {
			t.Fatal(err)
		}
		tr5 := findTurn(&snap, 5)
		if tr5 == nil || tr5.Input != nil || !tr5.Incomplete {
			t.Fatalf("regressing sample must record unknown with partial coverage: %+v", tr5)
		}
		if cur := snap.UsageBaselines["sess-regress"]; cur.Input == nil || *cur.Input != 200 {
			t.Fatalf("regressing must keep high-water baseline: %+v", cur)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 6, RoleDeveloper, "beta", "develop", "sess-regress", "m", 100, UsageCounters{Input: usagePtr(250), Output: usagePtr(120)}, false, false, false); err != nil {
			t.Fatal(err)
		}
		tr6 := findTurn(&snap, 6)
		if tr6 == nil || tr6.Input == nil || *tr6.Input != 50 || tr6.Output == nil || *tr6.Output != 20 {
			t.Fatalf("post-regressing delta want 50/20, got %+v", tr6)
		}
		if !tr6.Incomplete {
			t.Fatalf("post-regressing delta must retain partial coverage: %+v", tr6)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(root, w.RunID()); err != nil {
			t.Fatal(err)
		}
	})

	// session-step-replay-across-ops: a session step contributes tokens at
	// most once, even when replayed under a new sequence.
	t.Run("session-step-replay-across-ops", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		snap := w.Snapshot()
		snap.Revision++
		if err := RecordStep(&snap, 6, RoleDeveloper, "alpha", "develop", "sess-replay", "part-1", "m", 10, UsageCounters{Input: usagePtr(10), Output: usagePtr(5), Cached: usagePtr(2), Reasoning: usagePtr(1)}, false); err != nil {
			t.Fatal(err)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(root, w.RunID())
		if err != nil {
			t.Fatal(err)
		}
		if len(loaded.TurnEvidence) != 1 {
			t.Fatalf("step must survive reload: %+v", loaded.TurnEvidence)
		}
		before := loaded.Usage[RoleDeveloper]
		snap = w.Snapshot()
		snap.Revision++
		// Same session and part under a new sequence: must be a no-op.
		if err := RecordStep(&snap, 7, RoleDeveloper, "alpha", "develop", "sess-replay", "part-1", "m", 10, UsageCounters{Input: usagePtr(10), Output: usagePtr(5), Cached: usagePtr(2), Reasoning: usagePtr(1)}, false); err != nil {
			t.Fatal(err)
		}
		if snap.Usage[RoleDeveloper].InputTokens != before.InputTokens || snap.Usage[RoleDeveloper].OutputTokens != before.OutputTokens || snap.Usage[RoleDeveloper].CachedTokens != before.CachedTokens || snap.Usage[RoleDeveloper].ReasoningTokens != before.ReasoningTokens {
			t.Fatalf("session step replay must not double-count tokens: %+v vs %+v", snap.Usage[RoleDeveloper], before)
		}
		if len(snap.TurnEvidence) != 2 {
			t.Fatalf("replay-only invocation must retain its turn evidence: %+v", snap.TurnEvidence)
		}
		replayTurn := findTurn(&snap, 7)
		if replayTurn == nil || !replayTurn.Incomplete || !replayTurn.Unattributed || replayTurn.DurationMs != 10 || replayTurn.Input != nil {
			t.Fatalf("replay-only turn must preserve timing and unknown coverage: %+v", replayTurn)
		}
		if len(snap.ObservedSteps) != 1 {
			t.Fatalf("session replay must not grow observed steps: %+v", snap.ObservedSteps)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		reloaded, err := Load(root, w.RunID())
		if err != nil {
			t.Fatal(err)
		}
		if reloaded.Usage[RoleDeveloper].InputTokens != before.InputTokens || reloaded.Usage[RoleDeveloper].OutputTokens != before.OutputTokens || reloaded.Usage[RoleDeveloper].CachedTokens != before.CachedTokens || reloaded.Usage[RoleDeveloper].ReasoningTokens != before.ReasoningTokens || len(reloaded.TurnEvidence) != 2 || findTurn(&reloaded, 7) == nil {
			t.Fatalf("replay idempotency must survive reload: %+v", reloaded.Usage[RoleDeveloper])
		}
		// A distinct part under the new sequence still counts once.
		snap = w.Snapshot()
		snap.Revision++
		if err := RecordStep(&snap, 7, RoleDeveloper, "alpha", "develop", "sess-replay", "part-2", "m", 10, UsageCounters{Input: usagePtr(7), Output: usagePtr(3)}, false); err != nil {
			t.Fatal(err)
		}
		tr7 := findTurn(&snap, 7)
		if tr7 == nil || tr7.Input == nil || *tr7.Input != 7 {
			t.Fatalf("distinct part under new seq must count: %+v", tr7)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("scope-transition-high-water-survives-reload", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		for _, obs := range []struct {
			seq   uint64
			scope string
			n     int64
		}{{1, "alpha", 100}, {2, "beta", 50}} {
			snap := w.Snapshot()
			snap.Revision++
			if err := RecordCumulative(&snap, obs.seq, RoleDeveloper, obs.scope, "develop", "scope-session", "m", 10, UsageCounters{Input: usagePtr(obs.n), Output: usagePtr(obs.n)}, false, false, obs.seq == 1); err != nil {
				t.Fatal(err)
			}
			if err := w.Save(snap); err != nil {
				t.Fatal(err)
			}
		}
		loaded, err := Load(root, w.RunID())
		if err != nil {
			t.Fatal(err)
		}
		if got := loaded.UsageBaselines["scope-session"].Input; got == nil || *got != 100 {
			t.Fatalf("scope transition lowered high-water: %+v", loaded.UsageBaselines["scope-session"])
		}
		snap := w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 3, RoleDeveloper, "beta", "develop", "scope-session", "m", 10, UsageCounters{Input: usagePtr(120), Output: usagePtr(120)}, false, false, false); err != nil {
			t.Fatal(err)
		}
		if got := snap.Usage[RoleDeveloper].InputTokens; got != 120 {
			t.Fatalf("scope transition double-counted: got %d want 120", got)
		}
		if tr := findTurn(&snap, 3); tr == nil || tr.Input == nil || *tr.Input != 20 || !tr.Incomplete {
			t.Fatalf("post-transition delta should remain partial: %+v", tr)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		if _, err := Load(root, w.RunID()); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("interruption-attribution-survives-regression", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		observations := []struct {
			seq         uint64
			n           int64
			interrupted bool
		}{{1, 100, false}, {2, 80, true}, {3, 90, false}, {4, 130, false}}
		for _, obs := range observations {
			snap := w.Snapshot()
			snap.Revision++
			if err := RecordCumulative(&snap, obs.seq, RoleDeveloper, "alpha", "develop", "interrupt-session", "m", 10, UsageCounters{Input: usagePtr(obs.n), Output: usagePtr(obs.n)}, false, obs.interrupted, obs.seq == 1); err != nil {
				t.Fatal(err)
			}
			if obs.seq == 2 {
				if err := SetUsageInterruption(&snap, obs.seq, "interrupt-session", "alpha", "agent-timeout", "operation timed out"); err != nil {
					t.Fatal(err)
				}
			}
			if err := w.Save(snap); err != nil {
				t.Fatal(err)
			}
		}
		loaded, err := Load(root, w.RunID())
		if err != nil {
			t.Fatal(err)
		}
		for _, seq := range []uint64{3, 4} {
			if tr := findTurn(&loaded, seq); tr == nil || !tr.Unattributed {
				t.Fatalf("turn %d lost interruption attribution: %+v", seq, tr)
			}
		}
		if tr := findTurn(&loaded, 2); tr == nil || tr.InterruptionTask != "alpha" || tr.InterruptionKind != "agent-timeout" || tr.InterruptionReason != "operation timed out" {
			t.Fatalf("interruption source not durable: %+v", tr)
		}
		if cur := loaded.UsageBaselines["interrupt-session"]; cur.Unattributed {
			t.Fatalf("attribution should clear after high-water advances: %+v", cur)
		}
	})

	// chargeable-complete-supplemental-partial: complete chargeable telemetry
	// remains usable (below limit, unblocked) when supplemental counters are
	// unavailable; supplemental gaps are preserved in evidence only.
	t.Run("chargeable-complete-supplemental-partial", func(t *testing.T) {
		root, err := CanonicalRoot(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		w, err := CreateRun(root, testApproval(t, root))
		if err != nil {
			t.Fatal(err)
		}
		defer w.Close()
		snap := w.Snapshot()
		snap.Revision++
		if err := RecordCumulative(&snap, 1, RoleDeveloper, "alpha", "develop", "sess-supp", "m", 100, UsageCounters{Input: usagePtr(60), Output: usagePtr(10), Cached: usagePtr(5), Reasoning: usagePtr(2)}, false, false, true); err != nil {
			t.Fatal(err)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		snap = w.Snapshot()
		snap.Revision++
		// Below-limit resume: complete input/output, observed cache, absent
		// reasoning. Must not trigger a token-budget hold.
		if err := RecordCumulative(&snap, 2, RoleDeveloper, "alpha", "develop", "sess-supp", "m", 100, UsageCounters{Input: usagePtr(80), Output: usagePtr(15), Cached: usagePtr(8), Reasoning: nil}, false, false, false); err != nil {
			t.Fatal(err)
		}
		tr := findTurn(&snap, 2)
		if tr == nil || tr.Input == nil || *tr.Input != 20 || tr.Output == nil || *tr.Output != 5 {
			t.Fatalf("chargeable delta want 20/5, got %+v", tr)
		}
		if tr.Incomplete || tr.Unattributed {
			t.Fatalf("complete chargeable must stay exact: %+v", tr)
		}
		if !tr.SupplementalIncomplete {
			t.Fatalf("absent reasoning must preserve supplemental coverage in evidence: %+v", tr)
		}
		if tr.Cached == nil || *tr.Cached != 3 || tr.Reasoning != nil {
			t.Fatalf("supplemental delta want cached 3 and unknown reasoning, got %+v", tr)
		}
		if got := snap.Usage[RoleDeveloper]; got.Incomplete || got.Unknown != 0 {
			t.Fatalf("complete chargeable must not mark role incomplete/unknown: %+v", got)
		}
		if !snap.Usage[RoleDeveloper].SupplementalIncomplete {
			t.Fatalf("role must preserve supplemental gaps without gating: %+v", snap.Usage[RoleDeveloper])
		}
		limit := int64(1000)
		if reason, blocked := ShouldBlockPaidTurn(snap, RoleDeveloper, &limit); blocked {
			t.Fatalf("below-limit complete chargeable must not block, got %q", reason)
		}
		if err := w.Save(snap); err != nil {
			t.Fatal(err)
		}
		loaded, err := Load(root, w.RunID())
		if err != nil {
			t.Fatal(err)
		}
		if reason, blocked := ShouldBlockPaidTurn(loaded, RoleDeveloper, &limit); blocked {
			t.Fatalf("usable chargeable telemetry must survive reload without blocking, got %q", reason)
		}
		if ltr := findTurn(&loaded, 2); ltr == nil || !ltr.SupplementalIncomplete || ltr.Incomplete {
			t.Fatalf("supplemental evidence must survive reload: %+v", ltr)
		}
	})
}
