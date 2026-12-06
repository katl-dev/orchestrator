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

Migrate in five phases. Each runs alongside the current setup and has an exit test before the next starts.

1. **Agent layer.** Build the agent layer with Claude Code and Codex adapters and its standalone command: explicit profile and folder, session references, JSON result with usage ([agent-layer.md](agent-layer.md#standalone-use)). Use it from the current agents in place of `scripts/codex-role`. One interface with two adapters replaces the per-harness launcher scripts. Also finish #1475 and #1477, which become the runner's compaction limit and its push-and-enqueue step. Exit: every engineer attempt reports usage per PR.
2. **Runner and WorkItem controller for Lane B.** Orchestrator in kube with SQLite and its backup, runners registering, WorkItem controller driving Lane B issues end to end; the Team B lead stops. Exit: a week of Lane B at equal or better merge rate and lower dollars per PR than Lane A.
3. **Review and Merge controllers.** Reviews route to PR owners; the Merge controller queues both lanes through the `queue` package, which by then holds what `katl-queue` did; the Team A lead stops. Exit: no review or merge step needs a lead for a week.
4. **Scope, Budget, Decisions, client.** The Coordinator and Main stop; `seter` and `seter mcp` go live. Exit: a week with every pool's limits paced to its reset and every escalation recorded as a Decision or Approval.
5. **Release controller.** Run the next release with the controller and the Release agent side by side, the agent having the final say. Exit: one release where the controller's steps match the agent's; then the agent stops. Before the controller publishes a final alone, katl's `release` environment answers its approval through the App's deployment protection rule ([releases.md](releases.md#evidence)), a change in `katl-dev/katl`.

The current setup keeps working at every phase, so stopping halfway costs nothing but the unfinished phases.

The move of `katl-queue` runs beside these phases and does not wait for them. Issue intake moves first, because kindling needs it now, and the agent team keeps `scripts/katl-issue` and `scripts/katl-queue` throughout: each becomes a wrapper around this repository's command when its slice is cut over ([issues.md](issues.md#moving-katl-queue)). The pull-request and merge-queue slices must be cut over before phase 3 starts.

## Review findings

Each finding is a problem found in review, followed by a proposed resolution. The proposals are not yet agreed and are not reflected in the text above.

### 1. Phase 2's exit test compares two lanes that do different work

Lane A is release and extension publishing and Lane B is nodes, CI and tooling, so a lower cost per PR in Lane B may reflect the work.

**Proposed.** Phase 1 records dollars per merged PR and merge rate per lane. Phase 2 exits when a week of Lane B under the orchestrator matches or beats Lane B's own phase 1 figures on both.

### 2. Phase 1 depends on two katl issues, #1475 and #1477

**Proposed.** Check their state as part of adopting the standalone command in katl, before phase 2 is planned.
