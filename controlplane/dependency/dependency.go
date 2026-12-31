// Package dependency verifies GitHub dependency writes for control-plane callers.
package dependency

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/controlplane/github"
	"github.com/katl-dev/orchestrator/issues"
)

var ErrExternalBlocker = errors.New("dependency outside the target repository")

// Graph reads the live dependency graph and adds links in the target repository.
type Graph struct {
	Repository string
	Read       func(context.Context, int) (github.Issue, error)
	Add        func(context.Context, int, int) error
}

type Link struct {
	Waiting   int                       `json:"waiting"`
	Blocker   int                       `json:"blocker"`
	Rejection *github.RelationRejection `json:"rejection,omitempty"`
}

func (g Graph) HasBlocker(issue github.Issue, blocker int) bool {
	present, _ := issues.RelationCapacity(issue.BlockedBy, issues.IssueRef{Number: blocker, Repository: g.Repository}, issues.RelationLimit)
	return present
}

// blockers returns a node's outgoing waits. Closed nodes cannot extend a cycle.
func (g Graph) blockers(ctx context.Context, number int, prior []issues.IssueRef) ([]int, error) {
	item, err := g.Read(ctx, number)
	if errors.Is(err, github.ErrNotFound) || err == nil && item.State == "CLOSED" {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var blockers []int
	for _, ref := range item.BlockedBy {
		if !strings.EqualFold(ref.Repository, g.Repository) {
			return nil, ErrExternalBlocker
		}
		blockers = append(blockers, ref.Number)
	}
	for _, ref := range prior {
		blockers = append(blockers, ref.Number)
	}
	return blockers, nil
}

func (g Graph) ClosesCycle(ctx context.Context, link Link, prior map[int][]issues.IssueRef) (bool, error) {
	return issues.ClosesCycle(link.Waiting, link.Blocker, func(number int) ([]int, error) {
		return g.blockers(ctx, number, prior[number])
	})
}

func (g Graph) capacity(item github.Issue, link Link, prior []issues.IssueRef) (bool, string) {
	relations := issues.WithObservedRelations(item.BlockedBy, prior)
	present, fits := issues.RelationCapacity(relations, issues.IssueRef{Number: link.Blocker, Repository: g.Repository}, issues.RelationLimit)
	if !fits {
		return false, fmt.Sprintf("#%d cannot be recorded as blocked by #%d. It has %d blockers and the limit is %d.",
			link.Waiting, link.Blocker, len(relations), issues.RelationLimit)
	}
	if !present && link.Rejection != nil && link.Rejection.Full {
		return false, fmt.Sprintf("GitHub reported the %d-blocker limit for #%d while linking #%d (%d blockers visible).",
			issues.RelationLimit, link.Waiting, link.Blocker, len(relations))
	}
	return present, ""
}

// CheckCapacity checks that the whole set fits on the waiting issue.
func (g Graph) CheckCapacity(item github.Issue, blockers []int) string {
	var prior []issues.IssueRef
	for _, blocker := range blockers {
		present, why := g.capacity(item, Link{Waiting: item.Number, Blocker: blocker}, prior)
		if why != "" {
			return why
		}
		if !present {
			prior = append(prior, issues.IssueRef{Number: blocker, Repository: g.Repository})
		}
	}
	return ""
}

// Ensure observes existing links, checks capacity and cycles, and confirms the
// write by a fresh read. Prior contains verified additions from this batch.
// If saveRejection is supplied, it checkpoints a rejected write before the
// read-back so that a failed read cannot cause another rejected POST.
func (g Graph) Ensure(ctx context.Context, link *Link, prior map[int][]issues.IssueRef, saveRejection func() error) (bool, string, error) {
	item, err := g.Read(ctx, link.Waiting)
	if err != nil {
		return false, "", err
	}
	if present, why := g.capacity(item, *link, prior[link.Waiting]); present || why != "" {
		return present, why, nil
	}
	if link.Rejection == nil {
		cycle, err := g.ClosesCycle(ctx, *link, prior)
		switch {
		case cycle:
			return false, fmt.Sprintf("Linking #%d as blocked by #%d would create a dependency cycle.", link.Waiting, link.Blocker), nil
		case errors.Is(err, ErrExternalBlocker):
			return false, fmt.Sprintf("Cannot verify dependencies of #%d outside this repository.", link.Blocker), nil
		case err != nil:
			return false, "", err
		}
		// A repeat reads the existing edge before submitting the write again.
		if err := g.Add(ctx, link.Waiting, link.Blocker); err != nil {
			link.Rejection = github.RejectedRelation(err)
			if link.Rejection == nil {
				return false, "", err
			}
			if saveRejection != nil {
				if err := saveRejection(); err != nil {
					return false, "", err
				}
			}
		}
		item, err = g.Read(ctx, link.Waiting)
		if err != nil {
			return false, "", err
		}
		if present, why := g.capacity(item, *link, prior[link.Waiting]); present || why != "" && link.Rejection != nil {
			return present, why, nil
		}
	}
	if link.Rejection != nil {
		return false, fmt.Sprintf("GitHub refused the dependency of #%d on #%d (%s).", link.Waiting, link.Blocker, link.Rejection.Detail()), nil
	}
	return false, "", nil
}
