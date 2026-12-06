# Releases: the autonomous cycle

Status: proposal; nothing of it is built · Part of [katl-orchestrator](../north-star.md)

This design says how the orchestrator runs a release cycle without the maintainer in its path: which actions still need their authority and by what criterion, how the next release is planned, what evidence lets a candidate and a final ship, how work the orchestrator finds is filed and admitted, what bounds that loop, and how the maintainer steers it from GitHub. It settles [#64](https://github.com/katl-dev/orchestrator/issues/64). Building, qualifying, tagging and publishing stay the target repository's release tooling, which the orchestrator calls ([north star](../north-star.md), non-goals).

A target repository that configures no release tooling, as this repository does while kindling develops it, runs none of this: the Scope controller admits selected issues by rank and nothing is released.

## Requirement

The requirement is stated independently of the earlier designs.

1. A release cycle, from choosing the next release's scope to closing its milestone, runs without waiting on the maintainer.
2. An action waits for the maintainer only when a stated criterion puts it in the escalation set, and the set is small. Everything else is settled by a rule or a Decision, recorded, and carried on from (principle 7).
3. A candidate and a final ship on recorded evidence from the target repository's gates, journeys and qualification. A failed piece of evidence never ships, and what it causes needs nobody.
4. Work the orchestrator raises for itself is bounded per release, and reaching a bound has a defined outcome that needs nobody.
5. The maintainer steers from GitHub alone. Every input they use and every answer they give has a GitHub form, and the controllers act on it without an Approval.
6. While an escalation is unanswered, only what it holds waits.
7. No model reads text from an account that is not trusted ([delivery.md](delivery.md#what-a-model-may-read)).

## What exists

Nothing here is built. Before this design, [human-interface.md](human-interface.md) gated candidate and final publication, security advisories, scope changes after a cut, milestone merges and budget raises behind Approvals; [control-plane.md](control-plane.md) created a Release by maintainer approval and ended its admission rule after a cut in a Decision or the maintainer; [budget.md](budget.md) ended its step-down in an Approval to pause a lane; and no role planned a release.

`katl-dev/katl` releases with `scripts/katl-release` ([its reference](https://github.com/katl-dev/katl/blob/main/cmd/katl-release/README.md) and [release procedure](https://github.com/katl-dev/katl/blob/main/docs/development/releases.md), read 5 December 2026). Its state machine decides each step of a candidate and a final from Git and GitHub and refuses rather than guesses; versions are calendar versions with `-rc.N` candidates on a `release/<version>` branch; every release build repeats the VM regression suite and qualifies the bytes it publishes; and a final waits for a reviewer in the `release` deployment environment. Its agent team's [release role](https://github.com/katl-dev/katl/blob/main/dev/agents/roles/release.md) requires the maintainer's explicit approval of every candidate, final and advisory, and after a cut admits only a shipped defect that causes data loss, an unreachable node, a wrong-target operation or a misleading security outcome; a defect in the notes, the candidate or the Release run; and a journey gap in a shipping change. This design keeps the tooling and the admission rule and replaces the approvals.

## The escalation set

### The criterion

An action needs the maintainer's authority when, and only when, one of these holds.

1. **It cannot be undone from the repository.** Once it is taken, no later change, release or edit removes its effect, so the orchestrator could not correct its own mistake.
2. **It exceeds a limit the maintainer set.** The limits are spend, attempts, the release limits of [Bounds](#bounds), the direction that the north star's protected sections and the designs' stated requirements fix, and the orchestrator's own authority: changes to kindling and to role templates.
3. **It needs authority or access the orchestrator was not given.** A credential, something outside the repository, the orchestrator's own installation, and trust in text that an account not on the maintainer's list wrote.

Reaching a limit escalates only where the work cannot go on within it. Where a rule can stop, defer or abandon the work instead, as it does for most of the limits in [Bounds](#bounds), the rule does, and nothing escalates.

Nothing else escalates, however consequential. Consequence is bounded by evidence and limits, not by approval, and an action whose mistake a later release corrects is not irreversible.

**A final release does not meet the first test.** What it publishes can be wrong, and the remedy is the one for any defect a merged change carries: a fix and the next patch release, which katl's update and rollback carry to operators. Its tag and version number are spent, which costs nothing. Gating it would put the maintainer in every cycle, which the north star's goals rule out. What stands in for their approval is the evidence of [Candidates and the final](#candidates-and-the-final), the candidate's soak, and the hold they can place on a release at any time ([Steering](#steering)).

**A security advisory does meet it.** Publishing one discloses a vulnerability and speaks for the project on security, and neither can be withdrawn.

### The set

| Escalation | Test | How it reaches the maintainer | What waits meanwhile |
| --- | --- | --- | --- |
| Publishing a security advisory | 1 | The App updates the draft advisory that a final release resolves, as the target's tooling does, and a notification links it. The maintainer publishes it from the advisory's page, or closes it. The App never publishes one | That advisory. The release has shipped and the next cycle runs |
| Merging a change to a protected section of the north star | 2, direction | Action needed on the pull request with the changed text quoted; removing the label approves that head ([issues.md](issues.md#design-issues)) | That pull request and what waits on its issue |
| A choice that changes the north star or a stated requirement | 2, direction | A `maintainer` need: Action needed with the options and a recommendation ([issues.md](issues.md#the-maintainer-need)) | That issue and what waits on it |
| Merging a change to kindling or to a role template | 2, the orchestrator's authority | The maintainer merges it ([issues.md](issues.md#changes-to-kindling-are-merged-by-the-maintainer), [roles.md](roles.md#changing-a-template)) | That pull request |
| A WorkItem at its spend cap | 2, spend | Action needed in the spend category. Removing the label releases the item, and its spend counts afresh from the release | That item |
| Spent attempts and triages, or a mechanical cause | 2, attempts | Action needed with the triager's statement or a fixed one ([issues.md](issues.md#triage)) | That item |
| Two releases abandoned in a row | 2, releases | Action needed on the next release's issue ([Abandoning a version](#abandoning-a-version)) | That release's cut. Work on its issues continues |
| Access, a credential, something outside the repository, the orchestrator's installation | 3 | A `maintainer` need: Action needed | That item |
| Waiting work that no registered runner can take | 3, installation | A notification, since no issue owns it ([human-interface.md](human-interface.md)) | That work |
| Vouching for an issue from an account that is not trusted | 3, trust | Nothing is sent. The issue is listed as waiting ([Outside issues](#outside-issues)) | That issue |

An **Approval** is an escalation that authorises one action: publishing an advisory, or merging a head that changes a protected section. Every other row is a hold on an item. Approvals and holds appear on GitHub as [Action needed](issues.md#action-needed), with four exceptions: the advisory, whose content must stay private until it is published; a change to kindling or a role template, which waits as `kindling/maintainer-merge` shows; the runner row, which has no issue; and an outside issue, which simply stays unadmitted.

### What replaces each gate

| Gate before this design | Replaced by |
| --- | --- |
| A Release created by maintainer approval | The Release controller opens the next release when the release in work is cut, or at start when none is open, and the Release planner plans it ([Planning](#planning)) |
| Candidate publication, an Approval | A rule over recorded evidence ([Evidence](#evidence)) |
| Final publication, an Approval | The same rule, after the candidate's soak, with the hold as the maintainer's stop |
| Security advisory, an Approval | Kept, and answered on the advisory itself |
| Scope change after a cut, an Approval; the admission rule ending in a Decision or the maintainer | Admission by the finding's source where the source decides, otherwise an admission Decision whose default is to admit. The cap on admissions after a cut ends in abandoning the version, not in the maintainer ([Admission](#admission)) |
| Milestone merge, an Approval | A rule: the cut moves unfinished issues to the next release, and abandoning a version moves all of them |
| Budget raise, an Approval | A pool past its pacing waits for its reset; an item at its cap is the spend escalation above; a configured cap changes in configuration |
| Pausing a lane, an Approval at the end of budget.md's step-down | Holding new work until the pool resets, while work in flight finishes |
| A Decision that escalates to an Approval at its deadline | A Decision takes its default at its deadline. It answers `maintainer` only for a question in the escalation set |

| Considered | Outcome |
| --- | --- |
| Every candidate, final and advisory behind an Approval, as katl's release role has it | Rejected. The maintainer becomes a step in every cycle. |
| Final publication behind an Approval and candidates unattended, as the issue first proposed | Rejected. A final is a step of every cycle, its defects are corrected by the next release, and the soak and the hold give the maintainer the same power to stop it with nothing waiting on them. |
| Every gate a Decision with a default and a deadline that the maintainer may answer first | Rejected for gates that evidence settles: a deadline's "yes" adds nothing to the evidence, and a maintainer who must answer before a deadline to be heard is in the path. Kept for questions of judgment, such as admission after a cut. |
| The App publishes an advisory once the final is out | Rejected: it cannot be undone. |
| Three tests; evidence, soak and hold for releases; advisories and limits escalate | Chosen. |

## The cycle

```mermaid
stateDiagram-v2
  [*] --> Planning
  Planning --> Working: plan applied
  Working --> Cut: cut rule holds
  Cut --> Candidate: evidence holds
  Candidate --> Soaking: candidate published
  Soaking --> Candidate: admitted fix reaches the branch
  Soaking --> Final: soak passed and evidence holds
  Final --> [*]: milestone closed
  Cut --> Abandoned
  Candidate --> Abandoned
  Soaking --> Abandoned
  Abandoned --> [*]
```

At most two releases are open: the one in work, before its cut, and the one cut before it, on its way to a final. Cutting a release opens and plans the next, so the lanes have planned work again as soon as the cut release stops taking new scope.

Each release has two records on GitHub, both written by the App: a milestone `v<version>` with a due date, and a **release issue** in that milestone. The release issue's body is the plan; its comments hold the evidence of each publishing step and a status comment; its ledger holds the attempts charged to the release ([control-plane.md](control-plane.md#the-ledger)). The maintainer steers a release on its issue.

## Planning

**When.** The Release controller opens a release when the release in work is cut, or when no release is open. It takes the version from the target's next-version operation, creates the milestone with a due date one `release.cadence` ahead (four weeks to start), opens the release issue and starts the Release planner. A release with nothing to plan is opened anyway, and its cut waits for merged work.

**The Release planner** is a role ([roles.md](roles.md)) that chooses and orders a release's issues. It runs on `claude/opus/medium`, then `codex/sol/medium`, on a read-only checkout of the default branch, with the tracker tools and, as an authoring role under principle 10, the network and its harness's web tools: a release of katl may follow an upstream release whose date is on the web. It judges no code change, so the reason the reviewers have no web tools does not apply.

Its brief, which code builds, holds:

- the **candidates**: every open, admitted issue of a selected kind that no other open release's milestone holds and that is neither skipped nor held, each with its number, kind, priority, lane, whether the maintainer or the App filed it and from what, its open blockers, and the number of selected issues that wait on it;
- the issues the maintainer has put in this milestone;
- the maintainer's comments on this release's issue and those on the previous release's issue since it was planned, which are how the maintainer gives direction in words ([Steering](#steering));
- the found work that was not filed during the previous release ([Bounds](#bounds));
- for each of the last three releases, how many issues were planned, closed, moved on at the cut and admitted after it;
- the capacity, the configured `release.size` (twenty issues to start).

The north star and the designs are in its checkout.

**Its result**, by the types of [delivery.md](delivery.md#what-a-result-may-cause):

| Field | Type | Meaning |
| --- | --- | --- |
| `status` | Choice: `plan` or `stopped` | `stopped` carries the usual need |
| `issues` | List of at most `release.size`: an Issue reference and a Line of reason | The release's issues, in order |
| `drafts` | List of at most three: a Choice of `task` or `design`, a Line for the title, Prose for the body, and Issue references to the planned issues that wait for it | Work that a planned issue needs and no issue holds. Each is found work |
| `summary` | Prose | What the release is for, for the release issue |

**What code does with it.** It validates the result, with the agent layer's one repair turn: each issue is one of the candidates, none repeats, and their number is within capacity. It files the drafts through [intake](issues.md#filing-an-issue), which may resolve each to an existing issue. It then completes the plan without asking anyone: every issue the maintainer put in the milestone and every candidate at the top priority are added where the planner left them out, after the planner's issues and in rank order; every open blocker of a planned issue is placed before it, as a design issue or spike that blocks selected work already is ([issues.md](issues.md#design-issues)); and the plan is cut to capacity from its tail, never dropping an issue the maintainer placed or one at the top priority. Finally it sets each issue's milestone and writes the release issue's body: the order, rendered from the Issue references, and the summary under a heading. The Scope controller's plan order is that body.

**Default.** When the planner stops, or its result is still invalid after repair, code plans alone: the candidates in rank order, as kindling ranks ready issues ([issues.md](issues.md#12b-ready-issues-take-slots-by-rank-kindling-now)), completed and cut as above. A release never waits for a model.

**Re-planning.** A comment the maintainer adds to the release issue before the cut runs the planner again with that comment in its brief, at most `release.replans` times per release (three to start). The new plan replaces the order and the issues the App placed in the milestone. An issue the maintainer placed stays, and so does one whose work has started, since a lane never interrupts work. Past the limit, the maintainer's comments reach the next release's planner.

The plan is not reviewed, for the reason a design or an issue's plan is not ([delivery.md](delivery.md#delivery-loop)): its errors are an order of work, which the maintainer corrects by steering and the next plan corrects anyway.

| Considered | Outcome |
| --- | --- |
| The Groomer plans | Rejected. The Groomer updates issues one at a time on a cheap profile; a plan weighs the whole backlog against the maintainer's direction. |
| Code alone ranks | Kept as the default. As the only planner it cannot read the maintainer's comments as direction or see that issues belong together. |
| The maintainer plans each release | Rejected: routine work. |
| A Release planner whose result code completes, with code's rank as the default | Chosen. |

## Working and the cut

The Scope controller admits the release's issues as WorkItems in plan order, the top priority first, once their blockers have merged ([control-plane.md](control-plane.md#controllers)). It admits an issue no release holds only when it blocks one that a release holds.

**The cut rule.** The release in work is cut when it is not held and either every issue in its milestone is closed, or its due date has passed and every open issue in it at the top priority is closed. The cut revision is the newest head of the default branch whose required checks passed. A release with no change merged since the previous final is not cut, and its due date moves one cadence on.

**At the cut**, the Release controller calls the target's cut operation, then opens and plans the next release, then moves every issue still open in the cut release's milestone, other than those at the top priority, to the next release's milestone. Work in flight on a moved issue continues and ships in the next release. These moves are the milestone merges that used to need an Approval; the milestone is GitHub's record of them, and a comment on the release issue lists them.

## Admission

### Found work

**Found work** is an issue the App files that no open issue waits on when it is filed: a reviewer's or implementer's follow-up, an architecture review's `issue`, a journey surprise that reproduces without blocking its change, a journey gap, a flake, and a Release planner's draft. An issue filed to unblock another, by triage or by a spike's grooming, is not found work: the triage budget and the follow-up cap already bound it, and its dependant needs it.

Found work is filed through intake ([issues.md](issues.md#filing-an-issue)) and gets, without a model call of its own:

- **a priority**, from a Choice in the result of the role that drafted it, over the configured priorities without the top one, or the configured default for found work where the result has none. Only the maintainer gives the top priority, apart from what admission after a cut makes a release blocker.
- **a lane**, copied from the issue or pull request it came from, as its `area/*` labels are.

The scheduled Groomer may later change the priority or lane of an issue the App filed, never to the top priority and never a label the maintainer set.

**Before the cut**, found work at or above `release.admit_priority` (the second priority to start) joins the release in work, after its planned issues, while fewer than `release.found_admitted` found issues (ten to start) have joined it. Otherwise it gets no milestone, and the next Release planner sees it among the candidates.

### After the cut

A cut release takes only fixes for defects in itself. A finding against the cut release's branch or candidate is admitted as follows, and anything else found after the cut is found work for the release in work.

| Finding | Admitted by |
| --- | --- |
| A build, qualification or Release run that failed and was judged `real`, or whose retry also failed ([What a failure causes](#what-a-failure-causes)) | Rule: a defect in the candidate or the Release run |
| The Release-notes check's corrections | Rule: a defect in the notes |
| A change shipping in the release that has no passing journey | Rule: a journey gap |
| A reproduced journey surprise on the candidate, or another defect observed on the release branch | An admission Decision |
| An issue the maintainer puts in the cut release's milestone | The maintainer's act. No Decision, and it does not count against the cap |

**The admission Decision** reads the finding's issue, its evidence and the release's list of changes, and returns a Choice of one of the target repository's configured admission categories, which for katl are the shipped-defect categories of its release role, or `defer`, with a Line of reason. `defer` sends the finding to the release in work as found work. At its deadline, or with no valid answer, the default is to admit. The two errors are unequal: a wrong admission costs a fix and a candidate, within the cap below, while a wrong deferral ships a defect such as data loss in a final. The Scope controller asks it; nothing asks the maintainer.

**An admitted finding is a release blocker.** It joins the cut release's milestone, is scheduled as the top priority and skips the batch window ([delivery.md](delivery.md#agent-boundary)). Its fix merges to the default branch like any change, and the Release controller then carries the fix's commits to the release branch as a backport pull request: the runner applies them, a conflict goes to the resolver and a failed check to the fixer ([delivery.md](delivery.md#review-findings), finding 5), and the backport is re-checked and merged like a rebased head. The finding is resolved for the release when its backport has merged.

**The cap.** When admissions after the cut, not counting the maintainer's, would exceed `release.post_cut_admitted` (five to start), the release is abandoned ([Abandoning a version](#abandoning-a-version)) instead. A release that keeps finding defects in itself is not converging, and its fixes reach operators sooner in the next release cut from the default branch than in a long line of backports.

## Candidates and the final

The target's release tooling decides the steps within a candidate or a final, reports them through its status operation, and refuses what it cannot do. The Release controller decides when to cut, when evidence suffices to take the next publishing step, and what a failure causes; it never re-derives a step the tooling decides.

### Evidence

| Evidence | Candidate | Final | Source |
| --- | --- | --- | --- |
| The release branch head's required checks passed | Yes | Yes | The target's CI |
| The built bytes qualified: the target's qualification, attestations and checksums | Yes | Yes, for the final's own build, which the tooling checks is equivalent to the candidate's | The target's status operation |
| Every user-facing change in the release has a passing journey ([journeys.md](journeys.md)) | Yes | Yes | The target's journeys gate |
| Release qualification's own journeys passed on the candidate at the head | | Yes | Journey runner and judge ([journeys.md](journeys.md)) |
| The Release-notes check found no correction for this version and head | Yes | Yes | Release-notes check |
| Every admitted finding's backport has merged | Yes | Yes | GitHub |
| A candidate at the head has been published for `release.soak` (48 hours to start) and nothing was admitted since | | Yes | GitHub's release times and the milestone |
| The target's confirmation of the final | | Yes | The target's operation |
| The release issue is not held | Yes | Yes | GitHub |

**Recorded before it is used.** Before a publishing step, the Release controller posts the evidence as a comment on the release issue, under a marker keyed by the version, the step and the head, with each item and its link. The step is taken only once that comment is on GitHub, so after a store loss the evidence of a published step is read back and not recomputed. A candidate's comment also states when its final becomes due, which is the maintainer's window to hold it; GitHub notifies those watching the issue of a new comment, and nothing is pushed.

**The target's own approval step.** katl's final publication waits for a reviewer in its `release` environment. That is the target's gate, and the orchestrator neither works around it nor treats it as its own Approval. For katl's cycle to run unattended, that environment's required reviewer gives way to a [custom deployment protection rule](https://docs.github.com/en/actions/how-tos/deploy/configure-and-manage-deployments/create-custom-protection-rules) that the App answers from the evidence comment, a change in `katl-dev/katl` made in migration phase 5 ([migration.md](migration.md)). Until then a katl final waits there, and the release issue's status comment says so.

### What a failure causes

| Failure | What follows |
| --- | --- |
| A build, qualification or Release run fails | The Journey judge reads the run's evidence, cut by the Log reader. `flake` or `environment` retries the step once per candidate, with the judge's reason as the tooling's retry reason. `real`, or a failed retry, is filed as a release blocker admitted by rule |
| The journeys gate reports outstanding work | The candidate waits; the WorkItem controller runs the missing journeys, and a failing one is a fix round on its WorkItem ([journeys.md](journeys.md)) |
| A qualification journey reproduces a surprise on the candidate | The admission Decision |
| The Release-notes check returns corrections | One release blocker, admitted by rule, whose body lists them |
| The tooling refuses in a way it marks terminal, as katl's does when "the exit is the next version" | The version is abandoned |
| The tooling refuses otherwise | The next pass reads its status again. A refusal that persists for a day is filed as a release blocker that quotes it, admitted by rule and worked like any other |

None of these opens an Approval, and a failed step publishes nothing.

### The Release-notes check

The role runs before each publishing step on the notes the target's tooling generates for the version. It returns a list of at most ten **corrections**, each a Prose statement of what is wrong and what it should say, with a Location when the source of the wrong text is a file in the release branch's tree. Code files them as one release blocker, as above, whose fix changes the notes' source on the default branch and is backported. This is the type [delivery.md](delivery.md#what-a-result-may-cause) left to this design.

### Abandoning a version

A version is abandoned when the tooling refuses terminally, when admissions after the cut reach their cap, or when the maintainer closes the release issue as not planned. When no later release is open, as when the maintainer abandons the release in work, the Release controller opens and plans one first. It then moves every open issue in the milestone to the next release's milestone, posts a closing comment that says why, closes the release issue as not planned if the maintainer has not, and closes the milestone. A published candidate stays published; katl's tooling allows abandoning a version after one.

When two releases in a row are abandoned, the next one is held: its issue becomes Action needed, with a statement that names both and why each was abandoned, and it is not cut until the maintainer removes the label. Its issues are still worked.

### Advisories

After a final publishes, the target's tooling reports the draft security advisories the release resolves. For each, the Release controller updates the draft as the tooling's procedure does, and a notification gives the maintainer its link. The maintainer publishes it from GitHub, or closes it. No public comment names it, since a draft advisory is private until published. The Approval is open while the draft is a draft, and GitHub's advisory state is its record.

The orchestrator never works a fix under embargo. It works only in the public repository, so a vulnerability reaches it as an issue a trusted account filed, or as a fix the maintainer has already merged; a private fork of an advisory is outside the repository and the maintainer's.

## Bounds

| What could grow | Bound | At the bound |
| --- | --- | --- |
| All spend | Each pool's pacing ([budget.md](budget.md)) | New work waits for the pool's reset |
| Spend on one item | Its lane's cap for its risk class | The spend escalation |
| Issues one result drafts | The result's list caps, five follow-ups and three planner drafts ([delivery.md](delivery.md#what-a-result-may-cause)) | The result is invalid and gets the repair turn |
| Duplicates | Intake's scorer and its duplicate decision ([issues.md](issues.md#filing-an-issue)) | The draft becomes a comment on the issue it duplicates |
| Chains of raised work | Filed issues are not triaged; a filed spike raises no spike ([issues.md](issues.md#bounds)) | |
| Found work filed during one release, from its planning to its final or abandonment | `release.found_filed`, thirty to start | The draft is not filed. The release issue's status comment lists it by title and by a link to where it came from, and the next Release planner reads that list and may draft from it within its own three |
| Found work that joins the release in work before its cut | `release.found_admitted`, ten to start | It waits for the next plan |
| Admissions after a cut, not counting the maintainer's | `release.post_cut_admitted`, five to start | The version is abandoned |
| Releases abandoned in a row | Two | The escalation above |
| Re-plans of one release | `release.replans`, three to start | The maintainer's further comments reach the next plan |
| A release's scope and length | `release.size` and `release.cadence` | The plan is cut to capacity; the due date cuts what has merged |

A list the status comment holds is bounded too: it is rewritten in place, and a release's list holds at most what its drafting results could return before the release ends, which the budget bounds.

The starting values are guesses that the measures tune. Each is configuration, which is how the maintainer sets the limits that bound the loop.

## Steering

The maintainer steers through GitHub, and each input is something a controller reads on its next pass, woken by the webhook and found again by the resync. None needs an Approval, and none is a command parsed from text.

| Input | Effect |
| --- | --- |
| Put an issue in a release's milestone | It is in that release. A plan keeps it, the cut never moves it on, and after a cut it is admitted without a Decision or the cap |
| Take an issue out of a milestone, or move it to another | It leaves the release, and no plan of that release puts it back |
| A priority label | Orders planning and admission. The top priority goes first, and an open issue at the top priority holds its release's cut. The App never changes a priority the maintainer set |
| A lane label | Moves the issue between lanes ([control-plane.md](control-plane.md#lanes)) |
| `kindling/skip` | The issue is never planned or worked |
| A blocked-by link | The issue waits for its blocker ([issues.md](issues.md#states)) |
| A hold, `kindling/action-needed` added by hand, on an issue or pull request | Nothing is done with it until the label is removed ([issues.md](issues.md#action-needed)) |
| A hold on a release issue | The release takes no step: no plan, cut or publication. Work on its issues continues |
| A hold on a lane's issue | The lane starts nothing new and finishes what is in flight |
| Close a release issue as not planned | The version is abandoned |
| A milestone's due date | Moves its release's cut |
| A comment on an issue | Goes into the next brief of every attempt on that issue |
| A comment on a release issue | Re-plans the release before its cut, and is read by the next release's planner |
| Configuration: lanes, caps, cadence, soak, admission categories, priorities | Read when it changes |

**A lane's issue** is one issue per lane that the App opens and keeps open, so that holding a lane has a GitHub form; the one-word hold is the same label and the same rule as everywhere else. It is the GitHub form of `katlop pause` ([control-plane.md](control-plane.md#fields-and-their-sources), the maintainer's writes).

**Whose act counts.** A label, milestone or closing counts as steering only when GitHub's record of the event names the App or an account on the maintainer's list, compared by ID as admission compares them ([delivery.md](delivery.md#what-a-model-may-read)). An act by any other account with triage rights is ignored and shown in the status comment, so nobody else steers the orchestrator. When the actor cannot be established the act is ignored, as admission fails closed.

## Answering off the network

The CLI reaches the control plane only from a network that reaches the internal gateway ([deployment.md](deployment.md#transport-and-routes)), and the maintainer needs it for nothing.

- **Every escalation is answered on GitHub.** A hold or an Approval on an issue or pull request is answered by removing `kindling/action-needed`; where the statement offers a choice, the maintainer writes it in a comment first, which is admitted text and goes into the next brief ([issues.md](issues.md#action-needed)). An advisory is answered on its own page. `katlop approve` and `decide` can record a choice, as a comment from the App, and take effect only once it is on GitHub ([control-plane.md](control-plane.md#fields-and-their-sources)); the label itself is removed only by the maintainer, on GitHub.
- **Every steering input is on GitHub**, as above, and so is every record the maintainer reads: the release issue, its plan and evidence, the status comments and the ledgers.
- **Decisions never wait for the maintainer.** A Decision is answered by its role, or takes its default at its deadline. The maintainer may answer one through the API before then, and otherwise overrides an outcome by steering.

**What an unanswered escalation does meanwhile.** Only what it holds waits, as the escalation set's last column says, and waiting costs nothing. An Approval has no deadline and no default, because one with a default would be a Decision. It is notified once, when it is opened, and stays listed by `katlop watch` and by GitHub's filter on the label until it is answered.

## Outside issues

**Decided here: an issue from an account that is not trusted waits for the maintainer's readiness label, and no role reads it first.** The quarantined role that [delivery.md](delivery.md#untrusted-text) describes is not built.

- Trust is the maintainer's to give (test 3). A quarantined role could sort and prioritise an outside issue by fixed-set answers, but no answer of its could admit the issue's text, so nothing could be worked from it without the maintainer either way. It would order the maintainer's reading and not remove it.
- An outsider can file without limit, so a model call per outside issue is spend that an outsider controls, and a role steered by the text it reads could make every outside issue look urgent, which would turn its answers into notifications the maintainer learns to ignore.
- A security report belongs in a private advisory, where katl's README already sends it, and not in a public issue.

So the orchestrator writes nothing on an outside issue and sends no notification for it. `katlop status` lists the outside issues that wait, each with the admitted issues that intake's scorer, which is code and no model, ranks nearest to it. Once the maintainer applies the readiness label, the issue is admitted and planned like one they filed. How many outside issues wait and for how long is measured, and the quarantined role is reconsidered when that number makes reading them a burden.

## The record on GitHub

The Release resource's phase is a projection, like a WorkItem's ([control-plane.md](control-plane.md#phase-is-a-projection)), computed from the milestone, the release issue, the release branch, the target's status operation and the evidence comments. The first rule that holds gives the phase:

1. The release issue is closed as not planned, or the version is being abandoned: abandoned, to finish the moves and closings.
2. The final is published: done, to close the issue and the milestone and to prepare advisories.
3. The release issue carries `kindling/action-needed`: held.
4. The release issue has no plan: planning.
5. No release branch exists: working, cut when the cut rule holds.
6. An admitted finding's backport has not merged: waiting for it.
7. No candidate is published at the branch head: candidate, whose next step the target's status gives.
8. The candidate at the head has not stood its soak: soaking.
9. Otherwise: final.

| Write | How a repeat is detected |
| --- | --- |
| The release issue | Its marker holds the version, and it is searched for among open and closed issues before one is opened |
| The milestone | Found by its title |
| Milestones on issues, moves at the cut and on abandoning | Already-set semantics |
| The plan, as the release issue's body | Rewritten only when the rendering differs |
| The evidence comment | Its marker holds the version, the step and the head |
| A publishing step, a cut and a backport | The target's tooling succeeds without acting when the step is already done, which its contract requires; a backport pull request is found by its branch, a function of the finding and the release |
| A release blocker filed from a failure | Its origin marker names the release, the step and the head |
| A lane's issue | Its marker holds the lane's name |
| An advisory update | It writes the fields the tooling computes, so a repeat writes the same values |

An attempt for a release, the Release planner's, the Release-notes check's, and the Journey judge's on a release run, is charged to the release issue's ledger.

## The target repository's contract

The contract of [control-plane.md](control-plane.md#review-findings), proposal 3, gains release operations, each a configured command with JSON out against a schema this repository owns: the next version; cut, given a version and a revision; the status of a version, with its candidates, their qualification and publication, the next step, and any refusal marked terminal or not; advance a version by one step, given an optional retry reason; the journeys gate; the generated notes of a version; the confirmation of a final; and the draft advisories a published version resolves, with the update each needs. Each operation must succeed without acting when its step is already done. katl fulfils them with `scripts/katl-release` and its subcommands. The configuration beside them holds the admission categories, each a Choice value with the text the admission Decision is given, the priorities in order, and the `release.*` limits.

## Measures

Releases finished and abandoned, days from plan to final, candidates per release, admissions after the cut by source and by the Decision's answer, defects found in a final after it shipped by the stage that could have caught them, found work filed, joined and not filed per release, the share of each plan that was found work, the share of planned issues closed by the cut, and outside issues waiting and their age. Defects found after a final, against the soak and the post-cut cap, are what tune those two values.

## Open questions

- Every starting value here, from the cadence to the caps, is unmeasured. katl's own pace under its agent team is the first evidence to set them from.
- Whether the Journey judge suits a failed Release run, whose evidence is a CI log rather than a recorded journey, or whether that classification is a Decision of its own.
- Whether katl's `release` environment can rely on a custom deployment protection rule from the App alone, and whether the App then needs any permission beyond those it has. This is to be confirmed when katl makes the change.
