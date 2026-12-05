# Roles

Status: draft · Part of [katl-orchestrator](../north-star.md)

A role is the kind of job an attempt does; a worker is one attempt in a role.

A worker is one attempt with a brief in and a structured result out. Role templates replace `policy.toml` tiers and the spawn hook: the template fixes the profile, access and result schema, so a worker cannot start on the wrong settings. The profiles below carry over today's policy as the starting configuration; they are values in a file, and any of them can name another harness ([agent-layer.md](agent-layer.md#configuration)).

| Role | Profiles | Started by | Returns |
| --- | --- | --- | --- |
| Implementer | An escalation list; a list of one never escalates | WorkItem, once a plan is in force or for an issue the Designer drafted | PR number, gates run, open risks |
| Mechanical implementer | `claude/haiku/low` | WorkItem, for planned renames, moves, wording, config | Same |
| Planner | `claude/opus/high` | WorkItem, before the first implementer attempt on an issue the Designer did not draft ([delivery.md](delivery.md#delivery-loop)) | Plan: files and approach, code to reuse, Done-when, the wrong implementation a test must reject, what is out of scope; steps marked planned or mechanical |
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

**Limits per attempt.** The runner enforces a spend cap from priced usage, a runtime limit on each turn and, where the harness reports compactions, a compaction limit (two by default), and a stopped attempt hands over ([delivery.md](delivery.md#handing-over)); the orchestrator then dispatches the next attempt (see Runners). The WorkItem has a spend cap; hitting it opens a budget Approval instead of starting another attempt.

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

### 6. No role writes a design, investigates a spike or decides what unblocks a stopped issue

The Planner plans one change. Nothing in the table writes the design a `kind/design` issue asks for or answers the question a `kind/spike` issue asks, so either one that blocks work waits for the maintainer, and a WorkItem that stops goes to a general Decision with no defined answers. Kindling's first run on [issue #70](https://github.com/katl-dev/orchestrator/issues/70) stopped on the design and Decision gaps, and four open spikes block designs and tasks with nothing to work them.

**Proposed.** Add five rows, specified in [issues.md](issues.md). Finding 7 adds a sixth.

| Role | Profiles | Started by | Returns |
| --- | --- | --- | --- |
| Design proposer | `claude/opus` and `codex/astra`, one attempt each | WorkItem, for a design issue that blocks selected work | A short proposal and the unknowns that would change it |
| Designer | `claude/fable/medium` | WorkItem, once the proposals are in and their spikes have merged | A documentation change and the tracker changes it makes, or `settled` with where the designs already decide it |
| Investigator | `claude/opus/high`, then `codex/sol/high` | WorkItem, for a spike that blocks selected work | A report under `docs/spikes/`, `answered` or `inconclusive`, and up to five typed follow-ups that name which of the spike's dependants wait for each |
| Spike reviewer | A profile from another family than the Investigator's | Review, for an Investigator's report | Verdict against the spike criteria, on the report and its follow-ups together |
| Triager | `claude/opus/medium`, then `codex/sol/medium` | WorkItem, when an attempt stops on a `prerequisite` or `design` need or a limit is spent | One of `retry`, `existing`, `task`, `design`, `maintainer`, with a draft or a statement |

A role template also declares the paths its change may touch, which the runner checks before it commits; the Designer's and the Investigator's are the documentation. The Designer writes no code and runs no tests or builds: its job is the decision and the work it leaves, and the checks are code's. A template also says whether the role has its harness's web tools: every role that writes a change does, and the roles that judge one do not ([delivery.md](delivery.md#equipped-attempts)). The Investigator's template is the only one that also asks for the other harnesses' sign-ins and the scratch tokens, which [issues.md](issues.md#what-this-accepts) states as an accepted risk and no containment. Designs are written on the strongest profile because a wrong design costs every change built on it, and nothing reviews them after it ([issues.md](issues.md#design-issues)), so the cheaper proposers do the wide exploration and the Designer runs once. The Triager is a Decision with a fixed answer set and its own brief, listed separately because it reads the repository.

No role grooms a spike's report into issues. The Investigator returns the follow-ups, the reviewer judges them with the report, and the WorkItem controller files them through intake, moves the spike's dependants onto them and closes the spike last ([issues.md](issues.md#grooming)). The scheduled Groomer reads the filed issues like any other.

Every role that can fail to finish returns `stopped` with a typed need in place of a question. An authoring role whose own build, test and fix loop does not converge returns the `handover` need, and what it wrote is kept for the attempt that follows ([delivery.md](delivery.md#handing-over)). There is no preflight: an agent fetches a module when it needs one, and the `environment` need remains only for reloading the shell after it added a tool ([issues.md](issues.md#the-environment-need)).

### 7. One reviewer weighs correctness and structure together, and structure loses

The reviewers in the table judge a change for correctness, and nothing asks separately whether the change does in a second way what the repository already does. In `katl-dev/katl` the reviewer was given both duties, and the evidence in [delivery.md](delivery.md#evidence) is that a duplicate it saw was recorded as a minor follow-up and merged.

**Proposed.** Add two rows, specified in [delivery.md](delivery.md#architectural-review).

| Role | Profiles | Started by | Returns |
| --- | --- | --- | --- |
| Scout | `claude/haiku/low`, then `codex/luna/low`; the next after a miss on the same pull request | Review, for a head that adds code outside tests | Up to fifteen candidates: a part of the change, and the places that already do something like it, each with what it does, what it is used for, its callers and how it differs. No judgment |
| Architecture reviewer | `claude/opus/medium`, then `codex/sol/medium`; the first whose family differs from the author's | Review, before the correctness review, when the scout reported a candidate | From the scout's report and the diff, up to ten instances of a similar or duplicate way of doing something, each with its risk of diverging, the cost of joining them now, and a decision of `leave`, `consolidate` or `issue` |

The correctness reviewers stop weighing duplication and treat this result as settled.

### 8. A strong model is paid to search

Several roles on the stronger profiles begin by finding things: where something is done, which lines of a log matter, which files a change touches. That reading is wide and needs little judgment, and on a strong profile it is most of the attempt's input.

**Proposed.** Searching is a cheap attempt's job or code's, and a strong model is handed what was found, as places with excerpts that code cut, and opens more only when it must. The maintainer set this for the architectural review. It is applied where the search can be separated from the judgment, and not where reading is the work.

| Role | Applied | How, or why not |
| --- | --- | --- |
| Architecture reviewer | Yes | The scout's report; its instances must lie within reported sites |
| Planner | No | It plans before a head exists, so there is no scout report to give it; it searches the repository and the tracker itself |
| Debugger | Yes, as already designed | The failure bundle is built without a model and the Log reader cuts large logs ([delivery.md](delivery.md#delivery-loop)) |
| Implementers | Yes, as already designed | The context pack is built without a model |
| Triager | Partly | Its brief holds the evidence and the nearest issues by the scorer. It still checks the claimed obstacle against the repository itself, because what to look for is not known until it reads the claim |
| Designer | No | Reading the designs is the work, they are a few thousand lines, and a cheap summary drops the qualifications a design decision turns on. Revisit if a designer attempt's input grows with the designs |
| Correctness reviewers | No | The diff and what surrounds it are what they judge, and a finding often lies in code nobody thought to cite |
| Investigator | No | Finding out is its job |

Input tokens per attempt by role are the measure that shows where this is worth extending. The implementers' row changes with [delivery.md](delivery.md#the-inner-loop): an implementer returns a change it has run focused tests on, and "gates run" in its result is the runner's fact and no claim of the agent's.
