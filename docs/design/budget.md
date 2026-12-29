# Budget and caching

Status: draft · Part of [seter](../north-star.md)

The binding limit for an account is its plan allowance, shared by every runner signed in to it. Each harness account is a **pool** with its own limits and resets ([Pools](#pools)): one Claude account on the Ultra plan, whose weekly allowance has a separate limit for Fable, and one ChatGPT Pro account for Codex. So the Budget controller is global and paces each pool's week, not the hour.

**Inputs.** Usage from every Attempt result (input, output, cache reads, cache writes by retention, model; [Cache writes by retention](#cache-writes-by-retention) defines the split), priced at list as a proxy, and the plan usage a harness reports to runners where it is available ([Plan usage](#plan-usage)). Each attempt's usage is recorded on its attempt in the store and priced at the rates in force at its grant, and the controller sums it from there ([control-plane.md](control-plane.md#limits-and-spend)). Anthropic does not publish how plan usage weights models or caching, so the controller calibrates the proxy against the real bars: from each plan usage reading where a harness gives one, and by a weekly manual reading where none does.

**Pacing.** Target: each paced limit of each pool, the whole account's and any separate model limit inside it, reaches about 90% at its reset ([Pace and headroom](#pace-and-headroom)). When limits run ahead, the controller steps down in this order, which [Step-down across pools](#step-down-across-pools) applies across pools:

1. Proposed: move a role to the next profile in its list whose pool is on pace for that profile's model ([roles.md](roles.md#profiles)). A role with the family preference steps first to a profile of another family that is on pace. If none is, it steps to a profile of the author's family that is on pace, and failing that to the first entry that is ahead but not spent. If every entry is spent, the role waits ([roles.md](roles.md#reading-a-list)).
2. Lower the cap on work in flight ([control-plane.md](control-plane.md#the-work-order)).
3. Move brief reviews and re-checks to their cheaper profiles; keep the strongest reviewer for risky code review.
4. Hold new unplanned work; finish work already in flight.
5. Hold all new work on a spent pool until its limit resets; work in flight finishes. A role with an entry on another pool that is not spent moves there by step 1, so the fleet stops only when every pool its roles reach is spent. Waiting costs nothing, and nobody is asked: a pool's limits are what the vendor sets and the maintainer configures ([releases.md](releases.md#bounds)).

**Per-PR caps.** A worker stops at its attempt limits. Across attempts and pull requests the [issue ceiling](#the-issue-ceiling) stops ordinary work at the same scope. The item's spend cap also bounds the cost of resolving that stop.

**Caching by design.**

- No model waits. Controllers wait; workers end or are resumed.
- Shared instructions first, the per-job brief last; one fixed folder per harness and role on each runner.
- Same-role attempts placed on the same runner close together when possible.
- Profile fixed per attempt, never switched inside a session.
- Cache behaviour specific to a harness is recorded with its adapter ([agent-layer.md](agent-layer.md#harness-notes)).

**Measure.** The orchestrator reports dollars per merged PR by role, cache read to write ratio per role, and compactions per attempt. The inner loop is judged by dollars per merged PR together with the first-check pass rate, rounds per PR and fresh starts per PR, and the architectural review by its share of spend and the fix rounds it causes ([delivery.md](delivery.md#the-inner-loop)). It also reports overhead, the part that is not useful work: startup tokens, reload tokens and failed attempts, each as a share of spend. These replace the hand-built cost reports. [Measures](#measures) defines how the first three and the overhead shares are computed and who reports their inputs.

## The issue ceiling

Status: proposal

An issue needs a point beyond which another plan cannot buy another try at the same job. Both limits use one sum. On every pass take each attempt charged to the WorkItem's issue since the last maintainer release from **any** hold (or explicit maintainer reset), starting at the beginning if there is none. Use the grant's position relative to the reset in store history, including for a result that arrives late. Sum the issue's [share](#records) of each recorded spend, across **all** roles, including failed, stopped, fenced and still running attempts. Count the latest snapshot once, with its recorded rates and the usual inexactness rules. Compare before display rounding. A shared ask contributes its share even when dispatched elsewhere. A child issue pays for its own attempts.

1. At or above `work.spend_cap` for the current risk class, Budget blocks new grants and raises the [spend hold](releases.md#the-set). This wins even if a single snapshot crosses both lines. Neither diagnosis nor a request to shrink the issue may spend past it.
2. Below that cap, at or above `work.rescope_at`, stop ordinary grants. WorkItem checks the [exceptions before diagnosis](issues.md#rescoping-at-the-ceiling), then resolves any remaining stop once. All these attempts cost the same issue money against the same cap.

**Admission without a reserve.** Let code grant one first review round and one evidenced narrowing (planner, author and review) per issue between maintainer releases or resets. Each is separate from the single approved-delivery continuation proposed in [#1606](https://github.com/katl-dev/orchestrator/issues/1606) and the diagnosis allowance. The stage counts and outer cap bound the expense. Reserving an expected review price at planner or implementer admission would stop some affordable deliveries early and still leave others short. In [#1807](https://github.com/katl-dev/orchestrator/issues/1807) the ordinary review estimate was $0.60–$0.90, the risky one $1.80–$3.50, and the class could still change. Admit below both lines even when the remainder is smaller than either estimate. Grant no advance credit against the cap.

Apply known risk marks before each comparison. The Review controller computes the [class](control-plane.md#risk-class) from paths, labels and plan without an extra attempt. Within an eligible round Kindling can admit its risk judgment even at the ordinary ceiling, never at the current cap. Apply its result before the next grant. At $6 a first risky mark raising the ceiling from $5 to $10 returns subsequent work to ordinary admission while spend remains below $10. An unconditional risk exemption on each head could keep buying judgments after repeated rejection.

**Counting.** With the first exceptional grant record the route and its binding in the grant transaction. Link it to the original delivery or applied narrowing, including any ordinary planner, author, rebase and review grants already spent. Identify each step by sequence, verified head where applicable, stage, required member and ordinary retry slot. Count at most one rebase job per sequence, with its resolver and fixer separately charged. Check the live binding and all earlier grants including ordinary stages before every dispatch, even inside a job. Record the step with its grant. A pending request spends nothing. Failure, expiry or fencing consumes the step, and resuming the same attempt consumes nothing more. Exhausted advisory slots leave correctness review due. Reconstruct the remaining sequence from grants and outcomes on restart. Count intervening ordinary steps toward it even if a risk raise or usage correction put spend below the line. Neither restores a used allowance. These grants precede resolution and do not by themselves lock the issue into diagnosis. A release or reset ends the sequence without erasing verdicts or reissuing completed work.

Bind the **ceiling** (`rescope_at`) at the first grant after the reset. Record the selected dollars and [risk class](control-plane.md#risk-class) with that grant for each issue it serves. Use the class then known, ordinary without a mark. For a ledger already in use without this fact, bind it once on first observation, counting all its qualifying attempts. The first risk mark from any source on an ordinary allowance raises its ceiling to the configured risky value if that value is higher and records the risky class either way. Later marks, cleared marks and setting changes leave the recorded ceiling in place. The ceiling still bounds spending on the same scope because the raise is limited by configuration and happens once per allowance. The current risk marks still select the stronger review and the applicable outer cap. No stored total, balance, credit or crossing count is needed. A replan, deferral, reopened issue or replacement PR changes neither the starting point nor the ceiling. A [split or reviewed replacement](issues.md#filing-the-replacement) closes the source with all its charges intact, including planning, diagnosis and triage. Each part starts its own ledger at $0 and binds its own ceiling at first grant. No refund, transfer of unused allowance or change to aggregate spend. [Split depth](issues.md#chains-of-filed-work) bounds how often division can open fresh ledgers.

Both limits govern admission. A running attempt keeps its own limits and reports normally, so the eventual charge can overshoot. If a hold intervenes, record the result and defer any effects the hold forbids. Recheck before admitting another attempt, including a pending demand and each member of a batch. Select eligible members before sealing a batch. If a sealed batch becomes ineligible, withhold the grant and keep the membership fixed. The usual Decision deadlines still apply. Retain pool pacing even for an allowed recovery. A failed read delays the decision. A restore loses the same evidence as [the measures](#after-a-restore).

**Approved delivery.** Below the current cap, WorkItem may grant [one finishing pass](issues.md#finishing-an-approved-delivery) per issue between maintainer releases or resets before paying for diagnosis. Require the approval and recorded path to the present head, with no overriding hold, fault recovery or scope decision. Charge every attempt normally. The pass covers remaining checks and judgments, review and nit settlement, one rebase with its checks and review, and normal queueing and merge. A rejection ends it without a fix. Budget checks the same cap at each grant. There is no refund, reset or exemption for an expensive risky review.

A single permission lasting until merge could spend the whole gap on repeated rebases and reviews. Bound the stages instead. A smaller dollar limit would cut off different steps depending on risk and target. The existing cap bounds admission even for the costliest stage. A Diagnoser would spend money to read facts code already has. On [#1403](https://github.com/katl-dev/orchestrator/issues/1403) diagnosis cost $1.26 against about $0.65 for the previous risk judgment and review. At $5.09 of $20 allow the changed head's judgments. At $10.44 of $40 allow #42's rebase. Neither #982 ($10.01 of $40) nor #1113 ($6.87 of $40) has approval, so both retain the diagnosis and hold described in [the examples](issues.md#finishing-an-approved-delivery).

**Starting values.** [#1025](https://github.com/katl-dev/orchestrator/issues/1025) reports about $1.70 per Kindling merge. Start at roughly three merges, $5 rounded to whole dollars, and twice that for risky work, $10, using the cap's risk ratio until there is a separate sample. The $15.17 recorded on [#733](https://github.com/katl-dev/orchestrator/issues/733) exceeds either ceiling. The $20 and $40 caps leave room for diagnosis, restricted triage and verified fault recovery on the source. These are starting values for this repository. For a target such as katl, use its own last 28 days of dollars per merged PR by class, about three times each mean rounded to whole dollars, at least $1. With sparse data use the pooled mean and the same risk ratio. Compare crossings that delivered a part with those that needed a release to finish unchanged before retuning in [configuration](target-repository.md#the-file). No rolling average changes a live limit.

| Alternative | Why |
| --- | --- |
| Count attempts of every role | A cheap re-check and an author running to its limits count alike. This penalises independent review and misses a few very expensive attempts. Recorded dollars already cover both. |
| Set a deadline over all retries, as a [Kubernetes Job](https://kubernetes.io/docs/concepts/workloads/controllers/job/#job-termination-and-cleanup) can do | Keep the [controller's](https://github.com/kubernetes/kubernetes/blob/master/pkg/controller/job/job_controller.go) independent check across retries. Elapsed time would charge katl for nights waiting for a capable VM host. |
| Count splits or filings | Filing limits bound fan-out, while #733 repeatedly planned the whole without filing parts. |
| Cap replans or Planner runs | Repeated fixes, reviews and retries can spend the budget on one plan or none. |
| Freeze the author allowance | Loses a useful attempt after a real prerequisite lands and misses the cost of every other role. |
| Lower the spend cap and hold | Asks the maintainer to do a split the controller can still arrange. Replacing the cap with rescoping alone would leave no final stop on recovery. |
| A bound ceiling before the cap | Keeps the local allowances for progress and bounds the whole item even when those allowances grow. |

For katl, running configured image builds, targeted VM tests on capable hosts with standard and LTS kernels, or waiting in the merge queue costs no model dollars. The attempts that diagnose failures, review risky changes and exercise and judge hands-on journeys count wherever charged. For a merged head awaiting journey evidence, the journey's own bounded attempts may finish within the cap while the WorkItem remains open. The ceiling cannot excuse a check or journey, reopen a merged change to split it or prevent a post-merge journey on a closed item. Release work charged to the release issue stays under the [release bounds](releases.md#bounds).

## Pools

Status: proposal

### Requirement

Pacing was first written for one Claude account. With profiles on two harnesses, the controller must know which allowance each attempt draws on, how close each allowance is to its limit and when it resets, what each model's tokens cost, and where a role goes when the allowance it would draw on is used up. Four constraints apply:

- **Harness-neutral controllers.** The controller reads pools, limits and profiles, never a harness name. What ties a pool to a harness, and the vendor's labels for its limits, is configuration beside the profiles, which already name harnesses ([agent-layer.md](agent-layer.md#configuration)).
- **One owner per fact.** A model's price is stated once, and a limit's window and reset once.
- **Every attempt is paced.** No profile can run on an allowance no limit counts.
- **One maintainer.** Each harness has one account: a runner holds one sign-in per harness ([runner.md](runner.md#the-model-credential)), so which account an attempt drew on follows from its profile's harness.

katl's development workflow puts no further demand on pools. Its image builds, VM tests on both kernel flavours and journeys are commands of the target ([target-repository.md](target-repository.md)), and its release workflows run on its CI ([releases.md](releases.md#the-release-loop)); none of them spends model tokens, so a round that waits on them spends nothing from any pool, and the snapshot step is counted in dollars for that reason ([The snapshot step](#reporting-contract)). The model work around them, the journey runner and judge, the risky-change reviewer that reviews katl's boot, disk and update code, and the asks that replace katl's Coordinator, draws on pools through role profiles like any other attempt. katl's `dev/agents/policy.toml` sets one model and effort per tier and has no allowance in it; its tiers become the profile lists of [roles.md](roles.md#profiles), whose later entries are where pacing steps down to.

### What a pool is

A **pool** is one harness account: the allowance its sign-in draws on, shared by every runner and every attempt that uses that sign-in. It is configured in the agent configuration with the models, prices and profiles ([agent/roles.toml](../../agent/roles.toml)), and the agent layer's loader validates it with them.

| Field | Meaning |
| --- | --- |
| Name | The pool's key, such as `claude`. The controller and the budget read endpoint name a pool only by it |
| Harness | The harness whose sign-in this is. Every profile of that harness draws on this pool, and only those |
| Limits | One or more, each paced on its own |
| Limit: window | `session`, `weekly` or `other`, the window kinds of a [reading](#the-reading) |
| Limit: scope | Empty for a limit on the whole account; otherwise the vendor's label that a reading's row carries for it, matched as written |
| Limit: models | For a scoped limit, the model IDs whose usage it counts. Empty for a whole-account limit, which counts every model of the pool |
| Limit: length and anchor | The window's length and one past reset time, from which the controller derives the reset when no reading gives one |
| Limit: target | Percent of the window to reach at the reset, 90 by default |
| Limit: paced | Whether the limit is paced across its window, or only held below its target. A five-hour session window is not paced: an hour's burst is normal, and pacing it would step down on every busy afternoon |
| Limit: dollars | Optional. The list-price dollars that make up the whole window, for a pool whose vendor gives no bars. It fixes the calibration at 100 ÷ dollars percent per dollar |
| Off | Set by the maintainer when the vendor withdraws the allowance or its terms rule out the fleet's use ([Plan terms](#plan-terms)). Every limit of the pool is spent, and the pool stays configured so its attempts in flight are still counted |

```toml
[pools.claude]
harness = "claude"
limits = [
  { window = "weekly", length = "168h", anchor = "2026-12-03T08:00:00Z" },
  { window = "weekly", scope = "Fable", models = ["claude-fable-5-2"], length = "168h", anchor = "2026-12-03T08:00:00Z" },
  { window = "session", length = "5h", anchor = "2026-12-09T06:00:00Z", paced = false },
]

[pools.codex]
harness = "codex"
limits = [
  { window = "weekly", length = "168h", anchor = "2026-12-05T00:00:00Z" },
  { window = "session", length = "5h", anchor = "2026-12-09T04:00:00Z", paced = false },
]
```

**Validation at start.** A harness that a role's profile names and no pool names is a start-up error, so no attempt runs unpaced. Two pools on one harness are a start-up error, because a runner signs in once per harness and could not tell which pool an attempt drew on. A scoped limit with no models, or whose models are not in the `models` table, is a start-up error; so is a pool with no whole-account limit, because a model outside every scoped limit would then be counted by none.

**Which limits an attempt counts against.** An attempt's pool is the pool of its profile's harness. Its spend counts against every whole-account limit of that pool, and against a scoped limit only for the tokens of the models that limit lists. A pool's usage in a window is therefore the sum over the attempts that ended in it, and a scoped limit's is the same sum restricted to its models.

**Resets.** A limit's reset is the `resets at` of the newest reading's matching row. Without one it is the next anchor plus a whole number of lengths, so a pool whose harness lacks plan usage still has a reset to pace towards. A vendor that moves a reset shows it in the next reading, and the configured anchor is only the fallback; a pool paced on the fallback reports it on the budget read endpoint, so a wrong anchor is seen and corrected in configuration.

### Prices

The `prices` table of the agent configuration ([agent-layer.md](agent-layer.md#configuration)) is the one price table, and the maintainer owns it: a price changes by a change to that file, reviewed like any other configuration. The control plane copies a model's rates onto an attempt at its grant ([control-plane.md](control-plane.md#limits-and-spend)), the runner prices usage for the snapshot step and its spend caps from the same table, and nothing else holds a rate. Pools hold no prices: a price belongs to a model, and one model can be reached through more than one harness.

Each rate is a list price in dollars per million tokens, the vendor's API price for the model, or its published conversion where the vendor rates the model in credits, as Codex does. For a subscription pool that price is a proxy, which pacing calibrates against the vendor's bars ([Pacing from a reading](#pacing-from-a-reading)); the measures report it as dollars at list ([Measures](#measures)). A model with no rate is inexact as `unpriced`, never free ([Records](#records)).

### Pace and headroom

For each limit, the controller computes **used**, the percent of its window used ([Pacing from a reading](#pacing-from-a-reading)), and the **pace line**, the limit's target times the share of the window elapsed. A paced limit's **lead** is used less the pace line. Each limit is in one of three states:

| State | Paced limit | Limit that is not paced |
| --- | --- | --- |
| On pace | Lead at or below the margin | Used below its target |
| Ahead | Lead above the margin, used below the target | Never |
| Spent | Used at or above the target, or the pool is off | Used at or above the target, or the pool is off |

The margin is 5 percentage points by default, so a morning's burst early in a week does not move work off its pool. A pool's state **for a model** is the worst state among the limits that count that model, and a profile is on pace, ahead or spent as its pool is for its model. Fable's own weekly limit can therefore be spent while the rest of the Claude pool is on pace: the designer steps from `claude/fable/medium` to `claude/opus/high` in the same pool, and every role that does not use Fable is untouched.

A pool with no reading and no calibration has no used figure, so it is on pace until it has one; the budget read endpoint shows it as uncalibrated. A limit configured with `dollars` is calibrated from the start.

### Step-down across pools

Step 1 is taken per dispatch, and it is the only step that moves work between pools. When the controller grants an attempt, the role reads its list as [roles.md](roles.md#reading-a-list) says: from the entry escalation has reached onward, it takes the first entry on pace, then the first ahead, and waits when every entry is spent. Once granted, an attempt keeps its profile to the end, as the caching rules require, and so does a session it resumes: a later attempt that would resume a session on a pool that is now ahead starts fresh on the new profile instead, with the hand-back as its context ([delivery.md](delivery.md#handing-over)).

Steps 2 to 4 are levels of the whole fleet, because the cap on work in flight and the holds apply to all work. They are taken only when step 1 has nowhere to go: when no pool is on pace for the models its roles use. A pool's lead is the largest lead among its paced limits, and the level follows the smallest pool lead, so the pool with the most room left decides how hard the fleet slows. A lead over the margin takes step 2, over twice the margin step 3, and over three times the margin step 4. A pool that returns to pace lowers the level on the next pass. Step 5 is per pool: a spent pool takes no new attempt until the limit that is spent resets, and the fleet holds all new work only when every pool is spent for every model its roles' lists name.

The order puts moving work before slowing it because a pool that is on pace is capacity already paid for, and the measures show what each profile costs per merged PR, so a step to the other harness that proves dearer or weaker is seen and the lists reordered ([roles.md](roles.md#where-codex-comes-first)). The fallbacks beyond the subscriptions, plan top-ups, the monthly API credit and API keys, are not pools of this design: whether seter may draw on each, and where it falls in this order, is decided in [#354](https://github.com/katl-dev/orchestrator/issues/354). A pool of one of them would be configured like any other, with `dollars` limits where it has no bars.

### Alternatives

| Considered | Outcome |
| --- | --- |
| A pool per model, with no account in it | Rejected. The account's allowance is shared by every model of the harness, and a model limit such as Fable's sits inside it, so a pool per model would count the shared allowance once per model |
| A pool named on each profile, allowing several accounts per harness | Rejected for now. A runner holds one sign-in per harness, so it could not choose the account an attempt draws on without a credential per pool, and one maintainer has one account per harness. Adding it later is a field on the profile and a credential per pool on the runner |
| Prices on the pool, as dollars per percent of the bar | Rejected. The calibration already gives that figure from readings, per limit, and a price on the pool would be a second owner of what a model costs |
| Step down by lowering concurrency first and moving harness only at the end | Rejected. It leaves a paid allowance unused while slowing the fleet, and the step to another pool costs nothing that the measures do not show |
| One fleet level from the pool furthest ahead | Rejected. It would slow every role because one pool is ahead, even when step 1 has already moved the work that pool was carrying |

## Plan terms

Read on 2026-12-09. The vendors' passages, quoted with their sources, are in [the spike report](../spikes/2-harness-plan-terms-headless-fleet.md).

**The deployment the terms are read against.** One maintainer runs seter for their own software development. The control plane runs in the maintainer's private Kubernetes cluster, and the runners run on machines the maintainer controls, such as a desktop and a virtual machine on a home server ([runner.md](runner.md)). Each runner signs in to each harness on its own machine through the vendor's own sign-in flow ([runner.md](runner.md#the-model-credential)), and every attempt does the maintainer's own work on the maintainer's own subscriptions. seter offers no service to anyone else, runs in no hosted CI, and never receives, stores or passes on a sign-in. The orchestrator is open source, but an instance serves only its operator: the one-maintainer, one-target rule of the [north star](../north-star.md) makes that a property of the design, not only of today's deployment.

**No vendor has answered; the maintainer proceeds on their own reading.** Spike #2 left three questions about which terms govern the fleet. Neither vendor has been asked or has answered any of them. On 2026-12-09 the maintainer decided to run both subscription pools without a vendor's confirmation, on the readings below, which are the maintainer's interpretations and not positions any vendor has stated ([#356](https://github.com/katl-dev/orchestrator/issues/356)).

| Question | The maintainer's reading | Vendor's answer |
| --- | --- | --- |
| Anthropic: does "preinstalling or running Claude Code in your products or services (e.g. in hosted sandboxes or other agent infrastructure) requires agreeing to our Commercial Terms of Service" cover runners one maintainer operates for their own Ultra account? | No. The passage concerns offering Claude Code within a product or service. Developing an open-source orchestrator and privately running one instance for the maintainer's own development is not providing hosted agent infrastructure to anyone | None. Not asked |
| OpenAI: does "Do not use this workflow for public or open-source repositories" cover private runners doing unattended work on public repositories? | No. The sentence belongs to the guide for carrying a ChatGPT sign-in into CI/CD by copying `auth.json` where `codex login` cannot run. seter's runners sign in on their own machines and never use that workflow, and the sentence is not a general bar on automating one's own development on public repositories | None. Not asked |
| OpenAI: does "Automatically or programmatically extracting data or Output" cover `codex exec` or the app-server on a Pro plan? | No. Reading Codex's output through its documented interfaces is a product capability the plan lists as available ("Codex SDK, `codex exec`, and scriptable workflows"). OpenAI's own [Symphony](https://github.com/openai/symphony), an orchestrator that runs Codex agents on a project's issues, points the same way, though its README states no sign-in or terms | None. Not asked |

**Which terms govern each account.** On those readings:

| Account | Governing terms | Coverage of the unattended headless fleet | Conditions the vendor states |
| --- | --- | --- | --- |
| Claude, Ultra plan | Anthropic's Consumer Terms with its Usage Policy. The Commercial Terms are not agreed, on the maintainer's reading of the first question | Permitted by the vendor for scripted use: the Consumer Terms bar automated access except where Anthropic "explicitly permit[s] it", and Claude Code's documentation permits it, since a subscription token is meant for "CI pipelines, scripts" and `claude -p` signed in with the plan draws from the plan's limits. That the runners fall outside the Commercial Terms requirement is the maintainer's reading | The `claude` binary runs unmodified. Sign-in completes through Anthropic's own flow. The account serves only its holder. Advertised limits "assume ordinary, individual usage", and Anthropic may cap usage further at its discretion. A change that would move `claude -p` onto a separate monthly credit is paused "for now" |
| Codex, ChatGPT Pro plan | OpenAI's Terms of Use, under which Pro lists "Codex SDK, `codex exec`, and scriptable workflows". The CI/CD account-auth guide does not apply, because no runner uses its workflow | Listed by the vendor as a plan feature. That neither the public-repository exclusion nor the extraction clause reaches the fleet is the maintainer's reading. OpenAI recommends API keys for automation | One sign-in per machine, which the runners keep by signing in themselves. Pro's allowance is "subject to abuse guardrails" |

**The conditions the decision rests on.** The maintainer proceeds only while the fleet keeps four conditions, and each is a property of a mechanism, so no controller reads the terms:

- **Official, unmodified harnesses and independent sign-ins.** The runner runs the vendor's released harness at the version the configuration pins ([runner.md](runner.md#the-harness)). Packaging may wrap it but never patches its behaviour, and the adapter configures it only through the flags, environment and files the vendor documents ([agent-layer.md](agent-layer.md#harness-notes)). Each runner signs in on its own machine through the vendor's flow, and no credential file is copied between machines ([runner.md](runner.md#the-model-credential)).
- **Pacing within account-wide limits.** Every attempt counts against its account's pool, and every limit of a pool, the whole account's and any separate model limit, is paced towards its target or held below it ([Pools](#pools)).
- **No circumvention of vendor limits.** Each harness has one account and one pool; a second account on the same harness, used to add allowance, is not configured, and two pools on one harness are a start-up error ([What a pool is](#what-a-pool-is)). A spent limit makes work wait or step to another pool; seter never retries against a refusal, rotates sign-ins or otherwise works around a rate limit, usage cap or other guardrail the vendor applies.
- **Subscription and API billing are interchangeable.** No controller, role or brief depends on how a pool is billed. Moving an account from its subscription to an API-key route, or to a Business or Enterprise workspace for Codex, changes the runner's sign-in and the pool's configuration and nothing else. Whether seter may draw on those routes, and how they are paced, is decided in [#354](https://github.com/katl-dev/orchestrator/issues/354).

**When the decision is revisited.** The maintainer revisits it when the deployment changes, such as a runner on infrastructure the maintainer does not control, a second person's work or account, or seter offered to anyone else, and when a vendor changes the terms quoted in the spike or answers one of the questions. A vendor's answer that rules subscription use out turns that pool off ([What a pool is](#what-a-pool-is)), and the account moves to one of the routes below.

**The risk the decision leaves.** The readings above are the maintainer's, so the uncertainty stays. A subscription pool's allowance is capacity the vendor can reduce or withdraw, as the plan usage bars already treat it, and never a number the cost case relies on.

- **Reduced allowance.** A pool whose allowance is reduced is paced like any other. Its pace is measured against the allowance that remains, because the bars a reading gives are shares of that allowance, so it keeps running the work that fits.
- **Exhausted or withdrawn allowance.** A pool whose allowance is exhausted, or whose subscription use is withdrawn or ruled out by the terms, is spent: by its readings when exhausted, and by the maintainer turning the pool off when withdrawn or ruled out ([What a pool is](#what-a-pool-is)). Work steps to another pool as in step 1 of [Pacing](#budget-and-caching).

The fallbacks fall into two groups, and each vendor documents them as follows.

**When the subscription is allowed but its allowance runs out.** These options add capacity to an account whose subscription use the terms cover. The API-key routes in the next table are also available in this case, billed apart from the subscription.

| Account | Fallback | Billing | Reading a runner can get | Renewal |
| --- | --- | --- | --- | --- |
| Either | The other harness's subscription pool, if its terms cover the use | That plan's allowance | That pool's [plan usage](#plan-usage) | That pool's windows |
| Claude | Usage credits on the Ultra plan, under the same sign-in | Standard API rates once the plan's limits are reached, up to a monthly spend limit the account sets | `extra_usage` in the same usage report as the plan's bars: whether credits are on, the monthly limit, and the credits used in the billing period | The spend limit is per billing period. Credits bought from 2026-12-07 expire 12 months after purchase |
| Codex | Credits bought on Pro, under the same sign-in | Spent after the plan's limits are reached | `credits` in the same `account/rateLimits/read` response as the plan's windows: `hasCredits`, `unlimited`, `balance` | Not stated in the sources read |

**When the terms rule out using the subscription for the fleet.** Plan top-ups do not help here, because they run under the same subscription sign-in and the same terms. For example, Pro credits leave OpenAI's public-repository exclusion in place if it applies. Moving work to the other harness's subscription helps only if that subscription's own terms cover the use.

| Account | Route | Billing | Reading a runner can get | Renewal |
| --- | --- | --- | --- | --- |
| Claude | Claude Code with an API key from the Console organisation linked to the plan, which Ultra's $200 monthly API credit covers | The monthly credit first, then purchased Console credits. Without purchased credits, requests stop until the next grant | None. An API-key session gets no usage report, and the balance is shown on the Console billing page | The grant refreshes each billing cycle and does not roll over |
| Codex | Codex with an API key | Standard API rates | None. `account/rateLimits/read` refuses an API key | None |
| Codex | A ChatGPT Business or Enterprise workspace, whose "Codex access tokens for trusted automation" Pro lacks | That workspace's plan | Not stated in the sources read | Not stated in the sources read |
| Either | The other harness's subscription, if its terms cover the use | That plan's allowance | That pool's [plan usage](#plan-usage) | That pool's windows |

## Plan usage

The sources below come from each vendor's published documentation and source code, read on 2026-12-05, and each is marked unstable or experimental there. Both chosen sources gave a reading on the maintainer's accounts on 2026-12-09, and over a series of attempts each reading moved with their combined priced usage ([spike report](../spikes/174-observe-plan-usage.md)). The Claude Code probe was seen to make no model request. For Codex, the reference documents only that the method fetches rate limits, and the live probe could not see whether the backend makes a model request. The harness's client source shows what the probe sends ([Declaring the capability](#declaring-the-capability)).

### Requirement

The Budget controller paces each pool, and each separately limited model inside a pool, against the allowance the vendor counts. The vendor shows that allowance as bars: the share of a window used, and when the window resets. A **plan usage reading** is those bars, read by a runner without a person and without a model call. Four constraints apply:

- **Harness-neutral.** A reading reaches the control plane in neutral terms, and only the agent layer knows how a harness gives one.
- **Not an attempt.** A reading is no model turn and no role. Principle 1 forbids spending tokens to learn how many tokens are left.
- **The vendor's harness, not its private API.** The runner uses the harness's own sign-in, held for that harness, so the reading comes from a documented harness surface ([agent-layer.md](agent-layer.md#requirement)). Calling an endpoint the harness happens to call would make this repository a second client of an undocumented API.
- **Pacing never depends on a reading.** When a reading is missing, stale or malformed, pacing falls back to the priced proxy and loses accuracy, not safety.

### Sources by harness

| Harness | Surface | What it gives | Verdict |
| --- | --- | --- | --- |
| Claude Code | `/usage` sent as the prompt of a print-mode session with streaming JSON output. The assistant message that answers it carries `usage_report`, typed `SDKUsageReport` ([Agent SDK reference](https://code.claude.com/docs/en/agent-sdk/typescript)) | `rate_limits.limits`: the server's rows, each with a `kind` (`session`, `weekly_all`, `weekly_scoped`), a `group`, `percent` used from 0 to 100, `resets_at` in ISO 8601, and for a scoped row the model or surface it covers. A weekly limit for one model, such as Fable's on the maintainer's plan, is a `weekly_scoped` row with that model in its scope. `rate_limits` is `null` when Claude Code could not get the plan's usage. Claude Code attaches `usage_report` from 2.1.273, and from 2.1.277 the rows are only ever the server's current reply; before that a failed fetch could yield one row built from response headers | **Chosen.** Documented, typed and complete, and it covers the separate model limit. The documentation marks the type experimental. It is attached only to a session signed in with a claude.ai credential that has a known plan type or the `user:profile` scope, on an account not billed by usage. The browser sign-in the runner holds ([agent-layer.md](agent-layer.md#claude-code)) is such a credential; a `claude setup-token` token is not, because it carries only `user:inference` |
| Claude Code | `rate_limit_event` messages in the streaming JSON of every attempt | `rate_limit_info` with `status` (`allowed`, `allowed_warning`, `rejected`), `rateLimitType` and `resetsAt`. Utilization has been reported only near a threshold, and in some versions under a `unifiedWindows` field that the SDK's types do not declare ([anthropics/claude-code#77018](https://github.com/anthropics/claude-code/issues/77018), closed as not planned) | Rejected as the source of readings: the percentage is not declared and varies by version. It is free and arrives during work, so it may later serve as a hint that a reading is due, once a declared field carries the percentage |
| Claude Code | `rate_limits` in the JSON a status line command receives ([status line](https://code.claude.com/docs/en/statusline)) | `five_hour` and `seven_day`, each with `used_percentage` and `resets_at` | Rejected. The status line runs only in an interactive session, and it has no row for a separately limited model |
| Claude Code | The OAuth usage endpoint that Claude Code itself calls | The same rows | Rejected. It is undocumented, and calling it is a direct API call with the harness's credential |
| Codex | `account/rateLimits/read` on `codex app-server` over stdio, after `initialize` and `initialized` ([app-server](https://developers.openai.com/codex/app-server)) | `rateLimits`, with `primary` and `secondary` windows, each with `usedPercent`, `windowDurationMins` and `resetsAt` in Unix seconds, and `rateLimitsByLimitId`, keyed by `limitId`, which repeats the main limit under its own `limitId` (`codex`) beside any limit kept apart from it; also `planType` and `credits`. The app-server exits at the end of its input without answering a request still in flight, so the probe keeps stdin open until the answer to `account/rateLimits/read` arrives | **Chosen.** Documented in the app-server reference and in the protocol source (`RateLimitSnapshot` in [protocol.rs](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/protocol/src/protocol.rs)), whose message schema the project calls unstable. It needs a ChatGPT sign-in, which the runner holds, and refuses an API key. The reference documents the method as one that will "fetch ChatGPT rate limits". On the maintainer's account it returned a reading in under a second ([spike report](../spikes/174-observe-plan-usage.md)). In 0.172.0 the client answers it with a GET without a body to the backend's usage path, `/wham/usage` on a ChatGPT sign-in ([rate_limit_resets.rs](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/backend-client/src/client/rate_limit_resets.rs)), and not to the model endpoint |
| Codex | `codex exec --json`, which the adapter runs | Nothing. The JSONL events carry token totals and no rate limits ([exec_events.rs](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/exec/src/exec_events.rs)) | None available |
| Codex | `token_count` records in the session rollout files under `$CODEX_HOME/sessions` | `rate_limits` with the same windows, refreshed from each model response | Rejected. The rollout file is an internal format, and it updates only while an attempt runs, so a pool with no work in flight has no reading |

Some facts apply to both chosen sources. A window is identified by what it is, never by its slot: Codex has put a Pro account's weekly window in `primary` with `secondary` null ([openai/codex#32707](https://github.com/openai/codex/issues/32707)), so the adapter classifies a Codex window by `windowDurationMins` and a Claude row by `kind`. A missing window means the vendor gave nothing for it, never that it is at zero. Both probes gave used as a whole percent. In the spike's Claude Code run, the reading lagged the usage it counts: it held still through 50 seconds of usage and settled about 40 seconds after the last attempt ended. No upper bound on the delay was established, for either harness. The Claude Code probe's `resets_at` for one window differed by up to a second between readings. The Codex probe returned the same `resetsAt` throughout its run ([spike report](../spikes/174-observe-plan-usage.md)).

### Declaring the capability

A harness declares plan usage when two facts hold. Its chosen source has given a reading on the maintainer's account. And the probe is known to make no model request, from the probe's own output or from the harness's client source. Those are the facts the requirements need: the first shows that a reading exists, and the second that a reading is not an attempt. A check that is still open does not withhold the capability if the readings themselves would expose what it asks about and pacing stays safe meanwhile. Two of the open checks of [spike 174](../spikes/174-observe-plan-usage.md#not-established) are of that kind. The third is not a condition of the design.

- **Whether a probe adds to what the vendor counts.** Neither probe is a model turn, so neither spends tokens, which is what "not an attempt" forbids. Any allowance a probe did consume would show in later readings and nowhere in the priced spend. The calibration would then credit it to the attempts between two readings and come out higher in percent per dollar. Pacing would therefore reach the limit early, never late. The amount is bounded too: the controller asks for at most one reading per pool every 30 minutes, about 340 a week. The capability therefore waits neither for a vendor statement on what these reads count nor for an idle-account experiment.
- **Whether one attempt moves a reading by its priced usage.** The calibration takes no figure from a single attempt. It divides the change between two readings by the spend of every attempt that ended between them, and the spike found that ratio consistent over a series of attempts on each account. Which pairs or spans count, given whole-percent readings that lag usage, is for the calibration rule in [Pacing from a reading](#pacing-from-a-reading) to decide. It is not a condition for declaring the capability.

On that basis both chosen sources declare the capability, and no check has to be settled first:

| Harness | Declared | Evidence |
| --- | --- | --- |
| Claude Code | Yes, from CLI 2.1.277, with the browser sign-in | `/usage` gave `usage_report.rate_limits` on the maintainer's account. The answering message has model `<synthetic>`, with zero turns, zero API time and zero cost, so the probe made no model request |
| Codex | Yes, as verified on 0.172.0, with a ChatGPT sign-in | `account/rateLimits/read` gave a reading on the maintainer's account. The client sends one GET without a body to the backend's usage path, and not to the responses path that carries model requests. The method was added to fetch the account's rate limits from that backend ([openai/codex#5302](https://github.com/openai/codex/pull/5302)) |

The capability is withdrawn from an adapter if any of these becomes known:

- a probe makes a model request, as a vendor statement or a harness release may show;
- probes move a reading on an account with no other usage;
- the source stops returning rows on the versions the adapter supports.

The pool then falls back to the priced proxy with the manual calibration. Withdrawal is a change to the adapter, because the capability is declared in code. Until that change merges, the fallback for a missing or malformed reading still bounds what a bad source can do.

### The reading

**In the agent layer.** Plan usage is an optional capability ([agent-layer.md](agent-layer.md#plan-usage)). An adapter that has it adds two pure translations in the shape of `Prepare` and `Decode`: one returns the `Launch` of a probe, and the other decodes the probe's output into a reading. The probe runs in the attempt sandbox with the harness's declared `Needs` and nothing else: no worktree, no role and no brief. A reading is:

| Field | Meaning |
| --- | --- |
| Observed at | The runner's clock when the probe ended |
| Limits | One row per window the vendor reported |
| Row: window | `session`, `weekly` or `other`, from the vendor's kind or window length |
| Row: scope | Empty for a limit on the whole account, or the vendor's own label for what a narrower limit covers, such as a model's display name or a Codex limit ID |
| Row: used | Percent of the window used, from 0 to 100 |
| Row: resets at | When the window resets, when the vendor says |

A probe that fails, or whose output decodes to no rows, yields no reading. Nothing is estimated in its place.

**In configuration.** Each pool lists the limits it paces ([What a pool is](#what-a-pool-is)), each as a window with an optional scope, and the scope is matched as written against the reading's label. A configured limit that no reading row matches is reported on the budget read endpoint, so a vendor that renames a row shows as a missing limit and not as headroom. The label is the vendor's text, and it lives in configuration beside the profiles that already name harnesses, never in a controller.

**Who reads, and when.** The Budget controller wants a reading of each pool at most 30 minutes old, and one at start. When the newest is older, it names the pool in the sync answer to one runner whose adapters include the pool's harness. That runner runs the probe outside its attempt slots and uploads the reading keyed by pool and observation time. The store keeps the newest reading per pool, so a repeated or late upload changes nothing. Readings live in the store, and the controller asks for one at start, so a restore that lost the newest reading is corrected at once. 30 minutes is a starting value. Each Codex read reaches the vendor's backend, and half an hour is small beside a weekly window.

### Pacing from a reading

For each configured limit, used now is the reading's figure plus the limit's spend since the reading, converted at that limit's calibration. The spend a limit reads is the spend it counts: for a scoped limit, only the tokens of its models ([What a pool is](#what-a-pool-is)). The **calibration** of a limit is percent of the window per list-price dollar. Until a limit has one from readings, the manual calibration stands for it. The rule below handles four facts from the [spike report](../spikes/174-observe-plan-usage.md): readings are whole percents, about $7 of list-price usage moved a point on each account, readings lag usage by a delay with no known upper bound, and Claude Code's reset time jitters by up to a second.

**Spend marks.** When the controller stores a reading, it records with it, in the same transaction, each limit's **spend mark**: the list-price sum of every usage snapshot in the store for the pool's attempts, running ones included ([Reporting contract](#reporting-contract)), counting for a scoped limit only the tokens of its models. The limit's spend between two readings is the difference of their marks, and its spend since a reading is the limit's sum now less that reading's mark. So an attempt that ended in the minutes before a reading, and the part of a running attempt already sent in snapshots, count as spent before the reading, even though the reading may not show them yet. The error this leaves is the spend inside the lag. For used now, the next reading, at most 30 minutes later, corrects it. For a calibration, both readings of a pair carry it, so it largely cancels, and it is small beside the ten points a pair spans at any spend rate seen so far. A reading that reaches the store more than five minutes after its observed at, by the control plane's clock, would take a mark that counts later spend as spent before it. Such a reading is dropped, and the controller asks for another.

**Admitting a pair.** The controller keeps, per limit, an **anchor**: the row of an earlier reading in the limit's current window, with its observed at, used, resets at and the reading's spend mark. Each later reading's row for the limit is compared with the anchor:

- The row is in the same window when its resets at is within one minute of the anchor's and its observed at is before the anchor's resets at. Otherwise the window has reset: the row becomes the anchor and the calibration stays as it was. Claude Code's jitter of up to a second, which can cross the second and the hour, is well inside one minute, and a real reset moves resets at by the window's length.
- A row without resets at cannot be placed in a window. It neither ends a pair nor becomes the anchor.
- A row whose used is below the anchor's becomes the anchor, and the calibration stays as it was.
- A row whose used is at least 10 points above the anchor's, with the marks' difference above zero, admits the pair. The calibration becomes the change in used over the change in mark, and the row becomes the anchor.
- Any other row leaves the anchor and the calibration as they are.

Ten points keeps the rounding of two whole-percent readings under ±10%, where a pair of 3 to 6 points carries ±17–33%. At about $7 a point and even pacing toward 90% of a weekly window, a weekly limit admits a pair roughly every 18 hours. A short window that never gains ten points between its anchor and its reset yields no calibration, and the limit keeps its last one. Ten points and one minute are starting values. The controller keeps the anchor and the last calibration per limit in the store, as it already does for the manual one.

**Usage the marks do not see.** Spend on the same account outside the orchestrator, such as the maintainer's own sessions, moves used and no mark. It raises the calibration, which makes pacing cautious, and the next pair admitted without it brings the calibration back. After a restore from backup, the spend the store lost is missing from the next mark, so the first pair that spans the restore reads high in the same cautious direction.
>
This replaces the weekly manual calibration for a pool whose harness has the capability. The manual calibration remains the fallback for a pool whose harness lacks it, and for any pool whose newest reading is older than four hours or whose limit has no matching row. Then the controller uses the last calibration with the store's sums alone, as today's design does. A reading below the one before it in the same window is accepted, because the vendor's figure is the one that binds.

The proxy still prices every attempt and the measures are unchanged: dollars per merged PR stay at list price ([Measures](#measures)). Readings decide only how close each pool is to its limit.

### Alternatives

| Considered | Outcome |
| --- | --- |
| Read plan usage passively from each attempt's stream | Rejected. Neither harness declares the percentage there: Claude Code's `rate_limit_event` does not, and Codex's `exec` stream has none. A pool with no work in flight would also have no reading |
| A probe per pool on a timer in the runner | Rejected. Every runner signed in to the pool would probe it, and the timing would belong to each runner. The controller owns when a pool needs reading and asks one runner |
| Call the vendors' usage endpoints from the runner or the control plane | Rejected. They are undocumented, and calling them would make the orchestrator a client of a provider API with the harness's credential |
| Calibrate from each pair of consecutive readings | Rejected. Readings 30 minutes apart usually differ by 0 or 1 whole point, so a calibration would swing by 100% from one pair to the next |
| Admit a pair by a minimum spend between its readings | Rejected. The rounding error is in points, so a spend floor bounds it only through the calibration it is measuring |
| Fit a line through every reading of a window | Rejected. With whole-percent readings its slope is little better than the anchored pair's, and it keeps every reading of the window where the pair keeps one row per limit |
| Count the attempts that ended between two readings, with a settle margin for the lag | Rejected. It counts a running attempt's spend wholly after the reading. Long attempts, such as one that builds an image and runs VM tests, would put much of a pair's spend on the wrong side of its readings |
| Treat any change of resets at as a new window | Rejected. Claude Code's jitter would void nearly every pair |
| Pacing on the priced proxy alone, with a weekly manual calibration | Kept as the fallback. Both harnesses have a documented source, so neither pool has to rely on it |
| Withhold the capability until every check of [spike 174](../spikes/174-observe-plan-usage.md) is settled | Rejected. Settling them would need a vendor statement that may never come, or an idle account and an attempt of $20 or more. Meanwhile the fallback would pace on a calibration that a person updates each week. What those checks could reveal either shows in the readings and makes pacing more cautious, or does not bear on a rule that divides by the spend of many attempts ([Declaring the capability](#declaring-the-capability)) |

## Measures

The section defines the measures that [#34](https://github.com/katl-dev/orchestrator/issues/34) exposes: dollars per merged PR by role, cache read to write ratio per role, compactions per attempt, and the startup, reload and failed-attempt shares. The other inner-loop and review measures named above are not defined here. Three choices depart from the overhead as the hand-built reports framed it, re-read tokens and failed attempts as shares of all spend:

- **Reload tokens replace re-read tokens.** Which files a fresh attempt re-reads cannot be identified behind the agent layer, whose events carry no tool calls; what a reload costs after a resume or a compaction can be ([Startup and reload tokens](#startup-and-reload-tokens)).
- **The startup and reload shares are shares of the measured spend, shown with coverage.** A harness that reports no per-request usage contributes nothing to either share rather than an estimate, because the measures are measured, not estimated ([north star](../north-star.md)), and an estimate beside measured figures could not be checked by hand. The coverage says how much of the spend the share speaks for.
- **The failed-attempt share leaves out attempts that stopped with a need.** Their work is kept and their need is what the next step acts on, so counting them as waste would make a correct stop look like a failure. Their spend is reported as its own class, `stopped`, beside the failed share ([Classes and charges](#classes-and-charges)).

It rests on the attempt records of [control-plane.md](control-plane.md#state-in-the-store).

### Requirement

The maintainer must be able to take one merged pull request, read the token counts and rates of its attempts in the issue's status comment or through the API, multiply them by hand and arrive at the figure the dashboard shows. So every figure is a stated function of records that a named part produces and keeps, a report that arrives twice or late changes nothing, and a figure that cannot be measured for some attempts says how much of the spend it covers and never shows a silent zero.

Four constraints come from the other designs. Nothing outside the agent layer may know which harness ran an attempt, so every input is a harness-neutral event or a declared capability. The events carry no tool calls ([agent-layer.md](agent-layer.md#limits)), so nothing that needs to know which file a model read is measurable. Limits and measures read the store's attempts, so what a restore loses they lose with it. And prices live in the model table, from which each attempt takes the rates in force at its grant, so a change to a price never reprices an earlier attempt.

| Considered | Outcome |
| --- | --- |
| Counters incremented as usage arrives (`spend_total{role}`), with rates and ratios computed by the dashboard | Rejected. A counter restarts with the pod, counts a replayed report twice unless it keeps its own record of what it has seen, and attributes spend at the moment it arrives, while dollars per merged PR attributes it at the merge, to attempts that may have ended weeks earlier. |
| Dashboard queries over the store's tables | Rejected. The dashboard would hold the formulas, in a query language, where no test in this repository reaches them, and the store's schema would become an interface of the cluster repository. |
| One pure function from records to figures, whose output is exposed as gauges | Chosen. A repeat is a no-op because the function reads state and counts no events. The same function computes the fixture's expected values in a test, serves the API and fills the gauges. |

### Records

The function reads four kinds of record. Each has one producer and one place it is kept; [Reporting contract](#reporting-contract) says how each field gets there.

| Record | Holds | Kept in |
| --- | --- | --- |
| Attempt record | One per attempt: attempt ID, generation, role, profile, the issues it is charged to and so their number `n`, state, outcome, kind of need, grant and end times, tokens by model and kind, the rates it is priced at, the usage sequence and whether the usage is final, compactions and whether they were observed, load tokens by kind and whether they were observed | The store ([control-plane.md](control-plane.md#attempts-and-leases)) |
| Merged pull request | Number, the issue of its WorkItem, merge time | GitHub |
| Issue state | Open or closed | GitHub |
| Price table | Rates by model ID, from which an attempt takes its rates at its grant | Configuration ([agent-layer.md](agent-layer.md#configuration)) |

**An attempt has one set of facts.** An attempt charged to several issues is one record with one state, outcome, end time and usage, so it ends at one instant and falls in one window whichever issue a figure reaches it through. Counts of attempts, tokens and compactions are taken once per attempt. Dollars are charged per **share**, an attempt's part on one issue it is charged to, each bearing `1/n` of the attempt's spend. An attempt charged to no issue has one share, with no issue.

**Role and profile come from the record.** The role is the role template the attempt ran as and the profile is the one it ran on, both written at the grant, so a later change of configuration moves no earlier spend.

**Spend of an attempt.** For attempt `a`, `spend(a)` is the sum over its models and token kinds of tokens × rate ÷ 1,000,000, with the kinds of [Cache writes by retention](#cache-writes-by-retention) and the rates the attempt took at its grant ([control-plane.md](control-plane.md#limits-and-spend)), so a change to a price applies only to attempts granted after it. `spend_r` restricts a sum to attempts of role `r`.

**Inexact attempts.** An attempt's spend is inexact when any of these holds, and each is counted under its reason:

| Reason | Condition | Effect on `spend(a)` |
| --- | --- | --- |
| `missing` | The attempt has no usage: the lease expired before any snapshot reached the store | Zero, a lower bound |
| `partial` | The attempt has usage that is not final: the lease expired, or the stream ended without its closing totals | The last snapshot the store holds, a lower bound |
| `unpriced` | A model ID in the attempt's usage had no entry in the price table when the attempt took its rates | That model's tokens are left out, a lower bound; they are never priced at zero as if that were their price |
| `retention` | The attempt has cache writes whose retention the harness did not state | Those tokens are priced at the higher of the model's two write rates, an upper bound |

Every dollar figure is published with the number of inexact attempts among exactly the attempts it summed. The figure can report a single count, because each attempt's record carries its reasons. A figure whose count is zero is exact at list price.

### Classes and charges

Each attempt has one **class**, which says what became of it. It is the first row that matches its record, so no attempt has two.

| Class | Record | Counts as failed |
| --- | --- | --- |
| `running` | State `open` | Not in any windowed figure: it has not ended |
| `lost` | State `expired`: the lease ran out and no result has arrived | Yes |
| `pending` | State `ended`: a result arrived and its effects are not yet confirmed | No; it is normally seconds old |
| `superseded` | State `settled`, as `fenced`: the result was recorded for its usage and not applied | Yes, whatever the result said, a need included |
| `failed` | State `settled`, as `applied`, with outcome `failed`: the harness ended without a result the schema accepts, on an error, a limit or a timeout | Yes |
| `stopped` | State `settled`, as `applied`, with outcome `stopped`: a valid result that carries a need | No. Its work is kept and it says what is missing ([issues.md](issues.md#why-an-attempt-stops)). It is reported as its own class, so the maintainer can add it to the failed share when judging |
| `useful` | State `settled`, as `applied`, with outcome `done` | No |

The `settled` state tells a result that arrived from one whose effects were made ([control-plane.md](control-plane.md#attempts-and-leases)). A crash between the two leaves the attempt `ended` until the next pass makes the effects and settles it.

Each share has one **charge**, which says what it was spent toward. It is the first row that matches:

| Charge | Condition |
| --- | --- |
| `merged` | The share's issue has a merged PR whose merge time is later than the attempt's grant. The share is attributed to the earliest such PR |
| `unattributed` | The share has no issue: the attempt served none |
| `abandoned` | The issue is closed |
| `open` | Otherwise: the issue is open and nothing granted since its last merge has merged |

The order makes the charges exclusive. A share that an earlier merge already claimed stays `merged` when its issue is reopened, and only the shares of attempts granted after that merge are `open`. The merged PRs of an issue are the merged pull requests whose head branch is its WorkItem's branch, which is how [control-plane.md](control-plane.md#fields-and-where-they-live) already finds an item's pull request. Grant times are the control plane's and merge times are GitHub's; the comparison tolerates the difference between the two clocks because no lease is granted on an item whose PR is queued or merging.

**Which attempts count toward a merged PR.** The shares on the PR's issue of every attempt granted after the issue's previous merge, or since the store began when there is none, and before this merge:

| Case | Counted toward the merged PR |
| --- | --- |
| Attempts of every role: planner, implementer, debugger, reviewers, re-checker, triager, diagnoser, journeys | Yes. Each is charged to the issue |
| Failed, lost, superseded and stopped attempts | Yes, at whatever usage the store holds. A PR costs what was spent to get it merged |
| Attempts on an earlier PR for the same issue that was closed without merging | Yes. Attribution reads the attempts charged to the issue, and the closed PR is not a merge |
| An issue reopened after a merge | Attempts granted after that merge count toward its next merged PR and are `open` until there is one |
| A batched ask shared between `n` issues | `1/n` of its spend to each, the equal share of [control-plane.md](control-plane.md#attempts-and-leases) |
| An attempt that serves no issue | No. It is `unattributed` and appears in the window's spend by charge |
| An attempt granted on the issue after its last merge | No. It is `open`, or `abandoned` once the issue closes |
| An issue closed without a merged PR of its own branch | Its shares are `abandoned` and count toward no PR |

### Formulas

A window `W` is a half-open interval of the control plane's clock. Two are computed, the trailing 7 days and the trailing 28 days, each ending now. `A(W)` is the set of attempts that ended in `W`, by their end time, which excludes `running` attempts. `P(W)` is the set of PRs merged in `W`. For a merged PR `p`, `L(p)` is the set of shares with charge `merged` attributed to `p`.

The two cohorts differ on purpose. Dollars per merged PR is grouped by when the PR merged and reaches back to attempts of any age. Every other figure is grouped by when the attempt ended.

| Measure | Numerator | Denominator | Grouping |
| --- | --- | --- | --- |
| Dollars of one merged PR, `cost(p)` | Sum over shares in `L(p)` of `spend(a) ÷ n` | 1 | PR, and role |
| Dollars per merged PR | Sum over `p` in `P(W)` of `cost_r(p)` | The number of PRs in `P(W)`, the same for every role | Window, role |
| Cache read to write ratio | Cache-read tokens of the attempts in `A(W)` | Their cache-write tokens of every retention | Window, role, and role with profile |
| Compactions per attempt | Compactions of the attempts in `A(W)` whose compactions were observed | The number of those attempts | Window, role, and role with profile |
| Failed-attempt share | `spend` of the attempts in `A(W)` of class `lost`, `superseded` or `failed` | `spend` of all attempts in `A(W)` | Window, and role |
| Startup share | Startup dollars of the attempts in `S(W)` | `spend` of the attempts in `S(W)` | Window, and role |
| Reload share | Reload dollars of the attempts in `R(W)`, after a resume and after a compaction | `spend` of the attempts in `R(W)` | Window, and role |
| Spend by charge | Sum over shares whose attempt is in `A(W)` of `spend(a) ÷ n` | None; it is a sum | Window, charge |

Notes that the table cannot carry:

- **Dollars per merged PR.** Because the denominator counts every merged PR, a role that ran on only some of them is averaged over all, and the role figures add up to the dollars per merged PR. A window with no merged PR has no figure, and its spend is visible in the spend by charge.
- **Cache ratio.** It is a ratio of token counts, not dollars. A role's figure sums the reads and the writes of all its profiles and divides once; it is never an average of per-profile ratios, and a profile with reads and no writes still adds its reads. When the summed writes are zero the ratio is undefined and no value is shown. The two sums are exposed, so the division happens after aggregation wherever it is done.
- **Compactions.** Observed means the attempt ran on a harness with the compaction events capability and its record holds the count. An observed attempt with none counts as a confirmed zero. The figure is shown with its coverage: observed attempts over all attempts in `A(W)` for the same grouping.
- **Startup and reload cohorts.** `S(W)` is the attempts in `A(W)` whose loads were observed, whose record holds them and whose spend is exact. `R(W)` is those of `S(W)` whose compactions were also observed, because only then is "no reload after a compaction" a measurement and not an absence. Each share has one cohort for its numerator and its denominator, so an attempt is in a share once or not at all, and each is shown with its coverage: the `spend` of its cohort over the `spend` of `A(W)`. The requirement's "share of all spend" is this share together with its coverage.
- **The shares overlap.** A failed attempt's startup is in both the failed and the startup share, so the three do not add up to a total overhead, and none is published.
- **Spend by charge** accounts for every dollar of a window once: its charges sum to the `spend` of `A(W)`.

### Startup and reload tokens

**Definition.** A **load** is one model request whose input is context the attempt had to be given before it could continue, as opposed to context it built up by working. There are three kinds:

| Kind | The request | What its input is |
| --- | --- | --- |
| `start` | The first request of an attempt that starts a fresh session | Role instructions, tool definitions and the brief |
| `resume` | The first request of an attempt that continues an earlier session | The same, and the earlier session's transcript |
| `compaction` | The first request after each compaction | The same, and the summary that replaced the transcript |

The load tokens of a request are its input side: uncached input, cache reads and cache writes of each retention. Its output is work and is not counted. **Startup tokens** are the load tokens of kind `start`. **Reload tokens** are those of kinds `resume` and `compaction`. Startup and reload dollars price them at the model's rates like any other tokens. Both are subsets of the attempt's usage, never additions to it.

This is what an attempt pays to be an attempt, which is the cost the north star's risk about fresh attempts asks about: it grows with the number of attempts, resumes and compactions and not with the work. It counts only the first request, so tokens that a load wrote to the cache and later requests read back are ordinary usage. A warm cache makes a load cheap and a cold one makes it expensive, which is the effect the caching rules above are meant to produce and what the figure should show.

**Who reports it.** The agent layer, as a Load event for each such request ([agent-layer.md](agent-layer.md#usage-for-the-measures)). An adapter can do so only when its harness reports usage per model request, which is a new declared capability, request usage. The compaction kind also needs the compaction events capability.

**Fallback.** A harness without request usage emits no Load events, and the runner reports the attempt's loads as not observed. Nothing is estimated in their place: the attempt is left out of `S(W)` and `R(W)`, and the coverage of both shares falls by its spend. A harness with request usage and no compaction events has its startup measured and is left out of the reload share alone. An ask is an ordinary attempt of one turn ([agent-layer.md](agent-layer.md#asks)), so its loads are reported by the same rule, and on a harness with request usage its startup is its `start` load.

**What cannot be measured.** The hand-built reports named re-read tokens, and [runner.md](runner.md) describes them as files re-read by a fresh attempt. That needs to know which files a model read and whether an earlier attempt had read them, and the events carry no tool calls by design. It is not measured, and reload tokens replace it: they are what the background measurement called rereading after compaction, extended to a resume. What a fresh attempt spends rediscovering the repository is not separable from its work; the inner-loop measure of fresh starts per PR, read beside dollars per merged PR, is the evidence for it.

### Cache writes by retention

**Cache writes are split by retention.** A provider may charge more for a cache entry it keeps longer. Anthropic's published rates are 1.25 times the input rate for a five-minute entry and 2 times for a one-hour entry, and one request can write both ([prompt caching](https://platform.claude.com/docs/en/build-with-claude/prompt-caching)). Every cache write in the Claude Code streams recorded from kindling's runs (`kindling/internal/agent/testdata`) is a one-hour write, and cache writes were 46% of the measured team's spend, so one count at one rate misprices the largest kind of token by more than a third in one direction or the other.

Usage therefore has six token kinds for each model: input, output, cache read, and cache write `short`, `long` and `unstated`. Every cache-write token is in exactly one of the three. `short` is the provider's standard retention and `long` any extended one; the names are harness-neutral and the adapter maps its harness's terms onto them. `unstated` is for a count whose retention the stream did not give, and an adapter that knows its harness writes at one retention reports that kind and never `unstated`.

**One reconciliation rule, in the adapter.** A stream can give cache writes more than once and in more than one form, for example per request with the split and again in closing totals without it. The adapter keeps, for each model, three running values: the largest combined count any source has given, and the largest `short` and largest `long` any source that gives the split has given. It reports `short` and `long` as those values and `unstated` as the combined count less both, or zero if that is negative, in which case the combined count is their sum. A token reported with its retention by one source and without it by another is thus counted once, as the retention it was given. Only a stream that never states a retention yields `unstated` tokens.

**The price table** gains one rate. `cache_write` keeps its meaning as the rate for `short`, and `cache_write_long` is the rate for `long`. A model that has a `cache_write` rate must state `cache_write_long`, even when the two are equal, and its absence is a start-up error, because an omitted rate is zero and would price the dearer kind at nothing. `unstated` tokens are priced at the higher of the two and make the attempt inexact, with the reason `retention`.

### Reporting contract

Each field has one producer. Everything travels in the runner's sync and its keyed uploads ([deployment.md](deployment.md#transport-and-routes)); no new call shape is needed.

| Field | Produced by | Reaches the control plane | Kept | A repeat |
| --- | --- | --- | --- | --- |
| Role, profile, generation, grant time, rates | Control plane, at the grant | It originates there | Attempt record, written in the transaction that grants the lease | The record is keyed by attempt ID; a field written once is never rewritten |

| The issues it is charged to, and so `n` | The controller that batches the ask | It originates there | Attempt record | As above |
| Tokens by model and kind | Adapter, as cumulative Usage events; the runner fills in the configured model where the stream names none | Usage snapshot | Attempt record, with its sequence | A snapshot at or below the record's sequence is dropped |
| Usage sequence, and final or not | Runner. The sequence rises with each snapshot of an attempt and is kept in `runner.db`; the snapshot in the result is final and the highest | Usage snapshot | Attempt record | As above |
| Compactions, and observed or not | Adapter's Compaction events, counted by the runner; observed is the harness's declared capability | Usage snapshot | Attempt record | As above |
| Load tokens by kind, and observed or not | Adapter's Load events, summed by the runner; observed is the declared capability | Usage snapshot | Attempt record | As above |
| Outcome and kind of need | Runner, from the End reason and the validated result: `done`, `stopped` with its need, or `failed` | Result upload | Attempt record, on becoming `ended` | States move forward only |
| End time | Control plane's clock, when it first moves the attempt to `expired` or `ended` | It originates there | Attempt record | Never rewritten once set |
| Applied or fenced | Control plane | It originates there | Attempt record, on becoming `settled` | `settled` is final |
| Merged PRs and their merge times | GitHub | WorkItem controller's resync and merge webhooks | GitHub; the store caches them | Keyed by PR number |
| Issue state | GitHub | The same resync | GitHub; the store caches it | Keyed by issue number |
| Rates | Maintainer | Configuration read at start | Configuration, and each attempt's record from its grant | Read, never written; an attempt's rates are never rewritten |

**The usage snapshot.** A snapshot is the attempt's cumulative state: tokens by model and kind, compactions, load tokens by kind, the two observed flags, the sequence, and whether it is final. Because it is cumulative, the latest one alone is enough, and the control plane keeps the one with the highest sequence and never adds two together. The runner sends a snapshot as an upload keyed by attempt and sequence when the attempt's priced usage has grown by the snapshot step since the last one it sent, at the end of each round, and with the result. The step is set in the runner's configuration and is $0.50 of list-priced usage by default. Each sync answer names, for every attempt the runner reports, the usage sequence the store holds; while that is below the runner's latest, the runner sends its latest again. That is the whole acknowledgement.

**The snapshot step.** The step trades writes to the store against how much of a lost runner's usage is missed. The store writes one attempt record per snapshot, so at $0.50 it writes about two records per list-price dollar spent, a few thousand in a week of a large plan's allowance, which one SQLite file absorbs without notice. A runner that never returns loses, for each attempt it ran, at most one step plus whatever the store has not yet acknowledged, which is small beside an attempt's spend cap and does not move weekly pacing. The step is counted in dollars and not in time because spend is what the limits and measures read: an attempt that spends nothing, such as one whose round waits on a long VM test or an image build, sends nothing, and one that spends fast is snapshotted as often as its spend needs. A different value is a change to configuration.

| Considered | Outcome |
| --- | --- |
| A snapshot with every sync in which the usage changed | Rejected. A sync runs every few seconds, so each running attempt would write its record several times a minute, mostly for a few cents, to shrink a loss that is already one step |
| A snapshot on a timer | Rejected. It writes while an attempt spends nothing and bounds the loss in minutes, not dollars, so a fast-spending attempt can lose more than any step |
| Only at the end of a round and with the result | Rejected. A round of a long job can spend many dollars, all of which a lost runner would take with it, and the per-PR cap would not see them until the round ends |
| A step in priced usage, $0.50 by default | Chosen |

**Usage counts once it is in the store.** On a snapshot the control plane updates the attempt record in one transaction. The per-PR cap, the pacing and the measures read the records, so a snapshot that was received and not yet recorded is, to every limit, the same as one the runner has not yet sent, and the runner sends it again because the sync answer still names a lower sequence. When a lease expires the attempt keeps the usage it holds. What can be lost for good is the usage past the store's sequence of an attempt whose runner never returns, which is the loss already accepted for a lost runner, and the attempt is then `partial`.

**Keeping a snapshot.** The snapshot with the higher usage sequence supplies the tokens, whole, never kind by kind. A field written once (role, profile, the issues charged, the rates, the times, the settlement) is never replaced.

**When a class becomes final.** The attempt becomes `ended` when the result arrives, and `settled` when what became of the result is known: `fenced` at once for a superseded result, and `applied` in the transaction that records the last effect of a current result, before the acknowledgement. A crash after `ended` leaves the attempt `ended` with its result recorded, and the next pass repeats the effects and then settles it. A result that arrives for a `settled` attempt is acknowledged and not applied. Until then the attempt is `pending` and in no share's numerator.

### After a restore

A restore from backup loses the attempts recorded after the backup was taken, and every figure loses them with it: dollars per merged PR and the spend by charge read low for the PRs and windows they fall in, and the other figures cover fewer attempts. Nothing reconstructs them ([control-plane.md](control-plane.md#what-a-restore-loses)). The gauges the metrics store already holds keep the history up to the loss.

The API serves the same two windows and the PRs merged in the longer one. A figure for an older interval is not offered: the metrics store keeps the history of the gauges, which is what a trend needs.

### Exposure

**Metrics.** The control plane serves the function's output in the Prometheus text format on a listener of its own, apart from the API and the webhook, that no gateway routes to ([deployment.md](deployment.md#workload)). All are gauges. They are recomputed when an attempt, a PR or an issue changes and at least every five minutes, since a window's edge moves without any change. A scrape reads the last computed values. The `katl_orchestrator_` prefix below is what the code registers; renaming it to `seter_` is proposed in [human-interface.md](human-interface.md#identities-that-carry-the-name).

| Gauge | Labels | Value |
| --- | --- | --- |
| `katl_orchestrator_pr_dollars` | `pr`, `issue`, `role` | `cost_r(p)` for each PR merged in the 28-day window |
| `katl_orchestrator_merged_prs` | `window` | PRs in `P(W)` |
| `katl_orchestrator_merged_pr_dollars` | `window`, `role` | Sum of `cost_r(p)` over `P(W)` |
| `katl_orchestrator_spend_dollars` | `window`, `role`, `class` | `spend` of the attempts in `A(W)` |
| `katl_orchestrator_attempts` | `window`, `role`, `profile`, `class` | Attempts in `A(W)` |
| `katl_orchestrator_charged_dollars` | `window`, `charge` | Spend by charge |
| `katl_orchestrator_cache_read_tokens`, `katl_orchestrator_cache_write_tokens` | `window`, `role`, `profile` | The two sums of the cache ratio |
| `katl_orchestrator_compactions`, `katl_orchestrator_compaction_observed_attempts` | `window`, `role`, `profile` | The two sums of compactions per attempt |
| `katl_orchestrator_startup_dollars`, `katl_orchestrator_startup_cohort_dollars` | `window`, `role` | The two sums of the startup share |
| `katl_orchestrator_reload_dollars` | `window`, `role`, `kind` | Reload dollars after a `resume` and after a `compaction` |
| `katl_orchestrator_reload_cohort_dollars` | `window`, `role` | `spend` of `R(W)` |
| `katl_orchestrator_inexact_attempts` | `figure`, `window`, `reason`, and `pr` for the per-PR figure | Inexact attempts among those the named figure summed |

`katl_orchestrator_inexact_attempts` always has the labels `figure`, `window`, `pr` and `reason`. `figure` is `pr_dollars`, with `pr` set and `window` empty, or `merged_pr_dollars`, `spend_dollars` or `charged_dollars`, with `window` set and `pr` empty. Each such figure has a series for every reason, zeros included.

A merged PR with no attempts charged to it has a zero in `katl_orchestrator_pr_dollars` and `katl_orchestrator_merged_pr_dollars` with an empty `role`, so it appears in the dashboard's tables.

Sums are exposed and ratios are not, so a panel that groups differently still divides after it adds. The `profile` label carries the profile's text, which is the form every part outside the agent layer already uses. The per-PR gauge has one series for each role of each PR merged in 28 days, which one repository and one maintainer keep to a few hundred.

**API.** The budget read endpoint of [human-interface.md](human-interface.md) returns the same output: the windowed figures, and for one PR its attempts with the tokens, rates and dollars of each, which is the hand check laid out.

**Dashboard.** The dashboard definition lives in this repository, at `deploy/grafana/measures.json`, because it is written against the gauge names above and must change in the same commit as they do. A test fails when it names a gauge the control plane does not register. The image carries the file and the metrics listener serves it, so the definition a cluster loads is always the one that matches the running build. The handler serves it at `/grafana/measures.json`, beside the gauges at `/metrics`, and answers nothing else. The cluster repository holds only the resource that makes Grafana load it, a `GrafanaDashboard` of the Grafana operator whose `url` is that path on the listener's in-cluster service, with the scrape and the network policy that opens the listener to the scraper and the operator ([deployment.md](deployment.md#workload)). The resource sets `contentCacheDuration` to a few minutes, because the operator otherwise keeps a fetched definition for a day and a rollout would show the old dashboard against new gauges; a fetch inside the cluster costs nothing that a short cache would strain.

| Considered | Outcome |
| --- | --- |
| The operator loads the definition from the listener's URL, inside the cluster | Chosen. The definition loaded is the one the running image carries, so it changes with a rollout and with nothing else, and the cluster repository names no path or revision of this repository |
| The cluster repository takes the file from this repository through Flux, as a `GitRepository` source and a ConfigMap the `GrafanaDashboard` reads | Rejected. Flux would follow a branch or tag of this repository while the image follows its own tag, so the dashboard could name gauges the running build does not register, or miss ones it does, until both are moved together by hand, and the cluster would need a second source that tracks this repository | The dashboard has one panel per row of [Formulas](#formulas), each ratio beside its coverage and its inexact count, and a table of merged PRs with their dollars by role.

### Worked example

The fixture is one issue, #500, whose pull request #510 merged at 2026-12-10T12:00Z, with the window `W` = 2026-12-05T00:00Z to 2026-12-12T00:00Z. Its values are the expected values of the test that #34 writes. The rates are the fixture's own, in dollars per million tokens:

| Model ID | `input` | `output` | `cache_read` | `cache_write` | `cache_write_long` |
| --- | --- | --- | --- | --- | --- |
| `fixture-large` | 5 | 25 | 0.5 | 6.25 | 10 |
| `fixture-small` | 1 | 5 | 0.1 | 1.25 | 2 |

Six attempts are charged to #500. Every one ran on a single model, took the fixture's rates at its grant, and its usage is final.

| Attempt | Generation | Role | Profile | Granted | Ended | Outcome, settlement | Class |
| --- | --- | --- | --- | --- | --- | --- | --- |
| A1 | 1 | planner | `fake/large/high` | 12-08 09:00 | 12-08 09:10 | `done`, `applied` | `useful` |
| A2 | 2 | implementer | `fake/small/medium` | 12-08 09:15 | 12-08 10:40 | `failed`, `applied` (timeout, no result) | `failed` |
| A3 | 3 | triager | `fake/small/low` | 12-08 11:00 | 12-08 11:05 | `done`, `applied` | `useful` |
| A4 | 4 | implementer | `fake/large/medium` | 12-08 11:10 | 12-09 15:30 | `done`, `applied` | `useful` |
| A5 | 5 | reviewer | `fake/small/high` | 12-09 15:40 | 12-09 16:10 | `done`, `applied` | `useful` |
| A6 | 6 | implementer | `fake/large/medium` | 12-11 09:00 | 12-11 09:20 | `done`, `applied` | `useful` |

A3 is a batched ask shared between issues #498, #499, #500 and #501, so `n` is 4; the other three issues are open and have no merged PR. A6 was granted after the merge, on the reopened issue, and resumed A4's session.

| Attempt | Input | Output | Cache read | Write `short` | Write `long` | `spend` |
| --- | --- | --- | --- | --- | --- | --- |
| A1 | 2,000 | 3,000 | 40,000 | 0 | 30,000 | (2,000×5 + 3,000×25 + 40,000×0.5 + 30,000×10) ÷ 10⁶ = $0.4050 |
| A2 | 5,000 | 20,000 | 600,000 | 80,000 | 20,000 | (5,000×1 + 20,000×5 + 600,000×0.1 + 80,000×1.25 + 20,000×2) ÷ 10⁶ = $0.3050 |
| A3 | 4,000 | 2,000 | 0 | 16,000 | 0 | (4,000×1 + 2,000×5 + 16,000×1.25) ÷ 10⁶ = $0.0340 |
| A4 | 10,000 | 40,000 | 1,500,000 | 0 | 120,000 | (10,000×5 + 40,000×25 + 1,500,000×0.5 + 120,000×10) ÷ 10⁶ = $3.0000 |
| A5 | 3,000 | 6,000 | 200,000 | 50,000 | 0 | (3,000×1 + 6,000×5 + 200,000×0.1 + 50,000×1.25) ÷ 10⁶ = $0.1155 |
| A6 | 1,000 | 2,000 | 100,000 | 0 | 10,000 | (1,000×5 + 2,000×25 + 100,000×0.5 + 10,000×10) ÷ 10⁶ = $0.2050 |

**Dollars of PR #510.** #500 has no earlier merge, so `L(#510)` is the shares of the attempts granted before 12-10 12:00: A1 to A5. A6 is `open`.

`cost(#510)` = 0.4050 + 0.3050 + 0.0340 ÷ 4 + 3.0000 + 0.1155 = **$3.8340**

By role: planner $0.4050, implementer $3.3050 (A2 and A4), triager $0.0085, reviewer $0.1155. The failed attempt A2 is $0.3050 of it. One PR merged in `W`, so the dollars per merged PR are $3.8340 and the role figures are the same four numbers. No attempt is inexact. Had A1 and A2 belonged to an earlier pull request that was closed without merging, every figure would be the same.

**Windowed figures.** All six attempts ended in `W`, so `A(W)` is A1 to A6 and its `spend` is 0.4050 + 0.3050 + 0.0340 + 3.0000 + 0.1155 + 0.2050 = $4.0645.

- Spend by charge: `merged` $3.8340; `open` $0.2305, which is A6's $0.2050 and the three other shares of A3 at $0.0085 each. Together $4.0645.
- Failed-attempt share: 0.3050 ÷ 4.0645 = 7.50%.
- Cache ratio, implementer (A2, A4, A6): reads 2,200,000, writes 100,000 + 120,000 + 10,000 = 230,000, ratio 9.57. By profile: `fake/small/medium` 600,000 ÷ 100,000 = 6.00; `fake/large/medium` 1,600,000 ÷ 130,000 = 12.31.

The attempt records give the rest. A3 and A5 report neither loads nor compactions as observed; the other four report both.

| Attempt | Compactions | Load kind | Load input | Load cache read | Load write `short` | Load write `long` | Load dollars |
| --- | --- | --- | --- | --- | --- | --- | --- |
| A1 | 0 | `start` | 1,000 | 0 | 0 | 22,000 | (1,000×5 + 22,000×10) ÷ 10⁶ = $0.2250 |
| A2 | 0 | `start` | 1,000 | 18,000 | 6,000 | 0 | (1,000×1 + 18,000×0.1 + 6,000×1.25) ÷ 10⁶ = $0.0103 |
| A4 | 2 | `start` | 500 | 20,000 | 0 | 15,000 | (500×5 + 20,000×0.5 + 15,000×10) ÷ 10⁶ = $0.1625 |
| A4 | | `compaction`, both | 1,000 | 30,000 | 0 | 40,000 | (1,000×5 + 30,000×0.5 + 40,000×10) ÷ 10⁶ = $0.4200 |
| A6 | 0 | `resume` | 200 | 90,000 | 0 | 2,000 | (200×5 + 90,000×0.5 + 2,000×10) ÷ 10⁶ = $0.0660 |

- Compactions per attempt, implementer: (0 + 2 + 0) ÷ 3 = 0.67, coverage 3 of 3. For the reviewer there is no figure and the coverage is 0 of 1.
- `S(W)` and `R(W)` are both A1, A2, A4 and A6, with `spend` 0.4050 + 0.3050 + 3.0000 + 0.2050 = $3.9150, so the coverage of both shares is 3.9150 ÷ 4.0645 = 96.32%.
- Startup share: (0.2250 + 0.0103 + 0.1625) ÷ 3.9150 = 0.3978 ÷ 3.9150 = 10.16%.
- Reload share: (0.4200 + 0.0660) ÷ 3.9150 = 0.4860 ÷ 3.9150 = 12.41%.
