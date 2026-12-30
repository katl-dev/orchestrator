package issue

import (
	"fmt"
	"regexp"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/control/tracker"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// MarkerRE matches the hidden markers that kindling writes, capturing the kind
// and the payload.
var MarkerRE = regexp.MustCompile(`<!-- kindling:([a-z]+) (key:[A-Za-z0-9_.:-]+|[A-Za-z0-9+/=]+) -->`)

// StripMarkers removes kindling's markers from text a model will read.
func StripMarkers(text string) string {
	return strings.TrimSpace(MarkerRE.ReplaceAllString(text, ""))
}

// ClosureScope identifies the parts of an issue that a decision about its
// scope was made on.
func ClosureScope(i github.Issue) string {
	return tracker.BodyRevision(fmt.Sprintf("%d\n%d\n%s\n%s", i.Parent, i.SubIssues.Total, i.Title, StripMarkers(i.Body)))
}

// ReplacementScope is a replacement issue body in the form it is published.
func ReplacementScope(text string) string {
	return strings.TrimSpace(Neutralise(text))
}

// ReplacementBody is the body an issue gets from a replacement: its
// publication form, keeping the controller's markers of the current body.
func ReplacementBody(ghIssue github.Issue, text string) string {
	body := ReplacementScope(text)
	for _, marker := range MarkerRE.FindAllStringSubmatch(ghIssue.Body, -1) {
		if marker[1] == KindOrigin || marker[1] == KindSplit || marker[1] == KindClosingPending {
			body += "\n\n" + marker[0]
		}
	}
	return body
}

// These markers identify Kindling displays, a maintainer's closing input,
// and the draft for which Kindling filed an issue.
const (
	KindClosure         = "closure"
	KindClosingPending  = "closingpending" // schedules recovery after the PR closes
	KindSplit           = "split"          // temporary scheduling marker in the source issue body
	KindPRClose         = "prclose"
	KindLedger          = "ledger"
	KindReview          = "review"
	KindPlan            = "plan"
	KindBlocked         = "blocked" // one comment saying which issue was linked as a blocker, or that kindling retries
	KindIngest          = "ingest"
	KindOrigin          = "origin"      // in the body of an issue kindling filed from a draft
	KindDraft           = "draft"       // in the comment on an issue that a draft repeats
	KindRequirement     = "requirement" // decision notice keyed by the author stop
	KindRequirementLink = "requirement-link"
	KindStatement       = "statement" // each comment saying what the maintainer must do
	KindPointer         = "pointer"   // points from a pull request to the hold statement
	KindReady           = "ready"     // a pull request comment asking the maintainer to approve
	// KindClosing marks the comment with which kindling closes an issue it
	// accounts for. On a sub-issue closed as not planned it says the work was
	// done elsewhere, which keeps the closure from reading as a dropped
	// requirement; on a parent it lists the sub-issues.
	KindClosing = "closing"
	// KindDrafts identifies the display of an author attempt's draft set.
	KindDrafts = "drafts"
)

// MaxCommentBody is GitHub's limit on the length of a comment body.
const MaxCommentBody = 65536

func MarkerPrefix(kind string) string { return "<!-- kindling:" + kind + " " }
