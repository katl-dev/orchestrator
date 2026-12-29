package main

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	"github.com/katl-dev/orchestrator/agent/standalone"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/internal/cli"
	"github.com/katl-dev/orchestrator/internal/issuegraph"
	"github.com/katl-dev/orchestrator/internal/local"
	"github.com/katl-dev/orchestrator/issues"
	"github.com/katl-dev/orchestrator/target"
)

func main() {
	if code, handled := runnerHelper(os.Args[0], os.Args[1:]); handled {
		os.Exit(code)
	}
	os.Exit(run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func apiCredentials(lookup func(string) (string, bool)) (address, token string, err error) {
	address, addressSet := lookup("SETER_ADDRESS")
	token, tokenSet := lookup("SETER_TOKEN")
	if !addressSet && !tokenSet {
		return local.Credentials(lookup)
	}
	if address == "" || token == "" {
		return "", "", errors.New("SETER_ADDRESS and SETER_TOKEN must be set together")
	}
	return address, token, nil
}

func run(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "status":
			// Deliberate duplication: internal/cli/status.go also validates status
			// arguments. Share this when CLI dispatch can validate before dialing.
			if len(args) != 1 {
				break
			}
			fallthrough
		case "decide", "approve", "logs", "budget", "scope", "pause":
			if usage := cli.SteeringUsage(args); usage != "" {
				_, _ = fmt.Fprintln(stderr, "usage:", usage)
				return 2
			}
			address, token, err := apiCredentials(os.LookupEnv)
			if err != nil {
				_, _ = fmt.Fprintln(stderr, "seter:", err)
				return 2
			}
			conn, err := apitransport.Dial(address)
			if err != nil {
				_, _ = fmt.Fprintln(stderr, "seter:", err)
				return 1
			}
			defer func() { _ = conn.Close() }()

			callCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
			defer stop()
			return cli.New(conn, token, stdout, stderr).Run(callCtx, args)
		case "attempt":
			return runAttempt(ctx, args[1:], stdout, stderr)
		case "issue":
			return runIssue(ctx, args[1:], stdout, stderr)
		case "local":
			return runLocal(ctx, args[1:], stderr)
		}
	}
	// Diagnostic writes are best effort so an unavailable stderr preserves the original exit status.
	_, _ = fmt.Fprintln(stderr, "usage: seter status, seter budget, seter decide, seter approve, seter logs <attempt>, seter scope <issue> <milestone>, seter pause [release], or "+issueUsage+", or seter attempt -profile H/M/E -role R -brief FILE -dir DIR -config AGENT.toml [-spend USD] [-runtime DUR]"+localUsage)
	return 2
}

const issueUsage = "seter issue decide --corpus FILE --draft FILE [--target FILE] [--decisions FILE], or " +
	"seter issue graph (--snapshot FILE | --repo OWNER/NAME) [--target FILE] [--days N]"

func runIssue(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "decide":
			return runIssueDecide(args[1:], stdout, stderr)
		case "graph":
			ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
			defer stop()
			return runIssueGraph(ctx, args[1:], stdout, stderr, nil, time.Now)
		}
	}
	_, _ = fmt.Fprintln(stderr, "usage: "+issueUsage)
	return 2
}

func runIssueDecide(args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("seter issue decide", flag.ContinueOnError)
	flags.SetOutput(stderr)
	targetPath := flags.String("target", target.ConfigPath, "target configuration file")
	corpus := flags.String("corpus", "", "issue snapshot JSON file")
	draft := flags.String("draft", "", "draft JSON file")
	decisions := flags.String("decisions", "", "decision result JSON file")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *targetPath == "" || *corpus == "" || *draft == "" {
		_, _ = fmt.Fprintln(stderr, "seter issue decide requires --corpus and --draft, a nonempty --target, and no positional arguments")
		return 2
	}

	if err := decide(*targetPath, *corpus, *draft, *decisions, stdout); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func decide(targetPath, corpusPath, draftPath, decisionsPath string, stdout io.Writer) error {
	cfg, err := readTarget(targetPath)
	if err != nil {
		return err
	}
	var corpus []issues.Issue
	if err := readJSON(corpusPath, &corpus); err != nil {
		return err
	}
	var draft issues.Draft
	if err := readJSON(draftPath, &draft); err != nil {
		return err
	}
	var result struct {
		Decisions []issues.Decision `json:"decisions"`
	}
	if decisionsPath != "" {
		if err := readJSON(decisionsPath, &result); err != nil {
			return err
		}
	}

	outcome, err := issues.NewIntake(cfg.Intake, corpus).Decide(draft, result.Decisions)
	if err != nil {
		return err
	}
	return writeIssueJSON(stdout, outcome)
}

func runIssueGraph(ctx context.Context, args []string, stdout, stderr io.Writer, transport http.RoundTripper, now func() time.Time) int {
	flags := flag.NewFlagSet("seter issue graph", flag.ContinueOnError)
	flags.SetOutput(stderr)
	targetPath := flags.String("target", target.ConfigPath, "target configuration file")
	snapshotPath := flags.String("snapshot", "", "issue graph snapshot JSON file")
	repository := flags.String("repo", "", "GitHub repository (owner/name), using your GitHub CLI sign-in")
	days := flags.Int("days", 14, "number of UTC dates to include, counting the snapshot date")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	sources := 0
	flags.Visit(func(f *flag.Flag) {
		if f.Name == "snapshot" || f.Name == "repo" {
			sources++
		}
	})
	if flags.NArg() != 0 || *targetPath == "" || sources != 1 || (*snapshotPath == "" && *repository == "") || *days < 1 {
		_, _ = fmt.Fprintln(stderr, "seter issue graph requires exactly one of --snapshot or --repo, a nonempty --target, --days of at least 1, and no positional arguments")
		return 2
	}
	if err := issueGraph(ctx, *targetPath, *snapshotPath, *repository, *days, stdout, transport, now); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func issueGraph(ctx context.Context, targetPath, snapshotPath, repository string, days int, stdout io.Writer, transport http.RoundTripper, now func() time.Time) error {
	cfg, err := readTarget(targetPath)
	if err != nil {
		return err
	}
	var snapshot issues.GraphSnapshot
	if repository != "" {
		snapshot, err = issuegraph.Read(ctx, repository, now(), cfg.Labels, transport)
	} else {
		err = readJSON(snapshotPath, &snapshot)
	}
	if err != nil {
		return err
	}
	report, err := issues.EvaluateGraph(snapshot, cfg.Labels, cfg.Intake.RequiredSection, days)
	if err != nil {
		return fmt.Errorf("evaluate %q: %w", cmp.Or(snapshotPath, repository), err)
	}
	return writeIssueJSON(stdout, report)
}

func readTarget(path string) (target.Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return target.Config{}, fmt.Errorf("read target configuration %q: %w", path, err)
	}
	cfg, err := target.Parse(data)
	if err != nil {
		return target.Config{}, fmt.Errorf("parse target configuration %q: %w", path, err)
	}
	return cfg, nil
}

func writeIssueJSON(stdout io.Writer, value any) error {
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(value)
}

func readJSON(path string, dst any) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, dst); err != nil {
		return fmt.Errorf("decode %q: %w", path, err)
	}
	return nil
}

func runAttempt(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	flags := flag.NewFlagSet("seter attempt", flag.ContinueOnError)
	flags.SetOutput(stderr)
	var opts standalone.Options
	flags.StringVar(&opts.Profile, "profile", "", "harness/model/effort")
	flags.StringVar(&opts.Role, "role", "", "role template name")
	flags.StringVar(&opts.BriefFile, "brief", "", "brief file")
	flags.StringVar(&opts.Dir, "dir", "", "working directory to expose to the harness")
	flags.StringVar(&opts.ConfigFile, "config", "", "agent configuration file")
	spend := flags.Float64("spend", 0, "attempt spend limit in dollars (default from role)")
	runtime := flags.Duration("runtime", 0, "turn runtime limit (default from role)")
	if err := flags.Parse(args); err != nil {
		return 2
	}
	if flags.NArg() != 0 || opts.Profile == "" || opts.Role == "" ||
		opts.BriefFile == "" || opts.Dir == "" || opts.ConfigFile == "" {
		_, _ = fmt.Fprintln(stderr, "seter attempt requires -profile, -role, -brief, -dir and -config, with no positional arguments")
		return 2
	}
	flags.Visit(func(f *flag.Flag) {
		switch f.Name {
		case "spend":
			opts.Spend = spend
		case "runtime":
			opts.Runtime = runtime
		}
	})
	attempt, err := standalone.Load(opts, os.Getenv)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "seter attempt:", err)
		return 2
	}
	attempt.Stderr = stderr
	ctx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
	defer stop()
	report, err := standalone.Run(ctx, attempt)
	if err != nil {
		_, _ = fmt.Fprintln(stderr, "seter attempt:", err)
	}
	if err := json.NewEncoder(stdout).Encode(report); err != nil {
		_, _ = fmt.Fprintln(stderr, "seter attempt:", err)
		return 1
	}
	if report.End != agent.EndDone {
		return 1
	}
	return 0
}
