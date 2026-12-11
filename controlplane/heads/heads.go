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

// Admit reports whether the WorkItem's head commit on branch is attributed to
// a runner's recorded push, or to an entry of the branch's repository activity
// by an account trusted accepts. A caller passes the maintainer's list as it
// stands at this call, and Admit stores no answer, so removing an account
// withdraws what its entries admitted.
//
// GitHub is read only when the store does not already admit the head. A failed
// read admits nothing and returns its error. Each call that does not admit the
// head records the wait for it, and one that admits it clears the wait, so a
// repeat leaves the same state.
func (a *Attributor) Admit(ctx context.Context, workItem controlplane.Key, branch, head string, trusted func(accountID int64) bool) (bool, error) {
	ref := "refs/heads/" + branch
	admitted, err := a.store.HeadAdmitted(ctx, ref, head, trusted)
	if err != nil {
		return false, err
	}
	if !admitted {
		admitted, err = a.read(ctx, ref, branch, head, trusted)
	}
	if admitted {
		if clearErr := a.store.ClearHeadWait(ctx, workItem); clearErr != nil {
			return admitted, clearErr
		}
		return true, nil
	}
	if waitErr := a.store.SetHeadWait(ctx, workItem, head); waitErr != nil {
		return false, waitErr
	}
	return false, err
}

// read records the branch's activity and checks the head again. Entries of
// other refs are dropped because GitHub's filter is not relied on to be exact,
// and the store refuses types it does not record, so those are dropped here.
func (a *Attributor) read(ctx context.Context, ref, branch, head string, trusted func(int64) bool) (bool, error) {
	activity, err := a.client.BranchActivity(ctx, branch)
	if err != nil {
		return false, err
	}
	var entries []controlplane.ActivityEntry
	for _, entry := range activity {
		if entry.Ref != ref {
			continue
		}
		switch entry.Type {
		case controlplane.ActivityPush, controlplane.ActivityForcePush, controlplane.ActivityBranchCreation:
			entries = append(entries, controlplane.ActivityEntry{
				ID: entry.ID, ActorID: entry.ActorID, Ref: entry.Ref, After: entry.After, Type: entry.Type,
			})
		}
	}
	if err := a.store.RecordBranchActivity(ctx, entries); err != nil {
		return false, err
	}
	return a.store.HeadAdmitted(ctx, ref, head, trusted)
}
