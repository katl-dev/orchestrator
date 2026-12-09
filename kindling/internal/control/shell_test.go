package control

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// A fix can change the shell after the first refresh. Checking with the old
// shell, or selecting the new shell without preparing it, both fail here.
func TestCheckPreparesTheShellDeclaredAfterFix(t *testing.T) {
	f := newFixture(t)
	f.fakeDelivery(deliveryHarness{})
	f.s.config().Commands.Fix = [][]string{{"bash", "-ec", ": > updated-shell"}}
	f.s.config().Commands.Refresh = []string{"bash", "-ec", `printf '%s' "$SHELL_SETTING" > prepared`}
	f.s.config().Commands.Check = []string{"bash", "-ec", `test "$SHELL_SETTING" = new && test "$(cat prepared)" = new`}
	f.repo.commit("main", map[string]string{".gitignore": "prepared\n"}, "ignore refresh output")
	f.repo.fetch()
	ctx := context.Background()
	work, err := f.s.ws.checkout(ctx, 7, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	env, report, err := f.s.loadEnv(ctx, 7, work, false)
	if err != nil || report != "" {
		t.Fatalf("load initial shell: %s %v", report, err)
	}
	if ok, report, err := f.s.checkWork(ctx, 7, &env, work, nil); !ok || err != nil {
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
	f.repo.fetch()
	ctx := context.Background()
	work, err := f.s.ws.checkout(ctx, 7, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	env, report, err := f.s.loadEnv(ctx, 7, work, false)
	if err != nil || report != "" {
		t.Fatalf("load initial shell: %s %v", report, err)
	}
	write(t, "updated-shell")(work)
	if ok, report, err := f.s.checkReloaded(ctx, 7, &env, work, nil); ok || err != nil || !strings.Contains(report, "exit 1") {
		t.Fatalf("check after failed refresh = %v, %q, %v", ok, report, err)
	}
	if _, err := os.Stat(filepath.Join(work, "ran-check")); !os.IsNotExist(err) {
		t.Fatalf("offline check marker stat = %v, want absent", err)
	}
	if got := env.Vars["SHELL_SETTING"]; got != "new" {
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
			f.s.config().Slots = 1
			f.approvedPR(breakShell(t))
			f.repo.commit("main", map[string]string{"other.txt": "main\n"}, "move base")

			ctx := context.Background()
			o, err := f.s.observe(ctx, 7)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.s.rebaseJob(ctx, o, action{}); err != nil {
				t.Fatalf("rebase failed instead of handing the shell to the fixer: %v", err)
			}

			head := f.repo.run(f.repo.origin, "rev-parse", "refs/heads/"+branchName(7))
			l := f.document().Ledger
			last := l.Attempts[len(l.Attempts)-1]
			if tc.repaired {
				if last.Role != config.RoleFixer || last.Outcome != outcomeDone {
					t.Errorf("last attempt = %+v, want a successful fixer", last)
				}
				if got := f.repo.run(f.repo.origin, "ls-tree", "--name-only", head); strings.Contains(got, "broken-shell") {
					t.Errorf("pushed tree still holds broken-shell:\n%s", got)
				}
				return
			}
			if last.Role != config.RoleFixer || last.Outcome == outcomeDone {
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
	work, err := f.s.ws.checkout(ctx, 7, old)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.s.deliver(ctx, o, delivery{work: work, expected: old, profile: "two/c/low"}); err != nil {
		t.Fatalf("delivery failed instead of starting in the base's shell: %v", err)
	}

	head := f.repo.run(f.repo.origin, "rev-parse", "refs/heads/"+branchName(7))
	if head == old {
		t.Fatal("the branch was not updated")
	}
	if got := f.repo.run(f.repo.origin, "ls-tree", "--name-only", head); strings.Contains(got, "broken-shell") {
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
