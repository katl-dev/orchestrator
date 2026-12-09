package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"

	"github.com/BurntSushi/toml"
	"github.com/katl-dev/orchestrator/internal/cli"
	"github.com/katl-dev/orchestrator/issues"
)

func main() {
	os.Exit(run(context.Background(), os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func run(ctx context.Context, args []string, _ io.Reader, stdout, stderr io.Writer) int {
	if len(args) > 0 {
		switch args[0] {
		case "decide", "approve", "logs":
			address, token := os.Getenv("SETER_ADDRESS"), os.Getenv("SETER_TOKEN")
			if address == "" || token == "" {
				_, _ = fmt.Fprintln(stderr, "seter: SETER_ADDRESS and SETER_TOKEN must be set")
				return 2
			}
			conn, err := cli.Dial(address, token)
			if err != nil {
				_, _ = fmt.Fprintln(stderr, "seter:", err)
				return 1
			}
			defer func() { _ = conn.Close() }()

			callCtx, stop := signal.NotifyContext(ctx, os.Interrupt, syscall.SIGTERM)
			defer stop()
			return cli.New(conn, token, stdout, stderr).Run(callCtx, args)
		case "issue":
			return runIssue(args, stdout, stderr)
		}
	}
	// Diagnostic writes are best effort so an unavailable stderr preserves the original exit status.
	_, _ = fmt.Fprintln(stderr, "usage: seter decide|approve|logs <attempt>, or seter issue decide --corpus FILE --draft FILE [--target FILE] [--decisions FILE]")
	return 2
}

func runIssue(args []string, stdout, stderr io.Writer) int {
	// Diagnostic writes are best effort so an unavailable stderr preserves the original exit status.
	if len(args) < 2 || args[1] != "decide" {
		_, _ = fmt.Fprintln(stderr, "usage: seter issue decide --corpus FILE --draft FILE [--target FILE] [--decisions FILE]")
		return 2
	}

	flags := flag.NewFlagSet("seter issue decide", flag.ContinueOnError)
	flags.SetOutput(stderr)
	target := flags.String("target", ".seter/target.toml", "target configuration file")
	corpus := flags.String("corpus", "", "issue snapshot JSON file")
	draft := flags.String("draft", "", "draft JSON file")
	decisions := flags.String("decisions", "", "decision result JSON file")
	if err := flags.Parse(args[2:]); err != nil {
		return 2
	}
	if flags.NArg() != 0 || *target == "" || *corpus == "" || *draft == "" {
		_, _ = fmt.Fprintln(stderr, "seter issue decide requires --corpus and --draft, a nonempty --target, and no positional arguments")
		return 2
	}

	if err := decide(*target, *corpus, *draft, *decisions, stdout); err != nil {
		_, _ = fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func decide(targetPath, corpusPath, draftPath, decisionsPath string, stdout io.Writer) error {
	var target struct {
		Intake issues.Config `toml:"intake"`
	}
	if _, err := toml.DecodeFile(targetPath, &target); err != nil {
		return fmt.Errorf("read target configuration %q: %w", targetPath, err)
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

	outcome, err := issues.NewIntake(target.Intake, corpus).Decide(draft, result.Decisions)
	if err != nil {
		return err
	}
	encoder := json.NewEncoder(stdout)
	encoder.SetIndent("", "  ")
	return encoder.Encode(outcome)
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
