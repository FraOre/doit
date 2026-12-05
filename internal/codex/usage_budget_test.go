package codex

// MVP-13 TestUsageBudget: bounded usage and quota observations.
//
// Synthetic fixtures are labeled; no real provider calls run. The fake
// executable supplies all native CLI output using the pinned 0.172.0 event
// shapes (thread.started, turn.completed with cumulative counters,
// turn.failed/error with structured messages). Each subtest preserves the
// existing result and session protocol while exercising scope, identity,
// coverage and quota.

import (
	"context"
	"strings"
	"testing"

	"github.com/FraOre/doit/internal/process"
)

func TestUsageCursorAndQuotaEvidence(t *testing.T) {
	if got := quotaKind("service unavailable for request req-429"); got != "" {
		t.Fatalf("request id classified as quota: %q", got)
	}
	if got := quotaKind("HTTP 429 from provider"); got != QuotaKindRateLimit {
		t.Fatalf("HTTP status 429 = %q", got)
	}
	terminals := &streamState{}
	for _, line := range []string{`{"type":"error","message":"temporary failure"}`, `{"type":"error","message":"HTTP 429"}`} {
		if fatal := parseStreamLine([]byte(line), terminals); fatal != "" {
			t.Fatalf("parse terminal: %s", fatal)
		}
	}
	if kind, _, _ := quotaSignalFromState(terminals); kind != QuotaKindRateLimit {
		t.Fatalf("later quota event lost: %q", kind)
	}
	st := &streamState{sessions: []string{"thr-a"}, turnCompleted: 1, completedUsage: []rawUsage{{input: int64Ptr(10), output: int64Ptr(2), present: true}}}
	base := int64(1)
	var out Result
	fillUsage(&out, st, Request{OpID: "op-a", ResumeSessionID: "thr-a", Baseline: &Usage{SessionID: "thr-b", Scope: UsageScopeCumulativeSnapshot, InputTokens: &base, OutputTokens: &base}}, false)
	if !out.Usage.Incomplete || out.Usage.InputTokens != nil || out.Snapshot != nil {
		t.Fatalf("mismatched cursor was used: %+v", out)
	}
	out = Result{}
	fillUsage(&out, st, Request{OpID: "op-a", ResumeSessionID: "thr-other", Baseline: &Usage{InputTokens: &base, OutputTokens: &base}}, false)
	if !out.Usage.Incomplete || out.Usage.InputTokens != nil || out.Snapshot != nil {
		t.Fatalf("mismatched resumed thread was used: %+v", out)
	}
	out = Result{}
	st.incomplete = true
	fillUsage(&out, st, Request{OpID: "op-a"}, false)
	if !out.Usage.Incomplete || out.Snapshot != nil {
		t.Fatalf("incomplete stream published complete usage/cursor: %+v", out)
	}
}

func int64Ptr(v int64) *int64 { return &v }

func intVal(t *testing.T, p *int64, what string) int64 {
	t.Helper()
	if p == nil {
		t.Fatalf("%s is unknown, want known counter", what)
	}
	return *p
}

func TestUsageBudget(t *testing.T) {
	t.Run("native-scope fresh cumulative delta", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)
		priv := tempPrivateDir(t)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_SESSION": "thr-budget-001", "FAKE_INPUT": "120", "FAKE_CACHED_IN": "30",
			"FAKE_CACHE_WRITE": "10", "FAKE_OUTPUT": "25", "FAKE_REASONING": "7",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000201", "cand-abc", "approved"),
		})
		req := baseReviewRequest(work, priv, "alpha", "op-000201", "cand-abc", "review", "", parent)
		res, err := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if err != nil || res.ErrorKind != KindOK {
			t.Fatalf("fresh run = %+v, %v", res, err)
		}
		// Known cumulative counters preserved; cached is read+write.
		if got := intVal(t, res.Usage.InputTokens, "input"); got != 120 {
			t.Fatalf("input = %d, want 120", got)
		}
		if got := intVal(t, res.Usage.OutputTokens, "output"); got != 25 {
			t.Fatalf("output = %d, want 25", got)
		}
		if got := intVal(t, res.Usage.CachedTokens, "cached"); got != 40 {
			t.Fatalf("cached = %d, want 40 (30+10)", got)
		}
		if got := intVal(t, res.Usage.ReasoningTokens, "reasoning"); got != 7 {
			t.Fatalf("reasoning = %d", got)
		}
		// Chargeable is input plus output only: cached/reasoning stay
		// supplemental and are never folded into input/output.
		if *res.Usage.InputTokens == 160 {
			t.Fatalf("input must not sum cached: %+v", res.Usage)
		}
		if res.Usage.Incomplete {
			t.Fatalf("complete fresh delta must not be incomplete: %+v", res.Usage)
		}
		if res.Usage.Unattributed {
			t.Fatalf("clean delta must not be unattributed: %+v", res.Usage)
		}
		if res.Usage.Scope != UsageScopeCumulativeDelta {
			t.Fatalf("scope = %q, want cumulative-delta", res.Usage.Scope)
		}
		if res.Usage.SessionID != "thr-budget-001" {
			t.Fatalf("usage session = %q", res.Usage.SessionID)
		}
		if res.Usage.ObservationID != "thr-budget-001#turns:1#op:op-000201" {
			t.Fatalf("observation ID = %q", res.Usage.ObservationID)
		}
		if res.Usage.Turns != 1 {
			t.Fatalf("turns = %d, want 1", res.Usage.Turns)
		}
		if len(res.Usage.ObservationID) > maxObservationID {
			t.Fatalf("observation ID exceeds bound")
		}
		if res.SessionID != "thr-budget-001" {
			t.Fatalf("result session = %q", res.SessionID)
		}
		if res.Quota.Known {
			t.Fatalf("clean run must not report quota: %+v", res.Quota)
		}
		// Thread-scoped cumulative snapshot mirrors the absolute counters.
		if res.Snapshot == nil {
			t.Fatalf("fresh snapshot must be present: %+v", res)
		}
		if got := intVal(t, res.Snapshot.InputTokens, "snapshot input"); got != 120 {
			t.Fatalf("snapshot input = %d", got)
		}
		if got := intVal(t, res.Snapshot.OutputTokens, "snapshot output"); got != 25 {
			t.Fatalf("snapshot output = %d", got)
		}
		if res.Snapshot.Scope != UsageScopeCumulativeSnapshot || res.Snapshot.SessionID != "thr-budget-001" {
			t.Fatalf("snapshot scope/identity = %+v", res.Snapshot)
		}
		if res.Snapshot.ObservationID != "thr-budget-001#snapshot:1#op:op-000201" {
			t.Fatalf("snapshot ID = %q", res.Snapshot.ObservationID)
		}
		if res.Snapshot.Incomplete {
			t.Fatalf("fresh snapshot must not be incomplete: %+v", res.Snapshot)
		}
	})

	t.Run("native-protocol resumed cumulative with and without cursor", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)

		// Resumed with cursor: delta = observed - baseline.
		priv := tempPrivateDir(t)
		baseIn, baseOut, baseCached, baseReason := int64(100), int64(20), int64(30), int64(5)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_SESSION": "thr-budget-002", "FAKE_INPUT": "150", "FAKE_CACHED_IN": "50",
			"FAKE_CACHE_WRITE": "10", "FAKE_OUTPUT": "35", "FAKE_REASONING": "9",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000202", "cand-abc", "approved"),
		})
		req := baseReviewRequest(work, priv, "alpha", "op-000202", "cand-abc", "review", "thr-budget-002", parent)
		req.Baseline = &Usage{InputTokens: &baseIn, OutputTokens: &baseOut, CachedTokens: &baseCached, ReasoningTokens: &baseReason}
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindOK {
			t.Fatalf("resumed run = %+v", res)
		}
		if got := intVal(t, res.Usage.InputTokens, "input"); got != 50 {
			t.Fatalf("resumed input delta want 50, got %d", got)
		}
		if got := intVal(t, res.Usage.OutputTokens, "output"); got != 15 {
			t.Fatalf("resumed output delta want 15, got %d", got)
		}
		if got := intVal(t, res.Usage.CachedTokens, "cached"); got != 30 {
			t.Fatalf("resumed cached delta want 30 (60-30), got %d", got)
		}
		if res.Usage.Scope != UsageScopeCumulativeDelta || res.Usage.SessionID != "thr-budget-002" {
			t.Fatalf("resumed scope/identity = %+v", res.Usage)
		}
		if res.Usage.ObservationID != "thr-budget-002#turns:1#op:op-000202" {
			t.Fatalf("resumed observation ID = %q", res.Usage.ObservationID)
		}
		if res.SessionID != "thr-budget-002" {
			t.Fatalf("resumed session = %q", res.SessionID)
		}
		// Snapshot carries the absolute observed counters alongside the delta.
		if res.Snapshot == nil {
			t.Fatalf("resumed snapshot must be present: %+v", res)
		}
		if got := intVal(t, res.Snapshot.InputTokens, "snapshot input"); got != 150 {
			t.Fatalf("snapshot input = %d, want observed 150", got)
		}
		if got := intVal(t, res.Snapshot.OutputTokens, "snapshot output"); got != 35 {
			t.Fatalf("snapshot output = %d", got)
		}
		if res.Snapshot.Scope != UsageScopeCumulativeSnapshot || res.Snapshot.SessionID != "thr-budget-002" {
			t.Fatalf("snapshot scope/identity = %+v", res.Snapshot)
		}

		// Resumed without cursor yields unknown usage but keeps scope.
		priv2 := tempPrivateDir(t)
		cfg2 := baseConfig(fake, map[string]string{
			"FAKE_SESSION": "thr-budget-003",
			"FAKE_FINAL":   validReviewVerdict("alpha", "op-000203", "cand-abc", "approved"),
		})
		req2 := baseReviewRequest(work, priv2, "alpha", "op-000203", "cand-abc", "review", "thr-budget-003", parent)
		res2, _ := Run(context.Background(), process.New(), cfg2, req2, caps, nil)
		if res2.ErrorKind != KindOK {
			t.Fatalf("resumed without cursor must keep verdict: %+v", res2)
		}
		if !res2.Usage.Incomplete || res2.Usage.InputTokens != nil || res2.Usage.OutputTokens != nil {
			t.Fatalf("resumed without cursor must be unknown: %+v", res2.Usage)
		}
		// Absent counters remain unknown (nil, not zero).
		if res2.Usage.CachedTokens != nil || res2.Usage.ReasoningTokens != nil {
			t.Fatalf("absent supplemental must stay unknown: %+v", res2.Usage)
		}
		if res2.Usage.Scope != UsageScopeCumulativeDelta || res2.Usage.SessionID != "thr-budget-003" {
			t.Fatalf("unknown usage keeps scope/identity: %+v", res2.Usage)
		}
		if res2.Usage.ObservationID != "thr-budget-003#turns:1#op:op-000203" {
			t.Fatalf("unknown observation ID = %q", res2.Usage.ObservationID)
		}
		// The validated snapshot can seed the next resume while the delta stays unknown.
		if res2.Snapshot == nil {
			t.Fatalf("unknown-delta snapshot must be present to seed the next resume: %+v", res2)
		}
		if got := intVal(t, res2.Snapshot.InputTokens, "snapshot input"); got != 100 {
			t.Fatalf("snapshot input = %d, want observed 100", got)
		}
		if res2.Snapshot.Scope != UsageScopeCumulativeSnapshot || res2.Snapshot.SessionID != "thr-budget-003" {
			t.Fatalf("unknown-delta snapshot scope = %+v", res2.Snapshot)
		}

		// Regressing counters yield incomplete/partial lower bounds.
		priv3 := tempPrivateDir(t)
		bigIn, bigOut := int64(1000), int64(500)
		cfg3 := baseConfig(fake, map[string]string{
			"FAKE_MODE": "regressive", "FAKE_SESSION": "thr-budget-004",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000204", "cand-abc", "approved"),
		})
		req3 := baseReviewRequest(work, priv3, "alpha", "op-000204", "cand-abc", "review", "thr-budget-004", parent)
		req3.Baseline = &Usage{InputTokens: &bigIn, OutputTokens: &bigOut}
		res3, _ := Run(context.Background(), process.New(), cfg3, req3, caps, nil)
		if res3.ErrorKind != KindOK {
			t.Fatalf("regressing must keep verdict: %+v", res3)
		}
		if !res3.Usage.Incomplete {
			t.Fatalf("regressing must be incomplete: %+v", res3.Usage)
		}
		if res3.Usage.Scope != UsageScopeCumulativeDelta {
			t.Fatalf("regressing scope = %q", res3.Usage.Scope)
		}
	})

	t.Run("native-protocol repeated and partial", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)

		// Repeated turn.completed events are contradictory: protocol error
		// with unknown usage, but scope/identity preserved.
		cfgMulti := baseConfig(fake, map[string]string{
			"FAKE_MODE": "multi_completed", "FAKE_SESSION": "thr-budget-multi-005",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000205", "cand-abc", "approved"),
		})
		reqM := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000205", "cand-abc", "review", "", parent)
		resM, _ := Run(context.Background(), process.New(), cfgMulti, reqM, caps, nil)
		if resM.ErrorKind != KindProtocol || !strings.Contains(resM.Detail, "multiple") {
			t.Fatalf("repeated completions must be protocol: %+v", resM)
		}
		if !resM.Usage.Incomplete {
			t.Fatalf("repeated must be incomplete: %+v", resM.Usage)
		}
		if resM.Usage.InputTokens != nil || resM.Usage.OutputTokens != nil {
			t.Fatalf("contradictory usage must stay unknown: %+v", resM.Usage)
		}
		if resM.Usage.Scope != UsageScopeCumulativeDelta || resM.Usage.SessionID != "thr-budget-multi-005" {
			t.Fatalf("repeated scope/identity = %+v", resM.Usage)
		}
		if resM.Usage.Turns != 2 {
			t.Fatalf("repeated turns = %d, want 2", resM.Usage.Turns)
		}

		// Partial: turn.completed without usable counters.
		cfgNoUsage := baseConfig(fake, map[string]string{
			"FAKE_MODE": "no_usage", "FAKE_SESSION": "thr-budget-nousage-006",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000206", "cand-abc", "approved"),
		})
		reqN := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000206", "cand-abc", "review", "", parent)
		resN, _ := Run(context.Background(), process.New(), cfgNoUsage, reqN, caps, nil)
		if resN.ErrorKind != KindOK {
			t.Fatalf("partial usage keeps verdict: %+v", resN)
		}
		if !resN.Usage.Incomplete || resN.Usage.InputTokens != nil {
			t.Fatalf("partial must be unknown: %+v", resN.Usage)
		}
		if resN.Usage.Scope != UsageScopeCumulativeDelta {
			t.Fatalf("partial scope = %q", resN.Usage.Scope)
		}
	})

	t.Run("native-quota bounded and distinct", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)

		// Quota signal: structured usage-limit error.
		cfgQ := baseConfig(fake, map[string]string{
			"FAKE_MODE": "terminal_quota", "FAKE_SESSION": "thr-budget-quota-007",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000207", "cand-abc", "approved"),
		})
		reqQ := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000207", "cand-abc", "review", "", parent)
		resQ, _ := Run(context.Background(), process.New(), cfgQ, reqQ, caps, nil)
		if resQ.ErrorKind != KindQuota {
			t.Fatalf("quota must classify as quota, got %+v", resQ)
		}
		if !resQ.Quota.Known || resQ.Quota.Kind != QuotaKindQuota {
			t.Fatalf("quota observation = %+v", resQ.Quota)
		}
		if !strings.Contains(strings.ToLower(resQ.Quota.Detail), "usage limit") {
			t.Fatalf("quota detail = %q", resQ.Quota.Detail)
		}
		if len(resQ.Quota.Detail) > maxQuotaDetail {
			t.Fatalf("quota detail exceeds bound: %d", len(resQ.Quota.Detail))
		}
		if resQ.Quota.SessionID != "thr-budget-quota-007" {
			t.Fatalf("quota session = %q", resQ.Quota.SessionID)
		}
		if !strings.Contains(resQ.Quota.ResetHint, "resets at") {
			t.Fatalf("quota reset hint = %q", resQ.Quota.ResetHint)
		}
		if len(resQ.Quota.ResetHint) > maxResetHint {
			t.Fatalf("reset hint exceeds bound")
		}
		// Usage scope preserved even on quota terminal.
		if resQ.Usage.Scope != UsageScopeCumulativeDelta || resQ.Usage.SessionID != "thr-budget-quota-007" {
			t.Fatalf("quota usage scope = %+v", resQ.Usage)
		}

		// Rate-limit signal retains a bounded quota observation while keeping
		// its provider ErrorKind distinct from generic provider failure and
		// from quota.
		cfgR := baseConfig(fake, map[string]string{
			"FAKE_MODE": "terminal_provider", "FAKE_SESSION": "thr-budget-ratelimit-008",
		})
		reqR := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000208", "cand-abc", "review", "", parent)
		resR, _ := Run(context.Background(), process.New(), cfgR, reqR, caps, nil)
		if resR.ErrorKind != KindProvider {
			t.Fatalf("rate-limit must stay provider, got %+v", resR)
		}
		if !resR.Quota.Known || resR.Quota.Kind != QuotaKindRateLimit {
			t.Fatalf("rate-limit observation = %+v (want rate-limit)", resR.Quota)
		}
		if !strings.Contains(strings.ToLower(resR.Quota.Detail), "rate limit") {
			t.Fatalf("rate-limit detail = %q", resR.Quota.Detail)
		}

		// Generic failure stays distinct: protocol with no quota.
		cfgG := baseConfig(fake, map[string]string{
			"FAKE_MODE": "terminal_generic", "FAKE_SESSION": "thr-budget-generic-009",
		})
		reqG := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000209", "cand-abc", "review", "", parent)
		resG, _ := Run(context.Background(), process.New(), cfgG, reqG, caps, nil)
		if resG.ErrorKind != KindProtocol {
			t.Fatalf("generic must be protocol, got %+v", resG)
		}
		if resG.Quota.Known {
			t.Fatalf("generic failure must not populate quota: %+v", resG.Quota)
		}

		// Stderr prose never drives quota/provider.
		cfgS := baseConfig(fake, map[string]string{
			"FAKE_MODE": "quota_stderr_only", "FAKE_SESSION": "thr-budget-stderr-010",
		})
		reqS := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000210", "cand-abc", "review", "", parent)
		resS, _ := Run(context.Background(), process.New(), cfgS, reqS, caps, nil)
		if resS.ErrorKind == KindQuota || resS.ErrorKind == KindProvider || resS.Quota.Known {
			t.Fatalf("stderr prose must not trigger quota/provider: %+v %+v", resS.ErrorKind, resS.Quota)
		}
	})

	t.Run("native-quota interrupted stays unattributed", func(t *testing.T) {
		// Synthetic cumulative observation interrupted mid-turn: the delta
		// is retained as a lower bound but marked unattributed.
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)
		priv := tempPrivateDir(t)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_SESSION": "thr-budget-interrupted-011",
			"FAKE_FINAL":   validReviewVerdict("alpha", "op-000211", "cand-abc", "approved"),
		})
		req := baseReviewRequest(work, priv, "alpha", "op-000211", "cand-abc", "review", "", parent)
		// Direct unit check: fresh delta interrupted.
		st := &streamState{}
		st.observeSession("thr-budget-interrupted-011")
		st.turnCompleted = 1
		st.completedUsage = append(st.completedUsage, rawUsage{
			input: intPtr(50), output: intPtr(10),
			cachedIn: intPtr(5), cacheWrite: intPtr(2), reasoning: intPtr(1),
			present: true,
		})
		var out Result
		fillUsage(&out, st, req, true)
		if got := intVal(t, out.Usage.InputTokens, "input"); got != 50 {
			t.Fatalf("interrupted input = %d", got)
		}
		if !out.Usage.Incomplete || !out.Usage.Unattributed {
			t.Fatalf("interrupted must be incomplete+unattributed: %+v", out.Usage)
		}
		if out.Usage.Scope != UsageScopeCumulativeDelta {
			t.Fatalf("interrupted scope = %q", out.Usage.Scope)
		}
		var clean Result
		fillUsage(&clean, st, req, false)
		if clean.Usage.Unattributed {
			t.Fatalf("clean must not be unattributed: %+v", clean.Usage)
		}
		_ = caps
		_ = cfg
	})

	t.Run("native-protocol distinct IDs on session reuse", func(t *testing.T) {
		// Two operations in one thread with equal turn counts must have
		// distinct stable observation IDs bound to the operation identity.
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)
		thread := "thr-budget-reuse-012"
		cfg1 := baseConfig(fake, map[string]string{
			"FAKE_SESSION": thread,
			"FAKE_FINAL":   validReviewVerdict("alpha", "op-000212", "cand-abc", "approved"),
		})
		req1 := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000212", "cand-abc", "review", "", parent)
		res1, _ := Run(context.Background(), process.New(), cfg1, req1, caps, nil)
		if res1.ErrorKind != KindOK {
			t.Fatalf("first reuse run = %+v", res1)
		}
		cfg2 := baseConfig(fake, map[string]string{
			"FAKE_SESSION": thread,
			"FAKE_FINAL":   validReviewVerdict("alpha", "op-000213", "cand-abc", "approved"),
		})
		req2 := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000213", "cand-abc", "review", "", parent)
		res2, _ := Run(context.Background(), process.New(), cfg2, req2, caps, nil)
		if res2.ErrorKind != KindOK {
			t.Fatalf("second reuse run = %+v", res2)
		}
		if res1.Usage.Turns != 1 || res2.Usage.Turns != 1 {
			t.Fatalf("equal turn counts expected: %+v %+v", res1.Usage, res2.Usage)
		}
		if res1.Usage.ObservationID == res2.Usage.ObservationID {
			t.Fatalf("consecutive observations in one thread must have distinct IDs: %q", res1.Usage.ObservationID)
		}
		if res1.Usage.ObservationID != thread+"#turns:1#op:op-000212" {
			t.Fatalf("first reuse ID = %q", res1.Usage.ObservationID)
		}
		if res2.Usage.ObservationID != thread+"#turns:1#op:op-000213" {
			t.Fatalf("second reuse ID = %q", res2.Usage.ObservationID)
		}
		if res1.Snapshot == nil || res2.Snapshot == nil {
			t.Fatalf("reuse snapshots must be present: %+v %+v", res1.Snapshot, res2.Snapshot)
		}
		if res1.Snapshot.ObservationID == res2.Snapshot.ObservationID {
			t.Fatalf("reuse snapshot IDs must differ: %q", res1.Snapshot.ObservationID)
		}
	})

	t.Run("native-protocol resume without cursor then with snapshot", func(t *testing.T) {
		// A validated snapshot seeds the next resume while the current
		// no-baseline delta stays unknown.
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "codex")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)
		thread := "thr-budget-snap-013"
		// First resumed turn without a cursor: delta unknown, snapshot valid.
		cfg1 := baseConfig(fake, map[string]string{
			"FAKE_SESSION": thread, "FAKE_INPUT": "150", "FAKE_CACHED_IN": "50",
			"FAKE_CACHE_WRITE": "10", "FAKE_OUTPUT": "35", "FAKE_REASONING": "9",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000214", "cand-abc", "approved"),
		})
		req1 := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000214", "cand-abc", "review", thread, parent)
		res1, _ := Run(context.Background(), process.New(), cfg1, req1, caps, nil)
		if res1.ErrorKind != KindOK {
			t.Fatalf("first snapshot run = %+v", res1)
		}
		if !res1.Usage.Incomplete || res1.Usage.InputTokens != nil {
			t.Fatalf("no-baseline delta must stay unknown: %+v", res1.Usage)
		}
		if res1.Snapshot == nil {
			t.Fatalf("no-baseline snapshot must be present: %+v", res1)
		}
		if got := intVal(t, res1.Snapshot.InputTokens, "snapshot input"); got != 150 {
			t.Fatalf("snapshot input = %d, want 150", got)
		}
		// Second resumed turn seeded with the returned snapshot.
		cfg2 := baseConfig(fake, map[string]string{
			"FAKE_SESSION": thread, "FAKE_INPUT": "170", "FAKE_CACHED_IN": "60",
			"FAKE_CACHE_WRITE": "10", "FAKE_OUTPUT": "40", "FAKE_REASONING": "11",
			"FAKE_FINAL": validReviewVerdict("alpha", "op-000215", "cand-abc", "approved"),
		})
		req2 := baseReviewRequest(work, tempPrivateDir(t), "alpha", "op-000215", "cand-abc", "review", thread, parent)
		req2.Baseline = res1.Snapshot
		res2, _ := Run(context.Background(), process.New(), cfg2, req2, caps, nil)
		if res2.ErrorKind != KindOK {
			t.Fatalf("second snapshot run = %+v", res2)
		}
		if got := intVal(t, res2.Usage.InputTokens, "input delta"); got != 20 {
			t.Fatalf("chained delta input = %d, want 170-150=20", got)
		}
		if got := intVal(t, res2.Usage.OutputTokens, "output delta"); got != 5 {
			t.Fatalf("chained delta output = %d, want 40-35=5", got)
		}
		if res2.Snapshot == nil || res2.Snapshot.InputTokens == nil || *res2.Snapshot.InputTokens != 170 {
			t.Fatalf("chained snapshot must carry observed 170: %+v", res2.Snapshot)
		}
	})

	t.Run("native-quota explicit survives generic and incidental unknown", func(t *testing.T) {
		// Generic terminal plus explicit quota: the quota signal survives
		// independently of terminal precedence.
		st := &streamState{}
		st.observeSession("thr-budget-mixed-016")
		st.turnFailed = &terminalError{message: "something went wrong: transient failure"}
		st.errorEvent = &terminalError{message: "You've hit your usage limit. Switch to another model now, resets at 12:00."}
		var out Result
		fillUsage(&out, st, baseReviewRequest(t.TempDir(), tempPrivateDir(t), "alpha", "op-000216", "cand-abc", "review", "", nil), false)
		fillQuota(&out, st, st.turnFailed.message)
		if !out.Quota.Known || out.Quota.Kind != QuotaKindQuota {
			t.Fatalf("explicit quota must survive generic: %+v", out.Quota)
		}
		if !strings.Contains(strings.ToLower(out.Quota.Detail), "usage limit") {
			t.Fatalf("quota detail = %q", out.Quota.Detail)
		}
		// Incidental quota-like text never counts as a structured signal.
		if got := quotaKind("authentication quota 401: wrapper chatter"); got != "" {
			t.Fatalf("incidental quota text must leave quota unknown, got %q", got)
		}
		if got := quotaKind("error 4290 detected in logs"); got != "" {
			t.Fatalf("embedded 4290 must not trigger rate-limit, got %q", got)
		}
		if got := quotaKind("quota"); got != "" {
			t.Fatalf("bare quota must not trigger, got %q", got)
		}
		if got := quotaKind("rate limit exceeded: please retry after 30s"); got != QuotaKindRateLimit {
			t.Fatalf("explicit rate-limit must stay rate-limit, got %q", got)
		}
		// Conflicting sessions stay incomplete with unknown delta but keep scope handling.
		st2 := &streamState{}
		st2.observeSession("thr-a")
		st2.observeSession("thr-b")
		st2.turnCompleted = 1
		st2.completedUsage = append(st2.completedUsage, rawUsage{input: intPtr(10), output: intPtr(5), present: true})
		var out2 Result
		fillUsage(&out2, st2, baseReviewRequest(t.TempDir(), tempPrivateDir(t), "alpha", "op-000217", "cand-abc", "review", "", nil), false)
		if !out2.Usage.Incomplete {
			t.Fatalf("conflicting sessions must be incomplete: %+v", out2.Usage)
		}
		if out2.Usage.Scope != "" || out2.Usage.ObservationID != "" {
			t.Fatalf("conflicting must not report scoped identity: %+v", out2.Usage)
		}
		if out2.Snapshot != nil {
			t.Fatalf("conflicting must not produce a snapshot: %+v", out2.Snapshot)
		}
	})
}

func intPtr(v int64) *int64 { return &v }
