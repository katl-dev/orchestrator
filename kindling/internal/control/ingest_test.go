package control

import (
	"context"
	"testing"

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

func newIngestion(t *testing.T) *fixture {
	t.Helper()
	f := newFiling(t)
	f.s.config().Issues.Exclude = []string{"kindling/skip"}
	f.edit(func(st *githubtest.State) { st.ListGraph = true })
	return f
}

func (f *fixture) ingest() {
	f.t.Helper()
	f.s.intake.Ingest(context.Background())
}

func (f *fixture) selectedForIngest(n int) bool {
	i := f.state().View(n)
	return i.State == "open" && f.s.works.Selects(i) && f.s.works.SelectsIndependently(i)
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

// Reject treating an empty selection filter as admission before intake, which
// intake and selection only get right when the loop joins them.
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
