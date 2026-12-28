package runner

import (
	"fmt"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
	"github.com/katl-dev/orchestrator/internal/apitransport"
	"github.com/katl-dev/orchestrator/measures"
)

func TestLeaseKindsAreComplete(t *testing.T) {
	for _, name := range []string{apitransport.KindRole, apitransport.KindGate, apitransport.KindRebase, apitransport.KindSpread} {
		if _, ok := leaseKinds[name]; !ok {
			t.Errorf("kind %q has no definition", name)
		}
	}
	for name, kind := range leaseKinds {
		if kind.prepare == nil || kind.finish == nil || kind.prepareSlots == nil {
			t.Errorf("kind %q lacks preparation, finish or slots", name)
		}
	}
}

func TestUnknownLeaseKindFailsWithoutLaunchingRole(t *testing.T) {
	// Reject both defaulting to a role and waiting for its slots indefinitely.
	for _, name := range []string{"", "journey"} {
		t.Run(fmt.Sprintf("%q", name), func(t *testing.T) {
			var specs []agent.Spec
			client := &uploadClient{}
			cfg := runnerConfig(t, client, "a-token", specHarness{buildHarness(t), &specs})
			delete(cfg.Slots, "build")
			r := testRunner(t, cfg)
			lease := testLease("attempt", testRepo(t).main)
			lease.Kind = name
			lease.Brief = "Review this change."
			receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{lease}})
			waitForAttempts(t, r)
			uploadOnce(t, r)
			result := onlyReport(t, r).GetResult()
			if result.GetOutcome() != string(measures.OutcomeFailed) || result.GetKind() != name {
				t.Fatalf("result = %v, want failed result of kind %q", result, name)
			}
			if want := fmt.Sprintf("unknown lease kind %q", name); !strings.Contains(string(client.logs), want) {
				t.Errorf("uploaded log = %q, want %q", client.logs, want)
			}
			if len(specs) != 0 || r.units.(*processUnits).startCount(unitPrefix+lease.GetAttemptId()) != 0 {
				t.Fatal("unknown kind prepared or launched a role")
			}
		})
	}
}
