package author

import (
	"context"
	"fmt"
	"strings"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
)

// pathLister lists the changed paths of a worktree that match none of patterns.
type pathLister interface {
	Outside(ctx context.Context, dir string, patterns []string) ([]string, error)
}

// OutsidePaths fails a change that touches a path outside the patterns of
// role's configuration, with a report naming the paths. It runs where the
// commit is made, before the checks, so the agent cannot skip it.
func OutsidePaths(ctx context.Context, git pathLister, cfg *config.Config, work, role string) (string, error) {
	paths, err := git.Outside(ctx, work, cfg.Roles[role].Paths)
	if err != nil || len(paths) == 0 {
		return "", err
	}
	return fmt.Sprintf("The %s may change only files matching %s. Your change also touches:\n\n- %s\n\nRevert those paths.",
		role, strings.Join(cfg.Roles[role].Paths, ", "), strings.Join(paths, "\n- ")), nil
}
