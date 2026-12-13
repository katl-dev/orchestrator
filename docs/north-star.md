# seter: north star

Status: draft · Owner: @Chris

This document says what seter is for and which properties every part of it must keep. It does not describe mechanisms: each major part has its own design under [design/](design/), and those may change without this document changing.

## Why

The katl agent team is a tree of long-lived agents that run a control loop as model turns: they wait, route, relay and retry by spending tokens. The measurements in [background/2026-11-29-agent-team.md](background/2026-11-29-agent-team.md) attribute a large share of the spend to that topology and not to the work, and show that model and effort policy drifts when agents are trusted to apply it to their children.

seter moves the control loop into code. Controllers wait, route, retry and apply policy; a model is called only for a job that needs judgment, as one bounded attempt with an explicit configuration and a structured result.

## Goals

- Waiting, routing, retries and policy are code. A model turn is spent only on implementing, reviewing, debugging, planning or a decision no rule covers.
- Every model call has an explicit harness, model, effort, brief and structured result, so policy holds by construction.
- The agent layer is harness and model agnostic. A role is bound to a profile such as `claude/opus/medium` or `codex/sol/high` in configuration, and nothing outside the agent layer knows which harness ran an attempt.
- Dollars per merged PR and spend against each account's limits are measured, not estimated.
- Work survives a laptop sleeping or a pod restarting.
- The orchestrator runs the whole cycle on its own: it works through a release's issues, raises and triages what it finds, ships the release, plans the next and continues.
- The maintainer leads it as a head of engineering leads a team: they set direction, steer issues and take what needs escalating, through GitHub and a client. They are never a relay and never a step in routine work.

## Non-goals

- Replacing the target repository's gates, journeys or the workflows that build, sign and publish a release. The orchestrator calls them. Tracking issues, what blocks them, the order in which changes merge and the course of a release is the control loop itself, so the orchestrator owns it and does not call a tool for it.
- Encoding every edge case. Anything the orchestrator cannot classify goes to a decision call or to the maintainer.
- Multi-tenant use. One maintainer and one target repository, with one account per harness.
- Building an agent harness. The orchestrator drives existing harnesses and never implements its own tool loop.

## Principles

These hold across every design. A design that needs to break one changes this document first.

1. **Waiting is free.** A controller that waits for CI, the queue, a runner or the maintainer requeues itself. No model sits idle, and no model relays a message to another.
2. **Attempts are finite.** An attempt is one bounded agent run with a fixed profile, brief and limits. It never waits, and no other agent re-briefs it. An attempt that is not converging stops and hands over what it tried and what it concluded, and the work it did is kept. What happens next is the orchestrator's decision.
3. **Agents hold no authority.** An agent works inside its worktree and returns a structured result. The runner and the control plane carry out every side effect from that result, so a confused agent cannot push, label, merge or publish. A harness may need its own model sign-in readable to run at all, and an attempt that investigates a spike may also read the other harnesses' sign-ins and tokens for a scratch repository, because it must be able to answer its question. No attempt holds anything that acts on the target repository or the control plane. The boundary is enforced by a sandbox, not by instructions or harness hooks.
4. **The harness is an implementation detail.** Controllers, scheduling, budgets and briefs are written against roles and profiles. Harness-specific behaviour (launch flags, session files, hooks, cache behaviour) lives behind the agent layer's interface, and a feature one harness lacks degrades to a defined fallback, never to a special case in a controller.
5. **The control plane's state is its own.** It keeps what it decides from in its own store and reads GitHub's issues, pull requests, labels, milestones and links as inputs. It needs nothing on GitHub that can be lost by accident, and what it writes there for people to read is never read back. Runners hold what is running until the control plane has it. A lost store is restored from backup, and what changed since is an accepted loss.
6. **When no rule matches, ask.** An unclassified event becomes a Decision with a default and a deadline, or an Approval when it needs the maintainer's authority.
7. **Routine work never waits on the maintainer.** What a rule or a Decision can settle, the orchestrator settles, records and carries on from. It escalates only what needs the maintainer's authority, the designs keep that set small and state the criterion for it, and limits and evidence, not approval, bound everything else.
8. **Every step is safe to repeat.** A crash, a restart or a duplicate event costs a no-op.
9. **An attempt's environment is a function of the commit, not of the machine.** Builds and checks give the same result on every runner, so a difference between runners is a defect in the runner.
10. **Agents are equipped to finish.** An attempt has the access it needs to complete its job, including the network. Containment protects authority and the reproducibility of checks; it doesn't limit what an agent may learn. A restriction that leaves an agent unable to finish needs a stated reason and a way through that doesn't involve the maintainer.
11. **What is best for one task is weighed against the whole repository.** An attempt sees one task, so before its change merges, a review that asks nothing else looks for what the change does in a similar or duplicate way to something the repository already has. Leaving two things alike is a legitimate answer and an abstraction is not the default: the choice is made deliberately, from the concrete risk that the two diverge and the cost of joining them now, and it is recorded where the next change that adds another will meet it.
12. **The operator owns the deployment environment.** seter specifies the capabilities it needs from that environment and the behaviour it guarantees. The operator chooses, configures and validates how the environment provides those capabilities.

## Shape

The control plane keeps the controllers and the store that holds their state. Runners on local machines dial out, take leases and run attempts through the agent layer. The maintainer talks to the API through a CLI or an MCP server.

seter runs in two modes with the same parts. Distributed is the intended one: the control plane runs in the maintainer's Kubernetes cluster and orchestrates work across several runners, as drawn here. The other is a single binary that runs the control plane and a runner together on one machine, for testing and developing seter until it stabilises. The modes differ in how the parts are assembled and configured, and only one of them works the target repository at a time.

```mermaid
flowchart LR
  subgraph cluster[Kubernetes cluster]
    cp[Control plane<br/>controllers, API, store]
  end
  gh[(GitHub<br/>issues, PRs, labels)]
  subgraph machine[Local machine]
    runner[Runner<br/>leases, worktrees, sandbox]
    agent[Agent layer<br/>harness adapters]
    h1[Claude Code]
    h2[Codex]
    runner --> agent --> h1 & h2
  end
  client[Maintainer<br/>CLI, MCP]
  gh -- webhooks --> cp
  cp -- API --> gh
  runner -- "register, lease, report" --> cp
  runner -- push --> gh
  client --> cp
```

Only runners call models. The control plane never holds a model credential, and a harness never holds a GitHub credential that writes.

## Designs

| Part | Design | Covers |
| --- | --- | --- |
| Agent layer | [design/agent-layer.md](design/agent-layer.md) | Harness interface, profiles, attempt spec, events, limits, capability fallbacks |
| Control plane | [design/control-plane.md](design/control-plane.md) | Resources, where state lives, storage, controllers, the work order, failure handling |
| Runner | [design/runner.md](design/runner.md) | Registration, slots, leases, supervision, sandbox, hermetic environment, disk layout, credentials |
| Delivery | [design/delivery.md](design/delivery.md) | Delivery job, what an attempt may reach, the inner loop and its handover, architectural review, agent boundary, where mechanical work goes |
| Issues | [design/issues.md](design/issues.md) | Labels and states, why an attempt stops, triage, what the maintainer is shown, design issues, spikes, intake, the move of `katl-queue` |
| Roles | [design/roles.md](design/roles.md) | Role templates, briefs, results, Decisions |
| Journeys | [design/journeys.md](design/journeys.md) | User-journey validation in VMs |
| Target repository | [design/target-repository.md](design/target-repository.md) | The configuration and commands a target repository provides, their inputs and outputs, how they run, what its automation must not do with the App's text, and the repository settings that confine a runner's push token |
| Budget | [design/budget.md](design/budget.md) | Usage, pacing, caps, caching rules, measures |
| Human interface | [design/human-interface.md](design/human-interface.md) | API, CLI, MCP server, Approvals, notifications |
| Releases | [design/releases.md](design/releases.md) | The escalation set and its criterion, release planning, the cut, release evidence, found work and its admission, bounds on the loop, steering |
| Deployment | [design/deployment.md](design/deployment.md) | Running the control plane in the home cluster, the transport between the parts, and the single binary on one machine |
| Migration | [design/migration.md](design/migration.md) | Mapping from today's team to the orchestrator |

## Decisions

| Decision | Status |
| --- | --- |
| The project is named seter ([#61](https://github.com/katl-dev/orchestrator/pull/61)) and lives in its own repository, separate from `katl-dev/katl` | Decided; its commands are settled and renaming `katl-dev/orchestrator` to `katl-dev/seter` is proposed in [design/human-interface.md](design/human-interface.md#names) |
| Written in Go | Decided |
| seter runs distributed, with the control plane in the maintainer's home cluster (`home-ops`) and several runners, and also as a single binary on one machine for testing and development ([#681](https://github.com/katl-dev/orchestrator/issues/681)) | Decided; the single binary's mechanism is proposed in [design/deployment.md](design/deployment.md#the-single-binary) |
| The agent layer is harness and model agnostic behind an interface | Decided; mechanism proposed in [design/agent-layer.md](design/agent-layer.md) |
| No CRDs: the orchestrator keeps its own state in its own store and reads GitHub's native constructs as inputs; a lost store is restored from backup and what changed since is lost ([#143](https://github.com/katl-dev/orchestrator/issues/143)) | Decided; mechanism proposed in [design/control-plane.md](design/control-plane.md#state-in-the-store) and [design/deployment.md](design/deployment.md#store-initialisation) |
| Runners stay on local machines and are not pods | Assumed; not confirmed |
| What `katl-queue` does in `katl-dev/katl` (issue intake, the issue graph, the merge queue) becomes part of the orchestrator | Decided; packages and order proposed in [design/issues.md](design/issues.md#moving-katl-queue) |
| The orchestrator runs release cycles on its own, and the maintainer steers and takes escalations | Decided; the escalation set, its criterion and the mechanism are proposed in [design/releases.md](design/releases.md) |
| Every authoring role has the network and its harness's web tools, against katl included; authority stays outside the attempt and fast checks stay offline, while a build or gate that must fetch has the network (principle 10) | Decided; mechanism proposed in [design/delivery.md](design/delivery.md#equipped-attempts) |
| An implementer hands over a change it has seen work, and stops with a handover when its own build, test and fix loop does not converge (principle 2) | Decided; mechanism proposed in [design/delivery.md](design/delivery.md#the-inner-loop) |
| A pull request gets an explicit architectural review, separate from the correctness review, whose answers include leaving a duplication in place (principle 11) | Direction decided; the principle's wording and the mechanism are proposed in [design/delivery.md](design/delivery.md#architectural-review) |

## Risks

- **Rules can't cover the odd cases the LLM leads handled.** Mitigation: Decision as the fallback for anything unclassified, and a weekly review of Decisions to promote common ones to rules.
- **An unattended cycle ships or amplifies a mistake nobody saw.** A wrong release goes out, or work the orchestrator raises for itself grows without limit. Mitigation: a release ships on recorded evidence from gates and journeys, self-raised work is bounded by budget, and what cannot be undone stays an escalation.
- **An agent with the network leaks its model sign-in or is steered by what it reads.** Both are accepted with principle 10 and neither is contained. Mitigation: a leaked sign-in acts on nothing but the model account and is revoked by signing in again; what a steered agent can cause is a typed result, checked offline from what is committed. A code change is also reviewed by roles that have no web access; a design is not reviewed, so a steered or wrong design merges unread and is found when later work stops on it.
- **It's a system to maintain.** Mitigation: the first migration phase alone pays off; each later phase stands on its own and can be the last.
- **Session affinity ties fix rounds to laptops.** Mitigation: push early, keep the PR complete, fall back to a fresh attempt.
- **Fresh attempts can each cost more than a warm long-lived agent.** Fresh attempts lose context that long-lived agents kept. Mitigation: briefs carry decision rules and links, and the exit test of the first orchestrated work compares dollars per PR and merge rate, not just spend.
- **A subscription's terms may not cover an unattended fleet of headless sessions.** This is unresolved for every harness account and gates the runner phase. A harness-agnostic agent layer limits the damage, because a role can move to another harness or to API billing by changing its profile.
- **The interface is shaped by the first harness.** Mitigation: two real adapters and a fake one from the start, sharing one conformance suite.
