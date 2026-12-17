package controlplane

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// Activity types the store records. GitHub and not the actor chooses the
// content of any other type, so no other type attributes a commit.
const (
	ActivityPush           = "push"
	ActivityForcePush      = "force_push"
	ActivityBranchCreation = "branch_creation"
)

// ActivityEntry is one entry of GitHub's repository activity for a branch.
// Only what attribution needs is held; an entry's before is never read.
type ActivityEntry struct {
	ID      int64 // GitHub's entry id, the key of a repeat read.
	ActorID int64
	Ref     string // Full ref name, such as refs/heads/branch.
	After   string
	Type    string
}

// IsBranchPush reports whether the activity type records a direct branch push.
func IsBranchPush(activityType string) bool {
	return activityType == ActivityPush || activityType == ActivityForcePush || activityType == ActivityBranchCreation
}

// RecordBranchActivity records entries of a pull request branch. A repeat is
// detected by the entry's id key and leaves the stored entry unchanged. A type
// other than push, force_push or branch_creation is an error, and nothing from
// the call is recorded.
func (s *Store) RecordBranchActivity(ctx context.Context, entries []ActivityEntry) error {
	for _, entry := range entries {
		if !IsBranchPush(entry.Type) {
			return fmt.Errorf("activity entry %d has unrecorded type %q", entry.ID, entry.Type)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, entry := range entries {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO branch_activity (id, ref, after, actor_id, type, recorded_at)
			VALUES (?, ?, ?, ?, ?, ?)
			ON CONFLICT(id) DO NOTHING
		`, entry.ID, entry.Ref, entry.After, entry.ActorID, entry.Type, time.Now().UnixNano()); err != nil {
			return err
		}
	}
	return tx.Commit()
}

// HeadAdmitted reports whether a runner or a trusted account is accountable
// for the commit head of the branch ref. A runner is when the store holds a
// push of the commit under a lease, whatever became of the move of the branch:
// the push record names the commit before any branch shows it, and the commit
// is the same text wherever the branch later points. An account is when a
// recorded entry for exactly ref names the commit as its after and trusted
// accepts its actor. Trust is evaluated here on every call and never stored,
// so removing an account withdraws what its entries admitted. Entries are
// neither ordered nor matched on their before.
func (s *Store) HeadAdmitted(ctx context.Context, ref, head string, trusted func(accountID int64) bool) (bool, error) {
	if head == "" {
		return false, nil
	}
	var pushed bool
	if err := s.db.QueryRowContext(ctx, `
		SELECT EXISTS (SELECT 1 FROM attempt_pushes WHERE commit_hash = ?)
	`, head).Scan(&pushed); err != nil || pushed {
		return pushed, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT DISTINCT actor_id FROM branch_activity WHERE ref = ? AND after = ?
	`, ref, head)
	if err != nil {
		return false, err
	}
	// The store has one connection, so the rows are read and released before
	// trusted runs: it may call out, such as for the App's account, and must
	// not hold every other store operation while it waits.
	var actors []int64
	for rows.Next() {
		var actor int64
		if err := rows.Scan(&actor); err != nil {
			_ = rows.Close()
			return false, err
		}
		actors = append(actors, actor)
	}
	err = rows.Err()
	if closeErr := rows.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return false, err
	}
	for _, actor := range actors {
		if trusted != nil && trusted(actor) {
			return true, nil
		}
	}
	return false, nil
}

// SetHeadWait records that the WorkItem waits on attribution of head, the head
// of its pull request branch. A repeat for the same branch and head keeps the
// time the wait began.
func (s *Store) SetHeadWait(ctx context.Context, workItem Key, branch, head string) error {
	if workItem.Kind != WorkItem || workItem.ID == "" || branch == "" || head == "" {
		return errors.New("head wait needs a WorkItem, a branch and a head")
	}
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO head_waits (work_item, branch, head, since) VALUES (?, ?, ?, ?)
		ON CONFLICT(work_item) DO UPDATE SET branch = excluded.branch, head = excluded.head, since = excluded.since
		WHERE head_waits.head <> excluded.head OR head_waits.branch <> excluded.branch
	`, workItem.ID, branch, head, time.Now().UnixNano())
	return err
}

// RequeueHeadWaits requeues the WorkItems waiting on attribution of a head of
// branch. A push to the branch may bring the trusted move they wait for. The
// requeue is idempotent, so a repeated delivery only reconciles again.
func (s *Store) RequeueHeadWaits(ctx context.Context, branch string) error {
	rows, err := s.db.QueryContext(ctx, "SELECT work_item FROM head_waits WHERE branch = ?", branch)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	var keys []Key
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return err
		}
		keys = append(keys, Key{Kind: WorkItem, ID: id})
	}
	if err := rows.Err(); err != nil {
		return err
	}
	s.Requeue(keys...)
	return nil
}

// ClearHeadWait removes the WorkItem's wait. Clearing none is not an error.
func (s *Store) ClearHeadWait(ctx context.Context, workItem Key) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM head_waits WHERE work_item = ?", workItem.ID)
	return err
}

// HeadWait reports the head the WorkItem waits on attribution for.
func (s *Store) HeadWait(ctx context.Context, workItem Key) (head string, since time.Time, ok bool, err error) {
	var nanos int64
	err = s.db.QueryRowContext(ctx, "SELECT head, since FROM head_waits WHERE work_item = ?", workItem.ID).Scan(&head, &nanos)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, false, nil
	}
	if err != nil {
		return "", time.Time{}, false, err
	}
	return head, time.Unix(0, nanos).UTC(), true, nil
}
