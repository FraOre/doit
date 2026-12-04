# ADR 0002: Bounded Review and Correction Cycles

## Status

Accepted. The owner approved the bounded technical lead takeover for MVP-06
after MVP-05 acceptance.

## Context

Independent AI coding agents may repeatedly request or implement
similar changes without reaching a useful completion state.

Unbounded review cycles increase execution time, token usage,
and architectural complexity.

The initial objective is a useful, reliable MVP rather than
an advanced semantic convergence detection system.

## Decision

The primary objective is unattended execution of an approved plan. The
controller uses explicit, configurable execution limits and follows a fixed
handoff policy.

- The economical developer model implements first. The technical lead
  reviews each candidate that passes mandatory gates.
- Default to a fresh native session for each developer invocation and
  reuse the technical lead's task-local review session across cycles.
  Keep policies operator-configurable and preserve session identity checks
  on resume. Defer automatic session rotation and context management.
- Every `changes_requested` verdict includes a concise handoff sufficient
  for a fresh developer session. It names concrete defects, affected
  files, recommended fixes, preservation constraints, acceptance criteria
  and targeted regression tests.
- The developer gets at most two ordinary correction cycles by default,
  configurable through the existing development attempt limit. The initial
  implementation consumes an attempt and does not consume a correction cycle.
- When mandatory defects remain after ordinary corrections are exhausted,
  the technical lead takes over implementation if the remaining limits
  permit it. The technical lead has a separate configurable correction limit
  with a default of two cycles.
- The orchestrator runs all mandatory gates on each new candidate without
  an active agent invocation. Developers run minimal targeted tests and
  independent reviewers may run targeted diagnostics when needed. Accept
  only after mandatory gates and independent review of the exact candidate.
  After takeover, use a read-only review session independent of the
  implementation session. The operator configures model identities.

The MVP must support:

- Maximum implementation attempts per task.
- Maximum review cycles per task and paid invocations per role.
- Maximum active task execution duration.
- Maximum active workflow execution duration.
- Individual subprocess deadlines.
- Available usage budget where measurable.

Exclude intentional pauses, including quota pauses, from active budgets.
A pending pause leaves the deadline of an in-flight subprocess in force.

Review findings must distinguish blocking defects from
non-blocking improvements.

Only blocking defects may trigger another review correction
cycle.

Verification failures consume the applicable implementation correction
budget and do not buy a review turn. Preserve durable intent, paid
reservations, deadlines, accounting and recovery rules across takeover.

All retry paths must be bounded.

When no valid path remains within the configured limits, preserve the
current work and mark the task as blocked.

Continue independent tasks only when workspace safety permits.

Do not automatically approve incomplete work to satisfy
execution limits.

## Alternatives Considered

### Unbounded Agent Collaboration

Rejected because it may produce indefinite development and
review cycles.

### Advanced Convergence Engine

Potentially useful but deferred.

Semantic progress detection, repeated finding detection,
oscillation detection, and adaptive model escalation would
increase the complexity of the initial implementation.

## Consequences

The MVP has predictable stopping conditions.

Some tasks may require human intervention.

The orchestrator may stop before finding a valid solution.

Incomplete work remains available for inspection and recovery.

Preserve observed usage and timing to compare developer-only,
technical-lead-only and hybrid execution. Reduced inference cost is a
hypothesis for later measurement.

The initial implementation prioritizes useful progress over
theoretical perfection.
