package stage_test

import (
	"bytes"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func boardDisplay(t *testing.T, logs *bytes.Buffer, mapped bool) (githubtest.GitHub, *stage.Display) {
	t.Helper()
	i := githubtest.Labelled(7)
	i.State = "open"
	g, gh := controltest.NewGitHub(t, &githubtest.State{Issue: i, PR: githubtest.OpenPR("h1", false)})
	cfg := &config.Config{}
	if mapped {
		cfg.IssueStatus = config.IssueStatus{Waiting: "Todo", InProgress: "In Progress", InReview: "In Review"}
	}
	return g, stage.New(func() *config.Config { return cfg }, slog.New(slog.NewTextHandler(logs, nil)), gh)
}

// Replacing the entire label set would silently release holds and erase
// labels the maintainer added.
func TestPRStageReconciles(t *testing.T) {
	var logs bytes.Buffer
	g, display := boardDisplay(t, &logs, false)
	pr := func() *github.PR { return g.State().PR }
	names := func() []string {
		var names []string
		for _, l := range pr().Labels {
			names = append(names, l.Name)
		}
		return names
	}
	const stale, approval = stage.Prefix + "Ready to merge", stage.Prefix + "Needs approval"
	g.Edit(func(st *githubtest.State) {
		st.PR.Labels = []github.Label{{Name: "keep"}, {Name: stale}}
		st.FailOn = "POST issues/70/labels"
	})

	// A failed add must not have removed the only visible stage.
	if err := display.ShowPR(t.Context(), pr(), stage.NeedsApproval); err == nil {
		t.Fatal("expected the failed add to be reported")
	}
	if !pr().HasLabel(stale) {
		t.Fatalf("labels after a failed add: %v", names())
	}
	if err := display.ShowPR(t.Context(), pr(), stage.NeedsApproval); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names(), []string{"keep", approval}) || g.State().RepositoryLabels[approval] != "d1242f" {
		t.Fatalf("after repair: %v", names())
	}
	writes := len(g.State().Writes)
	if err := display.ShowPR(t.Context(), pr(), stage.NeedsApproval); err != nil {
		t.Fatal(err)
	}
	if len(g.State().Writes) != writes {
		t.Fatalf("repeated writes: %v", g.State().Writes[writes:])
	}
	g.Edit(func(st *githubtest.State) {
		st.PR.Labels = append(st.PR.Labels, github.Label{Name: issue.LabelActionNeeded})
	})
	if err := display.ShowPR(t.Context(), pr(), ""); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(names(), []string{"keep", issue.LabelActionNeeded}) {
		t.Fatalf("with no stage: %v", names())
	}
}

// A stage added to the PR display must also get a board bucket.
func TestBoardStatusCoversPRStages(t *testing.T) {
	var logs bytes.Buffer
	g, display := boardDisplay(t, &logs, true)
	check := func(shown string) {
		t.Helper()
		g.Edit(func(st *githubtest.State) { st.IssueStatusID = "" })
		display.ShowIssue(t.Context(), 7, shown, false)
		ok := g.State().IssueStatusID != ""
		if ok != (shown != "" && shown != "Action needed") {
			t.Errorf("stage %q: mapped = %t", shown, ok)
		}
	}
	for kind := decide.ActionKind(0); kind < decide.ActCount; kind++ {
		check(decide.ShownStage(decide.Facts{}, decide.Action{Kind: kind}))
	}
	for _, stage := range []string{"Needs approval", "Waiting for build", "Running CI", "Queued", "Waiting for CI", "Waiting to merge"} {
		check(decide.ShownStage(decide.Facts{}, decide.Action{Kind: decide.ActWait, WaitStage: stage}))
	}
	check(decide.ShownStage(decide.Facts{Conflict: true}, decide.Action{Kind: decide.ActRebase}))
	check(decide.ShownStage(decide.Facts{Snapshot: issue.Snapshot{Issue: decidetest.OpenIssue(issue.LabelActionNeeded)}}, decide.Action{Kind: decide.ActRecordHold}))
	check("Diagnosis")
}

// A failed update is display-only: it is logged and the next one repairs it.
func TestIssueStatusWriteFailure(t *testing.T) {
	var logs bytes.Buffer
	g, display := boardDisplay(t, &logs, true)
	g.Edit(func(st *githubtest.State) {
		st.IssueStatusID = "option-Todo"
		st.FailOn = "status update"
	})
	display.ShowIssue(t.Context(), 7, stage.Planning, false)
	if !strings.Contains(logs.String(), "level=WARN msg=\"show issue status\"") || g.State().IssueStatusID != "option-Todo" {
		t.Fatalf("status %q, log %s", g.State().IssueStatusID, logs.String())
	}
	display.ShowIssue(t.Context(), 7, stage.Planning, false)
	if got := g.State().IssueStatusID; got != "option-In Progress" {
		t.Fatalf("status after retry = %q", got)
	}
}

// A preview schema failure must not stop work or cache missing status IDs.
func TestIssueStatusPreviewUnavailable(t *testing.T) {
	for name, outage := range map[string]func(*githubtest.State, bool){
		"schema error":    func(st *githubtest.State, on bool) { st.StatusSchemaError = on },
		"null connection": func(st *githubtest.State, on bool) { st.StatusUnavailable = on },
	} {
		t.Run(name, func(t *testing.T) {
			var logs bytes.Buffer
			g, display := boardDisplay(t, &logs, true)
			g.Edit(func(st *githubtest.State) { outage(st, true) })
			if err := display.CheckIssueStatus(t.Context()); err != nil {
				t.Fatal(err)
			}
			display.ShowIssue(t.Context(), 7, stage.Planning, false)
			if slices.Contains(g.State().Writes, "status update") {
				t.Fatal("wrote a status without resolved options")
			}
			g.Edit(func(st *githubtest.State) { outage(st, false) })
			display.ShowIssue(t.Context(), 7, stage.Planning, false)
			if got := g.State().IssueStatusID; got != "option-In Progress" {
				t.Fatalf("status after the outage = %q", got)
			}
		})
	}
}

// A disabled mapping must make no status calls at all.
func TestIssueStatusDisabled(t *testing.T) {
	var logs bytes.Buffer
	g, display := boardDisplay(t, &logs, false)
	if err := display.CheckIssueStatus(t.Context()); err != nil {
		t.Fatal(err)
	}
	display.ShowIssue(t.Context(), 7, stage.Planning, false)
	if slices.ContainsFunc(g.State().Writes, func(w string) bool { return strings.HasPrefix(w, "status ") }) {
		t.Fatalf("writes %v", g.State().Writes)
	}
}
