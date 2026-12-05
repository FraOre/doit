# CLI and configuration v1

The CLI operates on a local Git repository on macOS or Linux. The initial
release checks native capabilities against the experimentally verified baseline
in [Agent protocol](AGENT_PROTOCOL.md). A run owns a private Git store, state and
local checkpoints. Run start and resume are foreground commands suitable for a
user-managed terminal multiplexer. Multi-task scheduling and concurrency follow
[ADR 0004](adr/0004-bounded-dag-scheduling-and-integration.md).

## Commands

```text
doit [--state-dir DIR] init [--repo DIR] [--config FILE]
doit [--state-dir DIR] validate --plan FILE [--repo DIR] [--config FILE] [--base REV] [--json]
doit [--state-dir DIR] start --plan FILE --approve DIGEST [--repo DIR] [--config FILE] [--base REV]
doit [--state-dir DIR] status RUN_ID [--json]
doit [--state-dir DIR] logs RUN_ID [--task ID] [--follow] [--json]
doit [--state-dir DIR] pause RUN_ID
doit [--state-dir DIR] resume RUN_ID [--recover retry|block]
doit [--state-dir DIR] stop RUN_ID
doit [--state-dir DIR] report RUN_ID [--json]
doit version
doit help [COMMAND]
```

| Command | Behavior |
| --- | --- |
| `init` | Create a private config template at the explicit path or `doit.local.json` in the source root. Refuse an existing file. Warn if its location is tracked or unignored before writing there. |
| `validate` | Strictly validate inputs, resolve tool paths and the source commit, run read-only Git compatibility checks, and print approval inputs and digest. Zero inference and no workspace creation. |
| `start` | Revalidate inputs against the supplied digest, acquire the writer lock, durably create the run, print its ID, then start execution. Check required native capabilities before the first paid launch and warn on unknown versions. Print the result and approved ref on return. |
| `status` | Read a consistent state snapshot with run status, active tasks/phases, blocked and waiting reasons and approved tip. An inactive writer with a persisted running state is reported as interrupted. |
| `logs` | Read and optionally follow normalized events. Stop following when the writer goes away or the run quiesces. `--task` filters task events. An interrupted partial last log record is skipped and reported. |
| `pause` | Request a pause at the next durable phase boundary. While a verification command, tool or agent is active, its configured deadline still applies. A successful command means the request was queued. Use status to see when it takes effect. |
| `resume` | Reload the approved inputs and continue a paused or interrupted run after reconciliation. Refuse active, completed, failed or stopped runs. Recovery flag behavior is defined below. |
| `stop` | For an active run, request cancellation of every active managed phase and transition to stopped after all cleanup is confirmed. For a quiescent paused or created run with known safe state, lock and record stopped locally. If effects are uncertain, record a stop request but retain the hold until the operator reconciles it. |
| `report` | Render run and per-task outcomes, gate results, review findings, technical decisions, active and elapsed time, usage and checkpoint information from durable data. Concurrent work contributes once to run active and elapsed time. |

`--repo` defaults to the working directory. Resolve its canonical Git root.
`--base` defaults to the current checked-out commit. Resolve the supplied
revision to a full commit object ID without contacting a remote. The config
defaults to `<repo>/doit.local.json`. Resolve explicit paths relative to the
invoking directory. Require an absolute local `--state-dir` outside the source
and task repositories. The default is `doit` under the user's OS cache-independent
config directory. A run uses the same canonical paths after resume. IDs are
generated from 128 random bits encoded as lowercase hex. Status, logs and
report take the exact ID returned by start.

## Approval inputs

Use SHA-256 over this versioned sequence of UTF-8 fields separated by NUL, with
a final NUL. The hex digest is lowercase.

```text
doit-approval-v1
canonical source Git root
full base commit object ID
SHA-256 of exact plan bytes
canonical config file path
SHA-256 of exact config bytes
canonical state root
resolved Git executable path and SHA-256 of its file, as distinct fields
resolved OpenCode entry executable path and SHA-256 of its file, as distinct fields
resolved Codex entry executable path and SHA-256 of its file, as distinct fields
resolved verification executables in task and command order, each as path and SHA-256 fields
```

The display prints the input fingerprints and digest without environment
values. The run snapshot keeps approved plan bytes, file fingerprints, base,
normalized configuration and resolved executable paths. The original config
file and executable identities must match on resume. Recheck the approved
entry executable fingerprint before use. The operator keeps
wrapper internals, tooling behind the configured entrypoints, native
configuration, credential stores and profile permissions under their control.
For explicitly named environment variables, values are resolved when the
child is created; their content is neither an approval token nor copied into
state. The canonical native home/store selectors are checked across resume.

## Configuration example

```json
{
  "version": 1,
  "developer": {
    "argv": ["/absolute/path/to/opencode-wrapper", "--profile", "work"],
    "cli_args": ["--agent", "build"],
    "model": "provider/model",
    "reasoning": "",
    "inherit_env": ["XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME", "XDG_CACHE_HOME"],
    "env": {"WRAPPER_MODE": "batch"}
  },
  "reviewer": {
    "argv": ["codex"],
    "cli_args": [],
    "model": "gpt-6.2-sol",
    "reasoning": "medium",
    "inherit_env": ["CODEX_HOME"],
    "env": {}
  },
  "verification": {
    "inherit_env": [],
    "env": {}
  },
  "limits": {
    "concurrent_developers": 1,
    "development_attempts": 3,
    "technical_lead_corrections": 2,
    "review_cycles": 2,
    "agent_timeout": "20m",
    "verification_timeout": "5m",
    "task_timeout": "60m",
    "run_timeout": "6h",
    "developer_invocations": 30,
    "reviewer_invocations": 15,
    "developer_tokens": null,
    "reviewer_tokens": null
  },
  "sessions": {
    "developer": "fresh",
    "review": "reuse",
    "lead_implementation": "fresh"
  }
}
```

- The top-level required fields are `version`, `developer` and `reviewer`.
  `version` is exactly 1. Agent `argv` and `model` are required. The model
  identifier is the operator's native CLI value. Replace the developer model
  placeholder with the installed Muse Spark 1.3 Contributor identifier when
  using that profile. Omitted or empty reasoning uses the native default.
  The remaining agent and verification fields default to an empty value of
  their declared type. Limit fields default individually to the example
  values. No parser depends on a provider model name.
- Agent `argv[0]` is an absolute executable or a basename resolved once from
  the operator PATH. The remaining elements are literal entrypoint arguments
  placed before generated native args. This supports an executable wrapper,
  a fixed interpreter plus script, or a program with explicit arguments.
  `cli_args` follows a small adapter-specific flag allowlist. It must not
  override the prompt, workspace, protocol, sandbox or process isolation.
- Build each child environment from `PATH`, `HOME`, `TMPDIR` when valid,
  `LANG`, `LC_ALL` and the explicitly requested names for that child.
  Then apply only its `env` overrides. Reject relative or empty PATH
  components, invalid keys and NUL values. Resolve overridden PATH for that
  child only. `env` is for nonsecret literals. Existing native login or
  explicit environment inheritance provides secret values. Agent environment
  changes never reach Git helpers, verification or the other role.
- `concurrent_developers` defaults to 1 and accepts integers from 1 to 64;
  1 makes task execution fully sequential. Higher approved values bound
  independent developer tasks. The technical lead has one slot shared by
  review and lead implementation. A review may overlap a developer on an
  independent task.
- Durations use positive Go duration strings. Limit active task and run
  duration to 24 hours and seven days, respectively. An agent or gate
  subprocess uses the shortest applicable phase, command, and remaining
  active task and run limit. Intentional pauses, including quota pauses,
  consume neither active budget. A pause request leaves the deadline of an
  in-flight subprocess in force. Allow 1–100 task attempt or
  cycle reservations, 1–10,000 invocations per role, and positive 64-bit token
  limits or null. Unknown/duplicate keys, trailing content, wrong JSON types,
  invalid UTF-8 and unexpected nulls are errors. Maximum config size is
  256 KiB. CLI options select inputs and do not silently override run limits.

On reaching the durable evidence bound, the controller finishes owned
operations, records the hold, and pauses before a new launch. A clean
three-way integration requires the approved Git executable to support
`merge-tree --write-tree`.

### MVP-06 correction limits

MVP-06 uses the existing `development_attempts` limit for initial
implementation plus ordinary corrections. The default of three permits
two ordinary corrections. MVP-06 adds `technical_lead_corrections` to
the approved limits with a default of two. Lead correction turns share the
existing `reviewer_invocations` and `reviewer_tokens` limits with review.
The `review_cycles` limit still caps review requests. Its default can
exhaust before all correction cycles are used. Operators exercising the
full path need enough budget for independent review after corrections.

### MVP-06 session policies

The optional `sessions` object selects `fresh` or `reuse` by invocation
purpose. Developer turns default to fresh sessions, including corrections.
Technical lead review defaults to task-local reuse, including a separate
review context after takeover. Lead implementation defaults to fresh. Implementation and
review sessions are separate even after a policy override. Session policy
is part of the approval inputs and applies across interruption and resume.

The MVP-06 simulated developer receives a typed request with the approved
task, session selection and any complete correction handoff or bounded
gate diagnostics. Git process identity and cleanup are recorded per
subprocess under the workspace or publication operation. The paid review
result is durable before Git verifies the review checkout. Only a verdict
with a passing checkout check can authorize a correction or publication.

## Controls, state and exit status

State snapshots are read without taking the writer lock. Controls are
one-shot requests bound to the active controller generation. Persist them
atomically. Stop wins over pause. Ctrl-C and SIGTERM initiate managed
cancellation and a recoverable pause when cleanup is established.

When process cleanup is uncertain, the durable cleanup detail records the
last process-group probe outcome and a best-effort snapshot of up to four
group members. Each entry includes PID, parent PID, process state, UTC start
time and executable basename. The snapshot is read-only and has a separate
diagnostic budget. Its results cannot confirm cleanup or release the fence.

`resume --recover retry` and `resume --recover block` attest that the operator
has resolved possible child processes and external effects. Retry uses only
the remaining limits and restarts the task at a safe gate. Block preserves its
workspace and allows independent work if there is no shared integrity fault.
A recovery pass reconciles all sequence-addressed operations in order; an
unresolved shared process or Git/state integrity fault retains the run-wide
launch fence.
A queued stop takes precedence. Recovery can record stopped without reopening
the original config and executables when the operator has reconciled child
processes and the local state can be read safely. A missing native session
blocks the task when the approved policy requires reuse. A new approved run
is the MVP path to start that work with a fresh context. Provider or budget
pauses follow the rules in the
[workflow contract](IMPLEMENTATION_PLAN.md#execution-contract).

### Logs and event stream

Each run owns an append-only, owner-only `events.jsonl` file in its run
directory. The snapshot, operation result artifacts and publication
transaction stay authoritative; events are a normalized projection emitted
through the writer path. The writer holds the state-root lock while
appending one JSON object per line terminated by newline, then fsyncs.
Kinds are `run`, `task` and `operation`. Each record carries `version: 1`,
`seq` (monotonic per run starting at 1), RFC 3339 UTC `time`, `run_id`,
`task_id` (empty for run-level events), `operation_id` (`op-000000` form or
empty), `kind`, `reason_code` and bounded sanitized `detail` (at most 1024
bytes, single line, control characters replaced). Detail never carries
prompts, environment values, provider transcripts, auth data, session
identifiers, process identities or workspace paths; when safe redaction is
unavailable the writer emits a normalized reason code with an empty detail.
A crash may leave a partial trailing record without its newline. Readers
skip it, still print the complete prefix, and report the skip on stderr
without touching JSON stdout. A resumed writer truncates a partial tail
before appending and derives the next sequence from the durable prefix, so
it never appends onto a fragment or replays a sequence misleadingly.
`logs` is read-only and scoped to the run: it never takes the writer lock
and never mutates state. `--task` keeps only matching `task_id` events in
both modes. `--follow` prints new complete records and exits when the
writer goes away or the run quiesces (`paused`, terminal statuses),
including before a later run reuses the same state root. Runs predating
event logging have no stream and are reported explicitly on stderr with an
empty stdout. Reader resource use is bounded: oversized files, lines and
histories fail closed.

| Exit | Meaning |
| --- | --- |
| `0` | Command succeeded, or execution completed with all tasks approved. |
| `1` | Internal, storage or integrity failure. Inspect diagnostics and state. |
| `2` | Invalid arguments, approval mismatch or validation failure. |
| `3` | Run completed with blocked and possibly dependency-waiting tasks. |
| `4` | Run paused or requires recovery. |
| `5` | Run stopped. |
| `6` | Conflicting live writer or inapplicable control/resume request. |

Errors go to stderr with an operation and stable reason code. In JSON, the
top-level object has `version: 1` and command-specific fields. Use null for
unavailable observations, RFC 3339 UTC timestamps and integer milliseconds
for durations. Order task arrays by the approved plan and event arrays by
operation sequence. Keep stdout machine-readable in JSON mode.

| Output | Core JSON fields in addition to `version` |
| --- | --- |
| `validate` | `approval_digest`, `plan_sha256`, `config_sha256`, `base_commit`, `task_order`; optional `warnings` when configured limits may prevent review-driven lead takeover |
| `status` | `run_id`, `status`, `active_tasks`, `reason_code`, `approved_commit`, `tasks`, per-role `usage`, `usage_scope_count`, `usage_baseline_count`, `turn_evidence_count`, `quota_observation_count`, `quota_hold` |
| `logs` | One JSON record per line with `seq`, `time`, `run_id`, `task_id`, `operation_id`, `kind`, `reason_code` and bounded `detail`. |
| `report` | Status fields plus `base_commit`, `private_git_path`, `approved_ref`, `as_of`, `active_ms`, `elapsed_ms`, `active_process_ms` and role-keyed `usage`. Its task entries include gate and review histories, decisions, workspace path, remembered parent, integrated checkpoint ID, active duration and shared-resource wait reason. |

`active_ms` is measured active controller wall time through the durable
snapshot, counted once even when operations overlap. Per-task active duration
counts its own working phases and excludes waits for shared lead or
integration resources. `active_process_ms` sums only evidenced developer,
review and verification subprocess durations; it excludes native preflight,
publication and recovered task-active measurements. A persisted process PID
and process group ID must back each summed duration. It can exceed `active_ms`
when work overlaps. If process timing evidence is incomplete, expose the
measured partial total with `active_process_time_incomplete`; use null when no
process measurement is available. `elapsed_ms` includes pauses and runs from
workflow start to completion, stop, failure, or the `as_of` time for a
nonterminal run.
Use one UTC clock sample per nonterminal report. Apply the same definitions
to tasks from first activation and use null for timing on tasks that have
never started. When recovery has incomplete active timing, set
`active_time_incomplete` and report any conservative enforcement debit
as `uncertain_budget_ms`, separately from measured time.

Status and reports mask session identifiers and omit raw prompts, process
environments and auth data. Report redacts known persisted session identifiers
and explicitly selected environment values from rendered free-form excerpts
before truncation. Status exposes aggregate input/output totals and
unknown counts by role. Its usage scope, baseline, turn evidence, and quota
fields are counts that do not return provider scope, model, or session
identifiers. An incomplete role meter is partial or unknown and pauses before
another paid turn when its configured token limit applies. Stable reason codes
include `approval_mismatch`, `workspace_drift`, `verification_failed`, `invalid_verdict`,
`session_unverified`, `native_incompatible`, `process_uncertain`, `quota_limited`,
`usage_incomplete` and `limit_reached`. Reports name the approved ref and
exact commit, plus the blocked task paths. The owner can inspect or fetch the
approved ref manually from the private repository.
