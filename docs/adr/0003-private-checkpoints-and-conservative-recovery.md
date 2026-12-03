# ADR 0003 — Private checkpoints and conservative recovery

## Status

Accepted by the owner for the MVP.

## Context

The approved direction calls for safe continuation after a task is blocked,
recoverable state, sequential native agents, and protection of existing user
changes. Source-linked worktrees share Git refs and objects. A controller
crash can leave the result of a command unknown even when the JSON snapshot
survives.

## Decision

- Use a private Git repository per run, with task worktrees and local checkpoint
  commits. A verified, reviewed commit can advance the private approved branch.
  The owner explicitly imports or integrates that branch into the source
  repository.
- Support trusted local repositories, commands and agent profiles under native
  permissions. Operators can supply stronger isolation when their inputs
  require it.
- Resume from durable phase boundaries and reconcile checkpoint ref updates by
  object ID. If process liveness or external side effects remain uncertain,
  pause and require operator reconciliation before running new work.

## Consequences

Each run can preserve unfinished work and still start an independent task from
the approved tip. The isolated Git store incurs local disk and history-copy
cost and cannot restrict code that runs with the user's OS privileges. A crash
can require an explicit operator action, which avoids automatic replay in an
ambiguous state.

[Architectural review](../ARCHITECTURAL_REVIEW.md) ·
[Implementation plan](../IMPLEMENTATION_PLAN.md) ·
[Git worktrees](https://git-scm.com/docs/git-worktree) ·
[Git ref updates](https://git-scm.com/docs/git-update-ref)
