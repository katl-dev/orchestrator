# Mapping and migration

Status: draft · Part of [seter](../north-star.md)

No long-lived agent survives the move; each becomes a controller, a worker or a client.

| Today | Becomes |
| --- | --- |
| Main (front desk, relay) | `seter` and `seter mcp`; reads on request, never woken |
| Coordinator | Scope, Budget and Release controllers, the Release planner, Decisions, and the escalation set of [releases.md](releases.md#the-escalation-set) in place of its approvals |
| Team A and Team B leads | WorkItem and Review controllers, configured per lane |
| Release agent | Release controller plus Decision, release-notes and implementer workers |
| Engineers, debuggers, reviewers, journeys, planner | Worker templates; the Engineer itself splits into the WorkItem controller, the runner's delivery job and implementer workers |
| `policy.toml` and the spawn hook | Role templates and profiles; policy holds by construction |
| Escalation table | Controller rules, with Decision as the fallback |
| Checkpoint files | Orchestrator SQLite and the event log |
| `scripts/codex-role` | The agent layer's Codex adapter |
| `katl-queue` | Moved into this repository slice by slice, as the `issues` and `queue` packages the controllers and kindling use; katl's copy is deleted as each slice is cut over ([issues.md](issues.md#moving-katl-queue)) |

The agent team keeps `scripts/katl-issue` and `scripts/katl-queue` throughout: each becomes a wrapper around this repository's command when its slice is cut over ([issues.md](issues.md#moving-katl-queue)).
