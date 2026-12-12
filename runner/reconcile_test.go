package runner

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/measures"
)

// A release mark and a result acknowledgement each leave the tree held on
// their own. Until both arrive, an idle item's uncommitted files must survive.
func TestDiskReconcileRequiresReleaseAndAcknowledgement(t *testing.T) {
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t)))
	for _, releaseFirst := range []bool{true, false} {
		item, id := "1", "released-first"
		if !releaseFirst {
			item, id = "2", "acknowledged-first"
		}
		lease := testLease(id, testRepo(t).main)
		lease.WorkItem = item
		receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
		waitForAttempts(t, r)
		uploadOnce(t, r)
		if result := onlyReport(t, r).GetResult(); result.GetOutcome() != string(measures.OutcomeDone) {
			t.Fatalf("attempt %s result = %v, want done", id, result)
		}

		uncommitted := filepath.Join(r.layout.worktree(item), "uncommitted")
		writeTestFile(t, uncommitted, "keep me")
		release := &apiv1.SyncResponse{Released: []string{item}}
		ack := &apiv1.SyncResponse{Acknowledged: []string{id}}
		first, second := release, ack
		if !releaseFirst {
			first, second = ack, release
		}
		receiveOnce(t, r, first)
		r.reconcileDisk(t.Context())
		if got, err := os.ReadFile(uncommitted); err != nil || string(got) != "keep me" {
			t.Fatalf("uncommitted file after first answer = %q, %v", got, err)
		}
		if marked, held := releasedMark(t, r, item); !held || marked != releaseFirst {
			t.Fatalf("work item after first answer: held=%v, marked=%v", held, marked)
		}

		receiveOnce(t, r, second)
		r.reconcileDisk(t.Context())
		assertRemovalAbsent(t, r.layout.workDir(item))
		if items := requestOnce(t, r).GetWorkItems(); len(items) != 0 {
			t.Fatalf("work items after release and acknowledgement = %v", items)
		}
		list, err := runGit(t.Context(), "--git-dir", r.layout.mirror(), "worktree", "list", "--porcelain")
		if err != nil || strings.Contains(list, r.layout.worktree(item)) {
			t.Fatalf("mirror worktree registrations = %q, %v", list, err)
		}
	}
}

// An in-place removal must allow sync to take in a new lease, while the
// preparation of that lease waits until it can safely recreate the tree.
func TestDiskReconcileQueuesLeaseDuringRemoval(t *testing.T) {
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t)))
	work, blocked := releasedDiskWorkItem(t, r)
	started, resume := make(chan struct{}), make(chan struct{})
	unblock := sync.OnceFunc(func() { close(resume) })
	r.layout.unlink = func(path string) error {
		if path == blocked {
			close(started)
			<-resume
		}
		return os.Remove(path)
	}

	passDone := make(chan struct{})
	go func() {
		defer close(passDone)
		r.reconcileDisk(t.Context())
	}()
	t.Cleanup(func() {
		unblock()
		waitFor(t, passDone)
		waitForAttempts(t, r)
	})
	waitFor(t, started)

	lease := testLease("reopened", testRepo(t).main)
	received := make(chan error, 1)
	go func() { received <- r.receive(t.Context(), &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}}) }()
	if err := waitFor(t, received); err != nil {
		t.Fatal(err)
	}
	r.mu.Lock()
	preparing := r.attempts[lease.GetAttemptId()].cancelPrepare != nil
	r.mu.Unlock()
	if preparing {
		t.Fatal("preparation started while the remover held the work item")
	}
	unblock()
	waitFor(t, passDone)
	assertReopenedWorktree(t, r, work, blocked, lease.GetAttemptId())
}

// A failed in-place removal cannot be left to the drain after the reopened
// attempt prepares. It has to be cleared even if the old path still exists.
func TestDiskReconcileClearsFailedRemovalBeforeReopen(t *testing.T) {
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", buildHarness(t)))
	work, blocked := releasedDiskWorkItem(t, r)
	r.layout.unlink = func(path string) error {
		if path == blocked {
			return errors.New("injected unlink failure")
		}
		return os.Remove(path)
	}
	r.reconcileDisk(t.Context())
	if !r.layout.removalPending(work) {
		t.Fatal("failed release left no in-place retry")
	}
	r.reconcileDisk(t.Context())
	if marked, held := releasedMark(t, r, "1"); !held || !marked {
		t.Fatalf("failed release changed work item: held=%v, marked=%v", held, marked)
	}
	earlyLease := testLease("still-blocked", testRepo(t).main)
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{earlyLease}})
	waitForAttempts(t, r)
	if got := onlyReport(t, r).GetResult().GetOutcome(); got != string(measures.OutcomeFailed) {
		t.Fatalf("preparing before removal succeeds = %q, want failed", got)
	}
	assertRemovalAbsent(t, r.layout.reportsDir("1", earlyLease.GetAttemptId()))
	receiveOnce(t, r, &apiv1.SyncResponse{Acknowledged: []string{earlyLease.GetAttemptId()}})
	makeRemovalDue(&r.layout, work)
	r.layout.unlink = nil

	lease := testLease("reopened", testRepo(t).main)
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	assertReopenedWorktree(t, r, work, blocked, lease.GetAttemptId())
}

func releasedDiskWorkItem(t *testing.T, r *Runner) (work, blocked string) {
	t.Helper()
	writeTestFile(t, filepath.Join(r.layout.root, "trash"), "force an in-place removal")
	lease := testLease("finished", testRepo(t).main)
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	waitForAttempts(t, r)
	uploadOnce(t, r)
	if result := onlyReport(t, r).GetResult(); result.GetOutcome() != string(measures.OutcomeDone) {
		t.Fatalf("first attempt result = %v, want done", result)
	}
	receiveOnce(t, r, &apiv1.SyncResponse{Acknowledged: []string{"finished"}, Released: []string{"1"}})
	work = r.layout.workDir("1")
	blocked = filepath.Join(work, "blocked")
	writeTestFile(t, blocked, "old tree")
	return work, blocked
}

func assertReopenedWorktree(t *testing.T, r *Runner, work, oldFile, attempt string) {
	t.Helper()
	waitForAttempts(t, r)
	uploadOnce(t, r)
	report := onlyReport(t, r)
	if report.GetAttemptId() != attempt || report.GetResult().GetOutcome() != string(measures.OutcomeDone) {
		t.Fatalf("reopened attempt report = %v, want done", report)
	}
	assertRemovalAbsent(t, oldFile)
	if r.layout.removalPending(work) {
		t.Fatal("reopened item still has an in-place retry")
	}
	receiveOnce(t, r, &apiv1.SyncResponse{Acknowledged: []string{attempt}})
	r.reconcileDisk(t.Context())
	r.layout.drain(t.Context())
	if released, held := releasedMark(t, r, "1"); released || !held {
		t.Fatalf("reopened item: released=%v, held=%v", released, held)
	}
	if !r.layout.linkedToMirror(t.Context(), r.layout.worktree("1")) {
		t.Fatal("reopened item's worktree is missing or detached from the mirror")
	}
}

// A second pass cannot count a released orphan again or invent a work row.
func TestDiskReconcileCountsOrphansOnce(t *testing.T) {
	r := removalTestRunner(t)
	paths := []string{
		r.layout.workDir("9"),
		filepath.Join(r.layout.workRoot(), "unknown"),
		filepath.Join(r.layout.reviewRoot(), "3-deadbeef"),
	}
	for _, path := range paths {
		writeTestFile(t, filepath.Join(path, "file"), "orphan")
	}
	for range 2 {
		r.reconcileDisk(t.Context())
		for _, path := range paths {
			assertRemovalAbsent(t, path)
		}
		req := requestOnce(t, r)
		if got := req.GetDiskOrphans(); got[workItemOwner] != 2 || got[reviewOwner] != 1 {
			t.Fatalf("disk orphans = %v, want two work items and one review", got)
		}
		if items := req.GetWorkItems(); len(items) != 0 {
			t.Fatalf("orphans acquired work items: %v", items)
		}
	}
}

// A read error cannot turn a directory with a record into an orphan.
func TestDiskReconcileKeepsWorkIfRecordsUnavailable(t *testing.T) {
	r := removalTestRunner(t)
	work := r.layout.workDir("9")
	if err := recordWorkItem(r.db, "9"); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(work, "file"), "leave me")
	if _, err := r.db.Exec("ALTER TABLE work_items RENAME TO unavailable"); err != nil {
		t.Fatal(err)
	}
	r.reconcileDisk(t.Context())
	if _, err := os.Stat(work); err != nil {
		t.Fatal(err)
	}
	if got := r.diskOrphans[workItemOwner]; got != 0 {
		t.Fatalf("disk orphans after a failed query = %d, want zero", got)
	}
}

// A cached realisation records another use just like a fresh realisation.
// Dropping either item alone cannot unroot the shared environment.
func TestDiskReconcileReleasesUnusedEnvironments(t *testing.T) {
	r, fake, repo := prepareFixture(t)
	r.layout.cacheRoot = t.TempDir()
	ctx := t.Context()
	for _, item := range []string{"1", "2"} {
		lease := testLease("attempt-"+item, repo.main)
		lease.WorkItem = item
		receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
		waitForAttempts(t, r)
		uploadOnce(t, r)
		if result := onlyReport(t, r).GetResult(); result.GetOutcome() != string(measures.OutcomeDone) {
			t.Fatalf("item %s attempt result = %v, want done", item, result)
		}
		receiveOnce(t, r, &apiv1.SyncResponse{Acknowledged: []string{lease.GetAttemptId()}})
	}
	if got := fake.count("print-dev-env"); got != 1 {
		t.Fatalf("Nix realisations for both items = %d, want one", got)
	}
	tree, err := r.commitTree(ctx, repo.main)
	if err != nil {
		t.Fatal(err)
	}
	profile := r.layout.envProfile(tree)
	generation := profile + "-1-link"
	if err := os.Symlink(fake.id, generation); err != nil {
		t.Fatal(err)
	}
	newest := strings.Repeat("f", len(tree))
	seedEnvironment(t, r, newest)
	active := strings.Repeat("a", len(tree))
	_, endRealisation, err := r.claimEnvironment(ctx, active)
	if err != nil {
		t.Fatal(err)
	}
	defer endRealisation()
	activeProfile := r.layout.envProfile(active)
	if err := os.Symlink(fake.id, activeProfile); err != nil {
		t.Fatal(err)
	}
	staging := filepath.Join(r.layout.envTemp(), ".src-live")
	if err := os.Symlink(fake.id, staging); err != nil {
		t.Fatal(err)
	}
	for _, item := range []string{"1", "2"} {
		receiveOnce(t, r, &apiv1.SyncResponse{Released: []string{item}})
		if item == "2" {
			// A cache alone is enough to retain the profile.
			writeTestFile(t, filepath.Join(r.layout.sharedCache(fake.id), "file"), "cache")
		}
		r.reconcileDisk(ctx)
		assertRemovalAbsent(t, r.layout.workDir(item))
		for _, path := range []string{profile, generation} {
			if _, err := os.Readlink(path); err != nil {
				t.Fatalf("release of item %s removed %s: %v", item, path, err)
			}
		}
	}
	if err := r.layout.remove(r.layout.sharedCache(fake.id)); err != nil {
		t.Fatal(err)
	}
	r.reconcileDisk(ctx)
	assertRemovalAbsent(t, profile)
	assertRemovalAbsent(t, generation)
	var id string
	if err := r.db.QueryRow("SELECT id FROM environments WHERE tree = ?", tree).Scan(&id); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("released environment row = %q, %v; want no row", id, err)
	}
	var uses int
	if err := r.db.QueryRow("SELECT COUNT(*) FROM environment_uses").Scan(&uses); err != nil || uses != 0 {
		t.Fatalf("released environment uses = %d, %v; want zero", uses, err)
	}
	for _, path := range []string{r.layout.envProfile(newest), activeProfile, staging} {
		if _, err := os.Readlink(path); err != nil {
			t.Errorf("environment reconciliation removed held link %s: %v", path, err)
		}
	}
	if got := requestOnce(t, r).GetDiskOrphans(); got[workItemOwner] != 0 || got[reviewOwner] != 0 {
		t.Fatalf("normal releases counted as orphans: %v", got)
	}
}

// A walk must report each live owner and leave pending in-place trees in
// trash. The additional gauges appear on sync only after a measurement.
func TestDiskReconcileMeasuresUsageByOwner(t *testing.T) {
	r := removalTestRunner(t)
	if req := requestOnce(t, r); len(req.GetDiskBytes()) != 1 {
		t.Fatalf("disk usage before measurement = %v, want only trash", req.GetDiskBytes())
	}
	for _, dir := range []string{r.layout.workDir("1"), r.layout.reviewRoot(), r.layout.cacheRoot, r.layout.root} {
		writeTestFile(t, filepath.Join(dir, "allocated"), strings.Repeat("x", 8192))
	}
	// Configured roots may be dedicated mounts.
	r.layout.mountinfo = func() (string, error) {
		return fmt.Sprintf("1 0 0:1 / %s rw\n2 0 0:2 / %s rw\n", r.layout.root, r.layout.cacheRoot), nil
	}
	r.measureDisk(t.Context())
	before := requestOnce(t, r).GetDiskBytes()
	for _, owner := range []string{workItemOwner, reviewOwner, "cache", "runner"} {
		if before[owner] < 8192 || before[owner]%512 != 0 {
			t.Errorf("disk usage for %s = %d, want allocated blocks", owner, before[owner])
		}
	}

	pending := r.layout.workDir("9")
	writeTestFile(t, filepath.Join(pending, "file"), strings.Repeat("x", 8192))
	info, err := os.Lstat(pending)
	if err != nil {
		t.Fatal(err)
	}
	r.layout.recordRemoval(pending, info, errors.New("injected removal failure"), nil)
	writeTestFile(t, filepath.Join(r.layout.root, "trash", "record", "file"), strings.Repeat("x", 8192))
	writeTestFile(t, filepath.Join(r.layout.cacheRoot, ".trash", "record", "file"), strings.Repeat("x", 8192))
	r.layout.measureTrash(t.Context())
	r.measureDisk(t.Context())
	after := requestOnce(t, r).GetDiskBytes()
	if after["trash"] < 3*8192 {
		t.Fatalf("trash usage = %d, want moved and in-place trees", after["trash"])
	}
	owners := []string{workItemOwner, reviewOwner, "cache", "runner"}
	// The extra entries may grow their parent directories by a block. None
	// of the three 8 KiB files belongs to a live owner.
	for _, owner := range owners {
		if after[owner]-before[owner] >= 8192 {
			t.Errorf("trash leaked into %s usage: before=%d, after=%d", owner, before[owner], after[owner])
		}
	}
}
