package control

import "context"

// runImplement runs the author as the loop would for act, without admission.
func runImplement(s *Kindling, ctx context.Context, j *job, o observed, act action) error {
	return s.perform(s.implement.with(implementOrder{fix: act.fix, freshAuthor: act.freshAuthor}), o)(ctx, j)
}

// runRebase runs the rebase as the loop would, without admission. It reads
// what act says from the ledger.
func runRebase(s *Kindling, ctx context.Context, j *job, o observed, _ action) error {
	return s.perform(s.rebase, o)(ctx, j)
}

// runDelivery runs the author on the checkout at dir with d's inputs.
func runDelivery(s *Kindling, ctx context.Context, j *job, o observed, dir string, d delivery) error {
	d.work = &issueTree{s: s, j: j, path: dir}
	j.slotted = true // deliver runs inside the slot its caller took
	m := jobFunc(func(ctx context.Context, c jobContext, o observed) (update jobUpdate, err error) {
		slotErr := c.withSlot(ctx, func(slot jobSlot) error {
			update, err = s.author.deliver(ctx, c, slot, o, d)
			return err
		})
		return update, slotErr
	})
	return s.perform(m, o)(ctx, j)
}
