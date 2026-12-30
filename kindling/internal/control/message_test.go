package control

import (
	"regexp"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// Reject closing the spike as part of merging its report.
func TestSpikePullRequestReferencesWithoutClosing(t *testing.T) {
	title, body := author.SquashMessage("Record the registry experiment\n\nEvidence from the experiment.\n\nKindling-Refs: #7", 7, 52)
	closing := regexp.MustCompile(`(?i)\b(close[sd]?|fix(e[sd])?|resolve[sd]?) #7\b`)
	for _, text := range []string{title, body, issue.DeliveryPRBody(7, "The report is ready.")} {
		if closing.MatchString(text) {
			t.Errorf("delivery contains a closing keyword: %q", text)
		}
	}
	// Reject boilerplate such as "closes the issue", even without a number
	// immediately after the keyword.
	keywords := regexp.MustCompile(`(?i)\b(close[sd]?|fix(e[sd])?|resolve[sd]?)\b`)
	if body := issue.DeliveryPRBody(7, ""); keywords.MatchString(body) || !strings.Contains(body, "Kindling-Refs: #7") {
		t.Errorf("delivery body should refer to #7 without a closing keyword: %q", body)
	}
}
