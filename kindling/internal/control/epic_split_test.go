package control

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func splitResult(t *testing.T, members ...int) string {
	t.Helper()
	return marshal(t, map[string]any{
		"status": "done", "need": nil,
		"groups": []issues.SplitGroup{{Key: "related", Title: "Related completed work", Body: "**Done when:** Related work is complete.", Members: members}},
	})
}

func fullEpicFixture(t *testing.T, results ...string) (*fixture, *scriptedReviewer, draft) {
	t.Helper()
	f, h := replanFixture(t, results, "test \"$KINDLING_TEST_WORK_MOUNT\" = --ro-bind", "test \"$KINDLING_TEST_WORK_MOUNT\" = --ro-bind")
	f.addEpic(30)
	children := []github.Issue{f.state().Issue}
	for n := 1000; n < 1099; n++ {
		i := github.Issue{Number: n, ID: int64(n) * 1000, Title: fmt.Sprintf("Completed task %d", n), State: "closed", User: github.User{Login: "me"}}
		f.add(i)
		children = append(children, i)
	}
	f.edit(func(st *ghState) {
		st.SubIssues = map[int][]github.Issue{30: children}
		st.Parents = map[int]int{}
		for _, child := range children {
			st.Parents[child.Number] = 30
		}
		st.Parent = 30
	})
	d := leaseDraft()
	d.Parent = 30
	d.Distinct = true
	return f, h, d
}

func (f *fixture) splitPlan() *epicSplit {
	f.t.Helper()
	doc, err := f.s.store.load(7)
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
				if joined, err := f.s.store.membership(); err != nil {
					t.Fatal(err)
				} else if _, ok := joined.joined[101]; !ok {
					t.Fatal("group with closed children not registered for closure")
				}
				if !f.s.queue.any(func(n int) bool { return n == 101 }, false) {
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
		unheld.Head.Ref = branchName(1000)
		held := &github.PR{Number: 72, State: "open", Labels: []github.Label{{Name: labelActionNeeded}}}
		held.Head.Ref = branchName(1002)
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
		pr.Head.Ref = branchName(1000)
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
		st.OtherPRs[0].Labels = []github.Label{{Name: labelActionNeeded}}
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
	if pending, err := f.s.store.pendingFiling(30); err != nil || !pending {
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
			err := f.s.applyEpicSplit(context.Background(), filingBatch{source: p.Source, home: 7, key: p.Batch}, p)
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
	if _, err := f.s.fileDrafts(context.Background(), 8, 8, note, []draft{other}); err != nil {
		t.Fatal(err)
	}
	if len(h.specs) != 1 || len(f.state().SubIssues[30]) != 100 || f.writes("POST issues") != 3 {
		t.Fatal("second filing did not use the remaining place")
	}
}

func (f *fixture) waitForSplitReservation() draft {
	f.t.Helper()
	f.add(github.Issue{Number: 8, Title: "Another home"})
	other := tableDraft()
	other.Parent, other.Distinct = 30, true
	if _, err := f.s.fileDrafts(context.Background(), 8, 8, note, []draft{other}); !errors.Is(err, errEpicSplitPending) {
		f.t.Fatalf("second filing: %v", err)
	}
	f.drain()
	return other
}

func (f *fixture) assertSplitWaiterQueued() {
	f.t.Helper()
	if !f.s.queue.any(func(n int) bool { return n == 8 }, false) {
		f.t.Fatal("second filing was not requeued when the reservation ended")
	}
}

func TestFullEpicSplitMergedRefusalSettles(t *testing.T) {
	f, h, d := fullEpicFixture(t, splitResult(t, 1000, 1001))
	started := time.Now().Add(-time.Hour)
	f.edit(func(st *ghState) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "kind/design"})
		st.TrackPR = false
	})
	mergedDesign(f, doneRow(config.RoleDesigner, withProfile("two/c/low"), withHead("h1"), withStarted(started)))
	f.postDrafts(started, d)
	if err := f.reconcile(); !errors.Is(err, errEpicSplitPending) {
		t.Fatal(err)
	}
	f.replanStep(actAssessEpicSplit)
	f.edit(func(st *ghState) { st.RefuseParent = 101 })
	f.must()
	assertHeld(t, f)
	f.removeLabel(labelActionNeeded)
	f.must()
	f.restartReplan()
	f.must()
	if next := f.next(); next.kind != actNone || f.document().Ledger.last().Outcome != outcomeFilingRefused ||
		f.state().Issue.State != "open" || len(h.specs) != 1 {
		t.Fatalf("the second refusal did not terminate filing: %+v, %s", next, f.outcomes())
	}
	assertNotHeld(t, f)
}
