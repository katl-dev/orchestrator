package finish_test

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/finish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// movedAUseFiler replaces the fixture's fake with a real Filer over its store
// and tracker.
func movedAUseFiler(f *fixture) {
	cfg := &config.Config{
		Repo:   "o/r",
		Limits: config.Limits{FiledDrafts: 20},
		Issues: config.Issues{SpikeLabel: "kind/spike", DesignLabel: "kind/design"},
	}
	trusts := func(login string) bool { return login == "me" }
	publisher := f.publisher()
	f.done.Filer = filing.New(filing.Deps{
		Config:     func() *config.Config { return cfg },
		Log:        slog.New(slog.DiscardHandler),
		GitHub:     f.gh,
		Repo:       func() string { return f.gh.Repo },
		Store:      f.docs,
		Self:       func() string { return "me" },
		Trusts:     trusts,
		Selects:    func(i github.Issue) bool { return trusts(i.User.Login) },
		Render:     func(login, text string) (string, bool) { return issue.StripMarkers(text), trusts(login) },
		Recorded:   f.gh.Issue,
		OpenPRs:    func(context.Context) (map[int]*github.PR, error) { return nil, nil },
		Display:    publisher.Record,
		Wake:       func(int) {},
		ChildLimit: func() int { return 0 },
		LinkWrites: new(atomic.Uint64),
	})
}

// A matching dependant may stand for the follow-up only if it need not wait
// on that follow-up. Reject grooming that loses work by matching a dependant
// that the report names or that was linked to the spike after the brief.
func TestReportMatchesOnlyUnlinkedDependant(t *testing.T) {
	for _, tc := range []struct {
		name       string
		dependants []int
		blocks     []int
		wantNew    bool
	}{
		{"named dependant", []int{10}, []int{10}, true},
		{"late dependant", nil, nil, true},
		{"unlinked dependant", []int{10}, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			followup := ledger.Followup{
				Key:    "measure-cache",
				Kind:   issue.DraftTask,
				Title:  "Measure registry cache eviction",
				Body:   "**Done when:** The cache reports an eviction count.",
				Blocks: tc.blocks,
			}
			f := newFixture(t, &githubtest.State{Issue: github.Issue{User: github.User{Login: "me"}}})
			movedAUseFiler(f)
			tracker := githubtest.GitHub{File: f.file}
			tracker.Add(github.Issue{Number: 10, Title: followup.Title, Body: followup.Body})
			tracker.Edit(func(st *githubtest.State) { st.Edges = map[int][]int{10: {7}} })
			pr := githubtest.OpenPR("report-head", true)
			pr.Merged, pr.State = true, "closed"
			o := observe.Observation{Facts: decide.Facts{
				Snapshot:      issue.Snapshot{Issue: tracker.State().Issue, Author: config.RoleInvestigator, PR: pr},
				Investigation: &ledger.Attempt{Answer: "answered", Followups: []ledger.Followup{followup}, Dependants: tc.dependants},
			}}

			if st, err := f.done.Report(t.Context(), o); err != nil || st != nil {
				t.Fatal(st, err)
			}

			st := tracker.State()
			if st.Issue.State != "closed" {
				t.Fatalf("spike state = %s, want closed", st.Issue.State)
			}
			created := tracker.Created()
			comments := tracker.CommentsOn(10, issue.MarkerPrefix(issue.KindDraft))
			wantBlockers := []int{7}
			if tc.wantNew {
				if len(created) != 1 || len(comments) != 0 {
					t.Fatalf("wanted a new follow-up, created = %v, comments = %v", created, comments)
				}
				wantBlockers = append(wantBlockers, created[0].Number)
			} else if len(created) != 0 || len(comments) != 1 {
				t.Fatalf("wanted a matched follow-up, created = %v, comments = %v", created, comments)
			}
			if got := slices.Sorted(slices.Values(st.Edges[10])); !slices.Equal(got, wantBlockers) {
				t.Errorf("#10 blockers = %v, want %v", got, wantBlockers)
			}
		})
	}
}

type movedASubIssues []github.Issue

func (s movedASubIssues) ReadSubIssues(_ context.Context, o *observe.Observation) error {
	o.SubIssues = s
	return nil
}

// Issue numbers are scoped to their repositories, so the closing account has to
// say which repository a child outside this one is in.
func TestParentCloseNamesExternalChild(t *testing.T) {
	external := github.Issue{Number: 8, ID: 8000, State: "closed", RepositoryURL: "https://api.github.com/repos/other/repo"}
	f := newFixture(t, &githubtest.State{
		Issue:     github.Issue{Type: &github.IssueType{Name: issue.TypeEpic}},
		SubIssues: map[int][]github.Issue{7: {external}},
	})
	parents := &finish.Parents{
		GitHub:    f.gh,
		Store:     f.docs,
		Reader:    movedASubIssues{external},
		Publisher: f.publisher(),
		Log:       slog.New(slog.DiscardHandler),
		Selects:   func(github.Issue) bool { return true },
		Trusts:    func(string) bool { return false },
		Repo:      func() string { return "o/r" },
		Wake:      func(int) {},
	}

	if err := parents.Close(t.Context(), observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: 7}}}}); err != nil {
		t.Fatal(err)
	}
	f.want("closed", 1)
	if body := githubtest.LoadState(f.file).Comments[7][0].Body; !strings.Contains(body, "other/repo#8") {
		t.Errorf("closing account does not identify the external child: %q", body)
	}
}
