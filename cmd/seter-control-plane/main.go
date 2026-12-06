package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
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
	apiAddr         string
	metricsAddr     string
	storePath       string
	maintainerToken string
	runnerTokens    map[string]string
}

func envDefault(name, fallback string) string {
	if value, ok := os.LookupEnv(name); ok {
		return value
	}
	return fallback
}

func readConfig(args []string) (config, error) {
	var cfg config
	flags := flag.NewFlagSet("seter-control-plane", flag.ContinueOnError)
	flags.StringVar(&cfg.apiAddr, "api-addr", envDefault("SETER_API_ADDR", ":50051"), "gRPC API listen address")
	flags.StringVar(&cfg.metricsAddr, "metrics-addr", envDefault("SETER_METRICS_ADDR", ":9090"), "HTTP metrics listen address")
	flags.StringVar(&cfg.storePath, "store-path", envDefault("SETER_STORE_PATH", "/data/seter.db"), "SQLite database file")
	if err := flags.Parse(args); err != nil {
		return config{}, err
	}
	if flags.NArg() != 0 {
		return config{}, errors.New("positional arguments are not allowed")
	}
	for _, name := range []string{"api-addr", "metrics-addr", "store-path"} {
		if flags.Lookup(name).Value.String() == "" {
			return config{}, fmt.Errorf("--%s must not be empty", name)
		}
	}

	cfg.maintainerToken = os.Getenv("SETER_MAINTAINER_TOKEN")
	cfg.runnerTokens = make(map[string]string)
	if raw, ok := os.LookupEnv("SETER_RUNNER_TOKENS"); ok {
		var tokens map[string]*string
		invalid := errors.New("SETER_RUNNER_TOKENS must be a JSON object mapping runner names to strings")
		if err := json.Unmarshal([]byte(raw), &tokens); err != nil || tokens == nil {
			return config{}, invalid
		}
		for name, token := range tokens {
			if token == nil {
				return config{}, invalid
			}
			cfg.runnerTokens[name] = *token
		}
	}
	return cfg, nil
}

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	cfg, err := readConfig(os.Args[1:])
	if errors.Is(err, flag.ErrHelp) {
		return
	}
	if err == nil {
		ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
		err = run(ctx, cfg, log)
		stop()
	}
	if err != nil {
		log.Error("control plane failed", "error", err)
		os.Exit(1)
	}
}

func run(ctx context.Context, cfg config, log *slog.Logger) (err error) {
	api, err := apiserver.NewServer(cfg.maintainerToken, cfg.runnerTokens)
	if err != nil {
		return err
	}
	store, err := controlplane.Open(ctx, cfg.storePath)
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { err = errors.Join(err, store.Close()) }()

	apiListener, err := net.Listen("tcp", cfg.apiAddr)
	if err != nil {
		return fmt.Errorf("bind API: %w", err)
	}
	defer func() { _ = apiListener.Close() }()
	metricsListener, err := net.Listen("tcp", cfg.metricsAddr)
	if err != nil {
		return fmt.Errorf("bind metrics: %w", err)
	}
	defer func() { _ = metricsListener.Close() }()

	metrics := &http.Server{Handler: measures.NewExporter().Handler(), ReadHeaderTimeout: 5 * time.Second}
	log.Info("control plane listening", "api_addr", apiListener.Addr().String(), "metrics_addr", metricsListener.Addr().String())
	apiDone := make(chan error, 1)
	metricsDone := make(chan error, 1)
	go func() { apiDone <- api.Serve(apiListener) }()
	go func() { metricsDone <- metrics.Serve(metricsListener) }()

	var apiErr, metricsErr error
	select {
	case <-ctx.Done():
	case apiErr = <-apiDone:
		apiDone = nil
	case metricsErr = <-metricsDone:
		metricsDone = nil
	}

	// Both servers drain within the same grace period. Stop also unblocks
	// Serve if an API connection is still open at the deadline.
	grace, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	apiDrained := make(chan struct{})
	go func() {
		api.GracefulStop()
		close(apiDrained)
	}()
	shutdownErr := metrics.Shutdown(grace)
	if shutdownErr != nil {
		shutdownErr = metrics.Close()
	}
	select {
	case <-apiDrained:
	case <-grace.Done():
		api.Stop()
	}

	if apiDone != nil {
		apiErr = <-apiDone
	}
	if metricsDone != nil {
		metricsErr = <-metricsDone
	}
	if apiErr != nil && !errors.Is(apiErr, grpc.ErrServerStopped) {
		shutdownErr = errors.Join(shutdownErr, fmt.Errorf("serve API: %w", apiErr))
	}
	if metricsErr != nil && !errors.Is(metricsErr, http.ErrServerClosed) {
		shutdownErr = errors.Join(shutdownErr, fmt.Errorf("serve metrics: %w", metricsErr))
	}
	return shutdownErr
}
