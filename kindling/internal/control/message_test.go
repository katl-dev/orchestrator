package control

import (
	"regexp"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
)

func TestSquashMessage(t *testing.T) {
	tests := []struct {
		name, head, title, message string
	}{
		{
			name:    "the issue trailer stays a trailer",
			head:    "Add the agent package\n\nWhy it exists.\n\nKindling-Refs: #6\n",
			title:   "Add the agent package (#52)",
			message: "Why it exists.\n\nKindling-Refs: #6",
		},
		{
			name:    "a subject alone",
			head:    "Add the agent package\n\nKindling-Refs: #6\n",
			title:   "Add the agent package (#52)",
			message: "Kindling-Refs: #6",
		},
		{
			name:    "a reference to another issue stays",
			head:    "Fix it\n\nSee #5.\n\nKindling-Refs: #6",
			title:   "Fix it (#52)",
			message: "See #5.\n\nKindling-Refs: #6",
		},
		{
			name:    "a head's plain reference becomes the trailer",
			head:    "Fix it\n\nWhy.\n\nRefs #6\n",
			title:   "Fix it (#52)",
			message: "Why.\n\nKindling-Refs: #6",
		},
	}
	// Wrong implementations: a squash message that closes the issue, which would
	// close it before the drafts the change leaves are filed, and one that keeps
	// a head's plain reference beside the trailer.
	for _, tt := range tests {
		title, message := author.SquashMessage(tt.head, 6, 52)
		if title != tt.title || message != tt.message || strings.Contains(message, "Closes") {
			t.Errorf("%s: got %q, %q", tt.name, title, message)
		}
	}
}

// Reject including the body or a squash suffix, or exceeding GitHub's title limit.
func TestDeliveryPRTitle(t *testing.T) {
	if got := author.PRTitle("\nkindling:  Extend the queue\n\nExplain why.\n\nKindling-Refs: #7"); got != "kindling: Extend the queue" {
		t.Errorf("pull request title = %q", got)
	}
	if got, want := author.PRTitle(strings.Repeat("é", 300)), strings.Repeat("é", 255)+"…"; got != want {
		t.Errorf("pull request title = %q, want %q", got, want)
	}
}

// Reject closing the spike as part of merging its report.
func TestSpikePullRequestReferencesWithoutClosing(t *testing.T) {
	title, body := author.SquashMessage("Record the registry experiment\n\nEvidence from the experiment.\n\nKindling-Refs: #7", 7, 52)
	closing := regexp.MustCompile(`(?i)\b(close[sd]?|fix(e[sd])?|resolve[sd]?) #7\b`)
	for _, text := range []string{title, body, deliveryPRBody(7, "The report is ready.")} {
		if closing.MatchString(text) {
			t.Errorf("delivery contains a closing keyword: %q", text)
		}
	}
	// Reject boilerplate such as "closes the issue", even without a number
	// immediately after the keyword.
	keywords := regexp.MustCompile(`(?i)\b(close[sd]?|fix(e[sd])?|resolve[sd]?)\b`)
	if body := deliveryPRBody(7, ""); keywords.MatchString(body) || !strings.Contains(body, "Kindling-Refs: #7") {
		t.Errorf("delivery body should refer to #7 without a closing keyword: %q", body)
	}
}
