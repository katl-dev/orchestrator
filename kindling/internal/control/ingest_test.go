package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func handIssue(n int) github.Issue {
	return github.Issue{
		Number: n, State: "open", User: github.User{Login: "a"},
		Title: "Parse the lease file", Body: "Read leases from disk and reject malformed entries.\n\n## Done when\n\nThe lease parser rejects a truncated entry.",
	}
}

func newIngestion(t *testing.T) *fixture {
	t.Helper()
	f := newFiling(t)
	f.s.config().Issues.Exclude = []string{"kindling/skip"}
	f.edit(func(st *githubtest.State) { st.ListGraph = true })
	return f
}

func (f *fixture) ingest() {
	f.t.Helper()
	f.s.ingest(context.Background())
}

func (f *fixture) selectedForIngest(n int) bool {
	i := f.state().View(n)
	return i.State == "open" && f.s.Selects(i) && f.s.selectsIndependently(i)
}

// Reject an implementation that never ingests or labels work after selection.
func TestIngestSelectsHandIssue(t *testing.T) {
	f := newIngestion(t)
	i := handIssue(20)
	i.Labels = []github.Label{{Name: "area/runner"}, {Name: issue.LabelActionNeeded}}
	// A hold must survive intake, but would keep the issue off the queue.
	f.add(i)
	f.add(github.Issue{Number: 21, User: github.User{Login: "a"}, Title: "Render terminal columns", Body: "## Done when\n\nThe status table fits eighty columns."})
	f.s.resync(context.Background())

	got := f.state().View(20)
	if !got.HasLabel(issue.LabelTask) || !got.HasLabel("area/runner") || !got.HasLabel(issue.LabelActionNeeded) || !f.selectedForIngest(20) {
		t.Fatalf("held issue labels = %+v", got.Labels)
	}
	if !f.s.queued(21) || !f.state().View(21).HasLabel(issue.LabelTask) {
		t.Fatalf("hand issue not queued: writes %q", f.state().Writes)
	}
	before := len(f.state().Writes)
	f.ingest()
	if len(f.state().Writes) != before {
		t.Fatalf("repeat wrote %q", f.state().Writes[before:])
	}
}

// Reject choosing both duplicate tasks or matching to a later candidate.
func TestIngestDuplicate(t *testing.T) {
	for _, prelabelled := range []bool{true, false} {
		name := "two new issues"
		if prelabelled {
			name = "existing selected issue"
		}
		t.Run(name, func(t *testing.T) {
			f := newIngestion(t)
			first := handIssue(20)
			first.Body = "Intro\n\n## Done when\n\n- x"
			first.UpdatedAt = time.Now().Add(-60 * 24 * time.Hour)
			if prelabelled {
				first.Labels = []github.Label{{Name: issue.LabelTask}, {Name: "kindling"}}
			}
			f.add(first)
			second := handIssue(21)
			second.Body = first.Body
			f.add(second)
			f.ingest()
			got := f.state().View(21)
			if got.State != "closed" || !got.HasLabel(issue.LabelDuplicate) || got.HasLabel(issue.LabelTask) ||
				!f.selectedForIngest(20) || f.selectedForIngest(21) {
				t.Fatalf("duplicate = %+v, original = %+v", got, f.state().View(20))
			}
			if len(f.commentsOn(20, "#21 repeats this issue")) != 1 || len(f.commentsOn(21, "#20")) != 1 {
				t.Fatalf("missing duplicate accounts: %+v", f.state().Comments)
			}
			// The heading-form criteria, not the whole issue, belong in the account.
			comment := f.commentsOn(20, "#21 repeats this issue")[0]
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

// Reject closing a well-formed issue in favour of an earlier issue that is
// still awaiting its acceptance criteria.
func TestIngestDoesNotMatchWaitingIssue(t *testing.T) {
	f := newIngestion(t)
	first := handIssue(20)
	first.Body = "Read leases from disk and reject malformed entries.\n\nThe lease parser rejects a truncated entry."
	f.add(first)
	f.ingest()
	if len(f.commentsOn(20, "## Done when")) != 1 || f.selectedForIngest(20) {
		t.Fatal("first issue should be waiting for acceptance criteria")
	}
	f.add(handIssue(21))
	f.ingest()
	if !f.selectedForIngest(21) || f.state().View(21).HasLabel(issue.LabelDuplicate) {
		t.Fatalf("waiting issue stood for well-formed work: %+v", f.state().View(21))
	}
	if f.selectedForIngest(20) {
		t.Fatal("earlier issue was selected without acceptance criteria")
	}
}

// Reject dropping trusted issues from the duplicate corpus merely because
// the maintainer has excluded them from selection.
func TestIngestMatchesExcludedIssue(t *testing.T) {
	f := newIngestion(t)
	first := handIssue(20)
	first.Labels = []github.Label{{Name: "kindling/skip"}}
	f.add(first)
	f.add(handIssue(21))
	f.ingest()
	got := f.state().View(21)
	if got.State != "closed" || !got.HasLabel(issue.LabelDuplicate) || f.selectedForIngest(21) {
		t.Fatalf("hand-worked issue did not stand for its duplicate: %+v", got)
	}
	if f.writes("POST issues/20/labels") != 0 || f.writes("PATCH issues/20") != 0 ||
		len(f.commentsOn(20, "#21 repeats this issue")) != 1 {
		t.Fatalf("unexpected writes to excluded issue: %q", f.state().Writes)
	}
	before := len(f.state().Writes)
	f.ingest()
	if len(f.state().Writes) != before {
		t.Fatalf("repeat wrote %q", f.state().Writes[before:])
	}
}

// Reject filtering by kind alone, admitting outsiders or re-ingesting filings.
func TestIngestLeavesOtherIssuesAlone(t *testing.T) {
	f := newIngestion(t)
	skip := handIssue(20)
	skip.Labels = []github.Label{{Name: "kindling/skip"}}
	outsider := handIssue(21)
	outsider.User.Login = "stranger"
	own := handIssue(22)
	own.User.Login = "me"
	marker, err := issue.EncodeMarker(issue.KindOrigin, issue.Origin{For: 7, Key: "lease"})
	if err != nil {
		t.Fatal(err)
	}
	own.Body += "\n" + marker
	design := handIssue(23)
	design.Labels = []github.Label{{Name: "kind/design"}}
	originMarked := handIssue(24)
	originMarked.Body += "\n" + marker
	self := handIssue(25)
	self.User.Login = "me"
	for _, i := range []github.Issue{skip, outsider, own, design, originMarked, self} {
		f.add(i)
	}
	f.ingest()
	if len(f.state().Writes) != 0 {
		t.Fatalf("unexpected writes %q", f.state().Writes)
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
			f := newIngestion(t)
			first := handIssue(20)
			first.Labels = []github.Label{{Name: issue.LabelTask}, {Name: "kindling"}}
			f.add(first)
			f.add(handIssue(21))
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

// Reject skipping a partially labelled task on the retry.
func TestIngestRecoversPartialLabels(t *testing.T) {
	f := newIngestion(t)
	f.add(handIssue(20))
	f.edit(func(st *githubtest.State) { st.FailAt = 2 })
	f.ingest()
	if !f.state().View(20).HasLabel(issue.LabelTask) || f.selectedForIngest(20) {
		t.Fatalf("expected partial labels, got %+v", f.state().View(20))
	}
	// An already decided distinct task stays distinct even when a match
	// arrives while the remaining label write is pending.
	match := handIssue(21)
	match.Labels = []github.Label{{Name: issue.LabelTask}, {Name: "kindling"}}
	f.add(match)
	f.reopenStore()
	f.ingest()
	if !f.selectedForIngest(20) || f.writes("POST issues/20/labels") != 3 {
		t.Fatalf("partial labels not recovered: %q", f.state().Writes)
	}
}

// Reject closing new work on the strength of a closed match.
func TestIngestRecentClosedMatch(t *testing.T) {
	f := newIngestion(t)
	closed := handIssue(20)
	now := time.Now()
	closed.State, closed.ClosedAt = "closed", &now
	f.add(closed)
	f.add(handIssue(21))
	f.ingest()
	if !f.selectedForIngest(21) || f.state().View(21).HasLabel(issue.LabelDuplicate) {
		t.Fatalf("closed issue stood for new work: %+v", f.state().View(21))
	}
}

// Reject rewriting the issue, selecting before the section is present or
// asking for the missing section every pass.
func TestIngestWaitsForDoneWhen(t *testing.T) {
	f := newIngestion(t)
	i := handIssue(20)
	i.Body = "Read leases from disk."
	f.add(i)
	f.ingest()
	f.ingest()
	if got := f.state().View(20); got.Body != i.Body || len(got.Labels) != 0 || f.selectedForIngest(20) {
		t.Fatalf("issue without criteria changed: %+v", got)
	}
	if len(f.commentsOn(20, "## Done when")) != 1 || len(f.state().Writes) != 1 {
		t.Fatalf("expected one request comment: %q", f.state().Writes)
	}
	f.edit(func(st *githubtest.State) {
		st.Update(20, func(i *github.Issue) { i.Body += "\n\n## Done when\n\nThe parser rejects truncated leases." })
	})
	f.ingest()
	if !f.selectedForIngest(20) || !f.state().View(20).HasLabel(issue.LabelTask) {
		t.Fatalf("updated issue not selected: %+v", f.state().View(20))
	}
}

// Reject treating an empty selection filter as admission before intake.
func TestIngestWaitsWithoutSelectionLabels(t *testing.T) {
	f := newIngestion(t)
	f.s.config().Issues.Labels = nil
	i := handIssue(20)
	i.Body = "Read leases from disk."
	f.add(i)
	f.ingest()
	if f.selectedForIngest(20) {
		t.Fatal("selected a hand issue without criteria")
	}
	f.edit(func(st *githubtest.State) {
		st.Update(20, func(i *github.Issue) { i.Body += "\n\n## Done when\n\nThe parser rejects truncated leases." })
	})
	f.ingest()
	if !f.selectedForIngest(20) {
		t.Fatal("intake did not admit the completed issue")
	}
}
