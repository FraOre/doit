# Development Roadmap

## Overview

doit will be developed incrementally.

Each milestone must produce a working, tested, and documented
capability.

The project should avoid building speculative infrastructure
before validating the core workflow.

## Milestone 1 — Prove a one-task autonomous loop

Establish the Go module, basic CLI and CI. Then implement approved plan
input, private worktrees, durable intent and bounded execution. The exit
gate exercises fake developer and lead turns, verification, structured
review, bounded correction, lead takeover and independent exact-candidate
approval. It proves fresh-session corrections from self-contained handoffs
and controller-owned gates between agent calls. A blocked task preserves
its work.

Tasks MVP-01 through MVP-06.

## Milestone 2 — Schedule bounded concurrent simulated runs

Extend the workflow to dependency-ordered plans using deterministic fake
multi-task tests before enabling native concurrency. Default
`limits.concurrent_developers` to 1 (fully sequential). Higher values permit
bounded independent developer work; a single lead slot is shared by review
and lead implementation, and may overlap a review with an independent
developer. Serialize Git/CAS integration and mandatory verification in one
lane held through corrections, and serialize orchestrator-owned worktree and
workspace Git mutations. Seal against remembered approved parents,
integrate cleanly into the newest approved tip with a new anchor, and verify
and review that exact candidate. Preserve conflict work while blocking its
task and dependents; root integrity or cleanup faults hold the run. The
controller persists multiple sequence-addressed operations and reconciles
confirmed results after interruption. Native adapters follow this milestone.

Task MVP-07.

## Milestone 3 — Connect and validate the native CLIs

Implement Codex and OpenCode adapters against the documented baseline,
using capability checks and strict native protocol validation. Exercise
fresh and resumed sessions with deterministic fakes. As soon as both
adapters and the single-task loop are available, use the same path for a
supervised, separately authorized smoke on a disposable repository with
a fixed invocation budget.

Tasks MVP-10 through MVP-12.

The third authorized MVP-12 smoke completed on 5 December 2026 using
OpenCode 2.4.4 and Codex 0.172.0. The controller published an independently
approved private checkpoint after bounded Codex takeover. A real
review-driven correction and review-session reuse still need validation.
See the [smoke report](MVP-12_SMOKE_REPORT.md).

## Milestone 4 — Recover and control unattended runs

Expose resume, pause, and stop with conservative operator reconciliation and
generation-bound requests. Verify that pauses preserve active execution
budgets and uncertain cleanup stops further launches. Enable the public
unattended native path after the workspace and recovery safety tests pass.

The owner pragmatically accepted [MVP-08](MVP-08_HANDOFF.md#owner-acceptance).
Independent re-review, full race testing, and Linux verification remain
outstanding. [MVP-09](MVP-09_HANDOFF.md) delivers public native execution and
foreground run controls.

## Milestone 5 — Account for usage, report outcomes and validate release

Enforce role budgets, expose usage coverage and report active and elapsed
time without inference. Run deterministic failure scenarios and build on
macOS and Linux. Reuse early native smoke evidence and validate remaining
integration gaps only with owner authorization.

Tasks MVP-13 through MVP-15.

## Version 0.1.0 and dogfooding

The first MVP release targets all five milestones. The
[implementation plan](IMPLEMENTATION_PLAN.md) defines task dependencies,
tests and exit gates.

Use doit to develop subsequent improvements to doit once the core
workflow is stable, recovery and workspace safety are validated,
execution budgets are enforced and automated tests are reliable.
Dogfooding is a validation and development strategy rather than a separate
release milestone.

## Post-MVP Backlog

Potential future features:

- Interactive terminal dashboard.
- Advanced convergence detection.
- Repeated finding detection.
- Adaptive reasoning escalation.
- Parallel agent execution.
- More sophisticated Git integration.
- Capability-based adapter compatibility. Determine support through
  inference-free capability checks and required runtime protocol evidence.
  Reduce dependence on release-specific exceptions and keep observed
  versions for diagnostics and compatibility fixtures.
- A Claude Code adapter using the same supervised adapter contract.
  Verify capability detection, session identity, structured results,
  usage reporting when available, and process cleanup before enabling
  paid execution.
- Advanced quota scheduling.
- Cross-project workflow management.
- Foreground control diagnostics. Distinguish the controller for a specific
  run when a different run holds the state-root lock. Surface unknown native
  version warnings from preflight evidence in public start and resume.
- Strengthen the existing gate-deadline and quota-pause tests with
  synchronization barriers and explicit remaining-budget assertions.

Post-MVP features must be prioritized using real usage evidence.

## Development Policy

Deliver usable software quickly in focused, end-to-end milestones. Advance
when the core workflow works and essential acceptance criteria pass. Block
only for concrete defects in core functionality, data integrity, essential
safety, or resource controls. Put minor issues, limited-impact edge cases,
speculative concerns, optional improvements, refactoring, and optimizations
in the backlog and prioritize them using real dogfooding evidence.

Use deterministic targeted regressions and reuse applicable results. Save
complete, race, and cross-platform suites for meaningful integration and
release gates. Keep review cycles bounded, avoid unnecessary premium-model
inference, and record outstanding checks alongside owner acceptance. Preserve
the approved safety and integrity guarantees and document behavior changes.

The roadmap describes priorities, not delivery dates.
