package main

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/katl-dev/orchestrator/kindling/internal/control"
)

// The job type is unexported, so the snapshot is built the way main receives it.
func TestPrintStatus(t *testing.T) {
	now := time.Now()
	var st control.Status
	err := json.Unmarshal([]byte(`{"repo":"o/r","slots":3,"slots_used":1,"issues":[
		{"number":7,"title":"running one","action":"implement","reason":"no pull request","spend":1.5,"job":{
			"kind":"implement","started":"`+now.Add(-5*time.Minute).Format(time.RFC3339Nano)+`",
			"role":"implementer","profile":"c/opus/high"},
			"last":"reviewer changes: missing a test","last_at":"`+now.Add(-90*time.Second).Format(time.RFC3339Nano)+`"},
		{"number":9,"title":"blocked one","action":"wait","reason":"blocked by #7"}]}`), &st)
	if err != nil {
		t.Fatal(err)
	}

	var def bytes.Buffer
	if err := printStatus(&def, st, false, now); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"1 of 3 slots in use", "#7", "implementer (c/opus/high)", "$1.50", "reviewer changes: missing a test (2m0s ago)", "https://github.com/o/r/issues/7"} {
		if !strings.Contains(def.String(), want) {
			t.Errorf("default output lacks %q:\n%s", want, def.String())
		}
	}
	if strings.Contains(def.String(), "#9") {
		t.Errorf("default output lists an issue with no job:\n%s", def.String())
	}

	var full bytes.Buffer
	if err := printStatus(&full, st, true, now); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(full.String(), "blocked by #7") {
		t.Errorf("verbose output lacks the idle issue:\n%s", full.String())
	}
}
