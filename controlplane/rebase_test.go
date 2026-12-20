package controlplane

import (
	"testing"

	"github.com/katl-dev/orchestrator/measures"
)

// A rebase lease needs build capacity and a supported system, and it cannot
// be submitted as a mixed model job. Its attempt stays out of model measures.
func TestRebaseLeaseAdmissionAndMeasures(t *testing.T) {
	leases, _ := testLeases(t)
	config := leaseTestTarget + "\n[environment]\nsystems = [\"x86_64-linux\"]\n"
	if err := leases.store.RecordTarget([]byte(config), "config"); err != nil {
		t.Fatal(err)
	}
	job := Job{Grant: Grant{WorkItem: "1", Branch: "wi-1", StartHead: "head", Inputs: LeaseInputs{RebaseInputs{Onto: "onto"}}}}
	for name, change := range map[string]func(*Job){
		"missing head":   func(j *Job) { j.StartHead = "" },
		"missing onto":   func(j *Job) { j.Inputs = LeaseInputs{RebaseInputs{}} },
		"missing branch": func(j *Job) { j.Branch = "" },
		"role":           func(j *Job) { j.Role = "reviewer" },
		"profile":        func(j *Job) { j.Profile = "test/m/default" },
		"brief":          func(j *Job) { j.Brief = "review" },
		"gate":           func(j *Job) { j.Inputs = LeaseInputs{GateWant{Name: "vm"}} },
		"files":          func(j *Job) { j.Files = map[string][]byte{"input": nil} },
		"slots":          func(j *Job) { j.Slots = map[string]int{"build": 1} },
		"initial head":   func(j *Job) { j.InitialBranchHead = &j.StartHead },
		"context":        func(j *Job) { j.ResultContext = &ResultContext{} },
	} {
		invalid := job
		change(&invalid)
		if err := leases.Want(invalid); err == nil {
			t.Errorf("accepted rebase job with %s", name)
		}
	}
	wantJob(t, leases, job)
	for _, report := range []SyncReport{
		{Labels: []string{"system/x86_64-linux"}},
		{FreeSlots: map[string]int{"build": 1}, Labels: []string{"system/aarch64-linux"}},
		{FreeSlots: map[string]int{"build": 1}, Labels: []string{"system/x86_64-linux"}, BuildQueued: true},
	} {
		if got := syncRunner(t, leases, "worker", report).Granted; len(got) != 0 {
			t.Fatalf("runner admitted despite incompatible capacity: %+v", report)
		}
	}
	granted := oneGrant(t, syncRunner(t, leases, "worker", SyncReport{
		FreeSlots: map[string]int{"build": 1}, Labels: []string{"system/x86_64-linux"},
	}))
	record, err := leases.store.Attempt(t.Context(), granted.ID)
	rebase, _ := record.Rebase()
	want, _ := job.Rebase()
	if err != nil || record.Role != RebaseRole || !record.WritesBranch || rebase.Onto != want.Onto {
		t.Fatalf("rebase grant = %+v (%v)", record, err)
	}
	result := AttemptResult{Outcome: measures.OutcomeDone, Rebase: &RebaseResult{Status: "checks", Report: "failed"}}
	if _, apply, err := leases.store.EndAttempt(t.Context(), granted.ID, result); err != nil || !apply {
		t.Fatalf("result was not admitted: %t (%v)", apply, err)
	}
	if got, err := leases.store.measureAttempts(t.Context()); err != nil || len(got) != 0 {
		t.Fatalf("rebase entered model measures: %+v (%v)", got, err)
	}
}
