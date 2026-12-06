package main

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
	"strings"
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

func TestDefaultStorePath(t *testing.T) {
	t.Setenv("SETER_API_ADDR", "127.0.0.1:0")
	t.Setenv("SETER_METRICS_ADDR", "127.0.0.1:0")
	t.Setenv("SETER_RUNNER_TOKENS", "{}")
	t.Setenv("SETER_STORE_PATH", "")
	if err := os.Unsetenv("SETER_STORE_PATH"); err != nil {
		t.Fatal(err)
	}
	cfg, err := readConfig(nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.storePath != "/data/seter.db" {
		t.Errorf("default store path = %q, want /data/seter.db", cfg.storePath)
	}
}

func TestControlPlaneCommand(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "seter-control-plane")
	build := exec.CommandContext(t.Context(), "go", "build", "-trimpath", "-buildvcs=false", "-o", binary, ".")
	build.Env = append(os.Environ(), "CGO_ENABLED=0")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build control plane: %v\n%s", err, output)
	}

	t.Run("serves with the selected store", func(t *testing.T) {
		dir := t.TempDir()
		flagPath := filepath.Join(dir, "flag.db")
		envPath := filepath.Join(dir, "env.db")
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, binary, "--store-path", flagPath)
		cmd.Env = append(os.Environ(),
			"SETER_API_ADDR=127.0.0.1:0",
			"SETER_METRICS_ADDR=127.0.0.1:0",
			"SETER_STORE_PATH="+envPath,
			"SETER_MAINTAINER_TOKEN=maintainer-token",
			`SETER_RUNNER_TOKENS={"workstation":"runner-token"}`,
		)
		cmd.Stderr = os.Stderr
		stdout, err := cmd.StdoutPipe()
		if err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func() {
			if cmd.ProcessState == nil {
				cancel()
				_ = cmd.Wait()
			}
		}()

		var startup struct {
			APIAddr     string `json:"api_addr"`
			MetricsAddr string `json:"metrics_addr"`
			Message     string `json:"msg"`
		}
		decoded := make(chan error, 1)
		go func() { decoded <- json.NewDecoder(stdout).Decode(&startup) }()
		select {
		case err := <-decoded:
			if err != nil {
				t.Fatalf("read startup log: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Fatal("timed out waiting for the startup log")
		}
		if startup.Message != "control plane listening" || startup.APIAddr == "" || startup.MetricsAddr == "" {
			t.Fatalf("missing listener addresses in startup log: %+v", startup)
		}

		conn, err := grpc.NewClient("passthrough:///"+startup.APIAddr,
			grpc.WithTransportCredentials(insecure.NewCredentials()), grpc.WithNoProxy(),
		)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = conn.Close() }()
		api := apiv1.NewAPIClient(conn)
		requests, stopRequests := context.WithTimeout(ctx, 10*time.Second)
		defer stopRequests()
		auth := metadata.AppendToOutgoingContext(requests, "authorization", "Bearer runner-token")
		reply, err := api.Ping(auth, &apiv1.PingRequest{})
		if err != nil || reply.GetRunnerName() != "workstation" {
			t.Fatalf("runner Ping = %v, %v", reply, err)
		}
		if _, err := api.Ping(requests, &apiv1.PingRequest{}); status.Code(err) != codes.Unauthenticated {
			t.Fatalf("tokenless Ping error = %v, want Unauthenticated", err)
		}

		httpClient := &http.Client{Transport: &http.Transport{}}
		defer httpClient.CloseIdleConnections()
		if _, contentType := getMetricsResource(t, requests, httpClient, "http://"+startup.MetricsAddr+"/metrics"); !strings.HasPrefix(contentType, "text/plain") {
			t.Errorf("metrics Content-Type = %q, want text/plain", contentType)
		}
		dashboard, _ := getMetricsResource(t, requests, httpClient, "http://"+startup.MetricsAddr+"/grafana/measures.json")
		wantDashboard, err := os.ReadFile("../../deploy/grafana/measures.json")
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(dashboard, wantDashboard) {
			t.Error("served dashboard differs from the checked-in definition")
		}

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
		if _, err := os.Stat(envPath); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("stat of environment-selected store = %v, want not found", err)
		}
	})

	t.Run("store-open failure prevents startup", func(t *testing.T) {
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		path := filepath.Join(t.TempDir(), "missing", "seter.db")
		cmd := exec.CommandContext(ctx, binary, "--store-path", path, "--api-addr", "127.0.0.1:0", "--metrics-addr", "127.0.0.1:0")
		cmd.Env = append(os.Environ(), "SETER_MAINTAINER_TOKEN=maintainer-token", "SETER_RUNNER_TOKENS={}")
		output, err := cmd.CombinedOutput()
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || exitErr.ExitCode() <= 0 {
			t.Fatalf("exit with an unavailable store = %v, want nonzero status\n%s", err, output)
		}
		if !bytes.Contains(output, []byte("open store")) || bytes.Contains(output, []byte("control plane listening")) {
			t.Fatalf("expected a store-open error without readiness, got:\n%s", output)
		}
	})
}

func getMetricsResource(t *testing.T, ctx context.Context, client *http.Client, url string) ([]byte, string) {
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
	if response.StatusCode != http.StatusOK {
		t.Fatalf("GET %s = %s, want 200 OK", url, response.Status)
	}
	body, err := io.ReadAll(response.Body)
	if err != nil {
		t.Fatal(err)
	}
	return body, response.Header.Get("Content-Type")
}
