package decide

import (
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func TestIdleUntilUnblocked(t *testing.T) {
	blocked := github.Issue{Dependencies: github.Dependencies{BlockedBy: 2}}
	if !IdleUntilUnblocked(blocked, false, false) {
		t.Error("a blocked issue with no PR is reconciled")
	}
	// A blocker that reopens must not stall a PR already in review.
	if IdleUntilUnblocked(blocked, true, false) {
		t.Error("a blocked issue with a PR is skipped")
	}
	if IdleUntilUnblocked(github.Issue{}, false, false) {
		t.Error("an unblocked issue is skipped")
	}
	// An ancestor's blocker holds an issue that has none of its own.
	if !IdleUntilUnblocked(github.Issue{}, false, true) {
		t.Error("an issue held only by an ancestor's blocker is reconciled")
	}
	// A parent is derived on every pass, so that its count and its closing
	// never wait on its own blockers.
	parent := github.Issue{Type: &github.IssueType{Name: issue.TypeEpic}, Dependencies: github.Dependencies{BlockedBy: 1}, SubIssues: github.SubIssuesSummary{Total: 2}}
	if IdleUntilUnblocked(parent, false, false) || IdleUntilUnblocked(parent, false, true) {
		t.Error("a parent with a blocker is skipped")
	}
	// Any other issue with sub-issues idles on its blockers like one without.
	followUp := parent
	followUp.Type = &github.IssueType{Name: "Task"}
	if !IdleUntilUnblocked(followUp, false, false) {
		t.Error("an issue that is not an epic is reconciled for its sub-issues")
	}
}
