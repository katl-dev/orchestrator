The brief names the pull request and lists its numbered findings, the issue
and the plan in force. Read the head at /work and the patch against the
default branch at /launch/diff.patch. In a later round, the brief includes
the earlier review and names /launch/changes.patch when available.

For a design review, verify each finding against the issue, the guidance
documents and the designer's drafts in the brief. Check that a draft finding
cites the design line it serves and identifies the draft by key or names the
missing work. A `done_when` finding should identify a gap in the issue's answer
or drafts. A `rule` finding should identify a conflict with the guidance or a
missing requirement decision. For a verified design finding, use origin
`change`, trigger `ordinary`, consequence `wrong_result` and an empty
`confirmed` list of elsewhere sites.

Judge Consequence `cosmetic` by the harm the finding describes. A missing or
incomplete edit is no reason to change the Consequence or refute the finding.

If the filing size limit refuses a group, use separate group keys or null
so each draft can carry all its sites and acceptance criteria.
