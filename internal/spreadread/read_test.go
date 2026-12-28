package spreadread

import (
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
	"github.com/katl-dev/orchestrator/target"
)

// Reject checked sites outside window evidence or under ambiguous commit IDs.
func TestWindowDecisionRequest(t *testing.T) {
	end := strings.Repeat("a", 40)
	read := Request{
		Mode: Window, End: end, ConfigCommit: strings.Repeat("b", 40),
		Settings: spread.Defaults(), Paths: target.SpreadPaths{Code: []string{"**"}},
		Keys: []spread.Key{{Measure: spread.Hot, Path: "a.go"}}, Evidence: true,
		Decisions: map[string][]spread.CheckedDecision{end: {{
			Decision: "Use the same timeout",
			Sites: []spread.CheckedSite{{
				DecisionSite: roles.DecisionSite{Path: "a.go", Line: 1},
				Digest:       strings.Repeat("c", 64),
			}},
		}}},
	}
	data, err := read.Encode()
	if err != nil {
		t.Fatal(err)
	}
	if got, err := Decode(data); err != nil || !reflect.DeepEqual(got, read) {
		t.Fatalf("decoded request = %+v, want %+v: %v", got, read, err)
	}
	for _, tt := range []struct {
		name   string
		change func(*Request)
	}{
		{"without evidence", func(r *Request) { r.Evidence = false }},
		{"head read", func(r *Request) {
			r.Mode, r.Base, r.Keys, r.Evidence = Head, r.ConfigCommit, nil, false
		}},
		{"abbreviated commit", func(r *Request) {
			r.Decisions = map[string][]spread.CheckedDecision{end[:12]: read.Decisions[end]}
		}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			request := read
			tt.change(&request)
			if err := request.Validate(); err == nil {
				t.Fatal("accepted invalid decision request")
			}
		})
	}
}

// Reject treating a first page, a page from different settings, or a
// same-length corrupt page as the complete measurement.
func TestSpreadPagesRequireCompletePinnedResult(t *testing.T) {
	read := Request{
		Mode: Window, End: strings.Repeat("a", 40), ConfigCommit: strings.Repeat("b", 40),
		Settings: spread.Defaults(), Paths: target.SpreadPaths{Code: []string{"**"}},
	}
	value := strings.Repeat("a", PageBytes*2)
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	first := read.Result(data)
	read.Page = 1
	second := read.Result(data)
	read.Page = 2
	last := read.Result(data)
	if first.ID == second.ID || second.ID == last.ID || first.Digest != last.Digest || len(last.Data) != 2 {
		t.Fatal("pages do not have independent bounded identities")
	}
	var got string
	if err := Assemble(read, []Report{first, second, last}, &got); err != nil || got != value {
		t.Fatalf("assemble complete read: %v", err)
	}
	if err := Assemble(read, []Report{first, second}, &got); err == nil {
		t.Fatal("accepted a missing page")
	}
	read.Settings.Stride++
	other := read.Result(data)
	read.Settings.Stride--
	if err := Assemble(read, []Report{first, second, other}, &got); err == nil {
		t.Fatal("combined pages from different configuration snapshots")
	}
	last.Data[0] = 'b'
	if err := Assemble(read, []Report{first, second, last}, &got); err == nil {
		t.Fatal("accepted a corrupted page")
	}
}
