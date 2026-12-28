package spreadread

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/target"
)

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
