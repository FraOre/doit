# MVP-12 handoff for supervised native-agent integration

Wire the accepted OpenCode and Codex adapters into the supervised single-task
harness and prepare the first disposable native smoke experiment. Follow
[AGENTS.md](../AGENTS.md), the [MVP-12 implementation plan](IMPLEMENTATION_PLAN.md#mvp-12--run-the-configured-single-task-native-experiment),
the [agent protocol](AGENT_PROTOCOL.md), and the [CLI specification](CLI_SPECIFICATION.md).
The compatibility baselines are OpenCode 2.4.3 and Codex CLI 0.172.0.
[ADR 0001](adr/0001-native-deterministic-orchestration.md#experimental-evidence)

**Status** The third authorized native smoke completed on 5 December 2026
with a passing gate, independent approval, and private publication after
bounded Codex takeover. The [smoke report](MVP-12_SMOKE_REPORT.md) records
all three attempts and the paths still awaiting real-agent evidence.

## Harness integration

- Wire `init` to create the private local configuration template, refuse
  overwrite, and warn before writing to a tracked or unignored location.
  Wire both native adapters through the existing single-task controller and
  managed runner. Keep native execution inside the supervised harness.
- Run bounded, inference-free adapter probes before the first paid launch
  on start or resume. Use the approved executable, wrapper, worktree and
  profile. Record actual versions and capability evidence, warn on unknown
  versions, and recheck all approved fingerprints after the probes before
  reserving any paid turn. Missing mandatory capabilities, approval drift,
  native protocol incompatibility or uncertain cleanup hold the
  run before another agent launches.
- Render bounded prompts from the approved task and operation context.
  Carry a self-contained correction handoff or bounded gate evidence into
  fresh correction turns. Require the gate-pass summary in review prompts
  and bound supplemental gate details. Bind review to the immutable candidate
  and record the observed native session synchronously through the controller. Default
  to fresh developer turns and task-local review reuse. Apply the approved
  alternatives and require exact native resume evidence.
- Give each Codex operation a private artifact directory and a new operation
  ID. Preserve the exclusive claim, preexisting-output rejection and
  post-cleanup final-file checks. Keep review and lead implementation
  sessions separate. Preserve the controller's single-writer, reservation,
  deadline, verification and candidate-publication boundaries.

## Fake acceptance before the smoke

- Use recorded or pinned-source-backed fixtures for both native protocols.
  `TestNativeAdapterFlow` must exercise sequential development, verification
  and structured review. Cover fresh correction handoffs, resumed review,
  configurable session reuse, compatible unknown versions, missing mandatory
  capability, incompatible native output, exact invocation accounting and
  approval drift before inference. Assert that an unsafe outcome prevents
  the next launch.
- Prove that default tests skip `TestRealNativeSmoke`, that the opt-in harness
  refuses a non-disposable target and that its fixed limits are enforced.
  Run `go test ./... -run TestNativeAdapterFlow` and record the fake results.

## First supervised native smoke

- Obtain **separate explicit owner authorization for this experiment before
  launching either paid agent**. Confirm the disposable repository, benign
  task and approved profiles with the owner. Implementation approval and the
  test opt-in flag do not constitute authorization to incur inference.
- Run under supervision with private workspaces and the managed runner.
  Use at most two OpenCode invocations and two Codex invocations, at most
  five minutes per subprocess, and at most twenty minutes of total active
  time. Stop on a hold, candidate approval, or budget exhaustion. Run the
  experiment once per authorization, with no automatic rerun.
- Use the guarded command below after authorization. Record actual versions,
  invocation counts, gate result, verdict or hold, and any behavior left
  unverified. If authorization is pending, record the experiment as pending
  and preserve the fake acceptance evidence.

## Supervised smoke inputs

Both the fake acceptance flow and the opt-in experiment call the same
single-task controller with the native adapters. The controller records
capability evidence before paid work, reserves each turn durably, and uses
its existing checkout, gate, and private publication flow. Its results
distinguish reserved turns from subprocesses that actually started.

Prepare a new standalone Git repository with one initial commit, no
remotes, and a clean working tree. Add a regular `.doit-disposable`
marker containing `disposable`. Keep the plan and private config outside
the repository. Use a single deterministic task and an empty owner-only
state directory with mode `0700`. Set the approved configuration's
`developer_invocations` and `reviewer_invocations` to at most 2 each,
`agent_timeout` and `verification_timeout` to at most `5m`, and
`task_timeout` and `run_timeout` to at most `20m`. Lead implementation
shares the Codex review budget.

Use the installed native ID for OpenCode Go Muse Spark 1.3 Contributor with
`reasoning` set to `xhigh`. Point the developer entrypoint and its
role-specific environment at the owner's isolated personal OpenCode
profile. Set the reviewer model to `gpt-6.2-sol` with `reasoning` set to
`medium` and select the approved Codex profile independently. Use a PATH
consisting of absolute directories.

Set `DOIT_REAL_SMOKE_REPO`, `DOIT_REAL_SMOKE_PLAN`,
`DOIT_REAL_SMOKE_CONFIG`, and `DOIT_REAL_SMOKE_STATE` to those absolute
paths. Obtain the approval digest without agent inference.

```sh
go run ./cmd/doit --state-dir "$DOIT_REAL_SMOKE_STATE" validate \
  --repo "$DOIT_REAL_SMOKE_REPO" --plan "$DOIT_REAL_SMOKE_PLAN" \
  --config "$DOIT_REAL_SMOKE_CONFIG"
```

After the owner explicitly authorizes this experiment, set
`DOIT_REAL_SMOKE_APPROVAL_DIGEST` to that exact digest and run once under
supervision. The test claims the approved private state directory before
starting the controller. Preserve the directory and its claim after any
outcome.

```sh
DOIT_REAL_AGENT_TESTS=1 DOIT_REAL_SMOKE_AUTHORIZATION=1 \
  go test ./... -run '^TestRealNativeSmoke$' -count=1 -timeout=25m -v
```

Separate owner authorization applies to each future paid experiment.
