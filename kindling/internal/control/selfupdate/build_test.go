package selfupdate

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
)

// newUpdater returns an updater of a repository that watches kindling/.
func newUpdater(t *testing.T) (*Updater, *gitwstest.Repo) {
	t.Helper()
	r := gitwstest.NewRepo(t)
	cfg := &config.Config{}
	cfg.Self.Sources, cfg.Self.Update = []string{"kindling/"}, true
	u := New(func() *config.Config { return cfg }, slog.New(slog.DiscardHandler), r.WS, func() string { return "origin/main" })
	return u, r
}

func check(t *testing.T, u *Updater) {
	t.Helper()
	if _, err := u.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// Reject a hash of the raw source directory, a tree in the wrong object
// format, and a build identity reader that only uses VCS metadata.
func TestPackagedSourceTree(t *testing.T) {
	t.Setenv("GIT_DEFAULT_HASH", "sha256")
	r := gitwstest.NewRepo(t)
	r.Commit("main", map[string]string{
		".gitignore":    "kindling/kindling.toml\n",
		"kindling/tool": "#!/bin/sh\n",
	}, "package files")
	r.Run(r.Origin, "update-index", "--chmod=+x", "kindling/tool")
	r.Run(r.Origin, "commit", "-qm", "mark tool executable")
	want := r.Run(r.Origin, "rev-parse", "main^{tree}")
	format := r.Run(r.Origin, "rev-parse", "--show-object-format")

	source := filepath.Join(t.TempDir(), "source")
	r.Run("", "clone", "-q", r.Origin, source)
	if err := os.RemoveAll(filepath.Join(source, ".git")); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(source, ".jj"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"kindling/kindling.toml", ".jj/repo"} {
		if err := os.WriteFile(filepath.Join(source, path), []byte("local\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("GIT_DEFAULT_HASH", "sha1")
	cmd := exec.CommandContext(t.Context(), "../../../source-tree", source, format)
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("source-tree: %v\n%s", err, out)
	}
	if got := strings.TrimSpace(string(out)); got != want {
		t.Fatalf("source tree = %q, want %q", got, want)
	}
	file := filepath.Join(t.TempDir(), "kindling-source-tree")
	if err := os.WriteFile(file, out, 0o644); err != nil {
		t.Fatal(err)
	}
	previous := sourceTreeFile
	t.Cleanup(func() { sourceTreeFile = previous })
	sourceTreeFile = file
	if commit, tree := readBuildIdentity(); commit != "" || tree != want {
		t.Fatalf("packaged identity = (%q, %q), want tree %s", commit, tree, want)
	}
}

// Reject a match from a merged side branch and a failed lookup cached across
// syncs. Once the same tree reaches first-parent history, the warning clears.
func TestResolveBuildRetriesOnDefaultBranch(t *testing.T) {
	u, r := newUpdater(t)
	const topic = "build-source"
	r.Commit(topic, map[string]string{"kindling/x.go": "package main\n"}, "build source")
	u.Identify("", r.Run(r.Origin, "rev-parse", topic+"^{tree}"))
	r.Commit("main", map[string]string{"docs/x.md": "Notes\n"}, "independent change")
	r.Run(r.Origin, "merge", "--no-ff", "-qm", "merge build source", topic)

	check(t, u)
	if got, _ := u.Status(); !strings.Contains(got, "the rebuild rule is off") {
		t.Fatalf("side branch tree gave build status %q, want a warning", got)
	}

	r.Run(r.Origin, "restore", "--source="+topic, "--staged", "--worktree", ".")
	r.Run(r.Origin, "commit", "-qm", "match the build tree")
	check(t, u)
	if identity, behind := u.Status(); identity != "" || behind != "" {
		t.Errorf("matching build still reports build = %q, behind = %q", identity, behind)
	}
}

// Reject using the deadline of a reverted source change for a later change.
func TestUpdateClearsDelayWhenSourcesMatch(t *testing.T) {
	u, r := newUpdater(t)
	now := time.Now()
	u.Now = func() time.Time { return now }
	u.Identify(r.Run(r.Origin, "rev-parse", "main"), "")
	head := r.Commit("main", map[string]string{"kindling/x.go": "package main\n"}, "update kindling")
	check(t, u)

	now = now.Add(updateDelay)
	r.Run(r.Origin, "revert", "--no-edit", head)
	check(t, u)
	if u.Due(false) {
		t.Fatal("matching sources kept the old update deadline")
	}

	r.Commit("main", map[string]string{"kindling/y.go": "package main\n"}, "update kindling again")
	check(t, u)
	if u.Due(false) {
		t.Fatal("new source change used the previous update deadline")
	}
}
