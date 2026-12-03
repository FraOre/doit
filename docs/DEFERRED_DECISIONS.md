# Deferred decisions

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
