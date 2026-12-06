# Issues: states, blocking and intake

Status: proposal · Part of [seter](../north-star.md)

This design says which states an issue can be in, which labels and records carry them, what happens when work on an issue cannot continue, what the maintainer is shown when they are needed, how design issues and spikes are worked, how an issue is filed without creating a duplicate, and how what `katl-queue` does in `katl-dev/katl` becomes part of this repository.

Kindling and the WorkItem and Scope controllers follow the same rules. Where the two differ, the section says so. Kindling is where these rules meet real issues, so it is improved as it is used and as what it teaches changes; it is neither frozen nor built to be discarded. A lesson from running it is filed as an issue that names the design it bears on, which is how it reaches the orchestrator. Everything below is proposed unless it says otherwise. A paragraph marked **Decided** records a direction the maintainer has given; its mechanism is still proposed.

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

An open blocker makes an issue wait whether or not it has a pull request. A link is the maintainer's or the control loop's statement that the issue must wait, and it holds until the blocker closes. The status comment says why, because an issue that waits with a pull request open and nothing saying why would look abandoned.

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

**GitHub dependencies** are the only record of what an issue waits for. The control loop adds a blocked-by link when it carries out a triage decision or grooms a spike, and never removes one. Before adding a link it walks the blocker's own open blockers, and it refuses a link that would close a cycle; the decision that asked for it is then invalid. On every resync it also looks for cycles among open issues, which only hand-made links can now produce, and the lowest-numbered selected issue in a cycle becomes Action needed with the cycle spelled out, since nothing else would ever move.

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

An epic groups the issues of one deliverable as its sub-issues.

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

The reload still runs after every finished turn, before the checks, together with the command that fetches what the commit's module files declare, so that the offline checks have everything the commit declares. That command runs on declarations an agent wrote, with network, and holds no credential. It is given no tighter containment than that, because the attempt whose declarations it reads already had the network and ran its own code there; what must be protected is the cache that checks read, which is the runner's ([runner.md](runner.md#disk-lifecycle)).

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

**Brief.** The triager gets the issue and its admitted comments, the typed need, every handover since the issue was last released, the last check report, the latest review and its findings, the plan if there is one, one line per ledger attempt, and the admitted open issues that the scorer ranks nearest to the need, each with its number, title and first paragraph.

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

**Budget.** Allowances are additive: a `retry` does not grant a whole new allowance and a deferral does not multiply the attempt limit, which with four attempts and two triages would allow twelve implementer attempts.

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

The status comment says what blocks the issue. It is a projection, not a comment written once and left to go stale: one comment per issue, rendered from the derived state on every pass and rewritten only when the rendering differs. It says what the issue waits for in full: each open blocker with its number and title, why the blocker was linked when the control loop linked it, and the reason the orchestrator does not work a blocker when that is so (it is skipped, Action needed, not admitted, or a spike or design issue that blocks nothing selected). Because it is rewritten in place it notifies nobody, which is right for everything the maintainer need not act on.


## Design issues

A `kind/design` issue is selected when it blocks a selected issue, directly or through other design issues and spikes, or when triage or a spike's report filed it. Nobody is asked first. A design issue that blocks nothing is left alone until the maintainer records what it blocks.

**Proposed.** A design issue is worked in one pass, without a review loop. Issue [#81](https://github.com/katl-dev/orchestrator/issues/81) showed why: a cheaper reviewer of another family sent eleven findings back to the designer, whose second attempt cost nearly as much as its first and then stopped because it could not read the tracker. The expensive model is used once, where judgment is needed, and the work around it is done by cheaper roles or by code.

1. **Proposals.** Two proposers, on `claude/opus` and `codex/astra`, each write a short proposal without seeing the other's: the requirement as they read it, the approach, the alternatives rejected and why, the main risks and what they learned from other projects. Each also lists the unknowns that could change the design, naming for each the decision it would flip and why neither the repository nor the web answers it. Both have the network, web tools and read access to the tracker ([Tracker context](delivery.md#tracker-context)). The control loop posts each proposal on the design issue under its own marker, which is how a repeat finds it.
2. **Unknowns.** Code caps the number of unknowns and removes duplicates through [intake](#filing-an-issue); no model judges which matter, since the proposers already had to say what each would flip. Each that remains is filed as a [spike](#spikes) blocking the design issue, and the design waits until the spikes' reports have merged.
3. **The design.** The designer, on `claude/fable`, runs once with the proposals and the spike reports in its brief. It works out the path forward from them, which may be neither proposal, and the drafts of the work that follows from it. It writes documentation only: it does not write code or run tests or builds, since the design's job is the decision and the work it leaves, and the checks are code's. It checks its own work before returning: the issue's questions and its Done-when are answered; nothing contradicts the north star, `AGENTS.md` or another design; proposed behaviour, established behaviour and open questions are distinct and status lines true; every design that depends on the decision changes with it; and every worked example and number holds. An unknown it finds itself ends the attempt once, with the question and a short record of where it got to; the control loop files it as a spike and the next designer attempt starts from that record.
4. **Drafts.** The designer's result carries drafts for the work the design creates, as `task` issues, and for each point the design leaves undecided, as a `design` issue for a choice or a `spike` for a fact. A task that cannot start until such a point is settled names that draft in `after`, and the designer names in `blocks` each open issue that waits on the design issue and cannot start until the draft is done. The design holds no list of this work and no open question.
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

### What a spike needs

**Decided.** "Spikes needs to be able to answer the question from the spike", and the setup that lets them is the simplest one, not a fully contained one: "I dont think we can or should be trying to make this a completely secure setup, if we did we would need to have a vm with access and even then agents are good at using side channels".

### Selection

A spike is selected the way a design issue is: when it blocks a selected issue, directly or through design issues and other spikes, or when a spike's report filed it. Nobody is asked first. A spike that blocks nothing is left alone until the maintainer records what it blocks, and `kindling/skip` keeps the orchestrator off one the maintainer means to do by hand.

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

**The report** is a file, `docs/spikes/<issue number>-<slug>.md`, and the change must add or change exactly one. It states the question as the issue asks it, the answer, the evidence for each claim in a form a reader can check, what was not established and what would establish it, and the follow-ups in prose. Beside the report the change may edit a design to record a finding, recording the finding as established fact with a link to the report. It may not decide something the designs leave open: that is a `design` follow-up, written by the designer with the report in hand.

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

**In the orchestrator** the Investigator is a role ([roles.md](roles.md#designs-spikes-and-triage)), a spike is a WorkItem like a design issue, and the WorkItem controller grooms it. Each write above carries the key and is preceded by the lookup of [control-plane.md](control-plane.md#repeated-github-writes), so a repeat is found whether or not the store survived.

## Filing an issue

Every issue the orchestrator files goes through one intake path, which is `katl-queue`'s issue intake moved here ([Moving katl-queue](#moving-katl-queue)).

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

**Slices.** Each slice is moved with its tests, and its katl specifics become configuration.

| Slice | From `katl-queue` | Needed by |
| --- | --- | --- |
| 1a. Scoring and the strong match | `issuescore` | Kindling, for triage and spikes; the Scope controller and every role that files a follow-up |
| 1b. The rest of intake | From `issueintake` the corpus and the validation of `duplicate` and `distinct` decisions, then the recurrence and audit decisions, `issuereport`, `issuegithub`, and the command | The agent team in katl, once its intake is cut over |
| 2. Issue graph | `parents`, `parentsquery`, and the dependency reading in `plan` | The graph-wide cycle check, the status comment and next-issue order; the Scope controller |
| 3. Pull-request state | `world`, `blocked`, `why`, `plan`, the review records | The Review and Merge controllers |
| 4. Merge queue | `simulate`, `conflicts`, `stack*`, `wait`, `watch*`, `autopilot` | The Merge controller ([#36](https://github.com/katl-dev/orchestrator/issues/36)); kindling, which acts as its own merge queue |
| 5. CI upkeep | `prune`, `cicost`, `cache` | katl's workflows only |

**Decided:** code from a later slice may be copied in earlier, into kindling or the orchestrator, when work here needs it, without waiting for its slice; the copy names the file it came from, and the slice later moves onto that copy rather than writing it again. Slices 3 and 4 are designed with the Merge controller, and this design fixes only that they move.

Slice 1 is split because its two halves have different callers, and the split follows a seam the source already has: scoring and the strong match read only titles, bodies and states, while recurrence and audits read labels and parents and write audit issues. Slice 1a is still a move and no second implementation: 1b moves the remainder onto the same package, and katl's copy of both is deleted at the one cut-over.

**katl's copy during the move.** When a slice lands here, one change in katl deletes that slice from `katl-queue` and makes the same subcommand run this repository's command with katl's configuration. `scripts/katl-issue` and `scripts/katl-queue` keep their names, so the agent team's instructions do not change. Two implementations of a slice's code exist from the first copy of any of it here until its cut-over, which may wait until the orchestrator develops katl; for slice 1 that is from 1a until the cut-over that follows 1b. The cut-over reconciles the two and deletes katl's. When the last slice is cut over, `cmd/katl-queue` is deleted. This repository uses Git's SHA-256 object format, which Nix cannot open.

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

**Proposed first step.** Kindling does not rebuild or re-execute itself. An issue that needs a newer kindling becomes Action needed with the exact commands that rebuild it. Kindling keeps working unrelated issues, and says so when a merged change touched `kindling/`. The [supervised rebuild](#a-supervised-rebuild) below is the alternative considered ([#199](https://github.com/katl-dev/orchestrator/issues/199)).

| Considered | Outcome |
| --- | --- |
| Kindling rebuilds from the default branch and re-executes itself, in its own process | Rejected. A process that replaces itself has nothing outside it to check the new binary, keep the old one or stop a loop of failed starts, and it would abandon the attempts in flight. |
| A supervisor outside kindling rebuilds and restarts it | Sketched, not adopted. Its gate is decided: the maintainer has merged every change it would build. |
| Carry on without saying anything | Rejected. The issue the fix was merged for is retried on the old binary and spends its attempts on a failure that is already fixed. |
| Stop all work until the binary is rebuilt | Rejected. Most issues do not depend on the fix, and the maintainer would be in the path of work that needs nothing from them. |
| Say that the binary is behind, keep working, and hold only the issues that need the newer build | Proposed as the first step. It is also what a supervised rebuild falls back to whenever its gate refuses a change. |

**What kindling knows.** The commit the binary was built from is in the binary: the Go toolchain records it at build time, and the binary carries it. Configuration names the paths that make up kindling (`kindling/`) and the lines that rebuild it, which kindling prints and never runs.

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

This is the supervised alternative, not adopted.

A systemd user unit supervises kindling, and the division of work is that kindling never replaces itself.

- *Kindling drains and exits.* When an issue needs a newer build, kindling starts no new job, lets the attempts in flight finish, because stopping abandons them and their tokens, and exits with a status reserved for "rebuild me". Every other exit keeps its present meaning.
- *The unit builds.* On that status it builds from the merged default branch at a commit it records, in a clean checkout and never the maintainer's working copy, to a new path named by the commit.
- *The unit checks before it switches.* The new binary must pass the repository's checks at that commit and a start-up self-check (it loads the configuration and the role instructions and reads GitHub without writing) before the path the unit runs is switched to it.
- *The previous binary is kept.* If the new one fails its checks or exits abnormally soon after it starts, the unit switches back, and the affected issues become Action needed under the first step's rule, which the old binary still applies.
- *It does not crash-loop.* The unit's start limit and a record of the commits that failed keep it from building the same commit twice or restarting without end; when the limit is reached it stays on the previous binary.

**The trust consequence and its gate.** Without a gate, a supervised rebuild would run code that an agent wrote and only a model reviewed, outside the sandbox and with the maintainer's GitHub sign-in. The sandbox bounds what an agent can do during an attempt; nothing bounds what kindling itself does, and the mechanism above does not change that: it only makes the switch orderly.

The gate is the rule that [the maintainer merges every change to kindling](#changes-to-kindling-are-merged-by-the-maintainer). With it, everything under `kindling/` on the default branch is code the maintainer accepted, so building it and restarting into it need no further approval, and the unit may do both for any commit of the default branch. The approval has moved from the build, where the first step keeps it, to the merge.

The gate holds only when the configured paths include the top-level packages the binary imports (`issues/`) as well as `kindling/`, and a narrower credential for kindling than the maintainer's own sign-in would bound the damage of a mistake the maintainer's reading missed.

**In the orchestrator** this section does not apply as written. The control plane is an image deployed from the maintainer's cluster repository and runners are separate processes; how a merged change to either takes effect belongs to [deployment.md](deployment.md) and [runner.md](runner.md). What carries over is the division of work: a process does not replace its own running code as a side effect of merging a change, and whatever does replace it sits outside it.

## Upgrade

`kindling/stuck` is retired. For each open issue that carries it, once:

- If the ledger shows the control loop applied it for a reason that now has an automatic path, the issue is treated as a stop that triage may decide, and the control loop removes `kindling/stuck` when it carries the decision out. The ledger shows this when its last hold entry gives a derived reason; a label applied by hand is recorded as "labelled `kindling/stuck`".
- Otherwise the hold was the maintainer's, or its reason is one only they can address. The control loop adds `kindling/action-needed`, then removes `kindling/stuck`, and posts the fixed statement for a hold from before the upgrade.

This is the only place the control loop removes a hold label, and it is a label it applied itself.
