package workitem

import (
	"testing"

	"github.com/katl-dev/orchestrator/controlplane"
)

func TestSettleLeaseKinds(t *testing.T) {
	for _, kind := range controlplane.LeaseKinds() {
		if settleKinds[kind] == nil {
			t.Errorf("no settlement for %s", kind)
		}
	}
}
