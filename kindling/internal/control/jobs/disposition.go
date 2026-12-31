package jobs

import (
	"context"
	"errors"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Disposition is the outcome and detail under which the loop settles the
// attempts a job left running, given the error it ended with. A job that ended
// without error on a live context left them because it resumed other work and
// did not finish them.
func Disposition(ctx context.Context, err error) (outcome, detail string) {
	outcome, detail = ledger.OutcomeStopped, "operator stopped kindling"
	switch {
	case Draining(ctx):
		detail = issue.DrainStopDetail
	case err != nil && !Stopping(ctx, err):
		outcome, detail = ledger.OutcomeFailed, err.Error()
	case errors.Is(err, ErrSpendCap):
		detail = ErrSpendCap.Error()
	case errors.Is(err, ErrGrantObservation):
		detail = err.Error()
	}
	if err == nil && ctx.Err() == nil {
		detail = issue.DrainStopDetail
	}
	return outcome, detail
}
