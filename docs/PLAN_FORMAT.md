# Development plan format v1

A plan is an owner-reviewed UTF-8 JSON document. The task array is ordered.
Descriptions can contain Markdown, including in fenced code blocks encoded as
JSON strings. All fields required for execution are inline. This keeps plan
approval and replay tied to one immutable input. Project code and documentation
referred to in the instructions come from the approved Git history.

## Example

```json
{
  "version": 1,
  "title": "Add the inventory command",
  "objectives": ["Provide a stable command for listing local inventory."],
  "tasks": [
    {
      "id": "inventory-list",
      "title": "List inventory in name order",
      "instructions": "Implement the list subcommand using the existing inventory loader.",
      "depends_on": [],
      "acceptance_criteria": [
        "list-order: Entries are printed in ascending name order.",
        "list-empty: An empty inventory produces no rows and succeeds."
      ],
      "constraints": ["Use the Go standard library."],
      "commit_message": "feat: list inventory in name order",
      "verification": [
        {"name": "tests", "argv": ["go", "test", "./..."], "timeout": "2m"},
        {"name": "build", "argv": ["go", "build", "./..."], "timeout": "2m"}
      ]
    },
    {
      "id": "inventory-help",
      "title": "Document the list command",
      "instructions": "Add a command example and describe its empty result in the README.",
      "depends_on": ["inventory-list"],
      "acceptance_criteria": ["help-example: The README includes a working example."],
      "constraints": [],
      "commit_message": "docs: explain inventory list",
      "verification": [
        {"name": "tests", "argv": ["go", "test", "./..."], "timeout": "2m"}
      ]
    }
  ]
}
```

## Fields and limits

| Field | Contract |
| --- | --- |
| `version` | Required integer, exactly `1`. |
| `title`, `objectives` | A nonblank title and a nonempty array of nonblank goals. |
| `tasks` | Nonempty array, maximum 256 entries. |
| `tasks[].id` | Unique ASCII slug matching `^[a-z][a-z0-9-]{0,62}$`. |
| `title`, `instructions` | Required nonblank task-specific content. Instructions describe objective, affected components, deliverables and any required tests that the executable gates alone cannot express. |
| `depends_on` | Required array of distinct task IDs. Entries may point forward; self-edges, missing targets and cycles are errors. |
| `acceptance_criteria` | Nonempty array of unique nonblank strings. The protocol uses their 1-based position as the stable criterion reference. Prefixes such as `list-order` are optional labels for humans. |
| `constraints` | Required array of nonblank strings. It may be empty. |
| `commit_message` | Required single-line Conventional Commits subject. A task creates at most one approved commit. |
| `verification` | Required array of 1–16 commands in execution order, with distinct names that follow the ID grammar. |
| `verification[].argv` | Literal argument vector, with nonempty executable and no NUL bytes. Executable is an absolute path or a basename resolved against the trusted verification PATH. Other strings may be empty. |
| `verification[].cwd` | Optional slash-separated relative path, default `.`. Resolve inside the fresh verification checkout, checking symlinks. |
| `verification[].timeout` | Optional positive Go duration string. It can reduce the configured verification timeout. The subprocess deadline also respects remaining active task and run time and stays in force after a pause request. |

Reject unknown and duplicate object keys, trailing JSON values, unsupported
versions, invalid UTF-8, and explicit nulls. IDs and command names are
case-sensitive. Arrays marked required must be present even when empty. Bound
the raw document to 1 MiB and the minimum JSON prompt envelope for any single
task to 10 KiB. That envelope includes the goals, task fields, and verification
commands. The agent protocol reserves the rest of the 16 KiB turn limit for
turn metadata and evidence. Validation reports the path to each rejected
value, with a specific cycle path when applicable.

## Approval, selection and dependency semantics

- `validate` reports the raw plan's SHA-256, the pinned source commit and the
  run approval digest. `start` requires that exact approval digest. See
  [approval inputs](CLI_SPECIFICATION.md#approval-inputs).
- The scheduler picks the first pending task in plan order whose explicit
  dependencies are approved. Validate the entire graph even in the one-task
  development slice.
- Each task starts at the current approved tip. It sees every earlier
  approved change in that linear run history. The dependency list controls
  eligibility. Authors must declare dependencies even if ordering currently
  makes them appear unnecessary.
- A task with a blocked ancestor stays pending with a dependency explanation.
  Independent tasks can start on the approved tip. An approved dependency
  refers to an actual checkpoint or an explicitly recorded no-change approval.
- Each verification command runs on a private candidate checkout with literal
  argv and no implicit shell. An explicit shell executable in argv invokes
  the owner-reviewed shell command. Gates must be repeatable against a fresh
  checkout, must exit, and must leave the candidate tree unchanged. Build
  artifacts ignored by Git can remain in the verification checkout for later
  commands in the same gate sequence. Approving a plan authorizes the sequence,
  including execution of code modified by the developer.
- Resume uses the stored plan snapshot. To apply materially different
  instructions, the owner validates and starts a new run at a chosen commit.
