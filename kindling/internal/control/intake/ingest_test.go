package intake

import (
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

// Reject filtering by kind alone, admitting outsiders or re-ingesting filings.
func TestIngestLeavesOtherIssuesAlone(t *testing.T) {
	f := newFixture(t)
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
	f.intake.Ingest(t.Context())
	if len(f.state().Writes) != 0 {
		t.Fatalf("unexpected writes %q", f.state().Writes)
	}
}

// Reject skipping a partially labelled task on the retry.
func TestIngestRecoversPartialLabels(t *testing.T) {
	f := newFixture(t)
	f.add(handIssue(20))
	f.edit(func(st *githubtest.State) { st.FailAt = 2 })
	f.intake.Ingest(t.Context())
	if !f.state().View(20).HasLabel(issue.LabelTask) || f.state().View(20).HasLabel("kindling") {
		t.Fatalf("expected partial labels, got %+v", f.state().View(20))
	}
	// An already decided distinct task stays distinct even when a match
	// arrives while the remaining label write is pending.
	match := handIssue(21)
	match.Labels = []github.Label{{Name: issue.LabelTask}, {Name: "kindling"}}
	f.add(match)
	f.reopenStore()
	f.intake.Ingest(t.Context())
	if !f.state().View(20).HasLabel("kindling") || f.writes("POST issues/20/labels") != 3 {
		t.Fatalf("partial labels not recovered: %q", f.state().Writes)
	}
}

// Reject closing new work on the strength of a closed match.
func TestIngestRecentClosedMatch(t *testing.T) {
	f := newFixture(t)
	closed := handIssue(20)
	now := time.Now()
	closed.State, closed.ClosedAt = "closed", &now
	f.add(closed)
	f.add(handIssue(21))
	f.intake.Ingest(t.Context())
	if got := f.state().View(21); !got.HasLabel(issue.LabelTask) || !got.HasLabel("kindling") || got.HasLabel(issue.LabelDuplicate) {
		t.Fatalf("closed issue stood for new work: %+v", f.state().View(21))
	}
}
