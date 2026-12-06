# Issues: states, blocking and intake

Status: proposal; kindling implements steps 1, 2, 8 and 9 of the [implementation plan](#implementation-plan) · Part of [seter](../north-star.md)

This design says which states an issue can be in, which labels and records carry them, what happens when work on an issue cannot continue, what the maintainer is shown when they are needed, how design issues and spikes are worked, how an issue is filed without creating a duplicate, and how what `katl-queue` does in `katl-dev/katl` becomes part of this repository.

Kindling implements it first, and the WorkItem and Scope controllers follow the same rules. Where the two differ, the section says so. Kindling is where these rules meet real issues, so it is improved as it is used and as what it teaches changes: its present form was enough to start on the orchestrator and is neither frozen nor built to be discarded. A lesson from running it is filed as an issue that names the design it bears on, which is how it reaches the orchestrator. The [implementation plan](#implementation-plan) says which parts kindling builds now and which wait for the orchestrator.

## Requirement

The requirement is stated independently of the current code.

1. An attempt that cannot continue says what it needs as a typed value with a complete explanation, never as a free-text question whose kind someone must guess.
2. What the orchestrator can resolve, it resolves without the maintainer: a missing tool or dependency mechanically, and a missing prerequisite or design by finding or filing the issue that provides it and waiting for it.
3. Exactly one state means "work on this issue has stopped until the maintainer acts". It is an explicit label, it is terminal, and only the maintainer leaves it.
4. When the maintainer is needed they read one complete statement of what blocks the issue, why, and exactly what to do.
5. No agent labels, links, files or closes anything. An agent returns a decision, and the control loop validates it and carries it out.
6. A design issue that blocks work is worked without asking. The maintainer is needed only for a choice that changes the north star or a stated requirement.
7. Filing an issue never creates a duplicate and never repeats without bound.
8. What `katl-queue` does is the orchestrator's own work, in a package kindling can use.
9. An investigation that blocks work is worked too. It ends in a report that lasts and in the issues its answer calls for, and closing it never releases work that its answer says must wait.
10. A merged change to the orchestrator's own code takes effect in a way that someone accountable chose. When work needs a newer build, either the maintainer is told exactly how to make one, or a supervisor outside the process makes it; in both cases unrelated work continues, the running process never replaces itself, and no change to that code reaches the default branch unless the maintainer merged it.

**Evidence.** Kindling's first attempt at [#70](https://github.com/katl-dev/orchestrator/issues/70) needed Go modules that were not in the module cache. The implementer could only return `blocked` with a question, kindling labelled the issue `kindling/stuck`, and the maintainer was asked something that was a defect in kindling's environment handling and no decision of theirs. The only account of the cause on the issue was a ledger table cell cut at 120 characters, which the maintainer could not act on.

## What exists

Kindling at the default branch has two labels, `kindling/skip` and `kindling/stuck`, a ledger comment and one comment per plan and review ([kindling/README.md](../../kindling/README.md)). An agent that cannot continue returns `blocked` and a question, and every `blocked` result, exhausted limit and repeated harness failure ends in `kindling/stuck`, which the maintainer removes.

A change in review at the time of writing adds a triager that decides what unblocks a stopped issue, a designer that writes design issues which block selected work, a refresh of the development shell after each implementer turn, and one rewritten comment that says what blocks the issue. Review of that change found the defects this design settles; each is named where it is settled.

Everything from here on is proposed unless it says otherwise, apart from what steps 1, 2, 8 and 9 of the [implementation plan](#implementation-plan) cover, which kindling does. A paragraph marked **Decided** records a direction the maintainer has given; its mechanism is still proposed.

## Labels

A label a tool applies about its own handling of an issue or pull request is prefixed with the tool's name, which is `kindling/` for kindling; the orchestrator uses its own prefix. Labels that describe the work, such as `kind/*` and `area/*`, are not. This design writes kindling's names.

Labels are inputs the maintainer sets, with two exceptions. `kindling/action-needed` is state, because the maintainer removing it is the event the orchestrator waits for; it is the only label whose presence the control loop reads as state. `kindling/maintainer-merge` is output only: the control loop writes it to show something it derived and never reads it back. Every other state is derived from GitHub's dependency links, the pull request and the ledger, so that no label can drift from what it describes.

| Label | Means | Added by | Removed by | The orchestrator reads it as |
| --- | --- | --- | --- | --- |
| `kind/task` | A change to deliver | The maintainer; the control loop on a task it files | The maintainer | Selected for work, by configuration (`issues.labels`) |
| `kind/design` | A decision to write into a design | The maintainer; the control loop on a design issue it files | The maintainer | Worked by the designer when it blocks selected work |
| `kind/spike` | A question to investigate | The maintainer; the control loop on a spike that a spike's report asks for | The maintainer | Worked by the investigator when it blocks selected work ([Spikes](#spikes)) |
| `kind/epic` | An epic: a deliverable whose issues are its sub-issues | The maintainer; the control loop on an issue of type Epic | The control loop, from an issue of another type; the maintainer | Read once, to give an issue that has no type the type Epic. It decides nothing: the type does ([Epics](#epics)) |
| `area/*` | The part concerned | The maintainer; copied by the control loop from an issue to the issues it files for it | The maintainer | Not read |
| Priority (the intake configuration's `priority: ` prefix) | How soon the work is planned and admitted | The maintainer; the control loop on found work it files, below the top priority ([releases.md](releases.md#found-work)); the control loop, at the top priority, on an issue triage files for a defect that fails a check on the default branch | The maintainer; the Groomer on issues the App filed, never one the maintainer set | Orders planning and admission. An open issue at the top priority holds its release's cut |
| `bug` | A defect in merged code | The maintainer; the control loop on an issue triage files for one | The maintainer | Not read |
| `kindling/skip` | Keep the orchestrator off this issue | The maintainer only | The maintainer only | Never worked. An issue it blocks waits |
| `kindling/action-needed` | The maintainer must act before anything else happens | The control loop; the maintainer, as a hold | The maintainer only | Terminal: nothing is done with the issue while it is set |
| `kindling/maintainer-merge` | On a pull request: it changes kindling, so the maintainer merges it | The control loop, from the pull request's changed paths | The control loop, when a later head changes none of them | Never read. Removing it changes nothing, and it is set again on the next pass ([Rebuilding kindling](#changes-to-kindling-are-merged-by-the-maintainer)) |
| `kindling/stuck` | Retired | Nobody | The control loop, once, under the [upgrade](#upgrade) rule | Upgraded, then deleted from the repository |

GitHub's other default labels (`duplicate`, `question` and the rest) are not read.

`kindling/action-needed` has no `kindling/` prefix because kindling and the orchestrator use the same label for the same state.

| Considered | Outcome |
| --- | --- |
| Keep `kindling/stuck` and let triage remove it | Rejected. One label then means both "triage has not looked yet" and "the maintainer must act", so the maintainer cannot filter on it, and a hold they applied by hand is removed by the control loop, which review of the change found. |
| A state label per derived state (`blocked`, `in-review`, `triage`), as `katl-queue` keeps on pull requests | Rejected for issues. Each is a projection that costs a write per transition and can be stale between passes, and none is something the maintainer acts on. The status comment below carries the same information with its reason. `kindling/maintainer-merge` is the one projection kept as a label, because the maintainer does act on it and it changes at most twice per pull request. The pull-request state labels arrive with the queue ([Moving katl-queue](#moving-katl-queue)). |
| No label: an Approval held only in the store or a comment | Rejected. The maintainer steers through GitHub, a label is the only thing they can filter the issue list by, and removing a label is the smallest act that says "continue". |
| One terminal label that only the maintainer removes | Chosen. |

## States

An issue's state is derived on every pass from GitHub and never stored. The first row that applies decides.

| State | Derived from | What the orchestrator does |
| --- | --- | --- |
| Done | The issue is closed | Nothing |
| Unselected | It lacks a selecting label, carries `kindling/skip`, or its text is not admitted | Nothing |
| Action needed | It carries `kindling/action-needed` | Nothing: no attempt, no rebase, no merge, no label, link or comment. The one write allowed is completing the ledger entry that records the hold |
| Filing | An issue whose pull request merged | Files the drafts in force (a design's, or the follow-ups of the implementer and the fixer), reads them back, then closes the issue, also when there are none ([Design issues](#design-issues), [Filing an issue](#filing-an-issue)) |
| Parent | It has a sub-issue, open or closed, and is not held | Nothing is worked on it. It waits while a sub-issue is open and closes when every one is done ([Sub-issues](#sub-issues)) |
| Epic | Its type is Epic, it has no sub-issue and it is not held | Nothing; it stays open ([Epics](#epics)) |
| Escalating | The ledger's last entry calls for the maintainer, or a mechanical cause does, and the hold is not yet recorded | Posts the statement, adds the label, records the hold |
| Carrying out | The ledger's last entry is a triage decision | Files or finds the blocker, links it, records the outcome |
| Grooming | It is a spike, it is open, and the pull request that carries its latest report has merged | Files the report's follow-ups, moves the spike's dependants onto them and closes the spike ([Spikes](#spikes)) |
| Waiting | GitHub records an open issue as blocking it, or it is in a dependency cycle | Nothing; the status comment names what it waits for |
| Triage | The ledger's last entry is a stop that triage may decide | Runs the triager |
| Held for the maintainer's merge | Its pull request changes kindling and is approved, green and up to date | Takes the pull request out of draft, asks once in a new comment, and waits. A pull request that is not yet all three is Working, so it is still fixed, reviewed and rebased |
| Working | None of the above | The delivery steps in [kindling/README.md](../../kindling/README.md): implement, check, open the pull request, review, fix, rebase, merge |

```mermaid
stateDiagram-v2
  [*] --> Unselected
  Unselected --> Working: selected
  Working --> Waiting: open blocker
  Waiting --> Working: blockers closed
  Working --> Triage: stop
  Triage --> Waiting: blocker linked
  Triage --> Working: retry
  Triage --> ActionNeeded: maintainer
  Working --> ActionNeeded: maintainer need
  ActionNeeded --> Working: label removed
  Working --> Filing: a pull request merged
  Filing --> Done: drafts filed and read back
  Working --> Grooming: a spike's report merged
  Grooming --> Done: follow-ups filed, dependants moved
  Grooming --> ActionNeeded: nothing to hand the dependants to
```

An open blocker makes an issue wait whether or not it has a pull request. Kindling today ignores blockers once a pull request exists unless triage recorded them, which makes a link the maintainer adds later mean nothing; a link is the maintainer's or the control loop's statement that the issue must wait, and it holds until the blocker closes. Kindling keeps its present behaviour until the status comment exists, because an issue that waits with a pull request open and nothing saying why would look abandoned.

**Transitions and who may make them.** An agent makes none. Its result is evidence the control loop acts on.

| Transition | Made by | Recorded as |
| --- | --- | --- |
| Selected or unselected | The maintainer, by labels; the control loop when a design issue or a spike starts or stops blocking selected work | The labels and dependency links themselves |
| Working to Waiting | The maintainer, by adding a blocked-by link; the control loop, carrying out a triage decision or grooming a spike | The link, and a `deferred` or `groomed` ledger entry when the control loop made it |
| Waiting to Working | Whoever closes the blocker: a merge by the control loop, the control loop closing a groomed spike, or the maintainer | The blocker's closed state |
| Working to Triage | The control loop, when an attempt stops or a limit is reached | The attempt's ledger entry with its need |
| Into Action needed | The control loop, from a `maintainer` need, a triage decision, a mechanical cause or a spent triage budget; the maintainer, by adding the label | A statement comment, the label, an `escalated` ledger entry |
| Out of Action needed | The maintainer only, by removing the label | A `released` ledger entry the control loop writes when it next sees the label gone |
| Filing to Done | The control loop, once every draft is filed and read back | A closing comment listing what stands for each draft, and the issue closed as completed |
| Parent to Done | The control loop, once every sub-issue is done | A closing comment listing the sub-issues, and the issue closed as completed |
| Parent to Action needed | The control loop, when a sub-issue was closed as a duplicate or as not planned without a closing marker | A statement comment, the label, an `escalated` ledger entry |
| Working to Grooming | The control loop, by merging a spike's report | The merged pull request, which names the spike without closing it |
| Grooming to Done | The control loop, once every dependant waits on what the report says it needs | A `groomed` ledger entry, a closing comment and the closed issue |

**GitHub dependencies** are the only record of what an issue waits for. The control loop adds a blocked-by link when it carries out a triage decision or grooms a spike, and never removes one. Before adding a link it walks the blocker's own open blockers, and it refuses a link that would close a cycle; the decision that asked for it is then invalid. On every resync it also looks for cycles among open issues, which only hand-made links can now produce, and the lowest-numbered selected issue in a cycle becomes Action needed with the cycle spelled out, since nothing else would ever move. Review found that the change in review detects only a direct cycle. Kindling keeps the direct check, and the walk and the resync check arrive with the orchestrator's issue graph.

**The ledger** stays one comment per issue, rewritten when an attempt ends. It records each attempt with a typed outcome and the control loop's own entries: `triaged`, `deferred`, `escalated`, `released` and `groomed`. Its table shows the outcome as a fixed word and, for a stop, the kind of need and a link to the comment that states it. It no longer carries prose in a cell, which is what cut the question on #70. The full text stays in the ledger's machine-readable record.

## Sub-issues

A sub-issue link says what a parent consists of, not what order its parts are worked in. Blocked-by links say the order, and the two stay apart: a parent is not blocked by its sub-issues, and a sub-issue is not blocked by its parent.

**A parent is never worked.** An issue with a sub-issue, open or closed, gets no planner, implementer or designer, whatever its labels. It is decided right after the Action needed cases, so a hold on a parent is recorded and released like any other, and a held parent is left alone. Its sub-issues are the work.

**Closing.** While a sub-issue is open the parent waits, and its status says how many of its sub-issues are closed. When none is open, each closed sub-issue counts as completed unless it was closed as a duplicate, or as not planned without a closing marker. A closed state with no reason counts as completed, which is what issues closed before GitHub kept reasons have. If any sub-issue did not count, the parent becomes Action needed instead, naming each one with its reason, since a requirement may have been dropped. Kindling decides this once, when no sub-issue is open, so the maintainer sees every dropped part in one statement. The statement asks the maintainer to close the parent, unlink the sub-issue, or reopen or replace it. Removing the label without changing the sub-issues makes kindling escalate again, because nothing remembers a waiver.

Otherwise kindling closes the parent as completed, with a comment listing its sub-issues under a `closing` marker. The comment is found by its marker, and a closed issue derives no further step, so a pass after a crash between the two writes only closes the issue. Because the parent closes as completed, a parent's own parent counts it as completed, and nested parents close from the bottom up with no further rule. A parent's own blockers do not stop it closing; they only hold its sub-issues, since all parts done is the parent's definition of done.

**The closing marker.** A sub-issue that a designer accounted for in full ([Design issues](#design-issues)) is closed as not planned with a comment giving the designer's account. That comment carries a `closing` marker, written under kindling's own login, whose payload lists in `moved` the issues that carry the sub-issue's requirements. A sub-issue with such a marker counts as completed once every issue in `moved` is closed, and while one is open the parent waits for it by number. The marker is read only in a comment by kindling's own login, so another login cannot make a dropped sub-issue count. This is the contract with the change that closes a sub-issue this way, which must write the marker.

**Inherited blockers.** A parent's open blockers hold each of its sub-issues, through every level, and an issue blocked by a parent waits until the parent closes. A selected issue's waiting counts its own open blockers and those of every open ancestor. A sub-issue's place in the slot order counts what waits on its parent: the parent counts as waiting on each of its open sub-issues, so whatever waits on the parent counts as waiting on them too.

**What joins the list.** Sub-issues are selected by their own labels, as any issue is. A parent that blocks a selected issue joins the list, as a design issue does, and so does the open parent of a selected issue, so that each is reconciled and closed. A joined issue still has to be admitted: a parent labelled `kindling/skip`, or filed by an author outside the configured authors, is left alone, and a parent with no selected sub-issue or dependant is the maintainer's own. An issue blocked by a parent that waits on a sub-issue kindling will never work, because it lacks a selecting label or is not admitted, is shown with that sub-issue as the reason it waits.

**Status.** The status lists each open parent that kindling reconciles, with how many of its sub-issues are closed as its reason.

**Creating.** When the control loop splits an issue or files the parts of one, it links each part to the issue as a sub-issue, by reading the issue's sub-issues first and adding the link only when it is missing, since GitHub refuses a repeat. A designer's drafts are siblings of the design issue, filed under its parent, never its sub-issues. This applies to a triage `task` that files a part of the issue rather than a prerequisite, and to grooming. A prerequisite is a blocker and not a part, so it is linked as a blocker.

**An issue that becomes a parent after work started.** A running job finishes and no further step is taken. An open pull request on its branch is left for the maintainer to close.

## Epics

Kindling does what this section says. An epic groups the issues of one deliverable as its sub-issues.

**The type is the authority.** An issue of type Epic gets `kind/epic` and loses any other `kind/*` label. An issue that carries `kind/epic` and has no type gets the type Epic, once, and the type is checked in GitHub's answer because GitHub drops a type it will not set without an error; a missing type is logged as an error naming the access, push access, that the sign-in needs. After that the type decides: `kind/epic` on an issue of another type is removed. Kindling never reads the label to decide anything, so an issue that only carries the label is not an epic, for filing or anything else, until the next pass gives it the type. Each write is decided from a fresh listing of the open issues and skipped when the issue already matches, so a repeated pass writes nothing. The pass covers the issues the configured authors filed that do not carry `kindling/skip`, whatever their other labels, because an epic normally lacks the label that selects work.

**An epic is never worked.** It gets no planner, implementer or designer, whatever its labels, and also when it has no sub-issues. An epic with sub-issues is a parent and closes as [Sub-issues](#sub-issues) says; an epic with none stays open.

**Done when and acceptance.** An epic's body states a `**Done when:**` as behaviour that can be observed. One of its sub-issues is its acceptance task: a task, blocked by the epic's other sub-issues, whose change shows the Done-when with a test or journey that `scripts/check` runs. The epic closes as any parent does, so the acceptance task is the last sub-issue to close. Filing makes it so: every draft filed under an epic is linked as blocking the epic's acceptance task ([Design issues](#design-issues)). Kindling builds nothing to judge an epic complete. It recognises the acceptance task by an `**Accepts:** #<epic>` line in its body, and reads that line only to report an epic that has none.

**Reported, not repaired.** `kindling status` and the log name each of these cases, and kindling changes no link, type, label or state of the issues concerned:

- an open epic with an open pull request from kindling;
- an epic closed while a sub-issue is open;
- an issue that is not an epic and has sub-issues;
- an open epic with no `**Done when:**`;
- an open epic that has sub-issues and no acceptance task, in any state, so that a closed acceptance task is not misreported.

The log names a case once, when it first appears.

**Status.** `kindling status` groups open issues by their nearest open epic ancestor, so a task under a sub-parent still groups under its epic. Each open epic is a heading, with ` (empty)` when it has no sub-issues, and issues under no epic follow. The reported cases follow the table.

## Why an attempt stops

Every role that can fail to finish returns `stopped` with a need in place of `blocked` and a question. The need is a field of the result, composed of the types in [delivery.md](delivery.md#what-a-result-may-cause): a Choice of kind, a Line that names what is missing, Prose for what cannot proceed and what was tried and Prose for why the attempt cannot provide it, and an Issue reference when the agent knows the issue that provides it. The two Prose fields are not asked of a `handover` or an `environment` need, which carry their own. The group is declared once, as `need` in [roles/common.md](../../roles/common.md) ([roles.md](roles.md#the-format)).

| Need | The agent means | Also carries | Handled by | Model call |
| --- | --- | --- | --- | --- |
| `environment` | A tool the change needs is not in the development shell, and the turn has added it to the shell's declaration | A list of command names, each a Line | The control loop reloads the shell and resumes the same session. No check runs, nothing is committed and no round is spent | None |
| `handover` | Its own build, test and fix loop is not converging, or the task is more than one attempt can finish | Prose for what it tried, the state of the worktree and what it concluded, and a Choice of what it suggests ([delivery.md](delivery.md#handing-over)) | By rule: a fresh session, the next profile, or triage. The worktree is kept for whichever follows | None, unless it reaches triage |
| `prerequisite` | Another change must land first | | Triage | Triager |
| `design` | A decision the designs leave open must be made first | | Triage | Triager |
| `maintainer` | Only the maintainer can provide it | A Choice of category and Prose for the steps | Action needed, directly | None |

An exhausted attempt or review limit, including reviews that do not converge, is a further cause, raised by the control loop and not by an agent, and it goes to triage. A turn that a runtime, spend or compaction limit stops is treated as a `handover` whose text the control loop obtains or builds ([delivery.md](delivery.md#handing-over)).

### The environment need

**Decided.** An attempt that writes a change has the network ([delivery.md](delivery.md#equipped-attempts)), so it fetches a module itself, with the repository's own tool, inside its turn. What it cannot do inside a turn is use a tool the development shell does not provide, because the environment is a function of the commit (principle 9) and the shell is evaluated between turns. The `environment` need is what remains for that case, and it is all that remains of an earlier proposal in which the control loop fetched everything an agent listed.

The turn adds the package to `flake.nix`, lists the command names it expects, and ends with the need. The control loop evaluates the shell the worktree now declares, checks that each listed name is on its `PATH`, and resumes the same session with a report that names each as provided or not. No check runs, nothing is committed and no round is spent. Each name is validated as a command name before it is looked up. An attempt gets a small number of reloads (two by default); when they are spent and a name is still missing, the control loop ends the attempt as `stopped` with a `prerequisite` need that it composes from the list and the last report, and the issue goes to triage. Where the harness cannot resume, the same worktree goes to a fresh session with the report.

A tool the agent wants only for an experiment it will not commit needs none of this: it downloads and runs it in `/tmp`.

The reload still runs after every finished turn, before the checks, as kindling does today, together with the command that fetches what the commit's module files declare, so that the offline checks have everything the commit declares. That command runs on declarations an agent wrote, with network, and holds no credential. It is given no tighter containment than that, because the attempt whose declarations it reads already had the network and ran its own code there; what must be protected is the cache that checks read, which is the runner's ([runner.md](runner.md#disk-lifecycle)).

**What the network made unnecessary.** These were proposed here and are withdrawn.

| Withdrawn | Why it is no longer needed |
| --- | --- |
| Preflight: the first turn lists every tool and module it foresees before writing code | The agent fetches a module at the moment it needs one. A tool still costs a stop, and one stop when the need is met is cheaper than a prediction on every issue |
| Modules in the `environment` need, the configured command that adds a module, and the validation of module paths passed to it | The agent runs the repository's own tool |
| Tools and modules carried by a plan or a filed issue and prepared before the first turn | The same |
| Running the fetch commands with the default branch's tools, so that an agent cannot name a binary that runs with network | The agent already runs what it likes with network. Only the cache's integrity was worth protecting, and that is the runner's work item cache |
| Rules for which dependency an agent may choose | None are added. A new dependency is part of the change and is judged by review like the rest of it |

| Considered | Outcome |
| --- | --- |
| Free text, with the triager classifying every stop | Rejected. It spends a model call on the cases that need none, and it let the implementer misuse `done`: told to return `done` to have a dependency fetched, a half-finished change that happened to pass the checks was committed and pushed, which review found. |
| A separate preflight agent | Rejected by the maintainer. It is a model call on every issue to predict what the implementer finds for itself. |
| A command inside the attempt that makes the control loop act while the agent waits | Rejected by the maintainer. The agent would sit idle on a held session, against principle 1, and the command is a path from a running agent into the orchestrator, against principle 3. |
| The control loop fetches tools and modules that a typed need lists, with preflight | Replaced by the maintainer's decision to give attempts the network. |
| The agent fetches what it needs; a typed need remains only for reloading the shell | Chosen. |

Kindling keeps one cache shared by every issue, because a cache per work item belongs with the runner's disk lifecycle and would make every issue fetch and build from cold. A check, which runs agent-written code, and now an attempt too, can therefore write to a cache that another issue's check reads; it is listed with kindling's known gaps.

### The maintainer need

This need goes straight to Action needed and no model may overrule it. The two possible errors are unequal: an escalation that was not needed costs the maintainer one read and one label removal, while a model that overrules a real one spends attempts on work that cannot succeed, or proceeds on a choice that was the maintainer's. Three things keep it narrow. The result must name a category from a fixed set: access or a credential, spend, a change to the north star or to a stated requirement, something outside the repository, or the orchestrator's own installation. It must carry the three parts of the statement below, and a result without them is invalid. And how often the maintainer's answer to a category was simply to remove the label is measured, so that a category agents misuse gets a rule.

## Triage

The triager is one bounded attempt that decides what unblocks a stopped issue. It reads the repository read-only and changes nothing. In the orchestrator it is a kind of Decision ([roles.md](roles.md)).

**Brief.** Review found that the triager was given only the reason the issue stopped. It gets the issue and its admitted comments, the typed need, every handover since the issue was last released, the last check report, the latest review and its findings, the plan if there is one, one line per ledger attempt, and the admitted open issues that the scorer ranks nearest to the need, each with its number, title and first paragraph.

**Decisions.** The result is a Choice with the fields the choice requires.

| Action | Means | The control loop then |
| --- | --- | --- |
| `retry` | Nothing blocks the issue, or what did is fixed. Carries guidance for the next attempt | Grants one attempt, with the guidance in its brief |
| `existing` | An open issue provides what is needed | Links it as a blocker, after the cycle check |
| `task` | A separate change must land first, or the issue is too big for one attempt and this is the part that can land first. Carries a draft, and guidance on what then remains of the issue | Files it through [intake](#filing-an-issue), links it, and puts the guidance in the next brief |
| `design` | A decision must be made first, and it can be made within the north star. Carries a draft | Files a `kind/design` issue through intake and links it |
| `maintainer` | Only the maintainer can resolve it. Carries the category and the statement | Makes the issue Action needed |

A `task` or `design` result also says whether the issue fixes a defect in merged code, and whether that defect fails a check on the default branch. The filed issue's body states the root cause or what is needed to find it. The control loop creates the issue with `bug`, and with the top priority when the defect fails a check; an existing issue that the draft repeats keeps its labels. Several issues held up need nothing more, because the slot order counts what waits on an issue.

Triage does not file a spike. A stopped issue that needs a fact found out gets a `design` issue, or goes to the maintainer; a question worth a spike is one the maintainer, a spike's own report or a design issue's proposers or designer raises ([Design issues](#design-issues)).

A decision the control loop cannot carry out (a blocker that is closed, that would close a cycle, or a draft that intake refuses) is invalid. The issue is triaged again with the refusal in the brief, and that counts against the budget.

**Budget.** Review found that `retry` granted a whole new allowance and that each deferral multiplied the attempt limit: with four attempts and two triages an issue could spend twelve implementer attempts. Allowances become additive.

- Attempts by the issue's author role are counted since the maintainer last released the issue, or since it was opened, and a triage decision does not reset the count.
- `retry` grants one more attempt. A blocker that triage linked and that has since closed grants two, because the repository has changed. Planner attempts are never granted afresh.
- An issue is triaged at most `limits.triages` times since the maintainer last released it. With the defaults the ceiling is eight author attempts in place of twelve.
- An issue the control loop filed is not triaged, so triage cannot build a chain of its own issues.

When the budget is spent, or the issue is one the control loop filed, the triager runs once more with `maintainer` as its only action, so that the maintainer's statement is written by something that read the evidence. If that run fails, the control loop posts a fixed statement with the evidence attached.

Repeated harness failures never reach the triager, which would meet the same failure. They become Action needed with a fixed statement in the installation category.

## Action needed

`kindling/action-needed` is terminal. While an issue carries it the orchestrator starts no attempt, does not rebase or merge its pull request, and changes none of its labels, links or comments. It never removes the label.

**What the maintainer sees.** Entering the state posts a new comment, because GitHub notifies on a new comment and not on an edit. The comment is the whole statement, and nothing in it is cut:

```markdown
## Action needed: <one line saying what is missing>

**What blocks this issue.** <what cannot proceed, and what was tried>

**Why the orchestrator cannot resolve it.** <the category, and the reason in this case>

**What to do.** <the steps, concrete enough to follow without reading a log>

**Then** remove the `kindling/action-needed` label. Work continues with a fresh attempt allowance, and any comment you add here goes into the next brief.

Raised by the <role> attempt of <time> (`<profile>`). <a link to the pull request, when there is one>

<details><summary>Evidence</summary> the last check report and review findings </details>
```

The heading is the need's Line and the three middle parts are Prose fields of the result that raised it, each within the type's limit. A value over the limit is invalid and gets the agent layer's repair turn; it is never truncated. A mechanical cause (a cycle, harness failures, a protected section, a build of kindling that lacks a merged fix, a spike with nothing to hand its dependants to, a hold from before the upgrade) uses a fixed template that the control loop fills from facts it holds.

**Order and repeats.** The control loop posts the statement, then adds the label, then writes the `escalated` ledger entry. The statement carries a marker keyed by the ledger entry that raised it and is found by that key before it is posted, the label has already-set semantics, and the ledger entry is written only if the ledger does not end with it. A crash after the label and before the entry leaves a labelled issue with an incomplete ledger; completing that entry is the one write made in this state, and without it the removal of the label could not be told from the label never having been added.

**Leaving.** When the label is gone and the ledger ends with `escalated`, the maintainer has released the issue. The control loop writes `released`, which resets the attempt and triage counts, and the issue is derived afresh. A label the maintainer adds by hand is recorded the same way, without a statement, and released the same way.

**In the orchestrator** this state is how an Approval or any other escalation of [releases.md](releases.md#the-escalation-set) appears on its issue, and entering it is what [human-interface.md](human-interface.md) notifies on. A Decision does not escalate at its deadline; it takes its default ([control-plane.md](control-plane.md#controllers)). The App adds the label there, so GitHub's record of who added a label tells a hold of the maintainer's from the orchestrator's own without the ledger.

## The status comment

The comment the change in review adds says what blocks the issue at the moment it is written. Nothing rewrites it when a blocker closes or the issue resumes, so it goes stale, which review found. It becomes a projection: one comment per issue, rendered from the derived state on every pass and rewritten only when the rendering differs. It says what the issue waits for in full: each open blocker with its number and title, why the blocker was linked when the control loop linked it, and the reason the orchestrator does not work a blocker when that is so (it is skipped, Action needed, not admitted, or a spike or design issue that blocks nothing selected). Because it is rewritten in place it notifies nobody, which is right for everything the maintainer need not act on.

The projection is built with the orchestrator. Until then kindling keeps the one comment it rewrites when it links a blocker, which can be stale after the blocker closes; `kindling status` and the log say what each issue waits for at the moment they are read.

## Design issues

A `kind/design` issue is selected when it blocks a selected issue, directly or through other design issues and spikes, or when triage or a spike's report filed it. Nobody is asked first. A design issue that blocks nothing is left alone until the maintainer records what it blocks.

**Proposed.** A design issue is worked in one pass, without a review loop. Issue [#81](https://github.com/katl-dev/orchestrator/issues/81) showed why: a cheaper reviewer of another family sent eleven findings back to the designer, whose second attempt cost nearly as much as its first and then stopped because it could not read the tracker. The expensive model is used once, where judgment is needed, and the work around it is done by cheaper roles or by code.

1. **Proposals.** Two proposers, on `claude/opus` and `codex/astra`, each write a short proposal without seeing the other's: the requirement as they read it, the approach, the alternatives rejected and why, the main risks and what they learned from other projects. Each also lists the unknowns that could change the design, naming for each the decision it would flip and why neither the repository nor the web answers it. Both have the network, web tools and read access to the tracker ([Tracker context](delivery.md#tracker-context)). The control loop posts each proposal on the design issue under its own marker, which is how a repeat finds it.
2. **Unknowns.** Code caps the number of unknowns and removes duplicates through [intake](#filing-an-issue); no model judges which matter, since the proposers already had to say what each would flip. Each that remains is filed as a [spike](#spikes) blocking the design issue, and the design waits until the spikes' reports have merged.
3. **The design.** The designer, on `claude/fable`, runs once with the proposals and the spike reports in its brief. It works out the path forward from them, which may be neither proposal, and the drafts of the work that follows from it. It writes documentation only: it does not write code or run tests or builds, since the design's job is the decision and the work it leaves, and the checks are code's. It checks its own work before returning: the issue's questions and its Done-when are answered; nothing contradicts the north star, `AGENTS.md` or another design; proposed behaviour, established behaviour and open questions are distinct and status lines true; every design that depends on the decision changes with it; and every worked example and number holds. An unknown it finds itself ends the attempt once, with the question and a short record of where it got to; the control loop files it as a spike and the next designer attempt starts from that record.
4. **Drafts.** Kindling does what this step says. The designer's result carries drafts for the work the design creates, as `task` issues, and for each point the design leaves undecided, as a `design` issue for a choice or a `spike` for a fact. A task that cannot start until such a point is settled names that draft in `after`, and the designer names in `blocks` each open issue that waits on the design issue and cannot start until the draft is done. The design holds no list of this work and no open question.
   - **Work in another epic.** When no issue exists for work that belongs to another epic and the work is not yet designed, the designer drafts an `epic` under that epic, a `design` draft under the new epic and the new epic's acceptance task, and the task lists the epic draft in `after`, never the design draft. The task then waits until the new epic closes, which is after the work is built, and not only until it is decided. An epic draft states a `**Done when:**`, which for an epic drafted for a task is the requirements that task has, and comes with exactly one acceptance task in its batch, a `task` whose `parent_draft` is the epic and whose `accepts` flag is set. Kindling writes the line `**Accepts:** #<epic>` into an accepting draft's body after the body, since the designer cannot know the number of an epic filed in the same batch. A batch with an epic draft that lacks either, an `accepts` flag on a draft that is not a task or has no epic as parent, or two accepting drafts for one epic is refused before anything is filed.
   - **The acceptance task waits on every draft under its epic.** Each issue filed for a draft whose parent is an epic is linked as blocking that epic's acceptance task, in the batch that filed the epic or in a later one. The acceptance task is the batch's accepting draft for that epic, or else the open sub-issue of the epic whose body has the epic's `**Accepts:**` line, the lowest number when there are several; an epic with none gets no link, and the epic pass reports it. An issue that stands for a draft by matching an existing one gets no link, since it may sit under another epic. The links are added with the others, so the cycle check and the read-back apply.
   - **Kept until the merge.** Before it pushes a head, each designer attempt posts its drafts as one comment on the design issue, under a `drafts` marker holding the attempt's start, which keys the comment to the attempt's ledger entry. The comment is created once per attempt and never rewritten, so a crash between the comment and the push cannot replace the drafts of the head that merges; a comment that no ledger entry names is never read. The drafts in force are those of the latest designer attempt in the whole ledger that pushed a head. Following the authorship of the merged head through rewrites was rejected, because a maintainer's commit on the branch has no author and the drafts would be lost. Each result replaces the drafts whole, and a fix or conflict brief shows the drafts in force, so a later attempt does not drop them. A restart reads them back from the issue.
   - **Checked at the end of the turn.** The control loop runs the intake checks of [Filing an issue](#filing-an-issue) on the result's drafts, and checks that the comment that keeps them fits in the 65,536 characters GitHub allows. A report goes back to the designer within its turn as a failed round, like a failed check, and nothing is pushed.
   - **Filing and closing.** The merge of the design's pull request refers to the issue and does not close it. Once the pull request has merged, the control loop files the drafts in force through the one intake operation, with the design issue as their source, so they become its siblings under its parent. It reads every parent and link back, posts a closing comment listing the issue that stands for each draft, and closes the design issue as completed. The issues that wait on the design issue therefore keep waiting until every draft exists. A draft's link to the design issue's dependants holds them longer, and a dependant the designer leaves out starts when the design issue closes.
   - **Action needed.** A draft that can no longer be filed, such as a blocker that closed since the turn, makes the design issue Action needed with the refusal. So does a merged design with no comment for the drafts in force: treating it as nothing to file would drop the work silently. The filing step comes after the Action needed cases, so a hold on a merged design is recorded and respected like any other.
5. **Checks and merge.** The design is not reviewed. A failed check, such as a broken link, goes to the fixer, never back to the designer. Once the checks pass and the paths are documentation (below), the control loop merges it. What this accepts is that a wrong or steered design merges unread and is found when later work stops on it.

The Planner, which plans an issue before its first implementer attempt, does not run for an issue the Designer drafted, since its body already meets the plan's standard ([delivery.md](delivery.md#delivery-loop)). The designer's instructions require that standard of every task issue it drafts.

**Nothing keeps the diff to documentation.** A role's template declares the paths its change may touch, and for the designer those are `docs/`, `AGENTS.md` and Markdown files elsewhere. The control loop checks the worktree's changed paths before the checks run, and a change outside them fails the round with a report naming the paths. This is enforced where the commit is made, which the agent cannot reach. Mounting the rest of the worktree read-only was considered and rejected: binding single files breaks the atomic writes editors make, and the control loop would still need the check to say what was wrong.

**A design issue with nothing to change.** The designer may return `settled` with Prose naming where the designs already decide the question. The control loop posts the answer on the issue under its own marker and closes it; both are found before they are repeated.

**When the maintainer is needed.** The designer returns a `maintainer` need when the best choice changes a goal, a non-goal or a principle of the north star or a requirement the issue states. The designer still writes its recommendation and the options, which become the statement. One mechanical guard backs the judgment: configuration lists protected sections, initially the north star's Goals, Non-goals and Principles, and a pull request whose diff changes one is never merged by the control loop. Once it is green the issue becomes Action needed with the changed text quoted, and removing the label approves that head; a later head that changes a protected section asks again. Protecting the whole file was rejected because every new design adds a row to the north star's tables.

## Spikes

**Decided.** The orchestrator works spikes, and kindling does so first. A spike produces a report, the report is turned into new issues, and the spike is closed. This section proposes how that loop runs.

A `kind/spike` issue asks a question whose answer decides what work exists. Three properties separate it from a task or a design issue. Its product is knowledge, which has to outlast the issue. Its answer usually creates work that nobody could have filed before. And other issues wait on it for that answer, so closing it is the moment they start, and they must by then be waiting on whatever the answer put in their way.

### What the open spikes need

**Decided.** "Spikes needs to be able to answer the question from the spike", and the setup that lets them is the simplest one, not a fully contained one: "I dont think we can or should be trying to make this a completely secure setup, if we did we would need to have a vm with access and even then agents are good at using side channels".

Four spikes are open at the time of writing, and each one's "Done when" is a change to a design. None can be answered from the repository alone.

| Spike | Blocks | What answering it needs | How the Investigator gets it |
| --- | --- | --- | --- |
| [#2](https://github.com/katl-dev/orchestrator/issues/2), whether each plan's terms cover an unattended fleet | Design #23 | The published terms of each plan, and which plan each account is on | It reads the terms on the web and asks each signed-in harness for its plan. Accepting the reading as the basis of the cost case stays the maintainer's, which they do by reading the merged report |
| [#3](https://github.com/katl-dev/orchestrator/issues/3), whether a runner can read plan usage | Design #23 | Running each harness signed in to its real plan and observing what it reports to a headless caller | It runs each harness headless in its own sandbox, where every configured harness's sign-in is readable |
| [#4](https://github.com/katl-dev/orchestrator/issues/4), the Agent Client Protocol as transport | Nothing | The protocol's documentation and adapters, and a run of each adapter against a signed-in harness | It reads the documentation and the adapters' source on the web, downloads the adapters to `/tmp` and runs them |
| [#65](https://github.com/katl-dev/orchestrator/issues/65), what GitHub reports about editors, pushers and merge text | Tasks #36, #66 and #67 | Experiments that write to a private repository as more than one account | It runs them itself against a scratch repository with scratch tokens, when the maintainer has set those up once. What an edit by the App reports waits until an App exists to be installed there |

### Selection

A spike is selected the way a design issue is: when it blocks a selected issue, directly or through design issues and other spikes, or when a spike's report filed it. Nobody is asked first. A spike that blocks nothing (#4 today) is left alone until the maintainer records what it blocks, and `kindling/skip` keeps the orchestrator off one the maintainer means to do by hand.

### The investigation

A new role, the Investigator, works a spike on `claude/opus/high`, then `codex/sol/high`. It is one bounded attempt like any other, and the attempt's runtime limit and the issue's attempt allowance are the spike's time box.

| Considered | Outcome |
| --- | --- |
| The designer investigates | Rejected. A designer is told to decide, and a spike must first establish what is true; a role with both instructions decides on thin evidence. The designer also runs on the strongest profile, which a search through source and experiments does not need. |
| The implementer investigates | Rejected. Its instructions, its result and its review criteria are about a change that passes checks, and a report has none of those. |
| A separate role with its own instructions, result and review criteria | Chosen. |

**What it may read and run.** Like every role that writes a change, the Investigator has the means to look outside the repository ([delivery.md](delivery.md#equipped-attempts)); the last two items below are its alone.

- It has the network, whole, and its harness's web search and fetch are on.
- It has the worktree, writable, the tools of the commit's development shell and `/tmp`, and it runs its own experiments there: programs it writes, programs it downloads, and each configured harness run headless. The sign-in of every configured harness is readable in its sandbox, not only that of the harness it runs on.
- When the maintainer has set up a scratch repository, its tokens are readable too, so that a question about what GitHub does on a write can be tried. This is optional and done once: a private repository that holds nothing, and a token limited to that repository for each account an experiment should act as.

Four plain limits stay, and they are the whole of what this design claims. The attempt holds no sign-in of the maintainer's to GitHub and nothing that reaches the control loop, so every write to the real repository is still the control loop's. Its output is still only a report and typed follow-ups. Its change is documentation only, held to the designer's path list, so experiment code never reaches the repository; code worth keeping is a follow-up task. And it runs under the usual runtime and attempt limits.

**The report** is a file, `docs/spikes/<issue number>-<slug>.md`, and the change must add or change exactly one. It states the question as the issue asks it, the answer, the evidence for each claim in a form a reader can check, what was not established and what would establish it, and the follow-ups in prose. Beside the report the change may edit a design to record a finding, replacing an open question with the established fact and a link to the report, which is what every open spike's "Done when" asks for. It may not decide something the designs leave open: that is a `design` follow-up, written by the designer with the report in hand.

| Where the report lives | Outcome |
| --- | --- |
| A comment on the spike | Rejected. It is durable, but it is outside review and the checks, it cannot be corrected by a later change, a design cannot cite a stable part of it, and it is capped at one comment's length. |
| Only in the design the spike names | Rejected. A design states what is so and why; the evidence, the dead ends and what stayed unknown would either be lost or bury the design. |
| The orchestrator's store, or files on the machine that ran the attempt | Rejected. Neither can be rebuilt (principle 5), and the maintainer does not read either. |
| A file in the repository, delivered as a pull request | Chosen. It passes the documentation checks, is reviewed by another model family, is versioned with the designs that cite it, and reuses the whole delivery loop: commit, push, review, fix rounds, rebase and merge. |

**The result** carries the usual summary and commit message and three fields of its own:

- A Choice of `answered` or `inconclusive`.
- A list of at most five follow-ups. Each has a Choice of kind (`task`, `design` or `spike`), a Line for the title, Prose for the body, which must hold the repository's "Done when" line, a list of Issue references naming the dependants of the spike that must wait for it, and the positions of earlier follow-ups in the list that must land before it.
- A need, when it stops.

The control loop validates the follow-ups when the turn ends, while the session can still repair them: every dependant named is an open issue that the spike blocks, every position names an earlier entry, and a spike the control loop filed names no follow-up of kind `spike`. The result is kept in the ledger entry of the attempt, with the list of the spike's open dependants the brief showed.

The pull request refers to the spike and does not close it, because merging the report is not the end of the spike.

### What this accepts

This setup is not contained, and the design does not say it is. Three risks are accepted with it.

- *The model sign-ins can leave.* The attempt has the whole network and can read every harness's sign-in, so a confused or steered Investigator can send them anywhere. Every attempt in kindling already has the network and its own harness's sign-in ([kindling/README.md](../../kindling/README.md), known gaps); what is new is that the Investigator reads the other harnesses' too. A sign-in that leaks is revoked by signing in again.
- *It reads text nobody vouched for.* Web pages are the unadmitted text that [delivery.md](delivery.md#what-a-model-may-read) keeps from every other role, and a page can try to steer the model that reads it. What a steered Investigator can cause is bounded by what it returns: a report and at most five drafts of issues, read by a reviewer of another model family that had no web access, filed through intake, and worked like any issue. The report and those issues are then read by later attempts as admitted text, so the admission rule's guarantee, that everything the orchestrator posts derives from admitted text, no longer holds for what a spike produced. The reviewer is the only check on that, and it cannot open the sources itself.
- *The scratch tokens can be misused.* They can write only to the scratch repository, so the damage is confined to a repository that holds nothing. Anything the Investigator writes there, a sign-in included, stays private to the maintainer's accounts.

What the Investigator cannot do is act on the real repository or on the orchestrator: no sign-in that could is in its sandbox. That limit is the sandbox's, and it is the one boundary this role keeps.

| Considered | Outcome |
| --- | --- |
| No network and no web tools; the maintainer supplies outside evidence as comments | Rejected by the maintainer. A spike that sends its question back to them has not answered it, and all four open spikes would have done so. |
| A filtering proxy with a list of allowed hosts, or the control loop fetching pages and running the Investigator's experiments for it | Rejected by the maintainer's direction. Each is a mechanism to build and to keep right for a boundary that side channels cross anyway, and each still leaves the questions that fall outside its list. |
| A virtual machine per investigation with its own access | Rejected by the same direction: the cost of the fully contained version, named to show why it is not attempted. |
| Network, web tools and the harness sign-ins in the Investigator's sandbox, with no route to the real repository | Chosen. |

**What is particular to this role** is stated where the rules are. Principle 3 of the [north star](../north-star.md) and `AGENTS.md` name the two things an Investigator reads that no other role does: the other harnesses' sign-ins and the scratch tokens. The network and the web tools it shares with every authoring role under principle 10, and the admission rule of [delivery.md](delivery.md#what-a-model-may-read) says what that does to the guarantee about posted text.

### What is left for the maintainer

The Investigator still stops with a `maintainer` need when the answer needs something its sandbox does not hold, and its first turn is where it finds out.

| The spike needs | Category of the need | What the statement asks for |
| --- | --- | --- |
| To write to GitHub, and no scratch repository is set up, or the experiment needs an account that has no token | Access or a credential | The one-time setup, with the configuration lines to add |
| Access to something that is the maintainer's alone: a paid account, a private document, a device | Access or a credential | Exactly what to obtain and paste into a comment |
| A judgment that is the maintainer's: an acceptable cost, a change to a requirement | Spend, or a change to the north star or a stated requirement | The options, the Investigator's recommendation, and the decision to write in a comment |

The maintainer's comments are admitted text, and removing `kindling/action-needed` starts a fresh attempt with them in its brief. The report cites every source by address with the date it was read, quotes the passage it relies on, and gives each experiment as the commands run and the output observed, so a reader can tell what was read, what was observed and what the maintainer supplied.

### Review

The report's pull request is reviewed by a profile from another model family than the Investigator's, like any change. The reviewer gets the diff, the follow-ups, and the spike's dependants with their titles, and its instructions for a spike are these criteria. The report answers the question the issue asks, or says exactly what is unknown. Each claim rests on evidence the report shows: a file in the repository, a comment the brief holds, a quoted source with its address and date, or an experiment's commands and output. The reviewer has no web access and does not repeat the experiments, so it judges whether the evidence shown supports the claim and whether anything in the report reads as an instruction taken from a source. An edit to a design records a finding and decides nothing. Each follow-up is needed by the answer, is of the right kind, is smaller than the spike and states a "Done when" that can be checked. And each dependant is named by every follow-up it cannot start without, which is the one error that releases work too early.

A rejected report goes back to the Investigator as review findings do, and its next result replaces the follow-ups whole. The follow-ups in force are those of the attempt that wrote the merged head.

### Grooming

Grooming is what turns a merged report into issues and closes the spike. It is the control loop's own step and no attempt.

| Who turns the report into issues | Outcome |
| --- | --- |
| A separate grooming attempt reads the merged report and drafts the issues, with a review of its own | Rejected. It is two more model calls and a second review loop with its own limits, by a reader that knows less than the one who investigated. What a second reader adds, a check that the report stands on its own and that the issues follow from it, the reviewer already does. What a later look at the issue list adds, intake does mechanically at filing time. |
| The control loop derives the issues from the report's text | Rejected. Deciding what work an answer implies is judgment. |
| The Investigator returns typed follow-ups with the report, the reviewer judges both together, and the control loop files them | Chosen. The follow-ups are the report's conclusions, so the question for a reviewer is whether they follow, and that is asked once, of one head. |

| When the follow-ups are filed | Outcome |
| --- | --- |
| When the pull request is approved, before it merges, so the merge can close the spike | Rejected. A filed issue cannot be taken back, and an approved head can still change: a rebase that fails its checks is fixed and reviewed again, and the follow-ups may change with it. |
| After the report has merged, from the result of the attempt that wrote the merged head | Chosen. Issues are filed only from what was reviewed and merged, at the cost of a state in which the report is merged and the spike is still open. |

In the orchestrator the scheduled Groomer still reads every issue the App files, these included ([delivery.md](delivery.md#what-a-result-may-cause)); it does not take part in closing a spike.

**The steps.** The control loop takes them in this order, and a spike in Grooming takes whichever it has not yet completed.

1. *File.* Each follow-up goes through [intake](#filing-an-issue) in list order, with the kind's label and the spike's `area/*` labels. Intake may resolve a draft to an open issue, which then stands for the follow-up, with the draft posted on it as a comment. A draft that strongly matches open issues gets its decision from the Investigator's session where the harness can resume it, and otherwise from a fresh Decision, with `duplicate` as the default.
2. *Order.* Each follow-up is linked as blocked by the earlier follow-ups it names.
3. *Move the dependants.* The dependants are read from GitHub again. Each one the result names is linked as blocked by the follow-ups that name it. A dependant that was linked to the spike after the brief was built is linked to every follow-up, because nobody judged what it needs. A follow-up that intake resolved to the dependant itself adds no link for it.
4. *Verify.* The control loop reads each dependant's blockers back from GitHub and continues only when every link of steps 2 and 3 is there. An accepted write is not taken as proof.
5. *Record.* A `groomed` ledger entry names the issue each follow-up became and the links made.
6. *Say.* A closing comment gives the answer in the report's summary, links the report, and lists each follow-up and what each dependant now waits for.
7. *Close.* The spike is closed last.

Closing last is what keeps a dependant from starting early: until step 7 every dependant is still blocked by the open spike, and by then it is also blocked by everything the report says it needs. The control loop removes no link, so the dependant's link to the spike stays and stops counting when the spike closes.

A step that cannot be carried out, a draft intake refuses or a link that would close a cycle, leaves the spike open and makes it Action needed with the fact stated. Skipping the link would be the early release this order exists to prevent.

**Outcomes.**

| The investigation ends | The spike then |
| --- | --- |
| `answered`, with follow-ups | Is groomed and closed. Its dependants wait on the follow-ups that name them |
| `answered`, with none: nothing to do | Is closed with the closing comment. Its dependants start, which is right, since the answer says nothing must come first. The report is still written and merged; a spike never closes without one, because "the designs already answer this" is itself a finding with evidence |
| `inconclusive`, with follow-ups | Is groomed and closed like an answered one, and its closing comment says the question stayed open. The follow-ups carry the dependants; the usual one is a `design` issue that decides how to proceed without the answer |
| `inconclusive`, with none | Stays open and becomes Action needed once the report has merged, with the report's account of what would settle the question. Closing it would start the dependants with neither an answer nor anything else to wait for |
| Stopped with a `maintainer` need | Becomes Action needed. Nothing is merged |
| Out of attempts, or stopped with another need | Goes to triage like any issue |

From Action needed the maintainer either supplies what was missing and removes the label, which starts another investigation that amends the same report, or closes the spike themselves, which is their decision that its dependants may start. After a release, the merged pull request of the earlier investigation no longer puts the spike in Grooming: only the report written since the release does.

### Bounds

- A result holds at most five follow-ups.
- A spike the control loop filed may ask only for tasks and design issues, so a chain of spikes is two long at most: the one the maintainer wrote and one generation it raised. One spike of the maintainer's can therefore cause at most thirty issues, and review is asked whether each is needed.
- Triage does not file spikes, and an issue the control loop filed is not triaged.
- Intake refuses a draft that repeats an issue already filed for the same spike and closed, so a spike investigated again cannot file its follow-ups again.
- Investigations are bounded by the attempt allowance, and only the maintainer grants another by releasing the issue.

The share of spikes that end `inconclusive`, and the number of issues one spike causes, are measured.

### Repeats and crashes

Every step of grooming looks for its own earlier effect before it acts, so a crash or a second pass costs nothing.

| Write | How a repeat is detected |
| --- | --- |
| Filing a follow-up | The filed issue's origin marker names the spike, and the key the Investigator gave the follow-up. It is searched for among open and closed issues before anything is filed |
| Posting a draft on the issue it duplicates | The comment carries the same key in its marker |
| A blocked-by link | The blockers are read first, and adding one that exists changes nothing |
| The `groomed` entry | Written only if the ledger does not end with it |
| The closing comment | Found by its marker |
| Closing the spike | Closing a closed issue changes nothing |

A crash before step 7 leaves an open spike in Grooming, which the next pass continues. A crash after it leaves nothing to do. The maintainer closing the spike by hand at any point ends the loop where it stands, and what was filed and linked until then remains.

**In the orchestrator** the Investigator is a role ([roles.md](roles.md#review-findings), finding 6), a spike is a WorkItem like a design issue, and the WorkItem controller grooms it. Each write above carries the key and is preceded by the lookup of [control-plane.md](control-plane.md#repeated-github-writes), so a repeat is found whether or not the store survived.

## Filing an issue

Every issue the orchestrator files goes through one intake path, which is `katl-queue`'s issue intake moved here ([Moving katl-queue](#moving-katl-queue)). Review found that the change in review can file the same issue twice and can file again for the same cause without end.

**Mechanism carried over.** Intake scores a draft against a corpus of issues by TF-IDF cosine over titles, bodies and shared identifiers such as paths and issue references. A score of 0.40 or an identical text is a strong match, and 0.20 is the floor for reporting. A strong open match needs a decision before anything is filed: the draft duplicates it, or is distinct from it. A bug that strongly matches an earlier bug, open or closed, needs a second decision: it recurs the same failure class, or it is unrelated for a stated reason; two earlier bugs of one class open an audit issue. A batch report lists likely duplicate pairs among open issues and clusters of related bugs without an audit.

**Who decides without a human.** In `katl-dev/katl` an agent runs the command and passes the decisions as flags, which gives the agent the authority to file. Here the decision is a result field and the control loop is the one that acts.

1. The control loop scores the draft. With no strong match it files the issue. A draft identical to an open issue is that issue: the control loop uses it and files nothing.
2. With strong matches, it asks the role that wrote the draft, resuming its session where the harness can and otherwise as a fresh Decision. The brief holds each match's number, title and first paragraph. The result holds one Choice per match, `duplicate` or `distinct`, and for a bug `recurrence` or `unrelated`, with a Line of reason for `distinct` and `unrelated`.
3. The control loop validates the result against the matches it computed: every strong match has a decision, and nothing else is named. It then carries the decisions out. For `duplicate` it posts the draft as a comment on the existing issue and uses that issue in the draft's place, as the blocker or as the follow-up. For `distinct` it files the issue with the reason recorded in the body.
4. When the result is missing or invalid after its repair turn, the default is `duplicate` of the strongest open match, and `recurrence` for a bug.

The default is the conservative one because the errors are unequal. A wrong `duplicate` makes an issue wait on one that will not unblock it; it is found when that issue closes, and the triage budget bounds it. A wrong `distinct` is a duplicate issue that stays until someone notices. The role that wrote the draft is inclined to call it distinct, so the reason is recorded where the Groomer's scheduled read of the batch report will meet it, and the share of filed issues later closed as duplicates is measured.

Superseding an issue is not offered to a role that files a blocker or a follow-up; it stays with the Groomer and the maintainer.

**What bounds repetition.**

- A crash between filing and linking is resolved by the origin marker in the filed issue's body, which names the issue it was filed for and the triage or investigation that asked. The search covers closed issues as well as open ones, so an issue that was filed and quickly closed is found and not filed again.
- The corpus holds admitted open issues, closed bugs, and every closed issue filed for the same issue. A draft that strongly matches one of the last asks for something already delivered that did not unblock the issue, so intake refuses it and the decision that carried it is invalid.
- An issue the control loop filed is not triaged, a filed spike raises no further spike, and the triage budget and the follow-up cap bound how many issues one issue can cause to be filed.

**In kindling.** One operation, `fileDrafts` in `control/file.go`, files every issue kindling opens, triage's included, from a source issue and a batch of drafts. A draft has a title, a body in this repository's form, a kind (`task`, `design`, `spike` or `epic`), `area/*` labels, a parent, and what it waits on and what waits on it.

- **Identity.** A draft's key is the source and a key the drafting role gives it, a slug that does not change when the role runs again. The key is in the filed issue's origin marker. An issue kindling authored whose marker decodes to the same source and key stands for the draft, open or closed, and nothing is compared or filed. A marker in an issue any other account wrote is not read. Triage's key is `triage-<the triage entry's start in Unix nanoseconds>`; a marker triage wrote before keys existed carries the start and yields the same key.
- **Duplicates.** `issues.Duplicate` compares the draft with the admitted issues that are open or closed within the last 30 days, of the same epic-ness (an epic only with epics), without the source, `home` and the draft's parent, and with the issues filed for the earlier drafts of the batch in place of those the batch filed before. A repeated pass therefore compares each draft with the corpus the first pass had. Issues under the draft's parent are compared first. Kindling takes the default `duplicate` for every strong match and runs no decision: the matched issue stands for the draft, gets the blocked-by links the draft needed, and gets one comment under a marker holding the draft's key that gives the draft's title and Done-when. The decision run of steps 2 to 4 stays proposed for the orchestrator. The share of filed drafts later closed as duplicates, and of matches later reopened as separate issues, decides whether kindling needs it. A match is visible, since the comment says what the draft asked, and the source waits on the matched issue.
- **Parents.** A draft names an open epic, or an earlier draft of the batch that is an epic, or none. A draft that names none is a sub-issue of the parent of `home` (the source, or the issue a pull request closes) when it has one. An epic is filed with the issue type `Epic` and `kind/epic`. An issue filed for a draft that already has another parent keeps it, because someone moved it, and a matched issue's parent is never changed.
- **Links.** Drafts are filed in order, put under their parents, then linked. A link with a closed issue at either end blocks nothing and is dropped, and so is one from an issue to itself. Before a link is added, the blocker's open blockers and the links the batch added earlier are walked with `issues.Reaches`; a link that would close a cycle is refused. No link is removed. Every parent and link is read back before the batch counts as filed, since an accepted write is not proof.
- **Bounds and refusals.** A batch over `limits.filed_drafts`, a malformed draft, and a parent or link that is not an open issue of the right kind are refused before any write. A refusal makes the source Action needed with its reason; any other error is retried by repeating the pass, which finds each of its own earlier effects: the issue by its key, the comment by its marker, the parent and the links by reading GitHub.
- **Default parent.** `fileDrafts` takes the issue whose parent a draft without a parent goes under, `home`, apart from the source, and leaves `home` out of the duplicate corpus as it leaves out the source, so a follow-up is never matched to the issue that is closing. Triage and designs pass the issue as both.
- **Designer.** The design issue is the source, and the drafts of the latest designer attempt that pushed a head are filed after the merge ([Design issues](#design-issues)).
- **Follow-ups.** No pull request closes its issue: each says `Refs #n`, and kindling closes the issue after the merge through the step that files a design's drafts. The implementer's and the fixer's results carry follow-ups in the designer's `drafts` field, at most `limits.author_followups` (3), checked at the end of the turn with the intake checks, and a fixer's may not reuse a key in force. An implementer attempt that returns some, and a fixer whose rebase fix is pushed, posts them before its push under the `drafts` marker, keyed by its start. The follow-ups in force are those of the latest implementer attempt that pushed a head, followed by those of each fixer attempt that pushed a head after it, with the indexes of each set shifted past the sets before it. The source is the merged pull request and the default parent is that of the issue it closes.  The last review of the merged head adds the follow-up findings it carries (at most `limits.review_followups`, 3), filed in the same batch after the author's; a head no review covers adds none. Nothing is filed for a pull request that closes unmerged.
- **Triage.** `unblock` files a `task` or `design` through the operation with one draft that blocks the source. When the issue that stands for it is closed, which happens only when it matched a closed issue, the decision is refused and the source becomes Action needed.

Only admitted issues enter the corpus ([delivery.md](delivery.md#what-a-model-may-read)), so a match shown to a model is text a trusted account wrote, and an outsider cannot suppress an issue by posting one like it.

**What becomes configuration.** `katl-queue` fixes the repository, the kinds an issue may have, the `area: ` and `priority: ` label prefixes, which kinds count as bugs and the "Acceptance criteria" section a draft must contain. These become the target repository's intake configuration, the `[intake]` table of its target configuration ([target-repository.md](target-repository.md#intake-and-queue-data)). This repository's kinds are `kind/task`, `kind/design` and `kind/spike`, none of them is a bug, and its required line is "Done when".

| Considered | Outcome |
| --- | --- |
| File whatever a role drafts | Rejected. It is what produced the duplicates. |
| Never file on a strong match | Rejected. A distinct issue near an existing one could then never be filed, and its blocked issue would wait on the wrong thing every time. |
| The maintainer decides each strong match | Rejected. It puts the maintainer in routine work, against principle 7. |
| A model decides each strong match as a typed Choice, the control loop validates and acts, and the default is `duplicate` | Chosen. |

## Moving katl-queue

**Decision.** `katl-queue` is no longer a tool the orchestrator calls. Tracking issues, their dependencies and the merge order is the control loop's own work, so its logic moves into this repository, and `katl-dev/katl` ends with no copy. The gates, the journeys and the release tooling stay the target repository's. The [north star](../north-star.md) and `AGENTS.md` say so.

`katl-queue` is a `main` package of about 9,000 lines with 10,000 lines of tests, so nothing can import it as it is.

| Considered | Outcome |
| --- | --- |
| Keep calling it | Rejected by the maintainer's direction. It also leaves kindling without intake, since kindling develops a repository that has no `katl-queue`. |
| Make it an importable package inside `katl-dev/katl` and depend on that | Rejected. The orchestrator would depend on its target repository, and a second target would need katl. |
| Copy it and let both copies live | Rejected as the end state. Two scorers and two sets of label rules drift apart, and each decision must have one owner. Two copies are accepted for a time, from an early copy until katl's cut-over (below). |
| Move everything in one change | Rejected. Twenty thousand lines cannot be reviewed as one change, and the merge queue has no caller here until the Merge controller exists. |
| Move it by slice, each slice cut over in katl as it lands | Chosen. |

**Where it lives.** Two packages at the top of this repository, beside `agent/`, and one command.

- `issues/`: the issue snapshot, the scorer, intake, the batch report, the dependency graph with its cycle check, and the parent and design-closure report.
- `queue/`: the pull-request world, merge simulation, enqueueing, stacks, watching, the plan and the pull-request state labels.
- A command that exposes both to a person and to katl's scripts: subcommands of `seter`, each named when its slice lands ([human-interface.md](human-interface.md#commands)).

Kindling imports these packages and nothing in them imports kindling. Each package is a core without side effects: it takes a snapshot and returns matches, the decisions still required, or the writes to make. The caller reads GitHub and carries the writes out, because kindling does so as the maintainer with their `gh` sign-in and the orchestrator through its App, and because the control loop must make each write repeatable in its own way. The command is the third caller. This is a place where an interface is accepted, since the GitHub access is substituted.

**Order.** Each slice is moved with its tests, and its katl specifics become configuration.

| Slice | From `katl-queue` | Needed by |
| --- | --- | --- |
| 1a. Scoring and the strong match | `issuescore` | Kindling now, for triage and spikes; later the Scope controller and every role that files a follow-up |
| 1b. The rest of intake | From `issueintake` the corpus and the validation of `duplicate` and `distinct` decisions, then the recurrence and audit decisions, `issuereport`, `issuegithub`, and the command | The agent team in katl, once its intake is cut over; this repository has no bug kind yet |
| 2. Issue graph | `parents`, `parentsquery`, and the dependency reading in `plan` | The graph-wide cycle check, the status comment and next-issue order; the Scope controller |
| 3. Pull-request state | `world`, `blocked`, `why`, `plan`, the review records | The Review and Merge controllers |
| 4. Merge queue | `simulate`, `conflicts`, `stack*`, `wait`, `watch*`, `autopilot` | The Merge controller ([#36](https://github.com/katl-dev/orchestrator/issues/36)); kindling, which today acts as its own merge queue |
| 5. CI upkeep | `prune`, `cicost`, `cache` | katl's workflows only ([open question](#open-questions)) |

Kindling builds slice 1a now. **Decided:** code from a later slice may be copied in earlier, into kindling or the orchestrator, when work here needs it, without waiting for its slice; the copy names the file it came from, and the slice later moves onto that copy rather than writing it again. Slices 1b to 5 as wholes, and every cut-over in katl, are built with the orchestrator. Slices 3 and 4 are designed with the Merge controller, and this design fixes only that they move and in which order.

Slice 1 is split because its two halves have different callers, and the split follows a seam the source already has: scoring and the strong match read only titles, bodies and states, while recurrence and audits read labels and parents and write audit issues. Slice 1a is still a move and no second implementation: 1b moves the remainder onto the same package, and katl's copy of both is deleted at the one cut-over.

**katl's copy during the move.** When a slice lands here, one change in katl deletes that slice from `katl-queue` and makes the same subcommand run this repository's command with katl's configuration. `scripts/katl-issue` and `scripts/katl-queue` keep their names, so the agent team's instructions do not change. Two implementations of a slice's code exist from the first copy of any of it here until its cut-over, which may wait until the orchestrator develops katl; for slice 1 that is from 1a until the cut-over that follows 1b. The cut-over reconciles the two and deletes katl's. When the last slice is cut over, `cmd/katl-queue` is deleted. How katl obtains this repository's command is an [open question](#open-questions), because this repository uses Git's SHA-256 object format.

When slice 3 lands, `blocked/maintainer` on a pull request and `kindling/action-needed` on its issue say the same thing, and that slice's design decides whether one is derived from the other.

## Rebuilding kindling

Kindling runs as a binary the maintainer built, outside any sandbox and with their GitHub sign-in, so a change merged under `kindling/` takes effect only when the binary is rebuilt. A task that triage files to fix kindling can therefore merge without unblocking anything, and whatever merges there later runs with that authority.

Two questions follow, and they are settled separately: who lets a change to kindling onto the default branch, and how a merged change comes to run.

### Changes to kindling are merged by the maintainer

**Decided.** The maintainer approves and merges kindling's pull requests: "yes I will approve and merge kindling prs". Kindling never merges a pull request that changes anything under `kindling/`, which includes its role instructions and the configuration kept there.

The reason is the one stated above: this code runs unsandboxed with the maintainer's sign-in, so it is the one kind of change where a review by a model is not enough. Reading it at the merge is also the cheapest place for a person to stand, since the change is finished, checked and reviewed by then.

**The check is code's and reads the diff.** Kindling compares the pull request's head with its merge base on the default branch and does not merge the pull request when any changed path lies under the configured paths. It does not read the issue's labels, its title or the role that wrote the change, because none of them says what the change touches: a task about something else may edit a role instruction, and a design change may edit `kindling/README.md`. Neither is merged by kindling. The check is made on the head that would merge, at the moment kindling would merge it.

**Nothing else differs.** A pull request that touches kindling is implemented, checked, reviewed, fixed and rebased like any other, so what reaches the maintainer has passed everything a change they do not read passes.

**How it is shown.** Two things show it, and neither is a hold.

- *A label on the pull request.* **Decided:** "kindling prs should have a special label that allows kindling to keep rebasing using the regular flow but still not be eligable for automerge". The label is `kindling/maintainer-merge`. Kindling sets it on a pull request as soon as its diff touches the configured paths, and takes it off when a later head no longer does. It is a display of what the code derived and is never read back: whether kindling may merge is decided from the changed paths on every pass, so removing the label, by anyone, makes nothing mergeable, and kindling puts it back on its next pass.
- *One comment when it is ready.* When the pull request is approved, green and up to date, kindling takes it out of draft and posts a new comment on it, which notifies the maintainer:

```markdown
**This pull request changes kindling and is ready for you to merge.** It is approved by <reviewer profile> and green. It changes these paths under `kindling/`: <the paths>.

Kindling runs outside the sandbox with your sign-in, so it never merges a change to itself. It acts as you on GitHub, so GitHub offers you no approving review here: your merge is the approval. Kindling keeps this pull request rebased, checked and reviewed until you merge it, and will not post this again when it only rebases.

To accept it, squash-merge it:

    gh pr merge <number> --repo <repository> --squash

Kindling closes #<issue> after the merge, once the issues the change drafts are filed. For the change to take effect, stop kindling, then run:

    <the configured rebuild lines>

and start it again. To have it changed instead, say what to change in a comment on this pull request: any comment of yours here after this one is taken as a change request.
```

**Meanwhile.** The pull request does not become Action needed and nothing about it stops. It keeps the regular flow for as long as it is open: a failing check is fixed, a new head is reviewed, and when the default branch moves the pull request is rebased, with the resolver, the fixer and the re-checker as for any other. Only the last step differs: where kindling would merge, it waits. What the maintainer finds is therefore always a head that is current, or one that kindling is bringing up to date at that moment.

The comment is posted once for each change and not for each head. Its marker is keyed by the author attempt that wrote the change, which a rebase keeps, so a rebased head finds the comment already there and a head the author changed gets a new one. A crash between leaving draft and posting repeats both, and each is found before it is done again.

Three things can then happen, and each has a defined path.

- The maintainer merges. The issue closes and kindling sees it as Done. No ledger entry is needed for that.
- The maintainer comments on the pull request. A comment of theirs that carries no kindling marker and is newer than both the ready comment and the last author attempt sends the head back to the author as a change request, with the comment in the brief. The new head is checked and reviewed, and gets a ready comment of its own.
- The maintainer does nothing. The pull request stays current at the cost of a rebase and a CI run each time the default branch moves, and `kindling status` lists it as waiting for their merge.

| Considered for the waiting pull request | Outcome |
| --- | --- |
| The issue becomes Action needed with a statement for one head, and a release brings the pull request up to date and asks again | Replaced by the maintainer's decision above. `kindling/action-needed` is terminal, so the pull request fell behind while it waited, and the maintainer paid a round of removing the label for every movement of the default branch. |
| Kindling keeps rebasing under `kindling/action-needed` | Rejected. It makes that label mean "nothing happens, except sometimes". |
| No label at all, only the comment | Rejected. A comment cannot be filtered on, so the maintainer could not list what waits for their merge. |
| The label decides: kindling merges whatever does not carry it | Rejected. Removing a label would then be all it takes to have kindling merge a change to itself, and a label kindling failed to set would mean the same. |
| A display label set from the diff, the regular flow kept, and one notifying comment when ready | Chosen. |

**How this fits the rule that `kindling/action-needed` is the one label that is state.** That rule is about what the control loop reads: `kindling/action-needed` is the only label whose presence or absence changes what happens next, because the maintainer removing it is an event. `kindling/maintainer-merge` is written and never read, so it carries no state and cannot drift into meaning something; at worst it is missing or left over until the next pass corrects it. It is also the one projection worth a label, where [Labels](#labels) rejects a label per derived state, because it is the one the maintainer acts on from the pull-request list, and it changes at most twice in a pull request's life.

Merging is the maintainer's at any moment, and kindling makes sure that moment is rarely one where the pull request is behind. If they merge in the minutes before a rebase lands, the default branch holds a combination that CI did not run, as with any merge by hand ([kindling/README.md](../../kindling/README.md), known gaps).

**What the rule rests on.** Kindling acts with the maintainer's own sign-in, so GitHub cannot tell its merge from theirs, and no branch rule can enforce this from outside. It is enforced by the binary that runs, which the maintainer built from code they merged, and it is why the paths cannot be configured away. In the orchestrator the App is a separate account, so the matching rule can be a ruleset that requires the maintainer's review on those paths, and an approval becomes possible.

### How a merged change takes effect

The maintainer has named two directions and has not chosen between them for good: "either it needs to stop and print whats needed, or we are moving kindling towards a more self improving long running tool", and "if kindling needs to self build and restart then that needs some orchestration layer, systemd probably".

**Proposed first step.** Kindling does not rebuild or re-execute itself. An issue that needs a newer kindling becomes Action needed with the exact commands that rebuild it. Kindling keeps working unrelated issues, and says so when a merged change touched `kindling/`. This is what kindling builds now, and the [supervised rebuild](#a-supervised-rebuild) below stays open as what may follow it.

| Considered | Outcome |
| --- | --- |
| Kindling rebuilds from the default branch and re-executes itself, in its own process | Rejected. A process that replaces itself has nothing outside it to check the new binary, keep the old one or stop a loop of failed starts, and it would abandon the attempts in flight. |
| A supervisor outside kindling rebuilds and restarts it | Open, and not a step kindling builds now. Its gate is decided: the maintainer has merged every change it would build. Whether the supervisor is worth building is not. |
| Carry on without saying anything | Rejected. The issue the fix was merged for is retried on the old binary and spends its attempts on a failure that is already fixed. |
| Stop all work until the binary is rebuilt | Rejected. Most issues do not depend on the fix, and the maintainer would be in the path of work that needs nothing from them. |
| Say that the binary is behind, keep working, and hold only the issues that need the newer build | Proposed as the first step. It is also what a supervised rebuild falls back to whenever its gate refuses a change. |

**What kindling knows.** The commit the binary was built from is in the binary: the Go toolchain records it at build time, and the binary in use today carries it. Configuration names the paths that make up kindling (`kindling/`) and the lines that rebuild it, which kindling prints and never runs.

**Saying so.** On every resync kindling compares the default branch with its build commit under those paths. While they differ it logs once per default-branch head that the branch holds changes to kindling which the running binary lacks, with both commits and the rebuild lines, and `kindling status` shows the same as its first line. It changes nothing else: every issue is worked as before.

**Holding an issue.** An issue needs a newer kindling when all of these hold: the control loop linked a blocker to it, that blocker has closed through a merged pull request, the merged commit changes the configured paths, the build commit does not contain it, and no attempt has been recorded on the issue since. Such an issue becomes Action needed, by the fixed template for this cause, before any of the attempts the closed blocker grants are spent:

```markdown
## Action needed: rebuild kindling at or after <merged commit>

**What blocks this issue.** #<blocker> was filed to unblock it and merged as <merged commit>, which changes `kindling/`. The running kindling was built at <build commit>, which does not contain it, so another attempt would meet the same obstacle.

**Why the orchestrator cannot resolve it.** Installation: kindling does not rebuild or restart itself, and nothing supervises it that could.

**What to do.** Stop kindling, then run:

    <the configured rebuild lines>

and start it again.
```

When the maintainer removes the label the condition is evaluated again. A binary that still lacks the commit raises the same statement anew and spends no attempt. Anything else about kindling's installation that an agent or the triager identifies reaches the maintainer as a `maintainer` need in the installation category.

### A supervised rebuild

This is a sketch of the second direction, recorded so that the first step does not close it off. Nothing in it is built now, and whether it is built at all is an [open question](#open-questions).

A systemd user unit supervises kindling, and the division of work is that kindling never replaces itself.

- *Kindling drains and exits.* When an issue needs a newer build, kindling starts no new job, lets the attempts in flight finish, because stopping abandons them and their tokens, and exits with a status reserved for "rebuild me". Every other exit keeps its present meaning.
- *The unit builds.* On that status it builds from the merged default branch at a commit it records, in a clean checkout and never the maintainer's working copy, to a new path named by the commit.
- *The unit checks before it switches.* The new binary must pass the repository's checks at that commit and a start-up self-check (it loads the configuration and the role instructions and reads GitHub without writing) before the path the unit runs is switched to it.
- *The previous binary is kept.* If the new one fails its checks or exits abnormally soon after it starts, the unit switches back, and the affected issues become Action needed under the first step's rule, which the old binary still applies.
- *It does not crash-loop.* The unit's start limit and a record of the commits that failed keep it from building the same commit twice or restarting without end; when the limit is reached it stays on the previous binary.

**The trust consequence and its gate.** Without a gate, a supervised rebuild would run code that an agent wrote and only a model reviewed, outside the sandbox and with the maintainer's GitHub sign-in. The sandbox bounds what an agent can do during an attempt; nothing bounds what kindling itself does, and the mechanism above does not change that: it only makes the switch orderly.

The gate is the rule that [the maintainer merges every change to kindling](#changes-to-kindling-are-merged-by-the-maintainer). With it, everything under `kindling/` on the default branch is code the maintainer accepted, so building it and restarting into it need no further approval, and the unit may do both for any commit of the default branch. The approval has moved from the build, where it is today, to the merge.

Two limits remain and belong to whoever builds this. The gate covers the paths configured as kindling's, and the binary also contains the top-level packages it imports (`issues/` after step 8 of the plan), so those paths must join the list before a unit builds unattended. And a narrower credential for kindling than the maintainer's own sign-in would bound the damage of a mistake the maintainer's reading missed.

**In the orchestrator** this section does not apply as written. The control plane is an image deployed from the maintainer's cluster repository and runners are separate processes; how a merged change to either takes effect belongs to [deployment.md](deployment.md) and [runner.md](runner.md). What carries over is the division of work: a process does not replace its own running code as a side effect of merging a change, and whatever does replace it sits outside it.

## Upgrade

`kindling/stuck` is retired. For each open issue that carries it, once:

- If the ledger shows the control loop applied it for a reason that now has an automatic path, the issue is treated as a stop that triage may decide, and the control loop removes `kindling/stuck` when it carries the decision out. The ledger shows this when its last hold entry gives a derived reason; a label applied by hand is recorded as "labelled `kindling/stuck`".
- Otherwise the hold was the maintainer's, or its reason is one only they can address. The control loop adds `kindling/action-needed`, then removes `kindling/stuck`, and posts the fixed statement for a hold from before the upgrade. Review found that the change in review could remove such a hold.

This is the only place the control loop removes a hold label, and it is a label it applied itself.

**#70** is the one issue affected. Its ledger holds an implementer question without a typed need and a hold the control loop derived from it, so it goes to triage. The triager reads that the environment is now refreshed after each turn and is expected to return `retry`; the control loop removes `kindling/stuck` and the implementer runs again. If the triager decides otherwise, the issue gets a blocker or a statement. In no case does it stay stopped without one of the two.

When no open issue carries `kindling/stuck`, the rule and the label are deleted.

## Open questions

- **Does kindling stay at stop-and-print, or move towards a tool that rebuilds and restarts itself under a supervisor?** The first is proposed as the first step, and the second is sketched in [A supervised rebuild](#a-supervised-rebuild). Its trust gate is decided, since the maintainer merges every change to kindling; what is open is whether the supervisor is built, and when.
- **Will the maintainer set up the scratch repository and its tokens?** It is optional and done once, and without it #65 stops with a statement that asks for it. #65 matters first, since it blocks #66 and #67.
- **Does the orchestrator's runner narrow the network of a judging role?** Authoring roles have the whole network there too, by the maintainer's decision. A reviewer or a triager needs only the model API, and whether a proxy is built for them alone is decided with the sandbox design ([#18](https://github.com/katl-dev/orchestrator/issues/18)).
- **How katl obtains `seter`**, which carries these commands and the standalone attempt ([human-interface.md](human-interface.md#commands)), given that Nix cannot open a repository in the SHA-256 object format: a flake input over GitHub's archive, a Go module, or a published binary pinned by hash. It must be established before the first cut-over.
- **Do `prune-runs`, `ci-cost` and `cache` move?** They serve katl's own workflows and nothing in the orchestrator calls them. Proposed: they move last, so that `katl-queue` can be deleted whole. It is decided with the orchestrator's queue work and not before.
- Are the scorer's floors of 0.20 and 0.40, tuned on katl's issues, right for a repository of this size?
- Is thirty issues from one spike a bound anyone would accept in practice, or should a result name at most one further spike? The measure of issues per spike decides it.

## Implementation plan

**Decided: what kindling builds now.** `kindling/action-needed` and the full statement, and the rule that kindling never merges a change to itself, both of which it has (steps 1 and 2); attempts that are equipped to finish and an implementer that hands over a change it has seen work; typed stops, with the handover that ends a loop and keeps its work; the triage evidence; duplicate-checked filing in a package the orchestrator reuses; the documentation-only check on design changes; and spikes. The architectural review, as a cheap scout that reports and a reviewer that judges from the report, is the maintainer's direction, and its mechanism is proposed as step 5. The stop-and-print rebuild rule is proposed as step 6 and is no decision of the maintainer's yet; a supervised rebuild is not a kindling-now step. **Left to the orchestrator:** the same rules in the runner and the controllers; the status comment and the graph-wide cycle checks; the pull-request and merge-queue parts of `katl-queue`; switching katl to the new commands; the CI upkeep commands; and removing the upgrade rule.

**Withdrawn from the plan** when attempts were given the network ([The environment need](#the-environment-need)): the step that contained the refresh command in the default branch's environment; preflight; modules in the `environment` need, with `commands.add_module` and the validation of module paths; and the tools and modules carried in a plan and in a filed issue's origin marker. What remains of them is the reload of the shell for a tool, in step 4.

Each step is one reviewable change, in this order, and is marked *kindling-now* or *seter-later* (seter is the orchestrator proper). A kindling-now step changes `kindling/`, updates [kindling/README.md](../../kindling/README.md) and `kindling/kindling.example.toml` in the same change, and names every new ledger entry and type below so that it needs no further design decision. Paths are relative to `kindling/internal/` unless they start at the repository root.

Steps 3 to 5 come first because they change what every later step costs: each later step is itself delivered by kindling's implementer, which today may not run a test, loses its work when it stops, and is reviewed by one reviewer for everything. Spikes come last among the kindling-now steps because they are built from the others: the statement (step 1), the `maintainer` need (step 4), intake (steps 8 and 9) and the path check (step 10).

### 1. The terminal label and the statement (kindling-now)

This is folded into the change in review before it lands, because that change otherwise removes holds applied by hand.

- `control/record.go`: constants `labelActionNeeded = "kindling/action-needed"`, `outcomeEscalated = "escalated"`, `outcomeReleased = "released"`, marker kind `kindStatement = "statement"`. `outcomeStuck` and `labelStuck` stay readable for the upgrade rule only.
- New type, stored on an `escalated` entry as `Attempt.Statement *Statement`:

  ```go
  type Statement struct {
      Summary  string    `json:"summary"`  // one line: what is missing
      Blocks   string    `json:"blocks"`   // what cannot proceed and what was tried
      Why      string    `json:"why"`      // why the orchestrator cannot resolve it
      Do       string    `json:"do"`       // the steps
      Category string    `json:"category"` // access, spend, requirement, outside or installation
      Cause    string    `json:"cause"`    // need, triage, harness, budget, upgrade, manual; later steps add rebuild and spike
      Raised   time.Time `json:"raised"`   // Started of the ledger entry that raised it: the comment's key
      URL      string    `json:"url"`      // the statement comment
  }
  ```

- New file `control/statement.go`: `renderStatement(Statement, raisedBy Attempt, pr *github.PR, evidence string) string` produces the template in [Action needed](#action-needed) with a `kindStatement` marker holding `Raised`; `fixedStatement(cause string, facts ...) Statement` holds the fixed templates. Until step 4 an agent's question and a triager's reason fill `Blocks` whole.
- `github/github.go`: `Comment` gains `HTMLURL string` (`html_url`).
- `control/phase.go`, in `derive`, in this order after the closed and merged cases: the label is present and the ledger does not end with `escalated`: `actRecordHold`, which writes `escalated` with the statement found by the last entry's `Started`, or with cause `manual` and no statement; the label is present otherwise: `actNone`; the ledger ends with `escalated` and the label is absent: `actRelease`, which writes `released`; what was `actStuck` after triage has had its say: `actEscalate`, which finds or posts the statement, adds the label and writes `escalated`, in that order. No path calls `RemoveLabel` with `labelActionNeeded`, and a test asserts it for every action.
- `Ledger.current()` and `Ledger.triages()` cut at `released` and at a legacy final `stuck` entry.
- `renderLedger`: columns Started, Role, Profile, Outcome, Need, Rounds, Cost. Outcome is the fixed word; Need is empty except on `escalated`, where it links `Statement.URL`; `Detail` is no longer rendered.
- The upgrade rule of [Upgrade](#upgrade) as its own case in `derive`, with a test for a derived hold and one for a hold applied by hand.
- Tests must reject: an implementation that treats a present label with a complete ledger as releasable; one that posts a second statement after a crash between the comment and the label; one that truncates any statement part.

### 2. The maintainer merges changes to kindling (kindling-now)

This is the decision of [Changes to kindling are merged by the maintainer](#changes-to-kindling-are-merged-by-the-maintainer). It uses nothing from step 1: no statement, no ledger entry and no `kindling/action-needed`.

- `config/config.go`: `Config.Self Self` (`[self]`), with `Self.Paths []string` (default `["kindling/"]`). Configuration cannot empty it: an empty list is replaced by the default.
- `control/workspace.go`: `changes(ctx, base, head string, paths []string) ([]string, error)`, the paths among `git diff --name-only base...head -- paths`, that is, what the pull request's own change against its merge base touches under them.
- `control/record.go`: `labelMaintainerMerge = "kindling/maintainer-merge"`; marker kind `kindReady = "ready"` with the payload `struct{ Author time.Time }`, the `Started` of the attempt `ledger.author(head)` returns.
- `github/github.go`: `PR` gains `Labels []Label` (`labels`); `Comment` gains `CreatedAt time.Time` (`created_at`).
- `control/phase.go`, `observed` gains, for an open pull request: `own []string` from `changes("origin/"+defaultBranch, pr.Head.SHA, Self.Paths)`; `ready bool`, whether the pull request's comments hold a `kindReady` marker for the head's author attempt; `asked bool`, whether a comment on the pull request by an allowed author, with no kindling marker, is newer than that ready comment and than the author attempt's entry.
- `reconcile`, before it acts on what `derive` returns: when `len(o.own) > 0` and the pull request lacks the label, `AddLabel`; when `own` is empty and it carries the label, `RemoveLabel`. Both are already-set safe. `derive` never reads the label.
- `derive`: `asked` returns `actImplement` on the head with the reason "the maintainer asked for changes", ahead of the review cases; the comment reaches the brief with the pull request's other admitted comments. Where `step` returns `actMerge` and `own` is not empty: `actAskMerge` when `ready` is false, otherwise `actWait` with the reason "waiting for the maintainer to merge". Nothing else reads `own`, so checks, reviews, fixes and rebases are unchanged.
- `actAskMerge`, inline like `actMerge`: `MarkReady` when the pull request is a draft, then create the ready comment from the template, with `Self.Rebuild` once step 6 exists. It is created only when no `kindReady` marker for the author attempt is found, which is what `ready` reports.
- The label is created in the repository by the maintainer, as `kindling/skip` is; the README says so.
- Tests must reject: an implementation that merges a pull request whose diff touches `kindling/roles/implementer.md` or `kindling/kindling.example.toml`; one that decides from labels, shown by a pull request that changes `kindling/` and has had `kindling/maintainer-merge` removed still not being merged, and by an issue about kindling whose pull request changes nothing under the paths being merged; one that stops rebasing a waiting pull request when it falls behind; one that posts a second ready comment after a rebase; one that posts none after the author changed the head.

### 3. Equipped attempts and a change seen to work (kindling-now)

This builds [Equipped attempts](delivery.md#equipped-attempts) and the decided half of [The inner loop](delivery.md#the-inner-loop). Kindling's sandbox already shares the network with every attempt whose harness needs it, so most of the step is what attempts are told and which tools their harness is launched with.

- `agent/agent.go`: `Spec.Web bool`. Each adapter launches with the provider-side web search and fetch on when it is set and off otherwise, on fresh and resumed attempts alike. The Claude adapter adds the two tools to its `--tools` list. The Codex adapter leaves out its `web_search="disabled"` override and sets the value that enables it, which the change establishes from the Codex configuration reference and records in [agent-layer.md](agent-layer.md#harness-notes).
- `config/config.go`: `RoleSpec.Web bool` (`web`). The example sets it for the implementer, the designer, the planner, the resolver and the fixer. Loading fails when it is set for the reviewer, the rechecker or the triager. `runAgent` copies it into the `Spec`.
- `roles/implementer.md`: the sandbox section says that the network and web search are available, that a Go module is added with `go get` and a tool by adding it to `flake.nix` and ending the turn as now, and that nothing reaches GitHub. The working section replaces "do not run the tests" with: compile; write and run focused tests for what the change touches, without `-v` and with the output cut to its last 40 lines; fix what fails; end the turn when those pass; do not run `scripts/check`, a linter or a formatter. `roles/designer.md`, `roles/planner.md`, `roles/resolver.md` and `roles/fixer.md` state the same access. The judging roles' instructions are unchanged.
- `control/record.go`: `Attempt.Resumed bool`, set when the attempt began by resuming a session.
- `control/kindling.go`: `Status` gains the four measures over the issues kindling has seen merge since it started: cost per merged pull request; the share of implementer attempts that reached a check and passed the first one (`Rounds == 1` and `done`); rounds per pull request; and fresh starts per pull request (implementer attempts with `Resumed` false). `kindling status` prints them after the totals.
- `kindling/README.md`: the row for implementing and the known gaps say that authoring attempts have the network and web tools by decision, with the two accepted risks.
- Tests must reject: an adapter that launches with the web tools on when `Web` is false, or off when it is true, on a fresh or a resumed attempt; a configuration that gives a judging role `web`; a measure that counts a resumed fix round as a fresh start.

### 4. The typed need, the reload and the handover (kindling-now)

This builds [Why an attempt stops](#why-an-attempt-stops) and [Handing over](delivery.md#handing-over).

- `control/record.go`: `outcomeStopped = "stopped"`; `Attempt.Need *Need`. An old `blocked` entry is read as `stopped` with kind `prerequisite`.

  ```go
  type Need struct {
      Kind     string   `json:"kind"`     // environment, handover, prerequisite, design or maintainer
      Summary  string   `json:"summary"`  // one line, at most 120 characters
      What     string   `json:"what"`     // what is missing and what was tried; handover: each approach and how it failed
      Why      string   `json:"why"`      // why this attempt cannot provide it; handover: what it concluded
      Issue    int      `json:"issue"`    // the issue that provides it, or 0
      Tools    []string `json:"tools"`    // environment: command names expected on PATH
      State    string   `json:"state"`    // handover: what in the worktree works, what does not, and the command that shows it
      Suggest  string   `json:"suggest"`  // handover: retry, design or split
      Category string   `json:"category"` // maintainer: as Statement.Category
      Do       string   `json:"do"`       // maintainer: the steps
      Built    bool     `json:"built"`    // handover: kindling composed it, because the agent gave none
  }
  ```

- `control/delivery.go`: the schemas of every authoring role replace `blocked` with `stopped` and `question` with a required `need` object of these fields but `built`, every one required, with `""`, `0` and `[]` where a kind does not use it. `validateNeed(role string, n Need) []string` enforces: `summary`, `what` and `why` set and within 120 and 4,000 characters; `environment` and `handover` only from the implementer, the designer and the fixer; `environment` with at least one tool, each matching `^[A-Za-z0-9][A-Za-z0-9._+-]*$`; `handover` with `state` set and `suggest` from its set; `maintainer` with a category from the set and `do` set. An invalid result resumes the session once with the errors; a second is `failed`.
- `config/config.go`: `Limits.Reloads int` (`reloads`, default 2) and `Limits.HandoverTimeout Duration` (`handover_timeout`, default 5 minutes). `Limits.AttemptTimeout` stays the runtime limit of one turn, and its value in the example becomes 30 minutes. Kindling enforces no spend or compaction limit; those arrive with the runner.
- `rounds` counts reloads apart from rounds. On `stopped` with `environment`: when the reloads are spent, the attempt ends `stopped` with a `prerequisite` need whose `What` is the list and the last report; otherwise it loads the worktree's environment, reports each tool by `sandbox.Env.Has(name string) bool` (the present `lookPath`, exported as a method) and resumes the same session with the report, without running `check`. Every other `stopped` ends the attempt with its need.
- `rounds` gains `handover func(session string) (Need, bool)`. When an implementer attempt ends `timeout`, `no_progress` or `checks_failed` and its session can be resumed, it is resumed once under `HandoverTimeout` with a fixed brief that asks for a `handover` need and no further work; a valid one is stored on the attempt, whose outcome is unchanged. Otherwise the need is built with `Built` set, from the outcome's detail and the last check report.
- `control/workspace.go`: `keep(ctx, dir string, n int) error` records the worktree's whole state, untracked files included, as a commit on `refs/kindling/kept/issue-<n>` in the mirror, whose parent is the worktree's commit; `restore(ctx, dir string, n int) (patch string, err error)` applies that state to a worktree as uncommitted changes when the worktree is at the ref's parent, and otherwise returns the ref's diff against its parent, which `deliver` writes to the launch folder as `kept.patch`; `drop(ctx, n int) error` deletes the ref. `deliver` calls `keep` whenever an attempt ends without a commit on the branch, `restore` before the first turn, and `drop` after a push. `keep` replaces the ref, so a repeat changes nothing; the ref lives on this machine only, which the README lists with the known gaps.
- `writeHandback` shrinks to keeping the last check report on this machine, for the triage brief. What the next author reads comes from the ledger: `control/brief.go` renders every `Need` of kind `handover` since the last `done` implementer entry into the next author brief, oldest first, with whether the kept state was applied or is in `kept.patch`.
- `control/phase.go`, `chooseImplementer`: the profile is one step along the role's list for each trailing attempt that did not end `done`, except that the first `timeout` on a profile is not counted, so that a turn stopped by the clock gets one fresh session on the same profile and anything else moves on. A fresh session is used whenever the last attempt did not end `done`.
- `derive`: a last entry `stopped` with kind `maintainer` is `actEscalate` with the statement built from the need (`Summary`, `What`, `Why`, `Do`, `Category`, cause `need`); kinds `prerequisite` and `design`, and `handover` suggesting `design` or `split`, are `actTriage`; `handover` suggesting `retry` is `actImplement` while attempts remain, and `actTriage` when they are spent.
- `roles/implementer.md`: the stop rule of [Handing over](delivery.md#handing-over), the statement that a handover is a result and no failure, the `environment` need for a tool in place of ending with `done`, and the result section for `stopped`. `roles/planner.md`, `roles/designer.md`, `roles/resolver.md` and `roles/fixer.md` describe `stopped` with the kinds each may use.
- Tests must reject: an implementation that runs the checks or commits after an `environment` stop; one that counts a reload as a round; one that lets a model's result override a `maintainer` need; one in which the attempt after a stopped one starts without a file the stopped one wrote; one that leaves the kept ref in place after a push; one that starts the same profile again after a `handover` suggesting `retry`; one that gives a second `timeout` on one profile another session on it; one that starts an implementer after a `handover` suggesting `split`.

### 5. The architectural review: scout and reviewer (kindling-now)

This builds [Architectural review](delivery.md#architectural-review). Filing an `issue` decision and the related merged changes in the scout's brief wait for the filing operation and are added in step 9; until then an `issue` decision is posted and recorded in the code, and nothing is filed.

- `config/config.go`: `RoleScout = "scout"` and `RoleArchitecture = "architecture"`, added to `roles`. The example gives the scout `roles/scout.md` and `["claude/haiku/low", "codex/luna/low"]`, and the reviewer `roles/architecture.md` and `["claude/opus/medium", "codex/sol/medium"]`. Loading fails when either has `web`, or when the reviewer lists one model family. `Config.Architecture` (`[architecture]`) with `Code []string` (glob patterns of code, `["**/*.go"]` in the example), `Tests []string` (patterns left out of it, `["**/*_test.go"]`), `Docs []string` (`["docs/**", "**/*.md"]`), `MinAdded int` (`min_added`, default 1) and `Marker string` (`marker`, default `Deliberate duplication:`). `Limits.ArchitectureRounds int` (`architecture_rounds`, default 2).
- `control/workspace.go`: `added(ctx, base, head string, code, tests []string) (int, error)`, the lines `git diff --numstat base...head` reports as added in paths that match `code` and not `tests`; `addedLines(ctx, base, head string) (map[string][]Span, error)`, the added line ranges per path; `marked(ctx, dir, marker string) ([]Mark, error)`, each place in the tree where a line holds the marker, as `Mark{Path string, Line int, Text string}`; `excerpt(dir string, r Range) (string, error)`.
- `control/record.go`: marker kinds `kindScout = "scout"` and `kindArchitecture = "architecture"` for the two comments on the pull request, the first holding the report's ranges in its machine-readable record so that a restart runs the reviewer from it; `outcomeScouted = "scouted"` with `Attempt.Candidates int`; `outcomeStructured = "structured"` (nothing to change), `outcomeRestructure = "restructure"` (the author must change the head) and `outcomeMore = "more"` (the reviewer needs a wider search, with the line in `Detail`); `Attempt.Instances []Instance`.

  ```go
  type Range struct {
      Path  string `json:"path"`
      Line  int    `json:"line"`
      Lines int    `json:"lines"` // at most 40
  }

  type Site struct {
      At      Range      `json:"at"`
      Does    string     `json:"does"`    // one line
      Used    string     `json:"used"`    // one line: who calls it and for what
      Callers []Location `json:"callers"` // at most five
      Differs string     `json:"differs"` // one line: how it differs from the added part
  }

  type Candidate struct {
      Added   Range      `json:"added"`
      Does    string     `json:"does"`    // one line
      Sites   []Site     `json:"sites"`   // one to five
      Designs []Location `json:"designs"` // at most three
  }

  type Instance struct {
      What       string     `json:"what"`       // one line: the responsibility done twice
      Added      Location   `json:"added"`      // where the change does it
      Existing   []Location `json:"existing"`   // one to five places that already do it
      Relation   string     `json:"relation"`   // duplicate or similar
      Risk       string     `json:"risk"`       // none, latent or present
      Divergence string     `json:"divergence"` // the input or change on which they disagree, and what is then seen
      Cost       string     `json:"cost"`       // what joining them now takes
      Decision   string     `json:"decision"`   // leave, consolidate or issue
      Reason     string     `json:"reason"`     // one line
      Revisit    string     `json:"revisit"`    // leave: what would change the answer
  }
  ```

  `Location` is the path and line a review `Finding` already carries. The scout's result is `{searched: [line], candidates: [Candidate]}` and the reviewer's is `{status, more, summary, instances: [Instance]}`, where `status` is `judged` or `more`.
- `validateCandidates(c []Candidate) []string`, with the head's tree and `addedLines` at hand: at most fifteen; every path exists and every range lies in its file; each `Added` lies in the added lines and no site's range overlaps them; each design lies under `Docs`. An invalid report gets the one repair resume.
- `validateInstances(earlier []Instance, sites []Range, in []Instance) []string`: at most ten; every path and line exists in the head; `Added` lies in the change's added lines and every `Existing` lies within one of `sites`; `consolidate` and `issue` are refused with risk `none`; `leave` with risk `present` needs a `reason`; `leave` needs `revisit`; `divergence` and `cost` are set. On a later run for the same pull request, an instance is valid only when its `Added` lies in the lines added since the judged head, or when it repeats, with decision `consolidate`, an earlier `consolidate` whose `Added` path it shares. An invalid result gets the one repair resume.
- `control/phase.go`: `observed` gains `scout *Attempt` and `arch *Attempt`, the latest entry of each, and `addedSince int`, from `added` over the merge base when there is no scout entry and over that entry's head otherwise; a head the ledger records as a clean rebase or a `holds` re-check of the scouted head counts as that head. `derive`, ahead of the review case, when the head passed its checks: `actScout` when `addedSince >= MinAdded`, when the latest architecture entry on the head is `more`, or when the head's latest review holds a finding of severity `structure` newer than `scout`, the last two at most once each per head; `actArchReview` when the head's scout entry has candidates and no architecture entry follows it. A scout entry with no candidates lets the head through to the review case. A `restructure` entry on the head is `actImplement` with the instances as findings, or `actDesign` when `ArchitectureRounds` such entries have been written since the last plan.
- `escalate` for the scout counts, beside failed runs, each `more` and each `structure` finding on the pull request, so the run they cause uses the next profile.
- `control/delivery.go`, `scoutJob`: a read-only checkout of the head; the brief of [The scout](delivery.md#the-scout), with the marks from `marked` and, on a run caused by `more` or a finding, that line. It posts the report's comment and writes `scouted`. `archReviewJob`: a read-only checkout; the brief of [The architecture reviewer](delivery.md#the-architecture-reviewer), in which code renders each candidate with the `excerpt` of every range and every `Mark` within three lines of a site; the profile from `chooseReviewer`. It posts the result as a comment and writes `more`, or `restructure` when any instance decides `consolidate` or when a `leave` or `issue` names a file, at `Added` or `Existing`, in which `marked` finds no mark; the findings sent to the author then say which. Otherwise it writes `structured`.
- `control/brief.go`: `reviewBrief` carries the latest architecture result and says its decisions are settled. `Finding.Severity` gains `structure`, which never blocks.
- `control/kindling.go`: `Status` gains the share of scout runs with no candidate, and `more` entries and `structure` findings per scouted pull request.
- `roles/scout.md`: what to search by, the report's fields, that it reports and does not judge, and that it names ranges and copies no code. `roles/architecture.md`: the three questions, the fields, the three decisions as equals with when each is expected, how a record and a third instance are treated, that it judges from the report and opens a cited place only when it must, and what it does not judge. `roles/reviewer.md` drops the second implementation from its list of broken rules and gains the `structure` severity. `roles/implementer.md` gains the record: when it knowingly keeps something apart from code that does the same, it writes the marked comment at each site.
- Tests must reject: an implementation that runs the scout on a change to documentation or tests alone; one that runs the reviewer when the scout reported no candidate; one that accepts a candidate whose range is not in the file, or a site inside the added lines; one that puts into the reviewer's brief an excerpt that differs from the file; one that accepts an instance whose `Existing` is outside every reported site; one that sends a head to the correctness review while a `leave` site lacks the mark; one that accepts `consolidate` with risk `none`; one that runs the scout again on a fix that added no line of code, or on a clean rebase; one that runs the scout a second time on the same profile after `more`, or a third time on one head; one that accepts, on a later run, an instance in code the earlier run already judged and did not ask to consolidate; one that sends a third `restructure` to the implementer in place of triage.

### 6. The rebuild rule, stop and print (kindling-now)

This is the proposed first step of [Rebuilding kindling](#rebuilding-kindling). It builds nothing that rebuilds or restarts kindling.

- `config/config.go`: `Self.Rebuild []string`, the lines to print, beside `Self.Paths` from step 2. The example file sets them to the fetch of the default branch and the build command of `AGENTS.md`.
- `control/kindling.go`: `Kindling.built string`, read once in `New` from `runtime/debug.ReadBuildInfo` (`vcs.revision`); empty when the build carries none, which is logged once and disables the rule.
- `control/workspace.go`: `differs(ctx, from, to string, paths []string) (bool, error)` (`git diff --quiet from to -- paths` in the mirror), `touches(ctx, commit string, paths []string) (bool, error)` (the same against the commit's first parent) and `contains(ctx, descendant, ancestor string) (bool, error)` (`merge-base --is-ancestor`).
- `resync` calls `ws.sync` and `differs(built, "origin/"+defaultBranch, Self.Paths)`. When true it logs a warning once per default-branch head with both commits and `Self.Rebuild`, and sets `Status.Behind string`, which `kindling status` prints first.
- `github/github.go`: `PR` gains `MergeCommitSHA string` (`merge_commit_sha`). `Attempt` gains `Blocker int`, set on `deferred` entries.
- `derive`: when the ledger's last entry that is neither `escalated` nor `released` is a `deferred` with a `Blocker`, the blocker is closed, its pull request on `branchName(Blocker)` is merged, `touches` is true for its merge commit and `contains(built, mergeCommit)` is false: `actEscalate` with `fixedStatement("rebuild", ...)`. `observe` reads these into `observed.needsBuild string`, the merge commit, so `derive` stays a function of what was observed.
- Tests must reject: an implementation that holds an issue whose closed blocker did not touch the paths; one that spends an attempt when the label was removed and the binary is unchanged.

### 7. Triage evidence and budget (kindling-now)

- `control/triage.go`, `triageBrief`: sections in this order: the issue text; the need whole, or the limit reached; every `handover` need since the last release, whole; the last check report, from the issue's hand-back file when present; the latest review with its findings; the plan and its review; one line per ledger entry (started, role, profile, outcome, kind of need); the open issues.
- `Triage` gains `Guidance string` (for `retry`, and for a `task` that splits the issue, where it says what then remains; it is put into the next author brief), and `Summary`, `Why`, `Do` and `Category` (for `maintainer`, which build the statement with cause `triage`). The triager schema and `roles/triager.md` follow; the sentence that sends every change under `kindling/` to the maintainer goes, since steps 2 and 6 handle it.
- `control/record.go`: `Ledger.sinceRelease() []Attempt`; `Ledger.granted(openBlockers []int) int`, which adds one for each `deferred` entry of a `retry` and two for each whose `Blocker` is not among the open blockers; the author limit in `implement` and `rebase` becomes `limits.Attempts + granted` counted over `sinceRelease`. `current()` keeps its present meaning for the choice of profile. Planner attempts are counted over `sinceRelease` against their own limit alone.
- A decision `unblock` cannot carry out writes a `refused` entry (`outcomeRefused`, `Detail` the refusal) in place of a hold; `derive` then triages again with the refusal in the brief, and `triages()` counts it.
- When `triages()` has reached the limit, or the issue is one kindling filed, `triageJob` runs with `final` set: the brief says only `maintainer` may be returned, and any other action, or a failed run, becomes `fixedStatement("budget", ...)` with the evidence.
- Tests must reject: an implementation in which two deferrals allow more than eight author attempts with the default limits; one that triages an issue kindling filed with any action but `maintainer`.

### 8. `issues/`: the duplicate and the cycle (kindling-now)

`issues/score.go` is `cmd/katl-queue/issuescore.go` at `katl-dev/katl` commit `bd9e9acf`, with its tests, in a package that reads and writes nothing outside memory. The step adds two functions to it, with tests:

```go
func Duplicate(text Text, corpus map[int]Text, near func(number int) bool) (Match, bool)
func Reaches[K comparable](from, target K, blockers func(K) ([]K, error)) (bool, error)
```

- `Duplicate` builds a `Scorer` over the corpus and ranks the text. A match is a result for which `Match.Strong()` holds. When any strong match satisfies `near`, the strongest of those is returned; otherwise the strongest strong match overall, in `Rank`'s order. No model decides a strong match.
- `Reaches` reports whether target is from, or blocks it directly or through other issues, as `blockers` lists them. It reads each issue once, so a cycle that does not pass through target ends the walk, and it returns an error from `blockers`. A link recording that from blocks target closes a cycle exactly when it is true.
- Tests must reject: an implementation that takes the strongest match overall when a weaker strong match is near; one that takes a score between the floors as a match; one that misses an identical text whose cosine is below the floor; one that follows only direct blockers, that does not end on a cycle away from the target, or that drops an error from `blockers`.

### 9. Kindling files through one operation (kindling-now)

- `github/github.go`: an `Issue` carries its parent's URL, `closed_at` and type; `ParentOf` reads the parent's number when it is in this repository; `AddSubIssue`; `CreateIssue` takes an issue type; `IsNotFound`.
- `config/config.go`: `Limits.FiledDrafts` (`filed_drafts`, 20).
- `control/file.go`: `fileDrafts(ctx, source, home int, note string, drafts []draft) ([]standing, error)`, as "In kindling" under [Filing an issue](#filing-an-issue) says. A `draft` holds a key, title, body, kind, areas, a parent by number or by earlier draft, `After`, `BlockedBy` and `Blocks`; a `standing` is the issue that stands for it and whether it matched. A `refusal` error means no retry can carry the batch out.
- The origin marker is `origin{For int, Key string, Started time.Time}`, and `key()` returns `Key` or the key triage derives from `Started`. A comment on a matched issue carries a marker of kind `kindDraft` holding the origin.
- `control/triage.go`: `unblock`, for `task` and `design`, calls `fileDrafts` with one draft that blocks the source and carries the source's `area/*` labels. The link `unblock` once added itself is the one the operation made and read back. `existing`, `retry` and `maintainer` are unchanged.
- `archReviewJob` (step 5), for each instance that decides `issue`: `fileDrafts` with one draft of kind `task`, keyed `arch-<the entry's start in Unix nanoseconds>-<i + 1>`; it is not linked as a blocker. The scout's brief lists the five closed issues the scorer puts nearest to the issue whose pull request merged, each with its number, title and the paths its pull request changed (`github/github.go`: `Files(ctx, pr int) ([]string, error)`).
- Tests must reject: an implementation that files a second issue when the first was filed and closed, or in a repeated pass after any write failed; one that parents or links only in the pass that created the issue; one that reports the batch filed before a link or parent is read back; one that compares a draft with every closed issue or with issues of an outsider; one that files an `issue` instance twice when the review job ran again after a crash.

### 10. The documentation-only check (kindling-now)

- `config/config.go`: `RoleSpec.Paths []string` (`paths`), glob patterns a role's change may touch; empty means any. The example sets the designer's to `docs/**`, `AGENTS.md` and `**/*.md`.
- `control/workspace.go`: `changed(ctx, dir string) ([]string, error)` lists the paths that differ from `HEAD`, untracked files included.
- `checkWork` takes the role and, before the fix commands, fails with a report naming each changed path outside the role's patterns. The failed round goes back to the author like a failed check.
- A test must reject an implementation that checks the paths after the commit, or that lets a designer's change to a `.go` file pass because the checks pass.

### 11. Spikes: the investigation (kindling-now)

- `config/config.go`: `RoleInvestigator = "investigator"`, added to `roles`; `Issues.SpikeLabel string` (`spike_label`, `kind/spike`). The example gives the role `roles/investigator.md`, the profiles `["claude/opus/high", "codex/sol/high"]` and the designer's paths. `authorRole` returns it for an issue with the label, and `resync` adds a spike that blocks a selected issue to the list as it does a design issue.
- `github/github.go`: `Blocking(ctx, n int) ([]Issue, error)` (`dependencies/blocking`).
- The example sets `web = true` for the role (step 3).
- `config/config.go`: `Config.Scratch Scratch` (`[scratch]`, optional), with `Repo string` and `Tokens map[string]string`, a name for each account and the path of its token file.
- `runAgent`, for the investigator: beside its own harness's mounts it adds, read-only, the mounts that `Prepare` of every other configured harness declares, and each scratch token file at `/scratch/<name>.token`; the brief names the scratch repository and the token names, or says that none is set up. The box has the network and the web tools, as every authoring attempt's has. Nothing of `gh`'s is mounted, as for every role.
- `control/delivery.go`: `investigatorSchema` and

  ```go
  type investigatorResult struct {
      Status        string     `json:"status"` // done or stopped
      Answer        string     `json:"answer"` // answered or inconclusive
      Summary       string     `json:"summary"`
      CommitSubject string     `json:"commit_subject"`
      CommitBody    string     `json:"commit_body"`
      Followups     []Followup `json:"followups"`
      Need          Need       `json:"need"`
  }

  type Followup struct {
      Key    string `json:"key"`    // a slug that stays the same when the Investigator runs again
      Kind   string `json:"kind"`   // task, design or spike
      Title  string `json:"title"`  // one line, at most 120 characters
      Body   string `json:"body"`   // at most 4,000 characters, containing the required line
      Blocks []int  `json:"blocks"` // dependants of the spike that must wait for it
      After  []int  `json:"after"`  // positions of earlier follow-ups that must land first
  }
  ```

  `validateFollowups(spawned bool, dependants []int, f []Followup) []string` enforces at most five entries, each `Blocks` among `dependants`, each `After` below its own position, the body's required line, and no `spike` when `spawned`. An invalid result gets the one repair resume of step 4.
- `Attempt` gains `Answer string`, `Followups []Followup` and `Dependants []int`, set on the investigator's `done` entry.
- `checkWork`, for the investigator, also fails when the change does not add or change exactly one file matching `docs/spikes/<n>-*.md`.
- `control/brief.go`: `investigateBrief` holds the issue text, each open dependant from `Blocking` with number, title and first paragraph, and whether a `spike` follow-up is allowed. `reviewBrief`, for a spike, adds the follow-ups and the dependants.
- `ensurePR` writes `Refs #n` in place of `Closes #n` for a spike, and `squashMessage` keeps `Refs`.
- `roles/investigator.md` (the sandbox, the report's sections, what it may use and the limits of [The investigation](#the-investigation), the table of [what is left for the maintainer](#what-is-left-for-the-maintainer), how a report cites a source and an experiment, the result) and a spike section in `roles/reviewer.md` with the criteria of [Review](#review).
- Tests must reject: an implementation whose merge closes the spike; one that accepts a follow-up naming an issue the spike does not block; one that lets a filed spike ask for a spike.

### 12. Spikes: grooming and closing (kindling-now)

- `control/record.go`: `outcomeGroomed = "groomed"`; `Attempt.Filed []int`, the issue each follow-up stands for in `fileDrafts`'s order; marker kind `kindClosing = "closing"`.
- `observe`, for a spike: the merged pull request counts only when its head is the `Head` of the last investigator `done` entry in `sinceRelease`; otherwise it is treated as absent, so a released spike is investigated again.
- `derive`, for an open spike with that merged pull request: the entry is `inconclusive` with no follow-ups: `actEscalate` with `fixedStatement("spike", ...)`, whose steps are to add what the report says would settle it and remove the label, or to close the spike; otherwise `actGroom`.
- New file `control/groom.go`: `groom(ctx, o observed) error` takes the steps of [Grooming](#grooming) inline, as `unblock` does: `fileDrafts` with one draft per follow-up, keyed by the key the Investigator gave it and carrying the kind, the spike's `area/` labels and `After`; the dependants read again from `Blocking` are the drafts' `Blocks`, each dependant for the follow-ups whose `Blocks` name it and for all of them when it is not in `Dependants`, and the operation drops the link of a follow-up that is the dependant itself and reads every link back; write `groomed`; upsert the closing comment by `kindClosing`; `CloseIssue`. A `refusal` from the operation becomes `fixedStatement("spike", ...)` with the fact.
- `github/github.go`: `CloseIssue(ctx, n int) error`.
- Tests must reject: an implementation that closes the spike before a dependant's link is observed; one that files a follow-up twice when it crashed after filing; one that leaves a dependant linked after the brief was built with no blocker but the spike; one that closes an `inconclusive` spike that has no follow-ups.

### 12a. Design issues in one pass (kindling-now)

[Design issues](#design-issues), in two changes.

- **First:** the ledger records every attempt under the role that ran it, by its configured name, never a stand-in such as `implementer` for the designer, and the attempt limit counts the issue's authoring role, whichever it is; every attempt gets the tracker tools of [Tracker context](delivery.md#tracker-context), served by kindling with GitHub's issue search until the scorer moves (step 8), and the brief names the linked issues; a failed check on a design change goes to the fixer, and a change outside the role's paths (step 10) fails the round; the reviewer no longer runs on design changes, which merge when green. A test must reject a ledger that counts designer attempts as the implementer's or not at all, and one that resumes the designer after a failed link check.
- **Second:** the two proposers, posted as marker comments; unknowns capped and filed as spikes through intake (step 9), which needs step 11; the designer's drafts in its result, filed after the merge through intake as kindling does ([Design issues](#design-issues)).

### 12b. Ready issues take slots by rank (kindling-now)

Kindling ranks the issues that need a slot by started work (a pull request or a ledger entry), then a label in `issues.priority_labels`, then the number of open selected issues that wait on the issue directly or through others, then issue number, and grants a freed slot to the best of them. The Scope controller admits issues in its own order, P0s first and then plan order ([control-plane.md](control-plane.md#controllers)); this step does not decide that order for the orchestrator, and the two are to be compared when the Scope controller is built. The count of what waits on an issue is a walk over the blocker graph that resync already reads, kept in one function so that a dead end's held-up issues can use it.

### Left to the orchestrator

13. **Equipped attempts, the inner loop and the architectural review in the runner and the controllers** (seter-later). The agent sandbox gives authoring roles the network without a proxy, and `Spec.Web` joins the agent layer's interface with a conformance check for both settings. The runner enforces the turn's spend limit and the compaction limit, asks a stopped session for its handover, and keeps partial work on the attempt ref, which is pushed. The target repository's contract gains the quiet focused check. The Scout and the Architecture reviewer become roles with their templates, the Review controller applies the trigger, the skip and the rounds limit, the scout's misses are attributed by the age of a site's lines, and the measures of [delivery.md](delivery.md#the-inner-loop) and of the architectural review are reported with the budget's. These are designed in [delivery.md](delivery.md), [runner.md](runner.md#review-findings) and [agent-layer.md](agent-layer.md).
14. **The status comment and the dependency rules** (seter-later). The projected comment replaces kindling's `blocked` comment; an open blocker makes an issue wait with or without a pull request; the cycle walk before a link and at resync, on `issues/` slice 2.
15. **Design issues beyond step 12a** (seter-later). The `settled` result and the protected sections. Each is small and can be brought forward if a design issue shows the gap.
16. **`issues/`, slice 1b**, with the command, recorded in `AGENTS.md` and run by `scripts/check` (seter-later). It carries the recurrence decision that opens an audit on a third bug of one class, which must be in place before the orchestrator works katl's bugs ([delivery.md](delivery.md#what-this-does-not-catch)), and the decision run of [Filing an issue](#filing-an-issue), steps 2 to 4, as a package API over the parts of `issueintake.go` named in slice 1a, copied unchanged from `katl-dev/katl` commit `bd9e9acf` with their tests:

    ```go
    type Issue struct {
        Text
        Number int
        Closed bool
        Bug    bool // its kind is one the configuration counts as a bug
        For    int  // the issue it was filed for, from its origin marker; 0 otherwise
    }

    type Config struct {
        Kinds        []string // labels a draft's kind may be
        BugKinds     []string
        RequiredLine string  // a draft's body must contain it, such as "Done when"
        MatchFloor   float64 // 0.20
        StrongFloor  float64 // 0.40
    }

    type Draft struct {
        Text
        Kind string
        For  int
    }

    type Decision struct {
        Number int
        Choice string // duplicate or distinct
        Reason string // required for distinct
    }

    type Outcome struct {
        File    bool    // file the draft; Reasons go into its body
        Use     int     // the open issue that stands for the draft, or 0
        Refused string  // why the draft may not be filed
        Pending []Match // strong open matches that still need a decision
        Reasons []Decision
    }

    func NewIntake(cfg Config, corpus []Issue) *Intake
    func (in *Intake) Rank(t Text, limit int) []Match
    func (in *Intake) Decide(d Draft, decisions []Decision) (Outcome, error)
    ```

    `NewIntake` builds the corpus from the open issues, the closed bugs and the closed issues with a non-zero `For`. `Decide` returns `Refused` for a draft of an unknown kind, one without the required line, or one that strongly matches a closed issue whose `For` equals the draft's; `Use` for a draft identical to an open issue or decided `duplicate` (the strongest such match); `Pending` when a strong open match has no decision; an error when a decision names an issue that is no strong match; and `File` otherwise. Where a draft is `Pending`, a decision job resumes the drafting role's session, or runs it afresh where it cannot, with the matches in the brief and the schema `{decisions: [{issue, choice, reason}]}`, and records the model's decisions when valid and otherwise `duplicate` of the strongest match. The orchestrator takes this over `fileDrafts`'s default only if kindling's measures say it must.
17. **Cut katl's intake over**, as a change in `katl-dev/katl`, once the open question on obtaining the command is answered (seter-later).
18. **`issues/`, slice 2**, and its cut-over in katl (seter-later).
19. **`queue/`, slices 3 and 4**, each with its cut-over, designed with the Merge controller (seter-later).
20. **Slice 5 and the deletion of `cmd/katl-queue`**, if the maintainer confirms that it moves (seter-later).
21. **The Investigator, grooming and the typed need in the controllers** (seter-later): the role and its template, the WorkItem controller's grooming with each write keyed and looked up as [control-plane.md](control-plane.md#repeated-github-writes) proposes, and `environment` and `handover` handled inside the delivery job.
22. **A supervised rebuild of kindling** (not kindling-now, and open): only if the maintainer chooses that direction. Step 2 is its gate.
23. **Delete the upgrade rule and `kindling/stuck`**, when no open issue carries the label (seter-later).
