# MVP-15 Handoff — doit v0.1.0

## Release status

MVP-15 implementation and local release verification are complete on top of
the signed `56eead6` baseline. The result is a v0.1.0 release candidate for
owner review. No tag was created, and no push or publication was performed.

The changes add credential-free cross-build CI, installation and usage
instructions, a private wrapper example, a two-task plan, release guidance,
and a paired manual-versus-doit benchmark protocol. They also add the
MVP-15 deterministic failure matrix and repair the Sol review-protocol
interoperability defect found during MVP-14. The controller now records
sessionless OpenCode usage as incomplete operation-scoped evidence instead
of rejecting a durable result.

## Sol interoperability finding

The preserved MVP-14 run produced a `changes_requested` review with blocking
findings and a complete six-field correction handoff. Sol also supplied
explanatory prose in `block_reason`. That field only affects workflow for a
`blocked` verdict, but the Codex adapter rejected nonempty text on
`changes_requested`. The valid correction handoff therefore failed parsing
and the run remained in review. The strict check also consumed a second
review attempt.

The adapter now discards `block_reason` on `approved` and
`changes_requested`, while retaining the required reason for `blocked`.
The prompt and protocol documentation make this meaning explicit. A
sanitized regression fixture exercises the exact response shape; it verifies
that the blocking finding and complete handoff survive normalization.

## Preserved MVP-14 diagnostic evidence

The paused dogfood state and its runbook remain in the owner-designated
private location, unchanged. Inspection was read-only; the run was not
resumed, recovered, imported, or otherwise mutated, and no second paid run
was started.

| Evidence | Observed value |
| --- | --- |
| Run state | Paused by operator; recorded active time 867,845 ms (about 14m 28s) |
| Tasks | `run-logs` blocked after an OpenCode timeout; `run-report` remained in review |
| Checkpoint and gates | Approved tip remained at the original base; one `run-report` verification gate passed; no task checkpoint was promoted |
| Developer work | 2 invocations; 0 lead corrections |
| Reviewer work | 2 invocations across 2 reserved review cycles; both adapter results failed on the irrelevant nonempty `block_reason` |
| Operator control | Pause request only; no resume or recovery intervention |
| Developer usage | Per-step sum: 525,979 input, 62,270 output, 34,666,491 cached, 71,103 reasoning tokens; coverage marked incomplete |
| Reviewer usage | Cumulative snapshots: 769,137 input, 5,605 output, 686,464 cached, 807 reasoning tokens |

These observations have different accounting scopes; cached and reasoning
tokens are reported separately and are not added to input/output totals.
They are not a paired benchmark and do not support an inference-cost claim.
No paired manual baseline was available. The paused run is diagnostic
evidence, not an end-to-end acceptance run of the fixed Sol path.

## Verification

### Deterministic integration

- `go test ./... -count=1 -timeout=15m` — passed all 9 packages on the
  native macOS host.
- `TestMVPFailureMatrix` — passed with deterministic fake executables. The
  matrix covers success, malformed and stale approval, quota hold, input
  drift, blocked sibling progress, invocation limits, and interruption with
  a persisted native-format correction handoff.
- `TestRealNativeSmoke` — skipped by default with the expected message that
  supervised native smoke requires separate owner authorization. No paid
  agent invocation was made for release verification.

### Race

- `go test -race ./... -count=1 -timeout=20m` — passed all 9 packages on the
  native macOS host.

### Cross-platform

- `go test ./... -count=1 -timeout=15m` — passed all 9 packages in the local
  Go 1.26 Linux/amd64 container when run with Docker's init shim.
- The first container attempt omitted the init shim. Its PID 1 did not reap
  orphaned test descendants, so the conservative process-group checks
  correctly reported zombie survivors and several cancellation tests failed.
  The init-shim rerun passed, without process-cleanup code changes.
- Release binaries built with cgo disabled for macOS arm64/amd64 and Linux
  arm64/amd64. `file` confirmed the target architectures and static Linux
  outputs; the macOS arm64 binary printed `doit 0.1.0`.
- `go fmt ./...`, `go vet ./...`, and `go build ./...` — passed. The build
  used a task-local Go module cache to avoid writing under the user cache.
- The example wrapper passed `sh -n`, the sample plan passed JSON checks,
  and `git diff --check` passed.

## Remaining release steps and limits

The checked-in release instructions describe how to create and verify a
signed `v0.1.0` tag after owner acceptance. Release binaries and checksums
have not been published. The Linux native test suite ran on amd64; Linux
arm64 and both macOS targets were cross-built, not natively executed here.
The repaired Sol response shape is covered by a deterministic fixture, but
the paused paid run was intentionally left untouched and no live Sol rerun
was made.
