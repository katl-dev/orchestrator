package stage

import (
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// A mapping to a closed category could close the issue during a display write.
func TestIssueStatusConfiguration(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ name, missing, want string }{
		{"Done", "", "must have an open category"},
		{"Not planned", "", "must have an open category"},
		{"Duplicate", "", "must have an open category"},
		{"In Review", "In Review", "issue_status.in_review"},
		{"In Review", "", ""},
	} {
		file := filepath.Join(t.TempDir(), "state.json")
		(&githubtest.State{MissingIssueStatus: tc.missing}).Save(file)
		gh, err := github.New("o/r", githubtest.App(t), githubtest.GitHub{File: file}, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		cfg := &config.Config{IssueStatus: config.IssueStatus{Waiting: "Todo", InProgress: "In Progress", InReview: tc.name}}
		err = New(func() *config.Config { return cfg }, slog.New(slog.DiscardHandler), gh).CheckIssueStatus(t.Context())
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Fatalf("status %q, missing %q: got %v, want %q", tc.name, tc.missing, err, tc.want)
		}
	}
}
