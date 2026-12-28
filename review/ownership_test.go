package review_test

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/review/internal/testgit"
	"github.com/katl-dev/orchestrator/review/ownership"
	"github.com/katl-dev/orchestrator/review/spread"
	"github.com/katl-dev/orchestrator/roles"
)

func classify(path string) spread.Class {
	code := strings.HasSuffix(path, ".go") || strings.HasSuffix(path, ".toml")
	return spread.Classify(code, strings.HasSuffix(path, "_test.go"), strings.HasPrefix(path, "docs/"))
}

const (
	oldDefinition = "func oldLimit("
	newDefinition = "func retryLimit("
	inlineLiteral = "retries == 8"
)

func repairEvidence() roles.OwnershipRepair {
	return roles.OwnershipRepair{
		Question:      "How many times may a caller retry?",
		OwnerPath:     "owner.go",
		Definition:    newDefinition,
		Retire:        []roles.RepairRetirement{{Path: "old.go", Literal: oldDefinition}, {Path: "caller.go", Literal: inlineLiteral}},
		Callers:       []roles.RepairCaller{{Path: "caller.go", Name: "tryAgain"}},
		Preserve:      "Eight retries are allowed.",
		Compatibility: "none",
	}
}

// Reject a changed-path-only search, an unchecked source citation, or an
// owner check that only looks for a hit in the named file.
func TestVerifyOwnershipRepair(t *testing.T) {
	const oldCode = "package retry\nfunc oldLimit() int { return 8 }\n"
	const ownerCode = "package retry\nfunc retryLimit() int { return 8 }\n"
	const oldCaller = "package retry\nfunc tryAgain(retries int) bool { return retries == 8 }\n"
	for _, tc := range []struct {
		name, omit, addPath, addText, sourcePath string
		wantOld, wantInline, wantOwner           int
		want                                     ownership.RepairStatus
	}{
		{name: "removed", wantOwner: 1, want: ownership.RepairPassed},
		{name: "moved elsewhere", addPath: "moved.go", addText: oldCode, wantOld: 1, wantOwner: 1, want: ownership.RepairFailed},
		{name: "surviving inline decision", addPath: "caller.go", addText: oldCaller, wantInline: 1, wantOwner: 1, want: ownership.RepairFailed},
		{name: "missing owner", omit: "owner.go", want: ownership.RepairFailed},
		{name: "wrong owner path", omit: "owner.go", addPath: "other.go", addText: ownerCode, wantOwner: 1, want: ownership.RepairFailed},
		{name: "second owner", addPath: "generated.go", addText: "// Code generated. DO NOT EDIT.\n" + ownerCode, wantOwner: 2, want: ownership.RepairFailed},
		{name: "wrong source path", sourcePath: "caller.go", wantOwner: 1, want: ownership.RepairFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			write, remove, commit, git := testgit.New(t)
			write("old.go", oldCode)
			write("caller.go", oldCaller)
			source := commit()
			remove("old.go")
			write("caller.go", "package retry\nfunc tryAgain(retries int) bool { return retries == retryLimit() }\n")
			if tc.omit != "owner.go" {
				write("owner.go", ownerCode)
			}
			for _, path := range []string{"ignored_test.go", "docs/example.go"} {
				write(path, oldCode+oldCaller+ownerCode)
			}
			write("binary.go", "\x00"+oldCode+ownerCode)
			if tc.addPath != "" {
				write(tc.addPath, tc.addText)
			}
			head := commit()
			write("owner.go", "uncommitted replacement\n")
			write("untracked.go", oldCode)

			repair := repairEvidence()
			if tc.sourcePath != "" {
				repair.Retire[0].Path = tc.sourcePath
			}
			got, err := ownership.VerifyOwnershipRepair(git, repair, source, head, classify)
			if err != nil || got.Status != tc.want || got.SourceRevision != source || got.Revision != head {
				t.Fatalf("verification = %+v, %v, want %s at %s -> %s", got, err, tc.want, source, head)
			}
			for literal, want := range map[string]int{oldDefinition: tc.wantOld, inlineLiteral: tc.wantInline, newDefinition: tc.wantOwner} {
				if found, ok := got.Matches[literal]; !ok || found.Count != want {
					t.Errorf("result matches for %q = %+v, want %d", literal, found, want)
				}
			}
			if len(got.Source) != len(repair.Retire) {
				t.Fatalf("source citations = %+v", got.Source)
			}
			for i, retirement := range repair.Retire {
				want := []ownership.MatchLocation{{Path: retirement.Path, Line: 2}}
				if i == 0 && tc.sourcePath != "" {
					want = nil
				}
				if found := got.Source[i]; found.Retirement != retirement || found.Matches.Count != len(want) || !slices.Equal(found.Matches.Locations, want) {
					t.Errorf("source citation %d = %+v, want locations %v", i, found, want)
				}
			}
		})
	}
}

// A bounded location list must keep counting after ten hits and must record
// repeated occurrences on one line. Matching is case sensitive.
func TestVerifyOwnershipRepairMatchLimit(t *testing.T) {
	write, remove, commit, git := testgit.New(t)
	write("old.go", oldDefinition)
	write("caller.go", inlineLiteral)
	source := commit()
	remove("old.go")
	remove("caller.go")
	write("owner.go", newDefinition+" "+newDefinition+"\n")
	write("a.go", strings.ToUpper(newDefinition)+"\n"+strings.Repeat(newDefinition+"\n", 9))
	head := commit()
	got, err := ownership.VerifyOwnershipRepair(git, repairEvidence(), source, head, classify)
	if err != nil || got.Status != ownership.RepairFailed {
		t.Fatalf("verification = %+v, %v", got, err)
	}
	var want []ownership.MatchLocation
	for line := 2; line <= 10; line++ {
		want = append(want, ownership.MatchLocation{Path: "a.go", Line: line})
	}
	want = append(want, ownership.MatchLocation{Path: "owner.go", Line: 1})
	if found := got.Matches[newDefinition]; found.Count != 11 || !slices.Equal(found.Locations, want) {
		t.Errorf("definition matches = %+v, want 11 occurrences with locations %v", found, want)
	}
}

// Missing inputs and read errors must yield unknown evidence even if all
// other files appear to satisfy the repair.
func TestVerifyOwnershipRepairUnavailable(t *testing.T) {
	write, remove, commit, git := testgit.New(t)
	write("old.go", oldDefinition)
	write("caller.go", inlineLiteral)
	source := commit()
	remove("old.go")
	remove("caller.go")
	write("owner.go", newDefinition)
	head := commit()
	missing := strings.Repeat("0", len(source))
	for _, revisions := range [][2]string{{missing, head}, {source, missing}} {
		got, err := ownership.VerifyOwnershipRepair(git, repairEvidence(), revisions[0], revisions[1], classify)
		if err == nil || got.Status != ownership.RepairUnavailable || got.SourceRevision != revisions[0] || got.Revision != revisions[1] {
			t.Errorf("verification = %+v, %v, want unavailable for %v", got, err, revisions)
		}
	}
	object, err := git("rev-parse", head+":owner.go")
	if err != nil {
		t.Fatal(err)
	}
	readFailure := errors.New("blob unavailable")
	read := func(args ...string) ([]byte, error) {
		if slices.Equal(args, []string{"cat-file", "blob", strings.TrimSpace(string(object))}) {
			return nil, readFailure
		}
		return git(args...)
	}
	got, err := ownership.VerifyOwnershipRepair(read, repairEvidence(), source, head, classify)
	if !errors.Is(err, readFailure) || got.Status != ownership.RepairUnavailable {
		t.Errorf("verification = %+v, %v, want unavailable for missing blob", got, err)
	}
}
