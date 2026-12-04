# Functional Requirements

## 1. Purpose

doit is a local-first CLI application that automates the execution
of an approved software development plan using existing AI coding
agents.

Its primary objective is unattended execution of an approved plan through
deterministic orchestration. Reduced inference cost is a hypothesis to
measure.

## 2. User Workflow

The expected workflow is:

1. The user discusses and defines project requirements.
2. An advanced AI model produces a detailed development plan.
3. The user reviews and approves the plan.
4. The user starts doit from the target repository.
5. doit autonomously executes the development plan.
6. The user monitors progress or returns later to inspect results.

Requirements analysis and initial architectural planning are
outside the initial scope of doit.

## 3. Development Plan

The application must accept a structured development plan containing:

- Project objectives.
- Development tasks with unique identifiers.
- Task descriptions.
- Task dependencies.
- Acceptance criteria.
- Relevant technical constraints.
- Required verification commands.

The exact plan format must be versioned and documented.

The application must validate the plan before execution.
Approval binds the exact plan, execution configuration and source base
commit as described in the [CLI specification](CLI_SPECIFICATION.md#approval-inputs).

Invalid dependencies, missing task identifiers, and circular
dependencies must be detected before starting any AI agent.

## 4. Agent Integration

The initial supported coding agents are:

- Codex CLI.
- OpenCode CLI.

Each agent must have a configurable executable, model,
reasoning level where supported, arguments, and environment.

The application must support existing user authentication
and subscription-based access.

The application must not require direct AI API integration.

The versions observed in ADR 0001 provide a compatibility baseline. Warn
on unverified versions, check required capabilities before paid execution
where practical, and stop on incompatible required protocol behavior.

### 4.1 Technical Lead

The technical lead is responsible for:

- Technical decisions within the approved plan.
- Clarifying implementation requirements when necessary.
- Reviewing implementation changes.
- Identifying blocking defects.
- Taking over implementation when ordinary corrections are exhausted and
  mandatory defects remain.
- Providing independent review evidence for acceptance.

### 4.2 Developer

The developer is responsible for:

- Performing initial implementation with the configured economical model.
- Writing and running the minimum targeted tests needed to implement
  and validate the changes.
- Debugging implementation issues.
- Addressing review findings.
- Reporting implementation results.

### 4.3 Session Persistence

Native agent session identifiers must be captured and persisted.

Every developer invocation, including a correction, starts a fresh native
session by default. Technical lead review reuses its task-local session
across cycles by default. Session reuse policies must be configurable in
approved inputs. Explicit resume requires verified native session identity.
After lead implementation, final acceptance requires a review session that
did not participate in implementation.

Within one task, the technical lead and its developer must not overlap. In
multi-task execution, one lead review may overlap a developer working on an
independent task. Lead implementation and review share one exclusive lead
slot.

For multi-task execution, `limits.concurrent_developers` defaults to 1 and
keeps execution fully sequential. Larger approved values bound independent
developer tasks. The technical-lead slot is single and shared by review and
lead implementation. A review may overlap a developer working on an
independent task. Verification and integration have one ordered lane.
Task and run budgets must account for overlap without double-counting wall
time.

## 5. Task Execution

A task becomes eligible when all its dependencies are approved, in stable
approved DAG order.

The default execution lifecycle is:

1. Select the next eligible task.
2. Provide implementation instructions to the developer.
3. Wait for the developer to finish and exit.
4. Execute configured verification commands.
5. Request technical review.
6. Process the structured review verdict.
7. Correct mandatory defects within the developer's ordinary correction
   budget. If defects remain, have the technical lead take over within a
   separate correction budget and the remaining execution limits.
8. Accept only after mandatory verification and independent review of the
   exact candidate. Preserve the work and block if acceptance is out of
   reach within the configured budgets.
9. Persist intent, evidence, and workflow transitions throughout. Schedule
   eligible tasks within approved concurrency limits. A stable integration
   lane serializes mandatory verification and publication. Hold its slot
   through candidate corrections and re-verification.

Tasks with sufficient implementation instructions should not
require an additional planning invocation before development.

The technical lead should only be invoked when its involvement
provides meaningful value.

## 6. Review

Review results must use a machine-readable format.

The initial supported verdicts are:

- approved
- changes_requested
- blocked

Review findings must distinguish blocking defects from optional
improvements.

Only blocking defects may require another correction cycle.

The review must focus on the approved acceptance criteria and
technical constraints.

Every `changes_requested` verdict must carry a concise correction handoff
that a fresh developer session can use. It must identify concrete defects,
affected files, recommended fixes, preservation constraints, acceptance
criteria and targeted regression tests.

The orchestrator must not interpret natural-language responses
to determine workflow transitions.

An invalid or incomplete review response must never be treated
as an approval.

## 7. Bounded Execution

The application must prevent unbounded development and review
cycles.

The following limits must be configurable:

- Maximum concurrent developers, default 1, which makes the workflow fully
  sequential when set to its default.
- Maximum review cycles per task.
- Maximum development attempts per task, including initial implementation.
  The default of three attempts permits two ordinary correction cycles.
- Maximum technical lead correction cycles per task, with a default of two.
- Maximum active execution time per task.
- Maximum active execution time per workflow.
- Agent and verification subprocess timeouts.
- Available agent usage budget, where measurable.

Intentional pauses, including provider quota pauses, consume no active
execution budget. Pending pause requests leave in-flight subprocess
deadlines in force.

When a task exceeds its limits, the application must:

1. Preserve its execution state.
2. Record the reason for suspension.
3. Mark the task as blocked.
4. Prevent dependent tasks from starting.
5. Continue independent tasks when safe.

Optional improvements must not cause endless review cycles.

Stagnation detection, adaptive recovery and convergence engines are outside
the MVP.

A provider quota or authentication pause is resumable within the original
run limits. A permanent run limit ends or holds execution as specified in
the [execution contract](IMPLEMENTATION_PLAN.md#execution-contract).

## 8. Verification

The orchestrator must execute the full quality gates defined in the
approved plan directly after agent exit and confirmed cleanup. No LLM
invocation is active while gates run. Independent reviewers may run
targeted diagnostic tests when needed. Acceptance uses the orchestrator's
gate results.

Examples include:

- Unit tests.
- Integration tests.
- Compilation.
- Static analysis.
- Linting.
- Type checking.

A failed verification command must not be ignored.

Ordinary implementation and test failures should be returned
directly to the developer without unnecessarily invoking the
technical lead.

Successful verification alone does not replace code review.

## 9. State Persistence and Recovery

The application must persist:

- Workflow identifier.
- Approved plan reference.
- Task states.
- Agent session identifiers.
- Review results.
- Execution attempts.
- Verification results.
- Usage statistics where available.
- Errors and blocking conditions.

State must survive application termination.

Interrupted workflows must be resumable without restarting
already approved tasks.

Recovery must account for potentially incomplete filesystem
changes and interrupted agent operations.

State updates must be atomic. Persist each state-changing operation as a
sequence-addressed intent and immutable result before applying its transition.
Readers may use prior complete snapshots. One controller remains the sole
state writer while bounded task operations overlap.

Concurrent execution of the same workflow must be prevented.

## 10. Usage Management

The application must collect agent usage statistics when available.

Cumulative usage counters must not be incorrectly interpreted
as per-invocation consumption.

The application should expose:

- Agent invocation counts.
- Input and output tokens.
- Cached input tokens.
- Execution duration.
- Reported quota usage.
- Reported reset timestamps.

When an agent reaches its usage limit, the application must
preserve the workflow state and suspend affected execution.

Quota observations may be delayed or incomplete.

The application must not claim exact cost or quota predictions
when the provider does not expose sufficient information.

## 11. Repository Safety

Development takes place in isolated Git worktrees in a private per-run
repository. Seal each task against its remembered approved parent. Before
integration, cleanly three-way integrate it onto the newest approved tip and
create a new anchor; verify and review that exact integrated candidate before
publication. A conflict blocks that task and its dependents and preserves its
work. Root integrity or cleanup uncertainty holds the run. Approved tasks advance a private checkpoint. The owner chooses
when to import it into the source repository.

Existing user changes must not be overwritten.

Review must use read-only access where supported. The technical lead's
takeover uses the isolated implementation worktree and a separate session
from independent review.

The developer must have the permissions required to implement
the approved task.

Automatic pushes, merges, and deployments must be disabled
by default.

Changes belonging to blocked tasks must not contaminate the
execution of independent tasks.

The application must not bypass agent security restrictions.

## 12. Human Intervention

The application should operate autonomously within the approved
development plan.

Human intervention is required when:

- A material requirement change is necessary.
- An architectural constraint must be changed.
- A security-sensitive decision exceeds granted permissions.
- A blocking problem cannot be resolved within configured limits.

A blocked task should not unnecessarily stop the entire
development workflow.

## 13. CLI

The initial CLI should provide:

- init: initialize project configuration.
- validate: validate configuration and development plan.
- start: start a workflow.
- status: display workflow progress.
- logs: inspect execution logs.
- pause: request a controlled pause.
- resume: resume an interrupted or paused workflow.
- stop: stop workflow execution.
- report: generate an execution report.

The precise CLI syntax will be defined separately.

## 14. Reporting

The application must provide an execution report containing:

- Completed tasks.
- Pending tasks.
- Blocked tasks and their causes.
- Review outcomes.
- Verification results.
- Technical decisions.
- Agent usage statistics.
- Active execution time and total elapsed wall-clock time, with incomplete
  active measurements identified after an interruption.

Reports must be available without additional AI inference.
Preserve usage and timing by invocation and role so future trials can
compare developer-only, technical-lead-only and hybrid execution.

## 15. Non-functional Requirements

- Implemented in Go.
- CLI-first.
- Local-first.
- Deterministic orchestration.
- Minimal external dependencies.
- No mandatory external database.
- No mandatory background service.
- Configurable agent integrations.
- Structured logging.
- Automated testing without paid AI inference.
- macOS and Linux support as initial platform targets.

## 16. MVP Non-goals

The initial release will not include:

- Advanced semantic convergence detection.
- AI-powered orchestration.
- Unbounded or native parallel agent execution (MVP-07 adds bounded
  deterministic scheduling with internal fakes).
- Web dashboards.
- Distributed execution.
- Cloud-hosted workflow management.
- Automatic product requirements generation.
- Automatic deployment.
- Support for every available coding agent.

These capabilities may be evaluated after the core workflow
has been validated on real software development projects.

## 17. MVP Success Criteria

The MVP is successful when a user can provide an approved
multi-task development plan, start a workflow, leave the
computer unattended, and later inspect meaningful development
progress.

The workflow must demonstrate:

- Autonomous implementation and review.
- Native session continuity.
- Bounded correction cycles.
- Successful deterministic verification.
- Recovery after interruption.
- Safe handling of blocked tasks.
- Measured invocation counts, usage and execution time.
- No continuously running supervising AI agent.

Measure any productivity gains or inference savings through real-world
benchmarks.
