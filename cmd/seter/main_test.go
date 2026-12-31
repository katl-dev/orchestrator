package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/issues"
)

// Invalid steering invocations must show usage even without API credentials.
func TestSteeringUsage(t *testing.T) {
	t.Setenv("SETER_ADDRESS", "")
	t.Setenv("SETER_TOKEN", "")
	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"scope", "7"}, "seter scope <issue> <milestone>"},
		{[]string{"scope", "0", "Next release"}, "seter scope <issue> <milestone>"},
		{[]string{"scope", "7", "Next", "release"}, "seter scope <issue> <milestone>"},
		{[]string{"pause", "work"}, "seter pause [release]"},
		{[]string{"pause", "release", "extra"}, "seter pause [release]"},
	} {
		var out, stderr bytes.Buffer
		code := run(t.Context(), tc.args, nil, &out, &stderr)
		if code != 2 || out.Len() != 0 || !strings.Contains(stderr.String(), tc.want) {
			t.Errorf("seter %q exited %d with stdout %q and stderr %q, want usage %q",
				tc.args, code, &out, &stderr, tc.want)
		}
	}
}

func TestIssueDecide(t *testing.T) {
	args := []string{
		"issue",
		"decide",
		"--target",
		"testdata/target.toml",
		"--corpus",
		"../../issues/testdata/intake.json",
		"--draft",
		"testdata/draft.json",
	}

	t.Run("file", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), append(args, "--decisions", "testdata/decisions.json"), nil, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d: %s", code, &stderr)
		}
		var outcome struct {
			File    bool `json:"file"`
			Reasons []struct {
				Issue int `json:"issue"`
			} `json:"reasons"`
		}
		if err := json.Unmarshal(stdout.Bytes(), &outcome); err != nil {
			t.Fatal(err)
		}
		if !outcome.File || len(outcome.Reasons) != 2 || outcome.Reasons[0].Issue != 862 || outcome.Reasons[1].Issue != 805 {
			t.Fatalf("stdout = %s; want File with #862 before #805", &stdout)
		}
	})

	t.Run("weak decision", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "decisions.json")
		if err := os.WriteFile(path, []byte(`{"decisions":[{"issue":529,"choice":"duplicate"}]}`), 0o600); err != nil {
			t.Fatal(err)
		}

		var stdout, stderr bytes.Buffer
		code := run(t.Context(), append(args, "--decisions", path), nil, &stdout, &stderr)
		if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "#529") {
			t.Fatalf("exit %d, stdout %q, stderr %q; want exit 1 with error naming #529", code, &stdout, &stderr)
		}
	})

	t.Run("unknown command", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), []string{"bogus"}, nil, &stdout, &stderr)
		if code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "usage:") {
			t.Fatalf("exit %d, stdout %q, stderr %q; want exit 2 with usage", code, &stdout, &stderr)
		}
	})

	t.Run("unknown target key", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "target.toml")
		data := []byte("[commands]\ncheck = [\"test\"]\ntimeout = \"1m\"\nchek = []\n")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), append(args, "--target", path), nil, &stdout, &stderr)
		if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "commands.chek") {
			t.Fatalf("exit %d, stdout %q, stderr %q; want exit 1 naming commands.chek", code, &stdout, &stderr)
		}
	})
}

// The graph uses the snapshot date and target configuration and rejects a
// snapshot with a missing identity or time instead of inferring either.
func TestIssueGraph(t *testing.T) {
	args := []string{"issue", "graph", "--target", "testdata/target.toml"}
	fixture := "../../issues/testdata/graph.json"
	t.Run("fixture", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		if code := run(t.Context(), append(args, "--snapshot", fixture), nil, &stdout, &stderr); code != 0 {
			t.Fatalf("exit %d: %s", code, &stderr)
		}
		var report issues.GraphReport
		if err := json.Unmarshal(stdout.Bytes(), &report); err != nil {
			t.Fatal(err)
		}
		if len(report.Finished) != 1 || report.Finished[0].Number != 1 ||
			len(report.ConditionsMet) != 1 || report.ConditionsMet[0].Number != 5 {
			t.Fatalf("stdout = %s, want finished #1 and conditions met for #5", &stdout)
		}
		if report.Cycles == nil || len(report.Cycles) != 0 || len(report.Days) != 14 || report.Days[13].Date != "2026-01-15" {
			t.Fatalf("stdout = %s, want an empty cycles list and 14 days ending on the snapshot date", &stdout)
		}
	})

	t.Run("invalid days", func(t *testing.T) {
		var stdout, stderr bytes.Buffer
		code := run(t.Context(), append(args, "--snapshot", fixture, "--days", "0"), nil, &stdout, &stderr)
		if code != 2 || stdout.Len() != 0 {
			t.Fatalf("exit %d, stdout %q, stderr %q, want exit 2 with no report", code, &stdout, &stderr)
		}
	})

	for name, contents := range map[string]string{
		"missing time":       `{"repository":"katl-dev/katl"}`,
		"missing repository": `{"at":"2026-01-15T12:00:00Z"}`,
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "graph.json")
			if err := os.WriteFile(path, []byte(contents), 0o600); err != nil {
				t.Fatal(err)
			}
			var stdout, stderr bytes.Buffer
			code := run(t.Context(), append(args, "--snapshot", path), nil, &stdout, &stderr)
			if code != 1 || stdout.Len() != 0 {
				t.Fatalf("exit %d, stdout %q, stderr %q, want exit 1 with no report", code, &stdout, &stderr)
			}
		})
	}
}
