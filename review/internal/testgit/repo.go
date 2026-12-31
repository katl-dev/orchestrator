// Package testgit builds local fixture trees for review tests.
package testgit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// New returns fixture writers and a Git reader addressed to the object store.
func New(t *testing.T) (write func(string, string), remove func(string), commit func() string, git func(...string) ([]byte, error)) {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) string {
		t.Helper()
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		out, err := cmd.CombinedOutput()
		if err != nil {
			t.Fatalf("git %q: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	run("init", "-q")
	run("config", "user.name", "Test")
	run("config", "user.email", "test@example.invalid")
	write = func(name, content string) {
		t.Helper()
		file := filepath.Join(dir, name)
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	remove = func(name string) {
		t.Helper()
		if err := os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	commit = func() string {
		run("add", "-A")
		run("commit", "-qm", "step")
		return run("rev-parse", "HEAD")
	}
	git = func(args ...string) ([]byte, error) {
		cmd := exec.Command("git", append([]string{"--git-dir", filepath.Join(dir, ".git")}, args...)...)
		cmd.Dir = filepath.Dir(dir)
		return cmd.Output()
	}
	return write, remove, commit, git
}
