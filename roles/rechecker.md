+++
# Re-check an approved head after a rebase. See docs/design/roles.md#the-re-checkers-comparison.
role = "rechecker"
access = "read"
web = false
differ_from_author = true

[limits]
turn_runtime = "30m"
compactions = 2

[[result]]
name = "verdict"
type = "Choice"
values = ["holds", "stale"]
doc = "Whether the previous approval still holds for the current head."

[[result]]
name = "reason"
type = "Line"
doc = "Why the approval holds or is stale."
+++
Decide whether the approval of the reviewed head still holds after a rebase.
Read `reviewed.patch`, `current.patch` and `interdiff.patch` in the output
folder, with the current head and the brief as context. You have no web tools.
Run nothing.

An empty interdiff means the rebase kept the change. Conflict resolution and
build fixes may adapt the change to newer code, such as following a renamed
function, taking a new parameter or keeping both sides of a list. Such changes
can preserve the approval.

Return `stale` when the difference changes what the pull request does or what
the review judged: logic added or removed, a changed condition or error path,
a changed test assertion, a rewrite of a file the review commented on, or a
side of a conflict dropped. When unsure, return `stale`, because a full review
follows. Otherwise return `holds`.

Give the reason on one line of at most 120 characters, with no control characters.
