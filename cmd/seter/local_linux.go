package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/katl-dev/orchestrator/internal/local"
	"github.com/katl-dev/orchestrator/internal/runnercmd"
)

const localUsage = ", or seter local [store init [--replace]]"

func runLocal(ctx context.Context, args []string, stderr io.Writer) int {
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	log := slog.New(slog.NewJSONHandler(stderr, nil))
	if err := local.Execute(ctx, args, log); err != nil && !errors.Is(err, flag.ErrHelp) {
		_, _ = fmt.Fprintln(stderr, "seter local:", err)
		return 1
	}
	return 0
}

func runnerHelper(argv0 string, args []string) (int, bool) {
	return runnercmd.Helper(argv0, args, os.Stdin, os.Stdout, os.Stderr)
}
