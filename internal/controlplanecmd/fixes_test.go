package controlplanecmd

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// Reject records that could falsely establish inclusion or leave the diagnosis
// associated with more than one correction, through the service config path.
func TestReadConfigInstalledFixes(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	first := `{"link":"https://example.org/first","description":"Corrected dispatch","control_plane":["` + digest + `"],"runner":[],"diagnoses":["diagnosis-1"],"expected_by":"2030-01-02T03:04:05Z"}`
	second := `{"link":"https://example.org/second","description":"Runner correction","runner":["` + digest + `"]}`
	cfg, err := ReadConfig(nil, env(map[string]string{"SETER_REPOSITORY": "o/r", "SETER_FIXES": "[" + first + "," + second + "]"}), "")
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Fixes) != 2 {
		t.Fatalf("fixes = %+v", cfg.Fixes)
	}
	fix := cfg.Fixes[0]
	if fix.Link != "https://example.org/first" || fix.Description != "Corrected dispatch" ||
		!slices.Equal(fix.ControlPlane, []string{digest}) || fix.Runner == nil || len(fix.Runner) != 0 ||
		!slices.Equal(fix.Diagnoses, []string{"diagnosis-1"}) || fix.ExpectedBy == nil ||
		!fix.ExpectedBy.Equal(time.Date(2030, 1, 2, 3, 4, 5, 0, time.UTC)) ||
		cfg.Fixes[1].ControlPlane != nil || cfg.Fixes[1].ExpectedBy != nil {
		t.Fatalf("fixes = %+v", cfg.Fixes)
	}
	for _, raw := range []string{
		"",
		"null",
		"{}",
		"[null]",
		"[" + first + "] []",
		"[" + first + "," + first + "]",
		"[" + first + "," + strings.Replace(second, `"runner":`, `"diagnoses":["diagnosis-1"],"runner":`, 1) + "]",
		"[" + strings.Replace(first, digest, strings.ToUpper(digest), 1) + "]",
		"[" + strings.Replace(first, digest, strings.Repeat("a", 64), 1) + "]",
		"[" + strings.Replace(first, digest, "unknown", 1) + "]",
		"[" + strings.Replace(first, digest, "sha256:"+strings.Repeat("g", 64), 1) + "]",
		"[" + strings.Replace(first, `"runner":[]`, `"runner":null`, 1) + "]",
		"[" + strings.Replace(first, `"runner":[]`, `"runner":[],"runner":[]`, 1) + "]",
		"[" + strings.Replace(first, `"runner":[]`, `"runners":[]`, 1) + "]",
		"[" + strings.Replace(first, "https://", "http://", 1) + "]",
		"[" + strings.Replace(first, "2030-01-02T03:04:05Z", "tomorrow", 1) + "]",
		`[{"link":"https://example.org/fix","description":"Correction"}]`,
		`[{"link":"https://example.org/fix","description":" ","runner":[]}]`,
	} {
		if _, err := ReadConfig(nil, env(map[string]string{"SETER_REPOSITORY": "o/r", "SETER_FIXES": raw}), ""); err == nil || !strings.Contains(err.Error(), "SETER_FIXES") {
			t.Errorf("SETER_FIXES %q: expected configuration error, got %v", raw, err)
		}
	}
}
