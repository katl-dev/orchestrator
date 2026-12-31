package gitws_test

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws"
	"github.com/katl-dev/orchestrator/kindling/internal/control/gitws/gitwstest"
	"github.com/katl-dev/orchestrator/review/spread"
)

// Reject killing Git before it can release the index lock it holds during add.
func TestCancelledStageReleasesIndexLock(t *testing.T) {
	r := gitwstest.NewRepo(t)
	ctx := t.Context()
	work, err := r.WS.Checkout(ctx, 7, "main")
	if err != nil {
		t.Fatal(err)
	}
	lock := r.Run(work, "rev-parse", "--path-format=absolute", "--git-path", "index.lock")
	const marker = "filter-stalled"
	r.Run(work, "config", "filter.stall.clean", "sh -c ': > "+marker+"; exec sleep 30'")
	if err := os.WriteFile(filepath.Join(work, ".gitattributes"), []byte("a.txt filter=stall\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("changed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	gitwstest.CancelAt(t, filepath.Join(work, marker), func() {
		if _, err := os.Stat(lock); err != nil {
			t.Fatalf("Git did not take the index lock before running the filter: %v", err)
		}
	}, func(ctx context.Context) error {
		return r.WS.Stage(ctx, work, "")
	})
	if _, err := os.Stat(lock); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("index lock after cancellation: stat returned %v, want no lock", err)
	}
	r.Run(work, "config", "--unset", "filter.stall.clean")
	if err := r.WS.Stage(ctx, work, ""); err != nil {
		t.Fatalf("stage after cancellation: %v", err)
	}
}

// Reject a lock that ignores cancellation or leaves the zero value unusable.
func TestLockMirrorHonoursContext(t *testing.T) {
	var w gitws.Workspace
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	unlock, err := w.LockMirror(ctx)
	if err != nil {
		t.Fatal(err)
	}

	cancelled, cancelWait := context.WithCancel(context.Background())
	cancelWait()
	result := make(chan error, 1)
	go func() {
		release, err := w.LockMirror(cancelled)
		if err == nil {
			release()
		}
		result <- err
	}()
	select {
	case err := <-result:
		unlock()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("lock while held returned %v, want context.Canceled", err)
		}
	case <-ctx.Done():
		unlock()
		t.Fatal("a cancelled caller waited for the mirror")
	}

	unlock, err = w.LockMirror(ctx)
	if err != nil {
		t.Fatal(err)
	}
	unlock()
}

// Reject credentials in argv or config, token refreshes for local commands,
// and commits that inherit the operator's Git identity.
func TestWorkspaceAppCredentialAndIdentity(t *testing.T) {
	r := gitwstest.NewRepo(t)
	ctx := context.Background()
	const token = "installation-credential"
	calls := 0
	r.Token = func(context.Context) (string, error) {
		calls++
		return token, nil
	}
	cmd, err := r.WS.GitCommand(ctx, r.WS.Mirror(), "", nil, "fetch", "origin")
	if err != nil {
		t.Fatal(err)
	}
	if slices.ContainsFunc(cmd.Args, func(arg string) bool { return strings.Contains(arg, token) }) {
		t.Fatal("credential in git arguments")
	}
	if !slices.Contains(cmd.Env, gitws.GitTokenEnv+"="+token) {
		t.Fatal("credential missing from remote git environment")
	}
	// Exercise the real helper with the remote command's options and
	// environment, without leaving the machine.
	fill := exec.Command(cmd.Path, append(cmd.Args[1:len(cmd.Args)-2], "credential", "fill")...)
	fill.Env = append(cmd.Env, "GIT_TERMINAL_PROMPT=0")
	fill.Stdin = strings.NewReader("protocol=https\nhost=github.com\n\n")
	out, err := fill.CombinedOutput()
	if err != nil || !strings.Contains(string(out), "username=x-access-token\npassword="+token+"\n") {
		t.Fatalf("git credential fill did not return the App credential, err = %v", err)
	}

	if err := r.WS.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	config, err := os.ReadFile(filepath.Join(r.WS.Mirror(), "config"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(config), token) || strings.Contains(string(config), "credential") {
		t.Fatal("credential or helper stored in mirror config")
	}

	work, err := r.WS.Checkout(ctx, 7, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "new.txt"), []byte("new\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head, err := r.WS.Commit(ctx, work, "record change")
	if err != nil || head == "" {
		t.Fatalf("commit = %q, %v", head, err)
	}
	const want = "kindling[bot] <56+kindling[bot]@users.noreply.github.com>"
	if got := r.Run(work, "show", "-s", "--format=%an <%ae>%n%cn <%ce>", head); got != want+"\n"+want {
		t.Errorf("author and committer = %q, want bot identity for both", got)
	}
	if calls != 2 {
		t.Errorf("token reads = %d, want one per remote command", calls)
	}
}

// Reject comparing the endpoint trees in differs, reversing ancestry, and
// treating every nonzero git exit as a negative answer.
func TestWorkspaceBuildComparison(t *testing.T) {
	r := gitwstest.NewRepo(t)
	base := r.Run(r.Origin, "rev-parse", "main")
	built := r.Commit("build", map[string]string{"kindling/local.go": "package main\n"}, "local source")
	docs := r.Commit("main", map[string]string{"docs/x.md": "Notes\n"}, "update docs")
	source := r.Commit("main", map[string]string{"kindling/x.go": "package main\n"}, "update sources")
	r.Fetch()
	ctx := context.Background()
	paths := []string{"kindling/"}

	for _, tc := range []struct {
		commit string
		want   bool
	}{{docs, false}, {source, true}} {
		if got, err := r.WS.Touches(ctx, tc.commit, paths); got != tc.want || err != nil {
			t.Errorf("touches(%s) = %v, %v, want %v", tc.commit, got, err, tc.want)
		}
		if got, err := r.WS.Differs(ctx, built, tc.commit, paths); got != tc.want || err != nil {
			t.Errorf("differs(%s, %s) = %v, %v, want %v", built, tc.commit, got, err, tc.want)
		}
	}

	for _, tc := range []struct {
		ancestor string
		want     bool
		wantErr  bool
	}{{base, true, false}, {source, false, false}, {"unknown-commit", false, true}} {
		if got, err := r.WS.Contains(ctx, r.WS.Mirror(), built, tc.ancestor); got != tc.want || (err != nil) != tc.wantErr {
			t.Errorf("contains(%s, %s) = %v, %v, want %v, error %v", built, tc.ancestor, got, err, tc.want, tc.wantErr)
		}
	}
	if _, err := r.WS.Touches(ctx, "unknown-commit", paths); err == nil {
		t.Error("touches accepted an unknown commit")
	}
}

func TestRebaseClean(t *testing.T) {
	r := gitwstest.NewRepo(t)
	pr := r.Commit("kindling/issue-1", map[string]string{"b.txt": "b changed\n"}, "pr")
	r.Commit("main", map[string]string{"a.txt": "one\ntwo\nthree\nfour\n"}, "main moves")
	r.Fetch()
	ctx := context.Background()

	work, err := r.WS.Checkout(ctx, 1, pr)
	if err != nil {
		t.Fatal(err)
	}
	clean, err := r.WS.Rebase(ctx, work, "origin/main")
	if err != nil || !clean {
		t.Fatalf("clean=%v err=%v", clean, err)
	}
	// The rebased head holds both changes, on top of the new main.
	if got := r.Run(work, "show", "HEAD:b.txt") + "|" + r.Run(work, "show", "HEAD:a.txt"); got != "b changed|one\ntwo\nthree\nfour" {
		t.Errorf("rebased content = %q", got)
	}
	if parent, main := r.Run(work, "rev-parse", "HEAD^"), r.Run(work, "rev-parse", "origin/main"); parent != main {
		t.Errorf("rebased onto %s, want %s", parent, main)
	}
}

func TestConflictIsReplayedForResolution(t *testing.T) {
	r := gitwstest.NewRepo(t)
	pr := r.Commit("kindling/issue-1", map[string]string{"a.txt": "one\nTWO from the PR\nthree\n", "c.txt": "new file\n"}, "pr")
	r.Commit("main", map[string]string{"a.txt": "one\nTWO from main\nthree\n"}, "main moves")
	r.Fetch()
	ctx := context.Background()

	work, err := r.WS.Checkout(ctx, 1, pr)
	if err != nil {
		t.Fatal(err)
	}
	clean, err := r.WS.Rebase(ctx, work, "origin/main")
	if err != nil || clean {
		t.Fatalf("clean=%v err=%v, want a conflict", clean, err)
	}
	// A failed rebase must leave the worktree where it started, not mid-rebase.
	if head := r.Run(work, "rev-parse", "HEAD"); head != pr {
		t.Errorf("after the failed rebase HEAD = %s, want %s", head, pr)
	}

	if work, err = r.WS.Checkout(ctx, 1, "origin/main"); err != nil {
		t.Fatal(err)
	}
	conflicted, err := r.WS.Replay(ctx, work, pr)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(conflicted, []string{"a.txt"}) {
		t.Errorf("conflicted = %v, want [a.txt]", conflicted)
	}
	// The PR's non-conflicting change is applied alongside the conflict.
	if b, err := os.ReadFile(filepath.Join(work, "c.txt")); err != nil || string(b) != "new file\n" {
		t.Errorf("c.txt = %q, %v", b, err)
	}
	markers, err := gitws.ConflictMarkers(work, conflicted)
	if err != nil || len(markers) != 3 {
		t.Errorf("markers = %v, %v; want the three marker lines of one conflict", markers, err)
	}

	// Once resolved, the change commits as one commit on top of main.
	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("one\nTWO from both\nthree\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if markers, _ := gitws.ConflictMarkers(work, conflicted); len(markers) != 0 {
		t.Errorf("markers after resolution: %v", markers)
	}
	head, err := r.WS.Commit(ctx, work, "resolved")
	if err != nil || head == "" {
		t.Fatalf("commit: %q, %v", head, err)
	}
	if parent, main := r.Run(work, "rev-parse", "HEAD^"), r.Run(work, "rev-parse", "origin/main"); parent != main {
		t.Errorf("resolution's parent = %s, want main %s", parent, main)
	}
	if files := r.Run(work, "show", "--name-only", "--format=", "HEAD"); files != "a.txt\nc.txt" {
		t.Errorf("resolution changes %q, want a.txt and c.txt", files)
	}
}

func TestConflictMarkers(t *testing.T) {
	dir := t.TempDir()
	content := "keep\n<<<<<<< HEAD\nours\n=======\ntheirs\n>>>>>>> abc\nlooks like ======= but is not\n"
	if err := os.WriteFile(filepath.Join(dir, "f.go"), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	got, err := gitws.ConflictMarkers(dir, []string{"f.go", "deleted.go"})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"f.go:2", "f.go:4", "f.go:6"}; !reflect.DeepEqual(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// A trimmed Git callback would strip the first path's leading space. A diff
// from the base tip would include its new file, and ignoring pathspecs would
// include files outside the glob.
func TestWorkspaceChangesPreservesPathsFromMergeBase(t *testing.T) {
	r := gitwstest.NewRepo(t)
	head := r.Commit("topic", map[string]string{
		" leading.txt": "leading space\n",
		"nested/a.go":  "package a\n",
		"nested/b.txt": "excluded by glob\n",
	}, "topic changes")
	base := r.Commit("main", map[string]string{"base-only.go": "package base\n"}, "main advances")
	r.Fetch()

	got, err := r.WS.BranchChanges(t.Context(), base, head, nil)
	if want := []string{" leading.txt", "nested/a.go", "nested/b.txt"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("changes = %q, %v, want %q", got, err, want)
	}
	got, err = r.WS.BranchChanges(t.Context(), base, head, []string{":(glob)**/*.go"})
	if want := []string{"nested/a.go"}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("changes with a pathspec = %q, %v, want %q", got, err, want)
	}
}

func TestWorkspaceChangedFromPreservesPaths(t *testing.T) {
	r := gitwstest.NewRepo(t)
	const tracked = " tracked.txt"
	const untracked = " untracked.txt"
	r.Commit("main", map[string]string{tracked: "before\n"}, "add tracked path")
	r.Fetch()

	ctx := t.Context()
	work, err := r.WS.Checkout(ctx, 1, "origin/main")
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{tracked, untracked, "excluded.go"} {
		if err := os.WriteFile(filepath.Join(work, path), []byte("changed\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Remove(filepath.Join(work, "b.txt")); err != nil {
		t.Fatal(err)
	}

	// Each listing starts with a space. Trimming either output corrupts its path.
	got, err := r.WS.ChangedFrom(ctx, work, "origin/main", ":(glob)*.txt")
	if want := []string{tracked, untracked}; err != nil || !slices.Equal(got, want) {
		t.Fatalf("changedFrom = %q, %v, want %q", got, err, want)
	}
}

func TestWorkspaceOutsidePreservesPaths(t *testing.T) {
	// Git lists untracked paths first. Separate worktrees let the modified
	// tracked path start the output in its case.
	for _, tracked := range []bool{true, false} {
		name := "untracked"
		if tracked {
			name = "tracked"
		}
		t.Run(name, func(t *testing.T) {
			r := gitwstest.NewRepo(t)
			const path = " leading.txt"
			if tracked {
				r.Commit("main", map[string]string{path: "before\n"}, "add tracked path")
			}
			r.Fetch()

			ctx := t.Context()
			work, err := r.WS.Checkout(ctx, 1, "origin/main")
			if err != nil {
				t.Fatal(err)
			}
			for _, changed := range []string{path, "a.txt"} {
				if err := os.WriteFile(filepath.Join(work, changed), []byte("changed\n"), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			got, err := r.WS.Outside(ctx, work, []string{"a.txt"})
			if want := []string{path}; err != nil || !slices.Equal(got, want) {
				t.Fatalf("outside = %q, %v, want %q", got, err, want)
			}
		})
	}
}

// The diff compares the earlier and current heads, so it includes the fix
// and, after a rebase, changes from the base as well.
func TestChangesSince(t *testing.T) {
	r := gitwstest.NewRepo(t)
	reviewed := r.Commit("kindling/issue-1", map[string]string{"b.txt": "b changed\n"}, "pr")
	fixed := r.Commit("kindling/issue-1", map[string]string{"c.txt": "fix\n"}, "fix")
	r.Commit("main", map[string]string{"a.txt": "one\ntwo\nthree\nfour\n"}, "main moves")
	r.Fetch()
	ctx := context.Background()

	work, err := r.WS.Checkout(ctx, 1, fixed)
	if err != nil {
		t.Fatal(err)
	}
	diff, err := r.WS.ChangesSince(ctx, work, reviewed)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff, "c.txt") || strings.Contains(diff, "b.txt") || strings.Contains(diff, "a.txt") {
		t.Errorf("diff since the review should touch only c.txt:\n%s", diff)
	}

	if clean, err := r.WS.Rebase(ctx, work, "origin/main"); err != nil || !clean {
		t.Fatalf("rebase: clean=%v err=%v", clean, err)
	}
	diff, err = r.WS.ChangesSince(ctx, work, reviewed)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(diff, "c.txt") || !strings.Contains(diff, "a.txt") || strings.Contains(diff, "b.txt") {
		t.Errorf("diff after a rebase should touch only c.txt and a.txt:\n%s", diff)
	}
	if _, err := r.WS.ChangesSince(ctx, work, strings.Repeat("0", 40)); err == nil {
		t.Error("unknown commit: want an error")
	}
}

// Reject diffs that inherit repository settings for prefixes, rename detection,
// the diff algorithm or external drivers, or compare against the moved base tip.
func TestZeroContextDiffIgnoresRepoConfig(t *testing.T) {
	r := gitwstest.NewRepo(t)
	base := r.Commit("main", map[string]string{
		"a.txt":   "repeat\nrepeat\nrepeat\nanchor\n",
		"old.txt": "first unchanged line\nsecond unchanged line\nthird unchanged line\nlast\n",
	}, "before")
	r.Run(r.Origin, "checkout", "-q", "-b", "feature")
	r.Run(r.Origin, "mv", "old.txt", "new.txt")
	r.Commit("feature", map[string]string{
		"new.txt": "first unchanged line\nsecond unchanged line\nthird unchanged line\nedited\n",
	}, "rename with edit")
	head := r.Commit("feature", map[string]string{
		"a.txt": "anchor\nrepeat\nrepeat\nrepeat\n",
	}, "move anchor")
	r.Commit("main", map[string]string{"b.txt": "base moved\n"}, "advance main")
	r.Fetch()
	ctx := t.Context()
	work, err := r.WS.Checkout(ctx, 1, head)
	if err != nil {
		t.Fatal(err)
	}
	for key, value := range map[string]string{
		"diff.noprefix":       "true",
		"diff.mnemonicPrefix": "true",
		"diff.renames":        "copies",
		"diff.algorithm":      "patience",
		"diff.external":       "false",
	} {
		r.Run(work, "config", key, value)
		r.Run(r.WS.Mirror(), "config", key, value)
	}

	diff, err := r.WS.ChangesSince(ctx, work, base)
	if err != nil {
		t.Fatal(err)
	}
	got := gitws.AddedLines(diff)
	// A renamed path is entirely new, and Myers moves just the unique anchor.
	want := map[string]map[int]bool{
		"new.txt": {1: true, 2: true, 3: true, 4: true},
		"a.txt":   {1: true},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("addedLines(changesSince) = %v, want %v", got, want)
	}
	lineDiff, err := r.WS.LineDiff(ctx, base, head, []string{"a.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if mapped := gitws.AddedLines(lineDiff)["a.txt"]; !reflect.DeepEqual(got["a.txt"], mapped) {
		t.Errorf("added lines = %v, mapped diff adds %v", got["a.txt"], mapped)
	}
	added, err := r.WS.ChangeAdded(ctx, work, "origin/main")
	if err != nil || !reflect.DeepEqual(added, want) {
		t.Errorf("changeAdded = %v, %v, want %v", added, err, want)
	}
	for _, ref := range []string{base, "origin/main"} {
		count, err := r.WS.Added(ctx, ref, head, []string{"**/*.txt"}, nil, nil)
		if err != nil || count != 5 {
			t.Errorf("added from %s = %d, %v, want 5", ref, count, err)
		}
	}
}

// A fix after a rebase joins the PR's last commit, whose message the merge
// takes, and a failed fix leaves nothing behind.
func TestAmendAndDiscard(t *testing.T) {
	r := gitwstest.NewRepo(t)
	pr := r.Commit("kindling/issue-1", map[string]string{"b.txt": "b changed\n"}, "Change b\n\nWhy b changes.")
	r.Fetch()
	ctx := context.Background()
	work, err := r.WS.Checkout(ctx, 1, pr)
	if err != nil {
		t.Fatal(err)
	}

	if head, err := r.WS.Amend(ctx, work); err != nil || head != pr {
		t.Errorf("amend with nothing to fold in = %s, %v; want the unchanged head %s", head, err, pr)
	}

	if err := os.WriteFile(filepath.Join(work, "new.txt"), []byte("fix\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	head, err := r.WS.Amend(ctx, work)
	if err != nil || head == pr {
		t.Fatalf("amend = %s, %v; want a new head", head, err)
	}
	if parent, base := r.Run(work, "rev-parse", "HEAD^"), r.Run(work, "rev-parse", pr+"^"); parent != base {
		t.Errorf("amended head's parent = %s, want the PR's parent %s", parent, base)
	}
	if msg := r.Run(work, "log", "-1", "--format=%B"); msg != "Change b\n\nWhy b changes." {
		t.Errorf("message = %q", msg)
	}
	if files := r.Run(work, "show", "--name-only", "--format=", "HEAD"); files != "b.txt\nnew.txt" {
		t.Errorf("amended head changes %q", files)
	}

	if err := os.WriteFile(filepath.Join(work, "b.txt"), []byte("broken\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "stray.txt"), []byte("x\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := r.WS.Discard(ctx, work); err != nil {
		t.Fatal(err)
	}
	if status := r.Run(work, "status", "--porcelain"); status != "" {
		t.Errorf("after discard: %q", status)
	}
	if got := r.Run(work, "rev-parse", "HEAD"); got != head {
		t.Errorf("discard moved HEAD to %s", got)
	}
}

// A rebase that moved the base but kept the change has an empty interdiff,
// and one that changed a line of the change shows exactly that line.
func TestInterdiff(t *testing.T) {
	r := gitwstest.NewRepo(t)
	pr := r.Commit("kindling/issue-1", map[string]string{"a.txt": "one\ntwo\nthree changed\n"}, "pr")
	r.Commit("main", map[string]string{"a.txt": "zero\none\ntwo\nthree\n", "b.txt": "b moved\n"}, "main moves")
	r.Fetch()
	ctx := context.Background()
	work, err := r.WS.Checkout(ctx, 1, pr)
	if err != nil {
		t.Fatal(err)
	}
	if clean, err := r.WS.Rebase(ctx, work, "origin/main"); err != nil || !clean {
		t.Fatalf("rebase: clean=%v err=%v", clean, err)
	}
	// The base gained a line next to the change, so the full patches differ
	// in context, line numbers and blob hashes, not in the change.
	if got, err := r.WS.Interdiff(ctx, work, "origin/main", pr, "HEAD"); err != nil || got != "" {
		t.Errorf("same change on a new base: interdiff = %q, %v; want empty", got, err)
	}

	if err := os.WriteFile(filepath.Join(work, "a.txt"), []byte("zero\none\ntwo\nthree changed again\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := r.WS.Amend(ctx, work); err != nil {
		t.Fatal(err)
	}
	got, err := r.WS.Interdiff(ctx, work, "origin/main", pr, "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(got, "-+three changed\n") || !strings.Contains(got, "++three changed again\n") {
		t.Errorf("interdiff should show the changed line of the change:\n%s", got)
	}
}

// A snapshot must preserve untracked files and their bytes without changing
// HEAD or the index, and supply a patch when the base has moved.
func TestRestoreKeptWork(t *testing.T) {
	r := gitwstest.NewRepo(t)
	r.Fetch()
	ctx := context.Background()
	base := r.Run(r.WS.Mirror(), "rev-parse", "origin/main")
	work, err := r.WS.Checkout(ctx, 7, base)
	if err != nil {
		t.Fatal(err)
	}
	if applied, patch, err := r.WS.Restore(ctx, work, 7); applied || patch != "" || err != nil {
		t.Fatalf("restore without a kept ref: applied = %t, patch = %q, err = %v", applied, patch, err)
	}

	const contents = "unfinished with trailing space \n"
	if err := os.WriteFile(filepath.Join(work, "unfinished.txt"), []byte(contents), 0o644); err != nil {
		t.Fatal(err)
	}
	const ref = "refs/kindling/kept/issue-7"
	var tree string
	for i := range 2 {
		if err := r.WS.Keep(ctx, work, 7, base); err != nil {
			t.Fatal(err)
		}
		got := r.Run(r.WS.Mirror(), "rev-parse", ref+"^{tree}")
		if i == 0 {
			tree = got
		} else if got != tree {
			t.Errorf("repeat keep changed the tree from %s to %s", tree, got)
		}
	}

	work, err = r.WS.Checkout(ctx, 7, base)
	if err != nil {
		t.Fatal(err)
	}
	applied, patch, err := r.WS.Restore(ctx, work, 7)
	if err != nil || !applied || patch != "" {
		t.Fatalf("restore at original base: applied = %t, patch = %q, err = %v", applied, patch, err)
	}
	if got, err := os.ReadFile(filepath.Join(work, "unfinished.txt")); err != nil || string(got) != contents {
		t.Errorf("restored file = %q, err = %v", got, err)
	}
	if got := r.Run(work, "status", "--porcelain"); got != "?? unfinished.txt" {
		t.Errorf("status = %q, want untracked unfinished.txt", got)
	}
	if got := r.Run(work, "rev-parse", "HEAD"); got != base {
		t.Errorf("HEAD = %s, want %s", got, base)
	}

	next := r.Commit("main", map[string]string{"new.txt": "new base\n"}, "move base")
	r.Fetch()
	work, err = r.WS.Checkout(ctx, 7, next)
	if err != nil {
		t.Fatal(err)
	}
	applied, patch, err = r.WS.Restore(ctx, work, 7)
	if err != nil || applied || !strings.Contains(patch, "+unfinished with trailing space \n") {
		t.Fatalf("restore at moved base: applied = %t, patch = %q, err = %v", applied, patch, err)
	}
	if status := r.Run(work, "status", "--porcelain"); status != "" {
		t.Errorf("restore modified the moved checkout: %s", status)
	}

	for range 2 {
		if err := r.WS.Drop(ctx, 7); err != nil {
			t.Fatal(err)
		}
	}
	if got := r.Run(r.WS.Mirror(), "for-each-ref", "--format=%(refname)", ref); got != "" {
		t.Errorf("kept ref survived drop: %s", got)
	}
}

// The trigger counts code with trailing comments, but skips whole comment
// lines, whitespace, documentation, tests and binary content.
func TestArchitectureAddedCode(t *testing.T) {
	r := gitwstest.NewRepo(t)
	ctx := context.Background()
	base := r.Run(r.Origin, "rev-parse", "main")
	nonCode := r.Commit("feature", map[string]string{
		"docs/x.md": "notes\n",
		"a_test.go": "package example\n",
		"packed.go": "\x00\x01",
	}, "docs, tests and binary data")
	const commentLines = "\n \t\n// x\n\t// Deliberate duplication: see b.go.\n"
	commentHead := r.Commit("feature", map[string]string{"a.go": commentLines}, "comments and blanks")
	codeHead := r.Commit("feature", map[string]string{"a.go": commentLines + "x := 1 // y\n"}, "code")
	r.Fetch()

	for _, tt := range []struct {
		name     string
		head     string
		comments []string
		want     int
	}{
		{"excluded paths and binary", nonCode, []string{"//"}, 0},
		{"comments and blanks", commentHead, []string{"//"}, 0},
		{"inline comment", codeHead, []string{"//"}, 1},
		{"no prefixes configured", commentHead, nil, 2},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.WS.Added(ctx, base, tt.head, []string{"**/*.go"}, []string{"**/*_test.go"}, tt.comments)
			if err != nil || got != tt.want {
				t.Errorf("added = %d, %v, want %d", got, err, tt.want)
			}
		})
	}
}

// Reject Git directory and wildcard semantics for architecture globs, and
// unfiltered diffs when no changed path matches code outside tests.
func TestArchitectureAddedGlobs(t *testing.T) {
	r := gitwstest.NewRepo(t)
	ctx := context.Background()
	base := r.Commit("main", map[string]string{"x[1].go": "package example\n", "x1.go": "package example\n"}, "literal paths")
	src := r.Commit("feature", map[string]string{"src/a.go": "package example\n"}, "code")
	nonCode := r.Commit("non-code", map[string]string{"docs/x.md": "notes\n", "a_test.go": "package example\n"}, "docs and tests")
	literal := r.Commit("literal", map[string]string{"x[1].go": "package example\nvar x int\n"}, "bracket path")
	both := r.Commit("literal", map[string]string{"x1.go": "package example\nvar y int\nvar z int\n"}, "similar path")
	r.Fetch()

	for _, tt := range []struct {
		name string
		head string
		code []string
		want int
	}{
		{"directory alone", src, []string{"src"}, 0},
		{"directory descendants", src, []string{"src/**"}, 1},
		{"no matching paths", nonCode, []string{"**/*.go"}, 0},
		{"literal bracket path", literal, []string{"**/*.go"}, 1},
		{"literal path beside wildcard match", both, []string{`x\[1\].go`}, 1},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.WS.Added(ctx, base, tt.head, tt.code, []string{"**/*_test.go"}, nil)
			if err != nil || got != tt.want {
				t.Errorf("added = %d, %v, want %d", got, err, tt.want)
			}
		})
	}
}

// Reject counting from the scout or default tip, and excluding deletions,
// tests, comments or blanks from the pull request size.
func TestArchitectureChangedLines(t *testing.T) {
	r := gitwstest.NewRepo(t)
	fork := r.Run(r.Origin, "rev-parse", "main")
	r.Commit("topic", map[string]string{"docs/a.md": "\n// scout note\n"}, "scouted head")
	r.Run(r.Origin, "checkout", "-q", "topic")
	if err := os.Remove(filepath.Join(r.Origin, "b.txt")); err != nil {
		t.Fatal(err)
	}
	head := r.Commit("topic", map[string]string{
		"a.txt":     "one\n",
		"a_test.go": "package example\n// test note\n",
	}, "two added lines and three deleted lines")
	base := r.Commit("main", map[string]string{"base-only.txt": "default advances\n"}, "advance default")
	r.Fetch()

	if common, files, lines, err := r.WS.ChangeCounts(t.Context(), base, head); err != nil || common != fork || files != 4 || lines != 7 {
		t.Errorf("changed = %s, %d files, %d lines, %v, want %s, 4 files and 7 lines", common, files, lines, err, fork)
	}
}

// Reject counting a move as a full deletion and addition. Edits within the
// moved file still contribute their added and deleted lines.
func TestArchitectureChangedLinesWithRename(t *testing.T) {
	r := gitwstest.NewRepo(t)
	content := strings.Repeat("unchanged line\n", 400) + "old line\n"
	base := r.Commit("main", map[string]string{"large.txt": content}, "add large file")
	r.Run(r.Origin, "checkout", "-qb", "topic")
	r.Run(r.Origin, "mv", "large.txt", "renamed.txt")
	moved := r.Commit("topic", map[string]string{"code.go": "package example\n"}, "move file and add code")
	edited := r.Commit("topic", map[string]string{
		"renamed.txt": strings.TrimSuffix(content, "old line\n") + "new line\n",
	}, "edit moved file")
	r.Fetch()

	if _, files, lines, err := r.WS.ChangeCounts(t.Context(), base, moved); err != nil || files != 2 || lines != 1 {
		t.Errorf("changed with unchanged rename = %d files, %d lines, %v, want 2 files and 1 lines", files, lines, err)
	}
	if _, files, lines, err := r.WS.ChangeCounts(t.Context(), base, edited); err != nil || files != 2 || lines != 3 {
		t.Errorf("changed with edited rename = %d files, %d lines, %v, want 2 files and 3 lines", files, lines, err)
	}
}

// Binary files contribute no lines. A gitlink update contributes neither a
// changed file nor the pointer lines Git would otherwise report.
func TestArchitectureChangedLinesWithBinaryAndSubmodule(t *testing.T) {
	r := gitwstest.NewRepo(t)
	first := r.Run(r.Origin, "rev-parse", "HEAD")
	second := r.Commit("main", map[string]string{"a.txt": "another revision\n"}, "second revision")
	r.Run(r.Origin, "update-index", "--add", "--cacheinfo", "160000,"+first+",submodule")
	r.Run(r.Origin, "commit", "-qm", "add submodule pointer")
	base := r.Run(r.Origin, "rev-parse", "HEAD")
	r.Run(r.Origin, "checkout", "-qb", "topic")
	r.Run(r.Origin, "update-index", "--cacheinfo", "160000,"+second+",submodule")
	r.Run(r.Origin, "commit", "-qm", "update submodule pointer")
	pointer := r.Run(r.Origin, "rev-parse", "HEAD")
	binary := r.Commit("topic", map[string]string{"binary": "\x00data\n"}, "add binary file")
	r.Fetch()

	if _, files, lines, err := r.WS.ChangeCounts(t.Context(), base, pointer); err != nil || files != 0 || lines != 0 {
		t.Errorf("changed with submodule = %d files, %d lines, %v, want 0 files and 0 lines", files, lines, err)
	}
	if _, files, lines, err := r.WS.ChangeCounts(t.Context(), base, binary); err != nil || files != 1 || lines != 0 {
		t.Errorf("changed with binary = %d files, %d lines, %v, want 1 file and 0 lines", files, lines, err)
	}
}

// Even literal Git pathspecs can include descendants when a selected file
// becomes a directory. Only matched paths may supply added lines.
func TestArchitectureAddedFileBecomesDirectory(t *testing.T) {
	r := gitwstest.NewRepo(t)
	ctx := context.Background()
	base := r.Commit("main", map[string]string{"src": "package example\n"}, "file")
	if err := os.Remove(filepath.Join(r.Origin, "src")); err != nil {
		t.Fatal(err)
	}
	head := r.Commit("main", map[string]string{"src/a.go": "package newpkg\nvar x int\n"}, "directory")
	r.Fetch()
	got, err := r.WS.Added(ctx, base, head, []string{"src"}, nil, nil)
	if err != nil || got != 0 {
		t.Errorf("added = %d, %v, want 0", got, err)
	}
}

// Reject Git's directory prefix and bracket negation semantics for the docs
// list given to the scout. Spread classification must use the same matcher.
func TestArchitectureMatchingGlobs(t *testing.T) {
	r := gitwstest.NewRepo(t)
	ctx := context.Background()
	head := r.Commit("feature", map[string]string{"docs/x.md": "notes\n", "a.md": "a\n", "b.md": "b\n"}, "docs")
	r.Fetch()
	dir, err := r.WS.Checkout(ctx, 1, head)
	if err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		name string
		docs []string
		want map[string]bool
	}{
		{"directory alone", []string{"docs"}, map[string]bool{}},
		{"directory descendants", []string{"docs/**"}, map[string]bool{"docs/x.md": true}},
		{"literal exclamation in set", []string{"[!a].md"}, map[string]bool{"a.md": true}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			got, err := r.WS.Matching(ctx, dir, tt.docs)
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("matching = %v, %v, want %v", got, err, tt.want)
			}
			a := config.Architecture{Docs: tt.docs}
			for _, path := range []string{"docs/x.md", "a.md", "b.md", "a.txt", "b.txt"} {
				if (a.Classify(path) == spread.Docs) != got[path] {
					t.Errorf("Classify(%q) = %v, matching = %t", path, a.Classify(path), got[path])
				}
			}
		})
	}
}

func TestCountChangedLinesForScout(t *testing.T) {
	for _, tt := range []struct {
		name string
		diff string
		want int
	}{
		{"header-like addition", "diff --git a/a b/a\n--- a/a\n+++ b/a\n@@ -1,0 +2 @@\n+++ x\n", 1},
		{"next file header", "diff --git a/a b/a\n--- a/a\n+++ b/a\n@@ -1 +0,0 @@\n-x\ndiff --git a/b b/b\n--- a/b\n+++ b/b\n@@ -0,0 +1 @@\n+// x\n", 0},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := gitws.CountChangedLines(tt.diff, []string{"a", "b"}, []string{"//"}); got != tt.want {
				t.Errorf("countChangedLines = %d, want %d", got, tt.want)
			}
		})
	}
}

// Marks must carry their file and line, blob lines must preserve whitespace,
// even at the ends of a file, and result paths cannot read outside the tree.
func TestArchitectureReadsHeadBlobs(t *testing.T) {
	r := gitwstest.NewRepo(t)
	ctx := context.Background()
	const contents = "  package example\n\t// Deliberate duplication: see b.go.  \n\n"
	head := r.Commit("feature", map[string]string{"pkg/a.go": contents}, "site")
	r.Fetch()

	marks, err := r.WS.Marked(ctx, head, "Deliberate duplication:")
	want := []gitws.Mark{{Path: "pkg/a.go", Line: 2, Text: "\t// Deliberate duplication: see b.go.  "}}
	if err != nil || !reflect.DeepEqual(marks, want) {
		t.Errorf("marks = %+v, %v, want %+v", marks, err, want)
	}
	lines, found, err := r.WS.BlobLines(ctx, head, "pkg/a.go")
	if err != nil || !found || strings.Join(lines, "") != contents {
		t.Errorf("blob lines = %q, found %t, %v, want %q", lines, found, err, contents)
	}
	for _, path := range []string{"../x", "absent.go", "pkg"} {
		if _, found, err := r.WS.BlobLines(ctx, head, path); err != nil || found {
			t.Errorf("blob %q = found %t, %v", path, found, err)
		}
	}
}

// Reject mapping that inherits the mirror's algorithm, skips binary hunks,
// or interprets cited file names as glob patterns.
func TestLineChangesUsesFixedTextDiff(t *testing.T) {
	r := gitwstest.NewRepo(t)
	base := r.Commit("main", map[string]string{
		"a[1].go": "repeat\nrepeat\nrepeat\nanchor\n",
		"a1.go":   "uncited\n",
		"nul.txt": "before\x00\n",
	}, "before")
	head := r.Commit("main", map[string]string{
		"a[1].go": "anchor\nrepeat\nrepeat\nrepeat\n",
		"a1.go":   "changed\n",
		"nul.txt": "after\x00\n",
	}, "after")
	r.Fetch()
	r.Run(r.WS.Mirror(), "config", "diff.algorithm", "patience")

	got, err := r.WS.LineChanges(context.Background(), base, head, []string{"a[1].go", "nul.txt"})
	if err != nil {
		t.Fatal(err)
	}
	// Myers keeps the three repeated lines and moves the anchor. Patience
	// keeps the unique anchor and moves the repeated lines instead.
	want := gitws.LineChanges{
		"a[1].go": {
			{Old: gitdiff.Range{Path: "a[1].go", Line: 0, Lines: 0}, New: gitdiff.Range{Path: "a[1].go", Line: 1, Lines: 1}},
			{Old: gitdiff.Range{Path: "a[1].go", Line: 4, Lines: 1}, New: gitdiff.Range{Path: "a[1].go", Line: 4, Lines: 0}},
		},
		"nul.txt": {
			{Old: gitdiff.Range{Path: "nul.txt", Line: 1, Lines: 1}, New: gitdiff.Range{Path: "nul.txt", Line: 1, Lines: 1}},
		},
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("lineChanges = %+v, want %+v", got, want)
	}
}

// A change keeps its ID through a clean rebase onto a moved default branch and
// loses it when the head's diff differs. Comparing head commits or trees would
// void an approval at every rebase.
func TestChangeIDSurvivesACleanRebaseOnly(t *testing.T) {
	r := gitwstest.NewRepo(t)
	pr := r.Commit("kindling/issue-1", map[string]string{"b.txt": "b changed\n"}, "pr")
	r.Commit("main", map[string]string{"a.txt": "one\ntwo\nthree\nfour\n"}, "main moves")
	// The same file, as a conflicting rebase would resolve it two ways.
	resolvedOne := r.Commit("kindling/one", map[string]string{"b.txt": "b changed\n", "c.txt": "one\n"}, "resolved")
	resolvedTwo := r.Commit("kindling/two", map[string]string{"b.txt": "b changed\n", "c.txt": "two\n"}, "resolved")
	r.Fetch()
	ctx := context.Background()
	id := func(rev string) string {
		t.Helper()
		got, err := r.WS.ChangeID(ctx, "origin/main", rev)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}

	work, err := r.WS.Checkout(ctx, 1, pr)
	if err != nil {
		t.Fatal(err)
	}
	if clean, err := r.WS.Rebase(ctx, work, "origin/main"); err != nil || !clean {
		t.Fatalf("clean=%v err=%v", clean, err)
	}
	rebased := r.Run(work, "rev-parse", "HEAD")
	if rebased == pr || id(rebased) != id(pr) {
		t.Errorf("a clean rebase: head %s, change %s, want a new head with the change of %s", rebased, id(rebased), id(pr))
	}
	if id(resolvedOne) == id(pr) || id(resolvedOne) == id(resolvedTwo) {
		t.Errorf("heads with another diff share a change: %s %s %s", id(pr), id(resolvedOne), id(resolvedTwo))
	}

	// An amend that changes one byte is another change.
	r.Run(work, "commit", "-q", "--amend", "-m", "reworded")
	if reworded := r.Run(work, "rev-parse", "HEAD"); id(reworded) != id(pr) {
		t.Errorf("rewording changed the change of %s", reworded)
	}
	if err := os.WriteFile(filepath.Join(work, "b.txt"), []byte("b changed!\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	r.Run(work, "commit", "-q", "-a", "--amend", "-m", "amended")
	if amended := r.Run(work, "rev-parse", "HEAD"); id(amended) == id(pr) {
		t.Errorf("amending the diff kept the change of %s", amended)
	}

	// A commit the mirror lacks has no change, so no approval holds on it.
	if _, err := r.WS.ChangeID(ctx, "origin/main", strings.Repeat("0", 40)); err == nil {
		t.Error("a missing commit has a change")
	}
}
