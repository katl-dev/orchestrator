package observe

import (
	"log/slog"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/consolidation"
	"github.com/katl-dev/orchestrator/kindling/internal/control/controltest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selfupdate"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// movedFileObserve observes issue 7, whose pull request merged at head h1, as
// the document says.
func movedFileObserve(t *testing.T, st *githubtest.State, doc issue.Document) Observation {
	t.Helper()
	_, gh := controltest.NewGitHub(t, st)
	log := slog.New(slog.DiscardHandler)
	cfg := &config.Config{Issues: config.Issues{DesignLabel: "kind/design"}}
	configured := func() *config.Config { return cfg }
	trusts := func(login string) bool { return login == "me" }
	ref := func() string { return "origin/main" }
	rd := &Reader{
		Config:        configured,
		Log:           log,
		GitHub:        gh,
		Trusts:        trusts,
		Filer:         filing.New(filing.Deps{Config: configured, Log: log, GitHub: gh, Repo: func() string { return gh.Repo }, Trusts: trusts, Store: controltest.OpenStore(t, t.TempDir())}),
		Updates:       selfupdate.New(configured, log, nil, ref),
		Consolidation: consolidation.New(configured, ref, log, nil, gh, nil, trusts),
	}
	v, err := gh.Observe(t.Context(), 7, issue.BranchName(7))
	if err != nil {
		t.Fatal(err)
	}
	o, err := rd.observeIssueState(t.Context(), v, doc)
	if err != nil {
		t.Fatal(err)
	}
	return o
}

func movedFileMerged(number int, head string) *githubtest.State {
	pr := &github.PR{Number: number, State: "closed", Merged: true}
	pr.Head.Ref, pr.Head.SHA = issue.BranchName(7), head
	return &githubtest.State{Issue: decidetest.OpenIssue(), PR: pr}
}

func movedFileDrafts(started time.Time, drafts ...issue.Draft) issue.DisplayRecord[issue.AttemptDrafts] {
	return issue.DisplayRecord[issue.AttemptDrafts]{Value: issue.AttemptDrafts{Started: started, Drafts: drafts}}
}

func movedFileReviews(reviews ...issue.Review) map[int]issue.PullRequestRecords {
	var records issue.PullRequestRecords
	for _, r := range reviews {
		records.Reviews = append(records.Reviews, issue.DisplayRecord[issue.Review]{Value: r})
	}
	return map[int]issue.PullRequestRecords{70: records}
}

func movedFileApproval(head string, followUp issue.Draft) issue.Review {
	return issue.Review{
		Head:     head,
		Verdict:  ledger.OutcomeApprove,
		Findings: []issue.Finding{jobstest.NitAt("a.go", 4), jobstest.FollowUpAt("a.go", 1, followUp)},
	}
}

func movedFileNamed(d issue.Draft, key, title string) issue.Draft {
	d.Key, d.Title = key, title
	return d
}

func movedFileTitles(drafts []issue.Draft) []string {
	var titles []string
	for _, d := range drafts {
		titles = append(titles, d.Title)
	}
	return titles
}

// The merged head selects one rewrite chain. A newer implementer, a
// disconnected fixer, or an unchanged plan application cannot replace it.
func TestMergedFollowUpsFollowTheWriterAndConnectedFixers(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 12, 5, h, 0, 0, 0, time.UTC) }
	a, b, c := filingtest.LeaseDraft(), filingtest.TableDraft(), filingtest.BudgetDraft()
	d := movedFileNamed(filingtest.LeaseDraft(), "renew-leases", "Renew expiring leases")
	doc := issue.Document{
		Ledger: ledger.Ledger{Attempts: []ledger.Attempt{
			decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("authored"), decidetest.WithStarted(at(9))),
			decidetest.RebasedRow("authored", "rebased"),
			decidetest.DoneRow(config.RoleFixer, decidetest.WithFrom("rebased"), decidetest.WithHead("fixed"), decidetest.WithStarted(at(10))),
			decidetest.DoneRow(config.RoleFixer, decidetest.WithFrom("unrelated"), decidetest.WithHead("other-fix"), decidetest.WithStarted(at(11))),
			decidetest.DoneRow(config.RoleFixer, decidetest.WithFrom("fixed"), decidetest.WithHead("h1"), decidetest.WithStarted(at(12))),
			decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("h1"), decidetest.WithStarted(at(13)), func(a *ledger.Attempt) { a.Unchanged = true }),
			decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("newer"), decidetest.WithStarted(at(14))),
		}},
		Drafts: []issue.DisplayRecord[issue.AttemptDrafts]{
			movedFileDrafts(at(9), a),
			movedFileDrafts(at(10), b),
			movedFileDrafts(at(11), movedFileNamed(a, "other-fix", "Disconnected fix")),
			movedFileDrafts(at(12), c, d),
			movedFileDrafts(at(13), movedFileNamed(b, "plan-only", "Unchanged plan application")),
			movedFileDrafts(at(14), movedFileNamed(c, "later-change", "Later change")),
		},
	}

	got := movedFileTitles(movedFileObserve(t, movedFileMerged(70, "h1"), doc).MergedDrafts())

	if want := []string{a.Title, b.Title, c.Title, d.Title}; !slices.Equal(got, want) {
		t.Errorf("merged drafts %q, want %q", got, want)
	}
}

// Wrong implementations: taking an earlier review's follow-ups, or another
// head's, or filing a nit.
func TestOnlyTheLastReviewOfTheMergedHeadIsFiled(t *testing.T) {
	x, y, z := movedFileNamed(filingtest.LeaseDraft(), "x", "X"), movedFileNamed(filingtest.TableDraft(), "y", "Y"), movedFileNamed(filingtest.BudgetDraft(), "z", "Z")
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	doc := issue.Document{
		Ledger:       ledger.Ledger{Attempts: []ledger.Attempt{decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("h1"), decidetest.WithStarted(started))}},
		Drafts:       []issue.DisplayRecord[issue.AttemptDrafts]{movedFileDrafts(started, filingtest.LeaseDraft())},
		PullRequests: movedFileReviews(movedFileApproval("h0", x), movedFileApproval("h1", y), movedFileApproval("h1", z)),
	}

	got := movedFileTitles(movedFileObserve(t, movedFileMerged(70, "h1"), doc).MergedDrafts())

	if want := []string{filingtest.LeaseDraft().Title, z.Title}; !slices.Equal(got, want) {
		t.Errorf("merged drafts %q, want %q", got, want)
	}
}

// An unrecorded head still owes its own review's follow-ups, and earlier
// authors' drafts are unassigned unless a completion already filed them.
func TestUnrecordedMergedHeadAssignsNoAuthorDrafts(t *testing.T) {
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	older := decidetest.DoneRow(config.RoleImplementer, decidetest.WithHead("older"), decidetest.WithStarted(started))
	completed := ledger.Attempt{Role: ledger.RoleKindling, Outcome: ledger.OutcomeCompleted, Completion: &ledger.Completion{PR: 69}, Started: started.Add(time.Hour)}
	for _, tc := range []struct {
		name       string
		attempts   []ledger.Attempt
		unassigned []string
	}{
		{"earlier follow-ups", []ledger.Attempt{older}, []string{filingtest.LeaseDraft().Title}},
		{"completed follow-ups", []ledger.Attempt{older, completed}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			doc := issue.Document{
				Ledger:       ledger.Ledger{Attempts: tc.attempts},
				Drafts:       []issue.DisplayRecord[issue.AttemptDrafts]{movedFileDrafts(started, filingtest.LeaseDraft())},
				PullRequests: movedFileReviews(movedFileApproval("h1", filingtest.TableDraft()), movedFileApproval("later", filingtest.BudgetDraft())),
			}

			o := movedFileObserve(t, movedFileMerged(70, "h1"), doc)

			if got := movedFileTitles(o.UnassignedDrafts); !slices.Equal(got, tc.unassigned) {
				t.Errorf("unassigned %q, want %q", got, tc.unassigned)
			}
			if got := movedFileTitles(o.MergedDrafts()); !slices.Equal(got, []string{filingtest.TableDraft().Title}) {
				t.Errorf("merged drafts %q, want only the merged head's review", got)
			}
		})
	}
}

// A completed delivery's pull request, plan and drafts cannot become active
// work again.
func TestReopenedDeliveryStartsFresh(t *testing.T) {
	started := time.Date(2026, 12, 5, 9, 0, 0, 0, time.UTC)
	for _, role := range []string{config.RoleImplementer, config.RoleDesigner, config.RoleInvestigator} {
		t.Run(role, func(t *testing.T) {
			doc := issue.Document{
				Ledger: ledger.Ledger{Attempts: []ledger.Attempt{
					decidetest.DoneRow(config.RolePlanner, decidetest.WithStarted(started)),
					decidetest.DoneRow(role, decidetest.WithHead("h1"), decidetest.WithStarted(started.Add(time.Second))),
					{Role: ledger.RoleKindling, Outcome: ledger.OutcomeCompleted, Completion: &ledger.Completion{PR: 70}, Started: started.Add(time.Minute)},
				}},
				Drafts: []issue.DisplayRecord[issue.AttemptDrafts]{movedFileDrafts(started.Add(time.Second), filingtest.LeaseDraft())},
			}
			issue.AddRecord(&doc.Plans, issue.Plan{Started: started, Text: "Old guidance"}, 7, "plan", "Old guidance")

			o := movedFileObserve(t, movedFileMerged(70, "h1"), doc)

			if o.PR != nil || o.Plan != nil || o.Replan != nil || o.Drafts != nil || len(o.FollowUps) != 0 || o.Investigation != nil {
				t.Fatalf("previous delivery is still active: PR %v, plan %v, replan %v, drafts %v %v", o.PR, o.Plan, o.Replan, o.Drafts, o.FollowUps)
			}
		})
	}
}

// Wrong implementation: filing the drafts of an earlier attempt of a design.
func TestMergedDesignTakesTheMergedAttemptsDrafts(t *testing.T) {
	at := func(h int) time.Time { return time.Date(2026, 12, 5, h, 0, 0, 0, time.UTC) }
	first, second := decidetest.DesignDone("h0"), decidetest.DesignDone("h1")
	first.Started, second.Started = at(9), at(10)
	doc := issue.Document{
		Ledger: ledger.Ledger{Attempts: []ledger.Attempt{first, second}},
		Drafts: []issue.DisplayRecord[issue.AttemptDrafts]{
			movedFileDrafts(at(9), filingtest.LeaseDraft()),
			movedFileDrafts(at(10), filingtest.TableDraft()),
		},
	}
	st := movedFileMerged(70, "h1")
	st.Issue = decidetest.OpenIssue("kind/design")

	o := movedFileObserve(t, st, doc)

	if got := movedFileTitles(o.MergedDrafts()); !o.Design() || !slices.Equal(got, []string{filingtest.TableDraft().Title}) {
		t.Errorf("design %t, merged drafts %q, want the second attempt's", o.Design(), got)
	}
}
