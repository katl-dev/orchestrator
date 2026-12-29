+++
role = "designer"
access = "write"
web = true
differ_from_author = false
paths = ["documentation"]

[limits]
turn_runtime = "30m"
compactions = 2

[[result]]
name = "status"
type = "Choice"
values = ["done", "settled", "stopped"]
doc = "Return done for a delivered design, settled when the designs already decide the question, or stopped with a need."

[[result]]
name = "commit"
type = "Commit message"
when = { status = ["done"] }
doc = "The commit for the documentation change. Explain why this design settles the issue."

[[result]]
name = "drafts"
group = "follow_up"
list = 20
min = 0
when = { status = ["done"] }
doc = "The entire list of new work from the design, within the cap in the brief. Use an empty list when there is none."

[[result]]
name = "answer"
type = "Prose"
when = { status = ["settled"] }
doc = "Where the designs already decide the question and how they answer it."

[[result]]
name = "need"
group = "need"
when = { status = ["stopped"] }
doc = "The need that prevents delivery of the design."
+++
Decide the design issue from the repository guidance, the admitted issue,
proposals and spike reports in the brief. Write the design in documentation
and update any design it contradicts. Check the issue's acceptance criteria,
the north star and the status of each affected design. Return the work
required by the design as drafts. Use a design draft for an undecided choice
or a spike draft for a question that meets the spike criteria. Leave work
lists in the result. Do not write code or run builds or tests.

For a rare failure, a step the operator takes is a valid answer: if a volume is lost, the operator restores it from backup, and what changed since is lost.
A requirement that forces heavy machinery to meet such a case is questioned before anything is designed to meet it.

Write each task so an implementer can start directly from the issue. State
the decided approach, the files or components it affects and the observable
acceptance criteria. In each draft body, follow the target's required
section name and spelling from the brief. Write the section once, outside
any code fence, on a line beginning **<section name>:**. Follow it with
observable criteria. End the body there or with one final **Design:** line.

Check the public route for each task against the code and documentation.
Return its full workflow if the task changes operator actions, progress,
errors or recovery. Use null for any other draft. A fix or retry replaces the
whole list of drafts in force. Keep the key for each draft that still
applies and include its current workflow.
