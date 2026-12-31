// Command kindling is a single-process orchestrator that develops a repository
// from its GitHub issues. It applies the
// north star's ideas in one local process: the control loop is code, an agent
// is one bounded attempt with an explicit profile and a structured result, the
// agent works in a sandbox, and kindling carries out every side effect. The
// control loop combines GitHub observations with a local store.
//
// Usage:
//
//	kindling run [-v] -config kindling.toml  run the control loop, logging what it does to stdout, every observation with -v
//	kindling check -config kindling.toml  load the configuration and probe the runtime as run does, then exit
//	kindling mounts -config kindling.toml  print the host paths a run needs, as systemd unit settings
//	kindling pin -config kindling.toml  make this binary the one the user service starts and print the path to start it by
//	kindling status [-v] -config kindling.toml  print the running jobs, or every issue with -v
//	kindling critical-path <issue> -config kindling.toml  print the longest chain of open work leading to an issue
//	kindling resync -config kindling.toml  ask the running kindling to look at GitHub now
//	kindling reload -config kindling.toml  ask the running kindling to read its configuration file again
//
// Without -config, use a non-empty KINDLING_CONFIG or default to kindling.toml.
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control"
	"github.com/katl-dev/orchestrator/kindling/internal/control/selfupdate"
	"github.com/katl-dev/orchestrator/kindling/internal/control/status"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
	"github.com/katl-dev/orchestrator/kindling/internal/proc"
	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	fs.String("config", "kindling.toml", "configuration file (uses non-empty KINDLING_CONFIG if -config is omitted)")
	verbose := fs.Bool("v", false, "run: log every observation, not only what kindling does; status: list every issue, not only the running jobs")
	fs.BoolVar(verbose, "verbose", false, "same as -v")
	var issue int
	var err error
	if cmd == "critical-path" {
		issue, err = parseCriticalPathIssue(fs, os.Args[2:])
	} else {
		err = fs.Parse(os.Args[2:])
	}

	var configPath string
	if err == nil {
		configPath, err = resolveConfigPath(fs)
	}
	if err == nil {
		switch cmd {
		case "run":
			err = run(configPath, *verbose)
		case "check":
			err = check(configPath)
		case "mounts":
			err = mounts(configPath)
		case "pin":
			err = pin(configPath)
		case "status":
			err = showStatus(configPath, *verbose)
		case "critical-path":
			err = criticalPath(configPath, issue)
		case "resync":
			err = resync(configPath)
		case "reload":
			err = reload(configPath)
		default:
			usage()
		}
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "kindling:", err)
		os.Exit(1)
	}
}

func parseCriticalPathIssue(fs *flag.FlagSet, args []string) (int, error) {
	if err := fs.Parse(args); err != nil {
		return 0, err
	}
	number := fs.Arg(0)
	issue, err := strconv.Atoi(number)
	if err != nil || issue <= 0 {
		return 0, fmt.Errorf("critical-path needs a positive issue number")
	}
	// Parse stops at the issue number. Reuse this FlagSet so flags on either
	// side count as explicit when choosing the instance.
	if err := fs.Parse(fs.Args()[1:]); err != nil {
		return 0, err
	}
	if fs.NArg() != 0 {
		return 0, fmt.Errorf("critical-path takes exactly one issue number")
	}
	return issue, nil
}

func resolveConfigPath(fs *flag.FlagSet) (string, error) {
	configFlag := fs.Lookup("config")
	var explicit bool
	fs.Visit(func(f *flag.Flag) {
		if f == configFlag {
			explicit = true
		}
	})
	if explicit {
		return configFlag.Value.String(), nil
	}
	if path := os.Getenv("KINDLING_CONFIG"); path != "" {
		if _, err := os.ReadFile(path); err != nil {
			return "", fmt.Errorf("KINDLING_CONFIG: %w", err)
		}
		return path, nil
	}
	return configFlag.DefValue, nil
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: kindling run|check|mounts|pin|status|resync|reload [-v] [-config kindling.toml]")
	fmt.Fprintln(os.Stderr, "       kindling critical-path <issue> [-config kindling.toml]")
	fmt.Fprintln(os.Stderr, "Without -config, use a non-empty KINDLING_CONFIG or default to kindling.toml.")
	os.Exit(2)
}

// prepare validates the runtime and optional issue status mapping before opening the store.
func prepare(ctx context.Context, configPath string, log *slog.Logger) (*control.Kindling, error) {
	cfg, err := config.Load(configPath, agent.Known())
	if err != nil {
		return nil, err
	}
	key, err := github.ReadKey(cfg.GitHub.PrivateKey)
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, cfg.Limits.AttemptTimeout.Duration)
	defer cancel()
	runtime, err := agent.ReadRuntime()
	if err != nil {
		return nil, err
	}
	if err := proc.RequireNixSandbox(ctx, runtime.ProbeShell); err != nil {
		return nil, err
	}
	hs, err := harnesses(ctx, cfg, runtime)
	if err != nil {
		return nil, err
	}
	gh, err := github.New(cfg.Repo, github.App{ID: cfg.GitHub.AppID, Key: key}, nil, log)
	if err != nil {
		return nil, err
	}
	k := control.New(cfg, gh, hs, log)
	k.CA = runtime.CA
	if err := k.CheckIssueStatus(ctx); err != nil {
		return nil, err
	}
	return k, nil
}

// check reports whether this binary could run with the configuration.
func check(configPath string) error {
	ctx, stop := proc.TermContext(context.Background())
	defer stop()
	_, err := prepare(ctx, configPath, slog.Default())
	return err
}

// mounts prints what a service that hides the home folder must bind back.
func mounts(configPath string) error {
	cfg, err := config.Load(configPath, agent.Known())
	if err != nil {
		return err
	}
	write, read, err := cfg.HostPaths()
	if err != nil {
		return err
	}
	for _, p := range write {
		fmt.Println("BindPaths=" + p)
	}
	for _, p := range read {
		fmt.Println("BindReadOnlyPaths=" + p)
	}
	return nil
}

func pin(configPath string) error {
	cfg, err := config.Load(configPath, agent.Known())
	if err != nil {
		return err
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	path, err := selfupdate.Pin(ctx, cfg.StateDir, self)
	if err != nil {
		return err
	}
	fmt.Println(path)
	return nil
}

func run(configPath string, verbose bool) error {
	level := slog.LevelInfo
	if verbose {
		level = slog.LevelDebug
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{Level: level}))
	ctx, kill := context.WithCancel(context.Background())
	defer kill()
	k, err := prepare(ctx, configPath, log)
	if err != nil {
		return err
	}

	// The first signal drains. The second also cancels running agent turns.
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	go func() {
		<-sigs
		k.Stop()
		<-sigs
		kill()
	}()
	if err := k.Run(ctx); err != nil {
		return err
	}
	next := k.Next()
	if next == "" {
		return nil
	}
	// Replacing the process keeps its ID, so the service manager and the
	// terminal still own it. Run has released the state lock and the socket.
	log.Info("switching to a newer kindling", "binary", next)
	return fmt.Errorf("run %s: %w", next, syscall.Exec(next, append([]string{next}, os.Args[1:]...), os.Environ()))
}

// harnesses builds an adapter for each harness a role uses.
func harnesses(ctx context.Context, cfg *config.Config, runtime agent.Runtime) (map[string]agent.Harness, error) {
	closure, err := proc.Closure(ctx, runtime.Tools...)
	if err != nil {
		return nil, err
	}
	work, err := os.MkdirTemp("", "kindling-probe-")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(work) }()
	var path []string
	for _, tool := range runtime.Tools {
		path = append(path, filepath.Join(tool, "bin"))
	}
	env := sandbox.Env{Vars: map[string]string{"PATH": strings.Join(path, ":")}, Closure: closure}
	probe := func(ctx context.Context, argv, harnessClosure []string) (string, error) {
		box := sandbox.Box{Env: env, CA: runtime.CA, Work: work, Harness: harnessClosure}
		cmd, closeFiles, err := box.Command(ctx, argv)
		if err != nil {
			return "", err
		}
		defer closeFiles()
		var stderr strings.Builder
		cmd.Stderr = &stderr
		output, err := cmd.Output()
		if err != nil {
			return "", fmt.Errorf("%w: %s", err, strings.TrimSpace(stderr.String()))
		}
		return string(output), nil
	}

	hs := map[string]agent.Harness{}
	for _, name := range cfg.UsedHarnesses() {
		h := cfg.Harnesses[name]
		a, err := agent.New(ctx, name, runtime.Harnesses[name], h.Version, h.Auth, filepath.Join(cfg.StateDir, "harness", name), probe)
		if err != nil {
			return nil, err
		}
		hs[name] = a
	}
	return hs, nil
}

// client talks to the running kindling's Unix socket.
func client(configPath string) (*http.Client, error) {
	cfg, err := config.Load(configPath, agent.Known())
	if err != nil {
		return nil, err
	}
	sock := status.SocketPath(cfg.StateDir)
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		}},
	}, nil
}

func awaitStatus(c *http.Client) (status.Status, error) {
	fetch := func() (status.Status, error) {
		resp, err := c.Get("http://kindling/status")
		if err != nil {
			return status.Status{}, err
		}
		defer func() { _ = resp.Body.Close() }()
		return status.Decode(resp.Body)
	}
	return awaitSynced(fetch, os.Stderr, time.Second)
}

func showStatus(configPath string, verbose bool) error {
	c, err := client(configPath)
	if err != nil {
		return err
	}
	st, err := awaitStatus(c)
	if err != nil {
		return err
	}
	return printStatus(os.Stdout, st, verbose, time.Now())
}

func criticalPath(configPath string, issue int) error {
	c, err := client(configPath)
	if err != nil {
		return err
	}
	if _, err := awaitStatus(c); err != nil {
		return err
	}
	body, err := request(c, http.MethodGet, fmt.Sprintf("critical-path/%d", issue), http.StatusOK)
	if err != nil {
		return err
	}
	defer func() { _ = body.Close() }()
	var path status.CriticalPath
	if err := json.NewDecoder(body).Decode(&path); err != nil {
		return err
	}
	return printCriticalPath(os.Stdout, issue, path)
}

func resync(configPath string) error {
	return post(configPath, "resync", http.StatusAccepted)
}

// reload has the running kindling read the file it was started with, which
// need not be configPath; configPath only finds its socket.
func reload(configPath string) error {
	return post(configPath, "reload", http.StatusNoContent)
}

// post asks the running kindling for action and reports the error it answers.
func post(configPath, action string, want int) error {
	c, err := client(configPath)
	if err != nil {
		return err
	}
	body, err := request(c, http.MethodPost, action, want)
	if err != nil {
		return err
	}
	_ = body.Close()
	return nil
}

// request returns the response body on success. The caller closes it.
func request(c *http.Client, method, path string, want int) (io.ReadCloser, error) {
	req, err := http.NewRequest(method, "http://kindling/"+path, nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != want {
		defer func() { _ = resp.Body.Close() }()
		body, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("%s: %s: %s", path, resp.Status, strings.TrimSpace(string(body)))
	}
	return resp.Body, nil
}
