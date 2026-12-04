package controller

// DeveloperAction Fake developer and reviewer harnesses drive the single-task loop without
// paid inference. Each step scripts one invocation's worktree effects,
// structured output, session identity and usage observations. Raw fields
// override structured rendering to exercise malformed and stale cases.
type DeveloperAction func(workDir string) error

type DeveloperStep struct {
	Session      string
	Action       DeveloperAction
	Outcome      string // "ready" or "blocked"; defaults to "ready"
	Summary      string
	BlockReason  string
	InputTokens  *int64
	OutputTokens *int64
	CachedTokens *int64
	RawEnvelope  string
	// Fault injection for process lifecycle tests.
	SimulateTimeout   bool
	SimulateUncertain bool
	SimulateLaunchErr bool
}

type ReviewerDiagnostic func(reviewDir string) error

type ReviewStep struct {
	Session      string
	Verdict      string // "approved", "changes_requested", "blocked"; empty with RawVerdict for malformed
	Summary      string
	BlockReason  string
	Findings     []Finding
	Decisions    []string
	Handoff      Handoff
	Candidate    string // overrides the active candidate to simulate stale binding
	RawVerdict   string
	InputTokens  *int64
	OutputTokens *int64
	CachedTokens *int64
	Diagnostic   ReviewerDiagnostic
	// Fault injection.
	SimulateTimeout   bool
	SimulateUncertain bool
	SimulateLaunchErr bool
}

// FakeDeveloper queues scripted developer (and lead) turns in order. The
// controller records the correction context it delivers to each fresh
// invocation so tests can prove complete handoff delivery.
type FakeDeveloper struct {
	Steps []DeveloperStep
	next  int
	// ReceivedHandoffs records the handoff delivered to each executed turn
	// in order. A nil entry means no handoff (initial implementation).
	ReceivedHandoffs []Handoff
	// ReceivedHasHandoff marks which turns received a handoff.
	ReceivedHasHandoff []bool
	// ReceivedGateFailures records the gate failure diagnostics delivered
	// to each turn.
	ReceivedGateFailures []string
}

// FakeReviewer queues scripted review turns in order.
type FakeReviewer struct {
	Steps []ReviewStep
	next  int
}

func int64Ptr(v int64) *int64 {
	n := v
	return &n
}

// Int64Ptr is exported for tests building token observations.
func Int64Ptr(v int64) *int64 { return int64Ptr(v) }
