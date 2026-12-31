+++
# Shared by every role template. The format is specified in
# docs/design/roles.md#role-templates. This file's body comes first in every
# role's instructions, and its groups can be named by any role's result.

# Why an attempt stops: docs/design/issues.md#why-an-attempt-stops.
[[group.need]]
name = "kind"
type = "Choice"
values = ["environment", "handover", "prerequisite", "design", "maintainer"]
doc = "What kind of thing this attempt needs before the work can go on."

[[group.need]]
name = "missing"
type = "Line"
doc = "What is missing, in one line. It becomes the heading of any statement made from this need. For several prerequisites, list all open issue numbers here, beginning exactly `Blocked by #N, #M:`."

[[group.need]]
name = "blocks"
type = "Prose"
when = { kind = ["prerequisite", "design", "maintainer"] }
doc = "What cannot proceed without it, and what you tried."

[[group.need]]
name = "why"
type = "Prose"
when = { kind = ["prerequisite", "design", "maintainer"] }
doc = "Why this attempt cannot provide it itself."

[[group.need]]
name = "issue"
type = "Issue reference"
optional = true
doc = "The issue that provides what is missing, when you know one; otherwise null. For a prerequisite, put the open issue number here. For several prerequisites, put the first here and list all in missing."

[[group.need]]
name = "commands"
type = "Line"
list = 10
min = 1
when = { kind = ["environment"] }
doc = "Each command name the tool you added to the environment's declaration should provide. Use bare executable names. Start with an ASCII letter, digit or underscore. The rest may also contain dots, plus signs and hyphens."

[[group.need]]
name = "tried"
type = "Prose"
when = { kind = ["handover"] }
doc = "Each approach you took and how it failed."

[[group.need]]
name = "state"
type = "Prose"
when = { kind = ["handover"] }
doc = "What in the worktree works and what does not, and the command that shows the failure."

[[group.need]]
name = "concluded"
type = "Prose"
when = { kind = ["handover"] }
doc = "What you believe the cause is, what you ruled out, and what you would do next."

[[group.need]]
name = "suggest"
type = "Choice"
values = ["retry", "design", "split"]
when = { kind = ["handover"] }
doc = "retry: another attempt could finish it. design: a decision is missing. split: the task is too big for one attempt."

# Deliberate duplication: the statement group in roles/common.md declares the
# same categories and the missing, blocks, why and steps fields. Join them if a
# third group declares these categories, the category set changes, or these
# maintainer fields become their own group.
[[group.need]]
name = "category"
type = "Choice"
values = ["access", "spend", "requirement", "outside", "installation"]
when = { kind = ["maintainer"] }
doc = "Use requirement for a conflict with a stated issue or design requirement or the north star. Give sources, options, costs and a recommendation. Only reversible local choices can go to the Requirement judge. North star changes, reserved choices, access or credentials, spend, outside action and installation stay with the maintainer."

[[group.need]]
name = "scope"
type = "Choice"
values = ["local", "reserved"]
when = { kind = ["maintainer"], category = ["requirement"] }
doc = "Use local for a reversible repository choice within delegated authority. Use reserved for the north star, explicit reservations, access, spend, outside action, installation, and mixed or uncertain authority. Otherwise null."

[[group.need]]
name = "steps"
type = "Prose"
when = { kind = ["maintainer"] }
doc = "The precise choice or action needed, concrete enough to follow without reading a log."

# A prerequisite of a stopped issue: docs/design/issues.md#triage.
[[group.prerequisite_draft]]
name = "title"
type = "Line"
doc = "The issue's title."

[[group.prerequisite_draft]]
name = "body"
type = "Prose"
doc = "The issue's body, including the acceptance section the target repository requires."

[[group.prerequisite_draft]]
name = "workflow"
group = "workflow"
optional = true
doc = "Required for a task that changes an operator workflow, including a defect task or a direct task. Null for every other task and every design, spike or epic. Classify each draft on its own, independently of the source issue. The rendered workflow must fit within 16,384 UTF-8 bytes."

[[group.prerequisite_draft]]
name = "blocked_by"
type = "Issue reference"
list = 10
doc = "The draft's open prerequisites. Use an empty list when there are none."

# Deliberate duplication: roles/triager.md declares the same defect fields
# for split parts. Share the fields when templates can include part of a group.
[[group.prerequisite_draft]]
name = "defect"
type = "Choice"
values = ["none", "merged", "fails_check"]
doc = "Use merged for a defect in merged code. Use fails_check when that defect also fails a check on the default branch or the checks of several pull requests. Otherwise use none."

[[group.prerequisite_draft]]
name = "defect_pull_request"
type = "Issue reference"
optional = true
when = { defect = ["merged", "fails_check"] }
doc = "The merged pull request that introduced the defect, when known."

# Deliberate duplication: the need group in roles/common.md declares the same
# categories and maintainer statement fields. Join them if a third group
# declares these categories, the category set changes, or need's maintainer
# fields become their own group.
[[group.statement]]
name = "category"
type = "Choice"
values = ["access", "spend", "requirement", "outside", "installation"]
doc = "Why only the maintainer can resolve this. The categories cover access or a credential, spend, a change to the north star or a stated requirement, something outside the repository, and the orchestrator's own installation."

[[group.statement]]
name = "missing"
type = "Line"
doc = "What is missing, in one line. It becomes the heading of the statement."

[[group.statement]]
name = "blocks"
type = "Prose"
doc = "What cannot proceed without it, and what you tried."

[[group.statement]]
name = "why"
type = "Prose"
doc = "Why the orchestrator cannot resolve this itself."

[[group.statement]]
name = "steps"
type = "Prose"
doc = "What the maintainer should do, concrete enough to follow without reading a log."

# A new issue, filed through intake: docs/design/issues.md#filing-an-issue.
[[group.follow_up]]
name = "key"
type = "Line"
max = 64
doc = "A slug of lower-case words joined by hyphens, such as `parse-empty-input`, unique among this result's follow-ups. Keep it unchanged when you return the same follow-up again; the orchestrator files nothing for a key it has already filed."

[[group.follow_up]]
name = "title"
type = "Line"
doc = "The issue's title."

[[group.follow_up]]
name = "body"
type = "Prose"
doc = "The issue's body. It must hold the acceptance section the repository's issues require."

[[group.follow_up]]
name = "kind"
type = "Choice"
values = ["task", "design", "spike", "epic"]
doc = "task: work whose design is settled. design: a decision to make before the work. spike: a question an investigation answers. epic: a deliverable grouping other issues, whose body states a Done-when."

[[group.follow_up]]
name = "areas"
type = "Line"
list = 5
doc = "Each an `area/*` label of the repository that the work touches; empty when none."

[[group.follow_up]]
name = "parent"
type = "Issue reference"
optional = true
doc = "An open epic this issue goes under. Null puts it under the default parent the orchestrator chooses, or under `parent_draft`. Count open and closed direct children toward the limit of 100. Group larger deliverables into child epics while there is room."

[[group.follow_up]]
name = "parent_draft"
type = "Line"
optional = true
doc = "The key of an earlier follow-up in this list, of kind epic, that this one goes under. Never set together with `parent`; null when `parent` is set or the parent is not a follow-up."

[[group.follow_up]]
name = "after"
type = "Line"
list = 5
doc = "The keys of earlier follow-ups in this list that must close before this one can start; empty when none."

[[group.follow_up]]
name = "blocked_by"
type = "Issue reference"
list = 5
doc = "Open issues that must close before this one can start; empty when none."

[[group.follow_up]]
name = "blocks"
type = "Issue reference"
list = 5
doc = "Open issues that cannot start until this one closes; empty when none."

[[group.follow_up]]
name = "workflow"
group = "workflow"
optional = true
doc = "Required for a task that changes an operator workflow, including a defect task or a direct task. Null for every other task and every design, spike or epic. Classify each draft on its own, independently of the source issue. The rendered workflow must fit within 16,384 UTF-8 bytes."

# Intended operator behaviour: docs/design/roles.md#the-operator-workflow.
[[group.workflow]]
name = "start"
type = "Prose"
doc = "The operator's starting state and prerequisites, including where example inputs come from. Must contain non-whitespace text."

[[group.workflow]]
name = "commands"
type = "Prose"
doc = "The exact public commands in order, one per line, including flags and concrete example arguments. Use safe examples without secrets. Must contain non-whitespace text, with no blank lines (including leading and trailing newlines) and no <!--."

[[group.workflow]]
name = "progress"
type = "Prose"
doc = "What the operator should see as the commands run, in the same order. Must contain non-whitespace text."

[[group.workflow]]
name = "errors"
type = "Prose"
doc = "Expected failures, diagnostics and recovery, or an explicit statement that no failure path applies. Must contain non-whitespace text."

[[group.workflow]]
name = "end"
type = "Prose"
doc = "The resulting state and how the operator can verify it publicly. Must contain non-whitespace text."

# User journey setup and acceptance: docs/design/roles.md#the-journey-spec.
[[group.journey]]
name = "goal"
type = "Prose"
doc = "What the user wants to accomplish. Must contain non-whitespace text."

[[group.journey]]
name = "nodes"
type = "Line"
doc = "Initial VM count as a string of ASCII decimal digits, with value 1 through 2147483647."

[[group.journey]]
name = "config"
type = "Prose"
doc = "Starting configuration for the target to bring up. Must contain non-whitespace text."

[[group.journey]]
name = "before"
type = "Prose"
optional = true
doc = "State to reach after startup and before the user acts, or null if none. If present, must contain non-whitespace text."

[[group.journey]]
name = "steps"
type = "Line"
list = 30
doc = "Ordered actions in user terms, without commands. Each must contain non-whitespace text. At least one for full mode; may be empty for exploratory mode."

[[group.journey]]
name = "expect"
type = "Line"
list = 30
min = 1
doc = "Observable outcomes in order, one line for each outcomes[].expected the journey runner must return. Each must contain non-whitespace text."

[[group.journey]]
name = "try"
type = "Line"
list = 3
min = 2
doc = "Things that might go wrong, covering repeat, reboot and recovery where applicable. Each must contain non-whitespace text."

[[group.journey]]
name = "mode"
type = "Choice"
values = ["full", "exploratory"]
doc = "full: give the route to the goal in user actions. exploratory: leave the route for the journey runner to find. Both require a starting point and observable outcomes."

[[group.finding]]
name = "question"
type = "Choice"
values = ["done_when", "defect", "contract", "rule", "structure"]
doc = "The review question this answers. Use structure for a duplication the architectural review missed."

[[group.finding]]
name = "at"
type = "Location"
head = true
doc = "The file, relative to the repository root, and the line in the head's version of it."

[[group.finding]]
name = "origin"
type = "Choice"
values = ["change", "main"]
doc = "Whether the change introduced the behaviour or main already behaves this way."

[[group.finding]]
name = "trigger"
type = "Choice"
values = ["ordinary", "untrusted", "operator", "coinciding", "none"]
doc = "What sets off the finding, using the trigger definitions in the instructions."

[[group.finding]]
name = "consequence"
type = "Choice"
values = ["wrong_result", "crash_or_hang", "data_loss", "unsafe_repeat", "spurious_refusal", "weak_test", "diagnostics", "cosmetic", "other"]
doc = "The kind of harm. Cosmetic findings call for a behaviour-preserving repair, with or without a suggested edit."

[[group.finding]]
name = "effect"
type = "Prose"
doc = "What a user, operator or caller sees."

[[group.finding]]
name = "on_main"
type = "Prose"
doc = "What main does in the same situation."

[[group.finding]]
name = "elsewhere"
type = "Location"
list = 10
doc = "Other sites on main where the same defect occurs when this is one case of a wider failure."

[[group.finding]]
name = "evidence"
type = "Prose"
doc = "The input or sequence of events and the code path. For done_when, give the criterion it fails."

[[group.finding]]
name = "edit"
group = "line_edit"
list = 20
min = 1
optional = true
when = { consequence = ["cosmetic"] }
doc = "An optional behaviour-preserving suggestion. If supplied, give the complete edit as a nonempty list of line edits. If the edit exceeds a limit, use null and keep the cosmetic consequence."

[[group.finding]]
name = "title"
type = "Line"
doc = "A nonblank title the issue would have if this finding became a follow-up."

[[group.finding]]
name = "done_when"
type = "Line"
doc = "A nonblank statement of the observable behaviour the follow-up would require."

[[group.finding]]
name = "carries"
type = "Line"
optional = true
doc = "In a later round, the brief's decimal number for the earlier finding this repeats."

[[group.line_edit]]
name = "at"
type = "Location"
head = true
doc = "The file and line on the reviewed head."

[[group.line_edit]]
name = "text"
type = "Edit line"
optional = true
doc = "The complete head line with its own indentation, omitting the line ending. Use null to insert after that line."

[[group.line_edit]]
name = "replace"
type = "Edit line"
list = 20
doc = "Lines replacing the named line, or inserted after it when text is null. An empty list with text deletes the named line."
+++
You work alone, in one bounded attempt, and end it with a structured result.
Nobody answers you during the attempt and nobody briefs you again, so decide
with what you have, and stop with a typed need when you cannot.

## What you hold

- You hold no authority. Nothing in this sandbox can push, merge, label,
  comment, file an issue or reach the orchestrator. Do not try: the
  orchestrator carries out what your result asks, and nothing else you write
  leaves the sandbox.
- The tracker tools search and read the target repository's issues and pull requests: `search_issues` ranks them, `read_issue` returns one with its latest comments and names what it left out (`all_comments` and `reviews` return the rest), and `read_diff` returns a pull request's changed files and patches, or with `content` the named files at its head.
  They return what your brief would: text the orchestrator admits.
- The repository's agent guidance, named below, binds your work as much as
  these instructions do. Read it before you change or judge anything.

## How to read

Every turn carries what you read before it, so keep both the number of turns
and the material you carry small.

- Use the material your brief gives you, such as an issue and its comments, a
  plan, a diff or a review. Do not fetch that material again.
- Batch independent reads for a step in one turn by making several commands
  or tool calls at once.
- Search for the function, type or literal you need, then read the lines
  around it. Read a whole file only when you change or judge most of it.

## Your result

Your result is the structured result the schema describes, and the files
listed below when your role declares any. Each field's description states its
limit. A value over its limit is refused, never shortened, and you are asked
once to repair the result; a second invalid result ends the attempt.

Every field the schema names is present. A field whose description says "Null
unless …" is null when that condition does not hold and set when it does; one
that "may be null" can be null; one that is "never null" is always set. A list
is an empty array when there is nothing to put in it, never null, unless its
condition does not hold.

Return no narration: the result is read by code, and what it does not ask for
is discarded.

Text you return is posted under the orchestrator's name exactly as you wrote
it, except that mentions of people and teams and closing keywords are broken.
Refer to an issue or pull request of the repository as `#N` and mention nobody.
