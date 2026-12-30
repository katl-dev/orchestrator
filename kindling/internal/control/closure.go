package control

import (
	"context"
	"errors"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control/decide"
	"github.com/katl-dev/orchestrator/kindling/internal/control/filing"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
)

// applyClosure closes the issue as its assessment decided and settles a
// refusal of it.
func (s *Kindling) applyClosure(ctx context.Context, o observe.Observation) error {
	decision, assessment := o.PendingClosure()
	var rejected filing.Refusal
	err := s.closer.Close(ctx, o.Snapshot, decision, assessment)
	if errors.As(err, &rejected) {
		doc, err := s.store.Load(o.Issue.Number)
		if err != nil {
			return err
		}
		to := decide.RouteClosureRefusal(o.Facts, rejected, doc.EpicSplit.RefusedAgain(o.Issue.Number), time.Now())
		if to.Record == nil {
			return s.handOver(ctx, o, to.Hold)
		}
		if err := s.publisher.Append(ctx, o.Issue.Number, *to.Record); err != nil {
			return err
		}
		if to.Requeue {
			s.sched.Add(o.Issue.Number)
		}
		return nil
	}
	return err
}
