package observe

import (
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selfupdate"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// movedAReader reads issue 7 from a tracker holding st, and observes it as
// the document says.
func movedAReader(t *testing.T, st *githubtest.State, cfg *config.Config) (githubtest.GitHub, func(issue.Document) Observation) {
	t.Helper()
	g, gh := controltest.NewGitHub(t, st)
	log := slog.New(slog.DiscardHandler)
	configured := func() *config.Config { return cfg }
	trusts := func(login string) bool { return login == "me" }
	rd := &Reader{
		Config:  configured,
		Log:     log,
		GitHub:  gh,
		Trusts:  trusts,
		Filer:   filing.New(filing.Deps{Config: configured, Log: log, GitHub: gh, Repo: func() string { return gh.Repo }, Trusts: trusts, Store: controltest.OpenStore(t, t.TempDir())}),
		Updates: selfupdate.New(configured, log, nil, func() string { return "origin/main" }),
	}
	return g, func(doc issue.Document) Observation {
		t.Helper()
		v, err := gh.Observe(t.Context(), 7, issue.BranchName(7))
		if err != nil {
			t.Fatal(err)
		}
		o, err := rd.observeIssueState(t.Context(), v, doc)
		if err != nil {
			t.Fatal(err)
		}
		return o
	}
}

// Labels alone decide whether an implementer issue is unplanned. Each case
// rejects an implementation that plans every issue, ignores the risk label,
// matches every label when the risk label is empty, or reads the pull
// request's risk.
func TestNoPlanLabel(t *testing.T) {
	for _, tt := range []struct {
		name   string
		labels []string
		risk   string
		want   bool
	}{
		{"unlabelled", nil, "risk", false},
		{"labelled", []string{issue.LabelNoPlan}, "risk", true},
		{"labelled and risky", []string{issue.LabelNoPlan, "risk"}, "risk", false},
		{"risk label unset matches nothing", []string{issue.LabelNoPlan, "area/queue"}, "", true},
		{"unrelated labels", []string{"area/queue"}, "risk", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, observe := movedAReader(t, &githubtest.State{Issue: decidetest.OpenIssue(tt.labels...)}, &config.Config{Risk: config.Risk{Label: tt.risk}})
			if got := observe(issue.Document{}).NoPlan; got != tt.want {
				t.Errorf("no plan = %t, want %t", got, tt.want)
			}
		})
	}
}

// An open issue's blocker holds it whatever its type, and a closed one does not.
func TestBlockerThatIsAParentHolds(t *testing.T) {
	blocker := github.Issue{Number: 9, Title: "parent", State: "open", Type: &github.IssueType{Name: issue.TypeEpic}, SubIssues: github.SubIssuesSummary{Total: 1}}
	g, observe := movedAReader(t, &githubtest.State{Issue: decidetest.OpenIssue(), Blockers: []github.Issue{blocker}}, &config.Config{})

	if got := observe(issue.Document{}).BlockedBy; !slices.Equal(got, []int{9}) {
		t.Errorf("blocked by %v, want #9", got)
	}
	blocker.State = "closed"
	g.Edit(func(st *githubtest.State) { st.Blockers = []github.Issue{blocker} })
	if got := observe(issue.Document{}).BlockedBy; len(got) != 0 {
		t.Errorf("blocked by %v after #9 closed", got)
	}
}

// A grandparent's blocker holds the issue too.
func TestAncestorsBlockersHoldSubIssueThroughEveryLevel(t *testing.T) {
	epic := func(n int) github.Issue {
		return github.Issue{Number: n, State: "open", Type: &github.IssueType{Name: issue.TypeEpic}, SubIssues: github.SubIssuesSummary{Total: 1}}
	}
	g, observe := movedAReader(t, &githubtest.State{Issue: decidetest.OpenIssue(), Parent: 9}, &config.Config{})
	g.AddOther(epic(9), 10)
	g.AddOther(epic(10), 0, github.Issue{Number: 5, State: "open"})

	if got := observe(issue.Document{}).BlockedBy; !slices.Equal(got, []int{5}) {
		t.Errorf("blocked by %v, want the grandparent's blocker #5", got)
	}
}

// Only an open epic's blockers hold an issue, found through any issue above it.
// An implementation that counts the intermediate issue waits on #5, and one
// that stops at it or at a closed one never reaches #6.
func TestOnlyEpicsBlockersHoldThroughNonEpicParents(t *testing.T) {
	for _, state := range []string{"open", "closed"} {
		t.Run(state, func(t *testing.T) {
			epic := github.Issue{Number: 10, State: "open", Type: &github.IssueType{Name: issue.TypeEpic}, SubIssues: github.SubIssuesSummary{Total: 1}}
			middle := github.Issue{Number: 9, State: state, Type: &github.IssueType{Name: "Task"}, SubIssues: github.SubIssuesSummary{Total: 1}}
			g, observe := movedAReader(t, &githubtest.State{Issue: decidetest.OpenIssue(), Parent: 9}, &config.Config{})
			g.AddOther(middle, 10, github.Issue{Number: 5, State: "open"})
			g.AddOther(epic, 0, github.Issue{Number: 6, State: "open"})

			if got := observe(issue.Document{}).BlockedBy; !slices.Equal(got, []int{6}) {
				t.Errorf("blocked by %v, want #6 and not #5", got)
			}
		})
	}
}

// A clock correction can reverse timestamps across a completion. A later
// planner row alone also cannot make a stored plan from the old cycle current.
func TestReopenedPlanFollowsLedgerOrder(t *testing.T) {
	start := time.Date(2026, time.December, 1, 9, 0, 0, 0, time.UTC)
	oldPlan := issue.Plan{Started: start.Add(2 * time.Hour), Text: "Old guidance"}
	newPlan := issue.Plan{Started: start, Text: "New guidance"}
	oldPlanner := decidetest.DoneRow(config.RolePlanner, decidetest.WithStarted(oldPlan.Started))
	newPlanner := decidetest.DoneRow(config.RolePlanner, decidetest.WithStarted(newPlan.Started))
	earlyCompletion := ledger.Attempt{
		Role:       ledger.RoleKindling,
		Outcome:    ledger.OutcomeCompleted,
		Completion: &ledger.Completion{PR: 70},
		Started:    start.Add(time.Hour),
	}
	lateCompletion := earlyCompletion
	lateCompletion.Started = start.Add(3 * time.Hour)

	for _, tt := range []struct {
		name     string
		attempts []ledger.Attempt
		plans    []issue.Plan
		wantPlan *issue.Plan
	}{
		{
			name:     "completion retires a plan with a later timestamp",
			attempts: []ledger.Attempt{oldPlanner, earlyCompletion},
			plans:    []issue.Plan{oldPlan},
		},
		{
			name:     "a new plan with an earlier timestamp stays current",
			attempts: []ledger.Attempt{oldPlanner, lateCompletion, newPlanner},
			plans:    []issue.Plan{oldPlan, newPlan},
			wantPlan: &newPlan,
		},
		{
			name:     "a planner row without its plan leaves the old plan retired",
			attempts: []ledger.Attempt{oldPlanner, earlyCompletion, newPlanner},
			plans:    []issue.Plan{oldPlan},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			_, observe := movedAReader(t, &githubtest.State{Issue: decidetest.OpenIssue()}, &config.Config{})
			doc := issue.Document{Ledger: ledger.Ledger{Attempts: tt.attempts}}
			for _, p := range tt.plans {
				issue.AddRecord(&doc.Plans, p, 7, issue.KeyMarker(issue.KindPlan, ledger.TimeKey(p.Started)), p.Text)
			}

			got := observe(doc).Plan
			if tt.wantPlan == nil {
				if got != nil {
					t.Fatalf("observed plan = %+v, want none", got)
				}
			} else if got == nil || *got != *tt.wantPlan {
				t.Fatalf("observed plan = %+v, want %+v", got, tt.wantPlan)
			}
		})
	}
}
