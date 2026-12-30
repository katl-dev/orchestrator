package prlabels_test

import (
	"log/slog"
	"path/filepath"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/prlabels"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Rejects recording a copy after adding it, which a lost response would leave
// unowned, and removing a label without confirming that kindling added it.
func TestCopyIsRecordedBeforeItIsAddedAndRemovedOnlyIfOurs(t *testing.T) {
	dir := t.TempDir()
	file := filepath.Join(dir, "state.json")
	st := &githubtest.State{PR: githubtest.OpenPR("abc", false), FailOn: "POST issues/70/labels", Lost: true}
	st.Save(file)

	docs := store.New(dir)
	if _, _, err := docs.Create("o/r"); err != nil {
		t.Fatal(err)
	}
	if _, err := docs.Open("o/r"); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = docs.Close() })
	gh, err := github.New("o/r", githubtest.App(t), githubtest.GitHub{File: file}, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	labels := prlabels.New(gh, docs, func() config.Issues { return config.Issues{} }, func() string { return "kindling" })
	observed := func(issueLabels ...string) observe.Observation {
		t.Helper()
		i := github.Issue{Number: 7, State: "open"}
		for _, l := range issueLabels {
			i.Labels = append(i.Labels, github.Label{Name: l})
		}
		d, err := docs.Load(7)
		if err != nil {
			t.Fatal(err)
		}
		pr := githubtest.LoadState(file).PR
		return observe.Observation{
			Facts:       decide.Facts{Snapshot: issue.Snapshot{Issue: i, PR: pr}},
			LabelCopies: d.PullRequests[70].Labels,
		}
	}
	recorded := func() []string {
		t.Helper()
		d, err := docs.Load(7)
		if err != nil {
			t.Fatal(err)
		}
		return d.PullRequests[70].Labels
	}

	o := observed("area/x")
	o.PR.Number = 70
	if err := labels.Mirror(t.Context(), o); err == nil {
		t.Fatal("lost add response was not reported")
	}
	if got := recorded(); !slices.Equal(got, []string{"area/x"}) {
		t.Fatalf("records after lost add = %v", got)
	}

	// The maintainer takes the label off and puts it back, so it is theirs.
	st = githubtest.LoadState(file)
	st.PR.Labels = nil
	st.AddPRLabel("area/x", "maintainer")
	st.Save(file)
	if err := labels.Mirror(t.Context(), observed()); err != nil {
		t.Fatal(err)
	}
	if !githubtest.LoadState(file).PR.HasLabel("area/x") || len(recorded()) != 0 {
		t.Fatalf("labels = %+v, records = %v, want the maintainer's label kept and no record", githubtest.LoadState(file).PR.Labels, recorded())
	}
}
