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
		Number: n,
		State:  "open",
		User:   github.User{Login: "a"},
		Title:  "Parse the lease file",
		Body:   "Read leases from disk and reject malformed entries.\n\n## Done when\n\nThe lease parser rejects a truncated entry.",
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

// Reject closing a well-formed issue in favour of an earlier issue that is
// still awaiting its acceptance criteria.
func TestIngestDoesNotMatchWaitingIssue(t *testing.T) {
	f := newFixture(t)
	f.record()
	first := handIssue(20)
	first.Body = "Read leases from disk and reject malformed entries.\n\nThe lease parser rejects a truncated entry."
	f.add(first)
	f.intake.Ingest(t.Context())
	if !f.recorded(20, "## Done when") || f.selected(20) {
		t.Fatal("first issue should be waiting for acceptance criteria")
	}
	f.add(handIssue(21))
	f.intake.Ingest(t.Context())
	if !f.selected(21) || f.state().View(21).HasLabel(issue.LabelDuplicate) {
		t.Fatalf("waiting issue stood for well-formed work: %+v", f.state().View(21))
	}
	if f.selected(20) {
		t.Fatal("earlier issue was selected without acceptance criteria")
	}
}

// Reject dropping trusted issues from the duplicate corpus merely because
// the maintainer has excluded them from selection.
func TestIngestMatchesExcludedIssue(t *testing.T) {
	f := newFixture(t)
	f.record()
	first := handIssue(20)
	first.Labels = []github.Label{{Name: "kindling/skip"}}
	f.add(first)
	f.add(handIssue(21))
	f.intake.Ingest(t.Context())
	got := f.state().View(21)
	if got.State != "closed" || !got.HasLabel(issue.LabelDuplicate) || f.selected(21) {
		t.Fatalf("hand-worked issue did not stand for its duplicate: %+v", got)
	}
	if f.writes("POST issues/20/labels") != 0 || f.writes("PATCH issues/20") != 0 ||
		!f.recorded(21, "#21 repeats this issue") || !f.recorded(21, `"destination":20`) {
		t.Fatalf("unexpected writes to excluded issue: %q", f.state().Writes)
	}
	before := len(f.state().Writes)
	f.intake.Ingest(t.Context())
	if len(f.state().Writes) != before {
		t.Fatalf("repeat wrote %q", f.state().Writes[before:])
	}
}
