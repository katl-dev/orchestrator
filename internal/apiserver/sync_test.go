package apiserver

import (
	"strings"
	"testing"

	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/controlplane"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"google.golang.org/protobuf/proto"
)

// Counting only the brief or omitting a reserve admits a lease without room
// for the rest of the reply.
func TestLeaseFits(t *testing.T) {
	lease := controlplane.LeaseGrant{
		Role: "triager", Profile: "fixture/triage/high", Slots: map[string]int{"agent": 1},
		StartHead: strings.Repeat("a", 40), Brief: strings.Repeat("x", apitransport.MaxMessageSize),
	}
	const limit = apitransport.MaxMessageSize - (4 << 10) - (64 << 10)
	size := func() int {
		return proto.Size(&apiv1.SyncResponse{Granted: []*apiv1.Lease{encodeLease(lease)}})
	}
	atLimit := len(lease.Brief) - (size() - limit)
	for _, delta := range []int{-1, 0, 1} {
		lease.Brief = strings.Repeat("x", atLimit+delta)
		if size() != limit+delta {
			t.Fatalf("test response size = %d, want %d", size(), limit+delta)
		}
		if got, want := LeaseFits(lease), delta <= 0; got != want {
			t.Errorf("LeaseFits at %d bytes = %t, want %t", size(), got, want)
		}
	}
}
