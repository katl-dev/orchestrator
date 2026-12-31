package control

import (
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	reviewpolicy "github.com/katl-dev/orchestrator/review"
	"github.com/katl-dev/orchestrator/roles"
)

const makeNit = "sed -i '1s/^line/Line/' a.go"

func nitFixture(t *testing.T, h *scriptedReviewer) (*fixture, string) {
	t.Helper()
	f, head := reviewFixture(t, h, false, "")
	f.s.setSlots(1)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.s.config().Roles[config.RoleImplementer] = config.RoleSpec{Profiles: []string{"two/c/low", "two/d/low"}}
	f.s.config().Roles[config.RoleRechecker] = config.RoleSpec{Profiles: []string{"two/c/low", "two/d/low"}}
	f.edit(func(st *githubtest.State) { st.TrackPR = true })
	f.record(decidetest.DoneRow(config.RoleImplementer, decidetest.WithProfile("two/d/low"), decidetest.WithHead(head), decidetest.WithStarted(time.Now()), func(a *ledger.Attempt) { a.Session = "author-session" }))
	return f, head
}

func requireNitFiling(t *testing.T, f *fixture, head string, titles ...string) {
	t.Helper()
	f.edit(func(st *githubtest.State) {
		st.PR.Head.SHA, st.PR.State, st.PR.Merged = head, "closed", true
	})
	f.must()
	var got []string
	for _, ghIssue := range f.created() {
		got = append(got, ghIssue.Title)
	}
	slices.Sort(got)
	slices.Sort(titles)
	if !slices.Equal(got, titles) {
		t.Fatalf("filed %q, want %q", got, titles)
	}
}

// Reject merging before nits settle, testing a different head than the one
// pushed, re-reviewing the edit, and replacing the author or review follow-ups
// with the optional implementer's result, or replacing the original author's
// decision account during a cosmetic rewrite.
func TestNitEditCarriesApprovalAndFollowUps(t *testing.T) {
	raw := jobstest.ReviewResultJSON(ledger.OutcomeApprove, jobstest.NitAt("a.go", 1), jobstest.FollowUpAt("a.go", 2, filingtest.LeaseDraft()))
	unwanted := filingtest.TableDraft()
	unwanted.Key, unwanted.Title = "unwanted-nit-draft", "An unrelated nit draft"
	h := &scriptedReviewer{
		results: []string{raw, jobstest.ConfirmReview(raw), doneResult(t, unwanted)},
		scripts: []string{"", "", makeNit + "\necho 'another line in the same file' >> a.go"},
	}
	f, start := nitFixture(t, h)
	implementer := f.s.config().Roles[config.RoleImplementer]
	implementer.Paths = []string{"**/*.go"}
	f.s.config().Roles[config.RoleImplementer] = implementer
	author := f.lastAttempt(config.RoleImplementer)
	decisions := []roles.DecisionGroup{{
		Decision: "Use the new lease kind",
		Sites: []roles.DecisionSite{
			{Path: "a.go", Line: 1},
			{Path: "a.go", Line: 2},
			{Path: "a.go", Line: 3},
		},
	}}
	f.seed(func(d *issue.Document) {
		d.AddAttemptDrafts(7, author, []issue.Draft{filingtest.TableDraft()})
		d.Ledger.Attempts[len(d.Ledger.Attempts)-1].Decisions = decisions
	})
	if err := f.runReview(); err != nil {
		t.Fatal(err)
	}
	requireNext(t, f, decide.ActNits)
	if githubtest.MergeRequested(f.state()) {
		t.Fatal("merged with unsettled nits")
	}
	f.must()
	f.s.inflight.Wait()
	fixed := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7))
	if fixed == start || !strings.HasPrefix(f.repo.Run(f.repo.Origin, "show", fixed+":a.go"), "Line 1\n") {
		t.Fatalf("nit edit was not pushed: %s", fixed)
	}
	if f.repo.Run(f.repo.Origin, "show", "-s", "--format=%P%n%B", fixed) != f.repo.Run(f.repo.Origin, "show", "-s", "--format=%P%n%B", start) {
		t.Fatal("nit edit must amend the last commit and keep its message")
	}
	edit := f.lastAttempt(config.RoleImplementer)
	if !edit.Nit || edit.Head != fixed || edit.From != start || len(h.specs) != 3 ||
		!strings.Contains(h.specs[2].Brief, `"text":"line 1"`) || !strings.Contains(h.specs[2].Brief, `"replace":["Line 1"]`) {
		t.Fatalf("expected one implementer attempt with the nit list, got %+v after %d launches", edit, len(h.specs))
	}
	if got := f.document().Ledger.FollowUpAttempts(); len(got) != 1 || !got[0].Started.Equal(author.Started) {
		t.Fatalf("follow-up attempts = %+v, want the original author", got)
	}
	if got := f.document().Ledger.AuthorDecisions(fixed); !reflect.DeepEqual(got, decisions) {
		t.Fatalf("decision account = %+v, want original author's %+v", got, decisions)
	}
	if edit.Decisions == nil || len(edit.Decisions) != 0 {
		t.Fatalf("nit attempt account = %+v, want an empty list", edit.Decisions)
	}
	reviews := f.postedReviews()
	if len(reviews) != 2 || reviews[1].Nits.Status != issue.NitMade || reviews[1].Family != reviews[0].Family || reviews[1].Author != reviews[0].Author {
		t.Fatalf("want the original approval carried to the nit head, got %+v", reviews)
	}
	requireNext(t, f, decide.ActMerge)
	f.must()
	if f.mergedHead() != fixed {
		t.Fatalf("merged %s, want nit head %s", f.mergedHead(), fixed)
	}
	requireNitFiling(t, f, fixed, filingtest.LeaseDraft().Title, filingtest.TableDraft().Title)
}

func requireDroppedNit(t *testing.T, f *fixture, head, why string) {
	t.Helper()
	reviews := f.postedReviews()
	r := reviews[len(reviews)-1]
	if r.Head != head || r.Nits.Status != issue.NitDropped || !strings.Contains(r.Nits.Reason, why) {
		t.Fatalf("review = %+v, want dropped nits on %s with reason %q", r, head, why)
	}
	finding := r.Findings[0]
	location := fmt.Sprintf("`%s:%d`", finding.Path, finding.Line)
	for _, c := range f.state().Comments[70] {
		if strings.Contains(c.Body, "### Dropped nits") &&
			strings.Contains(c.Body, location) && strings.Contains(c.Body, why) &&
			strings.Contains(c.Body, finding.Body) {
			return
		}
	}
	t.Fatalf("the review comment is missing the dropped nit or its reason: %+v", f.state().Comments[70])
}

func (f *fixture) seedPendingNit(head string) {
	f.t.Helper()
	finding := jobstest.NitAt("a.go", 1)
	finding.Disposition = reviewpolicy.Nit
	f.seedReview(issue.Review{Head: head, Verdict: ledger.OutcomeApprove, Profile: "two/c/low", Findings: []issue.Finding{finding}, Nits: issue.ReviewNits{Status: issue.NitPending}})
}
