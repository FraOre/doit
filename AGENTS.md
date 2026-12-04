# doit — Engineering Guidelines

## Project Mission

doit is a local-first, deterministic CLI orchestrator for autonomous,
plan-driven software development across AI coding agents.

Its primary goal is unattended execution of an approved development plan
through deterministic orchestration. Reduced inference costs are a
hypothesis to measure.

## Engineering Principles

- Keep the architecture simple, explicit, and maintainable.
- Prefer the Go standard library whenever practical.
- Avoid premature abstractions and speculative functionality.
- Introduce external dependencies only when justified.
- Favor deterministic behavior over AI-driven orchestration.
- Implement features incrementally.
- Follow idiomatic Go conventions.
- All source code, documentation, comments, and commit messages
  must be written in English.

## Agent Responsibilities

The orchestrator must remain deterministic.

AI agents are responsible for software development, technical
decisions, and code review, not workflow orchestration.

The initial supported agents are:

- Codex handles technical leadership, review and bounded takeover.
- OpenCode handles initial implementation, testing and ordinary corrections.

Agent integrations must not depend on specific model names.
Models and reasoning levels must be configurable.

Inside a doit run, developer calls start fresh by default and technical
lead reviews reuse a task-local session. Keep session policy configurable.

Developer execution is sequential by default. Approved concurrent runs
may overlap independent developer work with one technical lead turn.
Review and lead implementation share the same execution slot.

## Development Rules

- Read the relevant project documentation before making changes.
- Respect existing architectural decisions.
- Implement only the approved task scope.
- Do not introduce unrelated refactoring.
- Do not silently change public interfaces or requirements.
- Do not add unnecessary dependencies.
- Prefer small, focused, independently testable changes.
- Record significant architectural decisions as ADRs.
- Update documentation when behavior changes.
- Never commit credentials, private agent sessions, personal
  configuration, or sensitive runtime data.

## Testing

Every behavioral change must include appropriate automated tests.

Tests must be deterministic and must not require paid AI inference.

Agent integrations should be tested using fake executables,
recorded fixtures, and controlled subprocesses.

Real-agent integration tests must be explicitly enabled.

Before considering an implementation complete, run:

    go fmt ./...
    go vet ./...
    go test ./...
    go build ./...

Critical workflow transitions, error handling, process lifecycle,
session persistence, and recovery behavior must be tested.

## Review and Convergence

The objective of a review is to validate the approved requirements,
not to achieve theoretical perfection.

Review findings must distinguish between:

- Blocking defects.
- Non-blocking improvements.
- Optional suggestions.

Only blocking defects should require another correction cycle.

Avoid repeatedly revisiting previously accepted decisions unless
new evidence demonstrates a concrete problem.

Review and correction cycles must be bounded.
The developer and technical lead each default to two correction cycles.
The lead takes over remaining mandatory corrections when the ordinary
budget is exhausted. Final acceptance requires independent review and
mandatory quality gates. See [ADR 0002](docs/adr/0002-bounded-review-cycles.md).

Inside a doit run, developers run the minimum targeted tests and
independent reviewers may run targeted diagnostics. The controller runs
all mandatory gates after agent exit and confirmed cleanup. MVP-07
drains paid agent work before running these gates. A reviewer requesting
changes supplies a self-contained correction handoff.

When a task cannot be completed within its configured limits,
preserve its state, report the blocker, and allow independent
tasks to proceed when safe.

Advanced convergence detection is outside the initial MVP scope.

## Git Workflow

- Use focused feature branches.
- Follow Conventional Commits.
- Keep commits small, coherent, and descriptive.
- Never modify unrelated user changes.
- Never force-push, merge, or push without authorization.
- Preserve a clean and auditable development history.

## Decision Making

When multiple valid solutions exist, prefer the simplest solution
that satisfies the approved requirements.

Do not increase architectural complexity without a demonstrated need.

Escalate decisions that materially change project scope,
security guarantees, or approved architecture.

## Definition of Done

A task is complete when:

- Its acceptance criteria are satisfied.
- Relevant automated tests pass.
- Formatting, static checks, and compilation succeed.
- No known blocking defects remain.
- Relevant documentation is updated.
- The implementation remains within the approved scope.

Non-blocking improvements must not prevent task completion.
