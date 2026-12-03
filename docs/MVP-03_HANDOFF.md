# MVP-03 implementation handoff for OpenCode

Implement MVP-03 in the supplied `FraOre/doit` checkout using OpenCode with
Muse Spark 1.3 Contributor. MVP-01 is the approved implementation dependency.
Read [AGENTS.md](../AGENTS.md), the [MVP-03 task](IMPLEMENTATION_PLAN.md#mvp-03--manage-one-real-subprocess-at-a-time),
the [execution contract](IMPLEMENTATION_PLAN.md#execution-contract), and the
[CLI environment contract](CLI_SPECIFICATION.md#configuration-example).
Preserve the existing bootstrap and validation behavior. Leave the focused
diff for owner review.

## Objective and deliverables

Build a shared subprocess runner for fake or future native agents and
verification commands on Darwin and Linux. It must return enough evidence
for its caller to decide whether another process may start.

1. Provide an internal runner entrypoint that accepts a context or deadline,
   resolved executable, literal argv, explicit working directory, child
   environment, stdin data when needed, and bounded output collection.
   Capture stdout and stderr independently and support incremental
   consumption. Return launch and exit status, duration, cancellation or
   timeout, output-limit information, and an explicit cleanup outcome.
2. Construct a fresh environment for each child from the approved baseline
   and explicitly inherited keys, then apply that child's overrides. Reuse
   the existing PATH and environment validation rules as appropriate.
   Keep agent overrides away from Git, verification and the other role.
   Preserve the parent environment and avoid rendering secret values in
   diagnostics.
3. Use `os/exec` for standard subprocess operations and bounded waiting
   and I/O. Use the smallest Darwin/Linux process-group mechanism needed to
   establish ownership, signal owned descendants and confirm cleanup.
   Begin cancellation at the deadline or on context cancellation, allow up
   to two seconds after TERM, then send KILL if still needed and ownership
   is established. Allow up to two further seconds to reap and drain.
4. Report whether cleanup establishes safe handoff. Leader exit, EOF or
   a closed pipe alone cannot establish that descendants have exited.
   A surviving or unverified group must yield an explicit uncertain
   outcome. Never signal unrelated processes or a PID/group whose ownership
   is uncertain. A bounded capture or drain failure must neither deadlock
   nor be mistaken for successful cleanup.

## Scope and constraints

- Implement the runner and its tests in the smallest internal package
  that supports later callers. Keep the runner independent of native
  protocol parsing, orchestration, state persistence and CLI commands.
- Use literal argv and stdin data. Do not construct an implicit shell
  command from arguments or input. Tests use controlled subprocesses and
  require no agents, credentials or paid inference.
- One managed process may be active at a time for a runner. Reject a
  competing launch before spawn, and make cleanup uncertainty an explicit
  barrier to another launch. Workflow-wide locking and recovery belong to
  later tasks.
- Follow AGENTS.md. Use `~/tmp` for manually created temporary files.
  Leave changes uncommitted. Do not push or merge.

## Acceptance criteria and required tests

### TestProcessGroupLifecycle

- A normally exiting process reports exit status and confirmed cleanup.
  A competing launch during an active invocation cannot start.
- A timed out or canceled process receives TERM. A controlled process
  that ignores TERM is escalated to KILL within the documented grace.
  Assert that deadline enforcement and output drainage finish within
  bounded time.
- Cover a grandchild holding a pipe, and a leader exiting while a
  same-group descendant is still alive. Verify safe cleanup or an explicit
  uncertainty result as appropriate, and show that uncertainty prevents a
  subsequent launch.
- Confirm that a process outside the managed group remains alive through
  cancellation and cleanup. Use readiness signals or other synchronization
  for lifecycle tests and reap the test helpers.

### TestChildIsolation

- Confirm literal metacharacters and spaces in argv, the requested
  working directory, and exact stdin bytes.
- Exercise distinct stdout and stderr data, incremental reads, and an
  output flood. Assert bounded capture and bounded completion without
  starving either stream.
- Compare two child environments with different overrides. Assert
  allowlisted inheritance, rejection of malformed values or PATH
  components, and unchanged parent state. Confirm a seeded secret does
  not appear in runner diagnostics.

## Verification commands

Run from the repository root with the command prefix required by local
instructions, when configured.

```sh
go fmt ./...
go vet ./...
go test ./... -run 'TestProcessGroupLifecycle|TestChildIsolation' -count=1
go test ./...
go build ./...
git diff --check
```

MVP-03 is done when the focused and full checks pass, the lifecycle tests
are exercised on macOS and Linux, and every runner outcome tells its caller
whether a handoff is safe. Report the checks actually run and distinguish
local results from any outstanding platform verification.
