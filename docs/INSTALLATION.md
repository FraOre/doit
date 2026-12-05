# Install and use doit

doit v0.1.0 targets macOS and Linux on arm64 and amd64. The module requires
Go 1.26 or newer when building from source. Native execution also requires
Git and the configured coding-agent CLIs with their own operator-managed
authentication.

## Install

After the owner publishes the release, install the tagged version with:

~~~sh
go install github.com/FraOre/doit/cmd/doit@v0.1.0
~~~

To build the checked-out source locally:

~~~sh
go install ./cmd/doit
~~~

The binary installs to $(go env GOBIN) or, when GOBIN is unset,
$(go env GOPATH)/bin. Confirm the installation:

~~~sh
doit version
doit help
~~~

The release command should print doit 0.1.0. To build a local binary with
the release version explicitly stamped:

~~~sh
go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=0.1.0" -o ./bin/doit ./cmd/doit
~~~

## Create private local configuration

Keep the plan, configuration and run state outside the target repository.
Create a private configuration template, then edit the generated file to
select the approved native CLIs, models, reasoning levels, profiles, gates
and limits:

~~~sh
umask 077
mkdir -p "$HOME/.config/doit"
chmod 700 "$HOME/.config/doit"
doit init --repo /absolute/path/to/repository \
  --config "$HOME/.config/doit/doit.local.json"
~~~

[examples/private-wrapper.sh](../examples/private-wrapper.sh) shows a
private executable wrapper. Point each configured argv at an absolute
wrapper path. Add DOIT_NATIVE_CLI to that role's approved inherit_env names
and set it to the absolute native CLI path in the launch environment. The
wrapper forwards arguments and exit status unchanged. Use role-specific
environment settings for separate OpenCode and Codex profiles. Keep
credentials in the native tools' existing credential stores; do not place
tokens in a plan, wrapper, config, or command line.

The initial compatibility baselines are OpenCode 2.4.3 and Codex CLI 0.172.0.
Start and resume perform bounded, inference-free capability checks. A
different version may continue only when the required capabilities are
established. Review [the agent protocol](AGENT_PROTOCOL.md) before changing
wrapper behavior or native profiles.

## Approve and start a plan

Review the sample plan at [examples/two-task-plan.json](../examples/two-task-plan.json),
or write a plan using [plan format v1](PLAN_FORMAT.md). Validate the exact
inputs before starting:

~~~sh
DOIT_STATE_DIR=/absolute/private/path/doit-state
DOIT_REPO_DIR=/absolute/path/to/repository
DOIT_PLAN_FILE=/absolute/path/to/plan.json
DOIT_CONFIG_FILE=/absolute/private/path/doit.local.json

doit --state-dir "$DOIT_STATE_DIR" validate \
  --repo "$DOIT_REPO_DIR" --plan "$DOIT_PLAN_FILE" --config "$DOIT_CONFIG_FILE" --json
~~~

Review the reported base commit, input fingerprints, warnings and approval
digest. Start only with that exact digest:

~~~sh
doit --state-dir "$DOIT_STATE_DIR" start \
  --repo "$DOIT_REPO_DIR" --plan "$DOIT_PLAN_FILE" --config "$DOIT_CONFIG_FILE" \
  --approve '<owner-reviewed-digest>'
~~~

The run owns its scheduling and verification. It writes checkpoints to a
private local Git store and never updates the source repository's checked-out
branch. See [the CLI specification](CLI_SPECIFICATION.md) for plan approval,
configuration and recovery details.

## Monitor, control and inspect

Run status, event logs and reports are read locally without another model
call:

~~~sh
doit --state-dir "$DOIT_STATE_DIR" status RUN_ID
doit --state-dir "$DOIT_STATE_DIR" logs RUN_ID --follow
doit --state-dir "$DOIT_STATE_DIR" report RUN_ID
doit --state-dir "$DOIT_STATE_DIR" report RUN_ID --json
~~~

Pause or stop a run with doit pause RUN_ID or doit stop RUN_ID. Resume a
safely paused run with doit resume RUN_ID. If the report identifies an
integrity hold, repair the named local state before resuming.

The report's verified checkpoint can be inspected and imported into a new
local branch for review. Follow the exact object-ID workflow in the
[README manual import section](../README.md#manual-checkpoint-import). Do not
fetch a moving approved ref into the source branch.
