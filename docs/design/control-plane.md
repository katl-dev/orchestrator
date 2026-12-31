# Control plane

Status: draft · Part of [seter](../north-star.md)

The control plane is the part that runs in Kubernetes: the resources, the store, the controllers that reconcile them, and the order in which ready work is taken.

## Resources and data model

The orchestrator works with eight resource kinds. None of them is a Kubernetes object: the cluster only hosts the orchestrator and its volume, and the operator owns backup and restore ([deployment.md](deployment.md#store-initialisation)).

| Resource | Holds | Owned by | Created by |
| --- | --- | --- | --- |
| WorkItem | One issue: phase, brief, plan, PR and stack position, the issue's history, spend so far, cap | WorkItem controller | Scope controller, when an issue is admitted and ready |
| Attempt | One agent run: role, profile, runner, worktree, session ID, lease and generation, pushes, usage and spend, result | Runner, via its lease | Any controller that needs a worker |
| Review | PR head, risk class, reviewer and checker attempts, findings with their verified facts and dispositions, verdict. A repository record holds the [spread cursor and decisions](delivery.md#one-judgment-per-crossing) | Review controller | WorkItem controller, when a PR opens or its head changes, and resync for the repository record |
| Release | Version, milestone, release issue, branch, cut revision, phase, candidates, evidence, admitted findings | Release controller | Release controller, when the release in work is cut or none is open ([releases.md](releases.md#planning)) |
| Decision | A bounded question, its context links, its default and deadline, the answer, who answered | Whoever asked | Any controller whose rules do not cover an event |
| Approval | Action (publishing an advisory, merging a head that changes a protected section), requester, state | Maintainer | A controller before an action in the escalation set ([releases.md](releases.md#the-escalation-set)) |
| Runner | Machine name, labels, slots, health, held sessions, last heartbeat | Runner controller | The runner registering |
| Budget | Allowance used per account and per separately limited model, spend rate, throttle level, per-PR caps | Budget controller | Orchestrator start |

Every phase change is an event row with a timestamp and the cause. That log replaces the checkpoint files. Dollars per PR is the sum of the spend of the attempts charged to a WorkItem, which the store keeps ([State in the store](#state-in-the-store)); which attempts count toward a merged PR is proposed in [budget.md](budget.md#classes-and-charges).

**Where state lives.** The control plane keeps its own state in its own store and builds none of it from what it wrote to GitHub. It reads GitHub's native constructs as inputs, and what it writes there for people to read is never read back. The table states the proposal in [State in the store](#state-in-the-store).

| Class | State | Kept in | After a restore from backup |
| --- | --- | --- | --- |
| Inputs on GitHub | Issues with their state, title, body and type; labels, field values, milestones and assignees; blocked-by and sub-issue links; pull requests with their heads, state and merges; check results and the queue's state; the target configuration ([target-repository.md](target-repository.md#the-file)) in the repo | GitHub and the repo | Read again by the resync |
| The control plane's own | WorkItems and their phase; each issue's history; attempts with their leases, generations, pushes, usage and spend; plans, reviews' verdicts, Decisions, Approvals and their answers; drafts in force; release evidence; the maintainer's writes through the API; step intents and checkpoints; the event log, plan usage readings and calibration | The store | Restored from the backup. What changed after the backup was taken is lost |
| Runners' | What is running now, sessions, worktrees, results not yet acknowledged, round reports of open work items | Each runner's `runner.db` and `reports/` | Reported in the next sync |
| Written for people | The status comment with its attempts table, plans, reviews and the review check, statements, Decisions and their answers, evidence, drafts and closing comments | GitHub comments, reviews and check runs | Nothing to restore: no controller reads them back |

**Storage.** One SQLite file in WAL mode on a ReadWriteOnce volume. One replica with the `Recreate` strategy is the single writer, so no leader election is needed. Postgres is only worth it for several writing replicas or heavy usage analytics, and the cache and history tables would move easily.

A lost store is the operator's to restore from backup. The control plane comes back with what the backup held, resyncs GitHub and takes the runners' syncs. What it recorded after the backup is lost: limits and spend may read low, and an effect made since may be made again. No mechanism rebuilds that state or guards against its loss ([What a restore loses](#what-a-restore-loses)).

## Controllers

Seven controllers each reconcile one resource kind: read the desired and actual state, take at most one step, record it, requeue. Every step is safe to repeat, so a crash or a duplicate event costs a no-op, not a mess.

**Framework.** The orchestrator is written in Go. controller-runtime needs an API server and CRDs, so it is not used. The controllers use `k8s.io/client-go/util/workqueue` on its own: typed queues that deduplicate keys and requeue with rate limits. Around it sits a small reconcile framework: writes to the database, GitHub webhooks and runner events push keys; a periodic resync pushes every key; workers reconcile one key at a time. A webhook receiver turns GitHub events into requeues, and resyncs read through a cache so they stay inside GitHub's rate limits.

The `controlplane` package implements the local store and worker loop. Each resource table holds a keyed snapshot with a revision, a phase and resource-specific JSON. A write checks the revision and commits the snapshot, any step checkpoint and any phase event in one transaction. A phase event records the old phase, the new phase, the cause and the time. A checkpoint is scoped to a resource and a step ID that the controller derives from the inputs to the step. A controller checks the checkpoint before acting and uses the destination's repeat detection for an external write whose result may have been lost before the checkpoint committed. For GitHub that detection is proposed in [Repeated GitHub writes](#repeated-github-writes), which uses the step ID as the key a created object carries.

After a commit, the store enqueues the changed key for controllers of that kind. Webhook and runner event handlers use the same enqueue entry point once they identify the affected key. The worker scans the store on startup and periodically thereafter, which also covers a restart between commit and enqueue. Pending notifications for the same key coalesce. A notification that arrives during reconciliation keeps the key eligible for another pass. Each pass reads the current state.

| Controller | Watches | Steps it takes | Calls a model when |
| --- | --- | --- | --- |
| Scope | Milestones, issue labels, priorities and dependencies, the target configuration | Checks for cycles at resync and admits issues as WorkItems once their blockers have closed, in [the work order](#the-work-order) and within the cap on work in flight; with no release configured, admits only the configured milestone's issues, their blockers and the top priority, and notifies once when none is workable ([releases.md](releases.md#working-a-named-milestone)); gives found work its release; applies the admission rule after a cut ([releases.md](releases.md#admission)); opens and keeps the control issue ([releases.md](releases.md#the-control-issue)) | A defect found in a cut release that its source does not classify (admission Decision, whose default is to admit) |
| WorkItem | Selected issues, WorkItems, PRs, gate results, removals from the queue | Keeps the issue's status comment and raises holds, requests a plan, starts an implementer, resumes it for fix rounds, hands a merge-ready head to the Merge controller, settles a removal from the queue ([The Merge controller](#the-merge-controller)), closes [epics](issues.md#sub-issues) and handles closure after merge ([Phase](#phase)) | Planning, implementing, debugging, investigating a spike, [grouping a full epic](issues.md#splitting-a-full-epic), a third fix round (Decision), judging a removal for failed checks (Journey judge) |
| Review | PR heads, risk labels, plans, review results, default branch history | Classifies each head's risk from its paths, the risk label and the plan in force ([Risk class](#risk-class)), starts the reviewer and its checker, decides each finding's disposition ([delivery.md](delivery.md#the-disposition)), posts each review and the head's review check ([Reviews and plans](#reviews-and-plans)), routes blockers to the PR owner, files follow-ups and reconciles [change spread](delivery.md#how-far-a-change-spreads) independently of merge readiness | Architecture review of head and window candidates, risky code review, brief review, re-check of a new head |
| Merge | Merge-ready PRs, the target branch's merge queue and its removals | Enqueues a merge-ready head in GitHub's native merge queue, or squash-merges it where the branch has none; records whether it merged or was removed, with the reason and the failing jobs, for the WorkItem controller ([The Merge controller](#the-merge-controller)) | Never; the WorkItem controller decides what a removal needs |
| Release | Release resources, the runs of the target's release workflows, release issues | Opens and plans the next release, takes its version at the cut and cuts by the cut rule through the target's cut workflow and checks the publishing credential, renames `next-release` to the version at the cut and creates the next, records evidence and dispatches each candidate and final through the target's release workflow, answers the release environment, backports admitted fixes, verifies a published final and opens the change after it, re-versions a burnt version, abandons a version, closes the version milestone, notifies the maintainer of draft advisories, writes the washup after a release ends ([releases.md](releases.md#the-release-loop)) | Planning a release (Release planner), release notes check, a failed release run (Journey judge), whether to open a fix release (fix-release Decision), the washup after a release ends (Washup) |
| Runner | Runner heartbeats, leases | Marks runners healthy or lost, expires leases, reschedules attempts | Never |
| Budget | Attempt usage, plan usage readings | Sets the throttle level, stops ordinary grants at the [issue ceiling](budget.md#the-issue-ceiling) and makes an item at its cap Action needed in the spend category | Never |

**Before admission.** A cycle can keep every issue in it from ever becoming a WorkItem. On each resync Scope walks the [open dependency graph](issues.md#states) before it filters for readiness. It keeps unselected issues in the walk because a cycle can pass through them. For each strongly connected component that contains a cycle and at least one selected issue, Scope picks the lowest-numbered selected member. The WorkItem controller raises [Action needed](issues.md#action-needed) on that issue using the cycle template for the component's links.

Scope queues selected issues by number even while they wait for admission. It also queues the [epics that join the list](issues.md#sub-issues) for closure without admitting them for delivery. The WorkItem controller can then show what each waits for and raise a cycle hold using the same issue history and write checkpoints it uses after admission. These steps start no attempt and leave admission and the cap on work in flight to Scope.

The dependency view is pending at startup and before the cache publishes each successful resync. Only a complete Scope walk of that resync or a newer one clears the pending view. Attempt admission checks the dependency wait at the grant commit.

Three rules apply to every controller:

1. Waiting is free. A controller that waits for CI, the queue, a runner or the maintainer requeues itself; no model sits idle.
2. Wake a model only for a decision or a job. Progress is written to the event log; nothing is relayed.
3. When no rule matches, ask a Decision with a default action and a deadline. If the deadline passes, or the answer is unusable, take the default. A Decision never waits for the maintainer and never becomes an Approval at its deadline; it may answer `maintainer` only for a question in the escalation set of [releases.md](releases.md#the-escalation-set), and that answer makes its item Action needed.

### The Merge controller

Status: proposal

The first Merge controller drives GitHub's native merge queue, which is how katl merges: the `main` ruleset requires the `CI` check, squash merges and all-green groups, and the queue tests each entry on the default branch with the entries ahead of it. GitHub already orders the entries, builds the groups, runs the required checks on them and removes an entry that fails. The controller adds what GitHub cannot know: which head is ready, and what a removal means for the work. It does three things, and nothing else of `katl-queue`'s.

**It enqueues a merge-ready head.** For a WorkItem whose phase is ready to merge ([Phase](#phase)), a pass reads the pull request, the target branch's rules and the repository's squash settings, and enqueues only when all of these hold:

- the pull request is open, not a draft, and based on the target branch;
- the review in force covers its head, all nits are settled and that head's required checks passed;
- the branch's merge queue rule merges by squash, and the repository's `squash_merge_commit_title` and `squash_merge_commit_message` are `PR_TITLE` and `PR_BODY` ([target-repository.md](target-repository.md#intake-and-queue-data));
- the pull request's title and body, read back, are the text the control plane validated and published ([delivery.md](delivery.md#what-a-result-may-cause)).

It then calls `enqueuePullRequest` with `expectedHeadOid` set to that head, so GitHub refuses the call if the head moved since the read. It never turns on auto-merge, so nothing enters the queue that the controller did not check at the moment it entered, and a required check that fails on the head never leaves a pull request waiting to enter: the WorkItem controller applies the failed-check rule in [Phase](#phase). A repeat is detected by reading `isInMergeQueue` and the merge state before the call, and after a lost response by reading them again rather than calling twice. A wrong squash setting is the operator's to correct, so it makes the item Action needed by a mechanical cause that names the setting. A title or body that differs from the validated text is not enqueued: the WorkItem controller publishes the validated text again, which is its own repeatable write, and the next pass enqueues. While a head is queued nothing edits its text, because the queue has already written the squash commit from it.

A branch without a merge queue is squash-merged directly with the validated message and `sha` set to the reviewed head, once the head is up to date with the branch.

Before either write apply [the ordering for a move or split](delivery.md#delivering-a-move-or-split) to the ready heads. Review supplies the affected directories from each head's diff. An older ready overlap can go first without changing admission, interrupting a job or disturbing the native queue.

**It observes the outcome.** While a head is queued the controller only requeues: the `pull_request` and `merge_group` webhooks push its key, and the resync covers a lost one. When the pull request has merged, the Merge controller records the merge and leaves the issue to the WorkItem controller. When it is neither queued nor merged and its latest `RemovedFromMergeQueueEvent` is not the one the store recorded when it enqueued, the controller records a removal in the store: the head, the event's `reason` and actor, the merge group commit the event names as `beforeCommit` with its base, and that commit's failed, timed-out or cancelled check runs with their names and links. It compares events by identity, not by time.

**It hands a removal back.** The WorkItem controller settles a recorded removal on its next pass, by its reason:

| Removal | What the WorkItem controller does |
| --- | --- |
| `merge_conflict` | Rebases the pull request ([delivery.md](delivery.md#rebases)). If the latest journey on the head to end in a result has a blocking `real` judgement and no rebase attempt has started, the author gets the rebase instruction together with the journey fix. The new head is checked and re-checked like any other, and becomes ready again |
| `failed_checks` or `checks_timed_out` | Asks the Journey judge whether the merge group's failure is the change's. Its brief holds the failing jobs, each job's log cut by the Log reader, the change's diff, the commits between the group's base and the group's commit, which are the changes queued ahead of it, and whether the same jobs failed in other groups or on the base. `real` sends the item to fix with that evidence. When the group tested the current base and a behind head needs the implementer, the item follows the [rebase path](delivery.md#rebases) first. `flake` or `environment` files an issue for the cause through intake and enqueues the unchanged head again, once per head. A second such removal of the same head links the cause's issue as blocking the item, which waits for it and is enqueued again when it closes. The judge's default is `real`, as for a failed release run ([releases.md](releases.md#judging-a-failed-run)) |
| `manual` | A removal by the orchestrator's App account is settled without a hold, using its account ID to identify it. Otherwise the item becomes Action needed by a mechanical cause that names who removed it or says the actor is unknown. The removal gives no reason the loop can read. Removing the label makes the head ready again |
| Any other reason | Enqueues the unchanged head again, once per head. A second such removal makes the item Action needed by a mechanical cause that quotes the reason |

This is the judgment katl's team spent a lead on. In its transcripts of 23 to 29 November 2026, 9 of 13 merge-queue removals were not the pull request's fault, and the lead decided whether a removal was a defect in the change or a failure elsewhere; in the second case it filed an issue for the cause and enqueued the unchanged head again. Sending every removal to fix would spend a debugger on a change with nothing to fix, and enqueueing again without a stated reason masks a flake, which katl's rules forbid. Intake's strong match makes repeated removals by one flake find the one issue already filed rather than file another. Bounding the retry to one per head keeps a broken base or a persistent flake from cycling the queue: the item then waits on the cause, which is work the loop can pick up.

**What it leaves out.** `katl-queue` holds about 12,000 lines with tests for the queue, written for an agent team that enabled auto-merge, stacked dependent pull requests and needed labels to see state. The first controller takes none of it, and each piece is added, copied from `katl-queue`'s source as [issues.md](issues.md#moving-katl-queue) allows, when a measured need shows:

- *Merge simulation* (`check`, and the pending-conflict check of `enqueue`). The queue tests every group on the current base and removes an entry that conflicts, which the controller settles as `merge_conflict`. It is added when the share of removals for conflicts, or the queue time they cost, shows a check before enqueueing would pay.
- *Native stacks* (`stack submit`, the stacked `enqueue`, the restacking `watch`). The Scope controller admits an issue only once its blockers have merged, so every WorkItem's branch is cut from the target branch and a dependant is never enqueued before its parent merges. Stacks are added when the time dependants spend waiting for their blockers to merge is measured to cost more than stacking would.
- *Pull-request state labels* (`labels`, and those `autopilot` sets) and `Hold:` lines. The store holds each item's phase, the issue's status comment shows it, and a hold is Action needed. Nothing derives `blocked/maintainer` or any other state label, so the question of what derives it does not arise.
- *The plan, autopilot and the watchers* (`plan`, `autopilot`, `watch`, `watchd`, `wait`, `watches`). The order of work is the Scope controller's, rebasing is the WorkItem controller's, and following the queue is this controller's requeue.
- *The report of a queued entry whose squash commit lacks its current text*. Nothing the orchestrator writes edits a queued pull request's text.
- *Review records* (`review post`). The Review controller's reviews and the review check replace them ([Reviews and plans](#reviews-and-plans)).

The controller records what decides these: the time from ready to merged, removals by reason and by the judge's verdict, and enqueues per merged head.

| Considered | Outcome |
| --- | --- |
| Port `katl-queue`'s queue slices first and drive the queue through them | Rejected for the first controller. About 12,000 lines would be moved and reviewed for simulation, stacks, autopilot and labels that the first deliveries do not use, before anything merges. |
| Enable auto-merge and let GitHub enqueue when the checks pass | Rejected. A later push keeps auto-merge on, so a head no one checked could enter the queue; a failed check leaves the pull request waiting to enter with nothing to say so, as katl#847 sat for four hours; and the queue's squash text would be whatever the pull request held when the checks finished. |
| Every removal goes back to fix | Rejected. Most removals were not the change's fault. |
| Enqueue again after every failed-checks removal, without judging it | Rejected. It masks flakes and cycles a broken change through the queue. |
| Enqueue the checked head directly, judge each failed-checks removal and retry once per head | Chosen. |

## The work order

Status: proposal

**Requirement.** What is worked next follows from what the maintainer already sets on an issue, its priority and the release whose milestone holds it, and from no label kept for scheduling alone. From the cut of a release, that release's blockers go ahead of other work. A running step is never interrupted.

**No lanes.** The agent team split into Team A and Team B because of the team's shape, not the work: a lead and its tasks held capacity for hours and priority was applied unevenly, so release blockers got capacity only from a team reserved for them. Here an attempt is finite and a slot is held only while a step runs ([runner.md](runner.md#slots-and-leases)), so slots free many times an hour and each goes to the highest-ranked work that is ready for it. A release blocker reaches a slot within about one turn from the order alone, so no partition of the work is configured and no issue carries a label that places it in one.

**The order.** Ready work is the admitted WorkItems whose blockers have merged and that are neither held nor skipped, the issues ready to be admitted, and the Release controller's own attempts. It is ranked by the first of these keys that differs:

1. **The release path.** From a release's cut until its final publishes or it is abandoned, the release path is its admitted findings ([releases.md](releases.md#after-the-cut)) with their open blockers, its backports, and the Release controller's attempts for it and for the release its cut opened. The release path goes ahead of all other work.
2. **The top priority.** An issue whose effective priority is the top one. An issue's effective priority is the highest of its own priority and those of the open issues that wait on it, directly or through other issues, so a blocker of a top-priority issue is worked as top priority.
3. **Progress.** Within either priority group on or off the release path, ready work ranks in this order.
   - **In flight.** An issue with an open pull request, including one that needs a replan, or one whose first implementation has started and still holds a place. When a pull request closes unmerged, the issue leaves this group and ranks by its plan state. Finishing work in flight before starting new work frees places and reduces the time pull requests spend falling behind the default branch.
   - **Ready to implement.** An issue with a plan in force or whose first author needs no initial plan. Design issues, spikes and tasks marked `no-plan` without a risk label need no initial plan. This puts finished plans to use while they still match the code.
   - **Needs a planner run.** An issue that needs its first plan or whose plan was retired and needs replacing.
4. **Priority.** The effective priority, highest first. An issue with none comes after any with one.
5. **The release in work.** An issue in the milestone of the release in work comes before one outside it, and within the milestone the plan's order, which is the release issue's body ([releases.md](releases.md#planning)), decides. The plan already places a planned issue's open blockers before it.
6. **Waiting work.** More open selected issues waiting on it, directly or through other issues, before fewer.
7. **The issue number.** The lower first.

A target that configures no release has no release path and no release in work, so its order is keys 2, 3, 4, 6 and 7, which is the rank of [issues.md](issues.md#states) and the one kindling's scheduler keeps.

**Where it applies.** One pure function in the control plane computes the order on each pass, and three decisions follow it: the Scope controller admits ready issues as WorkItems in this order; the control plane places a new lease for the highest-ranked work a runner's labels and free slots can take; and a runner grants a freed slot to its waiting steps in this order, then by how long each has waited ([runner.md](runner.md#slots-and-leases)). A lease carries its item's place in the order as the control plane last computed it, refreshed at each sync, so a runner's local grants follow the order without asking the control plane first.

**Work in flight.** At most `work.concurrent` WorkItems are in flight at once (five to start, the sum of the two teams' caps it replaces), set in the target configuration ([target-repository.md](target-repository.md#the-file)). An issue on the release path or at the top priority is admitted beyond the cap and counts toward it, so it never waits for another item to merge, and nothing else is admitted until the count is back under the cap. The cap is a starting value to tune against dollars per merged PR, and the Budget controller lowers it when a pool runs ahead of its pace ([budget.md](budget.md)). Nothing preempts: a running step finishes, and an admitted WorkItem stays admitted when its rank falls.

**Feature work while a release is cut.** Between a cut and the final, the release path takes each freed slot that one of its steps is ready for, so the release in work's items wait longer for slots, and while the path fills the cap no new item of the release in work is admitted. That is wanted: the cut is the moment the maintainer chose for blockers to go ahead. It is also bounded. The path holds at most `release.post_cut_admitted` admitted findings beyond those the maintainer adds, a release that keeps finding defects is abandoned at that cap, and during a soak the path has no step ready unless a finding is admitted. A share reserved for feature work would delay the release's fixes by that share, the opposite of the requirement.

**The measure.** The slot wait of the steps of the release in work's items ([runner.md](runner.md#slots-and-leases)) while a release is in flight against while none is, and the release in work's merged pull requests per day over the same two states. A wait above one turn's runtime limit through whole in-flight periods says the release path holds more than its blockers need. The response is then a cap on concurrent work for a selector over priority and milestone, set in configuration, never a label the maintainer sets.

**Delivery placement.** The WorkItem controller takes the [planned paths](roles.md#planned-paths) from the same stored plan it puts in the delivery brief. It copies that list into the job and the lease's `plan_paths` for [Prepare](target-repository.md#context-files). A replacement plan replaces the whole list, even when empty. Use an empty list if there is no plan or if the stored plan or previously accepted result predates the field. No path is inferred from issue text or a comment.

For a nonempty list, use the [gate matcher](target-repository.md#gates) on each literal name, including planned additions. Add the union of `requires` from all matching requestable runner gates to the job's runner labels. A requestable gate with no path filter matches any name. An empty list adds no labels, even for such a gate. The actual change still determines which gates the head must pass.

**Where the teams' settings went.**

| Setting a lane held | Now |
| --- | --- |
| Selector: `lane/a`, `lane/b`, release blockers | The order above, from priority and milestone, with the release path from a cut |
| Concurrent WorkItems | One cap over all work, `work.concurrent` |
| Required gates | Every gate whose `paths` match the change ([target-repository.md](target-repository.md#gates)); katl's VM tests on node paths are a gate's `paths`. A user-facing change needs its journey whatever its issue ([journeys.md](journeys.md)) |
| Runner labels | The `requires` of the gate or the journeys that need them, which bound where that step is leased ([target-repository.md](target-repository.md#gates)), and for delivery the labels above so the attempt can [request a gate](runner.md#the-request-command). A harness is a runner label derived from the adapters a runner has signed in |
| Whether the Release controller may claim work | Its attempts and the backports and admitted findings of a cut release are the release path, first in the order |
| Default implementer role | The planned implementer for every issue, and the mechanical implementer for steps the plan marks mechanical ([delivery.md](delivery.md#delivery-loop)). The profiles behind each role are set once ([roles.md](roles.md#profiles)) |
| Spend cap by risk class, the limit of review rounds, the grace period and the session wait | The `[work]` table of the target configuration, the grace period and the session wait by priority ([runner.md](runner.md#slots-and-leases)) |
| The readiness label and the labels the App applies by rule | `work.ready_label`, and the labels the target configuration names |
| Pausing a lane | A hold on the control issue pauses all new work ([releases.md](releases.md#the-control-issue)) |

| Considered | Outcome |
| --- | --- |
| Two configured lanes that issues join by a `lane/*` label, each with its cap, gates and runner labels | Rejected. The maintainer does not manage issues by lane labels, and the cause of the split, capacity held for hours by a lead and its tasks, does not exist when a slot is held for one step. |
| Partitions selected by priority and milestone, each with its own cap | Rejected while the measure above shows no need. A cap on feature work idles slots the release path cannot use, and a cap on the release path delays the fixes the cut is for. It is the response the measure names if the release path is seen to crowd out more than its blockers. |
| Slots reserved for the release path | Rejected, for the reason a slot reserved for P0s was ([Agent slots](#agent-slots)): it idles almost all the time. |
| One order over all ready work, with the release path first from a cut, and one cap on work in flight that the release path and the top priority may exceed | Chosen. |

## Risk, capacity and the batch window

Status: proposal

Three choices fix how the controllers treat a change and how fast they move it: which heads are risky, how much model capacity the work in flight shares, and how long an ask waits to be batched. Each is a starting value or a rule that the measures named below can move.

### Risk class

**Requirement.** A change to boot, disk, update, security or trust is reviewed by the risky-change reviewer ([roles.md](roles.md)) and spends against the spend cap for risky work. These are katl's categories, and katl's security includes code that parses input from outside the trust boundary, such as an image or a bundle from a registry, wherever that code lives. The two errors are unequal: a missed mark merges a change that is hard to undo on the ordinary review, while a needless one costs one review on a stronger profile.

**The rule.** A head is risky when any of three marks holds, and no mark can clear another:

1. **Paths.** The head's diff against its merge base touches a path that matches `risk.paths` in the target configuration ([target-repository.md](target-repository.md#the-file)). Code decides, with no model.
2. **Label.** The issue or its pull request carries the label `risk.label` names. Whoever may label the issue may set it, the maintainer included, and only an account with write access can.
3. **Plan.** The plan in force marks the change: the Planner's result has a `risk` field, a list of Choices among `boot`, `disk`, `update`, `security` and `trust`, each with a Line giving the reason, and an empty list marks nothing. The Planner has read the issue and the code it plans to change, so it sees what a glob cannot: a new parser of registry input in a package no path names, or a change to what a signature check accepts.

The Review controller computes the class for every head it reviews and records it on the Review. A WorkItem's class, which picks its spend cap, is that of its latest head, or, before it has a head, risky when the label or the plan marks it. An issue that has no plan, such as one marked `no-plan` ([delivery.md](delivery.md#which-issues-are-planned)), is classified by its paths and label alone. Such an issue is one its scoper judged outside the risk categories, and the risk label always brings a plan.

**What the class does.** A risky head is reviewed by the risky-change reviewer in place of the reviewer, so it gets one review on the stronger profile and not two: katl's rule is a single independent review of a risky change, which gates its merge, and no second review from another model. A review in force covers a head only at that head's class: a head that becomes risky after an ordinary approval gets the risky-change reviewer, never a re-check of the ordinary review. The class does not choose gates, because a gate runs on its own `paths` and katl's VM tests on both kernel flavours are such a path rule. It does not hold a merge for the maintainer either: a risky change merges on the risky-change reviewer's approval, as in katl, and what needs the maintainer is the escalation set of [releases.md](releases.md#the-escalation-set).

| Considered | Outcome |
| --- | --- |
| Paths and labels alone | Rejected. katl's security and trust categories follow what code does, not where it lives, so a glob misses a parser of registry input added to a new package, and the miss is the costly error. |
| The Planner alone | Rejected. A model can miss a mark that a path makes certain, and an issue marked `no-plan` has none. |
| A model call per head to classify it | Rejected. It costs a call on every pull request to repeat what the plan has already judged, and the paths and label cover the heads that have no plan. |
| The ordinary reviewer flags a head as risky and the risky-change reviewer follows | Rejected. It gives a flagged head two reviews, which katl's rule rules out, and spends the ordinary review on the heads that most need the other. |
| Paths, label and the plan's mark, any of which makes a head risky | Chosen. |

### Agent slots

**The value.** 4 `agent` slots across all runners, the sum of what each runner's configuration advertises ([runner.md](runner.md#slots-and-leases)). They are shared by up to five WorkItems in flight ([The work order](#the-work-order)) and the release in flight, whose Release planner, release-notes check, qualification journeys and backports take slots like any other attempt. Asks such as Decisions, triage and the scout take them too.

**Why 4 serve five WorkItems and a release.** A slot is held only while a model step runs. A WorkItem spends most of its time in steps that hold no `agent` slot: the runner's checks, gates such as katl's VM tests on each kernel flavour, which take `build` and `vm` slots for up to the gate's timeout, waiting for review, and the merge queue. katl's `implementation_jobs = 7` per host held its capacity through all of that, which is why it needed more. The budget is the tighter limit: the running attempts are the smallest of free slots, ready work and what the budget allows ([runner.md](runner.md)), and more slots under a throttling budget spend the week sooner without merging more.

**A P0 waits for a slot as the runner's rule says.** Under [runner.md](runner.md#slots-and-leases) it waits until a slot frees that no running job's next step needs, or starts at once on a runner with one free. With 4 slots that wait is the rest of the shortest of up to four running steps, each bounded by its turn's runtime limit, so a P0 waits at most about one turn. That is acceptable for a rare P0, and its lease's short grace period ([runner.md](runner.md)) governs a lost runner, not a slot. A rule that lets a P0 interrupt a lower-priority step only shortens that wait, so 4 holds under either rule. A slot reserved for P0s was rejected, because it would sit idle almost all the time and take a quarter of the capacity.

**When to change it.** The runner's slot wait ([runner.md](runner.md#slots-and-leases)) says when 4 is too few: long waits before fix turns, or a P0's wait above its turn length, while the budget is not throttling. When the budget throttles, lowering the cap on work in flight is the lever, not adding slots.

### The batch window

**The value.** A batch of asks ([delivery.md](delivery.md#agent-boundary)) is sent 10 minutes after its first ask arrives, or when it holds 8 asks, whichever comes first. The window is the same while a release is in flight.

**What skips it.** An ask is sent alone, at once, when something waits on it that the window would delay: a P0, a release blocker, an ask an attempt is waiting on, and, while a release is in flight (between its cut and its final publication, [releases.md](releases.md#the-cycle)), an ask on that release's path: the admission Decision for a finding against the cut release, and the classification of a failed build, qualification or Release run of it.

**Why 10 minutes and the same during a release.** Batching pays by reading the shared context once for several asks. At launch about five WorkItems are open, so a longer window adds few asks to a batch and adds its wait to every item in it; 10 minutes is short beside a check or a gate, so it does not set the pace of an item. A shorter window while a release is in flight would shrink every batch to cut the wait on the few asks the release waits on, which skipping removes outright. The batch size is measured; a window whose batches hold one ask most of the time costs wait and saves nothing, and is shortened.

## Failure handling

Every step is idempotent and keyed, so the orchestrator can crash, restart or replay events at any point.

| Failure | Handling |
| --- | --- |
| Control plane restarts, alone or with the runner beside it ([deployment.md](deployment.md#stopping-and-starting)) | Reopens its store and resyncs GitHub; runners re-register their running attempts within a grace period, so nothing restarts |
| Store lost, empty or unreadable | Nothing is worked until the operator restores a backup or initialises a new store ([Starting on a store](#starting-on-a-store)); what changed after the backup is lost ([What a restore loses](#what-a-restore-loses)) |
| Runner sleeps or goes offline | After a grace period set by priority, the attempt is rescheduled from the last push and last round's report; a runner that returns first resumes its own session |
| Worker crashes or times out | Attempt marked failed; WorkItem retries once, then starts a debugger |
| Duplicate GitHub event | Ignored: steps carry an idempotency key (WorkItem, phase, PR head) |
| Crash or lost response between a GitHub write and its checkpoint | The next pass finds an intent without a checkpoint and looks the object up by its marker, or reads the value back before writing, under the proposal in [Repeated GitHub writes](#repeated-github-writes) |
| PR removed from the queue | The Merge controller records the removal with its reason and failing jobs, and the WorkItem controller settles it ([The Merge controller](#the-merge-controller)) |
| Worker reaches a turn or attempt limit | Handover with the work kept, then a fresh session, a stronger profile or triage, per the WorkItem rules ([delivery.md](delivery.md#handing-over)) |
| No rule matches an event | Decision with a default and a deadline |


## State in the store

Status: proposal

**Requirement.** The control plane decides from its own store and from GitHub's native constructs: issues, pull requests, labels, milestones, links and check results. It depends on nothing on GitHub that can be lost by accident. A comment, a review body or a ref that someone edits or deletes changes nothing a controller decides; a lost branch is recreated, and a deleted issue means that ticket is gone. While the store survives, the attempt limits, the debugger escalation, the review rounds before a plan, the per-PR spend cap, each pool's pacing and the lease fence hold, a result is applied once and only while its lease is current, and a maintainer's decision stays made. A lost store is restored from backup by the operator, and what changed after the backup is an accepted loss. Kindling keeps its own ledger in comments on this repository; the control plane neither imports nor reads it.

| Considered | Outcome |
| --- | --- |
| A ledger on each issue, written by the App and read back as the source of attempts, leases, spend and the lease fence | Rejected by the maintainer ([#143](https://github.com/katl-dev/orchestrator/issues/143)). It made comments that any account with write access can edit or delete into state, so it needed the last editor of every comment, a writer per issue that merged lines read back from GitHub, an order-independent merge for every field, and a rebuild that listed every comment of a window, all to reconstruct state whose loss after the last backup is accepted. |
| The store as the source of the control plane's state, with backup and restore owned by the operator | Chosen. |
| Replicate the store live | The accepted loss of changes since the operator’s backup allows the control plane to resume from a single store. |
| Count from what GitHub's native constructs hold: reviews, refs, check runs | Rejected as the source. A failed attempt may leave nothing, and a lease and spend leave nothing. |

### Attempts and leases

**An attempt record** holds the attempt's ID, which is random and at least 128 bits long; its WorkItem and generation; its role, with the digest of the role template it was leased with ([roles.md](roles.md#the-format)); its profile; the issues it is charged to; the head it started from; its pushes; its state, outcome and kind of need; its verdict, if its role returns one; the times it was granted and ended on the control plane's clock; its latest usage snapshot with its sequence; the rates it is priced at; and its result. The record is written in the transaction that grants the lease, so no attempt runs without one.

**Generations.** Each grant on a WorkItem gets a generation one more than the highest the store holds for that item, in the grant's transaction. Generations order an item's attempts inside the store and name nothing outside it: a runner's attempt ref is named by the attempt ID ([runner.md](runner.md#pushes-and-fencing)), so a generation that a restored store gives out again collides with nothing.

**States.** An attempt moves only forward, from `open` to `expired` to `ended` to `settled`. When its lease expires it becomes `expired`, which counts as a failed attempt. When its result arrives it becomes `ended`, with the outcome, verdict and usage the result reports. It becomes `settled` as `fenced` as soon as the result is found superseded, and as `applied` in the transaction that records the last effect of a current result. `ended` alone therefore means that a result arrived and its effects are not yet confirmed, which a crash can leave behind and the next pass completes from the result the store holds. A result for a `settled` attempt is acknowledged and never applied.

**The lease fence.** A result or a push moves the pull request's branch only while its attempt is `open` and is the item's latest, by generation, among the roles that write the branch. The decision commits in one transaction with the record of what it allowed, and the work queue hands an item's key to one worker at a time, so a move never interleaves with an expiry or a grant for the same item. A later grant therefore fences an earlier lease, and an expiry fences it even before any later grant. A superseded result is recorded for its usage, settled `fenced`, acknowledged and not applied; its commit stays on its attempt ref as the salvage copy. The other half of the fence, where a runner pushes and how the branch moves, is in [runner.md](runner.md#pushes-and-fencing). A job that writes the branch without a model, such as a clean rebase, is leased and gets a record too, with no usage and a role that counts toward no attempt limit. An attempt the store does not hold, as after a restore from a backup taken before its grant, holds no lease: the sync answer tells its runner to stop it, and its reports and result are acknowledged and neither applied nor recorded.

**Successive pushes within a lease.** An attempt pushes after each passing round and once more as a salvage. The runner numbers an attempt's pushes from 1 and reports each with its number ([runner.md](runner.md#pushes-and-fencing)). The store keeps every push of the attempt, keyed by the attempt and the number, with its commit, the head it replaces, whether it is a passing round or a salvage, and whether the branch moved to it. A report whose key the store holds is a repeat and gets the outcome already recorded. A report whose key the store holds with another commit means the runner lost its own count; the attempt is stopped, as after a failed compare, and nothing it reports later moves the branch. The attempt's latest push is the one with the highest number, and the branch moves only for a passing round whose number is above every push the attempt has recorded, so a late repeat of an earlier report never moves the branch back. Earlier pushes stay recorded, because the admission rule and the review's author look a head up among every push of every attempt ([delivery.md](delivery.md#what-a-model-may-read), [roles.md](roles.md#independence)). A push is recorded in its own transaction before the branch moves; the move and its outcome are recorded after it. A crash between the two is resumed by the runner's repeated report, whose compare finds the branch at the commit and counts it as moved.

**Acknowledgement is the commit point.** A runner keeps an ended attempt's result and reports it in every sync until the control plane acknowledges it ([deployment.md](deployment.md#transport-and-routes)). The control plane acknowledges a result only after it is recorded and, if it is current, after every GitHub write it causes is made and the attempt is settled `applied`. A crash before the result is recorded hears it again from the runner; a crash after finds the attempt `ended` and repeats its writes from the recorded result, each found by [Repeated GitHub writes](#repeated-github-writes). A result is therefore neither lost between the runner and GitHub nor applied twice.

**What each attempt is charged to.** Every attempt is charged to the issues it served, and an attempt on a pull request to its WorkItem's issue. A batched ask is charged to each of its items in an equal share. An attempt for a release is charged to its release issue ([releases.md](releases.md#the-record-on-github)). An attempt that serves no issue is charged to none, and the measures report it as unattributed ([budget.md](budget.md#classes-and-charges)).

**Resets.** Only the control plane writes its store. The maintainer resets an item's counters through the API, or by releasing a hold ([issues.md](issues.md#action-needed)), and the reset is an entry in the issue's history. Counters count from the latest reset, and the pool sums ignore it.

### Work items a runner holds

A runner keeps a work item's directory between attempts and removes it once the item has closed ([runner.md](runner.md#work-items-the-runner-holds)). Every sync request lists the work items the runner holds a directory for. The answer names, among them, each one that is released: its WorkItem's phase is done ([Phase](#phase)), or the store holds no WorkItem for it. An item the answer does not name is kept. The answer reads the store alone, never GitHub, so a sync waits on nothing. Because it answers the runner's list rather than announcing a change, a runner that was offline when the item closed hears it in its next sync, and the store keeps no record of which runner holds which item. A release that proves wrong, as for an issue reopened after its merge, costs that runner its build outputs and cache for the item: the next lease records the item again and rebuilds its worktree from the pushed branch.

### Limits and spend

**Spend is priced at the rates in force.** At the grant, the attempt record takes from the model table in [agent-layer.md](agent-layer.md#configuration) the rates of its profile's model, and the rates of any other model its usage names when that model is first seen. An attempt's spend is its tokens at those rates. The record keeps the rates beside the tokens, so any figure can be checked by hand, and a change to a price applies to the attempts granted after it and never reprices an earlier one. A model that has no rate when it is first seen stays unpriced for that attempt ([budget.md](budget.md#records)).

**Usage counts once it is in the store.** A usage snapshot is recorded on its attempt when it arrives, and the one with the highest sequence is kept whole. The sync answer names, for every attempt the runner reports, the sequence the store holds, and while that is below the runner's latest the runner sends its latest again. An expired attempt keeps the usage it holds. The per-PR cap, each pool's pacing and the measures read the store's attempts and nothing else.

**What the limits read.** Both [issue limits](budget.md#the-issue-ceiling) use the item's share of every attempt granted since its last release from a hold or explicit reset. The first grant binds the ceiling, and the first risk mark may raise an ordinary ceiling once. The current risk class selects the outer cap. A pool's usage in a window is the spend of the attempts that ended inside the window, each counted once, or, where a runner can read plan usage from a harness ([budget.md](budget.md#plan-usage)), the newest reading plus the calibrated spend of the pool since it, counted from the spend mark stored with the reading ([budget.md](budget.md#pacing-from-a-reading)).

### Phase

A WorkItem's phase is kept in the store. One pure function computes it on every reconcile from the store's records and GitHub's native facts, and a change is written with its event row. No comment is an input. The function orders events by the store's generations and by the heads that plans and reviews name, never by comparing clocks.

The **review in force** for a head is the store's latest Review covering it. A review covers the head it judged. An approval also covers a rebase when the latest Re-checker attempt for it returns `holds`, or the exact [nit edit](delivery.md#nits) published under that approval. Both routes require the same plan, workflow revision and risk class. A superseded review cannot carry.

**Nit settlement.** The WorkItem controller records the review, the starting commit it covers, any implementer grant for its nits and each nit's outcome in the store. A nit grant counts for fencing and spend but never as an ordinary author delivery, stop or retry. Record the candidate with the push before moving the branch. Apply the carry only on a confirmed move. On replay, resume the recorded operation. While the published edit awaits its own checks, rule 17 applies. An expired or failed attempt without a published edit drops the attempted nits. Never grant a second attempt for that review. A review with no nits is already settled.

A **current plan** is the latest plan the store holds, when the head it names is still the pull request's head, or when it names none and no pull request exists. After a triage replan, the plan in force is the one that replan's Planner attempt recorded. An open pull request can await that plan or its first checked author delivery. The superseded plans and reviews remain on GitHub for people to read. The store may cache the phase, and no controller acts on a phase the function would not give.

**Workflow coverage.** For [operator workflows](delivery.md#checking-the-workflow), the Review also names the workflow revision in force when the reviewer started. A review for another revision cannot be current or carried forward. A missing required workflow or its pending publication keeps the head out of review and merge readiness. These checks concern the intended behaviour. Journey evidence gates a release candidate independently.

The first rule that holds gives the phase. Before acting on a phase that needs a new attempt, apply [the issue ceiling](issues.md#rescoping-at-the-ceiling), including before a planner-first recovery. While resolving that stop, only its permitted steps are ready. Below the ceiling, check [early scope evidence](issues.md#replacing-a-reviewed-delivery) before spending another attempt on a rejection. A recorded [split or reviewed replacement](issues.md#filing-the-replacement) takes precedence over the phase list through confirmed source closure and transfer read-back, even across rules 1 and 4. Respect holds and keep the parts out of scheduling during that interval. The Merge controller checks the same readiness before a new write.

Before raising a WorkItem hold, apply [Diagnosis](issues.md#diagnosis). Pending diagnosis and its fix wait take precedence over ordinary work and merge readiness, including rule 3's filing when that very batch was refused. A newly observed merge supersedes a pre-merge stop. Continue to settle in-flight work. An expired diagnosis grant exhausts its allowance and is never rescheduled.

1. The issue is closed: done.
2. An Action needed hold is in force: wait for the maintainer.
3. Its latest pull request merged. An issue reopened after that merge is ready again from the default branch unless it has a dependency wait as in rule 8, or unless a stopped attempt is unresolved. Otherwise tasks and design issues enter [Filing](issues.md#states) and a spike enters [Grooming](issues.md#grooming). Closing a spike at merge would release its dependants before they wait on the follow-ups. Releasing the report's grooming hold makes the spike ready for a new investigation. A later investigation granted after the merge also supersedes the report. A hold released before merge leaves the report eligible, and releasing its filing hold resumes the same batch.
4. Its latest pull request was closed without merging and the issue is open: ready again from the default branch unless it has a dependency wait as in rule 8, or unless a stopped attempt is unresolved.
5. The store holds an `open` or `ended` attempt for the item, or a runner reports a result for the item not yet acknowledged: that attempt's role is at work. Journey runs, their judges and requests for a missing journey spec do not put the item at work. A failed journey's judge takes the item's next attempt ahead of a fix or rebase that could replace the judged head.
6. A Decision or Approval in the store for the issue or pull request is unanswered: waiting for the answer.
7. Carry out a stop's named prerequisites or a pending triage replan decision and record its outcome in the store.
8. A recorded delivery wait remains unsatisfied, the resynced dependency graph is pending, or the issue has an open blocker in the same repository or belongs to a dependency cycle: wait, even when its pull request is open. A reference to another repository's issue blocks admission only, and a head already in the merge queue stays there ([The Merge controller](#the-merge-controller)).
9. The latest planner, implementer or debugger attempt to settle as applied without a failure or environment error has an unresolved stop ([Why an attempt stops](issues.md#why-an-attempt-stops)). A delegated [requirement conflict](issues.md#the-maintainer-need) waits for its judge and the application of its answer before work resumes. Other maintainer needs and invalid stored needs wait for the maintainer. A prerequisite need that cannot be linked directly, a design need, or a handover suggesting design or split stops for triage. An implementer's handover of that kind goes to the planner first if no plan has been recorded since the issue was last released ([delivery.md](delivery.md#which-issues-are-planned)). The planner's own qualifying stop follows the triage rule. On the planner-first route, a retry handover or a runner-enforced stop keeps the item planning until a plan is recorded or a qualifying stop changes the route. If planning reaches the failure count that would otherwise start the debugger, the item waits for the maintainer with the original reason. The store's attempts identify the stop and its triager. Once a stop has a triage attempt, release of an unrelated hold cannot reroute it to planning. A recorded decision holds the item in triage until carried out. If the triage brief cannot fit in a lease or triage ends without a usable decision, retain the original reason and apply [Diagnosis](issues.md#diagnosis). Except for the planner-first retries, a later applied author result without a qualifying stop supersedes the stop, and release resolves a stop held for the maintainer.
10. A replan has no matching plan in the store: plan from the default branch. If the plan is recorded and no checked author delivery applies it, deliver it in a fresh attempt on the kept pull request or from the default branch. The checked result and pull request description must both reflect the new delivery before review resumes. A first author attempt also follows a plan from rule 9, including when a pull request is already open.
11. The target branch's merge queue holds the pull request: queued.
12. The store records a removal of the head from the queue that the WorkItem controller has not settled: settle it by its reason ([The Merge controller](#the-merge-controller)). A removal for failed checks waits for the Journey judge's verdict, and one it judges `real` makes the head to fix, with the failing jobs, until the head changes.
13. No pull request, no plan in force, and the issue is not marked [`no-plan`](delivery.md#which-issues-are-planned): to plan. A plan is in force once the store records it ([delivery.md](delivery.md#delivery-loop)).
14. Stop for triage when the review in force has the `design` verdict or the current plan cycle reaches `work.review_rounds`. Count the first rejection and each later rejection that follows an author attempt delivering a head or answering the previous rejection on an unchanged head.
15. On a head without a published nit edit, the item is to fix when the review in force asks for changes, a completed triage `retry` names the review in force with a `design` verdict, a triage `existing`, `task` or `design` decision that completed or was superseded with a refusal names either that review or the latest applied author stop other than a planner's on an open pull request with no approving review in force, the latest applied author stop other than a planner's on such a pull request linked its named prerequisites or had its links refused and its hold released, or a required check failed and no Journey judge calls it a flake or the environment. A failed required check on the published nit head drops the edit immediately. Lease a restore of the saved starting commit without a model and wait for the [fenced move](runner.md#pushes-and-fencing) to settle. If the branch has moved elsewhere, leave it alone and reconcile the actual head. A blocking `real` judgement on the latest journey on the head to end in a result makes the item to fix, including on a nit head. Every author attempt on a head with that judgement gets the journey evidence, including when checks or a queue removal start the fix.
16. The review in force approves and the head's required checks passed. If this is the published [nit edit](delivery.md#nits), record the attempted nits as made. The item is ready to merge once every nit is made or dropped. Otherwise it is time to make the nits.
17. A pull request exists: waiting for its checks or its review.
18. Otherwise: ready, to plan or to implement by the item's risk class.

The phase says what kind of step is next, and the item's attempts and configuration say which: whether "to fix" starts the implementer again, a debugger or the debugger's next profile.

### Fields and where they live

**WorkItem fields.**

| Field | Kept in | How |
| --- | --- | --- |
| Admission and order | GitHub and the store | The Scope controller's admission rule over the issue, its labels, milestone and blocked-by links, and [the work order](#the-work-order) |
| Pending membership changes and close claims | Store | [Filing and closing](issues.md#sub-issues) are ordered per affected issue. The saved split maps existing children to new epic keys and their confirmed numbers |
| Phase | Store | The function above |
| Brief | Rendered at each dispatch | From admitted text, the plan and the hand-back; never read back as state |
| Plan | Store | The Planner attempt's plan text and validated `paths`, recorded together once per generation with the head the plan covers. No role reviews a plan ([roles.md](roles.md)). The plan comment on the issue is written for people ([Reviews and plans](#reviews-and-plans)) |
| Operator workflow | Store | The WorkItem's [current route and source revision](delivery.md#from-filing-to-delivery), seeded from the original filing or supplied by a Planner or author. The journey requirement comes from observing the configured label on the issue or pull request |
| Pull request, head and stack position | GitHub | The pull request whose head branch is the WorkItem's branch name; its base branch gives the stack position |
| Review in force, reviewer's profile | Store | As defined above; the Review names the reviewer attempt, and that attempt names its profile. The review and the review check on GitHub are written for people and for the target's branch rules ([Reviews and plans](#reviews-and-plans)) |
| Verdicts posted nowhere: Re-checker, Journey judge | Store | The attempt's verdict, with the head it judged |
| Profile that wrote the head | Store | The attempt one of whose pushes is the head |
| Reviews asking for changes since the last plan | Store | Reviewer attempts with that verdict and a generation above the latest Planner attempt's |
| Attempts by role and outcome, failed fixes, Planner attempts, triages | Store | The issue's history since the latest reset, and since the entry the rule counts from ([issues.md](issues.md#triage)) |
| Split and replacement decisions | Store and GitHub | The grant binds the source, account, part keys and transfers. Keep the confirmed issues, generation, depth and completion waits through [further splits](issues.md#chains-of-filed-work) |
| Spend so far | Store | As in [Limits and spend](#limits-and-spend) |
| Issue ceiling and spend cap | Configuration and store | Stored ceiling bound at first grant and eligible for one raise on a risk mark, and current class's `work.spend_cap` against the same spend since reset ([budget.md](budget.md#the-issue-ceiling)) |
| Open Decision or Approval | Store | With its answer; for an advisory, the draft's state on GitHub |
| Lease and its generation | Store and runners | The item's `open` attempt, and the runner's report of it in its next sync |
| Result not yet acknowledged | Runner | Reported in every sync until acknowledged |
| Hand-back and round reports | Store, and the runner until the item closes | Uploaded after each round ([runner.md](runner.md#disk-lifecycle)) |

**Budget fields.**

| Field | Kept in | How |
| --- | --- | --- |
| Usage of each pool, and of each model with its own limit, in the current window | Store | As in [Limits and spend](#limits-and-spend) |
| Spend rate | Store | The same attempts over a trailing period |
| Throttle level | Derived | Recomputed from usage against the pacing target |
| Per-PR caps | Configuration and GitHub | As the WorkItem's spend cap |
| Pools, allowances and resets | Configuration | Read at start |
| Plan usage readings and the calibration of the list-price proxy | Store | Read and computed as [budget.md](budget.md#pacing-from-a-reading) states |

**The maintainer's writes.** The maintainer steers through GitHub's native forms, which the control plane reads as inputs: labels for holds and readiness, the issue field for priority ([issues.md](issues.md#priority)), milestones, blocked-by and sub-issue links, and closing an issue. Pausing new work or a release is a hold on the control issue or the release issue ([releases.md](releases.md#steering)), and releasing a hold renews that item's allowance at the configured limits. A write through the API that has a native form is made in that form. One that has none, such as an answer to a Decision, a choice that an escalation's statement offers or a counter reset, is recorded in the store, and the App posts it on the issue for people to read. A comment the maintainer writes is admitted text that goes into the next brief ([issues.md](issues.md#action-needed)), never state.

### What GitHub shows

What the control plane writes on GitHub beyond the native constructs is written for people and never read back: the status comment, plans, reviews and the review check, Decisions and their answers, statements, evidence, drafts and closing comments. A comment that someone edits or deletes therefore changes nothing a controller decides, and a status comment that is gone is written again on the next pass. The markers these objects carry serve only to find a write after a crash or a lost response ([Repeated GitHub writes](#repeated-github-writes)).

**The attempts table.** The status comment of each issue ([issues.md](issues.md#the-status-comment)) holds a table rendered from the store with a row for every attempt charged to the issue: its generation, role, profile, state and outcome, grant and end times, tokens by kind, the rates it was priced at, its share and its spend. The maintainer can read on the issue what each attempt used and check its dollars by hand. The target repository is public, so the table holds no text from a result, no prompt and no runner name.

### Reviews and plans

Status: proposal

**Requirement.** Every review round and every plan stays readable on GitHub after later ones. Nothing the control plane posts for a round is rewritten by the next, so the maintainer and a later reader of a pull request see what earlier rounds found. GitHub's view of a head shows whether the orchestrator reviewed it and with what verdict. None of it is read back: the review in force and the plan in force are the store's ([Phase](#phase)).

| Considered | Outcome |
| --- | --- |
| One comment per pull request, rewritten with each round's findings | Rejected. A rewrite loses the earlier rounds: on [#9](https://github.com/katl-dev/orchestrator/issues/9) the earlier reviews of a pull request survived only in local stream files. |
| A review from the orchestrator App with `APPROVE` or `REQUEST_CHANGES` as its event | Rejected. The orchestrator App opens every pull request it reviews ([Every write](#every-write)), and GitHub refuses both verdicts from a pull request's author, as it refuses them from the maintainer on their own. A request for changes would also stay in force on GitHub until an approval or a dismissal cleared it. |
| A third App that only reviews, submitting both verdicts | Rejected. It costs a registration and a key, its approvals must be dismissed when the head moves, and what it would enforce is already enforced: the Merge controller enqueues only a head whose review in force approves. katl requires no approving review in its branch rules; `katl-queue` reads its review records from comments. It is the way to take if a target must have GitHub itself require an approval. |
| A comment review per round on the commit it reviewed, with the verdict also as a check run on the head | Chosen. |

**A review** is one pull request review from the orchestrator App per reviewer attempt, a keyed create ([Every write](#every-write)). Its commit is the head the reviewer judged, so GitHub shows it against that commit and marks its inline comments outdated once the head moves. It is created pending and then submitted with the event `COMMENT`, which GitHub accepts from the author ([Repeated GitHub writes](#repeated-github-writes)). Its body opens with the verdict and the risk class, then the review summary, then any open decision and the findings whose lines are outside that head's diff, naming each Location, then the marker. After the blocking findings, the body lists findings the checker refuted by number, location and reason. A finding whose line is in the diff is an inline comment on that line ([delivery.md](delivery.md#what-a-result-may-cause)). A comment review changes no pull request's mergeability and is never dismissed: the next round is a new review, and the earlier ones stay.

The body and each inline comment fit GitHub's 65,536-character limit, including the body's marker. Blocking findings come first. Code reserves each finding's number, disposition and an omission note, then includes whole values in order as space permits. An omission note names the fields left out, including the summary if it cannot fit. When the reserved text exceeds the limit, code drops whole sections from the end and names them in a closing note. The store keeps the full result.

For dropped nits the Review controller posts a comment on the pull request linking to the original review. Its key is the pull request and reviewer attempt. It lists each dropped finding by number and location with its reason. Publish from the stored outcome once settlement is complete, including any restoration. This preserves the review as submitted.

Before creating a review, the App settles a pending review left by an earlier attempt by submitting it unchanged. It deletes a pending review only when the review's key is checkpointed to a different review.

**The review check** is a check run named `<prefix>/review`, with the orchestrator's tool prefix ([issues.md](issues.md#labels)), that the Review controller keeps on every head of a pull request it works, in the form a gate result takes. It is queued when the controller classifies the head and concludes `success` when the review in force approves, `failure` when it asks for changes or returns `design`, and `neutral` when the head's risk class needs no review. Its title states the verdict and the risk class, and its summary links the review in force, including the source review when approval carried across a rebase or a nit edit. The check is reported on pull request heads and never on a merge group's commit, so a target's ruleset may require it only on a branch without a merge queue: on a branch with one, it would hold every merge group. katl's branches merge through the merge queue and leave it unrequired, and the merge gate stays the store's.

**A plan** is one comment on the issue per Planner attempt, a keyed create whose marker is keyed by the issue and the attempt, posted once and never edited. A replan posts a new comment, and the earlier plans stay. No role reviews a plan ([roles.md](roles.md)), so no plan review is posted.

Kindling is not the control plane and is not bound by this section: it signs in as the maintainer, on whose own pull requests GitHub refuses either verdict, and keeps one comment per review and per plan.

### Starting on a store

The store holds an initialisation record, written once when the store is created: a random store ID, the ID of the target repository it serves and the time. On start the control plane opens the file and runs SQLite's quick check. It works only on a store that passes the check and whose initialisation record names the configured target repository. Otherwise, when the file is missing or empty, fails the check, cannot be opened as a database or names another repository, it grants no lease, runs no controller, writes nothing to GitHub and reports itself not ready. It serves its health and metrics listeners, and its API answers every call with an error that names the reason. It logs the reason, notifies the maintainer by push where configuration sets one ([human-interface.md](human-interface.md)), and checks the file again every minute.

The operator can supply a valid store or explicitly initialise a new one ([Store initialisation](deployment.md#store-initialisation)). The control plane waits for that choice, so an empty volume never silently becomes a fresh start.

**A new store on a repository with work in it** starts with no attempts, no history and no spend. Issues are admitted from GitHub as usual, and the phase function finds the open pull requests with no plan or review in the store, so it plans or reviews them again. Runners report attempts it never granted, and it stops them. This is the same start as a restore whose backup predates all of that work.

### What a restore loses

A restored store holds what the backup held. Everything the control plane recorded after the backup is lost, nothing reconstructs it, and nothing guards against it:

- **Attempts granted since.** Attempt limits and triage counts read low, and so do an item's spend and a pool's usage; a pool with the plan usage capability reads right again at its next reading. A runner still running such an attempt is told to stop, and its result is not applied.
- **Attempts that ended since.** The backup holds them `open`, no runner reports them, and they expire after the item's grace period and count as failed. Their effects on GitHub remain.
- **History entries since.** A label `kindling/action-needed` whose `escalated` entry was lost reads as a hold the maintainer added. A triage decision that was lost is made again.
- **Plans, reviews and verdicts since.** The phase function asks for them again.
- **Pushes since.** The store does not know the heads they produced. The admission rule then admits a head from GitHub's repository activity, read again, that records the App moving the branch to its commit ([delivery.md](delivery.md#head-attribution)). A move that has left GitHub's retention admits nothing, and the head waits as any unattributed head does.
- **Intents and checkpoints since.** A create made since may be made again, which leaves a second comment or, rarely, a second filed issue for the Groomer or the maintainer to close as a duplicate.
- **The maintainer's writes through the API since**, which they make again, and the event log, readings, calibration and measures since.

## Repeated GitHub writes

Status: proposal

This section is the rule that [Acknowledgement is the commit point](#attempts-and-leases) relies on.

**Requirement.** A crash, a restart, a lost response or a duplicate event between a GitHub write and the record of it never leaves two objects where one was meant, and never drops a write that a result caused. Every outbound write names how a repeat is detected. GitHub's REST API takes no idempotency key, so the detection is the orchestrator's own. A store restored from a backup taken before a write does not remember it, and a repeat it causes is part of [What a restore loses](#what-a-restore-loses).

| Considered | Outcome |
| --- | --- |
| A lookup on GitHub before every create, whatever the store holds, as an earlier proposal had it to survive losing the store | Rejected. The loss it covered is now accepted, and it cost a read before every create. |
| A key derived from the rendered text, such as a hash of the body | Rejected. A change to a template, a price or a neutralisation rule would make a repeat look new, and two different steps that render the same text would look like one. |
| Find a created object through GitHub's search API | Rejected. The search index is built asynchronously and can miss an object created seconds earlier, which is the object a repeat must find, and search has a rate limit of its own. |
| Look up through the resync cache | Rejected for the lookup. The cache may predate the create it must find. It still serves a set's first read, where a stale value costs one more pass. |
| Match by title, as bots such as Renovate find their own dashboard issue | Rejected. A title is model text and anyone with triage rights can edit it. |
| Wait longer before the lookup, sized from measurements of how soon a list endpoint shows a created object ([#180](https://github.com/katl-dev/orchestrator/issues/180)) | Rejected. A lookup that finds nothing after any wait still cannot tell a request that never reached GitHub from an object not yet listed, so the measurement would decide nothing. |
| Create again after the window for every kind, and close a stray issue as a duplicate | Rejected for filed issues. The App cannot delete an issue, so a closed duplicate would remain. Chosen for the kinds whose stray can be deleted, kept unseen or written alike, and for the control issue, of which one must be open and whose stray can be closed. |
| Never create again without the maintainer | Rejected. A crash between the intent and the call leaves nothing to find, and asking the maintainer each time costs a read and a label removal for a comment whose stray the App can delete. |
| An intent in the store before the call, a checkpoint naming the object after it, a lookup by a marker keyed by the step only for an intent without a checkpoint, and after an inconclusive window a repeat only where a stray can be retired | Chosen. |

**Three forms.** Every write takes one of them, and the [table](#every-write) below names each write's form.

- *Set.* The write states a value: a label present or absent, a milestone, an issue's state, a blocked-by link, a title or body, a ref at a commit. The controller reads the value and writes only when it differs, and takes GitHub's answer that the value already holds, such as a 404 for removing an absent label or a 422 for a link or ref that exists, as success. A repeat is found by the read, and is harmless without it. Before a result is acknowledged, the values its writes set are read back from GitHub rather than from the cache.
- *Keyed record.* One object per key, rewritten in place: the status comment, the evidence of a head. The writer edits the object its checkpoint names when the rendering differs, and creates it when there is none or the object is gone.
- *Keyed create.* An object posted once and never rewritten: a pull request, a review, a plan, a statement, a Decision, a filed issue and every other comment that records an event. It carries a marker with its key.

**Intents and checkpoints.** Before a keyed create, or the first write of a keyed record, the step records an intent in the store: its key, where it writes and the time. After the call it records the created object as the step's checkpoint, which every later pass uses. An intent with a checkpoint is done. An intent without one means a crash or a lost response, and the step looks up its marker before it writes again. A step with no intent has not written.

**The key.** A marker's key is the step ID the controller derives for its checkpoint ([Controllers](#controllers)), followed by the item's position when one step creates several objects from a list in a result. A step ID is derived from the object written to, the kind of write and the cause, which is an attempt ID, an entry in the issue's history, a head, a Decision's key or, for a filed issue, the source and the key the drafting role gave the draft. A spike's follow-up also includes the investigation that delivered the merged report. A triage decision's one draft takes the triage's history entry as its key. A retry of the same key finds the issue in the step's checkpoint ([issues.md](issues.md#filing-an-issue)). A step ID never holds rendered text. The text a repeat posts comes from the result, which its runner reports until it is acknowledged, and from the store and configuration.

**The marker** is `<!-- <prefix>:<kind> <data> -->` at the end of the body, where `<prefix>` is the orchestrator's tool prefix ([issues.md](issues.md#labels)) and `<data>` is base64 of a JSON object holding a format version and the key. Base64 keeps the key in one token. Neutralised Markdown escapes `<!--`, and commit-message validation refuses it in model text that reaches the pull request's body ([delivery.md](delivery.md#what-a-result-may-cause)). An object without a body carries its key where GitHub offers one: a check run in its `external_id`.

A marker is read only in an object the App authored, compared by account ID, so nobody else can forge one. It identifies the object a step wrote and is never read as state: an object someone else edited still exists and must not be created again, and its content decides nothing.

**The lookup** reads GitHub, never the resync cache or search, and is scoped to where the step can have written:

- A comment or review: the list of the App's comments or reviews on the one issue or pull request the step writes to.
- A filed issue: the App's issues in any state updated since the intent's time, less a fixed allowance of five minutes for the difference between the control plane's clock and GitHub's. The list endpoint's `creator`, `state=all` and `since` parameters give this in one request or a few; `since` filters by the last update, so it returns every issue created in the window and some more.
- A pull request: the App's pull requests, in any state, whose head is the WorkItem's branch.
- A check run: the head's check runs of the App with the check's name, a gate's or the review check's.

A review's create also lists the App's reviews before it records the intent, to settle pending reviews from earlier attempts. The lookup for the create's own key follows an unresolved intent.

**A known outcome.** A success names the object, which becomes the checkpoint. A refusal, a 4xx answer such as a validation failure, a missing object or a rate limit, establishes that nothing was created: the step records it on the intent and writes again under that answer's error handling. GitHub's refusal of a second open pull request for one head and base shows that an earlier create landed without naming it. The step looks up and never creates again. A refusal because the App holds a pending review establishes only that some review is pending, so the step observes its own key for the normal window. A failure that the HTTP client reports while establishing the connection the request would have used, by resolving the name, dialling or the TLS handshake, means the request was never sent, and is recorded as a refusal. A timeout or a reset once the request may have been written, a server error, and a crash between the intent and the record of the answer also leave the outcome unknown.

**Observing an unknown outcome.** A create whose outcome is unknown is not retried in place. The controller records the unknown on the intent and requeues the step for lookups, each with a timeout, at capped exponential backoff with jitter: 10 seconds before the first, doubling, capped at 5 minutes. A lookup that finds the marker on an object the App authored makes that object the checkpoint. A lookup that fails or times out is not counted. A lookup that finds nothing leaves the outcome unknown, because a request that never reached GitHub and an object GitHub does not yet list look the same, and no wait or measurement of other requests tells them apart. The observation window closes after five lookups that found nothing, about five minutes after the intent. Its length bounds what waiting costs a step and is not an assumption about how soon GitHub lists an object: what follows the window is safe whichever history happened.

**When the window closes.** The step creates again only where an earlier object that later becomes visible, a *stray*, can be kept from standing beside the one the checkpoint names. Otherwise the work item reaches a disposition that the maintainer settles.

| Kind | After the window | Why a stray does not stand |
| --- | --- | --- |
| Comment: an event's comment, a keyed record's first write, a statement, a Decision, a plan, drafts | Created again under the same intent | A stray is deleted when found, which the App may do to its own comments. Until then it is visible, and a mention in it notifies twice |
| Review | Settles pending reviews from earlier attempts, then creates again | A review is created pending, without an event, with its body, inline comments and marker in one call, and is then submitted with the event `COMMENT` as a set write that reads the review's state first. Only the App sees its pending reviews, and it deletes a pending stray when found. A refusal because another review is pending leaves the create's outcome unknown |
| Pull request | Created again | GitHub refuses a second open pull request for one head and base, and the refusal shows that the earlier create landed |
| Check run | Created again | A check run cannot be deleted, so every write of the record goes to each of the App's check runs on the head that carries its key, a stray included, and whichever run GitHub shows for the name says the same |
| Issue filed for a source, through intake or as a release blocker | Not created again while held. The source issue becomes Action needed with a fixed statement ([issues.md](issues.md#action-needed)) naming the draft's key and title, where the lookups read and when. When the source is a merged pull request, the hold goes on the issue it works | The App cannot delete an issue, and a stray closed as a duplicate would still be the second issue that [Filing an issue](issues.md#filing-an-issue) forbids. Removing the label permits one more lookup. The pass makes a found issue the checkpoint and otherwise tries to file the draft once more. The statement says that if a second issue with the draft's title then appears, the maintainer closes the later one as a duplicate |
| [Spread correction](delivery.md#what-the-reviewer-decides) | Reported as unfiled without a hold or a second create | The original intent remains keyed and the App creates no second issue |
| The control issue, which has no source and of which one is open | Created again under the same intent, and the checkpoint recorded at once ([releases.md](releases.md#the-control-issue)) | A stray is closed as a duplicate whenever a lookup or the resync finds it, which leaves one open control issue, and it is never read |
| The release issue, which has no source | Not created again. The control issue becomes Action needed with a fixed statement, and removing the label permits one more lookup and one create ([releases.md](releases.md#an-unconfirmed-release-issue)) | As for an issue filed for a source. A stray found within the hour after a permitted create is closed as a duplicate and is never read |

**Retiring a stray.** A stray is an object the App authored that carries a step's key and is not the object that step's checkpoint names. Nothing in the store refers to it, because the store never knew it. A create made after the window records its checkpoint at once, so later steps and the work item do not wait. The step then keeps looking up its scope at the capped interval for an hour after that create and retires each stray it finds: it deletes a comment or a pending review, and absence counts as done, as a *set* write's does. A lookup that any step makes on a scope also retires a stray whose key the store has checkpointed to another object. A stray that appears after both is a duplicate comment left on GitHub, which ships as a rare failure. The event log records every stray retired, with its delay after the intent, so a GitHub that lists objects later than the watch can be seen.

**One writer per key.** Each marked kind on an object has one controller that writes it, the work queue hands a key to one worker at a time, and the single replica is replaced with `Recreate` ([Storage](#resources-and-data-model)). No two passes therefore create one key at the same moment, which a lookup alone could not prevent.

**A step that makes several writes** makes them in a fixed order, each with its own intent and checkpoint, as [issues.md](issues.md#action-needed) orders the statement, the label and the history entry and [grooming](issues.md#repeats-and-crashes) orders filing, linking and closing. A later write that needs an earlier object's number, such as a link to a filed issue, takes it from the checkpoint or from the lookup by key, never from memory of a create whose checkpoint may not have committed.

### Every write

The last column names where the lookup reads when an intent has no checkpoint; a write of the *set* form reads its value instead.

| Write | Made by | Form and key | How a repeat is detected |
| --- | --- | --- | --- |
| Status comment, with its attempts table | WorkItem controller | Keyed record; key: the issue | The checkpoint names the comment, which is rewritten only when the rendering differs ([issues.md](issues.md#the-status-comment)); the lookup reads the issue's comments |
| Pull request | WorkItem controller | Keyed create; key: the issue and the attempt whose commit opens it | The App's pull requests from the WorkItem's branch. An open one is the WorkItem's and is updated, not opened again; one closed with this key means the phase function has already sent the item back to the default branch. GitHub also refuses a second open pull request for one head and base |
| Replan issue body | WorkItem controller | Set for `change` and `redo` | Reads back the body and preserves controller metadata. A split leaves the source body untouched |
| Replan or replacement pull request closure and branch deletion | WorkItem controller | Explanation keyed to the triage entry, then close and delete the recorded branch head | Finds the explanation by marker, verifies the pull request closed unmerged and treats an absent ref as done. A lease binds deletion to the recorded head |
| Pull request title, body, draft state | WorkItem controller | Set | Rendered and compared with GitHub's before writing |
| Creating the WorkItem's branch, moving it to an attempt's commit | WorkItem controller | Set | The worker reads the ref first and leaves it if it already holds the commit. After an error or lost response, only the ref read-back determines the outcome ([Pushes and fencing](runner.md#pushes-and-fencing)). The [lease fence](#attempts-and-leases) and [#17](https://github.com/katl-dev/orchestrator/issues/17) govern which commit may move it |
| Pushing or deleting an attempt ref | Runner | Set | Pushing the commit the ref holds changes nothing, and deleting an absent ref is taken as done |
| Review, with its verdict and findings | Review controller | Keyed create, pending, then a set write that submits it; key: the pull request and the reviewer attempt, with the head and plan in the record | The App's reviews of the pull request, pending ones included. Before creating, the App submits earlier attempts' pending reviews unchanged and deletes pending strays. The review, its body and its inline comments are one call, so no partial review exists to find; submitting reads the review's state first |
| Dropped nits | Review controller | Keyed create by pull request and reviewer attempt | The pull request's comments |
| Review check on a head | Review controller | Check run; key: the head and the check's name, in `external_id` | The head's check runs of the App with that name; each one carrying the key is updated |
| Runner gate result on a head, a carried pass included | WorkItem controller | Check run; key: the head and the gate, in `external_id` | The head's check runs of the App with the gate's name; each one carrying the key is updated |
| Evidence of a head | WorkItem controller | Keyed record; key: the pull request and the head | The pull request's comments |
| Plan | WorkItem controller | Keyed create; key: the issue and the Planner attempt | The issue's comments |
| [Intended operator workflow](delivery.md#from-filing-to-delivery) | Filing for an original draft or a match, WorkItem controller for later issue revisions and the pull request | Part of the filed issue or matched draft comment below, otherwise a keyed create per destination and workflow revision | The original filing checkpoint, otherwise the App's comments on that issue or pull request |
| User-facing mark | Filing at creation, WorkItem controller on discovery and on the pull request | Part of the issue create, otherwise set | Check for any configured name before adding the first one. Preserve unrelated labels |
| Architecture reviewer's instance, Debugger's cause | Review and WorkItem controllers | Keyed create; key: the pull request, the attempt and the item's position | The pull request's comments |
| A design issue's proposals; a designer's `settled` answer | WorkItem controller | Keyed create; key: the design issue and the attempt | The design issue's comments ([issues.md](issues.md#design-issues)) |
| Drafts of an attempt | WorkItem controller | Keyed create; key: the issue and the attempt | The issue's comments ([issues.md](issues.md#design-issues)) |
| Filed issue: a follow-up, a planned issue, an architecture `issue`, a triage `task`, `design`, `split` or `replace`, a spike's follow-up, an unknown filed as a spike, a designer's new issue | The controller that carries out the result, through intake | Keyed create; key: the source and the drafting role's draft key, plus the triage grant for replacement parts or the delivering investigation for a spike's follow-up | The App's issues, open and closed, since the earliest grant on the source that could have filed that key ([issues.md](issues.md#filing-an-issue)). After a window of lookups that found nothing, the draft is filed again only once the maintainer releases the hold on the source, or on the issue the pull request works when the source is a merged pull request ([When the window closes](#repeated-github-writes)) |
| A draft posted on the issue intake resolved it to | The same | Keyed create; the key the filed issue would have had | That issue's comments |
| Sub-issue link | Filing | Set | Read the current parent before and after the write. Only a [saved split](issues.md#splitting-a-full-epic) can replace the recorded old parent |
| Epic closing comment | WorkItem controller | Keyed record by epic | Read the epic's comments for the closing marker and update the child list if it changed |
| Blocked-by link | WorkItem controller | Set | Read the complete list before writing and check again on refusal ([relation limits](issues.md#filing-an-issue)) |
| Labels, including `kindling/action-needed`, the labels of a filed issue, a CI gate's label and the queue's state labels; milestone; assignee; removing a retired label | The controller that owns the label | Set | Read first; an absent label removed or a present one added is taken as done |
| An issue's priority | The controller that files the issue or runs the Groomer | Set | The field's value is read first. Filing writes only while it has not yet seen a value on the issue, and the Groomer's change only over a value the App set ([issues.md](issues.md#priority)) |
| The priority label on a pull request | WorkItem controller | Set | The pull request's labels are compared with the issue's priority ([issues.md](issues.md#priority)) |
| Action-needed statement | WorkItem controller | Keyed create; key: the history entry that raised it | The issue's comments, before the label and the `escalated` entry ([issues.md](issues.md#action-needed)) |
| Action-needed pointer on the open pull request | WorkItem controller | Keyed create; key: the pull request and the history entry that raised the hold | The pull request's comments, after the statement and before the labels ([issues.md](issues.md#on-the-pull-request)) |
| Decision or Approval | The controller that asks | Keyed create; key: the issue or pull request, the rule that asks and its cause (a history entry or a head) | Their comments. The Decision's key in the store is this key |
| Answer to a Decision, or its default at the deadline | The controller that asked | Keyed create; key: the Decision's key and the answering attempt, or `default` | The comments the Decision is on. The answer that counts is the store's |
| New body for an open issue, from a designer's result or the Groomer | WorkItem controller | Set, with a marker keyed by the issue, the attempt and the item's position | A body that carries this marker is already written, and the rule that skips an issue changed since the attempt started does not count the App's own edit that carries it |
| Groomer's comment on an issue | The controller that runs the Groomer | Keyed create; key: the issue, the attempt and the item's position | The issue's comments |
| Spike's closing comment | WorkItem controller | Keyed create; key: the spike and the investigation | The spike's comments ([issues.md](issues.md#repeats-and-crashes)) |
| Closing or reopening an issue | WorkItem and Release controllers | Set | Its state is read first |
| Merging a pull request | Merge controller | Set, conditional on the head | The pull request's state is read first, and the merge names the head it may merge, so GitHub refuses a head that moved |
| Closing a milestone | Release controller | Set | Its state is read first, and a version milestone closes only once nothing but its release issue is open in it ([releases.md](releases.md#the-milestones)) |
| Creating a milestone: `next-release`, or a fix release's version milestone | Release controller | Set | Found by its title, which GitHub keeps unique, so a repeated create cannot make a second ([releases.md](releases.md#the-record-on-github)) |
| Renaming `next-release` to its release's version, and a burnt version's milestone to the next | Release controller | Set | The milestone is named by its number and renamed only while its title differs from the version the store records ([releases.md](releases.md#the-record-on-github)) |
| Operations of the target repository's tooling that write, such as a release | Release controller, through the contract of [target-repository.md](target-repository.md) | The tool's own | The contract requires each operation that writes to be safe to repeat, or to report that its effect already exists. The release design adds its rows here when it specifies them |

A notification sent outside GitHub, such as a push to the maintainer's phone, is sent at least once and is not covered here; one on GitHub is the mention in a statement, which is found as the statement is.
