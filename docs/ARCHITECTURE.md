# Architecture

Multi-task scheduling and concurrency follow
[ADR 0004](adr/0004-bounded-dag-scheduling-and-integration.md).

## 1. Overview

doit is a deterministic workflow engine implemented in Go.

It coordinates external AI coding agents through their native CLI
interfaces.

Its primary objective is unattended execution of an approved development
plan through deterministic orchestration.

The application does not implement its own language model,
agent runtime, tool execution framework, or AI provider client.

Its responsibility is to manage the development lifecycle around
existing coding agents.

## 2. Architectural Principles

- Keep the initial architecture small and explicit.
- Prefer composition over unnecessary abstraction.
- Prefer the Go standard library.
- Separate workflow decisions from agent-generated content.
- Persist important state transitions.
- Treat external processes as unreliable dependencies.
- Keep provider-specific behavior inside agent adapters.
- Never require a continuously running supervising AI agent.

## 3. Logical Architecture

    CLI
     |
     v
    Orchestrator
     |
     +-- Configuration
     +-- Plan validation
     +-- Task scheduling
     +-- Workflow state
     +-- Agent adapters
     +-- Verification runner
     +-- Workspace management
     +-- Usage accounting
     +-- Reporting

These are logical responsibilities, not mandatory package
boundaries.

Packages should be introduced only when justified by actual
implementation requirements.

## 4. Core Components

### 4.1 CLI

The CLI is responsible for:

- Parsing commands and arguments.
- Loading configuration.
- Validating user input.
- Displaying workflow state.
- Rendering logs and execution reports.
- Requesting controlled workflow operations.

The CLI must not contain agent-specific orchestration logic.

### 4.2 Configuration

Configuration defines:

- Target repository.
- Development plan location.
- Agent executable or argument vector.
- Agent model and reasoning settings.
- Agent environment overrides.
- Verification settings.
- Execution limits.
- Workspace policies.
- Usage budget policies.

Configuration must be validated before any agent is invoked.

Personal configuration and credentials must remain outside
version control.

Environment overrides must apply only to the intended child
process.

### 4.3 Development Plan

The development plan describes approved work.

Each task should contain:

- A unique identifier.
- A title.
- Implementation instructions.
- Dependencies.
- Acceptance criteria.
- Relevant constraints.
- Verification commands.

The exact serialized format must be versioned.

A structured manifest with optional Markdown references should
be evaluated during the plan format design.

The plan validator must detect:

- Duplicate task identifiers.
- Missing dependencies.
- Circular dependencies.
- Invalid configuration.
- Missing required task information.

The approved plan must have an identifiable version or content
hash.

### 4.4 Task Scheduler

The scheduler selects eligible tasks deterministically.

A task is eligible when all its dependencies are approved.

The scheduler must not use AI inference.

The MVP uses a bounded scheduler. `limits.concurrent_developers` defaults to
1, which makes the workflow fully sequential. Higher approved values allow
independent developer work to overlap, while the technical-lead slot remains
single and shared by review and lead implementation. A passing candidate may
be reviewed while a developer works on another independent task. Mandatory
verification and Git integration use one ordered lane; that lane is reserved
from acceptance through publication and any required correction/reverification
cycle. Ordering and resource grants are deterministic.
Grant the lane in stable approved DAG order among ready candidates, with no
overtaking of an earlier candidate already waiting for it.

Tasks blocked by unresolved dependencies must not be executed.

Independent tasks may proceed after another task becomes blocked,
provided workspace isolation can be guaranteed.

Select eligible tasks in stable approved DAG order. Workspace candidates are
sealed against their remembered approved parent. Before integration, rebase
the sealed change onto the newest approved tip with a clean three-way
integration and a new anchor. Verify and review the exact integrated candidate
before compare-and-swap publication. Serialize orchestrator-owned workspace
Git operations, including worktree setup and cleanup, sealing, integration,
and approved-ref updates. Conflicts block that task and its
dependents while preserving its work. A shared integrity or cleanup fault
holds the whole run.

### 4.5 Orchestrator

The orchestrator owns the workflow state machine.

It determines when to:

- Start implementation.
- Execute verification.
- Request review.
- Request corrections.
- Approve a task.
- Suspend a task.
- Pause the workflow.
- Resume execution.
- Complete the workflow.

Transitions must depend on validated structured results and
explicit execution policies.

Natural-language messages must not directly determine workflow
transitions.

### 4.6 Agent Adapters

Each supported agent has a dedicated adapter.

An adapter is responsible for:

- Constructing native CLI invocations.
- Applying agent-specific configuration.
- Starting and monitoring the subprocess.
- Parsing structured output.
- Capturing native session identifiers.
- Resuming existing sessions.
- Collecting usage information.
- Detecting provider errors.
- Returning a normalized execution result.

The orchestrator must not depend on provider-specific JSON
event formats.

The initial adapters are Codex and OpenCode.

The shared adapter contract should be derived from actual
implementation requirements rather than speculative interfaces.
Use ADR 0001's versions as a compatibility baseline and keep capability
preflight and runtime protocol validation in the adapters. See the
[agent protocol](AGENT_PROTOCOL.md#compatibility-checks).

### 4.7 Process Runner

The process runner manages external command execution.

It must support:

- Explicit executable paths and argument vectors.
- Working directory selection.
- Environment overrides.
- Independent stdout and stderr collection.
- Incremental output processing.
- Cancellation and timeouts.
- Exit status collection.
- Safe subprocess cleanup.

Prompts must be passed as data rather than interpolated into
shell commands.

Shell execution must be explicit and limited to trusted,
user-approved configuration.

Use Go's standard subprocess primitives for execution, cancellation, waiting
and bounded I/O. Use additional platform-specific process group handling
where required to account for child processes safely.

The MVP defaults to fully sequential execution. With bounded multi-task
scheduling enabled, one lead operation may overlap an independent developer
operation. The same task's developer and lead never overlap, and each role's
process must exit and clean up before its next operation. Uncertain cleanup
holds the workflow and prevents further agent execution.

Unrelated user processes must never be terminated.

[Go subprocess package](https://pkg.go.dev/os/exec)

### 4.8 Verification Runner

The verification runner executes the full, user-approved gate suite
directly after agent exit and confirmed cleanup. No LLM invocation is
active during the suite.

Examples include:

- Unit tests.
- Integration tests.
- Compilation.
- Static analysis.
- Linting.
- Type checking.

Verification results are determined from actual process outcomes,
not agent claims.

The runner records command output, exit status, duration, and
timeout information.

Gate failures go directly to the permitted implementer under the
correction policy. Independent reviewers may run targeted diagnostics
within the review checkout's isolation and integrity constraints.

Verification commands execute repository code and must therefore
be treated as trusted only within the approved workspace policy.

### 4.9 Workspace Management

Use task worktrees inside a private per-run Git repository. The owner
chooses when to import its approved checkpoints.

Workspace management is responsible for:

- Identifying the approved base revision.
- Preserving existing user changes.
- Creating isolated development workspaces.
- Capturing task changes.
- Producing reviewable Git diffs.
- Recording approved checkpoints.
- Preserving incomplete or blocked work.

A blocked task must not contaminate subsequent independent tasks.

The initial implementation should favor correctness over complex
branch integration strategies.

If safe workspace separation cannot be established, the workflow
must pause rather than continue in an inconsistent state.

Automatic push, merge, and deployment are disabled by default.

### 4.10 State Persistence

Workflow state is stored locally.

The initial implementation should use JSON files and atomic
filesystem updates.

A separate database is not required for the MVP.

Persisted state includes:

- Workflow identifier.
- Plan version or hash.
- Current task.
- Task states.
- Agent session identifiers.
- Workspace references.
- Execution attempts.
- Review results.
- Verification results.
- Usage information.
- Blocking conditions.
- Timestamps.

Concurrent execution of the same workflow must be prevented.

State files and execution logs must be excluded from Git.

### 4.11 Usage Accounting

Usage accounting normalizes provider-specific metrics.

It must distinguish:

- Per-request usage.
- Per-turn usage.
- Cumulative session usage.
- Cached input tokens.
- Output tokens.
- Reasoning tokens where available.
- Provider-reported quota observations.

Cumulative usage counters must not be summed repeatedly.

Budget enforcement is best-effort where exact provider costs
are unavailable.

Quota information obtained from local logs may be stale.

Retain invocation usage and duration by role and phase to support later
comparison of developer-only, technical-lead-only and hybrid strategies.
Reduced inference cost is a hypothesis to measure.

### 4.12 Reporting

Reports are generated deterministically from persisted state.

Generating a report must not require AI inference.

Reports should include:

- Task outcomes.
- Review results.
- Verification results.
- Execution duration.
- Blocking conditions.
- Technical decisions.
- Agent invocation counts.
- Available usage metrics.

## 5. Agent Responsibilities

### 5.1 Technical Lead

The technical lead is responsible for architectural decisions
within the approved plan and implementation review.

Review runs with read-only workspace access where supported. When mandatory
defects remain after the developer's ordinary correction limit, the
technical lead takes over implementation in the isolated implementation
worktree if the remaining limits permit it. Takeover and independent review
use separate sessions.

It should focus on acceptance criteria, correctness, security,
regressions, and relevant architectural constraints.

Optional improvements must not prevent task approval.

### 5.2 Developer

The developer is responsible for:

- Implementing the task first using the operator-configured economical model.
- Writing tests.
- Running the minimum targeted tests needed to implement and validate a change.
- Debugging ordinary failures.
- Addressing blocking review findings.
- Reporting implementation outcomes.

The developer must not materially change approved requirements.

### 5.3 Agent Independence

Agents communicate through doit.

The technical lead must not remain active while the developer
is working.

The developer must not remain active while the technical lead
is reviewing.

Persist the native identity of each invocation. Default to fresh developer
sessions, including corrections, and reuse the technical lead's task-local
review session across review cycles. Configure fresh versus reuse policy
in approved inputs and verify native identity on resume. The MVP uses
explicit policies with no automatic rotation or context management.

## 6. Workflow State Machine

The initial task states are:

- pending
- implementing
- verifying
- reviewing
- correcting
- approved
- blocked

The initial workflow states are:

- created
- running
- paused
- completed
- completed_with_blocked_tasks
- failed
- stopped

The default task lifecycle is:

    pending
       |
       v
    implementing
       |
       v
    verifying
       |
       +-- failed --> correcting --> verifying
       |
       v
    reviewing
       |
       +-- changes_requested --> correcting
       |
       +-- blocked --> blocked
       |
       v
    approved

Execution limits apply to all development, verification,
and review loops.

A task may become blocked from any active state when it cannot
continue safely.

The implementation must define legal transitions explicitly.

## 7. Review Protocol

Independent review must return a structured verdict for the exact candidate
that passed the mandatory gates. The controller approves only when both
conditions hold.

The initial verdicts are:

- approved
- changes_requested
- blocked

A review result should include:

- Verdict.
- Summary.
- Blocking findings.
- Non-blocking findings.
- Technical decisions when applicable.

An approved verdict must not contain unresolved blocking
findings.

A `changes_requested` verdict includes actionable blocking findings and
a concise correction handoff usable by a fresh developer session. See the
[agent protocol](AGENT_PROTOCOL.md#review-verdict-json-schema) for fields
and validation.

A blocked verdict must include the reason execution cannot
continue.

Malformed or inconsistent review output must never approve
a task.

The exact JSON Schema will be defined during implementation.

## 8. Bounded Execution

The controller uses explicit execution limits.

- Maximum developer attempts, with one initial attempt and two ordinary
  correction cycles by default.
- Maximum technical lead correction cycles, two by default after takeover.
- Maximum review cycles.
- Maximum paid invocations per role.
- Maximum active task duration.
- Maximum active workflow duration.
- Individual subprocess deadlines.
- Available usage budget.

Durable run active time counts overlapping work once and excludes intentional
pauses, including provider quota pauses. Task active time counts task work but
not time waiting for shared resources. Individual subprocess deadlines remain
in force while a pause request is pending. Report active and elapsed time
separately.

All correction attempts must count toward their applicable
limits.

A failed verification must not create an unbounded retry loop.

Timeouts and malformed agent responses must also be bounded.

When a task reaches its limits, doit preserves its state and
marks it as blocked.

The scheduler may then select another independent task when
safe.

The controller switches to technical lead corrections once the ordinary
correction limit is reached with mandatory defects outstanding. The
remaining invocation, review, duration and usage limits still apply.
Stagnation detection, adaptive recovery and convergence engines are
post-MVP work.

## 9. Recovery

The orchestrator must persist execution intent before starting
operations with important side effects.

Completed operations must be recorded before advancing to the
next workflow stage.

After interruption, the application must reconcile persisted
state with actual workspace and process state.

It must not assume that an interrupted implementation made
no filesystem changes.

It must not blindly repeat an operation with unknown side effects.

If recovery cannot be performed safely, the workflow must
pause and report the uncertainty.

Approved tasks must not be automatically repeated.

## 10. Security Model

doit inherits the capabilities and permissions of the agents
and commands it executes.

It is not a security sandbox.

The application must:

- Respect native agent security restrictions.
- Avoid permission escalation.
- Avoid logging credentials.
- Avoid exposing unrelated environment variables.
- Keep private agent data outside public repositories.
- Protect existing user changes.
- Validate external structured results.
- Treat repository content and agent output as untrusted data.
- Require explicit approval for sensitive workspace policies.

Git worktrees provide workspace separation, not operating
system security isolation.

## 11. Proposed Repository Structure

    cmd/doit/
    internal/
        agent/
        config/
        orchestrator/
        plan/
        process/
        report/
        state/
        usage/
        verify/
        workspace/
    docs/
        adr/
    examples/
    testdata/

This structure is intentionally provisional.

Do not create empty packages solely to match this document.

## 12. Testing Strategy

The core orchestrator must be testable without AI inference.

Testing should include:

- Unit tests for deterministic logic.
- State transition tests.
- Plan validation tests.
- Fixture-based agent output parsing.
- Fake agent subprocesses.
- Process cancellation and timeout tests.
- Usage accounting tests.
- Workspace isolation tests.
- Crash recovery tests.
- End-to-end simulated workflows.

Real-agent tests must be opt-in. The first supervised experiment uses a
disposable repository and fixed invocation budget once the single-task loop
and native adapters are available. General unattended native execution
requires the workspace and recovery safety gates.

## 13. Future Extensions

Potential post-MVP improvements include:

- Additional agent adapters.
- Parallel execution.
- Terminal dashboards.
- Advanced convergence detection.
- Adaptive reasoning selection.
- More sophisticated task scheduling.
- Automated recovery strategies.

These features must not complicate the initial MVP.
