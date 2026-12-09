package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIssueDecide(t *testing.T) {
	args := []string{
		"issue", "decide",
		"--target", "testdata/target.toml",
		"--corpus", "../../issues/testdata/intake.json",
		"--draft", "testdata/draft.json",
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
