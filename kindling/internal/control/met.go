package control

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
)

func (s *Kindling) closeMet(ctx context.Context, o observe.Observation) error {
	n := o.Issue.Number
	a := o.Ledger.Last()
	if err := s.publisher.Closing(ctx, n, publish.MetClosingBody(a), nil, &ledger.Completion{Decision: a.Started}); err != nil {
		return err
	}
	return s.publisher.CloseCompleted(ctx, n)
}
