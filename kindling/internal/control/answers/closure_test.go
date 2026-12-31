package answers

import (
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Reject validation that mistakes a heading-form Done-when for the draft's
// scope, or refuses a heading-form body even when it has a separate scope.
func TestClosureDraftNeedsScopeAndDoneWhen(t *testing.T) {
	const requirement = "Reports retries."
	for _, tc := range []struct {
		name, body string
		refused    bool
	}{
		{"heading without scope", "## Done when\n\n- Reports retries.", true},
		{"heading with scope", "Add a retry count.\n\n## Done when\n\n- Reports retries.", false},
		{"indented heading without scope", "\n  ### done WHEN ###\n- Reports retries.", true},
		{"bold without scope", "**Done when:** Reports retries.", true},
		{"bold with scope", "Add a retry count.\n\n**Done when:** Reports retries.", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := issue.ClosureResult{
				Verdict: issue.ClosureClose,
				Reason:  "The other queue serves this purpose.",
				Account: []issue.RequirementDisposition{{Quote: requirement, Disposition: "draft", Draft: "retries"}},
				Drafts:  issue.DraftSet{{Key: "retries", Body: tc.body}},
			}
			problem := ValidateClosure(r, github.Issue{Number: 7, Body: requirement})
			if tc.refused {
				if !strings.Contains(problem, "needs its own scope") {
					t.Fatalf("got %q, want a scope refusal", problem)
				}
			} else if problem != "" {
				t.Fatalf("valid draft refused: %v", problem)
			}
		})
	}
}
