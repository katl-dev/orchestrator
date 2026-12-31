package runnercmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/test/bufconn"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/fake"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/internal/apiserver"
	"github.com/katl-dev/orchestrator/internal/buildidentity"
)

// Deliberate duplication: controlplanecmd's controlplane_test.go has the same
// fixture lookup. Share it if another package needs the same test fixture.
func env(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}

func fakeHarnesses(getenv func(string) string) (map[string]agent.Harness, error) {
	if getenv("FAIL_HARNESSES") != "" {
		return nil, errors.New("no harness configuration directory")
	}
	return map[string]agent.Harness{"test": fake.New("", nil)}, nil
}

func TestRunRegistersAndStopsOnCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	if _, err := controlplane.Init(t.Context(), path, "o/r", false); err != nil {
		t.Fatal(err)
	}
	store, err := controlplane.Open(t.Context(), path, "o/r")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = store.Close() })
	leases := controlplane.NewLeases(store, controlplane.LeaseConfig{})
	server, err := apiserver.NewServer("maintainer-token", map[string]string{"a": "a-token"},
		func() (*controlplane.Store, error) { return nil, nil }, func() *controlplane.Leases { return leases })
	if err != nil {
		t.Fatal(err)
	}
	conn := connect(t, server)

	var dialled string
	d := deps{
		dial: func(address string) (grpc.ClientConnInterface, error) {
			dialled = address
			return conn, nil
		},
		harnesses: fakeHarnesses,
	}
	lookup := env(map[string]string{
		"SETER_ADDRESS":       "gateway.test:443",
		"SETER_RUNNER_TOKEN":  "a-token",
		"SETER_RUNNER_LABELS": "kvm",
		"SETER_RUNNER_SLOTS":  "agent=2,build=1",
		"SETER_RUNNER_ROOT":   t.TempDir(),
	})

	var stderr bytes.Buffer
	exit := make(chan int, 1)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() { exit <- execute(ctx, nil, lookup, &stderr, d) }()

	key := controlplane.Key{Kind: controlplane.Runner, ID: "a"}
	deadline := time.After(10 * time.Second)
	for {
		resource, err := store.Get(t.Context(), key)
		if err != nil {
			t.Fatal(err)
		}
		if resource.Revision > 0 {
			var record struct {
				Build     string         `json:"build"`
				Labels    []string       `json:"labels"`
				FreeSlots map[string]int `json:"free_slots"`
			}
			if err := json.Unmarshal(resource.Data, &record); err != nil {
				t.Fatal(err)
			}
			if !buildidentity.Valid(record.Build) || record.Build != buildidentity.Running() {
				t.Errorf("reported build = %q, want digest of this executable", record.Build)
			}
			if want := []string{"kvm", "test"}; !reflect.DeepEqual(record.Labels, want) {
				t.Errorf("labels = %v, want %v", record.Labels, want)
			}
			// Free counts stay zero until a launcher exists, so only the names are configuration.
			if len(record.FreeSlots) != 2 || !hasKeys(record.FreeSlots, "agent", "build") {
				t.Errorf("free slots = %v, want agent and build", record.FreeSlots)
			}
			break
		}
		select {
		case code := <-exit:
			t.Fatalf("run exited %d before registering: %s", code, stderr.String())
		case <-deadline:
			t.Fatal("runner did not register")
		case <-time.After(10 * time.Millisecond):
		}
	}
	if dialled != "gateway.test:443" {
		t.Errorf("dialled %q", dialled)
	}

	cancel()
	select {
	case code := <-exit:
		if code != 0 {
			t.Fatalf("run exited %d: %s", code, stderr.String())
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run did not stop on SIGTERM")
	}
}

func hasKeys(m map[string]int, keys ...string) bool {
	for _, k := range keys {
		if _, ok := m[k]; !ok {
			return false
		}
	}
	return true
}

func TestConfigure(t *testing.T) {
	base := map[string]string{
		"SETER_ADDRESS":      "gateway.test:443",
		"SETER_RUNNER_TOKEN": "tok",
		"SETER_RUNNER_SLOTS": "agent=1",
		"XDG_DATA_HOME":      "/xdg",
	}
	with := func(changes map[string]string) func(string) (string, bool) {
		values := map[string]string{}
		for k, v := range base {
			values[k] = v
		}
		for k, v := range changes {
			values[k] = v
		}
		return env(values)
	}

	for name, changes := range map[string]map[string]string{
		"missing address":       {"SETER_ADDRESS": ""},
		"missing token":         {"SETER_RUNNER_TOKEN": ""},
		"empty slots":           {"SETER_RUNNER_SLOTS": ""},
		"slot without count":    {"SETER_RUNNER_SLOTS": "agent"},
		"zero slot":             {"SETER_RUNNER_SLOTS": "agent=0"},
		"duplicate slot":        {"SETER_RUNNER_SLOTS": "agent=1,agent=2"},
		"malformed slot":        {"SETER_RUNNER_SLOTS": "agent=1,build"},
		"non-numeric tasks":     {"SETER_RUNNER_TASKS_MAX": "many"},
		"non-positive tasks":    {"SETER_RUNNER_TASKS_MAX": "0"},
		"no root derivation":    {"XDG_DATA_HOME": ""},
		"unreadable agent":      {"SETER_RUNNER_AGENT_CONFIG": "/nonexistent/agent.toml"},
		"relative host path":    {"SETER_RUNNER_HOST_PATH": "/host/bin:relative/bin"},
		"empty host path entry": {"SETER_RUNNER_HOST_PATH": "/host/bin:"},
		"relative unshare path": {"SETER_RUNNER_UNSHARE": "tools/unshare"},
	} {
		t.Run(name, func(t *testing.T) {
			_, _, err := configure(with(changes), fakeHarnesses)
			var usage usageError
			if !asUsage(err, &usage) {
				t.Fatalf("err = %v, want a usage error", err)
			}
		})
	}

	t.Run("defaults", func(t *testing.T) {
		address, cfg, err := configure(with(map[string]string{"SETER_RUNNER_SLOTS": "agent=2, build=1", "SETER_RUNNER_TASKS_MAX": "99"}), fakeHarnesses)
		if err != nil {
			t.Fatal(err)
		}
		if address != "gateway.test:443" || cfg.Token != "tok" || cfg.Root != "/xdg/seter-runner" {
			t.Errorf("address %q token %q root %q", address, cfg.Token, cfg.Root)
		}
		if !reflect.DeepEqual(cfg.Slots, map[string]int{"agent": 2, "build": 1}) || cfg.Limits.TasksMax != 99 {
			t.Errorf("slots %v limits %+v", cfg.Slots, cfg.Limits)
		}
	})

	t.Run("sandbox configuration", func(t *testing.T) {
		_, cfg, err := configure(with(map[string]string{
			"SETER_RUNNER_REMOTE":    "https://example.test/target.git",
			"SETER_RUNNER_BWRAP":     "/tools/bwrap",
			"SETER_RUNNER_PASTA":     "/tools/pasta",
			"SETER_RUNNER_CA_BUNDLE": "/tools/ca-bundle.crt",
			"SETER_RUNNER_ENV":       "/tools/env",
			"SETER_RUNNER_HOST_PATH": "/run/wrappers/bin:/usr/bin",
			"SETER_RUNNER_UNSHARE":   "/tools/unshare",
			"XDG_RUNTIME_DIR":        "/run/user/1000",
		}), fakeHarnesses)
		if err != nil {
			t.Fatal(err)
		}
		if cfg.Remote != "https://example.test/target.git" || cfg.Sandbox.Bwrap != "/tools/bwrap" ||
			cfg.Sandbox.Pasta != "/tools/pasta" || cfg.Sandbox.CABundle != "/tools/ca-bundle.crt" || cfg.Sandbox.Env != "/tools/env" {
			t.Fatalf("remote %q, sandbox %+v", cfg.Remote, cfg.Sandbox)
		}
		if want := []string{"/run/wrappers/bin", "/usr/bin"}; !reflect.DeepEqual(cfg.HostPath, want) || cfg.RuntimeRoot != "/run/user/1000" {
			t.Errorf("host path %q, runtime root %q, want %q and /run/user/1000", cfg.HostPath, cfg.RuntimeRoot, want)
		}
		if cfg.Unshare != "/tools/unshare" {
			t.Errorf("unshare path = %q, want /tools/unshare", cfg.Unshare)
		}
	})

	t.Run("positional argument", func(t *testing.T) {
		var stderr bytes.Buffer
		if code := execute(context.Background(), []string{"vm"}, with(nil), &stderr, deps{harnesses: fakeHarnesses}); code != 2 {
			t.Fatalf("exit %d, want 2", code)
		}
	})
}

func TestRunRemoveTree(t *testing.T) {
	// The namespace child must run without service configuration and reject a symlink root.
	root := t.TempDir()
	tree := filepath.Join(root, "tree")
	if err := os.Mkdir(tree, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(tree, "file"), []byte("leftover"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(root, "link")
	if err := os.Symlink(tree, link); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	if code := execute(t.Context(), []string{"remove-tree", link}, nil, &stderr, deps{}); code != 1 || stderr.Len() == 0 {
		t.Fatalf("remove-tree symlink exit = %d, stderr = %q", code, &stderr)
	}
	if _, err := os.Lstat(filepath.Join(tree, "file")); err != nil {
		t.Fatalf("symlink target changed: %v", err)
	}
	stderr.Reset()
	if code := execute(t.Context(), []string{"remove-tree", tree}, nil, &stderr, deps{}); code != 0 {
		t.Fatalf("remove-tree exit = %d, stderr = %q", code, &stderr)
	}
	if _, err := os.Lstat(tree); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("removed tree still exists: %v", err)
	}
	if code := execute(t.Context(), []string{"remove-tree"}, nil, &stderr, deps{}); code != 2 || strings.Contains(stderr.String(), "remove-tree") {
		t.Fatalf("remove-tree without a path exit = %d, stderr = %q", code, &stderr)
	}
}

func asUsage(err error, target *usageError) bool {
	u, ok := err.(usageError)
	if ok {
		*target = u
	}
	return ok
}

// connect serves the API over an in-memory listener so the test opens no socket.
func connect(t *testing.T, server *grpc.Server) *grpc.ClientConn {
	t.Helper()
	listener := bufconn.Listen(1 << 20)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return listener.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func TestSharedCacheRoot(t *testing.T) {
	for name, tc := range map[string]struct {
		env  map[string]string
		want string
	}{
		"xdg":     {map[string]string{"XDG_CACHE_HOME": "/xdg", "HOME": "/home/u"}, "/xdg/seter-runner"},
		"home":    {map[string]string{"HOME": "/home/u"}, "/home/u/.cache/seter-runner"},
		"neither": {map[string]string{}, ""},
	} {
		if got := sharedCacheRoot(func(k string) string { return tc.env[k] }); got != tc.want {
			t.Errorf("%s: cache root = %q, want %q", name, got, tc.want)
		}
	}
}
