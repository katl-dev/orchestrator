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
	"github.com/katl-dev/orchestrator/sandboxlayout"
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

		writer, err := r.layout.ensureWorktree(t.Context(), item, lease.GetStartHead())
		if err != nil {
			t.Fatal(err)
		}
		uncommitted := filepath.Join(writer, "uncommitted")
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
		if err != nil || strings.Contains(list, writer) || strings.Contains(list, r.layout.leaseCheckout(lease)) {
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
	// Even a failed profile lookup cannot leave a report for the drain to delete.
	earlyLease.Profile = "missing/m/default"
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{earlyLease}})
	waitForAttempts(t, r)
	if result := onlyReport(t, r).GetResult(); result != nil {
		t.Fatalf("result before terminal event acknowledgement = %v", result)
	}
	uploadOnce(t, r)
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
	if !r.layout.linkedToMirror(t.Context(), r.layout.reviewCheckout("1", testRepo(t).main)) {
		t.Fatal("reopened item's review checkout is missing or detached from the mirror")
	}
}

// A second pass cannot count a released orphan again or invent a work row.
func TestDiskReconcileCountsOrphansOnce(t *testing.T) {
	r := removalTestRunner(t)
	paths := []string{
		r.layout.workDir("9"),
		filepath.Join(r.layout.workRoot(), "unknown"),
		filepath.Join(r.layout.reviewRoot(), "3-deadbeef"),
		r.layout.reviewCheckout("item-3", testRepo(t).main),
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
		if got := req.GetDiskOrphans(); got[workItemOwner] != 2 || got[reviewOwner] != 2 {
			t.Fatalf("disk orphans = %v, want two work items and two reviews", got)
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
	review := r.layout.reviewCheckout("9", testRepo(t).main)
	writeTestFile(t, filepath.Join(review, "file"), "leave me")
	if _, err := r.db.Exec("ALTER TABLE work_items RENAME TO unavailable"); err != nil {
		t.Fatal(err)
	}
	r.reconcileDisk(t.Context())
	for _, path := range []string{work, review} {
		if _, err := os.Stat(path); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.diskOrphans; got[workItemOwner] != 0 || got[reviewOwner] != 0 {
		t.Fatalf("disk orphans after a failed query = %v, want zero", got)
	}
}

// A review directory belongs to the item even between attempts. Releasing
// the item while its checkout still needs a removal retry would lose that owner.
func TestDiskReconcileHoldsReviewThroughCheckerAndRelease(t *testing.T) {
	ctx := t.Context()
	release := filepath.Join(t.TempDir(), "finish-review")
	harness := buildHarness(t).WithPause(1, release)
	r := testRunner(t, runnerConfig(t, &uploadClient{}, "a-token", harness))
	lease := testLease("review", testRepo(t).main)
	lease.WorkItem = "item-1"
	checkout := r.layout.reviewCheckout(lease.GetWorkItem(), lease.GetStartHead())
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
	units := r.units.(*processUnits)
	waitUntil(t, "review launch", func() bool { return units.startCount(unitPrefix+lease.GetAttemptId()) == 1 })
	spec := units.spec(unitPrefix + lease.GetAttemptId())
	if indexOfRun(spec.Argv, []string{"--ro-bind", checkout, sandboxlayout.WorkDir}) == -1 {
		t.Fatal("review launch does not mount the checkout read-only")
	}
	checkHeld := func() os.FileInfo {
		t.Helper()
		r.reconcileDisk(ctx)
		info, err := os.Stat(checkout)
		if err != nil {
			t.Fatal(err)
		}
		assertRemovalAbsent(t, r.layout.worktree(lease.GetWorkItem()))
		return info
	}
	duringReview := checkHeld()
	writeTestFile(t, release, "")
	waitForAttempts(t, r)
	uploadOnce(t, r)
	receiveOnce(t, r, &apiv1.SyncResponse{Acknowledged: []string{lease.GetAttemptId()}})
	betweenAttempts := checkHeld()

	checker := testLease("check", lease.GetStartHead())
	checker.Role, checker.WorkItem = "checker", lease.GetWorkItem()
	outcome := r.prepareAttempt(ctx, checker, prepareInput{})
	if outcome.err != nil {
		t.Fatal(outcome.err)
	}
	if got := outcome.step.(*prepared).worktree; got != checkout {
		t.Fatalf("checker checkout = %s, want %s", got, checkout)
	}
	if afterChecker := checkHeld(); !os.SameFile(duringReview, betweenAttempts) || !os.SameFile(betweenAttempts, afterChecker) {
		t.Error("the review and checker did not share the same checkout")
	}

	table := fmt.Sprintf("1 0 0:1 / %s rw\n", checkout)
	r.layout.mountinfo = func() (string, error) { return table, nil }
	receiveOnce(t, r, &apiv1.SyncResponse{Released: []string{lease.GetWorkItem()}})
	for range 2 {
		r.reconcileDisk(ctx)
		if marked, held := releasedMark(t, r, lease.GetWorkItem()); !held || !marked || !r.layout.removalPending(checkout) {
			t.Fatalf("failed review removal: held=%v, released=%v, pending=%v", held, marked, r.layout.removalPending(checkout))
		}
	}
	makeRemovalDue(&r.layout, checkout)
	table = ""
	r.layout.drain(ctx)
	r.reconcileDisk(ctx)
	assertRemovalAbsent(t, checkout)
	if _, held := releasedMark(t, r, lease.GetWorkItem()); held {
		t.Error("work item survived successful removal")
	}
	list := fixtureGit(t, r.layout.mirror(), "worktree", "list", "--porcelain")
	if strings.Contains(list, checkout) {
		t.Errorf("mirror still registers the released checkout: %s", list)
	}
}

// Preparing a new head drops idle old checkouts but leaves an old head that
// a started review can still read.
func TestPrepareReviewReleasesOlderUnusedCheckouts(t *testing.T) {
	r, _, repo := prepareFixture(t)
	ctx := t.Context()
	middle := repo.commit(t, "first-review", map[string]string{"file": "middle\n"})
	latest := repo.commit(t, "next-review", map[string]string{"file": "latest\n"})
	if err := r.layout.ensureMirror(ctx, repo.remote); err != nil {
		t.Fatal(err)
	}
	active := testLease("active", repo.main)
	older := r.layout.leaseCheckout(active)
	obsolete := r.layout.reviewCheckout(active.GetWorkItem(), middle)
	for path, head := range map[string]string{older: repo.main, obsolete: middle} {
		if err := r.layout.ensureReviewCheckout(ctx, path, head); err != nil {
			t.Fatal(err)
		}
	}
	r.attempts[active.GetAttemptId()] = &attempt{lease: active, phase: started}
	newLease := testLease("new", latest)
	outcome := r.prepareAttempt(ctx, newLease, prepareInput{})
	if outcome.err != nil {
		t.Fatal(outcome.err)
	}
	assertRemovalAbsent(t, obsolete)
	if !r.layout.linkedToMirror(ctx, older) {
		t.Fatal("preparing another head removed the checkout of a started review")
	}
	r.attempts[active.GetAttemptId()].phase = ended
	if outcome := r.prepareAttempt(ctx, newLease, prepareInput{}); outcome.err != nil {
		t.Fatal(outcome.err)
	}
	assertRemovalAbsent(t, older)
	list := fixtureGit(t, r.layout.mirror(), "worktree", "list", "--porcelain")
	if strings.Contains(list, obsolete) || strings.Contains(list, older) {
		t.Errorf("mirror still registers obsolete checkouts: %s", list)
	}
}

// A removed orphan has no row to lead a later disk pass back to its checkout.
// The drain must prune its registration when an in-place retry succeeds.
func TestDiskReconcilePrunesOrphansAfterDrainRetries(t *testing.T) {
	r := removalTestRunner(t)
	ctx := t.Context()
	repo := testRepo(t)
	if err := r.layout.ensureMirror(ctx, repo.remote); err != nil {
		t.Fatal(err)
	}
	work, err := r.layout.ensureWorktree(ctx, "9", repo.main)
	if err != nil {
		t.Fatal(err)
	}
	review := filepath.Join(r.layout.reviewRoot(), "3-"+repo.main)
	if _, err := r.layout.linkWorktree(ctx, review, repo.main); err != nil {
		t.Fatal(err)
	}
	table := fmt.Sprintf("1 0 0:1 / %s rw\n2 0 0:2 / %s rw\n", work, review)
	r.layout.mountinfo = func() (string, error) { return table, nil }
	r.reconcileDisk(ctx)
	r.reconcileDisk(ctx)
	if got := r.diskOrphans[workItemOwner]; got != 1 {
		t.Fatalf("orphan work item directories = %d, want 1", got)
	}
	if got := r.diskOrphans[reviewOwner]; got != 1 {
		t.Fatalf("orphan review directories = %d, want 1", got)
	}
	for _, path := range []string{r.layout.workDir("9"), review} {
		if !r.layout.removalPending(path) {
			t.Fatalf("mounted orphan %s left no retry", path)
		}
		makeRemovalDue(&r.layout, path)
	}
	table = ""
	r.layout.drain(ctx)
	for _, path := range []string{r.layout.workDir("9"), review} {
		assertRemovalAbsent(t, path)
	}
	list, err := runGit(ctx, "--git-dir", r.layout.mirror(), "worktree", "list", "--porcelain")
	if err != nil || strings.Contains(list, work) || strings.Contains(list, review) {
		t.Fatalf("mirror worktree registrations after retry = %q, %v", list, err)
	}
}

// The first open of a legacy database must keep old profiles for idle work
// and for work whose release still waits for an acknowledgement.
func TestDiskReconcilePreservesLegacyEnvironmentUses(t *testing.T) {
	r := removalTestRunner(t)
	for _, item := range []string{"1", "2"} {
		if err := recordWorkItem(r.db, item); err != nil {
			t.Fatal(err)
		}
	}
	lease := testLease("unacknowledged", "")
	lease.WorkItem = "2"
	if err := writeAttempt(r.db, &attempt{lease: lease, phase: ended, result: &apiv1.AttemptResult{Outcome: "done"}}); err != nil {
		t.Fatal(err)
	}
	if err := markWorkItemReleased(r.db, "2"); err != nil {
		t.Fatal(err)
	}
	old := strings.Repeat("a", 40)
	oldEnv := seedEnvironment(t, r, old)
	seedEnvironment(t, r, strings.Repeat("b", 40))
	profile := r.layout.envProfile(old)
	if err := os.Symlink(oldEnv.ID, profile+"-1-link"); err != nil {
		t.Fatal(err)
	}
	if _, err := r.db.Exec("DROP TABLE environment_uses"); err != nil {
		t.Fatal(err)
	}

	reopen := func(r *Runner) *Runner {
		t.Helper()
		if err := r.db.Close(); err != nil {
			t.Fatal(err)
		}
		next, err := New(r.cfg)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = next.db.Close() })
		return next
	}
	ctx := t.Context()
	r = reopen(r)
	r.reconcileDisk(ctx)
	assertCached := func() {
		t.Helper()
		if _, ok, err := r.cachedEnvironment(ctx, old, "default"); !ok || err != nil {
			t.Fatalf("legacy environment cached=%v, error=%v", ok, err)
		}
		if _, err := os.Readlink(profile + "-1-link"); err != nil {
			t.Fatalf("legacy generation link: %v", err)
		}
	}
	assertCached()

	// A later open must not give the legacy items new environment uses.
	unused := strings.Repeat("c", 40)
	seedEnvironment(t, r, unused)
	seedEnvironment(t, r, strings.Repeat("d", 40))
	r = reopen(r)
	r.reconcileDisk(ctx)
	assertRemovalAbsent(t, r.layout.envProfile(unused))
	receiveOnce(t, r, &apiv1.SyncResponse{Released: []string{"1"}})
	r.reconcileDisk(ctx)
	assertCached()

	receiveOnce(t, r, &apiv1.SyncResponse{Acknowledged: []string{lease.GetAttemptId()}})
	r.reconcileDisk(ctx)
	assertRemovalAbsent(t, profile)
	assertRemovalAbsent(t, profile+"-1-link")
}

// Protecting the last row alone would discard the probe's last usable shell.
func TestDiskReconcileKeepsProbeFallbackEnvironment(t *testing.T) {
	r := removalTestRunner(t)
	older, broken := strings.Repeat("a", 40), strings.Repeat("b", 40)
	seedEnvironment(t, r, older)
	brokenEnv := seedEnvironment(t, r, broken)
	if err := os.Remove(r.layout.envProfile(broken)); err != nil {
		t.Fatal(err)
	}
	generation := r.layout.envProfile(broken) + "-1-link"
	if err := os.Symlink(brokenEnv.ID, generation); err != nil {
		t.Fatal(err)
	}
	r.reconcileDisk(t.Context())
	if _, tree, err := r.newestEnvironment(t.Context()); tree != older || err != nil {
		t.Fatalf("probe environment after reconcile = %q, %v; want %s", tree, err, older)
	}
	assertRemovalAbsent(t, generation)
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
	// Each owner may start on a mount, but a mount below it is excluded.
	r.layout.mountinfo = func() (string, error) {
		return fmt.Sprintf("1 0 0:1 / %s rw\n2 0 0:2 / %s rw\n3 1 0:3 / %s rw\n4 1 0:4 / %s rw\n5 3 0:5 / %s rw\n",
			r.layout.root, r.layout.cacheRoot, r.layout.workRoot(), r.layout.reviewRoot(), filepath.Join(r.layout.workDir("1"), "nested")), nil
	}
	r.measureDisk(t.Context())
	before := requestOnce(t, r).GetDiskBytes()
	for _, owner := range []string{workItemOwner, reviewOwner, "cache", "runner"} {
		if before[owner] < 8192 || before[owner]%512 != 0 {
			t.Errorf("disk usage for %s = %d, want allocated blocks", owner, before[owner])
		}
	}

	pending := r.layout.workDir("9")
	writeTestFile(t, filepath.Join(r.layout.workDir("1"), "nested", "file"), strings.Repeat("x", 8192))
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
	// New entries may grow their parent directories by a block. The files
	// under trash and the nested mount are excluded from live owner usage.
	for _, owner := range owners {
		if after[owner]-before[owner] >= 8192 {
			t.Errorf("excluded files counted in %s usage: before=%d, after=%d", owner, before[owner], after[owner])
		}
	}
}

func TestDiskReconcileCountsSymlinkedCacheTrashOnce(t *testing.T) {
	r := removalTestRunner(t)
	realCache := filepath.Join(t.TempDir(), "cache")
	if err := os.Rename(r.layout.cacheRoot, realCache); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realCache, r.layout.cacheRoot); err != nil {
		t.Fatal(err)
	}
	r.layout.mountinfo = func() (string, error) {
		return "1 0 0:1 / / rw\n", nil
	}
	r.measureDisk(t.Context())
	before := requestOnce(t, r).GetDiskBytes()["cache"]

	writeTestFile(t, filepath.Join(r.layout.cacheRoot, ".trash", "record", "file"), strings.Repeat("x", 8192))
	r.layout.measureTrash(t.Context())
	r.measureDisk(t.Context())
	after := requestOnce(t, r).GetDiskBytes()
	if after["trash"] < 8192 {
		t.Errorf("trash usage = %d, want at least 8192", after["trash"])
	}
	if after["cache"]-before >= 8192 {
		t.Errorf("trash counted in cache usage: before=%d, after=%d", before, after["cache"])
	}

	// Trash mount exclusions must also use the resolved path. Walking through
	// the symlinked cache ancestor alone would still find the trash files.
	r.layout.mountinfo = func() (string, error) {
		return fmt.Sprintf("1 0 0:1 / / rw\n2 1 0:2 / %s rw\n", filepath.Join(realCache, ".trash")), nil
	}
	r.layout.measureTrash(t.Context())
	if got := requestOnce(t, r).GetDiskBytes()["trash"]; got != 0 {
		t.Errorf("mounted trash usage = %d, want zero", got)
	}
}
