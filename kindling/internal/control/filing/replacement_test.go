package filing_test

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selection"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
	"github.com/katl-dev/orchestrator/roles"
)

var replacementGrant = time.Date(2026, 12, 28, 12, 0, 0, 0, time.UTC)

func replacementParts() []issue.Draft {
	return []issue.Draft{
		{Key: "prepare", Kind: issue.DraftTask, Title: "Prepare the release view", Body: "**Done when:** The view lists drafts.", KindlingChange: true, Defect: issue.DefectNone},
		{Key: "publish", Kind: issue.DraftTask, Title: "Publish the release view", Body: "**Done when:** The view lists published releases.", Defect: issue.DefectFailsCheck},
	}
}

func (f *fixture) reserveReplacement(pr *github.PR, labels []string, parts []issue.Draft) {
	f.t.Helper()
	source, _, err := f.gh.IssueGraph(context.Background(), 7)
	if err != nil {
		f.t.Fatal(err)
	}
	err = f.filer.ReserveReplacement(context.Background(), filing.Replacement{
		Grant:          replacementGrant,
		Action:         issues.FileReviewedReplacementPart,
		Allowance:      issues.DivisionAllowance{OrdinarySlotsRemaining: 1},
		Source:         source,
		PR:             pr,
		Parts:          parts,
		WorkflowLabels: labels,
	})
	if err != nil {
		f.t.Fatal(err)
	}
}

func (f *fixture) fileReplacement() error {
	_, err := f.filer.FileReplacement(context.Background(), 7, replacementGrant, filing.Hooks{})
	return err
}

func (f *fixture) replacementIssues() []github.Issue {
	return slices.DeleteFunc(f.created(), func(i github.Issue) bool {
		o, err := issue.OriginOf(i, f.trusts)
		return err != nil || o == nil || o.For != 7
	})
}

func (f *fixture) assertReplacementFenced(want bool) {
	f.t.Helper()
	m, err := f.store.Membership()
	if err != nil {
		f.t.Fatal(err)
	}
	if m.Homes[7] != want {
		f.t.Fatalf("replacement home registered = %t, want %t", m.Homes[7], want)
	}
	rules := selection.Rules{Trusts: f.trusts}
	for _, i := range f.replacementIssues() {
		if rules.UnverifiedDraft(i, m) != want {
			f.t.Errorf("issue #%d fenced = %t, want %t", i.Number, !want, want)
		}
	}
}

// Reject a second create after a lost reply, placement abandonment on restart,
// or release as soon as the predecessor link is verified.
func TestReplacementRecoversEveryFilingWrite(t *testing.T) {
	for failAt := 1; failAt <= 5; failAt++ {
		t.Run(fmt.Sprint(failAt), func(t *testing.T) {
			f := newFiling(t, "kindling", "area/kindling")
			f.addEpic(30)
			f.edit(func(st *githubtest.State) {
				st.Parent = 30
				st.Parents = map[int]int{7: 30}
				st.FailAt, st.Lost = failAt, true
			})
			f.reserveReplacement(nil, nil, replacementParts())
			_ = f.fileReplacement()
			f.assertReplacementFenced(true)
			f.reopenStore()
			if err := f.fileReplacement(); err != nil {
				t.Fatal(err)
			}
			f.assertReplacementFenced(true)
			if err := f.filer.FinishReplacement(context.Background(), 7, replacementGrant); !isRefusal(err) {
				t.Fatalf("finish before source closure: %v", err)
			}
			if got := f.created(); len(got) != 2 || got[0].Number != 100 || got[1].Number != 101 ||
				f.parentOf(100) != 30 || f.parentOf(101) != 30 || fmt.Sprint(f.state().Edges[101]) != "[100]" {
				t.Fatalf("wrong recovered filing: %+v, writes %v", got, f.state().Writes)
			}
			if err := f.gh.CloseObsoleteIssue(context.Background(), 7); err != nil {
				t.Fatal(err)
			}
			f.reopenStore()
			if err := f.filer.ReleaseAbandoned(nil); err != nil {
				t.Fatal(err)
			}
			f.assertReplacementFenced(true)
			if err := f.fileReplacement(); err != nil {
				t.Fatal(err)
			}
			if err := f.filer.FinishReplacement(context.Background(), 7, replacementGrant); err != nil {
				t.Fatal(err)
			}
			f.assertReplacementFenced(false)
			if err := f.filer.FinishReplacement(context.Background(), 7, replacementGrant); err != nil {
				t.Fatal(err)
			}
			if len(f.replacementIssues()) != 2 {
				t.Fatal("finishing twice filed another issue")
			}
		})
	}
}

func TestReplacementCarriesOnlyDecidedMetadata(t *testing.T) {
	for _, priority := range []string{"", "p2"} {
		t.Run("priority="+priority, func(t *testing.T) {
			f := newFiling(t, "kindling", "area/kindling", issue.LabelNoPlan, issue.LabelBug, "priority/p0", "unrelated")
			f.cfg.Risk.Label = "risk"
			f.edit(func(st *githubtest.State) {
				st.Issue.Milestone = &github.Milestone{Number: 12}
				if priority != "" {
					st.Issue.FieldValues = []github.IssueFieldValue{{
						FieldID:   githubtest.PriorityID,
						FieldName: issue.PriorityField,
						Option:    &github.SingleSelectOption{Name: priority},
					}}
				}
				marker, err := issue.EncodeMarker(issue.KindOrigin, issue.Origin{For: 5, Key: "previous", Generation: 2})
				if err != nil {
					t.Fatal(err)
				}
				st.Issue.Body = "**Done when:** The releases are visible.\n\n" + marker
			})
			parts := replacementParts()
			parts[0].Workflow = &roles.OperatorWorkflow{
				Start:    "A checkout with the release tool built.",
				Commands: "seter status",
				Progress: "The release view lists drafts.",
				Errors:   "Start the service if the socket is missing.",
				End:      "The release view is visible.",
			}
			f.reserveReplacement(&github.PR{Number: 44, Labels: []github.Label{{Name: "risk"}, {Name: "workflow"}}}, []string{"workflow"}, parts)
			// Current metadata may move after reservation. The grant's values
			// still govern the tasks when the next process files them.
			f.edit(func(st *githubtest.State) {
				st.Issue.FieldValues = nil
				st.Issue.Milestone = nil
				st.Issue.Labels = nil
			})
			f.reopenStore()
			if err := f.fileReplacement(); err != nil {
				t.Fatal(err)
			}
			for k, number := range []int{100, 101} {
				i, _, err := f.gh.IssueGraph(context.Background(), number)
				if err != nil {
					t.Fatal(err)
				}
				wantPriority := priority
				if k == 1 {
					wantPriority = "p0"
				}
				if i.MilestoneNumber() != 12 || i.FieldOption(issue.PriorityField) != wantPriority ||
					!i.HasLabel("area/kindling") || !i.HasLabel("risk") || !i.HasLabel("kindling") ||
					i.HasLabel(issue.LabelNoPlan) || i.HasLabel("unrelated") || i.HasLabel("priority/p0") ||
					i.HasLabel(issue.LabelBug) != (k == 1) || i.HasLabel(issue.LabelTask) != (k == 0) ||
					i.HasLabel("workflow") != (k == 0) || strings.Contains(i.Body, "Intended operator workflow") != (k == 0) {
					t.Fatalf("part %d has wrong metadata: %+v", k, i)
				}
				mark, err := issue.OriginOf(i, f.trusts)
				if err != nil || mark == nil || mark.For != 7 || mark.DraftKey() != issue.ReplacementPartKey(replacementGrant, parts[k].Key) ||
					mark.ChainOrigin() != (issues.FilingOrigin{Generation: 2, SplitDepth: 2}) {
					t.Fatalf("part %d origin = %+v, %v", k, mark, err)
				}
			}
			child := f.issue(100)
			err := f.filer.ReserveReplacement(context.Background(), filing.Replacement{
				Grant:     replacementGrant.Add(time.Minute),
				Action:    issues.FileSplitPart,
				Allowance: issues.DivisionAllowance{OrdinarySlotsRemaining: 1},
				Source:    child,
				Parts:     replacementParts(),
			})
			if !isRefusal(err) || !strings.Contains(err.Error(), "split depth 2") {
				t.Fatalf("a terminal part regained split allowance: %v", err)
			}
		})
	}
}

func TestReplacementUsesFullEpicGrouping(t *testing.T) {
	f, _ := fullEpic(t)
	f.reserveReplacement(nil, nil, replacementParts())
	if err := f.fileReplacement(); !errors.Is(err, filing.ErrSplitPending) {
		t.Fatalf("expected grouping request: %v", err)
	}
	f.assertReplacementFenced(true)
	f.group(1000, 1001, 1002)
	f.reopenStore()
	if err := f.fileReplacement(); err != nil {
		t.Fatal(err)
	}
	f.assertReplacementFenced(true)
	if f.parentOf(7) != 30 || f.parentOf(100) != 30 || f.parentOf(101) != 30 ||
		f.parentOf(102) != 30 || f.parentOf(1000) != 102 || len(f.state().SubIssues[30]) != epicLimit {
		t.Fatalf("parts lost their sibling placement: %v", f.state().Parents)
	}
}

func TestReplacementRefusalRetainsTheFence(t *testing.T) {
	for _, reason := range []string{"capacity", "cycle", "body", "closed destination", "closed part", "hold"} {
		t.Run(reason, func(t *testing.T) {
			f := newFiling(t, "kindling")
			f.addEpic(30)
			f.edit(func(st *githubtest.State) {
				st.Parent = 30
				st.Parents = map[int]int{7: 30}
				st.FailAt, st.Lost = 2, true
			})
			f.reserveReplacement(nil, nil, replacementParts())
			if err := f.fileReplacement(); err == nil {
				t.Fatal("expected an interrupted second create")
			}
			if reason == "capacity" {
				for n := 200; n < 300; n++ {
					f.add(github.Issue{ID: int64(n) * 1000, Number: n, State: "closed"})
				}
			}
			f.edit(func(st *githubtest.State) {
				st.Edges = map[int][]int{}
				switch reason {
				case "capacity":
					for n := 200; n < 300; n++ {
						st.Edges[101] = append(st.Edges[101], n)
					}
				case "cycle":
					st.Edges[100] = []int{101}
				case "body":
					st.Update(101, func(i *github.Issue) { i.Body = "A conflicting edit.\n\n" + i.Body })
				case "closed destination":
					st.Update(30, func(i *github.Issue) { i.State = "closed" })
				case "closed part":
					st.Update(101, func(i *github.Issue) { i.State, i.StateReason = "closed", "not_planned" })
				case "hold":
					st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: issue.LabelActionNeeded})
				}
			})
			for range 2 {
				f.reopenStore()
				err := f.fileReplacement()
				if reason == "hold" && !errors.Is(err, filing.ErrReplacementHeld) || reason != "hold" && !isRefusal(err) {
					t.Fatalf("%s reported as %v", reason, err)
				}
				// These are the ordinary closed-home and refusal cleanup passes.
				if err := f.filer.ReleaseAbandoned(nil); err != nil {
					t.Fatal(err)
				}
				if err := f.store.RetireRefusedFilings(nil, nil); err != nil {
					t.Fatal(err)
				}
				f.assertReplacementFenced(true)
			}
			if len(f.replacementIssues()) != 2 {
				t.Fatal("a held or refused filing created another part")
			}
		})
	}
}

// An empty issue listing does not establish that a timed-out POST failed.
func TestReplacementDoesNotRepeatUnknownCreate(t *testing.T) {
	f := newFiling(t, "kindling")
	f.reserveReplacement(nil, nil, replacementParts())
	f.edit(func(st *githubtest.State) { st.FailAt = 2 })
	if err := f.fileReplacement(); err == nil {
		t.Fatal("expected an unknown second create")
	}
	for range 5 {
		f.reopenStore()
		if err := f.store.Edit(7, func(d *issue.Document) {
			key := issue.ReplacementPartKey(replacementGrant, "publish")
			intent := d.ReplacementBatch.Creates[key]
			intent.NextAt = time.Time{}
			d.ReplacementBatch.Creates[key] = intent
		}); err != nil {
			t.Fatal(err)
		}
		_ = f.fileReplacement()
	}
	if err := f.fileReplacement(); !isRefusal(err) || !strings.Contains(err.Error(), "unconfirmed create") {
		t.Fatalf("got %v, want unconfirmed create refusal", err)
	}
	f.assertReplacementFenced(true)
	if f.writes("POST issues") != 2 || len(f.created()) != 1 {
		t.Fatal("repeated a create with unknown outcome")
	}
}

// A normal open match must not stand for a checked replacement part. A
// priority seen on a created part must not be restored over a later edit.
func TestReplacementKeepsDistinctIssuesAndRechecksBeforeRelease(t *testing.T) {
	f := newFiling(t, "kindling")
	parts := replacementParts()
	f.add(github.Issue{
		Number: 80,
		ID:     80000,
		State:  "open",
		User:   github.User{Login: "me"},
		Title:  parts[0].Title,
		Body:   parts[0].Body,
	})
	f.reserveReplacement(nil, nil, parts)
	if err := f.fileReplacement(); err != nil {
		t.Fatal(err)
	}
	if len(f.replacementIssues()) != 2 || fmt.Sprint(f.state().Edges[101]) != "[100]" {
		t.Fatalf("reused the standing issue: %v", f.state().Writes)
	}
	f.edit(func(st *githubtest.State) {
		st.Update(101, func(i *github.Issue) { i.FieldValues = nil })
	})
	if err := f.fileReplacement(); !isRefusal(err) {
		t.Fatalf("expected conflicting priority after verification, got %v", err)
	}
	if err := f.gh.CloseObsoleteIssue(context.Background(), 7); err != nil {
		t.Fatal(err)
	}
	f.reopenStore()
	if err := f.filer.FinishReplacement(context.Background(), 7, replacementGrant); !isRefusal(err) {
		t.Fatalf("released after a conflicting priority edit: %v", err)
	}
	if f.issue(101).FieldOption(issue.PriorityField) != "" {
		t.Fatal("overwrote the edited priority")
	}
	f.assertReplacementFenced(true)
}
