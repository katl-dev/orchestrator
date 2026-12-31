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
	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
)

const (
	disposedPR = 42
	waiter     = 51
	successor  = 52
	unrelated  = 53
)

type triageGitHub struct {
	*fakeRepository
	blockers        map[int][]int
	issueSnapshots  map[int]github.Issue
	missing         map[int]bool
	issueErrors     map[int]error
	linkErrors      map[int]error
	writes          []string
	allowRelease    bool
	staleSuccessor  bool
	hideClosedPR    bool
	interrupt       string
	interruptAt     int
	cancel          context.CancelFunc
	replaceBranch   bool
	afterInvalidate func(int)
}

func (g *triageGitHub) RefreshIssue(ctx context.Context, n int) (github.Issue, error) {
	if err := ctx.Err(); err != nil {
		return github.Issue{}, err
	}
	if g.missing[n] {
		return github.Issue{}, github.ErrNotFound
	}
	if err := g.issueErrors[n]; err != nil {
		return github.Issue{}, err
	}
	issue, ok := g.issueSnapshots[n]
	if !ok {
		issue = github.Issue{Number: n, State: "OPEN"}
	}
	issue.BlockedBy = slices.Clone(issue.BlockedBy)
	for _, b := range g.blockers[n] {
		if !g.staleSuccessor || n != waiter || b != successor {
			issue.BlockedBy = append(issue.BlockedBy, github.IssueRef{Number: b, Repository: "o/r"})
		}
	}
	return issue, nil
}

func (g *triageGitHub) BranchPullRequests(ctx context.Context, branch string) ([]github.PR, error) {
	prs, err := g.fakeRepository.BranchPullRequests(ctx, branch)
	prs = slices.DeleteFunc(prs, func(p github.PR) bool { return p.HeadRef != branch })
	if g.hideClosedPR {
		prs = slices.DeleteFunc(prs, func(p github.PR) bool { return p.State == "CLOSED" })
	}
	return prs, err
}

func (g *triageGitHub) InvalidateIssue(number int) {
	g.fakeRepository.InvalidateIssue(number)
	if g.afterInvalidate != nil {
		g.afterInvalidate(number)
	}
}

func (g *triageGitHub) wrote(action string) error {
	g.writes = append(g.writes, action)
	if action == g.interrupt || len(g.writes) == g.interruptAt {
		g.interrupt = ""
		g.cancel()
		return context.Canceled
	}
	return nil
}

func (g *triageGitHub) AddBlockedBy(_ context.Context, n, b int) error {
	if err := g.linkErrors[b]; err != nil {
		g.writes = append(g.writes, "refused add")
		return err
	}
	if slices.Contains(g.blockers[n], b) {
		return errors.New("repeated add")
	}
	g.blockers[n] = append(g.blockers[n], b)
	return g.wrote("add")
}

func (g *triageGitHub) RemoveBlockedBy(_ context.Context, n, b int) error {
	if !slices.Contains(g.blockers[n], b) || b != issueNumber || !g.allowRelease && !slices.Contains(g.blockers[n], successor) {
		return errors.New("unsafe unlink")
	}
	g.blockers[n] = slices.DeleteFunc(g.blockers[n], func(other int) bool { return b == other })
	return g.wrote("unlink")
}

func (g *triageGitHub) CreateComment(ctx context.Context, n int, body string) (int64, error) {
	id, err := g.fakeRepository.CreateComment(ctx, n, body)
	if err != nil {
		return id, err
	}
	// The repository fake records status and its statements independently
	// of the write log used to interrupt prerequisite and triage effects.
	if _, ok := issues.MarkerKey(body, issues.ToolPrefix, issues.StatusKind); ok {
		return id, nil
	}
	if _, ok := issues.MarkerKey(body, issues.ToolPrefix, stopStatementKind); ok {
		return id, nil
	}
	return id, g.wrote("comment")
}

func (g *triageGitHub) ClosePullRequest(ctx context.Context, n int) error {
	if err := g.fakeRepository.ClosePullRequest(ctx, n); err != nil {
		return err
	}
	return g.wrote("close")
}

func (g *triageGitHub) DeleteBranchAtHead(ctx context.Context, branch, head string) error {
	if g.replaceBranch {
		g.branch = "replacement"
	}
	if err := g.fakeRepository.DeleteBranchAtHead(ctx, branch, head); err != nil {
		return err
	}
	return g.wrote("delete")
}

type triageFixture struct {
	*fixture
	gh *triageGitHub
}

func setupTriageProgress(t *testing.T, withPR bool) triageFixture {
	t.Helper()
	f := setup(t)
	g := &triageGitHub{
		fakeRepository: f.repo,
		blockers:       map[int][]int{waiter: {issueNumber, unrelated}},
		hideClosedPR:   true,
	}
	d := triageDecision{
		Generation: 3,
		Result:     json.RawMessage(`{"action":"split"}`),
		Input:      &controlplane.TriageInput{SourceRevision: triageSourceRevision(admission.Material{Admitted: true}), Stop: "stop"},
		Progress: triageProgress{
			Transfers: []triageTransfer{{Waiting: waiter, Old: issueNumber, Successor: successor, RequireCompleted: true}},
		},
	}
	if withPR {
		g.branch = "bound"
		g.prs = []github.PR{{Number: disposedPR, HeadRef: Branch(issueNumber), HeadOID: g.branch, BaseRef: "trunk", State: "OPEN", Author: github.Actor{ID: botAccount}}}
		d.PR, d.Head, d.Input.PRBase = disposedPR, g.branch, "trunk"
		d.Progress.Disposal = &triageDisposal{Explanation: "Each delivery will be planned separately."}
	}
	if err := recordTriageDecision(t.Context(), f.store, issueNumber, d); err != nil {
		t.Fatal(err)
	}
	return triageFixture{fixture: f, gh: g}
}

func (f triageFixture) readDecision() (controlplane.Resource, itemRecord, *triageDecision) {
	f.t.Helper()
	row, err := f.store.Get(f.t.Context(), f.key)
	if err != nil {
		f.t.Fatal(err)
	}
	var item itemRecord
	if err := json.Unmarshal(row.Data, &item); err != nil || len(item.TriageDecisions) != 1 {
		f.t.Fatalf("expected one decision, got %+v (%v)", item.TriageDecisions, err)
	}
	return row, item, &item.TriageDecisions[0]
}

func (f triageFixture) apply() error {
	ctx, cancel := context.WithCancel(f.t.Context())
	defer cancel()
	f.gh.cancel = cancel
	// Reconstruct each pass from the store, without keeping the decision or a
	// keyed write's HTTP response in controller memory.
	r := newReconciler(f.store, f.newLeases(), f.budget, f.gh, f.gh, fakeMaterial(true), f.decisions)
	r.now = func() time.Time { return f.now }
	_, _, err := r.step(ctx, f.key)
	f.now = f.now.Add(time.Minute)
	return err
}

// Reject applying a write twice after its response is lost, and reject
// recording completion while its corresponding read-back is missing.
func TestTriageWritesResumeByGeneration(t *testing.T) {
	for _, cut := range []string{"comment", "close", "delete", "add", "unlink"} {
		t.Run(cut, func(t *testing.T) {
			f := setupTriageProgress(t, true)
			f.gh.interrupt = cut
			if err := f.apply(); !errors.Is(err, context.Canceled) {
				t.Fatalf("interrupt at %s returned %v", cut, err)
			}
			_, _, d := f.readDecision()
			noWrite := func(context.Context, string) error {
				t.Fatal("unverified decision wrote a completion")
				return nil
			}
			observed := func(context.Context) (bool, error) { return true, nil }
			if err := d.completeTriage(t.Context(), observed, noWrite); err == nil {
				t.Fatal("completed before replay observed the required writes")
			}
			for i := 0; i < 4; i++ {
				if err := f.apply(); err != nil {
					t.Fatal(err)
				}
			}
			row, item, d := f.readDecision()
			if got := f.gh.writes; !slices.Equal(got, []string{"comment", "close", "delete", "add", "unlink"}) {
				t.Fatalf("writes = %v", got)
			}
			if got := f.gh.blockers[waiter]; !slices.Equal(got, []int{unrelated, successor}) {
				t.Fatalf("dependency transfer changed unrelated edges: %v", got)
			}
			if f.gh.branch != "" || len(f.gh.prs) != 1 || f.gh.prs[0].State != "CLOSED" || f.gh.prs[0].HeadOID != "bound" {
				t.Fatal("branch deletion changed the closed PR ref")
			}
			if row.Phase != string(ToTriage) || !d.sharedEffectsObserved() || d.Progress.Completed {
				t.Fatalf("pending state after disposal = %s, %+v", row.Phase, d.Progress)
			}
			if err := d.completeTriage(t.Context(), func(context.Context) (bool, error) { return false, nil }, noWrite); err == nil {
				t.Fatal("shared writes alone completed an action with another outstanding effect")
			}
			save := func(ctx context.Context, step string) error { return f.checkpointTriage(ctx, &row, item, d, step) }
			if err := d.completeTriage(t.Context(), observed, save); err != nil {
				t.Fatal(err)
			}
			if err := d.completeTriage(t.Context(), observed, noWrite); err != nil {
				t.Fatal(err)
			}
			_, item, d = f.readDecision()
			recorded, err := f.store.StepRecorded(t.Context(), f.key, "triage:3:complete")
			if err != nil || !recorded || !d.Progress.Completed || pendingTriage(item.TriageDecisions, false) != nil {
				t.Fatalf("completion did not survive replay: %+v, recorded %t, error %v", d.Progress, recorded, err)
			}
		})
	}
}

// Reject unlinking from a stale list and forgetting a verified successor
// merely because a later relationship read omits it.
func TestTriageWaitSurvivesStaleDependencyReads(t *testing.T) {
	f := setupTriageProgress(t, false)
	f.gh.staleSuccessor = true
	if err := f.apply(); err == nil {
		t.Fatal("the add without read-back was treated as verified")
	}
	_, _, d := f.readDecision()
	if d.Progress.Transfers[0].blocker() != issueNumber || !slices.Equal(f.gh.writes, []string{"add"}) {
		t.Fatalf("old wait settled without read-back: %+v, %v", d.Progress.Transfers, f.gh.writes)
	}
	f.gh.staleSuccessor = false
	f.gh.afterInvalidate = func(n int) {
		if n != waiter {
			return
		}
		_, _, d := f.readDecision()
		f.gh.staleSuccessor = d.Progress.Transfers[0].SuccessorVerified
	}
	if err := f.apply(); err == nil {
		t.Fatal("revalidation accepted a missing successor edge")
	}
	_, _, d = f.readDecision()
	if d.Progress.Transfers[0].blocker() != successor || d.Progress.Completed ||
		!slices.Equal(f.gh.writes, []string{"add"}) || !slices.Contains(f.gh.blockers[waiter], issueNumber) {
		t.Fatalf("lost durable successor wait: %+v", d.Progress)
	}
	f.gh.staleSuccessor, f.gh.afterInvalidate = false, nil
	if err := f.apply(); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(f.gh.writes, []string{"add", "unlink"}) {
		t.Fatalf("writes = %v", f.gh.writes)
	}
}

func TestTriageRefusesChangedOrCyclicTargets(t *testing.T) {
	for _, tc := range []struct {
		name, why string
		setup     func(*triageGitHub)
		writes    []string
	}{
		{"changed head", "head changed", func(g *triageGitHub) { g.prs[0].HeadOID = "changed" }, nil},
		{
			"stacked dependant",
			"uses this work branch",
			func(g *triageGitHub) {
				g.prs = append(g.prs, github.PR{Number: 63, BaseRef: Branch(issueNumber), State: "OPEN"})
			},
			nil,
		},
		{"cycle", "dependency cycle", func(g *triageGitHub) { g.blockers[successor] = []int{waiter} }, nil},
		{"branch compare after close", "work branch changed", func(g *triageGitHub) { g.replaceBranch = true }, []string{"comment", "close"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupTriageProgress(t, true)
			tc.setup(f.gh)
			if err := f.apply(); err != nil {
				t.Fatal(err)
			}
			_, _, d := f.readDecision()
			if d.Progress.Completed || !strings.Contains(d.Progress.Refusal, tc.why) || !slices.Equal(f.gh.writes, tc.writes) {
				t.Fatalf("progress = %+v, writes = %v", d.Progress, f.gh.writes)
			}
		})
	}
}

// Reject pinning a merge to the recorded head or superseding a decision after
// its effects have begun.
func TestTriageMergeSupersedesOnlyBeforeEffects(t *testing.T) {
	for _, tc := range []struct {
		name        string
		started     bool
		changedHead bool
	}{
		{name: "recorded head before effects"},
		{name: "changed head before effects", changedHead: true},
		{name: "recorded head after effects", started: true},
		{name: "changed head after effects", started: true, changedHead: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupTriageProgress(t, true)
			var writes []string
			if tc.started {
				f.gh.interrupt = "comment"
				if err := f.apply(); !errors.Is(err, context.Canceled) {
					t.Fatalf("interrupted comment returned %v", err)
				}
				writes = []string{"comment"}
			}
			f.gh.prs[0].State = "MERGED"
			if tc.changedHead {
				f.gh.prs[0].HeadOID = "changed"
				f.gh.branch = "changed"
			}
			branch := f.gh.branch
			if err := f.apply(); err != nil {
				t.Fatal(err)
			}
			_, _, d := f.readDecision()
			if d.Progress.Completed || d.Progress.Superseded == tc.started || f.gh.branch != branch ||
				(d.Progress.Refusal != "") != tc.started || !slices.Equal(f.gh.writes, writes) {
				t.Fatalf("decision = %+v, branch = %q, writes = %v", d.Progress, f.gh.branch, f.gh.writes)
			}
			if tc.started && !strings.Contains(d.Progress.Refusal, "merged after triage effects began") {
				t.Fatalf("refusal = %q, want a merge conflict with started effects", d.Progress.Refusal)
			}
		})
	}
}

// Reject accepting a merge before verifying its base and ownership.
func TestTriageRefusesMergedPullRequestWithChangedTarget(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*github.PR)
	}{
		{"changed base", func(pr *github.PR) { pr.BaseRef = "another-base" }},
		{"changed author", func(pr *github.PR) { pr.Author.ID = 123 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupTriageProgress(t, true)
			pr := &f.gh.prs[0]
			pr.State, pr.HeadOID = "MERGED", "changed"
			tc.change(pr)
			if err := f.apply(); err != nil {
				t.Fatal(err)
			}
			_, _, d := f.readDecision()
			if d.Progress.Completed || d.Progress.Superseded || len(f.gh.writes) != 0 ||
				!strings.Contains(d.Progress.Refusal, "ownership, branch, base or head changed") {
				t.Fatalf("decision = %+v, writes = %v", d.Progress, f.gh.writes)
			}
		})
	}
}

func TestTriageRefusalRaisesOneHoldWithReason(t *testing.T) {
	f := setupTriageProgress(t, true)
	gh := f.setupStopHolds()
	f.gh.prs[0].HeadOID = "changed"
	for range 8 {
		if err := f.apply(); err != nil {
			t.Fatal(err)
		}
	}
	row, _, d := f.readDecision()
	if row.Phase != string(WaitMaintainer) || d.Progress.Completed || len(f.gh.writes) != 0 ||
		len(gh.comments) != 1 || !strings.Contains(gh.comments[0].Body, "head changed") {
		t.Fatalf("refusal = %q, phase = %s, holds = %+v", d.Progress.Refusal, row.Phase, gh.comments)
	}
	holds, err := decisions.ListHolds(t.Context(), f.store)
	if err != nil || len(holds) != 1 || !holds[0].Active() {
		t.Fatalf("holds = %+v, error = %v", holds, err)
	}
}

// Reject a release that leaves the post stuck, skips the lookup, or allows
// more than one additional create.
func TestTriageReleasesUnconfirmedExplanation(t *testing.T) {
	for _, tc := range []struct {
		name          string
		visiblePostID int64
		unknownAgain  bool
		wantCreates   int
		wantRound     int
	}{
		{name: "create succeeds", wantCreates: 2, wantRound: 1},
		{name: "first comment appears", visiblePostID: 101, wantCreates: 1, wantRound: 1},
		{name: "create is unconfirmed again", unknownAgain: true, wantCreates: 2, wantRound: 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := setupTriageProgress(t, true)
			holds := f.setupStopHolds()
			f.gh.createCommentErr = errors.New("lost comment create response")
			advance := func() {
				t.Helper()
				for range 20 {
					if err := f.apply(); err != nil {
						t.Fatal(err)
					}
				}
			}
			advance()
			if len(holds.comments) != 1 || len(holds.labels) != 1 || f.gh.creates != 1 || f.gh.prs[0].State != "OPEN" {
				t.Fatalf("first hold: %d comments, labels %v, %d creates, PR %s", len(holds.comments), holds.labels, f.gh.creates, f.gh.prs[0].State)
			}
			_, _, d := f.readDecision()
			if tc.visiblePostID != 0 {
				key := fmt.Sprintf("%d-%d", issueNumber, d.Generation)
				f.gh.prComments = map[int][]github.Comment{disposedPR: {{
					ID:     tc.visiblePostID,
					Body:   issues.Marker(issues.ToolPrefix, triageCloseComment, key),
					Author: github.Actor{ID: botAccount},
				}}}
			}
			if !tc.unknownAgain {
				f.gh.createCommentErr = nil
			}
			holds.labels = nil
			advance()
			_, _, d = f.readDecision()
			if f.gh.creates != tc.wantCreates || d.Progress.HoldRound != tc.wantRound || len(holds.comments) != tc.wantRound {
				t.Fatalf("after release: %d creates, hold round %d, %d hold comments", f.gh.creates, d.Progress.HoldRound, len(holds.comments))
			}
			if tc.unknownAgain {
				if len(holds.labels) != 1 || f.gh.prs[0].State != "OPEN" {
					t.Fatalf("second hold: labels %v, PR %s", holds.labels, f.gh.prs[0].State)
				}
			} else if len(holds.labels) != 0 || !d.sharedEffectsObserved() {
				t.Fatalf("disposal after release: labels %v, progress %+v", holds.labels, d.Progress.Disposal)
			}
			if tc.visiblePostID != 0 && d.Progress.Disposal.Post.ObjectID != tc.visiblePostID {
				t.Fatalf("recovered comment = %d, want %d", d.Progress.Disposal.Post.ObjectID, tc.visiblePostID)
			}
		})
	}
}

func TestTriageWaitsForPullRequestHold(t *testing.T) {
	f := setupTriageProgress(t, true)
	f.gh.prs[0].Labels = []string{issues.ActionNeededLabel}
	if err := f.apply(); err != nil || len(f.gh.writes) != 0 {
		t.Fatalf("held writes = %v, error = %v", f.gh.writes, err)
	}
	f.gh.prs[0].Labels = nil
	if err := f.apply(); err != nil {
		t.Fatal(err)
	}
	_, _, d := f.readDecision()
	if !d.sharedEffectsObserved() {
		t.Fatalf("releasing the hold lost the original decision: %+v", d.Progress)
	}
}

func TestTriageKeepsWorkflowsWithTheirOwnParts(t *testing.T) {
	f := setupTriageProgress(t, false)
	row, item, d := f.readDecision()
	workflow := &roles.OperatorWorkflow{
		Start:    "Start with a checked-out repository.",
		Commands: "seter issue graph --snapshot issues/testdata/graph.json",
		Progress: "The command prints its report.",
		Errors:   "Correct an invalid snapshot and retry.",
		End:      "Read the reported cycles.",
	}
	d.Progress.Parts = []checkedTriagePart{
		{ReplacementPart: issues.ReplacementPart{Key: "first", Draft: issues.Draft{Kind: "task"}}, Workflow: workflow},
		{ReplacementPart: issues.ReplacementPart{Key: "second", Draft: issues.Draft{Kind: "task"}}},
	}
	if err := f.checkpointTriage(t.Context(), &row, item, d, "parts"); err != nil {
		t.Fatal(err)
	}
	row, item, d = f.readDecision()
	if parts := d.Progress.Parts; len(parts) != 2 || parts[0].Workflow == nil ||
		parts[0].Workflow.Commands != workflow.Commands || parts[1].Workflow != nil {
		t.Fatalf("workflows crossed part boundaries: %+v", parts)
	}
	if err := d.Progress.Parts[0].validateWorkflow(); err != nil {
		t.Fatal(err)
	}
	d.Progress.Parts[1].Workflow = &roles.OperatorWorkflow{}
	if err := f.checkpointTriage(t.Context(), &row, item, d, "parts-edited"); err != nil {
		t.Fatal(err)
	}
	if err := f.apply(); err != nil {
		t.Fatal(err)
	}
	_, _, d = f.readDecision()
	if !strings.Contains(d.Progress.Refusal, `"second"`) || len(f.gh.writes) != 0 {
		t.Fatalf("invalid part workflow was not refused before writes: %+v, %v", d.Progress, f.gh.writes)
	}
}

// Reject giving source closure precedence over a staged replacement, even
// with an older decision awaiting application and the recorded PR closed.
func TestTriageReplacementRemainsPendingAtSourceClose(t *testing.T) {
	f := Facts{
		IssueClosed: true,
		PR:          &PRFact{Closed: true},
		triageDecisions: []triageDecision{
			{Generation: 2, Input: &controlplane.TriageInput{}},
			{
				Generation: 3,
				Input:      &controlplane.TriageInput{},
				Progress: triageProgress{
					Parts: []checkedTriagePart{
						{ReplacementPart: issues.ReplacementPart{Key: "first"}},
						{ReplacementPart: issues.ReplacementPart{Key: "second"}},
					},
				},
			},
		},
	}
	if d := f.pendingTriage(); d == nil || d.Generation != 3 {
		t.Fatalf("pending decision = %+v, want staged generation 3", d)
	}
	if phase, _ := Compute(f); phase != ToTriage {
		t.Fatalf("phase = %s before replacement completion", phase)
	}
	f.triageDecisions[1].Progress.Completed = true
	if phase, _ := Compute(f); phase != Done {
		t.Fatalf("phase = %s after replacement completion", phase)
	}
}

func TestTriageCompletionReleasesItsWorkOrReviewStop(t *testing.T) {
	for _, stop := range []workStop{
		{phase: ToTriage, attempt: controlplane.AttemptRecord{ID: "author", Generation: 1}},
		{phase: ToTriage, review: Review{Generation: 1}},
	} {
		input := &controlplane.TriageInput{Stop: stop.cause()}
		f := Facts{
			Attempts: []controlplane.AttemptRecord{{
				Grant:      controlplane.Grant{Role: triager, Triage: input},
				Generation: 3,
				State:      measures.StateSettled,
			}},
			triageDecisions: []triageDecision{{Generation: 3, Input: input}},
		}
		if got := f.resolveStop(stop, 1); got.phase != ToTriage || got.grantTriager {
			t.Fatalf("pending decision released the stop: %+v", got)
		}
		f.triageDecisions[0].Progress.Completed = true
		if got := f.resolveStop(stop, 1); got.phase != "" {
			t.Fatalf("completed decision left its stop active: %+v", got)
		}
	}
}
