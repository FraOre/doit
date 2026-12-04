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

## Milestone 2 — Connect and validate the native CLIs

Implement Codex and OpenCode adapters against the documented baseline,
using capability checks and strict native protocol validation. Exercise
fresh and resumed sessions with deterministic fakes. As soon as both
adapters and the single-task loop are available, use the same path for a
supervised, separately authorized smoke on a disposable repository with
a fixed invocation budget.

Tasks MVP-10 through MVP-12.

## Milestone 3 — Schedule multiple tasks and recover interrupted work

Extend the workflow to dependency-ordered plans. Preserve approved
checkpoints and blocked work while independent tasks continue when safe.
Add pause, resume, stop and conservative reconciliation. Verify that
pauses preserve active execution budgets and uncertain process cleanup
stops further agents. Enable the public unattended native path after the
workspace and recovery safety tests pass.

Tasks MVP-07 through MVP-09.

## Milestone 4 — Account for usage, report outcomes and validate release

Enforce role budgets, expose usage coverage and report active and elapsed
time without inference. Run deterministic failure scenarios and build on
macOS and Linux. Reuse early native smoke evidence and validate remaining
integration gaps only with owner authorization.

Tasks MVP-13 through MVP-15.

## Version 0.1.0 and dogfooding

The first MVP release targets all four milestones. The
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
- Additional coding agents.
- Advanced quota scheduling.
- Cross-project workflow management.

Post-MVP features must be prioritized using real usage evidence.

## Development Policy

- Implement one focused milestone at a time.
- Avoid unrelated refactoring.
- Keep tests deterministic.
- Review significant architectural changes.
- Maintain documentation alongside implementation.
- Prefer simple solutions that satisfy approved requirements.

The roadmap describes priorities, not delivery dates.
