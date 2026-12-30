package control

import (
	"context"
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// Several reconciles of the same head must not add it twice, rewrite it or
// squash it directly. An approved design also qualifies.
func TestReconcileEnqueuesReadyPullRequestOnce(t *testing.T) {
	for _, tt := range []struct {
		name   string
		behind int
		design bool
	}{
		{name: "up to date"},
		{name: "behind", behind: 1},
		{name: "approved design", behind: 1, design: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			head := f.approvedPR(write(t, "change.md"))
			f.s.config().Merge.Queue = true
			if tt.design {
				f.s.config().Issues.DesignLabel = "kind/design"
			}
			f.edit(func(st *githubtest.State) {
				st.MergeQueueOn, st.Behind = true, tt.behind
				st.PR.NodeID = "PR_70"
				if tt.design {
					st.Issue.Labels = []github.Label{{Name: "kind/design"}}
				}
			})

			f.must()
			f.must()

			st := f.state()
			if st.Enqueued != 1 || !st.Queued || st.PR.Draft || githubtest.MergeRequested(st) {
				t.Fatalf("queue entries = %d, queued = %t, PR = %+v, writes = %q", st.Enqueued, st.Queued, st.PR, st.Writes)
			}
			if got := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)); got != head {
				t.Errorf("branch head = %s, want the approved head %s", got, head)
			}
			if item := f.s.statuses.issues[7]; item.Action != "wait" || !strings.Contains(item.Reason, "PR #70 is in the merge queue") {
				t.Errorf("status = %+v, want a wait in the merge queue", item)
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
		want       decide.ActionKind
	}{
		{name: "behind with queue off", path: "a.txt", behind: 1, want: decide.ActRebase},
		{name: "conflicting", path: "a.txt", queue: true, conflict: true, want: decide.ActRebase},
		{name: "maintainer merges", path: "kindling/README.md", queue: true, want: decide.ActAskMerge},
		{name: "action needed", path: "a.txt", queue: true, held: true, want: decide.ActRecordHold},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.s.config().Merge.Queue = tt.queue
			f.approvedPR(write(t, tt.path))
			f.edit(func(st *githubtest.State) {
				st.MergeQueueOn, st.Behind = tt.queue, tt.behind
				if tt.held {
					st.Issue.Labels = []github.Label{{Name: issue.LabelActionNeeded}}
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
			f.s.inflight.Wait()

			if st := f.state(); st.Enqueued != 0 || githubtest.MergeRequested(st) {
				t.Errorf("writes = %q, want no merge or enqueue", st.Writes)
			}
			if got := f.s.statuses.issues[7]; got.Action != tt.want.String() {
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
		want        decide.ActionKind
		reason      string
	}{
		{name: "both off", want: decide.ActMerge},
		{name: "rule on", branchQueue: true, want: decide.ActWait, reason: "main merges only through its merge queue, but merge.queue is off: set merge.queue = true"},
		{name: "key on", configured: true, want: decide.ActWait, reason: "main has no merge queue: turn it on in the branch rules for main"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.approvedPR(write(t, "change.md"))
			f.s.config().Merge.Queue = tt.configured
			f.edit(func(st *githubtest.State) { st.MergeQueueOn = tt.branchQueue })

			f.must()

			if st := f.state(); githubtest.MergeRequested(st) != (tt.want == decide.ActMerge) || st.Enqueued != 0 {
				t.Errorf("writes = %q, want %s", st.Writes, tt.want)
			}
			if got := f.s.statuses.issues[7]; got.Action != tt.want.String() || !strings.Contains(got.Reason, tt.reason) {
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
		{name: "entry predates head", entryBeforeHead: true, conclusion: "failure"},
		{name: "run predates entry", beforeEntry: true, conclusion: "failure"},
		{name: "run on another pull request", otherPR: true, conclusion: "failure"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.approvedPR(write(t, "change.md"))
			f.s.config().Merge.Queue = true
			f.edit(func(st *githubtest.State) {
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
			if !st.Queued || st.Enqueued != 1 || githubtest.MergeRequested(st) {
				t.Errorf("writes = %q, want another enqueue", st.Writes)
			}
			if tt.entryBeforeHead && st.MergeGroupReads != 0 {
				t.Errorf("read merge groups for an entry that predates the head")
			}
		})
	}
}

// A continued interruption can reuse the group SHA, but must wait on the
// same cause after the one free requeue. Before that requeue, seeing the same
// entry again, even after a restart, spends no additional retry.
func TestReconcileWaitsAfterSecondMergeGroupInterruption(t *testing.T) {
	f, h := mergeGroupFixFixture(t, config.RoleImplementer)
	head := f.state().PR.Head.SHA
	attempts := len(f.ledger())
	f.edit(func(st *githubtest.State) {
		interruptedWithSummary(st, "cancelled", dependentSummary)
	})
	group := f.state().MergeGroupRuns[0].HeadSHA

	f.must()
	records := f.document().PullRequests[70].Interruptions
	if st := f.state(); st.Enqueued != 0 || len(st.Others) != 1 || len(records) != 1 {
		t.Fatalf("first interruption = %+v, writes = %q", records, st.Writes)
	}
	cause := records[0].Cause
	ghIssue, ok := f.state().Find(cause)
	if !ok || !ghIssue.HasLabel(issue.LabelBug) {
		t.Fatalf("cause issue = %+v, want a bug", ghIssue)
	}
	for _, want := range []string{"PR #70", group, "[Checks](https://github.com/o/r/actions/runs/78/job/42) (cancelled)", "Failure annotations could not be read", issue.DoneWhenHeading} {
		if !strings.Contains(ghIssue.Body, want) {
			t.Errorf("cause issue lacks %q:\n%s", want, ghIssue.Body)
		}
	}

	f.reopenStore()
	f.must()
	if st := f.state(); st.Enqueued != 1 || !st.Queued || st.MergeGroupReads != 1 || len(st.Others) != 1 ||
		len(f.document().PullRequests[70].Interruptions) != 1 || st.PR.Head.SHA != head {
		t.Fatalf("first retry read %d groups and made these writes: %q", st.MergeGroupReads, st.Writes)
	}
	f.edit(secondInterruption)
	f.reopenStore()
	f.must()
	records = f.document().PullRequests[70].Interruptions
	if len(records) != 2 || records[1].Head != head || records[1].Group != group || records[1].Cause != cause ||
		records[1].Added.Equal(records[0].Added) {
		t.Fatalf("second interruption = %+v, want a fresh entry for the same head, group and cause", records)
	}
	f.edit(func(st *githubtest.State) { st.BehindHeads = map[string]int{group: 1} })
	f.reopenStore()
	f.must()
	if got := f.s.statuses.issues[7]; got.Action != "wait" || !strings.Contains(got.Reason, fmt.Sprintf("#%d", cause)) {
		t.Errorf("status = %+v, want wait on cause #%d", got, cause)
	}
	if st := f.state(); st.Enqueued != 1 || st.MergeGroupReads != 2 || len(st.Others) != 1 || len(st.Edges[7]) != 0 {
		t.Fatalf("waiting read %d groups and made these writes: %q", st.MergeGroupReads, st.Writes)
	}
	causeWork := observe.Observation{Facts: decide.Facts{Snapshot: issue.Snapshot{Issue: ghIssue}}}
	f.s.noteLane(&causeWork)
	if causeWork.Place.OpenPRs != 0 || f.entry(7).InLane {
		t.Error("the waiting pull request still counts against the merge lane or the open-PR limit")
	}
	waiting, err := f.s.reader.Read(context.Background(), 7)
	if err != nil {
		t.Fatal(err)
	}
	waiting.Asked = true
	if got := deriveUnder(f.s, waiting, f.s.config().Limits); got.Kind != decide.ActImplement {
		t.Errorf("next step with a maintainer change request = %+v, want an implementer fix", got)
	}

	f.edit(func(st *githubtest.State) { st.Update(cause, func(i *github.Issue) { i.State = "closed" }) })
	f.must()
	f.must()
	f.s.inflight.Wait()
	if st := f.state(); st.Enqueued != 2 || !st.Queued || st.PR.Head.SHA != head || len(st.Others) != 1 {
		t.Errorf("settled cause writes = %q, want a single retry of the unchanged head", st.Writes)
	}
	if h.calls != 0 || len(f.ledger()) != attempts {
		t.Errorf("harness calls = %d, ledger = %+v, want no new model attempt", h.calls, f.ledger())
	}
}

// A raw-text cap misses expansion during rendering and filing. Cutting the
// section or spending its space in job order drops evidence from the last jobs.
func TestReconcileRetriesMergeGroupWithOversizedAnnotations(t *testing.T) {
	f := newFixture(t)
	f.s.config().Merge.Queue = true
	head := f.approvedPR(write(t, "change.md"))
	jobs := make([]github.Job, 9)
	f.edit(func(st *githubtest.State) {
		removedWithMergeGroup(st, "cancelled")
		st.Annotations = make(map[int64][]string)
		for i := range jobs {
			id := int64(42 + i)
			jobs[i] = github.Job{
				ID: id, Name: fmt.Sprintf("Checks %d", id), Status: "completed", Conclusion: "cancelled",
				URL: fmt.Sprintf("https://github.com/o/r/actions/runs/78/job/%d", id),
			}
			// The overlapping references expand again when the draft is filed.
			line := fmt.Sprintf("Job %d annotation: %s", id, strings.Repeat("@name a/b#1/c#1 ", 5))
			st.Annotations[id] = []string{" " + strings.TrimSuffix(strings.Repeat(line+"\n", 80), "\n")}
		}
		st.MergeGroupRuns[0].Jobs = jobs
	})

	f.must()
	st := f.state()
	records := f.document().PullRequests[70].Interruptions
	if st.Enqueued != 0 || len(st.Others) != 1 || len(records) != 1 || records[0].Head != head {
		t.Fatalf("first pass recorded %+v, with %d cause issues and %d enqueues", records, len(st.Others), st.Enqueued)
	}
	cause, ok := st.Others[records[0].Cause]
	if !ok {
		t.Fatalf("interruption names missing cause issue #%d", records[0].Cause)
	}
	ghIssue := cause.Issue
	if len(ghIssue.Body) > issue.MaxCommentBody {
		t.Errorf("posted cause body is %d bytes, want at most %d", len(ghIssue.Body), issue.MaxCommentBody)
	}
	for _, job := range jobs {
		if link := fmt.Sprintf("[%s](%s) (%s)", job.Name, job.URL, job.Conclusion); !strings.Contains(ghIssue.Body, link) {
			t.Errorf("cause issue lacks %q", link)
		}
	}
	for _, job := range []github.Job{jobs[0], jobs[len(jobs)-1]} {
		if want := fmt.Sprintf("Job %d annotation:", job.ID); !strings.Contains(ghIssue.Body, want) {
			t.Errorf("cause issue lacks %q", want)
		}
	}
	if !issue.HasDoneWhen(ghIssue.Body) {
		t.Error("cause issue lacks a visible Done-when section")
	}
	if origin, err := issue.OriginOf(ghIssue, f.s.id.trusts); err != nil || origin == nil || !strings.HasPrefix(origin.Key, mergeInterruptionKey) {
		t.Errorf("cause issue origin = %+v, error = %v", origin, err)
	}

	f.must()
	st = f.state()
	if st.Enqueued != 1 || !st.Queued || st.PR.Head.SHA != head || len(st.Others) != 1 {
		t.Errorf("retry writes = %q, want one enqueue of the approved head and one cause issue", st.Writes)
	}
}

// A lost response to filing must reuse the exact issue even if it closed.
// Also reject treating timed_out as a real failure or skipping approval
// checks for a retry of a change to Kindling.
func TestReconcileRecordsTimedOutMergeGroupBeforeRequestingApproval(t *testing.T) {
	f := newFixture(t)
	f.s.config().Merge.Queue = true
	f.approvedPR(write(t, "kindling/README.md"))
	f.edit(func(st *githubtest.State) {
		removedWithMergeGroup(st, "timed_out")
		st.FailOn, st.Lost = "POST issues", true
		st.Annotations = map[int64][]string{42: {"The job has exceeded the maximum execution time"}}
	})
	if err := f.reconcile(); err == nil {
		t.Fatal("issue creation response should have been lost")
	}
	st := f.state()
	if len(st.Others) != 1 || len(f.document().PullRequests[70].Interruptions) != 0 {
		t.Fatalf("lost response writes = %q, want one issue and no record yet", st.Writes)
	}
	var cause int
	for n, item := range st.Others {
		cause = n
		if !strings.Contains(item.Issue.Body, "exceeded the maximum execution time") {
			t.Errorf("cause lacks the annotation:\n%s", item.Issue.Body)
		}
	}
	f.edit(func(st *githubtest.State) { st.Update(cause, func(i *github.Issue) { i.State = "closed" }) })
	f.must()
	requireNext(t, f, decide.ActAskMerge)
	records := f.document().PullRequests[70].Interruptions
	if st := f.state(); st.Enqueued != 0 || len(st.Others) != 1 || len(records) != 1 || records[0].Cause != cause {
		t.Errorf("retry of filing = %+v, writes = %q", records, st.Writes)
	}
}

func TestReconcileFixesRepeatInterruptionOfCausePullRequest(t *testing.T) {
	f, h := mergeGroupFixFixture(t, config.RoleImplementer)
	marker, err := issue.EncodeMarker(issue.KindOrigin, issue.Origin{Key: "merge-interrupted-de07d072-1"})
	if err != nil {
		t.Fatal(err)
	}
	f.edit(func(st *githubtest.State) {
		interruptedWithSummary(st, "cancelled", dependentSummary)
		st.Issue.User.Login = "me"
		st.Issue.Body += "\n\n" + marker
	})
	f.must()
	f.must()
	records := f.document().PullRequests[70].Interruptions
	if st := f.state(); st.Enqueued != 1 || len(records) != 1 || records[0].Cause != st.Issue.Number {
		t.Fatalf("writes = %q, records = %+v, want one retry of the cause's own PR", st.Writes, records)
	}
	f.edit(func(st *githubtest.State) {
		secondInterruption(st)
		st.MergeGroupRuns[1].Jobs = st.MergeGroupRuns[1].Jobs[:1]
	})
	f.must()
	f.s.inflight.Wait()
	if st := f.state(); st.Enqueued != 1 || st.Queued || h.calls != 1 {
		t.Fatalf("repeat writes = %q, harness calls = %d, want one fix", st.Writes, h.calls)
	}
	if brief := h.readBrief(t, 1); !strings.Contains(brief, "Interrupted jobs") || !strings.Contains(brief, "Checks") {
		t.Errorf("brief omits interruption evidence:\n%s", brief)
	}
}

// When the recorded cause changes to the issue being worked, waiting would
// block the fix that can close that issue. The author still needs the evidence
// from the recorded group after a restart, even if the base has advanced.
func TestReconcileFixesRecordedRepeatInterruptionOfOwnIssue(t *testing.T) {
	f, h := mergeGroupFixFixture(t, config.RoleImplementer)
	ownMarker, err := issue.EncodeMarker(issue.KindOrigin, issue.Origin{Key: "merge-interrupted-de07d072-1"})
	if err != nil {
		t.Fatal(err)
	}
	otherMarker, err := issue.EncodeMarker(issue.KindOrigin, issue.Origin{Key: "merge-interrupted-de07d072-42"})
	if err != nil {
		t.Fatal(err)
	}
	const otherCause = 8
	f.add(github.Issue{Number: otherCause, Body: otherMarker})
	f.edit(func(st *githubtest.State) {
		interruptedWithSummary(st, "cancelled", dependentSummary)
		st.Issue.User.Login = "me"
		st.Issue.Body += "\n\n" + ownMarker
	})
	f.must()
	f.must()
	records := f.document().PullRequests[70].Interruptions
	if st := f.state(); st.Enqueued != 1 || !st.Queued || len(records) != 1 || records[0].Cause != otherCause {
		t.Fatalf("writes = %q, records = %+v, want one retry after recording cause #%d", st.Writes, records, otherCause)
	}

	f.edit(func(st *githubtest.State) {
		secondInterruption(st)
		st.MergeGroupRuns[1].Jobs = st.MergeGroupRuns[1].Jobs[:1]
	})
	f.must()
	records = f.document().PullRequests[70].Interruptions
	if len(records) != 2 || records[1].Cause != 7 {
		t.Fatalf("records = %+v, want a repeat with cause #7", records)
	}

	f.edit(func(st *githubtest.State) { st.BehindHeads = map[string]int{records[1].Group: 1} })
	f.reopenStore()
	f.must()
	f.s.inflight.Wait()
	if st := f.state(); st.Enqueued != 1 || st.Queued || h.calls != 1 {
		t.Fatalf("repeat writes = %q, harness calls = %d, want one fix without another enqueue", st.Writes, h.calls)
	}
	if brief := h.readBrief(t, 1); !strings.Contains(brief, "Interrupted jobs") || !strings.Contains(brief, "Checks") {
		t.Errorf("brief omits interruption evidence:\n%s", brief)
	}
}

func TestReconcileRetriesMergeGroupWorkflowRead(t *testing.T) {
	f := newFixture(t)
	f.s.config().Merge.Queue = true
	f.approvedPR(write(t, "change.md"))
	f.edit(func(st *githubtest.State) {
		interruptedWithSummary(st, "cancelled", dependentSummary)
		st.FailOn = "GET contents/.github/workflows/ci.yml"
	})
	if err := f.reconcile(); err == nil {
		t.Fatal("transient workflow read failure should retry the pass")
	}
	f.must()
	requireNext(t, f, decide.ActQueue)
}

// A needs path and a summary command cannot excuse steps that also run their
// own validation or run the summary under different conditions.
func TestReconcileFixesUnknownMergeGroupFailures(t *testing.T) {
	for _, tt := range []struct {
		name, workflow string
	}{
		{"workflow not found", ""},
		{"invalid workflow", "jobs: ["},
		{"ambiguous name", strings.Replace(dependentSummary, summaryStep, summaryStep+"  other:\n    name: CI\n", 1)},
		{"expression name", strings.Replace(dependentSummary, "name: CI", "name: ${{ inputs.summary }}", 1)},
		{"no needs path", strings.Replace(dependentSummary, "needs: [middle]", "needs: []", 1)},
		{"alias names an unrelated job", strings.Replace(dependentSummary, `  middle:
    needs: checks
  result:
    name: CI
    needs: [middle]
`, `  other: {}
  middle:
    needs: &checks other
  result:
    name: CI
    needs: *checks
`, 1)},
		{"uses step", strings.Replace(dependentSummary, summaryStep, "    steps:\n      - uses: actions/checkout@v7\n", 1)},
		{"reusable workflow", strings.Replace(dependentSummary, "    runs-on: ubuntu-24.04\n"+summaryStep, "    uses: ./.github/workflows/other.yml\n", 1)},
		{"independent shell check", strings.Replace(dependentSummary, summaryStep, `    steps:
      - run: |
          git init
          git fetch "${{ github.server_url }}/${{ github.repository }}.git" "$GITHUB_SHA"
          git checkout FETCH_HEAD
          ./scripts/check
`, 1)},
		{"second step", strings.Replace(dependentSummary, summaryStep, summaryStep+"      - run: ./scripts/check\n", 1)},
		{"extra command", strings.Replace(dependentSummary, summaryRun, summaryRun+"; ./scripts/check", 1)},
		{"checks need outputs", strings.Replace(dependentSummary, summaryRun, `jq -e '.middle.outputs.checked == "true"' <<<"$NEEDS"`, 1)},
		{"step shell", strings.Replace(dependentSummary, "        run:", "        shell: bash {0}\n        run:", 1)},
		{"workflow default shell", strings.Replace(dependentSummary, "jobs:", "defaults:\n  run:\n    shell: bash {0}\njobs:", 1)},
		{"job environment", strings.Replace(dependentSummary, summaryStep, "    env: {EXTRA: value}\n"+summaryStep, 1)},
		{"different needs value", strings.Replace(dependentSummary, summaryNeeds, "'{}'", 1)},
		{"extra step environment", strings.Replace(dependentSummary, "          NEEDS:", "          EXTRA: value\n          NEEDS:", 1)},
		{"no steps", strings.Replace(dependentSummary, summaryStep, "", 1)},
		{"unreadable steps", strings.Replace(dependentSummary, summaryStep, "    steps: {run: hello}\n", 1)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f, h := mergeGroupFixFixture(t, config.RoleImplementer)
			f.edit(func(st *githubtest.State) { interruptedWithSummary(st, "cancelled", tt.workflow) })
			f.must()
			f.s.inflight.Wait()

			if st := f.state(); st.Enqueued != 0 || len(st.Others) != 0 || h.calls != 1 {
				t.Fatalf("writes = %q, harness calls = %d, want one fix", st.Writes, h.calls)
			}
			brief := h.readBrief(t, 1)
			for _, want := range []string{"CI: failure", "(cancelled)", "Failure annotations could not be read"} {
				if !strings.Contains(brief, want) {
					t.Errorf("brief lacks %q:\n%s", want, brief)
				}
			}
		})
	}
}

// Keep the real workflow as evidence that the recognised form is usable.
func TestReconcileRecordsInterruptionWithRepositoryCISummary(t *testing.T) {
	workflow, err := os.ReadFile("../../../.github/workflows/ci.yml")
	if err != nil {
		t.Fatal(err)
	}
	f, h := mergeGroupFixFixture(t, config.RoleImplementer)
	attempts := len(f.ledger())
	f.edit(func(st *githubtest.State) { interruptedWithSummary(st, "cancelled", string(workflow)) })
	f.must()
	f.s.inflight.Wait()

	records := f.document().PullRequests[70].Interruptions
	if len(records) != 1 || h.calls != 0 || len(f.ledger()) != attempts {
		t.Fatalf("records = %+v, harness calls = %d, want one interruption and no model attempt. The result job and the recognised command must change together", records, h.calls)
	}
}

const (
	summaryRun   = `jq -e 'all(.[]; .result == "success")' <<<"$NEEDS"`
	summaryNeeds = `${{ toJSON(needs) }}`
	summaryStep  = `    steps:
      - env:
          NEEDS: ` + summaryNeeds + `
        run: ` + summaryRun + `
`
)

const dependentSummary = `jobs:
  checks:
    name: Checks
  middle:
    needs: checks
  result:
    name: CI
    needs: [middle]
    if: always()
    runs-on: ubuntu-24.04
` + summaryStep

func interruptedWithSummary(st *githubtest.State, conclusion, workflow string) {
	removedWithMergeGroup(st, conclusion)
	run := &st.MergeGroupRuns[0]
	const path = ".github/workflows/ci.yml"
	run.Path = path + "@refs/heads/main"
	run.Jobs[0].Name = "Checks"
	run.Jobs[0].URL = "https://github.com/o/r/actions/runs/78/job/42"
	run.Jobs = append(run.Jobs, github.Job{ID: 43, Name: "CI", Status: "completed", Conclusion: "failure"})
	if workflow != "" {
		st.Workflows = map[string]map[string]string{run.HeadSHA: {path: workflow}}
	}
}

func secondInterruption(st *githubtest.State) {
	st.Queued = false
	run := st.MergeGroupRuns[0]
	run.ID++
	run.CreatedAt = st.QueueAdded.Add(time.Minute)
	run.Jobs = append([]github.Job(nil), run.Jobs...)
	for i := range run.Jobs {
		run.Jobs[i].ID += 10
	}
	st.MergeGroupRuns = append(st.MergeGroupRuns, run)
}

// A first-page-only read mistakes the independent failure for an interrupted
// group. Both jobs must reach the right role's brief even if head CI passed.
func TestReconcileFixesMergeGroupFailureWithEvidence(t *testing.T) {
	for _, role := range []string{config.RoleImplementer, config.RoleFixer} {
		t.Run(role, func(t *testing.T) {
			f, h := mergeGroupFixFixture(t, role)
			f.edit(func(st *githubtest.State) {
				interruptedWithSummary(st, "timed_out", dependentSummary+"  integration:\n    name: Group integration\n")
				for i := range 100 {
					st.MergeGroupRuns[0].Jobs = append(st.MergeGroupRuns[0].Jobs, github.Job{
						ID: int64(100 + i), Name: fmt.Sprintf("Successful matrix job %d", i), Status: "completed", Conclusion: "success",
					})
				}
				st.MergeGroupRuns[0].Jobs = append(st.MergeGroupRuns[0].Jobs,
					github.Job{ID: 44, Name: "Group integration", Status: "completed", Conclusion: "failure"})
				st.Behind = 1
				st.BehindHeads = map[string]int{st.MergeGroupRuns[0].HeadSHA: 0}
				st.MainLog = "integration mismatch"
				st.Annotations = map[int64][]string{42: {"the checks reached their time limit"}}
			})

			f.must()
			f.s.inflight.Wait()

			if st := f.state(); st.Enqueued != 0 || githubtest.MergeRequested(st) {
				t.Errorf("writes = %q, want a fix attempt", st.Writes)
			}
			if h.calls != 1 {
				t.Fatalf("harness calls = %d, want one fix", h.calls)
			}
			if a := f.document().Ledger.Last(); a == nil || a.Role != role || a.Outcome != ledger.OutcomeDone {
				t.Errorf("last attempt = %+v, want done %s fix", a, role)
			}
			brief := h.readBrief(t, 1)
			for _, want := range []string{"Group integration: failure", "CI: failure", "integration mismatch", "jobs ran in the merge queue", "pull requests queued ahead of it", "[Checks](https://github.com/o/r/actions/runs/78/job/42) (timed_out)", "the checks reached their time limit"} {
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
			f.edit(func(st *githubtest.State) {
				removedWithMergeGroup(st, "failure")
				st.BehindHeads = map[string]int{st.MergeGroupRuns[0].HeadSHA: 1}
			})
			attempts := len(f.ledger())

			f.must()
			f.s.inflight.Wait()
			f.must()
			f.s.inflight.Wait()

			if st := f.state(); st.Enqueued != 1 || !st.Queued {
				t.Fatalf("writes = %q, want one requeue", st.Writes)
			}
			if h.calls != 0 || len(f.ledger()) != attempts {
				t.Fatalf("harness calls = %d, ledger = %+v, want no new attempt", h.calls, f.ledger())
			}

			f.edit(func(st *githubtest.State) {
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
			f.s.inflight.Wait()

			if st := f.state(); st.Enqueued != 1 || st.Queued {
				t.Errorf("writes = %q, want no second requeue", st.Writes)
			}
			if h.calls != 1 || len(f.ledger()) != attempts+1 {
				t.Fatalf("harness calls = %d, ledger = %+v, want one fix attempt", h.calls, f.ledger())
			}
			if a := f.document().Ledger.Last(); a == nil || a.Role != role || a.Outcome != ledger.OutcomeDone {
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
	f.s.setSlots(1)
	f.s.config().Merge.Queue = true
	f.approvedPR(write(t, "change.md"))
	return f, h
}

func removedWithMergeGroup(st *githubtest.State, conclusion string) {
	st.MergeQueueOn = true
	st.HeadDate = time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	st.QueueAdded = st.HeadDate.Add(time.Minute)
	st.MergeGroupRuns = []githubtest.MergeGroupRun{{
		ID: 78, WorkflowID: 8, HeadBranch: "gh-readonly-queue/main/pr-70-0123abcd",
		HeadSHA:   "abcdef012345abcdef012345abcdef012345abcd",
		CreatedAt: st.QueueAdded.Add(time.Minute), Conclusion: conclusion,
		Jobs: []github.Job{{ID: 42, Name: "Group integration", Status: "completed", Conclusion: conclusion}},
	}}
}
