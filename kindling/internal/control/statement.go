package control

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// renderStatement tells the maintainer how to release a hold.
func renderStatement(st issue.Statement, raisedBy issue.Attempt, pr *github.PR, holdPR int, evidence string) string {
	why := issue.Neutralise(st.Why)
	if st.Category != "" {
		why = strings.ToUpper(st.Category[:1]) + st.Category[1:] + ": " + why
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## Action needed: %s\n\n", statementHeading(st))
	fmt.Fprintf(&b, "**What blocks this issue.** %s\n\n", issue.Neutralise(st.Blocks))
	fmt.Fprintf(&b, "**Why the orchestrator cannot resolve it.** %s\n\n", why)
	fmt.Fprintf(&b, "**What to do.** %s\n\n", issue.Neutralise(st.Do))
	if holdPR == 0 {
		fmt.Fprintf(&b, "**Then** remove the `%s` label. Work continues with fresh attempt and spend allowances, and any comment you add here goes into the next brief.\n\n", labelActionNeeded)
	} else {
		fmt.Fprintf(&b, "**Then** remove the `%s` label from this issue and from #%d. Work continues once neither carries it, with fresh attempt and spend allowances, and any comment you add here goes into the next brief.\n\n", labelActionNeeded, holdPR)
	}
	switch {
	case raisedBy.Profile != "":
		fmt.Fprintf(&b, "Raised by the %s attempt of %s (`%s`).", raisedBy.Role, raisedBy.Started.UTC().Format("2006-01-02 15:04"), raisedBy.Profile)
	case !raisedBy.Started.IsZero():
		fmt.Fprintf(&b, "Raised by kindling after its entry of %s.", raisedBy.Started.UTC().Format("2006-01-02 15:04"))
	default:
		b.WriteString("Raised by kindling.")
	}
	if pr != nil {
		fmt.Fprintf(&b, " Pull request: #%d %s", pr.Number, pr.HTMLURL)
	}
	if evidence != "" {
		fmt.Fprintf(&b, "\n\n<details><summary>Evidence</summary>\n\n%s\n\n</details>", issue.Neutralise(evidence))
	}
	return b.String()
}

func statementHeading(st issue.Statement) string {
	return issue.Neutralise(strings.Join(strings.Fields(st.Summary), " "))
}

// Deliberate duplication: renderPointer in controlplane/decisions/render.go
// renders the same template for the holds the control plane raises. Joining
// them is worth it when the control plane's holds replace kindling's and this
// copy goes.
func renderHoldPointer(number int, st issue.Statement) string {
	return fmt.Sprintf(`## Action needed on #%d: %s

Work on this pull request has stopped until the maintainer acts: it is not rebased, fixed, reviewed or merged. What blocks it, why, and what to do are in [the statement on #%d](%s). Answer there: comments on the issue go into the next brief.

`+"**Then** remove the `%s` label from this pull request and from #%d. Work continues once neither carries it.",
		number, statementHeading(st), number, st.URL, labelActionNeeded, number)
}

// fixedStatement fills the template for a cause from facts kindling holds. The
// facts of each cause are, in order:
//
//   - stopped: the need reported by the attempt
//   - triage: what blocks the issue
//   - budget, spend, harness and refused: why kindling stopped
//   - delivery: the details of the last missed push
//   - parent: the sub-issues closed without being done
//   - spike: what keeps the spike from being closed
//   - drafts: what keeps the drafts from being filed
//   - unassigned-drafts: the drafts that cannot be attributed to the merged head
func fixedStatement(cause string, facts ...string) issue.Statement {
	st := issue.Statement{Cause: cause, Blocks: facts[0]}
	switch cause {
	case issue.CauseStopped:
		st.Summary = "an attempt needs help to continue"
		st.Why = "Triage has no further attempts available."
		st.Do = "Provide what the need names, or say in a comment here how to proceed."
	case issue.CauseTriage:
		st.Summary = "triage could not unblock this issue"
		st.Why = "Triage found no step kindling can take."
		st.Do = "Do what is described above, or say in a comment here how to proceed."
	case issue.CauseBudget:
		st.Summary = "the attempts are spent"
		st.Why = "The limit is reached and triage may not grant more."
		st.Do = "Read the evidence and the pull request, then fix the cause or say in a comment here what to do differently."
	case issue.CauseDesignReview:
		st.Summary = "design review did not converge"
		st.Why = "The designer has outstanding review findings and has reached the attempt or review-round limit."
		st.Do = "Read the pull request's review and the drafts on this issue. Give the designer direction on the unresolved findings before releasing the issue."
	case issue.CauseCeiling:
		st.Summary = "the issue ceiling needs resolution"
		st.Why = "Kindling cannot grant another ordinary attempt at this scope."
		st.Do = "Read the recorded diagnosis and spend, resolve the cause described above, then release the issue when it can continue."
	case issue.CauseSpend:
		st.Summary = "the issue spend cap is reached"
		st.Category = "spend"
		st.Why = "The outer dollar cap bars every further model attempt, including diagnosis."
		st.Do = "Review the recorded charges and decide whether to release the issue with a fresh spend allowance."
	case issue.CauseHarness:
		st.Summary = "the harness keeps failing"
		st.Category = issue.CategoryInstallation
		st.Why = "Another attempt, triage included, would meet the same harness."
		st.Do = "Read the attempt's stream and stderr files in the issue's reports folder under kindling's state directory, and repair the harness or its sign-in."
	case issue.CauseRefused:
		st.Summary = "kindling keeps refusing an attempt's result"
		st.Category = issue.CategoryInstallation
		st.Why = "The harness ran, and triage cannot change the role's instructions or the rule that refused its result."
		st.Do = "Read the refusal above and the result in the attempt's stream file, in the issue's reports folder under kindling's state directory. If the result was reasonable, correct the rule or the role's instructions. Otherwise say in a comment here what the result should be."
	case issue.CauseDelivery:
		st.Summary = "GitHub keeps rejecting kindling's push"
		st.Category = "access"
		st.Why = "Retrying meets the same refusal, and no agent can change it."
		st.Do = "Check the branch protection, rulesets and the App's push permission for the branch named above."
	case issue.CauseParent:
		st.Summary = "a sub-issue was closed without being done"
		st.Why = "A requirement of this issue may have been dropped, so kindling does not close it."
		st.Do = "If dropping it was right, close this issue yourself or remove the sub-issue link. Otherwise reopen the sub-issue or add one that carries its requirements."
	case issue.CauseSpike:
		st.Summary = "the spike cannot be closed yet"
		st.Why = "The report has merged, and kindling closes a spike only once every dependant waits on what the answer asks for. Closing it now would start them with nothing to wait on."
		st.Do = "Add in a comment what the report says would settle the question, or correct what is described above, and remove the label: kindling then investigates again and amends the same report. Or close the spike yourself, which lets its dependants start."
	case issue.CauseDrafts:
		st.Summary = "the drafts of the merged pull request cannot be filed"
		st.Why = "The pull request has merged, and kindling closes this issue only once the issues the change drafts are filed, so that nothing waiting on it starts early."
		st.Do = "Correct what is described above, such as by reopening the issue it names, and remove the label to file again. Or file the work yourself and close this issue."
	case issue.CauseUnassignedDrafts:
		st.Summary = "follow-ups need a filing decision"
		st.Why = "Kindling cannot tell which of the stored follow-ups still apply to the merged change."
		st.Do = "File the drafts that still apply and drop the rest. Removing the label acknowledges that decision and lets Kindling close the issue."
	}
	return st
}

func indentedRebuild(steps string) string {
	if steps == "" {
		return ""
	}
	return "\n    " + strings.ReplaceAll(steps, "\n", "\n    ")
}
