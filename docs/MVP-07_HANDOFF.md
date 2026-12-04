# MVP-07 implementation handoff

Implement the approved multi-task scheduling contract. Read
[AGENTS.md](../AGENTS.md), the [execution and recovery contract](IMPLEMENTATION_PLAN.md#execution-contract),
[ADR 0004](adr/0004-bounded-dag-scheduling-and-integration.md), the
[CLI specification](CLI_SPECIFICATION.md), and
[ADR 0003](adr/0003-private-checkpoints-and-conservative-recovery.md).
Keep this slice on internal fake tasks and executables; native parallel
execution remains disabled until later owner-approved work.

## Scheduling and resource rules

- Pick eligible tasks in stable approved DAG order. Add
  `limits.concurrent_developers` with default 1; this default must execute
  exactly as the existing sequential workflow. A larger value bounds only
  independent developer tasks.
- Keep one technical-lead slot shared by review and lead implementation. A
  review may overlap a developer working on an independent task. Never overlap
  two lead operations or a task's developer and lead on that same task.
- Keep one mandatory verification/Git integration lane. Hold it from
  integration through gates, review, publication, and any corrections plus
  re-verification of that candidate. Serialize orchestrator-owned workspace
  Git operations, including worktree setup and cleanup, sealing, integration,
  and compare-and-swap updates to the approved ref. Grant the lane in stable
  approved DAG order among ready candidates and do not let a later waiter
  overtake an earlier waiter.
- Remember the approved tip when a task activates. Seal its changes against
  that parent. Before verification, cleanly three-way integrate the sealed
  task into the newest approved tip and create a new anchor. Verify, review,
  and publish that exact integrated candidate. A conflict blocks the task and
  dependents, preserves its work, and permits independent tasks if run-wide
  integrity and cleanup remain sound.
- Any uncertain process cleanup, ambiguous shared state, or approved-ref
  integrity fault holds the root. Do not start another agent while a hold is
  active.

## Durable state and accounting

- Keep the controller as the only snapshot writer. Use sequence-addressed
  operation intents and immutable results; sync each result before a snapshot
  can transition based on it. Snapshot readers may use the prior complete
  revision. Recovery must reconcile every in-flight operation independently
  without replaying completed task approvals.
- Count overlapping activity once in run active wall time and elapsed wall
  time. Task active time counts its own active phases and excludes waits for
  the lead or integration lane. On uncertain interruptions, retain measured
  totals, mark them incomplete, and debit only the persisted unused timeout
  allowance conservatively for enforcement.
- Status and reports list all active tasks and phases, task wait reasons,
  approved tip, per-task parent and integrated checkpoint, operation sequence,
  per-task active duration, run active duration, elapsed duration, and usage.
  Keep JSON arrays in approved task order and operation results in sequence
  order.
- The internal recovery entry point reconciles provable results and keeps the
  run paused. Public resume and retry/block attestations belong to MVP-08.
  Generation-bound pause and stop requests belong to MVP-09. A root hold
  remains until shared integrity and cleanup evidence has been reconciled.

## Acceptance evidence

`TestSchedulePlan` must cover forward and diamond dependencies, stable ties,
blocked dependencies and descendants, default sequential behavior, bounded
developer overlap, review/developer overlap on independent tasks, single-lead
exclusion, lane exclusion, stale-base integration onto a newer approved tip,
conflict preservation, root holds, and deterministic fake timing/accounting.
Prove no blocked worktree contents leak into an independent task and the
approved ref remains linear through compare-and-swap publication.

Verify that interrupted runs preserve durable operation and cleanup proof.
Keep correction handoffs self-contained. Run targeted MVP-07, recovery,
accounting, and process-lifecycle tests during implementation. The owner
runs the complete repository quality gates before independent acceptance.
