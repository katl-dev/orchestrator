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
| Plans | The issue's document | One comment per plan |
| Reviews, with findings, follow-ups and whether nits are pending, made or dropped | The issue's document | One comment per review on the pull request |
| An author attempt's drafts or follow-ups | The issue's document, in the attempt's record | One comment per attempt whose head was pushed, for every designer attempt and for any other that returned drafts |
| Triage decisions, holds and their statements, releases, and the replan decision kindling records itself to plan an unplanned issue once before triage | The issue's document | The statement comment and the comment saying what blocks the issue; none for the replan decision |
| The request to approve a change, with its change ID, and when it was posted | The issue's document | The comment asking the maintainer to approve |
| Which issue a draft was filed as | The key in the filed issue's body, and the source's document | The filed issue |
| Default-branch spread cursor, pending review, judged levels, coverage, overflow ages, ended names and summaries | The repository's `spread_review` document | Filed corrections with repository origin keys |

Kindling renders its comment displays from stored records. Each display carries a marker that identifies it, including encoded markers used as opaque keys. If a record lacks a published address, a pass searches for the exact marker before posting, so it can find a comment posted before a stop and record its address. The tracker tools and briefs strip markers from text a model reads.

Kindling saves the closure assessment and its attempt entry together before publishing the reason. Once the transfers and pull request disposal are verified, Kindling saves the moved destinations with the closing comment. A parent reads those destinations from the store. For older sub-issues without that record, Kindling still reads the maintainer's legacy `closing` marker with `moved`; kindling never writes `moved` itself.

The key in the body of an issue kindling filed from a draft stays, because filing happens on GitHub and that key is what stops a repeat from filing a draft twice, whatever the store holds. That key is a second source the maintainer can edit: deleting it by hand lets a later pass of the same batch file the draft again, which is the maintainer's to notice, as any duplicate is.

Some of kindling's state lives on the machine outside `kindling.db` and is not part of the store. Each issue's worktree is disposable. The mirror holds a kept ref for unfinished work, while `last-check.md` in the issue directory holds the last failing check report. The ledger holds handovers. Each harness keeps its sessions under `<state_dir>/harness/<name>`, and an attempt resumes a session only when the role's last attempt ended done. A resume whose session files are gone fails as a harness failure, and the attempt after it starts a new session. The tracker's corpus and the status of each issue are held in memory and rebuilt from GitHub and the store on start.

The default-branch spread review advances in first-parent strides. It commits the end, settings, levels, and selected keys together before starting its reviewer, along with the stored keys translated to that end. A restart with a reservation and no started attempt rebuilds evidence from the pinned Git history. Missing history leaves the evaluation waiting for a complete read. If a rewrite removed the cursor, Kindling records the gap and starts from the latest full window, skipping recorded ends. An interrupted started attempt with no recoverable result is settled as unjudged, retaining its known spend. It cannot be retried at that end, and its keys wait for a full window of fresh changes before another judgment. A recorded result is validated against the saved citation and match IDs. Validated answers and their rendered drafts are checkpointed before filing, so a restart resumes filing without calling the reviewer. The filing pass recovers issues by repository origin keys and records intake matches in the repository document. A refusal or a closed cited match stays unfiled. This review has its own slot claimant and disposable read-only checkout under `work/spread-window/`, and neither reserves nor creates an issue numbered zero.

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

An attempt is recorded when it starts. A second signal cancels the jobs while kindling is still running, so each attempt it cuts short is recorded as stopped: an operator's stop, which counts toward the spend cap with the spend its harness reported until then. When kindling starts, an attempt still recorded as running was cut short by an exit that recorded no outcome, such as a crash or a lost machine. It is ended as `abandoned`, with any checkpointed costs and usage retained and the spend marked incomplete. Ordinary attempts count toward the harness-failure limit, so a recurring crash ends the attempts. Kindling drops the nits of an abandoned nit attempt on the next pass. An abandoned attempt did not end done, so its session is never resumed, and no later attempt is priced against its unknown usage.

The issue's spend is derived from attempt costs since the last release,
including known running and suspended costs. Each identity moves between the
running record, suspended round and final ledger exactly once. The sum uses
recorded costs prior to display rounding. It is unaffected by plan or triage
allowances and does not read streams, current prices or GitHub ledger comments.
Reaching the cap prevents another grant and records a spend hold using the
same statement and label machinery as other holds.

## Restart and loss

During a switch drain, a job that reaches a turn or check boundary moves its running attempts into a suspended round in the issue document. The round keeps the attempt identities, sessions, reported spend and finished results, along with the worktree and the head it expects to replace. Startup leaves the round suspended. It ranks ahead of fresh work of the same priority and resumes in place, using any finished result to continue to the next check or turn.

If the worktree is gone, its commit or the observed branch head has changed, or the next job is different, kindling records the attempts as uncharged stops with their reported spend and starts again from the current state. Delivery can apply its kept edits on this path. Published comment addresses come from the store.

Restore a lost store from a backup of `kindling.db` and its WAL file if one was present. A restored store lacks what happened since the backup, and kindling settles that as it settles any stop: records that wait on a side effect are completed from GitHub, attempts that ran since the backup are not counted, their spend is missing from the totals, and the drafts of a head merged since then follow the rule for a head no recorded attempt wrote. That loss is accepted, and nothing guards against it.

If a non-spend hold is raised and released while a round is suspended, the round's cost counts toward the new allowance when adopted after release.

When no backup exists, `run` creates an empty store and kindling starts again. Every issue then starts with fresh attempt, triage and spend allowances. A pull request's head has no recorded writer, so it is reviewed by the first reviewer profile, as with any head whose writer is unknown, and that review may come from the same family as the model that wrote the head: the reviewer's independence is lost for every pull request open at the loss, and the operator who wants it kept closes those pull requests so their issues are worked again. Open issues without a pull request are planned again, and reviews are redone. A design merged with no drafts in the store is Action needed, and the operator files its drafts from the comments, which still show them. Holds survive, because `kindling/action-needed` is a label.
