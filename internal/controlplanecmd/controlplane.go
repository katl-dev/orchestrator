package controlplanecmd

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/admission"
	"github.com/katl-dev/orchestrator/controlplane/ask"
	"github.com/katl-dev/orchestrator/controlplane/budget"
	"github.com/katl-dev/orchestrator/controlplane/decisions"
	"github.com/katl-dev/orchestrator/controlplane/filing"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/controlplane/heads"
	"github.com/katl-dev/orchestrator/controlplane/merge"
	"github.com/katl-dev/orchestrator/controlplane/release"
	"github.com/katl-dev/orchestrator/controlplane/scope"
	"github.com/katl-dev/orchestrator/controlplane/steering"
	"github.com/katl-dev/orchestrator/controlplane/tracker"
	"github.com/katl-dev/orchestrator/controlplane/workitem"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/buildidentity"
	"github.com/katl-dev/orchestrator/internal/githubrepo"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/measures"
)

// Config holds the inputs for a control plane instance.
type Config struct {
	Build           string
	Fixes           []controlplane.InstalledFix
	APIAddr         string
	MetricsAddr     string
	WebhookAddr     string
	githubClient    *github.Client
	pushTokens      *github.RunnerTokens
	webhookSecret   string
	StorePath       string
	Repository      string
	storeRecheck    time.Duration
	worldHold       time.Duration
	MaintainerToken string
	RunnerTokens    map[string]string
	agents          *agent.Config
	// trustedAccounts are the maintainer's account IDs, whom admission trusts
	// beside the App.
	trustedAccounts []int64

	// OnReady observes the active store and lease service. It must return promptly.
	OnReady func(*controlplane.Store, *controlplane.Leases)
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

func envDefault(lookup func(string) (string, bool), name, fallback string) string {
	if value, ok := lookup(name); ok {
		return value
	}
	return fallback
}

func (cfg *Config) addStoreFlags(flags *flag.FlagSet, lookup func(string) (string, bool)) {
	flags.StringVar(&cfg.StorePath, "store-path", envDefault(lookup, "SETER_STORE_PATH", "/data/seter.db"), "SQLite database file")
	flags.StringVar(&cfg.Repository, "repository", envDefault(lookup, "SETER_REPOSITORY", ""), "target GitHub repository (owner/name)")
}

func validateStore(path, repository string) error {
	if path == "" {
		return errors.New("--store-path must not be empty")
	}
	if _, _, ok := githubrepo.Split(repository); !ok {
		return errors.New("--repository (or SETER_REPOSITORY) must be a GitHub repository in owner/name form")
	}
	return nil
}

// ReadConfig reads command flags and environment defaults. An empty
// githubBaseURL selects the default GitHub API endpoint.
func ReadConfig(args []string, lookup func(string) (string, bool), githubBaseURL string) (Config, error) {
	cfg := Config{storeRecheck: time.Minute}
	flags := flag.NewFlagSet("seter-control-plane", flag.ContinueOnError)
	flags.StringVar(&cfg.APIAddr, "api-addr", envDefault(lookup, "SETER_API_ADDR", ":50051"), "gRPC API listen address (TCP or unix:/absolute/path)")
	flags.StringVar(&cfg.MetricsAddr, "metrics-addr", envDefault(lookup, "SETER_METRICS_ADDR", ":9090"), "HTTP metrics listen address")
	flags.StringVar(&cfg.WebhookAddr, "webhook-addr", envDefault(lookup, "SETER_WEBHOOK_ADDR", ":8080"), "HTTP GitHub webhook listen address (empty disables webhooks)")
	var rawWorldHold string
	flags.StringVar(&rawWorldHold, "world-hold", envDefault(lookup, "SETER_WORLD_HOLD", "2h"), "how long the runner keeps a failed journey's world for the Journey judge")
	cfg.addStoreFlags(flags, lookup)
	if err := flags.Parse(args); err != nil {
		return Config{}, err
	}
	if flags.NArg() != 0 {
		return Config{}, errors.New("positional arguments are not allowed")
	}
	for _, name := range []string{"api-addr", "metrics-addr"} {
		if flags.Lookup(name).Value.String() == "" {
			return Config{}, fmt.Errorf("--%s must not be empty", name)
		}
	}
	if err := validateStore(cfg.StorePath, cfg.Repository); err != nil {
		return Config{}, err
	}
	worldHold, err := time.ParseDuration(rawWorldHold)
	if err != nil || worldHold < time.Millisecond {
		return Config{}, fmt.Errorf("--world-hold (or SETER_WORLD_HOLD) must be a Go duration of at least 1ms, got %q", rawWorldHold)
	}
	cfg.worldHold = worldHold
	if raw, ok := lookup("SETER_FIXES"); ok {
		cfg.Fixes, err = controlplane.ParseInstalledFixes(raw)
		if err != nil {
			return Config{}, fmt.Errorf("SETER_FIXES: %w", err)
		}
	}

	appID, _ := lookup("SETER_GITHUB_APP_ID")
	privateKey, _ := lookup("SETER_GITHUB_APP_PRIVATE_KEY")
	webhookSecret, secretSet := lookup("SETER_WEBHOOK_SECRET")
	if cfg.WebhookAddr == "" && secretSet {
		return Config{}, errors.New("unset SETER_WEBHOOK_SECRET when the webhook listen address is empty")
	}
	cfg.webhookSecret = webhookSecret
	if appID != "" || privateKey != "" || cfg.webhookSecret != "" {
		switch {
		case cfg.WebhookAddr != "" && (appID == "" || privateKey == "" || cfg.webhookSecret == ""):
			return Config{}, errors.New("set SETER_GITHUB_APP_ID, SETER_GITHUB_APP_PRIVATE_KEY and SETER_WEBHOOK_SECRET together")
		case appID == "" || privateKey == "":
			return Config{}, errors.New("set SETER_GITHUB_APP_ID and SETER_GITHUB_APP_PRIVATE_KEY together")
		}
		client, err := github.NewClient(githubBaseURL, cfg.Repository, appID, []byte(privateKey))
		if err != nil {
			return Config{}, err
		}
		cfg.githubClient = client
	}

	trustedAccounts, _ := lookup("SETER_TRUSTED_ACCOUNTS")
	trusted, err := parseTrustedAccounts(trustedAccounts)
	if err != nil {
		return Config{}, err
	}
	cfg.trustedAccounts = trusted

	runnerAppID, _ := lookup("SETER_GITHUB_RUNNER_APP_ID")
	runnerAppKey, _ := lookup("SETER_GITHUB_RUNNER_APP_PRIVATE_KEY")
	if runnerAppID != "" || runnerAppKey != "" {
		if runnerAppID == "" || runnerAppKey == "" {
			return Config{}, errors.New("set SETER_GITHUB_RUNNER_APP_ID and SETER_GITHUB_RUNNER_APP_PRIVATE_KEY together")
		}
		tokens, err := github.NewRunnerTokens(githubBaseURL, cfg.Repository, runnerAppID, []byte(runnerAppKey))
		if err != nil {
			return Config{}, err
		}
		cfg.pushTokens = tokens
	}

	cfg.MaintainerToken, _ = lookup("SETER_MAINTAINER_TOKEN")
	cfg.RunnerTokens = make(map[string]string)
	if raw, ok := lookup("SETER_RUNNER_TOKENS"); ok {
		var tokens map[string]*string
		invalid := errors.New("SETER_RUNNER_TOKENS must be a JSON object mapping runner names to strings")
		if err := json.Unmarshal([]byte(raw), &tokens); err != nil || tokens == nil {
			return Config{}, invalid
		}
		for name, token := range tokens {
			if token == nil {
				return Config{}, invalid
			}
			cfg.RunnerTokens[name] = *token
		}
	}
	cfg.agents, err = agent.CommittedConfig()
	if err != nil {
		return Config{}, err
	}
	cfg.Build = buildidentity.Running()
	return cfg, nil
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

func waitForStore(ctx context.Context, cfg Config, ready *readiness, log *slog.Logger) *controlplane.Store {
	for ctx.Err() == nil {
		store, err := controlplane.Open(ctx, cfg.StorePath, cfg.Repository)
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

// Run serves the control plane until the context ends or a server fails.
func Run(ctx context.Context, cfg Config, log *slog.Logger) error {
	return run(ctx, cfg, log, net.Listen)
}

func newDecisionServices(store *controlplane.Store, cfg Config, cache *github.Cache, log *slog.Logger) (*decisions.Decisions, *budget.Budget, *controlplane.Leases, error) {
	var holds *decisions.Decisions
	var budgetConfig budget.Config
	if cache != nil {
		service, err := decisions.New(store, decisions.NewAppGitHub(cfg.githubClient, workitem.Branch), nil, decisions.Config{Prefix: issues.ToolPrefix})
		if err != nil {
			log.Error("start decisions service", "error", err)
		} else {
			holds = service
			budgetConfig.SpendTerms = workitem.SpendTerms(store, cache)
		}
	}
	pacing, err := budget.New(store, cfg.agents, holds, budgetConfig)
	if err != nil {
		return nil, nil, nil, err
	}
	active := controlplane.NewLeases(store, controlplane.LeaseConfig{
		ControlPlaneBuild: cfg.Build,
		WorldHold:         cfg.worldHold,
		Admit:             pacing.Admits,
		SpendTerms:        budgetConfig.SpendTerms,
		ReadingsDue:       pacing.ReadingsDue,
		RecordReading:     pacing.RecordReading,
		Rate:              pacing.UsageRate,
	})
	if holds != nil {
		holds.SetAsker(ask.New(store, active, pacing))
	}
	return holds, pacing, active, nil
}

func run(ctx context.Context, cfg Config, log *slog.Logger, listen func(network, address string) (net.Listener, error)) (err error) {
	ready := readiness{reason: errors.New("store not checked yet")}
	var leases atomic.Pointer[controlplane.Leases]
	// The brief builders read the admitter once they exist (#32).
	var admitter atomic.Pointer[admission.Admitter]
	var trackerReader atomic.Pointer[tracker.Reader]
	var issueSteering atomic.Pointer[steering.Steering]
	var currentBudget atomic.Pointer[budget.Budget]
	exporter := measures.NewExporter()
	options := []apiserver.Option{
		apiserver.WithTracker(trackerReader.Load),
		apiserver.WithBudget(currentBudget.Load),
		apiserver.WithMeasures(exporter),
		apiserver.WithSteering(issueSteering.Load),
	}
	if cfg.pushTokens != nil {
		options = append(options, apiserver.WithPushTokens(cfg.pushTokens.Token))
	}
	api, err := apiserver.NewServer(cfg.MaintainerToken, cfg.RunnerTokens, ready.current, leases.Load, options...)
	if err != nil {
		return err
	}
	// The injected listen covers TCP; a Unix socket address goes to apitransport.
	var apiListener net.Listener
	if apitransport.IsUnixAddress(cfg.APIAddr) {
		apiListener, err = apitransport.Listen(cfg.APIAddr)
	} else {
		apiListener, err = listen("tcp", cfg.APIAddr)
	}
	if err != nil {
		return fmt.Errorf("bind API: %w", err)
	}
	defer func() { _ = apiListener.Close() }()
	metricsListener, err := listen("tcp", cfg.MetricsAddr)
	if err != nil {
		return fmt.Errorf("bind metrics: %w", err)
	}
	defer func() { _ = metricsListener.Close() }()
	var webhookListener net.Listener
	if cfg.WebhookAddr != "" {
		webhookListener, err = listen("tcp", cfg.WebhookAddr)
		if err != nil {
			return fmt.Errorf("bind webhook: %w", err)
		}
		defer func() { _ = webhookListener.Close() }()
	}

	var cache *github.Cache
	var settings *github.Settings
	var measureLoop atomic.Pointer[controlplane.MeasuresLoop]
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
	mux := http.NewServeMux()
	mux.HandleFunc("GET /readyz", ready.serveHTTP)
	mux.Handle("/", exporter.Handler())
	metrics := &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
	apiDone := make(chan error, 1)
	metricsDone := make(chan error, 1)
	go func() { apiDone <- api.Serve(apiListener) }()
	go func() { metricsDone <- metrics.Serve(metricsListener) }()
	addresses := []any{"api_addr", apitransport.ListenerAddress(apiListener), "metrics_addr", metricsListener.Addr().String()}
	var webhook *http.Server
	var webhookDone <-chan error
	if webhookListener != nil {
		handler := github.NewWebhook(cache, cfg.webhookSecret, webhookCallbacks(&ready, &measureLoop, log))
		webhook = &http.Server{Handler: handler, ReadHeaderTimeout: 5 * time.Second}
		done := make(chan error, 1)
		go func() { done <- webhook.Serve(webhookListener) }()
		webhookDone = done
		addresses = append(addresses, "webhook_addr", webhookListener.Addr().String())
	}
	log.Info("control plane listening", addresses...)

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
		holds, pacing, active, err := newDecisionServices(store, cfg, cache, log)
		if err != nil {
			ready.set(nil, err)
			controllerDone <- err
			return
		}
		controller, err := controlplane.NewRunnerController(store, active)
		if err != nil {
			ready.set(nil, err)
			controllerDone <- err
			return
		}
		leases.Store(active)
		currentBudget.Store(pacing)
		resyncs.Go(func() { pacing.Run(checkCtx) })
		go func() {
			controller.Run(checkCtx)
			controllerDone <- nil
		}()
		if cache != nil {
			issueAdmitter := admission.New(cache, cfg.githubClient, heads.New(store, cfg.githubClient), cfg.trustedAccounts)
			issueSteering.Store(steering.New(cfg.githubClient, cache, issueAdmitter))
			admitter.Store(issueAdmitter)
			reader := tracker.New(cfg.githubClient, cache, issueAdmitter, store, workitem.NewTrackerRecords(store), func() {
				wakeMeasures(&measureLoop)
			})
			trackerReader.Store(reader)
			scopeController, err := scope.NewController(store, cache, issueAdmitter, cfg.githubClient, workitem.Branch)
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
			if holds != nil {
				filer, err := filing.New(store, cfg.githubClient, cache, issueAdmitter, holds, filing.Config{})
				if err != nil {
					log.Error("start filing service", "error", err)
				} else {
					releases, err := release.NewController(store, cache, cfg.githubClient, issueAdmitter, holds, active, pacing, filer, workitem.Branch)
					if err != nil {
						log.Error("start Release controller", "error", err)
					} else {
						resyncs.Go(func() { releases.Run(checkCtx) })
					}
				}
				workItems, err := workitem.NewController(store, active, pacing, cfg.githubClient, cache, issueAdmitter, holds, filer)
				if err != nil {
					log.Error("start WorkItem controller", "error", err)
				} else {
					resyncs.Go(func() { workItems.Run(checkCtx) })
				}
				reviews, err := workitem.NewReviewController(store, active, pacing, cfg.githubClient, cache, issueAdmitter, filer)
				if err != nil {
					log.Error("start Review controller", "error", err)
				} else {
					resyncs.Go(func() { reviews.Run(checkCtx) })
				}
				merges, err := merge.NewController(store, cfg.githubClient, holds, workitem.MergeReadiness(store, cfg.githubClient, cache))
				if err != nil {
					log.Error("start Merge controller", "error", err)
				} else {
					resyncs.Go(func() { merges.Run(checkCtx) })
				}
			}
		}
		var reviewSource func(context.Context) (measures.ReviewRecords, error)
		if reader := trackerReader.Load(); reader != nil {
			reviewSource = workitem.ReviewMeasures(store, reader)
		}
		loop, err := controlplane.NewMeasuresLoop(store, exporter, nil, workitem.MergeMeasures(store), reviewSource)
		if err != nil {
			log.Error("start budget measures", "error", err)
		} else {
			measureLoop.Store(loop)
		}
		if reader := trackerReader.Load(); reader != nil {
			resyncs.Go(func() { reader.Run(checkCtx, log) })
		}
		// Advertise readiness only after Sync can use the active leases.
		ready.set(store, nil)
		if cfg.OnReady != nil {
			cfg.OnReady(store, active)
		}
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
	var webhookDrained chan error
	if webhook != nil {
		webhookDrained = make(chan error, 1)
		go func() { webhookDrained <- drainHTTP(grace, webhook) }()
	}
	shutdownErr := drainHTTP(grace, metrics)
	if webhookDrained != nil {
		shutdownErr = errors.Join(shutdownErr, <-webhookDrained)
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

func wakeMeasures(measureLoop *atomic.Pointer[controlplane.MeasuresLoop]) {
	if loop := measureLoop.Load(); loop != nil {
		loop.Changed()
	}
}

func webhookCallbacks(ready *readiness, measureLoop *atomic.Pointer[controlplane.MeasuresLoop], log *slog.Logger) github.WebhookCallbacks {
	requeue := func(run func(context.Context, *controlplane.Store) error, warning string) func(context.Context) {
		return func(ctx context.Context) {
			store, err := ready.current()
			if err != nil {
				return
			}
			ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
			defer cancel()
			if err := run(ctx, store); err != nil {
				log.Warn(warning, "error", err)
			}
		}
	}
	return github.WebhookCallbacks{
		PRChanged: func() { wakeMeasures(measureLoop) },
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
		MergeGroup:  requeue(merge.RequeueEntries, "requeue merge queue entries"),
		WorkflowRun: requeue(release.RequeueRuns, "requeue release with unfinished workflow runs"),
	}
}

func drainHTTP(ctx context.Context, server *http.Server) error {
	if err := server.Shutdown(ctx); err != nil {
		return server.Close()
	}
	return nil
}
