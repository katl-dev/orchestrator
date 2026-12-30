package control

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/brief/facts"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide/decidetest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing/filingtest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/jobstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/judges"
	reviewjob "github.com/katl-dev/orchestrator/kindling/internal/control/jobs/review"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/stage"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

func (f *fixture) issueStatus() {
	f.t.Helper()
	f.s.config().IssueStatus = config.IssueStatus{Waiting: "Todo", InProgress: "In Progress", InReview: "In Review"}
	f.s.resetScheduler()
}

func (f *fixture) board(want string) {
	f.t.Helper()
	if st := f.state(); st.IssueStatusID != "option-"+want {
		f.t.Fatalf("issue status = %q, want %q; calls %v", st.IssueStatusID, want, st.Writes)
	}
}

func statusMutations(writes []string) []string {
	return slices.DeleteFunc(slices.Clone(writes), func(w string) bool {
		return w != "status update"
	})
}

// A display that stays at its first value, writes every pass, or uses the
// current board value to decide what work to do fails these checks.
func TestIssueStatusLifecycle(t *testing.T) {
	f, h := replanFixture(t, []string{planResult(t), replanDelivery, jobstest.ReviewResultJSON(ledger.OutcomeApprove)}, "", "printf change > change.txt")
	f.issueStatus()

	takeSlot(t, f.s, 8)
	f.must()
	f.board("Todo")
	if got := statusMutations(f.state().Writes); !slices.Equal(got, []string{"status update"}) {
		t.Fatalf("initial mutations %v", got)
	}
	before := len(f.state().Writes)
	f.must()
	if got := statusMutations(f.state().Writes[before:]); len(got) != 0 {
		t.Fatalf("repeated mutations %v", got)
	}
	f.edit(func(st *githubtest.State) { st.IssueStatusID = "option-In Review" })
	f.must()
	f.board("Todo")
	requireNext(t, f, decide.ActPlan)

	f.edit(func(st *githubtest.State) { st.IssueStatusID = "option-In Review" })
	f.s.sched.End(8, false)
	f.replanStep(decide.ActPlan)
	f.board("In Progress")
	f.replanStep(decide.ActImplement)
	if f.state().PR == nil {
		f.replanStep(decide.ActOpenPR)
	}
	f.replanStep(decide.ActReview)
	f.board("In Review")
	if !f.state().PR.HasLabel(stage.Prefix + "Review") {
		t.Fatalf("review stage missing: %v", f.prLabels())
	}
	f.replanStep(decide.ActMerge)
	// The fake records the merge request. Observe its completed PR next.
	f.edit(func(st *githubtest.State) {
		if !githubtest.MergeRequested(st) {
			t.Fatal("merge request missing")
		}
		st.PR.State, st.PR.Merged, st.PR.Head.SHA = "closed", true, st.MergedSHA
	})
	beforeClose := len(statusMutations(f.state().Writes))
	f.replanStep(decide.ActFileDrafts)
	f.board("Done")
	if len(statusMutations(f.state().Writes)) != beforeClose {
		t.Fatal("closure used a status mutation")
	}
	if f.state().Issue.State != "closed" || len(h.specs) != 3 {
		t.Fatalf("issue state %q, harness calls %d", f.state().Issue.State, len(h.specs))
	}
	if got := slices.DeleteFunc(slices.Clone(f.state().Writes), func(w string) bool { return w != "status options" }); len(got) != 1 {
		t.Fatalf("field read %d times", len(got))
	}
}

// The PR label and board bucket use the same stage when fixing CI and when
// GitHub has queued the approved head.
func TestIssueStatusMatchesPRStage(t *testing.T) {
	t.Run("fixing CI", func(t *testing.T) {
		f, _ := replanFixture(t, []string{replanDelivery}, "printf fixed > fix.txt")
		f.issueStatus()
		f.approvedPR(write(t, "change.txt"))
		f.edit(func(st *githubtest.State) { st.CIConclusion = "failure" })
		f.replanStep(decide.ActImplement)
		f.board("In Progress")
		if !f.state().PR.HasLabel(stage.Prefix + "Fixing CI") {
			t.Fatalf("PR stage = %v", f.prLabels())
		}
	})
	t.Run("queued", func(t *testing.T) {
		f := newFixture(t)
		f.issueStatus()
		f.approvedPR(write(t, "change.txt"))
		f.s.config().Merge.Queue = true
		f.edit(func(st *githubtest.State) {
			st.MergeQueueOn, st.Queued = true, true
			st.PR.NodeID = "PR_70"
		})
		f.must()
		f.board("In Review")
		if !f.state().PR.HasLabel(stage.Prefix + "Queued") {
			t.Fatalf("PR stage = %v", f.prLabels())
		}
	})
}

// Even the resync fast path for a blocked issue must show waiting.
func TestIssueStatusBlocked(t *testing.T) {
	f := newFiling(t, "kindling")
	f.issueStatus()
	f.add(github.Issue{Number: 8})
	f.edit(func(st *githubtest.State) {
		st.Issue.User.Login = "me"
		st.ListGraph = true
		st.Edges = map[int][]int{7: {8}}
		st.IssueStatusID = "option-In Progress"
	})
	f.s.resync(context.Background())
	f.board("Todo")
	if f.s.queued(7) {
		t.Fatal("blocked issue was queued")
	}
	before := len(f.state().Writes)
	f.s.resync(context.Background())
	if got := statusMutations(f.state().Writes[before:]); len(got) != 0 {
		t.Fatalf("repeated blocked mutations %v", got)
	}
	f.edit(func(st *githubtest.State) { st.IssueStatusID = "option-In Review" })
	f.s.resync(context.Background())
	f.board("Todo")
}

// A hold must keep the board status and labels as they are.
func TestIssueStatusHeld(t *testing.T) {
	f := newFixture(t, issue.LabelActionNeeded)
	f.issueStatus()
	f.edit(func(st *githubtest.State) {
		st.IssueStatusID = "option-In Review"
	})
	labels := f.labels()
	f.must()
	f.board("In Review")
	if !slices.Equal(labels, f.labels()) || slices.ContainsFunc(f.state().Writes, func(w string) bool { return strings.HasPrefix(w, "status ") }) {
		t.Fatalf("labels %v, writes %v", f.labels(), f.state().Writes)
	}
}

// An obsolete issue must retain the closing status GitHub assigns, even
// though the reconcile began with an open issue in triage.
func TestIssueStatusObsoleteClosure(t *testing.T) {
	f, _ := closureFixture(t, moveQueueRequirements(), true)
	f.issueStatus()
	f.replanStep(decide.ActTriage)
	f.replanStep(decide.ActAssessClosure)
	before := len(statusMutations(f.state().Writes))
	f.replanStep(decide.ActApplyClosure)
	f.board("Not planned")
	if f.state().Issue.State != "closed" || len(statusMutations(f.state().Writes)) != before {
		t.Fatalf("obsolete closure: %v", f.state().Writes)
	}
}

// The early running-job return must repair a manual status change and
// observe a hold applied on the running job's PR.
func TestIssueStatusRunningReview(t *testing.T) {
	f, _ := replanFixture(t, nil)
	f.issueStatus()
	f.approvedPR(write(t, "change.txt"))
	f.clearReviews()
	started, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(release) })
	f.s.jobs.Review = reviewjob.New(f.s.config, f.s.id.defaultRef, f.s.log, judges.New(f.s.config), f.s.ws,
		blockedBrief{Facts: f.s.facts, started: started, release: release}, f.s.reader.Consolidation, f.s.filer, f.s.gh)
	requireNext(t, f, decide.ActReview)
	f.must()
	select {
	case <-started:
	case <-time.After(5 * time.Second):
		t.Fatal("review did not start")
	}
	f.board("In Review")
	f.edit(func(st *githubtest.State) { st.IssueStatusID = "option-Todo" })
	f.must()
	f.board("In Review")
	f.edit(func(st *githubtest.State) {
		st.IssueStatusID = "option-Todo"
		st.PR.Labels = append(st.PR.Labels, github.Label{Name: issue.LabelActionNeeded})
	})
	f.must()
	f.board("Todo")
}

// A slotless rebase can become a slot waiter when it encounters a conflict.
func TestIssueStatusConflictSlotWait(t *testing.T) {
	f, _ := replanFixture(t, []string{prerequisiteResult(t, config.RoleResolver, decidetest.PrerequisiteNeed(30))})
	f.issueStatus()
	f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/c/low"}}
	f.approvedPR(write(t, "change.txt"))
	f.repo.Commit("main", map[string]string{"change.txt": "conflicting change\n"}, "move base")
	f.add(github.Issue{Number: 30})
	f.edit(func(st *githubtest.State) { st.PR.Mergeable, st.PR.MergeableState = new(false), "dirty" })
	takeSlot(t, f.s, 8)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	requireNext(t, f, decide.ActRebase)
	if err := f.s.reconcile(ctx, 7); err != nil {
		t.Fatal(err)
	}
	eventually(t, "resolver slot claim", func() bool { return f.s.claimCount() == 1 })
	if !f.s.queued(7) {
		t.Fatal("claim did not schedule a display pass")
	}
	f.must()
	f.board("Todo")
	f.s.sched.End(8, false)
	f.s.inflight.Wait()
}

// Filing can switch from its empty stage into diagnosis during a pass.
func TestIssueStatusFilingDiagnosis(t *testing.T) {
	f, h := diagnosisFixture(t, marshal(t, ledger.Triage{Action: ledger.TriageMaintainer, Reason: "The filing rule needs repair."}))
	f.issueStatus()
	f.edit(func(st *githubtest.State) {
		st.Issue.Labels = append(st.Issue.Labels, github.Label{Name: "kind/design"})
		st.IssueStatusID = "option-In Review"
	})
	a := decidetest.DesignDone("h1")
	mergedDesign(f, a)
	f.postDrafts(a.Started, issue.Draft{Key: "invalid key", Kind: issue.DraftTask, Title: "Repair the queue", Body: filingtest.FormBody("Fix the queue.", "the queue works.")})
	f.replanStep(decide.ActFileDrafts)
	f.board("In Progress")
	if len(h.specs) != 1 {
		t.Fatalf("diagnosis calls = %d", len(h.specs))
	}
}

// blockedBrief holds a review open before it asks anything.
type blockedBrief struct {
	*facts.Facts
	started, release chan struct{}
}

func (b blockedBrief) IssueText(context.Context, issue.Snapshot) (string, error) {
	close(b.started)
	<-b.release
	return "", errors.New("the review was only held open")
}
