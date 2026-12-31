package workitem

import (
	"errors"
	"reflect"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/review"
)

const riskConfig = `
[risk]
paths = ["kernels/**"]
label = "risk/change"

[work.spend_cap]
ordinary = 3
risky = 9
`

// Reject requiring multiple marks, retaining older plan marks, or using a
// different class for review coverage and spend.
func TestWorkItemRiskClass(t *testing.T) {
	marked := Plan{Generation: 1, Risk: []PlanRisk{{Category: "trust", Reason: "Changes signature policy"}}}
	clean := Plan{Generation: 2, Risk: []PlanRisk{}}
	for _, tc := range []struct {
		name       string
		diff       github.ChangedPaths
		issueLabel bool
		prLabel    bool
		plans      []Plan
		risky      bool
	}{
		{name: "path", diff: github.ChangedPaths{Paths: []string{"kernels/config"}}, risky: true},
		{name: "truncated diff", diff: github.ChangedPaths{Truncated: true}, risky: true},
		{name: "issue label", issueLabel: true, risky: true},
		{name: "pull request label", prLabel: true, risky: true},
		{name: "plan", plans: []Plan{marked}, risky: true},
		{name: "no mark", diff: github.ChangedPaths{Paths: []string{"docs/note.md"}}},
		{name: "superseded plan mark", plans: []Plan{clean, marked}},
		{name: "clean plan with path mark", diff: github.ChangedPaths{Paths: []string{"kernels/config"}}, plans: []Plan{marked, clean}, risky: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setup(t, riskConfig)
			f.openCIHead()
			f.repo.changedPaths = tc.diff
			if tc.issueLabel {
				f.repo.liveLabels = map[string]github.Attribution{"Risk/Change": {}}
			}
			if tc.prLabel {
				f.repo.prs[0].Labels = []string{"RISK/CHANGE"}
			}
			for _, plan := range tc.plans {
				if err := RecordPlan(t.Context(), f.store, issueNumber, plan); err != nil {
					t.Fatal(err)
				}
			}
			approval := Review{Generation: 3, Head: f.repo.prs[0].HeadOID, Verdict: review.Approve}
			if err := RecordReview(t.Context(), f.store, issueNumber, approval); err != nil {
				t.Fatal(err)
			}
			wantPhase, wantCap := ReadyToMerge, 3.0
			if tc.risky {
				wantPhase, wantCap = WaitChecks, 9.0
			}
			f.pass()
			_, item := f.phase(wantPhase)
			if facts := f.ciFacts(item); facts.risky() != tc.risky {
				t.Fatalf("risky = %t, want %t", facts.risky(), tc.risky)
			}
			reads := f.repo.diffReads
			if terms, err := SpendTerms(f.store, f.repo)(t.Context(), issueNumber); err != nil || !terms.HasCap || terms.Cap != wantCap || f.repo.diffReads != reads {
				t.Fatalf("SpendTerms = %+v, %v, comparisons = %d, want cap %v and %d comparisons", terms, err, f.repo.diffReads, wantCap, reads)
			}
			if tc.risky {
				riskyApproval := Review{Generation: 4, Head: approval.Head, Verdict: review.Approve, Risky: true}
				if err := RecordReview(t.Context(), f.store, issueNumber, riskyApproval); err != nil {
					t.Fatal(err)
				}
				f.pass()
				f.phase(ReadyToMerge)
				reviews, err := itemReviews(t.Context(), f.store, f.key)
				contains := func(want Review) bool {
					return slices.ContainsFunc(reviews, func(got Review) bool { return reflect.DeepEqual(got, want) })
				}
				if err != nil || len(reviews) != 2 || !contains(approval) || !contains(riskyApproval) {
					t.Fatalf("stored reviews = %+v (%v), want %+v and %+v", reviews, err, approval, riskyApproval)
				}
			}
		})
	}
}

// Reject filtering reviews by class before selecting the latest review on the head.
func TestWorkItemRiskChangeDoesNotReviveApproval(t *testing.T) {
	f := setup(t, riskConfig)
	f.openCIHead()
	f.approveCIHead()
	f.pass()
	f.phase(ReadyToMerge)

	f.repo.prs[0].Labels = []string{"risk/change"}
	f.pass()
	f.phase(WaitChecks)
	if err := RecordReview(t.Context(), f.store, issueNumber, Review{
		Generation: 2,
		Head:       f.repo.prs[0].HeadOID,
		Verdict:    review.Changes,
		Risky:      true,
	}); err != nil {
		t.Fatal(err)
	}
	f.pass()
	f.phase(ToFix)

	f.repo.prs[0].Labels = nil
	f.pass()
	f.phase(WaitChecks)
}

// Reject reusing a path mark for a different comparison or glob set, missing
// the cache on other config updates, and comparing when no paths can mark risk.
func TestWorkItemRiskComparisonCache(t *testing.T) {
	f := setup(t, riskConfig)
	f.openCIHead()
	pr := &f.repo.prs[0]
	pr.BaseOID = "base-a"
	f.repo.changedPaths = github.ChangedPaths{Paths: []string{"kernels/config"}}
	check := func(reads int, base string, risky bool) {
		t.Helper()
		f.pass()
		_, item := f.phase(WaitChecks)
		if f.repo.diffReads != reads || f.repo.diffBase != base || f.repo.diffHead != pr.HeadOID {
			t.Fatalf("comparisons = %d, last %s...%s, want %d and %s...%s", f.repo.diffReads, f.repo.diffBase, f.repo.diffHead, reads, base, pr.HeadOID)
		}
		if facts := f.ciFacts(item); facts.risky() != risky || f.repo.diffReads != reads {
			t.Fatalf("risky = %t, comparisons = %d, want %t and %d", facts.risky(), f.repo.diffReads, risky, reads)
		}
	}
	configure := func(commit, config string) {
		t.Helper()
		if err := f.store.RecordTarget([]byte(fixtureTarget+config), commit); err != nil {
			t.Fatal(err)
		}
	}
	check(1, "base-a", true)
	check(1, "base-a", true)
	configure("new-config-commit", riskConfig)
	check(1, "base-a", true)
	pr.HeadOID = "new-head"
	check(2, "base-a", true)
	pr.BaseOID = "base-b"
	check(3, "base-b", true)
	pr.BaseOID = ""
	check(4, pr.BaseRef, true)
	configure("different-paths", "[risk]\npaths = [\"boot/**\"]\n")
	check(5, pr.BaseRef, false)
	f.repo.changedPaths.Truncated = true
	configure("no-paths", "[risk]\nlabel = \"risk/change\"\n")
	check(5, pr.BaseRef, false)
}

// Reject using an approval from before a base move when its new comparison fails.
func TestWorkItemRiskComparisonFailure(t *testing.T) {
	f := setup(t, riskConfig)
	f.openCIHead()
	f.approveCIHead()
	f.pass()
	_, item := f.phase(ReadyToMerge)
	facts := f.ciFacts(item)
	if pr, head := readyHead(facts); pr == 0 || head == "" {
		t.Fatalf("approval before the base move did not cover the head: #%d %q", pr, head)
	}
	f.repo.prs[0].BaseOID = "new-base"
	f.repo.changedErr = errors.New("comparison unavailable")
	if _, err := f.reconcile(t.Context(), f.key); !errors.Is(err, f.repo.changedErr) {
		t.Fatalf("reconcile error = %v, want %v", err, f.repo.changedErr)
	}
	if pr, head, err := f.mergeReady(t.Context(), f.key); pr != 0 || head != "" || !errors.Is(err, f.repo.changedErr) {
		t.Fatalf("mergeReady = #%d %q (%v), want no ready head and %v", pr, head, err, f.repo.changedErr)
	}
}
