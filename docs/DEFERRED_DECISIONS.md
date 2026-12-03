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

## Ordinary correction limit and technical recovery

Owner-approved requirements for consideration during MVP-06.

- Provide a configurable ordinary correction limit with a default of five
  cycles.
- Reaching the ordinary correction limit should trigger a bounded technical
  recovery decision. Blocking is one possible outcome of that decision.
- Potential recovery strategies include direct implementation by the
  technical lead, an alternative implementation approach, acceptance with
  explicitly recorded non-blocking technical debt, and blocking when
  genuinely necessary.
- Mandatory quality gates, essential acceptance criteria and security
  guarantees must never be waived automatically.
- Recovery attempts must remain bounded and subject to the overall execution
  budget.
