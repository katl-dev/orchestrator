package hold_test

import (
	"context"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/hold"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// holdFixture is issue 7 with open pull request 70, and a Holder over them.
type holdFixture struct {
	t     *testing.T
	g     githubtest.GitHub
	gh    *github.Client
	docs  *store.Store
	h     *hold.Holder
	woken int
}

func newHoldFixture(t *testing.T) *holdFixture {
	t.Helper()
	pr := githubtest.OpenPR("head", true)
	pr.Head.Ref = issue.BranchName(7)
	g, gh := controltest.NewGitHub(t, &githubtest.State{Issue: decidetest.OpenIssue(), PR: pr})
	f := &holdFixture{t: t, g: g, gh: gh, docs: controltest.OpenStore(t, t.TempDir())}
	log := slog.New(slog.DiscardHandler)
	publisher := &publish.Publisher{Store: f.docs, GitHub: gh, Log: log, Trusts: func(string) bool { return true }}
	f.h = &hold.Holder{
		Store:     f.docs,
		Publisher: publisher,
		GitHub:    gh,
		Log:       log,
		Append:    publisher.Append,
		Reversal: func(context.Context, issue.Snapshot, ledger.Ledger) (*ledger.RequirementReversal, error) {
			return nil, nil
		},
		LastCheckReport: func(issue.Snapshot) string { return "" },
		Wake:            func(int) { f.woken++ },
	}
	controltest.Record(t, f.docs, 7, decidetest.FailedImpl("", 1), decidetest.FailedImpl("", 1))
	return f
}

func (f *holdFixture) observe() github.Observation {
	f.t.Helper()
	v, err := f.gh.Observe(f.t.Context(), 7, issue.BranchName(7))
	if err != nil {
		f.t.Fatal(err)
	}
	return v
}

func (f *holdFixture) raise() error {
	f.t.Helper()
	v := f.observe()
	o := issue.Snapshot{Issue: v.Issue, PR: v.PR, Ledger: controltest.Load(f.t, f.docs, 7).Ledger}
	_, err := f.h.Raise(f.t.Context(), o, ledger.Statement{Cause: ledger.CauseHarness, Summary: "the harness keeps failing"}, func() bool { return false })
	return err
}

func (f *holdFixture) finish() {
	f.t.Helper()
	v := f.observe()
	if err := f.h.Finish(f.t.Context(), v.Issue, v.PR); err != nil {
		f.t.Fatal(err)
	}
}

func (f *holdFixture) outcomes() string {
	f.t.Helper()
	var o []string
	for _, a := range controltest.Load(f.t, f.docs, 7).Ledger.Attempts {
		o = append(o, a.Outcome)
	}
	return strings.Join(o, " ")
}

func (f *holdFixture) commentsOf(n int, kind string) []github.Comment {
	return slices.DeleteFunc(f.g.State().Comments[n], func(c github.Comment) bool {
		return !strings.Contains(c.Body, issue.MarkerPrefix(kind))
	})
}

func (f *holdFixture) labelled() (number, pr bool) {
	st := f.g.State()
	return st.Issue.HasLabel(issue.LabelActionNeeded), st.PR.HasLabel(issue.LabelActionNeeded)
}

// Reject posting a pointer before the statement has a URL, reposting comments
// after a lost response, or skipping the PR label once the issue has it.
func TestHandOverRepeats(t *testing.T) {
	writes := []string{
		"POST issues/7/comments",
		"POST issues/70/comments",
		"POST issues/7/labels",
		"POST issues/70/labels",
		"POST issues/7/comments", // ledger display
	}
	for at := 1; at <= len(writes); at++ {
		for _, lost := range []bool{false, true} {
			t.Run(strconv.Itoa(at)+" lost="+strconv.FormatBool(lost), func(t *testing.T) {
				f := newHoldFixture(t)
				f.g.Edit(func(st *githubtest.State) { st.FailAt, st.Lost = at, lost })
				if err := f.raise(); err == nil {
					t.Fatalf("write %d did not fail: %q", at, f.g.State().Writes)
				}
				doc := controltest.Load(t, f.docs, 7)
				if at < len(writes) && (!doc.Ledger.Raised() || doc.Ledger.Last().PR != 70) {
					t.Fatalf("interrupted handoff has last entry %+v, want raised with PR #70", doc.Ledger.Last())
				}
				if len(doc.Statements) != 1 {
					t.Fatalf("interrupted handoff stored %d statements", len(doc.Statements))
				}
				original := doc.Statements[0].Display.Text()
				if got := f.g.State().Writes; !slices.Equal(got, writes[:at]) {
					t.Fatalf("writes before recovery = %q, want %q", got, writes[:at])
				}

				controltest.RestartStore(t, f.docs, "o/r", slog.New(slog.DiscardHandler))
				f.finish()
				// Only the last write is left to the display, not to the hold.
				publisher := f.h.Publisher
				if err := publisher.Pending(t.Context(), 7); err != nil {
					t.Fatal(err)
				}
				f.finish()

				if got := f.outcomes(); got != "failed failed escalated" {
					t.Errorf("ledger = %q", got)
				}
				statements := f.commentsOf(7, issue.KindStatement)
				if len(statements) != 1 || statements[0].Body != original || !strings.Contains(original, "**Then** remove the `kindling/action-needed` label from this issue and from #70.") {
					t.Fatalf("statements = %+v, want one copy of %q", statements, original)
				}
				if number, pr := f.labelled(); !number || !pr {
					t.Errorf("labelled: issue %v, PR %v", number, pr)
				}
				recorded := controltest.Load(t, f.docs, 7).Ledger.Attempts[2]
				url := statements[0].HTMLURL
				if recorded.PR != 70 || recorded.Statement.Cause != ledger.CauseHarness || recorded.Statement.URL != url {
					t.Errorf("recorded hold for PR %d with statement %+v, want PR #70 and %s", recorded.PR, recorded.Statement, url)
				}
				pointers := f.commentsOf(70, issue.KindPointer)
				if len(pointers) != 1 || !strings.HasPrefix(pointers[0].Body, "## Action needed on #7: the harness keeps failing\n") ||
					!strings.Contains(pointers[0].Body, "[the statement on #7]("+url+")") ||
					!strings.Contains(pointers[0].Body, issue.KeyMarker(issue.KindPointer, ledger.TimeKey(recorded.Statement.Raised))) {
					t.Errorf("pointers = %+v, want one pointing to %s", pointers, url)
				}
				expected := slices.Clone(writes)
				if !lost {
					expected = slices.Insert(expected, at, writes[at-1])
				}
				if got := f.g.State().Writes; !slices.Equal(got, expected) {
					t.Errorf("completed writes = %q, want %q", got, expected)
				}
			})
		}
	}
}

// Reject adding back a label the maintainer removed before the hold was
// recorded, and still trying the other label, whose failure would keep the
// hold from ever being released.
func TestHalfRaisedHoldKeepsLabelRemoval(t *testing.T) {
	for _, tt := range []struct {
		name   string
		failOn string
		lost   bool
		posts  int // attempts to label the pull request
	}{
		{"pull request label refused", "POST issues/70/labels", false, 1},
		{"issue label response lost", "POST issues/7/labels", true, 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newHoldFixture(t)
			f.g.Edit(func(st *githubtest.State) {
				st.FailOn, st.Lost = tt.failOn, tt.lost
				if tt.lost {
					st.EventTime = time.Now().UTC().Truncate(time.Second)
				}
			})
			if err := f.raise(); err == nil {
				t.Fatalf("the label write did not fail: %q", f.g.State().Writes)
			}
			if !controltest.Load(t, f.docs, 7).Ledger.Raised() {
				t.Fatalf("ledger %q, want a half-raised hold", f.outcomes())
			}

			f.g.RemoveLabel(issue.LabelActionNeeded)
			f.g.Edit(func(st *githubtest.State) { st.FailOn, st.Lost = "POST issues/70/labels", false })
			f.finish()

			if got := f.outcomes(); got != "failed failed escalated" {
				t.Errorf("ledger = %q", got)
			}
			if f.woken == 0 {
				t.Error("the recorded hold did not queue the pass that releases it")
			}
			if number, pr := f.g.WriteCount("POST issues/7/labels"), f.g.WriteCount("POST issues/70/labels"); number != 1 || pr != tt.posts {
				t.Errorf("%d issue and %d pull request label writes, want 1 and %d", number, pr, tt.posts)
			}
		})
	}
	t.Run("only one of two labels removed", func(t *testing.T) {
		f := newHoldFixture(t)
		f.g.Edit(func(st *githubtest.State) { st.EventTime = time.Now().UTC().Truncate(time.Second) })
		if err := f.raise(); err != nil {
			t.Fatal(err)
		}
		// Both labels landed and the write that records the hold did not.
		controltest.Edit(t, f.docs, 7, func(d *issue.Document) { d.Ledger.Last().Outcome = ledger.OutcomeRaised })
		f.g.RemovePRLabel(issue.LabelActionNeeded)

		f.finish()

		if got := f.outcomes(); got != "failed failed escalated" {
			t.Errorf("ledger = %q", got)
		}
		if number, pr := f.labelled(); !number || pr {
			t.Errorf("labelled: issue %v, PR %v, want the removed PR label left off", number, pr)
		}
	})
}

// Reject taking the removal that released an earlier hold for a removal during
// this raise.
func TestLaterHoldAddsItsLabels(t *testing.T) {
	f := newHoldFixture(t)
	f.g.Edit(func(st *githubtest.State) { st.EventTime = time.Now().UTC().Truncate(time.Second) })
	if err := f.raise(); err != nil {
		t.Fatal(err)
	}
	f.g.RemoveLabel(issue.LabelActionNeeded)
	f.g.RemovePRLabel(issue.LabelActionNeeded)
	if err := f.h.Release(t.Context(), issue.Snapshot{Issue: f.observe().Issue}); err != nil {
		t.Fatal(err)
	}
	controltest.Edit(t, f.docs, 7, func(d *issue.Document) {
		a := decidetest.FailedImpl("", 1)
		a.Started = time.Now()
		d.Ledger.Attempts = append(d.Ledger.Attempts, a, a)
	})

	if err := f.raise(); err != nil {
		t.Fatal(err)
	}

	if got := f.outcomes(); got != "failed failed escalated released failed failed escalated" {
		t.Errorf("ledger = %q", got)
	}
	if number, pr := f.labelled(); !number || !pr {
		t.Errorf("labelled: issue %v, PR %v, want the later hold's labels", number, pr)
	}
}
