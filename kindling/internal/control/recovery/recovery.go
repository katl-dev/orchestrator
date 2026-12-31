// Package recovery decides which closed or unlisted issues still have
// unfinished work: refused filings to retire, merged pull requests, joined
// epics, interrupted writes and filing homes. It reads and releases the
// registrations behind that and leaves queuing what it returns to the loop.
package recovery

import (
	"context"
	"log/slog"
	"maps"
	"slices"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/store"
	"github.com/katl-dev/orchestrator/kindling/internal/github"
)

type registrations interface {
	Membership() (store.Membership, error)
	RetireRefusedFilings(held, protected map[int]bool) error
	InterruptedIssues(ctx context.Context) ([]int, error)
	Load(n int) (issue.Document, error)
}

type issueReader interface {
	Read(ctx context.Context, n int) (observe.Observation, error)
}

type releaser interface {
	ReleaseAbandoned(live map[int]bool) error
}

// Finder is what finding unfinished work reads and releases.
type Finder struct {
	Store  registrations
	Reader issueReader
	Filer  releaser
	Log    *slog.Logger
}

// Homes is what retiring refused filings observed, which Unfinished builds on
// within the same poll.
type Homes struct {
	Membership store.Membership // read after the retirement
	pending    map[int]bool
	checked    map[int]bool // whether the observation was conclusive
}

// Retire retires the refused filings of homes that are neither open, held nor
// unfinished. It reports false, having logged why, when the poll cannot go on.
func (f Finder) Retire(ctx context.Context, listed []github.Issue) (Homes, bool) {
	held := map[int]bool{}
	open := make(map[int]bool, len(listed))
	for _, i := range listed {
		open[i.Number] = true
		if i.HasLabel(issue.LabelActionNeeded) {
			held[i.Number] = true
		}
	}
	before, err := f.Store.Membership()
	if err != nil {
		f.Log.Error("read membership before retiring refused filings", "err", err)
		return Homes{}, false
	}
	protected := maps.Clone(open)
	h := Homes{pending: map[int]bool{}, checked: map[int]bool{}}
	for n := range before.RefusedHomes {
		if open[n] || held[n] {
			continue
		}
		o, err := f.Reader.Read(ctx, n)
		h.checked[n] = err == nil || github.IsNotFound(err)
		switch {
		case github.IsNotFound(err):
			continue
		case err != nil:
			f.Log.Error("observe refused filing home", "issue", n, "err", err)
			// An unreadable home may still be held. Keep its drafts this pass.
			held[n] = true
		// The graph may predate this observation. A home that reopened
		// in between is live and keeps its filing state.
		case o.Issue.State == "open" || o.UnfinishedFiling():
			protected[n] = true
			h.pending[n] = true
		}
	}
	// Retirement also checks the ledger where release can still be recorded.
	if ctx.Err() != nil {
		return Homes{}, false
	}
	if err := f.Store.RetireRefusedFilings(held, protected); err != nil {
		f.Log.Error("retire refused filings", "err", err)
		return Homes{}, false
	}
	if h.Membership, err = f.Store.Membership(); err != nil {
		f.Log.Error("read membership state", "err", err)
		return Homes{}, false
	}
	return h, true
}

// Work is the unfinished work found outside the open listing.
type Work struct {
	// Issues are to be reconciled whether or not they are selected. An issue
	// may appear more than once.
	Issues []int
	// Landed holds the open issues whose pull request has merged. Their drafts
	// and closing are due, and the merge does not move the issue's fingerprint.
	Landed map[int]bool
}

// Unfinished finds the work left on issues, given the open issues by number and
// the recently closed pull requests of repo. It also releases the filings of
// homes that have none left.
func (f Finder) Unfinished(ctx context.Context, h Homes, open map[int]github.Issue, closedPRs []github.PR, repo string) Work {
	// Recovery revisits merged pull requests whose issues may have closed
	// early. Only a completion for the PR and a settled display end recovery.
	var found []int
	landed := map[int]bool{}
	for _, pr := range closedPRs {
		n, ok := issue.PRIssue(pr, repo)
		if !pr.Merged || !ok {
			continue
		}
		doc, err := f.Store.Load(n)
		if err != nil {
			f.Log.Error("read issue state", "issue", n, "err", err)
			continue
		}
		completed := doc.Ledger.CompletedPR(pr.Number)
		if _, ok := open[n]; ok {
			landed[n] = landed[n] || !completed
			continue
		}
		if completed && doc.Completing == nil && (doc.Closing == nil || !doc.Closing.Pending) {
			continue
		}
		found = append(found, n)
	}
	live := make(map[int]bool, len(open))
	for n := range open {
		live[n] = true
	}
	add := func(n int) {
		live[n] = true
		if _, ok := open[n]; !ok && !slices.Contains(found, n) {
			found = append(found, n)
		}
	}
	// Read joined epics that disappeared from the open graph to confirm
	// closure, whether it was manual or its response was lost.
	for n := range h.Membership.Joined {
		add(n)
	}

	// A close can land without a response, and work can be suspended when
	// an issue closes. Neither needs a PR to be recovered.
	interrupted, err := f.Store.InterruptedIssues(ctx)
	releaseComplete := err == nil
	if err != nil {
		f.Log.Error("list interrupted issues", "err", err)
	}
	for _, n := range interrupted {
		add(n)
	}

	// A home outside the sets above stays live while its own observation
	// shows unfinished filing, even off the recent PR page.
	pending := maps.Clone(h.pending)
	for n := range h.Membership.Homes {
		if live[n] {
			continue
		}
		if complete, checked := h.checked[n]; checked {
			releaseComplete = releaseComplete && complete
			continue
		}
		o, err := f.Reader.Read(ctx, n)
		if github.IsNotFound(err) {
			continue
		}
		if err != nil {
			f.Log.Error("observe filing home", "issue", n, "err", err)
			releaseComplete = false
			continue
		}
		// The graph may predate this observation if the home reopened
		// after the listing.
		if o.Issue.State == "open" || o.UnfinishedFiling() {
			pending[n] = true
		}
	}
	// A pending home is reconciled even when the listing has it.
	for n := range pending {
		live[n] = true
		if !slices.Contains(found, n) {
			found = append(found, n)
		}
	}
	// Only release from a complete observation of filing homes. The next
	// resync retires the refused draft identities.
	if releaseComplete && ctx.Err() == nil {
		if err := f.Filer.ReleaseAbandoned(live); err != nil {
			f.Log.Error("release abandoned filings", "err", err)
		}
	}
	return Work{Issues: found, Landed: landed}
}
