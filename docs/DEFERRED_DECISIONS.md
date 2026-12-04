# Deferred decisions

## Trusted local workspace boundary

The MVP assumes trusted local users, repositories, commands and agent
profiles under native OS permissions. Workspace operations must verify
ownership, reject detectable path escapes before mutating data, and keep
the source checkout, index, refs and configuration intact. Publication
validates private ref directory paths before the transaction and rechecks
them alongside direct ref identity while Git holds the prepared locks.

Protection against an actor with the same OS privileges actively racing
filesystem checks or rewriting Git metadata is outside the MVP scope.
Operators who need that boundary can supply stronger isolation, as
described in [ADR 0003](adr/0003-private-checkpoints-and-conservative-recovery.md).

## Orchestration strategy evaluation

The owner approved the fixed developer-to-technical-lead handoff for
MVP-06. Each role defaults to two correction cycles and final acceptance
requires independent review and mandatory gates. The active policy is
recorded in [ADR 0002](adr/0002-bounded-review-cycles.md).

Defer comparative trials of developer-only, technical-lead-only and hybrid
strategies. Preserve usage and timing evidence in the meantime. Defer
stagnation detection, adaptive recovery algorithms and convergence engines
until real workflow evidence justifies revisiting them.

The MVP uses explicit session reuse policies. Defer automated session
rotation and sophisticated context management.
