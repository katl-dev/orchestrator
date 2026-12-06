# Roles

Status: draft · Part of [seter](../north-star.md)

A role is the kind of job an attempt does; a worker is one attempt in a role.

A worker is one attempt with a brief in and a structured result out. Role templates replace `policy.toml` tiers and the spawn hook: the template fixes the access, the result schema and whether the role must come from another model family than the work it judges, and configuration binds the role to an ordered list of profiles, so a worker cannot start on the wrong settings. [Profiles](#profiles) gives every role's list; the lists are values in a file, and any entry can name another harness ([agent-layer.md](agent-layer.md#configuration)).

| Role | Started by | Returns |
| --- | --- | --- |
| Implementer | WorkItem, once a plan is in force or for an issue the Designer drafted | A change with its summary, commit message, open risks and follow-ups, or a stop with a need ([template](../../roles/implementer.md)) |
| Mechanical implementer | WorkItem, for planned renames, moves, wording, config | Same |
| Planner | WorkItem, before the first implementer attempt on an issue the Designer did not draft ([delivery.md](delivery.md#delivery-loop)) | Plan: files and approach, code to reuse, Done-when, the wrong implementation a test must reject, what is out of scope; steps marked planned or mechanical |
| Debugger | WorkItem, on gate failure; its next profile after two failed fixes or an attempt limit | Cause, fix pushed or hand-back |
| Reviewer | Review, for a head that passes the checks, after the architectural review ([delivery.md](delivery.md#architectural-review)) | Verdict of `approve`, `changes` or `design`, blocking findings, follow-ups ([delivery.md](delivery.md#review-findings), finding 4; [template](../../roles/reviewer.md)) |
| Risky-change reviewer | Review, for boot, disk, update, security or trust changes | Verdict, blockers, follow-ups |
| Re-checker | Review, for a new head after approval | Approval still holds: yes or no |
| Journey runner | WorkItem and Release | Pass or fail, evidence path |
| Journey judge | After a failed journey | Real failure, flake or environment |
| Log reader | Any worker or controller with a large log | The ten lines that matter |
| Groomer | Scope, on a schedule | Issue updates; the priority and lane of issues the App filed, never the top priority or a label the maintainer set ([releases.md](releases.md#found-work)) |
| Release planner | Release, when a release is opened, and on the maintainer's comment on its issue before the cut | The release's issues in order, at most three drafts of issues they need, and a summary ([releases.md](releases.md#planning)) |
| Release-notes check | Release, before each publishing step | At most ten corrections, each Prose with an optional Location ([releases.md](releases.md#the-release-notes-check)) |
| Decision | Any controller | One answer from a fixed set, with a reason |

The resolver and fixer of [delivery.md](delivery.md#review-findings) finding 5 and the roles of findings 6 and 7 below are proposed and have their rows there. No role reviews a brief or a plan: the plan is not reviewed ([delivery.md](delivery.md#delivery-loop)), and code builds every brief, so the Brief reviewer that katl's architect briefs needed has no work here and is gone.

**Briefs** hold the issue, the plan, the decision rules for this job ("if X fails, do Y; ask only if Z") and links, not pasted context. They carry only admitted text ([delivery.md](delivery.md#what-a-model-may-read)). Shared instructions come first and identical, the per-job brief last, so attempts of a role share a cache prefix.

**Results** are a small JSON document and, for a role that returns a long document, named files ([Results and files](#results-and-files)). The role's template declares every field by one of the types in [delivery.md](delivery.md#what-a-result-may-cause), which fix how each field is validated and posted, and the JSON Schema a harness receives is derived from that declaration ([Role templates](#role-templates)). Results carry no narration; detail goes on the PR.

**Limits per attempt.** A role's template states its starting limits, and configuration may override them ([The format](#the-format)). The runner enforces a spend cap from priced usage, a runtime limit on each turn and, where the harness reports compactions, a compaction limit (two by default), and a stopped attempt hands over ([delivery.md](delivery.md#handing-over)); the orchestrator then dispatches the next attempt (see Runners). The WorkItem has a spend cap; hitting it makes the item Action needed in the spend category instead of starting another attempt ([releases.md](releases.md#the-set)).

**Decisions** replace the Coordinator and leads as long-lived agents. A Decision gets the question, the rule that did not match, the options, a default and links. It starts small, answers once and ends, so it is cheap and leaves an auditable record.

## Role templates

**Proposed.** This section settles [issue #11](https://github.com/katl-dev/orchestrator/issues/11). The implementer's and the reviewer's templates exist, as [roles/implementer.md](../../roles/implementer.md) and [roles/reviewer.md](../../roles/reviewer.md) with [roles/common.md](../../roles/common.md); each other role's template is written with the work that builds the role. No code reads them yet. Established today is kindling's arrangement: instructions under `kindling/roles/`, a hand-written JSON Schema per role in its code in which every property is required and an inapplicable one is an empty string, and a plan returned as one JSON string. Kindling moves to these templates in a change of its own.

**What a template fixes** is everything about an attempt that does not depend on the job, which is how policy holds by construction:

- the instructions, harness-neutral and identical across the role's attempts, so they form a shared cache prefix;
- the result, each field by one of the seven types of [delivery.md](delivery.md#what-a-result-may-cause), so nothing a model returns reaches GitHub or git except through its type's constructor;
- the files the role may return ([Results and files](#results-and-files));
- the access: whether the worktree is writable, whether the harness's web tools are on, the paths a change may touch, and any credential beyond the harness's own sign-in;
- whether the role must differ in family from the author of the head it judges ([Independence](#independence));
- the role's starting limits.

The access, the independence and the result carry authority or the check on it. A confused or steered agent must not be able to change them, and neither may configuration ([Independence](#independence)). That decides where a template lives.

### Where a template lives

In this repository, under `roles/`: one Markdown file per role, and `roles/common.md` for what every role shares. They are built into the control plane's image, and a lease carries its role's template ([What code derives from it](#what-code-derives-from-it)).

- *Not in the target repository*, where [agent-layer.md](agent-layer.md#instructions) had put role instructions, as katl keeps `dev/agents/roles/*.md`. An attempt writes the target repository, so its change could rewrite the template of the role that judges it. The target repository contributes what is its own: its agent guidance file, which the target configuration names ([target-repository.md](target-repository.md#the-file)) and every template tells the agent to read, and the commands that configuration names. The one an agent runs itself is the focused check, which the brief names from the configuration and the templates call the focused check, never by a target's name ([target-repository.md](target-repository.md#the-focused-check)).
- *Not in configuration*, which chooses profiles and may override limits and nothing else, so an edit to a file in the cluster repository cannot widen an attempt's access or turn independence off.

Harness-neutral means that a template names no harness, no harness's tool or file and no host path. It says "your harness's web search", and speaks of the worktree, the output folder and the scratch folder, whose paths the package renders ([What code derives from it](#what-code-derives-from-it)). The templates' test refuses a template whose text names a harness registered with the agent layer.

### The format

A template is Markdown with TOML front matter between `+++` lines, the convention of static site generators. The front matter is the declaration and the body is the role's instructions. One file per role keeps a role's contract and the words that explain it in one diff, and TOML is the language of the repository's other configuration, read by a decoder that keeps the order of arrays of tables, which the result needs.

| Key | Value | Meaning |
| --- | --- | --- |
| `role` | Name | The role, equal to the file's name |
| `access` | `write` or `read` | Whether the worktree is writable, as `Spec.Access` ([agent-layer.md](agent-layer.md#interface)). A read role's worktree is mounted read-only whatever its harness supports |
| `web` | Boolean | Whether the harness's web search and fetch are on, as `Spec.Web`: true for the roles that write a change and for the planner, false for the roles that judge one ([delivery.md](delivery.md#equipped-attempts)) |
| `differ_from_author` | Boolean | Whether the role runs only on a model family other than that of the author of the head it judges ([Independence](#independence)). True requires `web = false` |
| `paths` | Path classes, optional | The paths a change may touch, checked where the commit is made ([issues.md](issues.md#design-issues)). The target configuration's `[paths]` table maps each class to patterns ([target-repository.md](target-repository.md#the-file)), such as `documentation` to this repository's `docs/**`, `AGENTS.md` and `**/*.md`. Absent means any path; only a `write` role may have it |
| `credentials` | List, optional | Credentials beyond the harness's own sign-in, from a fixed set: `other-sign-ins` and `scratch-tokens`. Only the Investigator's template has it ([issues.md](issues.md#what-this-accepts)) |
| `[limits]` | `turn_runtime`, `handover_runtime`, `turn_spend`, `attempt_spend`, `compactions`, `rounds` | Starting values. Configuration may override each per role, because a limit bounds cost and not authority, and the measures tune it. An absent spend limit means none until the measures set one ([delivery.md](delivery.md#open-questions)) |
| `[[result]]` | Entries, in order | The result document |
| `[[group.<name>]]` | Entries, in order | A group of fields that an entry names. `common.md` declares the groups that more than one role returns, `need` and `follow_up`; a role declares its own, and a name declared twice is an error |

An entry of a result or a group is a **field**, which has a type, or a **group**, which holds fields:

| Key | On | Meaning |
| --- | --- | --- |
| `name` | Both | The property name in the JSON document, in snake case |
| `type` | Field | One of `Choice`, `Issue reference`, `Location`, `Line`, `Prose`, `File` and `Commit message`, as [delivery.md](delivery.md#what-a-result-may-cause) names them. There is no other |
| `group` | Group | The group whose fields it holds |
| `values` | Choice | Its values, the only valid ones |
| `file` | File | The file's name in the output folder, unique in the template |
| `max` | Line, Prose, File | A length cap below the type's. It can lower the cap and never raise it |
| `list` | Either, but not a File | The entry is a list of at most this many |
| `min` | A list | At least this many; zero when absent |
| `optional` | Either | The value may be null |
| `when` | Either | A Choice in the same result or group, and the values for which the entry is present. For every other value it is null |
| `doc` | Either | What the entry means, for the model. It becomes the schema's description, so the instructions do not restate it |

Every leaf of a result therefore has one of the seven types, and a group is only a named set of such leaves. The need of [issues.md](issues.md#why-an-attempt-stops), for instance, is the group `need` in `common.md`: a Choice of kind, a Line for what is missing, and the fields each kind requires, each with `when` on the kind. Its Prose is split in two, what cannot proceed and why this attempt cannot provide it, which are two of the three parts of the [Action needed](issues.md#action-needed) statement; the `maintainer` kind's steps are the third.

A planner's plan shows a File field, and a list of a role's own group:

```toml
[[result]]
name = "plan"
type = "File"
file = "plan.md"
when = { status = ["plan"] }
doc = "The plan in Markdown: files and approach, code to reuse, Done-when, the wrong implementation a test must reject, and what is out of scope."

[[result]]
name = "steps"
group = "step"
list = 10
min = 1
when = { status = ["plan"] }
doc = "The plan's steps, in order."

[[group.step]]
name = "title"
type = "Line"
doc = "The step, as the plan's heading for it names it."

[[group.step]]
name = "kind"
type = "Choice"
values = ["planned", "mechanical"]
doc = "mechanical: renames, moves, wording or configuration, for the mechanical implementer."
```

Loading a template fails at start on an unknown key; a type or group that does not exist; `values` on anything but a Choice, or a Choice without them; `file` on anything but a File, or a File without it; a list of File; a `max` above the type's cap; a `when` that names anything but a Choice beside it, or a value that Choice lacks; `paths` on a read role; and `web` on a role that differs from the author.

### What code derives from it

One package owns templates, and everything else asks it, so a field's name, type, cap and condition are stated once, in the template. A controller may read a result through a Go type for its role only if that type is generated from the template or held to it by a test.

**The JSON Schema** a harness receives. The root is an object whose properties follow the declaration's order; every property is required, no other is allowed, and an `optional` or `when` entry is nullable. That is the subset of JSON Schema that every adapter's native structured result accepts, as its [harness notes](agent-layer.md#harness-notes) record. A Choice is a string with its values as an enum, an Issue reference a positive integer, a Location an object of `path` and `line`, a Commit message an object of `subject` and `body`, a Line or Prose a string, and a list an array with `maxItems` and `minItems`. A File has no property, since it is not in the document. Lengths are not in the schema, because that subset has no `maxLength`: each description states its type's rule and cap, and the constructors enforce them.

**The instructions**, as `Spec.Instructions`: the body of `common.md`, then the role's body, then a short section the package renders. That section gives the fixed paths at which the runner mounts the worktree, the brief's material, the output folder and the scratch folder in every sandbox ([runner.md](runner.md#hermetic-environment)); the name of the repository's agent guidance file; and each declared file with its name, `doc` and cap. None of it depends on the job, so the role's attempts share it as a prefix. The fields are not listed there: the schema carries their descriptions, natively or, for a harness without a native structured result, stated in the prompt by the adapter ([agent-layer.md](agent-layer.md#capabilities-and-fallbacks)).

**The rest of the spec**: `Access`, `Web` and the output folder in `Dirs` from the declaration, and the limits after configuration's overrides.

**The lease** carries the template, the instructions and schema derived from it, and the template's digest, and the ledger line records the digest beside the role. The runner validates against the template it was leased with, so a runner and a control plane of different builds agree on what was asked, and the measures can compare a role's attempts before and after its template changed.

**The checks a result passes**, in this order, by the runner when the turn ends, while the session can still be repaired, and again by the control plane, which is the one that posts ([delivery.md](delivery.md#what-a-result-may-cause)):

1. The document matches the schema. A harness with a native structured result enforces this, and the runner checks it for one without.
2. Each value passes its type's constructor, within the template's `max`.
3. Each entry is non-null exactly when its `when` holds, or else it is `optional`.
4. Each declared file is read as [Results and files](#results-and-files) says.
5. The role's own rules across fields, which no type states: for the reviewer, that `changes` and `design` carry a blocking finding and that a first review's findings are all `new`; for the architecture reviewer, the rules of [delivery.md](delivery.md#what-it-answers). They are functions in the same package, keyed by role, so the runner and the control plane apply the same ones.

A failure at any step gets the agent layer's one repair turn, with a message that names each failure by its path in the result, such as `findings[3].at: line 900 is past the end of the file`, and a second invalid result fails the attempt. A value is never truncated.

### Results and files

A document does not belong in a JSON string. A plan or a hand-back runs to thousands of characters; in a string every newline and quote is escaped, one wrong escape loses the whole result, the agent cannot revise the text with the tools it edits files with, and a repair turn must emit all of it again. The 15-line limit that [delivery.md](delivery.md#3-a-plan-does-not-fit-the-result) found a plan cannot meet is therefore withdrawn, and a result is a small document plus named files:

- **The output folder** belongs to the attempt. The runner creates it empty in the work item's `reports/` when the attempt starts and mounts it read-write at a fixed path in the sandbox, outside the worktree. Nothing in it reaches a commit, and a read role can return a file while its worktree stays read-only. It persists across the attempt's turns, so an agent revises its plan in place in a later turn; a new attempt starts with an empty one.
- **The agent writes** each file its result needs under the name the template declares, before it ends the turn with the JSON document. Anything else it writes goes to the scratch folder.
- **The runner collects** when a turn ends with a result, and reads only the declared names. Each must be a regular file, opened without following a link, valid UTF-8, and a valid File: Prose within its cap. The runner reads no more bytes than the cap could take, so an oversized file costs nothing to refuse. A declared file that is absent is a null value, valid only where its entry is `optional` or its `when` does not hold. Anything else in the folder is neither read nor sent.
- **The runner uploads** the JSON document and each file's value keyed by attempt and sequence, so a repeated upload is a no-op ([deployment.md](deployment.md#transport-and-routes)). The control plane constructs the values again and posts or uses them by the posted-fields table of [delivery.md](delivery.md#what-a-result-may-cause), where a File is rendered as Prose.

The JSON document's size is bounded by its declaration, each field by its type's cap or its `max` and each list by its `list`, and that bound replaces the line count. A role whose output is long prose returns a File. A role whose output is many located items, such as the reviewer's findings, returns them as a list of fields, because code checks and posts each one's Location.

| Considered | Outcome |
| --- | --- |
| A JSON Schema written by hand for each role, with a keyword on each leaf naming its type | Rejected. Each cap would be stated twice, nothing would stop a leaf without the keyword, and no harness documents that its strict structured-output mode passes an unknown keyword through. |
| A Go type per role as the declaration, with the schema derived by reflection | Rejected as the declaration: a role's contract would be read in Go, apart from its instructions. A Go type generated from the template or held to it by a test gives controllers the same typed access. |
| Templates in the target repository | Rejected: an attempt writes the target repository, and the template decides its access and who judges it ([Where a template lives](#where-a-template-lives)). |
| Templates in configuration | Rejected for the same reason. Configuration overrides limits only. |
| A long output as a JSON string | Rejected, as above. |
| A long output written into the worktree | Rejected: it would reach the commit, and a read role cannot write there. |
| The whole result as a file, such as Markdown with front matter | Rejected: it gives up the harnesses' native enforcement of the schema, which keeps most malformed results from being returned at all, and every result would need the repair turn's parsing. |
| A typed declaration in the template, a derived schema, and declared files in an output folder | Chosen. |

### Changing a template

A template change takes effect when an image of the control plane that holds it is deployed. It can change what attempts may reach and which family judges them, so the control loop does not merge a pull request of this repository whose diff touches `roles/`: `roles/` joins the paths it never merges, which in kindling are its `[self] paths`, and the maintainer merges such a pull request, which is otherwise checked, reviewed and fixed like any other. A wording change pays the same toll as a change of access, because telling them apart would need a reading of the diff that no rule makes safely.

### Open questions

- A result of an attempt granted under one template can arrive at a control plane deployed with another. Should the control plane keep the templates of its previous release by digest and validate against the one the line records, or let the attempt's result stand on the runner's validation alone?
- The fixed paths the rendered section names are the runner's, and [runner.md](runner.md#hermetic-environment) says only that they are fixed. Kindling uses `/work` for the worktree and `/launch` for material.

## Profiles

**Established** as configuration: [agent/roles.toml](../../agent/roles.toml) binds every row, and a test holds it to this table. Of the roles below, only those kindling runs are dispatched today. This table is also the one that kindling's bindings and katl's policy are compared against. It settles [issue #14](https://github.com/katl-dev/orchestrator/issues/14).

| Role | Profiles, in order | Must differ in family from | Kindling binds | katl ran |
| --- | --- | --- | --- | --- |
| Planner | `claude/opus/high`, `codex/sol/high` | — | `claude/opus/high` | Architect, `opus/medium` |
| Implementer | `claude/sonnet/medium`, `claude/opus/medium`, `codex/sol/medium` | — | `claude/sonnet/medium`, `claude/opus/medium` | Engineer, `sonnet/medium` planned and `sonnet/high` unplanned; `codex/sol/medium` on request |
| Mechanical implementer | `claude/haiku/low`, `codex/luna/low` | — | — | Engineer, `haiku` for mechanical steps |
| Debugger | `claude/sonnet/high`, `claude/opus/medium`, `codex/astra/high` | — | — | Debugger, `sonnet/low`; `codex/astra/high` on request |
| Reviewer | `claude/opus/medium`, `codex/astra/medium` | The author of the head | `claude/fable/medium`, `codex/astra/medium` | Reviewer, `fable/medium`; `codex/astra/medium` on request |
| Risky-change reviewer | `claude/fable/medium`, `codex/astra/high` | The author of the head | — | Reviewer, `fable/medium` |
| Architecture reviewer | `claude/opus/medium`, `codex/sol/medium` | The author of the head | — | — |
| Scout | `claude/haiku/low`, `codex/luna/low` | — | — | — |
| Resolver | `claude/haiku/low`, `codex/luna/low` | — | `claude/haiku/low`, `codex/luna/low` | `codex/terra/medium` on request |
| Fixer | `claude/sonnet/low`, `codex/sol/low` | — | `claude/sonnet/low`, `codex/sol/low` | — |
| Re-checker | `claude/sonnet/low`, `codex/sol/low` | The resolver or fixer that wrote the head | `claude/sonnet/low`, `codex/luna/low` | Reviewer, `sonnet/low` |
| Design proposer | `claude/opus/medium` and `codex/astra/medium`, one attempt each | — | — | — |
| Designer | `claude/fable/medium`, `claude/opus/high`, `codex/astra/high` | — | `claude/opus/high`, `claude/fable/medium` | Architect, `opus/medium` |
| Investigator | `claude/opus/high`, `codex/sol/high` | — | — | — |
| Spike reviewer | `claude/opus/medium`, `codex/astra/medium` | The Investigator | — | — |
| Triager | `claude/opus/medium`, `codex/sol/medium` | — | `claude/opus/medium`, `codex/sol/high` | Coordinator, `opus/medium` |
| Decision | `claude/opus/medium`, `codex/sol/medium` | — | — | Coordinator, `opus/medium` |
| Journey runner | `claude/haiku/low`, `codex/luna/low` | — | — | Journey, `sonnet/low` |
| Journey runner, exploratory | `claude/sonnet/low`, `codex/sol/low` | — | — | Journey, `sonnet/low` |
| Journey judge | `claude/sonnet/low`, `codex/sol/low` | — | — | — |
| Log reader | `claude/haiku/low`, `codex/luna/low` | — | — | `haiku` for searches, logs and gates |
| Groomer | `claude/sonnet/low`, `codex/sol/low` | — | — | Planner and Washup, `sonnet/low` |
| Release planner | `claude/opus/medium`, `codex/sol/medium` | — | — | Planner's milestone scoping, `sonnet/low`, and the Coordinator's scope decisions, `opus/medium` |
| Release-notes check | `claude/sonnet/medium`, `codex/sol/medium` | — | — | Release agent, `opus/medium` |

"Kindling binds" is kindling's live configuration as recorded on [issue #14](https://github.com/katl-dev/orchestrator/issues/14) on 5 December 2026; a dash means kindling has no such role. The committed `kindling/kindling.example.toml` binds the roles kindling runs as this table does; an operator's own copy changes only when they change it. "katl ran" is `dev/agents/policy.toml` and `scripts/codex-role` in `katl-dev/katl`, with `codex/<model>` standing for the `gpt-6.x-<model>` it launched; "on request" marks a Codex profile used only when a brief asked for it, and a dash means the team had no such role. The table names seven model aliases: `claude/haiku`, `claude/sonnet`, `claude/opus` and `claude/fable`, and `codex/luna`, `codex/sol` and `codex/astra`. katl's `codex/terra` is not carried over: its one use was rebasing, which the resolver does on a cheaper profile, at $0.01 for the conflict on [issue #26](https://github.com/katl-dev/orchestrator/issues/26).

### Reading a list

The first entry is the profile a role runs on. A list is read two ways, and both move forward only.

- **Escalation.** The design that starts a role says which event moves its next attempt to the next entry: an authoring role that did not converge with its context, or whose fresh session on the same profile also failed ([delivery.md](delivery.md#handing-over)); the debugger after two failed fixes or an attempt limit, the scout after a miss on the same pull request ([delivery.md](delivery.md#when-the-scout-misses)). A role whose design names no such event does not escalate, and a list of one never does.
- **Pool step-down.** When the first entry's pool has no headroom, the Budget controller moves the role to the next entry that draws on a pool with headroom ([budget.md](budget.md#review-findings), finding 1). Every list therefore ends on a profile from the other harness, so that the step-down has somewhere to go and one harness's outage or spent allowance does not stop a role. The design proposers are the exception, since their point is one attempt in each family.

For a role that must differ in family, both readings consider only the entries whose family differs from the author's ([Independence](#independence)). When no such entry has headroom, the role waits for the pool to reset; it never steps into the author's family.

Entries past the first are not all stronger. The designer's second and third entries are for its pool alone: Fable has a weekly limit of its own ([budget.md](budget.md)), and a design waits for no failure to need them.

### Where Codex comes first

No list starts on Codex. Every authoring role starts on Claude, so every role that must differ in family runs on its Codex entry in practice, and Codex reviews each change that Claude wrote.

The evidence does not yet support starting an authoring role on Codex, and it does not rule it out.

- Kindling ran `codex/sol/medium` as its implementer, reviewed by `claude/opus/medium`, from 3 to 5 December. Issues [#7](https://github.com/katl-dev/orchestrator/issues/7), [#8](https://github.com/katl-dev/orchestrator/issues/8), [#10](https://github.com/katl-dev/orchestrator/issues/10) and [#26](https://github.com/katl-dev/orchestrator/issues/26) merged after one or two implementer attempts. [#9](https://github.com/katl-dev/orchestrator/issues/9) took five, which [delivery.md](delivery.md#review-findings) finding 4 traces to the reviewer and not to the implementer. On [#70](https://github.com/katl-dev/orchestrator/issues/70) and [#34](https://github.com/katl-dev/orchestrator/issues/34) it stopped on a step kindling lacked and on a missing design.
- Since [PR #88](https://github.com/katl-dev/orchestrator/pull/88), kindling plans on `claude/opus/high` and implements on `claude/sonnet/medium`, reviewed by `codex/astra/medium`. #34 merged after two implementer attempts this way.
- Kindling prices Codex models with placeholders, and [budget.md](budget.md) measures the Claude pool only. Neither family's dollars per merged PR can be compared from these ledgers.
- katl ran Codex only when a brief asked for it.

So the implementer's list starts where katl's policy and kindling's current runs agree. Moving `codex/sol/medium` to the front of it is a one-line change that needs nothing else, since the reviewers follow by the rule below with no change to their lists. The move is made when Codex has real prices and a measured pool (budget.md finding 1) and `codex/sol/medium` shows dollars per merged PR and implementer attempts per merge no worse than `claude/sonnet/medium` over comparable issues, by the per-profile measures of [budget.md](budget.md#measures).

### Independence

**The rule.** A role that must differ in family runs only on a profile whose model family differs from the family of the work it judges. A role is covered when its verdict is the check that lets another attempt's work merge or be filed:

| Role | Judges | Why it is covered |
| --- | --- | --- |
| Reviewer | The author of the head | Its approval is what merges the change |
| Risky-change reviewer | The author of the head | The same, on the changes that are hardest to undo |
| Architecture reviewer | The author of the head | Its `leave` lets a duplicate merge as a recorded, deliberate choice ([delivery.md](delivery.md#what-code-does-with-it)) |
| Spike reviewer | The Investigator | Its approval files the follow-ups and releases the spike's dependants ([issues.md](issues.md#review)) |
| Re-checker | The resolver or fixer that wrote the head | `holds` lets the head merge on an earlier review. When the rebase kept the change, the interdiff is empty and any profile can see it. When the fixer changed code, the re-checker is the only model that judges that code |

No other role is covered. The scout judges nothing. The triager and a Decision choose what happens next, and their errors lead to another attempt or to the maintainer, within the triage budget. The journey judge's `flake` or `environment` leads to a rerun and an issue, never to a merge. Nothing reviews a design or a plan, so there is no reviewer for the rule to cover. A model rates text it wrote above text of equal quality by another model, and the more it recognises its own text, the more it does so ([Panickssery et al., 2024](https://arxiv.org/abs/2404.13076)). A judge from another family is the cheapest counter to that, and it is spent where an approval is the last check.

**Family.** Each model in the configuration declares its family ([agent-layer.md](agent-layer.md#configuration)). The family is not derived from the harness, because one harness can drive models of several families. Kindling's model table already does this.

**The author.** The author is the attempt that wrote the head under review: the ledger line whose commit is the head, which names its profile ([control-plane.md](control-plane.md#fields-and-their-sources)). Earlier commits on the pull request were judged at their own heads by a profile independent of whoever wrote them, and a later review checks the diff since that head ([delivery.md](delivery.md#review-findings), finding 4). So a change that one family began and another finished is judged against the family that finished it, and the rule can always be met with two families. A head that no attempt wrote, such as the maintainer's push, has no family, and the first entry reviews it.

**Kept while it holds.** A pull request keeps its previous profile for a covered role while that profile's family still differs from the author's. Otherwise the first eligible entry takes over, with the earlier review in its brief. A new reviewer judges from the start and raises what the previous one had accepted, so changing reviewers on every dispatch keeps rounds from converging. `agent.SelectIndependent` implements this, and kindling uses it for the reviewer and the re-checker.

**Where it is checked: both at start and at dispatch.**

- *At start*, configuration validation refuses a covered role whose list holds profiles from only one family, and names the role and that family. Two families suffice: whatever the author's family, a list that spans two holds a profile of another. With it, the dispatch refusal is reached in a valid configuration only when the author's family cannot be resolved.
- *At dispatch*, the controller that starts a covered role resolves the author's family and refuses to start a profile of that family. There is no fallback to the same family. If the author's family cannot be resolved, because the author's model alias is no longer configured, the role does not start either, and the item goes to Action needed with the category of the orchestrator's own installation ([issues.md](issues.md#the-maintainer-need)).
- Start alone is not enough, because the author is known only at dispatch, and it changes with escalation and step-down. Dispatch alone is not enough, because it would find a bad list in the middle of a pull request instead of at start.

The roles a template marks as covered are fixed by the template and not by configuration, so a change to the file cannot turn the rule off. Configuration chooses only the profiles. Until templates exist, the agent layer holds the five role keys itself: `reviewer`, `risky-change-reviewer`, `architecture`, `spike-reviewer` and `rechecker`.

**What is wired.** The start check is established for all five covered roles in the agent layer's loader. Kindling's loader accepts only the roles it runs, so it checks the reviewer and the re-checker, and the dispatch check is established for those two. Kindling records a head's writer in its ledger before pushing it, so a crash before the attempt is recorded does not leave a model's head looking like one no attempt wrote. The risky-change reviewer, architecture reviewer and spike reviewer have no dispatch path yet; the production Review controller is [#35](https://github.com/katl-dev/orchestrator/issues/35). Kindling's ledger names no profile for a clean rebase, so a head it made counts as one no attempt wrote.

### The fixer's profile

The fixer starts below the implementer: `claude/sonnet/low` against `claude/sonnet/medium`. Configuration does not check this as an ordering. To check it, every model and effort across both families would need a rank, which no provider publishes. The rank would have to be invented and kept current by hand, and a wrong rank would refuse a sound configuration. The choice is about cost, not safety. A fixer that fails pushes the rebase as it is, for the implementer to fix from CI ([delivery.md](delivery.md#review-findings), finding 5). A fixer on too dear a profile shows up in the per-role spend. "A tier below the implementer" is therefore a statement about this table and not a rule.

### Open questions

- Whether `codex/astra/high` is as strong a risky-change reviewer as `claude/fable/medium` was for katl. It reviews every Claude-written risky change, and nothing has measured it on one. Defects found after merge, counted by the profile that reviewed the change, would answer this. If it is weaker, Fable can review a risky change only when Codex wrote it, so the choice would be between implementing risky changes on Codex and a stronger Codex reviewer.

## Review findings

Each finding is a problem found in review, followed by a proposed resolution. Unless a finding is marked resolved, its proposal is not yet agreed and is not reflected in the text above.

### 1. Today's Codex roles have no place in the table

`policy.toml` in `katl-dev/katl` defines Codex profiles for delivery, review, debugging and rebase.

**Resolved** in [Profiles](#profiles), which is part of the text above. Every list ends on a Codex profile, for escalation and pool step-down, and no list starts on one until the measures say so ([Where Codex comes first](#where-codex-comes-first)). The rebase role is the resolver and the fixer of [delivery.md](delivery.md#review-findings) finding 5.

### 2. Reviewer independence can now be stated

**Resolved** in [Independence](#independence), which is part of the text above. Each model declares its family, and the rule covers the five roles whose verdict lets another attempt's work merge or be filed. It is checked at start, where a covered role must list two families, and at dispatch, where no profile of the author's family starts. Which roles are covered is fixed by their templates and not marked in configuration.

### 3. Results are capped at 15 lines, which some roles cannot meet

**Resolved** in [Role templates](#role-templates), which is proposed above, on the lines of [delivery.md](delivery.md#review-findings) finding 3. A result is a JSON document whose fields the template declares by type, bounded by their caps and not by a line count, plus files the template names, which the agent writes to the attempt's output folder and the runner collects.

### 4. A reviewer chosen afresh at each dispatch restarts the review

Proposal 2 takes the first eligible profile at every dispatch, so when the implementer escalates into the reviewer's family the reviewer changes too. A new reviewer judges the change from the start and raises what the previous one had accepted, which keeps review rounds from converging ([delivery.md](delivery.md#review-findings), finding 4).

**Resolved** in [Independence](#independence), *Kept while it holds*, for every covered role. Kindling implements this. The proposal also had a plan reviewed by the reviewer whose findings it answered. That no longer applies, because a plan is now written before the first attempt and is not reviewed ([delivery.md](delivery.md#delivery-loop)).

### 5. The Re-checker needs a comparison that ignores the base

The Re-checker decides whether an approval holds for a new head, but the table does not say what it compares. After a rebase, the PR's patch differs from the reviewed one in context lines, line numbers and blob hashes wherever the base changed near the change, so comparing the patches shows differences even when the change is the same, and the Re-checker cannot tell a kept change from an altered one.

**Proposed.** The runner gives the Re-checker the reviewed and current patches and an interdiff of the two computed from zero-context patches, with hunk line numbers and `index` lines removed, which is empty when the rebase kept the change. The Re-checker returns `holds` or `stale`, and is told to return `stale` when unsure, since a full review follows. A head that holds keeps its review, whatever that review's verdict. The heads it checks are those the resolver and fixer produce, the rebase role of finding 1 split in two as [delivery.md](delivery.md#review-findings) finding 5 proposes. Kindling implements this.

### 6. No role writes a design, investigates a spike or decides what unblocks a stopped issue

The Planner plans one change. Nothing in the table writes the design a `kind/design` issue asks for or answers the question a `kind/spike` issue asks, so either one that blocks work waits for the maintainer, and a WorkItem that stops goes to a general Decision with no defined answers. Kindling's first run on [issue #70](https://github.com/katl-dev/orchestrator/issues/70) stopped on the design and Decision gaps, and four open spikes block designs and tasks with nothing to work them.

**Proposed.** Add five rows, specified in [issues.md](issues.md). Finding 7 adds a sixth.

| Role | Profiles | Started by | Returns |
| --- | --- | --- | --- |
| Design proposer | [Profiles](#profiles) | WorkItem, for a design issue that blocks selected work | A short proposal and the unknowns that would change it |
| Designer | [Profiles](#profiles) | WorkItem, once the proposals are in and their spikes have merged | A documentation change and the tracker changes it makes, or `settled` with where the designs already decide it |
| Investigator | [Profiles](#profiles) | WorkItem, for a spike that blocks selected work | A report under `docs/spikes/`, `answered` or `inconclusive`, and up to five typed follow-ups that name which of the spike's dependants wait for each |
| Spike reviewer | [Profiles](#profiles), from another family than the Investigator's | Review, for an Investigator's report | Verdict against the spike criteria, on the report and its follow-ups together |
| Triager | [Profiles](#profiles) | WorkItem, when an attempt stops on a `prerequisite` or `design` need or a limit is spent | One of `retry`, `existing`, `task`, `design`, `maintainer`, with a draft or a statement |

A role template also declares the paths its change may touch ([The format](#the-format)), which the runner checks before it commits; the Designer's and the Investigator's are the documentation. The Designer writes no code and runs no tests or builds: its job is the decision and the work it leaves, and the checks are code's. A template also says whether the role has its harness's web tools: every role that writes a change does, and the roles that judge one do not ([delivery.md](delivery.md#equipped-attempts)). The Investigator's template is the only one that also asks for the other harnesses' sign-ins and the scratch tokens, which [issues.md](issues.md#what-this-accepts) states as an accepted risk and no containment. Designs are written on the strongest profile because a wrong design costs every change built on it, and nothing reviews them after it ([issues.md](issues.md#design-issues)), so the cheaper proposers do the wide exploration and the Designer runs once. The Triager is a Decision with a fixed answer set and its own brief, listed separately because it reads the repository.

No role grooms a spike's report into issues. The Investigator returns the follow-ups, the reviewer judges them with the report, and the WorkItem controller files them through intake, moves the spike's dependants onto them and closes the spike last ([issues.md](issues.md#grooming)). The scheduled Groomer reads the filed issues like any other.

Kindling's `groomer` is a different role from the scheduled Groomer: it reads one design when the maintainer asks and drafts the issues its unbuilt work needs, where the Groomer runs on a schedule and grooms issues that already exist ([issues.md](issues.md#12b-grooming-a-design-into-issues-kindling-now)).

Every role that can fail to finish returns `stopped` with a typed need in place of a question. An authoring role whose own build, test and fix loop does not converge returns the `handover` need, and what it wrote is kept for the attempt that follows ([delivery.md](delivery.md#handing-over)). There is no preflight: an agent fetches a module when it needs one, and the `environment` need remains only for reloading the shell after it added a tool ([issues.md](issues.md#the-environment-need)).

### 7. One reviewer weighs correctness and structure together, and structure loses

The reviewers in the table judge a change for correctness, and nothing asks separately whether the change does in a second way what the repository already does. In `katl-dev/katl` the reviewer was given both duties, and the evidence in [delivery.md](delivery.md#evidence) is that a duplicate it saw was recorded as a minor follow-up and merged.

**Proposed.** Add two rows, specified in [delivery.md](delivery.md#architectural-review).

| Role | Profiles | Started by | Returns |
| --- | --- | --- | --- |
| Scout | [Profiles](#profiles); the next after a miss on the same pull request | Review, for a head that adds code outside tests | Up to fifteen candidates: a part of the change, and the places that already do something like it, each with what it does, what it is used for, its callers and how it differs. No judgment |
| Architecture reviewer | [Profiles](#profiles); the first whose family differs from the author's | Review, before the correctness review, when the scout reported a candidate | From the scout's report and the diff, up to ten instances of a similar or duplicate way of doing something, each with its risk of diverging, the cost of joining them now, and a decision of `leave`, `consolidate` or `issue` |

The correctness reviewers stop weighing duplication and treat this result as settled.

### 8. A strong model is paid to search

Several roles on the stronger profiles begin by finding things: where something is done, which lines of a log matter, which files a change touches. That reading is wide and needs little judgment, and on a strong profile it is most of the attempt's input.

**Proposed.** Searching is a cheap attempt's job or code's, and a strong model is handed what was found, as places with excerpts that code cut, and opens more only when it must. The maintainer set this for the architectural review. It is applied where the search can be separated from the judgment, and not where reading is the work.

| Role | Applied | How, or why not |
| --- | --- | --- |
| Architecture reviewer | Yes | The scout's report; its instances must lie within reported sites |
| Planner | No | It plans before a head exists, so there is no scout report to give it; it searches the repository and the tracker itself |
| Debugger | Yes, as already designed | The failure bundle is built without a model and the Log reader cuts large logs ([delivery.md](delivery.md#delivery-loop)) |
| Implementers | Yes, as already designed | The context pack is built without a model |
| Triager | Partly | Its brief holds the evidence and the nearest issues by the scorer. It still checks the claimed obstacle against the repository itself, because what to look for is not known until it reads the claim |
| Designer | No | Reading the designs is the work, they are a few thousand lines, and a cheap summary drops the qualifications a design decision turns on. Revisit if a designer attempt's input grows with the designs |
| Correctness reviewers | No | The diff and what surrounds it are what they judge, and a finding often lies in code nobody thought to cite |
| Investigator | No | Finding out is its job |

Input tokens per attempt by role are the measure that shows where this is worth extending. The implementers' row changes with [delivery.md](delivery.md#the-inner-loop): an implementer returns a change it has run focused tests on, and "gates run" in its result is the runner's fact and no claim of the agent's.
