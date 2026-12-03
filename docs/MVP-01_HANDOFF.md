# MVP-01 implementation handoff for OpenCode

Implement MVP-01 in the supplied `FraOre/doit` checkout. You are the
implementing developer using Muse Spark 1.3 Contributor through OpenCode.
This task is approved and has no implementation dependencies. Read
`AGENTS.md` before editing, preserve existing documentation changes, and
leave your changes uncommitted for owner review.

## Objective

Make doit a buildable Go CLI with stable help and version output. Add
credential-free CI so later tasks have working build and test checks from
the start.

## Scope and deliverables

| File | Deliverable |
| --- | --- |
| `go.mod` | Declare module `github.com/FraOre/doit` and language version `go 1.26.0`. Use the standard library. |
| `cmd/doit/main.go` | Provide the command entry point and direct dispatch for `help` and `version`. Keep argument handling testable with explicit stdout, stderr and an integer exit status. Leave process exit to `main`. |
| `cmd/doit/main_test.go` | Add a deterministic, table-driven `TestVersionAndHelp` for the acceptance cases below. |
| `.github/workflows/ci.yml` | Run on pushes and pull requests with read-only repository permissions. Check Go `1.26.x` on Linux and macOS and the current stable Go line on Linux. Use the official checkout and Go setup actions, with checkout credential persistence and Go dependency caching disabled. Run the four repository checks below and fail on tracked Go formatting drift. [Checkout action](https://github.com/actions/checkout) · [Setup Go action](https://github.com/actions/setup-go) |
| `README.md` and `CHANGELOG.md` | Document that help, version and CI are available. Keep the remaining CLI commands clearly labeled as planned. Add the bootstrap and CI under Unreleased. |

Everything needed for this task fits in the files above. Plan parsing,
configuration, agent adapters, subprocess management, state, Git workspace
creation, and workflow execution begin in later tasks.

## CLI acceptance criteria

All lines end in a newline. Success writes only to stdout and returns
exit code `0`. Invalid usage writes only to stderr, returns `2`, and
identifies the bad command, topic or extra argument. The output must be
stable across platforms and independent of installed agents and credentials.

| Arguments | Expected behavior |
| --- | --- |
| No arguments or `help` | Print the top-level help below. |
| `help help` | Print `Usage: doit help [COMMAND]`. |
| `help version` | Print `Usage: doit version`. |
| `version` | Print `doit dev`. This is the deterministic version for the bootstrap. |
| `help unknown` | Reject the unknown help topic. |
| `help version extra` or `version extra` | Reject extra arguments. |
| `unknown` or a planned command such as `start` | Reject the command as unknown. |

```text
Usage: doit <command>

Commands
  help [COMMAND]  Show help
  version         Show the doit version
```

The CI job must run formatting, vet, tests and build on both target
operating systems. Place `git diff --exit-code -- '*.go'` immediately
after `go fmt ./...` in CI to fail if formatting rewrites tracked Go
source. Use the same command sequence for each CI matrix entry.

## Required automated tests

In `TestVersionAndHelp`, call the argument handler directly through buffers.
Cover every row above. Assert exit status, stdout and stderr separately.
Check that top-level help is identical for empty argv and `help`, that the
version and topic output match exactly, and that errors mention the rejected
input. Tests run without agent executables, network requests or provider
credentials.

## Verification commands

Run these commands from the repository root. Apply the shell-command prefix
in the repository's local instructions when it is configured.

```sh
go fmt ./...
go vet ./...
go test ./cmd/doit -run '^TestVersionAndHelp$' -count=1
go test ./...
go build ./...
go run ./cmd/doit help
go run ./cmd/doit version
git diff --check
```

Use the handler tests to verify the program's exit code `2`. The `go run`
commands above check the executable entry point on successful paths.

## Constraints and definition of done

- Write code, comments and documentation in English. Use idiomatic Go
  and keep the command handler small.
- Use zero third-party Go dependencies. Keep CI independent of agent
  authentication and paid inference.
- Use `~/tmp` for any manually created temporary working files. The
  documented checks need no manually created temp files.
- Stop at the bootstrap scope. The advanced Convergence Engine is outside
  the MVP. Preserve the approved plan and technical contracts.
- All acceptance cases and local checks must pass. Report the specific
  checks you ran, the result, and whether CI was observed or remains
  unverified. Leave the focused diff for the owner. Do not commit, push,
  merge or run native agent integration tests as part of this task.
