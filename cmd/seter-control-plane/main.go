package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/measures"
	"google.golang.org/grpc"
)

type config struct {
	apiListen       string
	metricsListen   string
	storePath       string
	maintainerToken string
	runnerTokens    map[string]string
}

func envDefault(name, fallback string) string {
	if value, set := os.LookupEnv(name); set {
		return value
	}
	return fallback
}

func readConfig(args []string) (config, error) {
	var cfg config
	flags := flag.NewFlagSet("seter-control-plane", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.StringVar(&cfg.apiListen, "api-listen", envDefault("SETER_API_LISTEN", ":8080"), "API listen address")
	flags.StringVar(&cfg.metricsListen, "metrics-listen", envDefault("SETER_METRICS_LISTEN", ":9090"), "metrics listen address")
	flags.StringVar(&cfg.storePath, "store-path", envDefault("SETER_STORE_PATH", "/data/seter.db"), "SQLite store path")
	if err := flags.Parse(args); err != nil {
		return cfg, err
	}
	if flags.NArg() != 0 {
		return cfg, errors.New("unexpected positional arguments")
	}
	if cfg.apiListen == "" || cfg.metricsListen == "" || cfg.storePath == "" {
		return cfg, errors.New("API listen address, metrics listen address, and store path must be nonempty")
	}

	cfg.maintainerToken = os.Getenv("SETER_MAINTAINER_TOKEN")
	if raw, set := os.LookupEnv("SETER_RUNNER_TOKENS"); set {
		const invalidRunnerTokens = "SETER_RUNNER_TOKENS must be a JSON object mapping runner names to strings"
		var tokens map[string]*string
		if err := json.Unmarshal([]byte(raw), &tokens); err != nil || tokens == nil {
			return cfg, errors.New(invalidRunnerTokens)
		}
		cfg.runnerTokens = make(map[string]string, len(tokens))
		for name, token := range tokens {
			if token == nil {
				return cfg, errors.New(invalidRunnerTokens)
			}
			cfg.runnerTokens[name] = *token
		}
	}
	return cfg, nil
}

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := run(ctx, logger, os.Args[1:])
	stop()
	if err != nil {
		logger.Error("control plane failed", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, logger *slog.Logger, args []string) (err error) {
	cfg, err := readConfig(args)
	if err != nil {
		return fmt.Errorf("read configuration: %w", err)
	}
	api, err := apiserver.NewServer(cfg.maintainerToken, cfg.runnerTokens)
	if err != nil {
		return fmt.Errorf("configure API: %w", err)
	}
	store, err := controlplane.Open(ctx, cfg.storePath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() {
		if closeErr := store.Close(); closeErr != nil {
			err = errors.Join(err, fmt.Errorf("close store: %w", closeErr))
		}
	}()

	apiListener, err := net.Listen("tcp", cfg.apiListen)
	if err != nil {
		return fmt.Errorf("listen for API: %w", err)
	}
	defer func() { _ = apiListener.Close() }()
	metricsListener, err := net.Listen("tcp", cfg.metricsListen)
	if err != nil {
		return fmt.Errorf("listen for metrics: %w", err)
	}
	defer func() { _ = metricsListener.Close() }()

	metrics := &http.Server{
		Handler:           measures.NewExporter().Handler(),
		ReadHeaderTimeout: 5 * time.Second,
	}
	defer api.Stop()
	defer func() { _ = metrics.Close() }()

	// Both serving goroutines can report their result even on an early exit.
	apiResult := make(chan error, 1)
	metricsResult := make(chan error, 1)
	go func() { apiResult <- api.Serve(apiListener) }()
	go func() { metricsResult <- metrics.Serve(metricsListener) }()
	logger.Info("control plane started",
		"api_listen", apiListener.Addr().String(),
		"metrics_listen", metricsListener.Addr().String(),
	)

	select {
	case err := <-apiResult:
		return fmt.Errorf("serve API: %w", err)
	case err := <-metricsResult:
		return fmt.Errorf("serve metrics: %w", err)
	case <-ctx.Done():
	}

	// The HTTP and gRPC servers drain concurrently against one deadline.
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	apiStopped := make(chan struct{})
	go func() {
		api.GracefulStop()
		close(apiStopped)
	}()
	shutdownErr := metrics.Shutdown(shutdownCtx)
	if shutdownErr != nil {
		_ = metrics.Close()
	}
	select {
	case <-apiStopped:
	case <-shutdownCtx.Done():
		api.Stop()
	}

	if err := <-apiResult; err != nil && !errors.Is(err, grpc.ErrServerStopped) {
		return fmt.Errorf("serve API: %w", err)
	}
	if err := <-metricsResult; !errors.Is(err, http.ErrServerClosed) {
		return fmt.Errorf("serve metrics: %w", err)
	}
	if shutdownErr != nil && !errors.Is(shutdownErr, context.DeadlineExceeded) {
		return fmt.Errorf("shut down metrics: %w", shutdownErr)
	}
	return nil
}
