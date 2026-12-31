package runner

import (
	"fmt"
	"io"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/agent"
	apiv1 "github.com/katl-dev/orchestrator/api/v1"
)

// tokenHarness holds each unit in Decode until the test hands it a token, so a
// test frees agent slots one at a time.
type tokenHarness struct {
	agent.Harness
	release chan struct{}
}

func newTokenHarness(t *testing.T, harness agent.Harness) (*tokenHarness, func()) {
	t.Helper()
	h := &tokenHarness{Harness: harness, release: make(chan struct{})}
	closeAll := sync.OnceFunc(func() { close(h.release) })
	t.Cleanup(closeAll)
	return h, closeAll
}

func (h *tokenHarness) Decode(resume *agent.Session, stream io.Reader, emit func(agent.Event) error) error {
	<-h.release
	return h.Harness.Decode(resume, stream, emit)
}

// free ends one running unit.
func (h *tokenHarness) free(t *testing.T) {
	t.Helper()
	select {
	case h.release <- struct{}{}:
	case <-time.After(10 * time.Second):
		t.Fatal("no unit was waiting to end")
	}
}

func placedLease(id string, place int64, slots int32) *apiv1.Lease {
	lease := testLease(id, "")
	lease.WorkItem = id
	lease.WorkOrder = place
	lease.Slots = map[string]int32{"agent": slots}
	return lease
}

func orderRunner(t *testing.T, agentSlots int) (*Runner, *tokenHarness) {
	t.Helper()
	harness, closeAll := newTokenHarness(t, buildHarness(t))
	cfg := runnerConfig(t, &uploadClient{}, "a-token", harness)
	cfg.Slots["agent"] = agentSlots
	r := testRunner(t, cfg)
	t.Cleanup(func() {
		// Units still held end first, then the runner's watchers are waited for.
		closeAll()
		waitForAttempts(t, r)
	})
	return r, harness
}

// lease returns a granted lease at the repository's default commit.
func grantable(t *testing.T, id string, place int64, slots int32) *apiv1.Lease {
	t.Helper()
	lease := placedLease(id, place, slots)
	lease.StartHead = testRepo(t).main
	return lease
}

func (r *Runner) heldSlots(kind string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.held[kind]
}

func (r *Runner) allPrepared(ids ...string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, id := range ids {
		if a := r.attempts[id]; a == nil || a.prepared == nil {
			return false
		}
	}
	return true
}

func startedIDs(r *Runner) []string {
	var ids []string
	for _, name := range r.units.(*processUnits).startOrder() {
		ids = append(ids, name[len(unitPrefix):])
	}
	return ids
}

func waitStarts(t *testing.T, r *Runner, want ...string) {
	t.Helper()
	waitUntil(t, fmt.Sprintf("starts %v", want), func() bool { return len(startedIDs(r)) >= len(want) })
	if got := startedIDs(r); !slices.Equal(got, want) {
		t.Fatalf("units started in order %v, want %v", got, want)
	}
}

func TestWaitingAttemptsStartInWorkOrder(t *testing.T) {
	r, h := orderRunner(t, 1)
	// The arrival order is a, b, c, d; the places rank b, c, a and then d, which has none.
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{
		grantable(t, "a", 3, 1),
		grantable(t, "b", 1, 1),
		grantable(t, "c", 2, 1),
		grantable(t, "d", 0, 1),
	}})
	waitStarts(t, r, "b")
	waitUntil(t, "preparation", func() bool { return r.allPrepared("a", "c", "d") })

	h.free(t)
	waitStarts(t, r, "b", "c")
	h.free(t)
	waitStarts(t, r, "b", "c", "a")
	h.free(t)
	waitStarts(t, r, "b", "c", "a", "d")
}

func TestWaitingAttemptsOfOnePlaceStartInArrivalOrder(t *testing.T) {
	r, h := orderRunner(t, 1)
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{grantable(t, "held", 1, 1)}})
	waitStarts(t, r, "held")
	// p arrives before q, but its place ranks it after q, so the waiting list is
	// reordered to q, p before both are renewed to one place.
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{grantable(t, "p", 3, 1), grantable(t, "q", 2, 1)}})
	waitUntil(t, "preparation", func() bool { return r.allPrepared("p", "q") })
	receiveOnce(t, r, &apiv1.SyncResponse{Renewed: []*apiv1.Renewal{
		{AttemptId: "p", TimeLeftMillis: 60_000, WorkOrder: 4},
		{AttemptId: "q", TimeLeftMillis: 60_000, WorkOrder: 4},
	}})
	h.free(t)
	waitStarts(t, r, "held", "p")
	h.free(t)
	waitStarts(t, r, "held", "p", "q")
}

func TestRefreshedPlaceChangesNextGrant(t *testing.T) {
	r, h := orderRunner(t, 1)
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{grantable(t, "held", 1, 1)}})
	waitStarts(t, r, "held")
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{grantable(t, "a", 2, 1), grantable(t, "b", 3, 1)}})
	waitUntil(t, "preparation", func() bool { return r.allPrepared("a", "b") })

	receiveOnce(t, r, &apiv1.SyncResponse{Renewed: []*apiv1.Renewal{
		{AttemptId: "b", TimeLeftMillis: 60_000, WorkOrder: 1},
		{AttemptId: "a", TimeLeftMillis: 60_000, WorkOrder: 5},
	}})
	h.free(t)
	waitStarts(t, r, "held", "b")
	h.free(t)
	waitStarts(t, r, "held", "b", "a")
}

func TestWaitingStepIsNotPassedOverBySmallerStep(t *testing.T) {
	r, h := orderRunner(t, 2)
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{grantable(t, "x1", 1, 1), grantable(t, "x2", 2, 1)}})
	waitUntil(t, "both setup starts", func() bool { return len(startedIDs(r)) == 2 })
	if r.heldSlots("agent") != 2 {
		t.Fatalf("agent slots held = %d, want 2", r.heldSlots("agent"))
	}
	// big ranks above small but needs both slots.
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{grantable(t, "small", 9, 1), grantable(t, "big", 8, 2)}})
	waitUntil(t, "preparation", func() bool { return r.allPrepared("small", "big") })

	h.free(t)
	waitUntil(t, "one slot to free", func() bool { return r.heldSlots("agent") == 1 })
	if got := startedIDs(r); len(got) != 2 {
		t.Fatalf("a lower-ranked step took the slot a higher-ranked one needs: started %v", got)
	}
	h.free(t)
	waitUntil(t, "big to start", func() bool { return len(startedIDs(r)) >= 3 })
	if got := startedIDs(r); got[2] != "big" {
		t.Fatalf("started %v, want big third", got)
	}
	h.free(t)
	waitStarts(t, r, startedIDs(r)[0], startedIDs(r)[1], "big", "small")
}

func TestZeroSlotEntriesNeitherClaimNorWait(t *testing.T) {
	harness, closeAll := newTokenHarness(t, buildHarness(t))
	cfg := runnerConfig(t, &uploadClient{}, "a-token", harness)
	cfg.Slots["agent"], cfg.Slots["vm"] = 2, 1
	r := testRunner(t, cfg)
	t.Cleanup(func() {
		closeAll()
		waitForAttempts(t, r)
	})
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{grantable(t, "x1", 1, 1), grantable(t, "x2", 2, 1)}})
	waitUntil(t, "both setup starts", func() bool { return len(startedIDs(r)) == 2 })

	// big waits for both agent slots and lists vm at zero; vmonly lists agent at
	// zero. Neither needs the other's kind, so vmonly starts while big waits.
	big := grantable(t, "big", 8, 2)
	big.Slots["vm"] = 0
	vmonly := grantable(t, "vmonly", 9, 0)
	vmonly.Slots = map[string]int32{"agent": 0, "vm": 1}
	receiveOnce(t, r, &apiv1.SyncResponse{Granted: []*apiv1.Lease{big, vmonly}})
	waitStarts(t, r, "x1", "x2", "vmonly")
}
