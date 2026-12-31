package architecturereview

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/control"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/internal/githubtest"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
)

type filingAdmission struct{}

func (filingAdmission) IssueAdmitted(context.Context, github.Issue, string) (bool, error) {
	return true, nil
}

// Rejects using the control issue as a home, scoping a window's identity
// solely to its source or candidate, or filing for an unmerged head.
func TestSpreadFilingReviewSources(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "store.db")
	const repo = "o/r"
	if _, err := controlplane.Init(ctx, path, repo, false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(ctx, path, repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	config := `
[commands]
check = ["test"]
timeout = "1m"
[scope]
milestone = "next"
[priority]
field = "Priority"
options = ["p0"]
[labels]
task = ["task"]
design = ["design"]
spike = ["spike"]
bug = ["bug"]
area_prefix = "area/"
[intake]
required_section = "Acceptance"
strong_floor = 1.0
`
	if err := store.RecordTarget([]byte(config), "current"); err != nil {
		t.Fatal(err)
	}
	const source = 17
	api, client := githubtest.New(t)
	api.Mu.Lock()
	api.Parents[source] = github.IssueRef{Number: 19, Repository: repo}
	api.Milestones = []githubtest.TestMilestone{{Number: 9, Title: "next"}}
	api.Issues = []githubtest.TestIssue{
		{
			PostedIssue: githubtest.PostedIssue{Number: source, Title: "Control", Labels: []string{"area/core"}, Milestone: 9},
			State:       "OPEN",
			AuthorID:    githubtest.AppID,
		},
		{
			PostedIssue: githubtest.PostedIssue{Number: 19, Title: "Architecture epic"},
			State:       "OPEN",
			IssueType:   issues.EpicType,
		},
	}
	api.Mu.Unlock()
	holds, err := decisions.New(store, decisions.NewAppGitHub(client, func(int) string { return "" }), nil, decisions.Config{Prefix: issues.ToolPrefix})
	if err != nil {
		t.Fatal(err)
	}
	filer, err := filing.New(store, client, github.NewCache(client, nil, nil), filingAdmission{}, holds, filing.Config{})
	if err != nil {
		t.Fatal(err)
	}
	candidate := roles.SpreadEvidence{ID: "same-crossing", Measure: roles.SpreadHot, Sites: map[string]string{"a": "first", "b": "second"}}
	answer := func(word string) roles.SpreadAnswer {
		return roles.SpreadAnswer{
			Candidates: []roles.SpreadCitation{{Candidate: candidate.ID, Evidence: []string{"a", "b"}}},
			Decision:   "issue",
			Reason:     word,
			Obligation: word,
			NextEdit:   word,
			Cost:       word,
			Correction: &roles.SpreadCorrection{Title: word, Kind: "design", Change: word, Acceptance: word},
		}
	}
	review := filing.SpreadReview{
		ID:              "first-window",
		Evidence:        &roles.ArchitectureContext{Window: true, Candidates: []roles.SpreadEvidence{candidate}},
		RequiredSection: "Acceptance",
		Answers:         []roles.SpreadAnswer{answer("astronomy")},
	}
	if _, _, err := FileWindow(ctx, store, filer, review); err == nil {
		t.Fatal("window accepted without a checkpoint")
	}
	checkpoint, err := control.Read(ctx, store)
	if err != nil {
		t.Fatal(err)
	}
	checkpoint.Issue.Checkpoint(time.Now(), source)
	if err := checkpoint.Save(ctx, store, "", "test control issue"); err != nil {
		t.Fatal(err)
	}
	for i, word := range []string{"astronomy", "buoyancy"} {
		review.Answers = []roles.SpreadAnswer{answer(word)}
		got, after, err := FileWindow(ctx, store, filer, review)
		if got[candidate.ID] != (filing.SpreadOutcome{State: filing.SpreadFiled, Issue: 100 + i}) || after != 0 || err != nil {
			t.Fatalf("window %d = %+v, %s, %v", i, got, after, err)
		}
		review.ID = "second-window"
	}
	review.Evidence.Window = false
	review.Evidence.Candidates[0].Measure = ""
	review.Answers = []roles.SpreadAnswer{answer("quartz")}
	item := github.Issue{Number: source}
	pr := github.PR{Number: 53}
	if _, _, err := FileHead(ctx, filer, pr, item, review); err == nil {
		t.Fatal("open PR accepted for filing")
	}
	pr.Merged = true
	got, after, err := FileHead(ctx, filer, pr, item, review)
	if got[candidate.ID] != (filing.SpreadOutcome{State: filing.SpreadFiled, Issue: 102}) || after != 0 || err != nil {
		t.Fatalf("merged head = %+v, %s, %v", got, after, err)
	}
	api.Mu.Lock()
	defer api.Mu.Unlock()
	if !slices.Equal(api.Writes, []string{"issue", "issue", "issue", "parent-102"}) {
		t.Fatalf("writes = %v", api.Writes)
	}
	var markers []string
	for i, posted := range api.Created {
		origin := "#17."
		if i == 2 {
			origin = "#53."
		}
		if posted.Milestone != 0 || len(posted.Fields) != 0 || !slices.Equal(posted.Labels, []string{"design"}) ||
			!strings.Contains(posted.Body, "**Acceptance:**") || !strings.Contains(posted.Body, "Filed from "+origin) {
			t.Errorf("unexpected correction %+v", posted)
		}
		marker, ok := issues.MarkerKey(posted.Body, issues.ToolPrefix, filing.OriginKind)
		if !ok || slices.Contains(markers, marker) {
			t.Errorf("missing or repeated origin marker for issue %d", posted.Number)
		}
		markers = append(markers, marker)
	}
}
