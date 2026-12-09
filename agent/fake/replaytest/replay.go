// Package replaytest prepares recorded harness sessions for integration tests.
package replaytest

import (
	"bytes"
	"embed"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"testing"
)

//go:embed testdata/*/*.jsonl
var recordings embed.FS

func Build(t *testing.T, pkg string) []byte {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "replay-harness")
	cmd := exec.CommandContext(t.Context(), "go", "build", "-o", bin, pkg)
	if output, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build replay harness: %v\n%s", err, output)
	}
	data, err := os.ReadFile(bin)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// Install adds the replay executable to PATH and isolates adapter configuration.
func Install(t *testing.T, bin []byte, harness string) string {
	t.Helper()
	dir := t.TempDir()
	Write(t, filepath.Join(dir, harness), bin, 0o700)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("SETER_REPLAY_DIR", dir)
	t.Setenv("CLAUDE_CONFIG_DIR", dir)
	t.Setenv("CODEX_HOME", dir)
	return dir
}

// Turn stages a recording, optionally replacing the reviewer's summary.
func Turn(t *testing.T, dir, harness, recording string, n int, summary string) {
	t.Helper()
	data, err := recordings.ReadFile("testdata/" + harness + "/" + recording + ".jsonl")
	if err != nil {
		t.Fatal(err)
	}
	if summary != "" {
		data = bytes.ReplaceAll(data, []byte("Ready to merge."), []byte(summary))
	}
	Write(t, filepath.Join(dir, strconv.Itoa(n)+".jsonl"), data, 0o600)
}

func Write(t *testing.T, path string, data []byte, mode os.FileMode) {
	t.Helper()
	if err := os.WriteFile(path, data, mode); err != nil {
		t.Fatal(err)
	}
}
