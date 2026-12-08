// Package proc starts the child processes kindling runs.
package proc

import (
	"context"
	"errors"
	"os"
	"os/exec"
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
	cmd.Cancel = func() error {
		// Deliberate duplication: runner/launcher_test.go also kills the
		// child group on cancel. Share it if a production runner needs
		// process-group supervision outside systemd.
		// The group id is the child's pid because Setpgid made it the leader.
		if err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		} else if err != nil {
			return os.ErrProcessDone
		}
		return nil
	}
	// A survivor that holds the output pipes open must not block Wait.
	cmd.WaitDelay = 5 * time.Second
	return cmd
}
