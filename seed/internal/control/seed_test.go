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
