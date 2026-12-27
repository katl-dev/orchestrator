package runner

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

// Reject taking the base's own files, using the head's path classes, limiting
// repairs to cited lines, or validating only the implementer's pre-fix edits.
func TestNitPathsBoundRepairsToApprovedPullRequest(t *testing.T) {
	repo := newRepo(t, false)
	config := string(gateTarget("exit 0", false, "[]", "10s"))
	const (
		cited   = "docs/nit.md"
		removed = "docs/removed.md"
		renamed = "docs/renamed.md"
		outside = "docs/outside.md"
		stacked = "docs/stacked.md"
		source  = "source.go"
	)
	writeTestFile(t, filepath.Join(repo.source, outside), "outside the pull request\n")
	writeTestFile(t, filepath.Join(repo.source, removed), "removed by the pull request\n")
	writeTestFile(t, filepath.Join(repo.source, target.ConfigPath), config+"\n[paths]\ndocumentation = [\"docs/**/*.md\"]\n")
	configCommit := repo.commit(t, "main", nil)
	base := repo.commit(t, "stack", map[string]string{
		stacked:           "belongs to the pull request's base\n",
		target.ConfigPath: config + "\n[paths]\ndocumentation = [\"**\"]\n",
	})
	fixtureGit(t, repo.source, "checkout", "-b", "topic", base)
	writeTestFile(t, filepath.Join(repo.source, cited), "cited line\nuncited line\n")
	writeTestFile(t, filepath.Join(repo.source, source), "package topic\n")
	fixtureGit(t, repo.source, "mv", removed, renamed)
	fixtureGit(t, repo.source, "add", "-A")
	fixtureGit(t, repo.source, "commit", "-m", "approved change")
	head := strings.TrimSpace(fixtureGit(t, repo.source, "rev-parse", "HEAD"))
	fixtureGit(t, repo.source, "push", repo.remote, "topic")

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	r := &Runner{layout: diskLayout{root: t.TempDir()}}
	if err := r.layout.ensureMirror(ctx, repo.remote); err != nil {
		t.Fatal(err)
	}
	lease := &apiv1.Lease{StartHead: head, ConfigCommit: configCommit, CommandTimeoutMillis: 10_000}
	role := &roles.Template{Role: "implementer", Paths: []string{"documentation"}}
	restricted, err := r.prepareNitScope(ctx, lease, role, base)
	if want := []string{cited, removed, renamed}; err != nil || !slices.Equal(restricted.paths, want) {
		t.Fatalf("restricted paths = %q, %v, want %q", restricted.paths, err, want)
	}
	noClassLease := &apiv1.Lease{StartHead: head, CommandTimeoutMillis: 10_000}
	unrestricted, err := r.prepareNitScope(ctx, noClassLease, &roles.Template{Role: "implementer"}, base)
	if want := []string{cited, removed, renamed, source}; err != nil || !slices.Equal(unrestricted.paths, want) {
		t.Fatalf("unrestricted paths = %q, %v, want %q", unrestricted.paths, err, want)
	}

	var primary []field.Location
	for _, path := range []string{stacked, cited, source, outside} {
		at, err := field.NewLocation(path, 1, func(string) (int, bool) { return 1, true })
		if err != nil {
			t.Fatal(err)
		}
		primary = append(primary, at)
	}
	eligible, excluded := restricted.partitionFindings(primary)
	if !slices.Equal(eligible, []int{1}) || !slices.Equal(excluded, []int{0, 2, 3}) {
		t.Fatalf("eligible findings = %v, excluded = %v, want [1] and [0 2 3]", eligible, excluded)
	}

	for _, tc := range []struct {
		name, path, renameTo, wantError string
		noClasses                       bool
	}{
		{name: "uncited line", path: cited},
		{name: "outside pull request", path: outside, wantError: outside},
		{name: "only in base", path: stacked, wantError: stacked},
		{name: "excluded by class", path: source, wantError: source},
		{name: "unrestricted still bounded", path: outside, wantError: outside, noClasses: true},
		{name: "unrestricted includes source", path: source, noClasses: true},
		{name: "rename to excluded path", path: cited, renameTo: "docs/new.md", wantError: "docs/new.md"},
		{name: "rename from excluded path", path: outside, renameTo: removed, wantError: outside},
		{name: "unchanged", wantError: "unchanged"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			worktree, cleanup, err := r.checkWorktree(ctx, lease, head)
			if err != nil {
				t.Fatal(err)
			}
			defer cleanup()
			switch {
			case tc.renameTo != "":
				fixtureGit(t, worktree, "mv", tc.path, tc.renameTo)
			case tc.path == cited:
				writeTestFile(t, filepath.Join(worktree, cited), "cited line\npolished uncited line\n")
			case tc.path != "":
				writeTestFile(t, filepath.Join(worktree, tc.path), "changed\n")
			}
			if tc.noClasses {
				assertNitTree(t, ctx, r, worktree, unrestricted, tc.wantError)
			} else {
				assertNitTree(t, ctx, r, worktree, restricted, tc.wantError)
			}
		})
	}

	t.Run("mechanical fix strays", func(t *testing.T) {
		worktree, cleanup, err := r.checkWorktree(ctx, lease, head)
		if err != nil {
			t.Fatal(err)
		}
		defer cleanup()
		writeTestFile(t, filepath.Join(worktree, cited), "clearer line\nuncited line\n")
		assertNitTree(t, ctx, r, worktree, restricted, "")
		fix := exec.CommandContext(ctx, "/bin/sh", "-ec", "printf 'rewrite\n' > "+outside)
		fix.Dir = worktree
		if out, err := fix.CombinedOutput(); err != nil {
			t.Fatalf("run mechanical fix: %v\n%s", err, out)
		}
		assertNitTree(t, ctx, r, worktree, restricted, outside)
	})

	t.Run("unreadable tree", func(t *testing.T) {
		if err := r.checkNitPaths(ctx, restricted, strings.Repeat("9", len(head))); err == nil || !strings.Contains(err.Error(), "read candidate paths") {
			t.Fatalf("missing tree returned %v, want comparison error", err)
		}
		if err := r.checkNitPaths(ctx, restricted, ""); err == nil {
			t.Fatal("empty tree reference passed")
		}
	})

	// Reject waiting for Git to finish when the caller has no deadline.
	t.Run("comparison times out", func(t *testing.T) {
		tree, err := r.commitTree(ctx, head)
		if err != nil {
			t.Fatal(err)
		}
		dir := t.TempDir()
		sh, err := exec.LookPath("sh")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := exec.LookPath("sleep"); err != nil {
			t.Fatal(err)
		}
		// If left to finish, Git produces an empty diff and exits successfully.
		if err := os.WriteFile(filepath.Join(dir, "git"), []byte("#!"+sh+"\nexec sleep 2\n"), 0o700); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
		scope := restricted
		scope.commandTimeout = 100 * time.Millisecond
		if err := r.checkNitPaths(t.Context(), scope, tree); err == nil || !strings.Contains(err.Error(), "read candidate paths") {
			t.Fatalf("stalled Git comparison returned %v, want a comparison failure", err)
		}
	})
}

func assertNitTree(t *testing.T, ctx context.Context, r *Runner, worktree string, scope nitScope, wantError string) {
	t.Helper()
	git, err := r.worktreeGitArgs(ctx, worktree)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := r.worktreeTree(ctx, git)
	if err != nil {
		t.Fatal(err)
	}
	err = r.checkNitPaths(ctx, scope, tree)
	if wantError == "" {
		if err != nil {
			t.Fatalf("candidate rejected: %v", err)
		}
	} else if err == nil || !strings.Contains(err.Error(), wantError) {
		t.Fatalf("candidate error = %v, want %q", err, wantError)
	}
}
