# Budget and caching

Status: draft · Part of [katl-orchestrator](../north-star.md)

The binding limit for an account is its plan allowance, shared by every runner signed in to it. Today that is one Claude account on the Ultra plan, whose weekly allowance has a separate limit for Fable. So the Budget controller is global and paces the week, not the hour.

Each harness account is its own pool with its own allowance and reset, and the controller paces each pool separately. The sections below describe the Claude pool, which is the only one measured so far.

**Inputs.** Usage from every Attempt result (input, output, cache reads, cache writes by duration, model), priced at list as a proxy, and the plan usage a harness reports to runners where it is available. The agent layer on the default branch reports one cache-write count; the split is proposed under [Cache writes by duration](#cache-writes-by-duration). Under the proposed recovery design in [control-plane.md](control-plane.md#recovery-after-losing-the-store), each attempt's usage is recorded in the ledger on the issue it served and the controller prices and sums it from the ledgers, so pacing and the per-PR caps survive losing the store. Anthropic does not publish how plan usage weights models or caching, so the controller calibrates the proxy against the real bars weekly.

**Pacing.** Target: each pool's limit, and any separate model limit inside it, reaches about 90% at its reset. When either runs ahead, the controller steps down in this order:

1. Lower lane concurrency.
2. Move brief reviews and re-checks to their cheaper profiles; keep the strongest reviewer for risky code review.
3. Hold new unplanned work; finish work already in flight.
4. Open an Approval to pause a lane.

**Per-PR caps.** Each WorkItem has a spend cap set by its lane and risk class. A worker stops at its attempt limits. Both turn a runaway attempt, like the single fix that took about 7% of the evening's spend over 54 compactions, into a Decision or an Approval.

**Caching by design.**

- No model waits. Controllers wait; workers end or are resumed.
- Shared instructions first, the per-job brief last; one fixed folder per harness and role on each runner.
- Same-role attempts placed on the same runner close together when possible.
- Profile fixed per attempt, never switched inside a session.
- Cache behaviour specific to a harness is recorded with its adapter ([agent-layer.md](agent-layer.md#harness-notes)).

**Measure.** The orchestrator reports dollars per merged PR by lane and role, cache read to write ratio per role, and compactions per attempt. The inner loop is judged by dollars per merged PR together with the first-check pass rate, rounds per PR and fresh starts per PR, and the architectural review by its share of spend and the fix rounds it causes ([delivery.md](delivery.md#the-inner-loop)). It also reports overhead: startup tokens, re-read tokens and failed attempts as a share of all spend, the part that is not useful work. These replace the hand-built cost reports. How each of these is computed, from which inputs and who reports them is proposed in [Measures: definitions and inputs](#measures-definitions-and-inputs), which also proposes replacing the re-read share with one that can be measured.

**Terms.** Check that each plan's terms cover running an unattended fleet of headless sessions on one subscription before building on it.

## Measures: definitions and inputs

Status of this section: proposed. It defines the measures named under **Measure** that [#34](https://github.com/katl-dev/orchestrator/issues/34) exposes: dollars per merged PR by lane and role, the cache read to write ratio, compactions per attempt, and the startup, re-read and failed-attempt shares. The inner-loop and review measures are not defined here. Nothing in this section is built. Two statements below change a stated requirement and are the maintainer's to confirm; they are marked **For the maintainer**.

**Requirement.** Each figure is a sum of recorded token counts priced from one table, so that it is measured and never estimated (north star, Goals). Each input has one producer and one place it is kept. A figure computed twice from the same records is the same figure, so a restart, a repeated report or a lost store cannot count anything twice. Where a harness cannot report an input, the figure says how much of the spend it covers and fills in nothing.

### Terms

- **Attempt**: one Attempt resource, which has one ledger line per issue it is charged to ([control-plane.md](control-plane.md#the-ledger)). An attempt counts once in every count of attempts, whatever the number of issues it is charged to.
- **Launch**: one run of a harness inside an attempt. An attempt whose fix rounds resume its session has several launches, and the attempt's usage is the sum of its launches' final usage per model.
- **Role**: the role template's name on the attempt's ledger line. **Profile**: the profile on the same line. Neither is derived from anything a harness reports.
- **Lane**: the lane that the Scope controller's admission rule gives the issue from the labels it has when the measure is computed. Moving an issue to another lane therefore moves all of its spend, and a merged PR is in exactly one lane. An issue no lane selects, and the standing issue for attempts that serve none, are in lane `none`.
- **Dollars of a line**: `Σ over models, Σ over kinds, tokens × rate ÷ 1,000,000 ÷ shares`, with the rates of the model table as it is when the measure is computed ([control-plane.md](control-plane.md#the-ledger), spend is priced when it is read). The kinds are input, output, cache read, cache write and long cache write ([Cache writes by duration](#cache-writes-by-duration)). `shares` is the number of issues a batched ask was charged to, and 1 otherwise. The **dollars of an attempt** are the same sum without the division. One function computes this for the caps, the pacing and the measures.
- **End time**: the time on the line at which it ended or expired, on the control plane's clock. An attempt belongs to the window that contains its end time, with all of its tokens.
- **Outcome class**: `finished` when the attempt returned its role's result and the result was applied, whatever the verdict in it; `stopped` when it returned a result that carries a need, a handover included ([issues.md](issues.md#why-an-attempt-stops)); `failed` when its line expired, when it ended with no valid result, or when its result was fenced by a later grant and not applied. A reviewer that asks for changes finished. A handover is a result and no failure ([delivery.md](delivery.md#handing-over)), so it is `stopped`.

### Which attempts count toward a merged PR

A **merged PR** is a merged pull request whose head branch is a WorkItem's branch. A pull request the orchestrator did not deliver is in no numerator and no denominator.

The lines that count toward a merged PR are every line on its WorkItem's issue that was granted after the previous merged PR of that issue merged, or since the issue's first line when there is none, and no later than this PR merged. Every role and every outcome class counts.

| Case | Rule |
| --- | --- |
| Failed and expired attempts | Counted. A line that expired counts the last usage the control plane received for it ([reporting contract](#reporting-contract)); one for which it received none counts no dollars and is shown in the count of attempts with unknown usage. |
| An attempt still open when the PR merges | Counted, because it was granted before the merge. The figure for that PR changes when the line ends. |
| A pull request closed without merging, followed by another on the same issue that merges | The first one's lines count toward the PR that merges: they were the cost of that merge. |
| An issue closed with no merged PR | Its lines count toward no merged PR. Their dollars are reported in the remainder below. |
| An issue reopened after a merge | Lines granted after the merge count toward the next PR of the issue that merges, and each merge is one merged PR. Until then they are in the remainder. |
| A batched ask shared between issues | Each issue's line counts its equal share, so the shares add up to the attempt. |
| An attempt that serves no issue | Counts toward no merged PR. It is in the remainder and in every measure that is taken per attempt. |
| The issue that unblocked this one: a design issue, a spike, a prerequisite | Not added. Its lines count toward its own merged PR, if it has one. |

The reset line that the maintainer writes to an item's counters does not move this boundary: the measure counts what the merge cost, and the pool sums ignore a reset for the same reason.

The grant is timed by the control plane and the merge by GitHub. A line granted within the difference between the two clocks of a merge can fall on the wrong side, which moves it between two merged PRs of one issue or between a PR and the remainder, and never loses or doubles it.

**The remainder.** Every line that ended in a window is in exactly one of four charges, so no spend is hidden by the per-PR figure: `merged` (it counts toward a merged PR), `open` (its issue is open), `none` (it is on the standing issue for attempts that serve no issue) and `closed` (its issue is any other closed issue and the line counts toward no merged PR).

### Formulas

Every figure is exposed as its numerator and its denominator, and a ratio over a larger group is the ratio of the sums, never a mean of ratios.

| Measure | Numerator | Denominator | Window | Grouping |
| --- | --- | --- | --- | --- |
| Dollars per merged PR | Dollars of the lines that count toward the merged PRs in the group | Merged PRs in the group | PRs by the time GitHub records the merge. A counted line may have ended before the window began. | Lane. By lane and role, the numerator takes only the lines of that role and the denominator stays every merged PR of the lane, so a lane's roles add up to the lane's figure. |
| Cache read to write ratio | Cache read tokens | Cache write tokens plus long cache write tokens | Attempts by end time | Role and profile. The figure for a role is the ratio of the sums over its profiles whose denominator is not zero; a group whose denominator is zero has no ratio and shows none. |
| Compactions per attempt | Compactions of the attempts that report a count | Attempts that report a count | Attempts by end time | Role and profile. Shown with its coverage: attempts that report a count over all attempts in the group. |
| Startup share | Dollars of the first request after each `fresh` context start ([below](#startup-and-carried-context)), in the attempts measured for it | Dollars of the same attempts | Attempts by end time | All attempts; also by role and profile. Shown with its coverage: the denominator over the dollars of every attempt in the group. |
| Carried-context share, which replaces the re-read share | Dollars of the first request after each `resume` and each `compaction` context start, in the attempts measured for that kind | Dollars of the same attempts | Attempts by end time | As the startup share, with coverage for each of the two kinds. |
| Failed-attempt share | Dollars of the attempts whose outcome class is `failed` | Dollars of every attempt | Attempts by end time | All attempts; also by role and profile. The same sums for `stopped` are exposed beside it. |
| Overhead share | Dollars of failed attempts, plus the startup and carried-context dollars of the attempts that did not fail | Dollars of every attempt | Attempts by end time | All attempts. The three shares above overlap inside a failed attempt, so they are not added; this figure counts each dollar once. It is a lower bound wherever coverage is below 1. |

Dollars per merged PR over all lanes, and with nothing left out, is the dollars of every attempt that ended in the window over the merged PRs in it. It differs from the attributed figure by the remainder and by the lines that ended outside the window.

**Windows.** Each figure is computed for the trailing 24 hours and the trailing 7 days, and for any interval on request through the API. The budget week of a pool is the Budget controller's and is not a window here.

### Startup and carried context

**What must be reported.** The overhead of an attempt that code can point to is what it pays to hold a context before it works in it: the instructions, the brief and whatever earlier conversation it is given again. A harness-neutral event can carry that: a **context start** is the moment a launch begins with a new session (`fresh`), a launch begins by resuming a session (`resume`), or the harness compacts the session (`compaction`). For each context start the adapter reports the input-side tokens of the first model request after it: input, cache read, cache write and long cache write, by model, with no output tokens. Their dollars are priced like any other usage, so a start that reads a warm cache is cheap and one that writes a cold one is not, which is what the rules under **Caching by design** are meant to buy.

- **Startup tokens** are the tokens of the `fresh` context starts of an attempt. They cover the harness's own prompt and tool definitions, the role instructions and the brief.
- **Carried-context tokens** are the tokens of its `resume` and `compaction` context starts: the context an earlier launch or the session before compaction already paid for, paid for again.

| Considered | Outcome |
| --- | --- |
| Count the files an attempt reads that an earlier attempt, or the session before a compaction, had read | Rejected. It is what "re-read" names, but the events carry no tool calls, and recognising a file read needs each adapter to parse its harness's tools ([agent-layer.md](agent-layer.md#limits)). A fresh attempt's reads are also mixed with reads it needed anyway, so the count would be a classification and not a measurement. |
| Estimate startup from the size of the instructions and the brief | Rejected. It is an estimate, it misses the harness's own prompt, and it cannot say what was read from cache. |
| Charge an attempt's whole first launch after a failed attempt as re-read | Rejected. It calls the work itself overhead. |
| Report the first request after each context start | Chosen. It is read from the stream with no knowledge of tools, and it is exact for what it covers. |

**For the maintainer: re-read tokens are replaced.** "Re-read tokens" in **Measure**, and "files re-read by a fresh attempt" in [runner.md](runner.md), cannot be measured soundly behind the agent layer, for the reason in the first row. This section replaces them with carried-context tokens. What a fresh attempt spends reading files again is then not isolated by any figure: it is bounded from outside by fresh starts per PR ([delivery.md](delivery.md#the-inner-loop)) and by compactions per attempt, and it is inside dollars per merged PR. The **Measure** paragraph keeps its wording until the maintainer confirms the replacement.

**Fallback.** An adapter declares the kinds of context start whose first request it can report ([agent-layer.md](agent-layer.md#capabilities-and-fallbacks)). For a kind it does not declare, the runner still reports that the start happened, because it knows whether a launch was fresh or resumed and counts compactions where the harness reports them, and reports no tokens for it. Such an attempt is **unmeasured** for that kind: it is left out of both the numerator and the denominator of the share, and the share's coverage falls. Nothing is filled in from another harness or from a size.

**For the maintainer: the startup share may not cover every harness.** **Measure** states startup tokens as a share of all spend. On a harness whose stream gives totals for a turn and no usage per request, which the Codex adapter's notes describe, the share is taken over the measured spend and shown with its coverage.

### Cache writes by duration

Cache writes are split, by price class and not by a provider's durations. `Usage` carries two counts: cache writes at the provider's standard retention, and **long cache writes**, written at an extended retention that the provider prices higher. The model table gains a rate for the second, `cache_write_long`. The ledger line and the token measures carry the two kinds, and "cache write tokens" in the ratio above is their sum.

Established: the Claude Code stream that kindling recorded (`kindling/internal/agent/testdata/claude-run.jsonl`) reports every cache write of that run as a one-hour write, both on each assistant message and in the per-model totals of the terminal result. The agent layer on the default branch reads only the combined count and has one rate for it, so it prices those writes at whichever single rate the table holds. Cache writes were 46% of the measured spend ([background](../background/2026-11-29-agent-team.md)), and the published one-hour rate is well above the five-minute rate, so one rate is wrong by a large part of the largest component.

| Considered | Outcome |
| --- | --- |
| One count, with the rate set to the duration the harness is seen to use | Rejected. The duration is the harness's choice and can change with a release or differ by request, and the table would then hold a harness's behaviour, which belongs to the agent layer. |
| One count per duration the provider names | Rejected. It puts one provider's durations into a harness-neutral type. |
| Two counts by price class | Chosen. |

An adapter whose stream gives one count reports it as the standard kind, and its harness note says so. A harness that reports no cache writes reports zero for both. The loader rejects a model whose price sets `cache_write` and leaves `cache_write_long` out, so that a long write is never priced at zero by omission; a model with no cache-write charge sets both to 0.

### Reporting contract

Each row names one field, the part that produces it, how it reaches the control plane, where it is kept and how a repeat is detected. "Result" is the attempt's result as the runner reports it in every sync until the control plane acknowledges it, and "usage upload" is the upload keyed by attempt and sequence ([deployment.md](deployment.md#transport-and-routes)). The ledger is the source of whatever a limit also reads; the store is the source of what only a measure reads ([control-plane.md](control-plane.md#recovery-after-losing-the-store)).

| Field | Produced by | Reaches the control plane | Kept in | A repeat |
| --- | --- | --- | --- | --- |
| Attempt ID, generation, role, profile, issues charged and `shares`, grant time | The control plane, when it grants the lease | Made there | Ledger, one line on each issue charged | The line is keyed by attempt ID |
| Tokens by model and kind: input, output, cache read, cache write, long cache write | The adapter's Usage events, cumulative within a launch; the runner adds the final usage of the attempt's launches | While it runs, in usage uploads that each carry the attempt's total so far; at the end, in the result | Ledger. The store holds the latest upload until the line ends. | An upload replaces the stored total only when its sequence is higher. The line moves only forward, and writing `ended` twice writes the same tokens. |
| Tokens of an expired attempt | The control plane, from the latest usage upload it holds when the lease expires | Already there | Ledger, on the `expired` line, marked partial; none when no upload arrived | A later result replaces it, as `ended` replaces `expired` |
| End reason, and whether the result was valid, carried a need, or was fenced | The adapter's End event and the runner's validation; the control plane for fencing | Result | Ledger, as the line's state and outcome, from which the outcome class is read | As the line |
| End time | The control plane, when it writes the line as ended or expired | Made there | Ledger | The first write stands |
| Compactions in the attempt | The adapter's Compaction events; the runner adds its launches' counts. Absent, not zero, on a harness without the capability. | Result | Store, on the attempt's row | The row is keyed by attempt ID and written whole from the result |
| Context starts: for each, its kind and, where the adapter reports them, the tokens of the first request by model and kind | The adapter's Context events; the runner supplies the kind of a start whose tokens the adapter does not report | Result | Store, on the attempt's row | As compactions |
| Merged PRs: number, issue, time of merge | GitHub | Webhook and resync | GitHub; cached in the store | Keyed by the pull request's number |
| Lane of an issue | GitHub labels and the lane configuration | Resync | GitHub and configuration | Derived each time |
| Rates by model and kind | The model table ([agent-layer.md](agent-layer.md#configuration)) | Read at start | Configuration | Derived each time |

**Measures are computed, not accumulated.** One function takes the ledger lines, the attempt rows, the merged PRs, the lanes, the rates and a window, and returns every numerator and denominator above. Nothing is incremented when a report arrives, so a repeated report changes the records it is idempotent against and the next computation gives the same figures. A change of price reprices the past, as the ledger's rule already has it, and a line that ends late or an issue that changes lane moves the figures on the next computation.

**After losing the store.** The figures that read only the ledger and GitHub come back whole: dollars per merged PR, the cache ratio, the failed-attempt share and the remainder. Compactions and context starts since the last backup are gone, because runners release an attempt's files when its item closes, so compactions per attempt and the two context shares lose those attempts from their coverage and are otherwise still exact. That is the loss [control-plane.md](control-plane.md#recovery-after-losing-the-store) allows.

**What is not measured is counted.** Beside the figures the control plane exposes the attempts in each window with unknown usage, and the attempts that used a model the table has no rate for, whose tokens are in the token counts and priced at zero.

### Exposure

| Considered | Outcome |
| --- | --- |
| Counters incremented as results arrive and as PRs merge | Rejected. A restart replays results that were not acknowledged, a rebuilt store replays everything, and a counter can neither be repriced nor moved when a line ends late. Each needs its own repeat detection, which the ledger already is. |
| Token counters with the rates exposed beside them, priced in the dashboard | Rejected. Pricing would have a second owner in a query, and a merged PR's lines cannot be joined to it there. |
| Gauges recomputed from the records for fixed windows, and the same function behind an API read for any interval | Chosen. |

The control plane recomputes the measures on a timer and after a ledger write, from the store's copy of the ledgers and never during a scrape, and serves them on its metrics endpoint ([deployment.md](deployment.md#workload)) as gauges. Every series has a `window` label of `1d` or `7d`. Names are proposed and are fixed by the change that builds them:

| Series | Labels beside `window` | Holds |
| --- | --- | --- |
| `orchestrator_merged_prs` | `lane` | Merged PRs |
| `orchestrator_merged_pr_spend_dollars` | `lane`, `role` | Dollars of the lines counted toward them |
| `orchestrator_attempts` | `role`, `profile`, `class` | Attempts by outcome class |
| `orchestrator_attempt_spend_dollars` | `role`, `profile`, `class` | Their dollars |
| `orchestrator_attempt_tokens` | `role`, `profile`, `kind` | Their tokens by kind |
| `orchestrator_attempt_compactions`, `orchestrator_attempts_with_compaction_count` | `role`, `profile` | Compactions, and the attempts that report a count |
| `orchestrator_context_spend_dollars`, `orchestrator_context_measured_spend_dollars` | `role`, `profile`, `start` | Dollars of the first requests after starts of that kind, and dollars of the attempts measured for it |
| `orchestrator_overhead_spend_dollars` | none | The numerator of the overhead share |
| `orchestrator_spend_dollars` | `charge` | The remainder's four charges |
| `orchestrator_attempts_usage_unknown`, `orchestrator_attempts_unpriced` | `role` | What is not measured |
| `orchestrator_measures_computed_timestamp_seconds` | none, and no `window` | When the figures were last computed |

A `profile` label is a profile's text, which is the vocabulary every part outside the agent layer already uses; no series is labelled with a harness on its own. The same figures for any interval are one read call of the API for the maintainer's client ([human-interface.md](human-interface.md)), which is what replaces the hand-built cost reports.

**The dashboard.** Its definition is a Grafana dashboard file in this repository, because it must change in the same commit as the series it queries. The image carries it and the control plane serves it from the metrics listener, so the dashboard a cluster shows is the one written for the build it runs. The maintainer's cluster repository holds only the manifest that points Grafana at it, with the ServiceMonitor ([deployment.md](deployment.md#workload)); how Grafana fetches it there is that repository's choice.

### Worked example

The figures below are the expected values of a test of the computing function. The rates extend the example table in [agent-layer.md](agent-layer.md#configuration) with a long cache write rate; they are examples and no provider's prices.

| Model | Input | Output | Cache read | Cache write | Long cache write |
| --- | --- | --- | --- | --- | --- |
| `sonnet-model-id` | 2 | 10 | 0.1 | 2.5 | 4 |
| `opus-model-id` | 4 | 20 | 0.2 | 5 | 8 |

Issue 7 is in lane B. Its pull request merged inside the window. The maintainer reopened the issue afterwards, and attempt 5 was granted after the merge. Attempt 4 is a batched ask charged to issue 7 and to one other issue.

| Attempt | Role | Model | Outcome class | Shares | Input | Output | Cache read | Cache write | Long cache write | Dollars of the attempt |
| --- | --- | --- | --- | --- | --- | --- | --- | --- | --- | --- |
| 1 | implementer | sonnet | failed: the runtime limit stopped it and it gave no result | 1 | 1,200 | 18,000 | 900,000 | 0 | 150,000 | 0.8724 |
| 2 | implementer | sonnet | finished | 1 | 2,000 | 40,000 | 2,500,000 | 0 | 220,000 | 1.5340 |
| 3 | reviewer | opus | finished | 1 | 800 | 9,000 | 300,000 | 20,000 | 60,000 | 0.8232 |
| 4 | decision | opus | finished | 2 | 500 | 1,000 | 40,000 | 0 | 30,000 | 0.2700 |
| 5 | implementer | sonnet | finished, granted after the merge | 1 | 1,000 | 10,000 | 400,000 | 0 | 50,000 | 0.3420 |

Attempt 1, in full: `(1,200 × 2 + 18,000 × 10 + 900,000 × 0.1 + 0 × 2.5 + 150,000 × 4) ÷ 1,000,000 = (2,400 + 180,000 + 90,000 + 0 + 600,000) ÷ 1,000,000 = 0.8724`.

**Dollars for the merged PR.** Attempts 1 to 4 count, attempt 4 at half, and attempt 5 does not: `0.8724 + 1.5340 + 0.8232 + 0.2700 ÷ 2 = 3.3646`. By role: implementer `0.8724 + 1.5340 = 2.4064`, reviewer `0.8232`, decision `0.1350`. With this the only merged PR of lane B in the window, lane B's dollars per merged PR is 3.3646, and attempt 5's 0.3420 is in the remainder under `open`.

**Per-attempt measures**, over attempts 1 to 4 as the only attempts that ended in the window, each counted whole, so the dollars of every attempt are `0.8724 + 1.5340 + 0.8232 + 0.2700 = 3.4996`. Every attempt ran on a harness that reports all three kinds of context start and compactions. Attempt 1 compacted once and no other did; attempt 2 had a second launch that resumed its session.

| Attempt | Context start | Input | Cache read | Long cache write | Dollars |
| --- | --- | --- | --- | --- | --- |
| 1 | fresh | 600 | 0 | 33,000 | 0.1332 |
| 1 | compaction | 200 | 30,000 | 45,000 | 0.1834 |
| 2 | fresh | 600 | 30,000 | 5,000 | 0.0242 |
| 2 | resume | 300 | 180,000 | 2,000 | 0.0266 |
| 3 | fresh | 400 | 0 | 28,000 | 0.2256 |
| 4 | fresh | 500 | 0 | 30,000 | 0.2420 |

| Measure | Value |
| --- | --- |
| Failed-attempt share | `0.8724 ÷ 3.4996 = 24.93%` |
| Startup share | `(0.1332 + 0.0242 + 0.2256 + 0.2420) ÷ 3.4996 = 0.6250 ÷ 3.4996 = 17.86%`, coverage 1 |
| Carried-context share | `(0.1834 + 0.0266) ÷ 3.4996 = 0.2100 ÷ 3.4996 = 6.00%`, coverage 1 |
| Overhead share | Attempt 1 whole, and the context starts of attempts 2 to 4: `(0.8724 + 0.0242 + 0.0266 + 0.2256 + 0.2420) ÷ 3.4996 = 1.3908 ÷ 3.4996 = 39.74%` |
| Cache read to write ratio, implementer on its profile | `(900,000 + 2,500,000) ÷ (150,000 + 220,000) = 9.19` |
| Cache read to write ratio, reviewer on its profile | `300,000 ÷ (20,000 + 60,000) = 3.75` |
| Compactions per attempt | `1 ÷ 4 = 0.25`, coverage 1 |

Had attempt 3 run on a harness that reports no context starts, it would leave the startup share on both sides: `(0.1332 + 0.0242 + 0.2420) ÷ (3.4996 − 0.8232) = 0.3994 ÷ 2.6764 = 14.92%`, with coverage `2.6764 ÷ 3.4996 = 0.76`.

### What #34 builds, and what it waits for

**#34 builds**, each part testable with no control plane running:

1. The long cache write count and rate, the Context event and its capability in the agent layer, with the Claude Code adapter reading both from its stream and the conformance suite asserting them from recorded streams ([agent-layer.md](agent-layer.md#events)).
2. The computing function, in a package that takes records and returns figures and reads neither GitHub nor the store. Its tests are the worked example and one case for each row of [Which attempts count toward a merged PR](#which-attempts-count-toward-a-merged-pr).
3. The gauges and the API read over that function, and the dashboard file.

All three can be completed against recorded streams and fixture records before any producer below exists. What cannot be shown until they land is a figure from real work.

**Inputs that other work must supply** before the dashboard shows real figures:

| Input | Needs |
| --- | --- |
| Tokens, end reason, compactions and context starts leaving the runner | The runner's sync, its usage uploads and its result report in the API, which today has only `Ping`, and the runner that runs attempts and sends them |
| Ledger lines, with tokens by kind, `shares`, partial usage on expiry and an outcome the class is read from | The ledger writer of the recovery design, which is itself proposed, and [#65](https://github.com/katl-dev/orchestrator/issues/65) for reading a ledger as the App's |
| A line's fencing | The fencing rule, whose runner half is [#17](https://github.com/katl-dev/orchestrator/issues/17) |
| Merged PRs and their issues | The WorkItem controller's resync of pull requests, and the Merge controller ([#36](https://github.com/katl-dev/orchestrator/issues/36)) for the orchestrator to merge anything |
| Lanes | The Scope controller's admission rule and the lane configuration |
| The attempt rows surviving a restart | The store's backup ([#22](https://github.com/katl-dev/orchestrator/issues/22)), which decides only how much coverage a loss costs |
| A place for attempts that serve no issue | [#64](https://github.com/katl-dev/orchestrator/issues/64), until which they are charged to the standing issue |

The issue that asked for this section names #28, #31 and #32 as examples of the issues that supply inputs. It was written without access to the tracker, so the rows above name the work and cite only the issues the designs already link; which open issue owns each of the first, second, fourth and fifth rows is to be attached when #34 is planned.

## Open questions

- Can runners read plan usage reliably, or does the Budget controller rely on the list-price proxy plus a weekly manual calibration?
- Does each plan's terms cover an unattended fleet of headless sessions on one subscription?
- Is the first assistant message after a Claude Code compaction the first request on the compacted context, and does the request that writes the summary appear in the stream with its own usage? No recorded stream contains a compaction, so the adapter does not declare the `compaction` context start until one does ([Startup and carried context](#startup-and-carried-context)).
- Does the maintainer accept carried-context tokens in place of re-read tokens, and a startup share that is shown with its coverage where a harness reports no usage per request?
- Are the trailing 24 hours and 7 days the right fixed windows for the dashboard, or should one follow each pool's reset?
- Kindling's ledger records a dollar cost priced when the attempt ended and no tokens by kind. Whether kindling records tokens by kind so that the same computing function can report on its work is not settled here.

## Review findings

Each finding is a problem found in review, followed by a proposed resolution. The proposals are not yet agreed and are not reflected in the text above.

### 1. Pacing needs a price for every model and a pool for every account

The measurements so far cover one account, with Claude models priced at list.

**Proposed.** Configuration declares each account as a pool: its harness, its reset schedule, its allowance, and any model inside it with a separate limit. A profile draws on the pool of its harness. The step-down order gains one step before lowering concurrency: move a role to the next profile in its list that draws on a pool with headroom, which the role lists from [roles.md](roles.md#review-findings) make possible. Prices live in the model table of [agent-layer.md](agent-layer.md#configuration) and nowhere else.

### 2. The two open questions gate the design and were not scheduled

**Proposed.** They are tracked as blockers of the budget design, ahead of the runner work, as spikes [#2](https://github.com/katl-dev/orchestrator/issues/2) and [#3](https://github.com/katl-dev/orchestrator/issues/3). Under [issues.md](issues.md#spikes) an Investigator answers them: it reads each plan's published terms on the web, runs each harness signed in to its plan to see what it reports, records the answer here and files what follows from it. Whether to rest the cost case on its reading of the terms stays the maintainer's.
