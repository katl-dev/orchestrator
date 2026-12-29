# Issues: states, blocking and intake

Status: proposal · Part of [seter](../north-star.md)

This design says which states an issue can be in, which labels and records carry them, what happens when work on an issue cannot continue, what the maintainer is shown when they are needed, how design issues and spikes are worked, how an issue is filed without creating a duplicate, and how what `katl-queue` does in `katl-dev/katl` becomes part of this repository.

The WorkItem and Scope controllers carry these rules out, and this design calls them the control loop. Many of the rules were first run by kindling, the small orchestrator that develops this repository, and a lesson from it is named where it explains a choice. Everything below is proposed unless it says otherwise. A paragraph marked **Decided** records a direction the maintainer has given; its mechanism is still proposed.

## Requirement

The requirement is stated independently of the current code.

1. An attempt that cannot continue says what it needs as a typed value with a complete explanation, never as a free-text question whose kind someone must guess.
2. What the orchestrator can resolve, it resolves without the maintainer: a missing tool or dependency mechanically, and a missing prerequisite or design by finding or filing the issue that provides it and waiting for it.
3. Exactly one state means "work on this issue has stopped until the maintainer acts". It is an explicit label, it is terminal, and only the maintainer leaves it.
4. When the maintainer is needed they read one complete statement of what blocks the issue, why, and exactly what to do.
5. No agent labels, links, files or closes anything. An agent returns a decision, and the control loop validates it and carries it out.
6. A design issue that blocks work is worked without asking. A reversible requirement conflict gets an independent decision within the authority the maintainer delegated.
7. Filing an issue never creates a duplicate and never repeats without bound.
8. What `katl-queue` does to run the development workflow, its issue intake, issue graph and merge queue, is the orchestrator's own work, in packages of this repository that any caller can import.
9. An investigation that blocks work is worked too. It ends in a report that lasts and in the issues its answer calls for, and closing it never releases work that its answer says must wait.

**Evidence.** Under kindling, the first attempt at [#70](https://github.com/katl-dev/orchestrator/issues/70) needed Go modules that were not in the module cache. The implementer could only return `blocked` with a question, the issue was labelled as stuck, and the maintainer was asked something that was a defect in the environment handling and no decision of theirs. The only account of the cause on the issue was a ledger table cell cut at 120 characters, which the maintainer could not act on.

## Labels

A label the orchestrator applies about its own handling of an issue or pull request carries a tool prefix, and labels that describe the work, its kind and its area, do not. The prefix is configuration. The designs write `kindling/`, the prefix on this repository, where kindling applies the same labels to the same states.

Labels are inputs the maintainer sets, with one exception. `kindling/action-needed` is state, because the maintainer removing it is the event the orchestrator waits for; it is the only label whose presence the control loop reads as state. It is read on an issue and on the issue's open pull request, and either one holds the issue. Once a hold is recorded, the pull request it covers keeps the issue held while it carries the label, even after closing or merging ([On the pull request](#on-the-pull-request)). Every other state is derived from GitHub's dependency links, the pull request and the issue's history in the store, so that no label can drift from what it describes.

**The target names the labels that describe the work.** seter reads from labels what kind an issue is, whether it is a defect, whether the change is user-facing, what part it concerns and whether the target wants it worked at all. How urgent it is comes from an issue field instead ([Priority](#priority)). Those meanings are seter's; the names are the target's. The `[labels]` table of the target configuration ([target-repository.md](target-repository.md#the-file)) lists, for each meaning, the labels that carry it on the target, so seter reads the labels a target already uses and no issue is relabelled for it. No code and no design fixes one of these names: the designs write each label by its meaning, such as "a design label" or "an excluded label", and the values appear only in a target's configuration.

- **Kind.** `labels.task`, `labels.design`, `labels.spike` and `labels.epic` each list the labels that mean the kind. An issue's kind is decided by the first rule that applies: its issue type is Epic, it is an epic ([Epics](#epics)); it carries a spike label, a spike; it carries a design label, a design issue; otherwise it is a task. **An issue with no kind label is a task**, and so is one that carries only a task label, a bug label or neither. A label of a kind lower in the order is then ignored, so an issue that carries a design label and a task label is worked by the designer, because working a decision as a change would skip the decision. The task labels decide nothing on their own; they exist so that a filed task carries the target's usual label.
- **Defect.** `labels.bug` lists the labels that mark a defect in merged code. A defect is not a kind: it is a task unless it also carries a design or spike label. Intake reads the mark to compare a defect with closed defects ([Filing an issue](#filing-an-issue)), and the measure of escaped defects reads it ([roles.md](roles.md#the-risky-change-reviewers-strength)).
- **User-facing.** Any label in `labels.user_facing` on the issue or the WorkItem's pull request marks the change as requiring a [journey](journeys.md#when). Names match ignoring case. The issue can tell the planner before a branch exists. The pull request can identify a change to a user's workflow discovered during implementation. The mark changes neither the issue's kind nor the head's risk class.
- **Area.** `labels.area_prefix` is a prefix, and every label that begins with it is an area label. Areas are copied, never read: the control loop copies a source's area labels to the issues it files for it, and nothing decides on one. A prefix rather than a list, because the set grows whenever the target adds a part and no rule depends on its members.
- **Excluded.** `labels.exclude` lists labels that leave an issue Unselected, such as those a target uses for work it has declined, deferred or handed to someone outside. It is empty unless the target names some.

**What the control loop writes.** On issues it writes these labels when filing and on the epic pass. The WorkItem controller can also add the user-facing mark when a workflow comes to light later.

- A filed draft gets the first label of its kind. A task draft that fixes a defect gets the first bug label instead of the first task label, since the bug label already makes it a task. A task with no task label configured gets no kind label and is still a task. An epic is filed with the type Epic, and with the first epic label when one is configured.
- A priority it gives goes in the issue field and never in a label ([Priority](#priority)).
- A draft names each area either as the full label or as the name after the prefix, which the control loop adds. An area that is not a label of the target is dropped and named in the filing's log line, because an area decides nothing and the maintainer can add a label in one step, while creating labels would let a model's typo grow the target's label list.
- A new task with an [operator workflow](delivery.md#operator-workflows) gets the first configured user-facing label at creation. When a workflow becomes current later, WorkItem checks the issue and adds that label if none of the configured names is present. It refreshes membership after an uncertain write and before retrying. It records the journey requirement on observing a configured label on either issue or pull request. A role result alone cannot start a journey. With no mapping the workflow still goes to the issue, author, pull request and review, with no label or journey.
- The open pull request of a worked issue carries copies of its kind, bug and area labels, and shows its priority as described below. Tool-prefixed labels are never copied, since they carry distinct meanings on issues and pull requests. A copy removed by hand is put back on the next pass. The control loop records each copy before adding it, and when the issue drops the label it removes only its recorded copy. Labels the maintainer added to the pull request are left alone, with priority governed by [Priority](#priority).
- A marked change whose pull request lacks a user-facing label gets the first configured one there, after any [CI gate labels](target-repository.md#gates). This lets a target's hand release find the change even when only the issue was marked. The controller records the requirement before writing, checks membership on a repeat and leaves other labels alone. It never needs the copy to remember the requirement.

**Validated with the file.** The design and spike lists and the bug list each hold at least one label, since the control loop files design issues, spikes and defects. A label may appear in only one list, the labels that show a priority on a pull request included, and no listed label may begin with the area prefix, so every label has at most one meaning. The task, epic, user-facing and excluded lists may be empty.

| Label | Means | Added by | Removed by | The orchestrator reads it as |
| --- | --- | --- | --- | --- |
| A task label | A change to deliver | The maintainer; the control loop on a task it files that is not a defect; copied by the control loop to the issue's pull request | The maintainer; the control loop, its copy on the pull request, once the issue drops it | Nothing beyond the kind. Every issue that is not an epic, a design issue or a spike is a task, and a task is selected unless excluded |
| A design label | A decision to write into a design | The maintainer; the control loop on a design issue it files; copied by the control loop to the issue's pull request | The maintainer; the control loop, its copy on the pull request, once the issue drops it | Worked by the designer when [Design issues](#design-issues) selects it |
| A spike label | A question to investigate | The maintainer; the control loop on a spike that a spike's report asks for; copied by the control loop to the issue's pull request | The maintainer; the control loop, its copy on the pull request, once the issue drops it | Worked by the investigator when [Spikes](#spikes) selects it |
| An epic label | An epic: a deliverable whose issues are its sub-issues | The maintainer; the control loop on an issue of type Epic, when an epic label is configured; copied by the control loop to the issue's pull request | The control loop, from an issue of another type; the maintainer; the control loop, its copy on the pull request, once the issue drops it | Read once, to give an issue that has no type the type Epic. It decides nothing: the type does ([Epics](#epics)) |
| An area label | The part concerned | The maintainer; copied by the control loop from an issue to the issues it files for it; copied by the control loop to the issue's pull request | The maintainer; the control loop, its copy on the pull request, once the issue drops it | Not read |
| A priority label, on a pull request | The priority of the issue the pull request works | The control loop ([Priority](#priority)) | The control loop, when the issue's priority changes | Not read |
| A bug label | A defect in merged code | The maintainer; the control loop on an issue triage or diagnosis files for one; copied by the control loop to the issue's pull request | The maintainer; the control loop, its copy on the pull request, once the issue drops it | Compared with closed defects by intake, and counted by the measure of escaped defects. It is no kind |
| A user-facing label | A change to a user's workflow | The maintainer on either issue or pull request, filing on a new task, WorkItem on discovery and on the marked change's pull request | The maintainer | A journey is required. Only the store records its outcome |
| An excluded label | Work the target does not want seter to do | The maintainer | The maintainer | Unselected |
| `kindling/no-plan` | The issue goes to the implementer without a plan | The control loop, on a task draft its drafter marked `direct` and on every task draft of a design; the maintainer | The maintainer | Skips the Planner before the first implementer attempt, unless the risk label is also set ([delivery.md](delivery.md#which-issues-are-planned)) |
| `kindling/skip` | Keep the orchestrator off this issue | The maintainer only | The maintainer only | Never worked. An issue it blocks waits |
| `kindling/action-needed` | The maintainer must act before anything else happens | The control loop, on the issue and on its open pull request; the maintainer, as a hold on either | The maintainer only | Terminal: nothing is done with the issue while the issue, its open pull request or the pull request the recorded hold covers carries it |

A label the configuration does not name and that carries no tool prefix is not read.

| Considered | Outcome |
| --- | --- |
| A hold label that triage may remove | Rejected. One label then means both "triage has not looked yet" and "the maintainer must act", so the maintainer cannot filter on it, and a hold they applied by hand is removed by the control loop, as kindling's first hold label showed. |
| A state label per derived state (`blocked`, `in-review`, `triage`), as `katl-queue` keeps on pull requests | Rejected for issues. Each is a projection that costs a write per transition and can be stale between passes, and none is something the maintainer acts on. The status comment below carries the same information with its reason. The pull-request state labels arrive with the queue ([Moving katl-queue](#moving-katl-queue)). |
| No label: an Approval held only in the store or a comment | Rejected. The maintainer steers through GitHub, a label is the only thing they can filter the issue list by, and removing a label is the smallest act that says "continue". |
| One terminal label that only the maintainer removes | Chosen. |

How the labels that describe the work get their names:

| Considered | Outcome |
| --- | --- |
| Fixed names that every target adopts, such as this repository's, with katl relabelled once | Rejected. katl's 338 open issues use their own kind, priority and area labels, its contributors and tooling read them, and relabelling would put a migration step on every target for a choice that is only a name. |
| Kind from GitHub's issue type, as the epic's already is | Rejected. katl's issues have no type, so every one would need one, and a type is shared across the organisation's repositories while a design issue or a spike is a meaning of seter's. The epic keeps its type because sub-issues and GitHub's own views already rest on it. |
| An issue with no kind label left Unselected, or refused as malformed | Rejected. 21 of katl's open issues carry no kind and would never be worked until someone labelled them. A task is the common kind and the safe one to assume, because a task still gets a plan and review, while a decision or an investigation is what the maintainer marks. |
| A pattern per meaning, such as a regular expression | Rejected for kinds and defects, whose labels are few and fixed. Kept as a prefix for areas only. |
| Mark user-facing work by changed paths, as [Pull Request Labeler](https://github.com/actions/labeler#usage) can do | Rejected. A refactor and a change to what an operator sees can touch the same file. An issue label also reaches planning before a diff exists. |
| Lists of the target's labels for each meaning, and a task where none applies | Chosen. |

### Priority

How urgent an issue is comes from one place: a single-select issue field on GitHub, which the target names in the `[priority]` table of its configuration ([target-repository.md](target-repository.md#intake-and-queue-data)). **Decided**: priority is in the field and not in labels, and a pull request, which cannot carry the field, shows its issue's priority as a label that nothing reads (maintainer, 13 December 2026).

**What the target names.** `priority.field` is the field's name and `priority.options` lists its options, highest first. The first is **the top priority**, the one that holds a release's cut and goes first everywhere; the designs name the others by position, such as "the second priority". The order is the configuration's and not the field's, because the field belongs to the organisation: someone who reorders its options for another repository must not change what seter works first. Option names are compared as label names are, ignoring case.

**Reading it.** An issue's priority is the option its field holds. A single-select field holds one value, so an issue never has two priorities and no rule chooses between them. **An issue with no value has no priority**: it is ordered after every issue that has one ([States](#states), Order), and it counts as having no explicit priority where a rule asks for one ([Design issues](#design-issues)). The lowest option is still a priority and ranks above none. A priority is never read from a label, on an issue or on a pull request, so a target has no second form to keep in step with the first.

**A field that cannot be read is not an empty one.** If every issue seemed to have no priority, a release could be cut past an open issue at the top. The resync therefore reads the repository's issue fields with the target configuration. While no single-select field has the configured name, or that field lacks a configured option, no issue's priority is known: the Scope controller admits nothing new, the Release controller neither plans nor cuts, work in flight continues, and the fault is shown with the repository settings gaps ([target-repository.md](target-repository.md#repository-settings)). It clears at the first resync that finds the field whole. An option the configuration does not list stops nothing, because another repository of the organisation may need it: an issue that holds it counts as having no priority, and the option is shown as a gap.

**Writing it.** The control loop sets the field on an issue it files with a priority, and the Groomer may change it on such an issue. Setting the one value replaces the last, so there is nothing to remove. Both are set writes: the value is read first, and one that already holds the option is left alone.

- The create carries the value. GitHub can drop field values from a create without an error, so the value is read back with the issue's parent and links ([Filing an issue](#filing-an-issue)), and set on its own when the issue has none. Once it has been seen, filing never writes it again, so a value changed or cleared later stays as it was left.
- A single value is set with the call that adds to an issue's field values, never with the one that replaces them all, which would clear the organisation's other fields on the issue.

**Who set it.** The Groomer changes a priority only where the App set the one that is there. Just before such a change the control loop reads the issue from GitHub, and all three of these must hold:

1. the App filed the issue;
2. the value, or its absence, is what the store records as the App's last write to the field on that issue;
3. the issue's latest timeline event for the field, where it has one, names the App as its actor.

Otherwise the priority is the maintainer's and stays. Any account but the App counts as the maintainer here, and so does a write whose record a restore lost. The record and the event are both asked because each misses a case: a field with restricted visibility may hide its timeline events from the App, and the record alone cannot see a maintainer who changed the value and then changed it back.

**How a change arrives.** GitHub sends the `issues` event with the action `field_added` when a value is set or changed and `field_removed` when it is cleared. Like any delivery it only wakes the control loop, which reads the issue again. The resync reads every issue's field values with its labels. Whether GitHub moves an issue's update time when a field changes is not established and need not be: where it does not, a change whose delivery was lost is seen by the hourly read of every open issue ([deployment.md](deployment.md#transport-and-routes)).

**The permission.** The orchestrator App needs Issues read and write, which it already holds. It needs no organisation permission: that one covers the endpoints that define fields, and the control plane finds the field through the repository.

This much is from GitHub's [REST](https://docs.github.com/en/rest/issues/issue-field-values), [permission](https://docs.github.com/en/rest/authentication/permissions-required-for-github-apps) and [webhook](https://docs.github.com/en/webhooks/webhook-events-and-payloads) documentation and its public GraphQL schema, read on 13 December 2026. No App token has been used to read or set the field, and GitHub's documentation does not say whether an App counts among those who see a field of restricted visibility. A field the App cannot see is the fault described above, and a maintainer clears it by making the field public.

**On a pull request.** `priority.pull_request_labels`, when set, gives one label for each option, in the same order. The pull request of a WorkItem then carries the label of its issue's own priority, not the effective one, and no other label of the list; for an issue with no priority it carries none. The WorkItem controller compares the labels on each pass and writes only a difference, so the label follows the issue, and one changed by hand is put back. It is display: no code reads a priority from it, and changing a priority means changing the issue. While the configured field cannot be read, the controller leaves the labels as they are. Without the key, the controller makes no priority label writes.

| Considered | Outcome |
| --- | --- |
| Priority labels, listed highest first | Rejected. An issue can carry several and the highest then wins unnoticed: on 13 December 2026 six issues of this repository that the maintainer had moved down a step still ranked at the top. |
| Let each target choose labels or the field | Rejected. Every reader, writer and rule above would need both forms, for one target whose organisation has the field. |
| Read the field, and the labels where it is empty | Rejected. An issue whose priority was cleared would take one from a label nobody maintains. Labels are copied to the field once, before seter starts ([katl-migration.md](../katl-migration.md#moving-priorities-to-the-field)). |
| Take the options and their order from the field itself | Rejected. An edit to an organisation-wide field would change what is worked first with no reviewed change, and the result schemas that offer a priority could not be checked from the configuration. |
| The field, with its options named in order by the target | Chosen. |

## States

An issue's state is derived on every pass from GitHub and the issue's history in the store, and is never stored itself. The first row that applies decides.

| State | Derived from | What the orchestrator does |
| --- | --- | --- |
| Done | The issue is closed | Nothing |
| Unselected | It carries an excluded label or `kindling/skip`, it is a design issue or spike that no route selects ([Design issues](#design-issues), [Spikes](#spikes)), or its text is not admitted | Maintains only mirrored labels on its open pull request if its text is admitted, it carries no excluded label or `kindling/skip`, and neither it nor the pull request is held |
| Action needed | It, its open pull request or the pull request its recorded hold covers carries `kindling/action-needed` | Waits for the maintainer: no attempt, no rebase, no merge, no label, link or comment. The writes allowed are finishing the escalation the control loop recorded, up to the history entry that records the hold, and clearing the temporary marker of a refused split |
| Escalating | A hold is due under [Diagnosis](#diagnosis) or a direct hold rule, and the hold is not yet recorded | Posts the statement, adds the label, records the hold |
| Judging a requirement | A delegated conflict awaits its answer or disposition | Obtains and applies [one judgment](#the-maintainer-need) |
| Diagnosing | An eligible stop has no disposition yet | Obtains and applies [one diagnosis](#diagnosis) |
| Waiting on a fix | A diagnosis deferred a step, including filing after merge | Checks the recorded blockers or the [running build](#waiting-for-a-fix-to-seter) before resuming the step |
| Assessing closure | Triage recommends closing a stopped issue | Runs a read-only designer and records its assessment before applying any transfers |
| Transferring work | The designer confirms the issue should close | Verifies the account and transfers, disposes of the recorded pull request, and closes the source as not planned |
| Filing | A task or design issue whose pull request merged | Files the drafts in force (a design's, or the follow-ups of the implementer and the fixer), reads them back, then closes the issue, also when there are none ([Design issues](#design-issues), [Filing an issue](#filing-an-issue)) |
| Parent | Its type is Epic, it has a sub-issue, open or closed, and it is not held | Waits for filing and moves to finish and every direct sub-issue to close ([Sub-issues](#sub-issues)) |
| Epic | Its type is Epic, it has no sub-issue and it is not held | Nothing; it stays open ([Epics](#epics)) |
| Carrying out | The issue has a named prerequisite to check or a triage decision to apply, including a `split` or [reviewed replacement](#replacing-a-reviewed-delivery) | Files or finds the blocker, links it, applies a replan decision, records a retry or transfers the work and closes the source |
| Grooming | It is an open spike and its report has merged. The report counts until its grooming hold is released or another investigation is granted after the merge | Files the report's follow-ups, moves the spike's dependants onto them and closes the spike ([Spikes](#spikes)) |
| Waiting | GitHub records an open issue as blocking it, or it is in a dependency cycle | Nothing; the status comment names what it waits for |
| Rescoping | The [issue ceiling](budget.md#the-issue-ceiling) bars the next ordinary attempt | [Resolve the stop once](#rescoping-at-the-ceiling) before planning or triaging again |
| Triage | The last entry of the issue's history is a stop that triage may decide | Runs the triager |
| Working | None of the above | The delivery steps in [delivery.md](delivery.md#delivery-loop) include planning, implementation, checks, review, repair and merging |

```mermaid
stateDiagram-v2
  [*] --> Unselected
  Unselected --> Working: selected
  Working --> Waiting: open blocker or named prerequisite linked
  Waiting --> Working: blockers closed
  Working --> Triage: stop
  Triage --> Waiting: blocker linked
  Triage --> Working: retry or replan
  Triage --> AssessingClosure: close_issue
  AssessingClosure --> Triage: issue stands
  AssessingClosure --> TransferringWork: close confirmed
  AssessingClosure --> ActionNeeded: assessment unresolved
  TransferringWork --> Done: verified closure
  TransferringWork --> ActionNeeded: transfer refused
  Triage --> ActionNeeded: maintainer
  Triage --> Diagnosing: unresolved
  Working --> Diagnosing: result refused
  Filing --> Diagnosing: refusal before writes
  Diagnosing --> WaitingOnFix: deferred
  Diagnosing --> Working: guided retry
  WaitingOnFix --> Working: fix available
  WaitingOnFix --> Filing: resume original batch
  Diagnosing --> ActionNeeded: no safe continuation
  Working --> JudgingRequirement: delegated requirement need
  JudgingRequirement --> Working: decided
  JudgingRequirement --> Triage: design needed
  JudgingRequirement --> ActionNeeded: refused or unavailable
  Working --> ActionNeeded: reserved need
  ActionNeeded --> Working: label removed
  Working --> Filing: a task or design pull request merged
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
| Working to Waiting | The maintainer, by adding a blocked-by link. The control loop, by linking a named prerequisite, carrying out a triage decision or grooming a spike | The link and, when the control loop made it, a `linked`, `deferred`, `replanned` or `groomed` history entry |
| Triage to Working | The control loop, after applying a replan decision with no open blocker | The `replanned` history entry and the rewritten issue body |
| Waiting to Working | Whoever closes the blocker: a merge by the control loop, the control loop closing a groomed spike, or the maintainer | The blocker's closed state |
| Working to Triage | The control loop, when a stop needs triage or a limit is reached | The attempt's history entry with its need and any link refusal |
| Triage to Assessing closure | The control loop, when triage recommends closure | The triage decision and the source scope and pull request it saw |
| Assessing closure to Triage or Transferring work | The control loop, according to the designer's assessment | The assessment and its history entry |
| Transferring work to Done | The control loop, after verifying the transfers and pull request disposal | The record of moved requirements, the closing comment and the issue closed as not planned |
| Into and out of Judging a requirement | WorkItem, for a delegated stop and then its disposition | The stop, grant, answer and application keyed by the stopped attempt |
| Into Diagnosing | WorkItem, before raising an eligible hold | The stop and proposed statement, then the grant and its result in the store |
| Diagnosing to Waiting on a fix | WorkItem, on a checked deferral | A `deferred` entry with the standing issues or the seter fault and its fix reference when known |
| Diagnosing or Waiting on a fix to Working or Filing | WorkItem, when the recorded remedy applies | The replacement grant or batch revalidation keyed by the diagnosis |
| Into Action needed | The control loop, on a direct hold or when diagnosis leaves no continuation, or the maintainer by adding the label | A statement comment for a controller hold, the label and an `escalated` entry. With an open pull request a controller hold also has a pointer and the label there ([On the pull request](#on-the-pull-request)) |
| Out of Action needed | The maintainer only, by removing the label from the issue, its open pull request and the pull request the hold covers | A `released` history entry the control loop writes when it next sees none of them carrying the label |
| Filing to Done | The control loop, once every draft is filed and read back | A closing comment listing what stands for each draft, and the issue closed as completed |
| Parent to Done | The control loop, once membership is settled and every direct sub-issue is closed | A closing comment listing the sub-issues, and the issue closed as completed |
| Working to Grooming | The control loop, by merging a spike's report | The merged pull request, which names the spike without closing it |
| Grooming to Done | The control loop, once every dependant waits on what the report says it needs | A `groomed` history entry, a closing comment and the closed issue |

**GitHub dependencies** record what an issue waits for. The control loop adds blocked-by links for named prerequisites, unblock decisions and spike grooming. It removes a link when a replacement transfers a wait or an unblock decision releases a dependant ([Triage](#triage)). The control loop records the blockers it linked for a stop or a deferral in the store. A dependant release settles that record too. The issue waits while any of those blockers is open, even when GitHub's dependency read does not yet show the link. Before writing a set of named prerequisites or blockers from an `existing` decision, the control loop walks every new blocker's open dependencies. If any link would close a cycle, it refuses the whole set.

On every resync the control loop also looks for cycles among open issues. In each strongly connected component containing a cycle, every member waits for another member or itself, so none can become ready on its own. The lowest-numbered selected member, if any, represents the component for [Action needed](#action-needed).

**Order.** When more issues are ready than can be worked at once, they are taken in the work order of [control-plane.md](control-plane.md#the-work-order). Without a release configured it is the rank order. An issue's effective priority is the highest of its own priority and those of the open issues that wait on it, directly or through other issues. An issue at the top effective priority comes first; then an issue whose work has started before one whose work has not; then by effective priority, highest first, an issue with none after any with one; then by the number of open selected issues that wait on it, directly or through other issues; then the lower issue number.

**The issue's history** is kept in the store ([control-plane.md](control-plane.md#state-in-the-store)). It records each attempt charged to the issue with a typed outcome, and the control loop's own entries: `triaged`, `diagnosed`, `deferred`, `replanned`, `escalated`, `released`, `groomed` and a counter reset. The full text of a need stays with its attempt. The status comment shows each attempt as a row of its attempts table, with the outcome as a fixed word and, for a stop, the kind of need and a link to the comment that states it, and no prose in a cell, which is what cut the question on #70 ([control-plane.md](control-plane.md#what-github-shows)). Nothing reads the table back.

## Sub-issues

Only an epic is a parent. A sub-issue link under an epic says what a deliverable consists of. Under any other issue it records follow-up work, as katl's `AGENTS.md` uses it: the issue keeps its own scope and acceptance criteria, and the sub-issue is further work found while doing it or left for later. Of katl's 35 open issues with sub-issues when this was decided, 26 carried their own acceptance criteria; treating every issue with a sub-issue as a parent would have skipped their work and then closed them when their follow-ups closed.

A sub-issue link never says what order work is done in. Blocked-by links say the order, and the two stay apart: no issue is blocked by its sub-issues, and a sub-issue is not blocked by its parent.

**An issue with follow-ups is worked as any issue is.** An issue that is not an epic and has sub-issues is selected by its own labels and moves through the states above as an issue without them does. Its open sub-issues do not make it wait, and their closing neither closes it nor escalates it, whatever their close reasons: it closes when its own pull request merges and its drafts are filed, or when the maintainer or a closure closes it. A follow-up that needs the issue's work first is linked as blocked by it, and one the issue needs first is linked as blocking it; such a link is made as any blocked-by link is, and the sub-issue link adds nothing to it. The brief of such an issue lists its sub-issues and their states among its linked work, so that the author leaves their work to them. An acceptance criterion of the issue that a sub-issue now carries is settled as any criterion the author cannot meet is: the attempt stops, and triage replans the issue or recommends its [closure](#obsolete-issues) with the criterion moved. A follow-up stays open under its issue after the issue closes and is worked by its own labels.

This keeps the rule that decides what is worked to one fact the control loop already reads, the issue type, and needs no reading of an issue's body to tell a parent with criteria from one without. The alternative of making an issue with follow-ups wait for them was rejected: katl files follow-ups for work that comes after the issue's own, so the issue would wait on work that in turn waits on it.

**A parent is never worked.** An epic with a sub-issue, open or closed, gets no planner, implementer or designer, whatever its labels. A hold on a parent is recorded and released like any other, and a held parent is left alone. Its sub-issues are the work.

**Decided.** An epic with sub-issues closes when all its direct sub-issues are closed. Every close reason counts, including duplicate and not planned. The account for an [obsolete issue](#obsolete-issues) controls its own closure. Its destinations outside the epic add no further wait to the epic. A task's follow-ups likewise count only if made direct members. An epic's own blockers hold work under it, but cannot prevent closure once all its parts have closed.

**Close last.** An issue stays open through every filing or transfer it causes. This includes a merged pull request's follow-ups, a design's drafts, spike grooming and the transfers before closing an obsolete issue. Keep newly filed work out of scheduling until its placement and links are verified. Verify any replacement dependencies before closing the source or releasing its dependants. This ordering alone protects an epic while its last open child files siblings. It cannot protect a different epic named in the same batch.

**Order membership changes with closure.** Before the first write, filing records the home issue (the issue being worked) and all affected epics with the batch in the store. Include the default and explicitly named destinations and any open epic standing for a matched draft. Extend the record to both parents before a move. A new epic is covered by its draft key from creation, then by its number. Before closing, the controller reserves the issue in the store. This claim succeeds only if no filing is pending there and excludes new filings until released. A later filing waits for a claimed close to settle and checks that the destination is still open before proceeding. No transaction stays open across a GitHub call or an attempt. A restart resumes the recorded operation.

Keep the registration through read-back, including while a [split](#splitting-a-full-epic) or its interrupted writes are pending. Once read-back confirms the batch, clear its registration and requeue the affected epics. The home issue can then be claimed for closure. A final refusal releases the registration only after any partial moves are resolved. Drafts created by a refused batch stay out of scheduling while the hold it raised stands and are scheduled as ordinary issues once the refusal is final, without the refused links, which the maintainer completes by hand. A refusal never counts as a successful filing.

**Closing an epic.** Check the current membership and each child's state afresh under the close claim, even after a restart. If the epic is held, the list is incomplete or empty, or a child is open, give up the claim and wait. Otherwise publish or update the list under the epic's `closing` marker, close as completed and confirm the state. A repeat finds the comment by key and reads the state before writing. Release the claim once closure is confirmed. Requeue its parent so nested epics close from the bottom up. Ordering the writes avoids a gap in which a dependant could start. A later manual addition to a closed epic is reported, preserving the maintainer's decision to close it.

**Inherited blockers.** A parent's open blockers hold each of its sub-issues, through every level, and an issue blocked by a parent waits until the parent closes. A selected issue's waiting counts its own open blockers and those of every open parent among its ancestors. The walk up follows sub-issue links through any issue, so a follow-up of a task under an epic is held by the epic's blockers, while the task's own blockers do not hold its follow-ups. A sub-issue's place in the slot order counts what waits on its parent: the parent counts as waiting on each of its open sub-issues, so whatever waits on the parent counts as waiting on them too. An issue that is not a parent counts as waiting on none of its sub-issues.

**What joins the list.** Sub-issues are selected by their own labels, as any issue is. A parent that blocks a selected issue joins the list, as a design issue does, and so does an open parent among the ancestors of a selected issue, so that each is reconciled and closed. Keep that parent on the list through closure, even after its last selected child disappears from the open list. Filing also registers the epics it creates for reconciliation, including groups of already closed children. An ordinary issue never joins for having sub-issues. Admission still applies. Leave skipped and untrusted parents alone. A parent that never joined by any of these routes is the maintainer's own. An issue blocked by a parent that waits on a sub-issue the control loop will never work, because it is excluded, unselected or not admitted, is shown with that sub-issue as the reason it waits.

**Status.** `seter status` lists each open parent that the control loop reconciles, with how many of its sub-issues are closed as its reason.

**Creating.** Filing adds only missing links. Drafts default to siblings when the source's direct parent is an open epic. Links under ordinary issues are the maintainer's.

**An issue that becomes a parent after work started.** When an issue being worked becomes an epic, a running job finishes and no further step is taken. An open pull request on its branch is left for the maintainer to close. An issue that gains a sub-issue without becoming an epic is not a parent, and its work goes on.

## Epics

An epic groups the issues of one deliverable as its sub-issues.

**The type is the authority.** An issue of type Epic gets the first epic label ([Labels](#labels)) and loses any label of another kind. An issue that carries an epic label and has no type gets the type Epic, once, and the type is checked in GitHub's answer because GitHub drops a type it will not set without an error; a missing type is logged as an error naming the access, push access, that the App needs. After that the type decides: an epic label on an issue of another type is removed. When the configuration names no epic label, the pass writes no label and only reads the type, so an issue of type Epic keeps the target's labels. The control loop never reads the label to decide anything, so an issue that only carries the label is not an epic, for filing or anything else, until the next pass gives it the type. Each write is decided from a fresh listing of the open issues and skipped when the issue already matches, so a repeated pass writes nothing. The pass covers the issues that trusted accounts filed and that do not carry `kindling/skip`, whatever their other labels, because an epic is never selected for work.

**An epic is never worked.** It gets no planner, implementer or designer, whatever its labels, and also when it has no sub-issues. An epic with sub-issues is a parent and closes as [Sub-issues](#sub-issues) says; an epic with none stays open.

**Decided.** The designer plans against the observable outcome in the epic's body (`**Done when:**` here, the target's required section elsewhere). There is no acceptance task or judgment of that outcome at closure. Existing acceptance tasks close as not planned. If a gap comes to light later it is filed as its own issue. Each change still has its own criteria, checks and review.

GitHub allows [100 direct sub-issues per parent and eight levels of nesting](https://docs.github.com/en/issues/tracking-your-work-with-issues/using-issues/adding-sub-issues). Closed children still occupy places. Roles that draft work are told to count open and closed children together, keep each epic within 100 and group larger deliverables into child epics while there is room. Only explicit prerequisites need dependency links. Duplicating membership as dependencies would spend a second limited set of links on the same information.

**Reported, not repaired.** `seter status` and the log name each of these cases, and the control loop changes no link, type, label or state of the issues concerned:

- an open epic with an open pull request of the control loop's;
- an epic closed while a sub-issue is open;
- an open epic without its required outcome section.

The log names a case once, when it first appears.

**Status.** `seter status` groups open issues by their nearest open epic ancestor, so a task under a sub-parent still groups under its epic. Each open epic is a heading, with ` (empty)` when it has no sub-issues, and issues under no epic follow. The reported cases follow the table.

### Splitting a full epic

**Decided.** When another child will not fit, the control loop asks an agent to group work into child epics. Reaching 100 is no cause for Action needed. Grouping by issue number alone would separate work that belongs together.

1. **Pause the filing.** Save the pending placement and the resolved parents and issue numbers of the batch. Allow one filing at a time to place children at this epic. Finish placements at one epic before reserving another. Other filings register their interest and requeue, then count again. An already attached child needs no place. The 100th fits.
2. **Ask the Designer.** WorkItem schedules one bounded, read-only Designer attempt against the filing's home issue, keyed to the source, pending draft key and full epic. Save the request before dispatch and reuse the recorded result on replay. The caller requeues while the attempt runs. The epic gets no delivery attempt. Give the Designer the epic's outcome, the pending work, the number of places needed and each direct child's number, state, admitted title and eligibility to move. The result is a nonempty list of groups within the draft cap. Each has a stable key and title (Line), a body with the required outcome section (Prose) and a list of direct children to move there (Issue references). Unlisted children stay. No draft of new work or change to an issue's scope is allowed.
3. **Check and save.** Require unique keys and disjoint groups of at least two admitted, movable children apiece. Count closed issues too. Only local direct children still under this epic may move. Leave the home issue and any held, skipped or excluded issue in place. Check cycles and nesting depth including each moved subtree. Each group must fit. Require at least one free place for the pending child after charging one place per new epic. For example, moving twelve children into two groups frees ten places. Before any split write, save the validated plan with the request, including old and intended parents.
4. **Make space before using it.** Create each group as an unattached Epic through [intake](#filing-an-issue), keyed by the split and group key. These groups are distinct by construction, so skip similarity matching. Verify the type. Move that group's children first, then attach the group to the original epic. Attaching it first would itself require a 101st place. Until attachment is confirmed, use the saved plan to retain the original ancestry for scheduling and inherited blockers. The move changes only membership, preserving numbers, states, milestones and dependencies.
5. **Observe each move.** Read the child's parent. If the intended parent is already there, checkpoint the move without writing. Only a fresh observation of the recorded old parent permits [replacing the parent](https://docs.github.com/en/rest/issues/sub-issues#add-sub-issue) with `replace_parent`. Use ordinary add for an unattached new epic. After each write, including a lost response, read back the parent before advancing. Recover creates by their filing keys. A restart continues the saved plan, even if the first move freed a place in the original epic.
6. **Resume the same filing.** Verify both sides of the new hierarchy, then give the freed places to the waiting batch first. A further split requires progress to another pending child. Reconcile the new epics even if every child moved into one was closed.

If the snapshot changed before any split write, use the current list and proceed without a split if there is room. If still full, revalidate the plan against the current membership. An unexpected parent during application stops the move. Do not overwrite a third parent. GitHub does not check the expected old parent on replacement, so a manual move racing the last write can still require operator repair. A failed attempt, a plan still invalid after the normal repair turn, an impossible move such as exceeding the nesting limit, or a conflicting edit is a [filing refusal](#filing-an-issue). Record what was applied and what remains. Keep unfinished moves visible and the affected epics open until the hierarchy is verified or the conflict resolved. Releasing a hold resumes from the checkpoints. A second refusal for the same placement ends the operation under the usual refusal rule.

When a filing can no longer run, archive its unapplied split. For a partly applied split, the next filing that needs the epic finishes the saved plan and verifies the hierarchy before placing its own children. If recovery is refused, the waiting filing follows the filing refusal path with a reason naming the split's home issue and epic. When it reaches Action needed, the maintainer can repair the hierarchy and remove `kindling/action-needed` from the issue carrying the hold to retry.

## Why an attempt stops

Every role that can fail to finish returns `stopped` with a need in place of `blocked` and a question. The need is a field of the result, composed of the types in [delivery.md](delivery.md#what-a-result-may-cause): a Choice of kind, a Line that names what is missing, Prose for what cannot proceed and what was tried and Prose for why the attempt cannot provide it, and an Issue reference when the agent knows the issue that provides it. The two Prose fields are not asked of a `handover` or an `environment` need, which carry their own. The group is declared once, as `need` in [roles/common.md](../../roles/common.md) ([roles.md](roles.md#the-format)).

| Need | The agent means | Also carries | Handled by | Model call |
| --- | --- | --- | --- | --- |
| `environment` | A tool the change needs is not in the development shell, and the turn has added it to the shell's declaration | A list of command names, each a Line | The runner reloads the shell and resumes the same session. No check runs, nothing is committed and no round is spent | None |
| `handover` | Its own build, test and fix loop is not converging, or the task is more than one attempt can finish | Prose for what it tried, the state of the worktree and what it concluded, and a Choice of what it suggests ([delivery.md](delivery.md#handing-over)) | By rule: a fresh session, the next profile, or triage. The worktree is kept for whichever follows | None, unless it reaches triage |
| `prerequisite` | Another change must land first | The open issue in `issue` if known. For several, put the first in `issue` and list them all in a summary beginning `Blocked by #N, #M:` | Link open prerequisites and wait. Use triage when code cannot link them | None when linked. Triager on the triage path |
| `design` | A decision the designs leave open must be made first | | Triage | Triager |
| `maintainer` | A choice or action beyond this attempt | Category, steps and scope for a requirement | [The maintainer need](#the-maintainer-need) | Requirement judge for a delegated conflict only |

A Planner or implementer that finds the Done-when already met on the default branch returns `met` as a completion outcome, with an account and references to commits on that branch or paths in its tree. The control loop checks each reference and closes the issue with the account and references in a comment, without a further model call. A result the control loop cannot check, or one returned while a pull request is open, goes to triage.

The control loop checks all names on a stopped attempt and links the open issues before waiting for them to close. It skips closed issues. A missing number, a pull request, a dependency cycle or the absence of an open issue sends the stop to triage with the reason. A maintainer release also links named prerequisites that are still open and missing from the issue's blockers. If all names have closed, the issue continues. The resolver and the fixer can each introduce at most the configured attempt limit's worth of waits between releases. At that limit, or if a mechanical stop's links are refused, the normal conflict or CI path continues. A stopped nit edit or closure assessment follows its own path.

An exhausted attempt or review limit, including reviews that do not converge, is a further cause, raised by the control loop and not by an agent, and it goes to triage. A turn that a runtime, spend or compaction limit stops is treated as a `handover` whose text the control loop obtains or builds ([delivery.md](delivery.md#handing-over)).

### The environment need

**Decided.** An attempt that writes a change has the network ([delivery.md](delivery.md#equipped-attempts)), so it fetches a module itself, with the repository's own tool, inside its turn. What it cannot do inside a turn is use a tool the development shell does not provide, because the environment is a function of the commit (principle 9) and the shell is evaluated between turns. The `environment` need is what remains for that case, and it is all that remains of an earlier proposal in which the control loop fetched everything an agent listed.

The turn adds the package to `flake.nix`, lists the command names it expects, and ends with the need. The [runner](runner.md#adding-a-tool-or-a-dependency) still holds the worktree and session, so it handles the need between turns of the same attempt. It evaluates the shell the worktree now declares, validates each command name before looking it up on that shell's `PATH`, and resumes the session with a report that names each command as provided or missing. Where the harness cannot resume, the same worktree goes to a fresh session with the report. No check runs, nothing is committed and no round is spent.

An attempt gets a small number of reloads (two by default). When they are spent and a name is still missing, the runner ends the attempt as `stopped` with a `prerequisite` need composed from the list and the last report. A further `environment` need after the reloads are spent ends the attempt the same way, with the requested names reported as unverified. The WorkItem controller routes that stop to [triage](#triage).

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

### The maintainer need

A stopping attempt names one category and supplies the full [statement](#action-needed), including concrete steps. For a choice, cite the conflicting texts and their sources, the evidence, the options with their costs and a recommendation. Distinguish changing a requirement from choosing a mechanism where the designs leave one open. The latter is a `design` need.

| Category | Who can settle it |
| --- | --- |
| `access` | The maintainer controls credentials, permissions and admission of otherwise untrusted text. |
| `spend` | Only the maintainer can extend the authorised budget. |
| `outside` | The necessary action lies outside the repository and the authority delegated to the controller. |
| `installation` | The operator controls the running installation. Changing a checkout cannot supply it. |
| `requirement` | The [Requirement judge](roles.md#the-requirement-judge) can settle a conflict in an issue, including its acceptance criteria, or a design, even where the maintainer stated the requirement. The maintainer retains the north star, explicit reservations and the other [limits on authority](releases.md#the-escalation-set). |

**Routing.** For `requirement`, the need also carries a Choice `scope`. Use `local` for a reversible choice within those bounds and `reserved` for everything else, including mixed or uncertain authority. Only a validated `maintainer` need with category `requirement` and scope `local` from an ordinary WorkItem author stop goes to the judge. This includes planning, implementation, debugging, design and investigation. All other maintainer needs, malformed stops, and final `maintainer` answers from triage or diagnosis go straight to Action needed. No routing by words in the statement. A missing scope grants nothing. When the maintainer releases an older hold for an unscoped requirement need, include that saved need in the fresh author brief. If still blocked, the author must restate it with scope under the current rules. Never infer delegation from label removal. Special paths such as closure, mechanical repairs, Approvals and existing holds keep their own rules.

For example, deciding how to preserve admission across a controller rewrite can change a design. The answer cannot itself admit a body, make an account trusted or waive an admission check. A proposed mechanism takes effect only through the ordinary change process. Equally, a decision about a katl installation requirement supplies no evidence for an image build, either kernel's VM tests, a hands-on journey, risky review, queue entry or release.

**Bound.** Keep the issue and any open pull request out of further delivery and merge while deciding. Record the grant against the stopped attempt before dispatch. Allow one judgment per stop and at most one per issue between maintainer releases, including failed grants. This bounds a repeated conflict even when a fresh author describes it differently. Charge the attempt to that issue and profile like other work, with its own count, no triage or diagnosis debit and no credit for the stopped attempt. Start only below the [issue ceiling](budget.md#the-issue-ceiling) with an ordinary attempt left for the interrupted job. If unavailable, keep the original hold path with the limit stated. Check spend again before the next grant. No answer renews attempts, bypasses a cap or releases a hold.

**Applying the answer.** Record the outcome before acting. Key both answer and disposition by the stop, so a restart can finish applying a recorded answer once and a late result cannot replace it. Recheck admission, issue body revision, admitted human comments and open pull request identity and head against the brief before application. Bind the judgment to the checkout revision. If the base advanced, the author checks that the cited requirements still hold before using the answer and stops again if they changed. Discard a superseded stop. For changed inputs to a still live stop, withhold the answer and raise the original hold with the difference when admitted. Respect a manual hold first.

- `decide` settles the stop and resumes the interrupted job in a fresh attempt with the existing plan, work, findings and pull request. The recorded replacement governs the cited clause in subsequent briefs for this work, including planning, checks of scope and review. Keep the original issue visible alongside it. Do not rewrite the issue to convey the decision, since that could itself withdraw admission. The author updates any contradicted design in the same change and covers the revised behaviour in its evidence. If the job cannot carry the change within its allowed paths, use `design` instead.
- `design` routes the same stop as a design need with the question and evidence through ordinary [triage](#triage), including its limits. It cannot file work or change a requirement on its own.
- `refuse` raises Action needed with the original conflict, the reason no authorised choice was possible and the precise remaining action. Failure, timeout or an unusable answer leaves the original need in force with that failure stated. No second judge or diagnosis of that hold.

**Record and reversal.** WorkItem history (the ledger in Kindling) keeps the need, input revisions, attempt, profile, answer, alternatives and disposition. Post one neutralised issue comment per decision using the stop marker and [repeat rules](control-plane.md#repeated-github-writes). Include the old and new words, sources, reason and rejected options for a choice. Link it from the pull request and give the same account from history to the author and reviewers. Review checks the revised criterion and corresponding design diff under the ordinary review rules. A design-only change keeps its usual publication path. The comment gives subscribers notice without an approval request. Never derive the decision from that display.

Before merge the maintainer can hold the issue or pull request, give replacement direction in an admitted issue comment and release the hold. On release treat a new or edited admitted issue comment by a trusted human during the hold as superseding the choice. Keep the old decision as history, put the comment ahead of it in the next brief and require fresh delivery and the usual checks before merge. Code need not interpret the comment. Without such a comment the choice stands. After merge a correcting issue and change supersede it through normal delivery. Keeping superseded reasoning follows [Nygard's decision records](https://cognitect.com/blog/2011/11/15/documenting-architecture-decisions).

For each category report released controller holds with no new or edited admitted human issue comment or issue body change over all released controller holds in that category. Count the issue and pull request together once. This measures apparent label-only answers, since an external fix may be invisible. Show pending holds separately and judge grants by outcome, cost and subsequent reversals alongside them. A decision without a hold enters neither side of the release fraction.

**Alternatives.** Escalating every conflict leaves a worked choice waiting for the maintainer. Letting the author waive a requirement rewards the easiest fix. Letting a general triager revisit any escalation risks repeated attempts at missing access or unauthorised spend. A separate design pull request for every answer separates a changed contract from the code that must honour it. Reserve that route for work requiring design of its own.

## Triage

The triager is one bounded attempt that decides what unblocks a stopped issue. It reads the repository read-only and changes nothing. It is a kind of Decision ([roles.md](roles.md)).

Linking named prerequisites spends no triage or diagnosis allowance and works at the generation bound. It grants no attempts and preserves the history used to count attempts and review rounds. The control loop records a refusal so it can proceed without retrying those links. When a refusal reaches triage, the brief includes the reason. When ordinary triage is unavailable, final triage may link `existing` work or ask for the `maintainer`. In seter it may also return `unresolved` for diagnosis. Kindling omits `unresolved`. Both controllers may also offer a [split at generation two](#chains-of-filed-work). After four final `existing` decisions between releases, including refused decisions, only `maintainer` is available. If a released hold at the generation bound cannot be linked, the issue resumes its work without another final triage. When a recorded prerequisite merges into the default branch and closes, its incorporation into a kept, rejected pull request before work resumes follows [Rebases](delivery.md#rebases), with the exception for spikes described there.

**Brief.** The triager gets the issue and its admitted comments, the typed need, every handover since the issue was last released, the last check report, the latest review and its findings, the plan in force if there is one, the number and head of any open pull request, one line per attempt in the issue's history, and the admitted open issues that the scorer ranks nearest to the need, each with its number, title and first paragraph.

The brief also lists the current state of direct blockers, dependants, outbound references, backlinks and linked pull requests. GitHub-rendered links establish outbound references. Admission controls which prose reaches the attempt. Before deciding what unblocks the issue, the triager checks whether it still holds against those links, a tracker search and the current default branch.

**Decisions.** The result is a Choice with the fields the choice requires.

| Action | Means | The control loop then |
| --- | --- | --- |
| `retry` | Nothing blocks the issue, or what did is fixed. Carries guidance for the next attempt | Grants one attempt, with the guidance in its brief |
| `existing` | Open issues provide what is needed. Names the dependants to release | Releases those dependants, then links each issue as a blocker, after the cycle check |
| `task` | A separate prerequisite change must land first. Carries a draft and guidance for when that work is complete | Files it through [intake](#filing-an-issue), links it, and puts the guidance in the next brief |
| `design` | A decision must be made first, and it can be made within the north star. Carries a draft | Files a design issue through intake and links it |
| `change` | The plan's approach still holds, with a stated change. Carries guidance describing that change | Rewrites the issue and asks the planner to revise the identified plan with the guidance and the latest review of the recorded pull request |
| `redo` | The approach or the issue text needs replacing and the work still matters. Carries guidance explaining what should replace it | Rewrites the issue and asks for a fresh plan using the reason and guidance |
| `split` | Two ordered deliveries cover the issue. Carries both task drafts, the scope account and any dependants needing only the first | [Files both tasks](#splitting-an-issue), transfers the waits and closes the source |
| `close_issue` | The issue should close. Carries a reason and evidence | Records the source scope and the owned open pull request and head shown to triage, then asks the designer to account for the work |
| `maintainer` | Only the maintainer can resolve it. Carries the category and the statement | Makes the issue Action needed |
| `unresolved` | No offered remedy fits and the triager cannot identify a need for authority. Carries the reason and evidence | Sends the stop to [diagnosis](#diagnosis) |

**Releasing dependants.** An `existing` decision names dependants whose need has already merged, and their links are removed before the new blockers are checked for cycles. Only an open issue that GitHub records as waiting on the source is released. A repeat finds the dependants still to release by their links.

The replan decisions `change` and `redo` apply to implementer issues. A `change` requires a readable plan in force. Both require a reason, guidance and a complete replacement issue body. The control loop edits the issue in place, preserving its origin marker, and the previous body stays in GitHub's edit history. Earlier plan and review comments stay readable.

When the triager sees an open pull request, a replan decision must say `keep` or `close`. With `keep`, the author applies the new plan to that pull request and a fresh review cycle begins. With `close`, the control loop posts the reason, closes the recorded pull request and deletes its branch if the ref still points at the recorded head. The next author starts from the default branch. Without an open pull request the disposition is empty. A changed pull request or head, a replacement ref where deletion was requested, or an open pull request based on the branch requires the maintainer to resolve the changed target.

The store records the decision, the identity of the old plan and the recorded pull request and head. It records completion once the issue edit and pull request disposition are visible.

Each task in a replacement and each `task` or `design` result also says whether the issue fixes a defect in merged code, and whether that defect fails a check on the default branch or the checks of several pull requests. The filed issue's body states the root cause or what is needed to find it. When the root cause lies in a merged pull request, the result names that pull request, and the filed issue's body names it on a line of its own, which the measure of escaped defects by approving profile reads ([roles.md](roles.md#the-risky-change-reviewers-strength)). The control loop creates the issue with the first bug label ([Labels](#labels)), and with the top priority ([Priority](#priority)) when the defect fails a check; an existing issue that the draft repeats keeps its labels and its priority. Several issues held up need nothing more, because the slot order counts what waits on an issue.

### Obsolete issues

The designer assesses proposed closure in one bounded attempt with a read-only default-branch checkout, the current issue and admitted comments, its linked work and the triager's evidence. The control loop saves the result with the assessment attempt in the store and posts its reason in a comment keyed to the triage attempt before making transfers. If the designer finds the issue still stands, ordinary triage below the [ceiling](#rescoping-at-the-ceiling) resumes within the same budget with the designer's reasoning and closure unavailable for that continuation. An unsure or failed assessment, an uncovered requirement, or a transfer the controller refuses becomes Action needed.

To confirm closure, the designer accounts for each requirement and Done-when criterion by quoting it and citing where it is met, citing a recorded decision to drop it, assigning it to an open issue, or assigning it to a new draft. The designer reads each existing destination and returns its body revision and one complete replacement body that integrates the assigned requirements and preserves its own scope and acceptance criteria. The control loop verifies the source scope and each destination before transferring work, preserves controller metadata, and reads the rewritten bodies and filings back. An independently edited destination is held for resolution. A temporary marker keeps the source scheduled after the pull request closes, while the ledger and recorded account authorize writes.

Each destination inherits the source's open direct blockers, and each open dependant of the source waits on every destination. The control loop preserves the original links, skips self-links and checks each new link for cycles and reads it back. It reads the live dependencies again before closure. The source remains open while any required transfer is unverified.

The control loop closes the owned pull request recorded by triage using the same keyed explanation, head checks and leased branch deletion as replanning. A changed or merged pull request, a replacement ref or an open pull request stacked on that branch makes the issue Action needed. It names the disposed pull request in the closing comment, and its work remains readable through GitHub's pull-request ref. Pull requests cited as evidence confer no write authority.

After the transfers and pull request disposal are visible, the control loop records the destinations in the store and confirms the closing comment with the designer's account. It then closes the source as `not_planned` and confirms the reason. GitHub cannot transact across those writes. A manual edit racing the last request is repaired by the operator, with verified transfers already in place.

Triage does not file a spike. A stopped issue that needs a fact found out gets a `design` issue, or goes to the maintainer; a question worth a spike is one the maintainer, a spike's own report or a design issue's proposers or designer raises ([Design issues](#design-issues)).

A decision the control loop cannot carry out is invalid. A blocker link that would close a cycle or a draft that intake refuses leaves the issue stopped. A refused replan, split or final triage decision ends triage. Use [Diagnosis](#diagnosis) to decide whether the refusal goes straight to Action needed. Other invalid decisions go back to triage with the refusal in the brief and count against its budget.

**Budget.** Allowances are additive: a `retry` does not grant a whole new allowance and a deferral does not multiply the attempt limit, which with four attempts and two triages would allow twelve implementer attempts.

- Attempts by the issue's author role are counted since the maintainer last released the issue, or since it was opened, and a triage decision does not reset the count.
- `retry`, `change` and `redo` grant one author attempt each. A blocker that triage linked and that has since closed grants two. Unused attempts remain available.
- Each completed replan grants one planner attempt and starts a new review cycle with zero rejecting reviews. Each replan is credited once. A maintainer release renews the budgets and preserves the latest accepted scope and pull request disposition.
- Every ordinary triage attempt since the maintainer last released the issue uses one of its `work.triages`, two by default, whatever it decided and whether or not it finished. Delivery of a part returns no slot.
- Triage and diagnosis may add prerequisites through generation two. A [split there](#chains-of-filed-work) can move work within its own bound.

When the triage budget is spent or the issue ends a chain, try final triage under the limits above. The [ceiling](#rescoping-at-the-ceiling) has its own narrower choices.

Repeated harness failures never reach the triager. [Diagnosis](#diagnosis) distinguishes a harness failure from a result seter refused.

### Diagnosis

Before asking the maintainer to resolve a stop, WorkItem asks **why the work stopped**, including whether seter caused it. On [#31](https://github.com/katl-dev/orchestrator/issues/31) a scout cited an existing function with two changed lines. Kindling's rule excluded the function from both kinds of citation. The suggested remedy, repairing the harness, could never have worked ([#619](https://github.com/katl-dev/orchestrator/pull/619)).

Use a separate [Diagnoser](roles.md#designs-spikes-and-triage). The Triager decides how to unblock the work and may replace its plan or propose closure. Extending that job would ask the same role to judge its own failure and give it another chance to change scope. The Diagnoser can inspect refused answers and the rules that refused them, with fewer remedies. The Debugger changes the target to fix a failed gate. The Washup looks for recurrence across items after the fact. Neither is on this path.

**Which stops.** Settle work already in flight before starting diagnosis. Use one ordered set of rules both when choosing a job and when considering a recorded diagnosis. As in [Kubernetes Job failure handling](https://github.com/kubernetes/kubernetes/blob/master/pkg/controller/job/pod_failure_policy.go), the first match decides. This prevents a later recovery rule from overriding a direct hold.

1. Respect an existing hold and finish any escalation already raised. Route a `maintainer` need under [The maintainer need](#the-maintainer-need) before considering diagnosis. A final maintainer decision or invalid stored need goes straight to [Action needed](#action-needed). Keep the outer spend cap, Approvals and protected changes on their own paths.
2. Two consecutive failures to launch or run a harness for the same step go directly to an installation hold, even at the ceiling. Another model call depends on the failing service. Use the runner's typed outcome. A result returned but rejected by validation after repair is a **refusal**, even on the second occurrence. Record the rule and the offending field. Do not count a refusal, lease loss, vendor limit or timeout as a failed launch. An unexplained failure is no evidence of a broken sign-in.
3. Apply [rescoping](#rescoping-at-the-ceiling) when due. It uses this same diagnosis allowance, with its own answers and recovery. A spent recovery or a hold that rule requires is final. If diagnosis itself crosses the ceiling, retain its charge and reuse a supported `seter` or `scope` finding for this stop. No other ordinary answer permits further model work at the ceiling. Never rescope a merged change to solve a filing refusal.
4. Below the ceiling, check for an [early scope assessment](#replacing-a-reviewed-delivery) on a rejecting review. Otherwise finish mechanical prerequisite handling, planner-first recovery and ordinary and final triage where they apply. Diagnose an `unresolved` answer, triage ending without a usable decision, a terminal refusal of a triage action **before writes**, or a result refusal that would otherwise end delivery or review in a hold. Two consecutive refusals for the same step after the normal repair opportunity end retries there, including for a scout. Neither threshold grants a retry. Also diagnose a validation refusal before any write of a merged task's or design's recorded draft batch. The author and batch must be known. A hard batch or relation limit keeps its own rule. Transient read or write failures use the controller's backoff.
5. Other causes retain their own rules. In particular, no diagnosis may abandon a closure, partially applied decision or uncertain create, restore missing drafts, decide a dependency cycle or settle an epic, spike, journey, queue removal or release hold. Those cases already have a recovery or require authority. A refusal of diagnosis itself never enters this list again.

**Evidence.** Record the proposed statement before raising any hold. Give one fresh, read-only [ask](agent-layer.md#asks) the admitted issue and tracker access, the default branch, the stopping step and its inputs, the proposed statement, the plan, last check and review, PR and head, and a history since release of grants, outcomes, charges, handovers, decisions, refusals and links. Include the exact validation complaint and relevant draft or finding, the template digest and applicable limits. Distinguish the target revision from the [builds of seter](#waiting-for-a-fix-to-seter) at the stop and now. Ask for the observation that explains the stop and what would change it. Treat earlier output as evidence only.

Start with the stopping attempt (the batch's author for a filing), then take up to three other attempts on this issue since release, newest first. For each include the last 16 KiB of screened evidence from decoded result and end events and runner validation reports. Identify each excerpt by attempt and sequence. Mark gaps, truncation and unavailable or withheld evidence. Omit older excerpts first to fit the lease. Exclude session references, raw streams, stderr, other items' answers in a batch and privileged investigation material. This lets the role compare what was returned with what seter rejected without depending on the runner retaining a transcript. If the stop and required context cannot fit or be admitted, use the original statement with that reason.

**Answers below the ceiling.** For a reviewed implementation apply the [separate scope judgment](#replacing-a-reviewed-delivery) first. An early assessment offers only `continue`, `scope`, `seter` and `maintainer`. Other eligible stops add `scope` to the choices below when the judgment supports it. Every answer carries a cause and evidence. Offer only the applicable choices. Check the result against the recorded request and fresh facts before applying it. Require a `seter` answer to account for the stop itself and verify that every affected attempt belongs to this issue, allowance and step or its recorded inputs. A filing must identify its author and batch.

| Choice | Required evidence and effect |
| --- | --- |
| `retry` | Say what has changed or what the next attempt should do differently. Give the interrupted step one guided try. Never retry an unexplained failed check. |
| `existing` | Name open, admitted target issues that provide the missing prerequisite. Check the whole set for cycles before linking it. Release no dependants. |
| `task` or `design` | Supply one target prerequisite with the same draft, planning, workflow and defect rules as triage. File through [intake](#filing-an-issue) and link the standing issue. Use intake's conservative default for strong matches without calling the Diagnoser again. |
| `seter` | Identify the wrong behaviour, affected attempt IDs and component, and any known fix. [Wait for the corrected build](#waiting-for-a-fix-to-seter). |
| `maintainer` | Give the category and complete statement, including the cause or what evidence is missing and the concrete action required. Raise the hold. |

A target deferral records the standing issues and guidance. Recheck them even if GitHub has yet to show the links. Wait for all to close as completed and for all other blockers to clear. An explicit [dependant release](#triage) settles the corresponding wait. Otherwise a missing issue or other close reason requires a hold. A reopened issue blocks again. Allow one replacement as for `retry`, even when the step's local allowance ran out. No triage deferral bonus. For a stop in triage, resume the work that needed unblocking, never another triage on credit. A refusal during review goes back through Review with its checker. For a rejecting review the author still owes an answer to the findings. Preserve the scope, plan, PR, review count and spend. No answer can approve a change, waive a gate, edit the issue or close it.

Include the completed prerequisites in the brief. If a kept PR lacks a recorded prerequisite's merge on the default branch, use the [rebase path](delivery.md#rebases) before resuming, even on a rejected head. Keep the outstanding findings and bind the continuation to the verified result of that rebase. A rebase neither spends nor repeats the promised attempt.

For a merged batch, the one try is revalidation of the **same batch** with its original keys, after the obstacle clears. No author grant, draft edit or second merge. Keep the source open until the filing and links are verified. A second refusal raises the original filing hold.

For katl, a diagnosed prerequisite goes through normal intake and delivery. The required image builds, capable-host VM checks on both kernels, risky review, merge queue and hands-on journeys still supply their own evidence for delivery and release.

**Bound and replay.** One diagnosis grant per issue since opening or the latest maintainer release or explicit reset. Count it even if it fails, expires or is fenced. Charge it to that issue under the usual pacing and [both spend limits](budget.md#the-issue-ceiling). Neither a replan nor a deferral renews it. Apply the [generation bound](#chains-of-filed-work) to new filings. At generation two omit both filing actions. At the four-decision final triage limit omit all three target deferrals. A later ordinary stop gets its usual rules but no second diagnosis.

Bind the grant to the issue, allowance, stop (attempt, review or filing key), intended step, scope revision and PR head if any. Keep the decision and its progress under the grant in the store. While pending, withdraw competing work, including new rebases, enqueues and merges. Observe an operation in flight. A merge supersedes a pre-merge stop. Discard superseded answers and rederive the item. A head change outside the recorded rebase or a change to the batch invalidates the answer. Pause effects during a hold. Finish recorded effects by their original keys on release. Verify each link and filing on replay and record the one replacement with its grant, or the revalidation with its batch. A restart cannot buy a new turn.

Slot pressure and pool pacing requeue the work. If the role is unconfigured or the diagnosis is unavailable, unusable, refused, spent or cannot be carried out, proceed to the ordinary hold with the original obstacle, any verified cause, the failed remedy and the next step. Never post a speculative diagnosis or a stream excerpt as the statement. Only then start the [escalation writes](#action-needed).

#### Waiting for a fix to seter

seter works one target. A defect in seter belongs outside that target. Record it with the diagnosis in the store. Never file it on katl, make a cross-repository dependency or give the attempt another installation's credentials. WorkItem can wait without a model when the deployment already knows the fix. Otherwise the maintainer has installation work to do.

Use two independent facts. The deployment supplies a fix reference, the affected components (control plane, runner or both) and the exact builds of each that contain the merged correction. The processes identify their running executables by digest. Matching work to the worker's reported build follows [Temporal's worker versioning](https://docs.temporal.io/worker-versioning). Here only the recovery needs that constraint. Record both identities at lease grant and the deciding control plane's identity at refusal. A restarted runner's current registration cannot identify a past attempt. In local mode the two components share a binary. Unknown identities give no positive evidence.

The optional control plane setting [`SETER_FIXES`](deployment.md#evidence-of-an-installed-fix) supplies these records. Each has a stable link and short description for the brief. A diagnosis can cite a supplied link. For a newly reported fault the operator can associate the record with the diagnosis attempt ID. An explicit association takes precedence over a model's citation. Only operator data establishes inclusion. A link, closed issue, merge, newer tag, changed digest or restarted process alone proves nothing. The operator chooses how to establish inclusion and install the build. seter neither watches another repository nor deploys itself.

Require the cited link or an explicit association with this diagnosis, the right components and an exact build match for each. For a refusal in the filing controller only the control plane is relevant. A build that exhibited the fault cannot prove its correction. Check the live control plane before resuming and, for a runner fix, restrict the replacement lease to a capable runner reporting a matching build on that sync. Recheck at grant, including after restart or rollback. For a controller-only step check at the write. Record the fix link and observed builds with the continuation. A matching runner that is busy is a capacity wait. This keeps a mixed fleet usable without handing the job back to an old runner.

An operator record may give a deadline for an expected rollout. Until then requeue on mismatch without holding a slot. If evidence is missing and no rollout is expected, or the deadline passes without a match, raise an installation hold naming the diagnosis, cause, builds, link if known and the steps to report the defect, supply the record, install and release. Keep the pending fix across release. If the evidence is still missing, raise a fresh hold keyed by that release. Removing the label alone cannot satisfy it, and observing a good build never removes a label. As soon as the builds match and no hold remains, resume automatically. Allow one replacement of the interrupted step, subject to [the ceiling](#rescoping-at-the-ceiling). A further recovery failure needs the maintainer.

### Rescoping at the ceiling

The [Budget controller](budget.md#the-issue-ceiling) compares all recorded charges since the last maintainer release or reset with the fixed `work.rescope_at` for the issue. This rule applies when an open item needs **another model attempt**, even its first plan after a stop, an ordinary or final triage, a review or a fix. It takes precedence over the extra attempts those rules allow. The outer `work.spend_cap`, an existing hold and a direct maintainer hold take precedence over it. A requirement judgment unavailable at the ceiling leaves the need for the maintainer.

**Finish what is in flight.** Settle outstanding attempts, including a push and publication of its PR, and finish applying recorded decisions before choosing another job. A hold pauses external effects under the [usual rules](#action-needed). A split already decided below the ceiling may finish its writes. It earns no exemption for the next attempt. Wait for blockers and observe a queue entry or merge already in flight. If checks, approvals and review suffice to merge without another attempt, let that happen. Finish filing and grooming a merged change. Its outstanding journeys keep their own retry limits and the applicable cap. There is no benefit to splitting delivered work. While resolving the stop keep an open PR and its branch intact and out of new merge, enqueue, rebase and delivery work until recovery or continuation permits that step. A merge observed before the decision takes effect ends the stop. Never dispose of a changed target.

**Before diagnosis.** After higher-priority stops and recorded decisions, WorkItem and Kindling check the latest substantive delivery verdict. [First review](#resolving-the-stop) requires no prior verdict, a [verified narrowed replan](#resolving-the-stop) requires a rejection and [finishing an approved delivery](#finishing-an-approved-delivery) requires approval. Only one can cover a given step. Each allowance is available once per issue between maintainer releases or resets. Using one leaves the others intact. For example, if the first review ends in approval and a conflict then requires a rebase, the finishing pass can cover it. Resolve the stop once if no allowance covers the next step.

#### Finishing an approved delivery

**Order.** After the holds, waits and in-flight work above, honour any resolution already under way. A recorded fault explaining the stop requires the verified fix. Independent positive scope evidence requires restricted triage, after that fix if both apply. Neither recovery nor restricted triage gets an extra finishing pass. A contributing defect that does not explain the stop gives no recovery and does not bar finishing. Otherwise, before commissioning a ceiling diagnosis, the WorkItem controller or Kindling can decide `continue` from the store. This is the exception for retrying delivery of an approved change at the ceiling. It is independent of the Diagnoser's early scope answer of the same name and spends no diagnosis allowance.

**Evidence.** Require a completed approving delivery review, including any required checker, on the same open PR under the current scope, plan (including no plan) and operator workflow revision. Use the latest substantive verdict. A plan review, a single favourable reviewer, a maintainer merge approval or even one outstanding confirmed blocker cannot qualify. Accept the reviewed head or a continuous chain of confirmed pushes from it to the current head. Each link must record its starting and resulting heads and be one of these operations:

- An ordinary rebase including its resolver and check repair, or an approved nit edit or its restoration.
- A delivery already made solely in response to failed required CI or merge-group checks on the starting head. Require the recorded job purpose and failure reference, with no review fix or other author assignment.

A stopped job without a push contributes no link. Missing history, an unrelated push, a superseding rejection or a changed assignment rules out the grant. Requiring approval on the current head would strand work precisely when it owes fresh review. Taking any approval in the PR's history would let a new implementation buy another try. As with [stale reviews on protected branches](https://docs.github.com/en/repositories/configuring-branches-and-merges-in-your-repository/managing-protected-branches/about-protected-branches), changed work can need approval again. This evidence permits **spending only**. Apply [review coverage](control-plane.md#phase), current risk, checks, holds and any trusted maintainer review afresh at merge.

**One pass.** Grant only when the next required attempt belongs to the following work, within its ordinary limits and in ordinary readiness order.

- Finish checks, risk judgment, scout, structure and architectural checks and one review round owed on the starting head. Include the usual Re-checker where applicable, its bounded fallback to full review, required reviewers and checker. Count each missing stage once per head, including each required reviewer slot. Reuse completed stages and settle approving nits under [Nits](delivery.md#nits), including dropping and restoring as usual.
- The advisory [architectural review](delivery.md#architectural-review) counts as one stage across its scout and architectural attempts. Retain its ordinary bounded retries, one wider search on `more` and the extra scout run for a `structure` finding. Bind and charge each grant by head, trigger and attempt within the pass, counting prior attempts against the ordinary limits. On exhaustion record the incomplete result and cause and let correctness review proceed. Advisory failures alone never end the pass. Failures common to all roles retain their usual handling.
- Allow one necessary [rebase](delivery.md#rebases) during the pass, with its resolver and fixer. Follow its verified result and allow the same stages once on that head where required. Follow nit edits and restorations without opening another round. No new plan, scope, author hand-back, standalone CI repair or review fix.
- Allow ordinary enqueue, queue observation and merge when ready. Waiting spends no attempt. A queue removal grants no fresh allowance.

A request for changes or design, a failed or expired required stage without an allowed fallback, broken binding or any other required attempt ends the pass. Keep the PR and record the reason. Apply the usual stop rules to the next step, including diagnosis if still at the ceiling and available, otherwise the applicable hold when resolution is exhausted. Never use an earlier approval to override that stop. An ineligible crossing goes straight to the usual rules below.

**Replay.** Record `continue` with the first grant, keyed by issue and last release or reset, with the PR, scope, plan, workflow revision, approving review, approved and starting heads. Bind subsequent grants to that decision, stage and input head. Revalidate before dispatch and merge. Count grants even on failure, resume a suspended attempt by identity and derive the remaining stages from results and confirmed moves. Neither another approval, PR, risk raise, cost correction nor a restart renews the pass. Keep an active pass bounded even if spend falls below the ceiling. Only a maintainer release or reset renews eligibility.

**Examples at the crossing** ([#1606](https://github.com/katl-dev/orchestrator/issues/1606)). On #1403, #1569's approval followed by the queue timeout repair and conflict rebase permits the outstanding risk judgment and review. On #42, #1237's approval permits the conflict rebase and any review it incurs. On #982, #1525's single remaining blocker is a rejection. On #1113, #1260's two defects and design question also leave it unapproved. Both take diagnosis and, given the reported absence of a fault or scope case, a spend hold.

#### Resolving the stop

**First review and narrowed replan.** As with finishing, honour a recorded fault, positive scope diagnosis, pending closure or resolution already under way first. Otherwise WorkItem and Kindling can admit the following steps from the ledger without spending a diagnosis. The bill alone says nothing about the quality of unseen work, and a second model need not judge a reduction the Triager has already explained. Each is an exception only to the lower dollar limit. Keep all ordinary prerequisites, attempt limits and review rules.

* **First review.** Require a completed author delivery on the owned open PR and the ordinary route to its first review. Check the issue history across heads, plans and PRs. A prior verdict, including a rejection, rules this out even after the review count resets. A lost author attempt without a delivery does not. Bind the allowance to one author result, scope, PR and head. Finish only the outstanding stages of that round, including the triggered scout, Kindling's risk judgment, structural and architectural judgments, required correctness reviews and their checkers. Use the ordinary ordering, skips and fan-out. A required wider search is a distinct stage. An intermediate judgment is not the round’s verdict. A round begun below the line can finish above it. A head change alone grants no new round.
* **Narrowed replan.** Give ordinary triage the charged total, both limits, remaining dollars to each and whether this allowance remains. Only an ordinary Triager admitted below the ceiling on a rejecting review in this allowance can qualify a `change` with `keep`. Follow the applied decision from its credited planner through implementation and review. At the first grant that needs the exception, admit only the remaining steps, even if the planner or author crossed the line. The Triager identifies a concrete obligation in the old plan driving a checked blocker, explains why it can be excluded while meeting the issue and governing decisions, and names the work still owed. Require exact quotes of the obligation, the finding and the explicit exclusion in the replacement body. Check each against its recorded source, bind the old and applied body revisions, plan, review, decision and kept PR head, and require the usual verified rewrite. The Triager judges the reduction. Text matches alone cannot establish it. This confers no authority to drop a requirement. Cite the applicable recorded decision for any changed requirement. Missing evidence leaves the ordinary ceiling path intact.

  Allow that planner once, one author applying its successful plan to the kept PR, then the same single review round on the resulting delivery, despite the old rejections. Bind each successor to its predecessor's recorded result. No second author attempt. A planner alone would stop again before testing the smaller approach. A fresh budget for every rewrite would let repeated failures pay for more attempts. A `redo`, a closed PR or guidance merely proposing a different implementation gives no such evidence. Restricted triage still cannot order a replan.

**Advisory stages in either round.** Keep the [bounded retries and incomplete result](delivery.md#what-code-does-with-it) for the scout and architectural review. A failed, expired, fenced or refused attempt spends its slot. When those slots run out, record the cause and proceed to correctness review and its checker under the same allowance. An advisory failure alone never triggers diagnosis. Failures affecting every role retain their usual handling.

**One rebase per sequence.** A stale base or conflict can require a [rebase](delivery.md#rebases) before review on either route, including on the kept PR. Preserve the ordinary order, normally after the author's push when answering a rejection. Allow one such job, including at most one resolver and one fixer for failing rebase checks, even when the rebase is the first step due at the ceiling. Count a job already begun below it. Record the source PR, head and base target with the job. Follow only its verified push from that head, including any folded repair. Keep the scope and earlier grants, check the resulting head and use only review evidence that still applies. A stage invalidated by that verified push may run on the new head once under its ordinary bounds. This prevents stale approval without buying another round on each base movement. A second required rebase, unrelated rewrite or handoff for another author repair ends the exception.

**End of the allowance.** Approval ends the round. Merge if eligible. If further model work is necessary, assess [finishing an approved delivery](#finishing-an-approved-delivery) against the approval and its subsequent history. A review owed by an approved delivery stays on that route. A rejection, failed required stage (including correctness review or its checker), unverified change of binding or need for any other step ends the exception. Apply the usual limits to what comes next, including diagnosis if still at the ceiling. There is no bonus fix, even for one finding. A rejection identifies work still owed and a fix would itself need another review. An early scope assessment's `continue` grants none of the three allowances.

**Examples at admission.** Before the holds described in [#1807](https://github.com/katl-dev/orchestrator/issues/1807), #760 at $5.24 and #583 at $5.29 get their first scouts on #1681 and #1722 with all split costs counted. So does #1469 at $6 on #1741 with the lost attempt charged. Each can finish the round under the applicable cap. On #1397 the third rejection excludes first review. Triage at $9.71 can document the plan's demand to catch a risk label between queue and grant, the stale facts finding and the rewrite explicitly accepting that race. Checking consistent facts at queue time remains due. At $10.39 the kept #1682 gets the revised plan, one implementation and review under the $40 cap. These examples apply the rule at the original decision point. Never infer missing grant evidence from comments or lift an existing hold.

**Diagnose before shrinking.** A high bill says nothing about the cause. First look for a recorded diagnosis of the stop, including a deferral on a fix. If none applies, use the issue's one read-only diagnosis between releases before asking for a split. For this stop its answers are a fault of the orchestrator, evidence that the work itself needs rescoping, or a maintainer statement. Give it the running build, the stop, the charged history, latest check and review, and the available attempt reports. For a stop caused by spend alone, name the next blocked step and the attempt that reached the ceiling. A repeated harness failure stays on the installation path. If diagnosis is unavailable, inconclusive or fails, hold with the evidence and the reason, without guessing at a split. An unrelated earlier diagnosis consumes the allowance and cannot clear this stop.

For a fault, require the diagnosis to identify the affected attempts, the wrong behaviour and the fix that the issue waits on. Check the attempt identities against this issue since release. Record the diagnosis, affected step, head if any and linked fix together. Show the affected shares separately in the explanation. A failed attempt, a bug label, a cost estimate or a blocker alone proves no such connection. A diagnosis already waiting on a fix when the ceiling takes effect qualifies from its recorded cause and linked fix, even if the older record identifies only the stopping attempt. Count every dollar, including those attempts. There is no reliable price for the work that would have succeeded without the fault.

Use the [same build check](#waiting-for-a-fix-to-seter) before recovery. A missing way to get the fix installed needs the maintainer in the installation category. Never file a seter bug against the target. When the diagnosis also establishes [independent scope trouble](#replacing-a-reviewed-delivery), take restricted triage after the fix. Otherwise the corrected build may continue the interrupted step on the same scope **instead of** rescoping, once, under the outer cap. Keep the plan and PR. When recovery is due and the kept PR needs a rebase, use the ordinary rebase path first, as in [Diagnosis](#diagnosis). Its resolver and fixer turns count under the outer cap. They leave the replacement available unless the resolver is the diagnosed step. Keep the original diagnosis and bind recovery to a verified rebase of the interrupted head recorded after the deferral. Follow recorded rewrites of that rebase, including a delivered nit edit. If the nit edit fails required CI, restore the approved head as usual. An unrelated head change or a changed plan needs a hold. Allow the checks, review and other judgments owed by the rebased head before the diagnosed step, along with ordinary delivery if they suffice. If the rebase hands the head to the author, that attempt is the replacement when the diagnosis covers the author. Otherwise hold with the failed rebase as the reason. Permit one replacement of the affected step even if its local allowance was exhausted. A review step includes its checker and the existing bounded fallback from a re-check to a full review. Then allow the usual checks, review and delivery within the remaining allowances. The deferral adds no attempts here. No new plan cycle or second recovery. For example, a review wrongly made blocking by [#1003](https://github.com/katl-dev/orchestrator/issues/1003) can be judged again on [#821](https://github.com/katl-dev/orchestrator/pull/821) without discarding the change or excusing earlier planning costs. Count a recovery already granted for this diagnosis. A failed recovery or another stop requiring triage needs a hold. A hold on a verified recovery names the fix in the running build, what stopped recovery and how release continues the work.

**One restricted triage.** When diagnosis attributes the stop to scope, use one Triager attempt in place of ordinary or final triage. Check the ordinary allowance before granting it. It may spend a remaining ordinary slot to split or replace the reviewed delivery. With none left it can only end the work or ask for authority. Give it the [ordinary brief](#triage), the scope in force and acceptance criteria, prior plans and split outcomes, the diagnosis, the attempt charges by role, both limits, spend and remaining dollars, the available actions and the allowances below. Tell it to identify an independently testable outcome to remove and account for what remains. Validate the choice in code.

- Offer [split](#splitting-an-issue) under the same eligibility and scope checks as below the ceiling. Here it also needs the positive scope diagnosis.
- Offer `replace` only under [Replacing a reviewed delivery](#replacing-a-reviewed-delivery).
- Offer `close_issue` with the [usual independent account](#obsolete-issues). At a filing bound allow no new drafts. If the designer finds the issue stands, hold with that reason instead of returning to ordinary triage. An assessment already due when the ceiling is reached may finish as this closure path, once.
- Offer `maintainer` with the statement when neither route works. Reject every other answer. Even `existing` on its own merely postpones the same scope. Work already covered elsewhere can be transferred by verified closure. The [allowances for first review, a verified narrowed replan and finishing an approved delivery](#rescoping-at-the-ceiling) apply before diagnosis. Restricted triage itself grants no `retry`, `change`, `redo`, new prerequisite or fallback to final triage.

**After a split or replacement.** The source gets no further delivery attempt. Each part starts under the ordinary limits of a new issue. An invalid or failed restricted decision becomes [Action needed](#action-needed) with the limits, spend, disposition and the step that needs authority. No model diagnoses that hold again.

**Replay.** Identify this stop by issue and last release or reset. Record the purpose on each grant before it runs, including diagnosis, restricted triage, closure assessment and defect recovery. Even an expired or failed grant consumes its turn. Once a resolution attempt exists, finish that path even if a final usage correction puts the sum below the ceiling. Derive what remains from those attempts, decisions and their completions on each pass. Reuse the triage attempt as the key of every split effect. A restart after PR closure resumes the same batch before admitting its parts. A release preserves applied scope and PR disposition. Resume a partially applied decision by its original key even across a hold. The next grant uses the new allowance.

**Kindling.** Apply the same two limits as `limits.rescope_at` and `limits.spend_cap`, with the same defaults, to the costs recorded in the issue's SQLite ledger since release. Use the issue risk label even before there is a PR, then Kindling's usual head marks. Kindling's diagnoser may file or link a Kindling fix under the usual chain bound. A disabled diagnoser leaves an unexplained crossing on hold. Retain interrupted spend, and count a suspended attempt and its continuation once. Neither ledger comments nor current prices repair a lost ledger. A restart with the store keeps the limits and decisions. Restoring a backup loses later charges and decisions, and an empty store starts fresh. A lost decision can therefore run again. Existing GitHub blockers and holds still apply.

### Splitting an issue

A split replaces one implementer issue with two new planned tasks. The first can ship independently. The second states the entire remaining outcome. Its approach can depend on what lands first. On [#760](https://github.com/katl-dev/orchestrator/issues/760), planning and triaging three divisions used $2.54 of the source's $5 ceiling. Keeping the last task on that issue made the choice of which part went last decide how much work it could afford. Resetting spend on the source would renew its allowance without a distinct delivery record. Refunding part of the cost would require attributing shared planning to individual outcomes. Keep the charges and end the source instead.

**Offer.** For an implementer issue in ordinary or final triage require a remaining ordinary slot and permission under [Chains of filed work](#chains-of-filed-work). A planner can see two outcomes before any implementation exists. Require neither a reviewed delivery nor a separate diagnosis here. An unused offer need not prevent a later split after an intervening fix or replan. The lifetime offer limit and proof of a whole implementation belong to [reviewed replacement](#replacing-a-reviewed-delivery). In restricted triage both actions require a positive scope diagnosis. Never grant another restricted attempt to try the other action.

**Decision.** Give the Triager the admitted source revision, numbered acceptance items, any owned PR and head and current checked findings. It explains why the first part can land alone and both together preserve the scope without adding a prerequisite. Check the [full account](#filing-the-replacement) even without a review. A single moved quote could hide a lost qualification in the other task. With no current checked blockers require an empty findings list. Distinguish a head with no review from a review whose evidence is missing or withheld. Omit the choice if required evidence cannot be supplied. Revalidate it before effects.

A dependant may need just the first outcome and itself provide something the second will need. The Triager names those open direct dependants with reasons. Verify membership and preserve whole-delivery waits, including a predecessor obligation owed to a later part. All other dependants, including new ones, wait on the second. Never keep a source PR for a part. Its diff could restore the other part, and neither task owns its approvals. Keep the PR ref for evidence.

### Replacing a reviewed delivery

On [#35](https://github.com/katl-dev/orchestrator/issues/35) a real rebase fault explained wasted attempts but left a 55-file change to review. On [#993](https://github.com/katl-dev/orchestrator/issues/993) and [#1122](https://github.com/katl-dev/orchestrator/issues/1122) the reviewed change also showed how to divide the work. The useful evidence is the attempted integration and the defects the reviewer could demonstrate. As in [Google's guidance on small changes](https://google.github.io/eng-practices/review/developer/small-cls.html), each delivery must stand on its own with its tests. File sizes alone cannot identify those boundaries.

**Notice scope.** For an implementer issue with an owned open PR, give every pre-merge diagnosis three observations, including on a direct delivery. Bind the evidence to the source revision, plan cycle and reviewed head. Supply the diff and checked findings through the admitted read-only path and identify gaps.

- Count changed files and added and deleted lines from the current head against its merge base. Count a rename once. Binary files count as files.
- Show each [counted rejection](delivery.md#review-convergence) on this PR in the current plan cycle, including the cycle without a plan. Identify new blockers by review and finding. Count a finding as new only when its final checked disposition blocks and the review records no carry from a prior finding. Missing provenance is unknown. A refutation, a carried defect, another reviewer in the same round and another observation of that round add no round.
- Show review dollars and their share of all issue dollars since release or reset, using the ceiling ledger and its attribution of shared attempts. Include scout, reviewers, architectural review, checker and re-checker, including failures. Show unknown for missing evidence or a fraction with no denominator. Never estimate missing charges.

After the direct holds, in-flight work and ceiling rules, **before another fix, planner-first recovery or triage for a rejection**, ask early if the last two counted rejections each have a new blocker and either the current diff touches at least 20 files or changes at least 1,000 lines (additions plus deletions), or review took at least half the spend. The two rejections are required in all three cases. The size thresholds catch changes on the scale of all three examples. The share catches expensive review of smaller changes. A large mechanical change or a costly first risky review alone warrants no interruption.

For this early ask use the one diagnosis allowance only if a split slot and diagnosis remain and the PR has a reviewed author delivery for the current scope. Otherwise follow the ordinary route. Record the interrupted step and the observations with the grant. An early assessment alone adds no hold for lack of a usable answer below the ceiling. Resume the interrupted route without a bonus or another early ask. If the grant reaches the ceiling, apply the ceiling rules with this diagnosis. A spent diagnosis still counts. An unconfigured early ask leaves the ordinary route intact.

**Two judgments.** Require a separate scope verdict with reasons addressing all three observations even when the Diagnoser identifies a fault. Judge whether the work still requires separate deliveries if the fault is fixed. Identify the independent outcomes and cite the diff and checked findings for a positive answer. A single difficult outcome, mechanical churn or a loop over the same finding is insufficient. An early ask with no demonstrated need to divide or defer can return `continue` with reasons. A direct need for authority wins. Record and handle a supported fault by the usual fix route. With positive scope evidence as well, wait for the fix, then take the restricted decision in place of the same-scope recovery grant. Keep the reviewed head intact during the wait. Apply the same ordering to a Kindling fix. Preserve both judgments and count all charges. Recheck the binding before acting. A changed scope or PR invalidates the proposal. A positive scope verdict requires `scope`, a supported fault or a direct maintainer statement. An early `continue` cannot clear a ceiling crossing. For a scope diagnosis alone go directly to [restricted triage](#rescoping-at-the-ceiling), including below the ceiling. The same limits, refusal path and replacement rules apply there.

**Offer.** Add `replace` to that one read-only Triager's choices only after these checks.

- A positive scope diagnosis applies, an ordinary slot remains, the generation rule below permits the batch and no earlier grant offered this action. Record that offer for the life of the issue, through release, reset and reopening. It costs one restricted attempt and choosing replacement spends one ordinary split slot. No landed credit.
- The owned, open, unmerged PR has a delivered implementation against the scope in force and a settled checked review of that head. Supply the admitted source revision, applicable plan or direct assignment, PR number, base and head, full diff, review history with checker verdicts, diagnosis and ordinary restricted brief. If the material cannot be admitted or read in full, omit the action. Retry transient reads. A linked example, partial handover or stale review cannot qualify.

**Decision.** Before choosing `replace`, the Triager confirms from that evidence that the change attempted the whole scope, including outcomes that failed review, and that the parts can be specified now and merged in order without a further decision. It checks the default branch and tracker for work already covered. Use `split` when the first delivery and the remaining outcome are clear but further decomposition depends on the first merge. Ordinary triage never offers `replace`.

The Triager already decides what can land first and reads the review. A second Designer would repeat that judgment. Grouping a full epic moves existing children and supplies no account of new task bodies. Keeping the source for the last delivery would require distinguishing the old branch, guidance, rejections and spend from the last part's on every restart.

### Filing the replacement

Both `split` and `replace` use this operation.

**Check the account before writes.** Require `close` for an owned open PR and no disposition otherwise. Require an ordered list of exactly two (`split`) or two through eight (`replace`) distinct keyed task drafts, within the filing batch cap. Eight accommodates the seven deliveries of #35 while bounding the new budgets one decision can open. Each has a testable outcome, design reference, complete body, usual defect and workflow judgments and a regression test description for each assigned finding. No direct tasks, extra prerequisites, arbitrary links, existing destinations or remainder. Code derives a chain in list order. Require any preparatory move to preserve behaviour and carry its regression cases before the changed behaviour.

1. Use the intake reader for the target's required section, folding whitespace across line wraps and ignoring list markers. Give the Triager numbered paragraphs and list items. Require an ordered account of each item's complete text as verbatim spans, each naming one part key. Concatenating the spans for each item with single spaces must reproduce the item exactly. This permits several complete outcomes in one prose paragraph. Each part must own at least one complete outcome with its qualifications. Assign a shared lead-in once with the first outcome it governs and restate its conditions wherever else they apply. A lead-in alone cannot qualify a part.
2. Check each span occurs verbatim in its owner's acceptance section and in no other part's criteria. Refuse gaps, duplicate assignments, invented quotes, unknown keys, missing outcomes or designs and unchanged whole-scope copies. Require an account quoting the other source requirements with their destinations, preserving shared constraints wherever applicable. Verify quotes against the source and destinations. The Triager judges completeness outside the parsed section, independence, shared conditions, equivalent wording and absence of narrowing. A token partition cannot prove those judgments. If the only way to divide a requirement would weaken it, decline replacement.
3. Give every current checked blocker exactly one owning part and a nonempty test case. Check identifiers against the supplied review and reject invented or refuted blockers. Include the reference PR and head when present, and applicable findings and cases in the filed bodies. The planner can inspect earlier fixes without inheriting a review or an approval.

**Bounds and placement.** Apply [the filing and split limits](#chains-of-filed-work). The batch replaces the source once and sits outside the count of blockers filed for a continuing source. Each part gets its own ledger starting at $0 and ordinary attempt, triage, diagnosis, review and dollar limits. When its waits clear, plan it afresh from the current default branch with the predecessor outcomes identified as out of scope. The old charges, including diagnosis and triage, stay on the source against its ceiling and outer cap and in aggregate spend. No refund or redistribution.

Make the parts siblings under the source's open epic, otherwise standalone. Leave the source, its parent link and ordinary follow-ups in place. A new epic adds a closure and a placement without adding an ordering guarantee. Use normal full-epic handling if needed. Carry the source milestone (including none), explicit priority and areas. Apply normal defect priority promotion, task or bug labels and per-part workflow marks. Carry an explicit issue or PR risk mark to each part and reassess each diff and plan. For a marked source require at least one marked part and have the Triager account for the full workflow across the drafts. Copy no status, hold, skip, no-plan or unrelated labels. These are existing release commitments. For katl each delivery still earns its own configured image and capable-host VM checks on standard and LTS where required, risky review, queue result and hands-on journey evidence. Closing the source supplies no release evidence.

**Apply and resume.** Use one stored decision and the [filing operation](#filing-an-issue) in both Kindling and WorkItem.

1. Fence competing work as for diagnosis. Save the source revision and placement, PR target if present, plan identity, account, ordered payloads and intended transfers before effects. Register the pending batch with closure and keep its parts unschedulable through completion. Keep reconciling the source by the decision even after PR disposal or source closure. Recheck admission, holds and exact scope before effects. Verify the PR target, including expected absence, ownership, head, stack and merge state before disposal or filing. A changed or stacked target requires a hold. A merge before effects supersedes the decision. Preserve a wait on a held endpoint until it can be transferred. Preflight the complete proposed graph with pending links, relation limits and cycle checks.
2. If present, dispose of the recorded PR as for [obsolete issues](#obsolete-issues), with a keyed explanation, verified close and leased branch deletion. Keep the PR ref as evidence when one exists. Retire the whole plan, session and guidance. File distinct tasks skipping similarity matching, keyed by source, triage grant and part slug. Recover creates by checkpoint or trusted origin, including closed issues. Apply the uncertain-create rule. Verify bodies, metadata and placement.
3. Transfer all open direct blockers to the first part. Each later part waits on its predecessor. For every open direct dependant, add and verify its wait on the last part (the first part for a verified `first_only` dependant of a `split`) **before** settling its stored wait on the source and removing that source link. Preserve unrelated links. Persist the new wait even across a stale GitHub read. Keep the completion requirement of any inherited wait. Predecessor and transferred delivery waits require closure as completed. A reopened part blocks again. If a part is itself replaced, follow its recorded successors through the last part for the promised delivery. Retry failed reads and hold on a missing part or other unexplained closure. Closing a source as replaced never satisfies a delivery wait.
4. Reconcile the saved transfers as well as fresh live edges, including new dependants. An absent old edge proves nothing about the new one. Save additions before acting on them and check each refreshed graph again. Read back the entire chain and transfers before confirming a keyed account comment on the source listing any PR and ordered issues. Close the unchanged source as `not_planned`, confirm the reason, record completion and release the batch. After a crash following unlink or close, verify the recorded destinations and finish those same steps. Never infer delivery from the old source's close reason. If a completed source reopens, hold for reconciliation with its recorded parts before further work. Reopening cannot create another batch.

Pause on holds. Retry failed observations with backoff. A conflicting edit, changed target after effects, unexpected closure, cycle or permanent refusal leaves the pending work fenced for Action needed with the verified and outstanding steps. Before effects, a refused decision takes the refusal path of the originating triage without filing. After effects, this rule overrides ordinary batch abandonment on a second refusal. Resume the same keys after release. Never abandon partial transfers for a fresh decision. As for obsolete closure, a manual race with the last write needs operator repair.

A stored decision keeps the contract under which it was granted. Finish an interrupted in-place split under its original keys and checks, including any pending marker cleanup. Never reinterpret its one filed task as the start of a new batch. Completed in-place splits remain history and confer no triage credit.

### Chains of filed work

Keep two numbers with the filing in the store and its trusted origin marker. Filing generation bounds work added to solve an issue. Split depth bounds the number of fresh ledgers opened by dividing the same work. Derive both before filing and recover them with the part key. A release, reset, reopen, replan, delivered sibling or link to existing work changes neither. An older filing without depth starts at zero unless already marked terminal, which counts as depth two.

| Filing | Generation | Split depth |
| --- | --- | --- |
| New prerequisite from triage or diagnosis, or new obsolete-closure draft | Source plus one, at most two | Zero |
| Either child of `split` | Source unchanged | Source plus one, at most two |
| Reviewed `replace` below generation two | Source plus one | Zero |
| Reviewed `replace` at generation two | Two | Two, terminal |
| Other origins | Zero | Zero |

At depth two offer neither division. At generation two allow no new prerequisite, diagnosis blocker or closure draft. Keep final triage there and allow a checked split with an ordinary slot and fewer than four final links used, whatever caused the stop. The same limits govern restricted triage there, including reviewed replacement. Kindling may run its one ceiling diagnosis there when division is available, with only `scope` and `maintainer` as answers. No division authorises a new prerequisite at the bound.

Count a final or restricted decision to divide once against ordinary slots even on refusal. It uses no final link. Ordinary attempts already count. Record the choices, source revision and limits at grant and refuse an unoffered choice before effects. Finish a recorded decision by its grant even when it used the last slot. When the bound prevents resolution, [Action needed](#action-needed) gives the stop, proposed work, origin, generation, depth, slots and links used against limits or the failed transfer check, and what to separate, correct or link before release.

**Why two.** One split can expose a second boundary when planning either part, as the lease contract and resolver in [#982](https://github.com/katl-dev/orchestrator/issues/982) illustrate. Two binary levels give at most four leaves and six new issues per uninterrupted split tree, even if nothing lands. A third level would double the leaves. A shared sibling allowance would make eligibility depend on scheduling order. Fresh allowances without inherited depth would let the first child repeat indefinitely. Charging each division a generation would prevent that lease split at the very point it was needed. Reviewed replacement can open eight budgets at once, so it retains its generation cost or ends the chain. Every path through these operations therefore advances generation or, within a generation, depth. Terminal replacements and obsolete closures end their source and do not count as blockers filed for a continuing issue.

## Action needed

`kindling/action-needed` is terminal. While an issue or its open pull request carries it the orchestrator starts no attempt, does not rebase or merge the pull request, and changes none of the issue's or the pull request's labels, links or comments beyond completing the escalation it started. It never removes the label from either.

**What the maintainer sees.** Entering the state posts a new comment, because GitHub notifies on a new comment and not on an edit. One comment carries the whole statement. The control loop never cuts the rendered text.

```markdown
## Action needed: <one line saying what is missing>

**What blocks this issue.** <what cannot proceed, and what was tried>

**Why the orchestrator cannot resolve it.** <the category, and the reason in this case>

**What to do.** <the steps, concrete enough to follow without reading a log>

**Then** remove the `kindling/action-needed` label <from this issue and from pull request #<number>, when the hold has one>. Work continues with a fresh attempt allowance, and any comment you add here goes into the next brief.

Raised by the <role> attempt of <time> (`<profile>`). <a link to the pull request, when there is one>

<details><summary>Evidence</summary> the last check report and review findings </details>
```

The heading is the need's Line and the three middle parts are Prose fields of the result that raised it, each within the type's limit. A value over the limit is invalid and gets the agent layer's repair turn; it is never truncated. A mechanical cause (a cycle, harness failures, a protected section, a spike with nothing to hand its dependants to, a filed issue or a release issue whose create's outcome stayed unknown through its lookups, the latter held on the control issue ([releases.md](releases.md#an-unconfirmed-release-issue))) uses a fixed template that the control loop fills from facts it holds.

**Dependency cycles.** Only the cycle template abbreviates the evidence. Before recording the raising entry, choose the first form below whose complete GitHub comment fits `github.TextLimit` (65,536 UTF-8 bytes). Count the heading, explanation, instructions including any pull request number, omission notice when needed, Markdown, separators and final marker.

1. List every link within the component in the form `#12 is blocked by #34`, ordered by issue number then blocker number.
2. List the links of a shortest cycle from the representative back to itself, in traversal order. Break ties by the lowest issue number at the first differing step.
3. If even that cycle is too long, give its first link and say that the blocker leads back to the representative through other open dependencies. This form needs only one pair of issue numbers and counts, however large the component.

Both shorter forms give the member count and the exact number of internal links omitted. They tell the maintainer to run `seter issue graph --repo OWNER/NAME` from the target checkout, with the repository filled in, and find the representative in `cycles[].members`. That component's `edges` lists every `[issue, blocker]` pair. The comment describes the graph when the hold was raised. The report shows the current links, so a cycle already broken will be absent.

Every form explains that the issues wait on one another and only the maintainer can judge which requirements still hold. It asks the maintainer to check the [blocked-by links on GitHub](https://docs.github.com/en/issues/tracking-your-work-with-issues/using-issues/creating-issue-dependencies), correct mistaken dependencies or close completed issues until no cycle remains in the component, then remove the label as above. Breaking one loop can leave others.

Key the hold by the representative, a fixed-size digest of all sorted internal links and the release generation. Record the chosen statement with the raising entry. Even if the cycle disappears, retries finish that same escalation through the pointer and labels below. A refused oversized comment would otherwise prevent every retry from reaching the labels the maintainer must remove.

**Order and repeats.** The control loop first records the history entry that raises the hold, naming the pull request that is open at that moment, if any. It then posts the statement on the issue, posts the pointer on that pull request, adds the label to the issue, adds it to that pull request, and writes the `escalated` history entry. The statement and the pointer each carry a marker keyed by the history entry that raised the hold and are found as [control-plane.md](control-plane.md#repeated-github-writes) states, each label has already-set semantics unless the maintainer has removed it, and the `escalated` entry is written only if the history does not end with it. A crash part-way through leaves a labelled issue or pull request with an incomplete escalation. Finishing the remaining writes of that recorded escalation is the only work done in this state, and the hold is released only once the `escalated` entry records it. A restore that lost the raising entry leaves a labelled item with no record of it, and the labels then read as a hold the maintainer added.

**A label removed while the hold is being raised.** The maintainer can remove a label before the `escalated` entry is written. Before adding a label that the observation does not show, the control loop reads GitHub's label events for the issue and the pull request the hold covers. The label was removed if its latest event is a removal after the statement was posted. Both times are GitHub's. When the times tie, the [GitHub timeline](https://docs.github.com/en/rest/issues/timeline#list-timeline-events-for-an-issue) orders the removal against the issue statement or the pull request pointer, both posted before any label write. This distinguishes a removal during the raise from one that released an earlier hold. The events are the evidence, not a record in the store, because such a record is missing exactly when a response or the write after it was lost. If either label was removed, the control loop adds neither, writes the `escalated` entry and looks again: the hold is released, or stays while the other object carries the label. A label write that keeps failing therefore cannot stop the maintainer from releasing the hold. If GitHub's event list lags the removal, the label can be added once more, and the maintainer removes it again.

**Leaving.** When none of the issue, its open pull request and the pull request the hold covers carries the label and the history ends with `escalated`, the maintainer has released the issue. The control loop writes `released`, which renews the attempt, triage and diagnosis allowances and starts a fresh [spend allowance](budget.md#the-issue-ceiling), and the issue is derived afresh. A label the maintainer adds by hand, to the issue or to its open pull request, is recorded the same way, without a statement, and released the same way. The control loop copies a hand-added label nowhere, so the maintainer removes only what they added.

This state is how an Approval or any other escalation of [releases.md](releases.md#the-escalation-set) appears on its issue and its open pull request, and entering it is what [human-interface.md](human-interface.md) notifies on. A Decision does not escalate at its deadline; it takes its default ([control-plane.md](control-plane.md#controllers)). The App adds the label, so GitHub's record of who added a label tells a hold of the maintainer's from the orchestrator's own without the history.

### On the pull request

The maintainer often meets stuck work from the pull-request list, where the failing checks are. Kindling showed the gap: on 2026-12-08 pull requests [#276](https://github.com/katl-dev/orchestrator/pull/276), [#275](https://github.com/katl-dev/orchestrator/pull/275) and [#266](https://github.com/katl-dev/orchestrator/pull/266) showed only red checks, while the reason they had stopped, that the attempts were spent, was only on their issues. katl's queue meets the same need with `blocked/maintainer` on the pull request. So when the control loop raises a hold on an issue that has an open pull request, the pull request carries the label too and says where the statement is.

**The label on both, and both read.** The issue is held while the issue or its open pull request carries `kindling/action-needed`, and stays held under the rule below once the hold is recorded. The open pull request is the WorkItem's, found by its branch ([control-plane.md](control-plane.md#fields-and-where-they-live)). A label on a pull request that is closed or merged never starts a hold. Nothing has to keep the two labels consistent: each is the maintainer's to remove, no code path removes either, and the hold is the union of them, so a label left on one is still a hold and never a stale display. The control loop adds the label to a pull request only as a step of a hold it raises and records, never by copying a label the maintainer added.

**A recorded hold outlives the pull request's state.** The `escalated` entry names the pull request the hold covers: the one open when the control loop raised it, or the open one that carries the label when a hand-applied hold is recorded. When the open pull request gains the label later, the control loop records it if the entry has no pull request that still holds the issue. The issue stays held while the recorded pull request carries the label, even once it is closed or merged, because closing it is not the maintainer's removal of the label. A pull request that no longer exists carries none. The control loop checks the recorded hold before releasing refused filings or mirroring labels on an unselected issue.

**A pointer, not a copy.** The statement stays whole on the issue, because the issue's comments go into the next brief and the issue outlives its pull request. The pull request gets a new comment, which notifies, rendered by the control loop from the statement's heading and its link:

```markdown
## Action needed on #<issue>: <the statement's heading line>

Work on this pull request has stopped until the maintainer acts: it is not rebased, fixed, reviewed or merged. What blocks it, why, and what to do are in [the statement on #<issue>](<link to the statement>). Answer there: comments on the issue go into the next brief.

**Then** remove the `kindling/action-needed` label from this pull request and from #<issue>. Work continues once neither carries it.
```

| Considered | Outcome |
| --- | --- |
| The pull request's label a display that the control loop writes and never reads | Rejected. Releasing the issue would leave it on the pull request unless code removed it, and no code path may remove this label. A maintainer who removed it from the pull request, where they met it, would release nothing. It would also take away the hold the maintainer can put on a pull request by hand ([releases.md](releases.md#steering)). |
| Removing the label from either releases the hold, and the control loop removes the other | Rejected. Code would remove `kindling/action-needed`. |
| Removing it from either releases the hold, and the other is left | Rejected. A label that holds nothing would stay on the other object, and a later hold the maintainer adds there could not be told from it. |
| Label and statement on the pull request only | Rejected. The issue list could no longer be filtered for held work, the maintainer's answer would land where no brief reads it, and the hold would vanish if the pull request were closed. |
| A full copy of the statement on the pull request | Rejected. Two copies of a long statement with its evidence, and two places to answer it. |
| The label on both, the hold while either carries it, and a pointer comment on the pull request | Chosen. It costs the maintainer a second label removal when a held item has a pull request. |
| Copy the label to the issue when the pull request that alone carries it closes | Rejected. The control loop would copy a hand-added label, and the maintainer would have to remove one they did not add. |
| A label on any closed pull request of the branch holds the issue | Rejected. A label left over from earlier work would hold the issue with no record of a hold. |

## The status comment

The status comment says what blocks the issue. It is a projection, not a comment written once and left to go stale: one comment per issue, rendered from the derived state on every pass and rewritten only when the rendering differs. Below what blocks the issue it holds the attempts table of [control-plane.md](control-plane.md#what-github-shows), and nothing reads either back. It says what the issue waits for in full: each open blocker with its number and title, why the blocker was linked when the control loop linked it, and the reason the orchestrator does not work a blocker when that is so (it is skipped, Action needed, not admitted, or a spike or design issue that blocks nothing selected). Because it is rewritten in place it notifies nobody, which is right for everything the maintainer need not act on.


## Design issues

A design issue is selected when it has any priority ([Priority](#priority)), when it blocks a selected issue directly or through other design issues and spikes, or when triage, diagnosis or a spike's report filed it. Author admission, exclusions, holds and blockers apply as usual. A standalone design issue outside these routes waits for an explicit priority or a dependency.

**Proposed.** A design issue is worked in one pass, without a review loop. Issue [#81](https://github.com/katl-dev/orchestrator/issues/81) showed why: a cheaper reviewer of another family sent eleven findings back to the designer, whose second attempt cost nearly as much as its first and then stopped because it could not read the tracker. The expensive model is used once, where judgment is needed, and the work around it is done by cheaper roles or by code.

When a proposed approach depends on an uncertain fact, the proposer or designer identifies the required behaviour that would fail if the assumption were false. If a different mechanism delivers that behaviour while the fact remains unknown, the designer can choose it and explain in the change why the assumption falls away. A blocking spike needs both a decision the work depends on and an observation that distinguishes the answers that would change that decision. A change to a maintainer requirement follows the escalation rule below.

1. **Proposals.** Two proposers, on `claude/opus` and `codex/astra`, each write a short proposal without seeing the other's: the requirement as they read it, the approach, the alternatives rejected and why, the main risks and what they learned from other projects. Each also lists the unknowns that could change the design, naming for each the decision seter owns that its answer would change and why neither the repository nor the web answers it. Both have the network, web tools and read access to the tracker ([Tracker context](delivery.md#tracker-context)). The control loop posts each proposal on the design issue under its own marker, which is how a repeat finds it.
2. **Unknowns.** Code caps the number of unknowns and removes duplicates through [intake](#filing-an-issue); no model judges which matter, since the proposers already had to say what each would flip. Each that remains is filed as a [spike](#spikes) blocking the design issue. The design waits for the spikes to close and for any blockers [grooming](#grooming) links to it.
3. **The design.** The designer, on `claude/fable`, runs once with the proposals and the spike reports in its brief. It works out the path forward from them, which may be neither proposal, and the drafts of the work that follows from it. It writes documentation only: it does not write code or run tests or builds, since the design's job is the decision and the work it leaves, and the checks are code's. It checks its own work before returning: the issue's questions and its Done-when are answered; nothing contradicts the north star, `AGENTS.md` or another design; proposed behaviour, established behaviour and open questions are distinct and status lines true; every design that depends on the decision changes with it; and every worked example and number holds. An unknown that meets the criteria for a blocking spike ends the attempt once, with the question and a short record of where it got to; the control loop files it as a spike and the next designer attempt starts from that record.
4. **Drafts.** The designer's result carries drafts for the work the design creates, as `task` issues, and for each point the design leaves undecided, as a `design` issue for a choice or a `spike` for a fact. A task that cannot start until such a point is settled names that draft in `after`, and the designer names in `blocks` each open issue that waits on the design issue and cannot start until the draft is done. The design holds no list of this work and no open question.
   - **Work in another epic.** For undesigned work that no issue covers in another epic, the designer drafts a child epic there and a design issue under that child. The child epic's Done-when states what the requesting task needs. The task names the child epic in `after`. Waiting only on the design would release the task as soon as the work was decided. The design files the work before it closes, keeping the child epic open through delivery.
   - **Kept until the merge.** Each designer attempt's drafts are kept with the attempt in the store when its turn ends, before it pushes a head. The drafts in force are those of the latest designer attempt in the issue's history that pushed a head. Following the authorship of the merged head through rewrites was rejected, because a maintainer's commit on the branch has no author and the drafts would be lost. Each result replaces the drafts whole, and a fix or conflict brief shows the drafts in force, so a later attempt does not drop them. The control loop also posts each attempt's drafts as one comment on the design issue, under a `drafts` marker keyed by the attempt, so the maintainer can read them; the comment is never read back.
   - **Checked at the end of the turn.** The control loop runs the intake checks of [Filing an issue](#filing-an-issue) on the result's drafts, and checks that the comment that keeps them fits in the 65,536 characters GitHub allows. A report goes back to the designer within its turn as a failed round, like a failed check, and nothing is pushed.
   - **Filing and closing.** The merge of the design's pull request refers to the issue and does not close it. Once the pull request has merged, the control loop files the drafts in force through the one intake operation, with the design issue as their source, using its open epic parent as the default. It reads every parent and link back, posts a closing comment listing the issue that stands for each draft, and closes the design issue as completed. The issues that wait on the design issue therefore keep waiting until every draft exists. A draft's link to the design issue's dependants holds them longer, and a dependant the designer leaves out starts when the design issue closes.
   - **Action needed.** A draft that can no longer be filed follows [Diagnosis](#diagnosis) before a hold. A merged design goes straight to Action needed with no drafts in force in the store, as after a restore that lost them: treating it as nothing to file would drop the work silently. The filing step comes after the Action needed cases, so a hold on a merged design is recorded and respected like any other.
5. **Checks and merge.** The design is not reviewed. A failed check, such as a broken link, goes to the fixer, never back to the designer. Once the checks pass and the paths are documentation (below), the control loop merges it. What this accepts is that a wrong or steered design merges unread and is found when later work stops on it.

The Planner, which plans an issue before its first implementer attempt, does not run for a task the Designer drafted, since its body already meets the plan's standard: the control loop files each task draft of a design with the `no-plan` label, which the maintainer may remove to have it planned ([delivery.md](delivery.md#which-issues-are-planned)). The designer's instructions require that standard of every task issue it drafts.

**Nothing keeps the diff to documentation.** A role's template declares the paths its change may touch, and for the designer those are `docs/`, `AGENTS.md` and Markdown files elsewhere. The control loop checks the worktree's changed paths before the checks run, and a change outside them fails the round with a report naming the paths. This is enforced where the commit is made, which the agent cannot reach. Mounting the rest of the worktree read-only was considered and rejected: binding single files breaks the atomic writes editors make, and the control loop would still need the check to say what was wrong.

**A design issue with nothing to change.** The designer may return `settled` with Prose naming where the designs already decide the question. The control loop posts the answer on the issue under its own marker and closes it; both are found before they are repeated.

**When the maintainer is needed.** The designer returns a `maintainer` need when the best choice changes a goal, a non-goal or a principle of the north star or a requirement the issue or a design states, unless a recorded decision already covers the change. Include the recommendation and options for [routing by scope](#the-maintainer-need). One mechanical guard backs the judgment: configuration lists protected sections, initially the north star's Goals, Non-goals and Principles, and a pull request whose diff changes one is never merged by the control loop. Once it is green the issue becomes Action needed with the changed text quoted, which puts the label and a pointer on the pull request too ([On the pull request](#on-the-pull-request)), and removing the label from both approves that head; a later head that changes a protected section asks again. Protecting the whole file was rejected because every new design adds a row to the north star's tables.

## Spikes

**Decided.** The orchestrator works spikes. A spike produces a report, the report is turned into new issues, and the spike is closed. This section proposes how that loop runs.

A spike asks a question whose answer decides what work exists. Three properties separate it from a task or a design issue. Its product is knowledge, which has to outlast the issue. Its answer usually creates work that nobody could have filed before. And other issues wait on it for that answer, so closing it is the moment they start, and they must by then be waiting on whatever the answer put in their way.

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
| The orchestrator's store, or files on the machine that ran the attempt | Rejected. The maintainer reads neither, a later change cannot correct either, and a restore from backup can lose the store (principle 5). |
| A file in the repository, delivered as a pull request | Chosen. It passes the documentation checks, is reviewed by another model family, is versioned with the designs that cite it, and reuses the whole delivery loop: commit, push, review, fix rounds, rebase and merge. |

**The result** carries the usual summary and commit message and three fields of its own:

- A Choice of `answered` or `inconclusive`.
- A list of at most five follow-ups. Each has a Choice of kind (`task`, `design` or `spike`), a Line for the title, Prose for the body, which must hold the repository's "Done when" line, a list of Issue references naming the dependants of the spike that must wait for it, and the positions of earlier follow-ups in the list that must land before it.
- A need, when it stops.

The control loop validates the follow-ups when the turn ends, while the session can still repair them: every dependant named is an open issue that the spike blocks, every position names an earlier entry, and a spike the control loop filed names no follow-up of kind `spike`. The result is kept with the attempt in the store, with the list of the spike's open dependants the brief showed.

The pull request refers to the spike and does not close it, because merging the report is not the end of the spike.

### What this accepts

This setup is not contained, and the design does not say it is. Three risks are accepted with it.

- *The model sign-ins can leave.* The attempt has the whole network and can read every harness's sign-in, so a confused or steered Investigator can send them anywhere. Every authoring attempt already has the network and its own harness's sign-in ([delivery.md](delivery.md#equipped-attempts)); what is particular here is that the Investigator reads the other harnesses' too. A sign-in that leaks is revoked by signing in again.
- *It reads text nobody vouched for.* Web pages are the unadmitted text that [delivery.md](delivery.md#what-a-model-may-read) keeps from every other role, and a page can try to steer the model that reads it. What a steered Investigator can cause is bounded by what it returns: a report and at most five drafts of issues, read by a reviewer that had no web access, of another model family when one can run, filed through intake, and worked like any issue. The report and those issues are then read by later attempts as admitted text, so the admission rule's guarantee, that everything the orchestrator posts derives from admitted text, no longer holds for what a spike produced. The reviewer is the only check on that, and it cannot open the sources itself.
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
| A cost decision or a requirement conflict | Spend or requirement | Options and recommendation for [the applicable decision](#the-maintainer-need) |

The maintainer's comments are admitted text, and removing `kindling/action-needed` starts a fresh attempt with them in its brief. The report cites every source by address with the date it was read, quotes the passage it relies on, and gives each experiment as the commands run and the output observed, so a reader can tell what was read, what was observed and what the maintainer supplied.

### Review

The report's pull request is reviewed by a profile from another model family than the Investigator's when one can run. The reviewer gets the diff, the follow-ups, and the spike's dependants with their titles, and its instructions for a spike are these criteria. The report answers the question the issue asks, or says exactly what is unknown. Each claim rests on evidence the report shows: a file in the repository, a comment the brief holds, a quoted source with its address and date, or an experiment's commands and output. The reviewer has no web access and does not repeat the experiments, so it judges whether the evidence shown supports the claim and whether anything in the report reads as an instruction taken from a source. An edit to a design records a finding and decides nothing. Each follow-up is needed by the answer, is of the right kind, is smaller than the spike and states a "Done when" that can be checked. And each dependant is named by every follow-up it cannot start without, which is the one error that releases work too early.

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

The scheduled Groomer still reads every issue the App files, these included ([delivery.md](delivery.md#what-a-result-may-cause)); it does not take part in closing a spike.

**The steps.** The control loop takes them in this order, and a spike in Grooming takes whichever it has not yet completed.

1. *File.* Each follow-up goes through [intake](#filing-an-issue) in list order, with the label of its kind and the spike's area labels ([Labels](#labels)). Intake may resolve a draft to an open issue, which then stands for the follow-up, with the draft posted on it as a comment. Intake uses its `duplicate` default for a strong open match when no judged decision is supplied. Where a judged decision is taken, it comes from the Investigator's session where the harness can resume it, and otherwise from a fresh Decision.
2. *Order.* Each follow-up is linked as blocked by the earlier follow-ups it names.
3. *Move the dependants.* The dependants are read from GitHub again. Each one the result names is linked as blocked by the follow-ups that name it. A dependant that was linked to the spike after the brief was built is linked to every follow-up, because nobody judged what it needs. Intake excludes each dependant that must wait on a follow-up from that follow-up's comparison corpus.
4. *Verify.* The control loop reads each dependant's blockers back from GitHub and continues only when every link of steps 2 and 3 is there. An accepted write is not taken as proof.
5. *Record.* A `groomed` history entry names the issue each follow-up became and the links made.
6. *Say.* A closing comment gives the answer in the report's summary, links the report, and lists each follow-up and what each dependant now waits for.
7. *Close.* The spike is closed last.

Closing last is what keeps a dependant from starting early: until step 7 every dependant is still blocked by the open spike, and by then it is also blocked by everything the report says it needs. Grooming removes no link, so the dependant's link to the spike stays and stops counting when the spike closes.

A step that cannot be carried out, a draft intake refuses or a link that would close a cycle, leaves the spike open and makes it Action needed with the fact stated. Skipping the link would be the early release this order exists to prevent.

**Outcomes.**

| The investigation ends | The spike then |
| --- | --- |
| `answered`, with follow-ups | Is groomed and closed. Its dependants wait on the follow-ups that name them |
| `answered`, with none: nothing to do | Is closed with the closing comment. Its dependants start, which is right, since the answer says nothing must come first. The report is still written and merged; a spike never closes without one, because "the designs already answer this" is itself a finding with evidence |
| `inconclusive`, with follow-ups | Is groomed and closed like an answered one, and its closing comment says the question stayed open. The follow-ups carry the dependants; the usual one is a `design` issue that decides how to proceed without the answer |
| `inconclusive`, with none | Stays open and becomes Action needed once the report has merged, with the report's account of what would settle the question. Closing it would start the dependants with neither an answer nor anything else to wait for |
| Stopped with a `maintainer` need | Follow [The maintainer need](#the-maintainer-need). Nothing is merged on the stop |
| Out of attempts, or stopped with another need | Goes to triage like any issue |

The maintainer can close the spike themselves to let its dependants start. To continue the work, they address the statement and remove the Action needed label. Releasing a hold raised by grooming restarts the investigation. Releasing the report's filing hold resumes the same batch under the filing rules. A release before the report merges leaves it eligible for grooming, including when a rebase changes the merged head. Once a later investigation is granted after the merge, the earlier report cannot return to Grooming, even if the later investigation stops and its hold is released.

### Bounds

- A result holds at most five follow-ups.
- A spike the control loop filed may ask only for tasks and design issues, so a chain of spikes is two long at most: the one the maintainer wrote and one generation it raised. One spike of the maintainer's can therefore cause at most thirty issues, and review is asked whether each is needed.
- Triage does not file spikes. What it files to unblock a follow-up of a spike is not among the thirty, and is bounded by [the triage budget and the chain](#chains-of-filed-work).
- Intake compares drafts from different investigations by content. It refuses a strong match in the corpus to a closed issue whose origin is the same spike.
- Investigations are bounded by the attempt allowance, and only the maintainer grants another by releasing the issue.

The share of spikes that end `inconclusive`, and the number of issues one spike causes, are measured.

**Thirty is the bound, and a result may name up to five spikes.** The thirty is a ceiling on what one question can file, not on what is worked, and the issues in it are of two kinds that are each bounded by something else. A follow-up that names a dependant is filed because work already selected cannot start without it, so fewer follow-ups would leave that work waiting on an answer the report gave. A follow-up that names none is filed with nothing waiting on it, which makes it found work ([releases.md](releases.md#found-work)): its priority, its admission to a release and the number filed per release are bounded there. A design issue a follow-up files raises its own spikes only through a designer's unknowns, under the cap of [Design issues](#design-issues), so a tighter spike rule would not bound that path either.

| Considered | Outcome |
| --- | --- |
| A result names at most one further spike, so one spike causes at most ten issues | Rejected. A report that finds two independent facts still unknown must then drop one or dress it as a design issue, whose designer cannot decide without it and raises it again as a spike. The ten would hold only on paper. |
| Decide from the measured issues per spike | Rejected as the way to set the bound now. No spike has been worked by the control loop, so there is nothing to measure, and the bound must hold from the first one. The measure stays, and a count that shows spikes filing work that nothing needed is a problem in this design, filed as an issue like any other. |
| Thirty, with follow-ups that wait on nothing treated as found work | Chosen. |

### Repeats and crashes

Every step of grooming looks for its own earlier effect before it acts, so a crash or a second pass costs nothing.

| Write | How a repeat is detected |
| --- | --- |
| Filing a follow-up | The filing record and the filed issue's origin marker identify the spike, the investigation that delivered the merged report and the Investigator's draft key. The marker is searched for among open and closed issues before a create is retried |
| Posting a draft on the issue it duplicates | The comment carries the same key in its marker |
| A blocked-by link | The blockers are read first, and adding one that exists changes nothing |
| The `groomed` entry | Recorded once per delivering investigation |
| The closing comment | Found by the marker for the spike and delivering investigation. An unconfirmed create can be retried with that marker |
| Closing the spike | Closing a closed issue changes nothing |

A crash before step 7 leaves an open spike in Grooming, which the next pass continues. A crash after it leaves nothing to do. The maintainer closing the spike by hand at any point ends the loop where it stands, and what was filed and linked until then remains.

The Investigator is a role ([roles.md](roles.md#designs-spikes-and-triage)), a spike is a WorkItem like a design issue, and the WorkItem controller grooms it. Each write above carries the key and is recorded with an intent and a checkpoint as [control-plane.md](control-plane.md#repeated-github-writes) states, so a repeat after a crash or a lost response is found.

## Filing an issue

For a change to seter, the issue describes the behaviour seter must deliver or the decision it must make. When that behaviour depends on the deployment, the issue states the capability required and how to observe seter’s behaviour with that capability available. The operator qualifies the deployment tooling. If an existing issue explicitly requires seter to qualify that tooling, the choice touches north star principle 12 and stays with the maintainer.

Every issue the orchestrator files goes through one intake path, which is `katl-queue`'s issue intake moved here ([Moving katl-queue](#moving-katl-queue)).

**Mechanism carried over.** Intake scores a draft against a corpus of issues by TF-IDF cosine over titles, bodies and shared identifiers such as paths and issue references. A score at or above the strong floor, or an identical text, is a strong match, and the match floor is the lowest score reported. A strong open match needs a decision before anything is filed: the draft duplicates it, or is distinct from it. A bug that strongly matches an earlier bug, open or closed, needs a second decision: it recurs the same failure class, or it is unrelated for a stated reason; two earlier bugs of one class open an audit issue. A batch report lists likely duplicate pairs among open issues and clusters of related bugs without an audit.

**The floors are the target's.** A TF-IDF score depends on the corpus it is computed against: a term's weight falls with the share of issues that use it, so in a small repository whose issues share one design vocabulary, distinct work scores high. In this repository two distinct drafts of one design scored 0.648 against a corpus of two unrelated issues ([#219](https://github.com/katl-dev/orchestrator/issues/219)). One pair of values cannot be right for katl's corpus and for this one, so the match floor and the strong floor are the `match_floor` and `strong_floor` of the intake configuration ([target-repository.md](target-repository.md#intake-and-queue-data)), 0.20 and 0.40 by default. Those are the values `katl-queue` was tuned with on katl's issues, and katl keeps them. A target's own values come from replaying its closed issues through the scorer: pairs a person closed as duplicates against pairs known to be distinct, such as the drafts of one batch. The two errors are unequal, as with the default decision below: a strong floor set too low costs a decision for each draft it catches, and one set too high files a duplicate unasked, which the share of filed issues later closed as duplicates shows.

| Considered for the floors | Outcome |
| --- | --- |
| Keep `katl-queue`'s constants for every target | Rejected. They were tuned on one corpus, and the evidence above shows a smaller one scoring distinct work above the strong floor. |
| Normalise the score by the corpus's size, so one pair of values serves every target | Rejected. It changes the scorer the move carries over unchanged, and no rule for it has been measured on either repository. |
| Values in the target's intake configuration, defaulting to katl's, and set for a target from a replay of its own issues | Chosen. |

**Who decides without a human.** In `katl-dev/katl` an agent runs the command and passes the decisions as flags, which gives the agent the authority to file. Here the decision is a result field and the control loop is the one that acts.

1. The control loop scores the draft. With no strong match it files the issue. A draft identical to an open issue uses that issue without a new filing. If it carries a workflow, the same draft comment as for a duplicate preserves the proposal.
2. With strong matches, it asks the role that wrote the draft, resuming its session where the harness can and otherwise as a fresh Decision. The brief holds each match's number, title and first paragraph. The result holds one Choice per match, `duplicate` or `distinct`, and for a bug `recurrence` or `unrelated`, with a Line of reason for `distinct` and `unrelated`. For a diagnosis draft take the default in step 4 immediately. A second question would exceed the diagnosis allowance.
3. The control loop validates the result against the matches it computed: every strong match has a decision, and nothing else is named. It then carries the decisions out. For `duplicate` it posts the draft as a comment on the existing issue and uses that issue in the draft's place, as the blocker or as the follow-up. For `distinct` it files the issue with the reason recorded in the body.
4. When the result is missing or invalid after its repair turn, the default is `duplicate` of the strongest open match, and `recurrence` for a bug.

The default is the conservative one because the errors are unequal. A wrong `duplicate` makes an issue wait on one that will not unblock it; it is found when that issue closes, and the triage budget bounds it. A wrong `distinct` is a duplicate issue that stays until someone notices. The role that wrote the draft is inclined to call it distinct, so the reason is recorded where the Groomer's scheduled read of the batch report will meet it, and the share of filed issues later closed as duplicates is measured.

Superseding an issue is not offered to a role that files a blocker or a follow-up; it stays with the Groomer and the maintainer.

**What bounds repetition.**

- A crash between filing and linking is resolved by the origin marker in the filed issue's body, which names the issue it was filed for and the triage, diagnosis or investigation that asked. The search covers closed issues as well as open ones, so an issue that was filed and quickly closed is found and not filed again.
- The corpus holds admitted open issues, closed bugs, and every closed issue filed for the same issue. A draft that strongly matches one of the last asks for something already delivered that did not unblock the issue, so intake refuses it and the decision that carried it is invalid.
- Triage and diagnosis stop adding prerequisites at generation two and can move scope there only by a bounded split ([Chains of filed work](#chains-of-filed-work)), and a filed spike raises no further spike. How many issues one issue can cause to be filed is bounded by the triage budget and the [split depth](#chains-of-filed-work), by the caps on an author's follow-ups and a spike's, and, for a review's follow-ups, which have no cap of their own, by how they are filed. They are filed once per merged pull request, from the last review of the merged head only, after its checker has removed duplicates within the review and of open work and grouped the findings that one change would fix ([delivery.md](delivery.md#review-convergence)), and intake then matches each against open issues as it does any draft. A review's follow-ups therefore count the distinct work the change uncovered rather than the reviewer's verbosity. The batch cap below still holds them, and the found work filed during one release is bounded as [releases.md](releases.md#found-work) says.

**One operation.** One operation files every issue the control loop opens, triage's included, from a source issue and a batch of drafts. A draft has a title, a body in the target repository's form, a kind (`task`, `design`, `spike` or `epic`), whether a task fixes a defect, its areas, its priority if it has one, a parent, what it waits on and what waits on it, and for a task its [operator workflow](roles.md#the-operator-workflow) if any and whether it needs a plan, which the control loop files as the `no-plan` label ([delivery.md](delivery.md#which-issues-are-planned)).

**The workflow travels with the draft.** Validate the batch and score the submitted title and body as usual. A workflow cannot supply a missing acceptance section or decide a match. Persist the validated group, label choices and match decision together under the source and draft key before any write. For a new issue put the workflow before the submitted body, leaving its acceptance section intact, and include the [mark](#labels) in that same keyed create. Associate the original draft with the issue number at the create checkpoint. A closed resemblance follows this new-issue rule.

For a match to an open issue, include the proposed workflow in the existing keyed draft comment, including on an identical match with a workflow. The match keeps its body, labels, priority, parent and current workflow. Store the proposal against the standing issue separately from its original draft. [Delivery](delivery.md#from-filing-to-delivery) decides whether it fits. Several proposals cannot overwrite one another. An already filed key reuses its saved decision and payload. Neither route changes the admission, dependency or found-work rules.

- **Identity.** A draft's key is the source and a slug of up to 64 characters the drafting role gives it, which does not change when the role runs again. For a spike's follow-up the key also includes the investigation that delivered the merged report, and the 64-character limit applies to the Investigator's key alone. Retries use the same key. The store records the issue that stands for each key, open or closed, and a draft whose key it holds is neither compared nor filed. The key is also in the filed issue's origin marker, which finds the issue after a crash or a lost response; a marker in an issue any other account wrote is not read. When lookups for the marker find nothing after a create whose outcome is unknown, the draft is not filed again until the maintainer releases the Action needed hold (on the source, or on the issue the pull request works when the source is a merged pull request), because no observation tells a create that never reached GitHub from one not yet listed and the App cannot delete a second issue ([control-plane.md](control-plane.md#repeated-github-writes)). For `split` and `replace`, include the triage grant in every part key. For other triage and diagnosis, key the one draft by the history entry of the decision that asked.
- **Duplicates.** The draft is scored against the corpus of issues of the same epic-ness (an epic only with epics), without the source, the default parent's issue (below), the draft's parent and the issues the draft names in `blocked_by` or `blocks`. An issue the draft waits on, or that waits on it, is declared distinct work and cannot stand for the draft. The corpus also excludes the issues filed for drafts of this batch: the drafts of a batch are distinct work, so none is compared with another, and a repeated pass compares each draft with the corpus the first pass had. Issues under the draft's parent are compared first. A strong match is decided by steps 2 to 4. The corpus holds open issues and issues closed in the last 30 days. A draft whose best match is a closed issue is filed as a new issue whose body names the closed one, because a closed issue would drop the draft's links and schedule nothing. The open issue a `duplicate` decision names stands for the draft, gets the blocked-by links the draft needed, and gets the comment of step 3 under a marker holding the draft's key. A match is therefore visible: the comment says what the draft asked, and the source waits on the matched issue.
- **Parents.** A draft names an open epic, or an earlier draft of the batch that is an epic, or none. Only an open epic can serve as the default parent. Otherwise a draft with no named parent stands alone. An epic is filed with the issue type Epic and the first epic label when one is configured. Every label a filed issue gets is chosen as [Labels](#labels) says. Ordinary filing respects a parent someone else set and leaves a match in place. Only the recorded [split of a full epic](#splitting-a-full-epic) authorizes a move.
- **Default parent.** The operation takes, apart from the source, the issue whose parent a draft without a parent goes under: the source itself for triage, diagnosis and designs, and for follow-ups the issue the pull request closes. That issue is left out of the duplicate corpus as the source is, so a follow-up is never matched to the issue that is closing.
- **Links.** Drafts are filed in order, put under their parents, then linked. Skip proposed dependencies with a closed endpoint or identical endpoints. Before a link is added, the blocker's open blockers and the links the batch added earlier are walked with the cycle check of `issues/`; a link that would close a cycle is refused. Filing removes no dependency. Closing a blocker ends its wait and leaves the link in place, so reopening it restores the wait. [Triage](#triage) can explicitly release a dependant. Every parent, link and priority is read back before the batch counts as filed, since an accepted write is not proof.
- **Bounds and refusals.** A batch over the configured cap (20 by default) or a malformed draft is refused before any filing write. A named parent or link must refer to an open issue of the right kind, with one exception. An issue the draft waits on may also be closed as completed. Completion satisfies that dependency, so no new link is needed. A prerequisite closed for any other reason is refused. A refusal that [diagnosis](#diagnosis) cannot resolve raises Action needed with its reason on the source, or on the issue the pull request works when the source is a merged pull request. Removing the label validates the batch again under the current configuration. If it is still refused, the operation records the refusal and stops without raising another hold. The maintainer resolves any remaining placements or links and files by hand any outstanding drafts that should become issues. Retry transient failures with capped exponential backoff and jitter. A repeat finds the issue and comment by checkpoint or marker and the parent and links by reading GitHub.
- **Designer.** The design issue is the source, and the drafts of the latest designer attempt that pushed a head are filed after the merge ([Design issues](#design-issues)). In closure mode, the obsolete issue is both source and home. The designer names existing work as a move, so explicitly new drafts skip similarity matching and are keyed by the triage decision and draft key. An earlier filing that has since closed requires resolution before the source can close.
- **Follow-ups.** No pull request closes its issue: each refers to it, and the control loop closes the issue after the merge through the step that files a design's drafts. The implementer's and the fixer's results carry follow-ups as drafts, at most three by default, checked at the end of the turn with the intake checks, and a fixer's may not reuse a key in force. An implementer attempt that returns some, and a fixer whose rebase fix is pushed, keeps them with the attempt in the store and posts them before its push under the `drafts` marker, keyed by the attempt, for people to read. The follow-ups in force are those of the latest implementer attempt that pushed a head, followed by those of each fixer attempt that pushed a head after it, with the positions of each set shifted past the sets before it. The source is the merged pull request and the default parent is that of the issue it closes. The last review of the merged head adds the follow-up findings it carries, with no cap, less those its checker marked as duplicates and with each group it formed as one draft ([delivery.md](delivery.md#review-convergence)), filed in the same batch after the author's; a head no review covers adds none. A batch that still exceeds the batch cap is refused like any other, and the maintainer, who sees a change that uncovered that much distinct work, decides what to file. Nothing is filed for a pull request that closes unmerged.
- **Triage and diagnosis.** A `task` or `design` decision is filed through the operation as one draft that blocks the source. When the issue that stands for it is closed, which happens only when an issue filed earlier for the same key has since closed, a fresh decision cannot use it. For a recorded diagnosis deferral, check completion as [Diagnosis](#diagnosis) specifies. A `split` or `replace` files distinct work and skips similarity matching.

**Relation limits.** GitHub allows at most 100 blocked-by links on an issue, including links to closed blockers ([#1133](https://github.com/katl-dev/orchestrator/issues/1133)), and [100 direct sub-issues](#epics) on a parent. Check the complete list for the requested relation first, then count, including earlier additions in the batch. At the sub-issue limit a missing link under an epic starts the [epic split](#splitting-a-full-epic). At the blocked-by limit refuse the missing link through the filing hold above, naming the endpoints, count and limit. Keep the required wait unresolved. Silently omitting the link could release work too early. Pruning closed links would lose the wait on a reopened issue.

A refusal from GitHub can race that check. After a validation refusal such as HTTP 422, refresh the relation and the count. An observed link settles the write. Otherwise apply the capacity rule when GitHub reports the limit or the refreshed list is full. Record any other permanent refusal with its reason. A 422 alone does not establish capacity. Use the caller's refusal path for links outside filing, including prerequisite resolution and grooming. If an unrelated edit fills the epic again during the split, treat it as a conflict under the same refusal rule. Retry transient failures and rate limits with backoff. After a lost response observe the outcome before considering another write. Never retry an unchanged refused write as a transient error.

Only admitted issues enter the corpus ([delivery.md](delivery.md#what-a-model-may-read)), so a match shown to a model is text a trusted account wrote, and an outsider cannot suppress an issue by posting one like it.

**What becomes configuration.** `katl-queue` fixes the repository, its kind labels, the prefixes of its area and priority labels, which kinds count as bugs and the section a draft must contain. The kind and area labels become the `[labels]` table of the target configuration ([Labels](#labels)), the priority labels give way to the `[priority]` table ([Priority](#priority)), and the section and the scorer's floors its `[intake]` table ([target-repository.md](target-repository.md#intake-and-queue-data)). A draft's kind is one of seter's four and its defect mark is a flag, so intake checks a draft against seter's kinds and reads which issues are defects from the bug labels. Kindling, which uses the same package on this repository, requires "Done when".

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
| Keep calling it | Rejected by the maintainer's direction. It also leaves every target but katl without intake, and kindling's work on this repository too. |
| Make it an importable package inside `katl-dev/katl` and depend on that | Rejected. The orchestrator would depend on its target repository, and a second target would need katl. |
| Copy it and let both copies live | Rejected as the end state. Two scorers and two sets of label rules drift apart, and each decision must have one owner. Two copies are accepted for a time, from an early copy here until katl removes its own (below). |
| Move everything in one change | Rejected. Twenty thousand lines cannot be reviewed as one change, and the merge queue has no caller here until the Merge controller exists. |
| Move it by slice into this repository's packages, each slice with its tests | Chosen. |

**Where it lives.** Two packages at the top of this repository, beside `agent/`, and one command.

- `issues/`: the issue snapshot, the scorer, intake, the batch report, the dependency graph with its cycle check, and the parent and design-closure report.
- `queue/`: the Merge controller's decisions from a snapshot: whether a head may be enqueued, and what a removal from the queue was ([control-plane.md](control-plane.md#the-merge-controller)). It takes no code from `katl-queue` until a deferred behaviour is added.
- A command that exposes both to a person: subcommands of `seter`, each named when its slice lands ([human-interface.md](human-interface.md#commands)).

The controllers import these packages, and the packages import none of their callers. Each package is a core without side effects: it takes a snapshot and returns matches, the decisions still required, or the writes to make. The caller reads GitHub and carries the writes out, because the callers hold different access to GitHub (the control plane its App, the command the sign-in of whoever runs it, and kindling the maintainer's, or its own App as [kindling/github-app.md](../../kindling/github-app.md) proposes) and because the control loop must make each write repeatable in its own way. This is a place where an interface is accepted, since the GitHub access is substituted.

**Slices.** Each slice is moved with its tests, and its katl specifics become configuration.

| Slice | From `katl-queue` | Needed by |
| --- | --- | --- |
| 1a. Scoring and the strong match | `issuescore` | Triage and spikes; the Scope controller and every role that files a follow-up |
| 1b. The rest of intake | From `issueintake` the corpus and the validation of `duplicate` and `distinct` decisions, then the recurrence and audit decisions, `issuereport`, `issuegithub`, and the command | [Filing an issue](#filing-an-issue): the validated `duplicate` and `distinct` decisions, the recurrence decision and its audit issue; a person through the command |
| 2. Issue graph | `parents`, `parentsquery`, and the dependency reading in `plan` | The graph-wide cycle check, the status comment and next-issue order; the Scope controller |
| 3. Pull-request state | `world`, `blocked`, `why`, `plan`, the review records | Not moved. The first Merge controller reads the removal and its failing jobs itself, and keeps no state labels ([control-plane.md](control-plane.md#the-merge-controller)) |
| 4. Merge queue | `simulate`, `conflicts`, `stack*`, `wait`, `watch*`, `autopilot` | Not moved. The first Merge controller drives GitHub's native queue without them ([control-plane.md](control-plane.md#the-merge-controller)) |
| 5. CI upkeep | `prune`, `cicost`, `cache` | Nothing here: it stays in katl ([CI upkeep stays in katl](#ci-upkeep-stays-in-katl)) |

**Decided:** code from a later slice may be copied in earlier when work here needs it, without waiting for its slice; the copy names the file it came from, and the slice later moves onto that copy rather than writing it again. Slices 3 and 4 do not move as slices. The first Merge controller drives GitHub's native queue with none of their behaviours, and [control-plane.md](control-plane.md#the-merge-controller) names each one it leaves out and the measure that would bring it back; a behaviour brought back is copied from `katl-queue`'s source then, naming the file it came from. katl's queue subcommands are therefore not replaced by subcommands of `seter`: the Merge controller does their job for the work seter merges, and katl deletes them in its migration ([katl-migration.md](../katl-migration.md)).

Slice 1 is split because its two halves have different callers, and the split follows a seam the source already has: scoring and the strong match read only titles, bodies and states, while recurrence and audits read labels and parents and write audit issues. Slice 1a is still a move and no second implementation: 1b moves the remainder onto the same package.

**katl's copy.** Two implementations of a slice's code exist from the first copy of any of it here until katl removes its own. Nothing here calls katl's copy, wraps it or keeps the two in step: the packages here own every decision the controllers make, and removing `cmd/katl-queue`, `scripts/katl-issue`, `scripts/katl-queue` and the services that run them is katl's migration job ([katl-migration.md](../katl-migration.md)).

### CI upkeep stays in katl

`prune-runs`, `ci-cost` and `cache` tend katl's GitHub Actions. `prune-runs` cancels the runs of merge groups that GitHub's merge queue has superseded, from a workflow that a queue ref's deletion and a ten-minute schedule start. `ci-cost` reports runner-minutes and queue time by workflow and job. `cache` holds the Actions cache to the repository's cache policy from a daily workflow. Each runs in katl's own workflows with the workflow's token, and none decides anything the control loop decides: no issue, dependency, merge order or label follows from its output. They are upkeep of the infrastructure that checks the product, which the orchestrator calls and does not replace, and the orchestrator does none of their jobs: the budget measures model spend, not runner-minutes ([budget.md](budget.md)).

They therefore stay katl's, and nothing in this repository carries them. Moving them out of `cmd/katl-queue` into a command of katl's own, so that `katl-queue` can be removed whole, is a step of katl's migration ([katl-migration.md](../katl-migration.md)).

| Considered | Outcome |
| --- | --- |
| Move them last, so that `katl-queue` can be deleted whole | Rejected. Deleting it whole needs only that they leave it, not that they come here. Moving them would put code here that serves one target's CI and nothing of the control loop, and katl's scheduled workflows would need to obtain `seter` to cancel a run or prune a cache. |
| `prune-runs` moves with slice 4, because superseded merge groups follow from merges | Rejected. The Merge controller decides what merges, and cancelling the runs GitHub's queue left behind changes none of its decisions; the event that starts it reaches a workflow in katl, not the control plane. |
| Keep them in katl, in a command of its own | Chosen. |
