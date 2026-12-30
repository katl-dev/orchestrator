package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/roles"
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
	d := leaseDraft()
	d.Parent = 30
	d.Distinct = true
	return f, h, d
}

func (f *fixture) fillEpic(epic int) {
	f.t.Helper()
	f.addEpic(epic)
	children := []github.Issue{f.state().Issue}
	for n := 1000; n < 1099; n++ {
		i := github.Issue{Number: n, ID: int64(n) * 1000, Title: fmt.Sprintf("Completed task %d", n), State: "closed", User: github.User{Login: "me"}}
		f.add(i)
		children = append(children, i)
	}
	f.edit(func(st *ghState) {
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

// Reject attaching a new group while its parent still holds 100 members,
// regrouping after the first move frees a place, or duplicating an issue after
// its create response is lost.
func TestFullEpicSplitRecoversEveryWrite(t *testing.T) {
	for failAt := 0; failAt <= 5; failAt++ {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("write-%d-lost-%t", failAt, lost), func(t *testing.T) {
				f, h, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
				if _, err := f.fileDrafts(d); !errors.Is(err, errEpicSplitPending) {
					t.Fatalf("first filing: %v", err)
				}
				if f.writes("POST issues/30/sub_issues") != 0 {
					t.Fatal("attempted a 101st attachment")
				}
				f.restartReplan()
				f.replanStep(actAssessEpicSplit)
				if len(h.specs) != 1 || !strings.Contains(h.specs[0].Brief, "movable=true") || !strings.Contains(h.specs[0].Instructions, "epic split mode") {
					t.Fatalf("wrong grouping launch: %+v", h.specs)
				}
				if p := f.splitPlan(); p == nil || len(p.Plan.Moves) != 2 {
					t.Fatalf("validated plan missing: %+v", p)
				}
				f.restartReplan()
				if failAt != 0 {
					f.edit(func(st *ghState) { st.FailAt, st.Lost = len(st.Writes)+failAt, lost })
					// A lost move response may be settled in the same pass.
					_, _ = f.fileDrafts(d)
					f.restartReplan()
				}
				got := f.mustFile(d)
				st := f.state()
				_, duplicate := st.find(102)
				if len(st.SubIssues[30]) != 100 || len(st.SubIssues[101]) != 2 || st.parentOf(101) != 30 || st.parentOf(got[0].Issue.Number) != 30 ||
					st.parentOf(1000) != 101 || st.parentOf(1001) != 101 || duplicate {
					t.Fatalf("wrong converged hierarchy: parent=%v group=%v writes=%v", st.Parents, st.SubIssues[101], st.Writes)
				}
				before := len(st.Writes)
				f.mustFile(d)
				if len(h.specs) != 1 || len(f.state().Writes) != before {
					t.Fatal("repeat launched a grouping or wrote again")
				}
				if joined, err := f.s.store.Membership(); err != nil {
					t.Fatal(err)
				} else if _, ok := joined.Joined[101]; !ok {
					t.Fatal("group with closed children not registered for closure")
				}
				if !f.s.queued(101) {
					t.Fatal("group with closed members was not requeued")
				}
			})
		}
	}
}

// Reject dropping or miskeying PR holds, or treating every delivery PR as held.
func TestFullEpicSplitHonorsDeliveryPRHold(t *testing.T) {
	f, _, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
	f.edit(func(st *ghState) {
		unheld := &github.PR{Number: 71, State: "open"}
		unheld.Head.Ref = issue.BranchName(1000)
		held := &github.PR{Number: 72, State: "open", Labels: []github.Label{{Name: issue.LabelActionNeeded}}}
		held.Head.Ref = issue.BranchName(1002)
		st.OtherPRs = []github.PR{*unheld, *held}
	})
	if _, err := f.fileDrafts(d); !errors.Is(err, errEpicSplitPending) {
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
	f.replanStep(actAssessEpicSplit)
	f.mustFile(d)
	st := f.state()
	if st.parentOf(1000) != 101 || st.parentOf(1002) != 30 {
		t.Fatalf("unheld child parent = #%d, held child parent = #%d", st.parentOf(1000), st.parentOf(1002))
	}
}

// Reject using the snapshot's eligibility instead of checking holds on resume.
func TestFullEpicSplitHonorsDeliveryPRHoldOnResume(t *testing.T) {
	f, _, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
	f.edit(func(st *ghState) {
		pr := github.PR{Number: 71, State: "open"}
		pr.Head.Ref = issue.BranchName(1000)
		st.OtherPRs = []github.PR{pr}
	})
	if _, err := f.fileDrafts(d); !errors.Is(err, errEpicSplitPending) {
		t.Fatal(err)
	}
	f.replanStep(actAssessEpicSplit)
	f.edit(func(st *ghState) { st.FailOn = "POST issues/101/sub_issues" })
	if _, err := f.fileDrafts(d); err == nil || isRefusal(err) {
		t.Fatalf("expected an interrupted move, got %v", err)
	}
	if p := f.splitPlan(); p == nil || !p.Applying {
		t.Fatal("split did not reach application")
	}
	f.edit(func(st *ghState) {
		st.OtherPRs[0].Labels = []github.Label{{Name: issue.LabelActionNeeded}}
	})
	f.restartReplan()
	if _, err := f.fileDrafts(d); !isRefusal(err) || !strings.Contains(err.Error(), "Split child #1000 is no longer eligible to move.") {
		t.Fatalf("expected a refusal for the held child, got %v", err)
	}
	if got := f.state().parentOf(1000); got != 30 {
		t.Fatalf("held child parent = #%d, want #30", got)
	}
}

func TestFullEpicSplitRefusesInvalidGrouping(t *testing.T) {
	f, h, d := fullEpicFixture(t, splitResult(t, 1000, 999), splitResult(t, 1000, 999))
	if _, err := f.fileDrafts(d); !errors.Is(err, errEpicSplitPending) {
		t.Fatal(err)
	}
	f.replanStep(actAssessEpicSplit)
	if len(h.specs) != 2 || h.specs[1].Resume == "" {
		t.Fatal("invalid result did not receive its single repair")
	}
	f.waitForSplitReservation()
	if _, err := f.fileDrafts(d); !isRefusal(err) || f.writes("POST issues") != 2 {
		t.Fatalf("invalid grouping changed membership: %v", err)
	}
	f.assertSplitWaiterQueued()
}

func TestFullEpicSplitPreservesThirdParent(t *testing.T) {
	f, _, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
	if _, err := f.fileDrafts(d); !errors.Is(err, errEpicSplitPending) {
		t.Fatal(err)
	}
	f.replanStep(actAssessEpicSplit)
	f.edit(func(st *ghState) { st.FailOn = "POST issues/101/sub_issues" })
	if _, err := f.fileDrafts(d); err == nil {
		t.Fatal("expected interrupted move")
	}
	f.addEpic(40)
	f.edit(func(st *ghState) {
		st.Parents[1000] = 40
		st.SubIssues[30] = slices.DeleteFunc(st.SubIssues[30], func(i github.Issue) bool { return i.Number == 1000 })
	})
	f.restartReplan()
	if _, err := f.fileDrafts(d); !isRefusal(err) || f.state().parentOf(1000) != 40 {
		t.Fatalf("conflicting move was overwritten: %v", err)
	}
	if pending, err := f.s.store.PendingFiling(30); err != nil || !pending {
		t.Fatalf("affected epic was left eligible to close: %v, %v", pending, err)
	}
}

// A group which has taken members but is still unattached keeps the original
// ancestor's blockers visible until the membership is verified.
func TestFullEpicSplitInheritsBlockersDuringInterruptedMove(t *testing.T) {
	f, _, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
	f.add(github.Issue{Number: 40, Title: "Open blocker"})
	f.edit(func(st *ghState) {
		st.Edges = map[int][]int{30: {40}}
		st.update(1000, func(i *github.Issue) {
			i.State = "open"
			i.Labels = []github.Label{{Name: "kindling"}}
		})
	})
	if _, err := f.fileDrafts(d); !errors.Is(err, errEpicSplitPending) {
		t.Fatal(err)
	}
	f.replanStep(actAssessEpicSplit)
	f.edit(func(st *ghState) { st.FailOn = "POST issues/30/sub_issues" })
	if _, err := f.fileDrafts(d); err == nil {
		t.Fatal("expected interrupted attachment")
	}
	f.restartReplan()
	ancestors, err := f.s.lineage(context.Background(), 101, nil)
	if err != nil || !slices.ContainsFunc(ancestors, func(a ancestor) bool {
		return a.issue.Number == 30 && slices.ContainsFunc(a.blockers, func(b github.Issue) bool { return b.Number == 40 })
	}) {
		t.Fatalf("original blocker lost during split: %+v, %v", ancestors, err)
	}
	o, err := f.s.observe(context.Background(), 1000)
	if err != nil || !slices.Contains(o.blockedBy, 40) {
		t.Fatalf("moved member lost its inherited wait: %+v, %v", o.blockedBy, err)
	}
	f.mustFile(d)
}

func TestFullEpicSplitAfterRacedRefusal(t *testing.T) {
	f, h, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
	f.edit(func(st *ghState) {
		st.SubIssues[30] = st.SubIssues[30][:99]
		delete(st.Parents, 1098)
		st.RefuseParent, st.ChildOnParentRefusal = 30, 1098
	})
	if _, err := f.fileDrafts(d); !errors.Is(err, errEpicSplitPending) {
		t.Fatalf("raced refusal: %v", err)
	}
	f.restartReplan()
	f.replanStep(actAssessEpicSplit)
	f.mustFile(d)
	if len(h.specs) != 1 || len(f.state().SubIssues[30]) != 100 {
		t.Fatal("raced refusal did not converge")
	}
}

func TestFullEpicSplitPermanentMoveRefusal(t *testing.T) {
	f, _, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
	if _, err := f.fileDrafts(d); !errors.Is(err, errEpicSplitPending) {
		t.Fatal(err)
	}
	f.replanStep(actAssessEpicSplit)
	f.edit(func(st *ghState) { st.RefuseParent = 101 })
	if _, err := f.fileDrafts(d); !isRefusal(err) {
		t.Fatalf("permanent refusal was retried as a transient error: %v", err)
	}
	f.restartReplan()
	if _, err := f.fileDrafts(d); !isRefusal(err) || f.writes("POST issues") != 2 {
		t.Fatalf("permanent refusal did not retain the plan: %v", err)
	}
}

// The home issue is closed only after its original draft and links land.
// Grouping on a merged design uses the Designer profile without replacing
// the author attempt or opening another PR.
func TestFullEpicSplitFinishesMergedFiling(t *testing.T) {
	f, h, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
	started := time.Now().Add(-time.Hour)
	f.edit(func(st *ghState) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "kind/design"})
		st.TrackPR = false
	})
	mergedDesign(f, doneRow(config.RoleDesigner, withProfile("two/c/low"), withHead("h1"), withStarted(started)))
	f.postDrafts(started, d)
	if err := f.reconcile(); !errors.Is(err, errEpicSplitPending) {
		t.Fatalf("first merged filing: %v", err)
	}
	if f.state().Issue.State != "open" {
		t.Fatal("closed source before its draft was placed")
	}
	f.restartReplan()
	f.replanStep(actAssessEpicSplit)
	f.restartReplan()
	f.replanStep(actFileDrafts)
	if f.state().Issue.State != "closed" || len(h.specs) != 1 || f.writes("POST issues") != 2 {
		t.Fatalf("filing was not completed once: state=%s, calls=%d, writes=%v", f.state().Issue.State, len(h.specs), f.state().Writes)
	}
}

func TestFullEpicSplitHundredthFits(t *testing.T) {
	f, h, d := fullEpicFixture(t)
	f.edit(func(st *ghState) {
		st.SubIssues[30] = st.SubIssues[30][:99]
		delete(st.Parents, 1098)
	})
	f.mustFile(d)
	if len(h.specs) != 0 || len(f.state().SubIssues[30]) != 100 || f.splitPlan() != nil {
		t.Fatal("the hundredth child triggered a split")
	}
}

// Reject matching by number alone, using a stale snapshot repository, or
// comparing repository names case-sensitively when rechecking a full epic.
func TestFullEpicSplitRechecksPendingChildRepository(t *testing.T) {
	for _, tt := range []struct {
		name       string
		memberRepo string
		storedRepo string
		wantSplit  bool
	}{
		{name: "same number in another repository", memberRepo: "other/repo", storedRepo: "other/repo", wantSplit: true},
		{name: "home repository in different case", memberRepo: "o/R"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, h, d := fullEpicFixture(t)
			if _, err := f.fileDrafts(d); !errors.Is(err, errEpicSplitPending) {
				t.Fatalf("first filing: %v", err)
			}
			p := f.splitPlan()
			if p == nil {
				t.Fatal("missing pending split")
			}
			p.Snapshot.PendingChild.Repository = tt.storedRepo
			number := p.Snapshot.PendingChild.Number
			f.edit(func(st *ghState) {
				child, _ := st.find(number)
				child.RepositoryURL = "https://api.github.com/repos/" + tt.memberRepo
				members := st.SubIssues[30]
				last := len(members) - 1
				delete(st.Parents, members[last].Number)
				if tt.wantSplit {
					child.ID = members[last].ID
				}
				members[last] = child
			})

			// RepositoryOf normalizes the listed child's repository to lowercase.
			f.s.gh.Repo = "O/R"
			err := f.s.applyEpicSplit(context.Background(), store.Batch{Source: p.Source, Home: 7, Key: p.Batch}, p)
			f.s.gh.Repo = "o/r"
			if tt.wantSplit {
				if !errors.Is(err, errEpicSplitPending) || f.splitPlan() == nil {
					t.Fatalf("expected the split to stay pending, got %v", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("rechecking the already attached child: %v", err)
			}
			f.edit(func(st *ghState) { st.Parents[number] = 30 })
			f.mustFile(d)
			if len(h.specs) != 0 || len(f.state().SubIssues[30]) != 100 || f.splitPlan() != nil {
				t.Fatal("the already attached child triggered a split")
			}
		})
	}
}

func TestFullEpicSplitReservesFreedPlacesForOriginalBatch(t *testing.T) {
	f, h, d := fullEpicFixture(t, splitResult(t, 1000, 1001, 1002))
	if _, err := f.fileDrafts(d); !errors.Is(err, errEpicSplitPending) {
		t.Fatal(err)
	}
	f.restartReplan()
	other := f.waitForSplitReservation()
	f.replanStep(actAssessEpicSplit)
	f.mustFile(d)
	f.assertSplitWaiterQueued()
	if _, err := f.s.fileDrafts(context.Background(), 8, 8, note, []issue.Draft{other}); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 1 || len(f.state().SubIssues[30]) != 100 || f.writes("POST issues") != 3 {
		t.Fatal("second filing did not use the remaining place")
	}
}

func (f *fixture) waitForSplitReservation() issue.Draft {
	f.t.Helper()
	f.add(github.Issue{Number: 8, Title: "Another home"})
	other := tableDraft()
	other.Parent, other.Distinct = 30, true
	if _, err := f.s.fileDrafts(context.Background(), 8, 8, note, []issue.Draft{other}); !errors.Is(err, errEpicSplitPending) {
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
	matched := tableDraft()
	f.add(github.Issue{Number: 50, Title: matched.Title, Body: matched.Body})
	started := time.Now().Add(-time.Hour)
	f.edit(func(st *ghState) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "kind/design"})
		st.TrackPR = false
	})
	mergedDesign(f, doneRow(config.RoleDesigner, withProfile("two/c/low"), withHead("h1"), withStarted(started)))
	f.postDrafts(started, d, matched)
	if err := f.reconcile(); !errors.Is(err, errEpicSplitPending) {
		t.Fatalf("expected a pending split: %v", err)
	}
	f.replanStep(actAssessEpicSplit)
	f.edit(func(st *ghState) { st.setIssueState(50, "closed", "not_planned") })
	f.must()
	assertHeld(t, f)
	if statements := f.statements(); f.state().Issue.State != "open" || f.writes("POST issues") != 1 ||
		len(statements) != 1 || !strings.Contains(statements[0], matched.Key) || !strings.Contains(statements[0], "#50") {
		t.Fatalf("expected a hold naming draft %q and #50, got %v, writes %v", matched.Key, statements, f.state().Writes)
	}

	f.edit(func(st *ghState) { st.setIssueState(50, "open", "") })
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
	f.edit(func(st *ghState) {
		if role == config.RoleDesigner {
			st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "kind/design"})
		}
		st.TrackPR = false
	})
	mergedDesign(f, doneRow(role, withProfile("two/c/low"), withHead("h1"), withStarted(started)))
	f.postDrafts(started, d)
	if err := f.reconcile(); !errors.Is(err, errEpicSplitPending) {
		t.Fatal(err)
	}
	f.replanStep(actAssessEpicSplit)
	f.edit(func(st *ghState) { st.RefuseParent = 101 })
	f.must()
	assertHeld(t, f)
	f.removeLabel(issue.LabelActionNeeded)
	f.must()
	f.restartReplan()
	f.must()
	if next := f.next(); next.kind != actNone || f.document().Ledger.Last().Outcome != issue.OutcomeFilingRefused ||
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
				f.edit(func(st *ghState) {
					st.SubIssues[30] = st.SubIssues[30][:99]
					delete(st.Parents, 1098)
				})
			}
			f.edit(func(st *ghState) {
				st.ListGraph, st.TrackPR = true, false
				st.Issue.State = "closed"
			})
			f.s.resync(ctx)
			doc := f.document()
			if applying {
				parents, err := splitParents(f.s.store)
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
			got, err := f.s.fileDrafts(ctx, 8, 8, note, []issue.Draft{d})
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
			f.edit(func(st *ghState) {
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
	if _, err := f.fileDrafts(d); !errors.Is(err, errEpicSplitPending) {
		t.Fatal(err)
	}
	if applying {
		f.replanStep(actAssessEpicSplit)
		f.edit(func(st *ghState) { st.FailOn = "POST issues/30/sub_issues" })
		if _, err := f.fileDrafts(d); err == nil || isRefusal(err) {
			t.Fatalf("expected interrupted attachment, got %v", err)
		}
	}
	return f, d
}

// Taking over a terminal split must finish the moves and verify attachment
// before filing, including when the replacement batch has the same source.
func TestFullEpicSplitFinishesAbandonedPlan(t *testing.T) {
	for _, home := range []int{7, 8} {
		t.Run(fmt.Sprintf("replacement-home-%d", home), func(t *testing.T) {
			f := terminalEpicSplit(t, config.RoleDesigner)
			f.edit(func(st *ghState) { st.RefuseParent = 0 })
			f.add(github.Issue{Number: 8, Title: "Another home"})
			d := tableDraft()
			d.Parent, d.Distinct = 30, true
			verify := func([]standing) error {
				// Re-registering the old batch after the replacement can
				// remove the replacement's reservation before verification.
				pending, err := f.s.store.PendingFiling(30)
				if err != nil {
					return err
				}
				if !pending {
					return errors.New("epic lost its reservation before the replacement filing finished")
				}
				return nil
			}
			got, err := f.s.fileDrafts(context.Background(), home, home, note, []issue.Draft{d}, filingHooks{verify: verify})
			if err != nil {
				t.Fatal(err)
			}
			st := f.state()
			if st.parentOf(1000) != 101 || st.parentOf(1001) != 101 || st.parentOf(101) != 30 ||
				st.parentOf(got[0].Issue.Number) != 30 || st.parentOf(100) != 0 {
				t.Fatalf("wrong completed hierarchy: %v", st.Parents)
			}
			doc := f.document()
			if doc.EpicSplit != nil || len(doc.CompletedEpicSplits) != 1 || doc.CompletedEpicSplits[0].Refused {
				t.Fatalf("finished split not archived as completed: %+v, %+v", doc.EpicSplit, doc.CompletedEpicSplits)
			}
		})
	}
}

// Reject requesting another plan for the same placement after a takeover,
// including a plan that would give its groups different filing keys.
func TestFullEpicSplitRetryAfterTakeover(t *testing.T) {
	f, h, d := fullEpicFixture(t, splitResult(t, 1000, 1001), splitResult(t, 1002, 1003))
	if _, err := f.fileDrafts(d); !errors.Is(err, errEpicSplitPending) {
		t.Fatal(err)
	}
	f.restartReplan()
	other := f.waitForSplitReservation()
	f.replanStep(actAssessEpicSplit)
	// The two filings have created their pending children before the group.
	const group = 102
	f.edit(func(st *ghState) { st.RefuseParent = group })
	if _, err := f.fileDrafts(d); !isRefusal(err) {
		t.Fatalf("expected a move refusal, got %v", err)
	}
	f.edit(func(st *ghState) { st.RefuseParent = 0 })
	if _, err := f.s.fileDrafts(context.Background(), 8, 8, note, []issue.Draft{other}); err != nil {
		t.Fatal(err)
	}
	f.restartReplan()
	doc := f.document()
	before := f.state()
	if doc.EpicSplit != nil || len(doc.CompletedEpicSplits) != 1 || doc.CompletedEpicSplits[0].Refused ||
		len(before.SubIssues[30]) != 100 || before.parentOf(100) != 0 || len(before.SubIssues[group]) != 2 {
		t.Fatalf("takeover did not complete the split and fill the epic: splits %v, parents %v", doc.CompletedEpicSplits, before.Parents)
	}
	specs, creates := len(h.specs), f.writes("POST issues")
	moveRoute := fmt.Sprintf("POST issues/%d/sub_issues", group)
	moves := f.writes(moveRoute)
	if _, err := f.fileDrafts(d); err != refusal("The epic is still full after its recorded split.") {
		t.Fatalf("retry should refuse the full epic, got %v", err)
	}
	after := f.state()
	if f.splitPlan() != nil || len(h.specs) != specs || f.writes("POST issues") != creates ||
		f.writes(moveRoute) != moves ||
		!slices.EqualFunc(before.SubIssues[group], after.SubIssues[group], func(a, b github.Issue) bool { return a.Number == b.Number }) {
		t.Fatal("retry requested another split or changed the earlier group")
	}
}

// Reject treating a completed split for another child or epic as consuming
// the pending child's split at this epic.
func TestFullEpicSplitCanAdvanceToAnotherChild(t *testing.T) {
	f, _, first := fullEpicFixture(t, splitResult(t, 1000, 1001))
	second := tableDraft()
	second.Parent, second.Distinct = 30, true
	if _, err := f.fileDrafts(first, second); !errors.Is(err, errEpicSplitPending) {
		t.Fatal(err)
	}
	f.restartReplan()
	f.replanStep(actAssessEpicSplit)
	if err := f.s.store.Edit(7, func(doc *issue.Document) {
		doc.CompletedEpicSplits = append(doc.CompletedEpicSplits, issue.EpicSplit{
			Source: doc.EpicSplit.Source, Batch: doc.EpicSplit.Batch, Epic: 40, Key: second.FilingKey(),
		})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.fileDrafts(first, second); !errors.Is(err, errEpicSplitPending) {
		t.Fatalf("the second child should request a split, got %v", err)
	}
	doc := f.document()
	if p := doc.EpicSplit; p == nil || p.Key != second.FilingKey() || p.Epic != 30 {
		t.Fatalf("expected a split for the second child at epic 30, got %+v", p)
	}
	if len(doc.CompletedEpicSplits) != 2 || doc.CompletedEpicSplits[1].Key != first.FilingKey() ||
		doc.CompletedEpicSplits[1].Epic != 30 || doc.CompletedEpicSplits[1].Refused {
		t.Fatalf("expected the first child's split to be completed: %+v", doc.CompletedEpicSplits)
	}
}

// Reject a closure stop that depends on a pull request or split bookkeeping.
func TestFullEpicSplitRecoveryPreservesClosureRefusal(t *testing.T) {
	const epic = 50
	result := moveQueueRequirements()
	result.Drafts[0].Parent = epic
	f, h := closureFixture(t, result, false, splitResult(t, 1000, 1001))
	f.fillEpic(epic)
	f.replanStep(actTriage)
	f.replanStep(actAssessClosure)
	if err := f.reconcile(); !errors.Is(err, errEpicSplitPending) {
		t.Fatalf("first closure filing: %v", err)
	}
	f.replanStep(actAssessEpicSplit)
	f.edit(func(st *ghState) { st.RefuseParent = 101 })
	f.replanStep(actApplyClosure)
	assertHeld(t, f)
	f.removeLabel(issue.LabelActionNeeded)
	f.replanStep(actRelease)
	f.replanStep(actApplyClosure)
	ledger := f.document().Ledger
	if last := ledger.Last(); last == nil || last.Outcome != issue.OutcomeFilingRefused || last.Head != "" {
		t.Fatalf("expected a terminal closure refusal, got %+v", last)
	}
	assertNotHeld(t, f)
	if next := f.next(); next.kind != actNone {
		t.Fatalf("second refusal did not stop closure: %+v", next)
	}

	f.edit(func(st *ghState) { st.RefuseParent = 0 })
	f.add(github.Issue{Number: 8, Title: "Another home"})
	d := tableDraft()
	d.Parent, d.Distinct = epic, true
	if _, err := f.s.fileDrafts(context.Background(), 8, 8, note, []issue.Draft{d}); err != nil {
		t.Fatal(err)
	}
	if split := f.splitPlan(); split != nil {
		t.Fatalf("recovered split was not archived: %+v", split)
	}
	if next := f.next(); next.kind != actNone || !strings.Contains(next.reason, "filing refused") {
		t.Fatalf("recovery cleared the closure refusal: %+v", next)
	}

	attempts := len(h.specs)
	f.replanStep(actNone)
	if len(h.specs) != attempts {
		t.Fatalf("reconciliation started another attempt: %s", f.outcomes())
	}
	// The ledger alone must also suffice when no archived split is available.
	f.seed(func(doc *issue.Document) { doc.CompletedEpicSplits = nil })
	if next := f.next(); next.kind != actNone || !strings.Contains(next.reason, "filing refused") {
		t.Fatalf("closure refusal depended on archived splits: %+v", next)
	}
	f.edit(func(st *ghState) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
	})
	f.replanStep(actRecordHold)
	f.removeLabel(issue.LabelActionNeeded)
	f.replanStep(actRelease)
	if next := f.next(); next.kind == actNone {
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
			f.edit(func(st *ghState) { st.RefuseParent, st.ListGraph = 0, true })
			f.add(github.Issue{Number: 8, Title: "Another home"})
			d := tableDraft()
			d.Parent, d.Distinct = 30, true
			ctx := context.Background()
			if _, err := f.s.fileDrafts(ctx, home, home, note, []issue.Draft{d}); err != nil {
				t.Fatal(err)
			}
			f.s.resync(ctx)
			membership, err := f.s.store.Membership()
			if err != nil {
				t.Fatal(err)
			}
			st := f.state()
			if st.Issue.State != "open" || membership.Homes[7] || membership.Pending[100] || membership.Pending[101] || !f.s.selected[101] {
				t.Fatalf("terminal home or its drafts still reserved after recovery: homes %v, pending %v, selected %v", membership.Homes, membership.Pending, f.s.selected)
			}
			if err := f.s.reconcile(ctx, 101); err != nil {
				t.Fatal(err)
			}
			if group, _ := f.state().find(101); group.State != "closed" {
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
	f.edit(func(st *ghState) {
		st.RefuseParent = 0
		st.Parents[1000] = 50
		st.SubIssues[30] = slices.DeleteFunc(st.SubIssues[30], func(i github.Issue) bool { return i.Number == 1000 })
	})
	f.add(github.Issue{Number: 8, Title: "Waiting home"})
	waiting, _ := f.state().find(8)
	d := tableDraft()
	d.Parent, d.Distinct = 30, true
	o := observed{Snapshot: issue.Snapshot{Issue: waiting, PR: &github.PR{Number: 80, State: "closed", Merged: true}, FollowUps: []issue.Draft{d}}}
	ctx := context.Background()
	if err := f.s.fileMerged(ctx, o, func(st issue.Statement) error { return f.s.handOver(ctx, o, st) }); err != nil {
		t.Fatal(err)
	}
	st := f.state()
	waiting, _ = st.find(8)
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
		st.parentOf(1000) != 50 || st.parentOf(102) != 0 {
		t.Fatalf("conflict changed the abandoned filing: %+v, parents %v", after, st.Parents)
	}
	if membership, err := f.s.store.Membership(); err != nil || membership.Homes[7] {
		t.Fatalf("conflicted takeover reactivated the abandoned home: homes %v, err %v", membership.Homes, err)
	}
}

// A live split still owns the first freed place, even after moves have begun.
func TestFullEpicSplitLiveApplicationKeepsReservation(t *testing.T) {
	f, _, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
	if _, err := f.fileDrafts(d); !errors.Is(err, errEpicSplitPending) {
		t.Fatal(err)
	}
	f.replanStep(actAssessEpicSplit)
	f.edit(func(st *ghState) { st.FailOn = "POST issues/30/sub_issues" })
	if _, err := f.fileDrafts(d); err == nil || isRefusal(err) {
		t.Fatalf("expected interrupted attachment, got %v", err)
	}
	f.add(github.Issue{Number: 8, Title: "Another home"})
	other := tableDraft()
	other.Parent, other.Distinct = 30, true
	if _, err := f.s.fileDrafts(context.Background(), 8, 8, note, []issue.Draft{other}); !errors.Is(err, errEpicSplitPending) {
		t.Fatalf("live application did not keep its reservation: %v", err)
	}
	if p := f.splitPlan(); p == nil || !p.Applying || p.Refused || f.parentOf(101) != 0 || f.parentOf(102) != 0 {
		t.Fatalf("waiting filing changed a live split: %+v, parents %v", p, f.state().Parents)
	}
}

// Reject applying a grouping to whatever request is active when it arrives. The
// request it answers may have been archived, and another staged, while the
// Designer ran.
func TestEpicGroupingAnswersOnlyItsRequest(t *testing.T) {
	asked := issue.EpicSplit{Source: 1, Batch: "batch", Key: "key", Epic: 2}
	for _, tc := range []struct {
		name   string
		active *issue.EpicSplit
		want   string
	}{
		{name: "same", active: &issue.EpicSplit{Source: 1, Batch: "batch", Key: "key"}, want: "Epic grouping refused: no groups"},
		{name: "archived"},
		{name: "another source", active: &issue.EpicSplit{Source: 3, Batch: "batch", Key: "key"}},
		{name: "another batch", active: &issue.EpicSplit{Source: 1, Batch: "later", Key: "key"}},
		{name: "another draft", active: &issue.EpicSplit{Source: 1, Batch: "batch", Key: "later"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := issue.Document{EpicSplit: tc.active}
			rec := issue.Attempt{Role: config.RoleDesigner, Started: time.Now(), Outcome: issue.OutcomeFailed, Detail: "no groups"}
			if err := (groupedEpic{request: asked, rec: rec}).Apply(7, &d); err != nil {
				t.Fatal(err)
			}
			got := ""
			if d.EpicSplit != nil {
				got = d.EpicSplit.Failure
			}
			if got != tc.want || len(d.Ledger.Attempts) != 1 {
				t.Errorf("failure = %q, want %q; attempts = %+v", got, tc.want, d.Ledger.Attempts)
			}
		})
	}
}

// Reject asking the Designer on the role's instructions or the attempt's
// timeout in place of the split template's.
func TestEpicGroupingAsksOnTheSplitTemplate(t *testing.T) {
	template, err := roles.Load("designer-split")
	if err != nil {
		t.Fatal(err)
	}
	cfg := &config.Config{Roles: map[string]config.RoleSpec{config.RoleDesigner: {Profiles: []string{"two/c/low"}}}}
	cfg.Limits.AttemptTimeout.Duration = 100 * template.Limits.TurnRuntime
	j := &epicSplitJob{cfg: func() *config.Config { return cfg }, base: func() string { return "main" }}
	c := &fakeContext{ask: func(*issue.Attempt, jobs.Turn) (jobs.Reply, error) {
		return jobs.Reply{Outcome: issue.OutcomeFailed}, nil
	}}
	if _, err := j.Run(t.Context(), c, issue.Snapshot{EpicSplit: &issue.EpicSplit{Brief: "group"}}); err != nil {
		t.Fatal(err)
	}
	if len(c.turns) != 1 {
		t.Fatalf("turns = %d", len(c.turns))
	}
	turn := c.turns[0]
	if turn.Instructions == nil || !strings.Contains(turn.Instructions.Text, "epic split mode") ||
		turn.Timeout != template.Limits.TurnRuntime || template.Limits.TurnRuntime <= 0 {
		t.Errorf("instructions = %+v, timeout = %v", turn.Instructions, turn.Timeout)
	}
}
