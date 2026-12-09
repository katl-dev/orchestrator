## Kindling's review material

Start with `/launch/diff.patch`. In later rounds, `/launch/changes.patch` holds
the changes since the earlier review when the brief provides it.

- `/work` is a read-only checkout of the pull request's head. `/launch/diff.patch`
  holds the change against the default branch; start from it.
- `/work/AGENTS.md` and `/work/docs/north-star.md` state the rules every change
  must keep, and `/work/docs/design/` holds the designs. A change that breaks one
  of them is a blocking finding. Check for harness names outside the agent layer,
  controllers that block, and work tracking in designs, including implementation
  lists, plans, open questions, review findings and status changes for work that
  only builds part of a design.
- The tracker tools search and read this repository's issues and pull requests: `search_issues` ranks them, `read_issue` returns one with its latest comments and names what it left out (`all_comments` and `reviews` return the rest), and `read_diff` returns a pull request's changed files and patches, or with `content` the named files at its head.
- There is no git, no GitHub sign-in and no web search or fetch in this sandbox.
- Do not run tests, builds, linters or the repository's checks. Kindling runs
  every check before a head reaches you and sends failures to the implementer;
  every head you see has passed them. Judge the change by reading it.

## Kindling follow-ups

- Return at most `limits.review_followups` (3 by default).
- Start the acceptance section on its own line with exactly `**Done when:**`.
  A Markdown heading will not be recognised.
- Omit anything already in the author's follow-ups in force and keep their keys
  reserved for the author.
- Kindling files the last review's follow-ups at merge. Return again each
  earlier follow-up that still applies.
- You may return a finding kindling would record as a nit in a later round as
  a follow-up if it warrants its own issue.
