# MVP-09 implementation handoff

Deliver public, foreground native execution and run controls. An operator
can validate and approve a plan, start it with configured OpenCode and Codex
adapters, inspect it from another terminal, pause or stop it, and resume
eligible work from the same checkpoint. Use the approved
[MVP-09 plan](IMPLEMENTATION_PLAN.md#mvp-09--control-a-foreground-run),
[execution contract](IMPLEMENTATION_PLAN.md#execution-contract),
[CLI specification](CLI_SPECIFICATION.md), and [engineering guidelines](../AGENTS.md).

Reuse [MVP-08 recovery](MVP-08_HANDOFF.md#owner-acceptance) and the
[MVP-12 native adapters](MVP-12_HANDOFF.md). MVP-08 has owner acceptance
based on passing targeted regressions. Independent re-review, full race
testing, and Linux verification remain outstanding. Use the passing
workspace and recovery evidence for unchanged behavior and target the
boundaries affected by public native execution.

## Public native execution

- Add `start --plan FILE --approve DIGEST` with the approved repository,
  config, base, and state-root options. Revalidate the digest, enforce
  writer exclusivity and the root launch fence, durably create the run, and
  print its ID before execution. Print the final disposition and verified
  private approved ref or checkpoint when available.
- Wire `start` and `resume` to the existing deterministic scheduler,
  managed runner, and native adapters. Keep the approved limits, DAG order,
  lead and integration lanes, and agent-free verification barrier. Reuse
  recovery for writerless execution, retry and block attestations, and
  publication. Preserve reservations, usage, active budgets, and sessions
  across a controller change.
- Check the root launch fence before starting subprocesses. Run bounded,
  inference-free capability checks with approved executables, wrappers,
  workspaces, and profiles before the first paid launch. Warn on unknown
  versions and hold on incompatible required capabilities or protocol.
  Recheck approved fingerprints before paid work. Preserve exact native
  session identity and workspace/profile binding where reuse is required.
- Preserve outcome, cleanup, and candidate evidence before advancing.
  Approval still requires the mandatory ordered gates, independent review
  of the exact candidate, and guarded private Git publication. Keep the
  source checkout and remote refs outside the publication path.

## Status and controls

- `status RUN_ID [--json]` reads a consistent snapshot without taking the
  writer lock. Report the run, active tasks and phases, blocked and waiting
  reasons, and the approved checkpoint when available. Report persisted
  `running` as interrupted when its writer is gone. Follow the v1 JSON
  shape, approved task order, and redaction rules in the CLI specification.
- Queue `pause RUN_ID` and `stop RUN_ID` as atomic, one-shot requests bound
  to the active controller generation. Keep the controller as the sole
  snapshot writer. Duplicate requests have no additional effect, stale
  requests cannot control a replacement writer, and stop wins over pause.
  Report when a request is queued so the operator can observe its effect
  through status.
- On pause, stop scheduling new work and let active phases reach durable
  boundaries with their deadlines still in force. Account for work through
  the boundary, then record paused when effects and cleanup are settled.
  Keep time spent paused outside the active run and task budgets.
- On stop, cancel every active managed operation and record stopped only
  after cleanup and external effects are known. With no writer, use the
  writer lock to stop a safe created or paused run locally. Persist a
  pending stop when effects are uncertain and keep the launch fence until
  recovery can settle it. A safely settled pending stop wins on resume
  without reopening the original config or executables.
- Handle Ctrl-C and SIGTERM through managed cancellation. End in a
  recoverable pause when cleanup is established and retain a fenced hold
  when it is uncertain. Signal only process groups owned by the active
  runner. Never discover a controller by process name or signal a persisted
  PID. Use the specified exit codes and keep prompts, native session IDs,
  and profile data out of CLI output.

## Targeted acceptance

Use the public command path with fake native executables, a disposable Git
repository, synchronization barriers, and fake time where appropriate.
Extend the approved `TestRunControls` group with the following evidence.

| Case | Required evidence |
| --- | --- |
| Public execution | An approved plan starts through the native wiring, exposes the run ID, and reaches verified private publication. Pause and resume preserve the same run and remaining budget. Approval drift, incompatible capabilities, and a root fence prevent paid launches. |
| Active and idle controls | Pause at a durable boundary, stop a safely quiescent run, reject inapplicable requests, and prove that duplicate and stale requests have no effect. Stop wins across pause, interruption, and resume. |
| Status | Human and versioned JSON output agree during atomic writes, show multiple active tasks, and distinguish writerless interruption. |
| Deadlines and budgets | A pending pause leaves an in-flight gate's deadline in force. With fake time, pause longer than both active limits for operator and quota pauses and verify unchanged remaining budgets on resume. |
| Signals and uncertain cleanup | Ctrl-C and SIGTERM cancel managed work. Stop covers all active operations. Any uncertain cleanup keeps the hold and prevents further launches. |

Run the targeted group with `go test ./... -run TestRunControls` and the
common repository checks for code changes. Reuse applicable recovery and
native fixture evidence. Record the owner disposition and any outstanding
integration checks. Use the existing supervised smoke as native evidence
and obtain explicit owner authorization before any paid dogfooding run.
Leave `logs`, `report`, expanded usage reporting, and release validation to
their approved milestones.

## Acceptance review

MVP-09 is ready for owner-authorized dogfooding. The public CLI regression
held two fake native developers active together at the configured limit.
Pause and resume published both tasks to the private approved ref with
the original two developer reservations and no change to the source HEAD.
Stop and SIGTERM each settled both active turns. The focused scheduler,
review-capacity, uncertain-cleanup, and native session regressions passed.

Retain the full suite, race testing, Docker and Linux verification for
the integration or release gates. The [roadmap backlog](ROADMAP.md#post-mvp-backlog)
tracks the deferred control diagnostics and test improvements.
