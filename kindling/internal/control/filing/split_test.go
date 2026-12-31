package filing_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// epicLimit stands for GitHub's sub-issue limit in tests of full epics, which
// behave the same at any size.
const epicLimit = 5

// lastTask is the last closed task fillEpic files.
const lastTask = 1000 + epicLimit - 2

// fillEpic lowers how many sub-issues an epic holds to epicLimit and fills epic
// with issue 7 and closed tasks numbered from 1000.
func (f *fixture) fillEpic(epic int) {
	f.t.Helper()
	f.childLimit = epicLimit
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

// fullEpic is a filing from issue 7 under the full epic 30, and a draft that
// needs a place there.
func fullEpic(t *testing.T) (*fixture, issue.Draft) {
	t.Helper()
	f := newFiling(t, "kindling")
	f.fillEpic(30)
	d := filingtest.LeaseDraft()
	d.Parent, d.Distinct = 30, true
	return f, d
}

func (f *fixture) splitPlan() *issue.EpicSplit {
	f.t.Helper()
	doc, err := f.store.Load(7)
	if err != nil {
		f.t.Fatal(err)
	}
	return doc.EpicSplit
}

// group answers issue 7's pending split, as the split designer does, with one
// new epic that takes members.
func (f *fixture) group(members ...int) {
	f.t.Helper()
	p := f.splitPlan()
	if p == nil {
		f.t.Fatal("no split is pending")
	}
	p.Groups = []issues.SplitGroup{{Key: "related", Title: "Related completed work", Body: "**Done when:** Related work is complete.", Members: members}}
	if err := f.store.Edit(7, func(doc *issue.Document) { doc.EpicSplit = p }); err != nil {
		f.t.Fatal(err)
	}
}

// stage files d until it waits for a split, and groups members.
func (f *fixture) stage(d issue.Draft, members ...int) {
	f.t.Helper()
	if _, err := f.fileDrafts(d); !errors.Is(err, filing.ErrSplitPending) {
		f.t.Fatalf("first filing: %v", err)
	}
	f.group(members...)
}

// waitForSplitReservation files from issue 8 under the reserved epic 30, and
// returns its draft.
func (f *fixture) waitForSplitReservation() issue.Draft {
	f.t.Helper()
	f.add(github.Issue{Number: 8, Title: "Another home"})
	other := filingtest.TableDraft()
	other.Parent, other.Distinct = 30, true
	if _, err := f.filer.File(context.Background(), 8, 8, note, []issue.Draft{other}); !errors.Is(err, filing.ErrSplitPending) {
		f.t.Fatalf("second filing: %v", err)
	}
	clear(f.woken)
	return other
}

// Reject attaching a new group while its parent is still full,
// regrouping after the first move frees a place, or duplicating an issue after
// its create response is lost.
func TestFullEpicSplitRecoversEveryWrite(t *testing.T) {
	for failAt := 0; failAt <= 5; failAt++ {
		for _, lost := range []bool{false, true} {
			t.Run(fmt.Sprintf("write-%d-lost-%t", failAt, lost), func(t *testing.T) {
				f, d := fullEpic(t)
				if _, err := f.fileDrafts(d); !errors.Is(err, filing.ErrSplitPending) {
					t.Fatalf("first filing: %v", err)
				}
				if f.writes("POST issues/30/sub_issues") != 0 {
					t.Fatal("attempted to attach past the limit")
				}
				if p := f.splitPlan(); p == nil || !strings.Contains(p.Brief, "movable=true") {
					t.Fatalf("wrong grouping request: %+v", p)
				}
				f.reopenStore()
				f.group(1000, 1001)
				f.reopenStore()
				if failAt != 0 {
					f.edit(func(st *githubtest.State) { st.FailAt, st.Lost = len(st.Writes)+failAt, lost })
					// A lost move response may be settled in the same pass.
					_, _ = f.fileDrafts(d)
					f.reopenStore()
				}
				got := f.mustFile(d)
				st := f.state()
				_, duplicate := st.Find(102)
				if len(st.SubIssues[30]) != epicLimit || len(st.SubIssues[101]) != 2 || st.ParentOf(101) != 30 || st.ParentOf(got[0].Issue.Number) != 30 ||
					st.ParentOf(1000) != 101 || st.ParentOf(1001) != 101 || duplicate {
					t.Fatalf("wrong converged hierarchy: parent=%v group=%v writes=%v", st.Parents, st.SubIssues[101], st.Writes)
				}
				before := len(st.Writes)
				f.mustFile(d)
				if f.splitPlan() != nil || len(f.state().Writes) != before {
					t.Fatal("repeat requested a grouping or wrote again")
				}
				if joined, err := f.store.Membership(); err != nil {
					t.Fatal(err)
				} else if _, ok := joined.Joined[101]; !ok {
					t.Fatal("group with closed children not registered for closure")
				}
				if !f.woken[101] {
					t.Fatal("group with closed members was not requeued")
				}
			})
		}
	}
}

// Reject using the snapshot's eligibility instead of checking holds on resume.
func TestFullEpicSplitHonorsDeliveryPRHoldOnResume(t *testing.T) {
	f, d := fullEpic(t)
	f.edit(func(st *githubtest.State) {
		pr := github.PR{Number: 71, State: "open"}
		pr.Head.Ref = issue.BranchName(1000)
		st.OtherPRs = []github.PR{pr}
	})
	f.stage(d, 1000, 1001)
	f.edit(func(st *githubtest.State) { st.FailOn = "POST issues/101/sub_issues" })
	if _, err := f.fileDrafts(d); err == nil || isRefusal(err) {
		t.Fatalf("expected an interrupted move, got %v", err)
	}
	if p := f.splitPlan(); p == nil || !p.Applying {
		t.Fatal("split did not reach application")
	}
	f.edit(func(st *githubtest.State) {
		st.OtherPRs[0].Labels = []github.Label{{Name: issue.LabelActionNeeded}}
	})
	f.reopenStore()
	if _, err := f.fileDrafts(d); !isRefusal(err) || !strings.Contains(err.Error(), "Split child #1000 is no longer eligible to move.") {
		t.Fatalf("expected a refusal for the held child, got %v", err)
	}
	if got := f.state().ParentOf(1000); got != 30 {
		t.Fatalf("held child parent = #%d, want #30", got)
	}
}

func TestFullEpicSplitPreservesThirdParent(t *testing.T) {
	f, d := fullEpic(t)
	f.stage(d, 1000, 1001)
	f.edit(func(st *githubtest.State) { st.FailOn = "POST issues/101/sub_issues" })
	if _, err := f.fileDrafts(d); err == nil {
		t.Fatal("expected interrupted move")
	}
	f.addEpic(40)
	f.edit(func(st *githubtest.State) {
		st.Parents[1000] = 40
		st.SubIssues[30] = slices.DeleteFunc(st.SubIssues[30], func(i github.Issue) bool { return i.Number == 1000 })
	})
	f.reopenStore()
	if _, err := f.fileDrafts(d); !isRefusal(err) || f.state().ParentOf(1000) != 40 {
		t.Fatalf("conflicting move was overwritten: %v", err)
	}
	if pending, err := f.store.PendingFiling(30); err != nil || !pending {
		t.Fatalf("affected epic was left eligible to close: %v, %v", pending, err)
	}
}

// A group which has taken members but is still unattached keeps the original
// ancestor's blockers visible until the membership is verified.
func TestFullEpicSplitInheritsBlockersDuringInterruptedMove(t *testing.T) {
	f, d := fullEpic(t)
	f.add(github.Issue{Number: 40, Title: "Open blocker"})
	f.edit(func(st *githubtest.State) { st.Edges = map[int][]int{30: {40}} })
	f.stage(d, 1000, 1001)
	f.edit(func(st *githubtest.State) { st.FailOn = "POST issues/30/sub_issues" })
	if _, err := f.fileDrafts(d); err == nil {
		t.Fatal("expected interrupted attachment")
	}
	f.reopenStore()
	ancestors, err := f.filer.Lineage(context.Background(), 101, nil)
	if err != nil || !slices.ContainsFunc(ancestors, func(a issue.Ancestor) bool {
		return a.Issue.Number == 30 && slices.ContainsFunc(a.Blockers, func(b github.Issue) bool { return b.Number == 40 })
	}) {
		t.Fatalf("original blocker lost during split: %+v, %v", ancestors, err)
	}
	f.mustFile(d)
}

func TestFullEpicSplitAfterRacedRefusal(t *testing.T) {
	f, d := fullEpic(t)
	f.edit(func(st *githubtest.State) {
		st.SubIssues[30] = st.SubIssues[30][:epicLimit-1]
		delete(st.Parents, lastTask)
		st.RefuseParent, st.ChildOnParentRefusal = 30, lastTask
	})
	if _, err := f.fileDrafts(d); !errors.Is(err, filing.ErrSplitPending) {
		t.Fatalf("raced refusal: %v", err)
	}
	f.reopenStore()
	f.group(1000, 1001)
	f.mustFile(d)
	if f.splitPlan() != nil || len(f.state().SubIssues[30]) != epicLimit {
		t.Fatal("raced refusal did not converge")
	}
}

func TestFullEpicSplitPermanentMoveRefusal(t *testing.T) {
	f, d := fullEpic(t)
	f.stage(d, 1000, 1001)
	f.edit(func(st *githubtest.State) { st.RefuseParent = 101 })
	if _, err := f.fileDrafts(d); !isRefusal(err) {
		t.Fatalf("permanent refusal was retried as a transient error: %v", err)
	}
	f.reopenStore()
	if _, err := f.fileDrafts(d); !isRefusal(err) || f.writes("POST issues") != 2 {
		t.Fatalf("permanent refusal did not retain the plan: %v", err)
	}
}

func TestFullEpicSplitLastPlaceFits(t *testing.T) {
	f, d := fullEpic(t)
	f.edit(func(st *githubtest.State) {
		st.SubIssues[30] = st.SubIssues[30][:epicLimit-1]
		delete(st.Parents, lastTask)
	})
	f.mustFile(d)
	if len(f.state().SubIssues[30]) != epicLimit || f.splitPlan() != nil {
		t.Fatal("the last place triggered a split")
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
			f, d := fullEpic(t)
			if _, err := f.fileDrafts(d); !errors.Is(err, filing.ErrSplitPending) {
				t.Fatalf("first filing: %v", err)
			}
			p := f.splitPlan()
			if p == nil {
				t.Fatal("missing pending split")
			}
			p.Snapshot.PendingChild.Repository = tt.storedRepo
			number := p.Snapshot.PendingChild.Number
			f.edit(func(st *githubtest.State) {
				child, _ := st.Find(number)
				child.RepositoryURL = "https://api.github.com/repos/" + tt.memberRepo
				members := st.SubIssues[30]
				last := len(members) - 1
				delete(st.Parents, members[last].Number)
				if tt.wantSplit {
					child.ID = members[last].ID
				}
				members[last] = child
			})

			if err := f.store.Edit(7, func(doc *issue.Document) { doc.EpicSplit = p }); err != nil {
				t.Fatal(err)
			}

			// RepositoryOf normalizes the listed child's repository to lowercase.
			f.gh.Repo = "O/R"
			_, err := f.fileDrafts(d)
			f.gh.Repo = "o/r"
			if tt.wantSplit {
				if !errors.Is(err, filing.ErrSplitPending) || f.splitPlan() == nil {
					t.Fatalf("expected the split to stay pending, got %v", err)
				}
				return
			}
			// The listed child counts as placed, so filing waits for its
			// parent to show rather than for a split.
			if err == nil || !strings.Contains(err.Error(), "its parent is not yet visible") {
				t.Fatalf("rechecking the already attached child: %v", err)
			}
			f.edit(func(st *githubtest.State) { st.Parents[number] = 30 })
			f.mustFile(d)
			if len(f.state().SubIssues[30]) != epicLimit || f.splitPlan() != nil {
				t.Fatal("the already attached child triggered a split")
			}
		})
	}
}

func TestFullEpicSplitReservesFreedPlacesForOriginalBatch(t *testing.T) {
	f, d := fullEpic(t)
	f.stage(d, 1000, 1001, 1002)
	f.reopenStore()
	other := f.waitForSplitReservation()
	f.mustFile(d)
	if !f.woken[8] {
		t.Fatal("second filing was not requeued when the reservation ended")
	}
	if _, err := f.filer.File(context.Background(), 8, 8, note, []issue.Draft{other}); err != nil {
		t.Fatal(err)
	}
	if f.splitPlan() != nil || len(f.state().SubIssues[30]) != epicLimit || f.writes("POST issues") != 3 {
		t.Fatal("second filing did not use the remaining place")
	}
}

// Taking over a refused split must finish the moves and verify attachment
// before filing, including when the replacement batch has the same source.
func TestFullEpicSplitFinishesAbandonedPlan(t *testing.T) {
	for _, home := range []int{7, 8} {
		t.Run(fmt.Sprintf("replacement-home-%d", home), func(t *testing.T) {
			f, first := fullEpic(t)
			f.stage(first, 1000, 1001)
			f.edit(func(st *githubtest.State) { st.RefuseParent = 101 })
			if _, err := f.fileDrafts(first); !isRefusal(err) {
				t.Fatalf("expected a move refusal, got %v", err)
			}
			f.edit(func(st *githubtest.State) { st.RefuseParent = 0 })
			f.add(github.Issue{Number: 8, Title: "Another home"})
			d := filingtest.TableDraft()
			d.Parent, d.Distinct = 30, true
			verify := func([]filing.Standing) error {
				// Re-registering the old batch after the replacement can
				// remove the replacement's reservation before verification.
				pending, err := f.store.PendingFiling(30)
				if err != nil {
					return err
				}
				if !pending {
					return errors.New("epic lost its reservation before the replacement filing finished")
				}
				return nil
			}
			got, err := f.filer.File(context.Background(), home, home, note, []issue.Draft{d}, filing.Hooks{Verify: verify})
			if err != nil {
				t.Fatal(err)
			}
			st := f.state()
			if st.ParentOf(1000) != 101 || st.ParentOf(1001) != 101 || st.ParentOf(101) != 30 ||
				st.ParentOf(got[0].Issue.Number) != 30 || st.ParentOf(100) != 0 {
				t.Fatalf("wrong completed hierarchy: %v", st.Parents)
			}
			doc, err := f.store.Load(7)
			if err != nil {
				t.Fatal(err)
			}
			if doc.EpicSplit != nil || len(doc.CompletedEpicSplits) != 1 || doc.CompletedEpicSplits[0].Refused {
				t.Fatalf("finished split not archived as completed: %+v, %+v", doc.EpicSplit, doc.CompletedEpicSplits)
			}
		})
	}
}

// Reject requesting another plan for the same placement after a takeover,
// including a plan that would give its groups different filing keys.
func TestFullEpicSplitRetryAfterTakeover(t *testing.T) {
	f, d := fullEpic(t)
	f.stage(d, 1000, 1001)
	f.reopenStore()
	other := f.waitForSplitReservation()
	// The two filings have created their pending children before the group.
	const group = 102
	f.edit(func(st *githubtest.State) { st.RefuseParent = group })
	if _, err := f.fileDrafts(d); !isRefusal(err) {
		t.Fatalf("expected a move refusal, got %v", err)
	}
	f.edit(func(st *githubtest.State) { st.RefuseParent = 0 })
	if _, err := f.filer.File(context.Background(), 8, 8, note, []issue.Draft{other}); err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	doc, err := f.store.Load(7)
	if err != nil {
		t.Fatal(err)
	}
	before := f.state()
	if doc.EpicSplit != nil || len(doc.CompletedEpicSplits) != 1 || doc.CompletedEpicSplits[0].Refused ||
		len(before.SubIssues[30]) != epicLimit || before.ParentOf(100) != 0 || len(before.SubIssues[group]) != 2 {
		t.Fatalf("takeover did not complete the split and fill the epic: splits %v, parents %v", doc.CompletedEpicSplits, before.Parents)
	}
	creates := f.writes("POST issues")
	moveRoute := fmt.Sprintf("POST issues/%d/sub_issues", group)
	moves := f.writes(moveRoute)
	if _, err := f.fileDrafts(d); err != filing.Refusal("The epic is still full after its recorded split.") {
		t.Fatalf("retry should refuse the full epic, got %v", err)
	}
	after := f.state()
	if f.splitPlan() != nil || f.writes("POST issues") != creates ||
		f.writes(moveRoute) != moves ||
		!slices.EqualFunc(before.SubIssues[group], after.SubIssues[group], func(a, b github.Issue) bool { return a.Number == b.Number }) {
		t.Fatal("retry requested another split or changed the earlier group")
	}
}

// Reject treating a completed split for another child or epic as consuming
// the pending child's split at this epic.
func TestFullEpicSplitCanAdvanceToAnotherChild(t *testing.T) {
	f, first := fullEpic(t)
	second := filingtest.TableDraft()
	second.Parent, second.Distinct = 30, true
	if _, err := f.fileDrafts(first, second); !errors.Is(err, filing.ErrSplitPending) {
		t.Fatal(err)
	}
	f.reopenStore()
	f.group(1000, 1001)
	if err := f.store.Edit(7, func(doc *issue.Document) {
		doc.CompletedEpicSplits = append(doc.CompletedEpicSplits, issue.EpicSplit{
			Source: doc.EpicSplit.Source,
			Batch:  doc.EpicSplit.Batch,
			Epic:   40,
			Key:    second.FilingKey(),
		})
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := f.fileDrafts(first, second); !errors.Is(err, filing.ErrSplitPending) {
		t.Fatalf("the second child should request a split, got %v", err)
	}
	doc, err := f.store.Load(7)
	if err != nil {
		t.Fatal(err)
	}
	if p := doc.EpicSplit; p == nil || p.Key != second.FilingKey() || p.Epic != 30 {
		t.Fatalf("expected a split for the second child at epic 30, got %+v", p)
	}
	if len(doc.CompletedEpicSplits) != 2 || doc.CompletedEpicSplits[1].Key != first.FilingKey() ||
		doc.CompletedEpicSplits[1].Epic != 30 || doc.CompletedEpicSplits[1].Refused {
		t.Fatalf("expected the first child's split to be completed: %+v", doc.CompletedEpicSplits)
	}
}

// A live split still owns the first freed place, even after moves have begun.
func TestFullEpicSplitLiveApplicationKeepsReservation(t *testing.T) {
	f, d := fullEpic(t)
	f.stage(d, 1000, 1001)
	f.edit(func(st *githubtest.State) { st.FailOn = "POST issues/30/sub_issues" })
	if _, err := f.fileDrafts(d); err == nil || isRefusal(err) {
		t.Fatalf("expected interrupted attachment, got %v", err)
	}
	f.waitForSplitReservation()
	if p := f.splitPlan(); p == nil || !p.Applying || p.Refused || f.parentOf(101) != 0 || f.parentOf(102) != 0 {
		t.Fatalf("waiting filing changed a live split: %+v, parents %v", p, f.state().Parents)
	}
}
