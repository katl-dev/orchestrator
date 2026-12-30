package issue_test

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

func TestBranchIssue(t *testing.T) {
	for branch, want := range map[string]int{"kindling/issue-6": 6, "kindling/issue-6x": 0, "push-abc": 0, "kindling/issue-": 0} {
		n, ok := issue.BranchIssue(branch)
		if n != want || ok != (want != 0) {
			t.Errorf("%s: got %d, %v", branch, n, ok)
		}
	}
}
