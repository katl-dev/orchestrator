package finish_test

import (
	"context"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/finish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

type filer struct{ err error }

func (f *filer) File(context.Context, int, int, string, []issue.Draft, ...filing.Hooks) ([]filing.Standing, error) {
	return nil, f.err
}

func (*filer) RecordFollowUps(int, int, []issue.Draft, []filing.Standing) error { return nil }

type subIssues []github.Issue

func (s subIssues) ReadSubIssues(_ context.Context, o *observe.Observation) error {
	o.SubIssues = s
	return nil
}

type fixture struct {
	t        *testing.T
	file     string
	docs     *store.Store
	gh       *github.Client
	filer    filer
	appended []ledger.Attempt
	woken    []int
	done     *finish.Completer
}

func newFixture(t *testing.T, st *githubtest.State) *fixture {
	t.Helper()
	dir := t.TempDir()
	f := &fixture{t: t, file: filepath.Join(dir, "state.json"), docs: store.New(dir)}
	st.Issue.Number, st.Issue.ID, st.Issue.State = 7, 7, "open"
	st.Comments = map[int][]github.Comment{}
	st.Save(f.file)
	if _, _, err := f.docs.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.docs.Open("o/r"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.docs.Close() })
	var err error
	f.gh, err = github.New("o/r", githubtest.App(t), githubtest.GitHub{File: f.file}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	f.done = &finish.Completer{
		GitHub:    f.gh,
		Store:     f.docs,
		Filer:     &f.filer,
		Publisher: f.publisher(),
		Log:       slog.New(slog.DiscardHandler),
		Append: func(_ context.Context, _ int, a ledger.Attempt) error {
			f.appended = append(f.appended, a)
			return nil
		},
		Repo:          func() string { return "o/r" },
		DefaultBranch: func() string { return "main" },
	}
	return f
}

func (f *fixture) publisher() *publish.Publisher {
	return &publish.Publisher{
		Store:  f.docs,
		GitHub: f.gh,
		Log:    slog.New(slog.DiscardHandler),
		Trusts: func(login string) bool { return login == "me" },
	}
}

func (f *fixture) fail(write string, lost bool) {
	st := githubtest.LoadState(f.file)
	st.FailOn, st.Lost = write, lost
	st.Save(f.file)
}

// want checks what GitHub holds for issue 7.
func (f *fixture) want(state string, comments int) {
	f.t.Helper()
	st := githubtest.LoadState(f.file)
	if st.Issue.State != state || len(st.Comments[7]) != comments {
		f.t.Fatalf("issue is %s with %d comments, want %s with %d", st.Issue.State, len(st.Comments[7]), state, comments)
	}
}

func (f *fixture) completedRows() int {
	f.t.Helper()
	doc, err := f.docs.Load(7)
	if err != nil {
		f.t.Fatal(err)
	}
	rows := 0
	for _, a := range doc.Ledger.Attempts {
		if a.CompletedIssue() {
			rows++
		}
	}
	return rows
}

func delivered() observe.Observation {
	return observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{
		Issue: github.Issue{Number: 7, State: "open"},
		PR:    &github.PR{Number: 80, State: "closed", Merged: true},
	}}}
}

// Rejects closing before the account is visible, recording completion before
// the close lands, and a repeat that comments or records twice.
func TestMergedReplaysInOrder(t *testing.T) {
	for _, tc := range []struct {
		fail     string
		comments int // on GitHub after the failed pass
	}{
		{"POST issues/7/comments", 0},
		{"close issues/7", 1},
	} {
		t.Run(tc.fail, func(t *testing.T) {
			f := newFixture(t, &githubtest.State{})
			f.fail(tc.fail, false)
			if _, err := f.done.Merged(t.Context(), delivered()); err == nil {
				t.Fatal("failed write was not reported")
			}
			f.want("open", tc.comments)
			if n := f.completedRows(); n != 0 {
				t.Fatalf("%d completion rows before the close landed", n)
			}

			if st, err := f.done.Merged(t.Context(), delivered()); err != nil || st != nil {
				t.Fatal(st, err)
			}
			f.want("closed", 1)
			if n := f.completedRows(); n != 1 {
				t.Fatalf("completion rows = %d, want 1", n)
			}
		})
	}
}

// Rejects recording the report's filing after the closing writes, where an
// interruption would lose it, and a repeat that records it twice.
func TestReportRecordsFilingBeforeClosing(t *testing.T) {
	f := newFixture(t, &githubtest.State{})
	o := delivered()
	o.Investigation = &ledger.Attempt{Answer: "answered"}
	f.fail("POST issues/7/comments", false)
	if _, err := f.done.Report(t.Context(), o); err == nil {
		t.Fatal("failed write was not reported")
	}
	f.want("open", 0)
	if len(f.appended) != 1 || f.appended[0].Outcome != ledger.OutcomeGroomed {
		t.Fatalf("appended = %+v, want the groomed row", f.appended)
	}

	o.Ledger.Attempts = f.appended
	if st, err := f.done.Report(t.Context(), o); err != nil || st != nil {
		t.Fatal(st, err)
	}
	f.want("closed", 1)
	if len(f.appended) != 1 {
		t.Fatalf("appended = %+v, want one row", f.appended)
	}
}

// Rejects closing an issue whose drafts were not filed, or are unaccounted for.
func TestHoldsLeaveIssueOpen(t *testing.T) {
	unassigned := delivered()
	unassigned.UnassignedDrafts = []issue.Draft{{Key: "k", Title: "T"}}
	report := delivered()
	report.Investigation = &ledger.Attempt{}
	for name, tc := range map[string]struct {
		refusal error
		run     func(*finish.Completer) (*ledger.Statement, error)
		cause   string
	}{
		"refused drafts": {
			filing.Refusal("no"),
			func(c *finish.Completer) (*ledger.Statement, error) {
				return c.Merged(t.Context(), delivered())
			},
			ledger.CauseDrafts,
		},
		"unassigned drafts": {
			nil,
			func(c *finish.Completer) (*ledger.Statement, error) {
				return c.Merged(t.Context(), unassigned)
			},
			ledger.CauseUnassignedDrafts,
		},
		"refused follow-ups": {
			filing.Refusal("no"),
			func(c *finish.Completer) (*ledger.Statement, error) {
				return c.Report(t.Context(), report)
			},
			ledger.CauseSpike,
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t, &githubtest.State{})
			f.filer.err = tc.refusal
			st, err := tc.run(f.done)
			if err != nil || st == nil || st.Cause != tc.cause {
				t.Fatalf("statement = %+v, err = %v, want cause %s", st, err, tc.cause)
			}
			f.want("open", 0)
			if len(f.appended) != 0 {
				t.Fatalf("appended = %+v", f.appended)
			}
		})
	}
}

// Rejects releasing the claim before the close is confirmed, closing without
// the account, and commenting again after a lost close response.
func TestParentCloseReplays(t *testing.T) {
	sub := github.Issue{Number: 8, ID: 8, State: "closed", Title: "Part"}
	f := newFixture(t, &githubtest.State{
		Issue:     github.Issue{Type: &github.IssueType{Name: "Epic"}},
		SubIssues: map[int][]github.Issue{7: {sub}},
		Parents:   map[int]int{7: 3},
	})
	parents := &finish.Parents{
		GitHub:    f.gh,
		Store:     f.docs,
		Reader:    subIssues{sub},
		Publisher: f.publisher(),
		Log:       slog.New(slog.DiscardHandler),
		Selects:   func(github.Issue) bool { return true },
		Trusts:    func(string) bool { return false },
		Repo:      func() string { return "o/r" },
		Wake:      func(n int) { f.woken = append(f.woken, n) },
	}
	o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: github.Issue{Number: 7}}}}
	claimed := func() bool {
		m, err := f.docs.Membership()
		if err != nil {
			t.Fatal(err)
		}
		return m.Joined[7]
	}

	f.fail("POST issues/7/comments", false)
	if err := parents.Close(t.Context(), o); err == nil {
		t.Fatal("failed comment was not reported")
	}
	f.want("open", 0)

	f.fail("close issues/7", true)
	if err := parents.Close(t.Context(), o); err == nil {
		t.Fatal("lost close response was not reported")
	}
	f.want("closed", 1)
	if !claimed() || len(f.woken) != 0 {
		t.Fatalf("claimed = %v, woken = %v before the close was observed", claimed(), f.woken)
	}

	if err := parents.Close(t.Context(), o); err != nil {
		t.Fatal(err)
	}
	f.want("closed", 1)
	if claimed() || len(f.woken) != 1 || f.woken[0] != 3 {
		t.Fatalf("claimed = %v, woken = %v, want released and #3 woken", claimed(), f.woken)
	}
	if body := githubtest.LoadState(f.file).Comments[7][0].Body; !strings.Contains(body, "#8 Part") {
		t.Fatalf("account = %q", body)
	}
}
