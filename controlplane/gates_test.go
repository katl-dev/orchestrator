package controlplane

import (
	"bytes"
	"path/filepath"
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/measures"
)

const gateTestTarget = leaseTestTarget + `
[gates.vm]
command = ["vm"]
requires = ["kvm"]
timeout = "5m"

[gates.ci]
checks = [{base = "*", name = "CI"}]
timeout = "10m"
`

// Reject treating a gate name as a SQL pattern, returning the shared
// checkpoint as evidence, or omitting items whose writes have settled.
func TestGateChecksOn(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	for _, row := range []struct{ id, phase string }{
		{"2/head/vm_test", "pending"},
		{"1/head/vm_test", ""},
		{"check/head/vm_test", ""},
		{"3/other-head/vm_test", ""},
		{"4/head/vmXtest", ""},
	} {
		if _, err := store.Write(t.Context(), Key{Kind: GateCheck, ID: row.id}, Change{
			Phase: row.phase, Data: []byte(`{}`), Cause: "track gate check publication",
		}); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := store.GateChecksOn(t.Context(), "head", "vm_test")
	want := []Key{{Kind: GateCheck, ID: "1/head/vm_test"}, {Kind: GateCheck, ID: "2/head/vm_test"}}
	if err != nil || !slices.Equal(keys, want) {
		t.Fatalf("gate checks = %v (%v), want %v", keys, err, want)
	}
}

func TestGateDemandResolvesAgainstCurrentConfiguration(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	leases := NewLeases(store, LeaseConfig{})
	job := Job{Grant: Grant{WorkItem: "1", StartHead: "head"}, Gate: "vm"}
	if err := leases.Want(job); err == nil {
		t.Fatal("accepted a gate before there was a configuration")
	}
	if err := store.RecordTarget([]byte(gateTestTarget), "original"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ci", "unknown"} {
		invalid := job
		invalid.Gate = name
		if err := leases.Want(invalid); err == nil {
			t.Errorf("accepted gate %q", name)
		}
	}
	for name, change := range map[string]func(*Job){
		"no head":  func(j *Job) { j.StartHead = "" },
		"role":     func(j *Job) { j.Role = "reviewer" },
		"profile":  func(j *Job) { j.Profile = "test/m/default" },
		"brief":    func(j *Job) { j.Brief = "review" },
		"branch":   func(j *Job) { j.WritesBranch, j.Branch = true, "wi-1" },
		"resolved": func(j *Job) { j.GateRun = &GateRun{Name: "vm"} },
	} {
		invalid := job
		change(&invalid)
		if err := leases.Want(invalid); err == nil {
			t.Errorf("accepted gate job with %s", name)
		}
	}

	wantJob(t, leases, job)
	// Labels and the definition must come from the configuration in force
	// at grant time, even when demand was posted under an earlier one.
	updated := bytes.ReplaceAll([]byte(gateTestTarget), []byte("kvm"), []byte("null"))
	if err := store.RecordTarget(updated, "updated"); err != nil {
		t.Fatal(err)
	}
	status := SyncReport{Labels: []string{"kvm"}, FreeSlots: map[string]int{"build": 1}}
	if reply := syncRunner(t, leases, "worker", status); len(reply.Granted) != 0 {
		t.Fatalf("a runner with the former labels got a gate: %+v", reply.Granted)
	}
	status.Labels = []string{"null"}
	status.BuildQueued = true
	if reply := syncRunner(t, leases, "worker", status); len(reply.Granted) != 0 {
		t.Fatalf("a runner with a build queue got a gate: %+v", reply.Granted)
	}
	status.BuildQueued = false
	grant := oneGrant(t, syncRunner(t, leases, "worker", status))
	if grant.RunGate == nil || grant.ConfigCommit != "updated" {
		t.Fatalf("grant = %+v", grant)
	}

	job.WorkItem = "2"
	wantJob(t, leases, job)
	if err := store.RecordTarget([]byte(leaseTestTarget), "removed"); err != nil {
		t.Fatal(err)
	}
	if reply := syncRunner(t, leases, "worker", status); len(reply.Granted) != 0 {
		t.Fatalf("leased a removed gate: %+v", reply.Granted)
	}
	if err := store.RecordTarget(updated, "restored"); err != nil {
		t.Fatal(err)
	}
	if reply := syncRunner(t, leases, "worker", status); len(reply.Granted) != 0 {
		t.Fatalf("kept a demand for a removed gate: %+v", reply.Granted)
	}
}

// An earlier store has no gate fields. Its attempts must survive opening
// and new gate results must fit in the existing data column.
func TestGateResultsOpenLegacyStore(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.db")
	store := openStore(t, path)
	legacy := []byte(`{"id":"old","work_item":"1","generation":1,"role":"reviewer","state":"settled","outcome":"done"}`)
	if _, err := store.db.ExecContext(t.Context(), `
		INSERT INTO attempts (id, revision, phase, data) VALUES ('old', 2, 'settled', ?)
	`, legacy); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	store = reopenStore(t, path, "o/r")
	if err := store.RecordTarget([]byte(gateTestTarget), "config"); err != nil {
		t.Fatal(err)
	}
	leases := NewLeases(store, LeaseConfig{})
	job := Job{Grant: Grant{WorkItem: "1", StartHead: "head"}, Gate: "vm"}
	status := SyncReport{Labels: []string{"kvm"}, FreeSlots: map[string]int{"build": 1}}
	wantJob(t, leases, job)
	expired := oneGrant(t, syncRunner(t, leases, "worker", status))
	if _, err := store.ExpireAttempt(t.Context(), expired.ID); err != nil {
		t.Fatal(err)
	}
	result := &AttemptResult{
		Outcome: measures.OutcomeDone,
		Gate: &GateResult{
			Status: "pass", Environment: "/nix/store/env",
			Report: []byte(`{"status":"pass","summary":"passed","failures":[],"omitted":0}`),
		},
	}
	status.Attempts = []AttemptReport{{ID: expired.ID, Generation: expired.Generation, Result: result}}
	wantJob(t, leases, job)
	grant := oneGrant(t, syncRunner(t, leases, "worker", status))
	status.Attempts = []AttemptReport{{ID: grant.ID, Generation: grant.Generation, Result: result}}
	syncRunner(t, leases, "worker", status)

	results, err := store.GateResults(t.Context(), "1")
	if err != nil || len(results) != 1 || results[0].AttemptID != grant.ID || results[0].Status != "pass" {
		t.Fatalf("gate results = %+v (%v)", results, err)
	}
	old := attemptSnapshot(t, store, "old")
	if old.Revision != 2 || !bytes.Equal(old.Data, legacy) {
		t.Fatalf("legacy row changed: %+v", old)
	}
	attempts, err := store.measureAttempts(t.Context())
	if err != nil || len(attempts) != 1 {
		t.Fatalf("model attempt measures = %+v (%v)", attempts, err)
	}
}

// A runner can satisfy the gate's labels while lacking a shell declared by
// the target. A match on any one configured system suffices.
func TestGateLeaseRequiresSupportedSystem(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	cfg := leaseTestTarget + `
[environment]
systems = ["aarch64-darwin", "x86_64-linux"]
[gates.vm]
command = ["vm"]
requires = ["kvm"]
timeout = "5m"
`
	if err := store.RecordTarget([]byte(cfg), "config"); err != nil {
		t.Fatal(err)
	}
	leases := NewLeases(store, LeaseConfig{})
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", StartHead: "head"}, Gate: "vm"})
	report := SyncReport{Labels: []string{"kvm"}, FreeSlots: map[string]int{"build": 1}}
	if reply := syncRunner(t, leases, "no-system", report); len(reply.Granted) != 0 {
		t.Fatal("granted a gate to a runner without a Nix system")
	}
	report.Labels = []string{"kvm", "system/aarch64-linux"}
	if reply := syncRunner(t, leases, "unsupported", report); len(reply.Granted) != 0 {
		t.Fatal("granted a gate to a runner on an unsupported Nix system")
	}
	report.Labels = []string{"kvm", "system/x86_64-linux"}
	oneGrant(t, syncRunner(t, leases, "supported", report))
}
