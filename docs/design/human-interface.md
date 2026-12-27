# Human interface

Status: draft · Part of [seter](../north-star.md)

The maintainer leads the orchestrator from GitHub and reads its status through a client when they want it. They steer with the inputs of [releases.md](releases.md#steering), act only on what the escalation set of [releases.md](releases.md#the-escalation-set) sends them, and are never a step in routine work. Nothing relays progress.

**API.** gRPC with unary calls, defined by a schema in this repository, served on the cluster's internal gateway, or on a local socket by [the single binary](deployment.md#the-single-binary), and authenticated by maintainer token; runners use their own tokens ([deployment.md](deployment.md#transport-and-routes)). Read endpoints: the work order, WorkItems, attempts, releases, budget, event log. Write endpoints: answer an open Decision before its role does, record a choice that an escalation's statement offers, reset an item's counters, change scope, and pause new work or a release. A write that has a native GitHub form is made in that form: scope is a milestone, and a pause a hold on the control issue or the release issue ([releases.md](releases.md#the-control-issue)). A write that has none, an answer, a choice or a reset, is recorded in the store, and the App posts it on the issue for people to read and never reads it back ([control-plane.md](control-plane.md#fields-and-where-they-live)). Every escalation can still be answered on GitHub alone ([releases.md](releases.md#answering-off-the-network)). Removing `kindling/action-needed`, which approves an Approval, releases a hold and resumes paused work or a release, is never a write of the API: only the maintainer removes that label, on GitHub ([issues.md](issues.md#action-needed)). A configured cap is raised in configuration.

**CLI, `seter`.** `status`, `watch`, `approve`, `decide`, `scope`, `pause`, `budget`, `logs <attempt>`. `seter approve` shows what an Approval authorises and the evidence behind it, records a choice its statement offers, and links the issue or advisory where the maintainer gives the answer. `seter watch` lists the issues and pull requests that carry `kindling/action-needed` and the draft advisories waiting to be published, read by polling a cursor. `seter status` also lists the issues from accounts that are not trusted that wait for the maintainer's readiness label ([releases.md](releases.md#outside-issues)), and each gap the control plane finds in the target repository's settings, which warns and stops nothing ([target-repository.md](target-repository.md#repository-settings)).

**MCP server.** The same API as MCP tools, served by `seter mcp` on its standard input and output as a client of the API, so any MCP-capable agent session can answer questions about the team and make the same writes. This replaces Main: it reads the record on request and is never woken by the team.

**Approvals** are the escalations that authorise one action: publishing a security advisory, and merging a head that changes a protected section of the north star. Every other escalation is a hold on one item, such as a WorkItem at its spend cap or a `maintainer` need. Which actions escalate, and by what criterion, is [releases.md](releases.md#the-escalation-set)'s; candidate and final publication, scope changes after a cut, milestone merges and budget raises are not among them and are settled by the rules that replace those gates. A controller that reaches an escalation waits on that one action or item, and nothing else waits on it. An Approval and a hold appear on their issue or pull request as [Action needed](issues.md#action-needed), with a statement of what to do, and removing the label is the answer where no choice is needed. An advisory is the exception, because its draft is private: it is answered by publishing or closing the draft on GitHub.

**Decisions** are answered by their role and never wait for the maintainer. At its deadline a Decision takes its default ([control-plane.md](control-plane.md#controllers)). The maintainer may answer one first through the API, and otherwise changes an outcome by steering.

**Notifications** go out only when an issue or pull request enters Action needed, when a draft advisory is ready to publish, when waiting work has had no registered runner able to take it for longer than configuration allows, when the milestone seter works has no workable issue left ([releases.md](releases.md#working-a-named-milestone)), when the set of gaps the control plane finds in the target repository's settings changes ([runner.md](runner.md#pushes-and-fencing)), and when the control plane will not work on its store until the operator restores or initialises it ([deployment.md](deployment.md#store-initialisation)), which only a push reaches. A runner that sleeps within its grace period, an ejection from the queue and a Decision notify nobody, since each is settled by a rule. Delivery is a push to the phone or a GitHub mention, set in config. Entering Action needed also posts a new comment, which GitHub notifies on.

## Names

The orchestrator is named seter, pronounced *SAY-ter*. The maintainer chose the name ([#61](https://github.com/katl-dev/orchestrator/pull/61)). [#5](https://github.com/katl-dev/orchestrator/issues/5) settled its commands and the fixed identities that carry its name, and code and manifests take them from this section.

### Commands

There are three binaries. Each is a thin `main` under `cmd/<name>/`. The flake's `seter` package builds all three on Linux, so a machine installs one thing; on a system where no runner runs, it builds `seter` alone.

| Command | Where it runs | What it is |
| --- | --- | --- |
| `seter` | The maintainer's machine | The maintainer's CLI over the API, with the verbs above, and the MCP server as `seter mcp`. It also holds the commands that need no control plane: `seter attempt`, the [standalone use of the agent layer](agent-layer.md#standalone-use), and the commands that replace `katl-queue`'s issue subcommands, each named when its slice lands. Its queue subcommands are not replaced ([issues.md](issues.md#moving-katl-queue)). On Linux, `seter local` runs the control plane and a runner together in one process, and `seter local store init` initialises its store ([deployment.md](deployment.md#the-single-binary)) |
| `seter-control-plane` | The cluster, as the only command in the image `ghcr.io/katl-dev/seter-control-plane` ([deployment.md](deployment.md#workload)) | The controllers, the store, and the API, webhook and metrics listeners. Its one subcommand, `seter-control-plane store init`, is the operator's step that initialises a new store ([deployment.md](deployment.md#store-initialisation)) |
| `seter-runner` | Each local machine, as the user systemd unit `seter-runner.service` | The runner ([runner.md](runner.md)). Each attempt it starts is a unit named `seter-attempt-<id>`, and every unit it starts sits in a slice under `seter.slice` ([runner.md](runner.md#where-attempts-run)) |

Proposed: [practice comparisons](delivery.md#what-the-next-author-inherits) run locally as `kindling experiment -config FILE -run DIR`. The directory identifies one sealed run, so invoking it again resumes that run or reads its final report. The command uses the practices Kindling drives and needs no GitHub connection or seter service.

In the distributed mode the split follows where each binary runs and what authority it holds, not how the code is packaged:

- **The control plane has its own binary** so that its image holds only what the control plane imports. The network policy enforces that the control plane never calls a model. A separate binary also keeps the runner and every harness adapter out of the image. Proposed: a test of `seter-control-plane`'s import graph fails if the graph reaches the runner or an adapter package of the agent layer. `seter local` changes neither, because the image never holds `seter`.
- **The runner has its own binary** because it is a service with its own lifecycle. When it restarts it adopts the running attempt units. Its configuration holds the runner's token, while the CLI's configuration holds the maintainer's token. `systemctl --user` and the logs show it under its own name.
- **The standalone attempt and the issue commands are subcommands of `seter`.** A person or a script runs them, and none of them needs the control plane. Putting them in one binary means a machine installs them once, for all of them. The runner calls the agent layer as a package, and the control plane calls `issues/` and `queue/` as packages, so neither of them runs these commands.
- **The single binary is `seter local`, not a fourth command.** The mode exists so that one build is enough to try a change, and a separate `seter-local` would need a second build for the CLI that reads it. The control plane and the runner are each a package that their own command and `seter local` both start, so the mode adds an assembly and no second implementation. The cost is a larger `seter` that also links the controllers and the runner, on a machine that runs both anyway.
- **The CLI is `seter`, not `katlop`.** The command the maintainer types most carries the project's name. `katlop` named the target repository, which is configuration.

| Alternative | Outcome |
| --- | --- |
| A single `seter` binary, the image's included, whose subcommands are the control plane and the runner, as Nomad and k3s do | Rejected for the distributed mode. The image would carry the runner and the agent layer's adapters, which the control plane must never run. `seter local` takes the idea for one machine alone, and the image keeps its own binary. |
| A fourth binary, `seter-local`, for the single-binary mode | Rejected, for the reason above. |
| One binary for each job, adding `seter-attempt` and a separate issues command | Rejected. It gives a machine two more names to install, for commands that the same callers run in the same way as `seter`. |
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
| Helm chart | None | `oci://ghcr.io/katl-dev/charts/seter-control-plane`, from `charts/seter-control-plane/` | Settled |
| The runner's state and cache folders, and its root variable | `katl-runner` and `KATL_RUNNER_ROOT`, in the design only | `seter-runner` and `SETER_RUNNER_ROOT` | Settled in [runner.md](runner.md) |
| Attempt units | `katl-attempt-<id>`, in the design only | `seter-attempt-<id>` | Settled in [runner.md](runner.md) |
| WorkItem branch | None | `seter/issue-<number>` | Settled |
| The target configuration's path in the target repository | `.orchestrator/target.toml`, a deployment setting, in the design only | `.seter/target.toml`, fixed | Settled in [target-repository.md](target-repository.md#the-file) |

Names that belong to the target repository keep their katl names: the runner's mirror of it, `katl-check`, `scripts/katl-issue` and `scripts/katl-queue`. The dated records under [background/](../background/) are not updated.
