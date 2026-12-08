package issues

import (
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"
)

// A raw key would end the comment early. A decoder that ignores the marker
// identity or version could recover the wrong write.
func TestMarker(t *testing.T) {
	const key = "a --> b"
	const footer = "<!-- seter:decision eyJ2ZXJzaW9uIjoxLCJrZXkiOiJhIC0tPiBiIn0= -->"
	got := Marker("seter", "decision", key)
	payload, hasPrefix := strings.CutPrefix(got, "<!-- seter:decision ")
	payload, hasSuffix := strings.CutSuffix(payload, " -->")
	if !hasPrefix || !hasSuffix {
		t.Fatalf("marker has the wrong envelope: %q", got)
	}
	data, err := base64.StdEncoding.Strict().DecodeString(payload)
	if err != nil {
		t.Fatalf("marker payload is not standard base64: %v", err)
	}
	var decoded struct {
		Version int    `json:"version"`
		Key     string `json:"key"`
	}
	if err := json.Unmarshal(data, &decoded); err != nil || decoded.Version != 1 || decoded.Key != key {
		t.Fatalf("marker payload = %q, want version 1 and key %q (decode error: %v)", data, key, err)
	}
	if recovered, ok := MarkerKey(got, "seter", "decision"); !ok || recovered != key {
		t.Fatalf("generated marker recovered %q, %t", recovered, ok)
	}
	if got, ok := MarkerKey("Decision text\n\n"+footer, "seter", "decision"); !ok || got != key {
		t.Fatalf("MarkerKey = %q, %t", got, ok)
	}

	for _, body := range []string{
		strings.Replace(footer, "seter:", "kindling:", 1),
		strings.Replace(footer, ":decision ", ":approval ", 1),
		"<!-- seter:decision !!! -->",
		"<!-- seter:decision " + base64.StdEncoding.EncodeToString([]byte("{")) + " -->",
		"<!-- seter:decision " + base64.StdEncoding.EncodeToString([]byte(`{"version":2,"key":"a"}`)) + " -->",
		"```\n" + footer + "\n```",
	} {
		if got, ok := MarkerKey(body, "seter", "decision"); ok {
			t.Errorf("accepted %q as key %q", body, got)
		}
	}
}
