# ADR 0004 — Bounded DAG scheduling and serialized integration

## Status

Accepted for MVP-07.

## Context

The first workflow processes one task at a time. Multi-task plans need to use
independent work safely while preserving deterministic scheduling, a linear
approved Git history, bounded paid-agent overlap, and recoverable state.

## Decision

- Select eligible tasks in stable approved DAG order. The approved
  `limits.concurrent_developers` defaults to 1, which remains fully
  sequential. Higher values allow only independent developer tasks and remain
  explicitly bounded.
- Keep one technical-lead slot shared by review and lead implementation. A
  review may overlap a developer working on an independent task. Two lead
  operations never overlap.
- Serialize verification and Git integration in one lane. Hold the lane from
  integration through mandatory verification, review, publication, and any
  needed corrections and re-verification of that candidate. Serialize all
  orchestrator-owned workspace Git mutations, including worktree setup and
  cleanup, candidate sealing, integration, and approved-ref updates. Grant
  the lane in stable approved DAG order among ready candidates and do not let
  a later waiter overtake an earlier waiter.
- Record each task's approved parent when it activates. Seal its changes
  against that parent; before verification, cleanly three-way integrate the
  sealed work into the newest approved tip with a new anchor. Verify, review,
  and publish only that exact integrated candidate using compare-and-swap.
- An integration conflict blocks the task and dependents while preserving
  its workspace. Shared integrity or uncertain process cleanup holds the
  entire run. Other work proceeds only when isolation remains proven.
- Keep one controller as the only snapshot writer. Address overlapping work
  through ordered intents and immutable operation results, persisted before
  state transitions. Readers may use the previous complete snapshot.
- Count concurrent work once in run active wall time. Task active time counts
  that task's own work and excludes time waiting for shared resources.
- Test scheduling and concurrency with internal fakes before enabling native
  parallel execution.

## Consequences

The default preserves existing sequential behavior. Configured concurrency
can reduce elapsed time for independent tasks while increasing scheduling,
accounting, and integration coordination. A single integration lane keeps the
approved ref linear and makes stale-base integration reviewable. The bounded
limits and durable intents keep overlap deterministic and recoverable.

[Implementation plan](../IMPLEMENTATION_PLAN.md) ·
[CLI specification](../CLI_SPECIFICATION.md) ·
[Roadmap](../ROADMAP.md)
