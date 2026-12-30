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
