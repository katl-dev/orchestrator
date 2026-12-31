package spread

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/katl-dev/orchestrator/roles"
)

func testClass(path string) Class {
	return Classify(strings.HasSuffix(path, ".go"), strings.HasSuffix(path, "_test.go"), strings.HasPrefix(path, "docs/"))
}

func fakeGit(t *testing.T, paths []string, patch string) func(...string) ([]byte, error) {
	t.Helper()
	return func(args ...string) ([]byte, error) {
		switch args[0] {
		case "merge-base":
			if !slices.Equal(args, []string{"merge-base", "base", "head"}) {
				t.Fatalf("merge base args: %q", args)
			}
			return []byte("common\n"), nil
		case "diff-tree", "diff":
			if !slices.Contains(args, "common") || slices.Contains(args, "base") || !slices.Contains(args, "head") {
				t.Fatalf("must compare from merge base: %q", args)
			}
			if args[0] == "diff-tree" {
				var raw strings.Builder
				for _, path := range paths {
					fmt.Fprintf(&raw, ":100644 100644 old new M\x00%s\x00", path)
				}
				return []byte(raw.String()), nil
			}
			if !slices.Contains(args, "--no-renames") || slices.Contains(args, "--text") {
				t.Fatalf("patch must preserve binary changes and not infer renames: %q", args)
			}
			return []byte(patch), nil
		default:
			t.Fatalf("unexpected git command: %q", args)
			return nil, nil
		}
	}
}

func filePatch(path, hunk string) string {
	return fmt.Sprintf("diff --git a/%[1]s b/%[1]s\n--- a/%[1]s\n+++ b/%[1]s\n%[2]s", path, hunk)
}

func measure(t *testing.T, paths []string, patch string) Head {
	t.Helper()
	got, err := MeasureHead(fakeGit(t, paths, patch), "base", "head", testClass, Defaults())
	if err != nil {
		t.Fatal(err)
	}
	return got
}

// A cited location must be the exact text of a nonblank remaining code or
// test addition. Valid sites below the configured distinct-path floor stay
// checked without starting a judgment.
func TestCheckedDecisionHead(t *testing.T) {
	write, _, commit, git := movementRepo(t)
	for _, path := range []string{"a.go", "b.go", "c_test.go", "docs/c.go"} {
		write(path, "same context\nold line\n")
	}
	base := commit()
	write("a.go", "same context\nregistered()\n \t\n")
	write("b.go", "same context\ncase dispatch:\n")
	write("c_test.go", "same context\nassertRole(t)\n")
	write("docs/c.go", "same context\nnew documentation\n")
	head := commit()
	for _, tc := range []struct {
		name            string
		site            roles.DecisionSite
		text            string
		files           int
		want, discarded int
	}{
		{"test addition", roles.DecisionSite{Path: "c_test.go", Line: 2}, "assertRole(t)", 3, 1, 0},
		{"unchanged", roles.DecisionSite{Path: "c_test.go", Line: 1}, "same context", 3, 0, 1},
		{"blank", roles.DecisionSite{Path: "a.go", Line: 3}, " \t", 3, 0, 1},
		{"documentation", roles.DecisionSite{Path: "docs/c.go", Line: 2}, "new documentation", 3, 0, 1},
		{"formatter", roles.DecisionSite{Path: "c_test.go", Line: 2}, "assertOtherRole(t)", 3, 0, 1},
		{"missing digest", roles.DecisionSite{Path: "c_test.go", Line: 2}, "", 3, 0, 1},
		{"higher floor", roles.DecisionSite{Path: "c_test.go", Line: 2}, "assertRole(t)", 4, 0, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			group := roles.DecisionGroup{
				Decision: "Register one role",
				Sites: []roles.DecisionSite{
					{Path: "a.go", Line: 2},
					{Path: "b.go", Line: 2},
					tc.site,
				},
			}
			account := CaptureAuthorAccount([]roles.DecisionGroup{group}, func(site roles.DecisionSite) string {
				switch site {
				case group.Sites[0]:
					return "registered()"
				case group.Sites[1]:
					return "case dispatch:"
				default:
					return tc.text
				}
			})
			if tc.name == "missing digest" {
				// Simulate a persisted site with no digest.
				account.Groups[0].Sites = append(account.Groups[0].Sites, CheckedSite{DecisionSite: tc.site})
				account.Discarded = nil
			}
			account.Revision = head
			settings := Defaults()
			settings.DecisionFiles = tc.files
			got, err := MeasureHead(git, base, head, testClass, settings, account)
			if err != nil {
				t.Fatal(err)
			}
			if len(got.Candidates) != tc.want || len(got.Discarded) != tc.discarded {
				t.Fatalf("candidates = %+v, discarded = %+v", got.Candidates, got.Discarded)
			}
		})
	}
}

// A rewrite can shift a citation or turn it into a unique textual move.
// Ambiguous relocated text is discarded and stays discarded on the next head.
func TestCheckedDecisionHeadRewrites(t *testing.T) {
	write, _, commit, git := movementRepo(t)
	paths := []string{"a.go", "b.go", "c_test.go"}
	var group roles.DecisionGroup
	group.Decision = "Extend role support"
	for _, path := range paths {
		write(path, "header\nfooter\n")
		group.Sites = append(group.Sites, roles.DecisionSite{Path: path, Line: 2})
	}
	base := commit()
	for _, path := range paths {
		write(path, "header\naddRole()\none\ntwo\nthree\nfooter\n")
	}
	first := commit()
	account := CaptureAuthorAccount([]roles.DecisionGroup{group}, func(roles.DecisionSite) string { return "addRole()" })
	account.Revision = first
	check := func(head string, account DecisionAccount) Head {
		t.Helper()
		got, err := MeasureHead(git, base, head, testClass, Defaults(), account)
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	a := check(first, account)
	if len(a.Candidates) != 1 {
		t.Fatalf("initial author candidates = %+v", a.Candidates)
	}
	write("a.go", "extra\nheader\naddRole()\none\ntwo\nthree\nfooter\n")
	write("b.go", "header\none\ntwo\nthree\naddRole()\nfooter\n")
	write("c_test.go", "header\none\ntwo\naddRole()\nthree\naddRole()\nfooter\n")
	next := commit()
	b := check(next, DecisionAccount{Revision: first, Groups: a.Decisions, Discarded: a.Discarded})
	if len(b.Candidates) != 0 || len(b.Discarded) != 1 || b.Discarded[0].Path != "c_test.go" {
		t.Fatalf("rewritten account: %+v, discarded %+v", b.Decisions, b.Discarded)
	}
	checked := b.Decisions[0].Sites
	if len(checked) != 2 || checked[0].Line != 3 || checked[1].Line != 5 {
		t.Fatalf("translated sites = %+v", checked)
	}
	write("c_test.go", "header\naddRole()\none\ntwo\nthree\nfooter\n")
	c := check(commit(), DecisionAccount{Revision: next, Groups: b.Decisions, Discarded: b.Discarded})
	if len(c.Candidates) != 0 || len(c.Discarded) != 1 {
		t.Fatalf("discarded site returned: %+v", c)
	}
}

// A main-side rename and insertion change both coordinates in the squash.
// Rechecking the old path or line would retire an otherwise complete group.
func TestSurvivingDecisionAtSquash(t *testing.T) {
	write, _, commit, git := movementRepo(t)
	gitDir, err := git("rev-parse", "--absolute-git-dir")
	if err != nil {
		t.Fatal(err)
	}
	workTree := "--work-tree=" + filepath.Dir(strings.TrimSpace(string(gitDir)))
	run := func(args ...string) {
		t.Helper()
		if _, err := git(append([]string{workTree}, args...)...); err != nil {
			t.Fatalf("git %q: %v", args, err)
		}
	}
	paths := []string{"a.go", "b.go", "c.go"}
	var group roles.DecisionGroup
	group.Decision = "Register the role in all callers"
	for _, path := range paths {
		write(path, path+"\nheader\nkeep one\nkeep two\nkeep three\nfooter\n")
		group.Sites = append(group.Sites, roles.DecisionSite{Path: path, Line: 6})
	}
	base := commit()
	run("checkout", "-b", "delivery")
	for _, path := range paths {
		write(path, path+"\nheader\nkeep one\nkeep two\nkeep three\naddRole()\nfooter\n")
	}
	head := commit()
	account := CaptureAuthorAccount([]roles.DecisionGroup{group}, func(roles.DecisionSite) string { return "addRole()" })
	account.Revision = head
	previous, err := MeasureHead(git, base, head, testClass, Defaults(), account)
	if err != nil || len(previous.Candidates) != 1 {
		t.Fatalf("PR measurement = %+v, %v", previous, err)
	}
	run("checkout", "-b", "base-rename", base)
	run("mv", "a.go", "renamed.go")
	write("renamed.go", "inserted line\na.go\nheader\nkeep one\nkeep two\nkeep three\nfooter\n")
	parent := commit()
	run("merge", "--squash", "delivery")
	squash := commit()
	priorID := previous.Candidates[0].ID
	current, err := SurvivingHead(git, parent, squash, testClass, Defaults(),
		map[string]bool{priorID: true}, DecisionAccount{Revision: head, Groups: previous.Decisions})
	if err != nil || len(current.Candidates) != 1 || len(current.Discarded) != 0 {
		t.Fatalf("squash measurement = %+v, %v", current, err)
	}
	id := current.Candidates[0].ID
	if id == priorID || MatchDecisions(previous, current)[priorID] != id {
		t.Fatalf("did not match author identity %s to %s after the rename", priorID, id)
	}
	want := []roles.DecisionSite{{Path: "b.go", Line: 6}, {Path: "c.go", Line: 6}, {Path: "renamed.go", Line: 7}}
	for i, site := range current.Decisions[0].Sites {
		if site.DecisionSite != want[i] {
			t.Fatalf("squash site = %+v, want %+v", site, want[i])
		}
	}
}

// An unrenderable path must not hide shorter paths. A candidate with fewer
// than two renderable paths is omitted without losing its complete identity.
func TestDecisionEvidenceSkipsOversizedPaths(t *testing.T) {
	for _, longPaths := range []int{1, 2} {
		paths := []string{"a.go", "b.go", "c.go"}
		for i := range longPaths {
			paths[i] = paths[i][:1] + strings.Repeat("x", evidenceBytes/2) + ".go"
		}
		var patch strings.Builder
		group := roles.DecisionGroup{Decision: "Extend one role"}
		for _, path := range paths {
			patch.WriteString(filePatch(path, "@@ -1,0 +2 @@\n+addRole()\n"))
			group.Sites = append(group.Sites, roles.DecisionSite{Path: path, Line: 2})
		}
		account := CaptureAuthorAccount([]roles.DecisionGroup{group}, func(roles.DecisionSite) string { return "addRole()" })
		account.Revision = "head"
		got, err := MeasureHead(fakeGit(t, paths, patch.String()), "base", "head", testClass, Defaults(), account)
		if err != nil || len(got.Identities) != 1 || len(got.Candidates) != 2-longPaths || got.OmittedCandidates != longPaths-1 {
			t.Fatalf("%d oversized paths: candidates %d, omitted %d, identities %d, error %v",
				longPaths, len(got.Candidates), got.OmittedCandidates, len(got.Identities), err)
		}
		if longPaths == 1 {
			sites := got.Candidates[0].Sites
			if len(sites) != 2 || sites[0].Path != "b.go" || sites[1].Path != "c.go" {
				t.Fatal("short paths were skipped")
			}
		}
	}
}

// Reject line-occurrence counts, pairing across hunks or context, treating
// additions as replacements, and counting documentation or other paths.
func TestRepeatedEdits(t *testing.T) {
	for _, tt := range []struct {
		name  string
		paths []string
		hunk  func(int) string
		want  Edit
		count int
	}{
		{
			"replacement",
			[]string{"a.go", "b.go", "c.go", "d.go"},
			func(i int) string {
				return fmt.Sprintf("@@ -1 +1 @@\n-   call%d(old)  \n+\tcall%d(new)\n", i, i)
			},
			Edit{"old", "new"},
			4,
		},
		{
			"parameter insertion",
			[]string{"a.go", "b.go", "c.go", "d.go"},
			func(i int) string {
				return fmt.Sprintf("@@ -1 +1 @@\n- f%d(arg)\n+ f%d(arg, ctx)\n", i, i)
			},
			Edit{"", ", ctx"},
			4,
		},
		{
			"test only",
			[]string{"a_test.go", "b_test.go", "c_test.go", "d_test.go"},
			func(int) string {
				return "@@ -1 +1 @@\n-old\n+new\n"
			},
			Edit{"old", "new"},
			4,
		},
		{
			"mixed",
			[]string{"a.go", "b_test.go", "docs/c_test.go", "d.go", "docs/e.go", "f.txt"},
			func(int) string {
				return "@@ -1 +1 @@\n-old\n+new\n"
			},
			Edit{"old", "new"},
			4,
		},
		{
			"only three paths despite repeats",
			[]string{"a.go", "b.go", "c.go", "d.go"},
			func(i int) string {
				if i == 3 {
					return "@@ -1 +1 @@\n-unrelated\n+different\n"
				}
				return "@@ -1,2 +1,2 @@\n-old\n-old\n+new\n+new\n"
			},
			Edit{},
			0,
		},
		{
			"unrelated",
			[]string{"a.go", "b.go", "c.go", "d.go"},
			func(i int) string {
				return fmt.Sprintf("@@ -1 +1 @@\n-old%d\n+new%d!\n", i, i+10)
			},
			Edit{},
			0,
		},
		{
			"pure addition",
			[]string{"a.go", "b.go", "c.go", "d.go"},
			func(int) string {
				return "@@ -1 +0,0 @@\n-old\n@@ -5,0 +5 @@\n+new\n"
			},
			Edit{},
			0,
		},
		{
			"blank and equal pairs",
			[]string{"a.go", "b.go", "c.go", "d.go"},
			func(int) string {
				return "@@ -1,3 +1,3 @@\n- \n-old\n- same\n+new\n+ \n+same \n"
			},
			Edit{},
			0,
		},
		{
			"docs only",
			[]string{"docs/a.go", "docs/b.go", "docs/c.go", "docs/d.go"},
			func(int) string {
				return "@@ -1 +1 @@\n-old\n+new\n"
			},
			Edit{},
			0,
		},
		{
			"context breaks runs",
			[]string{"a.go", "b.go", "c.go", "d.go"},
			func(int) string {
				return "@@ -1,2 +1,2 @@\n-old\n context\n+new\n"
			},
			Edit{},
			0,
		},
		{
			"multibyte",
			[]string{"a.go", "b.go", "c.go", "d.go"},
			func(int) string {
				return "@@ -7 +9 @@\n-前é後\n+前ê後\n"
			},
			Edit{"é", "ê"},
			4,
		},
		{
			"no newline marker",
			[]string{"a.go", "b.go", "c.go", "d.go"},
			func(int) string {
				return "@@ -1 +1 @@\n-old\n\\ No newline at end of file\n+new\n\\ No newline at end of file\n"
			},
			Edit{"old", "new"},
			4,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var patch strings.Builder
			for i, path := range tt.paths {
				patch.WriteString(filePatch(path, tt.hunk(i)))
			}
			got := measure(t, tt.paths, patch.String())
			if tt.count == 0 {
				if len(got.Candidates) != 0 {
					t.Fatalf("unexpected candidates: %+v", got.Candidates)
				}
				return
			}
			if len(got.Candidates) != 1 {
				t.Fatalf("want one candidate, got %+v", got.Candidates)
			}
			candidate := got.Candidates[0]
			if candidate.Edit != tt.want || candidate.FileCount != tt.count || len(candidate.Sites) != tt.count {
				t.Fatalf("candidate = %+v, want edit %+v in %d paths", candidate, tt.want, tt.count)
			}
			if tt.name == "mixed" && !reflect.DeepEqual(got.Paths, []ChangedPath{
				{"a.go", Code},
				{"b_test.go", Tests},
				{"d.go", Code},
				{"docs/c_test.go", Tests},
				{"docs/e.go", Docs},
				{"f.txt", Other},
			}) {
				t.Fatalf("changed paths = %+v", got.Paths)
			}
			if tt.name == "multibyte" && candidate.Sites[0] != (Site{Path: "a.go", OldLine: 7, NewLine: 9, Before: "前é後", After: "前ê後"}) {
				t.Fatalf("site = %+v", candidate.Sites[0])
			}
		})
	}
}

// Unequal runs pair by position only. The final deletion cannot be paired
// with a later addition, and a no-newline marker does not interrupt a pair.
func TestOrderedPairs(t *testing.T) {
	paths := []string{"a.go", "b.go", "c.go", "d.go"}
	var patch strings.Builder
	for _, path := range paths {
		patch.WriteString(filePatch(path, "@@ -1,4 +1,3 @@\n-a-old\n-b-old\n-unused\n+a-new\n+b-new\n context\n@@ -20 +21 @@\n-end-old\n\\ No newline at end of file\n+end-new\n\\ No newline at end of file\n"))
	}
	got := measure(t, paths, patch.String())
	if len(got.Candidates) != 1 || got.Candidates[0].Edit != (Edit{"old", "new"}) {
		t.Fatalf("candidates = %+v", got.Candidates)
	}
	if got.Candidates[0].Sites[0] != (Site{Path: "a.go", OldLine: 1, NewLine: 1, Before: "a-old", After: "a-new"}) {
		t.Fatalf("first site = %+v", got.Candidates[0].Sites[0])
	}
}

// Reject map iteration order, occurrence-sensitive identities, and unbounded
// evidence. A different set of paths must change the candidate identity.
func TestSelectionIdentityAndEvidence(t *testing.T) {
	paths := []string{"z.go", "f.go", "e.go", "d.go", "c.go", "b.go", "a.go"}
	build := func(paths []string, line int) Head {
		var patch strings.Builder
		for _, path := range paths {
			var hunks strings.Builder
			for i := range 7 {
				if i != 6 && path == "z.go" {
					continue
				}
				fmt.Fprintf(&hunks, "@@ -%d +%d @@\n-%s-a%d-x%s\n+%s-b%d-y%s\n", line+i, line+i, path, i, strings.Repeat("s", 2000), path, i+10, strings.Repeat("s", 2000))
			}
			patch.WriteString(filePatch(path, hunks.String()))
		}
		return measure(t, paths, patch.String())
	}
	got := build(paths, 1)
	if len(got.Candidates) != 5 || got.OmittedCandidates != 2 || len(got.Identities) != 7 {
		t.Fatalf("candidate count = %d, omitted %d", len(got.Candidates), got.OmittedCandidates)
	}
	reversed := slices.Clone(paths)
	slices.Reverse(reversed)
	moved := build(reversed, 99)
	if matches := MatchHead(got, moved, NewTranslation(moved.Revision, nil)); len(matches) != len(got.Identities) {
		t.Fatalf("omitted identities disappeared from matching: %v", matches)
	}
	for i, c := range got.Candidates {
		// All edits have the same width except edit 6, which includes z.go.
		wantBefore := fmt.Sprintf("a%d-x", i-1)
		if i == 0 {
			wantBefore = "a6-x"
		}
		if c.Edit.Before != wantBefore || c.Number != i+1 || c.ID != moved.Candidates[i].ID {
			t.Fatalf("candidate %d = %+v, moved ID %s", i, c, moved.Candidates[i].ID)
		}
		encoded, err := json.Marshal(c)
		if err != nil || len(encoded) > (evidenceBytes-1)/5-1 || c.OmittedSites != c.FileCount-len(c.Sites) || len(c.Sites) > 5 {
			t.Fatalf("evidence length %d, sites %d, omitted %d, error %v", len(encoded), len(c.Sites), c.OmittedSites, err)
		}
		if len(c.Sites) == 0 || c.Sites[0].Path != "a.go" {
			t.Fatalf("first lexical site missing")
		}
	}
	if got.Candidates[0].ID == build(paths[:len(paths)-1], 1).Candidates[0].ID {
		t.Fatal("different path set kept identity")
	}
}

// Reject raw-byte cuts, missing omission markers, identities based on truncated
// edits, and budgets that exclude candidate fields or array delimiters.
func TestLongEditEvidence(t *testing.T) {
	paths := []string{"a.go", "b.go", "c.go", "d.go"}
	var edits []Edit
	for i := range 5 {
		before, after := strings.Repeat("<", 100*1024), strings.Repeat(">", 100*1024)
		if i == 4 {
			before, after = strings.Repeat("界", 100*1024/3), strings.Repeat("語", 100*1024/3)
		}
		edits = append(edits, Edit{fmt.Sprintf("%s%d-old", before, i), fmt.Sprintf("%s%d-new", after, i)})
	}
	var patch strings.Builder
	for _, path := range paths {
		var hunks strings.Builder
		for i, edit := range edits {
			fmt.Fprintf(&hunks, "@@ -%d +%d @@\n-%s\n+%s\n", i+1, i+1, edit.Before, edit.After)
		}
		patch.WriteString(filePatch(path, hunks.String()))
	}
	got := measure(t, paths, patch.String())
	encoded, err := json.Marshal(got.Candidates)
	if err != nil || len(encoded) > evidenceBytes || len(got.Candidates) != len(edits) {
		t.Fatalf("evidence length %d, candidates %d, error %v", len(encoded), len(got.Candidates), err)
	}
	limit := ((evidenceBytes-1)/len(edits) - 1) / 4
	ids := map[string]bool{}
	for i, c := range got.Candidates {
		for _, side := range []struct {
			full, kept string
			omitted    int
		}{
			{edits[i].Before, c.Edit.Before, c.OmittedBeforeBytes},
			{edits[i].After, c.Edit.After, c.OmittedAfterBytes},
		} {
			if side.omitted <= 0 || side.omitted != len(side.full)-len(side.kept) || !strings.HasPrefix(side.full, side.kept) || !utf8.ValidString(side.kept) {
				t.Fatalf("candidate %d: invalid edit prefix or omission count %d", i, side.omitted)
			}
			kept, _ := json.Marshal(side.kept)
			_, width := utf8.DecodeRuneInString(side.full[len(side.kept):])
			longer, _ := json.Marshal(side.full[:len(side.kept)+width])
			if len(kept) > limit || len(longer) <= limit {
				t.Fatalf("candidate %d: prefix size %d, extended size %d, limit %d", i, len(kept), len(longer), limit)
			}
		}
		if c.FileCount != len(paths) || len(c.Sites) != len(paths) || c.OmittedSites != 0 {
			t.Fatalf("candidate %d: file count %d, sites %d, omitted sites %d", i, c.FileCount, len(c.Sites), c.OmittedSites)
		}
		for _, site := range c.Sites {
			if site.Before == "" || site.After == "" || site.OmittedBeforeBytes != len(edits[i].Before)-len(site.Before) ||
				site.OmittedAfterBytes != len(edits[i].After)-len(site.After) || !utf8.ValidString(site.Before+site.After) {
				t.Fatalf("candidate %d: invalid clipped site at %s", i, site.Path)
			}
		}
		if ids[c.ID] {
			t.Fatalf("candidate %d has a duplicate identity", i)
		}
		ids[c.ID] = true
	}
	if got.Candidates[0].Edit != got.Candidates[1].Edit {
		t.Fatal("expected identical displayed edits to exercise identity beyond the cut")
	}
}

// Reject equal shares for evidence that fits in total, equal shares among
// a candidate's sites, and charging for the full path list before the sites.
func TestHeadKeepsWholeEvidenceWithinSharedBudget(t *testing.T) {
	for _, tc := range []struct {
		name      string
		widePaths int
	}{
		{"all paths fit", 4},
		{"paths exceed budget", 120},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var paths []string
			var patch strings.Builder
			var wideSites, smallSites []Site
			for i := range tc.widePaths {
				path := fmt.Sprintf("wide-%03d.go", i)
				if i >= 4 {
					path = fmt.Sprintf("wide-%03d-%s.go", i, strings.Repeat("p", 600))
				}
				prefix := "call "
				if i == 0 {
					prefix += strings.Repeat("x", 18000) + " "
				}
				before, after := prefix+"before", prefix+"after"
				paths = append(paths, path)
				patch.WriteString(filePatch(path, fmt.Sprintf("@@ -1 +1 @@\n-%s\n+%s\n", before, after)))
				if i < maxSites {
					wideSites = append(wideSites, Site{Path: path, OldLine: 1, NewLine: 1, Before: before, After: after})
				}
			}
			for i := range 4 {
				path := fmt.Sprintf("small-%d.go", i)
				paths = append(paths, path)
				patch.WriteString(filePatch(path, "@@ -1 +1 @@\n-call old\n+call new\n"))
				smallSites = append(smallSites, Site{Path: path, OldLine: 1, NewLine: 1, Before: "call old", After: "call new"})
			}
			got := measure(t, paths, patch.String())
			if len(got.Candidates) != 2 || got.OmittedCandidates != 0 {
				t.Fatalf("got %d candidates and %d omissions, want both candidates", len(got.Candidates), got.OmittedCandidates)
			}
			wide, small := got.Candidates[0], got.Candidates[1]
			if wide.Edit != (Edit{"before", "after"}) || !slices.Equal(wide.Sites, wideSites) {
				t.Fatal("wide candidate lost edit or site text")
			}
			if small.Edit != (Edit{"old", "new"}) || !slices.Equal(small.Sites, smallSites) {
				t.Fatal("small candidate lost edit or site text")
			}
			for _, c := range got.Candidates {
				if c.OmittedBeforeBytes != 0 || c.OmittedAfterBytes != 0 || c.OmittedSites != c.FileCount-len(c.Sites) {
					t.Fatalf("candidate %d has unexpected omissions", c.Number)
				}
			}
			if (wide.OmittedPaths > 0) != (tc.widePaths > 4) || len(wide.Paths)+wide.OmittedPaths != tc.widePaths {
				t.Fatalf("retained %d paths, omitted %d of %d", len(wide.Paths), wide.OmittedPaths, tc.widePaths)
			}
			encoded, err := json.Marshal(got.Candidates)
			if err != nil || len(encoded) > evidenceBytes {
				t.Fatalf("encoded evidence is %d bytes, error %v", len(encoded), err)
			}
		})
	}
}

// Reject bounding sites alone or dropping higher-priority sites to retain
// a large path list. The paths that fit must be a lexical prefix.
func TestWideEditEvidence(t *testing.T) {
	const files = 10000
	for _, count := range []int{1, 5} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			var paths []string
			var hunks strings.Builder
			for i := range count {
				fmt.Fprintf(&hunks, "@@ -%d +%d @@\n-old%d-x\n+new%d-y\n", i+1, i+1, i, i)
			}
			var patch strings.Builder
			for i := files - 1; i >= 0; i-- {
				path := fmt.Sprintf("src/file%05d.go", i)
				paths = append(paths, path)
				patch.WriteString(filePatch(path, hunks.String()))
			}
			got := measure(t, paths, patch.String())
			encoded, err := json.Marshal(got.Candidates)
			if err != nil || len(encoded) > evidenceBytes || len(got.Candidates) != count || len(got.Identities) != count {
				t.Fatalf("evidence length %d, candidates %d, error %v", len(encoded), len(got.Candidates), err)
			}
			for _, item := range got.Identities {
				if members := item.Key.Names(got.Revision); len(members) != files {
					t.Fatalf("complete membership has %d of %d files", len(members), files)
				}
			}
			slices.Sort(paths)
			for _, c := range got.Candidates {
				encoded, err := json.Marshal(c)
				if err != nil || len(encoded) > (evidenceBytes-1)/count-1 {
					t.Fatalf("candidate evidence length %d, error %v", len(encoded), err)
				}
				if c.FileCount != files || c.OmittedPaths <= 0 || len(c.Paths)+c.OmittedPaths != files {
					t.Fatalf("file count %d, paths %d, omitted %d", c.FileCount, len(c.Paths), c.OmittedPaths)
				}
				if len(c.Paths) < maxSites || !slices.Equal(c.Paths, paths[:len(c.Paths)]) {
					t.Fatal("retained paths are not a lexical prefix containing the sites")
				}
				if len(c.Sites) != maxSites || c.OmittedSites != files-len(c.Sites) {
					t.Fatalf("sites %d, omitted %d", len(c.Sites), c.OmittedSites)
				}
				for i, site := range c.Sites {
					if site.Path != c.Paths[i] {
						t.Fatalf("site %d = %s, want %s", i, site.Path, c.Paths[i])
					}
				}
			}
		})
	}
}

// Even with tiny excerpts, only five distinct paths supply site evidence.
func TestSiteLimit(t *testing.T) {
	paths := []string{"f.go", "d.go", "b.go", "a.go", "e.go", "c.go"}
	var patch strings.Builder
	for _, path := range paths {
		patch.WriteString(filePatch(path, "@@ -1 +1 @@\n-old\n+new\n"))
	}
	got := measure(t, paths, patch.String())
	if len(got.Candidates) != 1 {
		t.Fatalf("candidates = %+v", got.Candidates)
	}
	c := got.Candidates[0]
	if c.FileCount != 6 || len(c.Sites) != 5 || c.OmittedSites != 1 {
		t.Fatalf("candidate = %+v", c)
	}
	for i, site := range c.Sites {
		if site.Path != c.Paths[i] {
			t.Fatalf("site evidence outside first five paths: %+v", c.Sites)
		}
	}
}

// Real Git reports both rename sides and a binary path, even though neither
// contributes a repeated text edit. Reject using hunk paths for path counts.
func TestChangedPathsFromGit(t *testing.T) {
	dir := t.TempDir()
	git := func(args ...string) ([]byte, error) {
		cmd := exec.Command("git", args...)
		cmd.Dir = dir
		return cmd.Output()
	}
	run := func(args ...string) {
		t.Helper()
		if _, err := git(args...); err != nil {
			t.Fatalf("git %q: %v", args, err)
		}
	}
	write := func(name, content string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	run("init", "-q")
	run("config", "user.name", "Test")
	run("config", "user.email", "test@example.invalid")
	for _, p := range []string{"a.go", "b.go", "c.go", "space name.go"} {
		write(p, "before(old)\n")
	}
	write("rename.go", "old\n")
	write("binary.go", "\x00old")
	write("mode.go", "unchanged\n")
	run("add", ".")
	run("commit", "-qm", "base")
	baseOut, err := git("rev-parse", "HEAD")
	if err != nil {
		t.Fatal(err)
	}
	base := strings.TrimSpace(string(baseOut))
	run("mv", "rename.go", "renamed.go")
	for _, p := range []string{"a.go", "b.go", "c.go", "space name.go"} {
		write(p, "before(new)\n")
	}
	write("binary.go", "\x00new")
	if err := os.Chmod(filepath.Join(dir, "mode.go"), 0o700); err != nil {
		t.Fatal(err)
	}
	run("add", ".")
	run("commit", "-qm", "head")
	got, err := MeasureHead(git, base, "HEAD", testClass, Defaults())
	if err != nil {
		t.Fatal(err)
	}
	wantPaths := []ChangedPath{
		{"a.go", Code},
		{"b.go", Code},
		{"binary.go", Code},
		{"c.go", Code},
		{"mode.go", Code},
		{"rename.go", Code},
		{"renamed.go", Code},
		{"space name.go", Code},
	}
	if !reflect.DeepEqual(got.Paths, wantPaths) || len(got.Candidates) != 1 || got.Candidates[0].FileCount != 4 {
		t.Fatalf("head = %+v", got)
	}
	if !slices.Equal(got.Candidates[0].Paths, []string{"a.go", "b.go", "c.go", "space name.go"}) {
		t.Fatalf("candidate paths = %q", got.Candidates[0].Paths)
	}
	if !slices.Equal(changedNames(got.RemainingPaths), []string{"a.go", "b.go", "binary.go", "c.go", "mode.go", "space name.go"}) {
		t.Fatalf("remaining paths = %+v", got.RemainingPaths)
	}
}

// An incomplete read cannot be interpreted as a successful empty measurement.
func TestReadError(t *testing.T) {
	want := errors.New("incomplete")
	for _, command := range []string{"merge-base", "diff-tree", "diff"} {
		git := fakeGit(t, []string{"a.go", "b.go", "c.go", "d.go"}, "")
		got, err := MeasureHead(func(args ...string) ([]byte, error) {
			if args[0] == command {
				return []byte("partial"), want
			}
			return git(args...)
		}, "base", "head", testClass, Defaults())
		if err != want || !reflect.DeepEqual(got, Head{}) {
			t.Fatalf("%s failure: result = %+v, error = %v, want empty result and %v", command, got, err, want)
		}
	}
}
