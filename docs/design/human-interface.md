# Human interface

Status: draft; the names under [Names](#names) are settled, and the renames listed there that have not yet been made are proposed · Part of [seter](../north-star.md)

The maintainer leads the orchestrator from GitHub and reads its status through a client when they want it. They steer with the inputs of [releases.md](releases.md#steering), act only on what the escalation set of [releases.md](releases.md#the-escalation-set) sends them, and are never a step in routine work. Nothing relays progress.

**API.** gRPC with unary calls, defined by a schema in this repository, served on the cluster's internal gateway and authenticated by maintainer token; runners use their own tokens ([deployment.md](deployment.md#transport-and-routes)). Read endpoints: lanes, WorkItems, attempts, releases, budget, event log. Write endpoints: answer an open Decision before its role does, record a choice that an escalation's statement offers, change scope, move an issue between lanes, and pause a lane or a release. Each write takes effect only once it is on GitHub or in configuration ([control-plane.md](control-plane.md#fields-and-their-sources)), so every one of them can also be made on GitHub alone ([releases.md](releases.md#answering-off-the-network)); a recorded choice is a comment from the App, and a pause is a hold on the lane's issue or the release issue. Removing `kindling/action-needed`, which approves an Approval, releases a hold and resumes a paused lane or release, is never a write of the API: only the maintainer removes that label, on GitHub ([issues.md](issues.md#action-needed)). A configured cap is raised in configuration.

**CLI, `seter`.** `status`, `watch`, `approve`, `decide`, `scope`, `pause`, `budget`, `logs <attempt>`. `seter approve` shows what an Approval authorises and the evidence behind it, records a choice its statement offers, and links the issue or advisory where the maintainer gives the answer. `seter watch` lists the issues and pull requests that carry `kindling/action-needed` and the draft advisories waiting to be published, read by polling a cursor. `seter status` also lists the issues from accounts that are not trusted that wait for the maintainer's readiness label ([releases.md](releases.md#outside-issues)).

**MCP server.** The same API as MCP tools, served by `seter mcp` on its standard input and output as a client of the API, so any MCP-capable agent session can answer questions about the team and make the same writes. This replaces Main: it reads the record on request and is never woken by the team.

**Approvals** are the escalations that authorise one action: publishing a security advisory, and merging a head that changes a protected section of the north star. Every other escalation is a hold on one item, such as a WorkItem at its spend cap or a `maintainer` need. Which actions escalate, and by what criterion, is [releases.md](releases.md#the-escalation-set)'s; candidate and final publication, scope changes after a cut, milestone merges and budget raises are not among them and are settled by the rules that replace those gates. A controller that reaches an escalation waits on that one action or item, and nothing else waits on it. An Approval and a hold appear on their issue or pull request as [Action needed](issues.md#action-needed), with a statement of what to do, and removing the label is the answer where no choice is needed. An advisory is the exception, because its draft is private: it is answered by publishing or closing the draft on GitHub.

**Decisions** are answered by their role and never wait for the maintainer. At its deadline a Decision takes its default ([control-plane.md](control-plane.md#controllers)). The maintainer may answer one first through the API, and otherwise changes an outcome by steering.

**Notifications** go out only when an issue or pull request enters Action needed, when a draft advisory is ready to publish, and when waiting work has had no registered runner able to take it for longer than configuration allows. A runner that sleeps within its grace period, an ejection from the queue and a Decision notify nobody, since each is settled by a rule. Delivery is a push to the phone or a GitHub mention, set in config. Entering Action needed also posts a new comment, which GitHub notifies on.

## Names

The orchestrator is named seter, pronounced *SAY-ter*. The maintainer chose the name ([#61](https://github.com/katl-dev/orchestrator/pull/61)). [#5](https://github.com/katl-dev/orchestrator/issues/5) settled its commands and the fixed identities that carry its name, and code and manifests take them from this section.

### Commands

There are three binaries, one for each place where something runs. Each is a thin `main` under `cmd/<name>/`. The flake's package builds all three, so a machine installs one thing.

| Command | Where it runs | What it is |
| --- | --- | --- |
| `seter` | The maintainer's machine. While `katl-queue` moves and the agent team still runs, also katl's environment | The maintainer's CLI over the API, with the verbs above, and the MCP server as `seter mcp`. It also holds the commands that need no control plane: `seter attempt`, the [standalone use of the agent layer](agent-layer.md#standalone-use), and the commands that replace `katl-queue`'s subcommands, each named when its slice lands ([issues.md](issues.md#moving-katl-queue)) |
| `seter-control-plane` | The cluster, as the only command in the image `ghcr.io/katl-dev/seter-control-plane` ([deployment.md](deployment.md#workload)) | The controllers, the store, and the API, webhook and metrics listeners |
| `seter-runner` | Each local machine, as the system unit `seter-runner.service` under its own system user ([runner.md](runner.md#where-attempts-run)) | The runner ([runner.md](runner.md)). Each attempt, fetch and check it starts is a unit in that user's manager, named `seter-attempt-<id>`, `seter-fetch-<id>` or `seter-check-<id>` |

The split follows where each binary runs and what authority it holds, not how the code is packaged:

- **The control plane has its own binary** so that its image holds only what the control plane imports. The network policy enforces that the control plane never calls a model. A separate binary also keeps the runner and every harness adapter out of the image. Proposed: a test of `seter-control-plane`'s import graph fails if the graph reaches the runner or an adapter package of the agent layer.
- **The runner has its own binary** because it is a service with its own lifecycle. When it restarts it adopts the running attempt units. Its configuration holds the runner's token, while the CLI's configuration holds the maintainer's token. `systemctl` and the logs show it under its own name.
- **The standalone attempt and the issue commands are subcommands of `seter`.** A person or a script runs them, none of them needs the control plane, and katl must obtain both while its team still runs. Putting them in one binary answers the [open question](issues.md#open-questions) of how katl obtains them once, for all of them. The runner calls the agent layer as a package, and the control plane calls `issues/` and `queue/` as packages, so neither of them runs these commands.
- **The CLI is `seter`, not `katlop`.** The command the maintainer types most carries the project's name, as kindling's does (`kindling status`). `katlop` named the target repository, which is configuration.

| Alternative | Outcome |
| --- | --- |
| A single `seter` binary whose subcommands include the control plane and the runner, as Nomad and k3s do | Rejected. The image would carry the runner and the agent layer's adapters, which the control plane must never run. The flake's package already gives a machine a single install. |
| One binary for each job, adding `seter-attempt` and a separate issues command | Rejected. It gives katl two more names to obtain and install, for commands that the same callers run in the same way as `seter`. |
| A daemon with separate user and admin clients, as Teleport ships `teleport`, `tsh` and `tctl` | Rejected. seter has one person and one target repository, so it has no user and admin roles to split between clients. |
| `seterd` for the control plane | Rejected. There are two long-running services, and a `d` suffix does not say which one it is. |
| Keep `katlop` | Rejected, for the reason above. |

### Identities that carry the name

Every identity in this table is renamed before anything outside this repository depends on it. The identities that exist only in the designs are renamed in the designs now. The rest change in one change that follows the maintainer's rename of the repository, and the code keeps its current names until then.

| Identity | Now | Becomes | Status |
| --- | --- | --- | --- |
| Repository | `katl-dev/orchestrator` | `katl-dev/seter` | Proposed. The maintainer renames the repository in GitHub's settings. GitHub redirects issue, pull request and Git URLs, so the links in the designs are not rewritten |
| Go module | `github.com/katl-dev/orchestrator` | `github.com/katl-dev/seter` | Proposed, for the change that follows the repository rename |
| API schema package | `orchestrator.v1` | `seter.v1` | Proposed, for the same change. Renaming it is free only while no runner or client is deployed, because the gRPC method names contain it |
| Metric prefix | `katl_orchestrator_` | `seter_`, a single word as [Prometheus's naming practice](https://prometheus.io/docs/practices/naming/) asks | Proposed, for the same change, together with the gauge table in [budget.md](budget.md#exposure) and `deploy/grafana/measures.json` |
| The development shell's description, `repo` in `kindling.example.toml`, and kindling's role instructions and README | `katl-orchestrator`, `katl-dev/orchestrator` | `seter`, `katl-dev/seter` | Proposed, for the same change. The change touches `kindling/`, so the maintainer merges it. The maintainer also updates `repo` in their own `kindling.toml` when they rename the repository |
| Container image | None | `ghcr.io/katl-dev/seter-control-plane` | Settled |
| The runner's state and cache folders, and its root variable | `katl-runner` and `KATL_RUNNER_ROOT`, in the design only | `seter-runner` and `SETER_RUNNER_ROOT` | Settled in [runner.md](runner.md) |
| Attempt units | `katl-attempt-<id>`, in the design only | `seter-attempt-<id>` | Settled in [runner.md](runner.md) |

Names that belong to the target repository keep their katl names: the runner's mirror of it, `katl-check`, `scripts/katl-issue` and `scripts/katl-queue`. The dated records under [background/](../background/) are not updated.

## Review findings

Each finding is a problem found in review, followed by a proposed resolution. Unless a finding is marked taken up, its proposal is not yet agreed and is not reflected in the text above.

### 1. Approvals put the maintainer in the path of a routine release

The north star now has the orchestrator run a release cycle on its own, and its principle 7 keeps routine work from waiting on the maintainer. The Approvals above gated candidate and final publication, scope changes after a cut and milestone merges, which every release passes through, and [control-plane.md](control-plane.md) had a Release created by maintainer approval. No design said how a release is planned or how the maintainer steers without approving.

**Taken up** in [releases.md](releases.md), which settles [#64](https://github.com/katl-dev/orchestrator/issues/64) and is itself proposed, and in the text above. An action escalates only when it cannot be undone from the repository, exceeds a limit the maintainer set, or needs authority the orchestrator was not given. Publication ships on recorded evidence, a soak and the maintainer's hold; a Release planner plans each release; and every steering input and every answer has a GitHub form.

### 2. The maintainer cannot see on GitHub what needs them, or why

An Approval or an escalated Decision is a row behind the API. The maintainer steers through GitHub, where nothing marks the issue, and kindling's equivalent on [issue #70](https://github.com/katl-dev/orchestrator/issues/70) was a label with its reason cut short in a table.

**Taken up** in the text above, as [issues.md](issues.md#action-needed) proposes it: every Approval and every hold sets `kindling/action-needed` on its issue and posts one new comment that states what blocks it, why the orchestrator cannot resolve it and exactly what to do. Removing the label is the maintainer's answer, on GitHub, and a choice between options is written in a comment first or recorded with `seter approve` or `decide`; no code path removes the label. The notification is sent when the label is set, and `seter watch` lists the issues that carry it. A Decision no longer escalates at its deadline, so only the escalation set reaches the label.
