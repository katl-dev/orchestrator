package control

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/gitws/gitwstest"
)

// Reject saving cancellation as a rejection, losing checked work or the
// author's pull request summary on restart, or pushing again when the response
// was lost after the write.
func TestCancelledAuthorPushRecovers(t *testing.T) {
	for _, tc := range []struct {
		name string
		land bool
	}{
		{name: "before landing"},
		{name: "after landing", land: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f, h := setupReplanFixture(newSerialFiling(t), []string{replanDelivery},
				"printf 'delivered\\n' > delivery.txt")
			f.seedReplan("", attemptRow(""))
			marker, log := f.stallPush(tc.land)
			o, err := f.s.observe(t.Context(), 7)
			if err != nil {
				t.Fatal(err)
			}
			gitwstest.CancelAt(t, marker, nil, func(ctx context.Context) error {
				return runImplement(f.s, ctx, jobOf(o), o, action{kind: actImplement})
			})
			doc := f.document()
			head, pending := doc.pendingHead()
			if !pending || doc.Push.Error != "" || head == "" {
				t.Fatalf("cancelled push = %+v at %q, want pending with no error", doc.Push, head)
			}
			var wantBefore string
			if tc.land {
				wantBefore = head
			}
			if got := f.issueBranchHead(); got != wantBefore {
				t.Fatalf("branch before restart = %q, want %q", got, wantBefore)
			}

			t.Setenv("KINDLING_TEST_PUSH_STALL", "")
			f.reopenStore()
			f.must()
			if got := f.issueBranchHead(); got != head || f.document().Push != nil {
				t.Fatalf("first pass left branch at %q, want settled push of %s", got, head)
			}
			pushes := 1
			if !tc.land {
				pushes++
				if f.writes("POST pulls") != 0 || !f.s.queue.any(func(n int) bool { return n == 7 }, false) {
					t.Fatal("a successful repeat must queue a fresh pass before opening the pull request")
				}
				f.must()
			}
			f.s.jobs.Wait()
			if pr := f.state().PR; pr == nil || pr.Head.SHA != head || f.writes("POST pulls") != 1 {
				t.Fatalf("recovery did not open one pull request at %s: %+v", head, pr)
			}
			if st := f.state(); st.PRTitle != "Extend the queue" || !strings.Contains(st.PRBody, "The replacement scope is delivered.") {
				t.Fatalf("recovered pull request lost the author's text: title %q, body %q", st.PRTitle, st.PRBody)
			}
			if got := f.lastAttempt(config.RoleImplementer).Outcome; got != outcomeDone ||
				len(h.specs) != 1 || strings.Contains(f.outcomes(), outcomePushFailed) {
				t.Fatalf("want one delivered author launch, got %d launches and %q", len(h.specs), f.outcomes())
			}
			requirePushes(t, log, head, pushes)
		})
	}
}

// Reject requiring pull request text of a push staged without any, as stored
// documents from before the text was recorded have.
func TestPendingPushWithoutPRText(t *testing.T) {
	f := newSerialFixture(t)
	f.edit(func(st *ghState) { st.TrackPR = true })
	head := f.seedPendingPush("")

	f.must() // push and settle
	f.must() // open the pull request
	f.s.jobs.Wait()

	st := f.state()
	if st.PR == nil || st.PR.Head.SHA != head || st.PRTitle != "Checked change" || st.PRBody != deliveryPRBody(7, "") {
		t.Fatalf("pull request = %+v titled %q with body %q, want one at %s titled from the commit with no summary", st.PR, st.PRTitle, st.PRBody, head)
	}
}

// Reject saving the push error when its own deadline expired and its parent is live.
func TestPendingPushDeadlineLeavesNoError(t *testing.T) {
	f := newSerialFixture(t)
	head := f.seedPendingPush("")
	marker, log := f.stallPush(false)
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := f.s.pushPending(ctx, nil, 7); err == nil || !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("stalled push returned %v with context error %v, want deadline", err, ctx.Err())
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("push did not reach the stall: %v", err)
	}
	if doc := f.document(); doc.Push == nil || doc.Push.Error != "" {
		t.Fatalf("timed-out push = %+v, want pending with no error", doc.Push)
	}
	requirePushes(t, log, head, 1)
}

// Reject settling with a stale observation or retrying an answered push.
func TestRepeatedPushRejectionSettlesOnNextPass(t *testing.T) {
	f := newFixture(t)
	lease := f.repo.Run(f.repo.Origin, "rev-parse", "main")
	f.repo.Run(f.repo.Origin, "branch", branchName(7), lease)
	head := f.seedPendingPush(lease)
	const diagnostic = "fixture rejects the resumed push"
	hook := filepath.Join(f.repo.Origin, ".git", "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\ncat >> offered-refs\necho '"+diagnostic+"' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := f.reconcile(); err == nil || !strings.Contains(err.Error(), diagnostic) {
		t.Fatalf("repeat push returned %v, want the remote diagnostic", err)
	}
	doc := f.document()
	if doc.Push == nil || !strings.Contains(doc.Push.Error, diagnostic) || doc.Ledger.last().Outcome != outcomePushing {
		t.Fatalf("rejection did not stay pending for a fresh observation: push %+v, ledger %q", doc.Push, f.outcomes())
	}

	f.must()
	doc = f.document()
	if a := doc.Ledger.last(); doc.Push != nil || a.Outcome != outcomePushFailed || !strings.Contains(a.Detail, diagnostic) {
		t.Fatalf("settled push = %+v, pending push = %+v, want push_failed with diagnostic", a, doc.Push)
	}
	if got := f.issueBranchHead(); got != lease {
		t.Fatalf("rejected push changed the branch to %s, want %s", got, lease)
	}
	if got, err := os.ReadFile(filepath.Join(f.repo.Origin, ".git", "offered-refs")); err != nil ||
		string(got) != lease+" "+head+" refs/heads/"+branchName(7)+"\n" {
		t.Fatalf("offered updates = %q (%v), want one offer of %s", got, err, head)
	}
}

// Reject substituting the observed branch for the lease, pushing on held or
// closed issues, and treating an empty lease as permission to replace a branch.
func TestPendingPushEligibility(t *testing.T) {
	for _, tc := range []struct {
		name       string
		branch     bool
		emptyLease bool
		change     func(*fixture)
		wantPush   bool
	}{
		{name: "moved branch", branch: true, change: func(f *fixture) {
			f.repo.Commit(branchName(7), map[string]string{"moved.txt": "other work\n"}, "move branch")
		}},
		{name: "closed issue", branch: true, change: func(f *fixture) {
			f.edit(func(st *ghState) { st.Issue.State = "closed" })
		}},
		{name: "held issue", branch: true, change: func(f *fixture) {
			f.edit(func(st *ghState) { st.Issue.Labels = labelsNamed(labelActionNeeded) })
		}},
		{name: "held pull request", branch: true, change: func(f *fixture) {
			branch := f.issueBranchHead()
			f.edit(func(st *ghState) {
				st.PR = openPR(branch, true)
				st.PR.Head.Ref = branchName(7)
				st.PR.Labels = labelsNamed(labelActionNeeded)
			})
		}},
		{name: "empty lease with existing branch", branch: true, emptyLease: true},
		{name: "empty lease with absent branch", emptyLease: true, wantPush: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSerialFixture(t)
			var lease string
			if tc.branch {
				f.repo.Run(f.repo.Origin, "branch", branchName(7), "main")
			}
			if !tc.emptyLease {
				lease = f.issueBranchHead()
			}
			head := f.seedPendingPush(lease)
			linked := f.document().Push.Attempt
			if tc.change != nil {
				tc.change(f)
			}
			wantHead, wantOutcome, pushes := f.issueBranchHead(), outcomePushFailed, 0
			if tc.wantPush {
				wantHead, wantOutcome, pushes = head, outcomeDone, 1
			}
			_, log := f.stallPush(false)
			t.Setenv("KINDLING_TEST_PUSH_STALL", "")
			f.must()
			doc := f.document()
			if got := f.issueBranchHead(); got != wantHead || doc.Ledger.Attempts[linked].Outcome != wantOutcome || doc.Push != nil {
				t.Fatalf("branch = %q, ledger = %q, pending = %+v, want branch %q and %s", got, f.outcomes(), doc.Push, wantHead, wantOutcome)
			}
			requirePushes(t, log, head, pushes)
		})
	}
}

func (f *fixture) seedPendingPush(lease string) string {
	f.t.Helper()
	ctx := f.t.Context()
	base := f.repo.Run(f.repo.Origin, "rev-parse", "main")
	work, err := f.s.ws.Checkout(ctx, 7, base)
	if err != nil {
		f.t.Fatal(err)
	}
	write(f.t, "checked.txt")(work)
	head, err := f.s.ws.Commit(ctx, work, "Checked change")
	if err != nil || head == "" {
		f.t.Fatalf("commit in mirror worktree = %q, %v", head, err)
	}
	f.seed(func(d *issueDocument) {
		d.Ledger.Attempts = []Attempt{implemented(base, 1), endedRow(config.RoleImplementer, outcomePushing, withHead(head))}
		d.Push = donePush(1, 2, 1)
		d.Push.Expected = lease
	})
	return head
}

func (f *fixture) issueBranchHead() string {
	f.t.Helper()
	return f.repo.Run(f.repo.Origin, "for-each-ref", "--format=%(objectname)", "refs/heads/"+branchName(7))
}

func requirePushes(t *testing.T, log, head string, count int) {
	t.Helper()
	got, err := os.ReadFile(log)
	if count == 0 && errors.Is(err, os.ErrNotExist) {
		return
	}
	want := strings.Repeat(head+":refs/heads/"+branchName(7)+"\n", count)
	if err != nil || string(got) != want {
		t.Fatalf("push log = %q (%v), want %q", got, err, want)
	}
}

// A rejected rebase must keep the diagnostic across restart, leave the
// harness allowance alone, and go directly to the maintainer when repeated.
func TestRejectedRebasePush(t *testing.T) {
	f := newFixture(t)
	f.s.config().Limits = withTriage
	f.fakeDelivery(deliveryHarness{})
	lease := f.approvedPR(write(t, "file.txt"))
	f.repo.Commit("main", map[string]string{"base.txt": "new base\n"}, "move base")
	f.edit(func(st *ghState) { st.Behind = 1 })

	const diagnostic = "fixture denies the branch update"
	hook := filepath.Join(f.repo.Origin, ".git", "hooks", "pre-receive")
	if err := os.WriteFile(hook, []byte("#!/bin/sh\necho '"+diagnostic+"' >&2\nexit 1\n"), 0o755); err != nil {
		t.Fatal(err)
	}

	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	act := derive(o, f.s.config().Limits)
	if act.kind != actRebase {
		t.Fatalf("next = %v (%s), want rebase", act.kind, act.reason)
	}
	// Run the job synchronously to check its error before reconciling again.
	if err := runRebase(f.s, ctx, jobOf(o), o, act); err == nil || !strings.Contains(err.Error(), "remote rejected") {
		t.Fatalf("rebase push error = %v, want remote rejection", err)
	}
	first := f.document()
	if first.Push == nil || first.Push.Expected != lease || !strings.Contains(first.Push.Error, "remote rejected") {
		t.Fatalf("pending push = %+v, want the lease and remote rejection", first.Push)
	}
	head := first.Ledger.Attempts[first.Push.Attempt].Head
	if head == "" || head == lease {
		t.Fatalf("attempted head = %q, want a new head", head)
	}

	f.reopenStore()
	f.must() // settle the first rejection and schedule another rebase
	f.s.jobs.Wait()
	second := f.document()
	settled := second.Ledger.Attempts[first.Push.Attempt]
	if settled.Outcome != outcomePushFailed || settled.Role != roleKindling {
		t.Fatalf("settled rebase = %+v, want push_failed", settled)
	}
	for _, want := range []string{branchName(7), head, lease, "remote rejected", diagnostic} {
		if !strings.Contains(settled.Detail, want) {
			t.Errorf("settled detail = %q, missing %q", settled.Detail, want)
		}
	}
	if n, _ := second.Ledger.trailingHarnessFailures(); n != 0 {
		t.Errorf("trailing harness failures = %d, want 0", n)
	}
	assertNotHeld(t, f)
	if f.next().kind == actEscalate {
		t.Fatal("one rejected push escalated")
	}
	if second.Push == nil || !strings.Contains(second.Push.Error, "remote rejected") {
		t.Fatalf("pending retry = %+v, want a second rejected push", second.Push)
	}
	retryHead := second.Ledger.Attempts[second.Push.Attempt].Head

	f.must()
	held := f.document().Ledger.last()
	assertHeld(t, f)
	if held == nil || held.Outcome != outcomeEscalated || held.Statement == nil || held.Statement.Cause != causeDelivery {
		t.Fatalf("after the second rejection: last row = %+v, labels = %v, want delivery hold", held, f.labels())
	}
	statements := f.statements()
	if len(statements) != 1 {
		t.Fatalf("statements = %q, want one delivery statement", statements)
	}
	for _, want := range []string{branchName(7), retryHead, "remote rejected", diagnostic} {
		if !strings.Contains(statements[0], want) {
			t.Errorf("statement = %q, missing %q", statements[0], want)
		}
	}
	for _, a := range f.ledger() {
		if a.Role == config.RoleTriager {
			t.Fatalf("triage ran for a rejected push: %+v", a)
		}
	}
}

func TestTrailingPushFailures(t *testing.T) {
	missed := endedRow("", outcomePushFailed, withHead("missed"))
	delivered := doneRow(config.RoleImplementer, withHead("delivered"))
	unchanged := doneRow(config.RoleImplementer, withHead("unchanged"))
	unchanged.Unchanged = true
	rebased := rebasedRow("old", "rebased")
	scouted := doneRow(config.RoleScout, withHead("read"))
	for _, tc := range []struct {
		name     string
		attempts []Attempt
		want     int
	}{
		{"review, harness failure and operator stop preserve the streak", []Attempt{
			missed, reviewed(outcomeApprove), failedRow("", ""), operatorStoppedRow(""), missed,
		}, 2},
		{"delivered head resets the streak", []Attempt{missed, delivered, missed}, 1},
		{"rebased head resets the streak", []Attempt{missed, rebased, missed}, 1},
		{"unchanged head preserves the streak", []Attempt{missed, unchanged, missed}, 2},
		{"a head a scout only read preserves the streak", []Attempt{missed, scouted, missed}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			l := Ledger{Attempts: tc.attempts}
			if got := l.trailingPushFailures(); got != tc.want {
				t.Errorf("trailing push failures = %d, want %d", got, tc.want)
			}
		})
	}
}

// A missed batch cannot reset the streak through an intermediate success,
// including a done row with a head but no rewrite edge.
func TestMissedPushClearsOtherBatchHeads(t *testing.T) {
	f := newFixture(t)
	f.seed(func(d *issueDocument) {
		d.Ledger.Attempts = []Attempt{
			endedRow("", outcomePushFailed, withHead("first-missed")),
			rebasedRow("old", "rebased"),
			doneRow(config.RoleFixer, withHead("fixed")),
			endedRow("", outcomePushing, withHead("second-missed")),
		}
		d.Push = donePush(1, 4, 3)
	})
	if err := f.s.settlePush(context.Background(), 7, false); err != nil {
		t.Fatal(err)
	}
	l := f.document().Ledger
	if l.Attempts[1].Head != "" || l.Attempts[2].Head != "" {
		t.Errorf("intermediate heads survived: %+v", l.Attempts[1:3])
	}
	if got := l.trailingPushFailures(); got != 2 {
		t.Errorf("trailing push failures = %d, want 2", got)
	}
	if !strings.Contains(l.Attempts[3].Detail, "no push error was recorded") {
		t.Errorf("settled detail = %q, want missing diagnostic stated", l.Attempts[3].Detail)
	}
}

func TestPushFailureBreaksHarnessStreak(t *testing.T) {
	failed := failedImpl("", 0)
	o := observed{issue: openIssue(), plan: inForce, ledger: Ledger{Attempts: []Attempt{failed, failed}}}
	if got := derive(o, withTriage); got.kind != actEscalate || got.statement.Cause != causeHarness {
		t.Fatalf("two harness failures = %+v, want harness hold", got)
	}

	o.ledger.Attempts = []Attempt{failed, kindlingRow(outcomePushFailed, withHead("missed")), failed}
	if got := derive(o, withTriage); got.kind != actImplement {
		t.Errorf("harness failures around a rejected push = %v (%s), want implement", got.kind, got.reason)
	}
}
