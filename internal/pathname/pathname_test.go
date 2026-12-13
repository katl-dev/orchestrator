package pathname

import (
	"strings"
	"testing"
)

func TestValidateFile(t *testing.T) {
	const invalidComponent = "expected a single plain path component"
	const overLimit = "256 bytes exceeds the 255 byte limit"
	for _, tc := range []struct {
		description string
		name        string
		wantError   string
	}{
		{"empty", "", invalidComponent},
		{"dot", ".", invalidComponent},
		{"dot dot", "..", invalidComponent},
		{"slash", "dir/file.log", invalidComponent},
		{"NUL", "file\x00.log", invalidComponent},
		{"invalid UTF-8", "\xff.log", invalidComponent},
		{"ASCII at limit", strings.Repeat("a", 255), ""},
		{"ASCII over limit", strings.Repeat("a", 256), overLimit},
		{"multibyte at limit", strings.Repeat("é", 127) + "a", ""},
		{"multibyte over limit", strings.Repeat("é", 128), overLimit},
	} {
		t.Run(tc.description, func(t *testing.T) {
			err := ValidateFile(tc.name)
			if tc.wantError == "" {
				if err != nil {
					t.Errorf("valid filename refused: %v", err)
				}
			} else if err == nil || err.Error() != tc.wantError {
				t.Errorf("validation error = %v, want %q", err, tc.wantError)
			}
		})
	}
}
