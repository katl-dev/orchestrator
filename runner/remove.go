package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"math/rand/v2"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/gitdiff"
)

const (
	removeTimeout        = 10 * time.Minute
	drainInterval        = time.Minute
	drainMaxWait         = 6 * time.Hour
	maxLeftovers         = 5
	checkWorktreePrefix  = ".candidate-"
	worktreePruneTimeout = 10 * time.Second
)

type removalState struct {
	mu      sync.Mutex
	retries map[string]removalRetry
	sources map[string]*removalSource
	bytes   int64
	wake    chan struct{}
}

type removalRetry struct {
	failure *apiv1.RemovalFailure
	// An in-place retry is for this directory only. The owner may have
	// recreated its path once the original directory went away.
	original fs.FileInfo
	due      time.Time
	wait     time.Duration
}

type removalSource struct {
	mu   sync.Mutex
	refs int
}

// lockRemovalSource serializes release and retry of the same in-place tree.
// A trash entry has no owner and is processed only by the drain.
func (d *diskLayout) lockRemovalSource(path string) func() {
	s := &d.removal
	s.mu.Lock()
	if s.sources == nil {
		s.sources = make(map[string]*removalSource)
	}
	source := s.sources[path]
	if source == nil {
		source = &removalSource{}
		s.sources[path] = source
	}
	source.refs++
	s.mu.Unlock()

	source.mu.Lock()
	return func() {
		source.mu.Unlock()
		s.mu.Lock()
		source.refs--
		if source.refs == 0 {
			delete(s.sources, path)
		}
		s.mu.Unlock()
	}
}

func (d *diskLayout) trashRoots() [3]string {
	var cacheTrash, runtimeTrash string
	if d.cacheRoot != "" {
		cacheTrash = filepath.Join(d.cacheRoot, ".trash")
	}
	if d.runtimeRoot != "" {
		runtimeTrash = filepath.Join(d.runtimeRoot, "trash")
	}
	return [3]string{filepath.Join(d.root, "trash"), cacheTrash, runtimeTrash}
}

// resolvedTrashRoots defines which trash directories count in disk metrics.
// Trash accounting adds their bytes and live-owner measurement excludes them.
func (d *diskLayout) resolvedTrashRoots() []string {
	var roots []string
	for _, trash := range d.trashRoots() {
		if trash == "" {
			continue
		}
		root, err := removalPath(filepath.Dir(trash), filepath.Base(trash))
		if err == nil {
			roots = append(roots, root)
		}
	}
	return roots
}

func validateRemovalPath(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path {
		return fmt.Errorf("refusing to remove %q: not a clean absolute path", path)
	}
	return nil
}

func (d *diskLayout) removalRoot(path string) (root, trash, rel string, err error) {
	if err := validateRemovalPath(path); err != nil {
		return "", "", "", err
	}
	trashes := d.trashRoots()
	for i, candidate := range [3]string{d.root, d.cacheRoot, d.runtimeRoot} {
		if candidate == "" {
			continue
		}
		if path == candidate || strings.HasPrefix(candidate, path+"/") ||
			path == trashes[i] || strings.HasPrefix(path, trashes[i]+"/") {
			return "", "", "", fmt.Errorf("refusing to remove %q: runner root or trash", path)
		}
		relative, relErr := filepath.Rel(candidate, path)
		if relErr == nil && filepath.IsLocal(relative) && len(candidate) > len(root) {
			root, trash, rel = candidate, trashes[i], relative
		}
	}
	if root == "" {
		err = fmt.Errorf("refusing to remove %q: outside the runner roots", path)
	}
	return root, trash, rel, err
}

// removalPath resolves the configured root, which may itself be a symlink.
// Below it, every ancestor of the tree must be a real directory.
func removalPath(root, rel string) (string, error) {
	resolved, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", err
	}
	path := resolved
	parts := strings.Split(rel, "/")
	for _, part := range parts[:len(parts)-1] {
		path = filepath.Join(path, part)
		info, err := os.Lstat(path)
		if err != nil {
			return "", err
		}
		if !info.IsDir() {
			return "", fmt.Errorf("refusing to traverse %s: not a directory", path)
		}
	}
	return filepath.Join(resolved, rel), nil
}

// remove releases a tree. Repeating the release sees an absent source after
// the rename, and repeating the drain sees only the entries still present.
func (d *diskLayout) remove(path string) error {
	root, trash, rel, err := d.removalRoot(path)
	if err != nil {
		return err
	}

	unlock := d.lockRemovalSource(path)
	defer unlock()
	actual, info, err := removalDirectory(root, rel)
	if errors.Is(err, fs.ErrNotExist) {
		d.recordRemoval(path, nil, nil, nil)
		return nil
	}
	if err != nil {
		return err
	}

	ctx, cancel := context.WithTimeout(context.Background(), removeTimeout)
	defer cancel()
	if remaining, err := d.checkRemovalMounts(ctx, actual, info); err != nil {
		d.recordRemoval(path, info, err, remaining)
		d.wakeDrain()
		return err
	}

	actualTrash := filepath.Join(strings.TrimSuffix(actual, rel), filepath.Base(trash))
	if err := makeRemovalDirWritable(actual, info); err == nil {
		err = moveToTrash(ctx, actual, actualTrash, strings.ReplaceAll(rel, "/", "-"))
		if err == nil {
			d.recordRemoval(path, nil, nil, nil)
			d.wakeDrain()
			return nil
		}
	}
	remaining, cause := d.unlinkTree(ctx, actual, info)
	d.recordRemoval(path, info, cause, remaining)
	d.wakeDrain()
	return cause
}

func (d *diskLayout) removalPending(path string) bool {
	d.removal.mu.Lock()
	defer d.removal.mu.Unlock()
	_, pending := d.removal.retries[path]
	return pending
}

var profileGeneration = regexp.MustCompile(`^[0-9]+-link$`)

// environmentLinkTree recognises the profile and generation links Nix writes.
func environmentLinkTree(name string) string {
	tree, suffix, generation := strings.Cut(name, "-")
	if gitdiff.IsObjectID(tree) && (!generation || profileGeneration.MatchString(suffix)) {
		return tree
	}
	return ""
}

// removeEnvironmentLink unlinks just the profile entry, never its store target.
// A repeat sees a missing link.
func (d *diskLayout) removeEnvironmentLink(name string) error {
	if environmentLinkTree(name) == "" {
		return fmt.Errorf("refusing to unlink %q: not an environment profile name", name)
	}
	root, _, rel, err := d.removalRoot(filepath.Join(d.envTemp(), name))
	if err != nil {
		return err
	}
	path, err := removalPath(root, rel)
	if err == nil {
		var entry fs.FileInfo
		entry, err = os.Lstat(path)
		if err == nil {
			if entry.Mode()&fs.ModeSymlink == 0 {
				return fmt.Errorf("refusing to unlink %s: not an environment profile link", path)
			}
			err = unix.Unlink(path)
		}
	}
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	return err
}

func removalDirectory(root, rel string) (string, fs.FileInfo, error) {
	path, err := removalPath(root, rel)
	if err != nil {
		return "", nil, err
	}
	info, err := removalDirectoryInfo(path)
	return path, info, err
}

func removalDirectoryInfo(path string) (fs.FileInfo, error) {
	info, err := os.Lstat(path)
	if err == nil && !info.IsDir() {
		err = fmt.Errorf("refusing to remove %s: not a directory", path)
	}
	return info, err
}

func moveToTrash(ctx context.Context, path, trash, name string) error {
	if err := os.Mkdir(trash, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	info, err := os.Lstat(trash)
	if err != nil {
		return err
	}
	if !info.IsDir() {
		return fmt.Errorf("trash %s is not a directory", trash)
	}
	for ctx.Err() == nil {
		dst := filepath.Join(trash, fmt.Sprintf("%s-%08x", name, rand.Uint32()))
		err := unix.Renameat2(unix.AT_FDCWD, path, unix.AT_FDCWD, dst, unix.RENAME_NOREPLACE)
		if !errors.Is(err, fs.ErrExist) {
			return err
		}
	}
	return ctx.Err()
}

func (d *diskLayout) wakeDrain() {
	select {
	case d.removal.wake <- struct{}{}:
	default:
	}
}

func (r *Runner) drainLoop(ctx context.Context) {
	ticker := time.NewTicker(drainInterval)
	defer ticker.Stop()
	for ctx.Err() == nil {
		r.layout.drain(ctx)
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-r.layout.removal.wake:
		}
	}
}

func (d *diskLayout) recordRemoval(path string, original fs.FileInfo, err error, remaining []string) {
	s := &d.removal
	s.mu.Lock()
	if err == nil {
		delete(s.retries, path)
		s.mu.Unlock()
		return
	}
	if s.retries == nil {
		s.retries = make(map[string]removalRetry)
	}
	prior := s.retries[path]
	reason := err.Error()
	if prior.failure != nil && (original == nil || prior.original != nil && os.SameFile(original, prior.original)) {
		reason = prior.failure.Reason
	} else {
		prior.wait = 0
	}
	// Names on disk can contain bytes that cannot be sent in a protobuf string.
	for i, entry := range remaining {
		remaining[i] = strings.ToValidUTF8(entry, "\uFFFD")
	}
	failure := &apiv1.RemovalFailure{
		Path:      strings.ToValidUTF8(path, "\uFFFD"),
		Reason:    strings.ToValidUTF8(reason, "\uFFFD"),
		Leftovers: remaining,
	}
	wait := min(max(drainInterval, prior.wait*2), drainMaxWait)
	s.retries[path] = removalRetry{failure: failure, original: original, due: time.Now().Add(jitter(wait)), wait: wait}
	s.mu.Unlock()
	slog.Warn("removal-failed", "path", path, "reason", failure.Reason, "leftovers", remaining)
}

func (d *diskLayout) removalStatus() ([]*apiv1.RemovalFailure, map[string]int64) {
	s := &d.removal
	s.mu.Lock()
	defer s.mu.Unlock()
	var failures []*apiv1.RemovalFailure
	for _, path := range slices.Sorted(maps.Keys(s.retries)) {
		failures = append(failures, s.retries[path].failure)
	}
	return failures, map[string]int64{"trash": s.bytes}
}

func (d *diskLayout) drain(ctx context.Context) {
	s := &d.removal
	s.mu.Lock()
	candidates := maps.Clone(s.retries)
	s.mu.Unlock()
	if candidates == nil {
		candidates = make(map[string]removalRetry)
	}
	for _, trash := range d.trashRoots() {
		if trash == "" {
			continue
		}
		root, err := removalPath(filepath.Dir(trash), filepath.Base(trash))
		if err != nil {
			continue
		}
		info, err := os.Lstat(root)
		if err != nil || !info.IsDir() {
			continue
		}
		entries, err := os.ReadDir(root)
		if err != nil {
			slog.Warn("read runner trash", "path", trash, "error", err)
		}
		for _, entry := range entries {
			path := filepath.Join(trash, entry.Name())
			if _, known := candidates[path]; !known {
				candidates[path] = removalRetry{}
			}
		}
	}
	prune := false
	for _, path := range slices.Sorted(maps.Keys(candidates)) {
		if ctx.Err() != nil {
			return
		}
		retry := candidates[path]
		d.drainTree(ctx, path, retry)
		if !prune && retry.original != nil && d.removalMayPruneWorktree(path) {
			// The checkout may have outlived the initial removal and prune.
			_, err := os.Lstat(path)
			prune = errors.Is(err, fs.ErrNotExist)
		}
	}
	if prune {
		d.pruneReleasedWorktrees(ctx)
	}
	d.measureTrash(ctx)
}

func (d *diskLayout) removalMayPruneWorktree(path string) bool {
	switch filepath.Dir(path) {
	case d.workRoot(), d.reviewRoot():
		return true
	case d.envTemp():
		return strings.HasPrefix(filepath.Base(path), checkWorktreePrefix)
	default:
		return false
	}
}

func (d *diskLayout) drainTree(ctx context.Context, path string, retry removalRetry) {
	var root, rel string
	if retry.original != nil {
		unlock := d.lockRemovalSource(path)
		defer unlock()
		d.removal.mu.Lock()
		retry = d.removal.retries[path]
		d.removal.mu.Unlock()
		if retry.original == nil {
			return
		}
		var err error
		root, _, rel, err = d.removalRoot(path)
		if err != nil {
			d.recordRemoval(path, nil, nil, nil)
			return
		}
	} else {
		// Resolve from the configured root, so a replaced trash directory
		// still has to pass the same ancestor checks as the original tree.
		trash := filepath.Dir(path)
		root, rel = filepath.Dir(trash), filepath.Join(filepath.Base(trash), filepath.Base(path))
	}
	actual, info, err := removalDirectory(root, rel)
	if errors.Is(err, fs.ErrNotExist) || retry.original != nil && info != nil && !os.SameFile(retry.original, info) {
		d.recordRemoval(path, nil, nil, nil)
		return
	}
	if time.Now().Before(retry.due) {
		return
	}
	var remaining []string
	if err == nil {
		treeCtx, cancel := context.WithTimeout(ctx, removeTimeout)
		defer cancel()
		remaining, err = d.checkRemovalMounts(treeCtx, actual, info)
		if err == nil {
			remaining, err = d.unlinkTree(treeCtx, actual, info)
		}
	}
	if ctx.Err() == nil {
		d.recordRemoval(path, retry.original, err, remaining)
	}
}

func (d *diskLayout) measureTrash(ctx context.Context) {
	table, err := d.readMountinfo()
	if err != nil {
		return
	}
	var bytes int64
	for _, root := range d.resolvedTrashRoots() {
		bytes += allocatedBytes(ctx, root, mountsUnder(table, root), nil, false)
	}
	pending := d.inPlaceTrash()
	for path := range pending {
		bytes += allocatedBytes(ctx, path, mountsUnder(table, path), pending, true)
	}
	if ctx.Err() == nil {
		d.removal.mu.Lock()
		d.removal.bytes = bytes
		d.removal.mu.Unlock()
	}
}

// measureOwnedDisk measures each live owner bucket. The drain measures trash,
// including failed in-place releases, on its own schedule.
func (d *diskLayout) measureOwnedDisk(ctx context.Context) (map[string]int64, error) {
	table, err := d.readMountinfo()
	if err != nil {
		return nil, err
	}
	root, err := filepath.EvalSymlinks(d.root)
	if err != nil {
		return nil, err
	}
	pending := d.inPlaceTrash()
	excluded := maps.Clone(pending)
	for _, root := range d.resolvedTrashRoots() {
		excluded[root] = true
	}
	roots := map[string]string{
		workItemOwner: filepath.Join(root, filepath.Base(d.workRoot())),
		reviewOwner:   filepath.Join(root, filepath.Base(d.reviewRoot())),
		worldOwner:    filepath.Join(root, filepath.Base(d.worldRoot())),
		"runner":      root,
		"cache":       "",
	}
	if d.cacheRoot != "" {
		cache, err := filepath.EvalSymlinks(d.cacheRoot)
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, err
		}
		roots["cache"] = cache
	}
	for _, path := range roots {
		if path != "" {
			excluded[path] = true
		}
	}
	bytes := make(map[string]int64, len(roots))
	for owner, path := range roots {
		bytes[owner] = 0
		if path == "" || pending[path] {
			continue
		}
		// An owner's root may be mounted. Nested mounts are excluded.
		mounts := slices.DeleteFunc(mountsUnder(table, path), func(mount string) bool { return mount == path })
		bytes[owner] = allocatedBytes(ctx, path, mounts, excluded, true)
	}
	return bytes, ctx.Err()
}

// inPlaceTrash resolves pending removal paths and checks their identity.
// A replacement at a former owner's path does not belong to trash.
func (d *diskLayout) inPlaceTrash() map[string]bool {
	d.removal.mu.Lock()
	retries := maps.Clone(d.removal.retries)
	d.removal.mu.Unlock()
	pending := make(map[string]bool)
	for path, retry := range retries {
		if retry.original == nil {
			continue
		}
		root, _, rel, err := d.removalRoot(path)
		if err != nil {
			continue
		}
		actual, info, err := removalDirectory(root, rel)
		if err == nil && os.SameFile(retry.original, info) {
			pending[actual] = true
		}
	}
	return pending
}

func allocatedBytes(ctx context.Context, root string, mounts []string, excluded map[string]bool, includeRoot bool) int64 {
	info, err := os.Lstat(root)
	if err != nil || !info.IsDir() {
		return 0
	}
	dev := info.Sys().(*syscall.Stat_t).Dev
	var bytes int64
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err != nil {
			return nil
		}
		if slices.Contains(mounts, path) || path != root && excluded[path] {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if path == root && !includeRoot {
			return nil
		}
		info, err := entry.Info()
		if err != nil {
			return nil
		}
		stat := info.Sys().(*syscall.Stat_t)
		if stat.Dev != dev {
			if entry.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		bytes += stat.Blocks * 512
		return nil
	})
	return bytes
}

// removeAbandoned runs before adoption or a new environment evaluation.
// The patterns name only temporary directories with no live creator at startup.
func (d *diskLayout) removeAbandoned() {
	dir := d.envTemp()
	entries, err := readOwnerDirectory(dir)
	if err != nil {
		slog.Warn("read runner environment directory", "path", dir, "error", err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if strings.HasPrefix(name, ".index-") || strings.HasPrefix(name, ".src-") || strings.HasPrefix(name, ".archive-") {
			d.cleanup(filepath.Join(dir, name))
		}
	}
	d.cleanup(d.mirror() + ".partial")
}

// removeAbandonedChecks runs after the command sweep. These checkouts belong
// to the old runner process and no unit can still be using them.
func (d *diskLayout) removeAbandonedChecks(ctx context.Context) {
	dir := d.envTemp()
	entries, err := readOwnerDirectory(dir)
	if err != nil {
		slog.Warn("read runner check checkouts", "path", dir, "error", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), checkWorktreePrefix) {
			d.cleanup(filepath.Join(dir, entry.Name()))
		}
	}
	// Also covers a crash after the checkout was released but before its
	// registration was pruned.
	d.pruneReleasedWorktrees(ctx)
}

func (d *diskLayout) pruneReleasedWorktrees(ctx context.Context) {
	if err := d.pruneWorktreesAfterRemoval(ctx); err != nil && ctx.Err() == nil {
		slog.Warn("prune released runner worktrees", "error", err)
	}
}

// pruneWorktreesAfterRemoval reports failure to callers that still hold the
// owner record and need to retry before forgetting it.
func (d *diskLayout) pruneWorktreesAfterRemoval(ctx context.Context) error {
	call, cancel := context.WithTimeout(ctx, worktreePruneTimeout)
	defer cancel()
	unlock, err := d.lock(call)
	if err == nil {
		defer unlock()
		if _, err = os.Stat(d.mirror()); errors.Is(err, fs.ErrNotExist) {
			return nil
		}
		if err == nil {
			err = d.pruneWorktrees(call)
		}
	}
	return err
}

func (d *diskLayout) cleanup(path string) {
	if err := d.remove(path); err != nil {
		slog.Warn("release runner directory", "path", path, "error", err)
	}
}

func (d *diskLayout) readMountinfo() (string, error) {
	if d.mountinfo != nil {
		return d.mountinfo()
	}
	data, err := os.ReadFile("/proc/self/mountinfo")
	return string(data), err
}

func (d *diskLayout) checkRemovalMounts(ctx context.Context, path string, info fs.FileInfo) ([]string, error) {
	table, err := d.readMountinfo()
	if err != nil {
		return []string{path}, fmt.Errorf("refusing to remove %s: read mount table: %w", path, err)
	}
	if mounts := mountsUnder(table, path); len(mounts) > 0 {
		return leftovers(ctx, path, info, mounts),
			fmt.Errorf("refusing to remove %s: mounted filesystems at %s", path, strings.Join(mounts, ", "))
	}
	return nil, nil
}

func (d *diskLayout) unlinkTree(ctx context.Context, path string, info fs.FileInfo) ([]string, error) {
	unlink := d.unlink
	if unlink == nil {
		unlink = os.Remove
	}
	err := removePath(ctx, path, info.Sys().(*syscall.Stat_t).Dev, unlink)
	// The tree could have vanished even if an individual unlink failed.
	_, statErr := os.Lstat(path)
	if statErr == nil && ctx.Err() == nil && d.unshare != "" && runnerHasSubordinateIDs() {
		// Retry only what the first walk left. The parent has already checked
		// confinement and mounts for this tree.
		args := append([]string{"--map-auto", "--map-root-user", "--"}, d.walk...)
		cmd := exec.CommandContext(ctx, d.unshare, append(args, path)...)
		cmd.Env = []string{"PATH=" + strings.Join(d.hostPath, string(os.PathListSeparator))}
		cmd.Stderr = os.Stderr
		if childErr := cmd.Run(); childErr != nil {
			slog.Warn("subordinate-ID removal walk", "path", path, "error", childErr)
		}
		_, statErr = os.Lstat(path)
	}
	if errors.Is(statErr, fs.ErrNotExist) {
		return nil, nil
	}
	if err == nil {
		err = statErr
		if err == nil {
			err = fmt.Errorf("directory still exists: %s", path)
		}
	}
	return leftovers(ctx, path, info, nil), err
}

// RemoveTree walks a directory whose confinement and mounts the caller has
// checked. The runner's namespace child uses it to retry the same walk.
func RemoveTree(ctx context.Context, path string) error {
	if err := validateRemovalPath(path); err != nil {
		return err
	}
	info, err := removalDirectoryInfo(path)
	if err != nil {
		return err
	}
	return removePath(ctx, path, info.Sys().(*syscall.Stat_t).Dev, os.Remove)
}

func runnerHasSubordinateIDs() bool {
	uid := strconv.Itoa(os.Getuid())
	var username string
	if account, err := user.Current(); err == nil {
		username = account.Username
	}
	for _, name := range []string{"/etc/subuid", "/etc/subgid"} {
		data, err := os.ReadFile(name)
		if err != nil || !hasSubordinateRange(string(data), uid, username) {
			return false
		}
	}
	return true
}

// Deliberate duplication: hasSubordinateIDs in hostunit_runnerhost_test.go
// requires a 65536-ID fixture range. Share the check if production needs that minimum.
func hasSubordinateRange(data, uid, username string) bool {
	for line := range strings.Lines(data) {
		fields := strings.Split(strings.TrimSpace(line), ":")
		if len(fields) != 3 || fields[0] == "" || fields[0] != uid && fields[0] != username {
			continue
		}
		_, startErr := strconv.ParseUint(fields[1], 10, 32)
		length, lengthErr := strconv.ParseUint(fields[2], 10, 32)
		if startErr == nil && lengthErr == nil && length > 0 {
			return true
		}
	}
	return false
}

func makeRemovalDirWritable(path string, info fs.FileInfo) error {
	if info.Sys().(*syscall.Stat_t).Uid == uint32(os.Getuid()) && info.Mode() != fs.ModeDir|0o700 {
		return os.Chmod(path, 0o700)
	}
	return nil
}

// mountsUnder, unescapeMountinfo, removePath and leftovers are adapted from
// katl's internal/devclean/remove.go.
func mountsUnder(mountinfo, root string) []string {
	var found []string
	for line := range strings.SplitSeq(mountinfo, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 5 {
			continue
		}
		point := unescapeMountinfo(fields[4])
		if point == root || strings.HasPrefix(point, root+"/") {
			found = append(found, point)
		}
	}
	return found
}

func unescapeMountinfo(s string) string {
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if n, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(n))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// removePath unlinks symlinks as entries and stays on the tree's filesystem.
// It keeps the first error and still tries unrelated entries.
func removePath(ctx context.Context, path string, dev uint64, unlink func(string) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if info.Sys().(*syscall.Stat_t).Dev != dev {
		return fmt.Errorf("skipping %s: different filesystem", path)
	}
	var first error
	if info.IsDir() {
		first = makeRemovalDirWritable(path, info)
		list, err := os.ReadDir(path)
		if err != nil {
			if first != nil {
				return first
			}
			return err
		}
		for _, entry := range list {
			if ctx.Err() != nil {
				break
			}
			err := removePath(ctx, filepath.Join(path, entry.Name()), dev, unlink)
			if first == nil {
				first = err
			}
		}
	}
	err = ctx.Err()
	if err == nil {
		err = unlink(path)
	}
	if first != nil {
		return first
	}
	return err
}

func leftovers(ctx context.Context, root string, info fs.FileInfo, mounts []string) []string {
	var found []string
	dev := info.Sys().(*syscall.Stat_t).Dev
	_ = filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		switch {
		case err != nil:
			found = append(found, path)
		case slices.Contains(mounts, path):
			found = append(found, path)
			if len(found) < maxLeftovers && entry.IsDir() {
				return fs.SkipDir
			}
		case entry.IsDir():
			info, err := entry.Info()
			var list []os.DirEntry
			if err == nil && info.Sys().(*syscall.Stat_t).Dev == dev {
				list, _ = os.ReadDir(path)
			}
			if len(list) == 0 {
				found = append(found, path)
				if len(found) < maxLeftovers {
					return fs.SkipDir
				}
			}
		default:
			found = append(found, path)
		}
		if len(found) >= maxLeftovers {
			return fs.SkipAll
		}
		return nil
	})
	if len(found) == 0 {
		return []string{root}
	}
	return found
}
