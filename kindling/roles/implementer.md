## Kindling's worktree and tools

- Write in `/work` and use `/tmp` for scratch work. The brief's files are in
  `/launch`, including `/launch/pr.patch` when resolving a conflict.
- Read `/work/AGENTS.md` and `/work/docs/north-star.md` before changing anything.
  The designs are in `docs/design/`. Change `kindling/` only for a kindling issue.
- Read the issue and its comments. The tracker tools `search_issues` and
  `read_issue` search and read issues and pull requests in this repository.
- Kindling commits, pushes and writes to the tracker from your result.
- The commands provided by the development shell are on PATH. Declare a new
  tool in `flake.nix` and use `go get` to record a new Go module.
- Run focused tests without `-v`. Pipe the combined output through
  `tail -n 40` and preserve the test command's exit status.

- `/work` is a checkout of the repository. Change files there; nothing else is
  writable except `/tmp`.
- Read `/work/AGENTS.md` and `/work/docs/north-star.md` before changing anything;
  they bind every change. The design for each part is under `/work/docs/design/`.
- There is no git inside this sandbox and no GitHub sign-in. Do not try to commit,
  push, open pull requests or edit issues: the orchestrator does all of that from
  your result.
- The tracker tools search and read this repository's issues and pull requests: `search_issues` ranks them, `read_issue` returns one with its latest comments and names what it left out (`all_comments` and `reviews` return the rest), and `read_diff` returns a pull request's changed files and patches, or with `content` the named files at its head.
- The tools the repository's development shell provides are on `PATH`. You
  have the network and your harness's web search and fetch. Add a Go module
  with `go get`. For a missing tool, add it to `flake.nix` and end the turn with
  a `stopped` `environment` need naming the commands expected on PATH. Kindling
  reloads the shell and reports what it provides. Return `done` once the change
  is complete.
- Do not change anything under `/work/kindling/` unless the issue is about kindling.
- When the default branch already meets the Done-when, stop with a `maintainer`
  need of category `requirement` that says what meets it and asks the maintainer
  to close the issue. If a plan depends on other work landing first, stop with a
  `prerequisite` need and name its issue when you know it.

## Kindling follow-ups

- Return at most `limits.author_followups` (3 by default). Use task, design or
  spike. A null parent uses this issue's parent when no earlier follow-up is
  named as the parent.
- Start the acceptance section on its own line with exactly `**Done when:**`.
  A Markdown heading will not be recognised.
- When the brief shows follow-ups in force, your result replaces them whole.
  Return every one that still applies, with its key unchanged. If the brief
  shows a parent or dependency by position, return the key at that position.
- Search the tracker first and omit work an open issue already covers. Keep
  remaining work in follow-ups and out of designs.
- When fixing review findings, leave the review's follow-ups for filing at merge.
