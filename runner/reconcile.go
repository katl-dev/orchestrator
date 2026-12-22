package runner

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/katl-dev/orchestrator/internal/pathname"
)

const (
	workItemOwner       = "work_item"
	reviewOwner         = "review"
	worldOwner          = "world"
	diskMeasureInterval = 15 * time.Minute
)

func (r *Runner) reconcileDiskLoop(ctx context.Context) {
	passes := time.NewTicker(drainInterval)
	defer passes.Stop()
	measurements := time.NewTicker(diskMeasureInterval)
	defer measurements.Stop()

	r.reconcileDisk(ctx)
	r.measureDisk(ctx)
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return
		case <-passes.C:
			r.reconcileDisk(ctx)
		case <-measurements.C:
			r.measureDisk(ctx)
		}
	}
}

func (r *Runner) reconcileDisk(ctx context.Context) {
	// Review checkout ownership uses the held item record, so release them
	// before forgetting a released item.
	r.reconcileReviews(ctx)
	r.reconcileWorkItems(ctx)
	r.reconcileEnvironments(ctx)
	if r.units != nil {
		r.reconcileWorlds(ctx)
	}
}

func (r *Runner) reconcileWorkItems(ctx context.Context) {
	dir := r.layout.workRoot()
	entries, err := readOwnerDirectory(dir)
	if err != nil {
		slog.Warn("list work directories", "path", dir, "error", err)
		return
	}
	r.mu.Lock()
	items, err := r.heldWorkItems()
	r.mu.Unlock()
	if err != nil {
		slog.Warn("list work items for disk reconcile", "error", err)
		return
	}

	paths := make(map[string]string)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		item, ok := strings.CutPrefix(entry.Name(), workItemPrefix)
		if !ok || !pathname.ValidComponent(item) {
			item = ""
		}
		paths[filepath.Join(dir, entry.Name())] = item
	}
	for _, item := range items {
		if pathname.ValidComponent(item) {
			paths[r.layout.workDir(item)] = item
		}
	}
	for _, path := range slices.Sorted(maps.Keys(paths)) {
		if ctx.Err() != nil {
			return
		}
		if err := r.reconcileWorkItem(ctx, path, paths[path]); err != nil {
			slog.Warn("reconcile work directory", "path", path, "error", err)
		}
	}
}

func (r *Runner) reconcileWorkItem(ctx context.Context, path, item string) error {
	r.mu.Lock()
	claimed, err := r.claimWorkRelease(ctx, path, item)
	r.mu.Unlock()
	if err != nil || !claimed {
		return err
	}

	err = r.layout.remove(path)
	if item != "" {
		r.mu.Lock()
		delete(r.releasing, item)
		// A lease may have arrived while we removed the directory, and a
		// later answer may already have marked its work item released again.
		if err == nil && !r.hasWorkAttempt(item) {
			err = r.forgetWorkItemLocked(item)
		}
		r.resumeAfterDiskRelease(ctx, item)
		r.mu.Unlock()
	}
	r.layout.pruneReleasedWorktrees(ctx)
	return err
}

// resumeAfterDiskRelease runs with mu held after clearing a release mark.
func (r *Runner) resumeAfterDiskRelease(ctx context.Context, item string) {
	if err := r.startWaiting(ctx); err != nil {
		select {
		case r.failures <- fmt.Errorf("resume waiting attempts after disk release for item %s: %w", item, err):
		default:
		}
	}
}

// claimWorkRelease checks ownership with mu held. The mark queues a new lease
// until the remover is done, without holding mu across the disk operation.
func (r *Runner) claimWorkRelease(ctx context.Context, path, item string) (bool, error) {
	if r.layout.removalPending(path) {
		return false, nil
	}
	if item != "" {
		if r.releasing[item] || r.hasWorkAttempt(item) {
			return false, nil
		}
		var released bool
		err := r.db.QueryRowContext(ctx, "SELECT released FROM work_items WHERE work_item = ?", item).Scan(&released)
		switch {
		case err == nil:
			if !released {
				return false, nil
			}
			r.releasing[item] = true
			return true, nil
		case !errors.Is(err, sql.ErrNoRows):
			return false, err
		}
	}
	claimed, err := r.claimDiskOrphan(path, workItemOwner)
	if claimed && item != "" {
		r.releasing[item] = true
	}
	return claimed, err
}

// hasWorkAttempt includes ended attempts still held for acknowledgement. It
// runs under mu, as do the corresponding changes to the map and attempt rows.
func (r *Runner) hasWorkAttempt(item string) bool {
	for _, a := range r.attempts {
		if a.lease.GetWorkItem() == item {
			return true
		}
	}
	return false
}

func (r *Runner) reconcileReviews(ctx context.Context) {
	dir := r.layout.reviewRoot()
	entries, err := readOwnerDirectory(dir)
	if err != nil {
		slog.Warn("list review directories", "path", dir, "error", err)
		return
	}
	for _, entry := range entries {
		if ctx.Err() != nil {
			return
		}
		path := filepath.Join(dir, entry.Name())
		if !entry.IsDir() {
			continue
		}
		// The latest review lease and the item release mark are durable.
		item, head := "", ""
		if split := strings.LastIndexByte(entry.Name(), '-'); split > 0 &&
			pathname.ValidComponent(entry.Name()[:split]) && commitPattern.MatchString(entry.Name()[split+1:]) {
			item, head = entry.Name()[:split], entry.Name()[split+1:]
		}
		r.mu.Lock()
		if item != "" && (r.releasing[item] || r.hasWorkAttempt(item)) {
			r.mu.Unlock()
			continue
		}
		var known bool
		if item != "" {
			var released bool
			var latest sql.NullString
			err = r.db.QueryRowContext(ctx, `SELECT w.released, h.head FROM work_items w
				LEFT JOIN review_heads h ON w.work_item = h.work_item WHERE w.work_item = ?`, item).Scan(&released, &latest)
			known = err == nil
			if known && !released && latest.Valid && latest.String == head {
				r.mu.Unlock()
				continue
			}
			if errors.Is(err, sql.ErrNoRows) {
				err = nil
			}
			if err != nil {
				r.mu.Unlock()
				slog.Warn("read review checkout owner", "path", path, "error", err)
				continue
			}
		}
		claimed := known
		if !known {
			claimed, err = r.claimDiskOrphan(path, reviewOwner)
		}
		if claimed && item != "" {
			// A new preparation must wait until the old checkout is released.
			r.releasing[item] = true
		}
		r.mu.Unlock()
		if claimed {
			err = r.layout.remove(path)
			r.layout.pruneReleasedWorktrees(ctx)
			r.mu.Lock()
			delete(r.releasing, item)
			r.resumeAfterDiskRelease(ctx, item)
			r.mu.Unlock()
		}
		if err != nil {
			slog.Warn("reconcile review directory", "path", path, "error", err)
		}
	}
}

// claimDiskOrphan runs with mu held. A pending in-place removal belongs to the
// drain, which may also have finished a retry since the listing. Count only a
// directory that still exists and has no pending removal.
func (r *Runner) claimDiskOrphan(path, owner string) (bool, error) {
	if r.layout.removalPending(path) {
		return false, nil
	}
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return false, nil
	}
	if err != nil || !info.IsDir() {
		return false, err
	}
	r.diskOrphans[owner]++
	slog.Info("runner disk orphan", "path", path, "owner", owner)
	return true, nil
}

func (r *Runner) reconcileEnvironments(ctx context.Context) {
	dir := r.layout.envTemp()
	entries, err := readOwnerDirectory(dir)
	if err != nil {
		slog.Warn("list runner environment profiles", "path", dir, "error", err)
		return
	}
	trees := make(map[string][]string)
	for _, entry := range entries {
		if tree := environmentLinkTree(entry.Name()); tree != "" && entry.Type()&fs.ModeSymlink != 0 {
			trees[tree] = append(trees[tree], entry.Name())
		}
	}
	if err := r.addStoredEnvironmentTrees(ctx, trees); err != nil {
		slog.Warn("list stored environments for disk reconcile", "error", err)
		return
	}
	for _, tree := range slices.Sorted(maps.Keys(trees)) {
		if ctx.Err() != nil {
			return
		}
		if err := r.reconcileEnvironment(ctx, tree, trees[tree]); err != nil {
			slog.Warn("reconcile environment profile", "tree", tree, "error", err)
		}
	}
}

func (r *Runner) addStoredEnvironmentTrees(ctx context.Context, trees map[string][]string) error {
	rows, err := r.db.QueryContext(ctx, "SELECT tree FROM environments")
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var tree string
		if err := rows.Scan(&tree); err != nil {
			return err
		}
		if _, listed := trees[tree]; !listed && commitPattern.MatchString(tree) {
			trees[tree] = nil
		}
	}
	return rows.Err()
}

func (r *Runner) reconcileEnvironment(ctx context.Context, tree string, links []string) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.realising[tree] != nil {
		return nil
	}
	var used bool
	var id string
	err := r.db.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM environment_uses WHERE tree = ?),
		COALESCE((SELECT id FROM environments WHERE tree = ?), '')`, tree, tree).Scan(&used, &id)
	if err != nil || used {
		return err
	}
	if cache := r.layout.sharedCache(id); cache != "" {
		if _, err := os.Lstat(cache); !errors.Is(err, fs.ErrNotExist) {
			return err
		}
	}
	_, probeTree, err := r.newestEnvironment(ctx)
	if err != nil || tree == probeTree {
		return err
	}
	// Unlink the profile first, then its generations, then forget the row.
	// A repeat after interruption sees only the remaining links and row.
	if err := r.layout.removeEnvironmentLink(tree); err != nil {
		return err
	}
	for _, name := range links {
		if name != tree {
			if err := r.layout.removeEnvironmentLink(name); err != nil {
				return err
			}
		}
	}
	_, err = r.db.ExecContext(ctx, "DELETE FROM environments WHERE tree = ?", tree)
	return err
}

func (r *Runner) measureDisk(ctx context.Context) {
	bytes, err := r.layout.measureOwnedDisk(ctx)
	if err != nil {
		if ctx.Err() == nil {
			slog.Warn("measure runner disk usage", "error", err)
		}
		return
	}
	r.mu.Lock()
	r.diskBytes = bytes
	r.mu.Unlock()
}
