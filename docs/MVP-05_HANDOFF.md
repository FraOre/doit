# MVP-05 implementation handoff for OpenCode

Implement MVP-05 in the supplied `FraOre/doit` checkout using OpenCode with
Muse Spark 1.3 Contributor through the operator-configured provider model ID.
Read [AGENTS.md](../AGENTS.md), the [MVP-05 task](IMPLEMENTATION_PLAN.md#mvp-05--persist-intent-and-lock-the-state-root),
the [execution contract](IMPLEMENTATION_PLAN.md#execution-contract), the
[persistence and recovery contract](IMPLEMENTATION_PLAN.md#persistence-lifecycle-and-recovery),
the [CLI specification](CLI_SPECIFICATION.md), and
[ADR 0003](adr/0003-private-checkpoints-and-conservative-recovery.md). MVP-02
provides the validated approval inputs. Leave the focused diff uncommitted
for owner review.

## Objective and deliverables

Provide local persistence primitives that record a decision and its intent
before an important side effect and retain enough evidence for the controller
to reconcile interrupted work.

1. **Create private run directories and lock the state root.** Use the
   canonical local state root from validation, outside the source and task
   repositories. Use the approved run ID format of 128 random bits encoded as
   lowercase hex. Create state directories and files with owner-only
   permissions. Use a single advisory `flock` on a stable state-root inode on
   Darwin and Linux. Hold exclusive ownership for the writer's lifetime and
   reject a second writer even if it targets another run. Keep the inode in
   place on release and recovery. Let readers load an immutable snapshot
   without taking the writer lock.
2. **Persist versioned run snapshots.** Keep one JSON snapshot per run with a
   monotonic revision, controller generation, immutable approval inputs and
   identity metadata. Retain the approved plan bytes and fingerprints,
   normalized configuration, base and pinned executable identities. Include
   run and task state, sessions, workspace references, reservations, usage,
   gate and verdict evidence, compact task summaries and active operations
   addressed by sequence. A single controller serializes snapshot writes
   while bounded task operations overlap. Bound stored output and normalized
   fields. Fail closed on
   malformed or incompatible state so it cannot authorize execution.
3. **Make writes atomic and durable.** Write to a temporary file in the
   destination directory, sync the file, close it, rename to the target, then
   sync the parent directory. Surface failures at each step. After an error
   following rename, the new snapshot may already be visible. Require the
   caller to reconcile before treating the operation as durable or launching
   work. Readers should see a complete old or new snapshot during a write.
4. **Persist intent, reservations and timing.** Record the operation intent
   before launching an agent, verification command or side-effecting Git
   operation. For a paid spawn, reserve the role invocation and developer
   attempt or review cycle atomically with the intent. Retain the reservation
   across interruption or launch failure. Preserve measured run and task
   active durations and the in-flight timeout allowance. When the interrupted
   duration is unknown, mark the measured totals incomplete and keep the
   conservative enforcement debit separate. Record PID or group identity,
   native session identity and cleanup proof when available. Persisted
   unresolved execution must fence new work across the state root after the
   writer lock is released. A persisted PID alone never authorizes a signal.
5. **Record immutable operation results.** Store each bounded normalized
   result as owner-only JSON keyed by operation sequence. Install and sync
   the artifact before publishing a snapshot that references it. Record the
   outcome and cleanup evidence before advancing. Readers may use the prior
   complete snapshot while a newer operation is pending. An unreferenced artifact
   left by an interrupted write cannot authorize a transition. Preserve the
   fields needed to bind a later publication intent to the task parent,
   candidate, gate and review operation IDs and expected old and new tips.

## Scope

Use the Go standard library and local disk. The durable snapshot and Git
evidence are authoritative. Logs are supplemental. MVP-05 delivers the
state and locking primitives and their tests. MVP-06 owns workflow execution,
budget enforcement, gate and verdict handling, and publication orchestration.
Follow the implementation plan for later recovery and CLI control behavior.
Use disposable fixtures and `~/tmp` for manually created temporary files.
Keep private state and real session data out of Git. Do not commit project
changes, push, merge, or run real-agent tests.

## Acceptance criteria and required tests

### TestAtomicState

- Exercise an interrupted temporary write and failures at file sync, rename
  and parent directory sync. Verify that readers see complete snapshots and
  that a failed durability step cannot authorize execution.
- Reject malformed state and incompatible versions. Verify monotonically
  increasing revisions and lock-free reads during a writer's update.
- Verify that a paid launch is gated on successful persistence of both
  intent and reservation. Check persistence of the generation, active time,
  in-flight allowance and unresolved execution across reopen.
- Verify that a snapshot can reference only an installed, synced result
  artifact, that results are immutable by sequence and that an orphaned
  artifact does not authorize progress.

### TestWriterLock

- Use separate controller processes to prove a second writer is rejected for
  the same state root, including when it targets a different run. Prove a
  later writer can acquire the same lock inode after release.
- Verify that unresolved managed execution still prevents a new launch
  after reacquisition and that readers can inspect the durable snapshot.

## Verification commands

Run from the repository root with the command prefix required by local
instructions.

```sh
go fmt ./...
go vet ./...
go test ./... -run 'TestAtomicState|TestWriterLock' -count=1
go test ./...
go build ./...
git diff --check
```

MVP-05 is complete when a second writer is rejected and no paid phase can
begin before its intent and reservation are durable. Report the checks
actually run and any remaining blocker.
