package control

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/control/attempt"
	"github.com/katl-dev/orchestrator/kindling/internal/control/author"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs/implement"

	"github.com/katl-dev/orchestrator/kindling/internal/config"
	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
)

// runImplement runs the author as the loop would for act, without admission.
func runImplement(s *Kindling, ctx context.Context, j *attempt.Job, o observed, act action) error {
	return s.perform(s.implement.With(implement.Order{Fix: fixOf(act), FreshAuthor: freshAuthorOf(act)}), o)(ctx, j)
}

// runRebase runs the rebase as the loop would, without admission. It reads
// what act says from the ledger.
func runRebase(s *Kindling, ctx context.Context, j *attempt.Job, o observed, _ action) error {
	return s.perform(s.rebase, o)(ctx, j)
}

// runDelivery runs the author on the checkout at dir with d's inputs.
func runDelivery(s *Kindling, ctx context.Context, j *attempt.Job, o observed, dir string, d author.Delivery) error {
	d.Work = s.attempts.Tree(j, dir)
	j.Slotted = true // deliver runs inside the slot its caller took
	m := jobFunc(func(ctx context.Context, c jobs.Context, o issue.Snapshot) (update issue.Update, err error) {
		slotErr := c.WithSlot(ctx, func(slot jobs.Slot) error {
			update, err = s.author.Deliver(ctx, c, slot, o, d)
			return err
		})
		return update, slotErr
	})
	return s.perform(m, o)(ctx, j)
}

// onlyProfile configures role with one profile, which its job then chooses.
func onlyProfile(s *Kindling, role, profile string) {
	if s.config().Roles == nil {
		s.config().Roles = map[string]config.RoleSpec{}
	}
	spec := s.config().Roles[role]
	spec.Profiles = []string{profile}
	s.config().Roles[role] = spec
}

// runReviewJob runs the review as the loop would, without admission, with the
// named finder and checker.
func runReviewJob(s *Kindling, ctx context.Context, j *attempt.Job, o observed, profile, checker string) error {
	onlyProfile(s, o.ReviewRole(), profile)
	onlyProfile(s, config.RoleChecker, checker)
	return s.perform(s.review, o)(ctx, j)
}

func runRecheck(s *Kindling, ctx context.Context, j *attempt.Job, o observed, profile string) error {
	onlyProfile(s, config.RoleRechecker, profile)
	return s.perform(s.recheck, o)(ctx, j)
}

func runArchReview(s *Kindling, ctx context.Context, j *attempt.Job, o observed, profile string) error {
	onlyProfile(s, config.RoleArchitecture, profile)
	return s.perform(s.archReview, o)(ctx, j)
}

func runPlan(s *Kindling, ctx context.Context, j *attempt.Job, o observed) error {
	return s.perform(s.plan, o)(ctx, j)
}
