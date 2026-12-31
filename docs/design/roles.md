# Roles

Status: draft · Part of [seter](../north-star.md)

A role is the kind of job an attempt does; a worker is one attempt in a role.

A worker is one attempt with a brief in and a structured result out. Role templates replace `policy.toml` tiers and the spawn hook. The template fixes the access, the result schema and whether the role prefers another model family than the work it judges. Configuration binds the role to an ordered list of profiles, so a worker cannot start on the wrong settings. [Profiles](#profiles) gives every role's list. Any entry in the configuration can name another harness ([agent-layer.md](agent-layer.md#configuration)).

| Role | Started by | Returns |
| --- | --- | --- |
| Implementer | WorkItem, once a plan is in force, for an issue marked `no-plan` ([delivery.md](delivery.md#which-issues-are-planned)) or for [nits after approval](#the-implementer-after-approval) | A change with its summary, commit message, open risks, [decisions repeated at several sites](delivery.md#repeated-edits-on-a-head), follow-ups and optional [journey spec](#the-journey-spec), a newly discovered [operator workflow](#the-operator-workflow) or a stop with a need ([template](../../roles/implementer.md)) |
| Mechanical implementer | WorkItem, for planned renames, moves, wording, config | Same |
| Planner | WorkItem, before the first implementer attempt on an issue not marked `no-plan`, on the first stop that would go to triage of an issue that has had no plan, after an accepted triage replan ([delivery.md](delivery.md#which-issues-are-planned)) or to supply a missing [operator workflow](#the-operator-workflow) or [journey spec](#the-journey-spec) | A plan with files and approach, [decisions and owners](#decisions-and-owners), Done-when, the wrong implementation a test must reject, what is out of scope, [planned paths](#planned-paths), planned or mechanical steps, [risk categories](control-plane.md#risk-class) and any applicable workflow and journey spec. On a request for one alone, just that group ([template](../../roles/planner.md)) |
| Debugger | WorkItem, on gate failure; its next profile after two failed fixes or an attempt limit | Cause, fix pushed, newly discovered [operator workflow](#the-operator-workflow) or hand-back ([template](../../roles/debugger.md)) |
| Reviewer | Review, for a head that passes the checks, after the architectural review ([delivery.md](delivery.md#architectural-review)) | Findings as facts with no severity, optional line edits for cosmetic findings ([delivery.md](delivery.md#nits)), and an optional open decision. The review's checker verifies the facts, and code decides each finding's disposition and the verdict ([delivery.md](delivery.md#review-convergence); [template](../../roles/reviewer.md)) |
| Risky-change reviewer | Review, for boot, disk, update, security or trust changes | Findings as facts, as the reviewer returns them ([template](../../roles/risky-change-reviewer.md)) |
| Resolver | Runner, on a conflict during a rebase ([delivery.md](delivery.md#rebases)) | The merged tree or a request for judgment ([template](../../roles/resolver.md)) |
| Fixer | Runner, when the checks fail after a clean or resolved rebase ([delivery.md](delivery.md#rebases)) | A repair in the worktree or a request for judgment ([template](../../roles/fixer.md)) |
| Rechecker | Review, for a rebase of an approved head | Whether approval `holds` or is `stale`, with a reason ([template](../../roles/rechecker.md)) |
| Journey runner | WorkItem and Release | Pass, fail or unreached per expected outcome, each citing the calls that show it, and the surprises with what it read of a failed world ([journeys.md](journeys.md#failure-and-surprises); [template](../../roles/journey-runner.md)) |
| Journey judge | After a failed journey, a required check that failed on a head other than a [nit edit](delivery.md#nits), a removal from the merge queue for failed checks ([control-plane.md](control-plane.md#the-merge-controller)), or a failed build, qualification, cut, credential check or Release run, a release workflow's refusal included ([releases.md](releases.md#judging-a-failed-run)) | Real failure, flake or environment; for a refusal, also spent ([releases.md](releases.md#judging-a-failed-run); [template](../../roles/journey-judge.md)) |
| Log reader | Any worker or controller with a large log | The ten lines that matter ([template](../../roles/log-reader.md)) |
| Groomer | Scope, on a schedule | Issue updates; the priority of issues the App filed, never to the top priority and never one the maintainer set ([issues.md](issues.md#priority)) |
| Release planner | Release, when a release is opened, and on the maintainer's comment on its issue before the cut | The release's issues in order, at most three drafts of issues they need, and a summary ([releases.md](releases.md#planning); [template](../../roles/release-planner.md)) |
| Release-notes check | Release, before each publishing step | At most ten corrections, each Prose with an optional Location ([releases.md](releases.md#the-release-notes-check)) |
| Decision | Any controller | One answer from a fixed set, with a reason ([template](../../roles/decision.md)) |

The roles of [Further roles](#further-roles) are proposed and have their rows there. No role reviews a brief or a plan: the plan is not reviewed ([delivery.md](delivery.md#delivery-loop)), and code builds every brief, so the Brief reviewer that katl's architect briefs needed has no work here and is gone.

**Briefs** hold the issue, the plan, the decision rules for this job ("if X fails, do Y; ask only if Z") and links, not pasted context. They carry only admitted text ([delivery.md](delivery.md#what-a-model-may-read)). Shared instructions come first and identical, the per-job brief last, so attempts of a role share a cache prefix.

**Results** are a small JSON document and, for a role that returns a long document, named files ([Results and files](#results-and-files)). The role's template declares every field by one of the types in [delivery.md](delivery.md#what-a-result-may-cause), which fix how each field is validated and posted, and the JSON Schema a harness receives is derived from that declaration ([Role templates](#role-templates)). Results carry no narration; detail goes on the PR.

**Limits per attempt.** A role's template states its starting limits, and configuration may override them ([The format](#the-format)). The runner enforces a spend cap from priced usage, a runtime limit on each turn and, where the harness reports compactions, a compaction limit (two by default), and a stopped attempt hands over ([delivery.md](delivery.md#handing-over)); the orchestrator then dispatches the next attempt (see Runners). The [issue ceiling](budget.md#the-issue-ceiling) restricts the next attempt across all roles. Reaching the outer cap makes the item Action needed in the spend category ([releases.md](releases.md#the-set)).

**Decisions** replace the Coordinator and leads as long-lived agents. A Decision gets the question, the rule that did not match, the options, a default and links. It starts small, answers once and ends, so it is cheap and leaves an auditable record.

## Role templates

**Proposed.** A role's template lives under `roles/`, with `roles/common.md` for what every role shares, for example [roles/implementer.md](../../roles/implementer.md) and [roles/reviewer.md](../../roles/reviewer.md). Code reads the templates: it derives each role's result schema, caps and validation from them.

**What a template fixes** is everything about an attempt that does not depend on the job, which is how policy holds by construction:

- the instructions, harness-neutral and identical across the role's attempts, so they form a shared cache prefix;
- the result, each field by one of the types in [delivery.md](delivery.md#what-a-result-may-cause), so nothing a model returns reaches GitHub or git except through its type's constructor;
- the files the role may return ([Results and files](#results-and-files));
- the access: whether the worktree is writable, whether the harness's web tools are on, the paths a change may touch, and any credential beyond the harness's own sign-in;
- whether the role prefers a model family other than the author's when judging a head ([Independence](#independence));
- the role's starting limits.

The access, the family preference and the result carry authority or the check on it. The template fixes them so that neither an agent nor configuration can change them ([Independence](#independence)).

### Where a template lives

In this repository, under `roles/`: one Markdown file per role, and `roles/common.md` for what every role shares. They are built into the control plane's image, and a lease carries its role's template ([What code derives from it](#what-code-derives-from-it)).

- *Not in the target repository*, where [agent-layer.md](agent-layer.md#instructions) had put role instructions, as katl keeps `dev/agents/roles/*.md`. An attempt writes the target repository, so its change could rewrite the template of the role that judges it. The target repository contributes what is its own: its agent guidance file, which the target configuration names ([target-repository.md](target-repository.md#the-file)) and every template tells the agent to read, and the commands that configuration names. The one an agent runs itself is the focused check, which the brief names from the configuration and the templates call the focused check, never by a target's name ([target-repository.md](target-repository.md#the-focused-check)).
- *Not in configuration*, which chooses profiles and may override limits and nothing else, so an edit to a file in the cluster repository cannot widen an attempt's access or turn the preference off.

Harness-neutral means that a template names no harness, no harness's tool or file and no host path. It says "your harness's web search", and speaks of the worktree, the output folder and the scratch folder, whose paths the package renders ([What code derives from it](#what-code-derives-from-it)). The templates' test refuses a template whose text names a harness registered with the agent layer.

### The format

A template is Markdown with TOML front matter between `+++` lines, the convention of static site generators. The front matter is the declaration and the body is the role's instructions. One file per role keeps a role's contract and the words that explain it in one diff, and TOML is the language of the repository's other configuration, read by a decoder that keeps the order of arrays of tables, which the result needs.

| Key | Value | Meaning |
| --- | --- | --- |
| `role` | Name | The role, equal to the file's name |
| `access` | `write` or `read` | Whether the worktree is writable, as `Spec.Access` ([agent-layer.md](agent-layer.md#interface)). A read role's worktree is mounted read-only whatever its harness supports |
| `web` | Boolean | Whether the harness's web search and fetch are on, as `Spec.Web`: true for the roles that write a change and for the planner, false for the roles that judge one ([delivery.md](delivery.md#equipped-attempts)) |
| `differ_from_author` | Boolean | Whether the role prefers a model family other than the author's when judging a head ([Independence](#independence)). True requires `web = false` |
| `development_worlds` | Boolean, optional | Allows the role to open development worlds. True requires `access = "write"` and positive `request_runtime` ([runner.md](runner.md#the-world-command)) |
| `paths` | Path classes, optional | The paths a change may touch, checked where the commit is made ([issues.md](issues.md#design-issues)). The target configuration's `[paths]` table maps each class to patterns ([target-repository.md](target-repository.md#the-file)), such as `documentation` to `docs/**`, `AGENTS.md` and `**/*.md`. Absent means any path; only a `write` role may have it |
| `credentials` | List, optional | Credentials beyond the harness's own sign-in, from a fixed set: `other-sign-ins` and `scratch-tokens`. Only the Investigator's template has it ([issues.md](issues.md#what-this-accepts)) |
| `[limits]` | `turn_runtime`, `handover_runtime`, `request_runtime`, `turn_spend`, `attempt_spend`, `compactions`, `rounds` | Starting values; `request_runtime` bounds the time a turn waits on its requests and development world, during which `turn_runtime` does not run ([runner.md](runner.md#the-request-command)). Configuration may override each per role, because a limit bounds cost and not authority, and the measures tune it. An absent spend limit means none until the measures set one ([delivery.md](delivery.md#the-inner-loop)) |
| `[[result]]` | Entries, in order | The result document |
| `[[group.<name>]]` | Entries, in order | A group of fields that an entry names. `common.md` declares shared groups including `need`, `follow_up`, `workflow` and `journey`. A role declares its own, and a name declared twice is an error |

An entry of a result or a group is a **field**, which has a type, or a **group**, which holds fields:

| Key | On | Meaning |
| --- | --- | --- |
| `name` | Both | The property name in the JSON document, in snake case |
| `type` | Field | One of `Choice`, `Issue reference`, `Location`, `Line`, `Edit line`, `Prose`, `File` and `Commit message`, as [delivery.md](delivery.md#what-a-result-may-cause) names them. There is no other |
| `group` | Group | The group whose fields it holds. The architecture template references `spread_answer` for the answer group shared with Kindling |
| `values` | Choice | Its values, the only valid ones |
| `file` | File | The file's name in the output folder, unique in the template |
| `max` | Line, Edit line, Prose, File | A length cap below the type's. It can lower the cap and never raise it |
| `list` | Either, but not a File | The entry is a list of at most this many |
| `min` | A list | At least this many; zero when absent |
| `optional` | Either | The value may be null |
| `when` | Either | A Choice in the same result or group, and the values for which the entry is present. For every other value it is null |
| `doc` | Either | What the entry means, for the model. It becomes the schema's description, so the instructions do not restate it |

Every leaf of a result therefore has one of these types, and a group is only a named set of such leaves. The need of [issues.md](issues.md#why-an-attempt-stops), for instance, is the group `need` in `common.md`: a Choice of kind, a Line for what is missing, and the fields each kind requires, each with `when` on the kind. Its Prose is split in two, what cannot proceed and why this attempt cannot provide it, which are two of the three parts of the [Action needed](issues.md#action-needed) statement; the `maintainer` kind's steps are the third.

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

Loading a template fails at start on an unknown key; a type or group that does not exist; `values` on anything but a Choice, or a Choice without them; `file` on anything but a File, or a File without it; a list of File; a `max` above the type's cap; a `when` that names anything but a Choice beside it, or a value that Choice lacks; a top-level `paths` access restriction on a read role; and `web` on a role that differs from the author.

### Planned paths

Status: proposal

The Planner returns a required `paths` property for the whole plan. On `status = "plan"` it is an ordered list of up to 50 [Lines](delivery.md#what-a-result-may-cause), `[]` when the Planner can name no file within those bounds. On `journey`, `workflow` or `stopped` it is null. This result field grants no access.

List the files the change expects to edit, add or remove, including both names of a move. Leave out files mentioned only as examples or code to consult. For a broad change, give representative files within the bounds, covering the affected gates first. The list guides placement and reading. It neither limits the edits nor replaces the plan's scope. Extracting names from `plan.md` would let an example steer placement and would make the result depend on how the Planner formats prose.

Each entry names one file relative to the repository root, with `/` between components. The runner and control plane [check](#what-code-derives-from-it) each Line and reject blank names, absolute paths, backslashes, glob characters (`*`, `?`, `[`, `]`) and exact duplicates. No component may be empty, `.` or `..`. The runner reports the offending index, for example `paths[2]`, for the usual repair turn. Keep valid names as supplied.

The checks validate spelling without looking up the planning tree. Requiring an existing file would lose the very path that places a new VM test on a capable runner. A directory name has no subtree meaning, even if supplied by mistake. Only [Prepare](target-repository.md#context-files) needs to know which names are regular files, and its checkout can differ from the Planner's.

The paths also select [later default-branch commits](delivery.md#delivery-loop) shown in delivery and review briefs.

### Decisions and owners

Status: proposal

Give these exact fields and examples to both implementations of every writing role. Code renders the plan section and the repair task. Neither is parsed back from Markdown. Use the [delivery rules](delivery.md#before-writing-code) before editing.

On a plan and on successful code changes (ordinary and mechanical implementers, fixers, debuggers and conflict resolvers), return `change` (Choice of `mechanical` or `behaviour`) and `owners` (array). Use null for both on other outcomes and jobs without a code change or plan. For a wholly mechanical change return `mechanical` and an empty array and omit the section. Otherwise return `behaviour` and one row per decision. Supply the whole current account on replacement, including fixes, with the previous account in the brief. Keep the planner's version alongside the author's for comparison. A purely mechanical rebase or nit edit carries the account without a model result. The existing repeated-edit `decisions` is independent.

```json
{"change":"behaviour","owners":[{"question":"Which disk receives the write?","owner":"storage/bind.go Bind","route":"install.Write -> Bind","agree":"resume.Write, retry.Write","varies":"device name, never bound identity"}]}
```

Each value is a nonblank Line. Name a real caller and the effect, file and symbol (mark a proposed owner as new), other triggers including recovery, and permitted differences. Use `none` for no other trigger or no variation. Render exactly this heading and one bullet per row, substituting the fields in order.

```text
## Decisions and owners
- {question} Owner: {owner}. Route: {route}. Agree: {agree}. May vary: {varies}.
```

Code appends the section to the ordinary plan text once, counting it towards the plan limit. At most ten rows and 1,200 characters rendered, including heading and separators. Group callers sharing a question. If distinct decisions cannot fit, use the existing split or handover route. Never drop a decision to fit. Keep repair evidence outside this section and out of the Planner result. The Planner names the extraction, affected files and cases in the ordinary approach.

On those same author successes return `repairs` (zero to ten, null on other outcomes). Include completed and deferred repairs. Give the architecture reviewer the identical object for each instance's `repair`, null for `leave`. Its `agreement` is a Location for `duplicate` with `leave`, null otherwise. Show the following shape to all producers.

```json
{"question":"Which disk receives the write?","owner_path":"storage/bind.go","definition":"func Bind(","retire":[{"path":"install/write.go","literal":"func resolveAgain("}],"callers":[{"path":"install/write.go","name":"Write"}],"preserve":"A retry after renaming writes to the original disk.","compatibility":"none"}
```

Use Lines, literal file names as in [Planned paths](#planned-paths), one to ten distinct retirements and one to fifty distinct caller pairs. Name a compatibility promise or `none`. Cite inline logic when there is no symbol. Check source files against the author job's starting tree or the reviewer's judged tree, retaining the original source for carried evidence. Callers are the ones requiring rewiring. Count the union of owner, retirement and caller paths under [the limit](delivery.md#before-writing-code). Only the owner path may be new. Use a distinctive nonblank literal for each retirement, different from the definition. Reject blank fields and a rendered task exceeding the filing body limit. For a larger repair give the ordinary split request with the owner and route groups. The runner checks source literals, code checks types, bounds and distinctness at both boundaries. For a claimed completion check the resulting tree too. When the count permits a local repair, a surviving old definition or missing owner at author completion is a result error for the normal repair turn. The author cannot choose priority, supply a search command or declare the check passed.

Render a task titled `Unify {question}` (clip the title to a Line, retain the full question below). Substitute all callers and retirements in input order, with paths, and quote the search data as text. Use the target's required acceptance heading in place of Kindling's shown here. Include the ordinary workflow group when applicable.

```text
Decision: {question}
Owner: {owner_path} — {definition}
Callers: {callers}
Retire: {retire}
Compatibility: {compatibility}
Keep other callers and feature changes out of scope.
**Done when:** {callers} use {owner_path}. {preserve} Searching production text finds {definition} once in {owner_path} and zero occurrences of each of {retire}.
```

### The operator workflow

Status: proposal

The shared `workflow` group describes [intended behaviour](delivery.md#operator-workflows). Every key is required. Each value is non-null, nonblank Prose within its normal limit.

| Key | What the author supplies |
| --- | --- |
| `start` | The operator's starting state and prerequisites, including where example inputs come from |
| `commands` | The exact public commands in order, one per line, including flags and concrete example arguments. Use safe examples without secrets. |
| `progress` | What the operator should see as the commands run, in the same order |
| `errors` | Expected failures, diagnostics and recovery, or an explicit statement that no failure path applies |
| `end` | The resulting state and how the operator can verify it publicly |

Code renders the group under **Intended operator workflow** with fixed headings. Render `commands` literally in a code block fenced by more backticks than the text contains, so even a command containing `@` survives copying. Refuse blank command lines and HTML comment openers there. Use [neutralised Markdown](delivery.md#what-a-result-may-cause) for the other fields. Limit the rendered group to 16,384 UTF-8 bytes, leaving room for the issue and filing metadata. Check the complete destination body against its limit before writing. No truncation, shell parsing, execution or use as target configuration. Review checks the meaning.

The templates show these fields and the following conditions. A nullable property is still required.

| Property | When it carries the group |
| --- | --- |
| `workflow` on a draft, including `follow_ups[]`, `drafts[]` and the Triager's and Diagnoser's `draft` and each replacement part's draft | For a task that changes an operator workflow, including a defect, either part of a split or a direct task. Null for other work, always null for a design, spike or epic |
| `findings[].workflow` | As for the task the finding would cause. The checker's `checks[].workflow` is null except on the lowest numbered member of a group, where it describes the group's single task under the same rule. Require a group workflow if any grouped task has one. |
| `workflow` on an architecture decision | As for a task when the decision is `issue`, null otherwise |
| Planner's `workflow` | On `plan`, a new or corrected workflow, required if marked and none was supplied in the brief. Null keeps the current workflow. On a request solely for a missing workflow, return `status = "workflow"` and the group, or stop with a need. |
| Implementer's, mechanical implementer's or debugger's `workflow` | Only with `status = "workflow"`, for a discovery or correction before continuing work. A marked direct task missing a workflow needs that answer before a change can be delivered. |

For `status = "workflow"` the group is mandatory, every other result property apart from `status` is null and there are no result files. This supplies neither a plan nor a journey spec. A plan that first identifies a user-facing change on a target with a configured mark also supplies `journey`. On a journey-only answer, a completed delivery, a stop, a hand-back or `met`, the top-level `workflow` is null. Follow-ups on a completed delivery have their own independent field.

The lease supplies the request kind, whether a mark is configured, whether the change is marked and whether a workflow is in force. For a checker it indicates which findings carry workflows. Use those facts for the [shared checks](#what-code-derives-from-it) on the runner and again on the control plane. Reject a wrong request or status, a missing required workflow, a group on an ineligible result or malformed text at the field path, with the usual single repair turn. Whether a public route is missing from an apparently internal task needs judgment, first from the author and then from review.

### The journey spec

The Planner and both implementers return a required, nullable property `journey` of the shared group of that name. A planner's `plan` and an implementer's `done` may carry a spec. A `stopped` or `met` result carries null. When asked [only for a missing spec](journeys.md#the-journey-spec), the Planner returns `status = "journey"` with a non-null spec, null `paths`, `steps`, `risk`, `workflow` and `need`, and no plan file, or stops with a need. The controller accepts that success only for that request and requires `plan` for ordinary planning.

Every key below is present. Only `before` may be null. Text, including each list entry, must contain a non-whitespace character. The shared declaration gives both roles the same field descriptions, bounds and choices.

| Key | Result type | Meaning |
| --- | --- | --- |
| `goal` | Prose | What the user wants to accomplish |
| `nodes` | Line | Initial VM count as a string of ASCII decimal digits, value 1 through 2147483647, the positive range of the lease's node count |
| `config` | Prose | Starting configuration for the target to bring up |
| `before` | Optional Prose | State to reach after startup and before the user acts, or null if none |
| `steps` | List of up to 30 Lines | Ordered actions in user terms, without commands. At least one for `full`. May be empty for `exploratory` |
| `expect` | List of 1 to 30 Lines | Observable outcomes in order, one Line for each `outcomes[].expected` the journey runner must return |
| `try` | List of 2 or 3 Lines | Things that might go wrong, covering repeat, reboot and recovery where applicable |
| `mode` | Choice of `full` or `exploratory` | Follow the given actions or find the route to the goal |

The [role checks](#what-code-derives-from-it) validate the count, nonblank text, the step minimum for the mode and the spec required by `status = "journey"`. A decimal Line lets the two roles use the existing result types without treating a count as an issue reference. The outcome limit and type let the journey runner report each expectation verbatim.

### What code derives from it

One package owns templates, and everything else asks it, so a field's name, type, cap and condition are stated once, in the template. A controller may read a result through a Go type for its role only if that type is generated from the template or held to it by a test.

**The JSON Schema** a harness receives. The root is an object whose properties follow the declaration's order; every property is required, no other is allowed, and an `optional` or `when` entry is nullable. That is the subset of JSON Schema that every adapter's native structured result accepts, as its [harness notes](agent-layer.md#harness-notes) record. A Choice is a string with its values as an enum, an Issue reference a positive integer, a Location an object of `path` and `line`, a Commit message an object of `subject` and `body`, a Line, Edit line or Prose a string, and a list an array with `maxItems` and `minItems`. A File has no property, since it is not in the document. Lengths are not in the schema, because that subset has no `maxLength`: each description states its type's rule and cap, and the constructors enforce them.

**The instructions**, as `Spec.Instructions`: the body of `common.md`, then the role's body, then a short section the package renders. That section gives the fixed paths at which the runner mounts the worktree, the brief's material, the output folder and the scratch folder in every sandbox (`/work`, `/launch`, `/out` and `/tmp`, [runner.md](runner.md#turning-it-into-a-sandbox)); the name of the repository's agent guidance file; and each declared file with its name, `doc` and cap. None of it depends on the job, so the role's attempts share it as a prefix. The fields are not listed there: the schema carries their descriptions, natively or, for a harness without a native structured result, stated in the prompt by the adapter ([agent-layer.md](agent-layer.md#capabilities-and-fallbacks)).

**The rest of the spec**: `Access`, `Web` and the output folder in `Dirs` from the declaration, and the limits after configuration's overrides.

**The lease** carries the template, the instructions and schema derived from it, and the template's digest, and the attempt record in the store keeps the digest beside the role. The runner validates against the template it was leased with, so a runner and a control plane of different builds agree on what was asked, and the measures can compare a role's attempts before and after its template changed.

**The checks a result passes**, in this order, by the runner when the turn ends, while the session can still be repaired, and again by the control plane, which is the one that posts ([delivery.md](delivery.md#what-a-result-may-cause)):

1. The document matches the schema. A harness with a native structured result enforces this, and the runner checks it for one without.
2. Each value passes its type's constructor, within the template's `max`.
3. Each entry is non-null exactly when its `when` holds, or else it is `optional`.
4. Each declared file is read as [Results and files](#results-and-files) says.
5. The role's own rules across fields, which no type states: for the reviewer, that a supplied cosmetic edit quotes the reviewed head where it replaces text, that a first review's findings carry nothing, and that each `carries` names a finding of the earlier review; for the checker, that it has one entry for each finding and confirms only sites the finder listed ([delivery.md](delivery.md#the-checker)); for the architecture reviewer, the rules of [delivery.md](delivery.md#what-it-answers). They are functions in the same package, keyed by role, so the runner and the control plane apply the same ones.

A failure at any step gets the agent layer's one repair turn, with a message that names each failure by its path in the result, such as `findings[3].at: line 900 is past the end of the file`, and a second invalid result fails the attempt. A value is never truncated.

**A result granted under another template.** **Proposed.** The control plane checks every result against the template its own build holds for the role, whatever digest the lease carried. When the digests differ, because an image with a changed template was deployed while the attempt ran, a result that passes is applied like any other. A change of wording or a raised cap leaves an earlier result valid. Adding a property such as `journey` makes an earlier result lacking that key invalid, since `optional` allows null but still requires the key. A result that fails is settled `fenced` ([control-plane.md](control-plane.md#attempts-and-leases)). It is recorded for its usage and the digest it ran under, counts toward no attempt limit and moves no list forward. The item's next grant runs the role again under the current template. The runner's check and its repair turn stay against the leased template, since that is what the agent was asked and the session can still be repaired there.

Two things decide it. The fifth check is Go code in the build, not text in the template, so validating against a previous release's template kept by digest would pair an old declaration with new rules and reproduce neither release's check; doing it faithfully would need the old build. And the controllers read a result through types derived from the current template ([What code derives from it](#what-code-derives-from-it)), so a result that passes only an old template is one the current code cannot act on, however it was validated. A template change is merged by the maintainer and deployed with an image, so the cost is one rerun of each attempt of that role in flight across an incompatible change.

| Considered | Outcome |
| --- | --- |
| Validate against the previous release's template, kept by digest | Rejected. It cannot run the previous release's cross-field rules, which are code, and its result is still read by code built for the current template. |
| The runner's validation alone | Rejected. The runner may be of an older build with looser constructors, and the control plane constructs every value again to post it, so the check costs nothing it does not already pay. |
| Fence every result whose digest differs | Rejected. A wording change would rerun every attempt in flight, though their results are valid under the current contract. |
| The current template, with a failing result fenced and rerun without counting | Chosen. |

### Results and files

A document does not belong in a JSON string. A plan or a hand-back runs to thousands of characters; in a string every newline and quote is escaped, one wrong escape loses the whole result, the agent cannot revise the text with the tools it edits files with, and a repair turn must emit all of it again. The 15-line limit, which a plan cannot meet, is therefore withdrawn, and a result is a small document plus named files:

- **The output folder** belongs to the attempt. The runner creates it in the work item's `reports/` when the attempt starts and mounts it read-write at a fixed path in the sandbox, outside the worktree. It starts with the input files the lease carries and, for a Re-checker of a rebase, the comparison the runner computes ([The Re-checker's comparison](#the-re-checkers-comparison)). Those files are not results. Nothing in it reaches a commit, and a read role can return a file while its worktree stays read-only. It persists across the attempt's turns, so an agent revises its plan in place in a later turn; a new attempt starts with a new folder holding only its own inputs.
- **The agent writes** each file its result needs under the name the template declares, before it ends the turn with the JSON document. Anything else it writes goes to the scratch folder.
- **The runner collects** when a turn ends with a result, and reads only the declared names. Each must be a regular file, opened without following a link, valid UTF-8, and a valid File. A File is Prose within its cap that holds text other than whitespace. The runner reads no more bytes than the cap could take, so an oversized file costs nothing to refuse. A declared file that is absent is a null value, valid only where its entry is `optional` or its `when` does not hold. Anything else in the folder is neither read nor sent.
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

A template change takes effect when an image of the control plane that holds it is deployed.

## Profiles

**Established** as configuration: [agent/roles.toml](../../agent/roles.toml) binds every row, and a test holds it to this table.

| Role | Profiles, in order | Prefers another family than | katl ran |
| --- | --- | --- | --- |
| Planner | `claude/opus/medium`, `claude/opus/high`, `codex/sol/high` | — | Architect, `opus/medium` |
| Implementer | `claude/sonnet/medium`, `claude/opus/medium`, `codex/sol/medium` | — | Engineer, `sonnet/medium` planned and `sonnet/high` unplanned; `codex/sol/medium` on request |
| Mechanical implementer | `claude/haiku/low`, `codex/luna/low` | — | Engineer, `haiku` for mechanical steps |
| Debugger | `claude/sonnet/high`, `claude/opus/medium`, `codex/astra/high` | — | Debugger, `sonnet/low`; `codex/astra/high` on request |
| Reviewer | `claude/opus/medium`, `codex/astra/medium` | The author of the head | Reviewer, `fable/medium`; `codex/astra/medium` on request |
| Risky-change reviewer | `claude/fable/medium`, `codex/astra/high` | The author of the head | Reviewer, `fable/medium` |
| Architecture reviewer | `claude/opus/medium`, `codex/sol/medium` | The author of the head | — |
| Scout | `claude/haiku/low`, `codex/luna/low` | — | — |
| Resolver | `claude/haiku/low`, `codex/luna/low` | — | `codex/terra/medium` on request |
| Fixer | `claude/sonnet/low`, `codex/sol/low` | — | — |
| Re-checker | `claude/sonnet/low`, `codex/sol/low` | The resolver or fixer that wrote the head | Reviewer, `sonnet/low` |
| Design proposer | `claude/opus/medium` and `codex/astra/medium`, one attempt each | — | — |
| Designer | `claude/fable/medium`, `claude/opus/high`, `codex/astra/high` | — | Architect, `opus/medium` |
| Investigator | `claude/opus/high`, `codex/sol/high` | — | — |
| Spike reviewer | `claude/opus/medium`, `codex/astra/medium` | The Investigator | — |
| Requirement judge | Same ordered list as Designer | The stopping author | — |
| Triager | `claude/opus/medium`, `codex/sol/medium` | — | Coordinator, `opus/medium` |
| Diagnoser | `claude/opus/medium`, `codex/sol/medium` | — | — |
| Decision | `claude/opus/medium`, `codex/sol/medium` | — | Coordinator, `opus/medium` |
| Journey runner | `claude/haiku/low`, `codex/luna/low` | — | Journey, `sonnet/low` |
| Journey runner, exploratory | `claude/sonnet/low`, `codex/sol/low` | — | Journey, `sonnet/low` |
| Journey judge | `claude/sonnet/low`, `codex/sol/low` | — | — |
| Log reader | `claude/haiku/low`, `codex/luna/low` | — | `haiku` for searches, logs and gates |
| Groomer | `claude/sonnet/low`, `codex/sol/low` | — | Planner and Washup, `sonnet/low` |
| Release planner | `claude/opus/medium`, `codex/sol/medium` | — | Planner's milestone scoping, `sonnet/low`, and the Coordinator's scope decisions, `opus/medium` |
| Release-notes check | `claude/sonnet/medium`, `codex/sol/medium` | — | Release agent, `opus/medium` |
| Washup | `claude/opus/medium`, `codex/sol/medium` | — | Washup, `sonnet/low` |

"katl ran" is `dev/agents/policy.toml` and `scripts/codex-role` in `katl-dev/katl`, with `codex/<model>` standing for the `gpt-6.x-<model>` it launched; "on request" marks a Codex profile used only when a brief asked for it, and a dash means the team had no such role. The table names seven model aliases: `claude/haiku`, `claude/sonnet`, `claude/opus` and `claude/fable`, and `codex/luna`, `codex/sol` and `codex/astra`. katl's `codex/terra` is not carried over: its one use was rebasing, which the resolver does on a cheaper profile, at $0.01 for the conflict on [issue #26](https://github.com/katl-dev/orchestrator/issues/26).

### Reading a list

The first entry is the profile a role runs on. A list is read two ways, and both move forward only.

- **Escalation.** The design that starts a role says which event moves its next attempt to the next entry: an authoring role that did not converge with its context, or whose fresh session on the same profile also failed ([delivery.md](delivery.md#handing-over)); the debugger after two failed fixes or an attempt limit, the scout after a miss on the same pull request ([delivery.md](delivery.md#when-the-scout-misses)). A role whose design names no such event does not escalate, and a list of one never does.
- **Pool step-down.** When the first entry's pool is not on pace for its model, the Budget controller moves the role to the next entry whose pool is ([budget.md](budget.md#step-down-across-pools)). Every list therefore ends on a profile from the other harness, so that the step-down has somewhere to go and one harness's outage or spent allowance does not stop a role. The design proposers are the exception, since their point is one attempt in each family.

For a role with the family preference, both readings try entries whose family differs from the author's first ([Independence](#independence)). When no other-family entry is configured or on pace, the role uses an entry from the author's family if one can run. If no entry can run, the role waits.

Entries past the first are not all stronger. The designer's second and third entries are for its pool alone: Fable has a weekly limit of its own ([budget.md](budget.md)), and a design waits for no failure to need them.

The planner starts on `claude/opus/medium`, as katl's Architect did, and escalates to `claude/opus/high`. Its cost follows the turns it takes times the context it carries, and on `claude/opus/high` kindling's 40 planner runs on this repository to 8 December averaged $0.90 a run, with thinking more than half of the dearest run's output. `claude/opus/medium` is still a step above the implementer's first entry, so the plan's decisions hold.

### Where Codex comes first

No list starts on Codex. Every authoring role starts on Claude, so the family preference sends judges to their Codex entries when those can run.

The evidence, from kindling's runs on this repository, does not support starting an authoring role on Codex, and it does not rule it out.

- `codex/sol/medium` ran as the implementer, reviewed by `claude/opus/medium`, from 3 to 5 December. Issues [#7](https://github.com/katl-dev/orchestrator/issues/7), [#8](https://github.com/katl-dev/orchestrator/issues/8), [#10](https://github.com/katl-dev/orchestrator/issues/10) and [#26](https://github.com/katl-dev/orchestrator/issues/26) merged after one or two implementer attempts. [#9](https://github.com/katl-dev/orchestrator/issues/9) took five, which [delivery.md](delivery.md#review-convergence) traces to the reviewer and not to the implementer. On [#70](https://github.com/katl-dev/orchestrator/issues/70) and [#34](https://github.com/katl-dev/orchestrator/issues/34) it stopped on a step the control loop lacked and on a missing design.
- After [PR #88](https://github.com/katl-dev/orchestrator/pull/88), with the planner on `claude/opus/high` and the implementer on `claude/sonnet/medium`, reviewed by `codex/astra/medium`. #34 merged after two implementer attempts.
- Those runs price Codex models with placeholders, and [budget.md](budget.md) measures the Claude pool only. Neither family's dollars per merged PR can be compared from kindling's ledgers of these runs.
- katl ran Codex only when a brief asked for it.

So the implementer's list starts where katl's policy and the current runs agree. Moving `codex/sol/medium` to the front of it is a one-line change that needs nothing else, since the reviewers follow by the rule below with no change to their lists. The move is made when Codex has real prices and a measured pool (the pool step-down above) and `codex/sol/medium` shows dollars per merged PR and implementer attempts per merge no worse than `claude/sonnet/medium` over comparable issues, by the per-profile measures of [budget.md](budget.md#measures).

### The risky-change reviewer's strength

**Proposed.** Since every authoring role starts on Claude, the risky-change reviewer prefers `codex/astra/high` for those heads when it can run. The list starts with `claude/fable/medium`, which reviewed katl's risky changes, so that profile is preferred for heads Codex wrote. Whether `codex/astra/high` is as strong is a measured question, and until the reading below says otherwise the list stays as it is.

**The measure: escaped defects per risky change, by the approving profile.** A risky change is a merged pull request whose merging head the Review controller classed risky ([control-plane.md](control-plane.md#risk-class)), and its approving profiles are the finder's and the checker's profiles of the review whose approval merged it ([delivery.md](delivery.md#review-convergence)). An escaped defect is an issue carrying a bug label ([issues.md](issues.md#labels)) whose triage names that pull request as the one whose change carries the defect ([issues.md](issues.md#triage)), filed within 90 days of the merge. A profile's rate is its escaped defects divided by its risky changes, over the risky changes merged at least 90 days before the reading, counted once for the finder's profile and once for the checker's. It is computed from the store and GitHub by the same kind of pure function as the other measures ([budget.md](budget.md#measures)), and a maintainer can check it by hand from the pull requests and the issues it lists.

**The measures of the other direction: what a review's blocks cost.** A review's finder is the reviewer attempt that reports each finding and its facts, and its checker is the attempt on a cheap profile that verifies those facts before code derives each finding's disposition from them ([delivery.md](delivery.md#review-convergence)). Escaped defects alone reward strictness without limit: a finder that blocks on remote cases loses nothing on that count while it costs rounds, author attempts and Action needed issues. In kindling, `codex/astra/high`'s risky reviews cost about $1.91 per change against `claude/fable/medium`'s $1.07, and the author work answering them $0.59 against $0.02. `codex/astra/high` converged in 16 of 29 review sequences, and eight of its sequences ended at the round limit as Action needed issues. Four measures count that cost. Each is computed for every finder profile and every checker profile, for each reviewer role:

- **Review rounds per merged change.** A review sequence is the reviews of one pull request under one plan, which is the cycle whose rejecting reviews count toward `work.review_rounds` ([delivery.md](delivery.md#review-convergence)); a round is one finder review of a head in it. A re-check that holds is not a round. The measure is the mean number of rounds in the sequences that ended in a merge. A sequence counts for the finder's and the checker's profiles of its first round, and one whose profile changed during it, which happens only when that profile could not run ([Independence](#independence)), is listed so that a reader can leave it out.
- **The share of review sequences that do not converge within the round limit.** Of the sequences that have ended, by a merge, a closed pull request, a `design` verdict or the round limit, the share that ended because their rejecting reviews reached `work.review_rounds` ([control-plane.md](control-plane.md#phase)). Each such sequence is listed with its pull request and what triage then did with the issue, an Action needed issue included, so the maintainer time it cost is visible beside the count. A `design` verdict is reported as its own share, since asking for a decision is not a block.
- **The checker's corrections of each fact field.** For each fact field the checker verifies (`origin`, `basis`, `trigger`, `consequence` and the sites of `elsewhere`), and for a finding the checker found not to hold, the share of findings in which the checker changed it. Grouped by finder profile it reads as how often that finder states facts the code does not bear out; grouped by checker profile, as how much that checker changes.
- **The share of findings whose disposition the checker's corrections changed.** Code derives a disposition from the finder's facts as reported and again from the facts as the checker left them, by the same rule. The measure is the share of findings in which the two differ, reported with its two directions apart: a block that the corrections made a follow-up or a nit, which is a false block the checker caught, and a finding that the corrections made blocking.

**Where they are computed.** When the Review controller applies a review, the store records, for each finding, the finder's facts, the checker's corrections and the disposition from each set of facts, beside the attempt records that already name each attempt's profile ([control-plane.md](control-plane.md#fields-and-where-they-live)). Both dispositions are recorded then rather than derived again at a reading, so that a later change to the rule does not rewrite what earlier reviews decided. The four measures are pure functions of those records and of the pull requests' review sequences in the store, computed and exposed as the measures of [budget.md](budget.md#measures) are, and each lists the pull requests and finding numbers it counts, so a maintainer can check it by hand from the reviews posted on them. GitHub supplies whether a pull request merged or closed, the head that merged, and the bug issues for the escaped-defect rate.

**The baseline** for escaped defects is `claude/fable/medium`'s rate on katl's risky pull requests reviewed by katl's Reviewer, counted the same way from katl's history before seter develops it, with katl's bug issues traced to the pull request that introduced each. seter's figure is on katl's risky changes; this repository's are too few and too unlike katl's boot, disk and update code to answer it. The other direction needs no baseline from history, because its bound is the round limit itself: a sequence that reaches it costs the maintainer an issue whatever profile reviewed it.

**The reading** is on 30 June 2027 and each quarter after, and it decides at the first reading at which `codex/astra/high` has at least 30 risky changes past the 90-day window. With `n` such changes and the baseline rate `b`, `codex/astra/high` is weaker when its escaped defects are at least `b × n + 2`; the margin of two keeps a single defect in a small count from deciding it. Over the `m` review sequences of risky changes it was the finder of that ended since its entry last changed, at least 30 of them, it is too strict when at least `0.1 × m + 2` of them did not converge within the round limit. `claude/fable/medium` ended none of its 33 sequences in kindling at the limit, and `codex/astra/high` ended 8 of 29 there, which this bound counts as too strict. Until it decides, nothing changes.

**How the reading weighs them.** The two directions are read in order and never summed. A sum needs a price for a defect shipped against a round spent, and nobody can set one; a risky change that ships a boot, disk or update defect costs more than the rounds any reviewer saves.

1. Escaped defects decide first. A profile that is weaker is weaker whatever it saves in rounds.
2. Only a profile that is not weaker is read for strictness, by the non-convergence bound above.
3. Rounds per merged change and the two correction measures move no profile by themselves. They explain a reading and go with any design issue it opens: a too-strict finder whose blocks the checker confirmed points at the disposition rule, since the facts held and the rule blocked them; one whose blocks the checker overturned while its sequences still failed points at the checker.

The checker's profile is read the same way for escaped defects, counted against it as the checker of the approving review, since a block it overturned can ship as a defect. A checker sets no disposition and so cannot be too strict, and it is not read for strictness.

**If it is weaker,** the Codex entry of the risky-change reviewer's list moves to a higher effort of the strongest Codex model, such as `codex/astra/xhigh`, which is a one-line change to configuration that leaves authorship, the independence rule and every other list as they are; the next reading after that change counts its approvals alone. Implementing risky changes on Codex so that Fable reviews them is the other way, and it is not taken first: it would make the implementer's list depend on the risk class, which an issue without a plan gains only from its paths and label, and it would move the hardest changes to undo onto the family with the less evidence as an author ([Where Codex comes first](#where-codex-comes-first)). If the higher effort is also weaker at its reading, the choice between the two is a design issue then. A weaker checker's entry moves to a higher effort of its model in the same way.

**If it is not weaker but too strict,** the Codex entry moves to a lower effort of the same model, such as `codex/astra/medium`, by the same one-line change, and the next reading counts that entry alone. If the lower effort is then weaker, or is still too strict, the profile is not what blocks, and the choice between the disposition rule, the checker's profile and the list is a design issue then, carrying the measures of step 3.

### Independence

**The rule.** A covered role prefers a profile whose model family differs from the author's and uses the author's family when no profile of another family can run. A role is covered when its verdict is the check that lets another attempt's work merge or be filed:

| Role | Judges | Why it is covered |
| --- | --- | --- |
| Reviewer | The author of the head | Its approval is what merges the change |
| Risky-change reviewer | The author of the head | The same, on the changes that are hardest to undo |
| Architecture reviewer | The author of the head | Its `leave` lets a duplicate merge as a recorded, deliberate choice ([delivery.md](delivery.md#what-code-does-with-it)) |
| Spike reviewer | The Investigator | Its approval lets the report merge. [Grooming](issues.md#grooming) uses the follow-ups reviewed with that report to decide what each dependant waits for |
| Checker | The author of the head | Its verification decides each finding's disposition, and so whether the change merges ([delivery.md](delivery.md#the-checker)) |
| Re-checker | The resolver or fixer that wrote the head | `holds` lets the head merge on an earlier review. When the rebase kept the change, the interdiff is empty and any profile can see it. When the fixer changed code, the re-checker is the only model that judges that code |

The [Requirement judge](#the-requirement-judge) also uses this preference against the stopping author because its answer can change the criterion for review. No other role is covered. The scout judges nothing. The Triager, Diagnoser and Decision roles choose what happens next within their own limits. None can approve a change. The journey judge's `flake` or `environment` leads to a rerun and an issue, never to a merge. Nothing reviews a design or a plan, so there is no reviewer for the rule to cover. A model rates text it wrote above text of equal quality by another model, and the more it recognises its own text, the more it does so ([Panickssery et al., 2024](https://arxiv.org/abs/2404.13076)). A judge from another family is the cheapest counter to that, and it is spent where an approval is the last check.

**Family.** Each model in the configuration declares its family ([agent-layer.md](agent-layer.md#configuration)). The family is not derived from the harness, because one harness can drive models of several families.

**The author.** The author is the attempt that pushed the head under review, and that push names its profile ([control-plane.md](control-plane.md#fields-and-where-they-live)). Each earlier review applied the preference to the writer of its own head, and a later review checks the diff since that head ([delivery.md](delivery.md#review-convergence)). For a change that one family began and another finished, the preference therefore uses the family that finished it. A head that no attempt wrote, such as the maintainer's push, has no family, and the first entry reviews it.

**Kept while it holds.** A pull request keeps its previous profile for a covered role if that profile is still listed, can run and has a different family from the author's. Otherwise the first other-family entry that can run takes over, with the earlier review in its brief. If no other family can run, the role keeps the previous profile if it is still listed and resolves, or uses the first entry that resolves. If none resolves, it selects the first entry. A new reviewer judges from the start and raises what the previous one had accepted, so keeping the profile where possible helps rounds converge. `agent.SelectIndependent` implements the selection among configured profiles.

**Configuration and dispatch.** At start-up, every referenced model must declare a family. A role may list profiles from one family. At dispatch, the controller uses the preference above and selects the first entry if the author's family cannot be resolved. The published review names the author's profile when the judgment comes from that profile's family or when the family comparison is unknown.

The template fixes the family preference for `reviewer`, `risky-change-reviewer`, `checker`, `architecture`, `spike-reviewer` and `rechecker`. Configuration chooses their profiles.

| Considered | Decision |
| --- | --- |
| Refuse at start and at dispatch rather than use the same family | Replaced by the maintainer's decision on #148: the preference keeps work moving when no other family can run, and the review says so. |

### The fixer's profile

The fixer starts below the implementer: `claude/sonnet/low` against `claude/sonnet/medium`. Configuration does not check this as an ordering. To check it, every model and effort across both families would need a rank, which no provider publishes. The rank would have to be invented and kept current by hand, and a wrong rank would refuse a sound configuration. The choice is about cost, not safety. A fixer that fails pushes the rebase as it is, for the implementer to fix from CI ([delivery.md](delivery.md#rebases)). A fixer on too dear a profile shows up in the per-role spend. "A tier below the implementer" is therefore a statement about this table and not a rule.

### The implementer after approval

**Proposed.** For [nits](delivery.md#nits) the implementer uses its first profile once. The brief names the approved starting head, lists the allowed files and gives the eligible findings with any suggested edits. It asks for only those cosmetic changes and an empty `follow_ups` list. The runner keeps the commit message and the control plane keeps the original author result. A stop drops the edit without escalation. When a review blocks, both forms of nit go into the ordinary fix brief instead.

## The Re-checker's comparison

**Proposed.** The runner gives the Re-checker the reviewed and current patches and an interdiff of the two computed from zero-context patches, with hunk line numbers and `index` lines removed, which is empty when the rebase kept the change. The Re-checker returns `holds` or `stale`, and is told to return `stale` when unsure, since a full review follows. A head that holds keeps its approval. The Re-checker compares rebases, including clean ones and repairs by the resolver or fixer. An [approved review's nit edit](delivery.md#nits) needs no comparison. When a review asks for changes, the author answers on the reviewed head before any rebase ([delivery.md](delivery.md#rebases)).

## Further roles

### Designs, spikes and triage

**Proposed.** These roles are specified in [issues.md](issues.md). The Designer's full-epic mode has its own read-only template and uses the Designer profiles. The architectural review adds two more below, and the review's checker one.

| Role | Profiles | Started by | Returns |
| --- | --- | --- | --- |
| Design proposer | [Profiles](#profiles) | WorkItem, for a design issue that blocks selected work | A short proposal and the unknowns that would change it |
| Designer | [Profiles](#profiles) | WorkItem, once the proposals are in and the spikes and any follow-ups blocking the design have closed | A documentation change and the drafts it creates, or `settled` with where the designs already decide it ([template](../../roles/designer.md)) |
| Designer closure | [Designer profiles](#profiles) | WorkItem, read-only for an obsolete issue | `close` with the requirement account, integrated replacement bodies and new drafts, `stands` with the reason, or `unsure` with the gap ([template](../../roles/designer-closure.md)) |
| Designer split | [Designer profiles](#profiles) | WorkItem, read-only for a full epic | Groups of existing children ([template](../../roles/designer-split.md)) |
| Investigator | [Profiles](#profiles) | WorkItem, for a spike that blocks selected work | A report under `docs/spikes/`, `answered` or `inconclusive`, and up to five typed follow-ups that name which of the spike's dependants wait for each ([template](../../roles/investigator.md)) |
| Spike reviewer | [Profiles](#profiles), preferably from another family than the Investigator's | Review, for an Investigator's report | Findings as facts against the spike criteria, on the report and its follow-ups together. Code derives the verdict ([template](../../roles/spike-reviewer.md)) |
| Requirement judge | Designer profiles | WorkItem, for a [delegated requirement conflict](#the-requirement-judge) | A reasoned choice, a design need or a refusal ([template](../../roles/requirement-judge.md)) |
| Triager | [Profiles](#profiles) | WorkItem, when the controller cannot link a `prerequisite` need, an attempt stops on a `design` need or a limit is spent | Checks the issue against its linked work, the tracker and the current default branch, then returns `retry`, `existing`, `task`, `design`, `maintainer`, `change`, `redo`, `split`, restricted `replace`, `close_issue` or `unresolved`. An unresolved stop or close finding carries the reason and evidence. Replans carry guidance, a replacement issue body and a disposition when a pull request is open ([template](../../roles/triager.md)) |
| Diagnoser | [Profiles](#profiles) | WorkItem, on [early scope evidence](issues.md#replacing-a-reviewed-delivery), before an eligible [hold](issues.md#diagnosis) or at the [ceiling](issues.md#rescoping-at-the-ceiling) | Cause, evidence and one permitted action. For an early assessment choose `continue`, `scope`, `seter` or `maintainer`. Otherwise below the ceiling choose `scope` for a reviewed implementation that needs dividing, or `retry`, `existing`, `task`, `design`, `seter` or `maintainer`. At the ceiling choose `seter`, `scope` or `maintainer` ([template](../../roles/diagnoser.md)). |

The Diagnoser uses the Triager's profile list for a comparable judgment. Run one unbatched [ask](agent-layer.md#asks) with a fresh session, read-only default branch, admitted tracker access and no web tools. It may be judging a refusal of a change. It can report insufficient evidence in its statement. Start with 30 minutes per turn and two compactions, with the usual single repair inside the attempt. No escalation, handover or resumption. The [diagnosis allowance](issues.md#diagnosis) includes a failed grant.

For a reviewed implementation return `scope_verdict` (`divide`, `keep` or `unknown`) and `scope_reason` (Prose) independently of the remedy, including on a fault. Use Prose for the cause, evidence and guidance. Reuse triage's issue references, draft and statement. A `seter` answer identifies affected attempts by IDs from the brief, the component (`control-plane`, `runner` or `both`) and the fix reference from the brief if known. WorkItem checks the IDs against the recorded stop and the reference against the deployment's records. No field authorises a build. Inactive fields are null.

In [restricted triage](issues.md#rescoping-at-the-ceiling) the brief lists only the available subset of `split`, `replace`, `close_issue` and `maintainer`. For `split` in any triage and `replace` in restricted triage require the [replacement account](issues.md#filing-the-replacement). Require `close` with an owned open PR and null otherwise, a reason establishing coverage and independence, ordered `parts` (key, planned task draft, outcome and design), `criteria` (item identifier, quote and part key in source order), `requirements` (quote and destination keys) and `findings` (checked identifier, part key and regression case, empty list without current blockers). Use Lines for keys, identifiers and design references and Prose for quotes, outcomes and cases. `split` supplies exactly two parts and `first_only`, a list of direct dependant numbers with reasons, empty when none. `replace` supplies two through eight parts and null `first_only`, and establishes whole delivery from the reviewed head. Code supplies placement and links. Neither action supplies a single draft, replacement source body or replan guidance. Check the answer against the recorded offer and scope before applying it.

A role template also declares the paths its change may touch ([The format](#the-format)), which the runner checks before it commits; the Designer's and the Investigator's are the documentation. The Designer writes no code and runs no tests or builds: its job is the decision and the work it leaves, and the checks are code's. A template also says whether the role has its harness's web tools: every role that writes a change does, and the roles that judge one do not ([delivery.md](delivery.md#equipped-attempts)). The Investigator's template is the only one that also asks for the other harnesses' sign-ins and the scratch tokens, which [issues.md](issues.md#what-this-accepts) states as an accepted risk and no containment. Designs are written on the strongest profile because a wrong design costs every change built on it, and nothing reviews them after it ([issues.md](issues.md#design-issues)), so the cheaper proposers do the wide exploration and the Designer runs once. The Triager is a Decision with a fixed answer set and its own brief, listed separately because it reads the repository.

No role grooms a spike's report into issues. The Investigator returns the follow-ups, the reviewer judges them with the report, and the WorkItem controller files them through intake, moves the spike's dependants onto them and closes the spike last ([issues.md](issues.md#grooming)). The scheduled Groomer reads the filed issues like any other.

Every role that can fail to finish returns `stopped` with a typed need in place of a question. An authoring role whose own build, test and fix loop does not converge returns the `handover` need, and what it wrote is kept for the attempt that follows ([delivery.md](delivery.md#handing-over)). There is no preflight: an agent fetches a module when it needs one, and the `environment` need remains only for reloading the shell after it added a tool ([issues.md](issues.md#the-environment-need)).

### The Requirement judge

WorkItem asks for one independent judgment under [The maintainer need](issues.md#the-maintainer-need). Use the Designer's ordered profiles because changing a requirement has the same downstream cost as a design error. Use a fresh session with no author transcript, handover session or shared writable tree. Prefer another model family than the stopping attempt by the [family preference](#independence), falling back to the same family when necessary. Requiring two families would strand work on a single available account.

Run one unbatched read-only ask with a 30-minute turn limit, two compactions and the usual single format repair within the attempt. No profile escalation, resumption, writes, extra credentials or web tools. It judges an author's evidence and must be independent of pages that may have steered the author. The controller supplies the complete typed need and options, admitted issue and comments, plan, review findings, check evidence, pull request and head diff if any, read-only default branch and admitted tracker access. Read seter's north star and the applicable repository rules and designs. Kindling has the north star in its checkout. For seter the controller includes the north star from its own build as reference material in the brief, since another target such as katl need not carry it. The target checkout supplies its own direction, guidance and designs. The judge cannot change either project's governing direction. Check both sides against their sources, including later maintainer direction. Refuse if the choice requires reserved authority, regardless of the author's scope, or the evidence is insufficient.

Return a Choice `action` and Prose `reason` and `evidence` naming the sources. The other fields are Prose, inactive fields null.

| Action | Required fields and meaning |
| --- | --- |
| `decide` | `original` quotes the clause and identifies its source, `replacement` gives the exact operative wording, `rejected` accounts for each discarded alternative and its cost. Choose a supplied option or give a better one within the same scope. Prefer the smallest reversible change that preserves the purpose of both requirements. |
| `design` | `question` states the separate design needed and why the current change cannot settle it. |
| `refuse` | `missing` identifies the reserved authority, conflict or evidence gap, `steps` says exactly what the maintainer must supply or decide, including the viable options. Explain why each proposed way forward falls short. |

A forced choice between the author's options would preserve a false dilemma. An unrestricted recommendation would leave routing to another reader. Validate the closed action set and fields before applying the [record, limits and default](issues.md#the-maintainer-need). The judge cannot approve a head or edit a design.

### The architectural review

**Proposed.** Two roles, specified in [delivery.md](delivery.md#architectural-review).

| Role | Profiles | Started by | Returns |
| --- | --- | --- | --- |
| Scout | [Profiles](#profiles); the next after a miss on the same pull request | Review, for a head that adds code outside tests | Up to fifteen candidates: a part of the change, and the places that already do something like it, each with what it does, what it is used for, its callers and how it differs. No judgment |
| Architecture | [Profiles](#profiles). On a head prefer a family that differs from the author's. Over merged changes use the first available profile | Review, before correctness review on a head or on a [window crossing](delivery.md#one-judgment-per-crossing) independently of delivery and washup | For a head, check the claimed owner against the routes, diff and scout sites. Return up to ten separate instances with [repair or shared test evidence](#decisions-and-owners), risk, cost and a decision of `leave`, `consolidate` or `issue`. In either mode give [one answer per measured candidate](delivery.md#what-the-reviewer-decides), `leave` or `issue` ([template](../../roles/architecture.md)) |

The correctness reviewers stop weighing duplication and treat this result as settled.

### The review's checker

**Proposed.** One role, specified in [delivery.md](delivery.md#the-checker), that verifies the facts of a correctness review's findings.

| Role | Profiles, in order | Prefers another family than | Started by | Returns |
| --- | --- | --- | --- | --- |
| Checker | `claude/sonnet/low`, `codex/sol/low` | The author of the head | Review, after each reviewer or risky-change reviewer result | For each finding: whether it holds, the verified origin, basis, trigger and consequence, the confirmed sites elsewhere, and optionally a duplicate and a group key. No disposition and no new finding ([template](../../roles/checker.md)) |

**What requires the outcome.** The Planner connects each failure case to the obligation it tests. The implementer follows the plan within that scope. An added guarantee alone is no reason to build a safeguard. Both correctness finders and the checker apply [the same test](delivery.md#what-the-plan-can-require) on fresh and carried findings. Disregard the plan sentence and identify what still fails. Keep explicit deferrals. Do not raise an Open decision just to withdraw an extra promise.

Return `findings[].basis` and `checks[].basis` as a single Choice, null only for a refuted check. Use the first sufficient source below. In Evidence name the criterion, section or caller and explain the link. In the checker's short Reason give the decisive link or why it fails. Code reads the choice and leaves interpretation of prose to the roles.

| Basis | What the role can establish |
| --- | --- |
| `issue` | The admitted request or its acceptance criteria require the outcome, including a failed spike criterion. |
| `design` | An applicable design requires it, even if absent from the issue. |
| `guidance` | A target rule requires it. |
| `behaviour` | The actual use, caller contract or observed consequence stands independently of any plan. Use this also for observations such as nits that need no written requirement. |
| `plan_only` | The plan alone demands the extra behaviour. Identify the extra condition. Use this only when a plan is in force. |

Classify Trigger separately. Only the first three sources can make a remote case ordinary by requiring it. Ordinary use and untrusted input need no written citation. The verified basis replaces the reported one in either direction before [disposition](delivery.md#the-disposition). Show it in the review and later briefs. Leave earlier records without this field unclassified for that measure and retain their decisions.

In the [recorded replay](delivery.md#the-disposition) of [#1682](https://github.com/katl-dev/orchestrator/pull/1682), all three grant windows are `plan_only` follow-ups from their first appearance. All three reviews still request changes. The first has the `issue` case of risk ignored at initial dispatch, the second a `behaviour` case of the debugger never running and the third a separate regression from acting on a known hold. As on #821, citing the plan can help prove a failure without being its sole basis.

The checker judges whether a finding is cosmetic from the harm it describes, even when the finder gave no line edits. It runs on a cheap profile because verifying a stated fact at a cited place is narrow reading, and the judgment that is left after it is code's. In the experiment of [delivery.md](delivery.md#the-disposition), `codex/sol/low` on Claude-written heads and `claude/sonnet/low` on Sol-written ones confirmed all 52 of a strong finder's findings and corrected a fact on 10. With every authoring role on Claude, the checker usually runs on the finder's family; independence is from the author, whose work it judges. It has no web tools and runs nothing, as the reviewers do.

### The washup

**Proposed.** One role, specified in [releases.md](releases.md#the-washup).

| Role | Started by | Returns |
| --- | --- | --- |
| Washup | Release, when a release ends, and every `washup.interval` in which none ends | A report, and at most five drafts of issues for causes that recur across items, each with at least two distinct issues or pull requests from the record as evidence and a priority below the top ([template](../../roles/washup.md)) |

katl ran its Washup on `sonnet/low` to gather evidence, and asked the design tier for the critique. Here code gathers the evidence, so the attempt does only the critique and starts where the Release planner does. The role judges no code change and has the web tools of an authoring role. Its brief is the record code builds from the store, never a transcript.

## Where a strong model searches

**Proposed.** Searching is a cheap attempt's job or code's, and a strong model is handed what was found, as places with excerpts that code cut, and opens more only when it must. The maintainer set this for the architectural review. It is applied where the search can be separated from the judgment, and not where reading is the work.

| Role | Applied | How, or why not |
| --- | --- | --- |
| Architecture reviewer | Yes | The scout's report for duplication and the numbered evidence code supplies for spread. Each answer cites only evidence from its candidate |
| Planner | No | It searches the repository and tracker itself. When it revises an earlier plan, its brief includes the earlier plan and the latest review of the recorded pull request |
| Debugger | Yes, as already designed | The failure bundle is built without a model and the Log reader cuts large logs ([delivery.md](delivery.md#delivery-loop)) |
| Implementers | Yes, as already designed | The context pack is built without a model |
| Triager | Partly | Its brief holds the evidence and the nearest issues by the scorer. It still checks the claimed obstacle against the repository itself, because what to look for is not known until it reads the claim |
| Diagnoser | Partly | Code assembles the stop, stream excerpts and build identities. The role checks the cause against the admitted evidence and the repository. |
| Designer | No | Reading the designs is the work, they are a few thousand lines, and a cheap summary drops the qualifications a design decision turns on. Revisit if a designer attempt's input grows with the designs |
| Correctness reviewers | No | The diff and what surrounds it are what they judge, and a finding often lies in code nobody thought to cite |
| Investigator | No | Finding out is its job |

Input tokens per attempt by role are the measure that shows where this is worth extending. The implementers' row changes with [delivery.md](delivery.md#the-inner-loop): an implementer returns a change it has run focused tests on, and "gates run" in its result is the runner's fact and no claim of the agent's.
