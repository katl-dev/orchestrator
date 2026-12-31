// Package heads attributes a pull request's head commit to a runner or a
// trusted account, the head-attribution case of the admission rule in
// docs/design/delivery.md.
package heads

import (
	"context"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/controlplane/github"
)

// Attributor decides whether a head's text may reach a model.
type Attributor struct {
	store  *controlplane.Store
	client *github.Client
}

func New(store *controlplane.Store, client *github.Client) *Attributor {
	return &Attributor{store: store, client: client}
}

// Store returns the backing store, which admission also uses for WorkItem evidence.
func (a *Attributor) Store() *controlplane.Store {
	if a == nil {
		return nil
	}
	return a.store
}

// Admit reports whether the WorkItem's head commit on branch is attributed to
// a runner's recorded push, or to an entry of the branch's repository activity
// by an account trusted accepts. A caller passes the maintainer's list as it
// stands at this call, and Admit stores no answer, so removing an account
// withdraws what its entries admitted.
//
// GitHub is read only when the store does not already admit the head. The
// wait is recorded before the read, so a read that fails or outlives the
// caller's deadline still leaves the item waiting for this head; admission
// clears it. A repeat leaves the same state.
func (a *Attributor) Admit(ctx context.Context, workItem controlplane.Key, branch, head string, trusted func(accountID int64) bool) (bool, error) {
	admitted, err := a.admitted(ctx, branch, head, trusted, func() error {
		return a.store.SetHeadWait(ctx, workItem, branch, head)
	})
	if err != nil || !admitted {
		return false, err
	}
	return true, a.store.ClearHeadWait(ctx, workItem)
}

// Readable applies head attribution without changing a WorkItem's wait.
func (a *Attributor) Readable(ctx context.Context, branch, head string, trusted func(int64) bool) (bool, error) {
	return a.admitted(ctx, branch, head, trusted, nil)
}

func (a *Attributor) admitted(ctx context.Context, branch, head string, trusted func(int64) bool, beforeRead func() error) (bool, error) {
	ref := "refs/heads/" + branch
	admitted, err := a.store.HeadAdmitted(ctx, ref, head, trusted)
	if err != nil || admitted {
		return admitted, err
	}
	if beforeRead != nil {
		if err := beforeRead(); err != nil {
			return false, err
		}
	}

	// The activity filter is not relied on to be exact, and only actual
	// pushes are recorded. GitHub's activity ID detects repeat observations.
	activity, err := a.client.BranchActivity(ctx, branch)
	if err != nil {
		return false, err
	}
	var entries []controlplane.ActivityEntry
	for _, entry := range activity {
		if entry.Ref != ref || !controlplane.IsBranchPush(entry.Type) {
			continue
		}
		entries = append(entries, controlplane.ActivityEntry{
			ID:      entry.ID,
			ActorID: entry.ActorID,
			Ref:     entry.Ref,
			After:   entry.After,
			Type:    entry.Type,
		})
	}
	if err := a.store.RecordBranchActivity(ctx, entries); err != nil {
		return false, err
	}
	return a.store.HeadAdmitted(ctx, ref, head, trusted)
}
