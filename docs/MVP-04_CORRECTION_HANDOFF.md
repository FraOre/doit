# MVP-04 correction handoff for OpenCode

Implement the four blocking corrections below in the current uncommitted
`FraOre/doit` checkout. Read [AGENTS.md](../AGENTS.md), the
[MVP-04 handoff](MVP-04_HANDOFF.md), the
[workspace and approval transaction](IMPLEMENTATION_PLAN.md#workspace-and-approval-transaction),
and [ADR 0003](adr/0003-private-checkpoints-and-conservative-recovery.md).
Keep the existing internal workspace entry points and use the pinned Git
executable through the MVP-03 runner with literal argv, explicit child
environments, disabled hooks and signing, deadlines, bounded output, and
confirmed cleanup. Durable intent and recovery remain with their assigned
milestones. Leave the focused changes uncommitted for review.

## 1. Check resolved worktree containment before mutation

**Root cause.** `checkDestination` walks lexical ancestors with `os.Stat`.
When `run/tasks` points to a source subdirectory, the walk sees the target
directory and then the lexical run directory. It never sees the source root
above the target. Git can create and register a linked checkout inside the
source before any later ownership check.

**Required behavior.** Every derived store or worktree destination must
stay beneath the canonical run directory and outside the canonical source
checkout. Refuse symlinks in derived directory components, including dangling
links. Refuse a non-directory ancestor or an inconclusive filesystem check.
Refusal must precede directory creation, temp-index creation, checkout, or
worktree registration. The caller-supplied run path may use a symlink spelling
of a valid location, as in the existing contract.

**Implementation.**

1. Use `filepath.EvalSymlinks` to resolve the existing prefix of the supplied
   run path before appending missing components. Use `os.Lstat` when locating
   that prefix so dangling symlinks remain errors. Only a genuine missing
   component permits appending a suffix. Resolve symlinks before collapsing
   any following `..` component. Use `os.Stat` and `os.SameFile` on resolved
   ancestors for the source-boundary check, including case aliases.
2. Replace the derived-destination check with one shared preflight. Use
   `filepath.Rel` to establish a strict relative path from the canonical run
   directory, then walk that path with `os.Lstat`. Refuse any symlink or
   non-directory component where a directory is expected. Check source
   containment by filesystem identity along the actual existing ancestors.
   An absent tail is safe to create only after its existing prefix passes.
   Propagate permission and I/O errors. Keep the resolved run directory as
   the anchor and reject a substituted run or private store directory before
   using it as a Git working directory. Retain the bidirectional linked
   worktree ownership check for existing checkouts and validate its
   administration path beneath the actual private store.
3. Use the same preflight at store initialization, developer preparation and
   sealing, verification and review creation, review transition, and checkout
   inspection. For creation, recheck after creating parent directories and
   before launching Git. Keep the trusted local filesystem model and the
   existing source/index/ref/config preservation rules.

[Go filepath](https://pkg.go.dev/path/filepath)

**Mandatory regression tests.** Point `run/tasks` at a subdirectory of the
dirty source with the final worktree path absent. Exercise `PrepareDev`,
`EnsureVerify`, and `EnsureReview`. Each must refuse, preserve source files,
index, refs and config, and leave the private Git worktree registrations
unchanged. Repeat with an outside-run target and a dangling intermediate
symlink. Cover a symlink at the final checkout path and an existing owned
checkout reached through a substituted ancestor. Retain positive tests for
ordinary missing tails, a valid caller-supplied run alias, and case aliases of
the source on a case-insensitive filesystem.

## 2. Make Git protect ignored files during review transitions

**Root cause.** The collision scan compares Git path strings. It misses an
ignored leaf beneath a directory that the incoming tree replaces with a file.
It also misses case aliases on a case-insensitive filesystem. Git checkout
allows overwriting ignored files by default.

**Required behavior.** Reuse the stable review path only when the checkout is
owned, detached, at the caller's expected previous commit, and passes the
existing staged, tracked and non-ignored drift checks. A transition that
would overwrite ignored content must fail, preserving the old HEAD, index,
files, and symlinks. Noncolliding ignored content remains local to that
checkout. Verification and review continue to use separate checkouts.

**Implementation.** After preflight and the existing drift checks, move the
review checkout with `git checkout --quiet --detach --no-overwrite-ignore
<candidate>`. Use Git's refusal as the authoritative collision check. Remove
the custom ignored-path scan and any helper made unused by its removal.
Keep the no-move path when the candidate already equals HEAD and keep the
post-checkout ownership, identity and cleanliness check. Surface refusal
through the existing managed Git error path.

[Git checkout](https://git-scm.com/docs/git-checkout)

**Mandatory regression tests.** Independently exercise an incoming file over
a directory containing an ignored leaf, an incoming directory over an
ignored file, and a case-only collision on a case-insensitive filesystem.
For each refusal, compare the pre/post HEAD, index bytes and ignored content.
Keep the stable-path test and prove a noncolliding ignored file survives a
successful transition without appearing in the verification checkout.

## 3. Include tracked additions while sealing worktree content

**Root cause.** `Seal` inspects the developer index but starts its snapshot
index at the parent. Since a force-staged new path is absent from the parent
index, `git add --all` under that temporary index still treats it as ignored.
The commit can omit the file or incorrectly report no change.

**Required behavior.** Snapshot current worktree bytes and modes for paths
tracked by the parent or developer index, plus ordinary non-ignored new
paths. Include an intentionally staged addition even when an ignore rule
matches it. An indexed path deleted from the worktree must stay deleted.
Keep unstaged edits made after staging. Preserve the real index bytes and
retain the private-path, Git link, index flag, symlink and operation-state
refusals.

**Implementation.**

1. Keep the validated stage-zero paths from `git ls-files --stage -z` in the
   developer checkout. Use `git ls-tree -r --name-only -z <parent>` to identify
   the parent paths. Reject unsupported developer entries before any
   snapshotting.
2. Keep `read-tree <parent>` and the ordinary `git add --all` using the
   temporary index. Then select developer-index paths absent from the parent
   and from the temporary index that still exist as regular files or leaf
   symlinks. Inspect ancestors with `os.Lstat` and never traverse a symlink
   ancestor. Skip a genuinely missing path or one replaced by a directory
   or missing beneath a replacement file. The ordinary pass already
   accounts for non-ignored replacement content. Surface unexpected lookup
   errors and reject unsupported file types. Force-adding a directory would
   also stage ignored descendants and must be avoided.
3. Batch the selected leaf paths as NUL-delimited input using
   `git --literal-pathspecs add --force --pathspec-from-file=- --pathspec-file-nul`
   and `process.Spec.Stdin`, with `GIT_INDEX_FILE` set only for the temporary
   Git child. This takes the current worktree representation, including Git
   conversion and executable mode, without copying stale staged blobs.
   Run the final safety checks over the complete temporary index before
   writing the tree, creating the commit, or anchoring the attempt.

[Git add](https://git-scm.com/docs/git-add)

**Mandatory regression tests.** Force-stage an ignored file with a name
containing a newline and a pathspec metacharacter, then edit its contents and
mode. Verify the candidate and both checkouts contain the latest worktree
version and mode, while an ignored untracked sibling stays absent. Also
exercise a force-staged path subsequently deleted and one replaced by a
directory with ignored descendants. Verify identical developer index bytes
before and after sealing, including on refusal. Keep the existing path and
Git link refusal cases, verify the approved tip stays fixed, and assert that
a candidate containing only the force-staged addition is a change.

## 4. Check direct ref identity inside the publication transaction

**Root cause.** `Publish` checks the approved ref's type in one command and
updates it in another. A symbolic ref installed between them can redirect
the write. `update-ref --no-deref <ref> <new> <old>` alone protects the
referent but can replace a symbolic ref when its referent matches the
expected old OID. This behavior was verified with the files backend.

**Required behavior.** A changed candidate may update only the direct
`refs/heads/doit-approved`, from the exact expected old OID to the exact
anchored candidate OID. Refuse symbolic or changed approved, base or attempt
refs and preserve their values and types on refusal. Retain exact candidate
and task-parent checks. A no-change candidate checks the same identities and
returns the distinct no-change result without a ref update.

**Implementation.**

1. Initialize the private store with `git init --bare --ref-format=files`
   so the check can use the layout of an owned files-backend repository.
   This choice applies only to the private store. Retain the existing
   checks for IDs, the pinned base, attempt binding, and commit parentage.
2. Run one managed `git update-ref --stdin` transaction. Send `start` and
   queue `verify <base-ref> <base-OID>`,
   `verify <attempt-ref> <candidate-OID>`, and
   `update <approved-ref> <candidate-OID> <expected-old-OID>`. Precede
   each ref command with its own `option no-deref`. Use
   `verify <approved-ref> <expected-old-OID>` for no-change. Send
   `prepare` and wait for its complete acknowledgement before sending
   either `commit` or `abort`. Use the validated ref names and exact OIDs.
3. While Git holds the prepared locks, inspect the three loose ref paths
   in the verified private store. Use `os.Lstat` and a bounded read of
   regular files. Each existing loose ref must contain its expected direct
   OID. Refuse symlinks, symbolic ref text, unexpected bytes and lookup or
   read errors. A missing loose ref after successful preparation is a
   packed direct ref verified by Git against the required nonzero OID.
   Packed refs in the files backend carry direct OIDs. Let Git own the
   locks, packed-refs handling, ref writes and reflogs.
4. Add a narrow optional pipe-file input to `process.Spec` for this
   transaction. Keep byte-slice stdin and existing callers intact. Reject
   specs that supply both input modes. Use a
   caller-owned `os.Pipe`, pass its read end as the managed child's stdin,
   and use the existing stdout callback to signal a complete `prepare: ok`
   line without blocking the output pump. Keep the callback parser bounded
   and handle split chunks. The coordinator must wait on the acknowledgement,
   runner completion, or context deadline. Give pipe writes the same
   deadline, close stdin on all paths, and wait for runner result and
   cleanup. Send `abort` or close stdin on failed inspection. Report success
   only after commit acknowledgement, zero exit, complete output and
   confirmed cleanup. Treat an unconfirmed outcome after sending commit as
   uncertain and keep the existing runner fencing behavior. Do not retry
   publication automatically.

[Git update-ref](https://git-scm.com/docs/git-update-ref) ·
[Git files backend](https://github.com/git/git/blob/v2.47.3/refs/files-backend.c) ·
[Git init](https://git-scm.com/docs/git-init)

**Mandatory regression tests.** Use a fake Git wrapper to replace the approved
ref with a symbolic ref immediately before launching the actual transaction,
after its preflight. Test a target at the expected OID, using the base ref and
an unrelated ref in separate cases. Assert refusal and preserve both the
symbolic approved ref and its referent. Cover the attempt ref changing
before preparation, a foreign direct tip, a successful packed-ref
publication, and a successful ordinary publication affecting only approved.
Exercise transaction cancellation before commit and split acknowledgement
chunks using deterministic subprocess fixtures. Verify the transaction
releases locks on a confirmed abort. If straightforward, exercise no-change
success after both checkout handoffs and refusal after the expected tip
becomes stale, checking that the successful no-change result does not write
the approved ref or append to its reflog.

## Completion

Run the existing focused acceptance tests and the added regression cases,
then run the full suite, race detection, vet and build on macOS and Linux
using the configured local command prefix. Run `go fmt ./...` and
`git diff --check`. Use disposable Git repositories and `~/tmp` for
manually created temporary files. Report the checks actually run and any
remaining blocker. Leave the application diff and regression tests
uncommitted. Do not push, merge, or run real-agent tests.
