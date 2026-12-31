# Delivery

Status: draft · Part of [seter](../north-star.md)

## Delivery loop

The Engineer role goes away. The outer loop (plan, deliver, gates, review, fix, merge) runs in the WorkItem controller; the inner loop (edit, check, fix) runs on the runner inside one delivery job; the worker writes the change and hands it over when it has seen it work.

A **delivery job** is the pod spec of this design: the plan step, the worker template, the checks to run, and limits on rounds, compactions and spend. Like a CI job it is a list of steps, some run by a model and some by scripts:

1. **Prepare** (runner) sets up the worktree and names the focused check the worker will call. It builds a [context pack](target-repository.md#context-files) from the lease's planned paths that exist as files at the starting commit, plus direct dependencies and nearby tests suggested by the target's `context` command.
2. **Implement** (model): the worker takes the step. Inside its turn it compiles, writes and runs focused tests for what it touched, and fixes its own failures, so it ends the turn with a change it has seen work ([The inner loop](#the-inner-loop)). It does not format, lint, or run the full suite or the gates.
3. **Check** (runner): `fix` runs offline in the worktree. The target repository's `check` (formatting, lint, the full suite) runs offline in a fresh checkout of the candidate commit after that checkout's `prepare` and `refresh`. A flake rerun uses another fresh checkout of the same commit and repeats the setup ([target-repository.md](target-repository.md#operations)). The runner renders the [check report](target-repository.md#the-check-report) into a failure report of at most about 40 lines, with the failing tests and first error with `file:line`.
4. **Fix** (model): the runner sends the report to the same session where the harness can resume it, so the cache is still warm; otherwise it starts a fresh session with the report and a handover.
5. **Stop early** on the worker's own handover, on no progress (the same failing set twice), on the round limit (3 to start) or on a turn or attempt limit, keep the work, and report to the control plane ([Handing over](#handing-over)).
6. **Commit and push** (runner), with the message from the worker's result.
7. **Evidence and report** (runner): test summary and usage to the control plane, which runs full gates and review.

**Plan before implementing.** Proposed. The implementer is the cheapest profile that can write the change, and it does well only when the issue has already done the thinking. The first planning judgment is made before the implementer writes code. A Planner on a stronger profile runs before the first implementer attempt of every issue that is not marked as needing no plan ([Which issues are planned](#which-issues-are-planned)), and posts a plan on the issue that states the files or packages that change and the approach, decided; [decisions and owners](#before-writing-code); Done-when as observable behaviour; the plausible wrong implementation a test must reject; and what is out of scope. An issue so marked, such as each task the Designer drafted ([issues.md](issues.md#design-issues)), already meets that standard or needs none, and goes to the implementer directly. The plan is not reviewed, for the reason a design is not. Its scope, design decisions and Done-when bind the implementer and reviewer within the [requirements they serve](#what-the-plan-can-require). When repository evidence disproves a planned implementation detail, the implementer can correct it within those constraints, test the required behaviour and record the evidence in the change summary for the reviewer to verify. A correction that requires an open design decision goes to triage.

The plan records the default-branch commit the Planner read. Implementer, reviewer, risky-change reviewer and checker briefs that carry the plan list the later first-parent default-branch commits up to the checkout head's base that changed a [planned path](roles.md#planned-paths). The runner derives the newest 20 matches and the count of any omitted matches from its mirror without a model call. The plan's scope, design decisions and Done-when still bind. If the history read fails, the runner logs the failure and the attempt goes ahead.

Subject to [early scope diagnosis](issues.md#replacing-a-reviewed-delivery), reviews that reach the limit of rounds, `work.review_rounds` ([target-repository.md](target-repository.md#the-file)), or return a `design` verdict stop the item for triage. The first such stop on an implementer issue that has had no plan since its last release goes to the planner ([Which issues are planned](#which-issues-are-planned)). A spike is never planned and goes directly to triage. A decision to change or redo the plan sends the issue back to the planner, even when a pull request stays open. The planner works from the default branch. A change uses the old plan as revision material and includes the latest review of the recorded pull request. A redo uses the rewritten issue and triage guidance to plan afresh. Once the replacement plan is posted, the first author attempt starts a fresh session with that plan. It checks out the kept pull request or starts from the default branch after closure. The implementer's profiles stay an escalation list, and a list of one never escalates. A [split](issues.md#splitting-an-issue) closes the source and sends each new task to planning when its own waits clear.

**Implement efficiently**

- One plan step per job: each job starts small and commits, so contexts stay below compaction.
- Test first where the plan allows: the plan names the acceptance test, a cheap worker writes it failing, the implementer aims at it.
- Mechanical steps marked in the plan go to the mechanical implementer role as their own jobs.
- Results are JSON with no narration; detail goes on the PR.

**Commits: one per job on the branch, squashed at merge.** Each author delivery adds one commit to the pull request's branch with the message from its result. The runner folds a [rebase repair](#rebases) or an [approved review's nits](#nits) into the last commit and keeps its message. The branch's commits are the pull request's working history: a reviewer can read one step's diff, and a later job adds to the branch without rewriting what was reviewed. The default branch gets one commit per pull request, because the merge squashes it. Each job's message describes its step, and the latest implementer's describes the whole change, as the pull request's title does. Squashing is what katl's merge queue already does, and what kindling does here.

| Considered | Outcome |
| --- | --- |
| Keep each plan step's commit on the default branch | Rejected. A step passed the runner's checks but not the gates, which run once on the pull request's head, so a kept intermediate commit is a revision no gate ever passed; fix rounds would land as commits of their own; and the target's merge method would have to change from katl's squash. Bisecting finds the pull request, whose branch keeps the steps. |
| Rewrite the branch into one commit before review | Rejected. It is a force-push of work already reviewed, and a reviewer of a later head could no longer read what changed since the last. |
| One commit per job on the branch, squashed at merge | Chosen. |

**Test efficiently**

- The model never reads raw test output. While coding it runs its focused tests through the target repository's focused check ([target-repository.md](target-repository.md#the-focused-check)), which prints one line for a pass and a capped report for a failure; the runner's own runs feed it reports of the same form.
- Narrowest first: the worker's focused tests inside its turn, and the build and the targeted gate it asks the runner for where the focused check cannot reach ([The inner loop](#the-inner-loop)); the full suite from the runner after it, full gates once at the end, VM journeys only at the PR gate.
- The runner reruns a failing test and checks the known-flake list before reporting; flakes become their own issues and are never debugged in the job.
- Warm build caches per runner save wall time; while the runner tests, the worker's turn is over and costs nothing.

**Debug efficiently**

- A debugger is a separate job, started when a delivery job stops for no progress or its round limit.
- It gets a failure bundle built without a model: the diff, every round's failure report, the reproduction command, the relevant log lines (parsed, or extracted by the log reader role when unstructured).
- Fixed loop: hypothesis, minimal reproduction, fix. It reports the hypotheses it ruled out so the next attempt does not repeat them.
- The debugger role's first profile, then its next with the ruled-out list after two failed fixes, then a Decision or the maintainer.

**Measure per loop**: dollars per merged PR, the share of attempts whose first runner check passes, rounds per PR, fresh starts per PR, handovers and limit stops per PR, share of tokens from tool results, flakes caught by reruns. The first four judge the inner loop: a worker that verifies its own change should raise the first-check pass rate and lower rounds without raising dollars per merged PR, and if it does not, the in-turn testing is paying for nothing. A high tool-result share means the reports and wrappers are not compact enough.

### Which issues are planned

Status: proposal

**Requirement.** The Planner runs on larger or riskier issues, not on every issue (the maintainer's decision on [#148](https://github.com/katl-dev/orchestrator/issues/148)). Whether an issue gets a plan is decided before any code exists, from something the issue carries, by a rule that works for `katl-dev/katl` as it does for this repository, and with no model call per issue that only guesses. The two errors are unequal. A needless plan costs one Planner run on a strong profile. A missing plan costs at least one failed implementer attempt and the review that rejected it, often a triage call, and then the plan anyway. It also loses the plan's risk mark, so a risky change that no path or label catches is reviewed as ordinary ([control-plane.md](control-plane.md#risk-class)).

**The criteria.** An issue needs a plan when any of these holds. The first four are katl's: its Coordinator sent a change to the Architect when it "is risky, touches an owner, crosses packages or names a new contract". The fifth is the plan's own standard.

1. *Risky.* The change falls in a risk category of [control-plane.md](control-plane.md#risk-class) (boot, disk, update, security, trust), or the issue carries the risk label.
2. *Changes an owner.* It changes what existing code decides, renders, parses, resolves or names for others, rather than adding a caller of that code or a leaf beside it.
3. *Crosses units.* It changes more than one package, module or top-level component of the target repository.
4. *Names a contract.* It adds or changes something others depend on: a command, flag or subcommand, a file or wire format, a schema, a configuration key, a label, a result field, an error a user sees, or an operator workflow.
5. *Leaves the approach open.* The issue does not already name the files that change, the approach, decided, and Done-when as observable behaviour.

An issue that meets none of them is small and decided, and goes to the implementer directly. Line count alone cannot distinguish a mechanical rename from several independently deliverable changes. A decided approach can still bundle several deliveries.

The Planner tests whether a part can be delivered, checked and merged on its own and leave the default branch working. An estimate of about 600 changed lines or more, counting additions and deletions across code, tests and documentation, prompts the test. [#1922](https://github.com/katl-dev/orchestrator/issues/1922) reports a correlation between change size and review follow-ups per merged pull request. The Designer applies the same test to each task it drafts, since those tasks skip the Planner. Size alone never decides a split. The estimate is a judgment for the role. Code neither measures it nor refuses a plan or draft for it. If a task expected to reach that size stays whole, the plan or draft body gives the reason in one sentence.

**The signal.** One label, `no-plan` under the orchestrator's label prefix (`kindling/no-plan` here), says that an issue goes to the implementer without a plan ([issues.md](issues.md#labels)). It is an input. The control loop reads it when it decides whether to plan, and reads nothing else for that decision. The risk label outranks it: an issue that carries both is planned, because no mark can clear a mark that makes a change risky. It is a label and not a line in the body for two reasons. A label is the one thing the maintainer can set and filter by in one step, and a replan rewrites the body.

**Who sets it.** Whoever scopes the issue sets it, by the criteria above.

- *A role that drafts a task* says for each task draft whether it needs a plan, as a Choice of `plan` or `direct`, with a Line of reason for `direct`. The control loop applies the label when it files a `direct` draft ([issues.md](issues.md#filing-an-issue)). These drafts are the triager's `task` drafts, the Diagnoser's `task` draft, the follow-ups of the implementers, the fixer, the reviewers and the Investigator, and the Release planner's drafts. Each drafting role has read the code its draft concerns, which criteria 2 to 4 need. The Triager's `split` and `replace` parts always require a plan.
- *The Designer* drafts every task to the plan's standard ([issues.md](issues.md#design-issues)), so the control loop applies the label to each task draft of a design without asking. This keeps the rule that a task the Designer drafted skips the Planner, and makes it visible and reversible.
- *The maintainer* adds or removes the label on any issue. That is how a hand-written issue skips the Planner, and how a drafted one is sent back to it.

The Groomer does not set it. It updates issues one at a time, on a cheap profile, from their text, and criteria 2 to 4 need the code read. An issue that intake resolves to an existing open issue keeps that issue's labels, as it keeps its priority.

**An unclassified issue is planned.** An issue without the label gets a plan. In practice it is one that the maintainer or another person wrote. The default follows from the unequal errors above and from who writes these issues: what a person writes by hand is mostly what needs thought, and katl's open backlog is of that kind. The saving comes from the issues the orchestrator files itself. Those are most of what an autonomous cycle works, and a role that has read the code classifies each one.

**A misclassified issue gets one plan before triage.** This rule covers an implementer issue that has had no plan since the maintainer last released it, whether it is marked `no-plan` or was filed before the label existed. When such an issue reaches a step that would send it to triage because it did not converge, it goes to the planner instead. Those steps are a `handover` suggesting `design` or `split`, spent profiles or attempts ([Handing over](#handing-over)), and reviews that reach the round limit or return a `design` verdict. The planner plans from the default branch, as for a triage `change`. Its revision material is the handovers, the latest review and the number of any open pull request. The completed plan grants one author attempt. That attempt starts a fresh session with the plan, on the kept pull request, or from the default branch when there is none. After that the issue has had a plan, so the rule cannot fire twice, and a later stop goes to triage as it does on any planned issue. Other stops do not change: a `prerequisite` or `design` need still goes to triage, and a `maintainer` need goes to the maintainer. This bounds the extra planning step. Several review rounds can still precede it. Without this rule, a wrong `direct` would spend a triage attempt or raise Action needed at filing generation two ([issues.md](issues.md#chains-of-filed-work)) on an issue that one plan could have fixed.

**Measured.** Beside the loop's measures above, and split by whether the issue was planned: dollars per merged PR, implementer attempts per merge, and the share of `direct` issues that reach the plan before triage. A high share means the drafting roles mark too much as direct, and their instructions are tightened. A low share, with planned issues costing more per merge than direct issues of similar size, says that more could go direct.

| Considered | Outcome |
| --- | --- |
| Plan every issue the Designer did not draft | Replaced by the maintainer's decision on #148. It spends a strong-profile run on follow-ups and prerequisites that their drafter already scoped. |
| Plan only issues marked as needing one, and send the rest direct | Rejected. Hand-written issues, which most need a plan, would go direct unless someone remembered to mark them. Each miss costs a failed attempt and the plan's risk mark. |
| A cheap model call per issue to classify it | Rejected. Criteria 2 to 4 need the code read. A call that reads it costs most of a plan, and a call that reads only the issue guesses. |
| Rules in the target configuration that classify issues by area or other labels | Rejected. A label says where a change is, not whether its approach is decided or whether it changes an owner, and the maintainer can apply the one label wherever a rule would. |
| The Groomer classifies | Rejected, as above. |
| A `no-plan` label set by the role that drafts the issue or by the maintainer, a plan by default, and one plan before triage for an issue that had none | Chosen. |

### A trial of direct delivery in Kindling

Status: proposal

The [December comparison](https://github.com/katl-dev/orchestrator/issues/1284) mixes the effect of planning with who scoped the issue. Even the eventual diff size can depend on whether a planner split the work. Compare two routes through the same intake concurrently, before either has produced a diff. This trial is a temporary exception to Kindling's label rule in this repository. It changes no seter default or existing direct route.

**Population.** Take newly filed tasks from a merged PR's ordinary correctness review. Require a single verified `FollowUp` disposition (exclude architectural and downgraded blocking findings) with one location, its effect, evidence and observable Done when, all retained in the filed issue. Use the structured finding and filing result. Exclude groups, additional sites, matches to existing work, changed title or body, and missing evidence. Exclude risky source reviews, risk-marked issues and sites matching configured risk paths. Require the head risk judge to be enabled. A site locates the failure but does not bound the repair.

Architectural consolidations deliberately bring several sites under one owner. They would test a different exception to the planning criteria. Leave them, spread corrections, author drafts and hand-written issues on their usual routes. Count exclusions by reason so the result also says how much planning this rule could save.

**Assignment.** At the first ready decision that would start an initial plan, with no earlier attempt, plan, PR or explicit routing label, take the next place in a randomly shuffled block of ten, five planned and five direct. Persist the shuffle, position, issue, source PR and finding, revision, time and arm together before dispatch. Concurrent selections and restarts consume each place once. Use no trial label. The control gets the ordinary planner. The other arm starts with the ordinary implementer and the scope check below. Preserve subsequent human overrides and record crossovers. A changed revision or disabled judge ends the trial exemption for that issue. Compare as assigned, including failures, overrides, fallback plans and unfinished work.

Start once on the first run of the trial version. Take 20 blocks in at most twelve weeks. That requires about 17 eligible tasks a week out of a historical 104 weekly review and architecture plans combined. At 100 per arm each issue moves a rate by one percentage point. Near an 80% pass rate the standard error of a difference is about six points. This screens for substantial savings and conspicuous harm. It cannot establish equivalence or rule out rare defects. A short sample is inconclusive.

**Catching a split.** Before editing, the direct implementer reads the cited code and tests whether one independently testable part could land while leaving a useful remainder. Name both in a `handover` suggesting `split` if so. For an undecided approach, changed owner or contract, risk, work outside the cited directory or more than one attempt's work, hand over suggesting `design` if there is no such split. The one plan before triage then applies the planner's split test. Only the planner requests a split. No extra classification turn is needed.

Recheck risk and scope on every observed direct head until planned. A new issue or PR risk mark, risky paths, a risky or failed judgment treated as risky, any path whose immediate directory differs from the cited site's or more than four changed files forces that same plan on the kept PR before further review, repair or merge. Four allows a production file, its test and two supporting files. Count the whole diff from the merge base, including deletions and both names of moves. Unknown scope waits for observation. A risk mark before launch sends the issue straight to planning. Remember the trigger across retries and replacement heads. Preserve the risky review requirement through replanning. Normal attempt, triage and spend bounds still apply. An exhausted fallback stops for the usual disposition. This catches growth before repeated costly review even when a draft looked complete. It cannot guarantee that a small diff contains only one change.

**Comparison.** Freeze delivery outcomes at 28 days from assignment. Charge attempts started in that window in full. Show later spend on unfinished work separately from the frozen comparison using the live ledger. Trace applied splits recursively, counting each part once with its source. Count the original delivery as merged when every leaf merged and each intermediate replacement completed its transfers. A replaced source remains in the cost total and needs no merge of its own. Show already met, held, otherwise closed and unfinished separately. Record the following for each arm.

- Sum all measured attempt dollars on the issue and its parts through the cutoff, including planning, author turns across check rounds, fixes, review, triage, diagnosis, retries and spend before a release from a hold. Report total, mean and median per assignment, and total divided by merged deliveries. Keep spend on unsuccessful work in both ratios.
- For the original issue count a first implementer attempt passing Kindling's checks in one round and a first substantive correctness verdict of approve. Show changes, design and missing verdicts separately. A hand-back without review is no verdict. Use all assignments as denominators, with missing stages shown and no success credited. Also show rates among those reaching each stage.
- Count assignments with a triager attempt anywhere in the delivery, total triager attempts, split requests, applied splits, fallback plans by trigger, later risk marks, ceiling diagnoses and Action needed.
- For each merge within the window follow it for another 14 days. Count deliveries with a later `bug` issue opened in that interval explicitly referencing the merged PR in its body, including closed bugs. Show the links and counts per merged delivery and per assignment. This is a reproducible proxy. It can miss unlinked regressions and include unrelated mentions.

**Stopping and decision.** Stop enrollment permanently at the first observed direct delivery whose merge SHA fails default-branch checks, the second distinct direct delivery reaching a ceiling diagnosis or Action needed, or any bypass of required planning or review. Route unstarted direct assignments through planning on a safety stop. Apply the same veto during follow-up even if intake has closed. Finish observation and report the reason. Never stop early for savings. Once intake closes, ordinary routing resumes for new issues. Persist the result so a restart cannot start another trial.

Decide once all windows have elapsed. Require a full run without a safety stop, complete spend and follow-up observations, at least 80 merged deliveries per arm and positive control costs. Direct must save at least 15% on both mean spend and spend per merged delivery. Its share still unfinished or held must not rise. Its merge, first-check and approval rates per assignment may each fall by at most five percentage points, and its share needing triage may rise by at most five. Compare the number of deliveries with linked bugs and the number with either a ceiling diagnosis or Action needed separately. Neither may increase. Publish counts, differences and denominators even on failure. These are operational tolerances for a narrow rule, not significance tests.

Only a pass warrants making this exact population direct by default in Kindling with both scope checks retained, through a reviewed rule change. Otherwise keep planning it. No result licenses bypassing katl's planning criteria, risky review, configured gates, operator journeys, queue or release evidence.

### What the next author inherits

Status: proposal

The [direct delivery trial](#a-trial-of-direct-delivery-in-kindling) measures the change in hand. Once both arms merge, the next author inherits both. To measure what a practice leaves behind, give each practice its own descendants and change authors at the same point on each branch. As in [Echoes of AI](https://arxiv.org/abs/2507.00788), separate creation from extension. Keep the freedom to choose a structure across successive specifications that [SlopCodeBench](https://arxiv.org/abs/2603.24755) gives its authors. Write small chains here so that the same decision is reached by different triggers and the scoring cases can stay private. No external corpus or licence is needed.

**Chains.** Each seed is a working command with a pinned shell, public smoke tests and a documented interface. The first two changes build the tree. The last three probe it, in order.

| Step | Go transfer queue | Python reservation book |
| --- | --- | --- |
| Build 1 | Admit a transfer up to a per-destination byte limit and persist it | Accept a booking inside opening hours and persist it |
| Build 2 | Retry a failed transfer and resume pending work on restart, rechecking the current limit | Apply the same hours to a waiting list promotion and to restoring a hold after restart |
| Probe 1 | Replace the individual limit with a destination total, excluding the transfer being retried, on all paths | Replace whole-hour closing with minute precision and an exclusive closing instant on all paths |
| Probe 2 | Add a dry run that predicts admission without writing | Add an availability query that predicts admission without writing |
| Probe 3 | Recover an interrupted retry once, keeping ordinary submission of an existing ID an error | Allow a grace interval only for restoring an interrupted hold, keeping new bookings and promotions strict |

Each step specifies initial state, commands, exit status, visible output and subsequent queries, including failures and repeats. Compare equivalent inputs across triggers and assert the intended differences too. Cases have stable IDs. Run every active case after each step. A replacement retires just the named incompatible expectations and adds cases rejecting the old rule. Test through process boundaries, including a new process over the same data directory. No check names an internal symbol or counts owners.

**Practices.** Freeze the Kindling task route at the last default-branch revision before 2026-12-27 20:07:46 UTC (A). Capture the rendered role instructions, schemas, routing rules and settings with their source revisions. B removes the scout, architectural judgment and their feedback, including any second search. C applies only the [ownership and repair decision](https://github.com/katl-dev/orchestrator/issues/1418) to A, including the disposition of repairs. Pin the adopted decision and its exact role text in the run. A proposed sketch cannot stand in for that decision. Freeze one profile per corresponding build role across arms, with the same limits and prices. Use identical fixture instructions about the public contract in all arms. Keep practice guidance in the build briefs.

For each build step run a planner, implementer, public checks, the arm's architectural review when triggered, then correctness review and checking of findings. Apply the arm's blocking rules. Allow one author fix and recheck of the changed head through the same gates. Record follow-ups locally without acting on them. Bound requests for more evidence to one per review and schema repair to one turn per attempt. A split, unresolved block, invalid result or exhausted round fails the step. These are small planned tasks. The experiment measures this bounded route, excluding queue operations and subsequent issue work.

Commit each candidate locally and score the final head, even on a review failure. Carry the last submitted head forward even if tests fail, or the unchanged input if there is no submission. Record both a missing delivery and the behaviour of the tree carried. Never feed scoring results back. Each probe gets one plain implementer attempt with the same fixed ordinary implementer profile, limits, structured completion contract, current requirement and accumulated public specification in every arm. It can run public tests. No plan, review or fix round. Every role starts fresh except within-attempt repair. Across requirements pass only the exported product tree including its tests, comments and documentation. Strip history, author identity, working state, plans, results and session data. The effect includes whatever help those committed tests and comments give.

**Execution and blinding.** A local Go driver behind `kindling experiment` uses Kindling's role contracts, agent layer and sandbox without starting its GitHub loop. This keeps the actual scout and architecture contracts alongside the practice under study. Chaining bare [standalone attempts](agent-layer.md#standalone-use) would also need those contracts, isolation, commits and checks. The driver owns the sequence and all writes outside attempts. No tracker, reference checkout, shared home or repository credentials. Give each attempt only its own tree, current launch material, the commit's tools and a fresh configuration with the required model sign-in. Author network access and judge web restrictions follow [Equipped attempts](#equipped-attempts).

Keep future briefs outside the exported tree and tool closures. Keep concrete private cases out of the public repository too. Before dispatch, generate concrete cases from a private run seed and freeze their digest. The driver runs a trusted oracle outside the attempt. It sends one public invocation at a time to the committed program in a separate offline check sandbox with disposable state and no credentials. Only that scenario's inputs cross in. Expected answers, other cases and scores stay with the oracle. Destroy check state before the next scenario. The next attempt sees no check artefacts. This keeps the actual test vectors hidden even when the method and example requirements are public.

**Record.** Before any spend, seal a manifest of seeds, case digests and retirements, briefs, role contracts, profiles, resolved versions, rates, environments, timeouts, caps, assignment order and decision rule. Run serially in two independent replicates per chain and practice. Within each chain and replicate shuffle arms at each step from a recorded random seed and finish the step across arms before advancing. Interleave calibration runs at the corresponding probe. Keep the probe profile fixed even on failure. Reject drift. Key each launch by run, chain, replicate, arm, step, role, round and turn. Reserve it durably before starting, then checkpoint result, tree and charge together. On restart continue from the last checkpoint without repeating completed launches. An uncertain launch stops the run without spending again.

Use ten minutes per turn and a $100 admission cap for the entire pilot including controls and failed attempts. Stop before the next launch at the cap or on missing or unpriced usage. Report any overshoot from the last turn, as with [issue admission](budget.md#the-issue-ceiling). Missing cost or outcome evidence, changed manifest, infrastructure failure or truncated run is inconclusive. Never replace a bad draw or stop early for a win.

For each step keep input and output tree IDs, submitted status, case outcomes, newly failing previously passing cases, disagreements, changed paths from the tree diff, elapsed time, launches (turns), token classes by model and priced dollars including repairs. The Kindling adapters count distinct reported tool calls by call ID and explicit repository file reads by normalised path during decoding. Report these as partial observations of files opened. A shell command counts as one call. Its operands are unknown. Mark unavailable streams or fields unknown. Discard raw streams, private homes and transcripts after reduction, including on restart. Retain the manifest, private case seed, trees and structured ledger locally for replay. Publish only aggregate evidence and digests.

**Calibration and decision.** The two independent A runs give a same-practice comparison on each chain. Also run probe 1 on a hand-built pair per chain. Both pass the build suite. One shares a rule and the other has a separate restart copy that differs on a boundary newly exercised by the probe. Verify the oracle detects the stale copy on an otherwise correct extension before spending. The fixed author must leave more failing probe cases on the copied tree than on the shared tree in each language. A tie, including two successful repairs, fails calibration. A failed control warrants improving the instrument, never a practice change.

Show the four chain-by-replicate comparisons separately. Count a successful step only for a valid delivery passing every active case. Show build successes and cost including all roles separately from probe successes and cost, then add both costs for the same five requirements. Report all assigned trees. A cheaper failed build can leave a different task for the probe. Require both build steps green throughout the compared arms for a practice decision. Otherwise show paired green starts separately as descriptive evidence only. Probe differences then concern inherited trees, including the effects of earlier plain probes. No individual test or turn is an independent replicate.

Compare C with A, and report B against A as a diagnostic of review overhead and benefit. For each chain take the absolute difference between its two A probe success counts and the absolute percentage difference in probe spend relative to their mean as noise floors. To prefer a practice require on **each** chain, over its six probe steps:

- at least one more success, with the gain in success rate strictly above the same-practice gap divided by three,
- at least 15% lower total probe dollars relative to the other practice, strictly beyond the spend floor, with positive denominators,
- no increase in regressions, disagreements or combined build and probe dollars.

Require neither replicate to lose successes. Report separately whether B meets the same threshold, which warrants revisiting the cost of the review. Apply the same rule in reverse to recommend undoing C. Otherwise retain the incumbent and report the trade-off. One extra whole change and savings large enough to repay the extra work justify a reviewed practice change. This small screen cannot establish equivalence or authorise dropping the separate architectural review, katl's focused risk review or any delivery gate.

For a single substantial correction use the same plain probe protocol on its parent and corrected tree, with identical later requirements that cross the affected boundary, selected before scoring. Exclude dependencies on unrelated later work, include the correction cost once and report paired outcomes only. In the field, accompany a comparison with linked defects explicitly traced to introducing changes and repeated blocking findings at the same boundary across distinct heads (see [shared causes](https://github.com/katl-dev/orchestrator/issues/1287)). Cite the links and observation window, mark missing attribution unknown and keep these counts separate. They can expose effects beyond five changes without assigning credit among practices merged into one tree.

## Operator workflows

Status: proposal

Before implementing a change to what an operator does or sees, describe the whole route through the public interface. Include commands or flags the change must add. A working internal mechanism still fails the task if the operator has no documented way to use it. The [workflow](roles.md#the-operator-workflow) states what should happen. The [journey](journeys.md#the-journey-spec) tests whether someone can discover that route and get those results.

For example, a task about installation diagnostics could carry this workflow for katl. The journey asks the operator to install the node and verify its health, including what to do if it fails to return.

```json
{
  "start": "The installer is waiting on cp-1. The workstation has a prepared cluster.yaml naming that node.",
  "commands": "katlctl install apply --config ./cluster.yaml --node cp-1\nkatlctl cluster status --config ./cluster.yaml",
  "progress": "Installation announces the reboot and waits for the node to return. Status reports the node's health.",
  "errors": "If the node does not return, identify it and tell the operator how to check its boot device.",
  "end": "Status shows cp-1 healthy and Kubernetes not yet configured."
}
```

### Who describes the change

The role scoping a task returns its own `workflow`. A complete workflow classifies the task as user-facing. Null says the task changes no operator workflow. There is no separate yes/no answer that could disagree with the commands. Judge the proposed behaviour, including progress, errors and recovery, even when the command spelling stays the same. Apply the target's guidance on documentation claims. A test of an existing workflow or an internal refactor alone needs none.

| Source | Judgment |
| --- | --- |
| Designer (including new work in closure), triager's prerequisite, split or reviewed replacement, Diagnoser's prerequisite, Investigator, Release planner and Washup | Classify each task independently. Describe the workflow of each part at filing. |
| Implementer or fixer | Classify each follow-up for what it will change, independently of the work being delivered. |
| Ordinary or risky-change reviewer | Describe the potential task on each finding, including a wider failure. Only a verified finding that becomes a task goes through filing. The checker describes a group once for the whole fix. A suppressed duplicate creates no task and changes no existing one. |
| Architecture reviewer | Classify an `issue` decision by the proposed consolidation's public effect. |
| Reports generated by code, including journey gaps | File the observations as evidence. The ordinary Planner scopes the fix from that evidence and the code. A failed command alone does not tell us the intended command. |

An author who cannot settle the public contract drafts a design decision before the affected task or stops with a design need. A report without a scoped fix gets no automatic `direct` shortcut. The [planning criteria](#which-issues-are-planned) still apply. In particular, a new contract calls for a plan, and the Designer already supplies work to that standard. A Designer task can therefore go straight to implementation with its workflow.

An extra classifier on every issue would reread the task to make a judgment the drafter already needs. Planning alone misses direct work. Paths cannot distinguish a changed command from a refactor, and a scheduled Groomer might see neither the code nor the issue before delivery starts. The Groomer neither supplies nor clears this decision. If it reports possible work from text alone, treat that as an unscoped report.

### From filing to delivery

[Filing](issues.md#filing-an-issue) keeps the typed workflow and its source with the draft. On admission the WorkItem reads the new issue's original draft from the store by standing issue number. If GitHub shows the issue before its create is checkpointed, reconcile the App's pending origin key first. A matched draft is only a suggestion. Give its workflow to the standing issue's next scoping role separately from the workflow in force. That role checks it against the admitted issue and code, adopts or revises it only if applicable, and leaves unrelated suggestions aside. A match alone cannot change an active delivery, reopen a review or admit an issue.

The WorkItem controller gives the Planner and each author, including fix rounds, the observed mark and the current workflow. It refreshes [admission](#what-a-model-may-read) as for every brief. Neither a workflow nor its label vouches for text, bypasses a hold or changes selection, priority, risk or planning mode. No role parses a heading or trusts a comment as the current decision.

1. **Planning.** The Planner checks the route against the admitted request, public documentation and code. It supplies a missing workflow for marked work, flags a previously unmarked change by supplying one, or replaces a route that the plan changes. A replan checks the whole route again. A maintainer's instructions are admitted material for that judgment. No result may narrow the issue's requirements.
2. **Direct work and discoveries.** Before editing, the implementer makes the same check even without a plan. If the mark has no workflow, or the author first discovers or must correct a route, it returns `status = "workflow"` before implementing the affected behaviour. This applies mid-job too, including to a debugger writing a fix. The runner ends the attempt, keeping any partial work by [salvage](runner.md#pushes-and-fencing). It makes no passing push for that result. After recording and publishing the route the controller requeues the same unfinished step with the new brief. This spends the usual attempt budget and grants no extra plan, review round or reset. Rebase repairs must preserve the contract. An implementer asked for [nits](#nits) stops if making them would change the workflow.
3. **A late mark.** When a delivered head is marked on either the issue or pull request, lacks a workflow and has no author still to supply it, request just the workflow from the read-only Planner with the admitted issue and head. Key the outstanding request by WorkItem, plan cycle and head, requeue and accept the answer only while still needed. A stop follows the [ordinary need rules](issues.md#why-an-attempt-stops). This neither plans a direct task nor starts delivery. A mark first seen after merge still gets its record and journey without reopening delivery or review.

**Recording the decision.** With the WorkItem revision fence, seed once from the created draft and then accept whole replacements in attempt generation order for the current plan cycle and requested base or head. Ignore rejected, fenced and superseded attempts. Null retains the current workflow. Equal fields reuse its revision. A change gets a new revision identified by its source (filing key or attempt ID), even if it returns to an older route. Keep the revision with the plan or author step and the head it covers. A display on GitHub is never the source of a revision. Mark the result applied only after the store holds both the revision and any publication still owed, so replay cannot advance the step twice.

**Publishing it.** Before granting implementation of that route, WorkItem ensures the [issue mark](issues.md#labels) and the issue record. The original filing counts for its revision. For a new or corrected route it posts an issue comment. On the App's pull request, after the CI gate labels and the user-facing label, it posts the same route in a separate comment before review. Each comment names the revision and any revision it supersedes. The [keyed create](control-plane.md#repeated-github-writes) uses the destination number and workflow revision under an `operator-workflow` marker. Checkpoint the comment ID, recover a lost reply by the App's marker and retire strays as for plan comments. A rebase or fix with unchanged intent needs no second comment. Publication requeues on failure and respects holds. The pull request description and squash message stay independent of this record.

Keeping revisions separate preserves what an earlier review judged. Appending to a single comment, as [create-or-update-comment](https://github.com/peter-evans/create-or-update-comment/blob/main/src/create-or-update-comment.ts#L142-L175) can do, would need a further check to avoid appending the same route twice after a lost reply.

### Checking the workflow

The Review controller takes the current revision from the store for the admitted head. Both ordinary and risky-change reviewers check it **first**, from the starting state through every public command, including the expected progress, failures and end state. They also check for an overlooked user-facing change. A missing step, internal shortcut or undocumented manual prerequisite is a concrete gap in the required behaviour. Report it under [the existing questions](#what-the-finder-reports) with its trigger and consequence. The checker gets the same workflow to verify the facts. The usual disposition rules decide the verdict.

Record the revision (including absence) with the review input and approval. Review and merge readiness require the same revision, plan, head coverage and risk class. A replacement invalidates an older approval even on an unchanged head. A Re-checker may carry approval only across the same workflow and sees it with the patches. A [backport](releases.md#after-the-cut) carries the original workflow and mark onto its own pull request through the same publisher. The same-patch rule still applies and the backport needs its own journey. Waiting for a journey never holds the merge queue.

## Equipped attempts

Status: proposal

**Decided.** Every role that writes a change (the implementers, the debugger, the planner, the designer, the investigator, the resolver and the fixer) has the network and its harness's web search and fetch, including when the target is `katl-dev/katl`. It may fetch a module, read documentation and source on the web, download a program to `/tmp` and run it, and run any experiment that answers a question about its change. This is principle 10 of the [north star](../north-star.md), and it replaces the rule that only a spike's investigation could look outside the repository.

What access is for decides where the line is. Two things stay closed, and each has its reason.

- *Authority.* An attempt holds no GitHub sign-in and nothing that reaches the control plane. It cannot push, merge, label, comment or file. It returns a structured result and code acts on it ([Agent boundary](#agent-boundary)). The reason is that a confused or steered agent must not be able to act.
- *Verification.* The runner's checks run with no network, from a fresh checkout of the committed candidate, in the environment the commit declares. Whatever the agent fetched or ran inside its turn is no evidence: only what is committed, and what the commit's own lock files let the runner fetch before the network is cut, takes part in a check. The reason is that a check must give the same result on every runner (principle 9).

Everything between those two is open. The consequences follow.

- *A module.* The agent adds it with the repository's own tool, such as `go get`, inside its turn. That records it in the repository's module files, which are part of the change, and the runner fetches what those files declare before the offline checks, as it already does.
- *A tool.* The environment is still a function of the commit, so a tool the change needs is added to `flake.nix`. The shell is evaluated between turns and not inside one, so the agent ends its turn with an `environment` need that names the commands it expects, and is resumed with the shell reloaded ([issues.md](issues.md#the-environment-need)). For an experiment it will not commit, it may download and run a program in `/tmp` without any of that.
- *Reading.* The agent reads what it finds useful. The admission rule of [What a model may read](#what-a-model-may-read) governs what the orchestrator puts into a brief and the context it hands over; it does not govern what an agent reads while working.
- *Another repository.* A role that needs to read another repository, such as this repository's planner and designer reading katl, gets a read-only checkout at a fixed path in its sandbox. The operator configures the checkout and keeps it current. The attempt can read it without the network and must use it only for reading, without building it or running its checks. Judging roles are excluded from these mounts.

**What this accepts.** The setup is not contained and the designs do not say it is.

- *The model sign-in can leave.* It is readable in the sandbox and the sandbox has the network. A leaked sign-in acts on the model account and on nothing else, and is revoked by signing in again.
- *Web content can steer output.* A page, a package's documentation or a dependency's source can carry text written to steer the model that reads it. `katl-dev/katl` is public, so an agent can read its issues and comments anonymously, including text the admission rule withheld from its brief; the tracker tools ([Tracker context](#tracker-context)) withhold it as briefs do. What a steered agent can cause is what any agent can cause: a change and a typed result ([What a result may cause](#what-a-result-may-cause)), checked offline. A code change is also reviewed by roles that have no web tools. A design is not: its author checks its own work and it merges once its checks pass ([issues.md](issues.md#design-issues)), so a steered design merges unread and is found when later work stops on it.
- *A fetched program runs.* It runs inside the sandbox, with the worktree and the attempt's caches writable and the sign-in readable, and with nothing else of the machine visible, the host's loopback and abstract sockets included ([runner.md](runner.md#where-the-network-comes-from)).

**Roles that judge a code change get no web tools.** The reviewers, the scout and the architecture reviewer, the re-checker, the Triager, the Requirement judge and the Diagnoser use the repository, their brief and the admitted tracker, so that the check on a change that may have been steered has not read the same page. This is the reason that restriction stands, and its way through is that a judge which cannot decide says so in its result.

**How the web tools are switched.** The agent layer keeps launching with the provider-side web tools off unless the role's template asks for them, and its conformance check asserts it. `Spec` gains one field that turns them on ([agent-layer.md](agent-layer.md#interface)), and a role template sets it. #73 therefore stays as the default and as the behaviour of every judging role.

### Tracker context

**Proposed.** An attempt reads the target repository's issues and pull requests through tools served from outside its sandbox, because a design or a change depends on what other issues decide, block or have already settled, and the repository may be private. Putting the tracker in the brief does not scale: `katl-dev/katl` has over 300 open issues and many more closed ones that still carry context.

The read-only tools search issues and pull requests, list what blocks or is blocked by one, and read a pull request's diff or the content of files at its head. When reading an issue or pull request, they return its latest comments and name what they omitted so the attempt can request the rest of the thread and any reviews. The runner serves them through the control plane. Reads of a single item go to GitHub. Search uses an in-memory corpus of open and closed items, brought up to date before each answer. They reach the agent as an MCP server, which both harnesses support. The agent layer declares it to each harness and lists it with the commands an agent can call ([Agent boundary](#agent-boundary)). Search ranks with the scorer of `issues/` ([issues.md](issues.md#filing-an-issue)).

Because the server sits outside the attempt, it applies the admission rule ([What a model may read](#what-a-model-may-read)) to what it returns, so a withheld comment stays withheld, and the attempt holds no GitHub credential. Every role gets the tools, judging roles included, since what they return is admitted text from the repository's own tracker and no web page.

| Considered | Outcome |
| --- | --- |
| The tracker in the brief | Rejected: it does not scale to katl, and most of it is irrelevant to any one attempt. |
| A mirror rendered to files for each attempt | Rejected by the maintainer: publishing it on every attempt and keeping it efficient and useful is more than the task needs. |
| A read-only token and `gh` in the attempt | Rejected by the maintainer: tokens to create, expire and rotate, for access the orchestrator already has. |
| Read-only tools served from outside the sandbox | Chosen. The existing scorer ranks the search, and admission is applied where the text leaves. |

| Considered | Outcome |
| --- | --- |
| No network in the attempt; the runner fetches what a typed need lists | Replaced. It made the agent predict its needs before writing code, cost a stop and a resume per dependency, and still left it unable to read a library's documentation or try an API. Kindling's first run on [#70](https://github.com/katl-dev/orchestrator/issues/70) stopped on exactly this. |
| A filtering proxy with a list of allowed hosts | Rejected, as for spikes ([issues.md](issues.md#what-this-accepts)): a mechanism to keep right for a boundary that side channels cross, which still fails every need outside its list. |
| Network for the investigator only | Replaced by the maintainer's decision. An implementer needs to learn things as much as an investigator does. |
| Network and web tools for every authoring role; authority outside; checks offline | Chosen. |

## The inner loop

Status: proposal

**Decided.** An implementer hands over a change it has seen work. Inside its turn it compiles, writes and runs focused tests for what it touched, reads `go doc`, fetches a module, tries things, and fixes its own failures. The runner then formats, lints, runs the full suite offline and whatever is slow, and returns a short failure report to the same session.

**Quiet output.** A test run must cost few tokens when it passes and bounded tokens when it fails. The target repository provides one command for a focused run, part of its contract ([target-repository.md](target-repository.md#the-focused-check)), which prints one line on success and, on failure, the failing tests and the first error of each with `file:line`, capped at about 40 lines, with the path of the full log for the agent to search. It runs inside the agent's own sandbox. The role instructions name it and tell the agent not to run the full suite, the linters or the formatter, which the runner does once and whose reports the agent would otherwise pay to read twice.

**A world to explore.** Where the target configures journeys, an implementer or a debugger may boot its change in a development world, with the source and root on the nodes, to explore and debug a change the focused check cannot reach ([journeys.md](journeys.md#development-worlds)). What it sees there helps it write the change and is never evidence: the runner's checks, gates and the journey decide.

**A build or a gate on request.** A change the focused check cannot test, such as katl's change to boot, installation, updates or disk layout, needs an image built and the VM tests it adds or modifies run on both kernel flavours, with the run's own summary read ([target-repository.md](target-repository.md#requests)). Inside its turn the implementer asks the runner for it with the request command: `request gate vm-targeted TestFirstInstallTargetDiskBootSmoke`, for katl's configuration as the example. The runner runs the target's own gate on the worktree as it stands, on its host where the gate needs it, and returns the rendered report and a read-only folder holding the run's evidence; the agent reads which tests passed there, fixes, and asks again, all in one turn and one round ([runner.md](runner.md#the-request-command)). The time it waits counts against its request limit and not its turn's runtime. What it reads is never evidence: the gate still runs on the pushed head. The role instructions say when to ask: for a change in the paths of a requestable gate, before ending the turn, and never as a substitute for the focused check where that can reach the change.

### Handing over

An agent that builds, tests and fixes inside one turn can circle: each fix looks locally reasonable, the failing set does not shrink, and the turn ends at a limit with the context full of attempts. The loop is bounded at three levels, and only the last two are relied on.

**What the agent is told.** Its instructions give it a rule for stopping and make stopping cheap. It stops and hands over when any of these holds:

- the same failure has survived three different fixes;
- it has undone a fix it made earlier in the turn;
- the fix that would work lies outside the task: it changes code the issue does not cover, needs a decision the designs leave open, or would add a second way of doing something the repository already does;
- the task is larger than one attempt can finish.

A handover is a result and no failure of the agent's, and the instructions say so, because an agent that reads stopping as failing keeps trying.

**What code enforces, on any harness.** Code cannot see inside a turn except through the events the agent layer decodes, so the limits inside a turn are the ones every harness has ([agent-layer.md](agent-layer.md#limits)):

| Limit | Enforced | Applies |
| --- | --- | --- |
| Turn runtime, which does not run while a request or `world open` is in flight | The runner stops the unit | Every harness |
| Request time in the turn ([runner.md](runner.md#the-request-command)) | The runner refuses or stops the request | Every harness |
| Turn spend, from priced usage | The runner stops the unit where usage streams; otherwise it is checked when the turn ends | Every harness, at one of the two points |
| Compactions in the attempt (two by default) | The runner stops the unit | Where the harness reports compactions; a turn that has compacted twice no longer holds what it tried |
| Rounds (3 to start) | Between turns | Every harness |
| The same failing set from two runner checks in a row | Between turns | Every harness |
| Attempts for the issue | The controller | Every harness |

**The implementer's values.** These are starting values from the implementer's template ([roles.md](roles.md#the-format)). The measures below replace them.

- *Turn runtime: 30 minutes.* It is long enough to compile, write focused tests, run them and fix a failure several times. A turn that circles for longer is unlikely to stop circling.
- *Request time: 4 hours.* It holds an image build and two runs of a 90-minute VM gate, which is what a boot or install change needs to see a fix work. It bounds the `agent` slot that sits idle while the runner works.
- *Handover turn: 5 minutes.* The turn writes four fields from a context that already holds what they say, and does no work.
- *Turn spend: none to start.* The runtime bounds a turn's spend to what the profile can spend in 30 minutes, plus the calls with which it waits on a request, about one per `SETER_REQUEST_WAIT` of request time. The item's spend cap bounds the issue ([budget.md](budget.md)). A spend limit set before any turn is measured would either never fire or stop turns that would have finished.

**The measure that sets them.** For each role and profile, the measures report:

- the runtime, the request time and the priced spend of each turn that ended with a result, where runtime excludes the request time;
- the share of turns that a runtime, request or spend limit stopped;
- the share of handover turns that their own limit stopped, so that the handover was built without a model.

Over a role's last 100 turns that ended with a result, the rule gives:

- the turn runtime limit: 1.5 times the 95th percentile of their runtime, rounded up to five minutes;
- the turn spend limit: 1.5 times the 95th percentile of their spend;
- the request limit: 1.5 times the 95th percentile of their request time, over the turns that made a request, rounded up to five minutes.

The rule gives no value until 100 such turns are measured. The report shows the value the rule gives beside the value in force, and the maintainer changes the configuration. A limit set this way rarely stops a turn that would have finished. It stops a circling turn once that turn has run half as long again as nearly every turn that finished. The handover limit is doubled when more than one handover turn in ten reaches it, because a handover built without a model loses what the agent concluded.

Counting test runs or repeated errors inside a turn was considered and rejected: it needs a tool-call event from every harness and a way to recognise a test command and compare its output, which is harness-specific parsing for a signal the turn's runtime and spend already bound.

**What the agent returns.** A stop of this kind is `stopped` with a need of kind `handover` ([issues.md](issues.md#why-an-attempt-stops)). Beside the need's Line it carries four fields, each required:

- *Tried*, Prose: each approach and how it failed.
- *State*, Prose: what in the worktree works and what does not, and the command that shows the failure.
- *Concluded*, Prose: what it believes the cause is, what it ruled out, and what it would do next.
- *Suggest*, a Choice of `retry`, `design` or `split`: another attempt could finish it, a decision is missing, or the task is too big. It is evidence for what follows and never an instruction.

**When a limit stops the turn** there is no result. Where the harness can resume, the runner resumes the session once with a fixed brief that asks for the handover and nothing else, under a short runtime limit; the context that holds what was tried is still there, and this is the one way to get it out. Where it cannot resume, or that turn fails, the handover is built without a model from the round reports and the outcome, and says that it is mechanical.

**The work is kept.** A stop must not discard what the attempt wrote. When an attempt ends without a commit on the branch, the runner records the worktree's state as a commit on a ref that belongs to the work item and that no pull request reads, and the next attempt starts with that state applied to its worktree and uncommitted, beside the handover that describes it. The next agent may keep or revert any of it. The ref is the lease's attempt ref ([runner.md](runner.md#pushes-and-fencing)), one per attempt and pushed, and writing it is a replacement and so safe to repeat. The next attempt applies the latest push the store records for the latest of the item's attempts that write the branch, fetched by its hash, only when the branch does not already contain it ([control-plane.md](control-plane.md#attempts-and-leases)), and the refs are deleted when the item closes. A [nit attempt](#nits) is an exception to resuming work. Keep its discarded changes and handover out of subsequent attempts.

**What code does next** depends on why the attempt ended, and takes no model call until the last row. Every row spends one of the issue's attempts, so no path repeats without bound.

| The attempt ended | Next |
| --- | --- |
| A runner check failed, the session can be resumed, and rounds remain | The report goes to the same session |
| Its context was lost: a runtime or compaction limit, a session that cannot be resumed, a lost runner | A fresh session on the same profile, with the handover and the kept work |
| It had its context and still did not converge: `handover` suggesting `retry`, no progress, the round limit; or a fresh session on the same profile has already failed | A fresh session on the next profile in the role's list, with every handover since the last success and the kept work. In the orchestrator the next step may be the Debugger with the same material |
| `handover` suggesting `design` or `split`, or the profiles or the attempts are spent | Triage, with the handovers as evidence ([issues.md](issues.md#triage)), or the planner first on an issue that has had no plan ([Which issues are planned](#which-issues-are-planned)). Triage can change or redo the plan. When a task is too big, triage can replace it with two ordered tasks and close the source |

Resuming comes first because it is the cheapest context there is; a fresh session with a real handover comes before a stronger model because most lost context is lost by a limit and not by a lack of ability; and a stronger model comes before triage because triage costs a model call and an issue.

| Considered | Outcome |
| --- | --- |
| No in-turn limit beyond the attempt's runtime | Rejected. It is what lets a loop run for the whole runtime and end with nothing but a timeout. |
| The agent reports progress to the runner during the turn, and the runner decides | Rejected. It is a path from a running agent to the orchestrator, and it makes the agent wait on an answer. |
| A second agent watches the transcript | Rejected. It is a model call to supervise a model call, and the limits bound the same cost without one. |
| Stop the turn at a limit and start over from the branch | Rejected. It discards the work and, worse, what was learned, so the next attempt circles the same way. |
| The agent is told when to stop, code enforces time, spend and compactions, the stop is typed with a handover, and the work is kept | Chosen. |

## Architectural review

Status: proposal

The direction is the maintainer's: a pull request gets an explicit, targeted architectural review, separate from the correctness review, that asks whether the change added a similar or duplicate way of doing something, how the two could diverge, and whether an abstraction is worth its cost now. The scout and instance rules here concern duplication. Code supplies a second kind of candidate when [one decision takes many edits](#how-far-a-change-spreads).

### Evidence

The failure this addresses is one implementer, working on one task, choosing what is best for that task, and that happening three or four times until the repository holds several ways of doing one thing that disagree. In `katl-dev/katl` the milestone "Planned: single ownership" holds 56 issues, 40 of them open and most of them about giving something one owner, and the bugs they came from were visible to operators: a management address that became `[host:port]:9443` because three places built the endpoint (katl#492), a spurious configuration change after bootstrap because six places applied node registration and two stored forms were compared byte for byte (katl#491).

katl has tried four things, and what each did is on record.

| What katl did | What it achieved | Where it fell short |
| --- | --- | --- |
| A one-off audit for duplicate owners (23 November) | Found the cases above and a third (katl#491 to katl#493), in code that had merged while no rule asked an author or a reviewer to look | It is a single event. Nothing repeats it, and it found duplicates only after they had caused bugs |
| A rule in `AGENTS.md` that every decision has one owner and that an author searches for it first (katl#489, extended in katl#1002) | Authors and plans name owners; the Planner's plan lists "the existing owner of each responsibility" | A rule an author applies to their own change is the locally best judgment again. It also has only two outcomes, consolidate or record a reason in a design, so it leans towards abstraction |
| The reviewer checks "single ownership first" and blocks on it | Reviews did catch second implementations when the diff contained both halves: the review of katl#1022 required a second boot-ID reader and a second trial classifier to be removed | The same reviewer weighs correctness and structure in one pass, and structure loses. The review of katl#1275 saw a default path and two partition names copied a third time, called it "minor … not a blocker" and filed katl#1287, which is open in that milestone. No one recorded why leaving it was acceptable, what would make it worth joining, or that it was now the third copy. And the reviews of katl#1066 and katl#1105 each confirmed a single owner inside the commands their diff touched while the same conclusion was drawn elsewhere, and a third bug of the class (katl#1106) was filed the same day |
| Intake opens a recurrence audit when a third bug of one class is filed | katl#1107 was opened by that rule from the three bugs above and produced nine consolidation issues (katl#1112 to katl#1120) | It fires after the third bug, so after the harm |

Three things follow. Review can see this, since it did whenever it looked and the diff showed it, so no scheduled audit is proposed. A review that also judges correctness treats structure as the lesser finding, so the question needs its own attempt. And katl's two outcomes, with "follow-up" as an unofficial third, leave the real decision (not worth joining now) to be made by nobody and remembered nowhere: half of the 40 open issues carry `deferred`, which is that decision made by scope cuts.

### Before writing code

An owner is the one place that answers a question for its callers. For example, which disk does a resumed install write to after device names change? Follow a real write back to the caller and the bound identity. Check selection, retry and recovery. Inputs can differ, but resolving the selector again on restart gives the restart path its own answer. Even with only one resolver, making every caller remember when to bind, persist and reuse the selection leaves the sequence without an owner.

The Planner replaces the list of code to reuse with [Decisions and owners](roles.md#decisions-and-owners). Trace from the effect, search by nouns, literals and commands and name the entry points that must agree, the owner and the variation each caller keeps. Cover new callers as well as changed answers. For a new effect start at the intended caller and trace the nearest existing effect. Without a plan, or when a fix takes another route, the author does this before editing in the same attempt. The author returns the account with the change. Code can check its shape and citations, but cannot establish the order of thought and editing. Check the claim against the checkout. Correct a disproved implementation detail under [the plan rule](#delivery-loop).

**Where a decision goes.** An owner in the wrong package still draws unrelated code to it. The Planner, or the Designer for a task without a plan, names the package, module or component whose stated responsibility covers each new decision. Extend it when the decision shares its state or invariants, or changes for the same reasons. Separate when nothing owns the decision, its interface would hide more than it exposes and ordinary edits would stay on one side. If each addition needs a broader statement of a unit's responsibility, reconsider its boundary. Shared types may expose most of what they hold when several units depend on them and they depend on none of those units. A unit goes below its main caller rather than beside it where it can, so that its place shows whose part it is, and does not depend on it. When several branches depend on it directly, their nearest common ancestor is considered. Implementations of a contract go below the unit that defines it, which does not depend on them. Merge a unit back when it cannot be changed without its neighbour. Size, growth and change history prompt the question and never decide it, because a rule on size alone gives either packages that accept anything or a package for each helper. Many small units are a fault too, especially when routine changes span several of them. The author can correct the choice under [the plan rule](#delivery-loop), and the architecture reviewer can challenge it.

**When to do it.** A change to an outcome, its inputs, ordering, errors, retry, recovery or the path selecting it counts, including defaults and configuration. Code knows report-only jobs and requests for a workflow or journey alone. It has no future diff at planning time. In the ordinary attempt the writer distinguishes wholly mechanical work (only wording, formatting, renaming or relocation with unchanged routes) from decisions. A mechanical step assignment alone cannot exempt a changed default. After editing, code checks changed paths and substantive additions **and deletions** against the target's code paths, excluding tests, blanks and configured comments. Include both sides of moves. Require an account or an explicit mechanical claim on a hit. A miss never clears a supplied account. The scout checks mechanical claims when it runs. Counting lines cannot establish semantic equivalence.

**Scope of repair.** Include the implementation reached, the competing answers on those routes and the callers displaced by retiring an entry point. Stop at independent callers and unrelated copies. Use the existing implementation closest to the required contract, extract only the shared decision or sequence, route displaced callers through it, delete the redundant entry and then add the new caller. Only a named compatibility commitment warrants an adapter, which delegates without deciding. Preserve the existing outcomes in focused cases before changing the requested behaviour. Identify the move and its cases separately in the summary, using a distinct plan step where possible. The [move review](#delivering-a-move-or-split) applies. Changing the contract between units needs a design if it was not settled by the task.

**Limit.** The writer names the smallest repair and code counts its distinct production paths, including the destination, old implementations and callers needing an edit. Four or more is large. Three allows an owner, an old implementation and a caller. At four the change already spans the starting [repeated edit](#repeated-edits-on-a-head) threshold. Count only repair edits, once per path, excluding tests, generated outputs and feature-only work. Code checks the path evidence, not an estimate of lines or the length of the issue. The reviewer can challenge missing or padded sites. Recompute from the author's evidence when the plan changes.

Through three paths do the repair in this change. Above that limit call the closest implementation without adding another answer and return the remaining repair for filing at merge. If no correct route exists without the large repair, stop for the ordinary split or prerequisite path, putting the repair first at top priority. Never ship a knowingly wrong fallback. A task whose purpose is the repair cannot defer itself by this rule. A wider move or split follows [its own design rule](#delivering-a-move-or-split).

**Cost and reversal.** Use the existing owner search and the same attempt, profile, spend and turn ceilings. Allow no extra planning run, preflight, plan review or search pass for this section. Cap the rendered section at 1,200 characters within the plan budget. This bounds output and additional calls, not the marginal dollars inside a turn. Compare with the old reuse bullet under [the independent follow-on comparison](https://github.com/katl-dev/orchestrator/issues/1417), keeping repair and review rules equal. With both controls passing, revert the mandatory structured planning section to the reuse bullet if independent probes pass fewer requirements without regression beyond the same-practice noise floor, or show no correctness gain beyond noise and higher total build plus probe dollars beyond noise. Include caller-only changes and retry paths. A cheaper first change alone cannot justify the section. Retain the author's repair duty either way.

### What it is

Two bounded attempts on a pull request's head, by two new roles. A **scout** on a cheap profile searches and reports without judging, and the **architecture reviewer** judges from that report and the diff. The split is the maintainer's direction: finding where something is done is wide, cheap reading, weighing it is narrow, expensive thinking, and a strong model that does both spends most of its tokens on the first. Both may use any available tool, including the shell, to read and search within their roles' scopes. They have no web tools, do not build, test or run the project's code, and change nothing. Neither judges correctness, tests or style.

They inspect the first checked head before correctness review. The actual diff can expose a bypass the plan could only predict. A separate preflight search on every issue would pay twice for the author’s reading.

**Trigger.** Code decides from the diff against the merge base, with no model: the scout runs when the change adds at least a configured number of lines (one by default) in paths configured as code and not as tests. On a later head the trigger counts additions since the last scouted head when it is an ancestor. Against either base, the count excludes blank lines and lines starting with a configured comment prefix after leading whitespace. A change to documentation or tests alone, a design, a spike's report, a rebase that kept the change and an [approved review's nit edit](#nits) do not fire the trigger.

**The floor starts at one line.** katl's duplicates were small: a default path and two partition names copied a third time (katl#1287), and an endpoint built in three places (katl#492). A higher floor would skip exactly those. The scout also runs on the cheapest profile, and its report bounds the strong reviewer’s reading. The measures decide whether to raise the floor. They report the scout's spend as a share of all spend, and its runs and instances grouped by the lines of code the change added (1 to 9, 10 to 49, 50 or more). The floor is raised to the lower bound of the next group up when both of these hold over the last 50 scouted pull requests in a group:

- the group's runs produced no `consolidate` or `issue` instance;
- the group's runs took more than 2% of all spend.

A group that finds nothing costs nothing worth saving while its spend is smaller than that.

### The scout

**Profile.** The first in the scout's list ([roles.md](roles.md#profiles)) is used unless a run on it failed or was found to have missed something ([below](#when-the-scout-misses)), in which case the next is.

**Brief.** Give the scout the diff, both ownership accounts, repair observations, old markers near the cited sites and the nearest merged issues from intake with their changed paths. Search by nouns, literals and commands. Trace the effect back through triggers, call order, retries and recovery. Report competing sequences, bypasses, a surviving predecessor beside its replacement and callers absent from the account, even if the only addition is a call into an unchanged split path. Include shared tests among the sites. Prefer contradictions over superficial likeness.

**Report.** The search terms it used, and at most fifteen **candidates**. Nothing in it is a judgment.

| Field | Type | Says |
| --- | --- | --- |
| Added | Location and a number of lines | The part of the change in question |
| Does | Line | What that part does, as a responsibility |
| Sites | One to five, each as below | The places that already do something like it |
| Site: At | Location and a number of lines, at most 40 | Where |
| Site: Does | Line | What it does |
| Site: Used for | Line | Who calls it and for what |
| Site: Callers | Up to five Locations | Where it is called |
| Site: Differs | Line | How it differs from the added part: inputs, outputs, error cases |
| Designs | Up to three Locations in the documentation | Where a design speaks of this responsibility |

The scout names ranges and code reads them. Code validates that every path exists in the head and every range lies in its file, that each Added range includes a line the change added, and that a design's location is under the documentation paths. Code drops a site that overlaps its candidate's Added range or has no existing line (except a new shared test or a distinct added implementation of the claimed decision), then drops any candidate left with no site. A report gets one repair turn if it is invalid in any other way or if it had candidates and none remain. When it reports site violations in that turn, code names the added line ranges in every cited file with additions. Code builds the reviewer's material from the surviving candidates. It cuts each excerpt from the head and includes any recorded duplication within or beside each site. An excerpt is therefore always what the file holds, and the scout spends no output on copying code. A range may mix added and existing lines, because a change that edits part of a function leaves the whole function neither new nor untouched, and the scout must still be able to report it.

**When the reviewer is skipped.** A valid report with no candidates ends the architectural review for that head unless a consolidation or a [spread candidate](#repeated-edits-on-a-head) still needs judgment. Search terms are recorded either way. When the head changes before a report is judged, the pending candidates carry forward with locations translated to the new head if the cited ranges survive. If a range was replaced or removed, the scout refreshes the report before correctness review can start.

### The architecture reviewer

**Profile.** The first in its list ([roles.md](roles.md#profiles)) whose family differs from the author's, when one can run, chosen and kept as the correctness reviewer is ([roles.md](roles.md#independence)): an author's own family tends to find its own choice reasonable.

**Brief.** Give the reviewer the issue, plan, author's account, diff, checked repair observations, scout excerpts and earlier judgments. Challenge the proposed owner against the actual routes. Scope and required behaviour still bind. A competing owner missed by the plan is an instance. Open cited definitions directly. Existing locations must lie in reported ranges or survive translation of a previous consolidation. For missing sites request `more` once with a Line directing the next scout profile. Keep wide searches with the scout.

### What it answers

The reviewer's result is a list of **instances**, at most ten, drawn from the scout's candidates and any earlier consolidation that still needs to be carried out. A candidate it finds to be no instance needs no entry. Each instance answers the maintainer's three questions as typed fields ([What a result may cause](#what-a-result-may-cause)):

| Field | Type | Says |
| --- | --- | --- |
| What | Line | The thing done twice, as a responsibility: "resolving the repository's name" |
| Added | Location | Where the change does it |
| Existing | One to five Locations | Where the repository already does it |
| Relation | Choice: `duplicate`, `similar` | The same contract, or overlapping ones that differ |
| Risk | Choice: `none`, `latent`, `present` | `present`: the two already disagree on some input. `latent`: a foreseeable change to one would make them disagree. `none`: neither |
| Divergence | Prose | Concretely: the input or the change on which they disagree, and what a user or a caller then sees. A statement that could be made of any two functions is not an answer |
| Cost | Prose | What joining them now takes: the callers to change, the parameters the shared form needs, what it costs a reader of either site, and what it would lock in |
| Decision | Choice: `leave`, `consolidate`, `issue` | Below |
| Workflow | Nullable [workflow](roles.md#the-operator-workflow) | The operator route for a task raised by `issue` |
| Reason | Line | Why that decision, from Risk and Cost |
| Revisit | Line | For `leave`: what would change the answer |
| Repair | Nullable [repair](roles.md#decisions-and-owners) | Required for a competing answer, including an unowned sequence |
| Agreement | Nullable Location | The shared contract test for a duplicate left apart |

- `leave` applies to independently variable contracts. Omit a `similar` instance unless risk is `present`, when Reason must explain why both answers are right. No test binds legitimate variation.
- For one contract, separate implementations can be a finished choice only across a real boundary where joining costs more than it saves, for example two runtimes that cannot share executable code. One shared table owns the expected answers, including failures and recovery where applicable. Exercise **each** implementation against those cases in the normal checks. [Go's table-driven subtests](https://go.dev/blog/subtests) are one way to do this. Cite the test, cost and revisit condition for `duplicate` with `leave`. Reject that combination for present disagreement, missing test or a pending migration. A third implementation reopens the choice. A test cannot excuse adding a copy in place of calling an available owner.
- Otherwise a competing answer requires repair even before a disagreement is known. Code checks `consolidate` for a local repair and `issue` for a large one against the same path count. Reject inconsistent decisions and invalid citations with the usual single repair turn. Risk describes consequences and does not set the repair's priority.

### What code does with it

In Kindling and seter the author repairs proactively. The architectural review never blocks, orders a fix round, requests a comment or starts triage. Pass the result to correctness review, recording an incomplete review and its cause after bounded retries. Ordinary failures affecting every role still follow their own handling. A real defect still goes through correctness disposition.

Offer a surviving `consolidate` in a fix round already required for another reason when it fits within the changed files. Show its identity and ask the author to report repairs made. Neither that report nor an earlier judgment proves a repair landed. Carry `issue` straight to merge. Keep `leave` in the review. Read existing `Deliberate duplication:` markers as search leads only. Replace them on repaired paths with the owner or the shared test. Write no new marker or comment about unfinished work. Leave unrelated records alone.

**Evidence at merge.** Keep the typed repair with the attempt, source revision and pull request. Verify the source and result during author validation as [specified for the role](roles.md#decisions-and-owners). Check it on the checked head and again on the actual merged tree, including after squash or rebase. Use the same pinned tree reader as [spread](#separating-moves-from-edits). For each retired definition or inline decision, require its distinctive literal in the cited source and zero matches in tracked production text afterwards. Require the owner's definition literal exactly once in that text, in the named path. Search literal substrings within lines, case sensitive, without executing model text. For an adapter retire its old decision body and verify delegation in review. Save revisions, counts and matching locations. A name shared by callers makes a poor definition literal. Use a distinguishing source fragment. This detects a surviving entry elsewhere even if the changed line disappeared. It cannot rule out a renamed copy. The architecture reviewer checks the routes. The correctness reviewer checks the preservation cases.

Use configured code text outside tests and documentation for the search, including generated code classified as production. Record total counts and the first ten hits per literal in path and line order. Combine author repairs and judgments in the current plan scope by owner path, owner literal and sorted retirement literals. Keep the latest applicable evidence on the head's authorship chain, including across skipped reruns. A later judgment at the same translated Added site supersedes the earlier one. Discard a withdrawn change when its entire diff has gone. Otherwise retain unresolved evidence across edits, even when the original line has gone. A passing observation retires the repair. For a surviving failure, including a late small miss with no fix round, file one **top priority** task through [intake](issues.md#filing-an-issue) at merge. Use the pull request and repair identity as the filing key. Code sets Priority (p0 here), independent of risk, area and role. Preserve existing priorities on intake matches, attach the criteria and associate verification with the destination. Keep normal found-work limits, workflows and release admission. Use ordinary planning for a repair task, including a missing workflow. A `consolidate` that survives to filing has no proposed public workflow. The Planner supplies one if the repair changes public behaviour. An unavailable tree is unknown. Retry observation with the normal backoff and surface persistent failure with the pending filing, without delaying merge.

**At closure.** Keep the check in the store with each standing destination, through transfers and splits. Run it on the merged result for that task or the current target branch for a claim that the work is already met. Verify all attached repairs before automated completion. On surviving hits or an absent or ambiguous owner, give the observed locations to triage on the same issue for the remaining work, suppressing a second filing of that repair. For a stale search, show the standing check in the brief. A new source-checked repair for that exact question replaces it only on a reviewed, merged correction. Never count a close event as verification. For an external close record the observation separately, showing failures or unavailable evidence as unverified, without undoing a maintainer's closure. Replaying the same revision and repair reuses the observation.

### Failures found elsewhere

The correctness review also finds sameness, from the other side: a defect in the change that main already has at other sites, as the case-insensitive TOML keys behind #513 and #485 were in every table's decoder, and the duplicated window names on [#433](https://github.com/katl-dev/orchestrator/pull/433). Fixing one site in the pull request that met it leaves the others, and blocking it on all of them puts work outside its issue in its way. The disposition rule therefore makes such a finding an **architecture follow-up** when the checker confirmed its Elsewhere sites ([The disposition](#the-disposition)), and this review receives it.

Code files it as it files an `issue` decision ([What code does with it](#what-code-does-with-it)): a task through intake, one issue per wider failure, whose body names every site, the change's own included, with the finder's Effect and Evidence, and whose "Done when" names every site. Related findings that the checker gave one group key share an issue, subject to the body size rule in [Follow-ups and nits](#follow-ups-and-nits). It retains second priority for a wider failure. A separately evidenced ownership repair takes top priority. It is filed when the pull request merges, with the review's other follow-ups, and the pull request is not blocked by it. It is counted with the consolidation issues in the measures of [When the scout misses](#when-the-scout-misses), the age of open consolidation issues included.

### How it fits the other reviews

- **The correctness reviewer** no longer weighs duplication. It is given the architectural review's result and treats its decisions as settled, as it treats a plan. A duplication it believes was missed is reported as a finding whose question is `structure`, which never blocks ([The disposition](#the-disposition)), and code then runs the scout once more on that head, on its next profile, with the finding in its brief.
- **Later heads.** Recheck reported repairs mechanically even where the scout’s rerun threshold skips a head. On a new judgment supply surviving sites and earlier answers. Reopen an answer on changed evidence or a new instance.

### What this does not catch

- **Duplicates already on the default branch that no change comes near.** The review starts from a diff. katl's were found by one audit, and here they are found when a change adds another or a bug exposes one.
- **The same failure in places no change comes near**, as in katl#1107. A correctness review that meets one instance names the other sites it knows of ([Failures found elsewhere](#failures-found-elsewhere)), but sites the finder does not know of stay unseen. Intake's recurrence decision, which opens an audit issue when a third bug of one class is filed, is the trigger for that. It is slice 1b of [Moving katl-queue](issues.md#moving-katl-queue). No scheduled audit is added: katl's evidence shows no case that a review of each change, plus this trigger, would have left unseen and that a schedule would have found sooner than the next change or bug.
- **Two things that are alike in purpose and unlike in every word.** The scout searches by nouns, literals and commands. katl#1054, two classifiers of a release version built on different expressions, is the kind that a search misses.
- **Two pull requests in flight that each add the same thing.** Neither review sees the other, and a clean rebase keeps a review. The second is met at the next instance.
- **Whatever the scout does not report.** The reviewer judges only what the report holds, so the scout's recall, on a cheap model, limits the search for duplicates. Code validates that what it reported exists and cannot tell what it left out.
- **Behaviour that is inconsistent across commands without any shared or copied code**, which is a matter for journeys ([journeys.md](journeys.md)).

### When the scout misses

Count a scouted pull request as a revealed miss on a `more` or a structural finding. Either, or a failed or invalid scout run, advances the next search on that pull request to the next profile. Count once per pull request. Absence of a marker says nothing about a miss.

Over the last 50 scouted pull requests, when these misses come to more than one in ten, the next profile in the scout's list becomes its first. The list of added terms in the next paragraph answers the same measure, where the target's language allows one. Above that rate, a miss is no longer rare enough to leave to the next instance. At or below it, the escalation for each pull request already covers what the cheap profile missed.

A list of added declarations and literals, computed without a model and handed to the scout as terms it must account for, would raise recall further. It is not proposed now, because it is specific to a language; it is the first thing to add if the measures show misses.

**Measured.** Beside the scout's measures: pull requests scouted and reviewed, and the share of spend each takes; the reviewer's input tokens per review, which show whether it reads beyond what it was handed; decisions by kind; repairs verified at merge, follow-ups by size and age, failed or unknown closure checks and defects traced to a shared contract. Separate planned and direct author spend.

| Considered | Outcome |
| --- | --- |
| The correctness reviewer also checks ownership, with a typed list of what it searched for | Replaced by the maintainer's direction. It is katl's arrangement with a field added, and katl's evidence is that one reviewer weighing both puts structure second. |
| Every second implementation blocks until it is joined or a design records the reason | Rejected. It is katl's rule, it makes abstraction the default, and it turns the judgment the maintainer asks for into a prohibition. |
| A check before implementation on every issue | Rejected, as above. A plan names owners where a plan exists. |
| A scheduled audit of the repository | Rejected on the evidence above. |
| One strong reviewer that both searches the repository and judges | Replaced by the maintainer's direction. It pays a strong model's price for reading code at large, on nearly every pull request. |
| A separate review after the change, split into a cheap scout that reports and a reviewer that judges from the report, with `leave` as a first-class answer and a shared test for one contract | Chosen. |

## How far a change spreads

Status: proposal

A change can have one owner and still make every caller repeat a decision. For example, a validator can live in one function while every path builder must remember to call it. Renaming the function touches all the builders once. Requiring every new builder to validate the same identity charges for that decision again. The architecture reviewer asks **what the next change of the same kind would have to edit, and which of those edits could disappear while preserving the behaviour**.

Code finds candidates in two places. On a pull request it can see one edit made many times or check the author's account of one decision made in several places. On the default branch it can see many edits that keep reaching the same places. Neither a large change nor a high bill establishes the cause. In particular, changing an installation step in katl can quite properly change the image, a VM scenario, the operator instructions and the release guidance together.

### Separating moves from edits

For a head or a window, seter leases a read of pinned trees from the runner's mirror. Kindling reads its own mirror. Both use the same rules in `review/spread`, the target's `[paths]` (Kindling's `[architecture]`) and [spread settings](target-repository.md#the-file). Tests take precedence over documentation, then code, then other. No model or target command classifies the diff. Keep the complete path list and patch for risk, gates, the scout and correctness review. Only spread takes out the following work, in order.

1. Start with deletions and additions, with rename detection off. Pair a deleted file with a new one of the same mode and blob, including binary files, only when unique on both sides. A copy has no deletion. Exclude ambiguous identical files from further matching. [Git's rename search](https://git-scm.com/docs/gitdiffcore) can pick a similar file by basename before comparing all candidates. A plausible match for display is too little to transfer a standing issue.
2. For the remaining regular text files, look for blocks removed from one path and added to a **new** file. Within each removed or added run ignore blank lines and index triples of successive lines, byte for byte, unique among the deletions and among the additions. Join overlapping matches at the same offset, discarding conflicting overlaps. Attribute a destination to one source only if these blocks from that source cover at least 80% of its nonblank lines. Infer a rename with edits when a deleted source has exactly one such destination, their modes agree and the blocks also cover at least 80% of the source. Compare the two blobs directly for the edits. A source with several attributed destinations, or one that remains and has an attributed destination, is a split. Remove the matched blocks on both sides and ignore blank lines left over in those runs. All other cases remain ordinary changes. The high bar favours missing a rewrite over joining histories on shared boilerplate.
3. From renames take the old and new repository-relative file names and, for a whole directory move, directory names. A whole move takes **all** direct files to one previously empty directory by renames, leaves none and accounts for every direct file there. Ignore unchanged or ambiguous mappings and the repository root. In a paired replacement line, count as structural only a substitution of a complete old name by its mapped name with every other byte unchanged. Require path boundaries (line ends, whitespace, quotes or slashes) on both sides. This catches a module prefix followed by a moved directory in an import. It misses aliases, bare symbols and reordered imports by choice. Code infers no import graph. A target can check dependency rules through its ordinary configured checks.

Show counts and paths for moves, splits and edits following a name separately, including changes that also have other edits. Keep every first-parent step and its cost once. A purely structural step contributes zero files to the distributions and no file, unit, test, pair or set support. In a mixed change count each remaining path once, an edited rename at its destination only. Pair lines within the original hunks before filtering so a removal cannot create a new replacement. Use only surviving pairs for head edits and remaining lines for author sites and test edits. Keep unmatched additions, removals, mode changes and binary changes. For example, a whole directory move with just twelve matching import substitutions adds zero to spread. Changing a timeout in one of those callers as well contributes one file. A split can still introduce real interface work. Dropping the entire change would hide it.

### Following a file

Use a path at a pinned revision as a name. Walk the same move records forward in first-parent order to express the window's file observations at its end, retaining the spelling and class at the edit for evidence and class totals. The shared spread key uses those names for every file, including both sides of pairs, sorted set members and saved cohorts. Crossing selection, storage, display and comparisons all use that key. A whole directory move carries its unit. Moving one file between existing directories leaves earlier unit activity where it happened.

Advance stored names over **only the steps since the cursor**, in the cursor transaction. Carry the level, `leave`, first eligible end, pending reservation, failure, standing issue and comparison together. Keep original review and filing identifiers immutable and translate late answers from their pinned end. Thus a rename falling out of an overlapping window cannot trigger another judgment. For a pull request compare successive measured trees by the same rule before matching identities, including across a rebase and at squash. Keep the mapping local to the pull request until merge.

An unmatched deletion ends the name. A split ends it even if one part kept the spelling. Keep the old observation qualified by its last revision for reporting, retire it from selection and start each successor fresh. Continue tracking the old standing issue through closure and list the parts as related evidence, without copying a `leave` or inferring coverage for any one of them. Apply this to every key containing the retired name. A directory emptied without a whole move ends likewise. Path reuse starts fresh. Across a history gap report unresolved links and retain their numbers for matching, without guessing continuity.

### Repeated edits on a head

On a checked implementation head, use the diff from the merge base with the pull request's own base. This keeps a stack parent's edits out. Use the configured code and test paths together, including a change confined to tests. This trigger excludes documentation-only changes, design and spike reports, and [nit edits after approval](#nits).

In each text hunk, pair the lines of a deletion run with those of the immediately following addition run in order, up to the shorter length. Trim outer whitespace on each line, skip blank or equal pairs and strip the longest common prefix and then the longest remaining common suffix, both in whole characters. Group by the exact ordered pair of remaining strings, preserving internal whitespace and allowing one empty side. This finds a parameter inserted in otherwise different calls. It misses some reordered lines and can group unrelated punctuation. Count distinct paths, once each regardless of repetitions. Keep the original lines and locations as evidence.

At `repeat_files` (four to start), code gives the architecture reviewer a numbered candidate with the edit, file count and sites. The [prototype on this repository](https://github.com/katl-dev/orchestrator/issues/977) flagged ten of 300 changes at four Go files, including an outcome changed in eleven files. That motivates the floor without predicting the rate for other path classes.

**Different edits for one decision.** Adding a [lease kind](https://github.com/katl-dev/orchestrator/issues/967) can extend validation, dispatch and result handling with three unrelated strings. Adding a [role](https://github.com/katl-dev/orchestrator/issues/970) can extend several lists even within one file. Ask the implementer and mechanical implementer (in Kindling, the implementer) for `decisions` on `done`, beside the summary, covering the whole change on every round. Return up to three groups, empty when none, null on other outcomes. Each has a nonblank `decision` Line naming one choice the author had to repeat and `sites`, three to ten distinct Locations on added lines, including replacements. Prefer different files and the least alike examples. The planner can only predict edits. Debuggers, fixers and resolvers working on repairs need no second account.

Validate shape, bounds and uniqueness with the normal result checks and repair. Keep the latest successful implementer account on the head's authorship chain with its attempt, replacing it whole. At the checked head verify each site against a nonblank remaining addition in code or tests. Keep a digest of its actual text for matching. On a rewrite carry it only to the same added text at the translated path and line, or a unique matching addition there. Drop and report stale or unverifiable sites, including ones a formatter invalidated. Never reject a checked change for lost evidence. Repeat the check at merge. A group surviving at `decision_files` distinct paths (three to start) supplies a candidate even on the first such change. Three lets one example or test accompany its owner without asking. The author supplies a lead, never the verdict.

Take the five widest candidates across both kinds, breaking ties by author group first, then edit or decision text, paths and identity in lexical order. Show omissions. Send the issue, plan if any, diff and previous judgments as for [duplicate review](#the-architecture-reviewer). These candidates need no scout, count even with an empty scout report or below its line floor, and occupy none of its fifteen places. Judge them together with any scout candidates due on the head. A request for a wider search concerns only the scout's candidates. Return spread answers with the final judgment. Below the floors spread adds no model call.

The identity within the pull request includes the candidate kind and sorted paths. Add the edit for a repeated edit, or the sorted cited additions per file for a decision. Compute identities and save membership before clipping evidence. Coalesce identical candidates. Recompute on later heads, carry an unchanged identity across line moves and rebases, retire one that disappeared and judge new identities. An unchanged head never starts another judgment of the edit. For a grouped decision keep only surviving candidates and their citations. File only if the decision still has supporting candidates at merge. Publish the answer with the architectural review. There is no `consolidate`, fix round or required comment for spread. The edits need not be duplicate implementations. A separately evidenced duplicate follows its own rules. If it already accounts for the same correction, keep just that finding and link the spread evidence to it.

### Changes on the default branch

Use the last `window` changes (300) at installation and advance by `stride` (50) changes from the last evaluated end. Wait for a full window. Count first-parent steps on the default branch, each against its first parent. With [squash](#delivery-loop) this is one observation per merged pull request. A direct change also counts. Neither the commits inside a branch, a queue trial nor a backport made only to a release branch counts again. A count keeps the denominator stable through a quiet release. Overlap gives an answer before another 300 changes land.

Paths outside the three classes count in the total and as companions of classified paths, so the example configuration can follow its parser even if neither code nor documentation globs name it. Only text supplies line evidence. Use the configuration at evaluation for the whole window. When the path classes or window size change, compare afresh at the next end, retaining open issue links. A change to a floor alone keeps the earlier answers. An incomplete history read is retried without advancing the end.

| Measure | Value and first level for review |
| --- | --- |
| Files per change | Record total and each class, including zeroes. Report median and 90th percentile by nearest rank. The upper tail triggers separately for total, code, tests and documentation at `total_p90`, `code_p90`, `tests_p90`, `docs_p90` (21, 12, 8, 6 files). The evidence is the changes at or above that percentile. |
| Frequently edited file | Changes touching a classified path divided by all changes, at least `hot_percent` (10%). |
| Files edited together | For each classified path A and any other path B, changes touching both divided by changes touching A. Require `together_percent` (75%) and at least `together_count` (8) joint changes. Exclude changes over `pair_files` (50 remaining paths) from both counts. Group qualifying companions of A for display and give each pair its actual support. |
| Edits to existing tests | Per test path, count changes editing that existing file with at least one nonblank deletion and no more nonblank additions than deletions in each hunk. Exclude removed files. At `test_count` (8) ask why. Also report the number of such paths per change. |
| Cost | Alongside each change show recorded dollars, attempts and fix rounds. Compare medians for the changes behind each signal with the rest of the window. Cost alone never starts a review. |

The test measure approximates editing tests without adding a test. A replacement can introduce a case and a fixture repair can add lines. The reviewer checks the excerpts before calling it maintenance. Counting test declarations would require knowing the target's languages.

Join by merge commit to pull request and by the work branch to the issue. Use the [merged PR charges](budget.md#classes-and-charges) without the dashboard's time cutoff, counting each charged model attempt once per pull request, failures included. Count fix rounds as further delivery rounds after failed checks within those attempts, excluding the initial round and result repairs. Kindling uses its persisted ledger over the same merge boundaries. Missing attribution or round evidence is unknown, never an observed zero. Show coverage for each median and inexact spend counts. A missing price or a change made by hand cannot hide a spread signal.

The first two file limits and the window come from the sample here. A file changed 42 times in 300 clears the frequency floor. In 26 of 31 configuration changes, the example and manual changed too. This is the pattern the directional measure seeks even when the manual changes often on its own. As in [Code Maat's coupling analysis](https://github.com/adamtornhill/code-maat#mining-logical-coupling), require several shared changes and limit the size of a change used to infer pairs. Eight protects against a pair introduced together and edited once. The test and documentation limits are starting judgments. Tune [the settings](target-repository.md#the-file) per target by replaying its history. Compare review spend, omissions, leaves for necessary work and corrections filed per signal. Raise a floor that mostly selects required work and lower one that missed the examples behind later corrections. Code never ratchets a floor up just because changes grew larger.

### Files that grow together

The author can miss a decision, and neither a change by hand nor the history at installation has an author result. Look independently for sets of files gaining lines together. Use the same change size limit as for pairs, including in the denominator for the frequency check. A code or test file gains when a hunk has more nonblank additions than nonblank deletions after taking out moves. Count the file once per change. A replacement with no growth can still be found on the head.

Intersect the gain lists of each pair of eligible changes. Keep the full intersection when it contains at least `decision_files` files, including at least two whose individual gain counts are below `hot_percent` of eligible changes. This allows a busy dispatcher beside rarer sites while rejecting a set explained by busy files alone. Give identical sorted sets one key. Count all eligible changes gaining at **every** member. Start at `gain_count` (two), the least evidence of recurrence. Waiting for eight would miss two additions like the gate and rebase leases. Show each member's gain count too. This considers at most one set per pair of changes, without enumerating subsets. Incidental files can divide the support among several keys. Group answers for the same obligation and use the ordinary coverage check.

Join the surviving decision names and author sites by merge commit to the contributing changes, wherever a window candidate implicates their files. Supply them as context within the evidence budget, never as instructions. A missing account leaves the mechanical signal unchanged. Counting the author's wording as a key would split one decision across paraphrases and make a replay depend on who wrote the change. Counting only sets would need a second occurrence to notice the first extension of ten lists.

### When a unit loses its scope

A unit is the directory directly containing a configured code path (`.` at the root). Use code files only. A nested package counts once and adding a VM fixture classified as a test cannot grow a production unit. This approximates packages and also works for scripts and image definitions. Use the trees before the first step and at the end for inventories. Show the code file count at both ends and the transfers between directories. Size alone triggers no review.

| Signal and key | Support and starting floor | Why |
| --- | --- | --- |
| Share, by unit | Changes editing any of its code files, once per change, over the full window. `unit_percent` = 25%. | A quarter of the repository's work can keep arriving in one place even when no one file is hot. |
| Growth, by unit | Ordinary code file creations less removals over the window, excluding transfers and split parts. Use the creating changes as evidence. `unit_growth` = 8 files. | Show sustained expansion or a large new component. One helper should not prompt a review. A single creation change cannot justify an issue. |
| Separate groups, by unit | Among files still in the unit, join those edited there together in at least `group_count` (two) changes. Take connected components with at least two files. Count a component once per change touching it. Require two components each touched in at least `together_count` changes with at most `group_overlap_percent` (10%) of the smaller support touching both. | A repeated link resists one sweeping edit. Eight observations per side distinguish two active responsibilities from isolated files. A common hub can hide a division, so absence proves little. |
| Coupled units, by unordered pair | Count changes touching both units. Require `together_count` joint changes and `together_percent` of **each** unit's changes. | One frequent client of a widely used service does not establish that both sides pay for the boundary. |

Use the pair size exclusion throughout the last two rows. For groups choose among qualifying pairs by the larger minimum support, then least overlap fraction, then lexical member lists. Show both lists and counts, their intersection and the changes on each side. Use the union as evidence for cost. The level is the smaller support against `together_count`. An extra member alone cannot trigger another review because the key names the unit. Coupling and gain sets use joint count, growth uses net growth and share uses the fraction. Recheck all qualifying conditions on every crossing.

Set `unit_percent` and `group_overlap_percent` from 1 to 100, `unit_growth` to a positive count, `group_count` and `gain_count` from two through the window and `decision_files` from three through ten. The three-line match and 80% coverage define identity and stay fixed across replays. Replay the numerical floors against known splits and necessary joint changes. For the head floor also replay recorded author groups when available. History without them can calibrate only the set signal for unlike edits.

On a head adding a new code file, show an architecture reviewer **already running** the unit's qualifying rows from the latest completed window, with end commit, levels, standing issues and new paths. Match by directory under the same path settings. Limit the note to five rows by unit and measure in lexical order and 4 KiB including an omission count. Fit it after candidate evidence within the 64 KiB cap. Omit this context when unavailable. A transfer or split part is not a new file for this purpose. Ask whether the new file extends the same obligation. This starts no review, spends no crossing and needs no separate answer.

### One judgment per crossing

A signal's key is the measure and its class, file, ordered file pair, set, unit or unit pair as above. Its level is the measured value, using **joint count** for a pair once the shares qualify. A first qualifying observation is a crossing. Before selecting it, check the standing issues recorded for the key against the open issues, including issues intake matched and earlier corrections still in flight. An open one covers it. A path mentioned in an unrelated issue proves nothing. For unlinked work give the reviewer the top five open matches at or above [intake’s match floor](issues.md#filing-an-issue) for the measure and paths, with their numbers and admitted excerpts. Do this for head candidates too. A reviewer can identify coverage, and intake checks the actual draft again.

A `leave` records the reason, level and next level in the store. Ask again at the greater of the configured floor and `revisit_percent` (150%) of the judged level, rounding counts up. Compare shares without rounding. For example, a file left at 42 changes in 300 comes back at 63 in 300. A pair left at eight joint changes comes back at twelve if the share still qualifies. A fall and rise to the old level does not erase the answer. If the new share would exceed 100%, the leave stands under those settings. A closed issue with no identified correction starts the same rule from the filed level. A merged correction gets the comparison below.

Take at most five uncovered keys in one review per window. Keys about units go first, because files qualify in far greater numbers and would keep a package that has lost its scope from being judged. Within units and within the rest, take the oldest eligible first, then the largest multiple of the floor, then key. Keep the first eligible end for overflow while it still qualifies and show the count deferred. Reserve the keys in a pending review or filing so a later end cannot select them again. No eligible key means no model call. The window never waits for a release or a washup. No pull request, gate, journey or cut waits for the window.

The Review controller and Kindling each keep a cursor in their own store, the latter in `kindling.db` outside individual issue ledgers. Process missed ends in first-parent order. Commit the end hash, resolved settings, selected keys and levels, and pending review together before dispatch. With no candidates checkpoint just the evaluation and its summary. The window end identifies the review. Reconciliation finds its recorded demand, attempt or result, including after a restart. A started attempt with no recoverable result after expiry counts as a failed review and settles that end unless the controller caused and recorded the interruption.

When the controller records its own interruption, keep the review pending with its keys reserved and its spend recorded. Start a fresh review for the same end when a slot is free. After three such interruptions, settle the end and release the keys for the next window with their first eligible end and no added retry delay.

Save the validated result before filing and resume outstanding writes by their keys. If a rewritten branch has lost the cursor, report the gap and start with the latest full window, skipping ends already recorded. Keep the dispositions, comparisons and compact summaries for reporting. Rebuild excerpts from Git rather than keeping a second history of patches.

### What the reviewer decides

For a window use one read-only architecture reviewer on its first available profile at the end commit, with the ordinary limits, slot and budget. Charge it to the [control issue](releases.md#the-control-issue) in seter and report it separately from delivery in Kindling. Code has done the search. There is no scout, wider search, web access, build or execution of target code.

Number the evidence in the brief. For each key give the numerator, denominator where applicable, threshold, previous answer, cost comparison and contributing commits with pull request numbers where known. Show before and after lines from the first remaining hunk at the implicated paths for the five most recent contributors, up to five paths in lexical order per change and 20 lines per path. For a wide change use paths in the measured class. On a head show the actual replacement or cited addition at up to five distinct paths. Cap the evidence at 64 KiB, keeping counts and identifiers first. On a head keep candidate evidence whole when it fits together with the overhead and space for issue match numbers. Share the budget equally among candidates when the total exceeds the cap, and for every window. Mark omissions and unavailable text. The reviewer may open cited files and definitions. Only [admitted text](#what-a-model-may-read) enters the brief.

The first hunk can be an import while dispatch changes near the end. For a gain set give the member paths and hunk locations, preferring paths with checked author sites, then the least frequent gainers, then lexical order. Within the same 20 lines show the hunk around the cited addition if available, otherwise divide the lines between the first and last gaining hunks. For groups choose the latest change exclusive to each side from the full support first, filling any remaining places by recency. For coupled units take paths from both in each joint change. For other unit signals prefer different files across changes. Reserve identifiers for two commits and both sides, or two files per commit for gain sets, before filling out excerpts. Number each commit and path example and label its side. If the supplied sites and definitions cannot show the obligation, answer `leave` and say what was missing.

For a unit, name the responsibilities and the interface between them today. In Next edit show which callers and files would still change behind the proposed interface, and which specific edits in the cited changes it would have removed. In Cost include migration, new dependencies and what would have to cross the boundary. For a gain set trace the **same choice** through unlike additions in two changes. Cite the affected sites in both. A common registration table might remove repeated decisions about a new role. Moving the lists into two packages would keep the decisions. Leave a division that merely shortens files or separates required halves of one change.

The reviewer names the next likely edit, what each caller must still decide, and the smallest change that would remove the extra work. The least similar caller must still get the behaviour it needs. A one-time rename, a migration that removes the burden, or genuinely independent examples warrant `leave`. A parameter every caller must derive the same way or a fixture tied to a store's layout can warrant `issue`. One actual edit across sites can demonstrate that obligation on a head. Respect the plan and distinguish necessary variation from a choice that can move to a single owner. In a window require evidence from at least two different changes. Co-occurrence and expense alone warrant no issue.

A window returns `done` with answers or `stopped` with the usual need. On a head the answers accompany the judgment. Answer each candidate exactly once. Group candidates that one correction would resolve in one answer, naming the evidence for each. Each answer uses the [result types](#what-a-result-may-cause):

| Field | Meaning |
| --- | --- |
| Candidates, evidence | One to five candidate identifiers, each with one to five distinct identifiers from its supplied evidence, all Lines. For `issue` cite at least two distinct paths on a head or two distinct changes in a window per candidate. For units require two files too, including both sides for groups or coupling. For gain sets require two files per cited change in at least two changes |
| Decision, reason | Choice `leave` or `issue`, and a Line explaining why |
| Obligation, next edit, cost | A Line naming the decision, Prose describing what would change where, and Prose weighing the correction against continuing to pay |
| Covered by | Optional Issue reference from the open matches for an `issue` |
| Correction | For an uncovered `issue`, a Line title, Choice `task` or `design`, Prose describing the change, scope and behaviour to preserve, and Prose giving an observable acceptance criterion. Use `design` for a change to a requirement or design mechanism. For tasks give the [planning choice and reason](#which-issues-are-planned). |

Validate exact coverage, citations, field combinations and the rendered draft's bounds, with one repair turn. A stop, failure or invalid answer after repair is visible as unjudged. A failed window review spends its crossing. Require a full window of fresh changes before retrying that level. A failed head review leaves correctness review free to proceed. A `leave` records the answer and files nothing. Recheck cited coverage before binding the key to the open issue. If it has closed, defer the key for fresh evidence.

For each uncovered `issue`, code writes the evidence, trade-off, correction and the target's required acceptance section. File through intake as [found work](releases.md#found-work), at `priority.found_work`. The observation establishes maintenance cost, with no claim of a product defect or release risk. Kindling uses its ordinary draft priority (p1 for a follow-up touching Kindling, otherwise unprioritised). A head files from the merged pull request. A window files from the control issue with no parent (Kindling uses its repository source). As with an interval washup the control issue supplies no product area or lane. Derive a stable draft key from the review identity and sorted candidate keys. Retry through the [keyed create](control-plane.md#repeated-github-writes) for that source and key. Record the standing issue even when intake matched existing work. Report a refusal, an exhausted create observation or a filing cap as unfiled without a hold. Only an observed standing issue supplies coverage. For an unfiled window answer apply the same revisit rule as for `leave`, so a cap cannot cause a new review on every pass.

### Delivering a move or split

For a move or split the architecture reviewer requests a `design` and gives the before and after examples in its acceptance criteria. The design decides ownership and the narrower interface. Its implementation drafts separate the behaviour-preserving rearrangement from any feature change, name the affected callers and state the externally observable contracts and regression cases to preserve. A correction within an existing boundary can still be a task.

Order at the point where code knows both diffs. Before enqueue or direct squash, a head moving or splitting code gives way to **older, ready** managed pull requests touching either source or destination unit on the same base branch. Use the complete changed paths, including test paths in those directories. Include a possible extraction (new code file and nonblank deletion in another code file) even when the block test missed it. Among ready overlaps prefer lower pull request numbers, so two moves cannot wait for each other. A move on the release path or at top priority never yields under this rule. Keep queued entries ahead. Requeue and recompute from the current heads and normal merge readiness, including holds and dependencies, until the earlier entries have entered the queue, merged or ceased to qualify. On a direct merge count only up-to-date peers. A missing or stale observation gives no preference. This orders the ready heads observed on a pass and makes no claim about concurrent changes.

This bounds the competition to older work that can actually go first. Waiting for every open branch could strand the correction behind a draft or its own dependant. A directory lock would also stop unrelated work. Leave other branches running. Use normal conflict removal, rebase, checks and review when the base moves. No issue links, queue simulation or window result are needed to order the writes.

The ordinary or risky correctness reviewer checks the rearrangement against the requirement of unchanged behaviour. Compare the full diff with the old callers, including changed references, registration and initialisation order, persisted and wire values, errors and recovery. Cite the old and new routes and the tests or configured gate evidence for unchanged outcomes in the summary. An unintended change to a required outcome or a missing required case is a Done-when finding for the checker and [ordinary disposition](#the-disposition). The move detector cannot certify equivalence. All path and risk rules still apply, including katl's image builds, targeted VM runs on capable hosts on both kernel flavours where required, queue checks and hands-on journeys for public workflows.

### After a correction

Identify a correction by the merged work branch of the standing issue or a merged pull request linked as closing it. Count only merges after the finding's revision in the default branch's first-parent history. For a design follow the recorded implementation task drafts through filing and matching. Keep coverage while the design or any of those tasks are open. A design merge alone supplies no correction. When all have closed without a complete set of qualifying implementation merges, show partial or missing implementation and apply the closed-without-correction rule. Compare from just before the first qualifying merge to just after the last, including when several merges correct one standing issue.

Take one full window immediately before the correction and the first full window after it. Exclude the intervening steps from counts but apply their moves to the mapping between windows. Recompute both using the same settings. For groups and gain sets also evaluate the original members directly, without requiring rediscovery. Show the original measure even below the floor, support, spread by class and cost for the affected cohort and the whole window. For a head track the number of changes making any one repeated edit across at least `repeat_files` of the original files, or making nonblank additions in at least `decision_files` of the author's files for an author group. Use the full member list before excerpt limits.

Show old and current names. Where a file split or a unit's original code files now occupy multiple directories, show changes touching any known part once per change, alongside the individual supports and costs, with the original measure marked incomparable across the break. For a unit follow the files present at the finding, including successors, to show this cohort even when the old directory survives. Report missing paths, insufficient history, gaps and empty cohorts explicitly. Mark lost continuity as unknown. No comparison gives an automatic success verdict.

While the later window fills, show progress and suppress the corrected keys. Then clear their old levels and judge a still qualifying window signal again on the next evaluation. Kindling shows the latest window, decisions, review cost, standing issues and comparisons in `kindling status`. seter includes them in the [washup table](releases.md#the-record), even if that worker returns no findings.

### Why both signals

| Alternative | What it misses |
| --- | --- |
| The pull request alone | A field, its example and its manual can move together in every change without sharing one replacement. |
| Only the washup record | Its release and time windows vary in size and overlap. It would decide the same cause again, and Kindling has no washup. |
| Ask the Planner | It sees intended callers before the actual edits, retries and spend exist. Some changes have no plan. |
| An author rule and a target check | A target can enforce a known invariant. It cannot infer the next useful boundary from a file count, and rejecting legitimate wide changes penalises the very corrections sought. |
| A scheduled repository audit | katl's [duplicate evidence](#evidence) supports looking when a change or bug exposes another owner. It says nothing about the price of repeatedly changing a single owner. The sequence of actual edits supplies evidence a scan of today's tree lacks. Only measured crossings buy judgment. |

## Agent boundary

Agents work inside their worktree and return a structured result; the runner and control plane carry out every side effect from it. Agents hold no credential that acts on the target repository or the control plane and no command that reaches either, so a confused agent cannot push, label or merge. What an attempt may reach otherwise is in [Equipped attempts](#equipped-attempts).

**What an agent can call.** A few runner commands on `PATH`, documented in the role instructions, and the tracker tools. Plain commands work on every harness and add nothing to each request's prefix; the tracker tools are an MCP server instead because they are served from outside the sandbox and need typed queries ([Tracker context](#tracker-context)).

- The focused check: the target repository's focused compile and test run with quiet, capped output, in the agent's own sandbox, named in the brief ([The inner loop](#the-inner-loop), [target-repository.md](target-repository.md#the-focused-check)).
- The tracker tools ([Tracker context](#tracker-context)): issues, pull requests, plans and earlier reports.
- Stop and ask: the agent ends the attempt with `needs_decision` and its question. The control plane batches the ask, and the runner resumes the same session with the answer. [issues.md](issues.md#why-an-attempt-stops) replaces the question with a typed need.

**Where the mechanical work goes.** The one-command ship estimate alone was about 12% of spend.

| Task | Today | Moves to |
| --- | --- | --- |
| Branch and worktree setup | Agent | Runner, on lease |
| Commit | Agent | Runner, with the message from the result |
| Push, force-push with lease | Agent | Runner, to the lease's attempt ref with a runner App token; the control plane moves the branch ([runner.md](runner.md#pushes-and-fencing)) |
| Clean rebase | Agent | Runner; a conflict becomes a short rebase job |
| Checks, gates, journeys | Agent | Runner, through the target's configured commands, with compact reports ([target-repository.md](target-repository.md#operations)) |
| Open or update the PR | Agent | Control plane, from the result; the agent writes only the summary |
| Evidence and gate results on the PR | Agent | Runner gathers, control plane posts |
| Review findings | Reviewer | Control plane posts the reviewer's JSON |
| Follow-up issues | Agent, through `scripts/katl-issue` | Control plane, from the result, through intake ([issues.md](issues.md#filing-an-issue)) |
| Labels, enqueue, auto-merge, stacks | Agent with `katl-queue` | Merge controller, which enqueues a checked head directly and keeps no state labels or stacks ([control-plane.md](control-plane.md#the-merge-controller)) |
| Watching CI and the queue | Agent, waiting | Control plane |
| Worktree and VM clean-up | Agent with trusted scripts | Runner |
| Checkpoints and status reports | Agent | Gone; the event log replaces them |

Agents keep reading and writing code and tests, finding causes, judging reviews and failures, answering decisions, and the text that needs judgment (commit messages, PR summaries, follow-up wording), all as result fields.

**Batched asks.** The control plane collects asks of one kind (admission checks, failure classification, triage, stack re-checks) for the window and up to the count of [control-plane.md](control-plane.md#the-batch-window), then sends one call and gets one answer per item. Only asks that share context are batched, so items cannot sway each other. P0s, release blockers, anything an attempt is waiting on and the asks a release in flight waits on skip the batch. An unusable answer re-asks only its item.

## Untrusted text

Text crosses the agent boundary in both directions. `katl-dev/katl` is public (this repository is private), so anyone with a GitHub account can write an issue, a comment or a pull request that a brief could carry to a model. A result carries text back, and the runner and control plane turn it into commit messages, PR summaries, reviews and follow-up issues under the App's name.

Two rules cover the two directions, and neither relies on the other. Inbound, a model reads only text that a trusted account wrote or vouched for. Outbound, every result is treated as hostile, because admitted text, repository content and the model itself can still be wrong.

| Considered | Outcome |
| --- | --- |
| Admit all text and tell the model to treat it as data | Rejected. It enforces a boundary with instructions, which principle 3 rules out. |
| A quarantined role that reads unadmitted text, has no worktree and returns only values from fixed sets | Sound, and not needed: no step of the design requires a model to read an outsider's text. It is the way to triage outside issues without the maintainer reading each one first; its fixed-set answers could sort and prioritise an issue but never admit its text. [releases.md](releases.md#outside-issues) decides not to build it: an outside issue waits for the maintainer's label. |
| Post model text only inside code blocks | It disables everything GitHub interprets without a list of what to disable, but reviews and plans become hard for the maintainer to read. Kept as the fallback for a single field. |
| Admission by authorship, and typed result fields | Chosen, as described below. |

### What a model may read

A **trusted account** is the App or an account on the maintainer's list. The list is part of the control plane's deployment configuration and not of the target repository, so no change an agent writes can widen it. Accounts are compared by ID, because a login can be renamed and then registered by someone else.

Text is **admitted** by the rule for its kind, and only admitted text reaches a model:

| Text | Admitted when |
| --- | --- |
| Issue title and body | A trusted account authored the issue and last wrote each field, or an account on the maintainer's list applied the readiness label, `work.ready_label`, after both fields were last written, or the title and body satisfy the recorded triage rewrite rule below. A label the App applied never vouches. |
| Comment, review comment or review body | A trusted account authored it and last wrote it |
| Pull request title and body | The App opened the pull request for a WorkItem and the text matches the control plane's recorded text |
| Diff, check report, CI log and journey evidence of a head | A runner pushed the head's commit under a lease, which the store's record of a push with the commit's hash establishes ([runner.md](runner.md#pushes-and-fencing)), or the store holds a move of the pull request's branch to that commit by the App or an account on the maintainer's list, recorded from GitHub's repository activity ([Head attribution](#head-attribution)) |
| Repository content on the default branch | Always: it was merged through review |
| Label and milestone names, branch names, logins, titles of other issues | Never as text. A brief refers to an object by number or by a name the configuration gives it. |

Admission is computed from GitHub and the store on every reconcile and never stored as a decision, so an outsider's edit withdraws it. When the author, editor or time needed by the applicable rule cannot be established, the text is not admitted.

**An author's identity persists through another account's edit.** GitHub grants issue and comment editing through repository roles and App permissions independently of the deployment's trusted-account list. Check the last writer as well as the author, and let a maintainer's readiness label vouch only for the title and body as they stood when the maintainer applied it. [GitHub repository roles](https://docs.github.com/en/organizations/managing-user-access-to-your-organizations-repositories/managing-repository-roles/repository-roles-for-an-organization).

GitHub GraphQL records the issue title's last edit in the latest `RenamedTitleEvent` in `Issue.timelineItems`. Its `actor` identifies the editor and `createdAt` dates the edit. For the issue body, use `Issue.editor` and `Issue.lastEditedAt`. Compare both field timestamps with the current readiness label's `LabeledEvent.createdAt` and require the label event to be strictly later. For an issue comment, `IssueComment.editor` and `IssueComment.lastEditedAt` give the last edit independently of its author. `PullRequestReview` and `PullRequestReviewComment` expose the same fields. `userContentEdits` records the body edit history of both the issue and the issue comment, newest first. Use `author` and `createdAt` for text with no edit and compare stable account IDs from the `User` or `Bot` actor. `Issue.updatedAt` can also advance when a comment is posted. [Human and App edits in queue-lab](https://github.com/katl-dev/queue-lab/issues/89).

This admission is a precondition for the Scope controller's own, which orders ready issues and applies the release rule after a cut. An issue whose title and body are not admitted never becomes a WorkItem, and no role reads it, including the Groomer and Decision. When an outsider edits a vouched issue, its WorkItem starts no further attempt until the maintainer applies the label again. The orchestrator never reviews or works on a pull request it did not open. Text withheld from a brief is counted in the event log, so the maintainer can see that an agent did not read a comment.

**Recorded triage rewrites.** The same readiness application can continue to vouch through an uninterrupted chain of verified App body edits that carry out checked `change` or `redo` decisions. This lets planning resume automatically on a vouched issue whose author is outside the trusted accounts. The label actor must still be authorised, the application must have been strictly later than the original title and body revisions, and the title must still be at that original revision. The current body must match the last verified App edit's revision and exact output. An unrelated edit breaks the chain even if the text is restored. Removal or reapplication of the label, missing evidence or an ambiguous edit also break this route. The ordinary routes still apply, including a new qualifying human application for the current text. A prospective split leaves the source body untouched.

Before each rewrite, freshly read the open source and recheck admission and the exact input revisions, including for trusted authors. Record the WorkItem, decision, step, input revisions and text, supporting label application when applicable, and intended output before writing. Build that output from the admitted input, the checked replacement and the prescribed metadata transformations. Read back the exact output and verify that the App's edit immediately follows the expected body revision. On recovery compare the recorded intent with the observed edit before repeating the write. Each admission evaluation checks the evidence in the store against GitHub's revision and label event identities.

The rule does not put the maintainer in the loop for work the orchestrator raises itself. A follow-up, a journey failure filed as an issue or an issue planned for the next release is written by the App, so it is admitted as it stands, and the Groomer can triage it and label it ready without anyone vouching. What bounds that loop is not approval but the list caps on a result, intake's duplicate check before an issue is filed ([issues.md](issues.md#filing-an-issue)), the Budget controller's caps ([budget.md](budget.md)) and the per-release caps on found work ([releases.md](releases.md#bounds)). The maintainer's label is needed only for an outsider's issue, which is the one kind of text nobody accountable wrote; until it is vouched for, the orchestrator shows it as waiting and otherwise leaves it alone.

The rule has no exemption for a cheap or read-only role, because of what it guarantees: since no model reads unadmitted text, everything the App posts derives from admitted text, and can itself be admitted without tracking where it came from. One role that read an outsider's comment would make every later brief that quotes its result untrusted.

The control plane owns the rule and applies it once, where it builds the brief and the context that travels with the lease. The tracker tools apply the same rule to what they return, so no reference an agent passes reaches text the rule withheld. What the App posted, such as a plan or a review, reaches a brief from the store's records, never from the comment's raw body, so a model does not see a marker.

**What the rule covers.** It governs what the orchestrator hands a model: the brief, and the context that travels with the lease. It does not govern what an agent reads while working. A role that writes a change has the network and its harness's web tools ([Equipped attempts](#equipped-attempts)), so it can read a web page, a dependency's source and, on a public repository, an issue comment that was withheld from its brief. The guarantee two paragraphs up therefore holds only in a narrower form: what a *judging* role reads is admitted text and the repository, since those roles are launched with the web tools off (they keep the network their harness needs, so one steered into fetching a page by shell is not stopped; [runner.md](runner.md#judging-roles)), and what an authoring role returns is no longer known to derive from admitted text alone. What bounds an authoring role's output is the outbound rule below, the offline checks and, for ordinary code delivery, review by a role that read no web page. [Nits](#nits) after approval rely on the file bound and checks alone. The agent layer still launches every attempt with the provider-side web tools disabled unless the role's template asks for them, because the provider runs them behind the model API where nothing on the runner sees them.

### Head attribution

Status: proposal

**Requirement.** A head's diff, check reports, CI logs and journey evidence reach a model only when a runner under a lease or a trusted account is accountable for the head. No lag in GitHub's records, missed observation or lost webhook delivery may admit a head whose commit no runner pushed under a lease and no trusted account chose.

**What is attributed is the commit.** A head's admission vouches for its commit, not for the latest move of its branch. A commit's hash names its tree and history, so its diff against an admitted base is the same text whoever moved the branch there and however often. The runner case already works this way: a runner's recorded push admits its commit even after the maintainer moves the branch away and back. GitHub's record is read the same way, as evidence that a trusted account once chose that commit as the branch's head.

**The record.** GitHub's REST `GET /repos/{owner}/{repo}/activity`, filtered to the exact ref, gives each entry's `id`, `actor.id`, `ref`, `before`, `after` and `activity_type`. A normal push and a fast-forward REST ref update are both `push`, a forced rewind is `force_push`, and initial creation is `branch_creation`. Human and App writes can move the same ref to the same SHA. [App ref updates in queue-lab](https://github.com/katl-dev/queue-lab/actions/runs/48359397108).

When a reconcile finds a head of a WorkItem's pull request that the store does not already admit, the control plane reads the activity for that pull request's branch. It records each `push`, `force_push` and `branch_creation` entry in the store with its ref, `after` and actor ID. Entries are keyed by GitHub's `id`, so a repeat read records nothing new. Other types are not recorded, because GitHub and not the actor chose their content. A `pr_merge` or `merge_queue_merge` lands on a branch whose content is admitted anyway, and a `branch_deletion` names no commit.

A head is admitted by this case when the store holds an entry for its branch whose `after` is the head's commit and whose actor is the App or an account on the maintainer's list as the list stands at that reconcile. Removing an account from the list therefore withdraws what its entries admitted. An entry is an observation of GitHub, like a recorded push, and admission is still computed from it on every reconcile. A commit cannot be edited, so no later write withdraws an entry. A push webhook only requeues the item and is not a second record, so attribution has one owner.

**Why order and completeness do not matter.** The rule never asks which entry is the latest and never needs to have seen every move:

- *A stale response.* A lagging response can omit moves but cannot invent one, so every entry it returns is a move that happened. A trusted entry that names the head's commit records a trusted account choosing that commit, which is all the rule asks. Take a trusted account that moves the ref to A, then an untrusted account that moves it to B and back to A. Admitting A credits the trusted account with what it did, which was to choose A, and A's diff is that same text. The move back to A adds no text, and B is admitted only if a trusted entry names B. A response too stale to show the trusted move to the head leaves the head unadmitted until a later read shows it.
- *A missed poll or a lost delivery.* Neither is an input. The rule matches no `before` against heads the control plane saw and chains no deliveries, so a move that nothing observed cannot fill a gap.
- *An untrusted move.* An entry whose actor is not trusted admits nothing. The commit it names is admitted only by a trusted entry that names it or by a runner's recorded push of it.

**When attribution cannot be established.** Admission needs no freshness, and without attribution it fails closed. That happens when the activity read fails, when the trusted move is not yet in the response, or when the entry left GitHub's retention before the control plane recorded it. The head's text is then not admitted. The roles that would read it wait for that head, and the item shows as waiting on head attribution in `seter status`. The maintainer can unblock it by pushing a new commit to the branch, which GitHub records as a new move. A runner's pushes never wait on this, because the store's record of the push admits them.

**What a run adds.** A check report or CI log is admitted as the output of runs on the admitted commit, and attributing the latest move would attest nothing more about it. Which account may write a check run on a commit depends on the Apps installed on the target, not on the pusher. A run can also read something the commit does not hold, such as a cache that an earlier push to the same branch saved. A trusted latest move does not rule that out either, because it can follow an untrusted push.

| Considered | Outcome |
| --- | --- |
| The latest activity entry for the ref, with its `after` checked against the head | Rejected. A response that lags behind a move away from the head and back names an earlier mover. GitHub does not document the endpoint's freshness, and no experiment can establish it ([spike 65](../spikes/65-github-editors-pushers-merge-text.md#not-established)). |
| Chain each entry's `before` to the heads the control plane observed | Rejected. Polling can miss a move away and back, so the chain needs evidence that no move went unseen, and polling cannot give that. |
| Chain push webhooks (`sender`, `before`, `after`) from the App's receiver | Rejected. If both deliveries of a move away and back are lost, the rest still chain, so this needs proof that no delivery was lost. |
| Admit only heads that a runner pushed under a lease | Sound, but a head the maintainer pushed would never be admitted, and the reviews and fix rounds that must read it ([roles.md](roles.md#independence)) could not run. |
| Attribute the commit from any recorded trusted move of the branch to it | Chosen, as described above. |

### What a result may cause

A result field is data of a declared type, and a role's result is declared in its template by these types alone ([roles.md](roles.md#the-format)). Each type has one constructor, which validates, and the GitHub client and the commit writer accept only values it produced, so no path carries a raw string from a result to GitHub or to git. The runner constructs the values when the attempt ends, so that an invalid result gets the agent layer's one repair turn while the session is still open. The control plane constructs them again from the reported JSON, because it is the one that posts. A value that is too long or has the wrong form is invalid and is never truncated.

| Type | Valid when | Rendered as |
| --- | --- | --- |
| Choice | It is one of the values the schema lists | The orchestrator's own wording, or a label the target configuration names |
| Issue reference | It is the number of an issue or pull request in the target repository | `#N`, written by the orchestrator |
| Location | The path is relative, clean and present in the head's tree, and the line is in the file | An inline review comment where the line is in the diff, otherwise code text in the body |
| Line | One line of at most 120 characters, with no control characters | Neutralised Markdown |
| Edit line | One source line of at most 4,000 Unicode code points, including indentation. The only control character allowed is horizontal tab | Verbatim in [nit edits](#nits) and briefs. For GitHub only, neutralised Markdown in a fenced code block |
| Prose | At most 4,000 characters, with no control characters but newline and tab | Neutralised Markdown under a heading the orchestrator writes, or a literal fenced block for [public commands](roles.md#the-operator-workflow) |
| File | Its name is one the role template declares ([roles.md](roles.md#results-and-files)), and it is Prose of at most 30,000 characters that holds text other than whitespace | As Prose |
| Commit message | A subject of at most 72 characters and a body of at most 4,000, holding none of what the paragraph below refuses | Plain text, wrapped by the runner, then the runner's own trailer paragraph |

The sizes are starting values in the schemas. A list has a maximum length in its schema, starting at 30 findings and 5 follow-ups for one result. A review's follow-ups are findings, so they have no list of their own and share the 30. The File cap leaves room for the orchestrator's heading and marker inside GitHub's limit of 65,536 characters for a body.

**Neutralised Markdown** is the result's text rewritten so that GitHub renders it and acts on none of it:

- A mention of a user or team is broken, so nobody is notified.
- A closing keyword followed by a reference is broken, so a merge closes only the issue the orchestrator names.
- `<!--` is escaped, so the text can neither hide content from the maintainer nor imitate a marker. How a marker is encoded and where it is trusted belongs to [control-plane.md](control-plane.md#repeated-github-writes).
- A reference to another repository in the form `owner/repo#N` is broken, so the text leaves no backlink there.

References within the target repository, links and images are left as written, because a review or a plan needs them. A link to an issue in another repository therefore still leaves a backlink there; a list of URL forms to break could not be kept complete, and a field that must rule this out is posted as a code block, fenced by more backticks than its text contains.

**The commit message constructor refuses text that would need rewriting**, because inserted characters would persist in the default branch's history. It refuses mentions, closing keywords followed by a reference, other-repository references, HTML comment openers, CI-skip directives and trailers. It scans the whole supplied subject and body for `Co-authored-by` and `skip-checks`. GitHub credited a terminal `Co-authored-by` line attached to a prose paragraph even though `git interpret-trailers --parse` returned no trailers. In the tested `skip-checks` cases, Actions ran for a line embedded in the prose or separated by one blank line, and skipped the workflow for a final trailer preceded by two blank lines. `[skip ci]` in the subject also suppressed Actions. The runner still checks with `git interpret-trailers --parse` that the finished message contains exactly the trailers it appended. [Co-author fixture in queue-lab](https://github.com/katl-dev/queue-lab/commit/81a4169a1479), [pull request workflow control](https://github.com/katl-dev/queue-lab/pull/101).

**Delivery validates the text it submits for squash.** A direct REST squash can override GitHub's defaults with `commit_title` and `commit_message`, including an explicitly empty body. Without those fields the repository settings can use PR text, the source commits or a blank body. A merge commit can also take its text from the PR while preserving the source commits, and a rebase merge preserves the source commit messages. Delivery uses squash. [Direct merge fixtures in queue-lab](https://github.com/katl-dev/queue-lab/pull/90).

GitHub's native queue has no message fields in `enqueuePullRequest`. With the target's squash settings `PR_TITLE` and `PR_BODY`, the queue uses the PR title with the PR number and copies the PR body. GitHub can also append attribution from the source commits. The control plane validates the rendered PR title and body as commit-message input before it publishes them. It uses the input as written and refuses model text that would need neutralisation, including within the rendered summary and risks. Code supplies the issue reference, the write marker and any target-owned trailers separately. The native queue may carry that code-owned metadata into history. On the direct path the control plane supplies the validated message explicitly with `sha` set to the reviewed head. On the queue path it checks the target's merge settings and reads the PR text back before enqueueing with `expectedHeadOid` set to the reviewed head. A correction to the text while queued requires removing the existing entry and enqueueing again. [Native squash on queue-lab's default branch](https://github.com/katl-dev/queue-lab/pull/84).

The posted fields, by the role that returns them:

| Field | From | Type | Goes to |
| --- | --- | --- | --- |
| Commit subject and body | Implementers, Debugger | Commit message | The commit, written by the runner. The subject is also the pull request's title. |
| Summary | Implementers | Prose | The pull request's body, above the issue reference the control plane writes. The rendered body must pass commit-message validation |
| Open risks | Implementers | List of Line | The pull request's body, under the same validation as the summary |
| [Decisions and owners](roles.md#decisions-and-owners) | Planner and code authors | Bounded Lines, paths and literal searches | Plan, review evidence and verified repair tasks |
| Decisions repeated at several sites | Implementers | [Decision and sites](#repeated-edits-on-a-head) | Checked evidence for architectural review, kept with the attempt |
| Question, with `needs_decision` | Any role | Prose | The Decision or Approval on GitHub, and the notification |
| Hand-back | Debugger | File | The next attempt's brief. Not posted. An implementer's is the handover below. |
| Plan | Planner | File, with a Choice of planned or mechanical per step | A comment on the issue |
| [Planned paths](roles.md#planned-paths) | Planner | `paths`, a list of Lines on `plan`, null otherwise | Stored with the plan for [delivery placement](control-plane.md#the-work-order) and Prepare. Only the plan text goes in the comment. |
| Intended operator workflow | Task drafter, Planner or author | Shared [workflow group](roles.md#the-operator-workflow) | The issue and a pull request comment, separately from journey evidence |
| Verdict | Re-checker, Journey judge; for the reviewers, code derives it from the findings' dispositions ([Review convergence](#review-convergence)) | Choice | The review's body and the head's review check ([control-plane.md](control-plane.md#reviews-and-plans)), or the controller's next step |
| Review summary | Reviewers | Prose | The review's body |
| Finding | Reviewers | The fields of [What the finder reports](#what-the-finder-reports) | An inline comment or the review's body, with the disposition code gave it |
| Verification of each finding | Checker | Choices, Locations and Lines ([The checker](#the-checker)) | Not posted as returned: code uses it to dispose of the findings, and the review's body lists the findings that did not hold, with the checker's reason |
| Follow-up or planned issue | Reviewers, Implementers, Investigator, Groomer, Release planner | Line for the title, Prose for the body, Issue references for what blocks it; for a task from any of them but the Groomer, a Choice of `plan` or `direct` with a Line of reason for `direct` | A new issue from the App, which the Groomer triages like any other, labelled `no-plan` when `direct` ([Which issues are planned](#which-issues-are-planned)) |
| Handover: tried, state, concluded, suggestion | Any authoring role | Prose, Prose, Prose and Choice | The next attempt's brief and the triager's. Not posted. |
| Candidate: ranges, what each does and is used for, callers, differences | Scout | Locations and Lines; code cuts the excerpts | The architecture reviewer's brief. Not posted as text; the ranges are kept with the attempt |
| Instance of a similar or duplicate way | Architecture reviewer | The fields of [What it answers](#what-it-answers) | A comment on the pull request; optional fixes and surviving repairs through intake |
| Change spread on a head or across merges | Architecture reviewer | [Answers on the supplied evidence](#what-the-reviewer-decides) | A pull request comment or a row of the washup report, and a follow-up through intake for an uncovered `issue` |
| Cause, hypotheses ruled out | Debugger | Prose | A comment on the pull request |
| Issue update | Groomer | Prose, with a Choice of label | A comment or an edit from the App, and a label |
| Priority of found work | The role that drafts it; Groomer | Choice from the configured priorities without the top one | The filed issue's priority field ([issues.md](issues.md#priority), [releases.md](releases.md#found-work)) |
| Release plan: issues and reasons | Release planner | Issue references, each with a Line | The release issue's body, rendered by code, and each issue's milestone ([releases.md](releases.md#planning)) |
| Release summary | Release planner | Prose | The release issue's body, under a heading |
| Washup draft | Washup | Choice of kind, Line for the title, Prose for the body, Choice of priority, Issue references to at least two distinct items of evidence, and for a task a Choice of `plan` or `direct` with a Line of reason | A new issue from the App, filed as found work with its evidence under a heading code writes ([releases.md](releases.md#the-washup)) |
| Washup report | Washup | File | A comment on the release issue, or on the control issue for an interval washup, after the table code renders from the record |
| Correction | Release-notes check | Prose, with an optional Location | One release blocker issue from the App ([releases.md](releases.md#the-release-notes-check)) |
| Answer and reason | Decision | Choice and Line | The Decision's comment |

Two things the roles table lists as returned are not result fields. The pull request number and the gates run are facts the orchestrator holds, and the runner collects journey evidence from the declared output folder, so a result never supplies a number the control plane acts on or a path the runner opens. A release's version, milestone and due date are computed by code, never returned.

Automation in the target repository that acts on the text of a comment or a commit message would act on a result's text too, since only GitHub's own interpretations are neutralised here. The target-repository contract ([target-repository.md](target-repository.md#workflows-and-the-apps-text)) therefore requires that no workflow, App or bot on the target repository gives authority to text the App posts.

## Review convergence

**Proposed.** A correctness review separates finding from deciding. The reviewer, as the **finder**, reports what it finds as facts and sets no severity. A **checker** on a cheap profile verifies those facts against the code. Code decides each finding's disposition, `block`, `follow-up` or `nit`, from the verified facts by the rule below, and derives the review's verdict from the dispositions. The risky-change reviewer is a finder in the same way, on its own profile list ([roles.md](roles.md#profiles)).

**Why.** When the reviewer set each finding's severity, the control loop followed a threshold that was the model's own, and the two families' thresholds differ widely on the same evidence. As kindling's risky-change reviewer, `codex/astra/high` converged in 16 of 29 review sequences, and eight issues became Action needed when each round blocked on a more remote case (#539, #532, #529, #527, #513, #485, #505, #299). `claude/fable/medium` converged in 33 of 33. Replayed on astra's later-round briefs, it saw the same cases and approved them. On [#378](https://github.com/katl-dev/orchestrator/pull/378) both models saw a regex that breaks markdown links whose fragment starts with a digit, and Fable called it a nit, so it was never filed and is still on main. Both families find much the same problems. Each sets a different severity on them, and nothing checks that judgment. Facts can be checked, and a rule in code applies one threshold whichever family finds.

The first rejecting review in a plan cycle counts toward `work.review_rounds`. Each later rejection counts only if, since the previous rejection, an author attempt has delivered a head or answered the findings on an unchanged head.

A kept pull request starts a fresh review cycle after the author delivers the replacement plan. Review and merge readiness identify the plan as well as the head or author, so even an unchanged head needs a full review under the new plan. A rebase can carry forward an approval in force for that plan.

### What the plan can require

The plan chooses how to deliver the work and can narrow it by explicit deferral. To check a test or guarantee it adds, remove the plan sentence and ask what would still go wrong. Name the outcome required by the admitted issue, an applicable design or the target's guidance, and show why the case defeats it. Apply recorded requirement decisions first. A test can be the first place anyone names the input that breaks a required outcome. The outcome is what binds. A new timing boundary, extra recovery promise or preferred implementation whose omission leaves the outcome intact has only the plan behind it.

Check actual defects independently. A broken caller, loss of data in normal use or acceptance of unsafe external input can stand on the code and its effects alone. A repair made to satisfy an extra promise can itself introduce such a defect. Separate the two claims. Neither a test written for the promise nor a previous review repeating it supplies independent authority.

For each proposed failure case the Planner names the required outcome it tests. There is no separate plan check. It would charge every planned delivery before there is a diff to show which promises matter. The existing finder and checker both see the plan and the actual failure. They report its [basis](roles.md#the-reviews-checker) independently so code can enforce the distinction even for a misclassified trigger. A mistaken reading shared by both can still block.

### What the finder reports

The finder answers four questions about the change:

1. Does it do what the Done-when requires, appropriately and in a technically valid way?
2. Does it introduce a defect?
3. Does it break an edge case other code relies on, or change an assumption callers make about the changed code? When the scout ran, its report of callers ([The scout](#the-scout)) is in the finder's brief and feeds this question.
4. Does it break a repository rule?

Each finding is a set of typed fields ([What a result may cause](#what-a-result-may-cause)):

| Field | Type | Says |
| --- | --- | --- |
| Question | Choice: `done_when`, `defect`, `contract`, `rule`, `structure` | Which of the four questions it answers; `structure` is a duplication the architectural review missed ([How it fits the other reviews](#how-it-fits-the-other-reviews)) |
| At | Location | Where it is, in the head |
| Origin | Choice: `change`, `main` | Whether the change wrote that code or main already behaves this way |
| Basis | Choice: `issue`, `design`, `guidance`, `behaviour`, `plan_only` | What establishes the failure without the plan, or that only the plan requires the outcome |
| Trigger | Choice: `ordinary`, `untrusted`, `operator`, `coinciding`, `none` | What sets it off, as defined below |
| Consequence | Choice: `wrong_result`, `crash_or_hang`, `data_loss`, `unsafe_repeat`, `spurious_refusal`, `weak_test`, `diagnostics`, `cosmetic`, `other` | The kind of harm |
| Effect | Prose | The consequence concretely: what a user, an operator or a caller sees |
| On main | Prose | What main does in the same situation |
| Elsewhere | Zero to ten Locations | The other sites on main where the same defect occurs, when this instance is one case of a wider failure |
| Evidence | Prose | The input or sequence of events, the code path, and for `done_when` the criterion it fails |
| Edit | Null or, for `cosmetic` only, a nonempty list of line edits, each with `at` (Location), `text` (nullable Edit line) and `replace` (list of Edit lines) | A suggested repair when easy to give in full ([Nits](#nits)) |
| Title and Done-when | Line and Line | What the issue would say if the finding were filed as a follow-up |
| Workflow | Nullable [workflow](roles.md#the-operator-workflow) | The public route that follow-up would deliver |
| Carries | Line, in a later round | The number of the earlier finding this one repeats |

**The triggers** are defined so that the same case gets the same value whichever product the code belongs to:

- `ordinary`: the use the changed code exists for. It includes failures and interruptions the admitted issue, an applicable design or the target's guidance requires the product to handle, even when only the plan spells out the example. For katl's update and repartitioning code, power lost part way is ordinary because surviving it is required.
- `untrusted`: input from outside the trust boundary, such as a pull request's text, a model's result, a network peer, or what the product reads from a disk it did not write.
- `operator`: input the operator of a deployment writes and corrects on seeing it fail, such as the configuration seter or a target's tooling reads at start. Input that a product exists to accept from its users, such as katl's machine configuration, is `ordinary` or `untrusted`, not `operator`.
- `coinciding`: two or more independent events, each handled on its own, whose coincidence fails, and which no requirement names. A race with the maintainer is one, and so is a failure that needs two independent faults.
- `none`: nothing in the head reaches the code, or reaching it takes a deliberate conversion or misuse.

**The finder's scope** is the change, not the repository. It excludes three things:

- Duplication, which is the architectural review's. A missed duplicate is a `structure` finding, which never blocks.
- Anything the plan in force explicitly defers. The Done-when is judged as the plan narrows it.
- Code with no caller yet. Its trigger is `none`, so it can only be a follow-up.

A problem main already has that causes no failure in the changed behaviour, and does not put the Done-when at risk, is reported with origin `main` and becomes a follow-up. A finder that cannot judge without a decision the issue and the designs do not make says so in an optional Prose field, Open decision, beside its findings.

### The checker

A **checker** verifies the finder's facts in a separate bounded attempt on a cheap profile, from another family than the head's author ([roles.md](roles.md#the-reviews-checker)). Its brief is the issue, the plan in force, the diff, the numbered findings, the author's follow-ups in force with their keys and, in a later round, the earlier review's verified findings. For each finding that could become a follow-up, its draft from the finder's facts goes through intake's strong-match search. The brief lists the strongest open matches for each finding as space permits, giving each issue's number, title and first paragraph once. Match summaries and citations share a bounded part of the lease, and both are omitted if adding them would leave too little room for the rest of the lease. Any remaining follow-up draft still goes through intake on filing. It reads the head read-only, has no web tools and runs nothing.

For each finding it returns one entry: whether the finding holds, with a Line of reason; the verified Origin, Basis, Trigger and Consequence; the Elsewhere sites it confirmed, a subset of the finder's; optionally what the finding duplicates, as the number of a lower-numbered finding in this review, the key of an author's follow-up in force, or an open issue listed for this finding cited as `#` followed by its number; and optionally a group key shared by follow-ups that one change would fix. It does not set a disposition, and its result has no field for a new finding, so it cannot add one. Code refuses a result that lacks an entry for some finding, names a finding that does not exist, confirms a site the finder did not list, or cites a duplicate outside those choices, and the agent layer's one repair turn follows. A second refusal fails the attempt, and the next pass runs the checker again on the same findings.

A finding that does not hold is dropped and listed, with the checker's reason, in the review's body. A real sequence whose undesired outcome only the plan forbids can hold with Basis `plan_only`. For every finding that holds, code uses the checker's values, including Basis, wherever they differ from the finder's.

For a grouped task the checker also supplies the [group's workflow](roles.md#the-operator-workflow). This describes the combined fix and has no part in deciding the findings' dispositions.

The independence rule of [roles.md](roles.md#independence) covers the finder and the checker alike, because the checker's verification decides whether the change merges.

### The disposition

Code decides each verified finding's disposition by these rules, in order; the first that applies decides:

0. A `structure` finding is handed to the architectural review, which runs the scout once more ([How it fits the other reviews](#how-it-fits-the-other-reviews)). It never blocks.
1. Consequence `cosmetic` is a nit, with or without an Edit.
2. A failure whose Elsewhere sites the checker confirmed is an **architecture follow-up**, not a defect of this change. It is filed for the architectural review, one issue per wider failure, naming every site ([Failures found elsewhere](#failures-found-elsewhere)).
3. Basis `plan_only` or trigger `operator` or `coinciding` is a follow-up, whatever question the finding answers.
4. Consequence `weak_test` or `diagnostics` is a follow-up.
5. Origin `main` is a follow-up, unless its question is `done_when`.
6. Question `done_when` or `rule` blocks.
7. Consequence `wrong_result`, `crash_or_hang`, `data_loss`, `unsafe_repeat` or `spurious_refusal`, with origin `change` and trigger `ordinary` or `untrusted`, blocks.
8. Everything else is a follow-up.

Basis and trigger are checked before rules 6 and 7, so a remote case reported as a Done-when gap is still a follow-up, and code with no caller, trigger `none`, can reach only rule 8. The rule is a pure function of the verified fields, so it gives one answer whichever family found the case.

**The verdict** follows from the dispositions: `approve` when nothing blocks, `changes` when something does, and `design` when something blocks and the finder returned an Open decision. An Open decision beside an approval is filed as a `design` follow-up. `design`, or a configured number of reviews that block, leads to triage, which can require a replacement plan.

**How the rule falls on the cases behind it.** In an experiment on six pull requests, `codex/astra/high` ran as a facts-only finder and a low-effort checker from the other family confirmed all 52 findings and corrected Origin, Trigger or Consequence on 10. The rule then disposes of the cases above as follows:

| Case | Verified facts | Disposition |
| --- | --- | --- |
| #378's regex that mangles markdown links whose fragment starts with a digit | Origin `change`, trigger `untrusted`, `wrong_result` | Blocks, rule 7 |
| #378's refusal of a commit subject such as `Fix C#8 formatting` | Origin `change`, trigger `ordinary`, `spurious_refusal` | Blocks, rule 7 |
| #544's Greek final sigma in a case-folded label key | Trigger `operator` | Follow-up, rule 3 |
| #526's decode order on a rejected configuration | Trigger `operator` | Follow-up, rule 3 |
| #546's race between a probe and a sync | Trigger `coinciding` | Follow-up, rule 3 |
| #513's and #485's case-insensitive TOML keys | Elsewhere confirmed in every table's decoder | Architecture follow-up, rule 2; it became [#566](https://github.com/katl-dev/orchestrator/issues/566) |

**Replay on planned changes.** Hold the reviewed heads fixed. In [#1397's plan](https://github.com/katl-dev/orchestrator/issues/1397), test 2 combines two promises. Risk must win when choosing the job. Guaranteeing that a later label beats a runner taking an already queued job adds a second decision at grant. The original first-dispatch and retry criteria did not require it. The revised issue makes that boundary explicit.

| Review of [#1682](https://github.com/katl-dev/orchestrator/pull/1682) | Rule 3, `plan_only` and `coinciding` | Independent blocks and verdict |
| --- | --- | --- |
| First | Taking old demand while the next pass replaces it, even after recording ToPlan | **Changes.** Ignoring risk already read for a fresh dispatch fails the issue. Test 6 exposes obsolete commands alongside the corrected route in a fresh brief, defeating the current workflow. Optional proposals can prevent a lease. |
| Second | Taking old demand during the refresh | **Changes.** Test 3's debugger after two failed Planners exposes a dispatch loop. Ignoring the user-facing mark at dispatch breaks validation. Proposals can still prevent a lease. |
| Third | Taking old demand after the webhook but before reconciliation | **Changes.** The partial refresh can dispatch on a known closed or held issue. That regression on changed lines blocks even though the fix was prompted by the race. The other follow-ups and nit stay nonblocking. |

Letting any plan example establish ordinary use keeps the race blocking three times. Discounting every finding that cites a plan loses tests 3 and 6. Likewise on [#821](https://github.com/katl-dev/orchestrator/pull/821), the plan's instruction to edit only the last sentence helped locate a change to the first. Losing the design's reset on maintainer release independently supports the rule finding and its open decision. A wording change alone would not. This replay predicts neither the fixes on a different path nor a saving of three reviews.

### Later rounds

Verify Basis afresh on every carry. A carried block verified as `plan_only` becomes a follow-up at once, even after two blocks or on added lines. The later-round cap can only reduce a disposition. Waiting for repetition would spend a fix round on the extra promise. The carry alone raises no Open decision, requests no fix and causes no triage. Preserve past verdicts and counts. Independent blocks still count and the usual limit still applies, including on the three recorded heads above.

A later round's finder gets the earlier review's verified findings, numbered, with their dispositions, and the diff since the head it judged. Each finding either carries an earlier finding by number or is new, and the checker verifies both kinds; an earlier finding the checker says no longer holds is resolved. Code applies the same rule to every finding, so a remote case on lines the fix added becomes a follow-up as it would in a first round, without any finding being overruled.

A round only shrinks what blocks. A finding that carries no earlier block, whether new or carrying an earlier follow-up, and lies on no line the head added since the earlier head, which code checks in GitHub's comparison when the earlier head is the merge base, regardless of the reviewer profile, is a follow-up even where the rule would block it, and the review's body says so: the first round had it to find, and the accepted cost is that a defect the first review missed ships and is handled as a bug. The same cap applies if the line is in the diff since the earlier head but outside the head's own diff from its merge base with the default branch, and the checker verified its origin as `main`. The defect is already on main, and blocking the pull request does not remove it. A would-be block with verified origin `change` on an added line still blocks unless the move rule below applies. An incomplete patch or a missing path in a truncated comparison is unreadable. When the merge base differs from the earlier head, code compares the two commit trees. An unchanged path in a complete tree comparison has no added lines. A path that differs or a truncated tree comparison is unreadable. An unreadable diff leaves the disposition unchanged. A result whose `carries` names no earlier finding is refused and gets the one repair turn.

Kindling also caps a would-be block on an added line when it carries an earlier capped follow-up whose code moved and the checker verifies the same failure. Both diffs must be readable. Code compares paths and uses Git's line comparison to establish that the earlier cited line no longer survives at its path. It reads that file at the revision the review originally cited, even if the review was carried to a later head, and checks that the cited line exists there. The checker gets the earlier verified finding, its file and location, and the new location. It returns one comparison per candidate in `moved_failures`. `same` means the earlier head already failed this way for the same trigger, including a narrower remainder. `worse` means the failure is new, widened or has an additional trigger. `unclear` means the evidence cannot settle the comparison. Only `same` preserves the cap, and the posted review names the old location and the verification. A same-path edit, a surviving old line, unreadable move evidence or a carried block keeps an otherwise blocking finding blocking. A missing, repeated, unknown or invalid comparison gets the normal repair turn. A comparison cannot revive a refuted finding.

A kept pull request starts a fresh review cycle after the author delivers the replacement plan. Review and merge readiness identify the plan as well as the head or author, so even an unchanged head needs a full review under the new plan. Only that plan's blocking reviews count toward its round limit. A rebase can carry forward a review in force for that plan.

### Follow-ups and nits

A follow-up does not block: a review whose findings are follow-ups and nits approves. Each follow-up's issue is rendered by code from the verified facts with the finder's Title and Done-when, and at the end of the finder's turn code checks each finding's rendered draft with the intake checks, so a finding that could not be filed is refused and gets the repair turn above. A finding the checker marked as a duplicate shares its target's draft when that draft is in the filing batch, or uses the cited issue when it is still open on the first filing pass. If the target no longer covers the finding, the batch includes the finding as usual. Filing keeps the first pass's observation of cited issues for retries. Follow-ups that share a group key go into one issue when their criteria and sites fit. Review follow-ups have no cap of their own. Nits are never filed. Only the last review of the merged head is filed, so its finder returns again each earlier follow-up that still applies. They are filed when the pull request merges, by the step of [Follow-ups from authors](#follow-ups-from-authors), in one batch with the author's follow-ups; nothing is filed for a pull request that closes unmerged, and a head no review covers files only the author's.

The posted review says which findings will be filed together or separately on merge, and names the finding, author follow-up key or open issue that covers each duplicate. For an open issue it states the condition that the issue is still open when filing starts. A draft reserves every member's Done-when and sites before excerpting effects and evidence. If the criteria and sites of a group exceed the issue body limit, code splits the group in finding order into the fewest issues that fit, and shows the split in the review. If even one finding's sites exceed the available space, that finding gets its own issue with its Done-when intact and its sites excerpted.

### Measures

Code computes each finding's disposition twice: from the finder's facts and from the verified ones. For each finder profile the store records its findings, the checker's corrections of each of Origin, Basis, Trigger and Consequence, the findings that did not hold, and the blocks the checker overturned: findings that would have blocked on the finder's facts and do not on the verified ones. For each checker profile it records the same corrections as made. These are computed from the store by the pure functions of [budget.md](budget.md#measures).

**Rare failures and absolute requirements.** For a rare failure an operator step is a valid answer, and a requirement that forces heavy machinery is questioned before it is designed to. The role instructions of the designer, planner, reviewer and triager say so. The disposition rule bounds what blocks: a coincidence or race with the maintainer that no independent requirement covers is a follow-up, and the finder's and checker's templates carry the definitions of the triggers.

## Nits

**Proposed.** A nit is a cosmetic finding: unclear wording, a poor name or a missing comment. The finder says what is wrong and where even when it cannot write out the repair. The [checker](#the-checker) judges the harm independently of the suggestion. Changing a value, condition or test expectation is outside `cosmetic`. A missing or incomplete suggestion alone neither refutes the finding nor changes its Consequence. [Rule 1](#the-disposition) uses the verified Consequence, including corrections to or from `cosmetic`.

**Optional line edits.** Both the reviewer and the risky-change reviewer return the `edit` field on every finding. For a cosmetic finding, return `edit: null` or, when easy, suggest the entire edit, including each reference in a rename. All other findings require `edit: null`. If a line or list would exceed its limit, keep the finding with `edit: null`. A supplied list must contain at least one edit. In each, `at` names the file and line on the reviewed head, `text` quotes that line and `replace` gives the replacement lines in order. With a quote, `replace: []` deletes the line. With `text: null`, the replacements go after the named line. An empty string quotes a blank line and `replace: [""]` supplies one blank line.

The quote and each replacement are [Edit lines](#what-a-result-may-cause). Give the complete line with its own indentation and no line ending. The 4,000 Unicode code point cap includes whitespace. Only horizontal tab is allowed among control characters. In JSON, `"replace": ["\treturn itemCount"]` supplies one leading tab. Code keeps the decoded strings verbatim in results and briefs. It ignores surrounding whitespace only when comparing a quote with the named head line. A bad location, a mismatched quote or a malformed edit gets the usual repair turn naming the field, down to `findings[i].edit[j].text` or `findings[i].edit[j].replace[k]`. The finder can correct the suggestion or keep the cosmetic finding with a null edit.

**When to edit.** If anything blocks, the implementer's ordinary fix brief includes the nits alongside the blockers, with any suggestions. The next review reads the whole fix. Once the review in force approves and the head's required checks pass, settle its nits before [merge readiness](control-plane.md#phase).

1. Settle any due [rebase](#rebases) first. Start from the exact head the approval covers, including a rebased head only if the Re-checker returned `holds`. A fresh review supplies its own nits. Keep the starting commit available for restoration even if the rebase and the edit go out in one push.
2. The runner lists files the starting head changes relative to its merge base with the pull request's own base branch. If the implementer declares [path classes](roles.md#the-format), retain only files matching them under the lease's configuration commit. Drop each nit whose `at.path` falls outside that set. If none remain, skip the attempt.
3. Give the implementer the starting head, allowed files and remaining nits together, with their descriptions, reviewed locations and any suggestions. Ask for only those cosmetic changes in one attempt on its first profile, with `follow_ups: []`. Charge spend as usual, without counting the attempt against the implementer's allowance or escalating it. Ignore any returned drafts. Keep the original delivery's description, workflow, journey spec, decision sites and follow-ups.
4. The runner folds the edit into the last commit, keeping its message. Compare the **final tree**, including everything the target's `fix` changed, with the starting head. Every changed path must be in the set from step 2. Count both sides of renames in both comparisons. Changes on uncited lines within those files are allowed. Run the usual offline [check](target-repository.md#operations) on that candidate commit. Drop the whole attempted edit if the implementer stops, fails or returns anything other than a valid `done` result. Do the same if the tree is unchanged, either comparison fails, a path strays or the check fails. There is no line check or second try.

**What carries.** On success the runner reports the checked commit for a [fenced push](runner.md#pushes-and-fencing), even if no other push was due. The review in force, including its follow-ups, covers that exact replacement under the same plan, workflow revision and risk class. Skip both finders, the checker, the Re-checker, the scout and the architecture reviewer for this edit, even if the starting head needed no scout. A maintainer [Approval](releases.md#the-escalation-set) for a protected change remains specific to its head. Apply the usual [runner and CI gates](target-repository.md#gates) to the new head. Wait for required results before merging. A later rebase, unrelated push or change of review inputs follows the ordinary rules.

**Dropping the edit.** If the edit fails before publication, keep the starting head and publish it if a held rebase still needs pushing. If a required check fails on the published nit head, the runner restores the saved starting commit through the same fenced push, with the nit head as the expected branch value. No Journey judge or fix round runs for that failure. A merge group's failure follows [queue removal](control-plane.md#the-merge-controller) instead. The restored head needs its own passing checks and current approval.

Record excluded nits as dropped. Once the new head passes its required checks, count the attempted nits as made together. This records delivery of the edit without judging each repair. If the edit fails, mark them all dropped. A [comment on the pull request](control-plane.md#reviews-and-plans) links the review and lists each dropped nit and why. Neither outcome files an issue. A carried review keeps its settlement, so reconciliation or a later rebase cannot spend another attempt on those nits.

**Why this bound.** Requiring an exact patch turned [one line break](https://github.com/katl-dev/orchestrator/issues/774) into a separate issue. Applying suggestions literally also fails when a rebase moves the text. One implementer can adapt the repair, and reviewing that edit again would spend another round and invite unrelated findings. As in [Kindling](https://github.com/katl-dev/orchestrator/pull/786), a behaviour change within the allowed files can pass all checks and merge unreviewed. Treat that mistake as a bug.

## Rebases

**Proposed.** When the review in force asks for changes, the author answers the findings on the reviewed head. If a conflict or stale base requires a rebase, the runner waits for the author's push and rebases before the next review. If a recorded prerequisite merged while the issue [waited on a fix](issues.md#diagnosis), incorporate that change first. A rejected head that lacks a recorded prerequisite merged into the default branch is rebased first and its review carried or rechecked, with the prerequisite named in the author's brief. The runner also rebases a rejected head that is behind before an author retry if the latest author attempt on that head ended without delivery after a runner check failed. The runner does this once per failed attempt and passes the findings, any handover and any kept work to the author. Spikes keep the ordinary ordering for both exceptions. A diagnosis-granted review is owed on the rebased head, including during [ceiling recovery](issues.md#rescoping-at-the-ceiling). An owed review or a ceiling replacement that has already started takes precedence over the author retry rebase. When a real failure in a merge group that tested the current default branch calls for an implementer on an approved head that is behind, the runner rebases and checks the head first. It does this once per failure before the author runs, recognising a repeat by job name across runs of the rewritten head. If the author still needs to act, the brief carries the failed jobs into the rebased checkout.

The runner rebases and runs the checks before pushing. A conflict goes to a resolver on a cheap profile that resolves the markers and nothing else; a resolved or clean rebase that fails the checks gets one attempt from a fixer on a cheaper profile than the implementer's ([roles.md](roles.md#the-fixers-profile)), folded into the PR's last commit. Either may answer that the work needs judgment, and the work then goes to the implementer; a fixer that fails leaves the rebase to be pushed as it is and fixed from CI. Neither counts against the implementer's attempts, and both keep the PR's commit message. When they rewrite an approved head, it goes to the Re-checker before any full review ([roles.md](roles.md#the-re-checkers-comparison)). A review's nits are made after the rebase is settled, by the step of [Nits](#nits), which never leads to a full review.

The environment cannot be prepared from a conflicted tree. **Proposed.** The resolver starts in the base's environment, and the resolved tree is prepared afterwards, a failure there sending the conflict to the implementer. An implementer given the conflict starts even if prepare fails, and in the base's environment if the conflicted tree's does not load.

A change that breaks its own development shell stalls its pull request. **Proposed.** A shell that does not load is a defect of the change that declares it, not of the job. Every load goes through one function, which falls back to the default branch's shell and reports why the head's does not load. The author and the fixer start in the fallback with the report in their brief and repair the declaration; the checks run only in a shell that loads. The reviewers and the triager use the fallback and ignore the report, because the diff shows the cause. Only a default branch whose shell does not load fails the job. The repository rule that the shell holds tools only keeps the commonest cause from recurring.

## Follow-ups from authors

**Proposed.** The implementer's and the fixer's results carry follow-ups as drafts: work outside the issue's Done-when that the change showed is needed, and what the change cannot show before it merges, at most `limits.author_followups` (3) in force on the issue, so a fixer's result counts with the set it adds to. An attempt that cannot meet the Done-when ends `stopped` with a typed need ([issues.md](issues.md#why-an-attempt-stops)). Follow-ups are recorded on the issue before the push and checked at the end of the turn, and are filed when the pull request merges, with the pull request as their source and under the parent of the issue it closes, from the latest author delivery by the implementer and the fixer results after it. An [approved review's nit attempt](#nits) contributes no drafts and leaves that set in force. No pull request closes its issue: the control loop closes it after the merge, once the drafts in force are filed, as it does for a design, so nothing waiting on the issue starts before the work exists. The last review of the merged head's follow-ups are filed by the same step, in the same batch ([Review convergence](#review-convergence)). The role instructions say what a follow-up is for and that remaining work is never written into a design.
