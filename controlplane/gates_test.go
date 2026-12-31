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
	for _, row := range []struct {
		key   Key
		phase string
	}{
		{GateCheckKey(IssueKey(2), "head", "vm_test"), "pending"},
		{GateCheckKey(IssueKey(1), "head", "vm_test"), ""},
		{GatePublicationKey("head", "vm_test"), ""},
		{GateCheckKey(IssueKey(3), "other-head", "vm_test"), ""},
		{GateCheckKey(IssueKey(4), "head", "vmXtest"), ""},
	} {
		if _, err := store.Write(t.Context(), row.key, Change{
			Phase: row.phase,
			Data:  []byte(`{}`),
			Cause: "track gate check publication",
		}); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := store.GateChecksOn(t.Context(), "head", "vm_test")
	want := []Key{GateCheckKey(IssueKey(1), "head", "vm_test"), GateCheckKey(IssueKey(2), "head", "vm_test")}
	if err != nil || !slices.Equal(keys, want) {
		t.Fatalf("gate checks = %v (%v), want %v", keys, err, want)
	}
}

// Reject changes to persisted IDs, splitting on the last slash, and treating
// publication, malformed, or other resource keys as per-item gate checks.
func TestGateCheckKeyRoundTrip(t *testing.T) {
	item := IssueKey(1)
	key := GateCheckKey(item, "h", "a/b")
	if want := (Key{Kind: GateCheck, ID: "1/h/a/b"}); key != want {
		t.Fatalf("gate check key = %v, want %v", key, want)
	}
	if got, head, name, ok := SplitGateCheckKey(key); !ok || got != item || head != "h" || name != "a/b" {
		t.Fatalf("split %v = %v, %q, %q, %t", key, got, head, name, ok)
	}
	publication := GatePublicationKey("h", "n")
	if want := (Key{Kind: GateCheck, ID: "check/h/n"}); publication != want {
		t.Fatalf("publication key = %v, want %v", publication, want)
	}
	for _, invalid := range []Key{
		publication,
		{Kind: WorkItem, ID: key.ID},
		{Kind: GateCheck, ID: "1/h"},
		{Kind: GateCheck, ID: "1"},
	} {
		if _, _, _, ok := SplitGateCheckKey(invalid); ok {
			t.Errorf("parsed invalid per-item key %v", invalid)
		}
	}
}

// Reject prefixes that miss the constructed key or include another item's
// keys, and queries that include settled checks.
func TestActiveGateChecks(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	item := IssueKey(1)
	active := GateCheckKey(item, "head", "vm")
	for _, row := range []struct {
		key   Key
		phase string
	}{
		{active, "pending"},
		{GateCheckKey(IssueKey(10), "head", "vm"), "pending"},
		{GateCheckKey(item, "other-head", "vm"), ""},
	} {
		if _, err := store.Write(t.Context(), row.key, Change{
			Phase: row.phase,
			Data:  []byte(`{}`),
			Cause: "track gate check publication",
		}); err != nil {
			t.Fatal(err)
		}
	}
	keys, err := store.ActiveGateChecks(t.Context(), item)
	if err != nil || !slices.Equal(keys, []Key{active}) {
		t.Fatalf("active gate checks = %v (%v), want %v", keys, err, active)
	}
	if got, head, name, ok := SplitGateCheckKey(keys[0]); !ok || got != item || head != "head" || name != "vm" {
		t.Fatalf("split %v = %v, %q, %q, %t", keys[0], got, head, name, ok)
	}
}

func TestGateDemandResolvesAgainstCurrentConfiguration(t *testing.T) {
	store := openStore(t, filepath.Join(t.TempDir(), "store.db"))
	leases := NewLeases(store, LeaseConfig{})
	job := Job{Grant: Grant{WorkItem: "1", StartHead: "head", Inputs: LeaseInputs{GateWant{Name: "vm"}}}}
	if err := leases.Want(job); err == nil {
		t.Fatal("accepted a gate before there was a configuration")
	}
	if err := store.RecordTarget([]byte(gateTestTarget), "original"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"ci", "unknown"} {
		invalid := job
		invalid.Inputs = LeaseInputs{GateWant{Name: name}}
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
		"resolved": func(j *Job) { j.Inputs = LeaseInputs{&GateRun{Name: "vm"}} },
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
	if grant.Kind() != KindGate || grant.ConfigCommit != "updated" {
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
	job := Job{Grant: Grant{WorkItem: "1", StartHead: "head", Inputs: LeaseInputs{GateWant{Name: "vm"}}}}
	status := SyncReport{Labels: []string{"kvm"}, FreeSlots: map[string]int{"build": 1}}
	wantJob(t, leases, job)
	expired := oneGrant(t, syncRunner(t, leases, "worker", status))
	if _, err := store.ExpireAttempt(t.Context(), expired.ID); err != nil {
		t.Fatal(err)
	}
	result := &AttemptResult{
		Outcome: measures.OutcomeDone,
		Gate: &GateResult{
			Status:      "pass",
			Environment: "/nix/store/env",
			Report:      []byte(`{"status":"pass","summary":"passed","failures":[],"omitted":0}`),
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
	wantJob(t, leases, Job{Grant: Grant{WorkItem: "1", StartHead: "head", Inputs: LeaseInputs{GateWant{Name: "vm"}}}})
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
