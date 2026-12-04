# MVP-11 implementation handoff for the native Codex adapter

Implement the native Codex adapter for technical-lead review and bounded
lead corrections. Build on the MVP-03 managed runner and MVP-07 execution
contract. Read [AGENTS.md](../AGENTS.md), the [MVP-11 implementation plan](IMPLEMENTATION_PLAN.md#mvp-11--implement-codex-review-and-bounded-lead-corrections),
the [agent protocol](AGENT_PROTOCOL.md), and the [bounded review](adr/0002-bounded-review-cycles.md)
and [scheduling](adr/0004-bounded-dag-scheduling-and-integration.md) decisions.
Use the observed Codex CLI 0.172.0 behavior as the compatibility baseline.
[ADR 0001](adr/0001-native-deterministic-orchestration.md#codex-cli)

## Establish protocol evidence first

- Before implementing parser or launch behavior, add sanitized fixtures
  grounded in observed native CLI events or the pinned upstream release
  source. For each fixture, record the CLI version, command path, and the
  upstream file and revision or the origin of the observed trace. Label
  synthetic cases and identify the native behavior they model. Build fake
  executable tests from these fixtures.
- Establish fresh and resumed argv placement, thread and terminal event
  shapes, final-file behavior, and usage and error field semantics. Require
  evidence for any classified provider or quota signal. Keep ambiguous
  identity, usage, and quota observations unknown or incomplete as the
  protocol requires.

## Invocation and isolation

- Use the approved entry executable and wrapper arguments, child-scoped
  environment, and canonical task worktree. Through the managed runner,
  use bounded version and help probes to establish `--no-daemon`, fresh
  and resumed JSONL, schema and final-file flags, and the fixed review
  overrides before inference. Warn on unknown versions and fail preflight
  when a mandatory capability cannot be established.
- Use `codex --no-daemon exec` for fresh turns and `exec resume SESSION_ID`
  for resume. Apply `sandbox_mode="read-only"` and `approval_policy="never"`
  to both review paths. Render each escaped TOML `-c` value as one argv
  element. Honor approved model, reasoning effort and `--strict-config`.
  Pass the bounded UTF-8 prompt on stdin with the `-` operand. Follow the
  [invocation contract](AGENT_PROTOCOL.md#invocation).
- Review the immutable candidate from its isolated review checkout. Run lead
  corrections in the isolated implementation worktree with narrowly scoped
  write permissions. Honor the approved session policy and keep review and
  implementation thread identities separate. After takeover, independent
  review uses a thread that took no part in implementation.

## Session, result and usage

- Validate `thread.started` and synchronously report the first trustworthy ID
  to the controller observer. Enforce exact resume identity, reject conflicts
  and cancel through the managed runner if persistence fails. Keep native
  transcripts in the approved native store.
- Embed the protocol schemas. Allocate the schema and final output path in
  a private directory unique to the operation, outside the worktree. Read the
  final file only after zero exit, confirmed managed cleanup, matching thread
  evidence and `turn.completed`. Check path identity, file type, permissions,
  freshness and size, including symlink and stale-file rejection. Recognized
  terminal errors take precedence.
- Enforce strict bounded JSONL and local envelope validation. Bind review
  verdicts to the exact task, operation and immutable candidate commit.
  Enforce the verdict semantics and complete correction handoff defined in
  the [review schema](AGENT_PROTOCOL.md#review-verdict-json-schema). Validate
  lead implementation results against the
  [developer envelope](AGENT_PROTOCOL.md#developer-final-envelope).
- Carry typed exit, cancellation and cleanup evidence. Detect the scope of
  each usage counter and compute deltas only from comparable observations
  and a valid baseline. Preserve incomplete usage and distinguish
  unattributed interrupted deltas. Normalize quota and provider outcomes
  using the [usage and errors contract](AGENT_PROTOCOL.md#usage-and-errors).

## Integration and acceptance

- Keep process and artifact state local to each operation. The controller
  owns reservations, deadlines, retries, corrections, verdict transitions
  and the single technical-lead slot. Preserve the execution fence when
  cleanup is uncertain. MVP-12 owns supervised native harness wiring and
  the separately authorized smoke experiment.
- Use `TestCodexAdapter` to exercise fresh and resumed argv placement and
  equivalent verdict semantics, stdin prompts, review and correction
  permissions, and thread separation. Cover schema consistency, observer
  failure, missing or mismatched threads, malformed or oversized frames,
  terminal errors, nonzero exit, stale or symlink output, candidate binding,
  cumulative usage with and without a cursor, typed quota signals, and
  cancellation with managed cleanup. Run `go test ./... -run TestCodexAdapter`
  and record the targeted results. Use fake executables for this milestone.
