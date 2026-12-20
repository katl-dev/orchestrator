// Command seter-runner runs the runner on a local machine as the user unit
// seter-runner.service. systemd supplies its configuration as environment.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/katl-dev/orchestrator/internal/runnercmd"
)

func main() {
	args := os.Args[1:]
	if code, handled := runnercmd.Helper(os.Args[0], args, os.Stdin, os.Stdout, os.Stderr); handled {
		os.Exit(code)
	}
	ctx := context.Background()
	stop := func() {}
	// Only service mode handles signals. The removal child uses the default disposition.
	if len(args) == 0 {
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	}
	code := runnercmd.Execute(ctx, args, os.LookupEnv, os.Stderr)
	stop()
	os.Exit(code)
}
