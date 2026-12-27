package local

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/internal/buildidentity"
)

// A restart must preserve the maintainer credential and rotate the local
// runner's credential, even when distributed credentials are in the environment.
func TestConfigurationAcrossStarts(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := filepath.Join(t.TempDir(), "seter")
	runtimeDir := t.TempDir()
	config := func(name string) environment {
		return environment{
			"XDG_RUNTIME_DIR":        runtimeDir,
			"XDG_DATA_HOME":          filepath.Dir(dir),
			"SETER_REPOSITORY":       "o/r",
			"SETER_RUNNER_NAME":      name,
			"SETER_RUNNER_SLOTS":     "agent=1",
			"SETER_API_ADDR":         "unexpected:50051",
			"SETER_ADDRESS":          "unexpected:443",
			"SETER_MAINTAINER_TOKEN": "ignored-maintainer",
			"SETER_RUNNER_TOKEN":     "ignored-runner",
			"SETER_RUNNER_TOKENS":    `{"remote":"remote-token"}`,
		}
	}
	first, firstRunner, err := configure(config("local-test"), dir, dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	second, secondRunner, err := configure(config("local-test"), dir, dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	if first.MaintainerToken != second.MaintainerToken || len(first.MaintainerToken) < 64 || first.MaintainerToken == "ignored-maintainer" {
		t.Fatal("maintainer token was not generated and preserved")
	}
	if first.RunnerTokens["local-test"] != firstRunner.Token || second.RunnerTokens["local-test"] != secondRunner.Token ||
		firstRunner.Token == secondRunner.Token || len(firstRunner.Token) < 64 || firstRunner.Token == "ignored-runner" {
		t.Fatal("local runner token was not generated, rotated and shared with the API")
	}
	if first.RunnerTokens["remote"] != "remote-token" || first.APIAddr != "unix:"+filepath.Join(runtimeDir, "seter", "api.sock") ||
		first.MetricsAddr != "127.0.0.1:9090" || first.WebhookAddr != "" || firstRunner.Remote != "https://github.com/o/r.git" {
		t.Fatal("incorrect local configuration")
	}
	if first.Build != firstRunner.Build || second.Build != secondRunner.Build || !buildidentity.Valid(first.Build) || second.Build != first.Build {
		t.Fatalf("local identities = %q/%q, %q/%q", first.Build, firstRunner.Build, second.Build, secondRunner.Build)
	}
	info, err := os.Stat(filepath.Join(dir, "token"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o600 {
		t.Fatalf("token mode = %o", info.Mode().Perm())
	}
	_, token, err := Credentials(config("local-test").lookup)
	if err != nil || token != first.MaintainerToken {
		t.Fatalf("CLI credential does not match: %v", err)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	hostConfig, _, err := configure(config(""), dir, dependencies{})
	if err != nil {
		t.Fatal(err)
	}
	if hostConfig.RunnerTokens[host] == "" {
		t.Fatal("default runner name is not the hostname")
	}
	collision := config("local-test")
	collision["SETER_RUNNER_TOKENS"] = `{"local-test":"remote-token"}`
	if _, _, err := configure(collision, dir, dependencies{}); err == nil || !strings.Contains(err.Error(), "already names local runner") {
		t.Fatalf("duplicate local runner name: %v", err)
	}
}

// Local mode must carry the same operator records through its configuration
// and reject malformed or ambiguous records before either service starts.
func TestLocalInstalledFixes(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	dir := t.TempDir()
	runtimeDir := t.TempDir()
	digest := "sha256:" + strings.Repeat("b", 64)
	fix := `{"link":"https://example.org/fix","description":"Correction","runner":["` + digest + `"],"diagnoses":["one"]}`
	for _, raw := range []string{
		"[" + fix + "]",
		"[" + strings.Replace(fix, digest, "bad", 1) + "]",
		"[" + fix + "," + fix + "]",
		"[" + fix + "," + strings.Replace(fix, "/fix", "/other", 1) + "]",
	} {
		cp, _, err := configure(environment{
			"XDG_RUNTIME_DIR":    runtimeDir,
			"XDG_DATA_HOME":      dir,
			"SETER_REPOSITORY":   "o/r",
			"SETER_RUNNER_SLOTS": "agent=1",
			"SETER_FIXES":        raw,
		}, dir, dependencies{})
		if raw == "["+fix+"]" {
			if err != nil || len(cp.Fixes) != 1 || len(cp.Fixes[0].Runner) != 1 || cp.Fixes[0].Runner[0] != digest {
				t.Fatalf("valid local fixes = %+v, %v", cp.Fixes, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), "SETER_FIXES") {
			t.Errorf("invalid SETER_FIXES %q: got %v", raw, err)
		}
	}
}

// Simultaneous starts must observe one complete credential, with no partial
// file visible to a second process and no replacement of a published token.
func TestConcurrentMaintainerToken(t *testing.T) {
	dir := t.TempDir()
	var group sync.WaitGroup
	start := make(chan struct{})
	tokens := make(chan string, 16)
	for range cap(tokens) {
		group.Go(func() {
			<-start
			token, err := maintainerToken(dir)
			if err != nil {
				t.Error(err)
			}
			tokens <- token
		})
	}
	close(start)
	group.Wait()
	close(tokens)
	data, err := os.ReadFile(filepath.Join(dir, "token"))
	if err != nil || len(data) != 64 {
		t.Fatalf("expected a complete token file: %v", err)
	}
	for token := range tokens {
		if token != string(data) {
			t.Fatal("concurrent start did not receive the published token")
		}
	}
}

// Cancelling the parent must leave the plane alive through runner shutdown.
// Failure in either part must cancel and wait for its peer and return the error.
func TestSupervise(t *testing.T) {
	failed := errors.New("service failure")
	for _, failure := range []string{"signal", "runner", "control plane"} {
		t.Run(failure, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			runnerStarted, planeStarted := make(chan struct{}), make(chan struct{})
			runnerEnded, planeEnded := make(chan struct{}), make(chan struct{})
			planeContext := make(chan context.Context, 1)
			runner := func(ctx context.Context) error {
				defer close(runnerEnded)
				close(runnerStarted)
				if failure == "runner" {
					return failed
				}
				<-ctx.Done()
				if failure == "signal" {
					if (<-planeContext).Err() != nil {
						return errors.New("control plane cancelled before runner")
					}
				}
				return nil
			}
			plane := func(ctx context.Context) error {
				defer close(planeEnded)
				planeContext <- ctx
				close(planeStarted)
				if failure == "control plane" {
					return failed
				}
				<-ctx.Done()
				if failure == "signal" {
					select {
					case <-runnerEnded:
					default:
						return errors.New("control plane cancelled before runner finished")
					}
				}
				return nil
			}
			done := make(chan error, 1)
			go func() { done <- supervise(ctx, runner, plane) }()
			if failure == "signal" {
				for _, started := range []chan struct{}{runnerStarted, planeStarted} {
					select {
					case <-started:
					case <-ctx.Done():
						t.Fatal("service did not start")
					}
				}
				cancel()
			}
			select {
			case err := <-done:
				if failure == "signal" && err != nil || failure != "signal" && !errors.Is(err, failed) {
					t.Fatalf("supervise: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("services did not stop")
			}
			for _, ended := range []chan struct{}{runnerEnded, planeEnded} {
				select {
				case <-ended:
				default:
					t.Fatal("supervise returned with a service running")
				}
			}
		})
	}
}
