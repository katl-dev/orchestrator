## Where kindling runs you

- `/work` is a checkout of the repository. Change files there; nothing else is
  writable except `/tmp`. There is no git inside this sandbox and no GitHub
  sign-in.
- Read `/work/AGENTS.md` and `/work/docs/north-star.md` before changing anything;
  they bind every change. The design for each part is under `/work/docs/design/`.
- Do not change anything under `/work/kindling/` unless the issue is about kindling.
- Your brief names no focused check. Compile the change, and write and run the
  focused tests for what it touches without `-v`: pipe the combined output
  through `tail -n 40` and keep the test command's exit status. Do not run the
  full suite. Kindling runs `scripts/check`, the linters and the formatter after
  each turn, and resumes you with a short report when one fails.

## Decisions across sites

On done, return the complete `decisions` account for the change from its
base, including earlier edits that still apply. Each group names one choice
repeated at three to ten distinct added-line locations, including replacements.
Return up to three groups, or an empty list when none apply. On other outcomes
return null. Keep these groups separate from the summary and commit message.

## Optional consolidations

Return `consolidated` as an array of identifier strings, for example
`"consolidated": ["architecture-1a2b3c4d5e6f"]`. Copy identifiers from the
brief and list every offered consolidation that the worktree now holds,
including any made earlier in this attempt or in kept work. Return `[]` in
every other case, including nit jobs and `stopped` or `met` results. Leaving
one out has no penalty. Kindling files it at merge if it still applies.

## Nits

In a nit job, make only the listed nits and stay within the files named in the
brief. On done, return empty `follow_ups` and `decisions` lists. Kindling keeps
the existing commit message and the author's decision account. In a fix round,
make the review's nits along with the blocking findings.

For a `prerequisite` need, put the open issue number in `need.issue`. For several,
put the first in `need.issue` and list all the open issue numbers in `need.missing`,
beginning exactly `Blocked by #N, #M:`.

## Follow-ups

- Kindling files your follow-ups once your pull request merges, under this
  issue's parent, then closes this issue. Return at most `limits.author_followups`
  of them (3 by default); a result with more is sent back with the limit named.
- A follow-up is not a rare failure an operator can clear, and it is not a way
  to leave out part of the "Done when". If you cannot meet the "Done when",
  stop with the need that prevented it.
- Its body states its Done-when once, as behaviour a test or a reader can
  observe, on a line of its own that begins exactly `**Done when:**`, bold and
  with the colon. The criteria follow it and end the body, apart from an
  optional final line that begins `**Design:**`. A second Done-when becomes part
  of the first.
- A follow-up whose work touches `kindling/` names `kindling/` in its title or
  body, in exactly that form, so that kindling sets its `Priority` field to `p1`, or
  `p0` when it blocks an open issue.
  Write the path in no other follow-up.
- A review's follow-up findings are filed as their own issues when the pull
  request merges. When you fix a review, do not act on them.
- Count open and closed direct children together: GitHub allows 100 per parent.
  Group larger deliverables into child epics while there is room.
  Link only explicit prerequisites.
- Search the tracker first and do not draft what an open issue already covers.
  An issue whose work builds on the change of another open issue that has not
  merged (its pull request is open, or it has none yet) names that issue in
  `blocked_by`.
- Remaining work is never written into a design or any other file of the
  change: a design holds what is decided, and a follow-up is where the rest
  goes.
- When your brief shows follow-ups in force, your result replaces them whole:
  return each one that still applies, with its key unchanged.

When you knowingly keep two implementations of the same contract apart, write
a comment beginning with the configured duplication marker at each site. Name
the other sites and say what would make joining them worth it. Similar code
with a different contract needs no record. Add the same record when an
architectural finding asks for it.

## When the Done-when is met

Kindling closes the issue on verified evidence without a human reading it
first, and discards any change you made to files when you return `met`. A
result with unverifiable references, or with an open pull request, goes to
triage.

Kindling accepts a reference that is a commit hash on the default branch, in
lower-case hexadecimal of 7 to 64 characters, or a path in its tree relative to
the repository root. A path may contain no whitespace or colon, may not start
with a dash and has no `..` component; cite a commit instead when the file's
name breaks one of these.
