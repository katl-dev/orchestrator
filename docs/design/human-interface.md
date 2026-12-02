# Human interface

Status: draft · Part of [katl-orchestrator](../north-star.md)

The maintainer reads status when they want it and acts only on Approvals and Decisions sent to them. Nothing relays progress.

**API.** gRPC with an HTTP gateway, authenticated by maintainer token; runners use their own registration tokens. Read endpoints: lanes, WorkItems, attempts, releases, budget, event log. Write endpoints: approve or reject, answer a Decision, change scope, move an issue between lanes, pause or resume a lane, raise a cap.

**CLI, `katlop`.** `status`, `watch`, `approve`, `decide`, `scope`, `pause`, `budget`, `logs <attempt>`. `katlop watch` streams only events that need the maintainer.

**MCP server.** The same API as MCP tools, so any MCP-capable agent session can answer questions about the team and file approvals or scope changes. This replaces Main: it reads the record on request and is never woken by the team.

**Approvals** gate the actions that need maintainer authority today: candidate and final publication, security advisories, scope changes after a cut, milestone merges and budget raises. A controller that reaches one opens an Approval and waits; waiting costs nothing.

**Notifications** go out only for Approvals, Decisions that defaulted to escalation, ejections and lost runners. Delivery is a push to the phone or a GitHub mention, set in config.

## Open questions

- Is `katlop` the right name for the CLI of a project named katl-orchestrator?
- gRPC with an HTTP gateway is stated without alternatives. The runner and client both reach the API through the cluster's gateways, which constrains the transport ([deployment.md](deployment.md)).
