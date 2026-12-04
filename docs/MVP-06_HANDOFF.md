# MVP-06 implementation handoff

MVP-05 passed final acceptance. Build the first simulated single-task
workflow through the approved validation, process, workspace and state
primitives. Read [AGENTS.md](../AGENTS.md), the [execution and recovery
contract](IMPLEMENTATION_PLAN.md#execution-contract), the [MVP-06
task](IMPLEMENTATION_PLAN.md#mvp-06--verify-review-and-correct-one-task),
[ADR 0002](adr/0002-bounded-review-cycles.md), the [CLI
specification](CLI_SPECIFICATION.md), and the [agent
protocol](AGENT_PROTOCOL.md).

## Controller behavior

1. Start initial implementation with the configured economical developer.
   The existing `development_attempts` limit includes this first attempt.
   Its default of three provides up to two ordinary corrections.
2. After agent exit and confirmed cleanup, seal each new candidate. The
   orchestrator runs all mandatory gates directly, in order, with no LLM
   invocation active. Request structured technical lead review once the
   gates pass. Feed a failed gate's command and bounded diagnostics or
   the reviewer's correction handoff into the next permitted correction.
3. If mandatory defects remain when ordinary attempts run out, switch to
   direct technical lead implementation on the same isolated implementation
   worktree. Give the lead up to two correction cycles by default and let the
   operator configure the limit. Keep the lead as implementer for that task
   from takeover onward.
4. Require passing mandatory gates and a valid independent approval for the
   exact candidate before publishing. The lead can review developer work.
   After lead implementation, use a read-only review session that took no
   part in implementation. Bind the verdict to the task, review operation,
   and candidate commit.
5. If no path to acceptance fits the remaining budgets, preserve the
   workspace and evidence and record the block reason.

## Sessions and correction handoffs

- Start every developer invocation in a fresh native session by default,
  including corrections. Reuse the technical lead's task-local review
  session by default across review cycles. Keep session policy configurable
  in the approved inputs and enforce native identity checks for any resume.
  Keep the implementation and review sessions separate. The MVP uses these
  explicit policies without automatic rotation or context management.
- Require every `changes_requested` verdict to include a concise,
  self-contained handoff with concrete defects, affected files, recommended
  fixes, preservation constraints, acceptance criteria and targeted
  regression tests. Validate and persist the handoff before using it. Render
  it with the approved task context so a fresh session can act on it.
- Developers run the minimum targeted tests needed to implement and
  validate a change. Independent reviewers may run targeted diagnostic
  tests when needed within the review checkout's isolation and integrity
  constraints. Mandatory gate results come from the orchestrator.

## Limits and evidence

- Extend the approved inputs and durable reservation ledger for the lead
  correction limit. Reserve the role invocation and applicable task counter
  atomically with the operation intent before any paid spawn. Lead
  implementation and review share the lead invocation and usage budgets.
  Review requests, including acceptance and malformed-response retries,
  count against the existing review cycle cap. Fixtures that exercise every
  correction cycle must provide sufficient review and invocation budgets.
- Keep each task's subprocess phases sequential. Multi-task overlap is added
  by MVP-07 only for independent tasks. Preserve deadline clamping, active-time
  accounting, durable result evidence and cleanup checks. After an
  interruption, preserve the correction role and spent reservations.
  Uncertain execution keeps the root-wide launch fence in force.
- Retain observed usage, phase and timing for each invocation, with missing
  measurements recorded explicitly. This supports later comparison of
  developer-only, technical-lead-only and hybrid execution. Keep model
  selection in approved operator configuration.

Use the fake adapter harness and an internal start entry point. Reject
multi-task plans in this slice. Native adapter work remains in milestone 2.
Stagnation detection, adaptive recovery algorithms and convergence engines
remain deferred.

## Acceptance checks

- `TestSingleTaskLoop` covers the default and configurable correction
  limits, gate failure, review rejection, lead takeover, independent approval
  and terminal budget exhaustion with the work preserved.
- Verify that a failed gate skips review, a stale or malformed verdict cannot
  approve, and the published checkpoint is the exact verified and reviewed
  candidate. Include no-change approval and bounded review retries.
- Verify fresh developer sessions on initial and correction turns, reuse
  of the task-local review session, the configured policy override and
  review independence after takeover. Exercise rejection of a missing or
  incomplete handoff and a valid handoff delivered to a fresh session.
- Prove that the orchestrator runs the full gate sequence with no agent
  active and that targeted diagnostic tests cannot substitute for gate
  evidence.
- Verify paid reservation before spawn, sequential process cleanup, shortest
  deadline clamping, and preservation of counters and usage evidence.
- Run `go test ./... -run TestSingleTaskLoop` and the repository quality
  gates. Use fake subprocesses for verification and `~/tmp` for manually
  created temporary files.
