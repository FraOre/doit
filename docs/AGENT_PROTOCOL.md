# Agent protocol v1

The orchestrator owns scheduling, retries and approval. Adapters translate one
role-specific request, execute it through the managed runner and return typed
observations. Codex CLI 0.172.0 and OpenCode CLI 2.4.3 are the experimentally
verified baseline from the macOS ARM64 experiments in ADR 0001. Native
capability and protocol checks determine whether other versions can be used.
Linux behavior is part of the compatibility gate.

## Adapter boundary

A narrow Go interface has one operation, `Run(ctx, request, observe) -> result`.
Both adapters use the same process runner. The request contains role, run ID,
task ID, operation ID, purpose, workspace path, previous session reference,
immutable candidate ID for review, bounded prompt data, and deadline. Adapter
configuration supplies the approved argv prefix, extras, model, reasoning and
child environment. The synchronous observer records the first trustworthy
session ID during the stream. If persistence fails, cancel the process and
classify the result accordingly.

Return the exit status and cleanup proof, terminal protocol outcome, session
reference, bounded structured payload, typed error, and normalized usage
observations. The caller treats invalid typed combinations as a protocol
error. Native event names stay in adapter code. Health checks and session
metadata lookups are bounded managed subprocesses with zero inference.

## Compatibility checks

- On start and resume before the first paid launch, use bounded version and
  help probes through each configured entrypoint. Check required options
  where the native help exposes them. For Codex this includes no-daemon
  mode, fresh and resumed JSONL, schema and final-file output, and a way to
  set the fixed read-only noninteractive policy. For OpenCode it includes
  standalone mode, JSONL, explicit model and session selection, and a local
  JSON session listing. Keep the checks in the two adapters.
- An unknown or unparseable version reports an explicit warning. Continue
  only if the required launch capabilities can be established. If a
  mandatory capability is missing or cannot be established, fail preflight
  before inference. The adapter still checks the required runtime evidence
  on every invocation, including managed cleanup, session identity and
  terminal event shape. No paid call is used as a preflight probe.
- An incompatible native transport or required protocol stops the run before
  another agent launches. For example, a conflicting session identity or a
  stream that lacks required native evidence cannot proceed to review or
  approval. An established native protocol that carries invalid model
  payload follows the ordinary bounded retry rules. Record the observed
  CLI version and compatibility result for diagnostics.

## Invocation

The argv examples show placement. Bracketed values are optional. Place
configured wrapper arguments ahead of native arguments. Run from the
canonical task worktree using the subprocess working directory.

```text
codex --no-daemon exec
  -c sandbox_mode='"read-only"' -c approval_policy='"never"'
  [ -c model_reasoning_effort='"EFFORT"' ] --model MODEL
  --json --output-schema SCHEMA --output-last-message FINAL -

codex --no-daemon exec resume SESSION_ID
  -c sandbox_mode='"read-only"' -c approval_policy='"never"'
  [ -c model_reasoning_effort='"EFFORT"' ] --model MODEL
  --json --output-schema SCHEMA --output-last-message FINAL -

opencode run --standalone --format json --model PROVIDER/MODEL[#VARIANT]
  [ --session SESSION_ID ] [ --agent NAME ] -- PROMPT
```

- Codex reads the prompt from stdin. Each `-c` value is a single argv
  element with a properly escaped TOML string value. Use the same sandbox
  overrides for fresh and resumed turns. `--strict-config` is the allowed
  optional Codex CLI argument. Add it before the prompt. No Git-check
  exemption is needed in the managed worktree. Allocate the schema and
  output file path under the operation's private directory, outside the
  workspace. Path identity, permission and size checks apply when reading
  `FINAL`. Read it after confirmed process completion.
- OpenCode accepts a configured reasoning variant through the native
  `provider/model#variant` form. Reject a model that embeds a variant and also
  sets reasoning. OpenCode CLI extras allow `--agent NAME`,
  `--title TITLE` and `--archived` at most once each. Pass the prompt as
  one bounded UTF-8 argument, with no stdin and no shell interpolation.
  The wrapper must forward options and exit status, preserve the native
  event stream, and keep the private server and child processes in the
  managed group. Check end-of-options handling with an inference-free local
  probe or a pinned upstream CLI parser fixture before release.
- Apply native noninteractive permissions. OpenCode's operator-approved
  profile supplies the required narrow tool permissions. Permission requests
  are surfaced as errors or bounded by the deadline. Skip automatic
  permission grants, shared daemons, remote mode, automatic worktree flags
  and latest-session shortcuts. The profile must refrain from launching
  untracked agent or model work through native tools, including background
  agents, MCP servers that perform model calls, and OpenCode subagents.

[Codex non-interactive use](https://learn.chatgpt.com/docs/non-interactive-mode) ·
[Codex CLI reference](https://learn.chatgpt.com/docs/developer-commands?surface=cli) ·
[OpenCode CLI](https://opencode.ai/docs/cli/commands/) ·
[OpenCode models and variants](https://opencode.ai/docs/models/) ·
[OpenCode permissions](https://opencode.ai/docs/permissions/)

## Native session lifecycle

- Scope sessions to the run, task and purpose. By default, every developer
  invocation starts a fresh native session without a resume ID, including
  corrections. Technical lead review starts fresh for the task and reuses
  that task-local read-only session across review cycles. When the lead
  implements, use a separate implementation session with narrowly scoped
  write access. Final review after takeover uses a review session that took
  no part in implementation.
- Keep fresh versus reuse policy operator-configurable in approved inputs.
  The selected policy controls launch. The implementation checkout retains
  unfinished work across invocations. The review path remains stable and is
  re-created from each candidate after the prior invocation has settled.
  Record the native ID for each invocation, with its role, task, purpose,
  canonical project path, adapter version, launch identity and native
  store selectors. Keep transcripts in their existing native stores.
- A new native ID is recorded as soon as the adapter validates a recognized
  session event. Repeated identical IDs are harmless. Conflicting IDs or
  a returned ID mismatching the explicit resumed ID invalidate the result.
  Codex requires the expected `thread.started` confirmation on the supported
  invocation path. OpenCode uses the validated top-level session ID from
  `run --format json` events. Persist evidence before the controller
  advances.
- OpenCode 2.4.3 help allows the supplied ID to be created if absent. Before
  each resume, require a positive match from
  `opencode --standalone session list --format json --max-count 100` at the
  same project path and native profile. The absence of a match means
  continuity could not be established, including when a session falls
  outside the listing. The same operator profile must remain stable during
  the metadata check and invocation.
- When the approved policy requires resume, a missing, unreadable or
  unverifiable session blocks the task with a specific reason. An operator
  can restore the store/profile before an applicable unfinished recovery or
  start a new approved run from a chosen checkpoint. Use the same identity
  and continuity checks on a configured resume as on the default review
  path.

## Prompts and stream handling

- Each developer turn carries the approved task context needed for that
  invocation. A correction carries the self-contained review handoff, or
  the failed gate command and bounded diagnostics when a gate failed before
  review. The handoff and approved inputs must suffice for a fresh session.
  Developers run the minimum targeted tests needed to implement and
  validate changes. The controller runs full gates after agent cleanup.
  Independent reviewers may run targeted diagnostic tests within the review
  checkout's isolation and integrity constraints. Review carries the task,
  previous approved commit, candidate ID, gate evidence and
  relevant prior findings. The reviewer can inspect the candidate and Git
  diff locally. A prompt has a 16 KiB UTF-8 ceiling including envelope and
  evidence. Preserve identity, approved requirements and blocking actions
  first. Bound evidence at UTF-8 boundaries and signal truncation. An
  oversized required envelope is an input/protocol failure.
- Drain stdout and stderr independently. Bound a JSONL line to 256 KiB and
  total parsed output to 32 MiB per invocation. Close or discard safely at
  the cap while cancelling the managed group. A partial terminal frame or
  invalid JSON-looking OpenCode line is a transport error. For OpenCode
  tolerate bounded non-JSON wrapper banners; for Codex use strict JSONL.
  Ignore unknown well-formed event types after bounds checks, while treating
  missing required evidence, conflicting identities and recognized errors
  as failures. Diagnostic text cannot set a workflow outcome or issue a
  command.
- Require successful process exit, successful managed cleanup, matching
  session and terminal protocol evidence. Codex requires `turn.completed`
  and a valid final file. A recognized terminal error takes precedence.
  OpenCode v2.4.3 uses zero exit, session-bearing events and a valid last
assistant text envelope. Assemble fragments only when the stream identifies
the same logical text part. If a projected final fragment could be a suffix
of a live part and their identities cannot be matched, fail the protocol.
A missing usage-only event does not invalidate
  the envelope. Confirm exact event shape and final extraction against
  pinned-version evidence. Unit tests use labelled recorded or synthetic
  fixtures.

### Developer final envelope

```json
{
  "version": 1,
  "task_id": "inventory-list",
  "operation_id": "op-000003",
  "outcome": "ready",
  "summary": "Implemented list ordering and added empty inventory coverage.",
  "block_reason": ""
}
```

In the final assistant text event require exactly one JSON object. Require all
example keys, reject duplicates and unknown keys, and bind both IDs. Outcome
is `ready` or `blocked`. Require a nonblank summary. `blocked` requires a
specific owner-level impediment in `block_reason`; `ready` requires it to be
empty. The prompt directs ordinary debugging back to the developer. `ready`
permits candidate sealing and verification. It confers no approval. As for
review, limit the entire object to 16 KiB.

## Review verdict JSON Schema

Embed this structural schema with the implementation and pass it to Codex.
The application also validates it locally with a strict typed decoder and
semantic checks. The provider-facing schema uses a small common subset.

```json
{
  "type": "object",
  "additionalProperties": false,
  "properties": {
    "version": {"type": "integer", "enum": [1]},
    "task_id": {"type": "string"},
    "operation_id": {"type": "string"},
    "candidate_commit": {"type": "string"},
    "verdict": {"type": "string", "enum": ["approved", "changes_requested", "blocked"]},
    "summary": {"type": "string"},
    "block_reason": {"type": "string"},
    "findings": {
      "type": "array",
      "items": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "id": {"type": "string"},
          "severity": {"type": "string", "enum": ["blocking", "improvement", "suggestion"]},
          "criterion": {"type": "integer"},
          "evidence": {"type": "string"},
          "action": {"type": "string"}
        },
        "required": ["id", "severity", "criterion", "evidence", "action"]
      }
    },
    "decisions": {"type": "array", "items": {"type": "string"}},
    "correction_handoff": {
      "type": "object",
      "additionalProperties": false,
      "properties": {
        "defects": {"type": "string"},
        "affected_files": {"type": "string"},
        "recommended_fixes": {"type": "string"},
        "preservation_constraints": {"type": "string"},
        "acceptance_criteria": {"type": "string"},
        "regression_tests": {"type": "string"}
      },
      "required": [
        "defects", "affected_files", "recommended_fixes",
        "preservation_constraints", "acceptance_criteria", "regression_tests"
      ]
    }
  },
  "required": [
    "version", "task_id", "operation_id", "candidate_commit", "verdict",
    "summary", "block_reason", "findings", "decisions", "correction_handoff"
  ]
}
```

| Verdict | Additional validation |
| --- | --- |
| `approved` | Zero blocking findings and empty handoff fields. Any supplied block reason is discarded. |
| `changes_requested` | At least one blocking finding with concrete evidence and actionable correction, and all six handoff fields nonblank. Any supplied block reason is discarded. |
| `blocked` | A nonblank owner-level or external impediment in block reason and empty handoff fields. Brief findings can supplement it. |

`block_reason` affects workflow only for `blocked`. The review prompt asks for
an empty value on `approved` and `changes_requested`; the Codex adapter
normalizes a nonempty value on either verdict to empty so compatible models
do not spend another review turn on irrelevant explanatory text.

Bind exact task, operation and commit values to the active review intent.
Require a nonblank summary, stable unique finding IDs, nonblank evidence and
nonblank decisions. Allow up to 12 findings and 8 decisions. Limit each
evidence/action and the summary/reason to 1 KiB, and the complete object to
16 KiB. Criterion is a 1-based approved criterion index, or zero for an
approved task-level constraint or regression. Arrays may be empty when
consistent with the verdict. Reject duplicate keys, trailing values, nulls,
whitespace-only required strings and any invalid field types at every depth.
Optional findings are recorded but excluded from correction prompts.
Decisions are report data and never change approved inputs or gate rules.

The correction handoff must be concise and self-contained. Describe each
concrete blocking defect, affected repository-relative files, recommended
fixes, behavior and constraints to preserve, acceptance criteria for the
correction, and targeted regression tests. Limit each field to 1 KiB within
the existing verdict size limit. Persist the validated handoff as verdict
evidence before advancing. Preserve all required handoff fields in the
bounded correction prompt ahead of optional diagnostic excerpts. Treat an
absent or incomplete handoff as a malformed verdict under the existing
bounded review retry rules.

[JSON Schema core](https://json-schema.org/draft/2020-12/json-schema-core) ·
[JSON Schema validation vocabulary](https://json-schema.org/draft/2020-12/json-schema-validation)

## Usage and errors

- Separate invocation reservations from observed token use. Capture counter
  scope, session, event identity, input, output, cached input and reasoning
  where evidenced. Count the normalized chargeable metric as input plus
  output only where the adapter can map both reliably. Cached and reasoning
  token values are supplemental breakdowns. Document provider-specific
  coverage in fixtures.
- Codex cumulative session counters use successive nondecreasing values from
  the same scope and session. A new empty session starts with a zero
  baseline. A resumed session with a missing cursor yields unknown usage.
  Separately label observed deltas spanning interrupted invocations as
  unattributed. Deduplicate OpenCode per-step records by session and part
  identity when the event semantics are established. Missing, regressing
  or contradictory observations produce unknown or partial totals. Sum
  only disjoint usage measurements. A partial sum is a lower bound.
- Capture provider quota percentage, reset time, and observation time from
  documented or fixture-backed evidence when available. Rate limits or
  authentication errors classified by reliable native signals pause the
  workflow. Keep unknown diagnostics as local protocol or invocation errors.
  Private provider log or database parsing must not be required for workflow
  operation. Counters and reset times do not predict billing or unlock work
  on a timer.
- Never infer approval from exit code, prose, tool output, stderr, an older
  verdict file, or token events. The orchestrator owns the transition table
  and stable error codes.

[ADR 0001](adr/0001-native-deterministic-orchestration.md) ·
[OpenCode missing usage event report](https://github.com/anomalyco/opencode/issues/53207)
