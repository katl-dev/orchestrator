package apitransport

import (
	"strconv"
	"strings"
	"testing"
)

func TestValidateLeaseFilesNames(t *testing.T) {
	for _, tc := range []struct {
		name  string
		valid bool
	}{
		{name: ""},
		{name: "."},
		{name: ".."},
		{name: "dir/file.log"},
		{name: "file\x00.log"},
		{name: "\xff.log"},
		{name: CheckLogName(1)},
		{name: "check-1.log"},
		{name: "check-12.log"},
		{name: "check-unit.log", valid: true},
		{name: "build.log", valid: true},
		{name: strings.Repeat("a", 255), valid: true},
		{name: strings.Repeat("a", 256)},
		{name: strings.Repeat("é", 127) + "a", valid: true},
		{name: strings.Repeat("é", 128)},
	} {
		err := ValidateLeaseFiles(map[string][]byte{tc.name: {0xff}})
		if tc.valid {
			if err != nil {
				t.Errorf("file %q refused: %v", tc.name, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), strconv.Quote(tc.name)) {
			t.Errorf("validation of %q = %v, want an error naming the file", tc.name, err)
		}
	}
}
