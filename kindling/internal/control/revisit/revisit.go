// Package revisit decides whether an issue needs another pass: what changed
// since it was last reconciled, when the sweep is due, which issues the first
// resync still awaits and how often a failed pass is retried. It leaves the
// timers and the queue to the loop.
package revisit

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"slices"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

// sweepInterval bounds how long a ready issue goes unreconciled when nothing
// the resync reads of it changed. Its next step can still change without that:
// a wait that ends with time, or a change GitHub records elsewhere.
const sweepInterval = 15 * time.Minute

// retryDelays are the waits before a failed reconcile is queued again, for a
// failure that passes quickly, such as a read that does not yet show a write.
// After them the resync retries the issue at each poll.
var retryDelays = []time.Duration{5 * time.Second, 15 * time.Second}

// Board is the loop's record of passes. It has no lock: its owner guards it.
// The zero value is ready and has swept nothing.
type Board struct {
	// listed is each ready issue's fingerprint as the last resync read it, and
	// seen its fingerprint when it was last reconciled without error. swept is
	// when a resync last queued every ready issue.
	listed map[int]string
	seen   map[int]string
	swept  time.Time

	// awaiting holds the issues the first resync queued that are not yet
	// reconciled, nil until that resync has chosen them; synced is true once it
	// is done and every one of them has been reconciled.
	awaiting map[int]bool
	synced   bool

	failures map[int]int // each issue's consecutive failed reconciles
}

// Relist starts a new listing, forgetting the last one's fingerprints, and
// reports whether this one is to queue every ready issue.
func (b *Board) Relist(now time.Time) (sweep bool) {
	sweep = now.Sub(b.swept) >= sweepInterval
	if sweep {
		b.swept = now
	}
	b.listed = map[int]string{}
	return sweep
}

// SweepNext makes the next listing queue every ready issue.
func (b *Board) SweepNext() { b.swept = time.Time{} }

// List records what the resync read of ready issue n and reports whether that
// differs from what it was last reconciled at.
func (b *Board) List(n int, i github.Issue, blockers []github.Issue, pr *github.PR) (changed bool) {
	if b.listed == nil {
		b.listed = map[int]string{}
	}
	b.listed[n] = fingerprint(i, blockers, pr)
	return b.seen[n] != b.listed[n]
}

// Listed returns the fingerprint the last resync listed for issue n, which a
// pass reads before it begins and hands to Passed if it succeeds.
func (b *Board) Listed(n int) (string, bool) {
	fp, ok := b.listed[n]
	return fp, ok
}

// Passed records that issue n was reconciled at fingerprint fp.
func (b *Board) Passed(n int, fp string) {
	if b.seen == nil {
		b.seen = map[int]string{}
	}
	b.seen[n] = fp
}

// Forget makes the next resync look at issue n again.
func (b *Board) Forget(n int) { delete(b.seen, n) }

// Seen reports whether issue n has a successful pass on record.
func (b *Board) Seen(n int) bool {
	_, seen := b.seen[n]
	return seen
}

// Await records the issues the first resync is about to queue, so status can
// say when kindling has looked at each of them once. It returns them, and
// nothing on a later resync.
func (b *Board) Await(ready []github.Issue) map[int]bool {
	if b.awaiting != nil {
		return nil
	}
	b.awaiting = map[int]bool{}
	for _, i := range ready {
		b.awaiting[i.Number] = true
	}
	b.synced = len(b.awaiting) == 0
	return b.awaiting
}

// Reconciled notes that issue n has had a pass since start, and reports
// whether that pass was the last one awaited.
func (b *Board) Reconciled(n int) (justSynced bool) {
	if b.synced || b.awaiting == nil {
		return false
	}
	delete(b.awaiting, n)
	b.synced = len(b.awaiting) == 0
	return b.synced
}

// Synced reports whether the first resync is done and its issues reconciled.
func (b *Board) Synced() bool { return b.synced }

// Unsettled reports that the first resync has chosen its issues and some are
// still to be reconciled.
func (b *Board) Unsettled() bool { return b.awaiting != nil && !b.synced }

// Failed counts a failed pass of issue n and returns how long to wait before
// queuing it again, if it is to be retried ahead of the next resync. A spent
// rate limit is left to the resync, since an early retry would only spend more.
func (b *Board) Failed(n int, err error) (delay time.Duration, retry bool) {
	var limited *github.ErrRateLimited
	if errors.As(err, &limited) {
		return 0, false
	}
	failed := b.failures[n]
	if failed >= len(retryDelays) {
		return 0, false
	}
	if b.failures == nil {
		b.failures = map[int]int{}
	}
	b.failures[n]++
	d := retryDelays[failed]
	return d + rand.N(d/2), true
}

// Settled ends issue n's run of failures.
func (b *Board) Settled(n int) { delete(b.failures, n) }

// fingerprint is what the resync reads of an issue that its next step can
// depend on: GitHub's update time, which moves on any change to the issue,
// a comment included, and its open blockers, whose closing does not move it.
// For a held issue the next step can also depend on its open pull request.
func fingerprint(i github.Issue, blockers []github.Issue, pr *github.PR) string {
	ids := make([]int64, 0, len(blockers))
	for _, b := range blockers {
		ids = append(ids, b.ID)
	}
	slices.Sort(ids)
	fp := fmt.Sprint(i.UpdatedAt.UnixNano(), ids)
	if pr == nil {
		return fp
	}
	labels := make([]string, 0, len(pr.Labels))
	for _, label := range pr.Labels {
		labels = append(labels, label.Name)
	}
	slices.Sort(labels)
	return fp + fmt.Sprintf(" %d %q %q", pr.Number, pr.Head.SHA, labels)
}
