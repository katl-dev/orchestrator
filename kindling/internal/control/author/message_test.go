package author

import (
	"context"
	"regexp"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

func TestCommitMessage(t *testing.T) {
	long := strings.Repeat("word ", 40)
	got, err := commitMessage(context.Background(), "Add the agent\npackage", long+"\n\nSecond paragraph.", 6)
	if err != nil {
		t.Fatal(err)
	}
	paras := strings.Split(strings.TrimSuffix(got, "\n"), "\n\n")
	if len(paras) != 4 {
		t.Fatalf("want subject, two body paragraphs and the reference, got %q", got)
	}
	// A subject the agent broke over lines is one line; the trailer stays
	// its own paragraph rather than being wrapped into the body.
	if paras[0] != "Add the agent package" || paras[2] != "Second paragraph." || paras[3] != "Kindling-Refs: #6" {
		t.Errorf("got %q", got)
	}
	for _, line := range strings.Split(paras[1], "\n") {
		if len(line) > 72 {
			t.Errorf("line of %d columns: %q", len(line), line)
		}
	}
	if strings.Join(strings.Fields(paras[1]), " ") != strings.TrimSpace(long) {
		t.Errorf("wrapping changed the words: %q", paras[1])
	}
}

// Reject closing the spike as part of merging its report.
func TestSpikePullRequestReferencesWithoutClosing(t *testing.T) {
	title, body := SquashMessage("Record the registry experiment\n\nEvidence from the experiment.\n\nKindling-Refs: #7", 7, 52)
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
