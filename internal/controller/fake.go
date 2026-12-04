package controller

import (
	"slices"

	"github.com/FraOre/doit/internal/validate"
)

// DeveloperRequest is the approved context consumed by a simulated turn.
type DeveloperRequest struct {
	WorkDir     string
	Task        validate.Task
	Handoff     *Handoff
	GateFailure string
	ResumeID    string
}

type DeveloperAction func(DeveloperRequest) error

func copyTask(task validate.Task) validate.Task {
	task.DependsOn = slices.Clone(task.DependsOn)
	task.AcceptanceCriteria = slices.Clone(task.AcceptanceCriteria)
	task.Constraints = slices.Clone(task.Constraints)
	task.Verification = slices.Clone(task.Verification)
	for i := range task.Verification {
		task.Verification[i].Argv = slices.Clone(task.Verification[i].Argv)
	}
	return task
}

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

// FakeDeveloper queues scripted developer and lead turns in order.
type FakeDeveloper struct {
	Steps []DeveloperStep
	next  int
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
