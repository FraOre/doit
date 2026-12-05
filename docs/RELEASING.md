# Release preparation and native smoke instructions

This document describes a local v0.1.0 release candidate. CI does not publish
binaries or invoke paid agents. Publishing or pushing the release requires
separate owner approval.

## Build the four supported binaries

Build from a clean, signed release commit with Go 1.26 or newer. These
commands produce binaries without cgo and stamp the public version:

~~~sh
mkdir -p dist
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=0.1.0" -o dist/doit-darwin-arm64 ./cmd/doit
CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=0.1.0" -o dist/doit-darwin-amd64 ./cmd/doit
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=0.1.0" -o dist/doit-linux-arm64 ./cmd/doit
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -buildvcs=false -ldflags "-s -w -X main.version=0.1.0" -o dist/doit-linux-amd64 ./cmd/doit
~~~

Run the matching binary's version subcommand on a matching host and confirm
it prints doit 0.1.0. Generate and publish checksums only after owner
authorization and final artifact review.

## Local release gate

Before tagging or publishing, run the common checks, complete deterministic
and race suites, and the cross-build matrix:

~~~sh
go fmt ./...
git diff --exit-code -- '*.go'
go vet ./...
go test ./... -count=1
go test -race ./...
go test ./... -run '^TestMVPFailureMatrix$' -count=1
go build ./...
~~~

CI runs the deterministic suite on native macOS and Linux and builds all
four supported targets. The native smoke test is skipped by default; confirm
the default skip with:

~~~sh
go test ./... -run '^TestRealNativeSmoke$' -count=1 -v
~~~

## Early native smoke harness

The [MVP-12 handoff](MVP-12_HANDOFF.md) contains the guarded harness command
and required disposable-repository setup. The [smoke report](MVP-12_SMOKE_REPORT.md)
records the three already-authorized attempts and the integration paths they
established. Reuse that evidence. Do not rerun it as part of routine CI or
release preparation.

Any future real-agent experiment requires separate explicit owner
authorization for that experiment, approved profiles, a benign task, a
disposable Git repository with its .doit-disposable marker, an isolated
private state directory, and fixed per-role invocation and time budgets.
Use only the opt-in TestRealNativeSmoke path after authorization. Stop on
the first hold or budget limit and preserve the resulting state for
inspection. The opt-in flag and a passing deterministic test are not
authorization to incur inference.

## Local tag and publication

After owner acceptance, create an annotated signed tag on the approved
release commit and verify it locally:

~~~sh
git tag -s v0.1.0 -m "doit v0.1.0"
git verify-tag v0.1.0
~~~

Upload binaries, checksums and release notes only after separate owner
approval. This task prepares local commits and verification evidence; it does
not push or publish.
