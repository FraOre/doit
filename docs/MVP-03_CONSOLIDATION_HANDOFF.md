# MVP-03 consolidation handoff for OpenCode

Complete the MVP-03 correction in the supplied `FraOre/doit` checkout. Read
[AGENTS.md](../AGENTS.md), the [MVP-03 handoff](MVP-03_HANDOFF.md) and the
[approved execution contract](IMPLEMENTATION_PLAN.md#execution-contract).
This correction covers the subprocess runner and its tests. Leave the focused
diff uncommitted for review and use `~/tmp` for manually created temporary files.

## Canonical implementation

Keep **`internal/process`** and its `Runner.Run(ctx, Spec) (Result, error)`
interface. It follows the package boundary in the approved architecture,
reports launch errors separately from guard errors, records TERM and KILL
outcomes, and already owns explicit pipe closure on a failed drain. Its
current lifecycle paths still require the corrections below.

`internal/runner` also provides useful pieces. Its bounded stream snapshots
can be collected safely even while a drain is incomplete, it reports the
leader's terminating signal and byte counts, and its Unix code lives behind
platform-specific files. Use the smallest parts that help the canonical
implementation meet the contract. Retain one result model. For bounded
capture, keep the canonical per-stream truncation flags, and preserve
incremental observation, independent streams, exact stdin, literal argv,
working directory, and explicit environment isolation.

`go list` and the import search show zero production callers of either
package. The runner's external tests import `internal/runner`, while the
process tests are in-package. The validation command's Git subprocesses
use their existing separate implementation. Preserve that path in this task.
Move any unique regression coverage into `internal/process`, then remove
`internal/runner` entirely. A compatibility shim would have no callers.

## Repository evidence

Both trees are untracked and absent from the Git index and commit history.
The reflog and worktree list show the MVP-03 branch based on the approved
MVP-02 commit and one registered checkout. File creation timestamps place
`internal/process` around 13:31 and `internal/runner` around 13:33 local
time. This establishes apparent creation order only. The repository
contains no evidence that identifies the authors or establishes overlap.

## Verification of the earlier findings

The existing macOS race-enabled tests passed in both packages. The
independent deadline probe below still fails in both packages.

- Both launch paths reject a nil environment and pass an explicitly empty
  environment as empty.
- Both reject a context that is already canceled or expired before launch.
- The new descendant tests exercise KILL after TERM causes the leader to
  exit. The current escalation achieves the expected result in those cases,
  but group ownership is still unsafe as described below.
- The late-output tests exercise the original drain issue. The process
  implementation joins the stream pumps after closing the read ends. The
  runner implementation uses synchronized, copied snapshots. Keep the
  race-free behavior and close the read ends on the bounded abort path.

## Blocking lifecycle corrections

### Keep the deadline active until the invocation settles

Both implementations stop selecting on the context or deadline once the
leader's `Wait` result arrives. An independent macOS probe launched a leader
that exited successfully and left a same-group descendant holding stdout.
With a 400 ms invocation timeout, both returned after about two seconds
with `TimedOut=false`. The descendant had kept the invocation active.

Keep deadline and context cancellation observable while the group or pipes
remain unsettled. When the invocation deadline wins, record timeout and enter
managed cancellation while ownership is established. If ownership cannot be
established, record timeout and uncertain cleanup and fence subsequent
launches. A naturally exited leader with surviving descendants is never
enough evidence for a safe handoff. Keep the separate grace that bounds
cleanup after cancellation.

### Establish signal ownership through the final signal

Both implementations call `cmd.Wait` concurrently with group signalling.
After collecting the wait result, they use a numeric PGID liveness check
followed by KILL. Reaping releases the leader's ID. A successful liveness
probe on that number does not demonstrate that a later signal still
addresses the original group.

Coordinate exit observation, signalling and reaping in the canonical
lifecycle. Preserve the leader or another owned group identity until the
last possible group signal. If the standard subprocess primitives need a
small Darwin/Linux helper for that guarantee, isolate only that mechanism
in platform-specific files. For example, observe leader exit without
releasing the group identity until the cancellation decision is settled.
Once identity is released, use an absence check only for cleanup evidence
and never send a signal by that stale numeric ID. Return uncertain and
fence when ownership or absence cannot be shown.

### Enforce one cleanup bound after escalation

The current process cancellation path gives leader reaping, stream
draining and group absence separate full waits after KILL. Use one
absolute two-second post-KILL deadline shared by all three. Give TERM
up to its separate two-second grace. Bound stream shutdown even when a
reader or incremental observer has failed to settle. Close owned pipe
ends on abort, take synchronized capture snapshots if a pump is still
unsettled, and mark cleanup uncertain. Do not start a later subprocess
from an uncertain outcome. Preserve the documented Docker `--init`
guidance and keep a conservative group-absence check.

## Regression coverage and completion

- Keep `TestProcessGroupLifecycle` and `TestChildIsolation` in the
  canonical package. Preserve successful and nonzero exits, busy and
  fenced launch denial, TERM and KILL, descendant-held pipes, a surviving
  group with closed pipes, and an unrelated process remaining alive.
- Carry over canceled and already expired context checks, explicit-empty
  versus omitted environments, late output after bounded drain, output
  flood and incremental independent streams. Exercise the late-output
  case under the race detector. Preserve the seeded-secret diagnostic
  check and argv, working directory and stdin assertions.
- Add the leader-exits-before-deadline probe to the canonical lifecycle
  tests. Check that the deadline remains active during drain, and test
  that a TERM-ignoring descendant is handled without signalling a group
  after its ownership has been released. Assert that post-KILL cleanup
  shares one bound, with reasonable scheduling tolerance in the tests.
- Verify that the canonical runner is the only package implementing the
  MVP-03 contract, the existing CLI and validation tests continue to pass,
  and neither production code nor tests import the removed package.

```sh
go fmt ./...
go vet ./...
go test ./internal/process -run 'TestProcessGroupLifecycle|TestChildIsolation' -count=1
go test -race ./... -count=1
go test ./...
go build ./...
git diff --check
```

Exercise the focused suite on macOS and Linux. Use an init process if
running Linux in Docker. Report observed platform results and any
remaining blocking defect. Use fake subprocesses only.
