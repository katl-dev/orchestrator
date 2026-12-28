package workitem

import (
	"testing"

	"github.com/katl-dev/orchestrator/controlplane"
)

func TestSettleLeaseKinds(t *testing.T) {
	for _, kind := range controlplane.LeaseKinds() {
		if kind == controlplane.KindSpread {
			// A pinned history read settles in the result transaction.
			continue
		}
		if settleKinds[kind] == nil {
			t.Errorf("no settlement for %s", kind)
		}
	}
}
