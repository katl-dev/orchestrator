package runner

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent/fake"
)

// copyFile stands in for a reflink on file systems that lack one.
func copyFile(dst, src *os.File) error {
	_, err := io.Copy(dst, src)
	return err
}

const (
	identityA = "/nix/store/aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa-shell-env"
	identityB = "/nix/store/bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb-shell-env"
)

func cacheLayout(t *testing.T) *diskLayout {
	t.Helper()
	root := t.TempDir()
	return &diskLayout{root: filepath.Join(root, "data"), cacheRoot: filepath.Join(root, "cache"), cloneFile: copyFile}
}

func writeTestFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func readTestFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func exists(path string) bool {
	_, err := os.Lstat(path)
	return err == nil
}

func TestSeedCacheClonesTheMatchingIdentityWithoutSharingWrites(t *testing.T) {
	d := cacheLayout(t)
	shared := d.sharedCache(identityA)
	writeTestFile(t, filepath.Join(shared, "top"), "top")
	writeTestFile(t, filepath.Join(shared, "dir", "deep", "file"), "deep")
	if err := os.Symlink("top", filepath.Join(shared, "link")); err != nil {
		t.Fatal(err)
	}
	if err := d.seedCache(t.Context(), "1", identityA); err != nil {
		t.Fatal(err)
	}
	cache := d.cacheDir("1")
	if readTestFile(t, filepath.Join(cache, "top")) != "top" || readTestFile(t, filepath.Join(cache, "dir", "deep", "file")) != "deep" {
		t.Fatal("the private cache lacks the shared content")
	}
	if target, err := os.Readlink(filepath.Join(cache, "link")); err != nil || target != "top" {
		t.Fatalf("symlink = %q, %v", target, err)
	}
	writeTestFile(t, filepath.Join(cache, "top"), "changed")
	writeTestFile(t, filepath.Join(cache, "dir", "new"), "new")
	if readTestFile(t, filepath.Join(shared, "top")) != "top" || exists(filepath.Join(shared, "dir", "new")) {
		t.Fatal("a write to the private cache reached the shared cache")
	}
}

func TestSeedCacheStartsEmptyWhenOnlyAnotherIdentityHasACache(t *testing.T) {
	d := cacheLayout(t)
	writeTestFile(t, filepath.Join(d.sharedCache(identityB), "file"), "b")
	if err := d.seedCache(t.Context(), "1", identityA); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(d.cacheDir("1"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("private cache = %v, %v; want empty", entries, err)
	}
}

func TestSeedCacheKeepsTheCacheForTheSameIdentity(t *testing.T) {
	d := cacheLayout(t)
	shared := d.sharedCache(identityA)
	writeTestFile(t, filepath.Join(shared, "old"), "old")
	if err := d.seedCache(t.Context(), "1", identityA); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(d.cacheDir("1"), "mine"), "mine")
	writeTestFile(t, filepath.Join(shared, "later"), "later")
	if err := d.seedCache(t.Context(), "1", identityA); err != nil {
		t.Fatal(err)
	}
	if readTestFile(t, filepath.Join(d.cacheDir("1"), "mine")) != "mine" || exists(filepath.Join(d.cacheDir("1"), "later")) {
		t.Fatal("preparing again replaced the work item's cache")
	}
}

func TestSeedCacheDoesNotCarryACacheAcrossIdentities(t *testing.T) {
	d := cacheLayout(t)
	writeTestFile(t, filepath.Join(d.sharedCache(identityA), "file"), "a")
	if err := d.seedCache(t.Context(), "1", identityA); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(d.cacheDir("1"), "mine"), "mine")
	if err := d.seedCache(t.Context(), "1", identityB); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(d.cacheDir("1"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("private cache = %v, %v; want empty", entries, err)
	}
}

func TestSeedCacheStartsEmptyWhenTheFileSystemCannotClone(t *testing.T) {
	d := cacheLayout(t)
	d.cloneFile = func(dst, src *os.File) error { return syscall.EOPNOTSUPP }
	writeTestFile(t, filepath.Join(d.sharedCache(identityA), "dir", "file"), "a")
	if err := d.seedCache(t.Context(), "1", identityA); err != nil {
		t.Fatal(err)
	}
	entries, err := os.ReadDir(d.cacheDir("1"))
	if err != nil || len(entries) != 0 {
		t.Fatalf("private cache = %v, %v; want empty", entries, err)
	}
	if readTestFile(t, d.cacheIdentity("1")) != identityA {
		t.Fatal("the marker does not name the identity")
	}
}

func TestSeedCacheReplacesACacheWithReadOnlyDirectories(t *testing.T) {
	d := cacheLayout(t)
	locked := filepath.Join(d.cacheDir("1"), "mod", "pkg")
	writeTestFile(t, filepath.Join(locked, "file"), "x")
	if err := os.Chmod(locked, 0o500); err != nil {
		t.Fatal(err)
	}
	if err := d.seedCache(t.Context(), "1", identityA); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(d.cacheDir("1"), "mod")) {
		t.Fatal("the old cache survived")
	}
	d.drain(t.Context())
}

func TestSeedCacheRejectsAnIdentityOutsideTheStore(t *testing.T) {
	d := cacheLayout(t)
	if err := d.seedCache(context.Background(), "1", "/tmp/x"); err == nil {
		t.Fatal("a path outside the store was accepted")
	}
}

func TestPrepareAttemptSeedsTheCacheOfTheRealisedIdentity(t *testing.T) {
	r, nix, repo := prepareFixture(t)
	lease := testLease("attempt", repo.main)
	const harnessRoot = "/nix/store/cccccccccccccccccccccccccccccccc-harness"
	r.cfg.Harnesses["test"] = fake.New(harnessRoot+"/bin/harness", nil)
	r.layout.cacheRoot = filepath.Join(t.TempDir(), "cache")
	shared := r.layout.sharedCache(nix.id)
	writeTestFile(t, filepath.Join(shared, "dir", "file"), "shared")
	writeTestFile(t, filepath.Join(r.layout.sharedCache(identityB), "other"), "other")

	// A deadline started before the clone would leave the closure query less
	// than its command timeout. Compare the deadline directly to avoid sleeps.
	var clonedAt time.Time
	r.layout.cloneFile = func(dst, src *os.File) error {
		err := copyFile(dst, src)
		clonedAt = time.Now()
		return err
	}
	r.nix = func(ctx context.Context, args []string, log io.Writer) ([]byte, error) {
		if args[0] == "path-info" && slices.Contains(args[2:], harnessRoot) {
			timeout := time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond
			if deadline, ok := ctx.Deadline(); !ok || clonedAt.IsZero() || deadline.Before(clonedAt.Add(timeout)) {
				t.Error("the harness closure query did not get a full command timeout after the cache was cloned")
			}
		}
		return nix.run(ctx, args, log)
	}
	out := r.prepareAttempt(t.Context(), lease, prepareInput{})
	if out.err != nil {
		t.Fatal(out.err)
	}
	if !slices.Contains(out.step.(*prepared).harnessClosure, harnessRoot) {
		t.Fatal("the harness closure was not looked up")
	}
	cache := r.layout.cacheDir("1")
	if readTestFile(t, filepath.Join(cache, "dir", "file")) != "shared" || exists(filepath.Join(cache, "other")) {
		t.Fatal("the private cache is not the realised identity's shared cache")
	}
	writeTestFile(t, filepath.Join(cache, "dir", "file"), "private")
	if readTestFile(t, filepath.Join(shared, "dir", "file")) != "shared" {
		t.Fatal("a private write reached the shared cache")
	}
}

func TestSeedCacheRebasesAbsoluteLinksIntoThePrivateCopy(t *testing.T) {
	d := cacheLayout(t)
	shared := d.sharedCache(identityA)
	writeTestFile(t, filepath.Join(shared, "dir", "file"), "shared")
	if err := os.Symlink(filepath.Join(shared, "dir", "file"), filepath.Join(shared, "abs")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(shared, "other"), "shared")
	if err := os.Symlink(filepath.Dir(shared)+"//"+filepath.Base(shared)+"/other", filepath.Join(shared, "redundant")); err != nil {
		t.Fatal(err)
	}
	if err := d.seedCache(t.Context(), "1", identityA); err != nil {
		t.Fatal(err)
	}
	cache := d.cacheDir("1")
	if target, err := os.Readlink(filepath.Join(cache, "abs")); err != nil || filepath.IsAbs(target) {
		t.Fatalf("link target = %q, %v; want a relative one", target, err)
	}
	writeTestFile(t, filepath.Join(cache, "abs"), "private")
	if readTestFile(t, filepath.Join(cache, "dir", "file")) != "private" || readTestFile(t, filepath.Join(shared, "dir", "file")) != "shared" {
		t.Fatal("a write through the cloned link did not stay in the private copy")
	}
	writeTestFile(t, filepath.Join(cache, "redundant"), "private")
	if readTestFile(t, filepath.Join(cache, "other")) != "private" || readTestFile(t, filepath.Join(shared, "other")) != "shared" {
		t.Fatal("a write through the link with a redundant separator did not stay in the private copy")
	}
}

func TestSeedCacheReplacesASymlinkAtTheCachePath(t *testing.T) {
	d := cacheLayout(t)
	shared := d.sharedCache(identityA)
	writeTestFile(t, filepath.Join(shared, "file"), "shared")
	if err := os.MkdirAll(d.workDir("1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shared, d.cacheDir("1")); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, d.cacheIdentity("1"), identityA)
	if err := d.seedCache(t.Context(), "1", identityA); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Lstat(d.cacheDir("1")); err != nil || !info.IsDir() {
		t.Fatalf("cache = %v, %v; want a directory", info, err)
	}
	writeTestFile(t, filepath.Join(d.cacheDir("1"), "file"), "private")
	if readTestFile(t, filepath.Join(shared, "file")) != "shared" {
		t.Fatal("the cache still reaches the shared directory")
	}
}

func TestSeedCacheKeepsTheCacheWhenTheMarkerCannotBeRead(t *testing.T) {
	d := cacheLayout(t)
	writeTestFile(t, filepath.Join(d.cacheDir("1"), "mine"), "mine")
	// A directory in the marker's place makes the read fail with an error other than not-exist.
	if err := os.MkdirAll(d.cacheIdentity("1"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := d.seedCache(t.Context(), "1", identityA); err == nil {
		t.Fatal("an unreadable marker was not reported")
	}
	if readTestFile(t, filepath.Join(d.cacheDir("1"), "mine")) != "mine" {
		t.Fatal("the cache was erased")
	}
}

func TestSeedCachePreservesFileModes(t *testing.T) {
	d := cacheLayout(t)
	path := filepath.Join(d.sharedCache(identityA), "ro")
	writeTestFile(t, path, "x")
	if err := os.Chmod(path, 0o444); err != nil {
		t.Fatal(err)
	}
	if err := d.seedCache(t.Context(), "1", identityA); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(d.cacheDir("1"), "ro"))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o444 {
		t.Fatalf("mode = %v, want 0444", info.Mode().Perm())
	}
}

func TestSeedCacheRebasesLinksRecordedWithTheResolvedCacheRoot(t *testing.T) {
	d := cacheLayout(t)
	real := filepath.Join(t.TempDir(), "disk")
	if err := os.MkdirAll(real, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(real, d.cacheRoot); err != nil {
		t.Fatal(err)
	}
	shared := d.sharedCache(identityA)
	resolved := filepath.Join(real, filepath.Base(shared))
	writeTestFile(t, filepath.Join(shared, "file"), "shared")
	if err := os.Symlink(filepath.Join(resolved, "file"), filepath.Join(shared, "abs")); err != nil {
		t.Fatal(err)
	}
	if err := d.seedCache(t.Context(), "1", identityA); err != nil {
		t.Fatal(err)
	}
	writeTestFile(t, filepath.Join(d.cacheDir("1"), "abs"), "private")
	if readTestFile(t, filepath.Join(shared, "file")) != "shared" {
		t.Fatal("a write through the cloned link reached the shared cache")
	}
	if readTestFile(t, filepath.Join(d.cacheDir("1"), "file")) != "private" {
		t.Fatal("the cloned link does not name the private file")
	}
}

func TestSeedCacheKeepsWhatAnAbsoluteLinkNamesAcrossDotDot(t *testing.T) {
	d := cacheLayout(t)
	shared := d.sharedCache(identityA)
	writeTestFile(t, filepath.Join(shared, "versions", "v1", "file"), "v1")
	writeTestFile(t, filepath.Join(shared, "versions", "manifest"), "versions")
	writeTestFile(t, filepath.Join(shared, "manifest"), "top")
	if err := os.Symlink("versions/v1", filepath.Join(shared, "current")); err != nil {
		t.Fatal(err)
	}
	// Resolved by the kernel, current/.. is versions, not the top directory.
	if err := os.Symlink(shared+"/current/../manifest", filepath.Join(shared, "sub-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shared+"/current/../../manifest", filepath.Join(shared, "top-link")); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(shared, "deep", "er"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(shared+"/current/../manifest", filepath.Join(shared, "deep", "er", "nested")); err != nil {
		t.Fatal(err)
	}
	if err := d.seedCache(t.Context(), "1", identityA); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"sub-link", filepath.Join("deep", "er", "nested")} {
		if got := readTestFile(t, filepath.Join(d.cacheDir("1"), name)); got != "versions" {
			t.Errorf("%s reads %q, want versions", name, got)
		}
	}
	writeTestFile(t, filepath.Join(d.cacheDir("1"), "top-link"), "private")
	if readTestFile(t, filepath.Join(d.cacheDir("1"), "manifest")) != "private" || readTestFile(t, filepath.Join(shared, "manifest")) != "top" {
		t.Fatal("a write through current/../../manifest did not stay in the private copy")
	}
}
