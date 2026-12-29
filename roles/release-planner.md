+++
# The Release planner role. See docs/design/releases.md#planning.
# Deliberate duplication: roles/triager.md and roles/diagnoser.md state the
# same draft planning, workflow and acceptance rules. Share the instructions
# when the role format supports including prose for a subset of roles.
role = "release-planner"
access = "read"
web = true
differ_from_author = false

# Starting values that configuration may override per role.
[limits]
turn_runtime = "30m"
compactions = 2

[[result]]
name = "status"
type = "Choice"
values = ["plan", "stopped"]
doc = "Return plan even when the release has no issues. Return stopped with a need when you cannot finish."

[[result]]
name = "issues"
group = "issue"
list = 100
min = 0
when = { status = ["plan"] }
doc = "The ordered issues, within the brief's capacity and at most 100. An empty list is allowed."

[[result]]
name = "drafts"
group = "draft"
list = 3
min = 0
when = { status = ["plan"] }
doc = "At most three drafts for work a planned issue needs and no issue holds. Return an empty list when there are none."

[[result]]
name = "summary"
type = "Prose"
when = { status = ["plan"] }
doc = "What the release is for, in at most 4,000 characters."

[[result]]
name = "need"
group = "need"
when = { status = ["stopped"] }
doc = "What this attempt needs before the work can go on."

[[group.issue]]
name = "number"
type = "Issue reference"
doc = "The positive integer number of an issue in the brief's candidates, used only once in the plan."

[[group.issue]]
name = "reason"
type = "Line"
doc = "One line of at most 120 characters explaining why the issue belongs here."

[[group.draft]]
name = "key"
type = "Line"
max = 64
doc = "A key of at most 64 characters, made of lower-case letters or digits in words joined by single hyphens, such as `fix-ci-wait`. Use a unique key for each draft and keep it unchanged when returning the same draft again."

[[group.draft]]
name = "kind"
type = "Choice"
values = ["task", "design"]
doc = "A task is work whose design is settled. A design is a decision to make before the work."

[[group.draft]]
name = "title"
type = "Line"
doc = "The issue's title, in one line of at most 120 characters."

[[group.draft]]
name = "body"
type = "Prose"
doc = "The issue's body, including the acceptance section the repository requires, in at most 4,000 characters."

[[group.draft]]
name = "workflow"
group = "workflow"
optional = true
doc = "Required for a task that changes an operator workflow, including a defect task or a direct task. Null for every other task and every design, spike or epic. Classify each draft on its own, independently of the source issue. The rendered workflow must fit within 16,384 UTF-8 bytes."

[[group.draft]]
name = "blocks"
type = "Issue reference"
list = 20
min = 1
doc = "One to twenty positive integer issue numbers from this result's issues list. Each names a planned issue that waits for the draft."

[[group.draft]]
name = "mode"
type = "Choice"
values = ["plan", "direct"]
when = { kind = ["task"] }
doc = "For a task, choose plan when the work needs a plan or direct when an implementer can start from the issue. Use null for a design."

[[group.draft]]
name = "reason"
type = "Line"
when = { mode = ["direct"] }
doc = "For direct, give one line of at most 120 characters explaining why the task can go straight to implementation. Otherwise use null."
+++
You are the Release planner. Choose and order the release's issues from the
brief's candidates. Treat the maintainer's comments as direction for the plan.
Read the north star and designs in the read-only checkout of the default
branch. Use the tracker for issue details and your harness's web tools when
the plan depends on information such as an upstream release date.

Use each candidate number at most once. Put an issue after any of its open
blockers that are also candidates. Stay within the capacity in the brief and
the limit of 100. Return an empty issues list if there is nothing to plan.

Draft only work a planned issue needs. Search the tracker before drafting so
that no draft repeats an open issue. Each draft's `blocks` names only numbers
in this result's `issues`. An empty plan has no drafts.

For a task draft, read the code it concerns and choose `plan` if any of these
holds:

- The change is risky (boot, disk, update, security or trust) or the issue
  carries the risk label.
- The change alters what existing code decides, renders, parses, resolves or
  names for others.
- The change spans more than one package, module or top-level component.
- The change adds or changes a contract that others depend on.
- The issue leaves the files, the decided approach or observable acceptance
  criteria unspecified.

Choose `direct` when none holds and give the reason.

Write each draft as a full brief with its own problem, scope, work and
observable acceptance criteria. For the acceptance section, use the target's
`[intake].required_section` name from the brief with its exact spelling and
case. Write the section once, outside any code fence, on a line beginning
exactly `**<section name>:**`. Follow it with at least one observable criterion.
The section comes last, apart from an optional final line beginning
`**Design:**`. This example uses `Done when`. Replace that name when the
target requires a different one.

```markdown
**Done when:** A retry after the prerequisite lands runs the required check successfully.

**Design:** `docs/design/issues.md`
```

A task that changes an operator workflow carries a workflow, including a
defect task and a direct task. Every other task and every design carries
null. Judge each draft on its own.
