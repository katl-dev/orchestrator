# Spike 65: what GitHub reports about editors, pushers and merge text

## Question

[delivery.md](../design/delivery.md#untrusted-text) admits text only when a trusted account wrote it, and it treats every result as hostile on the way out. To apply both rules, the design needs four facts about GitHub:

1. **Editors.** Which API fields give the last editor of an issue's title, an issue's body and an issue comment? The issue comment was added in a comment on #65 because the recovery design (#74) reads an attempt ledger as the App's only while the App last edited each of its comments.
2. **Pushers.** How does GitHub identify the account that moved a ref to a head?
3. **Directives.** When does GitHub act on `Co-authored-by` and on CI-skip directives in a commit message? Must the commit message constructor refuse them anywhere in the body, or only in a trailer block?
4. **Merge text.** Where does a merge get its commit message, for a direct merge and for GitHub's native merge queue?

The issue is done when experiments in a private repository with a GitHub App answer these questions, the delivery design names the API fields, and the design says whether the constructor refuses co-author and skip-check lines anywhere in the body.

## Answer

The question is **answered**. The maintainer supplied the experiments, which ran in private `katl-dev/queue-lab` with the maintainer's account and the repository-scoped GitHub Actions App as the second identity. The delivery design already records the results, through #369. This investigation adds a local Git experiment and GitHub's public reference, and both agree with the maintainer's results.

1. **Editors.** Each field has its own record:
   - **Issue title:** the latest `RenamedTitleEvent` in `Issue.timelineItems`. Its `actor` is the editor and its `createdAt` is the time of the edit.
   - **Issue body:** `Issue.editor` and `Issue.lastEditedAt`.
   - **Issue comment:** `IssueComment.editor` and `IssueComment.lastEditedAt`. `PullRequestReview` and `PullRequestReviewComment` expose the same two fields.
   - **Unedited text:** `editor` is empty, so use `author` and `createdAt`.

   A human edit and an App edit each changed the editor while `author` stayed the original author, so the author alone does not show who last wrote the text. Compare accounts by the stable ID of the `User` or `Bot`. `Issue.updatedAt` is not a field-edit time, because a new comment also advances it.
2. **Pushers.** Use REST `GET /repos/{owner}/{repo}/activity`, which returns `actor.id`, `ref`, `before`, `after` and `activity_type`.
   - `activity_type` is `push` for a normal push and for a fast-forward ref update over REST, `force_push` for a forced rewind and `branch_creation` for a new branch.
   - Take the latest ref-changing entry for the exact ref, and use its actor only if its `after` equals the observed head.
   - A human and the App each moved the same ref to the same SHA. An older entry that names the SHA therefore cannot say who moved the ref there most recently.
   - The SHA comparison establishes only that the entry GitHub returned moved the ref to the observed head. It does not establish that this entry is the latest move. Suppose a trusted account moves the ref to A, then another account moves it away and back to A. If the activity response lags behind those two moves, it still shows the trusted account's move to A, the SHA check passes, and the head is attributed to the wrong account. No experiment measured how current the endpoint is, so this rule alone does not establish who last moved a ref. The design's head-attribution rule has the same gap, and the design follow-up below carries it.
3. **Directives.**
   - GitHub credited a co-author from a final `Co-authored-by` line attached to a prose paragraph. `git interpret-trailers --parse` finds no trailer in that message.
   - In the `skip-checks` cases tested, Actions still ran when the line was embedded in prose or separated by one blank line. A final trailer preceded by two blank lines suppressed Actions. `[skip ci]` in the subject also suppressed Actions.
   - GitHub's co-author detection is wider than Git's trailer grammar, and its skip behaviour depends on blank lines that Git can collapse. The commit message constructor therefore refuses `Co-authored-by` and `skip-checks` anywhere in the subject and body. The design now says so.
4. **Merge text.**
   - **Direct merges:** a direct REST squash takes explicit `commit_title` and `commit_message`, including an explicitly empty body. Without them, the repository's settings choose PR text, the source commits or a blank body. A merge commit can take PR text, and a rebase keeps the source commits' messages.
   - **Native queue:** `enqueuePullRequest` has no message fields. With the squash settings `PR_TITLE` and `PR_BODY`, the queue's squash commit on the default branch took the PR title with its number and the PR body.
   - **Consequence:** on the direct path, delivery sends the validated message explicitly with `sha` set to the reviewed head. On the queue path, it validates the PR title and body as commit-message input before publishing them. It also checks the target's merge settings and reads the text back before enqueueing.

## Evidence

### Maintainer-supplied experiments (queue-lab)

The maintainer supplied this evidence in #65's results section and in pull request #369. Both were read on 2026-12-09. `katl-dev/queue-lab` is private, and this sandbox had no token for it, so the fixtures were not reopened here.

- **Setup**, from #65:

  > "The experiments ran in private `katl-dev/queue-lab` with the maintainer account and the repository-scoped GitHub Actions App. Direct merge tests ran on isolated branches. GitHub rejected a temporary native queue ruleset, so the native squash result comes from an existing queue-lab merge into `main`. The original merge settings were restored and `main` stayed at its original SHA."

- **Editors** ([fixture: queue-lab#89](https://github.com/katl-dev/queue-lab/issues/89)):

  > "Use the latest `RenamedTitleEvent.actor` and `createdAt` for issue title edits, `Issue.editor` and `lastEditedAt` for issue body edits, and `IssueComment.editor` and `lastEditedAt` for comment edits. Human and App edits changed these editor fields while the original author stayed the same."

- **Pushers** ([fixture: queue-lab Actions run 48359397108](https://github.com/katl-dev/queue-lab/actions/runs/48359397108)):

  > "Repository activity reports `actor.id`, `ref`, `before`, `after` and `activity_type`. Use the latest ref-changing event for the exact ref and require its `after` to match the observed head. Human and App writes could move the same ref to the same SHA, so older matches cannot establish who last moved it."

- **Directives** ([co-author fixture: commit 81a4169a1479](https://github.com/katl-dev/queue-lab/commit/81a4169a1479f9caab79e3a90675fe9d1e10dab4), [workflow control: queue-lab#101](https://github.com/katl-dev/queue-lab/pull/101)):

  > "GitHub credited a final `Co-authored-by` line attached to a prose paragraph even though Git parsed no trailers. In the tested `skip-checks` cases, an embedded line and a line separated by one blank line both allowed Actions to run. A final trailer preceded by two blank lines suppressed Actions."

- **Merge text** ([direct squash: queue-lab#90](https://github.com/katl-dev/queue-lab/pull/90), [native queue: queue-lab#84](https://github.com/katl-dev/queue-lab/pull/84)):

  > "Direct squash accepts explicit `commit_title` and `commit_message`. The native queue's `PR_TITLE` and `PR_BODY` settings copied PR text into the squash commit on `main`, so the control plane must validate that text before enqueueing."

- **Design change.** The fields and the refusal are recorded in `docs/design/delivery.md`, merged through #369. The section [What a model may read](../design/delivery.md#what-a-model-may-read) has the title, body, comment and push fields. The paragraph "The commit message constructor refuses text that would need rewriting" says:

  > "It scans the whole supplied subject and body for `Co-authored-by` and `skip-checks`."

### Local experiment: Git's trailer parser

This experiment ran on 2026-12-09 in `/tmp/tr` with `git version 2.56.1`. It reproduces the half of the co-author finding that does not need GitHub: Git sees no trailer in a final `Co-authored-by` line attached to prose, or in an embedded `skip-checks` line. A constructor that only checks parsed trailers would therefore pass a message that GitHub credits with a co-author.

```
$ printf 'Fix the thing\n\nSome prose about the change.\nCo-authored-by: Mallory <m@example.com>\n' > m1
$ git interpret-trailers --parse m1
                                  # (no output: no trailers)
$ printf 'Fix the thing\n\nSome prose.\n\nCo-authored-by: Mallory <m@example.com>\n' > m2
$ git interpret-trailers --parse m2
Co-authored-by: Mallory <m@example.com>
$ printf 'Fix the thing\n\nSome prose.\nskip-checks: true\nmore prose\n' > m3
$ git interpret-trailers --parse m3
                                  # (no output: no trailers)
```

### GitHub's public reference

All of these pages were read on 2026-12-09.

- [GraphQL reference: Issues](https://docs.github.com/en/graphql/reference/issues), on `Issue` and the `Comment` interface:

  > "editor: The actor who edited the comment." "lastEditedAt: The moment the editor made the last edit." "author: The actor who authored the comment." "userContentEdits: A list of edits to this content."

- The same page, on `RenamedTitleEvent`:

  > "Represents a renamed event on a given issue or pull request." "`actor` … Identifies the actor who performed the event." "`createdAt` … Identifies the date and time when the object was created."

  `Comment.editor` covers only the body, so the title editor needs this separate event. That agrees with the maintainer's finding.

- [REST: List repository activities](https://docs.github.com/en/rest/repos/repos#list-repository-activities):

  > "Lists a detailed history of changes to a repository, such as pushes, merges, force pushes, and branch changes, and associates these changes with commits and users."

  The response fields `before`, `after`, `ref`, `actor` and `activity_type` are all required. `activity_type` takes the values `push`, `force_push`, `branch_deletion`, `branch_creation`, `pr_merge` and `merge_queue_merge`.

- [Skipping workflow runs](https://docs.github.com/en/actions/managing-workflow-runs-and-deployments/managing-workflow-runs/skipping-workflow-runs):

  > "The trailers section should be included at the end of your commit message and be preceded by two empty lines." "By default, Git automatically removes consecutive newlines."

  The same page lists `[skip ci]`, `[ci skip]`, `[no ci]`, `[skip actions]` and `[actions skip]`. Requiring two blank lines matches the maintainer's observation that one blank line did not skip. The documented rule and Git's own newline handling disagree, which is a reason not to trust a narrower check.

- [REST: Merge a pull request](https://docs.github.com/en/rest/pulls/pulls#merge-a-pull-request):

  > "`commit_title`: Title for the automatic commit message." "`commit_message`: Extra detail to append to automatic commit message." "`sha`: SHA that pull request head must match to allow merge."

## Not established

- **A fresh native-queue run.** GitHub rejected the temporary queue ruleset, so the native-queue result comes from an earlier merge into queue-lab's `main` and not from a controlled run. The PR-text behaviour under `PR_TITLE` and `PR_BODY` is therefore observed once. Whether the queue appends `Co-authored-by` lines from the source commits was not isolated. Delivery's source commits carry only messages the constructor validated, so this does not change the design. A queue ruleset on a repository where GitHub allows one, merging a PR whose source commits carry a co-author line, would establish it.
- **Activity API freshness and retention.** No test measured how soon a push appears in `/activity`, whether a response can omit recent moves, or how long entries remain. The SHA comparison does not make a lag safe. A lag that hides only the newest move to a different SHA fails the comparison and delays admission. A lag that hides a move away from the head and back to it passes the comparison, because the hidden moves end at the same SHA. The entry then names the account that moved the ref to that SHA earlier, not the one that moved it last. Only GitHub documentation guaranteeing that the endpoint is read-after-write consistent would establish freshness. An experiment can only bound it from one side. Suppose a ref is moved A → B → A under two accounts and `/activity` is read immediately and repeatedly. A response that omits the later moves proves that lag happens, and so that the SHA comparison is unsafe. Responses that are fresh in every trial show only that those trials saw no lag. They give no guarantee under other load or timing, so no number of passing trials justifies trusting the endpoint for admission. The fix need not depend on the endpoint at all: attribution could check the entry against a record whose freshness the control plane can establish. Follow-up 1 names candidates.
- **Other skip spellings and placements.** Only `skip-checks` placements and `[skip ci]` in the subject were tested. The design's refusal of CI-skip directives anywhere covers the other documented spellings without needing their exact rules.
- **Review edits.** No experiment edited a `PullRequestReview` or a `PullRequestReviewComment`. The design relies on these types exposing the same `editor` and `lastEditedAt` fields, which the GraphQL schema shows they do.

## Follow-ups

1. **Design: establish that the activity entry used for head attribution is current** (`head-attribution-activity-freshness`, design). It blocks #67, which implements pusher attribution for admission. No earlier follow-up must land first.

   [delivery.md](../design/delivery.md#what-a-model-may-read) admits a head's diff, check reports and CI logs when GitHub's record of the push names a trusted account. The record it uses is the latest `/activity` entry for the ref whose `after` matches the head. As set out under Not established, a stale response can pass that check after an untrusted account moves the ref away and back. The design must decide how attribution knows that the entry is the latest move. Candidates:
   - Match the entry's `before` and `after` against heads the control plane observed. This alone does not establish freshness, because polling can miss a move that returns to the same SHA. Suppose the control plane observes X, then A after a trusted X → A update. Another account then moves A → B → A between polls. The last two observed heads are still X and A, so a stale X → A entry passes both comparisons. This candidate is sound only with evidence that no move happened between observations, such as a complete, gap-free record of every move of the ref, and polling cannot supply that evidence.
   - Attribute from push webhooks (`pusher`/`sender` with `before`/`after`), which #27 receives, and leave the text unadmitted when a delivery is missing. The same caveat applies. If both deliveries of an A → B → A pair are lost, the remaining deliveries chain without a gap. This candidate therefore also needs a way to show that no delivery was lost, such as GitHub's delivery log for the hook.
   - Admit only heads the store records as pushed by a runner under a lease, and drop GitHub's record as an admission source.

   Whichever is chosen, a case that cannot be established leaves the text unadmitted.

The rest of the work needs no new issue. The design records the other findings, and the existing dependants already carry the implementation, as #65 itself states:

- #66 validates the whole commit message, including the refusal of `Co-authored-by` and `skip-checks` anywhere in it.
- #67 implements editor and pusher attribution with the fields above and uses them for admission. Its pusher attribution waits on follow-up 1.
- #36 sends the explicit message and `sha` for a direct squash. For the native queue, it checks the `PR_TITLE` and `PR_BODY` settings and reads back the validated PR text before enqueueing.
- #27's cached resync keeps what admission needs. Under the design, that now includes comment editors and the latest ref activity, as well as title and body editors and label events. This is a reading of #27's own scope, not new work. If follow-up 1 chooses push webhooks, #27 must also keep the push deliveries. #27 can take that on once the decision lands, so the follow-up does not block #27.
