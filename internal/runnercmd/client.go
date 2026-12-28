package runnercmd

import (
	"context"
	"io"
	"os"
	"path/filepath"

	"github.com/katl-dev/orchestrator/internal/runnerclient"
	"github.com/katl-dev/orchestrator/runner"
	"github.com/katl-dev/orchestrator/sandboxlayout"
)

// Helper dispatches the runner's executable when invoked as a sandbox client
// or a removal child. Both binaries can be mounted under the client's name.
func Helper(argv0 string, args []string, stdin *os.File, stdout, stderr io.Writer) (int, bool) {
	switch filepath.Base(argv0) {
	case sandboxlayout.TrackerCommand:
		return runnerclient.Tracker(context.Background(), stdin, stdout, stderr), true
	case sandboxlayout.WorldCommand:
		return runnerclient.World(args, stdin, stdout, stderr), true
	case "request":
		return runner.Request(context.Background(), args, os.Getenv, stdout), true
	}
	if len(args) > 0 {
		switch args[0] {
		case sandboxlayout.TrackerCommand:
			return runnerclient.Tracker(context.Background(), stdin, stdout, stderr), true
		case sandboxlayout.WorldCommand:
			return runnerclient.World(args[1:], stdin, stdout, stderr), true
		case "request":
			return runner.Request(context.Background(), args[1:], os.Getenv, stdout), true
		case "remove-tree":
			return Execute(context.Background(), args, os.LookupEnv, stderr), true
		}
	}
	return 0, false
}
