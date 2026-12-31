package jobs_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/katl-dev/orchestrator/kindling/internal/control/issue"
	"github.com/katl-dev/orchestrator/kindling/internal/control/jobs"
	"github.com/katl-dev/orchestrator/kindling/internal/control/ledger"
)

// Reject charging a stop, a switch or the spend cap as a failure of the work.
func TestDisposition(t *testing.T) {
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	drained, drain := jobs.WorkContext(context.Background())
	drain()
	broke := errors.New("broke")
	for _, tc := range []struct {
		name            string
		ctx             context.Context
		err             error
		outcome, detail string
	}{
		{"failure", context.Background(), broke, ledger.OutcomeFailed, "broke"},
		{"failure after stop", stopped, broke, ledger.OutcomeStopped, "operator stopped kindling"},
		{"drained", drained, fmt.Errorf("x: %w", context.Canceled), ledger.OutcomeStopped, issue.DrainStopDetail},
		{"spend cap", context.Background(), fmt.Errorf("x: %w", jobs.ErrSpendCap), ledger.OutcomeStopped, jobs.ErrSpendCap.Error()},
		{"unfinished checkpoints", context.Background(), nil, ledger.OutcomeStopped, issue.DrainStopDetail},
		{"done during stop", stopped, nil, ledger.OutcomeStopped, "operator stopped kindling"},
	} {
		if outcome, detail := jobs.Disposition(tc.ctx, tc.err); outcome != tc.outcome || detail != tc.detail {
			t.Errorf("%s: got %q %q, want %q %q", tc.name, outcome, detail, tc.outcome, tc.detail)
		}
	}
}
