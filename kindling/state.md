# Kindling's state

Status: proposal

This document describes Kindling's local store and how Kindling recovers after a restart or the loss of its store. See the [Kindling README](README.md) for operating instructions. The seter control plane keeps its own state independently in its [control plane store](../docs/design/control-plane.md).

## The requirement

Kindling decides each issue's next step from two kinds of fact. GitHub holds the first kind natively and keeps it whatever kindling does: issues, pull requests and their heads, CI, labels, blocked-by links, sub-issues and issue types, and what the maintainer writes there for kindling to read. The second kind exists only because kindling recorded it: the attempts on each issue with their roles, profiles, sessions, outcomes and spend; the profile whose model wrote each head it pushed; the rebases that rewrote one head into another; the plan in force; the reviews of each head; the drafts and follow-ups each author attempt returned; the triage decisions and holds; and whether the maintainer was asked to merge a change. Only the second kind needs a home, and the attempt limits, the reviewer's independence from the writer, the drafts filed after a merge and the spend reported all rest on it.

Four constraints bound that home. Kindling is one process on one machine for one repository, guarded by the lock in its state directory. It should depend no more than it has to on things on GitHub that can be lost by accident. An operator step is a valid answer to a rare failure. The control plane neither imports nor reads kindling's state.

Storing records in comments would let an accidental edit or deletion change what kindling decides. Kindling signs in as the maintainer, so it cannot distinguish its own comment edits from the maintainer's. Deleting a ledger would reset every limit on the issue and erase the record of which model wrote its heads. A step written across several comments could stop partway through, leaving a record that no pass can complete. A ledger held in one comment would also have to fit GitHub's 65,536-character limit, which would bound the number of attempts an issue could record.

## Approaches

| Approach | Assessment |
| --- | --- |
| Keep the comments as state and harden them by writing each step's records in one comment and checking sizes | Rejected. The maintainer's own edits would remain indistinguishable from kindling's writes, and the size limit would still bound the records. |
| A local store as the source, with GitHub comments rendered from it for people | Chosen. One write records a whole step before its side effect, edits to comments cannot change the record, and the store has no per-comment size limit. The operator can restore a lost store from backup. |
| A local store as the source, with comments kept as a full copy for recovery | Rejected. Two sources can disagree, and the comment representation would need to keep pace with every change to the store. A backup of the state directory gives the operator a way to recover a lost store. |
| State in the repository's Git metadata, such as a state ref or notes on each head | Rejected. Every record would cost a push, so the record written before a side effect would itself be a network write that can fail halfway. |
| Derive the state from native constructs, such as the writer from a commit trailer and reviews from GitHub reviews | Rejected. GitHub does not hold the attempts, sessions, spend or limits, and kindling, acting as the maintainer, cannot submit an approving review of the maintainer's own pull request. |
| The chosen store, with the writer also kept as a commit trailer on each head kindling pushes | Rejected. The trailer would preserve reviewer independence if the store were lost without a backup, but every rebase and every amend by the maintainer would have to preserve the trailer as a second source. |

Kindling uses SQLite so one transaction covers a step across issues. Write-ahead logging (WAL) with `synchronous=FULL` makes committed writes durable. Kindling runs `PRAGMA quick_check` on open and stores the format version in `PRAGMA user_version`. It uses the SQLite driver already required by the repository. Issue documents remain JSON, so the operator can read a document with `sqlite3` and `jq`.

## The store

Kindling keeps `kindling.db` under `state_dir`, outside the disposable cache and worktrees. While the database is open, SQLite can keep committed changes in `kindling.db-wal`. The `store` table names the repository, `issues` holds one JSON document per issue, and `published` indexes the IDs of GitHub comments that Kindling published. The issue's document holds its own records, including reviews keyed by pull request and head. The `spread_review` table holds the repository's default-branch architectural review in a single JSON document.

Kindling commits each write in one transaction, including settlement of all interrupted attempts at startup. A per-issue mutex serialises read-modify-write operations within the process. Publication holds that mutex while it records the result of the GitHub call, with the call outside the database transaction. The flock on `kindling.lock` keeps a second process out.

`kindling run` creates the schema and records its version in one transaction. When it finds a legacy `store/` directory, it imports the documents in that transaction, then moves the directory to `store.imported/`. A failure before the commit leaves the transaction unapplied and the source directory in place. After the commit, a restart uses the recorded version to finish any pending rename without reimporting the documents. If the integrity check fails, `run` refuses to start and names the database file.

Existing issue documents retain their recorded roles and outcomes. The ledger reads a planner recorded as the architect, a designer recorded as the implementer, and the retired stuck hold. Older usage records retain their recorded spend and session baseline.

Store format 5 protects the grant purpose and the recorded ceiling from older
writers. Upgrading preserves the existing documents. The first grant binds
the ceiling dollars and risk class in the same write as its running record.
An existing allowance without a ceiling binds it on observation. The first
risk mark on an ordinary allowance records the risky class and raises the
ceiling if the configured risky value is higher. Release clears that binding.
The outer cap is selected from the current risk class.

First-review and narrowed-replan grants record the sequence, head and stage
with the running attempt. A rebase's resolver and fixer share its source head
and base commit, and the settled push records the successor. After a restart
Kindling uses these records to find the stages still due. Resuming an
interrupted attempt keeps its identity and charge history.

The store belongs to one repository. A second machine with its own store would work the same issues with fresh allowances, so moving Kindling to another machine means moving the store. `run` refuses a repository or format mismatch. After a repository rename, stop Kindling and use `sqlite3` on `kindling.db` to update `store.repository` to the new owner and repository name. Update the repository configuration to match before restarting.

## Where each piece lives

| State | Source | What GitHub shows |
| --- | --- | --- |
| Issue, pull request, head, CI, labels, links, sub-issues, issue type | GitHub | Itself |
| `kindling/action-needed`, the one label that is state, and `kindling/skip` | GitHub | Itself; the maintainer sets and removes them |
| `kindling/maintainer-merge` | Derived from the pull request's changed paths | Itself, written and never read |
| Closure assessment and the destinations of moved requirements ([issues.md](../docs/design/issues.md#sub-issues)) | The issue's document | The assessment reason and the closing account |
| Attempts: role, profile, session, outcome, rounds, environment, tokens, rates, spend, heads written and rewritten | The issue's document | The ledger comment, a table rendered from the document |
| Requirement judgments: author stop, bound issue and comment revisions, PR head, checkout, judge attempt, result and disposition | The issue's document | One decision comment on the issue and a link from its open PR |
| The writer of each head kindling pushed | The issue's document | Nothing |
| Plans, with the default-branch commit the planner read | The issue's document | One comment per plan |
| Reviews, with findings, follow-ups and whether nits are pending, made or dropped | The issue's document | One comment per review on the pull request |
| An author attempt's drafts or follow-ups | The issue's document, in the attempt's record | One comment per attempt whose head was pushed, for every designer attempt and for any other that returned drafts |
| Triage decisions, holds and their statements, releases, and the replan decision kindling records itself to plan an unplanned issue once before triage | The issue's document | The statement comment and the comment saying what blocks the issue; none for the replan decision |
| The request to approve a change, with its change ID, and when it was posted | The issue's document | The comment asking the maintainer to approve |
| Which issue a draft was filed as | The key in the filed issue's body, and the source's document | The filed issue |
| Default-branch spread cursor, pending review, judged levels, coverage, overflow ages, ended names and summaries | The repository's `spread_review` document | Filed corrections with repository origin keys |

Kindling renders its comment displays from stored records. Each display carries a marker that identifies it, including encoded markers used as opaque keys. If a record lacks a published address, a pass searches for the exact marker before posting, so it can find a comment posted before a stop and record its address. The tracker tools and briefs strip markers from text a model reads.

Kindling saves the closure assessment and its attempt entry together before publishing the reason. Once the transfers and pull request disposal are verified, Kindling saves the moved destinations with the closing comment. A parent reads those destinations from the store. For older sub-issues without that record, Kindling still reads the maintainer's legacy `closing` marker with `moved`; kindling never writes `moved` itself.

The key in the body of an issue kindling filed from a draft stays, because filing happens on GitHub and that key is what stops a repeat from filing a draft twice, whatever the store holds. That key is a second source the maintainer can edit: deleting it by hand lets a later pass of the same batch file the draft again, which is the maintainer's to notice, as any duplicate is.

Each issue's worktree is disposable. The mirror holds a kept ref for unfinished work and separate refs for [author checkpoints](#author-checkpoints). The issue directory's `last-check.md` holds the last failing check report. The ledger holds handovers. Each harness keeps its sessions under `<state_dir>/harness/<name>`. A new attempt resumes a session only when the role's last attempt ended done. A resume whose session files are gone fails as a harness failure, and the attempt after it starts a new session. The tracker's corpus and the status of each issue are held in memory and rebuilt from GitHub and the store on start.

The default-branch spread review advances in first-parent strides. It commits the end, settings, levels, and selected keys together before starting its reviewer, along with the stored keys translated to that end. A restart with a reservation and no started attempt rebuilds evidence from the pinned Git history. Missing history leaves the evaluation waiting for a complete read. If a rewrite removed the cursor, Kindling records the gap and starts from the latest full window, skipping recorded ends. When Kindling interrupts a launched review for a p0 issue or a switch to a newer build, it records the cause and spend and keeps the keys reserved. A fresh review starts for the same end when a slot is free. After three interruptions, Kindling settles the end and releases the keys for the next window, preserving their first eligible end and adding no retry delay. A started attempt left without a result after an operator stop or crash is settled as unjudged at that end, retaining its known spend. Its keys wait for a full window of fresh changes before another judgment. A recorded result is validated against the saved citation and match IDs. Validated answers and their rendered drafts are checkpointed before filing, so a restart resumes filing without calling the reviewer. The filing pass recovers issues by repository origin keys and records intake matches in the repository document. A refusal or a closed cited match stays unfiled. This review has its own slot claimant and disposable read-only checkout under `work/spread-window/`, and neither reserves nor creates an issue numbered zero.

The keys of the stored dispositions name files and directories at the cursor. An advance follows them over only the steps since the cursor, in the transaction that moves it, so a restart sees either the old cursor with its names or the new one with its names. The judged level, answer, first eligible end, failure and standing issue move with the key. The cursor stays at a pending review's end until the review settles, so a delayed answer applies to the keys it was asked about and the next advance carries it over later moves. Review ends, evidence identifiers and filing keys never change. A split, a deletion or an emptied directory ends a name. Its record keeps the last revision and the issue but takes no part in selection, and the parts of a split are kept as related names. When the cursor is missing from the history, every stored file and directory name becomes unresolved and qualifying paths are judged afresh. The reviewer is offered the issue of a split's source for its parts, and the issue of an unresolved name for the same path. Neither counts as coverage until an answer cites it.

Upgrading to store format 9 marks the old plain path records for a one-time check against the saved cursor's tree. Kindling retires paths absent there before following any moves and saves this with the next cursor. A restart before that write repeats the check. A history gap instead leaves the names unresolved. The old records have no earlier revision to distinguish a path already reused by the saved cursor.

The spread document stores compact window rows for movement, units and gain
sets, including support and cost coverage. Each correction keeps the original
finding, the observed implementation issues and PRs, the first and last
implementation merges, after-window progress and the eventual comparison or
reason evidence is missing. Design documentation and implementation PRs are
recorded separately. The issue's filed-draft map resolves implementation task
keys to issue numbers, including intake matches. A restart resumes observing
active corrections. Status reads these records from the store without reading
Git history.

## Writes and repeats

A step that ends in a side effect records the whole step in one write before the side effect, and completes the record after it. An author attempt's record, with its drafts, its head and the head's writer, is written as pushing before the push, and as done once the push is acknowledged. Its drafts comment is posted only after the push settles as done. A clean rebase that preserves its review, a nit push or a restoration stages the carried review with the push and records the review when the push lands. A nit edit whose push settles as failed is dropped on the approved head. A finished plan, review, scout report or carried review is stored with its attempt in one write before its comment is posted. A review's checker row is included when a checker ran. A later pass publishes any pending comment without running the model again. A hold is recorded as raised, with its statement, before the statement comment and the label, and as held once the label is added.

Every record that waits on a side effect is settled by the native fact the side effect produces. A push that returns an error stores it while its context is active and leaves the record pushing, because a push can land and still report an error. Cancellation leaves the record pushing without saving a push error. Any pass that finds this record with no job running on the issue restores the staged outcome if the issue's branch or pull request shows the exact recorded head. Otherwise, when there is no saved error, the issue is open and neither it nor its open pull request is held, and the branch still matches the expected lease, Kindling repeats the push of the recorded head from its mirror. An empty lease requires an absent branch. A successful repeat settles the push and queues a fresh observation before publication. A failed repeat also gets a fresh observation before settlement, and a repeat that times out leaves the push eligible to try again.

A push that has yet to land and cannot be repeated settles as `push_failed` with the branch, attempted head, expected lease and saved error, or a note that no push error was recorded. This outcome counts toward no harness limit. A record whose comment has no address is posted on the next pass as above. A hold still recorded as raised gets its comment and its label, and a held issue whose label is gone was released by the maintainer.

A cancelled command gives no failure report. A command that times out gives
a failure report. A re-check or Requirement judge stopped before its turn
leaves no attempt if it has no launch checkpoint.

A Requirement judge checkpoint belongs to the author stop. An interrupted
judge whose checkpoint was stored spends the grant and leaves the conflict
for the maintainer. After a judgment ends, a later pass validates the saved
answer against current admission and the recorded issue and pull request
inputs. The disposition and the decision notice are recorded together. A
restart can publish the notice from that record without judging again. The
release record carries any admitted replacement direction and identifies the
decision it supersedes.
An older unscoped need stays readable in the ledger and reaches the author
on release for a fresh scope classification.

The hold's two states are confused in one window. When kindling stops after adding the label and before recording the hold as held, and the maintainer removes the label before it starts again, the next pass finds the hold raised with no label and adds the label again. The maintainer settles that by removing the label a second time.

The drafts in force when a head merges are those of the attempt recorded as writing that head, following the rebases that rewrote it, together with the follow-ups of the fixer attempts recorded on that change; a later attempt that never wrote the merged head contributes nothing. When no recorded attempt wrote the merged head, as after a store restored from an older backup, a design is Action needed rather than filed from an earlier attempt's drafts, and another issue files the follow-ups of the last review of the merged head and is Action needed only if a recorded attempt on it returned follow-ups, naming them for the maintainer to file or drop.

An attempt is recorded when it starts. A drain cancels other work while running agent turns finish and Kindling saves their results and spend. A second signal cancels the turns too. Each attempt it cuts short is an operator stop with its reported spend. Startup first recovers author checkpoints. Remaining running attempts, including those from older stores without recovery data, end as `abandoned` with known spend marked incomplete. Ordinary abandoned attempts count toward the harness-failure limit. Kindling drops the nits of an abandoned nit attempt on the next pass. An abandoned session is never resumed or used as a pricing baseline.

The issue's spend is derived from attempt costs since the last release,
including known running and suspended costs. Each identity moves between the
running record, suspended round and final ledger exactly once. The sum uses
recorded costs prior to display rounding. It is unaffected by plan or triage
allowances and does not read streams, current prices or GitHub ledger comments.
Reaching the cap prevents another grant and records a spend hold using the
same statement and label machinery as other holds.

## Author checkpoints

Kindling saves each turn of a delivery by the implementer, designer or investigator, including repairs, handover, an author resolving a conflict and the designer's embedded fixer. A crash and a drain use the same suspended round. Waiting for a drain leaves a power loss uncovered. Saving just the answer and checking the worktree's HEAD would pair it with whatever a later fix command happened to leave on disk.

**Before launch.** In the grant write, mark the turn in flight and save its input tree, fresh-session brief and files, round progress and intended consumer of the answer. Include the job kind, expected branch head (including absence), checkout commit, starting tree, plan and issue revision, conflict paths, dependants and any parent result and phase needed to finish the job. A repair replaces the previous continuation only when granted. A crash before that write may repeat the failed check.

**After the turn.** Once the child has exited and the stream has been accounted for, save the output tree. Before validation, reload, fix, check or another launch, replace the in-flight marker in one issue transaction with the result bytes and classified outcome, session handle and usage baseline, launch evidence, cumulative measured spend and the continuation. Preserve attempt identity, role, profile, grant purpose, environment, rounds and limits, previous report, refusal and reload history. A timeout or harness failure keeps its actual disposition. A handover answer goes back to the pending stop with its original reason and report. It cannot be read as another delivery. A fixer's answer completes the designer's check with the designer's drafts still in force.

**Matching the edits.** Use the same private index as an environment snapshot, seeded from HEAD, including modes, deletions and new unignored files. Make a local commit with the checkout commit as parent and pin it under a fresh `refs/kindling/turns/` ref. Flush the mirror's objects and ref to durable storage before committing their identities in SQLite, even for objects already present. A successful Git command alone is insufficient after power loss. This costs a local write and flush at each boundary. Replacing the issue's single kept ref first could destroy the last usable snapshot or a patch still owed to a future attempt. Pushing unchecked work would expose it on the issue branch.

The mirror lives on one filesystem. Use [syncfs](https://man7.org/linux/man-pages/man2/syncfs.2.html) on it outside the SQLite transaction. The flush can include other writers' data, but covers reused objects and directory entries without tracking which Git invocation created them. [Git's per-component flush settings](https://git-scm.com/docs/git-config#Documentation/git-config.txt-corefsync) apply when components are created or modified.

Only the database selects a snapshot. A crash before its commit leaves the preceding state authoritative. Release superseded refs after commit and sweep unreferenced turn refs at startup under the single-process lock before starting jobs. On an uncertain write, reread before cleanup. On a snapshot error save known usage and an explicit unusable continuation if possible and stop the job. Never advance to checks on a failed checkpoint.

**Ownership.** While active, the continuation accompanies the running identities in the issue document. On drain or startup move them together into suspension, ahead of abandonment. Adoption moves both back in one write before touching the checkout. Each identity has one spend owner throughout. Keep the continuation through checks and local commits until replaced by the next launch, a terminal record or staged push in the same transaction that records that transition. Settling an embedded fixer advances the parent to the saved check outcome and checked tree in that write, so replay cannot call the fixer twice. Once pushing, only push settlement can advance the job.

**Replay.** Apply normal admission, hold and ceiling rules. Reobserve the job, role, plan, issue revision and expected branch head. For matching work, recreate the disposable checkout at the saved parent, restore the snapshot as uncommitted edits and verify the resulting tree ID before use. A missing or dirty checkout is harmless. Rebuild the environment from the restored source. Feed a completed answer through its usual validation and remaining steps without a grant, charge or round increment. Repeat an interrupted check from the start, including path checks and configured fixes. Only a real failure can lead to another repair under the remaining limits. A later turn can use the saved session and baseline under normal resume rules. Replay itself needs no session files.

An in-flight marker means completion is unknown. Discard partial edits, session and baseline for that launch. Retry just that turn from its saved input with the fresh brief on the same profile and grant, retaining earlier results, known charges and an incomplete usage flag. Resuming an interrupted session could include unrecorded work and usage. A crash between the model finishing and the checkpoint committing can therefore cost one whole launch per active job, including unreported spend. Reconstructing a result from a partial stream cannot establish which edits belong to it.

On changed inputs or a missing or mismatched snapshot, record the reason and retire the round as an operator stop with known spend. Reobserve before any fresh grant. Ordinary kept work remains available under its own rules. Loss of the mirror can cost the whole attempt. A transient read error waits for retry. For a persistent storage fault or stale Git lock the operator repairs the store or mirror with Kindling stopped.

**Counting exits.** An active checkpoint left at startup proves interruption, without identifying the cause. It neither advances the profile nor consumes or resets the harness-failure streak. Count one interruption per active delivery in the same transaction that removes it from running. A second unclean exit on that delivery, even in a check or a later turn, ends its attempts as stops and raises Action needed with the phase and known spend. Persist the pending hold before allowing any further dispatch. A drain, another startup while suspended or a second identity in the same job adds nothing. Carry the count across adoption and drains until the delivery settles. This allows one automatic recovery and bounds even a job that repeatedly brings down Kindling without reporting usage. Two unrelated outages during that job can require a maintainer release. A recorded harness failure still follows the ordinary failure rule.

For [#1469](https://github.com/katl-dev/orchestrator/issues/1469), starting the second check implies the repair's `done` and edits were committed together. On unchanged inputs the 19:19 restart would rerun that check with the original attempt and profile and $1.21 recorded once. It would avoid the $4.79 replacement. Whether the check would pass or later work would reach the $5 ceiling is unknown.

Kindling's exclusive lock lets it decide locally who can continue. The [seter runner](../docs/design/runner.md#runner) must also establish that it still owns the lease. Adopting a surviving unit covers a process restart. After a reboot there may be no unit, and pushing after a passing round protects only earlier rounds.

## Restart and loss

Startup leaves suspended rounds intact. They rank ahead of fresh work of the same priority. For jobs without author checkpoints, an operator or switch drain saves the attempt identities, sessions, reported spend and finished results with the worktree location and expected head. These rounds resume in place. A cancelled check runs again, and a staged push or pending publication is recovered from the store.

For these older or other rounds, if the worktree is gone, its commit or the observed branch head has changed, or the next job is different, Kindling records the attempts as uncharged stops with their reported spend and starts again from the current state. Delivery can apply its kept edits on this path. Published comment addresses come from the store.

Restore a lost store from a backup of `kindling.db` and its WAL file if one was present. A restored store lacks what happened since the backup, and kindling settles that as it settles any stop: records that wait on a side effect are completed from GitHub, attempts that ran since the backup are not counted, their spend is missing from the totals, and the drafts of a head merged since then follow the rule for a head no recorded attempt wrote. That loss is accepted, and nothing guards against it.

If a non-spend hold is raised and released while a round is suspended, the round's cost counts toward the new allowance when adopted after release.

When no backup exists, `run` creates an empty store and kindling starts again. Every issue then starts with fresh attempt, triage and spend allowances. A pull request's head has no recorded writer, so it is reviewed by the first reviewer profile, as with any head whose writer is unknown, and that review may come from the same family as the model that wrote the head: the reviewer's independence is lost for every pull request open at the loss, and the operator who wants it kept closes those pull requests so their issues are worked again. Open issues without a pull request are planned again, and reviews are redone. A design merged with no drafts in the store is Action needed, and the operator files its drafts from the comments, which still show them. Holds survive, because `kindling/action-needed` is a label.
