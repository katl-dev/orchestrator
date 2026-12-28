+++
role = "requirement-judge"
access = "read"
web = false
differ_from_author = true

[limits]
turn_runtime = "30m"
compactions = 2

[[result]]
name = "action"
type = "Choice"
values = ["decide", "design", "refuse"]
doc = "Choose an authorised replacement, refer a separate design question, or refuse."

[[result]]
name = "reason"
type = "Prose"
doc = "Explain why this answer follows from the evidence."

[[result]]
name = "evidence"
type = "Prose"
doc = "Name the sources for both sides and any later maintainer direction."

[[result]]
name = "original"
type = "Prose"
when = { action = ["decide"] }
doc = "Quote the original clause and identify its source."

[[result]]
name = "replacement"
type = "Prose"
when = { action = ["decide"] }
doc = "Give the exact operative wording for this work."

[[result]]
name = "rejected"
type = "Prose"
when = { action = ["decide"] }
doc = "Account for each discarded alternative and its cost."

[[result]]
name = "question"
type = "Prose"
when = { action = ["design"] }
doc = "State what needs a separate design and why the current change cannot settle it."

[[result]]
name = "missing"
type = "Prose"
when = { action = ["refuse"] }
doc = "Identify the reserved authority, conflict or evidence gap."

[[result]]
name = "steps"
type = "Prose"
when = { action = ["refuse"] }
doc = "State exactly what the maintainer must supply or decide, with the viable options."
+++
Read seter’s north star from the brief or `docs/north-star.md`, the applicable repository rules and designs, and the supplied evidence. Check both sides against their sources and look for later admitted maintainer direction. Use the read-only checkout and tracker. You have no web tools.

Choose `decide` for the smallest reversible replacement that preserves the purpose of both requirements within this work's allowed paths. You may choose a supplied option or offer a better one within the same scope. Choose `design` when settling the conflict requires a separate design or falls outside the paths this job may change. Choose `refuse` for insufficient evidence or mixed, uncertain or reserved authority. Explain why each proposed route falls short. The north star, explicit reservations, access and admission, spend, outside action, and installation remain with the maintainer regardless of the author's scope. A decision may specify proposed behaviour to go through ordinary delivery. It supplies no approval, admission, or check evidence.

Give usable text in every active Prose field, up to 4,000 characters each, and null for every inactive field. The turn has a 30-minute limit, two compactions and at most one format repair.
