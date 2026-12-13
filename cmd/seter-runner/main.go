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
	ctx := context.Background()
	stop := func() {}
	args := os.Args[1:]
	// Only service mode handles signals. The removal child uses the default disposition.
	if len(args) == 0 {
		ctx, stop = signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	}
	code := runnercmd.Execute(ctx, args, os.LookupEnv, os.Stderr)
	stop()
	os.Exit(code)
}
