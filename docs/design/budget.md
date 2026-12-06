# Budget and caching

Status: draft · Part of [seter](../north-star.md)

The binding limit for an account is its plan allowance, shared by every runner signed in to it. Today that is one Claude account on the Ultra plan, whose weekly allowance has a separate limit for Fable. So the Budget controller is global and paces the week, not the hour.

Each harness account is its own pool with its own allowance and reset, and the controller paces each pool separately. The sections below describe the Claude pool, which is the only one measured so far.

**Inputs.** The list-price proxy uses attempt usage by model and token kind. The agent layer reports one cache-write count today, with a split proposed in [Cache writes by retention](#cache-writes-by-retention). The controller also uses plan usage that a harness reports to runners where available. Because Anthropic does not publish how plan usage weights models or caching, the controller calibrates the proxy from plan usage readings where the harness supplies them and from a weekly manual reading otherwise. [Plan usage](#plan-usage)

**Pacing.** Target: each pool's limit, and any separate model limit inside it, reaches about 90% at its reset. When either runs ahead, the controller steps down in this order:

1. Lower lane concurrency.
2. Move brief reviews and re-checks to their cheaper profiles; keep the strongest reviewer for risky code review.
3. Hold new unplanned work; finish work already in flight.
4. Hold all new work until the pool resets; work in flight finishes. Waiting costs nothing, and nobody is asked: a pool's allowance is a limit the maintainer set, raised in configuration ([releases.md](releases.md#bounds)).

**Per-PR caps.** Each WorkItem has a spend cap set by its lane and risk class. A worker stops at its attempt limits. Both stop a runaway attempt, like the single fix that took about 7% of the evening's spend over 54 compactions: an attempt limit leads to a handover or triage, and an item at its spend cap becomes Action needed in the spend category, the one budget escalation ([releases.md](releases.md#the-set)).

**Caching by design.**

- No model waits. Controllers wait; workers end or are resumed.
- Shared instructions first, the per-job brief last; one fixed folder per harness and role on each runner.
- Same-role attempts placed on the same runner close together when possible.
- Profile fixed per attempt, never switched inside a session.
- Cache behaviour specific to a harness is recorded with its adapter ([agent-layer.md](agent-layer.md#harness-notes)).

**Measure.** The orchestrator reports dollars per merged PR by lane and role, cache read to write ratio per role, and compactions per attempt. The inner loop is judged by dollars per merged PR together with the first-check pass rate, rounds per PR and fresh starts per PR, and the architectural review by its share of spend and the fix rounds it causes ([delivery.md](delivery.md#the-inner-loop)). It also reports overhead: startup tokens, re-read tokens and failed attempts as a share of all spend, the part that is not useful work. These replace the hand-built cost reports. [Measures](#measures) proposes how the first three and the overhead shares are computed and who reports their inputs. It replaces re-read tokens with reload tokens, one of the [changes to stated requirements](#changes-to-stated-requirements) it marks for the maintainer.

**Terms.** Check that each plan's terms cover running an unattended fleet of headless sessions on one subscription before building on it.

## Plan usage

Status of this section: proposed. Nothing is built. The sources below come from each vendor's published documentation and source code, read on 2026-12-05. None has been observed on the maintainer's accounts yet: [issues.md](issues.md#spikes) gives that observation to an Investigator, and [Still to verify](#still-to-verify) lists what it must confirm. This section answers [#3](https://github.com/katl-dev/orchestrator/issues/3).

### Requirement

The Budget controller paces each pool, and each separately limited model inside a pool, against the allowance the vendor counts. The vendor shows that allowance as bars: the share of a window used, and when the window resets. A **plan usage reading** is those bars, read by a runner without a person and without a model call. Four constraints apply:

- **Harness-neutral.** A reading reaches the control plane in neutral terms, and only the agent layer knows how a harness gives one.
- **Not an attempt.** A reading is no model turn and no role. Principle 1 forbids spending tokens to learn how many tokens are left.
- **The vendor's harness, not its private API.** The runner uses the harness's own sign-in, held for that harness, so the reading comes from a documented harness surface ([agent-layer.md](agent-layer.md#requirement)). Calling an endpoint the harness happens to call would make this repository a second client of an undocumented API.
- **Pacing never depends on a reading.** When a reading is missing, stale or malformed, pacing falls back to the priced proxy and loses accuracy, not safety.

### Sources by harness

| Harness | Surface | What it gives | Verdict |
| --- | --- | --- | --- |
| Claude Code | `/usage` sent as the prompt of a print-mode session with streaming JSON output. The assistant message that answers it carries `usage_report`, typed `SDKUsageReport` ([Agent SDK reference](https://code.claude.com/docs/en/agent-sdk/typescript)) | `rate_limits.limits`: the server's rows, each with a `kind` (`session`, `weekly_all`, `weekly_scoped`), a `group`, `percent` used from 0 to 100, `resets_at` in ISO 8601, and for a scoped row the model or surface it covers. A weekly limit for one model, such as Fable's on the Ultra plan, is a `weekly_scoped` row with that model in its scope. `rate_limits` is `null` when Claude Code could not get the plan's usage | **Chosen.** Documented, typed and complete, and it covers the separate model limit. The documentation marks the type experimental. It is attached only to a session signed in with a claude.ai credential that has a known plan type or the `user:profile` scope, on an account not billed by usage. The browser sign-in the runner holds ([agent-layer.md](agent-layer.md#claude-code)) is such a credential; a `claude setup-token` token is not, because it carries only `user:inference` |
| Claude Code | `rate_limit_event` messages in the streaming JSON of every attempt | `rate_limit_info` with `status` (`allowed`, `allowed_warning`, `rejected`), `rateLimitType` and `resetsAt`. Utilization has been reported only near a threshold, and in some versions under a `unifiedWindows` field that the SDK's types do not declare ([anthropics/claude-code#77018](https://github.com/anthropics/claude-code/issues/77018), closed as not planned) | Rejected as the source of readings: the percentage is not declared and varies by version. It is free and arrives during work, so it may later serve as a hint that a reading is due, once a declared field carries the percentage |
| Claude Code | `rate_limits` in the JSON a status line command receives ([status line](https://code.claude.com/docs/en/statusline)) | `five_hour` and `seven_day`, each with `used_percentage` and `resets_at` | Rejected. The status line runs only in an interactive session, and it has no row for a separately limited model |
| Claude Code | The OAuth usage endpoint that Claude Code itself calls | The same rows | Rejected. It is undocumented, and calling it is a direct API call with the harness's credential |
| Codex | `account/rateLimits/read` on `codex app-server` over stdio, after `initialize` and `initialized` ([app-server](https://developers.openai.com/codex/app-server)) | `rateLimits`, with `primary` and `secondary` windows, each with `usedPercent`, `windowDurationMins` and `resetsAt` in Unix seconds, and `rateLimitsByLimitId` for limits kept apart from the main one, with `limitId` and `limitName`; also `planType` and `credits` | **Chosen.** Documented in the app-server reference and in the protocol source (`RateLimitSnapshot` in [protocol.rs](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/protocol/src/protocol.rs)), whose message schema the project calls unstable. It needs a ChatGPT sign-in, which the runner holds, and refuses an API key. Each call reaches the backend's usage endpoint and makes no model request |
| Codex | `codex exec --json`, which the adapter runs | Nothing. The JSONL events carry token totals and no rate limits ([exec_events.rs](https://github.com/openai/codex/blob/rust-v0.172.0/codex-rs/exec/src/exec_events.rs)) | None available |
| Codex | `token_count` records in the session rollout files under `$CODEX_HOME/sessions` | `rate_limits` with the same windows, refreshed from each model response | Rejected. The rollout file is an internal format, and it updates only while an attempt runs, so a pool with no work in flight has no reading |

Two facts apply to both chosen sources. A window is identified by what it is, never by its slot: Codex has put a Pro account's weekly window in `primary` with `secondary` null ([openai/codex#32707](https://github.com/openai/codex/issues/32707)), so the adapter classifies a Codex window by `windowDurationMins` and a Claude row by `kind`. And a missing window means the vendor gave nothing for it, never that it is at zero.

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

**In configuration.** Each pool of [finding 1](#1-pacing-needs-a-price-for-every-model-and-a-pool-for-every-account) lists the limits it paces, each as a window with an optional scope, and the scope is matched as written against the reading's label. A configured limit that no reading row matches is reported on the budget read endpoint, so a vendor that renames a row shows as a missing limit and not as headroom. The label is the vendor's text, and it lives in configuration beside the profiles that already name harnesses, never in a controller.

**Who reads, and when.** The Budget controller wants a reading of each pool at most 30 minutes old, and one at start. When the newest is older, it names the pool in the sync answer to one runner whose adapters include the pool's harness. That runner runs the probe outside its attempt slots and uploads the reading keyed by pool and observation time. The store keeps the newest reading per pool, so a repeated or late upload changes nothing. Readings live in the store alone: after a store loss the controller asks for one at start, which the recovery table in [control-plane.md](control-plane.md#recovery-after-losing-the-store) already assumes. 30 minutes is a starting value. Each Codex read reaches the vendor's backend, and half an hour is small beside a weekly window.

### Pacing from a reading

For each configured limit, used now is the reading's figure plus the priced spend of the ledger lines that ended after the reading, converted at that limit's calibration. The **calibration** of a limit is percent of the window per list-price dollar, taken from two consecutive readings in the same window: the change in used over the priced spend of the lines that ended between them. A pair that straddles a reset, a change of `resets at`, or a pair with too little spend between them to divide by, leaves the calibration as it was. The controller keeps the last calibration per limit in the store, as it already does for the manual one.

This replaces the weekly manual calibration for a pool whose harness has the capability. The manual calibration remains the fallback for a pool whose harness lacks it, and for any pool whose newest reading is older than four hours or whose limit has no matching row. Then the controller uses the last calibration with ledger sums alone, as today's design does. A reading below the one before it in the same window is accepted, because the vendor's figure is the one that binds.

The proxy and dollars per merged PR use list-price spend. Plan usage readings determine how close each pool is to its limit. [Measures](#measures)

### Alternatives

| Considered | Outcome |
| --- | --- |
| Read plan usage passively from each attempt's stream | Rejected. Neither harness declares the percentage there: Claude Code's `rate_limit_event` does not, and Codex's `exec` stream has none. A pool with no work in flight would also have no reading |
| A probe per pool on a timer in the runner | Rejected. Every runner signed in to the pool would probe it, and the timing would belong to each runner. The controller owns when a pool needs reading and asks one runner |
| Call the vendors' usage endpoints from the runner or the control plane | Rejected. They are undocumented, and calling them would make the orchestrator a client of a provider API with the harness's credential |
| Pacing on the priced proxy alone, with a weekly manual calibration | Kept as the fallback. Both harnesses have a documented source, so neither pool has to rely on it |

### Still to verify

These are the Investigator's checks for [#3](https://github.com/katl-dev/orchestrator/issues/3) on the maintainer's accounts. If any check fails, that harness does not declare the capability, and its pool uses the fallback until it passes.

- **Claude Code:** `/usage` in print mode returns `usage_report` with `rate_limits` on the runner's browser sign-in. It makes no model request and adds nothing to the account's usage. The Ultra plan's Fable limit appears as a `weekly_scoped` row naming the model. The minimum CLI version that attaches the field is noted with the adapter.
- **Codex:** a probe that writes `initialize`, `initialized` and `account/rateLimits/read` to the app-server's stdin gets an answer that is not empty and then exits. Some clients wait after `initialize` because an early read has come back empty. Which windows the maintainer's plan reports, and whether any limit sits in `rateLimitsByLimitId`.
- **Both:** a reading taken before and after one recorded attempt moves by an amount consistent with that attempt's priced usage, which checks the calibration rule on real numbers.

## Measures

Status of this section: partly built. Built and exercised with recorded fixtures, including the [worked example](#worked-example): `agent.Price` with `cache_write_long` and its start-up check, `agent.Tokens` and the pricing of them, and in `measures` and `deploy/grafana` the function, the gauges, the handler for `/metrics` and `/grafana/measures.json`, and the dashboard. Not built: `agent.Usage` still has one cache-write count, there are no Load events, no production writer records the ledger or attempt rows, nothing caches lines or triggers a recompute, no binary opens the listener, and the API has only `Ping`. The section defines the measures that [#34](https://github.com/katl-dev/orchestrator/issues/34) exposes: dollars per merged PR by lane and role, cache read to write ratio per role, compactions per attempt, and the startup, reload and failed-attempt shares. The other inner-loop and review measures named above are not defined here. The reporting and build plans below refer to the earlier control-plane ledger proposal. The production storage and recovery design is tracked in [#143](https://github.com/katl-dev/orchestrator/issues/143).

### Requirement

The maintainer must be able to take one merged pull request, read each attempt's tokens, applied rates and spend, and reproduce the dashboard's figure by hand. The stored rates let the maintainer check each attempt's recorded dollars before summing the shares charged to the PR. So every figure is a stated function of records that a named part produces and keeps, a report that arrives twice or late changes nothing, and a figure that cannot be measured for some attempts says how much of the spend it covers and never shows a silent zero.

Nothing outside the agent layer may know which harness ran an attempt, so every input is a harness-neutral event or a declared capability. The events carry no tool calls, so nothing that needs to know which file a model read is measurable. [Agent limits](agent-layer.md#limits)

The model table supplies rates for new accounting. Each attempt's accounting keeps the applied rates with tokens and spend, so price changes affect future accounting while preserving historical figures.

| Considered | Outcome |
| --- | --- |
| Counters incremented as usage arrives (`spend_total{lane,role}`), with rates and ratios computed by the dashboard | Rejected. A counter restarts with the pod, counts a replayed report twice unless it keeps its own record of what it has seen, and attributes spend at the moment it arrives, while dollars per merged PR attributes it at the merge, to attempts that may have ended weeks earlier. A dollar-only counter also discards the per-attempt tokens that deliberate repricing requires. |
| Dashboard queries over the store's tables | Rejected. The dashboard would hold the formulas, in a query language, where no test in this repository reaches them, and the store's schema would become an interface of the cluster repository. |
| One pure function from records to figures, whose output is exposed as gauges | Chosen. A repeat is a no-op because the function reads state and counts no events. The same function computes the fixture's expected values in a test, serves the API and fills the gauges. |

### Records

The function reads four kinds of record. The line represents an attempt's charge to an issue in the measures input. The production storage and recovery design for these records is tracked in [#143](https://github.com/katl-dev/orchestrator/issues/143).

| Record | Holds | Kept in |
| --- | --- | --- |
| Ledger line | One per attempt and issue it is charged to: attempt ID, generation, role, profile, lane, the number of issues `n` the attempt is shared between and which of them is primary, state, outcome, kind of need, grant and end times, tokens by model and kind, applied rates by model, recorded spend, the usage sequence and whether the usage is final | Production storage tracked in [#143](https://github.com/katl-dev/orchestrator/issues/143) |
| Attempt row | One per attempt: compactions and whether they were observed, load tokens by kind and whether they were observed, the sequence of the snapshot they came from | The store only |
| Merged pull request | Number, the issue of its WorkItem, merge time | GitHub |
| Issue state | Open or closed | GitHub |

**An attempt has one set of facts.** An attempt charged to several issues has a line on each. The line on the lowest-numbered issue is its **primary line**, and an attempt charged to one issue has only that. The measures read an attempt's state, outcome, times, tokens, applied rates, spend and usage sequence from its primary line, joined by attempt ID, and read from another line only what belongs to the share: the issue, its lane and `n`. An attempt therefore ends at one instant and falls in one window whichever line a figure reaches it through. Counts of attempts, tokens and compactions are taken once per attempt, from primary lines. Dollars are charged per line, each line bearing `1/n` of the attempt's spend.

**Role, profile and lane come from the line.** The role is the role template the attempt ran as and the profile is the one it ran on, both written at the grant. The lane is the lane the Scope controller's admission rule gave the issue when the lease was granted, written on the line at the grant, so a later label change moves no earlier spend and a rebuild needs no label history. A line on an issue that no lane selects, and every line on the issue kept for attempts that serve no issue, has the lane `none`. The lane of a merged PR is the lane on the latest line charged to it, by generation, and all of that PR's spend is reported under it.

**Spend of an attempt.** For attempt `a`, `spend(a)` is the dollar amount on its primary line. The proposed writer computes it when accepting a usage snapshot by summing tokens × applied rate ÷ 1,000,000 over models and token kinds, using the kinds of [Cache writes by retention](#cache-writes-by-retention). It records that amount alongside the tokens and rates. The measures read the amount as recorded, and a configuration change applies to future attempts. `spend_r` restricts a sum to attempts of role `r`.

**Inexact attempts.** An attempt's spend is inexact when any of these holds, and each is counted under its reason:

| Reason | Condition | What the recorded spend represents |
| --- | --- | --- |
| `missing` | The line has no usage: the lease expired before any snapshot reached the ledger | Zero, a lower bound |
| `partial` | The line has usage that is not final: the lease expired, or the stream ended without its closing totals | The last snapshot the ledger holds, a lower bound |
| `unpriced` | A model the attempt used has no recorded rate. An explicit zero rate counts as a rate | The proposed writer leaves an unpriced model out of its calculation, giving a lower bound. When the line already holds spend and lacks rates, the measures still count the recorded amount |
| `retention` | The line has cache writes whose retention the harness did not state | Those tokens are priced at the higher of the model's two write rates, an upper bound |

Every dollar figure is published with the number of inexact attempts among exactly the attempts it summed, by reason. A figure whose count is zero is exact at list price.

### Classes and charges

Each attempt has one **class**, which says what became of it. It is the first row that matches its primary line, so no attempt has two.

| Class | Primary line | Counts as failed |
| --- | --- | --- |
| `running` | State `open` | Not in any windowed figure: it has not ended |
| `lost` | State `expired`: the lease ran out and no result has arrived | Yes |
| `pending` | State `ended`: a result arrived and its effects are not yet confirmed | No; it is normally seconds old |
| `superseded` | State `settled`, as `fenced`: the result was recorded for its usage and not applied | Yes, whatever the result said, a need included |
| `failed` | State `settled`, as `applied`, with outcome `failed`: the harness ended without a result the schema accepts, on an error, a limit or a timeout | Yes |
| `stopped` | State `settled`, as `applied`, with outcome `stopped`: a valid result that carries a need | No. Its work is kept and it says what is missing ([issues.md](issues.md#why-an-attempt-stops)). It is reported as its own class, so the maintainer can add it to the failed share when judging |
| `useful` | State `settled`, as `applied`, with outcome `done` | No |

The `settled` state is an amendment to the ledger ([control-plane.md](control-plane.md#amendments-from-the-budget-measures)). Without it the ledger says that a result arrived and cannot say whether it was applied, and a crash between the two leaves that unknowable.

Each line has one **charge**, which says what its share of spend was spent toward. It is the first row that matches:

| Charge | Condition |
| --- | --- |
| `merged` | The line's issue has a merged PR whose merge time is later than the line's grant. The line is attributed to the earliest such PR |
| `unattributed` | The line is on the issue the App keeps for attempts that serve no issue |
| `abandoned` | The issue is closed |
| `open` | Otherwise: the issue is open and nothing granted since its last merge has merged |

The order makes the charges exclusive. A line that an earlier merge already claimed stays `merged` when its issue is reopened, and only the lines granted after that merge are `open`. The merged PRs of an issue are the merged pull requests whose head branch is its WorkItem's branch, which is how [control-plane.md](control-plane.md#fields-and-their-sources) already finds an item's pull request. Grant times are the control plane's and merge times are GitHub's; the comparison tolerates the difference between the two clocks because no lease is granted on an item whose PR is queued or merging.

**Which attempts count toward a merged PR.** All lines on the PR's issue that were granted after the issue's previous merge, or since the ledger began when there is none, and before this merge:

| Case | Counted toward the merged PR |
| --- | --- |
| Attempts of every role: planner, implementer, debugger, reviewers, re-checker, triager, journeys | Yes. Each is a line on the issue |
| Failed, lost, superseded and stopped attempts | Yes, at whatever usage the ledger holds. A PR costs what was spent to get it merged |
| Attempts on an earlier PR for the same issue that was closed without merging | Yes. Attribution reads the issue's ledger, and the closed PR is not a merge |
| An issue reopened after a merge | Lines granted after that merge count toward its next merged PR and are `open` until there is one |
| A batched ask shared between `n` issues | `1/n` of its spend to each, the equal share of the ledger design |
| An attempt that serves no issue | No. It is `unattributed` and appears in the window's spend by charge |
| An attempt granted on the issue after its last merge | No. It is `open`, or `abandoned` once the issue closes |
| An issue closed without a merged PR of its own branch | Its lines are `abandoned` and count toward no PR |

### Formulas

A window `W` is a half-open interval of the control plane's clock. Two are computed, the trailing 7 days and the trailing 28 days, each ending now. `A(W)` is the set of attempts whose primary line ended in `W`, by its end time, which excludes `running` attempts. `P(W, l)` is the set of PRs merged in `W` whose lane is `l`. For a merged PR `p`, `L(p)` is the set of lines with charge `merged` attributed to `p`.

The two cohorts differ on purpose. Dollars per merged PR is grouped by when the PR merged and reaches back to attempts of any age. Every other figure is grouped by when the attempt ended.

| Measure | Numerator | Denominator | Grouping |
| --- | --- | --- | --- |
| Dollars of one merged PR, `cost(p)` | Sum over lines in `L(p)` of `spend(a) ÷ n` | 1 | PR, and role |
| Dollars per merged PR | Sum over `p` in `P(W, l)` of `cost_r(p)` | The number of PRs in `P(W, l)`, the same for every role | Window, lane, role |
| Cache read to write ratio | Cache-read tokens of the attempts in `A(W)` | Their cache-write tokens of every retention | Window, role, and role with profile |
| Compactions per attempt | Compactions of the attempts in `A(W)` whose compactions were observed | The number of those attempts | Window, role, and role with profile |
| Failed-attempt share | `spend` of the attempts in `A(W)` of class `lost`, `superseded` or `failed` | `spend` of all attempts in `A(W)` | Window, and role |
| Startup share | Startup dollars of the attempts in `S(W)` | `spend` of the attempts in `S(W)` | Window, and role |
| Reload share | Reload dollars of the attempts in `R(W)`, after a resume and after a compaction | `spend` of the attempts in `R(W)` | Window, and role |
| Spend by charge | Sum over lines whose attempt is in `A(W)` of `spend(a) ÷ n` | None; it is a sum | Window, lane, charge |

Notes that the table cannot carry:

- **Dollars per merged PR.** Because the denominator counts every merged PR of the lane, a role that ran on only some of them is averaged over all, and the role figures of a lane add up to the lane's dollars per merged PR. A lane with no merged PR in the window has no figure, and its spend is visible in the spend by charge.
- **Cache ratio.** It is a ratio of token counts, not dollars. A role's figure sums the reads and the writes of all its profiles and divides once; it is never an average of per-profile ratios, and a profile with reads and no writes still adds its reads. When the summed writes are zero the ratio is undefined and no value is shown. The two sums are exposed, so the division happens after aggregation wherever it is done.
- **Compactions.** Observed means the attempt ran on a harness with the compaction events capability and its attempt row exists. An observed attempt with none counts as a confirmed zero. The figure is shown with its coverage: observed attempts over all attempts in `A(W)` for the same grouping.
- **Startup and reload cohorts.** `S(W)` is the attempts in `A(W)` whose loads were observed, whose attempt row exists, whose spend is exact and whose startup input-side tokens have recorded rates. `R(W)` is those of `S(W)` whose reload input-side tokens have recorded rates and whose compactions were also observed, so an empty compaction load denotes a measured zero. Each share has one cohort for its numerator and its denominator, so an attempt is in a share once or not at all, and each is shown with its coverage: the `spend` of its cohort over the `spend` of `A(W)`. The requirement's "share of all spend" is this share together with its coverage ([Changes to stated requirements](#changes-to-stated-requirements)).
- **The shares overlap.** A failed attempt's startup is in both the failed and the startup share, so the three do not add up to a total overhead, and none is published.
- **Spend by charge** accounts for every dollar of a window once: its charges sum to the `spend` of `A(W)`.

### Startup and reload tokens

**Definition.** A **load** is one model request whose input is context the attempt had to be given before it could continue, as opposed to context it built up by working. There are three kinds:

| Kind | The request | What its input is |
| --- | --- | --- |
| `start` | The first request of an attempt that starts a fresh session | Role instructions, tool definitions and the brief |
| `resume` | The first request of an attempt that continues an earlier session | The same, and the earlier session's transcript |
| `compaction` | The first request after each compaction | The same, and the summary that replaced the transcript |

The load tokens of a request are its input side: uncached input, cache reads and cache writes of each retention. Its output is work and is not counted. **Startup tokens** are the load tokens of kind `start`. **Reload tokens** are those of kinds `resume` and `compaction`. Startup and reload dollars use the rates recorded for those models on the attempt's primary line. Both are subsets of the attempt's usage, never additions to it.

This is what an attempt pays to be an attempt, which is the cost the north star's risk about fresh attempts asks about: it grows with the number of attempts, resumes and compactions and not with the work. It counts only the first request, so tokens that a load wrote to the cache and later requests read back are ordinary usage. A warm cache makes a load cheap and a cold one makes it expensive, which is the effect the caching rules above are meant to produce and what the figure should show.

**Who reports it.** The agent layer, as a Load event for each such request ([agent-layer.md](agent-layer.md#usage-for-the-measures)). An adapter can do so only when its harness reports usage per model request, which is a new declared capability, request usage. The compaction kind also needs the compaction events capability.

**Fallback.** A harness without request usage emits no Load events, and the runner reports the attempt's loads as not observed. Nothing is estimated in their place: the attempt is left out of `S(W)` and `R(W)`, and the coverage of both shares falls by its spend. A harness with request usage and no compaction events has its startup measured and is left out of the reload share alone. An ask that is a single model call is all load by this definition; whether an ask is an attempt at all is open in [#37](https://github.com/katl-dev/orchestrator/issues/37), and until it is settled an ask reports its loads as not observed.

**What cannot be measured.** The stated requirement names re-read tokens, and [runner.md](runner.md) describes them as files re-read by a fresh attempt. That needs to know which files a model read and whether an earlier attempt had read them, and the events carry no tool calls by design. It is not measured, and reload tokens replace it: they are what the background measurement called rereading after compaction, extended to a resume. What a fresh attempt spends rediscovering the repository is not separable from its work; the inner-loop measure of fresh starts per PR, read beside dollars per merged PR, is the evidence for it.

### Cache writes by retention

**Cache writes are split by retention.** A provider may charge more for a cache entry it keeps longer. Anthropic's published rates are 1.25 times the input rate for a five-minute entry and 2 times for a one-hour entry, and one request can write both ([prompt caching](https://platform.claude.com/docs/en/build-with-claude/prompt-caching)). Every cache write in kindling's recorded Claude Code streams (`kindling/internal/agent/testdata`) is a one-hour write, and cache writes were 46% of the measured team's spend, so one count at one rate misprices the largest kind of token by more than a third in one direction or the other.

Usage therefore has six token kinds for each model: input, output, cache read, and cache write `short`, `long` and `unstated`. Every cache-write token is in exactly one of the three. `short` is the provider's standard retention and `long` any extended one; the names are harness-neutral and the adapter maps its harness's terms onto them. `unstated` is for a count whose retention the stream did not give, and an adapter that knows its harness writes at one retention reports that kind and never `unstated`.

**One reconciliation rule, in the adapter.** A stream can give cache writes more than once and in more than one form, for example per request with the split and again in closing totals without it. The adapter keeps, for each model, three running values: the largest combined count any source has given, and the largest `short` and largest `long` any source that gives the split has given. It reports `short` and `long` as those values and `unstated` as the combined count less both, or zero if that is negative, in which case the combined count is their sum. A token reported with its retention by one source and without it by another is thus counted once, as the retention it was given. Only a stream that never states a retention yields `unstated` tokens.

**The price table** gains one rate. `cache_write` keeps its meaning as the rate for `short`, and `cache_write_long` is the rate for `long`. A model that has a `cache_write` rate must state `cache_write_long`, even when the two are equal, and its absence is a start-up error, because an omitted rate is zero and would price the dearer kind at nothing. `unstated` tokens are priced at the higher of the two and make the attempt inexact, with the reason `retention`.

### Reporting contract

Each field has one producer. Everything travels in the runner's sync and its keyed uploads ([deployment.md](deployment.md#transport-and-routes)); no new call shape is needed.

| Field | Produced by | Reaches the control plane | Kept | A repeat |
| --- | --- | --- | --- | --- |
| Role, profile, generation, grant time | Control plane, at the grant | It originates there | Ledger line, written `open` before the lease is granted | The line is keyed by attempt ID; an equal write is a no-op |
| Lane | Scope controller's admission rule, read at the grant | It originates there | Ledger line | As above; the lane on a line is never rewritten |
| `n` and the primary issue | The controller that batches the ask | It originates there | Every line of the attempt | As above |
| Tokens by model and kind | Adapter, as cumulative Usage events; the runner fills in the configured model where the stream names none | Usage snapshot | Ledger line, with its sequence | A snapshot at or below the line's sequence is dropped |
| Usage sequence, and final or not | Runner. The sequence rises with each snapshot of an attempt and is kept in `runner.db`; the snapshot in the result is final and the highest | Usage snapshot | Ledger line | As above |
| Compactions, and observed or not | Adapter's Compaction events, counted by the runner; observed is the harness's declared capability | Usage snapshot | Attempt row | The row is keyed by attempt ID and keeps the snapshot with the higher sequence |
| Load tokens by kind, and observed or not | Adapter's Load events, summed by the runner; observed is the declared capability | Usage snapshot | Attempt row | As above |
| Outcome and kind of need | Runner, from the End reason and the validated result: `done`, `stopped` with its need, or `failed` | Result upload | Ledger line, on becoming `ended` | Lines move forward only |
| End time | Control plane's clock, when it first moves the primary line to `expired` or `ended` | It originates there | Primary line; other lines copy it | Never rewritten once set |
| Applied or fenced | Ledger writer | It originates there | Ledger line, on becoming `settled` | `settled` is final |
| Merged PRs and their merge times | GitHub | WorkItem controller's resync and merge webhooks | GitHub; the store caches them | Keyed by PR number |
| Issue state | GitHub | The same resync | GitHub; the store caches it | Keyed by issue number |
| Applied rates and spend | Ledger writer, from the accepted usage and the attempt's historical rates supplied by configuration | They originate there | Ledger line with the accepted tokens and usage sequence | A replay keeps the existing accounting |

**The usage snapshot.** A snapshot is the attempt's cumulative state: tokens by model and kind, compactions, load tokens by kind, the two observed flags, the sequence, and whether it is final. Because it is cumulative, the latest one alone is enough, and the control plane keeps the one with the highest sequence and never adds two together. The runner sends a snapshot as an upload keyed by attempt and sequence when the attempt's priced usage has grown by a configured step since the last one it sent, at the end of each round, and with the result. Each sync answer names, for every attempt the runner reports, the usage sequence the ledger holds; while that is below the runner's latest, the runner sends its latest again. That is the whole acknowledgement, and it needs no memory in the control plane: after a store loss the answer is read from the ledger.

**Accounting follows the accepted snapshot.** The measures read the tokens, applied rates and spend recorded together for the accepted sequence. A lease expiry preserves the accounting already recorded. If the runner never returns, usage past the accepted sequence can be lost and the line is then `partial`.

**Merging a line.** The more advanced state takes precedence. Between versions in the same state, the higher sequence supplies the full snapshot and its accounting at the attempt's rates. Equal or older sequences, expiry and configuration edits preserve the accounting already recorded. Fields written once include role, profile, lane, `n`, the times and settlement.

**One end time for a batched attempt.** The writer moves the primary line first and reads its end time back from the body GitHub returns. The other lines are then written with that time, and a retry reads it from the primary line again and never from the clock. Until the other lines catch up they lag in state, which the measures do not see because they read the attempt's facts from the primary line.

**When a class becomes final.** The line becomes `ended` when the result arrives, as today, and `settled` when what became of the result is known: `fenced` at once for a superseded result, and `applied` as the last GitHub write before the acknowledgement, after every effect of a current result is made. A crash after `ended` leaves the line `ended`, the runner still holds the unacknowledged result, and the replay repeats the effects and then writes `settled`, which is a forward move and so is not swallowed as an equal write. An `ended` line that no runner reports is settled as `fenced` when the item's lease grace period has passed, and a result that arrives for a `settled` line is acknowledged and not applied. Until then the attempt is `pending` and in no share's numerator.

### After losing the store

The production recovery design is tracked in [#143](https://github.com/katl-dev/orchestrator/issues/143). A restore can lose accounting recorded after the backup. For the records available to measures, compactions per attempt and the startup and reload shares still report coverage from the attempt rows they can join.

The earlier ledger recovery proposal used two reads, reflecting the different inputs needed for the rolling windows and merged PR attribution:

- **By time, for the windowed figures.** List the repository's issue comments updated since the start of the longest window and take the lines whose end time falls in the window. A line that ended in the window is in a comment updated at or after its end, so the listing misses none. It also returns later lines, which the end time filters out.
- **By issue, for the merged PRs.** List the pull requests merged in the longest window. For each, read the whole ledger of its issue, however old its comments, and the issue's earlier merged PRs, which give the previous merge that bounds the attribution even when it is older than any window. An attempt recorded last month on an issue whose PR merged today is found this way and not by the first read.

The API serves the same two windows and the PRs merged in the longer one. A figure for an older interval is not offered: the metrics store keeps the history of the gauges, which is what a trend needs.

### Exposure

**Metrics.** The control plane serves the function's output in the Prometheus text format on a listener of its own, apart from the API and the webhook, that no gateway routes to ([deployment.md](deployment.md#workload)). All are gauges. They are recomputed when a cached line, PR or issue changes and at least every five minutes, since a window's edge moves without any change. A scrape reads the last computed values. The `katl_orchestrator_` prefix below is what the code registers; renaming it to `seter_` is proposed in [human-interface.md](human-interface.md#identities-that-carry-the-name).

| Gauge | Labels | Value |
| --- | --- | --- |
| `katl_orchestrator_pr_dollars` | `pr`, `issue`, `lane`, `role` | `cost_r(p)` for each PR merged in the 28-day window |
| `katl_orchestrator_merged_prs` | `window`, `lane` | PRs in `P(W, l)` |
| `katl_orchestrator_merged_pr_dollars` | `window`, `lane`, `role` | Sum of `cost_r(p)` over `P(W, l)` |
| `katl_orchestrator_spend_dollars` | `window`, `role`, `class` | `spend` of the attempts in `A(W)` |
| `katl_orchestrator_attempts` | `window`, `role`, `profile`, `class` | Attempts in `A(W)` |
| `katl_orchestrator_charged_dollars` | `window`, `lane`, `charge` | Spend by charge |
| `katl_orchestrator_cache_read_tokens`, `katl_orchestrator_cache_write_tokens` | `window`, `role`, `profile` | The two sums of the cache ratio |
| `katl_orchestrator_compactions`, `katl_orchestrator_compaction_observed_attempts` | `window`, `role`, `profile` | The two sums of compactions per attempt |
| `katl_orchestrator_startup_dollars`, `katl_orchestrator_startup_cohort_dollars` | `window`, `role` | The two sums of the startup share |
| `katl_orchestrator_reload_dollars` | `window`, `role`, `kind` | Reload dollars after a `resume` and after a `compaction` |
| `katl_orchestrator_reload_cohort_dollars` | `window`, `role` | `spend` of `R(W)` |
| `katl_orchestrator_inexact_attempts` | `figure`, `window`, `reason`, and `pr` for the per-PR figure | Inexact attempts among those the named figure summed |

`katl_orchestrator_inexact_attempts` always has the labels `figure`, `window`, `pr` and `reason`. `figure` is `pr_dollars`, with `pr` set and `window` empty, or `merged_pr_dollars`, `spend_dollars` or `charged_dollars`, with `window` set and `pr` empty. Each such figure has a series for every reason, zeros included.

A merged PR with no lines charged to it has a zero in `katl_orchestrator_pr_dollars` and `katl_orchestrator_merged_pr_dollars` with an empty `role`, so it appears in the dashboard's tables.

Sums are exposed and ratios are not, so a panel that groups differently still divides after it adds. The `profile` label carries the profile's text, which is the form every part outside the agent layer already uses. The per-PR gauge has one series for each role of each PR merged in 28 days, which one repository and one maintainer keep to a few hundred.

**API.** The budget read endpoint of [human-interface.md](human-interface.md) returns the same output: the windowed figures, and for one PR its lines with their recorded tokens, applied rates and dollars for the hand check.

**Dashboard.** The dashboard definition lives in this repository, at `deploy/grafana/measures.json`, because it is written against the gauge names above and must change in the same commit as they do. A test fails when it names a gauge the control plane does not register. The image carries the file and the metrics listener serves it, so the definition a cluster loads is always the one that matches the running build. The handler serves it at `/grafana/measures.json`, beside the gauges at `/metrics`, and answers nothing else. The cluster repository holds only the resource that makes Grafana load it, a `GrafanaDashboard` of the Grafana operator pointing at that URL, with the scrape and the network policy for the listener ([deployment.md](deployment.md#workload)). The dashboard has one panel per row of [Formulas](#formulas), each ratio beside its coverage and its inexact count, and a table of merged PRs with their dollars by role.

### Worked example

The fixture is one issue, #500 in lane `b`, whose pull request #510 merged at 2026-12-10T12:00Z, with the window `W` = 2026-12-05T00:00Z to 2026-12-12T00:00Z. The test uses the recorded dollar amounts shown below. The fixture's ledger lines carry these applied rates in dollars per million tokens.

| Model ID | `input` | `output` | `cache_read` | `cache_write` | `cache_write_long` |
| --- | --- | --- | --- | --- | --- |
| `fixture-large` | 5 | 25 | 0.5 | 6.25 | 10 |
| `fixture-small` | 1 | 5 | 0.1 | 1.25 | 2 |

Six attempts have a line on #500. Every one ran on a single model, and its usage is final.

| Attempt | Generation | Role | Profile | Granted | Ended | Outcome, settlement | Class |
| --- | --- | --- | --- | --- | --- | --- | --- |
| A1 | 1 | planner | `fake/large/high` | 12-08 09:00 | 12-08 09:10 | `done`, `applied` | `useful` |
| A2 | 2 | implementer | `fake/small/medium` | 12-08 09:15 | 12-08 10:40 | `failed`, `applied` (timeout, no result) | `failed` |
| A3 | 3 | triager | `fake/small/low` | 12-08 11:00 | 12-08 11:05 | `done`, `applied` | `useful` |
| A4 | 4 | implementer | `fake/large/medium` | 12-08 11:10 | 12-09 15:30 | `done`, `applied` | `useful` |
| A5 | 5 | reviewer | `fake/small/high` | 12-09 15:40 | 12-09 16:10 | `done`, `applied` | `useful` |
| A6 | 6 | implementer | `fake/large/medium` | 12-11 09:00 | 12-11 09:20 | `done`, `applied` | `useful` |

A3 is a batched ask shared between issues #498, #499, #500 and #501, so `n` is 4 and its primary line is on #498; the other three issues are open in lane `b` and have no merged PR. A6 was granted after the merge, on the reopened issue, and resumed A4's session.

| Attempt | Input | Output | Cache read | Write `short` | Write `long` | Recorded spend and its calculation |
| --- | --- | --- | --- | --- | --- | --- |
| A1 | 2,000 | 3,000 | 40,000 | 0 | 30,000 | (2,000×5 + 3,000×25 + 40,000×0.5 + 30,000×10) ÷ 10⁶ = $0.4050 |
| A2 | 5,000 | 20,000 | 600,000 | 80,000 | 20,000 | (5,000×1 + 20,000×5 + 600,000×0.1 + 80,000×1.25 + 20,000×2) ÷ 10⁶ = $0.3050 |
| A3 | 4,000 | 2,000 | 0 | 16,000 | 0 | (4,000×1 + 2,000×5 + 16,000×1.25) ÷ 10⁶ = $0.0340 |
| A4 | 10,000 | 40,000 | 1,500,000 | 0 | 120,000 | (10,000×5 + 40,000×25 + 1,500,000×0.5 + 120,000×10) ÷ 10⁶ = $3.0000 |
| A5 | 3,000 | 6,000 | 200,000 | 50,000 | 0 | (3,000×1 + 6,000×5 + 200,000×0.1 + 50,000×1.25) ÷ 10⁶ = $0.1155 |
| A6 | 1,000 | 2,000 | 100,000 | 0 | 10,000 | (1,000×5 + 2,000×25 + 100,000×0.5 + 10,000×10) ÷ 10⁶ = $0.2050 |

**Dollars of PR #510.** #500 has no earlier merge, so `L(#510)` is the lines granted before 12-10 12:00: A1 to A5. A6 is `open`.

`cost(#510)` = 0.4050 + 0.3050 + 0.0340 ÷ 4 + 3.0000 + 0.1155 = **$3.8340**

By role: planner $0.4050, implementer $3.3050 (A2 and A4), triager $0.0085, reviewer $0.1155. The failed attempt A2 is $0.3050 of it. Lane `b` has one merged PR in `W`, so its dollars per merged PR are $3.8340 and the role figures are the same four numbers. No attempt is inexact. Had A1 and A2 belonged to an earlier pull request that was closed without merging, every figure would be the same.

**Windowed figures.** All six attempts ended in `W`, so `A(W)` is A1 to A6 and its `spend` is 0.4050 + 0.3050 + 0.0340 + 3.0000 + 0.1155 + 0.2050 = $4.0645.

- Spend by charge, lane `b`: `merged` $3.8340; `open` $0.2305, which is A6's $0.2050 and the three other shares of A3 at $0.0085 each. Together $4.0645.
- Failed-attempt share: 0.3050 ÷ 4.0645 = 7.50%.
- Cache ratio, implementer (A2, A4, A6): reads 2,200,000, writes 100,000 + 120,000 + 10,000 = 230,000, ratio 9.57. By profile: `fake/small/medium` 600,000 ÷ 100,000 = 6.00; `fake/large/medium` 1,600,000 ÷ 130,000 = 12.31.

The attempt rows give the rest. A3 and A5 report neither loads nor compactions as observed; the other four report both.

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

### Build order

**What #34 builds.** The record types, measures function, gauges, metrics handler and dashboard are exercised against fixtures. The agent layer's configuration includes the `cache_write_long` rate and its start-up check. The worked example meets #34's completion criterion by reproducing the dashboard's hand-computed figure using recorded spend and rates. The merged store and reconcile framework let #34 be completed with fixtures while live data awaits the producers below. Recomputing figures when a cached line, PR or issue changes and every five minutes belongs with the store's cache of lines. The read of one PR's figures through the API belongs with the other budget reads. [#26](https://github.com/katl-dev/orchestrator/issues/26) · [#40](https://github.com/katl-dev/orchestrator/issues/40)

**What must land before the dashboard shows live data.** Checked against the tracker on 2026-12-05.

| Input | Produced by | Open issue |
| --- | --- | --- |
| Usage split by retention, Load events, the request usage capability, and the conformance fixtures for them | Agent layer and its adapters | None. The adapters merged with one cache-write count ([#59](https://github.com/katl-dev/orchestrator/pull/59), [#60](https://github.com/katl-dev/orchestrator/pull/60)). This needs an issue, and until it lands every attempt's writes are one kind and both context shares have no coverage |
| The sync, its answer naming the ledger's usage sequence, and leases | Runner and Runner controller | [#28](https://github.com/katl-dev/orchestrator/issues/28) |
| Usage snapshots as keyed uploads, with compactions and loads | Runner | [#29](https://github.com/katl-dev/orchestrator/issues/29) |
| The result upload with outcome, need and final usage | Runner's delivery job | [#31](https://github.com/katl-dev/orchestrator/issues/31) |
| Ledger lines: the writer, the line at the grant, recorded accounting, `settled`, the primary line of a batched attempt | Control plane | None names the ledger writer. [runner.md](runner.md#pushes-and-fencing) designs the fence it enforces and [#16](https://github.com/katl-dev/orchestrator/issues/16) the marker its comments carry; [#32](https://github.com/katl-dev/orchestrator/issues/32), the first controller to grant a lease, cannot be done without it. This needs an issue of its own or a place in #32 |
| That a ledger comment is still the App's | The editor fields of GitHub's API | [#65](https://github.com/katl-dev/orchestrator/issues/65), and [#67](https://github.com/katl-dev/orchestrator/issues/67) for the admission rule it feeds |
| Merged PRs, their issues and issue state | The App's cached resync, and the WorkItem controller that maps a PR to its item | [#27](https://github.com/katl-dev/orchestrator/issues/27), [#32](https://github.com/katl-dev/orchestrator/issues/32) |
| The lane on a line | Scope controller's admission rule; the first lane's selector in the WorkItem controller before that | [#38](https://github.com/katl-dev/orchestrator/issues/38), [#32](https://github.com/katl-dev/orchestrator/issues/32) |
| `n` and the primary issue of a batched ask | Decisions and batched asks | [#37](https://github.com/katl-dev/orchestrator/issues/37) |
| A record on GitHub for attempts that serve no issue | Release design | Designed in [releases.md](releases.md#the-record-on-github) for [#64](https://github.com/katl-dev/orchestrator/issues/64): a release's attempts are charged to its release issue. Built with the Release controller ([#43](https://github.com/katl-dev/orchestrator/issues/43)) |
| The scrape, the listener's network policy and the dashboard resource | The cluster repository | [#33](https://github.com/katl-dev/orchestrator/issues/33) |
| How many attempt rows a store loss costs | Store backup | None. [deployment.md](deployment.md#store-and-backup) proposes an hourly volsync backup, which loses the rows of up to the last hour, or all of them if the Ceph cluster is lost |

Dollars per merged PR from live data needs the rows for #28, #29, #31, #27, #32 and the ledger writer. The context shares need the agent-layer row as well. The configured model table supplies rates for new accounting. The ledger holds the rates applied to each attempt. Configuration ownership is tracked in [#23](https://github.com/katl-dev/orchestrator/issues/23). The Budget controller ([#39](https://github.com/katl-dev/orchestrator/issues/39)) and the API and CLI ([#40](https://github.com/katl-dev/orchestrator/issues/40)) read what #34 builds and supply nothing to it.

### Changes to stated requirements

Three statements here differ from what the design said before, and the maintainer has not confirmed them. The issue that asked for this section ([#81](https://github.com/katl-dev/orchestrator/issues/81)) allowed a measure that cannot be made soundly to be replaced, provided the change is marked.

1. **Re-read tokens are replaced by reload tokens.** Files re-read by a fresh attempt cannot be identified behind the agent layer. What is reported is the input of the first request after a resume and after each compaction.
2. **The startup and reload shares are shares of the measured spend, shown with coverage, and not of all spend.** A harness that reports no usage per request contributes nothing to either, where the requirement implied every attempt would.
3. **The failed-attempt share leaves out attempts that stopped with a need.** Their work is kept and their spend is shown as its own class.

## Open questions

- Do the plan usage sources hold on the maintainer's accounts ([Still to verify](#still-to-verify))? Until they are observed, the design rests on each vendor's documentation, and both sources are marked unstable or experimental there.
- Which issue builds the plan usage capability, its probes and the controller's request for a reading? None does yet.
- Does each plan's terms cover an unattended fleet of headless sessions on one subscription?
- Does the maintainer accept the three [changes to stated requirements](#changes-to-stated-requirements) in the measures?
- What step of priced usage makes the runner send a snapshot before a round ends? It trades ledger writes, which count against GitHub's limits on content changes, against how much of a lost runner's usage the ledger misses. A starting value of $0.50 is proposed and nothing has measured it.
- Does the cluster's Grafana operator load a dashboard from a URL inside the cluster under its network policies, or does the cluster repository take the file from this repository through Flux instead? Either keeps the definition here.
- Which issues take the two producers that have none: the agent layer's reporting, and the ledger writer ([Build order](#build-order))?

## Review findings

Each finding states its resolution and whether the design incorporates it.

### 1. Pacing needs a price for every model and a pool for every account

The measurements so far cover one account, with Claude models priced at list.

**Proposed.** Configuration declares each account as a pool: its harness, its reset schedule, its allowance, and any model inside it with a separate limit. A profile draws on the pool of its harness. The step-down order gains one step before lowering concurrency: move a role to the next profile in its list that draws on a pool with headroom, which the role lists of [roles.md](roles.md#profiles) make possible; a role that must differ in family from the author steps only to a profile of another family, and otherwise waits ([roles.md](roles.md#reading-a-list)). The model table supplies configured prices for new accounting. [Agent configuration](agent-layer.md#configuration)

### 2. The two open questions gate the design and were not scheduled

**Proposed.** They are tracked as blockers of the budget design, ahead of the runner work, as spikes [#2](https://github.com/katl-dev/orchestrator/issues/2) and [#3](https://github.com/katl-dev/orchestrator/issues/3). Under [issues.md](issues.md#spikes) an Investigator answers them: it reads each plan's published terms on the web, runs each harness signed in to its plan to see what it reports, records the answer here and files what follows from it. Whether to rest the cost case on its reading of the terms stays the maintainer's.

### 3. Spend needs the tokens and rates in force at the time

Kindling kept an attempt's dollar amount and the session's cumulative usage. Recovering the attempt's own tokens required an earlier line from the same session, and the ledger omitted the rates that produced the dollar amount. [#130](https://github.com/katl-dev/orchestrator/issues/130)

**Decided and reflected above.** The maintainer chose to record the attempt's tokens, applied rates and resulting spend as separate facts, so price edits leave history intact and the tokens remain available for deliberate repricing. Kindling identifies its profile-rate fallback in the marker. The production accounting design is tracked in [#143](https://github.com/katl-dev/orchestrator/issues/143).
