package runner

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/field"
	"github.com/katl-dev/orchestrator/gitdiff"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

// nitScope keeps the approved head with the sorted file list for the brief
// and the final candidate check.
type nitScope struct {
	head           string
	paths          []string
	commandTimeout time.Duration
}

func (r *Runner) prepareNitScope(ctx context.Context, lease *apiv1.Lease, role *roles.Template, base string) (nitScope, error) {
	head := lease.GetStartHead()
	if !gitdiff.IsObjectID(base) {
		return nitScope{}, fmt.Errorf("nit base %q is not a commit hash", base)
	}
	if !gitdiff.IsObjectID(head) {
		return nitScope{}, fmt.Errorf("nit starting head %q is not a commit hash", head)
	}
	timeout := time.Duration(lease.GetCommandTimeoutMillis()) * time.Millisecond
	call, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	paths, err := r.gateChangedPaths(call, base, head)
	if err != nil {
		return nitScope{}, fmt.Errorf("read approved pull request paths: %w", err)
	}
	if role.Paths != nil {
		globs, err := r.rolePathGlobs(call, lease, role)
		if err != nil {
			return nitScope{}, err
		}
		paths = slices.DeleteFunc(paths, func(path string) bool {
			return !target.MatchPath(globs, path)
		})
	}
	slices.Sort(paths)
	return nitScope{head: head, paths: paths, commandTimeout: timeout}, nil
}

// partitionFindings takes the primary location of each finding. Its indices
// keep each finding associated with its description and optional edits.
func (s nitScope) partitionFindings(primary []field.Location) (eligible, excluded []int) {
	for i, at := range primary {
		if s.allows(at.Path()) {
			eligible = append(eligible, i)
		} else {
			excluded = append(excluded, i)
		}
	}
	return eligible, excluded
}

func (s nitScope) allows(path string) bool {
	_, ok := slices.BinarySearch(s.paths, path)
	return ok
}

// checkNitPaths takes the tree captured after all mechanical fixes.
func (r *Runner) checkNitPaths(ctx context.Context, scope nitScope, tree string) error {
	if !gitdiff.IsObjectID(tree) {
		return fmt.Errorf("nit candidate tree %q is not an object hash", tree)
	}
	call, cancel := context.WithTimeout(ctx, scope.commandTimeout)
	defer cancel()
	changes, err := r.candidateChanges(call, scope.head, tree)
	if err != nil {
		return err
	}
	if len(changes) == 0 {
		return errors.New("nit candidate tree is unchanged")
	}
	// Git reports renames as a deletion and an addition, so both paths
	// must have been allowed in the brief.
	for _, change := range changes {
		if !scope.allows(change.Path) {
			return fmt.Errorf("nit candidate may not change %q", change.Path)
		}
	}
	return nil
}
