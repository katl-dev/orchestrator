package control

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/github/githubtest"
)

// A failed mechanical repair is pushed, and another advance of main must
// send that head to the author even after restarting the controller.
func TestFailedRebaseRepairHandsOffToAuthor(t *testing.T) {
	f, h := replanFixture(t, []string{`{"status":"done","commit_subject":"Repair"}`, replanDelivery},
		": > partial-repair", ": > repaired")
	f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
	f.s.config().Roles[config.RoleResolver] = config.RoleSpec{Profiles: []string{"two/d/low"}}
	f.s.config().Commands.Check = []string{"bash", "-ec", "test -f repaired"}
	old := f.approvedPR(write(t, "a.txt"))
	f.repo.Commit("main", map[string]string{"other.txt": "main\n"}, "move base")
	f.edit(func(st *githubtest.State) {
		st.Behind, st.CIConclusion = 1, "failure"
	})
	f.replanStep(actRebase)

	head := f.repo.Run(f.repo.Origin, "rev-parse", "refs/heads/"+issue.BranchName(7))
	fixer := f.lastAttempt(config.RoleFixer)
	if head == old || fixer.Outcome != ledger.OutcomeChecksFailed || len(h.specs) != 1 {
		t.Fatalf("head %s, fixer %+v, calls %d", head, fixer, len(h.specs))
	}
	delivery := f.lastAttempt(ledger.RoleKindling)
	if delivery.RebaseRepair == nil || !delivery.RebaseRepair.Equal(fixer.Started) {
		t.Fatalf("delivery %+v does not identify failed fixer", delivery)
	}
	if got := f.repo.Run(f.repo.Origin, "ls-tree", "--name-only", head); strings.Contains(got, "partial-repair") {
		t.Fatalf("pushed discarded edits: %s", got)
	}
	f.edit(func(st *githubtest.State) {
		st.Behind = 0
		st.MainSHA, st.MainLog = head, "integration mismatch"
		st.MainJobs = []github.Job{{ID: 42, Name: "Integration", Status: "completed", Conclusion: "failure"}}
	})
	if next := f.next(); next.kind != actImplement || fixOf(next).Head != head || len(fixOf(next).CI) != 1 {
		t.Fatalf("next = %+v, want CI repair on delivered head", next)
	}
	f.repo.Commit("main", map[string]string{"another.txt": "main again\n"}, "move base again")
	f.edit(func(st *githubtest.State) { st.Behind = 1 })
	f.restartReplan()
	f.replanStep(actImplement)
	if len(h.specs) != 2 || f.lastAttempt(config.RoleImplementer).Outcome != ledger.OutcomeDone {
		t.Fatalf("calls %d, ledger %q, want one fixer and one successful author", len(h.specs), f.outcomes())
	}
	briefHas(t, h.specs[1].Brief, []string{
		"Integration: failure", "integration mismatch",
		"The fixer's repair ended " + fixer.Outcome + ": " + fixer.Detail, "Its edits were discarded",
	}, nil)
}

// A later rebase can fail before staging its delivery, leaving a standalone
// fixer immediately after an earlier successful clean rebase.
func TestUndeliveredRebaseFixerDoesNotDescribeEarlierHead(t *testing.T) {
	f, h := replanFixture(t, []string{`{"status":"done","commit_subject":"Repair"}`},
		"rm .git")
	f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
	f.approvedPR(write(t, "change.txt"))
	f.repo.Commit("main", map[string]string{"base.txt": "first base\n"}, "move base")
	f.edit(func(st *githubtest.State) { st.Behind, st.CIConclusion = 1, "failure" })
	f.replanStep(actRebase)
	delivery := f.lastAttempt(ledger.RoleKindling)
	if delivery.RebaseRepair == nil || !delivery.RebaseRepair.IsZero() {
		t.Fatalf("clean delivery = %+v, want explicit absence of a failed repair", delivery)
	}
	f.repo.Commit("main", map[string]string{"base.txt": "second base\n"}, "move base again")
	f.s.config().Commands.Check = []string{"false"}
	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	if err := runRebase(f.s, ctx, jobOf(o), o, derive(o, f.s.config().Limits)); err == nil {
		t.Fatal("expected the fixer's worktree failure to prevent delivery")
	}
	history := f.document().Ledger
	if len(h.specs) != 1 || history.Last().Role != config.RoleFixer || history.Last().Outcome != ledger.OutcomeFailed ||
		history.Last().From == delivery.Head || history.FailedRebaseRepair(delivery.Head) != nil {
		t.Fatalf("calls %d, ledger %q, want standalone failed fixer with no delivery", len(h.specs), f.outcomes())
	}
	if head := f.repo.Run(f.repo.Origin, "rev-parse", issue.BranchName(7)); head != delivery.Head {
		t.Fatalf("branch moved to %s, want %s", head, delivery.Head)
	}
	f.restartReplan()
	requireNext(t, f, actRebase)
}

// A fix can change the shell after the first refresh. Checking with the old
// shell, or selecting the new shell without preparing it, both fail here.
func TestCheckPreparesTheShellDeclaredAfterFix(t *testing.T) {
	f := newFixture(t)
	f.fakeDelivery(deliveryHarness{})
	f.s.config().Commands.Fix = [][]string{{"bash", "-ec", ": > updated-shell"}}
	f.s.config().Commands.Refresh = []string{"bash", "-ec", `printf '%s' "$SHELL_SETTING" > prepared`}
	f.s.config().Commands.Check = []string{"bash", "-ec", `test "$SHELL_SETTING" = new && test "$(cat prepared)" = new`}
	f.repo.Commit("main", map[string]string{".gitignore": "prepared\n"}, "ignore refresh output")
	f.repo.Fetch()
	ctx := context.Background()
	work, err := f.s.ws.Checkout(ctx, 7, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	tree := f.s.attempts.Tree(&attempt.Job{Issue: 7}, work)
	if _, err := tree.Shell(ctx, false); err != nil {
		t.Fatal(err)
	}
	if ok, report, err := tree.Check(ctx, nil, false); !ok || err != nil {
		t.Fatalf("check of fixed tree: %s %v", report, err)
	}
}

// Refresh failure must keep the new shell available for repair and prevent
// the offline check from running.
func TestRefreshFailureKeepsTheNewShellForRepair(t *testing.T) {
	f := newFixture(t)
	f.fakeDelivery(deliveryHarness{})
	f.s.config().Commands.Refresh = []string{"bash", "-ec", "exit 1"}
	f.s.config().Commands.Check = []string{"bash", "-ec", ": > ran-check"}
	f.repo.Fetch()
	ctx := context.Background()
	work, err := f.s.ws.Checkout(ctx, 7, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	tree := f.s.attempts.Tree(&attempt.Job{Issue: 7}, work)
	if report, err := tree.Shell(ctx, false); err != nil || report != "" {
		t.Fatalf("load initial shell: %s %v", report, err)
	}
	write(t, "updated-shell")(work)
	if ok, report, err := tree.Check(ctx, nil, true); ok || err != nil || !strings.Contains(report, "exit 1") {
		t.Fatalf("check after failed refresh = %v, %q, %v", ok, report, err)
	}
	if _, err := os.Stat(filepath.Join(work, "ran-check")); !os.IsNotExist(err) {
		t.Fatalf("offline check marker stat = %v, want absent", err)
	}
	if got := tree.Env().Vars["SHELL_SETTING"]; got != "new" {
		t.Errorf("repair shell setting = %q, want new", got)
	}
}

// A head whose own change breaks its development shell is the author's or
// fixer's to repair, so no job fails on it. A fixer that leaves the shell
// broken must not pass because its checks ran in the base's shell.
func TestRebaseOfAHeadWhoseShellDoesNotLoad(t *testing.T) {
	for _, tc := range []struct {
		name, fix string
		repaired  bool
	}{
		{"fixer repairs it", "rm broken-shell", true},
		{"fixer leaves it", ":", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFixture(t)
			f.s.config().Models, f.s.config().Roles = independenceConfig()
			f.s.config().Roles[config.RoleFixer] = config.RoleSpec{Profiles: []string{"two/d/low"}}
			f.fakeDelivery(deliveryHarness{"d": tc.fix})
			f.s.setSlots(1)
			f.approvedPR(breakShell(t))
			f.repo.Commit("main", map[string]string{"other.txt": "main\n"}, "move base")

			ctx := context.Background()
			o, err := f.s.observe(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			if err := runRebase(f.s, ctx, jobOf(o), o, action{}); err != nil {
				t.Fatalf("rebase failed instead of handing the shell to the fixer: %v", err)
			}

			head := f.repo.Run(f.repo.Origin, "rev-parse", "refs/heads/"+issue.BranchName(7))
			l := f.document().Ledger
			last := l.Attempts[len(l.Attempts)-1]
			if tc.repaired {
				if last.Role != config.RoleFixer || last.Outcome != ledger.OutcomeDone {
					t.Errorf("last attempt = %+v, want a successful fixer", last)
				}
				if got := f.repo.Run(f.repo.Origin, "ls-tree", "--name-only", head); strings.Contains(got, "broken-shell") {
					t.Errorf("pushed tree still holds broken-shell:\n%s", got)
				}
				return
			}
			if last.Role != config.RoleFixer || last.Outcome == ledger.OutcomeDone {
				t.Errorf("last attempt = %+v, want a fixer that did not succeed", last)
			}
		})
	}
}

// The author starts on a head whose shell does not load, and the pushed head
// carries its repair.
func TestDeliveryStartsWhenTheHeadsShellDoesNotLoad(t *testing.T) {
	f := newFixture(t)
	f.s.config().Models, f.s.config().Roles = independenceConfig()
	f.fakeDelivery(deliveryHarness{"c": "rm broken-shell"})
	old := f.approvedPR(breakShell(t))

	ctx := context.Background()
	o, err := f.s.observe(ctx, 7)
	if err != nil {
		t.Fatal(err)
	}
	work, err := f.s.ws.Checkout(ctx, 7, old)
	if err != nil {
		t.Fatal(err)
	}
	if err := runDelivery(f.s, ctx, jobOf(o), o, work, author.Delivery{Expected: old, Profile: "two/c/low"}); err != nil {
		t.Fatalf("delivery failed instead of starting in the base's shell: %v", err)
	}

	head := f.repo.Run(f.repo.Origin, "rev-parse", "refs/heads/"+issue.BranchName(7))
	if head == old {
		t.Fatal("the branch was not updated")
	}
	if got := f.repo.Run(f.repo.Origin, "ls-tree", "--name-only", head); strings.Contains(got, "broken-shell") {
		t.Errorf("pushed tree still holds broken-shell:\n%s", got)
	}
}

// breakShell changes a file and declares a shell that does not load.
func breakShell(t *testing.T) func(string) {
	return func(dir string) {
		write(t, "a.txt")(dir)
		write(t, "broken-shell")(dir)
	}
}
