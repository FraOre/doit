# MVP-04 implementation handoff for OpenCode

Implement MVP-04 in the supplied `FraOre/doit` checkout using OpenCode with
Muse Spark 1.3 Contributor. MVP-02 and MVP-03 are the implementation
dependencies. Read [AGENTS.md](../AGENTS.md), the [MVP-04 task](IMPLEMENTATION_PLAN.md#mvp-04--seal-and-publish-private-git-candidates),
the [workspace and approval contract](IMPLEMENTATION_PLAN.md#workspace-and-approval-transaction),
and [ADR 0003](adr/0003-private-checkpoints-and-conservative-recovery.md).
Preserve the existing validation and process behavior. Leave the focused
diff uncommitted for owner review.

## Objective and deliverables

Build internal Git workspace primitives that let verification and review
inspect the same immutable candidate. Approved work advances a private ref
and unfinished work stays available for inspection.

1. **Initialize the private Git store.** Use a caller-supplied run directory
   outside the source checkout. Initialize a private bare repository with
   the source's object format. Fetch the exact validated local base commit
   into `refs/doit/base` and initialize `refs/heads/doit-approved` there.
   Verify the fetched object ID. Avoid remote configuration, alternates,
   hard links, source checkout changes, recursive submodule fetch and
   automatic maintenance. Reuse MVP-02 validation and its pinned Git
   executable and source inputs. Reject partial or shallow sources and
   submodules at the selected base.
2. **Prepare and inspect task worktrees.** Record the expected approved
   parent and create a detached developer worktree from it at a persistent
   task path. Validate canonical ownership, expected HEAD and Git operation
   state before acting on a worktree. Check staged, deleted and untracked
   paths using NUL-delimited Git output so unusual filenames are handled
   correctly. Reject unexpected commits, merge or rebase state, path
   escapes and leaked private runtime files. Preserve the developer's
   files and index on refusal.
3. **Seal a candidate.** Use a temporary index initialized from the task
   parent and snapshot the complete tracked and non-ignored work product
   from the developer worktree. Include additions, removals and mode
   changes. Reject new Git links and known private runtime or credential
   paths, including `.doit/` and real `.env` files. Guard the real index
   from writes. Write the tree and create a single-parent private commit
   with the approved task subject. Anchor the candidate at a private
   attempt ref before returning its object ID. If the tree equals the
   parent's tree, return the parent as an explicit no-change candidate
   that still requires verification and review.
4. **Create and verify clean candidate checkouts.** Create a fresh detached
   verification checkout and a separate detached review checkout, both at
   the exact candidate commit. The review path is stable for the task.
   Provide checks for expected HEAD, index, clean tracked content and
   unexpected non-ignored paths before and after each handoff. Keep
   ignored scratch outputs confined to verification. If a checkout's
   ownership or contents are suspect, preserve it and return an error.
5. **Expose the private publication primitive.** The caller supplies the
   approved candidate and expected old tip after it has verified and
   reviewed the exact candidate and durably recorded intent. Verify task
   parent and candidate identity. Advance only
   `refs/heads/doit-approved` with compare-and-swap `git update-ref`.
   A foreign approved tip must remain unchanged. For a no-change
   candidate, verify the expected tip and return a distinct success
   outcome without moving the ref. Candidate sealing alone must never
   move the approved ref.

## Constraints

- Use the standard library, Git plumbing and literal argv. Use the
  canonical MVP-03 runner for managed Git subprocesses, with deadlines,
  bounded output and explicit child environments. Disable hooks and
  signing for doit-owned Git operations. Do not inherit Git repository,
  index or configuration overrides. Apply any temporary-index override
  only to its intended private Git child.
- Check destination containment and worktree ownership before mutations.
  Keep the source checkout, index, refs and configuration intact even
  when it is dirty. Do not clean, reset, merge, or otherwise discard user
  work. Preserve blocked or suspect task work. Keep candidate and approved
  refs distinct.
- Keep orchestration, review verdict parsing, verification execution,
  durable publication intent and recovery in their assigned later tasks.
  MVP-04 supplies the Git primitives and their evidence. It does not add
  a public command, talk to an agent, or publish to the source repository.
- Use `~/tmp` for manually created temporary files. Use disposable
  test-owned Git repositories for fixtures. Do not commit project changes,
  push, merge or run real-agent tests.

## Acceptance criteria and required tests

### TestPrivateCheckpoint

- Start with a dirty source repository. Snapshot its relevant worktree
  content, index, refs and configuration before the operation and prove
  they are unchanged afterward. Confirm the private store uses the pinned
  base and has no configured remote or alternates.
- Seal additions, deletions and mode changes, including at least one
  filename requiring NUL-safe handling. Prove the developer index is
  unchanged. Prove that ignored developer-only files and unfinished work
  are absent from candidate checkouts.
- Assert that verify and review checkouts match the same candidate ID and
  are separate. A candidate ref must leave the approved tip unchanged
  until the caller requests publication.
- Exercise no-change candidates, unsafe path or symlink escapes, Git
  links, and private path rejection. Exercise successful expected-tip
  publication and a foreign-tip CAS failure. Confirm the foreign tip
  and unfinished work survive.

### TestWorktreeDrift

- Reject a moved HEAD, an active merge or rebase, and staged or unstaged
  changes that violate the applicable handoff invariant. Keep ordinary
  developer edits eligible for sealing.
- Detect tracked and unexpected non-ignored scratch changes. Confirm
  ignored verification output stays confined to that checkout and that
  drift prevents an unsafe handoff.
- Verify that suspect paths and worktrees are preserved on error and
  that a candidate or worktree with the wrong identity cannot advance
  the private approved ref.

## Verification commands

Run from the repository root with the command prefix required by local
instructions, when configured.

```sh
go fmt ./...
go vet ./...
go test ./... -run 'TestPrivateCheckpoint|TestWorktreeDrift' -count=1
go test ./...
go build ./...
git diff --check
```

MVP-04 is done when a dirty disposable source can produce a private
checkpoint, verification and review see exactly the published candidate,
and isolation and drift failures preserve existing work. Report the
checks actually run and any concrete blocker.
