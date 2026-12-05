# MVP-08 implementation handoff

## Owner acceptance

On 5 December 2026 the owner pragmatically accepted MVP-08 after the latest
corrections and passing targeted regressions. Those corrections retain the
root fence when a durable Git acknowledgement conflicts with the approved
ref, preserve verification checkout identity and ownership across a crash,
and publish a durably accepted review without repeating gates or paid turns.

The `TestResumeAfterCrash`, `TestReconcilePlan*`, and `TestSchedulePlan*`
groups, `go build ./...`, `go vet ./...`, and `git diff --check` passed.
Independent re-review of the latest corrections, full race testing, and
Linux verification remain outstanding. The owner accepted proceeding to
[MVP-09](MVP-09_HANDOFF.md) on this evidence.

## Implementation contract

Implement foreground recovery with `doit [--state-dir DIR] resume RUN_ID
[--recover retry|block]`. Continue the same approved run from durable
evidence. Use the existing concurrent DAG scheduler and deterministic
agents for the execution acceptance tests. MVP-12 and its supervised
native experiment are complete. Public native-backed start and resume,
generation-bound pause and stop commands, and signal handling belong to
MVP-09. Keep native execution in the supervised harness in this slice.
The installed command can reconcile and settle local recovery state. If
continuation needs an execution backend that is unavailable, leave a
durable paused run and report why with exit 4. Exercise foreground
continuation through the same command path with injected fake adapters.

Read [AGENTS.md](../AGENTS.md), the [MVP-08 plan and execution contract](IMPLEMENTATION_PLAN.md#execution-contract),
the [CLI specification](CLI_SPECIFICATION.md#controls-state-and-exit-status),
[ADR 0003](adr/0003-private-checkpoints-and-conservative-recovery.md), and
[ADR 0004](adr/0004-bounded-dag-scheduling-and-integration.md). Start in
`cmd/doit/main.go`, `internal/controller/recovery.go`, `plan.go` and
`accept.go` in the same package, `internal/state/store.go`, and
`internal/workspace/recovery.go`.

## CLI and locked recovery

1. Add resume dispatch and help using the existing state-root defaults and
   exact run ID validation. Reject malformed IDs, duplicate or invalid
   recovery flags and extra arguments. Map outcomes to the specified exit
   codes. Use 0 for completion, 3 for completion with blocked tasks, 4
   for a recovery or pause hold, 5 for stopped, 6 for a live writer or
   inapplicable resume, 2 for invalid arguments or approval drift, and 1
   for internal, storage or integrity errors. Distinguish an integrity
   error from the durable hold it leaves behind. Print the run ID,
   disposition and safe next action on a hold. Report a verified approved
   tip where available. Keep raw prompts, native session IDs and profile
   data out of output.
2. Acquire the existing state-root writer before inspecting execution
   eligibility and keep it through reconciliation and continuation.
   Accept eligible created and paused runs and writerless persisted running
   runs. Refuse terminal runs, including completed with blocked tasks.
   Extract the writer-held part of `ReconcilePlan` and keep its existing
   lock-owning inspection entry point for callers and tests. Preserve
   transaction-first ref resolution where needed to corroborate other
   results, and reconcile sequence-addressed operations deterministically.
   Check both `CurrentOperation` and `Operations`.
3. Use `Writer.ReconcileResult`, immutable results and the accepted
   workspace evidence checks. Finalize each proved transition once, even
   after a second interruption. A missing result or unproved cleanup
   remains uncertain even at recorded launch intent with no PID. Persisted
   PID/PGID, direct child exit, and diagnostic member lists are evidence for
   inspection only. Never signal or probe an old PID to establish ownership
   or infer cleanup. No subprocess, including Git or native preflight, may
   start while any run under the root retains a launch fence. Use the
   existing root scan and owned-launch checks. Unreadable state, failed
   durability and shared Git faults fail closed.
4. Make `--recover retry|block` an explicit attestation covering unresolved
   process cleanup and external effects in the named run. Bind the durable
   disposition to the affected operation sequences and action under the
   lock, with enough evidence to resume a partially written reconciliation
   safely. Reuse `Writer.ReconcileOperation` for completed uncertain
   results. Add only the narrow state transition needed for intents without
   results. Any settlement of such an intent must express an attested
   interruption without phase success, preserve its original binding and
   reservation, and obey result-before-snapshot durability. Keep cleanup
   attestation distinct from the original outcome. Keep the durable fence
   through intermediate writes, including a crash after cleanup attestation
   and before recording the safe task disposition. An
   attestation cannot resolve a foreign ref, missing candidate, unowned
   workspace or state corruption. Repair and recheck the underlying
   evidence. A task-level block may release independent work only after
   shared checks pass. Preserve the CLI contract that a pending stop wins
   and can settle safely without reopening config or executables. Leave
   public stop requests and their generation-bound transport to MVP-09.

## Resume from the existing checkpoint

- Reload the approved plan and config from the snapshot. Verify the
  original canonical config file and fingerprint, stored root and base,
  and every pinned Git, agent and gate executable path and fingerprint.
  Reuse approval and per-launch identity checks. The original plan file,
  current source HEAD and ambient PATH cannot replace the persisted inputs.
  Perform filesystem-only checks while fenced. Apply existing native
  workspace and canonical store-selector checks when validating a durable
  session for approved reuse. A missing or unverified required session
  blocks that task with `session_unverified`; retain separate developer,
  lead implementation, review and independent review contexts.
- Reopen the existing private store using accepted path, ownership and
  ref checks. Initialize only a provably untouched run. An interrupted
  workspace creation is recoverable only when its owned paths and Git
  metadata match the recorded intent. Preserve ambiguous stores and
  checkouts for inspection. Use existing workspace helpers for rechecking
  implementation work, preparing scratch checkouts and publishing via CAS.
- Rehydrate scheduler state from task records and matching referenced
  results. Reuse `planExecution` and its normal acceptance path, with a
  small entry point for already-sealed candidates. Restore the selected
  implementer, candidate and parent, checkouts, and any durably accepted
  correction handoff or gate failure. Recover a durably successful developer
  turn at its seal boundary without spending a second turn. An already
  sealed candidate resumes at integration or verification as appropriate.
  Prefer the recorded phase and evidence over an in-memory queue or
  status string alone. An incomplete verification or review restarts at
  the ordered gate suite unless a later transition already has complete
  durable proof. Never treat a raw adapter artifact as an accepted verdict.
- Retry uncertain implementation in the preserved, rechecked checkout
  under the recorded correction policy, spending a new attempt within the
  remaining limits. Retry uncertain verification or review with a fresh
  verification checkout of the exact anchored candidate and rerun all gates.
  Use a separate scratch checkout identity if needed to preserve the old
  checkout and the candidate's existing attempt binding. A review retry
  consumes a new cycle only after gates pass. Keep historical gate and
  review records and use only current bound evidence for decisions. Block
  marks the affected task blocked, preserves work and evidence, leaves
  dependents waiting, and lets the scheduler admit independent tasks from
  the approved tip.
- For interrupted publication, validate the exact old tip, candidate
  anchor and task parent, required gate results, and accepted review
  binding. With clean settlement and a proved old tip, use the existing
  guarded CAS path for a still-pending publication. With a matching new
  tip, finalize only with the accepted durable publication result or
  qualifying final transaction acknowledgement. A ref match alone,
  including a no-change old/new match, grants no approval. Foreign tips,
  damaged objects and missing or contradictory proof retain the hold.
- Keep approved tasks and the approved lineage intact. Preserve immutable
  inputs, invocation reservations, operation high-water mark, histories,
  session evidence, usage, measured active times and uncertainty debits.
  Seed clocks from the stored totals, carry enforcement debits separately,
  and charge unknown duration once using the existing accounting rules.
  Exclude elapsed time between writers. Advance the controller generation
  when it takes over execution, and preserve the original start time.
  Existing quota, auth and permanent budget rules still apply. Preserve
  stable DAG order, concurrency limits, lead and integration lane ownership,
  and the agent-free gate barrier.

## Regression from the preserved MVP-12 smoke

Use the [smoke report](MVP-12_SMOKE_REPORT.md#attempt-2--initial-implementation-and-review-artifact-then-cleanup-hold)
and the read-only snapshot, results and refs from run
`1064d3dcd09fdd48385b0bd10103b2a1`. Recreate the evidence shape with
synthetic IDs in a disposable fixture. Operation 12 completed with
`process group has survivors`. The raw Codex final file contained
`changes_requested`, while the normalized result recorded uncertain
cleanup and failure. Durable review history stayed empty. No correction
ran. Candidate `427f460a6949b9f836199a31dff11e45a1f803d7` remained on
the private `a6` anchor after its passing gate, and the approved ref stayed
at the pinned base. One invocation per role and one review cycle were
reserved. Run active time was 62,362 ms, with incomplete accounting and a
separate 254,271 ms uncertain-budget debit.

This v1 single-task snapshot has no top-level `approved_tip` or task
`attempt`. Cover those omissions. Corroborate the base with the pinned
approval and private ref evidence. Recover the attempt from the matching
referenced, cleanup-confirmed seal result and its exact anchor binding.
Require consistent evidence or retain the hold. Plain resume must hold
without launches. Attested retry must preserve the original failure and
budget debit, reverify the same candidate and buy a new review only if
limits allow. Attested block must preserve the checkout and candidate
without accepting or delivering the raw verdict. Keep the actual smoke
root read-only. The successful third attempt demonstrates a separate run
through private publication and supplies no settlement evidence for this
held attempt.

## Deterministic acceptance tests

Extend the existing recovery and scheduler fixtures. Put the crash cases
under `TestResumeAfterCrash` and exercise parsing and exit codes in
`cmd/doit` with an injected deterministic execution path. Use a disposable
repository, fake agents and gates, fake time where needed, and a helper
writer killed after a pipe or file barrier confirms each boundary. Bound
waits and clean up fixture-owned children.

| Case | Required assertions |
| --- | --- |
| Launch intent, dirty developer work | An intent with no PID or outcome holds without an attestation and fences a second run. Retry preserves staged, unstaged and untracked work and spends a new reservation. Block leaves files and index intact and an independent task starts from the approved tip. |
| Gate and review interruption | Keep old checkouts and history, rerun the full ordered suite on a fresh checkout of the exact candidate, and prevent review on gate failure. Include the smoke-shaped uncertain review with a raw final file, plain resume, retry and block. Compare history and debits across repeated recovery. |
| Publication crash windows | Cover before ref CAS, after ref change before result, and after result before snapshot. Exercise old, new and foreign tips, acknowledgement present and absent, no-change and missing or corrupted candidate evidence. Assert one approval and no replay for a proved commit, plus a durable root fence on ambiguity. |
| Multiple outstanding operations | Mix provably settled and uncertain operations under both snapshot fields. Assert deterministic reconciliation across repeated attempts, no duplicate usage, no launches in either run until every shared hold clears, and no replay of approved tasks. Include a second interruption between attestation and settlement. |
| Budgets and sessions | Use a fake clock to show that time between writers does not change active budget. Assert the existing overlapping run-debit rule, separate task debits, unchanged prior reservations, enforcement at exhausted limits, and exact reuse of a durable fake-native session record. A missing or mismatched required session blocks before a paid turn. |
| Entry and integrity | Cover the live writer, created and paused runs, writerless running, each terminal status, config and executable drift, unsafe worktree ownership, corrupt state and failed durability. A safely settled pending stop wins even with missing original config and executables. |

The original verification plan called for
`go test ./... -run 'TestResumeAfterCrash|TestReconcilePlan|TestSchedulePlan'`,
the focused CLI and state tests, and
`go fmt ./...`, `go vet ./...`, `go test ./...` and `go build ./...`
with native opt-in disabled. Update user-facing recovery documentation for
the behavior delivered. Keep the patch focused on recovery and resume.
Use fake agents and local Git fixtures throughout. Leave commits, pushes
and merges to the owner.
