# Kindling's GitHub App

Status: proposal

This document describes how kindling signs in to GitHub as its own GitHub App instead of as the maintainer, and what follows from that for its identity, for the logins it trusts, and for how a change to kindling is approved and merged. See the [Kindling README](README.md) for operating instructions and [state.md](state.md) for its store. The orchestrator's own Apps are designed in [runner.md](../docs/design/runner.md#pushes-and-fencing) and [deployment.md](../docs/design/deployment.md).

## The requirement

Kindling reads and writes the repository it develops through one client in `kindling/internal/github`, and pushes through `git` in its workspace. Both run with the maintainer's `gh` sign-in, so everything kindling does on GitHub is recorded as the maintainer's own: its pull requests, comments, filed issues, labels and merges. Three consequences follow, and they are why the maintainer wants kindling to act as itself.

- GitHub cannot tell kindling's writes from the maintainer's, so neither GitHub's history nor a ruleset can separate them.
- The maintainer cannot approve kindling's pull requests, because GitHub does not let an author approve their own. Their merge is therefore the only approval a change to kindling can get, and every such merge has to be done by hand at a moment kindling does not control, which is the gap the README names under Known gaps: a merge by hand can land on a default branch CI never saw with the change.
- Kindling holds a credential with every right the maintainer has, on every repository they can reach, where it needs a few rights on one repository.

The constraints are those of the rest of kindling: one process on one machine for one repository, agents that hold no authority, a credential that never enters a sandbox, and an operator step as a valid answer to a rare failure.

## Approaches

| Approach | Assessment |
| --- | --- |
| Keep the maintainer's `gh` sign-in | Rejected. It keeps all three consequences above. |
| A fine-grained personal access token of a second, machine user account | Rejected. A machine account is a seat to manage, its token is a standing secret that lasts until it is rotated by hand, and it gains nothing an App does not give. |
| Share the orchestrator's App | Rejected. The orchestrator's private key lives in the cluster's secret store and its App is installed on `katl-dev/katl` with the authority to move branches and merge there. Kindling runs on a laptop, so sharing the App would put a key that acts on katl on that laptop. Sharing would also make the control plane read kindling's objects as its own, since the control plane trusts a marker by its author ([control-plane.md](../docs/design/control-plane.md#repeated-github-writes)), while the two keep different stores and formats. Nothing needs the identity to carry over: the orchestrator neither reads kindling's store nor continues its records. |
| Kindling's own App, with the maintainer's `gh` sign-in kept as a fallback | Rejected. Kindling recognises its own markers and filed issues by their author, so an identity that changes from one start to the next, depending on which credential was found, would make it miss its own writes and repeat them. |
| Kindling's own App, installed on the one repository it develops, and no fallback | Chosen. |

## The App and its installation

The maintainer registers one GitHub App for kindling, owned by the organisation of the repository it develops, with no webhook, and installs it on that repository alone. Kindling never receives events; it polls, as it does now.

The App is granted the repository permissions kindling's writes need, and nothing at organisation or account level:

| Permission | Access | What kindling does with it |
| --- | --- | --- |
| Contents | Read and write | Fetches and pushes branches, deletes the branch of a closed pull request, and merges pull requests |
| Pull requests | Read and write | Opens pull requests, takes them out of draft, comments on them, sets their labels and reads their reviews |
| Issues | Read and write | Reads, files, comments on, labels, closes and types issues, and writes their sub-issue and dependency links |
| Workflows | Read and write | Pushes a change that edits a file under `.github/workflows/`, which GitHub refuses from an App without it |
| Actions | Read | Reads the workflow runs, jobs and logs of a head and of the default branch |
| Metadata | Read | Required by GitHub for every App |

Merging is among these rights and cannot be left out: GitHub merges through the contents permission that pushing also needs. What kindling may merge is decided by its code ([Approval and merging](#approval-and-merging)), and a ruleset can add a check from outside the process.

Pushes and merges by an App trigger the repository's workflows, unlike those made with a workflow's own `GITHUB_TOKEN`, so CI runs on kindling's heads as it does now.

## The token

Configuration names the App's ID and the path of its private key, beside the repository:

```toml
[github]
app_id = 123456
private_key = "~/.config/kindling/app.pem"
trusted = ["<the maintainer's login>"]
```

The `trusted` list is described under [Trusted logins](#trusted-logins).

At start kindling reads the key into memory and refuses to run when the file is readable by its group or by others, or lies under `state_dir`, whose worktrees and caches attempts see. It signs a JSON Web Token with the key, valid for at most ten minutes, finds the App's installation on the configured repository, and exchanges the JSON Web Token for an installation token narrowed to that one repository. The token lasts an hour.

The client in `kindling/internal/github` owns the token, and it is the only code that mints, holds or refreshes one. Every request, REST and GraphQL alike, takes the current token from it; when less than ten minutes remain, the next request mints a new one first, so no call starts on a token that may expire during it. A request that GitHub answers with 401 mints a new token and is repeated once, which covers a clock that drifted or a token revoked by hand. Minting is safe to repeat: GitHub issues a new token each time and the old one simply expires.

`git` gets the same token from the client. Each `git` command that reaches GitHub runs with a credential helper given on its command line that prints the token from that `git` process's own environment, and kindling puts the current token there for that one command. The token is never written to the mirror's configuration or to any file, and never appears in a command line. No command that runs in a sandbox gets it.

There is no fallback to the maintainer's `gh` sign-in. Kindling refuses to start without the `[github]` table, and no longer needs `gh` on `PATH`. The maintainer keeps their own `gh` for their own use, such as merging by hand.

## Identity

Kindling acts as the App's bot account, `<slug>[bot]`. It reads the slug from the App endpoint with a JSON Web Token, then reads the bot account's login and ID from the users endpoint with an installation token. Kindling logs both at start.

Kindling's commits are made under the bot account's identity, `<slug>[bot]` with the address `<id>+<slug>[bot]@users.noreply.github.com`, which GitHub links to the bot account. The history then records that kindling, not the maintainer, wrote a change, and it no longer depends on the identity configured in `git` on the machine that runs kindling.

The slug changes when the App is renamed, and with it the login. Renaming the App is therefore a switch of identity like the one below, done with kindling stopped.

**Objects written before the switch.** The store holds kindling's records and the addresses of the comments it published, so most of what kindling wrote as the maintainer needs no reading back. What it still recognises on GitHub by author is its own marker: the draft key in the body of an issue it filed, which keeps a repeated filing from opening the issue again and marks the issues triage opened; and a display comment whose address the store lacks after a stop. Kindling accepts these markers in an object authored by its bot account or by a trusted login, permanently. The maintainer's login, which kindling ran as until now, is in the trusted list, so the issues and comments it wrote before the switch keep counting as its own and the switch needs no window, no migration and no second configured identity. Accepting a trusted login's authorship grants nothing new: a trusted login can already hold, release, close and file anything, and a marker cannot reach GitHub in text a model wrote, because posted text has its markers neutralised.

Kindling reads a `closing` marker on a sub-issue closed as not planned from comments by logins explicitly listed in `github.trusted`. See [where Kindling keeps moved-work records](state.md#where-each-piece-lives).

## Trusted logins

Configuration names one list of GitHub logins kindling trusts, `[github] trusted`, and no other setting names a person. Kindling refuses to start when the list is empty. Every listed login is trusted alike for each of the four decisions kindling makes from an author:

| Decision | Who decides it |
| --- | --- |
| Whose issues and comments may reach a model | Kindling's bot account and every trusted login |
| Whose origin keys and display markers count as kindling's own | Kindling's bot account and every trusted login |
| Whose `closing` marker on a sub-issue closed as not planned counts | Every login listed in `github.trusted` |
| Whose approving review approves a change to kindling's own paths | Every trusted login, never the bot account |

**One list, not roles.** The maintainer asked for the configuration to take one list of logins to trust ([#419](https://github.com/katl-dev/orchestrator/issues/419)). A list split into roles, one maintainer who alone may approve or close and further logins whose text is only admitted, would guard against a login trusted with less than everything. That guard buys little: a login whose text reaches a model already steers what the agents write, kindling's own code included. Kindling has one maintainer, so the list normally holds their login and perhaps a second account of theirs, and a login the maintainer would not trust with an approval does not belong in it. What the shape gives up is admitting someone's issues without letting them approve; the maintainer gets that by filing such an issue under their own login.

**Kindling's own account.** The bot account is always admitted and its markers always count as its own, without being listed. The issues it files, from drafts, follow-ups, triage and failures on the default branch, are work it must select and plan, and their text was written by roles whose results kindling already checked. Its display comments carry markers and stay out of briefs as they do now. A `closing` marker from the bot on a sub-issue closed as not planned counts only when the bot login is explicitly listed in `github.trusted`. Approval comes from people, and GitHub rejects an author's approval of its own pull request.

**Configured, not derived.** The App's owner is an organisation, and nothing an installation token can read names the people who lead the repository.

**A list that changes.** The list is read at start, like the other settings a reload cannot change. Removing a login stops its later text reaching a model and its later reviews counting. Markers in objects it authored stop counting as kindling's own, so a draft key in an issue that login filed may let the draft be filed again, which is the maintainer's to notice, as any duplicate is.

## Approval and merging

Kindling's own reviews remain displays rendered from its store. A GitHub review by the bot account could not approve anyway, since the bot opened the pull request, and the reviews kindling decides from are those in its store.

**What kindling merges.** Kindling merges what it merges now: a pull request that changes none of its own paths, once it is approved by its reviewer, green and up to date, guarded by its head commit. It also merges a pull request that changes its own paths, under the same conditions, once the maintainer has approved that change. The maintainer's merge by hand remains a valid approval, and kindling closes the issue after it as after any merge.

**What counts as the maintainer's approval.** The maintainer's approval is that of any trusted login. Each trusted login's latest review on the pull request that approves or requests changes is its verdict, and the change is approved when at least one verdict approves it and none requests changes. A verdict approves the change it was given on when that review's state is approved and either its commit is the head, or the head's change is the same as that commit's change. Two changes are the same when their diffs against their merge bases with the default branch are identical. A clean rebase onto a moved default branch keeps the diff and so keeps the approval; a rebase the resolver or the fixer changed, and any head the author changed, does not, and the maintainer is asked again. The approval is read from GitHub's reviews on every pass and is never recorded as state, so a review a trusted login dismisses or follows with a request for changes withdraws it.

The check still reads the diff and never a label: whether the pull request touches kindling's own paths is decided from its changed paths on the head that would merge, as now. The code that decides is the build the maintainer started, which they merged.

**What the maintainer is asked.** `kindling/maintainer-merge` keeps its meaning: a display that the pull request changes kindling's own paths, written from the diff and never read. When such a pull request is approved by kindling's reviewer, green and up to date, kindling takes it out of draft and posts one comment asking the maintainer to approve it, with an approving review, and saying that kindling then merges it; merging it by hand is named as the other way. The comment is keyed by the author attempt and the change, so a rebase that keeps the change posts nothing further and one that alters it asks again. A request for changes in a review by a trusted login, or a comment by a trusted login after the ready comment, sends the head back to the author with what they wrote, as a comment does now.

**Why the approval replaces the merge.** It keeps the property the maintainer's merge gave: no change to the code kindling runs from reaches the default branch without the maintainer having read and accepted that exact change. A person stands there at all because this code and these instructions run outside the sandbox with kindling's authority, so a review by a model is not enough for them, and a finished, checked and reviewed change is the cheapest one to read. It removes the cost the merge carried: the maintainer no longer has to merge at a moment when the pull request is current, and kindling stays the only merger on the repository, so it merges what CI ran on the up-to-date head. A merge by hand still works and still has the old gap.

| Considered for the approval | Outcome |
| --- | --- |
| An approval counts only on the exact commit it was given on | Rejected. Every movement of the default branch would ask the maintainer again for a change they already read. |
| An approval carried across any rebase | Rejected. A rebase that the resolver or the fixer changed is a change the maintainer has not read. |
| Auto-merge turned on once the approval covers the head | Rejected. Auto-merge outlives the head it was turned on for, so the head that merges could be one the approval does not cover. |
| The approving review, read on every pass and carried while the diff is unchanged, with the merge by hand kept | Chosen. |

| Considered for the waiting pull request | Outcome |
| --- | --- |
| The issue becomes Action needed until the maintainer answers | Rejected by the maintainer. `kindling/action-needed` is terminal, so the pull request fell behind while it waited, and the maintainer removed the label once for every movement of the default branch. |
| Kindling keeps rebasing under `kindling/action-needed` | Rejected. It makes that label mean "nothing happens, except sometimes". |
| Only the comment, with no label | Rejected. A comment cannot be filtered on, so the maintainer could not list what waits for them. |
| The label decides: kindling merges whatever does not carry it | Rejected. Removing a label, or kindling failing to set it, would then be all it takes to merge a change to kindling. |
| A display label set from the diff, the regular flow kept, and one notifying comment when ready | Chosen. |

**A check from outside the process.** The maintainer may add a ruleset that requires a code owner's review on kindling's own paths, with the maintainer as code owner and the App not on its bypass list. GitHub then refuses kindling's merge of such a pull request without the maintainer's approval whatever the running build does. Kindling neither requires nor reads such a ruleset. It would protect against a running build that does not enforce the rule and against a leaked App key. A ruleset that dismisses an approval on every push asks the maintainer again after each rebase, which kindling's own rule does not.

## Containment

The private key sits outside every sandbox, as the `gh` sign-in does now. An attempt runs in its own PID namespace with an empty home directory and sees only its worktree, its harness's sign-in and `/nix/store`, so it can read neither the key file, nor kindling's memory, nor the environment of a `git` command kindling runs. The tracker tools read GitHub with kindling's token in kindling's process, and an attempt reaches them through their own bearer token as now.

The key acts only on the one repository the App is installed on, with the permissions above. A leaked key is revoked in the App's settings and replaced by a new one; an installation token leaked with it expires within the hour.

## The orchestrator

The orchestrator keeps its own Apps ([runner.md](../docs/design/runner.md#pushes-and-fencing)). It never develops this repository ([target-repository.md](../docs/design/target-repository.md#requirement)), so it never takes over from kindling here, and kindling's App stays installed for as long as kindling runs.
