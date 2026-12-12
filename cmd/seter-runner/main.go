// Command seter-runner runs the runner on a local machine as the user unit
// seter-runner.service. systemd supplies its configuration as environment.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/standalone"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/runner"
	"github.com/katl-dev/orchestrator/runner/sandbox"
	"google.golang.org/grpc"
)

// deps holds the process's two external seams: the connection to the
// control plane and the harnesses installed on the machine.
type deps struct {
	dial      func(address string) (grpc.ClientConnInterface, error)
	harnesses func(getenv func(string) string) (map[string]agent.Harness, error)
}

// usageError marks a mistake in the invocation or its configuration.
type usageError struct{ error }

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Getenv, os.Stderr, deps{
		dial: func(address string) (grpc.ClientConnInterface, error) {
			return apitransport.Dial(address)
		},
		harnesses: standalone.SandboxHarnesses,
	}))
}

func run(ctx context.Context, args []string, getenv func(string) string, stderr io.Writer, d deps) int {
	// Diagnostic writes are best effort so an unavailable stderr preserves the original exit status.
	if len(args) == 2 && args[0] == "remove-tree" {
		if err := runner.RemoveTree(ctx, args[1]); err != nil {
			_, _ = fmt.Fprintln(stderr, "seter-runner:", err)
			return 1
		}
		return 0
	}
	if len(args) > 0 {
		_, _ = fmt.Fprintln(stderr, "usage: seter-runner (configured by SETER_ADDRESS, SETER_RUNNER_TOKEN, SETER_RUNNER_SLOTS and the other SETER_RUNNER_* variables)")
		return 2
	}
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()

	if err := serve(ctx, getenv, d); err != nil {
		_, _ = fmt.Fprintln(stderr, "seter-runner:", err)
		var usage usageError
		if errors.As(err, &usage) {
			return 2
		}
		return 1
	}
	return 0
}

func serve(ctx context.Context, getenv func(string) string, d deps) error {
	address, cfg, err := configure(getenv, d.harnesses)
	if err != nil {
		return err
	}
	conn, err := d.dial(address)
	if err != nil {
		return err
	}
	if closer, ok := conn.(io.Closer); ok {
		defer func() { _ = closer.Close() }()
	}
	// Runner applies its token and per-call deadline itself.
	cfg.Client = apiv1.NewAPIClient(conn)

	r, err := runner.New(cfg)
	if err != nil {
		return err
	}
	return r.Run(ctx)
}

// configure reads the runner's environment. The returned Config lacks Client.
func configure(getenv func(string) string, harnesses func(func(string) string) (map[string]agent.Harness, error)) (string, runner.Config, error) {
	address, token := getenv("SETER_ADDRESS"), getenv("SETER_RUNNER_TOKEN")
	if address == "" || token == "" {
		return "", runner.Config{}, usageError{errors.New("SETER_ADDRESS and SETER_RUNNER_TOKEN must be set")}
	}
	slots, err := parseSlots(getenv("SETER_RUNNER_SLOTS"))
	if err != nil {
		return "", runner.Config{}, usageError{err}
	}
	root, err := runnerRoot(getenv)
	if err != nil {
		return "", runner.Config{}, usageError{err}
	}
	var hostPath []string
	if value := getenv("SETER_RUNNER_HOST_PATH"); value != "" {
		hostPath = filepath.SplitList(value)
		for _, dir := range hostPath {
			if !filepath.IsAbs(dir) {
				return "", runner.Config{}, usageError{fmt.Errorf("SETER_RUNNER_HOST_PATH entry %q must be an absolute directory", dir)}
			}
		}
	}
	unshare := getenv("SETER_RUNNER_UNSHARE")
	if unshare != "" && !filepath.IsAbs(unshare) {
		return "", runner.Config{}, usageError{fmt.Errorf("SETER_RUNNER_UNSHARE %q must be an absolute path", unshare)}
	}
	var tasks int
	if v := getenv("SETER_RUNNER_TASKS_MAX"); v != "" {
		if tasks, err = strconv.Atoi(v); err != nil || tasks <= 0 {
			return "", runner.Config{}, usageError{fmt.Errorf("SETER_RUNNER_TASKS_MAX %q must be a positive integer", v)}
		}
	}
	var agentConfig *agent.Config
	if path := getenv("SETER_RUNNER_AGENT_CONFIG"); path != "" {
		if agentConfig, err = agent.LoadConfig(path, standalone.KnownCapabilities()); err != nil {
			return "", runner.Config{}, usageError{err}
		}
	}
	found, err := harnesses(getenv)
	if err != nil {
		return "", runner.Config{}, usageError{err}
	}
	return address, runner.Config{
		Token:       token,
		Build:       build(),
		Labels:      parseLabels(getenv("SETER_RUNNER_LABELS")),
		Slots:       slots,
		Harnesses:   found,
		Agent:       agentConfig,
		Root:        root,
		CacheRoot:   sharedCacheRoot(getenv),
		HostPath:    hostPath,
		Unshare:     unshare,
		RuntimeRoot: getenv("XDG_RUNTIME_DIR"),
		Remote:      getenv("SETER_RUNNER_REMOTE"),
		Sandbox: sandbox.Tools{
			Bwrap:    getenv("SETER_RUNNER_BWRAP"),
			Pasta:    getenv("SETER_RUNNER_PASTA"),
			CABundle: getenv("SETER_RUNNER_CA_BUNDLE"),
			Env:      getenv("SETER_RUNNER_ENV"),
		},
		Limits: runner.UnitLimits{
			CPUQuota:  getenv("SETER_RUNNER_CPU_QUOTA"),
			MemoryMax: getenv("SETER_RUNNER_MEMORY_MAX"),
			TasksMax:  tasks,
		},
	}, nil
}

func parseLabels(value string) []string {
	var labels []string
	for _, label := range strings.Split(value, ",") {
		if label = strings.TrimSpace(label); label != "" {
			labels = append(labels, label)
		}
	}
	return labels
}

// parseSlots reads "name=count,..." and rejects anything it cannot honour
// rather than dropping an entry, which would silently shrink capacity.
func parseSlots(value string) (map[string]int, error) {
	slots := make(map[string]int)
	for _, entry := range strings.Split(value, ",") {
		name, count, ok := strings.Cut(entry, "=")
		name = strings.TrimSpace(name)
		n, err := strconv.Atoi(strings.TrimSpace(count))
		if !ok || name == "" || err != nil || n <= 0 {
			return nil, fmt.Errorf("SETER_RUNNER_SLOTS entry %q must be name=count with a positive count", entry)
		}
		if _, dup := slots[name]; dup {
			return nil, fmt.Errorf("SETER_RUNNER_SLOTS names %q twice", name)
		}
		slots[name] = n
	}
	if len(slots) == 0 {
		return nil, errors.New("SETER_RUNNER_SLOTS must name at least one slot as name=count")
	}
	return slots, nil
}

func runnerRoot(getenv func(string) string) (string, error) {
	if root := getenv("SETER_RUNNER_ROOT"); root != "" {
		return root, nil
	}
	if data := getenv("XDG_DATA_HOME"); data != "" {
		return filepath.Join(data, "seter-runner"), nil
	}
	if home := getenv("HOME"); home != "" {
		return filepath.Join(home, ".local", "share", "seter-runner"), nil
	}
	return "", errors.New("SETER_RUNNER_ROOT, XDG_DATA_HOME or HOME must be set")
}

// sharedCacheRoot is where the shared caches by environment identity live. It
// is "" when no home is known, which leaves every work item an empty cache.
func sharedCacheRoot(getenv func(string) string) string {
	if cache := getenv("XDG_CACHE_HOME"); cache != "" {
		return filepath.Join(cache, "seter-runner")
	}
	if home := getenv("HOME"); home != "" {
		return filepath.Join(home, ".cache", "seter-runner")
	}
	return ""
}

// build identifies the binary to the control plane.
func build() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return ""
	}
	for _, setting := range info.Settings {
		if setting.Key == "vcs.revision" && setting.Value != "" {
			return setting.Value
		}
	}
	return info.Main.Version
}
