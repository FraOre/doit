# MVP architectural review

The approved direction is feasible for a trusted local repository. The smallest
useful release is a single Go process that runs one native agent at a time,
verifies an immutable Git candidate, and advances an approved checkpoint from a
strict review verdict. Development and ordinary debugging go directly to
OpenCode. Codex joins after the verification gates pass and exits before the
next developer invocation.

The owner selected three policies for the plan. Each run uses a private Git
repository and local checkpoints, and the owner chooses when to import the
result. Unattended execution assumes trusted inputs under native agent
permissions. A crash with uncertain process or external effects pauses for
operator reconciliation. These decisions are recorded in
[ADR 0003](adr/0003-private-checkpoints-and-conservative-recovery.md).
The owner approved the architecture and plan and confirmed active time
budgets, capability-based native compatibility, an early supervised native
smoke, and standard Go subprocess primitives with minimal platform-specific
cleanup handling.

After MVP-05 acceptance, the owner approved the bounded lead takeover in
[ADR 0002](adr/0002-bounded-review-cycles.md). The lead reviews gated
developer candidates and takes over remaining mandatory corrections once
the ordinary budget is exhausted. Lead-authored candidates require
independent review. The updated policy defaults to fresh developer turns
with self-contained correction handoffs and a reused task-local review
session. The controller runs all mandatory gates after agent cleanup.
The evidence below records the original design review.

## Review basis

Reviewed the complete documentation at `469c9e9`, including README, AGENTS, CHANGELOG,
requirements, architecture, roadmap, ADRs 0001 and 0002, license, and runtime
ignore policy. The checkout contains the initial documentation and Git
metadata. The native CLI evidence below has three distinct sources.

| Capability | Evidence | Implementation consequence |
| --- | --- | --- |
| Codex fresh execution, JSONL, native thread ID and resume | Observed on macOS ARM64 with 0.172.0 in ADR 0001. Installed version and both help surfaces checked without inference. | Start with the evidenced invocation family and use the exact persisted ID. Keep a compatibility fixture for both fresh execution and resume. |
| Codex schema-constrained resumed review and read-only sandbox | ADR 0001 observed the resumed flags and an unsuccessful write into a temporary workspace. Help confirms the output flags, while resume uses configuration overrides for sandbox policy. | Apply read-only and no interactive approval on every turn. Independently validate the verdict and the candidate binding. The sandbox observation covers the tested write, and broader native tool access depends on the trusted profile. |
| Model and reasoning selection | ADR 0001 observed accepted overrides, and OpenCode used Muse Spark 1.3 Contributor. Installed help exposes Codex model/config flags and OpenCode `provider/model#variant`. | Record requested options and version. Effective reasoning and availability of any particular provider alias require separate evidence. |
| OpenCode standalone, JSONL, wrappers and resume | Observed on macOS ARM64 with 2.4.3. Installed help confirms standalone mode, model/variant, and explicit session ID. It also says a missing ID may create a session. | Use the same execution profile and project path, and positively find the existing session in the local CLI listing before sending a resume turn. A matching returned ID on its own is insufficient. |
| Process cleanup | ADR 0001 found no attributable leftover process after ordinary completion. | Require group cleanup evidence on every phase. Add subprocess tests for timeouts, ignored signals, descendant-held pipes, and interrupted controllers on both target platforms. |
| Usage and quota | ADR 0001 distinguished request, turn and cumulative session counters, and observed quota fields in Codex local logs. Upstream OpenCode issue reports missing final per-step usage events. | Normalize by evidenced counter scope, report coverage and freshness, and enforce hard invocation caps. Treat incomplete measurements explicitly. Avoid private database scraping as a runtime dependency. |
| Long-running runs and cross-platform behavior | ADR 0001 lists reliability, cleanup, exact quotas and compatibility as open. | Use fault injection and native-free cross-platform CI. Separate release smoke and measurement from routine checks. |

[ADR 0001](adr/0001-native-deterministic-orchestration.md) ·
[Codex non-interactive mode](https://learn.chatgpt.com/docs/non-interactive-mode) ·
[Codex CLI reference](https://learn.chatgpt.com/docs/developer-commands?surface=cli) ·
[OpenCode CLI commands](https://opencode.ai/docs/cli/commands/) ·
[OpenCode usage event report](https://github.com/anomalyco/opencode/issues/53207)

No paid agent experiment was repeated. CLI help checks establish accepted
syntax on the installed builds. Provider billing, the effective reasoning
selected by a profile, and failure event semantics still require evidence.
Fixtures should label recorded observations and explicitly synthetic cases.

## Findings

| Priority | Finding in the original specification | Resolution in the approved design |
| --- | --- | --- |
| Blocking | Requirements §11 makes worktrees configurable while requirements §§7 and 12 expect safe continuation after a block. Architecture §4.9 leaves checkpoint publication and the inheritance of approved changes unspecified. | Mandate private per-run Git isolation in v1. Start each task from the current approved tip. Publish one exact verified candidate to the private approved branch. Preserve blocked work separately. |
| Blocking | Sequential CLI commands do not rule out background agents, orphaned descendants, or a stale writer after a crash. README's planned pause/stop commands lack coordination semantics. | Explicit private agent modes, bounded process groups, a single local writer, a launch intent before spawn, and an operator hold when agent absence or effects are uncertain. |
| Blocking | Requirements §§5–6 give reviews approval authority, but verification and review can see different bytes and the verdict has no candidate identity. | Use a sealed candidate commit and fresh checkouts. Bind the verdict to task, operation and commit. Publish the exact commit only after checkouts and state still satisfy the approval invariants. |
| Blocking | Architecture §§4.10 and 9 specify atomic state and reconciliation without explaining how to handle a Git ref update between snapshot writes. | Record compare-and-swap intent with old and new object IDs. A restart can distinguish an unapplied checkpoint, an applied checkpoint, and a foreign ref value. |
| Blocking | Requirements §§7 and 10 describe limits but omit reservation at launch, malformed result treatment, global versus task exhaustion, and unknown usage. | Count reservations before spawn and enforce each subprocess deadline. Persist active budgets across resume and exclude intentional pauses. Suspend shared provider failures and bound every retry. |
| Blocking | The CLI can run locally approved commands using mutable wrappers and profiles. A worktree shares Git metadata with its parent repository and cannot contain arbitrary code or permission changes. | Use a private Git store, trusted commands/profiles, per-child environment, owner-authorized exact inputs, and explicit native sandbox settings. Repository code still runs with the operator's ambient privileges. |
| Blocking | Requirements §9 promises resume without replaying approved tasks. Native session IDs alone provide neither verified continuity nor protection against a different local profile or mutable working directory. | Scope sessions by run, task and role. Check profile identity, same role path and exact session ID. Persist the ID on first observation. Pause or block rather than silently buying a new context. |
| Blocking | Roadmap places persistence after multi-task execution. That permits an early interface to publish or entrust real side effects before there is an intent record. | Put durable intent, private workspaces and safe checkpoint promotion into the first fake-agent slice. Use a disposable repository for the supervised native experiment. Add recovery controls and validate workspace safety before enabling unattended native execution. |
| Improvement | The lead's responsibility for clarifications could imply an automatic planning turn before every development turn, and a session shared across tasks can accumulate unrelated history. | The approved task supplies instructions. Scope native sessions to the task and pass only bounded, relevant evidence. A genuine plan-level ambiguity becomes a human blocker. |
| Improvement | A malformed output line, pipes held by a descendant, a credential prompt, unavailable quota, or a failed verification could otherwise stall progress indefinitely. | Set hard deadlines, cap payloads, validate terminal events, use noninteractive permissions, fail closed for uncertainty, and surface terminal reasons without model calls. |

## Documented decisions

- The requirements and architecture define private checkpoint isolation,
  active time budgets and the sequence of native validation and recovery.
  The plan and CLI contracts define approval of exact run inputs, ongoing
  deadlines and reporting.
- The roadmap follows the four implementation milestones. README and
  CHANGELOG describe implementation capabilities as they ship. The ADRs
  retain their historical evidence and record the approved policies.

## Cost, safety, and release risks

- **Unexpected native CLI behavior.** Standalone or no-daemon flags, output
  variants, local session layouts, hooks, plugins and permissions can change.
  Use the documented versions as the verified baseline. Unknown versions
  warn. Adapter checks reject missing required capabilities and stop on
  incompatible required protocol behavior. Use fixtures and a narrow opt-in
  smoke test when integration evidence is needed.
- **Unreliable budgets.** One turn can perform several provider requests and
  exceed a measured threshold before telemetry arrives. Invocation reservations
  and time limits give predictable local cutoffs. A quota pause consumes no
  active time budget. Report reset timestamps as observations.
- **Prompt injection and private data.** Task instructions are owner-approved.
  Diffs, tests, command output and agent messages enter prompts as bounded,
  labelled data. A tool-enabled agent can still be influenced by repository
  content. The operator controls the profile, repository trust and native
  permissions. Avoid signing keys, deployment credentials,
  unchecked hooks or permission bypasses in unattended profiles. Only normalized
  fields are persisted by default, and native agent sessions stay in their
  configured local stores.
- **Workspace fidelity.** Generated files from development and verification
  are separated from review. This costs local Git worktree I/O but avoids
  passing tests that depend on ignored developer-only artifacts. The initial
  compatibility target is a complete local Git repository on a local disk.
- **Scope pressure.** The state machine, one filesystem writer and bounded
  subprocesses cover the approved lifecycle. A daemon, workflow service,
  database, parallel workers, semantic convergence and adaptive model
  selection would increase integration cost for this first slice.

## Approved delivery order

First prove one fake-agent task through implementation, verification, rejected
review, bounded corrections, lead takeover, and independent private approval.
Connect both native adapters and add
the supervised disposable smoke as soon as that path is available. Then
prove dependency ordering, blocked branch isolation and controlled recovery
before enabling public unattended native execution. Finish usage, reporting
and the release checks before dogfooding. The tasks and commands are in the
[implementation plan](IMPLEMENTATION_PLAN.md).
