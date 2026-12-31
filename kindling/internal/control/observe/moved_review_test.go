package observe

import (
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/consolidation"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/fix"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/implement"
	reviewjob "github.com/katl-dev/orchestrator/kindling/internal/control/jobs/review"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/risk"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/scout"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selfupdate"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	"github.com/katl-dev/orchestrator/review/spread"
)

// movedReviewRead observes issue 7 with an open pull request whose head adds
// the file at path, as the document and the labels say.
type movedReviewRead struct {
	issueLabels, prLabels []string
	path                  string
	judge, queue          bool
	doc                   func(head string) issue.Document
}

func (r movedReviewRead) observe(t *testing.T) (Observation, func(Observation) decide.Action) {
	t.Helper()
	repo := gitwstest.NewRepo(t)
	head := repo.Commit(issue.BranchName(7), map[string]string{r.path: "changed\n"}, "change")
	cfg := &config.Config{
		Architecture: config.Architecture{Code: []string{"**/*.go"}, MinAdded: 1},
		Risk:         config.Risk{Paths: []string{"risky/"}, Label: "risk"},
		Issues:       config.Issues{DesignLabel: "kind/design"},
		Roles:        map[string]config.RoleSpec{},
		Spread:       spread.Defaults(),
		Merge:        config.Merge{Queue: r.queue},
	}
	if r.judge {
		cfg.Roles[config.RoleRiskJudge] = config.RoleSpec{Profiles: []string{"one/a/low"}}
	}
	pr := githubtest.OpenPR(head, true)
	pr.Head.Ref = issue.BranchName(7)
	for _, l := range r.prLabels {
		pr.Labels = append(pr.Labels, github.Label{Name: l})
	}
	_, gh := controltest.NewGitHub(t, &githubtest.State{
		Issue:        decidetest.OpenIssue(r.issueLabels...),
		PR:           pr,
		MergeQueueOn: r.queue,
	})
	get := func() *config.Config { return cfg }
	log := slog.New(slog.DiscardHandler)
	trusts := func(login string) bool { return login == "me" }
	ref := func() string { return "origin/main" }
	rd := &Reader{
		Config:        get,
		Log:           log,
		GitHub:        gh,
		Git:           repo.WS,
		Trusts:        trusts,
		DefaultRef:    ref,
		DefaultBranch: func() string { return "main" },
		Filer:         filing.New(filing.Deps{Config: get, Log: log, GitHub: gh, Repo: func() string { return gh.Repo }, Trusts: trusts, Store: controltest.OpenStore(t, filepath.Join(t.TempDir(), "s"))}),
		Updates:       selfupdate.New(get, log, repo.WS, ref),
		Consolidation: consolidation.New(get, ref, log, repo.WS, gh, nil, trusts),
	}
	var doc issue.Document
	if r.doc != nil {
		doc = r.doc(head)
	}
	v, err := gh.Observe(t.Context(), 7, issue.BranchName(7))
	if err != nil {
		t.Fatal(err)
	}
	o, err := rd.observeIssueState(t.Context(), v, doc)
	if err != nil {
		t.Fatal(err)
	}
	derive := func(o Observation) decide.Action {
		c := decide.Cascade{Jobs: decide.Jobs{
			Implement: &implement.Job{},
			Fix:       &fix.Job{},
			Scout:     &scout.Job{},
			Risk:      &risk.Job{},
			Review:    &reviewjob.Job{},
		}}
		c.Rules = decide.RulesFrom(cfg, "main")
		c.Rules.Limits = decidetest.Limits
		c.Rules.NoRequirementJudge, c.Rules.NoDiagnoser = false, false
		return c.Derive(o.Facts)
	}
	return o, derive
}

func movedReviewDoc(reviews func(head string) []issue.Review, attempts func(head string) []ledger.Attempt) func(string) issue.Document {
	return func(head string) issue.Document {
		var d issue.Document
		if attempts != nil {
			d.Ledger.Attempts = attempts(head)
		}
		if reviews != nil {
			d.EditPR(70, func(p *issue.PullRequestRecords) {
				for _, r := range reviews(head) {
					issue.AddRecord(&p.Reviews, r, 70, "review", "review")
				}
			})
		}
		return d
	}
}

// Each mark selects the risky-change reviewer on its own, even for a head with
// an ordinary approval. Only a mark of the judge's can be handed back, and only
// before a risky-change review.
func TestRiskMarksSelectTheReviewer(t *testing.T) {
	approval := func(risky bool) func(string) []issue.Review {
		return func(head string) []issue.Review {
			return []issue.Review{{Head: head, Verdict: ledger.OutcomeApprove, Risky: risky}}
		}
	}
	for _, tc := range []struct {
		name     string
		read     movedReviewRead
		role     string
		reviewed bool
	}{
		{name: "path", read: movedReviewRead{path: "risky/x.txt", judge: true}, role: config.RoleRiskyReviewer},
		{name: "issue label", read: movedReviewRead{path: "x.txt", judge: true, issueLabels: []string{"risk"}}, role: config.RoleRiskyReviewer},
		{name: "PR label", read: movedReviewRead{path: "x.txt", judge: true, prLabels: []string{"risk"}}, role: config.RoleRiskyReviewer},
		{name: "no mark, no judge configured", read: movedReviewRead{path: "x.txt"}, role: config.RoleReviewer},
		{name: "ordinary approval of a marked head", read: movedReviewRead{path: "x.txt", issueLabels: []string{"risk"}, doc: movedReviewDoc(approval(false), nil)}, role: config.RoleRiskyReviewer},
		{name: "risky approval of a marked head", read: movedReviewRead{path: "x.txt", issueLabels: []string{"risk"}, doc: movedReviewDoc(approval(true), nil)}, role: config.RoleRiskyReviewer, reviewed: true},
		{
			name: "later risky round",
			read: movedReviewRead{
				path:  "x.txt",
				judge: true,
				doc: movedReviewDoc(
					func(string) []issue.Review {
						return []issue.Review{{Head: "earlier", Verdict: ledger.OutcomeChanges, Risky: true}}
					},
					func(string) []ledger.Attempt {
						return []ledger.Attempt{decidetest.ReviewRow(config.RoleRiskJudge, ledger.OutcomeRisky, "earlier")}
					},
				),
			},
			role: config.RoleRiskyReviewer,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o, derive := tc.read.observe(t)

			if o.ReviewRole() != tc.role || o.Returnable() || o.RiskUnjudged {
				t.Errorf("role %s, returnable %t, unjudged %t; want %s, neither", o.ReviewRole(), o.Returnable(), o.RiskUnjudged, tc.role)
			}
			if got := o.Review != nil && o.Review.Head == o.PR.Head.SHA; got != tc.reviewed {
				t.Errorf("head reviewed = %t, want %t", got, tc.reviewed)
			}
			want := decide.ActReview
			if tc.reviewed {
				want = decide.ActMerge
			}
			if act := derive(o); act.Kind != want {
				t.Errorf("derive = %s (%s), want %s", act.Kind, act.Reason, want)
			}
		})
	}
}

// Reject choosing review by label, skipping risk or architecture observation,
// dropping a rejection, and treating legacy or abandoned work as a code head.
func TestRelabelledTaskKeepsCodeReview(t *testing.T) {
	for _, tc := range []struct {
		name, path, verdict         string
		designer, legacy, abandoned bool
		reviewer                    string
		next                        decide.ActionKind
	}{
		{name: "unreviewed", path: "app/change.txt", reviewer: config.RoleReviewer, next: decide.ActJudgeRisk},
		{name: "code to scout", path: "app/change.go", reviewer: config.RoleReviewer, next: decide.ActScout},
		{name: "risk path with ordinary approval", path: "risky/change.txt", verdict: ledger.OutcomeApprove, reviewer: config.RoleRiskyReviewer, next: decide.ActReview},
		{name: "rejected", path: "app/change.txt", verdict: ledger.OutcomeChanges, reviewer: config.RoleReviewer, next: decide.ActImplement},
		{name: "designer head", path: "risky/change.go", designer: true, reviewer: config.RoleDesignReviewer, next: decide.ActReview},
		{name: "legacy designer head", path: "risky/change.go", legacy: true, reviewer: config.RoleDesignReviewer, next: decide.ActReview},
		{name: "approved designer head", path: "risky/change.go", designer: true, verdict: ledger.OutcomeApprove, reviewer: config.RoleDesignReviewer, next: decide.ActQueue},
		{name: "fresh design after abandoned task", path: "risky/change.go", designer: true, abandoned: true, reviewer: config.RoleDesignReviewer, next: decide.ActReview},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var reviews func(string) []issue.Review
			if tc.verdict != "" {
				reviews = func(head string) []issue.Review { return []issue.Review{{Head: head, Verdict: tc.verdict}} }
			}
			attempts := func(head string) []ledger.Attempt {
				author := decidetest.Implemented(head, 1)
				if tc.designer {
					author = decidetest.DesignDone(head)
				} else if !tc.legacy {
					author.Turns = []ledger.ExecutionEvidence{{}}
				}
				if !tc.abandoned {
					return []ledger.Attempt{author}
				}
				old := decidetest.Implemented("abandoned", 1)
				old.Turns = []ledger.ExecutionEvidence{{}}
				return []ledger.Attempt{old, author}
			}
			read := movedReviewRead{
				path:        tc.path,
				judge:       true,
				queue:       true,
				issueLabels: []string{"kind/design"},
				doc:         movedReviewDoc(reviews, attempts),
			}

			o, derive := read.observe(t)

			if o.AuthorRole() != config.RoleDesigner || o.ReviewRole() != tc.reviewer {
				t.Errorf("author = %s, reviewer = %s, want designer and %s", o.AuthorRole(), o.ReviewRole(), tc.reviewer)
			}
			if lane, ok := decide.LaneEntry(o.Facts); tc.next != decide.ActQueue && (!ok || lane.InLane) {
				t.Errorf("lane = %+v, want an open pull request outside the lane", lane)
			}
			if act := derive(o); act.Kind != tc.next {
				t.Errorf("derive = %s (%s), want %s", act.Kind, act.Reason, tc.next)
			}
		})
	}
}
