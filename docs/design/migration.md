# Mapping and migration

Status: draft · Part of [seter](../north-star.md)

No long-lived agent survives the move; each becomes a controller, a worker or a client.

This design maps what replaces each part of katl's agent team and of the tooling that runs its development workflow. Building each replacement is this repository's work. Every change katl makes to be developed by seter, and every removal once it is, is katl's migration job and is listed in [katl-migration.md](../katl-migration.md), not here.

| Today | Becomes |
| --- | --- |
| Main (front desk, relay) | `seter` and `seter mcp`; reads on request, never woken |
| Coordinator | Scope, Budget and Release controllers, the Release planner, Decisions, and the escalation set of [releases.md](releases.md#the-escalation-set) in place of its approvals |
| Team A and Team B leads | WorkItem and Review controllers over one work order, with no lanes ([control-plane.md](control-plane.md#the-work-order)) |
| Release agent | Release controller plus the admission and fix-release Decisions, the Journey judge, the Release-notes check and implementer workers |
| The Coordinator's washup with the Release agent | The Release controller's washup: a record code builds from the store and a Washup worker whose drafts are found work ([releases.md](releases.md#the-washup)) |
| Engineers, debuggers, reviewers, journeys, planner | Worker templates; the Engineer itself splits into the WorkItem controller, the runner's delivery job and implementer workers |
| `policy.toml`, `katl-policy` and the spawn hook | Role templates and profiles; policy holds by construction |
| Escalation table | Controller rules, with Decision as the fallback |
| Checkpoint files | Orchestrator SQLite and the event log |
| `scripts/codex-role` | The agent layer's Codex adapter |
| `katl-queue`, with `scripts/katl-issue` and `scripts/katl-queue` | Its issue intake and issue graph move into this repository slice by slice, as the `issues` package the controllers use ([issues.md](issues.md#moving-katl-queue)). Its queue commands are not moved: the Merge controller drives GitHub's native queue without them ([control-plane.md](control-plane.md#the-merge-controller)). Its CI upkeep (`prune-runs`, `ci-cost`, `cache`) is not the orchestrator's job and has no replacement here ([issues.md](issues.md#ci-upkeep-stays-in-katl)) |
| The queue watcher service and the labels timer of the `katl-dev` Home Manager module | The Merge controller, the one owner of the merge queue, which keeps no pull-request state labels ([control-plane.md](control-plane.md#the-merge-controller)) |
| `katl-release` (`scripts/katl-release` and `cmd/katl-release`) | The Release controller, which runs release management as its own control loop: what a release holds, the cut, its candidates, its evidence and following it to the final ([releases.md](releases.md), as [#457](https://github.com/katl-dev/orchestrator/issues/457) decides it). The target's workflows that build, sign and publish a release are not replaced |

katl's tooling that runs the workflow is taken over, not run beside the orchestrator: a watcher beside the Merge controller would be two owners of the merge queue, and a release command beside the Release controller two owners of a release. seter neither calls nor wraps the tooling it replaces, and no design here has a stage in which both run. katl keeps the rest of its contributor tooling and the tools that build, check and release the product.
