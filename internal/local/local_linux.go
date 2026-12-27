package local

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/internal/controlplanecmd"
	"github.com/katl-dev/orchestrator/internal/runnercmd"
	"github.com/katl-dev/orchestrator/runner"
)

// Execute runs local mode or initialises its store.
func Execute(ctx context.Context, args []string, log *slog.Logger) error {
	env, err := takeEnvironment()
	if err != nil {
		return err
	}
	return execute(ctx, args, env, log, dependencies{})
}

type dependencies struct {
	githubBaseURL string
	harnesses     func(func(string) string) (map[string]agent.Harness, error)
	onReady       func(*controlplane.Store, *controlplane.Leases)
}

func execute(ctx context.Context, args []string, env environment, log *slog.Logger, deps dependencies) error {
	dir, err := dataDir(env.lookup)
	if err != nil {
		return err
	}
	env.defaultTo("SETER_STORE_PATH", filepath.Join(dir, "seter.db"))
	if len(args) > 0 {
		if len(args) < 2 || args[0] != "store" || args[1] != "init" {
			return errors.New("usage: seter local [store init [--replace]]")
		}
		if err := os.MkdirAll(dir, 0o700); err != nil {
			return err
		}
		return controlplanecmd.Execute(ctx, args, env.lookup, log)
	}

	cp, cfg, err := configure(env, dir, deps)
	if err != nil {
		return err
	}
	// Acquire the runner's per-user lock before the control plane touches the
	// socket or store. The client connects through the same transport as the CLI.
	runRunner, err := runnercmd.Prepare(cp.APIAddr, cfg)
	if err != nil {
		return err
	}
	return supervise(ctx, runRunner, func(ctx context.Context) error {
		return controlplanecmd.Run(ctx, cp, log)
	})
}

func configure(env environment, dir string, deps dependencies) (controlplanecmd.Config, runner.Config, error) {
	address, err := socketAddress(env.lookup)
	if err != nil {
		return controlplanecmd.Config{}, runner.Config{}, err
	}
	name := env["SETER_RUNNER_NAME"]
	if name == "" {
		name, err = os.Hostname()
		if err != nil {
			return controlplanecmd.Config{}, runner.Config{}, err
		}
	}
	token, err := randomToken()
	if err != nil {
		return controlplanecmd.Config{}, runner.Config{}, err
	}
	env["SETER_API_ADDR"] = address
	env["SETER_ADDRESS"] = address
	env["SETER_RUNNER_TOKEN"] = token
	env.defaultTo("SETER_METRICS_ADDR", "127.0.0.1:9090")
	env.defaultTo("SETER_WEBHOOK_ADDR", "")
	env.defaultTo("SETER_RUNNER_REMOTE", "https://github.com/"+env["SETER_REPOSITORY"]+".git")

	// The maintainer token is shared with the CLI and persists between starts.
	maintainer, err := maintainerToken(dir)
	if err != nil {
		return controlplanecmd.Config{}, runner.Config{}, err
	}
	env["SETER_MAINTAINER_TOKEN"] = maintainer
	cp, err := controlplanecmd.ReadConfig(nil, env.lookup, deps.githubBaseURL)
	if err != nil {
		return controlplanecmd.Config{}, runner.Config{}, err
	}
	if _, exists := cp.RunnerTokens[name]; exists {
		return controlplanecmd.Config{}, runner.Config{}, fmt.Errorf("SETER_RUNNER_TOKENS already names local runner %q", name)
	}
	cp.RunnerTokens[name] = token
	cp.OnReady = deps.onReady
	_, cfg, err := runnercmd.ReadConfig(env.lookup, deps.harnesses)
	if err != nil {
		return controlplanecmd.Config{}, runner.Config{}, err
	}
	return cp, cfg, nil
}

type environment map[string]string

func (e environment) lookup(name string) (string, bool) {
	value, ok := e[name]
	return value, ok
}

func (e environment) defaultTo(name, value string) {
	if _, ok := e[name]; !ok {
		e[name] = value
	}
}

// Copy every variable before clearing configuration and secrets from the live
// environment, including variables unknown to either command.
func takeEnvironment() (environment, error) {
	env := make(environment)
	for _, entry := range os.Environ() {
		name, value, _ := strings.Cut(entry, "=")
		env[name] = value
	}
	for name := range env {
		if strings.HasPrefix(name, "SETER_") {
			if err := os.Unsetenv(name); err != nil {
				return nil, err
			}
		}
	}
	return env, nil
}

func randomToken() (string, error) {
	var data [32]byte
	_, err := rand.Read(data[:])
	return hex.EncodeToString(data[:]), err
}

func maintainerToken(dir string) (string, error) {
	path := filepath.Join(dir, "token")
	data, err := os.ReadFile(path)
	if !errors.Is(err, os.ErrNotExist) {
		return string(data), err
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	f, err := os.CreateTemp(dir, ".token-*")
	if err != nil {
		return "", err
	}
	defer func() { _ = os.Remove(f.Name()) }()
	token, err := randomToken()
	if err != nil {
		_ = f.Close()
		return "", err
	}
	_, err = f.WriteString(token)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return "", err
	}
	// Publish only a complete token. A concurrent start or a repeat after a
	// crash reads the existing file instead of replacing the credential.
	if err := os.Link(f.Name(), path); err != nil {
		if !errors.Is(err, os.ErrExist) {
			return "", err
		}
		data, err := os.ReadFile(path)
		return string(data), err
	}
	return token, nil
}

// Neither service inherits cancellation directly: on shutdown the runner must
// finish while its API is still available. Each part also stops its peer on exit.
func supervise(ctx context.Context, runner, plane func(context.Context) error) error {
	planeCtx, stopPlane := context.WithCancel(context.WithoutCancel(ctx))
	defer stopPlane()
	runnerCtx, stopRunner := context.WithCancel(context.WithoutCancel(ctx))
	defer stopRunner()
	planeDone, runnerDone := make(chan error, 1), make(chan error, 1)
	go func() { planeDone <- plane(planeCtx) }()
	go func() { runnerDone <- runner(runnerCtx) }()

	var runnerErr, planeErr error
	select {
	case <-ctx.Done():
		stopRunner()
		runnerErr = <-runnerDone
		stopPlane()
		planeErr = <-planeDone
	case runnerErr = <-runnerDone:
		stopPlane()
		planeErr = <-planeDone
	case planeErr = <-planeDone:
		stopRunner()
		runnerErr = <-runnerDone
	}
	if runnerErr != nil {
		runnerErr = fmt.Errorf("runner: %w", runnerErr)
	}
	if planeErr != nil {
		planeErr = fmt.Errorf("control plane: %w", planeErr)
	}
	return errors.Join(runnerErr, planeErr)
}
