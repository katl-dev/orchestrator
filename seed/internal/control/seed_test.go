package control

import (
	"testing"

	"github.com/katl-dev/orchestrator/seed/internal/config"
	"github.com/katl-dev/orchestrator/seed/internal/github"
)

func TestSelects(t *testing.T) {
	s := &Seed{cfg: &config.Config{Issues: config.Issues{Exclude: []string{"seed/skip"}}}, authors: []string{"me"}}
	issue := func(author string, labels ...string) github.Issue {
		i := github.Issue{User: github.User{Login: author}}
		for _, l := range labels {
			i.Labels = append(i.Labels, github.Label{Name: l})
		}
		return i
	}
	tests := []struct {
		name  string
		issue github.Issue
		want  bool
	}{
		{"allowed author", issue("me", "kind/task"), true},
		{"other author", issue("someone", "kind/task"), false},
		{"excluded label", issue("me", "kind/task", "seed/skip"), false},
	}
	for _, tt := range tests {
		if got := s.selects(tt.issue); got != tt.want {
			t.Errorf("%s: got %v, want %v", tt.name, got, tt.want)
		}
	}
}

func TestIdleUntilUnblocked(t *testing.T) {
	blocked := github.Issue{Dependencies: github.Dependencies{BlockedBy: 2}}
	if !idleUntilUnblocked(blocked, false) {
		t.Error("a blocked issue with no PR is reconciled")
	}
	// A blocker that reopens must not stall a PR already in review.
	if idleUntilUnblocked(blocked, true) {
		t.Error("a blocked issue with a PR is skipped")
	}
	if idleUntilUnblocked(github.Issue{}, false) {
		t.Error("an unblocked issue is skipped")
	}
}

func TestBranchIssue(t *testing.T) {
	for branch, want := range map[string]int{"seed/issue-6": 6, "seed/issue-6x": 0, "push-abc": 0, "seed/issue-": 0} {
		n, ok := branchIssue(branch)
		if n != want || ok != (want != 0) {
			t.Errorf("%s: got %d, %v", branch, n, ok)
		}
	}
}
