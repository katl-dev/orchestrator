package controlplane

import (
	"slices"
	"testing"

	"github.com/katl-dev/orchestrator/machine"
)

// Reject trusting the declared digest or runner and rewriting newer records.
func TestSyncAcknowledgesOnlyValidMachineRecords(t *testing.T) {
	leases, _ := testLeases(t)
	valid := []byte(`{"runner":"a","kernel":"6.12","future_field":["tools"]}`)
	digest := machine.Digest(valid)
	other := (machine.Record{Runner: "b", Kernel: "6.13"}).Encode()
	malformed := []byte(`{"runner":"a"`)
	wrongDigest := machine.Digest((machine.Record{Runner: "a", Kernel: "6.14"}).Encode())
	report := SyncReport{MachineRecords: []MachineReport{
		{Digest: wrongDigest, Record: valid},
		{Digest: machine.Digest(other), Record: other},
		{Digest: machine.Digest(malformed), Record: malformed},
		{Digest: digest, Record: valid},
	}}
	answer := syncRunner(t, leases, "a", report)
	if !slices.Equal(answer.MachineRecordsAcknowledged, []string{digest}) {
		t.Fatalf("acknowledged %v, want only %s", answer.MachineRecordsAcknowledged, digest)
	}
	for _, rejected := range report.MachineRecords[:3] {
		if _, found, err := leases.store.MachineRecord(t.Context(), rejected.Digest); found || err != nil {
			t.Fatalf("invalid record %s found = %t (error %v)", rejected.Digest, found, err)
		}
	}

	repeat := SyncReport{MachineRecords: []MachineReport{
		{Digest: digest, Record: other},
		{Digest: digest, Record: valid},
	}}
	answer = syncRunner(t, leases, "a", repeat)
	if !slices.Equal(answer.MachineRecordsAcknowledged, []string{digest}) {
		t.Fatalf("acknowledged %v after retry, want only the valid repeat of %s", answer.MachineRecordsAcknowledged, digest)
	}
	var raw string
	if err := leases.store.db.QueryRowContext(t.Context(), "SELECT record FROM machine_records WHERE digest = ?", digest).Scan(&raw); err != nil || raw != string(valid) {
		t.Fatalf("stored bytes = %q (error %v), want %s", raw, err, valid)
	}
}
