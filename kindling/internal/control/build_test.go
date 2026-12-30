package control

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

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
	cmd := exec.CommandContext(t.Context(), "../../source-tree", source, format)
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
	f := priorityFixture(t, issue.LabelTask)
	f.s.config().Self.Sources = []string{"kindling/"}
	f.s.setBuildCommit("")
	const topic = "build-source"
	f.repo.Commit(topic, map[string]string{"kindling/x.go": "package main\n"}, "build source")
	f.s.builtTree = f.repo.Run(f.repo.Origin, "rev-parse", topic+"^{tree}")
	f.repo.Commit("main", map[string]string{"docs/x.md": "Notes\n"}, "independent change")
	f.repo.Run(f.repo.Origin, "merge", "--no-ff", "-qm", "merge build source", topic)

	ctx := context.Background()
	if err := f.s.checkBuild(ctx); err != nil {
		t.Fatal(err)
	}
	if got := f.s.snapshot().Build; !strings.Contains(got, "the rebuild rule is off") {
		t.Fatalf("side branch tree gave build status %q, want a warning", got)
	}

	f.repo.Run(f.repo.Origin, "restore", "--source="+topic, "--staged", "--worktree", ".")
	f.repo.Run(f.repo.Origin, "commit", "-qm", "match the build tree")
	if err := f.s.checkBuild(ctx); err != nil {
		t.Fatal(err)
	}
	if st := f.s.snapshot(); st.Build != "" || st.Behind != "" {
		t.Errorf("matching build still reports build = %q, behind = %q", st.Build, st.Behind)
	}
}
