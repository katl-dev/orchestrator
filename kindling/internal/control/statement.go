package control

import (
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// renderStatement renders the comment that tells the maintainer what to do.
// Its marker holds the statement, so a hold whose ledger entry was lost is
// recorded from the comment, and Raised, by which a repeat finds the comment.
// No part is truncated.
func renderStatement(st Statement, raisedBy Attempt, pr *github.PR, evidence string) (string, error) {
	st.URL = ""
	marker, err := encodeMarker(kindStatement, st)
	if err != nil {
		return "", err
	}
	why := neutralise(st.Why)
	if st.Category != "" {
		why = strings.ToUpper(st.Category[:1]) + st.Category[1:] + ": " + why
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## Action needed: %s\n\n", neutralise(strings.Join(strings.Fields(st.Summary), " ")))
	fmt.Fprintf(&b, "**What blocks this issue.** %s\n\n", neutralise(st.Blocks))
	fmt.Fprintf(&b, "**Why the orchestrator cannot resolve it.** %s\n\n", why)
	fmt.Fprintf(&b, "**What to do.** %s\n\n", neutralise(st.Do))
	fmt.Fprintf(&b, "**Then** remove the `%s` label. Work continues with a fresh attempt allowance, and any comment you add here goes into the next brief.\n\n", labelActionNeeded)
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
		fmt.Fprintf(&b, "\n\n<details><summary>Evidence</summary>\n\n%s\n\n</details>", neutralise(evidence))
	}
	fmt.Fprintf(&b, "\n\n%s\n", marker)
	return b.String(), nil
}

// postedStatement is a statement as one of the issue's comments holds it.
type postedStatement struct {
	Statement
	comment int64
}

// postedStatements returns the statement comments by author, oldest first.
func postedStatements(comments []github.Comment, author string) ([]postedStatement, error) {
	var all []postedStatement
	for _, c := range comments {
		found, err := findMarker[Statement]([]github.Comment{c}, author, kindStatement)
		if err != nil {
			return nil, err
		}
		if found != nil {
			found.URL = c.HTMLURL
			all = append(all, postedStatement{Statement: *found, comment: c.ID})
		}
	}
	return all, nil
}

// lastTried returns the statement most recently written to be applied among
// those match accepts, or nil.
func lastTried(all []postedStatement, match func(Statement) bool) *postedStatement {
	var last *postedStatement
	for i := range all {
		if p := &all[i]; match(p.Statement) && (last == nil || !p.Tried.Before(last.Tried)) {
			last = p
		}
	}
	return last
}

// sameFacts reports whether two statements tell the maintainer the same, from
// the same ledger state.
func (st Statement) sameFacts(o Statement) bool {
	return st.Cause == o.Cause && st.Key == o.Key && st.Raised.Equal(o.Raised) && st.Category == o.Category &&
		st.Summary == o.Summary && st.Blocks == o.Blocks && st.Why == o.Why && st.Do == o.Do
}

// fixedStatement fills the template for a cause from facts kindling holds. The
// facts of each cause are, in order:
//
//   - need: the question
//   - triage: what blocks the issue
//   - budget and harness: why kindling stopped
//   - upgrade: the reason recorded for the old hold, or ""
//   - dead-end and cycle: the summary, what blocks, why, and what to do
func fixedStatement(cause string, facts ...string) Statement {
	st := Statement{Cause: cause, Blocks: facts[0]}
	switch cause {
	case causeDeadEnd, causeCycle:
		st.Summary, st.Blocks, st.Why, st.Do = facts[0], facts[1], facts[2], facts[3]
	case causeNeed:
		st.Summary = "an answer to an agent's question"
		st.Why = "The agent could not continue without an answer, and triage may not decide this one."
		st.Do = "Answer the question in a comment here, or change what it asks about."
	case causeTriage:
		st.Summary = "triage could not unblock this issue"
		st.Why = "Triage found no step kindling can take."
		st.Do = "Do what is described above, or say in a comment here how to proceed."
	case causeBudget:
		st.Summary = "the attempts are spent"
		st.Why = "The limit is reached and triage may not grant more."
		st.Do = "Read the evidence and the pull request, then fix the cause or say in a comment here what to do differently."
	case causeHarness:
		st.Summary = "the harness keeps failing"
		st.Category = categoryInstallation
		st.Why = "Another attempt, triage included, would meet the same harness."
		st.Do = "Read the attempt's stream and stderr files in the issue's reports folder under kindling's state directory, and repair the harness or its sign-in."
	case causeUpgrade:
		st.Summary = "a hold from before the upgrade"
		st.Category = categoryInstallation
		st.Blocks = "The issue carried `" + labelStuck + "`, which `" + labelActionNeeded + "` replaces."
		if facts[0] != "" {
			st.Blocks += " Kindling recorded the reason as: " + facts[0]
		}
		st.Why = "The hold is yours, or its reason is one only you can address."
		st.Do = "Resolve whatever the hold was for, if anything is left of it."
	}
	return st
}
