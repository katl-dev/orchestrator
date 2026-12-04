# Roles

Status: draft · Part of [katl-orchestrator](../north-star.md)

A role is the kind of job an attempt does; a worker is one attempt in a role.

A worker is one attempt with a brief in and a structured result out. Role templates replace `policy.toml` tiers and the spawn hook: the template fixes the profile, access and result schema, so a worker cannot start on the wrong settings. The profiles below carry over today's policy as the starting configuration; they are values in a file, and any of them can name another harness ([agent-layer.md](agent-layer.md#configuration)).

| Role | Profiles | Started by | Returns |
| --- | --- | --- | --- |
| Implementer (planned) | `claude/sonnet/medium` | WorkItem, when a plan exists | PR number, gates run, open risks |
| Implementer (unplanned) | `claude/sonnet/high` | WorkItem, low-risk work only | Same |
| Mechanical implementer | `claude/haiku/low` | WorkItem, for planned renames, moves, wording, config | Same |
| Architect | `claude/opus/medium` | WorkItem, for risky or contract changes | Plan with steps marked planned or mechanical |
| Debugger | `claude/sonnet/high`, then `claude/opus/medium` | WorkItem, on gate failure; the second profile after two failed fixes or an attempt limit | Cause, fix pushed or hand-back |
| Risky-change reviewer | `claude/fable/medium` | Review, for boot, disk, update, security or trust changes | Verdict, blockers, follow-ups |
| Brief reviewer | `claude/opus/medium` | Review, for briefs that define a contract or state machine | Verdict, required changes |
| Re-checker | `claude/sonnet/low` | Review, for a new head after approval | Approval still holds: yes or no |
| Journey runner | `claude/haiku/low`, `claude/sonnet/low` when exploratory | WorkItem and Release | Pass or fail, evidence path |
| Journey judge | `claude/sonnet/low` | After a failed journey | Real failure, flake or environment |
| Log reader | `claude/haiku/low` | Any worker or controller with a large log | The ten lines that matter |
| Groomer | `claude/sonnet/low` | Scope, on a schedule | Issue updates, readiness labels |
| Release-notes check | `claude/sonnet/medium` | Release, before each publishing tag | Corrections |
| Decision | `claude/opus/medium` | Any controller | One answer from a fixed set, with a reason |

**Briefs** hold the issue, the plan, the decision rules for this job ("if X fails, do Y; ask only if Z") and links, not pasted context. They carry only admitted text ([delivery.md](delivery.md#what-a-model-may-read)). Shared instructions come first and identical, the per-job brief last, so attempts of a role share a cache prefix.

**Results** follow a JSON schema per role and must fit in 15 lines. Detail goes on the PR. A schema is composed only of the field types in [delivery.md](delivery.md#what-a-result-may-cause), which fix how each field is validated and posted.

**Limits per attempt.** The runner enforces a spend cap from priced usage, a runtime limit and, where the harness reports compactions, a compaction limit (two by default); the orchestrator then dispatches the next attempt (see Runners). The WorkItem has a spend cap; hitting it opens a budget Approval instead of starting another attempt.

**Decisions** replace the Coordinator and leads as long-lived agents. A Decision gets the question, the rule that did not match, the options, a default and links. It starts small, answers once and ends, so it is cheap and leaves an auditable record.

## Review findings

Each finding is a problem found in review, followed by a proposed resolution. The proposals are not yet agreed and are not reflected in the text above.

### 1. Today's Codex roles have no place in the table

`policy.toml` in `katl-dev/katl` defines Codex profiles for delivery, review, debugging and rebase.

**Proposed.** Carry them over as second entries in the profile lists of the matching roles, so they are available for escalation and budget step-down without being the default, and add a rebase role, which the table lacks. Which role starts on Codex is then a one-line change made on evidence from the per-profile cost and outcome measures.

### 2. Reviewer independence can now be stated

**Proposed.** Each model alias in the configuration names its family, and a role may be marked independent of another. At dispatch the Review controller takes the first profile in the reviewer's list whose family differs from the one that wrote the head under review. It is checked at dispatch and not in the file, because the author's profile varies with escalation; start-up validation only requires that an independent role lists profiles from at least two families.

### 3. Results are capped at 15 lines, which some roles cannot meet

**Proposed.** See [delivery.md](delivery.md#review-findings), proposal 3.

### 4. A reviewer chosen afresh at each dispatch restarts the review

Proposal 2 takes the first eligible profile at every dispatch, so when the implementer escalates into the reviewer's family the reviewer changes too. A new reviewer judges the change from the start and raises what the previous one had accepted, which keeps review rounds from converging ([delivery.md](delivery.md#review-findings), finding 4).

**Proposed.** Amend proposal 2: the Review controller keeps the PR's previous reviewer profile while its family still differs from the author's, and only otherwise takes the first eligible profile, which then gets the earlier review in its brief. A plan is reviewed, where independence allows, by the reviewer whose findings it answers. Kindling implements this.

### 5. The Re-checker needs a comparison that ignores the base

The Re-checker decides whether an approval holds for a new head, but the table does not say what it compares. After a rebase, the PR's patch differs from the reviewed one in context lines, line numbers and blob hashes wherever the base changed near the change, so comparing the patches shows differences even when the change is the same, and the Re-checker cannot tell a kept change from an altered one.

**Proposed.** The runner gives the Re-checker the reviewed and current patches and an interdiff of the two computed from zero-context patches, with hunk line numbers and `index` lines removed, which is empty when the rebase kept the change. The Re-checker returns `holds` or `stale`, and is told to return `stale` when unsure, since a full review follows. A head that holds keeps its review, whatever that review's verdict. The heads it checks are those the resolver and fixer produce, the rebase role of finding 1 split in two as [delivery.md](delivery.md#review-findings) finding 5 proposes. Kindling implements this.
