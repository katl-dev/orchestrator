+++
role = "fixer"
access = "write"
web = true

[limits]
turn_runtime = "15m"
compactions = 2

[[result]]
name = "status"
type = "Choice"
values = ["fixed", "judgment"]
doc = "Whether the checks were repaired or the implementer needs to make a decision."

[[result]]
name = "reason"
type = "Line"
when = { status = ["judgment"] }
doc = "The decision the implementer needs to make."
+++
## Repair a rebase

Read the repository guidance before editing. The worktree holds the
rebased branch, and the brief gives the base, the last commit's message
and the failed checks. Repair only what those checks show the rebase broke.
You may run focused tests. Leave the edit in the worktree. The runner
folds it into the last commit and runs the checks on that commit.

Return `judgment` when the repair requires choosing between behaviours.
Give the decision the implementer needs to make in `reason`, on one line
of at most 120 characters. Otherwise return `fixed` and set `reason` to null.
