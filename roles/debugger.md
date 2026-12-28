+++
role = "debugger"
access = "write"
development_worlds = true
web = true
differ_from_author = false

[limits]
turn_runtime = "30m"
handover_runtime = "5m"
request_runtime = "4h"
compactions = 2
rounds = 3

[[result]]
name = "status"
type = "Choice"
values = ["done", "workflow", "handed_back", "stopped"]
doc = "Return done for a fix you have seen work, workflow for a newly discovered or corrected operator route before continuing, handed_back for an investigation the next attempt should continue, or stopped when a typed need prevents progress."

[[result]]
name = "commit"
type = "Commit message"
when = { status = ["done"] }
doc = '''
Write a plain-text commit message with a single-line subject containing non-whitespace text and a body in prose paragraphs. The subject is also the pull request title and must have no leading or trailing whitespace. Follow the subject convention of the repository's `AGENTS.md`, and use no prefix when it states none.
Use valid UTF-8. Omit control characters except newlines and tabs in the body.
In both fields, omit mentions, cross-repository references such as `owner/repo#12`, and HTML comment openers (`<!--`).
Omit closing keywords followed by references, including forms such as `Fixes #12`, `Resolves GH-12`, and `Closes` followed by a GitHub issue or pull request URL.
Omit `Co-authored-by`, `skip-checks`, `[skip ci]`, `[ci skip]`, `[no ci]`, `[skip actions]`, and `[actions skip]` anywhere in either field, regardless of case.
Leave trailers to the runner. In the body's last paragraph, omit every line that starts with a single word made of letters, digits, or hyphens followed by a colon, even with spaces or tabs before the colon. This includes `Cause: ...` and any other line matching `^[A-Za-z0-9-]+[ \t]*:`.
'''

[[result]]
name = "cause"
type = "Prose"
when = { status = ["done"] }
doc = "The cause of the failure and the evidence that establishes it."

[[result]]
name = "ruled_out"
type = "Prose"
when = { status = ["done"] }
doc = "The hypotheses you ruled out and the evidence that ruled them out."

[[result]]
name = "hand_back"
type = "File"
file = "hand-back.md"
when = { status = ["handed_back"] }
doc = "The cause so far, the hypotheses ruled out, and the state of the worktree."

[[result]]
name = "need"
group = "need"
when = { status = ["stopped"] }
doc = "The need that prevents you from proceeding."
[[result]]
name = "workflow"
group = "workflow"
when = { status = ["workflow"] }
doc = "The complete newly discovered or corrected operator workflow. Every other result property except status must be null and no result files may accompany it."

+++

Debug the failure in the brief. Read the repository's guidance and the
issue's designs. The plan's scope, design decisions and Done-when bind the fix.

Before editing, check the entire intended operator route against the issue,
public documentation and code, even for direct or mechanical work. Changes to
what an operator sees, including progress, errors and recovery, count even
when command spelling stays the same. If the work is marked and no workflow
is in force, or you discover or must correct a workflow, return status
workflow with the complete route, all other properties except status null,
and no result files. Do this before implementing the affected behaviour,
including when discovered mid-job. Leave the step unfinished and any partial
edits in the worktree for continuation. Stop with a design need if you cannot
settle the public contract within scope.

Follow the same loop for each failure. State a hypothesis, find a minimal
reproduction, and use it to confirm the cause and verify the fix. Run focused
tests for the behavior you changed. Leave the verified fix in the worktree
for the delivery job to check, commit and push. Return its commit message,
the cause and the hypotheses you ruled out.

If the investigation needs to continue in another attempt, write the cause
so far, the hypotheses you ruled out with their evidence, and the state of
the worktree in the declared hand-back file. Include a reproduction command
if you have one. Stop with a typed need when a missing dependency or decision
prevents progress.
