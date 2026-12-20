package control

import (
	"bytes"
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func (f *fixture) project() {
	f.t.Helper()
	f.s.config().Project = config.Project{
		Owner: "o", Number: 1,
		Status: config.ProjectStatus{Waiting: "Todo", InProgress: "In Progress", InReview: "In Review", Done: "Done"},
	}
}

func (f *fixture) board(want string) {
	f.t.Helper()
	if st := f.state(); !st.ProjectPresent || st.ProjectOption != "option-"+want {
		f.t.Fatalf("project status = %q, want %q; calls %v", st.ProjectOption, want, st.Writes)
	}
}

func projectMutations(writes []string) []string {
	return slices.DeleteFunc(slices.Clone(writes), func(w string) bool {
		return w != "project add" && w != "project update"
	})
}

// A stage added to the PR display must also get a board bucket.
func TestBoardStatusCoversPRStages(t *testing.T) {
	check := func(stage string) {
		t.Helper()
		_, ok := boardStatus(stage)
		if ok != (stage != "" && stage != "Action needed") {
			t.Errorf("stage %q: mapped = %t", stage, ok)
		}
	}
	for kind := actionKind(0); kind < actCount; kind++ {
		check(prStage(observed{}, action{kind: kind}))
	}
	for _, stage := range []string{"Needs approval", "Waiting for build", "Running CI", "Queued", "Waiting for CI", "Waiting to merge"} {
		check(prStage(observed{}, action{kind: actWait, waitStage: stage}))
	}
	check(prStage(observed{conflict: true}, action{kind: actRebase}))
	check(prStage(observed{issue: openIssue(labelActionNeeded)}, action{kind: actRecordHold}))
	check("Diagnosis")
}

// A display that stays at its first value, writes every pass, or uses the
// current board value to decide what work to do fails these checks.
func TestProjectStatusLifecycle(t *testing.T) {
	f, h := replanFixture(t, []string{planResult(t), replanDelivery, reviewResultJSON(outcomeApprove)}, "", "printf change > change.txt")
	f.project()

	f.s.mu.Lock()
	f.s.holdLocked(8)
	f.s.mu.Unlock()
	f.must()
	f.board("Todo")
	if got := projectMutations(f.state().Writes); !slices.Equal(got, []string{"project add", "project update"}) {
		t.Fatalf("initial mutations %v", got)
	}
	before := len(f.state().Writes)
	f.must()
	if got := projectMutations(f.state().Writes[before:]); len(got) != 0 {
		t.Fatalf("repeated mutations %v", got)
	}
	f.edit(func(st *ghState) { st.ProjectOption = "option-Done" })
	f.must()
	f.board("Todo")
	requireNext(t, f, actPlan)

	f.edit(func(st *ghState) { st.ProjectOption = "option-Done" })
	f.s.mu.Lock()
	f.s.releaseLocked(8)
	f.s.mu.Unlock()
	f.replanStep(actPlan)
	f.board("In Progress")
	f.replanStep(actImplement)
	if f.state().PR == nil {
		f.replanStep(actOpenPR)
	}
	f.replanStep(actReview)
	f.board("In Review")
	if !f.state().PR.HasLabel(stagePrefix + "Review") {
		t.Fatalf("review stage missing: %v", f.prLabels())
	}
	f.replanStep(actMerge)
	// The fake records the merge request. Observe its completed PR next.
	f.edit(func(st *ghState) {
		if !merged(st) {
			t.Fatal("merge request missing")
		}
		st.PR.State, st.PR.Merged, st.PR.Head.SHA = "closed", true, st.MergedSHA
	})
	f.replanStep(actFileDrafts)
	f.board("Done")
	if f.state().Issue.State != "closed" || len(h.specs) != 3 {
		t.Fatalf("issue state %q, harness calls %d", f.state().Issue.State, len(h.specs))
	}
	if got := slices.DeleteFunc(slices.Clone(f.state().Writes), func(w string) bool { return w != "project field" }); len(got) != 1 {
		t.Fatalf("field read %d times", len(got))
	}
}

// The PR label and board bucket use the same stage when fixing CI and when
// GitHub has queued the approved head.
func TestProjectStatusMatchesPRStage(t *testing.T) {
	t.Run("fixing CI", func(t *testing.T) {
		f, _ := replanFixture(t, []string{replanDelivery}, "printf fixed > fix.txt")
		f.project()
		f.approvedPR(write(t, "change.txt"))
		f.edit(func(st *ghState) { st.CIConclusion = "failure" })
		f.replanStep(actImplement)
		f.board("In Progress")
		if !f.state().PR.HasLabel(stagePrefix + "Fixing CI") {
			t.Fatalf("PR stage = %v", f.prLabels())
		}
	})
	t.Run("queued", func(t *testing.T) {
		f := newFixture(t)
		f.project()
		f.approvedPR(write(t, "change.txt"))
		f.s.config().Merge.Queue = true
		f.edit(func(st *ghState) {
			st.MergeQueueOn, st.Queued = true, true
			st.PR.NodeID = "PR_70"
		})
		f.must()
		f.board("In Review")
		if !f.state().PR.HasLabel(stagePrefix + "Queued") {
			t.Fatalf("PR stage = %v", f.prLabels())
		}
	})
}

// A failed update is display-only and does not prevent the planning job.
func TestProjectStatusWriteFailure(t *testing.T) {
	f, h := replanFixture(t, []string{planResult(t)})
	f.project()
	var log bytes.Buffer
	f.s.log = slog.New(slog.NewTextHandler(&log, nil))
	f.edit(func(st *ghState) {
		st.ProjectPresent = true
		st.ProjectOption = "option-Todo"
		st.FailOn = "project update"
	})
	f.replanStep(actPlan)
	if len(h.specs) != 1 || f.document().latestPlan() == nil || !strings.Contains(log.String(), "level=WARN msg=\"show issue project status\"") {
		t.Fatalf("planning calls %d, log %s", len(h.specs), log.String())
	}
	f.board("Todo")
}

// Even the resync fast path for a blocked issue must show waiting.
func TestProjectStatusBlocked(t *testing.T) {
	f := newFiling(t, "kindling")
	f.project()
	f.add(github.Issue{Number: 8})
	f.edit(func(st *ghState) {
		st.Issue.User.Login = "me"
		st.ListGraph = true
		st.Edges = map[int][]int{7: {8}}
		st.ProjectPresent = true
		st.ProjectOption = "option-In Progress"
	})
	f.s.resync(context.Background())
	f.board("Todo")
	if f.s.queue.any(func(n int) bool { return n == 7 }, false) {
		t.Fatal("blocked issue was queued")
	}
	before := len(f.state().Writes)
	f.s.resync(context.Background())
	if got := projectMutations(f.state().Writes[before:]); len(got) != 0 {
		t.Fatalf("repeated blocked mutations %v", got)
	}
	f.edit(func(st *ghState) { st.ProjectOption = "option-Done" })
	f.s.resync(context.Background())
	f.board("Todo")
}

// A hold must keep the display and labels as they are. A disabled project
// must make no project calls at all.
func TestProjectStatusHeldAndDisabled(t *testing.T) {
	for _, configured := range []bool{false, true} {
		f := newFixture(t, labelActionNeeded)
		if configured {
			f.project()
		} else {
			f.removeLabel(labelActionNeeded)
		}
		f.edit(func(st *ghState) {
			st.ProjectPresent = true
			st.ProjectOption = "option-In Review"
		})
		labels := f.labels()
		f.must()
		f.board("In Review")
		if !slices.Equal(labels, f.labels()) || slices.ContainsFunc(f.state().Writes, func(w string) bool { return strings.HasPrefix(w, "project ") }) {
			t.Fatalf("labels %v, writes %v", f.labels(), f.state().Writes)
		}
	}
}

// Startup rejects an installation without write access or a missing option.
func TestProjectStatusConfiguration(t *testing.T) {
	for _, tc := range []struct{ permission, missing, want string }{
		{"", "", "lacks the organization permission Projects: Read and write"},
		{"read", "", "lacks the organization permission Projects: Read and write"},
		{"write", "In Review", "project.status.in_review"},
		{"write", "", ""},
	} {
		f := newFixture(t)
		f.project()
		f.edit(func(st *ghState) {
			st.ProjectPermission, st.ProjectMissingOption = tc.permission, tc.missing
		})
		err := f.s.CheckProject(context.Background())
		if tc.want == "" && err != nil || tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)) {
			t.Fatalf("permission %q, missing %q: got %v, want %q", tc.permission, tc.missing, err, tc.want)
		}
	}
}
