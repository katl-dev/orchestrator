package workitem

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/review"
)

const (
	secondBlocker = 54
	secondWaiter  = 55
	closedIssue   = 56
	noWait        = 57
)

func existingTriageResult(t *testing.T, blockers, dependants []int) string {
	t.Helper()
	b, err := json.Marshal(blockers)
	if err != nil {
		t.Fatal(err)
	}
	d, err := json.Marshal(dependants)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf(`{"action":"existing","reason":"This work needs the named issues.","guidance":null,"blocked_by":%s,"release_dependants":%s,"draft":null,"mode":null,"mode_reason":null,"pr_disposition":null,"evidence":null,"statement":null}`, b, d)
}

func existingTriageFixture(f *fixture, stop string) (triageFixture, controlplane.LeaseGrant) {
	t := f.t
	t.Helper()
	var grant controlplane.LeaseGrant
	switch stop {
	case "design review":
		generation := f.reviewStopFixture(true, review.Design)
		f.repo.prs[0].HeadRef, f.repo.prs[0].BaseRef = Branch(issueNumber), "main"
		f.pass()
		grant = f.grant(triager, generation+1)
	case "planner":
		grant = f.triagePlannerStop()
	case "author with PR":
		f.planFirst()
		author := f.grant(implementer, 2)
		f.repo.prs = []github.PR{{
			Number:  disposedPR,
			State:   "OPEN",
			HeadRef: Branch(issueNumber),
			HeadOID: "head",
			BaseRef: "main",
			Author:  github.Actor{ID: botAccount},
		}}
		f.sync(reportStop(t, author, "prerequisite", ""))
		f.pass()
		f.pass()
		grant = f.grant(triager, 3)
	default:
		grant = f.triageWorkStop()
	}
	gh := &triageGitHub{
		fakeRepository: f.repo,
		blockers:       make(map[int][]int),
		allowRelease:   true,
		issueSnapshots: make(map[int]github.Issue),
		missing:        make(map[int]bool),
	}
	if len(f.repo.prs) != 0 {
		gh.branch = f.repo.prs[0].HeadOID
	}
	f.issues, f.reconciler.repo = gh, gh
	return triageFixture{fixture: f, gh: gh}, grant
}

func (f triageFixture) publishExistingWait(waiting bool) {
	f.t.Helper()
	if !f.store.ReplaceDependencies(f.store.DependencyGraphGeneration(), map[int]controlplane.DependencyFact{
		issueNumber: {Selected: true, Waiting: waiting},
	}) {
		f.t.Fatal("failed to publish dependency facts")
	}
}

// Reject a cycle check before releasing stale links, unlinking skipped
// dependants, completing on a stale or pending-only graph, and stranding
// either kind of stop after Scope observes the blockers closing.
func TestWorkItemTriageExistingWaitsAndResumes(t *testing.T) {
	for _, stop := range []string{"author", "author with PR", "design review"} {
		t.Run(stop, func(t *testing.T) {
			f, triage := existingTriageFixture(setup(t), stop)
			f.publishExistingWait(false)
			f.gh.blockers[successor] = []int{waiter}
			f.gh.blockers[waiter] = []int{issueNumber, unrelated}
			f.gh.blockers[closedIssue] = []int{issueNumber}
			f.gh.blockers[noWait] = []int{unrelated}
			f.gh.issueSnapshots[closedIssue] = github.Issue{
				Number: closedIssue,
				State:  "CLOSED",
				Labels: map[string]github.Attribution{issues.ActionNeededLabel: {}},
			}
			f.gh.issueSnapshots[noWait] = github.Issue{
				Number:    noWait,
				State:     "OPEN",
				BlockedBy: []github.IssueRef{{Number: issueNumber, Repository: "other/repo"}},
			}
			f.reportTriage(triage, existingTriageResult(t, []int{closedIssue, successor, secondBlocker, successor}, []int{waiter, closedIssue, noWait, issueNumber, waiter}))
			f.pass()
			if len(f.gh.writes) != 0 {
				t.Fatalf("staging wrote to GitHub: %v", f.gh.writes)
			}
			f.pass()
			f.phase(ToTriage)
			f.noGrant()
			f.requireTriageCompletion(triage.Generation, false)
			if !slices.Equal(f.gh.writes, []string{"unlink", "add", "add"}) ||
				!slices.Equal(f.gh.blockers[issueNumber], []int{successor, secondBlocker}) ||
				!slices.Equal(f.gh.blockers[waiter], []int{unrelated}) ||
				!slices.Equal(f.gh.blockers[closedIssue], []int{issueNumber}) ||
				!slices.Equal(f.gh.blockers[noWait], []int{unrelated}) {
				t.Fatalf("writes = %v, edges = %v", f.gh.writes, f.gh.blockers)
			}
			if stop != "author" && (f.gh.branch != "head" || f.repo.prs[0].State != "OPEN") {
				t.Fatalf("open pull request changed: %+v, branch = %q", f.repo.prs, f.gh.branch)
			}
			f.store.AwaitDependencyGraph()
			f.pass()
			f.noGrant()
			f.requireTriageCompletion(triage.Generation, false)
			f.publishExistingWait(true)
			f.pass()
			f.requireTriageCompletion(triage.Generation, true)
			f.pass()
			f.phase(WaitBlockers)
			f.noGrant()
			f.gh.issueSnapshots[successor] = github.Issue{Number: successor, State: "CLOSED"}
			f.gh.issueSnapshots[secondBlocker] = github.Issue{Number: secondBlocker, State: "CLOSED"}
			f.publishExistingWait(false)
			f.pass()
			f.grant(implementer, triage.Generation+1)
			f.pass()
			f.noGrant()
			f.requireAttempts(int(triage.Generation + 1))
		})
	}
}

// Reject recording a release or link before read-back, or repeating a
// committed write when its response and verification were lost at restart.
func TestWorkItemTriageExistingRestartsAfterWrites(t *testing.T) {
	want := []string{"unlink", "unlink", "add", "add"}
	for cut := range want {
		t.Run(fmt.Sprintf("write-%d", cut+1), func(t *testing.T) {
			f, triage := existingTriageFixture(setup(t), "author")
			f.gh.blockers[waiter], f.gh.blockers[secondWaiter] = []int{issueNumber}, []int{issueNumber}
			f.reportTriage(triage, existingTriageResult(t, []int{successor, secondBlocker}, []int{waiter, secondWaiter}))
			f.pass()
			f.gh.interruptAt = cut + 1
			if err := f.apply(); !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupted write returned %v", err)
			}
			_, _, d := f.readDecision()
			if !d.startedEffects() || d.sharedEffectsObserved() || !slices.Equal(f.gh.writes, want[:cut+1]) {
				t.Fatalf("interrupted writes = %v, progress = %+v", f.gh.writes, d.Progress)
			}
			f.requireTriageCompletion(triage.Generation, false)
			for range 2 {
				if err := f.apply(); err != nil {
					t.Fatal(err)
				}
			}
			f.requireTriageCompletion(triage.Generation, false)
			f.publishExistingWait(true)
			f.pass()
			f.pass()
			f.phase(WaitBlockers)
			before, _, _ := f.readDecision()
			if err := f.apply(); err != nil {
				t.Fatal(err)
			}
			after, _, d := f.readDecision()
			f.requireTriageCompletion(triage.Generation, true)
			if !d.Progress.Completed || before.Revision != after.Revision || !slices.Equal(f.gh.writes, want) {
				t.Fatalf("completion replay changed state: revision %d to %d, progress %+v, writes %v", before.Revision, after.Revision, d.Progress, f.gh.writes)
			}
			f.noGrant()
		})
	}
}

// Reject waiting for a graph to show an open dependency when every staged
// blocker closed before that graph was published.
func TestWorkItemTriageExistingBlockersCloseBeforePublication(t *testing.T) {
	f, triage := existingTriageFixture(setup(t), "author")
	f.publishExistingWait(false)
	f.reportTriage(triage, existingTriageResult(t, []int{successor}, []int{}))
	f.pass()
	f.gh.issueSnapshots[successor] = github.Issue{Number: successor, State: "CLOSED"}
	f.pass()
	f.requireTriageCompletion(triage.Generation, true)
	if !slices.Equal(f.gh.writes, []string{"add"}) {
		t.Fatalf("the staged blocker was lost: %v", f.gh.writes)
	}
	f.pass()
	f.grant(implementer, triage.Generation+1)
}

type changedTriageMaterial struct{ fakeMaterial }

func (m changedTriageMaterial) IssueMaterial(ctx context.Context, n int, label string) (admission.Material, error) {
	material, err := m.fakeMaterial.IssueMaterial(ctx, n, label)
	material.BodyWrittenAt = time.Unix(1, 0)
	return material, err
}

// Reject applying a partial decision when any named issue is missing or the
// source scope changed, and raising the same uncorrected hold on release.
func TestWorkItemTriageExistingRefusals(t *testing.T) {
	for _, tc := range []struct {
		name, reason string
		blocker      int
		prepare      func(triageFixture)
	}{
		{"missing blocker", "endpoint #52 is missing", successor, func(f triageFixture) { f.gh.missing[successor] = true }},
		{"missing dependant", "endpoint #51 is missing", successor, func(f triageFixture) { f.gh.missing[waiter] = true }},
		{"self blocker", "cannot block itself", issueNumber, func(triageFixture) {}},
		{
			"none open",
			"None of the named blockers is open",
			successor,
			func(f triageFixture) {
				f.gh.issueSnapshots[successor] = github.Issue{Number: successor, State: "CLOSED"}
			},
		},
		{
			"changed scope",
			"admitted source scope changed",
			successor,
			func(f triageFixture) {
				f.material = changedTriageMaterial{fakeMaterial: true}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, triage := existingTriageFixture(setup(t), "author")
			hold := f.setupStopHolds()
			f.gh.blockers[waiter] = []int{issueNumber}
			f.reportTriage(triage, existingTriageResult(t, []int{tc.blocker}, []int{waiter}))
			tc.prepare(f)
			f.requireExistingHold(triage.Generation, hold, tc.reason)
			hold.labels = nil
			for range 4 {
				f.pass()
			}
			_, _, d := f.readDecision()
			holds, err := decisions.ListHolds(t.Context(), f.store)
			if !d.Progress.Superseded || d.Progress.Completed || len(f.gh.writes) != 0 ||
				len(holds) != 1 || holds[0].Active() || len(hold.comments) != 1 || err != nil {
				t.Fatalf("progress = %+v, writes = %v, holds = %+v (%v)", d.Progress, f.gh.writes, holds, err)
			}
			f.requireTriageCompletion(triage.Generation, false)
			f.grant(implementer, triage.Generation+1)
		})
	}
}

func (f triageFixture) requireExistingHold(generation int64, hold *stopHoldGitHub, reason string) {
	f.t.Helper()
	for range 8 {
		f.pass()
		f.noGrant()
	}
	f.phase(WaitMaintainer)
	f.requireTriageCompletion(generation, false)
	if len(hold.comments) != 1 || len(hold.labels) != 1 {
		f.t.Fatalf("expected one refusal hold, got comments %v and labels %v", hold.comments, hold.labels)
	}
	for _, want := range []string{reason, "release the hold to apply the decision", "work resumes without it"} {
		if !strings.Contains(hold.comments[0].Body, want) {
			f.t.Errorf("hold missing %q:\n%s", want, hold.comments[0].Body)
		}
	}
}

// Reject linking through a remaining cycle or reverting a verified release
// when the link is refused. Releasing the hold rechecks the live cycle.
func TestWorkItemTriageExistingCycleAfterRelease(t *testing.T) {
	for _, corrected := range []bool{false, true} {
		t.Run(fmt.Sprintf("corrected-%t", corrected), func(t *testing.T) {
			f, triage := existingTriageFixture(setup(t), "author")
			hold := f.setupStopHolds()
			f.gh.blockers[waiter] = []int{issueNumber}
			f.gh.blockers[successor] = []int{waiter, unrelated}
			f.gh.blockers[unrelated] = []int{issueNumber}
			f.reportTriage(triage, existingTriageResult(t, []int{successor}, []int{waiter}))
			f.requireExistingHold(triage.Generation, hold, "would create a dependency cycle")
			if !slices.Equal(f.gh.writes, []string{"unlink"}) || len(f.gh.blockers[waiter]) != 0 || len(f.gh.blockers[issueNumber]) != 0 {
				t.Fatalf("writes = %v, edges = %v", f.gh.writes, f.gh.blockers)
			}
			if corrected {
				delete(f.gh.blockers, unrelated)
				f.publishExistingWait(true)
			}
			hold.labels = nil
			for range 4 {
				f.pass()
			}
			_, _, d := f.readDecision()
			f.requireTriageCompletion(triage.Generation, corrected)
			want := []string{"unlink"}
			if corrected {
				want = append(want, "add")
				f.phase(WaitBlockers)
				f.noGrant()
			} else {
				f.grant(implementer, triage.Generation+1)
			}
			if !slices.Equal(f.gh.writes, want) || len(hold.comments) != 1 || d.Progress.Superseded == corrected {
				t.Fatalf("progress = %+v, writes = %v, holds = %d", d.Progress, f.gh.writes, len(hold.comments))
			}
		})
	}
}

// Reject writing to any endpoint while a staged dependant is held, or
// unblocking the source before verifying the releases and new wait.
func TestWorkItemTriageExistingRechecksStagedHolds(t *testing.T) {
	f, triage := existingTriageFixture(setup(t), "author")
	f.gh.blockers[waiter], f.gh.blockers[secondWaiter] = []int{issueNumber}, []int{issueNumber}
	f.reportTriage(triage, existingTriageResult(t, []int{successor}, []int{waiter, secondWaiter}))
	f.pass()
	f.repo.prs = []github.PR{{Number: 58, State: "OPEN", HeadRef: Branch(secondWaiter), Labels: []string{issues.ActionNeededLabel}}}
	f.pass()
	f.phase(ToTriage)
	f.noGrant()
	f.requireTriageCompletion(triage.Generation, false)
	if len(f.gh.writes) != 0 {
		t.Fatalf("wrote before checking all staged releases: %v", f.gh.writes)
	}
	f.repo.prs[0].Labels = nil
	f.pass()
	if !slices.Equal(f.gh.writes, []string{"unlink", "unlink", "add"}) {
		t.Fatalf("the endpoint hold's release did not resume the effects: %v", f.gh.writes)
	}
}

// Reject reporting a merged delivery as a reconciliation error when the
// maintainer releases the refusal hold before any dependency write began.
func TestWorkItemTriageExistingHoldReleaseAfterMerge(t *testing.T) {
	f, triage := existingTriageFixture(setup(t), "author with PR")
	hold := f.setupStopHolds()
	f.gh.missing[successor] = true
	f.reportTriage(triage, existingTriageResult(t, []int{successor}, []int{}))
	f.requireExistingHold(triage.Generation, hold, "endpoint #52 is missing")
	f.repo.prs[0].State = "MERGED"
	hold.labels = nil
	f.pass()
	_, _, d := f.readDecision()
	if !d.Progress.Superseded || len(f.gh.writes) != 0 {
		t.Fatalf("merged decision = %+v, writes = %v", d.Progress, f.gh.writes)
	}
	f.requireTriageCompletion(triage.Generation, false)
}

// A restored endpoint can still be on hold when the source's refusal hold is
// released. Reject superseding the decision or writing while that hold lasts.
func TestWorkItemTriageExistingHoldReleaseWaitsForEndpoint(t *testing.T) {
	f, triage := existingTriageFixture(setup(t), "author")
	hold := f.setupStopHolds()
	f.gh.missing[successor] = true
	f.reportTriage(triage, existingTriageResult(t, []int{successor}, []int{}))
	f.requireExistingHold(triage.Generation, hold, "endpoint #52 is missing")
	delete(f.gh.missing, successor)
	f.gh.issueSnapshots[successor] = github.Issue{
		Number: successor,
		State:  "OPEN",
		Labels: map[string]github.Attribution{issues.ActionNeededLabel: {}},
	}
	hold.labels = nil
	for range 3 {
		f.pass()
		f.noGrant()
	}
	_, _, d := f.readDecision()
	if d.Progress.Superseded || d.Progress.Refusal == "" || len(f.gh.writes) != 0 {
		t.Fatalf("held endpoint changed the decision: %+v, writes = %v", d.Progress, f.gh.writes)
	}
	delete(f.gh.issueSnapshots, successor)
	for range 3 {
		f.pass()
	}
	_, _, d = f.readDecision()
	if d.Progress.Refusal != "" || !slices.Equal(f.gh.writes, []string{"add"}) || len(hold.comments) != 1 {
		t.Fatalf("released endpoint did not resume the decision: %+v, writes = %v", d.Progress, f.gh.writes)
	}
}
