# ADR 0002: Bounded Review and Correction Cycles

## Status

Accepted as the initial architectural direction.

## Context

Independent AI coding agents may repeatedly request or implement
similar changes without reaching a useful completion state.

Unbounded review cycles increase execution time, token usage,
and architectural complexity.

The initial objective is a useful, reliable MVP rather than
an advanced semantic convergence detection system.

## Decision

Use explicit, configurable execution limits.

The MVP must support:

- Maximum implementation attempts per task.
- Maximum review cycles per task.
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

Verification failures may trigger implementation corrections
without requiring technical lead involvement.

All retry paths must be bounded.

When configured limits are reached, preserve the current work
and mark the task as blocked.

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

Future convergence strategies can be introduced after observing
actual workflow behavior.

The initial implementation prioritizes useful progress over
theoretical perfection.
