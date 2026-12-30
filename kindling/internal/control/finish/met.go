package finish

import (
	"context"

	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
	"github.com/katl-dev/orchestrator/kindling/internal/control/observe"
	"github.com/katl-dev/orchestrator/kindling/internal/control/publish"
)

// Met closes an issue the default branch already meets. The closing comment is
// found by its marker on a repeat.
func (c *Completer) Met(ctx context.Context, o observe.Observation) error {
	n := o.Issue.Number
	a := o.Ledger.Last()
	if err := c.Publisher.Closing(ctx, n, publish.MetClosingBody(a), nil, &ledger.Completion{Decision: a.Started}); err != nil {
		return err
	}
	return c.Publisher.CloseCompleted(ctx, n)
}
