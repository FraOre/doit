# Development Roadmap

## Overview

doit will be developed incrementally.

Each milestone must produce a working, tested, and documented
capability.

The project should avoid building speculative infrastructure
before validating the core workflow.

## Milestone 0 — Project Foundation

### Objectives

Establish the project requirements and architectural direction.

### Deliverables

- Public repository.
- README.
- Engineering guidelines.
- Functional requirements.
- Architecture document.
- Architecture Decision Records.
- Development roadmap.
- Go module initialization.
- Basic CLI entry point.
- Automated CI.

### Exit Criteria

- Initial architecture reviewed.
- MVP scope approved.
- Repository builds successfully.
- Automated checks pass.

## Milestone 1 — Native Agent Adapters

### Objectives

Establish reliable subprocess communication with existing
coding agents.

### Deliverables

- Shared process execution utilities.
- Codex adapter.
- OpenCode adapter.
- Structured JSONL parsing.
- Native session identifier extraction.
- Session continuation.
- Configurable model selection.
- Environment isolation.
- Usage extraction.
- Error classification.
- Fake-agent test fixtures.

### Exit Criteria

- Both agents can execute non-interactively.
- Both agents can resume existing sessions.
- Native structured results can be parsed.
- Agent errors are handled explicitly.
- Tests require no paid inference.
- Managed subprocesses terminate correctly.

## Milestone 2 — Minimal Autonomous Review Loop

### Objectives

Validate the smallest useful autonomous development workflow.

### Deliverables

- Single-task execution.
- Developer implementation.
- Deterministic verification.
- Technical lead review.
- Structured review schema.
- Correction cycles.
- Execution limits.
- Basic task outcome reporting.

### Exit Criteria

A simulated workflow can execute:

    implement -> verify -> review -> correct -> approve

The workflow must terminate when approved, blocked, or when
configured execution limits are reached.

Only one agent may execute at a time.

## Milestone 3 — Plan-Driven Execution

### Objectives

Extend the single-task workflow to approved multi-task plans.

### Deliverables

- Versioned plan format.
- Plan validation.
- Task dependency validation.
- Deterministic task scheduling.
- Task status tracking.
- Safe handling of blocked dependencies.
- Workspace management.
- Approved task checkpoints.

### Exit Criteria

A multi-task plan can be executed in dependency order.

A blocked task prevents its dependent tasks from starting.

Independent tasks continue when workspace safety permits.

## Milestone 4 — Persistence and Recovery

### Objectives

Make workflows recoverable and safe to interrupt.

### Deliverables

- Atomic state persistence.
- Workflow locking.
- Native session persistence.
- Controlled pause.
- Resume.
- Stop.
- Interrupted operation reconciliation.
- Recovery tests.

### Exit Criteria

An interrupted workflow can resume without repeating approved
tasks or losing track of incomplete changes.

Uncertain recovery conditions are reported instead of ignored.

## Milestone 5 — Usage and Reporting

### Objectives

Improve operational visibility and control expensive agent usage.

### Deliverables

- Per-invocation usage accounting.
- Cumulative counter handling.
- Provider quota observations.
- Budget policies.
- Rate-limit handling.
- Workflow status.
- Structured logs.
- Deterministic execution reports.

### Exit Criteria

The user can inspect progress and available usage information
without additional AI inference.

Rate limits preserve recoverable workflow state.

## Milestone 6 — MVP Validation

### Objectives

Validate doit against realistic development tasks.

### Deliverables

- End-to-end simulated workflow tests.
- Opt-in real-agent integration tests.
- Example development plan.
- Installation documentation.
- Configuration documentation.
- User documentation.
- Benchmark methodology.

### Exit Criteria

A real multi-task development plan can be started and executed
with limited human intervention.

Correction loops remain bounded.

Approved changes are preserved.

Blocked work is reported clearly.

Actual productivity and token consumption are measured.

## Milestone 7 — Dogfooding

### Objectives

Use doit to develop subsequent improvements to doit itself.

### Preconditions

- Core workflow is stable.
- Recovery behavior is validated.
- Workspace safety is validated.
- Execution budgets are enforced.
- Automated tests are reliable.

### Candidate Work

- Improved reporting.
- Better CLI ergonomics.
- Additional verification capabilities.
- Performance improvements.
- Additional agent adapters.

## Version 0.1.0

The first MVP release targets milestones 0 through 6.

Milestone 7 is a validation and development strategy rather
than a requirement for the first release.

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
