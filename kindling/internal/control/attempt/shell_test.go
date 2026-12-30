package attempt_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
)

// Reject a reload that fails to load replacing the shell the agent has been
// working in with the base's, which drops the tools it declared earlier.
func TestBrokenReloadKeepsTheShell(t *testing.T) {
	f := newFixture(t)
	f.repo.Fetch()
	ctx := t.Context()
	work, err := f.runner.Context(&attempt.Job{Issue: 7}).Open(ctx, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	setting := func() string { return work.(*attempt.Tree).Env().Vars["SHELL_SETTING"] }
	write(t, work.Dir(), "updated-shell")
	if report, err := work.Shell(ctx, true); report != "" || err != nil || setting() != "new" {
		t.Fatalf("load the updated shell: %q %s %v", setting(), report, err)
	}
	write(t, work.Dir(), "broken-shell")

	report, err := work.Shell(ctx, true)

	if report == "" || err != nil || setting() != "new" {
		t.Errorf("setting = %q after report %q, err %v; want the updated shell kept with a report", setting(), report, err)
	}
}

// A fix can change the shell after the first refresh. Checking with the old
// shell, or selecting the new shell without preparing it, both fail here.
func TestCheckPreparesTheShellDeclaredAfterFix(t *testing.T) {
	f := newFixture(t)
	f.cfg.Commands.Fix = [][]string{{"bash", "-ec", ": > updated-shell"}}
	f.cfg.Commands.Refresh = []string{"bash", "-ec", `printf '%s' "$SHELL_SETTING" > prepared`}
	f.cfg.Commands.Check = []string{"bash", "-ec", `test "$SHELL_SETTING" = new && test "$(cat prepared)" = new`}
	f.repo.Commit("main", map[string]string{".gitignore": "prepared\n"}, "ignore refresh output")
	work := f.checkout(t)
	ctx := t.Context()
	tree := f.runner.Tree(&attempt.Job{Issue: 7}, work)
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
	f.cfg.Commands.Refresh = []string{"bash", "-ec", "exit 1"}
	f.cfg.Commands.Check = []string{"bash", "-ec", ": > ran-check"}
	work := f.checkout(t)
	ctx := t.Context()
	tree := f.runner.Tree(&attempt.Job{Issue: 7}, work)
	if report, err := tree.Shell(ctx, false); err != nil || report != "" {
		t.Fatalf("load initial shell: %s %v", report, err)
	}
	write(t, work, "updated-shell")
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

// Reject treating a killed command like a failed check.
func TestCancelledCommandHasNoReport(t *testing.T) {
	f := newFixture(t)
	f.repo.Fetch()
	ctx := t.Context()
	tree, err := f.runner.Context(&attempt.Job{Issue: 7}).Open(ctx, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	work, env := tree.Dir(), tree.(*attempt.Tree).Env()
	child, cancel := context.WithCancel(ctx)
	defer cancel()
	var ok bool
	var report string
	done := make(chan struct{})
	go func() {
		defer close(done)
		argv := []string{"bash", "-ec", ": > ready\nwhile [ ! -e release ]; do sleep 0.01; done"}
		ok, report, err = f.runner.RunCommand(child, &attempt.Job{Issue: 7}, "check", argv, env, work, false)
	}()
	waitFor(ctx, t, filepath.Join(work, "ready"))
	cancel()
	<-done
	if ok || report != "" || !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled check = %v, %q, %v", ok, report, err)
	}
}

// Reject swallowing a timeout or replacing its report with a generic message
// that loses the command's output, including when refresh owns the deadline.
func TestCommandTimeoutKeepsFailedReport(t *testing.T) {
	f := newFixture(t)
	f.repo.Fetch()
	ctx := t.Context()
	tree, err := f.runner.Context(&attempt.Job{Issue: 7}).Open(ctx, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	work, env := tree.Dir(), tree.(*attempt.Tree).Env()
	f.cfg.Limits.AttemptTimeout.Duration = 2 * time.Second
	const output = "command-timeout-output"
	argv := []string{"bash", "-ec", "echo " + output + "; exec sleep 30"}
	ok, report, err := f.runner.RunCommand(ctx, &attempt.Job{Issue: 7}, "check", argv, env, work, false)
	if ok || err != nil || !strings.Contains(report, "\n"+output+"\n") {
		t.Fatalf("timed out check = %v, %q, %v", ok, report, err)
	}
	f.cfg.Commands.Refresh = argv
	report, err = tree.Refresh(ctx)
	if err != nil || !strings.Contains(report, "\n"+output+"\n") {
		t.Fatalf("timed out refresh = %q, %v", report, err)
	}
}
