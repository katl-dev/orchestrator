package intake

import (
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func movedHandIssue(n int) github.Issue {
	return github.Issue{
		Number: n, State: "open", User: github.User{Login: "a"},
		Title: "Parse the lease file", Body: "Read leases from disk and reject malformed entries.\n\n## Done when\n\nThe lease parser rejects a truncated entry.",
	}
}

// admitted reports whether open issue n has been given the task kind.
func (f *fixture) admitted(n int) bool {
	i := f.issue(n)
	return i.State == "open" && i.HasLabel(issue.LabelTask)
}

func (f *fixture) comments(n int, text string) []string { return f.tracker.CommentsOn(n, text) }

func (f *fixture) ingest() {
	f.t.Helper()
	f.intake.Ingest(f.t.Context())
}

// Reject choosing both duplicate tasks or matching to a later candidate.
func TestIngestDuplicate(t *testing.T) {
	for _, prelabelled := range []bool{true, false} {
		name := "two new issues"
		if prelabelled {
			name = "existing selected issue"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.publishing()
			first := movedHandIssue(20)
			first.Body = "Intro\n\n## Done when\n\n- x"
			first.UpdatedAt = time.Now().Add(-60 * 24 * time.Hour)
			if prelabelled {
				first.Labels = []github.Label{{Name: issue.LabelTask}, {Name: "kindling"}}
			}
			f.add(first)
			second := movedHandIssue(21)
			second.Body = first.Body
			f.add(second)
			f.ingest()
			got := f.state().View(21)
			if got.State != "closed" || !got.HasLabel(issue.LabelDuplicate) || got.HasLabel(issue.LabelTask) ||
				!f.admitted(20) || f.admitted(21) {
				t.Fatalf("duplicate = %+v, original = %+v", got, f.state().View(20))
			}
			if len(f.comments(20, "#21 repeats this issue")) != 1 || len(f.comments(21, "#20")) != 1 {
				t.Fatalf("missing duplicate accounts: %+v", f.state().Comments)
			}
			// The heading-form criteria, not the whole issue, belong in the account.
			comment := f.comments(20, "#21 repeats this issue")[0]
			if !strings.Contains(comment, "- x") || strings.Contains(comment, "Intro") {
				t.Fatalf("duplicate account quotes the wrong section: %q", comment)
			}
			before := len(f.state().Writes)
			f.ingest()
			if len(f.state().Writes) != before {
				t.Fatalf("repeat wrote %q", f.state().Writes[before:])
			}
		})
	}
}

// Reject repeating comments or losing a checkpoint after a close failure.
func TestIngestRecoversDuplicateClose(t *testing.T) {
	for _, lost := range []bool{false, true} {
		name := "failed close"
		if lost {
			name = "lost response"
		}
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.publishing()
			first := movedHandIssue(20)
			first.Labels = []github.Label{{Name: issue.LabelTask}, {Name: "kindling"}}
			f.add(first)
			f.add(movedHandIssue(21))
			f.edit(func(st *githubtest.State) { st.FailOn, st.Lost = "close issues/21", lost })
			f.ingest()
			if !f.state().View(21).HasLabel(issue.LabelDuplicate) || f.writes("PATCH issues/21") != 1 {
				t.Fatalf("first pass writes %q", f.state().Writes)
			}
			// Change the corpus: the stored decision must still stand.
			f.edit(func(st *githubtest.State) {
				st.Update(20, func(i *github.Issue) { i.Title, i.Body = "New topic", "Completely different." })
			})
			f.reopenStore()
			f.publishing()
			f.ingest()
			if f.state().View(21).State != "closed" || f.writes("POST issues/21/labels") != 1 ||
				f.writes("POST issues/20/comments") != 1 || f.writes("POST issues/21/comments") != 1 {
				t.Fatalf("recovery writes %q", f.state().Writes)
			}
			// A maintainer may reopen the issue after disagreeing with the match.
			f.edit(func(st *githubtest.State) { st.Update(21, func(i *github.Issue) { i.State = "open" }) })
			before := len(f.state().Writes)
			f.ingest()
			if len(f.state().Writes) != before || f.state().View(21).State != "open" {
				t.Fatalf("reopened issue was ingested again: %q", f.state().Writes[before:])
			}
		})
	}
}

// Reject rewriting the issue, selecting before the section is present or
// asking for the missing section every pass.
func TestIngestWaitsForDoneWhen(t *testing.T) {
	f := newFixture(t)
	f.publishing()
	i := movedHandIssue(20)
	i.Body = "Read leases from disk."
	f.add(i)
	f.ingest()
	f.ingest()
	if got := f.state().View(20); got.Body != i.Body || len(got.Labels) != 0 || f.admitted(20) {
		t.Fatalf("issue without criteria changed: %+v", got)
	}
	if !f.intake.AwaitsKind(f.issue(20)) {
		t.Fatal("an issue without criteria no longer awaits its kind")
	}
	if len(f.comments(20, "## Done when")) != 1 || len(f.state().Writes) != 1 {
		t.Fatalf("expected one request comment: %q", f.state().Writes)
	}
	f.edit(func(st *githubtest.State) {
		st.Update(20, func(i *github.Issue) { i.Body += "\n\n## Done when\n\nThe parser rejects truncated leases." })
	})
	f.ingest()
	if f.intake.AwaitsKind(f.issue(20)) {
		t.Fatal("an admitted issue still awaits its kind")
	}
	if !f.admitted(20) || !f.state().View(20).HasLabel(issue.LabelTask) {
		t.Fatalf("updated issue not selected: %+v", f.state().View(20))
	}
}

// publishing has intake record and publish its displays as the loop does.
func (f *fixture) publishing() {
	f.t.Helper()
	log := slog.New(slog.DiscardHandler)
	gh, err := github.New("o/r", githubtest.App(f.t), f.tracker, log)
	if err != nil {
		f.t.Fatal(err)
	}
	p := &publish.Publisher{Store: f.store, GitHub: gh, Log: log, Trusts: func(string) bool { return true }}
	f.intake.d.Record, f.intake.d.Publish = p.Record, p.Pending
}
