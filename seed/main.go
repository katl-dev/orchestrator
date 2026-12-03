// Command seed is a disposable, single-process orchestrator that develops
// katl-orchestrator until katl-orchestrator can develop itself. It applies the
// north star's ideas in one local process: the control loop is code, an agent
// is one bounded attempt with an explicit profile and a structured result, the
// agent works in a sandbox and the seed carries out every side effect, and
// every bit of state is rebuilt from GitHub.
//
// Usage:
//
//	seed run -config seed.toml     run the control loop, logging to stdout
//	seed status -config seed.toml  print what the running seed is doing
//	seed resync -config seed.toml  ask the running seed to look at GitHub now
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
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/katl-dev/orchestrator/seed/internal/agent"
	"github.com/katl-dev/orchestrator/seed/internal/config"
	"github.com/katl-dev/orchestrator/seed/internal/control"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	configPath := fs.String("config", "seed.toml", "configuration file")
	_ = fs.Parse(os.Args[2:])

	var err error
	switch cmd {
	case "run":
		err = run(*configPath)
	case "status":
		err = status(*configPath)
	case "resync":
		err = resync(*configPath)
	default:
		usage()
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "seed:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: seed run|status|resync [-config seed.toml]")
	os.Exit(2)
}

func run(configPath string) error {
	cfg, err := config.Load(configPath, agent.Known())
	if err != nil {
		return err
	}
	log := slog.New(slog.NewTextHandler(os.Stdout, nil))
	harnesses, err := harnesses(cfg)
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return control.New(cfg, harnesses, log).Run(ctx)
}

// harnesses builds an adapter for each harness a role uses.
func harnesses(cfg *config.Config) (map[string]agent.Harness, error) {
	hs := map[string]agent.Harness{}
	for _, name := range cfg.UsedHarnesses() {
		h := cfg.Harnesses[name]
		a, err := agent.New(name, h.Bin, h.Auth, filepath.Join(cfg.StateDir, "harness", name))
		if err != nil {
			return nil, err
		}
		hs[name] = a
	}
	return hs, nil
}

// client talks to the running seed's Unix socket.
func client(configPath string) (*http.Client, error) {
	cfg, err := config.Load(configPath, agent.Known())
	if err != nil {
		return nil, err
	}
	sock := control.SocketPath(cfg.StateDir)
	return &http.Client{
		Timeout: 10 * time.Second,
		Transport: &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, "unix", sock)
		}},
	}, nil
}

func status(configPath string) error {
	c, err := client(configPath)
	if err != nil {
		return err
	}
	resp, err := c.Get("http://seed/status")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	var st control.Status
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return err
	}
	fmt.Printf("%s: %d of %d slots in use\n\n", st.Repo, st.SlotsUsed, st.Slots)
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ISSUE\tACTION\tJOB\tSPEND\tREASON")
	var total float64
	for _, is := range st.Issues {
		total += is.Spend
		j := "-"
		if is.Job != nil {
			j = fmt.Sprintf("%s for %s", is.Job.Kind, time.Since(is.Job.Started).Round(time.Second))
		}
		_, _ = fmt.Fprintf(w, "#%d\t%s\t%s\t$%.2f\t%s\n", is.Number, is.Action, j, is.Spend, is.Reason)
	}
	_, _ = fmt.Fprintf(w, "\t\ttotal\t$%.2f\t\n", total)
	return w.Flush()
}

func resync(configPath string) error {
	c, err := client(configPath)
	if err != nil {
		return err
	}
	resp, err := c.Post("http://seed/resync", "", nil)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, resp.Body)
	if resp.StatusCode != http.StatusAccepted {
		return fmt.Errorf("resync: %s", resp.Status)
	}
	return nil
}
