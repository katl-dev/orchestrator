package standalone

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"syscall"
	"time"

	"github.com/katl-dev/orchestrator/agent"
)

var errRuntime = errors.New("turn runtime expired")

// Deliberate duplication: Runner.enforceTurn in runner/attempt.go also stops a
// turn at its runtime limit. Standalone execution owns a local process group
// and uses a context deadline. Share the clock if standalone turns gain
// request pauses and need the same budget accounting as runner turns.
func (a Attempt) runTurn(ctx context.Context, spec agent.Spec, emit func(agent.Event) error) error {
	launch, err := a.Harness.Prepare(spec)
	if err != nil {
		return err
	}
	if len(launch.Argv) == 0 {
		return errors.New("harness supplied no launch command")
	}
	if a.Runtime > 0 {
		var stop context.CancelFunc
		ctx, stop = context.WithTimeoutCause(ctx, a.Runtime, errRuntime)
		defer stop()
	}
	processCtx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	cmd := exec.CommandContext(processCtx, launch.Argv[0], launch.Argv[1:]...)
	cmd.Dir, cmd.Stderr = a.LaunchDir, a.Stderr
	cmd.Env = append(cmd.Environ(), launch.Env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
		if errors.Is(err, syscall.ESRCH) {
			return os.ErrProcessDone
		}
		return err
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	defer func() { _ = stdin.Close() }()
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	defer func() { _ = stdout.Close() }()
	if err := cmd.Start(); err != nil {
		if cause := context.Cause(ctx); cause != nil {
			return cause
		}
		return fmt.Errorf("start harness: %w", err)
	}

	exited := make(chan struct{})
	inputDone := make(chan struct{})
	go func() {
		defer close(inputDone)
		defer func() { _ = stdin.Close() }()
		if _, err := stdin.Write(launch.Stdin); err == nil && launch.StdinHold > 0 {
			timer := time.NewTimer(launch.StdinHold)
			defer timer.Stop()
			select {
			case <-timer.C:
			case <-exited:
			}
		}
	}()

	decodeErr := a.Harness.Decode(spec.Resume, stdout, emit)
	if decodeErr == nil {
		// An adapter can return on its End record while the child still writes.
		_, decodeErr = io.Copy(io.Discard, stdout)
	}
	if decodeErr != nil {
		// Stop the process group before waiting, even when Decode has stopped reading.
		cancel(decodeErr)
	}
	waitErr := cmd.Wait()
	close(exited)
	<-inputDone
	if cause := context.Cause(processCtx); cause != nil {
		return cause
	}
	if waitErr != nil {
		return fmt.Errorf("wait for harness: %w", waitErr)
	}
	return nil
}
