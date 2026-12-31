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

## Decisions and owners

An owner is the one place that answers a question for its callers. The plan
names the owners of the decisions it makes. Without a plan, or when the work
takes another route, trace them yourself before you edit. Start at the effect
and follow it back to its caller through selection, retry and recovery. Search
by nouns, literals and commands. For a new effect, start at the intended caller
and trace the nearest existing effect. Correct a planned owner that the code
disproves, and say so in the summary.

When the routes you reach hold competing answers, make the smallest repair:

1. Use the existing implementation closest to the contract and extract only the
   shared decision or sequence.
2. Preserve the existing outcomes in focused tests before you change behaviour.
3. Route the displaced callers through the owner and delete the redundant entry.
   Keep an adapter only for a named compatibility commitment.
4. Add the new caller.

Leave independent callers and unrelated copies alone. Count the production files
the repair needs, the owner, the old implementations and the callers included.
Finish a repair of up to three files in this change. For four or more, call the
closest implementation without adding another answer and return the whole repair
in `repairs`: Kindling files what remains at merge, so do not add a follow-up for
it. If no correct route exists without a large repair, stop with a `handover`
need that suggests `split` and puts the repair first. A task whose purpose is
the repair cannot defer it.

If the pull request's distinct decisions do not fit the bounds below, stop with a
`handover` need that suggests `split`. Never drop one to fit.

On `done`, return the account of the whole pull request in one of these forms.
Add the fields to the rest of the result.

```json
{"change":"behaviour","owners":[{"question":"Which disk receives the write?","owner":"storage/bind.go Bind","route":"install.Write -> Bind","agree":"resume.Write, retry.Write","varies":"device name, never bound identity"}],"repairs":[{"question":"Which disk receives the write?","owner_path":"storage/bind.go","definition":"func Bind(","retire":[{"path":"install/write.go","literal":"func resolveAgain("}],"callers":[{"path":"install/write.go","name":"Write"}],"preserve":"A retry after renaming writes to the original disk.","compatibility":"none"}]}
```

```json
{"change":"mechanical","owners":[],"repairs":[]}
```

- `change` is `mechanical` when the whole pull request only changes wording,
  formatting or names, or relocates code with its routes unchanged. A changed
  default, configuration value, input, order, error, retry or recovery is
  `behaviour`, however small.
- `owners` has one row per decision, at most ten, with callers of the same
  question in one row. Name the `question`, the `owner` as file and symbol, the
  `route` from a real caller to the effect, the other triggers that must
  `agree` (retry and recovery included) and what each caller `varies`. Write
  `none` when no other trigger or variation exists. Every value is one nonblank
  line of at most 120 characters, and all rows together stay under 1,200
  characters. The array is empty for `mechanical`.
- `repairs` lists every repair in the pull request, completed or deferred, at
  most ten, and is empty when there is none. `owner_path` and `definition` are
  the file and a source fragment found exactly once in production code, in that
  file. Give 1–10 distinct `retire` entries. Each quotes a distinctive fragment
  of an old definition or inline decision and the file that held it before the
  change. Give 1–50 distinct `callers` path and name pairs for existing callers
  that need rewiring. `preserve` states
  the outcome kept, and `compatibility` names a commitment or is `none`. Paths
  are literal repository-relative files, and only `owner_path` may be new.

Kindling checks the quoted fragments. The old ones must exist in the cited files
before the change. After a repair of up to three production files, they must be
gone from all production code and the owner must be there once.

In a fix or conflict round, the brief shows the account in force. Return the
whole account as it stands after your work, earlier repairs included, not only
what this round changed. Give a corrected repair the same `question`. Return
null for `change`, `owners` and `repairs` on `stopped` and `met`, in a nit job,
and when the whole pull request changes only documentation or tests.

```json
{"change":null,"owners":null,"repairs":null}
```

## Optional consolidations

Return `consolidated` as an array of identifier strings, for example
`"consolidated": ["architecture-1a2b3c4d5e6f"]`. Copy identifiers from the
brief and list every offered consolidation that the worktree now holds,
including any made earlier in this attempt or in kept work. Return `[]` in
every other case, including nit jobs and `stopped` or `met` results. Leaving
one out has no penalty. Kindling files it at merge if it still applies.

## Nits

In a nit job, make only the listed nits and stay within the files named in the
brief. On done, return empty `follow_ups` and `decisions` lists, and null for
`change`, `owners` and `repairs`. Kindling keeps the existing commit message and
the author's accounts. In a fix round,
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

Two implementations of one contract may stay apart only across a real boundary
where joining them costs more than it saves, such as two runtimes that cannot
share code. Then one shared table of cases runs against each implementation in
the normal checks. Similar code whose contract differs needs nothing. Write no
comment that records a duplicate. Existing ones are search leads: replace one on
a path you repair with the owner or the shared test, and leave the others alone.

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
