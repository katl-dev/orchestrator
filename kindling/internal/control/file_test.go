package control

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

const note = "_Opened by a test._"

// newFiling is a fixture for filing from issue 7, which has an ID so that
// issues can be linked to it.
func newFiling(t *testing.T, labels ...string) *fixture {
	t.Helper()
	return setupFiling(newFixture(t, labels...))
}

func newSerialFiling(t *testing.T, labels ...string) *fixture {
	t.Helper()
	return setupFiling(newSerialFixture(t, labels...))
}

func setupFiling(f *fixture) *fixture {
	f.s.config().Limits.FiledDrafts = 20
	f.s.config().Issues = config.Issues{Labels: []string{"kindling"}, DesignLabel: "kind/design", SpikeLabel: "kind/spike"}
	f.edit(func(st *githubtest.State) { st.Issue.ID = 7000 })
	return f
}

// fileDrafts files drafts from issue 7.
func (f *fixture) fileDrafts(drafts ...issue.Draft) ([]filing.Standing, error) {
	return f.s.filer.File(context.Background(), 7, 7, note, drafts)
}

func (f *fixture) mustFile(drafts ...issue.Draft) []filing.Standing {
	f.t.Helper()
	got, err := f.fileDrafts(drafts...)
	if err != nil {
		f.t.Fatal(err)
	}
	return got
}

func isRefusal(err error) bool {
	var r filing.Refusal
	return errors.As(err, &r)
}

func (f *fixture) parentOf(n int) int { return f.s.gh.ParentOf(f.state().View(n)) }

func (f *fixture) triaged(started time.Time, action, title, body string) ledger.Attempt {
	return decidetest.TriageRow(ledger.Triage{Action: action, Title: title, Body: body, Reason: "needs it"}, decidetest.WithStarted(started))
}

var triageStart = time.Date(2026, 12, 5, 1, 2, 3, 456789000, time.UTC)

// A lost dependency-write response leaves the newly filed blocker excluded
// from selection. Its home must remain runnable to finish the filing.
func TestTriageFilingResumesThroughResync(t *testing.T) {
	f := newFiling(t, "kindling")
	f.addEpic(30)
	f.edit(func(st *githubtest.State) {
		st.Issue.User.Login = "me"
		st.Parent = 30
		st.FailOn, st.Lost = postPrerequisite, true
		st.ListGraph = true
	})
	d := filingtest.LeaseDraft()
	f.record(f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body))
	if err := f.reconcile(); err == nil || !slices.Equal(f.state().Edges[7], []int{100}) {
		t.Fatalf("expected a lost dependency write: %v, edges %v", err, f.state().Edges)
	}
	f.reopenStore()
	f.s.resetScheduler()
	ctx := context.Background()
	f.s.resync(ctx)
	selected := f.selection()
	if selected[100] || !f.s.queued(7) {
		t.Fatalf("unverified blocker selected or home idle: %v", selected)
	}
	f.must()
	f.s.resync(ctx)
	selected = f.selection()
	if !selected[100] || len(f.created()) != 1 {
		t.Fatalf("replay did not schedule the verified blocker: %v", selected)
	}
	if pending, err := f.s.store.PendingFiling(30); err != nil || pending {
		t.Fatalf("destination reservation after replay = %t, %v", pending, err)
	}
}

// Reject keeping an abandoned triage registration after its home closes.
// The draft must become schedulable and the destination epic closable.
func TestResyncReleasesClosedHomeFiling(t *testing.T) {
	f := newFiling(t, "kindling")
	f.addEpic(30)
	f.edit(func(st *githubtest.State) {
		st.Issue.User.Login = "me"
		st.Parent = 30
		st.SubIssues = map[int][]github.Issue{30: {st.Issue}}
		st.FailOn = postPrerequisite
		st.ListGraph = true
	})
	d := filingtest.LeaseDraft()
	f.record(f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body))
	if err := f.reconcile(); err == nil || isRefusal(err) || len(f.created()) != 1 || f.parentOf(100) != 30 {
		t.Fatalf("expected interrupted filing after placement: %v, writes %v", err, f.state().Writes)
	}
	ctx := context.Background()
	f.s.resync(ctx)
	o, err := f.s.reader.Read(ctx, 30)
	selected := f.selection()
	if err != nil || decide.Parent(o.Facts).Reason != "parent: waiting for filing to finish" || selected[100] {
		t.Fatalf("interrupted filing not reserved: %v, %v, selection %v", decide.Parent(o.Facts), err, selected)
	}
	f.edit(func(st *githubtest.State) { st.Issue.State = "closed" })
	f.reopenStore()
	// Reject releasing an abandoned home before its state has been read.
	f.edit(func(st *githubtest.State) { st.FailOn = "GET issues/7" })
	f.s.resync(ctx)
	if pending, err := f.s.store.PendingFiling(30); err != nil || !pending || f.state().FailOn != "" {
		t.Fatalf("reservation after failed home read = %t, %v, failure remaining %q", pending, err, f.state().FailOn)
	}
	// A failed recent PR page read must not prevent release of this home.
	f.edit(func(st *githubtest.State) {
		st.FailOn = "GET pulls?state=closed&sort=updated&direction=desc&per_page=100"
	})
	f.s.resync(ctx)
	if pending, err := f.s.store.PendingFiling(30); err != nil || pending || f.state().FailOn != "" {
		t.Fatalf("reservation after failed closed PR read = %t, %v, failure remaining %q", pending, err, f.state().FailOn)
	}
	f.s.resync(ctx)
	o, err = f.s.reader.Read(ctx, 30)
	selected = f.selection()
	if err != nil || decide.Parent(o.Facts).Reason == "parent: waiting for filing to finish" || !selected[100] {
		t.Fatalf("abandoned filing still reserved: %v, %v, selection %v", decide.Parent(o.Facts), err, selected)
	}
	f.edit(func(st *githubtest.State) {
		st.Update(100, func(i *github.Issue) { i.State = "closed" })
		st.SubIssues[30] = []github.Issue{st.Issue, st.View(100)}
	})
	if err := f.s.reconcile(ctx, 30); err != nil {
		t.Fatal(err)
	}
	if f.state().View(30).State != "closed" {
		t.Fatal("epic did not close after all sub-issues closed")
	}
}

// Reject releasing every registration with a closed home. A merged pull
// request with unfinished filing must retain it until recovery verifies it.
func TestResyncPreservesClosedHomeFilingRecovery(t *testing.T) {
	t.Run("recent page", func(t *testing.T) { testResyncPreservesClosedHomeFilingRecovery(t, false) })
	t.Run("off page", func(t *testing.T) { testResyncPreservesClosedHomeFilingRecovery(t, true) })
}

// offPageGitHub hides the home's PR from the recent closed page while
// leaving it visible to branch-specific and full-history reads.
type offPageGitHub struct{ githubtest.GitHub }

func (g offPageGitHub) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Method == "GET" && r.URL.Path == "/repos/o/r/pulls" && r.URL.Query().Get("state") == "closed" && r.URL.Query().Get("sort") == "updated" {
		// The page is filled by unrelated closed PRs.
		prs := make([]github.PR, 100)
		for i := range prs {
			prs[i].Number, prs[i].State = 200+i, "closed"
		}
		rec := httptest.NewRecorder()
		if err := json.NewEncoder(rec).Encode(prs); err != nil {
			return nil, err
		}
		resp := rec.Result()
		resp.Request = r
		return resp, nil
	}
	return g.GitHub.RoundTrip(r)
}

func testResyncPreservesClosedHomeFilingRecovery(t *testing.T, offPage bool) {
	t.Helper()
	f := newFiling(t, "kind/design")
	a := decidetest.DesignDone("h1")
	a.Started = time.Now()
	mergedDesign(f, a)
	f.add(github.Issue{Number: 8, Title: "Prerequisite"})
	d := filingtest.LeaseDraft()
	d.BlockedBy = []int{8}
	f.postDrafts(a.Started, d)
	f.closeBeforeFiling()
	f.edit(func(st *githubtest.State) { st.FailOn = "POST issues/100/dependencies/blocked_by" })
	if err := f.reconcile(); err == nil || isRefusal(err) || len(f.created()) != 1 || f.parentOf(100) != 40 {
		t.Fatalf("expected interrupted merged filing: %v, writes %v", err, f.state().Writes)
	}
	f.reopenStore()
	ctx := context.Background()
	if offPage {
		f.transport.use(offPageGitHub{f.fake()})
	} else {
		// The home's own observation keeps the reservation during a failed page read.
		f.edit(func(st *githubtest.State) {
			st.FailOn = "GET pulls?state=closed&sort=updated&direction=desc&per_page=100"
		})
	}
	for range 3 {
		f.s.resetScheduler()
		f.s.resync(ctx)
		pending, err := f.s.store.PendingFiling(40)
		selected := f.selection()
		if err != nil || !pending || selected[100] || f.state().FailOn != "" {
			t.Fatalf("recovery reservation = %t, %v, selection %v, failure remaining %q", pending, err, selected, f.state().FailOn)
		}
		if !f.s.queued(7) {
			t.Fatal("resync did not queue the closed home")
		}
	}
	f.must()
	f.s.resync(ctx)
	pending, err := f.s.store.PendingFiling(40)
	selected := f.selection()
	if err != nil || pending || !selected[100] {
		t.Fatalf("completed recovery reservation = %t, %v, selection %v", pending, err, selected)
	}
	if len(f.created()) != 1 || len(f.closings()) != 1 || !slices.Equal(f.state().Edges[100], []int{8}) {
		t.Fatalf("recovery did not finish filing: %v", f.state().Writes)
	}
}

// Reject retaining a closed spike's grooming reservation just because its
// merged PR has no closing account and appears on the recent closed page.
func TestResyncReleasesClosedSpikeFiling(t *testing.T) {
	f := newFiling(t, "kind/spike")
	f.addEpic(30)
	f.add(github.Issue{Number: 10, Title: "Waiting issue"})
	pr := githubtest.OpenPR("report-head", true)
	pr.Merged, pr.State, pr.Head.Ref = true, "closed", issue.BranchName(7)
	f.edit(func(st *githubtest.State) {
		st.PR, st.Parent = pr, 30
		st.Edges = map[int][]int{10: {7}}
		st.FailOn = "POST issues/10/dependencies/blocked_by"
		st.ListGraph = true
	})
	a := decidetest.DoneRow(config.RoleInvestigator, decidetest.WithHead(pr.Head.SHA))
	a.Answer, a.Report = "answered", "docs/spikes/7-registry.md"
	a.Followups, a.Dependants = spikeFollowups()[:1], []int{10}
	f.record(a)
	if err := f.reconcile(); err == nil || isRefusal(err) || len(f.created()) != 1 || f.parentOf(100) != 30 {
		t.Fatalf("expected interrupted grooming: %v, writes %v", err, f.state().Writes)
	}
	f.edit(func(st *githubtest.State) { st.Issue.State = "closed" })
	ctx := context.Background()
	o, err := f.s.reader.Read(ctx, 30)
	if err != nil || decide.Parent(o.Facts).Reason != "parent: waiting for filing to finish" || f.document().Closing != nil {
		t.Fatalf("expected unfinished grooming reservation: %v, %v", decide.Parent(o.Facts), err)
	}
	f.s.resync(ctx)
	if membership, err := f.s.store.Membership(); err != nil || membership.Homes[7] {
		t.Fatalf("closed spike filing still active: %v, %v", membership.Homes, err)
	}
	if pending, err := f.s.store.PendingFiling(30); err != nil || pending {
		t.Fatalf("closed spike reservation = %t, %v", pending, err)
	}
	o, err = f.s.reader.Read(ctx, 30)
	if err != nil || decide.Parent(o.Facts).Reason == "parent: waiting for filing to finish" {
		t.Fatalf("closed spike still holds epic: %v, %v", decide.Parent(o.Facts), err)
	}
}

// A triage refusal after creating and placing a task must not permanently
// exclude it from selection. A later decision may still adopt it as a match.
func TestTriageFilingReleasesRefusedDraft(t *testing.T) {
	f := newFiling(t, "kindling")
	f.addEpic(20)
	f.add(github.Issue{Number: 40, Title: "Prerequisite"})
	f.edit(func(st *githubtest.State) {
		st.Issue.User.Login = "me"
		st.Parent = 20
		st.Edges = map[int][]int{40: {7}}
		st.ListGraph = true
	})
	d := filingtest.LeaseDraft()
	first := f.triaged(triageStart, ledger.TriageTask, d.Title, d.Body)
	first.Triage.BlockedBy = []int{40}
	f.record(first)
	f.must()
	if f.document().Ledger.Last().Outcome != ledger.OutcomeRefused || len(f.created()) != 1 || f.parentOf(100) != 20 {
		t.Fatalf("expected refusal after creating a draft: %s, %v", f.outcomes(), f.state().Writes)
	}
	assertNotHeld(t, f)
	f.reopenStore()
	ctx := context.Background()
	f.s.resync(ctx)
	selected := f.selection()
	if !selected[100] {
		t.Fatal("refused triage draft remained unscheduled")
	}
	f.edit(func(st *githubtest.State) { delete(st.Edges, 40) })
	f.record(append(f.ledger(), f.triaged(triageStart.Add(time.Hour), ledger.TriageTask, d.Title, d.Body))...)
	f.must()
	f.s.resync(ctx)
	selected = f.selection()
	if !selected[100] || len(f.created()) != 1 || !slices.Equal(f.state().Edges[7], []int{100}) {
		t.Fatalf("verified match remained unscheduled: %v, edges %v", selected, f.state().Edges)
	}
}

// A refusal after placing a new epic and its child task keeps both
// excluded while the source's filing hold stands. Reject either immediate
// retirement or permanent exclusion after a maintainer releases the hold
// on a home that no longer qualifies for ordinary work.
func TestFilingRefusedDraftsWaitForHoldRelease(t *testing.T) {
	f := newFiling(t, "kind/design")
	a := decidetest.DesignDone("h1")
	a.Started = time.Now()
	mergedDesign(f, a)
	f.addEpic(20)
	f.add(github.Issue{Number: 8, Title: "Prerequisite"})
	f.add(github.Issue{Number: 9, Title: "Dependent work", Labels: []github.Label{{Name: "kindling"}}})
	d := filingtest.UnderEpic(filingtest.LeaseDraft())
	d.BlockedBy, d.Blocks = []int{8}, []int{8}
	f.postDrafts(a.Started, filingtest.SchedulerEpic(), d)
	f.edit(func(st *githubtest.State) {
		st.Issue.User.Login = "me"
		st.Edges = map[int][]int{9: {7}}
		st.ListGraph, st.TrackPR = true, true
	})
	f.must()
	assertHeld(t, f)
	if len(f.created()) != 2 || f.parentOf(100) != 20 || f.parentOf(101) != 100 {
		t.Fatalf("expected refusal after placement: %v", f.state().Writes)
	}
	f.reopenStore()
	ctx := context.Background()
	f.s.resync(ctx)
	selected := f.selection()
	if !selected[7] {
		t.Fatal("the dependent work should select the design during the hold")
	}
	if selected[100] || selected[101] {
		t.Fatalf("refused drafts were selected during the hold: %v", selected)
	}
	if claimed, err := f.s.store.ClaimEpic(100, 0, ""); err != nil || claimed {
		t.Fatalf("refused epic claim during hold = %t, %v", claimed, err)
	}
	f.drain()
	f.edit(func(st *githubtest.State) { delete(st.Edges, 9) })
	f.removeLabel(issue.LabelActionNeeded)
	f.s.resync(ctx)
	selected = f.selection()
	if selected[100] || selected[101] {
		t.Fatalf("refused drafts were selected before the ledger recorded release: %v", selected)
	}
	if selected[7] || !f.s.queued(7) {
		t.Fatalf("expected release-only reconciliation for the unselected home: %v", selected)
	}
	// The fresh reconcile must respect a hold that reappears after listing.
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
	})
	f.must()
	if !f.document().Ledger.Escalated() {
		t.Fatalf("recorded release despite fresh hold: %s", f.outcomes())
	}
	// Reject skipping a late pull request hold during an unselected home's
	// resync or reconciliation. Its label still holds the drafts after closure.
	f.addOpenPR()
	f.edit(func(st *githubtest.State) { st.AddPRLabel(issue.LabelActionNeeded, "a") })
	f.removeLabel(issue.LabelActionNeeded)
	f.drain()
	f.s.resync(ctx)
	selected = f.selection()
	if selected[7] || !f.s.queued(7) {
		t.Fatalf("expected the unselected home to be queued to record the PR hold: %v", selected)
	}
	f.must()
	f.closePR()
	f.must()
	if !f.document().Ledger.Escalated() {
		t.Fatalf("recorded release despite the labelled closed pull request: %s", f.outcomes())
	}
	f.removePRLabel(issue.LabelActionNeeded)
	f.must()
	if f.document().Ledger.Last().Outcome != ledger.OutcomeReleased {
		t.Fatalf("expected recorded release: %s", f.outcomes())
	}
	f.s.resync(ctx)
	selected = f.selection()
	if selected[7] {
		t.Fatal("recording release reselected the design for ordinary work")
	}
	if !selected[101] || !selected[100] {
		t.Fatalf("refused drafts remained excluded after release: %v", selected)
	}
	if claimed, err := f.s.store.ClaimEpic(100, 0, ""); err != nil || !claimed {
		t.Fatalf("refused epic claim after hold = %t, %v", claimed, err)
	}
}

// Reject retiring a closed recovery home's refused drafts before release, or
// relying on the recent closed-PR page to queue that release.
func TestFilingRefusedDraftsWaitForClosedRecoveryHomeRelease(t *testing.T) {
	f := newFiling(t, "kind/design")
	a := decidetest.DesignDone("h1")
	a.Started = time.Now()
	mergedDesign(f, a)
	f.add(github.Issue{Number: 8, Title: "Prerequisite"})
	d := filingtest.LeaseDraft()
	d.BlockedBy, d.Blocks = []int{8}, []int{8}
	f.postDrafts(a.Started, d)
	f.closeBeforeFiling()
	f.edit(func(st *githubtest.State) { st.TrackPR = true })
	f.must()
	assertHeld(t, f)
	if !f.document().Ledger.Escalated() {
		t.Fatalf("expected recorded hold: %s", f.outcomes())
	}
	if len(f.created()) != 1 || f.parentOf(100) != 40 || len(f.closings()) != 0 {
		t.Fatalf("expected refusal after placement with closing pending: %v", f.state().Writes)
	}

	f.transport.use(offPageGitHub{f.fake()})
	ctx := context.Background()
	for _, labelRemoved := range []bool{false, true} {
		if labelRemoved {
			f.drain()
			f.removeLabel(issue.LabelActionNeeded)
		}
		f.s.resync(ctx)
		m, err := f.s.store.Membership()
		selected := f.selection()
		if err != nil || !m.RefusedHomes[7] || !m.Pending[100] || selected[100] {
			t.Fatalf("refused draft before release (label removed = %t): retained=%t, selected=%t, err=%v",
				labelRemoved, m.Pending[100], selected[100], err)
		}
	}
	if !f.s.queued(7) {
		t.Fatal("resync did not queue the closed home for release")
	}
	f.must()
	if f.document().Ledger.Last().Outcome != ledger.OutcomeReleased {
		t.Fatalf("expected recorded release: %s", f.outcomes())
	}
	f.s.resync(ctx)
	m, err := f.s.store.Membership()
	selected := f.selection()
	if err != nil || m.RefusedHomes[7] || m.Pending[100] || !selected[100] {
		t.Fatalf("refused draft after release: retained=%t, selected=%t, err=%v", m.Pending[100], selected[100], err)
	}
}

// Reject keeping refused drafts reserved after the maintainer closes their
// held home, even though no merged PR can bring the home back into reconcile.
func TestFilingRefusedDraftsRetireWhenHeldHomeCloses(t *testing.T) {
	f := newFiling(t, "kind/design")
	f.addEpic(40)
	f.addEpic(20)
	f.add(github.Issue{Number: 8, Title: "Prerequisite"})
	f.add(github.Issue{Number: 9, Title: "Dependent work", Labels: []github.Label{{Name: "kindling"}}})
	f.edit(func(st *githubtest.State) {
		st.Issue.User.Login = "me"
		st.Parent = 40
		st.Edges = map[int][]int{9: {7}}
		st.ListGraph, st.TrackPR = true, true
	})
	d := filingtest.UnderEpic(filingtest.LeaseDraft())
	d.BlockedBy, d.Blocks = []int{8}, []int{8}
	// File from the issue itself, as closure-mode filing does without a PR.
	_, err := f.fileDrafts(filingtest.SchedulerEpic(), d)
	if !isRefusal(err) || len(f.created()) != 2 || f.parentOf(100) != 20 || f.parentOf(101) != 100 {
		t.Fatalf("expected refusal after placement: %v, writes %v", err, f.state().Writes)
	}
	ctx := context.Background()
	if err := f.s.handOver(ctx, observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: f.state().Issue}}}, decide.FixedStatement(ledger.CauseTriage, err.Error())); err != nil {
		t.Fatal(err)
	}
	assertHeld(t, f)
	f.reopenStore()
	f.s.resync(ctx)
	selected := f.selection()
	if !selected[7] || !f.document().Ledger.Escalated() {
		t.Fatalf("expected selected home with a recorded hold: %v, %s", selected, f.outcomes())
	}
	if selected[100] || selected[101] {
		t.Fatalf("refused drafts were selected during the hold: %v", selected)
	}
	if claimed, err := f.s.store.ClaimEpic(100, 0, ""); err != nil || claimed {
		t.Fatalf("refused epic claim during hold = %t, %v", claimed, err)
	}
	f.edit(func(st *githubtest.State) { st.Issue.State = "closed" })
	f.s.resync(ctx)
	selected = f.selection()
	if !selected[100] || !selected[101] {
		t.Fatalf("refused drafts remained excluded after home closed: %v", selected)
	}
	if claimed, err := f.s.store.ClaimEpic(100, 0, ""); err != nil || !claimed {
		t.Fatalf("refused epic claim after home closed = %t, %v", claimed, err)
	}
	if !f.document().Ledger.Escalated() || slices.ContainsFunc(f.ledger(), func(a ledger.Attempt) bool { return a.Outcome == ledger.OutcomeReleased }) {
		t.Fatalf("closing the home changed its hold ledger: %s", f.outcomes())
	}
}

// Reject an all-closed observation that wins over an interrupted filing from
// another home, even when the new issue's creation response was lost.
func TestFilingExcludesStaleEpicCloseAcrossRestart(t *testing.T) {
	f := newFiling(t)
	f.addEpic(20)
	f.edit(func(st *githubtest.State) {
		st.SubIssues = map[int][]github.Issue{20: {githubtest.SubIssue(21, "closed", "completed")}}
		st.FailOn, st.Lost = "POST issues", true
	})
	ctx := context.Background()
	o, err := f.s.reader.Read(ctx, 20)
	if err != nil || decide.Parent(o.Facts).Kind != decide.ActCloseParent {
		t.Fatalf("initial observation: %+v, %v", o, err)
	}
	d := filingtest.LeaseDraft()
	d.Parent = 20
	if _, err := f.fileDrafts(d); err == nil {
		t.Fatal("expected lost response to create")
	}
	f.reopenStore()
	if err := f.s.parents.Close(ctx, o); err != nil {
		t.Fatal(err)
	}
	if f.state().View(20).State != "open" || f.writes("POST issues/20/comments") != 0 {
		t.Fatal("stale observation closed epic during filing")
	}
	f.edit(func(st *githubtest.State) { st.ListGraph = true })
	f.s.resync(ctx)
	selected := f.selection()
	if selected[100] {
		t.Fatal("new issue was selected before placement was verified")
	}
	f.mustFile(d)
	if err := f.s.parents.Close(ctx, o); err != nil {
		t.Fatal(err)
	}
	if f.state().View(20).State != "open" || f.parentOf(100) != 20 {
		t.Fatal("stale observation ignored the newly placed open child")
	}
	f.s.resync(ctx)
	selected = f.selection()
	if !selected[100] {
		t.Fatal("verified issue did not join selection")
	}
}

// fillBlockers reproduces the relation in issue 1133, with 83 closed blockers
// and the requested number of open blockers. The links survive closure.
func (f *fixture) fillBlockers(waiting, open int) {
	f.t.Helper()
	f.edit(func(st *githubtest.State) { st.FillBlockers(waiting, open) })
}

// Reject repeatedly raising a filing hold after its release or closing a
// merged source without its required dependency.
func TestMergedDependencyRefusalSettles(t *testing.T) {
	for _, mode := range []string{"capacity", "422", "repaired"} {
		t.Run(mode, func(t *testing.T) {
			f := newFiling(t, "kind/design")
			a := decidetest.DesignDone("h1")
			a.Started = time.Now()
			mergedDesign(f, a)
			f.add(github.Issue{Number: 10, Title: "Waiting issue"})
			d := filingtest.LeaseDraft()
			d.Blocks = []int{10}
			f.postDrafts(a.Started, d)
			const write = "POST issues/10/dependencies/blocked_by"
			if mode == "422" {
				f.fillBlockers(10, 16)
				f.edit(func(st *githubtest.State) { st.RefuseLink = write })
			} else {
				f.fillBlockers(10, 17)
			}
			f.must()
			assertHeld(t, f)
			f.removeLabel(issue.LabelActionNeeded)
			if mode == "repaired" {
				f.edit(func(st *githubtest.State) { st.Edges[10] = st.Edges[10][:99] })
			}
			f.must() // records release
			f.reopenStore()
			f.must() // revalidates the filing
			f.reopenStore()
			f.must()
			f.must()
			if mode == "repaired" {
				if f.state().Issue.State != "closed" || f.writes(write) != 1 {
					t.Fatalf("repaired filing: %v", f.state().Writes)
				}
				return
			}
			want := 0
			if mode == "422" {
				want = 2 // initial refusal and explicit release's single retry
			}
			last := f.document().Ledger.Last()
			if last.Outcome != ledger.OutcomeFilingRefused || len(f.statements()) != 1 || f.writes(write) != want ||
				f.state().Issue.State != "open" || f.writes("POST issues") != 1 {
				t.Fatalf("unsettled refusal: %+v, writes %v", last, f.state().Writes)
			}
			assertNotHeld(t, f)
		})
	}
}

func newMergedReviewFiling(t *testing.T, r issue.Review) *fixture {
	t.Helper()
	f := newFiling(t)
	f.edit(func(st *githubtest.State) {
		pr := &github.PR{Number: 70, State: "closed", Merged: true}
		pr.Head.Ref, pr.Head.SHA = issue.BranchName(7), r.Head
		st.PR = pr
	})
	f.record(decidetest.Implemented(r.Head, 1))
	f.seedReview(r)
	return f
}

func (f *fixture) filedReviewFollowUp(number int) issue.FiledReviewFollowUp {
	f.t.Helper()
	doc, err := f.s.store.Load(number)
	if err != nil || len(doc.FiledReviewFollowUps) != 1 {
		f.t.Fatalf("issue %d has review follow-ups %+v, want exactly one: %v", number, doc.FiledReviewFollowUps, err)
	}
	return doc.FiledReviewFollowUps[0]
}
