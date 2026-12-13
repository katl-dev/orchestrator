// Command seter-runner runs the runner on a local machine as the user unit
// seter-runner.service. systemd supplies its configuration as environment.
package main

import (
	"context"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"

	"github.com/katl-dev/orchestrator/internal/runnerclient"
	"github.com/katl-dev/orchestrator/internal/runnercmd"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

func main() {
	args := os.Args[1:]
	if filepath.Base(os.Args[0]) == sandboxlayout.WorldCommand {
		os.Exit(runnerclient.World(args, os.Stdin, os.Stdout, os.Stderr))
	}
	if len(args) != 0 && args[0] == sandboxlayout.WorldCommand {
		os.Exit(runnerclient.World(args[1:], os.Stdin, os.Stdout, os.Stderr))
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
