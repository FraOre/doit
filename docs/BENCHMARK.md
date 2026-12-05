# Paired manual-versus-doit benchmark protocol

This protocol compares one manual run with one doit run on the same bounded
work. It measures observed workflow and usage; it does not estimate provider
billing or generalize from one pair.

## Freeze the pair

- Choose a clean base commit and prepare two separate disposable clones from
  it. Use the same ordered two-task plan, acceptance criteria, constraints,
  verification commands, timeout limits and review policy in both clones.
- Use the same developer and reviewer roles, model IDs, reasoning levels,
  native CLI versions, profile permissions and relevant project context.
  Record the executable identities and config fingerprints without copying
  environment values or credentials into the report.
- Run doit with concurrent_developers set to 1 for a sequential comparison.
  Keep the approved invocation, correction, review and time limits equal to
  the manual budget.
- Use the same gates and acceptance decision in each run. A manual reviewer
  must not review their own implementation. Keep the two checkouts isolated
  so one run cannot supply code or context to the other.

## Manual run

Follow the plan task order. Give the developer the same task instructions and
context that the doit developer receives. Run the required targeted checks,
then the same full verification gates. Have the independent reviewer inspect
the exact candidate and issue the same structured approved,
changes_requested or blocked decision. Carry a complete correction
handoff into each fresh correction turn. Stop at the same role and time
limits; record any owner intervention.

## doit run

Validate the plan and config against the selected base, record the approval
digest, and start the run once. Do not edit the source checkout while the
run is active. Observe it through status, logs and report; record any
pause, resume or recovery intervention. Import an approved checkpoint only
after verifying its reported object ID.

## Record and compare

For each run, capture:

- Final task dispositions, approved checkpoint and changed files.
- Gate results, review outcomes, correction cycles, blocked tasks and owner
  interventions.
- Developer and reviewer invocations, including reserved versus started
  calls where available.
- Input, output, cached and reasoning token observations by role, plus
  incomplete, partial or unattributed coverage.
- Measured active time and elapsed wall time. Keep process time and
  uncertainty debits separate when available.

Compare correctness and acceptance first. Then report observed invocations,
token fields and timing side by side. Do not add cached or reasoning tokens
to input/output totals, treat partial usage as complete, infer exact cost, or
claim a general cost reduction from one pair. Repeat the paired protocol on
additional representative tasks before drawing broader conclusions.
