# seed

The seed is a disposable, single-process orchestrator that develops
katl-orchestrator until katl-orchestrator can develop itself. It applies the
[north star](../docs/north-star.md)'s principles in one local process, with
none of the control plane, runners or store:

- The control loop is code. Models are called only to implement an issue and to
  review the result.
- Every model call is one bounded attempt with an explicit `harness/model/effort`
  profile, a brief and a result checked against a JSON Schema.
- Agents hold no authority. An attempt runs under bubblewrap and sees only its
  worktree, its harness's sign-in and `/nix/store`. The seed itself commits,
  pushes, opens pull requests and posts findings.
- An attempt's environment comes from the commit's own development shell
  (`nix print-dev-env`), never from the host.
- State lives on GitHub. Each issue's phase is derived from the issue, its
  pull request, CI and two comments the seed rewrites in place: a ledger of
  attempts on the issue and the latest review on the pull request. A restart
  loses nothing but the attempts in flight.

Nothing outside `seed/` imports it, and it fixes no interface for the real
packages. Delete it once the runner and the WorkItem controller can take over.

## Running it

From a checkout of this repository:

```
nix develop path:. -c go build -o ~/.local/bin/katl-seed ./seed
cp seed/seed.example.toml seed/seed.toml   # ignored by version control; edit it
katl-seed run -config seed/seed.toml
```

The role instructions are read from that checkout when the seed starts, never
from the commit an attempt works on. The built binary is what runs, so a merged
change to `seed/` takes effect only when you rebuild it.

It needs `gh` signed in as the maintainer, `git`, `nix`, `bwrap` and coreutils on `PATH`,
and each configured harness installed from Nix and signed in. It logs to
stdout. While it runs:

```
katl-seed status -config seed/seed.toml   # what each issue is waiting for
katl-seed resync -config seed/seed.toml   # look at GitHub now
```

Spend is reported, never enforced. Each attempt's cost, priced from the
harness's token usage and the configured model prices, is in the `attempt
ended` log line and the issue's ledger comment, and `status` totals it per
issue and across the issues the seed has seen since it started. The limits
that stop work are the attempt, round and runtime limits.

The seed works on every open issue that carries all of `issues.labels` and
none of `issues.exclude`; the example selects `kind/task` and lets blocked-by
links set the order. Label an issue `seed/skip` to keep the seed off it.

## What it does with an issue

On each pass, the seed works out the issue's next step from GitHub, takes at
most one step and moves on. Waiting on CI or on you costs nothing.

| What GitHub shows | Next step |
| --- | --- |
| No pull request, and an issue GitHub records as blocking this one is still open | Wait; the blocker's merged PR closes it |
| No pull request on `seed/issue-<n>` | Implement: worktree from the default branch, the prepare command, the implementer, then the fix commands and the check command, with up to `limits.rounds` fix rounds that resume the same session. The implementer only writes; the seed formats and checks |
| Checks pass | The seed commits with the agent's message, pushes the branch and opens a draft pull request |
| The PR conflicts with the default branch | Rebase it. A clean rebase is pushed by the seed and keeps the review. Otherwise the implementer resolves the conflict markers in the PR's change replayed onto the default branch, and the result is reviewed again |
| CI failing on the head | Implement a fix, with the failing job's log in the brief |
| CI running | Wait |
| Head not reviewed | Review, by the first reviewer profile whose model family differs from the author's |
| Review asks for changes | Implement a fix, with the findings in the brief |
| Approved and green, but the default branch has moved since | Rebase it as above, so CI runs on exactly what would merge. That run is the merge check: if it fails, the implementer fixes it like any CI failure, told the failure may come from work merged since, and the fix is reviewed again |
| Approved, green and up to date | Squash-merge it, guarded by its head commit, which closes the issue and unblocks the issues it blocks. The squash commit takes the head commit's message, which the implementer writes for the whole change, with `(#PR)` on the subject and `Closes #N` in place of `Refs #N` |
| Attempt limit, an agent's question or repeated harness failures | Label `seed/stuck` and record why in the ledger |

`seed/stuck` holds the issue until you remove the label, which grants a fresh
attempt allowance. To answer an implementer's question, comment on
the issue and remove the label: comments from allowed authors go into every
brief.

## Known gaps

These are the review findings in [runner.md](../docs/design/runner.md) that the
seed does not close:

- An attempt has the whole network when it has any, because a filtering proxy is
  out of scope. Checks run with no network.
- The model sign-in is readable inside the attempt. For Codex the whole
  `CODEX_HOME` is mounted, including its global `AGENTS.md`.
- Attempts are child processes, so stopping the seed abandons them. The next run
  starts them again from GitHub, which costs the abandoned attempt's tokens.
- Prices for Codex models in the example configuration are placeholders.
- The seed acts as the merge queue, which holds only while it is the only
  merger. A pull request merged by hand between the seed's up-to-date check and
  its merge lands the seed's change on a default branch its CI never saw.
