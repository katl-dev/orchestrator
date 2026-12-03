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

Every phase change is an event row with a timestamp and the cause. That log replaces the checkpoint files and gives dollars per PR by summing Attempt usage per WorkItem.

**Where state lives.** Each kind of state sits where it can already be recovered, so the orchestrator's own database holds as little as possible.

| Class | State | Source of truth | After losing the orchestrator |
| --- | --- | --- | --- |
| Rebuilt from GitHub | WorkItems (issues, labels, milestones, blocked-by links), PRs, reviews, merge state, Lane config in the repo | GitHub and the repo | Full resync from GitHub |
| Rebuilt from runners | Attempts, sessions, worktrees, what is running now | Each runner's `runner.db` | Runners reconnect and report their running units; the orchestrator waits a grace period before expiring any lease |
| Orchestrator only | Usage history, event log, budget calibration, per-round reports | Orchestrator SQLite | Restored from backup; loss costs metrics, not work |
| Written to GitHub as it happens | Decisions and Approvals | GitHub comments with a machine-readable marker, or labels | Recovered by the resync |

**Storage.** One SQLite file in WAL mode on a ReadWriteOnce volume, backed up by Litestream to object storage or by volsync snapshots. One replica with the `Recreate` strategy is the single writer, so no leader election is needed. Postgres is only worth it for several writing replicas or heavy usage analytics, and the cache and history tables would move easily.

A lost orchestrator comes back as a fresh pod with an empty database, resyncs from GitHub, takes the runners' reports, and loses only usage history since the last backup.

## Controllers

Seven controllers each reconcile one resource kind: read the desired and actual state, take at most one step, record it, requeue. Every step is safe to repeat, so a crash or a duplicate event costs a no-op, not a mess.

**Framework.** The orchestrator is written in Go. controller-runtime needs an API server and CRDs, so it is not used. The controllers use `k8s.io/client-go/util/workqueue` on its own: typed queues that deduplicate keys and requeue with rate limits. Around it sits a small reconcile framework: writes to the database, GitHub webhooks and runner events push keys; a periodic resync pushes every key; workers reconcile one key at a time. A webhook receiver turns GitHub events into requeues, and resyncs read through a cache so they stay inside GitHub's rate limits.

| Controller | Watches | Steps it takes | Calls a model when |
| --- | --- | --- | --- |
| Scope | Milestones, issue labels, Lane config | Admits issues as WorkItems once their GitHub blocked-by links have merged, P0s first, then plan order; applies the admission rule after a cut | A finding may or may not fit the admission rule (Decision) |
| WorkItem | WorkItems, PRs, gate results, queue state | Requests a plan, starts an implementer, resumes it for fix rounds, enqueues, closes on merge | Planning, implementing, debugging; a third fix round (Decision) |
| Review | PR heads, risk labels, review results | Classifies risk by paths and labels, starts the reviewer, routes blockers to the PR owner, files follow-ups | Risky code review, brief review, re-check of a new head |
| Merge | Merge-ready PRs, `katl-queue` status | Calls `katl-queue` to enqueue, submit stacks, apply labels; watches ejections | Never; an ejection goes back to the WorkItem controller |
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

A lane names roles, never models: the profile behind each role is set once in the role templates ([roles.md](roles.md)). A harness is a runner label derived from the adapters a runner has signed in, so a lane does not select it.

## Failure handling

Every step is idempotent and keyed, so the orchestrator can crash, restart or replay events at any point.

| Failure | Handling |
| --- | --- |
| Orchestrator pod restarts | Rebuilds from SQLite if it survived, otherwise from an empty database resynced from GitHub; runners re-register their running attempts within a grace period, so nothing restarts |
| Runner sleeps or goes offline | After a grace period set by priority, the attempt is rescheduled from the last push and last round's report; a runner that returns first resumes its own session |
| Worker crashes or times out | Attempt marked failed; WorkItem retries once, then starts a debugger |
| Duplicate GitHub event | Ignored: steps carry an idempotency key (WorkItem, phase, PR head) |
| PR ejected from the queue | Merge controller hands it back to the WorkItem controller with the reason |
| Worker reaches an attempt limit | Hand-back, then a fresh attempt, a stronger model or an Approval, per the WorkItem rules |
| No rule matches an event | Decision with a default and a deadline |

## Open questions

- Risk classification: are paths and labels enough to mark boot, disk, update, security and trust changes, or does the Architect mark risk in the plan?
- Slot counts: is 4 `agent` slots across runners enough for the three launch tracks, given a P0 waits for the next free slot?
- Batch window for asks: 10 to 15 minutes, or shorter while a release is in flight?

## Review findings

Each finding is a problem found in review, followed by a proposed resolution. The proposals are not yet agreed and are not reflected in the text above.

### 1. A resync from GitHub does not restore a WorkItem

A WorkItem holds its phase, attempt count, spend so far and cap, and none of those is on GitHub. After the store is lost, the round limit, the debugger escalation and the per-PR spend cap all restart from zero, so the protections against a runaway item disappear in exactly the case the recovery story covers. Usage since the last backup is lost with them, and the Budget controller paces from it.

**Proposed.** Make both kinds of state derivable, so that the store is a cache of them.

- *Phase is a projection.* It is computed by one pure function from what GitHub already holds: the issue's state and labels, the linked PR and its head, the review verdict and the queue label. The store may cache the result, but no controller reads a phase that the function would not produce.
- *Counters come from a ledger on the issue.* The orchestrator keeps one comment on each admitted issue and rewrites it when an attempt ends: one line per attempt with its role, profile, outcome and token usage. Attempt count, rounds, spend and the week's usage are sums over ledgers, so a resync restores them, and the maintainer can read what an issue cost on the issue.
- *Runners cover the gap.* A runner keeps an attempt's result until the orchestrator acknowledges that the ledger holds it, and reports unacknowledged results when it reconnects.

What then remains only in the store is the event log's detail and the budget calibration, for which "loss costs metrics, not work" is true.

### 2. Outbound side effects are not idempotent as described

The idempotency key (WorkItem, phase, PR head) deduplicates inbound events. Opening a PR, posting findings and filing a follow-up issue are not repeatable, and a crash between the GitHub call and the store write repeats them.

**Proposed.** Give every outbound write a form that is a no-op when repeated, by kind:

| Write | How a repeat is harmless |
| --- | --- |
| Labels, milestone, assignee | Already set semantics |
| Pull request | The branch name is a function of the WorkItem, and GitHub allows one open PR per head and base, so create becomes find-or-create by branch |
| Status, findings, evidence, ledger | One comment per kind per issue or PR, found by its marker and rewritten in place, never appended |
| Follow-up issue | The body carries a marker holding a key derived from the WorkItem and the finding. The intent is written to the store before the call; on restart, an intent without a recorded result is resolved by listing the issues the App created since then and matching the key |

A marker is trusted only in an object the App itself authored, so nobody else can forge one and no signature is needed.

### 3. The controllers name katl's own tools

`katl-queue`, the gates and the journey tooling live in `katl-dev/katl`, and this code now lives in another repository.

**Proposed.** The target repository provides one configuration file beside the Lane config that maps each operation the orchestrator needs to a command: prepare, context, check, gate, enqueue, queue status, and the journey steps. The orchestrator defines the contract for each (arguments in, a JSON document out against a schema it owns, for example a check report of status and capped failures with file and line) and knows nothing about Go or mkosi. Commands are always run from the trusted checkout of the default branch, so a PR cannot change what the runner executes outside the sandbox. katl fulfils the contract with thin wrappers over the tools it has.

### 4. Rewriting review findings in place destroys the review history

Proposal 2 keeps findings in one comment per PR, rewritten in place, so each review replaces the last. Kindling did this, and on [issue #9](https://github.com/katl-dev/orchestrator/issues/9) the earlier reviews of [PR #59](https://github.com/katl-dev/orchestrator/pull/59) survived only in local stream files. Neither the maintainer nor a later reviewer or Architect could see what earlier rounds had found and accepted, which the convergence rules of [delivery.md](delivery.md#review-findings) finding 4 depend on.

**Proposed.** Amend proposal 2's findings row: the Review controller submits each review as a GitHub pull request review from the App, on the commit it reviewed, with REQUEST_CHANGES or APPROVE as the verdict and each finding as an inline comment where its line is in the diff, or in the review body where it is not. Because the App, not the maintainer, authored the PR's reviews, GitHub accepts both verdicts, which it refuses on a user's own pull request, and branch protection can require them. The latest review of the head is the one in force, and a review of an older head is dismissed when the head changes. A review's body carries a marker with a key derived from the WorkItem, the head and the reviewer attempt; the intent is written to the store before the call, and on restart an intent without a recorded result is resolved by listing the App's reviews of that commit and matching the key, as for follow-up issues. Plans and plan reviews are kept the same way, one marked comment each on the issue. Kindling keeps one comment per review and plan instead, because it acts as the maintainer and could only submit comment-only reviews ([kindling/README.md](../../kindling/README.md)).
