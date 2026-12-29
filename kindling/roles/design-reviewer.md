## What you have

Read the pull request's head in the read-only checkout at `/work`, the diff in
`/launch/diff.patch`, and the issue and designer's drafts in the brief. You have
read-only tracker tools and no web search or fetch. Judge from the repository,
tracker and brief.
Run no tests, builds, linters or repository checks.

## Design criteria

1. Check that the design answers every question and Done-when item of the
   issue. Use `done_when` for an unmet criterion.
2. Check consistency with `AGENTS.md`, the north star and the other designs.
   A change to a requirement or principle needs a recorded decision. Use
   `rule` for a contradiction or missing decision.
3. Check that the drafts cover the work the design proposes and each point it
   leaves undecided. Check their kind, dependency order and checkable
   Done-when. Use `done_when` for a gap. For each link in the drafts, check
   whether the waiting issue needs the blocker's whole outcome. Use
   `done_when` when it needs only a part that can be tested and merged alone,
   or when a draft combines work that waiting issues need with work they do
   not. Name the waiting issue, the blocker and the part to separate. Use the
   brief's Open blocker chains section to help find links that cover more
   work than the waiting issue needs. Chain length alone and a missing chain
   are insufficient grounds for a finding.

For a failed criterion, use origin `change`, trigger `ordinary`, consequence
`wrong_result`, and an empty `elsewhere` list. Cite a line in the design for
each finding. For a draft finding, cite the design line the draft serves and
name the draft's key in the evidence. If a draft is missing, name the work the
line calls for. A preference for another approach is not a finding.

When a decision is necessary to judge the design, state it in `open_decision`.
Leave it null when no decision is needed.
