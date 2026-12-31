package spread

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/katl-dev/orchestrator/roles"
)

// Reject first-hunk-only gain excerpts, lexical selection ahead of checked
// sites, and spending the serialized budget before later examples have IDs.
func TestGainWindowEvidence(t *testing.T) {
	paths := []ChangedPath{{"a.go", Code}, {"b.go", Code}, {"c.go", Code}, {"d.go", Code}, {"e.go", Code}, {"f.go", Code}}
	members := []Name{}
	gains := []string{}
	for _, p := range paths {
		gains = append(gains, p.Path)
		members = append(members, Name{Path: p.Path, Revision: "commit1"})
	}
	w := Window{
		End: "commit1",
		Changes: []Change{
			{Commit: "commit0", PR: 10, Paths: paths, Gains: gains},
			{Commit: "commit1", PR: 11, Paths: paths, Gains: gains},
		},
	}
	w.Changes[1].Decisions = []CheckedDecision{{
		Decision: "Register the route",
		Sites: []CheckedSite{
			{DecisionSite: roles.DecisionSite{Path: "e.go", Line: 70}, Digest: "stale"},
			{DecisionSite: roles.DecisionSite{Path: "f.go", Line: 70}, Digest: digest("register route")},
		},
	}}
	gain := Signal{
		Key:         (Key{Measure: GainSet}).WithMembers(members),
		Support:     []int{0, 1},
		MemberGains: []int{9, 2, 3, 4, 6, 9},
	}
	var patch strings.Builder
	for _, path := range gains {
		hunks := "@@ -1,0 +2,31 @@\n+import new dependency\n" +
			strings.Repeat("+"+strings.Repeat("\\界", 200)+"\n", 30) +
			"@@ -39,0 +70 @@\n+register route\n" +
			"@@ -69,0 +101 @@\n+dispatch " + path + "\n"
		patch.WriteString(filePatch(path, hunks))
	}
	git := func(args ...string) ([]byte, error) {
		if args[0] == "diff" {
			return []byte(patch.String()), nil
		}
		return changedPathRows(paths), nil
	}
	evidence, err := w.Evidence(git, []Signal{gain, gain, gain, gain, gain})
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := json.Marshal(evidence)
	if err != nil || len(encoded) > evidenceBytes {
		t.Fatalf("evidence size %d: %v", len(encoded), err)
	}
	for _, candidate := range evidence {
		if len(candidate.GainMembers) != len(paths) || candidate.GainMembers[1].Count != 2 || len(candidate.Changes) != 2 {
			t.Fatalf("candidate membership = %+v", candidate)
		}
		recent, earlier := candidate.Changes[0], candidate.Changes[1]
		if recent.Commit != "commit1" || earlier.Commit != "commit0" || recent.OmittedPaths != 1 ||
			len(recent.Paths) != 5 || len(earlier.Paths) != 5 {
			t.Fatalf("gain contributors = %+v", candidate.Changes)
		}
		author, fallback := recent.Paths[0], recent.Paths[1]
		if author.Path != "f.go" || author.ID != "1.1" || author.AuthorChoice != "Register the route" ||
			author.AuthorLine != 70 || author.NewLine != 70 || !slices.Contains(author.Lines, "+register route") {
			t.Fatalf("author example = %+v", author)
		}
		if fallback.Path != "b.go" || fallback.NewLine != 2 || fallback.LastHunk == nil ||
			fallback.LastHunk.NewLine != 101 || !slices.Contains(fallback.LastHunk.Lines, "+dispatch b.go") ||
			len(fallback.Lines)+len(fallback.LastHunk.Lines) > 20 || fallback.OmittedHunks != 1 || fallback.OmittedLines == 0 {
			t.Fatalf("fallback example = %+v", fallback)
		}
	}
}

func changedPathRows(paths []ChangedPath) []byte {
	var raw strings.Builder
	for _, p := range paths {
		fmt.Fprintf(&raw, ":100644 100644 old new M\x00%s\x00", p.Path)
	}
	return []byte(raw.String())
}

// Reject recency-only group evidence, coupling examples all drawn from the
// lexically first unit, repeated files when alternatives exist, and a later
// hunk that goes unmarked or replaces the first hunk in a unit excerpt.
func TestUnitWindowEvidence(t *testing.T) {
	first := []string{"unit/a.go", "unit/b.go", "unit/c.go", "unit/d.go", "unit/e.go"}
	second := []string{"unit/f.go", "unit/g.go"}
	var changes []Change
	for i := range 9 {
		change := Change{Commit: fmt.Sprintf("c%d", i+1), Parent: fmt.Sprintf("c%d", i)}
		var files []string
		if i <= 2 {
			files = append(files, second...)
		}
		if i >= 2 {
			files = append(files, first...)
			files = append(files, "zunit/z.go")
		}
		if i >= 7 {
			created := fmt.Sprintf("unit/new%d.go", i)
			files = append(files, created)
			change.Structure.Creations = []string{created}
		}
		for _, file := range files {
			change.Paths = append(change.Paths, ChangedPath{file, Code})
		}
		changes = append(changes, change)
	}
	changes[8].Decisions = []CheckedDecision{{
		Decision: "Register dispatch",
		Sites: []CheckedSite{{
			DecisionSite: roles.DecisionSite{Path: first[0], Line: 100},
			Digest:       digest("dispatch route"),
		}},
	}}
	changes[8].CodeAfter = map[string][]string{"unit": append(slices.Clone(first), second...)}
	settings := Defaults()
	settings.Window, settings.Stride, settings.TogetherCount = len(changes), 1, 2
	w, err := MeasureWindow(changes, settings)
	if err != nil {
		t.Fatal(err)
	}
	keys := []Key{
		{Measure: SeparateGroups, Path: "unit", Unit: true},
		{Measure: CoupledUnits, Path: "unit", Companion: "zunit", Unit: true},
		{Measure: UnitShare, Path: "unit", Unit: true},
		{Measure: UnitGrowth, Path: "unit", Unit: true},
	}
	var signals []Signal
	for _, key := range keys {
		signals = append(signals, w.Observation(key))
	}
	git := func(args ...string) ([]byte, error) {
		if args[0] == "diff" {
			if slices.Contains(args, changes[8].Commit) {
				return []byte(filePatch(first[0], "@@ -1,0 +2 @@\n+import new dependency\n@@ -98,0 +100 @@\n+dispatch route\n")), nil
			}
			// Mode-only changes still need a path citation and an unavailable marker.
			return nil, nil
		}
		for _, c := range changes {
			if slices.Contains(args, c.Commit) && slices.Contains(args, c.Parent) {
				return changedPathRows(c.Paths), nil
			}
		}
		t.Fatalf("unexpected git read %v", args)
		return nil, nil
	}
	got, err := w.Evidence(git, signals)
	if err != nil {
		t.Fatal(err)
	}
	g := got[0]
	if g.Groups == nil || g.Groups.Overlap != 1 || g.Groups.First.Count != 7 || g.Groups.Second.Count != 3 ||
		!slices.Equal(g.Groups.First.Members, first) || !slices.Equal(g.Groups.Second.Members, second) {
		t.Fatalf("group membership and overlap = %+v", g.Groups)
	}
	if len(g.Changes) != 5 || g.OmittedChanges != 4 ||
		g.Changes[0].Commit != "c9" || g.Changes[0].Side != firstSide || g.Changes[0].Paths[0].Side != firstSide ||
		g.Changes[1].Commit != "c2" || g.Changes[1].Side != secondSide || g.Changes[1].Paths[0].Side != secondSide {
		t.Fatalf("group examples = %+v", g.Changes)
	}
	for _, e := range []WindowEvidence{g, got[1]} {
		p := e.Changes[0].Paths[0]
		if p.Path != first[0] || p.NewLine != 2 || !slices.Equal(p.Lines, []string{"+import new dependency"}) ||
			p.OmittedLines != 0 || p.OmittedHunks != 1 || p.LastHunk != nil {
			t.Fatalf("unit example must show the first hunk and mark the omitted dispatch hunk: %+v", p)
		}
	}
	for _, c := range got[1].Changes {
		if len(c.Paths) != 5 || c.Paths[0].Side != firstSide || c.Paths[1].Side != secondSide ||
			c.Paths[1].Path != "zunit/z.go" || !c.Paths[1].Unavailable || c.OmittedPaths < 1 {
			t.Fatalf("coupling examples = %+v", c)
		}
	}
	if got[2].Changes[0].Paths[0].Path == got[2].Changes[1].Paths[0].Path {
		t.Fatalf("share examples reuse the same file: %+v", got[2].Changes)
	}
	created := got[3].Changes
	if len(created) != 2 || len(created[0].Paths) != 1 || len(created[1].Paths) != 1 ||
		created[0].Paths[0].Path != "unit/new8.go" || created[1].Paths[0].Path != "unit/new7.go" {
		t.Fatalf("growth examples = %+v", created)
	}
}
