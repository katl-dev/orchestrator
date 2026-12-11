# Releases: the autonomous cycle

Status: proposal · Part of [katl-orchestrator](../north-star.md)

This design says how the orchestrator runs a release cycle without the maintainer in its path: which actions still need their authority and by what criterion, how the next release is planned, what evidence lets a candidate and a final ship, how work the orchestrator finds is filed and admitted, how each release is looked back on for what recurs, what bounds that loop, and how the maintainer steers it from GitHub. It settles [#64](https://github.com/katl-dev/orchestrator/issues/64). Building, qualifying, tagging and publishing stay the target repository's release tooling, which the orchestrator calls ([north star](../north-star.md), non-goals).

A target repository that configures no release tooling, as this repository does, runs none of this: the Scope controller admits selected issues by rank and nothing is released. When its configuration also names a milestone, seter works that milestone until none of its issues is workable ([Working a named milestone](#working-a-named-milestone)).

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

`katl-dev/katl` releases with `scripts/katl-release` ([its reference](https://github.com/katl-dev/katl/blob/main/cmd/katl-release/README.md) and [release procedure](https://github.com/katl-dev/katl/blob/main/docs/development/releases.md), read 5 December 2026). Its state machine decides each step of a candidate and a final from Git and GitHub and refuses rather than guesses; versions are calendar versions with `-rc.N` candidates on a `release/<version>` branch; every release build repeats the VM regression suite and qualifies the bytes it publishes; and a final waits for a reviewer in the `release` deployment environment. Its agent team's [release role](https://github.com/katl-dev/katl/blob/main/dev/agents/roles/release.md) requires the maintainer's explicit approval of every candidate, final and advisory, and after a cut admits only a shipped defect that causes data loss, an unreachable node, a wrong-target operation or a misleading security outcome; a defect in the notes, the candidate or the Release run; and a journey gap in a shipping change. This design keeps the tooling and the admission rule and replaces the approvals.

## The escalation set

### The criterion

An action needs the maintainer's authority when, and only when, one of these holds.

1. **It cannot be undone from the repository.** Once it is taken, no later change, release or edit removes its effect, so the orchestrator could not correct its own mistake.
2. **It exceeds a limit the maintainer set.** The limits are spend, attempts, the release limits of [Bounds](#bounds), the direction that the north star's protected sections and the designs' stated requirements fix, and the orchestrator's own authority: changes to its own paths, role templates included.
3. **It needs authority or access the orchestrator was not given.** A credential, something outside the repository, the orchestrator's own installation, and trust in text that an account not on the maintainer's list wrote.

Reaching a limit escalates only where the work cannot go on within it. Where a rule can stop, defer or abandon the work instead, as it does for most of the limits in [Bounds](#bounds), the rule does, and nothing escalates.

Nothing else escalates, however consequential. Consequence is bounded by evidence and limits, not by approval, and an action whose mistake a later release corrects is not irreversible.

**A final release does not meet the first test.** What it publishes can be wrong, and the remedy is the one for any defect a merged change carries: a fix and the next patch release, which katl's update and rollback carry to operators. Its tag and version number are spent, which costs nothing. Gating it would put the maintainer in every cycle, which the north star's goals rule out. What stands in for their approval is the evidence of [Candidates and the final](#candidates-and-the-final), the candidate's soak, and the hold they can place on a release at any time ([Steering](#steering)).

**A security advisory does meet it.** Publishing one discloses a vulnerability and speaks for the project on security, and neither can be withdrawn.

### The set

| Escalation | Test | How it reaches the maintainer | What waits meanwhile |
| --- | --- | --- | --- |
| Publishing a security advisory | 1 | The App updates the draft advisory that a final release resolves, as the target's tooling does, and a notification links it. The maintainer publishes it from the advisory's page, or closes it. The App never publishes one | That advisory. The release has shipped and the next cycle runs |
| Merging a change to a protected section of the north star | 2, direction | Action needed on its issue and the pull request with the changed text quoted; removing the label from both approves that head ([issues.md](issues.md#design-issues), [On the pull request](issues.md#on-the-pull-request)) | That pull request and what waits on its issue |
| A choice that changes the north star or a stated requirement | 2, direction | A `maintainer` need: Action needed with the options and a recommendation ([issues.md](issues.md#the-maintainer-need)) | That issue and what waits on it |
| Merging a change to the orchestrator's own paths, role templates included | 2, the orchestrator's authority | The maintainer approves it with a review, or merges it ([issues.md](issues.md#the-maintainer-approves-them), [roles.md](roles.md#changing-a-template)) | That pull request |
| A WorkItem at its spend cap | 2, spend | Action needed in the spend category. Removing the label releases the item, and its spend counts afresh from the release | That item |
| Spent attempts and triages, or a mechanical cause | 2, attempts | Action needed with the triager's statement or a fixed one ([issues.md](issues.md#triage)) | That item |
| Two releases abandoned in a row | 2, releases | Action needed on the next release's issue ([Abandoning a version](#abandoning-a-version)) | That release's cut. Work on its issues continues |
| Opening a release issue whose create stayed unconfirmed through its lookups | 2, direction: one release issue per version | Action needed on the control issue with a fixed statement ([An unconfirmed release issue](#an-unconfirmed-release-issue)) | That release, and the admission of new work. Work in flight finishes and the release cut before it publishes |
| Access, a credential, something outside the repository, the orchestrator's installation | 3 | A `maintainer` need: Action needed | That item |
| Waiting work that no registered runner can take | 3, installation | A notification, since no issue owns it ([human-interface.md](human-interface.md)) | That work |
| Vouching for an issue from an account that is not trusted | 3, trust | Nothing is sent. The issue is listed as waiting ([Outside issues](#outside-issues)) | That issue |

An **Approval** is an escalation that authorises one action: publishing an advisory, or merging a head that changes a protected section. Every other row is a hold on an item. Approvals and holds appear on GitHub as [Action needed](issues.md#action-needed), with four exceptions: the advisory, whose content must stay private until it is published; a change to the orchestrator's own paths, which waits for the maintainer's approving review as `kindling/maintainer-merge` shows; the runner row, which has no issue; and an outside issue, which simply stays unadmitted.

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
| Pausing a team's work, an Approval at the end of budget.md's step-down | Holding new work until the pool resets, while work in flight finishes |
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
  Final --> Washup: milestone closed
  Cut --> Abandoned
  Candidate --> Abandoned
  Soaking --> Abandoned
  Abandoned --> Washup: milestone closed
  Washup --> [*]: report posted
```

At most two releases are open: the one in work, before its cut, and the one cut before it, on its way to a final. Cutting a release opens and plans the next, so planned work is ready again as soon as the cut release stops taking new scope. A release that ends, by its final or by abandoning its version, is then washed up: one worker reads what the store recorded during it and files what recurs across its items as found work for the release in work ([The washup](#the-washup)). Nothing waits on a washup.

Each release has two records on GitHub, both written by the App: a milestone `v<version>` with a due date, and a **release issue** in that milestone. The release issue's body is the plan; its comments hold the evidence of each publishing step and a status comment; its status comment shows the attempts charged to the release, which the store keeps ([control-plane.md](control-plane.md#what-github-shows)). The maintainer steers a release on its issue.

## Planning

**When.** The Release controller opens a release when the release in work is cut, or when no release is open. When no release is open and the configuration names a milestone, it adopts that milestone instead ([Working a named milestone](#working-a-named-milestone)). Otherwise it takes the version from the target's next-version operation, creates the milestone with a due date one `release.cadence` ahead (seven days to start, [Starting values](#starting-values)), opens the release issue and starts the Release planner. A release with nothing to plan is opened anyway, and its cut waits for merged work.

**The Release planner** is a role ([roles.md](roles.md)) that chooses and orders a release's issues. It runs on `claude/opus/medium`, then `codex/sol/medium`, on a read-only checkout of the default branch, with the tracker tools and, as an authoring role under principle 10, the network and its harness's web tools: a release of katl may follow an upstream release whose date is on the web. It judges no code change, so the reason the reviewers have no web tools does not apply.

Its brief, which code builds, holds:

- the **candidates**: every open, admitted issue of a selected kind that no other open release's milestone holds and that is neither skipped nor held, each with its number, kind, priority, whether the maintainer or the App filed it and from what, its open blockers, and the number of selected issues that wait on it;
- the issues the maintainer has put in this milestone;
- the maintainer's comments on this release's issue and those on the previous release's issue since it was planned, which are how the maintainer gives direction in words ([Steering](#steering));
- the found work that was not filed during the previous release ([Bounds](#bounds));
- the report of the latest washup, and among the candidates, each issue a washup filed is shown as filed by the washup of its release ([The washup](#the-washup));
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

**Default.** When the planner stops, or its result is still invalid after repair, code plans alone: the candidates in rank order ([issues.md](issues.md#states)), completed and cut as above. A release never waits for a model.

**Re-planning.** A comment the maintainer adds to the release issue before the cut runs the planner again with that comment in its brief, at most `release.replans` times per release (three to start). The new plan replaces the order and the issues the App placed in the milestone. An issue the maintainer placed stays, and so does one whose work has started, since admitted work is never interrupted ([control-plane.md](control-plane.md#the-work-order)). Past the limit, the maintainer's comments reach the next release's planner.

The plan is not reviewed, for the reason a design or an issue's plan is not ([delivery.md](delivery.md#delivery-loop)): its errors are an order of work, which the maintainer corrects by steering and the next plan corrects anyway.

| Considered | Outcome |
| --- | --- |
| The Groomer plans | Rejected. The Groomer updates issues one at a time on a cheap profile; a plan weighs the whole backlog against the maintainer's direction. |
| Code alone ranks | Kept as the default. As the only planner it cannot read the maintainer's comments as direction or see that issues belong together. |
| The maintainer plans each release | Rejected: routine work. |
| A Release planner whose result code completes, with code's rank as the default | Chosen. |

## Working a named milestone

**Decided here: the target configuration names the milestone seter works, by title, and with no release configuration seter works that milestone's open issues until none is workable, plans no release and cuts nothing.** This is how seter first develops katl: the maintainer names a milestone that already exists, such as katl's `v2026.12.0` with its 107 open issues, and seter works through it while katl's releases are still cut by other means.

**How it is selected.** The key `scope.milestone` of the target configuration ([target-repository.md](target-repository.md#the-file)) holds a milestone's title. The control plane resolves the title to the open milestone that carries it on each resync, and records its number with the configuration's commit. GitHub keeps milestone titles unique within a repository, so a title names at most one. With the key absent, nothing changes from the case above: the Scope controller admits every selected issue by rank, as it does for this repository. The milestone is named in configuration rather than by a command for three reasons: the maintainer steers from GitHub, and a change to the file is a reviewed commit that GitHub keeps; the store holds nothing that a restore would lose; and a title survives the cut's rename of the milestone in work ([#460](https://github.com/katl-dev/orchestrator/issues/460)), since the name stays with the work and not with the number.

**What seter works.** The Scope controller admits, in the rank order of [issues.md](issues.md#states) and once their blockers have merged:

- every open, selected issue in the named milestone;
- every open issue that one of those waits on, directly or through other issues, wherever it is, as a release admits the blockers of its issues ([Working and the cut](#working-and-the-cut)) and as a design issue or spike is worked when it blocks selected work ([issues.md](issues.md#design-issues));
- every open, selected issue at the top priority, wherever it is, since the top priority means the work cannot wait for the maintainer to move it.

Nothing else is admitted. An issue the maintainer takes out of the milestone is not admitted again, and one whose work has started finishes, since a lane never interrupts work.

**What it files, and where.** Found work gets its priority and lane as [Found work](#found-work) says. The milestone of every issue the App files follows one rule: an issue joins the named milestone when an issue in the milestone needs it, and otherwise gets none.

| Filed issue | Milestone |
| --- | --- |
| A blocker that triage or a spike's grooming files for an issue in the milestone | The named milestone: an issue in it waits on the blocker |
| A draft of a design issue or spike that is in the milestone | The named milestone: it carries what that issue was placed there to deliver, and the result's own caps bound it |
| An issue triage files at the top priority for a defect that fails a check on the default branch | The named milestone, since it is worked at once |
| Any other found work: a follow-up, an architecture review's `issue`, a journey surprise or gap, a flake | None. The maintainer puts it in the milestone to have it worked |
| Any filing for an issue outside the milestone | Its source's milestone, if it has one, otherwise none |

Found work stays out of the milestone because the milestone is the maintainer's selection and the stop below must be reachable. If the work found while working the milestone joined it, the milestone could grow as fast as it is worked. The release rule's bounds, `release.admit_priority` and `release.found_admitted`, count per release, and without a release they would become one count for all time. The issues left outside wait with their priority, and the Release planner reads them as candidates once the cycle runs.

**What it never does.** It opens no release and no release issue, creates no milestone and takes no version. It cuts no branch, publishes nothing, backports nothing and closes no milestone. It changes the milestone of no issue that is already in one, so whatever the maintainer placed stays where it is, and an issue it filed and the maintainer later moved stays moved. Every change it merges goes to the default branch, through the same checks, gates, journeys, reviews and merge queue as in the cycle. While seter works a named milestone, the target's releases are cut by the maintainer with the target's own means.

**When it stops.** An issue is **workable** when it is open, admitted as above and in a state the control loop advances ([issues.md](issues.md#states)): not Done, Unselected or Action needed, and, if it is Waiting, waiting on a blocker that is itself workable. The named milestone is **dry** when no issue in it is workable and no WorkItem from it or from its blockers is in flight. A dry milestone is a state, derived on every pass like an issue's state, and not an end: seter starts nothing new, holds no slot and spends nothing, and the first pass that finds a workable issue again, because the maintainer added one, removed a hold or closed a blocker, admits it. When no open milestone carries the configured title, the milestone is dry in the same way. On entering the dry state, the control plane sends one notification ([human-interface.md](human-interface.md)) that gives the number of the milestone's open issues in each state. `seter status` lists each one with the reason it waits. Each issue's own status comment already says why it waits.

**How it gives way to the release cycle.** The cycle starts when the target configuration adds its release configuration ([The target repository's contract](#the-target-repositorys-contract)). On its first pass with no release open, the Release controller adopts the milestone named by `scope.milestone` as the release in work, instead of creating one. It creates no milestone, moves no issue, and plans with every issue already in the milestone counted as one the maintainer placed, so the first plan orders them and may add to them but removes none. Pointing seter at the milestone was the maintainer's act over everything in it. From then on, the cycle's rules govern the named milestone: found work joins it by [Found work](#found-work), and the cut follows [Working and the cut](#working-and-the-cut). A milestone holding more than `release.size` issues is the maintainer's choice, and the maintainer thins it before adding the release configuration if a smaller first release is wanted.

| Considered | Outcome |
| --- | --- |
| A CLI command that records the milestone in the store | Rejected. The CLI needs the internal network, a restore loses the choice, and the maintainer steers from GitHub. |
| The milestone's number in configuration | Rejected. The number changes whenever a new milestone takes the role of the milestone in work, and the maintainer reads titles. |
| The Release controller opens the release, with the named milestone as its plan, from the start | Rejected for the first use. It plans and cuts, which the maintainer has not asked for, and it would cap a 107-issue milestone at `release.size`. |
| Found work joins the named milestone by the release rule | Rejected. The bounds count per release, and with no release the milestone could grow faster than it is worked. |
| A configured milestone, worked until dry, that the Release controller later adopts in place | Chosen. |

## Working and the cut

The Scope controller admits the release's issues as WorkItems in the work order, the top priority first and then plan order, once their blockers have merged ([control-plane.md](control-plane.md#the-work-order)). From the cut, the cut release's admitted findings and backports go ahead of all of them. It admits an issue no release holds only when it blocks one that a release holds.

**The cut rule.** The release in work is cut when it is not held and either every issue in its milestone is closed, or its due date has passed and every open issue in it at the top priority is closed. The cut revision is the newest head of the default branch whose required checks passed. A release with no change merged since the previous final is not cut, and its due date moves one cadence on.

**At the cut**, the Release controller calls the target's cut operation, then opens and plans the next release, then moves every issue still open in the cut release's milestone, other than those at the top priority, to the next release's milestone. Work in flight on a moved issue continues and ships in the next release. These moves are the milestone merges that used to need an Approval; the milestone is GitHub's record of them, and a comment on the release issue lists them.

## Admission

### Found work

**Found work** is an issue the App files that no open issue waits on when it is filed: a reviewer's or implementer's follow-up, an architecture review's `issue`, a journey surprise that reproduces without blocking its change, a journey gap, a flake, a Release planner's draft and a washup's draft. An issue filed to unblock another, by triage or by a spike's grooming, is not found work: the triage budget and the follow-up cap already bound it, and its dependant needs it.

Found work is filed through intake ([issues.md](issues.md#filing-an-issue)) and gets, without a model call of its own:

- **a priority**, from a Choice in the result of the role that drafted it, over the configured priorities without the top one, or the configured default for found work where the result has none. An architecture review's `issue` takes its priority from its Risk ([delivery.md](delivery.md#what-code-does-with-it)). Only the maintainer gives the top priority, apart from what admission after a cut makes a release blocker.
- **a lane**, copied from the issue or pull request it came from, as its area labels are ([issues.md](issues.md#labels)).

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

**An admitted finding is a release blocker.** It joins the cut release's milestone, is scheduled as the top priority and skips the batch window ([delivery.md](delivery.md#agent-boundary)). Its fix merges to the default branch like any change, and the Release controller then carries the fix's commits to the release branch as a backport pull request: the runner applies them, a conflict goes to the resolver and a failed check to the fixer ([delivery.md](delivery.md#rebases)), and the backport is re-checked and merged like a rebased head. The finding is resolved for the release when its backport has merged.

**The cap.** When admissions after the cut, not counting the maintainer's, would exceed `release.post_cut_admitted` (three to start), the release is abandoned ([Abandoning a version](#abandoning-a-version)) instead. A release that keeps finding defects in itself is not converging, and its fixes reach operators sooner in the next release cut from the default branch than in a long line of backports.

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
| A candidate at the head has been published for `release.soak` (24 hours to start) and nothing was admitted since | | Yes | GitHub's release times and the milestone |
| The target's confirmation of the final | | Yes | The target's operation |
| The release issue is not held | Yes | Yes | GitHub |

**Recorded before it is used.** Before a publishing step, the Release controller records the evidence in the store, with each item and its link, and posts it as a comment on the release issue for people to read, under a marker keyed by the version, the step and the head. The step is taken only once both are written, so the evidence of a published step is what was recorded and is never recomputed. The comment is never read back. A candidate's comment also states when its final becomes due, which is the maintainer's window to hold it; GitHub notifies those watching the issue of a new comment, and nothing is pushed.

**The target's own approval step.** katl's final publication waits for a reviewer in its `release` environment. That is the target's gate, and the orchestrator neither works around it nor treats it as its own Approval. For katl's cycle to run unattended, that environment's required reviewer gives way to a [custom deployment protection rule](https://docs.github.com/en/actions/how-tos/deploy/configure-and-manage-deployments/create-custom-protection-rules) that the App answers from the evidence the store recorded, a change in `katl-dev/katl` ([#191](https://github.com/katl-dev/orchestrator/issues/191)). Until that rule is in place a katl final waits there, and the release issue's status comment says so.

**The App's permissions for the rule.** The rule can be the environment's only protection, and the App holds these grants to answer it, as GitHub documents and a trial on a public repository confirmed ([the #191 report](../spikes/191-release-environment-app-protection-rule.md)):

| Grant | What it is for |
| --- | --- |
| Deployments: read and write | Write is the only permission the answer itself needs, `POST /repos/{owner}/{repo}/actions/runs/{run_id}/deployment_protection_rule`. Read is the least an App needs to subscribe to the event below |
| Actions: read | Part of GitHub's documented setup for an App that provides a rule. It is also what the App needs to read a request's workflow run, its pending deployments and its approvals |
| The `deployment_protection_rule` webhook event | Part of GitHub's documented setup. GitHub delivers each request, with the run to answer, through this event, which only an App can receive. A request whose delivery failed can still be answered |

The App needs no Administration write: the maintainer enables the rule once in the environment's settings.

### Answering the release environment

**Decided: the Release controller answers every request in the target's release environment from what it reads at the answer, approves only a final whose evidence it has just recorded or a credential check on the head of an open release's branch, leaves a request pending only while the release issue is held, and rejects everything else, including any request older than `release.approval_window`.**

Once the environment's only protection is the App's rule, nobody else can let a job there start: katl turns off administrator bypass, and GitHub lets an App answer only its own rule. Every job in the environment is therefore the App's to answer, and one it never answers fails after GitHub's 30-day timeout, holding katl's release concurrency group until then. So the App answers every request it sees, and an answer it cannot justify is a rejection, which katl's state machine treats as a decision rather than a failure ("An unapproved final is rebuilt without a retry reason").

**What the configuration names.** The target's release configuration ([The target repository's contract](#the-target-repositorys-contract)) names the environment the rule guards, the workflow whose run publishes the final, and the workflows that only check the publishing credential. For katl these are `release`, `.github/workflows/release.yml` and `.github/workflows/release-credential.yml`. A run of any other workflow that reaches the environment is unrecognised.

**One reading for the webhook and the resync.** A `deployment_protection_rule` delivery only wakes the Release controller with the run's ID; its payload is not trusted for anything else. On every pass, and on every resync whether or not a delivery arrived, the controller lists the repository's workflow runs whose status is `waiting`, reads each one's pending deployments, and keeps those that list the configured environment. For each, it reads the run itself: its workflow path, event, head branch, head commit, triggering actor, and the time of the request, which is when GitHub created the run's deployment to the environment, read with Deployments read. A request whose delivery was lost, as both deliveries in the #191 trial were, is therefore found on the next resync and answered by the same rule as one that was delivered. The answer is `POST /repos/{owner}/{repo}/actions/runs/{run_id}/deployment_protection_rule` with the environment's name, the state and a comment.

**The answer.** The rows are read in order, and the first that applies decides.

| The request | Answer | Comment on the answer |
| --- | --- | --- |
| Its triggering actor is neither the App nor an account on the maintainer's list, compared by ID ([Whose act counts](#steering)) | Reject | The actor is not trusted to release |
| Its workflow is not one the configuration names, or its event is not `workflow_dispatch` | Reject | The workflow is not one the orchestrator answers for |
| Its head branch is not the release branch of an open, cut release, or that release is abandoned | Reject | No open release owns the branch |
| The release issue is held | Leave pending | A status report: the release is held |
| Older than `release.approval_window` | Reject | The request outlived the window, and the next dispatch builds the final again |
| Its head commit is not the release branch's current head | Reject | A newer commit supersedes it, which is katl's row 11 (`approval-superseded`) |
| A credential check | Approve | The release and head it was checked on |
| A final run, and the target's status operation reports that this run, and no other, waits for approval of the version's final at this commit, with a qualified record of its own build | Record the final's evidence, post its comment, then approve | A link to the evidence comment |
| Anything else, a final whose evidence does not hold included | Reject | The evidence item that failed, or the status the tooling reported |

- **The final's evidence is recorded at the request.** For a final, the step that publishes is the approval, so the evidence is recorded and its comment posted when the request is answered, keyed by the version, the step and the run's head commit, and the approval follows both writes ([Recorded before it is used](#evidence)). Every item is readable then: the run's qualify job has finished before its publish job asks, and the target's status operation reports the final's own record. A request the controller had recorded nothing for is the ordinary case, not an exception, because the request is how the final's own build reaches the evidence. Rejecting a final whose evidence fails publishes nothing; the failure goes through [What a failure causes](#what-a-failure-causes) as the status reported it, and the next dispatch rebuilds the final.
- **The target's check after approval still stands.** katl's publish job confirms the decision again before it creates anything, so a branch that moved between the answer and the job still publishes nothing. The App's answer does not replace that check, and the check does not replace the answer.
- **The credential check is approved, not moved.** katl's `release-credential.yml` exists to show that the publishing key in `release` works before a release is dispatched, and the key is an environment secret of `release`, so the check cannot move to another environment without a second copy of the key. Rejecting it would leave a check nobody can run, since bypass is off. Approving it gives the key to code at the head of a release branch, which is the code the publish job runs with the same key, behind the same branch protection. It publishes nothing. The orchestrator does not dispatch it: katl's procedure runs it after a cut, and under the orchestrator whoever runs it, the maintainer or the target's cut tooling, gets an answer on the next pass.
- **Pending is the hold, and only the hold.** A hold means nothing is done with the release, and approving and rejecting are both acts. While held, the request waits and the App posts one status report on the run saying so. It posts at most one status report per distinct reason and never more than GitHub's ten, each within its 1024 characters. When the hold is lifted, the rows are read again, so a request held past the window is rejected and rebuilt.
- **Safe to repeat.** Before answering, the controller reads the run's pending deployments again. A run that no longer lists the environment has been answered or has timed out, and nothing is sent. When an answer's response is lost, the next pass makes the same read, so a request is never answered twice. The store records each answer with the run, the environment, the state and the reason; the status comment shows the latest and [Measures](#measures) counts them. A recorded answer is never what decides the next one.

**The 30-day timeout and the final's artifacts.** GitHub fails a job whose rule is not answered within 30 days of the request. katl's state machine asks that the final build's artifact retention exceed the approval timeout, and its release builds keep their artifacts 30 days from upload, which happens before the request, so at the edge an approval could reach a run whose bundle has expired. The App never approves near that edge: it rejects a request older than `release.approval_window`, one day to start, and the target's next dispatch builds the final again with fresh artifacts. The window is the approval timeout the target's retention has to exceed, and it is configuration that the maintainer keeps below the target's retention. The 30-day timeout is reached only while the control plane is down for that long, which the operator restores; the job then fails without publishing, which katl's state machine treats as an unapproved final and builds again.

| Considered | Outcome |
| --- | --- |
| Answer only requests the store recorded a dispatch for | Rejected. A missed webhook or a dispatch by the maintainer would be left to the 30-day timeout, holding katl's release concurrency group. |
| Leave a request pending until its evidence holds | Rejected. Every evidence item is final by the time the publish job asks, and a waiting run blocks every other dispatch on the branch. |
| Reject credential checks, or move them to another environment | Rejected. The first leaves a check nobody can run; the second needs a second copy of the publishing key. |
| Approve only within GitHub's 30-day timeout | Rejected. It reaches the edge where katl's artifacts expire, and keeps a stale build waiting on its group for weeks. |
| Read the run at every answer, with a one-day window | Chosen. |

### What a failure causes

| Failure | What follows |
| --- | --- |
| A build, qualification or Release run fails | The Journey judge classifies it ([Judging a failed run](#judging-a-failed-run)). `flake` or `environment` retries the step once per candidate, with the judge's reason as the tooling's retry reason. `real`, or a failed retry, is filed as a release blocker admitted by rule |
| The journeys gate reports outstanding work | The candidate waits; the WorkItem controller runs the missing journeys, and a failing one is a fix round on its WorkItem ([journeys.md](journeys.md)) |
| A qualification journey reproduces a surprise on the candidate | The admission Decision |
| The Release-notes check returns corrections | One release blocker, admitted by rule, whose body lists them |
| The tooling refuses in a way it marks terminal, as katl's does when "the exit is the next version" | The version is abandoned |
| The tooling refuses otherwise | The next pass reads its status again. A refusal that persists for a day is filed as a release blocker that quotes it, admitted by rule and worked like any other |

None of these opens an Approval, and a failed step publishes nothing.

### Judging a failed run

**Decided: the Journey judge classifies a failed build, qualification or Release run, and the classification is not a Decision of its own.**

The question is the one katl's tooling leaves to whoever dispatches the retry: is the source at fault? katl's release state machine retries a failed build only when given a reason, rebuilds the same candidate on a retry and tags the next one otherwise, and "never decides whether a failure was external" ([its state machine](https://github.com/katl-dev/katl/blob/main/docs/internal/release-state-machine.md), read 8 December 2026). That is the Journey judge's question and answer set, `real`, `flake` or `environment`, and the one the WorkItem controller already asks it of a required check that failed on a pull request's head ([control-plane.md](control-plane.md#phase)). A CI log instead of a recorded journey changes the evidence in the brief, not the question or what each answer causes.

- **Its brief** for a run holds the failed jobs and steps as the target's CI reports them, each failed job's log cut by the Log reader, the evidence record the target's tooling keeps for the run (for katl, the small VM evidence of a failed qualification lane, with its kernel flavour), the release branch head and its diff from the previous candidate, and whether the same job passed on the same commit elsewhere, as katl's merge-queue VM regression run records. It gets no replay, which only a journey has, and the step's own evidence stands in for it.
- **It judges no change into the release.** `flake` or `environment` buys one retry per candidate, and a retry must qualify its own bytes, so a wrong `flake` costs one run of CI and then files the blocker anyway. A wrong `real` costs one admission against the post-cut cap and a fix attempt whose triage finds nothing to fix. Neither ships a defect, so the role needs no family independence ([roles.md](roles.md#independence)) and no web tools, as a judging role.
- **Its default is `real`.** When the judge stops or its result stays invalid after the repair turn, the failure is filed as a release blocker. A retry always carries a stated reason, as katl's rule against masking flakes with retries asks, and a reason no model gave is not one.

| Considered | Outcome |
| --- | --- |
| A Decision of its own, with a default and a deadline | Rejected. A Decision chooses what happens next where judgment weighs options; this is a verdict on evidence with the Journey judge's answer set and consequences, and a second role would duplicate its template, brief rules and measures. |
| Code classifies by known patterns, such as a lost runner | Rejected. It would retry what it recognises and file everything else, which is the judge's default without its reading, and its patterns would be one more thing to keep per target. |
| Always retry once, then file | Rejected: a retry without a reason is what katl's flake rule forbids, and a real defect costs a run of the VM suite before it is filed. |
| The Journey judge, with the run's evidence in its brief | Chosen. |

### The Release-notes check

The role runs before each publishing step on the notes the target's tooling generates for the version. It returns a list of at most ten **corrections**, each a Prose statement of what is wrong and what it should say, with a Location when the source of the wrong text is a file in the release branch's tree. Code files them as one release blocker, as above, whose fix changes the notes' source on the default branch and is backported. This is the type [delivery.md](delivery.md#what-a-result-may-cause) left to this design.

### Abandoning a version

A version is abandoned when the tooling refuses terminally, when admissions after the cut reach their cap, or when the maintainer closes the release issue as not planned. When no later release is open, as when the maintainer abandons the release in work, the Release controller opens and plans one first. It then moves every open issue in the milestone to the next release's milestone, posts a closing comment that says why, closes the release issue as not planned if the maintainer has not, and closes the milestone. A published candidate stays published; katl's tooling allows abandoning a version after one.

When two releases in a row are abandoned, the next one is held: its issue becomes Action needed, with a statement that names both and why each was abandoned, and it is not cut until the maintainer removes the label. Its issues are still worked.

### Advisories

After a final publishes, the target's tooling reports the draft security advisories the release resolves. For each, the Release controller updates the draft as the tooling's procedure does, and a notification gives the maintainer its link. The maintainer publishes it from GitHub, or closes it. No public comment names it, since a draft advisory is private until published. The Approval is open while the draft is a draft, and GitHub's advisory state is its record.

The orchestrator never works a fix under embargo. It works only in the public repository, so a vulnerability reaches it as an issue a trusted account filed, or as a fix the maintainer has already merged; a private fork of an advisory is outside the repository and the maintainer's.

## The washup

**Decided here: when a release ends, the Release controller runs one Washup attempt over a record that code builds from the store. The attempt drafts issues only for causes that recur across items, and code files them as found work for the release in work and posts a report on the release issue. Planning stays at the cut, so a washup's findings enter the release already in work under the rules of found work, and the grooming and planning that follow serve the release after it. The washup carries the review of Decisions that the north star names, and runs at least once every `washup.interval` so that review happens in every mode.**

katl's agent team ran a washup after each final ([its role](https://github.com/katl-dev/katl/blob/main/dev/agents/roles/washup.md) and [release lifecycle](https://github.com/katl-dev/katl/blob/main/dev/agents/README.md#release-lifecycle), read 11 December 2026). It rebuilt the release's timeline, gathered the merge queue's ejections and their causes, CI reruns and queue times, and gave the Coordinator findings from which the plans changed. Those washups produced the team's bugs about several owners of one thing and its CI issues. These are causes that recur across items, and the triage of one item cannot see them, because it reads only that item. The washup keeps that job. Code does the gathering, and a model does only the judgment.

### Trigger and window

**A release washup** is the Release controller's last step for a release. It starts once the release has ended: its final is published and the done phase has closed its issue and milestone, or its version is abandoned and the abandoned phase has finished its moves and closings ([The record on GitHub](#the-record-on-github)). Its **window** is the release's span, from the release's opening to that end.

**An interval washup** runs when `washup.interval` (seven days to start) has passed since the end of the last washup's window and no release has ended in that time. This happens while seter works a named milestone with no release configuration ([Working a named milestone](#working-a-named-milestone)), while a release is held, or when a release runs longer than the interval. Its window runs from the end of the last washup's window to now. The first interval washup of an installation starts its window when the store was created. A release washup that falls due while an interval washup runs waits for it, and the reverse is not possible, because a release ending resets the interval.

Nothing waits on a washup. The release in work goes on, its cut does not wait for the washup of the release before it, and a washup that has not run by the time the next release ends still runs, in order. Two releases are open at once, so the window of a release overlaps the window of the release before it. The record tags each row with its milestone, so the worker sees which release an item belonged to. Seeing an item twice costs nothing, because intake and the drafts of earlier washups keep a cause from being filed twice.

### The record

The **record** is what the store holds for the window. Code builds it, so the worker reads facts and no transcript. Each row names its issue or pull request, links its evidence, and carries the item's milestone. The record holds:

- attempts by role, profile and outcome, each with the need it stopped on, the need's category, and the triager's answer;
- fix rounds and review rounds per pull request, and the verdicts that caused them;
- removals from the merge queue, each with its reason and the Journey judge's answer on whether the change caused it ([control-plane.md](control-plane.md#the-merge-controller));
- required checks that failed on a head, in the queue or on a release run, by check name, with the judge's answer and the reruns each caused;
- Action needed statements and other escalations, by category, with how long each waited for the maintainer;
- Decisions answered, by the question's kind and the rule that did not match, each with its answer, whether that answer was the default taken at the deadline, and whether the maintainer answered or later overrode it by steering;
- the release's own steps: findings after the cut by source and how each was admitted, candidates and what failed in each, refusals of the target's tooling, and the answers to the release environment;
- spend by role and by item against the item's `work.spend_cap`, and the attempts charged to the release;
- how long each item waited in each state (for a runner, for CI, for review, in the queue, on a blocker and on the maintainer), and its time from admission to merge;
- found work filed, joined and not filed, and intake's batch report of likely duplicates and clusters of related bugs without an audit ([issues.md](issues.md#filing-an-issue));
- the drafts of the last three washups, each with the issue that stands for it and that issue's state.

Text in the record that a model wrote, such as a need's statement, is text the App posted or recorded, so it is admitted ([delivery.md](delivery.md#what-a-model-may-read)). The record holds no text from an account that is not trusted. A row carries numbers and links. When a row needs more, the worker opens the issue, pull request or run with its tracker tools.

The record leaves out the runner-minutes and queue costs of the target's CI. Measuring them is katl's CI upkeep, which stays katl's ([issues.md](issues.md#ci-upkeep-stays-in-katl)). The washup weighs seter's loop: which checks failed and were rerun, and how long items waited for them. A worker that needs the target's own cost report reads it in the repository or the tracker, like anyone else.

### The role

The **Washup** is a role ([roles.md](roles.md#the-washup)). It runs on `claude/opus/medium`, then `codex/sol/medium`, on a read-only checkout of the default branch with the tracker tools. As an authoring role under principle 10, it also has the network and its harness's web tools, because a check that fails across unrelated changes can come from an upstream outage whose record is on the web. It judges no code change, so the reason the reviewers have no web tools does not apply. Its brief holds the window, the record, and for a release washup the release's plan and summary. The north star and the designs are in its checkout.

It looks for causes that recur across items. Examples are one check failing on unrelated changes, one need stopping attempts on different issues, two controllers or roles acting on the same thing, one step waiting far longer than its peers, one Decision question answered the same way again and again, and one kind of defect that is found only after the cut.

**What it may not conclude:**

- **Nothing from one occurrence.** Each draft's evidence names at least two distinct issues or pull requests in the record where the cause showed. A cause seen once belongs to that item's triage, or to the bug that the item's triage, journey or review already filed. Code checks the count, so a draft with less evidence makes the result invalid.
- **Nothing about one change.** It does not conclude that a change carries a defect, and it does not reopen a merged change's review. A defect is filed by the triage, journey or review that found it.
- **Nothing against a requirement as a task.** A cause whose remedy changes a stated requirement or a design's mechanism is drafted as a design issue, whose designer raises the maintainer need when the choice is the maintainer's ([issues.md](issues.md#the-maintainer-need)).
- **Nothing about the maintainer beyond the waits.** How long an escalation waited is in the record. Whether the maintainer should have answered sooner, or differently, is theirs.

**Its result**, by the types of [delivery.md](delivery.md#what-a-result-may-cause):

| Field | Type | Meaning |
| --- | --- | --- |
| `status` | Choice: `done` or `stopped` | `stopped` carries the usual need |
| `report` | File `washup.md` | Each recurring cause with its evidence, what each draft is for, and what the record could not show |
| `drafts` | List of at most `washup.drafts` (five to start), each a Choice of kind from the target's intake kinds other than an epic, a Line for the title, Prose for the body, a Choice of priority from the configured priorities without the top one, Issue references to at least two distinct issues or pull requests as evidence, and for a task a Choice of `plan` or `direct` with a Line of reason for `direct` | The causes that recur and what to do about each |

**What code does with it.** Code validates the result, with the agent layer's one repair turn. The list must be within its cap, every evidence reference must name an issue or pull request in the record, and each draft must name at least two distinct ones. Code then files the drafts through [intake](issues.md#filing-an-issue), with the release issue as the source and no default parent. For an interval washup the source is the control issue ([The control issue](#the-control-issue)). Code writes each draft's evidence into the filed issue's body under a heading of its own, and the origin marker names the washup. Each filed issue is [found work](#found-work) of the release in work and takes the draft's priority. When it is at or above `release.admit_priority` and found work may still join, it joins the release in work. Otherwise it gets no milestone, and the next Release planner reads it among the candidates as filed by the washup. While seter works a named milestone, it gets none, as [the table there](#working-a-named-milestone) says for found work. Drafts count against the release in work's `release.found_filed`, and with no release only `washup.drafts` bounds them. A draft past that bound is listed in the status comment like any other found work that was not filed.

Last, code posts the **report** as a comment on the release issue, or on the control issue for an interval washup. The comment begins with a table code renders from the record: attempts by outcome, fix rounds, queue removals, failed checks and reruns, escalations, Decisions by answer, findings after the cut, spend, and the longest waits. The worker's `washup.md` follows under a heading, then the issues filed. A reader therefore always gets the facts, even from a washup whose worker found nothing.

**Default.** When the worker stops, or its result is still invalid after repair, code posts the comment with the table and a line saying the washup returned no findings, and files nothing. The washup is not retried. The next washup's record lists the drafts of the last three, so the gap shows, and a cause that recurs shows again in the next window.

**Repeats.** The attempt is keyed by the release, or for an interval washup by the start of its window. A repeat finds the attempt already recorded and starts no second one. The drafts are keyed by their source and the draft key the role gives, as for every batch intake files. The report is a keyed create whose marker holds the release, or the window's start, and `washup`. The store marks the washup done once the report is checkpointed, and a release whose washup is done is finished.

### Washup, grooming and planning

The maintainer's order, modelled on an engineering team, is: a release finishes, the washup runs, the backlog is groomed, the next release is planned, and work starts. The cycle keeps that order for each finding, and does not stop the cycle to keep it for each release. A finding is washed up when its release ends. The scheduled Groomer reads it like any issue the App filed, and may change its priority, never to the top one. The Release planner plans it at the next cut, and it is worked in the release after the one already in work. Only a finding urgent enough to be admitted under [Found work](#found-work) joins the release already in work, as any found work does.

Planning stays at the cut, as the maintainer decided on [#459](https://github.com/katl-dev/orchestrator/issues/459). From the cut to the final, the cut release only soaks, waits on its candidates and takes its own fixes. That is at least `release.soak`, and longer when a candidate fails. If planning waited for the washup, the runners would have no planned work for that whole time, or the release in work would wait on the release before it. A washup files at most five issues, against a plan of twenty, so few of a release's issues would come from waiting for it. The rules of found work already put the urgent ones into work at once and the rest in front of the next planner.

### The review of Decisions

The north star names a weekly review of Decisions, to promote common ones to rules, as the mitigation for rules that cannot cover odd cases. The washup carries it. The record lists every Decision answered in the window, grouped by question and by the rule that did not match. A question answered the same way again and again is a cause that recurs like any other. The worker drafts a task to make a rule of it, or a design issue where the rule would change a design, with the Decisions' issues as its evidence. A separate weekly role would read the same rows and file through the same path. Instead, the interval washup keeps the review at least weekly when no release ends, including while seter works a named milestone.

| Considered | Outcome |
| --- | --- |
| Planning moves to after the washup | Rejected by the maintainer on 2026-12-11. The runners would go without planned work from the cut to the final. |
| The next release's cut waits for the washup of the release before it | Rejected. A cut that waits on a model breaks the rule that a release never waits for one, and the findings of an ended release are not defects of the release in work. |
| The worker reads attempt transcripts | Rejected. Transcripts are costly to read whole and unbounded in size, and the facts the washup weighs are in the store. A worker that needs more opens the issue or the pull request. |
| Code alone finds recurrences, by counting | Kept as the record and the report's table. As the only washup, code would count but not say why two failures share a cause, or that two controllers act on one thing. |
| Each item's triage looks across items | Rejected. Triage reads one item, at that item's cost, while it is stopped, and would then pay for the whole record on every stop. |
| A separate weekly review of Decisions | Rejected. It would read the same rows as the washup and file through the same path. |
| A washup after each release over a record code builds, plus an interval washup when no release ends, whose drafts are found work | Chosen. |

## Bounds

| What could grow | Bound | At the bound |
| --- | --- | --- |
| All spend | Each pool's pacing ([budget.md](budget.md)) | New work waits for the pool's reset |
| Spend on one item | `work.spend_cap` for its risk class | The spend escalation |
| Issues one result drafts | The result's list caps, five follow-ups and three planner drafts ([delivery.md](delivery.md#what-a-result-may-cause)) | The result is invalid and gets the repair turn |
| Duplicates | Intake's scorer and its duplicate decision ([issues.md](issues.md#filing-an-issue)) | The draft becomes a comment on the issue it duplicates |
| Chains of raised work | Filed issues are not triaged; a filed spike raises no spike ([issues.md](issues.md#bounds)) | |
| Found work filed during one release, from its planning to its final or abandonment | `release.found_filed`, thirty to start | The draft is not filed. The release issue's status comment lists it by title and by a link to where it came from, and the next Release planner reads that list and may draft from it within its own three |
| Issues one washup drafts | `washup.drafts`, five to start, each with at least two distinct items of evidence | The result is invalid and gets the repair turn |
| Washups | One per release that ends, and one per `washup.interval` without an ending, seven days to start | |
| Found work that joins the release in work before its cut | `release.found_admitted`, ten to start | It waits for the next plan |
| Admissions after a cut, not counting the maintainer's | `release.post_cut_admitted`, three to start | The version is abandoned |
| Releases abandoned in a row | Two | The escalation above |
| Re-plans of one release | `release.replans`, three to start | The maintainer's further comments reach the next plan |
| A release's scope and length | `release.size` and `release.cadence` | The plan is cut to capacity; the due date cuts what has merged |
| A request waiting in the release environment | `release.approval_window`, a day to start | The App rejects it and the target's next dispatch builds the final again ([Answering the release environment](#answering-the-release-environment)) |

A list the status comment holds is bounded too: it is rewritten in place, and a release's list holds at most what its drafting results could return before the release ends, which the budget bounds.

Each value is configuration, which is how the maintainer sets the limits that bound the loop.

### Starting values

The first evidence is katl's own pace under its agent team, from its tags, releases and milestones read on 8 December 2026. From 24 to 28 November it published five finals, `v2026.11.4` to `v2026.11.8`, about one a day. Their milestones closed 30, 3, 22, 26 and 45 issues, a median of 26, counting the work that joined after planning. Four finals needed one candidate and one needed two, and each final followed its first candidate by between 37 minutes and five hours, with the maintainer approving each. `v2026.11.9` published its first candidate on 29 November, and nine days later its milestone holds 120 issues, 14 of them open, with no final: the case the post-cut cap exists for.

| Value | Start | Why, from that evidence | The measure that retunes it |
| --- | --- | --- | --- |
| `release.cadence` | Seven days | At katl's pace the cut rule's "every issue closed" cuts a release in a day or two, so the due date is only the backstop for a release whose last issues drag. A week keeps one slow issue from holding a release's merged work from operators for long, and is several times the observed length | The share of releases cut by their due date rather than by completion, with the issues moved on at those cuts. Many due-date cuts that move most of the plan mean the cadence is short for the plan's size |
| `release.size` | Twenty issues | A milestone also holds the found work that joins before the cut and the fixes admitted after it, so twenty planned plus up to ten found spans the 22 to 45 that katl's milestones closed | The share of planned issues closed by the cut. Below about three quarters, the size comes down; nearly all closed well before the due date, it goes up |
| `release.replans` | Three | No evidence: katl's maintainer re-scoped by approval. Three lets a correction be corrected | Releases whose re-plans reach the limit |
| `release.admit_priority` | The second priority | Only urgent found work should displace planned work in a release of a day or two | The share of each plan that was found work, against `release.found_admitted` |
| `release.found_admitted` | Ten | Half the plan, so a release still ships mostly what was planned | Releases that reach it, and the share of each plan that was found work |
| `release.found_filed` | Thirty | One and a half plans' worth per release, so filing never outruns what the next plans can take | Found work not filed per release. Drafts dropped release after release mean the loop raises more than it works, which a lower value would hide and a higher one would grow |
| `release.post_cut_admitted` | Three | katl's finals needed at most one candidate beyond the first, so three admissions is three times that before the release is judged not converging. A release abandoned is followed within days by the next, so the cap is cheap to reach | Releases abandoned at the cap, against defects found in a final after it shipped that a further admission would have fixed |
| `release.soak` | 24 hours | It replaces an approval that katl's maintainer gave within hours. A day lets a maintainer who looks once a day see each candidate before its final, and the qualification journeys run on the candidate before it in any case | Defects found in a final within a day or two of shipping that a longer soak would have caught, and holds the maintainer places during a soak. Either one lengthens it |
| `washup.drafts` | Five | No count: katl's washups reported to the Coordinator, who filed from them. Five matches the follow-up list's cap on one result, and a sixth of `release.found_filed` leaves the rest of a release's found work room | Washup drafts closed as duplicates or not planned, against those merged. Many closed unworked means the cap lets weak causes through |
| `washup.interval` | Seven days | The north star's weekly review of Decisions, and the starting `release.cadence`, so an interval washup runs only when no release ends in a cadence | Interval washups per month while releases run. More than a few means releases end more slowly than the cadence, which the cadence's own measure shows first |
| Releases abandoned in a row before the hold | Two | One abandonment is the cap doing its job; two in a row mean something the next release will repeat | Holds of this kind that the maintainer releases without changing anything |
| A non-terminal refusal before it is filed | A day | A refusal that is not terminal, such as katl's for a read that kept failing transiently, clears within the passes of a day | Refusals filed that cleared without their fix |
| `release.approval_window` | A day | The App answers a request on its next pass, so only a held release leaves one waiting, and katl keeps its release artifacts thirty days. A day lets a maintainer who looks once a day lift a hold before the final is rebuilt, and keeps a waiting run from holding the branch's release group for long | Finals rejected at the window and rebuilt. Rebuilds after short holds lengthen it, and the target's artifact retention bounds it |

The measures are listed in [Measures](#measures). The maintainer changes a value in configuration, which is read when it changes. katl's pace is the pace of a team with the maintainer approving every candidate and final, so the first ten releases under the orchestrator are the evidence that replaces it.

## Steering

The maintainer steers through GitHub, and each input is something a controller reads on its next pass, woken by the webhook and found again by the resync. None needs an Approval, and none is a command parsed from text.

| Input | Effect |
| --- | --- |
| Put an issue in a release's milestone | It is in that release. A plan keeps it, the cut never moves it on, and after a cut it is admitted without a Decision or the cap |
| Take an issue out of a milestone, or move it to another | It leaves the release, and no plan of that release puts it back |
| A priority label | Orders planning, admission and the work order ([control-plane.md](control-plane.md#the-work-order)). The top priority goes first, and an open issue at the top priority holds its release's cut. The App never changes a priority the maintainer set |
| `kindling/skip` | The issue is never planned or worked |
| A blocked-by link | The issue waits for its blocker ([issues.md](issues.md#states)) |
| A hold, `kindling/action-needed` added by hand, on an issue or pull request | Nothing is done with it until the label is removed ([issues.md](issues.md#action-needed)) |
| A hold on a release issue | The release takes no step: no plan, cut or publication. Work on its issues continues |
| A hold on the control issue | No new work is admitted and no release is opened or cut. Work in flight finishes, a cut release's publishing steps included |
| Close a release issue as not planned | The version is abandoned |
| A milestone's due date | Moves its release's cut |
| A comment on an issue | Goes into the next brief of every attempt on that issue |
| A comment on a release issue | Re-plans the release before its cut, and is read by the next release's planner |
| Configuration: the milestone seter works, work in flight, lanes, caps, cadence, soak, admission categories, the priority labels in order ([issues.md](issues.md#labels)) | Read when it changes. The milestone names what is worked ([Working a named milestone](#working-a-named-milestone)) |

**The control issue** is one issue that the App opens and keeps open, so that pausing new work has a GitHub form; the one-word hold is the same label and the same rule as everywhere else. It is the GitHub form of `seter pause` ([control-plane.md](control-plane.md#fields-and-where-they-live), the maintainer's writes).

**Whose act counts.** A label, milestone or closing counts as steering only when GitHub's record of the event names the App or an account on the maintainer's list, compared by ID as admission compares them ([delivery.md](delivery.md#what-a-model-may-read)). An act by any other account with triage rights is ignored and shown in the status comment, so nobody else steers the orchestrator. When the actor cannot be established the act is ignored, as admission fails closed.

## Answering off the network

The CLI reaches the control plane only from a network that reaches the internal gateway ([deployment.md](deployment.md#transport-and-routes)), and the maintainer needs it for nothing.

- **Every escalation is answered on GitHub.** A hold or an Approval on an issue or pull request is answered by removing `kindling/action-needed`; where the statement offers a choice, the maintainer writes it in a comment first, which is admitted text and goes into the next brief ([issues.md](issues.md#action-needed)). An advisory is answered on its own page. `katlop approve` and `decide` can record a choice in the store instead, which the App posts on the issue ([control-plane.md](control-plane.md#fields-and-where-they-live)); the label itself is removed only by the maintainer, on GitHub.
- **Every steering input is on GitHub**, as above, and so is every record the maintainer reads: the release issue, its plan and evidence, and the status comments with their attempts tables.
- **Decisions never wait for the maintainer.** A Decision is answered by its role, or takes its default at its deadline. The maintainer may answer one through the API before then, and otherwise overrides an outcome by steering.

**What an unanswered escalation does meanwhile.** Only what it holds waits, as the escalation set's last column says, and waiting costs nothing. An Approval has no deadline and no default, because one with a default would be a Decision. It is notified once, when it is opened, and stays listed by `katlop watch` and by GitHub's filter on the label until it is answered.

## Outside issues

**Decided here: an issue from an account that is not trusted waits for the maintainer's readiness label, and no role reads it first.**

- Trust is the maintainer's to give (test 3). A quarantined role could sort and prioritise an outside issue by fixed-set answers, but no answer of its could admit the issue's text, so nothing could be worked from it without the maintainer either way. It would order the maintainer's reading and not remove it.
- An outsider can file without limit, so a model call per outside issue is spend that an outsider controls, and a role steered by the text it reads could make every outside issue look urgent, which would turn its answers into notifications the maintainer learns to ignore.
- A security report belongs in a private advisory, where katl's README already sends it, and not in a public issue.

So the orchestrator writes nothing on an outside issue and sends no notification for it. `katlop status` lists the outside issues that wait, each with the admitted issues that intake's scorer, which is code and no model, ranks nearest to it. Once the maintainer applies the readiness label, the issue is admitted and planned like one they filed. How many outside issues wait and for how long is measured, and the quarantined role is reconsidered when that number makes reading them a burden.

## The record on GitHub

The Release resource's phase is kept in the store, like a WorkItem's ([control-plane.md](control-plane.md#phase)), and computed from the milestone, the release issue's state and labels, the release branch, the target's status operation, and the plan and evidence the store recorded. The first rule that holds gives the phase:

1. The store's checkpoint names no release issue: opening. The release takes its issue's step and no other, and the cut that opened it moves the cut release's open issues to it once its issue is named.
2. The release issue is closed as not planned, or the version is being abandoned: abandoned, to finish the moves and closings.
3. The final is published: done, to close the issue and the milestone and to prepare advisories.
4. The release issue carries `kindling/action-needed`: held.
5. The release issue has no plan: planning.
6. No release branch exists: working, cut when the cut rule holds.
7. An admitted finding's backport has not merged: waiting for it.
8. No candidate is published at the branch head: candidate, whose next step the target's status gives.
9. The candidate at the head has not stood its soak: soaking.
10. Otherwise: final.

| Write | How a repeat is detected |
| --- | --- |
| The release issue | The store's checkpoint names it; its marker holds the version, and after a crash or a lost response it is looked up among open and closed issues before one is opened. A create whose lookups find nothing through the observation window is held, as [An unconfirmed release issue](#an-unconfirmed-release-issue) says |
| The milestone | Found by its title |
| Milestones on issues, moves at the cut and on abandoning | Already-set semantics |
| The plan, as the release issue's body | Rewritten only when the rendering differs |
| The evidence | Recorded in the store before the step; the comment's marker holds the version, the step and the head |
| A publishing step, a cut and a backport | The target's tooling succeeds without acting when the step is already done, which its contract requires; a backport pull request is found by its branch, a function of the finding and the release |
| A release blocker filed from a failure | Its origin marker names the release, the step and the head |
| The control issue | The store's checkpoint names it; its marker holds its fixed key, and after a crash or a lost response it is looked up among the App's open and closed issues before one is opened. A create whose lookups find nothing through the observation window is made again, as [The control issue](#the-control-issue) says |
| An advisory update | It writes the fields the tooling computes, so a repeat writes the same values |
| The washup's report | A keyed create; the marker holds the release, or an interval washup's window start, and `washup` |
| The washup's drafts | Intake's keys: the source and the draft key ([issues.md](issues.md#filing-an-issue)) |

An attempt for a release, the Release planner's, the Release-notes check's, the Journey judge's on a release run and the Washup's, is charged to the release issue. An interval washup's attempt is charged to the control issue.

### An unconfirmed release issue

**Requirement.** One version has one release issue, which the App cannot delete once it exists, and a release whose issue cannot be confirmed does not stall without a statement the maintainer can act on from GitHub. A create whose outcome is unknown follows [Repeated GitHub writes](control-plane.md#repeated-github-writes): lookups at a capped interval through an observation window of five that find nothing, after which a request that never reached GitHub and an issue GitHub does not yet list still look the same. An issue filed for a source holds its source. The release issue has no source, so this section names where its hold appears.

**Where the hold appears.** On the control issue ([The control issue](#the-control-issue)). When the window closes with nothing found, the Release controller makes the control issue Action needed ([issues.md](issues.md#action-needed)) with the fixed statement below, and records on the release issue's intent the `escalated` entry that raised it. The App keeps the control issue open so that new work can be paused, so it exists for every release, and a hold on it is one the maintainer already reads and removes. Until the store names the control issue, the release's step waits for it. While the hold stands, the release is opening and takes no other step, and, as for any hold on the control issue, no new work is admitted while work in flight finishes. The release cut before it gathers evidence and publishes on its own issue.

**The statement** is a fixed template that the control loop fills from the intent and the lookups:

```markdown
## Action needed: the release issue for v<version> could not be confirmed

**What blocks this issue.** Release v<version> has its milestone. Opening its release issue at <intent time> ended without an answer from GitHub, and <count> lookups of <app>'s issues, open and closed, updated since <lookup start>, found none carrying its marker; the last read at <last lookup time>. Until this is settled the release takes no step and no new work is admitted.

**Why the orchestrator cannot resolve it.** Limits: the request may have reached GitHub and not be listed yet, and opening the issue again could leave two release issues for one version, which the App cannot delete.

**What to do.** Nothing needs to be found first. If a release issue titled "<title>" by <app> is in milestone v<version>, the next lookup finds and uses it; otherwise the orchestrator opens it.

**Then** remove the `kindling/action-needed` label. The orchestrator looks up once more and opens the release issue only if it finds none. If a second release issue for v<version> appears afterwards, the release issue's status comment names it; close it as a duplicate if it is still open.
```

**What removing it permits.** When the history of the control issue ends with `released` after the entry the intent records, the next pass of the release issue's step looks up once more, in the same scope. A found issue becomes the checkpoint. Otherwise the step records on the intent that the permission is used, then opens the release issue once. The permission is spent by that one create, and new work resumes as from any hold on the control issue.

**How a repeat is then detected.** The create carries the same marker as the first, keyed by the version and the write.

- A pass that finds the permission used and no answer recorded treats the create as one whose outcome is unknown, so a crash between the record and the call never opens a second issue on one permission.
- An answer settles the create as for any keyed create. A success is the checkpoint, and every later pass uses it.
- An outcome left unknown starts a new observation window. If it closes with nothing found, the control issue is made Action needed again, with a new statement keyed by its new history entry, and only that entry's release permits another create.
- After a create made on a permission, the step looks up its scope at the capped interval for an hour, as [Retiring a stray](control-plane.md#repeated-github-writes) does. An issue the App authored that carries the release issue's key and is not the checkpoint is a stray: the step closes it as a duplicate of the release issue, reading its state first, and the release issue's status comment names it. A stray is never read. The phase, the steering and the planner's brief take the release issue from the checkpoint alone, so a label, a comment or a closing on a stray steers nothing.
- A stray that appears after the hour is one the maintainer closes, as the statement says. Removing the label accepts that residue, as it does for an issue filed for a source.

| Considered | Outcome |
| --- | --- |
| Open the issue again after the window and close a stray as a duplicate | Rejected. A closed duplicate is still a second release issue, and nothing tells the maintainer before it is made. |
| Keep looking up until the issue appears | Rejected. A request that never reached GitHub leaves nothing to find, and the release would wait for ever with nothing the maintainer can act on. |
| An Approval on the previous release's issue | Rejected. While that release is cut and not yet final, the hold stops its evidence and publishing steps, which have nothing to do with the next issue. The first release has no previous issue. |
| A notification alone, answered through the API | Rejected. An escalation is answered on GitHub ([Answering off the network](#answering-off-the-network)), and a notification has nothing to remove. |
| The maintainer opens the release issue by hand | Rejected. An issue the maintainer puts in a milestone is work in that release ([Steering](#steering)), so it could not also be the release issue, and its body is the App's plan. |
| Action needed on the control issue, whose removal permits one more lookup and one create | Chosen. The control issue always exists. The hold costs new admissions until the maintainer removes it, which is rare because it needs a create whose outcome stayed unknown through every lookup, and it gives the label one meaning wherever it appears on the control issue. Its removal is the permission the maintainer already gives for an issue filed for a source. |

### The control issue

**Requirement.** One open issue holds the pause of new work, so that pausing has a GitHub form ([Steering](#steering)), and neither new work nor a release held on it ([An unconfirmed release issue](#an-unconfirmed-release-issue)) stalls without a statement the maintainer can act on. The Scope controller opens the control issue when the store names none, as a keyed create under a fixed key ([Repeated GitHub writes](control-plane.md#repeated-github-writes)). Until the store names it, no new work is admitted, because the maintainer could not yet pause it, and work in flight finishes. The release issue's step waits for the control issue for the same reason.

The requirement differs from the release issue's in the way that decides the mechanism. A version must never have two release issues, open or closed, because a second one, even closed, is a second record of that release. Pausing needs one *open* issue: a second issue closed as a duplicate holds nothing, is never read, and leaves one issue to hold. A stray control issue can therefore be retired by closing it, which [When the window closes](control-plane.md#repeated-github-writes) allows for a kind whose stray can be kept from standing beside the one the checkpoint names.

**Where the hold appears.** Nowhere. When the window closes with nothing found, the Scope controller creates the control issue again under the same intent and records the checkpoint at once, as for a comment. No escalation is raised, because the maintainer has nothing to decide: whichever history happened, the result is one open control issue. This also settles a new installation, which has no issue of the App's on which a hold could appear.

**What removing it permits.** There is no label to remove. The create made again is permitted by the requirement itself, and new work is admitted as soon as the store names the issue. An outcome left unknown again starts a new observation window, after which the issue is created again once more. Each window costs about five minutes of admissions, and the event log records every unknown outcome and every create made again, so a GitHub that keeps failing creates shows in `seter status` as work waiting for the control issue.

**How a repeat is then detected.** Every create of the control issue carries the same marker, under its fixed key.

- The checkpoint names the control issue. Steering and every hold on it are read from the checkpointed issue alone, so a label, a comment or a closing on a stray steers nothing.
- A *stray* is an issue the App authored that carries the control issue's key and is not the issue the checkpoint names. After a create made again, the step looks up its scope at the capped interval for an hour, as [Retiring a stray](control-plane.md#repeated-github-writes) does. A stray that appears later is found by the resync's read of open issues, and is retired whenever it is found, because closing it is safe at any time.
- Retiring a stray closes it as a duplicate of the control issue, reading its state first, with a comment that names the control issue and says that a hold on the stray does nothing. The store records the stray as retired, so a stray the maintainer reopens is left open and is still never read.
- A hold the maintainer put on a stray before it was retired is not carried to the control issue. The closing comment notifies whoever acted on the stray and shows where new work is paused.

| Considered | Outcome |
| --- | --- |
| Action needed on another issue the App keeps, as the release issue is held on the control issue | Rejected. On a new installation the App has no issue of its own on which a hold could appear, and a second kept issue would need the same disposition. |
| Action needed on the release issue | Rejected. A target that configures no release tooling has no release issue, and the release issue's own unconfirmed create is held on the control issue, so each would wait for the other. |
| A notification alone, answered through the API | Rejected. An escalation is answered on GitHub ([Answering off the network](#answering-off-the-network)), and here the maintainer has nothing to answer. |
| The maintainer opens the control issue by hand | Rejected. A marker is read only in an issue the App authored, and the App's own create would still need a disposition. |
| Create again after the window and close a stray as a duplicate whenever it is found | Chosen. A closed stray leaves one open control issue, neither new work nor a release waits on the maintainer, and a new installation needs nothing that precedes it. |

## The target repository's contract

The contract of [target-repository.md](target-repository.md#the-file) gains release operations, each a configured command with JSON out against a schema this repository owns: the next version; cut, given a version and a revision; the status of a version, with its candidates, their qualification and publication, the next step, and any refusal marked terminal or not; advance a version by one step, given an optional retry reason; the journeys gate; the generated notes of a version; the confirmation of a final; and the draft advisories a published version resolves, with the update each needs. Each operation must succeed without acting when its step is already done. katl fulfils them with `scripts/katl-release` and its subcommands. The configuration beside them holds the admission categories, each a Choice value with the text the admission Decision is given, the `release.*` limits, the `washup.*` limits, which also apply to a target without release operations, and the release environment the App answers: its name, the workflow whose run publishes the final and the workflows that only check the publishing credential ([Answering the release environment](#answering-the-release-environment)). The priorities a draft may take are the target's `[labels]` priorities ([issues.md](issues.md#labels)), not part of this configuration.

## Measures

While a named milestone is worked without releases: its open issues over time, the time it spends dry, and the found work filed outside it. Releases finished and abandoned, and abandoned at the post-cut cap; days from plan to final; candidates per release; releases cut by their due date and the issues moved on at those cuts; re-plans per release; admissions after the cut by source and by the Decision's answer; defects found in a final after it shipped by the stage that could have caught them, and how long after it shipped; holds placed during a soak; found work filed, joined and not filed per release; the share of each plan that was found work; the share of planned issues closed by the cut; failed runs by the judge's answer, and retries after `flake` or `environment` that failed again; refusals filed that cleared without their fix; release environment requests by workflow and answer, how long each waited, and those found only by the resync; washups by kind, those that returned no findings, their drafts filed, and those drafts' outcomes: merged, closed as duplicates, or closed as not planned; Decision questions promoted to rules; and outside issues waiting and their age. [Starting values](#starting-values) names the measure that retunes each value.
