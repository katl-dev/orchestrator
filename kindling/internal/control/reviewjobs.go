package control

import (
	"context"
	"fmt"

	"github.com/katl-dev/orchestrator/kindling/internal/sandbox"
)

// readOnlyCheckout prepares a worktree at head for an agent that only reads
// it, with the change against the default branch.
func (s *Kindling) readOnlyCheckout(ctx context.Context, j *job, head string) (work string, env sandbox.Env, diff string, err error) {
	if work, err = s.jobCheckout(ctx, j, head); err != nil {
		return
	}
	if j.issue != windowJob {
		if diff, err = s.ws.Diff(ctx, work, s.defaultRef()); err != nil {
			return
		}
	}
	// A head whose shell does not load is judged in the base's: the diff shows why.
	var report string
	env, report, err = s.loadEnv(ctx, j, work, false)
	if err == nil && j.issue == windowJob && report != "" {
		err = fmt.Errorf("window shell: %s", report)
	}
	return
}
