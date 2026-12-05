# Budget and caching

Status: draft · Part of [katl-orchestrator](../north-star.md)

The binding limit for an account is its plan allowance, shared by every runner signed in to it. Today that is one Claude account on the Ultra plan, whose weekly allowance has a separate limit for Fable. So the Budget controller is global and paces the week, not the hour.

Each harness account is its own pool with its own allowance and reset, and the controller paces each pool separately. The sections below describe the Claude pool, which is the only one measured so far.

**Inputs.** Usage from every Attempt result (input, output, cache reads, cache writes by duration, model), priced at list as a proxy, and the plan usage a harness reports to runners where it is available. Under the proposed recovery design in [control-plane.md](control-plane.md#recovery-after-losing-the-store), each attempt's usage is recorded in the ledger on the issue it served and the controller prices and sums it from the ledgers, so pacing and the per-PR caps survive losing the store. Anthropic does not publish how plan usage weights models or caching, so the controller calibrates the proxy against the real bars weekly.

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

**Measure.** The orchestrator reports dollars per merged PR by lane and role, cache read to write ratio per role, and compactions per attempt. The inner loop is judged by dollars per merged PR together with the first-check pass rate, rounds per PR and fresh starts per PR, and the architectural review by its share of spend and the fix rounds it causes ([delivery.md](delivery.md#the-inner-loop)). It also reports overhead: startup tokens, re-read tokens and failed attempts as a share of all spend, the part that is not useful work. These replace the hand-built cost reports.

**Terms.** Check that each plan's terms cover running an unattended fleet of headless sessions on one subscription before building on it.

## Open questions

- Can runners read plan usage reliably, or does the Budget controller rely on the list-price proxy plus a weekly manual calibration?
- Does each plan's terms cover an unattended fleet of headless sessions on one subscription?

## Review findings

Each finding is a problem found in review, followed by a proposed resolution. The proposals are not yet agreed and are not reflected in the text above.

### 1. Pacing needs a price for every model and a pool for every account

The measurements so far cover one account, with Claude models priced at list.

**Proposed.** Configuration declares each account as a pool: its harness, its reset schedule, its allowance, and any model inside it with a separate limit. A profile draws on the pool of its harness. The step-down order gains one step before lowering concurrency: move a role to the next profile in its list that draws on a pool with headroom, which the role lists from [roles.md](roles.md#review-findings) make possible. Prices live in the model table of [agent-layer.md](agent-layer.md#configuration) and nowhere else.

### 2. The two open questions gate the design and were not scheduled

**Proposed.** They are tracked as blockers of the budget design, ahead of the runner work, as spikes [#2](https://github.com/katl-dev/orchestrator/issues/2) and [#3](https://github.com/katl-dev/orchestrator/issues/3). Under [issues.md](issues.md#spikes) an Investigator answers them: it reads each plan's published terms on the web, runs each harness signed in to its plan to see what it reports, records the answer here and files what follows from it. Whether to rest the cost case on its reading of the terms stays the maintainer's.
