package controlplanecmd

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"

	"github.com/katl-dev/orchestrator/controlplane"
)

// Execute runs the seter-control-plane command.
func Execute(ctx context.Context, args []string, lookup func(string) (string, bool), log *slog.Logger) error {
	if len(args) > 0 && args[0] == "store" {
		if len(args) < 2 || args[1] != "init" {
			return errors.New("expected store init")
		}
		return initStoreCommand(ctx, args[2:], lookup)
	}
	cfg, err := ReadConfig(args, lookup, "")
	if err != nil {
		return err
	}
	return Run(ctx, cfg, log)
}

func initStoreCommand(ctx context.Context, args []string, lookup func(string) (string, bool)) error {
	var cfg Config
	flags := flag.NewFlagSet("seter-control-plane store init", flag.ContinueOnError)
	cfg.addStoreFlags(flags, lookup)
	replace := flags.Bool("replace", false, "set a held store aside before creating a new one")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("positional arguments are not allowed")
	}
	result, err := InitStore(ctx, cfg.StorePath, cfg.Repository, *replace)
	if err != nil {
		return err
	}
	fmt.Printf("Initialised store %s for %s at %s\n", result.Identity.StoreID, result.Identity.Repository, cfg.StorePath)
	if result.SetAside != "" {
		fmt.Printf("Previous store set aside at %s\n", result.SetAside)
	}
	return nil
}

// InitStore initialises the store for the target repository.
func InitStore(ctx context.Context, path, repository string, replace bool) (controlplane.InitResult, error) {
	if err := validateStore(path, repository); err != nil {
		return controlplane.InitResult{}, err
	}
	return controlplane.Init(ctx, path, repository, replace)
}
