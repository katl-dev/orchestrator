package author_test

import (
	"context"
	"fmt"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief/facts"
	"github.com/katl-dev/orchestrator/kindling/internal/control/intake"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// briefs writes over a tracker whose issue 7 has one open and one closed
// sub-issue, with a successful epic read that found none.
func briefs(t *testing.T) (*author.Briefs, issue.Snapshot) {
	t.Helper()
	sub := func(n int, state string) github.Issue {
		return github.Issue{ID: int64(n), Number: n, Title: fmt.Sprintf("part %d", n), State: state}
	}
	file := filepath.Join(t.TempDir(), "state.json")
	(&githubtest.State{
		Issue:     github.Issue{Number: 7, State: "open", User: github.User{Login: "me"}},
		SubIssues: map[int][]github.Issue{7: {sub(8, "open"), sub(9, "closed")}},
		Comments:  map[int][]github.Comment{},
	}).Save(file)
	log := slog.New(slog.DiscardHandler)
	gh, err := github.New("o/r", githubtest.App(t), githubtest.GitHub{File: file}, log)
	if err != nil {
		t.Fatal(err)
	}
	a := &author.Briefs{
		Config: func() *config.Config { return &config.Config{} },
		Log:    log,
		Facts: &facts.Facts{
			Log:       log,
			GitHub:    gh,
			Repo:      func() string { return "o/r" },
			Trusts:    func(string) bool { return true },
			Published: func(int64) bool { return false },
		},
		GitHub:  gh,
		Git:     noReports{},
		Epics:   func() ([]intake.EpicState, bool) { return nil, true },
		Sandbox: noAccess{},
	}
	o := issue.Snapshot{Issue: githubtest.LoadState(file).View(7)}
	o.Issue.SubIssues.Total = 2
	return a, o
}

// noReports is a checkout that holds no spike report.
type noReports struct{}

func (noReports) IssueWorktree(int) string { return "" }

func (noReports) GitRaw(context.Context, string, []byte, ...string) (string, error) { return "", nil }

type noAccess struct{}

func (noAccess) InvestigatorAccess(string) (attempt.Access, error) { return attempt.Access{}, nil }

func requireHas(t *testing.T, brief string, want ...string) {
	t.Helper()
	for _, w := range want {
		if !strings.Contains(brief, w) {
			t.Errorf("brief lacks %q:\n%s", w, brief)
		}
	}
}

// A spike's investigator is shown its sub-issues and their states, so its
// follow-ups leave their work to them.
func TestInvestigatorBriefListsSubIssues(t *testing.T) {
	a, o := briefs(t)

	brief, _, err := a.InvestigateBrief(t.Context(), o, nil, "two/c/low")
	if err != nil {
		t.Fatal(err)
	}

	requireHas(t, brief, "o/r#8 (issue, open; sub-issue)", "o/r#9 (issue, closed; sub-issue)")
}

// The author's brief names each sub-issue and its state, open or closed.
func TestBriefListsSubIssues(t *testing.T) {
	a, o := briefs(t)

	brief, err := a.ImplementBrief(t.Context(), o, nil)
	if err != nil {
		t.Fatal(err)
	}

	requireHas(t, brief, "o/r#8 (issue, open; sub-issue)", "o/r#9 (issue, closed; sub-issue)")
}

func TestDesignerBriefWithNoEpicsOrParent(t *testing.T) {
	a, o := briefs(t)
	o.Author = config.RoleDesigner

	brief, err := a.ImplementBrief(t.Context(), o, nil)
	if err != nil {
		t.Fatal(err)
	}

	requireHas(t, brief, "## Open epics", "There are no open epics.", "This issue has no parent.")
}
