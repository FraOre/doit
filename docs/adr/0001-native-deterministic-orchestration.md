# ADR 0001: Native Deterministic Orchestration

## Status

Accepted as the initial architectural direction.

## Context

The project aims to execute an approved development plan unattended
through deterministic orchestration. Reduced inference cost from using
multiple models is a hypothesis to measure.

An expensive model can perform technical planning and review,
while a less expensive model performs implementation and
ordinary debugging.

[ADR 0002](0002-bounded-review-cycles.md) defines when the lead takes over
implementation and how independent acceptance works.

The supervising model must not remain active while the
implementation model is working.

Several external orchestration approaches were considered,
including agent frameworks, workflow engines, and ACP-based
integration.

Native CLI experiments demonstrated that the required session
continuation and structured output mechanisms are available
without an additional agent framework.

## Decision

Implement doit as a standalone CLI application in Go.

Use deterministic workflow orchestration.

Integrate existing coding agents through native CLI subprocesses.

The initial integrations are Codex and OpenCode.

Persist native agent session identifiers for each invocation. Apply the
explicit session defaults and configurable reuse rules in
[ADR 0002](0002-bounded-review-cycles.md).

Do not introduce a third AI model for orchestration.

Use local filesystem persistence for the initial implementation.

Prefer the Go standard library and introduce dependencies only
when justified by concrete requirements.

## Experimental Evidence

The following capabilities were observed in manual experiments
on macOS ARM64.

### Codex CLI

Observed CLI version: 0.172.0.

Verified capabilities:

- Non-interactive execution.
- JSONL event output.
- Native thread identifier extraction.
- Native session continuation.
- Context preservation across separate CLI invocations.
- Structured output using JSON Schema during session continuation.
- Read-only sandbox enforcement during session continuation.
- Usage limit error reporting.

The following invocation patterns were tested:

    codex --no-daemon exec
    codex --no-daemon exec resume SESSION_ID

The following options were used successfully:

    --json
    --model
    --output-schema
    --skip-git-repo-check

The following configuration overrides were accepted:

    model_reasoning_effort
    sandbox_mode
    approval_policy

A read-only sandbox experiment attempted to create a file in
a temporary workspace. The shell command failed with
Operation not permitted, and subsequent filesystem inspection
confirmed that the file had not been created.

The model and reasoning configuration was accepted, although
the simple test prompts did not independently verify effective
reasoning behavior.

### OpenCode CLI

Observed CLI version: 2.4.3.

Verified capabilities:

- Non-interactive execution.
- JSONL output.
- Explicit model selection.
- Native session identifier extraction.
- Native session continuation.
- Context preservation across separate CLI invocations.
- Private server execution using standalone mode.
- Reported cached token usage.

The following invocation pattern was tested:

    opencode run --standalone --format json

Session continuation was tested using:

    --session SESSION_ID

The OpenCode Go model Muse Spark 1.3 Contributor was used
successfully during the experiments.

The orchestrator must not hardcode this model.

The tested local environment used a user-defined shell wrapper
for OpenCode.

Consequently, agent configuration must support explicit command
arguments and per-agent environment overrides.

Wrapper output may contain non-JSON diagnostic lines.

### Process Lifecycle

The tested CLI commands returned after completing their work.

A subsequent process inspection did not identify remaining
processes attributable to the recent test invocations.

This observation does not constitute a complete automated
verification of subprocess lifecycle management.

Process cleanup and cancellation must be tested separately.

### Usage Accounting

Codex session logs demonstrated distinct usage counters:

    usage
    turn_token_usage
    thread_token_usage

The first represents an individual model request.

The second represents cumulative usage within the current turn.

The third represents cumulative usage within the conversation.

The tested CLI completion events reported cumulative session
usage.

The implementation must avoid counting cumulative values as
independent invocation costs.

Local session logs also contained provider-reported quota
percentages and reset timestamps.

These observations are not a guarantee of real-time quota
availability or stable future log formats.

## Alternatives Considered

### External Agent Orchestration Framework

Advantages:

- Existing workflow infrastructure.
- Potentially reusable integrations.
- Less initial implementation work.

Disadvantages:

- Additional runtime complexity.
- Additional dependencies.
- Native session continuation behavior may differ.
- Less direct control over subprocess lifecycle.
- Potential mismatch with the required development workflow.

### ACP-Based Integration

Advantages:

- Standardized agent communication.
- Potential interoperability across coding agents.

Disadvantages:

- Additional protocol integration complexity.
- Adapter compatibility requirements.
- Native CLI capabilities are sufficient for the initial scope.

### Native CLI Integration

Advantages:

- Direct use of existing authentication.
- Direct access to native session continuation.
- Minimal infrastructure.
- Explicit process lifecycle management.
- No additional supervising AI model.

Disadvantages:

- Provider-specific output formats.
- Potential CLI compatibility changes.
- Need for robust subprocess handling.
- Need for adapter-specific tests.

## Consequences

The application owns the workflow state machine.

Agent adapters isolate provider-specific behavior.

The project must maintain compatibility tests for supported
CLI versions.

The experimental versions are a compatibility baseline. An unverified
version produces a warning. A missing required capability prevents launch,
and incompatible mandatory protocol behavior prevents the next handoff.
Keep compatibility checks within the two adapters.

Native agent session persistence is a core capability.

External agent frameworks are not required for the MVP.

The decision may be revisited if native CLI interfaces become
insufficient.

## Remaining Validation

The manual experiments do not establish:

- Complete process tree cleanup under every failure condition.
- End-to-end autonomous development reliability.
- Exact quota consumption.
- Long-running workflow performance.
- Safe recovery after arbitrary interruption.
- Compatibility with all operating systems and CLI versions.

These properties must be validated during implementation.
