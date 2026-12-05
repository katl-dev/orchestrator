# Human interface

Status: draft · Part of [katl-orchestrator](../north-star.md)

The maintainer reads status when they want it and acts only on Approvals and Decisions sent to them. Nothing relays progress.

**API.** gRPC with unary calls, defined by a schema in this repository, served on the cluster's internal gateway and authenticated by maintainer token; runners use their own tokens ([deployment.md](deployment.md#transport-and-routes)). Read endpoints: lanes, WorkItems, attempts, releases, budget, event log. Write endpoints: approve or reject, answer a Decision, change scope, move an issue between lanes, pause or resume a lane, raise a cap.

**CLI, `katlop`.** `status`, `watch`, `approve`, `decide`, `scope`, `pause`, `budget`, `logs <attempt>`. `katlop watch` shows only events that need the maintainer, read by polling a cursor.

**MCP server.** The same API as MCP tools, served by the CLI on its standard input and output as a client of the API, so any MCP-capable agent session can answer questions about the team and file approvals or scope changes. This replaces Main: it reads the record on request and is never woken by the team.

**Approvals** gate the actions that need maintainer authority today: candidate and final publication, security advisories, scope changes after a cut, milestone merges and budget raises. A controller that reaches one opens an Approval and waits; waiting costs nothing.

**Notifications** go out only for Approvals, Decisions that defaulted to escalation, ejections and lost runners. Delivery is a push to the phone or a GitHub mention, set in config.

## Open questions

- Is `katlop` the right name for the CLI of a project named katl-orchestrator?

## Review findings

Each finding is a problem found in review, followed by a proposed resolution. The proposals are not yet agreed and are not reflected in the text above.

### 1. Approvals put the maintainer in the path of a routine release

The north star now has the orchestrator run a release cycle on its own, and its principle 7 keeps routine work from waiting on the maintainer. The Approvals above gate candidate and final publication, scope changes after a cut and milestone merges, which every release passes through, and [control-plane.md](control-plane.md) has a Release created by maintainer approval. No design says how a release is planned or how the maintainer steers without approving.

**Proposed.** Settle it in [#64](https://github.com/katl-dev/orchestrator/issues/64): state the criterion by which an action needs the maintainer's authority, keep an Approval only for those, and turn every other gate into a rule or a Decision with a default and a deadline.

### 2. The maintainer cannot see on GitHub what needs them, or why

An Approval or an escalated Decision is a row behind the API. The maintainer steers through GitHub, where nothing marks the issue, and kindling's equivalent on [issue #70](https://github.com/katl-dev/orchestrator/issues/70) was a label with its reason cut short in a table.

**Proposed.** [issues.md](issues.md#action-needed): every Approval and every Decision that escalates sets `kindling/action-needed` on its issue and posts one new comment that states what blocks it, why the orchestrator cannot resolve it and exactly what to do. Removing the label is the maintainer's answer where no choice between options is needed, and `katlop approve` and `decide` remain for the rest. The notification above is sent when the label is set. `katlop watch` lists the issues that carry it.
