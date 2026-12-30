package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func splitResult(t *testing.T, members ...int) string {
	t.Helper()
	return marshal(t, map[string]any{
		"status": "done", "need": nil,
		"groups": []issues.SplitGroup{{Key: "related", Title: "Related completed work", Body: "**Done when:** Related work is complete.", Members: members}},
	})
}

func fullEpicFixture(t *testing.T, results ...string) (*fixture, *scriptedReviewer, issue.Draft) {
	t.Helper()
	f, h := replanFixture(t, results, "test \"$KINDLING_TEST_WORK_MOUNT\" = --ro-bind", "test \"$KINDLING_TEST_WORK_MOUNT\" = --ro-bind")
	f.fillEpic(30)
	d := filingtest.LeaseDraft()
	d.Parent = 30
	d.Distinct = true
	return f, h, d
}

// epicLimit stands for GitHub's sub-issue limit in tests of full epics, which
// behave the same at any size.
const epicLimit = 5

// lastTask is the last closed task fillEpic files.
const lastTask = 1000 + epicLimit - 2

// fillEpic lowers how many sub-issues an epic holds to epicLimit and fills epic
// with issue 7 and closed tasks numbered from 1000.
func (f *fixture) fillEpic(epic int) {
	f.t.Helper()
	f.childLimit, f.s.childLimit = epicLimit, epicLimit
	f.addEpic(epic)
	children := []github.Issue{f.state().Issue}
	for n := 1000; n < 1000+epicLimit-1; n++ {
		i := github.Issue{Number: n, ID: int64(n) * 1000, Title: fmt.Sprintf("Completed task %d", n), State: "closed", User: github.User{Login: "me"}}
		f.add(i)
		children = append(children, i)
	}
	f.edit(func(st *githubtest.State) {
		st.ChildLimit = epicLimit
		st.SubIssues = map[int][]github.Issue{epic: children}
		st.Parents = map[int]int{}
		for _, child := range children {
			st.Parents[child.Number] = epic
		}
		st.Parent = epic
	})
}

func (f *fixture) splitPlan() *issue.EpicSplit {
	f.t.Helper()
	doc, err := f.s.store.Load(7)
	if err != nil {
		f.t.Fatal(err)
	}
	return doc.EpicSplit
}

// Reject dropping or miskeying PR holds, or treating every delivery PR as held.
func TestFullEpicSplitHonorsDeliveryPRHold(t *testing.T) {
	f, _, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
	f.edit(func(st *githubtest.State) {
		unheld := &github.PR{Number: 71, State: "open"}
		unheld.Head.Ref = issue.BranchName(1000)
		held := &github.PR{Number: 72, State: "open", Labels: []github.Label{{Name: issue.LabelActionNeeded}}}
		held.Head.Ref = issue.BranchName(1002)
		st.OtherPRs = []github.PR{*unheld, *held}
	})
	if _, err := f.fileDrafts(d); !errors.Is(err, filing.ErrSplitPending) {
		t.Fatal(err)
	}
	p := f.splitPlan()
	if p == nil {
		t.Fatal("missing split snapshot")
	}
	for n, want := range map[int]bool{1000: true, 1002: false} {
		index := slices.IndexFunc(p.Snapshot.Members, func(m issues.SplitMember) bool { return m.Issue.Number == n })
		if index < 0 || p.Snapshot.Members[index].Movable != want {
			t.Fatalf("snapshot did not record #%d with movable=%t", n, want)
		}
	}
	f.replanStep(decide.ActAssessEpicSplit)
	f.mustFile(d)
	st := f.state()
	if st.ParentOf(1000) != 101 || st.ParentOf(1002) != 30 {
		t.Fatalf("unheld child parent = #%d, held child parent = #%d", st.ParentOf(1000), st.ParentOf(1002))
	}
}

func TestFullEpicSplitRefusesInvalidGrouping(t *testing.T) {
	f, h, d := fullEpicFixture(t, splitResult(t, 1000, 999), splitResult(t, 1000, 999))
	if _, err := f.fileDrafts(d); !errors.Is(err, filing.ErrSplitPending) {
		t.Fatal(err)
	}
	f.replanStep(decide.ActAssessEpicSplit)
	if len(h.specs) != 2 || h.specs[1].Resume == "" {
		t.Fatal("invalid result did not receive its single repair")
	}
	f.waitForSplitReservation()
	if _, err := f.fileDrafts(d); !isRefusal(err) || f.writes("POST issues") != 2 {
		t.Fatalf("invalid grouping changed membership: %v", err)
	}
	f.assertSplitWaiterQueued()
}

// A member moved into a still unattached group keeps waiting on the original
// ancestor's blockers.
func TestFullEpicSplitInheritsBlockersDuringInterruptedMove(t *testing.T) {
	f, _, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
	f.add(github.Issue{Number: 40, Title: "Open blocker"})
	f.edit(func(st *githubtest.State) {
		st.Edges = map[int][]int{30: {40}}
		st.Update(1000, func(i *github.Issue) {
			i.State = "open"
			i.Labels = []github.Label{{Name: "kindling"}}
		})
	})
	if _, err := f.fileDrafts(d); !errors.Is(err, filing.ErrSplitPending) {
		t.Fatal(err)
	}
	f.replanStep(decide.ActAssessEpicSplit)
	f.edit(func(st *githubtest.State) { st.FailOn = "POST issues/30/sub_issues" })
	if _, err := f.fileDrafts(d); err == nil {
		t.Fatal("expected interrupted attachment")
	}
	f.restartReplan()
	o, err := f.s.reader.Read(context.Background(), 1000)
	if err != nil || !slices.Contains(o.BlockedBy, 40) {
		t.Fatalf("moved member lost its inherited wait: %+v, %v", o.BlockedBy, err)
	}
	f.mustFile(d)
}

// The home issue is closed only after its original draft and links land.
// Grouping on a merged design uses the Designer profile without replacing
// the author attempt or opening another PR.
func TestFullEpicSplitFinishesMergedFiling(t *testing.T) {
	f, h, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
	started := time.Now().Add(-time.Hour)
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "kind/design"})
		st.TrackPR = false
	})
	mergedDesign(f, decidetest.DoneRow(config.RoleDesigner, decidetest.WithProfile("two/c/low"), decidetest.WithHead("h1"), decidetest.WithStarted(started)))
	f.postDrafts(started, d)
	if err := f.reconcile(); !errors.Is(err, filing.ErrSplitPending) {
		t.Fatalf("first merged filing: %v", err)
	}
	if f.state().Issue.State != "open" {
		t.Fatal("closed source before its draft was placed")
	}
	f.restartReplan()
	f.replanStep(decide.ActAssessEpicSplit)
	f.restartReplan()
	f.replanStep(decide.ActFileDrafts)
	if f.state().Issue.State != "closed" || len(h.specs) != 1 || f.writes("POST issues") != 2 {
		t.Fatalf("filing was not completed once: state=%s, calls=%d, writes=%v", f.state().Issue.State, len(h.specs), f.state().Writes)
	}
	// The group holds only closed tasks, so filing must queue it for closure.
	if !f.s.queued(101) {
		t.Fatal("group with closed members was not requeued")
	}
}

func (f *fixture) waitForSplitReservation() issue.Draft {
	f.t.Helper()
	f.add(github.Issue{Number: 8, Title: "Another home"})
	other := filingtest.TableDraft()
	other.Parent, other.Distinct = 30, true
	if _, err := f.s.filer.File(context.Background(), 8, 8, note, []issue.Draft{other}); !errors.Is(err, filing.ErrSplitPending) {
		f.t.Fatalf("second filing: %v", err)
	}
	f.drain()
	return other
}

func (f *fixture) assertSplitWaiterQueued() {
	f.t.Helper()
	if !f.s.queued(8) {
		f.t.Fatal("second filing was not requeued when the reservation ended")
	}
}

func TestFullEpicSplitMergedRefusalSettles(t *testing.T) {
	terminalEpicSplit(t, config.RoleDesigner)
}

// Reject continuing a saved split with a closed match for an author draft.
func TestFullEpicSplitHoldsWhenMatchCloses(t *testing.T) {
	f, _, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
	matched := filingtest.TableDraft()
	f.add(github.Issue{Number: 50, Title: matched.Title, Body: matched.Body})
	started := time.Now().Add(-time.Hour)
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "kind/design"})
		st.TrackPR = false
	})
	mergedDesign(f, decidetest.DoneRow(config.RoleDesigner, decidetest.WithProfile("two/c/low"), decidetest.WithHead("h1"), decidetest.WithStarted(started)))
	f.postDrafts(started, d, matched)
	if err := f.reconcile(); !errors.Is(err, filing.ErrSplitPending) {
		t.Fatalf("expected a pending split: %v", err)
	}
	f.replanStep(decide.ActAssessEpicSplit)
	f.edit(func(st *githubtest.State) { st.SetIssueState(50, "closed", "not_planned") })
	f.must()
	assertHeld(t, f)
	if statements := f.statements(); f.state().Issue.State != "open" || f.writes("POST issues") != 1 ||
		len(statements) != 1 || !strings.Contains(statements[0], matched.Key) || !strings.Contains(statements[0], "#50") {
		t.Fatalf("expected a hold naming draft %q and #50, got %v, writes %v", matched.Key, statements, f.state().Writes)
	}

	f.edit(func(st *githubtest.State) { st.SetIssueState(50, "open", "") })
	f.removeLabel(issue.LabelActionNeeded)
	f.must() // record the release
	f.must() // retry the filing
	if f.state().Issue.State != "closed" || f.writes("POST issues") != 2 {
		t.Fatalf("reopening the match should allow the split and source closure: writes %v", f.state().Writes)
	}
}

func terminalEpicSplit(t *testing.T, role string) *fixture {
	t.Helper()
	f, h, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
	started := time.Now().Add(-time.Hour)
	f.edit(func(st *githubtest.State) {
		if role == config.RoleDesigner {
			st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "kind/design"})
		}
		st.TrackPR = false
	})
	mergedDesign(f, decidetest.DoneRow(role, decidetest.WithProfile("two/c/low"), decidetest.WithHead("h1"), decidetest.WithStarted(started)))
	f.postDrafts(started, d)
	if err := f.reconcile(); !errors.Is(err, filing.ErrSplitPending) {
		t.Fatal(err)
	}
	f.replanStep(decide.ActAssessEpicSplit)
	f.edit(func(st *githubtest.State) { st.RefuseParent = 101 })
	f.must()
	assertHeld(t, f)
	f.removeLabel(issue.LabelActionNeeded)
	f.must()
	f.restartReplan()
	f.must()
	if next := f.next(); next.Kind != decide.ActNone || f.document().Ledger.Last().Outcome != ledger.OutcomeFilingRefused ||
		f.state().Issue.State != "open" || len(h.specs) != 1 {
		t.Fatalf("the second refusal did not terminate filing: %+v, %s", next, f.outcomes())
	}
	assertNotHeld(t, f)
	return f
}

// Closing a home releases an unapplied reservation. A split with saved
// changes must keep the group's ancestry until another filing verifies it.
func TestFullEpicSplitHomeCloses(t *testing.T) {
	for _, applying := range []bool{false, true} {
		t.Run(fmt.Sprintf("applying-%t", applying), func(t *testing.T) {
			ctx := context.Background()
			f, d := unfinishedEpicSplit(t, applying)
			if !applying {
				// A manual move opens a place that the abandoned reservation
				// would otherwise keep unavailable.
				f.edit(func(st *githubtest.State) {
					st.SubIssues[30] = st.SubIssues[30][:epicLimit-1]
					delete(st.Parents, lastTask)
				})
			}
			f.edit(func(st *githubtest.State) {
				st.ListGraph, st.TrackPR = true, false
				st.Issue.State = "closed"
			})
			f.s.resync(ctx)
			doc := f.document()
			if applying {
				parents, err := filing.SplitParents(f.s.store)
				if p := doc.EpicSplit; err != nil || p == nil || !p.Refused || !p.Applying ||
					!strings.Contains(p.LastRefusal, "home #7 closed") || parents[101] != 30 {
					t.Fatalf("closed home lost its interrupted split: %+v, parents %v, err %v", p, parents, err)
				}
				return
			}
			if doc.EpicSplit != nil || len(doc.CompletedEpicSplits) != 1 || !doc.CompletedEpicSplits[0].Refused {
				t.Fatalf("closed home did not archive its unapplied split: %+v, %+v", doc.EpicSplit, doc.CompletedEpicSplits)
			}
			f.add(github.Issue{Number: 8, Title: "Another home"})
			got, err := f.s.filer.File(ctx, 8, 8, note, []issue.Draft{d})
			if err != nil || f.parentOf(got[0].Issue.Number) != 30 {
				t.Fatalf("another filing could not use the epic: %v, %v", got, err)
			}
		})
	}
}

func TestFullEpicSplitHomeReopensDuringResync(t *testing.T) {
	for _, applying := range []bool{false, true} {
		t.Run(fmt.Sprintf("applying-%t", applying), func(t *testing.T) {
			f, _ := unfinishedEpicSplit(t, applying)
			f.edit(func(st *githubtest.State) {
				st.ListGraph, st.TrackPR = true, false
				st.Unlisted = map[int]bool{7: true}
			})
			f.s.resync(context.Background())

			doc := f.document()
			if len(doc.CompletedEpicSplits) != 0 {
				t.Fatalf("resync archived %d splits for the reopened home", len(doc.CompletedEpicSplits))
			}
			if doc.EpicSplit == nil {
				t.Fatal("reopened home lost its active split")
			}
			if doc.EpicSplit.Refused {
				t.Fatalf("resync refused the reopened home's split: %s", doc.EpicSplit.LastRefusal)
			}
			if pending, err := f.s.store.PendingFiling(30); err != nil || !pending {
				t.Fatalf("reopened home reservation = %t, %v", pending, err)
			}
			if !f.s.queued(7) {
				t.Fatal("resync did not queue the reopened home")
			}
		})
	}
}

func unfinishedEpicSplit(t *testing.T, applying bool) (*fixture, issue.Draft) {
	t.Helper()
	f, _, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
	if _, err := f.fileDrafts(d); !errors.Is(err, filing.ErrSplitPending) {
		t.Fatal(err)
	}
	if applying {
		f.replanStep(decide.ActAssessEpicSplit)
		f.edit(func(st *githubtest.State) { st.FailOn = "POST issues/30/sub_issues" })
		if _, err := f.fileDrafts(d); err == nil || isRefusal(err) {
			t.Fatalf("expected interrupted attachment, got %v", err)
		}
	}
	return f, d
}

// Reject a closure stop that depends on a pull request or split bookkeeping.
func TestFullEpicSplitRecoveryPreservesClosureRefusal(t *testing.T) {
	const epic = 50
	result := moveQueueRequirements()
	result.Drafts[0].Parent = epic
	f, h := closureFixture(t, result, false, splitResult(t, 1000, 1001))
	f.fillEpic(epic)
	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActAssessClosure)
	if err := f.reconcile(); !errors.Is(err, filing.ErrSplitPending) {
		t.Fatalf("first closure filing: %v", err)
	}
	f.replanStep(decide.ActAssessEpicSplit)
	f.edit(func(st *githubtest.State) { st.RefuseParent = 101 })
	f.replanStep(decide.ActApplyClosure)
	assertHeld(t, f)
	f.removeLabel(issue.LabelActionNeeded)
	f.replanStep(decide.ActRelease)
	f.replanStep(decide.ActApplyClosure)
	history := f.document().Ledger
	if last := history.Last(); last == nil || last.Outcome != ledger.OutcomeFilingRefused || last.Head != "" {
		t.Fatalf("expected a terminal closure refusal, got %+v", last)
	}
	assertNotHeld(t, f)
	if next := f.next(); next.Kind != decide.ActNone {
		t.Fatalf("second refusal did not stop closure: %+v", next)
	}

	f.edit(func(st *githubtest.State) { st.RefuseParent = 0 })
	f.add(github.Issue{Number: 8, Title: "Another home"})
	d := filingtest.TableDraft()
	d.Parent, d.Distinct = epic, true
	if _, err := f.s.filer.File(context.Background(), 8, 8, note, []issue.Draft{d}); err != nil {
		t.Fatal(err)
	}
	if split := f.splitPlan(); split != nil {
		t.Fatalf("recovered split was not archived: %+v", split)
	}
	if next := f.next(); next.Kind != decide.ActNone || !strings.Contains(next.Reason, "filing refused") {
		t.Fatalf("recovery cleared the closure refusal: %+v", next)
	}

	attempts := len(h.specs)
	f.replanStep(decide.ActNone)
	if len(h.specs) != attempts {
		t.Fatalf("reconciliation started another attempt: %s", f.outcomes())
	}
	// The ledger alone must also suffice when no archived split is available.
	f.seed(func(doc *issue.Document) { doc.CompletedEpicSplits = nil })
	if next := f.next(); next.Kind != decide.ActNone || !strings.Contains(next.Reason, "filing refused") {
		t.Fatalf("closure refusal depended on archived splits: %+v", next)
	}
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
	})
	f.replanStep(decide.ActRecordHold)
	f.removeLabel(issue.LabelActionNeeded)
	f.replanStep(decide.ActRelease)
	if next := f.next(); next.Kind == decide.ActNone {
		t.Fatalf("maintainer release did not resume the issue: %+v", next)
	}
}

// A takeover must release the old PR's registration even if its home stays
// open and the replacement has a different source.
func TestFullEpicSplitRecoveredGroupsReturnToReconciliation(t *testing.T) {
	for _, home := range []int{7, 8} {
		t.Run(fmt.Sprintf("replacement-home-%d", home), func(t *testing.T) {
			f := terminalEpicSplit(t, config.RoleImplementer)
			if split := f.splitPlan(); split == nil || split.Source != 70 {
				t.Fatalf("expected a split from the merged PR: %+v", split)
			}
			f.edit(func(st *githubtest.State) { st.RefuseParent, st.ListGraph = 0, true })
			f.add(github.Issue{Number: 8, Title: "Another home"})
			d := filingtest.TableDraft()
			d.Parent, d.Distinct = 30, true
			ctx := context.Background()
			if _, err := f.s.filer.File(ctx, home, home, note, []issue.Draft{d}); err != nil {
				t.Fatal(err)
			}
			f.s.resync(ctx)
			membership, err := f.s.store.Membership()
			if err != nil {
				t.Fatal(err)
			}
			st := f.state()
			if st.Issue.State != "open" || membership.Homes[7] || membership.Pending[100] || membership.Pending[101] || !f.s.poll.selected[101] {
				t.Fatalf("terminal home or its drafts still reserved after recovery: homes %v, pending %v, selected %v", membership.Homes, membership.Pending, f.s.poll.selected)
			}
			if err := f.s.reconcile(ctx, 101); err != nil {
				t.Fatal(err)
			}
			if group, _ := f.state().Find(101); group.State != "closed" {
				t.Fatal("recovered group with completed members did not close")
			}
		})
	}
}

// A third parent still blocks recovery. The waiting source gets the hold
// and the old source's refusal count does not change.
func TestFullEpicSplitAbandonedConflictHoldsWaitingSource(t *testing.T) {
	f := terminalEpicSplit(t, config.RoleDesigner)
	before := f.splitPlan()
	f.addEpic(50)
	f.edit(func(st *githubtest.State) {
		st.RefuseParent = 0
		st.Parents[1000] = 50
		st.SubIssues[30] = slices.DeleteFunc(st.SubIssues[30], func(i github.Issue) bool { return i.Number == 1000 })
	})
	f.add(github.Issue{Number: 8, Title: "Waiting home"})
	waiting, _ := f.state().Find(8)
	d := filingtest.TableDraft()
	d.Parent, d.Distinct = 30, true
	o := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: waiting, PR: &github.PR{Number: 80, State: "closed", Merged: true}, FollowUps: []issue.Draft{d}}}}
	ctx := context.Background()
	held, err := f.s.completer.Merged(ctx, o)
	if err == nil && held != nil {
		err = f.s.handOver(ctx, o, *held)
	}
	if err != nil {
		t.Fatal(err)
	}
	st := f.state()
	waiting, _ = st.Find(8)
	doc, err := f.s.store.Load(8)
	if err != nil {
		t.Fatal(err)
	}
	if hold := doc.Ledger.Last(); !waiting.HasLabel(issue.LabelActionNeeded) || hold == nil || hold.Statement == nil ||
		!strings.Contains(hold.Statement.Blocks, "split of #7 at epic #30") ||
		!strings.Contains(hold.Statement.Blocks, "found #50") {
		t.Fatalf("waiting source did not get the conflict statement: %+v, labels %v", hold, waiting.Labels)
	}
	if after := f.splitPlan(); after == nil || after.Refusals != before.Refusals || after.LastRefusal != before.LastRefusal ||
		st.ParentOf(1000) != 50 || st.ParentOf(102) != 0 {
		t.Fatalf("conflict changed the abandoned filing: %+v, parents %v", after, st.Parents)
	}
	if membership, err := f.s.store.Membership(); err != nil || membership.Homes[7] {
		t.Fatalf("conflicted takeover reactivated the abandoned home: homes %v, err %v", membership.Homes, err)
	}
}
