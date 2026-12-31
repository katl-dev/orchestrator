# kindling

Kindling is a single-process orchestrator that develops a repository from its
GitHub issues, and it is developing katl-orchestrator. It applies the
[north star](../docs/north-star.md)'s principles in one local process, with
its own local store:

- The control loop is code. Models are called only to implement an issue,
  plan an issue before it is implemented, review the result, decide
  what unblocks an issue and write a design that blocks one.
- Every model call is one bounded attempt with an explicit `harness/model/effort`
  profile, a brief and a result checked against a JSON Schema.
- Agents hold no authority. An attempt runs under bubblewrap and sees only its
  worktree, its harness's sign-in, explicitly mounted runtime files and the Nix
  store paths its shell and harness depend on. Planner and designer attempts
  can also read configured reference checkouts. Kindling itself commits, pushes,
  opens pull requests and posts findings.
- An attempt's environment comes from the commit's own development shell
  (`nix print-dev-env`), never from the host.
- GitHub supplies issues, pull requests, CI, labels and links. The local store
  supplies Kindling's ledger, plans, reviews, drafts, holds and merge requests.
  Kindling displays those records in comments for people to read.

Nothing outside `kindling/` imports it, and it fixes no interface for the real
packages.

## Running it

Install from a checkout of this repository whose contents match the default
branch, such as an empty jj working copy on top of its tip. The flake package
records the Git tree of its source, which kindling matches to a commit on the
default branch.

```
nix profile install path:.#kindling
cp kindling/internal/config/kindling.example.toml kindling/kindling.toml   # ignored by version control; edit it
kindling run -config kindling/kindling.toml
```

Every command that takes `-config` uses `KINDLING_CONFIG` when the flag is
omitted and the variable is non-empty. An explicit `-config` wins. With neither
set, the default is `kindling.toml` in the working directory. Use an absolute
path for `KINDLING_CONFIG` so it works from any directory. Kindling commands
resolve a relative path against their working directory, and
`kindling/systemd-run` resolves it against the checkout root.

When editing the copied config, see [Reference repositories](#reference-repositories) to give the planner and designer a local checkout of katl.

The role instructions are part of the binary unless `roles.<role>.instructions`
names a file. The built binary is what runs, so a merged change to `kindling/`
or `roles/` takes effect only on a newer build, which kindling makes and
switches to itself ([Running a newer build](#running-a-newer-build)). The
profiles of
`[roles.risky-change-reviewer]` should span two model families. With one
family in the list, every judgment comes from that family, and the review says
when it is the writer's family.

A role the configuration leaves out runs as the
[example configuration](internal/config/kindling.example.toml) sets it, with the
example's models where the configuration has none of the same name, on the
harnesses the configuration signs in to. The risk judge and the diagnoser are
off when left out. Kindling ignores a setting or a role that its build does not
know and names it in the log and in `kindling status`, where a misspelt one shows
up too.

Set `self.sources` to the Git pathspecs the binary is built from, and
`self.update` to have kindling build and switch to newer versions itself. With
`self.update` off, kindling prints the steps in `self.rebuild` when a newer build
is needed. Leave `self.sources` empty to disable both.

To run it as the user service `kindling.service` instead, which outlives the
terminal and logs to the journal, run `kindling/systemd-run` from a shell that
has the tools below on `PATH`. It passes its arguments to `kindling run` and
reads the configuration from `$KINDLING_CONFIG`, by default
`kindling/kindling.toml`. It sets `KINDLING_CONFIG` to the resolved absolute
path in the service. Follow it with `journalctl --user -u kindling -f`;
`systemctl --user stop kindling` drains it, as the first signal below does. The
service starts kindling again a minute after it fails, on the build it last
switched to.

The service runs code that only models reviewed, so it does not see the rest of
your account. Its home and runtime folders are empty, its `/tmp` is its own, and
it cannot gain privileges. Bound back in are the paths that
`kindling mounts -config kindling/kindling.toml` prints from the configuration:
the state directory and the folder of each sign-in to write, and the folder of
the configuration, the App key, the scratch tokens and the reference checkouts
to read. Run `kindling/systemd-run` again after you add a path to the
configuration; a reload does not change what the service sees.

This limits what a mistake reaches and is not a defence against an attacker.
Kindling still holds its App key and the model sign-ins, writes the whole
folder a sign-in is in, has the network, and can use the Nix daemon, which
gives a user in `trusted-users` the means to become root. `kindling run` in a
terminal has none of these limits.

`run` creates an empty local store if there is none, and otherwise uses the
existing store for the configured repository.

Register a GitHub App owned by the repository's organisation and deactivate
its webhook. Grant it these repository permissions and install it on the one
repository Kindling develops.

| Permission | Access |
| --- | --- |
| Contents | Read and write |
| Pull requests | Read and write |
| Issues | Read and write |
| Workflows | Read and write |
| Actions | Read |
| Metadata | Read (required by GitHub) |

Generate a private key for the App. Store it outside `state_dir` with mode
`0600`, and add the App ID and key path to the configuration. Relative key
paths are resolved from the configuration file's directory.

```toml
[github]
app_id = 123456
private_key = "~/.config/kindling/app.pem"
trusted = ["<your login>"]
```

`trusted` must list at least one GitHub login. Kindling admits text from these
logins and its own login and recognises their issue and display markers as its
own. Only logins listed in `trusted` can supply a `closing` marker. Restart
Kindling to change the GitHub settings.

To display progress in [GitHub's native issue status](https://docs.github.com/en/issues/tracking-your-work-with-issues/learning-about-issues/about-issue-statuses) (public preview), map the
three open stages to existing repository status names. Kindling validates their
open categories at startup when the preview API is available. Restart Kindling
to change these settings.

```toml
[issue_status]
waiting = "Todo"
in_progress = "In progress"
in_review = "In review"
```

Omit `[issue_status]` to disable the display. Kindling repairs manual changes
to open issues, leaves held issues alone and continues working if the status
API fails. GitHub assigns the closing status when Kindling closes the issue
through its regular close path.

`run` needs `git`, `nix`, `bwrap` and
coreutils on `PATH`. Set `sandbox = true` on the Nix build store. Kindling
probes the store at startup and uses its local builder for shell realisation.
The Kindling package supplies the harness executables. In an existing
configuration, delete each `[harnesses.<name>].bin` and keep `auth` pointed at
the harness's sign-in. With `self.update` off, a `version` there makes kindling
refuse to start on any other packaged version. Sign in to each harness on the machine that runs Kindling through
the harness's own flow, for example with `codex login --device-auth` or by
running `claude` and entering `/login`. Never copy a `~/.codex` or `~/.claude`
credential directory from another machine ([Runner design](../docs/design/runner.md#the-model-credential)).
Kindling probes every used executable in an offline sandbox at startup and
reports a missing harness, failed probe or version mismatch before taking jobs.

When upgrading an installation that develops this repository, add
`cache_variable = "SETER_CACHE"` under `[environment]`. The Go wrapper uses
that path to keep modules fetched by preparation available to offline checks.

Kindling logs to stdout. Use `kindling run -v` to also log each issue it
observes. These commands query a running process.

```
kindling status -config kindling/kindling.toml      # slots, job activities, started issues and dependency stalls
kindling status -v -config kindling/kindling.toml   # every issue and what it is waiting for
kindling critical-path 12 -config kindling/kindling.toml   # the longest chain of open work leading to issue 12
kindling resync -config kindling/kindling.toml   # look at GitHub now
kindling reload -config kindling/kindling.toml   # read the configuration and role instructions again
```

`reload` makes the running kindling read the file it was started with, along with the role instructions it names, without draining. The next decision uses the new settings, and a running attempt finishes with its profile, instructions and timeout. A file that does not load, or that changes `repo`, `state_dir`, `github` or `harnesses` or puts a role on a harness kindling did not start with, is refused with the reason. The settings in force stay, and those changes need a restart. A reload is followed by a resync of every ready issue.

Each poll lists the open issues and reconciles a ready issue when it has a pull request or is a parent (an epic with a sub-issue), or when GitHub's record of it or its open blockers changed since kindling last reconciled it without error. A poll also reconciles an issue waiting on `limits.open_prs` or `limits.planned_ahead` when it finds room for it. Every 15 minutes, and on `kindling resync`, kindling reconciles every ready issue, since a wait can end with time alone.

Kindling sends a repeat read conditionally when it has an ETag from GitHub. An authenticated read that returns `304 Not Modified` costs nothing against the primary rate limit. A 404 or a GraphQL read supplies no ETag for this cache. When a rate limit is spent, kindling sends nothing against it until it resets and logs that once.

Kindling observes up to four queued issues at once and takes their steps one at a time.
When another direct merge may have moved the default branch during a pass, kindling queues a fresh pass before merging that pull request.
When Kindling records a dependency link during another issue's pass, it observes that issue again before taking its next step.

`status` prints `syncing...` and waits after a start, until kindling has looked at each issue its first resync chose, so the table is never a partial view. Until then, issues it has not yet looked at go ahead of those it has, so work that keeps returning to the queue cannot hold up the first sync. A kindling that cannot reach GitHub stays unsynced, and `status` keeps waiting until you interrupt it.

`critical-path` waits for the first sync as `status` does. It reads the last
completed poll's graph and prints the longest chain in work order, with each
issue's status. Issues wait for their open blockers, and open epics with
sub-issues also wait for their open sub-issues in this repository. Open epics
pass their blockers down to their sub-issues. A reachable dependency cycle
is printed in place of the chain. If an open issue is newer than the poll,
run `kindling resync` and retry after the poll completes.

Both status modes report the issues kindling has seen merge since it started.
They show cost per merged pull request, the share of implementer attempts that
passed their first check among those that reached a check, rounds per pull
request and fresh implementer starts per pull request.

Stop it with Ctrl+C or SIGTERM. The first signal drains. The resync loop
stops, kindling finishes the issue passes in hand, and it takes no more issues
from the queue or admits new jobs. Jobs already admitted can take slots
to finish their attempts, pushes, pull requests and comments before kindling
exits 0. Completed attempts retain their normal costs. `status` keeps answering
and says it is draining. A job that ends while draining is not requeued.
A drain for a newer build stops jobs before their next turn or check
([Running a newer build](#running-a-newer-build)).

A second signal cancels the jobs. Git command groups receive SIGTERM so Git
can remove its locks, and other children's process groups are killed. If Git
does not exit within five seconds, it is killed. The operator removes any Git
lock that remains before restarting. Kindling records each interrupted attempt
as `stopped` with the spend its harness reported. An operator stop consumes no
attempt allowance, but its recorded cost counts toward the spend allowance.
Children run in their own process groups, so a terminal's Ctrl+C reaches
kindling alone.

After a crash, startup records each attempt still running in the store as
`abandoned`. Its checkpointed spend is retained and marked incomplete, and
it counts as a harness failure. The same
applies if a cancelled job cannot unwind within the shutdown grace period or
its local write leaves the running record in place. If the store is lost,
follow the backup and restore procedure below.

### Execution environment

Kindling evaluates `devShells.<system>.default` from a snapshot of the Git tree.
On a clean checkout it uses the checked-out commit. After restoring kept
work and on reload, it stages the worktree into a temporary index seeded
from `HEAD` and snapshots the resulting tree. The snapshot includes tracked
edits, deletions and new unignored files.
Git-ignored outputs, repository metadata and the checkout's index are outside
the snapshot. The flake needs a regular, complete `flake.lock`. Kindling
evaluates it in pure mode with registry lookup, lock updates and flake-supplied
Nix configuration disabled. It reads the shell's exported variables without
running its `shellHook`.

Each sandbox mounts the realised shell's Nix closure read-only. Agent launches
also mount their verified harness's closure and run the executable by its
packaged absolute path. Investigator launches also mount the verified closures
of the other configured harnesses and list their absolute paths in the brief.
Kindling passes the target shell's `PATH` to the launcher. A harness package
can supply its own runtime helpers. Both sandbox types receive the package's
pinned CA bundle. Each sandbox also gets generated, read-only `/etc/passwd`
and `/etc/group` files with one `agent` entry each for its UID and GID.
The target shell supplies its own language settings.
Checks have no network.

The target can expose the writable `/cache` through
`[environment].cache_variable`. Kindling gives each issue and shell output
its own cache, so a new output starts with an empty cache. The example
configuration exposes it as `SETER_CACHE`, which this repository's Go wrapper
uses to set cache defaults and a default for `GOFLAGS`. The target's
`commands.prepare` and `commands.refresh` fetch dependencies with network
access. If refresh or a fix changes the Git tree, Kindling loads and prepares
the resulting tree before running the offline check. A failed refresh stops
the check and the next repair turn can use the shell that ran the refresh.

When a work item's shell fails to load, Kindling reports the evaluation error
and can start a repair or read-only role in the default branch's shell.
Checks require the work item's shell to load. If the default branch's shell
also fails, repair that declaration or restore the machine's Nix installation
before retrying.

Each launch writes an `*.environment.json` file beside its report. The record
names the worktree commit, the source tree used to realise the shell, the Nix
output path and the digest of the machine record in
`<state_dir>/machines/`. Agent launch records also include the verified
harness path and version. The local attempt ledger retains each turn's record,
so a resumed turn can be traced to its own shell after a reload.

Kindling keeps Nix profile roots under `<state_dir>/shells/` while it runs.
After jobs finish on shutdown it removes the roots, and startup clears roots
left by an interrupted process. If the directory or a root is lost, Kindling
can realise the same shell again. Nix handles store garbage collection. Stop
Kindling before removing an issue's disposable cache to repeat preparation
with an empty cache.

### Back up, restore, and move the store

Stop Kindling before backing up `<state_dir>/kindling.db`, its
`kindling.db-wal` file if present, and the `machines/` directory if present.
To restore a backup, stop Kindling, set aside the existing database and its
sidecars, and copy the backup into the state directory. Run Kindling with the
same repository configuration. A restored backup loses every record written
since the backup, including attempt counts, spend, and authorship records.

To move Kindling to another machine, stop it on the old machine and copy
the same files into the configured state directory on the new one before
starting it there. You can remove `store.imported/` once you have verified
that the legacy records were imported.

To inspect the document for issue 7, run the following from the state
directory with the development shell's tools.

```sh
sqlite3 -readonly kindling.db 'SELECT document FROM issues WHERE number = 7' | jq .
```

If Kindling reports a failed integrity check, restore the database from backup.
If you have no backup, run Kindling against a fresh state directory.
Every issue gets fresh attempt, triage and spend allowances. Kindling plans open
issues without a pull request again and repeats reviews. Holds survive
through the `kindling/action-needed` label. An open
pull request whose writer is missing from the store can get a reviewer from
the same model family as its writer. To preserve reviewer independence, close
those pull requests before restarting so Kindling works their issues again. If
a merged design lost its draft records, Kindling makes the issue Action needed.
File the work manually using the drafts displayed on the issue.

Each attempt's cost, priced from the harness's token usage and the configured
model prices, is in the `attempt ended` log line and the issue's ledger comment,
and `status` totals it per issue and across the issues kindling has seen since
it started. The issue's spend allowance uses all recorded charges since its
last maintainer release, including interrupted attempts' known costs. It counts
every role, including diagnosis. Price edits affect future usage only.

`limits.rescope_at` defaults to $5 for ordinary work and $10 for risky work.
Kindling binds the ceiling and its risk class at the first grant in the
allowance (or the first observation of an existing unbound ledger).
The first risk mark on an ordinary allowance raises its ceiling to the
configured risky value if higher. Kindling records the risky class either
way and preserves the ceiling through later marks or cleared marks.
`limits.spend_cap` defaults to $20 and $40, selected by the issue's risk label
before a pull request and the current head's risk marks thereafter. The label
`risk.label` marks an allowance as risky and selects the risky spend cap for
every issue, including designs and spikes. Design changes always use the
design reviewer. Other marked heads use the risky-change reviewer. The lower
crossing is available for scope resolution. When the next step needs a model, Kindling
first uses the issue's diagnosis allowance. A scope diagnosis grants one
restricted triage. It may split off an independently testable outcome while
ordinary filing allowance remains, replace an eligible reviewed delivery,
seek independently assessed closure, or raise Action needed. The open PR stays intact during diagnosis and triage.
While GitHub reports the PR in its merge queue, Kindling waits for it to merge
or leave the queue before diagnosing, triaging or disposing of it.
Kindling closes the recorded PR when applying a split. A ready PR can finish
without another model.

After a ceiling split, the source waits for the filed part to close as
completed and for its other blockers to clear. It receives one fresh plan
excluding the moved outcome, two author grants and one normal review cycle
within the remaining spend cap. The source keeps its recorded spend and
gains no split credit. A reopened part blocks again. A missing or
unsuccessfully closed part, refused decision or exhausted remainder allowance
raises Action needed with the recorded evidence.
Kindling does not diagnose that hold again.
If the remainder planner reports a need or an unverifiable `met` claim,
Kindling includes it in the Action needed statement. A verified `met` claim
closes the issue with its evidence.

At the outer cap Kindling lets the bounded
attempt already in flight settle, grants no further attempt,
including diagnosis, and raises Action needed for spend. Removing the hold
starts a fresh allowance. A replan, closed blocker or landed split preserves
the recorded ceiling and all recorded charges. A restored database counts only
the records it contains. A fresh database starts with fresh spend allowances,
and existing GitHub holds still apply.

Kindling selects ordinary work with all of `issues.labels`. The example
selects `kind/task`. An open `issues.design_label` issue (`kind/design`) is
selected if it carries an explicit scheduling priority or blocks selected work.
Both routes apply author admission and `issues.exclude`. Label an issue
`kindling/skip` to keep kindling off it.

**Planning.** Kindling plans an implementer issue before its first attempt
unless the issue carries `kindling/no-plan`, and it reads no other input for
that decision. The label sends the issue to the implementer directly, except
when the issue also carries `risk.label`: no mark clears a risk, so it is
planned. Kindling applies the label itself to each task of a merged design when
it files them, since the designer drafts those to a plan's standard; it applies
it to no other draft. You can add or remove it on any issue. An issue without it
is planned, and a replan plans whatever the label.

When a plan records its starting commit, Kindling gives the implementer, reviewer, risky-change reviewer and checker up to 20 matching merges between that commit and the checkout's base, with a count of any earlier matches omitted.
The list matches whole repository-relative file paths in the plan, and a failed history read is logged while the job continues.

**Dead ends and cycles.** Status lists each open blocker that kindling cannot
work as one dead end, with all the selected issues it holds up directly or
through worked issues. A blocker with an open pull request or a job in flight
can still progress, so the report stops there. Remove an excluding label,
work an unadmitted author's issue by hand, resolve an Action needed
hold, or add `issues.design_label` to a design that lacks it. For other
unselected blockers, remove the blocked-by links from the issues they block
directly.

Status spells out dependency cycles. A selected issue is ready for this
report when it has no hold, is not a parent (an epic with a sub-issue) and either
has an open pull request or has no open blockers. Status marks the selection stalled when it contains
at least one issue, none are ready, and no issue job is running. A window review
can run while the selection remains stalled. Kindling warns when a dead end or
cycle appears or changes, and each time the selection stalls. The report uses
GitHub reads only.

The designer writes a design in place of the implementer: its
attempts are limited by `limits.attempts`, escalated and resumed like the
implementer's, and the ledger records them as `designer` (older ledgers that
recorded them as `implementer` still count). The design reviewer checks the
design against the issue and the repository's guidance and checks that the
drafts cover the work and any undecided points and that each dependency link
covers only the work the waiting issue needs. Kindling needs that approval
before it can merge a green design. If you label a task as a design while its
pull request carries the implementer's work, the head still goes through risk
judgement, architectural review and code review as applicable. It keeps those
requirements when the designer continues work on the same pull request.
If the designer cannot fix code findings within its allowed paths and the issue
reaches Action needed, remove the design label and release the hold to continue
the task, or close the pull request.
Changes to kindling's own paths also need your approval
([Changes to kindling](#changes-to-kindling)). A local check
failure goes to the fixer. CI failures without outstanding review findings go
to the fixer too. The designer answers review findings and gets any failing CI
jobs in the same brief. A role's
`paths` in the configuration are git globs its change may touch, and the
designer's example limits it to documentation. Kindling checks the worktree
before the checks run, and a change outside them fails the round with a report
naming the paths, which goes back to the designer.
`TestAcceptReviewedDesignIssue` in `internal/control/accept_design_test.go`
shows this with the fake harness.
Like the triage brief, the designer's brief lists blockers, dependants,
references, backlinks, and linked pull requests with their current states.

The designer's result also carries drafts for the work the design creates, and
for each point it leaves undecided as a design or spike issue that blocks the
tasks depending on it. Kindling checks that the drafts can be filed and fit in
their comment, so the designer can correct a refusal within its turn. Before
pushing a checked change, Kindling stores the attempt, its head and writer, and
its drafts. It posts the drafts on the design issue once the push is confirmed.
If an answer changes only the drafts, Kindling pushes a commit with the same
tree so the revised drafts get CI and review on their own head. An existing
maintainer approval remains in force while the diff stays identical.
A finding that carries an earlier blocker still blocks. A new finding on a
draft whose cited design line did not change stays visible as a follow-up
when the diff since the earlier review is available.
If the push response is lost, a later pass checks the branch and pull request
for that exact head to settle the attempt.

After the pull request merges, Kindling follows the merged head through any
recorded rewrites to the designer attempt that wrote the change. It files that
attempt's drafts under the parents resolved by [Filing](#filing), reads every
parent and link back, posts a closing comment and then closes the design issue,
so the issues waiting on it start once the work exists. A filing refusal, an
unrecorded author, or a missing draft record makes the issue Action needed. A
recorded empty set lets the issue close.

**Spikes.** Kindling selects a spike when selected work waits on it, including
through other spikes or designs. Add `[roles.investigator]` from the example to
an existing configuration. The investigator uses web tools, has the
network, and can read the other configured harnesses' sign-ins. For GitHub
write experiments, the maintainer can configure an empty private repository
under `[scratch]` with one token per account limited to that repository. The
investigator reads each token at `/scratch/<name>.token`.

A networked investigator can leak the harness sign-ins. Signing in again
revokes a leaked sign-in. Web content can steer the investigator, and later
attempts read the resulting report and issues as admitted text after
cross-family review. Scratch tokens can be misused within their repository.

An investigation adds or amends one report at `docs/spikes/<n>-<slug>.md` and
returns its answer and up to five follow-ups. The reviewer sees them with the
current dependants and judges the evidence shown. After the report merges,
kindling files the follow-ups, moves current dependants onto the follow-ups
they need and makes any dependant added after the brief wait for all of them.
It reads the links back, records grooming, posts a closing comment and closes
the spike last. An inconclusive result without follow-ups makes the spike
Action needed. After a release, the investigator amends the same report.

No pull request kindling opens closes its issue. Each ends in the trailer
`Kindling-Refs: #N`, which is no closing keyword, and kindling closes the
issue after the merge, once the drafts in force are filed, exactly as it does for
a design. The implementer's results carry follow-ups in `follow_ups` and the
fixer's in `drafts`: work outside the issue's Done-when that the change showed is
needed, and what the change cannot show before it merges. The set in force may hold at
most `limits.author_followups` (3) of them, a fixer's counted with the set it adds to, checked at the end of the turn like
the designer's, and a fixer's may not reuse a key already in force. An
implementer or fixer attempt that returns follow-ups displays them on the
issue after its push is confirmed, or after it applies a replacement plan to
an unchanged head. At merge, Kindling uses the drafts of the
implementer that wrote the change and the fixers on the merged head's rewrite
chain, in order. The last review of the exact merged head adds its follow-ups
to the same batch, along with architectural follow-ups that still apply to
the merged head. Kindling files the batch from the pull request under the
parent of the source issue, then posts the closing comment and closes the
issue, even when the batch is empty.

When the merged head has no recorded author, Kindling still files applicable
correctness and architectural follow-ups. If the store also holds implementer
or fixer follow-ups, Kindling names them in an Action needed statement so you
can file or drop them before releasing the issue for closure.

## What it does with an issue

On each pass, kindling works out the issue's next step from GitHub, takes at
most one step and moves on. Waiting on CI or on you costs nothing.

`[architecture]` configures code, test and documentation paths, the minimum
added code lines for a scout run, and the duplication marker. Blank lines and
lines starting with one of `comments` after leading whitespace are excluded
from the count. Leave `comments` empty to exclude only blank lines.
After a judgment in the current plan, `rerun_lines` (default 700) sets the
minimum PR size for scouting and judging later heads. Size counts additions
and deletions across all paths against the merge base with the default branch.
The first head and a latest correctness review with a verified `structure`
finding bypass this size check. Set `rerun_lines = 0` to use the usual scout
and review triggers at any size. Reload Kindling to apply the setting.

The planner and every author of a code change return the decisions it touches
and the owner of each. Kindling appends the planner's rows to the plan as a
`Decisions and owners` section and keeps the author's account in the issue's
document through fixes and rebases. It sends back a code change that has no
account. It also sends back a reported repair of up to three code files if the
old definition survives in the change or its owner is missing. A larger repair
stays with the account as deferred.

The scout compares the planner's and author's accounts with the checked head
and Kindling's repair observations. It follows callers through call order,
retries and recovery, including new calls that reach competing routes in
unchanged code. The architecture reviewer weighs those findings before
correctness review. A repair of up to three production paths is a
`consolidate` decision. A repair of four or more is an `issue` decision.
Independent variation needs no marker. Leaving the same contract implemented
on both sides of a justified boundary requires a cited test that exercises
both implementations in the normal checks. Existing markers guide searches.

Architectural decisions never block a pull request. When the scout's results
are still refused after retries, Kindling records the incomplete review and
continues to correctness review after any independently due spread judgment.
A fix round that's already needed offers surviving `consolidate` decisions
that fit within the PR's changed files as optional work. At merge,
Kindling files applicable `consolidate` decisions the author left and
applicable `issue` decisions. The author takes an offer when the existing code
fits the contract. When the author
reports making a consolidation, Kindling skips filing it unless a later review
raises it again. A `leave` decision stays in the published review.

| What GitHub shows | Next step |
| --- | --- |
| The issue is an epic with a sub-issue, open or closed | Nothing is worked on it ([Sub-issues](#sub-issues)): wait while any direct sub-issue is open or filing is pending, close it once all direct sub-issues are closed |
| No pull request, and an issue GitHub records as blocking this one is still open, or blocks its parent | Wait; kindling closes the blocker once its merged PR's drafts are filed |
| An implementer issue with no pull request and no plan in force, unless it carries `kindling/no-plan` and not `risk.label`, or a triage replan with its blockers closed | Plan: the planner reads the issue, the repository and the tracker tools, with web search, and posts its plan on the issue: the files or packages that change and the approach, the decisions it makes and their owners, what is done as observable behaviour, the wrong implementation a test must reject and what is out of scope. The plan is in force once posted and nobody reviews it. The profiles are escalated through when an attempt fails, and `limits.attempts` limits them. Kindling links the planner's named open prerequisites and waits for them to close. Design needs and the planner's `split` need go to triage. Triage can file the independently deliverable part and rewrite the source issue for the remainder. Maintainer needs go directly to Action needed. A checked `met` result closes the issue with its evidence when there is no open pull request |
| An implementer issue that has never had a plan reaches a stop that means it did not converge: a `handover` suggesting `design` or `split`, spent author attempts, or reviews that reached `limits.review_rounds` or returned `design` | Plan it once instead of triage. Kindling records its own replan decision, which names the stop and keeps the open pull request, if any. It rewrites no issue body and comments nothing. The planner gets the stop, the handovers, the latest review and the pull request number, and its plan is delivered as for a triage replan. With a plan in force, a later convergence stop goes to triage. A `prerequisite`, `design` or `maintainer` need, a harness or push failure, and a planner that spent its attempts are unchanged |
| A replacement plan awaits its first delivery | Implement in a fresh session with that plan. Use the kept pull request's head or start from the default branch. A split waits for its blockers before either planning or delivery |
| No pull request on `kindling/issue-<n>`, and a plan in force or a design issue | Implement, with the plan in the brief: worktree from the default branch, the prepare command, the implementer, then the refresh command, the fix commands and the check command, with up to `limits.rounds` fix rounds that resume the same session. Authoring attempts have the network and web tools by decision. The implementer compiles and runs focused tests during its turn so it hands over a change it has seen work. Kindling formats and runs the full checks offline. A checked `met` result closes the issue with its evidence when there is no open pull request |
| Checks pass | Kindling commits with the agent's message, pushes the branch and opens a draft pull request |
| The PR conflicts with the default branch | Rebase it, and run the fix commands and the check before pushing. Kindling pushes a clean rebase that passes and carries its review forward. The ledger row records the profile that wrote the source head at zero cost, so the new head is judged against that profile's model family. A source head that no attempt wrote leaves the profile empty. A rebase that fails gets one fix from the fixer, a model a tier below the implementer, folded into the PR's last commit; if the fix fails too, kindling pushes the rebase as it is and the implementer fixes what CI reports. On a conflict, the resolver, a cheap model, resolves the conflict markers in the PR's change replayed onto the default branch, and kindling commits the result with the PR's own message; it costs no implementer attempt. A conflict the resolver cannot resolve mechanically goes to the implementer as one of its attempts, and its result is checked like any implementer attempt. When the resolver or the fixer changed how the PR applies, the rechecker, a cheap model of another family than whichever of them wrote the head when one can run (chosen and kept as the reviewer is), compares the change as reviewed with the change now and carries the review over if the rebase kept the change, and is not asked at all when the interdiff is empty, which is recorded as the same answer with a summary that no model was asked; otherwise, and after the implementer resolves a conflict, the head is reviewed again |
| CI failing on the head | If the head is a nit edit, restore the approved head and list the dropped nits and failed jobs in the review comment. A head behind the default branch is rebased first when no review rejection or pending recovery takes precedence. A rejected head can also rebase before an author retry under [Which pull request rebases](#which-pull-request-rebases). The implementer gets the failed jobs and any outstanding review findings in its brief. A design's failed jobs go to the fixer when there are no outstanding findings. Otherwise the designer gets the findings and failed jobs together. A fixer that leaves CI failing sends the issue to triage |
| CI running | Wait |
| A checked implementation head clears the architecture size check and adds code matching the scout threshold | The scout reports competing routes and related sites. When it finds candidates, an independent architecture reviewer judges them before correctness review. If architectural results are still refused after retries, Kindling records why that review did not complete and continues to correctness review. Harness failures still follow the normal escalation path. |
| Head still needs code review and its change has not been judged, where `[roles.risk-judge]` is configured and neither `risk.paths` nor `risk.label` marks it | The [risk judge](#risk) decides which reviewer the change gets. This includes a head carrying an implementer's work after the issue is labelled as a design |
| Head needs ordinary or risky-change review, including a head carrying an implementer's work on an issue labelled as a design | A head is risky if its diff touches `risk.paths`, the issue or PR carries `risk.label`, or the [risk judge](#risk) marks the change. A risky head gets the risky-change reviewer in place of the ordinary reviewer. It requires a risky-change review even if an ordinary review already approved it. Both roles share `limits.review_rounds` for the plan. Keep the PR's previous profile for the selected role while its model family differs from the head writer's family. Otherwise use the first profile for that role whose family differs. When no profile of another family is configured, keep the previous profile if it is still configured or use the first profile. The review comment says when the reviewer comes from the writer's family. A head no attempt wrote gets the first profile. When the writer's model alias is no longer configured, the first profile reviews and the comment says the family is unknown. The reviewer reads the change and reports facts. When the reviewer reports findings, the checker verifies them on the same head using a profile chosen by the same independence rule. Both have web tools disabled. A refused result gets one repair turn in the same session. If the checker fails, the next pass repeats both attempts. Kindling derives the verdict from verified facts and lists refuted findings with their reasons. A later round gets the numbered earlier findings and the diff since that review. When the diff is available, a new finding that would block must carry an earlier finding or cite a line the head added. Kindling records any other as a follow-up. The finder carries each earlier follow-up that still applies. Kindling groups related follow-ups and drops duplicates covered by another draft. The review comment warns before merge when the author, correctness and architectural drafts together exceed the general filing batch limit. Kindling applies that limit when it files the merged head's batch |
| A design head needs review and carries no implementer work | Use `[roles.design-reviewer]` and the same independence, checker, later-round and recheck rules as for other reviews. Judge whether the design answers its issue, follows the repository's guidance and has drafts for its work and open decisions. The review comment shows follow-ups. Filing follows the designer's drafts |
| Review asks for changes | The author fixes the findings in the brief. A design review that returns `design` asks the designer to settle the decision |
| A rejected design reaches `limits.review_rounds` or the designer spends `limits.attempts` with outstanding findings | Action needed. Read the review and drafts, give the designer direction and release the issue when it can continue |
| Reviews of another change have asked for changes `limits.review_rounds` times, or the reviewer returns `design` | The reviews did not converge, so another attempt would repeat them. Triage can require a replacement plan even while the pull request is open |
| Approved and green, but the default branch has moved since | With `merge.queue` on, proceed as for an up-to-date pull request. With it off, only the [head of the merge lane](#which-pull-request-rebases) rebases so CI can check exactly what would merge. The other pull requests wait and name the one ahead of them. If the merge check fails, the implementer gets the failing jobs and is told the failure may come from work merged since. The fix is reviewed again |
| Approved and green with unsettled nits, after any required rebase | The implementer makes the cosmetic findings in one attempt on its first profile and uses no author allowance. Kindling folds the edits into the last commit, keeps its message, runs the checks and verifies that the edit touches only files the PR already changes. The approval carries to the new head without further review, and required CI must pass. If the edit is dropped, the review comment lists the nits and the reason, and the approved head can merge. Nits produce no issues |
| Approved, green and up to date, changing none of kindling's own paths | With `merge.queue` on, [add it to GitHub's queue](#merging-through-githubs-merge-queue), guarded by its head commit. With it off, squash-merge it with the same head guard. The direct squash takes the head commit's message, with `(#PR)` on the subject and a `Kindling-Refs: #N` trailer. Kindling closes the issue after filing |
| The issue's pull request merged | File the drafts of the author and fixers on the merged head's rewrite chain and, for ordinary issues, the last correctness review of that head. While the issue is open, include architectural follow-ups that still apply to the merged head. Read every parent and link back, then post the closing comment and close the issue. Filing also runs if the issue was already closed before kindling posted its closing account. An issue you reopen after kindling closes it is ready again from the default branch, subject to dependencies and the spend and attempts already recorded. Action needed when filing is refused, the design's author or draft record is missing, or stored follow-ups need a filing decision |
| Approved by its reviewer and green, changing kindling's own paths, without a trusted login's approving review of its head | Take it out of draft and ask you for an approving review, then wait. A review that requests changes, or a comment of yours after the request, sends the head back to the author |
| Approved, green and up to date, changing kindling's own paths, and approved by a trusted login | Merge it as above, guarded by its head commit |
| An author reports an `environment` need | Reload the shell and report which tools it provides. When reloads are spent, send an unnamed `prerequisite` need to triage |
| A `handover` suggests `retry` | Start fresh on the next profile while attempts remain, otherwise triage |
| A stopped attempt names open prerequisites | Check the whole set, link its open issues, and wait. This spends no triage or diagnosis allowance, works at the generation bound, and grants no attempts. The resolver and fixer can each introduce up to `limits.attempts` waits between releases. A dropped nit edit cannot hold the PR |
| Attempt limit, reviews that did not converge (an issue that has never had a plan is first planned once, as above), a `prerequisite` need Kindling cannot link or a `design` need, a planner's `split` need, or a `handover` that suggests `design` or `split`, or a `met` result with unchecked evidence or an open pull request | Triage it (below) |
| A `maintainer` need | Action needed with the attempt's statement |
| Repeated harness failures or refused results, or triage cannot help | [Diagnose it](#diagnosis) where the diagnoser is configured, otherwise Action needed (below) |
| Repeated rejected pushes | As the row above, with the branch, head and push error |

`[spread]` holds the settings for [change spread](../docs/design/delivery.md#how-far-a-change-spreads).
The measurement uses the `[architecture]` path groups, with tests taking
precedence over documentation, then code. The repeated-edit floor counts
distinct code and test paths together. The defaults also configure the
default-branch window measures.
An architecture review that is already due is also shown the units that
qualified in the latest window and gain a code file on the head.
Kindling checks author decision groups against the checked head and judges them alongside repeated edits.
It rechecks author decisions at the merge commit before filing a correction.

`kindling status -config kindling/kindling.toml` shows the latest measured
window, including windows that selected no review. The window, review
decisions and coverage survive a restart. The report includes files per
change, selected measures, all qualifying unit and gain-set rows, known cost
and round coverage, window-review spend, deferred candidates and omitted
evidence. Use `-v` to list the paths and directories involved in moves,
splits and edits that followed a name. Status reads the saved summary.

Standing issues are linked from this report. Once a correction merges on the
default branch, the report shows how many changes have filled its after
window. If GitHub reports the merge before the mirror sees it, status shows
that Kindling is waiting for default-branch history. Only merges after the
finding's revision count as correction work. That revision is the end of the
window for a window finding or the source PR's merge commit for a PR finding.
The report lists the qualifying PRs in merge order and compares the window
before the first merge with the window after the last, including when one
issue takes several PRs to correct. For a design, the report lists the
documentation PR separately from its filed or matched implementation tasks.
The design still covers the finding while it or any of those tasks are open.
A design whose tasks have closed with partial or missing implementation is
reported as closed without correction.

The windows exclude the correction span and follow moves through it. They
show the original measure even below its floor, with spread and costs for
the affected cohort and each whole window. When a split breaks the original
measure, the report shows the individual parts and their union, counting
each change once. The original files of a unit stay in view even if its
directory survives. Missing paths, unknown continuity and empty cohorts
appear explicitly. Compare the recorded costs and their coverage to judge
what changed.

A still-qualifying window finding can be selected again on the evaluation
after comparison or a recorded evidence gap that prevents it. A close
without a correction follows the ordinary revisit threshold from the filed
level. Changing the window size or path classes clears that level at the
next evaluation and keeps the standing issue link.

| Setting | Default | Meaning |
| --- | ---: | --- |
| `repeat_files` | 4 | Distinct paths with the same replacement on a head |
| `decision_files` | 3 | Minimum files in a gain set or author decision group |
| `gain_count` | 2 | Minimum eligible changes gaining in every member |
| `window` | 300 | First-parent changes per window |
| `stride` | 50 | Changes between window evaluations |
| `total_p90` | 21 | 90th-percentile floor for total changed paths |
| `code_p90` | 12 | 90th-percentile floor for code paths |
| `tests_p90` | 8 | 90th-percentile floor for test paths |
| `docs_p90` | 6 | 90th-percentile floor for documentation paths |
| `hot_percent` | 10 | Minimum share of changes touching a classified path |
| `together_percent` | 75 | Minimum share of one path's changes touching its companion |
| `together_count` | 8 | Minimum changes touching both paths |
| `pair_files` | 50 | Maximum changed paths in a change counted for pairs |
| `test_count` | 8 | Minimum changes editing an existing test path |
| `unit_percent` | 25 | Minimum share of changes touching direct code files in a unit |
| `unit_growth` | 8 | Minimum net ordinary code file growth in a unit |
| `group_count` | 2 | Minimum joint changes linking two files within a unit |
| `group_overlap_percent` | 10 | Maximum overlap as a percentage of smaller group support |
| `revisit_percent` | 150 | Percentage of the previously judged level to ask again |

Omitted settings use these defaults. All values must be positive integers.
The repeat, window and pair sizes and the support counts must be at least
two. The stride and support counts must fit within the window. Shares and
group overlap must be at most 100, decision files must be between three and
ten, and the revisit percentage must exceed 100.

### Sub-issues

Only an epic is a parent. An epic with a sub-issue, open or closed, is never
planned, implemented or designed, whatever its labels; its sub-issues, selected by their
own labels, are the work. `kindling status` shows each open parent it reconciles
with how many of its sub-issues are closed. A joined epic stays selected until
closure, even after its last selected child closes. Kindling closes it as
completed when its complete, nonempty list of direct sub-issues is all closed,
whatever their close reasons. The closing comment lists those sub-issues.
Kindling does not judge the epic's outcome at closure.
Requirements moved outside an epic add no wait to it. Filing registers the
home issue and affected epics in the store before writing, including draft
keys for epics whose numbers are not yet known. The registration survives
interrupted filing and read-back while the batch remains live. New issues stay
out of scheduling until their placements and links are verified, subject to
the refusal and release rules in [Filing](#filing).
Kindling claims the epic before refreshing
membership and publishing its closing account. The claim excludes new filing
until released. A confirmed close requeues the parent, so nested epics close
from the bottom up. A parent held by `kindling/skip` or `kindling/action-needed`
is left alone. An issue blocked by a parent waits until it closes, and a parent's
blockers hold its sub-issues. The default status view lists started issues that
share a blocker once, under that blocker. For a waiting issue that has no pull
request and whose blocking parent has an open sub-issue that kindling will never
work, `kindling status -v` names that sub-issue in the reason. Kindling puts the
issues it files under their parents, as [Filing](#filing) says. The
rules are in [issues.md](../docs/design/issues.md#sub-issues).

An issue that is not an epic is worked by its own labels whether or not it has
sub-issues. Its open sub-issues do not make it wait, and their closing, for any
reason, neither closes nor escalates it. Only an open epic's blockers hold what
is under it, through any issue between them, and its brief lists its sub-issues
and their states in Linked work.

### Epics

An issue of type Epic is never planned, implemented or designed, whatever its
labels and also when it has no sub-issues, and it stays open until it has some.
The type decides, never the label: an epic gets `kind/epic` and loses its other
`kind/*` labels, an issue labelled `kind/epic` with no type gets the type Epic
once, and `kind/epic` on an issue of another type is removed. Setting a type
needs push access; when GitHub does not set it, kindling logs an error naming
that access. An epic's body states a `**Done when:**` describing its observable
outcome. Kindling reports and never repairs an epic with an open pull request
from kindling, an epic closed while a sub-issue is open, or an open epic with no
Done-when. `kindling status` lists them after the table and groups open issues
under their nearest epic, marking an epic with no sub-issues as empty.
GitHub allows 100 direct sub-issues per parent, including closed children.
Count both before drafting and group larger deliverables into child epics while
there is room. The rules are in [issues.md](../docs/design/issues.md#epics).

#### Retiring existing acceptance tasks

As a one-time tracker cleanup when deploying the retirement decided in #1133,
stop Kindling and close existing acceptance tasks as not planned before
resuming it on the new build. Inspect the epic's actual sub-issue relationship
and confirm that the child's body contains its
controller-generated `**Accepts:** #<epic>` line naming that parent. Open
examples to inspect are #209, #216, #226, #227 and #943. Verify the relationship,
marker and current state before closing each. A title alone is insufficient.
Leave issues carrying `kindling/skip`, including operator-owned #33, to their
owner. Leave ordinary tasks, their links and parent relationships alone.
Kindling does not perform this cleanup on resync. Recheck the closed issues'
state reason and confirm ordinary children remain as they were.

### Which issue takes a slot

The single-select `Priority` issue field sets scheduling priority. Its options,
highest first, are `p0`, `p1`, `p2` and `p3`. An empty field or unrecognised
option counts as no priority. When REST omits a field name, Kindling looks it
up by field ID. If the lookup fails, Kindling logs the failure and ranks the
issue as having no priority. An issue with no priority ranks below `p3`.
Its effective priority is the highest of its own and those of all open issues
in the repository that wait on it, directly or indirectly. Priority inheritance
includes waiters outside the work selection. Each resync recomputes it from
the open graph.

Ready p0 work comes first. Within p0 and within the rest, slots go in this order.

1. Work in flight has an open pull request or a first implementation that
   still holds a place under `limits.open_prs`. An open pull request keeps
   this rank while it needs a replan. Closing it unmerged returns the issue to
   the rank its plan state gives it.
2. Work ready for its first author has a plan in force or needs no initial
   plan, for example a task with an applicable `kindling/no-plan` label.
3. Work that needs a planner run has no plan in force and needs its first
   plan or a replacement plan.

Ties go to effective priority, how many selected issues wait on
the issue, and finally the lower issue number. A job already
under way and waiting for a slot goes ahead of fresh work below p0. Kindling
uses the same issue rank for its queue and status. Holds and blockers still
gate admission. An issue queued for five minutes is looked at ahead of
better-ranked ones, so a busy queue delays it but never starves it. A free slot
does not wait for the queue. It is meant for the best-ranked of the issues that
asked for a slot and wait for one and of those whose job has just ended, and
kindling looks at those next. An issue it has not looked at since the issue
became ready takes a slot once its turn in the queue has come.

When ready p0 work needs an occupied slot, kindling interrupts the lowest-ranked
eligible lower-priority harness and gives up its slot after the child exits
and is reaped. A job between harness calls can yield at its next agent turn.
Checks and GitHub operations already in progress run to completion. A p0
holder keeps its slot. The interrupted job retains its worktree and resumes
the same round in a fresh session when a slot is available. Reported usage
counts toward the eventual ledger entry, and the interruption uses no attempt
or round allowance. A switch suspends the round so its continuation carries
over to the next kindling process.
After an abrupt exit, recover unpublished edits from the issue worktree before
kindling replaces it. Published work is recovered from GitHub.

### Reading the pull request list

Kindling gives each open pull request it works a colour-coded
`kindling/status/` label. The label shows the next step, including work
waiting for a slot. For example, purple marks review, orange marks fixes
and rebases, blue covers CI and triage, grey marks blockers and green
marks the path to merge. Red asks for the maintainer's attention. When
the pull request carries `kindling/action-needed`, that label alone
shows the hold.

Kindling creates missing status labels as it uses them and preserves
existing colours. Reserve the `kindling/status/` prefix for this display.
Kindling repairs missing or stale labels on the next pass over the pull
request. A failed update can leave the display behind while work continues.

To show the link on the issue, add an organisation text issue field named
`Pull request` and make it visible to the GitHub App. The App's existing
repository [Issues write permission](https://docs.github.com/en/rest/issues/issue-field-values#add-issue-field-values-to-an-issue)
allows this update. On each pass over an open issue and its open pull request,
Kindling sets the field to the pull request's URL if it differs. The field is
for display only. GitHub's Development link would close the issue at merge.
Kindling closes the issue after it files the change's drafts.

A missing field or failed write is shown in the log and `kindling status`.
Delivery continues and Kindling retries the update on a later pass.

Kindling mirrors the issue's kind, bug and area labels onto its pull request,
and shows the issue's own Priority field as a `priority/` label. It puts back
copies removed by hand and removes only its own copies when the issue drops a
label. The priority label always follows the field, including when it is
cleared.

With `[issue_status]` configured, the native issue status shows the same step
as waiting, in progress or in review, including planning and slot waits before
a pull request exists.

### Which pull request rebases

The merge lane governs rebases of green pull requests while `merge.queue` is off.

A rejected pull request normally goes back to its author on the reviewed head. When a recorded prerequisite has closed after merging through its kindling branch into the default branch and the reviewed head lacks that merge, kindling rebases first, carries or rechecks the findings, and names the prerequisite in the author's brief. Kindling retains recorded prerequisites when the maintainer releases an Action needed hold. A diagnosis that grants a fresh review gets that review on the rebased head, including during ceiling recovery.

Kindling also rebases before retrying the author if the rejected head is behind and its latest author attempt ended without delivery after a Kindling check failed. This includes a handover that suggests retry. If the resolver or the fixer changed the rebase, the findings are rechecked before the author's retry. Another move of the default branch does not cause a second rebase before that retry. The author gets the outstanding findings, any handover and any kept work, which may be in `/launch/kept.patch`. Spikes keep the ordinary ordering for both exceptions. A pending recovery review or a ceiling replacement that has already started takes precedence over the author retry rebase.

After a merge every other pull request is behind the default branch, and each rebase runs the check and CI again; whichever finishes first merges and invalidates the rest. So only one pull request rebases for being behind at a time. The merge lane is the open pull requests that kindling would merge itself (not one that changes kindling and awaits your approval, which `self.maintainer_merges` requires, and not one whose issue is held by `kindling/action-needed`), that hold an approving review of their head, that do not conflict, and whose CI has not failed, pending included. A head that a rebase made from an approved one keeps its place while it awaits its recheck. The lane's head is an up-to-date pull request before one that is behind, then a p0 issue's, then the oldest pull request by number. A pull request that has been rebased and awaits CI is therefore not overtaken by one that still has to rebase, and no pull request is overtaken by one opened after it, a p0 aside: it waits only for those already ahead of it. Priority otherwise decides who takes a slot, not who merges first. Kindling derives the head from each pull request's state at its last reconcile and stores no head. After a start it rebases none for being behind until it has seen every issue once, so the order does not depend on which pull request it reads first. A pull request that drops out of the lane, by a failed CI, a rejected review or a conflict, stops being the head, so it never holds the others back. A pull request outside the lane is rebased as before, and a conflict is rebased whatever the lane holds. After kindling merges a pull request it reconsiders the other issues with open pull requests at once instead of at the next `poll_interval`.

When a current merge group fails and the approved pull request head is behind, kindling rebases and runs the checks before sending the head to the implementer. This also applies when retrying a handover on the original head. A job with the same name failing on head CI or in another group of the rebased head goes to the implementer even if the base has moved again. The brief carries the failed merge-group jobs into the rebased checkout.

`limits.open_prs` caps the open pull requests that kindling would merge itself and counts first implementations from the time they start. At the cap, a first implementation waits, and `kindling status -v` shows the total and the limit from the issue's last pass. A first implementation keeps its place through a build switch or restart while it is suspended or awaiting pull request creation. When its pull request opens, the issue still counts once. When work ends without a pull request or a counted pull request closes, kindling reconsiders the waiting issues. A listed open pull request for a selected issue counts until the issue's pass shows otherwise, provided kindling sees no hold in the listing or its store. Triage, work on an issue that has a pull request and work on a p0 issue can proceed at the cap. A p0 first implementation still counts toward the cap for other issues. Pull requests waiting on the maintainer or on a linked prerequisite are outside the cap and the merge lane. Zero, the default, is no cap.

`limits.planned_ahead` limits how many other issues of equal or higher effective priority can be waiting for their first implementation before a first plan is held. Kindling counts those ready issues, including ones labelled `kindling/no-plan`, and subtracts the free places under `limits.open_prs`. Blocked and held issues, p0 issues and suspended implementations are excluded. Kindling also holds first plans until its first pass over ready issues after startup. P0 issues, issues with a pull request, replans, suspended plans, and plans commissioned before triage can still proceed. `kindling status -v` shows the count and limit from the issue's last pass while a plan waits, and kindling reconsiders it as places open or ready work leaves the queue. Zero, the default, disables the planning limit, as does setting `limits.open_prs` to zero.

### Moves give way to older overlapping pull requests

On both merge paths, before enqueue or direct squash, a ready move, split or
possible extraction gives way to an older managed ready pull request on the
same base that changes a file in a source or destination directory, including
tests. Kindling compares complete changed paths and current heads, and
rechecks ordinary readiness before waiting. A held, conflicting, unapproved,
queued, unavailable or stale peer does not hold the move. Direct squash also
requires the peer to be up to date. Effective p0 work bypasses the preference.
Kindling has no release path. The shared preference also exempts release-path work.
Waiting pull requests name the older pull request and are reconsidered on
resync or after a direct merge. The rebase lane and approval rules still apply.

### Merging through GitHub's merge queue

Set `merge.queue = true` to send approved pull requests with green
head CI to GitHub's merge queue. Kindling adds ready pull requests in reconcile
order and reports when they are in the queue. A green pull request that is
behind keeps its head and its review. A conflict still goes through the usual
rebase and review process. The squash commit message follows the repository's
squash-merge setting.

If GitHub removes a pull request after its current head's merge group has
failed or interrupted jobs, kindling compares the tested group commit with
the default branch. If the group is behind, kindling adds the pull request
again when it qualifies, at most once per default-branch head. Otherwise,
kindling handles the jobs as follows.

- A cancelled or timed-out job counts as an interruption. A failed job
  counts as dependent when its workflow at the tested commit shows that
  its `needs` lead to an interrupted job in the same run and its only step
  is the summary step from this repository's `CI` job, which checks that
  every need succeeded. Kindling matches jobs by a unique literal name,
  or by job ID when the workflow omits the name. Any other failed job
  counts as real.
- When the group has interruptions and no real failure, kindling files
  or finds an issue for the cause. It records the queue entry and adds
  the unchanged head again when it qualifies. After a second interruption
  of that head, `kindling status` names the cause issue and
  kindling waits for it to close before adding the head again. Kindling
  sends a repeat interruption of the cause issue's own pull request to
  its author so the issue can be fixed.
- A real failure goes to the implementer, or to the fixer for a design
  issue. When the implementer is due on a behind head, kindling first
  follows [the rebase rule](#which-pull-request-rebases). The brief carries
  the failed jobs, and includes any interruptions observed with the failure.
  The brief and the cause issue include failure annotations when the App
  can read them from GitHub Checks.

After other removals, kindling adds the pull request again when it qualifies.

`self.maintainer_merges` and `kindling/action-needed` also apply to queueing.
To stop an already queued pull request, remove it in GitHub and label its issue
`kindling/action-needed`. If kindling had asked for your approval, a review
requesting changes or a comment on that pull request after the request also
prevents it from being added again as-is. Removing it alone leaves it eligible
to be added again.

1. Merge the change that adds queue support with `merge.queue` off, its default.
2. Set `merge.queue = true` and reload kindling with `kindling reload -config kindling/kindling.toml`.
3. In GitHub's branch rules for `main`, enable the merge queue with squash
   merges and require the `CI` check.

Between steps 2 and 3, the issue status says `main` has no merge queue and
kindling waits for the branch rule. If the rule is on while the key is off,
the status tells you to set `merge.queue = true`. Kindling waits to merge in
both cases.

### What a slot limits

`slots` bounds concurrent agent work. Jobs that start with a slot hold it across
their turns and the mechanical steps between them unless they yield to p0.
A rebase starts without one and takes a slot only around resolver or fixer
work, so a clean rebase that passes the checks can run while every slot is held.
`kindling status` shows every slot, including free slots, and lists jobs without
a slot in a separate table with what they are doing or waiting for.

## Role templates

The implementer uses `roles/implementer.md`. The reviewer and risky-change
reviewer both use `roles/reviewer.md`. Kindling embeds those templates and sends
the harness the schema derived from each role's template. Instructions begin
with the shared text from `roles/common.md` and the template's text, followed
by the supplement under `kindling/roles/`, or the file that
`roles.<role>.instructions` names.

The `design-reviewer` uses the reviewer's result schema and shared later-round
instructions. Kindling gives it the design criteria in
`kindling/roles/design-reviewer.md` in place of the code criteria.

Kindling checks each result with the template's validator and translates it
into its stored result types. For the implementer, the fields map as follows.

- `commit` becomes the commit message. Its subject becomes the pull request
  title, and a non-empty `risks` is appended to the pull request's description.
- `need` keeps its handling: `missing` is the summary, `blocks` or `tried` what
  was missing or tried, `why` or `concluded` why, `commands` the tools,
  and `steps` the maintainer's steps. An environment need triggers the shell
  reload as before.
- `met` takes the met path: kindling verifies the references against the
  default branch and closes the issue with the evidence.
- Follow-ups name earlier follow-ups by key in `parent_draft` and `after`.
  Kindling turns each key into the position of that follow-up, and refuses a
  key that names no earlier follow-up, an unknown one, a later one or its own,
  with its path in the result, for example
  `follow_ups[2].after[0]: "x" names no earlier follow-up`. The templates have no
  `kindling_change` field, so a follow-up whose title or body contains
  `kindling/` is treated as expected to touch kindling for [filing](#filing).
  The supplement tells the agent to write the path only in a follow-up that does.

A result the template's validator refuses, or that has an unknown follow-up key,
goes back to the same session with the problems and their paths, and the checks
do not run. It gets one round beyond `limits.rounds`, once per attempt, and a
repaired result that is refused again ends the attempt whatever rounds remain.
A follow-up returned unchanged keeps the `kindling/` classification recorded for
its key, since the template cannot carry it. An attempt that ends on a refusal
says so in its detail: `result validation refused the result after N rounds: …`,
or `the same result validation failure twice in a row`. Its outcome is `checks_failed` or `no_progress` as for a failed
check. A change under `roles/` is merged by the maintainer, as one under
`kindling/` is ([Changes to kindling](#changes-to-kindling)).

For both reviewers, `at` supplies the finding's location. In a later round,
`carries` cites an earlier finding by the number shown in the brief.
A finding that would block and carries no earlier block becomes a follow-up
if its line is outside the diff since the earlier head, or if its line is in
that diff but outside the head's own diff from its merge base with the default
branch and the checker verified its origin as `main`. In Kindling, an added
line can also carry an earlier capped follow-up if its old cited line
disappeared from a different path and the checker verifies the same failure
after the move. Otherwise a would-be block with verified origin `change`
still blocks on an added line. If either diff cannot be read, nothing is capped.
The checker returns one verification per finding. Kindling checks each finding's
prospective draft before the checker runs, and renders the drafts it files from
the merged head's last review. A refused finder or checker result gets one
repair turn in the same session with the problems and their paths.

Roles without a shared template use the schemas and instructions Kindling holds.

## Tracker tools

Kindling serves three read-only MCP tools to every attempt on a loopback port
with a per-process bearer token. Attempts hold no GitHub credential. Kindling
reads GitHub with its own sign-in and keeps the corpus in memory, refreshing
it at most once a minute.

- `search_issues` ranks the repository's issues and pull requests with the
  `issues` scorer.
- `read_issue` returns the body, labels, blocker links and up to three recent
  comments within a 16,000-character comment budget. It includes the newest
  comment even if that comment exceeds the budget, and names any omissions.
  Set `all_comments=true` for the full thread and `reviews=true` for a pull
  request's reviews and inline review comments.
- `read_diff` returns a pull request's head SHA, changed-file index and
  patches. Set `paths` to limit which patches appear, or set
  `content=true` with `paths` to read those files at the head. GitHub lists
  up to 3000 changed files and provides text content through this tool for
  files up to 1 MB.

Admission applies to what they return. Kindling admits its own signed-in
login and every login in `github.trusted`.
The tools show a placeholder for text by other authors and strip Kindling's
markers from admitted comments. The tools return diffs and
file content unaltered when admission allows the pull request's author and
withhold the result whole otherwise. See [Tracker
context](../docs/design/delivery.md#tracker-context).

## Reference repositories

Under `[references]`, name a checkout you maintain on the kindling machine,
for example `katl = "~/src/katl"`. Kindling resolves relative paths against the
configuration file's directory. Only planner and designer attempts see these
checkouts, mounted read-only at `/references/<name>`. They can read the files
without the network, and their instructions prohibit builds and tests in the
checkout. Without a configured `katl` entry, the instructions fall back to
GitHub.

You control the checkout's freshness. Kindling leaves cloning, fetching and
updating it to you. The bind mount is live, so an attempt sees what the
checkout holds when it reads a file, including updates made during the
attempt. The design is [Equipped attempts](../docs/design/delivery.md#equipped-attempts).

## Changes to kindling

While `self.maintainer_merges` is true, the default, kindling merges a pull
request that changes anything under `self.paths`, which then always include
`kindling/` and `roles/`, the templates that kindling's roles run on, only after
you approve it. Set it to false, with no `self.paths`, and kindling merges such
a pull request like any other. It decides this from the pull request's diff
against its merge base, never from a label or a title. Such a pull request gets
the label `kindling/maintainer-merge` (create it in the repository, as
`kindling/skip`), which only displays that decision: removing it changes
nothing and kindling puts it back.

Kindling checks, reviews, fixes and rebases this pull request as it would any
other. When it is approved by its reviewer and green, kindling takes it out of
draft and posts one comment asking for your approving review. Give it as a
review on the pull request, and kindling then merges it, guarded by the head
it read; with `merge.queue` off, the pull request must also be up to date, and
kindling closes the issue after the merge, once its drafts are filed. Merging
by hand with `gh pr merge <number> --repo <repository> --squash` stays valid.

The approval is the latest approving or change-requesting review by any login
in `github.trusted`, never kindling's own account, and kindling reads it on
every pass without storing it. It holds for a head whose commit is the one you
approved, or whose diff against the default branch is byte for byte the diff of
that commit, so a rebase that keeps the diff keeps the approval and posts
nothing further. A head whose diff differs, which a conflict resolved
differently or a change by the author gives, needs your approval again and
gets a new comment. A review that requests changes, or a dismissal of your
approval, withdraws it. To have the change altered, request changes in a review
or comment on the pull request after the request: the head goes back to the
author with what you wrote, and a review's comments on lines of the diff are
read through the tracker's `read_issue` tool.

A wording change to a template under `roles/` needs the same approval as a
change to what its attempts may reach or which family judges them, because
telling the two apart would need a reading of the diff that no rule makes
safely. Why a person approves these changes, and the alternatives that were
rejected, are in [github-app.md](github-app.md#approval-and-merging).

### Running a newer build

With `self.update` on, kindling builds the default branch and switches to it
without you. An update is due when its build lacks changes under `self.sources`
and an issue waits for one of them, no job is running, or 30 minutes have passed
since kindling first saw a change it lacks. The 30-minute window matches the
build retry delay and lets a burst of merges share one switch while slots are
busy. Kindling starts the build when it next checks that an update is due and
checks again when the build is ready. The drain finishes the issue passes in hand
and stops taking issues from the queue. Interrupted writing rounds resume in
their retained worktrees.

1. Kindling writes the default branch's head from its own mirror to
   `<state_dir>/update/source` and builds the flake's `kindling` package from it.
   It keeps working meanwhile and never reads or changes your checkout.
2. It runs the new binary's `kindling check`, which loads your configuration and
   probes the Nix sandbox and every harness as a start does.
3. It drains, interrupting running writing harness children immediately unless
   their attempt was already interrupted by an earlier switch. Read-only
   children, checks and GitHub writes finish and their results are recorded.
   A job that reaches another turn or check suspends there, keeping the
   attempt's reported spend against the spend cap without consuming an
   additional attempt. The next process
   resumes in the retained worktree. An interrupted round continues in a
   fresh session, while a completed turn continues with its pending check or
   finished result. If the worktree or branch head no longer matches, it
   starts again from the current state and
   restores any kept author work.
   Once the jobs have ended, kindling fetches the default branch.
   If there are changes under `self.sources` since the checked build, it builds
   and checks the newer head once. If that build or its check fails, kindling
   logs the failure and uses the earlier build. It replaces its own process with
   the selected binary and the same arguments. The process ID stays the same,
   so the user service or the terminal still owns it.

When the initial build or its check fails, kindling keeps running, gives the
reason in the log and in `kindling status`, and tries again after 30 minutes.
Stopping kindling abandons the update, including a build after the drain.

An issue recovering from a diagnosed Kindling fault waits for the update.
`kindling status` shows the wait reason, and an open pull request shows
`Waiting for build`. Once consecutive build failures on commits containing
the fix span four hours, Kindling raises Action needed with the latest update
error. Correct the error and wait for Kindling to run a build containing the
fix, or install such a build, then [release the issue](#action-needed).

If the linked fix's merge commit is missing from the default branch, Kindling
raises Action needed. Bring that commit into the default branch, wait for
Kindling to run a build containing it, then [release the issue](#action-needed).

The harness versions and role instructions come from the build, so kindling
refuses `[harnesses.<name>].version` and `roles.<role>.instructions` in the
configuration while `self.update` is on. A change that adds a role or removes a
setting needs no edit ([Running it](#running-it)). A change whose new setting has
no default fails the check until you add it.

The installed copy stays as you installed it. The service starts through the link
`<state_dir>/update/current`, and each update that passes its check moves the
link to the new build. The service therefore starts the newest checked build
again after a failure, and `kindling/systemd-run` starts it again after a stop
or a reboot. The script points the link at the installed copy when the link
leads to no build, or when you pass `--installed` as its first argument, which
you do after installing a build by hand. A start by hand runs the installed copy, which then updates itself. It refuses a store
that a newer build has moved to another format, and `nix profile upgrade kindling`
from a current checkout replaces it.

The installed `kindling status` continues to show the issue job list across a
self-update. Use an updated CLI and service to see the slot table and window
review.

With `self.update` off, update your checkout to the default branch, run
`nix profile upgrade kindling`, stop kindling, and start it again as
[Running it](#running-it) describes, passing `--installed` to
`kindling/systemd-run` if it runs as the service.

Kindling develops the repository it is built from, so a fix that triage files to
unblock an issue can merge without unblocking anything until you run a build
that contains it. While its build is behind, kindling says so, keeps working,
and holds only the issues that need the newer build:

- *Saying so.* Kindling uses the commit in the binary's Go build information
  when available. For a flake-built binary it finds the newest commit on the
  default branch's first-parent history whose tree equals the packaged source
  tree. On each resync kindling compares the build commit with the default branch
  under the paths the binary is built from, and while they differ it logs once
  per default-branch head that the branch holds changes the running build
  lacks, with both commits and, with `self.update` off, the steps in
  `self.rebuild`, and `kindling status` prints the same first. It keeps working every issue.
- *Holding an issue.* An issue whose closed blocker, linked by kindling, merged
  a commit that changes those paths and that the build does not contain, with
  no attempt recorded on the issue since, waits before any attempt the blocker
  grants is spent. `kindling status` gives the blocker and both commits as the
  reason. An ordinary build wait raises no Action needed statement or hold
  label, so the issue continues by itself once a build that contains the
  commit runs. A diagnosed recovery can raise Action needed if Kindling has
  no way to get the fix or its self-update keeps failing. If kindling cannot
  establish its build commit, it logs a warning once and shows it in
  `kindling status`. The ordinary rebuild rule is off while the identity is
  unresolved.

The paths the binary is built from are `kindling/` and shared packages it
imports (`agent/`, `issues/`, `internal/filelock/`), with `go.mod`, `go.sum` and
`flake.nix`, listed in `self.sources`. They are wider than `self.paths`, which
only decide what you merge: a change to `issues/` that kindling merged itself
still needs a newer build before kindling runs it.

| Considered | Outcome |
| --- | --- |
| Kindling builds the newer version, checks it and replaces its own process | Chosen. Kindling's sources change many times a day, and each manual rebuild needed you to notice it, stop kindling and start it again. The running binary builds and checks its successor. The switch drain suspends rounds so the next build can run a pending check or use a finished result in the retained worktree. A build that passes the check and then fails at once is started again every minute until you stop the service and install a working one. |
| Have the service start the installed copy again after a failure | Rejected. That copy falls behind with every update, and may refuse the store or lack what the configuration now sets. |
| Let kindling edit your configuration when a change needs it | Rejected. The file holds the limits you set on kindling. A change that needs a setting ships its default in the build instead. |
| A supervisor beside kindling that builds, checks and restarts it | Rejected. It is a second program to build, test and keep working for what kindling can do before it exits. |
| Print the steps and leave the rebuild to you | Kept only for `self.update = false`. It puts you in the path of work that needs no decision from you. It adds no review: with `self.maintainer_merges` off, the code you would build is the code kindling merged. |
| Switch after every merge | Rejected. Each switch drains every slot, and most issues do not depend on the change. |
| Carry on without a newer build | Rejected. The issue the fix was merged for is retried on the old build and spends its attempts on a failure that is already fixed. |

[github-app.md](github-app.md) proposes that kindling act as its own GitHub
App, after which your approving review, not your merge, approves such a change.

The `web` setting under each role enables the harness's web search and fetch.
The example enables it for the implementer, designer, planner, resolver and
fixer. Copy those role settings into an existing configuration to enable the
web tools there. Configuration rejects it for the reviewers, checker, risk judge,
rechecker, scout, architecture reviewer, triager and diagnoser.

## Risk

`risk.paths` and `risk.label` always send a change to the risky-change reviewer.
For any other change the risk judge, a cheap model, reads the diff and decides.
Its categories are in `roles/risk-judge.md`. A risky verdict stands when a later
push changes the diff. An ordinary one holds while the change is kept, so a clean
rebase is not judged again and a fix is. If the judge fails twice on a change,
the change counts as risky.

The risky-change reviewer can hand a change that only the judge marked to the
ordinary reviewer, by returning `low_risk` with a reason instead of its first
review. This is not a review: the ordinary reviewer still reviews the change in
full. If the diff changes afterwards, the judge looks at it again.

`[roles.risk-judge]` turns this on. Without it only `risk.paths` and
`risk.label` mark a change; the planner no longer does.

## Action needed

When only you can move an issue, Kindling records a hold and posts a statement
on the issue. If the issue has an open pull request when the hold is raised,
Kindling posts a comment there linking to the statement. It then adds
`kindling/action-needed` to the issue and that pull request. A later pass resumes
any unfinished writes.

The issue stays held while the issue, its open pull request or any pull request
the hold record covers carries the label. Kindling adds a replacement to the
record when it sees the replacement open with the label. Remove the label
wherever it is still holding the issue, including from a closed or merged pull
request. Kindling can take until its 15-minute sweep to notice a label removed
from a closed pull request. Only you remove these labels. If you remove one
while Kindling is still raising the hold, it uses GitHub's events to respect the
removal. If the event list lags and the label reappears, remove it again. Once all
the hold labels are gone, work continues with fresh attempt and triage allowances.
Reply on the issue so your comments go into the next brief. You can also apply the
label yourself to the issue or its open pull request. Kindling records the hold
where you put it. A job already running when you add the label can finish.

After an implementer reports `done`, kindling reloads the worktree's development shell
and runs `commands.refresh` with network, so a tool added to `flake.nix` or a
dependency added to the code is there for the checks and the next turn. This
runs what the agent declared with network access, with only the worktree and
the build caches visible.

When an attempt adds a tool to `flake.nix` and reports an `environment` need,
kindling only reloads the development shell. It reports each named command as
provided or missing and resumes the session. A reload spends no check round.
`limits.reloads` defaults to two. When the reload allowance is spent, kindling
sends the tool list and latest reload report to triage as a `prerequisite` need.

`limits.attempt_timeout` bounds one harness turn and one configured command.
The example sets it to 30 minutes. If an implementer times out, repeats a check
failure, or spends its check rounds, kindling asks the session for a handover in
one turn bounded by `limits.handover_timeout` (five minutes by default). When
kindling obtains no handover, it builds one from the outcome and check report.
The next author brief includes handovers since the last successful delivery.
The first timeout on a profile grants a fresh attempt on that profile while
attempts remain.

When a delivery ends without a push, kindling keeps the worktree state,
including untracked files. At the same clean starting commit, the next
delivery gets those files as uncommitted changes. When the base has changed or
the checkout is already dirty, the launch includes `/launch/kept.patch`.

The triager reads why an issue stopped and decides what unblocks it: try again,
wait for an open issue, open a task or a design issue, or hand it to you.
Kindling carries the decision out: it files the issue through the filing
operation below, which records it as blocking this one, and uses an issue the
request repeats instead of opening another. A deferral grants one author
attempt for a retry or two when the linked blocker closes. Spent attempts
still count while the issue waits and after it resumes. Triage guidance goes
into the next author's brief. When kindling refuses a decision, it records
the problem and returns to triage with the refusal in the brief.

Triage first checks whether the issue still holds against current linked work, a tracker search and the default branch. A `close_issue` recommendation runs one read-only designer to account for every requirement and Done-when criterion. If the designer finds the issue still stands, triage continues within its budget with the designer’s reason. An unresolved assessment raises Action needed.

For a confirmed closure, kindling saves the account in its local store before integrating moved work into existing issue bodies or filing keyed drafts. It verifies both directions of the dependency transfer, closes only the recorded pull request without merging, and deletes its branch with a lease on the recorded head. A changed pull request, ref or destination body, a stacked pull request, or a dependency cycle can require Action needed. Once the transfers and pull request cleanup are visible, kindling records the destinations locally, posts where the work went and closes the source as not planned. Its epic parent counts the closed source among its direct members. A designer or ordinary triage run that fails is asked again, up to the bound on failed runs in a row, and a source issue that changed after triage goes back to triage.

A `change` revises a readable plan with triage's guidance and the latest review of the recorded pull request. A
`redo` starts the plan afresh from the corrected issue when the work still matters. A `split` files the first part as a sibling or
standalone blocker and plans the remainder once the blockers close. Triage also
names the source's dependants that need only that part: each is linked to it,
and its link to the source is then removed. An `existing` decision likewise
names dependants whose need has already merged, and kindling removes their links
before it adds the new blockers, so a stale link does not read as a cycle. All
three rewrite the issue body and leave the prior plan comments readable.
When a pull request is open, triage chooses whether to keep it for delivery
under the replacement plan or close it with a reason and delete its branch.
A kept pull request gets a full review after delivery, even when the head
is unchanged.
A `redo`, a `split` or a closed pull request also drops the work kept from
earlier attempts, as does any replan at the issue's cost ceiling. Any other
`change` leaves it for the next author.

The plan an unplanned issue gets before triage is recorded as a replan that
kindling decided itself, and counts as one: it adds one planner attempt and one
author attempt, and its replacement plan begins with zero rejecting reviews.

Each completed replan adds one planner attempt. A change or redo adds one
author attempt and a split adds two after the blocker closes. Spent attempts
still count and the replacement plan begins with zero rejecting reviews.
A maintainer release renews the budgets and preserves the accepted scope and
disposition. When the hold came from a `prerequisite` need, kindling links
named issues that are still open and waits for them, including at the
generation bound. It skips closed issues. A missing issue, a pull request or
a cycle prevents all new links from that set. A refused stop goes to triage
with the reason. A resolver or fixer instead follows the ordinary conflict
or CI path, and a released issue at the generation bound resumes its work.
Failed runs count toward the `limits.triages` allowance for
ordinary decisions. The issues design says which
[splits that landed](../docs/design/issues.md#splits-that-landed) that allowance
does not count, and what bounds them. Issues kindling filed are triaged like any other, but
each issue carries a generation in its origin marker: the number of triage
filings in the chain that produced it. Triage and closure filings get the
source's generation plus one, and other roles' drafts get zero. Markers
written before the field existed count as generation 1 when triage filed
them. An issue of generation 2 or more, such as the prerequisite of a
triage-filed prerequisite, gets no ordinary triage. When that allowance is
spent, or the generation bound is reached, final triage can choose `existing`
to link open prerequisites or `maintainer` to write the maintainer's statement.
Kindling allows up to four final `existing` decisions between releases,
including refusals. After that the brief offers only `maintainer`.
If final triage fails, returns an unavailable action, or its link is refused,
kindling raises Action needed with the stop reason and evidence.

When triage files an issue for a defect in merged code, its body states the
root cause or what is needed to find it. Kindling labels it `bug` and sets
`Priority` to `p0` when the defect fails a check on the default branch or the
checks of several pull requests. An issue a request repeats keeps its priority
and labels.

A failure on the default branch needs no stopped issue to be noticed. Each poll
kindling reads the Actions jobs of the default branch's head, and when one has
failed it files one `kind/task` issue with the `bug` label and `Priority` set to
`p0` for all failed jobs of that commit. The issue names the commit, links the
failed jobs and ends with the log of the first, and asks for the root cause.
While an issue filed this way is open a newer red commit files
nothing, since fixing that issue is the work; a closed one stands for its own
commit only, so the next red commit after it closes gets a new issue. A green,
running or cancelled head files nothing.

### Reviewed replacement

After a positive scope diagnosis, Kindling can offer restricted triage one
reviewed replacement in the issue's lifetime. The offer needs an ordinary
split slot, an eligible filing origin and the full admitted diff of an owned
implementation with a checked review. The triager accounts for every
acceptance item and current checked blocker across two to eight ordered tasks.
It can still choose the single-part split when that action is available.

Kindling closes the recorded PR without merging and retains its pull-request
ref. It files the tasks in order under the source's open epic or as standalone
issues. Their verified waits keep each later task behind its predecessor.
The first task inherits the source's open blockers. Each open dependant keeps
its original wait until Kindling verifies and records its wait on the last
task. The closing comment lists the PR and the ordered tasks. The source
closes as not planned and retains its charges. Each task receives its own
plan and spend allowance as it becomes ready. Set `issues.user_facing` to the
repository labels that mark operator workflow changes. If any configured
label is on the source or its PR, at least one part must describe an operator
workflow. Kindling applies the first configured label to each such part.

A held endpoint pauses the transfer. If a conflicting edit or a missing
verified link raises Action needed, check the recorded PR, parts and waits.
Repair the conflict and remove the Action needed labels to resume the same
batch. After a restart, Kindling verifies the same waits and closing account
before it releases the parts. Reopening the source raises Action needed for
reconciliation with the tasks named in its closing account.

### Diagnosis

Before an issue becomes Action needed, the diagnoser looks for the cause, and in
particular whether kindling is at fault. It reads the default branch, the stop,
the issue's history and the ends of its latest attempt streams, on a profile of
the other model family from the attempt that stopped. It can have a task or a
design issue filed that blocks this one, name open issues that already fix the
cause, try again with guidance, or leave the issue to you with the cause in the
statement. The label goes on only in that last case, so nothing has to remove it.

An issue gets one diagnosis between your releases. After two review rejections
with new checked blockers, Kindling can use it early when the diff touches at
least 20 files, changes at least 1,000 lines, or review has used at least half
the charged spend. The assessment runs before the next repair or replan while
a split is still available. If it returns `continue` or fails below the
ceiling, Kindling resumes the interrupted route with the same allowances.
When Kindling's own update interrupts a diagnosis, it continues the saved
grant afterwards if the stopped delivery still matches. An early assessment
is dropped and still counts against the diagnosis allowance.

For a reviewed delivery, the diagnoser judges scope and fault separately.
When both warrant action, Kindling keeps the PR head while waiting for the
fix and for the running build to contain it. It then offers restricted triage
if the reviewed delivery still matches and spend permits. A fault alone
follows the ordinary fix recovery.

A later stop that needs diagnosis comes to you. So does an unusable diagnosis
at an ordinary stop or at the ceiling. An issue
at the end of a chain of triage or diagnosis filings gets none. A design review
that exhausts its attempts or rounds goes directly to Action needed. An
attempt's `maintainer` need, drafts with no recorded author and a closure under
way also skip diagnosis. When the fix changes kindling, the issue waits for a
build that contains it once it
merges. When ceiling recovery is due, Kindling first rebases a kept pull
request if the ordinary rebase rule calls for it. It uses the recorded rebase
to continue recovery on the new head. If a build switch interrupts a replacement,
Kindling finishes it on the retained worktree first while the pull request head
still matches, then rebases if needed. If recovery still stops, the Action
needed statement names the installed fix and the reason for the stop. Remove
the Action needed labels as described above to continue work.

`[roles.diagnoser]` turns this on.

### Requirement judgments

A planner, implementer, designer or investigator can stop over a conflict
between stated requirements. When the author identifies a reversible choice
within the repository, Kindling pauses delivery and runs one read-only
Requirement judge. It prefers a different model family from the stopping
author, using the Designer's profile order by default. The grant counts
toward the issue's spend. It is available below the issue ceiling while an
ordinary author attempt remains, once per issue between maintainer releases.

A choice appears in one issue comment, with the old clause, replacement,
sources, reason and rejected options. The open pull request links to the
comment. The next author and reviewers receive the recorded criterion
alongside the original issue. A separate design question goes to bounded
triage. A refusal, failed judgment, changed inputs or exhausted allowance
raises Action needed with the original conflict.

For this repository's rollout, use #754 as the first requirement stop.
Once the build with the judge is running and the issue's prerequisites
permit delivery, remove `kindling/action-needed` from both #754 and #1105.
Kindling stays idle while either label is present. After release, every
author attempt sees the saved conflict and options until an author finishes,
with or without a change, or stops again with a need. A finished plan settles
only a planner's stop. If the conflict still blocks delivery, the author
returns a fresh scoped need. The release supplies no choice about admission.

Before a decision merges, you can add `kindling/action-needed` to the issue
or its open pull request, add or edit an admitted comment on the issue with
replacement direction, and remove the label from both places. Kindling gives
the new direction to a fresh author and requires the usual checks and review.
A release without new or edited admitted direction keeps the choice in force.

### Filing

Kindling sets the `Priority` issue field when it files an issue with a priority.
A defect that fails the default branch's checks or the checks of several pull
requests gets `p0`. Other work expected to touch `kindling/`, including mixed
changes, gets `p1`.
Any open issue explicitly named in the draft's `blocks` raises that priority to
`p0`. The rule applies to every drafting role. An existing issue found
by duplicate matching or by replaying a filing keeps its priority and labels.
If Kindling cannot look up the field or option, or GitHub drops or refuses the
value on create, the issue is filed without the value and Kindling logs its
number and the intended field and option.

Every issue kindling opens goes through one operation, triage's, the
designer's and the follow-ups' included. The designer's drafts are filed after its
design merges, with the design issue as their source; the follow-ups of any other
issue, the author's and the last review of the merged head's, are filed after its pull request merges, with the pull request as their
source. A draft has a title, a body in this repository's form, a kind (task, design,
spike or epic), `area/*` labels, a parent, and what it waits on and what waits
on it.

Each draft has a key that its drafting role gives it, and the filed issue carries
it in a hidden marker. A draft whose key is already on an issue kindling opened,
open or closed, files nothing, so a repeated pass files each draft once. A draft
that repeats an admitted open issue is not filed: that issue stands for it, gets the
links the draft needed, and gets one comment giving the draft's Done-when. A draft
is never compared with another draft of its batch, and one that matches an issue
closed within the last 30 days is filed as new, its body naming the closed issue.
A draft is never compared with an issue it names as blocking it or blocked by it.
Kindling takes every strong match as a duplicate and asks no model, so a wrong
match shows as that comment on an issue the source now waits for. Issues under
the draft's parent are compared first, and an epic is compared only with epics.

A draft from a merged review goes through intake again if its match closes or
is deleted before the source's filing completes. Kindling retires a pending
draft comment on a deleted match. During a saved epic split, Kindling holds
the source if any matched issue closes or is deleted. Reopen a closed match and
remove `kindling/action-needed` to retry, or resolve the remaining filing by hand.

A draft may name an open epic, or an earlier epic draft, as its parent. One that
names none becomes a sub-issue of the parent of the issue being closed (the
source for a design and triage, the issue the pull request closes for
follow-ups) when it has one, and is never compared with that issue.

The designer's brief lists the open epics admitted at the last resync,
with their parents and counts of open and closed direct children. After a
restart, the brief says the open epics are unknown until a resync reads them.
It also names the design issue's parent if it has one. The designer normally places
drafts under an existing, new or child epic and explains its choices in the
result summary. An epic is optional for a batch, and drafts with neither
parent field set use the default placement above.

An epic is filed with the issue type Epic. A filed issue that someone moved to
another parent keeps it. Drafts are filed in order, then linked as blocked by what
they wait on; no link is removed, and a link that would close a cycle makes the
source Action needed. Every parent and link is read back before the batch counts
as filed, since an accepted write is not proof, and a pass that stops partway is
repeated safely. Newly created issues stay out of scheduling until placement
and links are verified.

When an epic has 100 direct children, including closed ones, Kindling pauses
the pending placement and reserves that epic for the batch. It records the
request in the local record for the filing's home issue and runs the Designer
in read-only epic split mode. The Designer groups related existing children into new epics.
Kindling validates the membership, eligibility, ancestry and freed capacity,
then saves the plan. Each group is created by a distinct filing key. Kindling
moves its existing children before attaching it to the full epic, retaining
the original ancestor blockers while the group is unattached. It reads each
parent and group membership back before continuing the original filing and
links. A restart resumes the saved plan. Other filings wait for the reservation
and count again before placing their own children.
A refused grouping or conflicting move follows the filing refusal path.
A partially applied split keeps both affected epics open until the hierarchy
has been verified. When a filing can no longer run, Kindling archives its
unapplied split. If the split was partly applied, the next filing that needs
the epic finishes the saved plan before placing its own children. Kindling
releases the abandoned batch's registration as on refusal and reconciles
verified groups once the refused draft identities retire. If recovery is
refused, the waiting filing follows the refusal path with a reason naming
the split's home issue and epic. For Action needed, repair the hierarchy and
remove `kindling/action-needed` from the issue carrying the hold to retry.

An epic draft states a `**Done when:**`. For undesigned work elsewhere, the
designer drafts a child epic under the other epic and a design under the child.
The consuming task waits on the child epic through `after`; the design files
the implementation before it closes. Kindling records only explicit dependency
links. An epic without a Done-when is refused with the other malformed drafts.

Kindling refuses a batch over `limits.filed_drafts` (20), a malformed draft,
or a parent or link that is not an open issue of the right kind before filing
anything. A refusal goes back to triage for a triage draft. The other filing
paths raise Action needed with the reason. A refusal releases the home and
existing epic reservations, except that a partially applied epic split
retains its affected epics until the hierarchy is verified. Kindling releases
a registration as on refusal
when its home closes with no remaining filing work, or when the same source
registers a new batch for that home. Drafts the refused or released batch
created stay out of scheduling while the hold on the home stands. On resync,
if the home is no longer held or the refusal raised no hold, those drafts are
eligible for ordinary scheduling without the refused links, which the
maintainer completes by hand.
A resync between hold release and the retry may schedule a draft just before
its links are retried. A closed issue that stands for an
ordinary triage task or design also sends the source back to triage.
An explicit split skips similarity matching. Its
origin key recovers the first part even after it closes, and the closed
part settles the wait. A marker in the source body keeps it scheduled
between filing and completion, and the ledger records the decision and
its completion. A closure draft likewise skips similarity matching and recovers by the close decision and its draft key. A closure destination that has since closed needs resolution before the source can close.

[docs/design/issues.md](../docs/design/issues.md) describes these states. What
of it kindling does not yet implement is tracked in the sub-issues of #171.

## Known gaps

These are the points of [runner.md](../docs/design/runner.md) that kindling does
not close:

- Authoring attempts have the whole network, because a filtering proxy is out of
  scope, and can read their model sign-in, so it can leave the machine. That
  sign-in acts on the model account and can be revoked by signing in again. For
  Codex the whole `CODEX_HOME` is mounted, including its global `AGENTS.md`.
  Checks run with no network.
- Web content can steer an author's output. Offline checks and review by roles
  without web tools bound the effects of a steered change.
- Spike grooming resolves duplicate drafts by mechanical match. An earlier
  filing that closed stands for its follow-up and adds no link. Releasing a
  grooming refusal starts another investigation. A filed spike joins the
  selection when it blocks selected work.
- The kept ref `refs/kindling/kept/issue-<n>` lives only in this machine's
  mirror. Kindling drops the work once the push that carried it is settled as
  landed, even if the push reported an error. A push that did not land keeps it.
- One build cache is shared by every issue, so an attempt or a check on one
  issue can write what another issue's check reads.
- Prices for Codex models in the example configuration are placeholders.
- With `merge.queue` off, kindling acts as the merge queue. A pull request
  merged by hand between kindling's up-to-date check and its merge lands
  kindling's change on a default branch its CI never saw.
- A trusted login's approval of a change to kindling's own paths holds while the
  head's diff against the default branch is byte for byte the approved commit's.
  A rebase that moves a hunk's line numbers, or an approved commit that the
  mirror no longer holds, voids it, and you are asked again. Merging by hand
  keeps the gap in the previous point.
