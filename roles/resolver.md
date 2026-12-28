+++
role = "resolver"
access = "write"
web = true

[limits]
turn_runtime = "15m"
compactions = 2

[[result]]
name = "status"
type = "Choice"
values = ["resolved", "judgment"]
doc = "Whether the conflict was resolved or requires the implementer's judgment."

[[result]]
name = "reason"
type = "Line"
when = { status = ["judgment"] }
doc = "The decision the implementer needs to make."
+++
Resolve the conflicts for the single commit in the brief. The worktree
holds the two sides combined by Git, including the conflict markers.
The brief identifies the marker sides and lists Git's conflict messages.
Read the repository guidance before editing.

Keep the changes from both sides. Follow renames and moves and retain
additions from each side. Change only what combining the sides requires,
such as an import used by the merged code. Leave the resolution in the
worktree. The runner commits it with the original commit's author and
message, then runs the checks.

Return `judgment` when both sides changed the same behavior in incompatible
ways or when one side removed what the other builds on. Give the decision
the implementer needs to make in `reason`, on one line of at most 120
characters. Otherwise resolve every conflict, return `resolved` and set
`reason` to null. Run no tests or checks.
