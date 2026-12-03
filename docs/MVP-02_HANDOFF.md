# MVP-02 implementation handoff for OpenCode

Implement MVP-02 in the supplied `FraOre/doit` checkout using OpenCode with
Muse Spark 1.3 Contributor. MVP-01 is approved and is the only implementation
dependency. Read [AGENTS.md](../AGENTS.md), the [plan format](PLAN_FORMAT.md),
the [CLI specification](CLI_SPECIFICATION.md), and the flags in the
[agent protocol](AGENT_PROTOCOL.md#invocation). These contracts define the
accepted schemas, defaults, limits and flags. Preserve the existing
bootstrap behavior and leave the diff for owner review.

## Objective and deliverables

Implement `doit [--state-dir DIR] validate --plan FILE [--repo DIR]
[--config FILE] [--base REV] [--json]`. Validating a plan produces the
inputs and digest that a later `start` implementation can use to confirm
the owner's approval.

1. Add strict, bounded JSON readers and typed plan and config validation.
   Enforce required fields, exact types and versions, documented defaults,
   UTF-8, document and per-task envelope limits, durations, field bounds,
   literal argv, environment rules and adapter CLI argument allowlists.
   Reject duplicate or unknown keys at any depth, trailing JSON values and
   explicit null except where the config permits null token limits. Preserve
   meaningful distinctions between an omitted field, an empty array, and null.
   Include a field path in input diagnostics.
2. Validate the entire dependency graph. Accept valid forward references.
   Reject duplicate task IDs, duplicate dependency entries, missing targets
   and self or multi-task cycles. Report the offending path with a concrete
   cycle when applicable. Retain the approved task array order. Validate
   every task and its gate list before returning the approval digest.
3. Resolve the repository root and full base commit ID through bounded,
   read-only local Git operations. Use explicit argv with safe revision
   handling. Reject shallow or partial sources and submodules at the
   selected base. Resolve explicit plan, config and repo paths from the
   invoking directory, and use the specified defaults for config, base and
   state root. Normalize the state root without creating it. Require an
   absolute local state path outside the source and reject escapes through
   symlinked ancestors. Validate the gate working directory's relative path
   shape here. Real checkout containment and symlink checks for gate working
   directories belong to the verification runner.
4. Resolve and fingerprint Git, developer, reviewer and verification
   executables using the trusted PATH applicable to each command. Resolve
   basenames and absolute paths as specified. Keep environment overrides
   per child and leave the parent environment intact. Hash exact plan and
   config bytes and resolved executable contents. Build the SHA-256 approval
   digest with the exact field order, NUL separators and final NUL in the
   CLI specification. Expose a reusable typed validation result with
   plan bytes, effective configuration, canonical paths, commit ID and
   fingerprint evidence for later start handling.
5. Wire `validate` and its help topic into the CLI. Keep success output on
   stdout and diagnostics on stderr. Human output lists the approval digest
   and input fingerprints. JSON output uses `version: 1`,
   `approval_digest`, `plan_sha256`, `config_sha256`, `base_commit` and
   `task_order` in approved plan order. Exit `0` for success and `2`
   for bad usage or invalid input. Keep environment values out of all
   diagnostics and rendered output. Update the README to show `validate`
   as available.

## Constraints

- Use the Go standard library and add packages only where an actual caller
  needs them. Use small, directly testable validation and resolution code.
- Validation can read Git and files. It must leave the repository, index,
  configuration, state root and worktrees untouched. Keep Git local and
  noninteractive. Validation must not execute either agent or any
  verification command.
- Keep orchestration, runtime start and approval enforcement, workspace
  creation, agent probes, subprocess infrastructure and scheduling for the
  tasks that own them. Verify digest sensitivity here through the reusable
  validation API.
- Follow the repository's English-language and Git rules. Use `~/tmp`
  for manually created temporary files. Leave changes uncommitted and avoid
  pushes, merges and paid inference.

## Acceptance criteria and required tests

### TestRunValidation

- Exercise a valid multi-task input with a forward dependency in human and
  JSON CLI modes. Verify exact base resolution, expected machine fields,
  deterministic task order, valid defaults and reproducible output.
- Cover self and multi-task cycles, missing and duplicate dependencies,
  duplicate task IDs and malformed or oversized inputs. Include unsupported
  versions, missing required values, nested duplicate keys, unknown keys,
  wrong field types, disallowed nulls, invalid UTF-8 and trailing JSON.
  Exercise document and per-task prompt envelope limits and config bounds.
- Cover invalid gate working directories, non-executable or unsafe
  executable paths, relative and empty PATH entries, forbidden CLI extras,
  unsafe state paths and symlink escapes. Cover a shallow, partial or
  submodule source using controlled Git fixtures.
- Use a local test repository and fake executable files. Use launch
  sentinels to show neither an agent nor a gate executes, and check that
  validation leaves Git status and refs unchanged and creates no state or
  worktrees. Check stdout, stderr and status for CLI misuse and invalid
  input. Include a secret sentinel and verify it appears in neither output
  stream.

### TestApprovalDrift

- Independently compute the expected digest for one fixture from the
  documented field sequence. Revalidation of unchanged inputs yields the
  same digest.
- Independently change exact plan bytes, exact config bytes, base commit,
  state path, and executable path or contents. Assert that each applicable
  change changes the digest. Verify that role and verification command
  ordering follows the specified digest sequence.

## Verification commands

Run from the repository root with the repository's shell-command prefix
where configured.

```sh
go fmt ./...
go vet ./...
go test ./... -run 'TestRunValidation|TestApprovalDrift' -count=1
go test ./...
go build ./...
git diff --check
```

MVP-02 is done when these checks pass, the accepted CLI and digest behavior
have automated coverage, and the typed validation result is usable by a
later `start` without reimplementing the contract. Report the checks
actually run and any remaining concrete blocker.
