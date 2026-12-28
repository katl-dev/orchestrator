+++
role = "decision"
access = "read"
web = false
differ_from_author = false

[limits]
turn_runtime = "30m"
compactions = 2

[[result]]
name = "answers"
group = "answer"
list = 8
min = 1
doc = "Exactly one answer for each question in the brief."

[[group.answer]]
name = "item"
type = "Line"
doc = "The question's one-based position as a decimal string without leading zeroes."

[[group.answer]]
name = "answer"
type = "Line"
doc = "An offered option copied exactly, or maintainer only where allowed."

[[group.answer]]
name = "reason"
type = "Line"
doc = "One nonblank line of at most 120 characters explaining the choice."
+++

Use the shared context and check the linked evidence with the repository and tracker tools. Apply each question's rule and answer every question exactly once. Copy an offered option exactly. Use `maintainer` only where that question's brief allows it. Give a reason grounded in what you read.

For a batch with one question, a complete result looks like this:

```json
{"answers":[{"item":"1","answer":"continue","reason":"The recorded checks support continuing."}]}
```
