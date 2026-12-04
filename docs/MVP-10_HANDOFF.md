# MVP-10 implementation handoff for the OpenCode adapter

Implement the native OpenCode developer adapter. MVP-10 builds on the MVP-03
managed process runner and the accepted MVP-07 execution contract. Read
[AGENTS.md](../AGENTS.md), the [MVP-10 implementation plan](IMPLEMENTATION_PLAN.md#mvp-10--implement-wrapped-opencode-development),
the [agent protocol](AGENT_PROTOCOL.md), the [CLI specification](CLI_SPECIFICATION.md),
and [ADR 0004](adr/0004-bounded-dag-scheduling-and-integration.md). Use
[ADR 0001](adr/0001-native-deterministic-orchestration.md#opencode-cli) and its
observed OpenCode 2.4.3 behavior as the compatibility baseline.

## Invocation and profile

- Translate one controller-supplied developer turn into a managed subprocess
  invocation. Use the approved resolved entry executable and wrapper arguments,
  then `run --standalone --format json --model PROVIDER/MODEL[#VARIANT]`, an
  explicit `--session ID` for resume only, and the approved CLI extras. Allow
  `--agent NAME`, `--title TITLE` and `--archived` at most once each. Render
  the configured reasoning variant into the model argument and reject an
  embedded variant combined with a separate reasoning setting.
- Run from the canonical task worktree. Pass `--` followed by the prompt as
  one UTF-8 argument of at most 16 KiB. Preserve literal metacharacters and
  leading dashes. Use explicit argv and a child-scoped environment. Reuse
  approved launch identity checks, native store selectors and the operator's
  noninteractive permissions. Keep wrapper and standalone descendants under
  managed cleanup. Follow the [invocation contract](AGENT_PROTOCOL.md#invocation).
- Keep version, help and session metadata probes bounded, managed and
  inference-free. Establish standalone mode, JSONL, explicit model and session
  selection, and local JSON session listing before paid use. Report unknown
  versions with a warning and fail on missing mandatory capabilities. Expose
  adapter-local probes for MVP-12 harness wiring. Establish end-of-options
  handling with an inference-free local probe or pinned CLI parser evidence.

## Sessions and normalized results

- Start fresh for initial development and corrections by default. A fresh
  correction uses the supplied self-contained handoff and existing worktree.
  When approved policy requires resume, positively match the exact prior ID
  using `--standalone session list --format json --max-count 100` through the
  same wrapper, canonical worktree and native profile. Missing, unreadable or
  ambiguous lookup evidence blocks the required resume before the turn starts.
  Use the CLI metadata path and keep transcripts in the native store.
- Validate session IDs on recognized JSONL events and synchronously report the
  first valid ID through the controller observer for durable recording. Repeated
  matching IDs are valid. Conflicting IDs, a mismatch with the requested resume
  ID or missing required session evidence fail the protocol. Cancel through the
  runner if observer persistence fails. Keep session evidence scoped to the run,
  task, purpose, canonical worktree, launch identity, version and native store.
- Drain stdout and stderr independently. Bound JSONL lines to 256 KiB and
  parsed output to 32 MiB per invocation. Tolerate bounded non-JSON wrapper
  diagnostics, ignore unknown well-formed events and fail malformed JSON-looking
  lines, partial terminal frames and output-limit violations. Give recognized
  terminal errors precedence and return typed outcomes with exit and cleanup
  evidence. Classify permission and provider errors from reliable evidence.
- Require zero exit, confirmed managed cleanup and matching session evidence
  before using the last assistant text as the final developer envelope. Validate
  its size, version, fields, exact task and operation IDs, and `ready` or
  `blocked` semantics. Only a valid `ready` result permits the controller to
  proceed to candidate sealing and verification. Use pinned-version evidence
  for native event shape and final extraction. See the [developer envelope](AGENT_PROTOCOL.md#developer-final-envelope).
- Normalize evidenced per-step usage and deduplicate by session and part when
  supported by fixtures. Carry partial or unknown usage when coverage is
  incomplete, including a missing usage-only tail after a valid envelope. See
  the [usage and errors contract](AGENT_PROTOCOL.md#usage-and-errors).

## Controller integration boundary

Keep invocation state, stream buffers and session observations local to each
operation. The controller remains the sole workflow and snapshot writer. It
owns DAG admission, paid reservations, deadlines, retries, holds and durable
transitions. Probes consume elapsed execution allowance without a paid
reservation. Propagate cancellation and cleanup proof so uncertainty retains
the execution fence.

Preserve fully sequential execution at the default developer limit of one.
Under approved concurrency, the controller bounds independent developer work
and may overlap it with a review on another task through its single shared
technical-lead slot. Preserve the deterministic integration lane and paid-work
drain before mandatory verification. Keep this slice on fake executables.
MVP-12 owns supervised single-task native harness wiring and the separately
authorized smoke experiment.

## Acceptance evidence

- `TestOpenCodeAdapter` uses recorded or labeled synthetic protocol fixtures
  and fake executables. Cover wrapper echo, explicit argv and child environment,
  metacharacters, fresh initial and correction turns, and a configured resume
  after exact session lookup under the same profile. Show an absent ID prevents
  a paid launch. Cover conflicting or mismatched IDs, observer failure,
  permission and nonzero outcomes, malformed or oversized events, and a missing
  usage tail. Exercise per-operation isolation with independent fake turns and
  verify cancellation and cleanup evidence through the managed runner.
- Run `go test ./... -run TestOpenCodeAdapter` and record the targeted results.
