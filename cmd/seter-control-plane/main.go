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
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	"github.com/katl-dev/orchestrator/controlplane/merge"
	"github.com/katl-dev/orchestrator/controlplane/scope"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
	"google.golang.org/grpc"
)

type config struct {
	apiAddr         string
	metricsAddr     string
	webhookAddr     string
	githubClient    *github.Client
	pushTokens      *github.RunnerTokens
	webhookSecret   string
	storePath       string
	repository      string
	storeRecheck    time.Duration
	maintainerToken string
	runnerTokens    map[string]string
	// trustedAccounts are the maintainer's account IDs, whom admission trusts
	// beside the App.
	trustedAccounts []int64
}

// parseTrustedAccounts reads SETER_TRUSTED_ACCOUNTS: comma-separated account
// IDs, compared as numbers because a login can be renamed. An empty value
// trusts the App alone.
func parseTrustedAccounts(raw string) ([]int64, error) {
	if strings.TrimSpace(raw) == "" {
		return nil, nil
	}
	var ids []int64
	for _, field := range strings.Split(raw, ",") {
		id, err := strconv.ParseInt(strings.TrimSpace(field), 10, 64)
		if err != nil || id <= 0 {
			return nil, fmt.Errorf("SETER_TRUSTED_ACCOUNTS must be comma-separated positive account IDs, got %q", field)
		}
		ids = append(ids, id)
	}
	return ids, nil
}

func envDefault(name, fallback string) string {
	if value, ok := os.LookupEnv(name); ok {
		return value
	}
	return fallback
}

func (cfg *config) addStoreFlags(flags *flag.FlagSet) {
	flags.StringVar(&cfg.storePath, "store-path", envDefault("SETER_STORE_PATH", "/data/seter.db"), "SQLite database file")
	flags.StringVar(&cfg.repository, "repository", envDefault("SETER_REPOSITORY", ""), "target GitHub repository (owner/name)")
}

func (cfg config) validateStore() error {
	if cfg.storePath == "" {
		return errors.New("--store-path must not be empty")
	}
	owner, name, _ := strings.Cut(cfg.repository, "/")
	invalidChar := func(c rune) bool {
		return (c < 'A' || c > 'Z') && (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-'
	}
	if owner == "" || name == "" || name == "." || name == ".." ||
		strings.ContainsFunc(owner, invalidChar) ||
		strings.ContainsFunc(name, func(c rune) bool { return c != '.' && c != '_' && invalidChar(c) }) {
		return errors.New("--repository (or SETER_REPOSITORY) must be a GitHub repository in owner/name form")
	}
	return nil
}

func readConfig(args []string) (config, error) {
	cfg := config{storeRecheck: time.Minute}
	flags := flag.NewFlagSet("seter-control-plane", flag.ContinueOnError)
	flags.StringVar(&cfg.apiAddr, "api-addr", envDefault("SETER_API_ADDR", ":50051"), "gRPC API listen address")
	flags.StringVar(&cfg.metricsAddr, "metrics-addr", envDefault("SETER_METRICS_ADDR", ":9090"), "HTTP metrics listen address")
	flags.StringVar(&cfg.webhookAddr, "webhook-addr", envDefault("SETER_WEBHOOK_ADDR", ":8080"), "HTTP GitHub webhook listen address")
	cfg.addStoreFlags(flags)
	if err := flags.Parse(args); err != nil {
		return config{}, err
	}
	if flags.NArg() != 0 {
		return config{}, errors.New("positional arguments are not allowed")
	}
	for _, name := range []string{"api-addr", "metrics-addr", "webhook-addr"} {
		if flags.Lookup(name).Value.String() == "" {
			return config{}, fmt.Errorf("--%s must not be empty", name)
		}
	}
	if err := cfg.validateStore(); err != nil {
		return config{}, err
	}

	appID, privateKey := os.Getenv("SETER_GITHUB_APP_ID"), os.Getenv("SETER_GITHUB_APP_PRIVATE_KEY")
	cfg.webhookSecret = os.Getenv("SETER_WEBHOOK_SECRET")
	if appID != "" || privateKey != "" || cfg.webhookSecret != "" {
		if appID == "" || privateKey == "" || cfg.webhookSecret == "" {
			return config{}, errors.New("set SETER_GITHUB_APP_ID, SETER_GITHUB_APP_PRIVATE_KEY and SETER_WEBHOOK_SECRET together")
		}
		client, err := github.NewClient("", cfg.repository, appID, []byte(privateKey))
		if err != nil {
			return config{}, err
		}
		cfg.githubClient = client
	}

	trusted, err := parseTrustedAccounts(os.Getenv("SETER_TRUSTED_ACCOUNTS"))
	if err != nil {
		return config{}, err
	}
	cfg.trustedAccounts = trusted

	runnerAppID, runnerAppKey := os.Getenv("SETER_GITHUB_RUNNER_APP_ID"), os.Getenv("SETER_GITHUB_RUNNER_APP_PRIVATE_KEY")
	if runnerAppID != "" || runnerAppKey != "" {
		if runnerAppID == "" || runnerAppKey == "" {
			return config{}, errors.New("set SETER_GITHUB_RUNNER_APP_ID and SETER_GITHUB_RUNNER_APP_PRIVATE_KEY together")
		}
		tokens, err := github.NewRunnerTokens("", cfg.repository, runnerAppID, []byte(runnerAppKey))
		if err != nil {
			return config{}, err
		}
		cfg.pushTokens = tokens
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
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := dispatch(ctx, os.Args[1:], log)
	stop()
	if err != nil && !errors.Is(err, flag.ErrHelp) {
		log.Error("control plane failed", "error", err)
		os.Exit(1)
	}
}

func dispatch(ctx context.Context, args []string, log *slog.Logger) error {
	if len(args) > 0 && args[0] == "store" {
		if len(args) < 2 || args[1] != "init" {
			return errors.New("expected store init")
		}
		return initStore(ctx, args[2:])
	}
	cfg, err := readConfig(args)
	if err != nil {
		return err
	}
	return run(ctx, cfg, log)
}

func initStore(ctx context.Context, args []string) error {
	var cfg config
	flags := flag.NewFlagSet("seter-control-plane store init", flag.ContinueOnError)
	cfg.addStoreFlags(flags)
	replace := flags.Bool("replace", false, "set a held store aside before creating a new one")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 {
		return errors.New("positional arguments are not allowed")
	}
	if err := cfg.validateStore(); err != nil {
		return err
	}

	result, err := controlplane.Init(ctx, cfg.storePath, cfg.repository, *replace)
	if err != nil {
		return err
	}
	fmt.Printf("Initialised store %s for %s at %s\n", result.Identity.StoreID, result.Identity.Repository, cfg.storePath)
	if result.SetAside != "" {
		fmt.Printf("Previous store set aside at %s\n", result.SetAside)
	}
	return nil
}

type readiness struct {
	mu     sync.Mutex
	store  *controlplane.Store
	reason error
}

func (r *readiness) set(store *controlplane.Store, reason error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.store = store
	r.reason = reason
}

func (r *readiness) check() error {
	_, err := r.current()
	return err
}

func (r *readiness) current() (*controlplane.Store, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.store, r.reason
}

func (r *readiness) serveHTTP(w http.ResponseWriter, _ *http.Request) {
	if err := r.check(); err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	_, _ = fmt.Fprintln(w, "ready")
}

func waitForStore(ctx context.Context, cfg config, ready *readiness, log *slog.Logger) *controlplane.Store {
	for ctx.Err() == nil {
		store, err := controlplane.Open(ctx, cfg.storePath, cfg.repository)
		if err == nil {
			identity := store.Identity()
			log.Info("store in use", "store_id", identity.StoreID, "repository", identity.Repository,
				"latest_recorded_at", identity.LatestRecordedAt.Format(time.RFC3339Nano))
			return store
		}
		ready.set(nil, err)
		log.Error("store not in use", "reason", err)
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(cfg.storeRecheck):
		}
	}
	return nil
}

func run(ctx context.Context, cfg config, log *slog.Logger) (err error) {
	ready := readiness{reason: errors.New("store not checked yet")}
	var leases atomic.Pointer[controlplane.Leases]
	var options []apiserver.Option
	if cfg.pushTokens != nil {
		options = append(options, apiserver.WithPushTokens(cfg.pushTokens.Token))
	}
	api, err := apiserver.NewServer(cfg.maintainerToken, cfg.runnerTokens, ready.current, leases.Load, options...)
	if err != nil {
		return err
	}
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
	webhookListener, err := net.Listen("tcp", cfg.webhookAddr)
	if err != nil {
		return fmt.Errorf("bind webhook: %w", err)
	}
	defer func() { _ = webhookListener.Close() }()

	var cache *github.Cache
	var settings *github.Settings
	var measureLoop atomic.Pointer[controlplane.MeasuresLoop]
	// The brief builders read the admitter once they exist (#32).
	var admitter atomic.Pointer[admission.Admitter]
	if cfg.githubClient == nil {
		log.Warn("GitHub App credentials are unset")
	} else {
		cache = github.NewCache(cfg.githubClient, func(n int) {
			if store, err := ready.current(); err == nil {
				store.Requeue(controlplane.IssueKey(n), controlplane.ScopeKey)
			}
		}, func(data []byte, commit string) error {
			store, err := ready.current()
			if err != nil {
				return err
			}
			return store.RecordTarget(data, commit)
		})
		if cfg.pushTokens != nil {
			settings = github.NewSettings(cfg.githubClient, cfg.pushTokens)
		} else {
			log.Info("skip GitHub repository settings check without a runner App")
		}
	}
	webhookHandler := github.NewWebhook(cache, cfg.webhookSecret, webhookCallbacks(&ready, &measureLoop, log))
	webhook := &http.Server{Handler: webhookHandler, ReadHeaderTimeout: 5 * time.Second}

	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", ready.serveHTTP)
	exporter := measures.NewExporter()
	mux.Handle("/", exporter.Handler())
	metrics := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	apiDone := make(chan error, 1)
	metricsDone := make(chan error, 1)
	webhookDone := make(chan error, 1)
	go func() { apiDone <- api.Serve(apiListener) }()
	go func() { metricsDone <- metrics.Serve(metricsListener) }()
	go func() { webhookDone <- webhook.Serve(webhookListener) }()
	log.Info("control plane listening", "api_addr", apiListener.Addr().String(),
		"metrics_addr", metricsListener.Addr().String(), "webhook_addr", webhookListener.Addr().String())

	checkCtx, stopChecking := context.WithCancel(ctx)
	storeDone := make(chan *controlplane.Store, 1)
	controllerDone := make(chan error, 1)
	go func() {
		var store *controlplane.Store
		defer func() { storeDone <- store }()
		var resyncs sync.WaitGroup
		defer resyncs.Wait()
		if settings != nil {
			resyncs.Go(func() { settings.Run(checkCtx, log) })
		}
		store = waitForStore(checkCtx, cfg, &ready, log)
		if store == nil {
			return
		}
		active := controlplane.NewLeases(store, controlplane.LeaseConfig{})
		controller, err := controlplane.NewRunnerController(store, active)
		if err != nil {
			ready.set(nil, err)
			controllerDone <- err
			return
		}
		leases.Store(active)
		go func() {
			controller.Run(checkCtx)
			controllerDone <- nil
		}()
		if cache != nil {
			issueAdmitter := admission.New(cache, cfg.githubClient, heads.New(store, cfg.githubClient), cfg.trustedAccounts)
			admitter.Store(issueAdmitter)
			scopeController, err := scope.NewController(store, cache, issueAdmitter, cfg.githubClient)
			if err != nil {
				log.Error("start Scope controller", "error", err)
			} else {
				scopeDone := make(chan struct{})
				go func() {
					defer close(scopeDone)
					scopeController.Run(checkCtx)
				}()
				defer func() { <-scopeDone }()
			}
			workItems, err := workitem.NewController(store, active, cfg.githubClient, cache, issueAdmitter)
			if err != nil {
				log.Error("start WorkItem controller", "error", err)
			} else {
				workItemsDone := make(chan struct{})
				go func() {
					defer close(workItemsDone)
					workItems.Run(checkCtx)
				}()
				defer func() { <-workItemsDone }()
			}
			holds, err := decisions.New(store, decisions.NewAppGitHub(cfg.githubClient, workitem.Branch), nil, decisions.Config{Prefix: issues.ToolPrefix})
			if err != nil {
				log.Error("start decisions service", "error", err)
			} else {
				merges, err := merge.NewController(store, cfg.githubClient, holds, workitem.MergeReadiness(store, cfg.githubClient, cache))
				if err != nil {
					log.Error("start Merge controller", "error", err)
				} else {
					resyncs.Go(func() { merges.Run(checkCtx) })
				}
			}
		}
		// Merged PRs and issue states are available once the control plane reads GitHub (#27).
		loop, err := controlplane.NewMeasuresLoop(store, exporter, nil)
		if err != nil {
			log.Error("start budget measures", "error", err)
		} else {
			measureLoop.Store(loop)
		}
		// Advertise readiness only after Sync can use the active leases.
		ready.set(store, nil)
		if cache != nil {
			resyncs.Go(func() { cache.Run(checkCtx, log) })
		}
		if loop != nil {
			loop.Run(checkCtx)
		}
	}()
	defer func() {
		if store := <-storeDone; store != nil {
			err = errors.Join(err, <-controllerDone, store.Close())
		}
	}()

	var apiErr, metricsErr, webhookErr error
	select {
	case <-ctx.Done():
	case apiErr = <-apiDone:
		apiDone = nil
	case metricsErr = <-metricsDone:
		metricsDone = nil
	case webhookErr = <-webhookDone:
		webhookDone = nil
	}
	stopChecking()

	// The servers drain within the same grace period. Stop also unblocks
	// Serve if an API connection is still open at the deadline.
	grace, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	apiDrained := make(chan struct{})
	go func() {
		api.GracefulStop()
		close(apiDrained)
	}()
	webhookDrained := make(chan error, 1)
	go func() { webhookDrained <- drainHTTP(grace, webhook) }()
	shutdownErr := errors.Join(drainHTTP(grace, metrics), <-webhookDrained)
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
	if webhookDone != nil {
		webhookErr = <-webhookDone
	}
	if apiErr != nil && !errors.Is(apiErr, grpc.ErrServerStopped) {
		shutdownErr = errors.Join(shutdownErr, fmt.Errorf("serve API: %w", apiErr))
	}
	if metricsErr != nil && !errors.Is(metricsErr, http.ErrServerClosed) {
		shutdownErr = errors.Join(shutdownErr, fmt.Errorf("serve metrics: %w", metricsErr))
	}
	if webhookErr != nil && !errors.Is(webhookErr, http.ErrServerClosed) {
		shutdownErr = errors.Join(shutdownErr, fmt.Errorf("serve webhook: %w", webhookErr))
	}
	return shutdownErr
}

func webhookCallbacks(ready *readiness, measureLoop *atomic.Pointer[controlplane.MeasuresLoop], log *slog.Logger) github.WebhookCallbacks {
	return github.WebhookCallbacks{
		PRChanged: func() {
			if loop := measureLoop.Load(); loop != nil {
				loop.Changed()
			}
		},
		BranchPushed: func(branch string) {
			store, err := ready.current()
			if err != nil {
				return
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if err := store.RequeueHeadWaits(ctx, branch); err != nil {
				log.Warn("requeue items waiting on a branch", "branch", branch, "error", err)
			}
		},
		PullRequest: func(branch string) {
			issue, ok := workitem.BranchIssue(branch)
			if !ok {
				return
			}
			if store, err := ready.current(); err == nil {
				store.Requeue(controlplane.IssueKey(issue))
			}
		},
		MergeGroup: func(ctx context.Context) {
			store, err := ready.current()
			if err != nil {
				return
			}
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := merge.RequeueEntries(ctx, store); err != nil {
				log.Warn("requeue merge queue entries", "error", err)
			}
		},
	}
}

func drainHTTP(ctx context.Context, server *http.Server) error {
	if err := server.Shutdown(ctx); err != nil {
		return server.Close()
	}
	return nil
}
