package controlplane

import (
	"encoding/json"
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/measures"
	"github.com/katl-dev/orchestrator/target"
)

// Reject a kind added without its complete lifecycle.
func TestLeaseKindDefinitions(t *testing.T) {
	kinds := LeaseKinds()
	if !slices.Equal(kinds, []LeaseKind{KindGate, KindRebase, KindRole, KindSpread}) {
		t.Fatalf("lease kinds = %v", kinds)
	}
	for _, kind := range kinds {
		def := leaseKinds[kind]
		if def.want == nil || def.validate == nil || def.resolve == nil || def.lease == nil ||
			def.accept == nil || def.decode == nil {
			t.Errorf("incomplete definition for %s", kind)
		}
	}
}

// Reject defaulting legacy rows to role, deciding rebase from onto alone,
// and encoding the inputs at the expense of the enclosing record's fields.
func TestLegacyLeaseInputs(t *testing.T) {
	leases, _ := testLeases(t)
	store := leases.store
	for _, tt := range []struct {
		id     string
		fields string
		kind   LeaseKind
		inputs KindInputs
	}{
		{
			"gate",
			`"gate_run":{"name":"vm","config_commit":"config","base":"base","definition":{"Command":["vm"]}}`,
			KindGate,
			&GateRun{Name: "vm", ConfigCommit: "config", Base: "base", Definition: target.Gate{Command: []string{"vm"}}},
		},
		{"rebase", `"role":"rebase","onto":"onto","writes_branch":true,"branch":"wi-rebase"`, KindRebase, RebaseInputs{Onto: "onto"}},
		{"role", `"role":"author"`, KindRole, RoleInputs{}},
		{"stray-onto", `"role":"author","onto":"onto"`, KindRole, RoleInputs{}},
	} {
		t.Run(tt.id, func(t *testing.T) {
			data := `{"id":"` + tt.id + `","runner":"worker","work_item":"` + tt.id + `","generation":7,"state":"open","grace":86400000000000,"granted":"` +
				leases.cfg.Now().UTC().Format(time.RFC3339Nano) + `",` + tt.fields + `}`
			if _, err := store.db.ExecContext(t.Context(), "INSERT INTO attempts (id, revision, phase, data) VALUES (?, 1, 'open', ?)", tt.id, data); err != nil {
				t.Fatal(err)
			}
			check := func(state measures.State) AttemptRecord {
				t.Helper()
				attempt, err := store.Attempt(t.Context(), tt.id)
				if err != nil || attempt.ID != tt.id || attempt.Generation != 7 || attempt.State != state ||
					attempt.Kind() != tt.kind || !reflect.DeepEqual(attempt.Inputs.KindInputs, tt.inputs) {
					t.Fatalf("attempt = %+v (%v), want %s with %+v in %s", attempt, err, tt.kind, tt.inputs, state)
				}
				return attempt
			}
			check(measures.StateOpen)
			result := AttemptResult{Outcome: measures.OutcomeDone, Gate: &GateResult{Status: "pass"}, Rebase: &RebaseResult{Status: "checks"}}
			if err := leases.RecordResult(t.Context(), "worker", tt.id, 7, result); err != nil {
				t.Fatal(err)
			}
			ended := check(measures.StateEnded)
			if (ended.GateResult != nil) != (tt.kind == KindGate) || (ended.RebaseResult != nil) != (tt.kind == KindRebase) {
				t.Fatalf("result accepted by wrong kind: %+v", ended)
			}
			var saved map[string]json.RawMessage
			if err := json.Unmarshal(attemptSnapshot(t, store, tt.id).Data, &saved); err != nil {
				t.Fatal(err)
			}
			if saved["inputs"] == nil || saved["gate_run"] != nil || saved["onto"] != nil {
				t.Fatalf("record did not use the new input layout: %v", saved)
			}
		})
	}
}

func TestUnknownLeaseKind(t *testing.T) {
	if _, err := decodeAttempt([]byte(`{"inputs":{"kind":"unknown","value":{}}}`)); err == nil {
		t.Fatal("accepted an unknown kind")
	}
}
