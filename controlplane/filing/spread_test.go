package filing

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

func measuredReview(t *testing.T, id, title string, window bool, candidates ...string) SpreadReview {
	t.Helper()
	evidence := &roles.ArchitectureContext{Window: window}
	answer := roles.SpreadAnswer{
		Decision:   "issue",
		Reason:     "Two callers repeat this decision.",
		Obligation: "Choose the deadline.",
		NextEdit:   "Changing the deadline requires changing each caller.",
		Cost:       "Sharing the calculation adds a dependency but removes repeated edits.",
		Correction: &roles.SpreadCorrection{
			Title:          title,
			Kind:           "task",
			Change:         "Share the calculation and preserve both defaults.",
			Acceptance:     "Each caller applies the deadline when a request expires.",
			Planning:       "direct",
			PlanningReason: "The boundary and callers are known.",
		},
	}
	for _, candidate := range candidates {
		e := roles.SpreadEvidence{ID: candidate, Sites: map[string]string{"1": "client.go", "2": "worker.go"}}
		if window {
			e.Measure = roles.SpreadHot
			e.Sites = nil
			e.WindowSites = map[string]roles.SpreadEvidenceSite{
				"1": {Path: "client.go", Commit: "first-commit"},
				"2": {Path: "client.go", Commit: "second-commit"},
			}
		}
		evidence.Candidates = append(evidence.Candidates, e)
		answer.Candidates = append(answer.Candidates, roles.SpreadCitation{Candidate: candidate, Evidence: []string{"1", "2"}})
	}
	return SpreadReview{ID: id, Evidence: evidence, RequiredSection: "Done when", Answers: []roles.SpreadAnswer{answer}}
}

func (f *fixture) fileSpread(source int, item github.Issue, review SpreadReview) (map[string]SpreadOutcome, time.Duration) {
	f.t.Helper()
	result, after, err := f.filer.FileSpread(f.t.Context(), source, item, review)
	if err != nil {
		f.t.Fatal(err)
	}
	return result, after
}

// Rejects filing per candidate, generating a new key when citations are
// reordered, and losing a grouped correction after an uncertain create.
func TestSpreadFilingRecoversGroupedHead(t *testing.T) {
	f := setup(t, 0)
	f.targetExtra = namedScope
	f.loadFields()
	item := github.Issue{Number: home, Labels: map[string]github.Attribution{"area/core": {}}}
	review := measuredReview(t, "merged-head", "Share timeout selection @operator", false, "edit", "decision")
	f.api.Mu.Lock()
	f.api.IssueOutcomes = []string{"closed"}
	f.api.Mu.Unlock()
	if got, after := f.fileSpread(source, item, review); after <= 0 ||
		got["edit"] != (SpreadOutcome{State: SpreadPending}) || got["edit"] != got["decision"] {
		t.Fatalf("initial result = %+v, %s", got, after)
	} else {
		f.now = f.now.Add(after)
	}
	slices.Reverse(review.Answers[0].Candidates)
	f.reopen(0)
	want := SpreadOutcome{State: SpreadFiled, Issue: 100}
	for range 2 {
		got, after := f.fileSpread(source, item, review)
		if len(got) != 2 || got["edit"] != want || got["decision"] != want || after != 0 {
			t.Fatalf("recovered result = %+v, %s", got, after)
		}
	}
	f.requireMilestones(0)
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	post := f.api.Created[0]
	if !slices.Equal(f.api.Writes, []string{"issue", "parent-100"}) ||
		!slices.Equal(post.Labels, []string{"task", issues.NoPlanLabel, "area/Core"}) ||
		f.api.Parents[100] != (github.IssueRef{Repository: testRepo, Number: epic}) ||
		f.api.FieldValues[100]["Priority"] != "p1" {
		t.Fatalf("unexpected correction placement: %+v, writes %v", post, f.api.Writes)
	}
	for _, want := range []string{"client.go", "worker.go", "removes repeated edits", "**Done when:** Each caller", "Filed from #90."} {
		if !strings.Contains(post.Body, want) {
			t.Errorf("correction should contain %q: %s", want, post.Body)
		}
	}
	if strings.Contains(post.Title, "@operator") {
		t.Errorf("unsafe title %q", post.Title)
	}
}

// Rejects changing the standing issue, losing an intake match for a group,
// or accepting reported coverage that has closed or become an epic.
func TestSpreadFilingCoverageAndIntakeMatch(t *testing.T) {
	f := setup(t, 0)
	item := github.Issue{Number: home}
	review := measuredReview(t, "review", "Share timeout selection", false, "edit", "decision")
	draft, err := review.draft("fixture", review.Answers[0], "p1", nil)
	if err != nil {
		t.Fatal(err)
	}
	f.seed(21, draft, 1, time.Time{})
	f.api.Mu.Lock()
	f.api.Issues[0].Labels, f.api.Issues[0].Milestone = []string{"custom"}, 13
	f.api.FieldValues[21] = map[string]string{"Priority": "p0"}
	f.api.Mu.Unlock()
	got, _ := f.fileSpread(source, item, review)
	want := SpreadOutcome{State: SpreadFiled, Issue: 21}
	if len(got) != 2 || got["edit"] != want || got["decision"] != want {
		t.Fatalf("intake match = %+v", got)
	}

	review.ID = "reported-coverage"
	number := 21
	review.Answers[0].CoveredBy, review.Answers[0].Correction = &number, nil
	for i := range review.Evidence.Candidates {
		review.Evidence.Candidates[i].Matches = map[int]bool{number: true}
	}
	got, _ = f.fileSpread(source, item, review)
	want = SpreadOutcome{State: SpreadCovered, Issue: 21}
	if len(got) != 2 || got["edit"] != want || got["decision"] != want {
		t.Fatalf("reported coverage = %+v", got)
	}
	f.api.Mu.Lock()
	existing := f.api.Issues[0]
	gotPriority := f.api.FieldValues[21]["Priority"]
	f.api.Issues[0].State = "CLOSED"
	f.api.Mu.Unlock()
	if existing.Body != draft.Body.Markdown() || existing.Title != draft.Title.Markdown() ||
		existing.Milestone != 13 || !slices.Equal(existing.Labels, []string{"custom"}) || gotPriority != "p0" {
		t.Fatalf("standing issue changed: %+v, priority %s", existing, gotPriority)
	}
	got, _ = f.fileSpread(source, item, review)
	want = SpreadOutcome{State: SpreadDeferred}
	if len(got) != 2 || got["edit"] != want || got["decision"] != want {
		t.Fatalf("closed coverage = %+v", got)
	}
	f.api.Mu.Lock()
	f.api.Issues[0].State, f.api.Issues[0].IssueType = "OPEN", "Epic"
	f.api.Mu.Unlock()
	got, _ = f.fileSpread(source, item, review)
	if len(got) != 2 || got["edit"] != want || got["decision"] != want {
		t.Fatalf("epic coverage = %+v", got)
	}
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if len(f.api.Created) != 0 || !slices.Equal(f.api.Writes, []string{"comment-21"}) {
		t.Fatalf("coverage should only allow the intake match comment: %v", f.api.Writes)
	}
}

func TestMayCoverSpread(t *testing.T) {
	cfg := target.Config{Labels: target.Labels{Exclude: []string{"excluded"}}}
	for _, tt := range []struct {
		name  string
		issue github.Issue
		want  bool
	}{
		{name: "open task", issue: github.Issue{State: "OPEN", Type: "Task"}, want: true},
		{name: "closed task", issue: github.Issue{State: "CLOSED", Type: "Task"}},
		{name: "open epic", issue: github.Issue{State: "OPEN", Type: "Epic"}},
		{name: "excluded issue", issue: github.Issue{State: "OPEN", Labels: map[string]github.Attribution{"excluded": {}}}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := MayCoverSpread(cfg, tt.issue); got != tt.want {
				t.Errorf("MayCoverSpread = %t, want %t", got, tt.want)
			}
		})
	}
}

// Rejects bypassing a slot already allotted to ordinary found work, and
// confusing a release cap with a refusal that would hold the control issue.
func TestSpreadFilingReleaseCapAndRefusal(t *testing.T) {
	f := setup(t, 0)
	f.targetExtra = namedScope + fmt.Sprintf(foundReleaseConfig, 2, 2)
	f.loadFields()
	f.openRelease("current", 8, release.Working)
	ordinary := makeDraft(t, "lamp", "Turn on the lamp", "The room becomes bright.")
	f.file(Batch{Source: source, Home: home, Found: true, Drafts: []Draft{ordinary}})
	review := measuredReview(t, "release-window", "Share timeout selection", true, "hot-client")
	got, after := f.fileSpread(home, github.Issue{}, review)
	if got["hot-client"] != (SpreadOutcome{State: SpreadFiled, Issue: 101}) || after != 0 {
		t.Fatalf("admitted window = %+v, %s", got, after)
	}
	f.api.Mu.Lock()
	f.api.Issues[1].State, f.api.Issues[1].ClosedAt = "CLOSED", f.now
	f.api.Mu.Unlock()
	review.ID = "later-window"
	got, after = f.fileSpread(home, github.Issue{}, review)
	if got["hot-client"] != (SpreadOutcome{State: SpreadCapped}) || after != 0 {
		t.Fatalf("capped result = %+v, %s", got, after)
	}
	work, err := f.store.FoundWork(t.Context(), "current")
	if err != nil || work.Filed != 2 || work.Joined != 1 || len(work.OverLimit) != 1 ||
		work.OverLimit[0].Source != home || !issues.ValidDraftKey(work.OverLimit[0].Key) {
		t.Fatalf("found work = %+v, %v", work, err)
	}
	refused := measuredReview(t, "obsolete-section", "Overhaul rule lookup", true, "hot-client")
	refused.RequiredSection = "Old acceptance section"
	got, after = f.fileSpread(home, github.Issue{}, refused)
	if got["hot-client"] != (SpreadOutcome{State: SpreadRefused}) || after != 0 {
		t.Fatalf("refused result = %+v, %s", got, after)
	}
	f.reopen(0)
	replayed, _ := f.fileSpread(home, github.Issue{}, refused)
	if !maps.Equal(got, replayed) {
		t.Fatalf("refusal was lost across restart: %+v", replayed)
	}
	f.requireMilestones(0, 8)
	f.api.Mu.Lock()
	defer f.api.Mu.Unlock()
	if !slices.Equal(f.api.Writes, []string{"issue", "parent-100", "issue"}) {
		t.Errorf("unfiled window produced writes: %v", f.api.Writes)
	}
}

// Rejects raising a hold or repeating an advisory create after a definitive
// refusal or after exhausting observations for an uncertain create.
func TestSpreadFilingHeadCreateRefusal(t *testing.T) {
	for _, ending := range []string{"missing", "refused"} {
		t.Run(ending, func(t *testing.T) {
			f := setup(t, 0)
			f.loadFields()
			f.api.Mu.Lock()
			f.api.IssueOutcomes = []string{ending}
			f.api.Mu.Unlock()
			review := measuredReview(t, "unfiled", "Share timeout selection", false, "edit")
			item := github.Issue{Number: home}
			want := SpreadOutcome{State: SpreadRefused}
			for range 10 {
				got, after := f.fileSpread(source, item, review)
				if after > 0 {
					f.now = f.now.Add(after)
					continue
				}
				if got["edit"] != want {
					t.Fatalf("create outcome = %+v", got)
				}
				f.reopen(0)
				replay, _ := f.fileSpread(source, item, review)
				if replay["edit"] != want {
					t.Fatalf("replayed create outcome = %+v", replay)
				}
				f.api.Mu.Lock()
				defer f.api.Mu.Unlock()
				if !slices.Equal(f.api.Writes, []string{"issue"}) {
					t.Fatalf("unfiled correction produced extra writes: %v", f.api.Writes)
				}
				return
			}
			t.Fatal("create refusal did not settle")
		})
	}
}
