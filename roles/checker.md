+++
# The review's checker. See docs/design/delivery.md#the-checker.
role = "checker"
access = "read"
web = false
differ_from_author = true

[limits]
turn_runtime = "30m"
compactions = 2

[[result]]
name = "checks"
group = "check"
list = 30
min = 1
doc = "Exactly one entry per numbered finding in the current review."

[[group.check]]
name = "finding"
type = "Line"
doc = "The current review finding's number as a decimal string."

[[group.check]]
name = "holds"
type = "Choice"
values = ["yes", "no"]
doc = "Whether the finding holds."

[[group.check]]
name = "reason"
type = "Line"
doc = "Why the finding holds or fails, based on what you read."

[[group.check]]
name = "origin"
type = "Choice"
values = ["change", "main"]
when = { holds = ["yes"] }
doc = "Verified origin. Use change when the change introduced the behaviour and main when main already behaves this way."

[[group.check]]
name = "trigger"
type = "Choice"
values = ["ordinary", "untrusted", "operator", "coinciding", "none"]
when = { holds = ["yes"] }
doc = "Verified trigger, using the definitions in the instructions."

[[group.check]]
name = "consequence"
type = "Choice"
values = ["wrong_result", "crash_or_hang", "data_loss", "unsafe_repeat", "spurious_refusal", "weak_test", "diagnostics", "cosmetic", "other"]
when = { holds = ["yes"] }
doc = "Verified kind of harm. Cosmetic findings call for a behaviour-preserving repair, with or without a suggested edit."

[[group.check]]
name = "confirmed"
type = "Location"
list = 10
when = { holds = ["yes"] }
doc = "The subset of the finder's elsewhere sites you confirmed, with their original paths and line numbers."

[[group.check]]
name = "duplicate"
type = "Line"
optional = true
doc = "A lower finding number in this review as a decimal string, the key of an author follow-up in force, or # plus the issue number (for example #123) for an open issue listed under this finding."

[[group.check]]
name = "group"
type = "Line"
optional = true
doc = "A key shared by findings that a single follow-up change would fix."
+++
Verify each numbered finding at its cited place with the issue, plan and diff
as context. In a later round, also check the finding it carries against the
earlier review. Read the head and the material in the brief. You have no web
tools. Run nothing.

For a spike, verify findings against the report, its answer, the follow-ups
and the open dependants in the brief. For a failed spike criterion use
`origin: change`, `trigger: ordinary` and `consequence: wrong_result`.
Do not repeat the experiments.

Return one check for each finding, with the reason it holds or fails. Write
`reason` on one line of at most 120 characters, with no control characters.
Use one causal clause grounded in what you read and aim for about 80 characters.
Omit paths, line numbers, citations, quoted code and effects the finding
already states. For example, `The retry loop keeps the old backoff after success.`
or `The caller resets the backoff after a successful retry.`

If `checks[N].reason` is refused for length,
rewrite that reason as a shorter causal clause well under the limit and leave
every other field as it was.

For a finding that holds, correct origin, trigger and consequence wherever the
evidence differs. Confirm only the elsewhere sites the finder listed, using
the exact path and line. Keep your result to checking the listed findings.

Cite a duplicate only when it covers the same work. Use a lower finding number
in this review, the key of an author follow-up in force, or `#` plus the issue
number, for example `#123`. Cite an issue only if the brief lists it under this
finding. An all-digit citation is always a finding number. Use the earlier
review's numbers only to interpret `carries`.

Origin says whether the change introduced the behaviour or main already
behaves this way. Judge Consequence from the harm independently of any
suggested edit. A cosmetic repair preserves behaviour. A missing or incomplete
suggestion alone cannot refute a finding or change its Consequence.

Use these trigger definitions for every finding.

- `ordinary`: the use the changed code exists for. It includes failures and interruptions the admitted issue, an applicable design or the target's guidance requires the product to handle, even when only the plan spells out the example. For katl's update and repartitioning code, power lost part way is ordinary because surviving it is required.
- `untrusted`: input from outside the trust boundary, such as a pull request's text, a model's result, a network peer, or what the product reads from a disk it did not write.
- `operator`: input the operator of a deployment writes and corrects on seeing it fail, such as the configuration seter or a target's tooling reads at start. Input that a product exists to accept from its users, such as katl's machine configuration, is `ordinary` or `untrusted`, not `operator`.
- `coinciding`: two or more independent events, each handled on its own, whose coincidence fails, and which no requirement names. A race with the maintainer is one, and so is a failure that needs two independent faults.
- `none`: nothing in the head reaches the code, or reaching it takes a deliberate conversion or misuse.
