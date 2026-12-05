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

The CLI is implemented with stable help, version, validate, start, status,
pause, stop and resume output:

    doit help
    doit version
    doit [--state-dir DIR] validate --plan FILE [--repo DIR] [--config FILE] [--base REV] [--json]
    doit [--state-dir DIR] start --plan FILE --approve DIGEST [--repo DIR] [--config FILE] [--base REV]
    doit [--state-dir DIR] status RUN_ID [--json]
    doit [--state-dir DIR] pause RUN_ID
    doit [--state-dir DIR] stop RUN_ID
    doit [--state-dir DIR] resume RUN_ID [--recover retry|block]

Start revalidates the digest, enforces writer exclusivity and the root
launch fence, durably creates the run, prints its ID before execution, and
runs the deterministic scheduler with the native OpenCode and Codex
adapters. Status reads a consistent snapshot without taking the writer lock
and reports running as interrupted when its writer is gone. Pause and stop
are atomic one-shot requests bound to the active controller generation;
duplicates have no effect, stale requests are ignored, and stop wins over
pause. Ctrl-C and SIGTERM cancel through the managed runner and end in a
recoverable pause when cleanup is confirmed, or a fenced hold when it is
uncertain.

Resume reloads the approved plan, config and executable identities from the
checkpoint. A hold fences subprocess launches across the state root.
`--recover retry` and `--recover block` attest that the operator has resolved
child processes and external effects. Recovery keeps the fence through
intermediate writes and applies the recorded action. Git and workspace
integrity faults require repair before work can continue. This includes a
committed publication whose acknowledgement disagrees with the approved ref,
and an interrupted verification checkout with a dangling Git registration.

Implementation retry rechecks the preserved checkout and spends a new attempt
within the remaining limits. Verification and review retry run the ordered
gate suite on a fresh checkout of the exact anchored candidate. Block
preserves the affected task's work and lets independent tasks proceed from
the approved tip. A queued stop wins once recovery can settle it safely.
A durably accepted approval can proceed directly to guarded publication
using its anchored candidate and existing gate and review evidence.

MVP-09 provides public foreground native execution with run controls.
Set `limits.concurrent_developers` above 1 to let eligible independent
native developer tasks run in separate worktrees. Mandatory gates still
wait for active agent processes to settle before they start.
When continuation requires an unavailable execution backend, the command
saves a paused run and reports the hold.

Exit codes are 0 for completion, 3 for completion with blocked tasks, 4 for
a recovery or pause hold, 5 for stopped, 6 for a live writer or inapplicable
control/resume request, 2 for invalid arguments or approval drift, and 1
for storage, integrity or internal failures. A detected Git or workspace
integrity failure returns 1 with the durable paused disposition and repair
guidance. Recovery tracks measured active time and conservative uncertainty
debits separately and enforces both.

Credential-free CI runs formatting, vet, tests and build on Linux and
macOS.

## Planned CLI

The following commands describe the intended user interface.
They are not implemented yet (except `help`, `version`, `validate`,
`start`, `status`, `pause`, `stop` and `resume` above).

    doit init
    doit logs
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
