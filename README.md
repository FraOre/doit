# doit

> Plan deeply. Execute autonomously.

doit is a local-first, deterministic CLI orchestrator for autonomous,
plan-driven software development across AI coding agents.

Its primary goal is unattended execution of an approved development plan.
The design retains usage and timing evidence so operators can measure
whether using multiple models reduces inference costs.

## Project Status

Early development. The project is currently defining its initial
architecture and MVP implementation.

## Motivation

AI coding agents are powerful, but coordinating multiple agents
manually requires continuous human intervention.

A developer may use an advanced model for architectural planning
and code review, while delegating implementation to a faster or
less expensive model.

This often involves repeatedly transferring instructions,
implementation reports, test results, and review feedback between
independent agent sessions.

doit automates this coordination without introducing another AI
model as an orchestrator.

## How It Works

1. Define and approve a detailed software development plan.
2. Configure the available coding agents.
3. Start doit from the target repository.
4. Let doit coordinate implementation, verification, and review.
5. Inspect progress, results, and blocking conditions.

The orchestrator uses deterministic workflow transitions.

AI agents make technical decisions and develop software.
doit manages their execution lifecycle.

## Design Principles

- Deterministic orchestration.
- Local-first execution.
- Persistent native agent sessions.
- Configurable agents and models.
- Sequential execution by default, with approved bounded concurrency.
- Bounded development and review cycles.
- Automated verification.
- Cost-aware execution.
- Recoverable workflow state.
- Human control over significant decisions.

## Initial Agent Integrations

- Codex CLI handles technical leadership, review and bounded takeover.
- OpenCode CLI handles initial implementation, testing and ordinary corrections.

Specific AI models are configurable and are not hardcoded into
the orchestrator.

doit uses existing agent authentication and does not require
direct integration with AI provider APIs.

## Available CLI

The CLI is implemented with stable help, version and validate output:

    doit help
    doit version
    doit [--state-dir DIR] validate --plan FILE [--repo DIR] [--config FILE] [--base REV] [--json]

Credential-free CI runs formatting, vet, tests and build on Linux and
macOS.

## Planned CLI

The following commands describe the intended user interface.
They are not implemented yet (except `help`, `version` and `validate` above).

    doit init
    doit start
    doit status
    doit logs
    doit pause
    doit resume
    doit stop
    doit report

## Planned Workflow

1. The economical developer model implements the next eligible task.
2. The controller runs mandatory gates after the agent exits and sends a
   passing candidate for technical lead review.
3. If mandatory defects remain, the developer gets up to two ordinary
   correction cycles by default. The lead then takes over for up to two
   correction cycles by default, within the remaining budgets.
4. The controller accepts the exact candidate after mandatory gates and
   independent review. If the task runs out of budget, doit preserves the
   work and blocks the task. Independent tasks may continue when safe.

Developer turns start fresh by default. Review keeps a task-local session
and supplies a self-contained handoff for corrections. After lead
implementation, acceptance uses an independent review session.

## Technology

- Go.
- Native CLI integrations.
- Local filesystem persistence.
- Git-based workspace isolation.
- Minimal external dependencies.

Initial platform targets are macOS and Linux.

Container runs need an init process (for example `docker run --init`)
so orphaned test helpers are reaped. Without one, process-group tests
can fail while the runner's cleanup guarantees still hold.

## Documentation

- [Functional Requirements](docs/REQUIREMENTS.md)
- [Architecture](docs/ARCHITECTURE.md)
- [Development Roadmap](docs/ROADMAP.md)
- [Architecture Decision Records](docs/adr/)
- [Engineering Guidelines](AGENTS.md)

## License

MIT. See [LICENSE](LICENSE).
