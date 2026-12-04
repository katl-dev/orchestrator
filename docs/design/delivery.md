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

## Untrusted text

Text crosses the agent boundary in both directions. The target repository is public, so anyone with a GitHub account can write an issue, a comment or a pull request that a brief could carry to a model. A result carries text back, and the runner and control plane turn it into commit messages, PR summaries, reviews and follow-up issues under the App's name.

Two rules cover the two directions, and neither relies on the other. Inbound, a model reads only text that a trusted account wrote or vouched for. Outbound, every result is treated as hostile, because admitted text, repository content and the model itself can still be wrong.

| Considered | Outcome |
| --- | --- |
| Admit all text and tell the model to treat it as data | Rejected. It enforces a boundary with instructions, which principle 3 rules out. |
| A quarantined role that reads unadmitted text, has no worktree and returns only values from fixed sets | Sound, and not needed yet: no step of the design requires a model to read an outsider's text. It is the way to triage outside issues without the maintainer reading each one first; its fixed-set answers could sort and prioritise an issue but never admit its text. |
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
| Diff, check report, CI log and journey evidence of a head | A runner pushed the head under a lease, or an account on the maintainer's list did |
| Repository content on the default branch | Always: it was merged through review |
| Label and milestone names, branch names, logins, titles of other issues | Never as text. A brief refers to an object by number or by a name the configuration gives it. |

Admission is computed from GitHub on every reconcile and never stored as a decision, so an edit withdraws it. When the author, the editor or the time of a label cannot be established, the text is not admitted.

This admission is a precondition for the Scope controller's own, which orders ready issues and applies the release rule after a cut. An issue whose title and body are not admitted never becomes a WorkItem, and no role reads it, including the Groomer and Decision. When an outsider edits a vouched issue, its WorkItem starts no further attempt until the maintainer applies the label again. The orchestrator never reviews or works on a pull request it did not open. Text withheld from a brief is counted in the event log, so the maintainer can see that an agent did not read a comment.

The rule does not put the maintainer in the loop for work the orchestrator raises itself. A follow-up, a journey failure filed as an issue or an issue planned for the next release is written by the App, so it is admitted as it stands, and the Groomer can triage it and label it ready without anyone vouching. What bounds that loop is not approval but the list caps on a result, the duplicate check before an issue is filed and the Budget controller's caps ([budget.md](budget.md)). The maintainer's label is needed only for an outsider's issue, which is the one kind of text nobody accountable wrote; until it is vouched for, the orchestrator shows it as waiting and otherwise leaves it alone.

The rule has no exemption for a cheap or read-only role, because of what it guarantees: since no model reads unadmitted text, everything the App posts derives from admitted text, and can itself be admitted without tracking where it came from. One role that read an outsider's comment would make every later brief that quotes its result untrusted.

The control plane owns the rule and applies it once, where it builds the brief and the context that travels with the lease. The runner's local copy then holds only admitted text, so `katl-context` cannot serve anything else whatever reference an agent passes, and it needs no filter of its own. The App's own objects are rendered into a brief from their decoded records, never from their raw bodies, so a model does not see a marker.

Two other parts must close the routes around the rule. The sandbox gives an attempt no route to GitHub ([runner.md](runner.md#review-findings), proposal 4). The agent layer launches every attempt with the harness's web search and fetch tools disabled, because the harness provider runs them behind the model API, where that proxy does not see them, and what they return is unadmitted.

### What a result may cause

A result field is data of a declared type, and a role's result schema is composed only of these types ([roles.md](roles.md)). Each type has one constructor, which validates, and the GitHub client and the commit writer accept only values it produced, so no path carries a raw string from a result to GitHub or to git. The runner constructs the values when the attempt ends, so that an invalid result gets the agent layer's one repair turn while the session is still open. The control plane constructs them again from the reported JSON, because it is the one that posts. A value that is too long or has the wrong form is invalid and is never truncated.

| Type | Valid when | Rendered as |
| --- | --- | --- |
| Choice | It is one of the values the schema lists | The orchestrator's own wording, a label from the lane's configured set, or a GitHub review event |
| Issue reference | It is the number of an issue or pull request in the target repository | `#N`, written by the orchestrator |
| Location | The path is relative, clean and present in the head's tree, and the line is in the file | An inline review comment where the line is in the diff, otherwise code text in the body |
| Line | One line of at most 120 characters, with no control characters | Neutralised Markdown |
| Prose | At most 4,000 characters, with no control characters but newline and tab | Neutralised Markdown, under a heading the orchestrator writes |
| File | Its name is one the role template declares ([finding 3](#3-a-plan-does-not-fit-the-result)), and it is Prose of at most 30,000 characters | As Prose |
| Commit message | A subject of at most 72 characters and a body of at most 4,000, holding none of what the paragraph below refuses | Plain text, wrapped by the runner, then the runner's own trailer paragraph |

The sizes are starting values in the schemas. A list has a maximum length in its schema, starting at 30 findings and 5 follow-ups for one result. The File cap leaves room for the orchestrator's heading and marker inside GitHub's limit of 65,536 characters for a body.

**Neutralised Markdown** is the result's text rewritten so that GitHub renders it and acts on none of it:

- A mention of a user or team is broken, so nobody is notified.
- A closing keyword followed by a reference is broken, so a merge closes only the issue the orchestrator names.
- `<!--` is escaped, so the text can neither hide content from the maintainer nor imitate a marker. How a marker is encoded and where it is trusted belongs to [control-plane.md](control-plane.md#review-findings), proposal 2.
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
| Hand-back | Implementers, Debugger | File | The next attempt's brief. Not posted. |
| Plan | Architect | File, with a Choice of planned or mechanical per step | A comment on the issue |
| Verdict, severity | Reviewers, Re-checker, Journey judge | Choice | The review event, or the controller's next step |
| Review summary | Reviewers | Prose | The review's body |
| Finding | Reviewers | Location, Choice and Prose | An inline comment or the review's body |
| Follow-up or planned issue | Reviewers, Implementers, Groomer | Line for the title, Prose for the body, Issue references for what blocks it | A new issue from the App, which the Groomer triages like any other |
| Cause, hypotheses ruled out | Debugger | Prose | A comment on the pull request |
| Issue update | Groomer | Prose, with a Choice of label | A comment or an edit from the App, and a label |
| Answer and reason | Decision | Choice and Line | The Decision's comment |

Three things the roles table lists as returned are not result fields. The pull request number and the gates run are facts the orchestrator holds, and the runner collects journey evidence from the declared output folder, so a result never supplies a number the control plane acts on or a path the runner opens. The Release-notes check's corrections are published text, and the release design assigns them a type from this table when it specifies them.

Automation in the target repository that acts on the text of a comment or a commit message would act on a result's text too, since only GitHub's own interpretations are neutralised here. The target-repository contract ([control-plane.md](control-plane.md#review-findings), proposal 3) therefore requires that no workflow gives authority to text the App posts.

## Open questions

- Commit granularity: one commit per plan step, squashed at merge, or kept?
- Does GitHub credit a `Co-authored-by` line, or honour `skip-checks`, outside the paragraph git parses as trailers? If it does, the commit message constructor also refuses those lines anywhere in the body.
- Which API fields establish the last editor of an issue's title separately from its body, and the account behind a push? The admission rule fails closed until both are confirmed.
- Which text does the merge put on the default branch? The validated commit message is safe there; a message GitHub composes from the pull request's title and body would carry rewritten text into history.
- An agent can read the model credential ([runner.md](runner.md#review-findings), finding 5), and a result or a commit is public once posted. No rule about text closes this; it belongs to the sandbox design.

## Review findings

Each finding is a problem found in review, followed by a proposed resolution. Unless a finding is marked resolved, its proposal is not yet agreed and is not reflected in the text above.

### 1. The delivery job is written for a Go repository with katl's tools

The context pack uses `go list`, the checks use `go test -json`, and the flake list and gates are katl's.

**Proposed.** The target-repository contract in [control-plane.md](control-plane.md#review-findings), proposal 3: the context pack, checks and reports come from commands the target repository configures, against schemas the orchestrator owns.

### 2. Text from issues and PRs reaches a model, and text from a model reaches GitHub

A brief links issue and PR content, and the result supplies the commit message, PR summary and follow-up issues that the control plane then posts.

**Resolved** in [Untrusted text](#untrusted-text), which is part of the text above.

### 3. A plan does not fit the result

Results must fit in 15 lines, the Architect returns a plan with steps, and agents cannot write to GitHub.

**Proposed.** A result is a small JSON document plus files. The role template declares the file names a role may return, the agent writes them to an output folder in `reports/`, the runner collects only declared names within a size cap, and the control plane posts them. The 15-line limit then applies to the JSON alone.

### 4. Review rounds have no limit that leads anywhere but the maintainer

The outer loop sends every blocking review back to a fix, and only an attempt limit stops it. In kindling, [issue #9](https://github.com/katl-dev/orchestrator/issues/9) went through three reviews of [PR #59](https://github.com/katl-dev/orchestrator/pull/59), and each raised a blocker the previous one had not mentioned, until the attempt limit handed the issue to the maintainer. The rounds did not converge because the reviewer reported one problem per pass and the last blocker needed a mechanism no design named; a stronger implementer would have fixed neither.

**Proposed.** A first review reports every blocking finding. A later review gets the earlier review and the diff since its head, checks the earlier findings, and raises a new one only in changed code or for a defect it missed that causes a concrete failure, marked as such. The reviewer returns a third verdict, `design`, when the findings need a decision the issue and designs do not make. That verdict, or a configured number of reviews asking for changes since the last plan, starts the Architect on the rejected head instead of another fix. A reviewer from another family reviews the plan before anyone implements it, the implementer then follows it, and later reviews judge the change against it. Architect attempts have their own limit, and an Architect that finds the decision belongs to the maintainer asks instead of choosing. Kindling implements this ([kindling/README.md](../../kindling/README.md)).

### 5. Rebases spend the implementer's attempts on mechanical work

The agent-boundary table gives a clean rebase to the runner and turns a conflict into a short rebase job, but says nothing of a rebase that applies and no longer builds, or of what review the result needs. In kindling a conflict went to the implementer as one of its attempts, a clean rebase was pushed unchecked so a broken build came back through CI as another, and a resolved head got a full review that reopened review on #9.

**Proposed.** The runner rebases and runs the checks before pushing. A conflict goes to a resolver on a cheap profile that resolves the markers and nothing else; a resolved or clean rebase that fails the checks gets one attempt from a fixer a tier below the implementer, folded into the PR's last commit. Either may answer that the work needs judgment, and the work then goes to the implementer; a fixer that fails leaves the rebase to be pushed as it is and fixed from CI. Neither counts against the implementer's attempts, and both keep the PR's commit message. A head they changed goes to the Re-checker before a full review ([roles.md](roles.md#review-findings), finding 5). Kindling implements this.
