package issue

import (
	"encoding/json"
	"testing"
)

// Rejects a json:"defect" tag on draft, through which a designer could file
// top-priority work.
func TestDesignerDraftCannotCarryADefect(t *testing.T) {
	var d Draft
	if err := json.Unmarshal([]byte(`{"key":"a","title":"A","kind":"task","defect":"fails_check"}`), &d); err != nil {
		t.Fatal(err)
	}
	if d.Defect != "" {
		t.Errorf("Defect = %q", d.Defect)
	}
}
