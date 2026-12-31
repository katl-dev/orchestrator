package control

import (
	"math/rand/v2"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func trialFixture(t *testing.T) (*fixture, issue.FiledReviewFollowUp) {
	t.Helper()
	f := newFixture(t, issue.LabelTask)
	cfg := *f.s.config()
	cfg.Roles = map[string]config.RoleSpec{config.RoleRiskJudge: {Profiles: []string{"fixture"}}}
	cfg.Risk.Label = "risk"
	f.s.cfg.Store(&cfg)
	f.edit(func(s *githubtest.State) {
		s.Issue.Title = "Keep a checked lease"
		s.Issue.Body = "The retry loses the lease.\n\n**Done when:** A retry keeps the checked lease."
	})
	i := f.state().Issue
	return f, issue.FiledReviewFollowUp{
		SourcePR: 81,
		Key:      "finding",
		Revision: filing.Revision(i.Title, i.Body),
		Origin:   issue.ReviewFollowUpOrigin{Head: "review-head", Round: 2, Finding: 3, At: ledger.Location{Path: "a.txt", Line: 2}},
	}
}

// Reject inferring provenance, treating temporary waits as ready, ignoring
// existing work, or using a matcher other than the diff's Git pathspecs.
func TestPlanningTrialEligibility(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*fixture, *issue.Document, *config.Config)
		want string
	}{
		{
			"changed body",
			func(f *fixture, _ *issue.Document, _ *config.Config) {
				f.edit(func(s *githubtest.State) { s.Issue.Body += "\nChanged requirement." })
			},
			"changed-revision",
		},
		{
			"changed title",
			func(f *fixture, _ *issue.Document, _ *config.Config) {
				f.edit(func(s *githubtest.State) { s.Issue.Title = "New title" })
			},
			"changed-revision",
		},
		{
			"risk label",
			func(f *fixture, _ *issue.Document, _ *config.Config) {
				f.edit(func(s *githubtest.State) { s.Issue.Labels = append(s.Issue.Labels, github.Label{Name: "risk"}) })
			},
			"risk-label",
		},
		{
			"explicit route",
			func(f *fixture, _ *issue.Document, _ *config.Config) {
				f.edit(func(s *githubtest.State) {
					s.Issue.Labels = append(s.Issue.Labels, github.Label{Name: issue.LabelNoPlan})
				})
			},
			"explicit-route",
		},
		{
			"risk judge disabled",
			func(_ *fixture, _ *issue.Document, cfg *config.Config) {
				cfg.Roles = nil
			},
			"risk-judge-disabled",
		},
		{
			"earlier attempt",
			func(_ *fixture, d *issue.Document, _ *config.Config) {
				d.Ledger.Attempts = []ledger.Attempt{{Role: config.RolePlanner, Outcome: ledger.OutcomeStopped}}
			},
			"prior-attempt",
		},
		{
			"earlier plan",
			func(_ *fixture, d *issue.Document, _ *config.Config) {
				d.Plans = []issue.DisplayRecord[issue.Plan]{{}}
			},
			"prior-plan",
		},
		{
			"closed pull request",
			func(f *fixture, _ *issue.Document, _ *config.Config) {
				f.edit(func(s *githubtest.State) {
					s.PR = githubtest.OpenPR("earlier", false)
					s.PR.State, s.PR.Head.Ref = "closed", issue.BranchName(7)
				})
			},
			"prior-pr",
		},
		{
			"pathspec match",
			func(f *fixture, d *issue.Document, cfg *config.Config) {
				f.repo.Commit("main", map[string]string{"src/nested/child.go": "package p\n"}, "new file at cited site")
				d.FiledReviewFollowUps[0].Origin.At = ledger.Location{Path: "src/nested/child.go", Line: 1}
				cfg.Risk.Paths = []string{"src/*.go"}
			},
			"risk-path",
		},
		{
			"pathspec exclusion covers the site",
			func(_ *fixture, _ *issue.Document, cfg *config.Config) {
				cfg.Risk.Paths = []string{"*.txt", ":(exclude,literal)a.txt"}
			},
			"assigned",
		},
		{
			"missing site",
			func(_ *fixture, d *issue.Document, _ *config.Config) {
				d.FiledReviewFollowUps[0].Origin.At.Path = "deleted.txt"
			},
			"site-missing",
		},
		{
			"file too short",
			func(_ *fixture, d *issue.Document, _ *config.Config) {
				d.FiledReviewFollowUps[0].Origin.At.Line = 4
			},
			"site-missing",
		},
		{
			"additional sites recorded at filing",
			func(_ *fixture, d *issue.Document, _ *config.Config) {
				d.FiledReviewFollowUps[0].Origin.Exclusion = "additional-sites"
			},
			"additional-sites",
		},
		{
			"incomplete provenance",
			func(_ *fixture, d *issue.Document, _ *config.Config) {
				d.FiledReviewFollowUps[0].Origin.Finding = 0
			},
			"missing-review-provenance",
		},
		{
			"matched filing",
			func(_ *fixture, d *issue.Document, _ *config.Config) {
				d.FiledReviewFollowUps[0].Exclusion = "matched-issue"
			},
			"matched-issue",
		},
		{
			"legacy issue",
			func(_ *fixture, d *issue.Document, _ *config.Config) {
				d.FiledReviewFollowUps = nil
			},
			"",
		},
		{
			"blocked with judge disabled",
			func(f *fixture, _ *issue.Document, cfg *config.Config) {
				cfg.Roles = nil
				f.edit(func(s *githubtest.State) {
					s.Blockers = []github.Issue{{Number: 91, State: "open"}}
					s.Issue.Dependencies.BlockedBy = 1
				})
			},
			"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, source := trialFixture(t)
			doc := issue.Document{FiledReviewFollowUps: []issue.FiledReviewFollowUp{source}}
			cfg := *f.s.config()
			tc.edit(f, &doc, &cfg)
			f.s.cfg.Store(&cfg)
			f.seed(func(d *issue.Document) { *d = doc })
			if err := f.s.store.ActivatePlanningTrial(time.Now()); err != nil {
				t.Fatal(err)
			}
			if err := f.s.reconcile(t.Context(), 7); err != nil {
				t.Fatal(err)
			}
			o, err := f.s.reader.Read(t.Context(), 7)
			if err != nil {
				t.Fatal(err)
			}
			got := ""
			if d := o.Trial.Decision; d != nil {
				got = d.Exclusion
				if d.Arm != "" {
					got = "assigned"
				}
			}
			if got != tc.want || (o.Trial.Decision != nil) != (tc.want != "") {
				t.Fatalf("trial decision = %+v, want %q", o.Trial.Decision, tc.want)
			}
			if tc.want != "assigned" && o.Trial.State.Next != 0 {
				t.Fatalf("ineligible issue used a trial place: %+v", o.Trial.State)
			}
		})
	}
}

// Reject recording a fetch failure as an exclusion or dispatching a planner
// while the trial decision is still missing.
func TestPlanningTrialRetriesUnreadSiteBeforeDispatch(t *testing.T) {
	f, source := trialFixture(t)
	f.seed(func(d *issue.Document) { d.FiledReviewFollowUps = []issue.FiledReviewFollowUp{source} })
	if err := f.s.store.ActivatePlanningTrial(time.Now()); err != nil {
		t.Fatal(err)
	}
	f.s.config().Roles[config.RolePlanner] = config.RoleSpec{Profiles: []string{"fixture"}}
	f.s.setSlots(1)
	mirror := f.repo.WS.Mirror()
	f.repo.Run(mirror, "config", "remote.origin.url", filepath.Join(t.TempDir(), "missing-origin"))
	err := f.s.reconcile(t.Context(), 7)
	if err == nil || !strings.Contains(err.Error(), "fetch default branch for planning trial") {
		t.Fatalf("reconcile with missing origin = %v, want trial fetch error", err)
	}
	o, err := f.s.reader.Read(t.Context(), 7)
	if err != nil || o.Trial.Decision != nil || o.Trial.State.Next != 0 {
		t.Fatalf("trial after fetch failure = %+v, %v", o.Trial, err)
	}
	counts, err := f.s.store.TrialExclusions()
	if err != nil || len(counts) != 0 {
		t.Fatalf("exclusions after fetch failure = %v, %v", counts, err)
	}
	f.s.mu.Lock()
	running := f.s.running[7] != nil
	f.s.mu.Unlock()
	doc := f.document()
	if running || len(doc.Running) != 0 || len(doc.Ledger.Attempts) != 0 {
		t.Fatalf("work after fetch failure: job running = %t, running attempts = %v, ledger = %v", running, doc.Running, doc.Ledger.Attempts)
	}

	f.repo.Run(mirror, "config", "remote.origin.url", f.repo.Origin)
	// Keep the recovered pass at assignment without running a planner.
	f.s.setSlots(0)
	if err := f.s.reconcile(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
	o, err = f.s.reader.Read(t.Context(), 7)
	if err != nil || o.Trial.Decision == nil || o.Trial.Decision.Arm == "" || o.Trial.Decision.Position != 1 || o.Trial.State.Next != 1 {
		t.Fatalf("assignment after fetch recovery = %+v, %v", o.Trial, err)
	}
}

// Reject forgetting an exclusion after a label is removed, and
// routing a direct assignment as an implement action in production.
func TestPlanningTrialRemembersDecisionsWithoutChangingRoute(t *testing.T) {
	f, source := trialFixture(t)
	f.seed(func(d *issue.Document) { d.FiledReviewFollowUps = []issue.FiledReviewFollowUp{source} })
	if err := f.s.reconcile(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
	o, err := f.s.reader.Read(t.Context(), 7)
	if err != nil || o.Trial.Decision != nil || o.Trial.State.Enrolling() {
		t.Fatalf("trial on production startup = %+v, %v", o.Trial, err)
	}
	now := time.Now
	if err := f.s.store.ActivatePlanningTrial(now()); err != nil {
		t.Fatal(err)
	}

	original := f.state().Issue
	f.edit(func(s *githubtest.State) {
		s.Issue.Labels = append(s.Issue.Labels, github.Label{Name: issue.LabelNoPlan})
	})
	if err := f.s.reconcile(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
	f.edit(func(s *githubtest.State) { s.Issue = original })
	if err := f.s.reconcile(t.Context(), 7); err != nil {
		t.Fatal(err)
	}
	o, err = f.s.reader.Read(t.Context(), 7)
	if err != nil || o.Trial.Decision == nil || o.Trial.Decision.Exclusion != "explicit-route" || o.Trial.State.Next != 0 {
		t.Fatalf("decision after label removal = %+v, %v", o.Trial, err)
	}
	counts, err := f.s.store.TrialExclusions()
	if err != nil || len(counts) != 1 || counts["explicit-route"] != 1 {
		t.Fatalf("exclusions = %v, %v", counts, err)
	}

	// Leave the last place of this fixture's block direct.
	random := rand.NewPCG(1, 2)
	for n := 20; n < 29; n++ {
		if _, err := f.s.store.DecidePlanningTrial(n, now, random, func(issue.Document) (issue.FiledReviewFollowUp, string, bool) {
			return source, "", true
		}); err != nil {
			t.Fatal(err)
		}
	}
	next := original
	next.Number = 8
	f.add(next)
	if err := f.s.store.Edit(8, func(d *issue.Document) { d.FiledReviewFollowUps = []issue.FiledReviewFollowUp{source} }); err != nil {
		t.Fatal(err)
	}
	if err := f.s.reconcile(t.Context(), 8); err != nil {
		t.Fatal(err)
	}
	o, err = f.s.reader.Read(t.Context(), 8)
	if err != nil || o.Trial.Decision == nil || o.Trial.Decision.Arm != "direct" || o.Trial.Decision.Position != 10 {
		t.Fatalf("direct assignment = %+v, %v", o.Trial, err)
	}
	row, ok := f.s.statuses.Of(8)
	if !ok || row.Action != decide.ActPlan.String() {
		t.Fatalf("routing after direct assignment = %+v", row)
	}
	if err := f.s.store.StopPlanningTrial("failed default checks"); err != nil {
		t.Fatal(err)
	}
	o, err = f.s.reader.Read(t.Context(), 8)
	if err != nil || o.Trial.State.SafetyStop != "failed default checks" ||
		o.Trial.Decision == nil || o.Trial.Decision.Arm != "direct" {
		t.Fatalf("trial observation after stop = %+v, %v", o.Trial, err)
	}
}
