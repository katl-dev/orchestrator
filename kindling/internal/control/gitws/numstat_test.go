package gitws

import "testing"

func TestNumstatCounts(t *testing.T) {
	stat := "3\t1\t\x00old\x00new\x00-\t-\tbinary\x002\t0\ttab\tname\x00"
	if files, lines, err := numstatCounts(stat); err != nil || files != 3 || lines != 6 {
		t.Fatalf("numstat = %d files, %d lines, %v, want 3 files and 6 lines", files, lines, err)
	}
	for _, malformed := range []string{"3\t1\tpath", "3\t1\t\x00old\x00", "-\t1\tpath\x00", "-1\t1\tpath\x00"} {
		if _, _, err := numstatCounts(malformed); err == nil {
			t.Errorf("accepted malformed numstat %q", malformed)
		}
	}
}
