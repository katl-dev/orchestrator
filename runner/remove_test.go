package runner

import (
	"bytes"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// A plain recursive unlink cannot empty these directories. A walk that
// follows either link risks changing or deleting something outside the tree.
func TestRemoveReadOnlyTreeWithoutFollowingLinks(t *testing.T) {
	d := diskLayout{root: t.TempDir()}
	path := filepath.Join(d.root, "work", "wi-412", "tmp", "attempt")
	locked := filepath.Join(path, "locked")
	nested := filepath.Join(locked, "nested")
	writeTestFile(t, filepath.Join(locked, "file"), "locked")
	writeTestFile(t, filepath.Join(nested, "file"), "nested")

	outside := t.TempDir()
	targetFile := filepath.Join(outside, "file")
	targetDir := filepath.Join(outside, "dir")
	writeTestFile(t, targetFile, "outside")
	writeTestFile(t, filepath.Join(targetDir, "file"), "outside")
	for link, target := range map[string]string{
		filepath.Join(nested, "file-link"): targetFile,
		filepath.Join(nested, "dir-link"):  targetDir,
	} {
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
	}
	for path, mode := range map[string]fs.FileMode{
		path:                          0o555,
		locked:                        0o555,
		nested:                        0o555,
		filepath.Join(nested, "file"): 0o444,
		targetFile:                    0o444,
		targetDir:                     0o555,
	} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
	}
	t.Cleanup(func() {
		_ = makeDirsWritable(d.root)
		_ = os.Chmod(targetDir, 0o700)
		_ = os.Chmod(targetFile, 0o600)
	})

	if err := d.remove(path); err != nil {
		t.Fatal(err)
	}
	assertRemovalAbsent(t, path)
	trash := filepath.Join(d.root, "trash")
	entries, err := os.ReadDir(trash)
	const prefix = "work-wi-412-tmp-attempt-"
	if err != nil || len(entries) != 1 || !strings.HasPrefix(entries[0].Name(), prefix) || len(entries[0].Name()) != len(prefix)+8 {
		t.Fatalf("queued trash = %v, %v", entries, err)
	}
	d.drain(t.Context())
	assertRemovalAbsent(t, filepath.Join(trash, entries[0].Name()))
	if failures, usage := d.removalStatus(); len(failures) != 0 || usage["trash"] != 0 {
		t.Fatalf("drained trash reports failures %v and usage %v", failures, usage)
	}
	for target, mode := range map[string]fs.FileMode{targetFile: 0o444, targetDir: 0o555} {
		if info, err := os.Stat(target); err != nil || info.Mode().Perm() != mode {
			t.Fatalf("target %s = %v, %v, want mode %o", target, info, err, mode)
		}
	}
	if got := readTestFile(t, filepath.Join(targetDir, "file")); got != "outside" {
		t.Fatalf("outside directory content = %q", got)
	}
}

func TestRemoveRefusesMountedTreeAndReportsIt(t *testing.T) {
	r := removalTestRunner(t)
	path := filepath.Join(r.layout.root, "work", "tree")
	point := filepath.Join(path, "mounted filesystem")
	file := filepath.Join(point, "file")
	writeTestFile(t, file, "mounted")
	table := "27 22 0:21 / " + strings.ReplaceAll(point, " ", `\040`) + " rw - tmpfs tmpfs rw\n"
	r.layout.mountinfo = func() (string, error) { return table, nil }

	if err := r.layout.remove(path); err == nil || !strings.Contains(err.Error(), point) {
		t.Fatalf("remove mount = %v, want refusal naming %s", err, point)
	}
	r.layout.drain(t.Context())
	if got := readTestFile(t, file); got != "mounted" {
		t.Fatalf("mounted file = %q", got)
	}
	failures := requestOnce(t, r).GetRemovalFailures()
	if len(failures) != 1 || failures[0].GetPath() != path || !strings.Contains(failures[0].GetReason(), point) ||
		!slices.Equal(failures[0].GetLeftovers(), []string{point}) {
		t.Fatalf("runner mount failure = %v", failures)
	}

	table = ""
	makeRemovalDue(&r.layout, path)
	r.layout.drain(t.Context())
	assertRemovalAbsent(t, path)
	if failures := requestOnce(t, r).GetRemovalFailures(); len(failures) != 0 {
		t.Fatalf("runner reports removal after the mount has gone: %v", failures)
	}
}

// A failed unlink must neither abort the pass nor get overwritten by the
// later error from trying to unlink a nonempty directory.
func TestDrainReportsRetriesAndClearsUnlinkFailure(t *testing.T) {
	r := removalTestRunner(t)
	bad := filepath.Join(r.layout.root, "work", "a")
	good := filepath.Join(r.layout.cacheRoot, "z")
	writeTestFile(t, filepath.Join(bad, "nested", "held"), "still allocated")
	writeTestFile(t, filepath.Join(good, "file"), "released")
	blocked := 0
	r.layout.unlink = func(path string) error {
		if filepath.Base(path) == "held" {
			blocked++
			return errors.New("injected unlink failure")
		}
		return os.Remove(path)
	}
	for _, path := range []string{bad, good} {
		if err := r.layout.remove(path); err != nil {
			t.Fatal(err)
		}
		assertRemovalAbsent(t, path)
	}
	cacheTrash := filepath.Join(r.layout.cacheRoot, ".trash")
	entries, err := os.ReadDir(cacheTrash)
	if err != nil || len(entries) != 1 {
		t.Fatalf("shared cache trash = %v, %v, want one queued tree", entries, err)
	}
	goodTrash := filepath.Join(cacheTrash, entries[0].Name())

	r.layout.drain(t.Context())
	assertRemovalAbsent(t, goodTrash)
	failure := requestOnce(t, r).GetRemovalFailures()
	if len(failure) != 1 || !strings.HasPrefix(failure[0].GetPath(), filepath.Join(r.layout.root, "trash", "work-a-")) ||
		failure[0].GetReason() != "injected unlink failure" {
		t.Fatalf("runner unlink failure = %v", failure)
	}
	badTrash := failure[0].GetPath()
	if want := []string{filepath.Join(badTrash, "nested", "held")}; !slices.Equal(failure[0].GetLeftovers(), want) {
		t.Fatalf("leftovers = %v, want %v", failure[0].GetLeftovers(), want)
	}
	if got := requestOnce(t, r).GetDiskBytes()["trash"]; got <= 0 || got%512 != 0 {
		t.Fatalf("trash bytes = %d, want allocated blocks", got)
	}

	r.layout.drain(t.Context())
	if blocked != 1 {
		t.Fatalf("unlink attempts = %d, want one before the retry is due", blocked)
	}
	r.layout.unlink = nil
	makeRemovalDue(&r.layout, badTrash)
	r.layout.drain(t.Context())
	assertRemovalAbsent(t, badTrash)
	if req := requestOnce(t, r); len(req.GetRemovalFailures()) != 0 || req.GetDiskBytes()["trash"] != 0 {
		t.Fatalf("runner status after successful retry = %v", req)
	}
}

func TestRemoveRefusesPathsOutsideItsTrees(t *testing.T) {
	d := diskLayout{root: t.TempDir(), cacheRoot: t.TempDir(), runtimeRoot: t.TempDir()}
	outside := t.TempDir()
	writeTestFile(t, filepath.Join(outside, "dir", "file"), "outside")
	file := filepath.Join(d.root, "file")
	writeTestFile(t, file, "inside")
	lock := filepath.Join(d.runtimeRoot, "lock")
	writeTestFile(t, lock, "")
	link := filepath.Join(d.root, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	trash := filepath.Join(d.root, "trash")
	if err := os.Mkdir(trash, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		"relative",
		outside,
		d.root + "/sub/../file",
		d.root,
		d.cacheRoot,
		trash,
		file,
		link,
		filepath.Join(link, "dir"),
		d.runtimeRoot,
		lock,
	} {
		if err := d.remove(path); err == nil {
			t.Errorf("remove(%q) succeeded", path)
		}
	}
	for _, path := range []string{outside, d.root, d.cacheRoot, trash, file, link, filepath.Join(outside, "dir", "file"), d.runtimeRoot, lock} {
		if _, err := os.Lstat(path); err != nil {
			t.Errorf("refusal changed %s: %v", path, err)
		}
	}
	if err := d.remove(filepath.Join(d.root, "absent")); err != nil {
		t.Fatalf("remove absent tree: %v", err)
	}
}

func TestRemoveRetriesInPlaceWhenTrashCannotAcceptTree(t *testing.T) {
	d := diskLayout{root: t.TempDir()}
	path := filepath.Join(d.root, "tree")
	writeTestFile(t, filepath.Join(path, "file"), "held")
	writeTestFile(t, filepath.Join(d.root, "trash"), "blocks the rename")
	d.unlink = func(string) error { return fs.ErrPermission }

	if err := d.remove(path); !errors.Is(err, fs.ErrPermission) {
		t.Fatalf("remove in place = %v, want permission error", err)
	}
	if failures, _ := d.removalStatus(); len(failures) != 1 || failures[0].GetPath() != path {
		t.Fatalf("runner in-place failure = %v", failures)
	}
	d.unlink = nil
	makeRemovalDue(&d, path)
	d.drain(t.Context())
	assertRemovalAbsent(t, path)
	if failures, _ := d.removalStatus(); len(failures) != 0 {
		t.Fatalf("runner reports a tree that is gone: %v", failures)
	}
}

func TestSubordinateRangeMatchesRunner(t *testing.T) {
	// A range may be assigned by login name or numeric UID. Malformed lines
	// and assignments for other accounts cannot enable the second walk.
	const unrelated = "other:100000:65536\n10001:200000:65536\nrunner:300000:0\nrunner:bad:65536\n"
	for _, assignment := range []string{"runner:400000:1\n", "1000:400000:65536\n"} {
		if !hasSubordinateRange(unrelated+assignment, "1000", "runner") {
			t.Errorf("did not find runner's assignment %q", assignment)
		}
	}
	if hasSubordinateRange(unrelated, "1000", "runner") {
		t.Error("malformed or unrelated entries matched the runner")
	}
}

func TestRemoveAbandonedStaging(t *testing.T) {
	d := diskLayout{root: t.TempDir()}
	keep := filepath.Join(d.envTemp(), "profile")
	writeTestFile(t, filepath.Join(keep, "file"), "environment")
	abandoned := []string{
		filepath.Join(d.envTemp(), ".index-old"),
		filepath.Join(d.envTemp(), ".src-old"),
		filepath.Join(d.envTemp(), ".archive-old"),
		d.mirror() + ".partial",
	}
	for _, path := range abandoned {
		writeTestFile(t, filepath.Join(path, "file"), "staging")
	}
	d.removeAbandoned()
	for _, path := range abandoned {
		assertRemovalAbsent(t, path)
	}
	if got := readTestFile(t, filepath.Join(keep, "file")); got != "environment" {
		t.Fatalf("live profile = %q", got)
	}
}

func TestRemoveAbandonedRejectsSymlinkedRoot(t *testing.T) {
	// A sweep that follows the root's symlink still leaves the target intact,
	// because the remover refuses the paths. Reject even offering those paths.
	d := diskLayout{root: t.TempDir()}
	outside := t.TempDir()
	staging := filepath.Join(outside, ".src-old", "file")
	check := filepath.Join(outside, checkWorktreePrefix+"old", "file")
	writeTestFile(t, staging, "staging")
	writeTestFile(t, check, "check")
	if err := os.Symlink(outside, d.envTemp()); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	d.removeAbandoned()
	d.removeAbandonedChecks(t.Context())
	if strings.Contains(log.String(), "release runner directory") || len(d.removal.retries) != 0 {
		t.Fatalf("attempted removal through symlinked environment root: %s", &log)
	}
	for _, warning := range []string{"read runner environment directory", "read runner check checkouts"} {
		if !strings.Contains(log.String(), warning) {
			t.Errorf("missing warning %q: %s", warning, &log)
		}
	}
	if got, err := os.Readlink(d.envTemp()); err != nil || got != outside {
		t.Errorf("environment root = %q, %v, want symlink to %s", got, err, outside)
	}
	if got := readTestFile(t, staging); got != "staging" {
		t.Errorf("staging file = %q", got)
	}
	if got := readTestFile(t, check); got != "check" {
		t.Errorf("check file = %q", got)
	}
}

func assertRemovalAbsent(t *testing.T, path string) {
	t.Helper()
	if _, err := os.Lstat(path); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("released path %s remains: %v", path, err)
	}
}

func removalTestRunner(t *testing.T) *Runner {
	t.Helper()
	r, err := New(Config{Root: t.TempDir(), CacheRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = r.db.Close() })
	return r
}

func makeRemovalDue(d *diskLayout, path string) {
	retry := d.removal.retries[path]
	retry.due = time.Time{}
	d.removal.retries[path] = retry
}
