# MVP implementation plan

Approved by the owner with the execution and validation adjustments below.
The owner decisions and their rationale are in the
[architectural review](ARCHITECTURAL_REVIEW.md). The authoritative v1
interfaces are the [plan format](PLAN_FORMAT.md), [CLI and configuration](CLI_SPECIFICATION.md)
and [agent protocol](AGENT_PROTOCOL.md).

The primary objective is unattended execution of an approved plan. See
[ADR 0002](adr/0002-bounded-review-cycles.md) for the correction policy.

## Execution contract

### Ordering and limits

The controller is the sole workflow writer. The scheduler walks stable
approved DAG order and selects pending tasks whose dependencies are approved.
`limits.concurrent_developers` defaults to 1, which makes the workflow fully
sequential. Larger approved values bound independent developer work. One
technical-lead slot is shared between review and lead implementation; it may
review one task while an independent developer works on another. Mandatory
verification and Git integration share one deterministic lane held from
candidate acceptance through any correction and re-verification. The run has
one linear approved Git tip. The orchestrator owns all launch decisions,
including a decision to skip a paid phase. Serialize orchestrator-owned
workspace Git operations, including worktree setup and cleanup, candidate
sealing, integration, and approved-ref compare-and-swap updates.
Grant the lane in stable approved DAG order among ready candidates and do not
let a later waiter overtake an earlier one.

Measure run and task execution budgets from monotonic active time. The run
clock starts when the controller enters `running` and counts concurrent work
once as elapsed wall time. Each task clock starts when the task activates and
counts only its own active phases; time waiting for a shared lead or
verification/integration lane is excluded.
Persist accumulated active durations at durable phase boundaries. Account for
work through the pause boundary before recording `paused`, and restart the
clocks only when execution resumes. Operator pauses, quota waits and time
spent between controllers consume no active budget.

Before each subprocess launch, clamp its timeout to the shortest applicable
command timeout, phase limit and remaining active task and run budgets.
The subprocess deadline stays in force after a pause request. At the
deadline, initiate cancellation immediately. Bounded cleanup has a separate
grace and must settle before another launch. A hard interruption can leave
the current segment unmeasured. Keep the last durable measured totals, mark
them incomplete and conservatively debit the unused part of the persisted
in-flight timeout allowance when actual duration cannot be established.
Use that debit only for enforcement and disclose it separately from measured
time. Time spent waiting for recovery stays outside both clocks. Report
measured active time and total elapsed wall-clock time, using UTC timestamps
for elapsed time. Wall-clock changes cannot reset active budgets.

Before any paid spawn, atomically persist intent and reserve a role
invocation and the applicable task counter. Initial implementation and
ordinary corrections consume developer attempts. Lead implementation
corrections consume a separate lead correction counter and the existing
technical lead invocation budget shared with review. Every review request,
including independent acceptance and malformed-output retries, consumes a
review cycle and a technical lead invocation. Count a reservation
conservatively across a crash or launch failure. Metadata lookups and gate
commands consume time but no paid reservation. After agent exit and
confirmed cleanup, the controller directly runs the entire ordered quality
gate suite for each new candidate with no LLM invocation active.
Stop at the first failed gate. If no configured limits
allow a path to completion, block before buying an additional turn.
Concurrent developer admission leaves capacity for the first review of
earlier unfinished tasks in acceptance order. These prospective claims do
not spend paid invocations. Reevaluate them when an earlier task settles.

Start with the configured economical developer. The default of three
development attempts allows one initial implementation and two ordinary
corrections. If mandatory defects remain when ordinary attempts run out,
switch once to direct implementation by the technical lead. Allow two
lead corrections by default and let the operator configure both limits.
Existing review, invocation, usage and duration limits may stop the path
earlier. Preserve the selected implementation role across interruptions.

A per-role invocation limit is hard at launch. Token limits are optional
post-observation limits. Before the next paid turn, pause if a configured
meter is exhausted or its consumption is incomplete or unknown after
activity. Distinguish zero activity and absent telemetry. Apply limits to the
same role across tasks and do not invent a free tier from cache metrics.
Manual resume can retry a transient quota/authentication pause within the
stored limits. Permanent run limits require a new approved run and do not
permit resume to reset counters. An invocation may exceed a token threshold
before reporting.

### Deterministic transitions

The task states are `pending`, `implementing`, `verifying`, `reviewing`,
`correcting`, `approved` and `blocked`. Use a typed action/phase reducer
with transition tests. A small operation intent represents workspace,
process, verification and publication progress within a phase.

| From | Condition | Next action |
| --- | --- | --- |
| pending | Next stable eligible task and remaining limits | Persist the task's remembered approved parent and workspace intent. Prepare workspace and enter implementing. |
| implementing / correcting | Implementer is ready, process cleanup was confirmed and worktree passes integrity checks | Seal against its remembered parent. Acquire the ordered integration lane, cleanly three-way integrate onto the newest approved tip, create a new anchor and enter verifying. |
| implementing / correcting | Safely settled command or process failure, or invalid implementation payload under an established native protocol | Apply the correction policy with compact diagnostics. Block if no path remains. |
| verifying | Entire suite passed on the integrated candidate and checkout is unchanged | Persist results and enter reviewing on that exact candidate. |
| verifying | A gate failed or timed out with process cleanup confirmed, or the scratch tree drifted | Apply the correction policy with the failure evidence when another correction and review are possible. Otherwise block. |
| reviewing | Independent `approved` verdict for the exact integrated candidate with passing mandatory gates and valid approval invariants | Persist publication intent, compare-and-swap the approved ref and record approved; release the integration lane. |
| reviewing | Valid `changes_requested` with a complete correction handoff | Persist the handoff and apply the correction policy when another correction and review are possible. Otherwise block. |
| reviewing | Safely settled retryable invocation failure, or invalid verdict under an established native protocol | Retry review on the same candidate if a review cycle remains. Otherwise block. |
| any active | Valid owner impediment, missing required resume session, or exhausted task budget | Persist blocked with a stable reason and workspace path. |
| any active | Integration conflict | Preserve the task workspace, block the task and dependents, release safe task-local resources and schedule other eligible work. |
| any active | Shared quota, authentication challenge or insufficient token telemetry | Pause the run. Resume from the stored phase where possible, with limits enforced. |
| any active | Incompatible mandatory native CLI capability or protocol | Hold the run with a compatibility error and launch no further agent. |
| any active | Unknown exit or external effects, ambiguous ref or state | Pause and record a run-wide integrity hold. Never start any role while cleanup or shared integrity is uncertain. |

Malformed output never becomes a verdict. A safely cleaned-up per-phase
timeout is a phase failure and may use a remaining retry. An exhausted
active task budget blocks the task. Reaching the active run limit or an exhausted
shared invocation cap when another required turn is due blocks the active
task and ends the run with a run-level reason. A permanent token budget
pause becomes actionable by starting a new run under approved inputs.
Failures in private Git setup that occur before any side effects can be
reported as `failed`. Side effects with uncertain integrity take the hold path.

Start every developer invocation fresh by default, including corrections.
Reuse the lead's task-local review session by default and keep the session
policies configurable in approved inputs. Verify native identity whenever
the chosen policy requires resume. Review uses a clean, read-only checkout.
For lead-authored work, request final acceptance in an independent review
session with no role in implementation. Apply the same binding and gate
checks before publication on both paths.

Give each developer attempt the approved task context it needs to work
from a fresh session. A gate failure supplies its command and bounded
diagnostics. Every `changes_requested` verdict supplies a self-contained
handoff with concrete defects, affected files, recommended fixes,
preservation constraints, acceptance criteria and targeted regression tests.
Developers run only necessary targeted tests. Independent reviewers may
run targeted diagnostics within checkout and integrity constraints.

The run statuses are `created`, `running`, `paused`, `completed`,
`completed_with_blocked_tasks`, `failed` and `stopped`. Start implements
`created -> running`. Resume changes an eligible `created` or `paused` run
back to `running` after reconciliation. Treat a persisted `running` state
without a writer as interrupted, and reconcile before writing
`running` again. Completion requires an approved state for every task.
When no task is eligible and one or more ancestors are blocked, leave waiting
descendants pending with explicit dependency explanations and complete with
blocked tasks. A ready DAG with no legitimate terminal explanation is a
state integrity failure. Terminal states are inspection-only.

### Workspace and approval transaction

1. Create a private bare Git repository under the run directory with the
   source's object format. Fetch the exact source base through a local path
   into `refs/doit/base`, without remotes, alternates, hard links, source
   checkout changes, recursive submodule fetch or automatic maintenance.
   Initialize `refs/heads/doit-approved` there. Reject partial or shallow
   sources and Git submodules in v1; report a validation error. Do not copy
   source hooks or uncommitted changes. Pin the source object to the digest,
   using explicit paths and object IDs rather than command output prose.
2. Record the current approved tip as the task's remembered parent. Use a detached
   developer worktree from that parent at a persistent run/task path.
   Validate its identity and expected HEAD before handoffs, including
   staged, deleted and NUL-delimited untracked paths. Block unexpected
   agent-created commits, merge/rebase state or leaked runtime files.
   Preserve the worktree and index for inspection. For normal development,
   seal the complete tracked and non-ignored work product through a
   temporary index rooted at the remembered parent. Include intended new files,
   removals and mode changes. Reject new Git links and known private runtime
   and credential paths such as `.doit/` and real `.env` files.
   Suppress hooks, signing and inherited Git repository/config overrides for
   orchestrator-owned Git operations. The trusted profile and review remain
   responsible for detecting secrets in ordinary source files.
3. Use `git write-tree` and `git commit-tree` to seal the task candidate
   against its remembered parent. Cleanly three-way integrate that sealed
   change into the newest approved tip using a fresh anchor. A conflict blocks
   the task with its workspace preserved. Anchor the integrated candidate at a
   private attempt ref before exposing it as the candidate. A tree identical
   to the integrated parent uses that commit as candidate and still goes through
   verification and review. Record that success as an explicit no-change
   approval. A candidate ref is never presented as the approved result.
4. Verify a fresh detached checkout of the integrated candidate. Run the gates from
   the approved working directories. Require clean tracked paths and no
   unexpected non-ignored paths before and after the suite; ignored scratch
   outputs are confined to this checkout. Review a separate clean checkout
   at a stable path for resume. Check its HEAD and tree before and after
   review. Pass the original task parent and candidate to Codex for diff
   inspection. Verify worktree identity, regression evidence and candidate
   binding at publication. Manage scratch checkouts only by validated
   ownership and path. Keep a suspect workspace and use a new scratch
   location when safe.
5. After a validated approval, record the parent, candidate, gate and
   review operation IDs and expected-old/new approved ref in a durable
   publication intent. Advance `refs/heads/doit-approved` with
   `git update-ref` and its expected old value. Record approval and clear the
   intent atomically in the next snapshot. For a no-change outcome, check
   the expected old value and record the approval without updating the ref.
   Never start the next task until this transaction is resolved.

No automatic publication to the source repository or a remote is required.
The report gives the private path, ref and checkpoint IDs for manual import.
Independent work is allowed after a task-local block only if the previous
process has settled and the approved ref and task isolation still hold.

[Git worktrees](https://git-scm.com/docs/git-worktree) ·
[Git commit-tree](https://git-scm.com/docs/git-commit-tree.html) ·
[Git compare-and-swap ref updates](https://git-scm.com/docs/git-update-ref)

### Persistence, lifecycle and recovery

- One advisory local `flock` on a stable state-root lock inode, held by the
  writer for its lifetime. Do not delete the lock inode to recover. Releases
  scope sequential execution to the configured state root; other tools and
  users are separate actors. A persisted unresolved managed process fences
  all new execution under that root even after the writer lock is gone.
- Keep one controller as the sole snapshot writer. It may coordinate multiple
  bounded task operations using monotonically sequenced intents and immutable
  result artifacts. Install and sync each result before a snapshot transition
  can reference it. Readers may use the previous complete snapshot while a
  newer operation is pending. Count concurrent run work once in elapsed wall
  time.
- Store one versioned JSON snapshot per run with its monotonic revision,
  controller generation, immutable input references, version and identity
  metadata, task/session records, reservations, gate and verdict results,
  usage and all active operations keyed by sequence. Use owner-only directories/files. Write to a
  temporary file in the same directory, sync the file, close it, rename to
  the target, sync the parent directory and surface any failure. A log is
  supplemental. Decisions come from the snapshot and Git evidence. Corruption
  and incompatible versions fence execution until resolved. Limit normalized
  fields and stored output. Store each bounded normalized operation result in
  an owner-only immutable JSON artifact keyed by its operation sequence.
  Install and sync it before referencing it from a snapshot. Keep current
  phase evidence and compact per-task summaries in the snapshot. Reports
  can stream referenced result artifacts in sequence. Unreferenced files
  left by an interrupted write never authorize a transition on their own.
- Persist an intent and reservation before launching an agent, verification
  command or side-effecting Git operation. Record any started PID/group
  identity and session ID as evidence. Commit process outcome and cleanup
  proof before advancing. A crash between spawn and recording the PID is
  uncertain. A process ID read from disk alone never authorizes a signal.
- Use `os/exec` for standard subprocess operations and bounded waiting and
  I/O. Use a small Darwin/Linux process-group helper where needed to track
  descendants, signal only an owned group and establish cleanup. Begin
  cancellation at the deadline, allow up to two seconds after TERM, then
  escalate to KILL where ownership is established and allow up to two seconds
  to reap and drain. Direct-child exit or pipe closure alone is insufficient
  to allow a handoff. If ownership or cleanup cannot be established within
  the bound, hold instead of signaling an unproven PID or launching the other
  role. Cooperative wrappers keep descendants in the managed group.
  Deliberately detached processes need operator-managed isolation.
  [Go subprocess package](https://pkg.go.dev/os/exec)
- On recovery, reconcile every in-flight sequence-addressed operation in
  sequence order. A completed durable operation transitions once. A pending
  ref update with matching parent, candidate and valid recorded proof can
  be finished, or finalized if the ref already equals the candidate.
  Update the task's checkpoint in the same snapshot that first references
  the seal or integration result. A durable final ref-transaction
  acknowledgement with confirmed cleanup can supply a missing publication
  result after checking its exact bindings and the private Git evidence.
  Recovery verifies packed candidate evidence against the pack and index
  checksums without spawning Git under the execution fence.
  A third ref value, missing candidate or damaged checkpoint pauses.
  Workspace creation can be reconciled only when owned paths and Git
  metadata match the recorded intent. Unknown managed process execution
  always fences spawning until operator reconciliation.
- `resume --recover retry` reconciles an uncertain implementation phase by
  preserving and rechecking the implementation worktree, then spending a new
  attempt under the persisted correction policy and remaining limits.
  For uncertain verification, rebuild
  a fresh verification checkout from the candidate and restart all gates.
  For uncertain review, re-establish verification of the same candidate
  and spend a new review cycle. `--recover block` preserves task evidence
  and blocks it when the shared workspace and approved ref are consistent.
  Workspace or state integrity failures require repairing the underlying
  evidence before either action is allowed. Earlier approvals never run
  again. Used attempts, cycles and active time budgets survive recovery.
- Pause polling and stop requests are bound to the writer generation.
  Pause takes effect after a durable phase checkpoint. Stop cancels a
  managed phase and ends a safely quiescent run. Signal-driven cancellation
  is recoverable once current effects are known or the operator clears the
  applicable hold. Record why a command is suspended and what safe
  reconciliation action is available.

## Delivery and delegation

Start with the simulated loop below. Fixture inputs use the exact same
plan, process runner, verification, state and workspace contracts that
real execution will use. A package exists when the first caller needs it.
Build the CLI from `cmd/doit`; use narrow concrete packages under
`internal/` for the specified responsibilities. Use Go 1.26 as the initial
module baseline. CI uses the latest patch of the baseline and a second job
on the latest supported line. The Go and Git compatibility minima are checked
on macOS and Linux before release. [Go release policy](https://go.dev/doc/devel/release)

For each task, the scope below is the implementation handoff. The
operator-configured developer owns initial implementation, fixtures, tests
and ordinary corrections. Give the technical lead the task contract, exact
diff and gate evidence for review. The lead directly corrects mandatory
defects that remain at the ordinary correction limit. Use prior evidence
and targeted diagnostics to avoid repeated review cycles and unnecessary
premium-model calls. Keep model identities and reasoning configurable in the
operator profiles.
Routine work earns no separate planning call. Route blocking specification
ambiguities to the owner with a short written decision request. Use a focused
branch and Conventional Commits after authorization. The owner can review
locally and integrate when ready.

Deliver usable end-to-end software quickly. Block milestone acceptance only
for concrete defects affecting core functionality, data integrity, essential
safety, or uncontrolled resource consumption. Record minor defects, rare
limited-impact cases, speculative concerns, optional improvements,
refactoring, and optimizations in the backlog. Move to the next milestone
when the core workflow is usable and essential acceptance criteria pass.
Record the evidence and any deferred verification in the owner decision.
Use dogfooding evidence to prioritize follow-up work. Each candidate
published by doit still requires the mandatory gates and independent review
of its exact candidate.

For code changes, run focused regression tests for the changed behavior
alongside the common checks below. Reuse applicable evidence. Reserve the
complete suite, race testing, and macOS/Linux verification for meaningful
integration and release gates. Routine verification uses deterministic
fixtures with no paid inference.

```sh
go fmt ./...
go vet ./...
go build ./...
```

In CI, capture formatting drift and fail when `go fmt` rewrites a file.
Use fake binaries, controlled subprocesses and labeled JSONL fixtures.
All fake executables are built in test temp directories, with temporary
config, Git and data homes. Use synchronization barriers and fake clocks
for fault injection. When real deadlines are needed, give helpers a
generous outer test timeout. Use `~/tmp` for manually created temporary
working files. No routine job needs account credentials.

## Milestone 1 — Prove a one-task autonomous loop

**Exit gate** `go test ./... -run TestSingleTaskLoop` runs fake developer
and lead subprocesses, verification, structured rejection, ordinary
correction, lead takeover and independent exact-candidate approval.
A terminal block scenario preserves unfinished work. The CLI test harness
uses internal fake adapters.

### MVP-01 — Bootstrap and reconcile the project

- **Objective and dependencies** Establish a runnable Go entry point. No
  implementation prerequisites after owner approval.
- **Scope and deliverables** Initialize the Go module, `cmd/doit`, help/version,
  and minimal GitHub Actions checks on Linux and macOS. Update README and
  CHANGELOG with the implemented bootstrap. Use the
  [standalone MVP-01 handoff](MVP-01_HANDOFF.md) for exact behavior.
- **Constraints** Use the standard library, repo conventions and no empty
  placeholder packages. Document CLI capabilities as they ship.
- **Acceptance and tests** `TestVersionAndHelp` covers deterministic output,
  exit codes and unknown commands. Local and CI builds use the same commands.
- **Verification and done** Run `go test ./... -run TestVersionAndHelp` and
  the common checks. The module builds and the workflow has no agent secrets.

### MVP-02 — Parse plans, configuration and approval inputs

- **Objective and dependencies** Validate an approved run before launch.
  Depends on MVP-01.
- **Scope and deliverables** Implement strict plan/config readers, DAG
  validation, executable selection, approval digest and `validate` output.
  Wire both the human and versioned JSON CLI output.
- **Constraints** Follow PLAN_FORMAT and CLI_SPECIFICATION precisely. Bounded
  UTF-8 bytes, literal argv, zero inference and no workspace mutations.
- **Acceptance and tests** `TestRunValidation` covers valid forward edges,
  two cycle forms, invalid types, nested duplicate keys, missing deps, output
  budgets, unsafe paths and unsupported versions. `TestApprovalDrift` changes
  plan bytes, config, base, state path or executable and expects a new digest.
- **Verification and done** Run `go test ./... -run 'TestRunValidation|TestApprovalDrift'`.
  The validated inputs can be passed intact to start and digest mismatch
  fails before spawn.

### MVP-03 — Manage one real subprocess at a time

- **Objective and dependencies** Run fake agents and gates with observable
  termination. Depends on MVP-01.
- **Scope and deliverables** Build the subprocess runner with independent
  streams, environment construction, process groups, deadlines and the
  managed lifecycle outcomes from this contract.
- **Constraints** Prefer `os/exec` and add platform-specific mechanisms only
  when the cleanup contract and tests require them. Use the same runner for
  native adapters. Keep argv and env explicit and require proven group
  ownership for signals.
- **Acceptance and tests** `TestProcessGroupLifecycle` covers TERM, KILL,
  a grandchild holding a pipe, spontaneous exit with live group, unaffected
  unrelated processes and cleanup uncertainty. `TestChildIsolation` covers
  argv metacharacters, bounded output and per-child environment.
- **Verification and done** Run `go test ./... -run 'TestProcessGroupLifecycle|TestChildIsolation'`
  on macOS and Linux. Every outcome reports whether a handoff can proceed.

### MVP-04 — Seal and publish private Git candidates

- **Objective and dependencies** Verify and review identical candidate
  content without touching source work. Depends on MVP-02 and MVP-03.
- **Scope and deliverables** Build private Git initialization, developer
  and scratch worktree management, candidate sealing, safe paths and CAS
  publication primitives.
- **Constraints** Private commits only, checked Git direction and no
  destructive source actions. A temporary index cannot replace the
  developer's index. Approve a no-change task only through review.
- **Acceptance and tests** `TestPrivateCheckpoint` proves source dirty
  files and refs are untouched, ignored developer files do not affect
  verification, deletions/additions/modes enter the candidate, no-change is
  supported, path escapes and Git links fail, and foreign approved-tip writes
  fail CAS. `TestWorktreeDrift` tests stage/HEAD and scratch drift.
- **Verification and done** Run `go test ./... -run 'TestPrivateCheckpoint|TestWorktreeDrift'`.
  A temporary dirty source repository yields a clean, reviewable exact
  checkpoint in the private store.

### MVP-05 — Persist intent and lock the state root

- **Objective and dependencies** Persist each decision and important side
  effect's intent. Depends on MVP-02.
- **Scope and deliverables** Implement private run directories, snapshots,
  advisory locking, attempt reservations, durable result records and
  controller generation fields. Persist measured active time and the
  in-flight timeout allowance with operation state.
- **Constraints** Store state in JSON on a local disk. Read immutable
  snapshots without a lock, and require exclusive execution ownership.
- **Acceptance and tests** `TestAtomicState` covers interrupted temp writes,
  failed sync/rename, malformed state, incompatible version, revision and
  read-while-write. `TestWriterLock` uses separate controller processes.
- **Verification and done** Run `go test ./... -run 'TestAtomicState|TestWriterLock'`.
  No paid phase can begin before an intent and the second writer is rejected.

### MVP-06 — Verify, review and correct one task

- **Objective and dependencies** Deliver the first full simulated workflow.
  Depends on MVP-02 through MVP-05.
- **Scope and deliverables** Implement the deterministic controller, fake
  adapter harness, strict developer/review payload validators, gate runner,
  active time budgets, bounded developer and lead corrections, independent
  final review and guarded publication. Include correction handoff validation
  and explicit configurable session policies. Extend approved configuration
  and durable reservation accounting for the separate lead correction
  limit. Follow the [MVP-06 handoff](MVP-06_HANDOFF.md). Drive
  the start path from approved inputs through an internal test entrypoint.
- **Constraints** Reject multiple tasks explicitly in this slice. Use fake
  adapters. A failed gate skips review. Keep phase decisions deterministic
  and preserve invocation limits and recovery guarantees.
- **Acceptance and tests** `TestSingleTaskLoop` covers correction after
  gate failure and review rejection, approval with optional findings, wrong
  commit and malformed verdict retries, no-change approval, takeover at the
  ordinary correction limit, independent review after takeover and
  preservation of failed work at exhausted limits. Exercise fresh developer
  corrections using a complete handoff, lead review reuse, missing handoff
  rejection and the configured session override. Assert agent-free gates
  and the shortest applicable deadline for each subprocess.
- **Verification and done** Run `go test ./... -run TestSingleTaskLoop`.
  The printed approved checkpoint and verified/reviewed commit are identical.

## Milestone 2 — Schedule bounded concurrent simulated runs

**Exit gate** `go test ./... -run 'TestSchedulePlan|TestReconcilePlan'`
exercises simulated concurrency and recovery of provable outcomes before
native adapter work.

### MVP-07 — Schedule bounded multi-task execution

- **Objective and dependencies** Extend the first loop to full bounded task-DAG execution.
  Depends on MVP-06.
- **Scope and deliverables** Add deterministic eligible-task selection,
  transitive waiting explanations, isolated task workspaces, serialized
  integration, concurrent developer limit, one shared lead slot and aggregate
  terminal outcomes. Use the [MVP-07 handoff](MVP-07_HANDOFF.md). Provide fake
  multi-task fixtures before native concurrency.
- **Constraints** `limits.concurrent_developers` defaults to 1 and makes
  execution sequential. Higher values allow only independent developer work.
  Stable approved DAG order resolves ties. Remember each task's approved
  parent; seal its work, cleanly three-way integrate into the newest approved
  tip with a new anchor, then verify and review that exact candidate. Keep one
  integration lane through correction cycles. A conflict blocks the task and
  dependents with work preserved; root integrity/cleanup faults hold the run.
  The lead slot is single and shared by review and lead implementation; it
  may overlap review with an independent developer. Serialize state writes
  and Git/CAS integration.
- **Acceptance and tests** `TestSchedulePlan` covers forward, diamond and
  blocked dependencies, independent continuation, deterministic ties, default
  sequential mode, bounded fake concurrency, review/developer overlap,
  single-lead and integration-lane exclusion, stale-base three-way integration,
  conflict preservation and fresh task paths on the approved lineage. Assert
  no blocked file appears in an independent checkout.
- **Verification and done** Run the milestone exit gate and targeted process
  lifecycle checks. Independent approved checkpoints form one auditable
  history. Defer public resume/retry and generation-bound controls to MVP-08
  and MVP-09.

## Milestone 3 — Connect and validate the native CLIs

**Exit gate** `go test ./... -run TestNativeAdapterFlow` executes the complete
loop against fake executables speaking native formats, with fresh developer
turns and resumed review by default, plus configured alternatives.
The [MVP-12 smoke report](MVP-12_SMOKE_REPORT.md) records the completed
supervised native experiment, its earlier holds, and remaining validation
gaps. Keep native execution inside the supervised harness until the
recovery and workspace safety gates pass.

### MVP-10 — Implement wrapped OpenCode development

- **Objective and dependencies** Normalize supported OpenCode CLI turns.
  Depends on MVP-03 and MVP-07.
- **Scope and deliverables** Build argv and model/variant rendering, bounded
  JSONL parsing, wrapper diagnostics, exact session lookup and persistence,
  final developer envelope extraction and typed outcomes.
- **Constraints** Use standalone with existing native permissions. Presence
  proof is mandatory before an explicit resume. Keep environment overrides
  scoped to the child and never require native DB parsing.
- **Acceptance and tests** `TestOpenCodeAdapter` covers wrapper echo,
  explicit args/env, metacharacters, fresh/resume, missing ID listing,
  conflicting IDs, permission and nonzero outcomes, malformed or oversized
  events and missing usage tail. Use recorded or labeled synthetic fixtures.
- **Verification and done** Run `go test ./... -run TestOpenCodeAdapter`.
  A fake executable demonstrates a fresh correction and an explicitly
  configured resume under the same profile.

### MVP-11 — Implement Codex review and bounded lead corrections

- **Objective and dependencies** Normalize supported Codex lead turns.
  Depends on MVP-03 and MVP-07.
- **Scope and deliverables** Build no-daemon fresh/resume argv, fixed
  read-only review overrides, embedded schemas, last-message artifact,
  native thread capture and strict terminal checks. Bind lead correction
  turns to the isolated implementation worktree using narrowly scoped
  write permissions. Keep the independent review session separate.
- **Constraints** Use stdin prompts and private bounded output. Exact IDs,
  model and reasoning must be honored. Unknown prose cannot approve.
- **Acceptance and tests** `TestCodexAdapter` covers fresh/resume flag
  placement, schema consistency, session mismatches, bad terminal events,
  stale/symlink final output, nonzero exit, revision binding and typed quota.
  Assert worktree permissions and session separation for lead corrections
  and independent review.
- **Verification and done** Run `go test ./... -run TestCodexAdapter`.
  Fresh and resumed fake turns produce identical normalized verdict semantics.

### MVP-12 — Run the configured single-task native experiment

- **Status** The third authorized smoke completed with OpenCode 2.4.4 and
  Codex 0.172.0. Two invalid developer payloads triggered bounded Codex
  takeover. The mandatory gate and independent review passed and the
  controller published a private approved checkpoint. Real review-session
  reuse and the review-driven correction loop remain unverified.
  See the [smoke report](MVP-12_SMOKE_REPORT.md).
- **Objective and dependencies** Validate the native handoff as soon as the
  single-task controller and both adapters exist. Depends on MVP-06,
  MVP-10 and MVP-11.
- **Scope and deliverables** Wire `init`, the native adapters in the
  single-task harness, bounded prompt rendering and a small adapter-local
  preflight. Add `TestRealNativeSmoke` for one benign task from development
  through verification and structured review on a disposable repository.
- **Constraints** Treat the ADR versions as the compatibility baseline.
  Warn on unknown versions. Missing mandatory capabilities and incompatible
  protocol behavior prevent paid work or further handoffs as applicable.
  Use the private workspace and managed runner. Run the experiment under
  supervision with owner-approved profiles and explicit authorization for
  the experiment itself. Cap it at two OpenCode invocations and two Codex
  invocations, five minutes per subprocess and twenty minutes of total
  active time. Stop on a hold, candidate approval, or budget exhaustion.
  The budget is an upper bound and the experiment has no automatic rerun.
- **Acceptance and tests** `TestNativeAdapterFlow` covers an unknown
  compatible version, a missing mandatory capability, incompatible native
  output, exact budgeted invocations, sequential handoffs, fresh developer
  corrections, review continuity, configurable reuse, and drift before
  inference. Verify that
  default test runs skip the native experiment and the opt-in harness
  refuses a non-disposable target and enforces the fixed limits.
- **Verification and done** Run `go test ./... -run TestNativeAdapterFlow`.
  With separate owner authorization, run
  `DOIT_REAL_AGENT_TESTS=1 go test ./... -run '^TestRealNativeSmoke$' -count=1`.
  Record the actual versions, invocations and verdict or hold. Record
  unverified behavior when the experiment is pending or stops early.

## Milestone 4 — Recover and control unattended runs

**Exit gate** `go test ./... -run 'TestResumeAfterCrash|TestRunControls'`
proves that a multi-task run survives an interruption, retains approved work
and lets an independent task proceed after a safe block.

### MVP-08 — Reconcile interrupted operations

- **Objective and dependencies** Resume from durable evidence. Depends on
  MVP-05 through MVP-07.
- **Scope and deliverables** Add CLI resume, cross-run uncertainty fence and
  process/workspace/ref reconciliation. Implement retry/block attestations.
- **Constraints** Preserve counters and sessions, avoid signalling any
  persisted PID and never approve by guessing after recovery.
- **Acceptance and tests** `TestResumeAfterCrash` kills the writer at
  launch intent, dirty developer work, gate execution and between both
  publication writes. Exercise old, new and foreign approved ref values,
  preserved active budgets and separate uncertain-duration debits after a
  crash, durable native session recovery, multiple in-flight operations
  reconciled in sequence and no repetition of approved tasks. A shared
  unresolved process or integrity fault retains the run-wide launch fence.
- **Verification and done** Run `go test ./... -run TestResumeAfterCrash`.
  Only known-safe phases advance automatically and the hold spans runs.
- **Owner disposition** Pragmatically accepted after the latest corrections
  and passing targeted regressions. Independent re-review, full race
  testing, and Linux verification remain outstanding.
  See the [acceptance record](MVP-08_HANDOFF.md#owner-acceptance).

### MVP-09 — Control a foreground run

See the [implementation handoff](MVP-09_HANDOFF.md).

- **Objective and dependencies** Inspect, pause and stop without a daemon.
  Depends on MVP-08 and MVP-12.
- **Scope and deliverables** Expose status and versioned JSON output. Add
  generation-bound pause and stop requests and Ctrl-C/SIGTERM handling.
  Wire the public native-backed start and resume paths once the workspace
  and recovery safety tests pass.
- **Constraints** Writer owns state. Requests are atomic and stop wins.
  No controller or PID discovery by process name.
- **Acceptance and tests** `TestRunControls` covers active and idle
  controls, duplicate/stale requests, status during atomic writes, paused
  gate completion, multiple active task statuses, signal-driven interruption
  and stop with uncertain cleanup across all active operations.
  A fake-clock test pauses longer than both active limits, for operator and
  quota pauses, and confirms unchanged budget on resume. A pending pause
  leaves an in-flight gate's timeout in force.
- **Verification and done** Run `go test ./... -run TestRunControls`.
  A user can pause, observe and resume an unattended fake run independently.

## Milestone 5 — Account for usage, report outcomes and validate release

**Exit gate** The complete native-free suite passes on both operating
systems. Reuse early native smoke evidence. An owner-selected dogfooding run
validates remaining integration gaps after the recovery and workspace gates.

### MVP-13 — Normalize usage and hold on provider limits

- **Objective and dependencies** Expose reliable usage and prevent
  uncontrolled expensive turns. Depends on MVP-09 and MVP-12.
- **Scope and deliverables** Persist a per-role usage ledger and baseline
  cursors, counters by scope, unknown coverage and provider quota
  observations. Enforce shared invocation and configured token policies.
  Retain per-invocation usage and timing by phase and role for later strategy
  comparison.
- **Constraints** Do not double-count cache or reasoning, or infer exact
  billing. Token budgets gate the next paid turn after observation.
- **Acceptance and tests** `TestUsageBudget` covers cumulative resume,
  repeated and regressing counters, per-step deduplication, interrupted
  baselines, incomplete coverage, delayed quota and shared role budget across
  concurrently active tasks. Prove reservations remain atomic and quota or
  exhausted usage causes zero extra paid spawns.
- **Verification and done** Run `go test ./... -run TestUsageBudget`.
  Status and state explain hard counts and unknown or partial token totals.

### MVP-14 — Report and inspect without inference

- **Objective and dependencies** Make a run auditable with quiet defaults.
  Depends on MVP-09 and MVP-13.
- **Scope and deliverables** Implement structured event logs with bounded
  metadata, `logs` filtering/follow and deterministic human/JSON `report`
  with statuses, review and gate outcomes, decisions, durations, counters
  and checkpoint/import information.
- **Constraints** Read persisted atomic state. Exclude raw prompts, env
  values and provider transcripts by default. Keep normalized diagnostic
  excerpts small and sanitize control characters and known secret values.
- **Acceptance and tests** `TestRunReport` compares stable JSON and human
  views for success, failure, partial usage and a long paused interval with
  separate run active wall time, per-task active time, summed process time,
  and elapsed duration under overlap. `TestLogFollow` covers
  task filter, incomplete last line and writer exit. Both assert zero adapter
  invocations and no planted secret in rendered output.
- **Verification and done** Run `go test ./... -run 'TestRunReport|TestLogFollow'`.
  The owner can find safe next steps and inspect the private checkpoint.

### MVP-15 — Gate the MVP and prepare dogfooding

- **Objective and dependencies** Release reproducible local binaries and
  demonstrate the intended owner workflow. Depends on MVP-12 through MVP-14.
- **Scope and deliverables** Add a credential-free CI matrix, install
  documentation, private wrapper example, sample two-task plan, manual
  import instructions and release instructions for the early native smoke
  harness. Define a manual
  benchmark protocol using the same scope, acceptance gates, roles and
  models for a paired manual-versus-doit baseline.
- **Constraints** No mandatory PR, inference in routine CI, or deployment.
  Publish only after owner authorization. Real smoke tests require explicit
  opt-in, approved profiles and an approved invocation/time budget on a
  disposable repository. Prior experiments are reused for already established
  facts. Exercise exact integrated review, session resolution and handoff
  only where fixture evidence is insufficient.
- **Acceptance and tests** `TestMVPFailureMatrix` exercises success,
  malformed approval, quota hold, stale/different inputs, blocked sibling,
  over-limit paths and interruption during a native-format fake handoff.
  Build macOS arm64/amd64 and Linux arm64/amd64 binaries and run CI tests on
  native macOS and Linux. Skip real tests by default and prove the skip.
- **Verification and done** Run the common checks, `go test -race ./...`
  and `go test ./... -run TestMVPFailureMatrix`. Rerun the early native
  smoke only for a concrete integration gap and with explicit approval.
  Record approved checkpoints, gate results, owner interventions, lead
  and developer invocation counts, observed token coverage, active and
  elapsed time.
  Compare the paired baseline where available and publish gaps as gaps.

The first dogfooding target should be a bounded documentation or reporting
improvement in doit itself, with one optional finding and a deliberately
independent second task. The first release is ready when the owner can start
that kind of approved plan, leave it running, return to a checkpoint or
actionable hold, and inspect results without another model call.
