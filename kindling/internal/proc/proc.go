// Package proc starts the child processes kindling runs.
package proc

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"os/signal"
	"syscall"
	"time"
)

// Command is exec.CommandContext for a child that leads its own process group.
// A terminal's Ctrl+C then reaches kindling alone, and the child ends only
// through ctx, which kills the whole group so that a grandchild, such as the
// harness under bwrap, does not outlive it.
func Command(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = cancelGroup(cmd, syscall.SIGKILL)
	// A survivor that holds the output pipes open must not block Wait.
	cmd.WaitDelay = 5 * time.Second
	return cmd
}

// TermCommand sends SIGTERM to the child's group on cancellation. Use it for a
// child that uses TermContext to cancel its own children or cleans up its files
// on SIGTERM. WaitDelay kills the group leader with SIGKILL if it has not exited.
func TermCommand(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := Command(ctx, name, args...)
	cmd.Cancel = cancelGroup(cmd, syscall.SIGTERM)
	return cmd
}

// TermContext pairs with TermCommand by returning a context that is cancelled
// on SIGTERM or Ctrl+C.
func TermContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
}

func cancelGroup(cmd *exec.Cmd, sig syscall.Signal) func() error {
	return func() error {
		// Deliberate duplication: runner/launcher_test.go also kills the
		// child group on cancel. Share it if a production runner needs
		// process-group supervision outside systemd.
		// The group id is the child's pid because Setpgid made it the leader.
		if err := syscall.Kill(-cmd.Process.Pid, sig); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		} else if err != nil {
			return os.ErrProcessDone
		}
		return nil
	}
}
