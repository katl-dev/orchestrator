# Delivery

Status: draft · Part of [katl-orchestrator](../north-star.md)

## Delivery loop

The Engineer role goes away. The outer loop (plan, deliver, gates, review, fix, merge) runs in the WorkItem controller; the inner loop (edit, check, fix) runs on the runner inside one delivery job; the worker only writes code.

A **delivery job** is the pod spec of this design: the plan step, the worker template, the checks to run, and limits on rounds, compactions and spend. Like a CI job it is a list of steps, some run by a model and some by scripts:

1. **Prepare** (runner): worktree, and a context pack built without a model: the files the plan names, their direct dependencies from `go list`, nearby tests, the commands the worker will need.
2. **Implement** (model): the worker takes the step and ends its turn when it thinks it is done. It does not run the full gates.
3. **Check** (runner): affected packages first, then the step's checks, via `go test -json`, turned into a failure report of at most about 40 lines: failing tests, first error with `file:line`.
4. **Fix** (model): the runner resumes the same session with the report where the harness can resume, so the cache is still warm; otherwise it starts a fresh attempt with the report.
5. **Stop early** on no progress (the same failing set twice), the round limit (3 to start) or an attempt limit, and report to the control plane.
6. **Commit and push** (runner), with the message from the worker's result.
7. **Evidence and report** (runner): test summary and usage to the control plane, which runs full gates and review.

**Implement efficiently**

- One plan step per job: each job starts small and commits, so contexts stay below compaction.
- Test first where the plan allows: the plan names the acceptance test, a cheap worker writes it failing, the implementer aims at it.
- Mechanical steps marked in the plan go to the mechanical implementer role as their own jobs.
- Results are JSON with no narration; detail goes on the PR.

**Test efficiently**

- The model never reads raw test output. While coding it uses `katl-check` for capped compile and test results; the runner's own runs feed it reports.
- Narrowest first: affected packages in the inner loop, full gates once at the end, VM journeys only at the PR gate.
- The runner reruns a failing test and checks the known-flake list before reporting; flakes become their own issues and are never debugged in the job.
- Warm build caches per runner save wall time; while the runner tests, the worker's turn is over and costs nothing.

**Debug efficiently**

- A debugger is a separate job, started when a delivery job stops for no progress or its round limit.
- It gets a failure bundle built without a model: the diff, every round's failure report, the reproduction command, the relevant log lines (parsed, or extracted by the log reader role when unstructured).
- Fixed loop: hypothesis, minimal reproduction, fix. It reports the hypotheses it ruled out so the next attempt does not repeat them.
- The debugger role's first profile, then its next with the ruled-out list after two failed fixes, then a Decision or the maintainer.

**Measure per loop**: rounds per job, share of tokens from tool results, no-progress stops, flakes caught by reruns, dollars per merged PR. A high tool-result share means the reports and wrappers are not compact enough.

## Agent boundary

Agents work inside their worktree and return a structured result; the runner and control plane carry out every side effect from it. Agents never reach the control plane or GitHub and hold no credentials, so a confused agent cannot push, label or merge.

**What an agent can call.** A few runner commands on `PATH`, documented in the role instructions. Plain commands work on every harness and add nothing to each request's prefix, unlike MCP tool definitions.

- `katl-check`: capped compile and test results while coding.
- `katl-context <ref>`: the issue, plan, PR diff or earlier reports, from the runner's local copy.
- Stop and ask: the agent ends the attempt with `needs_decision` and its question. The control plane batches the ask, and the runner resumes the same session with the answer.

**Where the mechanical work goes.** The one-command ship estimate alone was about 12% of spend.

| Task | Today | Moves to |
| --- | --- | --- |
| Branch and worktree setup | Agent | Runner, on lease |
| Commit | Agent | Runner, with the message from the result |
| Push, force-push with lease | Agent | Runner, with a token for the attempt |
| Clean rebase | Agent | Runner; a conflict becomes a short rebase job |
| Checks, gates, journeys | Agent | Runner, with compact reports |
| Open or update the PR | Agent | Control plane, from the result; the agent writes only the summary |
| Evidence and gate results on the PR | Agent | Runner gathers, control plane posts |
| Review findings | Reviewer | Control plane posts the reviewer's JSON |
| Follow-up issues | Agent | Control plane, from the result, after checking for duplicates |
| Labels, enqueue, auto-merge, stacks | Agent with `katl-queue` | Merge controller |
| Watching CI and the queue | Agent, waiting | Control plane |
| Worktree and VM clean-up | Agent with trusted scripts | Runner |
| Checkpoints and status reports | Agent | Gone; the event log replaces them |

Agents keep reading and writing code and tests, finding causes, judging reviews and failures, answering decisions, and the text that needs judgment (commit messages, PR summaries, follow-up wording), all as result fields.

**Batched asks.** The control plane collects asks of one kind (admission checks, failure classification, triage, stack re-checks) for up to 10 to 15 minutes or about 8 items, then sends one call and gets one answer per item. Only asks that share context are batched, so items cannot sway each other. P0s, release blockers and anything an attempt is waiting on skip the batch. An unusable answer re-asks only its item.

## Open questions

- Commit granularity: one commit per plan step, squashed at merge, or kept?

## Review findings

Each finding is a problem found in review, followed by a proposed resolution. The proposals are not yet agreed and are not reflected in the text above.

### 1. The delivery job is written for a Go repository with katl's tools

The context pack uses `go list`, the checks use `go test -json`, and the flake list and gates are katl's.

**Proposed.** The target-repository contract in [control-plane.md](control-plane.md#review-findings), proposal 3: the context pack, checks and reports come from commands the target repository configures, against schemas the orchestrator owns.

### 2. Text from issues and PRs reaches a model, and text from a model reaches GitHub

A brief links issue and PR content, and the result supplies the commit message, PR summary and follow-up issues that the control plane then posts.

**Proposed.** Inbound, an issue is admitted only when an allowlisted account wrote it or applied its readiness label, and `katl-context` serves only text written by allowlisted accounts and by the App. Outbound, every result field is data: its schema caps its length; mentions, issue-closing keywords and HTML comments are neutralised before posting, so a result can neither notify people, close issues nor imitate an orchestrator marker; and a commit message is a subject and a body with no trailers.

### 3. A plan does not fit the result

Results must fit in 15 lines, the Architect returns a plan with steps, and agents cannot write to GitHub.

**Proposed.** A result is a small JSON document plus files. The role template declares the file names a role may return, the agent writes them to an output folder in `reports/`, the runner collects only declared names within a size cap, and the control plane posts them. The 15-line limit then applies to the JSON alone.

### 4. Review rounds have no limit that leads anywhere but the maintainer

The outer loop sends every blocking review back to a fix, and only an attempt limit stops it. In kindling, [issue #9](https://github.com/katl-dev/orchestrator/issues/9) went through three reviews of [PR #59](https://github.com/katl-dev/orchestrator/pull/59), and each raised a blocker the previous one had not mentioned, until the attempt limit handed the issue to the maintainer. The rounds did not converge because the reviewer reported one problem per pass and the last blocker needed a mechanism no design named; a stronger implementer would have fixed neither.

**Proposed.** A first review reports every blocking finding. A later review gets the earlier review and the diff since its head, checks the earlier findings, and raises a new one only in changed code or for a defect it missed that causes a concrete failure, marked as such. The reviewer returns a third verdict, `design`, when the findings need a decision the issue and designs do not make. That verdict, or a configured number of reviews asking for changes since the last plan, starts the Architect on the rejected head instead of another fix. A reviewer from another family reviews the plan before anyone implements it, the implementer then follows it, and later reviews judge the change against it. Architect attempts have their own limit, and an Architect that finds the decision belongs to the maintainer asks instead of choosing. Kindling implements this ([kindling/README.md](../../kindling/README.md)).

### 5. Rebases spend the implementer's attempts on mechanical work

The agent-boundary table gives a clean rebase to the runner and turns a conflict into a short rebase job, but says nothing of a rebase that applies and no longer builds, or of what review the result needs. In kindling a conflict went to the implementer as one of its attempts, a clean rebase was pushed unchecked so a broken build came back through CI as another, and a resolved head got a full review that reopened review on #9.

**Proposed.** The runner rebases and runs the checks before pushing. A conflict goes to a resolver on a cheap profile that resolves the markers and nothing else; a resolved or clean rebase that fails the checks gets one attempt from a fixer a tier below the implementer, folded into the PR's last commit. Either may answer that the work needs judgment, and the work then goes to the implementer; a fixer that fails leaves the rebase to be pushed as it is and fixed from CI. Neither counts against the implementer's attempts, and both keep the PR's commit message. A head they changed goes to the Re-checker before a full review ([roles.md](roles.md#review-findings), finding 5). Kindling implements this.
