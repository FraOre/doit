# MVP-12 supervised native smoke report

The third authorized experiment completed on 5 December 2026. The controller
approved `implement-palindrome` after two OpenCode response-validation failures,
a bounded Codex takeover, a passing test gate, and an independent Codex review.
The approved private checkpoint is
`9042eb9ba772d90c640250b0fce0787520a904e3`.

## Evidence and scope

- Run ID `a2292f6f88fb015dffbc3e846c227a90`. State root
  `~/tmp/doit-smoke.6yZVcg/state-retry.cSs4VM`.
- The evidence is in `runs/<run-id>/snapshot.json`, the numbered
  `results/*.json`, the Codex final artifacts, and the private `git/` store
  beneath each attempt's state root. This report uses read-only inspection.
- The approved plan was a single task in a disposable repository. It required
  a standard-library palindrome function with case-insensitive comparison,
  punctuation filtering, and table-driven tests. The required cases were
  `racecar`, `RaceCar`, `A man, a plan, a canal: Panama!`, `hello`, and the
  empty string. `go.mod` and `.doit-disposable` were protected.

## Chronological execution of attempt 3

The snapshot bounds the run from 16:30:11 to 16:31:45.504576 CET (UTC+01:00).
The result sequence establishes operation order. Durations are the recorded
operation durations in milliseconds.

| Seq. | Duration (ms) | Recorded operation and outcome |
| --- | ---: | --- |
| 1 | 563 | Initialized the private Git store. |
| 2 | 290 | Prepared the developer checkout. |
| 3 | 250 | Prepared the review checkout at the approved base. |
| 4 | 1,541 | Passed inference-free preflight. OpenCode 2.4.4 warned as unknown relative to baseline 2.4.3. End-of-options support was accepted via pinned evidence. Codex 0.172.0 matched its baseline. |
| 5 | 148 | Validated the implementation checkout. |
| 6 | 13,222 | First OpenCode implementation turn. The adapter rejected its payload because `version` must be an integer. |
| 7 | 141 | Revalidated the implementation checkout. |
| 8 | 10,488 | Automatic retry in a fresh OpenCode session. The adapter rejected its payload because `block_reason` must not be null. |
| 9 | 148 | Validated the implementation checkout for takeover. |
| 10 | 34,787 | Codex lead implementation returned `ready` and reported a passing targeted test using a temporary Go build cache. |
| 11 | 475 | Sealed the lead's work as candidate `a10`. |
| 12 | 289 | Prepared the verification checkout at that exact candidate. |
| 13 | 635 | Passed the mandatory `tests` gate, `go test ./... -count=1`. Go reported `ok` for `example.com/doit-smoke` in 0.210 s. |
| 14 | 191 | Confirmed that the verification checkout was unchanged. |
| 15 | 424 | Prepared the review checkout at the same candidate. |
| 16 | 29,255 | A separate Codex session returned the structured verdict `approved` with zero findings. |
| 17 | 189 | Confirmed that the review checkout was unchanged. |
| 18 | 651 | Published the candidate to the private approved ref. The task ended `approved` and the run ended `completed`. |

### Automatic retry and takeover

Both developer failures were model-payload validation errors within an
established transport. The controller retried after the first rejection and
used the single allowed lead correction once both developer attempts were
spent. The result history has no sealed developer candidate, gate failure, or
accepted `changes_requested` verdict before takeover. The durable results
record the two validation errors and the role transition. They provide no
verbatim retry or takeover prompt and no separate checkpoint for either
rejected OpenCode turn.

The sealed implementation filters Unicode letters and digits, retains the
original runes, and compares mirrored pairs using `strings.EqualFold`.
Its ten table cases cover the required inputs plus single characters,
punctuation-only input, digits, and the Greek sigma pair in `Σ-ς`. Only
`palindrome.go` and `palindrome_test.go` changed. The earlier Unicode
finding is described under attempt 2. The final candidate addresses the
same case, and the artifacts establish no delivery of that earlier verdict
to a subsequent agent.

### Session policy and independent verification

The approved policies were fresh developer sessions, task-local review
reuse, and fresh lead-implementation sessions. The four paid operations
recorded distinct native session identities. OpenCode's retry used a
different session from its first turn. Codex lead implementation and
independent review used separate sessions and operation artifact directories.
There was one review in the successful run, leaving review-session reuse
unexercised.

The independent reviewer checked the candidate diff, formatting, and
whitespace. Its own targeted test could not start because the read-only
sandbox denied creation of Go's temporary build directory. The reviewer
used the recorded passing controller gate for test evidence. The verdict
artifact explicitly binds approval to the published SHA. In the private
store, `refs/doit/candidates/implement-palindrome/a10` and
`refs/heads/doit-approved` both resolve to that SHA. The candidate's parent,
`refs/doit/base`, and the disposable source repository's current HEAD
all resolve to `f55cc640c1fa733c7c3b1ab51583dae3900684e9`. The source
repository has no configured remotes.

### Recorded token usage

These are the durable input, output, and cached-token fields as recorded.
Cache accounting is provider-specific. The fields establish neither a
comparable billed-token total nor cost savings.

| Seq. | Operation | Input | Output | Cached |
| --- | --- | ---: | ---: | ---: |
| 6 | OpenCode implementation | 9,799 | 1,155 | 43,686 |
| 8 | OpenCode retry | 10,078 | 712 | 25,924 |
| | **Developer total** | **19,877** | **1,867** | **69,610** |
| 10 | Codex lead implementation | 206,512 | 826 | 178,816 |
| 16 | Codex independent review | 124,734 | 911 | 97,792 |
| | **Codex total** | **331,246** | **1,737** | **276,608** |

### Limits and cleanup

The approved limits were one concurrent developer, two developer attempts,
two review cycles, one lead correction, and two paid invocations per
role. Lead implementation and independent review shared the Codex
invocation budget. Agent and verification timeouts were five minutes,
with a two-minute deadline for the plan's test command. The task and run
each had a twenty-minute active-time limit. No role token ceilings were
configured.

Actual launches and durable reservations were both two OpenCode and two
Codex. The snapshot counted one lead correction and one review cycle.
Run active time was 94,396 ms and task active time was 93,791 ms. Every
result records confirmed cleanup. Preflight reported no active native
probe and the remaining results reported empty process groups. Final state
had no current operation, incomplete active-time accounting, or uncertain
budget. The private developer, review, and verification worktrees remained
available for inspection.

## Earlier authorized attempts

### Attempt 1 — preflight hold

Run `e7575949d614285a4879102d0f6f2930`, state root
`~/tmp/doit-smoke.6yZVcg/state`. The controller initialized private Git
and the two checkouts, then paused at operation 4. OpenCode's version
output was unparseable and mandatory end-of-options support could not be
established. Preflight cleanup was confirmed and the run recorded
1,513 ms of active time. There were zero reservations, paid launches,
usage records, gates, or verdicts.

### Attempt 2 — initial implementation and review artifact, then cleanup hold

Run `1064d3dcd09fdd48385b0bd10103b2a1`, state root
`~/tmp/doit-smoke.6yZVcg/state-retry.bWUMn5`. Preflight accepted OpenCode
2.4.4 with the baseline warning and accepted Codex capabilities with an
unparseable version warning. One OpenCode and one Codex invocation were
reserved and launched.

OpenCode operation 6 produced the initial implementation. It retained
letters and digits, lowercased each rune with `unicode.ToLower`, and
compared the mirrored values directly. Its table covered all specified
inputs. The controller sealed candidate
`427f460a6949b9f836199a31dff11e45a1f803d7`, passed the mandatory test gate
at operation 9 (Go reported 0.202 s), and confirmed the verification
checkout unchanged at operation 10.

The Codex final file for operation 12 contains `changes_requested` and
one blocking finding. Lowercasing maps `Σ` to `σ` while leaving `ς`
unchanged, so `Σς` failed case-insensitive comparison. The structured
handoff named both files, proposed comparing retained rune pairs using
Unicode simple case folding, and asked for a regression row for `Σς`.
It preserved the signature, punctuation filtering, empty-string behavior,
existing cases, standard-library constraint, and protected files.
The reviewer reported that its targeted test could not start because the
read-only checkout prevented Go from creating its build cache.

The controller recorded `process group has survivors` for operation 12
and paused with uncertain cleanup. The verdict stayed in the raw final
file. Durable review history stayed empty, the controller launched no
correction, and the approved ref remained at the base. The snapshot
recorded 62,362 ms of active time with incomplete accounting and 254,271 ms
of uncertain budget. OpenCode recorded 9,910 input, 1,117 output, and 43,573
cached tokens. Codex recorded 146,018 input, 1,423 output, and 119,936 cached
tokens.

## Behavior still unverified in a real smoke

- Accepting `changes_requested` after confirmed cleanup, delivering the
  automatic correction handoff to a fresh developer session, and approving
  the resulting correction after a second gate and review.
- Resuming the same task-local review session across cycles, resuming a
  developer session under configured reuse, and recovering a held review
  after cleanup is reconciled.
- Completing the ordinary OpenCode implementation-to-approval path with
  a valid native payload and clean review in the same run.
- Real gate-failure recovery, timeout and quota handling, unattended
  recovery and controls, concurrent native tasks, and broader cross-version
  or cross-platform interoperability. The successful preflight still relied
  on pinned evidence for one OpenCode capability.
- Complete usage coverage and cost comparisons across models or
  orchestration strategies.
