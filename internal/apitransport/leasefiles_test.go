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
		{name: "dir/file.log"},
		{name: CheckLogName(1)},
		{name: "check-1.log"},
		{name: "check-12.log"},
		{name: "check-unit.log", valid: true},
		{name: "build.log", valid: true},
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

// Rejects giving the first file the whole budget, trimming smaller files,
// keeping the start of a file, or leaving space for a longer common tail.
func TestFitLeaseFilesKeepsMaximalCommonTail(t *testing.T) {
	large := strings.Repeat("log history\n", MaxLeaseFilesSize/6)
	files := map[string][]byte{
		"ci-1-build.log": []byte(large + "build end\n"),
		"ci-2-test.log":  []byte(large + "test end\n"),
		"ci-3-small.log": []byte("small log\n"),
	}
	if !FitLeaseFiles(files, nil) {
		t.Fatal("lease files did not fit")
	}
	if err := ValidateLeaseFiles(files); err != nil {
		t.Fatal(err)
	}
	build, test := files["ci-1-build.log"], files["ci-2-test.log"]
	if len(build) != len(test) || !strings.HasSuffix(string(build), "build end\n") || !strings.HasSuffix(string(test), "test end\n") ||
		string(files["ci-3-small.log"]) != "small log\n" {
		t.Fatalf("tail lengths are %d and %d; small log is %q", len(build), len(test), files["ci-3-small.log"])
	}
	files["ci-1-build.log"], files["ci-2-test.log"] = append(build, 'x'), append(test, 'x')
	if err := ValidateLeaseFiles(files); err == nil {
		t.Fatal("two larger tails still fit the budget")
	}
}

// Reject trimming structured evidence to fit alongside a log tail, or
// changing any file when the whole record alone exceeds the budget.
func TestFitLeaseFilesKeepsWholeRecord(t *testing.T) {
	const name = "journey-record.json"
	record := []byte(`[{"number":1,"output":"` + strings.Repeat("x", 64) + `"}]`)
	log := []byte(strings.Repeat("history\n", 32) + "build end\n")
	files := map[string][]byte{name: record, "build.log": log}
	if FitLeaseFiles(files, func(candidate map[string][]byte) bool {
		return LeaseFilesSize(candidate) < len(record)
	}, name) || string(files[name]) != string(record) || string(files["build.log"]) != string(log) {
		t.Fatal("an oversized whole record should leave all files intact")
	}
	if !FitLeaseFiles(files, func(candidate map[string][]byte) bool {
		return LeaseFilesSize(candidate) < 160
	}, name) {
		t.Fatal("lease files did not fit")
	}
	if string(files[name]) != string(record) || !strings.HasSuffix(string(files["build.log"]), "build end\n") {
		t.Fatalf("lease kept %q and %q", files[name], files["build.log"])
	}
}
