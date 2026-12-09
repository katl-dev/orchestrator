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

The chosen family leaves one choice of engine. SQLite, which the control plane uses, gives transactions across issues; kindling needs none, because every record belongs to one issue and is written by one job at a time. A directory of JSON documents, one per issue and replaced whole by an atomic rename, needs no dependency, holds the `Ledger` value kindling already serialises, and can be read and corrected with `jq` by the operator a rare failure calls on; a change of format is a step of the version in `store.json` that the code reads and rewrites, as a schema migration would be. Kindling uses the directory.

## The store

The store is the directory `store/` under `state_dir`, outside the disposable `cache/` and the worktrees, so that backing up kindling means backing up that directory. It holds `store.json`, which names the repository the store belongs to and the format version, and `issues/<n>.json` for each issue kindling has recorded anything about. An issue's document holds everything in the second kind of fact above that belongs to that issue, including the reviews of its pull requests, keyed by pull request and head.

A document is written whole: kindling writes a temporary file beside it, syncs it, renames it over the document and syncs the directory, so a stop leaves either the old document or the new one. Within the process, one lock per issue serialises the read-modify-write of its document. The flock on `kindling.lock` keeps a second process out.

`kindling run` creates the store when it has no manifest, so a new installation needs no step of its own. Under `kindling.lock` it creates `issues/` if absent, keeping any document already there, syncs the directory entries, and writes `store.json` last, so an interrupted creation is repeated by the next run. A manifest for another repository or format still makes `run` refuse.

Existing issue documents retain their recorded roles and outcomes. The ledger reads a planner recorded as the architect, a designer recorded as the implementer, and the retired stuck hold. Older usage records retain their recorded spend and session baseline.

Because `store.json` names only the repository, the store is what makes a machine the one that runs kindling: a second machine with its own store would work the same issues with fresh allowances, and nothing detects it. Moving kindling to another machine means moving the store. A rename of the repository, such as the one [human-interface.md](../docs/design/human-interface.md#names) proposes, makes `run` refuse until the operator edits the name in `store.json`.

## Where each piece lives

| State | Source | What GitHub shows |
| --- | --- | --- |
| Issue, pull request, head, CI, labels, links, sub-issues, issue type | GitHub | Itself |
| `kindling/action-needed`, the one label that is state, and `kindling/skip` | GitHub | Itself; the maintainer sets and removes them |
| `kindling/maintainer-merge` | Derived from the pull request's changed paths | Itself, written and never read |
| Closure assessment and the destinations of moved requirements ([issues.md](../docs/design/issues.md#sub-issues)) | The issue's document | The assessment reason and the closing account |
| Attempts: role, profile, session, outcome, rounds, environment, tokens, rates, spend, heads written and rewritten | The issue's document | The ledger comment, a table rendered from the document |
| The writer of each head kindling pushed | The issue's document | Nothing |
| Plans | The issue's document | One comment per plan |
| Reviews, with findings and follow-ups | The issue's document | One comment per review on the pull request |
| An author attempt's drafts or follow-ups | The issue's document, in the attempt's record | One comment per attempt whose head was pushed, for every designer attempt and for any other that returned drafts |
| Triage decisions, holds and their statements, releases | The issue's document | The statement comment and the comment saying what blocks the issue |
| The request to merge a change, and when it was posted | The issue's document | The comment asking the maintainer to merge |
| Which issue a draft was filed as | The key in the filed issue's body, and the source's document | The filed issue |

Kindling renders its comment displays from stored records. Each display carries a marker that identifies it, including encoded markers used as opaque keys. If a record lacks a published address, a pass searches for the exact marker before posting, so it can find a comment posted before a stop and record its address. The tracker tools and briefs strip markers from text a model reads.

Kindling saves the closure assessment and its attempt entry together before publishing the reason. Once the transfers and pull request disposal are verified, Kindling saves the moved destinations with the closing comment. A parent reads those destinations from the store. For older sub-issues without that record, Kindling still reads the maintainer's legacy `closing` marker with `moved`; kindling never writes `moved` itself.

The key in the body of an issue kindling filed from a draft stays, because filing happens on GitHub and that key is what stops a repeat from filing a draft twice, whatever the store holds. That key is a second source the maintainer can edit: deleting it by hand lets a later pass of the same batch file the draft again, which is the maintainer's to notice, as any duplicate is.

Some of kindling's state lives on the machine outside `store/` and is not part of the store. Each issue's worktree is disposable. The mirror holds a kept ref for unfinished work, while `last-check.md` in the issue directory holds the last failing check report. The ledger holds handovers. Each harness keeps its sessions under `<state_dir>/harness/<name>`, and an attempt resumes a session only when the role's last attempt ended done. A resume whose session files are gone fails as a harness failure, and the attempt after it starts a new session. The tracker's corpus and the status of each issue are held in memory and rebuilt from GitHub and the store on start.

## Writes and repeats

A step that ends in a side effect records the whole step in one write before the side effect, and completes the record after it. An author attempt's record, with its drafts, its head and the head's writer, is written as pushing before the push, and as done once the push is acknowledged; its drafts comment is posted only after that, so no comment shows drafts for an attempt that settles as failed. A review or a plan is recorded before its comment is posted. A hold is recorded as raised, with its statement, before the statement comment and the label, and as held once the label is added.

Every record that waits on a side effect is settled by the native fact the side effect produces. A push that returns an error leaves its record pushing, because a push can land and still report an error, and so does a stop between the push and its completion. Any pass that finds an attempt record still pushing with no job running on the issue settles it: done if the issue's branch or its pull request shows the recorded head, failed otherwise. A record whose comment has no address is posted on the next pass as above. A hold still recorded as raised gets its comment and its label, and a held issue whose label is gone was released by the maintainer.

The hold's two states are confused in one window. When kindling stops after adding the label and before recording the hold as held, and the maintainer removes the label before it starts again, the next pass finds the hold raised with no label and adds the label again. The maintainer settles that by removing the label a second time.

The drafts in force when a head merges are those of the attempt recorded as writing that head, following the rebases that rewrote it, together with the follow-ups of the fixer attempts recorded on that change; a later attempt that never wrote the merged head contributes nothing. When no recorded attempt wrote the merged head, as after a store restored from an older backup, a design is Action needed rather than filed from an earlier attempt's drafts, and another issue files the follow-ups of the last review of the merged head and is Action needed only if a recorded attempt on it returned follow-ups, naming them for the maintainer to file or drop.

An attempt is recorded when it starts. A second signal cancels the jobs while kindling is still running, so each attempt it cuts short is recorded as stopped: an operator's stop, which counts toward no limit, with the spend its harness reported until then. When kindling starts, an attempt still recorded as running was cut short by an exit that recorded nothing, such as a crash or a lost machine. It is ended as `abandoned`, with the spend unknown, and counts as a harness failure, so a crash that recurs within one attempt reaches the harness-failure limit instead of restarting the attempt for ever. An abandoned attempt did not end done, so its session is never resumed, and no later attempt is priced against its unknown usage.

## Restart and loss

A restart reads the store and loses only the attempts in flight, which are recorded as stopped or abandoned and started again from what the store and GitHub show. Published comment addresses come from the store.

A store lost with its machine or deleted by accident is restored from a backup of the directory. A restored store lacks what happened since the backup, and kindling settles that as it settles any stop: records that wait on a side effect are completed from GitHub, attempts that ran since the backup are not counted, their spend is missing from the totals, and the drafts of a head merged since then follow the rule for a head no recorded attempt wrote. That loss is accepted, and nothing guards against it.

When no backup exists, `run` creates an empty store and kindling starts again. Every issue then starts with a fresh attempt and triage allowance. A pull request's head has no recorded writer, so it is reviewed by the first reviewer profile, as with any head whose writer is unknown, and that review may come from the same family as the model that wrote the head: the reviewer's independence is lost for every pull request open at the loss, and the operator who wants it kept closes those pull requests so their issues are worked again. Open issues without a pull request are planned again, and reviews are redone. A design merged with no drafts in the store is Action needed, and the operator files its drafts from the comments, which still show them. Holds survive, because `kindling/action-needed` is a label.
