# Releases: the autonomous cycle

Status: proposal · Part of [katl-orchestrator](../north-star.md)

This design says how the orchestrator runs a release cycle without the maintainer in its path: which actions still need their authority and by what criterion, how the next release is planned, what evidence lets a candidate and a final ship, how work the orchestrator finds is filed and admitted, how each release is looked back on for what recurs, what bounds that loop, and how the maintainer steers it from GitHub. It settles [#64](https://github.com/katl-dev/orchestrator/issues/64). Building, qualifying, tagging, signing and publishing stay the target repository's release workflows, which the Release controller dispatches and reads through the App ([north star](../north-star.md), non-goals). Running the release, from choosing its version and cutting its branch to following each run and the steps after the final, is the Release controller's own loop ([The release loop](#the-release-loop)), and the target configures no command for it.

A target repository that configures no release, as this repository does, runs none of this: the Scope controller admits selected issues by rank and nothing is released. When its configuration also names a milestone, seter works that milestone until none of its issues is workable ([Working a named milestone](#working-a-named-milestone)).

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

`katl-dev/katl` releases with `scripts/katl-release` ([its reference](https://github.com/katl-dev/katl/blob/main/cmd/katl-release/README.md) and [release procedure](https://github.com/katl-dev/katl/blob/main/docs/development/releases.md), read 5 December 2026). Its state machine decides each step of a candidate and a final from Git and GitHub and refuses rather than guesses; versions are calendar versions with `-rc.N` candidates on a `release/<version>` branch; every release build repeats the VM regression suite and qualifies the bytes it publishes; and a final waits for a reviewer in the `release` deployment environment. The step each dispatch takes is decided inside katl's Release workflow, by `katl-release next` in its decide job; around it, `scripts/katl-release` lets an agent with an authenticated `gh` cut, dispatch, follow and inspect a release, and the procedure leaves the steps after the final, the baseline pin and the notes file, to whoever runs it. Its agent team's [release role](https://github.com/katl-dev/katl/blob/main/dev/agents/roles/release.md) requires the maintainer's explicit approval of every candidate, final and advisory, and after a cut admits only a shipped defect that causes data loss, an unreachable node, a wrong-target operation or a misleading security outcome; a defect in the notes, the candidate or the Release run; and a journey gap in a shipping change. This design keeps the workflows and the admission rule, replaces the approvals, and takes over what `scripts/katl-release` and the release role did around the workflows.

## The escalation set

### The criterion

An action needs the maintainer's authority when, and only when, one of these holds.

1. **It cannot be undone from the repository.** Once it is taken, no later change, release or edit removes its effect, so the orchestrator could not correct its own mistake.
2. **It exceeds a limit the maintainer set.** The limits are spend, attempts, the release limits of [Bounds](#bounds), and the direction fixed by the north star and explicit reservations. The maintainer delegates [bounded requirement choices](issues.md#the-maintainer-need) within that direction.
3. **It needs authority or access the orchestrator was not given.** A credential, something outside the repository, the orchestrator's own installation, and trust in text that an account not on the maintainer's list wrote.

Reaching a limit escalates only where the work cannot go on within it. Where a rule can stop, defer or abandon the work instead, as it does for most of the limits in [Bounds](#bounds), the rule does, and nothing escalates.

The [issue ceiling](budget.md#the-issue-ceiling) is such a rule. At `work.rescope_at` the controller checks the [allowances for first review, a verified narrowed replan and finishing an approved delivery](issues.md#rescoping-at-the-ceiling). If no allowance covers the next step, the controller can still [shrink or close the issue or wait for a diagnosed fix](issues.md#rescoping-at-the-ceiling) within the authorised spend. A failed or exhausted resolution with no permitted continuation needs authority to try again. The only automatic hold based on dollars alone is at `work.spend_cap`. A cut, deferral to another milestone or abandoned version releases neither limit.

Nothing else escalates, however consequential. Consequence is bounded by evidence and limits, not by approval, and an action whose mistake a later release corrects is not irreversible.

**A final release does not meet the first test.** What it publishes can be wrong, and the remedy is the one for any defect a merged change carries: a fix and the next patch release, which katl's update and rollback carry to operators. Its tag and version number are spent, which costs nothing. Gating it would put the maintainer in every cycle, which the north star's goals rule out. What stands in for their approval is the evidence of [Candidates and the final](#candidates-and-the-final), the candidate's soak, and the hold they can place on a release at any time ([Steering](#steering)).

**A security advisory does meet it.** Publishing one discloses a vulnerability and speaks for the project on security, and neither can be withdrawn.

### The set

| Escalation | Test | How it reaches the maintainer | What waits meanwhile |
| --- | --- | --- | --- |
| Publishing a security advisory | 1 | Once a final is published and verified, a notification names it and links each draft advisory of the repository ([Advisories](#advisories)). The maintainer updates and publishes the advisory from its page, or closes it. The App never writes or publishes one | That advisory. The release has shipped and the next cycle runs |
| Merging a change to a protected section of the north star | 2, direction | Action needed on its issue and the pull request with the changed text quoted; removing the label from both approves that head ([issues.md](issues.md#design-issues), [On the pull request](issues.md#on-the-pull-request)) | That pull request and what waits on its issue |
| A change to the north star or a requirement choice outside the delegation or left unsettled by the judge | 2, direction | A `maintainer` need: Action needed with the options and a recommendation ([issues.md](issues.md#the-maintainer-need)) | That issue and what waits on it |
| A WorkItem at its spend cap | 2, spend | Action needed in the spend category. Removing the label releases the item, and its spend counts afresh from the release | That item |
| Spent attempts and triages, or a mechanical cause | 2, attempts | Action needed when [diagnosis](issues.md#diagnosis) leaves no permitted continuation or a direct hold rule applies. Include the cause when known | That item |
| Two releases abandoned in a row | 2, releases | Action needed on the next release's issue ([Abandoning a version](#abandoning-a-version)) | That release's cut. Work on its issues continues |
| Opening a release issue whose create stayed unconfirmed through its lookups | 2, direction: one release issue per version | Action needed on the control issue with a fixed statement ([An unconfirmed release issue](#an-unconfirmed-release-issue)) | That release, and the admission of new work. Work in flight finishes and the release cut before it publishes |
| Access, a credential, something outside the repository, the orchestrator's installation | 3 | A `maintainer` need: Action needed | That item |
| Waiting work that no registered runner can take | 3, installation | A notification, since no issue owns it ([human-interface.md](human-interface.md)) | That work |
| Vouching for an issue from an account that is not trusted | 3, trust | Nothing is sent. The issue is listed as waiting ([Outside issues](#outside-issues)) | That issue |

An **Approval** is an escalation that authorises one action: publishing an advisory, or merging a head that changes a protected section. Every other row is a hold on an item. Approvals and holds appear on GitHub as [Action needed](issues.md#action-needed), with three exceptions: the advisory, whose content must stay private until it is published; the runner row, which has no issue; and an outside issue, which simply stays unadmitted.

### What replaces each gate

| Gate before this design | Replaced by |
| --- | --- |
| A Release created by maintainer approval | The Release controller opens the next release when the release in work is cut, or at start when none is open, and the Release planner plans it ([Planning](#planning)) |
| Candidate publication, an Approval | A rule over recorded evidence ([Evidence](#evidence)) |
| Final publication, an Approval | The same rule, after the candidate's soak, with the hold as the maintainer's stop |
| Security advisory, an Approval | Kept, and answered on the advisory itself |
| Scope change after a cut, an Approval; the admission rule ending in a Decision or the maintainer | Admission by the finding's source where the source decides, otherwise an admission Decision whose default is to admit. The cap on admissions after a cut ends in abandoning the version, not in the maintainer ([Admission](#admission)) |
| Milestone merge, an Approval | A rule: the cut moves unfinished issues on to `next-release`, and the final and abandoning a version move what is still open there before closing the version milestone |
| Budget raise, an Approval | A pool past its pacing waits for its reset. Within its cap an issue at its ceiling may use the [allowances for first review, a verified narrowed replan and finishing an approved delivery](issues.md#rescoping-at-the-ceiling) before one resolution of any remaining stop. Reaching the cap itself is the spend escalation above. The maintainer changes limits in configuration. |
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

**Decided here: work before a cut is in a milestone titled `next-release`, the cut renames it to the release's version and creates a new `next-release`, and a release's version milestone is closed when the release ships or its version is abandoned.**

### The milestones

The release in work has no version. Its milestone carries the title that `scope.milestone` configures ([target-repository.md](target-repository.md#the-file)), `next-release` for katl, and this design calls it `next-release`. Its due date is the release's cut. Every issue the release in work holds is in it: what the plan placed, what the maintainer put there and the found work that joined. With release configuration, one open milestone carries that title at all times, and the App never closes it: a `next-release` milestone stops being `next-release` only by the rename at its cut.

**The cut chooses the version.** When the cut rule holds, the Release controller takes the version by the configured scheme ([Versions](#versions)), so the version is chosen when what the release holds is known and not when its planning starts. It renames `next-release` to `v<version>`, which becomes the release's **version milestone**, and creates a new `next-release` with a due date one `release.cadence` ahead (seven days to start, [Starting values](#starting-values)). A rename keeps the milestone's number, so every issue in it stays in it, and links to it and the store's reference to it hold. The new `next-release` is the release in work, and its planning fills it, first with the cut release's unfinished issues ([Working and the cut](#working-and-the-cut)). The order of the cut's writes and how a repeat finds each are in [The record on GitHub](#the-record-on-github).

**A version milestone closes when its release ends.** When the final is published, or the version is abandoned ([Abandoning a version](#abandoning-a-version)), the Release controller first moves every issue still open in the version milestone, other than the release issue, to `next-release`, and then closes the milestone. Nothing open stays in a closed milestone, and the closed milestone holds what the release shipped and nothing else. The agent team's "Next release" milestone was never closed, so a release shipped and the same milestone went on carrying work with nothing marking what the release held; here the close is a step of the final and of abandoning, which the release's phase does not pass without, and not a cleanup that can be forgotten. An issue that leaves at the final is one admitted after the cut whose fix did not ship, or one the maintainer put there that was never finished, so it is work for the next release either way. An issue that leaves when a version is abandoned is unfinished work of that release, which the release in work now carries.

**The title is configuration, in the key that already names the milestone seter works.** A target that runs the cycle sets `scope.milestone`, and release configuration without it is a validation error. One key keeps one owner for the milestone seter works in both modes, and the title is the project's word, not seter's. The title must not be one a release takes, since the cut could then not create the next `next-release` beside the renamed one: GitHub keeps milestone titles unique within a repository. A target that works a versioned milestone in the named-milestone mode, such as katl's `v2026.12.0`, renames it to `next-release` and sets the key to that title before it adds release configuration ([katl-migration.md](../katl-migration.md)).

| Considered | Outcome |
| --- | --- |
| Take the version when the release is opened, and name its milestone `v<version>` from the start | Rejected. The version is fixed before any of the work exists, and the milestone the work goes into has a different title each cycle, so no configuration can name it. |
| One `next-release` milestone for ever, with what each release held recorded elsewhere | Rejected. A milestone that is never closed is the failure above, and nothing on GitHub would show what a release held. |
| Create the version milestone at the cut and move the shipped work into it | Rejected. It writes once per issue where a rename writes once, and links to the milestone in work would then point at the next release. |
| A fixed title, `next-release`, in code | Rejected. `scope.milestone` already names the milestone worked, and a fixed name would be a second owner. |
| `next-release` renamed at the cut, a new one created, the version milestone closed when its release ends | Chosen. |

### The release issue

Each release has a **release issue** in its milestone, written by the App. Its body is the plan; its comments hold the evidence of each publishing step and a status comment; its status comment shows the attempts charged to the release, which the store keeps ([control-plane.md](control-plane.md#what-github-shows)). The maintainer steers a release on its issue.

Before the cut the release has no version, so its issue is opened in `next-release` with the title "Next release", and its marker holds the **release key**: the milestone's number, and the count of release issues the App closed as not planned in that milestone before it, which starts at zero. The key comes from GitHub alone, so a restored store finds the same issue, and it holds across the rename because the number does. At the cut, after the rename, the App sets the issue's title to "Release v<version>" and adds the version to its marker. The plan in its body stays with it, since the issue never leaves the milestone.

### A fix release's milestone

A fix release is cut from a shipped release's final while `next-release` is in work, as the agent team shipped `v2026.11.8`; when one opens and what it holds are in [A fix release](#a-fix-release). It is a cut release from its opening: the Release controller takes its version then ([Versions](#versions)), creates its version milestone `v<version>` directly and opens its release issue there, keyed by that milestone's number like any other. It never renames, creates or moves anything in `next-release`, and the release in work goes on as before. Its milestone closes as any version milestone does, its open issues moving to `next-release`. It is the one cut release while it is open, so it opens only when no other cut release is open.

## Planning

**When.** The Release controller opens a release when the release in work is cut, or when no release is open. It takes no version, which the cut takes ([The milestones](#the-milestones)): the release opens in `next-release`, which the cut has just created, or which already carries the configured title when the cycle starts and is adopted ([Working a named milestone](#working-a-named-milestone)), or which the controller creates, with a due date one `release.cadence` ahead (seven days to start, [Starting values](#starting-values)), when no open milestone carries it. It opens the release issue there and starts the Release planner. A release with nothing to plan is opened anyway, and its cut waits for merged work.

**The Release planner** is a role ([roles.md](roles.md)) that chooses and orders a release's issues. It runs on `claude/opus/medium`, then `codex/sol/medium`, on a read-only checkout of the default branch, with the tracker tools and, as an authoring role under principle 10, the network and its harness's web tools: a release of katl may follow an upstream release whose date is on the web. It judges no code change, so the reason the reviewers have no web tools does not apply.

Its brief, which code builds, holds:

- the **candidates**: every open, admitted issue of a selected kind that no other open release's milestone holds and that is neither skipped nor held, each with its number, kind, priority, whether the maintainer or the App filed it and from what, its open blockers, and the number of selected issues that wait on it;
- the issues the maintainer has put in this milestone, counting one the cut moved on from the cut release's milestone as the maintainer's when the maintainer had put it there, as GitHub's record of its milestone events shows;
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
| `drafts` | List of at most three: a Choice of `task` or `design`, a Line for the title, Prose for the body, the nullable [operator workflow](roles.md#the-operator-workflow) and Issue references to the planned issues that wait for it | Work that a planned issue needs and no issue holds. Each is found work |
| `summary` | Prose | What the release is for, for the release issue |

**What code does with it.** It validates the result, with the agent layer's one repair turn: each issue is one of the candidates, none repeats, and their number is within capacity. It files the drafts through [intake](issues.md#filing-an-issue), which may resolve each to an existing issue. It then completes the plan without asking anyone: every issue the maintainer put in the milestone and every candidate at the top priority are added where the planner left them out, after the planner's issues and in rank order; every open blocker of a planned issue is placed before it, as a design issue or spike that blocks selected work already is ([issues.md](issues.md#design-issues)); and the plan is cut to capacity from its tail, never dropping an issue the maintainer placed or one at the top priority. Finally it sets each planned issue's milestone to `next-release`, takes out of it every issue the App placed there that the plan leaves out, the cut's moves included, unless its work has started, and writes the release issue's body: the order, rendered from the Issue references, and the summary under a heading. The Scope controller's plan order is that body.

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

**How it is selected.** The key `scope.milestone` of the target configuration ([target-repository.md](target-repository.md#the-file)) holds a milestone's title. The control plane resolves the title to the open milestone that carries it on each resync, and records its number with the configuration's commit. GitHub keeps milestone titles unique within a repository, so a title names at most one. With the key absent, nothing changes from the case above: the Scope controller admits every selected issue by rank. The milestone is named in configuration rather than by a command for three reasons: the maintainer steers from GitHub, and a change to the file is a reviewed commit that GitHub keeps; the store holds nothing that a restore would lose; and a title survives the cut's rename of the milestone in work ([#460](https://github.com/katl-dev/orchestrator/issues/460)), since the name stays with the work and not with the number.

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

**How it gives way to the release cycle.** The cycle starts when the target configuration adds its release configuration ([The target repository's contract](#the-target-repositorys-contract)). On its first pass with no release open, the Release controller adopts the milestone named by `scope.milestone` as the release in work, instead of creating one. It creates no milestone, moves no issue, and plans with every issue already in the milestone counted as one the maintainer placed, so the first plan orders them and may add to them but removes none. Pointing seter at the milestone was the maintainer's act over everything in it. From then on, the cycle's rules govern the named milestone, which is the cycle's `next-release` ([The milestones](#the-milestones)): found work joins it by [Found work](#found-work), and its cut renames it to the release's version and creates the next `next-release` ([Working and the cut](#working-and-the-cut)). A milestone whose title is a version is renamed by the maintainer before the release configuration is added, since the cut could not create a second milestone with that title. A milestone holding more than `release.size` issues is the maintainer's choice, and the maintainer thins it before adding the release configuration if a smaller first release is wanted.

| Considered | Outcome |
| --- | --- |
| A CLI command that records the milestone in the store | Rejected. The CLI needs the internal network, a restore loses the choice, and the maintainer steers from GitHub. |
| The milestone's number in configuration | Rejected. The number changes whenever a new milestone takes the role of the milestone in work, and the maintainer reads titles. |
| The Release controller opens the release, with the named milestone as its plan, from the start | Rejected for the first use. It plans and cuts, which the maintainer has not asked for, and it would cap a 107-issue milestone at `release.size`. |
| Found work joins the named milestone by the release rule | Rejected. The bounds count per release, and with no release the milestone could grow faster than it is worked. |
| A configured milestone, worked until dry, that the Release controller later adopts in place | Chosen. |

## Working and the cut

The Scope controller admits the release's issues as WorkItems in the work order, the top priority first and then plan order, once their blockers have merged ([control-plane.md](control-plane.md#the-work-order)). From the cut, the cut release's admitted findings and backports go ahead of all of them. It admits an issue no release holds only when it blocks one that a release holds.

**The cut rule.** The release in work is cut when it is not held, no other cut release is open, and either every issue in its milestone is closed, or its due date has passed and every open issue in it at the top priority is closed. The cut revision is the newest head of the default branch whose required checks passed. A release with no change merged since the previous final is not cut, and its due date moves one cadence on.

**At the cut**, the Release controller, in this order:

1. takes the version by the configured scheme ([Versions](#versions)) and records the version and the cut revision in the store;
2. renames `next-release` to `v<version>`, and sets the release issue's title and marker ([The release issue](#the-release-issue)), so GitHub carries the version from here on and a restored store reads it from the milestone instead of taking it again, when the month or the repository's tags may have moved it;
3. cuts the release branch by dispatching the target's cut workflow with the version and the cut revision, and checks the publishing credential ([The cut step](#the-cut-step));
4. creates a new `next-release` with a due date one cadence ahead, and opens the next release in it ([Planning](#planning));
5. moves every issue still open in the version milestone, other than the release issue and those at the top priority, to the new `next-release`;
6. starts the next release's planner, which keeps or takes out what the move brought, as [Planning](#planning) says.

What the version milestone keeps is what the cut release holds: its closed issues, which are the work it ships, its release issue, and an open issue at the top priority, which holds the cut release and not the next one. The findings admitted after the cut join it later ([After the cut](#after-the-cut)). Everything else open moves, including an issue the maintainer put in `next-release` before the cut: they put it in the release in work, which is now the next one, and the next plan keeps it as theirs. Work in flight on a moved issue continues and ships in the next release. These moves are the milestone merges that used to need an Approval; the milestone is GitHub's record of them, and a comment on the release issue lists them. The rename must come before the create, since GitHub keeps milestone titles unique, and how a crash between them is found is in [The record on GitHub](#the-record-on-github).

## Admission

### Found work

**Found work** is an issue the App files that no open issue waits on when it is filed: a reviewer's or implementer's follow-up, an architecture review's `issue`, a journey surprise that reproduces without blocking its change, a journey gap, a flake, a Release planner's draft and a washup's draft. An issue filed to unblock another, by triage or by a spike's grooming, is not found work: the triage budget and a spike's list of at most five follow-ups already bound it, and its dependant needs it.

A reviewer's follow-ups have no cap ([delivery.md](delivery.md#review-convergence)). What bounds them is that they are filed once per merged pull request, from the last review of the merged head, after the review's checker has removed duplicates within the review and of open work and grouped the findings that one change would fix, and that intake then matches each against open issues. Beyond that, `release.found_filed` bounds the found work filed during one release, as it does for every other source ([Bounds](#bounds)).

Found work is filed through intake ([issues.md](issues.md#filing-an-issue)) and gets, without a model call of its own:

- **a priority**, from a Choice in the result of the role that drafted it, over the configured priorities without the top one, or `priority.found_work` where the result has none ([target-repository.md](target-repository.md#intake-and-queue-data)). Code assigns top priority to an outstanding ownership repair ([delivery.md](delivery.md#what-code-does-with-it)). A [spread correction](delivery.md#what-the-reviewer-decides) takes `priority.found_work` and counts against the same filing and admission bounds. Otherwise only the maintainer and admission as a release blocker after the cut give found work top priority.
- **a lane**, copied from the issue or pull request it came from, as its area labels are ([issues.md](issues.md#labels)).

The scheduled Groomer may later change the priority or lane of an issue the App filed, never to the top priority and never a priority the maintainer set ([issues.md](issues.md#priority)).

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

**The admission Decision** reads the finding's issue, its evidence and the release's list of changes, and returns a Choice of one of the target repository's configured admission categories, which for katl are the shipped-defect categories of its release role, `limitation`, or `defer`, with a Line of reason. `defer` sends the finding to the release in work as found work. `limitation` ships the release with the finding as a known limitation: the finding goes to the release in work as found work, and code files a release blocker, admitted by rule like a notes correction ([The Release-notes check](#the-release-notes-check)), whose body quotes the finding and the reason and asks for the notes' source to state the limitation. It is the answer for a defect that operators can avoid once told, where stopping the release would hold back fixes they need more. At its deadline, or with no valid answer, the default is to admit. The two errors are unequal: a wrong admission costs a fix and a candidate, within the cap below, while a wrong deferral ships a defect such as data loss in a final. The Scope controller asks it; nothing asks the maintainer.

**An admitted finding is a release blocker.** It joins the cut release's milestone, is scheduled as the top priority and skips the batch window ([delivery.md](delivery.md#agent-boundary)). Its fix merges to the default branch like any change, and the Release controller then carries the fix's commits to the release branch as a backport pull request: the runner applies them, a conflict goes to the resolver and a failed check to the fixer ([delivery.md](delivery.md#rebases)), and the backport is merged like a rebased head. **The same-patch check** decides whether it is re-checked: a backport whose diff is the merged fix's diff, compared as Git's patch identity compares them, is the change that was already reviewed, so it gets no review and is squash-merged once the release branch's required checks pass on it; a backport the resolver or the fixer changed differs, and goes to the Re-checker like any head they changed ([delivery.md](delivery.md#rebases)). The finding is resolved for the release when its backport has merged.

**The cap.** When admissions after the cut, not counting the maintainer's, would exceed `release.post_cut_admitted` (three to start), the release is abandoned ([Abandoning a version](#abandoning-a-version)) instead. A release that keeps finding defects in itself is not converging, and its fixes reach operators sooner in the next release cut from the default branch than in a long line of backports.

## The release loop

**Decided here: the Release controller runs the release itself, through the App. It chooses the version, dispatches the target's cut, release and credential workflows, follows each run and reads its outcome over GitHub's API, answers the release environment, verifies what a final published and opens the change that follows it. The target configures workflows and data, never a release command, and the step each dispatch of its release workflow takes stays that workflow's decision.**

A release command has nowhere to run. katl's `scripts/katl-release` needs an authenticated `gh`, and no sandbox profile or host unit holds a GitHub credential ([target-repository.md](target-repository.md#how-a-command-runs)), which is the boundary that keeps an attempt and a runner host from publishing. Every step around the workflows is a read or a write on GitHub that the App can make itself, and tracking the course of a release is the control loop's own work ([north star](../north-star.md), non-goals). What stays the target's is what builds, qualifies, signs and publishes the product: the workflows, the credentials their environments hold, and the decision each run makes from the repository's state, which for katl is its release state machine.

### What the target provides

The release configuration ([The target repository's contract](#the-target-repositorys-contract)) names each of these. For katl they exist today.

- **A cut workflow**, dispatched on the default branch with the version and the cut revision as inputs, that creates the version's release branch at that revision and succeeds without acting when the branch already points there. katl's `Cut release` (`cut-release.yml`).
- **A release workflow**, dispatched on a release branch with an optional retry reason as its input, that takes the next step of that version from the repository's state: a candidate, built, qualified and published as a pre-release, or the final, built and qualified, then published by a job in the release environment. Its runs on one branch are serialised, a run refuses while another is active, and a run that finds no step to take fails in a job the configuration names, the **decide job**. katl's `Release` (`release.yml`) and its `Decide` job.
- **Credential check workflows**, dispatched on a release branch, that use the publishing credential and publish nothing. katl's `release-credential.yml`.
- **The release environment**, which guards the job that publishes a final ([Answering the release environment](#answering-the-release-environment)).
- **Published releases** under fixed tags: the final as `v<version>`, each candidate as a pre-release whose tag begins `v<version>-`. The notes are the release's body or an asset the configuration names, and an asset the configuration names may list every other asset's SHA-256.
- **The files the change after a final updates**, as data in the configuration ([After the final](#after-the-final)).

### Versions

The configuration names a version scheme, and the one scheme is `calendar`: `<year>.<month>.<patch>`, without leading zeros, which is katl's. The year and month are those of the moment the version is taken, in UTC, and the patch is one more than the highest patch of that month among the repository's tags (`v<version>` and every `v<version>-` suffix), its release branches and its milestones titled `v<version>`, open or closed, or 0 when there is none. Counting all three means a number is never taken twice: a tag that burnt, a branch that was cut and the closed milestone of an abandoned version each spend theirs. The version is read from GitHub at the moment it is taken and recorded in the store, so a restore finds it again from the milestone's title. A second scheme is added when a target needs one.

### Following a run

**A dispatch is a keyed write.** Before it, the Release controller records the intent in the store: the workflow, the ref, the inputs, the version, the step it expects and the head commit. It then dispatches the workflow with `return_run_details`, which makes GitHub answer with the run's ID, and records the run. When the response is lost, it lists that workflow's runs on that ref whose event is `workflow_dispatch`, whose triggering actor is the App and that were created since the intent, and the run found is its run; when the lookups of the observation window ([Repeated GitHub writes](control-plane.md#repeated-github-writes)) find none, it dispatches again under the same intent. A second dispatch is harmless: the release workflow refuses while a run of the branch is active and otherwise takes its step from the repository's state, and the cut workflow succeeds without acting when the branch is already at the revision.

**The run record.** A `workflow_run` delivery wakes the controller, and every pass and resync reads each of its runs that is not yet recorded as completed. A completed run's conclusion and its jobs, each with its name and conclusion, are recorded with the intent. These records, with the evidence records of [Evidence](#evidence), are the Release controller's own record of the release, and every later step reads them and GitHub, never a person's report and never a command's. The controller never blocks on a run; it records what it waits for and requeues.

**Reading what a run did.** The release workflow chooses its step, so the controller reads the outcome from GitHub instead of assuming it. A candidate is published at a commit when a published pre-release whose tag begins `v<version>-` points at that commit. The final is published when a published release that is not a pre-release carries the tag `v<version>`. A succeeded run is checked against the step its intent expected; a run that published nothing new, or published something else, is recorded as it is, and the next pass decides from what GitHub now shows.

### The cut step

When the cut rule holds ([Working and the cut](#working-and-the-cut)), the controller takes the version ([Versions](#versions)) and dispatches the cut workflow with the version and the cut revision. Once the run succeeds, it reads the release branch and requires its head to be the cut revision; a branch at any other commit is a failed cut ([What a failure causes](#what-a-failure-causes)). It then dispatches each credential check workflow on the release branch and answers its request in the release environment by the credential row of [The answer](#answering-the-release-environment). A successful credential run on the branch since the cut is candidate evidence, so the publishing credential and the environment's protection rule are exercised at every cut, before any candidate is built. Release-only paths that run for the first time at a publication are where the agent team's releases failed most, in five of eight versions, and this moves the first use of both to the cut, where a failure costs a retry and publishes nothing.

### Candidates and the final dispatched

On each pass, a cut release whose next step's evidence holds ([Evidence](#evidence)) and which has no active run of the controller's gets one dispatch of the release workflow on its branch: with no candidate published at the branch head, the step it expects is a candidate; with the candidate at the head through its soak, it is the final. A dispatch carries a retry reason only after the Journey judge answered `flake` or `environment` for a failed build at that head, and then the judge's reason ([Judging a failed run](#judging-a-failed-run)). A candidate that has stood its soak is dispatched for its final on the first pass after, so a green candidate never waits on someone to take the next step. The final's run waits in the release environment, where the App answers from the run record and the evidence it records at the request.

### After the final

A published final is followed, in this order, by steps of the release's `done` phase ([The record on GitHub](#the-record-on-github)):

1. **Verify the publication.** The release `v<version>` is published, is not a pre-release and points at the commit of the candidate the final's evidence named. With a checksum asset configured, the release's assets are exactly that asset and the files it lists, each with the GitHub asset digest its line gives, and GitHub lists an attestation for the checksum asset's digest. The attestation's signature is verified by the target's workflow before it publishes, as katl's Release validation and publish job do; the controller checks that the release on GitHub is the one the workflow verified. A failed verification files an issue at the top priority that quotes what failed.
2. **Tell the maintainer about advisories** ([Advisories](#advisories)), only now, so no advisory can name a version before it is published and verified.
3. **Open the change after the final.** When the configuration lists files for it, the controller files an issue for it, keyed by the version, at the top priority and in no milestone, and its WorkItem's first round is the runner's, not an implementer's: on a worktree of the default branch's head, the runner writes each configured file with its templated content and moves each configured file that exists, commits with a message code builds, and pushes; the controller opens the pull request. For katl this sets `scripts/production-upgrade-baseline.txt` to `v<version>` and moves `docs/releases/next.md` to `docs/releases/<version>.md`. Its content is fixed by configuration on the default branch, so it gets no review; it goes through the required checks and the merge queue like any change, and a failing check is worked from there as on any WorkItem. This pull request is the only way the default branch's baseline moves to the new release, so the default branch's CI meets the new release in a change of its own and never at run time, which is how a published release broke `main` under the agent team.
4. **Close the release.** Every issue still open in the milestone moves to the release in work's milestone, the milestone is closed, and the release issue is closed with a comment that links the release, its verification and the change after the final.

### A fix release

**When one opens is a Decision.** When an issue at the top priority closes on a merged change after the latest final was published, and no cut release is open, the Release controller asks the **fix-release Decision**: given the issue, its fix, the latest final and the release in work's due date and progress, a Choice of `fix` or `next` with a Line of reason. `fix` opens a fix release; `next` leaves the fix to ship with the release in work. At its deadline, or with no valid answer, the default is `fix`: a wrong `fix` costs a release's runs, and a wrong `next` leaves operators with a defect that someone judged most urgent for up to a cadence. Nothing asks the maintainer.

**What it holds.** A fix release is a cut release from its opening. Its version is taken then ([Versions](#versions)), in a version milestone of its own ([A fix release's milestone](#a-fix-releases-milestone)), its branch is cut at the commit of the latest final, and each fix it was opened for reaches the branch as a backport through the same-patch check ([After the cut](#after-the-cut)), so it ships the fixes and nothing else that merged since. Because it is cut from the final and not from the default branch's head, nothing needs to be held out of the merge queue before its cut, as the agent team held product changes out before cutting `v2026.11.8`. From there it gathers evidence, publishes and closes like any cut release, and while it is open the release in work is not cut.

### Who takes each step

| Step of the agent team's release loop | Taken by |
| --- | --- |
| Readiness: blockers merged | Rule: the cut rule ([Working and the cut](#working-and-the-cut)) |
| Readiness: every merged user-facing change has a passing journey | Rule over the store's journey records ([Evidence](#evidence)) |
| Readiness: the candidate run green | Rule over the run record ([Following a run](#following-a-run)) |
| Readiness: the notes reviewed | Worker: the Release-notes check ([The Release-notes check](#the-release-notes-check)) |
| The cut, and verifying the branch head | Rule ([The cut step](#the-cut-step)) |
| Checking the publishing credential | Rule ([The cut step](#the-cut-step)) |
| Dispatching a candidate and the final, following the run | Rule ([Candidates and the final dispatched](#candidates-and-the-final-dispatched)) |
| Answering the release environment | Rule ([Answering the release environment](#answering-the-release-environment)) |
| Verifying the published assets, checksums and attestations | Rule ([After the final](#after-the-final)) |
| The baseline pin and the notes file | Rule, as a change through the checks and the merge queue ([After the final](#after-the-final)) |
| Moving unfinished issues on and closing the milestone | Rule ([After the final](#after-the-final), [Abandoning a version](#abandoning-a-version)) |
| A burnt tag, and renumbering the milestone and the tracker for the next version | The Journey judge's `spent` on a refusal, then the rule of [A burnt version](#a-burnt-version) |
| Backports, the same-patch check and their merge | Rule, with the resolver and the fixer as for any rebase ([After the cut](#after-the-cut)) |
| Whether a late finding stops the release or becomes a known limitation | The admission Decision: admit, `limitation` or `defer` ([After the cut](#after-the-cut)) |
| Whether to ship a fix release in place of the planned scope | The fix-release Decision ([A fix release](#a-fix-release)); clearing the merge queue is not needed |
| Whether a failed run is a flake or a defect | The Journey judge ([Judging a failed run](#judging-a-failed-run)) |
| What the notes may claim from the evidence | Worker: the Release-notes check, whose brief holds the evidence |
| Publishing a security advisory | The maintainer, the one escalation a release raises ([Advisories](#advisories)) |

| Considered | Outcome |
| --- | --- |
| The target's release operations as configured commands, as this design first had them | Rejected. A command that dispatches or reads GitHub needs a credential no profile holds, and a host unit given one could publish from a runner host. |
| Give a host unit a read-only GitHub token for the target's status command | Rejected. It keeps the target's tooling running the cycle, which is the function seter takes over, and the controller would still need its own record to answer the environment. |
| The Release controller re-derives the target's release state machine to choose each step | Rejected. The step is the release workflow's decision, made from the branch's own tooling, and a second copy would disagree with it. |
| A worker, such as an implementer, makes the change after the final | Rejected. Its content is fixed by configuration, and a model adds cost and a chance to get it wrong. |
| The App dispatches the target's workflows and reads their outcome, the target's workflows keep each step's decision, and the steps around them are rules, Decisions and workers | Chosen. |

## Candidates and the final

The release workflow decides the step each run takes and refuses what it cannot do. The Release controller decides when to cut, when evidence suffices to dispatch the next step, how to answer the release environment and what a failure causes, and reads what each run did from GitHub; it never re-derives a step the workflow decides.

### Evidence

| Evidence | Candidate | Final | Source |
| --- | --- | --- | --- |
| The release branch head's required checks passed | Yes | Yes | The target's CI |
| Every credential check workflow has a successful run on the release branch since the cut | Yes | Yes | The run record ([The cut step](#the-cut-step)) |
| Every user-facing change in the release has a passing journey ([journeys.md](journeys.md)): each pull request the release holds, merged on the default branch since the previous final or backported, that is `user-facing` | Yes | Yes | The store's journey records |
| Release qualification's own journeys passed on the candidate at the head | | Yes | Journey runner and judge ([journeys.md](journeys.md)) |
| The Release-notes check found no correction in the notes of the candidate at the head | | Yes | Release-notes check |
| Every admitted finding's backport has merged | Yes | Yes | GitHub |
| A candidate at the head was published by a run of the controller's that succeeded, `release.soak` ago (24 hours to start), and nothing was admitted since | | Yes | The run record and GitHub's release |
| The final's run is the controller's dispatch for the final at the head, and it reached the release environment | | Yes | The run record and the run's pending deployment |
| The release issue is not held | Yes | Yes | GitHub |

**What the target's workflow vouches for.** That the bytes qualified, that their checksums and attestations hold, and that a final's bytes are equivalent to its candidate's are the release workflow's checks, which run inside the run before it publishes or asks for approval. katl's Release validation and qualification jobs do this, and its publish job confirms the decision again after approval. A candidate published by a successful run, and a final run that has reached the release environment, therefore carry that qualification, and the controller does not repeat it.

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

**Decided: the Release controller answers every request in the target's release environment from what it reads at the answer, approves only a final that its own record names as its dispatch for the release's final at the head and whose evidence it has just recorded, or a credential check on the head of an open release's branch, leaves a request pending only while the release issue is held, and rejects everything else, including any request older than `release.approval_window`.**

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
| A run of the final's workflow that the Release controller's run record names as its dispatch for this version's final at this commit, and the final's evidence holds | Record the final's evidence, post its comment, then approve | A link to the evidence comment |
| Anything else: a final the controller did not dispatch, or one whose evidence does not hold | Reject | That the Release controller dispatches finals, or the evidence item that failed |

- **The final's evidence is recorded at the request.** For a final, the step that publishes is the approval, so the evidence is recorded and its comment posted when the request is answered, keyed by the version, the step and the run's head commit, and the approval follows both writes ([Recorded before it is used](#evidence)). Every item is readable then: the run reached the environment only after its own qualification, and every other item is the store's or GitHub's. A run is the controller's dispatch when the run record names it, or when the lookup of [Following a run](#following-a-run) finds it for an intent whose response was lost: the App triggered it, on this branch, since the intent for the final at this head. Rejecting a final publishes nothing; a final whose evidence fails goes through [What a failure causes](#what-a-failure-causes), and the next dispatch rebuilds the final.
- **A final the controller did not dispatch is rejected.** The record ties the evidence to the dispatch, so a final dispatched by anyone else, the maintainer included, has no record to approve from. It is answered at once and not left to the timeout, so it never holds the release group, and the controller dispatches the final itself on its next pass once the evidence holds. The maintainer who wants a release to stop holds it instead ([Steering](#steering)).
- **The target's check after approval still stands.** katl's publish job confirms the decision again before it creates anything, so a branch that moved between the answer and the job still publishes nothing. The App's answer does not replace that check, and the check does not replace the answer.
- **The credential check is approved, not moved.** katl's `release-credential.yml` exists to show that the publishing key in `release` works before a release is dispatched, and the key is an environment secret of `release`, so the check cannot move to another environment without a second copy of the key. Rejecting it would leave a check nobody can run, since bypass is off. Approving it gives the key to code at the head of a release branch, which is the code the publish job runs with the same key, behind the same branch protection. It publishes nothing. The Release controller dispatches it after each cut ([The cut step](#the-cut-step)), and a run the maintainer dispatches is answered by the same row.
- **Pending is the hold, and only the hold.** A hold means nothing is done with the release, and approving and rejecting are both acts. While held, the request waits and the App posts one status report on the run saying so. It posts at most one status report per distinct reason and never more than GitHub's ten, each within its 1024 characters. When the hold is lifted, the rows are read again, so a request held past the window is rejected and rebuilt.
- **Safe to repeat.** Before answering, the controller reads the run's pending deployments again. A run that no longer lists the environment has been answered or has timed out, and nothing is sent. When an answer's response is lost, the next pass makes the same read, so a request is never answered twice. The store records each answer with the run, the environment, the state and the reason; the status comment shows the latest and [Measures](#measures) counts them. A recorded answer is never what decides the next one.

**The 30-day timeout and the final's artifacts.** GitHub fails a job whose rule is not answered within 30 days of the request. katl's state machine asks that the final build's artifact retention exceed the approval timeout, and its release builds keep their artifacts 30 days from upload, which happens before the request, so at the edge an approval could reach a run whose bundle has expired. The App never approves near that edge: it rejects a request older than `release.approval_window`, one day to start, and the controller's next dispatch builds the final again with fresh artifacts. The window is the approval timeout the target's retention has to exceed, and it is configuration that the maintainer keeps below the target's retention. The 30-day timeout is reached only while the control plane is down for that long, which the operator restores; the job then fails without publishing, which katl's state machine treats as an unapproved final and builds again.

| Considered | Outcome |
| --- | --- |
| Answer only requests the store recorded a dispatch for | Rejected. A missed webhook or a dispatch by the maintainer would be left to the 30-day timeout, holding katl's release concurrency group. Every request is answered, and the record decides only whether a final is approved. |
| Approve a final the target's status command reports as waiting with a qualified record | Rejected. It needs a release command of the target's, and the controller's own record of what it dispatched already names the run. |
| Leave a request pending until its evidence holds | Rejected. Every evidence item is final by the time the publish job asks, and a waiting run blocks every other dispatch on the branch. |
| Reject credential checks, or move them to another environment | Rejected. The first leaves a check nobody can run; the second needs a second copy of the publishing key. |
| Approve only within GitHub's 30-day timeout | Rejected. It reaches the edge where katl's artifacts expire, and keeps a stale build waiting on its group for weeks. |
| Read the run at every answer, with a one-day window | Chosen. |

### What a failure causes

| Failure | What follows |
| --- | --- |
| A release run fails in a build or qualification job | The Journey judge classifies it ([Judging a failed run](#judging-a-failed-run)). `flake` or `environment` dispatches the release workflow again once per candidate, with the judge's reason as its retry reason. `real`, or a failed retry, is filed as a release blocker admitted by rule |
| A release run refuses: it fails in the configured decide job | The Journey judge classifies the refusal, with `spent` among its answers. `flake` or `environment` dispatches again once per candidate, without a retry reason, since there is no build to retry. `spent` re-versions the release the first time and abandons it the second ([A burnt version](#a-burnt-version)). `real`, or a refusal that repeats, is filed as a release blocker that quotes it, admitted by rule |
| A cut or credential check run fails, or a cut run succeeds and the branch head is not the cut revision | The Journey judge classifies it. `flake` or `environment` dispatches it again once per release. `real`, or a second failure, is filed as a release blocker that quotes it, admitted by rule |
| A user-facing change in the release has no passing journey | The candidate waits; the WorkItem controller runs the missing journeys, and a failing one is a fix round on its WorkItem ([journeys.md](journeys.md)) |
| A qualification journey reproduces a surprise on the candidate | The admission Decision |
| The Release-notes check returns corrections | One release blocker, admitted by rule, whose body lists them |
| A published final fails its verification ([After the final](#after-the-final)) | An issue at the top priority that quotes what failed. The release is shipped, so what follows is a fix, which the fix-release Decision may ship on its own |

None of these opens an Approval, and a failed step publishes nothing.

### Judging a failed run

**Decided: the Journey judge classifies a failed release, cut or credential check run, a release workflow's refusal included, and the classification is not a Decision of its own.**

The question is the one katl's tooling leaves to whoever dispatches the retry: is the source at fault? katl's release state machine retries a failed build only when given a reason, rebuilds the same candidate on a retry and tags the next one otherwise, and "never decides whether a failure was external" ([its state machine](https://github.com/katl-dev/katl/blob/main/docs/internal/release-state-machine.md), read 8 December 2026). That is the Journey judge's question and answer set, `real`, `flake` or `environment`, and the one the WorkItem controller already asks it of a required check that failed on a pull request's head ([control-plane.md](control-plane.md#phase)). A CI log instead of a recorded journey changes the evidence in the brief, not the question or what each answer causes.

- **Its brief** for a run holds the failed jobs and steps as the target's CI reports them, each failed job's log cut by the Log reader, the evidence the target's workflow keeps for the run (for katl, the small VM evidence of a failed qualification lane, with its kernel flavour), the release branch head and its diff from the previous candidate, and whether the same job passed on the same commit elsewhere, as katl's merge-queue VM regression run records. It gets no replay, which only a journey has, and the step's own evidence stands in for it.
- **It judges no change into the release.** `flake` or `environment` buys one retry per candidate, and a retry must qualify its own bytes, so a wrong `flake` costs one run of CI and then files the blocker anyway. A wrong `real` costs one admission against the post-cut cap and a fix attempt whose triage finds nothing to fix. Neither ships a defect, so the role needs no family independence ([roles.md](roles.md#independence)) and no web tools, as a judging role.
- **A refusal may be `spent`.** A run that fails in the configured decide job took no step: the release workflow found none it could take and said why. For a refusal, and only for one, the judge may also answer `spent`: the version can no longer be released, as katl's state machine says with "abandon V and cut the next version" when a tag it did not make, or a deleted release, stands in the way. Those refusals offer a repository administrator's repair as the other way out, and choosing between them is the judgment. A wrong `spent` costs a version number, which costs nothing; a wrong `real` files a blocker whose worker finds the refusal and nothing to fix, and the cap ends the release. `spent` is never valid for a failed build, so a defect in the product cannot spend a version.
- **Its default is `real`.** When the judge stops or its result stays invalid after the repair turn, the failure is filed as a release blocker. A retry always carries a stated reason, as katl's rule against masking flakes with retries asks, and a reason no model gave is not one.

| Considered | Outcome |
| --- | --- |
| Code reads the refusal's text and abandons on a fixed phrase | Rejected. The phrase is the target's wording, which seter would then own, and katl's terminal refusals offer a repair as well as abandoning. |
| A Decision of its own, with a default and a deadline | Rejected. A Decision chooses what happens next where judgment weighs options; this is a verdict on evidence with the Journey judge's answer set and consequences, and a second role would duplicate its template, brief rules and measures. |
| Code classifies by known patterns, such as a lost runner | Rejected. It would retry what it recognises and file everything else, which is the judge's default without its reading, and its patterns would be one more thing to keep per target. |
| Always retry once, then file | Rejected: a retry without a reason is what katl's flake rule forbids, and a real defect costs a run of the VM suite before it is filed. |
| The Journey judge, with the run's evidence in its brief | Chosen. |

### The Release-notes check

The role runs on each published candidate's notes, which are the release's body or the asset the configuration names, before the final that would ship them. The target renders the final's notes from the same sources as its candidate's, as katl does from its `Release-Note` trailers and `docs/releases/next.md`, so the candidate's notes are the final's, and reading them published needs no command of the target's. Its brief holds the notes, the changes the release holds with their journeys, and the evidence the release has recorded, so it judges what the notes may claim from what the evidence shows: a claim no recorded check or journey supports is a correction. It returns a list of at most ten **corrections**, each a Prose statement of what is wrong and what it should say, with a Location when the source of the wrong text is a file in the release branch's tree. Code files them as one release blocker, as above, whose fix changes the notes' source on the default branch and is backported. This is the type [delivery.md](delivery.md#what-a-result-may-cause) left to this design.

### Abandoning a version

A cut version is abandoned when admissions after the cut reach their cap, when the Journey judge answers `spent` a second time for one release ([A burnt version](#a-burnt-version)), or when the maintainer closes its release issue as not planned. The Release controller moves every open issue in the version milestone, other than the release issue, to `next-release`, which always exists after a cut, posts a closing comment that says why, closes the release issue as not planned if the maintainer has not, and then closes the version milestone ([The milestones](#the-milestones)). A published candidate stays published; katl's tooling allows abandoning a version after one.

**Before the cut there is no version to abandon.** When the maintainer closes the release issue of the release in work as not planned, its plan is abandoned and its milestone is not: `next-release` is never closed. The Release controller takes out of `next-release` every issue the App placed there whose work has not started, leaves the maintainer's, and opens a new release issue in the same milestone, whose release key counts the closed one ([The release issue](#the-release-issue)), and plans it afresh. This is not an abandoned release for the count below.

#### A burnt version

A version whose tag can no longer be used is spent while its work is not: katl's release workflow refuses such a release with "abandon V and cut the next version", as when a published release was deleted after its tag was made, and the Journey judge answers `spent` ([Judging a failed run](#judging-a-failed-run)). The first `spent` of a release therefore re-versions it in place of abandoning it. The Release controller takes a new version by the configured scheme ([Versions](#versions)), which counts the spent version's tag, branch and milestone and so never takes it again, records it, renames the version milestone from `v<old>` to `v<new>`, sets the release issue's title and marker to the new version and posts a comment that names the spent one, and then takes [The cut step](#the-cut-step) for the new version at the release's recorded cut revision, its credential checks included. Its issues, its admissions after the cut and its release issue stay as they are, and the release's candidates start again on the new branch, to which the Release controller carries every admitted finding's fix again as a backport. This replaces the renumbering of the milestone, the tracker and the notes file that the agent team did by hand; the notes are the target's workflow's, generated for the version it is given. A second `spent` for the same release abandons it, since a release that burns two versions is not converging.

When two releases in a row are abandoned, the next one is held: its issue becomes Action needed, with a statement that names both and why each was abandoned, and it is not cut until the maintainer removes the label. Its issues are still worked.

### Advisories

Once a final is published and verified ([After the final](#after-the-final)), the Release controller lists the repository's draft security advisories and sends one notification that names the version, links the published release and links each draft. The maintainer updates each draft the release resolves with its patched version and publishes it from GitHub, or closes it. No public comment names a draft, since it is private until published. The Approval is open while the draft is a draft, and GitHub's advisory state is its record.

The App neither writes nor publishes an advisory. Which drafts a release resolves is known only to whoever handled the private report, which is the maintainer, since the orchestrator never works under embargo; nothing on GitHub ties a draft to a version that code could read. Publishing it is the maintainer's in any case, and the notification comes only after the final is verified, so an advisory can no longer name a version before it exists, as one did under the agent team a minute before its patched version was published.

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
- [change spread](delivery.md#how-far-a-change-spreads) summaries completed during the window, with their own first and last commits, file counts by class, cost comparisons and coverage, thresholds crossed, decisions, review spend, missed reviews, standing issues and comparisons after corrections;
- the drafts of the last three washups, each with the issue that stands for it and that issue's state.

Code includes the spread rows in the report table, including the latest available summary with its date if no new one finished. Show comparisons completed during the washup window even if the original signal predates it. Each row links to the changes and issues it measures. A spread window spans milestones and its counts can overlap those of its neighbours. Keep them separate from the washup's totals. The Washup may use the rows to explain another recurring cause. It never rejudges spread or drafts its correction. That belongs to Review, whose trigger works without a release or washup.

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
| `drafts` | List of at most `washup.drafts` (five to start), each a Choice of kind from the target's intake kinds other than an epic, a Line for the title, Prose for the body, the nullable [operator workflow](roles.md#the-operator-workflow), a Choice of priority from the configured priorities without the top one, Issue references to at least two distinct issues or pull requests as evidence, and for a task a Choice of `plan` or `direct` with a Line of reason for `direct` | The causes that recur and what to do about each |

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
| Spend on one item | Every role's recorded share since the last maintainer release or reset, against `work.rescope_at` fixed by initial risk and `work.spend_cap` by current risk | At the ceiling check the [allowances for first review, a verified narrowed replan and finishing an approved delivery](issues.md#rescoping-at-the-ceiling). Resolve any remaining stop once. At the cap hold only that item, even if both are reached together. |
| Issues one result drafts | The result's list caps, five follow-ups and three planner drafts ([delivery.md](delivery.md#what-a-result-may-cause)); a review's follow-ups share its list of thirty findings | The result is invalid and gets the repair turn |
| A review's follow-ups | Filed once per merged pull request, after the checker removes duplicates and groups what one change would fix, then matched by intake ([delivery.md](delivery.md#review-convergence)) | A duplicate files nothing; a group files one issue |
| Duplicates | Intake's scorer and its duplicate decision ([issues.md](issues.md#filing-an-issue)) | The draft becomes a comment on the issue it duplicates |
| Chains of raised work | Triage filings are two deep at most ([issues.md](issues.md#chains-of-filed-work)); a filed spike raises no spike ([issues.md](issues.md#bounds)) | An issue that ends the chain becomes Action needed when it stops |
| Found work filed during one release, from its planning to its final or abandonment | `release.found_filed`, thirty to start | The draft is not filed. The release issue's status comment lists it by title and by a link to where it came from, and the next Release planner reads that list and may draft from it within its own three |
| Issues one washup drafts | `washup.drafts`, five to start, each with at least two distinct items of evidence | The result is invalid and gets the repair turn |
| Washups | One per release that ends, and one per `washup.interval` without an ending, seven days to start | |
| Found work that joins the release in work before its cut | `release.found_admitted`, ten to start | It waits for the next plan |
| Admissions after a cut, not counting the maintainer's | `release.post_cut_admitted`, three to start | The version is abandoned |
| Releases abandoned in a row | Two | The escalation above |
| Re-plans of one release | `release.replans`, three to start | The maintainer's further comments reach the next plan |
| A release's scope and length | `release.size` and `release.cadence` | The plan is cut to capacity; the due date cuts what has merged |
| A request waiting in the release environment | `release.approval_window`, a day to start | The App rejects it and the controller's next dispatch builds the final again ([Answering the release environment](#answering-the-release-environment)) |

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
| `release.approval_window` | A day | The App answers a request on its next pass, so only a held release leaves one waiting, and katl keeps its release artifacts thirty days. A day lets a maintainer who looks once a day lift a hold before the final is rebuilt, and keeps a waiting run from holding the branch's release group for long | Finals rejected at the window and rebuilt. Rebuilds after short holds lengthen it, and the target's artifact retention bounds it |

The measures are listed in [Measures](#measures). The maintainer changes a value in configuration, which is read when it changes. katl's pace is the pace of a team with the maintainer approving every candidate and final, so the first ten releases under the orchestrator are the evidence that replaces it.

## Steering

The maintainer steers through GitHub, and each input is something a controller reads on its next pass, woken by the webhook and found again by the resync. None needs an Approval, and none is a command parsed from text.

| Input | Effect |
| --- | --- |
| Put an issue in a release's milestone | Before the cut, putting it in `next-release` puts it in the release in work. Every plan keeps it, and when the cut moves it on, the next release's plan keeps it too. After the cut, putting it in the version milestone admits it to the cut release without a Decision or the cap, and the final moves it on if it is still open |
| Take an issue out of a milestone, or move it to another | It leaves the release, and no plan of that release puts it back |
| An issue's priority, in its field ([issues.md](issues.md#priority)) | Orders planning, admission and the work order ([control-plane.md](control-plane.md#the-work-order)). The top priority goes first, and an open issue at the top priority holds its release's cut. The App never changes a priority the maintainer set |
| `kindling/skip` | The issue is never planned or worked |
| A blocked-by link | The issue waits for its blocker ([issues.md](issues.md#states)) |
| A hold, `kindling/action-needed` added by hand, on an issue or pull request | Nothing is done with it until the label is removed ([issues.md](issues.md#action-needed)) |
| A hold on a release issue | The release takes no step: no plan, cut or publication. Work on its issues continues |
| A hold on the control issue | No new work is admitted and no release is opened or cut. Work in flight finishes, a cut release's publishing steps included |
| Close a release issue as not planned | After the cut, the version is abandoned. Before it, the plan is discarded and the release in work is planned again ([Abandoning a version](#abandoning-a-version)) |
| A milestone's due date | Moves its release's cut |
| A comment on an issue | Goes into the next brief of every attempt on that issue |
| A comment on a release issue | Re-plans the release before its cut, and is read by the next release's planner |
| Configuration: the milestone seter works, work in flight, lanes, caps, cadence, soak, admission categories, the priorities in order ([issues.md](issues.md#priority)) | Read when it changes. The milestone names what is worked ([Working a named milestone](#working-a-named-milestone)) |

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

The Release resource's phase is kept in the store, like a WorkItem's ([control-plane.md](control-plane.md#phase)), and computed from the milestone, the release issue's state and labels, the release branch, GitHub's releases and tags, and the plan, run records and evidence the store recorded. The first rule that holds gives the phase:

1. The store's checkpoint names no release issue: opening. The release takes its issue's step and no other, and the cut that opened it moves the cut release's open issues to it once its issue is named.
2. The release issue is closed as not planned, or the version is being abandoned: abandoned, to finish the moves and closings. Before the cut, these are taking out the discarded plan's issues and opening the next release issue in the same milestone.
3. The final is published: done, to verify it, notify about advisories, open the change after the final, and move what is still open in the version milestone to `next-release` and close the milestone and the issue, in that order ([After the final](#after-the-final)).
4. The release issue carries `kindling/action-needed`: held.
5. The release issue has no plan: planning.
6. The release has no version, in the store or as its milestone's title: working, cut when the cut rule holds.
7. The milestone's title is not `v<version>` for the version the store records, the release issue's title or marker lacks it, or the store records no verified cut for that version: cutting, to finish the rename and the release issue's title, then from the cut workflow's dispatch until the release branch's head is verified to be the cut revision and the credential checks have run ([The cut step](#the-cut-step)). A restored store takes the version from the milestone's title, and finds the cut verified when the release branch for that version exists.
8. An admitted finding's backport has not merged: waiting for it.
9. No candidate is published at the branch head: candidate, dispatched when its evidence holds ([Candidates and the final dispatched](#candidates-and-the-final-dispatched)).
10. The candidate at the head has not stood its soak: soaking.
11. Otherwise: final, dispatched when no run of the controller's is active on the branch, and answered in the release environment.

| Write | How a repeat is detected |
| --- | --- |
| The release issue | The store's checkpoint names it; its marker holds the release key, and after a crash or a lost response it is looked up among open and closed issues before one is opened. A create whose lookups find nothing through the observation window is held, as [An unconfirmed release issue](#an-unconfirmed-release-issue) says. Its title and the version in its marker are set when they differ from the version |
| `next-release` | Found by its title. With release configuration, a pass that finds no open milestone with the configured title creates one, whatever the phase, so a crash between the cut's rename and its create leaves a state the next pass completes, and GitHub refuses a second milestone with that title, so a repeated create cannot make two |
| The rename at the cut, and again for a burnt version | The milestone is named by its number, which the store records and the release issue's milestone gives after a restore, and renamed only while its title differs from `v<version>` for the recorded version |
| A fix release's version milestone | Found by its title |
| Closing a version milestone | Its state is read first, and it is closed only once no open issue other than the release issue is in it, so a crash between the moves and the close repeats only the moves still to do |
| Milestones on issues, moves at the cut, at the final and on abandoning | Already-set semantics |
| The plan, as the release issue's body | Rewritten only when the rendering differs |
| The evidence | Recorded in the store before the step; the comment's marker holds the version, the step and the head |
| A dispatch of a cut, release or credential check workflow | The intent is recorded in the store before it; a lost response is settled by looking up the App's runs of that workflow on that ref since the intent, and only a window that finds none dispatches again, which the target's workflows take as a repeat ([Following a run](#following-a-run)) |
| A backport | Its pull request is found by its branch, a function of the finding and the release |
| The issue and pull request of the change after the final | A keyed create keyed by the version; the pull request is found by its branch, a function of the version, and the runner's commit is made again only when the branch does not exist |
| A release blocker filed from a failure | Its origin marker names the release, the step and the head |
| Closing the release issue | Its state is read first |
| The control issue | The store's checkpoint names it; its marker holds its fixed key, and after a crash or a lost response it is looked up among the App's open and closed issues before one is opened. A create whose lookups find nothing through the observation window is made again, as [The control issue](#the-control-issue) says |
| The washup's report | A keyed create; the marker holds the release, or an interval washup's window start, and `washup` |
| The washup's drafts | Intake's keys: the source and the draft key ([issues.md](issues.md#filing-an-issue)) |

An attempt for a release, the Release planner's, the Release-notes check's, the fix-release Decision's, the Journey judge's on a release run and the Washup's, is charged to the release issue. An interval washup and an architecture review over merged changes are charged to the control issue.

### An unconfirmed release issue

**Requirement.** One release has one release issue, which the App cannot delete once it exists, and a release whose issue cannot be confirmed does not stall without a statement the maintainer can act on from GitHub. A create whose outcome is unknown follows [Repeated GitHub writes](control-plane.md#repeated-github-writes): lookups at a capped interval through an observation window of five that find nothing, after which a request that never reached GitHub and an issue GitHub does not yet list still look the same. An issue filed for a source holds its source. The release issue has no source, so this section names where its hold appears.

**Where the hold appears.** On the control issue ([The control issue](#the-control-issue)). When the window closes with nothing found, the Release controller makes the control issue Action needed ([issues.md](issues.md#action-needed)) with the fixed statement below, and records on the release issue's intent the `escalated` entry that raised it. The App keeps the control issue open so that new work can be paused, so it exists for every release, and a hold on it is one the maintainer already reads and removes. Until the store names the control issue, the release's step waits for it. While the hold stands, the release is opening and takes no other step, and, as for any hold on the control issue, no new work is admitted while work in flight finishes. The release cut before it gathers evidence and publishes on its own issue.

**The statement** is a fixed template that the control loop fills from the intent and the lookups:

```markdown
## Action needed: the release issue for <milestone> could not be confirmed

**What blocks this issue.** Release v<version> has its milestone. Opening its release issue at <intent time> ended without an answer from GitHub, and <count> lookups of <app>'s issues, open and closed, updated since <lookup start>, found none carrying its marker; the last read at <last lookup time>. Until this is settled the release takes no step and no new work is admitted.

**Why the orchestrator cannot resolve it.** Limits: the request may have reached GitHub and not be listed yet, and opening the issue again could leave two release issues for one release, which the App cannot delete.

**What to do.** Nothing needs to be found first. If a release issue titled "<title>" by <app> is in milestone <milestone>, the next lookup finds and uses it; otherwise the orchestrator opens it.

**Then** remove the `kindling/action-needed` label. The orchestrator looks up once more and opens the release issue only if it finds none. If a second release issue for <milestone> appears afterwards, the release issue's status comment names it; close it as a duplicate if it is still open.
```

**What removing it permits.** When the history of the control issue ends with `released` after the entry the intent records, the next pass of the release issue's step looks up once more, in the same scope. A found issue becomes the checkpoint. Otherwise the step records on the intent that the permission is used, then opens the release issue once. The permission is spent by that one create, and new work resumes as from any hold on the control issue.

**How a repeat is then detected.** The create carries the same marker as the first, keyed by the release key and the write.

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
| Action needed on the release issue | Rejected. A target that configures no release has no release issue, and the release issue's own unconfirmed create is held on the control issue, so each would wait for the other. |
| A notification alone, answered through the API | Rejected. An escalation is answered on GitHub ([Answering off the network](#answering-off-the-network)), and here the maintainer has nothing to answer. |
| The maintainer opens the control issue by hand | Rejected. A marker is read only in an issue the App authored, and the App's own create would still need a disposition. |
| Create again after the window and close a stray as a duplicate whenever it is found | Chosen. A closed stray leaves one open control issue, neither new work nor a release waits on the maintainer, and a new installation needs nothing that precedes it. |

## The target repository's contract

The target configures no release command. Its release configuration, the `[release]` table of [target-repository.md](target-repository.md#release), is data the Release controller reads: the version scheme ([Versions](#versions)); the release branch's name; the cut workflow with the ref it is dispatched on and the inputs that carry the version and the revision; the release workflow with the input that carries a retry reason and the name of its decide job; the credential check workflows; the release environment the App answers ([Answering the release environment](#answering-the-release-environment)); the asset that holds a release's notes and the asset that lists its checksums, each optional; the files the change after a final writes and moves ([After the final](#after-the-final)); the admission categories, each a Choice value with the text the admission Decision is given; and the `release.*` limits and the `washup.*` limits, which also apply to a target without releases. Each workflow it names must behave as [What the target provides](#what-the-target-provides) says, which is the whole of the contract: the workflows decide, build, qualify, sign and publish, and everything around them is the Release controller's. The priorities a release issue or a change after a final may take are the target's `[priority]` options ([issues.md](issues.md#priority)), not part of this configuration. Release configuration also requires `scope.milestone`, whose title is the cycle's `next-release` ([The milestones](#the-milestones)).

The App's permissions for the loop are Actions read and write, to dispatch the workflows and read their runs and jobs; Contents read, for branches, tags, releases and their assets; Deployments, for the release environment ([The App's permissions for the rule](#evidence)); and Repository security advisories read, to list the drafts a notification links. It holds no permission to publish a release or write a tag: those stay with the credentials of the target's workflows.

## Measures

While a named milestone is worked without releases: its open issues over time, the time it spends dry, and the found work filed outside it. Releases finished and abandoned, and abandoned at the post-cut cap; days from plan to final; candidates per release; releases cut by their due date and the issues moved on at those cuts; issues moved on to `next-release` at a final; re-plans per release; admissions after the cut by source and by the Decision's answer; defects found in a final after it shipped by the stage that could have caught them, and how long after it shipped; holds placed during a soak; found work filed, joined and not filed per release; the share of each plan that was found work; the share of planned issues closed by the cut; failed runs by the judge's answer, and retries after `flake` or `environment` that failed again; refusals of the release workflow by the judge's answer, and versions spent and re-versioned; cut and credential check runs that failed, by the judge's answer; dispatches whose response was lost and the run found for them; fix releases opened, and the fix-release Decision's answers; published finals that failed verification; the time from a final to the merge of the change after it; release environment requests by workflow and answer, how long each waited, and those found only by the resync; washups by kind, those that returned no findings, their drafts filed, and those drafts' outcomes: merged, closed as duplicates, or closed as not planned; Decision questions promoted to rules; and outside issues waiting and their age. [Starting values](#starting-values) names the measure that retunes each value.
