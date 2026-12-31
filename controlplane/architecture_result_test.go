package controlplane

import (
	"path/filepath"
	"testing"

	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/roles/rolestest"
)

// A successful report can bypass the runner's validator. Replay must
// validate against the original grant after the control plane restarts.
func TestArchitectureReportUsesPersistedGrant(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	store := openStore(t, path)
	leases := NewLeases(store, LeaseConfig{})
	context := &roles.ArchitectureContext{Candidates: []roles.SpreadEvidence{{
		ID:      "choice",
		Sites:   map[string]string{"1": "a.go", "2": "b.go"},
		Matches: map[int]bool{17: true},
	}}}
	job := Job{
		Grant:         Grant{WorkItem: "1", Role: roles.ArchitectureRole, StartHead: "pinned"},
		ResultContext: &ResultContext{Architecture: context, RequiredSection: "Acceptance"},
	}
	if err := leases.Want(job); err != nil {
		t.Fatal(err)
	}
	context.Candidates[0].Matches[18] = true
	grant := leases.demand[job.demandKey()].Grant
	a := grantAttempt(t, store, grant)
	grant.WorkItem = "2"
	b := grantAttempt(t, store, grant)
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = reopenStore(t, path, "o/r")
	for _, tc := range []struct {
		id      string
		match   int
		outcome measures.Outcome
	}{
		{a.ID, 17, measures.OutcomeDone},
		{b.ID, 18, measures.OutcomeFailed},
	} {
		answer := roles.SpreadAnswer{
			Candidates: []roles.SpreadCitation{{Candidate: "choice", Evidence: []string{"1", "2"}}},
			Decision:   "issue",
			Reason:     "Two callers agree.",
			Obligation: "Choose the default.",
			NextEdit:   "Change the default in one place.",
			Cost:       "No new dependency.",
			CoveredBy:  &tc.match,
		}
		result := AttemptResult{
			Outcome: measures.OutcomeDone,
			Body: []byte(rolestest.Architecture(map[string]any{
				"spread_answers": []roles.SpreadAnswer{answer},
			})),
		}
		for range 2 {
			record, _, err := store.EndAttempt(t.Context(), tc.id, result)
			if err != nil || record.Outcome != tc.outcome || record.Ended.IsZero() {
				t.Fatalf("report for #%d gave %s, %v, want %s", tc.match, record.Outcome, err, tc.outcome)
			}
		}
	}
}
