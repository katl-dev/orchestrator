# Control plane

Status: draft · Part of [katl-orchestrator](../north-star.md)

The control plane is the part that runs in Kubernetes: the resources, the store, the controllers that reconcile them, and the lanes that partition scheduling.

## Resources and data model

The orchestrator works with nine resource kinds. None of them is a Kubernetes object: the cluster only hosts the orchestrator and its volume, so disaster recovery follows the cluster's rule that state is either rebuilt from external sources or backed up by the workload itself.

| Resource | Holds | Owned by | Created by |
| --- | --- | --- | --- |
| Lane | Issue selector, concurrency cap, required gates, review rules, worker templates | Maintainer (config) | Config file in the repo |
| WorkItem | One issue: phase, brief, plan link, PR and stack position, attempt count, spend so far, cap | WorkItem controller | Scope controller, when an issue is admitted and ready |
| Attempt | One agent run: role, profile, runner, worktree, session ID, lease, usage, result | Runner, via its lease | Any controller that needs a worker |
| Review | PR head, risk class, reviewer attempt, findings, verdict | Review controller | WorkItem controller, when a PR opens or its head changes |
| Release | Version, branch, cut revision, phase, candidates, blockers, admission log | Release controller | Maintainer approval |
| Decision | A bounded question, its context links, the answer, who answered | Whoever asked | Any controller whose rules do not cover an event |
| Approval | Action (publish, advisory, scope change, budget raise), requester, state | Maintainer | Any controller before an action that needs authority |
| Runner | Machine name, labels, slots, health, held sessions, last heartbeat | Runner controller | The runner registering |
| Budget | Allowance used per account and per separately limited model, spend rate, throttle level, per-PR caps | Budget controller | Orchestrator start |

Every phase change is an event row with a timestamp and the cause. That log replaces the checkpoint files. Dollars per PR is the sum of Attempt usage per WorkItem, which the proposed ledger keeps on each issue ([Recovery after losing the store](#recovery-after-losing-the-store)); which attempts count toward a merged PR is proposed in [budget.md](budget.md#classes-and-charges).

**Where state lives.** Each kind of state sits where it can already be recovered, so the orchestrator's own database holds as little as possible. The table and the recovery claim below state the proposal in [Recovery after losing the store](#recovery-after-losing-the-store), which is not yet agreed; so does its keeping plans and reviews on GitHub, from review findings 2 and 4.

| Class | State | Source of truth | After losing the orchestrator |
| --- | --- | --- | --- |
| Rebuilt from GitHub | WorkItems (issues, labels, milestones, blocked-by links), PRs, reviews, merge state, Lane config in the repo | GitHub and the repo | Full resync from GitHub |
| Rebuilt from runners | Attempts, sessions, worktrees, what is running now, results not yet acknowledged, round reports of open work items | Each runner's `runner.db` and `reports/` | Runners reconnect and report their running units and unacknowledged results; a WorkItem with an open ledger line no runner reports dispatches nothing until its lease grace period has passed |
| Orchestrator only | Event log, budget calibration, measures that no ledger holds | Orchestrator SQLite | Restored from backup; loss costs measures, never work or a limit |
| Written to GitHub as it happens | Decisions and Approvals, plans and reviews, each issue's attempt ledger | GitHub comments and reviews with a machine-readable marker, or labels | Recovered by the resync |

**Storage.** One SQLite file in WAL mode on a ReadWriteOnce volume. The proposal in [deployment.md](deployment.md#store-and-backup) backs it up hourly with volsync and states the restore procedure and the accepted loss window. One replica with the `Recreate` strategy is the single writer, so no leader election is needed. Postgres is only worth it for several writing replicas or heavy usage analytics, and the cache and history tables would move easily.

A lost orchestrator comes back as a fresh pod with an empty database, resyncs from GitHub, takes the runners' reports, and loses only the event log and measures since the last backup. Every limit on work holds where it stood, by the sources in [Recovery after losing the store](#recovery-after-losing-the-store).

## Controllers

Seven controllers each reconcile one resource kind: read the desired and actual state, take at most one step, record it, requeue. Every step is safe to repeat, so a crash or a duplicate event costs a no-op, not a mess.

**Framework.** The orchestrator is written in Go. controller-runtime needs an API server and CRDs, so it is not used. The controllers use `k8s.io/client-go/util/workqueue` on its own: typed queues that deduplicate keys and requeue with rate limits. Around it sits a small reconcile framework: writes to the database, GitHub webhooks and runner events push keys; a periodic resync pushes every key; workers reconcile one key at a time. A webhook receiver turns GitHub events into requeues, and resyncs read through a cache so they stay inside GitHub's rate limits.

The `controlplane` package implements the local store and worker loop. Each resource table holds a keyed snapshot with a revision, a phase and resource-specific JSON. A write checks the revision and commits the snapshot, any step checkpoint and any phase event in one transaction. A phase event records the old phase, the new phase, the cause and the time. A checkpoint is scoped to a resource and a step ID that the controller derives from the inputs to the step. A controller checks the checkpoint before acting and uses the destination's repeat detection for an external write whose result may have been lost before the checkpoint committed.

After a commit, the store enqueues the changed key for controllers of that kind. Webhook and runner event handlers use the same enqueue entry point once they identify the affected key. The worker scans the store on startup and periodically thereafter, which also covers a restart between commit and enqueue. Pending notifications for the same key coalesce. A notification that arrives during reconciliation keeps the key eligible for another pass. Each pass reads the current state.

| Controller | Watches | Steps it takes | Calls a model when |
| --- | --- | --- | --- |
| Scope | Milestones, issue labels, Lane config | Admits issues as WorkItems once their GitHub blocked-by links have merged, P0s first, then plan order; applies the admission rule after a cut | A finding may or may not fit the admission rule (Decision) |
| WorkItem | WorkItems, PRs, gate results, queue state | Requests a plan, starts an implementer, resumes it for fix rounds, enqueues, closes on merge | Planning, implementing, debugging; a third fix round (Decision) |
| Review | PR heads, risk labels, review results | Classifies risk by paths and labels, starts the reviewer, routes blockers to the PR owner, files follow-ups | Risky code review, brief review, re-check of a new head |
| Merge | Merge-ready PRs, queue state | Enqueues, submits stacks and applies pull-request state labels through the `queue` package ([issues.md](issues.md#moving-katl-queue)); watches ejections | Never; an ejection goes back to the WorkItem controller |
| Release | Release resources, release runs | Runs the release state machine: cut checks, journeys, qualify, candidate, final, milestone close | Qualifying a candidate, release notes check, impact of a defect on cluster operators (Decision) |
| Runner | Runner heartbeats, leases | Marks runners healthy or lost, expires leases, reschedules attempts | Never |
| Budget | Attempt usage, plan usage readings | Sets the throttle level, enforces per-PR caps, opens a budget Approval when a cap is hit | Never |

Three rules apply to every controller:

1. Waiting is free. A controller that waits for CI, the queue or a runner requeues itself; no model sits idle.
2. Wake a model only for a decision or a job. Progress is written to the event log; nothing is relayed.
3. When no rule matches, ask a Decision with a default action and a deadline. If the deadline passes, take the default or escalate to an Approval, as the rule says.

## Lanes

Team A and Team B become lanes: scheduling partitions defined in config, with no agent behind them. Moving an issue between lanes is a label change.

| Setting | Lane A: release and extension publishing | Lane B: extension nodes, CI and tooling |
| --- | --- | --- |
| Selects | Issues labelled `lane/a`, release blockers | Issues labelled `lane/b` |
| Concurrent WorkItems | 2 | 3 |
| Required gates | Fast checks, unit, VM journeys | Fast checks, unit; VM journeys when paths touch nodes |
| Runner labels | `kvm`, `mkosi` | `kvm` for VM journeys |
| Release controller may claim | Yes | No |
| Default implementer role | Planned implementer | Planned implementer; mechanical implementer for mechanical steps |

Lanes never interrupt work: a running task always finishes, and the next task a lane starts is a P0 if one is ready, otherwise the next ready task from the plan. The caps above are starting values to tune against dollars per PR. The Budget controller can lower them all at once when the weekly limit runs ahead of the week.

A lane names roles, never models: the profiles behind each role are set once, in the configuration that binds each role to its list ([roles.md](roles.md#profiles)). A harness is a runner label derived from the adapters a runner has signed in, so a lane does not select it.

## Failure handling

Every step is idempotent and keyed, so the orchestrator can crash, restart or replay events at any point.

| Failure | Handling |
| --- | --- |
| Orchestrator pod restarts | Rebuilds from SQLite if it survived, otherwise from an empty database resynced from GitHub, with counters, leases and spend read from the ledgers under the proposed recovery design; runners re-register their running attempts within a grace period, so nothing restarts |
| Runner sleeps or goes offline | After a grace period set by priority, the attempt is rescheduled from the last push and last round's report; a runner that returns first resumes its own session |
| Worker crashes or times out | Attempt marked failed; WorkItem retries once, then starts a debugger |
| Duplicate GitHub event | Ignored: steps carry an idempotency key (WorkItem, phase, PR head) |
| PR ejected from the queue | Merge controller hands it back to the WorkItem controller with the reason |
| Worker reaches a turn or attempt limit | Handover with the work kept, then a fresh session, a stronger profile or triage, per the WorkItem rules ([delivery.md](delivery.md#handing-over)) |
| No rule matches an event | Decision with a default and a deadline |

## Recovery after losing the store

Status of this section: proposed. It depends on review findings [2](#2-outbound-side-effects-are-not-idempotent-as-described) and [4](#4-rewriting-review-findings-in-place-destroys-the-review-history), which keep plans and reviews on GitHub as the App's marked comments and reviews, and it amends how both resolve a repeat.

**Requirement.** Losing the store costs measures and never a limit on work. Whether the control plane comes back from an empty database or from a backup of any age, the attempt limits, the debugger escalation, the review rounds before a plan, the per-PR spend cap, each pool's pacing and the lease fence hold where they stood. A result is applied once and only while its lease is current, and a maintainer's decision stays made.

A field that a controller decides from therefore lives where principle 5 puts work. It is derived from GitHub by a stated function, written to GitHub before anything depends on it, or kept by the runner that produced it until GitHub holds it. The store may cache any of these, but no controller acts on a cached value that its source would not give, and the store is the source only of what feeds a measure.

| Considered | Outcome |
| --- | --- |
| Keep the counters in the store, replicated by Litestream or held by CloudNativePG | Rejected as the source. A limit would then last only as long as the backup, and a restore from a backup minutes old already lets an item spend past its cap or apply a result whose lease was superseded. With this design, the store's backup ([deployment.md](deployment.md#store-and-backup)) decides only how many measures a loss costs. |
| Rebuild the counters from the results runners keep | Rejected as the source. A runner that is asleep or gone when the store comes back takes its attempts out of every sum, and runners release reports when a work item closes, so a week's usage cannot be summed from them. Used for the gap between an attempt ending and GitHub recording it. |
| Count what GitHub already holds: reviews, plan comments, attempt refs | Rejected as the source. A failed attempt may leave nothing, a lease leaves nothing, spend leaves nothing, and the Re-checker's verdict is posted nowhere. |
| Labels such as `attempts/3` | Rejected. Any account with triage rights changes them, and they cannot carry usage. |
| A ledger on each issue, written by the App, with a line for every lease from the moment it is granted | Chosen for attempts, leases, verdicts and usage. |

### The ledger

The App keeps a ledger on each issue it works on: one line per attempt charged to the issue. A line holds the attempt's ID, its generation, role and profile, the head it worked on, the commit it pushed if any, its state and outcome, its verdict if the role returns one, the times it was granted and ended on the control plane's clock, and its tokens by kind. The profile names the harness, model and effort, so the line says what ran and how much it read and wrote, and never a price. The record is the comment's marker and the visible table is rendered from it, so the maintainer reads on the issue what each attempt used. The target repository is public, so the ledger also holds no text from a result, no prompt and no runner name.

**Spend is priced when it is read.** A sum of spend prices each line's tokens from the model table in [agent-layer.md](agent-layer.md#configuration), which stays the one place prices live. A change to a price therefore reprices earlier lines too, which moves an item's spend against its cap and a pool's list-price proxy, and which the weekly calibration absorbs.

**A line is written before its lease is granted.** The control plane writes the line in state `open`, with a generation one more than the highest in the item's ledger, and only then grants the lease in a sync answer. No attempt runs without a line, and the generation needs no store to stay increasing. When a lease expires the line becomes `expired`, which counts as a failed attempt. When a result arrives the line becomes `ended`, with the outcome, verdict and usage the result reports, replacing an `open` or `expired` line.

**The ledger is the lease fence.** A result that moves the pull request's branch is applied only while its line is the item's latest among the roles that write the branch. A later grant therefore fences an earlier lease whether or not the store remembers it, and a superseded result is recorded for its usage, acknowledged and not applied; its commit stays on its attempt ref as the salvage copy. The fencing rule's other half, where a runner pushes, is [#17](https://github.com/katl-dev/orchestrator/issues/17)'s.

**Writes repeat safely and never interleave.** A line is keyed by its attempt ID and moves only forward, from `open` to `expired` to `ended`, and a write keeps the more advanced state of each line, so a repeated or late write is a no-op. Every ledger write goes through one ledger writer keyed by issue, which the work queue hands to one worker at a time. Controllers hand it lines and requeue until it reports them written. Each write reads the issue's ledger from GitHub rather than the resync cache, merges, and is confirmed from the body GitHub returns. When one ledger comment nears GitHub's limit for a body, the writer starts another, and the ledger is the union of the App's ledger comments on the issue, so a duplicate comment left by a repeat is also harmless.

**Who may change it.** The ledger is read as the App's only while the App is the last editor of each of its comments, the rule for admitted text in [delivery.md](delivery.md#what-a-model-may-read). This needs the last editor of a comment, which [#65](https://github.com/katl-dev/orchestrator/issues/65) must establish along with the editors of an issue's title and body; until then the rule fails closed, as admission already does. Only an account with write access to the repository can edit or delete the App's comment, so a change to the ledger is the maintainer's to resolve. A ledger comment someone else edited holds its item, which starts no further attempt, notifies the maintainer, and still counts toward the pool sums as it reads. The maintainer resets an item's counters through the API, and the writer records the reset as a line; counters count from the latest reset, and the pool sums ignore it.

**What each line is charged to.** Every attempt is charged to the issues it served, and an attempt on a pull request to its WorkItem's issue. A batched ask is charged to each of its items in an equal share. An attempt that serves no issue, which today is the Release controller's until [#64](https://github.com/katl-dev/orchestrator/issues/64) gives a release its record on GitHub, is charged to one issue the App opens for the purpose and keeps closed.

### Amendments from the budget measures

Status: proposed with [budget.md](budget.md#measures), which defines the measures and needs the ledger to say a little more than the paragraphs above give it. Where the two differ, these amendments are the later proposal.

- **A line also holds** the lane its issue was in at the grant, the number of issues the attempt is shared between and which of them is primary, the sequence of the usage it holds and whether that usage is final, and its cache-write tokens by retention ([budget.md](budget.md#records)).
- **A fourth state, `settled`.** A line moves from `open` to `expired` to `ended` to `settled`, and `settled` records whether the result was `applied` or `fenced`. The writer sets `fenced` as soon as it finds the result superseded, and `applied` as the last GitHub write before the acknowledgement. `ended` alone therefore means that a result arrived and its effects are not confirmed, which a crash can leave behind, and the replay that completes them moves the line forward. A result for a `settled` line is acknowledged and never applied.
- **Dispatch waits for an unsettled line as it does for an open one.** The phase projection's rule 4 already holds an item while a runner reports an unacknowledged result. After a store loss with that runner asleep, the `ended` line is the only sign of it, so the item starts nothing until the runner reports the result or the item's lease grace period has passed, when the writer settles the line as `fenced`. Without this, a new attempt could be granted and the old result then be replayed onto a ledger that had called it current.
- **Usage reaches the line while it is open.** The writer records the latest usage snapshot on the `open` line, with its sequence. Between two versions of a line in the same state the higher sequence supplies the tokens, whole. Spend against a cap and a pool is read from lines alone, so no limit rests on usage a store loss could take back, and a line that expires keeps the usage it holds ([budget.md](budget.md#reporting-contract)).
- **A batched attempt has a primary line**, on the lowest-numbered issue it is charged to. The writer moves it first, and the attempt's other lines copy its end time from GitHub. Each line holds the attempt's whole tokens and the number of issues sharing them: an item's spend takes its share, and a pool's sum reads primary lines only, so it counts the attempt once.
- **A rebuild also reads by issue.** The listing of comments updated since a window began finds the lines that ended in it. Attributing a merged PR's cost needs its issue's whole ledger and the issue's earlier merges, whatever their age ([budget.md](budget.md#after-losing-the-store)).

### Results and repeats

**Acknowledgement is the commit point.** A runner keeps an ended attempt's result and reports it in every sync until the control plane acknowledges it ([deployment.md](deployment.md#transport-and-routes)). The control plane acknowledges a result only after its line is `ended` and, if the result is current, after every GitHub write it causes is made. A store lost before then hears the result again and repeats those writes, so a result is neither lost between the runner and GitHub nor applied twice.

**A repeated create finds its marker without the store.** Findings 2 and 4 resolve a repeated create from an intent written to the store, which a loss takes with it. So every create a result causes, such as a follow-up issue or a review, first looks for its marker among the objects the App created since the attempt's line was granted, a time the ledger keeps. The store's intent then only saves that lookup when the store survives.

**Dispatch waits only for open lines.** A runner that is asleep when the store comes back would make its item look idle, but its line is `open`. After a start, an item with an `open` line that no runner has reported starts nothing until that item's lease grace period has passed since the start, and the line then becomes `expired`. An item with no `open` line dispatches at once, so a routine restart delays only items whose runner is away.

### Phase is a projection

One pure function computes a WorkItem's phase from GitHub, the ledger and the runners' reports. The store may cache its value, and no controller acts on a phase the function would not give. It orders events by the ledger's generations and by the heads that plans and reviews name, never by comparing clocks.

The **review in force** for a head is the App's latest review of it, or of an earlier head that the latest Re-checker line for this head says holds. A **current plan** is the latest plan, when the head it names is still the pull request's head, or when it names none and no pull request exists.

The first rule that holds gives the phase:

1. The issue is closed: done.
2. Its latest pull request merged: done, unless the issue was reopened after the merge, which makes it ready again from the default branch.
3. Its latest pull request was closed without merging and the issue is open: ready again from the default branch.
4. The ledger has an `open` line, or a runner reports a result for the item not yet acknowledged: that attempt's role is at work.
5. A Decision or Approval on the issue or pull request is unanswered: waiting for the answer.
6. The target repository's queue reports the pull request: queued.
7. No pull request, no plan in force, and the issue was not drafted by the Designer: to plan. A plan is in force once posted ([delivery.md](delivery.md#delivery-loop)).
8. The review in force has the `design` verdict, or reviewer lines asking for changes since the latest Planner line reach the lane's limit: stopped, to triage.
9. The review in force asks for changes, or a required check failed on the head that no Journey judge line for the head calls a flake or the environment: to fix.
10. The review in force approves and the head's required checks passed: ready to merge.
11. A pull request exists: waiting for its checks or its review.
12. Otherwise: ready, to plan or to implement by the item's risk class.

The phase says what kind of step is next, and the ledger and configuration say which: whether "to fix" starts the implementer again, a debugger or the debugger's next profile. Because every attempt has a line from its grant and a result is acknowledged only once GitHub shows its effects, no step's effect is invisible to the function.

### Fields and their sources

**WorkItem fields.**

| Field | Source after loss | How |
| --- | --- | --- |
| Admission, lane and order | GitHub | The Scope controller's admission rule over the issue, its labels, milestone and blocked-by links |
| Phase | GitHub, ledger and runners | The projection above |
| Brief | Rendered at each dispatch | From admitted text, the plan and the hand-back; never read back as state |
| Plan and its review | GitHub | The App's plan comment, which names the head it was made from, and the plan review comments on the issue |
| Pull request, head and stack position | GitHub | The pull request whose head branch is the WorkItem's branch name; its base branch gives the stack position |
| Review in force, reviewer's profile | GitHub and ledger | As defined above; the review's marker names the reviewer attempt, and that attempt's line names the profile |
| Verdicts posted nowhere: Re-checker, Journey judge | Ledger | The line's verdict, with the head it judged |
| Profile that wrote the head | Ledger | The line whose commit is the head |
| Reviews asking for changes since the last plan | Ledger | Reviewer lines with that verdict and a generation above the latest Planner line's |
| Attempts by role and outcome, failed fixes, Planner attempts | Ledger | Lines counted by role and outcome since the latest reset, and since the line the rule counts from |
| Spend so far | Ledger and configuration | The item's lines since the latest reset, priced from the model table |
| Spend cap | Configuration and GitHub | The lane's cap for the item's risk class, raised by budget Approvals answered on the issue |
| Open Decision or Approval | GitHub | Its marked comment and the answer to it |
| Lease and its generation | Ledger and runners | The `open` line, and the runner's report of it in its next sync |
| Result not yet acknowledged | Runner | Reported in every sync until acknowledged |
| Hand-back and round reports | Runner | Kept until the item closes and every result is acknowledged ([runner.md](runner.md#disk-lifecycle)). The control plane asks every runner for the files of an attempt it lacks, and the one holding them uploads them again under the same key. If that runner is gone, the next attempt starts from the pull request and the ledger, as after losing a runner. |

**Budget fields.**

| Field | Source after loss | How |
| --- | --- | --- |
| Usage of each pool, and of each model with its own limit, in the current window | Ledgers | The lines that ended inside the window, found by listing the repository's issue comments updated since the window began. A ledger written in the window was updated in it, so the listing misses none. Where a runner can read plan usage from a harness ([#3](https://github.com/katl-dev/orchestrator/issues/3)), that reading replaces the sum. |
| Spend rate | Ledgers | The same lines over a trailing period |
| Throttle level | Derived | Recomputed from usage against the pacing target |
| Per-PR caps | Configuration and GitHub | As the WorkItem's spend cap |
| Pools, allowances and resets | Configuration | Read at start |
| Calibration of the list-price proxy | Store only | Until the next plan usage reading after a loss, the proxy runs uncalibrated |

**The maintainer's writes.** A write the maintainer makes through the API takes effect only once it is on GitHub or in configuration, so a store loss cannot undo it. An answer, a scope change, a lane move, a cap raise and a counter reset each have a GitHub form. Pausing a lane has none, and [#64](https://github.com/katl-dev/orchestrator/issues/64), which settles how the maintainer steers, gives it one.

**What the store alone holds.** The event log, the calibration and the measures no ledger holds, such as compactions per attempt, the startup and reload tokens of [budget.md](budget.md#startup-and-reload-tokens) and check wait. Losing them since the last backup costs measures, which is all the backup must protect.

## Open questions

- Risk classification: are paths and labels enough to mark boot, disk, update, security and trust changes, or does the Planner mark risk in the plan?
- Slot counts: is 4 `agent` slots across runners enough for the three launch tracks, given a P0 waits for the next free slot?
- Batch window for asks: 10 to 15 minutes, or shorter while a release is in flight?

## Review findings

Each finding is a problem found in review, followed by a proposed resolution. Unless a finding says otherwise, its proposal is not yet agreed and is not reflected in the text above.

### 1. A resync from GitHub does not restore a WorkItem

A WorkItem holds its phase, attempt count, spend so far and cap, and none of those is on GitHub. After the store is lost, the round limit, the debugger escalation and the per-PR spend cap all restart from zero, so the protections against a runaway item disappear in exactly the case the recovery story covers. Usage since the last backup is lost with them, and the Budget controller paces from it.

**Taken up** in [Recovery after losing the store](#recovery-after-losing-the-store), which is part of the text above and is itself proposed. It keeps this finding's projection, ledger and acknowledgement, and adds a ledger line from each lease's grant that serves as the lease fence, a single ledger writer, the source of every WorkItem and Budget field, and the rule for the maintainer's writes.

### 2. Outbound side effects are not idempotent as described

The idempotency key (WorkItem, phase, PR head) deduplicates inbound events. Opening a PR, posting findings and filing a follow-up issue are not repeatable, and a crash between the GitHub call and the store write repeats them.

**Proposed.** Give every outbound write a form that is a no-op when repeated, by kind:

| Write | How a repeat is harmless |
| --- | --- |
| Labels, milestone, assignee | Already set semantics |
| Pull request | The branch name is a function of the WorkItem, and GitHub allows one open PR per head and base, so create becomes find-or-create by branch |
| Status, findings, evidence, ledger | One comment per kind per issue or PR, found by its marker and rewritten in place, never appended |
| Follow-up issue | The draft first passes intake, which may resolve it to an existing issue ([issues.md](issues.md#filing-an-issue)). The body of a filed issue carries a marker holding a key derived from the WorkItem and the finding. The intent is written to the store before the call; on restart, an intent without a recorded result is resolved by listing the issues the App created since then, open or closed, and matching the key. Without the store, the lookup runs from the attempt's grant in the ledger ([Recovery after losing the store](#results-and-repeats)) |

A marker is trusted only in an object the App itself authored, so nobody else can forge one and no signature is needed.

### 3. The controllers name katl's own tools

The gates and the journey tooling live in `katl-dev/katl`, and this code now lives in another repository. `katl-queue` lived there too when this finding was written; it moves here ([issues.md](issues.md#moving-katl-queue)).

**Proposed.** The target repository provides one configuration file beside the Lane config that maps each operation the orchestrator needs to a command: prepare, refresh, context, the quiet focused check an agent runs inside its turn, check, gate and the journey steps. Enqueueing and queue status are not in it, because the queue is the orchestrator's own. The file also carries the repository's intake configuration: its issue kinds, which of them are bugs, and the section a draft must contain. The orchestrator defines the contract for each (arguments in, a JSON document out against a schema it owns, for example a check report of status and capped failures with file and line) and knows nothing about Go or mkosi. Commands are always run from the trusted checkout of the default branch, so a PR cannot change what the runner executes outside the sandbox. katl fulfils the contract with thin wrappers over the tools it has.

### 4. Rewriting review findings in place destroys the review history

Proposal 2 keeps findings in one comment per PR, rewritten in place, so each review replaces the last. Kindling did this, and on [issue #9](https://github.com/katl-dev/orchestrator/issues/9) the earlier reviews of [PR #59](https://github.com/katl-dev/orchestrator/pull/59) survived only in local stream files. Neither the maintainer nor a later reviewer or Architect could see what earlier rounds had found and accepted, which the convergence rules of [delivery.md](delivery.md#review-findings) finding 4 depend on.

**Proposed.** Amend proposal 2's findings row: the Review controller submits each review as a GitHub pull request review from the App, on the commit it reviewed, with REQUEST_CHANGES or APPROVE as the verdict and each finding as an inline comment where its line is in the diff, or in the review body where it is not. Because the App, not the maintainer, authored the PR's reviews, GitHub accepts both verdicts, which it refuses on a user's own pull request, and branch protection can require them. The latest review of the head is the one in force, and a review of an older head is dismissed when the head changes. A review's body carries a marker with a key derived from the WorkItem, the head and the reviewer attempt; the intent is written to the store before the call, and on restart an intent without a recorded result is resolved by listing the App's reviews of that commit and matching the key, as for follow-up issues. Plans and plan reviews are kept the same way, one marked comment each on the issue. Kindling keeps one comment per review and plan instead, because it acts as the maintainer and could only submit comment-only reviews ([kindling/README.md](../../kindling/README.md)).

### 5. A worker's question goes to the maintainer even when the orchestrator can answer it

The failure table sends an attempt limit to a hand-back, a stronger model or an Approval, and says nothing of a worker that ends `blocked` with a question. On [issue #70](https://github.com/katl-dev/orchestrator/issues/70) kindling's implementer asked whether the next attempt could have the gRPC modules preloaded. Nothing but the orchestrator's own environment blocked the issue, yet it was labelled stuck, and the only record of why was a truncated line in the ledger.

**Proposed.** [issues.md](issues.md) settles it, and three parts of it bear on the control plane.

- *A stop is typed.* A worker that cannot continue returns a need: `environment`, which the runner resolves inside the delivery job by reloading the environment; `handover`, from a worker whose own loop does not converge, which leads by rule to a fresh session, a stronger profile or triage, with its work kept ([delivery.md](delivery.md#handing-over)); `maintainer`, which goes to the maintainer with no model in between; or `prerequisite` or `design`, which go with a spent attempt limit to a triage Decision. The Decision reads why the WorkItem stopped, with its last check report and review, and returns one answer from a fixed set: retry, wait for a named open issue, open a task, open a design issue, or ask the maintainer.
- *The WorkItem controller carries the answer out.* It files the issue through intake with a marker keyed by the WorkItem and the Decision, and records the blocked-by link after checking that it closes no cycle. The WorkItem waits while a blocker is open, and a closed blocker grants a small fixed number of further attempts, never a fresh allowance. The Decision has no authority of its own, an issue triage filed is not triaged itself, and a WorkItem is triaged a bounded number of times. A design issue that blocks admitted work is admitted with it and written by the Designer.
- *A spike is a WorkItem that closes after its report merges.* The Investigator's report is delivered like a change, but its pull request does not close the spike. The WorkItem controller then files the report's follow-ups through intake, links the spike's dependants to them, verifies the links and closes the spike last, so that no dependant is admitted early; each step finds its earlier effect before it acts ([issues.md](issues.md#spikes)). A spike that blocks admitted work is admitted with it, as a design issue is.
- *One label means the maintainer must act.* The phase function of proposal 1 derives the states defined there. `kindling/action-needed` is the one label that is state: the control plane sets it when an Approval is opened or a Decision escalates, posts the complete statement as a new comment, and does nothing more with the issue until the maintainer removes the label, which only they do. What an issue waits for otherwise is shown in one status comment projected from the derived state.
