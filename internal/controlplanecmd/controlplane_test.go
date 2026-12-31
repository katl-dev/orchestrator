package controlplanecmd

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
)

// Deliberate duplication: runnercmd's runner_test.go has the same fixture
// lookup. Share it if another package needs the same test fixture.
func env(values map[string]string) func(string) (string, bool) {
	return func(name string) (string, bool) {
		value, ok := values[name]
		return value, ok
	}
}

func TestDefaultStorePath(t *testing.T) {
	cfg, err := ReadConfig(nil, env(map[string]string{"SETER_REPOSITORY": "o/r"}), "")
	if err != nil {
		t.Fatal(err)
	}
	if cfg.StorePath != "/data/seter.db" {
		t.Errorf("default store path = %q, want /data/seter.db", cfg.StorePath)
	}
}

// Treating an explicit empty value as unset silently accepts broken configuration.
func TestReadConfigRejectsEmptyValues(t *testing.T) {
	for name, want := range map[string]string{
		"SETER_STORE_PATH":    "--store-path must not be empty",
		"SETER_RUNNER_TOKENS": "SETER_RUNNER_TOKENS must be a JSON object",
	} {
		_, err := ReadConfig(nil, env(map[string]string{"SETER_REPOSITORY": "o/r", name: ""}), "")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s explicitly empty: error = %v, want %q", name, err, want)
		}
	}
}

func TestReadConfigRejectsInvalidWorldHold(t *testing.T) {
	const want = "--world-hold (or SETER_WORLD_HOLD) must be a Go duration of at least 1ms"
	for _, value := range []string{"0", "-1h", "two hours", "500us", "999us"} {
		lookup := env(map[string]string{"SETER_REPOSITORY": "o/r", "SETER_WORLD_HOLD": value})
		_, err := ReadConfig(nil, lookup, "")
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("SETER_WORLD_HOLD=%q gave error %v, want %q", value, err, want)
		}
	}
}

func TestReadConfigWorldHold(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		args  []string
		want  time.Duration
	}{
		{name: "default", want: 2 * time.Hour},
		{name: "environment", value: "90m", want: 90 * time.Minute},
		{name: "minimum", value: "1ms", want: time.Millisecond},
		{name: "flag overrides environment", value: "two hours", args: []string{"--world-hold", "30m"}, want: 30 * time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]string{"SETER_REPOSITORY": "o/r"}
			if tc.value != "" {
				values["SETER_WORLD_HOLD"] = tc.value
			}
			cfg, err := ReadConfig(tc.args, env(values), "")
			if err != nil {
				t.Fatal(err)
			}
			if cfg.worldHold != tc.want {
				t.Errorf("world hold = %v, want %v", cfg.worldHold, tc.want)
			}
		})
	}
}

func TestRepositoryRequired(t *testing.T) {
	for _, repository := range []string{"", "repo", "/repo", "owner/", "owner/repo/extra", "owner/re po"} {
		if _, err := ReadConfig(nil, env(map[string]string{"SETER_REPOSITORY": repository}), ""); err == nil || !strings.Contains(err.Error(), "owner/name") {
			t.Errorf("readConfig with repository %q = %v, want repository error", repository, err)
		}
	}
}

// Reject deployments that silently disable GitHub after a partial secret update.
func TestPartialGitHubCredentials(t *testing.T) {
	lookup := env(map[string]string{"SETER_REPOSITORY": "o/r", "SETER_GITHUB_APP_ID": "42"})
	if _, err := ReadConfig(nil, lookup, ""); err == nil || !strings.Contains(err.Error(), "together") {
		t.Fatalf("readConfig with only an App ID = %v, want partial credentials error", err)
	}
}

func appPrivateKey(t *testing.T) []byte {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
}

// A missing secret must fail configuration while the webhook address is enabled.
func TestWebhookCredentialModes(t *testing.T) {
	key := string(appPrivateKey(t))
	for _, tc := range []struct {
		name     string
		args     []string
		values   map[string]string
		wantAddr string
		wantErr  string
	}{
		{name: "disabled by environment", values: map[string]string{"SETER_WEBHOOK_ADDR": ""}},
		{name: "disabled by flag", args: []string{"--webhook-addr="}, values: map[string]string{"SETER_WEBHOOK_ADDR": ":8081"}},
		{name: "missing secret with default address", wantErr: "SETER_WEBHOOK_SECRET together"},
		{name: "enabled by flag", args: []string{"--webhook-addr=:8081"}, values: map[string]string{"SETER_WEBHOOK_ADDR": ""}, wantErr: "SETER_WEBHOOK_SECRET together"},
		{name: "secret with disabled address", values: map[string]string{"SETER_WEBHOOK_ADDR": "", "SETER_WEBHOOK_SECRET": "secret"}, wantErr: "unset SETER_WEBHOOK_SECRET"},
		{name: "empty secret with disabled address", values: map[string]string{"SETER_WEBHOOK_ADDR": "", "SETER_WEBHOOK_SECRET": ""}, wantErr: "unset SETER_WEBHOOK_SECRET"},
		{name: "secret with default address", values: map[string]string{"SETER_WEBHOOK_SECRET": "secret"}, wantAddr: ":8080"},
		{name: "partial App credentials with disabled address", values: map[string]string{"SETER_WEBHOOK_ADDR": "", "SETER_GITHUB_APP_PRIVATE_KEY": ""}, wantErr: "SETER_GITHUB_APP_PRIVATE_KEY together"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			values := map[string]string{"SETER_REPOSITORY": "o/r", "SETER_GITHUB_APP_ID": "42", "SETER_GITHUB_APP_PRIVATE_KEY": key}
			maps.Copy(values, tc.values)
			cfg, err := ReadConfig(tc.args, env(values), "")
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("ReadConfig error = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if cfg.WebhookAddr != tc.wantAddr || cfg.githubClient == nil {
				t.Fatalf("webhook address = %q, want %q, GitHub client present = %v", cfg.WebhookAddr, tc.wantAddr, cfg.githubClient != nil)
			}
		})
	}
}

func TestPartialRunnerAppCredentials(t *testing.T) {
	values := map[string]string{"SETER_REPOSITORY": "o/r", "SETER_GITHUB_RUNNER_APP_ID": "43"}
	lookup := env(values)
	if _, err := ReadConfig(nil, lookup, ""); err == nil || !strings.Contains(err.Error(), "together") {
		t.Fatalf("readConfig with only a runner App ID = %v, want partial credentials error", err)
	}
	values["SETER_GITHUB_RUNNER_APP_PRIVATE_KEY"] = "not a key"
	if _, err := ReadConfig(nil, lookup, ""); err == nil {
		t.Fatal("readConfig accepted a runner App key that is not an RSA PEM")
	}
}

type startLog struct {
	APIAddr          string  `json:"api_addr"`
	MetricsAddr      string  `json:"metrics_addr"`
	WebhookAddr      *string `json:"webhook_addr"`
	Message          string  `json:"msg"`
	Reason           string  `json:"reason"`
	StoreID          string  `json:"store_id"`
	Repository       string  `json:"repository"`
	LatestRecordedAt string  `json:"latest_recorded_at"`
}

func nextStartLog(t *testing.T, ctx context.Context, decoder *json.Decoder) startLog {
	t.Helper()
	type result struct {
		entry startLog
		err   error
	}
	decoded := make(chan result, 1)
	go func() {
		var next result
		next.err = decoder.Decode(&next.entry)
		decoded <- next
	}()
	select {
	case next := <-decoded:
		if next.err != nil {
			t.Fatalf("read startup log: %v", next.err)
		}
		return next.entry
	case <-ctx.Done():
		t.Fatalf("waiting for startup log: %v", ctx.Err())
		return startLog{}
	}
}

func listenerAddresses(t *testing.T, ctx context.Context, decoder *json.Decoder, wantWebhook bool) startLog {
	t.Helper()
	startup := nextStartLog(t, ctx, decoder)
	switch startup.Message {
	case "GitHub App credentials are unset", "skip GitHub repository settings check without a runner App":
		startup = nextStartLog(t, ctx, decoder)
	}
	if startup.Message != "control plane listening" || startup.APIAddr == "" || startup.MetricsAddr == "" {
		t.Fatalf("missing listener addresses in startup log: %+v", startup)
	}
	if wantWebhook {
		if startup.WebhookAddr == nil || *startup.WebhookAddr == "" {
			t.Fatal("startup log has no webhook address")
		}
	} else if startup.WebhookAddr != nil {
		t.Errorf("startup log names a disabled webhook address: %q", *startup.WebhookAddr)
	}
	return startup
}

func pingClient(t *testing.T, addr string) apiv1.APIClient {
	t.Helper()
	conn, err := grpc.NewClient("passthrough:///"+addr,
		grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithNoProxy(),
	)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return apiv1.NewAPIClient(conn)
}

func localHTTPClient(t *testing.T) *http.Client {
	t.Helper()
	client := &http.Client{Transport: &http.Transport{}}
	t.Cleanup(client.CloseIdleConnections)
	return client
}

// The listeners must stay up on a held store, and operator initialisation
// must open both gates without a restart.
func TestRunStoreReadiness(t *testing.T) {
	// A caller starting the control plane in-process supplies its own
	// configuration. Reading the process token would reject its API calls.
	t.Setenv("SETER_MAINTAINER_TOKEN", "process-token")
	for _, name := range []string{"missing", "garbage", "valid", "github configured"} {
		t.Run(name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			path := filepath.Join(t.TempDir(), "seter.db")
			cfg, err := ReadConfig(nil, env(map[string]string{
				"SETER_API_ADDR":         "127.0.0.1:0",
				"SETER_METRICS_ADDR":     "127.0.0.1:0",
				"SETER_WEBHOOK_ADDR":     "127.0.0.1:0",
				"SETER_STORE_PATH":       path,
				"SETER_REPOSITORY":       "o/r",
				"SETER_MAINTAINER_TOKEN": "maintainer-token",
			}), "")
			if err != nil {
				t.Fatal(err)
			}
			cfg.storeRecheck = 50 * time.Millisecond
			garbage := bytes.Repeat([]byte("x"), 4096)
			var initialized controlplane.InitResult
			var reason string
			switch name {
			case "missing":
				reason = controlplane.ErrStoreMissing.Error()
			case "garbage":
				if err := os.WriteFile(path, garbage, 0o600); err != nil {
					t.Fatal(err)
				}
				reason = controlplane.ErrStoreUnreadable.Error()
			case "valid", "github configured":
				var err error
				initialized, err = InitStore(ctx, path, "o/r", false)
				if err != nil {
					t.Fatal(err)
				}
			}
			if name == "github configured" {
				failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(http.StatusInternalServerError)
				}))
				t.Cleanup(failing.Close)
				cfg.githubClient, err = github.NewClient(failing.URL, cfg.Repository, "42", appPrivateKey(t))
				if err != nil {
					t.Fatal(err)
				}
			}

			reader, writer := io.Pipe()
			log := slog.New(slog.NewJSONHandler(writer, nil))
			done := make(chan error, 1)
			go func() { done <- Run(ctx, cfg, log) }()
			t.Cleanup(func() {
				_ = reader.Close()
				if err := <-done; err != nil {
					t.Errorf("run: %v", err)
				}
				_ = writer.Close()
			})

			decoder := json.NewDecoder(reader)
			startup := listenerAddresses(t, ctx, decoder, true)
			readyURL := "http://" + startup.MetricsAddr + "/readyz"
			httpClient := localHTTPClient(t)
			api := pingClient(t, startup.APIAddr)
			auth := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer maintainer-token")

			if reason != "" {
				requireHeldLog(t, nextStartLog(t, ctx, decoder), reason)
				waitForResource(t, ctx, httpClient, readyURL, http.StatusServiceUnavailable, reason)
				if _, err := api.Ping(auth, &apiv1.PingRequest{}); status.Code(err) != codes.Unavailable ||
					!strings.Contains(status.Convert(err).Message(), reason) {
					t.Fatalf("Ping on held store = %v, want Unavailable naming %q", err, reason)
				}
			}

			if name == "garbage" {
				for range 3 {
					requireHeldLog(t, nextStartLog(t, ctx, decoder), reason)
					waitForResource(t, ctx, httpClient, readyURL, http.StatusServiceUnavailable, reason)
				}
				data, err := os.ReadFile(path)
				if err != nil || !bytes.Equal(data, garbage) {
					t.Fatalf("garbage store changed after rechecks: %v", err)
				}
				assertNoFile(t, path+".replaced")
				return
			}

			if name == "missing" {
				assertNoFile(t, path)
				var err error
				initialized, err = InitStore(ctx, path, "o/r", false)
				if err != nil {
					t.Fatal(err)
				}
			}

			for {
				entry := nextStartLog(t, ctx, decoder)
				if name == "missing" && entry.Message == "store not in use" {
					continue
				}
				recordedAt, err := time.Parse(time.RFC3339Nano, entry.LatestRecordedAt)
				if entry.Message != "store in use" || entry.StoreID != initialized.Identity.StoreID ||
					entry.Repository != cfg.Repository || err != nil || !recordedAt.Equal(initialized.Identity.CreatedAt) {
					t.Fatalf("store in-use log = %+v, want identity %+v", entry, initialized.Identity)
				}
				break
			}
			waitForResource(t, ctx, httpClient, readyURL, http.StatusOK, "ready")
			if _, err := api.Ping(auth, &apiv1.PingRequest{}); err != nil {
				t.Fatalf("Ping with lookup token on ready store: %v", err)
			}
			if name == "valid" {
				// A ready store without App credentials cannot perform either write.
				if _, err := api.SetScope(auth, &apiv1.SetScopeRequest{Number: 7, MilestoneTitle: "Next release"}); status.Code(err) != codes.Unavailable {
					t.Errorf("SetScope without GitHub = %v, want Unavailable", err)
				}
				if _, err := api.Pause(auth, &apiv1.PauseRequest{Target: apiv1.PauseTarget_PAUSE_TARGET_NEW_WORK}); status.Code(err) != codes.Unavailable {
					t.Errorf("Pause without GitHub = %v, want Unavailable", err)
				}
				// The ready plaintext server just answered on loopback.
				// Production Dial must still require TLS for that address.
				conn, err := apitransport.Dial(startup.APIAddr)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = conn.Close() }()
				pingCtx, cancelPing := context.WithTimeout(auth, time.Second)
				defer cancelPing()
				if _, err := apiv1.NewAPIClient(conn).Ping(pingCtx, &apiv1.PingRequest{}); err == nil {
					t.Fatal("Dial reached the plaintext API over TCP")
				}
			}
			if name == "github configured" {
				// A configured dependency must reach the checkpoint check even
				// when the GitHub server cannot answer any requests.
				_, err := api.Pause(auth, &apiv1.PauseRequest{Target: apiv1.PauseTarget_PAUSE_TARGET_NEW_WORK})
				if status.Code(err) != codes.FailedPrecondition || !strings.Contains(status.Convert(err).Message(), "no control issue") {
					t.Errorf("Pause with GitHub = %v, want FailedPrecondition naming the missing control issue", err)
				}
			}
			processAuth := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer process-token")
			if _, err := api.Ping(processAuth, &apiv1.PingRequest{}); status.Code(err) != codes.Unauthenticated {
				t.Fatalf("Ping with process token = %v, want Unauthenticated", err)
			}
		})
	}
}

// An empty webhook address must skip binding entirely, even though TCP can
// bind an empty address on an ephemeral port.
func TestRunServesBudgetMeasuresWithoutWebhook(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	cfg := Config{
		APIAddr:         "127.0.0.1:0",
		MetricsAddr:     "127.0.0.1:0",
		StorePath:       filepath.Join(t.TempDir(), "seter.db"),
		Repository:      "o/r",
		MaintainerToken: "maintainer-token",
		storeRecheck:    50 * time.Millisecond,
		RunnerTokens:    map[string]string{"worker": "runner-token"},
		agents: &agent.Config{Pools: map[string]agent.Pool{
			"fixture-pool": {Harness: "fixture"},
		}},
	}
	recordSettledAttempt(t, ctx, cfg)

	var bound []string
	listen := func(network, address string) (net.Listener, error) {
		bound = append(bound, address)
		return net.Listen(network, address)
	}
	reader, writer := io.Pipe()
	log := slog.New(slog.NewJSONHandler(writer, nil))
	done := make(chan error, 1)
	go func() {
		err := run(ctx, cfg, log, listen)
		_ = writer.Close()
		done <- err
	}()
	t.Cleanup(func() {
		_ = reader.Close()
		if err := <-done; err != nil {
			t.Errorf("run: %v", err)
		}
		if !slices.Equal(bound, []string{cfg.APIAddr, cfg.MetricsAddr}) {
			t.Errorf("listener binds = %q, want only API and metrics", bound)
		}
	})
	decoder := json.NewDecoder(reader)
	startup := listenerAddresses(t, ctx, decoder, false)
	if entry := nextStartLog(t, ctx, decoder); entry.Message != "store in use" {
		t.Fatalf("store startup log = %+v, want store in use", entry)
	}

	client := localHTTPClient(t)
	baseURL := "http://" + startup.MetricsAddr
	waitForResource(t, ctx, client, baseURL+"/readyz", http.StatusOK, "ready")
	auth := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer maintainer-token")
	api := pingClient(t, startup.APIAddr)
	if _, err := api.Ping(auth, &apiv1.PingRequest{}); err != nil {
		t.Fatalf("Ping with webhooks disabled: %v", err)
	}
	// Both reads must use the running sources even when webhooks are disabled.
	for {
		pacing, paceErr := api.GetBudgetPacing(auth, &apiv1.GetBudgetPacingRequest{})
		figures, figuresErr := api.GetBudgetFigures(auth, &apiv1.GetBudgetFiguresRequest{})
		if paceErr == nil && figuresErr == nil {
			if pools := pacing.GetPools(); len(pools) != 1 || pools[0].GetName() != "fixture-pool" {
				t.Errorf("pacing pools = %v, want fixture-pool", pools)
			}
			if !slices.ContainsFunc(figures.GetSamples(), func(s *apiv1.BudgetSample) bool {
				return s.GetName() == "attempts" && s.GetValue() == 1 && s.GetLabels()["window"] == "7d" &&
					s.GetLabels()["profile"] == "fixture/model/high" && s.GetLabels()["role"] == "planner"
			}) {
				t.Error("budget figures lack the fixture attempt")
			}
			break
		}
		if (paceErr != nil && status.Code(paceErr) != codes.Unavailable) ||
			(figuresErr != nil && status.Code(figuresErr) != codes.Unavailable) {
			t.Fatalf("budget reads failed: pacing %v, figures %v", paceErr, figuresErr)
		}
		select {
		case <-ctx.Done():
			t.Fatalf("budget never became ready: pacing %v, figures %v", paceErr, figuresErr)
		case <-time.After(10 * time.Millisecond):
		}
	}
	// The running leases must ask for plan usage even without GitHub.
	runnerAuth := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer runner-token")
	reply, err := api.Sync(runnerAuth, &apiv1.SyncRequest{Labels: []string{"fixture"}})
	if err != nil || !slices.Equal(reply.GetReadPlanUsage(), []string{"fixture-pool"}) {
		t.Fatalf("runner Sync = %v, %v, want a plan usage request for fixture-pool", reply, err)
	}
	waitForResource(t, ctx, client, baseURL+"/metrics", http.StatusOK,
		"katl_orchestrator_attempts{class=\"useful\",profile=\"fixture/model/high\",role=\"planner\",window=\"7d\"} 1\n")
	requireMeasuresDashboard(t, ctx, client, baseURL)
}

func recordSettledAttempt(t *testing.T, ctx context.Context, cfg Config) {
	t.Helper()
	if _, err := controlplane.Init(ctx, cfg.StorePath, cfg.Repository, false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(ctx, cfg.StorePath, cfg.Repository)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := store.Close(); err != nil {
			t.Error(err)
		}
	}()

	record, err := store.GrantAttempt(ctx, controlplane.Grant{WorkItem: "A", Role: "planner", Profile: "fixture/model/high"})
	if err != nil {
		t.Fatal(err)
	}
	if _, apply, err := store.EndAttempt(ctx, record.ID, controlplane.AttemptResult{Outcome: measures.OutcomeDone}); err != nil || !apply {
		t.Fatalf("end attempt = (%t, %v), want result to apply", apply, err)
	}
	if changed, err := store.SettleApplied(ctx, record.ID); err != nil || !changed {
		t.Fatalf("settle attempt = (%t, %v), want change", changed, err)
	}
}

func requireHeldLog(t *testing.T, entry startLog, reason string) {
	t.Helper()
	if entry.Message != "store not in use" || !strings.Contains(entry.Reason, reason) {
		t.Fatalf("held store log = %+v, want reason %q", entry, reason)
	}
}

func assertNoFile(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat %q = %v, want not found", path, err)
	}
}

func startCommand(t *testing.T, cmd *exec.Cmd, cancel context.CancelFunc) *json.Decoder {
	t.Helper()
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if cmd.ProcessState == nil {
			cancel()
			_ = cmd.Wait()
		}
	})
	return json.NewDecoder(stdout)
}

func TestControlPlaneCommand(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "seter-control-plane")
	build := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-buildvcs=false", "-o", binary, "../../cmd/seter-control-plane")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build control plane: %v\n%s", err, output)
	}

	t.Run("serves with the selected store", func(t *testing.T) {
		dir := t.TempDir()
		flagPath := filepath.Join(dir, "flag.db")
		envPath := filepath.Join(dir, "env.db")
		socketDir, err := os.MkdirTemp("/tmp", "seter-api-")
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.RemoveAll(socketDir) })
		socketPath := filepath.Join(socketDir, "api?#%.sock")
		address := "unix:" + socketPath
		// Leave the socket file an abruptly terminated process would leave.
		stale, err := net.ListenUnix("unix", &net.UnixAddr{Name: socketPath, Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		stale.SetUnlinkOnClose(false)
		if err := stale.Close(); err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		init := exec.CommandContext(ctx, binary, "store", "init", "--store-path", flagPath, "--repository", "o/r")
		if output, err := init.CombinedOutput(); err != nil {
			t.Fatalf("init selected store: %v\n%s", err, output)
		}
		cmd := exec.CommandContext(ctx, binary, "--store-path", flagPath)
		cmd.Env = append(os.Environ(),
			"SETER_API_ADDR="+address,
			"SETER_METRICS_ADDR=127.0.0.1:0",
			"SETER_WEBHOOK_ADDR=127.0.0.1:0",
			"SETER_STORE_PATH="+envPath,
			"SETER_REPOSITORY=o/r",
			"SETER_MAINTAINER_TOKEN=maintainer-token",
			`SETER_RUNNER_TOKENS={"workstation":"runner-token"}`,
		)
		startup := listenerAddresses(t, ctx, startCommand(t, cmd, cancel), true)
		if startup.APIAddr != address {
			t.Fatalf("logged api_addr = %q, want %q", startup.APIAddr, address)
		}
		webhook := localHTTPClient(t)
		request, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+*startup.WebhookAddr+"/webhook", nil)
		if err != nil {
			t.Fatal(err)
		}
		response, err := webhook.Do(request)
		if err != nil {
			t.Fatal(err)
		}
		_ = response.Body.Close()
		if response.StatusCode != http.StatusServiceUnavailable {
			t.Fatalf("webhook without credentials = %d, want 503", response.StatusCode)
		}
		requests, stopRequests := context.WithTimeout(ctx, 10*time.Second)
		defer stopRequests()
		httpClient := localHTTPClient(t)
		waitForResource(t, requests, httpClient, "http://"+startup.MetricsAddr+"/readyz", http.StatusOK, "ready")
		// A second bind must reject a live socket without unlinking it.
		if second, err := apitransport.Listen(address); err == nil {
			_ = second.Close()
			t.Fatal("second listener replaced the live API socket")
		}
		conn, err := apitransport.Dial(startup.APIAddr)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		api := apiv1.NewAPIClient(conn)
		auth, cancelAuth := apitransport.CallContext(requests, "runner-token", false)
		defer cancelAuth()
		reply, err := api.Ping(auth, &apiv1.PingRequest{})
		if err != nil || reply.GetRunnerName() != "workstation" {
			t.Fatalf("runner Ping = %v, %v", reply, err)
		}
		if _, err := api.Ping(requests, &apiv1.PingRequest{}); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("tokenless Ping error = %v, want Unauthenticated", err)
		}
		invalid, cancelInvalid := apitransport.CallContext(requests, "invalid-token", false)
		defer cancelInvalid()
		if _, err := api.Ping(invalid, &apiv1.PingRequest{}); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("Ping with invalid token = %v, want Unauthenticated", err)
		}

		if _, contentType := getMetricsResource(t, requests, httpClient, "http://"+startup.MetricsAddr+"/metrics"); !strings.HasPrefix(contentType, "text/plain") {
			t.Errorf("metrics Content-Type = %q, want text/plain", contentType)
		}
		requireMeasuresDashboard(t, requests, httpClient, "http://"+startup.MetricsAddr)

		if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
			t.Fatal(err)
		}
		exitDeadline := time.AfterFunc(7*time.Second, cancel)
		defer exitDeadline.Stop()
		if err := cmd.Wait(); err != nil {
			t.Fatalf("control plane exit after SIGTERM: %v", err)
		}
		database, err := os.ReadFile(flagPath)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.HasPrefix(database, []byte("SQLite format 3\x00")) {
			t.Errorf("database at %s has no SQLite header", flagPath)
		}
		assertNoFile(t, envPath)
	})

	t.Run("missing store keeps serving while not ready", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		path := filepath.Join(t.TempDir(), "missing", "seter.db")
		cmd := exec.CommandContext(ctx, binary, "--store-path", path, "--api-addr", "127.0.0.1:0", "--metrics-addr", "127.0.0.1:0")
		cmd.Env = append(os.Environ(), "SETER_REPOSITORY=o/r", "SETER_MAINTAINER_TOKEN=maintainer-token", "SETER_RUNNER_TOKENS={}", "SETER_WEBHOOK_ADDR=127.0.0.1:0")
		startup := listenerAddresses(t, ctx, startCommand(t, cmd, cancel), true)
		waitForResource(t, ctx, localHTTPClient(t), "http://"+startup.MetricsAddr+"/readyz",
			http.StatusServiceUnavailable, controlplane.ErrStoreMissing.Error())
		assertNoFile(t, path)
	})

	t.Run("store init refuses a working store and requires a repository", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		path := filepath.Join(t.TempDir(), "seter.db")
		cmd := exec.CommandContext(ctx, binary, "store", "init", "--store-path", path, "--repository", "o/r")
		if output, err := cmd.CombinedOutput(); err != nil || !strings.Contains(string(output), "o/r at "+path) {
			t.Fatalf("store init = %v\n%s", err, output)
		}
		cmd = exec.CommandContext(ctx, binary, "store", "init", "--store-path", path)
		cmd.Env = append(os.Environ(), "SETER_REPOSITORY=o/r")
		requireInitFailure(t, cmd, controlplane.ErrStoreInUse.Error())

		missingRepository := filepath.Join(t.TempDir(), "seter.db")
		cmd = exec.CommandContext(ctx, binary, "store", "init", "--store-path", missingRepository)
		cmd.Env = append(os.Environ(), "SETER_REPOSITORY=")
		requireInitFailure(t, cmd, "owner/name")
		assertNoFile(t, missingRepository)
	})
}

func requireInitFailure(t *testing.T, cmd *exec.Cmd, reason string) {
	t.Helper()
	output, err := cmd.CombinedOutput()
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) || exitErr.ExitCode() <= 0 || !strings.Contains(string(output), reason) {
		t.Fatalf("store init = %v, want nonzero status naming %q\n%s", err, reason, output)
	}
}

func requireMeasuresDashboard(t *testing.T, ctx context.Context, client *http.Client, baseURL string) {
	t.Helper()
	dashboard, _ := getMetricsResource(t, ctx, client, baseURL+"/grafana/measures.json")
	wantDashboard, err := os.ReadFile("../../deploy/grafana/measures.json")
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(dashboard, wantDashboard) {
		t.Error("served dashboard differs from the checked-in definition")
	}
}

func waitForResource(t *testing.T, ctx context.Context, client *http.Client, url string, wantStatus int, wantBody string) {
	t.Helper()
	for {
		statusCode, body, _ := getResource(t, ctx, client, url)
		if statusCode == wantStatus && strings.Contains(string(body), wantBody) {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("GET %s = %d %q, want %d with %q", url, statusCode, body, wantStatus, wantBody)
		case <-time.After(10 * time.Millisecond):
		}
	}
}

func getMetricsResource(t *testing.T, ctx context.Context, client *http.Client, url string) ([]byte, string) {
	t.Helper()
	statusCode, body, contentType := getResource(t, ctx, client, url)
	if statusCode != http.StatusOK {
		t.Fatalf("GET %s = %d, want 200 OK", url, statusCode)
	}
	return body, contentType
}

func getResource(t *testing.T, ctx context.Context, client *http.Client, url string) (int, []byte, string) {
	t.Helper()
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Do(request)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return response.StatusCode, body, response.Header.Get("Content-Type")
}

func TestTrustedAccounts(t *testing.T) {
	for value, want := range map[string][]int64{"": nil, " ": nil, "12": {12}, "12, 34": {12, 34}} {
		cfg, err := ReadConfig(nil, env(map[string]string{"SETER_REPOSITORY": "o/r", "SETER_TRUSTED_ACCOUNTS": value}), "")
		if err != nil || !slices.Equal(cfg.trustedAccounts, want) {
			t.Errorf("SETER_TRUSTED_ACCOUNTS=%q: accounts %v, error %v; want %v", value, cfg.trustedAccounts, err, want)
		}
	}
	// A login, zero, a negative number or an empty entry would silently trust
	// nobody or the wrong account.
	for _, value := range []string{"octocat", "0", "-5", "1,,2", "1,x", "1.5", "99999999999999999999"} {
		lookup := env(map[string]string{"SETER_REPOSITORY": "o/r", "SETER_TRUSTED_ACCOUNTS": value})
		if _, err := ReadConfig(nil, lookup, ""); err == nil || !strings.Contains(err.Error(), "SETER_TRUSTED_ACCOUNTS") {
			t.Errorf("SETER_TRUSTED_ACCOUNTS=%q: error %v, want a configuration error", value, err)
		}
	}
}
