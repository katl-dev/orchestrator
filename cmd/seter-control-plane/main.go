package main

import (
	"context"
	"errors"
	"flag"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/katl-dev/orchestrator/internal/controlplanecmd"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := controlplanecmd.Execute(ctx, os.Args[1:], os.LookupEnv, log)
	stop()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		log.Error("control plane failed", "error", err)
		os.Exit(1)
	}
}
