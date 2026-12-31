package merge

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
	"github.com/katl-dev/orchestrator/queue"
)

const (
	issue = 7
	prNum = 24
	headA = "reviewed-a"
)

var errLostResponse = errors.New("response lost")

type fakeRepo struct {
	pr        queue.PullRequest
	settings  queue.Settings
	enqueues  []string
	merges    []queue.Text
	mergeHead string
	behind    int
	checkErr  error
	baseErr   error
	onEnqueue func() error
	onMerge   func() error
}

func (g *fakeRepo) MergeSnapshot(context.Context, int) (queue.PullRequest, queue.Settings, error) {
	return g.pr, g.settings, nil
}

func (g *fakeRepo) Enqueue(_ context.Context, id, head string) error {
	g.enqueues = append(g.enqueues, id+"/"+head)
	g.pr.InQueue = true
	if g.onEnqueue != nil {
		return g.onEnqueue()
	}
	return nil
}

func (g *fakeRepo) SquashMerge(_ context.Context, number int, head, title, body string) error {
	g.mergeHead = head
	g.merges = append(g.merges, queue.Text{PR: number, Title: title, Body: body})
	g.pr.Merged = true
	if g.onMerge != nil {
		return g.onMerge()
	}
	return nil
}

func (g *fakeRepo) Compare(_ context.Context, base, head string) (int, string, error) {
	if base != "main" || (head != headA && head != "group-commit") {
		return 0, "", errors.New("compared the wrong commits")
	}
	return g.behind, "group-base", g.baseErr
}

func (g *fakeRepo) MergeCheckRuns(_ context.Context, commit string) ([]github.MergeCheckRun, error) {
	if commit != "group-commit" {
		return nil, errors.New("looked up checks for the wrong commit")
	}
	return []github.MergeCheckRun{
		{Name: "CI", URL: "https://example.com/ci", Conclusion: "failure"},
		{Name: "VM", URL: "https://example.com/vm", Conclusion: "timed_out"},
		{Name: "Image", URL: "https://example.com/image", Conclusion: "cancelled"},
		{Name: "Build", Conclusion: "success"},
	}, g.checkErr
}

func openStore(t *testing.T) *controlplane.Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), "seter.db")
	if _, err := controlplane.Init(t.Context(), path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	if _, err := store.Write(t.Context(), controlplane.IssueKey(issue), controlplane.Change{
		Phase: string(workitem.ReadyToMerge),
		Data:  json.RawMessage(`{"issue":7}`),
		Cause: "ready",
	}); err != nil {
		t.Fatal(err)
	}
	return store
}

func ready(context.Context, controlplane.Key) (int, string, error) { return prNum, headA, nil }

func fixture(t *testing.T, recordText bool) (reconciler, *fakeRepo) {
	t.Helper()
	store := openStore(t)
	if recordText {
		if err := workitem.RecordPullRequestText(t.Context(), store, issue, prNum, "Title", ""); err != nil {
			t.Fatal(err)
		}
	}
	g := &fakeRepo{
		pr:       queue.PullRequest{ID: "PR-node", State: "OPEN", Base: "main", Head: headA, Title: "Title"},
		settings: queue.Settings{TargetBranch: "main", HasQueue: true, MergeMethod: "SQUASH", SquashTitle: "PR_TITLE", SquashMessage: "PR_BODY"},
	}
	return reconciler{store: store, repo: g, ready: ready}, g
}

func pass(t *testing.T, r reconciler) {
	t.Helper()
	if _, err := r.reconcile(t.Context(), controlplane.IssueKey(issue)); err != nil {
		t.Fatal(err)
	}
}

func mergeRecord(t *testing.T, store *controlplane.Store, phase string) workitem.MergeRecord {
	t.Helper()
	record, row, err := workitem.LoadMerge(t.Context(), store, controlplane.IssueKey(issue))
	if err != nil || row.Phase != phase {
		t.Fatalf("merge phase %q, want %q, error %v", row.Phase, phase, err)
	}
	return record
}

func assertNoAttempts(t *testing.T, store *controlplane.Store) {
	t.Helper()
	attempts, err := store.List(t.Context(), controlplane.Attempt)
	if err != nil || len(attempts) != 0 {
		t.Fatalf("attempts = %v, error %v", attempts, err)
	}
}

// Rejects repeating a landed enqueue, checking readiness before settling an
// intent, and treating a removal before the re-read as an enqueue failure.
func TestEnqueueRecoversLostResponse(t *testing.T) {
	for _, outcome := range []string{workitem.MergeQueued, workitem.MergeRemoved} {
		t.Run(outcome, func(t *testing.T) {
			r, gh := fixture(t, true)
			gh.pr.LastRemoval = queue.RemovalEvent{ID: "old", Reason: "manual"}
			key := controlplane.IssueKey(issue)
			gh.onEnqueue = func() error {
				if outcome == workitem.MergeRemoved {
					gh.pr.InQueue = false
					gh.pr.LastRemoval = queue.RemovalEvent{ID: "new", Reason: "manual"}
					return errLostResponse
				}
				// The observation immediately after the write fails as well.
				return errLostResponse
			}
			if outcome == workitem.MergeQueued {
				failing := &lostReadRepo{fakeRepo: gh}
				r.repo = failing
				gh.onEnqueue = func() error { failing.fail = true; return errLostResponse }
				if _, err := r.reconcile(t.Context(), key); !errors.Is(err, errLostResponse) {
					t.Fatalf("lost response = %v", err)
				}
				mergeRecord(t, r.store, workitem.MergeEnqueueing)
				row, err := r.store.Get(t.Context(), key)
				if err != nil {
					t.Fatal(err)
				}
				if _, err := r.store.Write(t.Context(), key, controlplane.Change{
					ExpectedRevision: row.Revision,
					Phase:            string(workitem.WaitMaintainer),
					Data:             row.Data,
					Cause:            "item held",
				}); err != nil {
					t.Fatal(err)
				}
				r.ready = func(context.Context, controlplane.Key) (int, string, error) {
					t.Fatal("asked readiness before resolving the entry")
					return 0, "", nil
				}
			}
			for range 3 {
				pass(t, r)
			}
			record := mergeRecord(t, r.store, outcome)
			if !slices.Equal(gh.enqueues, []string{"PR-node/" + headA}) || record.Baseline != "old" {
				t.Fatalf("enqueues = %v, baseline = %q", gh.enqueues, record.Baseline)
			}
			if outcome == workitem.MergeRemoved && (len(record.Removals) != 1 || record.Removals[0].ID != "new") {
				t.Fatalf("removals = %+v", record.Removals)
			}
			assertNoAttempts(t, r.store)
		})
	}
}

type lostReadRepo struct {
	*fakeRepo
	fail bool
}

func (g *lostReadRepo) MergeSnapshot(ctx context.Context, number int) (queue.PullRequest, queue.Settings, error) {
	if g.fail {
		g.fail = false
		return queue.PullRequest{}, queue.Settings{}, errLostResponse
	}
	return g.fakeRepo.MergeSnapshot(ctx, number)
}

// Rejects checkpointing incomplete evidence, treating a historical event as
// new, or assigning a removal to the current PR head instead of its entry.
func TestRemovalRequiresCompleteEvidence(t *testing.T) {
	r, gh := fixture(t, true)
	gh.pr.LastRemoval = queue.RemovalEvent{ID: "baseline", Reason: "manual"}
	pass(t, r)
	gh.pr.InQueue = false
	pass(t, r)
	mergeRecord(t, r.store, workitem.MergeQueued)

	gh.pr.LastRemoval = queue.RemovalEvent{ID: "merged-event", Reason: "merged"}
	pass(t, r)
	mergeRecord(t, r.store, workitem.MergeQueued)

	event := queue.RemovalEvent{ID: "another-id", Reason: "failed_checks", Group: "group-commit", ActorID: 50, ActorLogin: "operator"}
	gh.pr.LastRemoval = event
	gh.pr.Head = "another-head"
	for _, fail := range []*error{&gh.checkErr, &gh.baseErr} {
		*fail = errLostResponse
		if _, err := r.reconcile(t.Context(), controlplane.IssueKey(issue)); !errors.Is(err, errLostResponse) {
			t.Fatalf("failed evidence read = %v", err)
		}
		if got := mergeRecord(t, r.store, workitem.MergeQueued); len(got.Removals) != 0 {
			t.Fatalf("partial removal written: %+v", got)
		}
		*fail = nil
	}
	for range 3 {
		pass(t, r)
	}
	record := mergeRecord(t, r.store, workitem.MergeRemoved)
	if len(record.Removals) != 1 {
		t.Fatalf("removals = %+v", record.Removals)
	}
	removal := record.Removals[0]
	if removal.RemovalEvent != event || removal.Head != headA || removal.PR != prNum || removal.Base != "group-base" ||
		len(removal.Checks) != 3 || removal.Checks[0].Name != "CI" || removal.Checks[0].URL != "https://example.com/ci" {
		t.Fatalf("removal = %+v", removal)
	}
	written, err := r.store.StepRecorded(t.Context(), controlplane.Key{Kind: controlplane.Merge, ID: "7"}, event.ID)
	if err != nil || !written {
		t.Fatalf("event checkpoint = %t, %v", written, err)
	}
}

// Rejects using stale readiness, unrelated PR text, or a head/base other than
// the one reviewed for the target branch.
func TestEnqueueGuards(t *testing.T) {
	for _, run := range []struct {
		name   string
		change func(*fakeRepo, *reconciler)
	}{
		{"missing text", func(*fakeRepo, *reconciler) {}},
		{"title drift", func(g *fakeRepo, _ *reconciler) { g.pr.Title = "edited" }},
		{"body drift", func(g *fakeRepo, _ *reconciler) { g.pr.Body = "edited" }},
		{"draft", func(g *fakeRepo, _ *reconciler) { g.pr.Draft = true }},
		{"closed", func(g *fakeRepo, _ *reconciler) { g.pr.State = "CLOSED" }},
		{"different base", func(g *fakeRepo, _ *reconciler) { g.pr.Base = "release" }},
		{"different head", func(g *fakeRepo, _ *reconciler) { g.pr.Head = "new-head" }},
		{
			"fresh readiness denies",
			func(_ *fakeRepo, r *reconciler) {
				r.ready = func(context.Context, controlplane.Key) (int, string, error) { return 0, "", nil }
			},
		},
	} {
		t.Run(run.name, func(t *testing.T) {
			r, gh := fixture(t, run.name != "missing text")
			run.change(gh, &r)
			pass(t, r)
			mergeRecord(t, r.store, "")
			if len(gh.enqueues) != 0 {
				t.Fatalf("enqueued %v", gh.enqueues)
			}
		})
	}
}

// Rejects squash-merging a behind head, relying on the repository's squash
// settings without a queue, or repeating a direct merge after a lost response.
func TestDirectMerge(t *testing.T) {
	r, gh := fixture(t, true)
	gh.settings = queue.Settings{TargetBranch: "main", SquashTitle: "COMMIT_OR_PR_TITLE"}
	gh.behind = 1
	pass(t, r)
	if len(gh.merges) != 0 {
		t.Fatal("merged a behind branch")
	}
	gh.behind = 0
	gh.onMerge = func() error { return errLostResponse }
	for range 3 {
		pass(t, r)
	}
	if gh.mergeHead != headA || !slices.Equal(gh.merges, []queue.Text{{PR: prNum, Title: "Title", Body: ""}}) || len(gh.enqueues) != 0 {
		t.Fatalf("merged %v at %q, enqueued %v", gh.merges, gh.mergeHead, gh.enqueues)
	}
	mergeRecord(t, r.store, workitem.MergeMerged)
	assertNoAttempts(t, r.store)
}

// Rejects losing the first ready timestamp or the merge when the WorkItem
// observes completion before the controller can checkpoint the squash.
func TestDirectMergeMeasuresSurviveLostResponse(t *testing.T) {
	r, gh := fixture(t, true)
	ctx := t.Context()
	key := controlplane.IssueKey(issue)
	gh.settings = queue.Settings{TargetBranch: "main"}
	gh.behind = 1
	pass(t, r)
	readySince := mergeRecord(t, r.store, "").ReadySince
	events, err := r.store.Events(ctx, key)
	if err != nil || len(events) == 0 || !readySince.Equal(events[0].RecordedAt) {
		t.Fatalf("ready since = %v, WorkItem events = %+v, error = %v", readySince, events, err)
	}
	failing := &lostReadRepo{fakeRepo: gh}
	r.repo = failing
	gh.behind = 0
	gh.onMerge = func() error { failing.fail = true; return errLostResponse }
	if _, err := r.reconcile(ctx, key); !errors.Is(err, errLostResponse) {
		t.Fatalf("lost squash response = %v", err)
	}
	row, err := r.store.Get(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.store.Write(ctx, key, controlplane.Change{
		ExpectedRevision: row.Revision,
		Phase:            string(workitem.Done),
		Data:             row.Data,
		Cause:            "merged PR observed",
	}); err != nil {
		t.Fatal(err)
	}
	restarted := reconciler{store: r.store, repo: gh, ready: ready}
	pass(t, restarted)
	pass(t, restarted)
	merged := mergeRecord(t, r.store, workitem.MergeMerged)
	if !merged.ReadySince.Equal(readySince) || !merged.Merged.After(readySince) || len(gh.merges) != 1 {
		t.Fatalf("record = %+v, squash writes = %d", merged, len(gh.merges))
	}
}

// Replaying a publication should leave its WorkItem revision alone, and
// identical text on a different PR does not validate this PR.
func TestRecordedTextBelongsToItsPR(t *testing.T) {
	r, gh := fixture(t, false)
	key := controlplane.IssueKey(issue)
	record := func() int64 {
		t.Helper()
		if err := workitem.RecordPullRequestText(t.Context(), r.store, issue, prNum+1, gh.pr.Title, gh.pr.Body); err != nil {
			t.Fatal(err)
		}
		row, err := r.store.Get(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		return row.Revision
	}
	if first, second := record(), record(); first != second {
		t.Fatalf("text replay advanced revision from %d to %d", first, second)
	}
	pass(t, r)
	if len(gh.enqueues) != 0 {
		t.Fatalf("enqueued %v with another PR's validated text", gh.enqueues)
	}
}

// Detect a preexisting entry without issuing another enqueue.
func TestAlreadyQueuedHeadIsObserved(t *testing.T) {
	r, gh := fixture(t, true)
	gh.pr.InQueue = true
	for range 3 {
		pass(t, r)
	}
	if len(gh.enqueues) != 0 {
		t.Fatalf("enqueued an existing entry: %v", gh.enqueues)
	}
	mergeRecord(t, r.store, workitem.MergeQueued)
}
