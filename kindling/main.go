// Command kindling is a single-process orchestrator that develops a repository
// from its GitHub issues. It applies the
// north star's ideas in one local process: the control loop is code, an agent
// is one bounded attempt with an explicit profile and a structured result, the
// agent works in a sandbox and kindling carries out every side effect, and
// every bit of state is rebuilt from GitHub.
//
// Usage:
//
//	kindling run -config kindling.toml     run the control loop, logging to stdout
//	kindling status -config kindling.toml  print what the running kindling is doing
//	kindling resync -config kindling.toml  ask the running kindling to look at GitHub now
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
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/agent"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

func main() {
	if len(os.Args) < 2 {
		usage()
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	configPath := fs.String("config", "kindling.toml", "configuration file")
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
		fmt.Fprintln(os.Stderr, "kindling:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Fprintln(os.Stderr, "usage: kindling run|status|resync [-config kindling.toml]")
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
	gh, err := github.New(cfg.Repo, nil)
	if err != nil {
		return err
	}
	k := control.New(cfg, gh, harnesses, log)
	ctx, kill := context.WithCancel(context.Background())
	defer kill()

	// The first signal drains and the second cancels the jobs' context.
	sigs := make(chan os.Signal, 2)
	signal.Notify(sigs, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigs)
	go func() {
		<-sigs
		k.Drain()
		<-sigs
		kill()
	}()
	return k.Run(ctx)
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

// client talks to the running kindling's Unix socket.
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
	resp, err := c.Get("http://kindling/status")
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	var st control.Status
	if err := json.NewDecoder(resp.Body).Decode(&st); err != nil {
		return err
	}
	fmt.Printf("%s: %d of %d slots in use\n\n", st.Repo, st.SlotsUsed, st.Slots)
	if st.Draining {
		fmt.Print("draining: running jobs finish, then kindling exits\n\n")
	}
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
	if err := w.Flush(); err != nil {
		return err
	}
	printStalls(os.Stdout, st)
	return nil
}

// printStalls writes what keeps the selection from progressing, if anything.
func printStalls(w io.Writer, st control.Status) {
	if st.Stalled {
		_, _ = fmt.Fprintln(w, "\nStalled: no selected issue is ready and nothing is in flight.")
	}
	if len(st.DeadEnds) > 0 {
		_, _ = fmt.Fprintln(w, "\nDead ends:")
	}
	for _, d := range st.DeadEnds {
		holds := make([]string, len(d.Holds))
		for i, n := range d.Holds {
			holds[i] = fmt.Sprintf("#%d", n)
		}
		_, _ = fmt.Fprintf(w, "%s %s: %s. Holds up %s. To clear it: %s.", d.Name(), d.Title, d.Reason, strings.Join(holds, ", "), d.Action)
		if d.Raise != 0 {
			_, _ = fmt.Fprintf(w, " Raised on #%d.", d.Raise)
		}
		_, _ = fmt.Fprintln(w)
	}
	if len(st.Cycles) > 0 {
		_, _ = fmt.Fprintln(w, "\nCycles:")
	}
	for _, c := range st.Cycles {
		_, _ = fmt.Fprintln(w, c.Text)
	}
}

func resync(configPath string) error {
	c, err := client(configPath)
	if err != nil {
		return err
	}
	resp, err := c.Post("http://kindling/resync", "", nil)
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
