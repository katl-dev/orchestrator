package apiserver

import (
	"testing"

	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/target"
)

func TestEncodeJourneySetup(t *testing.T) {
	lease := controlplane.LeaseGrant{}
	if got := encodeLease(lease).GetJourneySetup(); got != nil {
		t.Fatalf("unset setup encoded as %v", got)
	}
	lease.JourneySetup = &target.UpSetup{Nodes: 3, Config: "one control plane"}
	if got := encodeLease(lease).GetJourneySetup(); got.GetNodes() != 3 || got.GetConfig() != lease.JourneySetup.Config {
		t.Fatalf("encoded setup = %v", got)
	}
}
