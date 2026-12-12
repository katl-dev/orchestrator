package control

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// A rejected rebase must keep the diagnostic across restart, leave the
// harness allowance alone, and go directly to the maintainer when repeated.
func TestRejectedRebasePush(t *testing.T) {
	f := newFixture(t)
	f.s.config().Limits = withTriage
	f.fakeDelivery(deliveryHarness{})
	lease := f.approvedPR(write(t, "file.txt"))
	f.repo.commit("main", map[string]string{"base.txt": "new base\n"}, "move base")
	f.edit(func(st *ghState) { st.Behind = 1 })

	const diagnostic = "fixture denies the branch update"
	hook := filepath.Join(f.repo.origin, ".git", "hooks", "pre-receive")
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
	if err := f.s.rebaseJob(ctx, o, act); err == nil || !strings.Contains(err.Error(), "remote rejected") {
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
	if slices.Contains(f.labels(), labelActionNeeded) || f.next().kind == actEscalate {
		t.Fatal("one rejected push escalated")
	}
	if second.Push == nil || !strings.Contains(second.Push.Error, "remote rejected") {
		t.Fatalf("pending retry = %+v, want a second rejected push", second.Push)
	}
	retryHead := second.Ledger.Attempts[second.Push.Attempt].Head

	f.must()
	held := f.document().Ledger.last()
	if held == nil || held.Outcome != outcomeEscalated || held.Statement == nil ||
		held.Statement.Cause != causeDelivery || !slices.Contains(f.labels(), labelActionNeeded) {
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
	missed := Attempt{Outcome: outcomePushFailed, Head: "missed"}
	delivered := Attempt{Role: config.RoleImplementer, Outcome: outcomeDone, Head: "delivered"}
	unchanged := Attempt{Role: config.RoleImplementer, Outcome: outcomeDone, Head: "unchanged", Unchanged: true}
	rebased := Attempt{Role: roleKindling, Outcome: outcomeRebased, From: "old", Head: "rebased"}
	scouted := Attempt{Role: config.RoleScout, Outcome: outcomeDone, Head: "read"}
	for _, tc := range []struct {
		name     string
		attempts []Attempt
		want     int
	}{
		{"review, harness failure and operator stop preserve the streak", []Attempt{
			missed, reviewed(outcomeApprove), {Outcome: outcomeFailed}, {Outcome: outcomeStopped}, missed,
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
			{Outcome: outcomePushFailed, Head: "first-missed"},
			{Role: roleKindling, Outcome: outcomeRebased, From: "old", Head: "rebased"},
			{Role: config.RoleFixer, Outcome: outcomeDone, Head: "fixed"},
			{Outcome: outcomePushing, Head: "second-missed"},
		}
		d.Push = &pendingPush{Start: 1, End: 4, Attempt: 3, Outcome: outcomeDone}
	})
	if err := f.s.settlePush(7, false); err != nil {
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
	failed := impl(outcomeFailed, "", 0)
	o := observed{issue: openIssue(), plan: inForce, ledger: Ledger{Attempts: []Attempt{failed, failed}}}
	if got := derive(o, withTriage); got.kind != actEscalate || got.statement.Cause != causeHarness {
		t.Fatalf("two harness failures = %+v, want harness hold", got)
	}

	o.ledger.Attempts = []Attempt{failed, {Role: roleKindling, Outcome: outcomePushFailed, Head: "missed"}, failed}
	if got := derive(o, withTriage); got.kind != actImplement {
		t.Errorf("harness failures around a rejected push = %v (%s), want implement", got.kind, got.reason)
	}
}
