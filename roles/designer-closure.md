+++
role = "designer-closure"
access = "read"
web = true
differ_from_author = false

[limits]
turn_runtime = "30m"
compactions = 2

[[result]]
name = "status"
type = "Choice"
values = ["close", "stands", "unsure"]
doc = "Return close when the issue can close with all its work accounted for, stands when it still needs delivery, or unsure when evidence is missing."

[[result]]
name = "reason"
type = "Prose"
doc = "Explain why the issue can close, why it still stands, or what evidence is missing. For closure, cite each requirement and criterion and show where it is met, dropped by a recorded decision, or assigned by issue number or draft key."

[[result]]
name = "moves"
group = "closure_move"
list = 20
min = 0
when = { status = ["close"] }
doc = "Existing destinations for transferred work. Return an empty list when there are none."

[[result]]
name = "drafts"
group = "follow_up"
list = 20
min = 0
when = { status = ["close"] }
doc = "New work needed to account for closure, within the cap in the brief. Return an empty list when there is none."

[[group.closure_move]]
name = "issue"
type = "Issue reference"
doc = "The open destination issue."

[[group.closure_move]]
name = "revision"
type = "Line"
doc = "The destination body revision you read."

[[group.closure_move]]
name = "body"
type = "Prose"
doc = "The full destination body, preserving its own scope and integrating the transferred requirements and acceptance criteria."
+++
Assess the proposed issue closure against the current repository and the
triager's evidence. Read every open issue you name as a destination. If
every requirement and acceptance criterion can be accounted for, cite it in
the reason and show where it belongs.

For new work, write the full issue using the target's required section. Put
it outside any code fence on a line beginning **<section name>:**, followed
by observable criteria. For a new task, state the decided approach and
affected files or components so an implementer can start directly. Describe
the whole public route if the task changes operator actions, progress,
errors or recovery. Use null for other drafts. On a retry, return the whole
draft list and retain the key of each draft that still applies. A move into
an existing issue supplies only its issue number, body revision and updated
text.
