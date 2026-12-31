package runner

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/pathname"
	"github.com/katl-dev/orchestrator/runner/sandbox"
)

// sharedCache is the shared cache of an environment identity, a Nix store
// path. It is "" when the runner has no shared cache root or the identity is
// not a store path.
func (d *diskLayout) sharedCache(identity string) string {
	root := sandbox.StoreRoot(identity)
	if d.cacheRoot == "" || root == "" {
		return ""
	}
	name := filepath.Base(root)
	if !pathname.ValidComponent(name) {
		return ""
	}
	return filepath.Join(d.cacheRoot, name)
}

// cacheIdentity names the marker that records which identity seeded the work
// item's cache. It lies outside the mounted cache so a sandbox cannot forge it.
func (d *diskLayout) cacheIdentity(item string) string {
	return filepath.Join(d.workDir(item), "cache.identity")
}

// seedItemCache bounds only the seed by the lease's command timeout. Every
// caller seeding a work item's cache goes through it.
func (r *Runner) seedItemCache(ctx context.Context, lease *apiv1.Lease, env sandbox.Env) error {
	seed, cancel := context.WithTimeout(ctx, millis(lease.GetCommandTimeoutMillis()))
	defer cancel()
	return r.layout.seedCache(seed, lease.GetWorkItem(), env.ID)
}

// seedCache gives the work item a private cache for the environment identity:
// a clone of the identity's shared cache, or an empty one when it has none. A
// cache already seeded for the identity is kept. A cache seeded for another
// identity is replaced, never reused, so no cache crosses identities.
//
// A repeat is detected by the marker, which is written last and renamed into
// place. A crash at any step leaves it missing or naming another identity, so
// the next preparation wipes the cache and seeds again.
func (d *diskLayout) seedCache(ctx context.Context, item, identity string) error {
	if sandbox.StoreRoot(identity) == "" {
		return fmt.Errorf("environment identity %q is not a store path", identity)
	}
	cache, marker := d.cacheDir(item), d.cacheIdentity(item)
	// Only a missing entry, another identity or a cache that is not a plain
	// directory may lead to a reseed; an unexpected error leaves everything.
	held, err := os.ReadFile(marker)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	// Inspect the directory entry itself, since a symlink cannot hold the cache.
	info, err := os.Lstat(cache)
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if info != nil && info.IsDir() && string(held) == identity {
		return nil
	}
	if err := os.Remove(marker); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if info != nil && !info.IsDir() {
		// A malformed cache entry is a single name. Unlink never follows a
		// symlink or removes a directory.
		if err := unix.Unlink(cache); err != nil && !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	} else {
		if err := d.remove(cache); err != nil {
			return err
		}
	}
	if err := os.MkdirAll(cache, 0o700); err != nil {
		return err
	}
	if shared := d.sharedCache(identity); shared != "" {
		if err := d.cloneTree(ctx, shared, cache); err != nil {
			// A failed clone, an unsupported file system included, leaves the
			// work item with an empty cache: a cache never changes a result.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := d.remove(cache); err != nil {
				return err
			}
			if err := os.MkdirAll(cache, 0o700); err != nil {
				return err
			}
		}
	}
	tmp := marker + ".tmp"
	if err := os.WriteFile(tmp, []byte(identity), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, marker)
}

// cloneTree reproduces src under dst without following symlinks. Files share
// data blocks with the source through a reflink, so a write to dst never
// reaches src. It returns an error when src is missing or cannot be cloned.
func (d *diskLayout) cloneTree(ctx context.Context, src, dst string) error {
	clone := d.cloneFile
	if clone == nil {
		clone = reflink
	}
	resolved, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	return filepath.WalkDir(src, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		rel, err := filepath.Rel(src, path)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		info, err := entry.Info()
		if err != nil {
			return err
		}
		switch mode := info.Mode(); {
		case mode.IsDir():
			if rel == "." {
				return nil
			}
			return os.Mkdir(target, mode.Perm()|0o700)
		case mode&fs.ModeSymlink != 0:
			link, err := os.Readlink(path)
			if err != nil {
				return err
			}
			return os.Symlink(rebaseLink(src, resolved, dst, target, link), target)
		case mode.IsRegular():
			return cloneRegular(clone, path, target, mode.Perm())
		}
		return nil
	})
}

// rebaseLink turns an absolute link into the source tree into a relative link
// to the same place in the copy. The copy is mounted elsewhere in a sandbox and
// an absolute link would reach the shared cache from the host. A build can
// record either the configured source path or its resolved spelling.
func rebaseLink(src, resolvedSrc, dst, linkPath, link string) string {
	if !filepath.IsAbs(link) {
		return link
	}
	rest, ok := cacheLinkSuffix(src, link)
	if !ok && src != resolvedSrc {
		rest, ok = cacheLinkSuffix(resolvedSrc, link)
	}
	if !ok {
		return link
	}
	if rest == "" {
		rest = "."
	}
	// Preserve the suffix so the kernel follows intermediate symlinks before
	// resolving "..". If it appears to climb out of the tree, resolve it on the
	// source side to see whether a symlink actually keeps the target inside.
	if !filepath.IsLocal(rest) {
		resolvedLink, err := filepath.EvalSymlinks(link)
		if err != nil {
			return link
		}
		rest, err = filepath.Rel(resolvedSrc, resolvedLink)
		if err != nil || !filepath.IsLocal(rest) {
			return link
		}
	}
	dir, err := filepath.Rel(dst, filepath.Dir(linkPath))
	if err != nil {
		return link
	}
	if dir == "." {
		return rest
	}
	const sep = string(filepath.Separator)
	return strings.Repeat(".."+sep, strings.Count(dir, sep)+1) + rest
}

// cacheLinkSuffix compares the root's components, accepting repeated separators
// in an absolute target without cleaning the path below the root.
func cacheLinkSuffix(root, link string) (string, bool) {
	const sep = string(filepath.Separator)
	if !filepath.IsAbs(root) {
		return "", false
	}
	for part := range strings.SplitSeq(strings.TrimLeft(root, sep), sep) {
		name, rest, _ := strings.Cut(strings.TrimLeft(link, sep), sep)
		if name != part {
			return "", false
		}
		link = rest
	}
	return strings.TrimLeft(link, sep), true
}

func cloneRegular(clone func(dst, src *os.File) error, src, dst string, perm fs.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer func() { _ = in.Close() }()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, perm|0o600)
	if err != nil {
		return err
	}
	if err := clone(out, in); err != nil {
		_ = out.Close()
		return err
	}
	if err := out.Chmod(perm); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func reflink(dst, src *os.File) error {
	return unix.IoctlFileClone(int(dst.Fd()), int(src.Fd()))
}
