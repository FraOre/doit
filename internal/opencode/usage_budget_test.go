package opencode

// MVP-13 TestUsageBudget: bounded usage and quota observations.
//
// Synthetic fixtures are labeled; no real provider calls run. The fake
// executable supplies all native CLI output, including the pinned 2.4.3
// shapes and the new quota/rate-limit error shapes. Each subtest preserves
// the existing result and session protocol (session evidence, envelope
// binding, cleanup) while exercising scope, identity, coverage and quota.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/FraOre/doit/internal/process"
)

func TestUsageDisputesAndQuotaEvidence(t *testing.T) {
	if got := quotaKind("service unavailable for request req-429", ""); got != "" {
		t.Fatalf("request id classified as quota: %q", got)
	}
	if got := quotaKind("HTTP 429 from provider", ""); got != QuotaKindRateLimit {
		t.Fatalf("HTTP status 429 = %q", got)
	}
	st := &streamState{sessions: []string{"ses-a", "ses-b"}, hasInput: true, inputSum: 10, hasOutput: true, outputSum: 4}
	var out Result
	fillUsage(&out, st, "op-a", false)
	if !out.Usage.Incomplete || out.Usage.InputTokens != nil || out.Usage.OutputTokens != nil {
		t.Fatalf("mixed-session totals were reported: %+v", out.Usage)
	}
	st = &streamState{sessions: []string{"ses-a"}, hasInput: true, inputSum: 10, hasOutput: true, outputSum: 4, contradictory: true}
	out = Result{}
	fillUsage(&out, st, "op-a", false)
	if !out.Usage.Incomplete || out.Usage.InputTokens != nil || out.Usage.OutputTokens != nil {
		t.Fatalf("contradictory totals were reported: %+v", out.Usage)
	}
}

func intVal(t *testing.T, p *int64, what string) int64 {
	t.Helper()
	if p == nil {
		t.Fatalf("%s is unknown, want known counter", what)
	}
	return *p
}

func mustPtr(v int64) *int64 { return &v }

func TestUsageBudget(t *testing.T) {
	t.Run("native-scope fresh per-step sum", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{
			"FAKE_SESSION": "ses-budget-001",
			"FAKE_TEXT":    validEnvelope("alpha", "op-000201", "ready"),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000201", "work", "", parent)
		res, err := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if err != nil || res.ErrorKind != KindOK || res.Outcome != "ready" {
			t.Fatalf("fresh run = %+v, %v", res, err)
		}
		// Known counters preserved.
		if got := intVal(t, res.Usage.InputTokens, "input"); got != 10 {
			t.Fatalf("input = %d, want 10", got)
		}
		if got := intVal(t, res.Usage.OutputTokens, "output"); got != 5 {
			t.Fatalf("output = %d, want 5", got)
		}
		if got := intVal(t, res.Usage.CachedTokens, "cached"); got != 1 {
			t.Fatalf("cached = %d, want 1 (read 1 + write 0)", got)
		}
		if got := intVal(t, res.Usage.ReasoningTokens, "reasoning"); got != 1 {
			t.Fatalf("reasoning = %d, want 1", got)
		}
		// Chargeable is input plus output only: cached/reasoning are
		// supplemental and never folded into input/output.
		if *res.Usage.InputTokens == 11 || *res.Usage.InputTokens == 10+1+1 {
			t.Fatalf("input must not sum cached/reasoning: %+v", res.Usage)
		}
		// Coverage and scope/identity.
		if res.Usage.Incomplete {
			t.Fatalf("complete per-step sum must not be incomplete: %+v", res.Usage)
		}
		if res.Usage.Unattributed {
			t.Fatalf("clean delta must not be unattributed: %+v", res.Usage)
		}
		if res.Usage.Scope != UsageScopePerStepSum {
			t.Fatalf("scope = %q, want %q", res.Usage.Scope, UsageScopePerStepSum)
		}
		if res.Usage.SessionID != "ses-budget-001" {
			t.Fatalf("usage session = %q, want ses-budget-001", res.Usage.SessionID)
		}
		if res.Usage.ObservationID != "ses-budget-001#steps:1#op:op-000201" {
			t.Fatalf("observation ID = %q", res.Usage.ObservationID)
		}
		if res.Usage.CountedSteps != 1 {
			t.Fatalf("counted steps = %d, want 1", res.Usage.CountedSteps)
		}
		if len(res.Usage.ObservationID) > maxObservationID {
			t.Fatalf("observation ID exceeds bound: %q", res.Usage.ObservationID)
		}
		if res.SessionID != "ses-budget-001" {
			t.Fatalf("result session = %q", res.SessionID)
		}
		if res.Quota.Known {
			t.Fatalf("clean run must not report quota: %+v", res.Quota)
		}
	})

	t.Run("native-scope resumed keeps per-step identity", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		resume := "ses-budget-resume-002"
		listJSON, _ := json.Marshal([]map[string]string{{"id": resume, "directory": work}})
		cfg := baseConfig(fake, map[string]string{
			"FAKE_SESSION":       resume,
			"FAKE_TEXT":          validEnvelope("alpha", "op-000202", "ready"),
			"FAKE_SESSIONS_JSON": string(listJSON),
		})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000202", "continue", resume, parent)
		var observed []string
		res, err := Run(context.Background(), process.New(), cfg, req, caps, func(id string) error {
			observed = append(observed, id)
			return nil
		})
		if err != nil || res.ErrorKind != KindOK || res.SessionID != resume {
			t.Fatalf("resumed run = %+v, %v", res, err)
		}
		if len(observed) != 1 || observed[0] != resume {
			t.Fatalf("observer = %v", observed)
		}
		// Resumed per-step sum stays scoped to the resumed session and does
		// not masquerade as a cumulative delta.
		if res.Usage.Scope != UsageScopePerStepSum {
			t.Fatalf("resumed scope = %q", res.Usage.Scope)
		}
		if res.Usage.SessionID != resume {
			t.Fatalf("resumed usage session = %q", res.Usage.SessionID)
		}
		if !strings.HasPrefix(res.Usage.ObservationID, resume+"#steps:") {
			t.Fatalf("resumed observation ID = %q", res.Usage.ObservationID)
		}
		if got := intVal(t, res.Usage.InputTokens, "input"); got != 10 {
			t.Fatalf("resumed input = %d", got)
		}
	})

	t.Run("native-protocol repeated and partial", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		// Repeated part counts once.
		cfgDedup := baseConfig(fake, map[string]string{
			"FAKE_MODE": "ok_dedup", "FAKE_SESSION": "ses-budget-dedup-003",
			"FAKE_TEXT": validEnvelope("alpha", "op-000203", "ready"),
		})
		caps := mustPreflight(t, process.New(), cfgDedup, work, parent)
		req := baseRequest(work, "alpha", "op-000203", "work", "", parent)
		res, _ := Run(context.Background(), process.New(), cfgDedup, req, caps, nil)
		if res.ErrorKind != KindOK {
			t.Fatalf("dedup run = %+v", res)
		}
		if got := intVal(t, res.Usage.InputTokens, "input"); got != 17 {
			t.Fatalf("dedup input = %d, want 17 (10+7, repeated s1 once)", got)
		}
		if got := intVal(t, res.Usage.OutputTokens, "output"); got != 8 {
			t.Fatalf("dedup output = %d, want 8", got)
		}
		if res.Usage.CountedSteps != 2 {
			t.Fatalf("dedup counted steps = %d, want 2", res.Usage.CountedSteps)
		}
		if len(res.StepUsage) != 2 || res.StepUsage[0].SessionID != "ses-budget-dedup-003" || res.StepUsage[0].PartID != "prt_s1" || res.StepUsage[1].PartID != "prt_s2" {
			t.Fatalf("deduplicated per-part records = %+v", res.StepUsage)
		}
		if res.Usage.Scope != UsageScopePerStepSum || res.Usage.SessionID != "ses-budget-dedup-003" {
			t.Fatalf("dedup scope/identity = %+v", res.Usage)
		}
		// Partial tail: usage-less final step keeps envelope with lower bound.
		cfgPartial := baseConfig(fake, map[string]string{
			"FAKE_MODE": "partial_tail", "FAKE_SESSION": "ses-budget-partial-004",
			"FAKE_TEXT": validEnvelope("alpha", "op-000204", "ready"),
		})
		req2 := baseRequest(work, "alpha", "op-000204", "work", "", parent)
		res2, _ := Run(context.Background(), process.New(), cfgPartial, req2, caps, nil)
		if res2.ErrorKind != KindOK || res2.Outcome != "ready" {
			t.Fatalf("partial run = %+v", res2)
		}
		if !res2.Usage.Incomplete {
			t.Fatalf("partial must be incomplete: %+v", res2.Usage)
		}
		if got := intVal(t, res2.Usage.InputTokens, "input"); got != 10 {
			t.Fatalf("partial lower bound input = %d", got)
		}
		if res2.Usage.CountedSteps != 1 {
			t.Fatalf("partial counted = %d, want 1", res2.Usage.CountedSteps)
		}
		// Missing tail: no usage at all, counters stay unknown, scope kept.
		cfgMissing := baseConfig(fake, map[string]string{
			"FAKE_MODE": "missing_tail", "FAKE_SESSION": "ses-budget-missing-005",
			"FAKE_TEXT": validEnvelope("alpha", "op-000205", "ready"),
		})
		req3 := baseRequest(work, "alpha", "op-000205", "work", "", parent)
		res3, _ := Run(context.Background(), process.New(), cfgMissing, req3, caps, nil)
		if res3.ErrorKind != KindOK {
			t.Fatalf("missing tail run = %+v", res3)
		}
		if !res3.Usage.Incomplete {
			t.Fatalf("missing tail must be incomplete: %+v", res3.Usage)
		}
		if res3.Usage.InputTokens != nil || res3.Usage.OutputTokens != nil {
			t.Fatalf("absent counters must remain unknown: %+v", res3.Usage)
		}
		if res3.Usage.Scope != UsageScopePerStepSum || res3.Usage.SessionID != "ses-budget-missing-005" {
			t.Fatalf("missing tail scope/identity = %+v", res3.Usage)
		}
		if res3.Usage.ObservationID != "ses-budget-missing-005#steps:0#op:op-000205" {
			t.Fatalf("missing observation ID = %q", res3.Usage.ObservationID)
		}
	})

	t.Run("native-scope absent supplemental stays unknown", func(t *testing.T) {
		// Synthetic step_finish with only input/output (no cache/reasoning).
		// Models a native step that omits supplemental breakdowns.
		st := &streamState{}
		sess := "ses-budget-synth-006"
		lines := []string{
			`{"type":"step_start","sessionID":"` + sess + `","part":{"id":"prt_s1","sessionID":"` + sess + `","messageID":"msg_1","type":"step-start"}}`,
			`{"type":"text","sessionID":"` + sess + `","part":{"id":"prt_txt1","sessionID":"` + sess + `","messageID":"msg_1","type":"text","text":"hi"}}`,
			`{"type":"step_finish","sessionID":"` + sess + `","part":{"id":"prt_s1","sessionID":"` + sess + `","messageID":"msg_1","type":"step-finish","reason":"success","tokens":{"input":12,"output":6}}}`,
		}
		for _, l := range lines {
			if fatal := parseStreamLine([]byte(l), st); fatal != "" {
				t.Fatalf("synthetic line failed: %s: %s", l, fatal)
			}
		}
		var out Result
		fillUsage(&out, st, "op-synth-006", false)
		if got := intVal(t, out.Usage.InputTokens, "input"); got != 12 {
			t.Fatalf("synthetic input = %d", got)
		}
		if got := intVal(t, out.Usage.OutputTokens, "output"); got != 6 {
			t.Fatalf("synthetic output = %d", got)
		}
		if out.Usage.CachedTokens != nil {
			t.Fatalf("absent cached must stay unknown, got %d", *out.Usage.CachedTokens)
		}
		if out.Usage.ReasoningTokens != nil {
			t.Fatalf("absent reasoning must stay unknown, got %d", *out.Usage.ReasoningTokens)
		}
		// Input/output present with full coverage: not incomplete.
		if out.Usage.Incomplete {
			t.Fatalf("input/output-only step must not be incomplete: %+v", out.Usage)
		}
		if out.Usage.Scope != UsageScopePerStepSum || out.Usage.SessionID != sess {
			t.Fatalf("synthetic scope = %+v", out.Usage)
		}
	})

	t.Run("native-quota bounded and distinct", func(t *testing.T) {
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)

		// Quota signal.
		cfgQ := baseConfig(fake, map[string]string{"FAKE_MODE": "quota", "FAKE_SESSION": "ses-budget-quota-007"})
		reqQ := baseRequest(work, "alpha", "op-000206", "work", "", parent)
		resQ, _ := Run(context.Background(), process.New(), cfgQ, reqQ, caps, nil)
		if resQ.ErrorKind != KindQuota {
			t.Fatalf("quota must classify as quota, got %+v", resQ)
		}
		if !resQ.Quota.Known || resQ.Quota.Kind != QuotaKindQuota {
			t.Fatalf("quota observation = %+v", resQ.Quota)
		}
		if !strings.Contains(strings.ToLower(resQ.Quota.Detail), "quota exceeded") {
			t.Fatalf("quota detail = %q", resQ.Quota.Detail)
		}
		if len(resQ.Quota.Detail) > maxQuotaDetail {
			t.Fatalf("quota detail exceeds bound: %d", len(resQ.Quota.Detail))
		}
		if resQ.Quota.SessionID != "ses-budget-quota-007" {
			t.Fatalf("quota session = %q", resQ.Quota.SessionID)
		}
		if !strings.Contains(resQ.Quota.ResetHint, "resets at") {
			t.Fatalf("quota reset hint = %q, want resets at", resQ.Quota.ResetHint)
		}
		if len(resQ.Quota.ResetHint) > maxResetHint {
			t.Fatalf("reset hint exceeds bound")
		}
		if resQ.SessionID != "ses-budget-quota-007" {
			t.Fatalf("quota result session = %q", resQ.SessionID)
		}
		// Usage scope preserved even on quota terminal.
		if resQ.Usage.Scope != UsageScopePerStepSum || resQ.Usage.SessionID != "ses-budget-quota-007" {
			t.Fatalf("quota usage scope = %+v", resQ.Usage)
		}

		// Rate-limit signal stays distinct from generic provider.
		cfgR := baseConfig(fake, map[string]string{"FAKE_MODE": "rate_limit", "FAKE_SESSION": "ses-budget-ratelimit-008"})
		reqR := baseRequest(work, "alpha", "op-000207", "work", "", parent)
		resR, _ := Run(context.Background(), process.New(), cfgR, reqR, caps, nil)
		if resR.ErrorKind != KindQuota {
			t.Fatalf("rate-limit must classify as quota, got %+v", resR)
		}
		if !resR.Quota.Known || resR.Quota.Kind != QuotaKindRateLimit {
			t.Fatalf("rate-limit observation = %+v", resR.Quota)
		}
		if !strings.Contains(strings.ToLower(resR.Quota.Detail), "rate limit") {
			t.Fatalf("rate-limit detail = %q", resR.Quota.Detail)
		}

		// Generic provider failure keeps Quota unknown.
		cfgP := baseConfig(fake, map[string]string{"FAKE_MODE": "provider", "FAKE_SESSION": "ses-budget-provider-009"})
		reqP := baseRequest(work, "alpha", "op-000208", "work", "", parent)
		resP, _ := Run(context.Background(), process.New(), cfgP, reqP, caps, nil)
		if resP.ErrorKind != KindProvider {
			t.Fatalf("provider must stay provider, got %+v", resP)
		}
		if resP.Quota.Known {
			t.Fatalf("generic provider must not populate quota: %+v", resP.Quota)
		}

		// Arbitrary prose never drives quota.
		cfgProse := baseConfig(fake, map[string]string{
			"FAKE_MODE": "prose_nonzero", "FAKE_SESSION": "ses-budget-prose-010",
		})
		reqProse := baseRequest(work, "alpha", "op-000209", "work", "", parent)
		resProse, _ := Run(context.Background(), process.New(), cfgProse, reqProse, caps, nil)
		if resProse.ErrorKind == KindQuota || resProse.Quota.Known {
			t.Fatalf("stderr prose must not trigger quota: %+v %+v", resProse.ErrorKind, resProse.Quota)
		}
	})

	t.Run("native-protocol interrupted stays unattributed", func(t *testing.T) {
		// Synthetic partial sum interrupted mid-turn: the lower bound is
		// retained but marked unattributed so the ledger never treats it as
		// a clean delta.
		st := &streamState{}
		sess := "ses-budget-interrupted-011"
		line := `{"type":"step_finish","sessionID":"` + sess + `","part":{"id":"prt_s1","sessionID":"` + sess + `","messageID":"msg_1","type":"step-finish","reason":"success","tokens":{"input":9,"output":4,"reasoning":0,"cache":{"read":0,"write":0}}}}`
		if fatal := parseStreamLine([]byte(line), st); fatal != "" {
			t.Fatalf("synthetic finish: %s", fatal)
		}
		st.observeSession(sess)
		var out Result
		fillUsage(&out, st, "op-interrupted-011", true)
		if got := intVal(t, out.Usage.InputTokens, "input"); got != 9 {
			t.Fatalf("interrupted input = %d", got)
		}
		if !out.Usage.Incomplete || !out.Usage.Unattributed {
			t.Fatalf("interrupted must be incomplete+unattributed: %+v", out.Usage)
		}
		if out.Usage.Scope != UsageScopePerStepSum {
			t.Fatalf("interrupted scope = %q", out.Usage.Scope)
		}
		var clean Result
		fillUsage(&clean, st, "op-interrupted-011", false)
		if clean.Usage.Unattributed {
			t.Fatalf("clean must not be unattributed: %+v", clean.Usage)
		}
	})

	t.Run("native-protocol distinct IDs on session reuse", func(t *testing.T) {
		// Two operations in one session with equal event counts must have
		// distinct stable observation IDs bound to the operation identity.
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		sess := "ses-budget-reuse-012"
		listJSON, _ := json.Marshal([]map[string]string{{"id": sess, "directory": work}})
		caps := mustPreflight(t, process.New(), baseConfig(fake, nil), work, parent)
		cfg1 := baseConfig(fake, map[string]string{
			"FAKE_SESSION": sess,
			"FAKE_TEXT":    validEnvelope("alpha", "op-000212", "ready"),
		})
		req1 := baseRequest(work, "alpha", "op-000212", "work", "", parent)
		res1, _ := Run(context.Background(), process.New(), cfg1, req1, caps, nil)
		if res1.ErrorKind != KindOK {
			t.Fatalf("first reuse run = %+v", res1)
		}
		cfg2 := baseConfig(fake, map[string]string{
			"FAKE_SESSION":       sess,
			"FAKE_TEXT":          validEnvelope("alpha", "op-000213", "ready"),
			"FAKE_SESSIONS_JSON": string(listJSON),
		})
		req2 := baseRequest(work, "alpha", "op-000213", "work", sess, parent)
		res2, _ := Run(context.Background(), process.New(), cfg2, req2, caps, nil)
		if res2.ErrorKind != KindOK {
			t.Fatalf("second reuse run = %+v", res2)
		}
		if res1.Usage.CountedSteps != 1 || res2.Usage.CountedSteps != 1 {
			t.Fatalf("equal event counts expected: %+v %+v", res1.Usage, res2.Usage)
		}
		if res1.Usage.ObservationID == res2.Usage.ObservationID {
			t.Fatalf("consecutive observations in one session must have distinct IDs: %q", res1.Usage.ObservationID)
		}
		if res1.Usage.ObservationID != sess+"#steps:1#op:op-000212" {
			t.Fatalf("first reuse ID = %q", res1.Usage.ObservationID)
		}
		if res2.Usage.ObservationID != sess+"#steps:1#op:op-000213" {
			t.Fatalf("second reuse ID = %q", res2.Usage.ObservationID)
		}
		if res1.Usage.SessionID != sess || res2.Usage.SessionID != sess {
			t.Fatalf("reuse sessions = %q %q", res1.Usage.SessionID, res2.Usage.SessionID)
		}
	})

	t.Run("native-protocol contradictory repeats stay incomplete", func(t *testing.T) {
		// Same (session, part) with different token values is contradictory:
		// the first sum is kept as a lower bound but coverage stays incomplete.
		st := &streamState{}
		sess := "ses-budget-contra-013"
		first := `{"type":"step_finish","sessionID":"` + sess + `","part":{"id":"prt_s1","sessionID":"` + sess + `","messageID":"msg_1","type":"step-finish","reason":"success","tokens":{"input":10,"output":5,"reasoning":0,"cache":{"read":0,"write":0}}}}`
		second := `{"type":"step_finish","sessionID":"` + sess + `","part":{"id":"prt_s1","sessionID":"` + sess + `","messageID":"msg_1","type":"step-finish","reason":"success","tokens":{"input":99,"output":99,"reasoning":0,"cache":{"read":0,"write":0}}}}`
		if fatal := parseStreamLine([]byte(first), st); fatal != "" {
			t.Fatalf("first finish: %s", fatal)
		}
		if fatal := parseStreamLine([]byte(second), st); fatal != "" {
			t.Fatalf("contradictory repeat must not be fatal: %s", fatal)
		}
		if !st.contradictory {
			t.Fatalf("contradictory repeat must be detected: %+v", st)
		}
		var out Result
		fillUsage(&out, st, "op-contra-013", false)
		if !out.Usage.Incomplete {
			t.Fatalf("contradictory stream must be incomplete: %+v", out.Usage)
		}
		if out.Usage.InputTokens != nil || out.Usage.OutputTokens != nil {
			t.Fatalf("contradictory totals must be excluded: %+v", out.Usage)
		}
		if len(out.StepUsage) != 0 {
			t.Fatalf("contradictory stream must suppress per-part records: %+v", out.StepUsage)
		}
		if out.Usage.CountedSteps != 1 {
			t.Fatalf("contradictory counted = %d, want 1", out.Usage.CountedSteps)
		}
		// Identical repeats stay complete and count once.
		st2 := &streamState{}
		if fatal := parseStreamLine([]byte(first), st2); fatal != "" {
			t.Fatalf("identical first: %s", fatal)
		}
		if fatal := parseStreamLine([]byte(first), st2); fatal != "" {
			t.Fatalf("identical repeat must not be fatal: %s", fatal)
		}
		if st2.contradictory {
			t.Fatalf("identical repeat must not be contradictory")
		}
		var out2 Result
		fillUsage(&out2, st2, "op-contra-014", false)
		if out2.Usage.Incomplete {
			t.Fatalf("identical repeat must stay complete: %+v", out2.Usage)
		}
	})

	t.Run("native-protocol conflicting sessions and malformed tail", func(t *testing.T) {
		// Conflicting sessions through the full Run path must be incomplete
		// and must not report a scoped complete sum.
		work := t.TempDir()
		bin := t.TempDir()
		fake := writeFake(t, bin, "opencode")
		parent := testParentEnv(t, bin)
		cfg := baseConfig(fake, map[string]string{"FAKE_MODE": "conflicting", "FAKE_TEXT": validEnvelope("alpha", "op-000215", "ready")})
		caps := mustPreflight(t, process.New(), cfg, work, parent)
		req := baseRequest(work, "alpha", "op-000215", "work", "", parent)
		res, _ := Run(context.Background(), process.New(), cfg, req, caps, nil)
		if res.ErrorKind != KindProtocol || !strings.Contains(res.Detail, "conflicting") {
			t.Fatalf("conflicting must fail protocol: %+v", res)
		}
		if !res.Usage.Incomplete {
			t.Fatalf("conflicting must be incomplete: %+v", res.Usage)
		}
		if res.Usage.Scope != "" || res.Usage.ObservationID != "" {
			t.Fatalf("conflicting must not report scoped complete identity: %+v", res.Usage)
		}
		if len(res.StepUsage) != 0 {
			t.Fatalf("conflicting stream exposed per-part usage: %+v", res.StepUsage)
		}
		// Malformed tail after valid usage: the valid lower bound is kept
		// but coverage is incomplete.
		st := &streamState{}
		sess := "ses-budget-tail-016"
		valid := `{"type":"step_finish","sessionID":"` + sess + `","part":{"id":"prt_s1","sessionID":"` + sess + `","messageID":"msg_1","type":"step-finish","reason":"success","tokens":{"input":10,"output":5,"reasoning":0,"cache":{"read":0,"write":0}}}}`
		if fatal := parseStreamLine([]byte(valid), st); fatal != "" {
			t.Fatalf("valid finish: %s", fatal)
		}
		malformed := `{"type": "text",`
		fatal := parseStreamLine([]byte(malformed), st)
		if fatal == "" {
			t.Fatalf("malformed tail must be fatal")
		}
		st.incomplete = true
		var out Result
		fillUsage(&out, st, "op-tail-016", false)
		if !out.Usage.Incomplete {
			t.Fatalf("malformed tail must be incomplete: %+v", out.Usage)
		}
		if got := intVal(t, out.Usage.InputTokens, "input"); got != 10 {
			t.Fatalf("malformed tail lower bound input = %d", got)
		}
	})

	t.Run("native-quota explicit survives generic and incidental unknown", func(t *testing.T) {
		// Generic terminal plus explicit quota: the quota signal survives.
		st := &streamState{}
		sess := "ses-budget-mixed-017"
		generic := `{"type":"error","sessionID":"` + sess + `","error":{"message":"something went wrong: transient failure","type":"internal"}}`
		quota := `{"type":"error","sessionID":"` + sess + `","error":{"message":"quota exceeded: usage limit reached, resets at 12:00","type":"quota_exceeded"}}`
		if fatal := parseStreamLine([]byte(generic), st); fatal != "" {
			t.Fatalf("generic error: %s", fatal)
		}
		if fatal := parseStreamLine([]byte(quota), st); fatal != "" {
			t.Fatalf("quota error: %s", fatal)
		}
		var out Result
		fillUsage(&out, st, "op-mixed-017", false)
		fillQuota(&out, st)
		if !out.Quota.Known || out.Quota.Kind != QuotaKindQuota {
			t.Fatalf("explicit quota must survive generic: %+v", out.Quota)
		}
		// Incidental quota-like text never counts as a structured signal.
		if got := quotaKind("authentication quota 401: wrapper chatter", "unauthorized"); got != "" {
			t.Fatalf("incidental quota text must leave quota unknown, got %q", got)
		}
		if got := quotaKind("error 4290 detected in logs", "internal"); got != "" {
			t.Fatalf("embedded 4290 must not trigger rate-limit, got %q", got)
		}
		if got := quotaKind("quota", "internal"); got != "" {
			t.Fatalf("bare quota must not trigger, got %q", got)
		}
		if got := quotaKind("budget exhausted", "internal"); got == "" {
			// Explicit multi-word budget signal stays quota.
			t.Fatalf("budget exhausted should remain quota")
		}
		if got := quotaKind("rate limit exceeded: too many requests", "rate_limit_exceeded"); got != QuotaKindRateLimit {
			t.Fatalf("explicit rate-limit must stay rate-limit, got %q", got)
		}
	})
}
