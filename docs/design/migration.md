# Mapping and migration

Status: draft · Part of [seter](../north-star.md)

No long-lived agent survives the move; each becomes a controller, a worker or a client.

The current setup keeps working at every phase of the move, so stopping halfway costs nothing but the unfinished phases.

| Today | Becomes |
| --- | --- |
| Main (front desk, relay) | `seter` and `seter mcp`; reads on request, never woken |
| Coordinator | Scope, Budget and Release controllers, the Release planner, Decisions, and the escalation set of [releases.md](releases.md#the-escalation-set) in place of its approvals |
| Team A and Team B leads | WorkItem and Review controllers over one work order, with no lanes ([control-plane.md](control-plane.md#the-work-order)) |
| Release agent | Release controller plus Decision, release-notes and implementer workers |
| The Coordinator's washup with the Release agent | The Release controller's washup: a record code builds from the store and a Washup worker whose drafts are found work ([releases.md](releases.md#the-washup)) |
| Engineers, debuggers, reviewers, journeys, planner | Worker templates; the Engineer itself splits into the WorkItem controller, the runner's delivery job and implementer workers |
| `policy.toml` and the spawn hook | Role templates and profiles; policy holds by construction |
| Escalation table | Controller rules, with Decision as the fallback |
| Checkpoint files | Orchestrator SQLite and the event log |
| `scripts/codex-role` | The agent layer's Codex adapter |
| `katl-queue` | Its issue intake and issue graph move into this repository slice by slice, as the `issues` package the controllers use, and katl's copy is deleted as each slice is cut over ([issues.md](issues.md#moving-katl-queue)). Its queue commands are not moved: the Merge controller drives GitHub's native queue without them ([control-plane.md](control-plane.md#the-merge-controller)). Its CI upkeep (`prune-runs`, `ci-cost`, `cache`) stays katl's, in a command of its own ([issues.md](issues.md#ci-upkeep-stays-in-katl)) |

The agent team keeps `scripts/katl-issue` and `scripts/katl-queue` throughout: each becomes a wrapper around this repository's command when its slice is cut over ([issues.md](issues.md#moving-katl-queue)).

katl's tooling that runs the workflow is taken over, not run beside the orchestrator. The queue watcher service and the labels timer of katl's `katl-dev` Home Manager module are removed at the cut-over of the slice that replaces them, since a watcher running the orchestrator's code beside the Merge controller would be two owners of the merge queue. `katl-policy` and `scripts/codex-role` are removed once no agent team launches through them. katl keeps the rest of its contributor tooling and the tools that build, check and release the product.
