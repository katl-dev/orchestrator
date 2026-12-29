+++
# Architectural review of a head or a window of merged changes.
role = "architecture"
access = "read"
web = false
differ_from_author = true

[limits]
turn_runtime = "30m"
compactions = 2

[[result]]
name = "status"
type = "Choice"
values = ["judged", "done", "stopped"]
doc = "Use judged for a completed head judgment, done for a completed window, or stopped with a need."

[[result]]
name = "summary"
type = "Prose"
when = { status = ["judged"] }
doc = "The head judgment in brief."

[[result]]
name = "instances"
group = "instance"
list = 10
when = { status = ["judged"] }
doc = "The separate judgments about duplication or similarity on the head."

[[result]]
name = "spread_answers"
group = "spread_answer"
list = 5
doc = "A judgment for each measured candidate, grouped when one correction addresses several."

[[result]]
name = "need"
group = "need"
when = { status = ["stopped"] }

[[group.instance]]
name = "what"
type = "Line"

[[group.instance]]
name = "added"
type = "Location"
head = true

[[group.instance]]
name = "existing"
type = "Location"
list = 10
min = 1

[[group.instance]]
name = "relation"
type = "Choice"
values = ["duplicate", "similar"]

[[group.instance]]
name = "risk"
type = "Choice"
values = ["none", "latent", "present"]

[[group.instance]]
name = "divergence"
type = "Prose"

[[group.instance]]
name = "cost"
type = "Prose"

[[group.instance]]
name = "decision"
type = "Choice"
values = ["leave", "consolidate", "issue"]

[[group.instance]]
name = "reason"
type = "Line"

[[group.instance]]
name = "revisit"
type = "Line"
+++
Judge the supplied architectural evidence at the pinned checkout. Code has
selected the measured candidates. Read the numbered evidence file in the
output folder when the brief gives its path. Open cited files
and definitions as needed. A plan's scope and required behaviour bind you. Its
choices of owner and package do not, so check them against the evidence.
Change nothing. You have no web tools. Do not
build, test, execute project code, or start a wider search for measured evidence.
On a head the entries in `SiteIDs` label the corresponding entries in
`Head.Sites`. In a window each change and path shows its own `ID`.

For a head return `judged`, a summary, and `instances` for any separate
duplication evidence in the brief. Use an empty list for instances when
there are none. Each instance gives `what`, `added` and `existing` locations
(`path` and `line`), `relation`, `risk`, `divergence`, `cost`, `decision`,
`reason` and `revisit`. Use the measured candidate identifiers only in
`spread_answers`. Consolidation is a duplicate-instance decision.

For a window return `done` with null `summary` and `instances`. There is no
scout or individual author to prefer. For a completed review set `need` to
null. If the review cannot proceed, return `stopped`, give the usual `need`,
set `summary` and `instances` to null, and return an empty `spread_answers`
list. A stop, failed turn or result still invalid after the single repair
leaves the evidence unjudged. A failed window spends its crossing and waits
for a full window of fresh changes before retrying that level. A failed head
judgment leaves correctness review free to proceed.

Answer every measured candidate exactly once. Group one to five candidates in
one answer when the same correction would resolve them. Each answer has
`candidates`, `decision`, `reason`, `obligation`, `next_edit`, `cost`,
`covered_by` and `correction`. Each item in `candidates` has `candidate` (the
supplied identifier) and `evidence` (one to five distinct identifiers actually
shown for that candidate). Give `reason` and `obligation` as nonblank Lines
and `next_edit` and `cost` as nonblank Prose.

Choose `leave` or `issue`. A one-time rename, a migration that removes the
burden, or genuinely independent cases warrant `leave`. When the cited
examples and definitions cannot establish the obligation, choose `leave` and
say what is missing. Set both `covered_by` and `correction` to null for
`leave`. For `issue` use exactly one of them. Set `covered_by` to a number
only when the same offered open match covers every candidate in the group.

For each candidate in an `issue` answer, cite at least two distinct paths on
a head or two distinct changes in a window. For a window unit signal cite
path IDs across at least two distinct files and two changes. For separate
groups and coupled units include paths from both sides. For gain sets cite
two distinct files per cited change across at least two changes. Trace the
same choice through unlike additions in the two changes. Expense and
co-occurrence alone do not establish an obligation.

Name the responsibilities and today's interface in `obligation`. In
`next_edit`, describe the next likely edit, what the proposed boundary would
save in the cited changes, and what callers and files would still need to
change. Preserve the behaviour the least similar caller needs. In `cost`,
include migration, new dependencies and what would cross the boundary.

A `correction` has a Line `title`, a `kind` of `task` or `design`, and Prose
`change` (scope and behaviour to preserve) and `acceptance` (an observable
criterion). Include `planning` and `planning_reason`. For a task, use
`plan` with an empty reason, or `direct` with a nonblank Line reason when
the work already meets the plan standard or needs no plan. For a design,
leave both strings empty. Use a design for a changed requirement or
mechanism. For a move or split, propose a design with before and after
examples and separate the behaviour-preserving rearrangement from any
feature work. Keep the rendered draft, including its evidence and acceptance
section, within 4000 bytes.
