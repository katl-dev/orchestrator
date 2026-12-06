# Delivery

Status: draft · Part of [seter](../north-star.md)

## Delivery loop

The Engineer role goes away. The outer loop (plan, deliver, gates, review, fix, merge) runs in the WorkItem controller; the inner loop (edit, check, fix) runs on the runner inside one delivery job; the worker writes the change and hands it over when it has seen it work.

A **delivery job** is the pod spec of this design: the plan step, the worker template, the checks to run, and limits on rounds, compactions and spend. Like a CI job it is a list of steps, some run by a model and some by scripts:

1. **Prepare** (runner): worktree, and a context pack built without a model: the files the plan names, their direct dependencies and nearby tests from the target repository's `context` command, and the focused check the worker will call ([target-repository.md](target-repository.md#context-files)).
2. **Implement** (model): the worker takes the step. Inside its turn it compiles, writes and runs focused tests for what it touched, and fixes its own failures, so it ends the turn with a change it has seen work ([The inner loop](#the-inner-loop)). It does not format, lint, or run the full suite or the gates.
3. **Check** (runner): the target repository's `fix` and `check` commands (formatting, lint, the full suite), offline and from the worktree alone, whose check report is rendered into a failure report of at most about 40 lines: failing tests, first error with `file:line` ([target-repository.md](target-repository.md#the-check-report)).
4. **Fix** (model): the runner sends the report to the same session where the harness can resume it, so the cache is still warm; otherwise it starts a fresh session with the report and a handover.
5. **Stop early** on the worker's own handover, on no progress (the same failing set twice), on the round limit (3 to start) or on a turn or attempt limit, keep the work, and report to the control plane ([Handing over](#handing-over)).
6. **Commit and push** (runner), with the message from the worker's result.
7. **Evidence and report** (runner): test summary and usage to the control plane, which runs full gates and review.

**Plan before implementing.** Proposed. The implementer is the cheapest profile that can write the change, and it does well only when the issue has already done the thinking. So the judgment is spent once, before any code exists, and not as a ladder of stronger models after cheap attempts fail. A Planner on a stronger profile runs before the first implementer attempt of every issue the Designer did not draft, and posts a plan on the issue that states the files or packages that change and the approach, decided; the existing code to reuse; Done-when as observable behaviour; the plausible wrong implementation a test must reject; and what is out of scope. An issue the Designer drafted already meets that standard ([issues.md](issues.md#design-issues)) and goes to the implementer directly. The plan is not reviewed, for the reason a design is not; the implementer follows it, and the code review holds the change to it.

Reviews that do not converge, after the lane's limit of rounds or a `design` verdict, stop the item and go to triage instead of to a plan of the fix: a change that keeps failing review means the issue or its plan was wrong, which is a design issue or the maintainer's call. The implementer's profiles stay an escalation list, and a list of one never escalates.

**Implement efficiently**

- One plan step per job: each job starts small and commits, so contexts stay below compaction.
- Test first where the plan allows: the plan names the acceptance test, a cheap worker writes it failing, the implementer aims at it.
- Mechanical steps marked in the plan go to the mechanical implementer role as their own jobs.
- Results are JSON with no narration; detail goes on the PR.

**Test efficiently**

- The model never reads raw test output. While coding it runs its focused tests through the target repository's focused check ([target-repository.md](target-repository.md#the-focused-check)), which prints one line for a pass and a capped report for a failure; the runner's own runs feed it reports of the same form.
- Narrowest first: the worker's focused tests inside its turn, the full suite from the runner after it, full gates once at the end, VM journeys only at the PR gate.
- The runner reruns a failing test and checks the known-flake list before reporting; flakes become their own issues and are never debugged in the job.
- Warm build caches per runner save wall time; while the runner tests, the worker's turn is over and costs nothing.

**Debug efficiently**

- A debugger is a separate job, started when a delivery job stops for no progress or its round limit.
- It gets a failure bundle built without a model: the diff, every round's failure report, the reproduction command, the relevant log lines (parsed, or extracted by the log reader role when unstructured).
- Fixed loop: hypothesis, minimal reproduction, fix. It reports the hypotheses it ruled out so the next attempt does not repeat them.
- The debugger role's first profile, then its next with the ruled-out list after two failed fixes, then a Decision or the maintainer.

**Measure per loop**: dollars per merged PR, the share of attempts whose first runner check passes, rounds per PR, fresh starts per PR, handovers and limit stops per PR, share of tokens from tool results, flakes caught by reruns. The first four judge the inner loop: a worker that verifies its own change should raise the first-check pass rate and lower rounds without raising dollars per merged PR, and if it does not, the in-turn testing is paying for nothing. A high tool-result share means the reports and wrappers are not compact enough.

## Equipped attempts

Status of this section: the rule is decided by the maintainer; the mechanism is proposed. Kindling's attempts already have the whole network, because their harness needs it and nothing filters it; what is not yet built is listed in the [implementation plan](issues.md#implementation-plan).

**Decided.** Every role that writes a change (the implementers, the debugger, the planner, the designer, the investigator, the resolver and the fixer) has the network and its harness's web search and fetch, in kindling and in the orchestrator, including when the target is `katl-dev/katl`. It may fetch a module, read documentation and source on the web, download a program to `/tmp` and run it, and run any experiment that answers a question about its change. This is principle 10 of the [north star](../north-star.md), and it replaces the rule that only a spike's investigation could look outside the repository.

What access is for decides where the line is. Two things stay closed, and each has its reason.

- *Authority.* An attempt holds no GitHub sign-in and nothing that reaches the control plane. It cannot push, merge, label, comment or file. It returns a structured result and code acts on it ([Agent boundary](#agent-boundary)). The reason is that a confused or steered agent must not be able to act.
- *Verification.* The runner's checks run with no network, from the worktree alone, in the environment the commit declares. Whatever the agent fetched or ran inside its turn is no evidence: only what is committed, and what the commit's own lock files let the runner fetch before the network is cut, takes part in a check. The reason is that a check must give the same result on every runner (principle 9).

Everything between those two is open. The consequences follow.

- *A module.* The agent adds it with the repository's own tool, such as `go get`, inside its turn. That records it in the repository's module files, which are part of the change, and the runner fetches what those files declare before the offline checks, as it already does.
- *A tool.* The environment is still a function of the commit, so a tool the change needs is added to `flake.nix`. The shell is evaluated between turns and not inside one, so the agent ends its turn with an `environment` need that names the commands it expects, and is resumed with the shell reloaded ([issues.md](issues.md#the-environment-need)). For an experiment it will not commit, it may download and run a program in `/tmp` without any of that.
- *Reading.* The agent reads what it finds useful. The admission rule of [What a model may read](#what-a-model-may-read) governs what the orchestrator puts into a brief and the context it hands over; it does not govern what an agent reads while working.

**What this accepts.** The setup is not contained and the designs do not say it is.

- *The model sign-in can leave.* It is readable in the sandbox and the sandbox has the network. A leaked sign-in acts on the model account and on nothing else, and is revoked by signing in again.
- *Web content can steer output.* A page, a package's documentation or a dependency's source can carry text written to steer the model that reads it. `katl-dev/katl` is public, so an agent can read its issues and comments anonymously, including text the admission rule withheld from its brief; the tracker tools ([Tracker context](#tracker-context)) withhold it as briefs do. What a steered agent can cause is what any agent can cause: a change and a typed result ([What a result may cause](#what-a-result-may-cause)), checked offline. A code change is also reviewed by roles that have no web tools. A design is not: its author checks its own work and it merges once its checks pass ([issues.md](issues.md#design-issues)), so a steered design merges unread and is found when later work stops on it.
- *A fetched program runs.* It runs inside the sandbox, with the worktree and the attempt's caches writable and the sign-in readable, and with nothing else of the machine visible.

**Roles that judge a code change get no web tools.** The reviewers, the scout and the architecture reviewer, the re-checker and the triager read the repository and their brief and nothing else, so that the check on a change that may have been steered has not read the same page. This is the reason that restriction stands, and its way through is that a judge which cannot decide says so in its result. Whether the orchestrator's runner also narrows a judging role's network to the model API is left to the sandbox design ([#18](https://github.com/katl-dev/orchestrator/issues/18)); kindling does not.

**How the web tools are switched.** The agent layer keeps launching with the provider-side web tools off unless the role's template asks for them, which is what [#73](https://github.com/katl-dev/orchestrator/pull/73) built and its conformance check asserts. `Spec` gains one field that turns them on ([agent-layer.md](agent-layer.md#interface)), and a role template sets it. #73 therefore stays as the default and as the behaviour of every judging role.

### Tracker context

**Proposed.** An attempt reads the target repository's issues and pull requests through tools served from outside its sandbox, because a design or a change depends on what other issues decide, block or have already settled, and the repository may be private. Putting the tracker in the brief does not scale: `katl-dev/katl` has over 300 open issues and many more closed ones that still carry context.

The tools are read-only and few: search issues and pull requests, read one with its comments, and list what blocks or is blocked by one. Kindling serves them from its own process with its own GitHub access, and in the orchestrator the runner serves them from the control plane's cached resync ([#27](https://github.com/katl-dev/orchestrator/issues/27)). They reach the agent as an MCP server, which both harnesses support; the agent layer declares it to each harness, and it is listed with the commands an agent can call ([Agent boundary](#agent-boundary)). Search ranks with the scorer of `issues/` ([issues.md](issues.md#filing-an-issue)), which ranks katl's issues today, and until that package has moved it uses GitHub's issue search.

Because the server sits outside the attempt, it applies the admission rule ([What a model may read](#what-a-model-may-read)) to what it returns, so a withheld comment stays withheld, and the attempt holds no GitHub credential. Every role gets the tools, judging roles included, since what they return is admitted text from the repository's own tracker and no web page.

| Considered | Outcome |
| --- | --- |
| The tracker in the brief | Rejected: it does not scale to katl, and most of it is irrelevant to any one attempt. |
| A mirror rendered to files for each attempt | Rejected by the maintainer: publishing it on every attempt and keeping it efficient and useful is more than the task needs. |
| A read-only token and `gh` in the attempt | Rejected by the maintainer: tokens to create, expire and rotate, for access the orchestrator already has. |
| Read-only tools served from outside the sandbox | Chosen. One server for kindling and the orchestrator, the existing scorer for search, and admission applied where the text leaves. |

| Considered | Outcome |
| --- | --- |
| No network in the attempt; the runner fetches what a typed need lists | Replaced. It made the agent predict its needs before writing code, cost a stop and a resume per dependency, and still left it unable to read a library's documentation or try an API. Kindling's first run on [#70](https://github.com/katl-dev/orchestrator/issues/70) stopped on exactly this. |
| A filtering proxy with a list of allowed hosts | Rejected, as for spikes ([issues.md](issues.md#what-this-accepts)): a mechanism to keep right for a boundary that side channels cross, which still fails every need outside its list. |
| Network for the investigator only | Replaced by the maintainer's decision. An implementer needs to learn things as much as an investigator does. |
| Network and web tools for every authoring role; authority outside; checks offline | Chosen. |

## The inner loop

Status of this section: the division of work is decided by the maintainer; the limits, the handover and what follows it are proposed.

**Decided.** An implementer hands over a change it has seen work. Inside its turn it compiles, writes and runs focused tests for what it touched, reads `go doc`, fetches a module, tries things, and fixes its own failures. The runner then formats, lints, runs the full suite offline and whatever is slow, and returns a short failure report to the same session. Kindling's implementer was told the opposite ("do not run the tests"), so every mistake cost a round trip through the full checks.

**Quiet output.** A test run must cost few tokens when it passes and bounded tokens when it fails. The target repository provides one command for a focused run, part of its contract ([target-repository.md](target-repository.md#the-focused-check)), which prints one line on success and, on failure, the failing tests and the first error of each with `file:line`, capped at about 40 lines, with the path of the full log for the agent to search. It runs inside the agent's own sandbox. The role instructions name it and tell the agent not to run the full suite, the linters or the formatter, which the runner does once and whose reports the agent would otherwise pay to read twice.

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
| Turn runtime | The runner stops the unit | Every harness |
| Turn spend, from priced usage | The runner stops the unit where usage streams; otherwise it is checked when the turn ends | Every harness, at one of the two points |
| Compactions in the attempt (two by default) | The runner stops the unit | Where the harness reports compactions; a turn that has compacted twice no longer holds what it tried |
| Rounds (3 to start) | Between turns | Every harness |
| The same failing set from two runner checks in a row | Between turns | Every harness |
| Attempts for the issue | The controller | Every harness |

Counting test runs or repeated errors inside a turn was considered and rejected: it needs a tool-call event from every harness and a way to recognise a test command and compare its output, which is harness-specific parsing for a signal the turn's runtime and spend already bound.

**What the agent returns.** A stop of this kind is `stopped` with a need of kind `handover` ([issues.md](issues.md#why-an-attempt-stops)). Beside the need's Line it carries four fields, each required:

- *Tried*, Prose: each approach and how it failed.
- *State*, Prose: what in the worktree works and what does not, and the command that shows the failure.
- *Concluded*, Prose: what it believes the cause is, what it ruled out, and what it would do next.
- *Suggest*, a Choice of `retry`, `design` or `split`: another attempt could finish it, a decision is missing, or the task is too big. It is evidence for what follows and never an instruction.

**When a limit stops the turn** there is no result. Where the harness can resume, the runner resumes the session once with a fixed brief that asks for the handover and nothing else, under a short runtime limit; the context that holds what was tried is still there, and this is the one way to get it out. Where it cannot resume, or that turn fails, the handover is built without a model from the round reports and the outcome, and says that it is mechanical.

**The work is kept.** A stop must not discard what the attempt wrote. When an attempt ends without a commit on the branch, the runner records the worktree's state as a commit on a ref that belongs to the work item and that no pull request reads, and the next attempt starts with that state applied to its worktree and uncommitted, beside the handover that describes it. The next agent may keep or revert any of it. Writing the ref is a replacement and so safe to repeat; an attempt that ends with a commit on the branch deletes it. In the orchestrator the ref is the lease's attempt ref ([runner.md](runner.md#pushes-and-fencing)), one per generation and pushed. Instead of a deletion, the next attempt applies the commit the latest line records only when the branch does not already contain it, and the refs are deleted when the item closes. Kindling keeps it in its local mirror, so losing the machine loses the partial work but nothing merged.

**What code does next** depends on why the attempt ended, and takes no model call until the last row. Every row spends one of the issue's attempts, so no path repeats without bound.

| The attempt ended | Next |
| --- | --- |
| A runner check failed, the session can be resumed, and rounds remain | The report goes to the same session |
| Its context was lost: a runtime or compaction limit, a session that cannot be resumed, a lost runner | A fresh session on the same profile, with the handover and the kept work |
| It had its context and still did not converge: `handover` suggesting `retry`, no progress, the round limit; or a fresh session on the same profile has already failed | A fresh session on the next profile in the role's list, with every handover since the last success and the kept work. In the orchestrator the next step may be the Debugger with the same material |
| `handover` suggesting `design` or `split`, or the profiles or the attempts are spent | Triage, with the handovers as evidence ([issues.md](issues.md#triage)). A task that is too big is split there, by filing the part that can land first as an issue that blocks this one, and is never simply retried |

Resuming comes first because it is the cheapest context there is; a fresh session with a real handover comes before a stronger model because most lost context is lost by a limit and not by a lack of ability; and a stronger model comes before triage because triage costs a model call and an issue.

| Considered | Outcome |
| --- | --- |
| No in-turn limit beyond the attempt's runtime | Rejected. It is what lets a loop run for the whole runtime and end with nothing but a timeout. |
| The agent reports progress to the runner during the turn, and the runner decides | Rejected. It is a path from a running agent to the orchestrator, and it makes the agent wait on an answer. |
| A second agent watches the transcript | Rejected. It is a model call to supervise a model call, and the limits bound the same cost without one. |
| Stop the turn at a limit and start over from the branch | Rejected. It discards the work and, worse, what was learned, so the next attempt circles the same way. |
| The agent is told when to stop, code enforces time, spend and compactions, the stop is typed with a handover, and the work is kept | Chosen. |

## Architectural review

Status of this section: proposed. The direction is the maintainer's: a pull request gets an explicit, targeted architectural review, separate from the correctness review, that asks whether the change added a similar or duplicate way of doing something, how the two could diverge, and whether an abstraction is worth its cost now.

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

### What it is

Two bounded attempts on a pull request's head, by two new roles. A **scout** on a cheap profile searches and reports without judging, and the **architecture reviewer** judges from that report and the diff without searching. The split is the maintainer's direction: finding where something is done is wide, cheap reading, weighing it is narrow, expensive thinking, and a strong model that does both spends most of its tokens on the first. Both read the repository read-only, have no web tools, run nothing and change nothing, and neither judges correctness, tests or style.

**They run after the change exists**, because similarity is a property of the change as written and not of its issue. Naming the existing owner before the change is the plan's job where there is a plan: the Planner's plan lists the code to call or extend, and a triager's or an investigator's draft names it when they know it. A scout that predicts duplication for every issue before any code exists was rejected for the reason a preflight agent was: a model call per issue to guess at a change it does not write.

**They run before the correctness review**, on the first head that passes the checks, so that the correctness reviewer reads the shape the change will keep and a consolidation does not invalidate a review already paid for.

**Trigger.** Code decides from the diff against the merge base, with no model: the scout runs when the change adds at least a configured number of lines (one by default) in paths configured as code and not as tests. A change to documentation or tests alone, a design, a spike's report, and a rebase that kept the change do not pay for it. On a later head it runs again only when the same count, taken over the diff since the head it last searched for, fires.

### The scout

**Profile.** The first in the scout's list ([roles.md](roles.md#profiles)) is used unless a run on it failed or was found to have missed something ([below](#when-the-scout-misses)), in which case the next is.

**Brief.** The diff with its added lines marked; the accepted duplications recorded in the repository ([below](#what-code-does-with-it)), each with its place and text, which code finds by searching for the marker; and, once intake exists, the merged changes for the closed issues the scorer ranks nearest to this one, each with its number, title and changed paths, which is where the same problem was last solved. Its instructions tell it to search by the nouns, the literals and the commands of what was added, and to report what it finds without saying whether it matters.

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

The scout names ranges and code reads them. Code validates that every path exists in the head and every range lies in its file, that each Added range lies in the change's added lines and no site does, and that a design's location is under the documentation paths; an invalid report gets the one repair turn. Code then builds the reviewer's material itself: the excerpt of each range, cut from the head, and for each site any recorded duplication within or beside its range. An excerpt is therefore always what the file holds, and the scout spends no output on copying code.

**When the reviewer is skipped.** A valid report with no candidates ends the architectural review for that head: the search terms are recorded and the head goes to the correctness review. Most small changes end here, at the cost of one cheap attempt.

### The architecture reviewer

**Profile.** The first in its list ([roles.md](roles.md#profiles)) whose family differs from the author's, chosen and kept as the correctness reviewer is ([roles.md](roles.md#independence)): an author's own family tends to find its own choice reasonable. Its error in either direction is cheap to correct: a missed duplicate is met again at the next instance, and a wrong consolidation request goes to triage when it does not converge.

**Brief.** The issue; the plan when there is one; the diff; the scout's report with the excerpts and records code attached; and its own earlier result on this pull request, if any. It is told to judge from these, to open a cited place only when an excerpt is not enough to answer, and not to search the repository. Code backs the instruction where it can: an instance is valid only when each of its Existing locations lies within a site the scout reported, so nothing is gained by looking elsewhere. A reviewer that finds the report insufficient to decide says so with a Choice of `more` and a Line naming what to look for, and code runs the scout once more on its next profile with that line in its brief.

### What it answers

The reviewer's result is a list of **instances**, at most ten, drawn from the scout's candidates; a candidate it finds to be no instance needs no entry. Each instance answers the maintainer's three questions as typed fields ([What a result may cause](#what-a-result-may-cause)):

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
| Reason | Line | Why that decision, from Risk and Cost |
| Revisit | Line | For `leave`: what would change the answer |

**The three decisions are equals.** The instructions state no default towards joining, and say why: an abstraction made for two cases fits the third badly, costs every reader, and is harder to undo than a copy.

- `leave`: the two stay apart. It is the expected answer when there are two instances, their contracts may legitimately part, and the risk is latent.
- `consolidate`: the change is altered in this pull request to call or extend what exists. It is the expected answer when the risk is present, when what exists already fits and calling it is cheaper than the copy, or when the record shows this is the third instance of the same thing.
- `issue`: joining is right and reaches beyond this task, so it is filed and the pull request proceeds as it is.

Code holds the result to its own reasoning: `consolidate` and `issue` are invalid with Risk `none`, `leave` is invalid with Risk `present` unless the Reason says why two answers are correct, every Location must exist in the head, and each Existing location must lie within a site the scout reported. An invalid result gets the agent layer's one repair turn.

### What code does with it

| Decision | Code then |
| --- | --- |
| `leave` | Requires the record (below) to be in the change. If the author already wrote it, nothing more happens |
| `consolidate` | Sends the instances to the author as blocking findings, as a review asking for changes does. The new head is checked, and reviewed again under the trigger |
| `issue` | Files a task through intake ([issues.md](issues.md#filing-an-issue)) from the instance, with the three answers in its body and a "Done when" that names every caller, and requires the record in the change with the issue's number. The origin marker is keyed by the pull request's issue, the review and the instance's position, and is searched for before filing. The pull request is not blocked by it |

When no instance asks for a change and every record is present, the head goes to the correctness review.

**The record of an accepted duplication** is a comment in the code, at the added site and at each existing one, that begins with a fixed phrase (`Deliberate duplication:` by default, set in configuration), names the other sites and says what would make joining them worth it. The author writes it, in a fix round when the review found an instance the author had not marked. Code checks that each site's file holds the phrase before it lets the head proceed, and builds the list in the next review's brief by searching the head for the phrase, so the record is read from the repository every time and held nowhere else.

This stands in for what happens in a team, where someone meets the second copy while reading the first and raises it. The next change that adds a third meets the comment at both sites when its author searches, and its scout is shown the list, reports the marked sites it finds, and the architecture reviewer, by its instructions, treats a third instance as the condition that reopens the question. It may still answer `leave`.

| Where the record lives | Outcome |
| --- | --- |
| The review's comment on the pull request | Rejected. It is durable, but a later review would have to search every past pull request to find it, and nobody reading the code sees it. |
| A file listing accepted duplications | Rejected. It names sites by path and line, which go stale on the next refactoring; concurrent pull requests conflict on it; and it is a second place that says what the code does. |
| The orchestrator's store | Rejected. It cannot be rebuilt, the maintainer does not read it, and kindling has none (principle 5). |
| A marked comment at each site | Chosen. It moves and dies with the code, is reviewed with the change, is found by one search, and is seen by the next author without any tool. It states a constraint of the current code, which is what `AGENTS.md` asks of a comment. Its cost is a short fix round when the author did not write it first, so the implementer is told to. |

### How it fits the other reviews

- **The correctness reviewer** no longer weighs duplication. It is given the architectural review's result and treats its decisions as settled, as it treats a plan. A duplication it believes was missed is reported as a non-blocking finding marked as structural, and code then runs the scout once more on that head, on its next profile, with the finding in its brief.
- **Later heads.** A re-run reads its earlier result, checks that each `consolidate` was carried out, and judges only what was added since. It does not reopen a `leave` or an `issue` it gave on this pull request.
- **A recorded duplication** is settled until its Revisit condition holds or a new instance appears. An instance whose Existing sites carry a record must say which of the two happened, or decide `leave`.
- **The Planner** plans before a head exists, so it searches for the code to call or extend itself, with the tracker tools and the repository.
- **The Planner.** When a plan exists, its choices about what to call, extend or keep apart are settled and the architecture reviewer judges the change against it. A pull request whose architectural reviews have asked for consolidation a configured number of times (two by default) stops and goes to triage, as unconverging correctness reviews do ([Plan before implementing](#delivery-loop)).
- **An implementer that cannot do what was asked**, because joining reaches outside its task, stops with a `prerequisite` need, and triage files the work that must land first ([Handing over](#handing-over) keeps what it wrote).

### What this does not catch

- **Duplicates already on the default branch that no change comes near.** The review starts from a diff. katl's were found by one audit, and here they are found when a change adds another or a bug exposes one.
- **The same failure in places a fix does not touch**, as in katl#1107. Intake's recurrence decision, which opens an audit issue when a third bug of one class is filed, is the trigger for that. It exists in `katl-queue`, moves here with slice 1b ([issues.md](issues.md#moving-katl-queue)), and must be in place before the orchestrator works katl's bugs. This repository has no bug kind, so nothing fires here yet. No scheduled audit is added: katl's evidence shows no case that a review of each change, plus this trigger, would have left unseen and that a schedule would have found sooner than the next change or bug.
- **Two things that are alike in purpose and unlike in every word.** The reviewer searches by nouns, literals and commands. katl#1054, two classifiers of a release version built on different expressions, is the kind that a search misses.
- **Two pull requests in flight that each add the same thing.** Neither review sees the other, and a clean rebase keeps a review. The second is met at the next instance.
- **Whatever the scout does not report.** The reviewer judges only what the report holds, so the scout's recall, on a cheap model, is the ceiling of the whole review. Code validates that what it reported exists and cannot tell what it left out.
- **Behaviour that is inconsistent across commands without any shared or copied code**, which is a matter for journeys ([journeys.md](journeys.md)).

### When the scout misses

A miss is bounded by what it costs: the duplicate merges without a record, as it would with no review at all, and it is met at the next change that adds another, when the scout reports the earlier site and code shows that it carries no record. Three things reveal a miss, and each moves the next run for that pull request to the scout's next profile: a `more` from the architecture reviewer, a structural finding from the correctness reviewer, and a failed or invalid run. The escalation is per pull request, so one miss does not make every later scout expensive.

What is measured decides whether the cheap profile is good enough: the share of scout runs that end with no candidate; `more` answers and structural findings per scouted pull request; and instances whose existing site carries no record, each of which is either code older than this review or an earlier miss. In the orchestrator the last is split by the age of the site's lines. If misses are common the first profile in the scout's list is changed, which is one line of configuration.

A list of added declarations and literals, computed without a model and handed to the scout as terms it must account for, would raise recall further. It is not proposed now, because it is specific to a language; it is the first thing to add if the measures show misses.

**Measured.** Beside the scout's measures: pull requests scouted and reviewed, and the share of spend each takes; the reviewer's input tokens per review, which show whether it reads beyond what it was handed; decisions by kind; fix rounds it causes; the age of open consolidation issues; and bugs later traced to a site that carries a record, which is the evidence that a `leave` was wrong.

| Considered | Outcome |
| --- | --- |
| The correctness reviewer also checks ownership, with a typed list of what it searched for | Replaced by the maintainer's direction. It is katl's arrangement with a field added, and katl's evidence is that one reviewer weighing both puts structure second. |
| Every second implementation blocks until it is joined or a design records the reason | Rejected. It is katl's rule, it makes abstraction the default, and it turns the judgment the maintainer asks for into a prohibition. |
| A check before implementation on every issue | Rejected, as above. A plan names owners where a plan exists. |
| A scheduled audit of the repository | Rejected on the evidence above. |
| One strong reviewer that both searches the repository and judges | Replaced by the maintainer's direction. It pays a strong model's price for reading code at large, on nearly every pull request. |
| A separate review after the change, split into a cheap scout that reports and a reviewer that judges from the report, with `leave` as a first-class answer and its record in the code | Chosen. |

## Agent boundary

Agents work inside their worktree and return a structured result; the runner and control plane carry out every side effect from it. Agents hold no credential that acts on the target repository or the control plane and no command that reaches either, so a confused agent cannot push, label or merge. What an attempt may reach otherwise is in [Equipped attempts](#equipped-attempts).

**What an agent can call.** A few runner commands on `PATH`, documented in the role instructions, and the tracker tools. Plain commands work on every harness and add nothing to each request's prefix; the tracker tools are an MCP server instead because they are served from outside the sandbox and need typed queries ([Tracker context](#tracker-context)).

- The focused check: the target repository's focused compile and test run with quiet, capped output, in the agent's own sandbox, named in the brief ([The inner loop](#the-inner-loop), [target-repository.md](target-repository.md#the-focused-check)).
- The tracker tools ([Tracker context](#tracker-context)): issues, pull requests, plans and earlier reports.
- Stop and ask: the agent ends the attempt with `needs_decision` and its question. The control plane batches the ask, and the runner resumes the same session with the answer. [Review finding 6](#6-a-question-does-not-say-what-kind-of-thing-is-needed) replaces the question with a typed need.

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
| Labels, enqueue, auto-merge, stacks | Agent with `katl-queue` | Merge controller, with the `queue` package that takes over from `katl-queue` |
| Watching CI and the queue | Agent, waiting | Control plane |
| Worktree and VM clean-up | Agent with trusted scripts | Runner |
| Checkpoints and status reports | Agent | Gone; the event log replaces them |

Agents keep reading and writing code and tests, finding causes, judging reviews and failures, answering decisions, and the text that needs judgment (commit messages, PR summaries, follow-up wording), all as result fields.

**Batched asks.** The control plane collects asks of one kind (admission checks, failure classification, triage, stack re-checks) for up to 10 to 15 minutes or about 8 items, then sends one call and gets one answer per item. Only asks that share context are batched, so items cannot sway each other. P0s, release blockers and anything an attempt is waiting on skip the batch. An unusable answer re-asks only its item.

## Untrusted text

Text crosses the agent boundary in both directions. `katl-dev/katl` is public (this repository is private), so anyone with a GitHub account can write an issue, a comment or a pull request that a brief could carry to a model. A result carries text back, and the runner and control plane turn it into commit messages, PR summaries, reviews and follow-up issues under the App's name.

Two rules cover the two directions, and neither relies on the other. Inbound, a model reads only text that a trusted account wrote or vouched for. Outbound, every result is treated as hostile, because admitted text, repository content and the model itself can still be wrong.

| Considered | Outcome |
| --- | --- |
| Admit all text and tell the model to treat it as data | Rejected. It enforces a boundary with instructions, which principle 3 rules out. |
| A quarantined role that reads unadmitted text, has no worktree and returns only values from fixed sets | Sound, and not needed yet: no step of the design requires a model to read an outsider's text. It is the way to triage outside issues without the maintainer reading each one first; its fixed-set answers could sort and prioritise an issue but never admit its text. [releases.md](releases.md#outside-issues) decides not to build it: an outside issue waits for the maintainer's label. |
| Post model text only inside code blocks | It disables everything GitHub interprets without a list of what to disable, but reviews and plans become hard for the maintainer to read. Kept as the fallback for a single field. |
| Admission by authorship, and typed result fields | Chosen, as described below. |

### What a model may read

A **trusted account** is the App or an account on the maintainer's list. The list is part of the control plane's deployment configuration and not of the target repository, so no change an agent writes can widen it. Accounts are compared by ID, because a login can be renamed and then registered by someone else.

Text is **admitted** by the rule for its kind, and only admitted text reaches a model:

| Text | Admitted when |
| --- | --- |
| Issue title and body | A trusted account wrote it and no other account has edited it since; or, for any author, an account on the maintainer's list applied the lane's readiness label after the last edit to the title and to the body. A label the App applied never vouches. |
| Comment, review comment or review body | A trusted account wrote it and no other account has edited it since |
| Pull request title and body | The App opened the pull request for a WorkItem, and so wrote them |
| Diff, check report, CI log and journey evidence of a head | A runner pushed the head under a lease, which the head's hash being the commit on a ledger line establishes ([runner.md](runner.md#pushes-and-fencing)), or an account on the maintainer's list pushed it |
| Repository content on the default branch | Always: it was merged through review |
| Label and milestone names, branch names, logins, titles of other issues | Never as text. A brief refers to an object by number or by a name the configuration gives it. |

Admission is computed from GitHub on every reconcile and never stored as a decision, so an edit withdraws it. When the author, the editor or the time of a label cannot be established, the text is not admitted.

This admission is a precondition for the Scope controller's own, which orders ready issues and applies the release rule after a cut. An issue whose title and body are not admitted never becomes a WorkItem, and no role reads it, including the Groomer and Decision. When an outsider edits a vouched issue, its WorkItem starts no further attempt until the maintainer applies the label again. The orchestrator never reviews or works on a pull request it did not open. Text withheld from a brief is counted in the event log, so the maintainer can see that an agent did not read a comment.

The rule does not put the maintainer in the loop for work the orchestrator raises itself. A follow-up, a journey failure filed as an issue or an issue planned for the next release is written by the App, so it is admitted as it stands, and the Groomer can triage it and label it ready without anyone vouching. What bounds that loop is not approval but the list caps on a result, intake's duplicate check before an issue is filed ([issues.md](issues.md#filing-an-issue)), the Budget controller's caps ([budget.md](budget.md)) and the per-release caps on found work ([releases.md](releases.md#bounds)). The maintainer's label is needed only for an outsider's issue, which is the one kind of text nobody accountable wrote; until it is vouched for, the orchestrator shows it as waiting and otherwise leaves it alone.

The rule has no exemption for a cheap or read-only role, because of what it guarantees: since no model reads unadmitted text, everything the App posts derives from admitted text, and can itself be admitted without tracking where it came from. One role that read an outsider's comment would make every later brief that quotes its result untrusted.

The control plane owns the rule and applies it once, where it builds the brief and the context that travels with the lease. The tracker tools apply the same rule to what they return, so no reference an agent passes reaches text the rule withheld. The App's own objects are rendered into a brief from their decoded records, never from their raw bodies, so a model does not see a marker.

**What the rule covers.** It governs what the orchestrator hands a model: the brief, and the context that travels with the lease. It does not govern what an agent reads while working. A role that writes a change has the network and its harness's web tools ([Equipped attempts](#equipped-attempts)), so it can read a web page, a dependency's source and, on a public repository, an issue comment that was withheld from its brief. The guarantee two paragraphs up therefore holds only in a narrower form: what a *judging* role reads is admitted text and the repository, since those roles are launched with the web tools off, and what an authoring role returns is no longer known to derive from admitted text alone. What bounds an authoring role's output is the outbound rule below, the offline checks and review by a role that read no web page. The agent layer still launches every attempt with the provider-side web tools disabled unless the role's template asks for them, because the provider runs them behind the model API where nothing on the runner sees them.

### What a result may cause

A result field is data of a declared type, and a role's result is declared in its template by these types alone ([roles.md](roles.md#the-format)). Each type has one constructor, which validates, and the GitHub client and the commit writer accept only values it produced, so no path carries a raw string from a result to GitHub or to git. The runner constructs the values when the attempt ends, so that an invalid result gets the agent layer's one repair turn while the session is still open. The control plane constructs them again from the reported JSON, because it is the one that posts. A value that is too long or has the wrong form is invalid and is never truncated.

| Type | Valid when | Rendered as |
| --- | --- | --- |
| Choice | It is one of the values the schema lists | The orchestrator's own wording, a label from the lane's configured set, or a GitHub review event |
| Issue reference | It is the number of an issue or pull request in the target repository | `#N`, written by the orchestrator |
| Location | The path is relative, clean and present in the head's tree, and the line is in the file | An inline review comment where the line is in the diff, otherwise code text in the body |
| Line | One line of at most 120 characters, with no control characters | Neutralised Markdown |
| Prose | At most 4,000 characters, with no control characters but newline and tab | Neutralised Markdown, under a heading the orchestrator writes |
| File | Its name is one the role template declares ([roles.md](roles.md#results-and-files)), and it is Prose of at most 30,000 characters | As Prose |
| Commit message | A subject of at most 72 characters and a body of at most 4,000, holding none of what the paragraph below refuses | Plain text, wrapped by the runner, then the runner's own trailer paragraph |

The sizes are starting values in the schemas. A list has a maximum length in its schema, starting at 30 findings and 5 follow-ups for one result. The File cap leaves room for the orchestrator's heading and marker inside GitHub's limit of 65,536 characters for a body.

**Neutralised Markdown** is the result's text rewritten so that GitHub renders it and acts on none of it:

- A mention of a user or team is broken, so nobody is notified.
- A closing keyword followed by a reference is broken, so a merge closes only the issue the orchestrator names.
- `<!--` is escaped, so the text can neither hide content from the maintainer nor imitate a marker. How a marker is encoded and where it is trusted belongs to [control-plane.md](control-plane.md#repeated-github-writes).
- A reference to another repository in the form `owner/repo#N` is broken, so the text leaves no backlink there.

References within the target repository, links and images are left as written, because a review or a plan needs them. A link to an issue in another repository therefore still leaves a backlink there; a list of URL forms to break could not be kept complete, and a field that must rule this out is posted as a code block, fenced by more backticks than its text contains. Kindling's `neutralise` implements the first three rewrites.

**A commit message is refused, not rewritten**, because history on the default branch is permanent and a character inserted to break a mention would stay in it. The constructor refuses a message that contains a mention, a closing keyword followed by a reference, a reference to another repository, a directive that skips CI (`[skip ci]` and its variants) or a trailer. The runner appends the only trailer paragraph, which names the issue, and checks with `git interpret-trailers --parse` that the finished message's trailers are exactly the ones it wrote. A result can therefore not credit a co-author, sign off for someone or set `skip-checks`.

The posted fields, by the role that returns them:

| Field | From | Type | Goes to |
| --- | --- | --- | --- |
| Commit subject and body | Implementers, Debugger | Commit message | The commit, written by the runner. The subject is also the pull request's title. |
| Summary | Implementers | Prose | The pull request's body, above the issue reference the control plane writes |
| Open risks | Implementers | List of Line | The pull request's body |
| Question, with `needs_decision` | Any role | Prose | The Decision or Approval on GitHub, and the notification |
| Hand-back | Debugger | File | The next attempt's brief. Not posted. An implementer's is the handover below. |
| Plan | Planner | File, with a Choice of planned or mechanical per step | A comment on the issue |
| Verdict, severity | Reviewers, Re-checker, Journey judge | Choice | The review event, or the controller's next step |
| Review summary | Reviewers | Prose | The review's body |
| Finding | Reviewers | Location, Choice and Prose | An inline comment or the review's body |
| Follow-up or planned issue | Reviewers, Implementers, Investigator, Groomer, Release planner | Line for the title, Prose for the body, Issue references for what blocks it | A new issue from the App, which the Groomer triages like any other |
| Handover: tried, state, concluded, suggestion | Any authoring role | Prose, Prose, Prose and Choice | The next attempt's brief and the triager's. Not posted. |
| Candidate: ranges, what each does and is used for, callers, differences | Scout | Locations and Lines; code cuts the excerpts | The architecture reviewer's brief. Not posted as text; the ranges are kept with the attempt |
| Instance of a similar or duplicate way | Architecture reviewer | The fields of [What it answers](#what-it-answers) | A comment on the pull request; findings to the author for `consolidate`; a new issue for `issue` |
| Cause, hypotheses ruled out | Debugger | Prose | A comment on the pull request |
| Issue update | Groomer | Prose, with a Choice of label | A comment or an edit from the App, and a label |
| Priority of found work | The role that drafts it; Groomer | Choice from the configured priorities without the top one | A label on the filed issue ([releases.md](releases.md#found-work)) |
| Release plan: issues and reasons | Release planner | Issue references, each with a Line | The release issue's body, rendered by code, and each issue's milestone ([releases.md](releases.md#planning)) |
| Release summary | Release planner | Prose | The release issue's body, under a heading |
| Correction | Release-notes check | Prose, with an optional Location | One release blocker issue from the App ([releases.md](releases.md#the-release-notes-check)) |
| Answer and reason | Decision | Choice and Line | The Decision's comment |

Two things the roles table lists as returned are not result fields. The pull request number and the gates run are facts the orchestrator holds, and the runner collects journey evidence from the declared output folder, so a result never supplies a number the control plane acts on or a path the runner opens. A release's version, milestone and due date are computed by code, never returned.

Automation in the target repository that acts on the text of a comment or a commit message would act on a result's text too, since only GitHub's own interpretations are neutralised here. The target-repository contract ([target-repository.md](target-repository.md#workflows-and-the-apps-text)) therefore requires that no workflow, App or bot on the target repository gives authority to text the App posts.

## Open questions

- Commit granularity: one commit per plan step, squashed at merge, or kept?
- Does GitHub credit a `Co-authored-by` line, or honour `skip-checks`, outside the paragraph git parses as trailers? If it does, the commit message constructor also refuses those lines anywhere in the body.
- Which API fields establish the last editor of an issue's title separately from its body, and the account behind a push? The admission rule fails closed until both are confirmed. The pusher is needed only for a head the maintainer pushed, since a runner's head is recognised from the ledger ([runner.md](runner.md#pushes-and-fencing)).
- Which text does the merge put on the default branch? The validated commit message is safe there; a message GitHub composes from the pull request's title and body would carry rewritten text into history.
- An agent can read the model credential ([runner.md](runner.md#review-findings), finding 5), and a result or a commit is public once posted. No rule about text closes this, and with the network in the attempt it is an accepted risk ([Equipped attempts](#equipped-attempts)).
- What are the turn's runtime and spend limits for an implementer, and how short is the turn that asks a stopped session for its handover? Proposed starting values are 30 minutes, no spend limit in kindling, and 5 minutes; the measures decide.
- Does a consolidation issue the architectural review files get worked ahead of other tasks? Here every `kind/task` is selected, so it is worked like any other. For katl, where half the open consolidation issues are deferred, the Scope controller needs a rule, and none is proposed.
- Is one added line the right trigger for the scout, or does its share of spend call for a higher floor?
- Is the cheapest profile's recall good enough for the scout? The measures of [When the scout misses](#when-the-scout-misses) decide, and nothing is known before it runs.

## Review findings

Each finding is a problem found in review, followed by a proposed resolution. Unless a finding is marked resolved, its proposal is not yet agreed and is not reflected in the text above.

### 1. The delivery job is written for a Go repository with katl's tools

The context pack uses `go list`, the checks use `go test -json`, and the flake list and gates are katl's.

**Taken up** in [target-repository.md](target-repository.md), which is itself proposed: the context pack, checks, gates, journey steps and reports come from commands that a file on the target's default branch configures, run in sandboxes the orchestrator assigns to each operation, against schemas the orchestrator owns. The delivery loop above names those operations and no target's tool.

### 2. Text from issues and PRs reaches a model, and text from a model reaches GitHub

A brief links issue and PR content, and the result supplies the commit message, PR summary and follow-up issues that the control plane then posts.

**Resolved** in [Untrusted text](#untrusted-text), which is part of the text above.

### 3. A plan does not fit the result

Results must fit in 15 lines, the Planner returns a plan with steps, and agents cannot write to GitHub.

**Resolved** in [roles.md](roles.md#results-and-files), which proposes it. A result is a small JSON document plus files. The role template declares the file names a role may return, the agent writes them to the attempt's output folder in `reports/`, the runner collects only declared names within a size cap, and the control plane posts them. The 15-line limit is withdrawn: the document is bounded by the caps of the fields its template declares.

### 4. Review rounds have no limit that leads anywhere but the maintainer

The outer loop sends every blocking review back to a fix, and only an attempt limit stops it. In kindling, [issue #9](https://github.com/katl-dev/orchestrator/issues/9) went through three reviews of [PR #59](https://github.com/katl-dev/orchestrator/pull/59), and each raised a blocker the previous one had not mentioned, until the attempt limit handed the issue to the maintainer. The rounds did not converge because the reviewer reported one problem per pass and the last blocker needed a mechanism no design named; a stronger implementer would have fixed neither.

**Proposed.** A first review reports every blocking finding, and each blocking finding names its ground in a typed field: the change does not meet the issue's Done-when; it breaks behaviour that worked before; or it breaks a rule of `AGENTS.md` or the north star in ordinary operation, which includes a side effect that is unsafe to repeat. A failure that needs two independent faults, or a race with the maintainer, is not a finding of any severity, because rare failures ship and one that then occurs is a bug in its own issue. A later review gets the earlier review, whose findings are numbered, and the diff since its head. Each of its blocking findings either carries one of the earlier blocking findings, named by number in a typed field, or lies on a line the head added since the earlier head. Kindling checks that against `git diff -U0` between the two heads, whatever their ancestry and whatever profile reviews, records any other blocking finding as a nit and says so in the review comment, and derives the verdict from what is left: approve when it demoted a finding and no blocking one remains, the reviewer's own otherwise. When the diff cannot be read it demotes nothing. A result that names no ground, or whose `carries` names no blocking finding of the earlier review, is refused and gets one repair turn in the same session; a second refusal, or a harness that cannot resume, fails the attempt and the next pass reviews again. The accepted cost is that a defect the first review missed ships and is handled as a bug. The reviewer returns a third verdict, `design`, when the findings need a decision the issue and designs do not make. Kindling implements the first review, the later review and the verdict. What the verdict, or a configured number of reviews asking for changes, leads to is now triage: a plan is written before the first attempt instead of after failed reviews ([Plan before implementing](#delivery-loop)).

A finding worth doing that the Done-when does not ask for is a third severity, a follow-up, with a draft of the issue it would file. It does not block: a review with follow-ups and no blocking finding is an approval, whatever verdict the reviewer returned, and a blocking finding beside them keeps the reviewer's verdict. A review carries at most `limits.review_followups` (3) of them and nits are never filed. A follow-up is not a rare failure an operator can clear and not a style preference. Its draft is checked at the end of the turn with the intake checks, and a result over the limit, with a draft that cannot be filed or with the key of an author's follow-up in force is refused and gets the repair turn above. In a later round a follow-up is never demoted, and a finding that would be recorded as a nit may be returned as one. Only the last review of the merged head is filed, so the reviewer returns again each earlier follow-up that still applies. They are filed when the pull request merges, by the step of finding 9, in one batch with the author's follow-ups; nothing is filed for a pull request that closes unmerged, and a head no review covers files only the author's. Kindling implements this ([issue #162](https://github.com/katl-dev/orchestrator/issues/162)).

### 5. Rebases spend the implementer's attempts on mechanical work

The agent-boundary table gives a clean rebase to the runner and turns a conflict into a short rebase job, but says nothing of a rebase that applies and no longer builds, or of what review the result needs. In kindling a conflict went to the implementer as one of its attempts, a clean rebase was pushed unchecked so a broken build came back through CI as another, and a resolved head got a full review that reopened review on #9.

**Proposed.** The runner rebases and runs the checks before pushing. A conflict goes to a resolver on a cheap profile that resolves the markers and nothing else; a resolved or clean rebase that fails the checks gets one attempt from a fixer on a cheaper profile than the implementer's ([roles.md](roles.md#the-fixers-profile)), folded into the PR's last commit. Either may answer that the work needs judgment, and the work then goes to the implementer; a fixer that fails leaves the rebase to be pushed as it is and fixed from CI. Neither counts against the implementer's attempts, and both keep the PR's commit message. A head they changed goes to the Re-checker before a full review ([roles.md](roles.md#review-findings), finding 5). Kindling implements this.

The environment cannot be prepared from a conflicted tree. On [PR #78](https://github.com/katl-dev/orchestrator/pull/78), kindling ran its prepare command, `go mod download`, while `go.mod` held conflict markers; it failed before the resolver ran and recorded nothing, so every resync repeated it. **Proposed.** The resolver starts in the base's environment, and the resolved tree is prepared afterwards, a failure there sending the conflict to the implementer. An implementer given the conflict starts even if prepare fails, and in the base's environment if the conflicted tree's does not load. Kindling implements this.

A change that breaks its own development shell stalls its pull request. On [PR #94](https://github.com/katl-dev/orchestrator/pull/94) the flake's development shell included the image builder, so loading the shell compiled the control plane; a rebase brought in a file the flake's source list lacked, the shell no longer loaded, and the rebase job failed before any model ran. It recorded nothing, so every resync repeated it. **Proposed.** A shell that does not load is a defect of the change that declares it, not of the job. Every load goes through one function, which falls back to the default branch's shell and reports why the head's does not load. The author and the fixer start in the fallback with the report in their brief and repair the declaration; the checks run only in a shell that loads. The reviewers and the triager use the fallback and ignore the report, because the diff shows the cause. Only a default branch whose shell does not load fails the job. Kindling implements this. The repository rule that the shell holds tools only keeps the commonest cause from recurring.

### 6. A question does not say what kind of thing is needed

An agent that cannot continue returns `needs_decision` and Prose. Whoever receives it must first work out whether it asks for a dependency, another change, a design decision or the maintainer. In kindling, the implementer on [issue #70](https://github.com/katl-dev/orchestrator/issues/70) asked the maintainer for Go modules, which was a missing step in kindling and no decision of theirs. After a refresh step was added, the implementer was told to return `done` to have a dependency fetched, and a half-finished change that passed the checks could then be committed.

**Proposed.** [issues.md](issues.md#why-an-attempt-stops): a result that is not finished carries a need, a Choice of `environment`, `handover`, `prerequisite`, `design` or `maintainer` with a Line naming what is missing, Prose for what and why and an optional Issue reference. An `environment` need also carries a list of Line, the commands a tool it added to the environment's declaration should provide; a `handover` the fields of [Handing over](#handing-over); and a `maintainer` need a Choice of category and Prose for the steps. The runner handles `environment` inside the delivery job by reloading the environment and resuming, with no check, commit or round. Modules are no part of it, since the agent fetches them itself ([Equipped attempts](#equipped-attempts)). A `handover` leads to a fresh session, a stronger profile or triage by rule; `maintainer` goes to the maintainer without a model in between; the other two go to a triage Decision. The Question row of the posted-fields table becomes the need, and the statement the maintainer reads is posted from its Prose fields whole.

### 7. A spike has no place in the delivery loop

The loop delivers a change that closes its issue. A `kind/spike` issue asks a question, its product is a report and the issues the answer calls for, and the issues that wait on it must not start when the report merges but when they have been handed to those issues. Four open spikes block designs and tasks in this repository, and each needs evidence from outside it: the web, the harnesses' real plans, or GitHub's behaviour on a write.

**Proposed.** [issues.md](issues.md#spikes): an Investigator writes a report as a documentation change, delivered and reviewed by this loop, whose pull request refers to the spike without closing it. Its result adds a Choice of `answered` or `inconclusive` and the follow-up list of the posted-fields table, where each follow-up also names the dependants of the spike that wait for it. After the merge the control plane files the follow-ups through intake, links the dependants to them, verifies the links and closes the spike last. The maintainer requires that a spike can answer its own question and has ruled out a fully contained setup for it. Like every authoring role the Investigator has the network and its harness's web tools ([Equipped attempts](#equipped-attempts)), so it reads text nobody admitted, and its report and follow-ups derive from that text. They are still typed result fields, reviewed by another model family that has no web access, and filed through intake, and that review is the only check on what the unadmitted text put into them. What is particular to the Investigator is that it also reads the other harnesses' sign-ins and the scratch tokens. Later attempts read the merged report as admitted text. [issues.md](issues.md#what-this-accepts) states the risks this accepts.

### 8. Absolute requirements and remote failures drive unbounded machinery

A requirement worded without exception, and a review bar that blocks on any concrete failure, each reward adding mechanism however rare the case it covers. On [issue #99](https://github.com/katl-dev/orchestrator/issues/99) three reviews rejected about 1,600 added lines, each round raising further races and recovery cases in the GitHub write path, such as an external repository being renamed. The requirement that losing the store never lose a limit on work likewise grew a ledger in issue comments with its own merge rules and fencing, which [issue #143](https://github.com/katl-dev/orchestrator/issues/143) removes.

**Proposed.** For a rare failure an operator step is a valid answer, and a requirement that forces heavy machinery is questioned before it is designed to. Kindling's designer, planner, reviewer and triager instructions say so. The reviewer's grounds (finding 4) bound a review's findings: a failure that needs two independent faults or a race with the maintainer is no finding, and the orchestrator's reviewer template carries the grounds. The other role templates do not yet.

### 9. Remaining work has no place but the change

An implementer that learns of work outside its issue has nowhere to put it except the files it may change. So remaining work was written into `docs/design/`, as the built and not-built lists of [issue #144](https://github.com/katl-dev/orchestrator/issues/144) were, and [issue #151](https://github.com/katl-dev/orchestrator/issues/151) forbids that without giving the work another place to go.

**Proposed.** The implementer's and the fixer's results carry follow-ups as drafts: work outside the issue's Done-when that the change showed is needed, and what the change cannot show before it merges, at most `limits.author_followups` (3) per result. An attempt that cannot meet the Done-when returns `blocked`, as before. Follow-ups are recorded on the issue before the push and checked at the end of the turn, and are filed when the pull request merges, with the pull request as their source and under the parent of the issue it closes, from the latest implementer result and the fixer results after it. No pull request closes its issue any more: kindling closes it after the merge, once the drafts in force are filed, as it does for a design, so nothing waiting on the issue starts before the work exists. The last review of the merged head's follow-ups are filed by the same step, in the same batch (finding 4). The role instructions say what a follow-up is for and that remaining work is never written into a design. Kindling implements this.
