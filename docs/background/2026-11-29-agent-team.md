# The katl agent team on 2026-11-29

Status: record · Context for [katl-orchestrator](../north-star.md)

This is the team that katl-orchestrator replaces, and the measurements that motivated replacing it. It records a point in time and is not updated.

On 2026-11-29 (14:45Z to 23:10Z) the setup ran 199 agents. These shares of its spend, at list price, come from the topology:

- Team leads: 10%, mostly routing and queue work.
- Message-only turns: about half of the Coordinator's cost and 71% of Main's.
- Caches expiring while agents waited: about 7%.
- Rereading after compaction: about 13%.
- Policy drift: effort inherited from the parent, verifiers running on Sonnet instead of Haiku.

## Structure

Today's team is a tree of long-lived Claude Code agents. Reports go to the direct parent, GitHub is the record, checkpoint files hold running state, and `katl-queue` handles merging, including native stacks.

Each report going up and each decision coming down is a model turn at every layer it passes through; katl-orchestrator replaces these coordination layers with control loops.

| Role | Model | Effort (policy) | Does | Share of spend |
| --- | --- | --- | --- | --- |
| Main | Sonnet | low | Front desk: talks to the maintainer, relays decisions, quick mechanical actions | In "other", 6% |
| Coordinator | Opus | medium | Scope, releases, approvals; runs the teams | 6% |
| Team A lead | Sonnet | high | Release, plus extension build and publish; routing and queue | Leads together 10% |
| Team B lead | Sonnet | high | Extension node work, CI and tooling; routing and queue | Included above |
| Architects, decision agents | Opus | medium | Plans and design rulings | 14% |
| Release agent | Opus | not set | Branch cut to publication | In "other" |
| Engineers, implementers, debuggers | Sonnet; Haiku for planned mechanical steps | medium with a plan, otherwise high | Code, tests, PRs; an engineer owns an issue through merge | 37% |
| Reviewers | Fable; Sonnet for some re-checks | medium; low | Independent review of risky changes | 23% |
| Journeys, planner | Sonnet | low | User journeys, grooming | Journeys 5% |
| Searches, logs, gates | Haiku | not set | Lookups and test runs | In "other" |

Shares are of spend at list price on 29 November, 14:45Z to 23:10Z, across 199 agents, excluding Codex and CI. By model: Sonnet 56%, Fable 23%, Opus 22%, Haiku 0.2%. By token type: cache writes 46%, output 28%, cache reads 27%.

**How it got here**

| Change | PR |
| --- | --- |
| Lower effort; review only risky changes | #1202 |
| One model and effort policy, checked at agent start | #1271, #1348, #1357 |
| Engineer owns an issue through to merge | #1276 |
| Sonnet Main above an Opus Coordinator, Sonnet leads, Architect, plan first, compact and keep going | #1336 |
| Engineer splits planned work to Haiku (trial) | #1347 |
| One escalation table; leads report less | #1350, #1364 |
| Plain `gh` only; rewrite badly formed commands once | #1346, #1434 |
| Larger engineer window and later hand-off | #1390, #1410 |
| Larger lead window (queued) | #1462 |

Outside the repository: local hooks for compaction, checkpoint size and banned commands.

**Where it differs from its own policy**

- Effort mostly is not applied: many agents inherit their parent's.
- The larger engineer window had no visible effect.
- Haiku is barely used: most verifier runs used Sonnet.

## Other measurements cited by the designs

- The one-command ship estimate alone was about 12% of spend.
- A single fix took about 7% of the evening's spend over 54 compactions.
- Codex also runs in this team, through `scripts/codex-role`, for implementation and rebase. Its spend is excluded from the shares above.
