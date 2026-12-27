package control

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// Several reconciles of the same head must not add it twice, rewrite it or
// squash it directly. A design change qualifies without a review.
func TestReconcileEnqueuesReadyPullRequestOnce(t *testing.T) {
	for _, tt := range []struct {
		name   string
		behind int
		design bool
	}{
		{name: "up to date"},
		{name: "behind", behind: 1},
		{name: "unreviewed design", behind: 1, design: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			head := f.approvedPR(write(t, "change.md"))
			f.s.config().Merge.Queue = true
			if tt.design {
				f.s.config().Issues.DesignLabel = "kind/design"
				f.clearReviews()
			}
			f.edit(func(st *ghState) {
				st.MergeQueueOn, st.Behind = true, tt.behind
				st.PR.NodeID = "PR_70"
				if tt.design {
					st.Issue.Labels = []github.Label{{Name: "kind/design"}}
				}
			})

			f.must()
			f.must()

			st := f.state()
			if st.Enqueued != 1 || !st.Queued || st.PR.Draft || merged(st) {
				t.Fatalf("queue entries = %d, queued = %t, PR = %+v, writes = %q", st.Enqueued, st.Queued, st.PR, st.Writes)
			}
			if got := f.repo.run(f.repo.origin, "rev-parse", branchName(7)); got != head {
				t.Errorf("branch head = %s, want the approved head %s", got, head)
			}
			if issue := f.s.status[7]; issue.Action != "wait" || !strings.Contains(issue.Reason, "PR #70 is in the merge queue") {
				t.Errorf("status = %+v, want a wait in the merge queue", issue)
			}
		})
	}
}

// Conflicts and maintainer holds still prevent enqueueing. With the queue
// off, being behind still calls for a rebase before a direct merge.
func TestReconcileRespectsMergeBarriers(t *testing.T) {
	for _, tt := range []struct {
		name, path string
		queue      bool
		behind     int
		conflict   bool
		held       bool
		want       actionKind
	}{
		{name: "behind with queue off", path: "a.txt", behind: 1, want: actRebase},
		{name: "conflicting", path: "a.txt", queue: true, conflict: true, want: actRebase},
		{name: "maintainer merges", path: "kindling/README.md", queue: true, want: actAskMerge},
		{name: "action needed", path: "a.txt", queue: true, held: true, want: actRecordHold},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.s.config().Merge.Queue = tt.queue
			f.approvedPR(write(t, tt.path))
			f.edit(func(st *ghState) {
				st.MergeQueueOn, st.Behind = tt.queue, tt.behind
				if tt.held {
					st.Issue.Labels = []github.Label{{Name: labelActionNeeded}}
				}
				if tt.conflict {
					st.PR.Mergeable, st.PR.MergeableState = new(false), "dirty"
				}
			})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if err := f.s.reconcile(ctx, 7); err != nil {
				t.Fatal(err)
			}
			cancel()
			f.s.jobs.Wait()

			if st := f.state(); st.Enqueued != 0 || merged(st) {
				t.Errorf("writes = %q, want no merge or enqueue", st.Writes)
			}
			if got := f.s.status[7]; got.Action != tt.want.String() {
				t.Errorf("status = %+v, want %s", got, tt.want)
			}
		})
	}
}

// Only with both switches off can an up-to-date pull request be squash-merged.
func TestReconcileRequiresMatchingMergeQueueConfiguration(t *testing.T) {
	for _, tt := range []struct {
		name        string
		configured  bool
		branchQueue bool
		want        actionKind
		reason      string
	}{
		{name: "both off", want: actMerge},
		{name: "rule on", branchQueue: true, want: actWait, reason: "main merges only through its merge queue, but merge.queue is off: set merge.queue = true"},
		{name: "key on", configured: true, want: actWait, reason: "main has no merge queue: turn it on in the branch rules for main"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.approvedPR(write(t, "change.md"))
			f.s.config().Merge.Queue = tt.configured
			f.edit(func(st *ghState) { st.MergeQueueOn = tt.branchQueue })

			f.must()

			if st := f.state(); merged(st) != (tt.want == actMerge) || st.Enqueued != 0 {
				t.Errorf("writes = %q, want %s", st.Writes, tt.want)
			}
			if got := f.s.status[7]; got.Action != tt.want.String() || !strings.Contains(got.Reason, tt.reason) {
				t.Errorf("status = %+v, want %s with %q", got, tt.want, tt.reason)
			}
		})
	}
}

// A run that cannot provide evidence for this entry must leave the head
// eligible to be queued again. An entry older than the head skips the run read.
func TestReconcileRequeuesWithoutCurrentMergeGroupFailure(t *testing.T) {
	for _, tt := range []struct {
		name            string
		entryBeforeHead bool
		beforeEntry     bool
		otherPR         bool
		conclusion      string
	}{
		{name: "cancelled", conclusion: "cancelled"},
		{name: "entry predates head", entryBeforeHead: true, conclusion: "failure"},
		{name: "run predates entry", beforeEntry: true, conclusion: "failure"},
		{name: "run on another pull request", otherPR: true, conclusion: "failure"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.approvedPR(write(t, "change.md"))
			f.s.config().Merge.Queue = true
			f.edit(func(st *ghState) {
				removedWithMergeGroup(st, tt.conclusion)
				switch {
				case tt.entryBeforeHead:
					st.HeadDate = st.QueueAdded.Add(time.Second)
				case tt.beforeEntry:
					st.MergeGroupRuns[0].CreatedAt = st.QueueAdded.Add(-time.Second)
				case tt.otherPR:
					st.MergeGroupRuns[0].HeadBranch = "gh-readonly-queue/main/pr-700-0123abcd"
				}
			})

			f.must()

			st := f.state()
			if !st.Queued || st.Enqueued != 1 || merged(st) {
				t.Errorf("writes = %q, want another enqueue", st.Writes)
			}
			if tt.entryBeforeHead && st.MergeGroupReads != 0 {
				t.Errorf("read merge groups for an entry that predates the head")
			}
		})
	}
}

// The failing group jobs must reach the right role's brief even when the
// approved head passed its own CI and is behind the default branch.
func TestReconcileFixesMergeGroupFailureWithEvidence(t *testing.T) {
	for _, role := range []string{config.RoleImplementer, config.RoleFixer} {
		t.Run(role, func(t *testing.T) {
			f, h := mergeGroupFixFixture(t, role)
			f.edit(func(st *ghState) {
				removedWithMergeGroup(st, "failure")
				st.Behind = 1
				st.BehindHeads = map[string]int{st.MergeGroupRuns[0].HeadSHA: 0}
				st.MainLog = "integration mismatch"
			})

			f.must()
			f.s.jobs.Wait()

			if st := f.state(); st.Enqueued != 0 || merged(st) {
				t.Errorf("writes = %q, want a fix attempt", st.Writes)
			}
			if h.calls != 1 {
				t.Fatalf("harness calls = %d, want one fix", h.calls)
			}
			if a := f.document().Ledger.last(); a == nil || a.Role != role || a.Outcome != outcomeDone {
				t.Errorf("last attempt = %+v, want done %s fix", a, role)
			}
			brief := h.readBrief(t, 1)
			for _, want := range []string{"Group integration: failure", "integration mismatch", "jobs ran in the merge queue", "pull requests queued ahead of it"} {
				if !strings.Contains(brief, want) {
					t.Errorf("fix brief lacks %q:\n%s", want, brief)
				}
			}
			if strings.Contains(brief, "## Review findings") {
				t.Errorf("fix brief included a review that approved the head:\n%s", brief)
			}
		})
	}
}

// Requeueing every failure would skip the fix on a group that tested the
// current base. Fixing every failure would launch an attempt on the stale one.
func TestReconcileRequeuesMergeGroupFailureOnMovedBase(t *testing.T) {
	for _, role := range []string{config.RoleImplementer, config.RoleFixer} {
		t.Run(role, func(t *testing.T) {
			f, h := mergeGroupFixFixture(t, role)
			f.edit(func(st *ghState) {
				removedWithMergeGroup(st, "failure")
				st.BehindHeads = map[string]int{st.MergeGroupRuns[0].HeadSHA: 1}
			})
			attempts := len(f.ledger())

			f.must()
			f.s.jobs.Wait()
			f.must()
			f.s.jobs.Wait()

			if st := f.state(); st.Enqueued != 1 || !st.Queued {
				t.Fatalf("writes = %q, want one requeue", st.Writes)
			}
			if h.calls != 0 || len(f.ledger()) != attempts {
				t.Fatalf("harness calls = %d, ledger = %+v, want no new attempt", h.calls, f.ledger())
			}

			f.edit(func(st *ghState) {
				st.Queued = false
				run := st.MergeGroupRuns[0]
				run.ID++
				run.HeadSHA = "ba9876543210ba9876543210ba9876543210ba98"
				run.CreatedAt = st.QueueAdded.Add(time.Minute)
				run.Jobs = []github.Job{{ID: 43, Name: "Current group integration", Status: "completed", Conclusion: "failure"}}
				st.MergeGroupRuns = append(st.MergeGroupRuns, run)
				st.BehindHeads[run.HeadSHA] = 0
			})

			f.must()
			f.s.jobs.Wait()

			if st := f.state(); st.Enqueued != 1 || st.Queued {
				t.Errorf("writes = %q, want no second requeue", st.Writes)
			}
			if h.calls != 1 || len(f.ledger()) != attempts+1 {
				t.Fatalf("harness calls = %d, ledger = %+v, want one fix attempt", h.calls, f.ledger())
			}
			if a := f.document().Ledger.last(); a == nil || a.Role != role || a.Outcome != outcomeDone {
				t.Errorf("last attempt = %+v, want done %s fix", a, role)
			}
			if brief := h.readBrief(t, 1); !strings.Contains(brief, "Current group integration: failure") {
				t.Errorf("fix brief lacks the current group's failed job:\n%s", brief)
			}
		})
	}
}

func mergeGroupFixFixture(t *testing.T, role string) (*fixture, *designerHarness) {
	t.Helper()
	var f *fixture
	var h *designerHarness
	if role == config.RoleFixer {
		f, h = newDesign(t, designResult(t))
		f.s.config().Roles[role] = config.RoleSpec{Profiles: []string{"two/d/low"}}
	} else {
		f, h = newImplementer(t, doneResult(t))
	}
	f.s.config().Slots = 1
	f.s.config().Merge.Queue = true
	f.approvedPR(write(t, "change.md"))
	return f, h
}

func removedWithMergeGroup(st *ghState, conclusion string) {
	st.MergeQueueOn = true
	st.HeadDate = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	st.QueueAdded = st.HeadDate.Add(time.Minute)
	st.MergeGroupRuns = []fakeMergeGroupRun{{
		ID: 78, WorkflowID: 8, HeadBranch: "gh-readonly-queue/main/pr-70-0123abcd",
		HeadSHA:   "abcdef012345abcdef012345abcdef012345abcd",
		CreatedAt: st.QueueAdded.Add(time.Minute), Conclusion: conclusion,
		Jobs: []github.Job{{ID: 42, Name: "Group integration", Status: "completed", Conclusion: conclusion}},
	}}
}
