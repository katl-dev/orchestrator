package main_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
)

func TestControlPlane(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	dir := t.TempDir()
	executable := filepath.Join(dir, "seter-control-plane")
	build := exec.CommandContext(ctx, "go", "build", "-o", executable, ".")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build control plane: %v\n%s", err, output)
	}

	storePath := filepath.Join(dir, "flag.db")
	envStorePath := filepath.Join(dir, "environment.db")
	cmd := exec.CommandContext(ctx, executable, "--store-path", storePath)
	cmd.Env = append(os.Environ(),
		"SETER_API_LISTEN=127.0.0.1:0",
		"SETER_METRICS_LISTEN=127.0.0.1:0",
		"SETER_STORE_PATH="+envStorePath,
		"SETER_MAINTAINER_TOKEN=test-maintainer-token",
		`SETER_RUNNER_TOKENS={"smoke-runner":"test-runner-token"}`,
	)
	cmd.Stderr = os.Stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()

	var startup struct {
		APIListen     string `json:"api_listen"`
		MetricsListen string `json:"metrics_listen"`
		Error         string `json:"error"`
	}
	if err := json.NewDecoder(stdout).Decode(&startup); err != nil {
		t.Fatalf("read startup log: %v", err)
	}
	if startup.APIListen == "" || startup.MetricsListen == "" {
		t.Fatalf("startup log missing listener addresses: %+v", startup)
	}

	conn, err := grpc.NewClient("passthrough:///"+startup.APIListen,
		grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithNoProxy(),
	)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	api := apiv1.NewAPIClient(conn)
	runnerCtx := metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer test-runner-token")
	pong, err := api.Ping(runnerCtx, &apiv1.PingRequest{})
	if err != nil || pong.GetRunnerName() != "smoke-runner" {
		t.Fatalf("runner Ping = %v, %v, want smoke-runner", pong, err)
	}
	if _, err := api.Ping(ctx, &apiv1.PingRequest{}); status.Code(err) != codes.Unauthenticated {
		t.Fatalf("unauthenticated Ping error = %v, want Unauthenticated", err)
	}

	database, err := os.ReadFile(storePath)
	if err != nil {
		t.Fatalf("read flag-selected store: %v", err)
	}
	if !bytes.HasPrefix(database, []byte("SQLite format 3\x00")) {
		t.Fatal("flag-selected store has no SQLite header")
	}
	if _, err := os.Stat(envStorePath); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("stat environment-selected store: got %v, want file absent", err)
	}

	metricsURL := "http://" + startup.MetricsListen
	getMetricsResource(t, ctx, metricsURL+"/metrics")
	var dashboard struct {
		Panels []struct {
			Title string `json:"title"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(getMetricsResource(t, ctx, metricsURL+"/grafana/measures.json"), &dashboard); err != nil {
		t.Fatalf("decode Grafana dashboard: %v", err)
	}
	panels := make([]string, 0, len(dashboard.Panels))
	for _, panel := range dashboard.Panels {
		panels = append(panels, panel.Title)
	}
	if !slices.Contains(panels, "Merged PRs") {
		t.Fatalf("dashboard panels = %v, want Merged PRs", panels)
	}

	if err := cmd.Process.Signal(syscall.SIGTERM); err != nil {
		t.Fatal(err)
	}
	output, readErr := io.ReadAll(stdout)
	err = cmd.Wait()
	waited = true
	if err != nil || readErr != nil {
		t.Fatalf("shutdown after SIGTERM: wait error %v, log read error %v\n%s", err, readErr, output)
	}
}

func getMetricsResource(t *testing.T, ctx context.Context, url string) []byte {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s returned %s, want 200 OK", url, resp.Status)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatal(err)
	}
	return body
}
